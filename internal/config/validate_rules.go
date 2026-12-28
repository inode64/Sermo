package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/emission"
	"sermo/internal/metrics"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
)

// validateWindow checks an optional for/within firing window and an optional
// clear (recovery) window at the dotted prefix, shared by rules, host watches
// and per-metric sub-watches. A window may declare at most one of for/within;
// each window (including clear) must choose exactly one of cycles or duration;
// cycles and duration must be positive; and within.min_matches — optional,
// defaulting to 1 (true at least once within the window) — must be positive and
// no larger than within.cycles when cycles are used.
func validateWindow(prefix string, entry map[string]any, add addFunc) {
	rawFor, hasFor := entry[rules.RuleFieldFor]
	rawWithin, hasWithin := entry[rules.RuleFieldWithin]
	if hasFor && hasWithin {
		add("%s cannot define both for and within", prefix)
	}
	validateClearWindow(prefix, entry, add)
	if hasFor {
		f, ok := rawFor.(map[string]any)
		if !ok {
			// A scalar (`for: 3`) would otherwise be silently ignored by the
			// runtime parser, leaving the rule without a window.
			add("%s.for must be a mapping, e.g. for: {cycles: 3} or for: {duration: 6m}", prefix)
		} else {
			for key := range unknownBlockKeys(f, windowLengthKeys) {
				add("%s.for.%s is not supported; for is always consecutive and only accepts cycles or duration", prefix, key)
			}
			validateWindowLength(prefix+".for", f, add)
		}
	}
	if hasWithin {
		wn, ok := rawWithin.(map[string]any)
		if !ok {
			add("%s.within must be a mapping, e.g. within: {cycles: 5, min_matches: 2} or within: {duration: 30m, min_matches: 2}", prefix)
			return
		}
		for key := range unknownBlockKeys(wn, withinWindowKeys) {
			add("%s.within.%s is not supported; within only accepts cycles or duration, plus min_matches", prefix, key)
		}
		cycles, hasCycles := validateWindowLength(prefix+".within", wn, add)
		validateMinMatches(prefix+".within", wn, cycles, hasCycles, add)
	}
}

// validateClearWindow checks the optional clear (recovery hysteresis) window: a
// mapping with exactly one of cycles or duration, both positive.
func validateClearWindow(prefix string, entry map[string]any, add addFunc) {
	raw, present := entry[rules.RuleFieldClear]
	validateWindowBlock(prefix+"."+rules.RuleFieldClear, rules.RuleFieldClear, raw, present, add)
}

// validateWindowBlock checks one hysteresis window block — a per-rule `clear:`
// or the `clear_window:` fallback — which is a mapping accepting exactly one of
// cycles or duration. path is the block's full operator-facing spelling and
// label is the bare key the block's own guidance names.
func validateWindowBlock(path, label string, raw any, present bool, add addFunc) {
	if !present {
		return
	}
	m, ok := raw.(map[string]any)
	if !ok {
		add("%s must be a mapping, e.g. %s: {cycles: 3} or %s: {duration: 4m}", path, label, label)
		return
	}
	for key := range unknownBlockKeys(m, windowLengthKeys) {
		add("%s.%s is not supported; %s only accepts cycles or duration", path, key, label)
	}
	validateWindowLength(path, m, add)
}

func validateWindowLength(prefix string, m map[string]any, add addFunc) (cycles int, hasCycles bool) {
	_, hasCycles = m[rules.WindowKeyCycles]
	_, hasDuration := m[rules.WindowKeyDuration]
	switch {
	case !hasCycles && !hasDuration:
		add("%s must define exactly one of cycles or duration", prefix)
	case hasCycles && hasDuration:
		add("%s cannot define both cycles and duration", prefix)
	}
	if hasCycles {
		cycles, _ = cfgval.Int(m[rules.WindowKeyCycles])
		if cycles <= 0 {
			add("%s.cycles must be > 0", prefix)
		}
	}
	if hasDuration && !isPositiveDuration(cfgval.String(m[rules.WindowKeyDuration])) {
		add("%s.duration must be a valid positive duration", prefix)
	}
	return cycles, hasCycles
}

