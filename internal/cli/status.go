package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"sermo/internal/app"
	"sermo/internal/config"
	"sermo/internal/control"
	"sermo/internal/hostfs"
	"sermo/internal/servicemgr"
)

func (a App) runBackend(ctx context.Context, opts options) int {
	if len(opts.args) > 0 {
		return a.commandUsageError(opts.command, opts.command+" takes no arguments")
	}
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()

	backend, err := a.Detector.Detect(ctx, opts.backend)
	if err != nil {
		return a.fail(opts, fmt.Sprintf("backend detection failed: %v", err))
	}

	if opts.json {
		writeJSON(a.Stdout, map[string]string{cliJSONKeyBackend: string(backend)})
		return exitSuccess
	}

	fmt.Fprintln(a.Stdout, backend)
	return exitSuccess
}

func (a App) runStatus(ctx context.Context, opts options) int {
	if code := a.requireSingleServiceName(opts.service() != "", len(opts.args), commandStatus, commandStatus); code != exitSuccess {
		return code
	}

	ctx, cancel := withExplicitTimeout(ctx, opts)
	defer cancel()
	cfg := a.statusConfig(opts)
	status, service, configured, code := a.serviceStatus(ctx, opts, cfg)
	if code != exitSuccess {
		return code
	}

	mon := serviceMonitorState(ctx, cfg, service, configured)
	displayState := a.serviceDisplayState(ctx, cfg, service, status, mon)
	if opts.json {
		writeJSON(a.Stdout, statusToJSON(status, mon, displayState))
		return exitSuccess
	}

	fmt.Fprintf(a.Stdout, "%s state=%s backend=%s service=%s%s\n",
		status.Service, displayState.State, status.Backend, status.Unit, metaSuffix(mon.Source, mon.ChangedAt))
	if displayState.Reason != "" {
		fmt.Fprintf(a.Stdout, "  reason: %s\n", displayState.Reason)
	}
	if displayState.PendingSince != "" {
		fmt.Fprintf(a.Stdout, "  restart pending since: %s\n", displayState.PendingSince)
	}
	if displayState.HeldBy != "" {
		fmt.Fprintf(a.Stdout, "  restart held by: %s\n", displayState.HeldBy)
	}
	if !mon.MutedUntil.IsZero() {
		fmt.Fprintf(a.Stdout, "  %s%s\n", app.NotificationMuteMessage(mon.MutedUntil, true), metaSuffix(mon.MuteSource, ""))
	}
	for _, failing := range displayState.Failing {
		fmt.Fprintf(a.Stdout, "  %s\n", failing)
	}
	return exitSuccess
}

func (a App) runIsActive(ctx context.Context, opts options) int {
	if code := a.requireSingleServiceName(opts.service() != "", len(opts.args), commandIsActive, commandIsActive); code != exitSuccess {
		return code
	}

	ctx, cancel := withExplicitTimeout(ctx, opts)
	defer cancel()
	cfg := a.statusConfig(opts)
	status, service, configured, code := a.serviceStatus(ctx, opts, cfg)
	if code != exitSuccess {
		return code
	}

	switch {
	case opts.json:
		mon := serviceMonitorState(ctx, cfg, service, configured)
		writeJSON(a.Stdout, statusToJSON(status, mon, a.serviceDisplayState(ctx, cfg, service, status, mon)))
	case !opts.quiet:
		fmt.Fprintln(a.Stdout, status.Status)
	}

	if status.Status == servicemgr.StatusActive {
		return exitSuccess
	}
	return exitNotActive
}

