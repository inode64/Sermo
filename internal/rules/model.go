// Package rules models and evaluates Sermo's guard/remediation/alert rules:
// the condition tree (and/or/not; failed/active over named
// checks or inline probes; file/command/service/process/metric leaves), guard
// evaluation, for/within windows, the remediation policy (cooldown, rate limit,
// backoff), and single- or multi-action `then` blocks.
package rules

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/emission"
	"sermo/internal/severity"
)

// RuleType classifies a rule.
type RuleType string

// Rule types.
const (
	RuleRemediation RuleType = "remediation"
	RuleGuard       RuleType = "guard"
	RuleAlert       RuleType = "alert"
	// RuleTypeSummary is the user-facing list of rule types.
	RuleTypeSummary = string(RuleRemediation) + ", " + string(RuleGuard) + ", " + string(RuleAlert)
)

// Valid reports whether t is a supported rule type.
func (t RuleType) Valid() bool {
	switch t {
	case RuleRemediation, RuleGuard, RuleAlert:
		return true
	default:
		return false
	}
}

const (
	referencedChecksSectionChecks    = "checks"
	referencedChecksSectionPreflight = "preflight"
)

// ActionType is a rule's then.action.
type ActionType string

// Rule action types.
const (
	ActionRestart ActionType = "restart"
	ActionStart   ActionType = "start"
	ActionStop    ActionType = "stop"
	ActionReload  ActionType = "reload"
	ActionResume  ActionType = "resume"
	ActionAlert   ActionType = "alert"
	ActionBlock   ActionType = "block"
	// RuleActionSummary is the user-facing list of rule action types.
	RuleActionSummary = string(ActionRestart) + ", " +
		string(ActionStart) + ", " +
		string(ActionStop) + ", " +
		string(ActionReload) + ", " +
		string(ActionResume) + ", " +
		string(ActionAlert) + ", " +
		string(ActionBlock)
)

// Manual-only operations a guard may name in `blocks:`. They are never rule
// actions (then.action): the operation engine runs them only on an explicit
// operator request, but they still pass the service's guards.
const (
	ActionRepair              ActionType = "repair"
	ActionCloseSession        ActionType = "close_session"
	ActionCloseTerminalSource ActionType = "close_terminal_source"
	// ActionKillQuery cancels one running database statement (or closes its
	// connection) listed by a db_queries watch: on an operator request, or by
	// the watch's own opt-in then.kill_query — never as a rule action.
	ActionKillQuery ActionType = "kill_query"
	// ActionPause freezes a VM or container in place (libvirt suspend, Docker
	// pause). Remediation never pauses a service: a paused workload stops
	// serving, which no rule can judge safe.
	ActionPause ActionType = "pause"
	// GuardBlocksSummary is the user-facing list of valid guard `blocks:` values.
	GuardBlocksSummary = string(ActionRestart) + ", " +
		string(ActionStart) + ", " +
		string(ActionStop) + ", " +
		string(ActionReload) + ", " +
		string(ActionResume) + ", " +
		string(ActionPause) + ", " +
		string(ActionRepair) + ", " +
		string(ActionCloseSession) + ", " +
		string(ActionCloseTerminalSource) + ", " +
		string(ActionKillQuery)
)

// IsGuardTarget reports whether t may appear in a guard's `blocks:` list: a
// service operation or one of the manual-only operations. Anything else can
// never match a requested action, so accepting it would silently disable the
// guard.
func (t ActionType) IsGuardTarget() bool {
	switch t {
	case ActionCloseSession, ActionCloseTerminalSource, ActionKillQuery:
		return true
	default:
		return t.IsOperation() || t.IsManualOperation()
	}
}

// IsManualOperation reports whether t is a lifecycle operation the engine runs
// only on an explicit operator request (repair, pause): it drives the service
// like IsOperation, but no rule may emit it.
func (t ActionType) IsManualOperation() bool {
	return t == ActionRepair || t == ActionPause
}