var serviceStates = set(
	string(servicemgr.StatusActive),
	string(servicemgr.StatusInactive),
	string(servicemgr.StatusPaused),
	string(servicemgr.StatusFailed),
	string(servicemgr.StatusUnknown),
)
var processStates = set(process.StateRunning, process.StateZombie, process.StateAbsent)

// validateRuleWindow checks the merged `rule_window` fallback block: a positive
// cycles or duration window, a known mode, and — for the within mode — an
// optional min_matches (default 1) that is positive and no larger than cycles
// when cycles are used.
func validateRuleWindow(tree map[string]any, add addFunc) {
	rw, present := tree[sectionRuleWindow]
	if !present {
		return
	}
	m, ok := rw.(map[string]any)
	if !ok {
		add("rule_window must be a mapping")
		return
	}
	rejectUnknownKeys(sectionRuleWindow, m, ruleWindowSectionKeys, add)
	cycles, hasCycles := validateWindowLength(sectionRuleWindow, m, add)
	switch mode := cfgval.String(m[rules.FieldMode]); mode {
	case "", rules.WindowModeConsecutive:
	case rules.WindowModeWithin:
		validateMinMatches(sectionRuleWindow, m, cycles, hasCycles, add)
	default:
		add("rule_window.mode %q is not one of %s", mode, rules.WindowModeSummary)
	}
}

// validateClearWindowSection checks the merged `clear_window` fallback block
// (global defaults or per-service): a mapping with exactly one of cycles or
// duration, both positive. `clear_window: {cycles: 1}` is the immediate
// opt-out from the built-in default.
func validateClearWindowSection(tree map[string]any, add addFunc) {
	raw, present := tree[sectionClearWindow]
	validateWindowBlock(sectionClearWindow, sectionClearWindow, raw, present, add)
}

func validateRules(tree map[string]any, notifiers map[string]struct{}, add addFunc) {
	ruleMap := validateMappingSection(tree, rules.SectionRules, add)
	checkNames := collectCheckNames(tree)
	systemMetricChecks := collectSystemMetricChecks(tree)
	refChecks := rules.ReferencedChecks(tree)

	for _, name := range slices.Sorted(maps.Keys(ruleMap)) {
		path := rules.SectionRules + "." + name
		entry, ok := ruleMap[name].(map[string]any)
		if !ok {
			add(validationMappingFormat, path)
			continue
		}
		rejectUnknownKeys(path, entry, validRuleKeys, add)
		if cfgval.Disabled(entry) {
			continue
		}
		validateRule(path, entry, notifiers, checkNames, systemMetricChecks, add)
		validateRuleReadings(path, entry, refChecks, add)
	}
}

// validateRuleReadings refuses a rule on something that never gives it a verdict:
// a disabled check or, for a guard, a comparison with an earlier observation.
// Every operation builds its checks anew, so a guard only sees the first one: it
// would never block, or deny every action, whatever happens on the host.
func validateRuleReadings(path string, entry, refChecks map[string]any, add addFunc) {
	guard := cfgval.String(entry[rules.RuleFieldType]) == string(rules.RuleGuard)
	rules.WalkConditionLeaves(entry[rules.RuleFieldIf], func(operator string, operand any) bool {
		leaf, _ := operand.(map[string]any)
		switch operator {
		case rules.ConditionActive, rules.ConditionFailed:
			ref := cfgval.String(leaf[rules.FieldCheck])
			check, _ := refChecks[ref].(map[string]any)
			if cfgval.Disabled(check) {
				add("%s reads check %q, which is disabled: enable the check, or disable the rule too", path, ref)
			} else if guard && checks.NeedsTwoSamples(check) {
				add("%s reads check %q, which measures the change since its previous sample: an operation takes only the first one, so this guard cannot tell when to block", path, ref)
			}
		case rules.ConditionChanged:
			if app := cfgval.String(leaf[rules.FieldApp]); guard && app != "" {
				add("%s waits for a new version of app %q: an operation keeps no earlier version to compare with, so this guard would deny every action", path, app)
			}
		}
		return false
	})
}

