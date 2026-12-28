package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/process"
	"sermo/internal/severity"
	"sermo/internal/state"
)

const (
	eventNotifyQueueSize      = 256
	eventNotifyTimeout        = 15 * time.Second
	eventNotifyScanInterval   = time.Minute
	eventNotifyLogInterval    = time.Minute
	eventNotifyErrorInterval  = 24 * time.Hour
	eventNotifyPhaseRecovered = "recovered"
)

// Incident key dimensions and the category of incidents a recovery closes.
const (
	eventNotifyDimensionDaemon  = "daemon"
	eventNotifyDimensionService = "service"
	eventNotifyDimensionWatch   = "watch"
	eventNotifyDimensionApp     = "app"
	eventNotifyCategoryHealth   = "health"
	eventNotifyKeySeparator     = ':'
	eventNotifyKeyFields        = 5
)

// EventNotifyStore owns durable delivery edges independently of the event log.
type EventNotifyStore interface {
	EventNotifyState(incidentKey, notifier string) (state.EventNotifyRecord, bool, error)
	SetEventNotifyState(record state.EventNotifyRecord) error
	DueEventNotifyStates(notifier string, before time.Time) ([]state.EventNotifyRecord, error)
	ActiveEventNotifyIncidents() ([]string, error)
	DeleteEventNotifyIncident(incidentKey string) error
}

// eventNotification keeps delivery metadata out of the operator-visible event.
// The epoch is captured when queued and retained through retries and receipts.
type eventNotification struct {
	Event
	alarmEpoch    string
	quietRecovery bool
}

type receiptLookup struct {
	target, incident string
}

// EventNotifier routes daemon alarm events to named notifiers. Its queue keeps
// external transport latency out of monitoring cycles. The state store ensures
// a daemon restart does not turn an ongoing incident into a new alert.
type EventNotifier struct {
	WatchAlarms *WatchAlarms
	// NotifyMutes withholds the events of a service or watch an operator
	// muted, as panic mode withholds every event, and everything from a
	// notifier the operator muted. Optional.
	NotifyMutes NotifyMuteStore
	host        string
	logger      *slog.Logger
	inPanic     func() bool
	store       EventNotifyStore
	now         func() time.Time
	queue       chan eventNotification
	mu          sync.RWMutex
	targets     []notify.Notifier
	policy      config.EventNotification
	// deliveryMu guards the delivery state below across config generations. A
	// send releases it, so a notifier that does not answer cannot hold a reload.
	deliveryMu sync.Mutex
	// memory overlays records not yet durable; a failed write must never undo
	// a successful external delivery. Without a store it holds all records.
	memory         map[string]state.EventNotifyRecord
	persistRetryAt time.Time
	persistFailed  bool
	queueDropped   atomic.Uint64
	queueLogAt     atomic.Int64
	// sleep paces delivery retries; nil uses a real, cancellable timer.
	sleep         func(time.Duration)
	bursts        map[string]*eventNotifyBurst
	scope         *eventNotifyScope
	unread        map[receiptLookup]eventNotification
	readLogAt     time.Time
	capacityLogAt time.Time
}

// eventNotifyRetryDelays are the pauses before each retry of a delivery that
// failed for a reason that may pass (a lookup timeout, a 5xx, a rate limit):
// the queue runs outside the monitoring cycles, so waiting costs no check.
var eventNotifyRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second}

// NewEventNotifier creates a bounded, asynchronous route for daemon alarms.
func NewEventNotifier(host string, logger *slog.Logger, inPanic func() bool, store EventNotifyStore) *EventNotifier {
	return &EventNotifier{
		host: host, logger: logger, inPanic: inPanic, store: store,
		now: time.Now, queue: make(chan eventNotification, eventNotifyQueueSize),
		memory: make(map[string]state.EventNotifyRecord),
		bursts: make(map[string]*eventNotifyBurst),
		unread: make(map[receiptLookup]eventNotification),
	}
}

