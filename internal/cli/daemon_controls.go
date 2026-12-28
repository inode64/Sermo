package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"sermo/internal/app"
	"sermo/internal/cfgval"
	"sermo/internal/config"
	"sermo/internal/web"
)

const (
	// commandWatchExpand is `sermoctl watch expand WATCH [--by SIZE]`.
	commandWatchExpand = "expand"
	// commandWatchReplicationStart is `sermoctl watch replication-start WATCH`.
	commandWatchReplicationStart = "replication-start"
	// commandMountAlert is `sermoctl mount alert TARGET`.
	commandMountAlert = "alert"
	// commandButton is `sermoctl button SERVICE BUTTON`.
	commandButton = "button"
	// buttonArgCount is `SERVICE BUTTON`.
	buttonArgCount = 2
)

// The commands below are the dashboard's controls from the command line. Each
// asks the daemon, which owns the control: it applies the same admin, lock and
// identity gates as for the dashboard and records the same event.

// runWatchExpand grows a storage watch's volume now, by then.expand.by or by
// the --by size within expand_control.max. The daemon caps the growth to the
// free space of the volume group or thin pool.
func (a App) runWatchExpand(ctx context.Context, opts options) int {
	if len(opts.args) != watchCommandTargetArgCount {
		return a.commandUsageError(commandWatch, "watch expand requires exactly one watch name")
	}
	name := opts.args[1]
	if opts.expandBy != "" {
		if _, ok := cfgval.PositiveByteSize(opts.expandBy); !ok {
			return a.commandUsageError(commandWatch, fmt.Sprintf("--by %q must be a positive size with a K/M/G/T suffix (e.g. 10G)", opts.expandBy))
		}
	}
	cfg, code := a.loadWatchTarget(opts, name)
	if cfg == nil {
		return code
	}
	payload := map[string]any{cliJSONKeyWatch: name}
	if opts.expandBy != "" {
		payload[cliJSONKeyBy] = opts.expandBy
	}
	return a.runDaemonControl(ctx, opts, cfg, commandWatch+" "+commandWatchExpand, "expand "+name,
		web.WatchExpandPath(name, opts.expandBy), payload)
}

// runWatchReplicationStart starts the replication a replication watch with
// replication_control.start reports stopped.
func (a App) runWatchReplicationStart(ctx context.Context, opts options) int {
	if len(opts.args) != watchCommandTargetArgCount {
		return a.commandUsageError(commandWatch, "watch replication-start requires exactly one watch name")
	}
	name := opts.args[1]
	cfg, code := a.loadWatchTarget(opts, name)
	if cfg == nil {
		return code
	}
	return a.runDaemonControl(ctx, opts, cfg, commandWatch+" "+commandWatchReplicationStart, "start replication of "+name,
		web.WatchReplicationStartPath(name), map[string]any{cliJSONKeyWatch: name})
}

// runMountAlert sends a console message to the logged-in users whose processes
// keep a configured mount busy, before an umount.
func (a App) runMountAlert(ctx context.Context, opts options) int {
	if len(opts.args) != mountCommandTargetArgCount {
		return a.commandUsageError(commandMount, "mount alert requires exactly one mount name or path")
	}
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code
	}
	name := opts.args[1]
	if filepath.IsAbs(name) {
		byPath, errs := cfg.StorageNameByPath(name)
		if len(errs) > 0 {
			a.printIssues(opts, scopedIssues("mount "+name, errs))
			return exitConfigInvalid
		}
		if byPath == "" {
			return a.fail(opts, "mount alert: no storage watch with a mount block owns "+name)
		}
		name = byPath
	}
	spec, code := a.configuredMountSpec(opts, cfg, name)
	if code != exitSuccess {
		return code
	}
	return a.runDaemonControl(ctx, opts, cfg, commandMount+" "+commandMountAlert, "alert users of "+spec.Name,
		web.MountAlertPath(spec.Name), map[string]any{cliJSONKeyMount: spec.Name, cliJSONKeyPath: spec.Path})
}

// runButton runs one operator button of a service, as the service panel's
// button does.
func (a App) runButton(ctx context.Context, opts options) int {
	if len(opts.args) != buttonArgCount {
		return a.commandUsageError(commandButton, "button requires SERVICE BUTTON")
	}
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code
	}
	service, code := a.canonicalService(opts, cfg, opts.args[0])
	if code != exitSuccess {
		return code
	}
	button := opts.args[1]
	budget, found := app.ButtonBudget(cfg, service, button, manualOperationTimeout(cfg, opts))
	if !found {
		return a.fail(opts, fmt.Sprintf("service %q has no button %q configured", service, button))
	}
	return a.runDaemonControlWithin(ctx, opts, cfg, budget,
		commandButton, fmt.Sprintf("button %s of %s", button, service),
		web.ServiceButtonPath(service, button), map[string]any{cliJSONKeyService: service, cliJSONKeyButton: button})
}

// runDaemonControl posts one control to the daemon within the manual operation
// budget and reports its outcome: label names the request in errors, subject
// the target in the result line, payload the target in --json.
func (a App) runDaemonControl(ctx context.Context, opts options, cfg *config.Config, label, subject, path string, payload map[string]any) int {
	return a.runDaemonControlWithin(ctx, opts, cfg, manualOperationTimeout(cfg, opts), label, subject, path, payload)
}

// runDaemonControlWithin is runDaemonControl for a control the daemon may work
// on for budget.
func (a App) runDaemonControlWithin(ctx context.Context, opts options, cfg *config.Config, budget time.Duration, label, subject, path string, payload map[string]any) int {
	opCtx, cancel := context.WithTimeout(ctx, daemonActionTimeout(opts, budget))
	defer cancel()
	result, status, err := a.postDaemonAction(opCtx, cfg, label, path)
	if err != nil {
		return a.fail(opts, label+": "+err.Error())
	}
	if opts.json {
		payload[cliJSONKeyOK] = result.OK
		payload[cliJSONKeyMessage] = result.Message
		writeJSON(a.Stdout, payload)
	} else {
		mark := cliTextOK
		if !result.OK {
			mark = cliTextFail
		}
		fmt.Fprintf(a.Stdout, "%s %s: %s\n", mark, subject, result.Message)
	}
	return daemonActionExit(result, status)
}
