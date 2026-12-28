package app

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"syscall"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/metrics"
	"sermo/internal/mounts"
	"sermo/internal/notify"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
	"sermo/internal/severity"
	"sermo/internal/state"
	"sermo/internal/units"
)

// ProcMatch selects which processes a process watch tracks: by name (the exe
// basename or its full resolved path), cmd regex, owning user and cgroup. All
// selects every process on the host; a watch that evaluates the whole process
// table sets it explicitly, so an empty selector keeps matching nothing.
type ProcMatch struct {
	Name   string
	User   string
	Cmd    *regexp.Regexp
	Cgroup string
	All    bool
	PID    int // > 0: only this process, whatever its name or user; for re-verifying one PID
	// Replaced also matches Name against the previous path of a binary replaced
	// on disk. It is for observing: a process matched this way has no resolved
	// exe, so a kill re-check leaves it off.
	Replaced bool
}

func (m ProcMatch) description() string {
	if m.Name != "" {
		return m.Name
	}
	if m.Cmd != nil {
		return m.Cmd.String()
	}
	return m.User
}

// ProcInfo is one matched process's current resource counters. CPU and IO are
// cumulative; the watch derives rates from successive samples.
type ProcInfo struct {
	process.Identity
	CPUTicks uint64 // accumulated CPU jiffies (utime+stime)
	HasCPU   bool   // false when the CPU counters were unreadable
	RSS      uint64 // resident memory bytes
	HasRSS   bool   // false when the resident memory was unreadable
	IOBytes  uint64 // cumulative read+write bytes (/proc/<pid>/io)
	HasIO    bool   // false when /proc/<pid>/io was unreadable
	// StartTime is when the process itself started (/proc/<pid>/stat field 22
	// against the boot time), so `for` measures the process's own age rather than
	// how long this daemon has watched it. Zero when it was unreadable.
	StartTime time.Time
}

// ProcSampler lists the processes matching a selector and reads each one's
// current counters. Injected so the process watch can be tested without /proc;
// nil uses the host /proc implementation. The bool reports whether the process
// list could be read at all: false signals a transient failure (e.g. /proc
// unreadable), which must be distinguished from "no process matched" so the
// watch does not mistake a read error for every tracked PID disappearing.
type ProcSampler interface {
	Sample(match ProcMatch) ([]ProcInfo, bool)
}

// procCond is the set of per-process conditions a process watch evaluates. An
// empty set is invalid (rejected at build time). All present conditions must
// hold for a PID to fire (AND).
type procCond struct {
	minAge   time.Duration // process must have been alive at least this long (see procState.age)
	cpuOp    string        // CPU% threshold ("" = none)
	cpuValue float64
	memOp    string // RSS-bytes threshold ("" = none)
	memValue float64
	ioOp     string // IO bytes/sec threshold ("" = none)
	ioValue  float64
	onGone   bool // fire when a previously-seen matching PID disappears
}

func (c procCond) any() bool {
	return c.hasPresence() || c.onGone
}

// hasPresence reports whether any condition fires while a process is present (as
// opposed to onGone, which fires on disappearance). A watch with only onGone must
// never fire merely because a matching process exists.
func (c procCond) hasPresence() bool {
	return c.minAge > 0 || c.cpuOp != "" || c.memOp != "" || c.ioOp != ""
}

// procState is the remembered per-PID data across cycles: the process's own
// start time and when we first saw it (both for age), the previous CPU/IO
// counters (for rates), and the edge state.
type procState struct {
	startTime  time.Time // the process's own start time; zero when unreadable
	startTicks uint64    // the same instant in boot-clock ticks: the PID's identity
	firstSeen  time.Time
	prevCPU    uint64
	prevIO     uint64
	prevAt     time.Time
	hadCPU     bool
	hadIO      bool
	fired      bool // previous cycle's predicate, for edge detection
}

// age is how long the process has been alive: measured from its own start time
// (/proc/<pid>/stat), falling back to the daemon's first observation only when
// that is unreadable. Wall-clock steps backwards (NTP, a manual clock set) can
// put "now" before the start time; report zero rather than a negative age.
func (st *procState) age(now time.Time) time.Duration {
	base := st.startTime
	if base.IsZero() {
		base = st.firstSeen
	}
	if d := now.Sub(base); d > 0 {
		return d
	}
	return 0
}

