package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/severity"
)

// validateCheckLevels reports the shape errors of a check's `levels:` block.
// declared is the narrowest severity the chain declares (unset when none does):
// a level must rise above it. Inert tiers are not errors; Warnings reports them.
func validateCheckLevels(path, typ string, entry map[string]any, declared severity.Level, add addFunc) {
	for _, msg := range checks.ValidateLevels(typ, entry, declared).Errors {
		add("%s.%s", path, msg)
	}
}

// validateServiceWatchGrading checks the gravity a service watch entry
// declares beside its check: a valid severity, which the generated check
// inherits, and no levels — tiers restate the check's own thresholds, so they
// belong inside check:, where a host watch requires them too.
func validateServiceWatchGrading(name string, entry map[string]any, add addFunc) {
	validateSeverityField(watchPath(name), entry, add)
	if _, present := entry[checks.CheckKeyLevels]; present {
		add("%s.%s grade the check's thresholds: declare them inside %s", watchPath(name), checks.CheckKeyLevels, WatchKeyCheck)
	}
}

// rejectLevels reports a `levels:` block where nothing grades it: a preflight
// check or an inline rule probe reads only the verdict.
func rejectLevels(path string, entry map[string]any, where string, add addFunc) {
	if _, present := entry[checks.CheckKeyLevels]; present {
		add("%s.%s are not supported on %s: it reads only the verdict", path, checks.CheckKeyLevels, where)
	}
}

// validateWatchCheckLevels validates the levels of a watch's check block. A
// multi-metric type grades one metric at a time, so its levels live in the
// metric block (validateMetricLevels), never on the shared check block.
func validateWatchCheckLevels(checkPath, typ string, entry, check map[string]any, add addFunc) {
	if checks.IsMultiMetricType(typ) {
		if _, present := check[checks.CheckKeyLevels]; present {
			add("%s.%s grade one metric: declare them inside the metric block", checkPath, checks.CheckKeyLevels)
		}
		return
	}
	validateCheckLevels(checkPath, typ, check, checks.DeclaredSeverity(entry, check), add)
}

// MetricCheckEntry is the check entry one metric block of a multi-metric
// watch builds into: the block's condition keys (not its then/for/within/
// clear), overridden by the shared check block, plus the metric it selects.
// Levels grade one metric's threshold, so only the metric block's `levels`
// count. The daemon builds each metric watch from it and validation grades
// the same entry, so the two cannot disagree about a tier.
func MetricCheckEntry(check map[string]any, key string, metric map[string]any) map[string]any {
	entry := map[string]any{}
	for k, v := range metric {
		switch k {
		case rules.RuleFieldThen, rules.RuleFieldFor, rules.RuleFieldWithin, rules.RuleFieldClear:
		default:
			entry[k] = v
		}
	}
	maps.Copy(entry, check)
	entry[checks.CheckKeyMetric] = key
	if levels, ok := metric[checks.CheckKeyLevels]; ok {
		entry[checks.CheckKeyLevels] = levels
	} else {
		delete(entry, checks.CheckKeyLevels)
	}
	return entry
}

// validateMetricLevels validates one metric block's levels.
func validateMetricLevels(prefix, typ, key string, entry, metric map[string]any, add addFunc) {
	if _, present := metric[checks.CheckKeyLevels]; !present {
		return
	}
	check, _ := entry[WatchKeyCheck].(map[string]any)
	validateCheckLevels(prefix, typ, MetricCheckEntry(check, key, metric), checks.DeclaredSeverity(entry, check, metric), add)
}