func validateRule(path string, entry map[string]any, notifiers, checkNames, systemMetricChecks map[string]struct{}, add addFunc) {
	if _, present := entry[rules.RuleFieldNotify]; present {
		validateNotifySelection(path+".notify", entry[rules.RuleFieldNotify], notifiers, add)
	}
	validateEmission(entry, path+"."+emission.Section, add)
	ruleType := validateRuleType(path, entry, add)
	ifNode, hasIf := entry[rules.RuleFieldIf].(map[string]any)
	if !hasIf {
		add("%s has no if condition", path)
	}
	then, hasThen := entry[rules.RuleFieldThen].(map[string]any)
	var actions []rules.Action
	if hasThen {
		validateRuleThen(path+"."+rules.RuleFieldThen, then, add)
		actions = rules.ParseActions(then)
	} else {
		add("%s has no then action", path)
	}
	validateRuleActions(path, entry, ruleType, actions, hasThen, add)
	validateWindow(path, entry, add)
	// A clear window holds the episode firing while the condition is false; a
	// remediation or guard rule must never keep acting on that hold.
	if _, present := entry[rules.RuleFieldClear]; present && ruleType != string(rules.RuleAlert) {
		add("%s.clear is only supported on alert rules and watches", path)
	}
	// A guard blocks an action; it reports no incident to grade.
	if _, present := entry[rules.RuleFieldSeverity]; present && ruleType == string(rules.RuleGuard) {
		add("%s.%s is not supported on a guard rule", path, rules.RuleFieldSeverity)
	} else {
		validateSeverityField(path, entry, add)
	}
	validateRuleDryRun(path, entry, ruleType, add)
	if hasIf {
		validateCondition(ifNode, path+".if", checkNames, systemMetricChecks, ruleType == string(rules.RuleAlert), add)
	}
}

// validateRuleDryRun refuses dry_run on a guard: simulating one would mean not
// refusing the operation, which a rehearsal must never change.
func validateRuleDryRun(path string, entry map[string]any, ruleType string, add addFunc) {
	raw, present := entry[rules.RuleFieldDryRun]
	if !present {
		return
	}
	field := path + "." + rules.RuleFieldDryRun
	if _, ok := raw.(bool); !ok {
		add(validationBooleanFormat, field)
	} else if ruleType == string(rules.RuleGuard) {
		add("%s is not supported on a guard rule: a guard refuses operations in dry-run mode too", field)
	}
}

func validateRuleType(path string, entry map[string]any, add addFunc) string {
	ruleType := cfgval.String(entry[rules.RuleFieldType])
	if !rules.RuleType(ruleType).Valid() {
		add("%s type %q is not one of %s", path, ruleType, rules.RuleTypeSummary)
	}
	return ruleType
}

// validateRuleThen checks the shape rules.ParseActions reads: one action with
// its message, or an actions list that replaces both.
func validateRuleThen(path string, then map[string]any, add addFunc) {
	raw, hasList := then[rules.RuleFieldActions]
	if !hasList {
		rejectUnknownKeys(path, then, ruleThenKeys, add)
		return
	}
	path += "." + rules.RuleFieldActions
	for key := range unknownBlockKeys(then, ruleThenListKeys) {
		add("%s cannot be combined with %s", path, key)
	}
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		add("%s requires a non-empty list", path)
	}
	for i, item := range list {
		itemPath := fmt.Sprintf(validationListIndexFormat, path, i)
		action, ok := item.(map[string]any)
		if !ok {
			add(validationMappingFormat, itemPath)
		}
		rejectUnknownKeys(itemPath, action, ruleListActionKeys, add)
	}
}

func validateRuleActions(path string, entry map[string]any, ruleType string, actions []rules.Action, hasThen bool, add addFunc) {
	isGuard := ruleType == string(rules.RuleGuard)
	blocks, blocksErr := cfgval.StrictStringList(entry[rules.RuleFieldBlocks])
	if _, present := entry[rules.RuleFieldBlocks]; present && blocksErr != nil {
		add(validationStringListFormat, path+"."+rules.RuleFieldBlocks)
	}
	hasBlock := validateRuleActionForms(path, actions, isGuard, add)
	validateRuleGuardActions(path, entry, isGuard, blocks, blocksErr, hasBlock, add)
	hasOperation := validateRuleOperationActions(path, ruleType, actions, add)
	if ruleType == string(rules.RuleRemediation) && hasThen && !hasOperation {
		add("%s remediation requires an operation action (restart, start, stop, reload, resume); use type: alert for notify-only rules", path)
	}
}

