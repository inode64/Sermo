package app

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/execx/execxtest"
	"sermo/internal/metrics"
	"sermo/internal/notify"
	"sermo/internal/process"
)

// fakeProcSampler returns a scripted sequence of samples, one per cycle. An
// entry in failCycles (aligned with cycles) marks a cycle whose process list
// could not be read, exercising the transient-failure path.
type fakeProcSampler struct {
	cycles     [][]ProcInfo
	failCycles []bool
	i          int
}

func (f *fakeProcSampler) Sample(ProcMatch) ([]ProcInfo, bool) {
	if f.i >= len(f.cycles) {
		if len(f.cycles) == 0 {
			return nil, true
		}
		return f.cycles[len(f.cycles)-1], true
	}
	idx := f.i
	out := f.cycles[idx]
	f.i++
	if idx < len(f.failCycles) && f.failCycles[idx] {
		return nil, false
	}
	return out, true
}

type procHarness struct {
	fired  []map[string]string
	events []Event
	clock  time.Time
}

func TestProcSamplerBuilderKeepsUserLookup(t *testing.T) {
	lookup := process.DefaultUserLookup()
	configured := procSamplerFromDeps(Deps{UserLookup: lookup})
	sampler, ok := configured.(osProcSampler)
	if !ok {
		t.Fatalf("fallback sampler = %T, want osProcSampler", configured)
	}
	if sampler.userLookup != lookup {
		t.Fatal("fallback sampler did not retain the configured user lookup")
	}
}

func (h *procHarness) watcher(cond procCond, sampler ProcSampler) *procWatcher {
	return &procWatcher{
		name:  "pw",
		match: ProcMatch{Name: "worker"},
		cond:  cond,
		hook:  HookSpec{Command: []string{"/bin/true"}},
		runner: HookRunnerFunc(func(_ context.Context, _ []string, env map[string]string, _ time.Duration) error {
			h.fired = append(h.fired, env)
			return nil
		}),
		emit:    func(e Event) { h.events = append(h.events, e) },
		now:     func() time.Time { return h.clock },
		sampler: sampler,
	}
}

func (h *procHarness) tick(w *procWatcher, advance time.Duration) {
	h.clock = h.clock.Add(advance)
	w.runCycle(context.Background())
}

// TestProcWatchMinAgeUsesProcessStartTime pins that `for` measures the process's
// own age: a process that was already older than the window when the daemon
// first sampled it fires on that first cycle, instead of waiting another full
// window as it did when the age was counted from the first observation.
func TestProcWatchMinAgeUsesProcessStartTime(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	cases := []struct {
		name      string
		startTime time.Time
		wantFires int
		wantAge   string
	}{
		{name: "older than window fires immediately", startTime: now.Add(-2 * time.Hour), wantFires: 1, wantAge: "7200"},
		{name: "younger than window waits", startTime: now.Add(-time.Minute), wantFires: 0},
		{name: "unreadable start time falls back to first sight", startTime: time.Time{}, wantFires: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &procHarness{clock: now}
			s := &fakeProcSampler{cycles: [][]ProcInfo{{{PID: 42, StartTime: tc.startTime}}}}
			w := h.watcher(procCond{minAge: 90 * time.Minute}, s)

			h.tick(w, 0)

			if len(h.fired) != tc.wantFires {
				t.Fatalf("fired %d times, want %d", len(h.fired), tc.wantFires)
			}
			if tc.wantAge != "" && h.fired[0][sermoEnvAgeSeconds] != tc.wantAge {
				t.Fatalf("SERMO_AGE_SECONDS = %q, want %q", h.fired[0][sermoEnvAgeSeconds], tc.wantAge)
			}
		})
	}
}

// TestProcWatchStartTicksChangeResetsState pins PID reuse: a recycled PID that is
// never seen as gone must not inherit its predecessor's age or edge state.
func TestProcWatchStartTicksChangeResetsState(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	old := ProcInfo{PID: 42, StartTicks: 500, StartTime: now.Add(-2 * time.Hour)}
	reused := ProcInfo{PID: 42, StartTicks: 900, StartTime: now.Add(time.Second)}
	h := &procHarness{clock: now}
	s := &fakeProcSampler{cycles: [][]ProcInfo{{old}, {reused}, {reused}}}
	w := h.watcher(procCond{minAge: 90 * time.Minute}, s)

	h.tick(w, 0)              // the old process is over the window -> fires
	h.tick(w, 30*time.Second) // the successor is seconds old -> must not stay fired
	if len(h.fired) != 1 {
		t.Fatalf("fired %d times, want 1", len(h.fired))
	}
	h.clock = h.clock.Add(2 * time.Hour) // the successor now crosses the window itself
	w.runCycle(context.Background())
	if len(h.fired) != 2 {
		t.Fatalf("recycled PID fired %d times, want 2 (state must re-arm)", len(h.fired))
	}
}

