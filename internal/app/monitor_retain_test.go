package app

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/state"
)

// A stop during the start-up detection leaves targets undetected, not retired:
// their open incidents and stored episodes wait for the next start.
func TestMonitorStoppedDuringStartKeepsStoredState(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		store := openRuleStateStore(t)
		router, _, _ := outageRouter(t, store, 0)
		router.deliver(t.Context(), eventNotification{App: "demo", Kind: eventKindFiring})
		if err := store.SetWatchRuntimeState("app:demo", watchStateDefaultSlot, state.WatchRuntimeRecord{Firing: true}); err != nil {
			t.Fatal(err)
		}
		mon := NewMonitor(&config.Config{}, Deps{EventNotify: router, RuleState: store, WatchState: store}, Scheduler{}, nil, nil, nil, nil, nil)
		mon.Logger = slog.New(slog.DiscardHandler)
		ctx, stop := context.WithCancel(t.Context())
		if stopped {
			stop()
		}
		mon.mu.Lock()
		mon.startGenerationLocked(ctx, true)
		mon.stopGenerationLocked(true)
		mon.mu.Unlock()
		stop()

		incidents, err := store.ActiveEventNotifyIncidents()
		if err != nil {
			t.Fatal(err)
		}
		_, found, err := store.WatchRuntimeState("app:demo", watchStateDefaultSlot)
		if err != nil {
			t.Fatal(err)
		}
		if (len(incidents) == 1) != stopped || found != stopped {
			t.Errorf("stopped=%t: open incidents = %q, stored episode kept = %t, want both kept only after a stop", stopped, incidents, found)
		}
	}
}