// generatedRuleType picks the type a desugared rule must carry, honoring the
// invariant enforced just above: only a rule with an operation action may be
// remediation. Sugars that emit an optional operation action derive the type
// from the actions rather than restating the rule.
func generatedRuleType(then map[string]any) rules.RuleType {
	for _, action := range rules.ParseActions(then) {
		if action.Type.IsOperation() {
			return rules.RuleRemediation
		}
	}
	return rules.RuleAlert
}

func validateRuleActionForms(path string, actions []rules.Action, isGuard bool, add addFunc) bool {
	hasBlock := false
	for _, action := range actions {
		if !action.Type.Valid() {
			add("%s then.action %q is not one of %s", path, action.Type, rules.RuleActionSummary)
		}
		if action.Type == rules.ActionBlock {
			hasBlock = true
			if !isGuard {
				add("%s only guard rules may use action block", path)
			}
		}
		if (action.Type == rules.ActionBlock || action.Type == rules.ActionAlert) && action.Message == "" {
			add("%s action %s requires a non-empty message", path, action.Type)
		}
	}
	return hasBlock
}

func validateRuleGuardActions(path string, entry map[string]any, isGuard bool, blocks []string, blocksErr error, hasBlock bool, add addFunc) {
	if !isGuard {
		if len(blocks) > 0 {
			add("%s only guard rules may set blocks", path)
		}
		return
	}
	if blocksErr != nil || len(blocks) == 0 {
		add("%s guard requires a non-empty blocks list", path)
	}
	for _, b := range blocks {
		if !rules.ActionType(b).IsGuardTarget() {
			add("%s blocks entry %q is not one of %s", path, b, rules.GuardBlocksSummary)
		}
	}
	if !hasBlock {
		add("%s guard rules must use action block", path)
	}
	if _, ok := entry[rules.RuleFieldFor]; ok {
		add("%s guard rules do not support a for window", path)
	}
	if _, ok := entry[rules.RuleFieldWithin]; ok {
		add("%s guard rules do not support a within window", path)
	}
}

func validateRuleOperationActions(path, ruleType string, actions []rules.Action, add addFunc) bool {
	hasOperation := false
	for _, action := range actions {
		if !action.Type.IsOperation() {
			continue
		}
		hasOperation = true
		if ruleType != string(rules.RuleRemediation) {
			add("%s only remediation rules may use action %s", path, action.Type)
		}
	}
	return hasOperation
}

var conditionOperators = []string{
	rules.ConditionAnd,
	rules.ConditionOr,
	rules.ConditionNot,
	rules.ConditionFailed,
	rules.ConditionActive,
	rules.ConditionMetric,
	rules.ConditionService,
	rules.ConditionProcess,
	rules.ConditionFile,
	rules.ConditionCommand,
	rules.ConditionChanged,
}

