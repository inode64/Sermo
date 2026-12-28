package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sermo/internal/appinspect"
	"sermo/internal/checks"
	"sermo/internal/emission"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/metrics"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
	"sermo/internal/state"
)

var t0 = time.Date(2026, 6, 6, 12, 0, 0, 0, time.UTC)

func TestEffectiveNotify(t *testing.T) {
	g := []string{"ops"}
	if got := effectiveNotify(nil, g); len(got) != 1 || got[0] != "ops" {
		t.Errorf("omitted should inherit global: %v", got)
	}
	if got := effectiveNotify([]string{"oncall"}, g); len(got) != 1 || got[0] != "oncall" {
		t.Errorf("explicit should override global: %v", got)
	}
	if got := effectiveNotify([]string{"none"}, g); got != nil {
		t.Errorf("none should suppress: %v", got)
	}
	if got := effectiveNotify([]string{"none", "oncall"}, g); got != nil {
		t.Errorf("none should win and suppress: %v", got)
	}
}

func TestChecksReportedByRulesWalksNestedConditions(t *testing.T) {
	w := &Worker{Rules: []rules.Rule{
		{If: map[string]any{
			rules.ConditionAnd: []any{
				map[string]any{rules.ConditionFailed: map[string]any{rules.FieldCheck: "http"}},
				map[string]any{rules.ConditionNot: map[string]any{
					rules.ConditionActive: map[string]any{rules.FieldCheck: "backup"},
				}},
				map[string]any{rules.ConditionMetric: map[string]any{rules.FieldName: "memory"}},
				"malformed child",
			},
		}},
	}}

	got, _ := ruledChecks(w.Rules)
	if !got["http"] || !got["backup"] || len(got) != 2 {
		t.Fatalf("ruledChecks() = %v, want http and backup only", got)
	}
}

func alertRuleTree(notifierValue any) map[string]any {
	rule := map[string]any{
		"type": "alert",
		"if":   map[string]any{"failed": map[string]any{"check": "http"}},
		"then": map[string]any{"action": "alert", "message": "http is down"},
	}
	if notifierValue != nil {
		rule["notify"] = notifierValue
	}
	return map[string]any{"rules": map[string]any{"warn-down": rule}}
}

// TestCycleAlertCarriesFailingCheckOutput verifies the alert event (and
// notification) carry the failing check's captured command output, so the
// operator can see why the rule fired.
func TestWorkerStartupSkipsChecksUntilBackendActive(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	settling := NewSettling(nil)
	settling.Reset([]string{SettlingServiceKey("web")})
	w.Settling = settling
	w.CheckDeps.Status = func(context.Context) (servicemgr.Status, error) {
		return servicemgr.StatusInactive, nil
	}

	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Fatal("inactive backend must not fire alerts during startup")
	}
	if !settling.Observed(SettlingServiceKey("web")) {
		t.Fatal("inactive backend must complete startup observation without running checks")
	}
}

// An observe-only cycle waits for the init backend only that long, and a query
// with no verdict says nothing about the service: settling on it as stopped
// skipped the observation, and waiting for one left the service unwatched.
func TestWorkerObserveOnlyCycleReadsAnUnansweredBackendAsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status func(context.Context) (servicemgr.Status, error)
	}{
		{"deadline passes", func(ctx context.Context) (servicemgr.Status, error) {
			<-ctx.Done()
			return "", ctx.Err()
		}},
		{"query fails", func(context.Context) (servicemgr.Status, error) {
			return "", errors.New("query systemd status: connection refused")
		}},
		{"no verdict", func(context.Context) (servicemgr.Status, error) {
			return servicemgr.StatusUnknown, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.now = func() time.Time { return t0 }
			if err := store.SetOperationSettling("web", state.OperationSettlingSettling); err != nil {
				t.Fatalf("SetOperationSettling: %v", err)
			}
			h := &workerHarness{cache: failedCache("http")}
			w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
			w.OperationSettling = store
			settling := NewSettling(nil)
			settling.Reset([]string{SettlingServiceKey("web")})
			w.Settling = settling
			var deadline bool
			w.CheckDeps.DefaultTimeout = time.Millisecond
			w.CheckDeps.Status = func(ctx context.Context) (servicemgr.Status, error) {
				_, deadline = ctx.Deadline()
				return tc.status(ctx)
			}
			var published int
			w.Publish = func(map[string]checks.Result, map[string]bool) { published++ }

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			w.RunCycle(ctx)

			if ctx.Err() != nil {
				t.Fatal("the backend query outlived its deadline")
			}
			if !deadline {
				t.Fatal("the backend query ran without a deadline")
			}
			if published != 1 {
				t.Fatalf("published %d cycles, want the observation to run", published)
			}
			if _, ok := h.eventOf(eventKindAlert); ok {
				t.Fatal("an observe-only cycle fired an alert")
			}
			if !settling.Observed(SettlingServiceKey("web")) {
				t.Fatal("the observation must complete startup so the daemon gets ready")
			}
			if _, found, _ := store.OperationSettling("web"); found {
				t.Fatal("the observation must complete the operation's settling")
			}
		})
	}
}

// A reload cancels the query; that is no verdict either, and the next generation
// still owes the service its observation.
func TestWorkerCancelledBackendQueryKeepsTheObservationPending(t *testing.T) {
	store := newFakeStore()
	store.now = func() time.Time { return t0 }
	if err := store.SetOperationSettling("web", state.OperationSettlingSettling); err != nil {
		t.Fatalf("SetOperationSettling: %v", err)
	}
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	w.OperationSettling = store
	settling := NewSettling(nil)
	settling.Reset([]string{SettlingServiceKey("web")})
	w.Settling = settling
	ctx, cancel := context.WithCancel(t.Context())
	w.CheckDeps.Status = func(context.Context) (servicemgr.Status, error) {
		cancel()
		return "", context.Canceled
	}

	w.RunCycle(ctx)

	if settling.Observed(SettlingServiceKey("web")) {
		t.Fatal("a cancelled query completed the startup observation")
	}
	if _, found, _ := store.OperationSettling("web"); !found {
		t.Fatal("a cancelled query consumed the operation's settling")
	}
}

func TestWorkerCancelledCyclePublishesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var published, recorded int
	var events []Event
	w := &Worker{
		Service: "web",
		Checks: func(context.Context, checks.Deps) map[string]checks.Result {
			cancel()
			return failedCache("http")
		},
		Publish:     func(map[string]checks.Result, map[string]bool) { published++ },
		RecordCycle: func(context.Context, cycleRecord) { recorded++ },
		Emit:        func(event Event) { events = append(events, event) },
	}

	w.RunCycle(ctx)

	if published != 0 || recorded != 0 || len(events) != 0 {
		t.Fatalf("cancelled cycle published=%d recorded=%d events=%+v", published, recorded, events)
	}
}

func TestWorkerStartupObserveOnlySuppressesAlerts(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	settling := NewSettling(nil)
	settling.Reset([]string{SettlingServiceKey("web")})
	w.Settling = settling
	w.CheckDeps.Status = func(context.Context) (servicemgr.Status, error) {
		return servicemgr.StatusActive, nil
	}

	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Fatal("first active cycle must not fire alerts")
	}
	if !settling.Observed(SettlingServiceKey("web")) {
		t.Fatal("first active cycle must mark the service observed")
	}

	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); !ok {
		t.Fatal("second cycle should fire the alert")
	}
}

func TestWorkerMarksObservabilityReadyAfterNormalStartupCycle(t *testing.T) {
	h := &workerHarness{cache: map[string]checks.Result{}}
	w := h.worker(nil, rules.Policy{}, nil)
	settling := NewSettling(nil)
	settling.Reset([]string{SettlingServiceKey("web")})
	observability := NewObservabilityRegistry()
	now := t0
	w.Settling = settling
	w.Observability = observability
	w.Now = func() time.Time { return now }

	w.RunCycle(context.Background())
	if _, ready := observability.Ready("web"); ready {
		t.Fatal("startup observe-only cycle must not mark observability ready")
	}

	now = now.Add(time.Second)
	w.RunCycle(context.Background())
	at, ready := observability.Ready("web")
	if !ready || !at.Equal(now) {
		t.Fatalf("observability ready = %v at %s, want ready at %s", ready, at, now)
	}
}

// failingSettlingStore fails every access, the way a state store does when the
// host filesystem is full.
type failingSettlingStore struct{ err error }

func (s failingSettlingStore) SetOperationSettling(_, _ string) error { return s.err }

func (s failingSettlingStore) OperationSettling(string) (state.OperationSettlingRecord, bool, error) {
	return state.OperationSettlingRecord{}, false, s.err
}

func (s failingSettlingStore) ClearOperationSettling(string) error { return s.err }

func (s failingSettlingStore) ClearOperationSettlingPhase(_, _ string) error { return s.err }

func (s failingSettlingStore) ReplaceOperationSettlingPhase(_, _, _ string) error { return s.err }

// TestWorkerOperationSettlingStoreErrorEmitsOnChange keeps a store-level failure
// from repeating every cycle. A full disk breaks every access, so the
// unconditional emission turned one host problem into an endless event stream.
func TestWorkerOperationSettlingStoreErrorEmitsOnChange(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	w.OperationSettling = failingSettlingStore{err: errors.New("database or disk is full")}

	w.RunCycle(context.Background())
	after1 := h.countEvents(eventKindError)
	w.RunCycle(context.Background())
	w.RunCycle(context.Background())

	if after1 == 0 {
		t.Fatal("a failing settling store must be reported at least once")
	}
	if got := h.countEvents(eventKindError); got != after1 {
		t.Fatalf("an unchanged store error must not repeat per cycle, %d after one cycle vs %d after three: %+v", after1, got, h.events)
	}
}

// An unreadable marker may hide an operation in progress or a relaunch whose
// lock is already released, so the worker holds remediation until a read
// succeeds, and says so, while checks and alerts keep running.
func TestWorkerUnreadableSettlingHoldsRemediation(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	tree := map[string]any{"rules": map[string]any{
		"restart-if-down": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "restart"},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	w.OperationSettling = failingSettlingStore{err: errors.New("database is locked")}

	w.RunCycle(context.Background())

	if len(h.ops) != 0 {
		t.Fatalf("remediation ran with an unreadable operation marker: ops=%v", h.ops)
	}
	if event, ok := h.eventOf(eventKindSuppressed); !ok || !strings.Contains(event.Message, "operation marker") {
		t.Fatalf("held remediation must be reported, events=%+v", h.events)
	}

	w.OperationSettling = newFakeStore()
	w.RunCycle(context.Background())
	if len(h.ops) != 1 {
		t.Fatalf("remediation must resume after a good read, ops=%v", h.ops)
	}
}

// The worker's engine has no Emit of its own, so a panic inside a remediation
// must still leave the audited failure, the cooldown and a cleared marker
// before the cycle's recovery sees it: otherwise the action repeats without
// cooldown once the running marker ages out.
func TestWorkerRemediationPanicRecordsFailureAndCooldown(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	tree := map[string]any{"rules": map[string]any{
		"restart-if-down": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "restart"},
		},
	}}
	policy := rules.Policy{Cooldown: time.Hour}
	w := h.worker(tree, policy, nil)
	store := newFakeStore()
	w.OperationSettling = store
	w.Operate = func(context.Context, string) operation.Result { panic("boom") }

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic must still reach the cycle's recovery")
			}
		}()
		w.RunCycle(context.Background())
	}()

	event, ok := h.eventOf(eventKindError)
	if !ok || event.Rule != "restart-if-down" || event.Status != string(operation.ResultFailed) || !strings.Contains(event.Message, "panic during restart") {
		t.Fatalf("panicked remediation must be audited as failed, events=%+v", h.events)
	}
	if allowed, _ := policy.Allow(w.State, t0); allowed {
		t.Fatal("a panicked remediation must start its cooldown")
	}
	if _, found := store.settling["web"]; found {
		t.Fatalf("running marker left behind: %+v", store.settling["web"])
	}
}

// TestWorkerRuleEvalErrorMessageIsNotDoublyPrefixed pins the one line an
// operator reads when a rule condition cannot be evaluated. evalRule already
// labels the failure, so a second prefix at the emit site made every such event
// read "evaluate: evaluate rule condition: ...".
func TestWorkerRuleEvalErrorMessageIsNotDoublyPrefixed(t *testing.T) {
	tree := map[string]any{"rules": map[string]any{"restart-on-change-app-version": map[string]any{
		"type": "alert",
		"if":   map[string]any{"changed": map[string]any{"app": "missing-app"}},
		"then": map[string]any{"action": "alert", "message": "version changed"},
	}}}
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(tree, rules.Policy{}, nil)

	w.RunCycle(context.Background())

	event, ok := h.eventOf(eventKindError)
	if !ok {
		t.Fatalf("an unevaluable rule condition must emit an error event, got %+v", h.events)
	}
	if !strings.HasPrefix(event.Message, "evaluate rule condition: ") {
		t.Fatalf("message = %q, want it to start with %q", event.Message, "evaluate rule condition: ")
	}
	if strings.Contains(event.Message, "evaluate: evaluate") {
		t.Fatalf("message = %q, want no doubled evaluate prefix", event.Message)
	}
}

