package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/hostfs"
	"sermo/internal/notify"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/severity"
	persistedstate "sermo/internal/state"
)

// pidIncidentKey identifies one sampled process. Non-zero start ticks keep a
// recycled PID from inheriting the previous process's alert edge state.
type pidIncidentKey struct {
	pid        int
	startTicks uint64
}

// pidIncidentState retains notification cadence for a current offender. A
// zero StartTicks value cannot establish a PID incarnation, so it paces
// delivery without suppressing a fresh firing event from a potentially reused
// PID.
type pidIncidentState struct {
	lastNotify time.Time
}

// pidIncidents is the per-PID-incarnation alert state a set-evaluating process
// watch keeps: which offenders already fired, when each was last notified, and
// whether the aggregate incident is open and was announced live. The process
// policy and unowned-process watches share it so their edge, reminder and
// recovery semantics cannot drift apart.
type pidIncidents struct {
	watch          string
	slot           string
	notifyInterval time.Duration
	severity       severity.Level
	stateStore     WatchStateStore
	emit           func(Event)

	activeLoaded bool
	// loadFailed records a failed read, so the read that succeeds later clears
	// the reported persistence failure.
	loadFailed  bool
	active      bool
	activeDirty bool
	// announced records that the incident notified someone live, so the
	// aggregate recovery goes out only for an incident its notifiers heard. It
	// outlasts the incident until they hear that too.
	announced bool
	state     map[pidIncidentKey]pidIncidentState
	// bootID names the running kernel boot (nil or "": unknown). The announced
	// offenders are persisted with it, because start ticks count from boot: a
	// set saved under another boot is never restored.
	bootID func() string
}

// newPIDIncidents returns the tracker for one watch's incident slot.
func newPIDIncidents(watch, slot string, notifyInterval time.Duration, level severity.Level, store WatchStateStore, emit func(Event)) *pidIncidents {
	return &pidIncidents{watch: watch, slot: slot, notifyInterval: notifyInterval, severity: level, stateStore: store, emit: emit, bootID: kernelBootID}
}

// kernelBootIDPath holds the random UUID the kernel draws at every boot.
const kernelBootIDPath = "/proc/sys/kernel/random/boot_id"

