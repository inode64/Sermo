package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/emission"
	"sermo/internal/mountctl"
	"sermo/internal/notify"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/severity"
	"sermo/internal/state"
	"sermo/internal/volume"
)

const (
	watchDryRunMessageNoActions = "dry-run: no configured watch actions"
	// watchDryRunSharedActions counts the hook and notify entries every watch
	// type can contribute on top of its own native actions.
	watchDryRunSharedActions = 2
	watchDryRunMessagePrefix = "dry-run: would run "
)

// VolumeExpander grows the filesystem backing a path. Satisfied by
// volume.Expander; injected so a watch's expand action can be tested without
// touching real LVM.
type VolumeExpander interface {
	ExpandPath(ctx context.Context, path string, by int64) (volume.Result, error)
}

// ExpandSpec is a watch's native storage-expansion action (`then.expand`): grow the
// volume backing the checked path by up to By bytes (capped to the volume
// group's free space).
type ExpandSpec struct {
	By int64
}

// MountRemounter repairs a hung, stale or missing mount. Satisfied by
// mountctl.Controller; injected so a watch's remount action can be tested
// without unmounting a real filesystem.
type MountRemounter interface {
	Remount(ctx context.Context, spec mountctl.Spec) (mountctl.Result, error)
}

// ClockStepper asks the local time daemon to correct the system clock now.
// Satisfied by conn.MakeStep; injected so a watch's makestep action can be
// tested without commanding a real chronyd.
type ClockStepper func(ctx context.Context, socket string) error

// MakeStepSpec is a watch's native clock-correction action (`then.makestep`):
// ask the local chronyd to step the system clock over its Unix command socket.
// It is meant for `clock` watches, it is policy-gated with a *mandatory*
// cooldown, and it acts only on an offset breach — a step is a discontinuity,
// not a slew.
type MakeStepSpec struct {
	Socket string
}

// Watch monitors one host resource: each cycle it runs its check, advances its
// window, and fires its hook when the condition (check.OK) holds for the window.
// It is independent of services and does not use the operation engine.
type Watch struct {
	Alarms *WatchAlarms
	Name   string
	// App, when set, marks this as an application-monitoring watch: its events are
	// emitted on the App dimension (instead of Watch) so they are queryable and
	// shown per application, separate from host watches. Built by buildAppWatches.
	App       string
	CheckType string // e.g. "storage"; for sermoEnvCheckType (Result.Check is the watch name)
	Check     checks.Check
	Window    rules.Rule // carries only For/Within; used by rules.WindowState.FiresGradedAt
	Hook      HookSpec
	Runner    HookRunner
	// Notifiers receive a notification when the watch fires (the resolved
	// `then.notify` targets, or the inherited global default).
	Notifiers []notify.Notifier
	// RaidNotifyEvents filters RAID and LVM lifecycle transitions eligible for
	// the ordinary `then.notify` targets. When set, firing notifications are
	// replaced by these edge-triggered lifecycle notifications.
	RaidNotifyEvents map[string]bool
	// NotifyInterval paces re-notification while the watch stays firing. Zero
	// (the default) means notify once per firing episode, on the rising edge
	// when the alert starts. A positive value (`then.notify_interval`) re-sends
	// the notification as a reminder once that interval elapses.
	NotifyInterval time.Duration
	// Emission controls automatic firing-event and notification cadence. Empty
	// fields use the built-in on-change behavior.
	Emission emission.Policy
	// DryRun keeps watch evaluation and firing events active, but reports the
	// configured actions without executing hook, non-console notify or expand side effects.
	DryRun bool
	// Severity is how grave this watch's failures are: severity.Error (the
	// default), an advisory level below it that reports the same verdict without
	// holding against health, or severity.Critical. It changes reporting only —
	// the window, the actions and the notifications are unchanged — so nothing
	// that gates an automatic action can read an advisory as healthy.
	Severity severity.Level
	Interval time.Duration
	Now      func() time.Time
	// Sleep paces the confirming re-run of a check that just became
	// unavailable; nil uses a real, cancellable timer.
	Sleep func(time.Duration)
	Emit  func(Event)
	// Publish records the latest daemon-cycle check result for the web UI. It is
	// intentionally best-effort: watch actions and alerts must not depend on the
	// dashboard cache.
	Publish func(watch, checkType string, result checks.Result)
	// RecordAvailability persists one availability sample, for the watches whose
	// verdict is an availability statement (see checks.RecordsAvailability). Nil
	// disables it, and it is best-effort for the same reason Publish is: a full
	// disk must not stop a link-down alert from firing.
	RecordAvailability func(up bool, at time.Time)

	// RecordMetrics persists this watch's numeric readings, for the check types
	// that publish any. nil disables metric recording.
	RecordMetrics func(data map[string]any, at time.Time)

	// ForceSLA records this watch's verdict as an availability series even
	// though its check type is not in the availability set: the operator's
	// `sla: true`. The verdict gates below still apply — a verdictless or
	// advisory result never enters the series.
	ForceSLA bool
	// StateStore persists this watch's episode and pacing state. StateSlot
	// distinguishes multiple result streams exposed under the same watch name.
	StateStore WatchStateStore
	StateSlot  string
	// IsPaused reports whether this watch is currently paused by an operator.
	// Paused watches skip checks/hooks/notifies/expand/makestep until monitored again.
	IsPaused func() bool
	// InPanic reports whether the daemon-wide panic mode is on. A panicking watch
	// still runs its check and emits its firing event (so status stays visible)
	// but suppresses its hook, notifications and its expand/makestep action.
	InPanic func() bool
	// notifyMuted reads an operator's mute of this watch's notifications (or,
	// for a service watch, of its service's) and of each notifier. The check,
	// hooks and actions run as usual; only delivery is withheld.
	notifyMuted *notifyMute
	// Settling tracks startup observation for this watch. While unsettled the
	// first cycle runs checks only and suppresses firing, hooks and notifications.
	Settling *Settling
	// Cycle, when set, replaces the default single-check/single-hook behavior.
	// Stateful multi-target watches (e.g. the file watch) use it to fire one hook
	// per detected change within a cycle, which the one-Result model cannot express.
	Cycle func(ctx context.Context)
	// edges, on a stateful process watcher, is what a reload carries to the
	// watcher that replaces it, as long as configID still names the same check.
	edges    watchEdges
	configID string
	// RecoverHook runs once on the failed-to-ok edge — when a firing watch stops
	// firing — with the same env contract as Hook plus SERMO_EVENT=recovered.
	// It shares the DryRun and panic gates: a dry-run watch reports it, a
	// panicking one suppresses it, and it never runs while the watch is healthy.
	RecoverHook HookSpec
	// FireOnFail inverts the trigger: the hook fires when the check is NOT OK,
	// instead of when it is. Health checks (tcp/http/…) are healthy at OK==true, so
	// as a watch they alert on failure; condition checks (storage/load/…) alert at
	// OK==true (threshold crossed) and leave this false.
	FireOnFail bool

	// Expand, when set, runs a native storage-expansion action on a firing cycle,
	// gated by Policy so it does not run every cycle while the volume stays low.
	// It is meant for `storage` watches; the target path comes from the check
	// Result's checks.DataKeyPath data.
	Expand   *ExpandSpec
	Expander VolumeExpander

	// MakeStep, when set, asks the local time daemon to step the clock on a
	// firing cycle. It shares Policy with Expand: a watch cannot be both a
	// storage and a clock watch, so there is at most one native action.
	MakeStep      *MakeStepSpec
	Stepper       ClockStepper
	DrainOutput   *DrainOutputSpec
	OutputDrainer OutputDrainer
	// Remounter, when set, repairs the storage watch's mount on a firing cycle
	// whose check reports it hung, stale or missing (`then.remount`). It shares Policy
	// with Expand, which a cooldown makes mandatory for it.
	Remounter MountRemounter
	Policy    rules.Policy

	state          rules.WindowState
	policyState    rules.RemediationState
	firing         bool
	lastNotifyAt   time.Time // when a notification was last dispatched this firing episode
	notifyOwed     bool      // a reload or a stop cut the episode's last notification short
	recoveryOwed   owedRecovery
	settled        bool // true after the startup observation cycle completed
	stateLoaded    bool
	stateRestored  bool
	stateDirty     bool                     // a failed write must retry even if readings return to persistedState
	persistedState state.WatchRuntimeRecord // immutable snapshot; replaced after successful persistence
	unavailable    bool
	// unavailableStreak counts the consecutive unavailable cycles, and
	// unavailableSince dates the first of them.
	unavailableStreak int
	unavailableSince  time.Time
	// everAvailable records that the check produced a reading at least once,
	// so a later unavailability is a change worth confirming.
	everAvailable bool
	// legacyNotified marks a restored episode whose record predates the
	// notified level but shows a notification: the first graded cycle adopts
	// it at the episode's grade.
	legacyNotified bool
	// transitionHeard is the gravest failing RAID/LVM transition delivered
	// since the last healthy one; it persists with the runtime record.
	transitionHeard severity.Level
	// transitionsOwed are the RAID/LVM transitions whose notification a reload
	// cut short.
	transitionsOwed []owedTransition
}

