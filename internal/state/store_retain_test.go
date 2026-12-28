package state

import (
	"testing"
	"time"
)

func TestRetainRuleStatesDropsOnlyRejectedServices(t *testing.T) {
	s := openTemp(t)
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	for _, service := range []string{"web", "retired", "window-only"} {
		if service != "window-only" {
			if err := s.SetRemediationState(service, RemediationRecord{LastActionAt: at}); err != nil {
				t.Fatalf("SetRemediationState(%s): %v", service, err)
			}
		}
		if err := s.SetRuleWindowStates(service, map[string]RuleWindowRecord{
			"restart-if-down": {WindowRecord: WindowRecord{TrueSince: at}, Firing: true},
		}); err != nil {
			t.Fatalf("SetRuleWindowStates(%s): %v", service, err)
		}
	}

	if err := s.RetainRuleStates(func(service string) bool { return service == "web" }); err != nil {
		t.Fatalf("RetainRuleStates: %v", err)
	}

	if _, found, err := s.RemediationState("web"); err != nil || !found {
		t.Fatalf("kept service lost its remediation state: found=%v err=%v", found, err)
	}
	if windows, err := s.RuleWindowStates("web"); err != nil || !windows["restart-if-down"].Firing {
		t.Fatalf("kept service lost its rule window: %+v err=%v", windows, err)
	}
	for _, service := range []string{"retired", "window-only"} {
		if _, found, err := s.RemediationState(service); err != nil || found {
			t.Fatalf("%s remediation state kept: found=%v err=%v", service, found, err)
		}
		if windows, err := s.RuleWindowStates(service); err != nil || len(windows) != 0 {
			t.Fatalf("%s rule windows kept: %+v err=%v", service, windows, err)
		}
	}
}

func TestRetainWatchRuntimeStatesDropsOnlyRejectedSlots(t *testing.T) {
	s := openTemp(t)
	for _, key := range [][2]string{{"disk", "result"}, {"disk", "metric:gone"}, {"gone", "result"}, {"gone", "process-policy"}} {
		if err := s.SetWatchRuntimeState(key[0], key[1], WatchRuntimeRecord{Firing: true}); err != nil {
			t.Fatalf("SetWatchRuntimeState(%s/%s): %v", key[0], key[1], err)
		}
	}

	if err := s.RetainWatchRuntimeStates(func(watch, slot string) bool { return watch == "disk" && slot == "result" }); err != nil {
		t.Fatalf("RetainWatchRuntimeStates: %v", err)
	}

	if rec, found, err := s.WatchRuntimeState("disk", "result"); err != nil || !found || !rec.Firing {
		t.Fatalf("kept watch lost its state: %+v found=%v err=%v", rec, found, err)
	}
	for _, key := range [][2]string{{"disk", "metric:gone"}, {"gone", "result"}, {"gone", "process-policy"}} {
		if _, found, err := s.WatchRuntimeState(key[0], key[1]); err != nil || found {
			t.Fatalf("retired slot %s/%s kept: found=%v err=%v", key[0], key[1], found, err)
		}
	}
}

func TestRetainWatchAlarmStatesDropsOnlyRejectedWatches(t *testing.T) {
	s := openTemp(t)
	for _, watch := range []string{"disk", "gone"} {
		if err := s.SetWatchAlarmState(watch, WatchAlarmRecord{Revision: watch, Silenced: true}); err != nil {
			t.Fatalf("SetWatchAlarmState(%s): %v", watch, err)
		}
	}

	if err := s.RetainWatchAlarmStates(func(watch string) bool { return watch == "disk" }); err != nil {
		t.Fatalf("RetainWatchAlarmStates: %v", err)
	}

	for watch, want := range map[string]bool{"disk": true, "gone": false} {
		if rec, err := s.WatchAlarmState(watch); err != nil || rec.Silenced != want {
			t.Errorf("%s alarm record = %+v err=%v, want silenced=%v", watch, rec, err, want)
		}
	}
}
