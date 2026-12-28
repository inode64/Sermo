package app

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sermo/internal/config"
	"sermo/internal/emission"
	"sermo/internal/execx/execxtest"
	"sermo/internal/notify"
	"sermo/internal/rules"
)

func cfgWithWatches(raw map[string]any) *config.Config {
	return &config.Config{Global: config.Global{Raw: map[string]any{"watches": raw}}}
}

func cfgWithWatchDefaults(raw, defaults map[string]any) *config.Config {
	return &config.Config{Global: config.Global{Raw: map[string]any{"watches": raw, "defaults": defaults}}}
}

type typedNotifier struct {
	name string
	typ  string
}

func (n typedNotifier) Name() string { return n.name }
func (n typedNotifier) Type() string { return n.typ }
func (n typedNotifier) Send(context.Context, notify.Message) error {
	return nil
}

func TestBuildWatchesProcessKillAction(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"kill-stale-sudo": map[string]any{
			"check": map[string]any{"type": "process", "name": "/usr/bin/sudo", "user": "root", "for": "120m"},
			"then":  map[string]any{"kill": map[string]any{"signal": "TERM"}},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, ExecxRunner: &execxtest.Runner{}}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("a kill-only process watch should build cleanly, got warnings: %v", warns)
	}
	if len(watches) != 1 {
		t.Fatalf("expected 1 watch, got %d", len(watches))
	}
	if watches[0].CheckType != "process" {
		t.Fatalf("check type = %q, want process", watches[0].CheckType)
	}
}

func TestBuildWatchesDBusIntrospectionProbe(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"display-manager": map[string]any{
			"check": map[string]any{
				"type": "dbus", "bus_name": "org.gnome.DisplayManager", "object_path": "/org/gnome/DisplayManager/Manager",
				"probe": "introspect", "dbus_interface": "org.gnome.DisplayManager.Manager",
			},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second}, time.Minute)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(watches) != 1 || watches[0].Name != "display-manager" || watches[0].CheckType != "dbus" {
		t.Fatalf("D-Bus host watches = %+v", watches)
	}
}

func TestBuildWatchesProcessKillActionRejectsUnsafeSelector(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"kill-stale-sudo": map[string]any{
			"check": map[string]any{"type": "process", "name": "sudo", "for": "120m"},
			"then":  map[string]any{"kill": map[string]any{"signal": "TERM"}},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, ExecxRunner: &execxtest.Runner{}}, 30*time.Second)
	if len(watches) != 0 {
		t.Fatalf("unsafe kill watch should not build, got %d watches", len(watches))
	}
	if len(warns) != 1 || warns[0] != "watch kill-stale-sudo: then.kill requires check.name to be an absolute resolved exe path" {
		t.Fatalf("warnings = %v", warns)
	}
}

func TestBuildWatchesStorageExpandAction(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"expand-backup": map[string]any{
			"dry_run": true,
			"check": map[string]any{
				"type":     "storage",
				"path":     "/mnt/backup",
				"free_pct": map[string]any{"op": "<", "value": 10},
			},
			"policy": map[string]any{"cooldown": "30m"},
			"then":   map[string]any{"expand": map[string]any{"by": "5G"}},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, ExecxRunner: &execxtest.Runner{}}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(watches) != 1 {
		t.Fatalf("expected 1 watch, got %d", len(watches))
	}
	w := watches[0]
	if w.Expand == nil || w.Expand.By != 5<<30 {
		t.Fatalf("expand not parsed: %+v", w.Expand)
	}
	if !w.DryRun {
		t.Fatal("dry_run not parsed")
	}
	if w.Expander == nil {
		t.Fatal("expander must be injected")
	}
	if w.Policy.Cooldown != 30*time.Minute {
		t.Fatalf("policy cooldown = %v, want 30m", w.Policy.Cooldown)
	}
	if w.CheckType != "storage" {
		t.Fatalf("check type = %q, want storage", w.CheckType)
	}
}

