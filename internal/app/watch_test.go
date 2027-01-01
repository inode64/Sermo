package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/emission"
	"sermo/internal/execx/execxtest"
	"sermo/internal/mountctl"
	"sermo/internal/notify"
	"sermo/internal/rules"
	"sermo/internal/state"
	"sermo/internal/volume"
)

// stubCheck returns a fixed result for the watch cycle tests.
type stubCheck struct {
	name string
	ok   bool
	data map[string]any
}

func (c stubCheck) Name() string { return c.name }
func (c stubCheck) Run(context.Context) checks.Result {
	return checks.Result{Check: c.name, OK: c.ok, Data: c.data}
}

type countingCheck struct {
	calls int
}

func (c *countingCheck) Name() string { return "counting" }
func (c *countingCheck) Run(context.Context) checks.Result {
	c.calls++
	return checks.Result{Check: "counting", OK: true}
}

type scriptedCheck struct {
	results []checks.Result
	calls   int
}

type panickingWatchCheck struct{}

type cancellingWatchCheck struct {
	cancel context.CancelFunc
}

func (c cancellingWatchCheck) Name() string { return "cancelled" }
func (c cancellingWatchCheck) Run(context.Context) checks.Result {
	c.cancel()
	return checks.Result{Check: "cancelled", Message: "error: cancelled"}
}

func (panickingWatchCheck) Name() string { return "panic-probe" }
func (panickingWatchCheck) Run(context.Context) checks.Result {
	panic("bad probe response")
}

func (c *scriptedCheck) Name() string { return "scripted" }
func (c *scriptedCheck) Run(context.Context) checks.Result {
	if c.calls >= len(c.results) {
		c.calls++
		return c.results[len(c.results)-1]
	}
	res := c.results[c.calls]
	c.calls++
	return res
}

func TestWatchPausedSkipsCheck(t *testing.T) {
	check := &countingCheck{}
	w := &Watch{
		Name:     "storage-root",
		Check:    check,
		IsPaused: func() bool { return true },
	}
	w.RunCycle(context.Background())
	if check.calls != 0 {
		t.Fatalf("paused watch ran check %d times", check.calls)
	}
}

func TestWatchCancelledCyclePublishesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var published int
	var events []Event
	w := &Watch{
		Name:       "app-monitor",
		App:        "salt-minion",
		Check:      cancellingWatchCheck{cancel: cancel},
		FireOnFail: true,
		Publish:    func(string, string, checks.Result) { published++ },
		Emit:       func(event Event) { events = append(events, event) },
	}

	w.RunCycle(ctx)

	if published != 0 || len(events) != 0 {
		t.Fatalf("cancelled cycle published %d snapshot(s) and events %+v", published, events)
	}
}

func TestWatchPublishesResultSnapshot(t *testing.T) {
	snapshots := NewWatchSnapshots()
	w := &Watch{
		Name:      "disk",
		CheckType: checks.CheckTypeHdparm,
		Check: stubCheck{name: "disk", ok: false, data: map[string]any{
			checks.DataKeyDevice: "/dev/sda",
			"read":               500.0,
		}},
		Publish: publishWatchSnapshots(snapshots, ""),
	}

	w.RunCycle(context.Background())

	got := snapshots.Get("disk", checks.CheckTypeHdparm)
	if len(got) != 1 || got[0].Data["read"] != 500.0 {
		t.Fatalf("published snapshot = %+v, want hdparm reading", got)
	}
}

func TestWatchPublishesUnavailableResultWhenCheckPanics(t *testing.T) {
	var published checks.Result
	w := &Watch{
		Name:      "panic-watch",
		CheckType: checks.CheckTypeCommand,
		Check:     panickingWatchCheck{},
		Publish: func(_, _ string, result checks.Result) {
			published = result
		},
	}

	w.RunCycle(context.Background())

	if published.Check != "panic-probe" || !published.Unavailable {
		t.Fatalf("published result = %+v, want unavailable panic result", published)
	}
	if !strings.Contains(published.Message, "bad probe response") {
		t.Fatalf("published message = %q, want recovered panic", published.Message)
	}
}

func TestWatchUnavailableEmitsOneErrorAndNeverRunsActions(t *testing.T) {
	check := &scriptedCheck{results: []checks.Result{
		{Check: "http", Unavailable: true, Message: "lookup app.example: i/o timeout"},
		{Check: "http", Unavailable: true, Message: "lookup app.example: i/o timeout"},
		{Check: "http", OK: true, Message: "status 200"},
	}}
	var events []Event
	var hooks int
	w := &Watch{
		Name: "http", CheckType: checks.CheckTypeHTTP, Check: check, FireOnFail: true,
		Hook: HookSpec{Command: []string{"/bin/true"}},
		Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error {
			hooks++
			return nil
		}),
		Emit: func(event Event) { events = append(events, event) },
	}

	w.RunCycle(context.Background())
	w.RunCycle(context.Background())
	w.RunCycle(context.Background())

	if hooks != 0 {
		t.Fatalf("unavailable watch ran %d hooks, want none", hooks)
	}
	if len(events) != 2 || events[0].Kind != eventKindError || events[1].Kind != eventKindRecovered {
		t.Fatalf("events = %+v, want one error and one recovery", events)
	}
}

// A health command a signal killed is a failing check, not a missing reading:
// the watch runs its actions, and no availability edge hides the incident.
func TestWatchRunsActionsForACommandKilledBySignal(t *testing.T) {
	check := &scriptedCheck{results: []checks.Result{
		{Check: "app", Unavailable: true, Died: true, Message: "killed by signal 11 (segmentation fault)"},
	}}
	var events []Event
	var hooks int
	w := &Watch{
		Name: "app", CheckType: checks.CheckTypeCommand, Check: check, FireOnFail: true,
		Hook: HookSpec{Command: []string{"/bin/true"}},
		Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error {
			hooks++
			return nil
		}),
		Emit: func(event Event) { events = append(events, event) },
	}

	w.RunCycle(context.Background())

	if hooks != 1 {
		t.Fatalf("watch ran %d hooks, want 1", hooks)
	}
	for _, event := range events {
		if event.Check == watchAvailabilityCheck {
			t.Fatalf("event %+v reads the crash as an unavailable probe", event)
		}
	}
}

