package app

import (
	"maps"
	"slices"
	"time"

	"sermo/internal/rules"
	"sermo/internal/severity"
	"sermo/internal/state"
)

const (
	remediationStateSource = "remediation"
	ruleWindowStateSource  = "rule-windows"
)

func loadRuleState(store RuleStateStore, service string, ruleSet []rules.Rule) (*rules.RemediationState, map[string]*rules.WindowState, map[string]heldRecovery, []string) {
	remediation := &rules.RemediationState{}
	if store == nil {
		return remediation, nil, nil, nil
	}

	var warnings []string
	if rec, found, err := store.RemediationState(service); err != nil {
		warnings = append(warnings, "load remediation state: "+err.Error())
		remediation.Unread = true
	} else if found {
		remediation = remediationFromRecord(rec)
	}

	records, err := store.RuleWindowStates(service)
	if err != nil {
		warnings = append(warnings, "load rule window state: "+err.Error())
	}
	windows := windowsFromRecords(records, ruleSet)
	return remediation, windows, heldFromRecords(records, windows), warnings
}

// windowsFromRecords returns the stored windows of the rules in ruleSet, nil when
// records is nil because the store could not be read. A row that cannot be
// decoded is missing from records: its rule starts over and the next write
// replaces the row.
func windowsFromRecords(records map[string]state.RuleWindowRecord, ruleSet []rules.Rule) map[string]*rules.WindowState {
	if records == nil {
		return nil
	}
	plan := newRuleStatePlan(ruleSet)
	windows := make(map[string]*rules.WindowState, len(records))
	for name, rec := range records {
		if !plan.tracks(name) {
			continue
		}
		windows[name] = windowStateFromRecord(rec)
	}
	return windows
}

// heldFromRecords returns the recoveries still owed to someone: a closed window
// that names the level its episode notified at (see holdInRecords).
func heldFromRecords(records map[string]state.RuleWindowRecord, windows map[string]*rules.WindowState) map[string]heldRecovery {
	held := map[string]heldRecovery{}
	for name := range windows {
		if rec := records[name]; !rec.Firing && rec.NotifiedSeverity != "" {
			held[name] = heldRecovery{severity: severity.Level(rec.Severity), notified: severity.Level(rec.NotifiedSeverity), cut: true}
		}
	}
	return held
}

// holdInRecords marks the closed windows whose incident still has notifiers to
// tell, so that a daemon that stops first leaves the recovery to the next one.
func holdInRecords(records map[string]state.RuleWindowRecord, held map[string]heldRecovery) {
	for name, recovery := range held {
		if rec, ok := records[name]; ok && !rec.Firing && recovery.notified.Valid() {
			rec.Severity, rec.NotifiedSeverity = recovery.severity.String(), recovery.notified.String()
			records[name] = rec
		}
	}
}

// readUnreadWindows retries the read of the stored windows that failed at
// startup, before a rule counts on them.
func (w *Worker) readUnreadWindows() {
	if w.windowStore == nil {
		return
	}
	records, err := w.windowStore.RuleWindowStates(w.Service)
	reportPersistenceResult(w.emit, Event{Service: w.Service}, ruleWindowStateSource, "load rule window state", err)
	stored := windowsFromRecords(records, w.Rules)
	if stored == nil {
		return
	}
	w.windowStore = nil
	for name, recovery := range heldFromRecords(records, stored) {
		if window := w.windows[name]; window == nil || !window.Firing() {
			w.holdRecovery(name, recovery)
		}
	}
	w.windows = overlayOpenWindows(stored, w.windows)
}

// overlayOpenWindows returns stored with the episodes that opened while it could
// not be read, which are the current ones.
func overlayOpenWindows(stored, current map[string]*rules.WindowState) map[string]*rules.WindowState {
	for name, window := range current {
		if window.Firing() {
			stored[name] = window
		}
	}
	return stored
}

// ruleStatePersister returns the worker's PersistState. Nil windows are the ones
// not read yet: writing before a good read would erase the stored ones.
func ruleStatePersister(store RuleStateStore, emit func(Event), service string, ruleSet []rules.Rule) func(*rules.RemediationState, map[string]*rules.WindowState, map[string]heldRecovery) {
	if store == nil {
		return nil
	}
	plan := newRuleStatePlan(ruleSet)
	// Change-gated like the watch runtime state: a steady cycle whose rule
	// state matches the last successful persist writes nothing. The closure
	// runs only on its service's worker goroutine, so no locking is needed.
	var lastPrimed bool
	var lastRemediation state.RemediationRecord
	var lastWindows map[string]state.RuleWindowRecord
	return func(remediation *rules.RemediationState, windows map[string]*rules.WindowState, held map[string]heldRecovery) {
		// Writing before a good read would erase the stored cooldown.
		if remediation != nil && remediation.Unread {
			rec, _, err := store.RemediationState(service)
			reportPersistenceResult(emit, Event{Service: service}, remediationStateSource, "load remediation state", err)
			if err != nil {
				return
			}
			*remediation = *remediationFromRecord(rec)
		}
		remediationRecord := state.RemediationRecord{}
		if plan.hasRemediation {
			remediationRecord = remediationToRecord(remediation)
		}
		records := map[string]state.RuleWindowRecord{}
		for name, window := range windows {
			if !plan.tracks(name) || window == nil {
				continue
			}
			records[name] = ruleWindowRecord(window)
		}
		holdInRecords(records, held)
		if lastPrimed && remediationRecordsEqual(remediationRecord, lastRemediation) && ruleWindowMapsEqual(records, lastWindows) {
			return
		}

		context := "persist remediation state"
		if !plan.hasRemediation {
			context = "delete remediation state"
		}
		remediationErr := store.SetRemediationState(service, remediationRecord)
		reportPersistenceResult(emit, Event{Service: service}, remediationStateSource, context, remediationErr)
		if windows == nil {
			lastPrimed = false
			return
		}
		windowsErr := store.SetRuleWindowStates(service, records)
		reportPersistenceResult(emit, Event{Service: service}, ruleWindowStateSource, "persist rule window state", windowsErr)
		if remediationErr == nil && windowsErr == nil {
			lastPrimed, lastRemediation, lastWindows = true, remediationRecord, records
			return
		}
		// A partial failure (one of the two independent writes succeeded) leaves
		// the DB diverged from `last`. Drop the gate so the next cycle rewrites
		// both tables unconditionally, restoring the pre-gate self-healing.
		lastPrimed = false
	}
}

