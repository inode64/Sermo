package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/conn"
	"sermo/internal/emission"
	"sermo/internal/execx"
	"sermo/internal/metrics"
	"sermo/internal/mountctl"
	"sermo/internal/notify"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/severity"
	"sermo/internal/volume"
)

const (
	defaultWatchKillTermTimeout = 10 * time.Second
	defaultWatchKillTimeout     = 5 * time.Second
	serviceWatchNameSeparator   = ":"
)

// BuildWatches resolves the global `watches` section into runnable Watches, plus
// the per-service version/config monitors synthesized from each service's
// `version:`/`config:` blocks. Disabled or malformed entries are skipped with a
// warning (like BuildWorkers).
func BuildWatches(cfg *config.Config, deps Deps, defaultInterval time.Duration) ([]*Watch, []string) {
	deps = deps.withCheckLimiter()
	var watches []*Watch
	var warnings []string

	sw, swarn := serviceMonitorWatches(cfg, deps)
	watches = append(watches, sw...)
	warnings = append(warnings, swarn...)

	raw, resErrs := cfg.ResolveWatches() // ${var}-expanded (custom globals + host builtins)
	warnings = append(warnings, resErrs...)
	if len(raw) == 0 {
		return watches, warnings
	}

	for _, name := range slices.Sorted(maps.Keys(raw)) {
		entry, ok := raw[name].(map[string]any)
		if !ok {
			warnings = append(warnings, watchSubjectPrefix+name+" is not a mapping")
			continue
		}
		ws, warns := buildWatchEntry(name, entry, deps, defaultInterval)
		watches = append(watches, ws...)
		warnings = append(warnings, warns...)
	}
	return watches, warnings
}

// buildWatchEntry builds the Watch(es) for one watch entry, shared by host
// watches (BuildWatches) and service-embedded watches (serviceWatches). It skips
// a disabled entry, resolves the interval and monitor mode, then dispatches on
// the check type: net/icmp/swap expand to one Watch per metric, file and per-PID
// process watches are stateful, and everything else is check-backed. The
// inline check is scoped by deps.WatchCheckDeps when set (service watches).
func buildWatchEntry(name string, entry map[string]any, deps Deps, defaultInterval time.Duration) ([]*Watch, []string) {
	deps.watchConfigID = watchSnapshotConfigID(entry)
	if cfgval.Disabled(entry) {
		return nil, nil
	}
	checkEntry, ok := entry[config.WatchKeyCheck].(map[string]any)
	if !ok {
		return nil, []string{watchSubjectPrefix + name + ": missing check"}
	}
	interval := defaultInterval
	if d := cfgval.Duration(entry[config.EntryKeyInterval]); d > 0 {
		interval = d
	}
	var warnings []string
	if w := applyMonitorModeFor(deps.Monitor, watchSubjectPrefix+name, WatchMonitorKey(name), config.MonitorMode(entry)); w != "" {
		warnings = append(warnings, w)
	}
	if w := warnEventCounterWindow(name, entry, checkEntry, interval); w != "" {
		warnings = append(warnings, w)
	}
	typ := cfgval.AsString(checkEntry[checks.CheckKeyType])
	if checks.IsMultiMetricType(typ) {
		expanded, warns := buildMetricWatches(name, entry, checkEntry, deps, interval)
		return expanded, append(warnings, warns...)
	}
	switch typ {
	case checks.CheckTypeFile:
		return watchOrWarn(buildFileWatch(name, entry, checkEntry, deps, interval))(warnings)
	case checks.CheckTypeProcess:
		if checks.ProcessStateWatch(checkEntry) {
			return watchOrWarn(buildSingleWatch(name, entry, checkEntry, deps, interval))(warnings)
		}
		return watchOrWarn(buildProcWatch(name, entry, checkEntry, deps, interval))(warnings)
	case checks.CheckTypeProcessPolicy:
		return watchOrWarn(buildProcessPolicyWatch(name, entry, checkEntry, deps, interval))(warnings)
	case checks.CheckTypeUnownedProcesses:
		return watchOrWarn(buildUnownedProcessesWatch(name, entry, checkEntry, deps, interval))(warnings)
	case checks.CheckTypeDBQueries:
		return watchOrWarn(buildDBQueriesWatch(name, entry, checkEntry, deps, interval))(warnings)
	default:
		return watchOrWarn(buildSingleWatch(name, entry, checkEntry, deps, interval))(warnings)
	}
}

// sustainableCycles reports how many consecutive cycles a delta-only check's condition,
// or a growth bound's, can stay true after one event, or 0 for checks whose condition
// never runs out. For net, icmp and swap it reads the entry of one metric.
//
// This is the distinction that matters for windows, and it is not "is it a delta":
// swap io and net errors are deltas too, but they are *rates* that stay true while the
// pressure lasts, so a window is legitimate hysteresis for them.
func sustainableCycles(checkEntry map[string]any, interval time.Duration) int {
	if _, bounded := checkEntry[checks.CheckKeyMaxIncrease]; bounded {
		// A growth bound (a protocol or command check's max_increase) fails while
		// the rise since the oldest sample inside its own `within` exceeds it, so
		// one increment holds the condition for that span and no longer.
		return cyclesWithin(checkEntry, interval)
	}
	switch cfgval.AsString(checkEntry[checks.CheckKeyType]) {
	case checks.CheckTypeOOM, checks.CheckTypeCoredump:
		// The kernel's oom_kill counter and systemd-coredump's accepted count are
		// cumulative and the check consumes the delta each cycle, so a kill or a
		// crash is true exactly once. There is no level form.
		return 1
	case checks.CheckTypeCount:
		// A count check is delta-only or level-only; mixing is rejected at build. Its
		// delta is measured over the check's own `within` span (a different key from
		// the rule-level within), so the condition holds for that many cycles.
		if _, hasDelta := checkEntry[checks.CheckKeyDelta]; !hasDelta {
			return 0
		}
		return cyclesWithin(checkEntry, interval)
	case checks.CheckTypeLog:
		// A log check counts the lines appended within its own `within` span, so
		// its condition is delta-only by nature and holds for that many cycles.
		return cyclesWithin(checkEntry, interval)
	case checks.CheckTypeSize:
		// Growth is measured over the check's own `within`; an absolute limit
		// next to it holds for as long as the path stays over it.
		if checks.GrowthOnlySize(checkEntry) {
			return cyclesWithin(checkEntry, interval)
		}
	case checks.CheckTypeNet, checks.CheckTypeICMP:
		if checks.FiresOnChange(checkEntry) {
			return 1
		}
	}
	return 0
}

// cyclesWithin converts a check's own `within` span into consecutive cycles.
func cyclesWithin(checkEntry map[string]any, interval time.Duration) int {
	within := cfgval.Duration(checkEntry[checks.CheckKeyWithin])
	if within <= 0 || interval <= 0 {
		return 0
	}
	return int(math.Ceil(float64(within) / float64(interval)))
}

