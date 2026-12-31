package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sermo/internal/app"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/servicemgr"
	"sermo/internal/web"
)

func TestVersionCommand(t *testing.T) {
	for _, arg := range []string{"version", "--version", "-V", "--json version"} {
		var stdout bytes.Buffer
		app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &bytes.Buffer{}})
		if code := app.Run(context.Background(), strings.Fields(arg)); code != exitSuccess {
			t.Fatalf("Run(%q) exit = %d, want %d", arg, code, exitSuccess)
		}
		if !strings.HasPrefix(stdout.String(), "sermo ") {
			t.Errorf("Run(%q) stdout = %q, want it to start with %q", arg, stdout.String(), "sermo ")
		}
	}
}

func TestVersionFlagNotTriggeredAsFlagValue(t *testing.T) {
	// `-V` here is the value of --reason, not a version request, so it must not
	// set opts.version (the old all-args scan would have matched it).
	opts, err := parseArgs([]string{"lock", "acquire", "svc", "--reason", "-V", "--ttl", "1h"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if opts.version {
		t.Fatal("a -V flag value must not request the version")
	}
	if opts.reason != "-V" {
		t.Fatalf("reason = %q, want -V (the flag value)", opts.reason)
	}

	// As a standalone global flag it does request the version.
	if v, err := parseArgs([]string{"--version"}); err != nil || !v.version {
		t.Fatalf("parseArgs(--version) = %+v, %v; want version=true", v, err)
	}
}

// Every command with its own help shows in the global usage; help itself is in
// the usage header.
func TestCommandGroupsListEveryCommand(t *testing.T) {
	grouped := map[string]bool{commandHelp: true}
	for _, group := range commandGroups {
		for _, name := range group.Commands {
			grouped[name] = true
		}
	}
	for _, usage := range commandUsages {
		if !grouped[usage.Name] {
			t.Errorf("command %q has help but no group in the global usage", usage.Name)
		}
	}
}

func TestHelpTopics(t *testing.T) {
	for _, tc := range []struct {
		name         string
		args         []string
		wantExit     int
		useStderr    bool
		wantContains []string
		wantNoPrefix string
	}{
		{
			name:     "root usage",
			args:     []string{"--help"},
			wantExit: exitSuccess,
			wantContains: []string{
				"Sermo operator CLI",
				"Usage:",
				"Global Flags:",
				"Safe Service Operations:",
				"sermoctl help [COMMAND]",
				"Use `sermoctl help COMMAND`",
			},
		},
		{
			name:     "command topic",
			args:     []string{"help", "restart"},
			wantExit: exitSuccess,
			wantContains: []string{
				"Command: sermoctl restart",
				"sermoctl restart SERVICE [--no-cascade] [--if-running]",
				"--no-cascade",
				"Manual restarts are not remediation-rate-limited",
			},
		},
		{
			name:         "version topic omits banner",
			args:         []string{"help", "version"},
			wantExit:     exitSuccess,
			wantContains: []string{"Command: sermoctl version"},
			wantNoPrefix: "sermo ",
		},
		{
			name:         "command --help flag",
			args:         []string{"status", "--help"},
			wantExit:     exitSuccess,
			wantContains: []string{"Command: sermoctl status", "sermoctl status SERVICE"},
		},
		{
			name:         "unknown topic",
			args:         []string{"help", "not-a-command"},
			wantExit:     exitUsage,
			useStderr:    true,
			wantContains: []string{`unknown help topic "not-a-command"`, "Command: sermoctl help"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr})

			code := app.Run(context.Background(), tc.args)
			if code != tc.wantExit {
				t.Fatalf("%v exit = %d, want %d; stderr=%s", tc.args, code, tc.wantExit, stderr.String())
			}
			out := stdout.String()
			if tc.useStderr {
				out = stderr.String()
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(out, want) {
					t.Fatalf("%v output missing %q:\n%s", tc.args, want, out)
				}
			}
			if tc.wantNoPrefix != "" && strings.HasPrefix(out, tc.wantNoPrefix) {
				t.Fatalf("%v output must not start with %q:\n%s", tc.args, tc.wantNoPrefix, out)
			}
		})
	}
}