// supersededBy reports whether this remembered state cannot be attributed to the
// process currently holding the PID. The kernel recycles PIDs, and a PID replaced
// between two cycles is never seen as gone, so without this check the successor
// would inherit its predecessor's age, rate baseline and edge state.
//
// A sample that could not read the start time identifies nothing, so it never
// supersedes anything — a transient /proc failure must not reset a healthy PID.
// Every other mismatch does, including a state that has no identity yet: that
// state was built from a sample which failed the same read, so there is no
// evidence it belongs to this process either.
//
// It compares ticks rather than StartTime on purpose: StartTime is derived from
// the boot time, which the kernel re-anchors on a clock step, so comparing it
// would declare every tracked PID superseded the moment chronyd (or a `makestep`
// watch) moves the clock — dropping the edge state of every one of them.
func (st *procState) supersededBy(s ProcInfo) bool {
	if s.StartTicks == 0 {
		return false
	}
	return st.startTicks != s.StartTicks
}

// sameProcessAs reports whether two samples of one PID describe the same process.
// A start time neither side could read proves nothing, so the answer is yes: the
// caller then has only the name/user match, exactly as before start times existed.
func (s ProcInfo) sameProcessAs(other ProcInfo) bool {
	return s.StartTicks == 0 || other.StartTicks == 0 || s.StartTicks == other.StartTicks
}

const (
	procChangeGone      = "gone"
	procChangeThreshold = "threshold"
)

// killSpec is a process watch's `then.kill` action: signal the matched PID with
// the native process signaller (process.OSSignaler). escalate follows the first
// signal with SIGKILL for a survivor after termTimeout — the same TERM→KILL model
// the stop policy uses, reusing process.Wait for the (cancellable) grace period.
type killSpec struct {
	signal      syscall.Signal // first signal to send (default SIGTERM)
	escalate    bool           // follow up with SIGKILL if the PID survives
	termTimeout time.Duration  // grace before the escalated SIGKILL
	killTimeout time.Duration  // grace after the escalated SIGKILL (verification)
	selector    process.KillSelector
}

// procWatcher monitors the processes matching a name for a minimum age and/or
// CPU/memory/IO thresholds, firing the hook once per matching PID when its
// conditions are newly met (edge-triggered) — one event and one hook per PID.
// The event is a notice: no recovery closes it.
type procWatcher struct {
	name string
	// severity grades every fire this watch reports.
	severity  severity.Level
	match     ProcMatch
	cond      procCond
	summary   string
	check     map[string]any
	hook      HookSpec
	kill      *killSpec
	killer    pidKiller // the shared signal path then.kill runs through
	notifiers []notify.Notifier
	dryRun    bool
	inPanic   func() bool
	runner    HookRunner
	now       func() time.Time
	emit      func(Event)
	sampler   ProcSampler
	// resampler re-reads the processes for the kill re-check; it never serves
	// the daemon's shared /proc snapshot. nil uses sampler.
	resampler ProcSampler
	publish   func(string, string, checks.Result)

	state map[int]*procState
	// pending holds the PIDs signalled this cycle whose escalation is owed. They
	// are escalated together after the last PID, so the cycle waits the grace
	// periods once and no PID is signalled on a reading minutes old.
	pending []*pendingKill
	// unreadCycles counts the consecutive cycles the process list could not
	// be read.
	unreadCycles int
}

func (w *procWatcher) edgeMemory() any { return w.state }

func (w *procWatcher) adoptEdgeMemory(memory any) {
	if restored, ok := memory.(map[int]*procState); ok {
		w.state = restored
	}
}

