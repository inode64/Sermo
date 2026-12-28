package app

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
	"sermo/internal/severity"
)

func TestCaptureAndApplyWorkerState(t *testing.T) {
	t0 := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	ruleSet := []rules.Rule{{Name: "restart-if-down"}}
	old := &Worker{
		Service: "web",
		Rules:   ruleSet,
		cycle:   7,
		State: &rules.RemediationState{
			LastActionAt:   t0,
			RecentActions:  []time.Time{t0},
			CurrentBackoff: 2 * time.Minute,
		},
		windows: func() map[string]*rules.WindowState {
			r := rules.Rule{For: &rules.ForWindow{Cycles: 3}}
			ws := &rules.WindowState{}
			ws.FiresGradedAt(r, true, severity.Error, time.Now())
			ws.FiresGradedAt(r, true, severity.Error, time.Now())
			return map[string]*rules.WindowState{"restart-if-down": ws}
		}(),
		libBaseline:   testArtifactBaseline(map[string]string{"/etc/app.conf": "1:2"}),
		checkEpisodes: map[string]checkEpisode{"service": {held: severity.Critical}},
		owedStart:     &owedStart{residuals: orphanedRestart().Processes},
	}
	saved := captureWorkerState([]*Worker{old})

	fresh := &Worker{Service: "web", Rules: ruleSet, State: &rules.RemediationState{}}
	applyWorkerState([]*Worker{fresh}, saved)

	if fresh.cycle != 7 {
		t.Fatalf("cycle = %d, want 7", fresh.cycle)
	}
	if !fresh.State.LastActionAt.Equal(t0) || fresh.State.CurrentBackoff != 2*time.Minute {
		t.Fatalf("remediation state = %+v", fresh.State)
	}
	if got := fresh.windows["restart-if-down"].Snapshot().Consecutive; got != 2 {
		t.Fatalf("window consecutive = %d, want 2", got)
	}
	if baselineFingerprints(fresh.libBaseline)["/etc/app.conf"] != "1:2" {
		t.Fatalf("baseline = %+v", baselineFingerprints(fresh.libBaseline))
	}
	if fresh.checkEpisodes["service"].held != severity.Critical {
		t.Fatalf("check health state = %+v, want service failing at critical", fresh.checkEpisodes)
	}
	if fresh.owedStart == nil || len(fresh.owedStart.residuals) != 2 {
		t.Fatalf("owed start = %+v, want it carried across the reload", fresh.owedStart)
	}
	delete(fresh.checkEpisodes, "service")
	if old.checkEpisodes["service"].held != severity.Critical {
		t.Fatal("applying worker state reused the old check-health map")
	}
}

// TestApplyWorkerStateKeepsEngineBaselineShared: the new generation's
// operation engine captured its worker's baseline at build time, so a reload
// must restore the acknowledged fingerprints into that same baseline.
func TestApplyWorkerStateKeepsEngineBaselineShared(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lib.so")
	writeFile(t, path, "upgraded")
	old := &Worker{Service: "web", libBaseline: testArtifactBaseline(map[string]string{path: "acknowledged-before-upgrade"})}
	saved := captureWorkerState([]*Worker{old})

	baseline := NewArtifactBaseline()
	engineChanged := ArtifactChangedFunc(baseline, nil)
	fresh := &Worker{Service: "web", libBaseline: baseline}
	applyWorkerState([]*Worker{fresh}, saved)

	if changed, err := engineChanged(path); err != nil || !changed {
		t.Fatalf("engine changed(%s) = %t, %v; want the pending change carried across the reload", path, changed, err)
	}
	fresh.acknowledgeChanges()
	if changed, err := engineChanged(path); err != nil || changed {
		t.Fatalf("engine changed(%s) after the worker acknowledged = %t, %v; want false", path, changed, err)
	}
}

