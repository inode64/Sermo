package operation

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/hostfs"
	"sermo/internal/locks"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
)

// Operation action names, derived from the canonical rule action vocabulary so
// the dispatch cannot drift from the actions rules emit.
const (
	actionStart   = string(rules.ActionStart)
	actionStop    = string(rules.ActionStop)
	actionRestart = string(rules.ActionRestart)
	actionReload  = string(rules.ActionReload)
	actionResume  = string(rules.ActionResume)
	// ActionRepair is a manual-only recovery action. It never becomes a rule
	// action: an operator must explicitly request removal of a proven-stale
	// runtime pidfile before the normal guarded start path runs.
	ActionRepair = string(rules.ActionRepair)
	// ActionPause is a manual-only action that freezes a VM or container in
	// place; remediation never takes a workload out of service this way.
	ActionPause = string(rules.ActionPause)
	// actionCloseSession is intentionally not a rule action: closing an
	// interactive SSH terminal always requires an explicit web request and is
	// never eligible for automatic remediation.
	actionCloseSession = string(rules.ActionCloseSession)
	// actionCloseTerminalSource is intentionally not a rule action: closing an
	// empty tmux server always requires an explicit web request.
	actionCloseTerminalSource = string(rules.ActionCloseTerminalSource)
	// actionKillQuery cancels one database statement a db_queries watch
	// listed. It is never a rule action: an operator requests it, or the
	// watch's own opt-in then.kill_query does under its policy.
	actionKillQuery = string(rules.ActionKillQuery)

	// postflightMaxAttempts lets a daemon finish binding its ready socket after
	// its init manager reports a successful start. The retries remain within the
	// operation's bounded context, so they never turn a failed readiness probe
	// into an unbounded wait. Docker stop uses the same window to publish its
	// inactive state after the final process has exited.
	postflightMaxAttempts   = 5
	postflightRetryInterval = time.Second

	// readinessWindow is how long a service its init already runs may keep
	// failing its verify checks after a start: a daemon that loads its data
	// before it binds its port needs more than the init's own settle window.
	readinessWindow      = 30 * time.Second
	readinessMaxAttempts = int(readinessWindow / postflightRetryInterval)
)

// Engine performs the operation flow (docs/safety.md "The operation engine")
// for one service over injected capability
// closures. A nil closure means that capability is absent (e.g. no preflight
// section), which is treated as a pass.
type Engine struct {
	Service string // config service name
	Unit    string // backend unit, passed to Manager
	Backend string
	// Lifecycle is the resolved service contract shared by monitoring and
	// operations. Its zero value preserves stop/start with no auxiliaries for
	// directly-built test engines.
	Lifecycle config.ServiceLifecycle
	// StopArtifacts are stopped-state invariants verified after a clean stop.
	StopArtifacts config.StopArtifacts

	ConfigError error
	// IfRunning limits stop, restart and reload to a freshly observed running target.
	IfRunning   bool
	Manager     servicemgr.Manager
	AcquireLock func(ttl time.Duration) (release func() error, err error)
	NamedLocks  func() ([]locks.Lock, error)
	Guard       func(ctx context.Context, action string) (rules.GuardBlock, error)
	Preflight   func(ctx context.Context) checks.Outcome
	Postflight  func(ctx context.Context) checks.Outcome
	// SessionVerifier re-discovers a manual SSH-session target immediately before
	// signalling it. Nil means this service does not offer session closing.
	SessionVerifier func(ctx context.Context, target SessionTarget) (SessionBoundary, error)
	SessionSignaler process.Signaler
	SessionExited   func(int, uint64) (bool, error)
	// SMBSessionVerifier refreshes the whole worker group before a manual close.
	SMBSessionVerifier func(context.Context, SMBSessionTarget) (process.Process, error)
	// ManagedSessionCloser revalidates and terminates one exact login-manager
	// session. It never falls through to direct PID signalling.
	ManagedSessionCloser func(ctx context.Context, target SessionTarget) error
	// TerminalSessionCloser revalidates and closes one tmux/screen session
	// through its configured client. It remains a manual-only operation.
	TerminalSessionCloser func(ctx context.Context, target TerminalSessionTarget) error
	// TerminalSessionVerifier revalidates a screen server whose client was removed.
	TerminalSessionVerifier func(ctx context.Context, target TerminalSessionTarget) (process.Process, error)
	// EmptyTerminalSessionCloser revalidates and closes one configured empty
	// tmux server through its own client. It remains a manual-only operation.
	EmptyTerminalSessionCloser func(ctx context.Context, target TerminalSessionSourceTarget) error
	// DBQueryKiller re-verifies one listed database statement against a fresh
	// sample and cancels it (or closes its connection). It returns the
	// operator-facing description of what it stopped. Nil means the service
	// has no db_queries watch.
	DBQueryKiller func(ctx context.Context, target DBQueryTarget) (string, error)
	// ReloadFunc reloads the service's config in place. A `reload:` block builds
	// a closure: a native signal/command that either overrides the backend reload
	// (`when: always`) or stands in for it when the init has no reload of its own
	// (`when: auto`). A nil closure means reload is unavailable.
	ReloadFunc     func(ctx context.Context) error
	verifyReloaded func(context.Context) error
	ResumeFunc     func(ctx context.Context) error
	// PauseFunc freezes the target in place (libvirt suspend, Docker pause). A
	// nil closure means the backend cannot pause.
	PauseFunc        func(ctx context.Context) error
	ObserveProcesses func() (process.Observation, error)
	// ObserveTracked keeps generation evidence after backend PID attribution ends.
	ObserveTracked func([]process.Process) (process.Observation, error)
	Discover       func() ([]process.Process, error)
	// DiscoverTracked retains old generations even when they leave discovery.
	DiscoverTracked func([]process.Process) ([]process.Process, error)
	Reaper          process.Reaper
	KillPolicy      process.KillPolicy
	// RepairStalePIDFiles removes only the proven-dead runtime pidfiles that
	// prevent a failed or inactive service from starting. Build wires it from
	// the service's declared pidfile selectors; keeping it injectable makes the
	// engine's action ordering independently testable.
	RepairStalePIDFiles func(context.Context) ([]string, error)
	Sleep               func(time.Duration)
	OperationTimeout    time.Duration
	Emit                func(Result)
}

