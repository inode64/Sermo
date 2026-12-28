package app

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/checks"
	"sermo/internal/emission"
	"sermo/internal/operation"
	"sermo/internal/process"
	"sermo/internal/rules"
)

func TestWatchTerminalOutputRecoveryPolicyAndSafetyModes(t *testing.T) {
	for _, name := range []string{"success", "changed evidence", "failure", "dry run", "panic", "advisory", "unavailable", "serialized payload"} {
		t.Run(name, func(t *testing.T) {
			at := time.Unix(1000, 0)
			calls := 0
			var events []Event
			result := checks.Result{OK: false, Data: map[string]any{checks.DataKeyTerminalOutput: []process.TerminalOutput{{Owner: process.OutputIdentity{PID: 42}}}}}
			w := &Watch{Name: "output", CheckType: checks.CheckTypeTerminalOutput, FireOnFail: true, DrainOutput: &DrainOutputSpec{LogFile: "/var/log/output.log"}, Policy: rules.Policy{Cooldown: time.Minute}, Now: func() time.Time { return at }, Emit: func(e Event) { events = append(events, e) }, Emission: emission.Policy{Events: emission.ModeEveryCycle}, OutputDrainer: func(context.Context, process.TerminalOutput, string) (process.OutputDrain, error) {
				calls++
				r := process.OutputDrain{Bytes: 100, LogFile: "/var/log/output.log"}
				if name == "changed evidence" {
					return r, process.ErrTerminalOutputChanged
				}
				if name == "failure" {
					return r, errors.New("cannot reserve log space")
				}
				return r, nil
			}}
			switch name {
			case "dry run":
				w.DryRun = true
			case "panic":
				w.InPanic = func() bool { return true }
			case "advisory":
				result.ActionBlocked = true
			case "unavailable":
				result.Unavailable = true
				result.ActionBlocked = true
			case "serialized payload":
				result.Data[checks.DataKeyTerminalOutput] = []any{map[string]any{"pid": 42}}
			}
			w.Check = &scriptedCheck{results: []checks.Result{result, result, result}}
			w.RunCycle(t.Context())
			w.RunCycle(t.Context())
			shouldAct := name == "success" || name == "failure" || name == "changed evidence"
			if shouldAct && calls != 1 {
				t.Fatalf("calls=%d; cooldown was not honored", calls)
			}
			if !shouldAct && calls != 0 {
				t.Fatalf("unsafe mode called repair %d times", calls)
			}
			kind := eventKindOutputDrain
			if name == "failure" {
				kind = eventKindOutputDrainFailed
			}
			if name == "changed evidence" {
				kind = eventKindOutputDrainSkipped
			}
			if shouldAct && !hasEventKind(events, kind) {
				t.Fatalf("missing audit %s: %+v", kind, events)
			}
			at = at.Add(2 * time.Minute)
			w.RunCycle(t.Context())
			if shouldAct && calls != 2 {
				t.Fatal("eligible recovery never retried after cooldown")
			}
		})
	}
}

// blockedOutput is a terminal_output check whose one blocked target exists while
// blocked is set.
func blockedOutput(t *testing.T, blocked *bool) checks.Check {
	t.Helper()
	sample := func(context.Context, []process.Selector) ([]process.TerminalOutput, error) {
		if !*blocked {
			return nil, nil
		}
		return []process.TerminalOutput{{Owner: process.OutputIdentity{PID: 42, StartTicks: 1, Exe: "/usr/bin/driver"}}}, nil
	}
	built, warnings := checks.Build(map[string]any{"output": map[string]any{
		"type": "terminal_output", "stable_for": "5m",
		"processes": map[string]any{"main": map[string]any{"exe": "/usr/bin/driver", "user": "root"}},
	}}, checks.Deps{TerminalOutput: sample})
	if len(warnings) != 0 || len(built) != 1 {
		t.Fatalf("checks = %d, warnings = %v", len(built), warnings)
	}
	return built[0].Check
}

// The clear result has no target left to act on, which must not read as advisory
// evidence: the recover hook runs when the output drains.
func TestTerminalOutputRecoverHookRunsWhenTheOutputDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blocked := true
		var hooks []string
		w := &Watch{
			Name: "output", CheckType: checks.CheckTypeTerminalOutput, FireOnFail: true, Check: blockedOutput(t, &blocked),
			Hook:        HookSpec{Command: []string{"blocked.sh"}},
			RecoverHook: HookSpec{Command: []string{"drained.sh"}},
			Runner: HookRunnerFunc(func(_ context.Context, argv []string, _ map[string]string, _ time.Duration) error {
				hooks = append(hooks, argv[0])
				return nil
			}),
		}
		for i := range 8 {
			blocked = i < 7
			w.RunCycle(t.Context())
			time.Sleep(time.Minute + time.Second)
		}
		if w.firing || len(hooks) < 2 || hooks[0] != "blocked.sh" || hooks[len(hooks)-1] != "drained.sh" {
			t.Fatalf("firing = %v, hooks = %v, want blocked.sh and then one drained.sh", w.firing, hooks)
		}
	})
}

