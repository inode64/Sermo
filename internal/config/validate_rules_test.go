package config

import (
	"cmp"
	"strings"
	"testing"
)

func TestValidateMultiAction(t *testing.T) {
	issues := validateService(t, `
name: svc
service: x
checks:
  http: { type: http, url: "http://127.0.0.1/" }
rules:
  ok-multi:
    type: remediation
    if: { failed: { check: http } }
    then:
      actions:
        - { type: alert, message: "down, restarting" }
        - { type: restart }
  bad-multi:
    type: remediation
    if: { failed: { check: http } }
    then:
      actions:
        - { type: alert }
        - { type: explode }
`)
	// The valid multi-action rule must not be flagged.
	mustNotHave(t, issues, "ok-multi")
	mustHave(t, issues, "action alert requires a non-empty message")
	mustHave(t, issues, `then.action "explode" is not one of`)
}

// A misspelt window key would drop the window and let the restart act on the
// first failing cycle, so rule and service-watch entries reject unknown keys.
func TestValidateRejectsUnknownRuleAndWatchKeys(t *testing.T) {
	issues := validateService(t, `
name: svc
service: x
checks:
  http: { type: http, url: "http://127.0.0.1/" }
rules:
  restart-if-down:
    type: remediation
    if: { failed: { check: http } }
    fro: { cycles: 3 }
    then: { action: restart }
watches:
  port:
    check: { type: tcp, host: 127.0.0.1, port: 80 }
    fro: { cycles: 3 }
    then: { action: restart }
`)
	mustHave(t, issues, "rules.restart-if-down.fro is not supported")
	mustHave(t, issues, "watches.port.fro is not supported")
}

func TestValidateClearWindowSection(t *testing.T) {
	issues := validateService(t, `
name: svc
service: x
clear_window: { cycles: 2, min_matches: 1 }
`)
	mustHave(t, issues, "clear_window.min_matches is not supported")

	issues = validateService(t, `
name: svc
service: x
clear_window: { cycles: 2, duration: 4m }
`)
	mustHave(t, issues, "clear_window cannot define both cycles and duration")

	issues = validateService(t, `
name: svc
service: x
clear_window: { cycles: 1 }
`)
	mustNotHave(t, issues, "clear_window")
}

func TestValidateSystemMetricOnlyInAlert(t *testing.T) {
	issues := validateService(t, `
name: svc
service: x
rules:
  bad:
    type: remediation
    if: { metric: { scope: system, name: total_cpu, op: ">", value: 90% } }
    then: { action: restart }
  bad-inline:
    type: remediation
    if: { failed: { metric: { scope: system, name: total_cpu, op: ">", value: 90% } } }
    then: { action: restart }
  ok-alert:
    type: alert
    if: { metric: { scope: system, name: total_cpu, op: ">", value: 90% } }
    then: { action: alert, message: "machine hot" }
  ok-alert-inline:
    type: alert
    if: { failed: { metric: { scope: system, name: total_cpu, op: ">", value: 90% } } }
    then: { action: alert, message: "machine hot" }
`)
	mustHave(t, issues, "scope: system metric is only allowed in alert rules")
	// The alert rule's identical condition must NOT be flagged.
	for _, is := range issues {
		if strings.Contains(is.Msg, "ok-alert") && strings.Contains(is.Msg, "system metric") {
			t.Fatalf("alert rule wrongly flagged: %v", is)
		}
	}
}

func TestValidateMetricFormValidCombinations(t *testing.T) {
	// memory has both forms; cpu accepts %; load accepts absolute.
	issues := validateService(t, `
name: svc
service: x
rules:
  mem-pct: { type: alert, if: { metric: { name: memory, op: ">", value: 40% } }, then: { action: alert, message: m } }
  mem-abs: { type: alert, if: { metric: { name: memory, op: ">", value: 1000000 } }, then: { action: alert, message: m } }
  cpu-pct: { type: alert, if: { metric: { name: cpu, op: ">", value: 80% } }, then: { action: alert, message: m } }
  load:    { type: alert, if: { metric: { scope: system, name: load1, op: ">", value: 4 } }, then: { action: alert, message: m } }
`)
	for _, is := range issues {
		if strings.Contains(is.Msg, "threshold") && strings.Contains(is.Msg, "form") {
			t.Fatalf("valid metric form wrongly flagged: %v", is)
		}
	}
}

