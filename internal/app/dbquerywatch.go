package app

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/conn"
	"sermo/internal/metrics"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
	"sermo/internal/severity"
	"sermo/internal/state"
	"sermo/internal/units"
)

// Hook environment of a db_queries fire.
const (
	sermoEnvDBQueryID      = sermoEnvPrefix + "DB_QUERY_ID"
	sermoEnvDBUser         = sermoEnvPrefix + "DB_USER"
	sermoEnvDBName         = sermoEnvPrefix + "DB_NAME"
	sermoEnvDBHost         = sermoEnvPrefix + "DB_HOST"
	sermoEnvDBEngine       = sermoEnvPrefix + "DB_ENGINE"
	sermoEnvElapsedSeconds = sermoEnvPrefix + "ELAPSED_SECONDS"
	sermoEnvQuery          = sermoEnvPrefix + "QUERY"
)

const (
	// dbQueryEventCheckPrefix keys each statement's own event_notify incident.
	dbQueryEventCheckPrefix = "query:"
	// dbQueryStateSlot keeps the name stored before the record also held the
	// outage, so the kill pacing already saved is still found.
	dbQueryStateSlot       = "db-queries-policy"
	dbQueryChangeLong      = "long"
	dbQueryChangeEnded     = "ended"
	dbQueryChangeThreshold = "threshold"
	dbQueryChangeCleared   = "cleared"
)

// dbQueryKillFunc stops one listed statement (checks.KillDBQuery).
type dbQueryKillFunc func(context.Context, checks.DBQueryConfig, checks.DBQueryKill) (checks.DBQuery, error)

// dbQueryState is one tracked statement.
type dbQueryState struct {
	query     checks.DBQuery
	killTried bool // the automatic kill already acted (or reported) on it
	killHeld  bool // the policy's hold-back was already reported
	// prevTicks/prevRead/prevWrite at prevAt are the statement thread's
	// counters at the previous sample, the baseline of its CPU and IO rates.
	// serverThread is whether the statement's thread belongs to the database
	// server (1), not (-1) or not yet checked (0): read once per statement.
	serverThread int8
	prevAt       time.Time
	prevTicks    uint64
	hadCPU       bool
	prevRead     uint64
	prevWrite    uint64
	hadIO        bool
}

// dbQueryProcfs reads one statement's thread (MySQL/MariaDB) or backend
// process (PostgreSQL) counters. /proc/<tid>/stat and io answer for the whole
// thread group, so a thread is read under /proc/<tgid>/task/<tid>.
type dbQueryProcfs interface {
	NumCPU() int
	ThreadCPU(pid, tid int) (uint64, bool)
	ThreadIO(pid, tid int) (read, write uint64, ok bool)
	ProcessRSS(pid int) (uint64, bool)
	// ThreadExe is the executable of the process a thread belongs to.
	ThreadExe(tid int) (string, bool)
}

// osDBQueryProcfs reads the host /proc.
type osDBQueryProcfs struct{ metrics.OSReader }

func (osDBQueryProcfs) ThreadExe(tid int) (string, bool) {
	return process.Executable(tid)
}

// dbServerExes are the executable names of each engine's server process.
var dbServerExes = map[string][]string{
	checks.SQLEngineMySQL:    {"mysqld", "mariadbd"},
	checks.SQLEngineMariaDB:  {"mysqld", "mariadbd"},
	checks.SQLEnginePostgres: {"postgres", "postmaster"},
}

// isDBServerExe reports whether exe is a server executable of engine; a
// versioned binary ("mysqld-8.0") counts.
func isDBServerExe(engine, exe string) bool {
	base := filepath.Base(exe)
	for _, name := range dbServerExes[engine] {
		if strings.HasPrefix(base, name) {
			return true
		}
	}
	return false
}

// dbQueryWatcher tracks the statements a database server runs. It owns each
// statement's resource or duration incident and its recovery. A service watch may also stop
// statements through the service's operation engine (then.kill_query).
type dbQueryWatcher struct {
	name      string
	severity  severity.Level
	cfg       checks.DBQueryConfig
	check     map[string]any
	hook      HookSpec
	notifiers []notify.Notifier
	dryRun    bool
	inPanic   func() bool
	runner    HookRunner
	now       func() time.Time
	emit      func(Event)
	sample    func(context.Context, checks.DBQueryConfig) (checks.DBQuerySample, error) // longest first
	publish   func(string, string, checks.Result)
	restore   func() []checks.DBQuery
	// status, set for a service watch, skips cycles while the service is not
	// running: a stopped server has no statements to report.
	status func(context.Context) (servicemgr.Status, error)
	// procfs reads a local statement's counters.
	procfs     dbQueryProcfs
	kill       *checks.DBQueryKillSpec
	killer     func(context.Context, operation.DBQueryTarget) operation.Result
	policy     rules.Policy
	stateStore WatchStateStore

	// state is nil until loadState restored the previous daemon's statements.
	state map[string]*dbQueryState
	dbQueryRecord
}

