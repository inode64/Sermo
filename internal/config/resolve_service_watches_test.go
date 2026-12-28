package config

import (
	"reflect"
	"strings"
	"testing"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/emission"
	"sermo/internal/rules"
)

// resolveWatchService loads a single-service config whose body is `body` and
// resolves it, returning the resolved tree and any errors.
func resolveWatchService(t *testing.T, body string) (map[string]any, []string) {
	t.Helper()
	global := writeConfig(t, map[string]string{
		"sermo.yml":        baseGlobal,
		"services/svc.yml": "name: svc\nservice: x\npolicy: { cooldown: 5m }\n" + body,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	resolved, errs := cfg.Resolve("svc")
	// Every service gets the stale-binary, private-tmp and fds checks and rules
	// injected; these tests are about watch desugaring, so the sections under
	// test are read without them.
	for section, injected := range map[string][]string{
		sectionChecks:      {StaleBinaryCheckName, PrivateTmpCheckName, fdsCheckName},
		rules.SectionRules: {staleBinaryRuleName, privateTmpRuleName, fdsRuleName},
	} {
		if entries, ok := resolved.Tree[section].(map[string]any); ok {
			for _, name := range injected {
				delete(entries, name)
			}
			if len(entries) == 0 {
				delete(resolved.Tree, section)
			}
		}
	}
	return resolved.Tree, errs
}

// resolveWatchRule resolves a single-service config with the given service body,
// asserts no resolve errors, and returns the desugared rule named name after
// checking its type equals wantType.
func resolveWatchRule(t *testing.T, body, name, wantType string) map[string]any {
	t.Helper()
	tree, errs := resolveWatchService(t, body)
	if len(errs) != 0 {
		t.Fatalf("resolve errors = %v", errs)
	}
	rule := nested(t, tree, "rules", name)
	if got := cfgval.String(rule["type"]); got != wantType {
		t.Fatalf("rule type = %q, want %s", got, wantType)
	}
	return rule
}

func TestExpandServiceWatchesRemediation(t *testing.T) {
	tree, errs := resolveWatchService(t, `
watches:
  restart-if-tcp:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    for: { cycles: 3 }
    then: { action: restart }
`)
	if len(errs) != 0 {
		t.Fatalf("resolve errors = %v", errs)
	}
	// The watch is gone; a generated check + remediation rule take its name.
	if _, ok := tree["watches"]; ok {
		t.Fatalf("watches should be removed after desugar, got %v", tree["watches"])
	}
	chk := nested(t, tree, "checks", "restart-if-tcp")
	if got := cfgval.String(chk["type"]); got != "tcp" {
		t.Fatalf("generated check type = %q, want tcp", got)
	}
	rule := nested(t, tree, "rules", "restart-if-tcp")
	if got := cfgval.String(rule["type"]); got != "remediation" {
		t.Fatalf("rule type = %q, want remediation", got)
	}
	// Health check → failed polarity, referencing the generated check by name.
	failed := nested(t, rule, "if", "failed")
	if got := cfgval.String(failed["check"]); got != "restart-if-tcp" {
		t.Fatalf("rule if.failed.check = %q, want restart-if-tcp", got)
	}
	forWin := nested(t, rule, "for")
	if got := cfgval.String(forWin["cycles"]); got != "3" {
		t.Fatalf("rule for.cycles = %q, want 3 (copied from watch)", got)
	}
	then := nested(t, rule, "then")
	if got := cfgval.String(then["action"]); got != "restart" {
		t.Fatalf("rule then.action = %q, want restart", got)
	}
}

func TestExpandServiceWatchesConditionPolarity(t *testing.T) {
	// A metric (condition-style) check fires on its threshold → `active` polarity.
	tree, errs := resolveWatchService(t, `
watches:
  restart-if-cpu-hot:
    check: { type: metric, scope: service, name: cpu_thread, op: ">", value: "90%" }
    for: { duration: 6m }
    then: { action: restart }
`)
	if len(errs) != 0 {
		t.Fatalf("resolve errors = %v", errs)
	}
	rule := nested(t, tree, "rules", "restart-if-cpu-hot")
	if _, ok := rule["if"].(map[string]any)["active"]; !ok {
		t.Fatalf("condition check should desugar to `active` polarity, got if = %v", rule["if"])
	}
	active := nested(t, rule, "if", "active")
	if got := cfgval.String(active["check"]); got != "restart-if-cpu-hot" {
		t.Fatalf("if.active.check = %q, want restart-if-cpu-hot", got)
	}

	// These inventories report state and their OK means nothing was found: the
	// rule fires on failure, never on a clean service.
	for _, typ := range []string{"stale_libraries", "stale_binary", "private_tmp", "strays"} {
		t.Run(typ, func(t *testing.T) {
			tree, errs := resolveWatchService(t, `
watches:
  restart-if-found:
    check: { type: `+typ+`, severity: warning }
    then: { action: restart }
`)
			if len(errs) != 0 {
				t.Fatalf("resolve errors = %v", errs)
			}
			condition := nested(t, tree, "rules", "restart-if-found", "if")
			if failed, _ := condition["failed"].(map[string]any); cfgval.String(failed["check"]) != "restart-if-found" {
				t.Fatalf("if = %v, want failed polarity", condition)
			}
		})
	}
}

// A verdictless check never grades the rule that tests it, so the generated
// rule carries the severity the check declares; a check with a verdict keeps
// grading its rule through its result, levels included.
func TestExpandServiceWatchesGradeVerdictlessAlerts(t *testing.T) {
	tree, errs := resolveWatchService(t, `
watches:
  alert-if-libraries-replaced:
    check: { type: stale_libraries, severity: warning }
    then: { action: alert, message: "old libraries" }
  alert-if-memory-high:
    check:
      type: metric
      scope: service
      name: memory
      op: ">"
      value: 30%
      severity: warning
      levels: { error: { op: ">", value: 50% } }
    then: { action: alert, message: "memory" }
`)
	if len(errs) != 0 {
		t.Fatalf("resolve errors = %v", errs)
	}
	if got := cfgval.String(nested(t, tree, "rules", "alert-if-libraries-replaced")["severity"]); got != "warning" {
		t.Fatalf("verdictless alert severity = %q, want warning", got)
	}
	if got, ok := nested(t, tree, "rules", "alert-if-memory-high")["severity"]; ok {
		t.Fatalf("graded alert severity = %v, want none: its check result grades it", got)
	}
}

func TestExpandServiceWatchesStaleLibrariesPolarity(t *testing.T) {
	rule := resolveWatchRule(t, `
watches:
  libraries:
    check: { type: stale_libraries }
    then: { action: alert, message: "loaded libraries were replaced" }
`, "libraries", "alert")
	condition := nested(t, rule, rules.RuleFieldIf)
	for _, tc := range []struct {
		name   string
		result checks.Result
		want   bool
	}{
		{name: "current libraries", result: checks.Result{OK: true}},
		{name: "replaced libraries", result: checks.Result{}, want: true},
		{name: "advisory libraries", result: checks.Result{ActionBlocked: true}, want: true},
		{name: "skipped inventory", result: checks.Result{OK: true, Skipped: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.result.Reports = checks.ReportsState
			eval := rules.Evaluator{Cache: map[string]checks.Result{"libraries": tc.result}}
			got, err := eval.EvalRule(t.Context(), rules.Rule{
				Type: rules.RuleAlert, If: condition, Actions: []rules.Action{{Type: rules.ActionAlert}},
			})
			if err != nil || got != tc.want {
				t.Fatalf("library alert = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestExpandServiceWatchesGuard(t *testing.T) {
	rule := resolveWatchRule(t, `
watches:
  block-restart-if-tcp-down:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: block, blocks: [restart, start], message: "tcp down" }
`, "block-restart-if-tcp-down", "guard")
	if got := cfgval.StringList(rule["blocks"]); len(got) != 2 || got[0] != "restart" || got[1] != "start" {
		t.Fatalf("rule blocks = %v, want [restart start] at the rule level", got)
	}
	then := nested(t, rule, "then")
	if got := cfgval.String(then["message"]); got != "tcp down" {
		t.Fatalf("then.message = %q, want carried through", got)
	}
}

func TestExpandServiceWatchesAlert(t *testing.T) {
	rule := resolveWatchRule(t, `
watches:
  alert-if-fds-high:
    check: { type: metric, scope: service, name: fds, op: ">", value: 50000 }
    within: { cycles: 10, min_matches: 3 }
    clear: { cycles: 10 }
    then: { action: alert, message: "fds high", notify: [ops] }
`, "alert-if-fds-high", "alert")
	// notify is an entry-level rule field, not part of then.
	if got := cfgval.StringList(rule["notify"]); len(got) != 1 || got[0] != "ops" {
		t.Fatalf("rule notify = %v, want [ops] at the rule level", got)
	}
	within := nested(t, rule, "within")
	if got := cfgval.String(within["min_matches"]); got != "3" {
		t.Fatalf("within.min_matches = %q, want 3 (copied)", got)
	}
	clearWin := nested(t, rule, "clear")
	if got := cfgval.String(clearWin["cycles"]); got != "10" {
		t.Fatalf("clear.cycles = %q, want 10 (copied from watch)", got)
	}
}

func TestExpandServiceWatchesLeavesFireAndForget(t *testing.T) {
	// A watch with a fire-and-forget then (hook/notify) is NOT desugared.
	tree, errs := resolveWatchService(t, `
watches:
  worker-count:
    check: { type: process_count, count: { op: ">", value: 40 } }
    for: { cycles: 5 }
    then: { notify: [ops] }
`)
	if len(errs) != 0 {
		t.Fatalf("resolve errors = %v", errs)
	}
	if _, ok := tree["watches"].(map[string]any)["worker-count"]; !ok {
		t.Fatalf("fire-and-forget watch must remain under watches:, got %v", tree["watches"])
	}
	if _, ok := tree["rules"]; ok {
		t.Fatalf("fire-and-forget watch must not generate a rule, got rules = %v", tree["rules"])
	}
}

func TestExpandServiceWatchesCheckOnly(t *testing.T) {
	tree, errs := resolveWatchService(t, `
watches:
  service:
    verify: true
    check: { type: service, expect: active }
`)
	if len(errs) != 0 {
		t.Fatalf("resolve errors = %v", errs)
	}
	if _, ok := tree["watches"]; ok {
		t.Fatalf("check-only watch should be removed after desugar, got %v", tree["watches"])
	}
	chk := nested(t, tree, "checks", "service")
	if got := cfgval.String(chk["type"]); got != "service" {
		t.Fatalf("generated check type = %q, want service", got)
	}
	if got := cfgval.String(chk["expect"]); got != "active" {
		t.Fatalf("generated check expect = %q, want active", got)
	}
	if !cfgval.Bool(chk["verify"]) {
		t.Fatalf("generated check verify = %v, want true", chk["verify"])
	}
	if _, ok := tree["rules"]; ok {
		t.Fatalf("check-only watch must not generate rules, got %v", tree["rules"])
	}
}

func TestExpandServiceWatchesNameCollision(t *testing.T) {
	_, errs := resolveWatchService(t, `
checks:
  dup: { type: http, url: "http://x/" }
watches:
  dup:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: restart }
`)
	if !hasIssueSubstr(errs, "would overwrite existing check") {
		t.Fatalf("collision with an existing check should error, got %v", errs)
	}
}

func TestExpandServiceWatchesDisabledSkipsDerivedCheckAndRule(t *testing.T) {
	tree, errs := resolveWatchService(t, `
watches:
  restart-if-http-failed:
    enabled: false
    interval: 15s
    optional: true
    verify: true
    check: { type: http, url: "http://x/" }
    then: { action: restart }
`)
	if len(errs) != 0 {
		t.Fatalf("resolve errors = %v", errs)
	}
	for _, section := range []string{"checks", "rules", "watches"} {
		if _, ok := tree[section]; ok {
			t.Fatalf("disabled watch should not generate %s, got %v", section, tree[section])
		}
	}
}

func TestExpandServiceWatchesDelete(t *testing.T) {
	tree, errs := resolveWatchService(t, `
watches:
  service:
    delete: true
    check: { type: service, expect: active }
`)
	if len(errs) != 0 {
		t.Fatalf("resolve errors = %v", errs)
	}
	if _, ok := tree["checks"]; ok {
		t.Fatalf("deleted check-only watch should not generate checks, got %v", tree["checks"])
	}
	if _, ok := tree["watches"]; ok {
		t.Fatalf("deleted check-only watch should not survive, got %v", tree["watches"])
	}
}

// TestUnifiedWatchEquivalence proves a unified watch desugars to exactly the
// checks:+rules: a hand-written service would declare (same names), so the Worker
// and operation engine treat them identically.
func TestUnifiedWatchEquivalence(t *testing.T) {
	unified, errs := resolveWatchService(t, `
watches:
  restart-if-tcp:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    for: { cycles: 3 }
    then: { action: restart }
`)
	if len(errs) != 0 {
		t.Fatalf("unified resolve errors = %v", errs)
	}
	explicit, errs := resolveWatchService(t, `
checks:
  restart-if-tcp: { type: tcp, host: 127.0.0.1, port: 80 }
rules:
  restart-if-tcp:
    type: remediation
    if: { failed: { check: restart-if-tcp } }
    for: { cycles: 3 }
    then: { action: restart }
`)
	if len(errs) != 0 {
		t.Fatalf("explicit resolve errors = %v", errs)
	}
	if !reflect.DeepEqual(unified["checks"], explicit["checks"]) {
		t.Fatalf("checks differ:\n unified=%#v\n explicit=%#v", unified["checks"], explicit["checks"])
	}
	if !reflect.DeepEqual(unified["rules"], explicit["rules"]) {
		t.Fatalf("rules differ:\n unified=%#v\n explicit=%#v", unified["rules"], explicit["rules"])
	}
}

func TestValidateUnifiedWatchActions(t *testing.T) {
	base := "name: svc\nservice: x\npolicy: { cooldown: 5m }\n"
	cases := []struct{ name, body, want string }{
		{"action+hook mixing", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: restart, hook: { command: [echo] } }
`, "cannot be combined with an action"},
		{"block without blocks", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: block }
`, "requires a non-empty blocks"},
		{"blocks without block", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: restart, blocks: [restart] }
`, "blocks is only valid with action: block"},
		{"block without message", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: block, blocks: [restart] }
`, "message is required with action: block"},
		{"alert without message", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: alert }
`, "message is required with action: alert"},
		{"invalid action", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: reboot }
`, "is not one of restart"},
		{"blocks entry not an operation", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: block, blocks: [alert] }
`, "must be an operation action"},
		{"block with notify", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: block, blocks: [restart], notify: [ops] }
`, "guard rules do not notify"},
		{"notify interval on rule action", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: alert, notify: [ops], notify_interval: 30m }
`, "then.notify_interval is not supported with an action"},
		{"missing check type", `watches:
  w:
    check: {}
    then: { action: restart }
`, "check.type is required"},
		{"non-boolean dry_run", `watches:
  w:
    dry_run: "yes"
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: restart }
`, "watches.w.dry_run must be a boolean"},
		{"dry_run on a guard", `watches:
  w:
    dry_run: true
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: block, blocks: [restart], message: busy }
`, "watches.w.dry_run is not supported with action: block"},
		{"policy on an action", `watches:
  w:
    policy: { cooldown: 7h }
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: restart }
`, "watches.w.policy is not supported on a watch that becomes a check or rule"},
		{"monitor on an action", `watches:
  w:
    monitor: disabled
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: restart }
`, "watches.w.monitor is not supported on a watch that becomes a check or rule"},
		{"monitor on a check-only watch", `watches:
  w:
    monitor: disabled
    check: { type: tcp, host: 127.0.0.1, port: 80 }
`, "watches.w.monitor is not supported on a watch that becomes a check or rule"},
		// The window used to be dropped silently: the check opened its
		// incident on the first failed cycle the operator meant to absorb.
		{"for on a check-only watch", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    for: { cycles: 2 }
`, "watches.w.for is not supported on a watch with no then"},
		{"within on a check-only watch", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    within: { cycles: 5, min_matches: 3 }
`, "watches.w.within is not supported on a watch with no then"},
		{"clear on a check-only watch", `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    clear: { cycles: 2 }
`, "watches.w.clear is not supported on a watch with no then"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues := validateService(t, base+tc.body)
			mustHave(t, issues, tc.want)
			// The unsound action never became a rule, so nothing is repeated
			// under rules.w: one issue per mistake, at the path the operator wrote.
			for _, issue := range issues {
				if strings.HasPrefix(issue.Msg, "rules.") {
					t.Fatalf("unsound watch action re-reported as a rule issue: %q", issue.Msg)
				}
			}
		})
	}
}

// TestPromotedWatchKeepsDryRunAndEmission pins what a watch hands to the rule
// it becomes. dry_run used to be dropped there, so a watch declared as a
// rehearsal restarted the service for real.
func TestPromotedWatchKeepsDryRunAndEmission(t *testing.T) {
	for _, tc := range []struct{ name, then, wantType string }{
		{"remediation", "{ action: restart }", "remediation"},
		{"alert", "{ action: alert, message: down }", "alert"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree, errs := resolveWatchService(t, `watches:
  w:
    dry_run: true
    emission: { events: every_cycle }
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: `+tc.then+"\n")
			if len(errs) != 0 {
				t.Fatalf("resolve errors = %v", errs)
			}
			parsed, warnings := rules.ParseRules(tree)
			if len(warnings) != 0 || len(parsed) != 1 {
				t.Fatalf("ParseRules = %v, warnings %v", parsed, warnings)
			}
			rule := parsed[0]
			if string(rule.Type) != tc.wantType || !rule.DryRun {
				t.Fatalf("rule type %q DryRun %v, want %s simulated", rule.Type, rule.DryRun, tc.wantType)
			}
			if rule.Emission.Events != emission.ModeEveryCycle {
				t.Fatalf("emission = %+v, want the watch's every_cycle", rule.Emission)
			}
		})
	}
	t.Run("absent stays real", func(t *testing.T) {
		rule := resolveWatchRule(t, `watches:
  w:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    then: { action: restart }
`, "w", "remediation")
		if _, present := rule[rules.RuleFieldDryRun]; present {
			t.Fatalf("rule = %v, want no dry_run", rule)
		}
	})
}

func TestValidateRuleDryRun(t *testing.T) {
	base := `name: svc
service: x
policy: { cooldown: 5m }
checks:
  web: { type: tcp, host: 127.0.0.1, port: 80 }
`
	cases := []struct{ name, rule, want string }{
		{"boolean", "{ type: remediation, dry_run: true, if: { failed: { check: web } }, then: { action: restart } }", ""},
		{"not a boolean", `{ type: remediation, dry_run: "no", if: { failed: { check: web } }, then: { action: restart } }`, "rules.r.dry_run must be a boolean"},
		{"guard", "{ type: guard, dry_run: true, blocks: [restart], if: { failed: { check: web } }, then: { action: block, message: busy } }", "rules.r.dry_run is not supported on a guard rule"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues := validateService(t, base+"rules:\n  r: "+tc.rule+"\n")
			if tc.want == "" {
				mustNotHave(t, issues, "rules.r")
				return
			}
			mustHave(t, issues, tc.want)
		})
	}
}

// A watch guard may block the manual-only operations too, as a service
// guard can: a backup window must be able to forbid pausing the VM.
func TestValidateUnifiedWatchGuardBlocksManualOperations(t *testing.T) {
	base := "name: svc\nservice: x\npolicy: { cooldown: 5m }\n"
	service := base + "watches:\n  w:\n    check: { type: tcp, host: 127.0.0.1, port: 80 }\n    then: { action: block, message: backup, blocks: [pause, repair] }\n"
	if issues := validateService(t, service); len(issues) != 0 {
		t.Fatalf("issues = %v, want none", issues)
	}
}

func TestValidateUnifiedWatchOperationActions(t *testing.T) {
	base := "name: svc\nservice: x\npolicy: { cooldown: 5m }\n"
	for _, action := range []rules.ActionType{
		rules.ActionStart,
		rules.ActionStop,
		rules.ActionRestart,
		rules.ActionReload,
		rules.ActionResume,
	} {
		t.Run(string(action), func(t *testing.T) {
			service := base + "watches:\n  w:\n    check: { type: tcp, host: 127.0.0.1, port: 80 }\n    then: { action: " + string(action) + " }\n"
			if issues := validateService(t, service); len(issues) != 0 {
				t.Fatalf("action %q issues = %v, want none", action, issues)
			}
		})
	}
}

// TestUnifiedWatchCoexistsWithRules covers a service carrying both a kept rule
// (a shape the desugar does not migrate) and a migrated watch: the desugar must
// append to the existing rules map, not clobber it.
func TestUnifiedWatchCoexistsWithRules(t *testing.T) {
	tree, errs := resolveWatchService(t, `
rules:
  restart-if-lib-changed:
    type: remediation
    if: { changed: { path: /usr/lib/x.so } }
    then: { action: restart }
watches:
  restart-if-tcp-failed:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    for: { cycles: 3 }
    then: { action: restart }
`)
	if len(errs) != 0 {
		t.Fatalf("resolve errors = %v", errs)
	}
	rules := nested(t, tree, "rules")
	if _, ok := rules["restart-if-lib-changed"]; !ok {
		t.Fatalf("the kept changed-rule must survive, got %v", rules)
	}
	if _, ok := rules["restart-if-tcp-failed"]; !ok {
		t.Fatalf("the migrated watch must desugar into the same rules map, got %v", rules)
	}
}

func hasIssueSubstr(errs []string, sub string) bool {
	for _, e := range errs {
		if strings.Contains(e, sub) {
			return true
		}
	}
	return false
}

// A watch that declares no `then:` is promoted to a plain check and its entry is
// removed, so no rule is generated for it (nor could it carry a `for:` window,
// which TestValidateUnifiedWatchActions refuses there). `optional` lives inside
// the check itself and survives the promotion, which is what keeps a transient
// breach a warning instead of an unavailable service.
func TestCheckOnlyWatchKeepsOptionalAndGeneratesNoRule(t *testing.T) {
	tree, errs := resolveWatchService(t, `
watches:
  cluster:
    interval: 2m
    check:
      type: gluster_cluster
      optional: true
      volumes:
        images:
          bricks: 2
          self_heal: true
          max_heal_entries: 0
          max_split_brain_entries: 0
`)
	if len(errs) != 0 {
		t.Fatalf("resolve errors = %v", errs)
	}

	check := nested(t, tree, "checks", "cluster")
	if !cfgval.Bool(check["optional"]) {
		t.Fatal("optional must survive the promotion; it is what keeps a transient breach a warning")
	}
	if ruleMap, ok := tree["rules"].(map[string]any); ok {
		if _, exists := ruleMap["cluster"]; exists {
			t.Fatal("a check-only watch generates no rule")
		}
	}
}

// TestArtifactCheckGatesOnlyOnAServiceCheck pins that the generated pidfile, socket
// and lockfile checks are gated only on a `service` check the service has.
// Disabling or deleting the inherited watch, which the merge rules allow, failed
// validation on a requirement the operator never wrote.
func TestArtifactCheckGatesOnlyOnAServiceCheck(t *testing.T) {
	catalog := `
name: base
service: base
pidfile: /run/base.pid
socket: /run/base.sock
lockfile: /run/base.lock
watches:
  service:
    check: { type: service, expect: active }
`
	cases := []struct {
		name, override string
		gated          bool
	}{
		{"inherited watch", "", true},
		{"disabled watch", "watches:\n  service: { enabled: false }\n", false},
		{"deleted watch", "watches:\n  service: { delete: true }\n", false},
		{"watch with a rule action", "watches:\n  service: { then: { action: alert, message: down } }\n", true},
		{"watch with a hook", "watches:\n  service: { then: { hook: { command: [/bin/true] } } }\n", false},
		{"disabled check keeps its entry", "watches:\n  service: { delete: true }\nchecks:\n  service: { type: service, expect: active, enabled: false }\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfig(t, writeConfig(t, map[string]string{
				"sermo.yml":                 baseGlobal,
				"catalog/services/base.yml": catalog,
				"services/svc.yml":          "name: svc\nuses: base\n" + tc.override,
			}))
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			mustNotHave(t, Validate(cfg), "requires")
			resolved, errs := cfg.Resolve("svc")
			if len(errs) != 0 {
				t.Fatalf("Resolve() errors = %v", errs)
			}
			for _, name := range []string{artifactPidfile, artifactSocket, artifactLockfile} {
				_, gated := nested(t, resolved.Tree, "checks", name)[keyRequires]
				if gated != tc.gated {
					t.Fatalf("%s gated = %v, want %v", name, gated, tc.gated)
				}
			}
		})
	}
}
