package state

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// mustRollup consolidates the archives so windows served by a coarser resolution
// see the samples just recorded, which is what the daemon's maintenance pass does
// on its rollup interval.
func mustRollup(t *testing.T, s *Store, now time.Time) {
	t.Helper()
	if _, err := s.rollup(context.Background(), now); err != nil {
		t.Fatalf("rollup: %v", err)
	}
}

// slaTestService is the service every SLA test in this package records under, so
// mustRecord and archiveRow cannot read and write different series.
const slaTestService = "web"

// archiveRow reads one stored service-level bucket directly, so a test can assert
// what consolidation actually wrote rather than what a reader chose to show. The
// service-level series is keyed by an empty check name.
func archiveRow(t *testing.T, s *Store, res, bucket int64) (up, total, down int64, found bool) {
	t.Helper()
	rows, err := s.reader.QueryContext(context.Background(),
		`SELECT up_count, total_count, down_buckets FROM sla_history JOIN history_series ON id = series
		  WHERE res = ? AND service = ? AND check_name = ? AND bucket = ?;`,
		res, slaTestService, "", bucket)
	if err != nil {
		t.Fatalf("read %ds bucket: %v", res, err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			t.Fatalf("read %ds bucket: %v", res, err)
		}
		return 0, 0, 0, false
	}
	if err := rows.Scan(&up, &total, &down); err != nil {
		t.Fatalf("scan %ds bucket: %v", res, err)
	}
	return up, total, down, true
}

// TestSingleFailureSurvivesEveryResolution is the test the whole ladder exists
// for. One failed cycle inside one minute must still be visible in the day
// archive, four consolidation steps later: its ratio is diluted to almost nothing
// by a day's worth of cycles, but down_buckets stays at 1 so the renderer can
// still colour that day as affected.
func TestSingleFailureSurvivesEveryResolution(t *testing.T) {
	s := openTemp(t)
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	at := now.Add(-30 * time.Minute)

	// One minute with two cycles, one of them failed.
	mustRecord(t, s, true, at)
	mustRecord(t, s, false, at.Add(20*time.Second))
	// A full healthy hour around it, so the coarse buckets are dominated by
	// successes and the failure has to survive on down_buckets alone.
	for i := 1; i <= 60; i++ {
		mustRecord(t, s, true, at.Add(time.Duration(i)*time.Minute))
	}

	mustRollup(t, s, now)

	for _, res := range []int64{resMinute, res5Minutes, resHour, res6Hours, resDay} {
		bucket := alignBucket(at, res)
		up, total, down, found := archiveRow(t, s, res, bucket)
		if !found {
			t.Fatalf("%ds archive has no bucket for the failure", res)
		}
		if down != 1 {
			t.Fatalf("%ds bucket down_buckets=%d, want 1 (the one affected minute)", res, down)
		}
		if total-up != 1 {
			t.Fatalf("%ds bucket up=%d total=%d, want exactly one failed cycle", res, up, total)
		}
	}
}

// TestConsolidationCountsEveryAffectedMinute pins that three separate bad minutes
// do not collapse into one incident once they share a coarse bucket.
func TestConsolidationCountsEveryAffectedMinute(t *testing.T) {
	s := openTemp(t)
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Hour)

	for i := range 3 {
		minute := at.Add(time.Duration(i) * time.Minute)
		mustRecord(t, s, true, minute)
		mustRecord(t, s, false, minute.Add(20*time.Second))
	}

	mustRollup(t, s, now)

	_, _, down, found := archiveRow(t, s, resDay, alignBucket(at, resDay))
	if !found {
		t.Fatal("day archive has no bucket")
	}
	if down != 3 {
		t.Fatalf("day bucket down_buckets=%d, want 3 (one per affected minute)", down)
	}
}

