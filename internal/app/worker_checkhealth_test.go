package app

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/operation"
	"sermo/internal/rules"
	"sermo/internal/severity"
	"sermo/internal/state"
)

// runCycles drives n cycles over a worker whose check cache is produced by
// next(), collecting every emitted event.
func runCycles(t *testing.T, next func(cycle int) map[string]checks.Result, n int) []Event {
	t.Helper()
	var events []Event
	cycle := 0
	w := &Worker{
		Service: "web",
		Checks: func(context.Context, checks.Deps) map[string]checks.Result {
			cycle++
			return next(cycle)
		},
		Emit: func(e Event) { events = append(events, e) },
	}
	for range n {
		w.RunCycle(context.Background())
	}
	return events
}

func kinds(events []Event) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.Kind)
	}
	return out
}

// A required check that fails with no rule bound to it used to move the
// dashboard to "failed" and write nothing: 17 services fleet-wide sat in that
// state, including a smartd whose unit had failed hours before. The transition
// must reach the event log exactly once, and the recovery too.
func TestRequiredCheckFailureIsReportedOnceAndRecovers(t *testing.T) {
	events := runCycles(t, func(c int) map[string]checks.Result {
		if c <= 3 {
			return map[string]checks.Result{"service": {Check: "service", OK: c == 1, Message: "status failed (want active)"}}
		}
		return map[string]checks.Result{"service": {Check: "service", OK: true, Message: "status active (want active)"}}
	}, 5)

	if got := kinds(events); len(got) != 2 || got[0] != eventKindFiring || got[1] != eventKindRecovered {
		t.Fatalf("kinds = %v, want exactly [firing recovered]", got)
	}
	if events[0].Service != "web" {
		t.Fatalf("event service = %q, want web", events[0].Service)
	}
	if events[0].Message != "check service: status failed (want active)" {
		t.Fatalf("firing message = %q, want the check name and its own diagnostic", events[0].Message)
	}
}

// A reload builds the checks again while the service is already observed, so the
// first sample of a counter check reaches the health events and the SLA. It
// measures nothing, and used to raise an "unavailable" alarm that the next
// cycle recovered.
func TestCounterBaselineIsNotAFailedServiceCheck(t *testing.T) {
	var total uint64
	deps, counters := counterChecks(&total)
	for _, tt := range counters {
		checkType := cfgval.AsString(tt.entry["type"])
		t.Run(checkType, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				check, err := checks.BuildInline(checkType, tt.entry, deps)
				if err != nil {
					t.Fatal(err)
				}
				events := runCycles(t, func(cycle int) map[string]checks.Result {
					time.Sleep(time.Second)
					cache := map[string]checks.Result{checkType: check.Run(t.Context())}
					if !requiredChecksOK(cache) {
						t.Errorf("cycle %d took the service down: %+v", cycle, cache)
					}
					return cache
				}, 2)
				if len(events) != 0 {
					t.Fatalf("an idle counter raised events: %+v", events)
				}
			})
		})
	}
}

// Persistent snapshots are the durable record of the last check-health edge.
// Restoring them on daemon startup prevents a still-failing check from opening
// a duplicate event while preserving the eventual recovery transition.
func TestRestoredCheckFailureDoesNotRepeatFiringAndRecovers(t *testing.T) {
	snapshots := NewSnapshots()
	snapshots.publishConfigured("web", map[string]checks.Result{
		"service": {Check: "service", OK: false, Message: "status failed (want active)"},
	}, map[string]bool{"service": true}, map[string]string{"service": "service"}, testServiceSnapshotConfigID)

	var events []Event
	cycle := 0
	w := &Worker{
		Service:       "web",
		checkEpisodes: checkEpisodesFromSnapshots(snapshots, "web", map[string]string{"service": "service"}, testServiceSnapshotConfigID),
		Checks: func(context.Context, checks.Deps) map[string]checks.Result {
			cycle++
			return map[string]checks.Result{
				"service": {
					Check: "service", OK: cycle > 1,
					Message: "status failed (want active)",
				},
			}
		},
		Emit: func(e Event) { events = append(events, e) },
	}
	w.RunCycle(context.Background())
	w.RunCycle(context.Background())

	if got := kinds(events); len(got) != 1 || got[0] != eventKindRecovered {
		t.Fatalf("kinds = %v, want only [recovered]", got)
	}
}

