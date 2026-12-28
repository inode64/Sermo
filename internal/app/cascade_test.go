package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/operation"
	"sermo/internal/rules"
)

// TestWireCascadeAcknowledgesTargetChanges: when A cascades a restart to B,
// B runs the upgraded library afterwards too, so B's own `changed:` rule must
// not restart it a second time.
func TestWireCascadeAcknowledgesTargetChanges(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "libshared.so")
	writeFile(t, lib, "upgraded")
	operate := func(_ context.Context, action string) operation.Result {
		return operation.Result{Action: action, Status: operation.ResultOK}
	}
	tests := []struct {
		name        string
		action      string
		status      operation.ResultStatus
		relaunched  bool
		wantChanged bool
	}{
		{name: "successful restart acknowledges", action: "restart", status: operation.ResultOK, relaunched: true, wantChanged: false},
		{name: "start of a stopped target acknowledges", action: "start", status: operation.ResultOK, relaunched: true, wantChanged: false},
		{name: "start on a running target keeps the change", action: "start", status: operation.ResultOK, wantChanged: true},
		{name: "failed restart keeps the change", action: "restart", status: operation.ResultFailed, wantChanged: true},
		{name: "stop does not acknowledge", action: "stop", status: operation.ResultOK, wantChanged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &Worker{Service: "a", Operate: operate, libBaseline: NewArtifactBaseline()}
			b := &Worker{Service: "b", libBaseline: testArtifactBaseline(map[string]string{lib: "before-upgrade"}),
				Operate: func(_ context.Context, action string) operation.Result {
					return operation.Result{Action: action, Status: tt.status, Relaunched: tt.relaunched}
				}}
			wireCascade([]*Worker{a, b}, map[string][]string{"a": {"b"}}, Deps{})

			a.Cascade(t.Context(), tt.action)

			if changed, err := b.changed(lib); err != nil || changed != tt.wantChanged {
				t.Fatalf("b changed(%s) = %t, %v; want %t", lib, changed, err, tt.wantChanged)
			}
		})
	}
}

// A failed target marks the cascade failed, but the root did restart and runs
// the upgraded library. Its own changed: rule must not restart it again on every
// cooldown for as long as the target keeps failing.
func TestDegradedCascadeAcknowledgesARestartedRoot(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "libshared.so")
	writeFile(t, lib, "a")
	h := &workerHarness{cache: map[string]checks.Result{}, opResult: operation.Result{Status: operation.ResultOK}}
	root := h.worker(map[string]any{"rules": map[string]any{
		"restart-on-change-lib-1": changedRule(lib, "restart"),
	}}, rules.Policy{Cooldown: time.Minute}, nil)
	target := &Worker{Service: "target", libBaseline: NewArtifactBaseline(),
		Operate: func(_ context.Context, action string) operation.Result {
			return operation.Result{Action: action, Status: operation.ResultFailed}
		}}
	wireCascade([]*Worker{root, target}, map[string][]string{root.Service: {"target"}}, Deps{})
	at := t0
	root.Now = func() time.Time { return at }
	root.RunCycle(t.Context())

	writeFile(t, lib, "upgraded")
	for range 4 {
		at = at.Add(2 * time.Minute)
		root.RunCycle(t.Context())
	}

	if !eq(h.ops, []string{"restart"}) {
		t.Fatalf("root ops = %v, want one restart", h.ops)
	}
	if h.countEvents(eventKindError) != 1 {
		t.Fatalf("the cascade must still report its failure, events = %+v", h.events)
	}
}

// The root of a degraded cascade answers for itself: a start that found it running
// relaunched nothing, whatever the failed target did.
func TestDegradedCascadeKeepsARootThatDidNotRelaunch(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "libshared.so")
	writeFile(t, lib, "upgraded")
	root := &Worker{Service: "root", libBaseline: testArtifactBaseline(map[string]string{lib: "before-upgrade"}),
		Operate: func(_ context.Context, action string) operation.Result {
			return operation.Result{Action: action, Status: operation.ResultOK}
		}}
	target := &Worker{Service: "target", libBaseline: NewArtifactBaseline(),
		Operate: func(_ context.Context, action string) operation.Result {
			return operation.Result{Action: action, Status: operation.ResultFailed}
		}}
	wireCascade([]*Worker{root, target}, map[string][]string{"root": {"target"}}, Deps{})

	root.Cascade(t.Context(), "start")

	if changed, err := root.changed(lib); err != nil || !changed {
		t.Fatalf("root changed = %t, %v, want the change pending", changed, err)
	}
}

