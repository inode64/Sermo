package app

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"sermo/internal/config"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/severity"
	"sermo/internal/state"
)

func TestEventNotifierBurstSummariesAndPriority(t *testing.T) {
	router, target, now := outageRouter(t, nil, 0)
	for i := range eventNotifyBurstLimit + 10 {
		router.deliver(t.Context(), eventNotification{Watch: fmt.Sprintf("disk-%02d", i), Kind: eventKindFiring, Severity: severity.Warning})
	}
	if len(target.messages) != eventNotifyBurstLimit {
		t.Fatalf("burst=%d", len(target.messages))
	}
	router.deliver(t.Context(), eventNotification{Service: "mysql", Check: "health", Kind: eventKindFiring, Severity: severity.Critical})
	// Escalation to error also uses the reserved budget.
	router.deliver(t.Context(), eventNotification{Watch: "disk-00", Kind: eventKindFiring, Severity: severity.Error})
	if len(target.messages) != eventNotifyBurstLimit+2 {
		t.Fatal("critical/escalation not prioritized")
	}
	key, _, _ := eventNotifyIdentity(Event{Watch: "disk-25", Kind: eventKindFiring})
	if _, found, _ := router.load(key, "ops"); found {
		t.Fatal("queued summary counted as delivered")
	}
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if len(target.messages) != eventNotifyBurstLimit+3 {
		t.Fatalf("summary=%d", len(target.messages))
	}
	if rec, found, _ := router.load(key, "ops"); !found || !rec.Active {
		t.Fatal("confirmed summary not recorded")
	}
	var last notify.Message
	for len(target.messages) > 0 {
		last = <-target.messages
	}
	if !strings.Contains(last.Subject, "summary") || !strings.Contains(last.Body, "10 grouped notifications") || !strings.Contains(last.Body, "disk-25") {
		t.Fatalf("summary=%+v", last)
	}
}

func TestEventNotifierDeferredRecoveryReconcilesLatestState(t *testing.T) {
	router, target, now := outageRouter(t, nil, 0)
	for i := range eventNotifyBurstLimit {
		router.deliver(t.Context(), eventNotification{Watch: fmt.Sprint(i), Kind: eventKindFiring})
	}
	// Never announce a recovery for a deferred opening that was never delivered.
	router.deliver(t.Context(), eventNotification{Watch: "brief", Kind: eventKindFiring})
	router.deliver(t.Context(), eventNotification{Watch: "brief", Kind: eventKindRecovered})
	// A deferred recovery becomes obsolete when the fault returns.
	router.deliver(t.Context(), eventNotification{Watch: "0", Kind: eventKindRecovered})
	router.deliver(t.Context(), eventNotification{Watch: "0", Kind: eventKindFiring})
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if len(target.messages) != eventNotifyBurstLimit || len(router.bursts["ops"].pending) != 0 {
		t.Fatal("obsolete recovery delivered")
	}
}

// The cycle after a library renewal finds nothing left to renew: the recovery
// of the rule must not discard the notice that the service was restarted.
func TestEventNotifierRecoveryKeepsAQueuedNotice(t *testing.T) {
	router, target, now := outageRouter(t, nil, 0)
	router.burst("ops").ordinary = eventNotifyBurstLimit
	restarted := Event{Service: "web", Rule: "restart-if-libraries-changed", Kind: eventKindAction, Notice: true, Severity: severity.Info}
	router.deliver(t.Context(), eventNotification{Event: restarted})
	router.deliver(t.Context(), eventNotification{Service: restarted.Service, Rule: restarted.Rule, Kind: eventKindRecovered})
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if len(target.messages) != 1 {
		t.Fatal("nobody was told that the service was restarted")
	}
	if msg := <-target.messages; !strings.Contains(msg.Body, "web: action") {
		t.Fatalf("summary = %q, want the restart", msg.Body)
	}
}

