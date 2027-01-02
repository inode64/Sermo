package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"

	"sermo/internal/appinspect"
	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/emission"
	"sermo/internal/hostfs"
	"sermo/internal/metrics"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/output"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
	"sermo/internal/severity"
	"sermo/internal/state"
)

// Worker monitors one service. A cycle runs the service's checks, evaluates its
// rules (guards gate remediation), and runs at most one remediation action
// through the shared operation engine when policy allows.
type Worker struct {
	Service   string
	Unit      string
	Rules     []rules.Rule
	Policy    rules.Policy
	State     *rules.RemediationState
	CheckDeps checks.Deps
	// CycleStatus is the unit status the cycle's declared checks read: an
	// inactive unit waiting for its socket, timer or path unit reads idle.
	// Inline service leaves of rules and guards read it too, so they agree
	// with the declared check. CheckDeps.Status stays the live query that
	// judges an operation. Nil reads CheckDeps.Status.
	CycleStatus func(context.Context) (servicemgr.Status, error)

	reloadOnUpgrade bool

	// Interval overrides how often this worker runs a cycle. <=0 means the
	// scheduler's global interval (engine.interval). It is also the resolution
	// a per-check interval is rounded to.
	Interval time.Duration

	// Gates holds per-check interdependencies (by check name). CheckGate says when
	// a dependency evaluated this cycle, or a changed file, skips the check.
	Gates map[string]CheckGate

	// cycle counts scheduler ticks for this worker, including paused cycles, so a
	// long `unmonitor` does not desynchronize per-check `interval` scheduling.
	cycle int

	// settlingUnread is set for a cycle whose operation marker could not be
	// read: an operation may be in progress, or a relaunch whose lock is already
	// released may be unread, so the cycle must not remediate.
	settlingUnread bool

	// cycleRan lists the check names that actually ran this cycle (not reused from
	// the cache because of a per-check interval). Requires gates consult only deps
	// present here so a stale cached failure cannot skip a dependent check.
	cycleRan map[string]bool
	// refreshChecks runs every check in the next cycle that runs any, whatever
	// its interval. The cycle that observes a finished operation must not leave
	// the next rule cycle a reading taken before it: a stale_libraries result
	// from just before a manual restart otherwise restarted the database a second
	// time. A cycle that ran no checks (paused, unit inactive) may have been the
	// one that observed the operation, so the readings before it are due as well.
	refreshChecks bool

	// cycleFailOutput is this cycle's concatenated failing-check command output,
	// attached to alert events so the operator sees why the rule fired.
	cycleFailOutput string

	// checkEpisodes remembers which required checks were failing at the end of
	// the previous observed cycle, and the gravest grade each failure reached, so
	// a change of health is reported once instead of every cycle and an
	// escalation once more. Only checks that ran are updated, so a per-check
	// interval does not read as a recovery.
	checkEpisodes map[string]checkEpisode

	// reportedChecks indexes the immutable rule set; reloading replaces the worker.
	reportedChecks map[string]bool
	// busyReportedChecks are the ruled checks only operation rules read. Those
	// rules never fire on a busy result, so the health reporter announces a
	// busy episode on them itself; otherwise a saturated server would be silent.
	busyReportedChecks map[string]bool

	// checkNames lists the configured checks whose health events this worker
	// can emit, so event_notify can tell a renamed check's open incident apart.
	checkNames map[string]bool

	// restoredRules holds the rules whose incident is still open although
	// their window is closed: an event_notify incident whose window did not
	// survive into this generation (see restoreIncidents), a remediation
	// episode an undecided cycle ended, or one whose message a reload or a stop
	// cut (see announceAgain). Each recovers at the next observed false.
	restoredRules map[string]heldRecovery

	// Checks produces this cycle's named-check cache.
	Checks func(ctx context.Context, deps checks.Deps) map[string]checks.Result
	// ResolveRefs returns a per-cycle resolver for named checks outside the main
	// monitoring cache, currently preflight entries referenced from rules.
	ResolveRefs func() rules.RefResolver
	// Sample produces this cycle's metric reader. Nil when the
	// service uses no metrics.
	Sample func(ctx context.Context) checks.MetricReader
	// LiveSample samples this cycle's live CPU readings (per-process and
	// aggregate) into the LiveMetrics registry for the web UI. Nil when no live
	// metrics registry is wired.
	LiveSample func(ctx context.Context)
	// Operate runs an action through the operation engine.
	Operate func(ctx context.Context, action string) operation.Result
	// Cascade, when set (the service declares also_apply), runs the action across
	// this service plus its additional services in dependency order, and returns
	// this service's own (primary) Result. nil → Operate is used directly.
	Cascade func(ctx context.Context, action string) operation.Result
	// IsPaused reports whether monitoring is paused for this service (operator ran
	// `unmonitor`). A paused cycle still advances cycle but runs no checks, rules
	// or remediation.
	IsPaused func() bool

	// InPanic reports whether the daemon-wide panic mode is on. Unlike IsPaused,
	// checks and rule evaluation still run (so status stays visible), but alert
	// notifications and automatic remediation actions are suppressed.
	InPanic func() bool

	// notifyMuted reads an operator's mute of this service's notifications and
	// of each notifier. Checks, rules and remediation run as usual; only
	// delivery is withheld.
	notifyMuted *notifyMute

	// Settling tracks startup observation for this service. An init verdict that
	// the service is not running completes it without checks. Active, unknown,
	// or a status query that does not answer runs one observe-only check cycle.
	// Alerts and remediation stay suppressed until that observation completes.
	Settling *Settling
	// OperationSettling tracks a manual or automatic service operation that is
	// still running, or that finished and still needs one observation. A cycle
	// during the running phase is skipped. The observation publishes check data
	// without SLA, alerts or remediation, unless init says the service is not
	// running: that verdict ends the observation on the status probe, with no
	// checks and nothing published.
	OperationSettling OperationSettlingStore
	// OperationTimeout is this service's resolved operation deadline (engine
	// operation_timeout raised by stop_policy). An operation-settling marker is
	// trusted at least this long before it is treated as abandoned.
	OperationTimeout time.Duration
	// OperationActive checks the engine's lock before expiring an old running
	// marker: a native init stop timeout can extend the action's actual deadline.
	OperationActive func() bool
	// RestartNotice is the optional global principal-process external-restart
	// notice policy. It is intentionally observed during startup and
	// operation-settling cycles, before ordinary rule side effects are considered.
	RestartNotice *config.ServiceRestartNotice
	// ServiceRestartNotice persists identities already handled by RestartNotice.
	ServiceRestartNotice ServiceRestartNoticeStore
	// PrimaryProcess returns this cycle's trusted principal service process and
	// its start time. Nil means the backend/process configuration has no safe
	// principal identity, so no restart notice is emitted.
	PrimaryProcess func() (servicePrimaryProcess, bool)
	// Observability marks the service ready only after a normal observed cycle has
	// published data and recorded availability side effects.
	Observability *ObservabilityRegistry

	// DryRun causes the worker to fully evaluate automatic rules, advance their
	// for/within windows, consult guards and the remediation policy, and emit
	// events, but never perform any Operate/Cascade action and never Record
	// against the real cooldown/backoff state. Non-console notifications are also
	// suppressed; wall notifications are still delivered. DryRun is independent
	// of IsPaused (paused services skip evaluation entirely).
	DryRun bool
	// RecordCycle persists this cycle's check measurements and, for an observed
	// cycle, its availability samples. Nil disables recording (tests, or when no
	// store is wired). Paused cycles do not invoke it.
	RecordCycle func(ctx context.Context, cycle cycleRecord)
	// Publish records this cycle's check cache for the web detail view. ran lists
	// checks that actually executed (cycleRan). Nil disables publishing.
	Publish func(cache map[string]checks.Result, ran map[string]bool)
	// PersistState stores remediation policy state and rule-window progress after
	// an observed cycle; nil windows are stored ones not read yet. Nil keeps state
	// in memory for this process only.
	PersistState func(*rules.RemediationState, map[string]*rules.WindowState, map[string]heldRecovery)
	Now          func() time.Time
	Emit         func(Event)

	// Notifiers are the configured delivery targets, addressable by name from a
	// rule's `notify`. Optional: nil means a rule alert only emits an event.
	Notifiers map[string]notify.Notifier
	// GlobalNotify is the top-level `notify` default a rule alert inherits when it
	// declares no `notify` of its own (see config.NotifyDefault).
	GlobalNotify []string
	// GlobalEmission is the top-level automatic event/notification cadence.
	GlobalEmission emission.Policy

	// Remediation publishes the policy gating view for the web detail. Optional.
	Remediation *RemediationRegistry
	// RuleWindows publishes rule window progress for the web detail. Optional.
	RuleWindows *RuleWindowRegistry

	// MetricChecks holds checks and preflight entries for defense-in-depth
	// suppression of remediation rules that read scope: system metrics.
	MetricChecks map[string]any

	// windows holds per-rule for/within state across cycles.
	windows map[string]*rules.WindowState
	// windowStore is set while the stored windows are still unread.
	windowStore RuleStateStore

	// evalErrs holds the last emitted evaluation error per rule condition so a
	// persistent failure — a version probe whose binary cannot run, for example —
	// is reported when it appears or changes instead of on every cycle. Keyed by
	// rule name, plus the blocked action for a guard. Cleared when the condition
	// evaluates cleanly again.
	evalErrs map[string]string
	// Refusals throttle attempts within an episode without spending the
	// executed-action budget or growing its backoff.
	refusedRemediations map[string]remediationRefusal
	// unreadStreak counts, per check, the consecutive readings that came back
	// unavailable. The first one is taken again on the next cycle (dueChecks)
	// and opens no episode of its own (advanceEpisode).
	unreadStreak map[string]int
	// configurationRecheckAt paces the configuration check reruns that can
	// release a config-preflight refusal (configurationRecheckDue).
	configurationRecheckAt time.Time
	// libBaseline holds the acknowledged fingerprint of each watched path (a
	// `changed:` condition target, typically a library .so) and the acknowledged
	// version of each watched app across cycles. The operation engine shares it
	// (see ArtifactBaseline).
	libBaseline *ArtifactBaseline
	// artifactSamples provides cadence-limited catalog app/library/file observations.
	artifactSamples *ArtifactSamples
	renewal         *serviceRenewal
	// owedStart is the start an automatic operation that left the service
	// stopped still owes it (see runOwedStart).
	owedStart *owedStart
	// generationExited proves a residual gone; nil reads /proc.
	generationExited func(pid int, ticks uint64) (bool, error)
}

type workerCycleMode struct {
	observeOnly bool
	startup     bool
	operation   bool
	// settlingPhase is the operation marker's phase this cycle observes.
	settlingPhase string
}

// cycleRecord is the completed check result passed to persistence. Availability
// is recorded only when recordAvailability is true; observe-only cycles still
// retain measurements captured while their checks ran.
type cycleRecord struct {
	cache              map[string]checks.Result
	ran                map[string]bool
	up                 bool
	recordAvailability bool
}

// cycleTarget names this worker for the scheduler panic-recovery log.
func (w *Worker) cycleTarget() string { return serviceSubjectPrefix + w.Service }