// owedRecovery is what a reload or a stop kept the recovery of a closed episode
// from doing: the grade each part goes out at, unset when nothing is owed.
type owedRecovery struct {
	hook, notify severity.Level
}

// owedTransition is one RAID/LVM transition nobody was told about yet.
type owedTransition struct {
	label   string
	changed checks.Result
}

const watchEnvAssignSeparator = "="

// cycleTarget names this watch for the scheduler panic-recovery log.
func (w *Watch) cycleTarget() string { return watchSubjectPrefix + w.Name }

// RunCycle runs the check, advances the window, and fires the hook on a firing
// cycle. An evaluation/hook error is emitted, never fatal.
func (w *Watch) RunCycle(ctx context.Context) {
	ctx = w.alarmContext(ctx)
	observeOnly, skip := w.prepareCycle()
	if skip {
		return
	}
	if w.Cycle != nil {
		w.runCustomCycle(ctx, observeOnly)
		return
	}
	w.loadRuntimeState()
	w.observeResult(ctx, w.confirmedResult(ctx, checks.Execute(ctx, w.Check)), observeOnly)
}

// observeResult feeds a sampled result through the shared incident lifecycle.
// Stateful scanners use it without re-running their scan or their edge actions.
func (w *Watch) observeResult(ctx context.Context, res checks.Result, observeOnly bool) {
	ctx = w.alarmContext(ctx)
	if ctx.Err() != nil {
		return
	}
	w.loadRuntimeState()
	defer w.persistRuntimeState()
	w.publish(res)
	w.runCheckCycle(ctx, res, observeOnly)
}

// prepareCycle decides the cycle mode. Each Watch object runs its own
// observe-only first cycle: metric watches share one settling key, and the
// key alone would let a metric that cycles after its sibling go live on its
// very first cycle.
func (w *Watch) prepareCycle() (observeOnly, skip bool) {
	settleKey := settlingKeyForWatch(w)
	pending := w.Settling != nil && !w.settled && !w.Settling.Observed(settleKey)
	if w.IsPaused != nil && w.IsPaused() {
		if pending {
			w.markSettled()
		}
		w.loadRuntimeState()
		w.state.Unobserved()
		w.unavailableStreak = 0
		return false, true
	}
	return pending, false
}

func (w *Watch) runCustomCycle(ctx context.Context, observeOnly bool) {
	w.Cycle(withObserveOnly(ctx, observeOnly))
	// A scan a reload cancelled observed nothing: the next generation repeats it.
	if observeOnly && ctx.Err() == nil {
		w.markSettled()
	}
}

func (w *Watch) runCheckCycle(ctx context.Context, res checks.Result, observeOnly bool) {
	if w.updateAvailability(res) {
		w.state.InterruptClear()
		if observeOnly {
			w.markSettled()
		}
		return
	}
	w.recordMetricSamples(res)
	if observeOnly {
		// A restored episode that is still firing keeps its recorded severity:
		// the next graded cycle adopts it silently, so an unchanged episode is
		// never announced twice.
		w.reconcileRestoredEpisode(ctx, res)
		w.markSettled()
		return
	}
	w.recordAvailabilitySample(res)
	step, firing := w.evaluateFiring(ctx, res)
	ctx = captureWatchAlarmDelivery(ctx)
	w.deliverOwedTransitions(ctx)
	w.dispatchRaidTransitions(ctx, res)
	w.dispatchLVMTransition(ctx, res)
	if !firing {
		return
	}
	w.dispatchFiringActions(ctx, res, step)
}

// watchUnavailableRetryDelay is the pause before a check that just became
// unavailable is run once more.
const watchUnavailableRetryDelay = 2 * time.Second

