package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/notify"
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
	// windowsErr fails the read of the rule windows, and skippedErr reports rows
	// that read could not decode.
	windowsErr, skippedErr error
}

func (s *failingRuleStateStore) RuleWindowStates(service string) (map[string]state.RuleWindowRecord, error) {
	if s.windowsErr != nil {
		return nil, s.windowsErr
	}
	records, err := s.Store.RuleWindowStates(service)
	return records, errors.Join(err, s.skippedErr)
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
	remediation, windows, _, warnings := loadRuleState(store, "web", ruleSet)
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
	remediation, windows, _, warnings := loadRuleState(store, "web", ruleSet)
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

// openAlertStore holds one open episode of the rule warn-down, already notified.
func openAlertStore(t *testing.T) *failingRuleStateStore {
	t.Helper()
	store := &failingRuleStateStore{Store: openRuleStateStore(t), windowsErr: errors.New("database is locked")}
	if err := store.SetRuleWindowStates("web", map[string]state.RuleWindowRecord{
		"warn-down": {Consecutive: 1, Firing: true, Severity: "error", NotifiedSeverity: "error"},
	}); err != nil {
		t.Fatalf("SetRuleWindowStates: %v", err)
	}
	return store
}

// ruleStateWorker builds a worker as a daemon start does, with h's check cache.
func ruleStateWorker(t *testing.T, h *workerHarness, store RuleStateStore, now *time.Time) *Worker {
	t.Helper()
	tree := alertRuleTree(nil)
	tree["rules"].(map[string]any)["warn-down"].(map[string]any)["clear"] = map[string]any{"cycles": 1}
	w, _, _ := buildWorker(t.Context(), "web", "web.service", tree, Deps{
		RuleState: store, Now: func() time.Time { return *now }, Emit: func(e Event) { h.events = append(h.events, e) },
	}, nil)
	w.Checks = func(context.Context, checks.Deps) map[string]checks.Result { return h.cache }
	return w
}

// Rule windows that could not be read at startup are neither empty nor lost: a
// later cycle reads them before a rule counts on them, so an open episode is not
// announced twice and one that ended meanwhile still recovers.
func TestUnreadRuleWindowsAreReadBeforeARuleCountsOnThem(t *testing.T) {
	for name, tc := range map[string]struct {
		cache     map[string]checks.Result
		recovered int
	}{
		"still failing": {cache: failedCache("http")},
		"healthy":       {cache: map[string]checks.Result{"http": {Check: "http", OK: true}}, recovered: 1},
	} {
		t.Run(name, func(t *testing.T) {
			store, now := openAlertStore(t), t0
			h := &workerHarness{cache: tc.cache}
			w := ruleStateWorker(t, h, store, &now)
			store.windowsErr = nil
			w.RunCycle(t.Context())
			if alerts, recovered := h.countEvents(eventKindAlert), h.countEvents(eventKindRecovered); alerts != 0 || recovered != tc.recovered {
				t.Fatalf("alerts = %d, recovered = %d, want 0 and %d: %+v", alerts, recovered, tc.recovered, h.events)
			}
			stored, err := store.RuleWindowStates("web")
			if err != nil || stored["warn-down"].Firing != (tc.recovered == 0) {
				t.Fatalf("stored window = %+v, %v; want the current episode written again", stored["warn-down"], err)
			}
		})
	}
}

// While the stored windows cannot be read nothing overwrites them.
func TestUnreadRuleWindowsAreNotOverwritten(t *testing.T) {
	store, now := openAlertStore(t), t0
	h := &workerHarness{cache: map[string]checks.Result{"http": {Check: "http", OK: true}}}
	w := ruleStateWorker(t, h, store, &now)
	w.RunCycle(t.Context())
	w.RunCycle(t.Context())
	stored, err := store.Store.RuleWindowStates("web")
	if err != nil || !stored["warn-down"].Firing {
		t.Fatalf("stored windows = %+v, %v; want the unread episode kept", stored, err)
	}
}

// A reload neither forgets that the stored windows are unread nor replaces the
// ones the new generation read with what the old one saw without them.
func TestReloadCarriesUnreadRuleWindows(t *testing.T) {
	for name, readAtReload := range map[string]bool{"read at the reload": true, "still unread": false} {
		t.Run(name, func(t *testing.T) {
			store, now := openAlertStore(t), t0
			locked := store.windowsErr
			h := &workerHarness{cache: map[string]checks.Result{"http": {Check: "http", OK: true, Skipped: true}}}
			old := ruleStateWorker(t, h, store, &now)
			old.RunCycle(t.Context())
			if readAtReload {
				store.windowsErr = nil
			}
			fresh := ruleStateWorker(t, h, store, &now)
			applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{old}))
			if !readAtReload {
				store.windowsErr = locked
				fresh.RunCycle(t.Context())
				store.windowsErr = nil
			}
			h.cache = failedCache("http")
			fresh.RunCycle(t.Context())
			if got := h.countEvents(eventKindAlert); got != 0 {
				t.Fatalf("alerts = %d, want the stored episode continued: %+v", got, h.events)
			}
		})
	}
}

