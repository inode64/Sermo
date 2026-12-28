package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/notify"
	"sermo/internal/servicemgr"
)

func monitorTestDeps() Deps {
	return Deps{
		Notifiers:   map[string]notify.Notifier{"ops": &fakeNotifier{name: "ops"}},
		ExecxRunner: &execxtest.Runner{},
		Now:         time.Now,
		Emit:        func(Event) {},
	}
}

func TestVersionMonitorAdvancesSettling(t *testing.T) {
	ready := NewReadiness(string(servicemgr.BackendSystemd))
	settling := NewSettling(ready)
	settling.Reset([]string{SettlingWatchKey("apache:version")})
	ready.ExpectFirstCycles(1)

	tree := map[string]any{
		"commands": map[string]any{"version": map[string]any{"command": []any{"/bin/true"}}},
		"version":  map[string]any{"on_change": map[string]any{"notify": []any{"ops"}}},
	}
	deps := monitorTestDeps()
	deps.Settling = settling

	w, warn := versionMonitor("apache", tree, deps, time.Minute)
	if warn != "" || w == nil {
		t.Fatalf("warn=%q w=%v", warn, w)
	}
	w.RunCycle(context.Background())
	if !settling.Observed(SettlingWatchKey("apache:version")) {
		t.Fatal("version monitor must complete startup observation")
	}
	if !ready.Report(context.Background()).Ready {
		t.Fatal("version monitor must advance daemon readiness")
	}
}

func TestVersionMonitor(t *testing.T) {
	tree := map[string]any{
		"commands": map[string]any{"version": map[string]any{"command": []any{"apachectl", "-v"}}},
		"version":  map[string]any{"on_change": map[string]any{"notify": []any{"ops"}}},
	}
	w, warn := versionMonitor("apache", tree, monitorTestDeps(), time.Minute)
	if warn != "" || w == nil {
		t.Fatalf("warn=%q w=%v", warn, w)
	}
	if w.Name != "apache:version" || w.CheckType != "command" {
		t.Errorf("watch = %+v", w)
	}
	if len(w.Notifiers) != 1 {
		t.Errorf("notifiers = %v (want ops)", w.Notifiers)
	}

	// version.on_change but no version command in the service -> warning.
	noCmd := map[string]any{"version": map[string]any{"on_change": map[string]any{}}}
	if _, warn := versionMonitor("x", noCmd, monitorTestDeps(), time.Minute); warn == "" {
		t.Error("a missing version command should warn")
	}

	// No version block -> no watch, no warning.
	if w, warn := versionMonitor("x", map[string]any{}, monitorTestDeps(), time.Minute); w != nil || warn != "" {
		t.Errorf("no version block should yield nil/no-warn, got %v/%q", w, warn)
	}
}

func TestVersionMonitorKeepsCheckingButSuppressesNotifyInPanic(t *testing.T) {
	store := newFakeStore()
	store.panicFound = true
	store.panicOn = true
	notifier := &fakeNotifier{name: "ops"}
	runner := execxtest.Outputs("app 1.0.0", "app 1.0.1")
	var events []Event
	deps := monitorTestDeps()
	deps.Notifiers["ops"] = notifier
	deps.ExecxRunner = runner
	deps.Panic = NewPanicGate(store)
	deps.Emit = func(event Event) { events = append(events, event) }
	tree := map[string]any{
		"commands": map[string]any{"version": map[string]any{"command": []any{"app", "--version"}}},
		"version":  map[string]any{"on_change": map[string]any{"notify": []any{"ops"}}},
	}

	w, warn := versionMonitor("app", tree, deps, time.Minute)
	if warn != "" || w == nil {
		t.Fatalf("version monitor warn=%q watch=%v", warn, w)
	}
	w.RunCycle(t.Context())
	w.RunCycle(t.Context())

	if len(runner.Calls()) != 2 {
		t.Fatalf("panic mode must keep version checks running, calls=%d", len(runner.Calls()))
	}
	if len(notifier.msgs) != 0 {
		t.Fatalf("panic mode must suppress version notifications, sent=%d", len(notifier.msgs))
	}
	if !hasEventKind(events, eventKindFiring) || !hasEventKind(events, eventKindPanicSuppressed) {
		t.Fatalf("panic mode must preserve firing visibility and report suppression, events=%v", events)
	}
}

// assertMonitorPreservesCommandUser builds a change monitor from tree via build
// and asserts the underlying command check ran as user postgres with wantArg.
func assertMonitorPreservesCommandUser(t *testing.T, tree map[string]any, build func(string, map[string]any, Deps, time.Duration) (*Watch, string), wantArg string) {
	t.Helper()
	runner := execxtest.Fixed(execx.Result{ExitCode: 0, Stdout: "ok\n"}, nil)
	deps := monitorTestDeps()
	deps.ExecxRunner = runner

	w, warn := build("postgres", tree, deps, time.Minute)
	if warn != "" || w == nil {
		t.Fatalf("warn=%q w=%v", warn, w)
	}
	if res := w.Check.Run(context.Background()); !res.OK {
		t.Fatalf("monitor check should pass: %s", res.Message)
	}
	// A recorded User proves the monitor went through RunUser, not Run.
	calls := runner.Calls()
	if len(calls) != 1 || calls[0].User != "postgres" || calls[0].Line() != "postgres "+wantArg {
		t.Fatalf("RunUser call = %+v", calls)
	}
}