func (w *procWatcher) runCycle(ctx context.Context) {
	if w.state == nil {
		w.state = map[int]*procState{}
	}
	now := clockOrNow(w.now)

	// An upgrade replaces a running binary without ending the process, so the
	// cycle keeps it in sight; w.match stays strict for the kill re-check.
	observed := w.match
	observed.Replaced = true
	samples, ok := w.sampler.Sample(observed)
	if !ok {
		// A list that could not be read (a transient /proc failure) is not "all
		// matching PIDs vanished": that would fire a spurious `gone` for every
		// tracked PID and discard their state, so the state stays untouched.
		reportUnread(ctx, &w.unreadCycles, w.publish, checks.CheckTypeProcess, w.severity, checks.Result{
			Check:   w.name,
			Message: "process " + w.match.description() + sampleUnavailable,
			Data:    map[string]any{watchReadingFieldProcess: w.match.description()},
		})
		return
	}
	w.unreadCycles = 0
	slices.SortFunc(samples, func(a, b ProcInfo) int { return cmp.Compare(a.PID, b.PID) })
	defer w.finishKills(ctx) // after the snapshot: the grace periods must not delay it
	defer w.publishSnapshot(samples)

	t := now()
	active := false
	seen := make(map[int]bool, len(samples))
	for i := range samples {
		if ctx.Err() != nil {
			return
		}
		seen[samples[i].PID] = true
		active = w.judge(ctx, samples[i], t) || active
	}

	// Processes that vanished: fire `gone` (if configured) once per PID, then drop
	// their state — which also re-arms a reused PID. A report that a reload or a
	// stop cut keeps the state, so that the next generation makes it.
	for _, pid := range slices.Sorted(maps.Keys(w.state)) {
		st := w.state[pid]
		if seen[pid] || st == nil {
			continue
		}
		if ctx.Err() != nil || !w.fireGone(ctx, pid, st, t) {
			return
		}
		active = active || w.reportsGone(ctx)
		delete(w.state, pid)
	}
	w.observeAlarm(ctx, active)
}

// judge evaluates one sampled process against what is remembered of its PID,
// fires it on the edge and remembers this sample. It reports whether the process
// keeps the watch's alarm active.
func (w *procWatcher) judge(ctx context.Context, s ProcInfo, t time.Time) bool {
	active := false
	st := w.state[s.PID]
	if st != nil && st.supersededBy(s) {
		// Another process now holds this PID. The one we tracked is gone even
		// though the number is still in use, and the cycle's sweep only sees PIDs
		// absent from the sample — so report it here, before dropping its state.
		if !w.fireGone(ctx, s.PID, st, t) {
			return true
		}
		active = w.reportsGone(ctx)
		st = nil
	}
	if st == nil {
		st = &procState{firstSeen: t}
		w.state[s.PID] = st
	}
	// Adopt each start reading on the first sample that carries it: a transient
	// /proc read failure must not pin this PID to the fallback age, nor leave it
	// without the identity that detects PID reuse.
	if st.startTime.IsZero() {
		st.startTime = s.StartTime
	}
	if st.startTicks == 0 {
		st.startTicks = s.StartTicks
	}

	fire, env, msg := w.evaluate(st, t, s)
	if !observeOnlyCycle(ctx) {
		st.fired = fire && (st.fired || w.fire(ctx, s, msg, env))
	}
	// Remember this sample for next cycle's rate computation.
	st.prevCPU, st.hadCPU = s.CPUTicks, s.HasCPU
	st.prevIO, st.hadIO = s.IOBytes, s.HasIO
	st.prevAt = t
	return active || fire
}

// finishKills escalates the kills of this cycle. One that a reload or a stop cut
// forgets that its PID fired, so that it fires again.
func (w *procWatcher) finishKills(ctx context.Context) {
	w.killer.escalate(ctx, w.pending)
	for _, kill := range w.pending {
		if st := w.state[kill.target.info.PID]; kill.cut && st != nil {
			st.fired = false
		}
	}
	w.pending = nil
}

// reportsGone reports whether this cycle tells of processes that disappeared.
func (w *procWatcher) reportsGone(ctx context.Context) bool {
	return w.cond.onGone && !observeOnlyCycle(ctx)
}

// fireGone reports a tracked PID's disappearance, whether it vanished from the
// sample or was replaced by another process holding the same number. It returns
// false when a reload or a stop cut the report.
func (w *procWatcher) fireGone(ctx context.Context, pid int, st *procState, t time.Time) bool {
	if !w.reportsGone(ctx) {
		return true
	}
	env := w.procEnv(pid, procChangeGone, st.age(t))
	return w.fire(ctx, ProcInfo{PID: pid}, fmt.Sprintf("%s pid %d is gone", w.match.description(), pid), env)
}