// Update replaces the validated global selection on a successful config reload.
func (n *EventNotifier) Update(policy config.EventNotification, configured map[string]notify.Notifier) {
	if n == nil {
		return
	}
	targets := make([]notify.Notifier, 0, len(policy.Targets))
	for _, name := range policy.Targets {
		if target := configured[name]; target != nil {
			targets = append(targets, target)
		}
	}
	n.mu.Lock()
	n.targets = targets
	n.policy = policy
	n.mu.Unlock()
}

// Emit is nonblocking and must be wired into the daemon's shared event emitter.
func (n *EventNotifier) Emit(e Event) {
	if n == nil || !eventNeedsNotification(e) {
		return
	}
	epoch, allowed := n.WatchAlarms.notificationEpoch(e.Watch)
	if !allowed {
		return
	}
	n.mu.RLock()
	enabled := len(n.targets) > 0
	n.mu.RUnlock()
	if !enabled {
		return
	}
	select {
	case n.queue <- eventNotification{Event: e, alarmEpoch: epoch}:
	default:
		n.queueDropped.Add(1)
		nowNano := time.Now().UnixNano()
		lastNano := n.queueLogAt.Load()
		if nowNano-lastNano >= int64(eventNotifyLogInterval) && n.queueLogAt.CompareAndSwap(lastNano, nowNano) {
			n.logger.Error("event notification queue full", "dropped", n.queueDropped.Swap(0))
		}
	}
}

// Run delivers queued alerts and scans due reminders without blocking workers.
func (n *EventNotifier) Run(ctx context.Context) {
	if n == nil {
		return
	}
	ticker := time.NewTicker(eventNotifyScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-n.queue:
			n.deliver(ctx, e)
		case <-ticker.C:
			n.remind(ctx)
		}
	}
}

// Retain forgets open incidents that no target of the running generation can
// emit again: a removed or renamed service, check, rule, watch or app never
// sends the recovery that would close them, so with repeat_interval they would
// be reminded forever. It runs when a generation starts, before its workers,
// and also removes pending in-memory delivery records. An incident a watch or
// app watch no longer holds open gets the recovery it never delivered.
func (n *EventNotifier) Retain(scope eventNotifyScope) {
	if n == nil {
		return
	}
	n.deliveryMu.Lock()
	defer n.deliveryMu.Unlock()
	n.scope = &scope
	targets, _ := n.deliveryConfig()
	enabled := make(map[string]bool, len(targets))
	for _, target := range targets {
		enabled[target.Name()] = true
	}
	for lookup, e := range n.unread {
		if !enabled[lookup.target] || n.orphaned(e.Event) {
			delete(n.unread, lookup)
		}
	}
	for name := range n.bursts {
		if !enabled[name] {
			delete(n.bursts, name)
		}
	}
	active := map[string]bool{}
	for _, burst := range n.bursts {
		for key := range burst.pending {
			switch {
			case !burst.pending[key].opens():
			case !scope.live(key):
				delete(burst.pending, key)
			default:
				active[key] = true
			}
		}
	}
	for key, rec := range n.memory {
		switch {
		case !rec.Active:
		case !scope.live(rec.IncidentKey):
			delete(n.memory, key)
		default:
			active[rec.IncidentKey] = true
		}
	}
	for _, key := range n.retainStored(scope) {
		active[key] = true
	}
	// A watch or app whose recovery was lost (a stop with it still queued, a
	// failed send, a full queue, a notifier removed while the incident was
	// open) has closed its episode and never sends it again: the incident would
	// be reminded while healthy and swallow the next failure of the same grade.
	for key := range active {
		if incident, ok := scope.watchIncidents[key]; ok && !incident.open {
			n.Emit(incident.recovery)
		}
	}
}

// orphaned reports whether e opens an incident the running generation has no
// target to close. Callers hold deliveryMu.
func (n *EventNotifier) orphaned(e Event) bool {
	key, active, _ := eventNotifyIdentity(e)
	return n.scope != nil && active && !e.Notice && !n.scope.live(key)
}