// TestConsolidationIsExact pins that a coarse bucket reports exactly what its
// per-minute buckets do: same counters, and a weight-correct average rather than
// an average of averages.
func TestConsolidationIsExact(t *testing.T) {
	s := openTemp(t)
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Hour)

	// Deliberately uneven sample counts per minute: one sample in the first minute
	// and three in the second, so an unweighted mean would differ from the true one.
	if err := s.RecordMeasurement(slaTestService, "http", 100, at); err != nil {
		t.Fatalf("RecordMeasurement: %v", err)
	}
	for _, v := range []float64{10, 20, 30} {
		if err := s.RecordMeasurement(slaTestService, "http", v, at.Add(time.Minute)); err != nil {
			t.Fatalf("RecordMeasurement: %v", err)
		}
	}

	fine, err := s.MeasurementSummary(slaTestService, "http", 2*time.Hour, at.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("MeasurementSummary before rollup: %v", err)
	}
	mustRollup(t, s, now)

	// A day-wide window reads the day archive; a 2-hour one reads the hour archive.
	coarse, err := s.MeasurementSummary(slaTestService, "http", 300*24*time.Hour, now)
	if err != nil {
		t.Fatalf("MeasurementSummary after rollup: %v", err)
	}
	if coarse.Count != 4 {
		t.Fatalf("day archive count=%d, want 4", coarse.Count)
	}
	wantAvg := (100.0 + 10 + 20 + 30) / 4
	if coarse.Avg != wantAvg {
		t.Fatalf("day archive avg=%v, want %v (weighted by sample count, not a mean of means)", coarse.Avg, wantAvg)
	}
	if coarse.Min != 10 || coarse.Max != 100 {
		t.Fatalf("day archive min/max=%v/%v, want 10/100 (extremes carried through)", coarse.Min, coarse.Max)
	}
	// The finest resolution already agreed; consolidation must not have changed it.
	if fine.Count != coarse.Count || fine.Avg != coarse.Avg || fine.Min != coarse.Min || fine.Max != coarse.Max {
		t.Fatalf("per-minute summary %+v disagrees with consolidated %+v", fine, coarse)
	}
}

// TestRollupIsIdempotent pins that re-running consolidation replaces rather than
// accumulates, which is what lets every pass refresh the newest partial bucket.
func TestRollupIsIdempotent(t *testing.T) {
	s := openTemp(t)
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	at := now.Add(-30 * time.Minute)

	mustRecord(t, s, true, at)
	mustRecord(t, s, false, at.Add(time.Minute))

	mustRollup(t, s, now)
	first, firstTotal, firstDown, _ := archiveRow(t, s, resDay, alignBucket(at, resDay))
	for range 3 {
		mustRollup(t, s, now)
	}
	up, total, down, _ := archiveRow(t, s, resDay, alignBucket(at, resDay))
	if up != first || total != firstTotal || down != firstDown {
		t.Fatalf("after repeated rollups up/total/down = %d/%d/%d, want %d/%d/%d",
			up, total, down, first, firstTotal, firstDown)
	}
}

// TestRollupCascadesFromTheCoarserSource pins that each archive is derived from the
// one below it rather than from the per-minute samples, so a daemon that was down
// long enough for those to be pruned still fills the day archive.
func TestRollupCascadesFromTheCoarserSource(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	recorded := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)

	mustRecord(t, s, true, recorded)
	mustRecord(t, s, false, recorded.Add(time.Minute))
	mustRollup(t, s, recorded.Add(2*time.Minute))

	// Drop the per-minute rows the first pass consolidated, as retention would.
	if _, err := s.pruneArchive(ctx, archiveTables[0], resMinute, recorded.Add(time.Hour).Unix()); err != nil {
		t.Fatalf("prune per-minute archive: %v", err)
	}
	if _, _, _, found := archiveRow(t, s, resMinute, alignBucket(recorded, resMinute)); found {
		t.Fatal("per-minute bucket still present after prune")
	}

	// A later pass must still be able to rebuild the coarse archives.
	mustRollup(t, s, recorded.Add(2*time.Hour))
	up, total, down, found := archiveRow(t, s, resDay, alignBucket(recorded, resDay))
	if !found {
		t.Fatal("day archive lost its bucket once the per-minute rows were gone")
	}
	if up != 1 || total != 2 || down != 1 {
		t.Fatalf("day bucket up/total/down = %d/%d/%d, want 1/2/1", up, total, down)
	}
}

