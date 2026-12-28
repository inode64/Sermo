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

	"sermo/internal/locks"
	"sermo/internal/state"
)

// selfStartTicks returns this process's start time so a fixture can name the
// running test binary as a live, non-reused lock owner.
func selfStartTicks(t *testing.T) uint64 {
	t.Helper()
	ticks, ok := locks.OSProcessProber{}.StartTicks(os.Getpid())
	if !ok {
		t.Skip("cannot read /proc start ticks on this host")
	}
	return ticks
}

// writeLocksConfig builds a config whose runtime points at root, and returns the
// global config path plus the locks directory.
func writeLocksConfig(t *testing.T, root string) (string, string) {
	t.Helper()
	global := filepath.Join(root, "sermo.yml")
	mustWrite(t, global, `
engine:
  runtime: `+root+`/run
  state: `+root+`/state
paths:
  services: [ `+root+`/services ]

defaults:
  policy:
    cooldown: 5m
`)
	mustWrite(t, filepath.Join(root, "services", "mysql.yml"), "name: mysql\nservice: mysql\n")
	return global, locks.RuntimeLocksDir(filepath.Join(root, "run"))
}

func writeLockFixture(t *testing.T, dir, fileName string, payload map[string]any) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, fileName), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLocksReports(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lockFile string
		fixture  map[string]any
		want     []string
	}{
		{
			name:     "active",
			lockFile: "mysql\\backup.lock",
			fixture: map[string]any{
				"service":           "mysql",
				"name":              "backup",
				"reason":            "backup mysql",
				"owner_pid":         os.Getpid(),
				"owner_start_ticks": selfStartTicks(t),
				"expires_at":        time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			},
			want: []string{"mysql.backup active", `reason="backup mysql"`},
		},
		{
			name:     "expired",
			lockFile: "mysql.lock",
			fixture: map[string]any{
				"service":    "mysql",
				"owner_pid":  os.Getpid(),
				"expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
			},
			want: []string{"mysql expired"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			global, locksDir := writeLocksConfig(t, root)
			writeLockFixture(t, locksDir, tc.lockFile, tc.fixture)

			var stdout bytes.Buffer
			app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &bytes.Buffer{}})
			code := app.Run(context.Background(), []string{"--config", global, "locks", "mysql"})
			if code != exitSuccess {
				t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
			}
			out := stdout.String()
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Fatalf("stdout = %q, want %q", out, want)
				}
			}
		})
	}
}

func TestLocksNoneFound(t *testing.T) {
	root := t.TempDir()
	global, _ := writeLocksConfig(t, root)

	var stdout bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &bytes.Buffer{}})
	code := app.Run(context.Background(), []string{"--config", global, "locks", "mysql"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}
	if !strings.Contains(stdout.String(), "no named runtime locks for mysql") {
		t.Fatalf("stdout = %q, want no-locks message", stdout.String())
	}
}