func TestValidateIndirectSystemMetricInRemediation(t *testing.T) {
	issues := validateService(t, `
name: svc
service: x
checks:
  machine-hot: { type: metric, scope: system, name: total_cpu, op: ">", value: 90% }
rules:
  bad:
    type: remediation
    if: { active: { check: machine-hot } }
    then: { action: restart }
  ok-alert:
    type: alert
    if: { active: { check: machine-hot } }
    then: { action: alert, message: m }
`)
	mustHave(t, issues, `references system metric check "machine-hot", which is only allowed in alert rules`)
	// The alert rule referencing the same check must not be flagged.
	for _, is := range issues {
		if strings.Contains(is.Msg, "ok-alert") && strings.Contains(is.Msg, "system metric") {
			t.Fatalf("alert rule wrongly flagged: %v", is)
		}
	}
}

func TestValidateSystemTotalSwapMetric(t *testing.T) {
	good := validateService(t, `
name: svc
service: x
rules:
  swap-alert:
    type: alert
    if: { metric: { scope: system, name: total_swap, op: ">", value: 80% } }
    then: { action: alert, message: "swap high" }
`)
	if len(good) != 0 {
		t.Fatalf("total_swap should be in the system metric catalog, got %v", good)
	}
}

// TestValidateRuleTypeActionCoupling sharpens the rule-type distinction:
// operation actions belong to remediation rules only, and a remediation rule
// must carry one — an alert-only remediation (or an alert rule with a restart)
// would otherwise validate and then silently not do what it reads like.
func TestValidateRuleTypeActionCoupling(t *testing.T) {
	rule := func(rtype, then string) string {
		return "name: svc\nservice: x\nchecks:\n  c: { type: tcp, host: 127.0.0.1, port: 80 }\nrules:\n  r:\n    type: " + rtype + "\n    if: { failed: { check: c } }\n" + then
	}
	mustHave(t, validateService(t, rule("remediation", "    then: { action: alert, message: m }\n")),
		"remediation requires an operation action")
	mustHave(t, validateService(t, rule("alert", "    then: { action: restart }\n")),
		"only remediation rules may use action restart")
	mustHave(t, validateService(t, rule("guard", "    blocks: [restart]\n    then:\n      actions: [ { type: block, message: m }, { type: stop } ]\n")),
		"only remediation rules may use action stop")
	if issues := validateService(t, rule("remediation", "    then: { action: reload }\n")); hasIssue(issues, "rules.r") {
		t.Fatalf("a reload remediation must be valid, got %v", issues)
	}
	if issues := validateService(t, rule("remediation", "    then: { action: resume }\n")); hasIssue(issues, "rules.r") {
		t.Fatalf("a resume remediation must be valid, got %v", issues)
	}
}

// TestValidateMetricConditionMustBeAMapping pins that a condition the evaluator
// can only fail on is refused: a scalar metric passed validation, then errored on
// every cycle, so its remediation never fired.
func TestValidateMetricConditionMustBeAMapping(t *testing.T) {
	cases := []struct{ name, condition string }{
		{"scalar", `{ metric: "cpu > 90" }`},
		{"empty", `{ metric: null }`},
		{"nested", `{ not: { metric: "cpu > 90" } }`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues := validateService(t, "name: svc\nservice: svc\nrules:\n  r:\n    type: remediation\n    if: "+tc.condition+"\n    then: { action: restart }\n")
			mustHave(t, issues, "metric must be a mapping")
		})
	}
}