// dbQueryRecord is the outage and the kill pacing, which share one runtime
// record. A failed read or write of it is repeated on the next cycle; until it is
// read it is not written, which would erase the stored kill pacing, and nothing is
// killed.
type dbQueryRecord struct {
	unavailable  bool
	policyState  rules.RemediationState
	recordLoaded bool
	recordDirty  bool
}

func (w *dbQueryWatcher) edgeMemory() any { return w.dbQueryRecord }

// adoptEdgeMemory takes over what the store may lack because its last write
// failed. The statements come back from the published snapshot (loadState).
func (w *dbQueryWatcher) adoptEdgeMemory(memory any) {
	if previous, ok := memory.(dbQueryRecord); ok {
		w.dbQueryRecord = previous
	}
}

// buildDBQueriesWatch builds a db_queries watch. kill is only reachable from a
// service watch: the kill runs through the service's operation engine.
func buildDBQueriesWatch(name string, entry, checkEntry map[string]any, deps Deps, interval time.Duration) (*Watch, string) {
	cfg, err := checks.ParseDBQueryConfig(checkEntry)
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = deps.DefaultTimeout
	}
	kill, err := parseKillQuery(entry, cfg)
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	if kill != nil && deps.DBQueryEngine == nil {
		return nil, watchSubjectPrefix + name + ": then.kill_query requires a service watch: the kill runs through the service operation engine"
	}
	actions, err := resolveWatchActions(entry, deps, watchActionOptions{
		checkType:    checks.CheckTypeDBQueries,
		emptyMessage: "then requires a hook, notify or kill_query, or omit then for dashboard/event-log alerts",
	})
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	policy := rules.ParsePolicy(entry)
	if kill != nil && policy.Cooldown <= 0 {
		// Belt and braces with the validator: a zero policy would allow a kill
		// every cycle.
		return nil, watchSubjectPrefix + name + ": then.kill_query requires a policy with a positive cooldown"
	}
	snapshots := deps.WatchSnapshots
	w := &dbQueryWatcher{
		name:       name,
		severity:   watchSeverityFor(checks.CheckTypeDBQueries, entry, checkEntry),
		cfg:        cfg,
		check:      checkEntry,
		hook:       actions.hook,
		notifiers:  resolveNotifiers(actions.effectiveNames, deps.Notifiers),
		dryRun:     config.DryRun(entry),
		inPanic:    deps.Panic.Active,
		runner:     OSHookRunner{Runner: deps.ExecxRunner},
		now:        deps.Now,
		emit:       deps.Emit,
		sample:     checks.SampleDBQueries,
		publish:    publishWatchSnapshots(snapshots, deps.watchConfigID),
		restore:    func() []checks.DBQuery { return restoreDBQueries(snapshots, name) },
		procfs:     osDBQueryProcfs{},
		kill:       kill,
		killer:     deps.DBQueryEngine,
		policy:     policy,
		stateStore: deps.WatchState,
	}
	if deps.WatchCheckDeps != nil {
		w.status = deps.WatchCheckDeps.Status
	}
	watch := newStatefulWatch(name, checks.CheckTypeDBQueries, entry, deps, interval, w.runCycle)
	watch.edges = w
	return watch, ""
}

// parseKillQuery reads then.kill_query through the shared parser the config
// validator also uses; the builder refuses what validation reports.
func parseKillQuery(entry map[string]any, cfg checks.DBQueryConfig) (*checks.DBQueryKillSpec, error) {
	then, err := thenMap(entry)
	if err != nil || then == nil {
		return nil, err
	}
	raw, present := then[config.WatchThenKeyKillQuery]
	if !present {
		return nil, nil //nolint:nilnil // absent optional kill_query has no parse error
	}
	spec, err := checks.ParseDBQueryKill(raw, cfg)
	if err != nil {
		return nil, fmt.Errorf("then.%s: %w", config.WatchThenKeyKillQuery, err)
	}
	return &spec, nil
}

