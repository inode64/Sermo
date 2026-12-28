package config

import (
	"maps"
	"reflect"
	"strings"
	"testing"

	"sermo/internal/checks"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/severity"
)

func staleBinaryTree(extra map[string]any) map[string]any {
	tree := map[string]any{
		keyName:        "ovs-vswitchd",
		keyDisplayName: "Open vSwitch Server",
		"processes": map[string]any{
			"main": map[string]any{"exe": "/usr/bin/ovs-vswitchd", "user": "root"},
		},
	}
	maps.Copy(tree, extra)
	return tree
}

func staleBinaryGeneratedRule(t *testing.T, tree map[string]any) map[string]any {
	t.Helper()
	if errs := expandStaleBinary(tree); len(errs) > 0 {
		t.Fatalf("expandStaleBinary: %v", errs)
	}
	ruleMap, ok := tree[rules.SectionRules].(map[string]any)
	if !ok {
		t.Fatal("no rules section generated")
	}
	rule, ok := ruleMap[staleBinaryRuleName].(map[string]any)
	if !ok {
		t.Fatalf("rule %q not generated", staleBinaryRuleName)
	}
	return rule
}

// The flag absent means allowed, the convention restart_on_change already uses.
func TestStaleBinaryDefaultAllowsRestart(t *testing.T) {
	tree := staleBinaryTree(nil)
	rule := staleBinaryGeneratedRule(t, tree)

	if got := rule[rules.RuleFieldType]; got != string(rules.RuleRemediation) {
		t.Fatalf("want a remediation rule, got %v", got)
	}
	if got := ruleActionTypes(t, rule); len(got) != 2 || got[0] != "alert" || got[1] != "restart" {
		t.Fatalf("want alert then restart, got %v", got)
	}
	// A replaced binary is a warning: the service still serves, the old version.
	if got := rule[rules.RuleFieldSeverity]; got != string(severity.Warning) {
		t.Fatalf("stale-binary rule severity = %v, want warning", got)
	}
	checksMap, _ := tree[sectionChecks].(map[string]any)
	entry, _ := checksMap[StaleBinaryCheckName].(map[string]any)
	if entry[checks.CheckKeyType] != checks.CheckTypeStaleBinary {
		t.Fatalf("stale-binary check not injected: %v", checksMap)
	}
	if entry[checks.CheckKeyReports] != checks.ReportsState {
		t.Fatalf("stale-binary reports = %v, want %q", entry[checks.CheckKeyReports], checks.ReportsState)
	}
}

// A guest's qemu is reported, but restarting the service would reboot the guest,
// so no flag can turn this rule into a restart.
func TestStaleBinaryDelegatedSelectorOnlyEverAlerts(t *testing.T) {
	for _, flag := range []any{nil, true} {
		extra := map[string]any{
			SectionControl: map[string]any{"type": "libvirt", "domain": "a"},
			"processes":    map[string]any{"main": map[string]any{"cmd": "^qemu -name guest=a,", "delegated": true}},
		}
		if flag != nil {
			extra[keyRestartOnStaleBinary] = flag
		}
		rule := staleBinaryGeneratedRule(t, staleBinaryTree(extra))
		if got := ruleActionTypes(t, rule); len(got) != 1 || got[0] != "alert" {
			t.Fatalf("flag %v: actions = %v, want the alert alone", flag, got)
		}
		if got := rule[rules.RuleFieldType]; got == string(rules.RuleRemediation) {
			t.Fatalf("flag %v: a delegated service must not get a remediation rule", flag)
		}
	}
}

// This is the OVS case. The alert and its notification survive; only the
// restart action is dropped, which also downgrades the rule to `alert` because
// a remediation rule must carry an operation action.
func TestStaleBinaryFalseKeepsAlertDropsRestart(t *testing.T) {
	rule := staleBinaryGeneratedRule(t, staleBinaryTree(map[string]any{keyRestartOnStaleBinary: false}))

	if got := rule[rules.RuleFieldType]; got != string(rules.RuleAlert) {
		t.Fatalf("want an alert rule, got %v", got)
	}
	got := ruleActionTypes(t, rule)
	if len(got) != 1 || got[0] != "alert" {
		t.Fatalf("want alert only, got %v", got)
	}
}