func TestBuildWatchesEmissionOverridesGlobal(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"storage-root": map[string]any{
			"check": map[string]any{
				"type":     "storage",
				"path":     "/",
				"used_pct": map[string]any{"op": ">", "value": 90},
			},
			"emission": map[string]any{"events": "every_cycle"},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{
		DefaultTimeout: time.Second,
		GlobalEmission: emission.Policy{
			Events: emission.ModeOnChange,
			Notify: emission.ModeEveryCycle,
		},
	}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(watches) != 1 {
		t.Fatalf("expected 1 watch, got %d", len(watches))
	}
	if watches[0].Emission.Events != emission.ModeEveryCycle {
		t.Fatalf("watch events emission = %q, want every_cycle", watches[0].Emission.Events)
	}
	if watches[0].Emission.Notify != emission.ModeEveryCycle {
		t.Fatalf("watch notify emission = %q, want inherited every_cycle", watches[0].Emission.Notify)
	}
}

func TestBuildWatchesClearWindowFallback(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"inherits-default": map[string]any{
			"check": map[string]any{
				"type":     "storage",
				"path":     "/",
				"used_pct": map[string]any{"op": ">", "value": 90},
			},
		},
		"own-clear": map[string]any{
			"check": map[string]any{
				"type":     "storage",
				"path":     "/var",
				"used_pct": map[string]any{"op": ">", "value": 90},
			},
			"clear": map[string]any{"cycles": 1},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{
		DefaultTimeout: time.Second,
		GlobalClear:    &rules.ForWindow{Duration: rules.DefaultClearWindow},
	}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	byName := map[string]*Watch{}
	for _, w := range watches {
		byName[w.Name] = w
	}
	if w := byName["inherits-default"]; w == nil || w.Window.Clear == nil || w.Window.Clear.Duration != rules.DefaultClearWindow {
		t.Fatalf("watch without clear must inherit the global fallback, got %+v", w.Window.Clear)
	}
	if w := byName["own-clear"]; w == nil || w.Window.Clear == nil || w.Window.Clear.Cycles != 1 {
		t.Fatalf("watch with its own clear must keep it, got %+v", w.Window.Clear)
	}
}

func TestBuildWatchesDryRunFromDefaultsCanBeOverridden(t *testing.T) {
	cfg := cfgWithWatchDefaults(map[string]any{
		"inherited": map[string]any{
			"check": map[string]any{"type": "load", "load1": map[string]any{"op": ">", "value": 10}},
			"then":  map[string]any{"notify": []any{"ops"}},
		},
		"live": map[string]any{
			"dry_run": false,
			"check":   map[string]any{"type": "load", "load1": map[string]any{"op": ">", "value": 20}},
			"then":    map[string]any{"notify": []any{"ops"}},
		},
	}, map[string]any{"dry_run": true})
	watches, warns := BuildWatches(cfg, Deps{
		Notifiers: map[string]notify.Notifier{"ops": &fakeNotifier{name: "ops"}},
	}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	byName := map[string]*Watch{}
	for _, w := range watches {
		byName[w.Name] = w
	}
	if !byName["inherited"].DryRun {
		t.Fatal("defaults.dry_run should enable dry-run for watches")
	}
	if byName["live"].DryRun {
		t.Fatal("watch dry_run false should override defaults.dry_run")
	}
}

func TestBuildWatchesStorageExpandNotifyNoneSuppressesDefault(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"expand-backup": map[string]any{
			"check": map[string]any{
				"type":     "storage",
				"path":     "/mnt/backup",
				"free_pct": map[string]any{"op": "<", "value": 10},
			},
			"then": map[string]any{
				"notify": "none",
				"expand": map[string]any{"by": "5G"},
			},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{
		DefaultTimeout: time.Second,
		ExecxRunner:    &execxtest.Runner{},
		GlobalNotify:   []string{"ops"},
		Notifiers:      map[string]notify.Notifier{"ops": &fakeNotifier{name: "ops"}},
	}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(watches) != 1 {
		t.Fatalf("expected 1 watch, got %d", len(watches))
	}
	if watches[0].Expand == nil {
		t.Fatalf("expand not parsed: %+v", watches[0])
	}
	if watches[0].CheckType != "storage" {
		t.Fatalf("check type = %q, want storage", watches[0].CheckType)
	}
	if len(watches[0].Notifiers) != 0 {
		t.Fatalf("notify none must suppress global default, got %v", watches[0].Notifiers)
	}
}

func TestBuildWatchesAbsentThenIsPureMonitorOnlyStorage(t *testing.T) {
	// Bare storage watch (no then): alert-only, globals ignored.
	cfg := cfgWithWatches(map[string]any{
		"storage-root": map[string]any{
			"check": map[string]any{
				"type":     "storage",
				"path":     "/",
				"used_pct": map[string]any{"op": ">=", "value": 90},
			},
			// no "then" key (bare = pure alert-only)
		},
	})
	watches, warns := BuildWatches(cfg, Deps{
		DefaultTimeout: time.Second,
		GlobalNotify:   []string{"ops"},
		Notifiers:      map[string]notify.Notifier{"ops": &fakeNotifier{name: "ops"}},
	}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(watches) != 1 {
		t.Fatalf("expected 1 watch, got %d", len(watches))
	}
	if len(watches[0].Notifiers) != 0 {
		t.Fatalf("bare disk (absent then) must not inherit globals (pure monitor-only), got %v", watches[0].Notifiers)
	}
}

func TestBuildWatchesAppliesWatchMonitorMode(t *testing.T) {
	tests := []struct {
		name          string
		mode          any
		initialFound  bool
		initialActive bool
		wantActive    bool
		wantPaused    bool
	}{
		{name: "default enabled forces active", initialFound: true, initialActive: false, wantActive: true},
		{name: "explicit enabled forces active", mode: config.MonitorEnabled, initialFound: true, initialActive: false, wantActive: true},
		{name: "disabled forces paused", mode: config.MonitorDisabled, initialFound: true, initialActive: true, wantActive: false, wantPaused: true},
		{name: "previous preserves paused state", mode: config.MonitorPrevious, initialFound: true, initialActive: false, wantActive: false, wantPaused: true},
		{name: "previous first run defaults active", mode: config.MonitorPrevious, wantActive: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			if tt.initialFound {
				store.active[WatchMonitorKey("storage-root")] = tt.initialActive
			}
			entry := map[string]any{
				"check": map[string]any{
					"type":     "storage",
					"path":     "/",
					"used_pct": map[string]any{"op": ">=", "value": 90},
				},
				"then": map[string]any{"hook": map[string]any{"command": []any{"/x"}}},
			}
			if tt.mode != nil {
				entry["monitor"] = tt.mode
			}
			cfg := cfgWithWatches(map[string]any{"storage-root": entry})
			watches, warns := BuildWatches(cfg, Deps{Monitor: store, DefaultTimeout: time.Second}, 30*time.Second)
			if len(warns) != 0 || len(watches) != 1 {
				t.Fatalf("watches=%d warnings=%v", len(watches), warns)
			}
			if got := store.active[WatchMonitorKey("storage-root")]; got != tt.wantActive {
				t.Fatalf("stored active = %v, want %v", got, tt.wantActive)
			}
			if got := watches[0].IsPaused != nil && watches[0].IsPaused(); got != tt.wantPaused {
				t.Fatalf("paused = %v, want %v", got, tt.wantPaused)
			}
		})
	}
}

func TestBuildWatchesNotifyNoneIsMonitorOnly(t *testing.T) {
	// The explicit `notify: [none]` opt-out builds the watch (state visible in
	// the dashboard and events) with no notifiers and no warning — unlike an
	// empty then, which stays rejected.
	cfg := cfgWithWatches(map[string]any{
		"storage-root": map[string]any{
			"check": map[string]any{
				"type":     "storage",
				"path":     "/",
				"used_pct": map[string]any{"op": ">=", "value": 90},
			},
			"then": map[string]any{"notify": []any{"none"}},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second}, 30*time.Second)
	if len(watches) != 1 || len(warns) != 0 {
		t.Fatalf("watches=%d warns=%v, want one monitor-only watch", len(watches), warns)
	}
	if len(watches[0].Notifiers) != 0 || len(watches[0].Hook.Command) != 0 {
		t.Fatalf("opted-out watch must carry no notifiers/hook: %+v", watches[0])
	}
}

func TestBuildWatchesAbsentThenIsPureMonitorOnly(t *testing.T) {
	// Omitting `then` entirely: builds as pure alert-only (firing events for
	// web+log), globals are ignored, zero notifiers/hook, Cycle still wired.
	cfg := cfgWithWatches(map[string]any{
		"app-data": map[string]any{
			"check": map[string]any{
				"type":  "file",
				"paths": []any{"/var/lib/app"},
				"size":  map[string]any{"on": "change"},
			},
			// no then key
		},
	})
	watches, warns := BuildWatches(cfg, Deps{
		DefaultTimeout: time.Second,
		GlobalNotify:   []string{"ops"},
		Notifiers:      map[string]notify.Notifier{"ops": &fakeNotifier{name: "ops"}},
	}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(watches) != 1 {
		t.Fatalf("expected 1 watch, got %d", len(watches))
	}
	if watches[0].Cycle == nil {
		t.Fatal("file watch must wire a Cycle override")
	}
	if len(watches[0].Notifiers) != 0 || len(watches[0].Hook.Command) != 0 {
		t.Fatalf("absent-then must have no notifiers/hook (pure monitor-only): %+v", watches[0])
	}
}

func TestBuildWatchesExpandRejectedOnNonStorage(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"bad-expand": map[string]any{
			"check": map[string]any{"type": "load", "load1": map[string]any{"op": ">=", "value": 10}},
			"then":  map[string]any{"expand": map[string]any{"by": "5G"}},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, ExecxRunner: &execxtest.Runner{}}, 30*time.Second)
	if len(watches) != 0 || len(warns) == 0 {
		t.Fatalf("then.expand on a non-storage watch must warn and not build: watches=%d warns=%v", len(watches), warns)
	}
}

func TestBuildWatchesBuildsStorage(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"storage-root": map[string]any{
			"check": map[string]any{
				"type":     "storage",
				"path":     "/",
				"used_pct": map[string]any{"op": ">=", "value": 90},
			},
			"for":  map[string]any{"cycles": 3},
			"then": map[string]any{"hook": map[string]any{"command": []any{"/usr/local/bin/alert.sh"}, "expect_exit": []any{0, 1}}},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, ExecxRunner: &execxtest.Runner{}}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(watches) != 1 {
		t.Fatalf("expected 1 watch, got %d", len(watches))
	}
	w := watches[0]
	if w.Name != "storage-root" || w.CheckType != "storage" || w.Interval != 30*time.Second {
		t.Fatalf("unexpected watch: %+v", w)
	}
	if w.Window.For == nil || w.Window.For.Cycles != 3 {
		t.Fatalf("for window not parsed: %+v", w.Window)
	}
	if len(w.Hook.Command) != 1 {
		t.Fatalf("hook command not parsed: %+v", w.Hook)
	}
	if !slices.Equal(w.Hook.ExpectExit, []int{0, 1}) {
		t.Fatalf("hook expect_exit not parsed: %+v", w.Hook.ExpectExit)
	}
}

func TestBuildWatchesBuildsSingleWatch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		watchName string
		checkType string
		watch     map[string]any
	}{
		{
			name:      "file",
			watchName: "app-data",
			checkType: "file",
			watch: map[string]any{
				"check": map[string]any{
					"type":        "file",
					"paths":       []any{"/var/lib/app", "/srv/app"},
					"recursive":   true,
					"older_than":  "24h",
					"size":        map[string]any{"op": ">", "value": 1024},
					"permissions": map[string]any{"on": "change"},
					"existence":   map[string]any{"on": "delete"},
				},
				"then": map[string]any{"hook": map[string]any{"command": []any{"/usr/local/bin/file.sh"}}},
			},
		},
		{
			name:      "process",
			watchName: "hot-workers",
			checkType: "process",
			watch: map[string]any{
				"check": map[string]any{
					"type":   "process",
					"name":   "myworker",
					"user":   "www-data",
					"for":    "5m",
					"cpu":    map[string]any{"op": ">", "value": 80},
					"memory": map[string]any{"op": ">", "value": 524288000},
					"io":     map[string]any{"op": ">", "value": 10485760},
				},
				"then": map[string]any{"hook": map[string]any{"command": []any{"/usr/local/bin/proc.sh"}}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cfgWithWatches(map[string]any{tc.watchName: tc.watch})
			watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, ExecxRunner: &execxtest.Runner{}}, 30*time.Second)
			if len(warns) != 0 {
				t.Fatalf("unexpected warnings: %v", warns)
			}
			if len(watches) != 1 {
				t.Fatalf("expected 1 watch, got %d", len(watches))
			}
			w := watches[0]
			if w.Name != tc.watchName || w.CheckType != tc.checkType || w.Interval != 30*time.Second {
				t.Fatalf("unexpected watch: %+v", w)
			}
			if w.Cycle == nil {
				t.Fatal("watch must wire a Cycle override")
			}
		})
	}
}

func TestBuildWatchesWarnsOnCheckWithoutCondition(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check map[string]any
	}{
		{"file", map[string]any{"type": "file", "path": "/x"}},
		{"process", map[string]any{"type": "process", "name": "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cfgWithWatches(map[string]any{
				"bad": map[string]any{
					"check": tc.check,
					"then":  map[string]any{"hook": map[string]any{"command": []any{"/x.sh"}}},
				},
			})
			watches, warns := BuildWatches(cfg, Deps{}, time.Second)
			if len(watches) != 0 || len(warns) == 0 {
				t.Fatalf("expected a warning and no watch, got %d watches, warns %v", len(watches), warns)
			}
		})
	}
}