// restoreDBQueries reads the statements the watch's last persisted snapshot
// listed, so a restarted daemon resumes its open incidents.
func restoreDBQueries(snapshots *WatchSnapshots, name string) []checks.DBQuery {
	snaps := snapshots.Get(name, checks.CheckTypeDBQueries)
	out := make([]checks.DBQuery, 0, len(snaps))
	for _, snap := range snaps {
		out = append(out, checks.DBQueryIncidentsFromData(snap.Data)...)
	}
	return out
}

func (w *dbQueryWatcher) runCycle(ctx context.Context) {
	w.loadRecord()
	// Persist an already executed action without executing it again, even if
	// its statement has ended or the monitored service is now stopped.
	if w.recordDirty && ctx.Err() == nil {
		w.persistRecord()
	}
	w.loadState()
	if st, stopped := w.serviceStopped(ctx); stopped {
		w.publishSkipped(string(st))
		return
	}
	// One defaults_file read per cycle serves both the sample and Local.
	cfg, err := w.cfg.Resolved()
	var sample checks.DBQuerySample
	if err == nil {
		sampleCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		sample, err = w.sample(sampleCtx, cfg)
		cancel()
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		failure := classifySampleFailure(err)
		w.publishUnavailable(failure)
		w.reportAvailability(ctx, &failure)
		return
	}
	w.reportAvailability(ctx, nil)
	observe := observeOnlyCycle(ctx)
	now := clockOrNow(w.now)()
	local := cfg.Local()
	queries := sample.Queries
	seen := make(map[string]bool, len(queries))
	connections := make(map[int64]bool, len(queries))
	unknownCount := 0
	for i := range queries {
		key := queries[i].ItemKey()
		seen[key] = true
		connections[queries[i].ID] = true
		if !w.updateStatement(ctx, &queries[i], now, local, observe) {
			unknownCount++
		}
	}
	if !observe && ctx.Err() == nil {
		for key, st := range w.state {
			if !seen[key] && ctx.Err() == nil {
				if !sample.Complete && st.query.Alerted && !connections[st.query.ID] {
					// Absence alone proves nothing, but a different statement on
					// the same connection confirms that this one ended.
					continue
				}
				if !w.recover(ctx, key, st, dbQueryChangeEnded) {
					delete(w.state, key)
				}
			}
		}
		w.autoKill(ctx, now, seen)
		w.decayKillBackoff(now)
	}
	w.publishQueries(sample, unknownCount)
}

// serviceStopped reports a service the backend says is not running. A query
// that fails or times out says nothing, and the cycle's sample then decides.
func (w *dbQueryWatcher) serviceStopped(ctx context.Context) (servicemgr.Status, bool) {
	if w.status == nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(w.cfg.Timeout, DefaultEngineCheckTimeout))
	defer cancel()
	st, err := w.status(ctx)
	return st, err == nil && st != servicemgr.StatusActive
}

// updateStatement owns a sampled statement's incident transitions. Observation
// may refresh its readings but cannot announce, recover or discard an incident.
// It returns whether the configured predicates have a decisive reading.
func (w *dbQueryWatcher) updateStatement(ctx context.Context, q *checks.DBQuery, now time.Time, local, observe bool) bool {
	// What a reload or a stop leaves undone is the next generation's to report.
	observe = observe || ctx.Err() != nil
	key := q.ItemKey()
	st := w.state[key]
	replaced := st != nil && !st.query.SameStatement(*q)
	if replaced {
		if !observe {
			observe = w.recover(ctx, key, st, dbQueryChangeEnded)
		}
		st = nil
	}
	q.DisplayIdentity = q.Identity
	if st == nil {
		st = &dbQueryState{}
	} else if q.Identity != "" {
		q.DisplayIdentity = cmp.Or(st.query.DisplayIdentity, st.query.Identity, q.Identity)
	}
	if local {
		w.measure(st, q, now)
	}
	q.Alerted, q.Announced, q.AlertOwed = st.query.Alerted, st.query.Announced, st.query.AlertOwed
	matched, ready := w.cfg.QueryMatches(*q)
	q.Matched, q.Long = matched, matched && !w.cfg.HasResourceThresholds()
	if !observe {
		if matched && (!q.Alerted || q.AlertOwed) {
			q.Alerted = true
			q.Announced, q.AlertOwed = w.fire(ctx, key, *q)
		} else if q.Alerted && !matched && ready {
			st.query = *q
			// Owed, the recovery goes out again, or the alert does if the
			// statement matches again first.
			observe = w.recover(ctx, key, st, dbQueryChangeCleared)
			q.Alerted, q.Announced, q.AlertOwed = observe, observe && q.Announced, observe
		}
	}
	if !observe {
		observeWatchAlarm(ctx, dbQueryEventCheck(key), state.WatchAlarmSlot{Active: q.Alerted, Severity: w.severity.Resolved().String()})
	}
	st.query = *q
	if !observe || !replaced {
		// A replacement during observation, or whose recovery was cut, leaves the
		// old incident pending.
		// The next live cycle recovers it before tracking the replacement.
		w.state[key] = st
	}
	return ready
}