// warnEventCounterWindow warns when a watch gates a delta-only check behind a window
// that one increment cannot satisfy: a `for` window longer than the cycles the
// check's condition can sustain, or a `within` window demanding more matching
// cycles (`min_matches`, default 1) than that. A `within` window counts matches,
// not consecutive cycles, so its length alone never makes it unsatisfiable.
//
// The condition then never fires on a lone event and it is reported nowhere — the
// watch looks healthy right through it. This is not hypothetical: it is how a real
// OOM went unnoticed on a host whose generated watch-oom carried the default
// `for: {cycles: 10}` against a condition true for one cycle.
//
// It is a warning and not a validation error so the watch remains loadable while
// surfacing its unsatisfiable condition.
func warnEventCounterWindow(name string, entry, checkEntry map[string]any, interval time.Duration) string {
	sustainable := sustainableCycles(checkEntry, interval)
	if sustainable == 0 {
		return ""
	}
	forWin, withinWin := rules.ParseWindow(entry)
	const hint = "; drop the for/within window so it fires on the first increment"
	kind := cfgval.AsString(checkEntry[checks.CheckKeyType])
	switch {
	case forWin != nil && forWin.Cycles > sustainable:
		return fmt.Sprintf("%s%s: the %s check's condition holds for at most %d cycle(s), so a window of %d consecutive cycles can never be satisfied and an increment would go unreported%s", watchSubjectPrefix, name, kind, sustainable, forWin.Cycles, hint)
	case forWin != nil && forWin.Duration > 0 && interval > 0 && forWin.Duration > time.Duration(sustainable)*interval:
		return fmt.Sprintf("%s%s: the %s check's condition holds for at most %d cycle(s), so a %s window can never be satisfied and an increment would go unreported%s", watchSubjectPrefix, name, kind, sustainable, forWin.Duration, hint)
	case withinWin != nil && withinWin.MinMatches > sustainable:
		return fmt.Sprintf("%s%s: the %s check's condition holds for at most %d cycle(s), so min_matches %d can never be satisfied by one increment, which would go unreported%s", watchSubjectPrefix, name, kind, sustainable, withinWin.MinMatches, hint)
	}
	return ""
}

// watchOrWarn folds a single-watch builder's (watch, warn) result into the
// ([]*Watch, []string) shape buildWatchEntry returns, appending to the entry's
// accumulated warnings.
func watchOrWarn(w *Watch, warn string) func([]string) ([]*Watch, []string) {
	return func(warnings []string) ([]*Watch, []string) {
		if warn != "" {
			return nil, append(warnings, warn)
		}
		return []*Watch{w}, warnings
	}
}

// serviceWatches builds the watches declared inside a service tree's `watches:`
// section. Each runs the host-watch runtime (hook/notify/for-within/dry-run) with
// the service's scoped check deps, so process-scoped checks count only the
// service's PID tree and a `metric` check reads a dedicated per-watch collector
// (newMetricSource) scoped to that tree. Watches are named "<service>:<watch>".
// The host-scoped multi-metric (net/icmp/swap) and kill-capable `process` watch
// types are rejected here (see unsupportedServiceWatchType).
func serviceWatches(service string, tree map[string]any, checkDeps checks.Deps, newMetricSource func() checks.MetricReader, deps Deps, interval time.Duration) ([]*Watch, []string) {
	section, ok := tree[config.SectionWatches].(map[string]any)
	if !ok || len(section) == 0 {
		return nil, nil
	}
	var watches []*Watch
	var warnings []string
	for _, wn := range slices.Sorted(maps.Keys(section)) {
		entry, ok := section[wn].(map[string]any)
		if !ok {
			warnings = append(warnings, serviceSubjectPrefix+service+watchUnderServiceSubject+wn+" is not a mapping")
			continue
		}
		if reservedServiceWatchName(wn) {
			warnings = append(warnings, serviceSubjectPrefix+service+watchUnderServiceSubject+wn+": name is reserved for the version/config monitor; rename it")
			continue
		}
		if warn := unsupportedServiceWatchType(entry); warn != "" {
			warnings = append(warnings, serviceSubjectPrefix+service+watchUnderServiceSubject+wn+": "+warn)
			continue
		}
		// A metric check reads a dedicated per-watch collector so its rate deltas
		// stay isolated from the engine's sampling and from other watches.
		entryDeps := checkDeps
		if isMetricWatch(entry) {
			if newMetricSource == nil {
				warnings = append(warnings, serviceSubjectPrefix+service+watchUnderServiceSubject+wn+": metric source unavailable")
				continue
			}
			entryDeps.Metrics = newMetricSource()
		}
		sd := deps
		sd.WatchCheckDeps = &entryDeps
		ws, warns := buildWatchEntry(service+serviceWatchNameSeparator+wn, entry, sd, interval)
		watches = append(watches, ws...)
		warnings = append(warnings, warns...)
	}
	return watches, warnings
}

// isMetricWatch reports whether a watch entry's check is a metric check.
func isMetricWatch(entry map[string]any) bool {
	checkEntry, _ := entry[config.WatchKeyCheck].(map[string]any)
	return cfgval.AsString(checkEntry[checks.CheckKeyType]) == checks.CheckTypeMetric
}

// reservedServiceWatchName reports whether a service watch name collides with a
// synthesized per-service monitor ("<service>:version" / "<service>:config").
// Sharing the name would share the settling and monitor-pause keys, so those
// names are reserved.
func reservedServiceWatchName(name string) bool {
	return name == config.ServiceMonitorKeyVersion || name == config.ServiceMonitorKeyConfig
}

func serviceMonitorWatchName(service, monitor string) string {
	return service + serviceWatchNameSeparator + monitor
}

// unsupportedServiceWatchType reports why a check type cannot back a service
// watch, or "" when it can. net/icmp/swap are host/network multi-metric watches
// that belong in the global watches: section. A per-PID `process` watch matches
// processes host-wide by name/user and can kill them, which is unsafe from a
// service scope — use the PID-tree-scoped `process_count`/`metric` types (or a
// host watch) instead. Process state checks are read-only selectors and work
// in either scope. (metric IS supported: it reads a dedicated per-watch
// collector scoped to the service PID tree.)
func unsupportedServiceWatchType(entry map[string]any) string {
	checkEntry, _ := entry[config.WatchKeyCheck].(map[string]any)
	typ := cfgval.AsString(checkEntry[checks.CheckKeyType])
	if checks.IsMultiMetricType(typ) {
		return typ + " watches are host-scoped; declare them under the global watches: section"
	}
	switch typ {
	case checks.CheckTypeProcess:
		if checks.ProcessStateWatch(checkEntry) {
			return ""
		}
		return "the process watch matches host-wide (and can kill); use process_count or metric for service-scoped process monitoring, or declare a host watch"
	case checks.CheckTypeProcessPolicy:
		return "the process_policy watch audits a host-wide user account; declare it under the global watches: section"
	case checks.CheckTypeUnownedProcesses:
		return "the unowned_processes watch scans the whole host process table; declare it under the global watches: section"
	}
	return ""
}