// A key the evaluator never reads is a condition or an action that silently
// does not apply, so every level of the rule grammar rejects it by name.
func TestValidateRuleGrammarRejectsWhatTheEvaluatorIgnores(t *testing.T) {
	tests := []struct {
		name, cond, then string
		want             string // empty: the rule is valid
	}{
		{name: "second operator misspelt", cond: "{ failed: { check: http }, nto: { active: { check: http } } }", want: "rules.r.if.nto is not supported"},
		{name: "nested operator misspelt", cond: "{ and: [ { failed: { check: http } }, { actve: { check: http } } ] }", want: "rules.r.if.and[1].actve is not supported"},
		{name: "probe reference", cond: "{ failed: { check: http, cycles: 3 } }", want: "rules.r.if.failed.cycles is not supported"},
		{name: "file", cond: "{ file: { path: /run/x, exist: false } }", want: "rules.r.if.file.exist is not supported"},
		{name: "service", cond: "{ service: { state: active, unit: y } }", want: "rules.r.if.service.unit is not supported"},
		{name: "service without state", cond: "{ service: {} }", want: `rules.r.if.service.state "" is not one of`},
		{name: "service scalar", cond: "{ service: active }", want: "rules.r.if.service must be a mapping"},
		{name: "metric", cond: `{ metric: { scope: service, name: memory, op: ">", value: 1000, windw: 5m } }`, want: "rules.r.if.metric.windw is not supported"},
		{name: "process", cond: "{ process: { exe: /usr/bin/x, usr: root } }", want: "rules.r.if.process.usr is not supported"},
		{name: "changed path", cond: "{ changed: { path: /etc/x, level: minor } }", want: "rules.r.if.changed.level is not supported"},
		{name: "command", cond: "{ command: { command: [/bin/true], timeout: 2s, expect_exti: 3 } }", want: "rules.r.if.command.expect_exti is not supported"},
		{name: "command compared with an earlier run", cond: "{ command: { command: [/bin/true], timeout: 2s, on_change: true } }", want: "rules.r.if.command.on_change is not supported"},
		{name: "command probe", cond: "{ failed: { command: { command: [/bin/true], timeout: 2s, expect_exti: 3 } } }", want: "rules.r.if.failed.command.expect_exti is not supported"},
		{name: "metric probe", cond: `{ active: { metric: { scpe: system, name: total_cpu, op: ">", value: 90% } } }`, want: "rules.r.if.active.metric.scpe is not supported"},
		{name: "process probe", cond: "{ active: { process: { exe: /usr/bin/x, usr: root } } }", want: "rules.r.if.active.process.usr is not supported"},
		{name: "file pattern", cond: "{ file: { path: /run/backup/*.lock } }", want: `rules.r.if.file.path "/run/backup/*.lock" must be one literal path`},
		{name: "file list", cond: "{ file: { path: [/run/a, /run/b] } }", want: "rules.r.if.file requires a path"},
		{name: "changed pattern", cond: "{ changed: { path: /etc/app/*.conf } }", want: `rules.r.if.changed.path "/etc/app/*.conf" must be one literal path`},
		{name: "inline counter", cond: `{ active: { swap: { metric: io, delta: { op: ">", value: 100 } } } }`, want: "rules.r.if.active.swap compares with an earlier sample"},
		{name: "inline growth", cond: `{ active: { count: { path: /var/spool/x, delta: { op: ">", value: 10 }, within: 5m } } }`, want: "rules.r.if.active.count compares with an earlier sample"},
		{name: "inline event", cond: "{ not: { active: { oom: {} } } }", want: "rules.r.if.not.active.oom compares with an earlier sample"},
		{name: "inline change option", cond: "{ failed: { ssh: { port: 22, on_change: true } } }", want: "rules.r.if.failed.ssh.on_change compares with an earlier sample"},
		{name: "inline certificate change", cond: "{ failed: { cert: { path: /etc/ssl/x.pem, on_issuer_change: true } } }", want: "rules.r.if.failed.cert.on_issuer_change compares with an earlier sample"},
		{name: "inline increase", cond: "{ failed: { redis: { max_increase: { evicted_keys: 5 }, within: 5m } } }", want: "rules.r.if.failed.redis.max_increase compares with an earlier sample"},
		{name: "action list item key", then: "{ actions: [ { type: alert, mesage: x, message: y } ] }", want: "rules.r.then.actions[0].mesage is not supported"},
		{name: "action list item without type", then: "{ actions: [ { type: alert, message: y }, { action: restart } ] }", want: `then.action "" is not one of`},
		{name: "action list item scalar", then: "{ actions: [ { type: alert, message: y }, restart ] }", want: "rules.r.then.actions[1] must be a mapping"},
		{name: "action list scalar", then: "{ actions: restart }", want: "rules.r.then.actions requires a non-empty list"},
		{name: "action beside the list", then: "{ action: alert, actions: [ { type: alert, message: y } ] }", want: "rules.r.then.actions cannot be combined with action"},
		{name: "then key", then: "{ action: alert, message: y, notfy: [ops] }", want: "rules.r.then.notfy is not supported"},
		{name: "then without action", then: "{ message: y }", want: `then.action "" is not one of`},

		{name: "every leaf", cond: `
      and:
        - { failed: { check: http } }
        - { not: { service: { state: failed } } }
        - { file: { path: /run/x, exists: false } }
        - { process: { exe_any: [/usr/bin/x], user: root, state: running, timeout: 2s } }
        - { metric: { scope: service, name: memory, op: ">", value: 1000 } }
        - { changed: { path: /etc/x } }
        - { command: { command: [/bin/true], timeout: 2s, skip_when_idle: virtqemud, summary: "exit ${value}" } }
        - { failed: { command: { command: [/bin/true], expect_stdout: ok, severity: warning, summary: "${value}" } } }
        - { active: { metric: { name: memory, op: ">", value: 1000, timeout: 2s } } }
        - { failed: { tcp: { host: 127.0.0.1, port: 80 } } }
        - { failed: { ssh: { port: 22, on_change: false } } }
        - { active: { size: { path: /var/log/app, max: 5G } } }
        - { active: { net: { interface: eth0, metric: state, expect: down } } }`},
		{name: "single action", then: "{ action: alert, message: y }"},
		{name: "action list", then: "{ actions: [ { type: alert, message: y } ] }"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			issues := validateService(t, `
name: svc
service: x
checks:
  http: { type: http, url: "http://127.0.0.1/" }
rules:
  r:
    type: alert
    if: `+cmp.Or(tc.cond, "{ failed: { check: http } }")+`
    then: `+cmp.Or(tc.then, "{ action: alert, message: y }")+`
`)
			if tc.want == "" {
				mustNotHave(t, issues, "rules.r")
				return
			}
			mustHave(t, issues, tc.want)
		})
	}
}

