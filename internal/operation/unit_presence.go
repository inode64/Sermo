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
