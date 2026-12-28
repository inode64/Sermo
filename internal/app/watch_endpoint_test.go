package app

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/notify"
	"sermo/internal/rules"
)

// endpointResults are the readings of a watched server.
var (
	endpointOK   = checks.Result{Check: "port", OK: true, Message: "connected to 192.0.2.10:443"}
	endpointDown = checks.Result{Check: "port", Unavailable: true, EndpointFailed: true, Message: "dial 192.0.2.10:443: connection refused"}
	endpointLost = checks.Result{Check: "port", Unavailable: true, Message: "lookup app.example: i/o timeout"}
)

// endpointWatch is a tcp watch with a hook and a notifier, and what it did.
type endpointWatch struct {
	*Watch
	check  *scriptedCheck
	ops    *fakeNotifier
	events []Event
	hooks  int
}

func newEndpointWatch(window rules.Rule, results ...checks.Result) *endpointWatch {
	e := &endpointWatch{check: &scriptedCheck{results: results}, ops: &fakeNotifier{name: "ops"}}
	e.Watch = &Watch{
		Name: "app-port", CheckType: checks.CheckTypeTCP, FireOnFail: true, Window: window, Check: e.check,
		Hook:      HookSpec{Command: []string{"/bin/true"}},
		Notifiers: []notify.Notifier{e.ops},
		Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error {
			e.hooks++
			return nil
		}),
		Sleep: func(time.Duration) {},
		Emit:  func(event Event) { e.events = append(e.events, event) },
	}
	return e
}

// An endpoint that is down is what the watch is there to act on: it fires once
// the failure lasts, by default a second cycle, and recovers when it answers.
func TestWatchFiresWhenItsEndpointFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window rules.Rule
		cycles int
	}{
		{name: "no window", cycles: minUnavailableCycles},
		{name: "one cycle", window: rules.Rule{For: &rules.ForWindow{Cycles: 1}}, cycles: 1},
		{name: "three cycles", window: rules.Rule{For: &rules.ForWindow{Cycles: 3}}, cycles: 3},
		{name: "two of five cycles", window: rules.Rule{Within: &rules.WithinWindow{Cycles: 5, MinMatches: 2}}, cycles: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newEndpointWatch(tc.window, endpointDown)
			for cycle := 1; cycle <= tc.cycles; cycle++ {
				if w.hooks != 0 || len(w.events) != 0 {
					t.Fatalf("acted before cycle %d: hooks=%d events=%+v", cycle, w.hooks, w.events)
				}
				w.RunCycle(t.Context())
			}
			if w.hooks != 1 || len(w.ops.msgs) != 1 || countEvents(w.events, eventKindFiring) != 1 || countEvents(w.events, eventKindError) != 0 {
				t.Fatalf("after %d cycles hooks=%d notifications=%d events=%+v, want it firing", tc.cycles, w.hooks, len(w.ops.msgs), w.events)
			}
			w.RunCycle(t.Context())
			if len(w.ops.msgs) != 1 || countEvents(w.events, eventKindFiring) != 1 {
				t.Fatalf("the same outage was announced twice: %+v", w.events)
			}
			w.check.results, w.check.calls = []checks.Result{endpointOK}, 0
			for range tc.cycles + 4 {
				w.RunCycle(t.Context())
			}
			if len(w.ops.msgs) != 2 || countEvents(w.events, eventKindRecovered) != 1 {
				t.Fatalf("notifications=%d events=%+v, want one recovery", len(w.ops.msgs), w.events)
			}
		})
	}
}

// One lost probe is a measurement that failed: nothing runs, nobody hears of it.
func TestWatchKeepsASingleEndpointFailureSilent(t *testing.T) {
	alarms := NewWatchAlarms(openRuleStateStore(t), nil)
	w := newEndpointWatch(rules.Rule{}, endpointOK, endpointDown, endpointDown, endpointOK, endpointDown, endpointOK)
	w.Alarms = alarms
	w.RunCycle(t.Context())
	w.RunCycle(t.Context()) // down even after its re-run
	w.RunCycle(t.Context())
	w.RunCycle(t.Context()) // the re-run answers
	if w.hooks != 0 || len(w.events) != 0 || len(w.ops.msgs) != 0 || alarms.status(w.Name).Active {
		t.Fatalf("hooks=%d events=%+v, want silence", w.hooks, w.events)
	}
}

// A firing watch probes a dead endpoint once per cycle: the second look only
// serves to avoid opening an incident, and it costs a whole timeout.
func TestFiringWatchProbesADeadEndpointOnce(t *testing.T) {
	w := newEndpointWatch(rules.Rule{}, endpointOK, endpointDown)
	for range 3 {
		w.RunCycle(t.Context())
	}
	if !w.firing {
		t.Fatal("the watch is not firing")
	}
	before := w.check.calls
	w.RunCycle(t.Context())
	if probes := w.check.calls - before; probes != 1 {
		t.Fatalf("a firing cycle ran %d probes, want 1", probes)
	}
}