func (w *procWatcher) publishSnapshot(samples []ProcInfo) {
	if w.publish == nil {
		return
	}
	data := processWatchData(w.match.description(), w.match.User, samples)
	target := "process " + w.match.description()
	if w.match.User != "" {
		target += " user " + w.match.User
	}
	summary := fmt.Sprintf("%s: %d matching process%s", target, len(samples), pluralSuffix(len(samples), "process"))
	if len(samples) > 0 {
		if rss, ok := data[watchReadingFieldRSS].(uint64); ok {
			summary += ", rss " + checks.HumanizeSignedBytes(uintToInt64(rss))
		}
	}
	result := checks.Result{
		Check:   w.name,
		OK:      true,
		Message: summary,
		Data:    data,
	}
	w.publish(w.name, checks.CheckTypeProcess, checks.ApplySummary(w.summary, w.check, result))
}

// processWatchData is the persisted reading data for one process-watch sample,
// shared by the daemon cycle snapshot and the live watch view.
func processWatchData(name, user string, samples []ProcInfo) map[string]any {
	var rssTotal, cpuTicksTotal, ioTotal uint64
	ioKnown := false
	for i := range samples {
		rssTotal += samples[i].RSS
		cpuTicksTotal += samples[i].CPUTicks
		if samples[i].HasIO {
			ioKnown = true
			ioTotal += samples[i].IOBytes
		}
	}
	data := map[string]any{
		watchReadingFieldProcess:  name,
		watchReadingFieldMatches:  len(samples),
		checks.DataKeyPIDs:        processPIDList(samples),
		watchReadingFieldRSS:      rssTotal,
		watchReadingFieldCPUTicks: cpuTicksTotal,
	}
	if user != "" {
		data[watchReadingFieldUser] = user
	}
	if ioKnown {
		data[metrics.MetricIO] = ioTotal
	}
	return data
}

// procSamplerFromDeps resolves optional dependencies once at construction.
func procSamplerFromDeps(deps Deps) ProcSampler {
	if deps.ProcSampler != nil {
		return deps.ProcSampler
	}
	lookup := deps.UserLookup
	if lookup == nil {
		lookup = process.DefaultUserLookup()
	}
	return osProcSampler{userLookup: lookup}
}

// procCycleSamplerFromDeps is the sampler a process watch's cycle reads: the
// daemon's shared /proc snapshot (deps.ProcReader) when the watch runs no
// faster than that snapshot refreshes, so the cycle does not walk /proc again;
// otherwise its own walk. Acting on a process still re-reads it live: the kill
// re-check uses procSamplerFromDeps and the signal revalidates through the
// pidfd.
func procCycleSamplerFromDeps(deps Deps, interval time.Duration) ProcSampler {
	sampler := procSamplerFromDeps(deps)
	osSampler, ok := sampler.(osProcSampler)
	if !ok || deps.ProcReader == nil || interval < deps.SystemFreshness {
		return sampler
	}
	osSampler.shared = deps.ProcReader
	return osSampler
}

// procEnv is the hook environment both firing paths share — a presence threshold
// and a `gone` disappearance — so the identity and age they report cannot drift
// apart. The presence path adds its own reading-derived variables on top.
func (w *procWatcher) procEnv(pid int, change string, age time.Duration) map[string]any {
	env := map[string]any{
		sermoEnvPID:        strconv.Itoa(pid),
		sermoEnvProcess:    w.match.description(),
		sermoEnvChange:     change,
		sermoEnvAgeSeconds: age,
	}
	if w.match.User != "" {
		env[sermoEnvUser] = w.match.User
	}
	return env
}

// evaluate computes whether a PID satisfies every configured condition this
// cycle, returning the firing decision, the hook environment and a message.
func (w *procWatcher) evaluate(st *procState, now time.Time, s ProcInfo) (bool, map[string]any, string) {
	c := w.cond
	age := st.age(now)

	env := w.procEnv(s.PID, procChangeThreshold, age)
	rss := "unreadable"
	if s.HasRSS {
		env[sermoEnvMemory] = s.RSS
		rss = checks.HumanizeSignedBytes(uintToInt64(s.RSS))
	}

	// A watch with only `gone` never fires on presence.
	ok := c.hasPresence()
	if c.minAge > 0 && age < c.minAge {
		ok = false
	}
	if c.memOp != "" && (!s.HasRSS || !cfgval.CompareFloat(float64(s.RSS), c.memOp, c.memValue)) {
		ok = false
	}

	cpuPct, hasCPU := cpuPercent(st.prevCPU, s.CPUTicks, st.hadCPU, s.HasCPU, st.prevAt, now)
	if hasCPU {
		env[sermoEnvCPU] = strconv.FormatFloat(cpuPct, envFloatFormat, procWatchCPUPrecision, envFloatBits)
	}
	ioRate, hasIO := ioBytesPerSec(st.prevIO, s.IOBytes, st.hadIO, s.HasIO, st.prevAt, now)
	if hasIO {
		env[sermoEnvIO] = strconv.FormatFloat(ioRate, envFloatFormat, procWatchIOPrecision, envFloatBits)
	}
	ok = ok && rateHolds(cpuPct, hasCPU, c.cpuOp, c.cpuValue) && rateHolds(ioRate, hasIO, c.ioOp, c.ioValue)

	msg := fmt.Sprintf("%s pid %d matches (age %s, rss %s)", w.match.description(), s.PID, units.HumanizeDuration(age), rss)
	return ok, env, msg
}