// TestApplyWorkerStateKeepsAppVersionBaseline: a `changed: {app}` rule still
// waiting for its window, cooldown or guard when a reload happens must keep
// seeing the upgrade, like `changed: {path}` does.
func TestApplyWorkerStateKeepsAppVersionBaseline(t *testing.T) {
	old := &Worker{Service: "web", libBaseline: NewArtifactBaseline()}
	if changed, err := old.compareAppVersion("redis", 1, "redis 7.2.4", time.Time{}); err != nil || changed {
		t.Fatalf("first observation = %t, %v; want adopted", changed, err)
	}
	saved := captureWorkerState([]*Worker{old})

	fresh := &Worker{Service: "web", libBaseline: NewArtifactBaseline()}
	applyWorkerState([]*Worker{fresh}, saved)
	if changed, err := fresh.compareAppVersion("redis", 1, "redis 8.0.1", time.Time{}); err != nil || !changed {
		t.Fatalf("upgrade after reload = %t, %v; want the change against the preserved baseline", changed, err)
	}
}

func TestCaptureAndApplyWatchState(t *testing.T) {
	r := rules.Rule{For: &rules.ForWindow{Cycles: 3}}
	old := &Watch{
		Name:   "load-high",
		Window: r,
	}
	old.state.FiresGradedAt(r, true, severity.Error, time.Now())
	old.state.FiresGradedAt(r, true, severity.Error, time.Now())
	old.firing = true
	old.unavailable = true

	saved := captureWatchState([]*Watch{old})
	fresh := &Watch{Name: "load-high", Window: r}
	applyWatchState([]*Watch{fresh}, saved)

	if fresh.firing != true {
		t.Fatalf("firing = %v, want preserved", fresh.firing)
	}
	if !fresh.unavailable {
		t.Fatal("unavailable state was not preserved")
	}
	if got := fresh.state.Snapshot().Consecutive; got != 2 {
		t.Fatalf("window consecutive = %d, want 2", got)
	}
}

// The matches a watch counted belong to its check: another one under the same
// name starts its window over, and only an observation closes an open episode.
func TestReloadRestartsTheWindowOfAWatchWithAnotherCheck(t *testing.T) {
	r := rules.Rule{For: &rules.ForWindow{Cycles: 3}}
	for _, tc := range []struct {
		name        string
		configID    string
		cycles      int
		consecutive int
		firing      bool
	}{
		{name: "same check", configID: "ping", cycles: 2, consecutive: 2},
		{name: "another check", configID: "disk", cycles: 2},
		{name: "another check with an open episode", configID: "disk", cycles: 3, consecutive: 3, firing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := &Watch{Name: "backup", Window: r, configID: "ping"}
			for range tc.cycles {
				old.state.FiresGradedAt(r, true, severity.Error, t0)
			}
			fresh := &Watch{Name: "backup", Window: r, configID: tc.configID}
			applyWatchState([]*Watch{fresh}, captureWatchState([]*Watch{old}))
			if got := fresh.state.Snapshot(); got.Consecutive != tc.consecutive || got.Firing != tc.firing {
				t.Fatalf("window = %+v, want consecutive %d and firing %v", got, tc.consecutive, tc.firing)
			}
		})
	}
}

func TestCaptureAndApplyWatchStateKeepsMetricSlotsSeparate(t *testing.T) {
	r := rules.Rule{For: &rules.ForWindow{Cycles: 4}}
	rx := &Watch{Name: "uplink", StateSlot: "metric:rx", Window: r}
	tx := &Watch{Name: "uplink", StateSlot: "metric:tx", Window: r}
	rx.state.FiresGradedAt(r, true, severity.Error, time.Now())
	tx.state.FiresGradedAt(r, true, severity.Error, time.Now())
	tx.state.FiresGradedAt(r, true, severity.Error, time.Now())

	saved := captureWatchState([]*Watch{rx, tx})
	freshTX := &Watch{Name: "uplink", StateSlot: "metric:tx", Window: r}
	freshRX := &Watch{Name: "uplink", StateSlot: "metric:rx", Window: r}
	applyWatchState([]*Watch{freshTX, freshRX}, saved)

	if got := freshRX.state.Snapshot().Consecutive; got != 1 {
		t.Fatalf("rx consecutive = %d, want 1", got)
	}
	if got := freshTX.state.Snapshot().Consecutive; got != 2 {
		t.Fatalf("tx consecutive = %d, want 2", got)
	}
}