// RunCycle runs one monitoring cycle for the service. A paused service returns
// before checks and is marked observed, so a pause does not hold readiness. A
// cycle that arrives while an operation is still running also returns before
// checks, and marks an open startup observation done so that operation does
// not hold readiness either. Startup, a service added by reload, and the cycle
// after an operation are observation-only when they run checks: they publish
// readings and return before rules and SLA. An init verdict that the service
// is not running ends that observation on the status probe, with no checks and
// nothing published. Any other cycle builds the check cache, evaluates
// remediation rules in name order, runs the first firing rule whose action is
// not guard-blocked and is allowed by policy, then fires alert rules. The
// internal operation lock already prevents overlapping operations, so cycles
// never run concurrently per service.
func (w *Worker) RunCycle(ctx context.Context) {
	ctx = withNotifyMute(ctx, w.notifyMuted)
	w.cycle++
	defer w.publishRemediation()
	settleKey := SettlingServiceKey(w.Service)
	now := clockOrNow(w.Now)
	mode, skip := w.prepareCycle(ctx, settleKey, now)
	if skip {
		w.refreshChecks = true
		return
	}
	w.refreshChecks = w.refreshChecks || mode.operation

	w.observeServiceRestart(ctx, mode)
	var observationStart time.Time
	if w.renewal != nil {
		observationStart = time.Now()
	}
	deps, cache := w.runChecks(ctx)
	if ctx.Err() != nil {
		return
	}
	w.refreshChecks = false
	w.renewal.observe(w.Service, cache, w.cycleRan, observationStart)
	if !mode.observeOnly && w.operationSinceChecksBegan(now()) {
		w.owedStart = nil
		w.publishCycle(ctx, cache, true)
		return
	}
	w.publishCycle(ctx, cache, mode.observeOnly)
	if mode.observeOnly {
		w.completeObserveCycle(settleKey, mode)
		return // observe-only cycle: publish data only, no rules or SLA side effects
	}
	at := now()
	w.reportCheckHealthChanges(cache)
	w.markObservabilityReady(at)
	var resolveRef rules.RefResolver
	if w.ResolveRefs != nil {
		resolveRef = w.ResolveRefs()
	}
	// The evaluator adds to its cache the preflight entries rules read, and those
	// hold for one cycle; cache outlives it to serve per-check intervals.
	ev := &rules.Evaluator{Cache: maps.Clone(cache), ResolveRef: resolveRef, Deps: deps, Changed: w.changed, ChangedVersion: w.changedAppVersion}
	evals := w.ruleEvalCache()

	w.readUnreadWindows()
	w.runRemediation(ctx, ev, now, at, evals)
	w.runAlerts(ctx, ev, at, evals)
	w.publishRuleWindows(ctx, ev, at, evals)
	w.persistRuleState()
}

// operationSinceChecksBegan reports an operation on the service that started
// after this cycle read the marker: an operator's, or another service's
// cascade. It took the service down under the checks, so their readings drive
// no rule, alert or SLA sample. The marker stays for the next cycle's settling
// observation.
func (w *Worker) operationSinceChecksBegan(now time.Time) bool {
	phase, running := w.operationSettlingState(now)
	return running || phase != ""
}

func (w *Worker) monitoringPaused() bool {
	return w.IsPaused != nil && w.IsPaused()
}

func (w *Worker) prepareCycle(ctx context.Context, settleKey string, now func() time.Time) (workerCycleMode, bool) {
	if w.monitoringPaused() {
		// A paused service is the operator's: no owed start survives it.
		w.owedStart = nil
		w.clearObservability()
		w.Settling.MarkObserved(settleKey)
		for _, window := range w.windows {
			window.Unobserved()
		}
		w.acknowledgePausedRelaunch()
		return workerCycleMode{}, true // monitoring paused for this service
	}

	mode := workerCycleMode{startup: w.Settling != nil && !w.Settling.Observed(settleKey)}
	var running bool
	mode.settlingPhase, running = w.operationSettlingState(now())
	mode.operation = mode.settlingPhase != ""
	if mode.operation || running {
		// Another operation, an operator's included, has acted or is acting on
		// the service since the one that owed the start: it is no longer owed.
		// One that leaves no marker behind (a stop that is not OK) is only seen
		// while it runs.
		w.owedStart = nil
	}
	if running {
		w.clearObservability()
		if mode.startup {
			w.Settling.MarkObserved(settleKey)
		}
		return workerCycleMode{}, true
	}
	mode.observeOnly = mode.startup || mode.operation
	if !mode.observeOnly || !w.backendInactive(ctx) {
		return mode, false
	}

	// The init backend is inactive: complete startup observation without running
	// checks so stopped services do not block daemon readiness or stay "starting".
	// An operation's one observe-only cycle is complete too: retaining its marker
	// would publish a permanent "starting" state for a rejected start/restart.
	if mode.startup {
		w.Settling.MarkObserved(settleKey)
	}
	if mode.operation {
		w.clearObservedSettling(mode.settlingPhase)
	}
	w.clearObservability()
	return workerCycleMode{}, true
}

func (w *Worker) runChecks(ctx context.Context) (checks.Deps, map[string]checks.Result) {
	deps := w.CheckDeps
	if w.CycleStatus != nil {
		deps.Status = w.CycleStatus
	}
	if w.LiveSample != nil {
		w.LiveSample(ctx) // live CPU gauge for the web; runs every monitored cycle
	}
	if w.Sample != nil {
		deps.Metrics = w.Sample(ctx)
	}
	cache := w.Checks(ctx, deps)
	w.applyGates(cache)
	gradeConfigurationTimeout(cache)
	w.cycleFailOutput = failingChecksOutput(cache)
	return deps, cache
}

// gradeConfigurationTimeout makes a configuration test that did not finish a
// warning at most. Its error grade says that the preflight refuses the next
// start; a test that ran out of time found nothing wrong, and on a host whose
// disks are saturated by a backup it passes again once they are not.
func gradeConfigurationTimeout(cache map[string]checks.Result) {
	result, ok := cache[config.ConfigurationCheckName]
	if !ok || !result.TimedOut || result.Advisory() {
		return
	}
	result.Severity = severity.Warning
	cache[config.ConfigurationCheckName] = result
}

func (w *Worker) publishCycle(ctx context.Context, cache map[string]checks.Result, observeOnly bool) {
	if w.RecordCycle != nil {
		w.RecordCycle(ctx, cycleRecord{
			cache:              cache,
			ran:                w.cycleRan,
			up:                 requiredChecksOK(cache),
			recordAvailability: !observeOnly,
		})
	}
	if w.Publish != nil {
		w.Publish(cache, w.cycleRan)
	}
}

// reportCheckHealthChanges records one event each time a required check starts
// or stops failing, for the checks no rule already speaks for.
//
// Service events are otherwise produced only by rules, so a required check with
// no rule bound to it moved the dashboard to "failed" and wrote nothing at all:
// the outage was visible only to someone already looking at that service. A
// fleet audit found 17 services in exactly that state, including a smartd whose
// unit had failed hours earlier with no trace in the event log.
//
// Checks a rule does reference are left alone. That rule already emits its own
// alert and recovery with the operator's wording, and adding a second pair
// would turn one incident into two events — the duplication this is meant to
// avoid, not create.
//
// It is edge-triggered on the observed value, so a condition that persists is
// reported once rather than every cycle. Like every event it also reaches the
// top-level event_notify route at the check's grade, where each target's
// min_severity decides who hears it; no rule `notify` list is involved.
func (w *Worker) reportCheckHealthChanges(cache map[string]checks.Result) {
	if w.Emit == nil {
		return
	}
	if w.checkEpisodes == nil {
		w.checkEpisodes = map[string]checkEpisode{}
	}
	if w.reportedChecks == nil {
		w.reportedChecks, w.busyReportedChecks = ruledChecks(w.Rules)
	}
	for _, name := range slices.Sorted(maps.Keys(cache)) {
		result := cache[name]
		w.countUnread(name, result)
		if !w.freshObservation(name, result) {
			// A verdictless check (reports: state or value) only opens an
			// episode when it cannot run; the next sample it takes proves it
			// runs again, so it is the recovery. Without it the incident of a
			// starved state sensor stayed open and was reminded every day. A check
			// made optional while it failed closes its episode the same way.
			if episode, open := w.checkEpisodes[name]; open && !w.reportedChecks[name] &&
				(w.cycleRan == nil || w.cycleRan[name]) && provesRecovery(result) {
				w.advanceEpisode(name, result, episode, open, false)
			}
			continue
		}
		switch {
		case w.busyReportedChecks[name]:
			w.reportBusyEpisode(name, result)
		case w.reportedChecks[name]:
			// A rule reads this check and owns its alarm, so an episode still
			// open under the check's own name predates that rule: restored
			// after a restart, or opened before a reload added the rule. Its
			// healthy observation closes it; a failing one stays the rule's to
			// announce.
			if episode, open := w.checkEpisodes[name]; open && result.Observation().Healthy() {
				w.advanceEpisode(name, result, episode, open, false)
			}
		default:
			episode, open := w.checkEpisodes[name]
			w.advanceEpisode(name, result, episode, open, false)
		}
	}
	// Forget checks the running configuration no longer produces, so a reload
	// that drops a check cannot leave a stale "failing" memory that reports a
	// recovery the next time the name comes back.
	maps.DeleteFunc(w.checkEpisodes, func(name string, _ checkEpisode) bool { _, ok := cache[name]; return !ok })
}

// countUnread updates name's streak of unavailable readings. A result reused
// because of a per-check interval is no reading.
func (w *Worker) countUnread(name string, result checks.Result) {
	switch {
	case w.cycleRan != nil && !w.cycleRan[name]:
	case result.Observation() != checks.ObservationUnavailable:
		delete(w.unreadStreak, name)
	default:
		if w.unreadStreak == nil {
			w.unreadStreak = map[string]int{}
		}
		w.unreadStreak[name]++
	}
}

// unreadUnconfirmed reports whether result only says that this host could not
// take the reading (a query to a busy init system or a config test that timed
// out) and too few readings in a row say so. An endpoint that did not answer is
// the target's own failure and waits for nothing.
func (w *Worker) unreadUnconfirmed(name string, result checks.Result) bool {
	return result.Observation() == checks.ObservationUnavailable && !result.EndpointFailed &&
		w.unreadStreak[name] < minUnavailableCycles
}

// checkEpisode is one failing required check's health episode.
type checkEpisode struct {
	// held is the gravest grade the episode reached.
	held severity.Level
	// restored marks an episode restored after a restart. Its snapshot keeps
	// the last grade, not the gravest, so held is a lower bound: the next
	// failing observation raises it without announcing it again.
	restored bool
	// busy marks the episode of a server that answered it is alive but cannot
	// serve (checks.Result.Busy) on a check only operation rules read.
	busy bool
}

// busyWithheldSuffix closes a busy episode's message: the operation rules that
// read the check stay idle on purpose, and the reader should know why.
const busyWithheldSuffix = "; automatic remediation withheld (the server answered)"

// freshObservation reports whether result carries a health verdict this cycle.
// Only checks that ran this cycle carry a fresh observation: a cached result
// reused because of a per-check interval says nothing new, and a skipped,
// optional or verdictless check asserts nothing at all. A nil cycleRan means
// the caller does not track it, which the gate logic also reads as "do not
// filter".
func (w *Worker) freshObservation(name string, result checks.Result) bool {
	return (w.cycleRan == nil || w.cycleRan[name]) && !result.Optional && result.Observation().AffectsHealth()
}

// provesRecovery reports whether a result that asserts no health still closes an
// open episode.
func provesRecovery(result checks.Result) bool {
	return result.Observation() == checks.ObservationNeutral || result.Optional && result.Observation().Healthy()
}