type plan struct {
	action               string
	preflight            bool
	reconcile            bool
	stop                 bool
	start                bool
	resume               bool
	pause                bool
	reload               bool
	postflight           bool
	closeSession         *SessionTarget
	closeSMBSession      *SMBSessionTarget
	closeTerminalSession *TerminalSessionTarget
	closeTerminalSource  *TerminalSessionSourceTarget
	killQuery            *DBQueryTarget
	repair               bool
}

// SessionTarget is a freshly displayed SSH terminal session. StartTicks binds
// its PID to one process generation so a PID that has exited and been reused is
// rejected before it can be closed. ManagedByLogind selects the independently
// verified systemd-logind path and never authorizes direct signalling.
type SessionTarget struct {
	PID             int
	StartTicks      uint64
	Terminal        string
	ManagedByLogind bool
}

// SessionBoundary is freshly verified server-side evidence, never client input.
type SessionBoundary struct {
	Residual          bool
	MonitorPID        int
	MonitorStartTicks uint64
	Exe               string
	ExePrev           string
	ExeFile           process.ExecutableFile
	Cgroup            string
	UID               uint32
}

// TerminalSessionTarget identifies one exact multiplexer session generation
// from a configured terminal_sessions check.
type TerminalSessionTarget struct {
	Check       string
	Multiplexer string
	Name        string
	User        string
	Identity    string
}

// TerminalSessionSourceTarget identifies one configured terminal_sessions
// source. The source configuration remains server-side and is never accepted
// from a browser request.
type TerminalSessionSourceTarget struct {
	Check string
}

// DBQueryTarget is one statement a service's db_queries watch listed. The
// watch's connection configuration stays server-side; only the statement's
// identity comes from the request.
type DBQueryTarget struct {
	Watch string
	checks.DBQueryKill
}

// lifecyclePlans is the one list of service lifecycle actions and their
// phases, in the guard vocabulary's order. Do dispatches through it, and
// ServiceActions, IsServiceAction and ForecastActive derive from it. Every
// action honors the operation lock, named locks and guards; stop and pause run
// no preflight or postflight. Restart is a verified stop and start under one
// lock and deadline, reload asks the init system to reload in place, and
// repair clears a proven-stale runtime pidfile before its start; repair is
// manual-only, rules cannot dispatch it.
var lifecyclePlans = []plan{
	{action: actionRestart, preflight: true, reconcile: true, stop: true, start: true, postflight: true},
	{action: actionStart, preflight: true, reconcile: true, start: true, postflight: true},
	{action: actionStop, stop: true},
	{action: actionReload, preflight: true, reload: true, postflight: true},
	{action: actionResume, preflight: true, resume: true, postflight: true},
	{action: ActionPause, pause: true},
	{action: ActionRepair, preflight: true, repair: true, reconcile: true, start: true, postflight: true},
}

func lifecyclePlan(action string) (plan, bool) {
	i := slices.IndexFunc(lifecyclePlans, func(p plan) bool { return p.action == action })
	if i < 0 {
		return plan{}, false
	}
	return lifecyclePlans[i], true
}

// CloseSession gracefully terminates one operator-selected SSH session. It
// shares the service operation lock, named locks, guards, timeout and event
// path with normal service actions, but deliberately skips service pre/post
// flight because the SSH daemon itself remains running. Connected process closes
// send only SIGTERM and never escalate; a residual sudo terminal is authorized
// by its own verified session evidence and escalates through the reaper.
// Managed closes use the independently verified login manager.
func (e Engine) CloseSession(ctx context.Context, target SessionTarget) Result {
	return e.run(ctx, plan{action: actionCloseSession, closeSession: &target})
}

// CloseTerminalSession closes one operator-selected tmux or screen session
// through the same lock, guard, timeout and event path as SSH session closes.
func (e Engine) CloseTerminalSession(ctx context.Context, target TerminalSessionTarget) Result {
	return e.run(ctx, plan{action: actionCloseSession, closeTerminalSession: &target})
}

// CloseEmptyTerminalSession closes one freshly revalidated empty tmux server
// through the same lock, guard, timeout and event path as other manual closes.
func (e Engine) CloseEmptyTerminalSession(ctx context.Context, target TerminalSessionSourceTarget) Result {
	return e.run(ctx, plan{action: actionCloseTerminalSource, closeTerminalSource: &target})
}

// KillDBQuery cancels one listed database statement through the same lock,
// guard, timeout and event path as the manual session closes. The killer
// re-verifies the statement immediately before acting.
func (e Engine) KillDBQuery(ctx context.Context, target DBQueryTarget) Result {
	return e.run(ctx, plan{action: actionKillQuery, killQuery: &target})
}