// Templates and dashboard links read the fields: a reminder carries those of
// its alert, and a summary, which tells of many targets, only its severity.
func TestEventNotifierReminderAndSummaryFields(t *testing.T) {
	router, target, now := outageRouter(t, nil, time.Hour)
	for _, e := range []Event{
		{Service: "web", Check: "http", Rule: "restart", Kind: eventKindFiring},
		{Watch: "disk", Kind: eventKindFiring},
		{App: "php", Kind: eventKindFiring},
		{Service: "db", Rule: "start", Kind: eventKindError, Status: string(operation.ResultPreflightFailed), Message: "no space"},
	} {
		e.Severity = severity.Critical
		router.deliver(t.Context(), eventNotification{Event: e})
		alert := <-target.messages
		*now = now.Add(time.Hour)
		router.remind(t.Context())
		if reminder := <-target.messages; !maps.Equal(reminder.Fields, alert.Fields) {
			t.Errorf("reminder fields = %v, want those of the alert %v", reminder.Fields, alert.Fields)
		}
		e.Kind = eventKindRecovered
		router.deliver(t.Context(), eventNotification{Event: e})
		<-target.messages
	}

	router.burst("ops").ordinary = eventNotifyBurstLimit
	router.deliver(t.Context(), eventNotification{Service: "web", Kind: eventKindFiring, Severity: severity.Warning})
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if summary := <-target.messages; !maps.Equal(summary.Fields, map[string]string{sermoEnvSeverity: severity.Warning.String()}) {
		t.Errorf("summary fields = %v, want its severity", summary.Fields)
	}
}

func TestEventNotifierFailedSummaryKeepsPendingWithoutReceipts(t *testing.T) {
	router, _, now := outageRouter(t, nil, 0)
	target := &flakyNotifier{errs: []error{errors.New("rejected")}}
	router.Update(config.EventNotification{Targets: []string{"ops"}}, map[string]notify.Notifier{"ops": target})
	burst := router.burst("ops")
	burst.ordinary = eventNotifyBurstLimit
	event := Event{Watch: "root", Kind: eventKindFiring}
	router.deliver(t.Context(), eventNotification{Event: event})
	router.remind(t.Context())
	router.remind(t.Context())
	if target.calls != 1 || len(router.memory) != 0 || len(burst.pending) != 1 {
		t.Fatal("failed summary acknowledged or retried too soon")
	}
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if target.calls != 2 || len(router.memory) != 1 || len(burst.pending) != 0 {
		t.Fatal("summary retry failed")
	}
}

// A delivery the channel could not take still waits for a summary when the
// operator mutes its service: the summary must not name a muted target.
func TestEventNotifierSummaryHoldsMutedTargets(t *testing.T) {
	router, _, now := outageRouter(t, nil, 0)
	ops := &flakyNotifier{errs: []error{errors.New("down"), errors.New("down")}}
	router.Update(config.EventNotification{Targets: []string{"ops"}}, map[string]notify.Notifier{"ops": ops})
	mutes := fakeMuteStore{rows: map[string]state.NotificationMuteRecord{"apache": {Until: now.Add(time.Hour)}}}
	router.deliver(t.Context(), eventNotification{Service: "apache", Check: "http", Kind: eventKindFiring})
	router.deliver(t.Context(), eventNotification{Watch: "disk-root", Kind: eventKindFiring})
	router.NotifyMutes = mutes
	apache, _, _ := eventNotifyIdentity(Event{Service: "apache", Check: "http", Kind: eventKindFiring})

	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if _, held := router.bursts["ops"].pending[apache]; !held || len(router.bursts["ops"].pending) != 1 {
		t.Fatalf("pending = %v, want only the muted service held", router.bursts["ops"].pending)
	}

	*now = now.Add(time.Hour)
	router.remind(t.Context())
	if len(router.bursts["ops"].pending) != 0 {
		t.Fatal("the delivery held by the mute was not sent once it ended")
	}
}

func TestEventNotifierBurstCapacityAndCriticalBudget(t *testing.T) {
	router, target, now := outageRouter(t, nil, 0)
	for i := range 1000 {
		router.deliver(t.Context(), eventNotification{Watch: fmt.Sprint(i), Kind: eventKindFiring, Severity: severity.Critical})
	}
	burst := router.bursts["ops"]
	if len(target.messages) != eventNotifyBurstLimit+eventNotifyPriorityLimit || len(burst.pending) != eventNotifyPendingLimit || burst.overflow == 0 {
		t.Fatal("unbounded burst")
	}
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if len(target.messages) != eventNotifyBurstLimit+eventNotifyPriorityLimit+1 {
		t.Fatal("summary budget not bounded")
	}
}

func TestEventNotifierPanicHoldsSummaryButFlushesReceipts(t *testing.T) {
	store := &failingEventNotifyStore{Store: openRuleStateStore(t), writeErr: errors.New("full")}
	router, target, now := outageRouter(t, store, 0)
	for i := range eventNotifyBurstLimit + 1 {
		router.deliver(t.Context(), eventNotification{Watch: fmt.Sprint(i), Kind: eventKindFiring})
	}
	router.inPanic = func() bool { return true }
	store.writeErr = nil
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if len(router.memory) != 0 || len(target.messages) != eventNotifyBurstLimit || len(router.bursts["ops"].pending) != 1 {
		t.Fatal("panic persistence/delivery boundaries wrong")
	}
}

