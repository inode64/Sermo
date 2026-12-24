package servicemgr

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"time"

	"sermo/internal/execx"
	"sermo/internal/hostfs"
)

// ErrNotFound means the backend positively identified an absent target. A
// transport, permission or server error must never authorize creating one.
var ErrNotFound = errors.New("service target does not exist")

// ErrUnitActivating identifies a positive activating observation during reset.
// It carries no process identity proof and never authorizes success by itself.
var ErrUnitActivating = errors.New("unit is activating")

// cgroupRoot is the unified cgroup v2 mount point.
const (
	cgroupRoot               = "/sys/fs/cgroup"
	openrcExitStatusInactive = 3
	// openRCStartedInactive is rc-service's wording for "running, readiness
	// callback pending" — a started service, not a failed one.
	openRCStartedInactive = "has started, but is inactive"
)

// ServiceStatus is the resolved status of a single service on a backend.
type ServiceStatus struct {
	Service string
	Backend Backend
	Unit    string
	Status  Status
}

// Manager queries and controls services on a specific backend.
//
// Start, Stop and Reload are raw backend actions: they invoke the
// underlying service manager and report whether it succeeded. They do NOT
// implement the safe operation engine (locks, guards, preflight,
// residual-process handling); that wraps these primitives separately.
type Manager interface {
	Status(ctx context.Context, service string) (ServiceStatus, error)
	Start(ctx context.Context, service string) error
	Stop(ctx context.Context, service string) error
	// Reload asks the init system to reload the service's configuration without a
	// full restart (systemd `reload` runs the unit's ExecReload, e.g. `udevadm
	// control --reload` or `nginx -s reload`; OpenRC runs the init script's
	// `reload`). A unit/script with no reload support surfaces as an action error.
	Reload(ctx context.Context, service string) error
	// SupportsReload reports whether the init backend can reload the unit in
	// place. A failed query is returned as an error (systemd); OpenRC reports an
	// unreadable script as unsupported.
	SupportsReload(ctx context.Context, service string) (bool, error)
	// ResetState reconciles the init system's recorded state with reality,
	// clearing a lingering failed/stuck marker so it no longer disagrees with the
	// actual processes (systemd `reset-failed`, OpenRC `zap`). It is idempotent
	// and a no-op when there is nothing to clear.
	ResetState(ctx context.Context, service string) error
}

// StopTimeoutReporter is a Manager whose stop request blocks while the init
// system runs its own stop timeout. The operation engine sizes the deadline of
// an action that stops the service from it.
type StopTimeoutReporter interface {
	// StopTimeout reports the longest the init's stop job may take before its
	// final SIGKILL. ok is false for an unbounded stop or a failed query.
	StopTimeout(ctx context.Context, service string) (time.Duration, bool)
}

// FailureReporter is a Manager that can say why a unit is in its failed
// state. systemd accepts a start and lets the main process die a moment later,
// so the failed state alone hides whether it exited, was killed or timed out.
type FailureReporter interface {
	// FailureCause describes the unit's last failure for an operator, or ""
	// when the init system recorded nothing useful or the query failed.
	FailureCause(ctx context.Context, service string) string
}

// ExternalLifecycle provides the Manager surface shared by live external
// backends (Docker containers, libvirt domains): restart is composed as
// Stop+Start by the operation engine, reload capability is absent, and there
// is no recorded init state to reset. Embed it and implement Reload with a
// backend-specific message.
type ExternalLifecycle struct{}

// SupportsReload reports false; these backends cannot reload in place.
func (ExternalLifecycle) SupportsReload(context.Context, string) (bool, error) {
	return false, nil
}

// ResetState is a no-op; the backend state is live, with no failed marker.
func (ExternalLifecycle) ResetState(context.Context, string) error {
	return nil
}

// Options are the per-service knobs a manager applies to the commands it runs.
type Options struct {
	// AllowDependencies lets a start or stop propagate through the init
	// system's dependency graph. The zero value keeps the operation isolated:
	// Sermo acts on the service it was asked about and nothing else, so
	// restarting one service cannot restart others. Set it for a service that
	// is useless without the units it requires.
	AllowDependencies bool
}