func (e Engine) userResolver() process.UserResolver {
	if e.Reaper.ResolveUser != nil {
		return e.Reaper.ResolveUser
	}
	return process.DefaultUserLookup().ResolveUser
}

// Do dispatches one action name to the matching operation, returning its Result.
// It is the single action-dispatch point shared by the CLI, the daemon worker and
// the web UI; an unrecognized action yields a failed Result without running
// anything.
func (e Engine) Do(ctx context.Context, action string) Result {
	p, ok := lifecyclePlan(action)
	if !ok {
		return Result{Service: e.Service, Action: action, Status: ResultFailed, Message: "unknown action " + action}
	}
	return e.run(ctx, p)
}

func (e Engine) run(ctx context.Context, p plan) (result Result) {
	result = Result{Service: e.Service, Action: p.action, Backend: e.Backend, Status: ResultOK}

	var repairedPIDFiles []string

	// Step 2: exactly one event per operation, on every exit path including a
	// failed lock acquisition and a panic. Registered first.
	defer func() { e.emitFinal(&result, repairedPIDFiles, recover()) }()

	timeout := e.operationTimeout(ctx, p)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if e.ConfigError != nil {
		result.Status, result.Refused = ResultFailed, true
		result.Message = "config: " + e.ConfigError.Error()
		return result
	}

	// Step 3: acquire the internal operation lock; fail fast if held. It must
	// outlive the operation it guards: a long graceful stop that let it expire
	// mid-flight would admit a second operation on the same service, whose
	// SIGKILL could then hit the freshly restarted PID.
	release, err := e.AcquireLock(max(defaultLockTTL, timeout+lockTTLMargin))
	if err != nil {
		applyLockError(&result, err)
		return result
	}
	// Step 4: release only after a successful acquire.
	// It runs before the event defer above, so a lock that could not be
	// released (and will block this service until its TTL) is reported in the
	// operation's one audited result instead of being silently discarded.
	defer releaseOperationLock(release, &result)

	if e.IfRunning && !e.checkRunning(ctx, p.action, &result) {
		return result
	}
	if !e.checkNamedLocks(&result) || !e.runPreflight(ctx, p, &result) || !e.checkGuards(ctx, p, &result) {
		return result
	}
	if e.runCloseAction(ctx, p, &result) {
		return result
	}
	var prepared bool
	p, prepared = e.prepareDockerStart(ctx, p, &result)
	if !prepared {
		return result
	}
	if p.repair {
		var repaired bool
		repairedPIDFiles, repaired = e.runRepair(ctx, &result)
		if !repaired {
			return result
		}
	}

	reconciled, proceed := e.runReconciliation(ctx, p, &result)
	if !proceed {
		return result
	}
	if p.repair && !e.resetRepairedState(ctx, &result) {
		return result
	}

	var stopped, systemdReactivated bool
	if p.stop {
		stopped, systemdReactivated = e.stopService(ctx, &result)
		if !stopped {
			return result
		}
		result.Relaunched = p.start
	}

	if p.start && !e.startService(ctx, &result, systemdReactivated) {
		return result
	}

	if p.resume && !e.optionalBackendAction(ctx, &result, actionResume, e.ResumeFunc) {
		return result
	}
	if p.pause && !e.optionalBackendAction(ctx, &result, ActionPause, e.PauseFunc) {
		return result
	}
	if p.reload && !e.reloadService(ctx, &result) {
		return result
	}
	if !e.runPostflight(ctx, p, &result) || !e.verifyCreatedContainer(ctx, &result) {
		return result
	}

	result.Message = p.action + " ok"
	if reconciled {
		result.Message += " (reconciled stale init state)"
	}
	if systemdReactivated {
		result.Message += " (systemd reactivated the same unit)"
	}
	return result
}

// runRepair prepares a manual recovery before the normal start phase. It keeps
// repair-specific failure wording out of the top-level operation state machine,
// where the common lock, guard, preflight and postflight sequence remains easy
// to audit.
func (e Engine) runRepair(ctx context.Context, result *Result) ([]string, bool) {
	if e.RepairStalePIDFiles == nil {
		result.Status = ResultFailed
		result.Message = "repair is unavailable for this service"
		return nil, false
	}
	removed, err := e.RepairStalePIDFiles(ctx)
	if err != nil {
		result.Status = ResultFailed
		result.Message = "repair: " + err.Error()
		return removed, false
	}
	return removed, true
}

// emitFinal emits the operation's one event. The result starts as ok, so a
// panic part-way through (say after the stop phase) would otherwise be audited
// as a successful action and, never reaching the worker's policy record, be
// retried next cycle without cooldown. A recovered panic is recorded as a
// failure and then re-raised for the caller's own recovery. The pidfiles a
// repair removed are named whatever came of it: they are gone either way.
func (e Engine) emitFinal(result *Result, repairedPIDFiles []string, recovered any) {
	if recovered != nil {
		result.Status = ResultFailed
		result.Message = fmt.Sprintf("panic during %s: %v", result.Action, recovered)
	}
	if len(repairedPIDFiles) > 0 {
		result.Message += " (removed stale pidfile: " + strings.Join(repairedPIDFiles, ", ") + ")"
	}
	if len(result.Warnings) > 0 {
		result.Message += " (warnings: " + strings.Join(result.Warnings, "; ") + ")"
	}
	if e.Emit != nil {
		e.Emit(*result)
	}
	if recovered != nil {
		panic(recovered)
	}
}