// rateHolds reports whether a rate meets its condition, if there is one. Without a
// rate (the PID's first cycle, or a failed read) no threshold can be met.
func rateHolds(rate float64, known bool, op string, value float64) bool {
	return op == "" || known && cfgval.CompareFloat(rate, op, value)
}

// fire records one finding and runs its actions. It reports false when a reload
// or a stop cut them.
func (w *procWatcher) fire(ctx context.Context, info ProcInfo, msg string, values map[string]any) bool {
	w.observeAlarm(ctx, true)
	msg = w.summaryMessage(info, msg, values)
	w.emitEvent(Event{Watch: w.name, Kind: eventKindFiring, Severity: w.severity, Message: msg, Notice: true})
	env := map[string]string{}
	watchValuesEnv(env, values)
	env[sermoEnvWatch] = w.name
	env[sermoEnvCheckType] = checks.CheckTypeProcess
	env[sermoEnvMessage] = msg
	// The kill action only applies to a presence fire (a matched, still-present
	// PID); a `gone` fire has nothing to signal.
	killable := w.kill != nil && env[sermoEnvChange] == procChangeThreshold
	if len(w.hook.Command) == 0 && len(w.notifiers) == 0 && !killable {
		return true
	}
	spec := watchFireSpec{
		name:        w.name,
		hook:        w.hook,
		runner:      w.runner,
		notifiers:   w.notifiers,
		inPanic:     w.inPanic,
		dryRun:      w.dryRun,
		emit:        w.emitEvent,
		dryRunLabel: w.dryRunActions(killable),
		panicLabel:  "panic mode: hook/notify/kill suppressed",
		severity:    w.severity,
	}
	if killable {
		spec.action = func() bool {
			return w.killer.signalQueued(ctx, killTarget{info: info, spec: *w.kill, resample: w.matchingProcess, msg: msg}, &w.pending)
		}
	}
	return dispatchWatchFire(ctx, spec, msg, env)
}

func (w *procWatcher) summaryMessage(info ProcInfo, message string, env map[string]any) string {
	if w.summary == "" {
		return message
	}
	data := map[string]any{
		checks.DataKeyPID:        info.PID,
		checks.DataKeyTrigger:    env[sermoEnvChange],
		watchReadingFieldProcess: w.match.description(),
	}
	addSummaryAge(data, env)
	for _, field := range []struct {
		envKey  string
		dataKey string
	}{
		{sermoEnvCPU, "cpu"},
		{sermoEnvMemory, "memory"},
		{sermoEnvIO, "io"},
	} {
		if raw, ok := env[field.envKey]; ok {
			value, ok := cfgval.Float(raw)
			// CPU and IO retain the decimal precision already exposed to hooks.
			if text, formatted := raw.(string); formatted {
				var err error
				value, err = strconv.ParseFloat(text, envFloatBits)
				ok = err == nil
			}
			if ok {
				data[field.dataKey] = value
				data[checks.DataKeyValue] = value
			}
		}
	}
	return checks.ApplySummary(w.summary, w.check, checks.Result{Check: w.name, Message: message, Data: data}).Message
}

// dryRunActions describes the actions the watch would take, including the native
// kill when it applies to this fire — the process-watch analogue of
// watchDryRunMessage (which does not know about kill).
func (w *procWatcher) dryRunActions(killable bool) string {
	if !killable {
		return watchDryRunMessage(w.hook, w.notifiers)
	}
	return watchDryRunMessage(w.hook, w.notifiers, config.WatchThenKeyKill)
}

