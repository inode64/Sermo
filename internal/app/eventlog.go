package app

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"sermo/internal/logfile"
	"sermo/internal/severity"
	"sermo/internal/state"
)

// LoggedEvent is an Event with the time it was recorded.
type LoggedEvent struct {
	ID   int64
	Time time.Time
	Event
}

// EventStore persists the operator-visible event/activity feed so sermod can
// repopulate the web UI after a daemon restart.
type EventStore interface {
	RecordEvent(record state.EventRecord) (int64, error)
	RecentEventsBefore(beforeID int64, limit int) ([]state.EventRecord, error)
	// RecentEventsForColumn returns one target's events, filtered on the
	// event_log column naming that dimension (state.EventColumnService and
	// friends).
	RecentEventsForColumn(column, name string, limit int) ([]state.EventRecord, error)
	// LatestOperationOutcomes returns each service's newest outcome of one of
	// actions, or only the named service's.
	LatestOperationOutcomes(service string, actions []string) ([]state.EventRecord, error)
	PruneEvents(ctx context.Context, before time.Time) (int64, error)
}

// EventLog keeps the most recent events in a bounded ring buffer so the web UI
// can show a global feed and a per-service feed quickly. When an EventStore is
// attached, the ring is hydrated from persistent state at startup and every new
// event is appended to the store. It is safe for concurrent use; workers and
// watches add, the web reads.
type EventLog struct {
	mu           sync.Mutex
	now          func() time.Time
	store        EventStore
	file         *logfile.Writer
	onStoreError func(error)
	buf          []LoggedEvent
	size         int
	next         int // write index
	count        int
	lastByWatch  map[string]LoggedEvent
	lastByApp    map[string]LoggedEvent
	localID      int64
}

// NewEventLog returns a log retaining the last size events (min 1).
func NewEventLog(size int) *EventLog {
	if size < 1 {
		size = 1
	}
	return &EventLog{
		now:         time.Now,
		size:        size,
		buf:         make([]LoggedEvent, size),
		lastByWatch: map[string]LoggedEvent{},
		lastByApp:   map[string]LoggedEvent{},
	}
}

// SetEventFile attaches an append-only JSONL export for every recorded event.
func (l *EventLog) SetEventFile(w *logfile.Writer) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.file = w
	l.mu.Unlock()
}

// NewPersistentEventLog returns an EventLog backed by store. It loads the last
// retained events into the in-memory ring; if that hydration fails, the returned
// log is still usable and remains attached for future writes.
func NewPersistentEventLog(size int, store EventStore, onStoreError func(error)) (*EventLog, error) {
	l := NewEventLog(size)
	l.store = store
	l.onStoreError = onStoreError
	if store == nil {
		return l, nil
	}
	if err := l.loadRecentFromStore(); err != nil {
		return l, err
	}
	return l, nil
}

// Add records an event with the current time, evicting the oldest when full.
func (l *EventLog) Add(e Event) {
	if l == nil {
		return
	}
	now := clockOrNow(l.now)
	logged := LoggedEvent{Time: now(), Event: e}
	if l.store != nil {
		id, err := l.store.RecordEvent(eventRecordFromLogged(logged))
		if err != nil {
			l.reportStoreError(err)
		} else {
			logged.ID = id
		}
	}
	l.mu.Lock()
	if logged.ID <= 0 {
		l.localID++
		logged.ID = l.localID
	} else if logged.ID > l.localID {
		l.localID = logged.ID
	}
	l.addLocked(logged)
	l.mu.Unlock()
	l.exportEvent(logged)
}

func (l *EventLog) exportEvent(e LoggedEvent) {
	l.mu.Lock()
	w := l.file
	l.mu.Unlock()
	if w == nil {
		return
	}
	rec := eventRecordFromLogged(e)
	_ = w.Write(map[string]any{
		eventFieldTime:     rec.At.UTC().Format(time.RFC3339),
		eventFieldService:  rec.Service,
		eventFieldWatch:    rec.Watch,
		eventFieldApp:      rec.App,
		eventFieldKind:     rec.Kind,
		eventFieldRule:     rec.Rule,
		eventFieldAction:   rec.Action,
		eventFieldStatus:   rec.Status,
		eventFieldMessage:  rec.Message,
		eventFieldOutput:   rec.Output,
		eventFieldSeverity: rec.Severity,
	})
}