func TestWorkerOperationRunningSkipsChecksAndAlerts(t *testing.T) {
	store := newFakeStore()
	store.now = func() time.Time { return t0 }
	if err := store.SetOperationSettling("web", state.OperationSettlingRunning); err != nil {
		t.Fatalf("SetOperationSettling: %v", err)
	}
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	w.OperationSettling = store
	var checksRun int
	w.Checks = func(context.Context, checks.Deps) map[string]checks.Result {
		checksRun++
		return h.cache
	}

	w.RunCycle(context.Background())
	if checksRun != 0 {
		t.Fatalf("operation running must skip checks, ran %d", checksRun)
	}
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Fatal("operation running must suppress alerts")
	}
	if _, found, _ := store.OperationSettling("web"); !found {
		t.Fatal("running marker must remain until the operation result is known")
	}
}

func TestWorkerOperationSettlingObserveOnlySuppressesSideEffects(t *testing.T) {
	store := newFakeStore()
	store.now = func() time.Time { return t0 }
	if err := store.SetOperationSettling("web", state.OperationSettlingSettling); err != nil {
		t.Fatalf("SetOperationSettling: %v", err)
	}
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	w.OperationSettling = store
	var called bool
	var recordAvailability bool
	w.RecordCycle = func(_ context.Context, cycle cycleRecord) {
		called = true
		recordAvailability = cycle.recordAvailability
	}

	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Fatal("post-operation observe-only cycle must suppress alerts")
	}
	if !called || recordAvailability {
		t.Fatal("post-operation observe-only cycle must not record SLA")
	}
	if _, found, _ := store.OperationSettling("web"); found {
		t.Fatal("post-operation observe-only cycle must clear the marker")
	}

	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); !ok {
		t.Fatal("next cycle should alert when the check is still failing")
	}
}

func TestWorkerOperationSettlingConsumesInactiveObservation(t *testing.T) {
	store := newFakeStore()
	store.now = func() time.Time { return t0 }
	if err := store.SetOperationSettling("web", state.OperationSettlingSettling); err != nil {
		t.Fatalf("SetOperationSettling: %v", err)
	}
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	w.OperationSettling = store
	w.CheckDeps.Status = func(context.Context) (servicemgr.Status, error) {
		return servicemgr.StatusInactive, nil
	}

	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Fatal("inactive backend while settling must suppress alerts")
	}
	if _, found, _ := store.OperationSettling("web"); found {
		t.Fatal("inactive backend observation must clear the settling marker")
	}

	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); !ok {
		t.Fatal("next cycle should alert when the backend remains inactive")
	}
}

func TestCycleAlertCarriesFailingCheckOutput(t *testing.T) {
	h := &workerHarness{cache: map[string]checks.Result{
		"http": {Check: "http", OK: false, Data: map[string]any{"output": "stderr:\nbind: address already in use"}},
	}}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	n := &fakeNotifier{name: "ops"}
	w.Notifiers = map[string]notify.Notifier{"ops": n}
	w.GlobalNotify = []string{"ops"}

	w.RunCycle(context.Background())

	ev, ok := h.eventOf(eventKindAlert)
	if !ok {
		t.Fatalf("expected an alert event: %+v", h.events)
	}
	if !strings.Contains(ev.Output, "address already in use") {
		t.Fatalf("alert event must carry the failing check output, got %q", ev.Output)
	}
	if len(n.msgs) != 1 || !strings.Contains(n.msgs[0].Body, "address already in use") {
		t.Fatalf("notification body must include the output: %+v", n.msgs)
	}
}

func TestCycleAlertNotifyScope(t *testing.T) {
	for _, tc := range []struct {
		name      string
		notify    any
		wantMsgs  int
		wantEvent string
	}{
		{"global default inherited", nil, 1, eventKindNotify},
		{"notify none suppresses", "none", 0, eventKindAlert},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &workerHarness{cache: failedCache("http")}
			w := h.worker(alertRuleTree(tc.notify), rules.Policy{}, nil)
			n := &fakeNotifier{name: "ops"}
			w.Notifiers = map[string]notify.Notifier{"ops": n}
			w.GlobalNotify = []string{"ops"}

			w.RunCycle(context.Background())

			if len(n.msgs) != tc.wantMsgs {
				t.Fatalf("messages = %d, want %d", len(n.msgs), tc.wantMsgs)
			}
			if _, ok := h.eventOf(tc.wantEvent); !ok {
				t.Fatalf("expected %s event: %+v", tc.wantEvent, h.events)
			}
		})
	}
}

func TestCycleAlertEmitsOnChangeByDefault(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	now := t0
	w.Now = func() time.Time { return now }
	n := &fakeNotifier{name: "ops"}
	w.Notifiers = map[string]notify.Notifier{"ops": n}
	w.GlobalNotify = []string{"ops"}

	w.RunCycle(context.Background())
	w.RunCycle(context.Background())
	h.cache = map[string]checks.Result{"http": {Check: "http", OK: true}}
	w.RunCycle(context.Background()) // opens the default clear window
	now = now.Add(rules.DefaultClearWindow + time.Minute)
	w.RunCycle(context.Background()) // clear window elapsed: episode ends

	if got := h.countEvents(eventKindAlert); got != 1 {
		t.Fatalf("default alert rule must emit once per firing episode, got %d events: %+v", got, h.events)
	}
	// One alert when the episode opens and one recovery when it ends.
	if got := h.countEvents(eventKindNotify); got != 2 {
		t.Fatalf("default alert rule must notify once per firing episode plus its recovery, got %d events: %+v", got, h.events)
	}
	if len(n.msgs) != 2 || !strings.Contains(n.msgs[1].Subject, recoveredMessagePrefix) {
		t.Fatalf("default alert rule must send the alert and its recovery, got %d messages", len(n.msgs))
	}
	if got := h.countEvents(eventKindRecovered); got != 1 {
		t.Fatalf("recovery must still emit a recovered event, got %d events: %+v", got, h.events)
	}
}

func TestCycleAlertDurationWindowEmitsOnRisingEdge(t *testing.T) {
	// Regression: with the default on_change emission, a for:{duration} alert
	// rule must emit its alert (and notify) once when the window matures, and a
	// single recovered when the condition clears. Before the episode state was
	// tracked explicitly, the rising edge was structurally unobservable for
	// duration windows and these rules only ever emitted recovered events.
	h := &workerHarness{cache: metricCheckCache("mem", map[string]any{
		checks.DataKeyType:      checks.CheckTypeMetric,
		checks.DataKeyScope:     checks.MetricScopeService,
		checks.DataKeyMetric:    "memory",
		checks.DataKeyOp:        ">",
		checks.DataKeyThreshold: "60%",
		checks.DataKeyValue:     73.5,
		checks.DataKeyUnit:      metrics.MetricUnitPercent,
	})}
	tree := map[string]any{"rules": map[string]any{
		"memory-high": map[string]any{
			"type": "alert",
			"if":   map[string]any{"active": map[string]any{"check": "mem"}},
			"for":  map[string]any{"duration": "10m"},
			"then": map[string]any{"action": "alert", "message": "memory high"},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	now := t0
	w.Now = func() time.Time { return now }
	n := &fakeNotifier{name: "ops"}
	w.Notifiers = map[string]notify.Notifier{"ops": n}
	w.GlobalNotify = []string{"ops"}

	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Fatalf("duration window must not fire on the first true cycle: %+v", h.events)
	}
	now = now.Add(10 * time.Minute)
	w.RunCycle(context.Background())
	if got := h.countEvents(eventKindAlert); got != 1 {
		t.Fatalf("maturing duration window must emit one alert event, got %d: %+v", got, h.events)
	}
	if len(n.msgs) != 1 {
		t.Fatalf("maturing duration window must notify once, got %d messages", len(n.msgs))
	}

	now = now.Add(time.Minute)
	w.RunCycle(context.Background())
	if got := h.countEvents(eventKindAlert); got != 1 {
		t.Fatalf("on_change must not repeat the alert while the episode holds, got %d: %+v", got, h.events)
	}

	h.cache = map[string]checks.Result{"mem": {Check: "mem", OK: false}}
	now = now.Add(time.Minute)
	w.RunCycle(context.Background()) // opens the default clear window
	if got := h.countEvents(eventKindRecovered); got != 0 {
		t.Fatalf("default clear window must hold the episode, got %d recovered: %+v", got, h.events)
	}
	now = now.Add(rules.DefaultClearWindow + time.Minute)
	w.RunCycle(context.Background())
	if got := h.countEvents(eventKindRecovered); got != 1 {
		t.Fatalf("clearing the condition must emit one recovered event, got %d: %+v", got, h.events)
	}
}

func TestCycleAlertClearWindowHoldsEpisode(t *testing.T) {
	// A clear window keeps the episode open across condition dips: no recovered
	// event on the dip, no second alert when the condition returns, and one
	// recovered once the condition stays clear for the whole window.
	h := &workerHarness{cache: failedCache("http")}
	tree := alertRuleTree(nil)
	rule := tree["rules"].(map[string]any)["warn-down"].(map[string]any)
	rule["clear"] = map[string]any{"cycles": 2}
	w := h.worker(tree, rules.Policy{}, nil)

	w.RunCycle(context.Background()) // fires
	h.cache = map[string]checks.Result{"http": {Check: "http", OK: true}}
	w.RunCycle(context.Background()) // dip 1/2: held
	h.cache = failedCache("http")
	w.RunCycle(context.Background()) // condition returns: same episode
	h.cache = map[string]checks.Result{"http": {Check: "http", OK: true}}
	w.RunCycle(context.Background()) // clear 1/2
	if got := h.countEvents(eventKindRecovered); got != 0 {
		t.Fatalf("clear window must hold the episode, got %d recovered: %+v", got, h.events)
	}
	w.RunCycle(context.Background()) // clear 2/2: episode ends

	if got := h.countEvents(eventKindAlert); got != 1 {
		t.Fatalf("one episode must emit one alert, got %d: %+v", got, h.events)
	}
	if got := h.countEvents(eventKindRecovered); got != 1 {
		t.Fatalf("episode end must emit one recovered, got %d: %+v", got, h.events)
	}
}

// A cycle the alert could not decide holds its episode without advancing the
// clear window: one observed false before the gap and one after it are not five
// minutes of the condition staying false, however long the gap was.
func TestCycleAlertClearDurationIgnoresUndecidedCycles(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	tree := alertRuleTree(nil)
	rule := tree["rules"].(map[string]any)["warn-down"].(map[string]any)
	rule["clear"] = map[string]any{"duration": "5m"}
	w := h.worker(tree, rules.Policy{}, nil)
	now := t0
	w.Now = func() time.Time { return now }
	healthy := map[string]checks.Result{"http": {Check: "http", OK: true}}
	cycle := func(after time.Duration, cache map[string]checks.Result) {
		now = t0.Add(after)
		h.cache = cache
		w.RunCycle(context.Background())
	}

	cycle(0, failedCache("http")) // fires
	cycle(time.Minute, healthy)   // the clear window starts
	cycle(2*time.Minute, map[string]checks.Result{"http": {Check: "http", OK: true, Skipped: true}})
	cycle(20*time.Minute, healthy) // the second observed false
	if got := h.countEvents(eventKindRecovered); got != 0 {
		t.Fatalf("an undecided gap must not clear the episode, got %d recovered: %+v", got, h.events)
	}
	cycle(25*time.Minute, healthy) // five observed minutes
	if got := h.countEvents(eventKindRecovered); got != 1 {
		t.Fatalf("a whole observed clear window must end the episode, got %d recovered: %+v", got, h.events)
	}
}

func TestCycleAlertEmissionEveryCycleRepeats(t *testing.T) {
	tree := alertRuleTree(nil)
	rule := tree["rules"].(map[string]any)["warn-down"].(map[string]any)
	rule[emission.Section] = map[string]any{
		emission.KeyEvents: emission.ModeEveryCycle,
		emission.KeyNotify: emission.ModeEveryCycle,
	}
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(tree, rules.Policy{}, nil)
	n := &fakeNotifier{name: "ops"}
	w.Notifiers = map[string]notify.Notifier{"ops": n}
	w.GlobalNotify = []string{"ops"}

	w.RunCycle(context.Background())
	w.RunCycle(context.Background())

	if got := h.countEvents(eventKindAlert); got != 2 {
		t.Fatalf("every-cycle alert rule must emit every cycle, got %d events: %+v", got, h.events)
	}
	if len(n.msgs) != 2 {
		t.Fatalf("every-cycle alert rule must notify every cycle, got %d messages", len(n.msgs))
	}
}

// evalErrorRuleTree returns an alert rule whose condition references a check the
// cycle cache never produces, so evaluating it fails on every cycle the way a
// version probe does when its binary cannot run on the host.
func evalErrorRuleTree() map[string]any {
	return map[string]any{"rules": map[string]any{"warn-down": map[string]any{
		"type": "alert",
		"if":   map[string]any{"failed": map[string]any{"check": "absent"}},
		"then": map[string]any{"action": "alert", "message": "http is down"},
	}}}
}

// TestCycleEvaluationErrorEmitsOnChangeByDefault pins the fix for an error feed
// that drowned itself: an unevaluable condition was reported every cycle, so a
// handful of broken hosts filled the whole retrievable event history and
// evicted every other event.
func TestCycleEvaluationErrorEmitsOnChangeByDefault(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(evalErrorRuleTree(), rules.Policy{}, nil)

	w.RunCycle(context.Background())
	w.RunCycle(context.Background())
	w.RunCycle(context.Background())

	if got := h.countEvents(eventKindError); got != 1 {
		t.Fatalf("an unchanged evaluation error must be reported once, got %d events: %+v", got, h.events)
	}
}

func TestCycleEvaluationErrorEmissionEveryCycleRepeats(t *testing.T) {
	tree := evalErrorRuleTree()
	rule := tree["rules"].(map[string]any)["warn-down"].(map[string]any)
	rule[emission.Section] = map[string]any{emission.KeyEvents: emission.ModeEveryCycle}
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(tree, rules.Policy{}, nil)

	w.RunCycle(context.Background())
	w.RunCycle(context.Background())

	if got := h.countEvents(eventKindError); got != 2 {
		t.Fatalf("an every-cycle rule must report its evaluation error every cycle, got %d events: %+v", got, h.events)
	}
}

// TestCycleEvaluationErrorReemittedAfterCleanEvaluation guards the other side of
// the throttle: suppression must not hide a failure that returns after the rule
// evaluated cleanly again.
func TestCycleEvaluationErrorReemittedAfterCleanEvaluation(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(evalErrorRuleTree(), rules.Policy{}, nil)

	w.RunCycle(context.Background())
	h.cache = failedCache("absent")
	w.RunCycle(context.Background())
	h.cache = failedCache("http")
	w.RunCycle(context.Background())

	if got := h.countEvents(eventKindError); got != 2 {
		t.Fatalf("a recurring evaluation error must be reported again, got %d events: %+v", got, h.events)
	}
}

type workerHarness struct {
	cache    map[string]checks.Result
	ops      []string
	opResult operation.Result
	events   []Event
}

func (h *workerHarness) worker(tree map[string]any, policy rules.Policy, remediationState *rules.RemediationState) *Worker {
	ruleSet, _ := rules.ParseRules(tree)
	if remediationState == nil {
		remediationState = &rules.RemediationState{}
	}
	return &Worker{
		libBaseline:  NewArtifactBaseline(),
		CheckDeps:    checks.Deps{Status: func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusActive, nil }},
		Service:      "web",
		Rules:        ruleSet,
		Policy:       policy,
		State:        remediationState,
		MetricChecks: rules.ReferencedChecks(tree),
		Checks:       func(context.Context, checks.Deps) map[string]checks.Result { return h.cache },
		Operate: func(_ context.Context, action string) operation.Result {
			h.ops = append(h.ops, action)
			res := h.opResult
			res.Action = action
			res.Relaunched = res.Relaunched || action == string(rules.ActionRestart)
			return res
		},
		Now:  func() time.Time { return t0 },
		Emit: func(e Event) { h.events = append(h.events, e) },
	}
}

func (h *workerHarness) eventOf(kind string) (Event, bool) {
	for _, e := range h.events {
		if e.Kind == kind {
			return e, true
		}
	}
	return Event{}, false
}

func (h *workerHarness) countEvents(kind string) int {
	var count int
	for _, e := range h.events {
		if e.Kind == kind {
			count++
		}
	}
	return count
}

func failedCache(check string) map[string]checks.Result {
	return map[string]checks.Result{check: {Check: check, OK: false}}
}

// metricCheckCache wraps a single passing metric check named name, carrying data
// as its result Data, into a check cache.
func metricCheckCache(name string, data map[string]any) map[string]checks.Result {
	return map[string]checks.Result{name: {Check: name, OK: true, Data: data}}
}

// inlineMetricRule builds an alert rule firing on an inline service memory metric
// exceeding value, echoing the threshold and reading in its message.
func inlineMetricRule(value string) map[string]any {
	return map[string]any{"rules": map[string]any{
		"memory-high": map[string]any{
			"type": "alert",
			"if": map[string]any{"metric": map[string]any{
				"scope": checks.MetricScopeService,
				"name":  "memory",
				"op":    ">",
				"value": value,
			}},
			"then": map[string]any{"action": "alert", "message": "${check.type}/${check.metric} ${check.op} ${check.threshold}: ${check.value}"},
		},
	}}
}

func remediationTree(name, check, action string) map[string]any {
	return map[string]any{"rules": map[string]any{
		name: map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": check}},
			"then": map[string]any{"action": action},
		},
	}}
}

