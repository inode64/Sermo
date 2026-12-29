package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"sermo/internal/web"
)

// controlTestDaemon serves the generation HEAD and the session inventory, and
// answers every control POST with one result, recording its path and query.
type controlTestDaemon struct {
	mu     sync.Mutex
	posts  []string
	status int
	result web.ActionResult
}

func (d *controlTestDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodHead && r.URL.Path == web.APIPathWatches:
		w.Header().Set(web.HeaderGeneration, "7")
	case r.Method == http.MethodGet && r.URL.Path == web.APIPathSessions:
		writeDaemonAPITestJSON(w, controlTestInventory())
	case r.Method == http.MethodPost:
		if r.Header.Get(web.HeaderCSRF) == "" || r.Header.Get(web.HeaderGeneration) != "7" {
			http.Error(w, "missing mutation headers", http.StatusPreconditionRequired)
			return
		}
		d.mu.Lock()
		d.posts = append(d.posts, r.URL.RequestURI())
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(d.status)
		_ = json.NewEncoder(w).Encode(d.result)
	default:
		http.NotFound(w, r)
	}
}

func (d *controlTestDaemon) requests() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.posts)
}

func controlTestInventory() web.SessionInventory {
	return web.SessionInventory{
		Sources: []web.SessionSource{
			{Kind: web.SessionKindSSH, Service: "sshd", State: web.SessionSourcePartial, Issues: []web.SessionIssue{
				{User: "ops", Terminal: "pts/4", PID: 900, StartTicks: 90, CanClose: true, ManagedByLogind: true},
			}},
			{Kind: web.SessionKindTmux, Service: "shell", Check: "tmux", State: web.SessionSourceAvailable},
			{Kind: web.SessionKindTmux, Service: "shell", Check: "idle-tmux", State: web.SessionSourceAvailable, CanCloseEmpty: true},
		},
		SSH: []web.SSHSession{
			{Service: "sshd", User: "root", Terminal: "pts/0", PID: 812, StartTicks: 81, CanClose: true},
			{Service: "sshd", User: "root", Terminal: "pts/1", PID: 813, StartTicks: 82},
		},
		Terminal: []web.TerminalSession{
			{Service: "shell", Check: "tmux", Multiplexer: web.SessionKindTmux, Name: "build", User: "ops", Identity: "gen:1", CanClose: true},
			{Service: "shell", Check: "tmux", Multiplexer: web.SessionKindTmux, Name: "shared", User: "ops", Identity: "gen:2", CanClose: true},
			{Service: "shell", Check: "tmux", Multiplexer: web.SessionKindTmux, Name: "shared", User: "dev", Identity: "gen:3", CanClose: true},
		},
		SMB: []web.SMBSession{
			{PID: 4100, StartTicks: 41, User: "anna", Client: "192.0.2.7", Identity: "generation:4100", Service: "smb", Check: "smb-sessions", CanClose: true},
		},
	}
}

func controlTestApp(t *testing.T, daemon http.Handler) (App, *bytes.Buffer, *bytes.Buffer, string) {
	t.Helper()
	srv := httptest.NewServer(daemon)
	t.Cleanup(srv.Close)
	root, global, _ := daemonAPITestConfig(t, srv.URL, `
web:
  address: HOST
  port: PORT
paths:
  services: [SERVICES]
defaults:
  policy: { cooldown: 5m }
watches:
  storage-data:
    check: { type: storage, path: /srv/data, free_pct: { op: "<", value: 10 } }
    then: { expand: { by: 5G } }
    expand_control: { max: 50G }
  mysql-replication:
    check: { type: replication, user: root }
    replication_control: { start: true }
  mount-backup:
    check: { type: storage, path: /mnt/backup, mounted: true }
    mount: {}
`)
	servicesDir := filepath.Join(root, "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sshd", "shell", "smb"} {
		mustWrite(t, filepath.Join(servicesDir, name+".yml"), "name: "+name+"\nservice: "+name+".service\n")
	}
	mustWrite(t, filepath.Join(servicesDir, "exim.yml"), "name: exim\nservice: exim.service\nbuttons:\n  flush-queue: { command: [/usr/sbin/exim, -qff] }\n")
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, LoadConfig: testConfigLoader(t), Stdout: &stdout, Stderr: &stderr})
	return app, &stdout, &stderr, global
}

// Each dashboard control has its command: sermoctl names the target, sends the
// identity the daemon listed, and leaves the decision to the daemon.
func TestDaemonControlsPostTheDashboardRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"expand by then.expand.by", []string{"watch", "expand", "storage-data"}, web.WatchExpandPath("storage-data", "")},
		{"expand by a chosen size", []string{"watch", "expand", "storage-data", "--by", "20G"}, web.WatchExpandPath("storage-data", "20G")},
		{"replication start", []string{"watch", "replication-start", "mysql-replication"}, web.WatchReplicationStartPath("mysql-replication")},
		{"mount alert by name", []string{"mount", "alert", "mount-backup"}, web.MountAlertPath("mount-backup")},
		{"mount alert by path", []string{"mount", "alert", "/mnt/backup"}, web.MountAlertPath("mount-backup")},
		{"button", []string{"button", "exim", "flush-queue"}, web.ServiceButtonPath("exim", "flush-queue")},
		{"attributed SSH session", []string{"sessions", "close", "sshd", "ssh", "812"}, web.SSHSessionClosePath("sshd", 812, 81, "pts/0", false)},
		{"unattributed SSH terminal", []string{"sessions", "close", "sshd", "ssh", "900"}, web.SSHSessionClosePath("sshd", 900, 90, "pts/4", true)},
		{"SMB connection", []string{"sessions", "close", "smb", "smb", "smb-sessions", "4100"}, web.SMBSessionClosePath(controlTestInventory().SMB[0])},
		{"terminal session", []string{"sessions", "close", "shell", "terminal", "tmux", "build"}, web.TerminalSessionClosePath(controlTestInventory().Terminal[0])},
		{"empty tmux server", []string{"sessions", "close-empty", "shell", "idle-tmux"}, web.EmptyTerminalSessionClosePath("shell", "idle-tmux")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := &controlTestDaemon{status: http.StatusOK, result: web.ActionResult{OK: true, Message: "done"}}
			app, stdout, stderr, global := controlTestApp(t, daemon)
			if code := app.Run(context.Background(), append([]string{"--config", global}, tc.args...)); code != exitSuccess {
				t.Fatalf("%v exit = %d, stderr=%q", tc.args, code, stderr.String())
			}
			if got := daemon.requests(); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("requests = %q, want %q", got, tc.want)
			}
			if !strings.HasPrefix(stdout.String(), cliTextOK+" ") || !strings.HasSuffix(stdout.String(), ": done\n") {
				t.Fatalf("stdout = %q", stdout.String())
			}
		})
	}
}