// TestProcWatchGoneFiresOnPIDReuse pins that a recycled PID still reports the
// disappearance it hides: the number stays in the sample, so the sweep over
// absent PIDs never sees it, yet the process the watch tracked is gone.
func TestProcWatchGoneFiresOnPIDReuse(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	old := ProcInfo{PID: 42, StartTicks: 500, StartTime: now.Add(-time.Hour)}
	successor := ProcInfo{PID: 42, StartTicks: 900, StartTime: now}
	h := &procHarness{clock: now}
	s := &fakeProcSampler{cycles: [][]ProcInfo{{old}, {successor}}}
	w := h.watcher(procCond{onGone: true}, s)

	h.tick(w, 0)
	h.tick(w, 30*time.Second)

	if len(h.fired) != 1 {
		t.Fatalf("fired %d times, want 1 gone for the replaced process", len(h.fired))
	}
	if got := h.fired[0][sermoEnvChange]; got != procChangeGone {
		t.Fatalf("SERMO_CHANGE = %q, want %q", got, procChangeGone)
	}
	if got := h.fired[0][sermoEnvAgeSeconds]; got != "3630" {
		t.Fatalf("SERMO_AGE_SECONDS = %q, want the replaced process's own lifetime %q", got, "3630")
	}
}

// TestProcWatchClockStepKeepsProcessIdentity pins that a wall-clock step is not
// mistaken for PID reuse. The boot time is re-derived from the wall clock, so a
// step (chronyd, or a `makestep` watch) moves every process's derived start time
// without any process restarting; identity comes from the boot-clock ticks, which
// do not move, so the edge state must survive and the hook must not fire twice.
func TestProcWatchClockStepKeepsProcessIdentity(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	const step = 10 * time.Minute
	before := ProcInfo{PID: 42, StartTicks: 500, StartTime: now.Add(-2 * time.Hour)}
	after := ProcInfo{PID: 42, StartTicks: 500, StartTime: now.Add(-2*time.Hour + step)}
	h := &procHarness{clock: now}
	s := &fakeProcSampler{cycles: [][]ProcInfo{{before}, {after}, {after}}}
	w := h.watcher(procCond{minAge: 90 * time.Minute}, s)

	h.tick(w, 0)              // over the window -> fires once
	h.tick(w, 30*time.Second) // clock steps; still over the window, same process
	h.tick(w, 30*time.Second)

	if len(h.fired) != 1 {
		t.Fatalf("fired %d times, want 1 (a clock step is not PID reuse)", len(h.fired))
	}
}

// TestProcWatchGoneAgeUsesProcessStartTime pins that the `gone` event reports the
// process's own lifetime, not how long the daemon watched it.
func TestProcWatchGoneAgeUsesProcessStartTime(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	h := &procHarness{clock: now}
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 42, StartTime: now.Add(-3 * time.Hour)}},
		{},
	}}
	w := h.watcher(procCond{onGone: true}, s)

	h.tick(w, 0)
	h.tick(w, time.Minute)

	if len(h.fired) != 1 {
		t.Fatalf("gone fired %d times, want 1", len(h.fired))
	}
	if got := h.fired[0][sermoEnvAgeSeconds]; got != "10860" {
		t.Fatalf("SERMO_AGE_SECONDS = %q, want %q", got, "10860")
	}
}

func TestProcWatchMinAgeEdge(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 42}}, {{PID: 42}}, {{PID: 42}}, {{PID: 42}},
	}}
	w := h.watcher(procCond{minAge: 90 * time.Second}, s)

	h.tick(w, 0)              // first sight, age 0
	h.tick(w, 30*time.Second) // age 30
	if len(h.fired) != 0 {
		t.Fatalf("fired before min age: %d", len(h.fired))
	}
	h.tick(w, 60*time.Second) // age 90 -> crosses, fire once
	h.tick(w, 60*time.Second) // age 150 -> still over, no re-fire (edge)
	if len(h.fired) != 1 {
		t.Fatalf("min-age fired %d times, want 1", len(h.fired))
	}
	if h.fired[0]["SERMO_PID"] != "42" {
		t.Fatalf("missing/var pid: %v", h.fired[0])
	}
}