// buildSingleWatch builds the standard one-Watch-per-entry shape: an inline check
// plus the entry's top-level actions. It serves the host-resource checks
// (storage/load/…) and any single-shot service check (tcp/http/…) used as a watch.
// Health checks fire the hook on failure; condition checks on OK (threshold met).
func buildSingleWatch(name string, entry, checkEntry map[string]any, deps Deps, interval time.Duration) (*Watch, string) {
	typ := cfgval.AsString(checkEntry[checks.CheckKeyType])
	level := watchSeverityFor(typ, entry, checkEntry)
	check, err := checks.BuildInline(name, withSeverity(checkEntry, checks.DeclaredSeverity(entry, checkEntry)), watchInlineDeps(deps))
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	actions, err := resolveWatchActions(entry, deps, watchActionOptions{
		checkType:        typ,
		parseExpand:      true,
		parseMakeStep:    true,
		parseRecoverHook: true,
		emptyMessage:     "then requires a hook, notify, expand, remount, drain_output and/or makestep",
	})
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	w := newCheckWatch(checkWatchSpec{
		name:      name,
		checkType: typ,
		bands:     checks.DeclaredBandMetrics(typ, checkEntry),
		graphs:    checks.ResolvedGraphMetrics(typ, cfgval.AsString(checkEntry[checks.CheckKeyUnit]), checkEntry),
		forceSLA:  slaForced(checkEntry),
		slaOff:    slaSilenced(checkEntry),
		check:     check,
		window:    rules.ParseWindowRule(entry),
		actions:   actions,
		emission:  emission.Merge(entry[emission.Section], deps.GlobalEmission),
		dryRun:    config.DryRun(entry),
		severity:  level,
		interval:  interval,
	}, deps)
	if actions.expand != nil || actions.makeStep != nil || actions.remount || actions.drainOutput != nil {
		w.Policy = rules.ParsePolicy(entry)
	}
	if actions.drainOutput != nil {
		if w.Policy.Cooldown <= 0 {
			return nil, watchSubjectPrefix + name + ": then.drain_output requires a positive policy.cooldown"
		}
		w.DrainOutput = actions.drainOutput
		w.OutputDrainer = deps.OutputDrainer
		if w.OutputDrainer == nil {
			w.OutputDrainer = process.DrainTerminalOutput
		}
	}
	if actions.expand != nil {
		w.Expand = actions.expand
		w.Expander = configuredVolumeExpander(deps)
	}
	if actions.makeStep != nil {
		// Belt and braces with the validator: ParsePolicy yields a zero Policy
		// for a tree with no `policy:`, and a zero Policy allows an action every
		// cycle. Expand tolerates that; a forced clock step must not.
		if w.Policy.Cooldown <= 0 {
			return nil, watchSubjectPrefix + name + ": then.makestep requires a positive policy.cooldown"
		}
		w.MakeStep = actions.makeStep
		w.Stepper = configuredClockStepper(deps)
	}
	if actions.remount {
		// The same belt and braces as makestep: a forced unmount fails the I/O
		// its users have pending, so it is never allowed every cycle.
		if w.Policy.Cooldown <= 0 {
			return nil, watchSubjectPrefix + name + ": then.remount requires a positive policy.cooldown"
		}
		w.Remounter = configuredMountRemounter(deps)
	}
	return w, ""
}

// configuredMountRemounter returns the injected remounter or the real mount
// controller, which shares its per-mount lock with manual mount operations.
func configuredMountRemounter(deps Deps) MountRemounter {
	if deps.MountRemounter != nil {
		return deps.MountRemounter
	}
	return mountctl.Controller{Runtime: deps.Runtime, Runner: deps.ExecxRunner, OnLockReclaimed: mountLockReclaimEvent(deps.Emit)}
}

// configuredClockStepper returns the injected stepper or the real chrony one.
func configuredClockStepper(deps Deps) ClockStepper {
	if deps.ClockStepper != nil {
		return deps.ClockStepper
	}
	return conn.MakeStep
}

// configuredVolumeExpander returns the injected or real LVM expander wrapped in
// the per-path operation lock. It is the single source of expanders for the
// automatic then.expand and the manual web action, which is what makes the two
// share one lock.
func configuredVolumeExpander(deps Deps) VolumeExpander {
	inner := deps.VolumeExpander
	if inner == nil {
		runner := deps.ExecxRunner
		runner = execx.RunnerOrDefault(runner)
		inner = volume.Expander{Runner: runner}
	}
	return lockedVolumeExpander{inner: inner, runtimeDir: deps.Runtime, timeout: deps.OperationTimeout, emit: deps.Emit}
}

// buildMetricWatches expands one multi-metric watch entry (net/icmp/swap) into
// one Watch per metric, each with its own check, window and actions. The per-metric
// check entry is the watch's base check fields plus metric:<key> plus the
// metric block's condition keys (everything except then/for/within). Builder-set
// keys (type, host/interface, count, metric) take precedence over the block.
func buildMetricWatches(name string, entry, checkEntry map[string]any, deps Deps, interval time.Duration) ([]*Watch, []string) {
	watchMetrics, ok := entry[config.SectionMetrics].(map[string]any)
	if !ok || len(watchMetrics) == 0 {
		return nil, []string{watchSubjectPrefix + name + ": " + cfgval.AsString(checkEntry[checks.CheckKeyType]) + " check requires a non-empty metrics map"}
	}
	var out []*Watch
	var warns []string
	for _, key := range slices.Sorted(maps.Keys(watchMetrics)) {
		mEntry, ok := watchMetrics[key].(map[string]any)
		if !ok {
			warns = append(warns, watchSubjectPrefix+name+".metrics."+key+": not a mapping")
			continue
		}
		ce := config.MetricCheckEntry(checkEntry, key, mEntry)
		// Severity is the one key the base check must not win: the point of
		// declaring it per metric is to overrule the watch for this metric alone.
		level := watchSeverityFor(cfgval.AsString(checkEntry[checks.CheckKeyType]), entry, checkEntry, mEntry)
		ce = withSeverity(ce, checks.DeclaredSeverity(entry, checkEntry, mEntry))

		if w := warnEventCounterWindow(name+".metrics."+key, mEntry, ce, interval); w != "" {
			warns = append(warns, w)
		}

		check, err := checks.BuildInline(name, ce, watchInlineDeps(deps))
		if err != nil {
			warns = append(warns, watchSubjectPrefix+name+".metrics."+key+": "+err.Error())
			continue
		}
		actions, err := resolveWatchActions(mEntry, deps, watchActionOptions{
			parseRecoverHook: true,
			emptyMessage:     "then requires a hook and/or notify",
		})
		if err != nil {
			warns = append(warns, watchSubjectPrefix+name+".metrics."+key+": "+err.Error())
			continue
		}
		out = append(out, newCheckWatch(checkWatchSpec{
			name:      name,
			checkType: cfgval.AsString(checkEntry[checks.CheckKeyType]),
			bands:     checks.DeclaredBandMetrics(cfgval.AsString(ce[checks.CheckKeyType]), ce),
			graphs:    checks.ResolvedGraphMetrics(cfgval.AsString(ce[checks.CheckKeyType]), cfgval.AsString(ce[checks.CheckKeyUnit]), ce),
			forceSLA:  slaForced(ce),
			slaOff:    slaSilenced(ce),
			check:     check,
			window:    rules.ParseWindowRule(mEntry),
			actions:   actions,
			emission:  emission.Merge(mEntry[emission.Section], emission.Merge(entry[emission.Section], deps.GlobalEmission)),
			dryRun:    config.DryRun(entry),
			severity:  level,
			interval:  interval,
			stateSlot: metricStateSlotPrefix + key,
		}, deps))
	}
	return out, warns
}

// defaultWatchSeverity is the grade a watch type carries when its entry
// declares none. Every type is an error — the historical default — except an
// unowned_processes listing, which is an audit finding rather than an outage.
func defaultWatchSeverity(ctype string) severity.Level {
	if ctype == checks.CheckTypeUnownedProcesses {
		return severity.Warning
	}
	return severity.Error
}

// watchSeverityFor resolves how grave a watch's failures are, the one chain
// the daemon builder and the dashboard share. Trees are given broadest first —
// watch entry, check block, metric block — and the narrowest declaration wins,
// so a `net` watch can call its error counter an advisory while its link state
// stays an outage; a chain that declares nothing takes the type's default.
func watchSeverityFor(ctype string, trees ...map[string]any) severity.Level {
	return severity.Resolve(checks.DeclaredSeverity(trees...), defaultWatchSeverity(ctype))
}

// newPIDKiller wires the shared single-PID kill path from the daemon's
// dependencies; nil signaller and sleeper mean the real ones.
func newPIDKiller(deps Deps, watch string, resolve process.UserResolver) pidKiller {
	return pidKiller{watch: watch, signaler: deps.ProcessSignaler, resolve: resolve, sleep: deps.Sleep, emit: deps.Emit}
}

// withSeverity copies entry with the layered declared severity written in — or
// the key removed when nothing is declared — so the check builder reads one
// already-layered declaration and the shared config tree is never mutated.
func withSeverity(entry map[string]any, declared severity.Level) map[string]any {
	out := maps.Clone(entry)
	if declared.Valid() {
		out[checks.CheckKeySeverity] = string(declared)
	} else {
		delete(out, checks.CheckKeySeverity)
	}
	return out
}

