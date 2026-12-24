package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sermoapp "sermo/internal/app"
	"sermo/internal/config"
	"sermo/internal/web"
)

// runMetricsAgainst runs `sermoctl metrics` against a daemon that serves handler.
func runMetricsAgainst(t *testing.T, handler http.HandlerFunc, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	defer srv.Close()
	_, _, cfg := daemonAPITestConfig(t, srv.URL, "web:\n  address: HOST\n  port: PORT\n")
	var out, errOut bytes.Buffer
	app := hermeticApp(t, App{
		Env:        func(string) string { return "" },
		Stdout:     &out,
		Stderr:     &errOut,
		LoadConfig: func(string, ...config.Option) (*config.Config, error) { return cfg, nil },
	})
	code = app.Run(context.Background(), append([]string{commandMetrics}, args...))
	return code, out.String(), errOut.String()
}

func TestMetricsPrintsTheDaemonsView(t *testing.T) {
	code, stdout, stderr := runMetricsAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case web.APIPathServices:
			writeDaemonAPITestJSON(w, []web.Service{
				{
					Name: "db", State: sermoapp.TargetStateWarning, Enabled: true, Monitored: true,
					Unit: "db.service", RestartHeldBy: "a backup runs", StartedAt: "2026-01-02T03:04:05Z",
					RSS: 3 << 30, FDs: 42, Threads: 7, CPU: 12.5, CPUReady: true,
				},
				{Name: "off", State: sermoapp.TargetStateDisabled},
			})
		case web.APIPathWatches:
			writeDaemonAPITestJSON(w, []web.Watch{
				{Name: "a \"b\"\\c\nd", State: sermoapp.TargetStateFailed, Summary: "disk /srv is full", Alarm: web.WatchAlarm{Active: true}},
				{Name: "load", State: sermoapp.TargetStateOK},
			})
		default:
			http.NotFound(w, r)
		}
	})
	if code != exitSuccess || stderr != "" {
		t.Fatalf("metrics exit = %d, stderr = %q", code, stderr)
	}
	var samples []string
	described := map[string]int{}
	for line := range strings.Lines(stdout) {
		line = strings.TrimSuffix(line, "\n")
		if fields := strings.Fields(line); fields[0] == "#" {
			described[fields[1]+" "+fields[2]]++
			continue
		}
		samples = append(samples, line)
	}
	want := []string{
		`sermo_service_state{service="db",state="warning"} 1`,
		`sermo_service_state{service="off",state="disabled"} 1`,
		`sermo_service_needs_attention{service="db"} 1`,
		`sermo_service_needs_attention{service="off"} 0`,
		`sermo_service_monitored{service="db"} 1`,
		`sermo_service_monitored{service="off"} 0`,
		`sermo_service_start_time_seconds{service="db"} 1767323045`,
		`sermo_service_resident_memory_bytes{service="db"} 3221225472`,
		`sermo_service_open_fds{service="db"} 42`,
		`sermo_service_threads{service="db"} 7`,
		`sermo_service_cpu_ratio{service="db"} 0.125`,
		`sermo_watch_state{watch="a \"b\"\\c\nd",state="failed"} 1`,
		`sermo_watch_state{watch="load",state="ok"} 1`,
		`sermo_watch_alarm{watch="a \"b\"\\c\nd"} 1`,
		`sermo_watch_alarm{watch="load"} 0`,
	}
	if got := strings.Join(samples, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("samples:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
	for _, sample := range samples {
		name, _, _ := strings.Cut(sample, "{")
		if described["HELP "+name] != 1 || described["TYPE "+name] != 1 {
			t.Errorf("%s has %d HELP and %d TYPE lines, want one of each", name, described["HELP "+name], described["TYPE "+name])
		}
	}
}

func TestMetricsLeavesOutWhatTheDaemonDoesNotGive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		args    []string
		code    int
		stdout  string // a part of the only metrics printed; empty means none
		stderr  string
	}{
		{
			name: "watches fail",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != web.APIPathServices {
					http.Error(w, "broken", http.StatusInternalServerError)
					return
				}
				writeDaemonAPITestJSON(w, []web.Service{{Name: "db", State: sermoapp.TargetStateMonitored}})
			},
			stdout: "sermo_service_",
			stderr: "warning: metrics without watches: daemon answered 500 broken",
		},
		{
			name: "services are not JSON",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != web.APIPathWatches {
					return
				}
				writeDaemonAPITestJSON(w, []web.Watch{{Name: "load", State: sermoapp.TargetStateOK}})
			},
			stdout: "sermo_watch_",
			stderr: "warning: metrics without services: decode daemon API response for " + web.APIPathServices,
		},
		{
			name:    "no credential",
			handler: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "unauthorized", http.StatusUnauthorized) },
			code:    exitRuntimeError,
			stderr:  "metrics failed: daemon answered 401 unauthorized" + daemonWebAuthHint,
		},
		{
			name:    "daemon does not answer in time",
			handler: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
			args:    []string{"--timeout", "50ms"},
			code:    exitRuntimeError,
			stderr:  "metrics failed: ",
		},
		{
			name:    "nothing configured",
			handler: func(w http.ResponseWriter, _ *http.Request) { writeDaemonAPITestJSON(w, []any{}) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runMetricsAgainst(t, tc.handler, tc.args...)
			if code != tc.code {
				t.Errorf("exit = %d, want %d", code, tc.code)
			}
			if tc.stderr == "" && stderr != "" || !strings.Contains(stderr, tc.stderr) {
				t.Errorf("stderr = %q, want %q", stderr, tc.stderr)
			}
			if tc.stdout == "" && stdout != "" {
				t.Errorf("stdout = %q, want none", stdout)
			}
			for line := range strings.Lines(stdout) {
				if !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, tc.stdout) {
					t.Errorf("unexpected line %q", line)
				}
			}
			if !strings.Contains(stdout, tc.stdout) {
				t.Errorf("stdout = %q, want %s metrics", stdout, tc.stdout)
			}
		})
	}
}

func TestMetricsRefusesArgumentsAndJSON(t *testing.T) {
	for _, arg := range []string{"db", "--json"} {
		code, stdout, stderr := runMetricsAgainst(t, http.NotFound, arg)
		if code != exitUsage || stdout != "" || !strings.Contains(stderr, "usage error: metrics ") {
			t.Errorf("metrics %s: exit = %d, stdout = %q, stderr = %q", arg, code, stdout, stderr)
		}
	}
}
