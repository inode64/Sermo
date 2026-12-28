package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/servicemgr"
	"sermo/internal/web"
)

func TestWebBackendHolderDashboardSnapshotKeepsOneGeneration(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	old := dashboardSnapshotBackend("old", "old-notifier")
	old.entries["old"].status = func(context.Context) (servicemgr.Status, error) {
		close(started)
		<-release
		return servicemgr.StatusActive, nil
	}
	next := dashboardSnapshotBackend("new", "new-notifier")
	holder := &WebBackendHolder{}
	holder.current.Store(&webGeneration{backend: old, generation: initialWebBackendGeneration})

	done := make(chan struct{})
	var snapshot struct {
		service    string
		notifier   string
		generation uint64
	}
	go func() {
		got := holder.DashboardSnapshot(context.Background(), time.Hour)
		if len(got.Services) > 0 {
			snapshot.service = got.Services[0].Name
		}
		if len(got.Notifiers) > 0 {
			snapshot.notifier = got.Notifiers[0].Name
		}
		snapshot.generation = got.Generation
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("old dashboard generation did not start")
	}
	holder.current.Store(&webGeneration{backend: next, generation: initialWebBackendGeneration + 1})
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("dashboard snapshot did not complete")
	}
	if snapshot.service != "old" || snapshot.notifier != "old-notifier" {
		t.Fatalf("dashboard snapshot = %+v, want one old generation", snapshot)
	}
	if snapshot.generation != initialWebBackendGeneration {
		t.Fatalf("dashboard generation = %d, want %d", snapshot.generation, initialWebBackendGeneration)
	}
}

// A web mutation keeps its pinned generation for the whole action (up to the
// operation timeout), so pinning must not make a reload — and, through the
// monitor lock it holds, the whole monitoring cycle — wait for that action.
func TestWebBackendHolderReloadIgnoresPinnedReads(t *testing.T) {
	watchCfg := func(name string) *config.Config {
		return cfgWithWatches(map[string]any{name: map[string]any{"check": map[string]any{"type": "count"}}})
	}
	holder, _ := NewWebBackendHolder(t.Context(), watchCfg("before-reload"), Deps{})

	pinned, generation := holder.BeginBackendRead()
	if pinned == nil || generation != initialWebBackendGeneration {
		t.Fatalf("pinned generation = %d, want %d", generation, initialWebBackendGeneration)
	}

	reloaded := make(chan struct{})
	go func() {
		holder.Reload(context.Background(), watchCfg("after-reload"), Deps{})
		close(reloaded)
	}()
	select {
	case <-reloaded:
	case <-time.After(5 * time.Second):
		t.Fatal("reload waited for an outstanding pinned read")
	}

	if _, current := holder.BeginBackendRead(); current != initialWebBackendGeneration+1 {
		t.Fatalf("generation after reload = %d, want %d", current, initialWebBackendGeneration+1)
	}
	if got := watchNames(pinnedBackend(t, holder).Watches(context.Background())); got != "after-reload" {
		t.Fatalf("holder watches = %q, want the reloaded generation", got)
	}
	// The pin is the instance: an action that passed its precondition keeps the
	// identity it was authorized against.
	if got := watchNames(pinned.Watches(context.Background())); got != "before-reload" {
		t.Fatalf("pinned watches = %q, want the pinned generation", got)
	}
}

func watchNames(watches []web.Watch) string {
	names := make([]string, 0, len(watches))
	for _, w := range watches {
		names = append(names, w.Name)
	}
	return strings.Join(names, ",")
}

func dashboardSnapshotBackend(service, notifier string) *WebBackend {
	return &WebBackend{
		cfg:   &config.Config{},
		order: []string{service},
		entries: map[string]*webEntry{
			service: {
				status: func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusActive, nil },
			},
		},
		notifierOrder: []string{notifier},
		notifiers:     map[string]*webNotifier{notifier: {name: notifier}},
	}
}

// pinnedBackend returns the holder's active backend the way the web server
// reads it, failing the test when none is installed.
// A manual probe outlives the generation that started it: the next one shows it
// and refuses a second one beside it.
func TestWebBackendHolderReloadKeepsTheRunningProbe(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{"disk-speed": map[string]any{
		"check": map[string]any{"type": checks.CheckTypeHdparm, "device": "/dev/sda", "read": map[string]any{"op": "<", "value": 50}},
	}})
	runner := &blockingProbeRunner{started: make(chan struct{}, 2), release: make(chan struct{})}
	deps := Deps{ExecxRunner: runner, WatchSnapshots: NewWatchSnapshots(), DefaultTimeout: 5 * time.Second}
	holder, warnings := NewWebBackendHolder(t.Context(), cfg, deps)
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	first := pinnedBackend(t, holder)
	finished := make(chan web.ActionResult, 1)
	go func() { finished <- first.ProbeWatch(t.Context(), "disk-speed") }()
	<-runner.started

	holder.Reload(t.Context(), cfg, deps)
	next := pinnedBackend(t, holder)
	if next.Watches(t.Context())[0].Probe == nil {
		t.Error("the running probe left the listing on reload")
	}
	second := make(chan web.ActionResult, 1)
	go func() { second <- next.ProbeWatch(t.Context(), "disk-speed") }()
	select {
	case <-runner.started:
		t.Error("a second probe started while the first one still ran")
	case res := <-second:
		if res.OK || !strings.Contains(res.Message, "already") {
			t.Errorf("second probe = %+v, want refused as already running", res)
		}
	}
	close(runner.release)
	<-finished
	if next.Watches(t.Context())[0].Probe != nil {
		t.Error("the finished probe stayed in the listing")
	}
}

func pinnedBackend(t *testing.T, holder *WebBackendHolder) web.Backend {
	t.Helper()
	backend, _ := holder.BeginBackendRead()
	if backend == nil {
		t.Fatal("holder has no active backend")
	}
	return backend
}