func kernelBootID() string {
	raw, err := hostfs.ReadFile(kernelBootIDPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (t *pidIncidents) boot() string {
	if t.bootID == nil {
		return ""
	}
	return t.bootID()
}

// adopt takes over what the tracker of the previous generation knows, keeping
// this one's own configuration.
func (t *pidIncidents) adopt(previous *pidIncidents) {
	t.activeLoaded, t.loadFailed = previous.activeLoaded, previous.loadFailed
	t.active, t.activeDirty = previous.active, previous.activeDirty
	t.announced, t.state = previous.announced, previous.state
}

// loadActive hydrates the aggregate incident from the persisted record once. A
// failed read is tried again on the next cycle, and the record is not written
// meanwhile, which would erase it.
func (t *pidIncidents) loadActive() {
	if t.activeLoaded || t.stateStore == nil {
		return
	}
	rec, found, err := t.stateStore.WatchRuntimeState(t.watch, t.slot)
	if err != nil || t.loadFailed {
		reportPersistenceResult(t.emit, Event{Watch: t.watch}, t.slot, "load "+t.slot+" state", err)
	}
	t.loadFailed = err != nil
	if err != nil {
		return
	}
	t.activeLoaded = true
	// An incident that opened or closed while the record could not be read is
	// newer than the stored one.
	if found && !t.activeDirty {
		t.active = rec.Firing
		t.announced = rec.NotifiedSeverity != ""
		t.restoreOffenders(rec.Offenders)
	}
}

// restoreOffenders adopts the processes a previous daemon already announced,
// so a restart does not announce every known offender again. Only a set from
// this boot qualifies, and only into a tracker that has seen no cycle yet.
func (t *pidIncidents) restoreOffenders(saved persistedstate.ProcessOffenders) {
	if t.state != nil || len(saved.Processes) == 0 || saved.Boot == "" || saved.Boot != t.boot() {
		return
	}
	t.state = make(map[pidIncidentKey]pidIncidentState, len(saved.Processes))
	for _, p := range saved.Processes {
		key := pidIncidentKey{pid: p.PID, startTicks: p.StartTicks}
		if key.startTicks == 0 {
			continue
		}
		t.state[key] = pidIncidentState{lastNotify: unixNanoOrZero(p.LastNotify)}
	}
}

func unixNanoOrZero(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// offenders is the announced set to persist: identified incarnations only,
// and none when the boot cannot be named.
func (t *pidIncidents) offenders() persistedstate.ProcessOffenders {
	boot := t.boot()
	if boot == "" {
		return persistedstate.ProcessOffenders{}
	}
	out := persistedstate.ProcessOffenders{Boot: boot}
	for key, st := range t.state {
		if key.startTicks == 0 {
			continue
		}
		var lastNano int64
		if !st.lastNotify.IsZero() {
			lastNano = st.lastNotify.UnixNano()
		}
		out.Processes = append(out.Processes, persistedstate.ProcessIncarnation{PID: key.pid, StartTicks: key.startTicks, LastNotify: lastNano})
	}
	slices.SortFunc(out.Processes, func(a, b persistedstate.ProcessIncarnation) int {
		return cmp.Or(cmp.Compare(a.PID, b.PID), cmp.Compare(a.StartTicks, b.StartTicks))
	})
	return out
}

func (t *pidIncidents) persistActive() {
	if t.stateStore == nil {
		return
	}
	if !t.activeLoaded {
		t.activeDirty = true
		return
	}
	rec := persistedstate.WatchRuntimeRecord{Firing: t.active, Offenders: t.offenders()}
	if t.announced {
		rec.NotifiedSeverity = t.severity.Resolved().String()
	}
	err := t.stateStore.SetWatchRuntimeState(t.watch, t.slot, rec)
	t.activeDirty = err != nil
	reportPersistenceResult(t.emit, Event{Watch: t.watch}, t.slot, "persist "+t.slot+" state", err)
}

// settle updates the aggregate incident for this cycle's offender count. It
// reports a recovery (the incident was open and no offender remains) and
// whether its notifiers are still to be told, so the caller can emit the
// recovered event and notify it, now or on the cycle after one that was cut.
func (t *pidIncidents) settle(offenders int) (recovered, owed bool) {
	t.loadActive()
	switch {
	case offenders == 0 && t.active:
		t.active, t.activeDirty, recovered = false, true, true
	case offenders > 0 && !t.active:
		t.active, t.announced, t.activeDirty = true, false, true
	}
	if t.activeDirty {
		t.persistActive()
	}
	return recovered, offenders == 0 && t.announced
}

// recoveryTold records that the notifiers of a closed incident heard its end.
func (t *pidIncidents) recoveryTold() {
	t.announced = false
	t.persistActive()
}

// announce records that a live notification went out for the open incident.
func (t *pidIncidents) announce() {
	if t.active && !t.announced {
		t.announced = true
		t.persistActive()
	}
}

// shouldRemind reports whether a reminder is due. One that falls due during a mute
// waits for it to end when the incident was announced.
func (t *pidIncidents) shouldRemind(ctx context.Context, state pidIncidentState, now time.Time) bool {
	if muted, _ := notifyMutedFrom(ctx); muted && t.announced {
		return false
	}
	return t.notifyInterval > 0 && now.Sub(state.lastNotify) >= t.notifyInterval
}

// cycle walks this cycle's offenders and drives the edge logic: an offender
// seen for the first time (or one whose incarnation cannot be told) fires;
// one already fired is only reminded when notify_interval elapsed. fire's
// notifyNow says whether this firing also notifies; remind always notifies.
// Offenders missing from keys are forgotten, which re-arms a reused PID.
//
// Both report false when a reload or a stop cut them short. What was cut, and
// what the cycle no longer reached, stays as it was: the next generation or
// daemon adopts this memory and would never report an offender recorded here.
func (t *pidIncidents) cycle(ctx context.Context, now time.Time, keys []pidIncidentKey, fire func(i int, notifyNow bool) bool, remind func(i int) bool) {
	next := make(map[pidIncidentKey]pidIncidentState, len(keys))
	for i, key := range keys {
		state, fired := t.state[key]
		notifyNow := !fired || t.shouldRemind(ctx, state, now)
		done := ctx.Err() == nil
		switch {
		case !done:
		case key.startTicks == 0 || !fired:
			done = fire(i, notifyNow)
		case notifyNow:
			done = remind(i)
		}
		if done && notifyNow {
			state.lastNotify = now
		}
		if done || fired {
			next[key] = state
		}
	}
	t.replace(next)
}

// forgetCut drops the offenders whose kill was cut after they fired, so that they
// fire again.
func (t *pidIncidents) forgetCut(kills []*pendingKill) {
	next := maps.Clone(t.state)
	for _, kill := range kills {
		if kill.cut {
			delete(next, kill.target.info.incidentKey())
		}
	}
	t.replace(next)
}

// replace adopts next and persists it when it changed.
func (t *pidIncidents) replace(next map[pidIncidentKey]pidIncidentState) {
	changed := !maps.Equal(t.state, next)
	t.state = next
	if changed {
		t.persistActive()
	}
}

// processIdentityRule is one declared exact executable identity, optionally
// narrowed by a command-line pattern: process_policy's allow entries and
// unowned_processes' ignore entries are both lists of these.
type processIdentityRule struct {
	filter      process.IdentityFilter
	cmd         *regexp.Regexp
	descendants bool
}

// newProcessIdentityRules prepares parsed rules into matchers. user narrows
// every rule to one real user; empty leaves the user open.
func newProcessIdentityRules(declared []config.ProcessIdentityRule, user, what string) ([]processIdentityRule, error) {
	out := make([]processIdentityRule, 0, len(declared))
	for _, rule := range declared {
		filter, err := process.NewIdentityFilter(rule.Exe, user, "")
		if err != nil {
			return nil, fmt.Errorf("prepare %s %q: %w", what, rule.Name, err)
		}
		out = append(out, processIdentityRule{filter: filter, cmd: rule.Cmd, descendants: rule.Descendants})
	}
	return out, nil
}

// match reports whether info's exact identity is the rule's (identity) and,
// when it is, whether its command line also satisfies the rule's pattern
// (allowed). An identity match without the pattern is how process_policy tells
// "known binary, unexpected arguments" from an unknown binary.
func (r processIdentityRule) match(info ProcInfo, resolve process.UserResolver) (identity, allowed bool) {
	matched, err := r.filter.Match(info.Identity, resolve, nil)
	if err != nil || matched != process.IdentityMatched {
		return false, false
	}
	return true, r.cmd == nil || r.cmd.MatchString(strings.Join(info.Cmdline, " "))
}

// setProcessWatch is the scaffolding every watch that evaluates the host
// process table as a set shares: identity, delivery, sampling, publishing and
// the per-incarnation incident tracker. process_policy and unowned_processes
// embed it and keep only what differs — how they classify and what they do
// when a finding fires.
type setProcessWatch struct {
	name      string
	checkType string
	summary   string
	check     map[string]any
	notifiers []notify.Notifier
	dryRun    bool
	inPanic   func() bool
	now       func() time.Time
	emit      func(Event)
	sampler   ProcSampler
	publish   func(string, string, checks.Result)
	// severity grades every finding this watch reports.
	severity  severity.Level
	incidents *pidIncidents
	// unreadCycles counts the consecutive cycles the process list could not
	// be read.
	unreadCycles int
}

// newSetProcessWatch wires the shared scaffolding from a resolved watch entry.
func newSetProcessWatch(name, checkType, slot string, entry, checkEntry map[string]any, actions watchActions, deps Deps, level severity.Level) setProcessWatch {
	return setProcessWatch{
		name:      name,
		checkType: checkType,
		summary:   cfgval.String(checkEntry[checks.CheckKeySummary]),
		check:     checkEntry,
		notifiers: resolveNotifiers(actions.effectiveNames, deps.Notifiers),
		dryRun:    config.DryRun(entry),
		inPanic:   deps.Panic.Active,
		now:       deps.Now,
		emit:      deps.Emit,
		sampler:   procSamplerFromDeps(deps),
		publish:   publishWatchSnapshots(deps.WatchSnapshots, deps.watchConfigID),
		severity:  level,
		incidents: newPIDIncidents(name, slot, actions.notifyInterval, level, deps.WatchState, deps.Emit),
	}
}

func (s *setProcessWatch) edgeMemory() any { return s.incidents }

func (s *setProcessWatch) adoptEdgeMemory(memory any) {
	if previous, ok := memory.(*pidIncidents); ok {
		s.incidents.adopt(previous)
	}
}

func (s *setProcessWatch) clock() time.Time { return clockOrNow(s.now)() }

func (s *setProcessWatch) emitEvent(event Event) { emitSafe(s.emit, event) }

// publishResult records this cycle's result for the dashboard, with the
// configured summary applied. A watcher without a registry publishes nothing.
func (s *setProcessWatch) publishResult(result checks.Result) {
	if s.publish == nil {
		return
	}
	result.Check = s.name
	s.publish(s.name, s.checkType, checks.ApplySummary(s.summary, s.check, result))
}

// publishUnavailable records a cycle that could not see the processes it judges.
func (s *setProcessWatch) publishUnavailable(ctx context.Context, message string, data map[string]any) {
	reportUnread(ctx, &s.unreadCycles, s.publish, s.checkType, s.severity, checks.Result{Check: s.name, Message: message, Data: data})
}

// observeAlarm keeps the watch's alarm active while findings remain, so an
// operator can silence it like any other watch's. New or replaced offenders
// leave the alarm as it was; the incident opening or clearing changes it. It
// runs before the cycle's notifications, which a silence must already govern.
func (s *setProcessWatch) observeAlarm(ctx context.Context, findings int) {
	s.unreadCycles = 0
	observeWatchAlarm(ctx, s.checkType, persistedstate.WatchAlarmSlot{Active: findings > 0, Severity: s.severity.Resolved().String()})
}

// sampleUnavailable ends the message of a process list that could not be read.
const sampleUnavailable = ": sample unavailable"

// reportUnread publishes a cycle that could not see a watch's processes as
// unavailable, never as a host without findings, and counts it. The alarm shows
// the failure once it is confirmed: a single failed read (a transient /proc
// error) is not news, as for a check watch's unavailable cycle.
func reportUnread(ctx context.Context, cycles *int, publish func(string, string, checks.Result), checkType string, level severity.Level, result checks.Result) {
	result.Unavailable = true
	if publish != nil {
		publish(result.Check, checkType, result)
	}
	*cycles++
	if *cycles >= minUnavailableCycles && !observeOnlyCycle(ctx) {
		observeWatchAlarm(ctx, checkType, persistedstate.WatchAlarmSlot{Active: true, Unavailable: true, Severity: level.Resolved().String()})
	}
}

// env is the notification environment every finding carries; extra adds the
// watcher's own variables.
func (s *setProcessWatch) env(message string, extra map[string]string) map[string]string {
	env := map[string]string{sermoEnvWatch: s.name, sermoEnvCheckType: s.checkType, sermoEnvMessage: message}
	maps.Copy(env, extra)
	return env
}

// notify delivers one message through the shared dispatcher (dry run and
// panic mode suppress it) and records a live delivery on the open incident,
// which is what decides whether its recovery is announced later. It reports false
// when a reload or a stop cut the delivery.
func (s *setProcessWatch) notify(ctx context.Context, message string, env map[string]string) bool {
	if len(s.notifiers) == 0 {
		return true
	}
	return dispatchWatchFire(ctx, watchFireSpec{
		name:        s.name,
		notifiers:   s.notifiers,
		inPanic:     s.inPanic,
		dryRun:      s.dryRun,
		emit:        s.emitEvent,
		dryRunLabel: watchDryRunMessage(HookSpec{}, s.notifiers),
		panicLabel:  "panic mode: notifications suppressed",
		announced:   s.incidents.announce,
		severity:    s.severity,
	}, message, env)
}

// settle updates the aggregate incident for this cycle's finding count and,
// when the last finding cleared, emits the recovered event and notifies it if
// the incident had been announced live. A delivery a reload or a stop cut goes
// out on the next cycle without findings.
func (s *setProcessWatch) settle(ctx context.Context, findings int, message string, extra map[string]string) {
	recovered, owed := s.incidents.settle(findings)
	if recovered {
		s.emitEvent(Event{Watch: s.name, Kind: eventKindRecovered, Severity: s.severity, Message: message})
	}
	if !owed {
		return
	}
	env := s.env(message, extra)
	env[sermoEnvEvent] = eventKindRecovered
	if s.notify(ctx, recoveredMessagePrefix+message, env) {
		s.incidents.recoveryTold()
	}
}

// incidentKey identifies a sampled process's incarnation.
func (s ProcInfo) incidentKey() pidIncidentKey {
	return pidIncidentKey{pid: s.PID, startTicks: s.StartTicks}
}

// incidentKeys maps this cycle's findings to their incarnation keys.
func incidentKeys[T any](items []T, info func(T) ProcInfo) []pidIncidentKey {
	keys := make([]pidIncidentKey, len(items))
	for i := range items {
		keys[i] = info(items[i]).incidentKey()
	}
	return keys
}

// rejectSetWatchActions is the build-time counterpart of the config validator
// for a set-evaluating watch: the same then vocabulary, so an unchecked Config
// cannot widen a watch's action set.
func rejectSetWatchActions(entry map[string]any, shape config.SetWatchActions) error {
	if _, present := entry[rules.SectionPolicy]; present {
		return errors.New("policy is not valid on an " + shape.Description())
	}
	then, err := thenMap(entry)
	if err != nil || then == nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(then)) {
		if !shape.Accepts(key) {
			return fmt.Errorf("then.%s is not valid on an %s", key, shape.Description())
		}
	}
	return nil
}