// measure fills a local statement's CPU share and IO rates since the previous
// sample from its own thread (MySQL/MariaDB) or backend process (PostgreSQL),
// and a PostgreSQL backend's resident memory. The caller measures only a local
// server: a remote server's thread ids name nothing on this host.
func (w *dbQueryWatcher) measure(st *dbQueryState, q *checks.DBQuery, now time.Time) {
	if st.query.OSThreadID != q.OSThreadID {
		st.serverThread = 0
		st.hadCPU, st.hadIO = false, false
	}
	tid := int(q.OSThreadID)
	if tid <= 0 {
		return
	}
	// /proc/<tid>/task/<tid> is the thread itself, whatever its process;
	// /proc/<tid>/stat would be its whole thread group. A PostgreSQL backend
	// is a single-threaded process, so the same path serves it.
	// A loopback port or a mounted socket can reach a server in another PID
	// namespace (a container), whose thread ids name unrelated host
	// processes: measure only a thread of the database server itself.
	if st.serverThread == 0 {
		st.serverThread = -1
		if exe, ok := w.procfs.ThreadExe(tid); ok && isDBServerExe(q.Engine, exe) {
			st.serverThread = 1
		}
	}
	if st.serverThread < 0 {
		return
	}
	ticks, cpuOK := w.procfs.ThreadCPU(tid, tid)
	if cpuOK && st.hadCPU {
		q.CPUThread, q.CPUReady = metrics.CPUPercent(st.prevTicks, ticks, st.prevAt, now, metrics.LinuxClockTicks, 1)
		q.CPU = q.CPUThread / float64(max(w.procfs.NumCPU(), 1))
	}
	read, write, ioOK := w.procfs.ThreadIO(tid, tid)
	r, rOK := ioBytesPerSec(st.prevRead, read, st.hadIO, ioOK, st.prevAt, now)
	wr, wOK := ioBytesPerSec(st.prevWrite, write, st.hadIO, ioOK, st.prevAt, now)
	q.IORead, q.IOWrite, q.IOReady = r, wr, rOK && wOK
	st.prevAt = now
	st.prevTicks, st.hadCPU = ticks, cpuOK
	st.prevRead, st.prevWrite, st.hadIO = read, write, ioOK
	if q.Engine == checks.SQLEnginePostgres {
		if rss, ok := w.procfs.ProcessRSS(tid); ok {
			q.MemoryBytes, q.MemoryReady = uintToInt64(rss), true
		}
	}
}

// loadState restores the statements and the outage the previous daemon already
// alerted, so one still open is not re-announced and one that ended meanwhile
// is recovered on the first live cycle.
func (w *dbQueryWatcher) loadState() {
	if w.state != nil {
		return
	}
	w.state = map[string]*dbQueryState{}
	if w.restore == nil {
		return
	}
	restored := w.restore()
	for i := range restored {
		if restored[i].Alerted {
			w.state[restored[i].ItemKey()] = &dbQueryState{query: restored[i]}
		}
	}
}

// fire alerts one statement (see dispatch for what it reports).
func (w *dbQueryWatcher) fire(ctx context.Context, key string, q checks.DBQuery) (announced, owed bool) {
	message := dbQueryFireMessage(q)
	change := dbQueryChangeLong
	if w.cfg.HasResourceThresholds() {
		message += "; " + w.cfg.ResourceMatchSummary(q)
		change = dbQueryChangeThreshold
	}
	message = w.summaryMessage(q, message)
	check := dbQueryEventCheck(key)
	observeWatchAlarm(ctx, check, state.WatchAlarmSlot{Active: true, Severity: w.severity.Resolved().String()})
	w.emitEvent(Event{Watch: w.name, Kind: eventKindFiring, Severity: w.severity, Check: check, Message: message})
	return w.dispatch(ctx, check, message, w.env(q, change, message), w.notifiers)
}