func TestVersionMonitorPreservesCommandUser(t *testing.T) {
	assertMonitorPreservesCommandUser(t, map[string]any{
		"commands": map[string]any{"version": map[string]any{"command": []any{"postgres", "--version"}, "user": "postgres"}},
		"version":  map[string]any{"on_change": map[string]any{"notify": []any{"ops"}}},
	}, versionMonitor, "--version")
}

func TestVersionMonitorLevel(t *testing.T) {
	build := func(level any, outs ...string) *Watch {
		t.Helper()
		on := map[string]any{"notify": []any{"ops"}}
		if level != nil {
			on["level"] = level
		}
		tree := map[string]any{
			"commands": map[string]any{"version": map[string]any{"command": []any{"app", "--version"}}},
			"version":  map[string]any{"on_change": on},
		}
		deps := monitorTestDeps()
		deps.ExecxRunner = execxtest.Outputs(outs...)
		w, warn := versionMonitor("app", tree, deps, time.Minute)
		if warn != "" || w == nil {
			t.Fatalf("warn=%q w=%v", warn, w)
		}
		return w
	}

	// minor level: priming cycle, then a patch bump (ignored), then a minor bump
	// (fires).
	w := build("minor", "app 1.4.2", "app 1.4.7", "app 1.5.0")
	if r := w.Check.Run(context.Background()); !r.OK {
		t.Fatalf("priming cycle should be OK, got %+v", r)
	}
	if r := w.Check.Run(context.Background()); !r.OK {
		t.Fatalf("patch bump must not fire at minor level, got %+v", r)
	}
	if r := w.Check.Run(context.Background()); r.OK {
		t.Fatalf("minor bump must fire at minor level")
	}

	// default (no level) is patch: any a.b.c change fires.
	wd := build(nil, "app 1.4.2", "app 1.4.3")
	wd.Check.Run(context.Background())
	if r := wd.Check.Run(context.Background()); r.OK {
		t.Fatalf("patch bump must fire at default (patch) level")
	}

	// invalid level -> warning, no watch.
	bad := map[string]any{
		"commands": map[string]any{"version": map[string]any{"command": []any{"app", "--version"}}},
		"version":  map[string]any{"on_change": map[string]any{"level": "epoch"}},
	}
	if _, warn := versionMonitor("app", bad, monitorTestDeps(), time.Minute); warn == "" {
		t.Error("an invalid version.on_change.level should warn")
	}
}

func TestConfigMonitor(t *testing.T) {
	tree := map[string]any{
		"preflight": map[string]any{"config": map[string]any{"type": "command", "command": []any{"apachectl", "configtest"}}},
		"config":    map[string]any{"on_change": map[string]any{"notify": []any{"ops"}}, "path": []any{"/etc/apache2/apache2.conf"}},
	}
	w, warn := configMonitor("apache", tree, monitorTestDeps(), time.Minute)
	if warn != "" || w == nil {
		t.Fatalf("warn=%q w=%v", warn, w)
	}
	if w.Name != "apache:config" || w.CheckType != "config" {
		t.Errorf("watch = %+v", w)
	}
	if w.InPanic == nil {
		t.Fatal("config monitor must carry the daemon panic gate")
	}

	// config.on_change but neither preflight.config nor a path -> warning.
	bare := map[string]any{"config": map[string]any{"on_change": map[string]any{"notify": []any{"ops"}}}}
	if _, warn := configMonitor("x", bare, monitorTestDeps(), time.Minute); warn == "" {
		t.Error("config monitor with no command/path should warn")
	}

	// path-only (no config test command) is allowed.
	pathOnly := map[string]any{"config": map[string]any{"on_change": map[string]any{}, "path": []any{"/etc/x.conf"}}}
	if w, warn := configMonitor("x", pathOnly, monitorTestDeps(), time.Minute); warn != "" || w == nil {
		t.Errorf("path-only config monitor should build: %q", warn)
	}
}

func TestConfigMonitorPreservesCommandUser(t *testing.T) {
	configEntry := map[string]any{"type": "command", "command": []any{"postgres", "--check"}, "user": "postgres"}
	wantEntry := map[string]any{"type": "command", "command": []any{"postgres", "--check"}, "user": "postgres"}
	assertMonitorPreservesCommandUser(t, map[string]any{
		"preflight": map[string]any{"config": configEntry},
		"config":    map[string]any{"on_change": map[string]any{"notify": []any{"ops"}}},
	}, configMonitor, "--check")
	if !reflect.DeepEqual(configEntry, wantEntry) {
		t.Fatalf("config monitor mutated preflight.config: got %#v, want %#v", configEntry, wantEntry)
	}
}