func TestOrderedGroupDependencyOrder(t *testing.T) {
	// a -> [b, c]; b -> [d]
	graph := map[string][]string{"a": {"b", "c"}, "b": {"d"}}
	lookup := func(s string) []string { return graph[s] }

	start := orderedGroup("a", "restart", lookup, map[string]bool{}, 0)
	// pre-order: primary first, then dependents (a, b, d, c).
	if got := start; !eq(got, []string{"a", "b", "d", "c"}) {
		t.Fatalf("start/restart order = %v, want [a b d c]", got)
	}
	stop := orderedGroup("a", "stop", lookup, map[string]bool{}, 0)
	// post-order: dependents first, primary last (d, b, c, a).
	if got := stop; !eq(got, []string{"d", "b", "c", "a"}) {
		t.Fatalf("stop order = %v, want [d b c a]", got)
	}
}

func TestOrderedGroupCutsCycle(t *testing.T) {
	graph := map[string][]string{"a": {"b"}, "b": {"a"}} // cycle
	lookup := func(s string) []string { return graph[s] }
	got := orderedGroup("a", "restart", lookup, map[string]bool{}, 0)
	if !eq(got, []string{"a", "b"}) {
		t.Fatalf("cycle must terminate with each once, got %v", got)
	}
}

func TestCascaderRunReportsTargetsReturnsPrimary(t *testing.T) {
	var ops []string
	op := func(_ context.Context, svc, action string) (operation.Result, error) {
		ops = append(ops, action+" "+svc)
		st := operation.ResultOK
		if svc == "primary" {
			return operation.Result{Service: svc, Status: st, Message: "primary-msg"}, nil
		}
		return operation.Result{Service: svc, Status: st}, nil
	}
	var events []Event
	c := cascader{config: CascadeConfig{
		Operate: op,
		Lookup:  func(s string) []string { return map[string][]string{"primary": {"dep"}}[s] },
		Emit:    func(e Event) { events = append(events, e) },
	}}
	res, err := c.run(context.Background(), "primary", "restart")
	if err != nil {
		t.Fatalf("run error = %v", err)
	}
	if res.Message != "primary-msg" {
		t.Fatalf("run must return the primary's result, got %+v", res)
	}
	if !eq(ops, []string{"restart primary", "restart dep"}) {
		t.Fatalf("ops = %v, want [restart primary, restart dep]", ops)
	}
	if len(events) != 1 || events[0].Kind != "cascade" || events[0].Service != "dep" {
		t.Fatalf("expected one cascade event for dep, got %+v", events)
	}
}

func TestCascaderDowngradesPrimaryWhenAdditionalFails(t *testing.T) {
	op := func(_ context.Context, svc, action string) (operation.Result, error) {
		if svc == "dep" {
			return operation.Result{Service: svc, Status: operation.ResultFailed, Message: "stop failed"}, nil
		}
		return operation.Result{Service: svc, Status: operation.ResultOK, Message: "restart ok"}, nil
	}
	c := cascader{config: CascadeConfig{
		Operate: op,
		Lookup:  func(s string) []string { return map[string][]string{"primary": {"dep"}}[s] },
		Emit:    func(Event) {},
	}}
	res, _ := c.run(context.Background(), "primary", "restart")
	if res.Status != operation.ResultFailed {
		t.Fatalf("status = %s, want failed when cascade target fails", res.Status)
	}
	if !strings.Contains(res.Message, "cascade target failed") {
		t.Fatalf("message = %q, want cascade failure noted", res.Message)
	}
}

