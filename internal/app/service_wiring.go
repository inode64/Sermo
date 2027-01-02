package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/hostfs"
	"sermo/internal/locks"
	"sermo/internal/metrics"
	"sermo/internal/operation"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
)

// serviceOperationQueryTimeout bounds the read-only backend queries used to
// decide reload capability and postflight monitoring state on every surface.
const serviceOperationQueryTimeout = 3 * time.Second

// metricSampleForOperation builds a per-operation metric reader for preflight,
// postflight and guard evaluation when the resolved service references metrics.
func metricSampleForOperation(name string, tree map[string]any, collector *metrics.Collector, discoverer process.Discoverer, selectors []process.Selector, noResident bool) func(context.Context) checks.MetricReader {
	if collector == nil || noResident {
		return nil
	}
	return metricSampler(name, tree, collector, func() *metrics.ProcessObservation {
		return metrics.NewProcessObservation(collector.Reader, discoverPIDs(discoverer, selectors))
	})
}

// ServiceRuntimeConfig describes one resolved service runtime. Callers supply
// presentation-specific callbacks, while BuildServiceRuntime owns every safety
// dependency used to judge and execute the operation.
type ServiceRuntimeConfig struct {
	Service         string
	Unit            string
	Tree            map[string]any
	Deps            Deps
	LibraryBaseline *ArtifactBaseline
	LockReclaimed   func(service, reason string)
	RecordOperation func(operation.Result)
}

// ServiceRuntime is the canonical per-service runtime shared by sermod,
// sermoctl and the web backend.
type ServiceRuntime struct {
	Engine            operation.Engine
	CheckDeps         checks.Deps
	Discoverer        process.Discoverer
	Selectors         []process.Selector
	ProcessWarnings   []string
	NoResidentProcess bool
}

// ServiceReloadSupported reports current reload capability through the same
// bounded query for daemon, web and CLI callers.
func ServiceReloadSupported(ctx context.Context, tree map[string]any, manager servicemgr.Manager, unit string) (bool, error) {
	queryCtx, cancel := context.WithTimeout(ctx, serviceOperationQueryTimeout)
	defer cancel()
	supported, err := operation.ReloadSupported(queryCtx, tree, manager, unit)
	if err != nil {
		return false, fmt.Errorf("query service reload support: %w", err)
	}
	return supported, nil
}

// ServiceActiveAfterPostflightFailure reports whether a failed postflight left
// the service active and therefore still needing monitoring. The status query
// is fresh, bounded and shared by web and CLI completion paths.
func ServiceActiveAfterPostflightFailure(ctx context.Context, action string, result operation.Result, opErr error, status func(context.Context) (servicemgr.Status, error)) bool {
	if opErr != nil || result.Status != operation.ResultPostflightFailed || !operation.CanRemainActiveAfterPostflightFailure(action) || status == nil {
		return false
	}
	queryCtx, cancel := context.WithTimeout(ctx, serviceOperationQueryTimeout)
	defer cancel()
	current, err := status(queryCtx)
	return err == nil && current == servicemgr.StatusActive
}