// advanceEpisode moves name's health episode with this cycle's result. A
// healthy result closes an open episode with one recovery. A failing check
// opens an episode at its grade, an unread one once it is confirmed
// (unreadUnconfirmed), and escalates at once when the grade rises (a health edge
// has no window to sustain); a grade that eases off is held until
// the check recovers. busy marks the busy episode of a check only operation
// rules read, whose firing says the remediation was withheld.
func (w *Worker) advanceEpisode(name string, result checks.Result, episode checkEpisode, open, busy bool) {
	if result.Observation().Healthy() {
		if open {
			delete(w.checkEpisodes, name)
			w.emit(Event{Kind: eventKindRecovered, Severity: episode.held, Check: name, Message: checkHealthChangeMessage(name, result)})
		}
		return
	}
	if !open && w.unreadUnconfirmed(name, result) {
		return
	}
	graded := result.Severity.Resolved()
	if open && episode.restored {
		// Announced before the restart, at a grade the snapshot only bounds
		// from below: adopt the graver one without announcing it.
		w.checkEpisodes[name] = checkEpisode{held: severity.Max(episode.held, graded), busy: busy}
		return
	}
	if open && graded.Rank() <= episode.held.Rank() {
		return
	}
	w.checkEpisodes[name] = checkEpisode{held: graded, busy: busy}
	message := checkHealthChangeMessage(name, result)
	if busy {
		message += busyWithheldSuffix
	}
	// The message states the cause; Output carries the command's own words
	// (a configtest's full report) for the notification body.
	w.emit(Event{Kind: eventKindFiring, Severity: graded, Check: name, Message: message, Output: resultOutput(result)})
}

// reportBusyEpisode announces a busy server on a check only operation rules
// read: one firing when it turns busy (escalating if its grade rises), one
// recovery when the check is healthy again. A non-busy failure while the
// episode is open belongs to the operation rule, which owns that alarm, so it
// is held silently; a check that was never busy is left to its rules.
func (w *Worker) reportBusyEpisode(name string, result checks.Result) {
	episode, open := w.checkEpisodes[name]
	if open && (episode.restored || !episode.busy) {
		// An incident open before the restart, or opened by the check itself
		// before a reload made only operation rules read it: a healthy check
		// closes it once, a busy one continues it unannounced, and a plain
		// failure stays the rule's alarm until the check recovers. Dropping it
		// left the incident reminded daily.
		if result.Busy || result.Observation().Healthy() {
			w.advanceEpisode(name, result, episode, true, result.Busy)
		}
		return
	}
	open = open && episode.busy
	switch {
	case !open && !result.Busy:
		// A check that was never busy is left to its rules.
		delete(w.checkEpisodes, name)
	case !open && w.settlingAfterOperation():
		// Busy right after Sermo's own operation — a database still
		// recovering, a dataset still loading — is the service settling, and
		// a "remediation withheld" notice would contradict the remediation that
		// just ran. It is announced only if still busy once the cooldown ends.
	case open && !result.Busy && !result.Observation().Healthy():
		// The server stopped answering at all: the operation rule's alarm.
	default:
		w.advanceEpisode(name, result, episode, open, true)
	}
}

// settlingAfterOperation reports whether an automatic operation ran within the
// service's cooldown.
func (w *Worker) settlingAfterOperation() bool {
	if w.State == nil || w.State.LastActionAt.IsZero() {
		return false
	}
	return clockOrNow(w.Now)().Sub(w.State.LastActionAt) < w.Policy.Cooldown
}

// ruledChecks indexes, in one walk of every rule tree, the named checks the
// rules read: read holds every one of them, so the health reporter stays out of
// their way, and operationOnly those read by some rule with an operation
// (restart, start, stop, reload, resume) and by no alert, whose busy episodes the
// reporter announces itself. Guards count
// as readers but never as operation rules: they report through their own block
// events. Only named `check:` references count — an inline metric belongs to
// no named check.
func ruledChecks(ruleSet []rules.Rule) (read, operationOnly map[string]bool) {
	read, operationOnly = map[string]bool{}, map[string]bool{}
	readByOther := map[string]bool{}
	for i := range ruleSet {
		var candidates []ruleCheckCandidate
		collectRuleCheckCandidates(ruleSet[i].If, &candidates)
		_, hasOperation := ruleSet[i].Operation()
		guard := ruleSet[i].Type == rules.RuleGuard
		for _, c := range candidates {
			if c.ref == "" {
				continue
			}
			read[c.ref] = true
			switch {
			case guard:
			case hasOperation:
				operationOnly[c.ref] = true
			default:
				readByOther[c.ref] = true
			}
		}
	}
	maps.DeleteFunc(operationOnly, func(name string, _ bool) bool { return readByOther[name] })
	return read, operationOnly
}

// checkHealthChangeMessage names the check and repeats its own message, which is
// the part that says what is actually wrong.
func checkHealthChangeMessage(name string, result checks.Result) string {
	if result.Message == "" {
		return eventMessageCheckPrefix + name
	}
	return eventMessageCheckPrefix + name + ": " + result.Message
}

func (w *Worker) completeObserveCycle(settleKey string, mode workerCycleMode) {
	if mode.startup {
		w.Settling.MarkObserved(settleKey)
	}
	if mode.operation {
		w.clearObservedSettling(mode.settlingPhase)
	}
	w.clearObservability()
}

// operationSettlingState reports the marker's phase when this cycle observes an
// operation that finished, and running while one is in progress.
func (w *Worker) operationSettlingState(now time.Time) (phase string, running bool) {
	w.settlingUnread = false
	if w.OperationSettling == nil {
		return "", false
	}
	rec, found, err := w.OperationSettling.OperationSettling(w.Service)
	if err != nil {
		w.emitStoreError(operationSettlingReadErrKey, "operation settling: "+err.Error())
		w.settlingUnread = true
		return "", false
	}
	w.clearEvalError(operationSettlingReadErrKey)
	if !found {
		return "", false
	}
	// A finished relaunch is no abandoned operation, however late it is read.
	if rec.Phase != state.OperationSettlingRelaunched && !rec.UpdatedAt.IsZero() && now.Sub(rec.UpdatedAt) > operationSettlingMaxAge(w.OperationTimeout) {
		if rec.Phase == state.OperationSettlingRunning && w.OperationActive != nil && w.OperationActive() {
			return "", true
		}
		w.clearOperationSettling()
		return "", false
	}
	switch rec.Phase {
	case state.OperationSettlingRunning:
		return "", true
	case state.OperationSettlingSettling, state.OperationSettlingRelaunched:
		return rec.Phase, false
	default:
		w.emit(Event{Kind: eventKindError, Message: fmt.Sprintf("operation settling: unknown phase %q", rec.Phase)})
		w.clearOperationSettling()
		return "", false
	}
}

func (w *Worker) clearOperationSettling() {
	if w.OperationSettling != nil {
		w.noteSettlingWrite(w.OperationSettling.ClearOperationSettling(w.Service))
	}
}

// clearObservedSettling ends the observation of phase. An operator may have
// started another operation meanwhile, whose marker is not this cycle's to clear.
func (w *Worker) clearObservedSettling(phase string) {
	if w.OperationSettling == nil {
		return
	}
	if phase == state.OperationSettlingRelaunched {
		w.acknowledgeChanges()
	}
	w.noteSettlingWrite(w.OperationSettling.ClearOperationSettlingPhase(w.Service, phase))
}

// acknowledgePausedRelaunch takes an operator's relaunch on a service whose
// monitoring stays paused. No cycle will observe it, and without this the change
// it brought in would read as pending the moment monitoring resumes. The marker
// stays as settling, bounded by its age, because it also tells the first live
// cycle that the new process is Sermo's own and no external restart.
func (w *Worker) acknowledgePausedRelaunch() {
	if w.OperationSettling == nil {
		return
	}
	if rec, found, err := w.OperationSettling.OperationSettling(w.Service); err == nil && found && rec.Phase == state.OperationSettlingRelaunched {
		w.acknowledgeChanges()
		w.noteSettlingWrite(w.OperationSettling.ReplaceOperationSettlingPhase(w.Service, rec.Phase, state.OperationSettlingSettling))
	}
}

func (w *Worker) noteSettlingWrite(err error) {
	if err != nil {
		w.emitStoreError(operationSettlingClearErrKey, "operation settling: "+err.Error())
		return
	}
	w.clearEvalError(operationSettlingClearErrKey)
}

func (w *Worker) clearObservability() {
	if w.Observability != nil {
		w.Observability.Clear(w.Service)
	}
}

func (w *Worker) markObservabilityReady(at time.Time) {
	if w.Observability != nil {
		w.Observability.MarkReady(w.Service, at)
	}
}

// backendInactive reports an init backend that answered the service is not
// running. A query that failed, timed out or brought no verdict is unknown, not
// that answer: settling on it would end an operation's observation unseen, and
// waiting for a verdict would leave the service unwatched while init is stuck,
// so the observe-only cycle runs and its checks report what they can.
func (w *Worker) backendInactive(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(w.CheckDeps.DefaultTimeout, DefaultEngineCheckTimeout))
	defer cancel()
	st, err := w.CheckDeps.Status(ctx)
	return err == nil && st != servicemgr.StatusActive && st != servicemgr.StatusUnknown
}

// CheckGate is one check's interdependencies. The check is skipped this cycle
// when a Requires dependency evaluated this cycle is unhealthy — a state sensor
// gates on its OK reading, every other dependency on health — or when a
// SkipWhenChanged path differs from its acknowledged baseline.
type CheckGate struct {
	Requires        []string
	SkipWhenChanged []string
}

// gatedChecksDue returns gated checks that were skipped in a prior cycle but are
// no longer gated off this cycle, so they should run even when their per-check
// interval would otherwise defer them.
func (w *Worker) gatedChecksDue(built []checks.Built, cache map[string]checks.Result) []checks.Built {
	if len(w.Gates) == 0 {
		return nil
	}
	byName := make(map[string]checks.Built, len(built))
	for _, b := range built {
		byName[b.Check.Name()] = b
	}
	var extra []checks.Built
	for name, gate := range w.Gates {
		if w.cycleRan != nil && w.cycleRan[name] {
			continue
		}
		r, ok := cache[name]
		if !ok || !r.Skipped {
			continue
		}
		if !w.requiresRanThisCycle(gate) || w.gateReason(gate, cache) != "" {
			continue
		}
		if b, ok := byName[name]; ok {
			extra = append(extra, b)
		}
	}
	slices.SortFunc(extra, func(a, b checks.Built) int {
		return strings.Compare(a.Check.Name(), b.Check.Name())
	})
	return extra
}

// applyGates rewrites a gated-off check's result to a Skipped result so it does
// not alert, fail the service or count toward SLA. Gates are evaluated after the
// cycle's checks ran, so Requires sees the dependencies that ran this cycle;
// SkipWhenChanged uses the shared change baseline (acknowledged on a successful
// (re)start). A skipped check keeps its optional flag and is marked Skipped/OK.
// Checks that regain their gate this cycle are run via gatedChecksDue before
// applyGates is called.
//
// Every gate is judged against the real results before any is rewritten: a
// dependency already rewritten to Skipped/OK would read as healthy, so whether
// a `requires` chain (deep → query → port) skipped would depend on map order.
func (w *Worker) applyGates(cache map[string]checks.Result) {
	var reasons map[string]string
	for name, gate := range w.Gates {
		r, ok := cache[name]
		if !ok || r.Skipped {
			continue
		}
		if reason := w.gateReason(gate, cache); reason != "" {
			if reasons == nil {
				reasons = map[string]string{}
			}
			reasons[name] = reason
		}
	}
	for name, reason := range reasons {
		cache[name] = checks.Result{
			Check:    name,
			OK:       true,
			Skipped:  true,
			Optional: cache[name].Optional,
			Message:  "skipped: " + reason,
		}
	}
}

