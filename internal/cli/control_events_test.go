package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sermo/internal/config"
	"sermo/internal/notify"
	"sermo/internal/state"
)

// lastEvent returns the newest event recorded under stateDir, without its row
// id and timestamp.
func lastEvent(t *testing.T, stateDir string) state.EventRecord {
	t.Helper()
	store, err := state.OpenContextWith(context.Background(), filepath.Join(stateDir, state.Filename), state.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events, err := store.RecentEventsSince(0, 1, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("no event recorded")
	}
	got := events[0]
	got.ID, got.At = 0, time.Time{}
	return got
}

func assertLastEvent(t *testing.T, stateDir string, want state.EventRecord) {
	t.Helper()
	if got := lastEvent(t, stateDir); got != want {
		t.Fatalf("last event = %+v, want %+v", got, want)
	}
}

// A control sermoctl applies itself leaves the same activity row as the same
// request from the web, so the dashboard shows who paused, muted or panicked.
func TestServiceControlsRecordWebEvents(t *testing.T) {
	root, global := writeCatalogServiceConfig(t)
	stateDir := filepath.Join(root, "state")
	app := monitorTestApp(t, root, nil)
	run := func(args ...string) {
		t.Helper()
		if code := app.Run(context.Background(), append([]string{"--config", global}, args...)); code != exitSuccess {
			t.Fatalf("%v exit = %d", args, code)
		}
	}

	run("unmonitor", "web")
	assertLastEvent(t, stateDir, state.EventRecord{Service: "web", Kind: "action", Action: "unmonitor", Status: "ok", Message: "monitoring paused"})
	run("unmonitor", "web")
	assertLastEvent(t, stateDir, state.EventRecord{Service: "web", Kind: "suppressed", Action: "unmonitor", Message: "already paused"})
	run("monitor", "web")
	assertLastEvent(t, stateDir, state.EventRecord{Service: "web", Kind: "action", Action: "monitor", Status: "ok", Message: "monitoring resumed"})

	run("mute", "web", "--for", "2h")
	got := lastEvent(t, stateDir)
	if got.Service != "web" || got.Kind != "action" || got.Action != "mute" || got.Status != "ok" ||
		!strings.HasPrefix(got.Message, "notifications muted until ") {
		t.Fatalf("mute event = %+v", got)
	}
	run("unmute", "web")
	assertLastEvent(t, stateDir, state.EventRecord{Service: "web", Kind: "action", Action: "unmute", Status: "ok", Message: "notifications unmuted"})

	run("notifier", "mute", "wall", "--for", "1h")
	got = lastEvent(t, stateDir)
	if got.Service != "" || got.Watch != "" || got.Action != "mute" || !strings.HasPrefix(got.Message, "notifier wall: notifications muted until ") {
		t.Fatalf("notifier mute event = %+v", got)
	}

	run("panic", "on")
	assertLastEvent(t, stateDir, state.EventRecord{Kind: "action", Action: "panic-on", Status: "ok",
		Message: "panic mode enabled: hooks, alerts and automatic remediation suspended"})
	run("panic", "on")
	assertLastEvent(t, stateDir, state.EventRecord{Kind: "suppressed", Action: "panic-on", Message: "panic mode already on"})
	run("panic", "off")
	assertLastEvent(t, stateDir, state.EventRecord{Kind: "action", Action: "panic-off", Status: "ok", Message: "panic mode disabled: normal operation resumed"})
}

func TestWatchControlsRecordWebEvents(t *testing.T) {
	root, global := writeCatalogServiceConfig(t)
	stateDir := filepath.Join(root, "state")
	if err := os.WriteFile(filepath.Join(root, "services", "mail-queue.yml"), []byte(
		"name: mail-queue\nservice: mail-queue\npolicy: { cooldown: 5m }\n"+
			"watches:\n  deferred-backlog:\n    check: { type: count, path: /tmp, of: file, count: { op: \">=\", value: 0 } }\n"+
			"    then: { hook: { command: [\"/bin/true\"] } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{},
		LoadConfig: testLoadConfigWithCatalog(filepath.Join(root, "catalog"))})
	run := func(args ...string) {
		t.Helper()
		if code := app.Run(context.Background(), append([]string{"--config", global}, args...)); code != exitSuccess {
			t.Fatalf("%v exit = %d", args, code)
		}
	}
	const name = "mail-queue:deferred-backlog"

	run("watch", "unmonitor", name)
	assertLastEvent(t, stateDir, state.EventRecord{Watch: name, Kind: "action", Action: "unmonitor", Status: "ok", Message: "monitoring paused"})
	run("watch", "monitor", name)
	assertLastEvent(t, stateDir, state.EventRecord{Watch: name, Kind: "action", Action: "monitor", Status: "ok", Message: "monitoring resumed"})
	run("watch", "unmute", name)
	assertLastEvent(t, stateDir, state.EventRecord{Watch: name, Kind: "suppressed", Action: "unmute", Message: "notifications were not muted"})
}

// engine.access holds one line per command that changes state or acts for the
// operator, refused ones included, and an umount's names its escalation flags.
func TestControlsReachTheAccessLog(t *testing.T) {
	global := writeServiceConfig(t, `
engine:
  runtime: @ROOT@/run
  state: @ROOT@/state
  access: @ROOT@/access.log
paths:
  services: [ @ROOT@/services ]
  watches: [ @ROOT@/watches ]
defaults:
  policy:
    cooldown: 5m
`, map[string]string{
		"services/web.yml":   "name: web\nservice: web\n",
		"watches/backup.yml": "name: mount-backup\ncheck:\n  type: storage\n  path: /mnt/backup\n  mounted: true\nmount: {}\n",
		// No md array has this name, so the control fails before it reads the host.
		"watches/raid.yml": "name: raid\ncheck:\n  type: raid\n  array: not-an-array\nraid_control: { pause_resume: true }\n",
	})
	mounted := true
	app := mountApp(t, &mounted, &bytes.Buffer{})
	app.Detector = fakeBackendDetector{err: errors.New("no init system")}
	app.BuildNotifiers = func(*config.Config) (map[string]notify.Notifier, []string) {
		return map[string]notify.Notifier{"ops": &fakeReportNotifier{name: "ops"}}, nil
	}
	for _, tc := range []struct {
		args                    []string
		command, target, status string
	}{
		{[]string{"restart", "web"}, "restart", "web", "error"},
		{[]string{"umount", "mount-backup", "--lazy", "--force"}, "umount --force --lazy", "mount-backup", "ok"},
		{[]string{"mount", "/mnt/backup"}, "mount", "/mnt/backup", "ok"},
		{[]string{"mount", "/mnt/other"}, "mount", "/mnt/other", "error"},
		{[]string{"watch", "unmonitor", "mount-backup"}, "watch unmonitor", "watch:mount-backup", "ok"},
		{[]string{"watch", "resume", "raid"}, "watch resume", "watch:raid", "error"},
		{[]string{"notifier", "test", "ops"}, "notifier test", "notifier:ops", "ok"},
	} {
		app.Run(t.Context(), append([]string{"--config", global}, tc.args...))
		data, err := os.ReadFile(filepath.Join(filepath.Dir(global), "access.log"))
		if err != nil {
			t.Fatalf("%v left no access log: %v", tc.args, err)
		}
		want := fmt.Sprintf("%s %s %s", tc.command, tc.target, tc.status)
		if got := accessRecords(t, data); !slices.Contains(got, want) {
			t.Errorf("%v left access records %q, want %q", tc.args, got, want)
		}
	}
}

// accessRecords returns the "COMMAND TARGET STATUS" of each access log line.
func accessRecords(t *testing.T, data []byte) []string {
	t.Helper()
	var records []string
	for line := range bytes.Lines(data) {
		var record struct{ Command, Target, Status string }
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("access log line %q: %v", line, err)
		}
		records = append(records, fmt.Sprintf("%s %s %s", record.Command, record.Target, record.Status))
	}
	return records
}