func TestNewStatefulWatch(t *testing.T) {
	now := func() time.Time { return time.Unix(0, 0) }
	emit := func(Event) {}
	cycle := func(context.Context) {}

	watch := newStatefulWatch("stateful", "file", map[string]any{}, Deps{Now: now, Emit: emit}, time.Minute, cycle)
	if watch.Name != "stateful" || watch.CheckType != "file" || watch.Interval != time.Minute {
		t.Fatalf("unexpected stateful watch: %+v", watch)
	}
	if watch.IsPaused == nil || watch.IsPaused() {
		t.Fatal("stateful watch must default to active monitoring")
	}
	if watch.Now == nil || watch.Emit == nil || watch.Cycle == nil {
		t.Fatalf("stateful watch must preserve runtime callbacks: %+v", watch)
	}
}

func TestNewCheckWatch(t *testing.T) {
	now := func() time.Time { return time.Unix(0, 0) }
	emit := func(Event) {}
	watch := newCheckWatch(checkWatchSpec{
		name:      "api",
		checkType: "http",
		actions:   watchActions{hook: HookSpec{Command: []string{"/bin/alert"}}, notifyInterval: time.Minute},
		dryRun:    true,
		interval:  30 * time.Second,
		stateSlot: "metric:latency",
	}, Deps{Now: now, Emit: emit})

	if watch.Name != "api" || watch.CheckType != "http" || watch.Interval != 30*time.Second || !watch.DryRun {
		t.Fatalf("unexpected check watch: %+v", watch)
	}
	if !watch.FireOnFail || watch.StateSlot != "metric:latency" || len(watch.Hook.Command) != 1 {
		t.Fatalf("check watch lost check-specific fields: %+v", watch)
	}
	if watch.IsPaused == nil || watch.IsPaused() || watch.Now == nil || watch.Emit == nil {
		t.Fatalf("check watch must wire shared runtime callbacks: %+v", watch)
	}
}

