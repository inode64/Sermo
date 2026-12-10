package app

import (
	"fmt"
	"time"

	"sermo/internal/locks"
	"sermo/internal/state"
	"sermo/internal/web"
)

// ManualEventRecord converts the event of a control sermoctl applied itself, or
// of a lock it reclaimed, into the row the daemon's event log persists for the
// same web request or reclaim, so the dashboard's activity shows both alike. Notifiers hear only the events sermod
// emits, so a control recorded by sermoctl never pages anyone.
func ManualEventRecord(e Event) state.EventRecord {
	return eventRecordFromLogged(LoggedEvent{Event: e})
}

// ControlEventEmitter reports one manual control outcome for the subject its
// constructor fixed.
type ControlEventEmitter func(action, kind, status, message string)

// SubjectEmitter fills one control outcome onto subject (a service, a watch, or
// neither for a host-wide control) and hands the event to emit.
func SubjectEmitter(subject Event, emit func(Event)) ControlEventEmitter {
	return func(action, kind, status, message string) {
		ev := subject
		ev.Kind = kind
		ev.Action = action
		ev.Status = status
		ev.Message = message
		emitSafe(emit, ev)
	}
}

// NotifierEmitter reports a control on one notifier. A notifier is not an event
// subject of its own, so its name leads the message.
func NotifierEmitter(name string, emit func(Event)) ControlEventEmitter {
	host := SubjectEmitter(Event{}, emit)
	return func(action, kind, status, message string) {
		host(action, kind, status, "notifier "+name+": "+message)
	}
}

// ApplyMonitorRequest applies one monitor or unmonitor request from source and
// reports it through emit: an action when it changed the state, a suppressed
// event when the state already matched, an error when the store failed. It
// reports whether the state changed; a returned error is the bare store cause,
// for the caller to name its own command.
func ApplyMonitorRequest(store MonitorStateStore, key string, monitored bool, source string, emit ControlEventEmitter) (bool, error) {
	action := monitorAction(monitored)
	changed, err := applyMonitorTransition(store, key, monitored, source)
	if err != nil {
		emit(action, eventKindError, "", fmt.Sprintf("%s failed: %v", action, err))
		return false, err
	}
	if !changed {
		emit(action, eventKindSuppressed, "", monitorMessage(monitored, eventMessageAlreadyMonitored, eventMessageAlreadyPaused))
		return false, nil
	}
	emit(action, eventKindAction, eventStatusOK, monitorMessage(monitored, eventMessageMonitoringResumed, eventMessageMonitoringPaused))
	return true, nil
}

// ApplyNotifyMuteRequest applies one mute (d > 0) or unmute (d == 0) request from
// source and reports it through emit. A refused request is reported as a
// blocked action, like a refused alarm silence: an error event would itself
// reach event_notify and page someone over an operator's own request.
func ApplyNotifyMuteRequest(writer NotifyMuteWriter, key string, d time.Duration, source string, now time.Time, emit ControlEventEmitter) (time.Time, bool, error) {
	action := notifyMuteAction(d)
	until, changed, err := applyNotificationMute(writer, key, d, source, now)
	if err != nil {
		emit(action, eventKindAction, eventStatusBlocked, err.Error())
		return time.Time{}, false, err
	}
	msg := NotificationMuteMessage(until, changed)
	if !changed {
		emit(action, eventKindSuppressed, "", msg)
		return until, false, nil
	}
	emit(action, eventKindAction, eventStatusOK, msg)
	return until, true, nil
}

func notifyMuteAction(d time.Duration) string {
	if d == 0 {
		return web.APIActionUnmute
	}
	return web.APIActionMute
}

// PanicStateStore backs the daemon-wide panic mode flag: a single global row,
// not keyed by service.
type PanicStateStore interface {
	Panic() (state.GlobalRecord, bool, error)
	SetPanic(on bool, source string) error
}