type checkWatchSpec struct {
	name      string
	checkType string
	// bands are the check's state metrics, resolved from the registry and the
	// check's own `bands:` block. They record as per-cycle OK samples rather
	// than values, and their keys leave the line-metric set.
	bands []checks.BandMetric
	// graphs are the check's resolved line metrics — the same resolution the
	// recorder, the payload and the read gates share.
	graphs []checks.GraphMetric
	// forceSLA / slaOff carry the check's `sla:` boolean when declared: on
	// records the verdict as availability regardless of type, off silences a
	// type that would record by default.
	forceSLA  bool
	slaOff    bool
	check     checks.Check
	window    rules.Rule
	actions   watchActions
	emission  emission.Policy
	dryRun    bool
	severity  severity.Level
	interval  time.Duration
	stateSlot string
}

// newWatchRuntime wires the daemon-wide runtime shared by every watch. Panic is
// deliberately a field on the watch rather than a cycle gate: checks and custom
// samplers keep running while Watch suppresses only their configured effects.
func newWatchRuntime(name, checkType string, deps Deps, interval time.Duration) *Watch {
	return &Watch{
		Name:        name,
		CheckType:   checkType,
		Interval:    interval,
		InPanic:     deps.Panic.Active,
		notifyMuted: notifyMuteGate(deps.NotifyMutes, deps.Now, watchMonitorKeys(name)...),
		Settling:    deps.Settling,
		Now:         deps.Now,
		Sleep:       deps.Sleep,
		Emit:        deps.Emit,
		StateStore:  deps.WatchState,
		Alarms:      deps.WatchAlarms,
		configID:    deps.watchConfigID,
	}
}

// newCheckWatch wires the shared runtime for one check-backed watch. Metric
// expansions supply a stateSlot, while ordinary watches leave it empty. A watch
// without its own clear: inherits the global fallback recovery window.
func newCheckWatch(spec checkWatchSpec, deps Deps) *Watch {
	if spec.window.Clear == nil {
		spec.window.Clear = deps.GlobalClear
	}
	watch := newWatchRuntime(spec.name, spec.checkType, deps, spec.interval)
	watch.Check = spec.check
	watch.Window = spec.window
	watch.Hook = spec.actions.hook
	watch.RecoverHook = spec.actions.recoverHook
	watch.Notifiers = resolveNotifiers(spec.actions.effectiveNames, deps.Notifiers)
	watch.RaidNotifyEvents = spec.actions.raidNotifyEvents
	watch.NotifyInterval = spec.actions.notifyInterval
	watch.Emission = spec.emission
	watch.DryRun = spec.dryRun
	watch.Severity = spec.severity
	watch.Runner = OSHookRunner{Runner: deps.ExecxRunner}
	watch.IsPaused = monitorPaused(deps.Monitor, watchMonitorKeys(spec.name)...)
	watch.FireOnFail = checks.FiresOnFailure(spec.checkType)
	watch.Publish = publishWatchSnapshots(deps.WatchSnapshots, deps.watchConfigID)
	watch.ForceSLA = spec.forceSLA
	if !spec.slaOff {
		watch.RecordAvailability = watchAvailabilityRecorder(deps, spec.name)
	}
	watch.RecordMetrics = watchMetricRecorder(deps, spec.name, spec.checkType, spec.graphs, spec.bands)
	watch.StateSlot = spec.stateSlot
	return watch
}

// buildFileWatch builds a stateful file watch: a fileWatcher (its own per-path
// baseline, conditions and hook) wired into a Watch through Watch.Cycle so it can
// fire one hook per change. The Watch's check/window fields are unused.
func buildFileWatch(name string, entry, checkEntry map[string]any, deps Deps, interval time.Duration) (*Watch, string) {
	paths, err := config.FileWatchPaths(checkEntry)
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	cond, err := parseFileCond(checkEntry)
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	actions, err := resolveWatchActions(entry, deps, watchActionOptions{
		emptyMessage: "then requires a hook and/or notify",
	})
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	fw := &fileWatcher{
		name:          name,
		paths:         paths,
		recursive:     cfgval.Bool(checkEntry[checks.CheckKeyRecursive]),
		includeHidden: cfgval.Bool(checkEntry[checks.CheckKeyIncludeHidden]),
		absentOK:      cfgval.Bool(checkEntry[checks.CheckKeyAbsentOK]),
		cond:          cond,
		summary:       cfgval.String(checkEntry[checks.CheckKeySummary]),
		check:         checkEntry,
		hook:          actions.hook,
		notifiers:     resolveNotifiers(actions.effectiveNames, deps.Notifiers),
		dryRun:        config.DryRun(entry),
		inPanic:       deps.Panic.Active,
		runner:        OSHookRunner{Runner: deps.ExecxRunner},
		emit:          deps.Emit,
		publish:       publishWatchSnapshots(deps.WatchSnapshots, deps.watchConfigID),
		recordBand:    fileBandRecorder(deps, name, checkEntry),
		now:           deps.Now,
		severity:      watchSeverityFor(checks.CheckTypeFile, entry, checkEntry),
		scanTimeout:   checkProbeTimeout(checkEntry, deps.DefaultTimeout, deps.OperationTimeout),
	}
	watch := newStatefulWatch(name, checks.CheckTypeFile, entry, deps, interval, fw.runCycle)
	watch.FireOnFail = true
	watch.Publish = fw.publish
	watch.Emission = emission.Merge(entry[emission.Section], deps.GlobalEmission)
	watch.ForceSLA = slaForced(checkEntry)
	watch.RecordAvailability = watchAvailabilityRecorder(deps, name)
	watch.edges = fw
	fw.observe = watch.observeResult
	return watch, ""
}

// buildProcWatch builds a stateful process watch: a procWatcher (its own per-PID
// state, conditions and hook) wired into a Watch through Watch.Cycle so it can
// fire one hook per matching PID.
func buildProcWatch(name string, entry, checkEntry map[string]any, deps Deps, interval time.Duration) (*Watch, string) {
	pname := cfgval.AsString(checkEntry[checks.CheckKeyName])
	cmd, _, err := checks.ProcessCommandPattern(checkEntry)
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	if pname == "" && cmd == nil {
		return nil, watchSubjectPrefix + name + ": process check requires a name or cmd"
	}
	cond, err := parseProcCond(checkEntry)
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	cgroup, err := checks.ProcessWatchCgroup(checkEntry)
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	match := ProcMatch{Name: pname, User: cfgval.String(checkEntry[checks.CheckKeyUser]), Cmd: cmd, Cgroup: cgroup}
	actions, err := resolveWatchActions(entry, deps, watchActionOptions{
		checkType:    checks.CheckTypeProcess,
		parseKill:    true,
		emptyMessage: "then requires a hook, notify and/or kill",
	})
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	if actions.kill != nil {
		selector, err := processWatchKillSelector(match)
		if err != nil {
			return nil, watchSubjectPrefix + name + ": " + err.Error()
		}
		actions.kill.selector = selector
	}
	var resolve process.UserResolver
	if deps.UserLookup != nil {
		resolve = deps.UserLookup.ResolveUser
	}
	pw := &procWatcher{
		name:      name,
		match:     match,
		cond:      cond,
		summary:   cfgval.String(checkEntry[checks.CheckKeySummary]),
		check:     checkEntry,
		hook:      actions.hook,
		kill:      actions.kill,
		killer:    newPIDKiller(deps, name, resolve),
		notifiers: resolveNotifiers(actions.effectiveNames, deps.Notifiers),
		dryRun:    config.DryRun(entry),
		inPanic:   deps.Panic.Active,
		runner:    OSHookRunner{Runner: deps.ExecxRunner},
		now:       deps.Now,
		emit:      deps.Emit,
		sampler:   procCycleSamplerFromDeps(deps, interval),
		resampler: procSamplerFromDeps(deps),
		publish:   publishWatchSnapshots(deps.WatchSnapshots, deps.watchConfigID),
		severity:  watchSeverityFor(checks.CheckTypeProcess, entry, checkEntry),
	}
	watch := newStatefulWatch(name, checks.CheckTypeProcess, entry, deps, interval, pw.runCycle)
	watch.edges = pw
	return watch, ""
}