func TestWatchFiresHookWhenConditionTrue(t *testing.T) {
	var calls int
	var env map[string]string
	w := &Watch{
		Name:      "storage-root",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/", "used_pct": 92.0}},
		Hook:      HookSpec{Command: []string{"/bin/true"}},
		Runner: HookRunnerFunc(func(_ context.Context, _ []string, e map[string]string, _ time.Duration) error {
			calls++
			env = e
			return nil
		}),
	}
	w.RunCycle(context.Background())
	if calls != 1 {
		t.Fatalf("expected hook to fire once, got %d", calls)
	}
	if env["SERMO_WATCH"] != "storage-root" || env["SERMO_PATH"] != "/" || env["SERMO_CHECK_TYPE"] != "storage" {
		t.Fatalf("unexpected env: %v", env)
	}
}

func TestWatchHookFailureMessage(t *testing.T) {
	tests := []struct {
		name    string
		message string
		want    string
	}{
		{name: "includes watch message", message: "storage / is 92% used", want: "storage / is 92% used: run hook: context deadline exceeded"},
		{name: "empty watch message", want: "run hook: context deadline exceeded"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var events []Event
			w := &Watch{
				Name:      "storage-root",
				CheckType: checks.CheckTypeStorage,
				Check: &scriptedCheck{results: []checks.Result{{
					Check: checks.CheckTypeStorage, OK: true, Message: tt.message,
				}}},
				Hook: HookSpec{Command: []string{"/bin/false"}},
				Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error {
					return context.DeadlineExceeded
				}),
				Emit: func(event Event) { events = append(events, event) },
			}

			w.RunCycle(context.Background())

			var got string
			for _, event := range events {
				if event.Kind == eventKindHookFail {
					got = event.Message
				}
			}
			if got != tt.want {
				t.Fatalf("hook failure = %q, want %q; events = %+v", got, tt.want, events)
			}
		})
	}
}

func TestWatchWithoutHookEmitsNoHookCompletion(t *testing.T) {
	var events []Event
	w := &Watch{
		Name:  "storage-root",
		Check: stubCheck{name: checks.CheckTypeStorage, ok: true},
		Emit:  func(event Event) { events = append(events, event) },
	}

	w.RunCycle(context.Background())

	if hasEventKind(events, eventKindHook) || hasEventKind(events, eventKindHookFail) {
		t.Fatalf("events = %+v, want no hook completion without a command", events)
	}
}

func TestWatchPanicSuppressesHookButStillFires(t *testing.T) {
	var calls int
	var events []Event
	w := &Watch{
		Name:      "storage-root",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/", "used_pct": 92.0}},
		Hook:      HookSpec{Command: []string{"/bin/true"}},
		Runner: HookRunnerFunc(func(_ context.Context, _ []string, _ map[string]string, _ time.Duration) error {
			calls++
			return nil
		}),
		InPanic: func() bool { return true },
		Emit:    func(e Event) { events = append(events, e) },
	}
	w.RunCycle(context.Background())

	if calls != 0 {
		t.Fatalf("panic mode must suppress the hook, ran %d times", calls)
	}
	kinds := kinds(events)
	if strings.Join(kinds, ",") != "firing,panic-suppressed" {
		t.Fatalf("event kinds = %v, want firing,panic-suppressed", kinds)
	}
}

func TestWatchEmitsRecoveredAfterFiringClears(t *testing.T) {
	check := &scriptedCheck{results: []checks.Result{
		{Check: "dns", OK: false, Message: "dns timeout"},
		{Check: "dns", OK: true, Message: "dns ok"},
		{Check: "dns", OK: true, Message: "dns ok"},
	}}
	var events []Event
	w := &Watch{
		Name:       "uplink-dns",
		CheckType:  "dns",
		Check:      check,
		FireOnFail: true,
		Emit:       func(e Event) { events = append(events, e) },
	}

	w.RunCycle(context.Background())
	w.RunCycle(context.Background())
	w.RunCycle(context.Background())

	if got := kinds(events); strings.Join(got, ",") != "firing,recovered" {
		t.Fatalf("event kinds = %v, want firing,recovered", got)
	}
	if events[1].Message != "dns ok" {
		t.Fatalf("recovered message = %q, want dns ok", events[1].Message)
	}
}

func TestWatchClearWindowHoldsEpisode(t *testing.T) {
	check := &scriptedCheck{results: []checks.Result{
		{Check: "dns", OK: false, Message: "dns timeout"}, // fires
		{Check: "dns", OK: true, Message: "dns ok"},       // dip 1/2: held, no actions
		{Check: "dns", OK: false, Message: "dns timeout"}, // condition returns: same episode
		{Check: "dns", OK: true, Message: "dns ok"},       // clear 1/2
		{Check: "dns", OK: true, Message: "dns ok"},       // clear 2/2: recovered
	}}
	var events []Event
	w := &Watch{
		Name:       "uplink-dns",
		CheckType:  "dns",
		Check:      check,
		FireOnFail: true,
		Window:     rules.Rule{Clear: &rules.ForWindow{Cycles: 2}},
		Emit:       func(e Event) { events = append(events, e) },
	}

	for range 5 {
		w.RunCycle(context.Background())
	}

	if got := kinds(events); strings.Join(got, ",") != "firing,recovered" {
		t.Fatalf("event kinds = %v, want firing,recovered (one episode across the dip)", got)
	}
	if events[len(events)-1].Message != "dns ok" {
		t.Fatalf("recovered message = %q, want dns ok", events[len(events)-1].Message)
	}
}

