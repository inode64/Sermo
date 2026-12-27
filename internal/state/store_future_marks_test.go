package state

import (
	"slices"
	"testing"
	"time"

	"sermo/internal/rules"
)

// A restore after the wall clock went back between two runs drops the marks
// later than now, so a window, clear window or cooldown does not hold for as
// long as the skew; marks at or before now are restored as written.
func TestRestoreDropsMarksLaterThanNow(t *testing.T) {
	s := openTemp(t)
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Minute), now.Add(30*24*time.Hour)
	window := WindowRecord{
		Consecutive: 3,
		TrueSince:   future,
		ClearSince:  future,
		Rungs:       []rules.EntryWindowSnapshot{{Consecutive: 1, TrueSince: future}, {Consecutive: 1, TrueSince: past}},
	}
	policy := RemediationRecord{LastActionAt: future, RecentActions: []time.Time{past, future}, CurrentBackoff: time.Minute}
	if err := s.SetRemediationState("web", policy); err != nil {
		t.Fatalf("SetRemediationState: %v", err)
	}
	if err := s.SetRuleWindowStates("web", map[string]RuleWindowRecord{
		"future": {WindowRecord: window, Firing: true},
		"past":   {WindowRecord: WindowRecord{TrueSince: past, ClearSince: now}},
	}); err != nil {
		t.Fatalf("SetRuleWindowStates: %v", err)
	}
	if err := s.SetWatchRuntimeState("disk", "result", WatchRuntimeRecord{Firing: true, LastNotifyAt: future, Window: window, Policy: policy}); err != nil {
		t.Fatalf("SetWatchRuntimeState: %v", err)
	}
	s.now = func() time.Time { return now }

	rec, _, err := s.RemediationState("web")
	if err != nil {
		t.Fatalf("RemediationState: %v", err)
	}
	assertNoFutureRemediation(t, "service", rec, past)
	windows, err := s.RuleWindowStates("web")
	if err != nil {
		t.Fatalf("RuleWindowStates: %v", err)
	}
	assertNoFutureWindow(t, "rule", windows["future"].WindowRecord, past)
	if !windows["future"].Firing || windows["future"].Consecutive != 3 {
		t.Fatalf("restore changed more than the future marks: %+v", windows["future"])
	}
	if kept := windows["past"]; !kept.TrueSince.Equal(past) || !kept.ClearSince.Equal(now) {
		t.Fatalf("marks at or before now must be restored: %+v", kept)
	}
	watch, _, err := s.WatchRuntimeState("disk", "result")
	if err != nil {
		t.Fatalf("WatchRuntimeState: %v", err)
	}
	assertNoFutureWindow(t, "watch", watch.Window, past)
	assertNoFutureRemediation(t, "watch", watch.Policy, past)
	if !watch.LastNotifyAt.Equal(now) {
		t.Errorf("last_notify_at = %s, want %s: a future one withholds reminders for the whole skew", watch.LastNotifyAt, now)
	}
}

func assertNoFutureWindow(t *testing.T, owner string, got WindowRecord, past time.Time) {
	t.Helper()
	if !got.TrueSince.IsZero() || !got.ClearSince.IsZero() {
		t.Errorf("%s window kept a future mark: true_since=%s clear_since=%s", owner, got.TrueSince, got.ClearSince)
	}
	if len(got.Rungs) != 2 || !got.Rungs[0].TrueSince.IsZero() || !got.Rungs[1].TrueSince.Equal(past) {
		t.Errorf("%s severity rungs = %+v, want the future true_since dropped and the past one kept", owner, got.Rungs)
	}
}

func assertNoFutureRemediation(t *testing.T, owner string, got RemediationRecord, past time.Time) {
	t.Helper()
	if !got.LastActionAt.IsZero() || !slices.EqualFunc(got.RecentActions, []time.Time{past}, time.Time.Equal) || got.CurrentBackoff != time.Minute {
		t.Errorf("%s remediation = %+v, want the future action dropped and the rest kept", owner, got)
	}
}