// retainStored drops the stored open incidents scope cannot close and returns
// the ones it keeps. Callers hold deliveryMu.
func (n *EventNotifier) retainStored(scope eventNotifyScope) []string {
	if n.store == nil {
		return nil
	}
	keys, err := n.store.ActiveEventNotifyIncidents()
	if err != nil {
		n.logger.Error("list open event notifications", "error", err)
		return nil
	}
	live := keys[:0]
	for _, key := range keys {
		if scope.live(key) {
			live = append(live, key)
			continue
		}
		if err := n.store.DeleteEventNotifyIncident(key); err != nil {
			n.logger.Error("drop orphaned event notification", "incident", key, "error", err)
		}
	}
	return live
}

// eventNotifyScope is what the running generation can still emit events for.
type eventNotifyScope struct {
	services map[string]eventNotifyServiceScope
	watches  map[string]func() bool
	// metricChecks lists, per multi-metric watch, the incident checks its
	// metrics can close.
	metricChecks map[string]map[string]bool
	apps         map[string]bool
	// watchIncidents maps the incident keys of the watches and app watches
	// that run the shared check lifecycle to what their restored runtime state
	// says of them.
	watchIncidents map[string]watchIncident
}

// watchIncident is one firing or availability incident of a watch: whether
// the watch still holds it open, and the recovery that closes it if not.
type watchIncident struct {
	open     bool
	recovery Event
}

// reconciledRecoveryMessage explains a recovery sent when a generation starts.
const reconciledRecoveryMessage = "no longer failing; its recovery notification was not delivered when it happened"

type eventNotifyServiceScope struct {
	paused func() bool
	rules  map[string]bool
	checks map[string]bool
}

func eventNotifyScopeOf(workers []*Worker, watches []*Watch) eventNotifyScope {
	scope := eventNotifyScope{
		services:       make(map[string]eventNotifyServiceScope, len(workers)),
		watches:        make(map[string]func() bool, len(watches)),
		metricChecks:   map[string]map[string]bool{},
		apps:           map[string]bool{},
		watchIncidents: map[string]watchIncident{},
	}
	for _, w := range workers {
		if w == nil {
			continue
		}
		svc := eventNotifyServiceScope{rules: make(map[string]bool, len(w.Rules)), checks: w.checkNames, paused: w.IsPaused}
		for i := range w.Rules {
			svc.rules[w.Rules[i].Name] = true
		}
		scope.services[w.Service] = svc
	}
	for _, w := range watches {
		switch {
		case w == nil:
		case w.App != "":
			// Watch.emit records an app watch's events on the app dimension.
			scope.apps[w.App] = true
		default:
			scope.watches[w.Name] = w.IsPaused
			scope.addMetricChecks(w)
		}
		// A file watch feeds its scan through the shared lifecycle; the other
		// stateful scanners keep their incidents in their own state.
		if w != nil && (w.Cycle == nil || w.CheckType == checks.CheckTypeFile) {
			scope.addWatchIncidents(w)
		}
	}
	return scope
}

// addWatchIncidents records whether w holds its firing and availability
// incidents open. It loads the runtime record the first cycle would load, so
// it runs before the generation's scheduler.
func (s eventNotifyScope) addWatchIncidents(w *Watch) {
	w.loadRuntimeState()
	// A record that could not be read may hold either incident open.
	unread := w.StateStore != nil && !w.stateLoaded
	subject := Event{Watch: w.Name, slot: w.StateSlot}
	if w.App != "" {
		subject = Event{App: w.App, slot: w.StateSlot}
	}
	for check, open := range map[string]bool{"": w.firing, watchAvailabilityCheck: w.unavailable} {
		recovery := subject
		recovery.Kind, recovery.Check, recovery.Message = eventKindRecovered, check, reconciledRecoveryMessage
		key, _, _ := eventNotifyIdentity(recovery)
		incident := s.watchIncidents[key]
		s.watchIncidents[key] = watchIncident{open: incident.open || open || unread, recovery: recovery}
	}
}

