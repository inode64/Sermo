package config

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/emission"
	"sermo/internal/process"
	"sermo/internal/rules"
)

func validateWatches(watches map[string]any, locksDir string, notifiers map[string]struct{}, defaultNotify []string, add addFunc) {
	for _, name := range slices.Sorted(maps.Keys(watches)) {
		prefix := watchPath(name)
		checkPath := watchCheckPath(name)
		entry, ok := watches[name].(map[string]any)
		if !ok {
			add(validationMappingFormat, prefix)
			continue
		}
		// "<service>:<watch>" names a service's embedded watch: a host watch
		// holding the separator would follow that service's pause and mute.
		if strings.Contains(name, ":") {
			add("%s: watch names must not contain ':'", prefix)
		}
		validateWatchHeader(name, entry, add)
		validateHostWatchFlags(name, entry, add)
		for key := range unknownBlockKeys(entry, validHostWatchKeys) {
			add(validationNotSupportedFormat, watchFieldPath(name, key))
		}
		if cfgval.Disabled(entry) {
			continue
		}

		// Entry-level fields are validated before the check so a watch with a
		// missing/invalid check still reports every other problem in one pass.
		validateWatchRuntimeFields(name, entry, add)
		validateSeverityField(prefix, entry, add)
		validateNotifyRefs(name, entry, notifiers, add)

		check, ok := entry[WatchKeyCheck].(map[string]any)
		if !ok {
			add(validationRequiredFormat, checkPath)
			continue
		}
		// Before the per-type switch, so net, icmp, swap, file and process are
		// covered too.
		typ := cfgval.String(check[checks.CheckKeyType])
		validateWatchCheckCommon(name, typ, entry, check, add)
		validateWatchCheckLevels(checkPath, typ, entry, check, add)
		validateRaidNotifyOn(name, typ, entry, notifiers, defaultNotify, add)
		validateWatchControl(name, typ, entry, check, watchControlSpec{
			field:              WatchKeyRAIDControl,
			watchType:          checks.CheckTypeRAID,
			watchTypeLabel:     "raid",
			key:                RAIDControlKeyPauseResume,
			requiredCheckField: checks.CheckKeyArray,
		}, add)
		validateWatchControl(name, typ, entry, check, watchControlSpec{
			field:          WatchKeyReplicationControl,
			watchType:      checks.CheckTypeReplication,
			watchTypeLabel: "replication",
			key:            ReplicationControlKeyStart,
		}, add)
		validateExpandControl(name, typ, entry, add)
		validateWatchMountBlock(name, typ, entry, add)
		switch typ {
		case checks.CheckTypeStorage:
			// The one single-shot type with its own case: a storage watch may carry
			// a then.expand action, so its hook block allows expand.
			validateStorageFields(checkPath, check, add)
			validateHookBlock(prefix, entry, watchNativeActions{expand: true, remount: true, recoverHook: true}, defaultNotify, add)
		case checks.CheckTypeNet:
			validateNetCheck(name, check, entry, defaultNotify, add)
		case checks.CheckTypeICMP:
			validateICMPCheck(name, check, entry, defaultNotify, add)
		case checks.CheckTypeSwap:
			validateSwapCheck(name, entry, defaultNotify, add)
		case checks.CheckTypeFile:
			validateFileCheck(name, check, entry, defaultNotify, add)
		case checks.CheckTypeProcess:
			validateProcessWatch(name, check, entry, defaultNotify, add)
		case checks.CheckTypeProcessPolicy:
			validateProcessPolicyWatch(name, check, entry, defaultNotify, add)
		case checks.CheckTypeUnownedProcesses:
			validateUnownedProcessesWatch(name, check, entry, defaultNotify, add)
		case checks.CheckTypeDBQueries:
			validateDBQueriesWatch(name, check, entry, false, defaultNotify, add)
		case "":
			add(validationRequiredFormat, watchCheckFieldPath(name, checks.CheckKeyType))
		default:
			// Any single-shot service check (tcp, http, load, oom, cert, …) can be
			// a host watch: validate its fields with the same per-type validators a
			// checks: section uses and require a hook (section: unified checks).
			if validateWatchableCheck(checkPath, typ, check, locksDir, add) {
				validateHookBlock(prefix, entry, watchNativeActions{makeStep: typ == checks.CheckTypeClock, drainOutput: typ == checks.CheckTypeTerminalOutput, recoverHook: true}, defaultNotify, add)
			} else {
				add(validationValueNotSupportedFormat, watchCheckFieldPath(name, checks.CheckKeyType), typ)
			}
		}
	}
}

type watchControlSpec struct {
	field, watchType, watchTypeLabel, key, requiredCheckField string
}

func validateWatchControl(name, typ string, entry, check map[string]any, spec watchControlSpec, add addFunc) {
	prefix := watchFieldPath(name, spec.field)
	value, present := entry[spec.field]
	if !present {
		return
	}
	control, ok := value.(map[string]any)
	if !ok {
		add(validationMappingFormat, prefix)
		return
	}
	if typ != spec.watchType {
		add("%s is only valid on a %s watch", prefix, spec.watchTypeLabel)
		return
	}
	if spec.requiredCheckField != "" && cfgval.String(check[spec.requiredCheckField]) == "" {
		add("%s requires check.%s", prefix, spec.requiredCheckField)
	}
	for key := range control {
		if key != spec.key {
			add("%s.%s is not supported", prefix, key)
		}
	}
	if value, found := control[spec.key]; !found {
		add("%s.%s is required", prefix, spec.key)
	} else if _, ok := value.(bool); !ok {
		add(validationBooleanFormat, prefix+"."+spec.key)
	}
}

// validateExpandControl checks the bound of an operator-chosen manual expand.
// Its size grammar is then.expand.by's.
func validateExpandControl(name, typ string, entry map[string]any, add addFunc) {
	prefix := watchFieldPath(name, WatchKeyExpandControl)
	value, present := entry[WatchKeyExpandControl]
	if !present {
		return
	}
	control, ok := value.(map[string]any)
	if !ok {
		add(validationMappingFormat, prefix)
		return
	}
	if typ != checks.CheckTypeStorage {
		add("%s is only valid on a storage watch", prefix)
		return
	}
	for key := range control {
		if key != ExpandControlKeyMax {
			add("%s.%s is not supported", prefix, key)
		}
	}
	if _, ok := cfgval.PositiveByteSize(control[ExpandControlKeyMax]); !ok {
		add("%s %q must be a positive size with a K/M/G/T suffix (e.g. 50G)", prefix+"."+ExpandControlKeyMax, cfgval.String(control[ExpandControlKeyMax]))
	}
}

func validateWatchMountBlock(name, typ string, entry map[string]any, add addFunc) {
	mountPath := watchFieldPath(name, keyMount)
	mount, ok := entry[keyMount].(map[string]any)
	if _, present := entry[keyMount]; !present {
		return
	}
	if !ok {
		add(validationMappingFormat, mountPath)
		return
	}
	if typ != checks.CheckTypeStorage {
		add("%s is only valid on a storage watch", mountPath)
		return
	}
	validateStorageMount(mount, func(format string, args ...any) {
		add("%s.%s", watchPath(name), fmt.Sprintf(format, args...))
	})
}

// validateServiceWatches validates a service tree's embedded `watches:` section.
// Fire-and-forget entries run the host-watch runtime with the service's scoped
// check deps, so service-scoped service/metric/process_count checks are permitted
// here while per-PID process watches and net/icmp/swap multi-metric watches
// are rejected. Entries without then are desugared to checks:, and entries with
// then.action are desugared to checks:+rules:, by expandServiceWatches; this pass
// still validates their grammar when it sees an unexpanded tree. Per-type field
// grammar is shared with host watches.
func validateServiceWatches(tree map[string]any, locksDir string, notifiers map[string]struct{}, defaultNotify []string, add addFunc) {
	watches, ok := tree[sectionWatches].(map[string]any)
	if !ok {
		if _, present := tree[sectionWatches]; present {
			add("watches must be a mapping of named watches")
		}
		return
	}
	for _, name := range slices.Sorted(maps.Keys(watches)) {
		entry, ok := watches[name].(map[string]any)
		if !ok {
			add(validationMappingFormat, watchPath(name))
			continue
		}
		validateServiceWatch(name, entry, locksDir, notifiers, defaultNotify, add)
	}
}