// An unavailable result keeps the episode without counting toward its clear
// window, as an undecided cycle does for an alert rule.
func TestWatchClearDurationIgnoresUnavailableCycles(t *testing.T) {
	ok := checks.Result{Check: "dns", OK: true, Message: "dns ok"}
	check := &scriptedCheck{results: []checks.Result{
		{Check: "dns", OK: false, Message: "dns timeout"}, // fires
		ok, // the clear window starts
		{Check: "dns", Unavailable: true, Message: "resolver unreachable"}, // retried once
		{Check: "dns", Unavailable: true, Message: "resolver unreachable"},
		ok, // the second observed false
		ok, // five observed minutes
	}}
	now := t0
	var events []Event
	w := &Watch{
		Name:       "uplink-dns",
		CheckType:  "dns",
		Check:      check,
		FireOnFail: true,
		Window:     rules.Rule{Clear: &rules.ForWindow{Duration: 5 * time.Minute}},
		Emit:       func(e Event) { events = append(events, e) },
		Now:        func() time.Time { return now },
		Sleep:      func(time.Duration) {},
	}

	for _, after := range []time.Duration{0, time.Minute, 2 * time.Minute, 20 * time.Minute} {
		now = t0.Add(after)
		w.RunCycle(context.Background())
	}
	if !w.state.Firing() {
		t.Fatalf("an unavailable gap must not clear the episode, events = %v", kinds(events))
	}
	now = t0.Add(25 * time.Minute)
	w.RunCycle(context.Background())
	if w.state.Firing() {
		t.Fatalf("a whole observed clear window must end the episode, events = %v", kinds(events))
	}
}

// fakeExpander records expansion calls and returns a canned result.
type fakeExpander struct {
	calls []string
	res   volume.Result
	err   error
}

func (e *fakeExpander) ExpandPath(_ context.Context, path string, by int64) (volume.Result, error) {
	e.calls = append(e.calls, fmt.Sprintf("%s:%d", path, by))
	return e.res, e.err
}

func TestWatchExpandFiresOnceThenCooldown(t *testing.T) {
	exp := &fakeExpander{res: volume.Result{VG: "vg0", LV: "data", GrewBytes: 5 << 30}}
	at := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	var events []Event
	w := &Watch{
		Name:      "expand-backup",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/mnt/backup", "free_pct": 5.0}},
		Expand:    &ExpandSpec{By: 5 << 30},
		Expander:  exp,
		Emission:  emission.Policy{Events: emission.ModeEveryCycle},
		Policy:    rules.Policy{Cooldown: 30 * time.Minute},
		Now:       func() time.Time { return at },
		Emit:      func(e Event) { events = append(events, e) },
	}

	w.RunCycle(context.Background()) // fires + expands
	if len(exp.calls) != 1 || exp.calls[0] != "/mnt/backup:5368709120" {
		t.Fatalf("expand calls = %v, want one /mnt/backup:5368709120", exp.calls)
	}
	if !hasEventKind(events, eventKindExpand) {
		t.Fatalf("expected an 'expand' event, got %v", events)
	}

	// Same instant, still within cooldown: must NOT expand again.
	w.RunCycle(context.Background())
	if len(exp.calls) != 1 {
		t.Fatalf("expand must be suppressed within cooldown, calls = %v", exp.calls)
	}
	if !hasEventKind(events, eventKindExpandSkipped) {
		t.Fatalf("expected an 'expand-skipped' event on cooldown, got %v", events)
	}

	// After the cooldown elapses, it expands again.
	at = at.Add(31 * time.Minute)
	w.RunCycle(context.Background())
	if len(exp.calls) != 2 {
		t.Fatalf("expand must run again after cooldown, calls = %v", exp.calls)
	}
}

// A backoff grows over consecutive actions, so separate incidents must not
// compound it. One that follows inside the cooldown is the same trouble: it stays
// refused, and only a healthy cycle after that cooldown ran out ends the backoff.
func TestWatchBackoffDecaysAfterItsCooldownRunsOut(t *testing.T) {
	now := t0
	exp := &fakeExpander{}
	lowSpace := stubCheck{name: "disk-root", ok: true, data: map[string]any{"path": "/srv"}}
	healthy := stubCheck{name: "disk-root", ok: false, data: map[string]any{"path": "/srv"}}
	w := &Watch{
		Name: "disk-root", CheckType: "storage", Check: lowSpace,
		Expand: &ExpandSpec{By: 1}, Expander: exp,
		Policy: rules.Policy{Cooldown: time.Minute, Backoff: &rules.Backoff{Initial: time.Hour, Factor: 2}},
		Now:    func() time.Time { return now },
		Emit:   func(Event) {},
	}
	incident := func() {
		w.Check = lowSpace
		w.RunCycle(context.Background())
		w.Check = healthy
		w.RunCycle(context.Background())
	}

	incident()
	now = now.Add(30 * time.Minute)
	incident()
	if len(exp.calls) != 1 || w.policyState.CurrentBackoff != time.Hour {
		t.Fatalf("expansions = %d backoff = %s, want the second one refused and the backoff kept", len(exp.calls), w.policyState.CurrentBackoff)
	}

	for range 3 {
		now = now.Add(30 * 24 * time.Hour)
		w.RunCycle(context.Background()) // a healthy month ends the backoff
		incident()
		if w.policyState.CurrentBackoff != time.Hour {
			t.Fatalf("backoff = %s after an unrelated incident, want the initial value", w.policyState.CurrentBackoff)
		}
	}
	if len(exp.calls) != 4 {
		t.Fatalf("expansions = %d, want one per incident", len(exp.calls))
	}
}

// A paused watch was not observed, so a pending window starts over when it
// resumes, also when the pause outlived the daemon's first cycle and the window
// only exists in the persisted record.
func TestWatchPauseRestartsAPendingForWindow(t *testing.T) {
	store := openRuleStateStore(t)
	now := t0
	var events []Event
	build := func(paused *bool) *Watch {
		return &Watch{
			Name: "uplink", Check: stubCheck{name: "uplink", ok: false}, FireOnFail: true, StateStore: store,
			Window:   rules.Rule{For: &rules.ForWindow{Duration: 10 * time.Minute}},
			Now:      func() time.Time { return now },
			Emit:     func(e Event) { events = append(events, e) },
			IsPaused: func() bool { return *paused },
		}
	}
	running := false
	build(&running).RunCycle(context.Background())

	paused := true
	restarted := build(&paused)
	now = now.Add(time.Hour)
	restarted.RunCycle(context.Background())
	paused = false
	now = now.Add(time.Minute)
	restarted.RunCycle(context.Background())

	if hasEventKind(events, eventKindFiring) {
		t.Fatalf("one observation after a pause fired a 10m window: %+v", events)
	}
}

