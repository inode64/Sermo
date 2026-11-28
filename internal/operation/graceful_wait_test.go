package operation

import (
	"context"
	"errors"
	"testing"
	"time"

	"sermo/internal/config"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
)

func TestStopGracefulWait(t *testing.T) {
	for _, tc := range []struct {
		name         string
		exitAfter    time.Duration
		uncertain    bool
		discoveryErr bool
		wantWait     time.Duration
		wantStatus   ResultStatus
	}{
		{name: "backend already stopped process", wantStatus: ResultOK},
		{name: "process exits during grace", exitAfter: time.Second, wantWait: time.Second, wantStatus: ResultOK},
		{name: "survivor exhausts grace", exitAfter: time.Minute, wantWait: 2 * time.Second, wantStatus: ResultOrphanProcesses},
		{name: "unknown absence never shortens grace", uncertain: true, wantWait: 2 * time.Second, wantStatus: ResultFailed},
		{name: "incomplete discovery fails closed", discoveryErr: true, wantStatus: ResultFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := defaultHarness()
			e := h.engine()
			e.Lifecycle.ProcessMode = config.ServiceProcessResident
			e.KillPolicy.GracefulTimeout = 2 * time.Second
			var slept time.Duration
			live := []process.Process{{PID: 100, StartTicks: 10}}
			e.Sleep = func(d time.Duration) { slept += d }
			e.Discover = func() ([]process.Process, error) {
				if !h.mgr.stopped || slept < tc.exitAfter {
					return live, nil
				}
				return nil, nil
			}
			e.ObserveProcesses = func() (process.Observation, error) {
				if h.mgr.stopped && tc.discoveryErr {
					return process.Observation{}, errors.New("incomplete process table")
				}
				procs, err := e.Discover()
				return process.Observation{Processes: procs, Trusted: len(procs) > 0, IdentityRequired: true, AbsenceKnown: !tc.uncertain}, err
			}
			result := e.Do(t.Context(), actionStop)
			wantWait := tc.wantWait
			if tc.uncertain {
				wantWait += time.Duration(postflightMaxAttempts-1) * postflightRetryInterval
			}
			if result.Status != tc.wantStatus || slept != wantWait {
				t.Fatalf("result=%+v waited=%v, want status=%s waited=%v", result, slept, tc.wantStatus, wantWait)
			}
			if len(h.emitted) != 1 || h.released != 1 || h.mgr.did("start mysqld") {
				t.Fatalf("events=%d releases=%d calls=%v", len(h.emitted), h.released, h.mgr.calls)
			}
		})
	}
}

func TestRestartCleanStopDoesNotConsumeDatabaseGrace(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	e.Lifecycle.ProcessMode = config.ServiceProcessResident
	e.KillPolicy.GracefulTimeout = 120 * time.Second
	e.OperationTimeout = 3 * time.Minute
	e.ObserveProcesses = func() (process.Observation, error) {
		if h.mgr.stopped {
			return process.Observation{AbsenceKnown: true, IdentityRequired: true}, nil
		}
		return process.Observation{Trusted: true, IdentityRequired: true, Processes: []process.Process{{PID: 100}}}, nil
	}
	var slept time.Duration
	e.Sleep = func(d time.Duration) { slept += d }
	result := e.Do(t.Context(), actionRestart)
	if result.Status != ResultOK || !h.mgr.did("start mysqld") {
		t.Fatalf("result=%+v calls=%v", result, h.mgr.calls)
	}
	want := time.Duration(postflightMaxAttempts-1) * postflightRetryInterval
	if slept != want {
		t.Fatalf("slept %v, want only postflight settling %v", slept, want)
	}
}

func TestProcessFreeStopWaitsForInit(t *testing.T) {
	h := defaultHarness()
	h.mgr.stopLeavesActive = true
	e := h.engine()
	e.Lifecycle.ProcessMode = config.ServiceProcessNone
	e.KillPolicy.GracefulTimeout = time.Second
	e.ObserveProcesses = func() (process.Observation, error) { return process.Observation{AbsenceKnown: true}, nil }
	sleeps := 0
	e.Sleep = func(time.Duration) {
		sleeps++
		h.mgr.stopped = true
	}
	result := e.Do(t.Context(), actionStop)
	if result.Status != ResultOK || sleeps != 1 {
		t.Fatalf("result=%+v sleeps=%d, want one wait for init to stop", result, sleeps)
	}
}