func (s eventNotifyScope) addMetricChecks(w *Watch) {
	if w.StateSlot == "" {
		return
	}
	if s.metricChecks[w.Name] == nil {
		s.metricChecks[w.Name] = map[string]bool{}
	}
	s.metricChecks[w.Name][eventNotifyCheck(Event{slot: w.StateSlot})] = true
	s.metricChecks[w.Name][eventNotifyCheck(Event{slot: w.StateSlot, Check: watchAvailabilityCheck})] = true
}

// live reports whether an open incident still belongs to a running target. A
// service incident is opened only by a check or a rule of that service, so a
// key naming neither (a pre-notice lock-reclaim alert) cannot be closed either.
// A key it cannot parse is kept rather than guessed at.
func (s eventNotifyScope) live(key string) bool {
	parts, ok := parseEventNotifyKey(key)
	if !ok {
		return true
	}
	dimension, name, rule, check := parts[0], parts[1], parts[2], parts[3]
	switch dimension {
	case eventNotifyDimensionService:
		svc, ok := s.services[name]
		return ok && ((rule != "" && svc.rules[rule]) || (check != "" && svc.checks[check]))
	case eventNotifyDimensionWatch:
		// A removed metric, or a key from before each metric had its own
		// incident, names nothing that could send the recovery.
		metrics := s.metricChecks[name]
		_, exists := s.watches[name]
		return exists && (metrics == nil || metrics[check])
	case eventNotifyDimensionApp:
		return s.apps[name]
	default:
		return true
	}
}

func formatEventNotifyKey(dimension, name, rule, check, category string) string {
	return fmt.Sprintf("%q:%q:%q:%q:%q", dimension, name, rule, check, category)
}

// recordedEvent is the event rec was written for, as far as its receipt tells:
// the target, the rule and the kind.
func recordedEvent(rec state.EventNotifyRecord) Event {
	kind, _, _ := strings.Cut(rec.Phase, ":")
	e := Event{Kind: kind}
	parts, ok := parseEventNotifyKey(rec.IncidentKey)
	if !ok {
		return e
	}
	e.Rule = parts[2]
	switch parts[0] {
	case eventNotifyDimensionService:
		e.Service = parts[1]
	case eventNotifyDimensionWatch:
		e.Watch = parts[1]
	case eventNotifyDimensionApp:
		e.App = parts[1]
	}
	return e
}

// parseEventNotifyKey splits a key built by formatEventNotifyKey.
func parseEventNotifyKey(key string) ([]string, bool) {
	parts := make([]string, 0, eventNotifyKeyFields)
	for rest := key; ; {
		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return nil, false
		}
		part, err := strconv.Unquote(quoted)
		if err != nil {
			return nil, false
		}
		parts = append(parts, part)
		rest = rest[len(quoted):]
		if rest == "" {
			break
		}
		if rest[0] != eventNotifyKeySeparator {
			return nil, false
		}
		rest = rest[1:]
	}
	return parts, len(parts) == eventNotifyKeyFields
}

func (n *EventNotifier) deliveryConfig() ([]notify.Notifier, time.Duration) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return append([]notify.Notifier(nil), n.targets...), n.policy.RepeatInterval
}

