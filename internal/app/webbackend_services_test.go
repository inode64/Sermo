package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"sermo/internal/config"
	"sermo/internal/servicemgr"
	"sermo/internal/state"
)

// unreadableSettlingList fails the list read of the operation markers too.
type unreadableSettlingList struct {
	unreadableSettlingStore
}

func (unreadableSettlingList) OperationSettlingStates() (map[string]state.OperationSettlingRecord, error) {
	return nil, errors.New("load operation settling states: database is locked")
}

// A store that cannot read the operation markers fails the whole list once:
// the panel reports it in one event per refresh instead of one per service.
func TestWebBackendReportsAnUnreadableOperationMarkerOnce(t *testing.T) {
	var events []Event
	b := &WebBackend{
		cfg:   &config.Config{Global: config.Global{Runtime: t.TempDir()}},
		order: []string{"db", "web", "cache"},
		entries: map[string]*webEntry{
			"db": {noResidentProcess: true}, "web": {noResidentProcess: true}, "cache": {noResidentProcess: true},
		},
		operationSettling: unreadableSettlingList{unreadableSettlingStore{newFakeStore()}},
		emit:              func(e Event) { events = append(events, e) },
	}

	services := b.Services(t.Context())

	if len(services) != 3 {
		t.Fatalf("services = %+v, want all three listed", services)
	}
	if len(events) != 1 || events[0].Kind != eventKindError || events[0].Action != eventActionOperationSettling ||
		events[0].Message != "load operation settling states: database is locked" {
		t.Fatalf("events = %+v, want one operation-settling error", events)
	}
}

// The store and the event view keep whole seconds: a change made in the second
// the status was cached reads as older than the cache, and the row would show
// the former status until the cache expired.
func TestWebBackendRefreshesStatusChangedInTheCachedSecond(t *testing.T) {
	cachedAt := time.Date(2026, 8, 6, 18, 48, 0, int(300*time.Millisecond), time.UTC)
	changedAt := cachedAt.Add(400 * time.Millisecond)
	for name, change := range map[string]func(*WebBackend, *fakeStore) error{
		"monitor change": func(_ *WebBackend, store *fakeStore) error {
			store.now = func() time.Time { return changedAt.Truncate(time.Second) }
			return store.SetActive("web", false, state.SourceCLIManualStop)
		},
		"event": func(b *WebBackend, _ *fakeStore) error {
			b.events.now = func() time.Time { return changedAt }
			b.events.Add(Event{Service: "web", Kind: eventKindAction, Action: "stop", Status: eventStatusOK})
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			now, current := cachedAt, servicemgr.StatusActive
			store := newFakeStore()
			e := &webEntry{status: func(context.Context) (servicemgr.Status, error) { return current, nil }}
			b := &WebBackend{
				now:     func() time.Time { return now },
				entries: map[string]*webEntry{"web": e},
				store:   store,
				events:  NewEventLog(4),
			}
			if first := b.view(t.Context(), "web", e); first.Status != string(servicemgr.StatusActive) {
				t.Fatalf("first status = %q, want active", first.Status)
			}
			now, current = changedAt.Add(5*time.Second), servicemgr.StatusInactive
			if err := change(b, store); err != nil {
				t.Fatal(err)
			}
			if got := b.view(t.Context(), "web", e); got.Status != string(servicemgr.StatusInactive) {
				t.Fatalf("status = %q, want the change in the cached second to refresh it", got.Status)
			}
		})
	}
}