// windowedRestartTree restarts the service on the third failure of check, whose
// command is given, counted by window.
func windowedRestartTree(check, command, window string) map[string]any {
	tree := remediationTree("restart-if-down", check, "restart")
	tree["checks"] = map[string]any{
		"http": map[string]any{"type": "command", "command": []any{command}},
		"libs": map[string]any{"type": "command", "command": []any{"/opt/libs"}},
	}
	spec := map[string]any{"cycles": 3}
	if window == "within" {
		spec["min_matches"] = 3
	}
	tree["rules"].(map[string]any)["restart-if-down"].(map[string]any)[window] = spec
	return tree
}

// The failures a window counted belong to the condition the rule had. A reload
// that points the rule at another check, or redefines the one it reads, must not
// let the new condition act on them.
func TestReloadRestartsTheWindowOfAChangedCondition(t *testing.T) {
	for _, tc := range []struct {
		name           string
		check, command string
		cycles         int
	}{
		{name: "unchanged", check: "http", command: "/opt/http", cycles: 1},
		{name: "another check", check: "libs", command: "/opt/http", cycles: 3},
		{name: "the check redefined", check: "http", command: "/opt/https", cycles: 3},
	} {
		for _, window := range []string{"for", "within"} {
			t.Run(tc.name+" "+window, func(t *testing.T) {
				h := &workerHarness{cache: map[string]checks.Result{"http": {Check: "http"}, "libs": {Check: "libs"}}, opResult: operation.Result{Status: operation.ResultOK}}
				old := h.worker(windowedRestartTree("http", "/opt/http", window), rules.Policy{Cooldown: time.Minute}, nil)
				old.RunCycle(t.Context())
				old.RunCycle(t.Context())

				fresh := h.worker(windowedRestartTree(tc.check, tc.command, window), rules.Policy{Cooldown: time.Minute}, nil)
				applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{old}))
				for cycle := 1; cycle <= tc.cycles; cycle++ {
					if len(h.ops) != 0 {
						t.Fatalf("ops = %v after %d failures of the new condition, want %d", h.ops, cycle-1, tc.cycles)
					}
					fresh.RunCycle(t.Context())
				}
				if len(h.ops) != 1 {
					t.Fatalf("ops = %v after %d cycles, want one restart", h.ops, tc.cycles)
				}
			})
		}
	}
}

// Only an observation closes an open episode, so a rule whose condition changed
// keeps the one it announced and recovers it once.
func TestReloadKeepsTheOpenEpisodeOfAChangedCondition(t *testing.T) {
	tree := func(command string) map[string]any {
		tree := alertRuleTree(nil)
		tree["checks"] = map[string]any{"http": map[string]any{"type": "command", "command": []any{command}}}
		tree["rules"].(map[string]any)["warn-down"].(map[string]any)["clear"] = map[string]any{"cycles": 1}
		return tree
	}
	h := &workerHarness{cache: failedCache("http")}
	old := h.worker(tree("/opt/http"), rules.Policy{}, nil)
	old.RunCycle(t.Context())
	fresh := h.worker(tree("/opt/https"), rules.Policy{}, nil)
	applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{old}))
	fresh.RunCycle(t.Context())
	h.cache = map[string]checks.Result{"http": {Check: "http", OK: true}}
	fresh.RunCycle(t.Context())
	if alerts, recovered := h.countEvents(eventKindAlert), h.countEvents(eventKindRecovered); alerts != 1 || recovered != 1 {
		t.Fatalf("alerts = %d, recovered = %d, want one of each: %+v", alerts, recovered, h.events)
	}
}

// A rule that a reload removed while it fired has no episode left when another
// one adds it back: its next outage is announced.
func TestReloadForgetsTheWindowOfARemovedRule(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	w := h.worker(alertRuleTree(nil), rules.Policy{}, nil)
	w.RunCycle(t.Context())
	for _, tree := range []map[string]any{{}, alertRuleTree(nil)} {
		fresh := h.worker(tree, rules.Policy{}, nil)
		applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{w}))
		w = fresh
	}
	w.RunCycle(t.Context())
	if got := h.countEvents(eventKindAlert); got != 2 {
		t.Fatalf("alerts = %d, want the outage after the rule came back announced too: %+v", got, h.events)
	}
}

