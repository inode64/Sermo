package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appcore "sermo/internal/app"
	"sermo/internal/checks"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/operation"
	"sermo/internal/servicemgr"
	"sermo/internal/severity"
)

// writePreflightConfig builds a service with preflight checks: a binary check at
// binPath and an optional file_exists at a missing path.
func writePreflightConfig(t *testing.T, binPath string) string {
	t.Helper()
	global := writeServiceConfig(t, `
engine:
  default_timeout: 3s`+servicesDirGlobal, map[string]string{
		"services/apache-main.yml": `
name: apache-main
service: apache2
variables:
  binary: ` + binPath + `
preflight:
  binary:
    type: binary
    path: "${binary}"
  optional-flag:
    type: file_exists
    path: /definitely/missing/flag
    optional: true
`,
	})
	return global
}

func TestPreflightPassesWithOptionalWarning(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "apache2")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	global := writePreflightConfig(t, bin)

	var stdout bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &bytes.Buffer{}})
	code := app.Run(context.Background(), []string{"--config", global, "preflight", "apache-main"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d (required passed); out=%s", code, exitSuccess, stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "preflight apache-main: OK") {
		t.Fatalf("stdout = %q", out)
	}
	if !strings.Contains(out, "WARN optional-flag") {
		t.Fatalf("optional failure should be a warning line: %q", out)
	}
}

func TestPreflightFailsOnRequiredCheck(t *testing.T) {
	// Binary points at a missing path: required failure.
	global := writePreflightConfig(t, "/definitely/missing/apache2")

	var stdout bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &bytes.Buffer{}})
	code := app.Run(context.Background(), []string{"--config", global, "preflight", "apache-main"})
	if code != exitNotActive {
		t.Fatalf("Run() exit = %d, want %d (required failed)", code, exitNotActive)
	}
	if !strings.Contains(stdout.String(), "preflight apache-main: FAIL") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestPreflightUsesPreparedEngine(t *testing.T) {
	global := writeServiceConfig(t, servicesDirGlobal, map[string]string{
		"services/web.yml": `
name: web
service: web
`,
	})

	var called bool
	var allowed time.Duration
	var stdout bytes.Buffer
	cliApp := hermeticApp(t, App{
		Detector: fakeBackendDetector{detection: servicemgr.BackendSystemd},
		NewManager: func(servicemgr.Backend) (servicemgr.Manager, error) {
			return fakeManager{}, nil
		},
		Runner: statusUnitRunner{known: "web.service"},
		buildServiceRuntime: func(context.Context, appcore.ServiceRuntimeConfig) appcore.ServiceRuntime {
			return appcore.ServiceRuntime{
				Engine: operation.Engine{OperationTimeout: time.Hour, Preflight: func(ctx context.Context) checks.Outcome {
					called = true
					if deadline, ok := ctx.Deadline(); ok {
						allowed = time.Until(deadline)
					}
					return checks.Outcome{OK: true, Results: []checks.Result{{Check: "load", OK: true, Message: "sampled"}}}
				}},
				CheckDeps: checks.Deps{DefaultTimeout: time.Second},
			}
		},
		Env:        func(string) string { return "" },
		LoadConfig: testConfigLoader(t),
		Stdout:     &stdout,
		Stderr:     &bytes.Buffer{},
	})

	if code := cliApp.Run(t.Context(), []string{"--config", global, "preflight", "web"}); code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d; stdout=%s", code, exitSuccess, stdout.String())
	}
	if !called {
		t.Fatal("prepared engine Preflight was not called")
	}
	if allowed <= time.Minute || allowed > time.Hour {
		t.Fatalf("prepared engine Preflight has %s, want the engine's operation timeout", allowed)
	}
	if got := stdout.String(); !strings.Contains(got, "OK   load: sampled") {
		t.Fatalf("stdout = %q, want prepared engine result", got)
	}
}