// recover ends one statement's incident. It reports whether a reload or a stop cut
// it, which leaves the incident to the next live cycle.
func (w *dbQueryWatcher) recover(ctx context.Context, key string, st *dbQueryState, change string) bool {
	if !st.query.Alerted {
		return false
	}
	message := dbQueryRecoverMessage(st.query)
	if change == dbQueryChangeCleared {
		message = fmt.Sprintf("%s (%s) no longer matches the configured thresholds", dbQuerySubject(st.query), dbQueryOrigin(st.query))
	}
	check := dbQueryEventCheck(key)
	observeWatchAlarm(ctx, check, state.WatchAlarmSlot{})
	w.emitEvent(Event{Watch: w.name, Kind: eventKindRecovered, Severity: w.severity, Check: check, Message: message})
	// The notifiers hear the end only of an alert they heard; the hook runs on
	// every recovery, like a check watch's recover hook.
	var heard []notify.Notifier
	if st.query.Announced {
		heard = w.notifiers
	}
	env := w.env(st.query, change, message)
	env[sermoEnvEvent] = eventKindRecovered
	_, owed := w.dispatch(ctx, check, recoveredMessagePrefix+message, env, heard)
	return owed
}

// dispatch runs the watch's hook and these notifiers for one statement. It
// reports whether the notifiers were told live, and whether a reload or a stop
// cut something that is still owed. A watch without either relies on
// event_notify, fed by the firing/recovered events.
func (w *dbQueryWatcher) dispatch(ctx context.Context, check, message string, env map[string]string, notifiers []notify.Notifier) (announced, owed bool) {
	if len(w.hook.Command) == 0 && len(notifiers) == 0 {
		return false, false
	}
	complete := dispatchWatchFire(ctx, watchFireSpec{
		name:        w.name,
		hook:        w.hook,
		runner:      w.runner,
		notifiers:   notifiers,
		inPanic:     w.inPanic,
		dryRun:      w.dryRun,
		emit:        func(e Event) { e.Check = check; w.emitEvent(e) },
		dryRunLabel: watchDryRunMessage(w.hook, notifiers),
		panicLabel:  panicHookNotifySuppressed,
		announced:   func() { announced = true },
		severity:    w.severity,
	}, message, env)
	return announced, !complete
}

// dbQueryEventCheck is a statement's own event_notify incident identity.
func dbQueryEventCheck(key string) string { return dbQueryEventCheckPrefix + key }

func (w *dbQueryWatcher) env(q checks.DBQuery, change, message string) map[string]string {
	env := map[string]string{
		sermoEnvWatch:          w.name,
		sermoEnvCheckType:      checks.CheckTypeDBQueries,
		sermoEnvMessage:        message,
		sermoEnvChange:         change,
		sermoEnvDBEngine:       q.Engine,
		sermoEnvDBQueryID:      strconv.FormatInt(q.ID, envFormatBase),
		sermoEnvDBUser:         q.User,
		sermoEnvDBName:         q.Database,
		sermoEnvDBHost:         q.Host,
		sermoEnvElapsedSeconds: envAgeSeconds(q.Elapsed()),
		sermoEnvQuery:          q.Query,
	}
	if q.CPUReady {
		env[sermoEnvCPU] = strconv.FormatFloat(q.CPU, envFloatFormat, procWatchCPUPrecision, envFloatBits)
		env[sermoEnvCPUThread] = strconv.FormatFloat(q.CPUThread, envFloatFormat, procWatchCPUPrecision, envFloatBits)
	}
	if q.MemoryReady {
		env[sermoEnvMemory] = strconv.FormatInt(q.MemoryBytes, envFormatBase)
	}
	return env
}

func (w *dbQueryWatcher) summaryMessage(q checks.DBQuery, message string) string {
	summary := cfgval.String(w.check[checks.CheckKeySummary])
	if summary == "" {
		return message
	}
	// The typed duration renders humanized, like a process watch's age.
	data := map[string]any{
		checks.DataKeyValue: q.Elapsed(), checks.DataKeyElapsed: q.Elapsed(),
		checks.DataKeyID: q.ID, checks.DataKeyUser: q.User, checks.DataKeyDatabase: q.Database,
		checks.DataKeyHost: q.Host, checks.DataKeyQuery: q.Query,
	}
	for field, value := range q.ResourceValues() {
		data[field] = value
	}
	for _, field := range checks.DBQueryResourceFields() {
		if _, known := data[field]; !known {
			data[field] = "unavailable"
		}
	}
	return checks.ApplySummary(summary, w.check, checks.Result{Check: w.name, Message: message, Data: data}).Message
}

func dbQueryFireMessage(q checks.DBQuery) string {
	text := q.Query
	if q.Truncated {
		text += " …"
	}
	return fmt.Sprintf("%s running %s (%s): %s", dbQuerySubject(q), units.HumanizeDuration(q.Elapsed()), dbQueryOrigin(q), text)
}