// guardedBy lists the `blocks:` entries that deny action: the action itself
// plus every lifecycle action it performs. A guard that forbids a start must
// also stop a restart or a repair (which start the service), and a guard that
// forbids a stop must also stop a restart (which terminates service processes)
// or a pause (which takes the workload out of service) — safety invariant 2 is
// about what an action does, not its name.
// Session closes signal one session process and change no service lifecycle,
// so only their own name blocks them.
func guardedBy(action string) []string {
	switch ActionType(action) {
	case ActionRestart:
		return []string{action, string(ActionStop), string(ActionStart)}
	case ActionRepair:
		return []string{action, string(ActionStart)}
	case ActionPause:
		return []string{action, string(ActionStop)}
	default:
		return []string{action}
	}
}

// Action is one resolved entry from a rule's then block.
type Action struct {
	Type    ActionType
	Message string
}

// ForWindow requires the condition to hold for N consecutive cycles or for a
// wall-clock duration.
type ForWindow struct {
	Cycles   int
	Duration time.Duration
}

// WithinWindow requires the condition to be true at least MinMatches times in
// the last Cycles cycles or within the last wall-clock Duration.
type WithinWindow struct {
	Cycles     int
	Duration   time.Duration
	MinMatches int
}

// Rule is a resolved rule. If is kept as the generic condition tree; the
// evaluator walks it directly so a parse step does not duplicate the model.
type Rule struct {
	Name   string
	Type   RuleType
	If     map[string]any
	For    *ForWindow
	Within *WithinWindow
	// Clear optionally holds a firing episode open until the condition stays
	// false for the whole window (anti-flapping hysteresis). Alert rules and
	// watches only: a remediation rule held firing on a false condition would
	// keep acting on it, so ParseRules drops clear from non-alert rules.
	Clear   *ForWindow
	Actions []Action // all actions in order
	Blocks  []string
	// Notify selects which notifiers receive this rule's alert messages: explicit
	// names, the `none` sentinel to suppress, or empty to inherit the global
	// default. Resolution and delivery happen in the worker (the rules package has
	// no notifier dependency).
	Notify []string
	// Emission optionally overrides the global event/notification cadence for this
	// rule. Empty fields inherit from the daemon's global emission policy.
	Emission emission.Policy
	// Severity is the declared grade of the rule's episode; unset lets
	// Evaluator.RuleSeverity grade it from the checks its condition reads.
	Severity severity.Level
	// DryRun simulates this rule's actions. It adds to the service's own dry-run
	// mode and cannot lift it; guards ignore it, since they only refuse.
	DryRun bool
}

// IsOperation reports whether the action type is a service operation that
// drives the operation engine (restart/start/stop/reload/resume) rather than
// an alert/block action.
func (t ActionType) IsOperation() bool {
	switch t {
	case ActionRestart, ActionStart, ActionStop, ActionReload, ActionResume:
		return true
	default:
		return false
	}
}

// MayRelaunch reports whether a successful action can leave the service running
// the artifacts on disk now: a restart does, and a start if the service was down.
// A reload or resume keeps the code it was running. operation.Result.Relaunched
// says whether one did.
func (t ActionType) MayRelaunch() bool {
	return t == ActionStart || t == ActionRestart
}

// Valid reports whether t is a supported rule action.
func (t ActionType) Valid() bool {
	return t.IsOperation() || t == ActionAlert || t == ActionBlock
}

// SettlesAfter reports whether a successful operation leaves the service in a
// settling window that observation should confirm (every operation but stop).
func (t ActionType) SettlesAfter() bool {
	switch t {
	case ActionStart, ActionRestart, ActionReload, ActionResume:
		return true
	default:
		return false
	}
}

// CanRemainActiveAfterPostflightFailure reports whether a failed postflight
// can still leave the service running and needing observation.
func (t ActionType) CanRemainActiveAfterPostflightFailure() bool {
	switch t {
	case ActionStart, ActionRestart, ActionResume:
		return true
	default:
		return false
	}
}

// blockReason is the operator-facing explanation when this guard matches: the
// block action's message, even if an alert is listed first. An empty message
// falls back to naming the rule.
func (r Rule) blockReason() string {
	for _, action := range r.Actions {
		if action.Type == ActionBlock && action.Message != "" {
			return action.Message
		}
	}
	return "blocked by guard " + r.Name
}

// Primary is the action other code treats as the rule's main one: the operation
// (restart/start/stop/reload/resume) if present, else the first.
func (r Rule) Primary() Action {
	if action, ok := r.Operation(); ok {
		return action
	}
	if len(r.Actions) > 0 {
		return r.Actions[0]
	}
	return Action{}
}

