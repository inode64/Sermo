package operation

import (
	"context"
	"errors"
	"testing"

	"sermo/internal/servicemgr"
)

type primaryPresenceManager struct {
	*fakeManager
	present bool
	err     error
}

func (m *primaryPresenceManager) UnitExists(context.Context, string) (bool, error) {
	return m.present, m.err
}

func TestMissingPrimaryUnitBlocksBeforeMutation(t *testing.T) {
	for _, action := range []string{actionStart, actionRestart, ActionRepair} {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "missing"},
			{name: "denied", err: errors.New("permission denied")},
			{name: "timeout", err: context.DeadlineExceeded},
		} {
			t.Run(action+"/"+tc.name, func(t *testing.T) {
				h := defaultHarness()
				e := h.engine()
				e.Manager = &primaryPresenceManager{fakeManager: h.mgr, err: tc.err}
				e.RepairStalePIDFiles = func(context.Context) ([]string, error) {
					t.Fatal("repair mutated a service without its unit")
					return nil, nil
				}
				result := e.Do(t.Context(), action)
				if result.Status != ResultBlocked || len(h.mgr.calls) != 0 || h.discoverCalls != 0 {
					t.Fatalf("result=%+v calls=%v discoveries=%d", result, h.mgr.calls, h.discoverCalls)
				}
				if h.released != 1 || len(h.emitted) != 1 {
					t.Fatalf("releases=%d audit=%d", h.released, len(h.emitted))
				}
			})
		}
	}
}

func TestPrimaryUnitPresenceAllowsRestartAndExplicitStop(t *testing.T) {
	for _, action := range []string{actionRestart, actionStop} {
		t.Run(action, func(t *testing.T) {
			h := defaultHarness()
			e := h.engine()
			e.Manager = &primaryPresenceManager{fakeManager: h.mgr, present: action == actionRestart}
			result := e.Do(t.Context(), action)
			if !result.OK() || !h.mgr.did("stop mysqld") {
				t.Fatalf("result=%+v calls=%v", result, h.mgr.calls)
			}
		})
	}
}

// goneUnitManager is systemd after a running service's unit file was removed:
// active until the stop, then is-active=inactive with LoadState=not-found,
// which the systemd manager reports as unknown.
type goneUnitManager struct {
	*fakeManager
	present     bool
	presenceErr error
	resetErr    error
}

func (m *goneUnitManager) UnitExists(context.Context, string) (bool, error) {
	return m.present, m.presenceErr
}

func (m *goneUnitManager) Status(ctx context.Context, s string) (servicemgr.ServiceStatus, error) {
	if m.stopped {
		return servicemgr.ServiceStatus{Status: servicemgr.StatusUnknown}, nil
	}
	return m.fakeManager.Status(ctx, s)
}

func (m *goneUnitManager) ResetState(_ context.Context, s string) error {
	m.calls = append(m.calls, "reset "+s)
	return m.resetErr
}

func TestRemovedUnitResetRequiresPositiveAbsence(t *testing.T) {
	for _, tc := range []struct {
		name        string
		present     bool
		presenceErr error
		wantOK      bool
	}{
		{name: "removed script", wantOK: true},
		{name: "existing unit", present: true},
		{name: "unreadable unit", presenceErr: errors.New("permission denied")},
		{name: "query timeout", presenceErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := defaultHarness()
			e := h.engine()
			e.Manager = &goneUnitManager{
				fakeManager: h.mgr, present: tc.present, presenceErr: tc.presenceErr,
				resetErr: errors.New("init script unavailable"),
			}
			result := e.Do(t.Context(), actionStop)
			if result.OK() != tc.wantOK || !h.mgr.did("reset mysqld") {
				t.Fatalf("result=%+v calls=%v, want success=%v", result, h.mgr.calls, tc.wantOK)
			}
		})
	}
}

func TestExplicitStopOfARemovedUnitSucceeds(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	e.Manager = &goneUnitManager{fakeManager: h.mgr}
	result := e.Do(t.Context(), actionStop)
	if !h.mgr.did("stop mysqld") || !result.OK() {
		t.Fatalf("result=%+v calls=%v, want a completed stop", result, h.mgr.calls)
	}
}

func TestIfRunningSkipsAPositivelyAbsentUnit(t *testing.T) {
	h := defaultHarness()
	h.mgr.stopped = true
	e := h.engine()
	e.IfRunning = true
	e.Manager = &goneUnitManager{fakeManager: h.mgr}
	if result := e.Do(t.Context(), actionStop); result.Status != ResultSkipped {
		t.Fatalf("result=%+v, want skipped", result)
	}
}