func TestEventNotifierSummaryHonorsChannelSelectionAndReload(t *testing.T) {
	router, _, now := outageRouter(t, nil, 0)
	ops := &floorNotifier{name: "ops", floor: severity.Warning}
	critical := &floorNotifier{name: "critical", floor: severity.Critical}
	router.Update(config.EventNotification{Targets: []string{"ops", "critical"}}, map[string]notify.Notifier{"ops": ops, "critical": critical})
	for i := range eventNotifyBurstLimit + 1 {
		router.deliver(t.Context(), eventNotification{Watch: fmt.Sprint(i), Kind: eventKindFiring, Severity: severity.Warning})
	}
	if len(critical.msgs) != 0 {
		t.Fatal("warning reached critical channel")
	}
	ops.floor = severity.Critical
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if len(ops.msgs) != eventNotifyBurstLimit || len(router.bursts["ops"].pending) != 0 {
		t.Fatal("reload severity floor ignored by summary")
	}
	router.deliver(t.Context(), eventNotification{Watch: "0", Kind: eventKindRecovered})
	if len(ops.msgs) != eventNotifyBurstLimit+1 || len(critical.msgs) != 0 {
		t.Fatal("recovery did not follow actual recipients")
	}
}

func TestEventNotifierRetainDiscardsDeferredRemovedWatch(t *testing.T) {
	router, target, now := outageRouter(t, nil, 0)
	for i := range eventNotifyBurstLimit + 1 {
		router.deliver(t.Context(), eventNotification{Watch: fmt.Sprint(i), Kind: eventKindFiring})
	}
	router.Retain(eventNotifyScope{watches: map[string]func() bool{"0": nil}})
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if len(target.messages) != eventNotifyBurstLimit || len(router.bursts["ops"].pending) != 0 {
		t.Fatal("removed watch delivered after reload")
	}
}

func TestEventNotifierFailedRecoverySummaryCannotBecomeReminder(t *testing.T) {
	router, _, now := outageRouter(t, nil, time.Hour)
	target := &fakeNotifier{name: "ops"}
	router.Update(config.EventNotification{Targets: []string{"ops"}, RepeatInterval: time.Hour}, map[string]notify.Notifier{"ops": target})
	router.deliver(t.Context(), eventNotification{Watch: "root", Kind: eventKindFiring})
	*now = now.Add(time.Hour)
	router.burst("ops").ordinary = eventNotifyBurstLimit
	router.deliver(t.Context(), eventNotification{Watch: "root", Kind: eventKindRecovered})
	target.fail = true
	router.remind(t.Context())
	key, _, _ := eventNotifyIdentity(Event{Watch: "root", Kind: eventKindRecovered})
	if pending := router.bursts["ops"].pending[key]; pending.record.Phase != eventNotifyPhaseRecovered {
		t.Fatal("stale reminder replaced pending recovery")
	}
	target.fail = false
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	rec, _, _ := router.load(key, "ops")
	if rec.Active {
		t.Fatal("recovery summary failed to close incident")
	}
}

func TestEventNotifierQueuedEscalationSurvivesBudgetReset(t *testing.T) {
	router, target, now := outageRouter(t, nil, 0)
	b := router.burst("ops")
	b.ordinary, b.priority = eventNotifyBurstLimit, eventNotifyPriorityLimit
	event := Event{Watch: "root", Kind: eventKindFiring, Severity: severity.Critical}
	router.deliver(t.Context(), eventNotification{Event: event})
	*now = now.Add(time.Minute)
	event.Severity = severity.Warning
	router.deliver(t.Context(), eventNotification{Event: event})
	router.remind(t.Context())
	key, _, _ := eventNotifyIdentity(event)
	rec, found, err := router.load(key, "ops")
	if err != nil || !found || rec.Severity != severity.Critical.String() || len(target.messages) != 1 {
		t.Fatalf("queued critical alert lost: record=%+v found=%t err=%v messages=%d", rec, found, err, len(target.messages))
	}
	if msg := <-target.messages; !strings.Contains(msg.Subject, "summary") || msg.Severity != severity.Critical {
		t.Fatalf("message=%+v; want queued critical summary", msg)
	}
}

