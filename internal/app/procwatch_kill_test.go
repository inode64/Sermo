package app

import (
	"context"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"sermo/internal/process"
)

// fakeSignaler records the signals a kill action would deliver instead of
// touching real processes.
type fakeSignaler struct {
	sent []sigCall
	err  error
}

type sigCall struct {
	pid int
	sig syscall.Signal
}

func (f *fakeSignaler) SignalProcess(_ context.Context, target process.Process, sig syscall.Signal) error {
	f.sent = append(f.sent, sigCall{target.PID, sig})
	return f.err
}

// fixedSampler always reports the same match set — used where a test does not
// care about per-cycle scripting (e.g. the escalation re-sample).
type fixedSampler struct {
	infos []ProcInfo
	ok    bool
}

func (f fixedSampler) Sample(ProcMatch) ([]ProcInfo, bool) { return f.infos, f.ok }

// Keep fake executable identities off host binary paths: their symlinks would
// be resolved by the kill selector but not by the fake process sampler.
func killProcInfo() ProcInfo {
	return ProcInfo{PID: 42, User: "root", UID: 0, Exe: "/opt/sermo-test/sudo", ExeOK: true}
}

// killWatcher builds a process watch whose only action is a native kill. The PID
// is pre-seeded as first-seen an hour ago so a minAge condition fires on the very
// first cycle, keeping the kill assertions independent of age bookkeeping.
func killWatcher(h *procHarness, ks *killSpec, sig *fakeSignaler, sampler ProcSampler, onGone, dryRun bool) *procWatcher {
	ks.selector = process.NewKillSelector([]string{"root"}, []string{"/opt/sermo-test/sudo"})
	emit := func(e Event) { h.events = append(h.events, e) }
	w := &procWatcher{
		name:  "pw",
		match: ProcMatch{Name: "/opt/sermo-test/sudo", User: "root"},
		cond:  procCond{minAge: time.Second, onGone: onGone},
		kill:  ks,
		killer: pidKiller{
			watch:    "pw",
			signaler: sig,
			resolve:  func(user string) (uint32, bool) { return 0, user == "root" },
			sleep:    func(time.Duration) {}, // never wait for real in tests
			emit:     emit,
		},
		dryRun:  dryRun,
		emit:    emit,
		now:     func() time.Time { return h.clock },
		sampler: sampler,
	}
	w.state = map[int]*procState{42: {firstSeen: h.clock.Add(-time.Hour)}}
	return w
}

// signalerFunc is a signaler that never fails.
type signalerFunc func(process.Process, syscall.Signal)

func (f signalerFunc) SignalProcess(_ context.Context, target process.Process, sig syscall.Signal) error {
	f(target, sig)
	return nil
}

func sudoProcs(count int) []ProcInfo {
	infos := make([]ProcInfo, 0, count)
	for pid := 42; pid < 42+count; pid++ {
		infos = append(infos, ProcInfo{
			PID: pid, Exe: "/opt/sermo-test/sudo", ExeOK: true, User: "root",
			StartTicks: uint64(pid), StartTime: time.Unix(1000, 0),
		})
	}
	return infos
}

// The processes of one cycle share the grace periods: each gets its SIGTERM at
// once, on the reading that matched it, and the cycle waits one time for all.
func TestProcWatchKillsShareOneGrace(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	spec := &killSpec{signal: syscall.SIGTERM, escalate: true, termTimeout: 10 * time.Second, killTimeout: 5 * time.Second}
	w := killWatcher(h, spec, &fakeSignaler{}, fixedSampler{infos: sudoProcs(3), ok: true}, false, false)
	begin := h.clock
	w.killer.sleep = func(d time.Duration) { h.clock = h.clock.Add(d) }
	sent := map[syscall.Signal][]time.Duration{}
	w.killer.signaler = signalerFunc(func(_ process.Process, sig syscall.Signal) {
		sent[sig] = append(sent[sig], h.clock.Sub(begin))
	})

	w.runCycle(t.Context())

	grace := spec.termTimeout
	if !slices.Equal(sent[syscall.SIGTERM], []time.Duration{0, 0, 0}) || !slices.Equal(sent[syscall.SIGKILL], []time.Duration{grace, grace, grace}) {
		t.Fatalf("signals sent at %v, want every SIGTERM at once and every SIGKILL after one grace", sent)
	}
	if took := h.clock.Sub(begin); took != grace+spec.killTimeout {
		t.Fatalf("the cycle waited %s, want %s", took, grace+spec.killTimeout)
	}
}