func (n *EventNotifier) deliver(ctx context.Context, e eventNotification) {
	n.deliveryMu.Lock()
	defer n.deliveryMu.Unlock()
	if !n.WatchAlarms.allowsNotification(e.Watch, e.alarmEpoch) {
		return
	}
	// A muted target is withheld exactly as panic mode withholds everything,
	// and a muted notifier hears nothing: an opening is never recorded for it,
	// and a recovery closes quietly.
	withheld := (n.inPanic != nil && n.inPanic()) || n.muted(e.Event)
	targets, interval := n.deliveryConfig()
	// A recovery still goes to every notifier that holds the incident.
	if e.Kind != eventKindRecovered && slices.ContainsFunc(targets, func(t notify.Notifier) bool {
		return t.Type() == notify.TypeWall && notify.Accepts(t, e.level()) && !n.notifierMuted(t)
	}) {
		targets = notify.PreferWall(targets)
	}
	scope := n.scope
	for _, target := range targets {
		// A reload during the previous send may have removed what e tells of.
		if n.scope != scope && n.orphaned(e.Event) {
			return
		}
		held := withheld || n.notifierMuted(target)
		if held && e.Kind != eventKindRecovered {
			continue
		}
		n.deliverTarget(ctx, e, target, interval, held)
	}
}

func (n *EventNotifier) deliverTarget(ctx context.Context, e eventNotification, target notify.Notifier, interval time.Duration, withheld bool) {
	level := e.level()
	if e.Notice {
		if notify.Accepts(target, level) {
			n.dispatch(ctx, target, e, n.message(e.Event, level), level == severity.Critical)
		}
		return
	}
	key, active, phase := eventNotifyIdentity(e.Event)
	if !n.canRemember(key, target.Name()) {
		return
	}
	now := n.now()
	lookup := receiptLookup{target.Name(), key}
	rec, found, err := n.load(key, target.Name())
	if err != nil {
		// A one-shot edge may never be emitted again. Keep the latest edge
		// until we can decide whether this target has already heard it.
		_, known := n.unread[lookup]
		if known || len(n.unread) < eventNotifyQueueSize {
			e.quietRecovery = withheld
			n.unread[lookup] = e
		}
		if n.readLogAt.IsZero() || now.Sub(n.readLogAt) >= eventNotifyLogInterval {
			n.readLogAt = now
			n.logger.Error("load event notification state", "notifier", target.Name(), "error", err, "deferred", len(n.unread))
		}
		return
	}
	delete(n.unread, lookup)
	n.reconcilePending(target.Name(), key, e.Event, rec, found)
	if withheld {
		n.closeUnannounced(target.Name(), rec, found)
		return
	}
	sent, ok := n.deliverTo(ctx, target, e, deliveryEdge{active: active, phase: phase, level: level, rec: rec, found: found, now: now, interval: interval})
	if ok {
		rec = eventNotifyRecord(e, target.Name(), sent)
		rec.LastSentAt = now
		n.save(rec)
	}
}

func (n *EventNotifier) retryReads(ctx context.Context, targets []notify.Notifier, interval time.Duration) {
	for lookup, e := range n.unread {
		if !n.WatchAlarms.allowsNotification(e.Watch, e.alarmEpoch) {
			delete(n.unread, lookup)
			continue
		}
		withheld := e.quietRecovery || n.muted(e.Event)
		if withheld && e.Kind != eventKindRecovered {
			delete(n.unread, lookup)
			continue
		}
		for _, target := range targets {
			if target.Name() == lookup.target {
				n.deliverTarget(ctx, e, target, interval, withheld)
				break
			}
		}
	}
}

// closeUnannounced ends a delivered incident on a recovery panic mode withholds.
// Panic suppresses the message, not the edge: an incident left open would be
// reminded while healthy and hide its next failure as the same incident.
func (n *EventNotifier) closeUnannounced(target string, rec state.EventNotifyRecord, found bool) {
	if !found || !rec.Active {
		return
	}
	if b := n.bursts[target]; b != nil {
		delete(b.pending, rec.IncidentKey)
	}
	rec.Active, rec.Phase = false, eventNotifyPhaseRecovered
	n.save(rec)
}

// deliveryEdge is one event's incident edge at one notifier.
type deliveryEdge struct {
	active   bool
	phase    string
	level    severity.Level
	rec      state.EventNotifyRecord
	found    bool
	now      time.Time
	interval time.Duration
}