func TestBackendCommandPrintsDetectedBackend(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	app := hermeticApp(t, App{
		Detector: fakeBackendDetector{detection: servicemgr.BackendSystemd},
		Env:      func(string) string { return "" },
		Stdout:   &stdout,
		Stderr:   &stderr,
	})

	code := app.Run(context.Background(), []string{"backend"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d; stderr=%s", code, exitSuccess, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); got != "systemd" {
		t.Fatalf("stdout = %q, want systemd", got)
	}
}

func TestBackendCommandJSON(t *testing.T) {
	var stdout bytes.Buffer
	app := hermeticApp(t, App{
		Detector: fakeBackendDetector{detection: servicemgr.BackendSystemd},
		Env:      func(string) string { return "" },
		Stdout:   &stdout,
	})

	code := app.Run(context.Background(), []string{"--json", "backend"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	if got := strings.TrimSpace(stdout.String()); got != `{"backend":"systemd"}` {
		t.Fatalf("stdout = %q, want JSON backend", got)
	}
}

func TestBackendDetectionFailureExitCode(t *testing.T) {
	var stderr bytes.Buffer
	app := hermeticApp(t, App{
		Detector: fakeBackendDetector{err: errors.New("no supported init backend detected")},
		Env:      func(string) string { return "" },
		Stderr:   &stderr,
	})

	code := app.Run(context.Background(), []string{"backend"})
	if code != exitRuntimeError {
		t.Fatalf("Run() exit = %d, want %d", code, exitRuntimeError)
	}
	if !strings.Contains(stderr.String(), "backend detection failed") {
		t.Fatalf("stderr = %q, want detection failure", stderr.String())
	}
}

func TestActiveServiceCommandText(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  string
		want string
	}{
		{"status", "status", "mysql state=started backend=systemd service=mysql.service"},
		{"is-active", "is-active", "active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			app := statusApp(t, servicemgr.ServiceStatus{
				Service: "mysql", Backend: servicemgr.BackendSystemd,
				Unit: "mysql.service", Status: servicemgr.StatusActive,
			}, nil, &stdout, nil)

			code := app.Run(context.Background(), []string{tc.cmd, "mysql"})
			if code != exitSuccess {
				t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
			}
			if got := strings.TrimSpace(stdout.String()); got != tc.want {
				t.Fatalf("stdout = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStatusUsesDaemonStateWhenAvailable(t *testing.T) {
	var stdout bytes.Buffer
	app := statusApp(t, servicemgr.ServiceStatus{
		Service: "mysql", Backend: servicemgr.BackendSystemd,
		Unit: "mysql.service", Status: servicemgr.StatusInactive,
	}, nil, &stdout, nil)
	app.FetchDaemonServiceState = func(context.Context, *config.Config, string) (DaemonServiceState, bool) {
		return DaemonServiceState{State: "starting"}, true
	}

	code := app.Run(context.Background(), []string{"status", "mysql"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	if got := strings.TrimSpace(stdout.String()); got != "mysql state=starting backend=systemd service=mysql.service" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestStatusShowsDaemonRestartRequiredState(t *testing.T) {
	var stdout bytes.Buffer
	app := statusApp(t, servicemgr.ServiceStatus{
		Service: "acpid", Backend: servicemgr.BackendSystemd,
		Unit: "acpid.service", Status: servicemgr.StatusActive,
	}, nil, &stdout, nil)
	app.FetchDaemonServiceState = func(context.Context, *config.Config, string) (DaemonServiceState, bool) {
		return DaemonServiceState{State: "restart_required"}, true
	}

	code := app.Run(context.Background(), []string{"status", "acpid"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	if got := strings.TrimSpace(stdout.String()); got != "acpid state=restart_required backend=systemd service=acpid.service" {
		t.Fatalf("stdout = %q", got)
	}
}

// A degraded state says why: the daemon's reason and each check that does not
// pass follow the status line, and the JSON carries both.
func TestStatusShowsTheReasonAndFailingChecks(t *testing.T) {
	view := DaemonServiceState{State: "warning", Reason: "stale_libraries", Failing: []string{
		"optional check sessions failed: smbstatus timed out after 5s",
	}}
	var stdout bytes.Buffer
	app := statusApp(t, servicemgr.ServiceStatus{
		Service: "smb", Backend: servicemgr.BackendOpenRC, Unit: "samba", Status: servicemgr.StatusActive,
	}, nil, &stdout, nil)
	app.FetchDaemonServiceState = func(context.Context, *config.Config, string) (DaemonServiceState, bool) { return view, true }
	if code := app.Run(context.Background(), []string{"status", "smb"}); code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	const want = "smb state=warning backend=openrc service=samba\n  reason: stale_libraries\n  optional check sessions failed: smbstatus timed out after 5s\n"
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	stdout.Reset()
	if code := app.Run(context.Background(), []string{"--json", "status", "smb"}); code != exitSuccess {
		t.Fatalf("Run(--json) exit = %d", code)
	}
	if got := stdout.String(); !strings.Contains(got, `"state_reason":"stale_libraries"`) || !strings.Contains(got, `"failing_checks":["optional check sessions failed: smbstatus timed out after 5s"]`) {
		t.Fatalf("json = %s", got)
	}
}

// A pending restart says since when and what holds it, in text and JSON.
func TestStatusShowsWhatAPendingRestartWaitsFor(t *testing.T) {
	var stdout bytes.Buffer
	app := statusApp(t, servicemgr.ServiceStatus{
		Service: "epmd", Backend: servicemgr.BackendSystemd, Unit: "epmd.service", Status: servicemgr.StatusActive,
	}, nil, &stdout, nil)
	app.FetchDaemonServiceState = func(context.Context, *config.Config, string) (DaemonServiceState, bool) {
		return DaemonServiceState{State: "restart_waiting", Reason: "stale_binary", PendingSince: "2026-12-01T03:00:00Z", HeldBy: "packages are changing"}, true
	}
	if code := app.Run(t.Context(), []string{"status", "epmd"}); code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	const want = "epmd state=restart_waiting backend=systemd service=epmd.service\n  reason: stale_binary\n" +
		"  restart pending since: 2026-12-01T03:00:00Z\n  restart held by: packages are changing\n"
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	stdout.Reset()
	if code := app.Run(t.Context(), []string{"--json", "status", "epmd"}); code != exitSuccess {
		t.Fatalf("Run(--json) exit = %d", code)
	}
	if got := stdout.String(); !strings.Contains(got, `"restart_pending_since":"2026-12-01T03:00:00Z"`) || !strings.Contains(got, `"restart_held_by":"packages are changing"`) {
		t.Fatalf("json = %s", got)
	}
}

func TestStatusUsesRequestedServiceForDaemonState(t *testing.T) {
	var stdout bytes.Buffer
	app := statusApp(t, servicemgr.ServiceStatus{
		Service: "sshd", Backend: servicemgr.BackendOpenRC,
		Unit: "sshd", Status: servicemgr.StatusActive,
	}, nil, &stdout, nil)
	var requested string
	app.FetchDaemonServiceState = func(_ context.Context, _ *config.Config, service string) (DaemonServiceState, bool) {
		requested = service
		return DaemonServiceState{State: "monitored"}, true
	}

	code := app.Run(context.Background(), []string{"status", "ssh-temp"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	if requested != "ssh-temp" {
		t.Fatalf("daemon state requested for %q, want ssh-temp", requested)
	}
	if got := strings.TrimSpace(stdout.String()); got != "sshd state=monitored backend=openrc service=sshd" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestStatusCommandJSON(t *testing.T) {
	var stdout bytes.Buffer
	app := statusApp(t, servicemgr.ServiceStatus{
		Service: "mysql", Backend: servicemgr.BackendSystemd,
		Unit: "mysql.service", Status: servicemgr.StatusActive,
	}, nil, &stdout, nil)

	code := app.Run(context.Background(), []string{"--json", "status", "mysql"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	want := `{"service":"mysql","state":"started","backend":"systemd","status":"active","unit":"mysql.service","paused":false}`
	if got := strings.TrimSpace(stdout.String()); got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestServiceStatusCommandsUseEngineCheckTimeout(t *testing.T) {
	for _, command := range []string{commandStatus, commandIsActive} {
		t.Run(command, func(t *testing.T) {
			if got := defaultTimeout(command); got != app.DefaultEngineCheckTimeout {
				t.Fatalf("defaultTimeout(%q) = %s, want %s", command, got, app.DefaultEngineCheckTimeout)
			}
		})
	}
	if got := defaultTimeout(commandBackend); got != defaultProbeCommandTimeout {
		t.Fatalf("defaultTimeout(%q) = %s, want probe timeout %s", commandBackend, got, defaultProbeCommandTimeout)
	}
}

func TestStatusCommandUsesResolvedConfiguredUnit(t *testing.T) {
	root := t.TempDir()
	catalogDir := filepath.Join(root, "catalog")
	mustWrite(t, filepath.Join(root, "sermo.yml"), `
paths:
  services: [`+filepath.Join(root, "services")+`]
defaults:
  policy: { cooldown: 5m }
`)
	mustWrite(t, filepath.Join(root, "catalog", "services", "rpc-mountd.yml"), `
name: rpc-mountd
service:
  systemd: [nfs-mountd, rpc-mountd]
checks:
  service: { type: service, expect: active }
`)
	mustWrite(t, filepath.Join(root, "services", "rpc-mountd.yml"), `
name: rpc-mountd
uses: rpc-mountd
`)
	cfg, err := loadTestConfig(t, filepath.Join(root, "sermo.yml"), config.WithCatalogDirs(catalogDir))
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	var statusCalls []string
	loadCalls := 0
	app := hermeticApp(t, App{
		Detector: fakeBackendDetector{detection: servicemgr.BackendSystemd},
		NewManager: fakeStatusManager(servicemgr.ServiceStatus{
			Service: "rpc-mountd", Backend: servicemgr.BackendSystemd,
			Unit: "nfs-mountd.service", Status: servicemgr.StatusActive,
		}, &statusCalls),
		LoadConfig: func(string, ...config.Option) (*config.Config, error) {
			loadCalls++
			return cfg, nil
		},
		Runner: statusUnitRunner{known: "nfs-mountd.service"},
		Env:    func(string) string { return "" },
		Stdout: &stdout,
		Stderr: &stderr,
	})

	code := app.Run(context.Background(), []string{"status", "rpc-mountd"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d; stderr=%s", code, exitSuccess, stderr.String())
	}
	if len(statusCalls) == 0 {
		t.Fatal("manager Status was not called")
	}
	for _, call := range statusCalls {
		if call == "rpc-mountd" || call == "rpc-mountd.service" {
			t.Fatalf("Status called with unresolved unit %q; calls=%v", call, statusCalls)
		}
	}
	if got := statusCalls[len(statusCalls)-1]; got != "nfs-mountd.service" {
		t.Fatalf("last Status call = %q, want nfs-mountd.service; calls=%v", got, statusCalls)
	}
	if loadCalls != 1 {
		t.Fatalf("LoadConfig calls = %d, want 1", loadCalls)
	}
}

func writeFallbackUnitConfig(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	global := filepath.Join(root, "sermo.yml")
	mustWrite(t, global, `
engine:
  runtime: `+filepath.Join(root, "run")+`
  state: `+filepath.Join(root, "state")+`
paths:
  services: [`+filepath.Join(root, "services")+`]

defaults:
  policy: { cooldown: 5m }
`)
	mustWrite(t, filepath.Join(root, "services", "legacy.yml"), `
name: legacy
service:
  systemd: [legacy-daemon]
  openrc: [legacy-daemon]
`)
	return global
}

func TestStatusFallsBackToConfiguredServiceUnit(t *testing.T) {
	global := writeFallbackUnitConfig(t)
	var stdout, stderr bytes.Buffer
	var statusCalls []string
	app := hermeticApp(t, App{
		LoadConfig: testConfigLoader(t),
		Detector:   fakeBackendDetector{detection: servicemgr.BackendSystemd},
		NewManager: fakeStatusManager(servicemgr.ServiceStatus{
			Service: "legacy", Backend: servicemgr.BackendSystemd,
			Unit: "legacy-daemon", Status: servicemgr.StatusActive,
		}, &statusCalls),
		Runner: statusUnitRunner{},
		Env:    func(string) string { return "" },
		Stdout: &stdout,
		Stderr: &stderr,
	})

	code := app.Run(context.Background(), []string{"--config", global, "status", "legacy"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d; stderr=%s", code, exitSuccess, stderr.String())
	}
	if len(statusCalls) == 0 || statusCalls[len(statusCalls)-1] != "legacy-daemon" {
		t.Fatalf("Status calls = %v, want fallback unit legacy-daemon", statusCalls)
	}
	if got := stderr.String(); !strings.Contains(got, "using legacy-daemon") {
		t.Fatalf("stderr = %q, want fallback warning", got)
	}
}

// A service whose configuration does not resolve is a configuration problem for
// every command, not a failed status query.
func TestStatusOfAServiceThatDoesNotResolveExitsConfigInvalid(t *testing.T) {
	global := writeFallbackUnitConfig(t)
	mustWrite(t, filepath.Join(filepath.Dir(global), "services", "orphan.yml"), "name: orphan\nuses: no-such-profile\n")
	for _, command := range []string{commandStatus, commandIsActive} {
		var stderr bytes.Buffer
		app := hermeticApp(t, App{
			LoadConfig: testConfigLoader(t),
			Detector:   fakeBackendDetector{detection: servicemgr.BackendSystemd},
			NewManager: fakeStatusManager(servicemgr.ServiceStatus{Status: servicemgr.StatusActive}, nil),
			Env:        func(string) string { return "" },
			Stdout:     &bytes.Buffer{},
			Stderr:     &stderr,
		})
		code := app.Run(context.Background(), []string{"--config", global, command, "orphan"})
		if code != exitConfigInvalid || !strings.Contains(stderr.String(), "no-such-profile") {
			t.Errorf("%s exit = %d, want %d; stderr=%s", command, code, exitConfigInvalid, stderr.String())
		}
	}
}

// Every single-service command must refuse a missing service name with a usage
// exit and a message that names the command, then print that command's focused
// usage. They share one production path — requireSingleServiceName into
// commandUsageError — except reload, which points at `daemon reload` instead. The
// guard is the first statement of each command, so no backend fakes are needed.
func TestSingleServiceCommandsRequireAService(t *testing.T) {
	tests := []struct {
		command string
		want    string
	}{
		{command: commandStatus, want: "status requires a service name"},
		{command: commandPreflight, want: "preflight requires a service name"},
		{command: commandProcesses, want: "processes requires a service name"},
		{command: commandLocks, want: "locks requires a service name"},
		{command: commandStop, want: "stop requires a service name"},
		{
			command: commandReload,
			want:    "reload requires a service name; use `sermoctl daemon reload` to reload sermod config",
		},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			var stderr bytes.Buffer
			app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &bytes.Buffer{}, Stderr: &stderr})

			code := app.Run(context.Background(), []string{tt.command})
			if code != exitUsage {
				t.Fatalf("Run(%s) exit = %d, want %d", tt.command, code, exitUsage)
			}
			out := stderr.String()
			if !strings.Contains(out, tt.want) {
				t.Fatalf("stderr = %q, want %q", out, tt.want)
			}
			if header := "Command: sermoctl " + tt.command; !strings.Contains(out, header) {
				t.Fatalf("stderr = %q, want the focused usage header %q", out, header)
			}
		})
	}
}

func TestIsActiveInactiveExitOne(t *testing.T) {
	var stdout bytes.Buffer
	app := statusApp(t, servicemgr.ServiceStatus{
		Service: "mysql", Backend: servicemgr.BackendSystemd,
		Unit: "mysql.service", Status: servicemgr.StatusInactive,
	}, nil, &stdout, nil)
	app.FetchDaemonServiceState = func(context.Context, *config.Config, string) (DaemonServiceState, bool) {
		t.Fatal("plain is-active queried the daemon")
		return DaemonServiceState{}, false
	}

	code := app.Run(context.Background(), []string{"is-active", "mysql"})
	if code != exitNotActive || stdout.String() != "inactive\n" {
		t.Fatalf("is-active exit = %d, stdout = %q", code, stdout.String())
	}

	stdout.Reset()
	app.FetchDaemonServiceState = func(context.Context, *config.Config, string) (DaemonServiceState, bool) {
		return DaemonServiceState{State: "starting"}, true
	}
	code = app.Run(context.Background(), []string{"--json", "is-active", "mysql"})
	want := `{"service":"mysql","state":"starting","backend":"systemd","status":"inactive","unit":"mysql.service","paused":false}`
	if code != exitNotActive || strings.TrimSpace(stdout.String()) != want {
		t.Fatalf("JSON is-active exit = %d, stdout = %q", code, stdout.String())
	}
}

func TestIsActiveQuietSuppressesOutput(t *testing.T) {
	var stdout bytes.Buffer
	app := statusApp(t, servicemgr.ServiceStatus{
		Service: "mysql", Backend: servicemgr.BackendSystemd,
		Unit: "mysql.service", Status: servicemgr.StatusInactive,
	}, nil, &stdout, nil)

	code := app.Run(context.Background(), []string{"--quiet", "is-active", "mysql"})
	if code != exitNotActive {
		t.Fatalf("Run() exit = %d, want %d", code, exitNotActive)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
}

// A config that exists but does not load turns a configured alias into a raw
// unit name; say so instead of answering silently. A missing config stays quiet.
func TestIsActiveWarnsWhenExistingConfigDoesNotLoad(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "sermo.yml")
	if err := os.WriteFile(broken, []byte("paths: [unclosed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "broken config", args: []string{"--config", broken, "is-active", "mysql"}, want: "warning: config not loaded, treating mysql as an init unit"},
		{name: "quiet", args: []string{"--quiet", "--config", broken, "is-active", "mysql"}},
		{name: "missing config", args: []string{"--config", filepath.Join(dir, "absent.yml"), "is-active", "mysql"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			app := statusApp(t, servicemgr.ServiceStatus{
				Service: "mysql", Backend: servicemgr.BackendSystemd,
				Unit: "mysql.service", Status: servicemgr.StatusActive,
			}, nil, nil, &stderr)
			app.LoadConfig = testConfigLoader(t)
			if code := app.Run(context.Background(), tc.args); code != exitSuccess {
				t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
			}
			if tc.want == "" && stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want nothing", stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tc.want)
			}
		})
	}
}

func TestStatusQueryErrorExitTwo(t *testing.T) {
	var stderr bytes.Buffer
	app := statusApp(t, servicemgr.ServiceStatus{}, errors.New("boom"), nil, &stderr)

	code := app.Run(context.Background(), []string{"status", "mysql"})
	if code != exitRuntimeError {
		t.Fatalf("Run() exit = %d, want %d", code, exitRuntimeError)
	}
	if !strings.Contains(stderr.String(), "status query failed") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func statusApp(t *testing.T, status servicemgr.ServiceStatus, statusErr error, stdout, stderr *bytes.Buffer) App {
	t.Helper()
	if stdout == nil {
		stdout = &bytes.Buffer{}
	}
	if stderr == nil {
		stderr = &bytes.Buffer{}
	}
	return hermeticApp(t, App{
		Detector: fakeBackendDetector{detection: status.Backend},
		NewManager: func(servicemgr.Backend) (servicemgr.Manager, error) {
			return fakeManager{status: status, err: statusErr}, nil
		},
		LoadConfig: func(string, ...config.Option) (*config.Config, error) {
			return nil, errors.New("no test config")
		},
		Env:    func(string) string { return "" },
		Stdout: stdout,
		Stderr: stderr,
	})
}

type statusUnitRunner struct {
	known string
}

func (r statusUnitRunner) Run(_ context.Context, name string, args ...string) (execx.Result, error) {
	if name == "systemctl" && len(args) == 3 && args[0] == "cat" && args[1] == "--" && args[2] == r.known {
		return execx.Result{ExitCode: 0}, nil
	}
	return execx.Result{ExitCode: 1}, nil
}

type fakeBackendDetector struct {
	detection servicemgr.Backend
	err       error
}

func (d fakeBackendDetector) Detect(context.Context, servicemgr.Backend) (servicemgr.Backend, error) {
	return d.detection, d.err
}

// fakeStatusManager builds a NewManager factory whose manager reports the given
// status and records every Status call into calls.
func fakeStatusManager(status servicemgr.ServiceStatus, calls *[]string) func(servicemgr.Backend) (servicemgr.Manager, error) {
	return func(servicemgr.Backend) (servicemgr.Manager, error) {
		return fakeManager{status: status, statusCalls: calls}, nil
	}
}

type fakeManager struct {
	liveStatus        *servicemgr.Status
	status            servicemgr.ServiceStatus
	err               error
	actionErr         error
	actions           *[]string
	statusCalls       *[]string
	supportsReload    *bool
	supportsReloadErr error
}

func (m fakeManager) Status(_ context.Context, service string) (servicemgr.ServiceStatus, error) {
	if m.statusCalls != nil {
		*m.statusCalls = append(*m.statusCalls, service)
	}
	if m.liveStatus != nil {
		return servicemgr.ServiceStatus{Status: *m.liveStatus}, m.err
	}
	return m.status, m.err
}

func (m fakeManager) Start(_ context.Context, service string) error {
	if m.liveStatus != nil && m.actionErr == nil {
		*m.liveStatus = servicemgr.StatusActive
	}
	return m.record("start", service)
}

func (m fakeManager) Stop(_ context.Context, service string) error {
	if m.liveStatus != nil && m.actionErr == nil {
		*m.liveStatus = servicemgr.StatusInactive
	}
	return m.record("stop", service)
}

func (m fakeManager) Restart(_ context.Context, service string) error {
	return m.record("restart", service)
}

func (m fakeManager) Reload(_ context.Context, service string) error {
	return m.record("reload", service)
}

func (m fakeManager) SupportsReload(_ context.Context, _ string) (bool, error) {
	if m.supportsReload != nil {
		return *m.supportsReload, m.supportsReloadErr
	}
	return true, m.supportsReloadErr
}

func (m fakeManager) ResetState(_ context.Context, service string) error {
	return m.record("reset", service)
}

func (m fakeManager) record(action, service string) error {
	if m.actions != nil {
		*m.actions = append(*m.actions, action+" "+service)
	}
	return m.actionErr
}

// TestDaemonReloadNoPid exercises the error path for sermoctl daemon reload when no
// sermod pidfile or live process can be found. It proves the command is
// wired and uses the loaded config's runtime dir for pidfile discovery.
func TestDaemonReloadNoPid(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	// Minimal valid global config with a runtime under the temp dir (no pidfile will exist).
	minCfg := []byte("engine:\n  runtime: " + tmp + "\ndefaults:\n  policy:\n    cooldown: 5m\n")
	if err := os.WriteFile(cfgPath, minCfg, 0o644); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	app := hermeticApp(t, App{
		LoadConfig: testConfigLoader(t),
		Stderr:     &stderr,
		Stdout:     &bytes.Buffer{},
		// Hermetic discovery: no absolute fallbacks and a name probe that finds
		// nothing, so reload reliably reports "could not find" rather than picking
		// up a sermod daemon that happens to run on the host.
		FindPID:          func(string) ([]int, error) { return nil, nil },
		pidfileFallbacks: []string{},
	})

	code := app.Run(context.Background(), []string{"--config", cfgPath, "daemon", "reload"})
	if code != exitRuntimeError {
		t.Fatalf("daemon reload exit = %d, want %d", code, exitRuntimeError)
	}
	out := stderr.String()
	if !strings.Contains(out, "could not find") {
		t.Fatalf("stderr did not report pid lookup failure: %q", out)
	}
}

func TestDaemonReloadPidfileCandidatesPreserveOrderWithoutDuplicates(t *testing.T) {
	primary := "/run/sermo/sermod.pid"
	fallback := "/run/sermo-alt/sermod.pid"
	want := []string{primary, fallback}
	got := daemonReloadPidfileCandidates(primary, []string{primary, fallback, primary})
	if !slices.Equal(got, want) {
		t.Fatalf("daemonReloadPidfileCandidates() = %v, want %v", got, want)
	}
	if got := daemonReloadPidfileCandidates("", []string{primary, ""}); !slices.Equal(got, []string{primary}) {
		t.Fatalf("empty primary/fallback entries = %v, want %v", got, []string{primary})
	}
}

func TestEventsList(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var gotService string
	var gotLimit int
	cfg := &config.Config{}
	loadCalls := 0
	sample := []web.Event{
		{Time: "2026-06-13T10:05:00Z", Service: "web", Kind: "action", Action: "restart", Status: "ok", Message: "restarted"},
		{Time: "2026-06-13T10:00:00Z", Watch: "storage-root", Kind: "alert", Message: "high usage"},
		{Time: "2026-06-13T09:58:00Z", App: "salt-minion", Kind: "firing", Message: "error: cancelled"},
		{Time: "2026-06-13T09:55:00Z", Service: "web", Kind: "recovered", Rule: "alert-if-memory-high", Message: "rule condition recovered"},
	}
	app := hermeticApp(t, App{
		LoadConfig: func(string, ...config.Option) (*config.Config, error) { loadCalls++; return cfg, nil },
		FetchEvents: func(ctx context.Context, loaded *config.Config, service string, limit int) ([]web.Event, error) {
			if loaded != cfg {
				t.Fatal("fetch did not receive command configuration")
			}
			gotService = service
			gotLimit = limit
			return sample, nil
		},
		Stdout: &stdout,
		Stderr: &stderr,
		Stdin:  strings.NewReader(""),
	})

	// global list
	code := app.runEvents(context.Background(), options{args: nil, json: false})
	if code != exitSuccess {
		t.Fatalf("events list exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "web") || !strings.Contains(out, "storage-root") || !strings.Contains(out, "Restart completed") {
		t.Fatalf("events list output missing data:\n%s", out)
	}
	// An app event's target is the app name, never the "-" placeholder.
	if !strings.Contains(out, "salt-minion") {
		t.Fatalf("events list must show the app as target:\n%s", out)
	}
	// The rule column disambiguates several rules of one service recovering in
	// the same cycle (they used to render as identical rows).
	if !strings.Contains(out, "RULE") || !strings.Contains(out, "alert-if-memor") {
		t.Fatalf("events list must show the rule column:\n%s", out)
	}
	if gotService != "" || gotLimit != defaultEventsListLimit {
		t.Fatalf("events list query = (%q, %d), want (%q, %d)", gotService, gotLimit, "", defaultEventsListLimit)
	}

	// json
	stdout.Reset()
	code = app.runEvents(context.Background(), options{args: []string{"web"}, eventLimit: 7, json: true})
	if code != exitSuccess {
		t.Fatalf("events json exit=%d", code)
	}
	if !strings.Contains(stdout.String(), `"service":"web"`) {
		t.Fatalf("json events missing service: %s", stdout.String())
	}
	if gotService != "web" || gotLimit != 7 {
		t.Fatalf("events json query = (%q, %d), want (%q, %d)", gotService, gotLimit, "web", 7)
	}
	if loadCalls != 2 {
		t.Fatalf("config loads for two commands = %d, want 2", loadCalls)
	}
}

func TestEventActivityClear(t *testing.T) {
	cutoff := time.Date(2026, 6, 13, 10, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		args    []string
		before  time.Time // expected cutoff passed to PruneEvents (zero => none)
		ret     int
		wantOut string
	}{
		{"events", []string{"events", "clear"}, time.Time{}, 3, "cleared 3 events\n"},
		{"activity", []string{"activity", "clear"}, time.Time{}, 4, "cleared 4 activity entries\n"},
		{"activity before", []string{"activity", "clear", "--before", cutoff.Format(time.RFC3339)}, cutoff, 2, "cleared 2 activity entries before 2026-06-13T10:30:00Z\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			called := false
			app := hermeticApp(t, App{
				Env:        func(string) string { return "" },
				LoadConfig: func(string, ...config.Option) (*config.Config, error) { return &config.Config{}, nil },
				PruneEvents: func(_ context.Context, _ *config.Config, before time.Time) (int, error) {
					called = true
					if !before.Equal(tc.before) {
						t.Fatalf("before = %v, want %v", before, tc.before)
					}
					return tc.ret, nil
				},
				Stdout: &stdout,
				Stderr: &stderr,
				Stdin:  strings.NewReader(""),
			})
			code := app.Run(context.Background(), tc.args)
			if code != exitSuccess {
				t.Fatalf("%v exit=%d stderr=%s", tc.args, code, stderr.String())
			}
			if !called {
				t.Fatal("clear did not prune events")
			}
			if got := stdout.String(); got != tc.wantOut {
				t.Fatalf("output = %q, want %q", got, tc.wantOut)
			}
		})
	}
}

func TestActivityRequiresClear(t *testing.T) {
	var stderr bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &bytes.Buffer{}, Stderr: &stderr})
	code := app.Run(context.Background(), []string{"activity"})
	if code != exitUsage {
		t.Fatalf("activity without clear exit=%d, want %d", code, exitUsage)
	}
	if !strings.Contains(stderr.String(), "activity supports only") {
		t.Fatalf("activity usage error missing detail: %q", stderr.String())
	}
}