// Operation returns the rule's restart/start/stop/reload/resume action, if any.
func (r Rule) Operation() (Action, bool) {
	for _, action := range r.Actions {
		if action.Type.IsOperation() {
			return action, true
		}
	}
	return Action{}, false
}

// RenewsOnFailed reports whether a failing check makes this rule restart or
// reload the service, the operations that renew what it runs.
func (r Rule) RenewsOnFailed(check string) bool {
	op, ok := r.Operation()
	if !ok || (op.Type != ActionRestart && op.Type != ActionReload) {
		return false
	}
	return WalkConditionLeaves(r.If, func(operator string, operand any) bool {
		leaf, isMap := operand.(map[string]any)
		return operator == ConditionFailed && isMap && cfgval.AsString(leaf[FieldCheck]) == check
	})
}

// AlertMessages returns the messages of the rule's alert actions, in order.
func (r Rule) AlertMessages() []string {
	var out []string
	for _, a := range r.Actions {
		if a.Type == ActionAlert {
			out = append(out, a.Message)
		}
	}
	return out
}

// ParseActions parses a `then` block into one or more actions. The single form
// `then: {action, message}` and the multi form `then: {actions: [...]}` are both
// accepted.
func ParseActions(then map[string]any) []Action {
	if list, ok := then[RuleFieldActions].([]any); ok {
		var out []Action
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				out = append(out, Action{Type: ActionType(cfgval.AsString(m[RuleFieldType])), Message: cfgval.AsString(m[RuleFieldMessage])})
			}
		}
		return out
	}
	return []Action{{Type: ActionType(cfgval.AsString(then[RuleFieldAction])), Message: cfgval.AsString(then[RuleFieldMessage])}}
}

// ConditionUsesSystemMetric walks a condition tree and reports whether any
// leaf reads a `scope: system` metric — directly, or (when checks is non-nil)
// through a failed/active reference to a `type: metric, scope: system` check.
// Runtime defense-in-depth for docs/safety.md "System metrics": a system-wide metric may
// only drive alert rules, never remediation, even if a rule slips past static
// validation (catalog bug, partial reload, hand-built Rule).
func ConditionUsesSystemMetric(node, refChecks map[string]any) bool {
	return WalkConditionLeaves(node, func(operator string, operand any) bool {
		switch operator {
		case ConditionMetric:
			return metricNodeUsesSystemScope(operand)
		case ConditionFailed, ConditionActive:
			return conditionReferenceUsesSystemMetric(operand, refChecks)
		default:
			return false
		}
	})
}

func metricNodeUsesSystemScope(value any) bool {
	metric, ok := value.(map[string]any)
	return ok && cfgval.AsString(metric[checks.CheckKeyScope]) == checks.MetricScopeSystem
}

func conditionReferenceUsesSystemMetric(value any, refChecks map[string]any) bool {
	condition, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if ref := cfgval.AsString(condition[FieldCheck]); ref != "" {
		return referencedCheckUsesSystemMetric(ref, refChecks)
	}
	return metricNodeUsesSystemScope(condition[ConditionMetric])
}

func referencedCheckUsesSystemMetric(name string, refChecks map[string]any) bool {
	if refChecks == nil {
		return false
	}
	check, ok := refChecks[name].(map[string]any)
	if !ok {
		return false
	}
	return cfgval.AsString(check[FieldType]) == checks.CheckTypeMetric && cfgval.AsString(check[checks.CheckKeyScope]) == checks.MetricScopeSystem
}

// ReferencedChecks merges the sections a rule's failed/active references may
// point at (checks and preflight), for system-metric detection.
func ReferencedChecks(tree map[string]any) map[string]any {
	out := map[string]any{}
	for _, section := range []string{referencedChecksSectionChecks, referencedChecksSectionPreflight} {
		if m, ok := tree[section].(map[string]any); ok {
			maps.Copy(out, m)
		}
	}
	return out
}