// remediationTreeFor returns remediationTree(name, "http", "restart") extended
// with a "for" window of {forKey: forVal}, the shape used by rule-window tests.
func remediationTreeFor(name, forKey string, forVal any) map[string]any {
	tree := remediationTree(name, "http", "restart")
	tree["rules"].(map[string]any)[name].(map[string]any)["for"] = map[string]any{forKey: forVal}
	return tree
}

func TestCycleFiresRemediation(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(remediationTree("restart-if-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)

	w.RunCycle(context.Background())

	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("ops = %v, want [restart]", h.ops)
	}
	if !w.State.LastActionAt.Equal(t0) {
		t.Errorf("state not recorded: %v", w.State.LastActionAt)
	}
	if e, ok := h.eventOf(eventKindAction); !ok || e.Action != string(rules.ActionRestart) || e.Status != eventStatusOK {
		t.Errorf("missing action event: %+v", h.events)
	}
}

// A `within` window stays satisfied after its condition clears, until its
// matches age out. That keeps the episode open; it is no reason to act: the
// restart that cured the service must not repeat on every cooldown, and a cycle
// that could not observe the service is never one to restart it on.
func TestWithinRuleActsOnlyOnACycleItsConditionHolds(t *testing.T) {
	cured := map[string]map[string]checks.Result{
		"healthy": {"http": {Check: "http", OK: true}},
		"busy":    {"http": {Check: "http", OK: false, Busy: true}},
	}
	for name, after := range cured {
		t.Run(name, func(t *testing.T) {
			h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
			tree := remediationTree("restart-if-down", "http", "restart")
			tree["rules"].(map[string]any)["restart-if-down"].(map[string]any)["within"] = map[string]any{"duration": "30m", "min_matches": 3}
			w := h.worker(tree, rules.Policy{Cooldown: 5 * time.Minute}, nil)
			at := t0
			w.Now = func() time.Time { return at }

			for range 80 {
				w.RunCycle(context.Background())
				if len(h.ops) > 0 {
					h.cache = after
				}
				at = at.Add(30 * time.Second)
			}

			if len(h.ops) != 1 {
				t.Fatalf("ops = %v, want the one restart while the condition held", h.ops)
			}
		})
	}
}

// A dry run reports what a live run would do, so it stays quiet on the same
// cycles.
func TestWithinRuleDryRunReportsOnlyACycleItsConditionHolds(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	tree := remediationTree("restart-if-down", "http", "restart")
	tree["rules"].(map[string]any)["restart-if-down"].(map[string]any)["within"] = map[string]any{"cycles": 15, "min_matches": 2}
	tree["rules"].(map[string]any)["restart-if-down"].(map[string]any)["emission"] = map[string]any{"events": "every_cycle"}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	w.DryRun = true

	w.RunCycle(context.Background())
	w.RunCycle(context.Background())
	reported := h.countEvents(eventKindDryRun)
	h.cache = map[string]checks.Result{"http": {Check: "http", OK: true}}
	w.RunCycle(context.Background())

	if reported == 0 || h.countEvents(eventKindDryRun) != reported {
		t.Fatalf("dry-run events = %d before the cure and %d after: %+v", reported, h.countEvents(eventKindDryRun), h.events)
	}
}

func changedRule(path, action string) map[string]any {
	return map[string]any{
		"type": "remediation",
		"if":   map[string]any{"changed": map[string]any{"path": path}},
		"then": map[string]any{"action": action},
	}
}

// A reload re-reads configuration and leaves the running code alone, so it must
// not consume a library change only a restart can bring in. The restart stays
// pending, under the cooldown the reload started, until a restart succeeds.
func TestReloadKeepsARestartPending(t *testing.T) {
	dir := t.TempDir()
	conf, lib := filepath.Join(dir, "site.conf"), filepath.Join(dir, "libssl.so")
	writeFile(t, conf, "a")
	writeFile(t, lib, "a")
	h := &workerHarness{cache: map[string]checks.Result{}, opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(map[string]any{"rules": map[string]any{
		"reload-on-change-1":      changedRule(conf, "reload"),
		"restart-on-change-lib-1": changedRule(lib, "restart"),
	}}, rules.Policy{Cooldown: time.Minute}, nil)
	at := t0
	w.Now = func() time.Time { return at }
	cycle := func() {
		w.RunCycle(context.Background())
		at = at.Add(2 * time.Minute)
	}
	cycle() // adopts the baselines

	writeFile(t, conf, "bb")
	writeFile(t, lib, "ccc")
	for range 6 {
		cycle()
	}

	if !eq(h.ops, []string{"reload", "restart"}) {
		t.Fatalf("ops = %v, want the reload and then the restart the library change needs, once each", h.ops)
	}
}

// A target the reload rule reads itself is consumed with the reload, or the rule
// would fire again on every cooldown and starve the restart rule named after it.
func TestReloadConsumesATargetItReadsItself(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "site.conf")
	writeFile(t, conf, "a")
	h := &workerHarness{cache: map[string]checks.Result{}, opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(map[string]any{"rules": map[string]any{
		"reload-on-change-1":         changedRule(conf, "reload"),
		"restart-on-change-config-1": changedRule(conf, "restart"),
	}}, rules.Policy{Cooldown: time.Minute}, nil)
	at := t0
	w.Now = func() time.Time { return at }
	w.RunCycle(context.Background())

	writeFile(t, conf, "bb")
	for range 4 {
		at = at.Add(2 * time.Minute)
		w.RunCycle(context.Background())
	}

	if !eq(h.ops, []string{"reload"}) {
		t.Fatalf("ops = %v, want one reload", h.ops)
	}
}

// A start rule that found the service running relaunched nothing, so it adopts
// nothing another rule is waiting for: not the restart's library, nor the
// reload's config file, which nobody re-read.
func TestStartOnARunningServiceLeavesOtherRulesPending(t *testing.T) {
	dir := t.TempDir()
	conf, lib := filepath.Join(dir, "site.conf"), filepath.Join(dir, "libssl.so")
	writeFile(t, conf, "a")
	writeFile(t, lib, "a")
	h := &workerHarness{cache: map[string]checks.Result{"http": {Check: "http", OK: true}}, opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(map[string]any{"rules": map[string]any{
		"a-start-if-down":         map[string]any{"type": "remediation", "if": map[string]any{"failed": map[string]any{"check": "http"}}, "then": map[string]any{"action": "start"}},
		"reload-on-change-1":      changedRule(conf, "reload"),
		"restart-on-change-lib-1": changedRule(lib, "restart"),
	}}, rules.Policy{Cooldown: time.Minute}, nil)
	at := t0
	w.Now = func() time.Time { return at }
	cycle := func() {
		w.RunCycle(context.Background())
		at = at.Add(2 * time.Minute)
	}
	cycle() // adopts the baselines

	writeFile(t, conf, "bb")
	writeFile(t, lib, "ccc")
	h.cache = failedCache("http")
	cycle()
	h.cache = map[string]checks.Result{"http": {Check: "http", OK: true}}
	for range 4 {
		cycle()
	}

	if !eq(h.ops, []string{"start", "reload", "restart"}) {
		t.Fatalf("ops = %v, want each pending change to reach its own rule", h.ops)
	}
}

// With nothing relaunched the change is still there, but a start rule answering it
// consumes its own trigger: left pending, it would run a start that does nothing
// on every cooldown for as long as the service stays up.
func TestStartRuleOnARunningServiceConsumesItsOwnTrigger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unit.conf")
	writeFile(t, path, "a")
	h := &workerHarness{cache: map[string]checks.Result{}, opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(map[string]any{"rules": map[string]any{"start-on-change": changedRule(path, "start")}}, rules.Policy{Cooldown: time.Minute}, nil)
	at := t0
	w.Now = func() time.Time { return at }
	w.RunCycle(context.Background())

	writeFile(t, path, "bb")
	for range 4 {
		at = at.Add(2 * time.Minute)
		w.RunCycle(context.Background())
	}

	if !eq(h.ops, []string{"start"}) {
		t.Fatalf("ops = %v, want one start", h.ops)
	}
}

// One reload re-reads all of it, so a second watched file does not take a second
// reload, and a reload still clears what a check gates on.
func TestReloadCoversEveryPathThatNoRestartRuleReads(t *testing.T) {
	dir := t.TempDir()
	first, second, gated := filepath.Join(dir, "a.conf"), filepath.Join(dir, "b.conf"), filepath.Join(dir, "gated.conf")
	writeFile(t, first, "a")
	writeFile(t, second, "a")
	writeFile(t, gated, "a")
	h := &workerHarness{cache: map[string]checks.Result{}, opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(map[string]any{"rules": map[string]any{
		"reload-on-change-1": changedRule(first, "reload"),
		"reload-on-change-2": changedRule(second, "reload"),
	}}, rules.Policy{Cooldown: time.Minute}, nil)
	at := t0
	w.Now = func() time.Time { return at }
	w.Gates = map[string]CheckGate{"probe": {SkipWhenChanged: []string{gated}}}
	h.cache = map[string]checks.Result{"probe": {Check: "probe", OK: true}}
	w.RunCycle(context.Background())

	writeFile(t, first, "bb")
	writeFile(t, second, "bb")
	writeFile(t, gated, "bb")
	for range 4 {
		at = at.Add(2 * time.Minute)
		w.RunCycle(context.Background())
	}

	if !eq(h.ops, []string{"reload"}) {
		t.Fatalf("ops = %v, want one reload", h.ops)
	}
	if changed, err := w.changed(gated); err != nil || changed {
		t.Fatalf("gated path still pending after the reload: changed = %t, %v", changed, err)
	}
}

// A paused service was not observed, so `for: 10m` cannot count the pause as ten
// minutes of failure: the first failing cycle after an unmonitor or a manual stop
// would restart a service that is still warming up.
func TestPauseRestartsAPendingForWindow(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(remediationTreeFor("restart-if-down", "duration", "10m"), rules.Policy{Cooldown: time.Minute}, nil)
	at := t0
	w.Now = func() time.Time { return at }
	paused := false
	w.IsPaused = func() bool { return paused }

	w.RunCycle(context.Background())
	paused = true
	for range 60 {
		at = at.Add(time.Minute)
		w.RunCycle(context.Background())
	}
	paused = false
	at = at.Add(time.Minute)
	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("ops = %v after one observation, want the window to start over", h.ops)
	}

	at = at.Add(10 * time.Minute)
	w.RunCycle(context.Background())
	if len(h.ops) != 1 {
		t.Fatalf("ops = %v, want the restart once the window really elapsed", h.ops)
	}
}

// A pause does not close an open episode: it stays firing, as it does across any
// gap, until an observation says otherwise.
func TestPauseKeepsAnOpenEpisode(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	tree := remediationTreeFor("restart-if-down", "duration", "10m")
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	at := t0
	w.Now = func() time.Time { return at }
	paused := false
	w.IsPaused = func() bool { return paused }
	w.RunCycle(context.Background())
	at = at.Add(10 * time.Minute)
	w.RunCycle(context.Background())
	if len(h.ops) != 1 {
		t.Fatalf("ops = %v, want the restart that opened the episode", h.ops)
	}

	paused = true
	at = at.Add(time.Hour)
	w.RunCycle(context.Background())
	paused = false
	at = at.Add(time.Minute)
	w.RunCycle(context.Background())

	if len(h.ops) != 2 || h.countEvents(eventKindRecovered) != 0 {
		t.Fatalf("ops = %v events = %+v, want the same episode to continue", h.ops, h.events)
	}
}

func TestCyclePanicSuppressesRemediation(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(remediationTree("restart-if-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)
	w.InPanic = func() bool { return true }

	w.RunCycle(context.Background())

	if len(h.ops) != 0 {
		t.Fatalf("panic mode must suppress remediation, ops=%v", h.ops)
	}
	if !w.State.LastActionAt.IsZero() {
		t.Errorf("suppressed remediation must not record state: %v", w.State.LastActionAt)
	}
	if e, ok := h.eventOf(eventKindSuppressed); !ok || !strings.Contains(e.Message, "panic mode") {
		t.Fatalf("expected a panic suppression event, got %+v", h.events)
	}
}

func TestPanicSuppressesAlertDeliveryButKeepsEvent(t *testing.T) {
	n := &fakeNotifier{name: "ops"}
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	w.Notifiers = map[string]notify.Notifier{"ops": n}
	w.GlobalNotify = []string{"ops"}
	w.InPanic = func() bool { return true }

	w.RunCycle(context.Background())

	if len(n.msgs) != 0 {
		t.Fatalf("panic mode must suppress alert delivery, sent %d", len(n.msgs))
	}
	if _, ok := h.eventOf(eventKindAlert); !ok {
		t.Errorf("the alert event must still be emitted in panic mode: %+v", h.events)
	}
	if _, ok := h.eventOf(eventKindNotifySuppressed); !ok {
		t.Errorf("expected a notify-suppressed event: %+v", h.events)
	}
}

// TestCycleGuardErrorEmitsOnChangeByDefault covers the guard twin of the
// evaluation-error throttle: a guard whose own condition cannot be evaluated is
// consulted on every cycle the remediation rule stays firing, so it repeated its
// error for as long as the underlying probe stayed broken.
func TestCycleGuardErrorEmitsOnChangeByDefault(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	tree := map[string]any{"rules": map[string]any{
		"block-restart-if-config-invalid": map[string]any{
			"type":   "guard",
			"blocks": []any{"restart"},
			"if":     map[string]any{"failed": map[string]any{"check": "absent"}},
			"then":   map[string]any{"action": "block", "message": "config invalid"},
		},
		"restart-if-down": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "restart"},
		},
	}}
	w := h.worker(tree, rules.Policy{}, nil)

	w.RunCycle(context.Background())
	w.RunCycle(context.Background())
	w.RunCycle(context.Background())

	if got := h.countEvents(eventKindError); got != 1 {
		t.Fatalf("an unchanged guard error must be reported once, got %d events: %+v", got, h.events)
	}
	if len(h.ops) != 0 {
		t.Fatalf("a guard that cannot be evaluated must keep blocking remediation, ops=%v", h.ops)
	}
}

func TestCycleGuardCanReferencePreflightCheck(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	tree := map[string]any{"rules": map[string]any{
		"block-restart-if-config-invalid": map[string]any{
			"type":   "guard",
			"blocks": []any{"restart"},
			"if":     map[string]any{"failed": map[string]any{"check": "config"}},
			"then":   map[string]any{"action": "block", "message": "config invalid"},
		},
		"restart-if-down": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "restart"},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	w.ResolveRefs = func() rules.RefResolver {
		return func(_ context.Context, name string) (checks.Result, bool, error) {
			if name != "config" {
				return checks.Result{}, false, nil
			}
			return checks.Result{Check: name, OK: false}, true, nil
		}
	}

	w.RunCycle(context.Background())

	if len(h.ops) != 0 {
		t.Fatalf("guarded remediation must not operate, ops=%v", h.ops)
	}
	if e, ok := h.eventOf(eventKindSuppressed); !ok || !strings.Contains(e.Message, "guard: config invalid") {
		t.Fatalf("guard suppression event = %+v, events=%+v", e, h.events)
	}
	if e, ok := h.eventOf(eventKindError); ok {
		t.Fatalf("preflight reference must not emit an error event: %+v", e)
	}
}

// A preflight entry a rule reads runs once per cycle. The check cache outlives
// the cycle, so a lazy result left in it would read as current for the rest of
// the worker's life: a guard that denied once would keep denying a configuration
// already fixed, and the failing entry would count as a failed required check.
func TestCycleRereadsPreflightReferenceEveryCycle(t *testing.T) {
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	tree := map[string]any{"rules": map[string]any{
		"block-restart-if-config-invalid": map[string]any{
			"type":   "guard",
			"blocks": []any{"restart"},
			"if":     map[string]any{"failed": map[string]any{"check": "config"}},
			"then":   map[string]any{"action": "block", "message": "config invalid"},
		},
		"restart-if-down": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "restart"},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	http := checks.Built{Check: stubCheck{name: "http"}, Optional: true}
	w.Checks = workerCheckRunner(w, []checks.Built{http}, nil, 1, nil, func(checks.MetricReader) {})
	configValid, reads := false, 0
	w.ResolveRefs = func() rules.RefResolver {
		return func(_ context.Context, name string) (checks.Result, bool, error) {
			if name != "config" {
				return checks.Result{}, false, nil
			}
			reads++
			return checks.Result{Check: name, OK: configValid}, true, nil
		}
	}
	var available []bool
	w.RecordCycle = func(_ context.Context, cycle cycleRecord) { available = append(available, cycle.up) }

	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("an invalid configuration must block the restart, ops=%v", h.ops)
	}

	configValid = true
	w.RunCycle(context.Background())

	if reads != 2 {
		t.Fatalf("preflight read %d times in two cycles, want one per cycle", reads)
	}
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("the fixed configuration must release the restart, ops=%v", h.ops)
	}
	if !slices.Equal(available, []bool{true, true}) {
		t.Fatalf("availability = %v: a referenced preflight is not one of the service's checks", available)
	}
}

func TestCycleRestartsOnLibraryChange(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "libc.so.6")
	if err := os.WriteFile(lib, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	tree := map[string]any{"rules": map[string]any{
		"restart-on-change-glibc": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"changed": map[string]any{"path": lib}},
			"then": map[string]any{"action": "restart"},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)

	// Cycle 1: first observation adopts the baseline; no restart on startup.
	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("first cycle must not restart, ops=%v", h.ops)
	}

	// The library is upgraded (different size and mtime).
	if err := os.WriteFile(lib, []byte("v2-larger"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(lib, future, future); err != nil {
		t.Fatal(err)
	}

	// Cycle 2: change detected → one restart, then baseline acknowledged.
	w.RunCycle(context.Background())
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("change should restart once, ops=%v", h.ops)
	}

	// Cycle 3: nothing changed since the restart → no further restart.
	w.RunCycle(context.Background())
	if len(h.ops) != 1 {
		t.Fatalf("acknowledged change must not refire, ops=%v", h.ops)
	}
}

// appVersionWorker wires a changed:{app} worker over the artifact sample cache.
// The injected runner lets tests assert that rule evaluation performs no probes.
func appVersionWorker(h *workerHarness, runner *execxtest.Runner, level string) *Worker {
	changed := map[string]any{"app": "containerd"}
	if level != "" {
		changed["level"] = level
	}
	tree := map[string]any{"rules": map[string]any{
		"restart-on-version-change": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"changed": changed},
			"then": map[string]any{"action": "restart"},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	w.CheckDeps = checks.Deps{Runner: runner}
	w.artifactSamples = NewArtifactSamples()
	w.artifactSamples.RegisterApp("containerd")
	return w
}

func TestCycleRestartsOnAppVersionChange(t *testing.T) {
	runner := execxtest.Outputs(
		"containerd v1.7.0",
		"containerd v1.7.1", // patch bump
		"containerd v1.7.1", // unchanged after the restart
	)
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, runner, "patch")

	// Cycle 1: first observation adopts the baseline; no restart on startup.
	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("first cycle must not restart, ops=%v", h.ops)
	}

	// Cycle 2: patch bump 1.7.0 -> 1.7.1 fires once, then baseline acknowledged.
	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.1", Status: appinspect.StatusOK})
	w.RunCycle(context.Background())
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("version change should restart once, ops=%v", h.ops)
	}

	// Cycle 3: version unchanged since the restart → no further restart.
	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.1", Status: appinspect.StatusOK})
	w.RunCycle(context.Background())
	if len(h.ops) != 1 {
		t.Fatalf("acknowledged version must not refire, ops=%v", h.ops)
	}
}

func TestCycleAppVersionChangeUsesArtifactSample(t *testing.T) {
	runner := execxtest.Outputs("containerd v9.9.9")
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, runner, "patch")
	samples := NewArtifactSamples()
	samples.RegisterApp("containerd")
	w.artifactSamples = samples

	samples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(context.Background()) // establish baseline from the artifact cache
	samples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.1", Status: appinspect.StatusOK})
	w.RunCycle(context.Background())

	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("cached app change should restart once, ops=%v", h.ops)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("worker must not re-run cached app version command, calls=%d", len(runner.Calls()))
	}
}

