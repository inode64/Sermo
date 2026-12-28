package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"sermo/internal/app"
	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/severity"
	"sermo/internal/state"
	"sermo/internal/web"
)

const (
	watchCommandTargetArgCount = 2
	// watchStateUnknown is reported when sermod cannot supply the watch state.
	watchStateUnknown = "unknown"
)

// runWatch dispatches host-watch queries against the running daemon.
func (a App) runWatch(ctx context.Context, opts options) int {
	if len(opts.args) == 0 {
		return a.commandUsageError(commandWatch, "watch requires subcommand status, monitor, unmonitor, mute, unmute, silence, probe, refresh, kill, pause, resume, expand or replication-start")
	}
	if opts.expandBy != "" && opts.args[0] != commandWatchExpand {
		return a.commandUsageError(commandWatch, "--by is only supported by "+commandWatch+" "+commandWatchExpand)
	}
	switch opts.args[0] {
	case commandStatus:
		return a.runWatchStatus(ctx, opts)
	case commandMonitor:
		return a.runWatchMonitor(ctx, opts, false)
	case commandUnmonitor:
		return a.runWatchMonitor(ctx, opts, true)
	case commandMute:
		return a.runWatchMute(ctx, opts, true)
	case commandUnmute:
		return a.runWatchMute(ctx, opts, false)
	case web.APIActionSilence:
		return a.runWatchSilence(ctx, opts)
	case "probe":
		return a.runWatchProbe(ctx, opts)
	case commandArgRefresh:
		// Every enabled watch, or the named ones; the daemon resolves the names,
		// but a service check named like a watch is answered here, with what
		// controls it.
		if len(opts.args) > 1 {
			cfg, code := a.loadConfig(opts)
			if cfg == nil {
				return code
			}
			for _, name := range opts.args[1:] {
				if _, _, isCheck := serviceCheckName(cfg, name); isCheck && !knownWatchName(cfg, name) {
					return a.fail(opts, unknownWatchMessage(cfg, name))
				}
			}
		}
		return a.runDaemonRefresh(ctx, opts, commandWatch+" "+commandArgRefresh, web.RefreshPath(web.APIPathWatches, opts.args[1:]...))
	case commandWatchKill:
		return a.runWatchKill(ctx, opts)
	case app.RaidControlPause, app.RaidControlResume:
		return a.runWatchRAIDControl(ctx, opts, opts.args[0])
	case commandWatchExpand:
		return a.runWatchExpand(ctx, opts)
	case commandWatchReplicationStart:
		return a.runWatchReplicationStart(ctx, opts)
	default:
		return a.commandUsageError(commandWatch, fmt.Sprintf("unknown watch subcommand %q", opts.args[0]))
	}
}

func (a App) runWatchProbe(ctx context.Context, opts options) int {
	if len(opts.args) != watchCommandTargetArgCount {
		return a.commandUsageError(commandWatch, "watch probe requires exactly one watch name")
	}
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code
	}
	entry, ok := configuredHostWatch(cfg, opts.args[1])
	if !ok {
		return a.fail(opts, fmt.Sprintf("unknown host watch %q", opts.args[1]))
	}
	checkEntry, _ := entry[config.WatchKeyCheck].(map[string]any)
	typ := fmt.Sprint(checkEntry[checks.CheckKeyType])
	if !app.ManualProbeCheckType(typ) {
		return a.fail(opts, fmt.Sprintf("watch %q (%s) does not support manual probing", opts.args[1], typ))
	}
	budget := app.WatchProbeBudget(checkEntry, app.EngineCheckTimeout(cfg), manualOperationTimeout(cfg, opts))
	probeCtx, cancel := context.WithTimeout(ctx, daemonActionTimeout(opts, budget))
	defer cancel()
	result, err := a.ProbeDaemonWatch(probeCtx, cfg, opts.args[1])
	// A failing sample comes back as a 409 carrying its graded result: print
	// it at its grade. Only a probe that produced no result is a failure of
	// the command itself.
	if err != nil && !severity.Level(result.Severity).Valid() {
		return a.fail(opts, "watch probe: "+err.Error())
	}
	if opts.json {
		writeJSON(a.Stdout, map[string]any{cliJSONKeyWatch: opts.args[1], cliJSONKeyOK: result.OK, cliJSONKeyMessage: result.Message, "readings": result.Readings, checks.CheckKeySeverity: result.Severity})
	} else {
		status := cliTextOK
		if !result.OK {
			status = severityLabel(severity.Level(result.Severity))
		}
		fmt.Fprintf(a.Stdout, "%s watch %s: %s\n", status, opts.args[1], result.Message)
		for _, reading := range result.Readings {
			printWatchReading(a.Stdout, reading)
		}
	}
	if result.OK {
		return exitSuccess
	}
	return exitNotActive
}