func TestProcWatchSummaryUsesObservedThresholdValue(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	w := h.watcher(procCond{memOp: ">", memValue: 1000}, &fakeProcSampler{cycles: [][]ProcInfo{{{PID: 42, RSS: 2000, HasRSS: true}}}})
	w.summary = "worker memory ${value}, limit ${memory.value}"
	w.check = map[string]any{metrics.MetricMemory: map[string]any{checks.CheckKeyValue: 1000}}

	h.tick(w, 0)

	const want = "worker memory 2,000, limit 1,000"
	if len(h.fired) != 1 || h.fired[0][sermoEnvMessage] != want {
		t.Fatalf("hook env = %v, want summary %q", h.fired, want)
	}
}

func TestProcWatchPublishesSnapshot(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{{
		{PID: 42, CPUTicks: 20, HasCPU: true, RSS: 100, HasRSS: true, IOBytes: 500, HasIO: true},
		{PID: 7, CPUTicks: 30, HasCPU: true, RSS: 200, HasRSS: true},
	}}}
	w := h.watcher(procCond{memOp: ">", memValue: 500}, s)
	w.match.User = "apache"
	var got checks.Result
	w.publish = func(watch, checkType string, res checks.Result) {
		if watch != "pw" || checkType != checks.CheckTypeProcess {
			t.Fatalf("publish target = %s/%s", watch, checkType)
		}
		got = res
	}

	h.tick(w, 0)

	if !got.OK || got.Data[watchReadingFieldProcess] != "worker" || got.Data[watchReadingFieldUser] != "apache" {
		t.Fatalf("published process snapshot = %+v", got)
	}
	if got.Data[watchReadingFieldMatches] != 2 || got.Data[checks.DataKeyPIDs] != "7, 42" {
		t.Fatalf("snapshot process list = %+v", got.Data)
	}
	if got.Data[watchReadingFieldRSS] != uint64(300) || got.Data[watchReadingFieldCPUTicks] != uint64(50) || got.Data[metrics.MetricIO] != uint64(500) {
		t.Fatalf("snapshot counters = %+v", got.Data)
	}
}

func TestProcWatchPublishesSampleFailure(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{{}}, failCycles: []bool{true}}
	w := h.watcher(procCond{onGone: true}, s)
	var got checks.Result
	w.publish = func(_, _ string, res checks.Result) { got = res }

	h.tick(w, 0)

	if got.OK || got.Message == "" || got.Data[watchReadingFieldProcess] != "worker" {
		t.Fatalf("sample failure snapshot = %+v", got)
	}
}

func TestProcWatchMemoryThreshold(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 7, RSS: 100, HasRSS: true}}, // below
		{{PID: 7, RSS: 900, HasRSS: true}}, // crosses
		{{PID: 7, RSS: 950, HasRSS: true}}, // still over -> no re-fire
		{{PID: 7, RSS: 100, HasRSS: true}}, // drops -> re-arm
		{{PID: 7, RSS: 900, HasRSS: true}}, // crosses again -> fire
	}}
	w := h.watcher(procCond{memOp: ">", memValue: 500}, s)
	for range 5 {
		h.tick(w, time.Second)
	}
	if len(h.fired) != 2 {
		t.Fatalf("memory threshold fired %d times, want 2", len(h.fired))
	}
	if h.fired[0]["SERMO_MEMORY"] != "900" {
		t.Fatalf("unexpected memory env: %v", h.fired[0])
	}
}

func TestProcWatchObserveOnlySkipsFire(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 7, RSS: 900, HasRSS: true}},
		{{PID: 7, RSS: 900, HasRSS: true}},
	}}
	w := h.watcher(procCond{memOp: ">", memValue: 500}, s)

	w.runCycle(withObserveOnly(context.Background(), true))
	if len(h.fired) != 0 {
		t.Fatalf("observe-only cycle fired %d times, want 0", len(h.fired))
	}
	h.tick(w, time.Second)
	if len(h.fired) != 1 {
		t.Fatalf("second cycle fired %d times, want 1", len(h.fired))
	}
}

func TestProcWatchDryRunSkipsHookAndNotify(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	n := &fakeNotifier{name: "ops"}
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 7, RSS: 900, HasRSS: true}},
	}}
	w := h.watcher(procCond{memOp: ">", memValue: 500}, s)
	w.notifiers = []notify.Notifier{n}
	w.dryRun = true

	h.tick(w, time.Second)

	if len(h.fired) != 0 {
		t.Fatalf("dry-run must not execute hook, fired=%v", h.fired)
	}
	if len(n.msgs) != 0 {
		t.Fatalf("dry-run must not notify, got %d messages", len(n.msgs))
	}
	if got := kinds(h.events); !slices.Equal(got, []string{eventKindFiring, eventKindDryRun}) {
		t.Fatalf("events = %v, want the finding and one dry-run", got)
	}
}