func TestCycleUnsampledArtifactAppDefersChangedRule(t *testing.T) {
	runner := execxtest.Outputs("containerd v9.9.9")
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, runner, "patch")
	samples := NewArtifactSamples()
	samples.RegisterApp("containerd")
	w.artifactSamples = samples

	w.RunCycle(context.Background())
	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("unsampled app must not restart, ops=%v", h.ops)
	}
	if _, ok := h.eventOf(eventKindError); ok {
		t.Fatalf("unsampled app must not emit a rule evaluation error, events=%+v", h.events)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("worker must wait for the artifact sample, calls=%d", len(runner.Calls()))
	}
}

// TestCycleEvaluationErrorCarriesAppProbeOutput pins the fix for an error event
// that showed only a probe's first stderr line — "Traceback (most recent call
// last):" for a broken Python entry point — while the captured output that
// explained the failure was dropped on the way out of rule evaluation.
func TestCycleEvaluationErrorCarriesAppProbeOutput(t *testing.T) {
	runner := execxtest.Outputs("containerd v9.9.9")
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, runner, "patch")
	samples := NewArtifactSamples()
	samples.RegisterApp("containerd")
	w.artifactSamples = samples

	const probeOutput = "Traceback (most recent call last):\n  File \"/usr/bin/containerd\"\nImportError: no module named runtime"
	samples.StoreAppReport("containerd", appinspect.Report{Status: "exit 1 (want 0): Traceback (most recent call last):", Output: probeOutput})
	w.RunCycle(context.Background())

	e, ok := h.eventOf(eventKindError)
	if !ok {
		t.Fatalf("a failing app probe must emit a rule evaluation error, events=%+v", h.events)
	}
	if e.Output != probeOutput {
		t.Fatalf("evaluation error must carry the probe output, got %q", e.Output)
	}
}

// A version probe that timed out on a loaded host (salt-minion and Tomcat at
// the nightly backup window) is not evidence about the app: the rule stays
// quiet and still sees the upgrade at the next successful sample.
func TestCycleTimedOutAppProbeKeepsChangedRuleQuiet(t *testing.T) {
	runner := execxtest.Outputs("containerd v9.9.9")
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, runner, "patch")
	samples := NewArtifactSamples()
	samples.RegisterApp("containerd")
	w.artifactSamples = samples

	samples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(context.Background())
	samples.StoreAppReport("containerd", appinspect.Report{Status: "error: timeout after 10s", TimedOut: true})
	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindError); ok {
		t.Fatalf("a timed-out app probe must not emit a rule evaluation error, events=%+v", h.events)
	}
	if len(h.ops) != 0 {
		t.Fatalf("a timed-out app probe must not restart, ops=%v", h.ops)
	}

	samples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.1", Status: appinspect.StatusOK})
	w.RunCycle(context.Background())
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("version change after a timed-out sample must restart once, ops=%v", h.ops)
	}
}

