package appinspect

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/config"
	"sermo/internal/execx"
)

type testRunner map[string]execx.Result

func (r testRunner) Run(_ context.Context, name string, _ ...string) (execx.Result, error) {
	if res, ok := r[name]; ok {
		return res, nil
	}
	return execx.Result{ExitCode: 127}, fmt.Errorf("%s: not found", name)
}

type testUserRunner struct {
	testRunner
	users []string
	names []string
}

func (r *testUserRunner) RunUser(ctx context.Context, user, name string, args ...string) (execx.Result, error) {
	r.users = append(r.users, user)
	r.names = append(r.names, name)
	return r.Run(ctx, name, args...)
}

// preflightResolved builds a Resolved with default binary + version-command
// preflight checks for binary. A non-empty versionTimeout adds a timeout to the
// version command.
func preflightResolved(binary, versionTimeout string) config.Resolved {
	version := map[string]any{"type": "command", "command": []any{binary, "--version"}}
	if versionTimeout != "" {
		version["timeout"] = versionTimeout
	}
	return config.Resolved{Tree: map[string]any{
		"preflight": map[string]any{
			"binary":  map[string]any{"type": "binary", "path": binary},
			"version": version,
		},
	}}
}

func TestInspectUsesNamespacedAppPreflight(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "webd")
	if err := os.WriteFile(binary, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolved := config.Resolved{Tree: map[string]any{
		"preflight": map[string]any{
			"web-binary":  map[string]any{"type": "binary", "path": binary},
			"web-version": map[string]any{"type": "command", "command": []any{binary, "--version"}},
		},
	}}

	report := inspectResolved(context.Background(), testRunner{
		binary: {Stdout: "Webd 1.2.3\n", ExitCode: 0},
	}, "web", resolved, config.CategoryApp)
	if !report.Installed || !report.OK || report.Binary != binary || report.Status != StatusOK {
		t.Fatalf("inspectResolved() = %+v, want installed ok report for namespaced binary", report)
	}
	if report.Version != "Webd 1.2.3" || report.VersionShort != "1.2.3" {
		t.Fatalf("version = %q short=%q, want Webd 1.2.3 / 1.2.3", report.Version, report.VersionShort)
	}
}