// Every matching process is recorded, once, whatever the watch does about it: no
// recovery closes it, so the event is a notice.
func TestProcWatchRecordsEachFindingOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*procWatcher)
		want []string
	}{
		{"alert only", func(w *procWatcher) { w.hook = HookSpec{} }, []string{eventKindFiring}},
		{"alert only, dry run", func(w *procWatcher) { w.hook, w.dryRun = HookSpec{}, true }, []string{eventKindFiring}},
		{"hook", func(*procWatcher) {}, []string{eventKindFiring, eventKindHook}},
		{"hook, dry run", func(w *procWatcher) { w.dryRun = true }, []string{eventKindFiring, eventKindDryRun}},
		{"hook, panic mode", func(w *procWatcher) { w.inPanic = func() bool { return true } }, []string{eventKindFiring, eventKindPanicSuppressed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &procHarness{clock: time.Unix(1_000_000, 0)}
			w := h.watcher(procCond{memOp: ">", memValue: 500}, fixedSampler{infos: []ProcInfo{{PID: 7, RSS: 900, HasRSS: true}}, ok: true})
			tc.set(w)
			for range 3 {
				h.tick(w, time.Second)
			}
			if got := kinds(h.events); !slices.Equal(got, tc.want) {
				t.Fatalf("events = %v, want %v", got, tc.want)
			}
			if !h.events[0].Notice {
				t.Fatalf("event = %+v, want a notice", h.events[0])
			}
		})
	}
}

// A process list that could not be read is a cycle without an answer, not a host
// where nothing matches: the watch says so, whatever its summary renders.
func TestProcWatchUnreadListIsUnavailable(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	w := h.watcher(procCond{onGone: true}, fixedSampler{ok: false})
	w.summary = "${matches} workers"
	var published checks.Result
	w.publish = func(_, _ string, result checks.Result) { published = result }
	h.tick(w, time.Second)
	if published.Observation() != checks.ObservationUnavailable || published.Message != "process worker: sample unavailable" || len(h.events) != 0 {
		t.Fatalf("published = %+v events = %+v, want the failed read as unavailable", published, h.events)
	}
}

// procCounters scripts the counters of one process per cycle: a zero reading is
// one that failed.
type procCounters struct {
	cpu, rss []uint64
}

func (procCounters) StartTicks(int) (uint64, bool) { return 100, true }
func (procCounters) ProcessStart(int) (uint64, time.Time, bool) {
	return 100, time.Unix(100, 0), true
}
func (procCounters) ProcessIO(int) (uint64, uint64, bool) { return 0, 0, false }
func (c *procCounters) ProcessCPU(int) (uint64, bool)     { return nextReading(&c.cpu) }
func (c *procCounters) ProcessRSS(int) (uint64, bool)     { return nextReading(&c.rss) }

func nextReading(script *[]uint64) (uint64, bool) {
	if len(*script) == 0 {
		return 0, false
	}
	value := (*script)[0]
	*script = (*script)[1:]
	return value, value != 0
}

// A counter that could not be read says nothing: neither the lifetime CPU after
// a failed read nor a memory of zero may fire the watch, and so signal.
func TestProcWatchIgnoresUnreadCounters(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cond     procCond
		counters procCounters
	}{
		// Five ticks per cycle after hours of accumulated CPU: an idle process.
		{"CPU", procCond{cpuOp: ">", cpuValue: 80}, procCounters{cpu: []uint64{14_400_000, 0, 14_400_010, 14_400_015}}},
		{"memory", procCond{memOp: "<", memValue: 1 << 20}, procCounters{rss: []uint64{1 << 30, 0, 1 << 30, 1 << 30}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &procHarness{clock: time.Unix(1_000_000, 0)}
			w := h.watcher(tc.cond, osProcSampler{
				userLookup: process.DefaultUserLookup(),
				host: serviceOwnershipReader{
					42: {PID: 42, PPID: 1, StartTicks: 100, StartTicksOK: true, Exe: "/usr/bin/worker", ExeOK: true, User: "root"},
				},
				counters: &tc.counters,
			})
			w.match = ProcMatch{Name: "/usr/bin/worker"}
			for range 4 {
				h.tick(w, 30*time.Second)
			}
			if len(w.state) != 1 || len(h.fired) != 0 {
				t.Fatalf("tracked %d processes and fired %v, want one that never fires", len(w.state), h.fired)
			}
		})
	}
}