// A probe that exited cleanly with no output (a saturated host during a large
// package build) read as "exim: 4.98.2 -> " and asked for a restart. It names no
// version: the rule stays quiet, the baseline stays, and the next real version
// is compared with it.
func TestCycleEmptyAppVersionKeepsChangedRuleQuiet(t *testing.T) {
	runner := execxtest.Outputs("containerd v9.9.9")
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, runner, "patch")
	samples := w.artifactSamples

	samples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(t.Context())
	samples.StoreAppReport("containerd", appinspect.Report{Status: appinspect.StatusOK})
	w.RunCycle(t.Context())
	if len(h.ops) != 0 {
		t.Fatalf("an empty version must not restart, ops=%v", h.ops)
	}
	if _, ok := h.eventOf(eventKindError); ok {
		t.Fatalf("an empty version must stay quiet, events=%+v", h.events)
	}

	samples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(t.Context())
	if len(h.ops) != 0 {
		t.Fatalf("the unchanged version after an empty sample must not restart, ops=%v", h.ops)
	}
	samples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.1", Status: appinspect.StatusOK})
	w.RunCycle(t.Context())
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("a real upgrade after an empty sample must restart once, ops=%v", h.ops)
	}
}

// An empty first sample sets no baseline: the first real version does, and
// starting from it fires nothing.
func TestCycleEmptyFirstAppVersionSetsNoBaseline(t *testing.T) {
	runner := execxtest.Outputs("containerd v9.9.9")
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, runner, "patch")
	samples := w.artifactSamples

	samples.StoreAppReport("containerd", appinspect.Report{Status: appinspect.StatusOK})
	w.RunCycle(t.Context())
	samples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(t.Context())
	if len(h.ops) != 0 {
		t.Fatalf("the first real version must become the baseline, ops=%v", h.ops)
	}
}

func TestCycleTimedOutAppProbeDoesNotMatchNegatedChange(t *testing.T) {
	runner := execxtest.Outputs("containerd v9.9.9")
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, runner, "patch")
	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(t.Context())
	w.Rules[0].If = map[string]any{rules.ConditionNot: w.Rules[0].If}
	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Status: "error: timeout after 10s", TimedOut: true})
	w.RunCycle(t.Context())
	if len(h.ops) != 0 {
		t.Fatalf("a negated unknown version must not restart, ops=%v", h.ops)
	}
	if _, ok := h.eventOf(eventKindError); ok {
		t.Fatalf("a timed-out app probe must stay quiet, events=%+v", h.events)
	}
}

func TestTimedOutAppVersionRemainsUnknownInConditionsAndGuards(t *testing.T) {
	samples := NewArtifactSamples()
	samples.RegisterApp("containerd")
	samples.StoreAppReport("containerd", appinspect.Report{Status: "error: timeout after 10s", TimedOut: true})
	w := &Worker{artifactSamples: samples}
	changed := map[string]any{rules.ConditionChanged: map[string]any{rules.FieldApp: "containerd"}}
	for name, node := range map[string]map[string]any{
		"changed": changed,
		"not":     {rules.ConditionNot: changed},
		"and":     {rules.ConditionAnd: []any{changed, changed}},
		"or":      {rules.ConditionOr: []any{changed, changed}},
	} {
		t.Run(name, func(t *testing.T) {
			ev := &rules.Evaluator{ChangedVersion: w.changedAppVersion}
			if match, err := ev.Eval(t.Context(), node); match || err != nil || !ev.Unknown {
				t.Fatalf("condition = %v, %v, unknown=%v; want a quiet unknown", match, err, ev.Unknown)
			}
			guards := []rules.Rule{{Name: "version", Type: rules.RuleGuard, Blocks: []string{string(rules.ActionRestart)}, If: node}}
			if _, err := rules.Guard(t.Context(), guards, string(rules.ActionRestart), ev); err == nil {
				t.Fatal("a guard with an unknown version must fail closed")
			}
		})
	}
}

func TestCycleMissingArtifactAppSkipsChangedRule(t *testing.T) {
	runner := execxtest.Outputs("containerd v9.9.9")
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, runner, "patch")
	samples := NewArtifactSamples()
	samples.RegisterApp("containerd")
	w.artifactSamples = samples

	samples.StoreAppReport("containerd", appinspect.Report{Status: appinspect.StatusNotInstalled})
	w.RunCycle(context.Background())
	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("missing app must not restart, ops=%v", h.ops)
	}
	if _, ok := h.eventOf(eventKindError); ok {
		t.Fatalf("missing app must not emit a rule evaluation error, events=%+v", h.events)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("worker must not re-run a cached missing app probe, calls=%d", len(runner.Calls()))
	}

	samples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("first available app sample must establish a baseline, ops=%v", h.ops)
	}

	samples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.1", Status: appinspect.StatusOK})
	w.RunCycle(context.Background())
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("version change after app installation must restart once, ops=%v", h.ops)
	}
}

func TestCycleAppVersionChangeRespectsLevel(t *testing.T) {
	// At minor level a patch bump is ignored; only a minor bump fires.
	runner := execxtest.Outputs(
		"containerd v1.7.0",
		"containerd v1.7.5", // patch bump — ignored at minor level
		"containerd v1.8.0", // minor bump — fires
	)
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, runner, "minor")

	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(context.Background()) // prime
	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.5", Status: appinspect.StatusOK})
	w.RunCycle(context.Background()) // patch bump
	if len(h.ops) != 0 {
		t.Fatalf("patch bump must not restart at minor level, ops=%v", h.ops)
	}
	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.8.0", Status: appinspect.StatusOK})
	w.RunCycle(context.Background()) // minor bump
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("minor bump must restart, ops=%v", h.ops)
	}
}

func TestCycleAppVersionCommandFailureDoesNotRestartOrAcknowledge(t *testing.T) {
	runner := execxtest.Queued([]execx.Result{
		{Stdout: "containerd v1.7.0", ExitCode: execx.ExitCodeSuccess},
		{Stderr: "missing shared library", ExitCode: 127},
		{Stdout: "containerd v1.7.1", ExitCode: execx.ExitCodeSuccess},
		{Stdout: "containerd v1.7.1", ExitCode: execx.ExitCodeSuccess},
	}...)
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := appVersionWorker(h, nil, "patch")
	w.CheckDeps = checks.Deps{Runner: runner}

	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(context.Background()) // prime baseline at 1.7.0
	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Status: "error: missing shared library"})
	w.RunCycle(context.Background()) // broken binary/version command
	if len(h.ops) != 0 {
		t.Fatalf("broken version command must not restart, ops=%v", h.ops)
	}
	if _, ok := h.eventOf(eventKindError); !ok {
		t.Fatalf("broken version command should emit an error event, events=%+v", h.events)
	}

	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.1", Status: appinspect.StatusOK})
	w.RunCycle(context.Background()) // valid 1.7.1 still differs from 1.7.0
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("failed version sample must not acknowledge baseline, ops=%v", h.ops)
	}

	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.1", Status: appinspect.StatusOK})
	w.RunCycle(context.Background()) // acknowledged by successful restart
	if len(h.ops) != 1 {
		t.Fatalf("acknowledged version must not refire, ops=%v", h.ops)
	}
}

// An alert on an upgraded app stays open while the new binary cannot tell its
// version: a condition that failed to evaluate was not observed false.
func TestOpenAlertOutlivesABrokenVersionCommand(t *testing.T) {
	tree := map[string]any{"rules": map[string]any{"containerd-upgraded": map[string]any{
		"type":  "alert",
		"if":    map[string]any{"changed": map[string]any{"app": "containerd"}},
		"then":  map[string]any{"action": "alert", "message": "containerd was upgraded"},
		"clear": map[string]any{"cycles": 1},
	}}}
	h := &workerHarness{}
	w := h.worker(tree, rules.Policy{}, nil)
	w.artifactSamples = NewArtifactSamples()
	w.artifactSamples.RegisterApp("containerd")
	upgraded := appinspect.Report{Version: "containerd v1.7.1", Status: appinspect.StatusOK}
	for _, report := range []appinspect.Report{
		{Version: "containerd v1.7.0", Status: appinspect.StatusOK},
		upgraded,
		{Status: "exit 127 (want 0)", Output: "error while loading shared libraries"},
		upgraded,
	} {
		w.artifactSamples.StoreAppReport("containerd", report)
		w.RunCycle(t.Context())
	}
	if alerts, recovered := h.countEvents(eventKindAlert), h.countEvents(eventKindRecovered); alerts != 1 || recovered != 0 {
		t.Fatalf("alerts = %d, recovered = %d, want one open alert: %+v", alerts, recovered, h.events)
	}
}

func TestNonOKOperationEmitsEvent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     operation.ResultStatus
		message    string
		wantKind   string
		wantStatus string
	}{
		{"failed", operation.ResultFailed, "systemctl failed", eventKindError, eventStatusFailed},
		{"blocked", operation.ResultBlocked, "lock held", eventKindSuppressed, eventStatusBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &workerHarness{
				cache:    failedCache("http"),
				opResult: operation.Result{Status: tc.status, Message: tc.message},
			}
			w := h.worker(remediationTree("restart-if-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)

			w.RunCycle(context.Background())

			if e, ok := h.eventOf(tc.wantKind); !ok || e.Action != string(rules.ActionRestart) || e.Status != tc.wantStatus {
				t.Fatalf("remediation event = %+v, want kind=%s status=%s", h.events, tc.wantKind, tc.wantStatus)
			}
			if _, ok := h.eventOf(eventKindAction); ok {
				t.Fatalf("%s operation must not emit kind=action: %+v", tc.name, h.events)
			}
		})
	}
}

