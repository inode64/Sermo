package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/config"
	"sermo/internal/notify"
	"sermo/internal/severity"
	"sermo/internal/state"
)

type failingEventNotifyStore struct {
	*state.Store
	writeErr error
	readErr  error
	writes   int
}

func (s *failingEventNotifyStore) SetEventNotifyState(rec state.EventNotifyRecord) error {
	s.writes++
	if s.writeErr != nil {
		return s.writeErr
	}
	return s.Store.SetEventNotifyState(rec)
}

func (s *failingEventNotifyStore) EventNotifyState(key, target string) (state.EventNotifyRecord, bool, error) {
	if s.readErr != nil {
		return state.EventNotifyRecord{}, false, s.readErr
	}
	return s.Store.EventNotifyState(key, target)
}

func outageRouter(t *testing.T, store EventNotifyStore, interval time.Duration) (*EventNotifier, *eventNotifyRecorder, *time.Time) {
	t.Helper()
	now := time.Date(2026, 10, 13, 3, 0, 0, 0, time.UTC)
	recorder := &eventNotifyRecorder{messages: make(chan notify.Message, 10000)}
	router := NewEventNotifier("host", slog.New(slog.DiscardHandler), nil, store)
	router.now = func() time.Time { return now }
	router.Update(config.EventNotification{Targets: []string{"ops"}, RepeatInterval: interval}, map[string]notify.Notifier{"ops": recorder})
	return router, recorder, &now
}

func TestEventNotifierFullDiskKeepsConfirmedEdges(t *testing.T) {
	store := &failingEventNotifyStore{Store: openRuleStateStore(t), writeErr: errors.New("database or disk is full")}
	router, target, now := outageRouter(t, store, 0)
	var logs bytes.Buffer
	router.logger = slog.New(slog.NewTextHandler(&logs, nil))
	event := Event{Watch: "root", Kind: eventKindFiring, Severity: severity.Warning}
	for i := range 10000 {
		event.Message = fmt.Sprintf("free bytes %d", i)
		router.deliver(t.Context(), eventNotification{Event: event})
	}
	if len(target.messages) != 1 || store.writes != 1 {
		t.Fatalf("messages=%d writes=%d", len(target.messages), store.writes)
	}
	// Receipt overlay works even when later reads fail as well.
	store.readErr = errors.New("read unavailable")
	event.Severity = severity.Critical
	router.deliver(t.Context(), eventNotification{Event: event})
	router.deliver(t.Context(), eventNotification{Event: event})
	event.Kind = eventKindRecovered
	router.deliver(t.Context(), eventNotification{Event: event})
	router.deliver(t.Context(), eventNotification{Event: event})
	if len(target.messages) != 3 {
		t.Fatalf("opening/escalation/recovery=%d", len(target.messages))
	}
	store.readErr, store.writeErr = nil, nil
	*now = now.Add(time.Minute)
	router.remind(t.Context()) // no repeat_interval: persistence must still heal
	if len(router.memory) != 0 || len(target.messages) != 3 {
		t.Fatal("flush lost receipts or resent messages")
	}
	if strings.Count(logs.String(), "unavailable") != 1 || !strings.Contains(logs.String(), "persistence recovered") {
		t.Fatalf("logs=%s", logs.String())
	}
	restarted, _, _ := outageRouter(t, store, 0)
	restarted.now = router.now
	restarted.Update(config.EventNotification{Targets: []string{"ops"}}, map[string]notify.Notifier{"ops": target})
	restarted.deliver(t.Context(), eventNotification{Event: event})
	if len(target.messages) != 3 {
		t.Fatal("restart repeated recovery")
	}
	event.Kind = eventKindFiring
	restarted.deliver(t.Context(), eventNotification{Event: event})
	if len(target.messages) != 4 {
		t.Fatal("next episode not delivered")
	}
}