func TestCheckFailureRestoreRejectsStaleSnapshots(t *testing.T) {
	tests := []struct {
		name       string
		result     checks.Result
		storedType string
		current    map[string]string
		want       map[string]checkEpisode
	}{
		{
			name: "matching failure", result: checks.Result{Check: "service", OK: false},
			storedType: "service", current: map[string]string{"service": "service"},
			want: map[string]checkEpisode{"service": {held: severity.Error, restored: true}},
		},
		{
			name: "matching health", result: checks.Result{Check: "service", OK: true},
			storedType: "service", current: map[string]string{"service": "service"},
			// A healthy check has no open episode to restore.
		},
		{
			name: "changed type", result: checks.Result{Check: "service", OK: false},
			storedType: "service", current: map[string]string{"service": "process"},
		},
		{
			name: "removed check", result: checks.Result{Check: "service", OK: false},
			storedType: "service", current: map[string]string{},
		},
		{
			name: "optional check", result: checks.Result{Check: "service", OK: false, Optional: true},
			storedType: "service", current: map[string]string{"service": "service"},
		},
		{
			name: "skipped check", result: checks.Result{Check: "service", OK: false, Skipped: true},
			storedType: "service", current: map[string]string{"service": "service"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snapshots := NewSnapshots()
			snapshots.publishConfigured("web", map[string]checks.Result{"service": tt.result},
				map[string]bool{"service": true}, map[string]string{"service": tt.storedType}, testServiceSnapshotConfigID)
			got := checkEpisodesFromSnapshots(snapshots, "web", tt.current, testServiceSnapshotConfigID)
			if len(got) != len(tt.want) || got["service"] != tt.want["service"] {
				t.Fatalf("restored = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// Optional and verdictless checks assert nothing about availability, so neither
// may raise a service event. `backup` (reports: state) is failing on 67 services
// by design — a backup is idle almost always.
func TestOptionalAndVerdictlessChecksRaiseNoEvent(t *testing.T) {
	events := runCycles(t, func(int) map[string]checks.Result {
		return map[string]checks.Result{
			"backup":  {Check: "backup", OK: false, Reports: checks.ReportsState},
			"reading": {Check: "reading", OK: false, Reports: checks.ReportsValue},
			"warn":    {Check: "warn", OK: false, Optional: true},
		}
	}, 3)
	if len(events) != 0 {
		t.Fatalf("events = %+v, want none", events)
	}
}

// A skipped check produced no observation this cycle, so it is neither a
// failure nor a recovery.
func TestSkippedCheckRaisesNoEvent(t *testing.T) {
	events := runCycles(t, func(int) map[string]checks.Result {
		return map[string]checks.Result{"pidfile": {Check: "pidfile", OK: false, Skipped: true}}
	}, 3)
	if len(events) != 0 {
		t.Fatalf("events = %+v, want none for a skipped check", events)
	}
}

// A condition-style check is healthy while its condition is false, so the event
// must follow Healthy() rather than the raw OK flag.
func TestConditionCheckReportsOnTheConditionFiring(t *testing.T) {
	events := runCycles(t, func(c int) map[string]checks.Result {
		return map[string]checks.Result{
			"cert": {Check: "cert", OK: c >= 2, Condition: true, Message: "expires in 1 days"},
		}
	}, 3)
	if got := kinds(events); len(got) != 1 || got[0] != eventKindFiring {
		t.Fatalf("kinds = %v, want [firing] once the condition fires", got)
	}
}

// Flapping must produce one event per crossing, not one per cycle.
func TestFlappingReportsEachCrossingOnce(t *testing.T) {
	events := runCycles(t, func(c int) map[string]checks.Result {
		return map[string]checks.Result{"port": {Check: "port", OK: c%2 == 0, Message: "connect refused"}}
	}, 4)
	if got := kinds(events); len(got) != 4 {
		t.Fatalf("kinds = %v, want four crossings", got)
	}
}

// A result reused from the cache because of a per-check interval is not a fresh
// observation, so it must neither raise nor clear an event.
func TestCachedResultNotRunThisCycleRaisesNoEvent(t *testing.T) {
	var events []Event
	cycle := 0
	w := &Worker{Service: "web", Emit: func(e Event) { events = append(events, e) }}
	w.Checks = func(context.Context, checks.Deps) map[string]checks.Result {
		cycle++
		// "slow" only runs on the first cycle; afterwards its cached failure is
		// reused without re-running.
		w.cycleRan = map[string]bool{"slow": cycle == 1}
		return map[string]checks.Result{"slow": {Check: "slow", OK: false, Message: "still down"}}
	}
	for range 4 {
		w.RunCycle(context.Background())
	}
	if got := kinds(events); len(got) != 1 || got[0] != eventKindFiring {
		t.Fatalf("kinds = %v, want a single firing from the one cycle that ran", got)
	}
}

// A reload that drops a check must not leave a stale "failing" memory behind:
// if the name comes back later and is healthy, that is not a recovery of
// anything this configuration ever reported.
func TestDroppedCheckForgetsItsFailingMemory(t *testing.T) {
	events := runCycles(t, func(c int) map[string]checks.Result {
		switch c {
		case 1:
			return map[string]checks.Result{"port": {Check: "port", OK: false, Message: "refused"}}
		case 2:
			return map[string]checks.Result{} // reload dropped it
		default:
			return map[string]checks.Result{"port": {Check: "port", OK: true, Message: "connected"}}
		}
	}, 3)
	if got := kinds(events); len(got) != 1 || got[0] != eventKindFiring {
		t.Fatalf("kinds = %v, want only the original firing", got)
	}
}

// A check a rule already reads must not get a second pair of events: the rule
// emits its own alert and recovery with the operator's wording, and doubling
// them would turn one incident into two entries.
func TestCheckReportedByARuleGetsNoSecondEvent(t *testing.T) {
	var events []Event
	cycle := 0
	w := &Worker{
		Service: "web",
		Rules: []rules.Rule{{
			Name:    "warn-down",
			Type:    rules.RuleAlert,
			If:      map[string]any{rules.ConditionFailed: map[string]any{rules.FieldCheck: "http"}},
			Actions: []rules.Action{{Type: rules.ActionAlert, Message: "http is down"}},
		}},
		Checks: func(context.Context, checks.Deps) map[string]checks.Result {
			cycle++
			return map[string]checks.Result{
				"http": {Check: "http", OK: false, Message: "connect refused"},
				// No rule mentions `disk`, so this one is still reported.
				"disk": {Check: "disk", OK: false, Message: "0% free"},
			}
		},
		Emit: func(e Event) { events = append(events, e) },
	}
	w.RunCycle(context.Background())

	var health []Event
	for _, e := range events {
		if e.Rule == "" && (e.Kind == eventKindFiring || e.Kind == eventKindRecovered) {
			health = append(health, e)
		}
	}
	if len(health) != 1 {
		t.Fatalf("check-health events = %+v, want only the unruled `disk`", health)
	}
	if health[0].Message != "check disk: 0% free" {
		t.Fatalf("message = %q, want the unruled check", health[0].Message)
	}
}

// A rule buried inside and/or/not still counts as speaking for its checks.
func TestNestedRuleConditionSuppressesCheckHealthEvent(t *testing.T) {
	var events []Event
	w := &Worker{
		Service: "web",
		Rules: []rules.Rule{{
			Name: "deep",
			Type: rules.RuleAlert,
			If: map[string]any{rules.ConditionAnd: []any{
				map[string]any{rules.ConditionNot: map[string]any{
					rules.ConditionActive: map[string]any{rules.FieldCheck: "http"},
				}},
			}},
			Actions: []rules.Action{{Type: rules.ActionAlert, Message: "down"}},
		}},
		Checks: func(context.Context, checks.Deps) map[string]checks.Result {
			return map[string]checks.Result{"http": {Check: "http", OK: false, Message: "refused"}}
		},
		Emit: func(e Event) { events = append(events, e) },
	}
	w.RunCycle(context.Background())
	for _, e := range events {
		if e.Rule == "" && e.Kind == eventKindFiring {
			t.Fatalf("emitted a check-health event for a check a nested rule reads: %+v", e)
		}
	}
}

// A check that graded its own failure an advisory reaches the event log graded
// warning, so the transition logs at warn level like every other advisory, and
// its recovery reports the grade the episode closed with.
func TestWarningGradedCheckFailureCarriesItsSeverity(t *testing.T) {
	events := runCycles(t, func(c int) map[string]checks.Result {
		if c == 1 {
			return map[string]checks.Result{"smart": {Check: "smart", OK: true, Condition: true, Message: "health=PASSED; reallocated 4 > 0", Severity: severity.Warning}}
		}
		return map[string]checks.Result{"smart": {Check: "smart", OK: false, Condition: true, Message: "health=PASSED"}}
	}, 2)
	if got := kinds(events); len(got) != 2 || got[0] != eventKindFiring || got[1] != eventKindRecovered {
		t.Fatalf("kinds = %v, want exactly [firing recovered]", got)
	}
	if events[0].Severity != severity.Warning || events[1].Severity != severity.Warning {
		t.Fatalf("severities = %q, %q, want both warning", events[0].Severity, events[1].Severity)
	}
}

// A reload that adds a rule reading a check whose own health episode is open
// hands the alarm to the rule, but the open incident still predates it: the
// check's healthy observation must close it with one recovery. An operation
// rule must not drop it silently on a plain failure either.
func TestReloadedRuleLetsAnOpenCheckEpisodeRecover(t *testing.T) {
	for _, tc := range []struct {
		name string
		tree map[string]any
	}{
		{name: "alert rule", tree: alertRuleTree(nil)},
		{name: "operation rule", tree: remediationTree("restart-on-down", "http", "restart")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &workerHarness{cache: map[string]checks.Result{"http": {Check: "http", Message: "connection refused"}}}
			old := h.worker(map[string]any{}, rules.Policy{Cooldown: time.Minute}, nil)
			old.RunCycle(t.Context())
			if h.countEvents(eventKindFiring) != 1 {
				t.Fatalf("events = %+v, want the check's own firing", h.events)
			}

			fresh := h.worker(tc.tree, rules.Policy{Cooldown: time.Minute}, nil)
			fresh.Operate = func(context.Context, string) operation.Result { return operation.Result{Status: operation.ResultOK} }
			applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{old}))
			fresh.RunCycle(t.Context())
			h.cache = map[string]checks.Result{"http": {Check: "http", OK: true, Message: "200 OK"}}
			fresh.RunCycle(t.Context())

			var recovered int
			for _, e := range h.events {
				if e.Kind == eventKindRecovered && e.Check == "http" {
					recovered++
				}
			}
			if recovered != 1 {
				t.Fatalf("events = %+v, want one recovery of check http", h.events)
			}
		})
	}
}

// The cycle that observes an operation publishes a failure without announcing
// it. A reload before the next cycle must not take the published snapshot for an
// episode already announced.
func TestReloadAnnouncesAFailureOnlyPublished(t *testing.T) {
	snapshots := NewSnapshots()
	types := map[string]string{"http": "http"}
	h := &workerHarness{cache: failedCache("http")}
	old := h.worker(map[string]any{}, rules.Policy{}, nil)
	old.cycleRan = map[string]bool{"http": true}
	old.Publish = publishSnapshots(snapshots, "web", types, testServiceSnapshotConfigID)
	store := newFakeStore()
	old.OperationSettling = store
	if err := store.SetOperationSettling("web", state.OperationSettlingSettling); err != nil {
		t.Fatal(err)
	}
	old.RunCycle(t.Context())
	if len(h.events) != 0 {
		t.Fatalf("events = %+v, want none from an observe-only cycle", h.events)
	}

	fresh := h.worker(map[string]any{}, rules.Policy{}, nil)
	fresh.checkEpisodes = checkEpisodesFromSnapshots(snapshots, "web", types, testServiceSnapshotConfigID)
	applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{old}))
	fresh.RunCycle(t.Context())
	fresh.RunCycle(t.Context())
	if got := kinds(h.events); len(got) != 1 || got[0] != eventKindFiring {
		t.Fatalf("kinds = %v, want exactly [firing]", got)
	}
}

// A rule announced the failure of the check it reads, so after a restart its
// recovery is the rule's too: the check sends none of its own.
func TestRestartLeavesTheRecoveryOfARuledCheckToItsRule(t *testing.T) {
	tree := alertRuleTree(nil)
	tree["checks"] = map[string]any{"http": map[string]any{"type": "command", "command": []any{"/opt/http"}}}
	snapshots := NewSnapshots()
	snapshots.publishConfigured("web", failedCache("http"), map[string]bool{"http": true},
		map[string]string{"http": checks.CheckTypeCommand}, serviceSnapshotConfigID(tree))
	var events []Event
	w, _, warnings := buildWorker(t.Context(), "web", "web.service", tree, Deps{
		Snapshots: snapshots, Emit: func(e Event) { events = append(events, e) },
	}, nil)
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	w.Checks = func(context.Context, checks.Deps) map[string]checks.Result {
		return map[string]checks.Result{"http": {Check: "http", OK: true}}
	}
	w.RunCycle(t.Context())
	if len(events) != 0 {
		t.Fatalf("events = %+v, want no recovery of a check whose failure only its rule announced", events)
	}
}

// An operator may silence a failing check with optional: true. It announces
// nothing from then on, but its open episode still ends at the first healthy
// result, or event_notify would remind the incident for ever.
func TestCheckMadeOptionalClosesItsOpenEpisode(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	old := h.worker(map[string]any{}, rules.Policy{}, nil)
	old.RunCycle(t.Context())
	fresh := h.worker(map[string]any{}, rules.Policy{}, nil)
	applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{old}))
	for _, ok := range []bool{false, true, false, true} {
		h.cache = map[string]checks.Result{"http": {Check: "http", OK: ok, Optional: true}}
		fresh.RunCycle(t.Context())
		if !ok && h.countEvents(eventKindRecovered) > 1 {
			t.Fatalf("events = %+v, want nothing from an optional check", h.events)
		}
	}
	if got := kinds(h.events); len(got) != 2 || got[0] != eventKindFiring || got[1] != eventKindRecovered {
		t.Fatalf("kinds = %v, want exactly [firing recovered]", got)
	}
}