// The veto is scoped to this trigger. A service that forbids the stale-binary
// restart must keep every rule it declared itself, including remediation that
// restarts on a real failure.
func TestStaleBinaryFalseLeavesOtherRemediationIntact(t *testing.T) {
	own := map[string]any{
		rules.RuleFieldType: string(rules.RuleRemediation),
		rules.RuleFieldIf:   map[string]any{rules.ConditionFailed: map[string]any{rules.FieldCheck: "port"}},
		rules.RuleFieldThen: map[string]any{rules.RuleFieldAction: "restart"},
	}
	tree := staleBinaryTree(map[string]any{
		keyRestartOnStaleBinary: false,
		rules.SectionRules:      map[string]any{"restart-when-down": own},
	})

	if errs := expandStaleBinary(tree); len(errs) > 0 {
		t.Fatalf("expandStaleBinary: %v", errs)
	}
	ruleMap, _ := tree[rules.SectionRules].(map[string]any)
	kept, ok := ruleMap["restart-when-down"].(map[string]any)
	if !ok {
		t.Fatal("the service's own remediation rule was dropped")
	}
	if kept[rules.RuleFieldType] != string(rules.RuleRemediation) {
		t.Fatalf("the service's own rule must stay remediation, got %v", kept[rules.RuleFieldType])
	}
	then, _ := kept[rules.RuleFieldThen].(map[string]any)
	if then[rules.RuleFieldAction] != "restart" {
		t.Fatalf("the service's own restart action must survive, got %v", then)
	}
}

// A service that declares no selectors still has processes: the worker derives
// them from the init backend, and a replaced binary there went unreported for
// months (dmeventd showed restart_required and never alerted). Only an explicit
// empty process set and an external control backend have nothing to check.
func TestStaleBinaryAppliesUnlessNothingCanBeAttributed(t *testing.T) {
	tests := []struct {
		name string
		tree map[string]any
		want bool
	}{
		{"init-attributed", map[string]any{keyName: "kernel-thing"}, true},
		{"explicit no processes", map[string]any{keyName: "nfs", process.SectionProcesses: map[string]any{}}, false},
		{"external control", map[string]any{keyName: "n8n", SectionControl: map[string]any{"type": "docker", "container": "n8n"}}, false},
		// A domain whose profile names its qemu process kept the check before
		// the widening and keeps it now: a replaced qemu is a restart to plan.
		{"external control with processes", map[string]any{keyName: "vm-a", SectionControl: map[string]any{"type": "libvirt", "domain": "a"},
			process.SectionProcesses: map[string]any{"qemu": map[string]any{"exe": "/usr/bin/qemu-system-x86_64"}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if errs := expandStaleBinary(tt.tree); len(errs) > 0 {
				t.Fatalf("expandStaleBinary: %v", errs)
			}
			_, hasRule := tt.tree[rules.SectionRules]
			_, hasCheck := tt.tree[sectionChecks]
			if hasRule != tt.want || hasCheck != tt.want {
				t.Fatalf("rule=%v check=%v, want both %v", hasRule, hasCheck, tt.want)
			}
		})
	}
}

// The opt-out reaches the init-attributed services too: the flag was parsed and
// discarded there before.
func TestStaleBinaryFalseAppliesToInitAttributedService(t *testing.T) {
	tree := map[string]any{keyName: "kernel-thing", keyRestartOnStaleBinary: false}
	rule := staleBinaryGeneratedRule(t, tree)
	if got := rule[rules.RuleFieldType]; got != string(rules.RuleAlert) {
		t.Fatalf("rule type = %v, want alert", got)
	}
}

// A pidfile is a process selector too: those services can also run a replaced
// binary.
func TestStaleBinaryAppliesToPidfileServices(t *testing.T) {
	tree := map[string]any{keyName: "x", "pidfile": "/run/x.pid"}
	staleBinaryGeneratedRule(t, tree)
}

func TestStaleBinaryRejectsNonBoolFlag(t *testing.T) {
	errs := expandStaleBinary(staleBinaryTree(map[string]any{keyRestartOnStaleBinary: "yes"}))
	if len(errs) == 0 {
		t.Fatal("want an error for a non-boolean flag")
	}
}

// The generated names are reserved: silently overwriting a hand-written check
// or rule would hide the operator's own definition.
func TestStaleBinaryRefusesToOverwrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		tree map[string]any
	}{
		{"check", staleBinaryTree(map[string]any{sectionChecks: map[string]any{StaleBinaryCheckName: map[string]any{}}})},
		{"rule", staleBinaryTree(map[string]any{rules.SectionRules: map[string]any{staleBinaryRuleName: map[string]any{}}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if errs := expandStaleBinary(tc.tree); len(errs) == 0 {
				t.Fatal("want an error rather than a silent overwrite")
			}
		})
	}
}