// Warnings returns the advisory findings of a configuration that Validate
// accepts. It reports ignored levels, policy settings that limit nothing, watch
// settings written inside check, watches excluded by the configured runtime
// environment and disabled entries that name nothing. The daemon logs these and
// config validate prints them.
func Warnings(cfg *Config) []Issue {
	var issues []Issue
	warn := func(scope, path, typ string, entry map[string]any, declared severity.Level) {
		for _, msg := range checks.ValidateLevels(typ, entry, declared).Ignored {
			issues = append(issues, Issue{Scope: scope, Msg: path + "." + msg})
		}
	}
	// Pruned, like the daemon: a watch gated off on this host grades nothing.
	watches, _, skipped := cfg.resolveWatches(true)
	env := cfg.Global.RuntimeEnvironment()
	names := slices.AppendSeq(skipped, maps.Keys(watches))
	slices.Sort(names)
	for _, name := range names {
		raw, present := watches[name]
		if !present {
			issues = append(issues, Issue{Scope: globalScope, Msg: fmt.Sprintf("%s skipped for %s: %s", watchPath(name), keyRuntimeEnvironment, env)})
			continue
		}
		entry, ok := raw.(map[string]any)
		if !ok || cfgval.Disabled(entry) {
			continue
		}
		watchLevelWarnings(name, entry, func(path, typ string, check map[string]any, declared severity.Level) {
			warn(globalScope, path, typ, check, declared)
		})
		issues = append(issues, watchPolicyWarnings(globalScope, name, entry)...)
		issues = append(issues, misplacedWatchSettings(globalScope, name, entry, false)...)
	}
	inputs := cfg.newResolutionInputs()
	for _, name := range cfg.ServiceNames {
		resolved, errs := cfg.resolveServiceWithInputs(name, true, inputs)
		if len(errs) > 0 || resolved.Tree == nil || cfgval.Disabled(resolved.Tree) {
			continue
		}
		merged, err := cfg.mergedService(resolved.Name, nil)
		if err != nil {
			continue
		}
		scope := cfg.serviceScope(resolved.Name)
		for _, path := range disabledWithoutBase(merged) {
			issues = append(issues, Issue{Scope: scope, Msg: path + " is disabled but the service inherits no such entry; check its name"})
		}
		promoted := promotedWatchChecks(merged, resolved.Tree)
		serviceLevelWarnings(resolved.Tree, promoted, func(path, typ string, entry map[string]any, declared severity.Level) {
			warn(scope, path, typ, entry, declared)
		})
		issues = append(issues, policyWindowWarnings(scope, policyPathMaxActionsWindow, resolved.Tree)...)
		serviceWatches, _ := resolved.Tree[sectionWatches].(map[string]any)
		for _, watch := range slices.Sorted(maps.Keys(serviceWatches)) {
			if entry, ok := serviceWatches[watch].(map[string]any); ok && !cfgval.Disabled(entry) {
				issues = append(issues, watchPolicyWarnings(scope, watch, entry)...)
				issues = append(issues, misplacedWatchSettings(scope, watch, entry, false)...)
			}
		}
		declared := SectionMap(merged, sectionWatches)
		for _, watch := range slices.Sorted(maps.Keys(promoted)) {
			entry, _ := declared[watch].(map[string]any)
			issues = append(issues, misplacedWatchSettings(scope, watch, entry, true)...)
		}
	}
	return issues
}

// watchPolicyWarnings reports what a watch's policy declares and nothing reads.
// Only the native actions are paced, so with a hook alone the operator would
// expect a cooldown that never comes.
func watchPolicyWarnings(scope, name string, entry map[string]any) []Issue {
	if _, present := entry[sectionPolicy]; !present {
		return nil
	}
	then, _ := entry[rules.RuleFieldThen].(map[string]any)
	paced := []string{WatchThenKeyExpand, WatchThenKeyRemount, WatchThenKeyMakeStep, WatchThenKeyDrainOutput, WatchThenKeyKillQuery}
	if !slices.ContainsFunc(paced, func(key string) bool { return then[key] != nil }) {
		return []Issue{{Scope: scope, Msg: fmt.Sprintf("%s has no effect: it only paces the then actions %s, never a hook or a notification",
			watchFieldPath(name, sectionPolicy), strings.Join(paced, ", "))}}
	}
	return policyWindowWarnings(scope, watchPath(name)+"."+policyPathMaxActionsWindow, entry)
}

// misplacedWatchSettings reports the settings of a watch written inside its check
// block, where nothing reads them: the watch would fire on the first cycle, or
// act for real, against what the operator wrote. A promoted service watch became
// an entry of checks:, which has an interval and an enabled of its own.
func misplacedWatchSettings(scope, name string, entry map[string]any, promoted bool) []Issue {
	check, _ := entry[WatchKeyCheck].(map[string]any)
	misplaced := []string{rules.RuleFieldClear, rules.RuleFieldThen, keyDryRun, keyMonitor, sectionPolicy}
	if !promoted {
		misplaced = append(misplaced, keyInterval, keyEnabled)
	}
	if cfgval.String(check[checks.CheckKeyType]) != checks.CheckTypeProcess {
		// A process check has a for of its own, the age of the process.
		misplaced = append(misplaced, rules.RuleFieldFor)
	}
	slices.Sort(misplaced)
	var issues []Issue
	for _, key := range misplaced {
		if check[key] != nil {
			issues = append(issues, Issue{Scope: scope, Msg: fmt.Sprintf("%s has no effect: write %s beside check, not inside it", watchCheckFieldPath(name, key), key)})
		}
	}
	return issues
}