// A rule on the same check closes its episode with a recovered event.
func TestTerminalOutputRuleRecoversWhenTheOutputDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blocked := true
		check := blockedOutput(t, &blocked)
		h := &workerHarness{opResult: operation.Result{Status: operation.ResultOK}}
		w := h.worker(remediationTree("restart-if-blocked", "output", "restart"), rules.Policy{Cooldown: time.Minute}, nil)
		w.Now = time.Now
		w.Checks = func(ctx context.Context, _ checks.Deps) map[string]checks.Result {
			return map[string]checks.Result{"output": check.Run(ctx)}
		}
		for i := range 10 {
			blocked = i < 7
			w.RunCycle(t.Context())
			time.Sleep(time.Minute + time.Second)
		}
		if len(h.ops) == 0 {
			t.Fatal("the stable blocked output never restarted the service")
		}
		if got := h.countEvents(eventKindRecovered); got != 1 {
			t.Fatalf("recovered events = %d, want 1: %+v", got, h.events)
		}
	})
}

func TestBuildWatchesTerminalOutputRequiresCooldown(t *testing.T) {
	for _, cooldown := range []string{"", "0s", "5m"} {
		t.Run(cooldown, func(t *testing.T) {
			entry := map[string]any{
				"check": map[string]any{"type": "terminal_output", "processes": map[string]any{"main": map[string]any{"exe": "/usr/bin/driver", "user": "root"}}},
				"then":  map[string]any{"drain_output": map[string]any{"log_file": "/var/log/sermo/output.log"}},
			}
			if cooldown != "" {
				entry["policy"] = map[string]any{"cooldown": cooldown}
			}
			watches, warnings := BuildWatches(cfgWithWatches(map[string]any{"output": entry}), Deps{}, time.Minute)
			if cooldown == "5m" {
				if len(warnings) != 0 || len(watches) != 1 || watches[0].OutputDrainer == nil {
					t.Fatalf("valid recovery not wired: watches=%+v warnings=%v", watches, warnings)
				}
			} else if len(warnings) == 0 || len(watches) != 0 {
				t.Fatalf("unpaced recovery accepted: watches=%+v warnings=%v", watches, warnings)
			}
		})
	}
}

func TestServiceTerminalOutputConstrainedToFreshPrincipals(t *testing.T) {
	for _, name := range []string{"principal", "foreign", "delegated", "recycled", "changed cgroup", "changed executable"} {
		t.Run(name, func(t *testing.T) {
			id := process.Identity{PID: 42, PPID: 1, Exe: "/usr/bin/driver", ExeOK: true, StartTicks: 100, StartTicksOK: true, UID: 0, Cgroup: "0::/service"}
			ids := serviceOwnershipReader{42: id}
			selectors := []process.Selector{{Name: process.RoleMain, Type: process.SelectorCommandMatch, Exe: id.Exe, User: "root"}}
			if name == "delegated" {
				selectors[0].Delegated = true
			}
			d := process.Discoverer{Reader: ids, ResolveUser: func(string) (uint32, bool) { return 0, true }}
			target := process.TerminalOutput{Owner: process.OutputIdentity{PID: id.PID, StartTicks: id.StartTicks, Exe: id.Exe, UID: id.UID, Cgroup: id.Cgroup}}
			sample := func(context.Context, []process.Selector) ([]process.TerminalOutput, error) {
				switch name {
				case "foreign":
					target.Owner.PID = 99
				case "recycled":
					id.StartTicks++
				case "changed cgroup":
					id.Cgroup = "0::/other"
				case "changed executable":
					id.Exe = "/usr/bin/other"
				}
				ids[42] = id
				return []process.TerminalOutput{target}, nil
			}
			got, err := serviceTerminalOutput(d, selectors, sample)(t.Context(), selectors)
			if err != nil || (len(got) == 1) != (name == "principal") {
				t.Fatalf("service ownership escaped: targets=%+v err=%v", got, err)
			}
		})
	}
}
