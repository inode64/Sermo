package state

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sermo/internal/rules"
	"sermo/internal/severity"

	"sermo/internal/checks"
)

func TestStoreWithBatchCommitsTimeSeries(t *testing.T) {
	s := openTemp(t)
	at := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)

	err := s.WithBatch(context.Background(), func(b Batch) error {
		if err := b.RecordSLA("web", true, at); err != nil {
			return err
		}
		if err := b.RecordCheckSLA("web", "http", true, at); err != nil {
			return err
		}
		if err := b.RecordMeasurement("web", "http", 12, at); err != nil {
			return err
		}
		return b.RecordMetric("web", "http", "requests", 42, at)
	})
	if err != nil {
		t.Fatalf("WithBatch: %v", err)
	}

	service, err := s.SLASeries("web", at, at)
	if err != nil || len(service) != 1 || service[0].Up != 1 || service[0].Total != 1 {
		t.Fatalf("service SLA = %+v, err = %v", service, err)
	}
	check, err := s.CheckSLASeries("web", "http", at, at)
	if err != nil || len(check) != 1 || check[0].Up != 1 || check[0].Total != 1 {
		t.Fatalf("check SLA = %+v, err = %v", check, err)
	}
	measurements, err := s.MeasurementSeries("web", "http", at, at)
	if err != nil || len(measurements) != 1 || measurements[0].Avg != 12 {
		t.Fatalf("measurements = %+v, err = %v", measurements, err)
	}
	metrics, err := s.MetricSeries("web", "http", "requests", at, at)
	if err != nil || len(metrics) != 1 || metrics[0].Avg != 42 {
		t.Fatalf("metrics = %+v, err = %v", metrics, err)
	}
}

func TestStoreWithBatchRollsBackOnRecordError(t *testing.T) {
	s := openTemp(t)
	at := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	want := errors.New("reject cycle")

	err := s.WithBatch(context.Background(), func(b Batch) error {
		if err := b.RecordSLA("web", true, at); err != nil {
			return err
		}
		return want
	})
	if !errors.Is(err, want) {
		t.Fatalf("WithBatch error = %v, want %v", err, want)
	}
	series, err := s.SLASeries("web", at, at)
	if err != nil {
		t.Fatalf("SLASeries after rollback: %v", err)
	}
	if len(series) != 0 {
		t.Fatalf("rolled back series = %+v, want empty", series)
	}
	if err := s.RecordSLA("web", true, at); err != nil {
		t.Fatalf("RecordSLA after rollback: %v", err)
	}
}

func TestStoreWithBatchRejectsNilCallback(t *testing.T) {
	err := openTemp(t).WithBatch(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "callback is nil") {
		t.Fatalf("WithBatch(nil) error = %v", err)
	}
}

func TestStoreWithBatchRejectsNilContext(t *testing.T) {
	//lint:ignore SA1012 intentional nil to assert WithBatch rejects a missing context
	err := openTemp(t).WithBatch(nil, func(Batch) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "nil context") {
		t.Fatalf("WithBatch(nil ctx) error = %v", err)
	}
}

func TestStoreActiveDefaultsToNotFound(t *testing.T) {
	s := openTemp(t)

	active, found, err := s.Active("web")
	if err != nil {
		t.Fatalf("Active: %v", err)
	}
	if found {
		t.Errorf("a service with no recorded state must report found=false (got active=%v)", active)
	}
}

func TestStoreMonitorStateRoundTrip(t *testing.T) {
	s := openTemp(t)
	s.now = func() time.Time { return time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC) }

	if err := s.SetActive("web", false, SourceWeb); err != nil {
		t.Fatalf("SetActive: %v", err)
	}
	rec, found, err := s.MonitorState("web")
	if err != nil || !found {
		t.Fatalf("MonitorState: found=%v err=%v", found, err)
	}
	if rec.Active || rec.Source != SourceWeb || !rec.UpdatedAt.Equal(s.now()) {
		t.Fatalf("record = %+v", rec)
	}
}