// The keys each block of the rule grammar reads. An unread one is a typo that
// would drop a filter, a window or a whole action without a word.
var (
	conditionOperatorKeys = set(conditionOperators...)
	ruleThenKeys          = set(rules.RuleFieldAction, rules.RuleFieldMessage)
	ruleThenListKeys      = set(rules.RuleFieldActions)
	ruleListActionKeys    = set(rules.RuleFieldType, rules.RuleFieldMessage)
	probeReferenceKeys    = set(rules.FieldCheck)
	serviceConditionKeys  = set(rules.FieldState)
	fileConditionKeys     = set(rules.FieldPath, rules.FieldExists)
	metricConditionKeys   = set(checks.CheckKeyScope, rules.FieldName, rules.FieldOp, rules.FieldValue)
	processConditionKeys  = set(checks.CheckKeyExe, checks.CheckKeyExeAny, checks.CheckKeyUser, checks.CheckKeyCmd,
		checks.CheckKeyState, checks.CheckKeyTimeout)
	changedPathKeys = set(rules.FieldPath, rules.FieldLibrary)
	changedAppKeys  = set(rules.FieldApp, rules.FieldLevel)
	// The command check's keys except those that compare with an earlier run
	// (on_change, change_level, max_increase, within): a condition builds its
	// probe anew each cycle, so it never has one.
	commandConditionKeys = set(checks.CheckKeyCommand, checks.CheckKeyUser, checks.CheckKeyTimeout, checks.CheckKeyIfExists,
		checks.CheckKeyExpectExit, checks.CheckKeyExpectStdout, checks.CheckKeyExpectStderr, checks.CheckKeyExpectJSON,
		checks.CheckKeyVersionMatch, checks.CheckKeyAnalyze, checks.CheckKeyExport, checks.CheckKeyUnit,
		checks.CheckKeySummary, checks.CheckKeySkipWhenIdle)
	// comparisonKeys are the options that add a comparison with an earlier run to
	// a check that also judges the current one.
	comparisonKeys = set(checks.CheckKeyOnChange, checks.CheckKeyOnVersionChange, checks.CheckKeyMaxIncrease,
		checks.CheckKeyOnAlgorithmChange, checks.CheckKeyOnIssuerChange,
		checks.CheckKeyCertOnAlgorithmChange, checks.CheckKeyCertOnIssuerChange, checks.CheckKeyCertOnChange)
	// inlineProbeKeys covers the failed/active probe types that are condition
	// leaves too. Only its own builder knows which keys another type reads.
	inlineProbeKeys = map[string]map[string]struct{}{
		checks.CheckTypeCommand: withProbeKeys(commandConditionKeys),
		checks.CheckTypeMetric:  withProbeKeys(metricConditionKeys),
		checks.CheckTypeProcess: withProbeKeys(processConditionKeys),
	}
)

// withProbeKeys adds to a leaf's keys the ones every built check reads.
// levels is among them because rejectLevels refuses it with its own reason.
func withProbeKeys(leaf map[string]struct{}) map[string]struct{} {
	keys := set(checks.CheckKeyTimeout, checks.CheckKeyReports, checks.CheckKeySeverity,
		checks.CheckKeySummary, checks.CheckKeySkipWhenIdle, checks.CheckKeyLevels)
	maps.Copy(keys, leaf)
	return keys
}

// validateCondition checks one condition node: exactly one operator/leaf, valid
// check references, valid service/process states, command array+timeout, and
// metric grammar (with system-scope allowed only in alert rules).
func validateCondition(node map[string]any, path string, checkNames, systemMetricChecks map[string]struct{}, allowSystemMetric bool, add addFunc) {
	rejectUnknownKeys(path, node, conditionOperatorKeys, add)
	present := presentOperators(node)
	if len(present) != 1 {
		add("%s must contain exactly one condition/operator", path)
		return
	}
	key := present[0]

	switch key {
	case rules.ConditionAnd, rules.ConditionOr:
		validateLogicalCondition(node[key], key, path, checkNames, systemMetricChecks, allowSystemMetric, add)
	case rules.ConditionNot:
		validateNotCondition(node[key], path, checkNames, systemMetricChecks, allowSystemMetric, add)
	case rules.ConditionFailed, rules.ConditionActive:
		validateProbe(node[key], path+"."+key, checkNames, systemMetricChecks, allowSystemMetric, add)
	case rules.ConditionService:
		validateServiceCondition(node[key], path+".service", add)
	case rules.ConditionProcess:
		if entry, ok := node[key].(map[string]any); ok {
			rejectUnknownKeys(path+".process", entry, processConditionKeys, add)
			validateProcessCheck(path+".process", entry, "", add)
			if timeout, present := entry[checks.CheckKeyTimeout]; present && !isPositiveDuration(cfgval.String(timeout)) {
				add(validationPositiveDurationFormat, path+".process.timeout", cfgval.String(timeout))
			}
		} else {
			add(validationMappingFormat, path+".process")
		}
	case rules.ConditionFile:
		validateFileCondition(node[key], path, add)
	case rules.ConditionCommand:
		validateCommandCondition(node[key], path, add)
	case rules.ConditionMetric:
		if m, ok := node[rules.ConditionMetric].(map[string]any); ok {
			rejectUnknownKeys(path+".metric", m, metricConditionKeys, add)
			validateMetric(m, path+".metric", allowSystemMetric, add)
		} else {
			add(validationMappingFormat, path+".metric")
		}
	case rules.ConditionChanged:
		validateChanged(node[rules.ConditionChanged], path+".changed", treeAppVersionChecks(checkNames), add)
	}
}

