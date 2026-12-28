package operation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/hostfs"
	"sermo/internal/locks"
	"sermo/internal/output"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
)

const (
	defaultLockTTL = 5 * time.Minute
	// lockTTLMargin keeps the operation lock alive past the operation it guards,
	// covering the time between the engine's operation timeout firing and the
	// deferred lock release running.
	lockTTLMargin = time.Minute

	reloadCommandPath             = config.SectionReload + "." + config.ReloadKeyCommand
	reloadCommandLabel            = config.SectionReload + " " + config.ReloadKeyCommand
	reloadSignalPath              = config.SectionReload + "." + config.ReloadKeySignal
	reloadSupportLabel            = config.SectionReload + " support"
	runtimeDiscoveryWarningPrefix = "runtime discovery"
	selectorWarningPrefix         = "selector config"
)

// Config wires the real components an Engine needs for a resolved service.
type Config struct {
	Service string
	Unit    string
	Backend string
	Tree    map[string]any // resolved service config; New derives its lifecycle
	//                        and the stop_policy invariants from it

	Manager     servicemgr.Manager
	Locker      *locks.OperationLocker
	Scanner     locks.Scanner
	Discoverer  process.Discoverer
	ResolveUser process.UserResolver
	CheckDeps   checks.Deps // Runner/HTTPClient/DefaultTimeout; Status is filled in
	// MetricSample supplies fresh metric readings for preflight/verification/guard
	// evaluation when CheckDeps.Metrics is unset. Optional.
	MetricSample func(context.Context) checks.MetricReader
	// Changed reports whether a watched library/config path differs from its
	// acknowledged baseline for `changed:` guard conditions. Optional.
	Changed func(string) (bool, error)
	// SessionVerifier refreshes and verifies an interactive session immediately
	// before a manual close. It is nil unless the resolved service is SSH.
	SessionVerifier  func(context.Context, SessionTarget) (SessionBoundary, error)
	SessionSignaler  process.Signaler
	Sleep            func(time.Duration)
	OperationTimeout time.Duration
	Emit             func(Result)
}

// UnitProcessOwnership returns unit's process.Discoverer.ProcessOwnership
// probe: the kernel cgroup verdict of each process against the unit's own
// service group.
func UnitProcessOwnership(unit string) func(process.Identity) (foreign, known bool) {
	return func(id process.Identity) (bool, bool) { return servicemgr.CgroupOwnership(id.Cgroup, unit) }
}

// UnitCgroupMember returns unit's process.KillPolicy.Member probe: positive
// kernel evidence that a residual sits in the unit's own service group.
func UnitCgroupMember(unit string) func(process.Process) bool {
	return func(p process.Process) bool { return servicemgr.CgroupOwnedBy(p.Cgroup, unit) }
}