// deliverTo sends e to target when its incident edge calls for it and
// returns the message sent, whose severity the record keeps.
//
// A recovery reaches exactly the notifiers told of the incident, at the
// gravest level each one heard (its record's severity): it never passes the
// min_severity filter on its own grade. Any other event is filtered first — a notifier below its minimum gets
// no record, so it can never receive an orphan reminder or recovery — and
// then delivered on a new incident, an escalation, or a reminder; a lower
// grade inside an open incident is held.
func (n *EventNotifier) deliverTo(ctx context.Context, target notify.Notifier, e eventNotification, edge deliveryEdge) (notify.Message, bool) {
	if e.Kind == eventKindRecovered {
		if !edge.found || !edge.rec.Active {
			return notify.Message{}, false
		}
		msg := n.message(e.Event, severity.Level(edge.rec.Severity))
		return msg, n.dispatch(ctx, target, e, msg, false)
	}
	if !notify.Accepts(target, edge.level) || (edge.rec.AlarmEpoch == e.alarmEpoch && !shouldDeliverEvent(edge)) {
		return notify.Message{}, false
	}
	held := edge.level
	if edge.active && edge.found && edge.rec.Active {
		held = severity.Max(severity.Level(edge.rec.Severity), edge.level)
	}
	msg := n.message(e.Event, edge.level)
	priority := edge.level == severity.Critical || (edge.found && edge.level.Rank() > severity.Level(edge.rec.Severity).Resolved().Rank())
	if !n.dispatch(ctx, target, e, msg, priority) {
		return notify.Message{}, false
	}
	msg.Severity = held
	return msg, true
}

// send delivers msg, which tells of records, with deliveryMu released. Callers
// hold it, and must read again whatever a reload may have dropped meanwhile.
func (n *EventNotifier) send(ctx context.Context, target notify.Notifier, msg notify.Message, records ...state.EventNotifyRecord) bool {
	err := n.sendUnlocked(ctx, target, msg, records)
	if errors.Is(err, errWatchAlarmSilenced) {
		return false
	}
	if b := n.bursts[target.Name()]; b != nil {
		b.unreachable = notify.IsTemporary(err)
	}
	if err != nil {
		n.logger.Error("event notification failed", "notifier", target.Name(),
			"subject", msg.Subject, "error", err)
	}
	return err == nil || errors.Is(err, notify.ErrPartialDelivery)
}

func (n *EventNotifier) sendUnlocked(ctx context.Context, target notify.Notifier, msg notify.Message, records []state.EventNotifyRecord) error {
	attempt := n.sendWithRetry
	if n.burst(target.Name()).unreachable {
		attempt = sendEventNotification
	}
	n.deliveryMu.Unlock()
	defer n.deliveryMu.Lock()
	return attempt(ctx, target, msg, func() bool {
		n.deliveryMu.Lock()
		defer n.deliveryMu.Unlock()
		return !slices.ContainsFunc(records, func(rec state.EventNotifyRecord) bool { return !n.allowsAlarmRecord(rec) })
	})
}

func (n *EventNotifier) remind(ctx context.Context) {
	n.deliveryMu.Lock()
	defer n.deliveryMu.Unlock()
	n.retryPersistence()
	if n.inPanic != nil && n.inPanic() {
		return
	}
	targets, interval := n.deliveryConfig()
	scope := n.scope
	// A muted notifier's deferred edges, summaries and reminders wait for the
	// mute to end.
	targets = n.unmutedTargets(targets)
	n.retryReads(ctx, targets, interval)
	n.flushSummaries(ctx, targets)
	if interval <= 0 {
		return
	}
	now := n.now()
	for _, target := range targets {
		due, err := n.due(target.Name(), now.Add(-interval))
		if err != nil {
			n.logger.Error("load due event notifications", "notifier", target.Name(), "error", err)
			continue
		}
		for _, rec := range due {
			// A reload during a send may have dropped what targets and due still
			// name; the next scan reads them again.
			if n.scope != scope {
				return
			}
			if !n.allowsAlarmRecord(rec) || n.recordMuted(rec) {
				continue
			}
			if !n.canRemember(rec.IncidentKey, target.Name()) {
				break
			}
			level := severity.Level(rec.Severity).Resolved()
			rec.LastSentAt = now
			if !notify.Accepts(target, level) {
				// A reload raised this notifier's minimum above the incident:
				// keep the record quiet rather than remind it every scan.
				n.save(rec)
				continue
			}
			msg := notify.Message{Subject: rec.Subject + " (continues)", Body: rec.Body, Fields: eventNotifyFields(recordedEvent(rec), level), Severity: level}
			if !n.dispatchReminder(ctx, target, rec, msg) {
				continue
			}
			n.save(rec)
		}
	}
}