func dbQueryRecoverMessage(q checks.DBQuery) string {
	return fmt.Sprintf("%s (%s) is no longer running (last seen at %s)", dbQuerySubject(q), dbQueryOrigin(q), units.HumanizeDuration(q.Elapsed()))
}

func dbQuerySubject(q checks.DBQuery) string {
	return fmt.Sprintf("%s query %d", q.Engine, q.ID)
}

func dbQueryOrigin(q checks.DBQuery) string {
	origin := "user " + q.User
	if q.Database != "" {
		origin += ", db " + q.Database
	}
	if q.Host != "" {
		origin += ", host " + q.Host
	}
	if q.Command != "" || q.State != "" {
		origin += ", " + q.Command
		if q.State != "" {
			origin += "/" + q.State
		}
	}
	return origin
}

// reportAvailability reports the first failed sample and the first good one
// after it, each once, as the watch's availability incident.
func (w *dbQueryWatcher) reportAvailability(ctx context.Context, failure *sampleFailure) {
	if observeOnlyCycle(ctx) {
		return
	}
	observeWatchAlarm(ctx, watchAvailabilityCheck, state.WatchAlarmSlot{Active: failure != nil, Unavailable: failure != nil, Severity: w.severity.Resolved().String()})
	switch {
	case failure != nil && !w.unavailable:
		w.unavailable = true
		w.persistRecord()
		w.emitEvent(Event{Watch: w.name, Kind: eventKindError, Severity: w.severity, Check: watchAvailabilityCheck, Message: checkUnavailablePrefix + failure.message})
	case failure == nil && w.unavailable:
		w.unavailable = false
		w.persistRecord()
		w.emitEvent(Event{Watch: w.name, Kind: eventKindRecovered, Check: watchAvailabilityCheck, Message: "check available: " + w.cfg.Engine})
	}
}

func (w *dbQueryWatcher) publishQueries(sample checks.DBQuerySample, unknownCount int) {
	if w.publish == nil {
		return
	}
	queries := sample.Queries
	longCount, matchedCount, oldest := 0, 0, int64(0)
	if len(queries) > 0 {
		oldest = queries[0].ElapsedSeconds // sorted longest first
	}
	for i := range queries {
		if queries[i].Long {
			longCount++
		}
		if queries[i].Matched {
			matchedCount++
		}
	}
	listed := queries
	if len(listed) > w.cfg.MaxRows {
		// Keep current alerted statements visible even beyond max_rows.
		listed = slices.Clip(queries[:w.cfg.MaxRows])
		for i := w.cfg.MaxRows; i < len(queries); i++ {
			if queries[i].Alerted {
				listed = append(listed, queries[i])
			}
		}
	}
	message := fmt.Sprintf("%s: %d running statement%s, %d over %s", w.cfg.Engine, len(queries),
		pluralSuffix(len(queries), "statement"), longCount, units.HumanizeDuration(w.cfg.MinDuration))
	if w.cfg.HasResourceThresholds() {
		message = fmt.Sprintf("%s: %d running statements, %d matching resource thresholds", w.cfg.Engine, len(queries), matchedCount)
	}
	if unknownCount > 0 {
		message += fmt.Sprintf("; resource readings unavailable for %d statements", unknownCount)
	}
	if !sample.Complete {
		message += "; statement sample incomplete: older statements reached the sampling limit"
	}
	complete := sample.Complete && unknownCount == 0
	result := checks.Result{
		Check:       w.name,
		OK:          matchedCount == 0 && complete,
		Unavailable: matchedCount == 0 && !complete,
		Message:     message,
		Data: map[string]any{
			checks.DataKeyEngine:           w.cfg.Engine,
			checks.DataKeyCount:            len(queries),
			checks.DataKeyLongCount:        longCount,
			checks.DataKeyOldestSeconds:    oldest,
			checks.DataKeyDBQueries:        listed,
			checks.DataKeyComplete:         sample.Complete,
			checks.DataKeyDBQueryIncidents: w.openIncidents(),
		},
	}
	if w.cfg.HasResourceThresholds() {
		result.Data[checks.DataKeyMatchedCount] = matchedCount
	}
	if unknownCount > 0 {
		result.Data[checks.DataKeyUnknownCount] = unknownCount
	}
	if matchedCount > 0 {
		result.Severity = w.severity
	}
	w.publish(w.name, checks.CheckTypeDBQueries, result)
}