// A dry run leaves the policy state alone, as the worker's does.
func TestWatchDryRunLeavesTheBackoff(t *testing.T) {
	now := t0
	w := &Watch{
		Name: "disk-root", CheckType: checks.CheckTypeStorage, DryRun: true,
		Check:  stubCheck{name: "disk-root", ok: false},
		Policy: rules.Policy{Cooldown: time.Minute, Backoff: &rules.Backoff{Initial: time.Hour, Factor: 2}},
		Now:    func() time.Time { return now.Add(time.Hour) },
		Emit:   func(Event) {},
	}
	w.policyState = rules.RemediationState{LastActionAt: t0, CurrentBackoff: time.Minute}
	w.RunCycle(context.Background())
	if w.policyState.CurrentBackoff != time.Minute {
		t.Fatalf("dry-run cycle changed the backoff to %s", w.policyState.CurrentBackoff)
	}
}

func TestWatchExpandFailureEmitsEvent(t *testing.T) {
	exp := &fakeExpander{err: errExpandTest}
	var events []Event
	w := &Watch{
		Name:      "expand-backup",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/mnt/backup"}},
		Expand:    &ExpandSpec{By: 1 << 30},
		Expander:  exp,
		Emit:      func(e Event) { events = append(events, e) },
	}
	w.RunCycle(context.Background())
	if !hasEventKind(events, eventKindExpandFailed) {
		t.Fatalf("expected an 'expand-failed' event, got %v", events)
	}
}

func TestWatchWithoutActionsRecordsOnlyFinding(t *testing.T) {
	for _, mode := range []string{"normal", "dry-run", "panic"} {
		t.Run(mode, func(t *testing.T) {
			var events []Event
			w := &Watch{
				Name:    "monitor-only",
				Check:   stubCheck{name: "storage", ok: true},
				DryRun:  mode == "dry-run",
				InPanic: func() bool { return mode == "panic" },
				Emit:    func(e Event) { events = append(events, e) },
			}
			w.RunCycle(context.Background())
			if len(events) != 1 || events[0].Kind != eventKindFiring {
				t.Fatalf("monitor-only events = %+v, want only the finding", events)
			}
		})
	}
}

func TestWatchDryRunSkipsHookNotifyAndExpand(t *testing.T) {
	exp := &fakeExpander{res: volume.Result{VG: "vg0", LV: "data", GrewBytes: 1 << 30}}
	n := &fakeNotifier{name: "ops"}
	var calls int
	var events []Event
	at := time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)
	w := &Watch{
		Name:      "dry-storage",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/data"}},
		Hook:      HookSpec{Command: []string{"/usr/local/bin/alert"}},
		Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error {
			calls++
			return nil
		}),
		Notifiers: []notify.Notifier{n},
		DryRun:    true,
		Expand:    &ExpandSpec{By: 1 << 30},
		Expander:  exp,
		Policy:    rules.Policy{Cooldown: time.Hour},
		Now:       func() time.Time { return at },
		Emit:      func(e Event) { events = append(events, e) },
	}
	w.policyState.LastActionAt = at.Add(-time.Minute)
	w.RunCycle(context.Background())
	if calls != 0 {
		t.Fatalf("dry-run must not execute hook, got %d calls", calls)
	}
	if len(n.msgs) != 0 {
		t.Fatalf("dry-run must not notify, got %d messages", len(n.msgs))
	}
	if len(exp.calls) != 0 {
		t.Fatalf("dry-run must not expand, calls = %v", exp.calls)
	}
	if !hasEventKind(events, eventKindFiring) || !hasEventKind(events, eventKindDryRun) {
		t.Fatalf("dry-run should emit firing and dry-run events, got %v", events)
	}
	if !hasEventMessage(events, eventKindDryRun, "suppressed: cooldown") {
		t.Fatalf("dry-run should report expand policy suppression, got %v", events)
	}
	if hasEventKind(events, eventKindHook) || hasEventKind(events, eventKindNotify) || hasEventKind(events, eventKindExpand) {
		t.Fatalf("dry-run emitted side-effect event: %v", events)
	}
}

func TestWatchDryRunSendsOnlyWallNotify(t *testing.T) {
	email := &fakeNotifier{name: "ops-email", typ: "email"}
	wall := &fakeNotifier{name: "wall", typ: "wall"}
	var events []Event
	w := &Watch{
		Name:      "dry-storage",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/data"}},
		Notifiers: []notify.Notifier{email, wall},
		DryRun:    true,
		Emit:      func(e Event) { events = append(events, e) },
	}

	w.RunCycle(context.Background())

	if len(email.msgs) != 0 {
		t.Fatalf("dry-run must suppress non-console notifications, got %d", len(email.msgs))
	}
	if len(wall.msgs) != 1 {
		t.Fatalf("dry-run must still send wall notification, got %d", len(wall.msgs))
	}
	if !hasEventKind(events, eventKindNotify) {
		t.Fatalf("wall notification should emit notify event, got %v", events)
	}
}

func TestWatchStartupObserveOnlySkipsFiring(t *testing.T) {
	n := &fakeNotifier{name: "ops"}
	var events []Event
	settling := NewSettling(nil)
	settling.Reset([]string{SettlingWatchKey("storage-root")})
	w := &Watch{
		Name:      "storage-root",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/"}},
		Notifiers: []notify.Notifier{n},
		Settling:  settling,
		Emit:      func(e Event) { events = append(events, e) },
	}

	w.RunCycle(context.Background())
	if len(n.msgs) != 0 || hasEventKind(events, eventKindFiring) {
		t.Fatalf("observe-only watch must not fire or notify, events=%v msgs=%d", events, len(n.msgs))
	}
	if !settling.Observed(SettlingWatchKey("storage-root")) {
		t.Fatal("observe-only watch must mark the watch observed")
	}

	w.RunCycle(context.Background())
	if !hasEventKind(events, eventKindFiring) {
		t.Fatalf("second cycle must emit firing, events=%v", events)
	}
}