// sendWithRetry delivers msg, retrying a failure that may pass. A notifier
// that rejected the message (a wrong webhook, a bad token) is not retried.
func (n *EventNotifier) sendWithRetry(ctx context.Context, target notify.Notifier, msg notify.Message, allowed func() bool) error {
	err := sendEventNotification(ctx, target, msg, allowed)
	for _, delay := range eventNotifyRetryDelays {
		if !notify.IsTemporary(err) {
			return err
		}
		if process.Wait(ctx, n.sleep, delay) != nil {
			return err
		}
		err = sendEventNotification(ctx, target, msg, allowed)
	}
	return err
}

func sendEventNotification(ctx context.Context, target notify.Notifier, msg notify.Message, allowed func() bool) error {
	if allowed != nil && !allowed() {
		return errWatchAlarmSilenced
	}
	sendCtx, cancel := context.WithTimeout(ctx, eventNotifyTimeout)
	defer cancel()
	if err := target.Send(sendCtx, msg); err != nil {
		return fmt.Errorf("send event notification: %w", err)
	}
	return nil
}

// normalizeLegacyNotifyRecord reads a delivery record an older binary wrote
// with the same phase vocabulary as newly observed incidents.
func normalizeLegacyNotifyRecord(rec state.EventNotifyRecord) state.EventNotifyRecord {
	if rec.Phase == legacyEventKindWarning && rec.Severity == "" {
		rec.Phase, rec.Severity = eventKindFiring, severity.Warning.String()
	}
	if strings.HasPrefix(rec.Phase, eventKindError+":") {
		rec.Phase = preflightCause(rec.Phase)
	}
	return rec
}

func eventNotifySubject(e Event) (string, string) {
	dimension, name := eventNotifyDimensionDaemon, ""
	switch {
	case e.Service != "":
		dimension, name = eventNotifyDimensionService, e.Service
	case e.Watch != "":
		dimension, name = eventNotifyDimensionWatch, e.Watch
	case e.App != "":
		dimension, name = eventNotifyDimensionApp, e.App
	}
	return dimension, name
}

// eventNotifyIdentity groups all PID-level process-policy events under their
// watch, while independent service checks and rules retain separate episodes.
func eventNotifyIdentity(e Event) (key string, active bool, phase string) {
	dimension, name := eventNotifySubject(e)
	category := eventNotifyCategoryHealth
	phase = e.Kind
	switch e.Kind {
	case eventKindRecovered:
		phase = eventNotifyPhaseRecovered
	case eventKindDryRun, eventKindSuppressed, eventKindAction:
		phase = eventKindFiring
	case eventKindError, eventKindHookFail, eventKindExpandFailed, eventKindKillFailed, eventKindMakeStepFailed, eventKindRemountFailed, eventKindOutputDrainFailed:
		// A rule's failed preflight stays open until that rule recovers.
		// Keep one receipt while a different refusal can still reach the operator.
		if e.Kind == eventKindError && e.Rule != "" && e.Status == string(operation.ResultPreflightFailed) {
			phase = eventKindError + ":" + preflightCause(e.Message)
			break
		}
		// An error with a recovery edge of its own stays a health incident, so
		// the recovery that follows closes it: an advisory incident's error, and
		// an unavailable check's at every grade.
		if e.advisoryError() || e.Check == watchAvailabilityCheck {
			break
		}
		category = e.Kind
		if e.Action != "" {
			category += ":" + e.Action
		}
	}
	active = category == eventNotifyCategoryHealth && phase != eventNotifyPhaseRecovered
	return formatEventNotifyKey(dimension, name, e.Rule, eventNotifyCheck(e), category), active, phase
}

