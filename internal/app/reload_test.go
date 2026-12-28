package app

import (
	"path/filepath"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/rules"
	"sermo/internal/severity"
)

func TestCaptureAndApplyWorkerState(t *testing.T) {
	t0 := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	old := &Worker{
		Service: "web",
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

	fresh := &Worker{Service: "web", State: &rules.RemediationState{}}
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
