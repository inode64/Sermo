package state

import (
	"context"
	"database/sql"
	"fmt"
)

// storageSchema defines the complete current storage layout.
var storageSchema = []string{
	`CREATE TABLE IF NOT EXISTS watch_alarm_state (
		watch TEXT PRIMARY KEY,
		record TEXT NOT NULL
	);`,
	`CREATE TABLE IF NOT EXISTS monitor_state (
		service    TEXT PRIMARY KEY,
		active     INTEGER NOT NULL,
		source     TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);`,
	// event_log stores the operator-visible event/activity feed. Unlike the
	// runtime ring in sermod, this table survives daemon restarts so the web UI
	// and per-service detail panes can repopulate their recent history.
	`CREATE TABLE IF NOT EXISTS event_log (
			id      INTEGER PRIMARY KEY AUTOINCREMENT,
			at      INTEGER NOT NULL,
			service TEXT NOT NULL DEFAULT '',
			watch   TEXT NOT NULL DEFAULT '',
			kind    TEXT NOT NULL DEFAULT '',
			rule    TEXT NOT NULL DEFAULT '',
			action  TEXT NOT NULL DEFAULT '',
			status  TEXT NOT NULL DEFAULT '',
			message TEXT NOT NULL DEFAULT '',
			app     TEXT NOT NULL DEFAULT '',
			output  TEXT NOT NULL DEFAULT '',
			severity TEXT NOT NULL DEFAULT ''
		);`,
	// id is the rowid, which SQLite already appends to every index entry: these
	// indexes read in id order without naming it, and naming it would store it
	// twice. Only the prune looks events up by time.
	`CREATE INDEX IF NOT EXISTS event_log_time_idx ON event_log (at);`,
	// A target's newest events (RecentEventsForColumn, the dashboard's last event
	// per service) read in id order; these indexes serve them without sorting
	// every event of the target. Few events name an app, so that index leaves the
	// others out.
	`CREATE INDEX IF NOT EXISTS event_log_service_idx ON event_log (service);`,
	`CREATE INDEX IF NOT EXISTS event_log_app_idx ON event_log (app) WHERE app <> '';`,
	// Only operation outcomes and a few other audited actions carry a status,
	// so the newest outcome per service (LatestOperationOutcomes, the dashboard's
	// button marks) reads this small partial index instead of every event.
	`CREATE INDEX IF NOT EXISTS event_log_outcome_idx ON event_log (service, action) WHERE status <> '';`,
	// event_notify_state tracks externally delivered incident edges and reminders.
	// It is separate from the event log: detailed events remain auditable even
	// when repeated notifications are suppressed.
	`CREATE TABLE IF NOT EXISTS event_notify_state (
		incident_key TEXT NOT NULL,
		notifier     TEXT NOT NULL,
		phase        TEXT NOT NULL,
		active       INTEGER NOT NULL,
		last_sent_at INTEGER NOT NULL,
		subject      TEXT NOT NULL,
		body         TEXT NOT NULL,
		severity     TEXT NOT NULL DEFAULT '',
		alarm_epoch  TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (incident_key, notifier)
	);`,
	`CREATE INDEX IF NOT EXISTS event_notify_due_idx ON event_notify_state (notifier, active, last_sent_at);`,
	// remediation_state stores automatic remediation cooldown, rate-limit and
	// backoff state per service. It is control state, not historical metrics, so
	// daemon restarts must not reset when a rule may act again.
	`CREATE TABLE IF NOT EXISTS remediation_state (
		service            TEXT PRIMARY KEY,
		last_action_at     INTEGER NOT NULL DEFAULT 0,
		recent_actions     TEXT NOT NULL DEFAULT '[]',
		current_backoff_ns INTEGER NOT NULL DEFAULT 0
	);`,
	// rule_window_state stores each service rule's for/within progress so
	// restarting sermod does not make a pending rule start counting from zero.
	`CREATE TABLE IF NOT EXISTS rule_window_state (
		service     TEXT NOT NULL,
		rule_name   TEXT NOT NULL,
		consecutive INTEGER NOT NULL DEFAULT 0,
		history     TEXT NOT NULL DEFAULT '[]',
		true_since        INTEGER NOT NULL DEFAULT 0,
		timed_history     TEXT NOT NULL DEFAULT '[]',
		firing            INTEGER NOT NULL DEFAULT 0,
		clear_since       INTEGER NOT NULL DEFAULT 0,
		clear_consecutive INTEGER NOT NULL DEFAULT 0,
		severity          TEXT NOT NULL DEFAULT '',
		notified_severity TEXT NOT NULL DEFAULT '',
		severity_windows  TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (service, rule_name)
	);`,
	// global_state holds daemon-wide on/off flags that are not keyed by service
	// (currently the "panic_mode" toggle). It is control state, not metrics, so it
	// survives daemon restarts — clearing panic mode must be a deliberate act.
	`CREATE TABLE IF NOT EXISTS global_state (
		key        TEXT PRIMARY KEY,
		value      INTEGER NOT NULL,
		source     TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);`,
	// notification_mute holds an operator's time-bound mute of one service's or
	// watch's notifications, keyed like monitor_state, or of one notifier, under
	// its own key prefix. A row past its until no longer mutes; it stays until
	// the next mute or unmute of that key replaces or removes it.
	`CREATE TABLE IF NOT EXISTS notification_mute (
		key        TEXT PRIMARY KEY,
		until      TEXT NOT NULL,
		source     TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);`,
	// operation_settling suppresses service rules/alerts around manual or
	// automatic service operations. A row starts in phase "running" while the
	// operation is in progress, then moves to "settling" after a successful
	// relaunch until the worker has observed one active check cycle.
	`CREATE TABLE IF NOT EXISTS operation_settling (
		service    TEXT PRIMARY KEY,
		phase      TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);`,
	// service_restart_notice stores the principal process identity last observed
	// under the restart-notice uptime threshold. It is deliberately durable so a
	// sermod restart cannot repeat an already-delivered external-restart alert.
	`CREATE TABLE IF NOT EXISTS service_restart_notice (
		service     TEXT PRIMARY KEY,
		pid         INTEGER NOT NULL,
		start_ticks INTEGER NOT NULL DEFAULT 0,
		started_at  TEXT NOT NULL
	);`,
	// service_check_snapshot stores the latest service check result published by
	// each worker. It is current observable state, not history, so the web UI can
	// show the last real daemon-cycle reading immediately after a restart.
	`CREATE TABLE IF NOT EXISTS service_check_snapshot (
		service    TEXT NOT NULL,
		check_name TEXT NOT NULL,
		ok         INTEGER NOT NULL,
		condition  INTEGER NOT NULL,
		optional   INTEGER NOT NULL,
		skipped    INTEGER NOT NULL,
		unavailable INTEGER NOT NULL,
		observation TEXT NOT NULL,
		message    TEXT NOT NULL,
		data       TEXT NOT NULL,
		ran        INTEGER NOT NULL,
		at         INTEGER NOT NULL,
		check_type TEXT NOT NULL,
		config_id  TEXT NOT NULL,
		severity   TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (service, check_name)
	);`,
	// watch_check_snapshot stores the latest host-watch result per visible slot
	// (for example one slot per metric). It keeps /api/watches backed by daemon
	// cycle data across process restarts.
	`CREATE TABLE IF NOT EXISTS watch_check_snapshot (
		watch      TEXT NOT NULL,
		slot       TEXT NOT NULL,
		check_type TEXT NOT NULL,
		config_id  TEXT NOT NULL,
		ok         INTEGER NOT NULL,
		condition  INTEGER NOT NULL,
		optional   INTEGER NOT NULL,
		skipped    INTEGER NOT NULL,
		unavailable INTEGER NOT NULL,
		observation TEXT NOT NULL,
		message    TEXT NOT NULL,
		data       TEXT NOT NULL,
		ran        INTEGER NOT NULL,
		at         INTEGER NOT NULL,
		severity   TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (watch, slot)
	);`,
	// watch_runtime_state persists one watch slot's firing episode, notification
	// pacing, condition window and automatic-action policy state. This prevents a
	// daemon restart from turning an unchanged condition into a new episode.
	`CREATE TABLE IF NOT EXISTS watch_runtime_state (
		watch              TEXT NOT NULL,
		slot               TEXT NOT NULL,
		firing             INTEGER NOT NULL DEFAULT 0,
		unavailable        INTEGER NOT NULL DEFAULT 0,
		last_notify_at     INTEGER NOT NULL DEFAULT 0,
		consecutive        INTEGER NOT NULL DEFAULT 0,
		history            TEXT NOT NULL DEFAULT '[]',
		true_since         INTEGER NOT NULL DEFAULT 0,
		timed_history      TEXT NOT NULL DEFAULT '[]',
		last_action_at     INTEGER NOT NULL DEFAULT 0,
		recent_actions     TEXT NOT NULL DEFAULT '[]',
		current_backoff_ns INTEGER NOT NULL DEFAULT 0,
		clear_since        INTEGER NOT NULL DEFAULT 0,
		clear_consecutive INTEGER NOT NULL DEFAULT 0,
		severity           TEXT NOT NULL DEFAULT '',
		severity_windows   TEXT NOT NULL DEFAULT '',
		notified_severity  TEXT NOT NULL DEFAULT '',
		transition_severity TEXT NOT NULL DEFAULT '',
		offenders          TEXT NOT NULL DEFAULT '',
		notify_owed        INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (watch, slot)
	);`,
	// history_series names each stored series once; the history tables carry its
	// id. A name is several times longer than the rest of a row's key, and every
	// series has over a thousand rows. scope separates availability from the
	// check, service and daemon metrics (see the series scopes).
	`CREATE TABLE IF NOT EXISTS history_series (
		id         INTEGER PRIMARY KEY,
		scope      TEXT NOT NULL,
		service    TEXT NOT NULL,
		check_name TEXT NOT NULL,
		metric     TEXT NOT NULL,
		UNIQUE (scope, service, check_name, metric)
	);`,
	// sla_history holds availability at every stored resolution: res is the
	// bucket span in seconds, so the same table carries per-minute samples and
	// the coarser archives consolidated from them. down_buckets counts the
	// one-minute buckets that had at least one failed cycle, so a short outage
	// stays visible (and countable) after consolidation instead of being diluted
	// by the window's ratio.
	// res leads the primary key: every read knows it, and one resolution's rows
	// stay together, so consolidating a coarse one writes few pages. WITHOUT
	// ROWID stores the key once instead of duplicating it in a rowid table plus
	// its automatic index.
	`CREATE TABLE IF NOT EXISTS sla_history (
		res          INTEGER NOT NULL,
		series       INTEGER NOT NULL,
		bucket       INTEGER NOT NULL,
		up_count     INTEGER NOT NULL,
		total_count  INTEGER NOT NULL,
		down_buckets INTEGER NOT NULL,
		PRIMARY KEY (res, series, bucket)
	) WITHOUT ROWID;`,
	// metric_history is the numeric counterpart, holding every measured series at
	// every stored resolution. n/sum_v keep the average weight-correct across
	// resolutions, and min_v/max_v carry the extremes through consolidation so a
	// spike survives.
	`CREATE TABLE IF NOT EXISTS metric_history (
		res    INTEGER NOT NULL,
		series INTEGER NOT NULL,
		bucket INTEGER NOT NULL,
		n      INTEGER NOT NULL,
		sum_v  REAL    NOT NULL,
		min_v  REAL    NOT NULL,
		max_v  REAL    NOT NULL,
		PRIMARY KEY (res, series, bucket)
	) WITHOUT ROWID;`,
	// rollup_state records how far each coarser archive has consolidated its
	// source. It is the prune safety floor: a resolution is never deleted ahead
	// of the archive that still has to read it.
	`CREATE TABLE IF NOT EXISTS rollup_state (
		res       INTEGER PRIMARY KEY,
		watermark INTEGER NOT NULL
	) WITHOUT ROWID;`,
}

