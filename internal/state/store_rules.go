package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sermo/internal/rules"
	"slices"
	"time"
)

// RemediationRecord is the persisted automatic-remediation control state for one
// service.
type RemediationRecord struct {
	LastActionAt   time.Time
	RecentActions  []time.Time
	CurrentBackoff time.Duration
}

// WindowRecord is the persisted for/within and clear-window progress a rule
// and a watch share.
type WindowRecord struct {
	Consecutive      int
	History          []bool
	TrueSince        time.Time
	TimedHistory     []rules.WindowSample
	ClearConsecutive int
	ClearSince       time.Time
	// Rungs is a graded window's per-severity progress; nil when it never
	// graded a sample.
	Rungs []rules.EntryWindowSnapshot
}

// RuleWindowRecord is the persisted window progress for one rule, plus its
// firing episode.
type RuleWindowRecord struct {
	WindowRecord
	Firing bool
	// Severity is the open episode's high-water mark.
	Severity string
	// NotifiedSeverity is the gravest level the open episode notified at. A closed
	// one keeps both while its recovery is still owed, and "" otherwise.
	NotifiedSeverity string
}

// RemediationState returns a service's persisted automatic-remediation state.
// found is false when no action state has been recorded yet.
func (s *Store) RemediationState(service string) (RemediationRecord, bool, error) {
	var (
		lastActionAt     int64
		recentActions    string
		currentBackoffNS int64
	)
	found, err := scanOne(func() error {
		return s.reader.QueryRowContext(s.sqlCtx(),
			`SELECT last_action_at, recent_actions, current_backoff_ns
		   FROM remediation_state WHERE service = ?;`,
			service,
		).Scan(&lastActionAt, &recentActions, &currentBackoffNS)
	})
	if err != nil {
		return RemediationRecord{}, false, fmt.Errorf("load remediation state for %s: %w", service, err)
	}
	if !found {
		return RemediationRecord{}, false, nil
	}
	recent, err := decodeUnixNanos(recentActions)
	if err != nil {
		return RemediationRecord{}, false, err
	}
	return RemediationRecord{
		LastActionAt:   unixNanoTime(lastActionAt),
		RecentActions:  recent,
		CurrentBackoff: time.Duration(currentBackoffNS),
	}.withoutFuture(s.now()), true, nil
}

// withoutFuture drops the marks later than now. A restore runs after the wall
// clock may have gone back between two runs, and a cooldown or a window counted
// from a future mark would hold for as long as the clock skew. A future window
// sample is already dropped where the window reads it.
func (rec RemediationRecord) withoutFuture(now time.Time) RemediationRecord {
	rec.LastActionAt = notAfter(rec.LastActionAt, now)
	rec.RecentActions = slices.DeleteFunc(rec.RecentActions, func(at time.Time) bool { return at.After(now) })
	return rec
}

func (rec WindowRecord) withoutFuture(now time.Time) WindowRecord {
	rec.TrueSince = notAfter(rec.TrueSince, now)
	rec.ClearSince = notAfter(rec.ClearSince, now)
	for i := range rec.Rungs {
		rec.Rungs[i].TrueSince = notAfter(rec.Rungs[i].TrueSince, now)
	}
	return rec
}

// notAfter returns at, or the zero time when at is later than now.
func notAfter(at, now time.Time) time.Time {
	if at.After(now) {
		return time.Time{}
	}
	return at
}

// SetRemediationState upserts a service's automatic-remediation state. An empty
// record deletes any existing row.
func (s *Store) SetRemediationState(service string, rec RemediationRecord) error {
	if rec.LastActionAt.IsZero() && len(rec.RecentActions) == 0 && rec.CurrentBackoff == 0 {
		_, err := s.exec(s.sqlCtx(), `DELETE FROM remediation_state WHERE service = ?;`, service)
		if err != nil {
			return fmt.Errorf("clear remediation state for %s: %w", service, err)
		}
		return nil
	}
	recent, err := encodeUnixNanos(rec.RecentActions)
	if err != nil {
		return err
	}
	_, err = s.exec(s.sqlCtx(),
		`INSERT INTO remediation_state (service, last_action_at, recent_actions, current_backoff_ns)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(service) DO UPDATE SET
		   last_action_at     = excluded.last_action_at,
		   recent_actions     = excluded.recent_actions,
		   current_backoff_ns = excluded.current_backoff_ns;`,
		service, timeUnixNano(rec.LastActionAt), recent, int64(rec.CurrentBackoff),
	)
	if err != nil {
		return fmt.Errorf("set remediation state for %s: %w", service, err)
	}
	return nil
}