// Recent returns up to limit events, newest first. A non-empty service filters to
// that service's events (Event.Service); "" returns everything (including
// host-watch events). limit <= 0 returns as many events as the ring retains.
//
// Both reads go to the store first, exactly as Page does. The ring is not
// authoritative: sermoctl runs a service operation in its own process and
// records the event straight to the store, so a ring-only read omitted every
// operator action until a daemon restart rehydrated the ring — while the paged
// feed, which is store-backed, showed it all along.
func (l *EventLog) Recent(service string, limit int) []LoggedEvent {
	if l == nil {
		return nil
	}
	if service != "" {
		return l.recentForTarget(state.EventColumnService, service, limit,
			func(e LoggedEvent) bool { return e.Service == service })
	}
	if l.store != nil {
		if limit <= 0 {
			// Keep "all retained events" bounded like the ring it replaces,
			// instead of loading the whole persisted table.
			limit = l.size
		}
		records, err := l.store.RecentEventsBefore(0, limit)
		if err == nil {
			return loggedEventsFromRecords(records)
		}
		l.reportStoreError(err)
	}
	return l.recentFiltered(func(LoggedEvent) bool { return true }, limit)
}

// LatestOperationOutcomes returns each service's newest outcome of one of
// actions, keyed by service; a non-empty service limits it to that one. Like
// Recent it reads the store first, so an operation sermoctl ran in its own
// process counts; without a store, or when the query fails, it falls back to
// the ring.
func (l *EventLog) LatestOperationOutcomes(service string, actions []string) map[string]LoggedEvent {
	if l == nil {
		return nil
	}
	out := map[string]LoggedEvent{}
	if l.store != nil {
		records, err := l.store.LatestOperationOutcomes(service, actions)
		if err == nil {
			for _, rec := range records {
				out[rec.Service] = loggedEventFromRecord(rec)
			}
			return out
		}
		l.reportStoreError(err)
	}
	isOutcome := func(e LoggedEvent) bool {
		return (service == "" || e.Service == service) && eventRecordFromLogged(e).IsOutcomeOf(actions)
	}
	for _, e := range l.recentFiltered(isOutcome, 0) {
		if _, newer := out[e.Service]; !newer {
			out[e.Service] = e
		}
	}
	return out
}

// recentForTarget reads one target's events from the store, falling back to the
// ring when there is no store or the query fails. The fallback keeps the view
// working for stores that are absent (tests) or momentarily unreadable, at the
// cost of the completeness the store provides.
// The store is set once at construction and never replaced, so it is read
// without the mutex here exactly as Page does.
func (l *EventLog) recentForTarget(column, name string, limit int, match func(LoggedEvent) bool) []LoggedEvent {
	if limit <= 0 {
		// Bounded like the ring it replaces, as Recent("") is, instead of
		// loading the target's whole persisted history.
		limit = l.size
	}
	if l.store == nil {
		return l.recentFiltered(match, limit)
	}
	records, err := l.store.RecentEventsForColumn(column, name, limit)
	if err != nil {
		l.reportStoreError(err)
		return l.recentFiltered(match, limit)
	}
	return loggedEventsFromRecords(records)
}

// loggedEventsFromRecords converts a store page into the log's own type.
func loggedEventsFromRecords(records []state.EventRecord) []LoggedEvent {
	out := make([]LoggedEvent, 0, len(records))
	for i := range records {
		out = append(out, loggedEventFromRecord(records[i]))
	}
	return out
}

// recentFiltered returns up to limit retained events matching match, newest
// first. limit <= 0 returns every match.
func (l *EventLog) recentFiltered(match func(LoggedEvent) bool, limit int) []LoggedEvent {
	l.mu.Lock()
	ordered := l.orderedLocked() // oldest..newest
	l.mu.Unlock()

	// Size from the snapshot, not l.count: l.count is mutated by Add under the
	// lock we just released, so reading it here would be a data race.
	out := make([]LoggedEvent, 0, len(ordered))
	for i := range slices.Backward(ordered) {
		if limit > 0 && len(out) >= limit {
			break
		}
		if !match(ordered[i]) {
			continue
		}
		out = append(out, ordered[i])
	}
	return out
}

