package cli

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sermo/internal/state"
)

func TestStateCompactPrunesOldHistory(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "sermo.yml"), `
engine: { backend: auto, interval: 30s, state: `+root+`/state }
paths:
  services: [ `+root+`/services ]

defaults: { policy: { cooldown: 5m } }
`)
	global := filepath.Join(root, "sermo.yml")

	store, err := state.OpenContextWith(context.Background(), filepath.Join(root, "state", state.Filename), state.Options{})
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	// Inside the retention of the day archive, which counts from today.
	recent := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, -6, 0).Add(12 * time.Hour)
	for _, at := range []time.Time{old, recent} {
		if err := store.RecordSLA("web", true, at); err != nil {
			t.Fatalf("RecordSLA(%s): %v", at, err)
		}
		if err := store.RecordCheckSLA("web", "http", true, at); err != nil {
			t.Fatalf("RecordCheckSLA(%s): %v", at, err)
		}
		if err := store.RecordMeasurement("web", "http", 10, at); err != nil {
			t.Fatalf("RecordMeasurement(%s): %v", at, err)
		}
		if err := store.RecordMetric("web", "http", "latency", 10, at); err != nil {
			t.Fatalf("RecordMetric(%s): %v", at, err)
		}
		if err := store.RecordDaemonMetric("cpu", 10, at); err != nil {
			t.Fatalf("RecordDaemonMetric(%s): %v", at, err)
		}
		if err := store.RecordServiceMetric("web", "cpu", 10, at); err != nil {
			t.Fatalf("RecordServiceMetric(%s): %v", at, err)
		}
		if _, err := store.RecordEvent(state.EventRecord{At: at, Service: "web", Kind: "action", Message: "restart"}); err != nil {
			t.Fatalf("RecordEvent(%s): %v", at, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close state: %v", err)
	}

	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr})
	code := app.Run(context.Background(), []string{"--config", global, "state", "compact", "--before", recent.Format(time.RFC3339)})
	if code != exitSuccess {
		t.Fatalf("state compact exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	for _, want := range []string{"consolidated ", "pruned ", "archives=", "events="} {
		if !strings.Contains(got, want) {
			t.Fatalf("state compact output = %q, want it to report %q", got, want)
		}
	}

	store, err = state.OpenContextWith(context.Background(), filepath.Join(root, "state", state.Filename), state.Options{})
	if err != nil {
		t.Fatalf("reopen state: %v", err)
	}
	defer store.Close()
	// A span this wide resolves to the day archive, so the surviving sample is
	// reported as the day bucket containing it, not as its original minute.
	points, err := store.ServiceMetricSeries("web", "cpu", old.Add(-time.Minute), recent.Add(time.Minute))
	if err != nil {
		t.Fatalf("ServiceMetricSeries: %v", err)
	}
	wantBucket := recent.Truncate(24 * time.Hour)
	if len(points) != 1 || !points[0].Start.Equal(wantBucket) {
		t.Fatalf("service metric points = %+v, want only the day bucket at %s", points, wantBucket)
	}
}

// The history commands refuse a database whose history sermod has not converted
// yet, instead of reporting it as missing.
func TestHistoryCommandsRefuseTheEarlierLayout(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "services", "web.yml"), "name: web\n")
	global := filepath.Join(root, "sermo.yml")
	mustWrite(t, global, `
engine: { backend: auto, interval: 30s, state: `+root+`/state }
paths:
  services: [ `+root+`/services ]

defaults: { policy: { cooldown: 5m } }
`)
	seedSLA(t, filepath.Join(root, "state"), "web", slaSample{up: true, ago: time.Minute})
	db, err := sql.Open("sqlite", filepath.Join(root, "state", state.Filename))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE sla_archive (res INTEGER); INSERT INTO sla_archive VALUES (60)`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"sla"}, {"sla", "web", "--series"}, {"state", "compact"}} {
		var stdout, stderr bytes.Buffer
		app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr})
		code := app.Run(t.Context(), append([]string{"--config", global}, args...))
		if code == exitSuccess || !strings.Contains(stderr.String(), errLegacyHistory.Error()) {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q, want it refused", args, code, stdout.String(), stderr.String())
		}
	}
}