// The recovery a stored window owes survives the reload of a daemon that never
// read it.
func TestReloadKeepsTheOwedRecoveryItRead(t *testing.T) {
	store, now := openAlertStore(t), t0
	if err := store.SetRuleWindowStates("web", map[string]state.RuleWindowRecord{
		"warn-down": {Severity: "error", NotifiedSeverity: "error"},
	}); err != nil {
		t.Fatalf("SetRuleWindowStates: %v", err)
	}
	h := &workerHarness{cache: map[string]checks.Result{"http": {Check: "http", OK: true}}}
	old := ruleStateWorker(t, h, store, &now)
	old.RunCycle(t.Context())
	store.windowsErr = nil
	fresh := ruleStateWorker(t, h, store, &now)
	applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{old}))
	fresh.RunCycle(t.Context())
	if got := h.ruleRecoveries("warn-down"); got != 1 {
		t.Fatalf("recoveries = %d, want the owed one: %+v", got, h.events)
	}
}

// A stop leaves the recovery it cut, and the one a cycle without a verdict holds,
// to the next daemon: whoever heard the alert hears its end, once.
func TestRestartSendsTheRecoveryTheStopKept(t *testing.T) {
	healthy := map[string]checks.Result{"http": {Check: "http", OK: true}}
	for name, tc := range map[string]struct {
		tree map[string]any
		last map[string]checks.Result // readings of the cycle before the stop
		cut  bool
	}{
		"cut":  {tree: alertRuleTree(nil), last: healthy, cut: true},
		"held": {tree: alertThenRestartTree("http"), last: undecidedHTTPCycles()["busy"]},
	} {
		t.Run(name, func(t *testing.T) {
			store := openRuleStateStore(t)
			h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultPreflightFailed}}
			ops := &cutNotifier{name: "ops"}
			for _, rule := range tc.tree["rules"].(map[string]any) {
				rule.(map[string]any)["clear"] = map[string]any{"cycles": 1}
			}
			daemon := func() *Worker {
				ruleSet, _ := rules.ParseRules(tc.tree)
				remediation, windows, held, _ := loadRuleState(store, "web", ruleSet)
				w := h.worker(tc.tree, rules.Policy{Cooldown: time.Minute}, remediation)
				w.windows, w.restoredRules = windows, held
				w.PersistState = ruleStatePersister(store, w.Emit, w.Service, w.Rules)
				w.Notifiers, w.GlobalNotify = map[string]notify.Notifier{"ops": ops}, []string{"ops"}
				return w
			}
			old := daemon()
			old.RunCycle(t.Context())
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if tc.cut {
				ops.reload = stop
			}
			h.cache = tc.last
			old.RunCycle(ctx)

			h.cache = healthy
			next := daemon()
			next.RunCycle(t.Context())
			next = daemon()
			next.RunCycle(t.Context())
			if len(ops.msgs) != 2 || ops.msgs[1].Fields[sermoEnvEvent] != eventKindRecovered {
				t.Fatalf("messages = %q, want the alert and its recovery once", subjects(ops.msgs))
			}
		})
	}
}

// A stored window that cannot be decoded would never be read: the rules start
// over with the others, and the next write replaces its row.
func TestUndecodableRuleWindowDoesNotStopPersistence(t *testing.T) {
	store, now := openAlertStore(t), t0
	store.windowsErr, store.skippedErr = nil, errors.New("decode rule window state for web/other")
	h := &workerHarness{cache: map[string]checks.Result{"http": {Check: "http", OK: true}}}
	w := ruleStateWorker(t, h, store, &now)
	w.RunCycle(t.Context())
	stored, err := store.Store.RuleWindowStates("web")
	if err != nil || h.countEvents(eventKindRecovered) != 1 || stored["warn-down"].Firing {
		t.Fatalf("stored windows = %+v, %v, events = %+v; want the readable episode recovered and written", stored, err, h.events)
	}
}