// releaseOperationLock releases the operation lock and keeps a failure as a
// warning on the operation's result.
func releaseOperationLock(release func() error, result *Result) {
	if err := release(); err != nil {
		result.Warnings = append(result.Warnings, "release operation lock: "+err.Error())
	}
}

// resetRepairedState clears a failed init marker after reconciliation handled
// any survivors. It goes through resetStopped, which revalidates process
// absence immediately before the reset and verifies the backend converged to
// inactive, so a repair never zaps the bookkeeping of a live daemon and then
// starts a second instance beside it.
func (e Engine) resetRepairedState(ctx context.Context, result *Result) bool {
	if e.Manager == nil {
		return true
	}
	status, err := e.Manager.Status(ctx, e.Unit)
	if err != nil {
		result.Status, result.Message = ResultFailed, "repair: query init state: "+err.Error()
		return false
	}
	if status.Status != servicemgr.StatusFailed {
		return true
	}
	if err := e.resetStopped(ctx, false); err != nil {
		result.Status, result.Message = ResultFailed, "repair: "+err.Error()
		return false
	}
	return true
}

// runCloseAction executes one manual session-close variant when the plan carries
// one. Both successful and failed closes are terminal for the operation; the
// caller's deferred event emission therefore remains the single audit path.
func (e Engine) runCloseAction(ctx context.Context, p plan, result *Result) bool {
	if p.closeSession != nil {
		if e.closeSession(ctx, *p.closeSession, result) {
			result.Message = "close SSH session ok"
		}
		return true
	}
	if p.closeSMBSession != nil {
		e.closeSMBSession(ctx, *p.closeSMBSession, result)
		result.Message += fmt.Sprintf("; check=%q identity=%q", p.closeSMBSession.Check, p.closeSMBSession.Identity)
		return true
	}
	if p.closeTerminalSession != nil {
		if e.closeTerminalSession(ctx, *p.closeTerminalSession, result) {
			result.Message = "close terminal session ok"
		}
		target := p.closeTerminalSession
		result.Message += fmt.Sprintf("; multiplexer=%q session=%q user=%q check=%q identity=%q", target.Multiplexer, target.Name, target.User, target.Check, target.Identity)
		return true
	}
	if p.closeTerminalSource != nil {
		if e.closeTerminalSource(ctx, *p.closeTerminalSource, result) {
			result.Message = "close empty terminal session source ok"
		}
		return true
	}
	if p.killQuery != nil {
		e.killQuery(ctx, *p.killQuery, result)
		return true
	}
	return false
}

func (e Engine) killQuery(ctx context.Context, target DBQueryTarget, result *Result) {
	const prefix = "kill query: "
	if e.DBQueryKiller == nil {
		failUnavailable(result, "query kill is unavailable for this service")
		return
	}
	var stopped string
	closer := func(ctx context.Context) error {
		var err error
		stopped, err = e.DBQueryKiller(ctx, target)
		return err
	}
	if runSessionCloser(ctx, result, closer, "", prefix) {
		result.Message = prefix + stopped
	}
}

// runReconciliation applies the start/restart stale-init guard and translates
// its outcome into the operation result. Keeping this phase-shaped helper next
// to run makes the top-level operation sequence readable without duplicating the
// fail-closed result contract.
func (e Engine) runReconciliation(ctx context.Context, p plan, result *Result) (reconciled, proceed bool) {
	if !p.reconcile {
		return false, true
	}
	reconciled, remaining, err := e.reconcileInitState(ctx, result)
	if err != nil {
		result.Status = reconciliationStatus(err)
		result.Message = err.Error()
		result.Processes = remaining
		return false, false
	}
	if len(remaining) > 0 {
		result.Status = ResultOrphanProcesses
		result.Message = residualsRemain(remaining, "before "+p.action)
		result.Processes = remaining
		return false, false
	}
	result.Relaunched = result.Relaunched || reconciled
	return reconciled, true
}

// residualsRemain is the operator-facing wording for residual processes the stop
// could not clear, in the given phase. One owner for both phases, so a new one
// cannot invent a second spelling — the same reason timeoutDuring exists.
//
// It calls out how many are strays. A stray survives a stop precisely because
// nothing in the configuration accounts for it, so "residual process" alone sends
// the operator looking for a selector that was never written; naming it, and the
// setting that keeps such a workload on purpose, is the difference between a
// dead end and a next step.
func residualsRemain(remaining []process.Process, phase string) string {
	message := fmt.Sprintf("%d residual process(es) remain %s", len(remaining), phase)
	strays := len(process.Strays(remaining))
	if strays == 0 {
		return message
	}
	return fmt.Sprintf("%s (%d stray, unaccounted for by any selector; set %s if the unit keeps it alive on purpose)",
		message, strays, process.StopPolicyFieldPath(process.StopPolicyKeyKeepChildren))
}