// probeDaemonWatch reports a 409, a sample that failed, as an error carrying
// the graded result, which runWatchProbe prints at its grade.
func (a App) probeDaemonWatch(ctx context.Context, cfg *config.Config, watch string) (web.ActionResult, error) {
	result, status, err := a.postDaemonAction(ctx, cfg, "probe", web.WatchProbePath(watch))
	if err == nil && status == http.StatusConflict {
		err = fmt.Errorf("probe failed (%d): %s", status, strings.TrimSpace(result.Message))
	}
	return result, err
}

func (a App) runWatchRAIDControl(ctx context.Context, opts options, action string) int {
	if len(opts.args) != watchCommandTargetArgCount {
		return a.commandUsageError(commandWatch, fmt.Sprintf("watch %s requires exactly one watch name", action))
	}
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code
	}
	entry, ok := configuredHostWatch(cfg, opts.args[1])
	if !ok {
		return a.fail(opts, fmt.Sprintf("unknown host watch %q", opts.args[1]))
	}
	checkEntry, _ := entry[config.WatchKeyCheck].(map[string]any)
	if fmt.Sprint(checkEntry[checks.CheckKeyType]) != checks.CheckTypeRAID {
		return a.fail(opts, fmt.Sprintf("watch %q is not a RAID watch", opts.args[1]))
	}
	control, _ := entry[config.WatchKeyRAIDControl].(map[string]any)
	if !cfgval.Bool(control[config.RAIDControlKeyPauseResume]) {
		return a.fail(opts, fmt.Sprintf("watch %q has no raid_control.pause_resume configured", opts.args[1]))
	}
	array := fmt.Sprint(checkEntry[checks.CheckKeyArray])
	if action == app.RaidControlPause && opts.confirm != array {
		return a.commandUsageError(commandWatch, "watch pause requires --confirm "+array)
	}
	restoreSIGPIPE := a.finishWithoutReader()
	defer restoreSIGPIPE()
	timeout := manualOperationTimeout(cfg, opts)
	reclaims := a.newLockReclaimLog()
	result := app.ControlRAID(ctx, cfg.Global.RuntimeDir(), array, action, timeout, reclaims.watch(opts.args[1]))
	status := accessStatusOK
	if !result.OK {
		status = accessStatusError
	}
	a.recordAccess(cfg, "watch "+action, app.WatchMonitorKey(opts.args[1]), status, result.Message)
	a.flushLockReclaims(ctx, cfg, reclaims)
	var events controlEvents
	app.ReportControlOutcome(events.subject(app.Event{Watch: opts.args[1]}), action, result.OK, result.Message)
	if err := events.recordInState(ctx, cfg); err != nil {
		return a.fail(opts, fmt.Sprintf("%s: %s, but %v", opts.args[1], result.Message, err))
	}
	if opts.json {
		writeJSON(a.Stdout, map[string]any{cliJSONKeyWatch: opts.args[1], cliJSONKeyOK: result.OK, cliJSONKeyMessage: result.Message})
	} else {
		fmt.Fprintln(a.Stdout, result.Message)
	}
	if result.OK {
		return exitSuccess
	}
	return exitBlocked
}

// manualOperationTimeout keeps manual service operations and RAID control on the
// engine.operation_timeout budget the daemon and web use, unless the operator
// explicitly supplied --timeout. prepareOptions gives every command a CLI
// default, so opts.timeout alone cannot distinguish that default from an
// operator override.
func manualOperationTimeout(cfg *config.Config, opts options) time.Duration {
	if opts.timeoutSet {
		return opts.timeout
	}
	return app.EngineOperationTimeout(cfg)
}

// withExplicitTimeout bounds everything a command does by the operator's
// --timeout; a command's default budget bounds only the steps it is meant for.
func withExplicitTimeout(ctx context.Context, opts options) (context.Context, context.CancelFunc) {
	if !opts.timeoutSet {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, opts.timeout)
}