func TestProcWatchCPURateNotReadyFirstCycle(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	// 1 CPU second across 1 wall second; NumCPU may vary, so use a high enough
	// jump that even on many cores it crosses a low threshold. With Δticks=100
	// (1s of CPU) over 1s wall on N cpus => 100/N %. Use threshold > 0 and few
	// cores is not guaranteed, so assert "fires once it has two samples" with a
	// 0-threshold instead of an absolute percentage.
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 9, CPUTicks: 0, HasCPU: true}},
		{{PID: 9, CPUTicks: 100, HasCPU: true}},
		{{PID: 9, CPUTicks: 100, HasCPU: true}}, // no CPU used -> 0% -> below, re-arm
		{{PID: 9, CPUTicks: 300, HasCPU: true}}, // uses CPU again
	}}
	w := h.watcher(procCond{cpuOp: ">", cpuValue: 0}, s)
	h.tick(w, time.Second) // first sight: no rate -> no fire even though configured
	if len(h.fired) != 0 {
		t.Fatalf("cpu fired on first cycle without a rate: %d", len(h.fired))
	}
	h.tick(w, time.Second) // rate computable, >0 -> fire
	h.tick(w, time.Second) // 0% -> re-arm
	h.tick(w, time.Second) // >0 again -> fire
	if len(h.fired) != 2 {
		t.Fatalf("cpu fired %d times, want 2", len(h.fired))
	}
	if _, ok := h.fired[0]["SERMO_CPU"]; !ok {
		t.Fatalf("SERMO_CPU missing from env: %v", h.fired[0])
	}
}

func TestProcWatchCPUPercentUsesHostCPUCount(t *testing.T) {
	at := time.Unix(1_000_000, 0)
	got, ready := cpuPercent(0, 100, true, true, at, at.Add(time.Second))
	if !ready {
		t.Fatal("cpuPercent() not ready")
	}
	want := metrics.PercentScale / float64((metrics.OSReader{}).NumCPU())
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("cpuPercent() = %v, want %v from host CPU count", got, want)
	}
}

func TestProcWatchEventPerPID(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 1, RSS: 100, HasRSS: true}, {PID: 2, RSS: 100, HasRSS: true}},
		{{PID: 1, RSS: 900, HasRSS: true}, {PID: 2, RSS: 900, HasRSS: true}}, // both cross -> 2 fires
	}}
	w := h.watcher(procCond{memOp: ">", memValue: 500}, s)
	h.tick(w, time.Second)
	h.tick(w, time.Second)
	if firing := countEvents(h.events, eventKindFiring); len(h.fired) != 2 || firing != 2 {
		t.Fatalf("want one event/hook per pid (2), got %d fires %d events", len(h.fired), firing)
	}
	pids := map[string]bool{h.fired[0]["SERMO_PID"]: true, h.fired[1]["SERMO_PID"]: true}
	if !pids["1"] || !pids["2"] {
		t.Fatalf("expected a fire per pid, got %v", pids)
	}
}

func TestProcWatchEventUsesReadableAge(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{{{PID: 42, RSS: 100, HasRSS: true}}, {{PID: 42, RSS: 100, HasRSS: true}}}}
	w := h.watcher(procCond{minAge: 25 * time.Hour, memOp: ">", memValue: 50}, s)

	h.tick(w, 0)
	h.tick(w, 25*time.Hour)

	if len(h.events) == 0 || h.events[0].Message != "worker pid 42 matches (age 25h, rss 100 B)" {
		t.Fatalf("process events = %+v", h.events)
	}
}

func TestProcWatchCombinedConditionsAND(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	// memory over threshold throughout, but age only crosses on the 3rd cycle.
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 5, RSS: 900, HasRSS: true}},
		{{PID: 5, RSS: 900, HasRSS: true}},
		{{PID: 5, RSS: 900, HasRSS: true}},
	}}
	w := h.watcher(procCond{minAge: 25 * time.Second, memOp: ">", memValue: 500}, s)
	h.tick(w, 0)              // age 0: memory ok but age not -> no fire
	h.tick(w, 10*time.Second) // age 10: no
	if len(h.fired) != 0 {
		t.Fatalf("fired before both conditions held: %d", len(h.fired))
	}
	h.tick(w, 20*time.Second) // age 30 >=25 AND memory -> fire
	if len(h.fired) != 1 {
		t.Fatalf("combined AND fired %d times, want 1", len(h.fired))
	}
}