// requiresRanThisCycle reports whether every `requires` dependency of gate ran
// this cycle. gateReason ignores one that did not, so without fresh evidence a
// skipped check would rerun on the next cycle of an interval-bound sensor and
// publish the very result its gate had suppressed.
func (w *Worker) requiresRanThisCycle(gate CheckGate) bool {
	if w.cycleRan == nil {
		return true
	}
	for _, dep := range gate.Requires {
		if !w.cycleRan[dep] {
			return false
		}
	}
	return true
}

// gateReason returns why a check is skipped this cycle, or "" to run it.
func (w *Worker) gateReason(gate CheckGate, cache map[string]checks.Result) string {
	for _, path := range gate.SkipWhenChanged {
		if changed, _ := w.changed(path); changed {
			return "file changed: " + path
		}
	}
	for _, dep := range gate.Requires {
		if w.cycleRan != nil && !w.cycleRan[dep] {
			continue // dependency not evaluated this cycle — do not skip
		}
		d, ok := cache[dep]
		if !ok {
			continue
		}
		if !requirementMet(d) {
			return "requires check " + dep
		}
	}
	return ""
}

// requirementMet reports whether a `requires` dependency lets its dependent run.
// A state sensor asserts nothing about health, but its reading is exactly what
// a gate on it asks (the catalog senses a binary so the probe that execs it
// runs only where it exists), so it gates by OK. Every other dependency gates
// by health: a condition check is OK when its predicate fires, i.e. failing.
func requirementMet(d checks.Result) bool {
	if d.Verdictless() && !d.Unavailable && !d.Skipped {
		return d.OK
	}
	return d.Healthy()
}

// requiredCheckFailing is the shared availability and failure-output predicate.
func requiredCheckFailing(result checks.Result) bool {
	return !result.Optional && !result.Advisory() && !result.Healthy()
}

// requiredChecksOK reports the service's availability this cycle: true unless a
// required check failed. A check declared an advisory — `severity: warning`, or
// the `optional: true` that has always meant the same thing — is a warning and
// does not affect availability or SLA. Nor does the configuration test, however
// it is graded: it judges the next start, while the running service keeps
// serving. A service with no required checks is vacuously available.
func requiredChecksOK(cache map[string]checks.Result) bool {
	for name, r := range cache {
		if name != config.ConfigurationCheckName && requiredCheckFailing(r) {
			return false
		}
	}
	return true
}

