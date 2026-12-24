package app

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/checks"
	"sermo/internal/servicemgr"
)

func TestReadinessLifecycle(t *testing.T) {
	r := NewReadiness(string(servicemgr.BackendSystemd), 3, 1)

	if rep := r.Report(context.Background()); rep.Ready || rep.Status != readinessStarting {
		t.Fatalf("initial = %+v", rep)
	}

	r.ExpectFirstCycles(0)
	if rep := r.Report(context.Background()); !rep.Ready || rep.Status != TargetStateOK || rep.Services != 3 || rep.Watches != 1 {
		t.Fatalf("ready = %+v", rep)
	}

	r.MarkShuttingDown()
	if rep := r.Report(context.Background()); rep.Ready || rep.Status != readinessShuttingDown {
		t.Fatalf("shutting down = %+v", rep)
	}
}

func TestReadinessFirstCycleGate(t *testing.T) {
	r := NewReadiness(string(servicemgr.BackendSystemd), 2, 0)
	r.ExpectFirstCycles(2)

	rep := r.Report(context.Background())
	if rep.Ready || rep.Status != readinessStarting || rep.Message != "starting: 0/2 monitored targets have reported" {
		t.Fatalf("armed gate = %+v", rep)
	}

	r.markFirstCycle()
	if rep := r.Report(context.Background()); rep.Ready {
		t.Fatalf("should stay starting after 1/2: %+v", rep)
	}
	if rep := r.Report(context.Background()); rep.Message != "starting: 1/2 monitored targets have reported" {
		t.Fatalf("progress message = %q", rep.Message)
	}

	r.markFirstCycle()
	if rep := r.Report(context.Background()); !rep.Ready || rep.Status != TargetStateOK {
		t.Fatalf("should be ready after 2/2: %+v", rep)
	}
}

func TestReadinessGateZeroTargetsReadyImmediately(t *testing.T) {
	r := NewReadiness(string(servicemgr.BackendSystemd), 0, 0)
	r.ExpectFirstCycles(0)
	if rep := r.Report(context.Background()); !rep.Ready {
		t.Fatalf("zero targets must be ready immediately: %+v", rep)
	}
}

func TestReadinessGateIgnoredOnceReady(t *testing.T) {
	r := NewReadiness(string(servicemgr.BackendSystemd), 1, 0)
	r.ExpectFirstCycles(0)
	// A config reload re-arms the gate with the new generation's pending targets;
	// a daemon that is already ready must stay ready.
	r.ExpectFirstCycles(3)
	if rep := r.Report(context.Background()); !rep.Ready {
		t.Fatalf("reload must not re-gate a ready daemon: %+v", rep)
	}
}

func TestReadinessGateDoesNotUndoShutdown(t *testing.T) {
	r := NewReadiness(string(servicemgr.BackendSystemd), 1, 0)
	r.ExpectFirstCycles(1)
	r.MarkShuttingDown()
	// A late first-cycle signal (or a reload re-arming the gate) must not revive
	// the daemon.
	r.markFirstCycle()
	r.ExpectFirstCycles(0)
	if rep := r.Report(context.Background()); rep.Ready || rep.Status != readinessShuttingDown {
		t.Fatalf("shutdown must stick: %+v", rep)
	}
}

func TestSchedulerMarksReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ready := NewReadiness(string(servicemgr.BackendSystemd), 1, 0)
		settling := NewSettling(ready)
		settling.Reset([]string{SettlingServiceKey("a")})
		workers := []*Worker{
			{
				Service:  "a",
				Settling: settling,
				CheckDeps: checks.Deps{
					Status: func(context.Context) (servicemgr.Status, error) {
						return servicemgr.StatusActive, nil
					},
				},
				Checks: func(context.Context, checks.Deps) map[string]checks.Result { return nil },
			},
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			Scheduler{Interval: 10 * time.Millisecond, StartupDelay: 40 * time.Millisecond}.Run(ctx, workers, nil, ready, 1)
			close(done)
		}()

		synctest.Sleep(39 * time.Millisecond)
		if rep := ready.Report(context.Background()); rep.Ready {
			t.Fatalf("should not be ready during startup delay: %+v", rep)
		}

		synctest.Sleep(time.Millisecond)
		if rep := ready.Report(context.Background()); !rep.Ready {
			t.Fatalf("should be ready after startup delay: %+v", rep)
		}

		cancel()
		<-done
		ready.MarkShuttingDown()
		if rep := ready.Report(context.Background()); rep.Ready || rep.Status != readinessShuttingDown {
			t.Fatalf("after shutdown = %+v", rep)
		}
	})
}