func TestBuildWatchesExpandsMetrics(t *testing.T) {
	for _, tc := range []struct {
		name      string
		watchName string
		checkType string
		watch     map[string]any
		wantCmds  []string
	}{
		{
			name:      "swap",
			watchName: "swap",
			checkType: "swap",
			watch: map[string]any{
				"check": map[string]any{"type": "swap"},
				"metrics": map[string]any{
					"usage": map[string]any{"used_pct": map[string]any{"op": ">=", "value": 80}, "then": map[string]any{"hook": map[string]any{"command": []any{"/usr/local/bin/swap-usage.sh"}}}},
					"io":    map[string]any{"delta": map[string]any{"op": ">", "value": 1000}, "then": map[string]any{"hook": map[string]any{"command": []any{"/usr/local/bin/swap-io.sh"}}}},
				},
			},
			wantCmds: []string{"/usr/local/bin/swap-usage.sh", "/usr/local/bin/swap-io.sh"},
		},
		{
			name:      "net",
			watchName: "net-eth0",
			checkType: "net",
			watch: map[string]any{
				"check": map[string]any{"type": "net", "interface": "eth0"},
				"metrics": map[string]any{
					"state":  map[string]any{"on": "change", "then": map[string]any{"hook": map[string]any{"command": []any{"/bin/state.sh"}}}},
					"errors": map[string]any{"delta": map[string]any{"op": ">", "value": 100}, "then": map[string]any{"hook": map[string]any{"command": []any{"/bin/err.sh"}}}},
				},
			},
			wantCmds: []string{"/bin/state.sh", "/bin/err.sh"},
		},
		{
			name:      "icmp",
			watchName: "ping-gw",
			checkType: "icmp",
			watch: map[string]any{
				"check": map[string]any{"type": "icmp", "host": "8.8.8.8", "count": 3},
				"metrics": map[string]any{
					"state":   map[string]any{"on": "change", "then": map[string]any{"hook": map[string]any{"command": []any{"/bin/state.sh"}}}},
					"latency": map[string]any{"threshold": map[string]any{"op": ">", "value": 100}, "then": map[string]any{"hook": map[string]any{"command": []any{"/bin/lat.sh"}}}},
				},
			},
			wantCmds: []string{"/bin/state.sh", "/bin/lat.sh"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cfgWithWatches(map[string]any{tc.watchName: tc.watch})
			watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, ExecxRunner: &execxtest.Runner{}}, 30*time.Second)
			if len(warns) != 0 {
				t.Fatalf("unexpected warnings: %v", warns)
			}
			if len(watches) != 2 {
				t.Fatalf("expected 2 expanded watches, got %d", len(watches))
			}
			cmds := map[string]bool{}
			for _, w := range watches {
				if w.CheckType != tc.checkType || w.Name != tc.watchName || w.Interval != 30*time.Second {
					t.Fatalf("unexpected watch: %+v", w)
				}
				cmds[w.Hook.Command[0]] = true
			}
			for _, cmd := range tc.wantCmds {
				if !cmds[cmd] {
					t.Fatalf("missing per-metric hook %q, got %v", cmd, cmds)
				}
			}
		})
	}
}

// TestBuildWatchesMetricWiresSettling guards against metric watches (net/icmp/
// swap) being built without deps.Settling: without it their RunCycle never marks
// the watch observed, so the settling registry keeps the key pending forever —
// the watch is stuck in state "starting" and the daemon's first-cycle readiness
// gate never clears (/readyz wedged at 503). The single-shot builders already
// wire Settling; the metric builder must too.
func TestBuildWatchesMetricWiresSettling(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"net-eth0": map[string]any{
			"check": map[string]any{"type": "net", "interface": "eth0"},
			"metrics": map[string]any{
				"state": map[string]any{
					"on":   "change",
					"then": map[string]any{"hook": map[string]any{"command": []any{"/bin/state.sh"}}},
				},
			},
		},
	})
	settling := NewSettling(nil)
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, Settling: settling, Panic: &PanicGate{}}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(watches) != 1 {
		t.Fatalf("expected 1 watch, got %d", len(watches))
	}
	if watches[0].Settling != settling {
		t.Fatalf("metric watch must carry deps.Settling so it can settle out of \"starting\"")
	}
	if watches[0].InPanic == nil {
		t.Fatalf("metric watch must carry deps.Panic.Active so panic mode suppresses it")
	}
}

func TestBuildWatchesMetricHonorsNotifyInterval(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"swap": map[string]any{
			"check": map[string]any{"type": "swap"},
			"metrics": map[string]any{
				"usage": map[string]any{
					"used_pct": map[string]any{"op": ">=", "value": 80},
					"then":     map[string]any{"notify": []any{"ops"}, "notify_interval": "30m"},
				},
			},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, GlobalNotify: []string{"ops"}}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(watches) != 1 {
		t.Fatalf("expected 1 watch, got %d", len(watches))
	}
	if watches[0].NotifyInterval != 30*time.Minute {
		t.Fatalf("metric watch must honor notify_interval, got %v", watches[0].NotifyInterval)
	}
}