// TestRollupConsolidatesBothArchivesOverTheSameRange pins that the watermark is
// read once per resolution and applied to both tables. Advancing it after the
// first table made the second start from the new watermark, so metric history was
// only ever consolidated for the last few minutes and every window past the
// per-minute retention came back empty.
func TestRollupConsolidatesBothArchivesOverTheSameRange(t *testing.T) {
	s := openTemp(t)
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	at := now.Add(-30 * slaSpanDay) // far older than any coarse refresh window

	mustRecord(t, s, true, at)
	if err := s.RecordServiceMetric(slaTestService, "cpu", 42, at); err != nil {
		t.Fatalf("RecordServiceMetric: %v", err)
	}

	mustRollup(t, s, now)

	if _, total, _, found := archiveRow(t, s, resDay, alignBucket(at, resDay)); !found || total != 1 {
		t.Fatalf("sla day bucket found=%v total=%d, want the consolidated sample", found, total)
	}
	// The metric archive is consolidated second; it must cover the same range.
	stat, err := s.ServiceMetricSummary(slaTestService, "cpu", slaSpanYear, now)
	if err != nil {
		t.Fatalf("ServiceMetricSummary: %v", err)
	}
	if stat.Count != 1 || stat.Avg != 42 {
		t.Fatalf("metric day archive = %+v, want one sample of 42", stat)
	}
}

// TestPruneFloorsAtTheConsolidationWatermark pins the safety floor: an archive is
// never deleted ahead of the one that still has to read it, so a stalled
// consolidation delays reclaiming space instead of losing history.
func TestPruneFloorsAtTheConsolidationWatermark(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	at := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	mustRecord(t, s, true, at)

	// Long past the per-minute retention, but nothing has ever been consolidated,
	// so the watermark is zero and the prune must not touch the samples.
	now := at.Add(defaultRetention1m + time.Hour)
	if _, err := s.pruneArchives(ctx, now); err != nil {
		t.Fatalf("pruneArchives: %v", err)
	}
	if _, _, _, found := archiveRow(t, s, resMinute, alignBucket(at, resMinute)); !found {
		t.Fatal("per-minute bucket pruned before it was consolidated")
	}

	// Once consolidated, the same prune reclaims it.
	mustRollup(t, s, now)
	if _, err := s.pruneArchives(ctx, now); err != nil {
		t.Fatalf("pruneArchives after rollup: %v", err)
	}
	if _, _, _, found := archiveRow(t, s, resMinute, alignBucket(at, resMinute)); found {
		t.Fatal("per-minute bucket kept after it was consolidated and aged out")
	}
	if _, _, _, found := archiveRow(t, s, resDay, alignBucket(at, resDay)); !found {
		t.Fatal("day archive lost the consolidated bucket")
	}
}

// TestPruneMemoDoesNotStrandRows pins that the skip-if-already-issued memo cannot
// leave rows behind. The memo makes a prune a no-op when an equal or higher boundary
// already ran, so a later pass with a *higher* cutoff must still delete, and a later
// pass with a lower one must be a genuine no-op rather than a silent gap.
func TestPruneMemoDoesNotStrandRows(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	at := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)

	// Two per-minute buckets an hour apart, both consolidated so the safety floor
	// cannot be what keeps them.
	mustRecord(t, s, true, at)
	mustRecord(t, s, true, at.Add(time.Hour))
	mustRollup(t, s, at.Add(2*time.Hour))

	// A cutoff between them removes the older one only.
	if _, err := s.pruneBefore(ctx, at.Add(30*time.Minute)); err != nil {
		t.Fatalf("pruneBefore first: %v", err)
	}
	if _, _, _, found := archiveRow(t, s, resMinute, alignBucket(at, resMinute)); found {
		t.Fatal("older bucket survived a cutoff past it")
	}
	if _, _, _, found := archiveRow(t, s, resMinute, alignBucket(at.Add(time.Hour), resMinute)); !found {
		t.Fatal("newer bucket was removed by a cutoff before it")
	}

	// A lower cutoff now has nothing to do; the memo may skip it.
	if result, err := s.pruneBefore(ctx, at.Add(10*time.Minute)); err != nil || result.Archives != 0 {
		t.Fatalf("pruneBefore lower cutoff = %+v err=%v, want no rows removed", result, err)
	}

	// A higher cutoff must still delete, memo or not.
	if _, err := s.pruneBefore(ctx, at.Add(90*time.Minute)); err != nil {
		t.Fatalf("pruneBefore higher: %v", err)
	}
	if _, _, _, found := archiveRow(t, s, resMinute, alignBucket(at.Add(time.Hour), resMinute)); found {
		t.Fatal("the memo skipped a prune with a higher cutoff, stranding the bucket")
	}
}