// isolate reports whether verb must be kept from propagating through the
// dependency graph. Both backends ask the same question, so the rule lives here
// rather than being spelled at each argv site.
func (o Options) isolate(verb string) bool {
	return !o.AllowDependencies && isolatedVerb(verb)
}

// NewManager returns a Manager for backend using the real host commands, with
// operations isolated from the dependency graph. Use WithOptions to derive a
// manager for a service that needs its dependencies handled.
func NewManager(backend Backend) (Manager, error) {
	return newManager(backend, execx.CommandRunner{}, Options{})
}

// WithOptions returns m configured with opts. It derives from the given manager
// instead of building a fresh one so the caller's runner survives — the daemon
// and the CLI inject theirs through a single seam, and constructing a new
// manager here would silently discard it and shell out for real. A backend with
// no dependency graph of its own (docker, libvirt) is returned unchanged.
func WithOptions(m Manager, opts Options) Manager {
	switch mgr := m.(type) {
	case systemdManager:
		mgr.opts = opts
		return mgr
	case openrcManager:
		mgr.opts = opts
		return mgr
	default:
		return m
	}
}

func newManager(backend Backend, runner execx.Runner, opts Options) (Manager, error) {
	switch backend {
	case BackendSystemd:
		return systemdManager{runner: runner, opts: opts}, nil
	case BackendOpenRC:
		return openrcManager{runner: runner, readFile: hostfs.ReadFile, opts: opts}, nil
	default:
		return nil, fmt.Errorf("no service manager for backend %q", backend)
	}
}

// MainPIDContext returns the backend's main process ID for a unit, 0 when it
// names none. systemd exposes it via `systemctl show -p MainPID`; OpenRC has no
// uniform equivalent (pidfile or process selectors cover OpenRC). The error
// reports a query that did not answer, which says nothing about the unit's
// processes.
func MainPIDContext(ctx context.Context, runner execx.Runner, backend Backend, unit string) (int, error) {
	if backend != BackendSystemd {
		return 0, nil
	}
	runner = execx.RunnerOrDefault(runner)
	res, err := runSystemctlShow(ctx, runner, defaultDetectTimeout, systemctlPropertyMainPID, unit)
	if err != nil {
		return 0, err
	}
	// An answer that is no PID names no main process, as MainPID=0 does.
	if pid, perr := strconv.Atoi(strings.TrimSpace(res.Stdout)); perr == nil && pid > 0 {
		return pid, nil
	}
	return 0, nil
}

// CgroupPIDsContext returns every PID in a unit's control group, none for a unit
// without one (stopped, OpenRC). systemd exposes the cgroup path via `systemctl
// show -p ControlGroup`, and all processes in it belong to the service — more
// complete than MainPID alone. The error reports a query or cgroup.procs read
// that failed. readFile defaults to hostfs.ReadFile.
func CgroupPIDsContext(ctx context.Context, runner execx.Runner, readFile func(string) ([]byte, error), backend Backend, unit string) ([]int, error) {
	if backend != BackendSystemd {
		return nil, nil
	}
	runner = execx.RunnerOrDefault(runner)
	if readFile == nil {
		readFile = hostfs.ReadFile
	}
	res, err := runSystemctlShow(ctx, runner, defaultDetectTimeout, systemctlPropertyCGroup, unit)
	if err != nil {
		return nil, err
	}
	path, ok := cgroupProcsPath(strings.TrimSpace(res.Stdout))
	if !ok {
		return nil, nil
	}

	data, err := readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		// The unit stopped after the query and systemd removed its cgroup.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s cgroup processes: %w", unit, err)
	}
	return parseCgroupProcs(data), nil
}