func TestLocksJSON(t *testing.T) {
	root := t.TempDir()
	global, locksDir := writeLocksConfig(t, root)
	writeLockFixture(t, locksDir, "mysql.lock", map[string]any{
		"service":           "mysql",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": selfStartTicks(t),
		"expires_at":        time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})

	var stdout bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &bytes.Buffer{}})
	code := app.Run(context.Background(), []string{"--config", global, "--json", "locks", "mysql"})
	if code != exitSuccess {
		t.Fatalf("Run() exit = %d, want %d", code, exitSuccess)
	}

	var got struct {
		Service string `json:"service"`
		Locks   []struct {
			State string `json:"state"`
		} `json:"locks"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("json: %v (out=%s)", err, stdout.String())
	}
	if got.Service != "mysql" || len(got.Locks) != 1 || got.Locks[0].State != "active" {
		t.Fatalf("unexpected JSON: %+v", got)
	}
}

func runLockCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr})
	code := app.Run(context.Background(), args)
	return code, stdout.String(), stderr.String()
}

func TestLockAcquireListRelease(t *testing.T) {
	root := t.TempDir()
	global, _ := writeLocksConfig(t, root)

	code, out, _ := runLockCLI(t, "--config", global, "lock", "acquire", "mysql", "--name", "backup", "--reason", "nightly", "--ttl", "1h")
	if code != exitSuccess || !strings.Contains(out, "acquired") {
		t.Fatalf("lock acquire: code=%d out=%q", code, out)
	}

	code, out, _ = runLockCLI(t, "--config", global, "locks", "mysql")
	if code != exitSuccess || !strings.Contains(out, "mysql.backup active") {
		t.Fatalf("locks after acquire: code=%d out=%q", code, out)
	}

	code, out, errOut := runLockCLI(t, "--config", global, "lock", "release", "mysql", "--name", "backup")
	if code != exitSuccess || !strings.Contains(out, "released mysql.backup") || errOut != "" {
		t.Fatalf("lock release: code=%d out=%q stderr=%q", code, out, errOut)
	}
	// The release leaves the activity row the dashboard's release leaves.
	assertLastEvent(t, filepath.Join(root, "state"), state.EventRecord{Service: "mysql", Kind: "action", Rule: "backup",
		Action: "release-lock", Status: "ok", Message: "released runtime lock mysql.backup"})

	code, out, _ = runLockCLI(t, "--config", global, "locks", "mysql")
	if code != exitSuccess || !strings.Contains(out, "no named runtime locks") {
		t.Fatalf("locks after release: code=%d out=%q", code, out)
	}
}

// A lock on a mistyped service protects nothing; refuse it instead of
// reporting success.
func TestLockRejectsUnknownService(t *testing.T) {
	root := t.TempDir()
	global, locksDir := writeLocksConfig(t, root)
	marker := filepath.Join(root, "ran")
	for _, args := range [][]string{
		{"lock", "acquire", "mysqll", "--reason", "x", "--ttl", "1h"},
		{"lock", "mysqll", "--reason", "x", "--ttl", "1h", "--", "sh", "-c", ": > " + marker},
	} {
		code, _, stderr := runLockCLI(t, append([]string{"--config", global}, args...)...)
		if code != exitRuntimeError || !strings.Contains(stderr, `unknown service "mysqll"`) {
			t.Fatalf("%v: code=%d stderr=%q", args, code, stderr)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("wrapped command ran for an unknown service: %v", err)
	}
	if entries, _ := os.ReadDir(locksDir); len(entries) != 0 {
		t.Fatalf("lock files created for an unknown service: %v", entries)
	}
}

// A mistyped --name must not report "released" while the real lock stays.
func TestLockReleaseReportsMissingLock(t *testing.T) {
	root := t.TempDir()
	global, _ := writeLocksConfig(t, root)
	if code, out, _ := runLockCLI(t, "--config", global, "lock", "acquire", "mysql", "--name", "backup", "--reason", "x", "--ttl", "1h"); code != exitSuccess {
		t.Fatalf("acquire: code=%d out=%q", code, out)
	}
	code, out, _ := runLockCLI(t, "--config", global, "lock", "release", "mysql", "--name", "backpu")
	if code != exitNotActive || !strings.Contains(out, "no named lock mysql.backpu to release") {
		t.Fatalf("release of missing lock: code=%d out=%q", code, out)
	}
	if code, out, _ := runLockCLI(t, "--config", global, "locks", "mysql"); code != exitSuccess || !strings.Contains(out, "mysql.backup active") {
		t.Fatalf("real lock disappeared: code=%d out=%q", code, out)
	}
}

// --inactive releases what the dashboard would: an active lock, such as a
// running backup's, stays and exits 75 with the dashboard's blocked event; an
// expired one goes.
func TestLockReleaseInactiveRefusesAnActiveLock(t *testing.T) {
	root := t.TempDir()
	global, locksDir := writeLocksConfig(t, root)
	if code, out, _ := runLockCLI(t, "--config", global, "lock", "acquire", "mysql", "--name", "backup", "--reason", "x", "--ttl", "1h"); code != exitSuccess {
		t.Fatalf("acquire: code=%d out=%q", code, out)
	}
	code, out, _ := runLockCLI(t, "--config", global, "lock", "release", "mysql", "--name", "backup", "--inactive")
	if code != exitBlocked || !strings.Contains(out, "lock mysql.backup is active; refusing release") {
		t.Fatalf("release of an active lock: code=%d out=%q", code, out)
	}
	assertLastEvent(t, filepath.Join(root, "state"), state.EventRecord{Service: "mysql", Kind: "suppressed", Rule: "backup",
		Action: "release-lock", Status: "blocked", Message: "lock mysql.backup is active; refusing release"})
	if code, out, _ := runLockCLI(t, "--config", global, "locks", "mysql"); code != exitSuccess || !strings.Contains(out, "mysql.backup active") {
		t.Fatalf("active lock disappeared: code=%d out=%q", code, out)
	}

	writeLockFixture(t, locksDir, "mysql\\old.lock", map[string]any{
		"service": "mysql", "name": "old", "reason": "x", "owner_pid": 0,
		"created_at": time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339),
		"expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	})
	code, out, _ = runLockCLI(t, "--config", global, "lock", "release", "mysql", "--name", "old", "--inactive")
	if code != exitSuccess || !strings.Contains(out, "released inactive runtime lock mysql.old") {
		t.Fatalf("release of an expired lock: code=%d out=%q", code, out)
	}

	code, _, stderr := runLockCLI(t, "--config", global, "lock", "acquire", "mysql", "--reason", "x", "--ttl", "1h", "--inactive")
	if code != exitUsage || !strings.Contains(stderr, "--inactive is only supported by lock release") {
		t.Fatalf("acquire --inactive: code=%d stderr=%q", code, stderr)
	}
}

// A service removed from the config can still have its leftover lock released.
func TestLockReleaseAcceptsUnconfiguredLeftover(t *testing.T) {
	root := t.TempDir()
	global, locksDir := writeLocksConfig(t, root)
	writeLockFixture(t, locksDir, "oldsvc.lock", map[string]any{
		"service": "oldsvc", "reason": "x", "owner_pid": 0,
		"created_at": time.Now().UTC().Format(time.RFC3339),
		"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
	code, out, _ := runLockCLI(t, "--config", global, "lock", "release", "oldsvc")
	if code != exitSuccess || !strings.Contains(out, "released oldsvc") {
		t.Fatalf("release leftover: code=%d out=%q", code, out)
	}
}

// --json must produce JSON for every lock subcommand, and an empty list is [].
func TestLockJSONOutput(t *testing.T) {
	root := t.TempDir()
	global, locksDir := writeLocksConfig(t, root)
	decode := func(out string) map[string]any {
		t.Helper()
		var got map[string]any
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("not JSON: %q (%v)", out, err)
		}
		return got
	}

	code, out, _ := runLockCLI(t, "--config", global, "--json", "locks", "mysql")
	if code != exitSuccess || strings.TrimSpace(out) != `{"locks":[],"service":"mysql"}` {
		t.Fatalf("empty locks: code=%d out=%q", code, out)
	}
	code, out, _ = runLockCLI(t, "--config", global, "--json", "lock", "acquire", "mysql", "--name", "backup", "--reason", "x", "--ttl", "1h")
	got := decode(out)
	if code != exitSuccess || got["ok"] != true || got["lock"] != "mysql.backup" || got["path"] != filepath.Join(locksDir, `mysql\backup.lock`) {
		t.Fatalf("acquire: code=%d out=%q", code, out)
	}
	code, out, _ = runLockCLI(t, "--config", global, "--json", "lock", "release", "mysql", "--name", "backup")
	if got := decode(out); code != exitSuccess || got["ok"] != true || got["lock"] != "mysql.backup" {
		t.Fatalf("release: code=%d out=%q", code, out)
	}
	code, out, _ = runLockCLI(t, "--config", global, "--json", "lock", "release", "mysql", "--name", "backup")
	if got := decode(out); code != exitNotActive || got["ok"] != false {
		t.Fatalf("release missing: code=%d out=%q", code, out)
	}
}

func TestLockAcquireRequiresReasonAndTTL(t *testing.T) {
	root := t.TempDir()
	global, _ := writeLocksConfig(t, root)
	code, _, stderr := runLockCLI(t, "--config", global, "lock", "acquire", "mysql", "--reason", "x")
	if code != exitUsage || !strings.Contains(stderr, "--ttl is required") {
		t.Fatalf("missing ttl: code=%d stderr=%q", code, stderr)
	}
}

func TestLockWrapHoldsDuringCommand(t *testing.T) {
	root := t.TempDir()
	global, locksDir := writeLocksConfig(t, root)
	lockPath := filepath.Join(locksDir, "mysql.lock")

	code, _, _ := runLockCLI(t, "--config", global, "lock", "mysql", "--reason", "work", "--ttl", "1h",
		"--", "sh", "-c", "[ -f "+lockPath+" ]")
	if code != exitSuccess {
		t.Fatalf("wrap exit = %d, want 0 (lock present during command)", code)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock should be released after wrapper: %v", err)
	}
}

// A stale named lock reclaimed by `lock acquire` or by the wrap form is
// reported on stderr and recorded as the same warning event sermod records for
// its own reclaims; the wrap form records it while its command runs.
func TestLockRecordsReclaimedStaleLock(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "acquire", args: []string{"lock", "acquire", "mysql", "--name", "backup", "--reason", "nightly", "--ttl", "1h"}},
		{name: "wrap", args: []string{"lock", "mysql", "--name", "backup", "--reason", "nightly", "--ttl", "1h", "--", "sh", "-c", "exit 0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			global, locksDir := writeLocksConfig(t, root)
			mustWrite(t, global, `
engine:
  runtime: `+root+`/run
  state: `+root+`/state
paths:
  services: [ `+root+`/services ]

defaults:
  policy:
    cooldown: 5m
`)
			writeLockFixture(t, locksDir, "mysql\\backup.lock", map[string]any{
				"service":    "mysql",
				"name":       "backup",
				"expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
			})

			code, out, errOut := runLockCLI(t, append([]string{"--config", global}, tc.args...)...)
			if code != exitSuccess {
				t.Fatalf("%s: code=%d out=%q stderr=%q", tc.name, code, out, errOut)
			}
			const want = "reclaimed stale lock mysql.backup (expired)"
			if !strings.Contains(errOut, "mysql: "+want) {
				t.Fatalf("stderr = %q, want %q", errOut, want)
			}
			store := openTestStateStore(t, global)
			defer func() { _ = store.Close() }()
			events, err := store.RecentEventsSince(0, 10, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if len(events) != 1 || events[0].Service != "mysql" || events[0].Message != want || events[0].Severity != "warning" {
				t.Fatalf("events = %+v, want one warning %q", events, want)
			}
		})
	}
}