// Page returns up to limit events older than beforeID, newest first. A cursor
// of zero starts at the newest event.
func (l *EventLog) Page(beforeID int64, limit int) []LoggedEvent {
	if l == nil {
		return nil
	}
	if l.store != nil {
		records, err := l.store.RecentEventsBefore(beforeID, limit)
		if err == nil {
			return loggedEventsFromRecords(records)
		}
		l.reportStoreError(err)
	}
	all := l.recentFiltered(func(LoggedEvent) bool { return true }, 0)
	capacity := len(all)
	if limit > 0 {
		capacity = min(limit, capacity)
	}
	out := make([]LoggedEvent, 0, capacity)
	for i := range all {
		if beforeID > 0 && all[i].ID >= beforeID {
			continue
		}
		out = append(out, all[i])
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// RecentApp returns up to limit events for one application (Event.App), newest
// first. limit <= 0 returns all retained events for the app.
func (l *EventLog) RecentApp(app string, limit int) []LoggedEvent {
	if l == nil || app == "" {
		return nil
	}
	return l.recentForTarget(state.EventColumnApp, app, limit,
		func(e LoggedEvent) bool { return e.App == app })
}

// LastWatchActivity returns the newest retained watch-activity event for watch.
func (l *EventLog) LastWatchActivity(watch string) (LoggedEvent, bool) {
	if l == nil {
		return LoggedEvent{}, false
	}
	return l.lastBy(l.lastByWatch, watch)
}

// LastApp returns the newest retained event for an installed application.
func (l *EventLog) LastApp(app string) (LoggedEvent, bool) {
	if l == nil {
		return LoggedEvent{}, false
	}
	return l.lastBy(l.lastByApp, app)
}

// lastBy returns the newest retained event indexed under key, if any.
func (l *EventLog) lastBy(index map[string]LoggedEvent, key string) (LoggedEvent, bool) {
	if key == "" {
		return LoggedEvent{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	ev, ok := index[key]
	return ev, ok
}

func (l *EventLog) orderedLocked() []LoggedEvent {
	out := make([]LoggedEvent, 0, l.count)
	if l.count < l.size {
		out = append(out, l.buf[:l.count]...)
		return out
	}
	out = append(out, l.buf[l.next:]...)
	out = append(out, l.buf[:l.next]...)
	return out
}

func (l *EventLog) addLocked(e LoggedEvent) {
	l.buf[l.next] = e
	l.next = (l.next + 1) % l.size
	if l.count < l.size {
		l.count++
	}
	l.indexLocked(e)
}

func (l *EventLog) indexLocked(e LoggedEvent) {
	if e.Watch != "" && isWatchActivityKind(e.Kind) && !recoveryDelivery(l.lastByWatch[e.Watch], e) {
		l.lastByWatch[e.Watch] = e
	}
	if e.App != "" {
		l.lastByApp[e.App] = e
	}
}

// recoveryDelivery reports a notify or notify-failed event that reports the
// delivery of the recovery before it: the recovery stays the watch's last
// activity, so a notifier that failed to hear it does not paint a recovered
// watch red.
func recoveryDelivery(last, e LoggedEvent) bool {
	return last.Kind == eventKindRecovered && (e.Kind == eventKindNotify || e.Kind == eventKindNotifyFail)
}

func (l *EventLog) rebuildIndexesLocked() {
	// Readers pass the map to lastBy before acquiring the lock there.
	// Keep its identity stable while replacing the entries under the lock.
	clear(l.lastByWatch)
	clear(l.lastByApp)
	ordered := l.orderedLocked()
	for i := range ordered {
		l.indexLocked(ordered[i])
	}
}

func (l *EventLog) loadRecentFromStore() error {
	records, err := l.store.RecentEventsBefore(0, l.size)
	if err != nil {
		return fmt.Errorf("load recent events: %w", err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = make([]LoggedEvent, l.size)
	l.next = 0
	l.count = 0
	for _, rec := range slices.Backward(records) {
		logged := loggedEventFromRecord(rec)
		l.addLocked(logged)
		if logged.ID > l.localID {
			l.localID = logged.ID
		}
	}
	l.rebuildIndexesLocked()
	return nil
}

// Prune removes events strictly older than 'before'. If before.IsZero(), all
// events are cleared. Returns the number of events removed: the store's count
// when one is attached, else the ring's. Safe for concurrent use. ctx bounds the
// optional store DELETE.
//
// The store is pruned first so a failed DELETE leaves the ring untouched: the
// caller reports the failure while the view still matches what a restart would
// rehydrate.
func (l *EventLog) Prune(ctx context.Context, before time.Time) (int, error) {
	if l == nil {
		return 0, nil
	}
	if l.store == nil {
		return l.pruneRing(before), nil
	}
	cleared, err := l.store.PruneEvents(ctx, before)
	if err != nil {
		return 0, fmt.Errorf("prune persisted events: %w", err)
	}
	l.pruneRing(before)
	return int(min(cleared, int64(math.MaxInt))), nil
}

// pruneRing drops the ring's events older than before (all when zero) and returns
// how many it removed.
func (l *EventLog) pruneRing(before time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.count == 0 {
		return 0
	}
	var cleared int
	if before.IsZero() {
		cleared = l.count
		l.buf = make([]LoggedEvent, l.size)
		l.next = 0
		l.count = 0
		l.rebuildIndexesLocked()
		return cleared
	}

	ordered := l.orderedLocked() // oldest first
	keepIdx := 0
	for i := range ordered {
		if !ordered[i].Time.Before(before) {
			keepIdx = i
			break
		}
		keepIdx = i + 1
	}
	kept := ordered[keepIdx:]
	cleared = len(ordered) - len(kept)

	// Rebuild the ring with kept events (oldest at [0]).
	newBuf := make([]LoggedEvent, l.size)
	copy(newBuf, kept)
	l.buf = newBuf
	l.count = len(kept)
	if l.count < l.size {
		l.next = l.count
	} else {
		l.next = 0
	}
	l.rebuildIndexesLocked()
	return cleared
}

func (l *EventLog) reportStoreError(err error) { reportCallbackError(l.onStoreError, err) }

// MultiEmit fans an event out to several emitters (e.g. slog plus the event log),
// skipping nil ones.
func MultiEmit(emitters ...func(Event)) func(Event) {
	return func(e Event) {
		for _, emit := range emitters {
			emitSafe(emit, e)
		}
	}
}

func eventRecordFromLogged(e LoggedEvent) state.EventRecord {
	return state.EventRecord{
		ID:       e.ID,
		At:       e.Time,
		Service:  e.Service,
		Watch:    e.Watch,
		App:      e.App,
		Kind:     e.Kind,
		Rule:     e.Rule,
		Action:   e.Action,
		Status:   e.Status,
		Message:  e.Message,
		Output:   e.Output,
		Severity: e.Severity.String(),
	}
}

// legacyEventKindWarning is the kind older binaries recorded an advisory
// under, before severity had its own column. The schema migration converts the
// rows present when it runs; a row an older binary writes afterwards (a
// downgrade, or an old sermod still running while a new sermoctl migrated the
// store) is converted as it is read.
const legacyEventKindWarning = "warning"

// normalizeLegacyEvent reads a legacy advisory row the way the migration
// converts one: an unavailable check or a failed manual probe is an error
// graded warning, anything else an advisory firing.
func normalizeLegacyEvent(e state.EventRecord) state.EventRecord {
	if e.Kind != legacyEventKindWarning || e.Severity != "" {
		return e
	}
	e.Severity = severity.Warning.String()
	e.Kind = eventKindFiring
	if e.Action == eventActionProbe || strings.HasPrefix(e.Message, checkUnavailablePrefix) {
		e.Kind = eventKindError
	}
	return e
}

func loggedEventFromRecord(e state.EventRecord) LoggedEvent {
	e = normalizeLegacyEvent(e)
	return LoggedEvent{
		ID:       e.ID,
		Time:     e.At,
		Service:  e.Service,
		Watch:    e.Watch,
		App:      e.App,
		Kind:     e.Kind,
		Rule:     e.Rule,
		Action:   e.Action,
		Status:   e.Status,
		Message:  e.Message,
		Output:   e.Output,
		Severity: severity.Level(e.Severity),
	}
}