// New builds an Engine from real components, deriving preflight/verification/guard
// closures, residual discovery, the kill policy and the reaper from the resolved
// config tree.
func New(c Config) Engine {
	// A libvirt or Docker target is not an init unit name: every host process
	// would read as another unit's.
	if c.Discoverer.ProcessOwnership == nil && servicemgr.Backend(c.Backend).HasUnitCgroups() {
		c.Discoverer.ProcessOwnership = UnitProcessOwnership(c.Unit)
	}
	// Leave sleep nil when unset so process.Wait uses its cancellable timer in
	// production (no goroutine leak on a cancelled stop); tests inject a fake.
	sleep := c.Sleep

	deps := c.CheckDeps
	deps.Service = c.Service
	if deps.Status == nil {
		unit := c.Unit
		mgr := c.Manager
		deps.Status = func(ctx context.Context) (servicemgr.Status, error) {
			st, err := mgr.Status(ctx, unit)
			if err != nil {
				return "", fmt.Errorf("status %s: %w", unit, err)
			}
			return st.Status, nil
		}
	}
	if deps.ProcessesAny == nil {
		deps.ProcessesAny = c.Discoverer.ObserveAnyState
	}

	tree := c.Tree
	// Derive the lifecycle and stop_policy invariants from the resolved tree here,
	// consistent with how the kill policy/selectors below are parsed — callers
	// pass only the Tree, not parallel pre-parsed forms.
	lifecycle := config.ResolveServiceLifecycle(tree, c.Backend)
	stopArtifacts := config.StopInvariants(tree)
	killPolicy, stopPolicyWarnings := process.ParseStopPolicy(tree)
	selectors, selectorWarnings := process.ParseSelectors(tree)
	reloadSpec, reloadErr := config.ParseReload(tree)
	killPolicy = process.EnableAutomaticReaping(killPolicy, selectors)
	c.Discoverer.KeepChildren = killPolicy.KeepChildren
	// Only native init units have a service cgroup a residual can be proven to
	// belong to.
	if servicemgr.Backend(c.Backend).HasUnitCgroups() {
		killPolicy.Member = UnitCgroupMember(c.Unit)
	}
	group := cfgval.String(c.Tree[config.ServiceKeyOperationGroup])
	groupErr := config.ValidateOperationGroup(c.Tree)
	configErr := cmp.Or(
		warningError(process.SectionStopPolicy, stopPolicyWarnings),
		warningError(selectorWarningPrefix, selectorWarnings),
		reloadErr,
		groupErr,
	)

	// This closure is the Engine's residual discovery and the reaper's
	// Rediscover: it runs after a stop and between every SIGTERM/SIGKILL round.
	// It must read live /proc, never a shared monitoring snapshot — acting on a
	// stale process table would escalate SIGKILL against PIDs that already exited
	// (and may have been reused), defeating the reaper's per-round identity
	// re-check (docs/safety.md "Stop and signal escalation"). So invalidate the
	// cache first when the reader is a CachingReader.
	observeTracked := func(previous []process.Process) (process.Observation, error) {
		observation, err := c.Discoverer.ObserveTracked(selectors, previous)
		if err != nil {
			return observation, fmt.Errorf("%s: %w", runtimeDiscoveryWarningPrefix, err)
		}
		return observation, nil
	}
	discoverTracked := func(previous []process.Process) ([]process.Process, error) {
		observation, err := observeTracked(previous)
		return observation.Processes, err
	}

	resolveUser := c.ResolveUser
	if resolveUser == nil {
		resolveUser = c.Discoverer.ResolveUser
	}
	reaper := process.Reaper{
		Signaler:    process.OSSignaler{},
		ResolveUser: resolveUser,
		Sleep:       sleep,
	}

	operationTimeout := resolveTimeout(c.OperationTimeout, killPolicy)
	// The operation lock must outlive the operation it guards. A long
	// graceful stop can run past a fixed default and expire the lock
	// mid-flight, letting a second operation run concurrently on the same
	// service (whose SIGKILL could then hit the freshly restarted PID).
	// Derive the TTL from the effective operation timeout — which already
	// accounts for stop_policy escalation — plus a margin.
	ttl := max(operationTimeout+lockTTLMargin, defaultLockTTL)

	guard := guardClosure(tree, deps, c.MetricSample, c.Changed)
	return Engine{
		Service:       c.Service,
		Unit:          c.Unit,
		Backend:       c.Backend,
		Lifecycle:     lifecycle,
		StopArtifacts: stopArtifacts,
		ConfigError:   configErr,
		Manager:       c.Manager,
		AcquireLock: func(t time.Duration) (func() error, error) {
			release, err := c.Locker.AcquireWithGroup(c.Service, group, t)
			if err != nil {
				return nil, fmt.Errorf("acquire operation lock for %s: %w", c.Service, err)
			}
			return release, nil
		},
		LockTTL: ttl,
		NamedLocks: func() ([]locks.Lock, error) {
			report, err := c.Scanner.Scan(c.Service)
			if err != nil {
				return nil, fmt.Errorf("scan locks for %s: %w", c.Service, err)
			}
			// Unreadable or malformed lock state is not evidence that no lock
			// is held, even though new payloads are published atomically.
			return report.Locks, warningError("runtime locks", report.Warnings)
		},
		Guard: func(ctx context.Context, action string) (rules.GuardBlock, error) {
			// Monitoring may have cached absence before an external job started.
			// An operation must evaluate its guards against a fresh observation.
			if cached, ok := c.Discoverer.Reader.(*process.CachingReader); ok {
				cached.Invalidate()
			}
			return guard(ctx, action)
		},
		SessionVerifier:     c.SessionVerifier,
		SessionSignaler:     c.SessionSignaler,
		Preflight:           sectionRunner(tree, deps, c.MetricSample),
		Postflight:          verifyRunner(tree, deps, c.MetricSample),
		verifyReloaded:      upgradeVerifier(tree, deps.StaleLibraries, c.Discoverer, selectors),
		ReloadFunc:          reloadClosure(reloadSpec, tree, deps, c.Manager, c.Backend, c.Unit, c.Discoverer, selectors),
		ResumeFunc:          optionalVerb(c.Manager, c.Unit, resumeManager.Resume),
		PauseFunc:           optionalVerb(c.Manager, c.Unit, pauseManager.Pause),
		RepairStalePIDFiles: repairStalePIDFiles(c.Manager, c.Unit, selectors, c.Discoverer.Reader, runtimeDirectory),
		ObserveProcesses:    func() (process.Observation, error) { return c.Discoverer.Observe(selectors) },
		ObserveTracked:      observeTracked,
		Discover:            func() ([]process.Process, error) { return discoverTracked(nil) },
		DiscoverTracked:     discoverTracked,
		Reaper:              reaper,
		KillPolicy:          killPolicy,
		Sleep:               sleep,
		OperationTimeout:    operationTimeout,
		Emit:                c.Emit,
	}
}

