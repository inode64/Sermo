package operation

import (
	"context"
	"errors"
	"testing"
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
