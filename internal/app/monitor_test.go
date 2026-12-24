package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx/execxtest"
	"sermo/internal/metrics"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
)

func TestMonitorReloadPreservesWorkerState(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"services", "run"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	enabled := filepath.Join(dir, "services")

	baseCfg := fmt.Sprintf(`engine:
  runtime: %[2]q
  interval: 100ms
paths:
  services: [%[1]q]

defaults:
  policy: { cooldown: 1m }
`, enabled, filepath.Join(dir, "run"))

	global := filepath.Join(dir, "sermo.yml")
	service := func(name string) string {
		return fmt.Sprintf(`
name: %s
checks:
  ping:
    type: command
    command: ["/bin/true"]
`, name)
	}
	if err := os.WriteFile(global, []byte(baseCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(enabled, "web.yml"), []byte(service("web")), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := loadTestConfig(t, global)
	ready := NewReadiness(string(servicemgr.BackendSystemd), 1, 0)
	deps := Deps{Interval: 100 * time.Millisecond, Now: time.Now, Emit: func(Event) {}, ExecxRunner: &execxtest.Runner{}, Settling: NewSettling(ready)}
	collector := metrics.New(fakeSwapReader{})
	workers, _, _ := BuildWorkers(t.Context(), cfg, deps, collector)
	if len(workers) != 1 {
		t.Fatalf("workers = %d, want 1", len(workers))
	}
	forceWorkerBackendActive(workers)

	t0 := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	workers[0].cycle = 11
	workers[0].State = &rules.RemediationState{
		LastActionAt:   t0,
		RecentActions:  []time.Time{t0, t0.Add(5 * time.Second)},
		CurrentBackoff: 42 * time.Second,
	}
	workers[0].libBaseline = testArtifactBaseline(map[string]string{
		"/etc/web.conf": "123:456789",
	})

	mon := NewMonitor(cfg, deps, Scheduler{Interval: 20 * time.Millisecond}, ready, collector, nil, workers, nil)
	mon.ConfigPath = global
	hermeticMonitor(t, mon)
	mon.Logger = slog.Default()

	ctx := t.Context()
	go mon.Run(ctx)
	waitReady(t, ready)

	if err := os.WriteFile(filepath.Join(enabled, "web.yml"), []byte(service("web")), 0o644); err != nil {
		t.Fatal(err)
	}
	mon.Reload(ctx)

	// Stop the generation so we can safely observe the (possibly new) worker's
	// internal mutable state without racing the scheduler cyclers. Restart
	// afterwards so readiness/shutdown behavior remains realistic for the test.
	mon.stopGenerationLocked(false)
	mon.mu.Lock()
	w := mon.workers[0]
	cycle := w.cycle
	state := w.State
	baseline := baselineFingerprints(w.libBaseline)
	mon.mu.Unlock()
	mon.startGenerationLocked(ctx, false)

	if cycle < 11 {
		t.Fatalf("cycle after reload = %d, want preserved >= 11", cycle)
	}
	// RemediationState is transferred by capture/apply during reload.
	// Recover() (called on healthy cycles with no firing remediation rules) clears
	// CurrentBackoff, so we assert the fields that are stable across a post-reload
	// healthy cycle. The pure unit test TestCaptureAndApplyWorkerState covers the
	// full struct copy including backoff.
	if state == nil || !state.LastActionAt.Equal(t0) || len(state.RecentActions) != 2 {
		t.Fatalf("remediation state after reload = %+v, want preserved LastActionAt=%v and 2 recent actions", state, t0)
	}
	if got := baseline["/etc/web.conf"]; got != "123:456789" {
		t.Fatalf("libBaseline after reload = %v, want preserved", baseline)
	}
}

func TestMonitorReloadRejectsInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"catalog", "services", "run"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	enabled := filepath.Join(dir, "services")
	global := filepath.Join(dir, "sermo.yml")
	valid := fmt.Sprintf(`engine:
  runtime: %[2]q
  interval: 100ms
paths:
  services: [%[1]q]

defaults:
  policy: { cooldown: 1m }
`, enabled, filepath.Join(dir, "run"))
	if err := os.WriteFile(global, []byte(valid), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(enabled, "web.yml"), []byte(`
name: web
checks:
  ping:
    type: command
    command: ["/bin/true"]
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := loadTestConfig(t, global)
	ready := NewReadiness(string(servicemgr.BackendSystemd), 1, 0)
	deps := Deps{Interval: 100 * time.Millisecond, Now: time.Now, Emit: func(Event) {}, ExecxRunner: &execxtest.Runner{}, Settling: NewSettling(ready)}
	collector := metrics.New(fakeSwapReader{})
	workers, _, _ := BuildWorkers(t.Context(), cfg, deps, collector)
	forceWorkerBackendActive(workers)
	const seededCycle = 5
	workers[0].cycle = seededCycle

	mon := NewMonitor(cfg, deps, Scheduler{Interval: 20 * time.Millisecond}, ready, collector, nil, workers, nil)
	mon.ConfigPath = global
	hermeticMonitor(t, mon)
	mon.Logger = slog.Default()

	ctx := t.Context()
	go mon.Run(ctx)
	waitReady(t, ready)

	invalid := fmt.Sprintf(`engine:
  runtime: %[2]q
  interval: notaduration
paths:
  services: [%[1]q]

defaults:
  policy: { cooldown: 1m }
`, enabled, filepath.Join(dir, "run"))
	if err := os.WriteFile(global, []byte(invalid), 0o644); err != nil {
		t.Fatal(err)
	}
	mon.Reload(ctx)

	// Stop briefly for a race-free observation of live worker state: reading
	// worker.cycle while the generation runs would race the cycle increment.
	// The reject path does not replace workers, so the seeded generation keeps
	// running — a replaced generation would reset cycle below the seeded value.
	mon.stopGenerationLocked(false)
	mon.mu.Lock()
	after := mon.workers[0].cycle
	mon.mu.Unlock()
	mon.startGenerationLocked(ctx, false)

	if after < seededCycle {
		t.Fatalf("cycle after rejected reload = %d, want the seeded generation preserved (>= %d)", after, seededCycle)
	}
	if rep := ready.Report(context.Background()); !rep.Ready || rep.Status != TargetStateOK {
		t.Fatalf("readiness = %+v, want ready during rejected reload", rep)
	}
}

func TestReloadConfigCompatibilityRejectsProcessLifetimeChanges(t *testing.T) {
	current := reloadCompatibilityConfig("/run/sermo", "/var/lib/sermo", "current")
	tests := []struct {
		name string
		next *config.Config
		want string
	}{
		{
			name: "unchanged paths",
			next: reloadCompatibilityConfig("/run/sermo", "/var/lib/sermo", "current"),
		},
		{
			name: "runtime changed",
			next: reloadCompatibilityConfig("/run/sermo-next", "/var/lib/sermo", "current"),
			want: "engine.runtime changed; restart sermod",
		},
		{
			name: "state changed",
			next: reloadCompatibilityConfig("/run/sermo", "/var/lib/sermo-next", "current"),
			want: "engine.state changed; restart sermod",
		},
		{
			name: "web auth changed",
			next: reloadCompatibilityConfig("/run/sermo", "/var/lib/sermo", "next"),
			want: "web configuration changed; restart sermod",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := reloadConfigCompatibilityError(current, tt.next); got != tt.want {
				t.Fatalf("reloadConfigCompatibilityError() = %q, want %q", got, tt.want)
			}
		})
	}
}

func reloadCompatibilityConfig(runtime, stateDir, credentialFile string) *config.Config {
	return &config.Config{Global: config.Global{
		Runtime: runtime, State: stateDir,
		Raw: map[string]any{
			config.SectionWeb: map[string]any{config.WebKeyPort: 9797, config.WebKeyPasswordFile: credentialFile},
		},
	}}
}

func TestMonitorApplyConfigUpdatesSchedulerInterval(t *testing.T) {
	current := reloadCompatibilityConfig("/run/sermo", "/var/lib/sermo", "current")
	next := reloadCompatibilityConfig("/run/sermo", "/var/lib/sermo", "current")
	next.Global.Raw[config.SectionEngine] = map[string]any{
		config.EntryKeyInterval: "10s",
	}
	mon := NewMonitor(current, Deps{Interval: time.Minute}, Scheduler{Interval: time.Minute}, nil, nil, nil, nil, nil)
	mon.Logger = slog.Default()

	mon.applyConfig(next)

	if mon.scheduler.Interval != 10*time.Second {
		t.Fatalf("scheduler interval = %s, want 10s", mon.scheduler.Interval)
	}
}

func TestMonitorGenerationRunsDaemonMetricSampler(t *testing.T) {
	reader := &signalingDaemonMetricReader{
		fakeDaemonMetricReader: &fakeDaemonMetricReader{rss: 1024, memTotal: 4096, numCPU: 1, clockTick: 100},
		sampled:                make(chan struct{}),
	}
	sampler := &DaemonMetricSampler{reader: reader, now: time.Now, pid: 42}
	mon := NewMonitor(&config.Config{}, Deps{DaemonMetricSampler: sampler, Interval: time.Hour}, Scheduler{Interval: time.Hour}, nil, nil, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		mon.Run(ctx)
		close(done)
	}()

	select {
	case <-reader.sampled:
	case <-time.After(time.Second):
		t.Fatal("monitor did not start the daemon metric sampler")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("monitor did not stop the daemon metric sampler")
	}
}

func TestMonitorReloadEmptyFleetRestoresSchedulerAndCollector(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	emptyServicesDir := filepath.Join(dir, "empty-services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(emptyServicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(dir, "sermo.yml")
	runtimeDir := filepath.Join(dir, "run")
	initial := fmt.Sprintf(`engine:
  runtime: %[2]q
  interval: 100ms
paths:
  services: [%[1]q]

defaults:
  policy: { cooldown: 1m }
`, servicesDir, runtimeDir)
	if err := os.WriteFile(global, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(servicesDir, "web.yml"), []byte(`
name: web
checks:
  ping:
    type: command
    command: ["/bin/true"]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := loadTestConfig(t, global)
	ready := NewReadiness(string(servicemgr.BackendSystemd), 1, 0)
	deps := Deps{Interval: 100 * time.Millisecond, SystemFreshness: 50 * time.Millisecond, Now: time.Now, Emit: func(Event) {}, ExecxRunner: &execxtest.Runner{}, Settling: NewSettling(ready)}
	collector := metrics.New(fakeSwapReader{})
	collector.SystemFreshness = deps.SystemFreshness
	workers, _, _ := BuildWorkers(t.Context(), cfg, deps, collector)
	forceWorkerBackendActive(workers)
	mon := NewMonitor(cfg, deps, Scheduler{Interval: deps.Interval}, ready, collector, nil, workers, nil)
	mon.ConfigPath = global
	hermeticMonitor(t, mon)
	mon.Logger = slog.Default()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		mon.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitReady(t, ready)

	empty := fmt.Sprintf(`engine:
  runtime: %[2]q
  interval: 10s
paths:
  services: [%[1]q]

defaults:
  policy: { cooldown: 1m }
`, emptyServicesDir, runtimeDir)
	if err := os.WriteFile(global, []byte(empty), 0o644); err != nil {
		t.Fatal(err)
	}
	mon.Reload(ctx)

	mon.mu.Lock()
	gotInterval := mon.scheduler.Interval
	gotFreshness := mon.deps.SystemFreshness
	mon.mu.Unlock()
	if gotInterval != 100*time.Millisecond || gotFreshness != 50*time.Millisecond {
		t.Fatalf("rollback scheduler/freshness = %s/%s, want 100ms/50ms", gotInterval, gotFreshness)
	}
	if collector.SystemFreshness != 50*time.Millisecond {
		t.Fatalf("collector freshness = %s, want 50ms", collector.SystemFreshness)
	}
}

func forceWorkerBackendActive(workers []*Worker) {
	for _, w := range workers {
		if w == nil {
			continue
		}
		w.CheckDeps.Status = func(context.Context) (servicemgr.Status, error) {
			return servicemgr.StatusActive, nil
		}
	}
}

func waitReady(t *testing.T, ready *Readiness) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if rep := ready.Report(context.Background()); rep.Ready {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("readiness not ready in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMonitorRejectsReloadOutsideRun(t *testing.T) {
	var events []Event
	mon := NewMonitor(&config.Config{}, Deps{Emit: func(event Event) { events = append(events, event) }}, Scheduler{}, nil, nil, nil, nil, nil)
	mon.ConfigPath = filepath.Join(t.TempDir(), "unused.yml")
	hermeticMonitor(t, mon)
	mon.Logger = slog.Default()
	for _, phase := range []string{"before run", "after shutdown"} {
		mon.Reload(t.Context())
		if len(events) != 1 || events[0].Message != "monitor is not running" {
			t.Fatalf("%s: reload events = %+v", phase, events)
		}
		events = nil
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		mon.Run(ctx)
	}
}

// activeGateWorker is a minimal service worker whose backend is active, so its
// first cycle completes startup observation.
func activeGateWorker(name string, settling *Settling, isPaused func() bool) *Worker {
	return &Worker{
		Service:  name,
		Settling: settling,
		Interval: 10 * time.Millisecond,
		IsPaused: isPaused,
		CheckDeps: checks.Deps{
			Status: func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusActive, nil },
		},
		Checks: func(context.Context, checks.Deps) map[string]checks.Result { return nil },
	}
}

// startTestGeneration starts one monitor generation and stops it (marking
// shutdown) when the test ends.
func startTestGeneration(t *testing.T, mon *Monitor, firstBoot bool) {
	t.Helper()
	mon.mu.Lock()
	mon.startGenerationLocked(t.Context(), firstBoot)
	mon.mu.Unlock()
	t.Cleanup(func() {
		mon.mu.Lock()
		mon.stopGenerationLocked(true)
		mon.mu.Unlock()
	})
}

// TestMonitorFirstCycleGateCountsSettlingSnapshot reads the pause state once
// per generation: a service paused when Settling is armed and resumed before
// the gate opens must not count as a first cycle that can never report.
func TestMonitorFirstCycleGateCountsSettlingSnapshot(t *testing.T) {
	ready := NewReadiness(string(servicemgr.BackendSystemd), 2, 0)
	settling := NewSettling(ready)
	var pauseReads atomic.Int32
	// Paused on the first read only: the operator resumes it right after the
	// generation arms Settling.
	resumed := activeGateWorker("resumed", settling, func() bool { return pauseReads.Add(1) == 1 })
	web := activeGateWorker("web", settling, nil)
	mon := NewMonitor(&config.Config{}, Deps{Settling: settling, Interval: 10 * time.Millisecond}, Scheduler{Interval: 10 * time.Millisecond}, ready, nil, nil, []*Worker{resumed, web}, nil)
	startTestGeneration(t, mon, true)

	waitReady(t, ready)
}

// TestMonitorReloadDuringStartupDelay covers a config reload that cancels the
// first generation while it is still in engine.startup_delay: readiness must
// not report shutting_down, and the new generation must wait out what is left
// of the delay and then gate on its first cycles.
func TestMonitorReloadDuringStartupDelay(t *testing.T) {
	const delay = 300 * time.Millisecond
	ready := NewReadiness(string(servicemgr.BackendSystemd), 1, 0)
	settling := NewSettling(ready)
	mon := NewMonitor(&config.Config{}, Deps{Settling: settling, Interval: 10 * time.Millisecond},
		Scheduler{Interval: 10 * time.Millisecond, StartupDelay: delay}, ready, nil, nil,
		[]*Worker{activeGateWorker("web", settling, nil)}, nil)
	start := time.Now()
	startTestGeneration(t, mon, true)

	mon.mu.Lock()
	mon.stopGenerationLocked(false)
	mon.startGenerationLocked(t.Context(), false)
	mon.mu.Unlock()
	if rep := ready.Report(context.Background()); rep.Status != readinessStarting {
		t.Fatalf("readiness after a reload during startup_delay = %+v, want starting", rep)
	}

	waitReady(t, ready)
	if elapsed := time.Since(start); elapsed < delay {
		t.Fatalf("daemon became ready after %s, before startup_delay %s elapsed", elapsed, delay)
	}
}

// TestMonitorReloadRepeatsOnlyAnIncompleteObservation: a reload that cancels a
// service's first cycle leaves its startup observation undone, so the next
// generation observes again before it may act, and a daemon still starting
// waits for it. A completed observation is not repeated, and a ready daemon
// stays ready.
func TestMonitorReloadRepeatsOnlyAnIncompleteObservation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		ready       bool
		completed   bool
		wantObserve bool
		wantReady   bool
	}{
		{name: "cancelled while starting", wantObserve: true},
		{name: "cancelled while ready", ready: true, wantObserve: true, wantReady: true},
		{name: "completed", completed: true, wantReady: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ready := NewReadiness(string(servicemgr.BackendSystemd), 1, 0)
				if tc.ready {
					ready.ExpectFirstCycles(0)
				}
				settling := NewSettling(ready)
				service := func(run func(context.Context)) *Worker {
					w := activeGateWorker("web", settling, nil)
					w.Interval = time.Hour
					w.Checks = func(ctx context.Context, _ checks.Deps) map[string]checks.Result {
						run(ctx)
						return nil
					}
					return w
				}
				old := service(func(ctx context.Context) {
					if !tc.completed {
						<-ctx.Done()
					}
				})
				mon := NewMonitor(&config.Config{}, Deps{Settling: settling, Interval: time.Hour}, Scheduler{Interval: time.Hour}, ready, nil, nil, []*Worker{old}, nil)
				startTestGeneration(t, mon, true)
				synctest.Wait()

				release := make(chan struct{})
				var observing []bool
				next := service(func(context.Context) {
					observing = append(observing, !settling.Observed(SettlingServiceKey("web")))
					<-release
				})
				mon.mu.Lock()
				mon.stopGenerationLocked(false)
				applyWorkerState([]*Worker{next}, captureWorkerState([]*Worker{old}))
				mon.workers = []*Worker{next}
				mon.startGenerationLocked(t.Context(), false)
				mon.mu.Unlock()
				synctest.Wait()
				if !slices.Equal(observing, []bool{tc.wantObserve}) {
					t.Errorf("first cycle after the reload observing = %v, want %t", observing, tc.wantObserve)
				}
				if rep := ready.Report(t.Context()); rep.Ready != tc.wantReady {
					t.Errorf("readiness during that cycle = %+v, want ready=%t", rep, tc.wantReady)
				}
				close(release)
				synctest.Wait()
				if rep := ready.Report(t.Context()); !rep.Ready || !settling.Observed(SettlingServiceKey("web")) {
					t.Errorf("after that cycle = %+v, want the service observed and the daemon ready", rep)
				}
			})
		})
	}
}