// BuildServiceRuntime builds the process discoverer, check dependencies and safe
// operation engine for one resolved service. The engine's per-service operation
// lock serializes start/stop/restart/reload/resume across every caller.
func BuildServiceRuntime(ctx context.Context, cfg ServiceRuntimeConfig) ServiceRuntime {
	deps := cfg.Deps.withCheckLimiter()
	discoverer := process.NewDiscovererWithUserLookup(deps.UserLookup)
	// Only native init units share the cgroup ownership namespace. A libvirt
	// domain, network or Docker target is not a systemd/OpenRC unit name.
	if deps.Backend.HasUnitCgroups() {
		discoverer.ProcessOwnership = operation.UnitProcessOwnership(cfg.Unit)
	}
	if deps.ProcReader != nil {
		discoverer.Reader = deps.ProcReader
	}
	if _, cached := discoverer.Reader.(*process.CachingReader); !cached {
		discoverer.Reader = process.NewCachingReader(discoverer.Reader, 0)
	}
	discoverer.KeepChildren = process.KeepChildren(cfg.Tree)
	backend := serviceRuntimeBackendPIDs(ctx, deps, cfg.Unit)
	if backend.checked != nil {
		discoverer.BackendPIDs, discoverer.FreshBackendPIDs = backend.cached, backend.fresh
	}
	needPidfileFallback := deps.Backend == servicemgr.BackendSystemd && backend.checked != nil
	selectors, processWarnings, procInfo := serviceProcessSelectors(ctx, cfg.Tree, deps, cfg.Unit, needPidfileFallback)
	noResident := serviceNoResidentProcess(cfg.Tree, selectors, backend.checked, deps.Backend, func() bool {
		return servicemgr.UnitKeepsProcess(ctx, deps.ExecxRunner, deps.Backend, cfg.Unit)
	})
	metricSample := metricSampleForOperation(cfg.Service, cfg.Tree, deps.Collector, discoverer, selectors, noResident)
	checkDeps := checks.Deps{
		Limiter:        deps.CheckLimiter,
		Service:        cfg.Service,
		DefaultTimeout: deps.DefaultTimeout,
		Runner:         deps.ExecxRunner,
		Status: func(ctx context.Context) (servicemgr.Status, error) {
			st, err := deps.Manager.Status(ctx, cfg.Unit)
			if err != nil {
				return "", fmt.Errorf("status %s: %w", cfg.Unit, err)
			}
			return st.Status, nil
		},
		UnitIdle:          hostUnitIdle(deps),
		ProcessesAny:      discoverer.ObserveAnyState,
		ProcessesReplaced: discoverer.ReplacedAny,
		// Service scope, not host scope: a process_count check inside a service
		// counts what discovery attributes to that service (docs promise exactly
		// this). The host-wide CountMatching here made a filterless catalog check
		// count every process on the host once the service died — 362 "active
		// jobs" for a crashed fcron — which latched its own block action and made
		// the service unrepairable through Sermo.
		ProcessCount: func(user, exe, exeDir string) (int, bool) {
			return discoverer.CountInTree(selectors, user, exe, exeDir)
		},
		PidfileFallbackPIDs: pidfileFallbackPIDs(needPidfileFallback, backend.checked, procInfo),
		PidfileFreshPIDs:    pidfileFallbackPIDs(needPidfileFallback, backend.fresh, procInfo),
		ServiceIdle: func(ctx context.Context) bool {
			return servicemgr.UnitIdle(ctx, deps.ExecxRunner, deps.Backend, cfg.Unit)
		},
		PidfileClaim: pidfileClaim(discoverer, selectors, backend.checked),
		StaleBinaries: func() []process.StaleBinary {
			return markRemovedBinaries(discoverer.StaleBinaries(selectors), hostfs.StatTarget, serviceProgramInstalled(cfg.Tree))
		},
		PrivateTmp: func() ([]process.LostPrivateTmp, error) {
			procs, _ := discoverer.Discover(selectors)
			return discoverer.LostPrivateTmpIn(procs)
		},
		StaleLibraries: serviceStaleLibraries(discoverer, selectors),
		TerminalOutput: serviceTerminalOutput(discoverer, selectors, process.ScanTerminalOutput),
		Strays: func() []process.Process {
			procs, _ := discoverer.Discover(selectors)
			return process.Strays(procs)
		},
		ProcessIdentity: func() process.PrincipalIdentity {
			procs, _ := discoverer.Discover(selectors)
			return discoverer.PrincipalIdentityIn(procs, selectors)
		},
		Samplers: deps.Samplers,
	}
	lockReclaimed := cfg.LockReclaimed
	if lockReclaimed == nil {
		lockReclaimed = operationLockReclaimEvent(deps.Emit)
	}
	locker := configureOperationLocker(deps.Runtime, lockReclaimed)
	engine := operation.New(operation.Config{
		Service:          cfg.Service,
		Unit:             cfg.Unit,
		Backend:          string(deps.Backend),
		Tree:             cfg.Tree,
		Manager:          deps.Manager,
		Locker:           &locker,
		Scanner:          locks.NewScanner(locks.RuntimeLocksDir(deps.Runtime)),
		Discoverer:       discoverer,
		ResolveUser:      discoverer.ResolveUser,
		CheckDeps:        checkDeps,
		MetricSample:     metricSample,
		Changed:          ArtifactChangedFunc(cfg.LibraryBaseline, deps.ArtifactSamples),
		Sleep:            deps.Sleep,
		OperationTimeout: deps.OperationTimeout,
		Emit:             cfg.RecordOperation,
	})
	engine.DBQueryKiller = dbQueryKiller(cfg.Tree, checks.KillDBQuery)
	return ServiceRuntime{
		Engine:            engine,
		CheckDeps:         checkDeps,
		Discoverer:        discoverer,
		Selectors:         selectors,
		ProcessWarnings:   processWarnings,
		NoResidentProcess: noResident,
	}
}

