package app

import (
	"cmp"
	"context"
	"iter"
	"slices"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/locks"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
	"sermo/internal/severity"
	"sermo/internal/state"
	"sermo/internal/units"
	"sermo/internal/web"
)

// serviceObservation holds one cycle's configured, current check results and
// one freshness clock for all projections of a service row.
type serviceObservation struct {
	snapshots      map[string]CheckSnapshot
	rawSnapshots   map[string]CheckSnapshot
	runtime        web.ServiceRuntime
	runtimeFresh   bool
	runtimeTracked bool
	// principal is the identity evidence of the runtime sample's cycle.
	principal process.PrincipalIdentity
	at        time.Time
}

func (b *WebBackend) observeService(name string, e *webEntry) serviceObservation {
	o := serviceObservation{at: b.webNow()}
	if e == nil {
		return o
	}
	o.runtimeTracked = !e.noResidentProcess && b.serviceMetrics != nil
	last, principal, ok := b.latestPublishedServiceRuntime(name, e)
	o.runtime, o.principal = last.current, principal
	o.runtimeFresh = ok && o.at.Sub(last.at) <= runtimePublishMaxAge(e.interval)
	snapshots := b.snapshots.Get(name)
	o.rawSnapshots = snapshots
	if snapshots == nil {
		return o
	}
	o.snapshots = make(map[string]CheckSnapshot, len(e.checkNames))
	for _, check := range e.checkNames {
		if snap, ok := snapshots[check]; ok && serviceCheckSnapshotCurrentAt(e, check, snap, o.at) {
			o.snapshots[check] = snap
		}
	}
	return o
}

