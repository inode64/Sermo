package app

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"sermo/internal/config"
	"sermo/internal/metrics"
	"sermo/internal/notify"
	"sermo/internal/process"
	"sermo/internal/severity"
	"sermo/internal/state"
	"sermo/internal/units"
)

const (
	restartNoticeRule              = "service-restart"
	restartNoticeRuntimeService    = "${restart.service}"
	restartNoticeRuntimeUnit       = "${restart.unit}"
	restartNoticeRuntimeProcess    = "${restart.process}"
	restartNoticeRuntimePID        = "${restart.pid}"
	restartNoticeRuntimeUptime     = "${restart.uptime}"
	restartNoticeRuntimeUptimeSecs = "${restart.uptime_seconds}"
	restartNoticeRuntimeStartedAt  = "${restart.started_at}"
	restartNoticeRuntimeThreshold  = "${restart.threshold}"
	restartNoticeLoadErrKey        = restartNoticeRule + "-load"
	restartNoticeSaveErrKey        = restartNoticeRule + "-save"

	sermoEnvEvent              = sermoEnvPrefix + "EVENT"
	sermoEnvRestartService     = sermoEnvPrefix + "RESTART_SERVICE"
	sermoEnvRestartUnit        = sermoEnvPrefix + "RESTART_UNIT"
	sermoEnvRestartProcess     = sermoEnvPrefix + "RESTART_PROCESS"
	sermoEnvRestartPID         = sermoEnvPrefix + "RESTART_PID"
	sermoEnvRestartUptime      = sermoEnvPrefix + "RESTART_UPTIME"
	sermoEnvRestartUptimeSecs  = sermoEnvPrefix + "RESTART_UPTIME_SECONDS"
	sermoEnvRestartStartedAt   = sermoEnvPrefix + "RESTART_STARTED_AT"
	sermoEnvRestartUptimeBelow = sermoEnvPrefix + "RESTART_UPTIME_BELOW"
)

// servicePrimaryProcess is the trusted process whose uptime represents one
// service restart. It is deliberately not the oldest member of a service tree:
// a long-lived worker must not hide a restarted systemd MainPID.
type servicePrimaryProcess struct {
	process   process.Process
	startedAt time.Time
}

// serviceRestartRuntime holds the one sampled restart identity in every form a
// notification needs: template expansion, event metadata and notifier fields.
type serviceRestartRuntime struct {
	service       string
	unit          string
	process       string
	pid           string
	uptime        string
	uptimeSeconds string
	startedAt     string
	threshold     string
}

func newServiceRestartRuntime(service, unit string, notice config.ServiceRestartNotice, principal servicePrimaryProcess, uptime time.Duration) serviceRestartRuntime {
	startedAt, uptimeSeconds := serviceRuntimeUptime(principal.startedAt, principal.startedAt.Add(uptime))
	uptimeText := units.HumanizeDuration(time.Duration(uptimeSeconds) * time.Second)
	return serviceRestartRuntime{
		service: service, unit: unit, process: primaryProcessName(principal.process), pid: strconv.Itoa(principal.process.PID),
		uptime: uptimeText, uptimeSeconds: strconv.FormatInt(uptimeSeconds, 10), startedAt: startedAt, threshold: notice.UptimeBelow.String(),
	}
}

// primaryProcessForCycle combines shared per-cycle discovery with one precise
// principal-process start-time read. It never broadens process attribution: a
// service without a backend MainPID, pidfile, or explicit main selector simply
// has no restart-notice candidate.
func primaryProcessForCycle(procs func() []process.Process, starts processStartReader, now func() time.Time) func() (servicePrimaryProcess, bool) {
	now = clockOrNow(now)
	return func() (servicePrimaryProcess, bool) {
		principal, ok := selectPrimaryProcess(procs())
		if !ok {
			return servicePrimaryProcess{}, false
		}
		started, ok := readPrimaryStart(starts, &principal)
		if !ok || started.IsZero() || started.After(now()) {
			return servicePrimaryProcess{}, false
		}
		return servicePrimaryProcess{process: principal, startedAt: started}, true
	}
}

