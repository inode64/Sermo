package app

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/checks"
	"sermo/internal/execx/execxtest"
	"sermo/internal/servicemgr"
)

func TestStaggerOffsetSpreadsAcrossInterval(t *testing.T) {
	const interval = 100 * time.Millisecond
	// 4 targets fan out evenly: 0, 25, 50, 75ms — first immediate, none at a full
	// interval (so nobody collides with the next tick).
	want := []time.Duration{0, 25 * time.Millisecond, 50 * time.Millisecond, 75 * time.Millisecond}
	for i, w := range want {
		if got := staggerOffset(i, len(want), interval); got != w {
			t.Fatalf("staggerOffset(%d,4) = %v, want %v", i, got, w)
		}
	}
	// A single target starts immediately; empty fleets never launch a target.
	if staggerOffset(0, 1, interval) != 0 {
		t.Fatal("single target must start immediately")
	}
}

// TestSchedulerGateWaitsForFirstCycles checks that with gateReady=true the daemon
// stays "starting" until every target (here two watches) has run its first cycle.
func TestSchedulerGateWaitsForFirstCycles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ready := NewReadiness(string(servicemgr.BackendSystemd), 0, 0)
		settling := NewSettling(ready)
		settling.Reset([]string{SettlingWatchKey("a"), SettlingWatchKey("b")})
		var ran atomic.Int32
		mkWatch := func(name string) *Watch {
			return &Watch{
				Name:     name,
				Settling: settling,
				Interval: time.Second, // slow; only the staggered first cycle runs in-window
				Check: checkFunc(func(context.Context) checks.Result {
					ran.Add(1)
					return checks.Result{OK: true}
				}),
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			Scheduler{Interval: 20 * time.Millisecond}.Run(ctx, nil, []*Watch{mkWatch("a"), mkWatch("b")}, ready, 2)
			close(done)
		}()

		// The first cycles are staggered over one interval: a at 0, b halfway.
		synctest.Wait()
		if rep := ready.Report(context.Background()); rep.Ready || ran.Load() != 1 {
			t.Fatalf("gate must hold until b's first cycle: ran=%d %+v", ran.Load(), rep)
		}
		synctest.Sleep(10 * time.Millisecond)
		if rep := ready.Report(context.Background()); !rep.Ready || rep.Status != TargetStateOK {
			t.Fatalf("gate should be ready after both first cycles: %+v", rep)
		}
		cancel()
		<-done
	})
}

// checkFunc adapts a function to checks.Check for tests.
type checkFunc func(context.Context) checks.Result

func (f checkFunc) Name() string                          { return "fn" }
func (f checkFunc) Run(ctx context.Context) checks.Result { return f(ctx) }

// countingChecks returns a worker check function that increments n on each run.
func countingChecks(n *int32) func(context.Context, checks.Deps) map[string]checks.Result {
	return func(context.Context, checks.Deps) map[string]checks.Result {
		atomic.AddInt32(n, 1)
		return nil
	}
}

// runSchedulerUntilDone runs sched over workers until ctxTimeout cancels it,
// failing if it does not return within a generous grace period.
func runSchedulerUntilDone(t *testing.T, sched Scheduler, workers []*Worker, ctxTimeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	done := make(chan struct{})
	go func() {
		sched.Run(ctx, workers, nil, nil, 0)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler did not return after context cancellation")
	}
}

func TestSchedulerRunsCyclesAndShutsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var a, b int32
		workers := []*Worker{
			{Service: "a", Checks: countingChecks(&a)},
			{Service: "b", Checks: countingChecks(&b)},
		}
		runSchedulerUntilDone(t, Scheduler{Interval: 15 * time.Millisecond}, workers, 80*time.Millisecond)

		if atomic.LoadInt32(&a) < 2 || atomic.LoadInt32(&b) < 2 {
			t.Fatalf("workers did not cycle repeatedly: a=%d b=%d", a, b)
		}
	})
}

func TestSchedulerHonorsPerWorkerInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fast, slow int32
		workers := []*Worker{
			{Service: "fast", Interval: 10 * time.Millisecond, Checks: countingChecks(&fast)},
			{Service: "slow", Checks: countingChecks(&slow)}, // no override: uses the global interval
		}
		runSchedulerUntilDone(t, Scheduler{Interval: 100 * time.Millisecond}, workers, 199*time.Millisecond)

		// fast starts at 0 and repeats every 10ms; slow takes the second stagger
		// slot (50ms) and falls back to the 100ms global interval.
		if f, w := atomic.LoadInt32(&fast), atomic.LoadInt32(&slow); f != 20 || w != 2 {
			t.Fatalf("cycles in 199ms: fast=%d slow=%d, want 20 and 2", f, w)
		}
	})
}