// Downgraded hears the root's final result only when the cascade turned its
// own success into a failure.
func TestCascaderReportsADowngradedPrimaryOnce(t *testing.T) {
	for _, tc := range []struct {
		name          string
		primary, dep  operation.ResultStatus
		wantDowngrade bool
	}{
		{name: "target failed", primary: operation.ResultOK, dep: operation.ResultFailed, wantDowngrade: true},
		{name: "target skipped", primary: operation.ResultOK, dep: operation.ResultSkipped},
		{name: "skipped primary and failed target", primary: operation.ResultSkipped, dep: operation.ResultFailed, wantDowngrade: true},
		{name: "skipped primary and successful target", primary: operation.ResultSkipped, dep: operation.ResultOK},
		{name: "target ok", primary: operation.ResultOK, dep: operation.ResultOK},
		{name: "target blocked", primary: operation.ResultOK, dep: operation.ResultBlocked},
		{name: "primary failed on its own", primary: operation.ResultFailed, dep: operation.ResultFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := func(_ context.Context, svc, action string) (operation.Result, error) {
				st := tc.primary
				if svc == "dep" {
					st = tc.dep
				}
				return operation.Result{Service: svc, Action: action, Status: st}, nil
			}
			var downgraded []operation.Result
			c := cascader{
				config: CascadeConfig{
					Operate:    op,
					Lookup:     func(s string) []string { return map[string][]string{"primary": {"dep"}}[s] },
					Emit:       func(Event) {},
					Downgraded: func(r operation.Result) { downgraded = append(downgraded, r) },
				},
				sleep: func(time.Duration) {},
			}
			res, _ := c.run(context.Background(), "primary", "restart")
			if got := len(downgraded) == 1; got != tc.wantDowngrade || len(downgraded) > 1 {
				t.Fatalf("downgraded = %+v, want one report: %v", downgraded, tc.wantDowngrade)
			}
			if tc.wantDowngrade && (downgraded[0].Service != "primary" || downgraded[0].Status != res.Status) {
				t.Fatalf("downgraded = %+v, want the returned primary %+v", downgraded[0], res)
			}
		})
	}
}

func TestCascaderRetriesBlockedTarget(t *testing.T) {
	calls := 0
	op := func(_ context.Context, svc, action string) (operation.Result, error) {
		if svc == "dep" {
			calls++
			if calls == 1 {
				return operation.Result{Service: svc, Status: operation.ResultBlocked}, nil
			}
		}
		return operation.Result{Service: svc, Status: operation.ResultOK}, nil
	}
	c := cascader{
		config: CascadeConfig{
			Operate: op,
			Lookup:  func(s string) []string { return map[string][]string{"primary": {"dep"}}[s] },
			Emit:    func(Event) {},
		},
		sleep: func(time.Duration) {}, // no-op backoff in tests
	}
	_, _ = c.run(context.Background(), "primary", "restart")
	if calls != 2 {
		t.Fatalf("a blocked target must be retried once, got %d calls", calls)
	}
}

// A cancellation during a blocked service's retry wait leaves it blocked, not
// failed, and operates nothing more: the rest of the group, the primary of a
// stop included, is reported as skipped.
func TestCascaderDoesNotRetryAfterCancellation(t *testing.T) {
	for _, tc := range []struct {
		action      string
		wantOps     []string
		wantPrimary operation.ResultStatus
		wantTargets map[string]operation.ResultStatus
	}{
		{action: "restart", wantOps: []string{"primary", "dep"}, wantPrimary: operation.ResultOK,
			wantTargets: map[string]operation.ResultStatus{"dep": operation.ResultBlocked, "other": operation.ResultSkipped}},
		{action: "stop", wantOps: []string{"dep"}, wantPrimary: operation.ResultSkipped,
			wantTargets: map[string]operation.ResultStatus{"dep": operation.ResultBlocked, "other": operation.ResultSkipped}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var ops []string
			targets := map[string]operation.ResultStatus{}
			c := cascader{config: CascadeConfig{
				Operate: func(_ context.Context, svc, action string) (operation.Result, error) {
					ops = append(ops, svc)
					if svc == "dep" {
						cancel()
						return operation.Result{Service: svc, Action: action, Status: operation.ResultBlocked, Message: "operation lock held"}, nil
					}
					return operation.Result{Service: svc, Action: action, Status: operation.ResultOK}, nil
				},
				Lookup: func(s string) []string { return map[string][]string{"primary": {"dep", "other"}}[s] },
				Target: func(svc string, res operation.Result, err error) {
					if err != nil {
						t.Errorf("target %s error = %v, want none", svc, err)
					}
					targets[svc] = res.Status
				},
			}}
			res, err := c.run(ctx, "primary", tc.action)
			if err != nil || !eq(ops, tc.wantOps) {
				t.Fatalf("operated %v (err %v), want %v", ops, err, tc.wantOps)
			}
			if res.Status != tc.wantPrimary {
				t.Fatalf("primary = %+v, want %s", res, tc.wantPrimary)
			}
			if len(targets) != len(tc.wantTargets) || targets["dep"] != tc.wantTargets["dep"] || targets["other"] != tc.wantTargets["other"] {
				t.Fatalf("targets = %v, want %v", targets, tc.wantTargets)
			}
		})
	}
}

