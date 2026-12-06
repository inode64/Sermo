package app

import (
	"errors"
	"path"

	"sermo/internal/state"
)

var errWatchAlarmSilenced = errors.New("watch alarm silenced")

func (n *EventNotifier) allowsAlarmRecord(rec state.EventNotifyRecord) bool {
	parts, ok := parseEventNotifyKey(rec.IncidentKey)
	if !ok {
		return true
	}
	if n.excluded(parts[0], parts[1]) {
		return false
	}
	// Keep the receipt while paused so recovery still reaches the channels
	// that heard the opening, without sending queued alarms or reminders.
	if rec.Active && n.scope != nil {
		var paused func() bool
		switch parts[0] {
		case eventNotifyDimensionService:
			paused = n.scope.services[parts[1]].paused
		case eventNotifyDimensionWatch:
			paused = n.scope.watches[parts[1]]
		}
		if paused != nil && paused() {
			return false
		}
	}
	return parts[0] != eventNotifyDimensionWatch || n.WatchAlarms.allowsNotification(parts[1], rec.AlarmEpoch)
}

func (n *EventNotifier) excluded(dimension, name string) bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	for _, pattern := range n.policy.Exclude {
		if matched, _ := path.Match(pattern, dimension+":"+name); matched {
			return true
		}
	}
	return false
}
