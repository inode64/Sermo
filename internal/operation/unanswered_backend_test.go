package operation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/config"
	"sermo/internal/process"
)

// errUnanswered is a backend PID query that ran out of its own time, the shape
// process.Discoverer reports while PID 1 is busy with a daemon-reload.
var errUnanswered = fmt.Errorf("runtime discovery: backend PID query: timeout after 2s: %w", context.DeadlineExceeded)

// silentBackend stands for an init that stops answering process queries right
// after the stop request and answers again after a number of them.
type silentBackend struct {
	h       *harness
	silence int // queries after the stop left unanswered
	asked   int
	slept   time.Duration
}

func (b *silentBackend) unanswered() bool {
	if !b.h.mgr.stopped {
		return false
	}
	b.asked++
	return b.asked <= b.silence
}

// silentReset leaves the state query of a reset unanswered while its backend is
// silent.
type silentReset struct {
	*fakeManager
	backend *silentBackend
}

func (m silentReset) ResetState(ctx context.Context, unit string) error {
	if m.backend.unanswered() {
		return errUnanswered
	}
	return m.fakeManager.ResetState(ctx, unit)
}

func (b *silentBackend) engine(observeSilent, discoverSilent bool) Engine {
	e := b.h.engine()
	e.Lifecycle.ProcessMode = config.ServiceProcessResident
	e.KillPolicy.GracefulTimeout = 2 * time.Second
	e.Sleep = func(d time.Duration) { b.slept += d }
	live := []process.Process{{PID: 100, StartTicks: 10}}
	e.Discover = func() ([]process.Process, error) {
		if discoverSilent && b.unanswered() {
			return nil, errUnanswered
		}
		if b.h.mgr.stopped {
			return nil, nil
		}
		return live, nil
	}
	e.ObserveProcesses = func() (process.Observation, error) {
		if observeSilent && b.unanswered() {
			return process.Observation{}, errUnanswered
		}
		if b.h.mgr.stopped {
			return process.Observation{IdentityRequired: true, AbsenceKnown: true}, nil
		}
		return process.Observation{Processes: live, Trusted: true, IdentityRequired: true}, nil
	}
	return e
}

// A restart that has stopped its unit must still start it when the backend
// answers late: giving up at the first unanswered query left the service down
// in whichever phase the silence began.
func TestRestartOutlastsAnUnansweredBackendAfterStop(t *testing.T) {
	const silence = 3
	for _, tc := range []struct {
		name                                       string
		observeSilent, discoverSilent, resetSilent bool
	}{
		{name: "graceful stop wait", observeSilent: true},
		{name: "residual discovery", discoverSilent: true},
		{name: "both", observeSilent: true, discoverSilent: true},
		{name: "reset of the stopped state", resetSilent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := defaultHarness()
			b := &silentBackend{h: h, silence: silence}
			e := b.engine(tc.observeSilent, tc.discoverSilent)
			if tc.resetSilent {
				e.Manager = silentReset{fakeManager: h.mgr, backend: b}
			}
			result := e.Do(t.Context(), actionRestart)
			if result.Status != ResultOK || !h.mgr.did("start mysqld") {
				t.Fatalf("result=%+v calls=%v, want the service started again", result, h.mgr.calls)
			}
			if b.asked <= silence || b.slept < silence*postflightRetryInterval {
				t.Fatalf("asked=%d slept=%v, want %d unanswered queries waited out", b.asked, b.slept, silence)
			}
			if len(h.emitted) != 1 || h.released != 1 {
				t.Fatalf("events=%d releases=%d, want one of each", len(h.emitted), h.released)
			}
		})
	}
}