// A root still blocked when the cascade is cancelled during its retry wait ran
// nothing: no remediation is recorded and its targets are not operated.
func TestCancelledBlockedRootRecordsNoRemediation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := &workerHarness{cache: failedCache("http")}
	root := h.worker(remediationTree("restart-on-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)
	root.Operate = func(_ context.Context, action string) operation.Result {
		h.ops = append(h.ops, action)
		cancel()
		return operation.Result{Action: action, Status: operation.ResultBlocked, Message: "operation lock held"}
	}
	var targetOps []string
	target := &Worker{Service: "target", libBaseline: NewArtifactBaseline(),
		Operate: func(_ context.Context, action string) operation.Result {
			targetOps = append(targetOps, action)
			return operation.Result{Action: action, Status: operation.ResultOK}
		}}
	wireCascade([]*Worker{root, target}, map[string][]string{root.Service: {"target"}}, Deps{})

	root.RunCycle(ctx)

	if !eq(h.ops, []string{"restart"}) || len(targetOps) != 0 {
		t.Fatalf("root ops = %v, target ops = %v; want one refused restart and nothing on the target", h.ops, targetOps)
	}
	if !root.State.LastActionAt.IsZero() || len(root.State.RecentActions) != 0 {
		t.Fatalf("state = %+v, want no recorded remediation", root.State)
	}
	if h.countEvents(eventKindError) != 0 {
		t.Fatalf("events = %+v, want the refusal audited as suppressed, not as a failure", h.events)
	}
}

// A start or restart whose root the engine refused, or that ended in an error,
// operates none of the additionals, nested ones included: each is reported as
// skipped through the cascade event, and the root keeps its own result.
func TestCascaderSkipsTargetsOfARootThatDidNotRun(t *testing.T) {
	for _, tc := range []struct {
		name       string
		action     string
		status     operation.ResultStatus
		refused    bool
		err        error
		wantStatus operation.ResultStatus
		wantCalls  int
	}{
		{name: "restart blocked after its retry", action: "restart", status: operation.ResultBlocked, wantStatus: operation.ResultBlocked, wantCalls: 2},
		{name: "start blocked after its retry", action: "start", status: operation.ResultBlocked, wantStatus: operation.ResultBlocked, wantCalls: 2},
		{name: "restart refused by preflight", action: "restart", status: operation.ResultPreflightFailed, wantStatus: operation.ResultPreflightFailed, wantCalls: 1},
		{name: "restart whose guard could not be read", action: "restart", status: operation.ResultFailed, refused: true, wantStatus: operation.ResultFailed, wantCalls: 1},
		{name: "restart that errored", action: "restart", err: errors.New("prepare primary: no backend"), wantStatus: operation.ResultFailed, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ops []string
			c := cascader{config: CascadeConfig{
				Operate: func(_ context.Context, svc, action string) (operation.Result, error) {
					ops = append(ops, svc)
					if svc == "primary" {
						return operation.Result{Service: svc, Action: action, Status: tc.status, Refused: tc.refused}, tc.err
					}
					return operation.Result{Service: svc, Action: action, Status: operation.ResultOK}, nil
				},
				Lookup: func(s string) []string { return map[string][]string{"primary": {"dep"}, "dep": {"nested"}}[s] },
				Target: func(svc string, res operation.Result, err error) {
					if err != nil || res.Status != operation.ResultSkipped || res.Service != svc || !strings.Contains(res.Message, "primary") {
						t.Errorf("target %s = %+v, %v; want skipped naming the primary", svc, res, err)
					}
				},
				Emit: func(e Event) {
					if e.Kind != eventKindCascade || e.Status != string(operation.ResultSkipped) {
						t.Errorf("event = %+v, want a skipped cascade event", e)
					}
				},
				Downgraded: func(r operation.Result) { t.Errorf("downgraded %+v: an omitted target fails nothing", r) },
			}, sleep: func(time.Duration) {}}

			res, _ := c.run(t.Context(), "primary", tc.action)

			if len(ops) != tc.wantCalls || ops[0] != "primary" {
				t.Fatalf("operated %v, want only the primary %d time(s)", ops, tc.wantCalls)
			}
			if res.Service != "primary" || res.Status != tc.wantStatus {
				t.Fatalf("result = %+v, want the primary's own %s", res, tc.wantStatus)
			}
		})
	}
}