// remediationRecordsEqual compares records with time.Equal so monotonic-clock
// noise never defeats the change gate.
func remediationRecordsEqual(a, b state.RemediationRecord) bool {
	return a.LastActionAt.Equal(b.LastActionAt) && a.CurrentBackoff == b.CurrentBackoff &&
		slices.EqualFunc(a.RecentActions, b.RecentActions, time.Time.Equal)
}

func ruleWindowRecordsEqual(a, b state.RuleWindowRecord) bool {
	return windowRecordsEqual(a.WindowRecord, b.WindowRecord) && a.Firing == b.Firing &&
		a.Severity == b.Severity && a.NotifiedSeverity == b.NotifiedSeverity
}

func windowRecordsEqual(a, b state.WindowRecord) bool {
	return a.Consecutive == b.Consecutive && a.ClearConsecutive == b.ClearConsecutive &&
		a.TrueSince.Equal(b.TrueSince) && a.ClearSince.Equal(b.ClearSince) &&
		slices.Equal(a.History, b.History) &&
		slices.EqualFunc(a.TimedHistory, b.TimedHistory, windowSamplesEqual) &&
		(a.Rungs == nil) == (b.Rungs == nil) && slices.EqualFunc(a.Rungs, b.Rungs, entryWindowsEqual)
}

func windowSamplesEqual(x, y rules.WindowSample) bool { return x.At.Equal(y.At) }

// entryWindowsEqual compares persisted severity rungs with time.Equal, like
// the rest of the change gate.
func entryWindowsEqual(a, b rules.EntryWindowSnapshot) bool {
	return a.Consecutive == b.Consecutive && a.TrueSince.Equal(b.TrueSince) &&
		slices.Equal(a.History, b.History) && slices.EqualFunc(a.TimedHistory, b.TimedHistory, windowSamplesEqual)
}

func ruleWindowMapsEqual(a, b map[string]state.RuleWindowRecord) bool {
	return maps.EqualFunc(a, b, ruleWindowRecordsEqual)
}

type ruleStatePlan struct {
	names          map[string]bool
	hasRemediation bool
}

func newRuleStatePlan(ruleSet []rules.Rule) ruleStatePlan {
	plan := ruleStatePlan{names: make(map[string]bool, len(ruleSet))}
	for i := range ruleSet {
		switch ruleSet[i].Type {
		case rules.RuleRemediation:
			plan.names[ruleSet[i].Name] = true
			plan.hasRemediation = true
		case rules.RuleAlert:
			plan.names[ruleSet[i].Name] = true
		default: // guard rules keep no persisted window state
		}
	}
	return plan
}

func (p ruleStatePlan) tracks(name string) bool {
	return p.names[name]
}

func remediationFromRecord(rec state.RemediationRecord) *rules.RemediationState {
	return &rules.RemediationState{
		LastActionAt:   rec.LastActionAt,
		RecentActions:  append([]time.Time(nil), rec.RecentActions...),
		CurrentBackoff: rec.CurrentBackoff,
	}
}

func remediationToRecord(remediation *rules.RemediationState) state.RemediationRecord {
	if remediation == nil {
		return state.RemediationRecord{}
	}
	return state.RemediationRecord{
		LastActionAt:   remediation.LastActionAt,
		RecentActions:  append([]time.Time(nil), remediation.RecentActions...),
		CurrentBackoff: remediation.CurrentBackoff,
	}
}

func windowStateFromRecord(rec state.RuleWindowRecord) *rules.WindowState {
	if len(rec.History) == 0 {
		rec.History = nil
	}
	if len(rec.TimedHistory) == 0 {
		rec.TimedHistory = nil
	}
	return rules.WindowStateFromSnapshot(rules.WindowStateSnapshot{
		Consecutive:      rec.Consecutive,
		History:          rec.History,
		TrueSince:        rec.TrueSince,
		TimedHistory:     rec.TimedHistory,
		Firing:           rec.Firing,
		ClearConsecutive: rec.ClearConsecutive,
		ClearSince:       rec.ClearSince,
		Severity:         severity.Level(rec.Severity),
		NotifiedSeverity: severity.Level(rec.NotifiedSeverity),
		Rungs:            rec.Rungs,
	})
}

func ruleWindowRecord(window *rules.WindowState) state.RuleWindowRecord {
	snapshot := window.Snapshot()
	if len(snapshot.History) == 0 {
		snapshot.History = nil
	}
	if len(snapshot.TimedHistory) == 0 {
		snapshot.TimedHistory = nil
	}
	return state.RuleWindowRecord{
		Consecutive:      snapshot.Consecutive,
		History:          snapshot.History,
		TrueSince:        snapshot.TrueSince,
		TimedHistory:     snapshot.TimedHistory,
		ClearConsecutive: snapshot.ClearConsecutive,
		ClearSince:       snapshot.ClearSince,
		Rungs:            snapshot.Rungs,
		Firing:           snapshot.Firing,
		Severity:         snapshot.Severity.String(),
		NotifiedSeverity: snapshot.NotifiedSeverity.String(),
	}
}