func validateServiceWatch(name string, entry map[string]any, locksDir string, notifiers map[string]struct{}, defaultNotify []string, add addFunc) {
	prefix := watchPath(name)
	if name == ServiceMonitorKeyVersion || name == ServiceMonitorKeyConfig {
		add("%s name is reserved for the version/config monitor; rename it", prefix)
		return
	}
	if cfgval.Disabled(entry) {
		return
	}
	validateWatchHeader(name, entry, add)
	validateWatchRuntimeFields(name, entry, add)
	validateServiceWatchNotify(name, entry, notifiers, add)
	validateServiceWatchGrading(name, entry, add)
	checkPath := watchCheckPath(name)
	check, ok := entry[WatchKeyCheck].(map[string]any)
	if !ok {
		add(validationRequiredFormat, checkPath)
		return
	}
	typ := cfgval.String(check[checks.CheckKeyType])
	validateWatchCheckCommon(name, typ, entry, check, add)
	if typ == "" {
		add(validationRequiredFormat, watchCheckFieldPath(name, checks.CheckKeyType))
		return
	}
	validateRaidNotifyOn(name, typ, entry, notifiers, defaultNotify, add)
	if typ == checks.CheckTypeDBQueries {
		validateDBQueriesWatch(name, check, entry, true, defaultNotify, add)
		return
	}
	validateCheckLevels(checkPath, typ, check, checks.DeclaredSeverity(entry, check), add)
	rawThen, hasThen := entry[rules.RuleFieldThen]
	then, _ := rawThen.(map[string]any)
	if !hasThen {
		if !validateSingleShotCheckFields(checkPath, typ, check, locksDir, add) {
			add(validationValueNotSupportedFormat, watchCheckFieldPath(name, checks.CheckKeyType), typ)
		}
		return
	}
	// A file watch with native actions runs the stateful watcher, whose paths
	// and change conditions differ from the single-shot file check grammar.
	if typ == checks.CheckTypeFile && cfgval.String(then[rules.RuleFieldAction]) == "" {
		validateFileCheck(name, check, entry, defaultNotify, add)
		return
	}
	if typ == checks.CheckTypeProcess && checks.ProcessStateWatch(check) && cfgval.String(then[rules.RuleFieldAction]) == "" {
		validateProcessStateWatch(name, check, entry, defaultNotify, add)
		return
	}
	if !validateServiceWatchType(name, typ, checkPath, check, locksDir, add) {
		return
	}
	if action := cfgval.String(then[rules.RuleFieldAction]); action != "" {
		validateWatchThenAction(prefix, action, then, add)
		return
	}
	storage := typ == checks.CheckTypeStorage
	validateHookBlock(prefix, entry, watchNativeActions{expand: storage, remount: storage, makeStep: typ == checks.CheckTypeClock, drainOutput: typ == checks.CheckTypeTerminalOutput, recoverHook: true}, defaultNotify, add)
}

// validateWatchCheckCommon validates the fields every check type shares. A
// watch's check block never reaches validateCheckSection, and the builder drops
// a watch whose check it cannot build.
func validateWatchCheckCommon(name, typ string, entry, check map[string]any, add addFunc) {
	validateWatchCheckFields(watchCheckPath(name), typ, check, add)
	// Only the multi-metric types are built from metrics:, so on another type its
	// conditions and hooks would never run.
	if _, present := entry[sectionMetrics]; present && typ != "" && !checks.IsMultiMetricType(typ) {
		add("%s is not supported on a %s watch: declare the condition in check: and the actions in then:", watchMetricsPath(name), typ)
	}
}

// validateWatchCheckFields validates the fields a watch's check block shares with
// each metric block of a multi-metric watch, which may override them.
func validateWatchCheckFields(path, typ string, fields map[string]any, add addFunc) {
	validateCheckSummary(path, fields, add)
	validateWatchSkipWhenIdle(path, fields, add)
	validateCheckReporting(path, fields, add)
	validatePositiveDurationField(fields, checks.CheckKeyTimeout, path+"."+checks.CheckKeyTimeout, add)
	validateCheckBands(path, typ, fields, add)
	validateWatchSLA(path, typ, fields, add)
}

func validateWatchHeader(name string, entry map[string]any, add addFunc) {
	validateWatchMetadata(name, entry, add)
	if mode, present := entry[keyMonitor]; present {
		validateMonitorMode(watchFieldPath(name, keyMonitor), mode, add)
	}
}

// validateHostWatchFlags rejects the entry flags a host watch would otherwise
// misread: a non-boolean `enabled` (YAML 1.2 `no` is a string) keeps the watch
// running. A boolean `delete` is consumed by the `.local` override loader, so
// any `delete` still present is either non-boolean or sits in a base document
// where it would be ignored.
func validateHostWatchFlags(name string, entry map[string]any, add addFunc) {
	if v, present := entry[keyEnabled]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanLiteralFormat, watchFieldPath(name, keyEnabled))
		}
	}
	if v, present := entry[keyDelete]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanLiteralFormat, watchFieldPath(name, keyDelete))
		} else {
			add("%s is only supported in a %s override", watchFieldPath(name, keyDelete), localDirSuffix)
		}
	}
}

func validateWatchRuntimeFields(name string, entry map[string]any, add addFunc) {
	prefix := watchPath(name)
	validatePositiveDurationField(entry, keyInterval, watchFieldPath(name, keyInterval), add)
	if v, present := entry[keyDryRun]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, watchFieldPath(name, keyDryRun))
		}
	}
	validateEmission(entry, watchFieldPath(name, emission.Section), add)
	validateWindow(prefix, entry, add)
	validateWatchPolicy(prefix, entry, add)
}

func validateServiceWatchNotify(name string, entry map[string]any, notifiers map[string]struct{}, add addFunc) {
	prefix := watchPath(name)
	if then, ok := entry[rules.RuleFieldThen].(map[string]any); ok {
		if _, present := then[rules.RuleFieldNotify]; present {
			validateNotifySelection(thenFieldPath(prefix, rules.RuleFieldNotify), then[rules.RuleFieldNotify], notifiers, add)
		}
	}
}

func validateServiceWatchType(name, typ, checkPath string, check map[string]any, locksDir string, add addFunc) bool {
	checkTypePath := watchCheckFieldPath(name, checks.CheckKeyType)
	switch {
	case typ == checks.CheckTypeNet || typ == checks.CheckTypeICMP || typ == checks.CheckTypeSwap:
		add("%s %q is host-scoped; declare it under the global watches: section", checkTypePath, typ)
		return false
	case typ == checks.CheckTypeProcess && !checks.ProcessStateWatch(check):
		add("%s \"process\" matches host-wide (and can kill); use process_count or metric for service-scoped process monitoring, or a host watch", checkTypePath)
		return false
	}
	if validateSingleShotCheckFields(checkPath, typ, check, locksDir, add) {
		return true
	}
	add(validationValueNotSupportedFormat, checkTypePath, typ)
	return false
}

// isRuleClassAction reports whether a then.action turns a service watch into a
// checks:+rules: desugar target — an operation (restart/start/stop/reload/resume),
// a guard (block) or an alert — rather than a fire-and-forget hook/notify/expand/kill
// watch.
func isRuleClassAction(action string) bool {
	return rules.ActionType(action).Valid()
}

