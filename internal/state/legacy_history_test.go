package state

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

// createLegacyArchives creates the two archive tables of the earlier layout, as
// an earlier binary does when it opens a database.
func createLegacyArchives(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS sla_archive (
			res INTEGER NOT NULL, service TEXT NOT NULL, check_name TEXT NOT NULL, bucket INTEGER NOT NULL,
			up_count INTEGER NOT NULL, total_count INTEGER NOT NULL, down_buckets INTEGER NOT NULL,
			PRIMARY KEY (res, service, check_name, bucket)) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS metric_archive (
			res INTEGER NOT NULL, scope TEXT NOT NULL, service TEXT NOT NULL, check_name TEXT NOT NULL,
			metric TEXT NOT NULL, bucket INTEGER NOT NULL,
			n INTEGER NOT NULL, sum_v REAL NOT NULL, min_v REAL NOT NULL, max_v REAL NOT NULL,
			PRIMARY KEY (res, scope, service, check_name, metric, bucket)) WITHOUT ROWID`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
}

// moveToLegacy rewrites the store's history as an earlier release stored it.
func moveToLegacy(t *testing.T, s *Store) {
	t.Helper()
	createLegacyArchives(t, s.db)
	for _, stmt := range []string{
		`INSERT INTO sla_archive SELECT res, service, check_name, bucket, up_count, total_count, down_buckets
		   FROM sla_history JOIN history_series ON id = series`,
		`INSERT INTO metric_archive SELECT res, scope, service, check_name, metric, bucket, n, sum_v, min_v, max_v
		   FROM metric_history JOIN history_series ON id = series`,
		`DELETE FROM sla_history`, `DELETE FROM metric_history`, `DELETE FROM history_series`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
}

func countRows(t *testing.T, s *Store, table string) (n int64) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// recordEveryFamily records one sample of each kind of series. The check metric
// called "latency" shares every name column but the scope with the measured one.
func recordEveryFamily(t *testing.T, s *Store, value float64, up bool, at time.Time) {
	t.Helper()
	if err := s.WithBatch(context.Background(), func(b Batch) error {
		return errors.Join(
			b.RecordSLA("web", up, at),
			b.RecordCheckSLA("web", "http", up, at),
			b.RecordMeasurement("web", "http", value, at),
			b.RecordMetric("web", "http", "latency", 2*value, at),
			b.RecordServiceMetric("web", "cpu", 3*value, at),
			b.RecordDaemonMetric("cpu", 4*value, at),
		)
	}); err != nil {
		t.Fatal(err)
	}
}

// readEveryFamily returns what the public reads answer for those series in
// every window.
func readEveryFamily(t *testing.T, s *Store, now time.Time) []any {
	t.Helper()
	report, err := s.SLAReport("web", now)
	if err != nil {
		t.Fatal(err)
	}
	out := []any{report}
	add := func(v any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	for _, window := range SLAWindows {
		from := now.Add(-window.Span)
		add(s.SLASeries("web", from, now))
		add(s.CheckSLASeries("web", "http", from, now))
		add(s.MeasurementSeries("web", "http", from, now))
		add(s.MeasurementSummary("web", "http", window.Span, now))
		add(s.MetricSeries("web", "http", "latency", from, now))
		add(s.ServiceMetricSeries("web", "cpu", from, now))
		add(s.DaemonMetricSummary("cpu", window.Span, now))
	}
	return out
}

// legacyFixture returns a store whose history, spanning several resolutions, is
// in the earlier tables, together with what its reads answered before the move.
func legacyFixture(t *testing.T) (path string, s *Store, now time.Time, want []any) {
	t.Helper()
	path = filepath.Join(t.TempDir(), Filename)
	s, err := OpenContextWith(t.Context(), path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	now = time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	for i := range 40 {
		recordEveryFamily(t, s, float64(i)+0.25, i%7 != 0, now.Add(-time.Duration(40-i)*4*time.Minute))
	}
	mustRollup(t, s, now)
	want = readEveryFamily(t, s, now)
	moveToLegacy(t, s)
	return path, s, now, want
}

// TestConvertHistoryKeepsEveryRead pins the conversion: the reads answer exactly
// what they did, the earlier tables are gone, and converting or opening again
// changes nothing.
func TestConvertHistoryKeepsEveryRead(t *testing.T) {
	path, s, now, want := legacyFixture(t)
	rows := countRows(t, s, "sla_archive") + countRows(t, s, "metric_archive")
	if legacy, err := s.HasLegacyHistory(t.Context()); err != nil || !legacy {
		t.Fatalf("HasLegacyHistory = %v, %v; want true before converting", legacy, err)
	}
	if moved, err := s.ConvertHistory(t.Context()); err != nil || moved != rows {
		t.Fatalf("ConvertHistory = %d, %v; want %d rows", moved, err, rows)
	}
	for range 2 {
		if got := readEveryFamily(t, s, now); !reflect.DeepEqual(got, want) {
			t.Fatalf("reads after converting = %+v\nwant %+v", got, want)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		var err error
		if s, err = OpenContextWith(t.Context(), path, Options{}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		if moved, err := s.ConvertHistory(t.Context()); err != nil || moved != 0 {
			t.Fatalf("second ConvertHistory = %d, %v; want nothing to do", moved, err)
		}
	}
	if legacy, err := s.HasLegacyHistory(t.Context()); err != nil || legacy {
		t.Fatalf("HasLegacyHistory = %v, %v; want false after converting", legacy, err)
	}
}

// An earlier binary running on a converted database records into tables of its
// own. Converting again adds that stretch to what was already there, including
// the minute and the coarse buckets both sides hold a part of.
func TestConvertHistoryMergesAfterARollback(t *testing.T) {
	_, rolledBack, now, _ := legacyFixture(t)
	later := now.Add(20 * time.Second)
	recordEveryFamily(t, rolledBack, 100, false, now)
	mustRollup(t, rolledBack, later)

	_, straight, _, _ := legacyFixture(t)
	if _, err := straight.ConvertHistory(t.Context()); err != nil {
		t.Fatal(err)
	}
	recordEveryFamily(t, straight, 100, false, now)
	mustRollup(t, straight, later)

	if _, err := rolledBack.ConvertHistory(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := readEveryFamily(t, rolledBack, later), readEveryFamily(t, straight, later); !reflect.DeepEqual(got, want) {
		t.Fatalf("reads after merging = %+v\nwant %+v", got, want)
	}

	// The same failed minute seen by both sides is one affected minute.
	createLegacyArchives(t, rolledBack.db)
	if _, err := rolledBack.db.Exec(`INSERT INTO sla_archive VALUES (?, 'web', '', ?, 1, 2, 1)`, resMinute, alignBucket(now, resMinute)); err != nil {
		t.Fatal(err)
	}
	if _, err := rolledBack.ConvertHistory(t.Context()); err != nil {
		t.Fatal(err)
	}
	if up, total, down, _ := archiveRow(t, rolledBack, resMinute, alignBucket(now, resMinute)); up != 1 || total != 3 || down != 1 {
		t.Fatalf("merged minute = %d up of %d, %d affected; want 1 of 3, 1 affected", up, total, down)
	}
}

// A conversion that stops half way leaves the earlier tables whole, and the next
// attempt completes it.
func TestInterruptedConversionLeavesTheEarlierTables(t *testing.T) {
	path, s, now, want := legacyFixture(t)
	slaRows, metricRows := countRows(t, s, "sla_archive"), countRows(t, s, "metric_archive")
	// Without its target the metric copy fails, after the availability one ran.
	if _, err := s.db.Exec(`DROP TABLE metric_history`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConvertHistory(t.Context()); err == nil {
		t.Fatal("ConvertHistory succeeded without its target table")
	}
	if a, m, h := countRows(t, s, "sla_archive"), countRows(t, s, "metric_archive"), countRows(t, s, "sla_history"); a != slaRows || m != metricRows || h != 0 {
		t.Fatalf("after the failure: sla_archive %d, metric_archive %d, sla_history %d rows; want %d, %d, 0", a, m, h, slaRows, metricRows)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.ConvertHistory(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("ConvertHistory under a cancelled context = %v", err)
	}

	again, err := OpenContextWith(t.Context(), path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { again.Close() })
	if _, err := again.ConvertHistory(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := readEveryFamily(t, again, now); !reflect.DeepEqual(got, want) {
		t.Fatalf("reads after the retry = %+v\nwant %+v", got, want)
	}
}

// A sermoctl writing at that moment delays the conversion instead of failing it.
func TestConvertHistoryWaitsForAnotherWriter(t *testing.T) {
	path, s, _, _ := legacyFixture(t)
	other, err := OpenContextWith(t.Context(), path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	tx, err := other.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO event_log (at) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	committed := make(chan error, 1)
	time.AfterFunc(100*time.Millisecond, func() { committed <- tx.Commit() })
	if moved, err := s.ConvertHistory(t.Context()); err != nil || moved == 0 {
		t.Fatalf("ConvertHistory beside another writer = %d, %v; want it to wait", moved, err)
	}
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
}

// Opening the database, as sermoctl does, leaves the earlier tables to the
// sermod that may still be writing them.
func TestOpeningDoesNotConvertHistory(t *testing.T) {
	path, s, _, _ := legacyFixture(t)
	rows := countRows(t, s, "metric_archive")
	other, err := OpenContextWith(t.Context(), path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	if n := countRows(t, s, "metric_archive"); n != rows {
		t.Fatalf("metric_archive has %d rows after another process opened the database, want %d", n, rows)
	}
	// Tables an earlier binary only created hold no history to wait for.
	for _, table := range []string{"sla_archive", "metric_archive"} {
		if _, err := s.db.Exec(`DELETE FROM ` + table); err != nil {
			t.Fatal(err)
		}
	}
	if legacy, err := other.HasLegacyHistory(t.Context()); err != nil || legacy {
		t.Fatalf("HasLegacyHistory over empty tables = %v, %v; want false", legacy, err)
	}
}

// A series named for the first time in a batch that fails is named again by the
// next one.
func TestSeriesOfAFailedBatchIsRecordedAgain(t *testing.T) {
	s := openTemp(t)
	at := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	reject := errors.New("reject cycle")
	if err := s.WithBatch(t.Context(), func(b Batch) error {
		return errors.Join(b.RecordSLA("web", true, at), reject)
	}); !errors.Is(err, reject) {
		t.Fatalf("WithBatch error = %v, want %v", err, reject)
	}
	if n := countRows(t, s, "history_series"); n != 0 {
		t.Fatalf("%d series left by a rolled back batch, want 0", n)
	}
	recordEveryFamily(t, s, 1, true, at)
	if points, err := s.SLASeries("web", at, at); err != nil || len(points) != 1 || points[0].Total != 1 {
		t.Fatalf("SLASeries = %+v, %v; want one observed cycle", points, err)
	}
}

// A series is forgotten with its last bucket, whichever table held it, and
// recording it later starts it again.
func TestPruneForgetsSeriesWithoutBuckets(t *testing.T) {
	s := openTemp(t)
	old := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	recent := old.Add(48 * time.Hour)
	recordEveryFamily(t, s, 1, true, old)
	if err := errors.Join(s.RecordSLA("db", true, recent), s.RecordServiceMetric("db", "cpu", 1, recent)); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, "history_series"); n != 8 {
		t.Fatalf("%d series recorded, want 8", n)
	}
	if _, err := s.pruneBefore(t.Context(), recent); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, "history_series"); n != 2 {
		t.Fatalf("%d series after pruning, want the 2 that still have buckets", n)
	}
	recordEveryFamily(t, s, 5, true, recent)
	if stat, err := s.MeasurementSummary("web", "http", time.Hour, recent); err != nil || stat.Count != 1 || stat.Avg != 5 {
		t.Fatalf("summary after recording again = %+v, %v; want the new sample alone", stat, err)
	}
}

// Two processes naming and pruning the same series at once lose no sample.
func TestConcurrentStoresShareSeries(t *testing.T) {
	path := filepath.Join(t.TempDir(), Filename)
	at := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	const cycles = 20
	var stores [2]*Store
	for i := range stores {
		s, err := OpenContextWith(t.Context(), path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		stores[i] = s
	}
	var wg sync.WaitGroup
	for _, s := range stores {
		wg.Go(func() {
			for i := range cycles {
				if err := s.WithBatch(t.Context(), func(b Batch) error {
					return b.RecordMeasurement("web", "http", 1, at.Add(time.Duration(i)*time.Minute))
				}); err != nil {
					t.Errorf("WithBatch: %v", err)
				}
				if err := s.pruneSeries(t.Context(), 1); err != nil {
					t.Errorf("pruneSeries: %v", err)
				}
			}
		})
	}
	wg.Wait()
	stat, err := stores[0].MeasurementSummary("web", "http", time.Hour, at.Add(cycles*time.Minute))
	if err != nil || stat.Count != 2*cycles {
		t.Fatalf("summary = %+v, %v; want %d samples", stat, err, 2*cycles)
	}
	if n := countRows(t, stores[0], "history_series"); n != 1 {
		t.Fatalf("%d series, want the one both stores recorded", n)
	}
}
