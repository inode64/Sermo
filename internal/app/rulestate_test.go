package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"sermo/internal/operation"
	"sermo/internal/rules"
	"sermo/internal/state"
)

func TestLoadedRemediationStateSuppressesAfterRestart(t *testing.T) {
	store := openRuleStateStore(t)
	if err := store.SetRemediationState("web", state.RemediationRecord{
		LastActionAt:   t0.Add(-30 * time.Second),
		RecentActions:  []time.Time{t0.Add(-30 * time.Second)},
		CurrentBackoff: 0,
	}); err != nil {
		t.Fatalf("SetRemediationState: %v", err)
	}

	tree := remediationTree("restart-if-down", "http", "restart")
	remediation, windows := loadRuleStateForTest(t, store, tree)

	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, remediation)
	w.windows = windows
	w.RunCycle(context.Background())

	if len(h.ops) != 0 {
		t.Fatalf("persisted cooldown must suppress after restart, ops=%v", h.ops)
	}
	if e, ok := h.eventOf(eventKindSuppressed); !ok || e.Message != "cooldown" {
		t.Fatalf("expected cooldown suppression from persisted state, events=%+v", h.events)
	}
}

type failingRuleStateStore struct {
	*state.Store
	readErr error
}

func (s *failingRuleStateStore) RemediationState(service string) (state.RemediationRecord, bool, error) {
	if s.readErr != nil {
		return state.RemediationRecord{}, false, s.readErr
	}
	return s.Store.RemediationState(service)
}

// A cooldown that could not be read at startup must neither let a remediation
// run nor be overwritten: a later cycle reads it and applies it.
func TestUnreadRemediationStateHoldsRemediationUntilItIsRead(t *testing.T) {
	store := &failingRuleStateStore{Store: openRuleStateStore(t), readErr: errors.New("database is locked")}
	actedAt := t0.Add(-30 * time.Second)
	if err := store.SetRemediationState("web", state.RemediationRecord{LastActionAt: actedAt, RecentActions: []time.Time{actedAt}}); err != nil {
		t.Fatalf("SetRemediationState: %v", err)
	}
	tree := remediationTree("restart-if-down", "http", "restart")
	ruleSet, _ := rules.ParseRules(tree)
	remediation, windows, warnings := loadRuleState(store, "web", ruleSet)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want the failed read", warnings)
	}

	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, remediation)
	w.windows = windows
	w.PersistState = ruleStatePersister(store, w.Emit, w.Service, w.Rules)
	w.RunCycle(t.Context())
	store.readErr = nil
	w.RunCycle(t.Context()) // still held; its end reads the record
	w.RunCycle(t.Context())
	if len(h.ops) != 0 || w.State.Unread {
		t.Fatalf("ops = %v, unread = %v; want the stored cooldown applied", h.ops, w.State.Unread)
	}
	rec, _, err := store.RemediationState("web")
	if err != nil || !rec.LastActionAt.Equal(actedAt) {
		t.Fatalf("stored last action = %v err = %v, want %v", rec.LastActionAt, err, actedAt)
	}
	w.Now = func() time.Time { return t0.Add(time.Minute) }
	w.RunCycle(t.Context())
	if len(h.ops) != 1 {
		t.Fatalf("ops = %v, want one restart after the cooldown", h.ops)
	}
}

func TestLoadedRuleWindowStateFiresAfterRestart(t *testing.T) {
	store := openRuleStateStore(t)
	if err := store.SetRuleWindowStates("web", map[string]state.RuleWindowRecord{
		"restart-if-down": {Consecutive: 2},
	}); err != nil {
		t.Fatalf("SetRuleWindowStates: %v", err)
	}

	tree := remediationTreeFor("restart-if-down", "cycles", 3)
	remediation, windows := loadRuleStateForTest(t, store, tree)

	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(tree, rules.Policy{}, remediation)
	w.windows = windows
	w.RunCycle(context.Background())

	if len(h.ops) != 1 || h.ops[0] != "restart" {
		t.Fatalf("persisted 2/3 window must fire on next failed cycle, ops=%v", h.ops)
	}
}

func TestLoadedDurationRuleWindowStateFiresAfterRestart(t *testing.T) {
	store := openRuleStateStore(t)
	if err := store.SetRuleWindowStates("web", map[string]state.RuleWindowRecord{
		"restart-if-down": {TrueSince: t0.Add(-5 * time.Minute)},
	}); err != nil {
		t.Fatalf("SetRuleWindowStates: %v", err)
	}

	tree := remediationTreeFor("restart-if-down", "duration", "6m")
	remediation, windows := loadRuleStateForTest(t, store, tree)

	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(tree, rules.Policy{}, remediation)
	w.windows = windows
	w.Now = func() time.Time { return t0.Add(time.Minute) }
	w.RunCycle(context.Background())

	if len(h.ops) != 1 || h.ops[0] != "restart" {
		t.Fatalf("persisted duration window must fire after elapsed time, ops=%v", h.ops)
	}
}

func TestWorkerPersistsRuleState(t *testing.T) {
	store := openRuleStateStore(t)
	tree := remediationTreeFor("restart-if-down", "cycles", 3)
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(tree, rules.Policy{}, nil)
	w.PersistState = ruleStatePersister(store, w.Emit, w.Service, w.Rules)

	w.RunCycle(context.Background())

	windows, err := store.RuleWindowStates("web")
	if err != nil {
		t.Fatalf("RuleWindowStates: %v", err)
	}
	if got := windows["restart-if-down"].Consecutive; got != 1 {
		t.Fatalf("persisted consecutive = %d, want 1", got)
	}
	if _, found, err := store.RemediationState("web"); err != nil || found {
		t.Fatalf("remediation state found=%v err=%v, want no cooldown row before action", found, err)
	}
}

func TestWorkerPersistsDurationRuleState(t *testing.T) {
	store := openRuleStateStore(t)
	tree := remediationTreeFor("restart-if-down", "duration", "6m")
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(tree, rules.Policy{}, nil)
	w.PersistState = ruleStatePersister(store, w.Emit, w.Service, w.Rules)

	w.RunCycle(context.Background())

	windows, err := store.RuleWindowStates("web")
	if err != nil {
		t.Fatalf("RuleWindowStates: %v", err)
	}
	if got := windows["restart-if-down"].TrueSince; !got.Equal(t0) {
		t.Fatalf("persisted true_since = %v, want %v", got, t0)
	}
}

func loadRuleStateForTest(t *testing.T, store *state.Store, tree map[string]any) (*rules.RemediationState, map[string]*rules.WindowState) {
	t.Helper()
	ruleSet, _ := rules.ParseRules(tree)
	remediation, windows, warnings := loadRuleState(store, "web", ruleSet)
	if len(warnings) != 0 {
		t.Fatalf("load warnings: %v", warnings)
	}
	return remediation, windows
}

func openRuleStateStore(t *testing.T) *state.Store {
	t.Helper()
	store, err := state.OpenContextWith(context.Background(), filepath.Join(t.TempDir(), state.Filename), state.Options{})
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