func TestProcWatchGoneFires(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sampler    *fakeProcSampler
		ticks      int
		wantFired  int
		wantChange string
	}{
		{
			name: "gone and reappear fire twice",
			sampler: &fakeProcSampler{cycles: [][]ProcInfo{
				{{PID: 11}}, // present, adopt
				{},          // gone -> fire once
				{},          // still gone (state dropped) -> no re-fire
				{{PID: 11}}, // reappears, adopt -> no fire
				{},          // gone again -> fire
			}},
			ticks: 5, wantFired: 2, wantChange: "gone",
		},
		{
			name: "transient read failure does not fire",
			sampler: &fakeProcSampler{
				cycles: [][]ProcInfo{
					{{PID: 11}}, // present, adopt
					{},          // /proc unreadable this cycle -> must NOT fire gone
					{{PID: 11}}, // readable again, still present -> no fire
					{},          // genuinely gone -> fire once
				},
				failCycles: []bool{false, true, false, false},
			},
			ticks: 4, wantFired: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &procHarness{clock: time.Unix(1_000_000, 0)}
			w := h.watcher(procCond{onGone: true}, tc.sampler)
			for range tc.ticks {
				h.tick(w, time.Second)
			}
			if len(h.fired) != tc.wantFired {
				t.Fatalf("gone fired %d times, want %d", len(h.fired), tc.wantFired)
			}
			if tc.wantChange != "" && h.fired[0]["SERMO_CHANGE"] != tc.wantChange {
				t.Fatalf("unexpected gone change: %v", h.fired[0])
			}
			if h.fired[0]["SERMO_PID"] != "11" {
				t.Fatalf("unexpected gone env: %v", h.fired[0])
			}
		})
	}
}

// An upgrade replaces a running process's binary without ending the process:
// its exe stops resolving, which read as the process being gone and took it out
// of the watch's thresholds while it ran on.
func TestProcWatchKeepsTrackingAReplacedBinary(t *testing.T) {
	running := process.Identity{PID: 7, PPID: 1, StartTicks: 100, StartTicksOK: true, Exe: "/usr/sbin/worker", ExeOK: true}
	replaced := running
	replaced.Exe, replaced.ExeOK, replaced.ExePrev = "", false, "/usr/sbin/worker"
	counters := fakeProcCounters{starts: map[int]uint64{7: 100}}

	t.Run("not gone until it exits", func(t *testing.T) {
		h := &procHarness{clock: time.Unix(1_000_000, 0)}
		table := serviceOwnershipReader{7: running}
		w := h.watcher(procCond{onGone: true}, osProcSampler{userLookup: process.DefaultUserLookup(), host: table, counters: counters})
		h.tick(w, time.Minute)
		table[7] = replaced
		h.tick(w, time.Minute)
		if len(h.fired) != 0 {
			t.Fatalf("replacing the binary fired %v", h.fired)
		}
		delete(table, 7)
		h.tick(w, time.Minute)
		if len(h.fired) != 1 || h.fired[0][sermoEnvChange] != procChangeGone {
			t.Fatalf("exit fired %v, want one gone", h.fired)
		}
	})
	t.Run("still measured", func(t *testing.T) {
		h := &procHarness{clock: time.Unix(1_000_000, 0)}
		table := serviceOwnershipReader{7: replaced}
		w := h.watcher(procCond{memOp: ">", memValue: 0}, osProcSampler{userLookup: process.DefaultUserLookup(), host: table, counters: counters})
		h.tick(w, time.Minute)
		if len(h.fired) != 1 {
			t.Fatalf("threshold on a replaced binary fired %d times, want 1", len(h.fired))
		}
	})
}

func TestProcWatchGoneOnlyDoesNotFireOnPresence(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 1, RSS: 9_000_000, HasRSS: true}}, // present with high RSS, but only `gone` is set
		{{PID: 1, RSS: 9_000_000, HasRSS: true}},
	}}
	w := h.watcher(procCond{onGone: true}, s)
	h.tick(w, time.Second)
	h.tick(w, time.Second)
	if len(h.fired) != 0 {
		t.Fatalf("gone-only watch fired on presence: %d", len(h.fired))
	}
}

func TestProcWatchReusedPIDReArms(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 3, RSS: 900, HasRSS: true}}, // crosses -> fire
		{},                                 // pid gone -> state dropped
		{{PID: 3, RSS: 900, HasRSS: true}}, // pid reused, still over -> fire again
	}}
	w := h.watcher(procCond{memOp: ">", memValue: 500}, s)
	for range 3 {
		h.tick(w, time.Second)
	}
	if len(h.fired) != 2 {
		t.Fatalf("reused pid fired %d times, want 2 (re-armed after exit)", len(h.fired))
	}
}