// retiredSchemaObjects are the tables and indexes earlier releases created and
// the current layout no longer reads. CREATE … IF NOT EXISTS never removes
// anything, so a database created before their retirement kept them: the old
// sample tables held most of some hosts' files, and the two archive indexes
// were still rewritten on every insert. Dropping a table drops its indexes.
// Removing an object from storageSchema means adding it here, except the archive
// tables whose rows ConvertHistory has to copy first.
var retiredSchemaObjects = []struct{ kind, name string }{
	{schemaObjectIndex, "event_log_app_at_idx"},
	{schemaObjectIndex, "event_log_at_idx"},
	{schemaObjectIndex, "event_log_service_at_idx"},
	{schemaObjectIndex, "event_log_service_id_idx"},
	{schemaObjectIndex, "event_log_service_outcome_idx"},
	{schemaObjectIndex, "metric_archive_res_bucket_idx"},
	{schemaObjectIndex, "sla_archive_res_bucket_idx"},
	{schemaObjectTable, "check_sla_sample"},
	{schemaObjectTable, "daemon_metric"},
	{schemaObjectTable, "measurement"},
	{schemaObjectTable, "measurement_metric"},
	{schemaObjectTable, "migration"},
	{schemaObjectTable, "process_uptime_span"},
	{schemaObjectTable, "service_metric"},
	{schemaObjectTable, "sla_sample"},
}