// parseRuleSeverity reads a rule's declared `severity:`. A guard grades
// nothing — it blocks an action, it does not report an incident — so a
// severity there is dropped like any other malformed value.
func parseRuleSeverity(entry map[string]any, ruleType RuleType) (severity.Level, string) {
	raw, present := entry[RuleFieldSeverity]
	if !present {
		return "", ""
	}
	if ruleType == RuleGuard {
		return "", RuleFieldSeverity + " is not supported on a guard rule; ignored"
	}
	level, ok := severity.Parse(cfgval.AsString(raw))
	if !ok {
		return "", fmt.Sprintf("%s %q must be one of %s; ignored", RuleFieldSeverity, cfgval.String(raw), severity.Summary)
	}
	return level, ""
}

// ruleSubjectPrefix names a rule as the subject of a parse warning, e.g.
// "rule <name> is not a mapping".
const ruleSubjectPrefix = "rule "

// ParseRules extracts the resolved `rules` section into Rules, skipping
// `enabled: false` entries and reporting malformed ones as warnings. Rules are
// returned in name order (guards are evaluated in this order).
func ParseRules(tree map[string]any) ([]Rule, []string) {
	raw, ok := tree[SectionRules].(map[string]any)
	if !ok {
		return nil, nil
	}

	// Fallback window applied to any rule that declares neither `for` nor
	// `within`, from the merged `rule_window` block. Absent or
	// default-equivalent, both are nil and rules keep the built-in immediate
	// default.
	fbFor, fbWithin := ParseRuleWindow(tree[SectionRuleWindow])
	// Fallback recovery window for alert rules without their own `clear:`,
	// from the merged `clear_window` block or the built-in default.
	fbClear := ClearWindowOrDefault(tree[SectionClearWindow])

	refChecks := ReferencedChecks(tree)
	var rules []Rule
	var warnings []string
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		entry, ok := raw[name].(map[string]any)
		if !ok {
			warnings = append(warnings, ruleSubjectPrefix+name+" is not a mapping")
			continue
		}
		if cfgval.Disabled(entry) {
			continue
		}
		ifNode, ok := entry[RuleFieldIf].(map[string]any)
		if !ok {
			warnings = append(warnings, ruleSubjectPrefix+name+" has no if condition")
			continue
		}
		thenNode, ok := entry[RuleFieldThen].(map[string]any)
		if !ok {
			warnings = append(warnings, ruleSubjectPrefix+name+" has no then action")
			continue
		}
		ruleType := RuleType(cfgval.AsString(entry[RuleFieldType]))
		if ruleType != RuleAlert && ConditionUsesSystemMetric(ifNode, refChecks) {
			warnings = append(warnings, ruleSubjectPrefix+name+": a scope: system metric may only drive alert rules; rule dropped (safety invariant)")
			continue
		}
		actions := ParseActions(thenNode)
		forWin, withinWin := ParseWindow(entry)
		if _, hasFor := entry[RuleFieldFor]; !hasFor {
			if _, hasWithin := entry[RuleFieldWithin]; !hasWithin {
				forWin, withinWin = fbFor, fbWithin
			}
		}
		clearWin := ParseForWindow(entry[RuleFieldClear])
		if clearWin != nil && ruleType != RuleAlert {
			// Safety: a clear window holds the episode firing while the condition
			// is false; a remediation/guard rule must never act on that hold.
			warnings = append(warnings, ruleSubjectPrefix+name+": clear is only supported on alert rules; clear window dropped")
			clearWin = nil
		}
		if clearWin == nil && ruleType == RuleAlert {
			clearWin = fbClear
		}
		level, levelWarning := parseRuleSeverity(entry, ruleType)
		if levelWarning != "" {
			warnings = append(warnings, ruleSubjectPrefix+name+": "+levelWarning)
		}
		rules = append(rules, Rule{
			Severity: level,
			Name:     name,
			Type:     ruleType,
			If:       ifNode,
			For:      forWin,
			Within:   withinWin,
			Clear:    clearWin,
			Actions:  actions,
			Blocks:   cfgval.StringList(entry[RuleFieldBlocks]),
			Notify:   cfgval.StringList(entry[RuleFieldNotify]),
			Emission: emission.Merge(entry[emission.Section], emission.Policy{}),
			DryRun:   cfgval.Bool(entry[RuleFieldDryRun]),
		})
	}
	return rules, warnings
}