func (e Engine) closeSession(ctx context.Context, target SessionTarget, result *Result) bool {
	const prefix = "close SSH session: "
	if target.ManagedByLogind {
		var closer func(context.Context) error
		if e.ManagedSessionCloser != nil {
			closer = func(ctx context.Context) error { return e.ManagedSessionCloser(ctx, target) }
		}
		return runSessionCloser(ctx, result, closer, "managed SSH session close is unavailable for this service", prefix)
	}
	if e.SessionVerifier == nil {
		return failSession(result, prefix, errors.New("SSH session close is unavailable for this service"))
	}
	boundary, err := e.SessionVerifier(ctx, target)
	if err != nil {
		return failSession(result, prefix, err)
	}
	// The verifier may not honor ctx; never proceed after cancellation.
	if err := ctx.Err(); err != nil {
		return failSession(result, prefix, err)
	}
	if !filepath.IsAbs(boundary.Exe) && !(filepath.IsAbs(boundary.ExePrev) && boundary.ExeFile.Inode != 0 && boundary.Cgroup != "") {
		return failSession(result, prefix, errors.New("SSH session executable is unavailable"))
	}
	if boundary.Residual {
		return e.closeResidualSession(ctx, target, boundary, result)
	}
	proc := process.Process{PID: target.PID, StartTicks: target.StartTicks, Exe: boundary.Exe, ExeOK: boundary.ExePrev == "", ExePrev: boundary.ExePrev, ExeFile: boundary.ExeFile, Cgroup: boundary.Cgroup, UID: boundary.UID}
	return e.terminateSessionProcess(ctx, proc, result, prefix)
}

func (e Engine) closeTerminalSession(ctx context.Context, target TerminalSessionTarget, result *Result) bool {
	if strings.HasPrefix(target.Identity, checks.TerminalSessionResidualPrefix) {
		return e.closeResidualTerminalSession(ctx, target, result)
	}
	var closer func(context.Context) error
	if e.TerminalSessionCloser != nil {
		closer = func(ctx context.Context) error { return e.TerminalSessionCloser(ctx, target) }
	}
	return runSessionCloser(ctx, result, closer, "terminal session close is unavailable for this service", "close terminal session: ")
}

// runSessionCloser runs one session-close step: a nil closer reports the
// unavailable message, a cancelled context or a closer error reports
// errorPrefix plus the cause.
func runSessionCloser(ctx context.Context, result *Result, closer func(context.Context) error, unavailable, errorPrefix string) bool {
	if closer == nil {
		return failUnavailable(result, unavailable)
	}
	if err := ctx.Err(); err != nil {
		return failSession(result, errorPrefix, err)
	}
	if err := closer(ctx); err != nil {
		return failSession(result, errorPrefix, err)
	}
	return true
}

func (e Engine) closeTerminalSource(ctx context.Context, target TerminalSessionSourceTarget, result *Result) bool {
	const prefix = "close empty terminal session source: "
	if e.EmptyTerminalSessionCloser == nil {
		return failUnavailable(result, "empty terminal session source close is unavailable for this service")
	}
	if target.Check == "" {
		return failUnavailable(result, prefix+"invalid terminal session source")
	}
	closer := func(ctx context.Context) error { return e.EmptyTerminalSessionCloser(ctx, target) }
	return runSessionCloser(ctx, result, closer, "", prefix)
}

// failSession marks result failed with prefix plus err and returns false, the
// shape every session-close step reports through.
func failSession(result *Result, prefix string, err error) bool {
	result.Status = ResultFailed
	result.Message = prefix + err.Error()
	return false
}

// failUnavailable marks result failed with a fixed message and returns false.
func failUnavailable(result *Result, message string) bool {
	result.Status = ResultFailed
	result.Message = message
	return false
}

// failPhase marks result failed with the phase's timeout message when the
// context expired, else errPrefix plus the backend error. It always returns
// false so callers can `return failPhase(...)` from a bool-shaped step.
func failPhase(ctx context.Context, result *Result, timeoutMsg, errPrefix string, err error) bool {
	result.Status = ResultFailed
	if timedOut(ctx) {
		result.Message = timeoutMsg
	} else {
		result.Message = errPrefix + err.Error()
	}
	return false
}

// timeoutDuring and cancelledDuring are the two operator-facing wordings for an
// operation the context ended in a named phase. One owner each, so a new phase
// cannot invent a second spelling of either.
func timeoutDuring(phase string) string   { return "operation timed out during " + phase }
func cancelledDuring(phase string) string { return "operation cancelled during " + phase }

// failWait marks result failed for a bounded wait the context ended, telling a
// real deadline apart from a cancellation. A config reload (SIGHUP) or shutdown
// cancels the operation context, and every configuration deployment reloads the
// daemon — so reporting that as a timeout sends the operator looking for a slow
// service that does not exist. The phase names the wait in the operator's terms.
func failWait(ctx context.Context, result *Result, phase string) bool {
	result.Status = ResultFailed
	if timedOut(ctx) {
		result.Message = timeoutDuring(phase)
	} else {
		result.Message = cancelledDuring(phase)
	}
	return false
}

// optionalBackendAction runs a backend verb only some managers implement
// (resume, pause); a nil closure means this service's backend lacks it.
func (e Engine) optionalBackendAction(ctx context.Context, result *Result, action string, run func(context.Context) error) bool {
	if run == nil {
		result.Status, result.Message = ResultFailed, action+": operation unsupported by backend"
		return false
	}
	return e.runBackendAction(ctx, result, action, run)
}

func (e Engine) reloadService(ctx context.Context, result *Result) bool {
	if e.ReloadFunc == nil {
		result.Status, result.Message = ResultFailed, "reload: operation unsupported by service configuration"
		return false
	}
	run := e.ReloadFunc
	var pending error
	if e.verifyReloaded != nil {
		run = func(ctx context.Context) error {
			if err := e.ReloadFunc(ctx); err != nil {
				return err
			}
			// Sending a signal only starts the drain. Keep the operation lock until the
			// service actually runs the installed executable and library mappings.
			for {
				err := e.verifyReloaded(ctx)
				if err == nil {
					pending = nil
					return nil
				}
				// A check the deadline cut short says nothing about the drain.
				if ctx.Err() == nil || pending == nil {
					pending = err
				}
				if err := process.Wait(ctx, e.Sleep, postflightRetryInterval); err != nil {
					return fmt.Errorf("waiting for upgraded processes: %w", err)
				}
			}
		}
	}
	if !e.runBackendAction(ctx, result, actionReload, run) {
		if pending != nil {
			result.Message += ": " + pending.Error()
		}
		return false
	}
	result.Relaunched = e.verifyReloaded != nil
	return true
}

