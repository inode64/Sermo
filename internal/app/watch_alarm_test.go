package app

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/notify"
	"sermo/internal/rules"
	"sermo/internal/severity"
	"sermo/internal/state"
)

func silenceAlarm(t *testing.T, alarms *WatchAlarms, name string) string {
	t.Helper()
	revision := alarms.status(name).Revision
	if _, err := alarms.Silence(name, revision, state.SourceWeb); err != nil {
		t.Fatal(err)
	}
	return revision
}

func TestWatchAlarmDurableRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), state.Filename)
	store, err := state.OpenContextWith(t.Context(), path, state.Options{})
	if err != nil {
		t.Fatal(err)
	}
	alarms := NewWatchAlarms(store, nil)
	fault := state.WatchAlarmSlot{Active: true, Severity: severity.Warning.String()}
	alarms.Observe("disk", "space", "config", fault)
	revision := silenceAlarm(t, alarms, "disk")
	epoch, allowed := alarms.notificationEpoch("disk")
	if epoch == "" || allowed {
		t.Fatal("silence did not invalidate notifications")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = state.OpenContextWith(t.Context(), path, state.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	alarms = NewWatchAlarms(store, nil)
	alarms.Observe("disk", "space", "config", fault)
	view := alarms.status("disk")
	if !view.Silenced || view.Revision != revision || view.Source != state.SourceWeb || view.SilencedAt.IsZero() {
		t.Fatalf("restart lost acknowledgement: %+v", view)
	}
	if changed, err := alarms.Silence("disk", revision, state.SourceWeb); err != nil || changed {
		t.Fatalf("duplicate acknowledgement: %v %v", changed, err)
	}
	alarms.Observe("disk", "inodes", "config", fault)
	if alarms.status("disk").Silenced {
		t.Fatal("another metric did not rearm")
	}
	if _, err := alarms.Silence("disk", revision, state.SourceWeb); err == nil {
		t.Fatal("stale page silenced new incident")
	}
	if alarms.allowsNotification("disk", "") {
		t.Fatal("pre-silence queued notification allowed after rearm")
	}
	if !alarms.allowsNotification("disk", epoch) {
		t.Fatal("new notification blocked after rearm")
	}
}

func TestWatchAlarmStateChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		next   state.WatchAlarmSlot
		config string
	}{
		{name: "recovery"},
		{name: "severity", next: state.WatchAlarmSlot{Active: true, Severity: severity.Critical.String()}},
		{name: "unavailable", next: state.WatchAlarmSlot{Active: true, Unavailable: true, Severity: severity.Warning.String()}},
		{name: "device health", next: state.WatchAlarmSlot{Active: true, Health: "missing", Severity: severity.Warning.String()}},
		{name: "configuration", config: "new", next: state.WatchAlarmSlot{Active: true, Severity: severity.Warning.String()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
			fault := state.WatchAlarmSlot{Active: true, Severity: severity.Warning.String()}
			alarms.Observe("watch", "metric", "", fault)
			old := silenceAlarm(t, alarms, "watch")
			alarms.Observe("watch", "metric", tc.config, tc.next)
			if view := alarms.status("watch"); view.Silenced || view.Revision == old {
				t.Fatalf("not rearmed: %+v", view)
			}
			alarms.Observe("watch", "metric", "", fault)
			if _, err := alarms.Silence("watch", old, state.SourceWeb); err == nil {
				t.Fatal("old occurrence accepted after returning to same state")
			}
		})
	}
}

type failingWatchAlarmStore struct {
	*state.Store
	fail bool
}

func (s *failingWatchAlarmStore) SetWatchAlarmState(name string, rec state.WatchAlarmRecord) error {
	if s.fail {
		return errors.New("storage unavailable")
	}
	return s.Store.SetWatchAlarmState(name, rec)
}

func TestWatchAlarmPersistenceFailure(t *testing.T) {
	store := &failingWatchAlarmStore{Store: openEventNotifyStore(t)}
	alarms := NewWatchAlarms(store, nil)
	alarms.Observe("watch", "metric", "", state.WatchAlarmSlot{Active: true})
	store.fail = true
	if _, err := alarms.Silence("watch", alarms.status("watch").Revision, state.SourceWeb); err == nil {
		t.Fatal("failed persistence reported success")
	}
	if alarms.status("watch").Silenced {
		t.Fatal("failed persistence suppressed notifications")
	}
	store.fail = false
	silenceAlarm(t, alarms, "watch")
	store.fail = true
	alarms.Observe("watch", "metric", "", state.WatchAlarmSlot{})
	if alarms.status("watch").Silenced {
		t.Fatal("persistence failure hid recovery")
	}
	store.fail = false
	alarms.Observe("watch", "metric", "", state.WatchAlarmSlot{})
	if NewWatchAlarms(store, nil).status("watch").Silenced {
		t.Fatal("dirty state was not retried")
	}
}