const (
	schemaObjectTable = "TABLE"
	schemaObjectIndex = "INDEX"
)

func (s *Store) initializeSchema(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin state schema: %w", err)
	}
	for _, stmt := range storageSchema {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("create state schema: %w", err)
		}
	}
	for _, obj := range retiredSchemaObjects {
		if _, err := tx.ExecContext(ctx, "DROP "+obj.kind+" IF EXISTS "+obj.name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("drop retired %s %s: %w", obj.kind, obj.name, err)
		}
	}
	if err := ensureStateColumns(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := dropOperationSettlingMetadata(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit state schema: %w", err)
	}
	return nil
}

// Tables and the shared column the additive migrations name.
const (
	tableRuleWindowState   = "rule_window_state"
	tableWatchRuntimeState = "watch_runtime_state"
	tableEventLog          = "event_log"
	tableEventNotifyState  = "event_notify_state"
	columnSeverity         = "severity"
	// severityColumnDecl declares a graded row's severity; empty is ungraded.
	severityColumnDecl = columnSeverity + " TEXT NOT NULL DEFAULT ''"
	// columnNotifiedSeverity keeps the gravest level an open episode notified.
	columnNotifiedSeverity     = "notified_severity"
	notifiedSeverityColumnDecl = columnNotifiedSeverity + " TEXT NOT NULL DEFAULT ''"
)