// An operation builds its checks anew, so a guard only ever sees the sample that
// sets the baseline of a check that measures a change.
func TestValidateGuardRejectsACheckThatComparesSamples(t *testing.T) {
	issues := validateService(t, `
name: svc
service: x
checks:
  disk: { type: diskio, device: sda, util_pct: { op: ">", value: 90 } }
  nic: { type: net, interface: eth0, metric: errors, delta: { op: ">", value: 0 } }
  paging: { type: swap, metric: io, delta: { op: ">", value: 100 } }
  spool: { type: count, path: /var/spool/x, delta: { op: ">", value: 10 }, within: 5m }
  growth: { type: size, path: /var/log/app, grow_by: 1G, within: 1h, max: "" }
  errors: { type: log, path: /var/log/app.log, regex: error, count: { op: ">", value: 3 }, within: 5m }
  kills: { type: oom }
  dumps: { type: coredump }
  carrier: { type: net, interface: eth0, metric: state, on: change }
  speed: { type: net, interface: eth0, metric: speed, on: change }
  peer: { type: icmp, host: 192.0.2.1, metric: state, on: change }
  jitter: { type: icmp, host: 192.0.2.1, metric: latency, change: { delta: 20 } }
  leaking: { type: strays, max_increase: 5, within: 1h }

  link: { type: net, interface: eth0, metric: state, expect: up, on: change }
  swapped: { type: swap, metric: usage, used_pct: { op: ">", value: 80 } }
  queued: { type: count, path: /var/spool/x, count: { op: ">", value: 10 } }
  full: { type: size, path: /var/log/app, grow_by: 1G, within: 1h, max: 20G }
  distant: { type: icmp, host: 192.0.2.1, metric: latency, threshold: { op: ">", value: 100 } }
  strays: { type: strays, max: 10, max_increase: 5, within: 1h }
rules:
  guard-samples:
    type: guard
    blocks: [restart]
    if:
      or:
        - { active: { check: disk } }
        - { not: { failed: { check: nic } } }
        - { active: { check: paging } }
        - { active: { check: spool } }
        - { active: { check: growth } }
        - { active: { check: errors } }
        - { active: { check: kills } }
        - { active: { check: dumps } }
        - { active: { check: carrier } }
        - { active: { check: speed } }
        - { active: { check: peer } }
        - { active: { check: jitter } }
        - { failed: { check: leaking } }
    then: { action: block, message: m }
  guard-app: { type: guard, blocks: [restart], if: { changed: { app: containerd } }, then: { action: block, message: m } }
  guard-level:
    type: guard
    blocks: [restart]
    if:
      or:
        - { failed: { check: link } }
        - { active: { check: swapped } }
        - { active: { check: queued } }
        - { active: { check: full } }
        - { active: { check: distant } }
        - { failed: { check: strays } }
        - { changed: { path: /etc/app.conf } }
    then: { action: block, message: m }
  guard-disabled: { type: guard, enabled: false, blocks: [restart], if: { active: { check: disk } }, then: { action: block, message: m } }
  alert-paging: { type: alert, if: { active: { check: paging } }, then: { action: alert, message: m } }
watches:
  watch-disk:
    check: { type: diskio, device: sda, util_pct: { op: ">", value: 90 } }
    then: { action: block, blocks: [restart], message: m }
`)
	const reason = ", which measures the change since its previous sample: an operation takes only the first one, so this guard cannot tell when to block"
	for _, check := range []string{"disk", "nic", "paging", "spool", "growth", "errors", "kills", "dumps", "carrier", "speed", "peer", "jitter", "leaking"} {
		mustHave(t, issues, `rules.guard-samples reads check "`+check+`"`+reason)
	}
	mustHave(t, issues, `rules.watch-disk reads check "watch-disk"`+reason)
	mustHave(t, issues, `rules.guard-app waits for a new version of app "containerd"`)
	mustNotHave(t, issues, "guard-level")
	mustNotHave(t, issues, "guard-disabled")
	mustNotHave(t, issues, "alert-paging")
}

