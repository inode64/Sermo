package operation

import (
	"testing"
	"time"

	"sermo/internal/process"
)

// resolveTimeout falls back to DefaultOperationTimeout for a non-positive
// configured value and otherwise raises the configured value to the stop-policy
// minimum. Pin both branches; mutation testing left them unasserted.
func TestResolvedTimeout(t *testing.T) {
	policy := process.KillPolicy{}

	// configured <= 0 -> the default (which covers the empty-policy minimum).
	if got := resolveTimeout(0, policy); got != DefaultOperationTimeout {
		t.Errorf("resolveTimeout(0) = %v, want %v", got, DefaultOperationTimeout)
	}
	if got := resolveTimeout(-time.Second, policy); got != DefaultOperationTimeout {
		t.Errorf("resolveTimeout(-1s) = %v, want %v", got, DefaultOperationTimeout)
	}

	// A generous configured timeout is kept verbatim.
	big := DefaultOperationTimeout + time.Hour
	if got := resolveTimeout(big, policy); got != big {
		t.Errorf("resolveTimeout(big) = %v, want %v", got, big)
	}

	// A tiny configured timeout is raised to the policy minimum.
	policy.GracefulTimeout = time.Minute
	if got, want := resolveTimeout(1, policy), minimumTimeout(policy); got != want || want <= DefaultOperationTimeout {
		t.Errorf("resolveTimeout(1ns) = %v, want the policy minimum %v, above the default %v", got, want, DefaultOperationTimeout)
	}
}

// A stop that spends every stop_policy wait must still leave a slow start and
// its readiness window room before the deadline.
func TestDeadlineLeavesRoomForSlowStartAfterFullStop(t *testing.T) {
	policy := process.KillPolicy{GracefulTimeout: 30 * time.Second, TermTimeout: 10 * time.Second, KillTimeout: 5 * time.Second, Automatic: true}
	const slowStart = 45 * time.Second
	left := resolveTimeout(DefaultOperationTimeout, policy) - (policy.GracefulTimeout + policy.TermTimeout + policy.KillTimeout)
	if left < slowStart+readinessWindow {
		t.Fatalf("%v left after the stop waits, want at least %v", left, slowStart+readinessWindow)
	}
}

// Reap waits term_timeout for any unit-cgroup residual, and kill_timeout
// whenever force_kill is true or auto, so the deadline budgets both waits even
// when no kill_only_if identity sets ForceKill.
func TestMinimumTimeoutBudgetsResidualWaits(t *testing.T) {
	waits := process.KillPolicy{GracefulTimeout: 20 * time.Second, TermTimeout: 30 * time.Second, KillTimeout: 10 * time.Second}
	for _, tc := range []struct {
		name   string
		policy func(process.KillPolicy) process.KillPolicy
		want   time.Duration
	}{
		{"force_kill false", func(p process.KillPolicy) process.KillPolicy { return p }, 50*time.Second + backendMargin},
		{"auto without identity", func(p process.KillPolicy) process.KillPolicy { p.Automatic = true; return p }, 60*time.Second + backendMargin},
		{"force_kill true", func(p process.KillPolicy) process.KillPolicy { p.ForceKill = true; return p }, 60*time.Second + backendMargin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := minimumTimeout(tc.policy(waits)); got != tc.want {
				t.Fatalf("minimumTimeout = %v, want %v", got, tc.want)
			}
		})
	}
}