func TestBuildRaidWatchNotifyOn(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"raid-md0": map[string]any{
			"check": map[string]any{"type": "raid", "array": "md0", "sysfs_changes": true},
			"then":  map[string]any{"notify": []any{"ops"}, "notify_on": []any{"on_degraded", "on_array_change"}},
		},
	})
	n := typedNotifier{name: "ops", typ: "wall"}
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, Notifiers: map[string]notify.Notifier{"ops": n}}, time.Minute)
	if len(warns) != 0 || len(watches) != 1 {
		t.Fatalf("raid notify_on build = watches=%v warnings=%v", watches, warns)
	}
	if !watches[0].RaidNotifyEvents["on_degraded"] || !watches[0].RaidNotifyEvents["on_array_change"] {
		t.Fatalf("raid events = %+v", watches[0].RaidNotifyEvents)
	}
	if len(watches[0].Notifiers) != 1 {
		t.Fatalf("notifiers = %v, want ops", watches[0].Notifiers)
	}
}

func TestBuildWatchesServiceCheckAsWatch(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"health": map[string]any{
			"check": map[string]any{"type": "tcp", "port": 5432, "host": "127.0.0.1"},
			"then":  map[string]any{"hook": map[string]any{"command": []any{"/x.sh"}}},
		},
		"backlog": map[string]any{
			"check": map[string]any{"type": "count", "path": "/tmp", "count": map[string]any{"op": ">", "value": 100}},
			"then":  map[string]any{"hook": map[string]any{"command": []any{"/y.sh"}}},
		},
		"ws": map[string]any{
			"check": map[string]any{"type": "websocket", "url": "ws://127.0.0.1/ws"},
			"then":  map[string]any{"hook": map[string]any{"command": []any{"/z.sh"}}},
		},
		"gateway": map[string]any{
			"check": map[string]any{"type": "route"},
			"then":  map[string]any{"hook": map[string]any{"command": []any{"/a.sh"}}},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second, ExecxRunner: &execxtest.Runner{}}, 30*time.Second)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	byName := map[string]*Watch{}
	for _, w := range watches {
		byName[w.Name] = w
	}
	if h := byName["health"]; h == nil || !h.FireOnFail {
		t.Fatalf("a tcp (health) watch should fire on failure: %+v", h)
	}
	for _, name := range []string{"ws", "gateway"} {
		if h := byName[name]; h == nil || !h.FireOnFail {
			t.Fatalf("%s health watch should fire on failure: %+v", name, h)
		}
	}
	if b := byName["backlog"]; b == nil || b.FireOnFail {
		t.Fatalf("a count (condition) watch should fire on OK, not failure: %+v", b)
	}
}

func TestWatchFireOnFailInvertsTrigger(t *testing.T) {
	var fired int32
	runner := HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error {
		atomic.AddInt32(&fired, 1)
		return nil
	})
	// A health check that is failing (OK=false) must fire when FireOnFail is set.
	w := &Watch{
		Name:       "health",
		Check:      stubCheck{name: "tcp", ok: false},
		FireOnFail: true,
		Runner:     runner,
		Hook:       HookSpec{Command: []string{"/bin/true"}},
	}
	w.RunCycle(context.Background())
	if atomic.LoadInt32(&fired) != 1 {
		t.Fatalf("FireOnFail watch should fire on a failing check, fired=%d", fired)
	}
	// A passing health check must NOT fire.
	fired = 0
	w.Check = stubCheck{name: "tcp", ok: true}
	w.state = rules.WindowState{}
	w.RunCycle(context.Background())
	if atomic.LoadInt32(&fired) != 0 {
		t.Fatalf("FireOnFail watch must not fire on a passing check, fired=%d", fired)
	}
}

// The recover hook runs exactly once, on the failed-to-ok edge — not while
// failing, not on later healthy cycles, and with SERMO_EVENT=recovered so the
// command can tell which edge invoked it.
func TestWatchRecoverHookFiresOnceOnRecovery(t *testing.T) {
	var recovered int32
	var gotEvent string
	runner := HookRunnerFunc(func(_ context.Context, cmd []string, env map[string]string, _ time.Duration) error {
		if len(cmd) > 0 && cmd[0] == "/bin/recover" {
			atomic.AddInt32(&recovered, 1)
			gotEvent = env["SERMO_EVENT"]
		}
		return nil
	})
	w := &Watch{
		Name:        "health",
		Check:       stubCheck{name: "tcp", ok: false},
		FireOnFail:  true,
		Runner:      runner,
		Hook:        HookSpec{Command: []string{"/bin/true"}},
		RecoverHook: HookSpec{Command: []string{"/bin/recover"}},
	}
	w.RunCycle(context.Background())
	if atomic.LoadInt32(&recovered) != 0 {
		t.Fatalf("recover hook must not run while firing, ran=%d", recovered)
	}
	w.Check = stubCheck{name: "tcp", ok: true}
	w.RunCycle(context.Background())
	if atomic.LoadInt32(&recovered) != 1 {
		t.Fatalf("recover hook must run once on the failed-to-ok edge, ran=%d", recovered)
	}
	if gotEvent != "recovered" {
		t.Fatalf("SERMO_EVENT = %q, want recovered", gotEvent)
	}
	w.RunCycle(context.Background())
	if atomic.LoadInt32(&recovered) != 1 {
		t.Fatalf("recover hook must not repeat on later healthy cycles, ran=%d", recovered)
	}
}