// A disabled check never runs, so a rule that reads it has no verdict; a rule
// that is disabled with it reads nothing.
func TestValidateRuleOverADisabledCheck(t *testing.T) {
	issues := validateService(t, `
name: svc
service: x
checks:
  backup: { type: process, exe: /usr/bin/pg_dump, enabled: false }
  containerd-version: { type: command, command: [/usr/bin/containerd, --version], enabled: false }
rules:
  guard-on: { type: guard, blocks: [restart], if: { active: { check: backup } }, then: { action: block, message: m } }
  alert-on: { type: alert, if: { not: { failed: { check: backup } } }, then: { action: alert, message: m } }
  guard-off: { type: guard, enabled: false, blocks: [restart], if: { active: { check: backup } }, then: { action: block, message: m } }
  dangling-off: { type: guard, enabled: false, blocks: [restart], if: { active: { check: gone } }, then: { action: block, message: m } }
  misspelt-off: { type: guard, enabled: false, bloks: [restart] }
  upgraded: { type: alert, if: { changed: { app: containerd } }, then: { action: alert, message: m } }
`)
	mustHave(t, issues, `rules.guard-on reads check "backup", which is disabled`)
	mustHave(t, issues, `rules.alert-on reads check "backup", which is disabled`)
	mustNotHave(t, issues, "guard-off")
	mustNotHave(t, issues, "dangling-off")
	mustHave(t, issues, "rules.misspelt-off.bloks is not supported")
	mustNotHave(t, issues, "rules.upgraded")
}