type pauseManager interface {
	Pause(ctx context.Context, service string) error
}

type resumeManager interface {
	Resume(ctx context.Context, service string) error
}

// optionalVerb binds a backend verb only some managers implement (pause,
// resume) to unit. It returns nil when mgr lacks the verb, which the engine
// reports as unsupported by the backend.
func optionalVerb[T any](mgr servicemgr.Manager, unit string, verb func(T, context.Context, string) error) func(context.Context) error {
	m, ok := mgr.(T)
	if !ok {
		return nil
	}
	return func(ctx context.Context) error {
		return verb(m, ctx, unit)
	}
}

// reloadClosure builds the engine's reload step. With no native reload declared
// it asks the backend to reload in place (systemctl reload <unit> /
// rc-service <svc> reload). A `reload:` block adds a native reload — a signal to
// the main process or a command — that either overrides the backend reload
// (`when: always`) or stands in for it only when the init backend cannot reload
// the unit itself (`when: auto`, the default).
func reloadClosure(spec config.ReloadSpec, tree map[string]any, deps checks.Deps, mgr servicemgr.Manager, backend, unit string, discoverer process.Discoverer, selectors []process.Selector) func(context.Context) error {
	backendReload := func(ctx context.Context) error { return mgr.Reload(ctx, unit) }
	initReload := func(ctx context.Context) error {
		ok, err := backendReloadSupported(ctx, mgr, unit)
		if err != nil {
			return err
		}
		if !ok {
			return UnsupportedReloadError(unit)
		}
		return backendReload(ctx)
	}

	if !spec.Configured {
		return initReload
	}
	native := nativeReloadFunc(spec, deps, backend, unit, tree, discoverer, selectors)
	if spec.Always {
		return native
	}
	// `when: auto` — prefer the backend reload, fall back to the native reload only
	// when the unit/script exposes no reload of its own.
	return func(ctx context.Context) error {
		ok, err := backendReloadSupported(ctx, mgr, unit)
		if err != nil {
			return err
		}
		if ok {
			return backendReload(ctx)
		}
		return native(ctx)
	}
}

func backendReloadSupported(ctx context.Context, mgr servicemgr.Manager, unit string) (bool, error) {
	supported, err := mgr.SupportsReload(ctx, unit)
	if err != nil {
		return false, fmt.Errorf("%s: %w", reloadSupportLabel, err)
	}
	return supported, nil
}

// UnsupportedReloadError reports a reload action rejected before execution
// because neither the init backend nor a native fallback can reload the unit.
func UnsupportedReloadError(unit string) error {
	return fmt.Errorf("service %s does not support reload: init backend reports no reload and no %s or %s is configured", unit, reloadCommandPath, reloadSignalPath)
}