func TestBlockedOperationDoesNotRecordCooldown(t *testing.T) {
	h := &workerHarness{
		cache:    failedCache("http"),
		opResult: operation.Result{Status: operation.ResultBlocked, Message: "lock held"},
	}
	w := h.worker(remediationTree("restart-if-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)

	w.RunCycle(context.Background())

	if len(h.ops) != 1 {
		t.Fatalf("ops = %v, want [restart]", h.ops)
	}
	if !w.State.LastActionAt.IsZero() {
		t.Fatalf("blocked operation must not record cooldown, LastActionAt=%v", w.State.LastActionAt)
	}
}

func TestOperationCooldownRecording(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       operation.ResultStatus
		message      string
		wantRecorded bool
	}{
		{"preflight failure does not record", operation.ResultPreflightFailed, "storage check failed", false},
		{"executed failure records", operation.ResultFailed, "systemctl failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &workerHarness{
				cache:    failedCache("http"),
				opResult: operation.Result{Status: tc.status, Message: tc.message},
			}
			w := h.worker(remediationTree("restart-if-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)

			w.RunCycle(context.Background())

			if tc.wantRecorded {
				if !w.State.LastActionAt.Equal(t0) {
					t.Fatalf("executed-but-failed remediation should record cooldown, LastActionAt=%v", w.State.LastActionAt)
				}
			} else if !w.State.LastActionAt.IsZero() {
				t.Fatalf("preflight failure must not record cooldown, LastActionAt=%v", w.State.LastActionAt)
			}
		})
	}
}

func TestBlockedOperationRetriesAfterCooldown(t *testing.T) {
	h := &workerHarness{
		cache:    failedCache("http"),
		opResult: operation.Result{Status: operation.ResultBlocked, Message: "lock held"},
	}
	policy := rules.Policy{Cooldown: time.Minute}
	w := h.worker(remediationTree("restart-if-down", "http", "restart"), policy, nil)
	at := t0
	w.Now = func() time.Time { return at }

	w.RunCycle(context.Background())
	h.opResult = operation.Result{Status: operation.ResultOK}
	w.RunCycle(context.Background())
	if len(h.ops) != 1 {
		t.Fatalf("refused operation retried before cooldown: %v", h.ops)
	}
	at = at.Add(policy.Cooldown)
	w.RunCycle(context.Background())

	if len(h.ops) != 2 {
		t.Fatalf("ops = %v, want two restart attempts", h.ops)
	}
	if !w.State.LastActionAt.Equal(at) {
		t.Fatalf("only the successful attempt should record cooldown, LastActionAt=%v", w.State.LastActionAt)
	}
}

func TestCyclePausedDoesNothing(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(remediationTree("restart-if-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)
	w.IsPaused = func() bool { return true }

	w.RunCycle(context.Background())

	if len(h.ops) != 0 {
		t.Errorf("paused worker must run no actions, ops=%v", h.ops)
	}
	if len(h.events) != 0 {
		t.Errorf("paused worker must emit nothing, events=%v", h.events)
	}
}

func TestPausedCycleAdvancesWithoutChecks(t *testing.T) {
	checksCalled := 0
	w := &Worker{
		IsPaused: func() bool { return true },
		Checks: func(context.Context, checks.Deps) map[string]checks.Result {
			checksCalled++
			return nil
		},
	}
	for range 3 {
		w.RunCycle(context.Background())
	}
	if checksCalled != 0 {
		t.Fatalf("paused cycles must not run checks, called %d times", checksCalled)
	}
	if w.cycle != 3 {
		t.Fatalf("cycle = %d, want 3 after three paused ticks", w.cycle)
	}
}

func TestRuntimeVarsSubstitutedInMessage(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	tree := map[string]any{"rules": map[string]any{
		"notify": map[string]any{
			"type": "alert",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "alert", "message": "${service} ${event} at ${date}"},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)

	w.RunCycle(context.Background())

	e, ok := h.eventOf(eventKindAlert)
	if !ok {
		t.Fatalf("no alert emitted: %+v", h.events)
	}
	if strings.Contains(e.Message, "${") {
		t.Errorf("runtime vars not substituted: %q", e.Message)
	}
	want := "web notify at " + t0.Format(time.RFC3339)
	if e.Message != want {
		t.Errorf("message = %q, want %q", e.Message, want)
	}
}

func TestRuleMessageRuntimeContextForChangedPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "web.conf")
	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	tree := map[string]any{"rules": map[string]any{
		"restart-on-change": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"changed": map[string]any{"path": path, "library": "glibc"}},
			"then": map[string]any{"actions": []any{
				map[string]any{"type": "alert", "message": "${change.library} changed at ${change.path}"},
				map[string]any{"type": "restart"},
			}},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)

	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Fatal("baseline cycle must not alert")
	}
	if err := os.WriteFile(path, []byte("v2-larger"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	w.RunCycle(context.Background())

	e, ok := h.eventOf(eventKindAlert)
	if !ok {
		t.Fatalf("no alert emitted: %+v", h.events)
	}
	want := "glibc changed at " + path
	if e.Message != want {
		t.Fatalf("message = %q, want %q", e.Message, want)
	}
}

func TestRuleMessageRuntimeContextForChangedAppVersion(t *testing.T) {
	runner := execxtest.Outputs(
		"containerd v1.7.0",
		"containerd v1.7.1",
	)
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	tree := map[string]any{"rules": map[string]any{
		"restart-on-version-change": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"changed": map[string]any{"app": "containerd", "level": "patch"}},
			"then": map[string]any{"actions": []any{
				map[string]any{"type": "alert", "message": "${change.app} ${change.level} ${change.old_version} -> ${change.new_version}"},
				map[string]any{"type": "restart"},
			}},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	w.CheckDeps = checks.Deps{Runner: runner}
	w.artifactSamples = NewArtifactSamples()
	w.artifactSamples.RegisterApp("containerd")

	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.0", Status: appinspect.StatusOK})
	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Fatal("baseline cycle must not alert")
	}
	w.artifactSamples.StoreAppReport("containerd", appinspect.Report{Version: "containerd v1.7.1", Status: appinspect.StatusOK})
	w.RunCycle(context.Background())

	e, ok := h.eventOf(eventKindAlert)
	if !ok {
		t.Fatalf("no alert emitted: %+v", h.events)
	}
	const want = "containerd patch 1.7.0 -> 1.7.1"
	if e.Message != want {
		t.Fatalf("message = %q, want %q", e.Message, want)
	}
}

func TestRuleMessageRuntimeContextForMetricCheck(t *testing.T) {
	h := &workerHarness{cache: metricCheckCache("mem", map[string]any{
		checks.DataKeyType:      checks.CheckTypeMetric,
		checks.DataKeyScope:     checks.MetricScopeService,
		checks.DataKeyMetric:    "memory",
		checks.DataKeyOp:        ">",
		checks.DataKeyThreshold: "60%",
		checks.DataKeyValue:     73.5,
		checks.DataKeyUnit:      metrics.MetricUnitPercent,
	})}
	tree := map[string]any{"rules": map[string]any{
		"memory-high": map[string]any{
			"type": "alert",
			"if":   map[string]any{"active": map[string]any{"check": "mem"}},
			"for":  map[string]any{"duration": "10m"},
			"then": map[string]any{
				"action":  "alert",
				"message": "During ${rule.duration} (${rule.window}) ${check.name} ${check.type}/${check.metric} ${check.op} ${check.threshold} current ${check.value} on ${service} via ${action} at ${date}",
			},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	now := t0
	w.Now = func() time.Time { return now }
	n := &fakeNotifier{name: "ops"}
	w.Notifiers = map[string]notify.Notifier{"ops": n}
	w.GlobalNotify = []string{"ops"}
	w.GlobalEmission = emission.Policy{Events: emission.ModeEveryCycle, Notify: emission.ModeEveryCycle}

	w.RunCycle(context.Background())
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Fatal("duration window must not fire on the first true cycle")
	}
	now = now.Add(10 * time.Minute)
	w.RunCycle(context.Background())

	want := "During 10m (for 10m) mem metric/memory > 60% current 73.5% on web via alert at " + now.Format(time.RFC3339)
	e, ok := h.eventOf(eventKindAlert)
	if !ok {
		t.Fatalf("no alert emitted: %+v", h.events)
	}
	if e.Message != want {
		t.Fatalf("event message = %q, want %q", e.Message, want)
	}
	if len(n.msgs) != 1 {
		t.Fatalf("notifier messages = %d, want 1", len(n.msgs))
	}
	if n.msgs[0].Body != want {
		t.Fatalf("notification body = %q, want %q", n.msgs[0].Body, want)
	}
	if strings.Contains(n.msgs[0].Subject, "${") {
		t.Fatalf("notification subject kept placeholders: %q", n.msgs[0].Subject)
	}
}

func TestRuleMessageRuntimeContextInlineMetric(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold string
		reading   metrics.Reading
		want      string
	}{
		{"percent", "60%", metrics.Reading{Percent: 66.25, HasPercent: true, Ready: true}, "metric/memory > 60%: 66.25%"},
		{"bytes", "1741594", metrics.Reading{Absolute: 2555904, Unit: metrics.MetricUnitBytes, HasAbsolute: true, Ready: true}, "metric/memory > 1.66 MiB: 2.44 MiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &workerHarness{cache: map[string]checks.Result{}}
			w := h.worker(inlineMetricRule(tc.threshold), rules.Policy{Cooldown: time.Minute}, nil)
			w.CheckDeps.Metrics = func(scope, name string) (metrics.Reading, bool) {
				if scope != checks.MetricScopeService || name != "memory" {
					return metrics.Reading{}, false
				}
				return tc.reading, true
			}

			w.RunCycle(context.Background())

			e, ok := h.eventOf(eventKindAlert)
			if !ok {
				t.Fatalf("no alert emitted: %+v", h.events)
			}
			if e.Message != tc.want {
				t.Fatalf("message = %q, want %q", e.Message, tc.want)
			}
		})
	}
}

func TestRuleMessageRuntimeContextFormatsByteMetric(t *testing.T) {
	h := &workerHarness{cache: metricCheckCache("memory-high", map[string]any{
		checks.DataKeyType:      checks.CheckTypeMetric,
		checks.DataKeyScope:     checks.MetricScopeService,
		checks.DataKeyMetric:    "memory",
		checks.DataKeyOp:        ">",
		checks.DataKeyThreshold: "174159463",
		checks.DataKeyValue:     2555904,
		checks.DataKeyUnit:      metrics.MetricUnitBytes,
	})}
	tree := map[string]any{"rules": map[string]any{
		"memory-high": map[string]any{
			"type": "alert",
			"if":   map[string]any{"active": map[string]any{"check": "memory-high"}},
			"then": map[string]any{"action": "alert", "message": "${check.type}/${check.metric} ${check.op} ${check.threshold}: ${check.value}"},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	w.RunCycle(context.Background())

	e, ok := h.eventOf(eventKindAlert)
	if !ok {
		t.Fatalf("no alert emitted: %+v", h.events)
	}
	if want := "metric/memory > 166.09 MiB: 2.44 MiB"; e.Message != want {
		t.Fatalf("message = %q, want %q", e.Message, want)
	}
}

func TestCycleAlertRecoveryFormatsMetricContext(t *testing.T) {
	tests := []struct {
		name      string
		check     string
		firing    map[string]any
		recovered map[string]any
		want      string
	}{
		{
			name:      "percent",
			check:     "cpu-thread-high",
			firing:    map[string]any{checks.DataKeyType: checks.CheckTypeMetric, checks.DataKeyScope: checks.MetricScopeService, checks.DataKeyMetric: "cpu_thread", checks.DataKeyOp: ">", checks.DataKeyThreshold: "90%", checks.DataKeyValue: 91.25, checks.DataKeyUnit: metrics.MetricUnitPercent},
			recovered: map[string]any{checks.DataKeyType: checks.CheckTypeMetric, checks.DataKeyScope: checks.MetricScopeService, checks.DataKeyMetric: "cpu_thread", checks.DataKeyOp: ">", checks.DataKeyThreshold: "90%", checks.DataKeyValue: 0.1998902696035153, checks.DataKeyUnit: metrics.MetricUnitPercent},
			want:      "rule condition recovered: metric cpu_thread current 0.2% (threshold > 90%)",
		},
		{
			name:      "bytes",
			check:     "memory-high",
			firing:    map[string]any{checks.DataKeyType: checks.CheckTypeMetric, checks.DataKeyScope: checks.MetricScopeService, checks.DataKeyMetric: "memory", checks.DataKeyOp: ">", checks.DataKeyThreshold: "174159463", checks.DataKeyValue: 2555904, checks.DataKeyUnit: metrics.MetricUnitBytes},
			recovered: map[string]any{checks.DataKeyType: checks.CheckTypeMetric, checks.DataKeyScope: checks.MetricScopeService, checks.DataKeyMetric: "memory", checks.DataKeyOp: ">", checks.DataKeyThreshold: "174159463", checks.DataKeyValue: 2555904, checks.DataKeyUnit: metrics.MetricUnitBytes},
			want:      "rule condition recovered: metric memory current 2.44 MiB (threshold > 166.09 MiB)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := &workerHarness{cache: map[string]checks.Result{tc.check: {Check: tc.check, Data: tc.firing}}}
			tree := map[string]any{"rules": map[string]any{"alert-if-" + tc.check: map[string]any{"type": "alert", "if": map[string]any{"failed": map[string]any{"check": tc.check}}, "then": map[string]any{"action": "alert", "message": tc.check + " is high"}}}}
			w := h.worker(tree, rules.Policy{}, nil)
			now := t0
			w.Now = func() time.Time { return now }
			w.RunCycle(context.Background())
			h.cache[tc.check] = checks.Result{Check: tc.check, OK: true, Data: tc.recovered}
			w.RunCycle(context.Background()) // opens the default clear window
			now = now.Add(rules.DefaultClearWindow + time.Minute)
			w.RunCycle(context.Background())
			e, ok := h.eventOf(eventKindRecovered)
			if !ok {
				t.Fatalf("no recovered event emitted: %+v", h.events)
			}
			if e.Message != tc.want {
				t.Fatalf("recovered message = %q, want %q", e.Message, tc.want)
			}
		})
	}
}

func TestCycleNoFireWhenHealthy(t *testing.T) {
	h := &workerHarness{cache: map[string]checks.Result{"http": {Check: "http", OK: true}}}
	w := h.worker(remediationTree("restart-if-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)

	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("healthy service must not act, ops=%v", h.ops)
	}
}

func TestCycleCooldownSuppresses(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	remediationState := &rules.RemediationState{LastActionAt: t0.Add(-30 * time.Second)} // within a 1m cooldown
	w := h.worker(remediationTree("restart-if-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, remediationState)

	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("cooldown must suppress the action, ops=%v", h.ops)
	}
	if e, ok := h.eventOf(eventKindSuppressed); !ok || e.Message != "cooldown" {
		t.Errorf("expected a cooldown suppression event: %+v", h.events)
	}
}

func TestCycleCooldownSkipsToNextFiringRule(t *testing.T) {
	// restart is in cooldown; a later alert-only remediation rule still notifies.
	tree := map[string]any{"rules": map[string]any{
		"a-restart": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "restart"},
		},
		"b-notify": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "alert", "message": "http still down"},
		},
	}}
	h := &workerHarness{cache: failedCache("http")}
	remediationState := &rules.RemediationState{LastActionAt: t0.Add(-30 * time.Second)}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, remediationState)

	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("cooldown must suppress restart, ops=%v", h.ops)
	}
	if e, ok := h.eventOf(eventKindSuppressed); !ok || e.Rule != "a-restart" {
		t.Fatalf("expected restart suppressed-by-cooldown: %+v", h.events)
	}
	if e, ok := h.eventOf(eventKindAlert); !ok || e.Rule != "b-notify" || e.Message != "http still down" {
		t.Fatalf("later firing rule must still alert: %+v", h.events)
	}
}

func TestCycleGuardBlocksThenNextRuleWins(t *testing.T) {
	// restart is guard-blocked; a second remediation rule (stop) is not -> stop wins.
	tree := map[string]any{"rules": map[string]any{
		"a-restart": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "restart"},
		},
		"b-stop": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "stop"},
		},
		"guard-restart": map[string]any{
			"type":   "guard",
			"blocks": []any{"restart"},
			"if":     map[string]any{"active": map[string]any{"check": "backup"}},
			"then":   map[string]any{"action": "block", "message": "backup running"},
		},
	}}
	h := &workerHarness{
		cache:    map[string]checks.Result{"http": {Check: "http", OK: false}, "backup": {Check: "backup", OK: true}},
		opResult: operation.Result{Status: operation.ResultOK},
	}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)

	w.RunCycle(context.Background())
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionStop) {
		t.Fatalf("ops = %v, want [stop] (restart blocked, first non-blocked wins)", h.ops)
	}
	if e, ok := h.eventOf(eventKindSuppressed); !ok || e.Action != string(rules.ActionRestart) {
		t.Errorf("expected restart suppressed-by-guard event: %+v", h.events)
	}
}

func TestCycleAlertFires(t *testing.T) {
	tree := map[string]any{"rules": map[string]any{
		"warn-down": map[string]any{
			"type": "alert",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "alert", "message": "http is down"},
		},
	}}
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(tree, rules.Policy{}, nil)

	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("alert must not operate, ops=%v", h.ops)
	}
	if e, ok := h.eventOf(eventKindAlert); !ok || e.Message != "http is down" {
		t.Errorf("expected alert event: %+v", h.events)
	}
}