// Panic mode withholds the recovery's message, not its edge: an incident left
// open would be reminded while healthy and hide the next failure as the same one.
func TestEventNotifierRecoveryDuringPanicClosesItsIncident(t *testing.T) {
	router, target, now := outageRouter(t, nil, time.Hour)
	panicking := false
	router.inPanic = func() bool { return panicking }
	healed := Event{Watch: "root", Kind: eventKindFiring, Severity: severity.Warning}
	still := Event{Watch: "data", Kind: eventKindFiring}
	router.deliver(t.Context(), eventNotification{Event: healed})
	router.deliver(t.Context(), eventNotification{Event: still})
	// An escalation still queued for the summary must not outlive its incident.
	router.burst("ops").ordinary = eventNotifyBurstLimit
	router.burst("ops").priority = eventNotifyPriorityLimit
	router.deliver(t.Context(), eventNotification{Watch: "root", Kind: eventKindFiring, Severity: severity.Error})
	drainEventNotify(target)

	panicking = true
	router.deliver(t.Context(), eventNotification{Watch: "root", Kind: eventKindRecovered})
	panicking = false
	if len(target.messages) != 0 {
		t.Fatal("panic mode delivered a recovery")
	}

	*now = now.Add(time.Hour)
	router.remind(t.Context())
	got := drainEventNotify(target)
	if len(got) != 1 || !strings.Contains(got[0].Subject, "data") {
		t.Fatalf("reminders after the panic = %v, want only the incident still open", got)
	}

	router.deliver(t.Context(), eventNotification{Event: healed})
	if got := drainEventNotify(target); len(got) != 1 {
		t.Fatalf("next failure delivered %d messages, want a new incident", len(got))
	}
}

// A recovery that could not be sent still has to reach whoever heard the
// incident, through the summary's own bounded cadence, and only then close it.
func TestEventNotifierFailedRecoveryIsRetriedBySummary(t *testing.T) {
	router, recorder, now := outageRouter(t, nil, time.Hour)
	firing := Event{Watch: "root", Kind: eventKindFiring}
	recovered := Event{Watch: "root", Kind: eventKindRecovered}
	router.deliver(t.Context(), eventNotification{Event: firing})
	drainEventNotify(recorder)
	key, _, _ := eventNotifyIdentity(recovered)

	down := &flakyNotifier{errs: []error{errors.New("rejected"), errors.New("rejected")}}
	router.Update(config.EventNotification{Targets: []string{"ops"}, RepeatInterval: time.Hour}, map[string]notify.Notifier{"ops": down})
	router.deliver(t.Context(), eventNotification{Event: recovered})
	if pending := router.bursts["ops"].pending[key]; pending.record.Phase != eventNotifyPhaseRecovered {
		t.Fatal("failed recovery was not kept for retry")
	}

	router.remind(t.Context())
	router.remind(t.Context())
	if down.calls != 2 {
		t.Fatalf("attempts within a minute = %d, want the send and one summary", down.calls)
	}

	*now = now.Add(time.Minute)
	router.remind(t.Context())
	rec, found, err := router.load(key, "ops")
	if err != nil || !found || rec.Active {
		t.Fatalf("incident after the retried recovery: %+v found=%v err=%v", rec, found, err)
	}
	*now = now.Add(2 * time.Hour)
	down.calls = 0
	router.remind(t.Context())
	if down.calls != 0 {
		t.Fatal("closed incident was reminded")
	}
}

func drainEventNotify(target *eventNotifyRecorder) []notify.Message {
	var out []notify.Message
	for len(target.messages) > 0 {
		out = append(out, <-target.messages)
	}
	return out
}

func TestSummaryWaitsForUnreadRecovery(t *testing.T) {
	store := &failingEventNotifyStore{Store: openRuleStateStore(t)}
	router, target, now := outageRouter(t, store, 0)
	router.burst("ops").ordinary = eventNotifyBurstLimit
	for _, watch := range []string{"brief", "ongoing"} {
		router.deliver(t.Context(), eventNotification{Watch: watch, Kind: eventKindFiring})
	}
	store.readErr = errors.New("receipt unavailable")
	router.deliver(t.Context(), eventNotification{Watch: "brief", Kind: eventKindRecovered})
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if len(target.messages) != 1 {
		t.Fatalf("expected a summary for the ongoing incident, got %d messages", len(target.messages))
	}
	if msg := <-target.messages; strings.Contains(msg.Body, "brief") || !strings.Contains(msg.Body, "ongoing") {
		t.Fatalf("summary reported a superseded opening: %s", msg.Body)
	}
	store.readErr = nil
	*now = now.Add(time.Minute)
	router.remind(t.Context())
	if len(target.messages) != 0 || len(router.burst("ops").pending) != 0 {
		t.Fatal("announced or retained an incident that cleared before its first delivery")
	}
}