// A reload during the grace must not leave a process that ignores SIGTERM
// unattended for good: the next generation fires it again, to the end.
func TestProcWatchRepeatsAKillAReloadCut(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	build := func() *procWatcher {
		return killWatcher(h, &killSpec{signal: syscall.SIGTERM, escalate: true, termTimeout: time.Second, killTimeout: time.Second},
			sig, fixedSampler{infos: sudoProcs(1), ok: true}, false, false)
	}
	ctx, reload := context.WithCancel(t.Context())
	old := build()
	old.killer.sleep = func(time.Duration) { reload() }
	old.runCycle(ctx)

	next := build()
	next.adoptEdgeMemory(old.edgeMemory())
	for range 3 {
		next.runCycle(t.Context())
	}
	want := []sigCall{{42, syscall.SIGTERM}, {42, syscall.SIGTERM}, {42, syscall.SIGKILL}}
	if !slices.Equal(sig.sent, want) {
		t.Fatalf("signals = %v, want %v", sig.sent, want)
	}
}

func killEvents(events []Event) []Event {
	var out []Event
	for _, e := range events {
		if strings.HasPrefix(e.Kind, "kill") {
			out = append(out, e)
		}
	}
	return out
}

func TestProcWatchKillSendsSIGTERM(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	w := killWatcher(h, &killSpec{signal: syscall.SIGTERM}, sig,
		fixedSampler{infos: []ProcInfo{killProcInfo()}, ok: true}, false, false)

	w.runCycle(context.Background())

	if len(sig.sent) != 1 || sig.sent[0] != (sigCall{42, syscall.SIGTERM}) {
		t.Fatalf("want one SIGTERM to pid 42, got %v", sig.sent)
	}
	ev := killEvents(h.events)
	if len(ev) != 1 || ev[0].Kind != "kill" {
		t.Fatalf("want one kill event, got %v", h.events)
	}
	// Edge-triggered: a second cycle with the same PID must not re-signal.
	w.runCycle(context.Background())
	if len(sig.sent) != 1 {
		t.Fatalf("kill re-fired on a steady PID: %v", sig.sent)
	}
}

func TestProcWatchKillGoneDoesNotSignal(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	// Seen present, then gone. A `gone` fire has nothing to kill.
	s := &fakeProcSampler{cycles: [][]ProcInfo{{killProcInfo()}, {}}}
	w := killWatcher(h, &killSpec{signal: syscall.SIGTERM}, sig, s, true, false)
	// Reset the pre-seeded state so the PID is genuinely first seen this run.
	w.state = map[int]*procState{}

	w.runCycle(context.Background()) // present
	w.runCycle(context.Background()) // gone -> gone fire, no kill

	if len(sig.sent) != 0 {
		t.Fatalf("gone fire signalled a process: %v", sig.sent)
	}
}

func TestProcWatchKillDryRunDoesNotSignal(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	w := killWatcher(h, &killSpec{signal: syscall.SIGTERM}, sig,
		fixedSampler{infos: []ProcInfo{killProcInfo()}, ok: true}, false, true)

	w.runCycle(context.Background())

	if len(sig.sent) != 0 {
		t.Fatalf("dry-run signalled a process: %v", sig.sent)
	}
	var dry *Event
	for i := range h.events {
		if h.events[i].Kind == eventKindDryRun {
			dry = &h.events[i]
		}
	}
	if dry == nil || !strings.Contains(dry.Message, "kill") {
		t.Fatalf("want a dry-run event mentioning kill, got %v", h.events)
	}
}

