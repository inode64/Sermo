package state

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"sermo/internal/rules"
	"strings"
	"testing"
	"time"
)

// TestStateColumnMigrationsHealAnOldDatabase pins the additive migrations: a
// database whose cache/control tables predate their newest columns opens
// cleanly and accepts writes, instead of failing every persist forever.
func TestStateColumnMigrationsHealAnOldDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")

	// Build the pre-observation shape by hand: the first shipped columns only.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE service_check_snapshot (
			service TEXT NOT NULL, check_name TEXT NOT NULL,
			ok INTEGER NOT NULL, condition INTEGER NOT NULL,
			optional INTEGER NOT NULL, skipped INTEGER NOT NULL,
			message TEXT NOT NULL, data TEXT NOT NULL,
			ran INTEGER NOT NULL, at INTEGER NOT NULL,
			PRIMARY KEY (service, check_name));`,
		`INSERT INTO service_check_snapshot VALUES ('web','http',1,0,0,0,'ok','{}',1,0);`,
		`CREATE TABLE watch_runtime_state (
			watch TEXT NOT NULL, slot TEXT NOT NULL,
			firing INTEGER NOT NULL DEFAULT 0,
			last_notify_at INTEGER NOT NULL DEFAULT 0,
			consecutive INTEGER NOT NULL DEFAULT 0,
			history TEXT NOT NULL DEFAULT '[]',
			true_since INTEGER NOT NULL DEFAULT 0,
			timed_history TEXT NOT NULL DEFAULT '[]',
			last_action_at INTEGER NOT NULL DEFAULT 0,
			recent_actions TEXT NOT NULL DEFAULT '[]',
			current_backoff_ns INTEGER NOT NULL DEFAULT 0,
			clear_since INTEGER NOT NULL DEFAULT 0,
			clear_consecutive INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (watch, slot));`,
		`CREATE TABLE service_restart_notice (
			service TEXT PRIMARY KEY, pid INTEGER NOT NULL, started_at TEXT NOT NULL);`,
		`INSERT INTO service_restart_notice VALUES ('web', 42, '2026-06-07T09:00:00Z');`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := OpenContextWith(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("open over an old schema: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.UpdateServiceCheckSnapshots(map[string]CheckSnapshotDelta{"web": {Upsert: map[string]CheckSnapshotRecord{
		"http": {CheckType: "http", Observation: "healthy", OK: true,
			Message: "ok", Ran: true, Severity: "warning"},
	}}}); err != nil {
		t.Fatalf("persist into the migrated table: %v", err)
	}
	snapshots, err := s.ServiceCheckSnapshots()
	if err != nil {
		t.Fatalf("read the migrated table: %v", err)
	}
	if got := snapshots["web"]["http"].Severity; got != "warning" {
		t.Fatalf("severity after migration = %q, want warning", got)
	}
	if err := s.SetWatchRuntimeState("storage-root", "result", WatchRuntimeRecord{
		Unavailable: true, NotifyOwed: true,
	}); err != nil {
		t.Fatalf("persist into the migrated watch runtime table: %v", err)
	}
	if got, _, err := s.WatchRuntimeState("storage-root", "result"); err != nil || !got.NotifyOwed {
		t.Fatalf("migrated watch runtime state = %+v, err=%v; want the notification still owed", got, err)
	}
	if got, found, err := s.ServiceRestartNotice("web"); err != nil || !found || got.PID != 42 || got.StartTicks != 0 {
		t.Fatalf("legacy restart notice = %+v, found=%v, err=%v; want pid 42 without start ticks", got, found, err)
	}
}

func TestRuleWindowMigrationPreservesProgress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE rule_window_state (
		service TEXT NOT NULL, rule_name TEXT NOT NULL,
		consecutive INTEGER NOT NULL DEFAULT 0,
		history TEXT NOT NULL DEFAULT '[]',
		true_since INTEGER NOT NULL DEFAULT 0,
		timed_history TEXT NOT NULL DEFAULT '[]',
		PRIMARY KEY (service, rule_name));
		INSERT INTO rule_window_state (service, rule_name, consecutive, history)
		VALUES ('web', 'unhealthy', 2, '[true,true]');`)
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("create legacy database: %v; close: %v", err, closeErr)
	}
	want := RuleWindowRecord{Consecutive: 2, History: []bool{true, true}, TimedHistory: []rules.WindowSample{}}
	for range 2 {
		s, err := OpenContextWith(t.Context(), path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.RuleWindowStates("web")
		if err != nil || !reflect.DeepEqual(got["unhealthy"], want) {
			_ = s.Close()
			t.Fatalf("migrated progress = %+v, error = %v; want %+v", got, err, want)
		}
		want.Firing = true
		want.ClearSince = time.Unix(100, 0).UTC()
		want.ClearConsecutive = 1
		err = s.SetRuleWindowStates("web", map[string]RuleWindowRecord{"unhealthy": want})
		closeErr = s.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("persist migrated progress: %v; close: %v", err, closeErr)
		}
	}
}

