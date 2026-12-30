package operation

import (
	"context"
	"testing"
	"testing/synctest"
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
				wantChecks := tc.wantChecks
				if p.start && wantChecks > 0 && !tc.wantOK {
					// Active but never ready: a start is sampled on to the end
					// of its readiness window.
					wantChecks += readinessMaxAttempts - postflightMaxAttempts
				}
				got := e.runPostflight(t.Context(), p, &result)
				if got != tc.wantOK || calls != wantChecks {
					t.Fatalf("ready=%v checks=%d want=%d result=%+v", got, calls, wantChecks, result)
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

// A daemon that loads its data before it binds its port is active long before
// its verify checks pass; the start is judged on readiness, not on that delay.
func TestPostflightWaitsForSlowReadiness(t *testing.T) {
	const active, inactive, failed = servicemgr.StatusActive, servicemgr.StatusInactive, servicemgr.StatusFailed
	settled := []servicemgr.Status{active, active, active, active, active, active, active}
	for _, tc := range []struct {
		name        string
		last        servicemgr.Status
		passesAt    int
		wantStatus  ResultStatus
		wantMessage string
	}{
		{name: "ready after the settle window", last: active, passesAt: 20, wantStatus: ResultOK},
		{name: "ready on the last attempt", last: active, passesAt: readinessMaxAttempts, wantStatus: ResultOK},
		{name: "never ready", last: active, wantStatus: ResultPostflightFailed, wantMessage: "postflight failed"},
		{name: "dies while loading", last: failed, passesAt: 20, wantStatus: ResultFailed, wantMessage: "service failed after restart"},
		{name: "stops while loading", last: inactive, passesAt: 20, wantStatus: ResultFailed, wantMessage: "service not active after restart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := defaultHarness()
			h.mgr.statusSteps, h.mgr.status = settled, tc.last
			e := h.engine()
			calls := 0
			e.Postflight = func(context.Context) checks.Outcome {
				calls++
				return checks.Outcome{OK: calls == tc.passesAt}
			}
			p, _ := lifecyclePlan(actionRestart)
			result := Result{Action: actionRestart, Status: ResultOK}
			e.runPostflight(t.Context(), p, &result)
			if result.Status != tc.wantStatus || result.Message != tc.wantMessage {
				t.Fatalf("result = %+v after %d checks, want %s %q", result, calls, tc.wantStatus, tc.wantMessage)
			}
		})
	}
}

// Every attempt of a check that times out costs its whole timeout, so the
// window is bounded in time as well as in attempts.
func TestPostflightReadinessWindowBoundsSlowChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const checkTimeout = 5 * time.Second
		e := defaultHarness().engine()
		e.Sleep = time.Sleep
		e.Postflight = func(context.Context) checks.Outcome {
			time.Sleep(checkTimeout)
			return checks.Outcome{}
		}
		p, _ := lifecyclePlan(actionRestart)
		result := Result{Action: actionRestart, Status: ResultOK}
		begin := time.Now()
		e.runPostflight(t.Context(), p, &result)
		if took := time.Since(begin); result.Status != ResultPostflightFailed || took < readinessWindow || took > readinessWindow+checkTimeout+postflightRetryInterval {
			t.Fatalf("%s after %v, want postflight_failed at the end of the %v window", result.Status, took, readinessWindow)
		}
	})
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