// TestMonitorReloadObservesAMetricAddedToAWatch: the metrics of a watch share
// one settling key, and those that were already observed must not vouch for one
// the reload added.
func TestMonitorReloadObservesAMetricAddedToAWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ready := NewReadiness(string(servicemgr.BackendSystemd), 0, 1)
		settling := NewSettling(ready)
		var kept, added []bool // observe-only mode of each cycle
		metric := func(slot string, observing *[]bool) *Watch {
			return &Watch{Name: "uplink", StateSlot: slot, Settling: settling, Cycle: func(ctx context.Context) {
				*observing = append(*observing, observeOnlyCycle(ctx))
			}}
		}
		old := metric("state", &kept)
		mon := NewMonitor(&config.Config{}, Deps{Settling: settling, Interval: time.Second}, Scheduler{Interval: time.Second}, ready, nil, nil, nil, []*Watch{old})
		startTestGeneration(t, mon, true)
		synctest.Wait()

		watches := []*Watch{metric("state", &kept), metric("errors", &added)}
		mon.mu.Lock()
		mon.stopGenerationLocked(false)
		applyWatchState(watches, captureWatchState([]*Watch{old}))
		mon.watches = watches
		mon.startGenerationLocked(t.Context(), false)
		mon.mu.Unlock()
		synctest.Sleep(1900 * time.Millisecond) // two cycles of each metric
		if !slices.Equal(kept, []bool{true, false, false}) || !slices.Equal(added, []bool{true, false}) {
			t.Fatalf("observe-only cycles: kept metric = %v, added metric = %v; want only the first of each", kept, added)
		}
		if rep := ready.Report(t.Context()); !rep.Ready || !settling.Observed(SettlingWatchKey("uplink")) {
			t.Fatalf("after both metrics observed = %+v, want ready and settled", rep)
		}
	})
}