func pidfileFallbackPIDs(needed bool, backendPIDs func() ([]int, error), info servicemgr.ProcInfo) func() ([]int, error) {
	if !needed {
		return nil
	}
	if info.Pidfile != "" && !info.PidfileUnused {
		return nil
	}
	return backendPIDs
}

// markRemovedBinaries flags the stale binaries whose path holds no file any
// more. An upgrade leaves the new version at the path; an uninstall leaves
// nothing, and then a restart would stop a serving daemon it cannot start
// again. A path gone while the service's own program is still installed was
// upgraded, not uninstalled: an interpreter upgrade removes python3.13 once the
// daemon's script names python3.14, and the required preflight still refuses a
// restart that would not start. A path whose stat fails otherwise keeps its
// replaced reading. Each path is read once per call, however many processes
// run it, and the program is looked at only for a gone path, once.
func markRemovedBinaries(stale []process.StaleBinary, stat func(string) (fs.FileInfo, error), programInstalled func() bool) []process.StaleBinary {
	removed := map[string]bool{}
	installed := sync.OnceValue(programInstalled)
	for i := range stale {
		gone, seen := removed[stale[i].Path]
		if !seen {
			_, err := stat(stale[i].Path)
			gone = errors.Is(err, fs.ErrNotExist) && !installed()
			removed[stale[i].Path] = gone
		}
		stale[i].Removed = gone
	}
	return stale
}

// serviceProgramInstalled reports whether the service's own binary, the one
// its preflight and apps name, is still installed. A service that names none
// cannot tell an upgrade from an uninstall, so a gone path stays removed.
func serviceProgramInstalled(tree map[string]any) func() bool {
	return func() bool {
		binary := config.ServiceBinary(tree)
		return binary != "" && checks.ProgramInstalled(binary)
	}
}

// pidfileClaim lets a pidfile check reject a PID an unrelated process recycled
// after the daemon died unnoticed. A PID counts as the service's when one of
// its exact-executable selectors names it or, failing that, when the init
// backend reports it for the unit (a wrapper the selectors do not describe). A
// backend query that failed cannot judge it.
func pidfileClaim(discoverer process.Discoverer, selectors []process.Selector, backendPIDs func() ([]int, error)) func(int) (bool, bool) {
	return func(pid int) (bool, bool) {
		claimed, known := discoverer.ClaimsPID(pid, selectors)
		if !known || claimed || backendPIDs == nil {
			return claimed, known
		}
		pids, err := backendPIDs()
		if err != nil {
			return false, false
		}
		return slices.Contains(pids, pid), true
	}
}

// ServiceBackendPIDs returns the query for the backend-owned process roots of
// one resolved service. A control target's explicit provider wins and reports
// no error; only init backends derive their process set from the unit.
func ServiceBackendPIDs(ctx context.Context, backend servicemgr.Backend, unit string, configured func() []int, runner execx.Runner) func() ([]int, error) {
	if configured != nil {
		return func() ([]int, error) { return configured(), nil }
	}
	if !backend.HasUnitCgroups() {
		return nil
	}
	return servicemgr.BackendPIDsFuncWithRunner(ctx, backend, unit, runner, nil)
}

// serviceBackendPIDs is a service's backend PID query in the forms its
// consumers take: monitoring discovery reads cached; operations observe through
// fresh, and the judgments that read an empty answer as "no process" (pidfile
// fallback and claim, no resident process) read checked, both keeping the
// query error.
type serviceBackendPIDs struct {
	cached         func() []int
	fresh, checked func() ([]int, error)
}