// TestProcWatchWithRealOSHookRunner exercises the real OSHookRunner (execx path)
// in a procWatcher over a scripted runner.
func TestProcWatchWithRealOSHookRunner(t *testing.T) {
	fake := &execxtest.Runner{}
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 42, RSS: 123, HasRSS: true}},
	}}
	// Use real OSHookRunner instead of harness Func to cover execx-backed default.
	w := &procWatcher{
		name:    "pw-real",
		match:   ProcMatch{Name: "worker"},
		cond:    procCond{memOp: ">", memValue: 100},
		hook:    HookSpec{Command: []string{"/usr/local/bin/on-proc"}, Timeout: time.Second},
		runner:  OSHookRunner{Runner: fake},
		now:     func() time.Time { return h.clock },
		emit:    func(e Event) { h.events = append(h.events, e) },
		sampler: s,
	}
	h.tick(w, time.Second)
	if hooks := countEvents(h.events, eventKindHook); hooks != 1 {
		t.Fatalf("expected one hook event via real OSHookRunner, got %d: %v", hooks, h.events)
	}
	if calls := fake.Calls(); len(calls) != 1 || calls[0].Line() != "/usr/local/bin/on-proc" {
		t.Fatalf("hook calls = %+v", calls)
	}
}

func TestProcWatchWithCustomInjectedRunnerVerifiesEnv(t *testing.T) {
	fake := &execxtest.Runner{}
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	s := &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 99, RSS: 1000, HasRSS: true}},
	}}
	w := &procWatcher{
		name:    "pw-custom",
		match:   ProcMatch{Name: "worker", User: "root"},
		cond:    procCond{memOp: ">", memValue: 500},
		hook:    HookSpec{Command: []string{"/usr/bin/notify", "alert"}, Timeout: 42 * time.Second},
		runner:  OSHookRunner{Runner: fake},
		now:     func() time.Time { return h.clock },
		emit:    func(e Event) {},
		sampler: s,
	}
	h.tick(w, time.Second)

	if len(fake.Calls()) != 1 {
		t.Fatalf("expected 1 execx call, got %d", len(fake.Calls()))
	}
	call := fake.Calls()[0]
	if call.Name != "/usr/bin/notify" || len(call.Args) != 1 || call.Args[0] != "alert" {
		t.Fatalf("wrong argv to custom runner: %s %v", call.Name, call.Args)
	}
	hasMem := false
	hasUser := false
	for _, e := range call.Env {
		if e == "SERMO_MEMORY=1000" {
			hasMem = true
		}
		if e == "SERMO_USER=root" {
			hasUser = true
		}
	}
	if !hasMem || !hasUser {
		t.Fatalf("custom runner did not receive expected SERMO_ env from proc data + match: %v", call.Env)
	}
}

type fakeProcCounters struct {
	starts map[int]uint64
	// bootUnknown makes ProcessStart fail as when /proc/stat's boot time is
	// unreadable, while StartTicks still reads the process.
	bootUnknown bool
}

func (c fakeProcCounters) StartTicks(pid int) (uint64, bool) {
	ticks, ok := c.starts[pid]
	return ticks, ok
}

func (c fakeProcCounters) ProcessStart(pid int) (uint64, time.Time, bool) {
	ticks, ok := c.starts[pid]
	if c.bootUnknown {
		return 0, time.Time{}, false
	}
	return ticks, time.Unix(int64(ticks), 0), ok
}
func (fakeProcCounters) ProcessCPU(int) (uint64, bool)        { return 1, true }
func (fakeProcCounters) ProcessRSS(int) (uint64, bool)        { return 1, true }
func (fakeProcCounters) ProcessIO(int) (uint64, uint64, bool) { return 0, 0, true }

// A cycle served from the shared snapshot keeps only processes whose live
// start time still matches it: one that exited, or whose PID now belongs to
// another process, is left out.
func TestOSProcSamplerSharedSnapshotDropsGoneAndReusedPIDs(t *testing.T) {
	shared := serviceOwnershipReader{
		10: {PID: 10, PPID: 1, StartTicks: 100, StartTicksOK: true, Exe: "/usr/bin/worker", ExeOK: true},
		11: {PID: 11, PPID: 1, StartTicks: 110, StartTicksOK: true, Exe: "/usr/bin/worker", ExeOK: true},
		12: {PID: 12, PPID: 1, StartTicks: 120, StartTicksOK: true, Exe: "/usr/bin/worker", ExeOK: true},
	}
	sampler := osProcSampler{
		userLookup: process.DefaultUserLookup(),
		shared:     shared,
		counters:   fakeProcCounters{starts: map[int]uint64{10: 100, 12: 999}},
	}
	samples, ok := sampler.Sample(ProcMatch{Name: "worker"})
	if !ok || len(samples) != 1 || samples[0].PID != 10 || samples[0].CPUTicks != 1 {
		t.Fatalf("samples = %+v, ok %v; want only the live, unchanged PID 10", samples, ok)
	}

	// An unreadable boot time fails ProcessStart for a live process; the start
	// ticks still keep it, so the watch does not report it gone.
	sampler.counters = fakeProcCounters{starts: map[int]uint64{10: 100, 12: 999}, bootUnknown: true}
	samples, ok = sampler.Sample(ProcMatch{Name: "worker"})
	if !ok || len(samples) != 1 || samples[0].PID != 10 || samples[0].StartTicks != 100 {
		t.Fatalf("boot time unknown: samples = %+v, ok %v; want live PID 10 kept", samples, ok)
	}
}