// newStatefulWatch wires a stateful watcher's cycle into the shared Watch
// runtime fields used by file and process watches.
func newStatefulWatch(name, checkType string, entry map[string]any, deps Deps, interval time.Duration, cycle func(context.Context)) *Watch {
	watch := newWatchRuntime(name, checkType, deps, interval)
	watch.IsPaused = monitorPaused(deps.Monitor, watchMonitorKeys(name)...)
	watch.DryRun = config.DryRun(entry)
	watch.Severity = watchSeverityFor(checkType, entry, checkMap(entry))
	watch.Cycle = cycle
	watch.configID = deps.watchConfigID
	return watch
}

func processWatchKillSelector(match ProcMatch) (process.KillSelector, error) {
	if match.Name == "" || !filepath.IsAbs(match.Name) {
		return process.KillSelector{}, errors.New("then.kill requires check.name to be an absolute resolved exe path")
	}
	if match.User == "" {
		return process.KillSelector{}, errors.New("then.kill requires check.user")
	}
	return process.NewKillSelector([]string{match.User}, []string{match.Name}), nil
}

// parseProcCond reads the for/cpu/memory/io conditions from a process check
// entry. At least one must be present.
func parseProcCond(check map[string]any) (procCond, error) {
	var c procCond
	if _, present := check[checks.CheckKeyFor]; present {
		d := cfgval.Duration(check[checks.CheckKeyFor])
		if d <= 0 {
			return c, errors.New("process for must be a positive duration")
		}
		c.minAge = d
	}
	type thr struct {
		key string
		op  *string
		val *float64
	}
	thresholds := map[string]thr{
		metrics.MetricCPU:    {metrics.MetricCPU, &c.cpuOp, &c.cpuValue},
		metrics.MetricMemory: {metrics.MetricMemory, &c.memOp, &c.memValue},
		metrics.MetricIO:     {metrics.MetricIO, &c.ioOp, &c.ioValue},
	}
	for _, key := range checks.ProcessWatchPredFields {
		t, known := thresholds[key]
		if !known {
			return c, fmt.Errorf("process check has unsupported predicate field %q", key)
		}
		m, ok := check[t.key].(map[string]any)
		if !ok {
			continue
		}
		op := cfgval.AsString(m[checks.CheckKeyOp])
		if !cfgval.IsCompareOp(op) {
			return c, fmt.Errorf("process %s requires a valid op (>=, >, <=, <, ==, !=)", t.key)
		}
		v, ok := cfgval.Float(m[checks.CheckKeyValue])
		if !ok {
			return c, fmt.Errorf("process %s value must be numeric", t.key)
		}
		*t.op, *t.val = op, v
	}
	if v, present := check[checks.CheckKeyGone]; present {
		b, ok := v.(bool)
		if !ok {
			return c, errors.New("process gone must be a boolean")
		}
		c.onGone = b
	}
	if !c.any() {
		return c, fmt.Errorf("process check requires at least one of %s", config.ProcessWatchConditionSummary)
	}
	return c, nil
}

// parseFileCond reads the size/permissions/owner/existence conditions from a file
// check entry. At least one must be present.
func parseFileCond(check map[string]any) (fileCond, error) {
	var c fileCond
	if sz, ok := check[checks.CheckKeySize].(map[string]any); ok {
		if cfgval.AsString(sz[checks.CheckKeyOn]) == checks.OnModeChange {
			c.sizeChange = true
		} else {
			op := cfgval.AsString(sz[checks.CheckKeyOp])
			if !cfgval.IsCompareOp(op) {
				return c, errors.New("file size requires on: change or {op, value}")
			}
			v, ok := cfgval.Float(sz[checks.CheckKeyValue])
			if !ok {
				return c, errors.New("file size value must be numeric")
			}
			c.sizeOp, c.sizeValue = op, v
		}
	}
	var err error
	if c.checksumChange, err = fileOnFlag(check, checks.CheckKeyChecksum, checks.OnModeChange); err != nil {
		return c, err
	}
	if c.permChange, err = fileOnFlag(check, checks.CheckKeyPermissions, checks.OnModeChange); err != nil {
		return c, err
	}
	if c.ownerChange, err = fileOnFlag(check, checks.CheckKeyOwner, checks.OnModeChange); err != nil {
		return c, err
	}
	if c.onDelete, err = fileOnFlag(check, checks.CheckKeyExistence, checks.OnModeDelete); err != nil {
		return c, err
	}
	if v, present := check[checks.CheckKeyOlderThan]; present {
		d := cfgval.Duration(v)
		if d <= 0 {
			return c, fmt.Errorf("file %s must be a positive duration", checks.CheckKeyOlderThan)
		}
		c.olderThan = d
	}
	if !c.any() {
		return c, fmt.Errorf("file check requires at least one of %s", config.FileWatchConditionSummary)
	}
	return c, nil
}

// fileOnFlag reads a file-watch sub-condition that only supports a single
// `on:` trigger (permissions/owner on change, existence on delete). It reports
// whether the key is present and errors when it names any other trigger.
func fileOnFlag(check map[string]any, key, mode string) (bool, error) {
	m, ok := check[key].(map[string]any)
	if !ok {
		return false, nil
	}
	if cfgval.AsString(m[checks.CheckKeyOn]) != mode {
		return false, fmt.Errorf("file %s requires on: %s", key, mode)
	}
	return true, nil
}

func thenMap(entry map[string]any) (map[string]any, error) {
	raw, present := entry[rules.RuleFieldThen]
	if !present {
		return nil, nil //nolint:nilnil // absent optional then block has no parse error
	}
	then, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("then must be a mapping")
	}
	return then, nil
}

// parseActions reads the hook and notify targets from a `then` block without
// requiring that at least one is present. The caller enforces action presence
// after applying the global notify default. It errors only on a malformed hook.
func parseActions(then map[string]any) (HookSpec, []string, error) {
	hook, err := parseHookMap(then, config.WatchThenKeyHook)
	if err != nil {
		return HookSpec{}, nil, err
	}
	return hook, cfgval.StringList(then[rules.RuleFieldNotify]), nil
}

// parseHookMap reads one hook-shaped block (`then.hook` or `then.recover_hook`)
// into a HookSpec; an absent key parses to the zero spec.
func parseHookMap(then map[string]any, key string) (HookSpec, error) {
	h, ok := then[key].(map[string]any)
	if !ok {
		return HookSpec{}, nil
	}
	cmd := cfgval.StringArray(h[config.WatchHookKeyCommand])
	if len(cmd) == 0 {
		return HookSpec{}, errors.New(key + " requires a non-empty command")
	}
	hook := HookSpec{Command: cmd, Timeout: cfgval.Duration(h[config.WatchHookKeyTimeout])}
	if v, ok := cfgval.IntList(h[config.WatchHookKeyExpectExit]); ok {
		hook.ExpectExit = v
	}
	stdout, warn := checks.ParseOutputMatcher(h[config.WatchHookKeyExpectStdout])
	if warn != "" {
		return HookSpec{}, fmt.Errorf("%s expect_stdout %s", key, warn)
	}
	stderr, warn := checks.ParseOutputMatcher(h[config.WatchHookKeyExpectStderr])
	if warn != "" {
		return HookSpec{}, fmt.Errorf("%s expect_stderr %s", key, warn)
	}
	hook.Stdout, hook.Stderr = stdout, stderr
	return hook, nil
}