// confirmedResult re-runs, once and after a short pause, a check that worked
// and has just become unavailable, and returns the second result, so a single
// failed lookup or a dropped packet (a DNS server slow for a moment) leaves the
// cycle available. What still fails counts toward the unavailable cycles that
// updateAvailability needs before it announces anything. A watch already known
// to be unavailable is not re-run, nor one already firing whose endpoint keeps
// failing, nor one that never produced a reading: a rate's first, baseline-less
// sample is unavailable by design.
func (w *Watch) confirmedResult(ctx context.Context, res checks.Result) checks.Result {
	if res.Observation() != checks.ObservationUnavailable {
		w.everAvailable = true
		return res
	}
	if w.unavailable || !w.everAvailable || w.firing && res.EndpointFailed {
		return res
	}
	if process.Wait(ctx, w.Sleep, watchUnavailableRetryDelay) != nil {
		return res
	}
	return checks.Execute(ctx, w.Check)
}

// busyActionsWithheld explains why a firing watch whose server answered it is
// busy ran none of its actions.
const busyActionsWithheld = "server busy: hook/expand/makestep/remount/drain_output withheld; the server answered and is not restarted"

// watchAvailabilityCheck is the notification identity of a watch's
// availability edges. It keeps them a separate incident from the watch's
// firing episode, so a probe that comes back cannot announce a still-firing
// watch as recovered or close its reminders.
const watchAvailabilityCheck = "availability"

// checkUnavailablePrefix opens the message of a watch's unavailability edge.
const checkUnavailablePrefix = "check unavailable: "

// minUnavailableCycles is how many consecutive cycles a watch must go without
// a reading before its unavailability is announced: one cycle without an answer
// is a measurement that failed (a probe timing out on a loaded host), not news.
const minUnavailableCycles = 2

// unavailabilityConfirmed reports whether the current streak of unavailable
// cycles is long enough to announce: at least minUnavailableCycles, and as
// long as the watch's own `for:` window, the patience it shows before firing.
func (w *Watch) unavailabilityConfirmed(now time.Time) bool {
	cycles, hold := minUnavailableCycles, time.Duration(0)
	if window := w.Window.For; window != nil {
		if window.Duration > 0 {
			hold = window.Duration
		} else {
			cycles = max(cycles, window.Cycles)
		}
	}
	return w.unavailableStreak >= cycles && !now.Before(w.unavailableSince.Add(hold))
}

// endpointFailureUnconfirmed reports whether a watch that is not firing yet has
// seen its endpoint fail in too few cycles to act on it. A window of its own
// already sets how long the watch waits, so each such cycle counts in it.
func (w *Watch) endpointFailureUnconfirmed() bool {
	ownWindow := w.Window.For != nil || w.Window.Within != nil
	return !ownWindow && !w.firing && w.unavailableStreak < minUnavailableCycles
}

// updateAvailability keeps an unavailable observation out of condition windows
// and, critically, out of automatic actions, unless the endpoint itself failed:
// that is what the watch is there to act on. It emits only on edges, once the
// streak is confirmed, and stores the edge state with the rest of the watch
// runtime record. Until then the alarm keeps what it showed: a cycle that came
// back before the confirmation leaves no trace beyond its own reading.
func (w *Watch) updateAvailability(res checks.Result) bool {
	observation := res.Observation()
	now := w.clock()
	switch {
	case observation != checks.ObservationUnavailable:
		w.unavailableStreak = 0
	case w.unavailableStreak == 0:
		w.unavailableStreak, w.unavailableSince = 1, now
	default:
		w.unavailableStreak++
	}
	if res.EndpointFailed && w.endpointFailureUnconfirmed() {
		return true
	}
	if observation == checks.ObservationUnavailable && !res.EndpointFailed {
		if !w.unavailable {
			if !w.unavailabilityConfirmed(now) {
				return true
			}
			w.unavailable = true
			w.emit(Event{Watch: w.Name, Kind: eventKindError, Severity: w.resultSeverity(res), Check: watchAvailabilityCheck, Message: checkUnavailablePrefix + res.Message})
		}
		w.observeAlarm(res, true, w.resultSeverity(res))
		return true
	}
	if w.unavailable {
		w.unavailable = false
		if observation == checks.ObservationSkipped {
			// A skipped cycle keeps what the alarm showed, but not the
			// unavailability this recovery ends.
			w.observeAlarmSlot(state.WatchAlarmSlot{Active: w.firing, Severity: cmp.Or(w.state.Severity(), w.Severity).Resolved().String()})
		} else {
			w.observeAlarm(res, w.firing, w.resultSeverity(res))
		}
		w.emit(Event{Watch: w.Name, Kind: eventKindRecovered, Check: watchAvailabilityCheck, Message: "check available: " + res.Message})
	}
	if observation == checks.ObservationSkipped {
		return true
	}
	return false
}

// resultSeverity is how grave this result is: the grade the check gave it, or
// the watch's resolved declaration when the result carries none. The event
// kind no longer carries it — each event records its own severity — so a
// sleeping disk that cannot be timed and a link's error counter stop looking
// like a dead disk and a dead link, per metric and across a restart.
func (w *Watch) resultSeverity(res checks.Result) severity.Level {
	return severity.Resolve(res.Severity, w.Severity)
}

// watchStep is one live cycle of the watch's firing episode.
type watchStep struct {
	wasFiring bool
	// announce is set when the episode opened (within the emission policy) or
	// escalated: the cycles whose firing event and notification go out.
	announce  bool
	escalated bool
	// level is the episode's sustained severity (escalate and hold).
	level severity.Level
}

func (w *Watch) triggered(res checks.Result) bool {
	// Actions consume the raw predicate just like rule conditions do. Observation
	// owns availability, while FireOnFail remains the explicit mapping from this
	// watch's predicate to its firing condition.
	return res.OK != w.FireOnFail
}

func (w *Watch) evaluateFiring(ctx context.Context, res checks.Result) (watchStep, bool) {
	fired := w.triggered(res)
	// An episode restored from before severity was kept, and closing before
	// any graded cycle, takes the watch's own grade.
	legacy := cmp.Or(w.state.Severity(), w.resultSeverity(res))
	w.adoptLegacyNotification(legacy)
	announced := w.state.Notified()
	episode := w.state.FiresGradedAt(w.Window, fired, w.resultSeverity(res), w.clock())
	w.observeAlarm(res, episode.Firing, episode.Severity)
	if !episode.Firing {
		if w.firing {
			w.recover(ctx, res, cmp.Or(episode.Severity, legacy), announced)
		} else if !fired {
			w.finishRecovery(ctx, res)
		}
		if !w.DryRun {
			w.Policy.RecoverAfterCooldown(&w.policyState, w.clock())
		}
		return watchStep{}, false
	}
	step := watchStep{wasFiring: w.firing, level: episode.Severity}
	// A recovery still owed is moot: the condition is back.
	w.firing, w.recoveryOwed = true, owedRecovery{}
	if !fired {
		// A clear window is holding the episode open: the condition is not met
		// this cycle, so hooks/notify/expand must not run on it.
		return step, false
	}
	step.escalated = step.wasFiring && episode.Raised
	step.announce = w.shouldEmitFiring(step.wasFiring) || step.escalated
	return step, true
}