func TestProcWatchKillEscalatesToSIGKILL(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	ks := &killSpec{signal: syscall.SIGTERM, escalate: true, termTimeout: 10 * time.Second, killTimeout: 5 * time.Second}
	// Present through the cycle and the post-TERM re-check, gone after SIGKILL.
	s := &fakeProcSampler{cycles: [][]ProcInfo{{killProcInfo()}, {killProcInfo()}, {}}}
	w := killWatcher(h, ks, sig, s, false, false)

	w.runCycle(context.Background())

	want := []sigCall{{42, syscall.SIGTERM}, {42, syscall.SIGKILL}}
	if len(sig.sent) != 2 || sig.sent[0] != want[0] || sig.sent[1] != want[1] {
		t.Fatalf("want SIGTERM then SIGKILL to pid 42, got %v", sig.sent)
	}
	for _, e := range killEvents(h.events) {
		if e.Kind == "kill-failed" {
			t.Fatalf("unexpected kill-failed after the process exited: %v", e)
		}
	}
}

func TestProcWatchKillEscalateStopsWhenGone(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	ks := &killSpec{signal: syscall.SIGTERM, escalate: true, termTimeout: 10 * time.Second}
	// Cycle sampling sees the PID; the escalation re-sample sees it gone.
	s := &fakeProcSampler{cycles: [][]ProcInfo{{killProcInfo()}, {}}}
	w := killWatcher(h, ks, sig, s, false, false)

	w.runCycle(context.Background())

	if len(sig.sent) != 1 || sig.sent[0].sig != syscall.SIGTERM {
		t.Fatalf("want only SIGTERM when the PID exits during the grace period, got %v", sig.sent)
	}
}

// TestProcWatchKillEscalateStopsWhenPIDRecycled pins the escalation's identity
// re-check. The name/user re-sample alone cannot tell the signalled process from
// a namesake that took its PID during the grace period — only the start time can,
// and SIGKILLing the successor would kill an innocent process.
func TestProcWatchKillEscalateStopsWhenPIDRecycled(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	ks := &killSpec{signal: syscall.SIGTERM, escalate: true, termTimeout: 10 * time.Second}
	target := killProcInfo()
	target.StartTicks = 500
	successor := killProcInfo() // same pid, name and user...
	successor.StartTicks = 900  // ...but a different process behind the number
	s := &fakeProcSampler{cycles: [][]ProcInfo{{target}, {successor}}}
	w := killWatcher(h, ks, sig, s, false, false)
	// Seed the identity too, or the first sample would supersede the seeded state
	// and restart the age the kill condition depends on.
	w.state[target.PID] = &procState{firstSeen: h.clock.Add(-time.Hour), startTicks: target.StartTicks}

	w.runCycle(context.Background())

	if len(sig.sent) != 1 || sig.sent[0].sig != syscall.SIGTERM {
		t.Fatalf("want only SIGTERM when the PID is recycled during the grace period, got %v", sig.sent)
	}
}

// TestProcWatchKillSurvivorCheckIgnoresRecycledPID pins the other half of the
// identity re-check: after the SIGKILL grace, a namesake holding the number is
// not our target surviving, and reporting it as one would raise a kill-failed
// for a process the watch never signalled.
func TestProcWatchKillSurvivorCheckIgnoresRecycledPID(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	ks := &killSpec{signal: syscall.SIGTERM, escalate: true, termTimeout: 10 * time.Second, killTimeout: 5 * time.Second}
	target := killProcInfo()
	target.StartTicks = 500
	successor := killProcInfo()
	successor.StartTicks = 900
	// Cycle sample, escalation re-check, then the post-SIGKILL survivor check.
	s := &fakeProcSampler{cycles: [][]ProcInfo{{target}, {target}, {successor}}}
	w := killWatcher(h, ks, sig, s, false, false)
	w.state[target.PID] = &procState{firstSeen: h.clock.Add(-time.Hour), startTicks: target.StartTicks}

	w.runCycle(context.Background())

	for _, e := range killEvents(h.events) {
		if e.Kind == eventKindKillFailed {
			t.Fatalf("a recycled PID must not be reported as surviving SIGKILL: %v", e)
		}
	}
}