// A server that goes from bad answers to none is the same incident: the actions
// go on without a pause and the operator's silence holds.
func TestWatchKeepsItsEpisodeWhenAFailingServerStopsAnswering(t *testing.T) {
	refused := checks.Result{Check: "port", Message: "status 503 (want 200)"}
	w := newEndpointWatch(rules.Rule{}, refused, endpointDown)
	w.Alarms = NewWatchAlarms(openRuleStateStore(t), nil)
	w.RunCycle(t.Context())
	silenceAlarm(t, w.Alarms, w.Name)
	w.RunCycle(t.Context())
	if w.hooks != 2 || countEvents(w.events, eventKindFiring) != 1 || !w.Alarms.status(w.Name).Silenced {
		t.Fatalf("hooks=%d events=%+v alarm=%+v, want the same silenced episode", w.hooks, w.events, w.Alarms.status(w.Name))
	}
}

// The endpoint not answering and this host failing to look are two incidents:
// the second one neither runs the hook nor closes the first.
func TestWatchTellsAFailedEndpointFromALostReading(t *testing.T) {
	w := newEndpointWatch(rules.Rule{}, endpointLost)
	w.RunCycle(t.Context())
	w.RunCycle(t.Context())
	if w.hooks != 0 || len(w.ops.msgs) != 0 || countEvents(w.events, eventKindError) != 1 {
		t.Fatalf("hooks=%d events=%+v, want only the error of a reading this host could not make", w.hooks, w.events)
	}
	w.check.results, w.check.calls = []checks.Result{endpointDown}, 0
	w.RunCycle(t.Context())
	want := []string{eventKindError, eventKindRecovered, eventKindFiring, eventKindHook}
	if got := kinds(w.events); w.hooks != 1 || !slices.Equal(got[:min(len(got), len(want))], want) {
		t.Fatalf("hooks=%d events=%v, want %v", w.hooks, got, want)
	}
	w.check.results, w.check.calls = []checks.Result{endpointLost}, 0
	w.RunCycle(t.Context())
	if w.hooks != 1 || !w.firing {
		t.Fatalf("hooks=%d firing=%v, want the episode open and no action on a lost reading", w.hooks, w.firing)
	}
}

// The state an earlier version stored for an endpoint that was already down says
// "unavailable": that incident closes and the watch fires, once.
func TestWatchFiresAfterARestartWithAStoredUnavailability(t *testing.T) {
	store := openRuleStateStore(t)
	before := newEndpointWatch(rules.Rule{}, endpointLost)
	before.StateStore = store
	before.RunCycle(t.Context())
	before.RunCycle(t.Context())

	after := newEndpointWatch(rules.Rule{}, endpointDown)
	after.StateStore = store
	for range 3 {
		after.RunCycle(t.Context())
	}
	if got := strings.Join(kinds(after.events), ","); !strings.HasPrefix(got, eventKindRecovered+","+eventKindFiring) ||
		countEvents(after.events, eventKindFiring) != 1 || len(after.ops.msgs) != 1 {
		t.Fatalf("events = %s, notifications = %d, want the old incident closed and one firing", got, len(after.ops.msgs))
	}
}

// A reload in the middle of the outage neither forgets the cycle already seen
// nor announces a firing episode again.
func TestReloadKeepsAnEndpointFailure(t *testing.T) {
	w := newEndpointWatch(rules.Rule{}, endpointDown)
	w.RunCycle(t.Context())
	next := newEndpointWatch(rules.Rule{}, endpointDown)
	applyWatchState([]*Watch{next.Watch}, captureWatchState([]*Watch{w.Watch}))
	next.RunCycle(t.Context())
	if countEvents(next.events, eventKindFiring) != 1 {
		t.Fatalf("events = %+v, want it firing at the second cycle of the outage", next.events)
	}
	last := newEndpointWatch(rules.Rule{}, endpointDown)
	applyWatchState([]*Watch{last.Watch}, captureWatchState([]*Watch{next.Watch}))
	last.RunCycle(t.Context())
	if countEvents(last.events, eventKindFiring) != 0 || len(last.ops.msgs) != 0 {
		t.Fatalf("events = %+v, want the open episode kept", last.events)
	}
}

// The cycles a server did not answer are the downtime its series exists for.
func TestWatchRecordsDowntimeWhenItsEndpointFails(t *testing.T) {
	w, got := recordingWatch(t, checks.CheckTypeTCP, endpointDown)
	w.FireOnFail = true
	for range 3 {
		w.RunCycle(t.Context())
	}
	if len(*got) != 2 || (*got)[0].up || (*got)[1].up {
		t.Fatalf("samples = %+v, want two down ones: the first cycle was not confirmed", *got)
	}
}