// adoptLegacyNotification records the notification a restored pre-grading
// episode delivered, at level — the episode's own grade — so its recovery
// reaches the notifiers that heard it.
func (w *Watch) adoptLegacyNotification(level severity.Level) {
	if w.legacyNotified {
		w.legacyNotified = false
		w.state.MarkNotified(level)
	}
}

// recover closes the firing episode at level, the gravest severity it
// reached; announced is the gravest level it notified at.
func (w *Watch) recover(ctx context.Context, res checks.Result, level, announced severity.Level) {
	w.firing = false
	w.observeAlarm(res, false, level)
	w.lastNotifyAt, w.notifyOwed = time.Time{}, false
	w.emit(Event{Watch: w.Name, Kind: eventKindRecovered, Severity: level, Message: res.Message})
	w.recoveryOwed = owedRecovery{hook: level, notify: announced}
	w.finishRecovery(ctx, res)
}

// finishRecovery runs what the last recovery still owes: all of it on the cycle
// that closed the episode, and on a later healthy one the part a reload or a stop
// cut short.
func (w *Watch) finishRecovery(ctx context.Context, res checks.Result) {
	ctx = captureWatchAlarmDelivery(ctx)
	if level := w.recoveryOwed.hook; level.Valid() {
		if !w.runRecoverHook(ctx, res, level) {
			return
		}
		w.recoveryOwed.hook = ""
	}
	if w.notifyRecovery(ctx, res, w.recoveryOwed.notify) {
		w.recoveryOwed.notify = ""
	}
}

// notifyRecovery tells the watch's notifiers that an announced episode ended,
// at announced — the gravest level it delivered — so exactly the notifiers
// that heard the incident hear it is over. An episode that notified no one,
// or a RAID/LVM watch announcing its own transitions (on_good), sends nothing. It
// reports false when a reload or a stop cut the delivery.
func (w *Watch) notifyRecovery(ctx context.Context, res checks.Result, announced severity.Level) bool {
	if !announced.Valid() || len(w.Notifiers) == 0 || len(w.RaidNotifyEvents) > 0 || (w.InPanic != nil && w.InPanic()) {
		return true
	}
	env := hookEnv(w.Name, w.CheckType, res, announced)
	env[sermoEnvEvent] = eventKindRecovered
	msg := watchMessage(w.Name, recoveredMessagePrefix+res.Message, env)
	_, cut := dispatchNotifyFiltered(ctx, w.Notifiers, msg, w.Name, w.emit, dryRunFilter(w.DryRun))
	return !cut
}

// runRecoverHook executes the recovery-edge hook, honoring the same dry-run and
// panic gates the firing-side actions honor. It reports false when a reload or a
// stop cut the hook.
func (w *Watch) runRecoverHook(ctx context.Context, res checks.Result, level severity.Level) bool {
	if len(w.RecoverHook.Command) == 0 || res.ActionBlocked {
		return true
	}
	if w.DryRun {
		w.emit(Event{Watch: w.Name, Kind: eventKindDryRun, Message: "dry-run: recover hook " + strings.Join(w.RecoverHook.Command, " ")})
		return true
	}
	if w.InPanic != nil && w.InPanic() {
		w.emit(Event{Watch: w.Name, Kind: eventKindPanicSuppressed, Message: "panic mode: recover hook suppressed"})
		return true
	}
	env := hookEnv(w.Name, w.CheckType, res, level)
	env[sermoEnvEvent] = eventKindRecovered
	if err := w.RecoverHook.Run(ctx, w.Runner, env); err != nil {
		w.emit(Event{Watch: w.Name, Kind: eventKindHookFail, Message: "recover hook: " + err.Error()})
		return ctx.Err() == nil
	}
	w.emit(Event{Watch: w.Name, Kind: eventKindHook, Message: "recover hook: " + res.Message})
	return true
}

func (w *Watch) dispatchFiringActions(ctx context.Context, res checks.Result, step watchStep) {
	if step.announce {
		w.emit(Event{Watch: w.Name, Kind: eventKindFiring, Severity: step.level, Message: res.Message, Output: resultOutput(res)})
	}
	if len(w.Hook.Command) == 0 && len(w.Notifiers) == 0 && w.Expand == nil && w.MakeStep == nil && w.Remounter == nil && w.DrainOutput == nil {
		return
	}
	env := hookEnv(w.Name, w.CheckType, res, step.level)
	if w.DryRun {
		if step.announce {
			w.emit(Event{Watch: w.Name, Kind: eventKindDryRun, Message: w.dryRunMessage()})
		}
		w.notifyFiring(ctx, step, watchMessage(w.Name, res.Message, env))
		return
	}
	if w.InPanic != nil && w.InPanic() {
		if step.announce {
			w.emit(Event{Watch: w.Name, Kind: eventKindPanicSuppressed, Message: "panic mode: hook/notify/expand/makestep/remount/drain_output suppressed"})
		}
		return
	}
	if res.Busy || res.ActionBlocked {
		// The server answered it is alive but cannot serve now: report it,
		// never act on it, so a hook cannot restart a saturated server.
		if step.announce {
			message := busyActionsWithheld
			if res.ActionBlocked {
				message = "advisory observation: hook/expand/makestep/remount/drain_output withheld"
			}
			w.emit(Event{Watch: w.Name, Kind: eventKindSuppressed, Message: message})
		}
		w.notifyFiring(ctx, step, watchMessage(w.Name, res.Message, env))
		return
	}

	if w.Remounter != nil {
		w.runRemount(ctx, res, step.announce)
	}
	if w.Expand != nil && w.Expander != nil {
		w.runExpand(ctx, res, step.announce)
	}
	if w.MakeStep != nil && w.Stepper != nil {
		w.runMakeStep(ctx, res, step.announce)
	}
	if w.DrainOutput != nil && w.OutputDrainer != nil {
		w.runDrainOutput(ctx, res, step.announce)
	}
	runWatchHook(ctx, w.Hook, w.Runner, w.emit, w.Name, res.Message, env)
	w.notifyFiring(ctx, step, watchMessage(w.Name, res.Message, env))
}

