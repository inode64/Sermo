package app

import (
	"context"

	"sermo/internal/checks"
	"sermo/internal/web"
)

func preflightToWeb(out checks.Outcome) web.PreflightResult {
	res := web.PreflightResult{OK: out.OK}
	for _, r := range out.Results {
		res.Checks = append(res.Checks, web.Check{
			Name:     r.Check,
			OK:       r.OK,
			Optional: r.Optional,
			Message:  r.Message,
			Ran:      true,
		})
	}
	return res
}

// Preflight runs a service's preflight checks on demand (parity with
// `sermoctl preflight SERVICE`), within the deadline an operation gives them:
// a config test may declare a timeout far above engine.default_timeout.
func (b *WebBackend) Preflight(ctx context.Context, name string) (web.PreflightResult, bool) {
	e := b.entries[name]
	if e == nil {
		return web.PreflightResult{}, false
	}
	if e.disabled {
		return web.PreflightResult{}, false
	}
	if e.engine.Preflight == nil {
		return web.PreflightResult{OK: true}, true
	}
	ctx, cancel := context.WithTimeout(ctx, e.engine.OperationTimeout)
	defer cancel()
	return preflightToWeb(e.engine.Preflight(ctx)), true
}