// serviceStatus resolves the backend, builds a manager and queries the service.
// On any failure it reports the error and returns a non-success exit code.
func (a App) serviceStatus(ctx context.Context, opts options, cfg *config.Config) (servicemgr.ServiceStatus, string, bool, int) {
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()

	dependencies, err := a.controlDependenciesFor(ctx, opts.backend)
	if err != nil {
		a.reportError(opts, err.Error())
		return servicemgr.ServiceStatus{}, "", false, exitRuntimeError
	}

	service := opts.service()
	configured := false
	// Only Unit and Manager are read below; the config branch replaces the whole
	// target when it resolves one, so setting Backend here would never be seen.
	target := control.Target{Unit: service, Manager: dependencies.manager}
	if cfg != nil {
		if canonical, ok := cfg.CanonicalServiceName(service); ok {
			configured = true
			service = canonical
			resolved, errs := cfg.Resolve(service)
			if len(errs) > 0 {
				a.reportError(opts, fmt.Sprintf("config resolve failed: %v", errs[0]))
				return servicemgr.ServiceStatus{}, "", false, exitConfigInvalid
			}
			target, err = a.resolveControlTarget(ctx, opts, service, resolved.Tree, dependencies.backend, dependencies.manager, dependencies.resolver)
			if err != nil {
				a.reportError(opts, fmt.Sprintf("control target failed: %v", err))
				return servicemgr.ServiceStatus{}, "", false, exitRuntimeError
			}
		} else if len(cfg.Services) > 0 {
			a.reportError(opts, fmt.Sprintf(cliUnknownServiceFormat, service))
			return servicemgr.ServiceStatus{}, "", false, exitRuntimeError
		}
	}

	status, err := target.Manager.Status(ctx, target.Unit)
	if err != nil {
		a.reportError(opts, fmt.Sprintf("status query failed: %v", err))
		return servicemgr.ServiceStatus{}, "", false, exitRuntimeError
	}
	return status, service, configured, exitSuccess
}

// statusConfig loads the optional config once. Status still works for a direct
// service unit when the config is absent or invalid. An existing config that
// fails to load is announced on stderr: the name is then treated as a raw init
// unit, so a configured alias would otherwise read inactive with no reason.
func (a App) statusConfig(opts options) *config.Config {
	path := opts.globalPath()
	cfg, err := a.LoadConfig(path)
	if err != nil {
		if _, statErr := hostfs.Stat(path); !errors.Is(statErr, fs.ErrNotExist) && !opts.quiet {
			fmt.Fprintf(a.Stderr, "warning: config not loaded, treating %s as an init unit: %v\n", opts.service(), err)
		}
		return nil
	}
	return cfg
}

func (a App) resolveControlTarget(ctx context.Context, opts options, service string, tree map[string]any, backend servicemgr.Backend, manager servicemgr.Manager, resolver servicemgr.UnitResolver) (control.Target, error) {
	target, warning := control.ResolveWithFallback(ctx, service, tree, backend, manager, resolver)
	if warning == "" {
		return target, nil
	}
	if target.Unit == "" {
		return control.Target{}, errors.New(warning)
	}
	if !opts.quiet {
		fmt.Fprintf(a.Stderr, "warning: service %s: %s\n", service, warning)
	}
	return target, nil
}

type statusJSON struct {
	Service          string   `json:"service"`
	State            string   `json:"state"`
	Backend          string   `json:"backend"`
	Status           string   `json:"status"`
	Unit             string   `json:"unit"`
	Paused           bool     `json:"paused"`
	MonitorSource    string   `json:"monitor_source,omitempty"`
	MonitorChangedAt string   `json:"monitor_changed_at,omitempty"`
	StateReason      string   `json:"state_reason,omitempty"`
	RestartSince     string   `json:"restart_pending_since,omitempty"`
	RestartHeldBy    string   `json:"restart_held_by,omitempty"`
	FailingChecks    []string `json:"failing_checks,omitempty"`
	NotifyMutedUntil string   `json:"notify_muted_until,omitempty"`
	NotifyMuteSource string   `json:"notify_mute_source,omitempty"`
}

func statusToJSON(status servicemgr.ServiceStatus, mon monitorView, displayState DaemonServiceState) statusJSON {
	out := statusJSON{
		Service:       status.Service,
		State:         displayState.State,
		StateReason:   displayState.Reason,
		RestartSince:  displayState.PendingSince,
		RestartHeldBy: displayState.HeldBy,
		FailingChecks: displayState.Failing,
		Backend:       string(status.Backend),
		Status:        string(status.Status),
		Unit:          status.Unit,
		Paused:        mon.Paused,
	}
	if mon.Paused {
		out.MonitorSource = mon.Source
		out.MonitorChangedAt = mon.ChangedAt
	}
	if !mon.MutedUntil.IsZero() {
		out.NotifyMutedUntil = mon.MutedUntil.UTC().Format(time.RFC3339)
		out.NotifyMuteSource = mon.MuteSource
	}
	return out
}