// eventNotifyCheck is the check field of an event's incident key: the metric of
// a multi-metric watch scopes its check, so one metric's recovery cannot close
// another's episode.
func eventNotifyCheck(e Event) string {
	if e.slot == "" {
		return e.Check
	}
	if e.Check == "" {
		return e.slot
	}
	return e.slot + string(eventNotifyKeySeparator) + e.Check
}

// shouldDeliverEvent decides whether a non-recovery event opens, escalates or
// reminds its incident at one notifier. An operational error is paced (once per
// interval, sooner when it grows graver); a health incident delivers when it
// opens, when its grade rises above what the notifier last heard, or when the
// same grade arrives in another phase (a rule's alert, then its remediation
// outcome), and holds a lower grade silently.
func shouldDeliverEvent(edge deliveryEdge) bool {
	rec := edge.rec
	if !edge.found {
		return true
	}
	held := severity.Level(rec.Severity).Resolved()
	if !edge.active {
		interval := edge.interval
		if interval <= 0 {
			interval = eventNotifyErrorInterval
		}
		return edge.level.Rank() > held.Rank() || edge.now.Sub(rec.LastSentAt) >= interval
	}
	switch {
	case !rec.Active, edge.level.Rank() > held.Rank():
		return true
	case edge.level.Rank() < held.Rank():
		return false
	case rec.Phase != edge.phase:
		return true
	}
	return edge.interval > 0 && edge.now.Sub(rec.LastSentAt) >= edge.interval
}

func (n *EventNotifier) message(e Event, level severity.Level) notify.Message {
	level = level.Resolved()
	var subject strings.Builder
	subject.WriteString(subjectPrefix(level) + " " + n.host)
	for _, part := range []string{e.Service, e.Watch, e.App} {
		if part != "" {
			subject.WriteString(" " + part)
			break
		}
	}
	subject.WriteString(": " + e.Kind)
	var details []string
	for _, field := range [][2]string{{"check", e.Check}, {"rule", e.Rule}, {"action", e.Action}, {"status", e.Status}, {"message", e.Message}, {"output", e.Output}} {
		if field[1] != "" {
			details = append(details, field[0]+": "+field[1])
		}
	}
	return notify.Message{Subject: subject.String(), Body: strings.Join(details, "\n"), Fields: eventNotifyFields(e, level), Severity: level}
}

// eventNotifyFields are the structured fields of a message about e: templates
// read them, and the dashboard link is built from them.
func eventNotifyFields(e Event, level severity.Level) map[string]string {
	fields := map[string]string{sermoEnvSeverity: level.String(), sermoEnvEvent: e.Kind}
	for field, value := range map[string]string{sermoEnvService: e.Service, sermoEnvWatch: e.Watch, sermoEnvApp: e.App, sermoEnvRule: e.Rule} {
		if value != "" {
			fields[field] = value
		}
	}
	return fields
}

func eventNeedsNotification(e Event) bool {
	switch e.Kind {
	case eventKindFiring, eventKindRecovered, eventKindAlert,
		eventKindError, eventKindHookFail, eventKindExpandFailed,
		eventKindKillFailed, eventKindMakeStepFailed, eventKindRemountFailed, eventKindOutputDrainFailed:
		return true
	case eventKindDryRun, eventKindSuppressed, eventKindAction:
		// A service check claimed by a remediation rule has no standalone firing
		// event, so the rule outcome is its alarm, including in dry-run mode.
		return e.Service != "" && e.Rule != "" && e.Action != ""
	default:
		return false
	}
}