// boundedHook gives a hook without its own timeout engine.default_timeout (or
// the built-in check timeout), so no hook command can run unbounded.
func boundedHook(hook HookSpec, deps Deps) HookSpec {
	if len(hook.Command) > 0 {
		hook.Timeout = cmp.Or(hook.Timeout, deps.DefaultTimeout, DefaultEngineCheckTimeout)
	}
	return hook
}

type watchActions struct {
	hook HookSpec
	// recoverHook runs once on the failed-to-ok edge — when a firing watch
	// stops firing — never while healthy and never per healthy cycle.
	recoverHook      HookSpec
	effectiveNames   []string
	raidNotifyEvents map[string]bool
	expand           *ExpandSpec
	kill             *killSpec
	makeStep         *MakeStepSpec
	remount          bool
	drainOutput      *DrainOutputSpec
	notifyInterval   time.Duration
}

type watchActionOptions struct {
	checkType     string
	parseExpand   bool
	parseKill     bool
	parseMakeStep bool
	// parseRecoverHook admits then.recover_hook: only the single-check watch
	// shapes wire the recovery edge; the stateful file/process watches fire one
	// hook per path/PID and have no single recovered state to hang it on.
	parseRecoverHook bool
	emptyMessage     string
}

func resolveWatchActions(entry map[string]any, deps Deps, opts watchActionOptions) (watchActions, error) {
	thenBlock, err := thenMap(entry)
	if err != nil {
		return watchActions{}, err
	}
	if thenBlock == nil {
		return watchActions{}, nil
	}
	hook, names, err := parseActions(thenBlock)
	if err != nil {
		return watchActions{}, err
	}
	recoverHook, err := parseHookMap(thenBlock, config.WatchThenKeyRecoverHook)
	if err != nil {
		return watchActions{}, err
	}
	if len(recoverHook.Command) > 0 && !opts.parseRecoverHook {
		return watchActions{}, errors.New("then.recover_hook is not supported on this watch type")
	}
	hook, recoverHook = boundedHook(hook, deps), boundedHook(recoverHook, deps)
	effectiveNames := effectiveNotify(names, deps.GlobalNotify)
	raidNotifyEvents, err := parseRaidNotifyEvents(thenBlock)
	if err != nil {
		return watchActions{}, err
	}
	if len(raidNotifyEvents) > 0 {
		lvmChangeNotification := opts.checkType == checks.CheckTypeLVM && len(raidNotifyEvents) == 1 && raidNotifyEvents[checks.LVMNotifyOnChange]
		if opts.checkType != checks.CheckTypeRAID && !lvmChangeNotification {
			return watchActions{}, errors.New("then.notify_on is only valid on a raid watch")
		}
	}
	var expand *ExpandSpec
	if opts.parseExpand {
		expand, err = parseExpand(thenBlock, opts.checkType)
		if err != nil {
			return watchActions{}, err
		}
	}
	var kill *killSpec
	if opts.parseKill {
		kill, err = parseKill(thenBlock)
		if err != nil {
			return watchActions{}, err
		}
	}
	remount, err := parseRemount(thenBlock, opts.checkType)
	if err != nil {
		return watchActions{}, err
	}
	drainLog, err := parseDrainOutput(thenBlock, opts.checkType)
	if err != nil {
		return watchActions{}, err
	}
	var drainOutput *DrainOutputSpec
	if drainLog != "" {
		drainOutput = &DrainOutputSpec{LogFile: drainLog}
	}
	var makeStep *MakeStepSpec
	if opts.parseMakeStep {
		makeStep, err = parseMakeStep(thenBlock, opts.checkType)
		if err != nil {
			return watchActions{}, err
		}
	}
	_, killQuery := thenBlock[config.WatchThenKeyKillQuery]
	hasKillQuery := killQuery && opts.checkType == checks.CheckTypeDBQueries
	actions := watchActions{hook: hook, recoverHook: recoverHook, effectiveNames: effectiveNames, raidNotifyEvents: raidNotifyEvents, expand: expand, kill: kill, makeStep: makeStep, remount: remount, drainOutput: drainOutput, notifyInterval: cfgval.Duration(thenBlock[config.WatchThenKeyNotifyInterval])}
	if len(hook.Command) == 0 && !config.HasNotifyAction(effectiveNames) && !config.NotifyOptedOut(names) && !actions.hasNativeAction() && len(recoverHook.Command) == 0 && !hasKillQuery {
		return watchActions{}, errors.New(opts.emptyMessage)
	}
	return actions, nil
}

func (a watchActions) hasNativeAction() bool {
	return a.expand != nil || a.kill != nil || a.makeStep != nil || a.remount || a.drainOutput != nil
}

func parseRaidNotifyEvents(then map[string]any) (map[string]bool, error) {
	raw, present := then[config.WatchThenKeyNotifyOn]
	if !present {
		return nil, nil //nolint:nilnil // absent optional notify_on selector has no parse error
	}
	names, err := cfgval.StrictStringList(raw)
	if err != nil || len(names) == 0 {
		return nil, errors.New("then.notify_on must be a non-empty event list")
	}
	out := make(map[string]bool, len(names))
	for _, event := range names {
		out[event] = true
	}
	return out, nil
}

// parseKill reads a `then.kill` action — a native process-signal action for a
// process watch. It reuses process.ParseKillSignal so the accepted signal set
// (TERM default, or KILL) is the single source of truth shared with config
// validation. escalate turns on the TERM→KILL follow-up with sane default grace
// timeouts.
func parseKill(then map[string]any) (*killSpec, error) {
	raw, present := then[config.WatchThenKeyKill]
	if !present {
		return nil, nil //nolint:nilnil // absent optional kill action has no parse error
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("then.kill must be a mapping")
	}
	ks := &killSpec{signal: syscall.SIGTERM}
	if s := cfgval.AsString(m[config.WatchKillKeySignal]); s != "" {
		sig, err := process.ParseKillSignal(s)
		if err != nil {
			return nil, fmt.Errorf("then.kill %w", err)
		}
		ks.signal = sig
	}
	ks.escalate = cfgval.Bool(m[config.WatchKillKeyEscalate])
	ks.termTimeout = cfgval.Duration(m[config.WatchKillKeyTermTimeout])
	ks.killTimeout = cfgval.Duration(m[config.WatchKillKeyKillTimeout])
	if ks.termTimeout <= 0 {
		ks.termTimeout = defaultWatchKillTermTimeout
	}
	if ks.killTimeout <= 0 {
		ks.killTimeout = defaultWatchKillTimeout
	}
	// kill_only_if declares the paired user + executable selector a host-wide
	// watch (unowned_processes) signals through; a process watch binds its own
	// selector from check.name/check.user instead and overrides this.
	if raw, present := m[process.StopPolicyKeyKillOnlyIf]; present {
		selector, warnings := process.ParseKillOnlyIf(raw, "then.kill."+process.StopPolicyKeyKillOnlyIf)
		if len(warnings) > 0 {
			return nil, errors.New(warnings[0])
		}
		ks.selector = selector
	}
	return ks, nil
}

// parseMakeStep reads a `then.makestep` clock-correction action. It is only
// valid on a clock watch: the action asks the local time daemon to step the
// system clock, and the clock check is the one that measures whether it should.
func parseMakeStep(then map[string]any, checkType string) (*MakeStepSpec, error) {
	raw, present := then[config.WatchThenKeyMakeStep]
	if !present {
		return nil, nil //nolint:nilnil // absent optional makestep action has no parse error
	}
	spec, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("then.makestep must be a mapping")
	}
	if checkType != checks.CheckTypeClock {
		return nil, fmt.Errorf("then.makestep is only valid on a clock watch, not %q", checkType)
	}
	socket := cfgval.AsString(spec[config.WatchMakeStepKeySocket])
	if socket == "" {
		socket = conn.DefaultChronySocket
	}
	return &MakeStepSpec{Socket: socket}, nil
}

