package app

import (
	"cmp"
	"context"

	"sermo/internal/checks"
	"sermo/internal/rules"
	"sermo/internal/severity"
	"sermo/internal/state"
)

const (
	watchStateDefaultSlot = checks.DataKeyResult
	watchStateAppPrefix   = "app:"
	// metricStateSlotPrefix opens the slot of each metric of a multi-metric watch.
	metricStateSlotPrefix = checks.DataKeyMetric + ":"
)

func (w *Watch) loadRuntimeState() {
	if w.StateStore == nil || w.stateLoaded {
		return
	}
	rec, found, loaded := readRuntimeRecord(w.StateStore, w.runtimeStateName(), w.runtimeStateSlot(), &w.policyState, func(err error) {
		reportPersistenceResult(w.emit, Event{Watch: w.Name}, w.runtimeStateSlot(), "load watch state", err)
	})
	w.stateLoaded = loaded
	if !found {
		return
	}
	w.persistedState = rec
	w.unavailable = w.unavailable || rec.Unavailable
	// An episode that opened while the record could not be read is the current
	// one.
	if w.firing {
		return
	}
	w.firing = rec.Firing
	w.lastNotifyAt, w.notifyOwed = rec.LastNotifyAt, rec.NotifyOwed
	// A graded episode without a notified severity is one a mute or a dry run
	// kept quiet, not a record from before severities were kept.
	w.legacyNotified = rec.Firing && rec.Severity == "" && rec.NotifiedSeverity == "" && !rec.LastNotifyAt.IsZero()
	w.transitionHeard = severity.Level(rec.TransitionSeverity)
	if !rec.Firing {
		w.recoveryOwed = owedRecovery{hook: severity.Level(rec.Severity), notify: severity.Level(rec.NotifiedSeverity)}
	}
	w.state = *watchWindowStateFromRecord(rec)
	w.stateRestored = true
}

// readRuntimeRecord reads a watch's stored record, action pacing included. After
// a failed read the pacing is unknown and stays marked so until a later cycle
// reads it; the caller must not write the record meanwhile, which would erase it.
func readRuntimeRecord(store WatchStateStore, name, slot string, pacing *rules.RemediationState, report func(error)) (rec state.WatchRuntimeRecord, found, loaded bool) {
	rec, found, err := store.WatchRuntimeState(name, slot)
	if err != nil || pacing.Unread {
		report(err)
	}
	if err != nil {
		pacing.Unread = true
		return state.WatchRuntimeRecord{}, false, false
	}
	*pacing = *remediationFromRecord(rec.Policy)
	return rec, found, true
}

func (w *Watch) persistRuntimeState() {
	if w.StateStore == nil || !w.stateLoaded {
		return
	}
	rec := w.runtimeRecord()
	if !w.stateDirty && watchRuntimeRecordsEqual(rec, w.persistedState) {
		return
	}
	err := w.StateStore.SetWatchRuntimeState(w.runtimeStateName(), w.runtimeStateSlot(), rec)
	w.stateDirty = err != nil
	if err == nil {
		w.persistedState = rec
	}
	reportPersistenceResult(w.emit, Event{Watch: w.Name}, w.runtimeStateSlot(), "persist watch state", err)
}

func (w *Watch) runtimeRecord() state.WatchRuntimeRecord {
	rec := state.WatchRuntimeRecord{
		Firing:             w.firing,
		Unavailable:        w.unavailable,
		LastNotifyAt:       w.lastNotifyAt,
		NotifyOwed:         w.notifyOwed,
		Severity:           w.state.Severity().String(),
		NotifiedSeverity:   w.state.Notified().String(),
		TransitionSeverity: w.transitionHeard.String(),
		Policy:             remediationToRecord(&w.policyState),
	}
	if !w.firing {
		// A closed episode has no grade of its own: the columns hold the ones its
		// recovery is still owed at.
		rec.Severity, rec.NotifiedSeverity = w.recoveryOwed.hook.String(), w.recoveryOwed.notify.String()
	}
	if w.Window.For != nil || w.Window.Within != nil || w.Window.Clear != nil {
		rec.Window = ruleWindowRecord(&w.state).WindowRecord
	}
	return rec
}

func watchWindowStateFromRecord(rec state.WatchRuntimeRecord) *rules.WindowState {
	return windowStateFromRecord(state.RuleWindowRecord{
		WindowRecord: rec.Window, Firing: rec.Firing, Severity: rec.Severity, NotifiedSeverity: rec.NotifiedSeverity,
	})
}

// reconcileRestoredEpisode closes an episode the previous process left open
// when the first observation finds it no longer triggered, at the severity the
// episode had reached.
func (w *Watch) reconcileRestoredEpisode(ctx context.Context, res checks.Result) {
	if !w.stateRestored || !w.firing {
		return
	}
	triggered := res.OK
	if w.FireOnFail {
		triggered = !res.OK
	}
	if triggered {
		return
	}
	// A record from before severity was kept has none: grade the recovery
	// by the result, as a fresh episode would have been.
	level := cmp.Or(w.state.Severity(), w.resultSeverity(res))
	w.adoptLegacyNotification(level)
	announced := w.state.Notified()
	w.state.EndEpisode()
	w.recover(ctx, res, level, announced)
}

func (w *Watch) runtimeStateName() string {
	if w.App != "" {
		return watchStateAppPrefix + w.App
	}
	return w.Name
}

func (w *Watch) runtimeStateSlot() string {
	if w.StateSlot != "" {
		return w.StateSlot
	}
	return watchStateDefaultSlot
}

func watchRuntimeRecordsEqual(a, b state.WatchRuntimeRecord) bool {
	return a.Firing == b.Firing &&
		a.Unavailable == b.Unavailable &&
		a.LastNotifyAt.Equal(b.LastNotifyAt) && a.NotifyOwed == b.NotifyOwed &&
		a.Severity == b.Severity && a.NotifiedSeverity == b.NotifiedSeverity &&
		a.TransitionSeverity == b.TransitionSeverity &&
		windowRecordsEqual(a.Window, b.Window) &&
		remediationRecordsEqual(a.Policy, b.Policy)
}