func parseCgroupProcs(data []byte) []int {
	var pids []int
	for line := range strings.SplitSeq(string(data), serviceOutputLineSeparator) {
		if pid, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

// BackendPIDsFuncWithRunner returns a unit's backend PID query, the source of
// process.Discoverer.BackendPIDs: the MainPID first, then the complete cgroup
// process set, deduplicated. Keeping MainPID first preserves systemd's
// authoritative principal process for read-only lifecycle observations while
// the remaining cgroup members still provide complete service metrics. The
// error reports a systemd query that did not answer, PID 1 being busy after a
// daemon-reload for example: the PIDs are then incomplete, and a caller that
// reads an empty answer as "no process" must not. The command and file readers
// are injectable for tests and for callers that already carry an execx runner.
func BackendPIDsFuncWithRunner(ctx context.Context, backend Backend, unit string, runner execx.Runner, readFile func(string) ([]byte, error)) func() ([]int, error) {
	if backend == BackendOpenRC {
		pids := openRCBackendPIDs(unit, readFile)
		return func() ([]int, error) { return pids(), nil }
	}
	return func() ([]int, error) {
		seen := map[int]bool{}
		var pids []int
		add := func(pid int) {
			if pid > 0 && !seen[pid] {
				seen[pid] = true
				pids = append(pids, pid)
			}
		}
		mainPID, mainErr := MainPIDContext(ctx, runner, backend, unit)
		add(mainPID)
		cgroup, cgroupErr := CgroupPIDsContext(ctx, runner, readFile, backend, unit)
		for _, pid := range cgroup {
			add(pid)
		}
		// One error is enough to explain an incomplete answer; both queries
		// usually fail the same way.
		if mainErr != nil {
			return pids, mainErr
		}
		return pids, cgroupErr
	}
}

// systemdManager queries services through systemctl.
type systemdManager struct {
	runner execx.Runner
	opts   Options
}

func (m systemdManager) Status(ctx context.Context, service string) (ServiceStatus, error) {
	unit := systemdUnit(service)
	// `systemctl is-active` exits non-zero when the unit is not active but still
	// prints the state, so a non-zero exit is not a failure to query.
	result, err := m.runner.Run(ctx, cmdSystemctl, systemctlCmdIsActive, commandArgTerminator, unit)
	state := strings.TrimSpace(result.Stdout)
	if state == "" && result.ExitCode < 0 {
		return ServiceStatus{}, fmt.Errorf("query systemd status for %s: %s", unit, execx.OperatorFailure(err, result, execx.NoTimeout))
	}
	status := systemdStatus(state)
	// `is-active` answers "inactive" for a unit systemd has never heard of,
	// which is indistinguishable from a unit that exists and is stopped. Left
	// alone, a misspelled or absent unit reports a permanent, unactionable
	// failure that looks exactly like a real outage. Confirm the unit is
	// actually loaded before believing an inactive reading; OpenRC already
	// reports an unknown service as StatusUnknown, so this also aligns the two
	// backends. Only inactive readings pay for the extra query.
	if status == StatusInactive && m.unitNotFound(ctx, unit) {
		status = StatusUnknown
	}
	return ServiceStatus{
		Service: service,
		Backend: BackendSystemd,
		Unit:    unit,
		Status:  status,
	}, nil
}

// unitNotFound reports whether systemd cannot find unit at all. A query that
// fails to run answers false: an unreadable LoadState is not evidence the unit
// is missing, and keeping the inactive reading preserves the previous behavior.
func (m systemdManager) unitNotFound(ctx context.Context, unit string) bool {
	result, _ := runSystemctlShow(ctx, m.runner, 0, systemctlPropertyLoadState, unit)
	return strings.TrimSpace(result.Stdout) == systemdLoadStateNotFound
}

func (m systemdManager) Start(ctx context.Context, service string) error {
	m.loadChangedUnitFile(ctx, service)
	return m.action(ctx, actionStart, service)
}

func (m systemdManager) Stop(ctx context.Context, service string) error {
	return m.action(ctx, actionStop, service)
}

func (m systemdManager) Reload(ctx context.Context, service string) error {
	m.loadChangedUnitFile(ctx, service)
	return m.action(ctx, actionReload, service)
}

// loadChangedUnitFile runs `systemctl daemon-reload` when systemd reports that
// the unit file or its drop-ins changed on disk since it loaded them. A package
// upgrade replaces the unit without telling systemd, and the start or reload
// that follows would otherwise run the definition systemd still holds.
// The stop half of a restart keeps the loaded definition, the one that started
// the running process. A failed query or daemon-reload leaves that previous
// behavior and is not an error: it must not keep a service the operation has
// just stopped from starting again.
func (m systemdManager) loadChangedUnitFile(ctx context.Context, service string) {
	result, err := runSystemctlShow(ctx, m.runner, defaultDetectTimeout, systemctlPropertyNeedDaemonReload, systemdUnit(service))
	if err != nil || !strings.EqualFold(strings.TrimSpace(result.Stdout), systemdValueYes) {
		return
	}
	_, _ = m.runner.Run(ctx, cmdSystemctl, systemctlCmdDaemonReload)
}

func (m systemdManager) ResetState(ctx context.Context, service string) error {
	unit := systemdUnit(service)
	result, err := runSystemctlShow(ctx, m.runner, defaultDetectTimeout, systemctlPropertyActiveState, unit)
	if err != nil || result.ExitCode != 0 {
		failure := execx.OperatorFailure(err, result, defaultDetectTimeout)
		if errors.Is(err, context.DeadlineExceeded) {
			// Lets the operation engine tell a query systemd never answered,
			// which it repeats, from every other reset failure.
			return fmt.Errorf("query state before resetting %s: %s: %w", unit, failure, context.DeadlineExceeded)
		}
		return fmt.Errorf("query state before resetting %s: %s", unit, failure)
	}
	state := strings.TrimSpace(result.Stdout)
	if state == systemdStateActivating {
		return fmt.Errorf("cannot reset %s: %w", unit, ErrUnitActivating)
	}
	status := systemdStatus(state)
	if status == StatusUnknown {
		return fmt.Errorf("cannot reset %s with indeterminate active state %q", unit, strings.TrimSpace(result.Stdout))
	}
	// systemd can unload a cleanly stopped unit immediately. reset-failed then
	// fails with "Unit not loaded", although there is no failed state to clear.
	// The operation engine still verifies process absence and the final status.
	if status == StatusInactive {
		return nil
	}
	return m.action(ctx, actionResetFailed, service)
}

// StopTimeout reads the unit's TimeoutStopUSec, which a synchronous
// `systemctl stop` can wait out before systemd's final SIGKILL.
func (m systemdManager) StopTimeout(ctx context.Context, service string) (time.Duration, bool) {
	result, err := runSystemctlShow(ctx, m.runner, defaultDetectTimeout, systemctlPropertyTimeoutStop, systemdUnit(service))
	if err != nil || result.ExitCode != 0 {
		return 0, false
	}
	return parseSystemdTimespan(result.Stdout)
}

// FailureCause reads how the unit's main process ended (ExecMainCode is a
// waitid code: exited, killed or dumped core) and systemd's Result, and
// points at the journal, which holds the process's own explanation.
func (m systemdManager) FailureCause(ctx context.Context, service string) string {
	unit := systemdUnit(service)
	// Without --value: several properties come back as KEY=VALUE lines.
	result, err := execx.Run(ctx, m.runner, defaultDetectTimeout, cmdSystemctl, systemctlCmdShow, systemctlFlagProperty, systemctlPropertiesFailure, commandArgTerminator, unit)
	if err != nil || result.ExitCode != 0 {
		return ""
	}
	props := map[string]string{}
	for line := range strings.Lines(result.Stdout) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[key] = value
		}
	}
	status := props[systemctlPropertyExecMainStatus]
	var cause string
	switch props[systemctlPropertyExecMainCode] {
	case systemdExitedCode:
		cause = "main process exited with status " + status
	case systemdKilledCode:
		cause = "main process was killed by signal " + status
	case systemdDumpedCode:
		cause = "main process dumped core on signal " + status
	}
	if outcome := props[systemctlPropertyResult]; outcome != "" && outcome != systemdResultSuccess {
		cause = strings.TrimPrefix(cause+", systemd result "+outcome, ", ")
	}
	if cause == "" {
		return ""
	}
	return cause + "; journalctl -u " + unit + " has its output"
}