func TestOperationSettlingMigrationPreservesTransitions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = db.ExecContext(ctx, `CREATE TABLE operation_settling (
		service TEXT PRIMARY KEY, action TEXT NOT NULL, phase TEXT NOT NULL,
		source TEXT NOT NULL, updated_at TEXT NOT NULL);
		INSERT INTO operation_settling VALUES
		('web', '', 'running', '', '2026-09-25T10:00:00Z'),
		('db', '', 'settling', '', '2026-09-25T10:00:00Z');`)
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("create legacy database: %v; close: %v", err, closeErr)
	}
	at := time.Date(2026, 9, 25, 10, 0, 0, 0, time.UTC)
	want := map[string]OperationSettlingRecord{
		"web": {Phase: OperationSettlingRunning, UpdatedAt: at},
		"db":  {Phase: OperationSettlingSettling, UpdatedAt: at},
	}
	for range 2 {
		s, err := OpenContextWith(ctx, path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		s.now = func() time.Time { return at }
		got, err := s.OperationSettlingStates()
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("migrated transitions = %+v, error = %v; want %+v", got, err, want)
		}
		var columns int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM pragma_table_info('operation_settling')`,
		).Scan(&columns); err != nil || columns != 3 {
			t.Fatalf("settling column count = %d, error = %v; want 3", columns, err)
		}
		if err := s.SetOperationSettling("web", OperationSettlingSettling); err != nil {
			t.Fatal(err)
		}
		if err := s.ClearOperationSettling("db"); err != nil {
			t.Fatal(err)
		}
		want["web"] = OperationSettlingRecord{Phase: OperationSettlingSettling, UpdatedAt: at}
		delete(want, "db")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Severity used to live in the event kind. Opening an old database moves it
// into its own column, so history and open incidents keep their grade.
func TestSeverityMigrationBackfillsEventsAndIncidents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE event_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL,
			service TEXT NOT NULL DEFAULT '', watch TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL DEFAULT '', rule TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '',
			message TEXT NOT NULL DEFAULT '', app TEXT NOT NULL DEFAULT '',
			output TEXT NOT NULL DEFAULT '');`,
		`INSERT INTO event_log (at, watch, kind) VALUES (1, 'hdparm', 'warning'), (2, 'disk', 'firing'), (3, 'disk', 'recovered');`,
		`INSERT INTO event_log (at, service, kind, rule) VALUES (4, 'web', 'alert', 'mem');`,
		`INSERT INTO event_log (at, watch, kind, message) VALUES (5, 'hdparm', 'warning', 'check unavailable: no timing');`,
		`INSERT INTO event_log (at, watch, kind, action) VALUES (6, 'hdparm', 'warning', 'probe');`,
		`INSERT INTO event_log (at, service, kind, rule) VALUES (7, 'web', 'alert', 'service-restart');`,
		`CREATE TABLE event_notify_state (
			incident_key TEXT NOT NULL, notifier TEXT NOT NULL, phase TEXT NOT NULL,
			active INTEGER NOT NULL, last_sent_at INTEGER NOT NULL,
			subject TEXT NOT NULL, body TEXT NOT NULL,
			PRIMARY KEY (incident_key, notifier));`,
		`INSERT INTO event_notify_state VALUES ('w:hdparm', 'ops', 'warning', 1, 1, 's', 'b'), ('w:disk', 'ops', 'firing', 1, 2, 's', 'b'), ('w:net', 'ops', 'recovered', 0, 3, 's', 'b');`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := OpenContextWith(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("open over an old schema: %v", err)
	}
	defer func() { _ = s.Close() }()

	events, err := s.RecentEventsSince(0, 0, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64][2]string{}
	for _, e := range events {
		got[e.At.UnixNano()] = [2]string{e.Kind, e.Severity}
	}
	want := map[int64][2]string{
		1: {"firing", "warning"}, 2: {"firing", "error"}, 3: {"recovered", ""}, 4: {"alert", "error"},
		5: {"error", "warning"}, 6: {"error", "warning"}, 7: {"alert", "warning"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("migrated events = %v, want %v", got, want)
	}
	for key, want := range map[string][2]string{"w:hdparm": {"firing", "warning"}, "w:disk": {"firing", "error"}, "w:net": {"recovered", ""}} {
		rec, found, err := s.EventNotifyState(key, "ops")
		if err != nil || !found || rec.Phase != want[0] || rec.Severity != want[1] || rec.AlarmEpoch != "" {
			t.Fatalf("incident %s = %+v (found %v, err %v), want phase %q severity %q", key, rec, found, err, want[0], want[1])
		}
	}
}

func TestWatchRuntimeOffendersRoundTrip(t *testing.T) {
	s := openTemp(t)
	want := ProcessOffenders{Boot: "boot-a", Processes: []ProcessIncarnation{
		{PID: 42, StartTicks: 100, LastNotify: 1_700_000_000_000_000_000},
		{PID: 43, StartTicks: 7},
	}}
	if err := s.SetWatchRuntimeState("unowned", "unowned-processes", WatchRuntimeRecord{Offenders: want}); err != nil {
		t.Fatal(err)
	}
	got, found, err := s.WatchRuntimeState("unowned", "unowned-processes")
	if err != nil || !found || !reflect.DeepEqual(got.Offenders, want) {
		t.Fatalf("offenders = %+v (found %v, err %v), want %+v", got.Offenders, found, err, want)
	}
	// The announced set alone keeps the row; once it empties the row goes.
	if err := s.SetWatchRuntimeState("unowned", "unowned-processes", WatchRuntimeRecord{Offenders: ProcessOffenders{Boot: "boot-a"}}); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := s.WatchRuntimeState("unowned", "unowned-processes"); found {
		t.Fatal("an empty offender set kept the row")
	}
}

func TestSeverityStateRoundTrips(t *testing.T) {
	s := openTemp(t)
	rungs := []rules.EntryWindowSnapshot{
		{Consecutive: 3},
		{History: []bool{true, false}},
		{TrueSince: time.Unix(1_700_000_000, 0).UTC()},
		{TimedHistory: []rules.WindowSample{{At: time.Unix(1_700_000_060, 0).UTC()}}},
	}
	if err := s.SetRuleWindowStates("web", map[string]RuleWindowRecord{
		"mem": {Firing: true, Severity: "critical", NotifiedSeverity: "error", Rungs: rungs},
	}); err != nil {
		t.Fatal(err)
	}
	windows, err := s.RuleWindowStates("web")
	if err != nil {
		t.Fatal(err)
	}
	if rec := windows["mem"]; rec.Severity != "critical" || rec.NotifiedSeverity != "error" || !reflect.DeepEqual(rec.Rungs, rungs) {
		t.Fatalf("rule window = %+v", rec)
	}
	if err := s.SetWatchRuntimeState("disk", "result", WatchRuntimeRecord{Firing: true, Severity: "error", NotifiedSeverity: "warning", Window: WindowRecord{Rungs: rungs}}); err != nil {
		t.Fatal(err)
	}
	watch, found, err := s.WatchRuntimeState("disk", "result")
	if err != nil || !found || watch.Severity != "error" || watch.NotifiedSeverity != "warning" || !reflect.DeepEqual(watch.Window.Rungs, rungs) {
		t.Fatalf("watch runtime = %+v (found %v, err %v)", watch, found, err)
	}
	// A RAID watch's delivered failure level is state on its own: it keeps the
	// row alive between episodes.
	if err := s.SetWatchRuntimeState("raid", "result", WatchRuntimeRecord{TransitionSeverity: "critical"}); err != nil {
		t.Fatal(err)
	}
	if raid, found, err := s.WatchRuntimeState("raid", "result"); err != nil || !found || raid.TransitionSeverity != "critical" {
		t.Fatalf("raid runtime = %+v (found %v, err %v)", raid, found, err)
	}
	// A watch whose rungs carry no progress has nothing to remember.
	if err := s.SetWatchRuntimeState("disk", "result", WatchRuntimeRecord{Window: WindowRecord{Rungs: make([]rules.EntryWindowSnapshot, 4)}}); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := s.WatchRuntimeState("disk", "result"); found {
		t.Fatal("idle rungs kept an otherwise empty watch row")
	}
	if _, err := s.RecordEvent(EventRecord{Watch: "disk", Kind: "firing", Severity: "critical"}); err != nil {
		t.Fatal(err)
	}
	if events, _ := s.RecentEventsSince(0, 1, time.Time{}); len(events) != 1 || events[0].Severity != "critical" {
		t.Fatalf("event severity = %+v", events)
	}
	if err := s.SetEventNotifyState(EventNotifyRecord{IncidentKey: "k", Notifier: "ops", Phase: "firing", Active: true, Severity: "warning"}); err != nil {
		t.Fatal(err)
	}
	due, err := s.DueEventNotifyStates("ops", time.Now())
	if err != nil || len(due) != 1 || due[0].Severity != "warning" {
		t.Fatalf("due reminders = %+v (err %v)", due, err)
	}
}

// schemaObjects lists the tables and indexes a database file holds.
func schemaObjects(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT type || ' ' || name FROM sqlite_schema WHERE type IN ('table', 'index') ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var obj string
		if err := rows.Scan(&obj); err != nil {
			t.Fatal(err)
		}
		out = append(out, obj)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRetiredSchemaObjectsAreDroppedAndReclaimed pins the cleanup of a database
// created by an earlier release: every retired table and index is gone after
// opening, leaving exactly a fresh database's objects, and the space they held
// is returned to the filesystem once — not on every open.
func TestRetiredSchemaObjectsAreDroppedAndReclaimed(t *testing.T) {
	dir := t.TempDir()
	fresh := filepath.Join(dir, "fresh.db")
	s, err := OpenContextWith(context.Background(), fresh, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	want := schemaObjects(t, fresh)

	old := filepath.Join(dir, "old.db")
	s, err = OpenContextWith(context.Background(), old, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", old)
	if err != nil {
		t.Fatal(err)
	}
	createLegacyArchives(t, db)
	for _, obj := range retiredSchemaObjects {
		stmt := "CREATE TABLE " + obj.name + " (k INTEGER PRIMARY KEY, v BLOB)"
		if obj.kind == schemaObjectIndex {
			on := "event_log (at)"
			if table, ok := strings.CutSuffix(obj.name, "_res_bucket_idx"); ok {
				on = table + " (res, bucket)"
			}
			stmt = "CREATE INDEX " + obj.name + " ON " + on
		}
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	// Enough retired rows to cross the reclaim thresholds once dropped.
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 600)
		INSERT INTO sla_sample (k, v) SELECT i, randomblob(65536) FROM n`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = OpenContextWith(context.Background(), old, Options{})
	if err != nil {
		t.Fatalf("open database with retired objects: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.ConvertHistory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := schemaObjects(t, old); !reflect.DeepEqual(got, want) {
		t.Fatalf("objects after open = %v, want a fresh database's %v", got, want)
	}

	before, after, compacted, err := s.ReclaimFreeSpace(context.Background())
	if err != nil || !compacted || after*4 > before {
		t.Fatalf("ReclaimFreeSpace = %d -> %d, compacted %v, %v; want the dropped rows returned", before, after, compacted, err)
	}
	if _, again, compacted, err := s.ReclaimFreeSpace(context.Background()); err != nil || compacted || again != after {
		t.Fatalf("second ReclaimFreeSpace = %d, compacted %v, %v; want nothing left to reclaim", again, compacted, err)
	}
}

// Every retired name is gone from the live schema: retiring an object that is
// still created would drop it on every open.
func TestRetiredSchemaObjectsAreNotDeclared(t *testing.T) {
	for _, obj := range retiredSchemaObjects {
		for _, stmt := range storageSchema {
			if strings.Contains(stmt, " "+obj.name+" ") || strings.Contains(stmt, " "+obj.name+"\n") || strings.Contains(stmt, " "+obj.name+"(") {
				t.Fatalf("retired %s %s is still declared: %s", obj.kind, obj.name, stmt)
			}
		}
	}
}

// The write connection checkpoints its WAL every walAutocheckpointPages and
// truncates it back to walSizeLimitBytes, instead of SQLite's 1000-page default.
func TestWriterUsesTheWALCheckpointSettings(t *testing.T) {
	s, err := OpenContextWith(context.Background(), filepath.Join(t.TempDir(), Filename), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for pragma, want := range map[string]int64{"wal_autocheckpoint": walAutocheckpointPages, "journal_size_limit": walSizeLimitBytes} {
		var got int64
		if err := s.db.QueryRowContext(context.Background(), "PRAGMA "+pragma).Scan(&got); err != nil || got != want {
			t.Fatalf("PRAGMA %s = %d, %v; want %d", pragma, got, err, want)
		}
	}
}
