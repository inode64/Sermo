package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"sermo/internal/execx"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
)

func writeProcessConfig(t *testing.T, pidfile string) string {
	t.Helper()
	global := writeServiceConfig(t, servicesDirGlobal, map[string]string{
		"services/mysql-main.yml": `
name: mysql-main
service: mysql
pidfile: ` + pidfile + `
`,
	})
	return global
}

func TestProcessesUsesSelectorsAndReports(t *testing.T) {
	global := writeProcessConfig(t, "/run/mysqld/mysqld.pid")

	var gotSelectors []process.Selector
	var stdout bytes.Buffer
	app := hermeticApp(t, App{
		Env:    func(string) string { return "" },
		Stdout: &stdout,
		Stderr: &bytes.Buffer{},
		Discover: func(sel []process.Selector) ([]process.Process, []string) {
			gotSelectors = sel
			return []process.Process{
				{PID: 100, PPID: 1, User: "mysql", UID: 110, Exe: "/usr/sbin/mysqld", ExeOK: true, Role: "pidfile", Source: "pidfile"},
				{PID: 200, PPID: 100, UID: 110, ExeOK: false, Cmdline: []string{"/usr/sbin/apache2", "-D", "INFO"}, Source: "child"},
			}, nil
		},
	})

	code := app.Run(context.Background(), []string{"--config", global, "processes", "mysql-main"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	if len(gotSelectors) != 1 || gotSelectors[0].Type != process.SelectorPidfile || len(gotSelectors[0].Paths) != 1 || gotSelectors[0].Paths[0] != "/run/mysqld/mysqld.pid" {
		t.Fatalf("selectors passed to Discover = %+v", gotSelectors)
	}
	out := stdout.String()
	if !strings.Contains(out, "pid=100 ppid=1 user=mysql exe=/usr/sbin/mysqld source=pidfile role=pidfile") {
		t.Fatalf("stdout missing main process line:\n%s", out)
	}
	if !strings.Contains(out, `pid=200 ppid=100 user=unknown cmd="/usr/sbin/apache2 -D INFO" source=child`) {
		t.Fatalf("stdout missing child line with command fallback:\n%s", out)
	}
}

func TestProcessesJSON(t *testing.T) {
	global := writeProcessConfig(t, "/run/x.pid")
	var stdout bytes.Buffer
	app := hermeticApp(t, App{
		Env:    func(string) string { return "" },
		Stdout: &stdout,
		Stderr: &bytes.Buffer{},
		Discover: func([]process.Selector) ([]process.Process, []string) {
			return []process.Process{{PID: 100, Source: "pidfile"}}, nil
		},
	})
	code := app.Run(context.Background(), []string{"--config", global, "--json", "processes", "mysql-main"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	var got struct {
		Service   string `json:"service"`
		Processes []struct {
			PID int `json:"pid"`
		} `json:"processes"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("json: %v (out=%s)", err, stdout.String())
	}
	if got.Service != "mysql-main" || len(got.Processes) != 1 || got.Processes[0].PID != 100 {
		t.Fatalf("unexpected JSON: %+v", got)
	}
}

func TestProcessesNoResults(t *testing.T) {
	for _, tc := range []struct {
		name      string
		service   string
		wantExit  int
		useStderr bool
		wantMsg   string
	}{
		{"none found", "mysql-main", exitSuccess, false, "no processes found for mysql-main"},
		{"unknown service", "nope", exitRuntimeError, true, "unknown service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global := writeProcessConfig(t, "/run/x.pid")
			var stdout, stderr bytes.Buffer
			app := hermeticApp(t, App{
				Env:      func(string) string { return "" },
				Stdout:   &stdout,
				Stderr:   &stderr,
				Discover: func([]process.Selector) ([]process.Process, []string) { return nil, nil },
			})
			code := app.Run(context.Background(), []string{"--config", global, "processes", tc.service})
			if code != tc.wantExit {
				t.Fatalf("Run() exit = %d, want %d", code, tc.wantExit)
			}
			out := stdout.String()
			if tc.useStderr {
				out = stderr.String()
			}
			if !strings.Contains(out, tc.wantMsg) {
				t.Fatalf("output = %q, want %q", out, tc.wantMsg)
			}
		})
	}
}

// Without the init backend the listing would lack what only it reports, and read
// as a stopped service.
func TestProcessesFailsWithoutItsBackend(t *testing.T) {
	global := writeProcessConfig(t, "/run/x.pid")
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{
		Detector: fakeBackendDetector{err: context.DeadlineExceeded},
		Env:      func(string) string { return "" },
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	code := app.Run(t.Context(), []string{"--config", global, "processes", "mysql-main"})
	if code != exitRuntimeError || !strings.Contains(stderr.String(), "backend detection failed: context deadline exceeded") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q; want the backend failure", code, stdout.String(), stderr.String())
	}
}

func TestProcessesUsesSystemdMainPIDWhenPidfileMissing(t *testing.T) {
	global := writeProcessConfig(t, "/run/missing-node-exporter.pid")
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{
		Detector: fakeBackendDetector{detection: servicemgr.BackendSystemd},
		Runner:   processSystemdRunner{pid: os.Getpid()},
		Env:      func(string) string { return "" },
		Stdout:   &stdout,
		Stderr:   &stderr,
	})

	code := app.Run(context.Background(), []string{"--config", global, "processes", "mysql-main"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d; stderr=%s", code, exitSuccess, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "pid="+strconv.Itoa(os.Getpid())+" ") || !strings.Contains(out, "source=backend") {
		t.Fatalf("stdout = %q, want current pid from backend", out)
	}
	if strings.Contains(stderr.String(), "pidfile") {
		t.Fatalf("stderr = %q, want no pidfile warning", stderr.String())
	}
}

type processSystemdRunner struct {
	pid int
}

func (r processSystemdRunner) Run(_ context.Context, name string, args ...string) (execx.Result, error) {
	if name != "systemctl" {
		return execx.Result{}, nil
	}
	joined := strings.Join(args, " ")
	switch {
	case strings.HasPrefix(joined, "cat "):
		return execx.Result{Stdout: "[Service]\nExecStart=/bin/sleep infinity\n"}, nil
	case strings.Contains(joined, "-p MainPID,ControlGroup"):
		return execx.Result{Stdout: "MainPID=" + strconv.Itoa(r.pid) + "\nControlGroup=\n"}, nil
	case strings.Contains(joined, "-p ControlGroup"):
		return execx.Result{Stdout: "\n"}, nil
	case strings.Contains(joined, "-p MainPID"):
		return execx.Result{Stdout: strconv.Itoa(r.pid) + "\n"}, nil
	default:
		return execx.Result{Stdout: "\n"}, nil
	}
}

// Exercises the real OS discoverer end to end through a pidfile pointing at the
// running test process.
func TestProcessesRealPidfileSelf(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "self.pid")
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	global := writeProcessConfig(t, pidfile)

	var stdout bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &bytes.Buffer{}})
	code := app.Run(context.Background(), []string{"--config", global, "processes", "mysql-main"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	if !strings.Contains(stdout.String(), "pid="+strconv.Itoa(os.Getpid())+" ") {
		t.Fatalf("stdout did not include self pid:\n%s", stdout.String())
	}
}

// A libvirt domain is no init unit: the control group of the process its
// selector names, which is never the domain's, must not drop it from the list.
func TestProcessesOfAGuestIgnoresUnitOwnership(t *testing.T) {
	self, ok := process.OSReader{}.Identity(os.Getpid())
	if !ok || !self.ExeOK {
		t.Fatalf("own identity = %+v, want a readable executable", self)
	}
	global := writeServiceConfig(t, servicesDirGlobal, map[string]string{
		"services/vm.yml": fmt.Sprintf("name: vm\ncontrol: { type: libvirt, domain: web01 }\nprocesses:\n  main: { exe: %q, user: %q }\n",
			self.Exe, strconv.FormatUint(uint64(self.UID), 10)),
	})
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{
		Detector: fakeBackendDetector{detection: servicemgr.BackendSystemd},
		Env:      func(string) string { return "" },
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	if code := app.Run(t.Context(), []string{"--config", global, "processes", "vm"}); code != exitSuccess {
		t.Fatalf("Run() exit = %d; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "pid="+strconv.Itoa(self.PID)+" ") {
		t.Fatalf("stdout = %q, want the process the selector names; stderr=%s", stdout.String(), stderr.String())
	}
}