// A primary that ran (even into a failure) or skipped its action as written
// still carries the action to its additionals.
func TestCascaderOperatesTargetsOfARootThatRan(t *testing.T) {
	for _, status := range []operation.ResultStatus{operation.ResultFailed, operation.ResultPostflightFailed, operation.ResultOrphanProcesses, operation.ResultSkipped} {
		t.Run(string(status), func(t *testing.T) {
			var ops []string
			c := cascader{config: CascadeConfig{
				Operate: func(_ context.Context, svc, action string) (operation.Result, error) {
					ops = append(ops, svc)
					if svc == "primary" {
						return operation.Result{Service: svc, Action: action, Status: status}, nil
					}
					return operation.Result{Service: svc, Action: action, Status: operation.ResultOK}, nil
				},
				Lookup: func(s string) []string { return map[string][]string{"primary": {"dep"}}[s] },
			}}
			_, _ = c.run(t.Context(), "primary", "restart")
			if !eq(ops, []string{"primary", "dep"}) {
				t.Fatalf("operated %v, want [primary dep]", ops)
			}
		})
	}
}

// A stop takes the additionals down before the primary, so a primary the engine
// then refuses cannot hold them back.
func TestCascaderStopsTargetsBeforeARefusedRoot(t *testing.T) {
	var ops []string
	c := cascader{config: CascadeConfig{
		Operate: func(_ context.Context, svc, action string) (operation.Result, error) {
			ops = append(ops, svc)
			if svc == "primary" {
				return operation.Result{Service: svc, Action: action, Status: operation.ResultPreflightFailed}, nil
			}
			return operation.Result{Service: svc, Action: action, Status: operation.ResultOK}, nil
		},
		Lookup: func(s string) []string { return map[string][]string{"primary": {"dep"}}[s] },
	}}
	res, _ := c.run(t.Context(), "primary", "stop")
	if !eq(ops, []string{"dep", "primary"}) || res.Status != operation.ResultPreflightFailed {
		t.Fatalf("operated %v with result %+v, want [dep primary] and the primary's refusal", ops, res)
	}
}

