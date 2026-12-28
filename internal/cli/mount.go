package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"sermo/internal/app"
	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/locks"
	"sermo/internal/mountctl"
	"sermo/internal/state"
)

const mountCommandTargetArgCount = 2

func (a App) runMount(ctx context.Context, opts options) int {
	if len(opts.args) == 0 {
		return a.commandUsageError(commandMount, "mount requires a target, or subcommand status/list/alert")
	}
	switch opts.args[0] {
	case commandMountAlert:
		return a.runMountAlert(ctx, opts)
	case commandMountList:
		if len(opts.args) > 1 {
			return a.commandUsageError(commandMount, "mount list takes no arguments")
		}
		return a.runMountList(opts)
	case commandStatus:
		if len(opts.args) != mountCommandTargetArgCount {
			return a.commandUsageError(commandMount, "mount status requires exactly one mount name or path")
		}
		return a.runMountStatus(opts, opts.args[1])
	default:
		if len(opts.args) > 1 {
			return a.commandUsageError(commandMount, "mount takes exactly one target")
		}
		return a.runMountAcquire(ctx, opts, opts.args[0])
	}
}

func (a App) runUmount(ctx context.Context, opts options) int {
	if len(opts.args) == 0 {
		return a.commandUsageError(commandUmount, "umount requires a mount name or path")
	}
	if len(opts.args) > 1 {
		return a.commandUsageError(commandUmount, "umount takes exactly one mount name or path")
	}
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code
	}
	return a.runMountOperation(ctx, opts, cfg, opts.args[0], mountctl.ActionUmount, func(c mountctl.Controller, spec mountctl.Spec) (mountctl.Result, error) {
		return c.ReleaseWithOptions(ctx, spec, mountctl.ReleaseOptions{
			AllowForce:   opts.force,
			AllowLazy:    opts.lazy,
			KillBlockers: opts.kill,
		})
	})
}

func (a App) runMountAcquire(ctx context.Context, opts options, target string) int {
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code
	}
	return a.runMountOperation(ctx, opts, cfg, target, mountctl.ActionMount, func(c mountctl.Controller, spec mountctl.Spec) (mountctl.Result, error) {
		return c.Acquire(ctx, spec)
	})
}

// runMountOperation runs one mount or umount of target: it audits any stale
// mount lock the controller reclaims, keeps the storage watch's monitoring in
// step with the outcome and prints the result.
func (a App) runMountOperation(ctx context.Context, opts options, cfg *config.Config, target, action string, run func(mountctl.Controller, mountctl.Spec) (mountctl.Result, error)) int {
	spec, code := a.mountSpec(opts, cfg, target)
	if code != exitSuccess {
		return code
	}
	restoreSIGPIPE := a.finishWithoutReader()
	defer restoreSIGPIPE()
	controller := a.mountController(cfg, opts)
	reclaims := a.newLockReclaimLog()
	controller.OnLockReclaimed = reclaims.mount
	res, err := run(controller, spec)
	a.recordMountAccess(cfg, opts, target, action, res, err)
	a.flushLockReclaims(ctx, cfg, reclaims)
	a.syncStorageMountMonitoring(ctx, cfg, spec.Name, action, app.StorageMountChanged(action, res, err))
	return a.printMountResult(opts, res, err)
}

// recordMountAccess records the request with its escalation flags: whether an
// umount could signal processes is what the access log is read for.
func (a App) recordMountAccess(cfg *config.Config, opts options, target, action string, res mountctl.Result, err error) {
	flags := slices.DeleteFunc(slices.Clone(opts.given), func(flag string) bool { return slices.Contains(globalFlags(), flag) })
	command := strings.Join(append([]string{action}, flags...), " ")
	if err != nil {
		a.recordAccess(cfg, command, target, accessStatusError, err.Error())
		return
	}
	a.recordAccess(cfg, command, target, accessStatusOK, res.Message)
}

func (a App) runMountStatus(opts options, target string) int {
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code
	}
	spec, code := a.mountSpec(opts, cfg, target)
	if code != exitSuccess {
		return code
	}
	status, err := a.mountController(cfg, opts).ReadStatus(spec)
	if err != nil {
		return a.fail(opts, err.Error())
	}
	if opts.json {
		writeJSON(a.Stdout, status)
		return exitSuccess
	}
	fmt.Fprintf(a.Stdout, "name: %s\npath: %s\nmounted: %t\nrefcount: %d\nstate: %s\n",
		status.Name, status.Path, status.Mounted, status.Refcount, status.State)
	return exitSuccess
}

func (a App) runMountList(opts options) int {
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code
	}
	controller := a.mountController(cfg, opts)
	// A mount that cannot be listed is reported and sets the exit code; it never
	// reads as absent, and the others still list.
	mounts, errs := cfg.StorageMounts()
	for _, msg := range errs {
		fmt.Fprintln(a.Stderr, msg)
		code = exitConfigInvalid
	}
	// Non-nil so `mount list --json` prints [] rather than null with no mounts.
	statuses := make([]mountctl.Status, 0, len(mounts))
	for _, resolved := range mounts {
		status, err := controller.ReadStatus(mountctl.SpecFromStorageTree(resolved.Name, resolved.Tree))
		if err != nil {
			fmt.Fprintf(a.Stderr, "mount %s: %v\n", resolved.Name, err)
			code = max(code, exitRuntimeError)
			continue
		}
		statuses = append(statuses, status)
	}
	if opts.json {
		writeJSON(a.Stdout, statuses)
		return code
	}
	if len(statuses) == 0 && code == exitSuccess {
		fmt.Fprintln(a.Stdout, "no configured mounts")
	}
	for _, st := range statuses {
		fmt.Fprintf(a.Stdout, "%s path=%s mounted=%t refcount=%d state=%s\n", st.Name, st.Path, st.Mounted, st.Refcount, st.State)
	}
	return code
}