func TestInspectCategoryOneAcceptsInstalledLibraryFile(t *testing.T) {
	root := t.TempDir()
	libraryPath := filepath.Join(root, "libdemo.so")
	if err := os.WriteFile(libraryPath, []byte("library"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		LibraryNames: []string{"libdemo"},
		Libraries: map[string]*config.Document{
			"libdemo": {Name: "libdemo", Body: map[string]any{
				"name":     "libdemo",
				"category": "runtime",
				"preflight": map[string]any{
					"file": map[string]any{"type": "file", "path": libraryPath},
				},
			}},
		},
	}
	report := InspectCategoryOne(context.Background(), testRunner{}, cfg, config.CategoryLibrary, "libdemo")
	if !report.Installed || !report.OK || report.Binary != libraryPath || report.Category != "runtime" {
		t.Fatalf("InspectCategoryOne() = %+v, want installed library file", report)
	}
}

func TestInspectCategoryOneRejectsEmptyLibraryFile(t *testing.T) {
	root := t.TempDir()
	libraryPath := filepath.Join(root, "libempty.so")
	if err := os.WriteFile(libraryPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		LibraryNames: []string{"libempty"},
		Libraries: map[string]*config.Document{
			"libempty": {Name: "libempty", Body: map[string]any{
				"name":      "libempty",
				"variables": map[string]any{"binary": libraryPath},
			}},
		},
	}
	report := InspectCategoryOne(context.Background(), testRunner{}, cfg, config.CategoryLibrary, "libempty")
	if !report.Installed || report.OK || !strings.Contains(report.Status, "is empty") {
		t.Fatalf("InspectCategoryOne() = %+v, want installed failed empty-library report", report)
	}
}

func TestInspectCommandUser(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "postgres")
	if err := os.WriteFile(binary, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolved := config.Resolved{Tree: map[string]any{
		"preflight": map[string]any{
			"binary":  map[string]any{"type": "binary", "path": binary},
			"version": map[string]any{"type": "command", "user": "postgres", "command": []any{binary, "--version"}},
		},
	}}
	runner := &testUserRunner{testRunner: testRunner{binary: {Stdout: "postgres 17.5\n", ExitCode: 0}}}

	report := inspectResolved(context.Background(), runner, "postgres", resolved, config.CategoryApp)
	if !report.OK || report.VersionShort != "17.5" {
		t.Fatalf("inspectResolved() = %+v, want ok postgres version", report)
	}
	if !slices.Equal(runner.users, []string{"postgres"}) || !slices.Equal(runner.names, []string{binary}) {
		t.Fatalf("RunUser calls users=%v names=%v", runner.users, runner.names)
	}
}

func TestListPolkitVersionFromPkexecIntegerOutput(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	catalogDir := filepath.Join(root, "catalog")
	servicesDir := filepath.Join(root, "services")
	for _, dir := range []string{binDir, filepath.Join(catalogDir, "apps"), filepath.Join(catalogDir, "services"), servicesDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	polkitd := filepath.Join(binDir, "polkitd")
	pkexec := filepath.Join(binDir, "pkexec")
	for _, path := range []string{polkitd, pkexec} {
		if err := os.WriteFile(path, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(catalogDir, "apps", "polkit.yml"), fmt.Appendf(nil, `
name: polkit
display_name: "Polkit"
category: system
variables:
  binary: %q
  pkexec: %q
preflight:
  binary: { type: binary, path: "${binary}" }
  pkexec: { type: binary, path: "${pkexec}" }
  version: { type: command, command: ["${pkexec}", "--version"], timeout: 10s }
`, polkitd, pkexec), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(catalogDir, "services", "polkit.yml"), []byte(`
name: polkit
display_name: "Polkit"
category: system
service:
  systemd: [polkit]
apps: [polkit]
checks:
  service: { type: service, expect: active }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(root, "sermo.yml")
	if err := os.WriteFile(global, fmt.Appendf(nil, `
engine: { backend: systemd, runtime: /run/sermo }
paths: { services: [ %s ]}
defaults: { policy: { cooldown: 5m } }
`, servicesDir), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(global, config.WithCatalogDirs(catalogDir))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	runner := testRunner{pkexec: {Stdout: "pkexec version 126\n", ExitCode: 0}}

	apps := List(context.Background(), runner, cfg, config.CategoryApp, false)
	if len(apps) != 1 {
		t.Fatalf("app reports = %+v, want one installed polkit app", apps)
	}
	if apps[0].Version != "pkexec version 126" || apps[0].VersionShort != "126" {
		t.Fatalf("polkit app version = %q short=%q, want pkexec version 126 / 126", apps[0].Version, apps[0].VersionShort)
	}

	services := List(context.Background(), runner, cfg, config.CategoryService, false, WithOptionalVersion())
	if len(services) != 1 {
		t.Fatalf("service reports = %+v, want one installed polkit service", services)
	}
	if services[0].Version != "pkexec version 126" || services[0].VersionShort != "126" {
		t.Fatalf("polkit service version = %q short=%q, want pkexec version 126 / 126", services[0].Version, services[0].VersionShort)
	}
}

func TestListMarksTemplateCurrentByBaseShortVersion(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	jvmDir := filepath.Join(root, "jvm")
	catalogDir := filepath.Join(root, "catalog")
	servicesDir := filepath.Join(root, "services")
	for _, dir := range []string{binDir, jvmDir, filepath.Join(catalogDir, "apps"), servicesDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	currentJava := filepath.Join(binDir, "java")
	java21 := filepath.Join(jvmDir, "openjdk-bin-21.0.11_p10", "bin", "java")
	java25 := filepath.Join(jvmDir, "openjdk-bin-25.0.3_p9", "bin", "java")
	for _, path := range []string{currentJava, java21, java25} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(catalogDir, "apps", "java.yml"), fmt.Appendf(nil, `
name: java-%%i-%%v
display_name: "Java ${instance} ${version} ${current}"
versions:
  from: "%s/${instance}-bin-${version}/bin/java"
  current_from: "%s"
preflight:
  binary: { type: binary, path: "${binary}" }
  version: { type: command, command: ["${binary}", "-version"], timeout: 10s }
`, jvmDir, currentJava), 0o644); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(root, "sermo.yml")
	if err := os.WriteFile(global, fmt.Appendf(nil, `
engine: { backend: auto, runtime: /run/sermo }
paths: { services: [ %s ]}
defaults: { policy: { cooldown: 5m } }
`, servicesDir), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(global, config.WithCatalogDirs(catalogDir))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := config.DisplayName(cfg.Apps["java-openjdk-21.0.11_p10"].Body, ""); got != "Java openjdk 21.0.11_p10" {
		t.Fatalf("loaded display name = %q, want no static current marker", got)
	}

	apps := List(context.Background(), testRunner{
		currentJava: {Stderr: "openjdk version \"21.0.11\" 2026-04-21 LTS\n", ExitCode: 0},
		java21:      {Stderr: "openjdk version \"21.0.11\" 2026-04-21 LTS\n", ExitCode: 0},
		java25:      {Stderr: "openjdk version \"25.0.3\" 2026-04-21 LTS\n", ExitCode: 0},
	}, cfg, config.CategoryApp, false)
	byName := map[string]Report{}
	for _, app := range apps {
		byName[app.Name] = app
	}
	if got := byName["java-openjdk-21.0.11_p10"].DisplayName; got != "Java openjdk 21.0.11_p10 current" {
		t.Fatalf("java 21 display name = %q, want current marker", got)
	}
	if got := byName["java-openjdk-25.0.3_p9"].DisplayName; got != "Java openjdk 25.0.3_p9" {
		t.Fatalf("java 25 display name = %q, want no current marker", got)
	}
}

func TestInspectCanTreatVersionFailureAsOptional(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "webd")
	if err := os.WriteFile(binary, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolved := preflightResolved(binary, "")
	runner := testRunner{binary: {Stderr: "bad flag\n", ExitCode: 2}}

	strict := inspectResolved(context.Background(), runner, "web", resolved, config.CategoryApp)
	if strict.OK || strict.Status == StatusOK {
		t.Fatalf("strict inspectResolved() = %+v, want version failure", strict)
	}
	if !strings.Contains(strict.Output, "bad flag") {
		t.Fatalf("a failing probe must capture the command output, got %q", strict.Output)
	}
	optional := inspectResolved(context.Background(), runner, "web", resolved, config.CategoryApp, WithOptionalVersion())
	if !optional.OK || optional.Status != StatusOK {
		t.Fatalf("optional inspectResolved() = %+v, want ok with unknown version", optional)
	}

	resolved.Tree["version_match"] = map[string]any{"contains": "Webd"}
	other := testRunner{binary: {Stdout: "Otherd 1.0\n", ExitCode: 0}}
	matched := inspectResolved(context.Background(), other, "web", resolved, config.CategoryApp, WithOptionalVersion())
	if matched.Installed || !strings.HasPrefix(matched.Status, statusNotInstalledVersionPrefix) {
		t.Fatalf("version_match inspectResolved() = %+v, want identity failure despite optional version", matched)
	}
}

// timeoutRunner answers every command the way execx reports a probe that ran
// out of time.
type timeoutRunner struct{}

func (timeoutRunner) Run(context.Context, string, ...string) (execx.Result, error) {
	return execx.Result{ExitCode: execx.ExitCodeRunFailure}, context.DeadlineExceeded
}

// TestVersionMatchProbeFailureIsNotAbsence pins that only a version_match
// mismatch makes an app not installed: a version command that timed out, exited
// non-zero or failed expect_stdout on a loaded host is an invalid sample (an
// error), not proof that the binary belongs to another implementation.
func TestVersionMatchProbeFailureIsNotAbsence(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "mysqld")
	if err := os.WriteFile(binary, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		runner execx.Runner
		stdout any
	}{
		{name: "timeout", runner: timeoutRunner{}},
		{name: "exit status", runner: testRunner{binary: {Stderr: "cannot allocate memory\n", ExitCode: 1}}},
		{name: "expect_stdout", runner: testRunner{binary: {Stdout: "garbage\n"}}, stdout: "Ver"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := preflightResolved(binary, "")
			resolved.Tree["version_match"] = map[string]any{"excludes": "MariaDB"}
			if tc.stdout != nil {
				resolved.Tree["preflight"].(map[string]any)["version"].(map[string]any)["expect_stdout"] = tc.stdout
			}
			r := inspectResolved(context.Background(), tc.runner, "mysql", resolved, config.CategoryApp)
			if !r.Installed || r.OK || IsNotInstalledStatus(r.Status) || !strings.HasPrefix(r.Status, statusErrorPrefix) {
				t.Fatalf("report = %+v, want an installed app with a version error", r)
			}
		})
	}
}

func TestShortVersionForIgnoresFailedCommand(t *testing.T) {
	tree := map[string]any{
		"commands": map[string]any{
			"version_short": map[string]any{"command": []any{"/bin/tool", "--short"}},
		},
	}

	// A version_short command that exits non-zero must NOT have its (garbage)
	// output trusted; fall back to parsing the raw version line.
	failing := testRunner{"/bin/tool": {Stdout: "ERROR: bad usage\n", ExitCode: 1}}
	if got := shortVersionFor(context.Background(), failing, tree, "Webd 1.2.3"); got != "1.2.3" {
		t.Fatalf("shortVersionFor on failed command = %q, want fallback 1.2.3", got)
	}

	// A successful command's first line is trusted verbatim.
	ok := testRunner{"/bin/tool": {Stdout: "2.0.0\n", ExitCode: 0}}
	if got := shortVersionFor(context.Background(), ok, tree, "Webd 1.2.3"); got != "2.0.0" {
		t.Fatalf("shortVersionFor on success = %q, want 2.0.0", got)
	}
}

func TestProbeCommandFor(t *testing.T) {
	tree := map[string]any{
		"commands": map[string]any{
			"version": map[string]any{
				"command":       []any{"/bin/tool", "--version"},
				"user":          "postgres",
				"timeout":       "10s",
				"expect_exit":   3,
				"expect_stdout": "v1.",
				"expect_stderr": map[string]any{"op": "==", "value": ""},
			},
		},
	}
	vc := probeCommandFor(tree, "version")
	if len(vc.argv) != 2 || vc.argv[0] != "/bin/tool" {
		t.Fatalf("argv = %v", vc.argv)
	}
	if vc.user != "postgres" {
		t.Errorf("user = %q, want postgres", vc.user)
	}
	if vc.timeout != 10*time.Second {
		t.Errorf("timeout = %v, want 10s", vc.timeout)
	}
	if !slices.Equal(vc.expectExit, []int{3}) {
		t.Errorf("expectExit = %v, want [3]", vc.expectExit)
	}
	if vc.stdout.Substring != "v1." {
		t.Errorf("stdout matcher = %+v, want substring v1.", vc.stdout)
	}
	if ok, detail := vc.stderr.Match(""); !ok {
		t.Errorf("stderr matcher must accept empty output: %s", detail)
	}
	if ok, _ := vc.stderr.Match("unexpected output"); ok {
		t.Error("stderr matcher must reject non-empty output")
	}
}

type timeoutObserver struct {
	timeout time.Duration
}

func (o *timeoutObserver) Run(ctx context.Context, name string, _ ...string) (execx.Result, error) {
	if deadline, ok := ctx.Deadline(); ok {
		o.timeout = time.Until(deadline)
	}
	return execx.Result{Stdout: "tool 1.2.3\n", ExitCode: 0}, nil
}

func TestInspectUsesCatalogProbeTimeout(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "salt-minion")
	if err := os.WriteFile(binary, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolved := preflightResolved(binary, "10s")
	obs := &timeoutObserver{}
	report := inspectResolved(context.Background(), obs, "salt-minion", resolved, config.CategoryApp)
	if !report.OK || report.VersionShort != "1.2.3" {
		t.Fatalf("inspectResolved() = %+v, want ok version 1.2.3", report)
	}
	if obs.timeout < 9*time.Second || obs.timeout > 10*time.Second {
		t.Fatalf("probe timeout = %v, want ~10s from catalog entry", obs.timeout)
	}
}

type slowRunner struct{}

func (slowRunner) Run(ctx context.Context, _ string, _ ...string) (execx.Result, error) {
	<-ctx.Done()
	return execx.Result{ExitCode: -1}, fmt.Errorf("run tool: %w", ctx.Err())
}

func TestInspectProbeTimeoutFailureReportsUnderlyingError(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "slow-tool")
	if err := os.WriteFile(binary, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolved := preflightResolved(binary, "1ms")
	report := inspectResolved(context.Background(), slowRunner{}, "slow-tool", resolved, config.CategoryApp)
	if report.OK {
		t.Fatalf("inspectResolved() = %+v, want version probe failure", report)
	}
	if !strings.Contains(report.Status, "timeout after 1ms") {
		t.Fatalf("status = %q, want timeout after duration instead of exit -1", report.Status)
	}
	if !report.TimedOut {
		t.Fatalf("report = %+v, want a timed-out probe marked TimedOut", report)
	}
}

// signalledRunner dies from a signal on its first runs and then answers.
type signalledRunner struct {
	deaths, runs int
}

func (r *signalledRunner) Run(context.Context, string, ...string) (execx.Result, error) {
	r.runs++
	if r.runs <= r.deaths {
		return execx.Result{ExitCode: execx.ExitCodeRunFailure}, fmt.Errorf("run appd: %w 10 (user defined signal 1)", execx.ErrKilledBySignal)
	}
	return execx.Result{Stdout: "appd version 1.9.5\n"}, nil
}

// `killall -USR1 appd`, which a log rotation runs to reopen the daemon's logs,
// also reaches the version probe: it has the name of the daemon. One such death
// is not evidence about the binary; one that repeats is a crash. A probe never
// dies from SIGHUP, which execx blocks.
func TestInspectRepeatsAProbeKilledByASignal(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "appd")
	if err := os.WriteFile(binary, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		deaths, wantRuns int
		wantOK           bool
	}{{0, 1, true}, {1, 2, true}, {2, 2, false}} {
		synctest.Test(t, func(t *testing.T) {
			runner := &signalledRunner{deaths: tc.deaths}
			report := inspectResolved(t.Context(), runner, "appd", preflightResolved(binary, "10s"), config.CategoryApp)
			if report.OK != tc.wantOK || runner.runs != tc.wantRuns {
				t.Fatalf("%d deaths: ok = %v after %d runs, want %v after %d (%s)", tc.deaths, report.OK, runner.runs, tc.wantOK, tc.wantRuns, report.Status)
			}
			if !tc.wantOK && !strings.Contains(report.Status, "killed by signal 10 (user defined signal 1)") {
				t.Fatalf("status = %q, want the signal that killed the probe", report.Status)
			}
		})
	}
}

func TestInspectProbeExitFailureIsNotTimedOut(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "broken-tool")
	if err := os.WriteFile(binary, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := testRunner{binary: {ExitCode: 1, Stderr: "Traceback (most recent call last):"}}
	report := inspectResolved(context.Background(), runner, "broken-tool", preflightResolved(binary, "1s"), config.CategoryApp)
	if report.OK || report.TimedOut {
		t.Fatalf("inspectResolved() = %+v, want a failed probe that did not time out", report)
	}
}