// matchingProcess re-samples the watch's selector and returns pid's current
// sample if it is still among the matches — the identity re-check that defends
// the escalated SIGKILL against PID reuse. It checks the complete selector, so
// callers acting on the result must also compare the start time (see
// sameProcessAs). A transient sampling failure fails safe (no kill).
func (w *procWatcher) matchingProcess(pid int) (ProcInfo, bool) {
	sampler := w.resampler
	if sampler == nil {
		sampler = w.sampler
	}
	return samplePID(sampler, w.match, pid)
}

// samplePID returns pid's sample while it is among the processes match selects.
func samplePID(sampler ProcSampler, match ProcMatch, pid int) (ProcInfo, bool) {
	samples, ok := sampler.Sample(match)
	if !ok {
		return ProcInfo{}, false
	}
	for i := range samples {
		if samples[i].PID == pid {
			return samples[i], true
		}
	}
	return ProcInfo{}, false
}

func (s ProcInfo) asProcess() process.Process {
	// Host process watches do not establish service ownership for a deleted
	// executable, so they intentionally carry no ExeFile cleanup authority.
	return process.Process{
		PID:        s.PID,
		StartTicks: s.StartTicks,
		User:       s.User,
		UID:        s.UID,
		Exe:        s.Exe,
		ExeOK:      s.ExeOK,
		ExePrev:    s.ExePrev,
		Cmdline:    s.Cmdline,
		Cgroup:     s.Cgroup,
	}
}

func (w *procWatcher) emitEvent(e Event) { emitSafe(w.emit, e) }

// cpuPercent derives a process's CPU% from two tick samples: Δticks/hz over the
// elapsed wall time across all CPUs. Not ready unless both samples were read, and
// a counter that went backwards (exec/PID reuse) is treated as not ready.
func cpuPercent(prevTicks, curTicks uint64, hadCPU, hasCPU bool, prevAt, now time.Time) (float64, bool) {
	if !hadCPU || !hasCPU || prevAt.IsZero() {
		return 0, false
	}
	// OSReader counts host CPUs from /proc/stat rather than this process's
	// affinity mask, which keeps a pinned sermod from inflating CPU percentages.
	n := (metrics.OSReader{}).NumCPU()
	return metrics.CPUPercent(prevTicks, curTicks, prevAt, now, metrics.LinuxClockTicks, n)
}

// ioBytesPerSec derives a process's IO rate from two cumulative byte samples.
func ioBytesPerSec(prevIO, curIO uint64, hadIO, hasIO bool, prevAt, now time.Time) (float64, bool) {
	if !hadIO || !hasIO || prevAt.IsZero() {
		return 0, false
	}
	return metrics.BytesPerSecond(prevIO, curIO, prevAt, now)
}

// osProcSampler reads matching processes and their counters from the host /proc.
type osProcSampler struct {
	userLookup *process.UserLookup
	// shared, when set, serves identities from the daemon's shared snapshot
	// while that snapshot is complete. Counters are still read live, and a
	// process whose live start ticks no longer match the snapshot (it exited,
	// or its PID was reused) is left out.
	shared process.Reader
	// host walks /proc when the shared snapshot is not used; nil uses
	// process.OSReader.
	host process.Reader
	// counters reads the live counters; nil uses osProcCounters.
	counters procCounterReader
}

// procCounterReader reads one process's live counters (osProcCounters).
type procCounterReader interface {
	// StartTicks reads only the start time in clock ticks. Unlike
	// ProcessStart it needs no boot time, so it alone decides whether a PID
	// still holds the same process.
	StartTicks(pid int) (uint64, bool)
	ProcessStart(pid int) (uint64, time.Time, bool)
	ProcessCPU(pid int) (uint64, bool)
	ProcessRSS(pid int) (uint64, bool)
	ProcessIO(pid int) (read, write uint64, ok bool)
}

// osProcCounters reads live counters from the host /proc.
type osProcCounters struct{ metrics.OSReader }

func (osProcCounters) StartTicks(pid int) (uint64, bool) { return process.StartTicks(pid) }