// serviceRuntimeBackendPIDs returns the service's backend PID query. An init
// unit's query is shared through the generation's target cache, so the worker,
// web and metric-watch discoverers of one unit query the init system once per
// SystemFreshness window; operations observe through the live form
// (process.Discoverer.FreshBackendPIDs). Without a target cache, or for an
// explicit provider, every call queries.
func serviceRuntimeBackendPIDs(ctx context.Context, deps Deps, unit string) serviceBackendPIDs {
	if deps.Targets == nil || deps.BackendPIDs != nil || !deps.Backend.HasUnitCgroups() {
		query := ServiceBackendPIDs(ctx, deps.Backend, unit, deps.BackendPIDs, deps.ExecxRunner)
		return serviceBackendPIDs{cached: process.DiscoveryPIDs(query), fresh: query, checked: query}
	}
	shared := deps.Targets.BackendPIDs(deps.Backend, unit, deps.SystemFreshness, func() func() ([]int, error) {
		return ServiceBackendPIDs(ctx, deps.Backend, unit, nil, deps.ExecxRunner)
	})
	if shared == nil {
		return serviceBackendPIDs{}
	}
	return serviceBackendPIDs{cached: shared.PIDs, fresh: shared.Fresh, checked: shared.Checked}
}

// serviceProcessSelectors returns the process selectors a service should use
// for both monitoring workers and web detail. Explicit `processes:` entries win;
// otherwise we derive the safest init-provided identity we can detect.
func serviceProcessSelectors(ctx context.Context, tree map[string]any, deps Deps, unit string, needPidfileFallback bool) ([]process.Selector, []string, servicemgr.ProcInfo) {
	selectors, warnings := process.ParseSelectors(tree)
	_, configured := tree[process.SectionProcesses]
	needSelectors := !configured && len(selectors) == 0
	var info servicemgr.ProcInfo
	if needSelectors || needPidfileFallback {
		detect := func() servicemgr.ProcInfo {
			return servicemgr.DetectProcInfo(ctx, deps.ExecxRunner, nil, deps.Backend, unit)
		}
		if deps.Targets != nil {
			info = deps.Targets.ProcInfo(deps.Backend, unit, detect)
		} else {
			info = detect()
		}
	}
	if needSelectors {
		selectors = initDerivedProcessSelectors(info)
	}
	return selectors, warnings, info
}

func noResidentProcess(tree map[string]any) bool {
	return config.ResolveServiceLifecycle(tree, "").ProcessMode == config.ServiceProcessNone
}

// serviceNoResidentProcess decides once per daemon generation, so it cannot rest
// on what the unit happens to run right now: a daemon sermod starts ahead of at
// boot would stay unobserved until the next reload. Having no PID only counts
// once the unit's definition (unitKeepsProcess) promises none.
func serviceNoResidentProcess(tree map[string]any, selectors []process.Selector, backendPIDs func() ([]int, error), backend servicemgr.Backend, unitKeepsProcess func() bool) bool {
	if noResidentProcess(tree) {
		return true
	}
	// A stopped container has no PID yet; that runtime fact must not permanently
	// disable process observation when the daemon reloads during its recovery.
	if backend == servicemgr.BackendDocker {
		return false
	}
	if processes, configured := tree[process.SectionProcesses].(map[string]any); configured && len(processes) > 0 {
		return false
	}
	if len(selectors) > 0 || len(cfgval.StringList(tree[process.ServiceKeyPidfile])) > 0 {
		return false
	}
	return !hasBackendPIDs(backendPIDs) && !unitKeepsProcess()
}

// hasBackendPIDs counts a query that failed as a yes: it does not show that the
// service has no resident process, and judging so would stop observing the
// service's processes for the whole generation.
func hasBackendPIDs(backendPIDs func() ([]int, error)) bool {
	if backendPIDs == nil {
		return false
	}
	pids, err := backendPIDs()
	return err != nil || slices.ContainsFunc(pids, func(pid int) bool { return pid > 0 })
}

func initDerivedProcessSelectors(info servicemgr.ProcInfo) []process.Selector {
	if info.Pidfile != "" {
		return []process.Selector{{
			Name:  "init",
			Type:  process.SelectorPidfile,
			Paths: []string{info.Pidfile},
		}}
	}
	if info.Cmd != "" && info.User != "" {
		return []process.Selector{{
			Name: "init",
			Type: process.SelectorCommandMatch,
			Cmd:  info.Cmd,
			User: info.User,
		}}
	}
	if info.Exe != "" && info.User != "" {
		return []process.Selector{{
			Name: "init",
			Type: process.SelectorCommandMatch,
			Exe:  info.Exe,
			User: info.User,
		}}
	}
	return nil
}