// stateColumnMigrations are additive columns introduced after their tables'
// first shipped shapes. CREATE TABLE IF NOT EXISTS never alters an existing
// table, so a pre-existing database otherwise keeps failing every write that
// names a new column. Defaults make old cache/control rows readable until the
// next cycle overwrites them. backfill, when set, runs once right after the
// column is added, to translate rows written under the older vocabulary.
var stateColumnMigrations = []struct {
	table    string
	column   string
	decl     string
	backfill string
}{
	{tableRuleWindowState, "firing", "firing INTEGER NOT NULL DEFAULT 0", ""},
	{tableRuleWindowState, "clear_since", "clear_since INTEGER NOT NULL DEFAULT 0", ""},
	{tableRuleWindowState, "clear_consecutive", "clear_consecutive INTEGER NOT NULL DEFAULT 0", ""},
	{tableServiceSnapshot, "check_type", "check_type TEXT NOT NULL DEFAULT ''", ""},
	{tableServiceSnapshot, "unavailable", "unavailable INTEGER NOT NULL DEFAULT 0", ""},
	{tableServiceSnapshot, "observation", "observation TEXT NOT NULL DEFAULT ''", ""},
	{tableServiceSnapshot, "config_id", "config_id TEXT NOT NULL DEFAULT ''", ""},
	{tableServiceSnapshot, columnSeverity, severityColumnDecl, ""},
	{tableWatchSnapshot, "check_type", "check_type TEXT NOT NULL DEFAULT ''", ""},
	{tableWatchSnapshot, "unavailable", "unavailable INTEGER NOT NULL DEFAULT 0", ""},
	{tableWatchSnapshot, "observation", "observation TEXT NOT NULL DEFAULT ''", ""},
	{tableWatchSnapshot, "config_id", "config_id TEXT NOT NULL DEFAULT ''", ""},
	{tableWatchSnapshot, columnSeverity, severityColumnDecl, ""},
	{tableWatchRuntimeState, "unavailable", "unavailable INTEGER NOT NULL DEFAULT 0", ""},
	{"service_restart_notice", "start_ticks", "start_ticks INTEGER NOT NULL DEFAULT 0", ""},
	// Severity used to be folded into the event kind: "warning" was an
	// advisory firing, an advisory check that went unavailable, or an advisory
	// manual probe failure, while "firing" and "alert" were errors. It is now
	// its own column: an advisory firing is kind "firing" graded warning, the
	// other two are kind "error" graded warning, and the one-shot notices (a
	// service restart, a reclaimed operation lock) are alerts graded warning.
	{tableEventLog, columnSeverity, severityColumnDecl,
		`UPDATE event_log SET
		   severity = CASE
		     WHEN kind = 'warning' THEN 'warning'
		     WHEN kind = 'alert' AND (rule = 'service-restart' OR message LIKE 'reclaimed stale operation lock%') THEN 'warning'
		     ELSE 'error' END,
		   kind = CASE
		     WHEN kind = 'warning' AND (action = 'probe' OR message LIKE 'check unavailable:%') THEN 'error'
		     WHEN kind = 'warning' THEN 'firing'
		     ELSE kind END
		 WHERE kind IN ('warning', 'firing', 'alert');`},
	{tableEventNotifyState, "alarm_epoch", "alarm_epoch TEXT NOT NULL DEFAULT ''", ""},
	{tableEventNotifyState, columnSeverity, severityColumnDecl,
		`UPDATE event_notify_state SET
		   severity = CASE phase WHEN 'warning' THEN 'warning' WHEN 'recovered' THEN '' ELSE 'error' END,
		   phase    = CASE phase WHEN 'warning' THEN 'firing' ELSE phase END;`},
	{tableRuleWindowState, columnSeverity, severityColumnDecl, ""},
	{tableRuleWindowState, columnNotifiedSeverity, notifiedSeverityColumnDecl, ""},
	{tableRuleWindowState, "severity_windows", "severity_windows TEXT NOT NULL DEFAULT ''", ""},
	{tableWatchRuntimeState, columnSeverity, severityColumnDecl, ""},
	{tableWatchRuntimeState, "severity_windows", "severity_windows TEXT NOT NULL DEFAULT ''", ""},
	{tableWatchRuntimeState, columnNotifiedSeverity, notifiedSeverityColumnDecl, ""},
	{tableWatchRuntimeState, "transition_severity", "transition_severity TEXT NOT NULL DEFAULT ''", ""},
	{tableWatchRuntimeState, "offenders", "offenders TEXT NOT NULL DEFAULT ''", ""},
	{tableWatchRuntimeState, "notify_owed", "notify_owed INTEGER NOT NULL DEFAULT 0", ""},
}