func (s osProcSampler) Sample(m ProcMatch) ([]ProcInfo, bool) {
	lookup := s.userLookup
	ids, shared, ok := s.identities(m)
	if !ok {
		return nil, false
	}
	var mr procCounterReader = osProcCounters{}
	if s.counters != nil {
		mr = s.counters
	}

	var out []ProcInfo
	for _, id := range ids {
		matched, known := procMatchesWithLookup(m, id, lookup)
		if !known {
			return nil, false
		}
		if !matched {
			continue
		}
		pid := id.PID
		info := ProcInfo{Identity: id}
		ticks, at, started := mr.ProcessStart(pid)
		if shared && !sharedIdentityCurrent(mr, id, ticks, started) {
			continue
		}
		if started {
			info.StartTicks, info.StartTime = ticks, at
		}
		if v, ok := mr.ProcessCPU(pid); ok {
			info.CPUTicks, info.HasCPU = v, true
		}
		if v, ok := mr.ProcessRSS(pid); ok {
			info.RSS, info.HasRSS = v, true
		}
		if read, write, ok := mr.ProcessIO(pid); ok {
			info.IOBytes, info.HasIO = read+write, true
		}
		out = append(out, info)
	}
	return out, true
}

// identities returns the processes a sample matches against and whether they
// come from the shared snapshot. That snapshot is used only when it is
// complete: one that could not list /proc or read a live process falls back to
// the sampler's own walk, so a read failure never looks like every process is
// gone. ok is false when /proc cannot be listed.
func (s osProcSampler) identities(m ProcMatch) (ids []process.Identity, shared, ok bool) {
	if s.shared != nil {
		if snapshot, err := process.Snapshot(s.shared); err == nil {
			if m.PID > 0 {
				if id, found := snapshot[m.PID]; found {
					return []process.Identity{id}, true, true
				}
				return nil, true, true
			}
			return slices.Collect(maps.Values(snapshot)), true, true
		}
	}
	host := s.host
	if host == nil {
		host = process.OSReader{LookupUserName: s.userLookup.Username}
	}
	pids := []int{m.PID}
	if m.PID <= 0 {
		var err error
		if pids, err = host.PIDs(); err != nil {
			return nil, false, false
		}
	}
	for _, pid := range pids {
		if id, found := host.Identity(pid); found {
			ids = append(ids, id)
		}
	}
	return ids, false, true
}

// sharedIdentityCurrent reports whether a snapshot identity still names a live
// process: its PID still runs and, when the snapshot knew its start ticks, the
// same process. ProcessStart also fails when only the boot time in /proc/stat is
// unreadable, so the ticks are read on their own before counting the process
// as gone; dropping a live one would fire `gone` for it.
func sharedIdentityCurrent(mr procCounterReader, id process.Identity, ticks uint64, started bool) bool {
	if !started {
		ticks, started = mr.StartTicks(id.PID)
	}
	return started && (!id.StartTicksOK || ticks == id.StartTicks)
}

// procMatchesWithLookup reports whether a process matches the selector: its name
// against the resolved exe (full path or basename), or the previous path of a
// replaced binary when the selector observes those, and, if set, the owning
// user. All matches every process, PID exactly one; without either an empty
// selector matches none. An unreadable cmd is unknown only after the other
// filters have established that the process could match.
func procMatchesWithLookup(m ProcMatch, id process.Identity, lookup *process.UserLookup) (matched, known bool) {
	if m.PID > 0 {
		return id.PID == m.PID, true
	}
	if m.All {
		return true, true
	}
	if m.Name != "" && !procNameMatches(m, id) {
		return false, true
	}
	if m.User != "" && m.User != id.User {
		if lookup == nil {
			return false, true
		}
		uid, ok := lookup.ResolveUser(m.User)
		if !ok || uid != id.UID {
			return false, true
		}
	}
	if m.Name == "" && m.User == "" && m.Cmd == nil {
		return false, true
	}
	if m.Cgroup != "" {
		group, ok := servicemgr.UnifiedCgroupPath(id.Cgroup)
		if !ok {
			return false, false
		}
		if !mounts.PathUnder(group, m.Cgroup) {
			return false, true
		}
	}
	return process.MatchCommand(m.Cmd, id)
}

func procNameMatches(m ProcMatch, id process.Identity) bool {
	exe := id.Exe
	if !id.ExeOK {
		if !m.Replaced {
			return false
		}
		exe = id.ExePrev
	}
	return exe != "" && (m.Name == exe || m.Name == filepath.Base(exe))
}

func (w *procWatcher) observeAlarm(ctx context.Context, active bool) {
	if observeOnlyCycle(ctx) {
		return
	}
	observeWatchAlarm(ctx, checks.CheckTypeProcess, state.WatchAlarmSlot{Active: active, Severity: w.severity.Resolved().String()})
}