// failingChecksOutput concatenates the bounded command output of this cycle's
// failing checks (those that captured stdout/stderr under Data["output"]),
// labelled by check name and ordered for stability, for attaching to alert
// events. Returns "" when no failing check captured output.
func failingChecksOutput(cache map[string]checks.Result) string {
	names := make([]string, 0, len(cache))
	for name, r := range cache {
		if !requiredCheckFailing(r) {
			continue
		}
		if resultOutput(r) != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	var b strings.Builder
	for i, name := range names {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("check " + name + ":\n")
		b.WriteString(resultOutput(cache[name]))
	}
	return b.String()
}

type ruleEvalResult struct {
	cond    bool
	unknown bool
	err     error
	change  rules.ChangeContext
}

func (w *Worker) ruleEvalCache() map[string]ruleEvalResult {
	if w.RuleWindows == nil || len(w.Rules) == 0 {
		return nil
	}
	return make(map[string]ruleEvalResult, len(w.Rules))
}

func (w *Worker) runRemediation(ctx context.Context, ev *rules.Evaluator, now func() time.Time, at time.Time, evals map[string]ruleEvalResult) {
	if w.State == nil {
		w.State = &rules.RemediationState{}
	}
	// Like the observe-only cycle after any operation, the owed start's cycle
	// evaluates no remediation rule.
	if w.runOwedStart(ctx, now) {
		return
	}
	firing, undecided := w.firingRemediationRules(ctx, ev, at, evals)

	// A healthy cycle (every remediation rule observed false) decays the
	// backoff; a busy, skipped or unevaluable condition says nothing about the
	// service. Dry-run cycles must not mutate the real remediation policy state.
	if len(firing) == 0 {
		if !w.DryRun && !undecided {
			w.State.Recover()
		}
		return
	}

	for i := range firing {
		if w.runFiringRemediation(ctx, ev, now, firing[i]) {
			w.withholdRemediations(ctx, ev, now, firing[i+1:], "rule "+firing[i].Name+" acted in this cycle")
			return
		}
	}
}

// withholdRemediations records why the firing rules behind the one that acted did
// nothing: their readings are from before its operation. Without it a rule whose
// episode opened in this cycle would recover later without ever being announced.
func (w *Worker) withholdRemediations(ctx context.Context, ev *rules.Evaluator, now func() time.Time, behind []firingRule, reason string) {
	for i := range behind {
		firing := behind[i]
		op, _ := firing.Rule.Operation()
		switch {
		case !firing.holds:
			// Its episode only outlives the condition.
		case firing.advisory:
			// It alerts and never acts, whatever ran before it.
			w.runFiringRemediation(ctx, ev, now, firing)
		case w.ruleDryRun(firing.Rule):
			w.emitDryRunRemediation(ctx, ev, firing, string(op.Type), reason)
		default:
			w.withholdRemediation(ctx, ev, firing, string(op.Type), reason)
		}
	}
}

// withholdRemediation records why a firing rule's action is held back. A graver
// incident is still news: the rule's alert announces the escalation.
func (w *Worker) withholdRemediation(ctx context.Context, ev *rules.Evaluator, firing firingRule, action, reason string) {
	if w.shouldEmitRuleEvent(firing.Rule, firing.announce()) {
		w.emit(Event{Kind: eventKindSuppressed, Severity: firing.severity, Rule: firing.Name, Action: action, Message: reason})
	}
	if firing.escalated {
		w.emitAlerts(ctx, ev, firing.Rule, true, firing.change, firing.severity)
	}
}

func (w *Worker) runFiringRemediation(ctx context.Context, ev *rules.Evaluator, now func() time.Time, firing firingRule) bool {
	op, _ := firing.Rule.Operation()
	// A within window outlives its condition until the matches age out. That
	// holds the episode open, but only a cycle that observed the condition may
	// act, or the cure of an incident would repeat on every cooldown.
	if !firing.holds {
		return false
	}
	action := string(op.Type)
	if firing.advisory {
		// The evidence keeps the rule's alert but may never drive its
		// operation: deliver the alert, say why nothing ran, and act on none.
		reason := advisoryReadings(firing.Rule, ev.Cache)
		w.emitAlertsWithOutput(ctx, firing.Rule, firing.announce(), w.alertRuntimeContext(ev, firing.Rule, firing.change), firing.severity, joinOutputs(w.cycleFailOutput, reason), false)
		if w.shouldEmitRuleEvent(firing.Rule, firing.announce()) {
			w.emit(Event{Kind: eventKindSuppressed, Severity: firing.severity, Rule: firing.Name, Action: action, Message: advisoryRemediationPrefix + reason})
		}
		return false
	}
	suppress, skip := w.remediationSuppression(ctx, ev, firing, action, now)
	if skip {
		return false
	}
	if w.ruleDryRun(firing.Rule) {
		w.emitDryRunRemediation(ctx, ev, firing, action, suppress)
		return false
	}
	if suppress != "" {
		w.withholdRemediation(ctx, ev, firing, action, suppress)
		return false
	}
	if w.InPanic != nil && w.InPanic() {
		w.alertSuppressed(ctx, ev, firing, action, panicRemediationSuppressed)
		return false
	}
	refusal, refused := w.refusedRemediations[firing.Name]
	if refused && refusal.guard == "" && now().Before(refusal.retryAt) && !w.configurationFixed(refusal, ev.Cache) {
		if firing.escalated {
			w.emitAlerts(ctx, ev, firing.Rule, true, firing.change, firing.severity)
		}
		return false
	}
	var renewal map[string]string
	if op.Type == rules.ActionRestart {
		var wait string
		renewal, wait = w.renewal.begin(ctx, w.Service, ev.Cache, w.cycleRan)
		if wait != "" {
			w.alertSuppressed(ctx, ev, firing, action, wait)
			return false
		}
	}
	// A guard that has cleared releases its refusal immediately. Engine
	// refusals wait for the next attempt to refresh preflight and ownership.
	announce := firing.announce() || !refusal.attempted
	completedMaintenance := false
	if w.maintenanceRule(firing.Rule) {
		// Only a successful operation makes its attached alerts informational.
		// A refusal, failure or panic must still reach explicit rule notifiers.
		// Capture readings before the operation acknowledges the changed artifacts.
		rc := w.alertRuntimeContext(ev, firing.Rule, firing.change)
		failOutput := w.cycleFailOutput
		defer func() {
			w.emitAlertsWithOutput(ctx, firing.Rule, announce, rc, firing.severity, failOutput, completedMaintenance)
		}()
	} else {
		w.emitAlerts(ctx, ev, firing.Rule, announce, firing.change, firing.severity)
	}
	if ctx.Err() != nil {
		// A reload or a stop cut the alert above. An operation that cannot begin
		// would only spend the cooldown of the one the next live cycle runs.
		w.renewal.finish(w.Service, renewal, false)
		return false
	}
	completedMaintenance = w.executeRemediation(ctx, now, firing, action, renewal, true)
	return true
}

// panicRemediationSuppressed is the audit text of an automatic action panic mode
// holds back.
const panicRemediationSuppressed = "panic mode: remediation suppressed"

// alertSuppressed delivers the firing rule's alerts and records why its action
// was held back this cycle.
func (w *Worker) alertSuppressed(ctx context.Context, ev *rules.Evaluator, firing firingRule, action, message string) {
	w.emitAlerts(ctx, ev, firing.Rule, firing.announce(), firing.change, firing.severity)
	if w.shouldEmitRuleEvent(firing.Rule, firing.announce()) {
		w.emit(Event{Kind: eventKindSuppressed, Severity: firing.severity, Rule: firing.Name, Action: action, Message: message})
	}
}

func (w *Worker) remediationSuppression(ctx context.Context, ev *rules.Evaluator, firing firingRule, action string, now func() time.Time) (string, bool) {
	if w.settlingUnread {
		return "operation marker unreadable: remediation waits for a good read", false
	}
	block, err := rules.Guard(ctx, w.Rules, action, ev)
	if ctx.Err() != nil {
		// A reload or a stop ended the cycle, perhaps under a probe of this very
		// guard: it gave no answer, and the next live cycle consults it again.
		w.leaveToNextCycle(firing)
		return "", true
	}
	// A guard is consulted on every cycle its rule keeps firing, so an
	// unevaluable guard repeats for as long as the underlying probe stays
	// broken. Same emission policy as the rule's own condition error.
	guardKey := firing.Name + evalErrKeySep + action
	if err != nil {
		msg := "guard: " + err.Error()
		if emission.ShouldRepeat(w.ruleEmission(firing.Rule).Events, w.evalErrorChanged(guardKey, msg)) {
			w.emit(Event{Kind: eventKindError, Rule: firing.Name, Action: action, Message: msg})
		}
		return "", true
	}
	w.clearEvalError(guardKey)
	if block.Rule == "" || w.ruleDryRun(firing.Rule) {
		w.holdRenewal(firing.Name, "")
	}
	if block.Rule != "" {
		if w.ruleDryRun(firing.Rule) {
			reason := w.expandRuntime(block.Reason, Event{Rule: firing.Name, Action: action})
			return "guard: " + block.MessageWith(reason), false
		}
		w.refuseGuard(ctx, ev, firing, action, block, now())
		return "", true
	}
	if action == string(rules.ActionReload) && !w.reloadOnUpgrade {
		if stale, held := staleDaemonBinary(ev); held {
			return "reload withheld: " + stale + "; a reload would load the installed version's modules into the old executable", false
		}
	}
	if ok, reason := w.Policy.Allow(w.State, now()); !ok {
		return reason, false
	}
	return "", false
}

// leaveToNextCycle returns the opening or the escalation of a rule that this
// cycle neither announced nor acted on, so that the next one finds it again.
func (w *Worker) leaveToNextCycle(firing firingRule) {
	switch {
	case firing.escalated:
		w.announceAgain(firing.Name)
	case firing.rising:
		// Nobody heard of this episode, so it owes no recovery.
		w.windowState(firing.Name).EndEpisode()
	}
}

// staleDaemonBinary reports the cycle's stale-binary reading when the daemon's
// own executable was replaced: a reload then asks the old process to load the
// new version's modules, which killed Apache after an upgrade (mod_rewrite.so:
// undefined symbol ap_stat_check). The restart the reading drives renews it
// instead. Helpers beside the daemon, or a binary no longer installed, block
// that restart themselves and do not hold a reload.
func staleDaemonBinary(ev *rules.Evaluator) (string, bool) {
	res, ok := ev.Cache[config.StaleBinaryCheckName]
	if !ok || res.OK || res.ActionBlocked || res.Unavailable {
		return "", false
	}
	return res.Message, true
}

func (w *Worker) emitDryRunRemediation(ctx context.Context, ev *rules.Evaluator, firing firingRule, action, suppress string) {
	message := "would " + action + " (would execute)"
	if suppress != "" {
		message = "would " + action + " (suppressed: " + suppress + ")"
	}
	if w.shouldEmitRuleEvent(firing.Rule, firing.announce()) {
		// suppress arrives expanded where it is Sermo's text; the rest (a guard's
		// readings, a stale-binary reading) quotes the host.
		w.emitLiteral(Event{Kind: eventKindDryRun, Severity: firing.severity, Rule: firing.Name, Action: action, Message: message})
	}
	if suppress == "" || firing.escalated {
		w.emitAlerts(ctx, ev, firing.Rule, firing.announce(), firing.change, firing.severity)
	}
}

// mayOweStart is false for the owed start itself, which owes nothing more.
func (w *Worker) executeRemediation(ctx context.Context, now func() time.Time, firing firingRule, action string, renewal map[string]string, mayOweStart bool) bool {
	operate := w.operateForRemediation
	if w.Cascade != nil && operation.CascadesAlsoApply(action) {
		operate = w.Cascade
	}
	result, recovered := operateRecovering(ctx, operate, w.Service, action)
	w.renewal.finish(w.Service, renewal, result.RecordsRemediation())
	if result.RecordsRemediation() {
		w.State.Record(now(), w.Policy)
		delete(w.refusedRemediations, firing.Name)
	} else if ctx.Err() == nil {
		// A reload that cuts the preflight refuses nothing: the next cycle retries.
		w.recordEngineRefusal(firing.Name, result, now())
	}
	if result.OK() {
		w.acknowledgeOperation(firing.Rule, rules.ActionType(action), result.Relaunched)
	}
	kind := eventKindForResult(result)
	// The same audit text as a manual operation's event: the residual
	// processes, signals and failed checks are what explain a refused or
	// incomplete remediation. The message may be a guard's, whose ${event} or
	// ${date} is expanded; the details quote the host and stay as written.
	event := Event{Kind: kind, Severity: remediationSeverity(kind, firing.severity), Rule: firing.Name, Action: action, Status: string(result.Status)}
	if result.OK() && w.maintenanceRule(firing.Rule) {
		// A completed renewal is an informational operation, not a health
		// incident to open, remind and recover on the next healthy cycle.
		event.Notice, event.Severity = true, severity.Info
	}
	event.Message = result.AuditMessageWith(w.expandRuntime(result.Message, event))
	if mayOweStart {
		event.Message += w.noteOwedStart(ctx, firing, action, result)
	}
	w.emitLiteral(event)
	if recovered != nil {
		panic(recovered)
	}
	return result.OK()
}

func (w *Worker) maintenanceRule(rule rules.Rule) bool {
	if len(rule.If) != 1 {
		return false
	}
	if _, changed := rule.If[rules.ConditionChanged]; changed {
		return true
	}
	failed, _ := rule.If[rules.ConditionFailed].(map[string]any)
	entry, _ := w.MetricChecks[cfgval.AsString(failed[rules.FieldCheck])].(map[string]any)
	typ := cfgval.AsString(entry[checks.CheckKeyType])
	return typ == checks.CheckTypeStaleBinary || typ == checks.CheckTypeStaleLibraries
}

// operateRecovering runs one remediation and turns a panic into the failed
// result the engine audits for it (see operation.Engine.emitFinal). The
// worker's engine has no Emit, so the panic is all that reaches the worker; it
// is handed back to be raised again once the cooldown and the event are kept.
func operateRecovering(ctx context.Context, operate func(context.Context, string) operation.Result, service, action string) (result operation.Result, recovered any) {
	defer func() {
		if recovered = recover(); recovered != nil {
			result = operation.Result{Service: service, Action: action, Status: operation.ResultFailed, Message: fmt.Sprintf("panic during %s: %v", action, recovered)}
		}
	}()
	return operate(ctx, action), nil
}

// remediationSeverity grades a remediation outcome by the incident that
// triggered it: a repair that worked, or one the policy held back, reports at
// the trigger's grade, so whoever was told a service went down is told what
// Sermo did about it; a failed repair is at least an error.
func remediationSeverity(kind string, trigger severity.Level) severity.Level {
	if isErrorKind(kind) {
		return severity.Max(severity.Error, trigger)
	}
	return trigger.Resolved()
}

// firingRemediationRules also reports whether any remediation rule went
// undecided this cycle.
func (w *Worker) firingRemediationRules(ctx context.Context, ev *rules.Evaluator, at time.Time, evals map[string]ruleEvalResult) (firing []firingRule, undecided bool) {
	for i := range w.Rules {
		rule := &w.Rules[i]
		if rule.Type != rules.RuleRemediation {
			continue
		}
		evaluation := w.fires(ctx, ev, *rule, at, evals)
		undecided = undecided || evaluation.undecided
		if evaluation.recovered && !w.ruleDryRun(*rule) {
			delete(w.refusedRemediations, rule.Name)
		}
		if evaluation.firing {
			firing = append(firing, firingRule{Rule: *rule, holds: evaluation.holds, advisory: evaluation.advisory, rising: evaluation.rising, escalated: evaluation.escalated, severity: evaluation.severity, change: evaluation.change})
		} else if evaluation.recovered {
			// The rule outcome is the alarm for the checks it claims, so its
			// episode needs the same recovery edge an alert rule has: without
			// it event_notify would treat the next episode as the same incident.
			w.emitRuleRecovered(ctx, ev, *rule, evaluation)
		}
	}
	return firing, undecided
}

// advisoryRemediationPrefix opens the suppressed event of a rule that holds
// only on advisory evidence; the readings that withheld the action follow.
const advisoryRemediationPrefix = "advisory evidence withholds the action: "

// advisoryHolds preserves an alert or an open episode while advisory evidence
// still reports its problem, without authorizing an operation. In particular,
// rebuilding stable_for after startup must not recover a stale-library episode.
// A new finding with no alert stays undecided, except when its probe cannot load
// a library: the suppressed event is the only record of that blind remediation.
func advisoryHolds(ctx context.Context, ev *rules.Evaluator, r rules.Rule, open bool) bool {
	if _, ok := r.Operation(); !ok {
		return false
	}
	if !open && len(r.AlertMessages()) == 0 && !readsMissingLibrary(r, ev.Cache) {
		return false
	}
	held, err := ev.EvalAdvisory(ctx, r)
	return err == nil && held && !ev.Unknown
}

// readsMissingLibrary reports whether a check the rule names failed because its
// program could not load a library.
func readsMissingLibrary(r rules.Rule, cache map[string]checks.Result) bool {
	return rules.WalkConditionLeaves(r.If, func(operator string, operand any) bool {
		if operator != rules.ConditionFailed && operator != rules.ConditionActive {
			return false
		}
		leaf, _ := operand.(map[string]any)
		_, missing := cache[cfgval.AsString(leaf[rules.FieldCheck])].Data[checks.DataKeyMissingLibrary]
		return missing
	})
}

// advisoryReadings names the failing advisory checks a rule references, so
// whoever reads the alert or the suppressed event learns why nothing ran.
func advisoryReadings(r rules.Rule, cache map[string]checks.Result) string {
	var readings []string
	rules.WalkConditionLeaves(r.If, func(operator string, operand any) bool {
		if operator != rules.ConditionFailed && operator != rules.ConditionActive {
			return false
		}
		leaf, _ := operand.(map[string]any)
		name := cfgval.AsString(leaf[rules.FieldCheck])
		if res, ok := cache[name]; ok && res.ActionBlocked && !res.OK {
			readings = append(readings, "check "+name+": "+res.Message)
		}
		return false
	})
	slices.Sort(readings)
	return strings.Join(slices.Compact(readings), "; ")
}

// joinOutputs keeps both outputs an alert carries, either of which may be empty.
func joinOutputs(first, second string) string {
	if first == "" || second == "" {
		return first + second
	}
	return first + "\n\n" + second
}

// emitRuleRecovered closes a rule's episode at the gravest severity it
// reached and, when the episode notified anyone, tells the same notifiers.
func (w *Worker) emitRuleRecovered(ctx context.Context, ev *rules.Evaluator, rule rules.Rule, evaluation ruleFiringState) {
	message := w.recoveredRuleMessage(ev, rule, evaluation.change)
	if w.shouldEmitRuleEvent(rule, true) {
		w.emit(Event{Kind: eventKindRecovered, Severity: evaluation.severity, Rule: rule.Name, Message: message})
	}
	if !evaluation.notified.Valid() || (w.InPanic != nil && w.InPanic()) {
		return
	}
	// At the gravest level actually delivered: exactly the notifiers that
	// heard the incident accept it.
	msg := alertMessage(w.Service, rule.Name, recoveredMessagePrefix+message, "", evaluation.notified)
	msg.Fields[sermoEnvEvent] = eventKindRecovered
	w.deliverRuleMessage(ctx, rule, msg, dryRunFilter(w.ruleDryRun(rule)))
	if ctx.Err() != nil {
		w.holdRecovery(rule.Name, heldRecovery{severity: evaluation.severity, notified: evaluation.notified, cut: true})
	}
}

// ruleDryRun reports whether r only rehearses: a rule may do so alone, but it
// can never act on a service that is in dry-run mode as a whole.
func (w *Worker) ruleDryRun(r rules.Rule) bool {
	return w.DryRun || r.DryRun
}

func (w *Worker) operateForRemediation(ctx context.Context, action string) operation.Result {
	prior, err := BeginOperationSettling(w.OperationSettling, w.Service, action)
	if err != nil {
		w.emit(Event{Kind: eventKindError, Action: action, Message: err.Error()})
	}
	result, recovered := operateRecovering(ctx, w.Operate, w.Service, action)
	activeAfterPostflightFailure := recovered == nil && ServiceActiveAfterPostflightFailure(ctx, action, result, nil, w.CheckDeps.Status)
	// A panicked operation released its lock; a running marker left behind
	// would hide the service until the marker ages out.
	if err := finishOperationSettling(w.OperationSettling, w.Service, action, result, nil, activeAfterPostflightFailure, prior, state.OperationSettlingSettling); err != nil {
		w.emit(Event{Kind: eventKindError, Action: action, Message: err.Error()})
	}
	if recovered != nil {
		panic(recovered)
	}
	return result
}

func (w *Worker) runAlerts(ctx context.Context, ev *rules.Evaluator, at time.Time, evals map[string]ruleEvalResult) {
	for i := range w.Rules {
		rule := &w.Rules[i]
		if rule.Type != rules.RuleAlert {
			continue
		}
		fireState := w.fires(ctx, ev, *rule, at, evals)
		if fireState.firing {
			w.emitAlerts(ctx, ev, *rule, fireState.announce(), fireState.change, fireState.severity)
		} else if fireState.recovered {
			w.emitRuleRecovered(ctx, ev, *rule, fireState)
		}
	}
}

// emitAlerts emits each of a rule's alert messages as an `alert` event and, when
// the rule resolves to one or more notifiers (its own `notify`, or the global
// default it inherits, unless suppressed with `none`), delivers each message to
// them best-effort. announce marks a cycle that opened or escalated the
// episode; level is the episode's held severity. A dry-run worker's alerts
// reach only the console notifiers.
func (w *Worker) emitAlerts(ctx context.Context, ev *rules.Evaluator, r rules.Rule, announce bool, change rules.ChangeContext, level severity.Level) {
	w.emitAlertsWithOutput(ctx, r, announce, w.alertRuntimeContext(ev, r, change), level, w.cycleFailOutput, false)
}

// emitAlertsWithOutput is emitAlerts with the output the alert carries.
func (w *Worker) emitAlertsWithOutput(ctx context.Context, r rules.Rule, announce bool, rc ruleRuntimeContext, level severity.Level, failOutput string, notice bool) {
	if notice {
		level = severity.Info
	}
	dryRun := w.ruleDryRun(r)
	allow := dryRunFilter(dryRun)
	panicking := w.InPanic != nil && w.InPanic()
	emitEvent := w.shouldEmitRuleEvent(r, announce)
	emitNotify := w.shouldNotifyRule(r, announce)
	for _, msg := range r.AlertMessages() {
		msg = w.expandRuntimeWithContext(msg, Event{Rule: r.Name, Action: string(r.Primary().Type), Service: w.Service}, rc)
		// Output carries the failing command's stdout/stderr so the operator can see
		// why the rule fired on emitted cycles.
		if emitEvent {
			w.emit(Event{Kind: eventKindAlert, Severity: level, Rule: r.Name, Message: msg, Output: failOutput, Notice: notice})
		}
		if panicking {
			if emitEvent {
				w.emit(Event{Kind: eventKindNotifySuppressed, Rule: r.Name, Message: "panic mode: alert notification suppressed"})
			}
			continue
		}
		if !emitNotify {
			continue
		}
		w.deliverRuleMessage(ctx, r, alertMessage(w.Service, r.Name, msg, failOutput, level), allow)
		// Only a live delivery defines who the recovery must reach: a muted
		// alert reached no one, so its recovery must not either.
		if muted, _ := notifyMutedFrom(ctx); dryRun || muted || notice {
			continue
		}
		if ctx.Err() != nil {
			w.announceAgain(r.Name)
			return
		}
		w.windowState(r.Name).MarkNotified(level)
	}
}

// announceAgain leaves the rule's open episode as not announced. A reload cancels
// the deliveries under way instead of waiting for a dead notifier, and a repeated
// message is better than a lost one.
func (w *Worker) announceAgain(rule string) {
	window := w.windowState(rule)
	held := heldRecovery{severity: window.Severity(), notified: window.Notified(), cut: true}
	// Stored closed, the episode opens again after a restart too.
	window.EndEpisode()
	w.holdRecovery(rule, held)
}

// deliverRuleMessage sends one rule notification to the notifiers the rule
// resolves to that accept its severity.
func (w *Worker) deliverRuleMessage(ctx context.Context, r rules.Rule, msg notify.Message, allow func(notify.Notifier) bool) {
	notifiers := resolveNotifiers(effectiveNotify(r.Notify, w.GlobalNotify), w.Notifiers)
	deliverNotification(ctx, notifiers, msg, allow, deliveryReport(w.emit, Event{Rule: r.Name}))
}

// alertMessage builds the notification for a rule's alert message.
func alertMessage(service, rule, msg, failOutput string, level severity.Level) notify.Message {
	body := msg
	if failOutput != "" {
		body += "\n\n" + failOutput
	}
	level = level.Resolved()
	return notify.Message{
		Subject:  subjectPrefix(level) + " " + service + ": " + msg,
		Body:     body,
		Fields:   map[string]string{sermoEnvService: service, sermoEnvRule: rule, sermoEnvSeverity: level.String()},
		Severity: level,
	}
}

type ruleFiringState struct {
	firing bool
	// holds reports that the condition itself was observed true this cycle.
	holds bool
	// advisory reports that it holds only on advisory evidence, which keeps
	// the rule's alert but never runs its operation (rules.EvalAdvisory).
	advisory  bool
	rising    bool
	escalated bool
	recovered bool
	// undecided reports a cycle that could not observe the condition: its
	// check busy, unavailable or skipped, or its evaluation failed.
	undecided bool
	// notified is the gravest level the episode that just recovered
	// notified anyone at; unset when it notified no one.
	notified severity.Level
	// severity is the episode's held severity, or the one it closed with.
	severity severity.Level
	change   rules.ChangeContext
}

// announce reports a cycle that opened or escalated the episode.
func (s ruleFiringState) announce() bool { return s.rising || s.escalated }

type firingRule struct {
	rules.Rule
	holds     bool
	advisory  bool
	rising    bool
	escalated bool
	severity  severity.Level
	change    rules.ChangeContext
}

// announce reports a cycle that opened or escalated the episode.
func (f firingRule) announce() bool { return f.rising || f.escalated }

// fires evaluates a rule's condition this cycle and advances its window state.
// An evaluation error counts as a false cycle, except for an open alert.
func (w *Worker) fires(ctx context.Context, ev *rules.Evaluator, r rules.Rule, at time.Time, evals map[string]ruleEvalResult) ruleFiringState {
	// Defense-in-depth for docs/safety.md "System metrics": a system-scoped metric must
	// never trigger anything but an alert. ParseRules already drops such
	// rules; this catches one that bypassed parsing entirely.
	if r.Type != rules.RuleAlert && rules.ConditionUsesSystemMetric(r.If, w.MetricChecks) {
		msg := "scope: system metric may only drive alert rules; rule suppressed"
		if emission.ShouldRepeat(w.ruleEmission(r).Events, w.evalErrorChanged(r.Name, msg)) {
			w.emit(Event{Kind: eventKindError, Rule: r.Name, Message: msg})
		}
		return ruleFiringState{}
	}
	cond, err := w.evalRule(ctx, ev, r, evals)
	if ctx.Err() != nil {
		// A reload or a stop ended the cycle, perhaps under a probe of this very
		// condition: what it aborted is no reading, and the next live cycle
		// evaluates the rule again.
		return ruleFiringState{undecided: true}
	}
	if err != nil {
		// Honor the rule's emission policy here too: an unevaluable condition
		// persists for as long as the host stays broken, and emitting it every
		// cycle buries every other event in the operator's feed.
		// evalRule already labels the failure ("evaluate rule condition: ..."),
		// so this message needs no prefix of its own.
		msg := err.Error()
		event := Event{Kind: eventKindError, Rule: r.Name, Message: msg}
		if probeErr, ok := errors.AsType[*appProbeError](err); ok {
			event.Output = probeErr.output
		}
		if emission.ShouldRepeat(w.ruleEmission(r).Events, w.evalErrorChanged(r.Name, msg)) {
			w.emit(event)
		}
		cond = false
	} else {
		w.clearEvalError(r.Name)
	}
	// Only a real observation may recover a restored incident: a failed or
	// unknown evaluation also reads as a false condition.
	undecided := err != nil || ev.Unknown
	observedClear := !undecided && !cond
	window := w.windowState(r.Name)
	advisory := !cond && ev.Unknown && advisoryHolds(ctx, ev, r, window.Firing())
	if advisory {
		cond = true
	}
	// The previous cycle's episode state is the only reliable edge reference:
	// recomputing the window status with this cycle's timestamp reads a for:{duration}
	// window as already elapsed, which made rising unobservable (alerts were
	// silently never emitted while recovered fired on every episode end).
	wasFiring, notified := window.Firing(), window.Notified()
	if _, hasOperation := r.Operation(); undecided && wasFiring && !hasOperation {
		// An open alert cannot be observed this cycle (its check is busy,
		// unavailable or skipped, or its condition failed to evaluate): only a
		// real observation may recover it, so a
		// saturated server that also refuses the monitor never reads as healed.
		// An operation rule is not held: its unknown cycle reads as false.
		window.InterruptClear()
		return ruleFiringState{firing: true, undecided: true, notified: notified, severity: window.Severity(), change: ev.Change}
	}
	step := window.FiresGradedAt(r, cond, ev.RuleSeverity(r), at)
	recovered, closing := wasFiring && !step.Firing, step.Severity
	if held, restored := w.restoredRules[r.Name]; restored {
		switch {
		case step.Firing:
			// The window resumes the same incident after an undecided cycle;
			// retain its audience and high-water mark before dropping the hold.
			snapshot := window.Snapshot()
			snapshot.Severity = severity.Max(step.Severity, held.severity)
			snapshot.NotifiedSeverity = severity.Max(window.Notified(), held.notified)
			*window = *rules.WindowStateFromSnapshot(snapshot)
			closing = snapshot.Severity
			if held.cut || held.notified.Valid() {
				wasFiring = true
				step.Raised = held.cut || step.Severity.Rank() > held.severity.Rank()
			}
			delete(w.restoredRules, r.Name)
		case observedClear:
			delete(w.restoredRules, r.Name)
			recovered, closing, notified = true, held.severity, severity.Max(notified, held.notified)
		}
	}
	if recovered && !observedClear && r.Type == rules.RuleRemediation {
		// The window of an operation rule ends on a cycle it could not observe,
		// so it never acts on it; that is no recovery. The incident waits for
		// an observed false, or continues when the condition fires again.
		w.holdRecovery(r.Name, heldRecovery{severity: closing, notified: notified})
		recovered = false
	}
	return ruleFiringState{
		firing:    step.Firing,
		holds:     cond,
		advisory:  advisory,
		rising:    !wasFiring && step.Firing,
		escalated: wasFiring && step.Firing && step.Raised,
		recovered: recovered,
		undecided: undecided,
		notified:  notified,
		severity:  closing,
		change:    ev.Change,
	}
}

// heldRecovery is an open incident whose recovery waits for an observed false:
// the grade it holds and the gravest level it notified anyone at.
type heldRecovery struct {
	severity, notified severity.Level
	// cut reports that a reload or a stop cancelled the incident's last message,
	// so it is announced again if the condition still holds. A stored one always
	// counts as cut: repeating the alert is better than losing it.
	cut bool
}

func (w *Worker) holdRecovery(rule string, held heldRecovery) {
	if w.restoredRules == nil {
		w.restoredRules = map[string]heldRecovery{}
	}
	w.restoredRules[rule] = held
}

// restoreIncidents adopts the open event_notify incidents this generation
// would otherwise never close. A check snapshot from another configuration is not
// restored, nor is the window of a rule an earlier generation did not have, so
// the episode started closed and its first healthy observation sent no recovery.
// A check gets the restored episode a
// matching snapshot would have given it; a rule sends its recovery the first
// time its condition is observed not to hold. Each one that is failing again
// continues the incident without announcing it twice. It must run before the
// worker's first cycle.
func (w *Worker) restoreIncidents(open serviceIncidents) {
	if w.reportedChecks == nil {
		w.reportedChecks, w.busyReportedChecks = ruledChecks(w.Rules)
	}
	for name, held := range open.checks {
		// A check a rule reads raises no incident of its own, but one opened
		// before the rule read it still waits for its recovery.
		if _, known := w.checkEpisodes[name]; known || !w.checkNames[name] {
			continue
		}
		if w.checkEpisodes == nil {
			w.checkEpisodes = map[string]checkEpisode{}
		}
		w.checkEpisodes[name] = checkEpisode{held: held, restored: true}
	}
	for name, held := range open.rules {
		if !slices.ContainsFunc(w.Rules, func(r rules.Rule) bool { return r.Name == name }) {
			continue
		}
		if window := w.windows[name]; window != nil && window.Firing() {
			// The restored window sends the recovery itself.
			continue
		}
		if _, kept := w.restoredRules[name]; kept {
			// Carried across the reload with the level it notified at.
			continue
		}
		w.holdRecovery(name, heldRecovery{severity: held})
	}
}

func (w *Worker) ruleEmission(r rules.Rule) emission.Policy {
	return emission.Resolve(r.Emission, emission.Resolve(w.GlobalEmission, emission.Default()))
}

func (w *Worker) shouldEmitRuleEvent(r rules.Rule, rising bool) bool {
	return emission.ShouldRepeat(w.ruleEmission(r).Events, rising)
}

func (w *Worker) shouldNotifyRule(r rules.Rule, rising bool) bool {
	return emission.ShouldRepeat(w.ruleEmission(r).Notify, rising)
}

func (*Worker) evalRule(ctx context.Context, ev *rules.Evaluator, r rules.Rule, evals map[string]ruleEvalResult) (bool, error) {
	if evals != nil {
		if res, ok := evals[r.Name]; ok {
			ev.Change, ev.Unknown = res.change, res.unknown
			return res.cond, res.err
		}
	}
	ev.Change = rules.ChangeContext{}
	cond, err := ev.EvalRule(ctx, r)
	change := ev.Change
	if evals != nil {
		evals[r.Name] = ruleEvalResult{cond: cond, unknown: ev.Unknown, err: err, change: change}
	}
	if err != nil {
		return cond, fmt.Errorf("evaluate rule condition: %w", err)
	}
	return cond, nil
}

// ArtifactChangedFunc returns a `changed:` evaluator backed by baseline. The
// worker and operation engine share the same baseline so manual actions honor
// the same acknowledged fingerprints as automatic remediation.
func ArtifactChangedFunc(baseline *ArtifactBaseline, artifactSamples *ArtifactSamples) func(string) (bool, error) {
	if baseline == nil {
		return nil
	}
	return func(path string) (bool, error) {
		return baseline.Changed(path, artifactSamples)
	}
}

// currentArtifactFingerprint returns the cache sample when the path is an
// artifact watch target. An unsampled target deliberately has no current value:
// callers must wait for the artifact cadence instead of bypassing it with a
// direct filesystem read. A direct read with no answer has none either, and says
// so as an unavailable condition: a false would end a pending change.
func currentArtifactFingerprint(path string, samples *ArtifactSamples, directFingerprint func(string) (string, bool)) (string, bool, error) {
	if samples != nil {
		if sample, tracked, sampled := samples.FileFingerprint(path); tracked {
			if !sampled {
				return "", false, nil
			}
			return sample, true, nil
		}
	}
	fingerprint, answered := directFingerprint(path)
	if !answered {
		return "", false, fmt.Errorf("%w: %s did not answer", rules.ErrUnavailable, path)
	}
	return fingerprint, true, nil
}

// changed reports whether the file at path differs from the acknowledged
// baseline (see ArtifactBaseline.Changed).
func (w *Worker) changed(path string) (bool, error) {
	return w.libBaseline.Changed(path, w.artifactSamples)
}

// acknowledgeChanges adopts the current file fingerprints and sampled app
// versions as the new baseline after a successful (re)launch.
func (w *Worker) acknowledgeChanges() {
	w.libBaseline.Acknowledge(w.artifactSamples)
}

// acknowledgeOperation adopts what a successful action reconciled. A relaunch
// takes in everything on disk. A reload or resume keeps the running code, so a
// change only a relaunch brings in stays pending: its rule keeps firing, under
// the cooldown this action started, until a relaunch succeeds. A start that found
// the service running did nothing at all, so it adopts nothing but its own rule's
// trigger, which would otherwise repeat that start on every cooldown.
func (w *Worker) acknowledgeOperation(fired rules.Rule, action rules.ActionType, relaunched bool) {
	switch {
	case relaunched:
		w.acknowledgeChanges()
	case action == rules.ActionStart:
		w.libBaseline.AcknowledgeOnly(rules.ChangedLeaves(fired.If), w.artifactSamples)
	case action.SettlesAfter():
		w.libBaseline.AcknowledgeExcept(w.awaitingRelaunch(fired), w.artifactSamples)
	}
}

// awaitingRelaunch lists the baseline targets a start or restart rule reads,
// less the ones the rule that fired reads too: left pending, those would fire it
// again on every cooldown and starve the relaunch rule behind it.
func (w *Worker) awaitingRelaunch(fired rules.Rule) map[string]bool {
	pending := map[string]bool{}
	for i := range w.Rules {
		rule := &w.Rules[i]
		if op, ok := rule.Operation(); !ok || rule.Type != rules.RuleRemediation || !op.Type.MayRelaunch() {
			continue
		}
		for _, leaf := range rules.ChangedLeaves(rule.If) {
			pending[baselineKey(leaf)] = true
		}
	}
	for _, leaf := range rules.ChangedLeaves(fired.If) {
		delete(pending, baselineKey(leaf))
	}
	return pending
}

// appProbeError is an evaluation failure whose app probe captured command
// output. The probe's status is the message; the output travels alongside it so
// the emitted event can carry the reason instead of only the probe's first
// stderr line.
type appProbeError struct {
	status string
	output string
}

func (e *appProbeError) Error() string { return e.status }

// changedAppVersion reports whether the named app's version differs from the
// acknowledged baseline, reduced to version_short truncated at level (1=major,
// 2=minor, 3=patch). The first observation adopts the current version (so a
// daemon start never triggers a restart); thereafter it stays true until
// acknowledged. When the output carries no parseable version it compares the
// first non-empty line, so a change is never silently missed.
func (w *Worker) changedAppVersion(_ context.Context, app string, level int) (bool, error) {
	if w.artifactSamples == nil {
		return false, fmt.Errorf("changed condition app %q: artifact samples unavailable", app)
	}
	report, sampledAt, sampled := w.artifactSamples.AppSample(app)
	if !sampled || appinspect.IsNotInstalledStatus(report.Status) {
		return false, nil
	}
	if report.Status != appinspect.StatusOK {
		// A probe that timed out on a loaded host leaves the version unknown,
		// not broken: the app's own watch reports it, and the baseline is
		// compared again at the next successful sample.
		if report.TimedOut {
			return false, fmt.Errorf("%w: app %q version probe timed out", rules.ErrUnavailable, app)
		}
		return false, &appProbeError{status: report.Status, output: report.Output}
	}
	return w.compareAppVersion(app, level, report.Version, sampledAt)
}

func (w *Worker) compareAppVersion(app string, level int, raw string, sampledAt time.Time) (bool, error) {
	key := checks.TruncateVersion(checks.ShortVersion(raw), level)
	if key == "" {
		key = output.FirstNonEmptyLine(raw)
	}
	if key == "" {
		// A probe that exited cleanly but printed nothing names no version: on
		// a saturated host the command's output can be lost after it exits.
		// Compared with the baseline it read as "4.98.2 -> " and restarted the
		// service; like a timed-out probe it is unknown and leaves the baseline.
		return false, fmt.Errorf("%w: app %q version probe printed no version", rules.ErrUnavailable, app)
	}
	return w.libBaseline.versionChanged(versionKey(app, level), key, sampledAt), nil
}

// fingerprintReadTimeout bounds one stat behind a file fingerprint.
const fingerprintReadTimeout = 5 * time.Second

// fingerprintReads holds the stats behind file fingerprints that have not
// returned. On a hard network mount whose server is gone a stat blocks in the
// kernel, and a worker stuck there holds its cycle and every reload behind it. It
// outlives a reload so a rebuilt worker does not stack another stat on that path.
var fingerprintReads = hostfs.NewInFlight[string]("stat", hostfs.ErrHung, 0)

// fileFingerprint summarizes a file's identity for change detection: its size and
// modification time. A missing or unreadable file yields "", distinct from any
// real file, so install/removal counts as a change. The bool is false when the
// stat gave no answer, which is no reading at all.
func fileFingerprint(path string) (string, bool) {
	return boundedFingerprint(path, fingerprintReadTimeout, hostfs.StatTarget)
}

func boundedFingerprint(path string, timeout time.Duration, stat func(string) (fs.FileInfo, error)) (string, bool) {
	fingerprint, err := fingerprintReads.Do(path, timeout, func() (string, error) {
		info, err := stat(path)
		if err != nil {
			return "", nil //nolint:nilerr // a missing or unreadable file has the empty fingerprint
		}
		return fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano()), nil
	})
	return fingerprint, err == nil
}