// validateWatchThenAction validates the grammar of a service watch's
// then.action and reports whether it is sound: the desugarer only emits a
// rule for a sound action, so the rule validator never repeats these issues
// under the rule's path.
func validateWatchThenAction(prefix, action string, then map[string]any, report addFunc) bool {
	ok := true
	add := func(format string, args ...any) {
		ok = false
		report(format, args...)
	}
	if !isRuleClassAction(action) {
		add(validationNotOneOfFormat, thenFieldPath(prefix, rules.RuleFieldAction), action, rules.RuleActionSummary)
		return false
	}
	for _, k := range []string{WatchThenKeyHook, WatchThenKeyExpand, WatchThenKeyKill, WatchThenKeyMakeStep, WatchThenKeyRemount, WatchThenKeyDrainOutput} {
		if _, has := then[k]; has {
			add("%s cannot be combined with an action (a watch is either an operation/alert or a fire-and-forget %s)", thenFieldPath(prefix, k), k)
		}
	}

	for k := range unknownBlockKeys(then, watchActionKeys) {
		add("%s is not supported with an action", thenFieldPath(prefix, k))
	}
	if action == string(rules.ActionBlock) {
		if _, hasNotify := then[rules.RuleFieldNotify]; hasNotify {
			add("%s is not supported with action: block; guard rules do not notify", thenFieldPath(prefix, rules.RuleFieldNotify))
		}
		if cfgval.String(then[rules.RuleFieldMessage]) == "" {
			add("%s is required with action: block", thenFieldPath(prefix, rules.RuleFieldMessage))
		}
		blocks := cfgval.StringList(then[rules.RuleFieldBlocks])
		if len(blocks) == 0 {
			add("%s requires a non-empty blocks: [list of actions] for a block (guard) action", prefix+"."+rules.RuleFieldThen)
		}
		for _, b := range blocks {
			if t := rules.ActionType(b); !t.IsOperation() && !t.IsManualOperation() {
				add("%s entry %q must be an operation action (restart/start/stop/reload/resume/pause/repair)", thenFieldPath(prefix, rules.RuleFieldBlocks), b)
			}
		}
	} else if action == string(rules.ActionAlert) {
		if cfgval.String(then[rules.RuleFieldMessage]) == "" {
			add("%s is required with action: alert", thenFieldPath(prefix, rules.RuleFieldMessage))
		}
	} else if _, hasBlocks := then[rules.RuleFieldBlocks]; hasBlocks {
		add("%s is only valid with action: block", thenFieldPath(prefix, rules.RuleFieldBlocks))
	}
	return ok
}

// unpromotedWatchKeys configure the watch runtime. A check-only or then.action
// entry leaves no watch behind to read them, and neither a check nor a rule can
// carry them, so they are refused: `monitor: disabled` or a stricter `policy`
// dropped here would leave the generated remediation acting as if never written.
var unpromotedWatchKeys = [...]string{
	keyMonitor, sectionPolicy, sectionMetrics, keyMount, WatchKeyRAIDControl, WatchKeyReplicationControl,
	WatchKeyExpandControl,
}

// ruleWindowKeys shape only the rule a then.action generates. A check-only
// entry becomes a check, graded on every cycle, so a window there would be
// dropped while the check still reports from its first failed cycle.
var ruleWindowKeys = [...]string{rules.RuleFieldFor, rules.RuleFieldWithin, rules.RuleFieldClear}

// validatePromotedWatch reports what a check-only or then.action entry declares
// that promotion cannot honor. action is "" for a check-only entry.
func validatePromotedWatch(name, action string, entry map[string]any, add addFunc) {
	for _, key := range unpromotedWatchKeys {
		if _, present := entry[key]; present {
			add("%s is not supported on a watch that becomes a check or rule (one with no then, or with then.action)", watchFieldPath(name, key))
		}
	}
	if action == "" {
		for _, key := range ruleWindowKeys {
			if _, present := entry[key]; present {
				add("%s is not supported on a watch with no then: it becomes a check, graded on every cycle; add then: { action: alert, message: ... } to wait for the window", watchFieldPath(name, key))
			}
		}
	}
	raw, present := entry[keyDryRun]
	if !present || action == "" {
		return
	}
	if _, ok := raw.(bool); !ok {
		add(validationBooleanFormat, watchFieldPath(name, keyDryRun))
	} else if action == string(rules.ActionBlock) {
		add("%s is not supported with action: block; a guard refuses operations in dry-run mode too", watchFieldPath(name, keyDryRun))
	}
}

func validateWatchMetadata(name string, entry map[string]any, add addFunc) {
	for _, key := range []string{keyDisplayName, keyDescription, keyCategory} {
		if v, present := entry[key]; present {
			if _, ok := v.(string); !ok {
				add("%s must be a string", watchFieldPath(name, key))
			}
		}
	}
}

// validateWatchMakeStepAction checks a clock watch's `then.makestep` action: the
// forced clock correction Sermo issues natively over chronyd's command socket.
// Unlike then.expand it REQUIRES a positive watch-level policy.cooldown (safety
// invariant 8) — a zero policy allows an action on every cycle, and a clock step
// is a discontinuity, not an idempotent nudge.
func validateWatchMakeStepAction(prefix string, block, then map[string]any, allow bool, add addFunc) bool {
	raw, present := then[WatchThenKeyMakeStep]
	step, hasStep := raw.(map[string]any)
	switch {
	case present && !hasStep:
		add("%s must be a mapping with an optional %s", thenMakeStepPath(prefix), WatchMakeStepKeySocket)
	case hasStep && !allow:
		add("%s is only valid on a clock watch", thenMakeStepPath(prefix))
	case hasStep:
		// Reject rather than ignore an unknown key: a host/port here would look
		// like the daemon was addressed that way, and it cannot be — chronyd's
		// UDP port refuses privileged commands.
		for _, key := range slices.Sorted(maps.Keys(step)) {
			if key != WatchMakeStepKeySocket {
				add(validationNotSupportedFormat, thenMakeStepPath(prefix)+"."+key)
			}
		}
		if socket := cfgval.String(step[WatchMakeStepKeySocket]); socket != "" && !filepath.IsAbs(socket) {
			add("%s %q must be an absolute path to chronyd's command socket",
				thenMakeStepPath(prefix)+"."+WatchMakeStepKeySocket, socket)
		}
		requireWatchCooldown(prefix, thenMakeStepPath(prefix), block, "a forced clock step must be paced", add)
	}
	return hasStep
}

// validateWatchRemountAction checks a storage watch's `then.remount` action:
// detach a hung, stale or missing mount and mount it again. It needs the check to
// assert `mounted: true` — that assertion is what reports the mount hung or
// missing — and, like then.makestep, a positive policy.cooldown: a forced
// unmount fails the I/O its users have pending, so it must be paced.
func validateWatchRemountAction(prefix string, block, then map[string]any, allow bool, add addFunc) bool {
	raw, present := then[WatchThenKeyRemount]
	remount, hasRemount := raw.(map[string]any)
	switch {
	case present && !hasRemount:
		add(validationMappingFormat, thenRemountPath(prefix))
	case hasRemount && !allow:
		add("%s is only valid on a storage watch", thenRemountPath(prefix))
	case hasRemount:
		for _, key := range slices.Sorted(maps.Keys(remount)) {
			add(validationNotSupportedFormat, thenRemountPath(prefix)+"."+key)
		}
		check, _ := block[WatchKeyCheck].(map[string]any)
		if mounted, ok := check[checks.CheckKeyMounted].(bool); !ok || !mounted {
			add("%s requires %s: true", thenRemountPath(prefix), prefix+"."+WatchKeyCheck+"."+checks.CheckKeyMounted)
		}
		requireWatchCooldown(prefix, thenRemountPath(prefix), block, "a forced unmount must be paced", add)
	}
	return hasRemount
}

// requireWatchCooldown rejects a native action at actionPath unless the watch
// declares a positive policy.cooldown: an ungated action runs every firing
// cycle, and why is the action's own reason.
func requireWatchCooldown(prefix, actionPath string, block map[string]any, why string, add addFunc) {
	policy, _ := block[sectionPolicy].(map[string]any)
	if !isPositiveDuration(cfgval.String(policy[rules.PolicyKeyCooldown])) {
		add("%s requires %s as a positive duration: %s", actionPath, prefix+"."+policyPathCooldown, why)
	}
}

