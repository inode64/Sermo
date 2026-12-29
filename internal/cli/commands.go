package cli

import (
	"sermo/internal/config"
	"sermo/internal/mountctl"
	"sermo/internal/servicemgr"
	"sermo/internal/web"
)

const (
	commandHelp      = "help"
	commandVersion   = "version"
	commandBackend   = "backend"
	commandStatus    = "status"
	commandIsActive  = "is-active"
	commandWatch     = "watch"
	commandStart     = actionStart
	commandStop      = actionStop
	commandRestart   = actionRestart
	commandReload    = actionReload
	commandResume    = actionResume
	commandPause     = actionPause
	commandRepair    = actionRepair
	commandMonitor   = "monitor"
	commandUnmonitor = "unmonitor"
	commandMute      = web.APIActionMute
	commandUnmute    = web.APIActionUnmute
	commandPreflight = "preflight"
	commandProcesses = "processes"
	commandLocks     = "locks"
	commandLock      = "lock"
	commandMount     = mountctl.ActionMount
	commandUmount    = mountctl.ActionUmount
	commandConfig    = "config"
	commandDaemon    = "daemon"
	commandNotifier  = "notifier"
	commandServices  = "services"
	commandSessions  = "sessions"
	commandApps      = "apps"
	commandLibs      = "libs"
	commandPatterns  = "patterns"
	commandWizard    = "wizard"
	commandEvents    = "events"
	commandActivity  = "activity"
	commandSLA       = "sla"
	commandState     = "state"
	commandMetrics   = "metrics"
	commandPanic     = "panic"
	commandValidate  = "validate"
	commandWeb       = config.SectionWeb
	// commandCompletion prints the script that makes bash complete sermoctl.
	commandCompletion = "completion"
)

const (
	// commandWebHashPassword prints a credential line for web.password_file.
	commandWebHashPassword = "hash-password"
	// commandWebPage prints the dashboard for a program that shows it.
	commandWebPage = "page"
)

const (
	commandMountList    = "list"
	commandNotifierTest = "test"
	commandNotifierList = "list"
	commandStateCompact = "compact"
	commandArgAll       = config.SelectionKeywordAll
	commandArgClear     = "clear"
	commandArgCatalog   = "catalog"
	commandArgLibraries = "libraries"
	// commandArgRefresh asks the daemon to re-check a listing now.
	commandArgRefresh = "refresh"
)

const (
	commandLockAcquire = "acquire"
	commandLockRelease = "release"
)

const (
	commandPanicOn  = "on"
	commandPanicOff = "off"
)

const (
	monitorStatusPaused        = "paused"
	monitorStatusResumed       = "resumed"
	monitorStatusNotPaused     = "not-paused"
	monitorStatusAlreadyPaused = "already-paused"
)

const (
	cliFieldSermoService = "SERMO_SERVICE"
	cliFieldSermoAction  = "SERMO_ACTION"
	cliFieldSermoStatus  = "SERMO_STATUS"
	cliDisplayUnknown    = string(servicemgr.StatusUnknown)

	cliFieldSermoReport        = "SERMO_REPORT"
	cliFieldSermoReportHost    = "SERMO_REPORT_HOST"
	cliFieldSermoReportTotal   = "SERMO_REPORT_TOTAL"
	cliFieldSermoReportOK      = "SERMO_REPORT_OK"
	cliFieldSermoReportIssues  = "SERMO_REPORT_ISSUES"
	cliFieldSermoReportMissing = "SERMO_REPORT_MISSING"

	cliFieldSermoReportUnmonitored = "SERMO_REPORT_UNMONITORED"

	// servicesReportKindCatalog is SERMO_REPORT for `services catalog --notify`;
	// the configured-services report uses commandServices.
	servicesReportKindCatalog = "services-catalog"
)