// runBackendAction centralizes the result contract shared by backend actions:
// timeout-aware errors followed by a settle-aware status check. Higher-level
// safety gates and postflight remain in run, around this primitive. The check
// retries within the same bounded window postflight uses, because a backend
// can accept a start and report the settled state a moment later — OpenRC
// answers `inactive` until a starting service's readiness callback runs.
func (e Engine) runBackendAction(ctx context.Context, result *Result, action string, run func(context.Context) error) bool {
	if err := ctx.Err(); err != nil {
		return failPhase(ctx, result, timeoutDuring(action), action+": ", err)
	}
	actionErr := run(ctx)
	if actionErr != nil && (action != actionStart || ctx.Err() != nil) {
		return failPhase(ctx, result, timeoutDuring(action), action+": ", actionErr)
	}
	for attempt := range postflightMaxAttempts {
		final := attempt+1 == postflightMaxAttempts
		healthy, settled := e.ensureServiceHealthy(ctx, result, action, final)
		if settled {
			if actionErr != nil {
				observation, err := e.observeProcesses(ctx)
				if !healthy || err != nil || !observation.Trusted {
					return failPhase(ctx, result, timeoutDuring(action), action+": ", actionErr)
				}
				result.Warnings = append(result.Warnings, action+" command: "+actionErr.Error()+"; running process and init state verified")
			}
			return healthy
		}
		if err := process.Wait(ctx, e.Sleep, postflightRetryInterval); err != nil {
			return failWait(ctx, result, action+" settle wait")
		}
	}
	return false
}

// expectedStatusAfter is the backend status a backend action must reach. An
// action absent here (reload) only has to avoid a failed status.
var expectedStatusAfter = map[string]servicemgr.Status{
	actionStart:   servicemgr.StatusActive,
	actionRestart: servicemgr.StatusActive,
	actionResume:  servicemgr.StatusActive,
	ActionRepair:  servicemgr.StatusActive,
	ActionPause:   servicemgr.StatusPaused,
}

// ensureServiceHealthy judges the backend state after a backend action against
// expectedStatusAfter. final marks the last postflight attempt: until then a not-yet-reached status
// only reports settling=false so the bounded window keeps waiting — OpenRC
// holds a starting service in `inactive` until its readiness callback runs,
// and failing on that instant verdict aborted restarts of services that were
// coming up fine. A failed status fails fast on every attempt, except OpenRC's
// `crashed` after an action that starts the service: it only means that the
// pidfile names no live process, which is also how a daemon that
// start-stop-daemon put in the background reads until its pidfile is written.
func (e Engine) ensureServiceHealthy(ctx context.Context, result *Result, action string, final bool) (healthy, settled bool) {
	status, err := e.Manager.Status(ctx, e.Unit)
	if err != nil {
		return failPhase(ctx, result, timeoutDuring(action+" status"), "status after "+action+": ", err), true
	}
	want, expected := expectedStatusAfter[action]
	unsettled := !final && want == servicemgr.StatusActive && e.Backend == string(servicemgr.BackendOpenRC)
	if status.Status == servicemgr.StatusFailed && !unsettled {
		result.Status, result.Message = ResultFailed, "service failed after "+action+e.failureCause(ctx)
		return false, true
	}
	if expected && status.Status != want {
		if !final {
			return false, false
		}
		result.Status, result.Message = ResultFailed, "service not "+string(want)+" after "+action
		return false, true
	}
	// A paused workload keeps its processes frozen in place, so the resident
	// process check below does not apply: the paused status is the verdict.
	if action == ActionPause {
		return true, true
	}
	if e.Lifecycle.ProcessMode == config.ServiceProcessResident {
		observation, err := e.observeProcesses(ctx)
		if err != nil {
			result.Status, result.Message = ResultFailed, err.Error()
			return false, true
		}
		if err := e.healthIdentityError(observation.Principal()); err != nil {
			if !final {
				return false, false
			}
			result.Status, result.Message = ResultFailed, err.Error()
			return false, true
		}
	}
	return true, true
}

// failureCause is ": " and what the backend knows of why the unit failed, or
// "" when it knows nothing. Without it an operator reading "service failed
// after start" cannot tell a port already in use from a crash or a timeout.
func (e Engine) failureCause(ctx context.Context) string {
	reporter, ok := e.Manager.(servicemgr.FailureReporter)
	if !ok {
		return ""
	}
	if cause := reporter.FailureCause(ctx, e.Unit); cause != "" {
		return ": " + cause
	}
	return ""
}