// sermod restarting during an incident must not lose the recovery edge: the first
// observation closes the restored episode, and the hook runs there or never.
func TestWatchRecoverHookRunsWhenARestoredEpisodeCloses(t *testing.T) {
	store := openRuleStateStore(t)
	first := &Watch{
		Name: "health", Check: stubCheck{name: "tcp", ok: false}, FireOnFail: true, StateStore: store,
		Hook: HookSpec{Command: []string{"/bin/true"}}, Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error { return nil }),
	}
	first.RunCycle(context.Background())

	var recovered []string
	settling := NewSettling(nil)
	settling.Reset([]string{SettlingWatchKey("health")})
	second := &Watch{
		Name: "health", Check: stubCheck{name: "tcp", ok: true}, FireOnFail: true, StateStore: store, Settling: settling,
		RecoverHook: HookSpec{Command: []string{"/bin/recover"}},
		Runner: HookRunnerFunc(func(_ context.Context, _ []string, env map[string]string, _ time.Duration) error {
			recovered = append(recovered, env["SERMO_EVENT"])
			return nil
		}),
	}
	second.RunCycle(context.Background())
	second.RunCycle(context.Background())

	if len(recovered) != 1 || recovered[0] != "recovered" {
		t.Fatalf("recover hook runs = %v, want one with SERMO_EVENT=recovered", recovered)
	}
}

// Dry-run reports the recover hook instead of executing it.
func TestWatchRecoverHookDryRun(t *testing.T) {
	var ran int32
	runner := HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error {
		atomic.AddInt32(&ran, 1)
		return nil
	})
	var events []Event
	w := &Watch{
		Name:        "health",
		Check:       stubCheck{name: "tcp", ok: false},
		FireOnFail:  true,
		DryRun:      true,
		Runner:      runner,
		Emit:        func(e Event) { events = append(events, e) },
		RecoverHook: HookSpec{Command: []string{"/bin/recover"}},
	}
	w.RunCycle(context.Background())
	w.Check = stubCheck{name: "tcp", ok: true}
	w.RunCycle(context.Background())
	if atomic.LoadInt32(&ran) != 0 {
		t.Fatalf("dry-run must not execute the recover hook, ran=%d", ran)
	}
	found := false
	for _, e := range events {
		if e.Kind == eventKindDryRun && strings.Contains(e.Message, "recover hook") {
			found = true
		}
	}
	if !found {
		t.Fatalf("dry-run recovery must report the suppressed hook, events=%+v", events)
	}
}

func TestBuildWatchesWarnsOnBadCheck(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"bad": map[string]any{
			"check": map[string]any{"type": "storage"}, // missing path/predicate
			"then":  map[string]any{"hook": map[string]any{"command": []any{"/x"}}},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{}, time.Second)
	if len(watches) != 0 || len(warns) == 0 {
		t.Fatalf("expected 0 watches and a warning, got %d / %v", len(watches), warns)
	}
}

func TestBuildWatchesNetWarnsOnBadMetric(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"net-eth0": map[string]any{
			"check": map[string]any{"type": "net", "interface": "eth0"},
			"metrics": map[string]any{
				"state": map[string]any{ // missing on/expect -> check build error
					"then": map[string]any{"hook": map[string]any{"command": []any{"/bin/x.sh"}}},
				},
			},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{}, time.Second)
	if len(watches) != 0 || len(warns) == 0 {
		t.Fatalf("expected 0 watches and a warning, got %d / %v", len(watches), warns)
	}
}

func TestHasConfiguredTargets(t *testing.T) {
	// No services and no watches: nothing configured.
	empty := &config.Config{Global: config.Global{Raw: map[string]any{}}}
	if HasConfiguredTargets(empty) {
		t.Fatalf("empty config should report no configured targets")
	}

	// A watch present but disabled still counts as configured, so the daemon
	// starts (and can enable it later via reload/web UI) instead of erroring.
	disabledWatch := cfgWithWatches(map[string]any{
		"storage-root": map[string]any{
			"enabled": false,
			"check":   map[string]any{"type": "storage", "path": "/"},
		},
	})
	watches, _ := BuildWatches(disabledWatch, Deps{DefaultTimeout: time.Second, ExecxRunner: &execxtest.Runner{}}, time.Second)
	if len(watches) != 0 {
		t.Fatalf("disabled watch should not build, got %d", len(watches))
	}
	if !HasConfiguredTargets(disabledWatch) {
		t.Fatalf("disabled watch should still count as a configured target")
	}

	// A disabled service also counts as configured.
	disabledSvc := &config.Config{
		Global:   config.Global{Raw: map[string]any{}},
		Services: map[string]*config.Document{"web": {Body: map[string]any{"enabled": false}}},
	}
	if !HasConfiguredTargets(disabledSvc) {
		t.Fatalf("disabled service should still count as a configured target")
	}
}

// TestBuildWatchesWarnsOomBehindMultiCycleWindow reproduces, at the product level, how
// a real OOM went unreported: the generated watch-oom carried the default
// for: {cycles: 10}, but an oom check reports a one-cycle counter delta, so the window
// could never be satisfied and the watch stayed green through the kill.
func TestBuildWatchesWarnsOomBehindMultiCycleWindow(t *testing.T) {
	for _, checkType := range []string{"oom", "coredump"} {
		t.Run(checkType, func(t *testing.T) { assertEdgeSensorWindowWarning(t, checkType) })
	}
}

// assertEdgeSensorWindowWarning checks one counter-delta edge sensor: a window
// longer than its one true cycle is reported, and the watch still runs.
func assertEdgeSensorWindowWarning(t *testing.T, checkType string) {
	t.Helper()
	for _, tc := range []struct {
		name     string
		window   map[string]any
		field    string
		wantWarn bool
	}{
		{"ten consecutive cycles", map[string]any{"cycles": 10}, "for", true},
		{"a duration window", map[string]any{"duration": "5m"}, "for", true},
		{"a within window", map[string]any{"cycles": 10, "min_matches": 2}, "within", true},
		// A within window counts matches, not consecutive cycles: one match
		// (the default min_matches) is met by a single increment.
		{"a within window met by one match", map[string]any{"cycles": 10}, "within", false},
		{"a within duration met by one match", map[string]any{"duration": "10m", "min_matches": 1}, "within", false},
		// One cycle is the built-in default: it fires on the first kill, so it is
		// redundant rather than broken.
		{"one cycle", map[string]any{"cycles": 1}, "for", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := map[string]any{"check": map[string]any{"type": checkType}}
			entry[tc.field] = tc.window
			name := "watch-" + checkType
			watches, warns := BuildWatches(cfgWithWatches(map[string]any{name: entry}),
				Deps{DefaultTimeout: time.Second}, 30*time.Second)

			warned := false
			for _, w := range warns {
				if strings.Contains(w, name) && strings.Contains(w, "can never be satisfied") {
					warned = true
				}
			}
			if warned != tc.wantWarn {
				t.Errorf("warned=%v, want %v; warnings=%v", warned, tc.wantWarn, warns)
			}
			// The watch is still built either way: a warning must not silently drop
			// monitoring, only tell the operator the window is unsatisfiable.
			if len(watches) != 1 {
				t.Errorf("built %d watches, want the watch to still run", len(watches))
			}
		})
	}
}