func TestEventNotifierFullDiskOverlaysStaleReminders(t *testing.T) {
	store := &failingEventNotifyStore{Store: openRuleStateStore(t)}
	router, target, now := outageRouter(t, store, time.Hour)
	event := Event{Watch: "root", Kind: eventKindFiring}
	router.deliver(t.Context(), eventNotification{Event: event})
	store.writeErr = errors.New("full")
	*now = now.Add(time.Hour)
	router.remind(t.Context())
	for range 100 {
		router.remind(t.Context())
	}
	if len(target.messages) != 2 {
		t.Fatalf("reminders=%d", len(target.messages))
	}
	event.Kind = eventKindRecovered
	router.deliver(t.Context(), eventNotification{Event: event})
	*now = now.Add(time.Hour)
	router.remind(t.Context())
	if len(target.messages) != 3 {
		t.Fatal("stale DB row reminded closed episode")
	}
	store.writeErr = nil
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if len(router.memory) != 0 || len(target.messages) != 3 {
		t.Fatal("recovery flush resent messages")
	}
}

func TestEventNotifierOutageRetainAndCapacity(t *testing.T) {
	store := &failingEventNotifyStore{Store: openRuleStateStore(t), writeErr: errors.New("full")}
	router, target, now := outageRouter(t, store, time.Hour)
	router.deliver(t.Context(), eventNotification{Watch: "removed", Kind: eventKindFiring})
	router.Retain(eventNotifyScope{watches: map[string]func() bool{"kept": nil}})
	store.writeErr = nil
	*now = now.Add(time.Hour)
	router.remind(t.Context())
	if len(router.memory) != 0 || len(target.messages) != 1 {
		t.Fatal("removed receipt resurrected")
	}
	for i := range eventNotifyMemoryLimit {
		rec := state.EventNotifyRecord{IncidentKey: fmt.Sprint(i), Notifier: "ops"}
		router.memory[eventNotifyRecordKey(rec.IncidentKey, rec.Notifier)] = rec
	}
	router.deliver(t.Context(), eventNotification{Watch: "new", Kind: eventKindFiring})
	if len(target.messages) != 1 || len(router.memory) != eventNotifyMemoryLimit {
		t.Fatal("capacity evicted a receipt or sent without room")
	}
}

func TestEventNotifierStoreReadFailureDoesNotSendUntrackedAlert(t *testing.T) {
	store := &failingEventNotifyStore{Store: openRuleStateStore(t), readErr: errors.New("unreadable")}
	router, target, _ := outageRouter(t, store, 0)
	router.deliver(t.Context(), eventNotification{Watch: "root", Kind: eventKindFiring})
	if len(target.messages) != 0 {
		t.Fatal("sent without knowing previous state")
	}
	router.remind(t.Context())
	store.readErr = nil
	router.remind(t.Context())
	router.remind(t.Context())
	if len(target.messages) != 1 {
		t.Fatalf("receipt retry sent %d messages, want the opening exactly once", len(target.messages))
	}
}

// hangingNotifier does not answer while down: every attempt lasts until its
// deadline, as with a webhook whose host drops packets.
type hangingNotifier struct {
	fakeNotifier
	down bool
}

func (n *hangingNotifier) Send(ctx context.Context, msg notify.Message) error {
	if n.down {
		<-ctx.Done()
		return notify.Temporary(ctx.Err())
	}
	return n.fakeNotifier.Send(ctx, msg)
}