func TestDaemonControlRefusalExitsBlocked(t *testing.T) {
	daemon := &controlTestDaemon{status: http.StatusConflict, result: web.ActionResult{OK: false, Message: "expand size 60G is over the 50 GiB expand_control.max"}}
	app, stdout, _, global := controlTestApp(t, daemon)
	if code := app.Run(context.Background(), []string{"--config", global, "--json", "watch", "expand", "storage-data", "--by", "60G"}); code != exitBlocked {
		t.Fatalf("exit = %d, want %d", code, exitBlocked)
	}
	var got map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", stdout.String(), err)
	}
	if got[cliJSONKeyWatch] != "storage-data" || got[cliJSONKeyBy] != "60G" || got[cliJSONKeyOK] != false ||
		!strings.Contains(got[cliJSONKeyMessage].(string), "expand_control.max") {
		t.Fatalf("json = %v", got)
	}
}

// A target the inventory does not list as closable, an ambiguous name or a
// malformed request is refused before anything reaches the daemon.
func TestDaemonControlsRefuseUnlistedTargets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantExit int
		want     string
	}{
		{"SSH row without identity", []string{"sessions", "close", "sshd", "ssh", "813"}, exitRuntimeError, "cannot be closed"},
		{"SSH pid not listed", []string{"sessions", "close", "sshd", "ssh", "999"}, exitRuntimeError, "no SSH session the daemon lists"},
		{"ambiguous terminal name", []string{"sessions", "close", "shell", "terminal", "tmux", "shared"}, exitRuntimeError, "2 terminal sessions"},
		{"source with sessions", []string{"sessions", "close-empty", "shell", "tmux"}, exitRuntimeError, "cannot be closed as empty"},
		{"unknown session kind", []string{"sessions", "close", "sshd", "rdp", "1"}, exitUsage, `unknown session kind "rdp"`},
		{"SSH with a check", []string{"sessions", "close", "sshd", "ssh", "x", "1"}, exitUsage, "sessions close requires"},
		{"invalid pid", []string{"sessions", "close", "smb", "smb", "smb-sessions", "worker"}, exitUsage, `invalid pid "worker"`},
		{"unitless --by", []string{"watch", "expand", "storage-data", "--by", "20"}, exitUsage, "must be a positive size"},
		{"--by on another subcommand", []string{"watch", "probe", "storage-data", "--by", "20G"}, exitUsage, "--by is only supported by watch expand"},
		{"--by on another command", []string{"status", "sshd", "--by", "20G"}, exitUsage, "--by is only supported by watch expand"},
		{"unknown watch", []string{"watch", "expand", "storage-ghost"}, exitRuntimeError, `unknown watch "storage-ghost"`},
		{"probe without a name", []string{"watch", "probe"}, exitUsage, "watch probe requires exactly one watch name"},
		{"probe unknown watch", []string{"watch", "probe", "ghost"}, exitRuntimeError, `unknown host watch "ghost"`},
		{"pause two arrays", []string{"watch", "pause", "one", "two"}, exitUsage, "watch pause requires exactly one watch name"},
		{"resume unknown watch", []string{"watch", "resume", "ghost"}, exitRuntimeError, `unknown host watch "ghost"`},
		{"mount without a mount block", []string{"mount", "alert", "storage-data"}, exitRuntimeError, "has no mount block"},
		{"unknown service button", []string{"button", "ghost", "flush-queue"}, exitRuntimeError, "ghost"},
		{"unknown button", []string{"button", "exim", "nope"}, exitRuntimeError, `service "exim" has no button "nope" configured`},
		{"button without its name", []string{"button", "exim"}, exitUsage, "button requires SERVICE BUTTON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := &controlTestDaemon{status: http.StatusOK, result: web.ActionResult{OK: true}}
			app, stdout, stderr, global := controlTestApp(t, daemon)
			code := app.Run(context.Background(), append([]string{"--config", global}, tc.args...))
			if code != tc.wantExit {
				t.Fatalf("%v exit = %d, want %d; stderr=%q", tc.args, code, tc.wantExit, stderr.String())
			}
			if out := stdout.String() + stderr.String(); !strings.Contains(out, tc.want) {
				t.Fatalf("output = %q, want %q", out, tc.want)
			}
			if got := daemon.requests(); len(got) != 0 {
				t.Fatalf("refused command posted %q", got)
			}
		})
	}
}