// SupportsReload queries systemd's CanReload property, which is true exactly when
// the unit defines an ExecReload (so `systemctl reload` is applicable). A query
// that failed without printing the property (no D-Bus, systemctl exiting 1) is
// an error, not "no reload": a reload would otherwise fall back or be refused on
// evidence nobody read.
func (m systemdManager) SupportsReload(ctx context.Context, service string) (bool, error) {
	unit := systemdUnit(service)
	result, err := runSystemctlShow(ctx, m.runner, 0, systemctlPropertyCanReload, unit)
	if (err != nil || result.ExitCode != execx.ExitCodeSuccess) && strings.TrimSpace(result.Stdout) == "" {
		return false, fmt.Errorf("query CanReload for %s: %s", unit, execx.OperatorFailure(err, result, execx.NoTimeout))
	}
	return strings.EqualFold(strings.TrimSpace(result.Stdout), systemdValueYes), nil
}

func (m systemdManager) action(ctx context.Context, verb, service string) error {
	unit := systemdUnit(service)
	args := []string{verb}
	if m.opts.isolate(verb) {
		args = append(args, systemctlFlagIsolateJob)
	}
	args = append(args, commandArgTerminator, unit)
	result, err := m.runner.Run(ctx, cmdSystemctl, args...)
	if err != nil {
		return actionError(fmt.Sprintf("%s %s %s", cmdSystemctl, verb, unit), result, err)
	}
	return nil
}