// The message must name the service and keep the runtime placeholder for the
// worker to fill.
func TestStaleBinaryMessageNamesServiceAndKeepsPlaceholder(t *testing.T) {
	got := staleBinaryAlertMessage(staleBinaryTree(nil))
	if !strings.HasPrefix(got, "Open vSwitch Server") {
		t.Fatalf("message must start with the display name, got %q", got)
	}
	if !strings.Contains(got, "${check.value}") {
		t.Fatalf("message must keep ${check.value}, got %q", got)
	}
}

// A profile may name its unit per init backend (`service: {systemd: [...],
// openrc: [...]}`). Coercing that mapping to a string yielded the Go map
// literal, which reached operators verbatim as
// "map[openrc:[rsyncd rsync] systemd:[rsync rsyncd]] is running a binary
// that was replaced on disk".
func TestStaleBinaryMessageNamesPerBackendServiceUnit(t *testing.T) {
	tree := map[string]any{
		ServiceKeyService: map[string]any{
			"systemd": []any{"rsync", "rsyncd"},
			"openrc":  []any{"rsyncd", "rsync"},
		},
		"processes": map[string]any{
			"main": map[string]any{"exe": "/usr/bin/rsync", "user": "root"},
		},
	}
	got := staleBinaryAlertMessage(tree)
	if strings.Contains(got, "map[") {
		t.Fatalf("message leaked a Go map literal: %q", got)
	}
	if !strings.HasPrefix(got, "rsync ") {
		t.Fatalf("message must start with the primary unit name, got %q", got)
	}
}

// TestGeneratedAlertsNameTheService pins the label of a service without a
// display_name: the merge strips its name, so the alerts called it by its unit, or
// by the word "service".
func TestGeneratedAlertsNameTheService(t *testing.T) {
	for _, unit := range []string{"", "service: apache2\n"} {
		resolved := resolveInstance(t, map[string]string{
			"sermo.yml":          baseGlobal,
			"services/myapp.yml": "name: myapp\n" + unit + "processes: { main: { exe: /usr/bin/x, user: root } }\nrestart_on_change: { paths: [/etc/x.conf] }\n",
		}, "myapp")
		messages := 0
		walkScalars(nested(t, resolved.Tree, rules.SectionRules), func(path, key, value string) {
			if key != rules.RuleFieldMessage {
				return
			}
			messages++
			if !strings.HasPrefix(value, "myapp ") {
				t.Errorf("unit %q: %s = %q, want the service name", unit, path, value)
			}
		})
		if messages == 0 {
			t.Fatal("no generated alert")
		}
		if name, kept := resolved.Tree[keyName]; kept {
			t.Errorf("resolved tree keeps the meta key name: %v", name)
		}
	}
}

func TestGeneratedSensorsRejectMalformedSections(t *testing.T) {
	for _, section := range []string{sectionChecks, rules.SectionRules} {
		for _, raw := range []any{nil, "broken", []any{"broken"}} {
			for name, expand := range map[string]func(map[string]any) []string{
				"fds": expandFDs, "stale_binary": expandStaleBinary,
			} {
				t.Run(name+"/"+section, func(t *testing.T) {
					tree := staleBinaryTree(map[string]any{section: raw})
					errs := expand(tree)
					if len(errs) != 1 || errs[0] != section+" must be a mapping" {
						t.Fatalf("malformed section: %v", errs)
					}
					if !reflect.DeepEqual(tree[section], raw) {
						t.Fatalf("malformed section was replaced: %#v", tree[section])
					}
					if section == sectionChecks && tree[rules.SectionRules] != nil {
						t.Fatal("generated a rule without its check")
					}
				})
			}
		}
	}
}