// A reload keeps what a rule still owes: the wait of a refused remediation and
// the recovery of an episode an undecided cycle ended. A removed rule owes
// nothing.
func TestApplyWorkerStateKeepsRefusalsAndHeldRecoveries(t *testing.T) {
	retry := time.Now().Add(time.Hour)
	old := &Worker{
		Service: "web",
		refusedRemediations: map[string]remediationRefusal{
			"restart-if-down": {reason: "preflight failed", retryAt: retry, attempted: true, repeats: 2},
			"removed-rule":    {reason: "blocked", retryAt: retry},
		},
		restoredRules: map[string]heldRecovery{
			"restart-if-down": {severity: severity.Error, notified: severity.Critical},
			"removed-rule":    {severity: severity.Error},
		},
	}
	saved := captureWorkerState([]*Worker{old})

	fresh := &Worker{Service: "web", Rules: []rules.Rule{{Name: "restart-if-down"}}}
	applyWorkerState([]*Worker{fresh}, saved)
	// The event_notify incident of the same rule must not replace the level
	// the carried recovery notified at.
	fresh.restoreIncidents(serviceIncidents{rules: map[string]severity.Level{"restart-if-down": severity.Error}})

	want := remediationRefusal{reason: "preflight failed", retryAt: retry, attempted: true, repeats: 2}
	if got := fresh.refusedRemediations; len(got) != 1 || got["restart-if-down"] != want {
		t.Errorf("refusedRemediations = %+v, want only restart-if-down with its retry time", got)
	}
	held := heldRecovery{severity: severity.Error, notified: severity.Critical}
	if got := fresh.restoredRules; len(got) != 1 || got["restart-if-down"] != held {
		t.Errorf("restoredRules = %+v, want only restart-if-down with its notified level", got)
	}
}

func TestReloadDoesNotRetryOrReannounceARefusedRemediation(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultPreflightFailed, Message: "preflight failed"}}
	tree := alertThenRestartTree("http")
	policy := rules.Policy{Cooldown: time.Minute}
	ops := &fakeNotifier{name: "ops", typ: "email"}
	w := h.worker(tree, policy, nil)
	w.Notifiers = map[string]notify.Notifier{"ops": ops}
	w.GlobalNotify = []string{"ops"}
	w.RunCycle(t.Context())

	fresh := h.worker(tree, policy, nil)
	fresh.Notifiers, fresh.GlobalNotify = w.Notifiers, w.GlobalNotify
	applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{w}))
	at := t0.Add(30 * time.Second)
	fresh.Now = func() time.Time { return at }
	fresh.RunCycle(t.Context())
	if len(h.ops) != 1 || h.countEvents(eventKindError) != 1 || len(ops.msgs) != 1 {
		t.Fatalf("after reload: operations=%v events=%v notifications=%v", h.ops, h.events, ops.msgs)
	}

	at = t0.Add(time.Minute)
	fresh.RunCycle(t.Context())
	if len(h.ops) != 2 || h.countEvents(eventKindError) != 2 || len(ops.msgs) != 1 {
		t.Fatalf("after retry time: operations=%v events=%v notifications=%v", h.ops, h.events, ops.msgs)
	}
}

// A preflight a reload cancelled refused nothing, so its rule does not wait for
// the cooldown to try again.
func TestReloadRetriesARemediationWhosePreflightItCut(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultPreflightFailed, Message: "preflight failed"}}
	tree, policy := remediationTree("restart-if-down", "http", "restart"), rules.Policy{Cooldown: 30 * time.Minute}
	w := h.worker(tree, policy, nil)
	ctx, reload := context.WithCancel(t.Context())
	operate := w.Operate
	w.Operate = func(ctx context.Context, action string) operation.Result {
		reload()
		return operate(ctx, action)
	}
	w.RunCycle(ctx)

	fresh := h.worker(tree, policy, nil)
	applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{w}))
	fresh.RunCycle(t.Context())
	if len(h.ops) != 2 {
		t.Fatalf("ops = %v, want the restart tried again after the reload", h.ops)
	}
}

// cutNotifier is a notifier whose next delivery a reload cancels.
type cutNotifier struct {
	fakeNotifier
	reload context.CancelFunc
}

func (n *cutNotifier) Send(ctx context.Context, m notify.Message) error {
	if n.reload == nil {
		return n.fakeNotifier.Send(ctx, m)
	}
	n.reload()
	n.reload = nil
	return ctx.Err()
}