func TestSchedulerStartupDelayHoldsBeforeFirstCycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n int32
		workers := []*Worker{
			{Service: "a", Checks: func(context.Context, checks.Deps) map[string]checks.Result {
				atomic.AddInt32(&n, 1)
				return nil
			}},
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			Scheduler{Interval: time.Minute, StartupDelay: time.Hour}.Run(ctx, workers, nil, nil, 0)
			close(done)
		}()

		synctest.Sleep(time.Hour - time.Nanosecond)
		if got := atomic.LoadInt32(&n); got != 0 {
			t.Fatalf("worker cycled during startup delay: got %d cycles, want 0", got)
		}
		synctest.Sleep(time.Nanosecond)
		if got := atomic.LoadInt32(&n); got != 1 {
			t.Fatalf("cycles once the startup delay ended = %d, want 1", got)
		}
		cancel()
		<-done
	})
}

func TestSchedulerStartupDelayInterruptedByShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n atomic.Int32
		workers := []*Worker{
			{Service: "a", Checks: func(context.Context, checks.Deps) map[string]checks.Result {
				n.Add(1)
				return nil
			}},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		done := make(chan struct{})
		go func() {
			Scheduler{Interval: 10 * time.Millisecond, StartupDelay: time.Hour}.Run(ctx, workers, nil, nil, 0)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("scheduler did not return when cancelled during startup delay")
		}

		if got := n.Load(); got != 0 {
			t.Fatalf("worker cycled even though shutdown interrupted the startup delay: got %d", got)
		}
	})
}

func TestSchedulerRunsWatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fired int32
		w := &Watch{
			Name:     "storage-root",
			Check:    stubCheck{name: "storage", ok: true},
			Interval: 15 * time.Millisecond,
			Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error {
				atomic.AddInt32(&fired, 1)
				return nil
			}),
			Hook: HookSpec{Command: []string{"/bin/true"}},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()

		done := make(chan struct{})
		go func() {
			Scheduler{Interval: 15 * time.Millisecond}.Run(ctx, nil, []*Watch{w}, nil, 0)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("scheduler did not return")
		}
		if atomic.LoadInt32(&fired) < 2 {
			t.Fatalf("watch did not cycle repeatedly: %d", fired)
		}
	})
}

func TestSchedulerRunsWatchWithCustomInjectedRunnerVerifiesEnv(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &execxtest.Runner{}
		w := &Watch{
			Name:       "storage-root",
			Check:      stubCheck{name: "storage", ok: true},
			Interval:   10 * time.Millisecond,
			Runner:     OSHookRunner{Runner: fake},
			Hook:       HookSpec{Command: []string{"/bin/custom-hook", "--alert"}, Timeout: 5 * time.Second},
			FireOnFail: false,
		}

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		done := make(chan struct{})
		go func() {
			Scheduler{Interval: 10 * time.Millisecond}.Run(ctx, nil, []*Watch{w}, nil, 0)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(200 * time.Millisecond):
			t.Fatal("scheduler did not stop in time")
		}

		if len(fake.Calls()) == 0 {
			t.Fatal("expected at least one call to custom execx runner from watch hook")
		}
		call := fake.Calls()[0]
		if call.Name != "/bin/custom-hook" || len(call.Args) != 1 || call.Args[0] != "--alert" {
			t.Fatalf("bad argv: %s %v", call.Name, call.Args)
		}
		// Verify specific env from the stub check data
		found := slices.Contains(call.Env, "SERMO_WATCH=storage-root")
		if !found {
			t.Fatalf("custom runner did not receive expected SERMO_WATCH env: %v", call.Env)
		}
	})
}

func TestSchedulerGateCompletesWithInactiveWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ready := NewReadiness(string(servicemgr.BackendSystemd), 1, 0)
		settling := NewSettling(ready)
		settling.Reset([]string{SettlingServiceKey("web")})

		var checksRan int32
		w := &Worker{
			Service:  "web",
			Settling: settling,
			Interval: time.Second,
			CheckDeps: checks.Deps{
				Status: func(context.Context) (servicemgr.Status, error) {
					return servicemgr.StatusInactive, nil
				},
			},
			Checks: func(context.Context, checks.Deps) map[string]checks.Result {
				atomic.AddInt32(&checksRan, 1)
				return nil
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			Scheduler{Interval: 20 * time.Millisecond}.Run(ctx, []*Worker{w}, nil, ready, 1)
			close(done)
		}()

		deadline := time.After(2 * time.Second)
		for {
			if ready.Report(context.Background()).Ready {
				break
			}
			select {
			case <-deadline:
				t.Fatalf("gate never opened for inactive worker (checks ran %d times)", atomic.LoadInt32(&checksRan))
			case <-time.After(5 * time.Millisecond):
			}
		}
		if atomic.LoadInt32(&checksRan) != 0 {
			t.Fatalf("inactive worker ran checks %d times during observe-only, want 0", checksRan)
		}
		cancel()
		<-done
	})
}