// Waiting for an answer is bounded by the operation deadline and proves
// nothing: a backend that never answers ends in a timeout without a start.
func TestRestartWithASilentBackendEndsAtTheDeadline(t *testing.T) {
	h := defaultHarness()
	b := &silentBackend{h: h, silence: 1 << 30}
	e := b.engine(true, true)
	e.Sleep = nil
	e.OperationTimeout = 30 * time.Millisecond
	result := e.Do(t.Context(), actionRestart)
	if result.Status != ResultFailed || result.Message != timeoutDuring("graceful stop wait") {
		t.Fatalf("result=%+v, want a timeout during the graceful stop wait", result)
	}
	if !h.mgr.did("stop mysqld") || h.mgr.did("start mysqld") || h.mgr.did("reset mysqld") {
		t.Fatalf("calls=%v, want a stop and nothing after it", h.mgr.calls)
	}
	if len(h.emitted) != 1 || h.released != 1 {
		t.Fatalf("events=%d releases=%d, want one of each", len(h.emitted), h.released)
	}
}

// A reset whose state query is never answered is repeated only until the
// operation deadline; any other reset error is an answer and fails at once.
func TestRestartRepeatsOnlyAnUnansweredReset(t *testing.T) {
	const operationTimeout = time.Minute
	for _, tc := range []struct {
		name     string
		resetErr error
		repeated bool
		elapsed  time.Duration
	}{
		{name: "never answered", resetErr: errUnanswered, repeated: true, elapsed: operationTimeout},
		{name: "refused", resetErr: errors.New("permission denied")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := defaultHarness()
				h.mgr.resetErr = tc.resetErr
				e := (&silentBackend{h: h}).engine(false, false)
				e.Sleep = nil
				e.OperationTimeout = operationTimeout
				began := time.Now()
				result := e.Do(t.Context(), actionRestart)
				if elapsed := time.Since(began); elapsed != tc.elapsed {
					t.Fatalf("elapsed = %v, want %v", elapsed, tc.elapsed)
				}
				if result.Status != ResultFailed || !strings.Contains(result.Message, tc.resetErr.Error()) || h.mgr.did("start mysqld") {
					t.Fatalf("result=%+v calls=%v, want the reset failure and no start", result, h.mgr.calls)
				}
				resets := 0
				for _, call := range h.mgr.calls {
					if call == "reset mysqld" {
						resets++
					}
				}
				if resets == 0 || resets > 1 != tc.repeated {
					t.Fatalf("calls=%v, want repeated resets = %v", h.mgr.calls, tc.repeated)
				}
			})
		})
	}
}

// Only a query that was never answered is asked again. An answer that came
// back incomplete is evidence of uncertainty and still refuses at once.
func TestRestartDoesNotAskAgainAfterAnIncompleteAnswer(t *testing.T) {
	h := defaultHarness()
	b := &silentBackend{h: h}
	e := b.engine(false, false)
	observe := e.ObserveProcesses
	var afterStop int
	e.ObserveProcesses = func() (process.Observation, error) {
		if h.mgr.stopped {
			afterStop++
			return process.Observation{}, errors.New("runtime discovery: pidfile unreadable")
		}
		return observe()
	}
	result := e.Do(t.Context(), actionRestart)
	if result.Status != ResultFailed || afterStop != 1 || b.slept != 0 || h.mgr.did("start mysqld") {
		t.Fatalf("result=%+v observations=%d slept=%v calls=%v, want one refused observation", result, afterStop, b.slept, h.mgr.calls)
	}
}

// Before the stop request nothing is down yet, so an unanswered query still
// refuses at once: waiting there would spend the deadline the stop and start
// need, and a restart that ran out of it afterwards would leave the service down.
func TestRestartDoesNotWaitForTheBackendBeforeStopping(t *testing.T) {
	h := defaultHarness()
	b := &silentBackend{h: h}
	e := b.engine(false, false)
	e.ObserveProcesses = func() (process.Observation, error) { return process.Observation{}, errUnanswered }
	result := e.Do(t.Context(), actionRestart)
	if result.Status != ResultFailed || b.slept != 0 || h.mgr.did("stop mysqld") {
		t.Fatalf("result=%+v slept=%v calls=%v, want a refusal before any stop", result, b.slept, h.mgr.calls)
	}
}