func validateLogicalCondition(value any, operator, path string, checkNames, systemMetricChecks map[string]struct{}, allowSystemMetric bool, add addFunc) {
	items, ok := value.([]any)
	if !ok || len(items) == 0 {
		add("%s.%s requires a non-empty list", path, operator)
		return
	}
	for i, item := range items {
		child, ok := item.(map[string]any)
		if !ok {
			add("%s.%s[%d] must be a condition", path, operator, i)
			continue
		}
		validateCondition(child, fmt.Sprintf("%s.%s[%d]", path, operator, i), checkNames, systemMetricChecks, allowSystemMetric, add)
	}
}

func validateNotCondition(value any, path string, checkNames, systemMetricChecks map[string]struct{}, allowSystemMetric bool, add addFunc) {
	child, ok := value.(map[string]any)
	if !ok {
		add("%s.not must be a condition", path)
		return
	}
	validateCondition(child, path+".not", checkNames, systemMetricChecks, allowSystemMetric, add)
}

func validateFileCondition(value any, path string, add addFunc) {
	m, ok := value.(map[string]any)
	if filePath := cfgval.AsString(m[rules.FieldPath]); filePath == "" {
		add("%s.file requires a path", path)
	} else {
		rejectPathPattern(path+"."+rules.ConditionFile, filePath, add)
	}
	if !ok {
		return
	}
	rejectUnknownKeys(path+"."+rules.ConditionFile, m, fileConditionKeys, add)
	// `exists` defaults to true at runtime; a non-boolean (e.g. the string
	// "false") would silently act as true.
	if v, present := m[rules.FieldExists]; present {
		if _, isBool := v.(bool); !isBool {
			add(validationBooleanFormat, path+"."+rules.ConditionFile+"."+rules.FieldExists)
		}
	}
}

// rejectPathPattern reports a wildcard in the path of a file: or changed: leaf,
// which reads one literal path and would look for a file of that very name.
func rejectPathPattern(path, filePath string, add addFunc) {
	if cfgval.IsGlobPattern(filePath) {
		add("%s.%s %q must be one literal path: this condition does not expand patterns", path, rules.FieldPath, filePath)
	}
}

func validateCommandCondition(value any, path string, add addFunc) {
	m, ok := value.(map[string]any)
	if !ok {
		add("%s.command must be a mapping", path)
		return
	}
	rejectUnknownKeys(path+".command", m, commandConditionKeys, add)
	entry := inlineCheckEntry(m, checks.CheckTypeCommand)
	validateSingleShotCheckFields(path+".command", checks.CheckTypeCommand, entry, "", add)
	if cfgval.String(m[checks.CheckKeyTimeout]) == "" {
		add("%s.command condition must declare a timeout", path)
	}
}

func validateChanged(v any, path string, appVersionChecks map[string]struct{}, add addFunc) {
	m, ok := v.(map[string]any)
	if !ok {
		add(validationMappingFormat, path)
		return
	}
	filePath := cfgval.AsString(m[rules.FieldPath])
	app := cfgval.String(m[rules.FieldApp])
	rejectPathPattern(path, filePath, add)
	switch {
	case filePath == "" && app == "":
		add("%s requires a path or app", path)
	case filePath != "" && app != "":
		add("%s must use either path or app, not both", path)
	case app != "":
		rejectUnknownKeys(path, m, changedAppKeys, add)
	default:
		rejectUnknownKeys(path, m, changedPathKeys, add)
	}
	if app == "" {
		return
	}
	if level := cfgval.String(m[rules.FieldLevel]); level != "" {
		if _, ok := checks.VersionLevel(level); !ok {
			add("%s.level %q is not one of %s", path, level, checks.VersionLevelSummary)
		}
	}
	if _, ok := appVersionChecks[app]; !ok {
		add("%s app %q has no app version command", path, app)
	}
}