// TestBuildWatchesWarnsCountDeltaBeyondItsOwnWindow extends the guard past oom. A count
// delta is measured over the check's own `within` span, so its condition holds for that
// many cycles — the guard must compare the rule window against that span rather than
// assume one cycle, or it would both miss real holes and invent false ones.
func TestBuildWatchesWarnsCountDeltaBeyondItsOwnWindow(t *testing.T) {
	// interval 30s and within 2m: the condition can hold for 4 cycles.
	for _, tc := range []struct {
		name     string
		check    map[string]any
		window   map[string]any
		wantWarn bool
	}{
		{
			name:     "window outlasts the delta span",
			check:    map[string]any{"type": "count", "path": "/tmp", "delta": map[string]any{"op": ">", "value": 0}, "within": "2m"},
			window:   map[string]any{"cycles": 10},
			wantWarn: true,
		},
		{
			name:     "window fits inside the delta span",
			check:    map[string]any{"type": "count", "path": "/tmp", "delta": map[string]any{"op": ">", "value": 0}, "within": "2m"},
			window:   map[string]any{"cycles": 3},
			wantWarn: false,
		},
		{
			// A level threshold describes a state that persists: no ceiling to exceed.
			name:     "level threshold is not delta-only",
			check:    map[string]any{"type": "count", "path": "/tmp", "count": map[string]any{"op": ">", "value": 100}},
			window:   map[string]any{"cycles": 10},
			wantWarn: false,
		},
		{
			// A log check counts lines appended within its own window, so it is
			// delta-only by nature: the same ceiling as a count delta.
			name:     "log window outlasts its span",
			check:    map[string]any{"type": "log", "path": "/var/log/x.log", "regex": "x", "count": map[string]any{"op": ">", "value": 0}, "within": "2m"},
			window:   map[string]any{"cycles": 10},
			wantWarn: true,
		},
		{
			name:     "log window fits inside its span",
			check:    map[string]any{"type": "log", "path": "/var/log/x.log", "regex": "x", "count": map[string]any{"op": ">", "value": 0}, "within": "2m"},
			window:   map[string]any{"cycles": 3},
			wantWarn: false,
		},
		{
			// A growth bound fails only while the rise stays inside its own within.
			name:     "protocol growth bound outlasted by the window",
			check:    map[string]any{"type": "redis", "max_increase": map[string]any{"evicted_keys": 0}, "within": "2m"},
			window:   map[string]any{"cycles": 10},
			wantWarn: true,
		},
		{
			name:     "command growth bound outlasted by the window",
			check:    map[string]any{"type": "command", "command": []any{"/usr/bin/vinylstat", "-1", "-j"}, "max_increase": map[string]any{`counters["MGT.child_panic"].value`: 0}, "within": "2m"},
			window:   map[string]any{"cycles": 10},
			wantWarn: true,
		},
		{
			name:     "size growth outlasted by the window",
			check:    map[string]any{"type": "size", "path": "/var/spool", "grow_by": "1G", "within": "2m"},
			window:   map[string]any{"cycles": 10},
			wantWarn: true,
		},
		{
			// An absolute limit next to the growth holds while the path stays over it.
			name:     "size with an absolute limit",
			check:    map[string]any{"type": "size", "path": "/var/spool", "grow_by": "1G", "within": "2m", "max": "20G"},
			window:   map[string]any{"cycles": 10},
			wantWarn: false,
		},
		{
			name:     "command growth bound fits inside its span",
			check:    map[string]any{"type": "command", "command": []any{"/usr/bin/vinylstat", "-1", "-j"}, "max_increase": map[string]any{`counters["MGT.child_panic"].value`: 0}, "within": "2m"},
			window:   map[string]any{"cycles": 3},
			wantWarn: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, warns := BuildWatches(cfgWithWatches(map[string]any{
				"watch-count": map[string]any{"check": tc.check, "for": tc.window},
			}), Deps{DefaultTimeout: time.Second}, 30*time.Second)

			warned := false
			for _, w := range warns {
				if strings.Contains(w, "can never be satisfied") {
					warned = true
				}
			}
			if warned != tc.wantWarn {
				t.Errorf("warned=%v, want %v; warnings=%v", warned, tc.wantWarn, warns)
			}
		})
	}
}

// TestBuildWatchesDoesNotWarnRateDeltaBehindWindow keeps the guard narrow: swap io and
// net errors are rates that stay true while the pressure lasts, so a window is
// meaningful for them and must not be flagged.
func TestBuildWatchesDoesNotWarnRateDeltaBehindWindow(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"watch-swap": map[string]any{
			"check": map[string]any{"type": "swap"},
			"metrics": map[string]any{
				"io": map[string]any{
					"delta": map[string]any{"op": ">", "value": 1000},
					"for":   map[string]any{"cycles": 10},
				},
			},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second}, 30*time.Second)
	if len(watches) != 1 || len(warns) != 0 {
		t.Errorf("built %d watches with warnings %v, want the rate-shaped delta accepted as it is", len(watches), warns)
	}
}