// ReloadSupported reports whether the resolved service can perform a reload
// action without waiting for the operation to fail at execution time.
func ReloadSupported(ctx context.Context, tree map[string]any, mgr servicemgr.Manager, unit string) (bool, error) {
	spec, err := config.ParseReload(tree)
	if err != nil {
		return false, fmt.Errorf("parse reload support: %w", err)
	}
	if spec.Configured {
		return true, nil
	}
	if mgr == nil {
		return false, errors.New("reload support unavailable: no service manager")
	}
	if unit == "" {
		return false, errors.New("reload support unavailable: empty unit")
	}
	supported, err := mgr.SupportsReload(ctx, unit)
	if err != nil {
		return false, fmt.Errorf("reload support for %s: %w", unit, err)
	}
	return supported, nil
}

// nativeReloadFunc turns a ReloadSpec into the closure that performs the reload:
// running its command, or sending its signal to the service's main process.
func nativeReloadFunc(spec config.ReloadSpec, deps checks.Deps, backend, unit string, tree map[string]any, discoverer process.Discoverer, selectors []process.Selector) func(context.Context) error {
	if spec.HasSignal {
		pidfiles := cfgval.StringList(tree[process.ServiceKeyPidfile])
		return nativeSignalReloadFunc(spec.Signal, deps.Runner, backend, unit, pidfiles, discoverer, selectors, process.OSSignaler{})
	}
	return nativeCommandReloadFunc(spec.Command, deps.Runner)
}

func nativeSignalReloadFunc(signal syscall.Signal, runner execx.Runner, backend, unit string, pidfiles []string, discoverer process.Discoverer, selectors []process.Selector, signaler process.Signaler) func(context.Context) error {
	return func(ctx context.Context) error {
		pidfile := reloadPidfile(pidfiles, discoverer, selectors)
		pid, source, err := reloadPID(ctx, runner, backend, unit, pidfile)
		if err != nil {
			return err
		}
		target, err := verifyReloadPID(pid, source, pidfile, unit, discoverer, selectors)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return reloadContextError(err)
		}
		if err := signaler.SignalProcess(ctx, target, signal); err != nil {
			return fmt.Errorf("deliver signal: %w", err)
		}
		return nil
	}
}

func verifyReloadPID(pid int, source reloadPIDSource, pidfile, unit string, discoverer process.Discoverer, selectors []process.Selector) (process.Process, error) {
	if source == reloadPIDPidfile || (source == reloadPIDMain && hasCommandMatchSelector(selectors)) {
		target, ok := discoverer.StrictMatchPID(pid, selectors)
		if !ok {
			return process.Process{}, fmt.Errorf("reload: pid %d from %s (pidfile %q) does not match any process selector with exact exe and user", pid, source, pidfile)
		}
		return target, nil
	}
	reader := discoverer.Reader
	if reader == nil {
		reader = process.OSReader{}
	}
	id, ok := reader.Identity(pid)
	if !ok {
		return process.Process{}, fmt.Errorf("reload: cannot verify pid %d", pid)
	}
	// Without an exact selector the kernel is the only witness that MainPID
	// still names the unit's daemon: a PID recycled between the systemctl
	// query and this read sits outside the unit's control group.
	if !servicemgr.CgroupOwnedBy(id.Cgroup, unit) {
		return process.Process{}, fmt.Errorf("reload: pid %d from %s is not in %s's control group (pid reused?)", pid, source, unit)
	}
	return process.Process{PID: pid, StartTicks: id.StartTicks, Exe: id.Exe, ExeOK: id.ExeOK, UID: id.UID}, nil
}

func nativeCommandReloadFunc(argv []string, runner execx.Runner) func(context.Context) error {
	runner = execx.RunnerOrDefault(runner)
	return func(ctx context.Context) error {
		res, err := runner.Run(ctx, argv[0], argv[1:]...)
		return reloadCommandError(res, err)
	}
}

