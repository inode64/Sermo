package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/rules"
	"sermo/internal/severity"
	"sermo/internal/state"
)

type eventNotifyRecorder struct {
	messages chan notify.Message
}

func (n *eventNotifyRecorder) Name() string { return "ops" }
func (n *eventNotifyRecorder) Type() string { return notify.TypeSlack }
func (n *eventNotifyRecorder) Send(_ context.Context, msg notify.Message) error {
	n.messages <- msg
	return nil
}

func TestEventNotifierRoutesAllTargetsDespiteDryRun(t *testing.T) {
	recorder := &eventNotifyRecorder{messages: make(chan notify.Message, 5)}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := NewEventNotifier("host-a", logger, nil, nil)
	router.Update(config.EventNotification{Targets: []string{"ops"}}, map[string]notify.Notifier{"ops": recorder})
	ctx := t.Context()
	go router.Run(ctx)
	service := &Worker{Service: "apache", DryRun: true, Emit: router.Emit}
	watch := &Watch{Name: "storage-root", DryRun: true, Emit: router.Emit}
	service.emit(Event{Kind: eventKindFiring, Message: "connection refused"})
	watch.emit(Event{Watch: watch.Name, Kind: eventKindFiring, Severity: severity.Warning, Message: "space low"})
	watch.emit(Event{Watch: watch.Name, Kind: eventKindRecovered, Message: "space available"})
	service.emit(Event{Kind: eventKindAlert, Rule: "latency", Message: "slow"})
	service.emit(Event{Kind: eventKindDryRun, Rule: "repair", Action: "restart", Message: "would restart"})
	for _, want := range []string{"[sermo] host-a apache: firing", "[sermo][warning] host-a storage-root: firing", "storage-root: recovered", "apache: alert", "apache: dry-run"} {
		select {
		case msg := <-recorder.messages:
			if !strings.Contains(msg.Subject, want) {
				t.Fatalf("subject = %q, want %q", msg.Subject, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("notification %q not delivered", want)
		}
	}
}

func TestEventNotifierIncludesAutomaticRemediationOutcomesOnly(t *testing.T) {
	for _, e := range []Event{
		{Service: "apache", Kind: eventKindDryRun, Rule: "repair", Action: "restart"},
		{Service: "apache", Kind: eventKindSuppressed, Rule: "repair", Action: "restart"},
		{Service: "apache", Kind: eventKindAction, Rule: "repair", Action: "restart"},
	} {
		if !eventNeedsNotification(e) {
			t.Errorf("automatic remediation event omitted: %+v", e)
		}
	}
	for _, e := range []Event{
		{Service: "apache", Kind: eventKindAction, Action: "restart"},
		{Watch: "disk", Kind: eventKindDryRun, Message: "would expand"},
		{Service: "apache", Kind: eventKindSuppressed, Action: "restart"},
	} {
		if eventNeedsNotification(e) {
			t.Errorf("non-rule event was routed: %+v", e)
		}
	}
}

func TestEventNotifierSkipsRoutineAndPanicEvents(t *testing.T) {
	recorder := &eventNotifyRecorder{messages: make(chan notify.Message, 1)}
	router := NewEventNotifier("host-a", slog.New(slog.NewTextHandler(io.Discard, nil)), func() bool { return true }, nil)
	router.Update(config.EventNotification{Targets: []string{"ops"}}, map[string]notify.Notifier{"ops": recorder})
	router.Emit(Event{Watch: "storage-root", Kind: eventKindAction, Message: "routine"})
	router.Emit(Event{Watch: "storage-root", Kind: eventKindFiring, Message: "space low"})
	ctx := t.Context()
	go router.Run(ctx)
	select {
	case msg := <-recorder.messages:
		t.Fatalf("unexpected message: %+v", msg)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestEventNotifierQueueDoesNotBlockMonitoring(t *testing.T) {
	router := NewEventNotifier("host-a", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	router.Update(config.EventNotification{Targets: []string{"ops"}}, map[string]notify.Notifier{"ops": &eventNotifyRecorder{messages: make(chan notify.Message)}})
	for range eventNotifyQueueSize + 1 {
		router.Emit(Event{Service: "apache", Kind: eventKindFiring})
	}
}

func TestEventNotifierPersistsIncidentEdgesAndReminds(t *testing.T) {
	store, err := state.OpenContextWith(t.Context(), filepath.Join(t.TempDir(), state.Filename), state.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	recorder := &eventNotifyRecorder{messages: make(chan notify.Message, 10)}
	configured := map[string]notify.Notifier{"ops": recorder}
	policy := config.EventNotification{Targets: []string{"ops"}, RepeatInterval: 24 * time.Hour}
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	newRouter := func() *EventNotifier {
		router := NewEventNotifier("host-a", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, store)
		router.now = func() time.Time { return now }
		router.Update(policy, configured)
		return router
	}
	router := newRouter()
	event := Event{Watch: "security-user-postgres", Kind: eventKindFiring, Message: "pid 1: unresolved"}
	router.deliver(t.Context(), eventNotification{Event: event})
	event.Message = "pid 2: unresolved"
	router.deliver(t.Context(), eventNotification{Event: event})
	if got := len(recorder.messages); got != 1 {
		t.Fatalf("PID-level events delivered %d times, want once", got)
	}
	router = newRouter() // same store, new daemon instance
	router.deliver(t.Context(), eventNotification{Event: event})
	if got := len(recorder.messages); got != 1 {
		t.Fatalf("restart repeated open incident: %d messages", got)
	}
	now = now.Add(24 * time.Hour)
	router.remind(t.Context())
	if got := len(recorder.messages); got != 2 {
		t.Fatalf("daily reminder count = %d, want 2", got)
	}
	<-recorder.messages
	if msg := <-recorder.messages; !strings.Contains(msg.Subject, "continues") {
		t.Fatalf("reminder subject = %q", msg.Subject)
	}
	router.deliver(t.Context(), eventNotification{Watch: event.Watch, Kind: eventKindRecovered, Message: "no violations"})
	router.deliver(t.Context(), eventNotification{Watch: event.Watch, Kind: eventKindRecovered, Message: "no violations"})
	if got := len(recorder.messages); got != 1 {
		t.Fatalf("recovery messages = %d, want once", got)
	}
	router.deliver(t.Context(), eventNotification{Event: event})
	if got := len(recorder.messages); got != 2 {
		t.Fatalf("new episode did not alert: %d messages", got)
	}
}

func TestEventNotifierSeparatesChecksAndPacesErrors(t *testing.T) {
	recorder := &eventNotifyRecorder{messages: make(chan notify.Message, 10)}
	router := NewEventNotifier("host-a", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	router.Update(config.EventNotification{Targets: []string{"ops"}}, map[string]notify.Notifier{"ops": recorder})
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	router.now = func() time.Time { return now }
	for _, check := range []string{"http", "disk"} {
		router.deliver(t.Context(), eventNotification{Service: "apache", Check: check, Kind: eventKindFiring})
	}
	if got := len(recorder.messages); got != 2 {
		t.Fatalf("independent checks delivered %d times, want 2", got)
	}
	errEvent := Event{Service: "apache", Rule: "repair", Kind: eventKindError, Message: "exit 1"}
	router.deliver(t.Context(), eventNotification{Event: errEvent})
	errEvent.Message = "exit 2"
	router.deliver(t.Context(), eventNotification{Event: errEvent})
	if got := len(recorder.messages); got != 3 {
		t.Fatalf("repeated error delivered %d times, want 3 total", got)
	}
	now = now.Add(24 * time.Hour)
	router.deliver(t.Context(), eventNotification{Event: errEvent})
	if got := len(recorder.messages); got != 4 {
		t.Fatalf("daily error delivered %d times, want 4 total", got)
	}
}

func TestEventNotifierPreflightRefusalEpisode(t *testing.T) {
	recorder := &eventNotifyRecorder{messages: make(chan notify.Message, 10)}
	router := NewEventNotifier("host", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	router.Update(config.EventNotification{Targets: []string{"ops"}}, map[string]notify.Notifier{"ops": recorder})
	e := Event{Kind: eventKindError, Service: "web", Rule: "repair", Action: "restart", Status: string(operation.ResultPreflightFailed)}
	for _, reason := range []string{"2026-11-18T10:02:00Z [pid 100] missing library", "2026-11-18T10:03:00Z [pid 160] missing library", "invalid config"} {
		e.Message = reason
		router.deliver(t.Context(), eventNotification{Event: e})
	}
	router.deliver(t.Context(), eventNotification{Kind: eventKindRecovered, Service: e.Service, Rule: e.Rule})
	router.deliver(t.Context(), eventNotification{Event: e})
	if got := len(recorder.messages); got != 4 {
		t.Fatalf("sent %d messages, want the first refusal, new cause, recovery and recurrence", got)
	}
}

func TestPreflightReceiptFromOlderVersion(t *testing.T) {
	store := openRuleStateStore(t)
	router, target, _ := outageRouter(t, store, 0)
	e := eventNotification{Kind: eventKindError, Service: "web", Rule: "repair", Status: string(operation.ResultPreflightFailed), Message: "pid=200: config invalid at line 15"}
	rec := eventNotifyRecord(e, "ops", notify.Message{Severity: e.level()})
	rec.Phase = eventKindError + ":pid=100: config invalid at line 15"
	if err := store.SetEventNotifyState(rec); err != nil {
		t.Fatal(err)
	}
	router.deliver(t.Context(), e)
	if len(target.messages) != 0 {
		t.Fatal("upgrade repeated an already announced refusal")
	}
	e.Message = "pid=300: config invalid at line 25"
	router.deliver(t.Context(), e)
	if len(target.messages) != 1 {
		t.Fatal("a different configuration line must open a new refusal phase")
	}
}

func TestEventNotifierSendsEveryOneShotNoticeWithoutReminders(t *testing.T) {
	recorder := &eventNotifyRecorder{messages: make(chan notify.Message, 10)}
	router := NewEventNotifier("host-a", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	router.Update(config.EventNotification{Targets: []string{"ops"}, RepeatInterval: time.Hour}, map[string]notify.Notifier{"ops": recorder})
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	router.now = func() time.Time { return now }
	var reclaims []Event
	reclaim := operationLockReclaimEvent(func(e Event) { reclaims = append(reclaims, e) })
	reclaim("nginx", "expired")
	reclaim("nginx", "dead owner")
	notices := []Event{
		{Service: "nginx", Kind: eventKindAlert, Rule: restartNoticeRule, Message: "nginx restarted (pid 10)", Notice: true},
		{Service: "nginx", Kind: eventKindAlert, Rule: restartNoticeRule, Message: "nginx restarted (pid 20)", Notice: true},
	}
	notices = append(notices, reclaims...)
	for _, e := range notices {
		router.deliver(t.Context(), eventNotification{Event: e})
		now = now.Add(10 * time.Minute)
	}
	if got := len(recorder.messages); got != len(notices) {
		t.Fatalf("one-shot notices delivered %d times, want %d", got, len(notices))
	}
	for range notices {
		<-recorder.messages
	}
	now = now.Add(3 * time.Hour)
	router.remind(t.Context())
	if got := len(recorder.messages); got != 0 {
		t.Fatalf("one-shot notices were reminded %d times, want none", got)
	}
}

func TestEventNotifierRemediationEpisodesRealertAfterRecovery(t *testing.T) {
	recorder := &eventNotifyRecorder{messages: make(chan notify.Message, 10)}
	router := NewEventNotifier("host-a", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	router.Update(config.EventNotification{Targets: []string{"ops"}}, map[string]notify.Notifier{"ops": recorder})
	h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
	w := h.worker(remediationTree("restart-if-down", "http", "restart"), rules.Policy{Cooldown: time.Minute}, nil)
	now := t0
	w.Now = func() time.Time { return now }
	for _, failing := range []bool{true, false, true} {
		h.cache = map[string]checks.Result{"http": {Check: "http", OK: !failing}}
		w.RunCycle(context.Background())
		now = now.Add(2 * time.Minute)
	}
	for _, e := range h.events {
		router.deliver(t.Context(), eventNotification{Event: e})
	}
	want := []string{"web: action", "web: recovered", "web: action"}
	if got := len(recorder.messages); got != len(want) {
		t.Fatalf("remediation episodes delivered %d messages, want %d (events %+v)", got, len(want), h.events)
	}
	for _, subject := range want {
		if msg := <-recorder.messages; !strings.Contains(msg.Subject, subject) {
			t.Fatalf("subject = %q, want %q", msg.Subject, subject)
		}
	}
}

func TestEventNotifierAvailabilityRecoveryKeepsFiringIncidentOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := &eventNotifyRecorder{messages: make(chan notify.Message, 10)}
		router := NewEventNotifier("host-a", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
		router.Update(config.EventNotification{Targets: []string{"ops"}, RepeatInterval: time.Hour}, map[string]notify.Notifier{"ops": recorder})
		now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
		router.now = func() time.Time { return now }
		failing := checks.Result{Check: "scripted", OK: false, Message: "connection refused"}
		unavailable := checks.Result{Check: "scripted", Unavailable: true, Message: "probe timed out"}
		var events []Event
		w := &Watch{
			Name:       "api",
			Check:      &scriptedCheck{results: []checks.Result{failing, unavailable, failing}},
			FireOnFail: true,
			Emit:       func(e Event) { events = append(events, e) },
		}
		for range 3 {
			w.RunCycle(context.Background())
		}
		for _, e := range events {
			router.deliver(t.Context(), eventNotification{Event: e})
		}
		for len(recorder.messages) > 0 {
			msg := <-recorder.messages
			if strings.Contains(msg.Subject, eventKindRecovered) && !strings.Contains(msg.Body, "check: "+watchAvailabilityCheck) {
				t.Fatalf("availability recovery announced the open firing incident as recovered: %q (events %+v)", msg.Subject, events)
			}
		}
		now = now.Add(time.Hour)
		router.remind(t.Context())
		if got := len(recorder.messages); got != 1 {
			t.Fatalf("open firing incident reminders = %d, want 1 (events %+v)", got, events)
		}
	})
}

// An unavailable check has a recovery edge at every grade. Keying its error as
// a paced operational error dropped the recovery of an error-grade watch and
// silenced its next episode, while an advisory watch reported both.
func TestEventNotifierAvailabilityEpisodesCloseAtEveryGrade(t *testing.T) {
	for _, level := range []severity.Level{severity.Warning, severity.Error, severity.Critical} {
		t.Run(level.String(), func(t *testing.T) {
			router, target, now := outageRouter(t, nil, 0)
			good := checks.Result{Check: "scripted", OK: true, Message: "up"}
			gone := checks.Result{Check: "scripted", Unavailable: true, Message: "lookup timeout"}
			w := &Watch{
				Name: "api", Severity: level, FireOnFail: true, Sleep: func(time.Duration) {},
				// Each episode is two cycles without a reading, each confirmed by
				// its re-run: one such cycle alone is a failed measurement.
				Check: &scriptedCheck{results: []checks.Result{good, gone, gone, gone, gone, good, gone, gone, gone, gone, good}},
				Emit: func(e Event) {
					router.deliver(t.Context(), eventNotification{Event: e})
					*now = now.Add(time.Minute)
				},
			}
			for range 7 {
				w.RunCycle(context.Background())
			}
			var kinds []string
			for _, msg := range drainEventNotify(target) {
				kinds = append(kinds, msg.Fields[sermoEnvEvent])
			}
			want := []string{eventKindError, eventKindRecovered, eventKindError, eventKindRecovered}
			if !slices.Equal(kinds, want) {
				t.Fatalf("delivered %v, want %v", kinds, want)
			}
		})
	}
}

// The metrics of a net, icmp or swap watch fire and clear independently. Sharing
// one incident let one metric's recovery close the episode of another that was
// still firing, and held the second metric's own opening.
func TestEventNotifierKeepsTheMetricsOfAWatchApart(t *testing.T) {
	router, target, now := outageRouter(t, nil, time.Hour)
	emit := func(e Event) { router.deliver(t.Context(), eventNotification{Event: e}) }
	breach := checks.Result{Check: "gw", OK: true, Message: "breach"}
	clear := checks.Result{Check: "gw", OK: false, Message: "clear"}
	loss := &Watch{Name: "gw", StateSlot: "metric:loss", Emit: emit, Check: &scriptedCheck{results: []checks.Result{breach, breach, clear}}}
	latency := &Watch{Name: "gw", StateSlot: "metric:latency", Emit: emit, Check: &scriptedCheck{results: []checks.Result{breach, clear, clear}}}
	kinds := func() []string {
		var out []string
		for _, msg := range drainEventNotify(target) {
			out = append(out, msg.Fields[sermoEnvEvent])
		}
		return out
	}
	cycle := func() {
		loss.RunCycle(context.Background())
		latency.RunCycle(context.Background())
	}

	cycle()
	if got := kinds(); !slices.Equal(got, []string{eventKindFiring, eventKindFiring}) {
		t.Fatalf("both metrics firing delivered %v, want one opening each", got)
	}
	cycle()
	if got := kinds(); !slices.Equal(got, []string{eventKindRecovered}) {
		t.Fatalf("one metric clearing delivered %v, want its recovery", got)
	}
	*now = now.Add(time.Hour)
	router.remind(t.Context())
	if got := drainEventNotify(target); len(got) != 1 {
		t.Fatalf("reminders = %d, want the metric still firing", len(got))
	}
	cycle()
	if got := kinds(); !slices.Equal(got, []string{eventKindRecovered}) {
		t.Fatalf("last metric clearing delivered %v, want its recovery", got)
	}
}

// A metric's incident is closed only by that metric's watch, so an open one under
// a removed metric, or under the key shared before metrics were kept apart, has
// nothing left to close it.
func TestEventNotifierRetainMetricIncidents(t *testing.T) {
	router, target, now := outageRouter(t, nil, time.Hour)
	for _, e := range []Event{
		{Watch: "gw", slot: "metric:loss", Kind: eventKindFiring, Message: "kept metric"},
		{Watch: "gw", slot: "metric:loss", Check: watchAvailabilityCheck, Kind: eventKindError, Severity: severity.Warning, Message: "kept availability"},
		{Watch: "gw", slot: "metric:latency", Kind: eventKindFiring},
		{Watch: "gw", Kind: eventKindFiring},
		{Watch: "gw", Check: watchAvailabilityCheck, Kind: eventKindError, Severity: severity.Warning},
	} {
		router.deliver(t.Context(), eventNotification{Event: e})
	}
	drainEventNotify(target)

	router.Retain(eventNotifyScopeOf(nil, []*Watch{{Name: "gw", StateSlot: "metric:loss"}}))
	*now = now.Add(time.Hour)
	router.remind(t.Context())

	var got []string
	for _, msg := range drainEventNotify(target) {
		got = append(got, msg.Body)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"check: availability\nmessage: kept availability", "message: kept metric"}) {
		t.Fatalf("reminders = %q, want only the configured metric's incidents", got)
	}
}

// A reload that removes or renames the entity behind an open incident leaves
// nothing that can ever emit its recovery, so the incident must not be
// reminded forever.
func TestEventNotifierRetainDropsIncidentsNoTargetCanClose(t *testing.T) {
	store, err := state.OpenContextWith(t.Context(), filepath.Join(t.TempDir(), state.Filename), state.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	recorder := &eventNotifyRecorder{messages: make(chan notify.Message, 20)}
	router := NewEventNotifier("host-a", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, store)
	router.Update(config.EventNotification{Targets: []string{"ops"}, RepeatInterval: time.Hour}, map[string]notify.Notifier{"ops": recorder})
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	router.now = func() time.Time { return now }
	for _, e := range []Event{
		{Service: "web", Check: "http", Kind: eventKindFiring, Message: "kept check"},
		{Service: "web", Check: "renamed-check", Kind: eventKindFiring},
		{Service: "web", Rule: "repair", Action: "restart", Kind: eventKindAction, Message: "kept rule"},
		{Service: "web", Rule: "renamed-rule", Kind: eventKindAlert},
		{Service: "web", Kind: eventKindAlert, Message: "legacy lock reclaim row"},
		{Service: "removed", Check: "http", Kind: eventKindFiring},
		{Watch: "disk", Kind: eventKindFiring, Message: "kept watch"},
		{Watch: "old-watch", Kind: eventKindFiring},
		{App: "salt-minion", Kind: eventKindFiring, Message: "kept app"},
		{App: "removed-app", Kind: eventKindFiring},
		{Kind: eventKindFiring, Message: "daemon incident"},
	} {
		router.deliver(t.Context(), eventNotification{Event: e})
	}
	for len(recorder.messages) > 0 {
		<-recorder.messages
	}

	workers := []*Worker{{
		Service:    "web",
		Rules:      []rules.Rule{{Name: "repair"}},
		checkNames: map[string]bool{"http": true},
	}}
	watches := []*Watch{{Name: "disk"}, {Name: "salt-minion-version", App: "salt-minion"}}
	router.Retain(eventNotifyScopeOf(workers, watches))

	now = now.Add(time.Hour)
	router.remind(t.Context())
	var got []string
	for len(recorder.messages) > 0 {
		msg := <-recorder.messages
		got = append(got, msg.Body)
	}
	want := []string{"message: kept check", "message: kept rule", "message: kept watch", "message: kept app", "message: daemon incident"}
	if len(got) != len(want) {
		t.Fatalf("reminders = %q, want only the incidents the running targets can still close (%d)", got, len(want))
	}
	for _, body := range want {
		if !slices.ContainsFunc(got, func(g string) bool { return strings.Contains(g, body) }) {
			t.Fatalf("reminders = %q, missing %q", got, body)
		}
	}
}

type flakyNotifier struct {
	errs  []error
	calls int
}

func (n *flakyNotifier) Name() string { return "ops" }
func (n *flakyNotifier) Type() string { return notify.TypeSlack }
func (n *flakyNotifier) Send(context.Context, notify.Message) error {
	n.calls++
	if n.calls <= len(n.errs) {
		return n.errs[n.calls-1]
	}
	return nil
}

func TestEventNotifierRetriesOnlyTemporaryFailures(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	lookup := notify.Temporary(errors.New("lookup hooks.slack.com: server misbehaving"))
	for _, tc := range []struct {
		name      string
		errs      []error
		wantCalls int
		wantErr   bool
	}{
		{"recovers after a lookup failure", []error{lookup}, 2, false},
		{"gives up after the last retry", []error{lookup, lookup, lookup}, 3, true},
		{"does not retry a rejection", []error{errors.New("slack webhook returned 404")}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &flakyNotifier{errs: tc.errs}
			router := NewEventNotifier("host-a", logger, nil, nil)
			var slept []time.Duration
			router.sleep = func(d time.Duration) { slept = append(slept, d) }
			err := router.sendWithRetry(t.Context(), target, notify.Message{Subject: "x"}, nil)
			if (err != nil) != tc.wantErr || target.calls != tc.wantCalls || len(slept) != tc.wantCalls-1 {
				t.Fatalf("err=%v calls=%d slept=%v", err, target.calls, slept)
			}
		})
	}
}

func TestServicePauseWithholdsIncidentReminders(t *testing.T) {
	store := &failingEventNotifyStore{Store: openRuleStateStore(t)}
	router, target, at := outageRouter(t, store, time.Minute)
	paused := false
	w := &Worker{Service: "web", IsPaused: func() bool { return paused }, checkNames: map[string]bool{"http": true}}
	router.Retain(eventNotifyScopeOf([]*Worker{w}, nil))
	event := eventNotification{Service: "web", Check: "http", Kind: eventKindFiring}
	router.deliver(t.Context(), event)
	paused = true
	*at = at.Add(time.Hour)
	router.remind(t.Context())
	if len(target.messages) != 1 {
		t.Fatal("a paused service sent a reminder")
	}
	paused = false
	event.Kind = eventKindRecovered
	router.deliver(t.Context(), event)
	router.remind(t.Context())
	if len(target.messages) != 2 {
		t.Fatal("recovery should close the original receipt")
	}
}

func TestWatchPauseWithholdsIncidentReminders(t *testing.T) {
	store := &failingEventNotifyStore{Store: openRuleStateStore(t)}
	router, target, at := outageRouter(t, store, time.Minute)
	monitor := newFakeStore()
	w := &Watch{Name: "worker:progress", IsPaused: monitorPaused(monitor, watchMonitorKeys("worker:progress")...)}
	router.Retain(eventNotifyScopeOf(nil, []*Watch{w}))
	event := eventNotification{Watch: w.Name, Kind: eventKindFiring}
	router.deliver(t.Context(), event)
	monitor.active["worker"] = false
	*at = at.Add(time.Hour)
	router.remind(t.Context())
	if len(target.messages) != 1 {
		t.Fatal("a watch of a paused service sent a reminder")
	}
	monitor.active["worker"] = true
	monitor.active[WatchMonitorKey(w.Name)] = false
	router.remind(t.Context())
	if len(target.messages) != 1 {
		t.Fatal("a paused watch sent a reminder")
	}
	monitor.active[WatchMonitorKey(w.Name)] = true
	event.Kind = eventKindRecovered
	router.deliver(t.Context(), event)
	if len(target.messages) != 2 {
		t.Fatal("recovery should close the original receipt")
	}
}