func treeAppVersionChecks(checkNames map[string]struct{}) map[string]struct{} {
	out := map[string]struct{}{}
	for name := range checkNames {
		app, ok := strings.CutSuffix(name, ServiceMonitorVersionCheckSuffix)
		if ok && app != "" {
			out[app] = struct{}{}
		}
	}
	return out
}

func validateProbe(v any, path string, checkNames, systemMetricChecks map[string]struct{}, allowSystemMetric bool, add addFunc) {
	m, ok := v.(map[string]any)
	if !ok {
		add(validationMappingFormat, path)
		return
	}
	if ref := cfgval.String(m[rules.FieldCheck]); ref != "" {
		rejectUnknownKeys(path, m, probeReferenceKeys, add)
		if _, ok := checkNames[ref]; !ok {
			add("%s references unknown check %q", path, ref)
		} else if _, isSys := systemMetricChecks[ref]; isSys && !allowSystemMetric {
			add("%s references system metric check %q, which is only allowed in alert rules", path, ref)
		}
		return
	}
	if len(m) != 1 {
		add("%s inline probe must have exactly one type key", path)
		return
	}
	for typ, raw := range m {
		fields, ok := raw.(map[string]any)
		if !ok {
			add("%s.%s must be a mapping", path, typ)
			continue
		}
		entry := inlineCheckEntry(fields, typ)
		if keys, listed := inlineProbeKeys[typ]; listed {
			rejectUnknownKeys(path+"."+typ, fields, keys, add)
		} else {
			validateInlineSamples(path+"."+typ, entry, add)
		}
		rejectLevels(path+"."+typ, entry, "an inline rule probe", add)
		if typ == checks.CheckTypeMetric {
			validateMetric(entry, path+"."+typ, allowSystemMetric, add)
			continue
		}
		if !validateSingleShotCheckFields(path+"."+typ, typ, entry, "", add) {
			add("%s inline probe type %q is unknown", path, typ)
		}
	}
}

// validateInlineSamples refuses an inline probe that compares with an earlier
// sample. A condition builds its probe anew each cycle, so it never has one.
func validateInlineSamples(path string, entry map[string]any, add addFunc) {
	const reason = "%s compares with an earlier sample, which an inline probe does not keep: declare it under checks: and refer to it with check:"
	if checks.NeedsTwoSamples(entry) {
		add(reason, path)
		return
	}
	for _, key := range slices.Sorted(maps.Keys(comparisonKeys)) {
		value, present := entry[key]
		if enabled, isBool := value.(bool); present && (enabled || !isBool) {
			add(reason, path+"."+key)
		}
	}
}

// validateServiceCondition checks a service: leaf. The evaluator has no default
// state, so a leaf without one would fail on every cycle.
func validateServiceCondition(v any, path string, add addFunc) {
	m, ok := v.(map[string]any)
	if !ok {
		add(validationMappingFormat, path)
		return
	}
	rejectUnknownKeys(path, m, serviceConditionKeys, add)
	state := cfgval.String(m[rules.FieldState])
	if _, ok := serviceStates[state]; !ok {
		add("%s.%s %q is not one of %s", path, rules.FieldState, state, servicemgr.StatusSummary)
	}
}