// notifyFiring sends a firing cycle's notification when the cadence calls for
// one — only to the console in dry-run mode — and records the level a live
// notification announced at, so the recovery reaches the same audience. A RAID/LVM watch
// announces its own transitions instead.
func (w *Watch) notifyFiring(ctx context.Context, step watchStep, msg notify.Message) {
	muted, _ := notifyMutedFrom(ctx)
	if !watchAlarmDeliveryAllowed(ctx) || len(w.RaidNotifyEvents) > 0 || !w.shouldNotify(step, muted) {
		return
	}
	now := w.clock()
	announced, cut := dispatchNotifyFiltered(ctx, w.Notifiers, msg, w.Name, w.emit, dryRunFilter(w.DryRun))
	// The generation or the daemon that takes over sends what this one could not.
	w.notifyOwed = cut
	if !cut {
		w.lastNotifyAt = now
	}
	// A dry-run notification reaches the console only, and a muted one no one:
	// the audience a later live recovery must match is the one that really
	// heard the episode.
	if announced && !w.DryRun && !muted {
		w.state.MarkNotified(step.level)
	}
}

func (w *Watch) dispatchLVMTransition(ctx context.Context, res checks.Result) {
	if !w.RaidNotifyEvents[checks.LVMNotifyOnChange] {
		return
	}
	transition, ok := checks.LVMTransitionFromResult(res)
	if !ok {
		return
	}
	changed := res
	// Result.Data is optional, so clone into a fresh map: maps.Clone(nil) is nil
	// and the transition keys below would panic writing to it.
	changed.Data = make(map[string]any, len(res.Data))
	maps.Copy(changed.Data, res.Data)
	changed.Data["old_state"] = transition.OldState
	changed.Data["new_state"] = transition.NewState
	changed.Data["lvm_reasons"] = transition.Reasons
	changed.Data["lvm_previous_reasons"] = transition.PreviousReasons
	changed.Message = fmt.Sprintf("lvm state %s -> %s", transition.OldState, transition.NewState)
	w.deliverTransition(ctx, "LVM", changed)
}

func (w *Watch) dispatchRaidTransitions(ctx context.Context, res checks.Result) {
	if len(w.RaidNotifyEvents) == 0 {
		return
	}
	arrayChanges := map[string][]checks.RaidTransition{}
	for _, transition := range checks.RaidTransitions(res) {
		if !w.RaidNotifyEvents[transition.Event] {
			continue
		}
		if transition.Event == checks.RaidNotifyOnArrayChange {
			arrayChanges[transition.Array] = append(arrayChanges[transition.Array], transition)
			continue
		}
		w.deliverTransition(ctx, raidTransitionLabel, raidTransitionResult(res, transition))
	}
	for _, array := range slices.Sorted(maps.Keys(arrayChanges)) {
		w.deliverTransition(ctx, raidTransitionLabel, raidTransitionResult(res, combineRaidArrayChanges(array, arrayChanges[array])))
	}
}

// raidTransitionLabel names a RAID transition in its panic-mode event.
const raidTransitionLabel = "RAID"

// deliverTransition sends the notification of one RAID/LVM transition, with the
// dry-run and panic gates every watch notification has.
func (w *Watch) deliverTransition(ctx context.Context, label string, changed checks.Result) {
	level := w.transitionSeverity(changed)
	msg := watchMessage(w.Name, changed.Message, transitionEnv(w.Name, w.CheckType, changed, level))
	if w.DryRun {
		dispatchNotifyFiltered(ctx, w.Notifiers, msg, w.Name, w.emit, dryRunConsoleNotifier)
		return
	}
	if w.InPanic != nil && w.InPanic() {
		w.emit(Event{Watch: w.Name, Kind: eventKindPanicSuppressed, Message: "panic mode: " + label + " notification suppressed: " + changed.Message})
		return
	}
	if _, cut := dispatchNotify(ctx, w.Notifiers, msg, w.Name, w.emit); cut {
		w.transitionsOwed = append(w.transitionsOwed, owedTransition{label: label, changed: changed})
		return
	}
	w.noteTransition(ctx, changed, level)
}

// deliverOwedTransitions sends the transitions whose notification a reload cut:
// the check compares samples, so it never reports them again.
func (w *Watch) deliverOwedTransitions(ctx context.Context) {
	owed := w.transitionsOwed
	w.transitionsOwed = nil
	for _, transition := range owed {
		w.deliverTransition(ctx, transition.label, transition.changed)
	}
}

// transitionSeverity grades a RAID/LVM lifecycle notification: the result's
// own grade while the array or volume is failing; once it is healthy again,
// the gravest failing transition delivered since the last healthy one, so the
// recovery reaches exactly the channels that heard the failure, and info when
// none did.
func (w *Watch) transitionSeverity(res checks.Result) severity.Level {
	if res.Observation() == checks.ObservationFailing {
		return w.resultSeverity(res)
	}
	return severity.Max(severity.Info, w.transitionHeard)
}

// transitionEnv is a RAID/LVM transition's hook environment; a healthy
// transition is the incident's recovery and says so, so a transport paints it
// as good news.
func transitionEnv(name, checkType string, res checks.Result, level severity.Level) map[string]string {
	env := hookEnv(name, checkType, res, level)
	if res.Observation() != checks.ObservationFailing {
		env[sermoEnvEvent] = eventKindRecovered
	}
	return env
}

// noteTransition records a live RAID/LVM notification that was delivered:
// a failing one raises the level the next healthy transition reports at, unless
// a mute or a silenced alarm keeps it from everyone, and a healthy one closes the
// incident.
func (w *Watch) noteTransition(ctx context.Context, res checks.Result, level severity.Level) {
	if res.Observation() == checks.ObservationFailing {
		if muted, _ := notifyMutedFrom(ctx); !muted && watchAlarmDeliveryAllowed(ctx) {
			w.transitionHeard = severity.Max(w.transitionHeard, level)
		}
		return
	}
	w.transitionHeard = ""
}

func combineRaidArrayChanges(array string, changes []checks.RaidTransition) checks.RaidTransition {
	fields := make([]string, 0, len(changes))
	oldValues := make([]string, 0, len(changes))
	newValues := make([]string, 0, len(changes))
	members := make([]string, 0, len(changes))
	for _, change := range changes {
		field := change.Field
		if change.Member != "" {
			members = append(members, change.Member)
			field = change.Member + "." + field
		}
		fields = append(fields, field)
		oldValues = append(oldValues, field+"="+change.Old)
		newValues = append(newValues, field+"="+change.New)
	}
	return checks.RaidTransition{
		Event: checks.RaidNotifyOnArrayChange, Array: array,
		Member: strings.Join(members, ","), Field: strings.Join(fields, ","),
		Old: strings.Join(oldValues, "; "), New: strings.Join(newValues, "; "),
	}
}