// processStartIdentityReader reads a process's start tick count and wall-clock
// start time from one /proc/<pid>/stat read (metrics.OSReader).
type processStartIdentityReader interface {
	ProcessStart(pid int) (uint64, time.Time, bool)
}

// readPrimaryStart reads the principal's start time and, when the reader can,
// refreshes its StartTicks from the same read so the persisted generation and
// the reported uptime describe one process.
func readPrimaryStart(starts processStartReader, principal *process.Process) (time.Time, bool) {
	if reader, ok := starts.(processStartIdentityReader); ok {
		ticks, started, ok := reader.ProcessStart(principal.PID)
		if ok && ticks != 0 {
			principal.StartTicks = ticks
		}
		return started, ok
	}
	return starts.ProcessStartTime(principal.PID)
}

// selectPrimaryProcess chooses only an unambiguous principal identity. Systemd
// and container backends seed their MainPID first; a top-level pidfile or a
// pidfiles.main entry is the next strongest evidence; explicit process
// selectors may opt in with the name "main" or a "main-<variant>". A generic
// process tree root, or a pidfile explicitly assigned to a non-main role, is
// intentionally not guessed.
func selectPrimaryProcess(procs []process.Process) (process.Process, bool) {
	for _, p := range procs {
		if p.Source == process.SourceBackend && p.Role == process.RoleMain {
			return p, true
		}
	}
	for _, p := range procs {
		if p.MainPidfile {
			return p, true
		}
	}
	for _, p := range procs {
		if p.Source == process.SelectorCommandMatch && process.IsMainRole(p.Role) {
			return p, true
		}
	}
	return process.Process{}, false
}

//nolint:ireturn // The reader is intentionally injectable so tests can control process start times.
func primaryStartReader(collector *metrics.Collector) processStartReader {
	if collector != nil {
		if reader, ok := collector.Reader.(processStartReader); ok {
			return reader
		}
	}
	return metrics.OSReader{}
}

// observeServiceRestart records a young main process before delivering an
// external-restart notice. Persisting first makes this one-shot even when a
// notifier or sermod itself is restarted. During a Sermo operation the same
// identity is recorded but delivery is suppressed, preventing a later false
// external-restart alert after the operation-settling cycle completes.
func (w *Worker) observeServiceRestart(ctx context.Context, mode workerCycleMode) {
	notice := w.RestartNotice
	if notice == nil || notice.UptimeBelow <= 0 || w.PrimaryProcess == nil {
		return
	}
	principal, ok := w.PrimaryProcess()
	if !ok {
		return
	}
	now := clockOrNow(w.Now)
	at := now()
	uptime := at.Sub(principal.startedAt)
	if uptime < 0 || uptime >= notice.UptimeBelow {
		return
	}

	store := w.ServiceRestartNotice
	if store == nil {
		w.emitStoreError(restartNoticeRule+"-state", "service restart notice requires persistent state")
		return
	}
	record := state.ServiceRestartNoticeRecord{PID: principal.process.PID, StartTicks: principal.process.StartTicks, StartedAt: principal.startedAt}
	previous, found, err := store.ServiceRestartNotice(w.Service)
	if err != nil {
		w.emitStoreError(restartNoticeLoadErrKey, err.Error())
		return
	}
	w.clearEvalError(restartNoticeLoadErrKey)
	if found && sameServiceRestartNotice(previous, record) {
		return
	}
	if err := store.SetServiceRestartNotice(w.Service, record); err != nil {
		w.emitStoreError(restartNoticeSaveErrKey, err.Error())
		return
	}
	w.clearEvalError(restartNoticeSaveErrKey)
	if mode.operation {
		return
	}
	w.emitServiceRestartNotice(ctx, *notice, principal, uptime)
}