func TestWatchNotifiesOnceByDefault(t *testing.T) {
	n := &fakeNotifier{name: "ops"}
	at := time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)
	w := &Watch{
		Name:      "storage-root",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/"}},
		Notifiers: []notify.Notifier{n},
		Now:       func() time.Time { return at },
		Emit:      func(Event) {},
	}
	for range 3 {
		w.RunCycle(context.Background())
	}
	if len(n.msgs) != 1 {
		t.Fatalf("default watch must notify once per firing episode, got %d", len(n.msgs))
	}
}

func TestWatchDoesNotRepeatEpisodeAfterRestart(t *testing.T) {
	store := openRuleStateStore(t)
	at := time.Date(2026, 7, 10, 9, 0, 0, 0, time.UTC)
	firstNotifier := &fakeNotifier{name: "ops"}
	first := &Watch{
		Name:       "storage-root",
		CheckType:  "storage",
		Check:      stubCheck{name: "storage", ok: true},
		Notifiers:  []notify.Notifier{firstNotifier},
		StateStore: store,
		Now:        func() time.Time { return at },
		Emit:       func(Event) {},
	}
	first.RunCycle(context.Background())
	if len(firstNotifier.msgs) != 1 {
		t.Fatalf("first episode notifications = %d, want 1", len(firstNotifier.msgs))
	}

	settling := NewSettling(nil)
	settling.Reset([]string{SettlingWatchKey("storage-root")})
	secondNotifier := &fakeNotifier{name: "ops"}
	var events []Event
	second := &Watch{
		Name:       "storage-root",
		CheckType:  "storage",
		Check:      stubCheck{name: "storage", ok: true},
		Notifiers:  []notify.Notifier{secondNotifier},
		StateStore: store,
		Settling:   settling,
		Now:        func() time.Time { return at.Add(time.Minute) },
		Emit:       func(e Event) { events = append(events, e) },
	}
	second.RunCycle(context.Background())
	second.RunCycle(context.Background())

	if len(secondNotifier.msgs) != 0 || countEvents(events, eventKindFiring) != 0 {
		t.Fatalf("unchanged episode repeated after restart: notifications=%d events=%v", len(secondNotifier.msgs), events)
	}
}

func TestWatchDoesNotRepeatUnavailableErrorAfterRestart(t *testing.T) {
	store := openRuleStateStore(t)
	unavailable := checks.Result{Check: "http", Unavailable: true, Message: "lookup app.example: i/o timeout"}
	var firstEvents []Event
	first := &Watch{
		Name: "http", CheckType: checks.CheckTypeHTTP,
		Check:      &scriptedCheck{results: []checks.Result{unavailable}},
		StateStore: store,
		Emit:       func(event Event) { firstEvents = append(firstEvents, event) },
	}
	first.RunCycle(context.Background())
	first.RunCycle(context.Background()) // a second cycle without a reading announces it
	if countEvents(firstEvents, eventKindError) != 1 {
		t.Fatalf("first unavailable events = %+v, want one error", firstEvents)
	}

	var secondEvents []Event
	second := &Watch{
		Name: "http", CheckType: checks.CheckTypeHTTP,
		Check:      &scriptedCheck{results: []checks.Result{unavailable}},
		StateStore: store,
		Emit:       func(event Event) { secondEvents = append(secondEvents, event) },
	}
	second.RunCycle(context.Background())
	if countEvents(secondEvents, eventKindError) != 0 {
		t.Fatalf("unavailable error repeated after restart: %+v", secondEvents)
	}
}

// counterCheck is a check that measures the growth of a kernel counter between
// two of its own samples.
type counterCheck struct {
	slot  string
	entry map[string]any
}

// counterChecks returns every such check, all reading *total.
func counterChecks(total *uint64) (checks.Deps, []counterCheck) {
	deps := checks.Deps{
		SwapSampler: func() (checks.SwapSample, error) { return checks.SwapSample{PagesIn: *total}, nil },
		NetSampler: func(string) (checks.NetSample, error) {
			return checks.NetSample{Counters: map[string]uint64{checks.NetCounterRXErrors: *total}}, nil
		},
		DiskIOSampler:    func(string) (checks.DiskIOSample, error) { return checks.DiskIOSample{SectorsRead: *total}, nil },
		BlockDeviceSizer: func(string) (uint64, error) { return 1, nil },
		OomSampler:       func() (uint64, bool) { return *total, true },
		CoredumpSampler:  func(context.Context) (uint64, error) { return *total, nil },
		CoredumpLister:   func() ([]string, error) { return nil, nil },
	}
	return deps, []counterCheck{
		{slot: checks.SwapMetricIO, entry: map[string]any{"type": "swap", "metric": "io", "delta": map[string]any{"op": ">", "value": 100}}},
		{slot: checks.NetMetricErrors, entry: map[string]any{"type": "net", "metric": "errors", "interface": "eth0", "counters": []any{"rx_errors"},
			"delta": map[string]any{"op": ">", "value": 100}}},
		{slot: watchStateDefaultSlot, entry: map[string]any{"type": "diskio", "device": "sda", "read_bytes": map[string]any{"op": ">", "value": "1K"}}},
		{slot: watchStateDefaultSlot, entry: map[string]any{"type": "oom"}},
		{slot: watchStateDefaultSlot, entry: map[string]any{"type": "coredump"}},
	}
}

// The first counter of a new process measures nothing, so it can neither close
// nor repeat an episode that was open before a restart or a reload.
func TestRestartedCounterWatchHoldsEpisodeUntilMeasuredDelta(t *testing.T) {
	var total uint64
	deps, counters := counterChecks(&total)
	for _, tt := range counters {
		checkType := cfgval.AsString(tt.entry["type"])
		t.Run(checkType, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := openRuleStateStore(t)
				var events []Event
				newWatch := func() *Watch {
					check, err := checks.BuildInline(checkType, tt.entry, deps)
					if err != nil {
						t.Fatal(err)
					}
					settling := NewSettling(nil)
					settling.Reset([]string{SettlingWatchKey(checkType)})
					return &Watch{Name: checkType, CheckType: checkType, Check: check, StateSlot: tt.slot,
						StateStore: store, Settling: settling, Emit: func(e Event) {
							if e.Kind != eventKindPersistence {
								events = append(events, e)
							}
						}}
				}
				w := newWatch()
				cycle := func(delta uint64) {
					total += delta
					time.Sleep(time.Second)
					w.RunCycle(t.Context())
				}
				cycle(0)
				cycle(200)
				if countEvents(events, eventKindFiring) != 1 {
					t.Fatalf("expected the first measured breach to open the episode: %+v", events)
				}
				events = nil
				w = newWatch()
				cycle(200)
				cycle(200)
				if !w.firing || len(events) != 0 {
					t.Fatalf("restart and a continued breach changed the open episode: %+v", events)
				}
				cycle(0)
				if w.firing || len(events) != 1 || events[0].Kind != eventKindRecovered {
					t.Fatalf("expected one recovery after measuring a zero delta: %+v", events)
				}
			})
		})
	}
}