// daemonActionTimeout bounds a request that waits for work the daemon runs under
// budget: the operator's --timeout, or that budget plus the time the daemon needs
// to answer once the work ends.
func daemonActionTimeout(opts options, budget time.Duration) time.Duration {
	if opts.timeoutSet {
		return opts.timeout
	}
	return budget + daemonActionAnswerMargin
}

func configuredHostWatch(cfg *config.Config, name string) (map[string]any, bool) {
	raw, _ := cfg.ResolveWatches()
	entry, ok := raw[name].(map[string]any)
	return entry, ok
}

// runWatchMonitor pauses (`unmonitor`) or resumes (`monitor`) a single watch by
// its name — a host watch or a service-embedded watch ("<service>:<watch>"). The
// state persists under engine.state keyed independently of any service, so
// unmonitoring a service never touches its watches and vice versa. The daemon
// reads this key live each cycle.
func (a App) runWatchMonitor(ctx context.Context, opts options, pause bool) int {
	verb := monitorVerb(pause)
	if len(opts.args) != watchCommandTargetArgCount {
		return a.commandUsageError(commandWatch, fmt.Sprintf("watch %s requires exactly one watch name", verb))
	}
	name := opts.args[1]

	cfg, code := a.loadWatchTarget(opts, name)
	if cfg == nil {
		return code
	}
	return a.applyMonitorTransition(ctx, opts, cfg, app.WatchMonitorKey(name), app.Event{Watch: name}, "watch "+verb, pause,
		func(_ *state.Store, status string) int {
			if opts.json {
				writeJSON(a.Stdout, map[string]any{cliJSONKeyWatch: name, cliJSONKeyMonitoring: status})
				return exitSuccess
			}
			a.printMonitorStatus("watch "+name, status, "")
			return exitSuccess
		},
	)
}

// unknownWatchMessage says why name is no watch. Resolution turns most of a
// service's watches (its tcp probe, its service state) into checks of that
// service, so "<service>:<check>" names something real that only the service
// controls: say so instead of calling it a typo.
func unknownWatchMessage(cfg *config.Config, name string) string {
	if service, check, ok := serviceCheckName(cfg, name); ok {
		return fmt.Sprintf("unknown watch %q: %s is a check of service %s, not a watch; it follows the service "+
			"(sermoctl monitor|unmonitor %s) and its result is in the service's panel", name, check, service, service)
	}
	return fmt.Sprintf("unknown watch %q", name)
}

// serviceCheckName splits name into a configured service and one of its
// resolved checks.
func serviceCheckName(cfg *config.Config, name string) (service, check string, ok bool) {
	return serviceEntryName(cfg, name, config.SectionChecks)
}

// serviceEntryName splits "<service>:<entry>" into a configured service and an
// entry of section in that service's resolved tree. Only a service the name
// starts with can own it, so only those resolve.
func serviceEntryName(cfg *config.Config, name, section string) (service, entry string, ok bool) {
	for _, svc := range cfg.SortedServiceNames() {
		entry, found := strings.CutPrefix(name, svc+":")
		if !found {
			continue
		}
		resolved, errs := cfg.Resolve(svc)
		if len(errs) > 0 || resolved.Tree == nil {
			continue
		}
		entries, _ := resolved.Tree[section].(map[string]any)
		if _, present := entries[entry]; present {
			return svc, entry, true
		}
	}
	return "", "", false
}

// loadWatchTarget loads the configuration and checks that name is one of its
// watches. A nil config means the command already failed with the returned
// code.
func (a App) loadWatchTarget(opts options, name string) (*config.Config, int) {
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return nil, code
	}
	if !knownWatchName(cfg, name) {
		return nil, a.fail(opts, unknownWatchMessage(cfg, name))
	}
	return cfg, exitSuccess
}

// knownWatchName reports whether name is a declared watch — a global `watches:`
// entry, or a service-embedded watch "<service>:<watch>". Used to reject typos in
// `watch monitor|unmonitor` (mirroring the web SetWatchMonitored "unknown watch"
// check) rather than silently writing an inert monitor-state key.
func knownWatchName(cfg *config.Config, name string) bool {
	if raw, _ := cfg.ResolveWatches(); raw != nil {
		if _, ok := raw[name]; ok {
			return true
		}
	}
	_, _, ok := serviceEntryName(cfg, name, config.SectionWatches)
	return ok
}