func raidTransitionResult(base checks.Result, transition checks.RaidTransition) checks.Result {
	result := base
	// See dispatchLVMTransition: Result.Data may be nil, so build a fresh map
	// rather than cloning one that the writes below would panic on.
	result.Data = make(map[string]any, len(base.Data))
	maps.Copy(result.Data, base.Data)
	delete(result.Data, checks.DataKeyRaidTransitions)
	delete(result.Data, checks.DataKeyRaidMembers)
	result.Data["raid_event"] = transition.Event
	result.Data["raid_array"] = transition.Array
	result.Data["raid_member"] = transition.Member
	result.Data["raid_field"] = transition.Field
	result.Data[checks.DataKeyOld] = transition.Old
	result.Data[checks.DataKeyNew] = transition.New
	result.Data[checks.DataKeyRaidOperation] = transition.Operation
	if transition.HasProgress {
		result.Data[checks.DataKeyRaidProgressPct] = transition.Progress
	}
	result.Message = raidTransitionMessage(transition)
	return result
}

// raidSubjectPrefix names a RAID array as the subject of a transition message.
const raidSubjectPrefix = "raid "

func raidTransitionMessage(transition checks.RaidTransition) string {
	switch transition.Event {
	case checks.RaidNotifyOnDegraded:
		return raidSubjectPrefix + transition.Array + " degraded"
	case checks.RaidNotifyOnRecovering:
		return raidSubjectPrefix + transition.Array + " reconstruction started"
	case checks.RaidNotifyOnGood:
		return raidSubjectPrefix + transition.Array + " is healthy after reconstruction"
	case checks.RaidNotifyOnArrayChange:
		target := raidSubjectPrefix + transition.Array
		if transition.Member != "" {
			target += " member " + transition.Member
		}
		return fmt.Sprintf("%s %s changed: %s -> %s", target, transition.Field, transition.Old, transition.New)
	default:
		return raidSubjectPrefix + transition.Array + " changed"
	}
}

func (w *Watch) publish(res checks.Result) {
	if w.Publish != nil {
		w.Publish(w.Name, w.CheckType, res)
	}
}

type observeOnlyKey struct{}

func withObserveOnly(ctx context.Context, observe bool) context.Context {
	if observe {
		return context.WithValue(ctx, observeOnlyKey{}, true)
	}
	return ctx
}

func observeOnlyCycle(ctx context.Context) bool {
	v, _ := ctx.Value(observeOnlyKey{}).(bool)
	return v
}

func (w *Watch) markSettled() {
	w.settled = true
	w.Settling.MarkObserved(settlingKeyForWatch(w))
}

// clock returns the current time, honoring an injected w.Now for tests.
func (w *Watch) clock() time.Time {
	return clockOrNow(w.Now)()
}

// shouldNotify reports whether the watch should dispatch a notification this
// firing cycle. It notifies on the rising edge (when the alert starts) and on
// every escalation; if NotifyInterval is set, it re-notifies as a reminder at
// the held severity once that interval elapses while the watch stays firing,
// counted from the last announcement. lastNotifyAt is reset on recovery, so a
// fresh firing episode always notifies again. A reminder of an incident that was
// announced waits for a mute to end instead of being spent on it.
func (w *Watch) shouldNotify(step watchStep, muted bool) bool {
	if w.emissionPolicy().Notify == emission.ModeEveryCycle {
		return true
	}
	if !step.wasFiring || step.escalated {
		return true
	}
	if muted && w.state.Notified().Valid() {
		return false
	}
	return w.notifyOwed || w.NotifyInterval > 0 && w.clock().Sub(w.lastNotifyAt) >= w.NotifyInterval
}

func (w *Watch) shouldEmitFiring(wasFiring bool) bool {
	return emission.ShouldRepeat(w.emissionPolicy().Events, !wasFiring)
}

func (w *Watch) emissionPolicy() emission.Policy {
	return emission.Resolve(w.Emission, emission.Default())
}

// runExpand performs the native storage-expansion action on a firing cycle, gated
// by Policy. The action is attempted at most once per cooldown window even while
// the volume stays low; an attempt (success or failure) records the time so a
// failing expansion is not retried every cycle.
func (w *Watch) runExpand(ctx context.Context, res checks.Result, emitSkipped bool) {
	// A missing, hung or stale mount makes the path read the parent filesystem, or
	// nothing: growing a volume then grows the wrong one.
	if failure := cfgval.String(res.Data[checks.DataKeyMountFailure]); failure != "" {
		w.skipNativeAction(eventKindExpandSkipped, "mount "+failure+", not a space shortage", emitSkipped)
		return
	}
	at, allowed := w.allowNativeAction(eventKindExpandSkipped, emitSkipped)
	if !allowed {
		return
	}
	path := cfgval.String(res.Data[checks.DataKeyPath])
	r, err := w.Expander.ExpandPath(withExpandWatch(ctx, w.Name), path, w.Expand.By)
	// A collision with a running (manual) expansion also starts the cooldown:
	// that expansion is already growing the volume this cycle wanted to grow.
	w.policyState.Record(at, w.Policy)
	if errors.Is(err, errExpandInProgress) {
		w.skipNativeAction(eventKindExpandSkipped, err.Error(), emitSkipped)
		return
	}
	if err != nil {
		w.emit(Event{Watch: w.Name, Kind: eventKindExpandFailed, Message: err.Error()})
		return
	}
	w.emit(Event{Watch: w.Name, Kind: eventKindExpand, Message: expandSuccessMessage(path, r)})
}

// allowNativeAction applies the watch policy to a native action (expand,
// remount, makestep) and returns the attempt time the caller records once the
// action ran. A refusal is reported as skippedKind on announcing cycles.
func (w *Watch) allowNativeAction(skippedKind string, emitSkipped bool) (time.Time, bool) {
	at := w.clock()
	allowed, reason := w.Policy.Allow(&w.policyState, at)
	if !allowed {
		w.skipNativeAction(skippedKind, reason, emitSkipped)
	}
	return at, allowed
}

// skipNativeAction reports why a native action did not run, only on the cycles
// that announce, so a lasting condition does not log a skip every cycle.
func (w *Watch) skipNativeAction(kind, reason string, emitSkipped bool) {
	if emitSkipped {
		w.emit(Event{Watch: w.Name, Kind: kind, Message: reason})
	}
}

