package servicemgr

import (
	"context"
	"fmt"
	"strings"
)

// Backend identifies a supported service manager backend.
type Backend string

// Supported service-manager backends.
const (
	BackendAuto    Backend = "auto"
	BackendSystemd Backend = "systemd"
	BackendOpenRC  Backend = "openrc"
	BackendLibvirt Backend = "libvirt"
	// BackendLibvirtNetwork controls a libvirt virtual network (net-start /
	// net-destroy), not a domain.
	BackendLibvirtNetwork Backend = "libvirt-network"
	BackendDocker         Backend = "docker"
	// BackendInitSummary is the user-facing list of selectable init backends.
	BackendInitSummary = string(BackendAuto) + ", " + string(BackendSystemd) + " or " + string(BackendOpenRC)
)

// HasUnitCgroups reports a native init backend (systemd, OpenRC) whose units
// own a per-service cgroup and share the cgroup ownership namespace. A libvirt
// domain or network and a Docker target are not such units.
func (b Backend) HasUnitCgroups() bool {
	return b == BackendSystemd || b == BackendOpenRC
}

// Init-system command binaries invoked through the execx runner.
const (
	cmdSystemctl = "systemctl"
	cmdRcService = "rc-service"
	cmdRcStatus  = "rc-status"
)

const commandArgTerminator = "--"

// systemctl subcommands, flags and properties used by service-manager probes.
const (
	systemctlCmdCat             = "cat"
	systemctlCmdDaemonReload    = "daemon-reload"
	systemctlCmdIsActive        = "is-active"
	systemctlCmdIsSystemRunning = "is-system-running"
	systemctlCmdListUnits       = "list-units"
	systemctlCmdShow            = "show"

	// systemctlFlagIsolateJob keeps a start/stop job from propagating to other
	// units: it neither pulls in what the unit requires nor drags along the
	// units bound to it (Requires=, BindsTo=, PartOf=). systemd documents this
	// job mode as dangerous precisely because it does that — which is the point
	// here, and why it is opt-out per service rather than unconditional.
	systemctlFlagIsolateJob = "--job-mode=ignore-dependencies"

	systemctlFlagNoLegend        = "--no-legend"
	systemctlFlagNoPager         = "--no-pager"
	systemctlFlagProperty        = "-p"
	systemctlFlagStateActive     = "--state=active"
	systemctlFlagTypeService     = "--type=service"
	systemctlFlagValue           = "--value"
	systemctlPropertyActiveState = "ActiveState"
	systemctlPropertyCanReload   = "CanReload"
	systemctlPropertyCGroup      = "ControlGroup"
	systemctlPropertyExecStart   = "ExecStart"
	systemctlPropertyLoadState   = "LoadState"
	systemctlPropertyMainPID     = "MainPID"
	systemctlPropertyPIDFile     = "PIDFile"
	systemctlPropertyType        = "Type"
	systemctlPropertyRemainAfter = "RemainAfterExit"
	systemctlPropertyTriggeredBy = "TriggeredBy"
	// The properties that say how a unit failed, queried together.
	systemctlPropertyResult         = "Result"
	systemctlPropertyExecMainCode   = "ExecMainCode"
	systemctlPropertyExecMainStatus = "ExecMainStatus"
	systemctlPropertiesFailure      = systemctlPropertyResult + "," + systemctlPropertyExecMainCode + "," + systemctlPropertyExecMainStatus
	// systemctlPropertyTimeoutStop is how long systemd may spend on a stop job
	// before its final SIGKILL.
	systemctlPropertyTimeoutStop = "TimeoutStopUSec"
	// systemctlPropertyNeedDaemonReload is "yes" when the unit file or its
	// drop-ins changed on disk after systemd loaded them.
	systemctlPropertyNeedDaemonReload = "NeedDaemonReload"
)

