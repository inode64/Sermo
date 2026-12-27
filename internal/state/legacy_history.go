package state

// Conversion of the history an earlier release stored.
//
// sla_archive and metric_archive repeated the whole series name in the key of
// every row. sla_history and metric_history hold the same buckets under the
// series' id, in about 60 % of the space. The new tables have new names so an
// earlier binary opening a converted database creates its own empty ones and
// works, instead of failing on columns it does not know.
//
// Only sermod converts, once at startup. Opening the database never does: the
// sermod still running may be the release that writes the old tables, and a
// sermoctl that dropped them would fail its batches until it is restarted.

import (
	"context"
	"database/sql"
	"fmt"
)

// legacyArchive is one table of the earlier layout and the statements that move
// its rows. Both statements read it in primary-key order, so the new rows are
// appended instead of scattered.
type legacyArchive struct {
	table  string
	series string
	rows   string
}

// The copies add to a bucket that already exists. That happens after a rollback:
// the earlier binary recorded into tables of its own while the converted ones kept
// what came before, so the two never hold the same sample.
var legacyArchives = [2]legacyArchive{
	{
		table: "sla_archive",
		series: `INSERT INTO history_series (scope, service, check_name, metric)
			SELECT '` + seriesScopeSLA + `', service, check_name, ''
			  FROM sla_archive WHERE true
			 GROUP BY res, service, check_name
			ON CONFLICT DO NOTHING;`,
		// Both halves of a minute interrupted by the change of binary may count it
		// as affected, so the sum is capped at the minutes the bucket spans.
		rows: `INSERT INTO sla_history (res, series, bucket, up_count, total_count, down_buckets)
			SELECT a.res, s.id, a.bucket, a.up_count, a.total_count, a.down_buckets
			  FROM sla_archive AS a
			 CROSS JOIN history_series AS s
			    ON s.scope = '` + seriesScopeSLA + `' AND s.service = a.service
			   AND s.check_name = a.check_name AND s.metric = ''
			 WHERE true
			ON CONFLICT(res, series, bucket) DO UPDATE SET
			  up_count     = up_count + excluded.up_count,
			  total_count  = total_count + excluded.total_count,
			  down_buckets = min(down_buckets + excluded.down_buckets, res / 60);`,
	},
	{
		table: "metric_archive",
		series: `INSERT INTO history_series (scope, service, check_name, metric)
			SELECT scope, service, check_name, metric
			  FROM metric_archive WHERE true
			 GROUP BY res, scope, service, check_name, metric
			ON CONFLICT DO NOTHING;`,
		rows: `INSERT INTO metric_history (res, series, bucket, n, sum_v, min_v, max_v)
			SELECT a.res, s.id, a.bucket, a.n, a.sum_v, a.min_v, a.max_v
			  FROM metric_archive AS a
			 CROSS JOIN history_series AS s
			    ON s.scope = a.scope AND s.service = a.service
			   AND s.check_name = a.check_name AND s.metric = a.metric
			 WHERE true
			ON CONFLICT(res, series, bucket) DO UPDATE SET
			  n     = n + excluded.n,
			  sum_v = sum_v + excluded.sum_v,
			  min_v = min(min_v, excluded.min_v),
			  max_v = max(max_v, excluded.max_v);`,
	},
}

// HasLegacyHistory reports whether the database still holds history in the
// tables of an earlier release, which no read of this one consults.
func (s *Store) HasLegacyHistory(ctx context.Context) (bool, error) {
	present, err := s.legacyTables(ctx)
	if err != nil {
		return false, err
	}
	for _, archive := range present {
		var rows bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+archive.table+`)`).Scan(&rows); err != nil {
			return false, fmt.Errorf("inspect %s: %w", archive.table, err)
		}
		if rows {
			return true, nil
		}
	}
	return false, nil
}

// ConvertHistory moves the rows of the earlier tables into the current ones and
// drops those tables, returning the rows moved. It is one transaction: an
// interrupted conversion leaves the earlier tables whole for the next attempt.
func (s *Store) ConvertHistory(ctx context.Context) (int64, error) {
	present, err := s.legacyTables(ctx)
	if err != nil || len(present) == 0 {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin history conversion: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var moved int64
	for _, archive := range present {
		n, err := archive.convert(ctx, tx)
		if err != nil {
			return 0, fmt.Errorf("convert %s: %w", archive.table, err)
		}
		moved += n
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit history conversion: %w", err)
	}
	return moved, nil
}

// convert moves one table's rows and drops it. Its first statement writes, so
// the transaction waits for another process's write instead of failing to upgrade
// a read lock.
func (a legacyArchive) convert(ctx context.Context, tx *sql.Tx) (int64, error) {
	if _, err := tx.ExecContext(ctx, a.series); err != nil {
		return 0, fmt.Errorf("name its series: %w", err)
	}
	res, err := tx.ExecContext(ctx, a.rows)
	if err != nil {
		return 0, fmt.Errorf("copy its rows: %w", err)
	}
	moved, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read copied row count: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE `+a.table); err != nil {
		return 0, fmt.Errorf("drop it: %w", err)
	}
	return moved, nil
}

// legacyTables returns the earlier tables this database still has.
func (s *Store) legacyTables(ctx context.Context) ([]legacyArchive, error) {
	var present []legacyArchive
	for _, archive := range legacyArchives {
		var exists bool
		if err := s.db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = ?)`, archive.table,
		).Scan(&exists); err != nil {
			return nil, fmt.Errorf("look for %s: %w", archive.table, err)
		}
		if exists {
			present = append(present, archive)
		}
	}
	return present, nil
}
