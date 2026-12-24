package app

import (
	"context"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx/execxtest"
	"sermo/internal/metrics"
	"sermo/internal/severity"
)

func TestCheckCatalogCycles(t *testing.T) {
	tree := map[string]any{"checks": map[string]any{
		"fast":    map[string]any{"type": "tcp"},                        // no interval -> every cycle
		"slow":    map[string]any{"type": "command", "interval": "30m"}, // 60 cycles
		"sub":     map[string]any{"type": "http", "interval": "10s"},    // below resolution
		"nonmult": map[string]any{"type": "http", "interval": "45s"},    // not a multiple
		"large":   map[string]any{"type": "tcp", "interval": "1000h"},   // large but exact multiple of res (pins float precision / scheduling edge)
	}}
	catalog := checkCatalog(tree, 30*time.Second)
	every, warns := catalog.cycles, catalog.warnings

	if _, ok := every["fast"]; ok {
		t.Fatalf("a check with no interval should not be in the map: %v", every)
	}
	if every["slow"] != 60 {
		t.Fatalf("slow every = %d, want 60", every["slow"])
	}
	if every["sub"] != 1 {
		t.Fatalf("sub-resolution every = %d, want 1 (clamped)", every["sub"])
	}
	if every["nonmult"] != 2 { // round(45/30)=2 -> 60s
		t.Fatalf("nonmult every = %d, want 2", every["nonmult"])
	}
	if every["large"] != 120000 {
		t.Fatalf("large every = %d, want 120000", every["large"])
	}
	if catalog.intervals["sub"] != 30*time.Second || catalog.intervals["nonmult"] != time.Minute || catalog.intervals["fast"] != 30*time.Second {
		t.Fatalf("display intervals differ from worker cadence: %v", catalog.intervals)
	}
	// two warnings: below-resolution and not-a-multiple. (large exact should not add non-multiple warn)
	if len(warns) != 2 {
		t.Fatalf("warnings = %v, want 2 (sub + nonmult)", warns)
	}
}

func TestCheckCatalogCyclesNonPositiveResolution(t *testing.T) {
	// Without a positive resolution, retain raw display intervals and omit
	// scheduling cycles instead of dividing by zero.
	tree := map[string]any{"checks": map[string]any{
		"slow": map[string]any{"type": "command", "interval": "30m"},
	}}
	for _, res := range []time.Duration{0, -time.Second} {
		catalog := checkCatalog(tree, res)
		every, warns := catalog.cycles, catalog.warnings
		if every != nil || warns != nil {
			t.Fatalf("resolution %s: got every=%v warns=%v, want nil,nil", res, every, warns)
		}
	}
}

func TestDueChecks(t *testing.T) {
	built := []checks.Built{
		{Check: stubCheck{name: "fast"}},
		{Check: stubCheck{name: "slow"}},
	}
	every := map[string]int{"slow": 3} // fast defaults to every cycle

	dueNames := func(cycle int) []string {
		var out []string
		for _, b := range dueChecks(cycle, built, every, map[string]checks.Result{"fast": {}, "slow": {}}) {
			out = append(out, b.Check.Name())
		}
		return out
	}

	// fast runs every cycle; slow runs on cycles 1, 4, 7, …
	if got := dueNames(1); len(got) != 2 {
		t.Fatalf("cycle 1 should run all checks, got %v", got)
	}
	if got := dueNames(2); len(got) != 1 || got[0] != "fast" {
		t.Fatalf("cycle 2 should run only fast, got %v", got)
	}
	if got := dueNames(3); len(got) != 1 || got[0] != "fast" {
		t.Fatalf("cycle 3 should run only fast, got %v", got)
	}
	if got := dueNames(4); len(got) != 2 {
		t.Fatalf("cycle 4 should run fast and slow again, got %v", got)
	}
}

func TestDueChecksRunsUncachedIntervalCheck(t *testing.T) {
	built := []checks.Built{
		{Check: stubCheck{name: "fast"}},
		{Check: stubCheck{name: "slow"}},
	}
	every := map[string]int{"slow": 60}
	cache := map[string]checks.Result{
		"fast": {Check: "fast", OK: true},
	}

	var got []string
	for _, b := range dueChecks(42, built, every, cache) {
		got = append(got, b.Check.Name())
	}
	if len(got) != 2 || got[0] != "fast" || got[1] != "slow" {
		t.Fatalf("due checks on cold cache = %v, want [fast slow]", got)
	}
}

