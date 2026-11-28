package app

import (
	"log/slog"
	"testing"
	"time"

	"sermo/internal/config"
	"sermo/internal/state"
)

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
	for _, watch := range watchStates {
		if err := store.SetWatchRuntimeState(watch, watchStateDefaultSlot, state.WatchRuntimeRecord{Firing: true}); err != nil {
			t.Fatalf("SetWatchRuntimeState(%s): %v", watch, err)
		}
	}

	cfg := &config.Config{Services: map[string]*config.Document{
		"web":        {Name: "web", Body: map[string]any{}},
		"unresolved": {Name: "unresolved", Body: map[string]any{}},
		"disabled":   {Name: "disabled", Body: map[string]any{"enabled": false}},
	}}
	workers := []*Worker{{Service: "web"}}
	watches := []*Watch{{Name: "disk"}, {Name: "demo", App: "demo"}}
	mon := NewMonitor(cfg, Deps{RuleState: store, WatchState: store}, Scheduler{}, nil, nil, nil, workers, watches)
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
	}
}