// A failed systemd unit stays failed after `systemctl stop`; a process-free
// service must not wait its whole grace for an inactive state that only
// reset-failed brings.
func TestProcessFreeStopOfFailedSystemdUnitSkipsGrace(t *testing.T) {
	h := defaultHarness()
	h.mgr.status, h.mgr.stopLeavesActive = servicemgr.StatusFailed, true
	e := h.engine()
	e.Lifecycle.ProcessMode = config.ServiceProcessNone
	e.KillPolicy.GracefulTimeout = 30 * time.Second
	e.ObserveProcesses = func() (process.Observation, error) { return process.Observation{AbsenceKnown: true}, nil }
	var slept time.Duration
	e.Sleep = func(d time.Duration) { slept += d }
	result := e.Do(t.Context(), actionStop)
	if result.Status != ResultOK || slept != 0 || !h.mgr.did("reset mysqld") {
		t.Fatalf("result=%+v slept=%v calls=%v, want a stop without the grace wait", result, slept, h.mgr.calls)
	}
}

func TestRestartCancelledWhileObservingGrace(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	e.KillPolicy.GracefulTimeout = time.Hour
	e.ObserveProcesses = func() (process.Observation, error) {
		return process.Observation{Processes: []process.Process{{PID: 100}}}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.Sleep = func(time.Duration) { cancel() }
	result := e.Do(ctx, actionRestart)
	if result.Status != ResultFailed || result.Message != "operation cancelled during graceful stop wait" {
		t.Fatalf("result=%+v", result)
	}
	if h.mgr.did("start mysqld") || len(h.emitted) != 1 || h.released != 1 {
		t.Fatalf("calls=%v events=%d releases=%d", h.mgr.calls, len(h.emitted), h.released)
	}
}

func TestStopOfIdleServiceSkipsGrace(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      servicemgr.Status
		keepsStatus bool
		strict      bool
		live        bool
		wantWait    time.Duration
	}{
		{name: "init inactive and nothing observed", status: servicemgr.StatusInactive},
		// A failed PID lookup on a running service must not look like an idle one.
		{name: "init active and nothing observed", status: servicemgr.StatusActive, wantWait: 2 * time.Second},
		{name: "strict selector keeps the absence proof", status: servicemgr.StatusInactive, strict: true, wantWait: 2 * time.Second},
		{name: "observed process", status: servicemgr.StatusInactive, live: true, wantWait: 2 * time.Second},
		// systemd keeps a failed unit failed through the stop request.
		{name: "systemd unit failed and nothing observed", status: servicemgr.StatusFailed, keepsStatus: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := defaultHarness()
			h.mgr.status, h.mgr.stopLeavesActive = tc.status, tc.keepsStatus
			e := h.engine()
			e.Lifecycle.ProcessMode = config.ServiceProcessResident
			e.KillPolicy.GracefulTimeout = 2 * time.Second
			var slept time.Duration
			e.Sleep = func(d time.Duration) { slept += d }
			e.ObserveProcesses = func() (process.Observation, error) {
				out := process.Observation{IdentityRequired: tc.strict}
				if tc.live && !h.mgr.stopped {
					out.Processes = []process.Process{{PID: 100}}
				}
				return out, nil
			}
			result := e.Do(t.Context(), actionStop)
			wantWait := tc.wantWait
			if tc.strict {
				wantWait += time.Duration(postflightMaxAttempts-1) * postflightRetryInterval
			}
			if slept != wantWait {
				t.Fatalf("result=%+v waited=%v, want %v", result, slept, wantWait)
			}
			if !h.mgr.did("stop mysqld") || len(h.emitted) != 1 || h.released != 1 {
				t.Fatalf("calls=%v events=%d releases=%d", h.mgr.calls, len(h.emitted), h.released)
			}
		})
	}
}