// systemd tokens consumed from command output or used to normalize unit names.
const (
	systemdProcessName     = "systemd"
	systemdRuntimeDir      = "/run/systemd/system"
	systemdUnitHeader      = "UNIT"
	systemdServiceSuffix   = ".service"
	systemdSocketSuffix    = ".socket"
	systemdTargetSuffix    = ".target"
	systemdMountSuffix     = ".mount"
	systemdAutomountSuffix = ".automount"
	systemdSwapSuffix      = ".swap"
	systemdPathSuffix      = ".path"
	systemdTimerSuffix     = ".timer"
	systemdSliceSuffix     = ".slice"
	systemdScopeSuffix     = ".scope"
	systemdDeviceSuffix    = ".device"
	systemdStateRunning    = "running"
	systemdStateActivating = "activating"
	systemdStateDegraded   = "degraded"
	// systemdLoadStateNotFound is what `systemctl show -p LoadState` reports for
	// a unit systemd cannot find. `is-active` collapses that case into
	// "inactive", so this is the only way to tell a missing unit from a stopped
	// one.
	systemdLoadStateNotFound = "not-found"
	systemdValueYes          = "yes"
	// ExecMainCode is the waitid si_code of the main process: CLD_EXITED,
	// CLD_KILLED or CLD_DUMPED; ExecMainStatus is then its exit status or
	// signal number.
	systemdExitedCode    = "1"
	systemdKilledCode    = "2"
	systemdDumpedCode    = "3"
	systemdResultSuccess = "success"
	systemdTypeForking   = "forking"
	systemdTypeOneshot   = "oneshot"
	systemdPropertyYes   = "yes"
)

// The failed-unit listing (ListFailedUnits). `--plain` drops the status bullet
// systemd puts in front of a failed unit, but older versions print it anyway as
// a field of its own, so the parser skips it too.
const (
	systemctlFlagStateFailed = "--state=failed"
	systemctlFlagPlain       = "--plain"
	systemdUnitStatusBullet  = "●"
)

const (
	serviceOutputLineSeparator = "\n"
	serviceOutputLineByte      = '\n'

	openRCRuntimeDir = "/run/openrc"
	openRCInitDir    = "/etc/init.d"
	openRCConfDir    = "/etc/conf.d"
	openRCDaemonsDir = openRCRuntimeDir + "/daemons"
	openRCStartedDir = openRCRuntimeDir + "/started"
	pid1CommPath     = "/proc/1/comm"
)

// SystemdRuntimeDir is systemd's runtime unit directory.
const SystemdRuntimeDir = systemdRuntimeDir

// SystemdServiceSuffix is the suffix for systemd service units.
const SystemdServiceSuffix = systemdServiceSuffix

// OpenRCRuntimeDir is OpenRC's runtime state directory.
const OpenRCRuntimeDir = openRCRuntimeDir

// Service-manager action verbs passed to init backend commands.
const (
	actionStart       = "start"
	actionStop        = "stop"
	actionStatus      = "status"
	actionReload      = "reload"
	actionResetFailed = "reset-failed"
	actionZap         = "zap"
)

const (
	openRCFlagAll      = "--all"
	openRCFlagAllShort = "-a"
	openRCFlagRunlevel = "--runlevel"
	// openRCFlagNoDeps is rc-service's `-D, --nodeps`: run the command against
	// this service alone, without starting what it needs or stopping what needs
	// it. rc-service takes its options before the service name.
	openRCFlagNoDeps = "--nodeps"
)

// ParseBackend parses a backend name used by CLI flags and environment values.
func ParseBackend(value string) (Backend, error) {
	switch Backend(strings.TrimSpace(strings.ToLower(value))) {
	case "", BackendAuto:
		return BackendAuto, nil
	case BackendSystemd:
		return BackendSystemd, nil
	case BackendOpenRC:
		return BackendOpenRC, nil
	default:
		return "", fmt.Errorf("unknown backend %q (expected %s)", value, BackendInitSummary)
	}
}

// IdleReporter is a Manager whose stopped target only waits for demand on
// another unit, as a libvirt network does behind a socket-activated daemon.
// Status keeps answering inactive; monitoring asks this to read the target idle.
type IdleReporter interface {
	WaitsForTrigger(ctx context.Context) bool
}

// Status is the normalized service status returned by managers.
type Status string

// Normalized service statuses.
const (
	StatusActive   Status = "active"
	StatusInactive Status = "inactive"
	StatusPaused   Status = "paused"
	StatusFailed   Status = "failed"
	StatusUnknown  Status = "unknown"
	// StatusIdle is an inactive service an active socket, timer or path unit will
	// start on demand. Only monitoring reports it: Manager.Status keeps answering
	// inactive, so no operation mistakes a stopped unit for a running one.
	StatusIdle Status = "idle"
	// StatusSummary is the user-facing list of normalized service statuses.
	StatusSummary = string(StatusActive) + ", " +
		string(StatusInactive) + ", " +
		string(StatusPaused) + ", " +
		string(StatusFailed) + ", " +
		string(StatusUnknown)
)