// A notifier that does not answer costs the ones behind it one round of
// retries, then a single attempt a minute until it works again.
func TestUnreachableNotifierDoesNotHoldBackTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat, mail := &hangingNotifier{name: "chat", down: true}, &fakeNotifier{name: "mail"}
		router := newTestEventNotifier(t, chat, mail)
		alert := func(name string) {
			router.deliver(t.Context(), eventNotification{Service: name, Check: "http", Kind: eventKindFiring, Severity: severity.Critical})
		}
		start := time.Now()
		for i := range 10 {
			alert(fmt.Sprintf("svc%d", i))
		}
		if waited := time.Since(start); waited > time.Minute || len(mail.msgs) != 10 {
			t.Fatalf("mail received %d of 10 alerts in %s, want all within a minute", len(mail.msgs), waited)
		}
		start = time.Now()
		router.remind(t.Context())
		if waited := time.Since(start); waited != eventNotifyTimeout {
			t.Fatalf("the scan spent %s on the notifier that does not answer, want one attempt of %s", waited, eventNotifyTimeout)
		}
		chat.down = false
		time.Sleep(time.Minute)
		router.remind(t.Context())
		alert("later")
		if got := subjects(chat.msgs); len(got) != 2 || !strings.Contains(got[0], "summary") || !strings.Contains(got[1], "later") {
			t.Fatalf("messages once it answers again = %q, want the summary, then alerts as they happen", got)
		}
		if !strings.Contains(chat.msgs[0].Body, "10 grouped notifications") {
			t.Fatalf("summary = %q, want every alert held back", chat.msgs[0].Body)
		}
	})
}

// A message that reached some of a notifier's recipients is delivered: sending
// it again would repeat it to them every minute, and its recovery never leave.
func TestPartialDeliveryIsNotRepeated(t *testing.T) {
	router, _, now := outageRouter(t, nil, 0)
	partial := fmt.Errorf("wall notifier %w: delivered to 1 terminal(s), failed on 1", notify.ErrPartialDelivery)
	wall := &flakyNotifier{errs: []error{partial, partial}}
	router.Update(config.EventNotification{Targets: []string{"ops"}}, map[string]notify.Notifier{"ops": wall})
	router.deliver(t.Context(), eventNotification{Watch: "disk", Kind: eventKindFiring})
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if wall.calls != 1 {
		t.Fatalf("the alert was sent %d times, want once", wall.calls)
	}
	router.deliver(t.Context(), eventNotification{Watch: "disk", Kind: eventKindRecovered})
	if wall.calls != 2 {
		t.Fatal("the recovery was not sent")
	}
}

func TestEventNotifierReloadKeepsUndurableOperationalErrorReceipt(t *testing.T) {
	store := &failingEventNotifyStore{Store: openRuleStateStore(t), writeErr: errors.New("full")}
	router, target, _ := outageRouter(t, store, 0)
	event := Event{Service: "mysql", Kind: eventKindError, Message: "write state failed"}
	router.deliver(t.Context(), eventNotification{Event: event})
	router.Retain(eventNotifyScope{services: map[string]eventNotifyServiceScope{"mysql": {}}})
	router.deliver(t.Context(), eventNotification{Event: event})
	if len(target.messages) != 1 {
		t.Fatal("reload forgot operational-error receipt during disk outage")
	}
}

func TestDeferredRecoverySuppressesStaleReminder(t *testing.T) {
	for _, panicMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("panic=%t", panicMode), func(t *testing.T) {
			store := &failingEventNotifyStore{Store: openRuleStateStore(t)}
			router, target, now := outageRouter(t, store, time.Hour)
			alarm := eventNotification{Watch: "root", Kind: eventKindFiring}
			router.deliver(t.Context(), alarm)
			store.readErr = errors.New("unreadable")
			router.inPanic = func() bool { return panicMode }
			alarm.Kind = eventKindRecovered
			router.deliver(t.Context(), alarm)
			router.inPanic = nil
			*now = now.Add(time.Hour)
			router.remind(t.Context())
			if len(target.messages) != 1 {
				t.Fatal("reminded after observing recovery")
			}
			store.readErr = nil
			router.remind(t.Context())
			router.remind(t.Context())
			want := 2
			if panicMode {
				want = 1
			}
			if len(target.messages) != want {
				t.Fatalf("received %d notifications, want %d", len(target.messages), want)
			}
		})
	}
}