// TestPruneBeforeKeepsBucketsStraddlingTheCutoff pins that an explicit operator
// cutoff never deletes samples newer than itself: a coarse bucket containing the
// cutoff cannot be split, so it is kept rather than dropped whole.
func TestPruneBeforeKeepsBucketsStraddlingTheCutoff(t *testing.T) {
	s := openTemp(t)
	now := time.Date(2026, 6, 7, 23, 0, 0, 0, time.UTC)
	mustRecord(t, s, true, now)
	mustRollup(t, s, now)

	// Midday cuts the day bucket in half; the sample itself is at 23:00, after it.
	cutoff := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	if _, err := s.pruneBefore(context.Background(), cutoff); err != nil {
		t.Fatalf("pruneBefore: %v", err)
	}
	if _, _, _, found := archiveRow(t, s, resDay, alignBucket(now, resDay)); !found {
		t.Fatal("a cutoff inside a day bucket deleted a sample newer than the cutoff")
	}
}

// TestConsolidationKeepsGapsAsGaps pins that an unmonitored period stays absent
// rather than becoming a zero-total bucket, which would render as a total outage.
func TestConsolidationKeepsGapsAsGaps(t *testing.T) {
	s := openTemp(t)
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	at := now.Add(-2 * time.Hour)

	mustRecord(t, s, true, at)
	mustRollup(t, s, now)

	// The hour after the sample was never monitored; it must have no bucket at all.
	if _, _, _, found := archiveRow(t, s, resHour, alignBucket(at.Add(time.Hour), resHour)); found {
		t.Fatal("an unmonitored hour produced a bucket; a gap would render as downtime")
	}
}

// TestArchiveLadderIsConsolidatable turns the two properties the cascade silently
// depends on into gates. Consolidation re-keys with `bucket / target * target` and
// groups by the same span, which is only exact when each rung is a whole multiple of
// the one below it — inserting a plausible 4-hour rung (14400, not a divisor of
// 21600) would produce wrong coarse buckets with no test failing.
func TestArchiveLadderIsConsolidatable(t *testing.T) {
	ladder := DefaultRetention().archives()
	for i := 1; i < len(ladder); i++ {
		source, target := ladder[i-1].Res, ladder[i].Res
		if target <= source {
			t.Fatalf("rung %d res=%d is not coarser than its source %d", i, target, source)
		}
		if target%source != 0 {
			t.Fatalf("rung %d res=%d is not a whole multiple of its source %d", i, target, source)
		}
	}
}

func TestArchiveForPicksTheFinestCoveringResolution(t *testing.T) {
	retention := DefaultRetention()
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name string
		span time.Duration
		want int64
	}{
		{"hour window", time.Hour, resMinute},
		{"per-minute retention edge", defaultRetention1m, resMinute},
		{"just past per-minute retention", defaultRetention1m + time.Second, res5Minutes},
		{"day window", slaSpanDay, res5Minutes},
		{"week window", slaSpanWeek, resHour},
		{"month window", slaSpanMonth, res6Hours},
		{"year window", slaSpanYear, resDay},
		{"past every retention", 10 * slaSpanYear, resDay},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := retention.archiveFor(now.Add(-tc.span), now).Res; got != tc.want {
				t.Fatalf("archiveFor(span %s) = %ds, want %ds", tc.span, got, tc.want)
			}
		})
	}
}