// parseRemount reads a `then.remount` action. It is only valid on a storage
// watch, whose check reports the mount hung, stale or missing.
func parseRemount(then map[string]any, checkType string) (bool, error) {
	raw, present := then[config.WatchThenKeyRemount]
	if !present {
		return false, nil
	}
	if _, ok := raw.(map[string]any); !ok {
		return false, errors.New("then.remount must be a mapping")
	}
	if !isStorageCheckType(checkType) {
		return false, fmt.Errorf("then.remount is only valid on a storage watch, not %q", checkType)
	}
	return true, nil
}

// parseExpand reads a `then.expand` storage-expansion action. It is only valid on
// a storage watch, since the action grows the volume backing the checked path.
func parseExpand(then map[string]any, checkType string) (*ExpandSpec, error) {
	raw, ok := then[config.WatchThenKeyExpand].(map[string]any)
	if !ok {
		return nil, nil //nolint:nilnil // absent optional expand action has no parse error
	}
	if !isStorageCheckType(checkType) {
		return nil, fmt.Errorf("then.expand is only valid on a storage watch, not %q", checkType)
	}
	// The same grammar as every *_bytes threshold: an explicit size suffix is
	// required so a raw byte count is never confused with another unit.
	n, ok := cfgval.PositiveByteSize(raw[config.WatchExpandKeyBy])
	if !ok {
		return nil, errors.New("then.expand requires a positive `by` size with a K/M/G/T suffix (e.g. 5G)")
	}
	return &ExpandSpec{By: n}, nil
}

// parseExpandControl reads the largest growth an admin may choose for one manual
// expand of a storage watch, in the size grammar of then.expand.by. Zero means
// the watch offers no chosen size.
func parseExpandControl(entry map[string]any, checkType string) int64 {
	control, ok := entry[config.WatchKeyExpandControl].(map[string]any)
	if !ok || !isStorageCheckType(checkType) {
		return 0
	}
	limit, _ := cfgval.PositiveByteSize(control[config.ExpandControlKeyMax])
	return limit
}

func isStorageCheckType(typ string) bool {
	return typ == checks.CheckTypeStorage
}

// resolveNotifiers maps notifier names to the configured notifiers, skipping
// unknown names (config validation reports those; a build-time miss means the
// notifier itself failed to build, already warned by notify.Build).
func resolveNotifiers(names []string, reg map[string]notify.Notifier) []notify.Notifier {
	out := make([]notify.Notifier, 0, len(names))
	for _, n := range names {
		if nt, ok := reg[n]; ok {
			out = append(out, nt)
		}
	}
	return out
}

// serviceMonitorWatches synthesizes the per-service version/config monitors from
// each enabled service's `version:`/`config:` blocks, reusing the daemon's
// `commands.version` and `preflight.config`. They are built once (like host
// watches) so their on_change detection persists across cycles.
func serviceMonitorWatches(cfg *config.Config, deps Deps) ([]*Watch, []string) {
	var watches []*Watch
	var warnings []string
	for _, resolution := range cfg.ResolveServices(cfg.EnabledServiceNames()) {
		resolved, errs := resolution.Resolved, resolution.Errors
		if len(errs) > 0 || resolved.Tree == nil {
			continue
		}
		tree := resolved.Tree
		interval := serviceArtifactInterval(cfg, tree)
		for _, build := range []func(string, map[string]any, Deps, time.Duration) (*Watch, string){versionMonitor, configMonitor} {
			w, warn := build(resolved.Name, tree, deps, interval)
			if warn != "" {
				warnings = append(warnings, warn)
			} else if w != nil {
				watches = append(watches, w)
			}
		}
	}
	return watches, warnings
}

// versionMonitor synthesizes a watch that alerts when the service's reported
// version changes, using the daemon's version command (preflight.version, then
// commands.version). nil when the service declares no `version.on_change`.
func versionMonitor(name string, tree map[string]any, deps Deps, interval time.Duration) (*Watch, string) {
	notifyNames, ok := onChangeNotify(tree[config.ServiceMonitorKeyVersion])
	if !ok {
		return nil, ""
	}
	entry := versionCommandEntry(tree)
	if entry == nil {
		return nil, serviceSubjectPrefix + name + ": version monitor needs commands.version (or preflight.version) in the daemon"
	}
	level, lerr := onChangeVersionLevel(tree[config.ServiceMonitorKeyVersion])
	if lerr != "" {
		return nil, serviceSubjectPrefix + name + ": version monitor: " + lerr
	}
	entry[checks.CheckKeyType] = checks.CheckTypeCommand
	entry[checks.CheckKeyOnChange] = true
	entry[checks.CheckKeyChangeLevel] = level
	watchName := serviceMonitorWatchName(name, config.ServiceMonitorKeyVersion)
	check, err := checks.BuildInline(watchName, entry, monitorDeps(deps))
	if err != nil {
		return nil, serviceSubjectPrefix + name + ": version monitor: " + err.Error()
	}
	return monitorWatch(watchName, checks.CheckTypeCommand, check, notifyNames, config.DryRun(tree), deps, interval), ""
}

// configTestKeys are the preflight.config settings its monitor runs with too:
// without them it would run a test the preflight skips, cut it short or call its
// expected exit invalid.
var configTestKeys = []string{checks.CheckKeyCommand, checks.CheckKeyUser, checks.CheckKeyTimeout, checks.CheckKeyIfExists, checks.CheckKeyExpectExit}

// configMonitor synthesizes a watch that alerts when the service's config is
// invalid (the daemon's preflight.config test fails) or — with a `path` — when a
// config file changes. nil when the service declares no `config.on_change`.
func configMonitor(name string, tree map[string]any, deps Deps, interval time.Duration) (*Watch, string) {
	block, _ := tree[config.ServiceMonitorKeyConfig].(map[string]any)
	notifyNames, ok := onChangeNotify(tree[config.ServiceMonitorKeyConfig])
	if !ok {
		return nil, ""
	}
	entry := map[string]any{checks.CheckKeyType: checks.CheckTypeConfig, checks.CheckKeyOnChange: true}
	if cmdEntry := configTestCommandEntry(tree); cmdEntry != nil {
		for _, key := range configTestKeys {
			if value := cmdEntry[key]; value != nil {
				entry[key] = value
			}
		}
		if format := cmdEntry[checks.CheckKeyFormat]; format != nil {
			entry[checks.CheckKeyFormat] = format
			entry[checks.CheckKeyPath] = cmdEntry[checks.CheckKeyPath]
		}
	}
	if p, present := block[checks.CheckKeyPath]; present {
		entry[checks.CheckKeyPath] = p
	}
	if entry[checks.CheckKeyCommand] == nil && entry[checks.CheckKeyPath] == nil {
		return nil, serviceSubjectPrefix + name + ": config monitor needs preflight.config (or a path)"
	}
	watchName := serviceMonitorWatchName(name, config.ServiceMonitorKeyConfig)
	check, err := checks.BuildInline(watchName, entry, monitorDeps(deps))
	if err != nil {
		return nil, serviceSubjectPrefix + name + ": config monitor: " + err.Error()
	}
	return monitorWatch(watchName, checks.CheckTypeConfig, check, notifyNames, config.DryRun(tree), deps, interval), ""
}

