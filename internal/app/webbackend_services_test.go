package app

import (
	"errors"
	"testing"

	"sermo/internal/config"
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