func TestPausedCyclesAdvanceCheckInterval(t *testing.T) {
	built := []checks.Built{
		{Check: stubCheck{name: "fast"}},
		{Check: stubCheck{name: "slow"}},
	}
	every := map[string]int{"slow": 3}
	cache := map[string]checks.Result{}

	paused := true
	var slowRan bool
	w := &Worker{IsPaused: func() bool { return paused }}
	w.Checks = func(_ context.Context, _ checks.Deps) map[string]checks.Result {
		for _, b := range dueChecks(w.cycle, built, every, map[string]checks.Result{"fast": {}, "slow": {}}) {
			if b.Check.Name() == "slow" {
				slowRan = true
			}
		}
		return cache
	}

	for range 2 {
		w.RunCycle(context.Background())
	}
	if w.cycle != 2 {
		t.Fatalf("after two paused ticks cycle = %d, want 2", w.cycle)
	}

	paused = false
	slowRan = false
	w.RunCycle(context.Background()) // cycle 3: only fast
	if slowRan {
		t.Fatal("slow check must not run on cycle 3 after two paused ticks")
	}

	slowRan = false
	w.RunCycle(context.Background()) // cycle 4: fast and slow
	if !slowRan {
		t.Fatal("slow check must run on cycle 4 to stay aligned with the scheduler")
	}
}

func TestWorkerChecksPreserveStateAcrossCycles(t *testing.T) {
	runner := execxtest.Outputs("v1\n", "v1\n", "v2\n")
	tree := map[string]any{
		"processes": map[string]any{},
		"checks": map[string]any{
			"version": map[string]any{
				"type":      "command",
				"command":   []any{"sermo-version"},
				"on_change": true,
			},
		},
	}
	w, _, warnings := buildWorker(t.Context(), "svc", "svc.service", tree, Deps{
		Manager:        fakeManager{},
		Runtime:        t.TempDir(),
		DefaultTimeout: time.Second,
		ExecxRunner:    runner,
	}, nil)
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	var latest checks.Result
	w.Publish = func(cache map[string]checks.Result, _ map[string]bool) {
		latest = cache["version"]
	}
	for range 3 {
		w.RunCycle(context.Background())
	}

	if len(runner.Calls()) != 3 {
		t.Fatalf("runner calls = %d, want 3", len(runner.Calls()))
	}
	if latest.OK {
		t.Fatalf("third cycle should detect changed output, got %+v", latest)
	}
	if got, _ := latest.Data["old"].(string); got != "v1" {
		t.Fatalf("old output = %q, want v1", got)
	}
	if got, _ := latest.Data["new"].(string); got != "v2" {
		t.Fatalf("new output = %q, want v2", got)
	}
}

func TestWorkerCheckSetUsesCurrentCycleMetrics(t *testing.T) {
	section := map[string]any{
		"cpu": map[string]any{
			"type":  "metric",
			"name":  "cpu",
			"op":    ">",
			"value": "50",
		},
	}
	built, warnings, setMetrics := buildWorkerCheckSet(section, checks.Deps{Service: "svc"}, true)
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(built) != 1 {
		t.Fatalf("built checks = %d, want 1", len(built))
	}

	reader := func(value float64) checks.MetricReader {
		return func(scope, name string) (metrics.Reading, bool) {
			if scope != "service" || name != "cpu" {
				return metrics.Reading{}, false
			}
			return metrics.Reading{Absolute: value, HasAbsolute: true, Ready: true}, true
		}
	}
	setMetrics(reader(10))
	if res := built[0].Check.Run(context.Background()); res.OK {
		t.Fatalf("10 > 50 should not fire: %+v", res)
	}
	setMetrics(reader(90))
	if res := built[0].Check.Run(context.Background()); !res.OK {
		t.Fatalf("90 > 50 should fire with current cycle metrics: %+v", res)
	}
	setMetrics(nil)
	if res := built[0].Check.Run(context.Background()); res.OK {
		t.Fatalf("nil cycle metrics should not fire: %+v", res)
	}
}

