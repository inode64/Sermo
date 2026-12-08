package operation

import (
	"context"
	"fmt"

	"sermo/internal/servicemgr"
)

// Native init must still have the unit before a restart can stop its running
// processes or reconciliation can remove survivors. Other backends own their
// target-existence contract, including Docker's explicit create path.
func (e Engine) checkPrimaryUnit(ctx context.Context, p plan, result *Result) bool {
	if !p.start {
		return true
	}
	probe, ok := e.Manager.(servicemgr.UnitPresence)
	if !ok {
		return true
	}
	present, err := probe.UnitExists(ctx, e.Unit)
	if err != nil {
		result.Status = ResultBlocked
		result.Message = fmt.Sprintf("query primary unit %s before %s: %v", e.Unit, result.Action, err)
		return false
	}
	if !present {
		result.Status = ResultBlocked
		result.Message = fmt.Sprintf("primary unit %s is missing; cannot %s", e.Unit, result.Action)
		return false
	}
	return true
}

// unitGone reports a native unit the init system positively no longer has. A
// unit removed while its service ran reads unknown, not inactive, once stopped:
// with its processes proven gone that is a completed stop. A failed query
// proves nothing.
func (e Engine) unitGone(ctx context.Context, status servicemgr.ServiceStatus) bool {
	if status.Status != servicemgr.StatusUnknown {
		return false
	}
	probe, ok := e.Manager.(servicemgr.UnitPresence)
	if !ok {
		return false
	}
	present, err := probe.UnitExists(ctx, e.Unit)
	return err == nil && !present
}