// A reload cancels a delivery instead of waiting for a dead notifier. What it cut
// is sent by the next generation, and only once.
func TestReloadSendsAgainTheMessageItCut(t *testing.T) {
	for _, cut := range []string{"alert", "recovery"} {
		t.Run(cut, func(t *testing.T) {
			tree := alertRuleTree(nil)
			tree["rules"].(map[string]any)["warn-down"].(map[string]any)["clear"] = map[string]any{"cycles": 1}
			h := &workerHarness{}
			ops := &cutNotifier{name: "ops"}
			generation := func() *Worker {
				w := h.worker(tree, rules.Policy{}, nil)
				w.Notifiers, w.GlobalNotify = map[string]notify.Notifier{"ops": ops}, []string{"ops"}
				return w
			}
			w := generation()
			cycle := func(cache map[string]checks.Result, reload bool) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				h.cache = cache
				if !reload {
					w.RunCycle(ctx)
					return
				}
				ops.reload = cancel
				w.RunCycle(ctx)
				fresh := generation()
				applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{w}))
				w = fresh
			}
			healthy := map[string]checks.Result{"http": {Check: "http", OK: true}}

			cycle(failedCache("http"), cut == "alert")
			cycle(failedCache("http"), false)
			cycle(failedCache("http"), false)
			if len(ops.msgs) != 1 {
				t.Fatalf("messages during the outage = %+v, want one alert", ops.msgs)
			}
			cycle(healthy, cut == "recovery")
			cycle(healthy, false)
			cycle(healthy, false)
			if len(ops.msgs) != 2 || ops.msgs[1].Fields[sermoEnvEvent] != eventKindRecovered {
				t.Fatalf("messages = %+v, want one alert and one recovery", ops.msgs)
			}
		})
	}
}

// A reload that cuts the cycle's first message ends its evaluation: the probe it
// aborts for the next rule is no reading of a healthy target.
func TestReloadRaisesNoAlertFromAProbeItAborted(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })
	tree := alertRuleTree(nil)
	tree["rules"].(map[string]any)["z-probe"] = map[string]any{
		"type": "alert",
		"if":   map[string]any{"failed": map[string]any{"tcp": map[string]any{"host": "127.0.0.1", "port": target.Addr().(*net.TCPAddr).Port}}},
		"then": map[string]any{"action": "alert", "message": "target is down"},
	}
	h := &workerHarness{cache: failedCache("http")}
	ctx, reload := context.WithCancel(t.Context())
	w := h.worker(tree, rules.Policy{}, nil)
	w.CheckDeps.DefaultTimeout = time.Minute
	w.Notifiers, w.GlobalNotify = map[string]notify.Notifier{"ops": &cutNotifier{name: "ops", reload: reload}}, []string{"ops"}
	w.RunCycle(ctx)
	if h.countEvents(eventKindAlert) != 1 {
		t.Fatalf("events = %+v, want only the alert of warn-down", h.events)
	}
}

// A remediation whose alert the reload cut has not begun: the next generation
// runs it, without the cooldown of an attempt that did nothing.
func TestReloadRunsTheRemediationItKeptFromStarting(t *testing.T) {
	h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultOK}}
	tree, policy := alertThenRestartTree("http"), rules.Policy{Cooldown: 30 * time.Minute}
	ops := &cutNotifier{name: "ops"}
	generation := func() *Worker {
		w := h.worker(tree, policy, nil)
		w.Notifiers, w.GlobalNotify = map[string]notify.Notifier{"ops": ops}, []string{"ops"}
		return w
	}
	ctx, reload := context.WithCancel(t.Context())
	ops.reload = reload
	w := generation()
	w.RunCycle(ctx)
	if len(h.ops) != 0 {
		t.Fatalf("operations of the cancelled cycle = %v, want none", h.ops)
	}
	fresh := generation()
	applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{w}))
	fresh.RunCycle(t.Context())
	if len(h.ops) != 1 || len(ops.msgs) != 1 {
		t.Fatalf("operations = %v, messages = %+v; want the restart and its alert once", h.ops, ops.msgs)
	}
}