// A check starved by a host stall keeps its previous result for one cycle, as
// a reused rather than fresh observation; a second starved cycle in a row is
// reported, and a check that runs again clears the grace.
func TestWorkerCheckRunnerGracesOneStarvedCycle(t *testing.T) {
	starved := checks.Result{Check: "scripted", Unavailable: true, NotStarted: true, Message: "check not started: wait for check slot: context deadline exceeded"}
	healthy := checks.Result{Check: "scripted", OK: true, Message: "ok"}
	check := &scriptedCheck{results: []checks.Result{healthy, starved, starved, healthy, starved}}
	worker := &Worker{}
	run := workerCheckRunner(worker, []checks.Built{{Check: check}}, nil, 1, nil, func(checks.MetricReader) {})
	cycle := func() checks.Result {
		t.Helper()
		worker.cycle++
		return run(t.Context(), checks.Deps{})["scripted"]
	}

	cycle()
	if got := cycle(); !got.OK || worker.cycleRan["scripted"] {
		t.Fatalf("first starved cycle = %+v, ran = %v; want the previous result reused", got, worker.cycleRan)
	}
	if got := cycle(); !got.NotStarted || !worker.cycleRan["scripted"] {
		t.Fatalf("second starved cycle = %+v, ran = %v; want it reported", got, worker.cycleRan)
	}
	cycle()
	if got := cycle(); !got.OK || worker.cycleRan["scripted"] {
		t.Fatalf("starved cycle after a recovery = %+v, ran = %v; want a fresh grace", got, worker.cycleRan)
	}
}

type renamedCheck struct {
	checks.Check
	name string
}

func (c renamedCheck) Name() string { return c.name }

// A starved check had its attempt this cycle: neither a waiting refusal nor a
// gate that opened runs it again before the next one, which would spend its
// grace and a second wait for a slot in the same stall.
func TestWorkerCheckRunnerDoesNotRepeatAStarvedCheckInItsCycle(t *testing.T) {
	const name = config.ConfigurationCheckName
	starved := checks.Result{Check: name, Unavailable: true, NotStarted: true}
	healthy := checks.Result{Check: name, OK: true}
	for _, tc := range []struct {
		name  string
		setup func(*Worker)
	}{
		{name: "refusal waiting", setup: func(w *Worker) {
			w.refusedRemediations = map[string]remediationRefusal{"restart": {configPreflight: true, retryAt: t0.Add(time.Hour)}}
		}},
		{name: "gate reopened", setup: func(w *Worker) { w.Gates = map[string]CheckGate{name: {}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := &scriptedCheck{results: []checks.Result{healthy, starved, healthy}}
			worker := &Worker{Now: func() time.Time { return t0 }}
			run := workerCheckRunner(worker, []checks.Built{{Check: renamedCheck{Check: check, name: name}}}, nil, 1, nil, func(checks.MetricReader) {})
			worker.cycle++
			cache := run(t.Context(), checks.Deps{})
			tc.setup(worker)
			if len(worker.Gates) > 0 {
				cache[name] = checks.Result{Check: name, OK: true, Skipped: true}
			}
			worker.cycle++
			run(t.Context(), checks.Deps{})
			if check.calls != 2 || worker.cycleRan[name] || !worker.configurationRecheckAt.IsZero() {
				t.Fatalf("runs = %d, ran = %v, recheck at = %v; want one attempt in the starved cycle and no recheck spent", check.calls, worker.cycleRan, worker.configurationRecheckAt)
			}
		})
	}
}

// One host stall starves many checks within seconds: the daemon announces the
// episode once, and again only after a quiet period with no starved check.
func TestCheckStarvationNoticeOncePerEpisode(t *testing.T) {
	var events []Event
	now := time.Date(2026, 10, 20, 15, 7, 0, 0, time.UTC)
	notice := checkStarvationNotice(func(e Event) { events = append(events, e) }, 8, func() time.Time { return now })

	for range 200 {
		notice()
		now = now.Add(time.Second)
	}
	if len(events) != 1 || events[0].Severity != severity.Warning || !events[0].Notice {
		t.Fatalf("events = %+v, want one warning notice for the stall", events)
	}
	now = now.Add(checkStarvationQuiet)
	notice()
	if len(events) != 2 {
		t.Fatalf("events = %d, want a new notice after a quiet period", len(events))
	}
}
