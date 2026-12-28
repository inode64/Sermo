package cli

import (
	"context"
	"fmt"

	"sermo/internal/checks"
)

// runPreflight resolves a service and runs the prepared operation engine's
// canonical preflight pipeline. A required check failure exits 1.
func (a App) runPreflight(ctx context.Context, opts options) int {
	cfg, service, resolved, code := a.resolveServiceCommand(opts, commandPreflight)
	if code != exitSuccess {
		return code
	}

	ctx, cancel := withExplicitTimeout(ctx, opts)
	defer cancel()
	session, err := a.newOperationSession(ctx, opts, cfg, nil)
	if err != nil {
		return a.fail(opts, err.Error())
	}
	prepared, err := session.prepare(ctx, service, resolved)
	if err != nil {
		return a.fail(opts, fmt.Sprintf("control target failed: %v", err))
	}

	checksCtx, cancelChecks := context.WithTimeout(ctx, prepared.runtime.Engine.OperationTimeout)
	defer cancelChecks()
	outcome := prepared.runtime.Engine.Preflight(checksCtx)

	if opts.json {
		writeJSON(a.Stdout, map[string]any{cliJSONKeyService: service, cliJSONKeyOK: outcome.OK, cliJSONKeyChecks: outcome.Results})
	} else {
		a.printPreflight(service, outcome)
	}

	if outcome.OK {
		return exitSuccess
	}
	return exitNotActive
}

func (a App) printPreflight(service string, outcome checks.Outcome) {
	overall := cliTextOK
	if !outcome.OK {
		overall = cliTextFail
	}
	if len(outcome.Results) == 0 {
		fmt.Fprintf(a.Stdout, "preflight %s: %s (no checks)\n", service, overall)
		return
	}
	fmt.Fprintf(a.Stdout, "preflight %s: %s\n", service, overall)
	for _, r := range outcome.Results {
		tag := cliTextOK
		switch {
		case r.OK:
		case r.Optional:
			tag = cliTextWarn // does not block the operation
		case r.Severity.Advisory():
			// A required check blocks whatever its grade: never label a
			// blocker as a warning.
			tag = cliTextFail
		default:
			tag = severityLabel(r.Severity)
		}
		fmt.Fprintf(a.Stdout, "  %-4s %s: %s\n", tag, r.Check, r.Message)
	}
}