func TestWatchAlarmConcurrentAcknowledgement(t *testing.T) {
	alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
	fault := state.WatchAlarmSlot{Active: true}
	alarms.Observe("watch", "metric", "", fault)
	revision := alarms.status("watch").Revision
	var workers sync.WaitGroup
	for range 20 {
		workers.Go(func() {
			alarms.Observe("watch", "metric", "", fault)
			_, _ = alarms.Silence("watch", revision, state.SourceWeb)
			_ = alarms.status("watch")
		})
	}
	workers.Wait()
	if !alarms.status("watch").Silenced {
		t.Fatal("unchanged cycles overwrote operator acknowledgement")
	}
}

func TestWatchSilencePreservesActionsAndConfirmedWindows(t *testing.T) {
	alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
	target := &fakeNotifier{name: "ops"}
	hooks := 0
	w := &Watch{Name: "disk", FireOnFail: true, Alarms: alarms,
		Notifiers: []notify.Notifier{target}, Hook: HookSpec{Command: []string{"/hook"}},
		Runner: HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error { hooks++; return nil }),
		Window: rules.Rule{Clear: &rules.ForWindow{Cycles: 2}},
	}
	fault := checks.Result{OK: false, Severity: severity.Warning, Message: "space 90%"}
	w.observeResult(t.Context(), fault, false)
	revision := silenceAlarm(t, alarms, w.Name)
	fault.Message = "space 95%"
	w.observeResult(t.Context(), fault, false)
	if hooks != 2 || len(target.msgs) != 1 {
		t.Fatalf("hooks=%d notifications=%d", hooks, len(target.msgs))
	}
	if alarms.status(w.Name).Revision != revision {
		t.Fatal("message change rearmed")
	}
	w.observeResult(t.Context(), checks.Result{OK: true}, false)
	if !alarms.status(w.Name).Silenced {
		t.Fatal("unconfirmed recovery rearmed")
	}
	w.observeResult(t.Context(), checks.Result{OK: true}, false)
	if alarms.status(w.Name).Silenced || len(target.msgs) != 2 {
		t.Fatal("confirmed recovery did not rearm and notify")
	}
}

// One cycle without a reading is not news: until the unavailability is
// confirmed the alarm keeps what it showed, so a silence survives it and a
// healthy watch raises nothing.
func TestWatchAlarmKeepsSilenceUntilUnavailabilityConfirmed(t *testing.T) {
	alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
	w := &Watch{Name: "dns", FireOnFail: true, Alarms: alarms}
	unread := checks.Result{Unavailable: true, Message: "timeout"}
	w.observeResult(t.Context(), checks.Result{OK: true}, false)
	w.observeResult(t.Context(), unread, false)
	if alarms.status(w.Name).Active {
		t.Fatal("one unconfirmed unavailable cycle raised the alarm")
	}
	w.observeResult(t.Context(), checks.Result{Message: "refused"}, false)
	revision := silenceAlarm(t, alarms, w.Name)
	w.observeResult(t.Context(), unread, false)
	if view := alarms.status(w.Name); !view.Silenced || view.Revision != revision {
		t.Fatalf("one unconfirmed unavailable cycle rearmed the silence: %+v", view)
	}
	w.observeResult(t.Context(), unread, false)
	if alarms.status(w.Name).Silenced {
		t.Fatal("confirmed unavailability did not rearm")
	}
}

// A watch whose check comes back skipped after a confirmed unavailability
// announces the recovery and retires the unavailability from its alarm; a
// firing episode keeps the alarm active.
func TestWatchAlarmClearsUnavailabilityOnSkippedReturn(t *testing.T) {
	unread := checks.Result{Unavailable: true, Message: "timeout"}
	skipped := checks.Result{Skipped: true, Message: "gated off"}
	for _, tc := range []struct {
		name       string
		before     checks.Result
		wantActive bool
	}{
		{name: "healthy", before: checks.Result{OK: true}},
		{name: "firing", before: checks.Result{Message: "refused"}, wantActive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
			var recovered int
			w := &Watch{Name: "dns", FireOnFail: true, Alarms: alarms, Emit: func(e Event) {
				if e.Kind == eventKindRecovered && e.Check == watchAvailabilityCheck {
					recovered++
				}
			}}
			for _, res := range []checks.Result{tc.before, unread, unread} {
				w.observeResult(t.Context(), res, false)
			}
			revision := alarms.status(w.Name).Revision
			w.observeResult(t.Context(), skipped, false)
			view := alarms.status(w.Name)
			if recovered != 1 || view.Active != tc.wantActive || view.Revision == revision {
				t.Fatalf("recovered=%d alarm=%+v, want the unavailability retired and active=%v", recovered, view, tc.wantActive)
			}
		})
	}
}