// sameServiceRestartNotice compares process generations. The kernel re-derives
// the wall-clock start time from the boot time, which moves when the clock
// steps (chronyd makestep shortly after boot), so start ticks decide whenever
// both records carry them; the wall-clock time only covers rows persisted
// before ticks were recorded.
func sameServiceRestartNotice(a, b state.ServiceRestartNoticeRecord) bool {
	if a.PID != b.PID {
		return false
	}
	if a.StartTicks != 0 && b.StartTicks != 0 {
		return a.StartTicks == b.StartTicks
	}
	return a.StartedAt.Equal(b.StartedAt)
}

func (w *Worker) emitServiceRestartNotice(ctx context.Context, notice config.ServiceRestartNotice, principal servicePrimaryProcess, uptime time.Duration) {
	runtime := newServiceRestartRuntime(w.Service, w.Unit, notice, principal, uptime)
	message := w.expandServiceRestartNotice(notice.Message, runtime)
	subject := w.expandServiceRestartNotice(notice.Subject, runtime)
	w.emit(Event{Kind: eventKindAlert, Severity: restartNoticeSeverity, Rule: restartNoticeRule, Message: message, Notice: true})
	if w.InPanic != nil && w.InPanic() {
		w.emit(Event{Kind: eventKindNotifySuppressed, Rule: restartNoticeRule, Message: "panic mode: service restart notification suppressed"})
		return
	}
	deliverNotification(ctx, resolveNotifiers(notice.Notify, w.Notifiers), runtime.message(subject, message),
		dryRunFilter(w.DryRun), deliveryReport(w.emit, Event{Rule: restartNoticeRule}))
}

// restartNoticeSeverity grades a principal process that restarted on its own:
// the service is up again, but something outside Sermo killed or restarted it.
const restartNoticeSeverity = severity.Warning

func (w *Worker) expandServiceRestartNotice(text string, runtime serviceRestartRuntime) string {
	text = strings.NewReplacer(
		restartNoticeRuntimeService, runtime.service,
		restartNoticeRuntimeUnit, runtime.unit,
		restartNoticeRuntimeProcess, runtime.process,
		restartNoticeRuntimePID, runtime.pid,
		restartNoticeRuntimeUptime, runtime.uptime,
		restartNoticeRuntimeUptimeSecs, runtime.uptimeSeconds,
		restartNoticeRuntimeStartedAt, runtime.startedAt,
		restartNoticeRuntimeThreshold, runtime.threshold,
	).Replace(text)
	return w.expandRuntime(text, Event{Service: runtime.service, Rule: restartNoticeRule})
}

func primaryProcessName(p process.Process) string {
	if p.Exe != "" {
		return p.Exe
	}
	if len(p.Cmdline) > 0 {
		return p.Cmdline[0]
	}
	if p.Role != "" {
		return p.Role
	}
	return fmt.Sprintf("pid %d", p.PID)
}

func (runtime serviceRestartRuntime) message(subject, body string) notify.Message {
	return notify.Message{
		Subject:  subject,
		Body:     body,
		Severity: restartNoticeSeverity,
		Fields: map[string]string{
			sermoEnvSeverity:           restartNoticeSeverity.String(),
			sermoEnvService:            runtime.service,
			sermoEnvRule:               restartNoticeRule,
			sermoEnvEvent:              restartNoticeRule,
			sermoEnvRestartService:     runtime.service,
			sermoEnvRestartUnit:        runtime.unit,
			sermoEnvRestartProcess:     runtime.process,
			sermoEnvRestartPID:         runtime.pid,
			sermoEnvRestartUptime:      runtime.uptime,
			sermoEnvRestartUptimeSecs:  runtime.uptimeSeconds,
			sermoEnvRestartStartedAt:   runtime.startedAt,
			sermoEnvRestartUptimeBelow: runtime.threshold,
		},
	}
}