// policyWindowWarnings reports a max_actions_window without the max_actions it
// counts, which limits nothing. path is the window's full spelling.
func policyWindowWarnings(scope, path string, owner map[string]any) []Issue {
	policy, _ := owner[sectionPolicy].(map[string]any)
	if policy[rules.PolicyKeyMaxActionsWindow] == nil || policy[rules.PolicyKeyMaxActions] != nil {
		return nil
	}
	return []Issue{{Scope: scope, Msg: fmt.Sprintf("%s limits nothing without %s", path, rules.PolicyKeyMaxActions)}}
}

// disabledWithoutBase lists the disabled watches and process selectors of a
// merged service that hold nothing to disable. A misspelt name leaves the entry it
// meant active, but a deployed file may also disable one that a newer catalog
// removed, so Validate accepts it.
func disabledWithoutBase(merged map[string]any) []string {
	var paths []string
	for _, section := range []string{process.SectionProcesses, sectionWatches} {
		entries := SectionMap(merged, section)
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			entry, _ := entries[name].(map[string]any)
			if cfgval.Disabled(entry) && entry[WatchKeyCheck] == nil && entry[process.SelectorKeyExe] == nil && entry[process.SelectorKeyCmd] == nil {
				paths = append(paths, section+"."+name)
			}
		}
	}
	return paths
}

type levelVisitor func(path, typ string, entry map[string]any, declared severity.Level)

// promotedWatchChecks names the checks a resolved service generated from its
// own watches (one without then, or with a rule-class action): the watch is
// gone from the resolved tree and a check of its name took its place.
func promotedWatchChecks(merged, tree map[string]any) map[string]bool {
	declared, _ := merged[sectionWatches].(map[string]any)
	remaining, _ := tree[sectionWatches].(map[string]any)
	generated, _ := tree[sectionChecks].(map[string]any)
	promoted := map[string]bool{}
	for name := range declared {
		_, kept := remaining[name]
		_, checked := generated[name]
		if !kept && checked {
			promoted[name] = true
		}
	}
	return promoted
}

// watchLevelWarnings visits every graded check entry of one host watch: its
// check block, or each metric block of a multi-metric check.
func watchLevelWarnings(name string, entry map[string]any, visit levelVisitor) {
	check, ok := entry[WatchKeyCheck].(map[string]any)
	if !ok {
		return
	}
	typ := cfgval.String(check[checks.CheckKeyType])
	if !checks.IsMultiMetricType(typ) {
		visit(watchCheckPath(name), typ, check, checks.DeclaredSeverity(entry, check))
		return
	}
	metrics, _ := entry[sectionMetrics].(map[string]any)
	for _, key := range slices.Sorted(maps.Keys(metrics)) {
		if metric, ok := metrics[key].(map[string]any); ok {
			visit(watchMetricPath(name, key), typ, MetricCheckEntry(check, key, metric), checks.DeclaredSeverity(entry, check, metric))
		}
	}
}

// serviceLevelWarnings visits every graded check entry of one resolved service:
// its checks and the check blocks of the fire-and-forget watches that remain.
// A check promoted from a service watch is reported under the watch's check
// block, the path the operator wrote.
func serviceLevelWarnings(tree map[string]any, promoted map[string]bool, visit levelVisitor) {
	checkEntries, _ := tree[sectionChecks].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(checkEntries)) {
		entry, ok := checkEntries[name].(map[string]any)
		if !ok {
			continue
		}
		path := sectionChecks + "." + name
		if promoted[name] {
			path = watchCheckPath(name)
		}
		visit(path, cfgval.String(entry[checks.CheckKeyType]), entry, checks.DeclaredSeverity(entry))
	}
	watches, _ := tree[sectionWatches].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(watches)) {
		entry, ok := watches[name].(map[string]any)
		if !ok {
			continue
		}
		if check, ok := entry[WatchKeyCheck].(map[string]any); ok {
			visit(watchCheckPath(name), cfgval.String(check[checks.CheckKeyType]), check, checks.DeclaredSeverity(entry, check))
		}
	}
}
