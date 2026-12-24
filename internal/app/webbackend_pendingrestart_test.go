package app

import (
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/rules"
)

// A service that runs replaced files needs attention only when nothing explains
// why it still does: a guard holding its automatic restart, or a configuration
// that leaves the restart to the operator, both within the waiting limit.
func TestPendingRestartState(t *testing.T) {
	const day = 24 * time.Hour
	const guard = "packages are changing"
	for name, tc := range map[string]struct {
		data      map[string]any
		automatic bool
		held      string
		age       time.Duration
		limit     string
		want      string
		wantHeld  string
	}{
		"automatic restart not done":  {automatic: true, want: TargetStateRestartRequired},
		"guard holds the restart":     {automatic: true, held: guard, age: day, want: TargetStateRestartWaiting, wantHeld: guard},
		"guard holds it for too long": {automatic: true, held: guard, age: 31 * day, want: TargetStateRestartRequired},
		"left to the operator":        {age: 29 * day, want: TargetStateMaintenancePending},
		"left for too long":           {age: 31 * day, want: TargetStateRestartRequired},
		"configured limit":            {age: 2 * day, limit: "24h", want: TargetStateRestartRequired},
		"unknown date":                {want: TargetStateMaintenancePending},
		"unrelated guard":             {held: guard, want: TargetStateMaintenancePending},
		"program uninstalled": {
			data: map[string]any{checks.DataKeyReplacedScope: checks.StaleScopeRemoved}, want: TargetStateRestartRequired,
		},
		"only a helper": {
			data: map[string]any{checks.DataKeyReplacedScope: checks.StaleScopeHelper}, automatic: true, want: TargetStateMonitored,
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, entry := staleBinaryBackend(t, false)
			entry.renewedChecks = map[string]bool{"stale-binary": tc.automatic}
			b.cfg = &config.Config{}
			if tc.limit != "" {
				b.cfg.Global.Raw = map[string]any{config.SectionEngine: map[string]any{config.EngineKeyRestartOverdueAfter: tc.limit}}
			}
			b.remediation = NewRemediationRegistry()
			b.remediation.Publish("web", rules.RemediationReport{HeldRestart: tc.held})
			since := ""
			data := map[string]any{checks.DataKeyReplacedScope: checks.StaleScopeDaemon}
			if tc.data != nil {
				data = tc.data
			}
			if tc.age > 0 {
				since = b.webNow().Add(-tc.age).Format(time.RFC3339)
				data[checks.DataKeyReplacedAt] = since
			}
			b.snapshots.publishWithCheckTypes("web",
				map[string]checks.Result{"stale-binary": {Check: "stale-binary", Reports: checks.ReportsState, Data: data}},
				map[string]bool{"stale-binary": true}, entry.checkTypes)

			svc := b.view(t.Context(), "web", entry)
			if svc.State != tc.want || svc.RestartHeldBy != tc.wantHeld || svc.RestartPendingSince != since {
				t.Fatalf("state=%q held=%q since=%q, want %q %q %q", svc.State, svc.RestartHeldBy, svc.RestartPendingSince, tc.want, tc.wantHeld, since)
			}
			if quiet := svc.CheckHealth == TargetStateOK; quiet == ServiceStateNeedsAttention(svc.State) {
				t.Fatalf("health %q does not match state %q", svc.CheckHealth, svc.State)
			}
		})
	}
}

// A replaced binary that waits for the operator does not hide libraries whose
// automatic restart has not happened.
func TestPendingRestartWithAnAutomaticCauseNeedsAttention(t *testing.T) {
	b, entry := staleBinaryBackend(t, false)
	entry.checkNames = append(entry.checkNames, "libraries")
	entry.checkTypes["libraries"] = checks.CheckTypeStaleLibraries
	entry.checkReports["libraries"] = checks.ReportsState
	entry.checkIntervals["libraries"] = time.Minute
	entry.renewedChecks = map[string]bool{"libraries": true}
	b.snapshots.publishWithCheckTypes("web", map[string]checks.Result{
		"stale-binary": {Check: "stale-binary", Reports: checks.ReportsState},
		"libraries":    {Check: "libraries", Reports: checks.ReportsState, Data: map[string]any{checks.DataKeyActionBlocked: false}},
	}, map[string]bool{"stale-binary": true, "libraries": true}, entry.checkTypes)
	if svc := b.view(t.Context(), "web", entry); svc.State != TargetStateRestartRequired {
		t.Fatalf("state = %q, want restart required", svc.State)
	}
}

// A process check that sees the binary the stale_binary check already reported
// adds nothing; one that is alone in noticing it has no rule or date to wait by.
func TestPendingRestartNoticedByAProcessCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		staleOK bool
		want    string
	}{
		"beside the stale_binary check": {want: TargetStateMaintenancePending},
		"alone":                         {staleOK: true, want: TargetStateRestartRequired},
	} {
		t.Run(name, func(t *testing.T) {
			b, entry := staleBinaryBackend(t, false)
			entry.renewedChecks = nil
			entry.checkNames = append(entry.checkNames, "process")
			entry.checkTypes["process"] = checks.CheckTypeProcess
			entry.checkReports["process"] = checks.ReportsHealth
			entry.checkIntervals["process"] = time.Minute
			b.snapshots.publishWithCheckTypes("web", map[string]checks.Result{
				"stale-binary": {Check: "stale-binary", OK: tc.staleOK, Reports: checks.ReportsState, Data: map[string]any{checks.DataKeyReplacedScope: checks.StaleScopeDaemon}},
				"process":      {Check: "process", Reports: checks.ReportsState, Data: map[string]any{checks.DataKeyReplacedBinaries: "/usr/bin/web"}},
			}, map[string]bool{"stale-binary": true, "process": true}, entry.checkTypes)
			if svc := b.view(t.Context(), "web", entry); svc.State != tc.want {
				t.Fatalf("state = %q, want %q", svc.State, tc.want)
			}
		})
	}
}

// Which checks renew the service comes from the resolved rules, so the
// generated ones count and an alert-only or deleted one does not.
func TestRenewedChecksFollowTheResolvedRules(t *testing.T) {
	failed := func(check string) map[string]any {
		return map[string]any{rules.ConditionFailed: map[string]any{rules.FieldCheck: check}}
	}
	rule := func(check string, action rules.ActionType) map[string]any {
		return map[string]any{
			rules.RuleFieldType: string(rules.RuleRemediation), rules.RuleFieldIf: failed(check),
			rules.RuleFieldThen: map[string]any{rules.RuleFieldAction: string(action)},
		}
	}
	got := renewedChecks(map[string]any{
		config.SectionChecks: map[string]any{"stale-binary": map[string]any{}, "libraries": map[string]any{}, "http": map[string]any{}},
		rules.SectionRules: map[string]any{
			"restart-on-stale-binary": rule("stale-binary", rules.ActionRestart),
			"alert-if-libraries":      rule("libraries", rules.ActionAlert),
		},
	})
	if len(got) != 1 || !got["stale-binary"] {
		t.Fatalf("renewed checks = %v, want only stale-binary", got)
	}
}