func validateMetric(entry map[string]any, path string, allowSystem bool, add addFunc) {
	scope := cfgval.String(entry[checks.CheckKeyScope])
	if scope == "" {
		scope = checks.MetricScopeService
	}
	if !metrics.ValidScope(scope) {
		add("%s scope %q is not service or system", path, scope)
		return
	}
	name := cfgval.String(entry[rules.FieldName])
	var descriptor metrics.Descriptor
	if name == "" {
		add("%s requires a metric name", path)
	} else if found, ok := metrics.LookupDescriptor(scope, name); !ok {
		add("%s metric %q is not in the %s catalog", path, name, scope)
	} else {
		descriptor = found
	}
	// The check builder refuses a metric without op and the evaluator cannot
	// compare without one, so a missing op is an error here too.
	switch op := cfgval.String(entry[rules.FieldOp]); {
	case op == "":
		add("%s requires an op (%s)", path, cfgval.CompareOpSummary)
	case !cfgval.IsCompareOp(op):
		add("%s op %q is not one of %s", path, op, cfgval.CompareOpSummary)
	}
	value := cfgval.String(entry[rules.FieldValue])
	if !parseMetricValue(value) {
		add("%s value %q must be a number with an optional trailing %%", path, value)
	} else if descriptor.Name != "" {
		// Form must match: a "%" threshold needs a percentage form, a bare number
		// an absolute form.
		if strings.HasSuffix(strings.TrimSpace(value), cfgval.PercentSuffix) {
			if !descriptor.Percentage {
				add("%s uses a %% threshold but metric %q has no percentage form", path, name)
			}
		} else if !descriptor.Absolute {
			add("%s uses an absolute threshold but metric %q has no absolute form", path, name)
		}
	}
	if scope == checks.MetricScopeSystem && !allowSystem {
		add("%s scope: system metric is only allowed in alert rules", path)
	}
}

func collectCheckNames(tree map[string]any) map[string]struct{} {
	names := map[string]struct{}{}
	for _, section := range []string{sectionChecks, sectionPreflight} {
		if entries, ok := tree[section].(map[string]any); ok {
			for name := range entries {
				names[name] = struct{}{}
			}
		}
	}
	return names
}

// collectSystemMetricChecks returns the names of checks that are scope:system
// metrics, so a remediation rule referencing one (via failed/active) can be
// flagged.
func collectSystemMetricChecks(tree map[string]any) map[string]struct{} {
	names := map[string]struct{}{}
	for _, section := range []string{sectionChecks, sectionPreflight} {
		entries, ok := tree[section].(map[string]any)
		if !ok {
			continue
		}
		for name, raw := range entries {
			if e, ok := raw.(map[string]any); ok && cfgval.String(e[checks.CheckKeyType]) == checks.CheckTypeMetric && cfgval.String(e[checks.CheckKeyScope]) == checks.MetricScopeSystem {
				names[name] = struct{}{}
			}
		}
	}
	return names
}

func presentOperators(node map[string]any) []string {
	var present []string
	for _, op := range conditionOperators {
		if _, ok := node[op]; ok {
			present = append(present, op)
		}
	}
	return present
}

func parseMetricValue(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if strings.HasSuffix(s, cfgval.PercentSuffix) {
		_, ok := cfgval.Percent(s)
		return ok
	}
	_, ok := cfgval.Float(s)
	return ok
}

func validateMinMatches(prefix string, window map[string]any, cycles int, hasCycles bool, add addFunc) {
	if value, present := window[rules.WindowKeyMinMatches]; present {
		matches, _ := cfgval.Int(value)
		switch {
		case matches <= 0:
			add("%s.min_matches must be > 0", prefix)
		case hasCycles && cycles > 0 && matches > cycles:
			add("%s.min_matches must be <= %s.cycles", prefix, prefix)
		}
	}
}

var windowLengthKeys = set(rules.WindowKeyCycles, rules.WindowKeyDuration)
var withinWindowKeys = set(rules.WindowKeyCycles, rules.WindowKeyDuration, rules.WindowKeyMinMatches)

// ruleWindowSectionKeys accepts min_matches in either mode: a service that
// overrides only the mode of a `within` default still inherits it.
var ruleWindowSectionKeys = set(rules.WindowKeyCycles, rules.WindowKeyDuration, rules.WindowKeyMinMatches, rules.FieldMode)

func inlineCheckEntry(fields map[string]any, typ string) map[string]any {
	entry := make(map[string]any, len(fields)+1)
	maps.Copy(entry, fields)
	entry[checks.CheckKeyType] = typ
	return entry
}
