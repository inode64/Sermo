package app

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/severity"
	"sermo/internal/state"
)

type failingWatchStateStore struct {
	*state.Store
	readErr  error
	writeErr error
	writes   int
}

func (s *failingWatchStateStore) WatchRuntimeState(name, slot string) (state.WatchRuntimeRecord, bool, error) {
	if s.readErr != nil {
		return state.WatchRuntimeRecord{}, false, s.readErr
	}
	return s.Store.WatchRuntimeState(name, slot)
}

func (s *failingWatchStateStore) SetWatchRuntimeState(name, slot string, rec state.WatchRuntimeRecord) error {
	s.writes++
	if s.writeErr != nil {
		return s.writeErr
	}
	return s.Store.SetWatchRuntimeState(name, slot, rec)
}

func TestPersistenceEventsWatchRetriesAfterReturningToPersistedState(t *testing.T) {
	store := &failingWatchStateStore{Store: openRuleStateStore(t)}
	var events []Event
	p := NewPersistenceEvents(func(e Event) { events = append(events, e) }, nil)
	w := &Watch{Name: "root", StateStore: store, Emit: p.Emit, stateLoaded: true}
	w.persistedState = w.runtimeRecord()
	store.writeErr = errors.New("disk full")
	w.firing = true
	w.persistRuntimeState()
	store.writeErr = nil
	w.firing = false // back to the last successful snapshot
	w.persistRuntimeState()
	w.persistRuntimeState() // successful retry restores the change gate
	if store.writes != 2 || len(events) != 2 || events[1].Kind != eventKindRecovered {
		t.Fatalf("writes=%d events=%+v; want one failed write, one retry and recovery", store.writes, events)
	}
}

// A reload between a failed write and the return to the stored state must not
// forget the failure: nothing would write again, and its incident stay open.
func TestPersistenceEventsWatchRetriesAfterAReload(t *testing.T) {
	store := &failingWatchStateStore{Store: openRuleStateStore(t)}
	var events []Event
	p := NewPersistenceEvents(func(e Event) { events = append(events, e) }, nil)
	build := func(breached bool) *Watch {
		return &Watch{Name: "root", CheckType: checks.CheckTypeStorage, Check: stubCheck{name: "root", ok: breached}, StateStore: store, Emit: p.Emit}
	}
	old := build(true)
	store.writeErr = errors.New("disk full")
	old.RunCycle(t.Context())
	store.writeErr = nil

	next := build(false)
	applyWatchState([]*Watch{next}, captureWatchState([]*Watch{old}))
	next.RunCycle(t.Context())
	next.RunCycle(t.Context())
	var stored []string
	for _, e := range events {
		if e.Check == persistenceCheck {
			stored = append(stored, e.Kind)
		}
	}
	if !slices.Equal(stored, []string{eventKindFiring, eventKindRecovered}) || store.writes != 2 {
		t.Fatalf("persistence events = %v with %d writes, want the failure, one retry and its recovery", stored, store.writes)
	}
}

func TestPersistenceEventsPIDStateRetriesWithoutAnotherTransition(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
			store := &failingWatchStateStore{Store: openRuleStateStore(t), writeErr: errors.New("disk full")}
			var events []Event
			p := NewPersistenceEvents(func(e Event) { events = append(events, e) }, nil)
			tracker := newPIDIncidents("processes", processPolicyStateSlot, 0, severity.Warning, store, p.Emit)
			tracker.activeLoaded, tracker.active = true, !active
			offenders := 0
			if active {
				offenders = 1
			}
			tracker.settle(offenders)
			store.writeErr = nil
			tracker.settle(offenders)
			tracker.settle(offenders)
			rec, found, err := store.WatchRuntimeState(tracker.watch, tracker.slot)
			if err != nil || found != active || rec.Firing != active || store.writes != 2 || len(events) != 2 || events[1].Kind != eventKindRecovered {
				t.Fatalf("record=%+v found=%t err=%v writes=%d events=%+v", rec, found, err, store.writes, events)
			}
		})
	}
}