func TestProcWatchKillFailedEmitsEvent(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{err: syscall.EPERM}
	w := killWatcher(h, &killSpec{signal: syscall.SIGTERM}, sig,
		fixedSampler{infos: []ProcInfo{killProcInfo()}, ok: true}, false, false)

	w.runCycle(context.Background())

	ev := killEvents(h.events)
	if len(ev) != 1 || ev[0].Kind != "kill-failed" {
		t.Fatalf("want a kill-failed event, got %v", h.events)
	}
}

// Keeping a replaced binary in the watch's sight grants nothing: then.kill still
// needs the exact resolved exe, so it reports the refusal and signals nothing.
func TestProcWatchKillRefusesAReplacedBinary(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	table := serviceOwnershipReader{42: {PID: 42, StartTicks: 100, StartTicksOK: true, User: "root", ExePrev: "/opt/sermo-test/sudo"}}
	sampler := osProcSampler{userLookup: process.DefaultUserLookup(), host: table, counters: fakeProcCounters{starts: map[int]uint64{42: 100}}}
	w := killWatcher(h, &killSpec{signal: syscall.SIGTERM, escalate: true}, sig, sampler, false, false)

	w.runCycle(context.Background())

	if len(sig.sent) != 0 {
		t.Fatalf("replaced binary was signalled: %v", sig.sent)
	}
	if ev := killEvents(h.events); len(ev) != 1 || ev[0].Kind != eventKindKillFailed {
		t.Fatalf("want one kill-failed event, got %v", h.events)
	}
}

// A binary replaced during the grace period leaves the escalation with no exact
// identity to act on, however the cycle's own sample would still see the process.
func TestProcWatchKillEscalationStopsAtAReplacedBinary(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	running := process.Identity{PID: 42, StartTicks: 100, StartTicksOK: true, User: "root", Exe: "/opt/sermo-test/sudo", ExeOK: true}
	table := serviceOwnershipReader{42: running}
	sampler := osProcSampler{userLookup: process.DefaultUserLookup(), host: table, counters: fakeProcCounters{starts: map[int]uint64{42: 100}}}
	w := killWatcher(h, &killSpec{signal: syscall.SIGTERM, escalate: true, termTimeout: time.Second}, sig, sampler, false, false)
	w.killer.sleep = func(time.Duration) {
		replaced := running
		replaced.Exe, replaced.ExeOK, replaced.ExePrev = "", false, running.Exe
		table[42] = replaced
	}

	w.runCycle(context.Background())

	if len(sig.sent) != 1 || sig.sent[0] != (sigCall{42, syscall.SIGTERM}) {
		t.Fatalf("want only the first SIGTERM, got %v", sig.sent)
	}
}

func TestProcWatchKillSelectorMismatchDoesNotSignal(t *testing.T) {
	h := &procHarness{clock: time.Unix(1_000_000, 0)}
	sig := &fakeSignaler{}
	info := killProcInfo()
	info.ExeOK = false
	w := killWatcher(h, &killSpec{signal: syscall.SIGTERM}, sig,
		fixedSampler{infos: []ProcInfo{info}, ok: true}, false, false)

	w.runCycle(context.Background())

	if len(sig.sent) != 0 {
		t.Fatalf("selector mismatch signalled a process: %v", sig.sent)
	}
	ev := killEvents(h.events)
	if len(ev) != 1 || ev[0].Kind != "kill-failed" {
		t.Fatalf("want a kill-failed event, got %v", h.events)
	}
}