// runPostflight samples the service's verify checks until they pass. Its init
// state has postflightMaxAttempts to settle, whatever the action. After a start
// the checks alone get readinessWindow, counted in attempts and in time so slow
// probes do not multiply it: a service still loading its data is active and not
// ready yet, while one that dies in the window ends it at once.
func (e Engine) runPostflight(ctx context.Context, p plan, result *Result) bool {
	if !p.postflight || e.Postflight == nil {
		return true
	}
	attempts := postflightMaxAttempts
	if p.start {
		attempts = readinessMaxAttempts
	}
	begin := time.Now()
	var out checks.Outcome
	postflightReady := false
	for attempt := range attempts {
		settleOver := attempt+1 >= postflightMaxAttempts
		readyForChecks := true
		if p.start || p.resume {
			healthy, settled := e.ensureServiceHealthy(ctx, result, result.Action, settleOver)
			if settled && !healthy {
				return false
			}
			if !settled {
				// Not active yet: spend this attempt on the settle wait below
				// instead of judging checks against a still-starting service.
				postflightReady = false
				readyForChecks = false
				out = checks.Outcome{}
			}
		}
		if readyForChecks && !postflightReady {
			out = e.Postflight(ctx)
			postflightReady = out.OK
		}
		// A service may report active immediately after systemd accepts start and
		// fail a moment later. Keep the bounded postflight window open so the
		// returned operation result matches the backend's settled state. A reload
		// starts nothing and reads no state in the window, so it ends here.
		if postflightReady && (p.reload || settleOver) {
			result.Checks = append(result.Checks, out.Results...)
			return true
		}
		if attempt+1 == attempts || settleOver && time.Since(begin) >= readinessWindow {
			break
		}
		if err := process.Wait(ctx, e.Sleep, postflightRetryInterval); err != nil {
			result.Checks = append(result.Checks, out.Results...)
			return failWait(ctx, result, "postflight")
		}
	}
	result.Checks = append(result.Checks, out.Results...)
	result.Status, result.Message = ResultPostflightFailed, "postflight failed"
	return false
}

func (e Engine) startService(ctx context.Context, result *Result, primaryActive bool) bool {
	if !e.startAuxiliaryUnits(ctx, result, false) {
		return false
	}
	if !primaryActive && !e.runBackendAction(ctx, result, actionStart, func(ctx context.Context) error {
		if result.CreatedContainer != "" {
			creator, ok := e.Manager.(containerCreator)
			if !ok {
				return errors.New("docker creation capability disappeared")
			}
			return creator.StartCreated(ctx, result.CreatedContainer)
		}
		return e.Manager.Start(ctx, e.Unit)
	}) {
		return false
	}
	return e.startAuxiliaryUnits(ctx, result, true)
}

func (e Engine) checkNamedLocks(result *Result) bool {
	if e.NamedLocks == nil {
		return true
	}
	active, err := e.NamedLocks()
	if err != nil {
		result.Status, result.Refused = ResultFailed, true
		result.Message = "lock scan: " + err.Error()
		return false
	}
	if active = activeOnly(active); len(active) > 0 {
		result.Status = ResultBlocked
		result.Message = "blocked by active runtime lock"
		result.Locks = active
		return false
	}
	return true
}

func (e Engine) runPreflight(ctx context.Context, p plan, result *Result) bool {
	if !e.checkPrimaryUnit(ctx, p, result) {
		return false
	}
	if !p.preflight || e.Preflight == nil {
		return true
	}
	out := e.Preflight(ctx)
	result.Checks = append(result.Checks, out.Results...)
	if out.OK {
		return true
	}
	result.Status = ResultPreflightFailed
	result.Message = "preflight failed"
	return false
}

func (e Engine) checkGuards(ctx context.Context, p plan, result *Result) bool {
	if e.Guard != nil {
		block, err := e.Guard(ctx, p.action)
		if err != nil {
			result.Status, result.Refused = ResultFailed, true
			result.Message = "guard: " + err.Error()
			return false
		}
		if block.Rule != "" {
			result.Status = ResultBlocked
			result.Message = block.Reason
			result.Guard = block.Rule
			result.GuardEvidence = block.Evidence
			return false
		}
	}
	return true
}

// verifyStopped checks the stopped-state invariants after a clean stop: every
// declared pidfile path and every files_absent glob must no longer exist. With
// StopArtifacts.CleanEnabled set (`clean_after_stop`), a lingering file is deleted
// and only re-flagged if the delete fails, and the clean_on_stop list is deleted
// too; otherwise nothing is deleted and a still-present artifact is warned about.
// Returns one warning per still-present (or unremovable) artifact, for folding
// into the result message.
func (e Engine) verifyStopped() []string {
	warns := e.stoppedArtifactWarnings()
	if !e.StopArtifacts.CleanEnabled {
		return warns
	}
	return append(warns, e.cleanOnStopWarnings()...)
}

func (e Engine) stoppedArtifactWarnings() []string {
	warns := make([]string, 0, len(e.StopArtifacts.PidfilePaths)+len(e.StopArtifacts.Files))
	for _, p := range e.StopArtifacts.PidfilePaths {
		warns = append(warns, e.stoppedPathWarnings(p, false)...)
	}
	for _, g := range e.StopArtifacts.Files {
		warns = append(warns, e.stoppedPathWarnings(g, true)...)
	}
	return warns
}

func (e Engine) stoppedPathWarnings(path string, isGlob bool) []string {
	matches, warns := stoppedPathMatches(path, isGlob)
	for _, match := range matches {
		if e.StopArtifacts.CleanEnabled {
			if err := hostfs.RemoveNoSymlinkAncestors(match, false); err != nil {
				warns = append(warns, fmt.Sprintf("could not remove stale %s: %v", match, err))
			}
			continue
		}
		warns = append(warns, "stale "+match)
	}
	return warns
}