func (a App) runWatchStatus(ctx context.Context, opts options) int {
	if len(opts.args) != watchCommandTargetArgCount {
		return a.commandUsageError(commandWatch, "watch status requires exactly one watch name")
	}
	name := opts.args[1]
	cfg, code := a.loadWatchTarget(opts, name)
	if cfg == nil {
		return code
	}
	// Only the daemon observes watches. Without its answer the state is
	// unknown, never ok: a monitoring script must not read a stopped daemon
	// or a rejected token as a healthy watch.
	watchState, code := watchStateUnknown, exitRuntimeError
	detail, ok := a.FetchDaemonWatchDetail(ctx, cfg, name)
	if ok && detail.State != "" {
		watchState, code = detail.State, exitSuccess
	} else if !opts.quiet {
		fmt.Fprintf(a.Stderr, "warning: watch %s: sermod did not report its state (daemon stopped or web API unavailable)\n", name)
	}
	if opts.json {
		out := map[string]any{cliJSONKeyWatch: name, cliJSONKeyState: watchState}
		if detail.Alarm.Revision != "" {
			out["alarm"] = detail.Alarm
		}
		if detail.LastCheckedAt != "" {
			out["last_checked_at"] = detail.LastCheckedAt
		}
		if detail.NextCheckAt != "" {
			out["next_check_at"] = detail.NextCheckAt
		}
		if len(detail.Readings) > 0 {
			out["readings"] = detail.Readings
		}
		if detail.NotifyMutedUntil != "" {
			out["notify_muted_until"] = detail.NotifyMutedUntil
			out["notify_mute_from_service"] = detail.NotifyMuteFromService
		}
		writeJSON(a.Stdout, out)
		return code
	}
	fmt.Fprintf(a.Stdout, "%s state=%s\n", name, watchState)
	if detail.Alarm.Silenced {
		fmt.Fprintln(a.Stdout, "  Alarm: silenced until the watch state changes")
	}
	if until, err := time.Parse(time.RFC3339, detail.NotifyMutedUntil); err == nil {
		with := ""
		if detail.NotifyMuteFromService {
			with = " with its service"
		}
		fmt.Fprintf(a.Stdout, "  Notifications: muted%s until %s\n", with, until.Local().Format(time.DateTime))
	}
	if detail.LastCheckedAt != "" {
		fmt.Fprintf(a.Stdout, "  Last checked: %s\n", detail.LastCheckedAt)
	}
	if detail.NextCheckAt != "" {
		fmt.Fprintf(a.Stdout, "  Next check: %s\n", detail.NextCheckAt)
	}
	for _, reading := range detail.Readings {
		printWatchReading(a.Stdout, reading)
	}
	return code
}

func printWatchReading(out io.Writer, reading web.WatchReading) {
	label := reading.Label
	if label == "" {
		label = reading.Field
	}
	// A reading reports either a value or the reason it has none; an advisory
	// puts that reason in Warning rather than Error, and both read the same here.
	value := cmp.Or(reading.Warning, reading.Error, reading.Value)
	if label != "" && value != "" {
		fmt.Fprintf(out, "  %s: %s\n", label, value)
	}
}

func (a App) runWatchSilence(ctx context.Context, opts options) int {
	if len(opts.args) != watchCommandTargetArgCount {
		return a.commandUsageError(commandWatch, "watch silence requires exactly one watch name")
	}
	name := opts.args[1]
	cfg, code := a.loadWatchTarget(opts, name)
	if cfg == nil {
		return code
	}
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	detail, ok := a.FetchDaemonWatchDetail(ctx, cfg, name)
	if !ok {
		return a.fail(opts, "watch silence: sermod did not report its state")
	}
	if !detail.Alarm.Active || detail.Alarm.Revision == "" {
		return a.fail(opts, "watch silence: watch has no active alarm")
	}
	result, status, err := a.postDaemonAction(ctx, cfg, "watch silence", web.WatchSilencePath(name, detail.Alarm.Revision))
	if err != nil {
		return a.fail(opts, "watch silence: "+err.Error())
	}
	if opts.json {
		writeJSON(a.Stdout, result)
	} else {
		fmt.Fprintln(a.Stdout, result.Message)
	}
	if !result.OK || status != http.StatusOK {
		return exitBlocked
	}
	return exitSuccess
}