func (w *dbQueryWatcher) publishUnavailable(failure sampleFailure) {
	if w.publish == nil {
		return
	}
	result := checks.Result{
		Check: w.name, Unavailable: true, Busy: failure.isBusy, Message: w.cfg.Engine + ": " + failure.message,
		Data: w.heldData(),
	}
	if failure.isBusy {
		// The server answered it cannot take this connection: no listing, but
		// its evidence, so the dashboard says why.
		checks.AddBusyEvidence(result.Data, failure.busy)
	}
	w.publish(w.name, checks.CheckTypeDBQueries, result)
}

// sampleFailure is a failed statement sample, classified once.
type sampleFailure struct {
	message string
	busy    conn.Busy
	isBusy  bool
}

// classifySampleFailure reads a failed sample: a server that answered it is
// saturated or not ready says so with its code ("server busy: Too many
// connections (1040)"); anything else keeps the sampler's own error.
func classifySampleFailure(err error) sampleFailure {
	if busy, ok := conn.AsBusy(err); ok {
		return sampleFailure{message: busy.Message(), busy: busy, isBusy: true}
	}
	return sampleFailure{message: err.Error()}
}

func (w *dbQueryWatcher) publishSkipped(status string) {
	if w.publish == nil {
		return
	}
	w.publish(w.name, checks.CheckTypeDBQueries, checks.Result{
		Check: w.name, OK: true, Skipped: true, Message: w.cfg.Engine + ": service " + status,
		Data: w.heldData(),
	})
}

// heldData has no current listing. Open incidents survive missing samples and
// restarts without making unobserved statements appear live in the API.
func (w *dbQueryWatcher) heldData() map[string]any {
	return map[string]any{checks.DataKeyEngine: w.cfg.Engine, checks.DataKeyDBQueryIncidents: w.openIncidents()}
}

func (w *dbQueryWatcher) openIncidents() []checks.DBQuery {
	var held []checks.DBQuery
	for _, st := range w.state {
		if st.query.Alerted {
			held = append(held, st.query)
		}
	}
	slices.SortFunc(held, func(a, b checks.DBQuery) int { return strings.Compare(a.Identity, b.Identity) })
	return held
}

// autoKill stops at most one eligible statement per cycle through the
// service's operation engine (locks, guards, re-verification, one audit
// event), paced by the watch's own policy — never the service's restart
// budget. Each statement is acted on, or reported as held back, once.
func (w *dbQueryWatcher) autoKill(ctx context.Context, now time.Time, seen map[string]bool) {
	if w.kill == nil {
		return
	}
	var target *dbQueryState
	var key string
	for k, st := range w.state {
		q := &st.query
		// Long already holds min_duration and the check's own filters: the
		// watch never stops a statement it was told to ignore.
		if !seen[k] || st.killTried || !q.Long || !q.Killable() || q.Elapsed() < w.kill.After || !w.kill.Selector.Matches(*q) {
			continue
		}
		if target == nil || q.ElapsedSeconds > target.query.ElapsedSeconds || (q.ElapsedSeconds == target.query.ElapsedSeconds && k < key) {
			target, key = st, k
		}
	}
	if target == nil {
		return
	}
	q := &target.query
	check := dbQueryEventCheck(key)
	label := fmt.Sprintf("%s (%s) %s", rules.ActionKillQuery, w.kill.Mode, dbQuerySubject(*q))
	if w.dryRun {
		target.killTried = true
		w.emitEvent(Event{Watch: w.name, Kind: eventKindDryRun, Check: check, Action: string(rules.ActionKillQuery), Message: "would " + label})
		return
	}
	if w.inPanic != nil && w.inPanic() {
		// Retried once panic mode clears; reported once.
		if !target.killHeld {
			target.killHeld = true
			w.emitEvent(Event{Watch: w.name, Kind: eventKindPanicSuppressed, Check: check, Message: "panic mode: " + label + " suppressed"})
		}
		return
	}
	if allowed, reason := w.policy.Allow(&w.policyState, now); !allowed {
		// Retried once the policy allows it; the hold-back is reported once.
		if reason != "" && !target.killHeld {
			target.killHeld = true
			w.emitEvent(Event{Watch: w.name, Kind: eventKindSuppressed, Check: check, Message: label + " held back: " + reason})
		}
		return
	}
	target.killTried = true
	result := w.killer(ctx, operation.DBQueryTarget{
		Watch: watchLocalName(w.name),
		ID:    q.ID, Identity: q.Identity, Mode: w.kill.Mode,
		Require: &checks.DBQueryKillRequirement{After: w.kill.After, Selector: w.kill.Selector, Filter: w.cfg.Selector},
	})
	// Only a kill that stopped something spends the budget: a statement that
	// ended before the re-verification was never killed.
	if result.Status == operation.ResultOK {
		w.policyState.Record(now, w.policy)
		w.persistRecord()
		w.emitEvent(Event{Watch: w.name, Kind: eventKindKill, Check: check, Severity: w.severity, Message: result.Message})
		return
	}
	w.emitEvent(Event{Watch: w.name, Kind: eventKindKillFailed, Check: check, Message: label + ": " + result.Message})
}