func TestRestoredWatchHonorsClearWindow(t *testing.T) {
	for _, tc := range []struct {
		name        string
		clear       rules.ForWindow
		stillDown   bool
		wantHealthy int
	}{
		{name: "five quiet minutes", clear: rules.ForWindow{Duration: 5 * time.Minute}, wantHealthy: 5},
		{name: "third healthy cycle", clear: rules.ForWindow{Cycles: 3}, wantHealthy: 2},
		{name: "failure on startup resets progress", clear: rules.ForWindow{Cycles: 2}, stillDown: true, wantHealthy: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openRuleStateStore(t)
			now := t0
			var events []Event
			build := func() *Watch {
				return &Watch{
					Name: "dns", FireOnFail: true, StateStore: store,
					Window: rules.Rule{Clear: &tc.clear},
					Now:    func() time.Time { return now },
					Emit:   func(e Event) { events = append(events, e) },
				}
			}
			w := build()
			cycle := func(healthy bool) {
				now = now.Add(time.Minute)
				w.Check = stubCheck{name: "dns", ok: healthy}
				w.RunCycle(t.Context())
			}
			cycle(false)
			cycle(true)
			w = build()
			w.Settling = NewSettling(nil)
			w.Settling.Reset([]string{SettlingWatchKey(w.Name)})
			if tc.stillDown {
				cycle(false)
			}
			for i := range tc.wantHealthy {
				cycle(true)
				if w.firing != (i+1 < tc.wantHealthy) {
					t.Fatalf("healthy cycle %d after restart: firing=%t events=%v", i+1, w.firing, kinds(events))
				}
			}
			if countEvents(events, eventKindFiring) != 1 || countEvents(events, eventKindRecovered) != 1 {
				t.Fatalf("events = %v, want one episode", kinds(events))
			}
		})
	}
}

func TestWatchRecoversPersistedEpisodeDuringStartupObservation(t *testing.T) {
	store := openRuleStateStore(t)
	first := &Watch{
		Name:       "storage-root",
		CheckType:  "storage",
		Check:      stubCheck{name: "storage", ok: true},
		StateStore: store,
		Emit:       func(Event) {},
	}
	first.RunCycle(context.Background())

	settling := NewSettling(nil)
	settling.Reset([]string{SettlingWatchKey("storage-root")})
	var events []Event
	second := &Watch{
		Name:       "storage-root",
		CheckType:  "storage",
		Check:      stubCheck{name: "storage", ok: false, data: map[string]any{}},
		StateStore: store,
		Settling:   settling,
		Emit:       func(e Event) { events = append(events, e) },
	}
	second.RunCycle(context.Background())

	if countEvents(events, eventKindRecovered) != 1 {
		t.Fatalf("startup recovery events = %v, want one recovered", events)
	}
	if _, found, err := store.WatchRuntimeState("storage-root", watchStateDefaultSlot); err != nil || found {
		t.Fatalf("recovered runtime state found=%v err=%v, want deleted", found, err)
	}
}

func TestWatchEmitsFiringOnceByDefault(t *testing.T) {
	var events []Event
	w := &Watch{
		Name:      "storage-root",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/"}},
		Emit:      func(e Event) { events = append(events, e) },
	}
	for range 3 {
		w.RunCycle(context.Background())
	}
	if got := countEvents(events, eventKindFiring); got != 1 {
		t.Fatalf("default watch must emit firing once per episode, got %d events: %v", got, events)
	}
}

func TestWatchEmissionEveryCycleRepeatsFiringAndNotify(t *testing.T) {
	n := &fakeNotifier{name: "ops"}
	var events []Event
	w := &Watch{
		Name:      "storage-root",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/"}},
		Notifiers: []notify.Notifier{n},
		Emission: emission.Policy{
			Events: emission.ModeEveryCycle,
			Notify: emission.ModeEveryCycle,
		},
		Emit: func(e Event) { events = append(events, e) },
	}
	for range 3 {
		w.RunCycle(context.Background())
	}
	if got := countEvents(events, eventKindFiring); got != 3 {
		t.Fatalf("every-cycle watch must emit firing every cycle, got %d events: %v", got, events)
	}
	if len(n.msgs) != 3 {
		t.Fatalf("every-cycle watch must notify every cycle, got %d messages", len(n.msgs))
	}
}

func TestWatchReNotifiesAfterInterval(t *testing.T) {
	n := &fakeNotifier{name: "ops"}
	now := time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)
	w := &Watch{
		Name:           "storage-root",
		CheckType:      "storage",
		Check:          stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/"}},
		Notifiers:      []notify.Notifier{n},
		NotifyInterval: 10 * time.Minute,
		Now:            func() time.Time { return now },
		Emit:           func(Event) {},
	}
	w.RunCycle(context.Background()) // rising edge → notify (1)
	now = now.Add(5 * time.Minute)
	w.RunCycle(context.Background()) // within interval → no notify
	now = now.Add(5 * time.Minute)
	w.RunCycle(context.Background()) // interval elapsed → notify (2)
	if len(n.msgs) != 2 {
		t.Fatalf("expected re-notify after the interval, got %d notifications", len(n.msgs))
	}
}