func TestStoreOperationSettlingRoundTrip(t *testing.T) {
	s := openTemp(t)
	s.now = func() time.Time { return time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC) }

	if err := s.SetOperationSettling("web", OperationSettlingRunning); err != nil {
		t.Fatalf("SetOperationSettling: %v", err)
	}
	rec, found, err := s.OperationSettling("web")
	if err != nil || !found {
		t.Fatalf("OperationSettling: found=%v err=%v", found, err)
	}
	if rec.Phase != OperationSettlingRunning || !rec.UpdatedAt.Equal(s.now()) {
		t.Fatalf("record = %+v", rec)
	}

	s.now = func() time.Time { return time.Date(2026, 6, 7, 9, 1, 0, 0, time.UTC) }
	if err := s.SetOperationSettling("web", OperationSettlingSettling); err != nil {
		t.Fatalf("SetOperationSettling update: %v", err)
	}
	rec, found, err = s.OperationSettling("web")
	if err != nil || !found {
		t.Fatalf("OperationSettling after update: found=%v err=%v", found, err)
	}
	if rec.Phase != OperationSettlingSettling || !rec.UpdatedAt.Equal(s.now()) {
		t.Fatalf("updated record = %+v", rec)
	}

	if err := s.ClearOperationSettling("web"); err != nil {
		t.Fatalf("ClearOperationSettling: %v", err)
	}
	if _, found, err = s.OperationSettling("web"); err != nil || found {
		t.Fatalf("after clear found=%v err=%v", found, err)
	}
}

func TestStoreServiceRestartNoticeRoundTrip(t *testing.T) {
	s := openTemp(t)
	record := ServiceRestartNoticeRecord{PID: 4242, StartTicks: 987654, StartedAt: time.Date(2026, 6, 7, 9, 0, 0, 123456789, time.UTC)}
	if err := s.SetServiceRestartNotice("web", record); err != nil {
		t.Fatalf("SetServiceRestartNotice: %v", err)
	}
	got, found, err := s.ServiceRestartNotice("web")
	if err != nil || !found {
		t.Fatalf("ServiceRestartNotice: found=%v err=%v", found, err)
	}
	if got.PID != record.PID || got.StartTicks != record.StartTicks || !got.StartedAt.Equal(record.StartedAt) {
		t.Fatalf("record = %+v, want %+v", got, record)
	}
}

func TestStoreCheckSnapshotsPersistAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), Filename)
	at := time.Date(2026, 7, 9, 11, 30, 0, 0, time.UTC)

	first, err := OpenContextWith(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := first.UpdateServiceCheckSnapshots(map[string]CheckSnapshotDelta{"web": {Upsert: map[string]CheckSnapshotRecord{
		"http": {
			CheckType: "http", ConfigID: "service-config", Observation: checks.ObservationHealthy, OK: true, Message: "status 200", Data: map[string]any{"status": float64(200)}, Ran: true, At: at,
		},
		"stale": {
			Observation: checks.ObservationFailing, OK: false, Message: "old", Ran: true, At: at.Add(-time.Minute),
		},
		"kept": {
			Observation: checks.ObservationHealthy, OK: true, Message: "unchanged", At: at.Add(-time.Hour),
		},
	}}}); err != nil {
		t.Fatalf("UpdateServiceCheckSnapshots initial: %v", err)
	}
	// A delta upserts the rows it names and deletes the removed ones; a row
	// it leaves out stays as it was.
	if err := first.UpdateServiceCheckSnapshots(map[string]CheckSnapshotDelta{"web": {
		Upsert: map[string]CheckSnapshotRecord{
			"http": {
				CheckType: "http", ConfigID: "service-config", Observation: checks.ObservationHealthy, OK: true, Message: "status 200", Data: map[string]any{"status": float64(200)}, Ran: true, At: at,
				Severity: string(severity.Warning),
			},
		},
		Delete: []string{"stale"},
	}}); err != nil {
		t.Fatalf("UpdateServiceCheckSnapshots delta: %v", err)
	}
	if err := first.UpdateWatchCheckSnapshots(map[string]CheckSnapshotDelta{"clock": {Upsert: map[string]CheckSnapshotRecord{"result": {
		CheckType: "clock", ConfigID: "watch-config", Observation: checks.ObservationUnavailable, OK: false, Unavailable: true, Message: "offset 1200ms",
		Data: map[string]any{"offset_ms": float64(1200)}, Ran: true, At: at, Severity: string(severity.Warning),
	}}}}); err != nil {
		t.Fatalf("UpdateWatchCheckSnapshots: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	second, err := OpenContextWith(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer second.Close()

	serviceSnapshots, err := second.ServiceCheckSnapshots()
	if err != nil {
		t.Fatalf("ServiceCheckSnapshots: %v", err)
	}
	service := serviceSnapshots["web"]
	if _, stale := service["stale"]; stale || len(service) != 2 || service["kept"].Message != "unchanged" || !service["kept"].At.Equal(at.Add(-time.Hour)) {
		t.Fatalf("service snapshots = %+v, want the upserted and the untouched rows", service)
	}
	if got := service["http"]; got.CheckType != "http" || got.ConfigID != "service-config" || got.Observation != checks.ObservationHealthy || !got.OK || got.Message != "status 200" || got.Data["status"] != float64(200) || !got.Ran || !got.At.Equal(at) || got.Severity != string(severity.Warning) {
		t.Fatalf("service snapshot did not round-trip: %+v", got)
	}

	watchSnapshots, err := second.WatchCheckSnapshots()
	if err != nil {
		t.Fatalf("WatchCheckSnapshots: %v", err)
	}
	got := watchSnapshots["clock"]["result"]
	if got.CheckType != "clock" || got.ConfigID != "watch-config" || got.Observation != checks.ObservationUnavailable || got.OK || !got.Unavailable || got.Message != "offset 1200ms" || got.Data["offset_ms"] != float64(1200) || !got.At.Equal(at) || got.Severity != string(severity.Warning) {
		t.Fatalf("watch snapshot did not round-trip: %+v", got)
	}
}

func TestStoreRejectsInvalidSnapshotObservation(t *testing.T) {
	s := openTemp(t)
	if err := s.UpdateServiceCheckSnapshots(map[string]CheckSnapshotDelta{"web": {Upsert: map[string]CheckSnapshotRecord{"http": {OK: true}}}}); err == nil || !strings.Contains(err.Error(), "invalid observation") {
		t.Fatalf("service snapshot error = %v, want invalid observation", err)
	}
	if err := s.UpdateWatchCheckSnapshots(map[string]CheckSnapshotDelta{"clock": {Upsert: map[string]CheckSnapshotRecord{"result": {Skipped: true}}}}); err == nil || !strings.Contains(err.Error(), "invalid observation") {
		t.Fatalf("watch snapshot error = %v, want invalid observation", err)
	}
}

// An undecodable row (a legacy row with no observation) is reported and
// skipped; it must not discard the other snapshots, or every restart re-opens
// the episodes they would have restored.
func TestStoreSkipsPersistedInvalidSnapshotObservation(t *testing.T) {
	s := openTemp(t)
	if err := s.UpdateServiceCheckSnapshots(map[string]CheckSnapshotDelta{"web": {Upsert: map[string]CheckSnapshotRecord{
		"http":    {CheckType: checks.CheckTypeHTTP, Observation: checks.ObservationHealthy, OK: true},
		"service": {CheckType: checks.CheckTypeService, Observation: checks.ObservationFailing},
	}}}); err != nil {
		t.Fatalf("write valid snapshot: %v", err)
	}
	if _, err := s.db.ExecContext(context.Background(), `UPDATE service_check_snapshot SET observation = '' WHERE service = 'web' AND check_name = 'http';`); err != nil {
		t.Fatalf("corrupt snapshot observation: %v", err)
	}
	snapshots, err := s.ServiceCheckSnapshots()
	if err == nil || !strings.Contains(err.Error(), `web/http skipped`) || !strings.Contains(err.Error(), `invalid observation ""`) {
		t.Fatalf("read snapshot error = %v, want the skipped row named", err)
	}
	if _, kept := snapshots["web"]["service"]; !kept || len(snapshots["web"]) != 1 {
		t.Fatalf("snapshots = %+v, want only the decodable service row", snapshots)
	}
	// The skipped row was deleted: a target no longer configured never rewrites
	// it, so keeping it would report it on every start.
	if again, err := s.ServiceCheckSnapshots(); err != nil || len(again["web"]) != 1 {
		t.Fatalf("second read = %+v, %v; want the decodable row and no error", again, err)
	}
}

func TestStoreDeletesUndecodableWatchSnapshot(t *testing.T) {
	s := openTemp(t)
	for _, slot := range []string{"result", "legacy"} {
		if err := s.UpdateWatchCheckSnapshots(map[string]CheckSnapshotDelta{"clock": {Upsert: map[string]CheckSnapshotRecord{slot: {CheckType: "clock", Observation: checks.ObservationHealthy, OK: true}}}}); err != nil {
			t.Fatalf("write watch snapshot: %v", err)
		}
	}
	if _, err := s.db.ExecContext(context.Background(), `UPDATE watch_check_snapshot SET observation = '' WHERE slot = 'legacy';`); err != nil {
		t.Fatalf("corrupt watch snapshot observation: %v", err)
	}
	if _, err := s.WatchCheckSnapshots(); err == nil || !strings.Contains(err.Error(), "clock/legacy skipped") {
		t.Fatalf("first read error = %v, want the skipped row named", err)
	}
	again, err := s.WatchCheckSnapshots()
	if err != nil || len(again["clock"]) != 1 {
		t.Fatalf("second read = %+v, %v; want only the decodable slot and no error", again, err)
	}
}

func TestStoreEventAppDimensionRoundTrip(t *testing.T) {
	s := openTemp(t)
	if _, err := s.RecordEvent(EventRecord{Service: "web", Kind: "action", Message: "restart"}); err != nil {
		t.Fatalf("RecordEvent service: %v", err)
	}
	if _, err := s.RecordEvent(EventRecord{App: "salt-minion", Kind: "firing", Message: "error: exit 1", Output: "stderr:\nImportError: no module"}); err != nil {
		t.Fatalf("RecordEvent app: %v", err)
	}
	recs, err := s.RecentEventsSince(0, 0, time.Time{})
	if err != nil {
		t.Fatalf("RecentEvents: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("want 2 events, got %d", len(recs))
	}
	// newest first: the app event
	if recs[0].App != "salt-minion" || recs[0].Service != "" || recs[0].Message != "error: exit 1" {
		t.Fatalf("app event did not round-trip: %+v", recs[0])
	}
	if recs[0].Output != "stderr:\nImportError: no module" {
		t.Fatalf("event output did not round-trip: %q", recs[0].Output)
	}
	if recs[1].Output != "" {
		t.Fatalf("event without output must round-trip empty, got %q", recs[1].Output)
	}
	if recs[1].Service != "web" || recs[1].App != "" {
		t.Fatalf("service event did not round-trip: %+v", recs[1])
	}
}

func TestStorePanicDefaultsToOff(t *testing.T) {
	s := openTemp(t)

	rec, found, err := s.Panic()
	if err != nil {
		t.Fatalf("Panic: %v", err)
	}
	if found || rec.On {
		t.Errorf("a store with no panic row must report found=false, off (got %+v found=%v)", rec, found)
	}
}

func TestStorePanicRoundTrip(t *testing.T) {
	s := openTemp(t)
	s.now = func() time.Time { return time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC) }

	if err := s.SetPanic(true, SourceCLI); err != nil {
		t.Fatalf("SetPanic: %v", err)
	}
	rec, found, err := s.Panic()
	if err != nil || !found {
		t.Fatalf("Panic: found=%v err=%v", found, err)
	}
	if !rec.On || rec.Source != SourceCLI || !rec.UpdatedAt.Equal(s.now()) {
		t.Fatalf("record = %+v", rec)
	}

	// Upsert flips the flag without duplicating the row.
	if err := s.SetPanic(false, SourceWeb); err != nil {
		t.Fatalf("SetPanic: %v", err)
	}
	if rec, found, _ = s.Panic(); !found || rec.On || rec.Source != SourceWeb {
		t.Fatalf("after disable record = %+v found=%v", rec, found)
	}
}

func TestStoreSetActiveRoundTrip(t *testing.T) {
	s := openTemp(t)

	if err := s.SetActive("web", false, SourceCLI); err != nil {
		t.Fatalf("SetActive: %v", err)
	}
	active, found, err := s.Active("web")
	if err != nil {
		t.Fatalf("Active: %v", err)
	}
	if !found || active {
		t.Errorf("want found=true active=false, got found=%v active=%v", found, active)
	}

	// Upsert flips the state without duplicating the row.
	if err := s.SetActive("web", true, SourceConfig); err != nil {
		t.Fatalf("SetActive: %v", err)
	}
	if active, found, _ = s.Active("web"); !found || !active {
		t.Errorf("want found=true active=true after re-set, got found=%v active=%v", found, active)
	}
}

// State must survive a daemon restart/reboot — this is what `monitor: previous`
// relies on. Reopening the same file must preserve the recorded state.
func TestStorePersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), Filename)
	t0 := time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC)

	first, err := OpenContextWith(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	writePersistentStoreState(t, first, t0)
	if err := first.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	second, err := OpenContextWith(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer second.Close()
	assertPersistentStoreState(t, second, t0)
}

func writePersistentStoreState(t *testing.T, store *Store, at time.Time) {
	t.Helper()
	if err := store.SetActive("db", false, SourceCLI); err != nil {
		t.Fatalf("SetActive: %v", err)
	}
	if err := store.SetRemediationState("db", RemediationRecord{
		LastActionAt:   at,
		RecentActions:  []time.Time{at.Add(-time.Minute), at},
		CurrentBackoff: 2 * time.Minute,
	}); err != nil {
		t.Fatalf("SetRemediationState: %v", err)
	}
	if err := store.SetRuleWindowStates("db", map[string]RuleWindowRecord{
		"restart-if-down": {
			Consecutive: 2,
			History:     []bool{true, false, true},
			TrueSince:   at.Add(-5 * time.Minute),
			TimedHistory: []rules.WindowSample{
				{At: at.Add(-4 * time.Minute)},
				{At: at.Add(-2 * time.Minute)},
			},
		},
	}); err != nil {
		t.Fatalf("SetRuleWindowStates: %v", err)
	}
	if err := store.SetWatchRuntimeState("storage-root", "metric:free", WatchRuntimeRecord{
		Firing:       true,
		Unavailable:  true,
		LastNotifyAt: at.Add(-time.Minute),
		NotifyOwed:   true,
		Window: WindowRecord{
			Consecutive: 2,
			History:     []bool{true, false, true},
			TrueSince:   at.Add(-5 * time.Minute),
			TimedHistory: []rules.WindowSample{
				{At: at.Add(-4 * time.Minute)},
			},
		},
		Policy: RemediationRecord{
			LastActionAt:   at.Add(-2 * time.Minute),
			RecentActions:  []time.Time{at.Add(-2 * time.Minute)},
			CurrentBackoff: 3 * time.Minute,
		},
	}); err != nil {
		t.Fatalf("SetWatchRuntimeState: %v", err)
	}
	if err := store.SetOperationSettling("db", OperationSettlingSettling); err != nil {
		t.Fatalf("SetOperationSettling: %v", err)
	}
	if err := store.SetServiceRestartNotice("db", ServiceRestartNoticeRecord{PID: 4242, StartedAt: at.Add(-time.Minute)}); err != nil {
		t.Fatalf("SetServiceRestartNotice: %v", err)
	}
}

func assertPersistentStoreState(t *testing.T, store *Store, at time.Time) {
	t.Helper()
	assertPersistedActiveState(t, store)
	assertPersistedRemediationState(t, store, at)
	assertPersistedRuleWindowState(t, store, at)
	assertPersistedWatchRuntimeState(t, store, at)
	assertPersistedOperationSettling(t, store)
	assertPersistedServiceRestartNotice(t, store, at)
}

func assertPersistedActiveState(t *testing.T, store *Store) {
	t.Helper()
	active, found, err := store.Active("db")
	if err != nil {
		t.Fatalf("Active: %v", err)
	}
	if !found || active {
		t.Errorf("state did not persist across reopen: found=%v active=%v", found, active)
	}
}

func assertPersistedRemediationState(t *testing.T, store *Store, at time.Time) {
	t.Helper()
	rem, found, err := store.RemediationState("db")
	if err != nil || !found {
		t.Fatalf("RemediationState after reopen: found=%v err=%v", found, err)
	}
	if !rem.LastActionAt.Equal(at) || rem.CurrentBackoff != 2*time.Minute || len(rem.RecentActions) != 2 {
		t.Fatalf("remediation state = %+v", rem)
	}
}

func assertPersistedRuleWindowState(t *testing.T, store *Store, at time.Time) {
	t.Helper()
	windows, err := store.RuleWindowStates("db")
	if err != nil {
		t.Fatalf("RuleWindowStates after reopen: %v", err)
	}
	if rec, ok := windows["restart-if-down"]; !ok || rec.Consecutive != 2 || len(rec.History) != 3 || !rec.History[2] {
		t.Fatalf("rule window state = %+v", windows)
	} else if !rec.TrueSince.Equal(at.Add(-5*time.Minute)) || len(rec.TimedHistory) != 2 || !rec.TimedHistory[1].At.Equal(at.Add(-2*time.Minute)) {
		t.Fatalf("duration rule window state = %+v", rec)
	}
}

func assertPersistedWatchRuntimeState(t *testing.T, store *Store, at time.Time) {
	t.Helper()
	watch, found, err := store.WatchRuntimeState("storage-root", "metric:free")
	if err != nil || !found {
		t.Fatalf("WatchRuntimeState after reopen: found=%v err=%v", found, err)
	}
	if !watch.Firing || !watch.Unavailable || !watch.LastNotifyAt.Equal(at.Add(-time.Minute)) || !watch.NotifyOwed ||
		watch.Window.Consecutive != 2 || len(watch.Window.History) != 3 ||
		!watch.Window.TrueSince.Equal(at.Add(-5*time.Minute)) ||
		len(watch.Window.TimedHistory) != 1 ||
		!watch.Policy.LastActionAt.Equal(at.Add(-2*time.Minute)) ||
		len(watch.Policy.RecentActions) != 1 || watch.Policy.CurrentBackoff != 3*time.Minute {
		t.Fatalf("watch runtime state = %+v", watch)
	}
}

func assertPersistedOperationSettling(t *testing.T, store *Store) {
	t.Helper()
	op, found, err := store.OperationSettling("db")
	if err != nil || !found {
		t.Fatalf("OperationSettling after reopen: found=%v err=%v", found, err)
	}
	if op.Phase != OperationSettlingSettling {
		t.Fatalf("operation settling state = %+v", op)
	}
}

func assertPersistedServiceRestartNotice(t *testing.T, store *Store, at time.Time) {
	t.Helper()
	record, found, err := store.ServiceRestartNotice("db")
	if err != nil || !found {
		t.Fatalf("ServiceRestartNotice after reopen: found=%v err=%v", found, err)
	}
	if record.PID != 4242 || !record.StartedAt.Equal(at.Add(-time.Minute)) {
		t.Fatalf("service restart notice = %+v", record)
	}
}

// A rule window that cannot be decoded is reported and skipped, so it neither
// hides the others nor reads as a failed load; the next write replaces it.
func TestStoreSkipsUndecodableRuleWindow(t *testing.T) {
	for column, broken := range map[string]string{"history": "{", "timed_history": "{", "severity_windows": "{", "consecutive": "many"} {
		t.Run(column, func(t *testing.T) {
			s := openTemp(t)
			if err := s.SetRuleWindowStates("web", map[string]RuleWindowRecord{"broken": {Consecutive: 1}, "warn-down": {Consecutive: 2, Firing: true}}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.ExecContext(t.Context(), `UPDATE rule_window_state SET `+column+` = ? WHERE rule_name = 'broken';`, broken); err != nil {
				t.Fatalf("corrupt the row: %v", err)
			}
			windows, err := s.RuleWindowStates("web")
			if err == nil || !strings.Contains(err.Error(), "web/broken") {
				t.Fatalf("error = %v, want the skipped rule named", err)
			}
			if len(windows) != 1 || windows["warn-down"].Consecutive != 2 || !windows["warn-down"].Firing {
				t.Fatalf("windows = %+v, want only the decodable one", windows)
			}
			if err := s.SetRuleWindowStates("web", windows); err != nil {
				t.Fatal(err)
			}
			if _, err := s.RuleWindowStates("web"); err != nil {
				t.Fatalf("read after the next write: %v", err)
			}
		})
	}
}

func TestStoreRuleWindowReplaceRemovesStaleRules(t *testing.T) {
	s := openTemp(t)
	if err := s.SetRuleWindowStates("web", map[string]RuleWindowRecord{
		"old": {Consecutive: 2},
		"new": {History: []bool{true}},
	}); err != nil {
		t.Fatalf("SetRuleWindowStates initial: %v", err)
	}
	if err := s.SetRuleWindowStates("web", map[string]RuleWindowRecord{
		"new": {Consecutive: 1},
	}); err != nil {
		t.Fatalf("SetRuleWindowStates replace: %v", err)
	}
	windows, err := s.RuleWindowStates("web")
	if err != nil {
		t.Fatalf("RuleWindowStates: %v", err)
	}
	if _, ok := windows["old"]; ok {
		t.Fatalf("stale rule window was not removed: %+v", windows)
	}
	if windows["new"].Consecutive != 1 {
		t.Fatalf("new rule window = %+v", windows["new"])
	}
}

func TestPruneBeforeDropsHistoryAtEveryResolution(t *testing.T) {
	s := openTemp(t)
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 6, 13, 12, 0, 0, 0, time.UTC)

	for _, at := range []time.Time{old, recent} {
		if err := s.RecordSLA("web", true, at); err != nil {
			t.Fatalf("RecordSLA(%s): %v", at, err)
		}
		if err := s.RecordCheckSLA("web", "http", true, at); err != nil {
			t.Fatalf("RecordCheckSLA(%s): %v", at, err)
		}
		if err := s.RecordMeasurement("web", "http", 10, at); err != nil {
			t.Fatalf("RecordMeasurement(%s): %v", at, err)
		}
		if err := s.RecordMetric("web", "http", "latency", 10, at); err != nil {
			t.Fatalf("RecordMetric(%s): %v", at, err)
		}
		if err := s.RecordDaemonMetric("cpu", 10, at); err != nil {
			t.Fatalf("RecordDaemonMetric(%s): %v", at, err)
		}
		if err := s.RecordServiceMetric("web", "cpu", 10, at); err != nil {
			t.Fatalf("RecordServiceMetric(%s): %v", at, err)
		}
		if _, err := s.RecordEvent(EventRecord{At: at, Service: "web", Kind: "action", Message: "restart"}); err != nil {
			t.Fatalf("RecordEvent(%s): %v", at, err)
		}
	}

	now := recent.Add(time.Minute)
	result, err := s.pruneBefore(context.Background(), recent)
	if err != nil {
		t.Fatalf("pruneBefore: %v", err)
	}
	// Two SLA rows (service and check) plus four metric rows, all at the finest
	// resolution, and the one old event.
	if result.Archives != 6 || result.Events != 1 || result.Pruned() != 7 {
		t.Fatalf("pruneBefore = %+v (pruned %d), want 6 archive rows and 1 event", result, result.Pruned())
	}

	if value, err := s.sumSLA("web", 2*time.Minute, now); err != nil || value.Total != 1 {
		t.Fatalf("recent SLA total=%d err=%v, want 1", value.Total, err)
	}
	if stat, err := s.MeasurementSummary("web", "http", 2*time.Minute, now); err != nil || stat.Count != 1 {
		t.Fatalf("recent measurement = %+v err=%v, want 1", stat, err)
	}
	if stat, err := s.ServiceMetricSummary("web", "cpu", 2*time.Minute, now); err != nil || stat.Count != 1 {
		t.Fatalf("recent service metric = %+v err=%v, want 1", stat, err)
	}
}

func TestRecordAggregatesPreserveErrorContext(t *testing.T) {
	s, err := OpenContextWith(context.Background(), filepath.Join(t.TempDir(), Filename), Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	at := time.Unix(0, 0)
	for name, test := range map[string]struct {
		record func() error
		want   string
	}{
		"measurement": {func() error { return s.RecordMeasurement("web", "http", 1, at) }, "record measurement for web/http:"},
		"metric":      {func() error { return s.RecordMetric("web", "http", "latency", 1, at) }, "record metric for web/http/latency:"},
		"daemon":      {func() error { return s.RecordDaemonMetric("cpu", 1, at) }, "record daemon metric for cpu:"},
		"service":     {func() error { return s.RecordServiceMetric("web", "cpu", 1, at) }, "record service metric for web/cpu:"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := test.record(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("record error = %v, want context %q", err, test.want)
			}
		})
	}
}

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := OpenContextWith(context.Background(), filepath.Join(t.TempDir(), Filename), Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestSetRemediationStatePersistsPartialRecords(t *testing.T) {
	s, err := OpenContextWith(context.Background(), filepath.Join(t.TempDir(), Filename), Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	tm := time.Unix(1000, 0)
	// Only RecentActions set (no LastActionAt, no backoff): must persist, not delete.
	if err := s.SetRemediationState("a", RemediationRecord{RecentActions: []time.Time{tm}}); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := s.RemediationState("a"); !found {
		t.Fatal("a record with only RecentActions must persist")
	}
	// Only CurrentBackoff set: must persist.
	if err := s.SetRemediationState("b", RemediationRecord{CurrentBackoff: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := s.RemediationState("b"); !found {
		t.Fatal("a record with only CurrentBackoff must persist")
	}
	// A fully-empty record deletes the row.
	if err := s.SetRemediationState("a", RemediationRecord{}); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := s.RemediationState("a"); found {
		t.Fatal("an empty record must delete the row")
	}
}

func TestOpenCreatesTheDatabaseAtItsPath(t *testing.T) {
	// Open must create a missing parent directory, and read no character of the
	// path as part of SQLite's URI.
	path := filepath.Join(t.TempDir(), "nested", "a?b#c%41", Filename)
	s, err := OpenContextWith(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("Open must create the parent dir, got: %v", err)
	}
	s.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the database is not at its path: %v", err)
	}
}

// TestCompactReturnsSpaceToTheFilesystem asserts that compaction hands freed pages
// back to the filesystem rather than merely to SQLite's freelist.
//
// Scope, honestly: this covers the plain case and would catch the VACUUM going away.
// It does NOT reproduce the WAL-with-live-reader condition that made the real bug —
// `sermoctl state compact` leaving a 1.4 GB file holding 11 MB — and it passes with or
// without the trailing checkpoint. Two attempts to reproduce that condition failed in
// opposite directions: with no reader, VACUUM truncates on its own; with a held read
// transaction, the checkpoint cannot truncate at all, which is not what a daemon does
// either. The ordering fix in Store.compact was verified against a live host instead:
// after `state compact` the database held 90 pages in a 157 MB file, and a checkpoint
// took it to 360 KB.
func TestCompactReturnsSpaceToTheFilesystem(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, Filename)
	s, err := OpenContextWith(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("OpenContextWith: %v", err)
	}
	defer s.Close()

	at := time.Date(2026, 7, 30, 10, 0, 0, 0, time.UTC)
	for minute := range 600 {
		when := at.Add(time.Duration(minute) * time.Minute)
		for svc := range 20 {
			service := fmt.Sprintf("svc-%02d", svc)
			if err := s.RecordSLA(service, true, when); err != nil {
				t.Fatalf("RecordSLA: %v", err)
			}
			if err := s.RecordMeasurement(service, "check", float64(minute), when); err != nil {
				t.Fatalf("RecordMeasurement: %v", err)
			}
		}
	}
	if err := s.compact(context.Background()); err != nil {
		t.Fatalf("compact (grow): %v", err)
	}
	grown := fileSize(t, path)

	if _, err := s.pruneBefore(context.Background(), at.Add(1000*time.Hour)); err != nil {
		t.Fatalf("pruneBefore: %v", err)
	}
	if err := s.compact(context.Background()); err != nil {
		t.Fatalf("compact (shrink): %v", err)
	}
	if shrunk := fileSize(t, path); shrunk >= grown {
		t.Fatalf("file did not shrink: %d bytes before compaction, %d after; freed pages must be returned to the filesystem, not just to the freelist", grown, shrunk)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Size()
}

func TestBulkServiceStatesMatchIndividualReads(t *testing.T) {
	store := openTemp(t)
	if err := store.SetActive("web", false, SourceCLI); err != nil {
		t.Fatal(err)
	}
	if err := store.SetOperationSettling("web", OperationSettlingSettling); err != nil {
		t.Fatal(err)
	}
	monitors, err := store.MonitorStates()
	if err != nil {
		t.Fatal(err)
	}
	want, found, err := store.MonitorState("web")
	if err != nil || !found || monitors["web"] != want {
		t.Fatalf("monitors=%v individual=%v found=%v err=%v", monitors, want, found, err)
	}
	settling, err := store.OperationSettlingStates()
	if err != nil {
		t.Fatal(err)
	}
	transition, found, err := store.OperationSettling("web")
	if err != nil || !found || settling["web"] != transition {
		t.Fatalf("settling=%v individual=%v found=%v err=%v", settling, transition, found, err)
	}
}

// A transaction holding the single write connection still finds its cached
// statements while another write prepares a new one and waits for that
// connection: the cache lock is never held across a prepare.
func TestStatementCacheNeverHoldsItsLockWhilePreparing(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	if err := s.statements.warm(ctx, s.db.PrepareContext, deleteServiceCheckSnapshotSQL); err != nil {
		t.Fatalf("warm: %v", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	waits := s.db.Stats().WaitCount
	prepared := make(chan error, 1)
	go func() {
		// Not cached yet: preparing it waits for the connection tx holds.
		_, err := s.exec(ctx, deleteWatchCheckSnapshotSQL, "clock", "result")
		prepared <- err
	}()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	giveUp := time.After(5 * time.Second)
	for s.db.Stats().WaitCount == waits {
		select {
		case <-poll.C:
		case <-giveUp:
			t.Fatal("the second write never waited for the connection")
		}
	}

	inTx := make(chan error, 1)
	go func() { inTx <- s.statements.execInTx(ctx, tx, deleteServiceCheckSnapshotSQL, "web", "http") }()
	select {
	case err := <-inTx:
		if err != nil {
			t.Fatalf("execInTx: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the transaction blocked on the statement cache while a prepare waited for its connection")
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := <-prepared; err != nil {
		t.Fatalf("waiting write: %v", err)
	}
}

// A caller that observed one operation must not clear the marker of the next.
func TestClearOperationSettlingPhaseLeavesAnotherPhase(t *testing.T) {
	s := openTemp(t)
	if err := s.SetOperationSettling("web", OperationSettlingRunning); err != nil {
		t.Fatalf("SetOperationSettling: %v", err)
	}
	if err := s.ClearOperationSettlingPhase("web", OperationSettlingSettling); err != nil {
		t.Fatalf("ClearOperationSettlingPhase: %v", err)
	}
	if _, found, err := s.OperationSettling("web"); err != nil || !found {
		t.Fatalf("running marker: found=%v err=%v, want it kept", found, err)
	}
	if err := s.ClearOperationSettlingPhase("web", OperationSettlingRunning); err != nil {
		t.Fatalf("ClearOperationSettlingPhase: %v", err)
	}
	if _, found, err := s.OperationSettling("web"); err != nil || found {
		t.Fatalf("marker in the named phase: found=%v err=%v, want it cleared", found, err)
	}
}

func TestReplaceOperationSettlingPhaseMovesOnlyTheNamedPhase(t *testing.T) {
	s := openTemp(t)
	written := time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return written }
	if err := s.SetOperationSettling("web", OperationSettlingRelaunched); err != nil {
		t.Fatalf("SetOperationSettling: %v", err)
	}
	s.now = func() time.Time { return written.Add(time.Hour) }

	if err := s.ReplaceOperationSettlingPhase("web", OperationSettlingRunning, OperationSettlingSettling); err != nil {
		t.Fatalf("ReplaceOperationSettlingPhase: %v", err)
	}
	if rec, found, err := s.OperationSettling("web"); err != nil || !found || rec.Phase != OperationSettlingRelaunched {
		t.Fatalf("marker in another phase = %+v found=%v err=%v, want it kept", rec, found, err)
	}

	if err := s.ReplaceOperationSettlingPhase("web", OperationSettlingRelaunched, OperationSettlingSettling); err != nil {
		t.Fatalf("ReplaceOperationSettlingPhase: %v", err)
	}
	rec, found, err := s.OperationSettling("web")
	if err != nil || !found || rec.Phase != OperationSettlingSettling || !rec.UpdatedAt.Equal(written) {
		t.Fatalf("moved marker = %+v found=%v err=%v, want settling at the original time", rec, found, err)
	}
}