// A remediation whose root the engine keeps refusing records no action against
// the root's policy, so the target must not restart on every retry either.
func TestRefusedRemediationRootDoesNotRestartItsTargets(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultPreflightFailed, Message: "preflight failed"}}
	root := h.worker(remediationTree("restart-on-down", "http", "restart"), rules.Policy{Cooldown: time.Minute, MaxActions: 1, MaxActionsWindow: time.Hour}, nil)
	var targetOps []string
	target := &Worker{Service: "target", libBaseline: NewArtifactBaseline(),
		Operate: func(_ context.Context, action string) operation.Result {
			targetOps = append(targetOps, action)
			return operation.Result{Action: action, Status: operation.ResultOK, Relaunched: true}
		}}
	wireCascade([]*Worker{root, target}, map[string][]string{root.Service: {"target"}}, Deps{Emit: func(e Event) { h.events = append(h.events, e) }})
	at := t0
	root.Now = func() time.Time { return at }
	for range 3 {
		root.RunCycle(t.Context())
		at = at.Add(2 * time.Minute)
	}

	if len(h.ops) < 2 {
		t.Fatalf("root ops = %v, want the refused restart retried", h.ops)
	}
	if len(targetOps) != 0 {
		t.Fatalf("target ops = %v, want none while the root is refused", targetOps)
	}
	if len(root.State.RecentActions) != 0 {
		t.Fatalf("recent actions = %v, want none for a refused root", root.State.RecentActions)
	}
	var skipped int
	for _, e := range h.events {
		if e.Kind == eventKindCascade && e.Service == "target" && e.Status == string(operation.ResultSkipped) {
			skipped++
		}
	}
	if skipped == 0 {
		t.Fatalf("events = %+v, want the omitted target reported", h.events)
	}
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestWireCascadeHonoursTargetDryRun: a target in dry_run gets from a cascade
// what its own rule would give it. Nothing runs, including what it would
// cascade to itself, it reports what it would have done, and it neither
// acknowledges a change it did not act on nor fails the cascade.
func TestWireCascadeHonoursTargetDryRun(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "libshared.so")
	writeFile(t, lib, "upgraded")
	var ops []string
	operate := func(service string) func(context.Context, string) operation.Result {
		return func(_ context.Context, action string) operation.Result {
			ops = append(ops, service+":"+action)
			return operation.Result{Service: service, Action: action, Status: operation.ResultOK}
		}
	}
	var events []Event
	emit := func(e Event) { events = append(events, e) }
	root := &Worker{Service: "root", Operate: operate("root"), libBaseline: NewArtifactBaseline(), Emit: emit}
	rehearsing := &Worker{Service: "rehearsing", DryRun: true, Operate: operate("rehearsing"), Emit: emit,
		libBaseline: testArtifactBaseline(map[string]string{lib: "before-upgrade"})}
	behind := &Worker{Service: "behind", Operate: operate("behind"), libBaseline: NewArtifactBaseline(), Emit: emit}
	live := &Worker{Service: "live", Operate: operate("live"), libBaseline: NewArtifactBaseline(), Emit: emit}
	wireCascade([]*Worker{root, rehearsing, behind, live},
		map[string][]string{"root": {"rehearsing", "live"}, "rehearsing": {"behind"}}, Deps{Emit: emit})

	result := root.Cascade(t.Context(), "restart")

	if !eq(ops, []string{"root:restart", "live:restart"}) {
		t.Fatalf("operations = %v, want only the targets that are not in dry_run", ops)
	}
	if !result.OK() {
		t.Fatalf("a simulated target must not fail the cascade, got %+v", result)
	}
	if changed, err := rehearsing.changed(lib); err != nil || !changed {
		t.Fatalf("a simulated restart must keep the change pending, changed = %t, %v", changed, err)
	}
	var simulated []Event
	for _, e := range events {
		if e.Service == "rehearsing" {
			simulated = append(simulated, e)
		}
	}
	if len(simulated) != 1 || simulated[0].Kind != eventKindDryRun || simulated[0].Action != "restart" {
		t.Fatalf("the target must report one dry-run event and nothing else, got %+v", simulated)
	}
}

func TestAutomaticCascadeSkipsPausedBranch(t *testing.T) {
	var calls []string
	makeWorker := func(name string) *Worker {
		return &Worker{Service: name, Operate: func(context.Context, string) operation.Result {
			calls = append(calls, name)
			return operation.Result{Status: operation.ResultOK}
		}}
	}
	root, paused, child, peer := makeWorker("root"), makeWorker("paused"), makeWorker("child"), makeWorker("peer")
	paused.IsPaused = func() bool { return true }
	wireCascade([]*Worker{root, paused, child, peer}, map[string][]string{"root": {"paused", "peer"}, "paused": {"child"}}, Deps{})
	if result := root.Cascade(t.Context(), "restart"); !result.OK() || !eq(calls, []string{"root", "peer"}) {
		t.Fatalf("paused cascade: result=%+v calls=%v", result, calls)
	}
}