// isolatedVerb reports whether a verb moves the unit between states, which is
// the only case the init system propagates through the dependency graph.
// Querying, reloading and clearing failed state never do.
func isolatedVerb(verb string) bool {
	switch verb {
	case actionStart, actionStop:
		return true
	default:
		return false
	}
}

// openrcManager queries services through rc-service.
type openrcManager struct {
	runner   execx.Runner
	readFile func(string) ([]byte, error)
	opts     Options
}

func (m openrcManager) Status(ctx context.Context, service string) (ServiceStatus, error) {
	// `rc-service SERVICE status` exits non-zero when stopped/crashed but reports
	// the state on stdout, so a non-zero exit is not a failure to query.
	// A negative exit is a run that never finished: whatever it printed proves
	// nothing, and a status() that dumps a firewall can be cut off mid-output.
	if !ValidOpenRCUnit(service) {
		return ServiceStatus{}, invalidOpenRCUnit(service)
	}
	result, err := m.runner.Run(ctx, cmdRcService, service, actionStatus)
	if result.ExitCode < 0 {
		return ServiceStatus{}, fmt.Errorf("query openrc status for %s: %s", service, execx.OperatorFailure(err, result, execx.NoTimeout))
	}
	status := openrcStatus(result)
	if status == StatusUnknown {
		if fallback, ok := m.rcStatus(ctx, service); ok {
			status = fallback
		}
	}
	return ServiceStatus{
		Service: service,
		Backend: BackendOpenRC,
		Unit:    service,
		Status:  status,
	}, nil
}

func (m openrcManager) rcStatus(ctx context.Context, service string) (Status, bool) {
	result, _ := m.runner.Run(ctx, cmdRcStatus, openRCFlagAllShort)
	if strings.TrimSpace(result.Stdout) == "" {
		return StatusUnknown, false
	}
	return openrcStatusLine(result.Stdout, service)
}

func (m openrcManager) Start(ctx context.Context, service string) error {
	return m.action(ctx, actionStart, service)
}

func (m openrcManager) Stop(ctx context.Context, service string) error {
	return m.action(ctx, actionStop, service)
}

func (m openrcManager) Reload(ctx context.Context, service string) error {
	return m.action(ctx, actionReload, service)
}

func (m openrcManager) ResetState(ctx context.Context, service string) error {
	return m.action(ctx, actionZap, service)
}