// onChangeNotify reads an `{on_change: {notify: [...]}}` block, returning the
// notifier names and whether on_change is declared.
func onChangeNotify(v any) ([]string, bool) {
	block, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	oc, ok := block[config.ServiceMonitorKeyOnChange].(map[string]any)
	if !ok {
		return nil, false
	}
	return cfgval.StringList(oc[rules.RuleFieldNotify]), true
}

// onChangeVersionLevel reads `version.on_change.level` (major|minor|patch) and
// returns the component count the version monitor compares at, defaulting to
// patch (3 — any version_short change fires) when the level is absent.
func onChangeVersionLevel(v any) (int, string) {
	block, ok := v.(map[string]any)
	if !ok {
		return checks.VersionLevelPatchComponents, ""
	}
	oc, ok := block[config.ServiceMonitorKeyOnChange].(map[string]any)
	if !ok {
		return checks.VersionLevelPatchComponents, ""
	}
	name := cfgval.String(oc[config.ServiceMonitorKeyLevel])
	if name == "" {
		return checks.VersionLevelPatchComponents, ""
	}
	level, ok := checks.VersionLevel(name)
	if !ok {
		return 0, "version.on_change.level " + name + " is not one of " + checks.VersionLevelSummary
	}
	return level, ""
}

// versionCommandEntry returns a copy of the resolved version-command entry
// (preflight.version then commands.version, via the shared resolver), or nil.
func versionCommandEntry(tree map[string]any) map[string]any {
	if entry := checks.ReservedCommandEntry(tree, checks.DataKeyVersion); entry != nil {
		return maps.Clone(entry)
	}
	return nil
}

// configTestCommandEntry returns preflight.config (the daemon's, or the
// service's custom preflight that replaced it), or nil. Callers only read it.
func configTestCommandEntry(tree map[string]any) map[string]any {
	if pf, ok := tree[config.SectionPreflight].(map[string]any); ok {
		if entry, ok := pf[config.ServiceMonitorKeyConfig].(map[string]any); ok {
			return entry
		}
	}
	return nil
}

// watchInlineDeps maps the app-level Deps (from daemon) to the checks.Deps
// subset required for checks.BuildInline calls in host-watch construction
// (buildSingleWatch, buildMetricWatches). It forwards every sampler that host
// resource checks and multi-metric watches may use.
func watchInlineDeps(deps Deps) checks.Deps {
	if deps.WatchCheckDeps != nil {
		return *deps.WatchCheckDeps
	}
	discoverer := process.NewDiscovererWithUserLookup(deps.UserLookup)
	discoverer.Reader = deps.ProcReader
	checkDeps := checks.Deps{
		ProcessesAny:      discoverer.ObserveAnyState,
		ProcessesReplaced: discoverer.ReplacedAny,
		Limiter:           deps.CheckLimiter,
		DefaultTimeout:    deps.DefaultTimeout,
		Runner:            deps.ExecxRunner,
		UnitIdle:          hostUnitIdle(deps),
		Samplers:          deps.Samplers,
	}
	return checkDeps
}

// monitorDeps maps the app Deps to the checks.Deps a synthesized monitor needs.
func monitorDeps(deps Deps) checks.Deps {
	return checks.Deps{Limiter: deps.CheckLimiter, DefaultTimeout: deps.DefaultTimeout, Runner: deps.ExecxRunner}
}

// monitorWatch assembles a notify-only watch around a synthesized check.
func monitorWatch(name, checkType string, check checks.Check, notifierNames []string, dryRun bool, deps Deps, interval time.Duration) *Watch {
	watch := newWatchRuntime(name, checkType, deps, interval)
	watch.Check = check
	watch.Notifiers = resolveNotifiers(effectiveNotify(notifierNames, deps.GlobalNotify), deps.Notifiers)
	watch.Emission = deps.GlobalEmission
	watch.DryRun = dryRun
	watch.Runner = OSHookRunner{Runner: deps.ExecxRunner}
	watch.IsPaused = monitorPaused(deps.Monitor, watchMonitorKeys(name)...)
	watch.FireOnFail = true // command/config are health-style: alert (notify) on failure/change
	watch.Publish = publishWatchSnapshots(deps.WatchSnapshots, deps.watchConfigID)
	return watch
}

// slaForced and slaSilenced split a check's `sla:` boolean into its two
// effective directions.
func slaForced(entry map[string]any) bool {
	value, declared := checks.SLAOverride(entry)
	return declared && value
}

func slaSilenced(entry map[string]any) bool {
	value, declared := checks.SLAOverride(entry)
	return declared && !value
}

// watchAvailabilityRecorder returns the availability sink for one watch, or nil
// when the daemon has no SLA store.
//
// The series is keyed by WatchMonitorKey, the same "watch:<name>" spelling the
// persisted monitor state already uses, so a watch and a service of the same
// name never share a series and no schema change is needed to hold both. Errors
// are swallowed on purpose: a full disk must not stop a link-down alert.
func watchAvailabilityRecorder(deps Deps, name string) func(bool, time.Time) {
	if deps.SLA == nil {
		return nil
	}
	key := WatchMonitorKey(name)
	return func(up bool, at time.Time) {
		_ = deps.SLA.RecordSLA(key, up, at)
	}
}

// fileBandRecorder returns the state-series sink for a file watch's size
// threshold, or nil when the daemon persists nothing or the watch derives no
// band (no size predicate). Keyed exactly like a check watch's bands, so the
// read path is the same code.
func fileBandRecorder(deps Deps, name string, checkEntry map[string]any) func(bool, time.Time) {
	if deps.SLA == nil {
		return nil
	}
	bands := checks.DeclaredBandMetrics(checks.CheckTypeFile, checkEntry)
	if len(bands) == 0 {
		return nil
	}
	key := WatchMonitorKey(name)
	metric := bands[0].Key
	return func(ok bool, at time.Time) {
		_ = deps.SLA.RecordCheckSLA(key, metric, ok, at)
	}
}

// watchMetricRecorder returns the numeric-series sink for one watch, or nil when
// the daemon persists no measurements or the watch's check publishes no graphable
// number.
//
// Series are keyed by WatchMonitorKey like availability, so a watch and a service
// of the same name never share one. A watch has exactly one check, so its type
// names the series the way a service's check name does. Errors are swallowed on
// the same grounds availability swallows them: a full disk must not stop a
// threshold from firing.
func watchMetricRecorder(deps Deps, name, checkType string, graphs []checks.GraphMetric, bands []checks.BandMetric) func(map[string]any, time.Time) {
	recorder, _ := deps.SLA.(MeasurementRecorder)
	if recorder == nil {
		graphs = nil
	}
	if deps.SLA == nil {
		bands = nil
	}
	if len(graphs) == 0 && len(bands) == 0 {
		return nil
	}
	key := WatchMonitorKey(name)
	return func(data map[string]any, at time.Time) {
		eachGraphMetricSample(graphs, data, func(metric string, value float64) {
			_ = recorder.RecordMetric(key, checkType, metric, value, at)
		})
		// A band records the state, not the value: one OK sample per cycle,
		// keyed like a service check's SLA so the read path is the same code.
		eachBandSample(bands, data, func(metric string, ok bool) {
			_ = deps.SLA.RecordCheckSLA(key, metric, ok, at)
		})
	}
}

func publishWatchSnapshots(s *WatchSnapshots, configID string) func(string, string, checks.Result) {
	if s == nil {
		return nil
	}
	return func(name, checkType string, result checks.Result) {
		s.publishConfigured(name, checkType, result, configID)
	}
}

// effectiveNotify applies notify precedence (per-site over global): an explicit
// site selection wins, the `none` sentinel suppresses all delivery, and an
// omitted selection inherits the global default.
func effectiveNotify(site, global []string) []string {
	if slices.Contains(site, config.NotifyNone) {
		return nil
	}
	if len(site) > 0 {
		return site
	}
	return global
}
