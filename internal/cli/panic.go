package cli

import (
	"context"
	"fmt"
	"strings"

	sermoapp "sermo/internal/app"
	"sermo/internal/state"
)

// runPanic enables, disables or reports the daemon-wide panic mode. While panic
// mode is on the daemon keeps monitoring (so status stays visible) but suspends
// hooks, alerts and automatic remediation. The flag lives in the persistent
// store under engine.state, so it survives daemon restarts and the daemon picks
// up the change within a second — no running web UI is required.
func (a App) runPanic(ctx context.Context, opts options) int {
	sub := ""
	if len(opts.args) > 0 {
		sub = strings.ToLower(opts.args[0])
	}
	if len(opts.args) > 1 {
		return a.commandUsageError(commandPanic, "panic takes at most one argument: on, off or status")
	}

	var set, on bool
	switch sub {
	case commandPanicOn:
		set, on = true, true
	case commandPanicOff:
		set, on = true, false
	case "", commandStatus:
		set = false
	default:
		return a.commandUsageError(commandPanic, fmt.Sprintf("unknown panic argument %q (use on, off or status)", sub))
	}

	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code
	}

	return withStateStore(ctx, cfg, func(err error) int {
		return a.fail(opts, fmt.Sprintf("panic failed: %v", err))
	}, func(store *state.Store) int {
		if set {
			cmd := "panic off"
			if on {
				cmd = "panic on"
			}
			var events controlEvents
			if _, err := sermoapp.ApplyPanicRequest(store, on, state.SourceCLI, events.subject(sermoapp.Event{})); err != nil {
				a.recordAccess(cfg, cmd, "", accessStatusError, err.Error())
				_ = events.record(ctx, store)
				return a.fail(opts, err.Error())
			}
			a.recordAccess(cfg, cmd, "", accessStatusOK, "")
			if err := events.record(ctx, store); err != nil {
				return a.fail(opts, fmt.Sprintf("%s applied, but %v", cmd, err))
			}
		}

		rec, found, err := store.Panic()
		if err != nil {
			return a.fail(opts, fmt.Sprintf("panic failed: %v", err))
		}
		a.reportPanic(opts, rec, found)
		return exitSuccess
	})
}

func (a App) reportPanic(opts options, rec state.GlobalRecord, found bool) {
	enabled := found && rec.On
	changedAt := recordChangedAt(rec.UpdatedAt)
	if opts.json {
		payload := map[string]any{cliJSONKeyPanic: enabled}
		if found {
			if rec.Source != "" {
				payload[cliJSONKeyPanicSource] = rec.Source
			}
			if changedAt != "" {
				payload[cliJSONKeyPanicChanged] = changedAt
			}
		}
		writeJSON(a.Stdout, payload)
		return
	}
	modeLine := commandPanicOff
	if enabled {
		modeLine = "on (hooks, alerts and automatic remediation suspended)"
	}
	suffix := ""
	if found {
		suffix = metaSuffix(rec.Source, changedAt)
	}
	fmt.Fprintf(a.Stdout, "panic mode: %s%s\n", modeLine, suffix)
}