func TestWatchReNotifiesOnNewEpisode(t *testing.T) {
	n := &fakeNotifier{name: "ops"}
	at := time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)
	w := &Watch{
		Name:      "storage-root",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/"}},
		Notifiers: []notify.Notifier{n},
		Now:       func() time.Time { return at },
		Emit:      func(Event) {},
	}
	w.RunCycle(context.Background()) // firing → notify (1)
	w.RunCycle(context.Background()) // still firing → no notify
	w.Check = stubCheck{name: "storage", ok: false}
	w.RunCycle(context.Background()) // recovered → recovery notice (2), reset
	w.Check = stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/"}}
	w.RunCycle(context.Background()) // new episode → notify (3)
	if len(n.msgs) != 3 {
		t.Fatalf("a new firing episode must notify again, got %d notifications", len(n.msgs))
	}
	if !strings.Contains(n.msgs[1].Subject, recoveredMessagePrefix) || strings.Contains(n.msgs[2].Subject, recoveredMessagePrefix) {
		t.Fatalf("subjects = %q, %q, want the recovery then the new episode", n.msgs[1].Subject, n.msgs[2].Subject)
	}
}

func hasEventMessage(events []Event, kind, substr string) bool {
	for _, e := range events {
		if e.Kind == kind && strings.Contains(e.Message, substr) {
			return true
		}
	}
	return false
}

func hasEventKind(events []Event, kind string) bool {
	for _, e := range events {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

func countEvents(events []Event, kind string) int {
	var count int
	for _, e := range events {
		if e.Kind == kind {
			count++
		}
	}
	return count
}

var errExpandTest = expandTestError("boom")

type expandTestError string

func (e expandTestError) Error() string { return string(e) }

func TestHookEnvMapsAllDataKeys(t *testing.T) {
	res := checks.Result{
		Check:   "net-eth0",
		Message: "eth0 state up->down",
		Data: map[string]any{
			"interface": "eth0",
			"metric":    "state",
			"old":       "up",
			"new":       "down",
			"value":     "down",
		},
	}
	env := hookEnv("net-eth0", "net", res, res.Severity)
	if env["SERMO_WATCH"] != "net-eth0" || env["SERMO_CHECK_TYPE"] != "net" || env["SERMO_MESSAGE"] != "eth0 state up->down" {
		t.Fatalf("base env wrong: %v", env)
	}
	for k, want := range map[string]string{
		"SERMO_INTERFACE": "eth0",
		"SERMO_METRIC":    "state",
		"SERMO_OLD":       "up",
		"SERMO_NEW":       "down",
		"SERMO_VALUE":     "down",
	} {
		if env[k] != want {
			t.Fatalf("env[%s] = %q, want %q (full: %v)", k, env[k], want, env)
		}
	}
}

func TestHookEnvStorageKeysStillWork(t *testing.T) {
	// Storage check data with a `value` key yields SERMO_PATH + SERMO_VALUE.
	res := checks.Result{Data: map[string]any{"path": "/", "value": 92.0, "used_pct": 92.0}}
	env := hookEnv("storage-root", "storage", res, res.Severity)
	if env["SERMO_PATH"] != "/" || env["SERMO_VALUE"] != "92" {
		t.Fatalf("storage env wrong: %v", env)
	}
}

func TestHookEnvTrimsCapturedText(t *testing.T) {
	res := checks.Result{
		Message: "\nSQL threshold fired\n",
		Data: map[string]any{
			"result": "\nready\n",
		},
	}
	env := hookEnv("sql-health", "sql", res, res.Severity)
	if env["SERMO_MESSAGE"] != "SQL threshold fired" || env["SERMO_RESULT"] != "ready" {
		t.Fatalf("env should carry trimmed captured text: %v", env)
	}
}

func TestWatchDoesNotFireWhenConditionFalse(t *testing.T) {
	var calls int
	w := &Watch{
		Name:   "storage-root",
		Check:  stubCheck{name: "storage", ok: false},
		Hook:   HookSpec{Command: []string{"/bin/true"}},
		Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error { calls++; return nil }),
	}
	w.RunCycle(context.Background())
	if calls != 0 {
		t.Fatalf("expected no hook, got %d", calls)
	}
}

func TestWatchForWindowRequiresConsecutive(t *testing.T) {
	var calls int
	w := &Watch{
		Name:   "storage-root",
		Check:  stubCheck{name: "storage", ok: true},
		Window: rules.Rule{For: &rules.ForWindow{Cycles: 3}},
		Hook:   HookSpec{Command: []string{"/bin/true"}},
		Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error { calls++; return nil }),
	}
	w.RunCycle(context.Background()) // 1
	w.RunCycle(context.Background()) // 2
	if calls != 0 {
		t.Fatalf("fired before 3 consecutive cycles: %d", calls)
	}
	w.RunCycle(context.Background()) // 3 -> fire
	if calls != 1 {
		t.Fatalf("expected fire on 3rd cycle, got %d", calls)
	}
}

func TestWatchForDurationRequiresElapsedTime(t *testing.T) {
	var calls int
	now := time.Date(2026, 6, 22, 10, 0, 0, 0, time.UTC)
	w := &Watch{
		Name:   "storage-root",
		Check:  stubCheck{name: "storage", ok: true},
		Window: rules.Rule{For: &rules.ForWindow{Duration: 6 * time.Minute}},
		Hook:   HookSpec{Command: []string{"/bin/true"}},
		Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error { calls++; return nil }),
		Now:    func() time.Time { return now },
	}
	w.RunCycle(context.Background())
	now = now.Add(5 * time.Minute)
	w.RunCycle(context.Background())
	if calls != 0 {
		t.Fatalf("fired before duration elapsed: %d", calls)
	}
	now = now.Add(time.Minute)
	w.RunCycle(context.Background())
	if calls != 1 {
		t.Fatalf("expected fire after duration elapsed, got %d", calls)
	}
}

func TestWatchWithRealOSHookRunner(t *testing.T) {
	var hookEvents []Event
	fake := &execxtest.Runner{}
	w := &Watch{
		Name:      "storage-root",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/"}},
		Hook:      HookSpec{Command: []string{"/usr/local/bin/on-storage"}, Timeout: time.Second},
		// Use the real OSHookRunner (which goes through execx) instead of a mock
		// Func, over a scripted runner, in a Watch context.
		Runner: OSHookRunner{Runner: fake},
		Emit: func(e Event) {
			if e.Kind == eventKindHook || e.Kind == eventKindHookFail {
				hookEvents = append(hookEvents, e)
			}
		},
	}
	w.RunCycle(context.Background())
	if len(hookEvents) != 1 {
		t.Fatalf("expected 1 hook event, got %d: %v", len(hookEvents), hookEvents)
	}
	if hookEvents[0].Kind != eventKindHook {
		t.Fatalf("expected hook success event, got %s", hookEvents[0].Kind)
	}
	if calls := fake.Calls(); len(calls) != 1 || calls[0].Line() != "/usr/local/bin/on-storage" {
		t.Fatalf("hook calls = %+v", calls)
	}
}