// RuleWindowStates returns the persisted for/within progress for a service's
// rules, keyed by rule name. A row that cannot be decoded is skipped: the map
// holds the others and the error names it. A failed read returns a nil map.
func (s *Store) RuleWindowStates(service string) (map[string]RuleWindowRecord, error) {
	rows, err := s.reader.QueryContext(s.sqlCtx(),
		`SELECT rule_name, consecutive, history, true_since, timed_history,
		        firing, clear_since, clear_consecutive, severity, notified_severity, severity_windows
		   FROM rule_window_state WHERE service = ? ORDER BY rule_name;`,
		service,
	)
	if err != nil {
		return nil, fmt.Errorf("load rule window states for %s: %w", service, err)
	}
	defer func() { _ = rows.Close() }()

	now := s.now()
	out := map[string]RuleWindowRecord{}
	var skipped []error
	for rows.Next() {
		var (
			name             string
			consecutive      int
			rawHistory       string
			trueSince        int64
			rawTimed         string
			firing           int
			clearSince       int64
			clearConsecutive int
			level            string
			notified         string
			rawRungs         string
		)
		if err := rows.Scan(&name, &consecutive, &rawHistory, &trueSince, &rawTimed, &firing, &clearSince, &clearConsecutive,
			&level, &notified, &rawRungs); err != nil {
			skipped = append(skipped, fmt.Errorf("scan rule window state for %s/%s: %w", service, name, err))
			continue
		}
		window, err := decodeWindowColumns(rawHistory, rawTimed, rawRungs)
		if err != nil {
			skipped = append(skipped, fmt.Errorf("decode rule window state for %s/%s: %w", service, name, err))
			continue
		}
		window.Consecutive, window.TrueSince = consecutive, unixNanoTime(trueSince)
		window.ClearConsecutive, window.ClearSince = clearConsecutive, unixNanoTime(clearSince)
		out[name] = RuleWindowRecord{
			WindowRecord:     window.withoutFuture(now),
			Severity:         level,
			NotifiedSeverity: notified,
			Firing:           firing != 0,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate rule window states for %s: %w", service, err)
	}
	return out, errors.Join(skipped...)
}

// decodeWindowColumns decodes the JSON columns of one stored window.
func decodeWindowColumns(history, timed, rungs string) (WindowRecord, error) {
	var rec WindowRecord
	err := json.Unmarshal([]byte(history), &rec.History)
	if err != nil {
		return WindowRecord{}, fmt.Errorf("decode history: %w", err)
	}
	if rec.TimedHistory, err = decodeRuleWindowSamples(timed); err != nil {
		return WindowRecord{}, err
	}
	if rec.Rungs, err = decodeSeverityWindows(rungs); err != nil {
		return WindowRecord{}, err
	}
	return rec, nil
}

// SetRuleWindowStates replaces the persisted rule-window state for a service.
// Passing an empty map removes stale rows for rules that no longer exist.
func (s *Store) SetRuleWindowStates(service string, records map[string]RuleWindowRecord) error {
	tx, err := s.db.BeginTx(s.sqlCtx(), nil)
	if err != nil {
		return fmt.Errorf("begin rule window state update for %s: %w", service, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(s.sqlCtx(), `DELETE FROM rule_window_state WHERE service = ?;`, service); err != nil {
		return fmt.Errorf("clear rule window states for %s: %w", service, err)
	}
	for _, name := range slices.Sorted(maps.Keys(records)) {
		if err := s.insertRuleWindowState(tx, service, name, records[name]); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit rule window states for %s: %w", service, err)
	}
	return nil
}

// RetainRuleStates deletes the remediation and rule-window state of every
// service keep rejects, so a service retired or disabled and configured again
// later starts without the old episode, window, cooldown or backoff.
func (s *Store) RetainRuleStates(keep func(service string) bool) error {
	services, err := s.distinctKeys("services with rule state",
		`SELECT service FROM remediation_state UNION SELECT service FROM rule_window_state ORDER BY service;`)
	if err != nil {
		return err
	}
	var errs []error
	for _, service := range services {
		if keep(service) {
			continue
		}
		errs = append(errs, s.SetRemediationState(service, RemediationRecord{}), s.SetRuleWindowStates(service, nil))
	}
	return errors.Join(errs...)
}

// distinctKeys returns the single text column a key-listing query selects;
// what names the keys in its errors.
func (s *Store) distinctKeys(what, query string, args ...any) ([]string, error) {
	rows, err := s.reader.QueryContext(s.sqlCtx(), query, args...)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("scan %s: %w", what, err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	return keys, nil
}

func (s *Store) insertRuleWindowState(tx *sql.Tx, service, name string, rec RuleWindowRecord) error {
	history, err := json.Marshal(rec.History)
	if err != nil {
		return fmt.Errorf("encode rule window history for %s/%s: %w", service, name, err)
	}
	timed, err := encodeRuleWindowSamples(rec.TimedHistory)
	if err != nil {
		return err
	}
	rungs, err := encodeSeverityWindows(rec.Rungs)
	if err != nil {
		return err
	}
	firing := boolInt(rec.Firing)
	if _, err := tx.ExecContext(s.sqlCtx(),
		`INSERT INTO rule_window_state (service, rule_name, consecutive, history, true_since, timed_history,
		                                firing, clear_since, clear_consecutive, severity, notified_severity, severity_windows)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		service, name, rec.Consecutive, string(history), timeUnixNano(rec.TrueSince), timed,
		firing, timeUnixNano(rec.ClearSince), rec.ClearConsecutive, rec.Severity, rec.NotifiedSeverity, rungs,
	); err != nil {
		return fmt.Errorf("insert rule window state for %s/%s: %w", service, name, err)
	}
	return nil
}

// The two JSON-encoded history columns (rule window timestamps and rule window
// samples) share one round-trip shape: marshal the rows that carry a timestamp,
// and on the way back drop any row whose timestamp did not survive. encodeRows
// and decodeRows own that shape so each column only describes its own row.

// column* name the JSON-encoded history columns in encode/decode errors.
const (
	columnUnixNanos         = "unix nanos"
	columnRuleWindowSamples = "rule window samples"
)

type ruleWindowSampleJSON struct {
	At int64 `json:"at"`
}

func encodeRuleWindowSamples(samples []rules.WindowSample) (string, error) {
	return encodeRows(columnRuleWindowSamples, samples, func(s rules.WindowSample) (ruleWindowSampleJSON, bool) {
		return ruleWindowSampleJSON{At: timeUnixNano(s.At)}, !s.At.IsZero()
	})
}

func decodeRuleWindowSamples(raw string) ([]rules.WindowSample, error) {
	return decodeRows(columnRuleWindowSamples, raw, func(s ruleWindowSampleJSON) (rules.WindowSample, bool) {
		return rules.WindowSample{At: unixNanoTime(s.At)}, s.At != 0
	})
}
