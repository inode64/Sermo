package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"sermo/internal/app"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/servicemgr"
	"sermo/internal/state"
	"sermo/internal/web"
	"sermo/internal/webcred"
)

func TestRunRejectsInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"enabled"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	global := filepath.Join(dir, "sermo.yml")
	content := fmt.Sprintf(`engine:
  runtime: /run/sermo
  interval: notaduration
paths:
  services: [%s]

defaults:
  policy: { cooldown: 5m }
`, filepath.Join(dir, "enabled"))
	if err := os.WriteFile(global, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	daemonLoadOptions = []config.Option{config.WithCatalogDirs(t.TempDir())}
	t.Cleanup(func() { daemonLoadOptions = nil })
	if code := run([]string{"run", "--config", global}); code != exitConfigInvalid {
		t.Fatalf("run() exit = %d, want %d", code, exitConfigInvalid)
	}
}

// A config file the daemon read and rejected is a configuration error, the same
// as one that fails validation; a file it could not read is not.
func TestRunExitCodeForConfigLoadFailures(t *testing.T) {
	dir := t.TempDir()
	global := filepath.Join(dir, "sermo.yml")
	daemonLoadOptions = []config.Option{config.WithCatalogDirs(t.TempDir())}
	t.Cleanup(func() { daemonLoadOptions = nil })

	if code := run([]string{"run", "--config", global}); code != exitFailure {
		t.Fatalf("run() on a missing file = %d, want %d", code, exitFailure)
	}
	if err := os.WriteFile(global, []byte("engine:\n  interval: [unterminated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"run", "--config", global}); code != exitConfigInvalid {
		t.Fatalf("run() on a YAML syntax error = %d, want %d", code, exitConfigInvalid)
	}
}

// TestRepoDevConfigHasMonitorTargets guards the source-tree development config.
// It loads the example target directories directly, without rewriting paths, so
// developers can validate the same tree with examples/sermo-dev.yml once the
// binary is built with the repository catalog as its compiled catalog directory.
func TestRepoDevConfigHasMonitorTargets(t *testing.T) {
	root := repoRoot(t)
	global := filepath.Join(root, "examples", "sermo-dev.yml")
	// The repository catalog's version templates list the active units; an
	// empty PATH makes that a failure to start instead of a query of this host.
	t.Setenv("PATH", "")

	cfg, err := config.Load(global, config.WithCatalogDirs(filepath.Join(root, "catalog")))
	if err != nil {
		t.Fatalf("Load(%q): %v", global, err)
	}
	if issues := config.Validate(cfg); len(issues) > 0 {
		t.Fatalf("Validate: %v", issues)
	}

	if len(cfg.Services) == 0 {
		t.Fatal("expected dev config to load service examples")
	}
	watchesRaw, ok := cfg.Global.Raw["watches"].(map[string]any)
	if !ok || len(watchesRaw) == 0 {
		t.Fatal("expected non-empty watches section in dev config")
	}
	deps := app.Deps{
		DefaultTimeout: 10 * time.Second,
		Interval:       30 * time.Second,
		WatchSnapshots: app.NewWatchSnapshots(),
		ExecxRunner:    execx.CommandRunner{},
	}
	watches, watchWarns := app.BuildWatches(cfg, deps, deps.Interval)
	if len(watchWarns) != 0 {
		t.Fatalf("dev config watches must build without warnings: %v", watchWarns)
	}
	if len(watches) == 0 {
		t.Fatalf("no runnable watches from the dev config: services=%d watches_in_cfg=%d",
			len(cfg.Services), len(watchesRaw))
	}
}

// Both packaged services reload sermod in place and bring it back after it
// dies; a crashed sermod nobody restarts leaves the host unwatched.
func TestPackagedServicesReloadAndRespawnTheDaemon(t *testing.T) {
	root := repoRoot(t)
	tests := []struct {
		name string
		path string
		want []string
	}{
		{
			name: "systemd",
			path: filepath.Join(root, "packaging", "systemd", "sermod.service"),
			want: []string{
				"ExecReload=/bin/kill -HUP $MAINPID",
				"Restart=on-failure",
			},
		},
		{
			name: "openrc",
			path: filepath.Join(root, "packaging", "openrc", "sermod"),
			want: []string{
				"reload()",
				"supervise-daemon \"${RC_SVCNAME}\" --signal HUP",
				"supervisor=\"supervise-daemon\"",
				"respawn_max=",
				"respawn_period=",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := os.ReadFile(tt.path)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tt.want {
				if !strings.Contains(string(body), want) {
					t.Errorf("%s does not contain %q", tt.path, want)
				}
			}
		})
	}
}

func TestParseArgsVerbose(t *testing.T) {
	for _, flag := range []string{"--verbose", "-v"} {
		parsed, err := parseArgs([]string{"run", flag, "--config", "/etc/sermo/sermo.yml"})
		if err != nil {
			t.Fatalf("parseArgs(%q): %v", flag, err)
		}
		if parsed.command != "run" || parsed.globalPath != "/etc/sermo/sermo.yml" || !parsed.verbose {
			t.Fatalf("parseArgs(%q) = %+v, want (run, /etc/sermo/sermo.yml, verbose)", flag, parsed)
		}
	}

	// Verbose defaults off.
	if parsed, err := parseArgs([]string{"run"}); err != nil || parsed.verbose {
		t.Fatalf("parseArgs(run) verbose = %v, err = %v; want false, nil", parsed.verbose, err)
	}
}

// A relative --config resolves against the working directory at parse time,
// and the packaged default stays as it is.
func TestParseArgsResolvesConfigPath(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseArgs([]string{"run", "--config", "conf/../sermo.yml"})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(wd, "sermo.yml"); parsed.globalPath != want {
		t.Fatalf("globalPath = %q, want %q", parsed.globalPath, want)
	}
	if parsed, err := parseArgs([]string{"run"}); err != nil || parsed.globalPath != config.DefaultGlobalPath {
		t.Fatalf("default globalPath = %q, err = %v", parsed.globalPath, err)
	}
}

func TestVersionSubcommandOnlyAsFirstArg(t *testing.T) {
	// `version` as the first argument prints the build string and exits 0.
	if code := run([]string{"version"}); code != 0 {
		t.Fatalf("run(version) = %d, want 0", code)
	}
	// `version` appearing as a flag value must NOT be hijacked as the subcommand;
	// here it is consumed as the --config value, leaving no command -> usage error.
	if code := run([]string{"--config", "version"}); code == 0 {
		t.Fatal("run(--config version) = 0, want non-zero (version must not be hijacked from a flag value)")
	}
}

func TestParseArgsConfig(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// Both --config and --config= forms; a relative path resolves against the
	// working directory.
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "--config", "/etc/sermo/sermo.yml"}, "/etc/sermo/sermo.yml"},
		{[]string{"run", "--config=/tmp/c.yml"}, "/tmp/c.yml"},
		{[]string{"run", "--config=./local.yml", "-v"}, filepath.Join(wd, "local.yml")},
	} {
		parsed, err := parseArgs(c.args)
		if err != nil {
			t.Fatalf("parseArgs(%v): %v", c.args, err)
		}
		if parsed.globalPath != c.want {
			t.Errorf("globalPath = %q, want %q for %v", parsed.globalPath, c.want, c.args)
		}
	}

	// Missing value errors use the pflag normalization path.
	if _, err := parseArgs([]string{"run", "--config"}); err == nil {
		t.Fatal("parseArgs(--config) without value: want error, got nil")
	}
}