// evalErrKeySep separates the rule name from the blocked action in an evalErrs
// key, so a guard error and its rule's own condition error never collide. The
// NUL byte cannot appear in either part, which also lets the store-level keys
// below start with it without ever colliding with a rule name.
const evalErrKeySep = "\x00"

// Keys for errors that belong to no single rule.
const (
	operationSettlingReadErrKey  = evalErrKeySep + "operation-settling-read"
	operationSettlingClearErrKey = evalErrKeySep + "operation-settling-clear"
)

// workerEmission is the event cadence for errors that belong to no single rule,
// so they inherit the global policy instead of repeating unconditionally.
func (w *Worker) workerEmission() emission.Policy {
	return emission.Resolve(w.GlobalEmission, emission.Default())
}

// emitStoreError reports a store-level error under the worker's emission policy.
// A store that keeps failing — a full disk, for example — would otherwise repeat
// the same line on every cycle for as long as the condition lasts.
func (w *Worker) emitStoreError(key, msg string) {
	if emission.ShouldRepeat(w.workerEmission().Events, w.evalErrorChanged(key, msg)) {
		w.emit(Event{Kind: eventKindError, Message: msg})
	}
}

// evalErrorChanged records msg as the current evaluation error for rule name and
// reports whether it differs from the last one recorded. The result is the
// rising edge an emission policy needs.
func (w *Worker) evalErrorChanged(name, msg string) bool {
	if w.evalErrs == nil {
		w.evalErrs = map[string]string{}
	}
	if w.evalErrs[name] == msg {
		return false
	}
	w.evalErrs[name] = msg
	return true
}