// runRemount repairs a hung, stale or missing mount on a firing cycle, gated by
// Policy like the other native actions: an attempt, successful or not, starts
// the cooldown, so a server that stays down is not unmounted every cycle. A
// watch firing for space alone has nothing to remount.
func (w *Watch) runRemount(ctx context.Context, res checks.Result, emitSkipped bool) {
	failure := cfgval.String(res.Data[checks.DataKeyMountFailure])
	// An access mode mismatch may reflect a kernel safety decision.
	switch failure {
	case checks.MountFailureHung, checks.MountFailureMissing, checks.MountFailureStale:
	default:
		return
	}
	at, allowed := w.allowNativeAction(eventKindRemountSkipped, emitSkipped)
	if !allowed {
		return
	}
	path := cfgval.String(res.Data[checks.DataKeyPath])
	r, err := w.Remounter.Remount(ctx, mountctl.Spec{Name: w.Name, Path: path})
	w.policyState.Record(at, w.Policy)
	if err != nil {
		w.emit(Event{Watch: w.Name, Kind: eventKindRemountFailed, Message: fmt.Sprintf("%s (%s): %v", path, failure, err)})
		return
	}
	w.emit(Event{Watch: w.Name, Kind: eventKindRemount, Message: fmt.Sprintf("%s (%s): %s", path, failure, r.Message)})
}

// runMakeStep asks the local time daemon to step the clock on a firing cycle.
// Unlike expand the cooldown is mandatory (docs/safety.md "Rate limiting"): a
// clock step is a discontinuity, so it runs at most once per cooldown window
// and an attempt — successful or not — records the time, so a failing daemon
// is not hammered.
func (w *Watch) runMakeStep(ctx context.Context, res checks.Result, emitSkipped bool) {
	// A clock watch fails for several reasons and only an offset breach is one a
	// step can fix. Stepping because the source is unsynchronized would jump the
	// clock by an unknown or zero correction, which is the harm this guard
	// exists to prevent.
	if code := cfgval.String(res.Data[checks.DataKeyClockFailure]); code != checks.ClockFailureOffset {
		w.skipNativeAction(eventKindMakeStepSkipped, makeStepSkipReason(code), emitSkipped)
		return
	}
	at, allowed := w.allowNativeAction(eventKindMakeStepSkipped, emitSkipped)
	if !allowed {
		return
	}
	err := w.Stepper(ctx, w.MakeStep.Socket)
	w.policyState.Record(at, w.Policy)
	if err != nil {
		w.emit(Event{Watch: w.Name, Kind: eventKindMakeStepFailed, Message: err.Error()})
		return
	}
	w.emit(Event{Watch: w.Name, Kind: eventKindMakeStep, Message: makeStepSuccessMessage(w.MakeStep.Socket, res)})
}

// makeStepSkipReason explains a skip in the operator's terms: which failure the
// check actually reported, and why a step would not address it.
func makeStepSkipReason(code string) string {
	if code == "" {
		return "no clock sample to correct"
	}
	return "not an offset breach (" + code + ")"
}

func makeStepSuccessMessage(socket string, res checks.Result) string {
	return fmt.Sprintf("%s: stepped the system clock (%s)", socket, res.Message)
}

func expandSuccessMessage(path string, r volume.Result) string {
	return fmt.Sprintf("%s: grew %s/%s by %s", path, r.VG, r.LV, checks.HumanizeSignedBytes(r.GrewBytes))
}

// watchDryRunMessage names the actions a firing watch would run. native lists
// the watch type's own action keys (expand, makestep, kill) in the order they
// dispatch; the hook and notify tail is the same for every watch type.
func watchDryRunMessage(hook HookSpec, notifiers []notify.Notifier, native ...string) string {
	actions := make([]string, 0, len(native)+watchDryRunSharedActions)
	actions = append(actions, native...)
	if len(hook.Command) > 0 {
		actions = append(actions, config.WatchThenKeyHook)
	}
	if len(notifiers) > 0 {
		actions = append(actions, rules.RuleFieldNotify)
	}
	if len(actions) == 0 {
		return watchDryRunMessageNoActions
	}
	return watchDryRunMessagePrefix + strings.Join(actions, displayListSeparator)
}

func (w *Watch) dryRunMessage() string {
	var native []string
	if w.Expand != nil {
		native = append(native, config.WatchThenKeyExpand)
	}
	if w.MakeStep != nil {
		native = append(native, config.WatchThenKeyMakeStep)
	}
	if w.Remounter != nil {
		native = append(native, config.WatchThenKeyRemount)
	}
	if w.DrainOutput != nil {
		native = append(native, config.WatchThenKeyDrainOutput)
	}
	msg := watchDryRunMessage(w.Hook, w.Notifiers, native...)
	if len(native) == 0 {
		return msg
	}
	if allowed, reason := w.Policy.Allow(&w.policyState, w.clock()); !allowed && reason != "" {
		return msg + " (suppressed: " + reason + ")"
	}
	return msg
}

func (w *Watch) emit(e Event) {
	// App-watches reuse the whole Watch cycle but record their events on the App
	// dimension so they are queryable and displayed per application, not mixed
	// with host watches. RunCycle/dispatchNotify build events with Watch set;
	// reroute that identity to App here in one place.
	if w.App != "" {
		e.App = w.App
		e.Watch = ""
	}
	e.slot = w.StateSlot
	emitSafe(w.Emit, e)
}

// dispatchNotify delivers msg to each notifier, emitting one event per result. A
// failed delivery is reported but never aborts the cycle (other targets and the
// hook still run) — notifications are best-effort. Only a delivery that a reload
// or a stop cut short is owed; announced is false when that befell all of them.
func dispatchNotify(ctx context.Context, notifiers []notify.Notifier, msg notify.Message, watch string, emit func(Event)) (announced, cut bool) {
	return dispatchNotifyFiltered(ctx, notifiers, msg, watch, emit, nil)
}

func dispatchNotifyFiltered(ctx context.Context, notifiers []notify.Notifier, msg notify.Message, watch string, emit func(Event), allow func(notify.Notifier) bool) (announced, cut bool) {
	report := deliveryReport(emit, Event{Watch: watch})
	finished := false
	deliverNotification(ctx, notifiers, msg, allow, func(n notify.Notifier, err error) {
		report(n, err)
		if err != nil && ctx.Err() != nil && !errors.As(err, new(notificationsMutedError)) {
			cut = true
			return
		}
		finished = true
	})
	return finished || !cut, cut
}

func dryRunConsoleNotifier(n notify.Notifier) bool {
	return n != nil && n.Type() == notify.TypeWall
}

// panicHookNotifySuppressed is the panic label of a watcher whose only actions are
// its hook and its notifiers.
const panicHookNotifySuppressed = "panic mode: hook/notify suppressed"