// The process list failing to read once leaves the alarm as it was; a second
// failure in a row shows the watch unavailable.
func TestProcessWatchAlarmKeepsSilenceUntilUnreadListConfirmed(t *testing.T) {
	alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
	h := &procHarness{}
	pw := h.watcher(procCond{memOp: ">", memValue: 1}, &fakeProcSampler{
		cycles:     [][]ProcInfo{{}, {}, {{PID: 1, RSS: 10, HasRSS: true}}, {}, {}},
		failCycles: []bool{false, true, false, true, true},
	})
	w := &Watch{Name: pw.name, Alarms: alarms, Cycle: pw.runCycle}
	w.RunCycle(t.Context())
	w.RunCycle(t.Context())
	if alarms.status(pw.name).Active {
		t.Fatal("one unread process list raised the alarm")
	}
	w.RunCycle(t.Context())
	revision := silenceAlarm(t, alarms, pw.name)
	w.RunCycle(t.Context())
	if view := alarms.status(pw.name); !view.Silenced || view.Revision != revision {
		t.Fatalf("one unread process list rearmed the silence: %+v", view)
	}
	w.RunCycle(t.Context())
	if alarms.status(pw.name).Silenced {
		t.Fatal("a confirmed unread process list did not rearm")
	}
}

func TestProcessWatchSilenceKeepsHooksAndIgnoresPIDChanges(t *testing.T) {
	alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
	h := &procHarness{}
	pw := h.watcher(procCond{memOp: ">", memValue: 1}, &fakeProcSampler{cycles: [][]ProcInfo{
		{{PID: 1, RSS: 10, HasRSS: true}}, {{PID: 2, RSS: 10, HasRSS: true}}, {},
	}})
	target := &fakeNotifier{name: "ops"}
	pw.notifiers = []notify.Notifier{target}
	w := &Watch{Name: pw.name, Alarms: alarms, Cycle: pw.runCycle}
	w.RunCycle(t.Context())
	silenceAlarm(t, alarms, pw.name)
	w.RunCycle(t.Context())
	if !alarms.status(pw.name).Silenced || len(h.fired) != 2 || len(target.msgs) != 1 {
		t.Fatal("PID replacement changed silence or prevented hook")
	}
	w.RunCycle(t.Context())
	if alarms.status(pw.name).Silenced {
		t.Fatal("empty healthy process sample did not rearm")
	}
}

// A process_policy or unowned_processes watch raises its alarm while findings
// remain, so it can be silenced like any other watch: a new offender stays
// silenced, and the last one clearing rearms it.
func TestSetProcessWatchAlarmCanBeSilenced(t *testing.T) {
	policyOffender := func(pid int) ProcInfo {
		return ProcInfo{PID: pid, UID: 70, Exe: "/usr/bin/bash", ExeOK: true, StartTicks: uint64(pid) * 100}
	}
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, sampler ProcSampler, target notify.Notifier) (string, func(context.Context))
		first ProcInfo
		next  ProcInfo
	}{
		{
			name: "process_policy",
			build: func(t *testing.T, sampler ProcSampler, target notify.Notifier) (string, func(context.Context)) {
				t.Helper()
				pw, _, _ := testProcessPolicyWatcher(t, sampler, map[string]any{"postgres": map[string]any{checks.CheckKeyExe: "/usr/lib64/postgresql-18/bin/postgres"}})
				pw.notifiers = []notify.Notifier{target}
				return pw.name, pw.runCycle
			},
			first: policyOffender(42), next: policyOffender(43),
		},
		{
			name: "unowned_processes",
			build: func(t *testing.T, sampler ProcSampler, target notify.Notifier) (string, func(context.Context)) {
				t.Helper()
				uw := (&unownedHarness{}).watcher(t, sampler, map[string]any{}, systemdFixture().runtime())
				uw.notifiers = []notify.Notifier{target}
				return uw.name, uw.runCycle
			},
			first: unownedProc(42, "/opt/sermo-test/sleep", "0::/"), next: unownedProc(43, "/opt/sermo-test/sleep", "0::/"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
			target := &fakeNotifier{name: "ops"}
			name, cycle := tc.build(t, &fakeProcSampler{cycles: [][]ProcInfo{{tc.first}, {tc.first, tc.next}, {}}}, target)
			w := &Watch{Name: name, Alarms: alarms, Cycle: cycle}
			w.RunCycle(t.Context())
			if !alarms.status(name).Active {
				t.Fatal("a finding did not raise the alarm")
			}
			revision := silenceAlarm(t, alarms, name)
			w.RunCycle(t.Context())
			if view := alarms.status(name); !view.Silenced || view.Revision != revision || len(target.msgs) != 1 {
				t.Fatalf("a new offender rearmed or notified a silenced alarm: %+v, %d notifications", view, len(target.msgs))
			}
			w.RunCycle(t.Context())
			if view := alarms.status(name); view.Active || view.Silenced {
				t.Fatalf("the last finding clearing did not rearm: %+v", view)
			}
		})
	}
}