// openrcReloadDef matches an OpenRC init script that defines a reload command:
// a `reload()` function, `reload` listed in extra_(started_)commands, or a
// `description_reload=` line (the documented ways an init script exposes reload).
// Every alternative is anchored at the start of a line (after leading blanks) so
// it cannot match a comment (`# ...`), and the `reload` token in the command list
// is bounded by a quote/space so `forcereload` is not a false positive — a false
// positive is worse than a false negative here, because the `when: auto` path
// then runs the init reload (which fails) instead of the native one.
var openrcReloadDef = regexp.MustCompile(`(?m)` +
	`^[[:space:]]*reload[[:space:]]*\(\)` + // reload() / reload ()
	`|^[[:space:]]*extra_(started_)?commands=.*["[:space:]]reload(["[:space:]]|$)` + // reload as a listed command
	`|^[[:space:]]*description_reload=`) // documented reload description

// SupportsReload reports whether the OpenRC init script for the service defines a
// reload command. The script lives at /etc/init.d/<service>; an unreadable script
// reports false (best-effort) so the caller falls back to its native reload.
func (m openrcManager) SupportsReload(_ context.Context, service string) (bool, error) {
	path, ok := openRCUnitPath(openRCInitDir, service)
	if !ok {
		return false, invalidOpenRCUnit(service)
	}
	read := m.readFile
	if read == nil {
		read = hostfs.ReadFile
	}
	data, err := read(path)
	if err != nil {
		return false, nil //nolint:nilerr // unreadable scripts mean reload support is unknown; callers fall back safely
	}
	return openrcReloadDef.Match(data), nil
}

func (m openrcManager) action(ctx context.Context, verb, service string) error {
	// Every caller passes through here, also_service units included, which
	// reach the manager without the resolver.
	if !ValidOpenRCUnit(service) {
		return invalidOpenRCUnit(service)
	}
	// rc-service takes its options before the service name.
	var args []string
	if m.opts.isolate(verb) {
		args = append(args, openRCFlagNoDeps)
	}
	args = append(args, service, verb)
	result, err := m.runner.Run(ctx, cmdRcService, args...)
	if err != nil {
		// OpenRC holds a service that used mark_service_inactive in `inactive`
		// until its readiness callback promotes it, and rc-service start exits
		// non-zero with this warning while that is pending. The daemon IS
		// running — openvpn brings its tunnel up seconds later — so this is a
		// successful submission; the engine's settle-aware status verification
		// owns convergence, and a service that never settles still fails there.
		if strings.Contains(result.Stdout+result.Stderr, openRCStartedInactive) {
			return nil
		}
		return actionError(fmt.Sprintf("%s %s %s", cmdRcService, service, verb), result, err)
	}
	return nil
}

// actionError builds an error for a failed backend action, preferring the
// command's stderr/stdout for a useful message and falling back to the raw
// runner error (which carries the exit code).
func actionError(command string, result execx.Result, err error) error {
	if result.ExitCode == execx.ExitCodeRunFailure {
		return fmt.Errorf("%s: %s", command, execx.OperatorFailure(err, result, execx.NoTimeout))
	}
	if msg := strings.TrimSpace(result.Stderr); msg != "" {
		return fmt.Errorf("%s: %s", command, msg)
	}
	if msg := strings.TrimSpace(result.Stdout); msg != "" {
		return fmt.Errorf("%s: %s", command, msg)
	}
	msg := execx.OperatorFailureOr(err, result, execx.NoTimeout, err.Error())
	return fmt.Errorf("%s: %s", command, msg)
}

// IsSystemdActivationUnit reports unit types that can start a service on demand.
// Their listeners must be stopped before the primary service to avoid racing
// socket traffic, timer expiry or path changes during a deliberate stop.
func IsSystemdActivationUnit(unit string) bool {
	return strings.HasSuffix(unit, systemdSocketSuffix) ||
		strings.HasSuffix(unit, systemdTimerSuffix) || strings.HasSuffix(unit, systemdPathSuffix)
}