// reloadCommandError words a failed reload command. The exit code comes before
// err: a non-zero exit carries both, and err only repeats the code.
func reloadCommandError(res execx.Result, err error) error {
	switch {
	case res.ExitCode == execx.ExitCodeRunFailure:
		return errors.New(execx.OperatorFailureOr(err, res, execx.NoTimeout, execx.CommandDidNotStart))
	case res.ExitCode != execx.ExitCodeSuccess:
		message := fmt.Sprintf("%s exited %d", reloadCommandLabel, res.ExitCode)
		if cause := output.FailureCause(res.Stdout, res.Stderr); cause != "" {
			message += ": " + cause
		}
		return errors.New(message)
	case err != nil:
		return fmt.Errorf("%s: %w", reloadCommandLabel, err)
	}
	return nil
}

// reloadPID resolves the process to signal for a native reload: systemd's MainPID
// when available, otherwise the service's pidfile (the only source on OpenRC).
type reloadPIDSource string

const (
	reloadPIDMain    reloadPIDSource = "mainpid"
	reloadPIDPidfile reloadPIDSource = process.ServiceKeyPidfile
)

func reloadPID(ctx context.Context, runner execx.Runner, backend, unit, pidfile string) (int, reloadPIDSource, error) {
	if err := ctx.Err(); err != nil {
		return 0, "", reloadContextError(err)
	}
	pid, mainErr := servicemgr.MainPIDContext(ctx, runner, servicemgr.Backend(backend), unit)
	if mainErr == nil && pid > 0 {
		return pid, reloadPIDMain, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, "", reloadContextError(err)
	}
	if pidfile != "" {
		pid, err := hostfs.ReadPidfile(pidfile)
		if err != nil {
			return 0, "", fmt.Errorf("read pidfile %s: %w", pidfile, err)
		}
		return pid, reloadPIDPidfile, nil
	}
	if mainErr != nil {
		return 0, "", fmt.Errorf("reload: cannot resolve a pid to signal: %w", mainErr)
	}
	return 0, "", fmt.Errorf("reload: cannot resolve a pid to signal: backend exposes no MainPID (OpenRC) and the service declares no %s; add %s: so the signal target can be found", process.ServiceKeyPidfile, process.ServiceKeyPidfile)
}

// reloadContextError builds the operator-facing context failure as a
// package-local error (wrapcheck requires returned errors to originate here);
// callers outside such a constraint can use execx.ContextError directly.
func reloadContextError(err error) error {
	return errors.New(execx.ContextFailure(err, execx.NoTimeout))
}

