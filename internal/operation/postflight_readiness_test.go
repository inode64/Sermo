package operation

import (
	"context"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/servicemgr"
)

func TestPostflightOnlySamplesReadyService(t *testing.T) {
	for _, action := range []string{actionStart, actionRestart, actionResume} {
		for _, tc := range []struct {
			name       string
			states     []servicemgr.Status
			wantChecks int
			wantOK     bool
		}{
			{"settles then probe fails", []servicemgr.Status{servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusActive}, 1, false},
			{"settles then probe passes", []servicemgr.Status{servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusActive}, 1, true},
			{"loses readiness", []servicemgr.Status{servicemgr.StatusActive, servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusActive}, 2, false},
			{"never ready", []servicemgr.Status{servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusInactive}, 0, false},
		} {
			t.Run(action+"/"+tc.name, func(t *testing.T) {
				h := defaultHarness()
				h.mgr.statusSteps = tc.states
				e := h.engine()
				calls := 0
				e.Postflight = func(context.Context) checks.Outcome {
					calls++
					// A premature probe would pass and hide the final failed
					// observation; only a sample after the last transition counts.
					ok := h.mgr.statusCalls < len(tc.states) || tc.wantOK
					return checks.Outcome{OK: ok, Results: []checks.Result{{Check: "ready", OK: ok}}}
				}
				result := Result{Action: action, Status: ResultOK}
				p := plan{postflight: true, start: action != actionResume, resume: action == actionResume}
				got := e.runPostflight(t.Context(), p, &result)
				if got != tc.wantOK || calls != tc.wantChecks {
					t.Fatalf("ready=%v checks=%d result=%+v", got, calls, result)
				}
				if !tc.wantOK && result.OK() {
					t.Fatalf("failed readiness reported success: %+v", result)
				}
			})
		}
	}
}

// A reload holds the operation lock only until its checks pass, while an action
// that starts the service keeps reading the init state to the end of the window.
func TestPostflightWindowByAction(t *testing.T) {
	const active, failed = servicemgr.StatusActive, servicemgr.StatusFailed
	for _, tc := range []struct {
		name       string
		action     string
		states     []servicemgr.Status
		passesAt   int
		wantStatus ResultStatus
		wantWaits  int
	}{
		{name: "reload passes at once", action: actionReload, passesAt: 1, wantStatus: ResultOK},
		{name: "reload waits for its checks", action: actionReload, passesAt: 3, wantStatus: ResultOK, wantWaits: 2},
		{name: "reload never passes", action: actionReload, wantStatus: ResultPostflightFailed, wantWaits: postflightMaxAttempts - 1},
		{name: "repaired service stays up", action: ActionRepair, passesAt: 1, wantStatus: ResultOK, wantWaits: postflightMaxAttempts - 1},
		{name: "repaired service fails in the window", action: ActionRepair, states: []servicemgr.Status{active, active, failed}, passesAt: 1, wantStatus: ResultFailed, wantWaits: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := defaultHarness()
			h.mgr.statusSteps = tc.states
			e := h.engine()
			calls, waits := 0, 0
			e.Postflight = func(context.Context) checks.Outcome {
				calls++
				return checks.Outcome{OK: calls == tc.passesAt}
			}
			e.Sleep = func(time.Duration) { waits++ }
			p, _ := lifecyclePlan(tc.action)
			result := Result{Action: tc.action, Status: ResultOK}
			if passed := e.runPostflight(t.Context(), p, &result); passed != result.OK() || result.Status != tc.wantStatus || waits != tc.wantWaits {
				t.Fatalf("passed=%v waits=%d result=%+v, want status %s after %d waits", passed, waits, result, tc.wantStatus, tc.wantWaits)
			}
		})
	}
}

// start-stop-daemon --background returns before the daemon writes its pidfile,
// and OpenRC reads a started service without one as crashed.
func TestRestartWaitsForOpenRCPidfile(t *testing.T) {
	const active, crashed = servicemgr.StatusActive, servicemgr.StatusFailed
	for _, tc := range []struct {
		name    string
		backend servicemgr.Backend
		after   []servicemgr.Status
		want    ResultStatus
		message string
	}{
		{name: "openrc pidfile written late", backend: servicemgr.BackendOpenRC, after: []servicemgr.Status{crashed, crashed, active}, want: ResultOK, message: "restart ok"},
		{name: "openrc daemon died", backend: servicemgr.BackendOpenRC, after: []servicemgr.Status{crashed, crashed, crashed, crashed, crashed, crashed, crashed}, want: ResultFailed, message: "service failed after start"},
		{name: "systemd failed is a verdict", backend: servicemgr.BackendSystemd, after: []servicemgr.Status{crashed, active}, want: ResultFailed, message: "service failed after start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := defaultHarness()
			h.backend = string(tc.backend)
			// The first read is the init state before the restart.
			h.mgr.statusSteps = append([]servicemgr.Status{active}, tc.after...)
			if res := h.restart(t); res.Status != tc.want || res.Message != tc.message {
				t.Fatalf("result = %s %q, want %s %q", res.Status, res.Message, tc.want, tc.message)
			}
		})
	}
}