// clearEvalError forgets a rule's last evaluation error so a recurrence is
// reported again instead of being taken for the same unresolved failure.
func (w *Worker) clearEvalError(name string) {
	delete(w.evalErrs, name)
}

func (w *Worker) windowState(name string) *rules.WindowState {
	if w.windows == nil {
		w.windows = map[string]*rules.WindowState{}
	}
	s := w.windows[name]
	if s == nil {
		s = &rules.WindowState{}
		w.windows[name] = s
	}
	return s
}

func (w *Worker) publishRemediation() {
	if w.Remediation == nil {
		return
	}
	now := clockOrNow(w.Now)
	report := w.Policy.Report(w.State, now())
	report.HeldRestart = w.heldRestart()
	w.Remediation.Publish(w.Service, report)
}

func (w *Worker) publishRuleWindows(ctx context.Context, ev *rules.Evaluator, at time.Time, evals map[string]ruleEvalResult) {
	if w.RuleWindows == nil || ev == nil {
		return
	}
	reports := rules.BuildRuleWindowReportsAt(ctx, w.Rules, w.windows, at, func(ctx context.Context, r rules.Rule) (bool, error) {
		return w.evalRule(ctx, ev, r, evals)
	})
	w.RuleWindows.Publish(w.Service, reports)
}