// decayKillBackoff ends the kill budget's backoff, as a watch's, on a cycle with
// no statement open.
func (w *dbQueryWatcher) decayKillBackoff(now time.Time) {
	if w.kill == nil || w.dryRun || w.policyState.CurrentBackoff == 0 || len(w.openIncidents()) > 0 {
		return
	}
	w.policy.RecoverAfterCooldown(&w.policyState, now)
	if w.policyState.CurrentBackoff == 0 {
		w.persistRecord()
	}
}

// loadRecord restores the outage and the kill pacing the previous daemon stored.
// A read that succeeds only after some cycles adds to what they observed.
func (w *dbQueryWatcher) loadRecord() {
	if w.stateStore == nil || w.recordLoaded {
		return
	}
	rec, _, loaded := readRuntimeRecord(w.stateStore, w.name, dbQueryStateSlot, &w.policyState, func(err error) {
		reportPersistenceResult(w.emitEvent, Event{Watch: w.name}, dbQueryStateSlot, "load db_queries state", err)
	})
	w.recordLoaded = loaded
	w.unavailable = w.unavailable || rec.Unavailable
}

func (w *dbQueryWatcher) persistRecord() {
	if w.stateStore == nil {
		return
	}
	if !w.recordLoaded {
		w.recordDirty = true
		return
	}
	rec := state.WatchRuntimeRecord{Unavailable: w.unavailable, Policy: remediationToRecord(&w.policyState)}
	err := w.stateStore.SetWatchRuntimeState(w.name, dbQueryStateSlot, rec)
	w.recordDirty = err != nil
	reportPersistenceResult(w.emitEvent, Event{Watch: w.name}, dbQueryStateSlot, "persist db_queries state", err)
}

// watchLocalName is a service watch's own name ("<service>:<watch>" → "<watch>").
func watchLocalName(name string) string {
	if _, local, ok := strings.Cut(name, serviceWatchNameSeparator); ok {
		return local
	}
	return name
}

func (w *dbQueryWatcher) emitEvent(e Event) { emitSafe(w.emit, e) }

// dbQueryKiller is the service engine's kill_query capability: it resolves the
// named db_queries watch from the service's own configuration (connection and
// credentials never come from the request) and stops the statement after
// re-verifying it. Nil when the service declares no db_queries watch.
func dbQueryKiller(tree map[string]any, kill dbQueryKillFunc) func(context.Context, operation.DBQueryTarget) (string, error) {
	configs := dbQueryConfigs(tree)
	if len(configs) == 0 {
		return nil
	}
	return func(ctx context.Context, target operation.DBQueryTarget) (string, error) {
		cfg, ok := configs[target.Watch]
		if !ok {
			return "", fmt.Errorf("no db_queries watch %q", target.Watch)
		}
		stopped, err := kill(ctx, cfg, target.DBQueryKill)
		if err != nil {
			return "", err
		}
		verb := "cancelled"
		if target.Mode == checks.DBQueryKillModeConnection {
			verb = "closed the connection of"
		}
		return fmt.Sprintf("%s %s after %s (%s): %s", verb, dbQuerySubject(stopped),
			units.HumanizeDuration(stopped.Elapsed()), dbQueryOrigin(stopped), stopped.Query), nil
	}
}

// dbQueryConfigs parses the service's enabled db_queries watches by name.
func dbQueryConfigs(tree map[string]any) map[string]checks.DBQueryConfig {
	section, _ := tree[config.SectionWatches].(map[string]any)
	out := map[string]checks.DBQueryConfig{}
	for name, raw := range section {
		entry, _ := raw.(map[string]any)
		if entry == nil || cfgval.Disabled(entry) {
			continue
		}
		checkEntry, _ := entry[config.WatchKeyCheck].(map[string]any)
		if cfgval.AsString(checkEntry[checks.CheckKeyType]) != checks.CheckTypeDBQueries {
			continue
		}
		if cfg, err := checks.ParseDBQueryConfig(checkEntry); err == nil {
			out[name] = cfg
		}
	}
	return out
}