func stoppedPathMatches(path string, isGlob bool) ([]string, []string) {
	if isGlob {
		matches, err := filepath.Glob(path)
		if err != nil {
			return nil, []string{fmt.Sprintf("bad files_absent pattern %q: %v", path, err)}
		}
		return matches, nil
	}
	if _, err := hostfs.StatTarget(path); err == nil {
		return []string{path}, nil
	}
	return nil, nil
}

func (e Engine) cleanOnStopWarnings() []string {
	warns := make([]string, 0, len(e.StopArtifacts.Clean))
	for _, c := range e.StopArtifacts.Clean {
		warns = append(warns, cleanStopPath(c)...)
	}
	return warns
}

func cleanStopPath(path config.CleanPath) []string {
	if path.Recursive {
		if err := hostfs.RemoveNoSymlinkAncestors(path.Path, true); err != nil {
			return []string{fmt.Sprintf("could not clean %s: %v", path.Path, err)}
		}
		return nil
	}
	matches, err := filepath.Glob(path.Path)
	if err != nil {
		return []string{fmt.Sprintf("bad clean_on_stop pattern %q: %v", path.Path, err)}
	}
	if matches == nil {
		if _, err := hostfs.StatTarget(path.Path); err == nil {
			matches = []string{path.Path}
		}
	}
	var warns []string
	for _, match := range matches {
		if err := hostfs.RemoveNoSymlinkAncestors(match, false); err != nil {
			warns = append(warns, fmt.Sprintf("could not clean %s: %v", match, err))
		}
	}
	return warns
}

// nonDelegatedResiduals drops the processes a service declared delegated. They
// belong to the service and stay visible in monitoring, but the init unit keeps
// them alive on purpose across a daemon restart, so they are never a residual of
// a stop and never a reaper target. When no process is delegated, the original
// slice is returned without allocating.
func nonDelegatedResiduals(procs []process.Process) []process.Process {
	for i, proc := range procs {
		if !proc.Delegated {
			continue
		}
		kept := make([]process.Process, 0, len(procs)-1)
		kept = append(kept, procs[:i]...)
		for _, candidate := range procs[i+1:] {
			if !candidate.Delegated {
				kept = append(kept, candidate)
			}
		}
		return kept
	}
	return procs
}

// residualOutcome is the result of one residual-handling pass. found preserves
// whether the initial live discovery saw a non-delegated residual even when the
// reaper cleared it; accepted records the narrow systemd-reactivation exception.
// Keeping these facts together avoids ambiguous parallel return values and lets
// reconciliation reuse the first authoritative discovery.
type residualOutcome struct {
	remaining []process.Process
	found     bool
	accepted  bool
	failed    []process.SignalFailure
	signals   []process.SignalAttempt
}

// clearResiduals discovers residual processes after a stop and applies signal
// escalation, returning one outcome that preserves whether any were initially
// found. accept checks each fresh process set so a replacement appearing during
// cleanup is verified before any further signal or orphan classification.
func (e Engine) clearResiduals(ctx context.Context, tracked []process.Process, accept func([]process.Process) (bool, error)) (residualOutcome, error) {
	if e.Discover == nil {
		return residualOutcome{}, nil
	}
	var discoverErr error
	outcome := residualOutcome{}
	discover := func() []process.Process {
		if discoverErr != nil {
			return nil
		}
		var procs []process.Process
		err := askAgain(ctx, e.Sleep, func() error {
			var err error
			if e.DiscoverTracked != nil {
				procs, err = e.DiscoverTracked(tracked)
			} else {
				procs, err = e.Discover()
			}
			return err
		})
		if err != nil {
			discoverErr = err
			return nil
		}
		// Delegated processes stay tracked: a kept child is told from a surviving
		// daemon only by the generation carried from one round to the next.
		tracked = e.reattributeUnitMembers(procs)
		residuals := nonDelegatedResiduals(tracked)
		outcome.remaining = residuals
		outcome.found = outcome.found || len(residuals) > 0
		if accept != nil && len(residuals) > 0 {
			outcome.accepted, discoverErr = accept(residuals)
			if outcome.accepted || discoverErr != nil {
				return nil
			}
		}
		return residuals
	}
	residuals := discover()
	if discoverErr != nil || outcome.accepted {
		return outcome, discoverErr
	}
	if !outcome.found {
		return outcome, nil
	}
	reaper := e.Reaper
	reaper.Rediscover = discover // re-evaluate identity each round
	reaper.Sleep = e.Sleep
	reaped := reaper.Reap(ctx, residuals, e.KillPolicy)
	outcome.failed, outcome.signals = reaped.Failed, reaped.Attempts
	if discoverErr != nil {
		return outcome, discoverErr
	}
	outcome.remaining = reaped.Remaining
	return outcome, nil
}

func applyLockError(r *Result, err error) {
	if held, ok := errors.AsType[*locks.HeldError](err); ok {
		r.Status = ResultBlocked
		r.Message = held.Error()
		if held.Service != r.Service {
			// The lease is the shared one, held for another member of the group.
			r.Message = "operation group " + held.Service + ": " + r.Message
		}
		if held.Lock.Path != "" {
			r.Locks = []locks.Lock{held.Lock}
		}
		return
	}
	r.Status, r.Refused = ResultFailed, true
	r.Message = "lock: " + err.Error()
}

func activeOnly(in []locks.Lock) []locks.Lock {
	out := slices.DeleteFunc(slices.Clone(in), func(l locks.Lock) bool { return !l.Active() })
	if len(out) == 0 {
		return nil
	}
	return out
}