// watchNativeActions names the native then-actions a watch type permits. A
// struct rather than three adjacent booleans, which no call site could read.
type watchNativeActions struct {
	expand      bool
	remount     bool
	killQuery   bool
	kill        bool
	makeStep    bool
	drainOutput bool
	// recoverHook admits then.recover_hook: only single-check watches carry the
	// failed-to-ok edge it runs on.
	recoverHook bool
}

// validateHookBlock validates a `then` action block: a hook and/or a notify list
// (at least one), or a storage-only expand action. The hook command (when present)
// must be a non-empty array with a valid optional timeout. Notifier-name
// references are checked separately by validateNotifyRefs (which has the
// configured notifier set).
func validateHookBlock(prefix string, block map[string]any, allow watchNativeActions, defaultNotify []string, add addFunc) {
	then, ok := watchThenMapping(prefix, block, add)
	if !ok {
		return
	}
	validateWatchThenKeys(prefix, then, add)
	// A hook in another shape would otherwise be dropped whenever notify or a
	// native action already satisfies the block.
	for _, key := range []string{WatchThenKeyHook, WatchThenKeyRecoverHook} {
		if v, present := then[key]; present {
			if _, ok := v.(map[string]any); !ok {
				add(validationMappingFormat, thenFieldPath(prefix, key))
			}
		}
	}
	hook, hasHook := then[WatchThenKeyHook].(map[string]any)
	recoverHook, hasRecoverHook := then[WatchThenKeyRecoverHook].(map[string]any)
	if _, present := then[WatchThenKeyRecoverHook]; present && !allow.recoverHook {
		add("%s is only supported on single-check watches", thenFieldPath(prefix, WatchThenKeyRecoverHook))
		hasRecoverHook = false
	}
	notify := cfgval.StringList(then[rules.RuleFieldNotify])
	_, hasNotifyOn := then[WatchThenKeyNotifyOn]
	validateWatchNotifyInterval(prefix, then, hasNotifyOn, notify, defaultNotify, add)
	hasExpand := validateWatchExpandAction(prefix, then, allow.expand, add)
	hasKill := validateWatchKillAction(prefix, then, allow.kill, add)
	hasMakeStep := validateWatchMakeStepAction(prefix, block, then, allow.makeStep, add)
	hasRemount := validateWatchRemountAction(prefix, block, then, allow.remount, add)
	hasDrainOutput := validateWatchDrainOutputAction(prefix, block, then, allow.drainOutput, add)
	_, hasKillQuery := then[WatchThenKeyKillQuery]
	if hasKillQuery && !allow.killQuery {
		add("%s is only valid on a service db_queries watch", thenFieldPath(prefix, WatchThenKeyKillQuery))
	}
	// An explicit `then: { notify: [none] }` (or with a hook/expand/kill too) is a
	// deliberate monitor-only watch (state in the dashboard and events, no
	// delivery). A present `then` that selects nothing is rejected. Omitting the
	// `then` key entirely is another supported way to get alert-only behavior.
	if !hasHook && !hasRecoverHook && !hasNotifyOn && !HasEffectiveNotifyAction(notify, defaultNotify) && !hasExpand && !hasKill && !hasMakeStep && !hasRemount && !hasDrainOutput && !hasKillQuery && !NotifyOptedOut(notify) {
		add("%s requires a hook, notify, kill, expand, remount, drain_output and/or makestep", prefix+"."+rules.RuleFieldThen)
		return
	}
	validateWatchHookAction(prefix, WatchThenKeyHook, hook, hasHook, add)
	validateWatchHookAction(prefix, WatchThenKeyRecoverHook, recoverHook, hasRecoverHook, add)
}

// validateWatchHookAction validates the identical hook and recover_hook command
// grammar; the caller retains the policy that decides whether recover_hook is
// available for a watch type.
func validateWatchHookAction(prefix, field string, hook map[string]any, hasHook bool, add addFunc) {
	if !hasHook {
		return
	}
	path := thenFieldPath(prefix, field)
	// Every hook runs with the daemon's account, so a `user` left unread would
	// run the command with more authority than the operator gave it.
	rejectUnknownKeys(path, hook, watchHookKeys, add)
	if !cfgval.IsNonEmptyStringArray(hook[WatchHookKeyCommand]) {
		add("%s must be a non-empty array", path+"."+WatchHookKeyCommand)
	}
	validatePositiveDurationField(hook, WatchHookKeyTimeout, path+"."+WatchHookKeyTimeout, add)
	validateCommandExpectations(path, hook, add)
}

func watchThenMapping(prefix string, block map[string]any, add addFunc) (map[string]any, bool) {
	rawThen, present := block[rules.RuleFieldThen]
	if !present {
		// Absent `then` is valid: the watch is alert/monitor-only. Its `check` +
		// `for` (or per-metric conditions) still produces firing state and events,
		// but does not inherit global notifications or run a hook.
		return nil, false
	}
	then, ok := rawThen.(map[string]any)
	if !ok {
		add(validationMappingFormat, prefix+"."+rules.RuleFieldThen)
	}
	return then, ok
}

func validateWatchThenKeys(prefix string, then map[string]any, add addFunc) {
	for key := range unknownBlockKeys(then, watchThenKeys) {
		add(validationNotSupportedFormat, thenFieldPath(prefix, key))
	}
}

func validateWatchNotifyInterval(prefix string, then map[string]any, hasNotifyOn bool, notify, defaultNotify []string, add addFunc) {
	v, present := then[WatchThenKeyNotifyInterval]
	if !present {
		return
	}
	// notify_interval re-sends while a watch remains firing. It requires targets
	// and cannot be combined with event-specific notification routing.
	switch {
	case !isPositiveDuration(cfgval.String(v)):
		add(validationPositiveDurationFormat, thenFieldPath(prefix, WatchThenKeyNotifyInterval), cfgval.String(v))
	case hasNotifyOn:
		add("%s is not supported with %s", thenFieldPath(prefix, WatchThenKeyNotifyInterval), thenFieldPath(prefix, WatchThenKeyNotifyOn))
	case !HasEffectiveNotifyAction(notify, defaultNotify):
		add("%s has no effect without notify targets", thenFieldPath(prefix, WatchThenKeyNotifyInterval))
	}
}

func validateWatchExpandAction(prefix string, then map[string]any, allowExpand bool, add addFunc) bool {
	rawExpand, present := then[WatchThenKeyExpand]
	expand, hasExpand := rawExpand.(map[string]any)
	switch {
	case present && !hasExpand:
		add("%s must be a mapping with a `by` size", thenFieldPath(prefix, WatchThenKeyExpand))
	case hasExpand && !allowExpand:
		add("%s is only valid on a storage watch", thenFieldPath(prefix, WatchThenKeyExpand))
	case hasExpand:
		rejectUnknownKeys(thenFieldPath(prefix, WatchThenKeyExpand), expand, watchExpandKeys, add)
		if _, ok := cfgval.PositiveByteSize(expand[WatchExpandKeyBy]); !ok {
			add("%s %q must be a positive size with a K/M/G/T suffix (e.g. 5G)", thenFieldPath(prefix, WatchThenKeyExpand)+"."+WatchExpandKeyBy, cfgval.String(expand[WatchExpandKeyBy]))
		}
	}
	return hasExpand
}

func validateWatchKillAction(prefix string, then map[string]any, allowKill bool, add addFunc) bool {
	rawKill, present := then[WatchThenKeyKill]
	kill, hasKill := rawKill.(map[string]any)
	switch {
	case present && !hasKill:
		add(validationMappingFormat, thenKillPath(prefix))
	case hasKill && !allowKill:
		add("%s is only valid on a process or unowned_processes watch", thenKillPath(prefix))
	case hasKill:
		validateKillAction(prefix, kill, add)
	}
	return hasKill
}

