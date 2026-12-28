package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sermo/internal/config"
	"sermo/internal/servicemgr"
)

// These integration tests are the named exception to "tests never run a
// command": they execute the real servicemgr managers against shim systemctl
// and rc-service scripts, the only end-to-end proof of the argv that reaches
// the service manager (--job-mode=…). PATH holds nothing but the shim
// directory, and the shims use shell builtins only, so no host command runs.

// fakeSystemctl records every invocation to $SERMO_FAKE_LOG and answers
// is-active and ActiveState from a temporary state file; start and stop update
// that state.
const fakeSystemctl = `#!/bin/sh
echo "$*" >> "$SERMO_FAKE_LOG"
state() {
  if [ -f "$SERMO_FAKE_LOG.state" ]; then read -r s < "$SERMO_FAKE_LOG.state"; echo "$s"; else echo active; fi
}
case "$1" in
  start) echo active > "$SERMO_FAKE_LOG.state" ;;
  stop) echo inactive > "$SERMO_FAKE_LOG.state" ;;
  show)
    if [ "$3" = "ActiveState" ]; then state; fi
    if [ "$3" = "MainPID,ControlGroup" ]; then printf 'MainPID=0\nControlGroup=\n'; fi
    if [ "$3" = "LoadState" ]; then echo loaded; fi
    ;;
  is-active) state ;;
esac
exit 0
`

// withFakeSystemctl installs a fake systemctl on PATH and returns the call-log
// path. Tests run the real servicemgr manager and operation engine against it.
func withFakeSystemctl(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(fakeSystemctl), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	logPath := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("SERMO_FAKE_LOG", logPath)
	return logPath
}

// systemdApp builds an App that uses the real servicemgr manager (backed by the
// fake systemctl) but a forced systemd backend, plus the real operation engine.
// Configs still load against an empty catalog.
func systemdApp(t *testing.T, stdout, stderr *bytes.Buffer) App {
	t.Helper()
	return App{
		Detector:   fakeBackendDetector{detection: servicemgr.BackendSystemd},
		NewManager: servicemgr.NewManager,
		LoadConfig: testConfigLoader(t),
		Env:        func(string) string { return "" },
		Stdout:     stdout,
		Stderr:     stderr,
	}
}

func calls(t *testing.T, logPath string) string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return string(data)
}

// fakeRCService answers `rc-service <svc> status` as started; other verbs
// succeed. Used to drive the real OpenRC manager hermetically.
const fakeRCService = `#!/bin/sh
echo "$*" >> "$SERMO_FAKE_LOG"
if [ "$2" = "status" ]; then echo " * status: started"; fi
exit 0
`

func TestIntegrationStatusViaFakeRCService(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "rc-service"), []byte(fakeRCService), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("SERMO_FAKE_LOG", filepath.Join(t.TempDir(), "calls.log"))

	var stdout bytes.Buffer
	app := App{
		Detector:   fakeBackendDetector{detection: servicemgr.BackendOpenRC},
		NewManager: servicemgr.NewManager,
		LoadConfig: func(string, ...config.Option) (*config.Config, error) {
			return nil, errNoConfigForInvalidTest
		},
		Env:    func(string) string { return "" },
		Stdout: &stdout,
		Stderr: &bytes.Buffer{},
	}
	code := app.Run(context.Background(), []string{"status", "nginx"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	if !strings.Contains(stdout.String(), "nginx state=started backend=openrc service=nginx") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestIntegrationStatusViaFakeSystemctl(t *testing.T) {
	withFakeSystemctl(t)
	var stdout bytes.Buffer
	app := systemdApp(t, &stdout, &bytes.Buffer{})
	app.LoadConfig = func(string, ...config.Option) (*config.Config, error) {
		return nil, errNoConfigForInvalidTest
	}

	code := app.Run(context.Background(), []string{"status", "nginx"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	if !strings.Contains(stdout.String(), "nginx state=started backend=systemd") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestIntegrationRestartViaFakeSystemctl(t *testing.T) {
	logPath := withFakeSystemctl(t)
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "sermo.yml"), `
engine:
  runtime: `+root+`/run
  state: `+root+`/state
paths:
  services: [ `+root+`/services ]

defaults:
  policy: { cooldown: 5m }
`)
	mustWrite(t, filepath.Join(root, "services", "svc.yml"), `
name: svc
service: svc
`)

	var stdout bytes.Buffer
	app := systemdApp(t, &stdout, &bytes.Buffer{})
	code := app.Run(context.Background(), []string{"--config", filepath.Join(root, "sermo.yml"), "restart", "svc"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d; out=%s", code, exitSuccess, stdout.String())
	}
	if !strings.Contains(stdout.String(), "svc restart ok") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	log := calls(t, logPath)
	// A restart is composed as stop then start, so the isolation flag has to be
	// on both halves: it is the stop that would otherwise drag down the units
	// bound to this one.
	if !strings.Contains(log, "stop --job-mode=ignore-dependencies -- svc.service") ||
		!strings.Contains(log, "start --job-mode=ignore-dependencies -- svc.service") {
		t.Fatalf("expected an isolated stop then start of svc.service, calls=\n%s", log)
	}
	// Querying and clearing failed state carry no job mode.
	if strings.Contains(log, "is-active --job-mode") || strings.Contains(log, "reset-failed --job-mode") {
		t.Fatalf("isolation flag leaked onto a non-state verb, calls=\n%s", log)
	}
}

func TestIntegrationRestartBlockedByGuard(t *testing.T) {
	logPath := withFakeSystemctl(t)
	root := t.TempDir()
	flag := filepath.Join(root, "backup.flag")
	if err := os.WriteFile(flag, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "sermo.yml"), `
engine:
  runtime: `+root+`/run
  state: `+root+`/state
paths:
  services: [ `+root+`/services ]

defaults:
  policy: { cooldown: 5m }
`)
	mustWrite(t, filepath.Join(root, "services", "svc.yml"), `
name: svc
service: svc
checks:
  busy: { type: file_exists, path: `+flag+` }
rules:
  block-during-backup:
    type: guard
    blocks: [restart]
    if: { active: { check: busy } }
    then: { action: block, message: "backup running" }
`)

	var stdout bytes.Buffer
	app := systemdApp(t, &stdout, &bytes.Buffer{})
	code := app.Run(context.Background(), []string{"--config", filepath.Join(root, "sermo.yml"), "restart", "svc"})
	if code != exitBlocked {
		t.Fatalf("Run() exit = %d, want %d (blocked); out=%s", code, exitBlocked, stdout.String())
	}
	if !strings.Contains(stdout.String(), "BLOCKED svc restart") || !strings.Contains(stdout.String(), "backup running") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	// The guard blocks before any backend action: no stop/start must occur.
	log := calls(t, logPath)
	for line := range strings.Lines(log) {
		if strings.HasPrefix(line, "stop ") || strings.HasPrefix(line, "start ") {
			t.Fatalf("guard-blocked restart must not touch the backend, calls=\n%s", log)
		}
	}
}