// operationForecast reports the lifecycle actions the engine would refuse, or
// that would fail their health check, for this service, judged from the
// identity evidence of the fresh runtime sample. A stale sample forecasts
// nothing.
func (o serviceObservation) operationForecast(e *webEntry, status string) []web.OperationForecast {
	if !o.runtimeFresh {
		return nil
	}
	forecasts := e.engine.ForecastActive(servicemgr.Status(status), o.principal)
	out := make([]web.OperationForecast, 0, len(forecasts))
	for _, f := range forecasts {
		out = append(out, web.OperationForecast{Action: f.Action, Status: string(f.Status), Message: f.Message})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// serviceLockView carries one service's already-scanned lock state, so the
// batched Services path reads each lock directory once for the whole fleet
// instead of per row. ready distinguishes "scanned, nothing held" from "not
// scanned yet", which is what the single-service path reports.
type serviceLockView struct {
	active          []string
	operationActive bool
	ready           bool
	// readAt is when the batch had been read: every row shares it, so services
	// that changed together refresh the unit listing once. Zero reads one row.
	readAt          time.Time
	monitorRecords  map[string]state.MonitorRecord
	settlingRecords map[string]state.OperationSettlingRecord
	// muteRecords is the batch of notification mutes; nil reads them for
	// this one service.
	muteRecords map[string]state.NotificationMuteRecord
}

func (b *WebBackend) viewWithRuntime(ctx context.Context, name string, e *webEntry, observation serviceObservation, lastEvent *web.Event, lockView serviceLockView) web.Service {
	svc := web.Service{
		Name:              name,
		DisplayName:       e.displayName,
		Category:          e.category,
		Backend:           e.backend,
		Unit:              e.unit,
		Enabled:           !e.disabled,
		DryRun:            e.dryRun,
		Monitored:         true, // no recorded state defaults to monitored
		CanReload:         e.cachedReloadSupported(ctx, observation.at),
		CanPause:          e.engine.PauseFunc != nil,
		NoResidentProcess: e.noResidentProcess,
		Buttons:           serviceButtonViews(e.buttons),
	}
	if e.interval > 0 {
		svc.Interval = units.HumanizeDuration(e.interval)
	}
	if e.policyCooldown > 0 {
		svc.PolicyCooldown = units.HumanizeDuration(e.policyCooldown)
	}
	svc.LastEvent = lastEvent
	if e.disabled {
		svc.Status = TargetStateDisabled
		svc.State = ServiceState(false, false, svc.Status, "", true, false, false, false, false)
		svc.Monitored = false
		svc.RemediationState = TargetStateDisabled
		return svc
	}
	monitorChangedAt := time.Time{}
	if monitoredState, ok := b.monitorViewFrom(lockView.monitorRecords, name); ok {
		svc.Monitored, svc.MonitorSource = monitoredState.active, monitoredState.source
		monitorChangedAt, svc.MonitorChangedAt = monitoredState.changedAt, monitoredState.changedAtText()
	}
	mutes := lockView.muteRecords
	if mutes == nil {
		mutes = b.notifyMuteRecords()
	}
	svc.NotifyMutedUntil, svc.NotifyMuteSource, _ = notifyMuteView(mutes, observation.at, name)
	status, statusAt := e.backendStatusSnapshot(ctx, observation.at)
	// A sermoctl action runs in a separate process, so it cannot invalidate this
	// backend's in-memory init-status cache directly. Its monitor-state transition
	// is persisted after the operation; a newer change is therefore the bounded
	// cross-process signal to refresh status before rendering the Web UI.
	// Automatic actions do not change manual monitoring state. A newer event
	// also invalidates the cache, including the recovery event that may already
	// have superseded the action. This matters for containers whose protocol
	// check cannot supply a normalized service-check status below.
	var eventAt time.Time
	if lastEvent != nil {
		eventAt, _ = time.Parse(time.RFC3339, lastEvent.Time)
	}
	// Both times come in whole seconds, so a change in the second the status was
	// cached may be newer than it.
	if cachedAt := statusAt.Truncate(time.Second); !monitorChangedAt.Before(cachedAt) || !eventAt.Before(cachedAt) {
		e.invalidateStatusCache(cmp.Or(lockView.readAt, observation.at))
		status, statusAt = e.backendStatusSnapshot(ctx, observation.at)
	}
	status = observation.freshServiceCheckStatus(e, status, statusAt)
	svc.Status = status
	svc.OperationForecast = observation.operationForecast(e, status)
	health := observation.serviceCheckHealth(e, svc.Monitored)
	baseHealth := health
	stateReason := observation.serviceStateReason(e)
	pending := b.pendingRestart(name, e, observation, stateReason)
	processActive := observation.runtimeFresh && observation.runtime.StartedAt != ""
	backendDegraded := status == string(servicemgr.StatusFailed) && processActive && health == TargetStateOK
	if backendDegraded {
		stateReason = stateReasonFailedUnitLiveProcess
		health = checkHealthWarning
	} else if health == TargetStateOK && pending.state == TargetStateRestartRequired {
		health = checkHealthWarning
	}
	svc.CheckHealth = health
	svc.StateReason = stateReason
	svc.Strays = observation.serviceStrayCount(e)
	if !lockView.ready {
		lockView.active = activeLockNames(b.cfg, name)
		lockView.operationActive = operationActive(b.cfg, name)
	}
	if len(lockView.active) > 0 {
		svc.ActiveLocks = lockView.active
	}
	svc.OperationActive = lockView.operationActive
	b.decorateRemediation(name, &svc)
	observed := (b.settling == nil || b.settling.Observed(SettlingServiceKey(name))) && !b.operationSettlingPending(name, lockView.settlingRecords, e.engine.OperationTimeout, lockView.operationActive)
	svc.ObservabilityReady, svc.ObservabilityMissing = b.serviceObservability(name, e, observation, svc.Status, svc.CheckHealth, svc.Monitored, observed)
	svc.State = ServiceState(svc.Enabled, svc.Monitored, svc.Status, svc.CheckHealth, observed, svc.ObservabilityReady,
		processActive, onlyMissingProcesses(svc.ObservabilityMissing), backendDegraded)
	if pending.state != "" && (svc.State == TargetStateWarning || svc.State == TargetStateMonitored) && baseHealth == TargetStateOK && !backendDegraded &&
		!onlyMissingProcesses(svc.ObservabilityMissing) {
		svc.State, svc.RestartHeldBy = pending.state, pending.heldBy
		if !pending.since.IsZero() {
			svc.RestartPendingSince = pending.since.UTC().Format(time.RFC3339)
		}
	}
	if len(e.alsoApply) > 0 {
		svc.AlsoApply = slices.Clone(e.alsoApply)
	}
	b.decorateServiceRuntime(name, e, &svc, observation)
	return svc
}

// freshServiceCheckStatus prefers a newer service-check result over the web
// list's init-status cache. Service workers already query the same resolved
// unit, so this keeps a CLI or external restart from displaying the cache's
// former inactive state after monitoring has observed it active, without
// adding an init-system query to each dashboard request.
func (o serviceObservation) freshServiceCheckStatus(e *webEntry, status string, statusAt time.Time) string {
	if e == nil || o.snapshots == nil {
		return status
	}
	snapshots := o.snapshots
	for _, check := range e.checkNames {
		if e.checkTypes[check] != checks.CheckTypeService {
			continue
		}
		snap, ok := snapshots[check]
		if !ok || !snap.At.After(statusAt) {
			continue
		}
		observed := servicemgr.Status(cfgval.String(snap.Data[checks.DataKeyStatus]))
		if !normalizedServiceStatus(observed) {
			continue
		}
		return string(observed)
	}
	return status
}

func normalizedServiceStatus(status servicemgr.Status) bool {
	switch status {
	case servicemgr.StatusActive, servicemgr.StatusInactive, servicemgr.StatusPaused, servicemgr.StatusFailed, servicemgr.StatusUnknown, servicemgr.StatusIdle:
		return true
	default:
		return false
	}
}

func (b *WebBackend) serviceObservability(name string, e *webEntry, observation serviceObservation, status, checkHealth string, monitored, observed bool) (bool, []string) {
	if e == nil {
		return false, nil
	}
	idle := strings.EqualFold(status, string(servicemgr.StatusIdle))
	if !backendUp(status) || !monitored || !observed {
		if b.observability != nil {
			b.observability.Clear(name)
		}
		if monitored && !observed {
			return false, []string{observabilityMissingStartup}
		}
		return false, nil
	}

	const observabilityMissingCapacity = 3

	missing := make([]string, 0, observabilityMissingCapacity)
	addMissing := func(label string) {
		if !slices.Contains(missing, label) {
			missing = append(missing, label)
		}
	}
	if len(e.checkNames) > 0 && (len(observation.snapshots) < len(e.checkNames) || checkHealth == checkHealthUnknown) {
		addMissing(config.SectionChecks)
	}
	if b.observability != nil {
		if _, ready := b.observability.Ready(name); !ready {
			addMissing(observabilityMissingHistory)
		}
		// An idle service has nothing running to observe until it is activated.
		if !e.noResidentProcess && !idle {
			switch observation.runtimeObservability() {
			case runtimeObservabilityEmpty:
				addMissing(observabilityMissingProcesses)
			case runtimeObservabilityPending:
				addMissing(observabilityMissingRuntime)
			case runtimeObservabilityReady:
			}
		}
	}
	if len(missing) > 0 {
		return false, missing
	}
	return true, nil
}

// serviceStateReason returns the highest-precedence machine-readable cause of
// an operator-facing service state. It reads only current worker snapshots: a
// web request must never run a config command or scan /proc.
func (o serviceObservation) serviceStateReason(e *webEntry) string {
	// A check whose program cannot load a library observed nothing, and that is
	// what turns its failure into a warning: it is the cause to show, also when
	// the program is the configuration test's.
	for _, cs := range o.currentSnapshotsOfType(e, checks.CheckTypeCommand) {
		if _, missing := cs.Data[checks.DataKeyMissingLibrary]; missing {
			return stateReasonCheckLibraryMissing
		}
	}
	if cs, ok := o.snapshots[config.ConfigurationCheckName]; ok && !cs.healthy() {
		// An analyzer warning means the command passed and printed something
		// worth reading (a deprecated option): the configuration still loads.
		if cfgval.String(cs.Data[checks.DataKeyPatternSeverity]) == string(severity.Warning) {
			return stateReasonConfigurationWarning
		}
		return stateReasonConfigurationInvalid
	}
	for finding := range o.staleFindings(e) {
		return finding.reason
	}
	return ""
}

// staleFinding is one current reading that the service runs replaced files a
// restart would renew.
type staleFinding struct {
	check, reason string
	since         time.Time // zero when unknown
	// unexplained marks a finding that no configuration choice accounts for: a
	// binary that is no longer installed, or one only a process check noticed.
	unexplained bool
}

// staleFindings yields the current ones, replaced binaries first.
func (o serviceObservation) staleFindings(e *webEntry) iter.Seq[staleFinding] {
	return func(yield func(staleFinding) bool) {
		finding := func(check string, cs CheckSnapshot, reason string) staleFinding {
			since, _ := time.Parse(time.RFC3339, cfgval.AsString(cs.Data[checks.DataKeyReplacedAt]))
			return staleFinding{check: check, reason: reason, since: since}
		}
		// A service may declare its own stale_binary check beside the injected
		// one, and a replaced binary either check found is still one. When only
		// a launcher or helper is outdated the daemon is not.
		reported := false
		for check, cs := range o.currentSnapshotsOfType(e, checks.CheckTypeStaleBinary) {
			scope := cs.Data[checks.DataKeyReplacedScope]
			if cs.OK || scope == checks.StaleScopeHelper {
				continue
			}
			f := finding(check, cs, stateReasonStaleBinary)
			f.unexplained = scope == checks.StaleScopeRemoved
			reported = true
			if !yield(f) {
				return
			}
		}
		// A service with an explicitly empty process set gets no injected check;
		// an exact-exe process check it declares is then what notices the
		// replaced binary, and it publishes the same condition.
		for check, cs := range o.currentSnapshotsOfType(e, checks.CheckTypeProcess) {
			if cs.OK || cs.Data[checks.DataKeyReplacedBinaries] == nil {
				continue
			}
			f := finding(check, cs, stateReasonStaleBinary)
			f.unexplained = !reported
			if !yield(f) {
				return
			}
		}
		for check, cs := range o.currentSnapshotsOfType(e, checks.CheckTypeStaleLibraries) {
			blocked, known := cs.Data[checks.DataKeyActionBlocked].(bool)
			if !cs.OK && !cs.Unavailable && known && !blocked && !yield(finding(check, cs, stateReasonStaleLibraries)) {
				return
			}
		}
	}
}

// pendingRestart is what a service that runs replaced files waits for.
type pendingRestart struct {
	state  string // "" when nothing is pending
	since  time.Time
	heldBy string // the guard's message, for restart_waiting
}

// pendingRestart tells the restart an operator has to look into from the one
// that already has an owner: a rule a guard is holding, or, when no rule renews
// the service, the operator who configured it so. Both return to
// restart_required once they have waited engine.restart_overdue_after.
func (b *WebBackend) pendingRestart(name string, e *webEntry, observation serviceObservation, stateReason string) pendingRestart {
	if stateReason != stateReasonStaleBinary && stateReason != stateReasonStaleLibraries {
		return pendingRestart{}
	}
	var pending pendingRestart
	automatic, unexplained := false, false
	for finding := range observation.staleFindings(e) {
		automatic = automatic || e.renewedChecks[finding.check]
		unexplained = unexplained || finding.unexplained
		if !finding.since.IsZero() && (pending.since.IsZero() || finding.since.Before(pending.since)) {
			pending.since = finding.since
		}
	}
	overdue := !pending.since.IsZero() &&
		observation.at.Sub(pending.since) > config.EngineDuration(b.cfg, config.EngineKeyRestartOverdueAfter, DefaultEngineRestartOverdueAfter)
	held := ""
	if b.remediation != nil {
		report, _ := b.remediation.Get(name)
		held = report.HeldRestart
	}
	switch {
	case unexplained || overdue || (automatic && held == ""):
		pending.state = TargetStateRestartRequired
	case automatic:
		pending.state, pending.heldBy = TargetStateRestartWaiting, held
	default:
		pending.state = TargetStateMaintenancePending
	}
	return pending
}

// currentSnapshotsOfType returns this service's checks of the given type whose
// published snapshot is still current, in declaration order. It stops as soon
// as the consumer has its answer, without allocating a result slice.
//
// Order is part of the contract: a service may declare several checks of one type
// (the injected `strays` beside an operator's bounded instances, or a second
// stale_binary check), so it walks checkNames rather than the checkTypes map —
// ranging over a map would answer differently between requests. Each caller then
// applies its own policy: the warning fires on any failing check, the stray count
// takes the first, since every strays check counts the same set.
func (o serviceObservation) currentSnapshotsOfType(e *webEntry, checkType string) iter.Seq2[string, CheckSnapshot] {
	return func(yield func(string, CheckSnapshot) bool) {
		if e == nil || e.checkTypes == nil || o.snapshots == nil {
			return
		}
		snap := o.snapshots
		for _, check := range e.checkNames {
			if e.checkTypes[check] != checkType {
				continue
			}
			if cs, ok := snap[check]; ok && !yield(check, cs) {
				return
			}
		}
	}
}

// serviceStrayCount returns how many processes the service cannot account for,
// read from the strays check's published snapshot. Like serviceStateReason it
// must not discover processes: the list endpoint renders every service on one
// request, so a /proc walk per row would put the whole fleet's discovery on the
// browser's critical path. Daemon cycles own that evidence.
//
// A service with no current strays snapshot reports 0, which the dashboard renders
// as no column value at all — "not measured" and "nothing found" are told apart by
// the check row in the detail, not by this number.
func (o serviceObservation) serviceStrayCount(e *webEntry) int {
	for _, cs := range o.currentSnapshotsOfType(e, checks.CheckTypeStrays) {
		n, _ := cfgval.Int(cs.Data[checks.DataKeyCount])
		return n
	}
	return 0
}

// onlyMissingProcesses reports whether the empty process tree is the sole
// indicator gap. Anything else in the list is genuinely still populating, so
// the service keeps reading as collecting until that settles and the blind
// spot is the only thing left.
func onlyMissingProcesses(missing []string) bool {
	return len(missing) == 1 && missing[0] == observabilityMissingProcesses
}

// checkView builds one check's detail row from its latest snapshot.
func (o serviceObservation) checkView(cn string, e *webEntry) web.Check {
	cs, seen := o.rawSnapshots[cn]
	_, current := o.snapshots[cn]
	ch := web.Check{
		Name:    cn,
		Type:    e.checkTypes[cn],
		Reports: e.checkReports[cn],
		Stale:   seen && !current,
		Ran:     current && cs.Ran,
	}
	if current {
		// Availability, not the raw comparison: a condition check reports OK
		// when its threshold is crossed, so passing it through unchanged would
		// render a healthy sensor as "fail" next to a 100% SLA column. A
		// verdictless check has no availability to report, so it carries the
		// sensed state itself — that is what active/inactive renders. A check
		// may also publish a verdictless reading on its own (a process check
		// that found its binary replaced), and that reading is a state too:
		// rendering it as "ok" would contradict the message beside it.
		ch.OK = cs.healthy()
		if checks.VerdictlessMode(ch.Reports) || cs.Observation == checks.ObservationNeutral {
			ch.OK = cs.OK
			ch.Reports = checks.ReportsState
		}
		ch.Optional = cs.Optional
		ch.Severity = cs.severityOr(severity.Level(e.checkSeverities[cn])).String()
		ch.Skipped = cs.Skipped
		ch.Message = cs.Message
		if cs.healthy() && !cs.Skipped && !checks.VerdictlessMode(ch.Reports) {
			ch.Summary = cfgval.String(cs.Data[checks.DataKeySummary])
		}
		ch.Readings = checkReadings(e.checkTypes[cn], cs.Data)
	}
	if seen && !cs.At.IsZero() {
		ch.At = cs.At.UTC().Format(time.RFC3339)
	}
	ch.Metrics = webCheckMetricsForReadings(ch.Type, e.checkGraphs[cn], e.checkBands[cn], ch.Readings)
	if current {
		setCurrentMetricValues(ch.Metrics, cs.Data)
	}
	return ch
}

// webCheckMetricsForReadings narrows device-dependent SMART metrics to the
// attributes this drive has actually published. SMART's graph declaration is
// the union of ATA and NVMe attributes, while an individual device normally
// implements only a subset. Retained last-sample readings still prove support
// after a device becomes unavailable, so its historical graph remains useful.
// Fixed-schema checks keep advertising their resolved metrics before the first
// sample; an empty history window is different from an unsupported attribute.
func webCheckMetricsForReadings(checkType string, graphs []checks.GraphMetric, bands []checks.BandMetric, readings []web.WatchReading) []web.CheckMetric {
	if checkType != checks.CheckTypeSmart || len(graphs) == 0 {
		return webCheckMetrics(graphs, bands)
	}
	fields := make(map[string]struct{}, len(readings))
	for _, reading := range readings {
		fields[reading.Field] = struct{}{}
	}
	supported := make([]checks.GraphMetric, 0, len(graphs))
	for _, graph := range graphs {
		_, current := fields[graph.Key]
		_, retained := fields[checks.LastSampleKey(graph.Key)]
		if current || retained {
			supported = append(supported, graph)
		}
	}
	return webCheckMetrics(supported, bands)
}

// webCheckMetrics is the payload form of one check's resolved line metrics and
// state bands. A service check and a host watch both advertise through it, and
// both hand it the lists the recorder itself resolved. Capability-dependent
// checks narrow the line list through webCheckMetricsForReadings first.
func webCheckMetrics(graphs []checks.GraphMetric, bands []checks.BandMetric) []web.CheckMetric {
	if len(graphs) == 0 && len(bands) == 0 {
		return nil
	}
	out := make([]web.CheckMetric, 0, len(graphs)+len(bands))
	for _, m := range graphs {
		out = append(out, web.CheckMetric{Name: m.Key, Unit: m.Unit, Label: m.Label})
	}
	for _, b := range bands {
		out = append(out, web.CheckMetric{Name: b.Key, Band: true, Severity: b.Severity.String(), Label: b.Label})
	}
	return out
}

// setCurrentMetricValues attaches one current snapshot's numeric values to the
// graph declarations already exposed by the payload. The recorder selects
// samples through the same NumericData contract, so the current number and its
// historical series cannot disagree about which result fields are numeric.
func setCurrentMetricValues(metrics []web.CheckMetric, data map[string]any) {
	for i := range metrics {
		if metrics[i].Band {
			continue
		}
		value, ok := checks.NumericData(data[metrics[i].Name])
		if !ok {
			continue
		}
		metrics[i].Value = &value
	}
}

func (o serviceObservation) serviceCheckHealth(e *webEntry, monitored bool) string {
	if e == nil {
		return checkHealthUnknown
	}
	return checkHealthSummary(o.snapshots, e.checkNames, e.checkSeverities, monitored)
}

// serviceCheckSnapshotCurrentAt accepts only a result produced by the configured
// check type, the current check configuration, and no older than two effective
// check intervals. A reload may keep a check name while changing its type,
// cadence or target.
func serviceCheckSnapshotCurrentAt(e *webEntry, name string, snap CheckSnapshot, at time.Time) bool {
	if e == nil || snap.At.IsZero() || snap.CheckType != e.checkTypes[name] || !snapshotConfigMatches(e.configID, snap.ConfigID) {
		return false
	}
	interval := e.checkIntervals[name]
	if interval <= 0 {
		interval = e.interval
	}
	return at.Sub(snap.At) <= runtimePublishMaxAge(interval)
}

// runtimeObservability classifies the per-service runtime indicator. The split
// that matters is between "no answer yet" and "a complete answer of nothing":
// workers publish a sample every observed cycle, so a fresh sample counting
// zero processes is the daemon reporting that it looked and found none, not
// that the numbers are still on their way.
type runtimeObservability int

const (
	runtimeObservabilityPending runtimeObservability = iota
	runtimeObservabilityEmpty
	runtimeObservabilityReady
)

func (o serviceObservation) runtimeObservability() runtimeObservability {
	if !o.runtimeTracked {
		return runtimeObservabilityReady
	}
	if !o.runtimeFresh {
		return runtimeObservabilityPending
	}
	if o.runtime.Count == 0 {
		return runtimeObservabilityEmpty
	}
	if o.runtime.HasCPU && o.runtime.IOReady {
		return runtimeObservabilityReady
	}
	return runtimeObservabilityPending
}

func (b *WebBackend) decorateRemediation(name string, svc *web.Service) {
	if svc == nil {
		return
	}
	if !svc.Monitored {
		svc.RemediationState = TargetStatePaused
		return
	}
	if b.remediation == nil {
		svc.RemediationState = remediationStatePending
		return
	}
	rep, ok := b.remediation.Get(name)
	if !ok {
		svc.RemediationState = remediationStatePending
		return
	}
	switch {
	case rep.Allowed:
		svc.RemediationState = remediationStateEligible
	case rep.Reason != "":
		svc.RemediationState = rep.Reason
	default:
		svc.RemediationState = remediationStateBlocked
	}
	if !rep.NextEligibleAt.IsZero() {
		svc.NextEligibleAt = rep.NextEligibleAt.UTC().Format(time.RFC3339)
	}
}

func (b *WebBackend) operationSettlingPending(name string, records map[string]state.OperationSettlingRecord, operationTimeout time.Duration, operationActive bool) bool {
	if b.operationSettling == nil {
		return false
	}
	rec, found := records[name]
	var err error
	if records == nil {
		rec, found, err = b.operationSettling.OperationSettling(name)
	}
	if err != nil {
		b.serviceEmitter(name)(eventActionOperationSettling, eventKindError, "", err.Error())
		return false
	}
	if !found {
		return false
	}
	// A finished relaunch is the worker's to take, however late it reads it.
	if rec.Phase != state.OperationSettlingRelaunched && !rec.UpdatedAt.IsZero() && b.webNow().Sub(rec.UpdatedAt) > operationSettlingMaxAge(operationTimeout) {
		// A native stop timeout can run past the age limit, as the worker knows.
		if rec.Phase == state.OperationSettlingRunning && operationActive {
			return true
		}
		if err := b.operationSettling.ClearOperationSettling(name); err != nil {
			b.serviceEmitter(name)(eventActionOperationSettling, eventKindError, "", err.Error())
		}
		return false
	}
	return rec.Phase == state.OperationSettlingRunning || rec.Phase == state.OperationSettlingSettling || rec.Phase == state.OperationSettlingRelaunched
}

// checkHealthSummary reports required-check health for the service list.
// It uses the same canonical observation as workers and SLA availability: only
// a required failing or unavailable observation counts as failing; skipped and
// neutral observations are ignored. Paused services are "paused"; services with
// no observed checks yet are "unknown". The caller supplies snapshots already
// filtered for the running configuration and freshness window.
//
// A failing check the operator graded an advisory — `severity: warning`, or the
// `optional: true` that has always meant the same thing — is not counted as
// failing, but it no longer vanishes either: with no real failure beside it the
// service reads "warning", which is the difference between a quiet degradation
// and a clean bill of health. The snapshot carries the grade the check gave its
// own result; severities maps a check name to its declared `severity:`, read
// from live configuration, and decides for a snapshot that carries none — one
// persisted before the grade was stored — so it is graded correctly on the
// first cycle.
//
// The configuration test reads warning whatever its grade: it judges the next
// start while the service keeps serving, so it is graded error for the
// operator's notifications but would misreport a working service as failed.
func checkHealthSummary(snap map[string]CheckSnapshot, checkNames []string, severities map[string]string, monitored bool) string {
	if !monitored {
		return TargetStatePaused
	}
	if len(checkNames) == 0 {
		return ""
	}
	observed := false
	failing := 0
	warning := 0
	for _, name := range checkNames {
		cs, seen := snap[name]
		if !seen {
			continue
		}
		observed = true
		if cs.healthy() {
			continue
		}
		if name == config.ConfigurationCheckName || cs.Optional || cs.severityOr(severity.Level(severities[name])).Advisory() {
			warning++
			continue
		}
		failing++
	}
	if !observed {
		return checkHealthUnknown
	}
	if failing > 0 {
		return checkHealthFailing
	}
	if warning > 0 {
		return checkHealthWarning
	}
	return TargetStateOK
}

// ServiceCount returns the count from this immutable configuration generation.
func (b *WebBackend) ServiceCount() int { return len(b.order) }

// Services returns the web view of every configured service.
func (b *WebBackend) Services(ctx context.Context) []web.Service {
	reports, _ := b.lockReportsByService()
	return b.servicesWithLockReports(ctx, reports)
}

func (b *WebBackend) servicesWithLockReports(ctx context.Context, reports map[string]locks.Report) []web.Service {
	out := make([]web.Service, 0, len(b.order))
	lastEvents := b.lastServiceEvents()
	lastOperations := b.lastOperations("")
	operating := b.operationActiveByService()
	monitored := b.monitorRecords()
	mutes := b.notifyMuteRecords()
	var settling map[string]state.OperationSettlingRecord
	if source, ok := b.operationSettling.(interface {
		OperationSettlingStates() (map[string]state.OperationSettlingRecord, error)
	}); ok {
		records, err := source.OperationSettlingStates()
		settling = records
		if err != nil {
			// One failed read answers for the whole list: report it once, and
			// read no service's marker again, which repeated the same error for
			// every service on every refresh.
			b.serviceEmitter("")(eventActionOperationSettling, eventKindError, "", err.Error())
			settling = map[string]state.OperationSettlingRecord{}
		}
	}
	readAt := b.webNow()
	for _, name := range b.order {
		e := b.entries[name]
		if e == nil {
			continue
		}
		svc := b.viewWithRuntime(ctx, name, e, b.observeService(name, e), lastEvents[name], serviceLockView{
			active: activeLockNamesFromReport(reports[name]),
			readAt: readAt, monitorRecords: monitored, settlingRecords: settling, muteRecords: mutes,
			operationActive: operating[name],
			ready:           true,
		})
		svc.LastOperation = lastOperations[name]
		out = append(out, svc)
	}
	return out
}

// Detail returns the full detail view for one service.
func (b *WebBackend) Detail(ctx context.Context, name string) (web.Detail, bool) {
	e := b.entries[name]
	if e == nil {
		return web.Detail{}, false
	}
	observation := b.observeService(name, e)
	lastOperation := b.lastOperations(name)[name]
	if e.disabled {
		svc := b.viewWithRuntime(ctx, name, e, observation, b.lastServiceEvent(name), serviceLockView{})
		svc.LastOperation = lastOperation
		return web.Detail{Service: svc}, true
	}
	report, lockErr := serviceLocksReport(b.cfg, name)
	d := web.Detail{Service: b.viewWithRuntime(ctx, name, e, observation, b.lastServiceEvent(name), serviceLockView{
		active: activeLockNamesFromReport(report), operationActive: operationActive(b.cfg, name), ready: true,
	})}
	d.Service.LastOperation = lastOperation
	now := observation.at

	for _, cn := range e.checkNames {
		d.Checks = append(d.Checks, observation.checkView(cn, e))
	}

	for i := range report.Locks {
		d.Locks = append(d.Locks, lockToWebAt(report.Locks[i], name, now))
	}
	d.LockWarnings = slices.Clone(report.Warnings)
	if lockErr != nil {
		d.LockWarnings = append(d.LockWarnings, lockErr.Error())
	}

	if !e.noResidentProcess {
		procs, procWarnings := e.discoverer.Discover(e.selectors)
		procWarnings = append(slices.Clone(e.processWarnings), procWarnings...)
		if len(procWarnings) > 0 {
			d.ProcessWarnings = procWarnings
		}
		d.Processes, d.ProcessTotals = aggregateProcesses(procs, b.runtimeMetricReader())
		if sample, ok := b.currentLive(name, e); ok {
			attachLiveCPU(&d, sample)
		}
	}
	if b.remediation != nil {
		if rep, ok := b.remediation.Get(name); ok {
			r := remediationToWeb(rep)
			d.Remediation = &r
		}
	}
	if b.ruleWindows != nil {
		if reps, ok := b.ruleWindows.Get(name); ok {
			for _, rep := range reps {
				d.Rules = append(d.Rules, ruleWindowToWeb(rep))
			}
		}
	}
	return d, true
}