// validateRaidNotifyOn validates the RAID-only event-specific notification
// mapping. It deliberately stays separate from then.notify: the latter keeps
// its existing firing-episode semantics.
func validateRaidNotifyOn(name, typ string, entry map[string]any, notifiers map[string]struct{}, defaultNotify []string, add addFunc) {
	then, ok := entry[rules.RuleFieldThen].(map[string]any)
	if !ok {
		return
	}
	raw, present := then[WatchThenKeyNotifyOn]
	if !present {
		return
	}
	prefix := thenFieldPath(watchPath(name), WatchThenKeyNotifyOn)
	events, err := cfgval.StrictStringList(raw)
	if err != nil || len(events) == 0 {
		add("%s must be a non-empty event list", prefix)
		return
	}
	allowed := raidNotifyEvents
	if typ == checks.CheckTypeLVM {
		allowed = lvmNotifyEvents
	}
	if typ != checks.CheckTypeRAID && typ != checks.CheckTypeLVM {
		add("%s is only valid on a raid or lvm watch", prefix)
		return
	}
	for _, event := range events {
		if _, ok := allowed[event]; !ok {
			add(validationValueNotSupportedFormat, prefix, event)
		}
	}
	if notify, present := then[rules.RuleFieldNotify]; present {
		validateNotifySelection(thenFieldPath(watchPath(name), rules.RuleFieldNotify), notify, notifiers, add)
	}
	if !HasEffectiveNotifyAction(cfgval.StringList(then[rules.RuleFieldNotify]), defaultNotify) {
		add("%s requires notify targets", prefix)
	}
}

var validKillActionKeys = map[string]struct{}{
	WatchKillKeySignal:              {},
	WatchKillKeyEscalate:            {},
	WatchKillKeyTermTimeout:         {},
	WatchKillKeyKillTimeout:         {},
	process.StopPolicyKeyKillOnlyIf: {},
}

// validateKillAction checks a process watch's `then.kill` action: an optional
// signal (TERM default, or KILL — validated by the same process.ParseKillSignal
// the daemon uses), an optional boolean `escalate`, and the optional grace
// durations that only apply when escalating.
func validateKillAction(prefix string, kill map[string]any, add addFunc) {
	// A misspelt key would silently send the default TERM without escalation.
	for key := range unknownBlockKeys(kill, validKillActionKeys) {
		add(validationNotSupportedFormat, thenKillPath(prefix)+"."+key)
	}
	if s := cfgval.String(kill[WatchKillKeySignal]); s != "" {
		if _, err := process.ParseKillSignal(s); err != nil {
			add("%s %q must be %s", thenKillPath(prefix)+"."+WatchKillKeySignal, s, process.KillSignalSummary)
		}
	}
	if v, present := kill[WatchKillKeyEscalate]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, thenKillPath(prefix)+"."+WatchKillKeyEscalate)
		}
	}
	for _, f := range []string{WatchKillKeyTermTimeout, WatchKillKeyKillTimeout} {
		validatePositiveDurationField(kill, f, thenKillPath(prefix)+"."+f, add)
	}
}

// validateWatchPolicy checks a watch-level `policy` block — the pacing for a
// firing watch's actions (notably then.expand): an optional positive cooldown
// plus the same max_actions/backoff extras a service policy allows. Unlike a
// service, a watch does not generally require a cooldown; absent means "fire
// every cycle". then.makestep is the exception and requires one, enforced by
// validateWatchMakeStepAction.
func validateWatchPolicy(prefix string, entry map[string]any, add addFunc) {
	raw, present := entry[sectionPolicy]
	if !present {
		return
	}
	policy, ok := raw.(map[string]any)
	if !ok {
		add("%s.policy must be a mapping", prefix)
		return
	}
	padd := func(format string, args ...any) { add("%s.%s", prefix, fmt.Sprintf(format, args...)) }
	validatePositiveDurationField(policy, rules.PolicyKeyCooldown, prefix+"."+policyPathCooldown, add)
	validatePolicyExtras(entry, padd)
}

// HasNotifyAction reports whether names selects at least one real notifier — a
// non-empty selection that is not the `none` sentinel. Shared by config
// validation, the daemon's watch builder and the wizard so the notify-selection
// rule lives in one place.
func HasNotifyAction(names []string) bool {
	return len(names) > 0 && !NotifyOptedOut(names)
}

// NotifyOptedOut reports whether a notify selection is the explicit `none`
// opt-out. Unlike an empty selection (which inherits the global default and is
// inert without one), the sentinel is a deliberate "monitor but never deliver"
// choice — valid anywhere a notify list is, even with no other action.
func NotifyOptedOut(names []string) bool {
	return slices.Contains(names, NotifyNone)
}

// HasEffectiveNotifyAction reports whether a watch ends up delivering to a
// notifier: an explicit selection (HasNotifyAction), or an omitted selection that
// inherits a non-empty defaultNotify. The `none` sentinel always suppresses
// delivery.
func HasEffectiveNotifyAction(names, defaultNotify []string) bool {
	if NotifyOptedOut(names) {
		return false
	}
	return HasNotifyAction(names) || (len(names) == 0 && len(defaultNotify) > 0)
}

// validateMetricWatchEntry rejects entry-level then/for/within on a multi-metric
// watch (net, icmp, swap): those fields belong inside each metric's own block.
func validateMetricWatchEntry(name string, entry map[string]any, add addFunc) {
	validateInvalidWatchEntryFields(name, "multi-metric", entry, []string{rules.RuleFieldThen, rules.RuleFieldFor, rules.RuleFieldWithin, rules.RuleFieldClear}, "metrics.<name>.%s", add)
}

// validateWatchSLA checks the check's `sla:` switch. A watch that reports single
// processes has no verdict over time, so it cannot record an availability series.
func validateWatchSLA(checkPath, typ string, check map[string]any, add addFunc) {
	raw, present := check[checks.CheckKeySLA]
	if !present {
		return
	}
	path := checkPath + "." + checks.CheckKeySLA
	if _, ok := raw.(bool); !ok {
		add(validationBooleanFormat, path)
	}
	perProcess := typ == checks.CheckTypeProcessPolicy || typ == checks.CheckTypeUnownedProcesses ||
		typ == checks.CheckTypeProcess && !checks.ProcessStateWatch(check)
	if perProcess {
		add("%s is not supported on a %s watch: it reports single processes, which have no availability to record", path, typ)
	}
}

// validateWatchWithoutPolicy rejects a policy on a file or process watch: each
// path or PID acts once when it fires, so a cooldown would promise a limit on its
// hooks and kills that nothing keeps.
func validateWatchWithoutPolicy(name, typ string, entry map[string]any, add addFunc) {
	validateInvalidWatchEntryFields(name, typ, entry, []string{sectionPolicy}, "", add)
}

// validateStatefulWatchEntry rejects entry-level for/within on a file or process
// watch: these use internal per-path/per-PID state and never read the shared
// rules window fields at the entry level.
func validateStatefulWatchEntry(name, typ string, entry map[string]any, add addFunc) {
	validateInvalidWatchEntryFields(name, typ, entry, []string{rules.RuleFieldFor, rules.RuleFieldWithin, rules.RuleFieldClear}, "", add)
}

func validateInvalidWatchEntryFields(name, typ string, entry map[string]any, keys []string, moveHint string, add addFunc) {
	for _, key := range keys {
		if _, present := entry[key]; present {
			msg := fmt.Sprintf("%s is not valid on a %s watch", watchFieldPath(name, key), typ)
			if moveHint != "" {
				msg += fmt.Sprintf("; move it into the metric's own block ("+moveHint+")", key)
			}
			add("%s", msg)
		}
	}
}

// validateNetCheck validates a net interface watch: an interface and a non-empty
// metrics map, each metric with a valid condition and its own hook.
func validateNetCheck(name string, check, entry map[string]any, defaultNotify []string, add addFunc) {
	validateMetricWatchEntry(name, entry, add)
	validateNetInterface(watchCheckFieldPath(name, checks.CheckKeyInterface), check[checks.CheckKeyInterface], add)
	validateMetricWatchEntries(name, "net", entry, defaultNotify, validateNetMetricCondition, add)
}