// systemdUnitSuffixes are the unit types systemd recognizes; a service name that
// already carries one of these is used verbatim.
var systemdUnitSuffixes = []string{
	systemdServiceSuffix,
	systemdSocketSuffix,
	systemdTargetSuffix,
	systemdMountSuffix,
	systemdAutomountSuffix,
	systemdSwapSuffix,
	systemdPathSuffix,
	systemdTimerSuffix,
	systemdSliceSuffix,
	systemdScopeSuffix,
	systemdDeviceSuffix,
}

// systemdUnit normalizes a service name to a systemd unit, appending `.service`
// when the name has no unit suffix (nginx -> nginx.service).
func systemdUnit(service string) string {
	for _, suffix := range systemdUnitSuffixes {
		if strings.HasSuffix(service, suffix) {
			return service
		}
	}
	return service + systemdServiceSuffix
}

// NormalizeUnit normalizes a backend-specific service name to its init unit.
func NormalizeUnit(backend Backend, service string) string {
	if backend == BackendSystemd {
		return systemdUnit(service)
	}
	return service
}

func systemdStatus(state string) Status {
	switch state {
	case string(StatusActive):
		return StatusActive
	case string(StatusFailed):
		return StatusFailed
	case string(StatusInactive):
		return StatusInactive
	default:
		// Activating, deactivating, reloading, unknown and empty states are
		// transitional or indeterminate, never a stable inactive state.
		return StatusUnknown
	}
}

func openrcStatus(result execx.Result) Status {
	if status := openrcStateTextStatus(openRCStatusReport(result.Stdout)); status != StatusUnknown {
		return status
	}
	switch result.ExitCode {
	case 0:
		return StatusActive
	case openrcExitStatusInactive:
		return StatusInactive
	default:
		return StatusUnknown
	}
}

// openRCStatusReport keeps OpenRC's own ` * status: ...` lines. An init script may
// override status() with a report of its own, and a word such as "stopped" in a
// firewall rule or a log line says nothing about the service.
func openRCStatusReport(out string) string {
	var report strings.Builder
	for line := range strings.SplitSeq(out, serviceOutputLineSeparator) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), openRCStatusLinePrefix); ok {
			report.WriteString(rest)
			report.WriteString(serviceOutputLineSeparator)
		}
	}
	return report.String()
}

func openrcStatusLine(out, service string) (Status, bool) {
	for line := range strings.SplitSeq(out, serviceOutputLineSeparator) {
		beforeState, _, _ := strings.Cut(line, "[")
		if strings.TrimSpace(beforeState) != service {
			continue
		}
		if status, ok := openRCLineStatus(line); ok {
			return status, true
		}
	}
	return StatusUnknown, false
}

// openRCLineStatus classifies only the bracketed rc-status state. Service names
// and descriptions may contain state words and must never affect the result.
func openRCLineStatus(line string) (Status, bool) {
	_, state, found := strings.Cut(line, "[")
	if !found {
		return StatusUnknown, false
	}
	state, _, found = strings.Cut(state, "]")
	if !found {
		return StatusUnknown, false
	}
	return openrcStateTextStatus(state), true
}

// openrcStateTextStatus maps OpenRC state words to a Status. OpenRC `inactive`
// is a started service whose readiness callback is still pending (see
// openRCStartedInactive), not a stopped one, so it is transitional and reports
// unknown. Mapping it to inactive would let start reconciliation treat the live
// daemon as a survivor of a stable stop and apply stop_policy to it.
func openrcStateTextStatus(text string) Status {
	state := strings.ToLower(strings.TrimSpace(text))
	switch {
	case strings.Contains(state, openRCStateCrashed):
		return StatusFailed
	case strings.Contains(state, openRCStateInactive):
		return StatusUnknown
	case strings.Contains(state, openRCStateStopped),
		strings.Contains(state, openRCStateNotStarted):
		return StatusInactive
	case strings.Contains(state, openRCStateStarted):
		return StatusActive
	default:
		return StatusUnknown
	}
}