// reloadPidfile picks the service's top-level pidfile, used as the signal target
// when the backend has no MainPID (OpenRC). A profile lists one candidate per
// distribution, so the one that names a running principal is this host's. When
// none does, the first stands and the reload reports what is wrong with it.
func reloadPidfile(candidates []string, discoverer process.Discoverer, selectors []process.Selector) string {
	for _, path := range candidates {
		pid, err := hostfs.ReadPidfile(path)
		if err != nil {
			continue
		}
		if _, ok := discoverer.StrictMatchPID(pid, selectors); ok {
			return path
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0]
}

func hasCommandMatchSelector(selectors []process.Selector) bool {
	return slices.ContainsFunc(selectors, func(s process.Selector) bool { return s.Type == process.SelectorCommandMatch })
}

func warningError(prefix string, warnings []string) error {
	if len(warnings) == 0 {
		return nil
	}
	return fmt.Errorf("%s: %s", prefix, strings.Join(warnings, "; "))
}

func checkDepsForEval(ctx context.Context, deps checks.Deps, sample func(context.Context) checks.MetricReader) checks.Deps {
	if deps.Metrics == nil && sample != nil {
		deps.Metrics = sample(ctx)
	}
	return deps
}

// sectionRunner builds and runs the checks/preflight section, returning its
// evaluated outcome. A missing section is a trivial pass.
func sectionRunner(tree map[string]any, deps checks.Deps, sample func(context.Context) checks.MetricReader) func(context.Context) checks.Outcome {
	return func(ctx context.Context) checks.Outcome {
		entries, _ := tree[config.SectionPreflight].(map[string]any)
		return runCheckSection(ctx, entries, deps, sample)
	}
}

// runCheckSection builds and evaluates one resolved check section; the
// execution shared by the preflight and verify runners.
func runCheckSection(ctx context.Context, entries map[string]any, deps checks.Deps, sample func(context.Context) checks.MetricReader) checks.Outcome {
	built, issues := checks.BuildWithIssues(entries, checkDepsForEval(ctx, deps, sample))
	results := checks.BuildIssueResults(issues)
	results = append(results, checks.Run(ctx, built, 0)...)
	return checks.Evaluate(results)
}

// verifyRunner builds the post-operation verification outcome from every check
// flagged `verify: true`. The operation engine reruns this closure for its
// bounded postflight readiness attempts. It replaces the dedicated postflight:
// section: the same health probe used for periodic monitoring doubles as the
// start-verification, with the standard required/optional model (a check's
// for/within window and then action are irrelevant here — only Result.OK
// counts). A service with no verify checks is a trivial pass, exactly as a
// missing postflight section was.
func verifyRunner(tree map[string]any, deps checks.Deps, sample func(context.Context) checks.MetricReader) func(context.Context) checks.Outcome {
	return func(ctx context.Context) checks.Outcome {
		return runCheckSection(ctx, collectVerifyChecks(tree), deps, sample)
	}
}

// collectVerifyChecks returns the resolved service checks flagged `verify: true`
// — the post-operation health verifiers — as a fresh section map. Check-only
// service watches have already been desugared into `checks:` by config
// resolution.
func collectVerifyChecks(tree map[string]any) map[string]any {
	out := map[string]any{}
	section, _ := tree[config.SectionChecks].(map[string]any)
	for name, raw := range section {
		if entry, ok := raw.(map[string]any); ok && cfgval.Bool(entry[checks.CheckKeyVerify]) {
			out[name] = entry
		}
	}
	return out
}

// guardClosure evaluates guards with lazy named checks. Each referenced check
// runs at most once per evaluation; unrelated checks never perform I/O.
func guardClosure(tree map[string]any, deps checks.Deps, sample func(context.Context) checks.MetricReader, changed func(string) (bool, error)) func(context.Context, string) (rules.GuardBlock, error) {
	return func(ctx context.Context, action string) (rules.GuardBlock, error) {
		runDeps := checkDepsForEval(ctx, deps, sample)
		ruleSet, _ := rules.ParseRules(tree)
		section, _ := tree[config.SectionChecks].(map[string]any)
		built, issues := checks.BuildWithIssues(section, runDeps)
		preflightSection, _ := tree[config.SectionPreflight].(map[string]any)
		preflightBuilt, preflightIssues := checks.BuildWithIssues(preflightSection, runDeps)
		cache := map[string]checks.Result{}
		// Keep malformed references unavailable with their original diagnostic.
		// Service checks retain precedence over preflight names, even if their
		// construction failed. Unreferenced issues do not deny an operation.
		for _, issue := range append(preflightIssues, issues...) {
			cache[issue.Check] = issue.Result()
		}
		for _, check := range built {
			delete(cache, check.Check.Name())
		}
		ev := &rules.Evaluator{Cache: cache, ResolveRef: rules.NewCheckResolver(append(preflightBuilt, built...), 0), Deps: runDeps, Changed: changed}
		return rules.Guard(ctx, ruleSet, action, ev)
	}
}

func upgradeVerifier(tree map[string]any, libraries checks.StaleLibrariesFunc, discoverer process.Discoverer, selectors []process.Selector) func(context.Context) error {
	if !config.ReloadOnUpgrade(tree) {
		return nil
	}
	return func(ctx context.Context) error {
		observation, err := discoverer.ObserveTracked(selectors, nil)
		if err != nil {
			return fmt.Errorf("observe upgraded service: %w", err)
		}
		if !observation.Trusted || libraries == nil {
			return errors.New("cannot verify upgraded service processes")
		}
		for _, binary := range discoverer.StaleBinariesIn(observation.Processes, selectors) {
			if !binary.Auxiliary {
				return fmt.Errorf("process %d still runs replaced executable %s", binary.PID, binary.Path)
			}
		}
		report, err := libraries(ctx)
		if err != nil {
			return fmt.Errorf("inspect upgraded libraries: %w", err)
		}
		if report.Processes == 0 {
			return errors.New("no processes available for library verification")
		}
		if len(report.Libraries) > 0 {
			return fmt.Errorf("process %d still maps %s", report.Libraries[0].PID, report.Libraries[0].Path)
		}
		return nil
	}
}