type fakeRemounter struct {
	specs []mountctl.Spec
	err   error
}

func (r *fakeRemounter) Remount(_ context.Context, spec mountctl.Spec) (mountctl.Result, error) {
	r.specs = append(r.specs, spec)
	return mountctl.Result{Message: "remounted after a forced unmount"}, r.err
}

// A hung mount is repaired once per cooldown and never expanded; a watch
// firing for space alone is never remounted.
func TestWatchWrongMountAccessNeverRepairsOrGrows(t *testing.T) {
	rem, exp := &fakeRemounter{}, &fakeExpander{}
	var events []Event
	w := &Watch{
		Name: "storage-data", CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/data", checks.DataKeyMountFailure: checks.MountFailureAccess}},
		Remounter: rem, Expander: exp, Expand: &ExpandSpec{By: 1 << 30},
		Policy: rules.Policy{Cooldown: time.Minute},
		Emit:   func(e Event) { events = append(events, e) },
	}
	w.RunCycle(t.Context())
	if len(rem.specs) != 0 || len(exp.calls) != 0 || !hasEventKind(events, eventKindExpandSkipped) {
		t.Fatalf("remounts %v expansions %v events %v", rem.specs, exp.calls, kinds(events))
	}
}

// A record that could not be read at startup must neither let a native action
// skip its stored cooldown nor be overwritten.
func TestWatchHoldsNativeActionsUntilItsStoredPacingIsRead(t *testing.T) {
	at := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	remountedAt := at.Add(-time.Minute)
	store := &failingWatchStateStore{Store: openRuleStateStore(t), readErr: errors.New("database is locked")}
	rem := &fakeRemounter{}
	var events []Event
	w := &Watch{
		Name: "storage-nas", CheckType: "storage",
		Check:      stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/net/nas", checks.DataKeyMountFailure: checks.MountFailureHung}},
		Remounter:  rem,
		Policy:     rules.Policy{Cooldown: 10 * time.Minute},
		StateStore: store,
		Now:        func() time.Time { return at },
		Emit:       NewPersistenceEvents(func(e Event) { events = append(events, e) }, nil).Emit,
	}
	if err := store.Store.SetWatchRuntimeState(w.runtimeStateName(), w.runtimeStateSlot(), state.WatchRuntimeRecord{Policy: state.RemediationRecord{LastActionAt: remountedAt}}); err != nil {
		t.Fatal(err)
	}
	w.RunCycle(t.Context())
	w.RunCycle(t.Context())
	failures := 0
	for _, e := range events {
		if e.Check == persistenceCheck {
			failures++
		}
	}
	if len(rem.specs) != 0 || store.writes != 0 || failures != 1 || !hasEventKind(events, eventKindRemountSkipped) {
		t.Fatalf("remounts = %v writes = %d events = %+v; want the action held and the failure reported once", rem.specs, store.writes, events)
	}
	store.readErr = nil
	w.RunCycle(t.Context())
	rec, _, err := store.WatchRuntimeState(w.runtimeStateName(), w.runtimeStateSlot())
	if err != nil || len(rem.specs) != 0 || !rec.Firing || !rec.Policy.LastActionAt.Equal(remountedAt) {
		t.Fatalf("remounts = %v record = %+v err = %v; want the live episode beside the stored cooldown", rem.specs, rec, err)
	}
	at = remountedAt.Add(10 * time.Minute)
	w.RunCycle(t.Context())
	if len(rem.specs) != 1 {
		t.Fatalf("remounts = %v, want one after the stored cooldown", rem.specs)
	}
}

func TestWatchRemountsAHungMountWithinItsCooldown(t *testing.T) {
	at := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	data := map[string]any{"path": "/net/nas/linux", checks.DataKeyMountFailure: checks.MountFailureHung}
	rem := &fakeRemounter{}
	exp := &fakeExpander{}
	var events []Event
	w := &Watch{
		Name:      "storage-nas",
		CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: data},
		Remounter: rem,
		Expand:    &ExpandSpec{By: 1 << 30},
		Expander:  exp,
		Emission:  emission.Policy{Events: emission.ModeEveryCycle},
		Policy:    rules.Policy{Cooldown: 10 * time.Minute},
		Now:       func() time.Time { return at },
		Emit:      func(e Event) { events = append(events, e) },
	}
	w.RunCycle(t.Context())
	w.RunCycle(t.Context())
	if len(rem.specs) != 1 || rem.specs[0].Name != "storage-nas" || rem.specs[0].Path != "/net/nas/linux" || len(exp.calls) != 0 {
		t.Fatalf("remounts %v expands %v, want one remount and no expansion", rem.specs, exp.calls)
	}
	if !hasEventKind(events, eventKindRemount) || !hasEventKind(events, eventKindRemountSkipped) || !hasEventKind(events, eventKindExpandSkipped) {
		t.Fatalf("events = %v", kinds(events))
	}
	at = at.Add(11 * time.Minute)
	rem.err = errors.New("still does not answer")
	w.RunCycle(t.Context())
	if len(rem.specs) != 2 || !hasEventKind(events, eventKindRemountFailed) {
		t.Fatalf("remounts %v events %v, want a failed retry after the cooldown", rem.specs, kinds(events))
	}

	spaceOnly := &fakeRemounter{}
	w = &Watch{
		Name: "storage-full", CheckType: "storage",
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/srv", "free_pct": 1.0}},
		Remounter: spaceOnly, Policy: rules.Policy{Cooldown: time.Minute},
		Emit: func(Event) {},
	}
	w.RunCycle(t.Context())
	if len(spaceOnly.specs) != 0 {
		t.Fatalf("a space alert remounted %v", spaceOnly.specs)
	}
}