// A process list unread once leaves a set watch's alarm as it was; a second
// failure in a row shows the watch unavailable.
func TestSetProcessWatchAlarmConfirmsAnUnreadList(t *testing.T) {
	alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
	pw, _, _ := testProcessPolicyWatcher(t, &fakeProcSampler{
		cycles:     [][]ProcInfo{{}, {}, {}},
		failCycles: []bool{false, true, true},
	}, map[string]any{"postgres": map[string]any{checks.CheckKeyExe: "/usr/lib64/postgresql-18/bin/postgres"}})
	w := &Watch{Name: pw.name, Alarms: alarms, Cycle: pw.runCycle}
	w.RunCycle(t.Context())
	w.RunCycle(t.Context())
	if alarms.status(pw.name).Active {
		t.Fatal("one unread process list raised the alarm")
	}
	w.RunCycle(t.Context())
	if !alarms.status(pw.name).Active {
		t.Fatal("a confirmed unread process list left the alarm clear")
	}
}

func TestDBQueryWatchRearmsBeforeAnnouncingAnotherStatement(t *testing.T) {
	alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
	f := newDBQueryFixture(t)
	target := &fakeNotifier{name: "ops"}
	f.w.notifiers = []notify.Notifier{target}
	w := &Watch{Name: f.w.name, Alarms: alarms, Cycle: f.w.runCycle}
	f.queries = []checks.DBQuery{mariaQuery(7, 70, 400, "app")}
	w.RunCycle(t.Context())
	silenceAlarm(t, alarms, w.Name)
	w.RunCycle(t.Context())
	if !alarms.status(w.Name).Silenced {
		t.Fatal("unchanged query rearmed")
	}
	f.queries = append(f.queries, mariaQuery(8, 80, 400, "app"))
	w.RunCycle(t.Context())
	if alarms.status(w.Name).Silenced || len(target.msgs) != 2 {
		t.Fatal("new statement was suppressed")
	}
}

func TestFileWatchAlarmSurvivesValueChangesAndRearmsOnRecovery(t *testing.T) {
	alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
	path := filepath.Join(t.TempDir(), "dead.letter")
	writeSize(t, path, 10)
	target := &fakeNotifier{name: "ops"}
	w, warning := buildFileWatch("dead-letter", map[string]any{"then": map[string]any{"notify": []any{"ops"}}}, map[string]any{
		"paths": []any{path}, "size": map[string]any{"op": ">", "value": 0},
	}, Deps{WatchAlarms: alarms, Notifiers: map[string]notify.Notifier{"ops": target}}, time.Minute)
	if warning != "" {
		t.Fatal(warning)
	}
	w.RunCycle(t.Context())
	silenceAlarm(t, alarms, w.Name)
	writeSize(t, path, 20)
	w.RunCycle(t.Context())
	if !alarms.status(w.Name).Silenced || len(target.msgs) != 1 {
		t.Fatal("numeric change rearmed the file alarm")
	}
	writeSize(t, path, 0)
	w.RunCycle(t.Context())
	if alarms.status(w.Name).Silenced {
		t.Fatal("file recovery did not rearm")
	}
	writeSize(t, path, 30)
	w.RunCycle(t.Context())
	if len(target.msgs) != 2 {
		t.Fatal("new file incident was not delivered")
	}
}

func TestWatchSilenceInvalidatesDirectDeliveryBetweenNotifiers(t *testing.T) {
	alarms := NewWatchAlarms(openEventNotifyStore(t), nil)
	fault := state.WatchAlarmSlot{Active: true}
	alarms.Observe("watch", "metric", "", fault)
	w := &Watch{Name: "watch", Alarms: alarms}
	first, second := &fakeNotifier{name: "first"}, &fakeNotifier{name: "second"}
	deliverNotification(w.alarmContext(t.Context()), []notify.Notifier{first, second}, notify.Message{}, nil, func(notify.Notifier, error) {
		silenceAlarm(t, alarms, w.Name)
		alarms.Observe(w.Name, "new-metric", "", fault)
	})
	if len(first.msgs) != 1 || len(second.msgs) != 0 {
		t.Fatal("old direct delivery escaped after silence and rearm")
	}
}