func validateMetricWatchEntries(name, typ string, entry map[string]any, defaultNotify []string, validateCondition func(string, string, map[string]any, addFunc), add addFunc) {
	watchMetrics, ok := entry[sectionMetrics].(map[string]any)
	if !ok || len(watchMetrics) == 0 {
		add("%s is required and must be non-empty for a %s check", watchMetricsPath(name), typ)
		return
	}
	for _, key := range slices.Sorted(maps.Keys(watchMetrics)) {
		prefix := watchMetricPath(name, key)
		metric, ok := watchMetrics[key].(map[string]any)
		if !ok {
			add(validationMappingFormat, prefix)
			continue
		}
		// A key written here for the whole watch, such as dry_run, would leave the
		// metric's own hook running for real.
		rejectUnknownKeys(prefix, metric, metricBlockKeys[typ], add)
		validateCondition(prefix, key, metric, add)
		validateWatchCheckFields(prefix, typ, metric, add)
		validateInterfaceFields(prefix, metric, add)
		validatePositiveIntField(metric, checks.CheckKeyCount, prefix+"."+checks.CheckKeyCount, add)
		validateMetricLevels(prefix, typ, key, entry, metric, add)
		validateEmission(metric, prefix+"."+emission.Section, add)
		validateHookBlock(prefix, metric, watchNativeActions{}, defaultNotify, add)
		// The builder refuses notify_on outside a raid or lvm watch and would
		// leave this metric unwatched.
		if then, ok := metric[rules.RuleFieldThen].(map[string]any); ok {
			if _, present := then[WatchThenKeyNotifyOn]; present {
				add("%s is only valid on a raid or lvm watch", thenFieldPath(prefix, WatchThenKeyNotifyOn))
			}
		}
		validateWindow(prefix, metric, add)
	}
}

// validateNetMetricCondition validates one net metric's condition fields:
// state (expect/on), speed (on: change) or errors (delta + optional counters).
// Shared by the multi-metric net watch and the single-shot net check, so the
// condition grammar cannot drift between the two surfaces.
func validateNetMetricCondition(prefix, metric string, m map[string]any, add addFunc) {
	switch metric {
	case checks.NetMetricState:
		validateStateMetric(prefix, m, add)
	case checks.NetMetricSpeed:
		if cfgval.String(m[checks.CheckKeyOn]) != checks.OnModeChange {
			add("%s requires on: change", prefix)
		}
	case checks.NetMetricErrors:
		delta, ok := m[checks.CheckKeyDelta].(map[string]any)
		if !ok {
			add("%s.delta {op, value} is required", prefix)
		} else {
			validateOpNumeric(prefix+"."+checks.CheckKeyDelta, delta, add)
		}
		if c, present := m[checks.CheckKeyCounters]; present {
			if !cfgval.IsNonEmptyStringArray(c) {
				add("%s.counters must be a non-empty list", prefix)
			}
		}
	case checks.NetMetricAddress:
		exp := cfgval.String(m[checks.CheckKeyExpect])
		onChange := cfgval.String(m[checks.CheckKeyOn]) == checks.OnModeChange
		if exp == "" && !onChange {
			add("%s requires expect: present|absent or on: change", prefix)
		} else if exp != "" && exp != checks.NetAddrPresent && exp != checks.NetAddrAbsent {
			add("%s.expect must be %s", prefix, checks.NetAddrSummary)
		}
	default:
		add("%s is not a supported net metric (%s)", prefix, checks.NetMetricSummary)
	}
}

// validateWatchableCheck validates the fields of a single-shot service check used
// as a host watch and reports whether the type is watchable. An explicit
// service target supplies its own backend; implicit service state, metric
// samples still need service context. Process state checks carry their own
// selector and use the same host-wide observer as service process checks.
func validateWatchableCheck(prefix, typ string, fields map[string]any, locksDir string, add addFunc) bool {
	if typ == checks.CheckTypeService && !cfgval.IsNonEmptyStringList(fields[checks.CheckKeyService]) {
		add("%s.service is required for a host service check", prefix)
	}
	if checks.IsServiceScopedType(typ) {
		return false
	}
	return validateSingleShotCheckFields(prefix, typ, fields, locksDir, add)
}

// validateSwapCheck validates a swap watch: a non-empty metrics map of usage
// (used_pct/free_pct/free_bytes thresholds) and/or io (per-cycle delta), each
// with its own hook (mirrors validateNetCheck).
func validateSwapCheck(name string, entry map[string]any, defaultNotify []string, add addFunc) {
	validateMetricWatchEntry(name, entry, add)
	validateMetricWatchEntries(name, "swap", entry, defaultNotify, validateSwapMetricCondition, add)
}

// validateSwapMetricCondition validates one swap metric's condition fields:
// usage (level thresholds) or io (per-cycle delta). Shared by the multi-metric
// swap watch and the single-shot swap check, so the condition grammar cannot
// drift between the two surfaces.
func validateSwapMetricCondition(prefix, metric string, m map[string]any, add addFunc) {
	switch metric {
	case checks.SwapMetricUsage:
		validateThresholdPreds(prefix, m, checks.SwapUsageFields, add)
	case checks.SwapMetricIO:
		delta, ok := m[checks.CheckKeyDelta].(map[string]any)
		if !ok {
			add("%s.delta {op, value} is required", prefix)
		} else {
			validateOpNumeric(prefix+"."+checks.CheckKeyDelta, delta, add)
		}
	default:
		add("%s is not a supported swap metric (%s)", prefix, checks.SwapMetricSummary)
	}
}

// validateStateMetric validates a state metric condition shared by net/icmp:
// expect up|down OR on: change.
func validateStateMetric(prefix string, m map[string]any, add addFunc) {
	exp := cfgval.String(m[checks.CheckKeyExpect])
	onChange := cfgval.String(m[checks.CheckKeyOn]) == checks.OnModeChange
	if exp == "" && !onChange {
		add("%s requires expect: up|down or on: change", prefix)
	} else if exp != "" && exp != checks.NetStateUp && exp != checks.NetStateDown {
		add("%s.expect must be %s", prefix, checks.NetStateSummary)
	}
}

// validateICMPCheck validates an icmp host watch: a host (+ optional positive
// count) and a non-empty metrics map, each metric with a valid condition and its
// own hook.
func validateICMPCheck(name string, check, entry map[string]any, defaultNotify []string, add addFunc) {
	validateMetricWatchEntry(name, entry, add)
	if cfgval.String(check[checks.CheckKeyHost]) == "" {
		add("%s is required for an icmp check", watchCheckFieldPath(name, checks.CheckKeyHost))
	}
	validateStringFields(watchCheckPath(name), check, add, checks.CheckKeyHost)
	validateInterfaceFields(watchCheckPath(name), check, add)
	validatePositiveIntField(check, checks.CheckKeyCount, watchCheckFieldPath(name, checks.CheckKeyCount), add)
	validateMetricWatchEntries(name, "icmp", entry, defaultNotify, validateICMPMetricCondition, add)
}

// validateICMPMetricCondition validates one icmp metric's condition fields:
// state (expect/on) or latency (threshold xor change). Shared by the
// multi-metric icmp watch and the single-shot icmp check, so the condition
// grammar cannot drift between the two surfaces.
func validateICMPMetricCondition(prefix, metric string, m map[string]any, add addFunc) {
	switch metric {
	case checks.NetMetricState:
		validateStateMetric(prefix, m, add)
	case checks.IcmpMetricLatency:
		validateParsedCheck(prefix, checks.ValidateICMPLatency(m), add)
	default:
		add("%s is not a supported icmp metric (%s)", prefix, checks.ICMPMetricSummary)
	}
}