// watchFireSpec carries the shared wiring a watcher needs to dispatch one
// fire: the dry-run/panic gates, the hook, an optional extra action, and the
// notify fan-out.
type watchFireSpec struct {
	name        string
	hook        HookSpec
	runner      HookRunner
	notifiers   []notify.Notifier
	inPanic     func() bool
	dryRun      bool
	emit        func(Event)
	dryRunLabel string // rendered actions for the dry-run event
	panicLabel  string // suppression notice for panic mode
	// action runs between the hook and the notify fan-out (e.g. kill). It reports
	// false when a reload or a stop cut it.
	action func() bool
	// announced runs once the notification went out live to the notifiers:
	// not in dry-run or panic mode, nor muted or silenced. A hook or an action
	// that ran is no announcement a later recovery is owed for.
	announced func()
	severity  severity.Level
}

// runWatchHook runs a watch hook and emits its hook/hook-failed completion
// event; the shape every watcher shares. It reports false when a reload or a stop
// cut the hook.
func runWatchHook(ctx context.Context, hook HookSpec, runner HookRunner, emit func(Event), watch, msg string, env map[string]string) bool {
	if len(hook.Command) == 0 {
		return true
	}
	if err := hook.Run(ctx, runner, env); err != nil {
		failure := err.Error()
		if msg != "" {
			failure = msg + ": " + failure
		}
		emit(Event{Watch: watch, Kind: eventKindHookFail, Message: failure})
		return ctx.Err() == nil
	}
	emit(Event{Watch: watch, Kind: eventKindHook, Message: msg})
	return true
}

// dispatchWatchFire applies the dry-run → panic → hook → action → notify tail
// every watcher fire ends with. It reports whether the fire is complete: one that
// a reload or a stop cut short is owed, and the watcher must not remember it as
// done. Individual delivery failures are reported through events.
func dispatchWatchFire(ctx context.Context, spec watchFireSpec, msg string, env map[string]string) bool {
	ctx = captureWatchAlarmDelivery(ctx)
	env[sermoEnvSeverity] = spec.severity.Resolved().String()
	if spec.dryRun {
		spec.emit(Event{Watch: spec.name, Kind: eventKindDryRun, Message: spec.dryRunLabel + ": " + msg})
		_, cut := dispatchNotifyFiltered(ctx, spec.notifiers, watchMessage(spec.name, msg, env), spec.name, spec.emit, dryRunConsoleNotifier)
		return !cut
	}
	if spec.inPanic != nil && spec.inPanic() {
		spec.emit(Event{Watch: spec.name, Kind: eventKindPanicSuppressed, Message: spec.panicLabel + ": " + msg})
		return true
	}
	if !runWatchHook(ctx, spec.hook, spec.runner, spec.emit, spec.name, msg, env) {
		return false
	}
	if ctx.Err() != nil && (spec.action != nil || len(spec.notifiers) > 0) {
		return false // what is left could only fail
	}
	if spec.action != nil && !spec.action() {
		return false
	}
	announced, cut := dispatchNotify(ctx, spec.notifiers, watchMessage(spec.name, msg, env), spec.name, spec.emit)
	// A muted notification reached no one, like a silenced alarm's: it must
	// not count as the delivery that later announces the recovery.
	muted, _ := notifyMutedFrom(ctx)
	if announced && len(spec.notifiers) > 0 && watchAlarmDeliveryAllowed(ctx) && !muted && spec.announced != nil {
		spec.announced()
	}
	return !cut
}

// watchMessage builds a notification from a fired watch's message and hook env.
func watchMessage(name, message string, env map[string]string) notify.Message {
	var body strings.Builder
	body.WriteString(message)
	body.WriteString("\n\n")
	for _, k := range slices.Sorted(maps.Keys(env)) {
		body.WriteString(k + watchEnvAssignSeparator + env[k] + appLineSeparator)
	}
	level := severity.Level(env[sermoEnvSeverity]).Resolved()
	return notify.Message{
		Subject:  watchSubject(name, message, level),
		Body:     body.String(),
		Fields:   env,
		Severity: level,
	}
}

// watchSubject renders the notification subject. The grade says so in the
// subject line, which is the one string an operator reads in mail or chat before
// deciding whether to get up; an error keeps the unmarked form it always had.
func watchSubject(name, message string, level severity.Level) string {
	return subjectPrefix(level) + " " + name + ": " + message
}

// hookEnv builds the SERMO_* environment for a hook. Beyond the always-present
// SERMO_WATCH/CHECK_TYPE/MESSAGE/SEVERITY, every Result.Data key is exported as
// SERMO_<UPPER_KEY> (non-alphanumerics become "_") so any check's metadata
// reaches the hook without per-type code. level is the severity the episode
// announces — its held high-water mark, not necessarily this sample's grade.
func hookEnv(name, checkType string, res checks.Result, level severity.Level) map[string]string {
	env := map[string]string{
		sermoEnvWatch:     name,
		sermoEnvCheckType: checkType,
		sermoEnvMessage:   strings.TrimSpace(res.Message),
		sermoEnvSeverity:  level.Resolved().String(),
	}
	for k, v := range res.Data {
		env[sermoEnvPrefix+envKey(k)] = strings.TrimSpace(cfgval.String(v))
	}
	return env
}

// envKey uppercases a Data key and replaces any non-alphanumeric rune with "_".
func envKey(k string) string {
	var b strings.Builder
	for _, r := range k {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(unicode.ToUpper(r))
		case (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}

// recordAvailabilitySample persists one point of this watch's availability
// series, for the check types whose verdict is an availability statement.
//
// It sits after the unavailable and observe-only gates on purpose, so the three
// things that are not downtime never enter the series: a check that could not
// look at its endpoint, a startup cycle that only observed, and — through
// CountsTowardHealth — a verdictless or advisory result. A watch reporting
// `reports: state` is a sensor, and one marked `severity: warning` is an
// advisory; neither is an outage, exactly as in a service.
func (w *Watch) recordAvailabilitySample(res checks.Result) {
	if w.RecordAvailability == nil {
		return
	}
	if !w.ForceSLA && !checks.RecordsAvailability(w.CheckType, res.Data) {
		return
	}
	if !res.CountsTowardHealth() {
		return
	}
	w.RecordAvailability(res.Observation().Healthy(), w.clock())
}

// recordMetricSamples persists one point of each numeric series this watch's
// check publishes.
//
// Unlike availability it sits before the observe-only gate and applies no verdict
// test, because a measurement is not a verdict: a settling cycle measured the
// host just as truthfully as a live one, a `reports: state` sensor exists to be
// read rather than judged, and an advisory's number is the reason it is advisory.
// Only a check that could not run has nothing to record, and the caller has
// already returned for that.
func (w *Watch) recordMetricSamples(res checks.Result) {
	if w.RecordMetrics == nil || len(res.Data) == 0 {
		return
	}
	w.RecordMetrics(res.Data, w.clock())
}