// TestSLAWindowTotalsMatchTheirSeries pins that a report window and the series
// drawn for the same range resolve to and aggregate the same archive rows.
func TestSLAWindowTotalsMatchTheirSeries(t *testing.T) {
	s := openTemp(t)
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)

	// Samples spread widely enough that the five windows resolve to five different
	// archives, including a failure so the counters are not trivially equal.
	for _, ago := range []time.Duration{
		time.Minute, 30 * time.Minute, 6 * time.Hour, 3 * slaSpanDay, 20 * slaSpanDay, 200 * slaSpanDay,
	} {
		mustRecord(t, s, ago != 30*time.Minute, now.Add(-ago))
	}
	mustRollup(t, s, now)

	report, err := s.SLAReport(slaTestService, now)
	if err != nil {
		t.Fatalf("SLAReport: %v", err)
	}
	for i, w := range SLAWindows {
		points, seriesErr := s.SLASeries(slaTestService, now.Add(-w.Span), now)
		if seriesErr != nil {
			t.Fatalf("SLASeries(%s): %v", w.Name, seriesErr)
		}
		var seriesUp, seriesTotal, seriesDown int64
		for _, point := range points {
			seriesUp += point.Up
			seriesTotal += point.Total
			seriesDown += point.DownBuckets
		}
		if seriesUp != report[i].Up || seriesTotal != report[i].Total || seriesDown != report[i].DownBuckets {
			t.Fatalf("window %s: series totals %d/%d/%d disagree with report %d/%d/%d",
				w.Name, seriesUp, seriesTotal, seriesDown,
				report[i].Up, report[i].Total, report[i].DownBuckets)
		}
	}
}

// TestRecordSLATracksDownBucketsWithinAMinute covers the upsert's CASE: SQLite
// evaluates every SET expression against the pre-update row, so the accumulated
// counters have to be recomputed from excluded rather than read back.
func TestRecordSLATracksDownBucketsWithinAMinute(t *testing.T) {
	s := openTemp(t)
	base := time.Date(2026, 6, 7, 10, 0, 0, 0, time.UTC)
	bucket := alignBucket(base, resMinute)

	mustRecord(t, s, true, base)
	if _, _, down, _ := archiveRow(t, s, resMinute, bucket); down != 0 {
		t.Fatalf("after one healthy cycle down_buckets=%d, want 0", down)
	}

	// Second cycle in the same minute fails: the minute becomes affected.
	mustRecord(t, s, false, base.Add(20*time.Second))
	if _, _, down, _ := archiveRow(t, s, resMinute, bucket); down != 1 {
		t.Fatalf("after a failed cycle down_buckets=%d, want 1", down)
	}

	// A third healthy cycle must not clear it: the minute still saw a failure.
	mustRecord(t, s, true, base.Add(40*time.Second))
	up, total, down, _ := archiveRow(t, s, resMinute, bucket)
	if up != 2 || total != 3 || down != 1 {
		t.Fatalf("up/total/down = %d/%d/%d, want 2/3/1", up, total, down)
	}
}