// The monitor repeats the preflight's own test: the same optional file, expected
// exit and timeout decide whether the configuration is valid.
func TestConfigMonitorRunsTheTestAsThePreflightDoes(t *testing.T) {
	config := filepath.Join(t.TempDir(), "daemon.json")
	deps := monitorTestDeps()
	runner := execxtest.Queued(execx.Result{ExitCode: 3}, execx.Result{ExitCode: 1})
	deps.ExecxRunner = runner
	watch, warn := configMonitor("docker", map[string]any{
		"preflight": map[string]any{"config": map[string]any{
			"type": "command", "command": []any{"dockerd", "--validate"}, "if_exists": config, "expect_exit": 3, "timeout": "30s",
		}},
		"config": map[string]any{"on_change": map[string]any{}},
	}, deps, time.Minute)
	if warn != "" || watch == nil {
		t.Fatalf("watch = %v, %s", watch, warn)
	}
	if result := watch.Check.Run(t.Context()); !result.OK || len(runner.Calls()) != 0 {
		t.Fatalf("absent file = %+v after %d runs, want a pass without running the test", result, len(runner.Calls()))
	}
	if err := os.WriteFile(config, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if result := watch.Check.Run(t.Context()); !result.OK {
		t.Fatalf("expected exit = %+v, want valid", result)
	}
	if result := watch.Check.Run(t.Context()); result.OK || result.Unavailable {
		t.Fatalf("unexpected exit = %+v, want invalid", result)
	}
}

func TestServiceChangeMonitorsInheritDryRun(t *testing.T) {
	tree := map[string]any{
		"dry_run":  true,
		"commands": map[string]any{"version": map[string]any{"command": []any{"app", "--version"}}},
		"version":  map[string]any{"on_change": map[string]any{"notify": []any{"ops"}}},
		"preflight": map[string]any{
			"config": map[string]any{"type": "command", "command": []any{"app", "--check"}},
		},
		"config": map[string]any{"on_change": map[string]any{"notify": []any{"ops"}}},
	}

	versionWatch, warn := versionMonitor("app", tree, monitorTestDeps(), time.Minute)
	if warn != "" || versionWatch == nil {
		t.Fatalf("version monitor warn=%q watch=%v", warn, versionWatch)
	}
	if !versionWatch.DryRun {
		t.Fatal("version monitor should inherit service dry_run")
	}

	configWatch, warn := configMonitor("app", tree, monitorTestDeps(), time.Minute)
	if warn != "" || configWatch == nil {
		t.Fatalf("config monitor warn=%q watch=%v", warn, configWatch)
	}
	if !configWatch.DryRun {
		t.Fatal("config monitor should inherit service dry_run")
	}
}

// TestServiceMonitorWatchesSkipDisabledServices: top-level `enabled: false`
// disables the service entirely, including its version/config monitors.
func TestServiceMonitorWatchesSkipDisabledServices(t *testing.T) {
	service := func(name string, enabled bool) *config.Document {
		return &config.Document{Name: name, Kind: config.CategoryService, Body: map[string]any{
			"service":  name,
			"enabled":  enabled,
			"commands": map[string]any{"version": map[string]any{"command": []any{"/bin/true"}}},
			"version":  map[string]any{"on_change": map[string]any{"notify": []any{"ops"}}},
		}}
	}
	cfg := &config.Config{
		ServiceNames: []string{"api", "web"},
		Services:     map[string]*config.Document{"api": service("api", true), "web": service("web", false)},
	}

	watches, warnings := serviceMonitorWatches(cfg, monitorTestDeps())
	names := make([]string, 0, len(watches))
	for _, w := range watches {
		names = append(names, w.Name)
	}
	if !reflect.DeepEqual(names, []string{"api:version"}) || len(warnings) != 0 {
		t.Fatalf("service monitors = %v warnings = %v, want only api:version", names, warnings)
	}
}

func TestConfigMonitorUsesNativeValidator(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.xml")
	if err := os.WriteFile(path, []byte("<Server>"), 0o600); err != nil {
		t.Fatal(err)
	}
	tree := map[string]any{
		"preflight": map[string]any{"config": map[string]any{"type": "config", "format": "xml", "path": path}},
		"config":    map[string]any{"on_change": map[string]any{}},
	}
	watch, warn := configMonitor("app", tree, monitorTestDeps(), time.Minute)
	if warn != "" || watch == nil {
		t.Fatalf("%v, %s", watch, warn)
	}
	if result := watch.Check.Run(t.Context()); result.OK || result.Unavailable {
		t.Fatalf("invalid XML: %+v", result)
	}
	if err := os.WriteFile(path, []byte("<Server/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if result := watch.Check.Run(t.Context()); !result.OK {
		t.Fatalf("valid XML: %+v", result)
	}
}