// One failed read at start must not lose the incident the previous daemon left
// open: the next cycle reads it again, and nothing overwrites it meanwhile.
func TestPIDIncidentsReadTheStoredIncidentAgainAfterAFailedRead(t *testing.T) {
	store := &failingWatchStateStore{Store: openRuleStateStore(t)}
	open := state.WatchRuntimeRecord{Firing: true, NotifiedSeverity: severity.Warning.String()}
	if err := store.SetWatchRuntimeState("processes", processPolicyStateSlot, open); err != nil {
		t.Fatal(err)
	}
	store.readErr = errors.New("disk I/O error")
	var events []Event
	p := NewPersistenceEvents(func(e Event) { events = append(events, e) }, nil)
	tracker := newPIDIncidents("processes", processPolicyStateSlot, 0, severity.Warning, store, p.Emit)
	cycle := func() (recovered, announced bool) {
		recovered, announced = tracker.settle(0)
		tracker.cycle(t.Context(), t0, nil, nil, nil)
		return recovered, announced
	}
	if recovered, _ := cycle(); recovered {
		t.Fatal("recovered without having read the incident")
	}
	store.readErr = nil
	if recovered, announced := cycle(); !recovered || !announced {
		t.Fatalf("recovered=%t announced=%t; want the stored incident closed and notified", recovered, announced)
	}
	if recovered, _ := cycle(); recovered {
		t.Fatal("recovered twice")
	}
	if len(events) != 2 || events[0].Check != persistenceCheck || events[1].Kind != eventKindRecovered {
		t.Fatalf("events=%+v; want one persistence failure and its recovery", events)
	}
}

// An incident that opened and closed while the record could not be read is the
// current one: the stored state is older and must not close it a second time.
func TestPIDIncidentsKeepWhatHappenedBeforeTheRecordWasRead(t *testing.T) {
	store := &failingWatchStateStore{Store: openRuleStateStore(t)}
	if err := store.SetWatchRuntimeState("processes", processPolicyStateSlot, state.WatchRuntimeRecord{Firing: true}); err != nil {
		t.Fatal(err)
	}
	store.writes, store.readErr = 0, errors.New("disk I/O error")
	tracker := newPIDIncidents("processes", processPolicyStateSlot, 0, severity.Warning, store, nil)
	tracker.settle(1)
	tracker.announce()
	if recovered, announced := tracker.settle(0); !recovered || !announced {
		t.Fatalf("recovered=%t announced=%t; want the incident of this daemon closed", recovered, announced)
	}
	if store.writes != 0 {
		t.Fatalf("%d writes over a record that was never read", store.writes)
	}
	store.readErr = nil
	if recovered, _ := tracker.settle(0); recovered {
		t.Fatal("the stored incident closed a second time")
	}
	rec, found, err := store.WatchRuntimeState("processes", processPolicyStateSlot)
	if err != nil || rec.Firing {
		t.Fatalf("record=%+v found=%t err=%v; want the closed incident stored", rec, found, err)
	}
}

func TestPersistenceEventsQueryPolicyRetriesWithoutAnotherAction(t *testing.T) {
	f := newDBQueryFixture(t)
	store := &failingWatchStateStore{Store: openRuleStateStore(t), writeErr: errors.New("disk full")}
	f.w.stateStore = store
	f.w.emit = NewPersistenceEvents(f.w.emit, nil).Emit
	f.w.loadRecord()
	f.w.policyState.LastActionAt = f.now
	f.w.persistRecord()
	store.writeErr = nil
	f.cycle() // no statements and no killer: retry must not repeat an action
	f.cycle()
	rec, found, err := store.WatchRuntimeState(f.w.name, dbQueryStateSlot)
	if err != nil || !found || !rec.Policy.LastActionAt.Equal(f.now) || store.writes != 2 || len(f.events) != 2 || f.events[1].Kind != eventKindRecovered {
		t.Fatalf("record=%+v found=%t err=%v writes=%d events=%+v", rec, found, err, store.writes, f.events)
	}
}

func TestPersistenceEventsGroupsWritersAndPreservesOperationAudit(t *testing.T) {
	var events []Event
	p := NewPersistenceEvents(func(e Event) { events = append(events, e) }, nil)
	now := t0
	p.now = func() time.Time { return now }
	for range 1000 {
		for _, service := range []string{"mysql", "nginx"} {
			p.Emit(Event{Service: service, Kind: eventKindError, persistenceSource: "rules", Message: "disk full"})
		}
		p.Emit(Event{Watch: "root", Kind: eventKindError, persistenceSource: "result", Message: "disk full"})
	}
	if len(events) != 1 || events[0].Check != persistenceCheck || events[0].Service != "" {
		t.Fatalf("events=%+v", events)
	}
	now = now.Add(time.Minute)
	p.Emit(Event{Watch: "root", Kind: eventKindError, persistenceSource: "result", Message: "still full"})
	if len(events) != 2 {
		t.Fatal("no bounded log reminder")
	}
	for _, service := range []string{"mysql", "nginx"} {
		p.Emit(Event{Service: service, Kind: eventKindPersistence, persistenceSource: "rules"})
	}
	if len(events) != 2 {
		t.Fatal("recovered while watch writer still failing")
	}
	p.Emit(Event{Watch: "root", Kind: eventKindPersistence, persistenceSource: "result"})
	p.Emit(Event{Watch: "root", Kind: eventKindPersistence, persistenceSource: "result"})
	if len(events) != 3 || events[2].Kind != eventKindRecovered {
		t.Fatal("missing or duplicate recovery")
	}
	for _, kind := range []string{eventKindAction, eventKindError, eventKindSuppressed} {
		e := Event{Service: "mysql", Kind: kind, Action: "restart", Message: "audit"}
		p.Emit(e)
		if events[len(events)-1] != e {
			t.Fatal("operation audit altered")
		}
	}
}