func TestCycleForWindowDelaysAction(t *testing.T) {
	tree := remediationTreeFor("down", "cycles", 3)
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	// No cooldown so the only gate is the for-window.
	w := h.worker(tree, rules.Policy{}, nil)

	// Three consecutive failing cycles: no action until the third.
	w.RunCycle(context.Background())
	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("must not act before 3 consecutive failures, ops=%v", h.ops)
	}
	w.RunCycle(context.Background())
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("ops = %v, want [restart] on the third failing cycle", h.ops)
	}
}

func TestCycleForDurationWindowDelaysAction(t *testing.T) {
	tree := remediationTreeFor("down", "duration", "6m")
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(tree, rules.Policy{}, nil)
	now := t0
	w.Now = func() time.Time { return now }

	w.RunCycle(context.Background())
	now = now.Add(5 * time.Minute)
	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("must not act before duration elapses, ops=%v", h.ops)
	}
	now = now.Add(time.Minute)
	w.RunCycle(context.Background())
	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("ops = %v, want [restart] after 6m", h.ops)
	}
}

func TestCycleForWindowResetsOnRecovery(t *testing.T) {
	tree := remediationTreeFor("down", "cycles", 2)
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(tree, rules.Policy{}, nil)

	h.cache = failedCache("http")
	w.RunCycle(context.Background()) // fail 1
	h.cache = map[string]checks.Result{"http": {Check: "http", OK: true}}
	w.RunCycle(context.Background()) // healthy -> streak resets
	h.cache = failedCache("http")
	w.RunCycle(context.Background()) // fail 1 again, not 2 yet
	if len(h.ops) != 0 {
		t.Fatalf("recovery must reset the streak, ops=%v", h.ops)
	}
}

func TestCycleBackoffGrowsAndRecovers(t *testing.T) {
	tree := remediationTree("restart-if-down", "http", "restart")
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	policy := rules.Policy{Cooldown: time.Minute, Backoff: &rules.Backoff{Initial: 2 * time.Minute, Factor: 2}}
	remediationState := &rules.RemediationState{}
	w := h.worker(tree, policy, remediationState)

	// First failing cycle acts and arms the backoff.
	w.RunCycle(context.Background())
	if len(h.ops) != 1 || remediationState.CurrentBackoff != 2*time.Minute {
		t.Fatalf("after first action: ops=%v backoff=%v", h.ops, remediationState.CurrentBackoff)
	}

	// A healthy cycle resets the backoff.
	h.cache = map[string]checks.Result{"http": {Check: "http", OK: true}}
	w.RunCycle(context.Background())
	if remediationState.CurrentBackoff != 0 {
		t.Fatalf("healthy cycle should reset backoff, got %v", remediationState.CurrentBackoff)
	}
}

func TestCycleMultiActionRunsAlertThenOperation(t *testing.T) {
	tree := map[string]any{"rules": map[string]any{
		"down": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"actions": []any{
				map[string]any{"type": "alert", "message": "http is down, restarting"},
				map[string]any{"type": "restart"},
			}},
		},
	}}
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)

	w.RunCycle(context.Background())

	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionRestart) {
		t.Fatalf("ops = %v, want [restart]", h.ops)
	}
	if e, ok := h.eventOf(eventKindAlert); !ok || e.Message != "http is down, restarting" {
		t.Fatalf("expected the alert action to also fire: %+v", h.events)
	}
	if _, ok := h.eventOf(eventKindAction); !ok {
		t.Fatalf("expected the restart action event")
	}
}

func TestCycleMultiActionSuppressedDoesNotAlert(t *testing.T) {
	// When the operation is suppressed by cooldown, the rule's alert does not
	// fire either (no alert spam every cycle).
	tree := map[string]any{"rules": map[string]any{
		"down": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"actions": []any{
				map[string]any{"type": "alert", "message": "down"},
				map[string]any{"type": "restart"},
			}},
		},
	}}
	h := &workerHarness{cache: failedCache("http")}
	remediationState := &rules.RemediationState{LastActionAt: t0.Add(-30 * time.Second)}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, remediationState)

	w.RunCycle(context.Background())
	if len(h.ops) != 0 {
		t.Fatalf("cooldown must suppress, ops=%v", h.ops)
	}
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Fatalf("alert must not fire while suppressed: %+v", h.events)
	}
}

func TestCycleAtMostOneRemediation(t *testing.T) {
	tree := map[string]any{"rules": map[string]any{
		"a": map[string]any{"type": "remediation", "if": map[string]any{"failed": map[string]any{"check": "http"}}, "then": map[string]any{"action": "restart"}},
		"b": map[string]any{"type": "remediation", "if": map[string]any{"failed": map[string]any{"check": "http"}}, "then": map[string]any{"action": "restart"}},
	}}
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)

	w.RunCycle(context.Background())
	if len(h.ops) != 1 {
		t.Fatalf("at most one remediation per cycle, ops=%v", h.ops)
	}
}

// A rule whose episode opens in the cycle another rule acts in waits its turn, and
// says so: it would otherwise recover later without ever having been announced.
func TestCycleReportsTheRuleBehindTheOneThatActed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dryRun bool
		kind   string
	}{
		{name: "live", kind: eventKindSuppressed},
		{name: "dry run", dryRun: true, kind: eventKindDryRun},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := remediationTree("a-restart", "http", "restart")
			behind := remediationTree("b-restart", "libs", "restart")["rules"].(map[string]any)["b-restart"].(map[string]any)
			behind["dry_run"] = tc.dryRun
			tree["rules"].(map[string]any)["b-restart"] = behind
			h := &workerHarness{cache: map[string]checks.Result{"http": {Check: "http"}, "libs": {Check: "libs"}}, opResult: operation.Result{Status: operation.ResultOK}}
			w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
			w.RunCycle(t.Context())
			w.RunCycle(t.Context())
			if len(h.ops) != 1 {
				t.Fatalf("ops = %v, want one restart", h.ops)
			}
			var reported []Event
			for _, e := range h.events {
				if e.Rule == "b-restart" {
					reported = append(reported, e)
				}
			}
			if len(reported) != 1 || reported[0].Kind != tc.kind || !strings.Contains(reported[0].Message, "rule a-restart acted in this cycle") {
				t.Fatalf("events of b-restart = %+v, want one %s naming the rule that acted", reported, tc.kind)
			}
		})
	}
}

// TestWorkerFiresSuppressesSystemMetricRemediation locks the second defense
// layer for safety invariant 13: even a hand-built remediation rule (one that
// never went through ParseRules) reading a scope: system metric must not
// fire — fires() suppresses it and reports the anomaly as an error event.
func TestWorkerFiresSuppressesSystemMetricRemediation(t *testing.T) {
	var events []Event
	w := &Worker{Service: "svc", Emit: func(e Event) { events = append(events, e) }}
	ev := &rules.Evaluator{Deps: checks.Deps{Metrics: func(scope, name string) (metrics.Reading, bool) {
		return metrics.Reading{Percent: 99, HasPercent: true, Ready: true}, true
	}}}
	r := rules.Rule{
		Name: "bad",
		Type: rules.RuleRemediation,
		If:   map[string]any{"metric": map[string]any{"scope": "system", "name": "total_memory", "op": ">", "value": "90%"}},
	}
	if w.fires(context.Background(), ev, r, t0, nil).firing {
		t.Fatal("a system-metric remediation rule must never fire")
	}
	if len(events) != 1 || events[0].Kind != eventKindError || !strings.Contains(events[0].Message, "alert rules") {
		t.Fatalf("events = %+v, want one error explaining the suppression", events)
	}

	events = nil
	r = rules.Rule{
		Name: "bad-inline-probe",
		Type: rules.RuleRemediation,
		If: map[string]any{"failed": map[string]any{
			"metric": map[string]any{"scope": "system", "name": "total_memory", "op": ">", "value": "90%"},
		}},
	}
	if w.fires(context.Background(), ev, r, t0, nil).firing {
		t.Fatal("an inline system-metric remediation probe must never fire")
	}
	if len(events) != 1 || events[0].Kind != eventKindError || !strings.Contains(events[0].Message, "alert rules") {
		t.Fatalf("inline events = %+v, want one error explaining the suppression", events)
	}

	events = nil
	w.MetricChecks = map[string]any{
		"machine-hot": map[string]any{"type": "metric", "scope": "system", "name": "total_cpu", "op": ">", "value": "90%"},
	}
	r = rules.Rule{
		Name: "bad-check-ref",
		Type: rules.RuleRemediation,
		If:   map[string]any{"active": map[string]any{"check": "machine-hot"}},
	}
	if w.fires(context.Background(), ev, r, t0, nil).firing {
		t.Fatal("a remediation rule referencing a system metric check must never fire")
	}
	if len(events) != 1 || events[0].Kind != eventKindError || !strings.Contains(events[0].Message, "alert rules") {
		t.Fatalf("check-ref events = %+v, want one error explaining the suppression", events)
	}

	// The same metric on an alert rule keeps working.
	r.Type = rules.RuleAlert
	r.If = map[string]any{"metric": map[string]any{"scope": "system", "name": "total_memory", "op": ">", "value": "90%"}}
	if !w.fires(context.Background(), ev, r, t0, nil).firing {
		t.Fatal("an alert rule on the same system metric must still fire")
	}
}

// TestWorkerRemediationReloadOperates locks the reload action end to end at
// the worker: validation accepts action: reload, so OperationAction must
// recognize it and run it through the shared engine — before this, a reload
// remediation fell into the alert-only branch and silently did nothing.
func TestWorkerRemediationReloadOperates(t *testing.T) {
	h := &workerHarness{
		cache:    failedCache("config"),
		opResult: operation.Result{Status: operation.ResultOK},
	}
	w := h.worker(remediationTree("reload-on-bad-config", "config", "reload"), rules.Policy{Cooldown: time.Minute}, nil)
	w.RunCycle(context.Background())

	if len(h.ops) != 1 || h.ops[0] != string(rules.ActionReload) {
		t.Fatalf("ops = %v, want one reload through the engine", h.ops)
	}
	if w.State.LastActionAt.IsZero() {
		t.Fatal("an executed reload must record remediation state (cooldown)")
	}
}

// TestWorkerDryRunEvaluatesButDoesNotAct verifies the core dry-run remediation
// behavior: conditions/windows/guards/policy are all evaluated and appropriate
// events are emitted, but no Operate is called and real RemediationState is not
// mutated.
func TestWorkerDryRunEvaluatesButDoesNotAct(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	tree := remediationTree("restart-if-down", "http", "restart")
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	w.DryRun = true

	w.RunCycle(context.Background())

	if len(h.ops) != 0 {
		t.Fatalf("dry-run mode executed ops=%v; must not call Operate", h.ops)
	}
	ev, ok := h.eventOf(eventKindDryRun)
	if !ok {
		t.Fatalf("no dry-run event emitted; events=%+v", h.events)
	}
	if ev.Action != string(rules.ActionRestart) || !strings.Contains(ev.Message, "would") {
		t.Fatalf("dry-run event = %+v, want action=restart and 'would' in message", ev)
	}
	if !w.State.LastActionAt.IsZero() || len(w.State.RecentActions) != 0 {
		t.Error("dry-run must not Record remediation state (no pollution of real cooldown)")
	}
}

// TestWorkerRuleDryRunSimulatesItsRule verifies a rule can rehearse on a service
// that acts for real: its operation only reports what it would do, and the
// remediation state stays untouched.
func TestWorkerRuleDryRunSimulatesItsRule(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	tree := remediationTree("restart-if-down", "http", "restart")
	tree["rules"].(map[string]any)["restart-if-down"].(map[string]any)[rules.RuleFieldDryRun] = true
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)

	w.RunCycle(context.Background())

	if len(h.ops) != 0 {
		t.Fatalf("rule dry_run executed ops=%v; must not call Operate", h.ops)
	}
	if ev, ok := h.eventOf(eventKindDryRun); !ok || ev.Action != string(rules.ActionRestart) {
		t.Fatalf("dry-run event = %+v (found %v), events=%+v", ev, ok, h.events)
	}
	if !w.State.LastActionAt.IsZero() || len(w.State.RecentActions) != 0 {
		t.Error("rule dry_run must not record remediation state")
	}
}

func TestWorkerRuleDryRunSendsOnlyWallAlerts(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	tree := alertRuleTree(nil)
	tree["rules"].(map[string]any)["warn-down"].(map[string]any)[rules.RuleFieldDryRun] = true
	w := h.worker(tree, rules.Policy{}, nil)
	email := &fakeNotifier{name: "ops-email", typ: "email"}
	wall := &fakeNotifier{name: "wall", typ: "wall"}
	w.Notifiers = map[string]notify.Notifier{"ops-email": email, "wall": wall}
	w.GlobalNotify = []string{"ops-email", "wall"}

	w.RunCycle(context.Background())

	if len(email.msgs) != 0 {
		t.Fatalf("rule dry_run must suppress non-console notifications, got %d", len(email.msgs))
	}
	if len(wall.msgs) != 1 {
		t.Fatalf("rule dry_run must still send wall notification, got %d", len(wall.msgs))
	}
}