// sermoctl builds a controlled service's runtime through app.WithControlTarget,
// so its skip_when_idle checks are still judged on the host's init system even
// though Backend names the libvirt network control.
func TestPreflightJudgesSkipWhenIdleOnTheHostInitForAControlledService(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "virtnetworkd-sock")
	global := writeServiceConfig(t, servicesDirGlobal, map[string]string{
		"services/libvirt-net-default.yml": `
name: libvirt-net-default
control:
  type: libvirt-network
  network: default
  socket: ` + socket + `
  skip_when_idle: virtnetworkd
`,
	})
	runner := &execxtest.Runner{ByLine: map[string]execx.Result{
		"systemctl is-active -- virtnetworkd.service":                   {Stdout: "inactive\n", ExitCode: 3},
		"systemctl show -p TriggeredBy --value -- virtnetworkd.service": {Stdout: "virtnetworkd.socket\n"},
		"systemctl is-active -- virtnetworkd.socket":                    {Stdout: "active\n"},
	}}
	var deps appcore.Deps
	var stdout bytes.Buffer
	cliApp := hermeticApp(t, App{
		Detector: fakeBackendDetector{detection: servicemgr.BackendSystemd},
		NewManager: func(servicemgr.Backend) (servicemgr.Manager, error) {
			return fakeManager{}, nil
		},
		Runner: runner,
		buildServiceRuntime: func(_ context.Context, cfg appcore.ServiceRuntimeConfig) appcore.ServiceRuntime {
			deps = cfg.Deps
			return appcore.ServiceRuntime{
				Engine: operation.Engine{Preflight: func(context.Context) checks.Outcome {
					return checks.Outcome{OK: true}
				}},
				CheckDeps: checks.Deps{DefaultTimeout: time.Second},
			}
		},
		Env:        func(string) string { return "" },
		LoadConfig: testConfigLoader(t),
		Stdout:     &stdout,
		Stderr:     &bytes.Buffer{},
	})

	if code := cliApp.Run(t.Context(), []string{"--config", global, "preflight", "libvirt-net-default"}); code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d; stdout=%s", code, exitSuccess, stdout.String())
	}
	if deps.Backend != servicemgr.BackendLibvirtNetwork {
		t.Fatalf("runtime Backend = %q, want the control target's", deps.Backend)
	}
	if deps.UnitIdle == nil || !deps.UnitIdle(t.Context(), "virtnetworkd") {
		t.Fatalf("skip_when_idle cannot see the idle daemon on the host's systemd (calls %v)", runner.Calls())
	}
}

func TestPreflightReportsRequiredBuildIssue(t *testing.T) {
	root := t.TempDir()
	global := filepath.Join(root, "sermo.yml")
	mustWrite(t, global, `
paths:
  services: [ `+root+`/services ]
defaults:
  policy:
    cooldown: 5m
`)
	mustWrite(t, filepath.Join(root, "services", "apache-main.yml"), `
name: apache-main
service: apache2
preflight:
  broken:
    type: unknown
`)

	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr})
	code := app.Run(context.Background(), []string{"--config", global, "preflight", "apache-main"})
	if code != exitNotActive {
		t.Fatalf("Run() exit = %d, want %d; stdout=%s stderr=%s", code, exitNotActive, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "preflight apache-main: FAIL") {
		t.Fatalf("stdout = %q, want FAIL", stdout.String())
	}
	if !strings.Contains(stdout.String(), `unsupported type "unknown"`) {
		t.Fatalf("stdout = %q, want build issue", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want build issue reported once through the canonical outcome", stderr.String())
	}
}

func TestPreflightJSON(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "apache2")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	global := writePreflightConfig(t, bin)

	var stdout bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &bytes.Buffer{}})
	code := app.Run(context.Background(), []string{"--config", global, "--json", "preflight", "apache-main"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	var got struct {
		Service string `json:"service"`
		OK      bool   `json:"ok"`
		Checks  []struct {
			Check string `json:"check"`
			OK    bool   `json:"ok"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("json: %v (out=%s)", err, stdout.String())
	}
	if got.Service != "apache-main" || !got.OK || len(got.Checks) != 2 {
		t.Fatalf("unexpected JSON: %+v", got)
	}
}

// A required check blocks the operation whatever its grade, so it is never
// labelled a warning; an optional one never blocks, so it always is.
func TestPreflightLabelsFollowWhetherTheCheckBlocks(t *testing.T) {
	var stdout bytes.Buffer
	app := hermeticApp(t, App{Stdout: &stdout})
	app.printPreflight("web", checks.Outcome{Results: []checks.Result{
		{Check: "required-warning", Severity: severity.Warning, Message: "graded warning"},
		{Check: "optional-error", Optional: true, Message: "graded error"},
		{Check: "required-critical", Severity: severity.Critical, Message: "down"},
		{Check: "passing", OK: true},
	}})
	out := stdout.String()
	for _, want := range []string{"FAIL required-warning", "WARN optional-error", "CRIT required-critical", "OK   passing"} {
		if !strings.Contains(out, want) {
			t.Fatalf("preflight output missing %q:\n%s", want, out)
		}
	}
}