// A guard whose probe the reload aborts gave no answer: that is no error of the
// guard, and the rules that were firing are news for the next generation.
func TestReloadLeavesTheRulesOfAnAbortedGuardToTheNextCycle(t *testing.T) {
	tree := remediationTree("restart-if-down", "http", "restart")
	ruleSet := tree["rules"].(map[string]any)
	ruleSet["restart-if-down"].(map[string]any)["dry_run"] = true
	ruleSet["not-while-inactive"] = map[string]any{
		"type": "guard", "blocks": []any{"restart"},
		"if":   map[string]any{"service": map[string]any{"state": "inactive"}},
		"then": map[string]any{"action": "block", "message": "inactive"},
	}
	h := &workerHarness{cache: failedCache("http")}
	ctx, reload := context.WithCancel(t.Context())
	w := h.worker(tree, rules.Policy{}, nil)
	w.CheckDeps.Status = func(ctx context.Context) (servicemgr.Status, error) {
		reload()
		return servicemgr.StatusUnknown, ctx.Err()
	}
	w.RunCycle(ctx)
	if len(h.events) != 0 {
		t.Fatalf("events of the cancelled cycle = %+v, want none", h.events)
	}
	fresh := h.worker(tree, rules.Policy{}, nil)
	applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{w}))
	fresh.RunCycle(t.Context())
	fresh.RunCycle(t.Context())
	if h.countEvents(eventKindDryRun) != 1 {
		t.Fatalf("events = %+v, want the rehearsed restart once", h.events)
	}
}

// The rules behind the one whose alert the reload cut were not withheld by it:
// it never acted.
func TestReloadWithholdsNoRuleForAnActionItKeptFromStarting(t *testing.T) {
	h := &workerHarness{cache: failedCache("http")}
	tree := alertThenRestartTree("http")
	tree["rules"].(map[string]any)["z-restart"] = remediationTree("z-restart", "http", "restart")["rules"].(map[string]any)["z-restart"]
	ctx, reload := context.WithCancel(t.Context())
	w := h.worker(tree, rules.Policy{}, nil)
	w.Notifiers, w.GlobalNotify = map[string]notify.Notifier{"ops": &cutNotifier{name: "ops", reload: reload}}, []string{"ops"}
	w.RunCycle(ctx)
	if len(h.ops) != 0 || h.countEvents(eventKindSuppressed) != 0 {
		t.Fatalf("operations = %v, events = %+v; want nothing done and nothing withheld", h.ops, h.events)
	}
}

func TestReloadDeliversAHeldRecoveryOnce(t *testing.T) {
	for name, undecided := range undecidedHTTPCycles() {
		t.Run(name, func(t *testing.T) {
			h := &workerHarness{cache: failedCache("http"), opResult: operation.Result{Status: operation.ResultPreflightFailed}}
			tree := alertThenRestartTree("http")
			policy := rules.Policy{Cooldown: time.Minute}
			ops := &fakeNotifier{name: "ops", typ: "email"}
			w := h.worker(tree, policy, nil)
			w.Notifiers = map[string]notify.Notifier{"ops": ops}
			w.GlobalNotify = []string{"ops"}
			w.RunCycle(t.Context())
			h.cache = undecided
			w.RunCycle(t.Context())

			fresh := h.worker(tree, policy, nil)
			fresh.Notifiers, fresh.GlobalNotify = w.Notifiers, w.GlobalNotify
			applyWorkerState([]*Worker{fresh}, captureWorkerState([]*Worker{w}))
			fresh.RunCycle(t.Context())
			if h.ruleRecoveries("restart-on-stale-binary") != 0 || len(ops.msgs) != 1 {
				t.Fatalf("undecided after reload: events=%v notifications=%v", h.events, ops.msgs)
			}
			h.cache = map[string]checks.Result{"http": {Check: "http", OK: true}}
			fresh.RunCycle(t.Context())
			fresh.RunCycle(t.Context())
			if h.ruleRecoveries("restart-on-stale-binary") != 1 || len(ops.msgs) != 2 || len(h.ops) != 1 {
				t.Fatalf("healthy after reload: operations=%v events=%v notifications=%v", h.ops, h.events, ops.msgs)
			}
		})
	}
}