func (a App) mountSpec(opts options, cfg *config.Config, target string) (mountctl.Spec, int) {
	if filepath.IsAbs(target) {
		name, errs := cfg.StorageNameByPath(target)
		if name != "" {
			return a.configuredMountSpec(opts, cfg, name)
		}
		// A watch that did not expand may own target; an ephemeral spec would
		// keep a second refcount and lock for a configured mount.
		if len(errs) > 0 {
			a.printIssues(opts, scopedIssues("mount "+target, errs))
			return mountctl.Spec{}, exitConfigInvalid
		}
		return mountctl.EphemeralSpec(target), exitSuccess
	}
	return a.configuredMountSpec(opts, cfg, target)
}

func (a App) configuredMountSpec(opts options, cfg *config.Config, name string) (mountctl.Spec, int) {
	spec, errs, hasMount := mountctl.ResolveConfiguredSpec(cfg, name)
	if len(errs) > 0 {
		a.printIssues(opts, scopedIssues("watch "+name, errs))
		return mountctl.Spec{}, exitConfigInvalid
	}
	if !hasMount {
		a.reportError(opts, fmt.Sprintf("storage watch %q has no mount block", name))
		return mountctl.Spec{}, exitRuntimeError
	}
	return spec, exitSuccess
}

func (a App) mountController(cfg *config.Config, opts options) mountctl.Controller {
	lookup := app.EngineUserLookup(cfg, a.Runner)
	if a.MountController != nil {
		c := a.MountController(cfg)
		if c.CommandTimeout <= 0 && opts.timeoutSet {
			c.CommandTimeout = opts.timeout
		}
		if c.ResolveUser == nil {
			c.ResolveUser = lookup.ResolveUser
		}
		if c.UserLookup == nil {
			c.UserLookup = lookup
		}
		return c
	}
	commandTimeout := opts.timeout
	if !opts.timeoutSet {
		commandTimeout = 0
	}
	return mountctl.Controller{Runtime: cfg.Global.RuntimeDir(), Runner: a.Runner, ResolveUser: lookup.ResolveUser, UserLookup: lookup, CommandTimeout: commandTimeout}
}

func (a App) syncStorageMountMonitoring(ctx context.Context, cfg *config.Config, storage, action string, resultOK bool) {
	monitorMode, disabled, ok := storageMountWatchConfig(cfg, storage)
	if !ok {
		return
	}
	_ = withStateStore(ctx, cfg, func(err error) int {
		msg := fmt.Sprintf("storage mount monitoring unavailable: %v", err)
		fmt.Fprintf(a.Stderr, cliWarningFormat, msg)
		a.recordAccess(cfg, action+"-monitor", storage, accessStatusError, msg)
		return 0
	}, func(store *state.Store) int {
		change, err := app.SyncStorageMountMonitoring(store, storage, action, resultOK, monitorMode, disabled, state.SourceCLIMountUmount, state.SourceCLI)
		a.recordManualMonitorChange(ctx, store, app.Event{Watch: storage}, action, change, err)
		if err != nil {
			msg := err.Error()
			fmt.Fprintf(a.Stderr, cliWarningFormat, msg)
			a.recordAccess(cfg, action+"-monitor", storage, accessStatusError, msg)
			return 0
		}
		if change.Changed {
			a.recordAccess(cfg, change.Action, storage, accessStatusOK, change.Message)
		}
		return 0
	})
}

func storageMountWatchConfig(cfg *config.Config, storage string) (monitorMode string, disabled, ok bool) {
	resolved, errs := cfg.ResolveStorage(storage)
	if len(errs) > 0 || resolved.Tree == nil {
		return "", false, false
	}
	watches, _ := cfg.ResolveWatches()
	entry, _ := watches[storage].(map[string]any)
	if entry == nil {
		return "", false, false
	}
	check, _ := entry[config.WatchKeyCheck].(map[string]any)
	if cfgval.AsString(check[checks.CheckKeyType]) != checks.CheckTypeStorage {
		return "", false, false
	}
	return config.MonitorMode(entry), cfgval.Disabled(entry), true
}

func (a App) printMountResult(opts options, res mountctl.Result, err error) int {
	if opts.json {
		if err != nil && res.Name == "" {
			writeJSON(a.Stdout, map[string]string{cliJSONKeyError: err.Error()})
		} else {
			writeJSON(a.Stdout, res)
		}
		return mountExitCode(err)
	}
	if err != nil && res.Name == "" {
		fmt.Fprintln(a.Stderr, err)
		return mountExitCode(err)
	}
	if res.Message != "" {
		fmt.Fprintf(a.Stdout, "%s: %s", res.Name, res.Message)
	} else {
		fmt.Fprintf(a.Stdout, "%s: %s %s", res.Name, res.Action, res.Status)
	}
	fmt.Fprintf(a.Stdout, ", refcount=%d", res.Refcount)
	if res.Forced {
		fmt.Fprint(a.Stdout, ", forced=true")
	}
	if res.Lazy {
		fmt.Fprint(a.Stdout, ", lazy=true")
	}
	fmt.Fprintln(a.Stdout)
	for _, p := range res.Blockers {
		key, value := processDisplayField(p)
		fmt.Fprintf(a.Stdout, "  blocker pid=%d %s=%s\n", p.PID, key, value)
	}
	return mountExitCode(err)
}

func mountExitCode(err error) int {
	if err == nil {
		return exitSuccess
	}
	if _, ok := errors.AsType[*locks.HeldError](err); ok {
		return exitBlocked
	}
	return exitRuntimeError
}
