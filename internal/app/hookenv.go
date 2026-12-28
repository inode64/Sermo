package app

import (
	"strconv"
	"time"

	"sermo/internal/notify"
)

const (
	sermoEnvPrefix = "SERMO_"

	// The fields a transport reads back from a message keep its names.
	sermoEnvService = notify.FieldService
	sermoEnvRule    = sermoEnvPrefix + "RULE"
	sermoEnvApp     = notify.FieldApp

	sermoEnvWatch      = notify.FieldWatch
	sermoEnvCheckType  = sermoEnvPrefix + "CHECK_TYPE"
	sermoEnvMessage    = sermoEnvPrefix + "MESSAGE"
	sermoEnvSeverity   = sermoEnvPrefix + "SEVERITY"
	sermoEnvPath       = sermoEnvPrefix + "PATH"
	sermoEnvChange     = sermoEnvPrefix + "CHANGE"
	sermoEnvOld        = sermoEnvPrefix + "OLD"
	sermoEnvNew        = sermoEnvPrefix + "NEW"
	sermoEnvSize       = sermoEnvPrefix + "SIZE"
	sermoEnvModifiedAt = sermoEnvPrefix + "MODIFIED_AT"
	sermoEnvOp         = sermoEnvPrefix + "OP"
	sermoEnvValue      = sermoEnvPrefix + "VALUE"

	sermoEnvPID        = sermoEnvPrefix + "PID"
	sermoEnvProcess    = sermoEnvPrefix + "PROCESS"
	sermoEnvAgeSeconds = sermoEnvPrefix + "AGE_SECONDS"
	sermoEnvMemory     = sermoEnvPrefix + "MEMORY"
	sermoEnvUser       = sermoEnvPrefix + "USER"
	sermoEnvCPU        = sermoEnvPrefix + "CPU"
	sermoEnvCPUThread  = sermoEnvPrefix + "CPU_THREAD"
	sermoEnvIO         = sermoEnvPrefix + "IO"

	envFormatBase         = 10
	envFloatBits          = 64
	envFloatFormat        = 'f'
	envFloatPrecisionAuto = -1
	procWatchCPUPrecision = 2
	procWatchIOPrecision  = 0
)

// envAgeSeconds renders a duration as the whole seconds SERMO_AGE_SECONDS
// carries. Summary templates consume the typed duration directly.
func envAgeSeconds(d time.Duration) string {
	return strconv.FormatInt(int64(d.Seconds()), envFormatBase)
}