// validateFileCheck validates a file watch: paths, optional recursive
// traversal flags, and at least one attribute condition (size threshold/change,
// permissions/owner on change, existence on delete, older_than), plus the entry's hook.
func validateFileCheck(name string, check, entry map[string]any, defaultNotify []string, add addFunc) {
	validateStatefulWatchEntry(name, checks.CheckTypeFile, entry, add)
	validateWatchWithoutPolicy(name, checks.CheckTypeFile, entry, add)
	if _, err := FileWatchPaths(check); err != nil {
		add("%s: %s", watchCheckPath(name), err)
	}
	for _, key := range []string{checks.CheckKeyRecursive, checks.CheckKeyIncludeHidden, checks.CheckKeyAbsentOK} {
		if v, present := check[key]; present {
			if _, ok := v.(bool); !ok {
				add(validationBooleanFormat, watchCheckFieldPath(name, key))
			}
		}
	}

	conds := 0
	if sz, present := fileWatchCondition(name, check, checks.CheckKeySize, add); present {
		conds++
		if sz != nil && cfgval.String(sz[checks.CheckKeyOn]) != checks.OnModeChange {
			_, numeric := cfgval.Float(cfgval.String(sz[checks.CheckKeyValue]))
			if !cfgval.IsCompareOp(cfgval.String(sz[checks.CheckKeyOp])) || !numeric {
				add("%s requires on: change or {op, value} with a numeric value", watchCheckFieldPath(name, checks.CheckKeySize))
			}
		}
	}
	for _, attr := range []string{checks.CheckKeyPermissions, checks.CheckKeyOwner, checks.CheckKeyChecksum} {
		if m, present := fileWatchCondition(name, check, attr, add); present {
			conds++
			if m != nil && cfgval.String(m[checks.CheckKeyOn]) != checks.OnModeChange {
				add("%s requires on: change", watchCheckFieldPath(name, attr))
			}
		}
	}
	if e, present := fileWatchCondition(name, check, checks.CheckKeyExistence, add); present {
		conds++
		if e != nil && cfgval.String(e[checks.CheckKeyOn]) != checks.OnModeDelete {
			add("%s requires on: delete", watchCheckFieldPath(name, checks.CheckKeyExistence))
		}
	}
	if v, present := check[checks.CheckKeyOlderThan]; present {
		conds++
		if !isPositiveDuration(cfgval.String(v)) {
			add("%s must be a valid positive duration", watchCheckFieldPath(name, checks.CheckKeyOlderThan))
		}
	}
	if conds == 0 {
		add("%s requires at least one of %s", watchCheckPath(name), FileWatchConditionSummary)
	}

	validateHookBlock(watchPath(name), entry, watchNativeActions{}, defaultNotify, add)
}

// fileWatchCondition reports whether a file watch condition is present and
// returns it when it is a mapping. A present condition in another shape is an
// error rather than being skipped while a sibling condition keeps the watch
// valid.
func fileWatchCondition(name string, check map[string]any, key string, add addFunc) (map[string]any, bool) {
	raw, present := check[key]
	if !present {
		return nil, false
	}
	m, ok := raw.(map[string]any)
	if !ok {
		add(validationMappingFormat, watchCheckFieldPath(name, key))
	}
	return m, true
}

// validateProcessWatch validates a process watch: a name, an optional user, and
// at least one condition (for duration, or cpu/memory/io {op, value}), plus the
// entry's hook.
func validateProcessWatch(name string, check, entry map[string]any, defaultNotify []string, add addFunc) {
	if checks.ProcessStateWatch(check) {
		validateProcessStateWatch(name, check, entry, defaultNotify, add)
		return
	}
	validateStatefulWatchEntry(name, checks.CheckTypeProcess, entry, add)
	validateWatchWithoutPolicy(name, checks.CheckTypeProcess, entry, add)
	if _, err := checks.ProcessWatchCgroup(check); err != nil {
		add("%s.%s", watchCheckPath(name), err.Error())
	}
	// The conditions are ANDed, so a misspelt predicate would silently widen
	// what the watch fires on and may kill.
	for key := range unknownBlockKeys(check, processWatchCheckKeys) {
		add(validationNotSupportedFormat, watchCheckFieldPath(name, key))
	}
	_, hasCmd, err := checks.ProcessCommandPattern(check)
	if err != nil {
		add("%s.%s", watchCheckPath(name), err.Error())
	}
	if cfgval.String(check[checks.CheckKeyName]) == "" && !hasCmd {
		add("%s requires name or cmd for a process check", watchCheckPath(name))
	}
	validateStringFields(watchCheckPath(name), check, add, checks.CheckKeyName)
	// An unquoted UID is a number; a list would be compared as text and match no
	// process.
	switch check[checks.CheckKeyUser].(type) {
	case []any, map[string]any:
		add("%s must be a user name or a numeric UID", watchCheckFieldPath(name, checks.CheckKeyUser))
	}
	conds := 0
	if v, present := check[checks.CheckKeyFor]; present {
		conds++
		if !isPositiveDuration(cfgval.String(v)) {
			add(validationPositiveDurationFormat, watchCheckFieldPath(name, checks.CheckKeyFor), cfgval.String(v))
		}
	}
	for _, attr := range checks.ProcessWatchPredFields {
		raw, present := check[attr]
		if !present {
			continue
		}
		conds++
		m, _ := raw.(map[string]any)
		_, numeric := cfgval.Float(cfgval.String(m[checks.CheckKeyValue]))
		if !cfgval.IsCompareOp(cfgval.String(m[checks.CheckKeyOp])) || !numeric {
			add("%s requires {op, value} with a numeric value", watchCheckFieldPath(name, attr))
		}
	}
	if v, present := check[checks.CheckKeyGone]; present {
		if b, ok := v.(bool); !ok {
			add(validationBooleanFormat, watchCheckFieldPath(name, checks.CheckKeyGone))
		} else if b {
			conds++
		}
	}
	if conds == 0 {
		add("%s requires at least one of %s", watchCheckPath(name), ProcessWatchConditionSummary)
	}

	// A process watch may carry a native `then.kill` action (as may
	// unowned_processes).
	validateHookBlock(watchPath(name), entry, watchNativeActions{kill: true}, defaultNotify, add)
	validateProcessWatchKillSelector(name, check, entry, add)
}

func validateProcessStateWatch(name string, check, entry map[string]any, defaultNotify []string, add addFunc) {
	validateProcessCheck(watchCheckPath(name), check, "", add)
	validateRequiredStringField(watchCheckPath(name), check, checks.CheckKeyState, checks.CheckTypeProcess, add)
	perPID := slices.Concat([]string{checks.CheckKeyName, checks.CheckKeyFor, checks.CheckKeyGone}, checks.ProcessWatchPredFields)
	for _, key := range perPID {
		if _, present := check[key]; present {
			add("%s is not supported with state; use exe, exe_any, user and cmd", watchCheckFieldPath(name, key))
		}
	}
	validateHookBlock(watchPath(name), entry, watchNativeActions{recoverHook: true}, defaultNotify, add)
}

func validateProcessWatchKillSelector(name string, check, entry map[string]any, add addFunc) {
	then, ok := entry[rules.RuleFieldThen].(map[string]any)
	if !ok {
		return
	}
	rawKill, present := then[WatchThenKeyKill]
	if !present {
		return
	}
	kill, _ := rawKill.(map[string]any)
	if _, limited := kill[process.StopPolicyKeyKillOnlyIf]; limited {
		add("%s.%s is not supported on a process watch: it signals the processes that check.name and check.user select", thenKillPath(watchPath(name)), process.StopPolicyKeyKillOnlyIf)
	}
	if !filepath.IsAbs(cfgval.String(check[checks.CheckKeyName])) {
		add("%s requires check.name to be an absolute resolved exe path", thenKillPath(watchPath(name)))
	}
	if cfgval.String(check[checks.CheckKeyUser]) == "" {
		add("%s requires check.user", thenKillPath(watchPath(name)))
	}
}

