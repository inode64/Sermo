package app

import (
	"sermo/internal/config"
	"sermo/internal/mountctl"
	"sermo/internal/state"
)

// StorageMountChanged reports whether a mount or umount left the filesystem in
// the state the action names. A umount that only released one reference keeps
// it mounted for the other holders, so its watch must stay monitored.
func StorageMountChanged(action string, res mountctl.Result, err error) bool {
	if err != nil || res.Status != mountctl.ResultOK {
		return false
	}
	return action != mountctl.ActionUmount || (!res.Mounted && res.Refcount == 0)
}

// SyncStorageMountMonitoring pauses a storage watch after a successful umount and
// restores it after a later successful mount when the umount created the pause.
// Existing manual unmonitor state is preserved.
func SyncStorageMountMonitoring(store MonitorStore, storage, action string, resultOK bool, monitorMode string, disabled bool, pauseSource, restoreSource string) (ManualMonitorChange, error) {
	if store == nil || disabled || monitorMode == config.MonitorDisabled || !resultOK {
		return ManualMonitorChange{}, nil
	}
	key := WatchMonitorKey(storage)
	subject := watchSubjectPrefix + storage
	switch action {
	case mountctl.ActionUmount:
		return syncMonitorPause(store, key, subject, pauseSource, eventMessageMonitoringPausedAfterStorageUmount)
	case mountctl.ActionMount:
		return syncMonitorRestore(store, key, subject, restoreSource,
			eventMessageMonitoringResumedAfterStorageMount, state.IsMountUmountSource)
	default:
		return ManualMonitorChange{}, nil
	}
}