// TestShortRetentionDoesNotLoseConsolidatedHistory pins that pruning keeps every
// source bucket the next consolidation pass still re-reads. Each pass replaces
// the trailing refresh buckets of the coarser archive, so pruning their source
// rows first would overwrite a complete coarse sum with a partial one.
func TestShortRetentionDoesNotLoseConsolidatedHistory(t *testing.T) {
	tests := []struct {
		name string
		set  func(*Retention)
	}{
		{"per-minute below the 5m refresh window", func(r *Retention) { r.Minute = 2 * time.Minute }},
		{"5m below the 1h refresh window", func(r *Retention) { r.FiveMinutes = 30 * time.Minute }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			retention := DefaultRetention()
			tt.set(&retention)
			s, err := OpenContextWith(ctx, filepath.Join(t.TempDir(), Filename), Options{Retention: retention})
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			t.Cleanup(func() { s.Close() })

			// One healthy cycle per minute for an hour, with the daemon's maintenance
			// pass every five minutes at an unaligned offset, then passes past the
			// next 6-hour boundary, the first one at which the daily archive reads
			// the hour again, so every refresh window that covers it has closed.
			start := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
			const minutes = 60
			const passEvery = 5
			const tail = 6*60 + 2*passEvery
			for i := range minutes + tail {
				if i < minutes {
					mustRecord(t, s, true, start.Add(time.Duration(i)*time.Minute+10*time.Second))
				}
				if (i+1)%passEvery == 0 {
					if _, err := s.Maintain(ctx, start.Add(time.Duration(i+1)*time.Minute+30*time.Second)); err != nil {
						t.Fatalf("Maintain: %v", err)
					}
				}
			}

			for _, res := range []int64{resHour, res6Hours, resDay} {
				if _, total, _, found := archiveRow(t, s, res, alignBucket(start, res)); !found || total != minutes {
					t.Fatalf("%ds bucket total=%d found=%v, want %d (no sample lost to an early prune)", res, total, found, minutes)
				}
			}
		})
	}
}

// A wall clock that steps back must not rewind the consolidation watermark: the
// prune already dropped fine rows below the old watermark, so re-consolidating
// from an earlier one would overwrite complete coarse buckets with the sum of
// what is left.
func TestRollupWatermarkNeverMovesBack(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	at := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	mustRecord(t, s, true, at)
	mustRecord(t, s, false, at.Add(time.Minute))
	now := at.Add(time.Hour)
	mustRollup(t, s, now)

	// Retention drops the first per-minute row, which the consolidation already
	// carried up the ladder.
	if _, err := s.pruneArchive(ctx, archiveTables[0], resMinute, at.Add(time.Minute).Unix()); err != nil {
		t.Fatalf("prune per-minute archive: %v", err)
	}
	mustRollup(t, s, at.Add(-24*time.Hour)) // the clock stepped back a day
	mustRollup(t, s, now)                   // and came back

	if up, total, down, found := archiveRow(t, s, resDay, alignBucket(at, resDay)); !found || up != 1 || total != 2 || down != 1 {
		t.Fatalf("day bucket up/total/down = %d/%d/%d (found %v), want the complete 1/2/1", up, total, down, found)
	}
}

// A pass under a clock running ahead (a boot before time sync) leaves the
// watermark in the future. Once the clock is corrected the samples below that
// mark must still reach the coarser archives: they exist nowhere else after the
// per-minute retention, and a lower watermark is not an option (see
// TestRollupWatermarkNeverMovesBack).
func TestRollupKeepsConsolidatingBelowAWatermarkAhead(t *testing.T) {
	s := openTemp(t)
	start := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	mustRecord(t, s, true, start)
	mustRollup(t, s, start.Add(time.Minute))
	mustRollup(t, s, start.Add(2*time.Hour)) // the clock ran two hours ahead

	var want int64
	for minute := 5; minute <= 90; minute += 5 {
		at := start.Add(time.Duration(minute) * time.Minute)
		mustRecord(t, s, true, at)
		want++
		mustRollup(t, s, at.Add(5*time.Minute))
	}
	if watermark, err := s.rollupWatermark(t.Context(), res5Minutes); err != nil || watermark != alignBucket(start.Add(2*time.Hour), res5Minutes) {
		t.Fatalf("5-minute watermark = %d, %v; want it held, not moved back", watermark, err)
	}
	mustRollup(t, s, start.Add(7*time.Hour)) // the 6-hour source starts a bucket
	for minute := 5; minute <= 85; minute += 5 {
		bucket := alignBucket(start.Add(time.Duration(minute)*time.Minute), res5Minutes)
		if _, total, _, found := archiveRow(t, s, res5Minutes, bucket); !found || total != 1 {
			t.Fatalf("5-minute bucket %d past the start: total %d (found %v), want the sample", minute, total, found)
		}
	}
	if _, total, _, found := archiveRow(t, s, resDay, alignBucket(start, resDay)); !found || total != want+1 {
		t.Fatalf("day bucket total %d (found %v), want every one of the %d samples", total, found, want+1)
	}
}