// validateProcessPolicyWatch validates the alert-only execution policy for one
// real user. Every configured allow entry needs an exact absolute executable;
// an optional cmd regex can only narrow that executable identity. The policy
// never accepts a hook or native action, so a configuration mistake cannot turn
// an observation watch into a process-control path.
func validateProcessPolicyWatch(name string, check, entry map[string]any, defaultNotify []string, add addFunc) {
	validateStatefulWatchEntry(name, checks.CheckTypeProcessPolicy, entry, add)
	if cfgval.String(check[checks.CheckKeyUser]) == "" {
		add("%s is required for a process_policy check", watchCheckFieldPath(name, checks.CheckKeyUser))
	}
	_, allowIssues := ParseProcessPolicyAllows(check[checks.CheckKeyAllow])
	allowPath := watchCheckFieldPath(name, checks.CheckKeyAllow)
	for _, issue := range allowIssues {
		problem := issue.Problem
		if issue.PathSuffix == "" {
			problem += " for a process_policy check"
		}
		add("%s %s", allowPath+issue.PathSuffix, problem)
	}
	if _, present := entry[sectionPolicy]; present {
		add("%s is not valid on an %s", watchFieldPath(name, sectionPolicy), ProcessPolicyActions.Description())
	}
	validateSetWatchThen(name, entry, defaultNotify, ProcessPolicyActions, add)
}

// validateUnownedProcessesWatch checks a host watch that lists the processes no
// init unit accounts for or whose executable belongs to no installed package.
// Its then block delivers notifications and, with an explicit kill_only_if
// selector, may signal the listed processes the selector authorizes; detection
// alone never authorizes a kill.
func validateUnownedProcessesWatch(name string, check, entry map[string]any, defaultNotify []string, add addFunc) {
	validateStatefulWatchEntry(name, checks.CheckTypeUnownedProcesses, entry, add)
	if _, present := check[checks.CheckKeyMinAge]; present {
		validatePositiveDurationField(check, checks.CheckKeyMinAge, watchCheckFieldPath(name, checks.CheckKeyMinAge), add)
	}
	if raw, present := check[checks.CheckKeyUsers]; present {
		if users, err := cfgval.StrictStringList(raw); err != nil || len(users) == 0 {
			add("%s must be a non-empty list of user names or ids", watchCheckFieldPath(name, checks.CheckKeyUsers))
		}
	}
	_, ignoreIssues := ParseProcessIdentityRules(check[checks.CheckKeyIgnore], checks.CheckTypeUnownedProcesses, checks.CheckKeyIgnore, false)
	ignorePath := watchCheckFieldPath(name, checks.CheckKeyIgnore)
	for _, issue := range ignoreIssues {
		add("%s %s", ignorePath+issue.PathSuffix, issue.Problem)
	}
	if _, present := entry[sectionPolicy]; present {
		add("%s is not valid on an %s", watchFieldPath(name, sectionPolicy), UnownedProcessesActions.Description())
	}
	validateSetWatchThen(name, entry, defaultNotify, UnownedProcessesActions, add)
}

// validateSetWatchThen permits only the then vocabulary of a set-evaluating
// process watch: notification delivery and, when the shape allows it, a
// then.kill action with its own kill_only_if selector. Omitting then remains
// valid and records a dashboard and event-log alert without running an
// external action.
func validateSetWatchThen(name string, entry map[string]any, defaultNotify []string, shape SetWatchActions, add addFunc) {
	prefix := watchPath(name)
	then, ok := watchThenMapping(prefix, entry, add)
	if !ok {
		return
	}
	for _, key := range slices.Sorted(maps.Keys(then)) {
		if !shape.Accepts(key) {
			add("%s is not valid on an %s", thenFieldPath(prefix, key), shape.Description())
		}
	}
	notify := cfgval.StringList(then[rules.RuleFieldNotify])
	validateWatchNotifyInterval(prefix, then, false, notify, defaultNotify, add)
	// A shape without kill already rejected then.kill in the Accepts loop above;
	// the kill grammar is only validated where the key is accepted.
	if shape.Kill && validateWatchKillAction(prefix, then, true, add) {
		validateWatchKillOnlyIf(prefix, then, add)
	}
	if len(then) == 0 {
		add("%s %s", prefix+"."+rules.RuleFieldThen, shape.EmptyThenMessage())
	}
}

// validateWatchKillOnlyIf requires the paired users/exe_any selector on a watch
// whose kill targets are found by host-wide classification rather than by a
// name the operator wrote: without it the action has no authority at all.
func validateWatchKillOnlyIf(prefix string, then map[string]any, add addFunc) {
	kill, _ := then[WatchThenKeyKill].(map[string]any)
	path := thenKillPath(prefix) + "." + process.StopPolicyKeyKillOnlyIf
	selector, warnings := process.ParseKillOnlyIf(kill[process.StopPolicyKeyKillOnlyIf], path)
	for _, warning := range warnings {
		add("%s", warning)
	}
	for _, exe := range selector.ExeAny {
		if !filepath.IsAbs(exe) {
			add(validationPathAbsoluteFormat, path+"."+process.StopPolicyKeyExeAny, exe)
		}
	}
}

// processWatchCheckKeys are a per-PID process watch's check keys: the selector,
// its conditions and the fields every watch check accepts. skip_when_idle and
// sla are listed because validateWatchSkipWhenIdle and validateWatchSLA already
// reject them with a reason.
var processWatchCheckKeys = set(slices.Concat([]string{checks.CheckKeyType, checks.CheckKeyName, checks.CheckKeyCmd,
	checks.CheckKeyUser, checks.CheckKeyCgroup, checks.CheckKeyFor, checks.CheckKeyGone, checks.CheckKeySummary, checks.CheckKeySeverity,
	checks.CheckKeyLevels, checks.CheckKeyBands, checks.CheckKeySLA, checks.CheckKeySkipWhenIdle},
	checks.ProcessWatchPredFields)...)

// metricBlockKeys are the keys one metric's block accepts, per watch type: its
// condition, its window and actions, and the check fields that may differ from
// the watch's own.
var metricBlockKeys = map[string]map[string]struct{}{
	checks.CheckTypeNet: withMetricBlockKeys(checks.CheckKeyExpect, checks.CheckKeyOn, checks.CheckKeyDelta, checks.CheckKeyCounters),
	checks.CheckTypeICMP: withMetricBlockKeys(checks.CheckKeyExpect, checks.CheckKeyOn, checks.CheckKeyThreshold, checks.CheckKeyChange,
		checks.CheckKeyCount, checks.CheckKeyInterface, checks.CheckKeyInterfaceMatch),
	checks.CheckTypeSwap: withMetricBlockKeys(slices.Concat(checks.SwapUsageFields, []string{checks.CheckKeyDelta})...),
}

func withMetricBlockKeys(condition ...string) map[string]struct{} {
	keys := withProbeKeys(set(condition...))
	maps.Copy(keys, set(rules.RuleFieldThen, rules.RuleFieldFor, rules.RuleFieldWithin, rules.RuleFieldClear,
		emission.Section, checks.CheckKeyBands, checks.CheckKeySLA, checks.CheckKeyUnit))
	return keys
}

var watchHookKeys = set(WatchHookKeyCommand, WatchHookKeyTimeout, WatchHookKeyExpectExit, WatchHookKeyExpectStdout, WatchHookKeyExpectStderr)

var watchExpandKeys = set(WatchExpandKeyBy)

var watchActionKeys = set(rules.RuleFieldAction, rules.RuleFieldMessage, rules.RuleFieldBlocks, rules.RuleFieldNotify)

var watchThenKeys = set(WatchThenKeyHook, WatchThenKeyRecoverHook, rules.RuleFieldNotify, WatchThenKeyNotifyInterval, WatchThenKeyNotifyOn, WatchThenKeyExpand, WatchThenKeyKill, WatchThenKeyKillQuery, WatchThenKeyMakeStep, WatchThenKeyRemount, WatchThenKeyDrainOutput)

var raidNotifyEvents = set(checks.RaidNotifyEvents...)
var lvmNotifyEvents = set(checks.LVMNotifyOnChange)