func TestPersistenceEventsRetainsOnlyConfiguredWriters(t *testing.T) {
	var events []Event
	p := NewPersistenceEvents(func(e Event) { events = append(events, e) }, nil)
	for i := range 10 {
		p.Emit(Event{Watch: fmt.Sprint(i), Kind: eventKindError, persistenceSource: "result"})
	}
	p.retain(eventNotifyScope{watches: map[string]func() bool{"0": nil}})
	if len(p.failed) != 1 || len(events) != 1 {
		t.Fatal("retention lost active failure")
	}
	// First successful write by a replacement worker after reload closes it.
	p.Emit(Event{Watch: "0", Kind: eventKindPersistence, persistenceSource: "result"})
	if len(events) != 2 || events[1].Kind != eventKindRecovered {
		t.Fatal("replacement worker did not recover incident")
	}
}

func TestPersistenceEventsSlowLogDoesNotBlockOtherWriters(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	events := make(chan Event, 2)
	p := NewPersistenceEvents(func(e Event) {
		if e.Kind == eventKindFiring {
			close(entered)
			<-release
		}
		events <- e
	}, nil)
	go func() { p.Emit(Event{Watch: "root", Kind: eventKindError, persistenceSource: "result"}); close(done) }()
	<-entered
	recovered := make(chan struct{})
	go func() {
		p.Emit(Event{Watch: "root", Kind: eventKindPersistence, persistenceSource: "result"})
		close(recovered)
	}()
	select {
	case <-recovered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("another worker blocked on log I/O")
	}
	close(release)
	<-done
	if first, second := <-events, <-events; first.Kind != eventKindFiring || second.Kind != eventKindRecovered {
		t.Fatal("transitions reordered")
	}
}

func TestPersistenceEventsClosesStoredIncidentAfterRestart(t *testing.T) {
	store := openRuleStateStore(t)
	router, target, _ := outageRouter(t, store, 0)
	router.deliver(t.Context(), eventNotification{Kind: eventKindFiring, Check: persistenceCheck})
	restarted := NewPersistenceEvents(func(e Event) { router.deliver(t.Context(), eventNotification{Event: e}) }, router)
	restarted.Emit(Event{Watch: "root", Kind: eventKindPersistence, persistenceSource: "result"})
	restarted.Emit(Event{Watch: "root", Kind: eventKindPersistence, persistenceSource: "result"})
	if len(target.messages) != 2 {
		t.Fatalf("opening and single recovery: %d messages", len(target.messages))
	}
	key, _, _ := eventNotifyIdentity(Event{Kind: eventKindFiring, Check: persistenceCheck})
	rec, found, err := router.load(key, "ops")
	if err != nil || !found || rec.Active {
		t.Fatalf("reconciled receipt=%+v found=%v err=%v", rec, found, err)
	}
}

func TestPersistenceEventsGroupsRepeatedCycleWriteFailures(t *testing.T) {
	var events []Event
	p := NewPersistenceEvents(func(e Event) { events = append(events, e) }, nil)
	p.now = func() time.Time { return t0 }
	store := &failingBatchStore{err: errors.New("disk full")}
	writer := newCycleWriter(Deps{SLA: store, Now: func() time.Time { return t0 }, Emit: p.Emit}, "mysql", nil)
	for range 1000 {
		writer.RecordCycle(t.Context(), cycleRecord{up: true, recordAvailability: true})
	}
	if len(events) != 1 {
		t.Fatalf("cycle failures emitted %d events", len(events))
	}
	store.err = nil
	writer.RecordCycle(t.Context(), cycleRecord{up: true, recordAvailability: true})
	if len(events) != 2 || events[1].Kind != eventKindRecovered {
		t.Fatal("cycle writer recovery not reported")
	}
}