// The refresh following a clock behind the watermark can reach a coarse bucket
// whose fine rows the prune already dropped. What is left of them never replaces
// the complete total, in either table.
func TestRollupNeverShrinksAConsolidatedBucket(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	at := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	for minute := range 3 {
		sample := at.Add(time.Duration(minute) * time.Minute)
		mustRecord(t, s, true, sample)
		if err := s.RecordServiceMetric(slaTestService, "cpu", 42, sample); err != nil {
			t.Fatalf("RecordServiceMetric: %v", err)
		}
	}
	mustRollup(t, s, at.Add(time.Hour))

	for _, table := range archiveTables {
		if _, err := s.pruneArchive(ctx, table, resMinute, at.Add(2*time.Minute).Unix()); err != nil {
			t.Fatalf("prune per-minute %s: %v", table.name, err)
		}
	}
	mustRollup(t, s, at.Add(3*time.Minute)) // the clock stepped back

	if _, total, _, found := archiveRow(t, s, res5Minutes, alignBucket(at, res5Minutes)); !found || total != 3 {
		t.Fatalf("5-minute SLA bucket total %d (found %v), want the complete 3", total, found)
	}
	points, err := s.series(serviceRuntimeSeries(slaTestService, "cpu"), at.Add(-24*time.Hour), at.Add(time.Minute))
	if err != nil {
		t.Fatalf("series: %v", err)
	}
	if len(points) != 1 || points[0].N != 3 {
		t.Fatalf("5-minute metric points = %+v, want the one complete bucket of 3 samples", points)
	}
}

// TestRollupFollowsItsSourceBuckets pins the consolidation cadence: an archive is
// rewritten only once its source has started a new bucket, so the 6-hour and
// daily archives stop rewriting every series on every pass, and a new process
// consolidates every archive once.
func TestRollupFollowsItsSourceBuckets(t *testing.T) {
	path := filepath.Join(t.TempDir(), Filename)
	s, err := OpenContextWith(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	start := time.Date(2026, 6, 7, 12, 0, 10, 0, time.UTC)
	day := alignBucket(start, resDay)
	dayTotal := func(s *Store) int64 {
		_, total, _, _ := archiveRow(t, s, resDay, day)
		return total
	}

	mustRecord(t, s, true, start)
	mustRollup(t, s, start.Add(5*time.Minute))
	if got := dayTotal(s); got != 1 {
		t.Fatalf("first pass day total = %d, want 1", got)
	}

	mustRecord(t, s, true, start.Add(6*time.Minute))
	mustRollup(t, s, start.Add(10*time.Minute))
	if _, total, _, _ := archiveRow(t, s, resHour, alignBucket(start, resHour)); total != 2 {
		t.Fatalf("hour total = %d, want 2: its 5-minute source started a bucket", total)
	}
	if got := dayTotal(s); got != 1 {
		t.Fatalf("day total = %d, want 1 until a 6-hour bucket starts", got)
	}
	mustRollup(t, s, start.Add(time.Hour))
	if _, total, _, _ := archiveRow(t, s, res6Hours, alignBucket(start, res6Hours)); total != 2 {
		t.Fatalf("6-hour total = %d, want 2 once an hour bucket started", total)
	}
	mustRollup(t, s, start.Add(6*time.Hour))
	if got := dayTotal(s); got != 2 {
		t.Fatalf("day total = %d, want 2 once a 6-hour bucket started", got)
	}

	mustRecord(t, s, true, start.Add(6*time.Hour+time.Minute))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenContextWith(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	mustRollup(t, s, start.Add(6*time.Hour+2*time.Minute))
	if got := dayTotal(s); got != 3 {
		t.Fatalf("day total after a restart = %d, want 3: a new process consolidates every archive", got)
	}
}