// A query to a loaded init system or a config test that times out once is a
// reading this host failed to take. It announced a failed service, and with a
// long check interval the service read as failed until the next one.
func TestUnavailableCheckIsConfirmedBeforeItIsAnnounced(t *testing.T) {
	const interval = 30
	healthy := checks.Result{Check: "scripted", OK: true, Message: "exit 0 (want 0)"}
	unread := checks.Result{Check: "scripted", Unavailable: true, Message: "timeout after 30s"}
	silent := checks.Result{Check: "scripted", Unavailable: true, EndpointFailed: true, Message: "i/o timeout"}
	failed := checks.Result{Check: "scripted", Message: "exit 1 (want 0)"}
	for _, tc := range []struct {
		name    string
		results []checks.Result
		// wantRuns is how many of the ten cycles run the check.
		wantRuns  int
		wantKinds []string
	}{
		{name: "one unread sample", results: []checks.Result{unread, healthy}, wantRuns: 2},
		{name: "unread twice", results: []checks.Result{unread, unread}, wantRuns: 2, wantKinds: []string{eventKindFiring}},
		{name: "silent endpoint", results: []checks.Result{silent, healthy}, wantRuns: 2, wantKinds: []string{eventKindFiring, eventKindRecovered}},
		{name: "unread, then a verdict", results: []checks.Result{unread, failed}, wantRuns: 2, wantKinds: []string{eventKindFiring}},
		{name: "failing verdict", results: []checks.Result{failed}, wantRuns: 1, wantKinds: []string{eventKindFiring}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := &scriptedCheck{results: tc.results}
			h := &workerHarness{}
			w := h.worker(map[string]any{}, rules.Policy{}, nil)
			w.Checks = workerCheckRunner(w, []checks.Built{{Check: check}}, map[string]int{"scripted": interval}, 1, nil, func(checks.MetricReader) {})
			for range 10 {
				w.RunCycle(t.Context())
			}
			if got := kinds(h.events); !slices.Equal(got, tc.wantKinds) {
				t.Errorf("kinds = %v, want %v", got, tc.wantKinds)
			}
			if check.calls != tc.wantRuns {
				t.Errorf("the check ran %d times in ten cycles, want %d", check.calls, tc.wantRuns)
			}
		})
	}
}

// A new unread sample after a good one starts the count again.
func TestUnavailableCheckStreakRestartsAfterAReading(t *testing.T) {
	events := runCycles(t, func(cycle int) map[string]checks.Result {
		return map[string]checks.Result{"service": {Check: "service", OK: cycle%2 == 0, Unavailable: cycle%2 == 1}}
	}, 8)
	if len(events) != 0 {
		t.Fatalf("events = %+v, want none from isolated unread samples", events)
	}
}