// ensureStateColumns adds any missing cache/control-table columns to a database
// created under an older schema.
func ensureStateColumns(ctx context.Context, tx *sql.Tx) error {
	for _, m := range stateColumnMigrations {
		present, err := columnExists(ctx, tx, m.table, m.column)
		if err != nil {
			return err
		}
		if present {
			continue
		}
		if _, err := tx.ExecContext(ctx, "ALTER TABLE "+m.table+" ADD COLUMN "+m.decl); err != nil {
			return fmt.Errorf("add %s.%s: %w", m.table, m.column, err)
		}
		if m.backfill == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, m.backfill); err != nil {
			return fmt.Errorf("backfill %s.%s: %w", m.table, m.column, err)
		}
	}
	return nil
}

func columnExists(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	var count int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", table, column,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("inspect %s.%s: %w", table, column, err)
	}
	return count > 0, nil
}

// dropOperationSettlingMetadata removes unused columns from older databases.
// Keep the phase and timestamp intact: pending transitions still suppress rules
// and alerts after a daemon restart. Run inside the schema transaction so a
// failed migration cannot leave a partially updated schema.
func dropOperationSettlingMetadata(ctx context.Context, tx *sql.Tx) error {
	for _, column := range []string{"action", "source"} {
		present, err := columnExists(ctx, tx, "operation_settling", column)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		if _, err := tx.ExecContext(ctx, "ALTER TABLE operation_settling DROP COLUMN "+column); err != nil {
			return fmt.Errorf("drop operation_settling.%s: %w", column, err)
		}
	}
	return nil
}