// A metric that fires on a change is true for one cycle, and its window lives in
// the metric block, so the warning must come from there and name the metric. The
// same metric compared with an expected value holds for as long as it differs.
func TestBuildWatchesWarnsMetricChangeBehindWindow(t *testing.T) {
	hook := map[string]any{"hook": map[string]any{"command": []any{"/x"}}}
	metric := func(fields map[string]any) map[string]any {
		block := map[string]any{"for": map[string]any{"cycles": 3}, "then": hook}
		maps.Copy(block, fields)
		return block
	}
	_, warns := BuildWatches(cfgWithWatches(map[string]any{
		"link": map[string]any{
			"check": map[string]any{"type": "net", "interface": "eth0"},
			"metrics": map[string]any{
				"state":   metric(map[string]any{"on": "change"}),
				"speed":   metric(map[string]any{"on": "change"}),
				"address": metric(map[string]any{"expect": "absent"}),
			},
		},
		"ping": map[string]any{
			"check": map[string]any{"type": "icmp", "host": "192.0.2.1"},
			"metrics": map[string]any{
				"latency": metric(map[string]any{"change": map[string]any{"delta": 20}}),
				"state":   metric(map[string]any{"expect": "down"}),
			},
		},
	}), Deps{DefaultTimeout: time.Second}, 30*time.Second)
	var got []string
	for _, w := range warns {
		if subject, _, ok := strings.Cut(w, ": the "); ok && strings.Contains(w, "can never be satisfied") {
			got = append(got, subject)
		}
	}
	slices.Sort(got)
	want := []string{"watch link.metrics.speed", "watch link.metrics.state", "watch ping.metrics.latency"}
	if !slices.Equal(got, want) {
		t.Errorf("warned about %v, want %v; warnings=%v", got, want, warns)
	}
}

func TestBuildWatchMakeStepRequiresAPositiveCooldown(t *testing.T) {
	// Belt and braces with the validator: ParsePolicy yields a zero Policy for a
	// tree with no `policy:`, and a zero Policy allows an action every cycle.
	clockCheck := map[string]any{
		"type": "clock", "source": "chrony", "max_offset": "5s",
	}
	cases := []struct {
		name  string
		entry map[string]any
		want  string
	}{
		{
			name: "no policy at all",
			entry: map[string]any{
				"check": clockCheck,
				"then":  map[string]any{"makestep": map[string]any{}},
			},
			want: "requires a positive policy.cooldown",
		},
		{
			name: "zero cooldown",
			entry: map[string]any{
				"check":  clockCheck,
				"policy": map[string]any{"cooldown": "0s"},
				"then":   map[string]any{"makestep": map[string]any{}},
			},
			want: "requires a positive policy.cooldown",
		},
		{
			name: "not a clock watch",
			entry: map[string]any{
				"check": map[string]any{"type": "http", "url": "http://example.test"},
				"then":  map[string]any{"makestep": map[string]any{}},
			},
			want: "only valid on a clock watch",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cfgWithWatches(map[string]any{"clock-step": tc.entry})
			watches, warns := BuildWatches(cfg, Deps{DefaultTimeout: time.Second}, 30*time.Second)
			if len(watches) != 0 {
				t.Fatalf("watch must not build: %d built", len(watches))
			}
			if len(warns) == 0 || !strings.Contains(warns[0], tc.want) {
				t.Fatalf("warns = %v, want %q", warns, tc.want)
			}
		})
	}
}

func TestBuildWatchMakeStepWiresTheStepper(t *testing.T) {
	var called []string
	cfg := cfgWithWatches(map[string]any{
		"clock-step": map[string]any{
			"check":  map[string]any{"type": "clock", "source": "chrony", "max_offset": "5s"},
			"policy": map[string]any{"cooldown": "30m"},
			"then":   map[string]any{"makestep": map[string]any{}},
		},
	})
	watches, warns := BuildWatches(cfg, Deps{
		DefaultTimeout: time.Second,
		ClockStepper: func(_ context.Context, socket string) error {
			called = append(called, socket)
			return nil
		},
	}, 30*time.Second)
	if len(warns) != 0 || len(watches) != 1 {
		t.Fatalf("watch should build: warns=%v", warns)
	}
	w := watches[0]
	if w.MakeStep == nil || w.Stepper == nil {
		t.Fatal("makestep action and stepper must both be wired")
	}
	if w.MakeStep.Socket != "/run/chrony/chronyd.sock" {
		t.Fatalf("socket = %q, want chronyd's default command socket", w.MakeStep.Socket)
	}
	if w.Policy.Cooldown != 30*time.Minute {
		t.Fatalf("cooldown = %v, want 30m", w.Policy.Cooldown)
	}
	if err := w.Stepper(context.Background(), w.MakeStep.Socket); err != nil {
		t.Fatalf("injected stepper: %v", err)
	}
	if len(called) != 1 {
		t.Fatalf("Deps.ClockStepper must be used verbatim, calls = %v", called)
	}
}

// A hook without its own timeout inherits engine.default_timeout (or the
// built-in check timeout), so no hook command can run unbounded.
func TestResolveWatchActionsBoundsHookTimeout(t *testing.T) {
	hookEntry := func(key string, timeout any) map[string]any {
		hook := map[string]any{config.WatchHookKeyCommand: []any{"/usr/local/bin/hook"}}
		if timeout != nil {
			hook[config.WatchHookKeyTimeout] = timeout
		}
		return map[string]any{config.WatchKeyThen: map[string]any{key: hook}}
	}
	for _, tc := range []struct {
		name          string
		key           string
		timeout       any
		engineDefault time.Duration
		want          time.Duration
	}{
		{name: "hook inherits engine default", key: config.WatchThenKeyHook, engineDefault: 45 * time.Second, want: 45 * time.Second},
		{name: "explicit hook timeout wins", key: config.WatchThenKeyHook, timeout: "5s", engineDefault: 45 * time.Second, want: 5 * time.Second},
		{name: "hook without engine default", key: config.WatchThenKeyHook, want: DefaultEngineCheckTimeout},
		{name: "recover hook inherits engine default", key: config.WatchThenKeyRecoverHook, engineDefault: 45 * time.Second, want: 45 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actions, err := resolveWatchActions(hookEntry(tc.key, tc.timeout), Deps{DefaultTimeout: tc.engineDefault},
				watchActionOptions{parseRecoverHook: true, emptyMessage: "empty"})
			if err != nil {
				t.Fatal(err)
			}
			got := actions.hook
			if tc.key == config.WatchThenKeyRecoverHook {
				got = actions.recoverHook
			}
			if got.Timeout != tc.want {
				t.Fatalf("timeout = %v, want %v", got.Timeout, tc.want)
			}
		})
	}
}