func TestProcCycleSamplerUsesSharedSnapshotOnlyAtItsPace(t *testing.T) {
	reader := serviceOwnershipReader{}
	deps := Deps{UserLookup: process.DefaultUserLookup(), ProcReader: reader, SystemFreshness: 15 * time.Second}
	if got, ok := procCycleSamplerFromDeps(deps, 30*time.Second).(osProcSampler); !ok || got.shared == nil {
		t.Fatalf("watch at the snapshot's pace = %+v, want the shared snapshot", got)
	}
	if got, ok := procCycleSamplerFromDeps(deps, 5*time.Second).(osProcSampler); !ok || got.shared != nil {
		t.Fatalf("faster watch = %+v, want its own walk", got)
	}
	injected := &fakeProcSampler{}
	deps.ProcSampler = injected
	if got := procCycleSamplerFromDeps(deps, time.Minute); got != injected {
		t.Fatalf("injected sampler replaced by %T", got)
	}
}

// The kill re-check reads through the resampler, never the cycle's sampler.
func TestProcWatcherKillRecheckUsesResampler(t *testing.T) {
	cycle := fixedSampler{infos: []ProcInfo{{PID: 10}}, ok: true}
	fresh := fixedSampler{ok: true}
	w := &procWatcher{match: ProcMatch{Name: "worker"}, sampler: cycle, resampler: fresh}
	if _, ok := w.matchingProcess(10); ok {
		t.Fatal("kill re-check answered from the cycle sampler")
	}
	w.resampler = nil
	if _, ok := w.matchingProcess(10); !ok {
		t.Fatal("without a resampler the re-check must read the sampler")
	}
}

// incompleteSnapshot is a shared reader whose last /proc walk failed: it
// serves what it read together with the error.
type incompleteSnapshot struct{ serviceOwnershipReader }

func (r incompleteSnapshot) SnapshotWithError() (map[int]process.Identity, error) {
	return r.serviceOwnershipReader, errors.New("list process IDs: too many open files")
}

type failingProcList struct{ serviceOwnershipReader }

func (failingProcList) PIDs() ([]int, error) {
	return nil, errors.New("read /proc: too many open files")
}

// An incomplete shared snapshot is not used: the cycle walks /proc itself, so
// an unreadable listing reports the sample unavailable instead of an empty one
// that would fire `gone` for every tracked process.
func TestOSProcSamplerIgnoresAnIncompleteSharedSnapshot(t *testing.T) {
	worker := process.Identity{PID: 10, PPID: 1, StartTicks: 100, StartTicksOK: true, Exe: "/usr/bin/worker", ExeOK: true}
	counters := fakeProcCounters{starts: map[int]uint64{10: 100, 20: 200}}
	sampler := osProcSampler{
		userLookup: process.DefaultUserLookup(),
		shared:     incompleteSnapshot{serviceOwnershipReader{}},
		host:       failingProcList{},
		counters:   counters,
	}
	if samples, ok := sampler.Sample(ProcMatch{Name: "worker"}); ok || samples != nil {
		t.Fatalf("unlistable /proc: samples = %+v, ok %v; want the sample unavailable", samples, ok)
	}

	sampler.shared = incompleteSnapshot{serviceOwnershipReader{10: worker}}
	sampler.host = serviceOwnershipReader{
		20: {PID: 20, PPID: 1, StartTicks: 200, StartTicksOK: true, Exe: "/usr/bin/worker", ExeOK: true},
	}
	samples, ok := sampler.Sample(ProcMatch{Name: "worker"})
	if !ok || len(samples) != 1 || samples[0].PID != 20 {
		t.Fatalf("incomplete snapshot: samples = %+v, ok %v; want the sampler's own walk", samples, ok)
	}
}