// TestWorkerDryRunReportsSuppression verifies that when a firing rule would be
// blocked (here by the cooldown policy), dry-run mode still emits a dry-run
// event whose message records why the action would have been suppressed, and
// that the seeded cooldown state is left untouched.
func TestWorkerDryRunReportsSuppression(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	remediationState := &rules.RemediationState{LastActionAt: t0.Add(-30 * time.Second)} // within a 1m cooldown
	tree := remediationTree("restart-if-down", "http", "restart")
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, remediationState)
	w.DryRun = true

	w.RunCycle(context.Background())

	if len(h.ops) != 0 {
		t.Fatalf("dry-run mode executed ops=%v; must not call Operate", h.ops)
	}
	if _, ok := h.eventOf(eventKindSuppressed); ok {
		t.Fatalf("dry-run mode must report via a dry-run event, not a plain suppressed one; events=%+v", h.events)
	}
	ev, ok := h.eventOf(eventKindDryRun)
	if !ok {
		t.Fatalf("no dry-run event emitted; events=%+v", h.events)
	}
	if ev.Action != string(rules.ActionRestart) || !strings.Contains(ev.Message, "suppressed: cooldown") {
		t.Fatalf("dry-run event = %+v, want action=restart and 'suppressed: cooldown' in message", ev)
	}
	if !w.State.LastActionAt.Equal(t0.Add(-30 * time.Second)) {
		t.Errorf("dry-run must not mutate the seeded cooldown state, LastActionAt=%v", w.State.LastActionAt)
	}
}

func TestWorkerDryRunHealthyCycleDoesNotRecoverBackoff(t *testing.T) {
	h := &workerHarness{cache: map[string]checks.Result{"http": {Check: "http", OK: true}}}
	remediationState := &rules.RemediationState{CurrentBackoff: 5 * time.Minute}
	tree := remediationTree("restart-if-down", "http", "restart")
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, remediationState)
	w.DryRun = true

	w.RunCycle(context.Background())

	if w.State.CurrentBackoff != 5*time.Minute {
		t.Fatalf("dry-run healthy cycle mutated backoff = %s, want 5m", w.State.CurrentBackoff)
	}
}

func TestWorkerDryRunSendsOnlyWallAlerts(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	tree := alertRuleTree(nil)
	w := h.worker(tree, rules.Policy{}, nil)
	email := &fakeNotifier{name: "ops-email", typ: "email"}
	wall := &fakeNotifier{name: "wall", typ: "wall"}
	w.Notifiers = map[string]notify.Notifier{"ops-email": email, "wall": wall}
	w.GlobalNotify = []string{"ops-email", "wall"}
	w.DryRun = true

	w.RunCycle(context.Background())

	if len(email.msgs) != 0 {
		t.Fatalf("dry-run must suppress non-console notifications, got %d", len(email.msgs))
	}
	if len(wall.msgs) != 1 {
		t.Fatalf("dry-run must still send wall notification, got %d", len(wall.msgs))
	}
	if _, ok := h.eventOf(eventKindAlert); !ok {
		t.Fatalf("dry-run alert rule should still emit alert event: %+v", h.events)
	}
	if _, ok := h.eventOf(eventKindNotify); !ok {
		t.Fatalf("dry-run wall notification should emit notify event: %+v", h.events)
	}
}

func TestWorkerSettlesInactiveBackendOnObserveOnly(t *testing.T) {
	ready := NewReadiness(string(servicemgr.BackendSystemd))
	settling := NewSettling(ready)
	settling.Reset([]string{SettlingServiceKey("web")})
	ready.ExpectFirstCycles(1)

	var checksRan int
	w := &Worker{
		Service:  "web",
		Settling: settling,
		CheckDeps: checks.Deps{
			Status: func(context.Context) (servicemgr.Status, error) {
				return servicemgr.StatusInactive, nil
			},
		},
		Checks: func(context.Context, checks.Deps) map[string]checks.Result {
			checksRan++
			return nil
		},
	}

	w.RunCycle(context.Background())

	if checksRan != 0 {
		t.Fatalf("inactive observe-only cycle ran checks %d times, want 0", checksRan)
	}
	if !settling.Observed(SettlingServiceKey("web")) {
		t.Fatal("inactive backend must complete startup observation")
	}
	if rep := ready.Report(context.Background()); !rep.Ready || rep.Status != TargetStateOK {
		t.Fatalf("readiness = %+v, want ready after inactive observe-only cycle", rep)
	}
}

func TestSettlingDuplicateServiceAndAppNamesAdvanceReadiness(t *testing.T) {
	ready := NewReadiness(string(servicemgr.BackendSystemd))
	settling := NewSettling(ready)
	settling.Reset([]string{SettlingServiceKey("redis"), SettlingAppKey("redis")})
	ready.ExpectFirstCycles(2)

	settling.MarkObserved(SettlingServiceKey("redis"))
	settling.MarkObserved(SettlingAppKey("redis"))

	if !ready.Report(context.Background()).Ready {
		t.Fatal("service and app monitors with the same display name must both advance readiness")
	}
}

func TestPanicRemediationAlertsHonorEmission(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want int
	}{
		{emission.ModeOnChange, 1},
		{emission.ModeEveryCycle, 3},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
			w := h.worker(remediationTree("down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)
			w.Rules[0].Actions = append(w.Rules[0].Actions, rules.Action{Type: rules.ActionAlert, Message: "http is down"})
			w.GlobalEmission = emission.Policy{Events: tc.mode, Notify: emission.ModeOnChange}
			n := &fakeNotifier{name: "ops"}
			w.Notifiers = map[string]notify.Notifier{"ops": n}
			w.GlobalNotify = []string{"ops"}
			panicking := true
			w.InPanic = func() bool { return panicking }
			for range 3 {
				w.RunCycle(t.Context())
			}
			if got := h.countEvents(eventKindAlert); got != tc.want {
				t.Fatalf("alerts=%d, want %d", got, tc.want)
			}
			if len(h.ops) != 0 || len(n.msgs) != 0 || !w.State.LastActionAt.IsZero() {
				t.Fatal("panic executed action, delivered alert or recorded cooldown")
			}
			panicking = false
			w.RunCycle(t.Context())
			if len(h.ops) != 1 || len(n.msgs) != 1 || h.countEvents(eventKindAlert) != tc.want+1 {
				t.Fatalf("panic recovery: ops=%v messages=%v events=%v", h.ops, n.msgs, h.events)
			}
		})
	}
}

// undecidedHTTPCycles are the readings that leave a remediation rule on http
// unable to observe its condition.
func undecidedHTTPCycles() map[string]map[string]checks.Result {
	return map[string]map[string]checks.Result{
		"busy":    {"http": {Check: "http", Busy: true, Message: "server busy: Too many connections"}},
		"skipped": {"http": {Check: "http", OK: true, Skipped: true, Message: "requires not met"}},
	}
}

// Only an observed healthy cycle is a healthy one: a cycle whose remediation
// condition is unknown neither decays the backoff nor recovers the episode, so
// a crash-looping server that also refuses the monitor while it starts is not
// restarted again before its backoff runs out.
func TestUndecidedCycleKeepsTheRemediationBackoff(t *testing.T) {
	for name, undecided := range undecidedHTTPCycles() {
		t.Run(name, func(t *testing.T) {
			h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
			w := h.worker(remediationTree("restart-on-down", "http", "restart"),
				rules.Policy{Cooldown: time.Minute, Backoff: &rules.Backoff{Initial: 30 * time.Minute, Factor: 2}}, nil)
			at := t0
			w.Now = func() time.Time { return at }
			w.RunCycle(t.Context())

			at = at.Add(2 * time.Minute)
			h.cache = undecided
			w.RunCycle(t.Context())
			if w.State.CurrentBackoff == 0 || h.ruleRecoveries("restart-on-down") != 0 {
				t.Fatalf("after an undecided cycle backoff = %s, events = %+v; want the backoff and the episode kept", w.State.CurrentBackoff, h.events)
			}

			at = at.Add(time.Minute)
			h.cache = failedCache("http")
			w.RunCycle(t.Context())
			if !eq(h.ops, []string{"restart"}) {
				t.Fatalf("ops = %v, want the second restart held back by the backoff", h.ops)
			}

			at = at.Add(time.Minute)
			h.cache = map[string]checks.Result{"http": {Check: "http", OK: true}}
			w.RunCycle(t.Context())
			if w.State.CurrentBackoff != 0 || h.ruleRecoveries("restart-on-down") != 1 {
				t.Fatalf("after an observed healthy cycle backoff = %s, events = %+v; want 0 and one rule recovery", w.State.CurrentBackoff, h.events)
			}
		})
	}
}

// An undecided cycle does not release an engine refusal either: the refused
// remediation still waits its cooldown.
func TestUndecidedCycleKeepsAPendingRefusal(t *testing.T) {
	for name, undecided := range undecidedHTTPCycles() {
		t.Run(name, func(t *testing.T) {
			h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultPreflightFailed, Message: "preflight failed"}}
			w := h.worker(remediationTree("restart-on-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)
			at := t0
			w.Now = func() time.Time { return at }
			w.RunCycle(t.Context())

			at = at.Add(20 * time.Second)
			h.cache = undecided
			w.RunCycle(t.Context())

			at = at.Add(20 * time.Second)
			h.cache = failedCache("http")
			w.RunCycle(t.Context())
			if !eq(h.ops, []string{"restart"}) {
				t.Fatalf("ops = %v, want the refused restart to wait its cooldown", h.ops)
			}
			if _, pending := w.refusedRemediations["restart-on-down"]; !pending {
				t.Fatal("the refusal must survive an undecided cycle")
			}
		})
	}
}

// A rule whose condition cannot be evaluated has not been observed false either.
func TestUnevaluableRemediationKeepsTheBackoff(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(remediationTree("restart-on-down", "http", "restart"),
		rules.Policy{Cooldown: time.Minute, Backoff: &rules.Backoff{Initial: 30 * time.Minute, Factor: 2}}, nil)
	at := t0
	w.Now = func() time.Time { return at }
	w.RunCycle(t.Context())

	at = at.Add(2 * time.Minute)
	h.cache = map[string]checks.Result{}
	w.RunCycle(t.Context())
	if w.State.CurrentBackoff == 0 || h.ruleRecoveries("restart-on-down") != 0 {
		t.Fatalf("backoff = %s, events = %+v; want the backoff and the episode kept", w.State.CurrentBackoff, h.events)
	}
}

func (h *workerHarness) ruleRecoveries(rule string) int {
	var count int
	for _, e := range h.events {
		if e.Kind == eventKindRecovered && e.Rule == rule {
			count++
		}
	}
	return count
}

// A socket-activated unit waiting for its socket reads idle for the declared
// service check, and an inline service leaf must read it the same way: a rule
// that starts an inactive service would otherwise start a unit that its
// activation unit starts on demand.
func TestInlineServiceLeavesReadTheIdleStatus(t *testing.T) {
	for name, cond := range map[string]map[string]any{
		"service leaf": {"service": map[string]any{"state": "inactive"}},
		"failed leaf":  {"failed": map[string]any{"service": map[string]any{"expect": "active"}}},
	} {
		t.Run(name, func(t *testing.T) {
			h := &workerHarness{cache: map[string]checks.Result{}, opResult: operation.Result{Status: operation.ResultOK}}
			w := h.worker(map[string]any{"rules": map[string]any{
				"start-if-down": map[string]any{"type": "remediation", "if": cond, "then": map[string]any{"action": "start"}},
			}}, rules.Policy{Cooldown: time.Minute}, nil)
			w.CheckDeps.Status = func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusInactive, nil }
			w.CycleStatus = func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusIdle, nil }

			w.RunCycle(t.Context())

			if len(h.ops) != 0 || len(h.events) != 0 {
				t.Fatalf("ops = %v, events = %+v; want an idle unit left to its activation unit", h.ops, h.events)
			}
		})
	}
}

// An operator restart that starts and finishes while this cycle's checks run
// leaves the marker in "settling". The cycle read the marker before the checks,
// so it must not act on the down reading they took in the middle of it.
func TestWorkerIgnoresReadingsTakenDuringAnOperation(t *testing.T) {
	store := newFakeStore()
	store.now = func() time.Time { return t0 }
	h := &workerHarness{cache: failedCache("http")}
	tree := map[string]any{"rules": map[string]any{
		"restart-if-down": map[string]any{
			"type": "remediation",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "restart"},
		},
		"warn-down": map[string]any{
			"type": "alert",
			"if":   map[string]any{"failed": map[string]any{"check": "http"}},
			"then": map[string]any{"action": "alert", "message": "http is down"},
		},
	}}
	w := h.worker(tree, rules.Policy{Cooldown: time.Minute}, nil)
	w.OperationSettling = store
	w.Checks = func(context.Context, checks.Deps) map[string]checks.Result {
		if err := store.SetOperationSettling("web", state.OperationSettlingSettling); err != nil {
			t.Fatalf("SetOperationSettling: %v", err)
		}
		return h.cache
	}
	var slaRecorded bool
	w.RecordCycle = func(_ context.Context, cycle cycleRecord) { slaRecorded = cycle.recordAvailability }

	w.RunCycle(context.Background())

	if len(h.ops) != 0 {
		t.Errorf("worker restarted a service an operator had just restarted: ops=%v", h.ops)
	}
	if _, ok := h.eventOf(eventKindAlert); ok {
		t.Errorf("alert emitted for a reading taken during the operation: %+v", h.events)
	}
	if slaRecorded {
		t.Errorf("SLA sample recorded for a reading taken during the operation")
	}
	if _, found, _ := store.OperationSettling("web"); !found {
		t.Errorf("the operation marker was cleared before its settling observation")
	}
}