// ApplyPanicRequest turns the daemon-wide panic mode on or off from source,
// reports it through emit and returns the outcome message; an error carries the
// message of its error event.
func ApplyPanicRequest(store PanicStateStore, on bool, source string, emit ControlEventEmitter) (string, error) {
	action := panicAction(on)
	prior, found, err := store.Panic()
	if err == nil {
		err = store.SetPanic(on, source)
	}
	if err != nil {
		err = fmt.Errorf("panic mode failed: %w", err)
		emit(action, eventKindError, "", err.Error())
		return "", err
	}
	if found && prior.On == on {
		msg := "panic mode already off"
		if on {
			msg = "panic mode already on"
		}
		emit(action, eventKindSuppressed, "", msg)
		return msg, nil
	}
	msg := "panic mode disabled: normal operation resumed"
	if on {
		msg = "panic mode enabled: hooks, alerts and automatic remediation suspended"
	}
	emit(action, eventKindAction, eventStatusOK, msg)
	return msg, nil
}

// panicAction is the event action of a request to turn panic mode on or off.
func panicAction(on bool) string {
	if on {
		return eventActionPanicOn
	}
	return eventActionPanicOff
}

// ReportControlOutcome reports a manual control that either ran or failed (a
// RAID pause or resume, a replication start, a lock release): an action on
// success, an error otherwise.
func ReportControlOutcome(emit ControlEventEmitter, action string, ok bool, message string) {
	kind, status := eventKindAction, eventStatusOK
	if !ok {
		kind, status = eventKindError, eventStatusFailed
	}
	emit(action, kind, status, message)
}

// LockReleaseEmitter reports a request to release one named runtime lock; the
// lock's name rides in the event's rule field.
func LockReleaseEmitter(service, name string, emit func(Event)) ControlEventEmitter {
	rule := name
	if rule == "" {
		rule = lockReleaseDefaultRule
	}
	return SubjectEmitter(Event{Service: service, Rule: rule}, emit)
}

// ReleaseInactiveLock releases a stale or expired named runtime lock, as the
// dashboard does, and reports the request through emit. An active lock still
// stands for work in progress, such as a running backup: it is refused and
// reported as blocked, and active is true.
func ReleaseInactiveLock(locker locks.NamedLocker, service, name string, emit ControlEventEmitter) (web.ActionResult, bool) {
	lk, err := locker.ReleaseInactive(service, name)
	switch {
	case err != nil && lk.State == locks.StateActive:
		emit(eventActionReleaseLock, eventKindSuppressed, eventStatusBlocked, err.Error())
		return web.ActionResult{Message: err.Error()}, true
	case err != nil:
		emit(eventActionReleaseLock, eventKindError, eventStatusFailed, err.Error())
		return web.ActionResult{Message: err.Error()}, false
	}
	msg := "released inactive runtime lock " + locks.LockID(service, name)
	emit(eventActionReleaseLock, eventKindAction, eventStatusOK, msg)
	return web.ActionResult{OK: true, Message: msg}, false
}

// ReleaseLockAction is the event action of a named runtime lock release.
const ReleaseLockAction = eventActionReleaseLock

// ReportManualMonitorChange reports the monitoring change a manual operation
// made (a pause after a stop or umount, a restore after a start or mount), or
// the store error that kept it from being applied. action names the operation.
func ReportManualMonitorChange(emit ControlEventEmitter, action string, change ManualMonitorChange, err error) {
	switch {
	case err != nil:
		emit(action, eventKindError, "", err.Error())
	case change.Changed:
		emit(change.Action, eventKindAction, eventStatusOK, change.Message)
	}
}

// ReportNotifierTest reports the delivery of an explicit test message through
// one notifier and returns the outcome message.
func ReportNotifierTest(emit ControlEventEmitter, name string, sendErr error) string {
	kind, status, msg := eventKindNotify, eventStatusOK, "test notification sent to "+name
	if sendErr != nil {
		kind, status, msg = eventKindNotifyFail, eventStatusFailed, fmt.Sprintf("send test notification to %s: %v", name, sendErr)
	}
	emit(eventActionNotifierTest, kind, status, msg)
	return msg
}