// The readings of a service the configuration no longer runs are its check
// episodes at the next start, so they go too: enabled again, its first failure
// is announced.
func TestMonitorGenerationDropsReadingsOfServicesItDoesNotRun(t *testing.T) {
	store := openRuleStateStore(t)
	types := map[string]string{"http": checks.CheckTypeHTTP}
	snapshots, err := NewPersistentSnapshots(store, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range []string{"web", "disabled"} {
		snapshots.publishConfigured(service, failedCache("http"), map[string]bool{"http": true}, types, "config")
	}
	cfg := &config.Config{Services: map[string]*config.Document{
		"web":      {Name: "web", Body: map[string]any{}},
		"disabled": {Name: "disabled", Body: map[string]any{"enabled": false}},
	}}
	mon := NewMonitor(cfg, Deps{Snapshots: snapshots}, Scheduler{}, nil, nil, nil, nil, nil)
	mon.Logger = slog.Default()
	mon.retainTargetStateLocked()

	restarted, err := NewPersistentSnapshots(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, registry := range map[string]*Snapshots{"reload": snapshots, "restart": restarted} {
		for service, want := range map[string]int{"web": 1, "disabled": 0} {
			if got := len(checkEpisodesFromSnapshots(registry, service, types, "config")); got != want {
				t.Errorf("%s: %s inherits %d check episodes, want %d", name, service, got, want)
			}
		}
	}
}

// A db_queries watch restores its open incidents from its reading, so that goes
// with the watch: configured again, it does not announce the end of statements
// from before it was removed.
func TestMonitorGenerationDropsReadingsOfWatchesItDoesNotRun(t *testing.T) {
	store := openRuleStateStore(t)
	snapshots, err := NewPersistentWatchSnapshots(store, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{"queries": true, "gone": false, "web:queries": false, "unresolved:queries": true, "disabled:queries": false}
	for watch := range kept {
		f := newDBQueryFixture(t)
		f.w.name = watch
		f.w.publish = publishWatchSnapshots(snapshots, "config")
		f.queries = []checks.DBQuery{mariaQuery(7, 70, 4000, "app")}
		f.cycle()
	}
	cfg := &config.Config{Services: map[string]*config.Document{
		"web":        {Name: "web", Body: map[string]any{}},
		"unresolved": {Name: "unresolved", Body: map[string]any{}},
		"disabled":   {Name: "disabled", Body: map[string]any{"enabled": false}},
	}}
	mon := NewMonitor(cfg, Deps{WatchSnapshots: snapshots}, Scheduler{}, nil, nil, nil, []*Worker{{Service: "web"}}, []*Watch{{Name: "queries"}})
	mon.Logger = slog.Default()
	mon.retainTargetStateLocked()

	restarted, err := NewPersistentWatchSnapshots(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, registry := range map[string]*WatchSnapshots{"reload": snapshots, "restart": restarted} {
		for watch, want := range kept {
			if got := len(restoreDBQueries(registry, watch)) == 1; got != want {
				t.Errorf("%s: %s restores its incident = %v, want %v", name, watch, got, want)
			}
		}
	}
}

// A service or watch the generation does not run loses its persisted episode,
// window and pacing, so configuring it again later opens a fresh episode; one
// the config still enables keeps them across a daemon restart, even when its
// unit failed to resolve this time.
func TestMonitorGenerationDropsStateOfTargetsItDoesNotRun(t *testing.T) {
	store := openRuleStateStore(t)
	since := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	services := []string{"web", "unresolved", "disabled", "retired"}
	for _, service := range services {
		if err := store.SetRemediationState(service, state.RemediationRecord{LastActionAt: since}); err != nil {
			t.Fatalf("SetRemediationState(%s): %v", service, err)
		}
		if err := store.SetRuleWindowStates(service, map[string]state.RuleWindowRecord{
			"alert-if-down": {WindowRecord: state.WindowRecord{TrueSince: since}, Firing: true},
		}); err != nil {
			t.Fatalf("SetRuleWindowStates(%s): %v", service, err)
		}
	}
	watchStates := []string{"disk", "gone", "app:demo", "web:queue", "unresolved:queue", "retired:queue"}
	alarms := NewWatchAlarms(store, nil)
	for _, watch := range watchStates {
		if err := store.SetWatchRuntimeState(watch, watchStateDefaultSlot, state.WatchRuntimeRecord{Firing: true}); err != nil {
			t.Fatalf("SetWatchRuntimeState(%s): %v", watch, err)
		}
		alarms.Observe(watch, watchStateDefaultSlot, "config", state.WatchAlarmSlot{Active: true})
		silenceAlarm(t, alarms, watch)
	}
	// Of a multi-metric watch, "errors" is no longer configured; the metrics of a
	// service whose unit did not resolve are unknown.
	metricStates := map[[2]string]bool{
		{"uplink", metricStateSlotPrefix + "state"}:             true,
		{"uplink", metricStateSlotPrefix + "errors"}:            false,
		{"unresolved:uplink", metricStateSlotPrefix + "errors"}: true,
	}
	for key := range metricStates {
		if err := store.SetWatchRuntimeState(key[0], key[1], state.WatchRuntimeRecord{Firing: true}); err != nil {
			t.Fatalf("SetWatchRuntimeState(%s/%s): %v", key[0], key[1], err)
		}
	}

	cfg := &config.Config{Services: map[string]*config.Document{
		"web":        {Name: "web", Body: map[string]any{}},
		"unresolved": {Name: "unresolved", Body: map[string]any{}},
		"disabled":   {Name: "disabled", Body: map[string]any{"enabled": false}},
	}}
	workers := []*Worker{{Service: "web"}}
	watches := []*Watch{{Name: "disk"}, {Name: "demo", App: "demo"}, {Name: "uplink", StateSlot: metricStateSlotPrefix + "state"}}
	mon := NewMonitor(cfg, Deps{RuleState: store, WatchState: store, WatchAlarms: alarms}, Scheduler{}, nil, nil, nil, workers, watches)
	mon.Logger = slog.Default()

	mon.retainTargetStateLocked()

	for _, service := range services {
		_, found, err := store.RemediationState(service)
		if err != nil {
			t.Fatalf("RemediationState(%s): %v", service, err)
		}
		windows, err := store.RuleWindowStates(service)
		if err != nil {
			t.Fatalf("RuleWindowStates(%s): %v", service, err)
		}
		want := service == "web" || service == "unresolved"
		if found != want || windows["alert-if-down"].Firing != want {
			t.Errorf("%s rule state kept = (remediation %v, firing %v), want %v", service, found, windows["alert-if-down"].Firing, want)
		}
	}
	for _, watch := range watchStates {
		_, found, err := store.WatchRuntimeState(watch, watchStateDefaultSlot)
		if err != nil {
			t.Fatalf("WatchRuntimeState(%s): %v", watch, err)
		}
		want := watch == "disk" || watch == "app:demo" || watch == "unresolved:queue"
		if found != want {
			t.Errorf("%s watch state kept = %v, want %v", watch, found, want)
		}
		if watch == "app:demo" {
			continue // an application's watch has no alarm
		}
		if live, stored := alarms.status(watch).Silenced, NewWatchAlarms(store, nil).status(watch).Silenced; live != want || stored != want {
			t.Errorf("%s silenced alarm kept = (memory %v, store %v), want %v", watch, live, stored, want)
		}
	}
	for key, want := range metricStates {
		if _, found, err := store.WatchRuntimeState(key[0], key[1]); err != nil || found != want {
			t.Errorf("%s/%s state kept = %v (err %v), want %v", key[0], key[1], found, err, want)
		}
	}
}