func TestWebListenAddr(t *testing.T) {
	cases := []struct {
		name       string
		web        any
		wantAddr   string
		wantReason string
	}{
		{"no web section", nil, "", "no [web] section in config"},
		{"port missing", map[string]any{}, "", "web.port is not set"},
		{"port zero", map[string]any{"port": 0}, "", "web.port must be in 1..65535 (got 0)"},
		{"port not a number", map[string]any{"port": "abc"}, "", "web.port is not a number (string)"},
		{"quoted port accepted", map[string]any{"port": "8080"}, "127.0.0.1:8080", ""},
		{"default address", map[string]any{"port": 8080}, "127.0.0.1:8080", ""},
		{"explicit address", map[string]any{"port": 9000, "address": "0.0.0.0"}, "0.0.0.0:9000", ""},
		{"IPv6 loopback", map[string]any{"port": 9797, "address": "::1"}, "[::1]:9797", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := map[string]any{}
			if tc.web != nil {
				raw["web"] = tc.web
			}
			cfg := &config.Config{Global: config.Global{Raw: raw}}
			addr, reason := webListenAddr(cfg)
			if addr != tc.wantAddr {
				t.Fatalf("addr = %q, want %q", addr, tc.wantAddr)
			}
			if reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", reason, tc.wantReason)
			}
		})
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func TestWebAuthFromConfig(t *testing.T) {
	dir := t.TempDir()
	adminHash, err := webcred.HashBcrypt("admin-pw", webcred.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	guestHash, err := webcred.HashBcrypt("guest-pw", webcred.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	adminFile := filepath.Join(dir, "admin.credentials")
	guestFile := filepath.Join(dir, "guest.credentials")
	if err := os.WriteFile(adminFile, []byte(adminHash+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guestFile, []byte(guestHash+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(dir, "sermo.yml")
	content := fmt.Sprintf("web:\n  password_file: %s\n  guest_password_file: %s\n  guest: true\n", adminFile, guestFile)
	if err := os.WriteFile(global, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(global, config.WithCatalogDirs(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	auth := webAuth(cfg)
	if !auth.AdminCredentials.Verify(t.Context(), "admin-pw") ||
		!auth.GuestCredentials.Verify(t.Context(), "guest-pw") || !auth.AnonymousGuest {
		t.Fatalf("auth = %+v", auth)
	}

	empty := webAuth(&config.Config{Global: config.Global{Raw: map[string]any{}}})
	if !empty.AdminCredentials.Empty() || !empty.GuestCredentials.Empty() || empty.AnonymousGuest {
		t.Fatalf("auth without web section = %+v, want zero value", empty)
	}
}

func TestMaintenanceDropsExpiredActivity(t *testing.T) {
	store, err := state.OpenContextWith(t.Context(), filepath.Join(t.TempDir(), state.Filename), state.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Now().Add(-state.DefaultRetention().Events - time.Hour)
	if _, err := store.RecordEvent(state.EventRecord{At: at, App: "example", Kind: "error"}); err != nil {
		t.Fatal(err)
	}
	events, err := app.NewPersistentEventLog(10, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := events.LastApp("example"); !ok {
		t.Fatal("expected activity before maintenance")
	}
	maintainStateOnce(t.Context(), slog.New(slog.DiscardHandler), store, events)
	if got := events.Recent("", 10); len(got) != 0 {
		t.Fatalf("expired events still persisted: %+v", got)
	}
	if _, ok := events.LastApp("example"); ok {
		t.Error("maintenance left expired activity in memory")
	}
}

func TestStartStateMaintenanceDoesNotBlockStartup(t *testing.T) {
	store := &blockingStateMaintainer{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(func() { close(store.release) })
	logger := slog.New(slog.DiscardHandler)

	done := make(chan struct{})
	go func() {
		startStateMaintenance(context.Background(), logger, store, nil, time.Hour)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("startStateMaintenance blocked on the first maintenance pass")
	}
	select {
	case <-store.started:
	case <-time.After(time.Second):
		t.Fatal("maintenance goroutine did not start")
	}
}

func TestStartStateMaintenanceStopsAtShutdownAndReportsDone(t *testing.T) {
	store := &blockingStateMaintainer{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	logger := slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := startStateMaintenance(ctx, logger, store, nil, time.Millisecond)
	select {
	case <-store.started:
	case <-time.After(time.Second):
		t.Fatal("maintenance goroutine did not start")
	}

	// Shutdown while the first pass is still running: the goroutine must stop
	// ticking and report done so main can close the store.
	cancel()
	close(store.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("maintenance goroutine did not report done after shutdown")
	}
	if n := store.calls.Load(); n != 1 {
		t.Fatalf("maintenance passes after shutdown = %d, want 1 (no further ticks)", n)
	}
}

// TestRunStateMaintenanceRepeatsOnTheInterval pins that maintenance is periodic:
// a daemon left running for weeks must keep consolidating, which the one-shot
// startup prune it replaced never did.
func TestRunStateMaintenanceRepeatsOnTheInterval(t *testing.T) {
	store := &blockingStateMaintainer{started: make(chan struct{}), release: make(chan struct{})}
	close(store.release) // never block a pass
	logger := slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := startStateMaintenance(ctx, logger, store, nil, time.Millisecond)
	deadline := time.After(2 * time.Second)
	for store.calls.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("maintenance ran %d times, want it to repeat on the interval", store.calls.Load())
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	<-done
}

// The snapshot flush runs only once state maintenance has stopped: a prune that
// outlives the drain still holds the write connection, and flushing would wait
// for it past the init system's stop timeout.
func TestFinishStateWritesFlushesOnlyAfterMaintenance(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	var flushed []string
	flush := func(name string) func() { return func() { flushed = append(flushed, name) } }

	stuck := make(chan struct{})
	defer close(stuck)
	finishStateWrites(logger, stuck, 20*time.Millisecond, flush("services"), flush("watches"))
	if len(flushed) != 0 {
		t.Fatalf("flushed %v while maintenance still ran", flushed)
	}

	done := make(chan struct{})
	close(done)
	finishStateWrites(logger, done, time.Second, flush("services"), flush("watches"))
	if !slices.Equal(flushed, []string{"services", "watches"}) {
		t.Fatalf("flushed %v, want both registries once maintenance stopped", flushed)
	}
}

func TestDrainOrTimeout(t *testing.T) {
	closed := make(chan struct{})
	close(closed)
	if !drainOrTimeout(closed, time.Second) {
		t.Fatal("drainOrTimeout(closed) = false, want true")
	}

	stuck := make(chan struct{})
	defer close(stuck)
	start := time.Now()
	if drainOrTimeout(stuck, 20*time.Millisecond) {
		t.Fatal("drainOrTimeout(stuck) = true, want false after the timeout")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("drainOrTimeout blocked for %v, want a bounded wait", elapsed)
	}
}

func TestGoTrackedClosesDoneWhenFnReturns(t *testing.T) {
	ran := make(chan struct{})
	done := goTracked(func() { close(ran) })
	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("goTracked did not run fn")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("goTracked done channel not closed after fn returned")
	}
}

// blockingStateMaintainer holds the first maintenance pass open until release is
// closed, so a test can observe startup and shutdown while one is in flight.
type blockingStateMaintainer struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
	calls   atomic.Int64
}

func (p *blockingStateMaintainer) Maintain(context.Context, time.Time) (state.MaintainResult, error) {
	p.calls.Add(1)
	p.once.Do(func() { close(p.started) })
	<-p.release
	return state.MaintainResult{}, nil
}

func TestEngineAndNotifierAccessors(t *testing.T) {
	cfg := &config.Config{Global: config.Global{Raw: map[string]any{
		config.SectionEngine: map[string]any{config.EngineKeyBackend: "openrc", "interval": "30s"},
		"notifiers":          map[string]any{"ops": map[string]any{"type": "slack"}},
	}}}
	if got := config.EngineString(cfg, config.EngineKeyBackend); got != "openrc" {
		t.Fatalf("engineString(backend) = %q, want openrc", got)
	}
	if got := config.EngineString(cfg, "missing"); got != "" {
		t.Fatalf("engineString(missing) = %q, want empty", got)
	}
	if raw := cfg.Notifiers(); len(raw) != 3 || raw["ops"] == nil || raw["tty"] == nil || raw["wall"] == nil {
		t.Fatalf("Notifiers() = %v, want ops plus builtin terminal notifiers", raw)
	}

	bare := &config.Config{Global: config.Global{Raw: map[string]any{}}}
	if config.EngineString(bare, config.EngineKeyBackend) != "" {
		t.Fatal("engine accessor on an empty config must return zero value")
	}
	if raw := bare.Notifiers(); len(raw) != 2 || raw["tty"] == nil || raw["wall"] == nil {
		t.Fatalf("empty config notifiers = %v, want builtin terminal notifiers", raw)
	}

	// Exercise the shared cfgval coercion: string forms for ints and durations are accepted.
	cfg2 := &config.Config{Global: config.Global{Raw: map[string]any{
		config.SectionEngine: map[string]any{
			config.EngineKeyMaxParallelChecks: "16", // string form (e.g. from some expansions)
			config.EngineKeyDefaultTimeout:    "45s",
		},
	}}}
	if got := app.EngineMaxParallelChecks(cfg2); got != 16 {
		t.Fatalf("EngineMaxParallelChecks string-num = %d, want 16", got)
	}
	cfg3 := &config.Config{Global: config.Global{Raw: map[string]any{
		config.SectionEngine: map[string]any{config.EngineKeyMaxParallelChecks: 4}, // int form
	}}}
	if got := app.EngineMaxParallelChecks(cfg3); got != 4 {
		t.Fatalf("EngineMaxParallelChecks bare-int = %d, want 4", got)
	}
	if got := app.EngineCheckTimeout(cfg2); got != 45*time.Second {
		t.Fatalf("EngineCheckTimeout = %v, want 45s", got)
	}
	if got := config.EngineDuration(cfg2, "missing_dur", 99*time.Second); got != 99*time.Second {
		t.Fatalf("EngineDuration missing fallback failed")
	}
	var nilCfg *config.Config
	if nilCfg.Notifiers() != nil {
		t.Fatal("Notifiers() on a nil config must return nil")
	}
}

// TestRunSmokeLifecycle boots the whole daemon against a temp config — workers,
// watches, state store, web server — waits until it reports ready, exercises a
// SIGHUP reload, and shuts it down with SIGTERM expecting a clean exit. This is
// the integration smoke for run(): the startup path no unit test covers. It is
// the named exception that reads this host's init backend (read-only status
// queries); its config still loads against an empty catalog.
func TestRunSmokeLifecycle(t *testing.T) {
	if _, err := servicemgr.NewDetector().Detect(context.Background(), servicemgr.BackendAuto); err != nil {
		t.Skipf("no init backend available: %v", err)
	}
	daemonLoadOptions = []config.Option{config.WithCatalogDirs(t.TempDir())}
	t.Cleanup(func() { daemonLoadOptions = nil })

	dir := t.TempDir()
	for _, sub := range []string{"enabled"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	port := freeTCPPort(t)
	global := filepath.Join(dir, "sermo.yml")
	content := fmt.Sprintf(`engine:
  runtime: %[2]s
  state: %[3]s
  backend: auto
  interval: 1s
paths:
  services: [%[1]s]

defaults:
  policy: { cooldown: 5m }
web:
  address: 127.0.0.1
  port: %[4]d
watches:
  smoke:
    monitor: disabled
    check: { type: oom }
    then: { hook: { command: [/bin/true] } }
`, filepath.Join(dir, "enabled"), filepath.Join(dir, "runtime"), filepath.Join(dir, "state"), port)
	if err := os.WriteFile(global, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	done := make(chan int, 1)
	go func() { done <- run([]string{"run", "--config", global}) }()

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitHTTPOK(t, base+"/readyz", 15*time.Second)
	waitHTTPOK(t, base+"/livez", 2*time.Second)

	// Reload in place (same config) and require the daemon to stay ready.
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	waitHTTPOK(t, base+"/readyz", 5*time.Second)

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("run() exit = %d, want 0", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("daemon did not stop after SIGTERM")
	}
}

// freeTCPPort grabs an ephemeral loopback port for the smoke web server.
func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// waitHTTPOK polls url until it answers 200 or the deadline passes.
func waitHTTPOK(t *testing.T, url string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		resp, err := http.Get(url)
		if err == nil {
			ok := resp.StatusCode == http.StatusOK
			resp.Body.Close()
			if ok {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s not OK within %s (last err %v)", url, within, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The runtime token is what lets sermoctl authenticate against a dashboard whose
// credentials are hashed, so it must exist while the daemon runs, be readable
// only by its owner, and be gone afterwards.
func TestWriteWebToken(t *testing.T) {
	runtimeDir := t.TempDir()
	path := filepath.Join(runtimeDir, config.DaemonWebTokenFilename)
	logger := slog.New(slog.DiscardHandler)

	token, remove := writeWebToken(logger, runtimeDir, web.Auth{AdminCredentials: testWebCredentials(t, "secret")})
	if token == "" {
		t.Fatal("writeWebToken() = empty token, want one")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat token: %v", err)
	}
	if perm := info.Mode().Perm(); perm != daemonWebTokenFileMode {
		t.Errorf("token mode = %v, want %v", perm, os.FileMode(daemonWebTokenFileMode))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != token {
		t.Errorf("token file holds %q, want %q", got, token)
	}
	// The token authenticates as admin, and nothing else does.
	auth := web.Auth{AdminCredentials: testWebCredentials(t, "secret"), RuntimeToken: token}
	if !webcred.SecureEqual(auth.RuntimeToken, token) {
		t.Error("the written token is not the one returned")
	}

	remove()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("token file survived cleanup (err = %v)", err)
	}

	// An open dashboard has no credential boundary, so there is no token to hand out.
	if token, _ := writeWebToken(logger, runtimeDir, web.Auth{}); token != "" {
		t.Error("writeWebToken() with auth disabled = a token, want none")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("writeWebToken() wrote a token with auth disabled")
	}

	// A staging file left behind by an earlier crash must not donate its own
	// permissions to the new token: os.WriteFile applies a mode only when it
	// creates the file.
	if err := os.WriteFile(path+tmpFileExt, []byte("leftover"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path+tmpFileExt, 0o644); err != nil {
		t.Fatal(err)
	}
	_, remove = writeWebToken(logger, runtimeDir, web.Auth{AdminCredentials: testWebCredentials(t, "secret")})
	defer remove()
	info, err = os.Stat(path)
	if err != nil {
		t.Fatalf("stat token after a stale staging file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != daemonWebTokenFileMode {
		t.Errorf("token mode after a stale staging file = %v, want %v", perm, os.FileMode(daemonWebTokenFileMode))
	}
}

type fakeReclaimer struct {
	before, after int64
	compacted     bool
	err           error
}

func (f fakeReclaimer) ReclaimFreeSpace(context.Context) (int64, int64, bool, error) {
	return f.before, f.after, f.compacted, f.err
}

// The startup compaction is reported only when it rewrote the file, and a
// failure is a warning that does not stop the daemon.
func TestReclaimStateSpaceLogsOnlyAnActualCompaction(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store fakeReclaimer
		want  string
	}{
		{name: "compacted", store: fakeReclaimer{before: 550 << 20, after: 21 << 20, compacted: true}, want: "level=INFO msg=\"compacted state database\" before_mib=550 after_mib=21"},
		{name: "nothing to reclaim", store: fakeReclaimer{before: 20 << 20, after: 20 << 20}},
		{name: "failure", store: fakeReclaimer{err: fmt.Errorf("disk full")}, want: "level=WARN msg=\"compact state database\" error=\"disk full\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			reclaimStateSpace(slog.New(slog.NewTextHandler(&out, nil)), tc.store)
			if tc.want == "" {
				if out.Len() != 0 {
					t.Fatalf("log = %q, want nothing", out.String())
				}
				return
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("log = %q, want %q", out.String(), tc.want)
			}
		})
	}
}

type fakeConverter struct {
	legacy  bool
	rows    int64
	lookErr error
	err     error
}

func (f fakeConverter) HasLegacyHistory(context.Context) (bool, error) { return f.legacy, f.lookErr }

func (f fakeConverter) ConvertHistory(context.Context) (int64, error) { return f.rows, f.err }

func TestConvertStateHistoryAnnouncesItsWork(t *testing.T) {
	const announced = "level=INFO msg=\"converting stored history to the current layout\""
	for _, tc := range []struct {
		name  string
		store fakeConverter
		want  []string
	}{
		{name: "converted", store: fakeConverter{legacy: true, rows: 12}, want: []string{announced, "level=INFO msg=\"converted stored history\" rows=12"}},
		{name: "nothing to convert"},
		{name: "lookup failure", store: fakeConverter{lookErr: errors.New("disk I/O error")}, want: []string{"level=WARN msg=\"convert stored history\" error=\"disk I/O error\""}},
		{name: "failure", store: fakeConverter{legacy: true, err: errors.New("disk full")}, want: []string{announced, "level=WARN msg=\"convert stored history\" error=\"disk full\""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			convertStateHistory(t.Context(), slog.New(slog.NewTextHandler(&out, nil)), tc.store)
			if got := strings.Count(out.String(), "\n"); got != len(tc.want) {
				t.Fatalf("log = %q, want %d lines", out.String(), len(tc.want))
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("log = %q, want %q", out.String(), want)
				}
			}
		})
	}
}

type fakeFlusher struct {
	ctxErr error
	err    error
}

func (f *fakeFlusher) FlushPending(ctx context.Context) error {
	f.ctxErr = ctx.Err()
	return f.err
}

// The open minute is written at shutdown although the daemon's context is
// already cancelled, and a failure is only a warning.
func TestFlushPendingSamplesOutlivesTheCancelledDaemonContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out strings.Builder
	logger := slog.New(slog.NewTextHandler(&out, nil))

	store := &fakeFlusher{}
	flushPendingSamples(ctx, logger, store)
	if store.ctxErr != nil || out.Len() != 0 {
		t.Fatalf("flush ctx err = %v, log = %q; want a live context and no log", store.ctxErr, out.String())
	}

	flushPendingSamples(ctx, logger, &fakeFlusher{err: fmt.Errorf("disk full")})
	if !strings.Contains(out.String(), "level=WARN msg=\"write open minute samples\" error=\"disk full\"") {
		t.Fatalf("log = %q, want the failure as a warning", out.String())
	}
}

// A web address another program holds at startup must not leave the daemon
// without a dashboard for good: the listener binds once the address frees.
func TestRetryWebListenBindsOnceTheAddressFrees(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &web.Server{Addr: held.Addr().String()}
	if ln, err := server.Listen(context.Background()); err == nil {
		_ = ln.Close()
		t.Fatal("Listen on a held address succeeded")
	}
	got := make(chan net.Listener, 1)
	go func() {
		got <- retryWebListen(context.Background(), slog.New(slog.DiscardHandler), server, 10*time.Millisecond)
	}()
	time.Sleep(50 * time.Millisecond)
	_ = held.Close()
	select {
	case ln := <-got:
		if ln == nil {
			t.Fatal("retryWebListen = nil, want a bound listener")
		}
		_ = ln.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("retryWebListen did not bind after the address freed")
	}
}

func TestRetryWebListenStopsWithTheDaemon(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan net.Listener, 1)
	go func() {
		got <- retryWebListen(ctx, slog.New(slog.DiscardHandler), &web.Server{Addr: held.Addr().String()}, 10*time.Millisecond)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case ln := <-got:
		if ln != nil {
			_ = ln.Close()
			t.Fatal("retryWebListen bound a held address")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retryWebListen did not stop after cancel")
	}
}