func (w *Worker) persistRuleState() {
	if w.PersistState == nil {
		return
	}
	windows := w.windows
	if w.windowStore != nil {
		windows = nil
	} else if windows == nil {
		windows = map[string]*rules.WindowState{} // read, and none left
	}
	w.PersistState(w.State, windows, w.restoredRules)
}

func (w *Worker) emit(e Event) {
	e.Message = w.expandRuntime(e.Message, e)
	w.emitLiteral(e)
}

// emitLiteral records an event whose message must not be expanded: one that
// quotes host output, where a ${service} is the program's text, not Sermo's.
func (w *Worker) emitLiteral(e Event) {
	e.Service = w.Service
	emitSafe(w.Emit, e)
}

const (
	runtimePlaceholderDate           = "${date}"
	runtimePlaceholderEvent          = "${event}"
	runtimePlaceholderAction         = "${action}"
	runtimePlaceholderService        = "${service}"
	runtimePlaceholderRuleDuration   = "${rule.duration}"
	runtimePlaceholderRuleWindow     = "${rule.window}"
	runtimePlaceholderCheckName      = "${check.name}"
	runtimePlaceholderCheckType      = "${check.type}"
	runtimePlaceholderCheckMetric    = "${check.metric}"
	runtimePlaceholderCheckScope     = "${check.scope}"
	runtimePlaceholderCheckOp        = "${check.op}"
	runtimePlaceholderCheckThreshold = "${check.threshold}"
	runtimePlaceholderCheckValue     = "${check.value}"
	runtimePlaceholderChangePath     = "${change.path}"
	runtimePlaceholderChangeApp      = "${change.app}"
	runtimePlaceholderChangeLibrary  = "${change.library}"
	runtimePlaceholderChangeLevel    = "${change.level}"
	runtimePlaceholderChangeOld      = "${change.old_version}"
	runtimePlaceholderChangeNew      = "${change.new_version}"
)

type ruleRuntimeContext struct {
	ruleDuration   string
	ruleWindow     string
	checkName      string
	checkType      string
	checkMetric    string
	checkScope     string
	checkOp        string
	checkThreshold string
	checkValue     string
	changePath     string
	changeApp      string
	changeLibrary  string
	changeLevel    string
	changeOld      string
	changeNew      string
}

type ruleCheckCandidate struct {
	ref          string
	inlineMetric map[string]any
}

// alertRuntimeContext snapshots the readings a templated alert needs before an
// operation can acknowledge them. Plain messages must not evaluate inline probes.
func (w *Worker) alertRuntimeContext(ev *rules.Evaluator, r rules.Rule, change rules.ChangeContext) ruleRuntimeContext {
	for _, action := range r.Actions {
		if action.Type == rules.ActionAlert && strings.Contains(action.Message, "${") {
			return w.ruleRuntimeContext(ev, r, change)
		}
	}
	return ruleRuntimeContext{}
}

// recoveredRuleMessage records the current reading for a simple check condition,
// so an operator can distinguish a genuine recovery from a noisy threshold.
func (w *Worker) recoveredRuleMessage(ev *rules.Evaluator, r rules.Rule, change rules.ChangeContext) string {
	const prefix = "rule condition recovered"
	rc := w.ruleRuntimeContext(ev, r, change)
	if rc.checkValue == "" {
		return prefix
	}

	label := strings.TrimSpace(rc.checkType + " " + rc.checkMetric)
	if label == "" {
		label = rc.checkName
	}
	if label == "" {
		return prefix
	}

	message := prefix + ": " + label + " current " + rc.checkValue
	if rc.checkOp != "" && rc.checkThreshold != "" {
		message += " (threshold " + rc.checkOp + " " + rc.checkThreshold + ")"
	}
	return message
}

// expandRuntime substitutes the runtime built-ins a message may carry: event
// fields such as ${date}/${event}/${action}/${service}, and the rule context
// supplied by ruleRuntimeContext. ${host} was already substituted at resolution.
func (w *Worker) expandRuntime(msg string, e Event) string {
	return w.expandRuntimeWithContext(msg, e, ruleRuntimeContext{})
}

func (w *Worker) expandRuntimeWithContext(msg string, e Event, rc ruleRuntimeContext) string {
	if !strings.Contains(msg, "${") {
		return msg
	}
	now := clockOrNow(w.Now)
	service := e.Service
	if service == "" {
		service = w.Service
	}
	r := strings.NewReplacer(
		runtimePlaceholderDate, now().Format(time.RFC3339),
		runtimePlaceholderEvent, e.Rule,
		runtimePlaceholderAction, e.Action,
		runtimePlaceholderService, service,
		runtimePlaceholderRuleDuration, rc.ruleDuration,
		runtimePlaceholderRuleWindow, rc.ruleWindow,
		runtimePlaceholderCheckName, rc.checkName,
		runtimePlaceholderCheckType, rc.checkType,
		runtimePlaceholderCheckMetric, rc.checkMetric,
		runtimePlaceholderCheckScope, rc.checkScope,
		runtimePlaceholderCheckOp, rc.checkOp,
		runtimePlaceholderCheckThreshold, rc.checkThreshold,
		runtimePlaceholderCheckValue, rc.checkValue,
		runtimePlaceholderChangePath, rc.changePath,
		runtimePlaceholderChangeApp, rc.changeApp,
		runtimePlaceholderChangeLibrary, rc.changeLibrary,
		runtimePlaceholderChangeLevel, rc.changeLevel,
		runtimePlaceholderChangeOld, rc.changeOld,
		runtimePlaceholderChangeNew, rc.changeNew,
	)
	return r.Replace(msg)
}

func (w *Worker) ruleRuntimeContext(ev *rules.Evaluator, r rules.Rule, change rules.ChangeContext) ruleRuntimeContext {
	rc := ruleRuntimeContext{
		ruleDuration: rules.WindowDurationDescription(r),
		ruleWindow:   rules.WindowDescription(r),
	}
	rc.applyChange(change, w.libBaseline)
	candidate, ok := singleRuleCheckCandidate(r.If)
	if !ok {
		return rc
	}
	if candidate.ref != "" {
		rc.checkName = candidate.ref
		if entry, ok := w.MetricChecks[candidate.ref].(map[string]any); ok {
			rc.applyCheckEntry(entry)
		}
		if ev != nil {
			if res, ok := ev.Cache[candidate.ref]; ok {
				rc.applyCheckResult(candidate.ref, res)
			}
		}
		return rc
	}
	if candidate.inlineMetric != nil {
		rc.applyInlineMetric(ev, candidate.inlineMetric)
	}
	return rc
}

func (rc *ruleRuntimeContext) applyChange(change rules.ChangeContext, baseline *ArtifactBaseline) {
	rc.changePath = change.Path
	rc.changeApp = change.App
	rc.changeLibrary = change.Library
	rc.changeLevel = change.Level
	rc.changeOld, rc.changeNew = "", ""
	if change.App == "" || change.LevelValue == 0 {
		return
	}
	rc.changeOld, rc.changeNew = baseline.versionChange(versionKey(change.App, change.LevelValue))
}

func (rc *ruleRuntimeContext) applyCheckEntry(entry map[string]any) {
	setRuntimeField(&rc.checkType, cfgval.String(entry[checks.CheckKeyType]))
	if rc.checkType != checks.CheckTypeMetric {
		return
	}
	scope := cfgval.AsString(entry[checks.CheckKeyScope])
	if scope == "" {
		scope = checks.MetricScopeService
	}
	setRuntimeField(&rc.checkMetric, cfgval.AsString(entry[checks.CheckKeyName]))
	setRuntimeField(&rc.checkScope, scope)
	setRuntimeField(&rc.checkOp, cfgval.AsString(entry[checks.CheckKeyOp]))
	setRuntimeField(&rc.checkThreshold, cfgval.String(entry[checks.CheckKeyValue]))
}

func (rc *ruleRuntimeContext) applyCheckResult(name string, res checks.Result) {
	rc.checkName = name
	if res.Check != "" {
		rc.checkName = res.Check
	}
	if len(res.Data) == 0 {
		return
	}
	setRuntimeField(&rc.checkType, cfgval.String(res.Data[checks.DataKeyType]))
	setRuntimeField(&rc.checkMetric, cfgval.String(res.Data[checks.DataKeyMetric]))
	setRuntimeField(&rc.checkScope, cfgval.String(res.Data[checks.DataKeyScope]))
	setRuntimeField(&rc.checkOp, cfgval.String(res.Data[checks.DataKeyOp]))
	unit := cfgval.String(res.Data[checks.DataKeyUnit])
	setRuntimeField(&rc.checkThreshold, checks.FormatDisplayValueWithUnit(checks.DataKeyValue, res.Data[checks.DataKeyThreshold], unit))
	setRuntimeField(&rc.checkValue, checks.FormatDisplayValueWithUnit(checks.DataKeyValue, res.Data[checks.DataKeyValue], unit))
}

func (rc *ruleRuntimeContext) applyInlineMetric(ev *rules.Evaluator, metric map[string]any) {
	scope := cfgval.AsString(metric[checks.CheckKeyScope])
	if scope == "" {
		scope = checks.MetricScopeService
	}
	name := cfgval.AsString(metric[rules.FieldName])
	threshold := cfgval.String(metric[rules.FieldValue])
	rc.checkName = name
	rc.checkType = checks.CheckTypeMetric
	rc.checkMetric = name
	rc.checkScope = scope
	rc.checkOp = cfgval.AsString(metric[rules.FieldOp])
	rc.checkThreshold = threshold
	if ev == nil || ev.Deps.Metrics == nil || name == "" {
		return
	}
	reading, ok := ev.Deps.Metrics(scope, name)
	if !ok {
		return
	}
	value, unit, ready, err := metrics.ReadingValueForThreshold(reading, threshold)
	if err == nil && ready {
		rc.checkThreshold = checks.FormatDisplayValueWithUnit(checks.DataKeyValue, threshold, unit)
		rc.checkValue = checks.FormatDisplayValueWithUnit(checks.DataKeyValue, value, unit)
	}
}

func setRuntimeField(field *string, value string) {
	if value != "" {
		*field = value
	}
}

func singleRuleCheckCandidate(node map[string]any) (ruleCheckCandidate, bool) {
	var candidates []ruleCheckCandidate
	collectRuleCheckCandidates(node, &candidates)
	if len(candidates) != 1 {
		return ruleCheckCandidate{}, false
	}
	return candidates[0], true
}

func collectRuleCheckCandidates(node map[string]any, candidates *[]ruleCheckCandidate) {
	rules.WalkConditionLeaves(node, func(operator string, operand any) bool {
		switch operator {
		case rules.ConditionFailed, rules.ConditionActive:
			m, ok := operand.(map[string]any)
			if !ok {
				return false
			}
			if ref := cfgval.AsString(m[rules.FieldCheck]); ref != "" {
				*candidates = append(*candidates, ruleCheckCandidate{ref: ref})
				return false
			}
			if metric, ok := m[rules.ConditionMetric].(map[string]any); ok {
				*candidates = append(*candidates, ruleCheckCandidate{inlineMetric: metric})
			}
		case rules.ConditionMetric:
			if metric, ok := operand.(map[string]any); ok {
				*candidates = append(*candidates, ruleCheckCandidate{inlineMetric: metric})
			}
		}
		return false
	})
}
