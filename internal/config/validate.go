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
	"sermo/internal/mcpaccess"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
)

// Issue is a single validation finding, scoped to a document or "global".
type Issue struct {
	Scope string
	Msg   string
}

// globalScope is the Issue scope for findings in sermo.yml itself.
const globalScope = "global"

const (
	initBackendSummary    = backendSystemd + ", " + backendOpenRC
	userLookupModeSummary = process.UserLookupAuto + ", " +
		process.UserLookupNative + ", " +
		process.UserLookupGetent + ", " +
		process.UserLookupNumeric
	mountUmountKeySummary = process.StopPolicyKeyTermTimeout + ", " +
		process.StopPolicyKeyKillTimeout

	securityKeyAllowSIGKILLByDefault         = "allow_sigkill_by_default"
	securityKeyBlockRestartOnActiveLock      = "block_restart_on_active_lock"
	securityKeyRequireKillSelector           = "require_kill_selector"
	securityKeyRequirePreflightBeforeRestart = "require_preflight_before_restart"

	validationAnalyzeMappingFormat    = "%s.analyze must be a mapping"
	validationBooleanFormat           = "%s must be a boolean"
	validationBooleanLiteralFormat    = "%s must be true or false"
	validationListIndexFormat         = "%s[%d]"
	validationMappingFormat           = "%s must be a mapping"
	validationNonEmptyPathListFormat  = "%s must be a non-empty path string or list"
	validationNotOneOfFormat          = "%s %q is not one of %s"
	validationNotSupportedFormat      = "%s is not supported"
	validationPathAbsoluteFormat      = "%s path %q must be absolute"
	validationPathListFormat          = "%s must be a path string or list of path strings"
	validationPidfilesMappingMsg      = "pidfiles must be a mapping of process role to path string or candidate list"
	validationPositiveDurationFormat  = "%s %q must be a valid positive duration"
	validationRequiredFormat          = "%s is required"
	validationStringListFormat        = "%s must be a string or list of strings"
	validationTCPPortRangeFormat      = "%s must be an integer in %s"
	validationValueNotSupportedFormat = "%s %q is not supported"
)

// rejectedSecurityToggles are keys under `security:` that try to disable hard
// safety invariants and must never be honored.
var rejectedSecurityToggles = []string{
	securityKeyRequirePreflightBeforeRestart,
	securityKeyBlockRestartOnActiveLock,
	securityKeyAllowSIGKILLByDefault,
	securityKeyRequireKillSelector,
}

var validGlobalPathKeys = set(
	pathKeyApps,
	pathKeyNotifiers,
	pathKeyServices,
	pathKeyTemplates,
	pathKeyWatches,
)

// validDefaultsKeys is derived from perServiceDefaults rather than repeated:
// every inheritable key must appear in both, and the two failure modes are
// asymmetric. Missing here, a documented key is rejected outright — loud.
// Missing from perServiceDefaults, it validates cleanly and merges nothing —
// silent, and it has shipped that way before. Deriving removes the class.
//
// `variables` is the one defaults-only key: validateDefaultsVariables handles
// it, and it is never merged into a service.
var validDefaultsKeys = set(append(slices.Clone(perServiceDefaults), sectionVariables)...)

// validGlobalKeys are the top-level sections of sermo.yml. Everything else is
// rejected so a misspelled section (`securty:`) cannot silently drop the
// settings it was meant to carry.
var validGlobalKeys = set(
	keyRuntimeEnvironment,
	SectionEngine,
	sectionPaths,
	sectionDefaults,
	emission.Section,
	SectionWeb,
	SectionMCP,
	pathKeyNotifiers,
	sectionNotify,
	SectionEventNotify,
	sectionSecurity,
	SectionTelegramBot,
	sectionWatches,
)

// globalMappingSections are the global sections whose value must be a mapping.
// emission and event_notify report their own shape errors.
var globalMappingSections = []string{
	SectionEngine, sectionPaths, sectionDefaults, SectionWeb, pathKeyNotifiers,
	sectionSecurity, SectionTelegramBot, sectionWatches,
}

// validServiceDocumentKeys are the top-level keys of a configured or catalog
// service document. A typo such as `dryrun: true` would otherwise leave the
// service performing real remediation. perServiceDefaults are included because
// a service may set every key the global defaults can give it. `emission` and
// `enable_if` are listed only because validateResolved and walkEnableIf reject
// them with a more specific hint.
var validServiceDocumentKeys = set(append(slices.Clone(perServiceDefaults),
	keyKind, keyName, ServiceKeyUses, keyClone, keyAliases,
	keyDisplayName, keyDescription, keyCategory, keyType,
	keyVersions, keyInterval, keyMonitor, keyEnabled,
	sectionVariables, VariableKeyPort, keyApps,
	ServiceKeyService, ServiceKeyAlsoService, ServiceKeyAlsoApply, ServiceKeyOperationGroup,
	ServiceKeyConfigFiles,
	process.ServiceKeyPidfile, process.ServiceKeyPidfiles, artifactSocket, artifactLockfile, keyAnalyze,
	process.SectionProcesses, sectionChecks, sectionPreflight, rules.SectionRules, sectionWatches,
	sectionCommands, sectionButtons, sectionControl, sectionReload,
	ServiceMonitorKeyVersion, ServiceMonitorKeyConfig,
	emission.Section, keyEnableIf,
)...)

// validHostWatchKeys are the top-level keys of a host watch entry (kind and
// name are consumed by the loader). A boolean `delete` is consumed by the
// `.local` loader; validateHostWatchFlags reports any that remains.
var validHostWatchKeys = set(
	WatchKeyCheck, WatchKeyThen, sectionMetrics,
	rules.RuleFieldFor, rules.RuleFieldWithin, rules.RuleFieldClear,
	keyInterval, keyDryRun, keyMonitor, keyEnabled, keyDelete, keyEnableIf,
	emission.Section, sectionPolicy, WatchKeySeverity,
	keyDisplayName, keyDescription, keyCategory,
	WatchKeyRAIDControl, WatchKeyReplicationControl, WatchKeyExpandControl, keyMount,
)

// validServiceWatchKeys are the keys of a service watch entry: a host watch's,
// plus the check-entry fields promotion copies onto the generated check.
var validServiceWatchKeys = set(append(slices.Collect(maps.Keys(validHostWatchKeys)), serviceWatchCheckEntryFields[:]...)...)

// validRuleKeys are the keys of a rules.<name> entry. A misspelt window key
// would otherwise drop the window and let a remediation act on the first
// failing cycle.
var validRuleKeys = set(
	rules.RuleFieldType, rules.RuleFieldIf, rules.RuleFieldThen,
	rules.RuleFieldFor, rules.RuleFieldWithin, rules.RuleFieldClear,
	rules.RuleFieldBlocks, rules.RuleFieldNotify, rules.RuleFieldSeverity,
	rules.RuleFieldDryRun, emission.Section, keyEnabled, keyDelete,
)

var validEngineKeys = set(
	keyInterval,
	EngineKeyAccess,
	EngineKeyArtifactInterval,
	EngineKeyBackend,
	EngineKeyDefaultTimeout,
	EngineKeyDiagnostics,
	EngineKeyDiagnosticsInterval,
	EngineKeyEvents,
	EngineKeyMaxParallelChecks,
	EngineKeyOperationTimeout,
	EngineKeyReapOwnStrays,
	EngineKeyRestartOverdueAfter,
	EngineKeyRetention1m,
	EngineKeyRetention5m,
	EngineKeyRetention1h,
	EngineKeyRetention6h,
	EngineKeyRetention1d,
	EngineKeyRetentionEvents,
	EngineKeyRollupInterval,
	EngineKeyRuntime,
	EngineKeyServiceRestartNotice,
	EngineKeyStartupDelay,
	EngineKeyState,
	EngineKeyStateCacheSize,
	EngineKeyUserLookup,
	EngineKeyUserLookupTimeout,
)

// Validate returns all schema and safety issues for a loaded config. An empty
// slice means the current validators accept the configuration.
func Validate(cfg *Config) []Issue {
	issues := make([]Issue, 0, len(cfg.validationIssues))
	issues = append(issues, validateGlobal(cfg)...)
	issues = append(issues, cfg.validationIssues...)
	issues = append(issues, validateDocuments(cfg)...)
	issues = append(issues, validateServices(cfg)...)
	return issues
}

func validateGlobal(cfg *Config) []Issue {
	var issues []Issue
	raw := cfg.Global.Raw
	add := func(format string, args ...any) {
		issues = append(issues, Issue{Scope: globalScope, Msg: fmt.Sprintf(format, args...)})
	}

	for key := range unknownBlockKeys(raw, validGlobalKeys) {
		add(validationNotSupportedFormat, key)
	}
	// Every reader of these sections skips a value in another shape, so a
	// watches list or a scalar engine would otherwise be ignored without a word.
	// An empty section (a bare `watches:`) stays valid.
	for _, section := range globalMappingSections {
		if v := raw[section]; v != nil {
			if _, ok := v.(map[string]any); !ok {
				add(validationMappingFormat, section)
			}
		}
	}
	validateRuntimeEnvironment(cfg.Global, add)
	// Host watches evaluate enable_if after expansion, so a gate file may use
	// ${var}; validateGlobalDefaults checks their gates on the expanded watches.
	unwatched := maps.Clone(raw)
	delete(unwatched, sectionWatches)
	validateEnableIfTree(unwatched, add)
	validateGlobalEngine(cfg, raw, add)
	validateGlobalPaths(cfg, raw, add)
	validateGlobalSecurity(raw, add)
	validateGlobalWebAndEmission(raw, add)
	validateGlobalMCP(raw, add)
	validateTelegramBot(raw, add)
	validateGlobalDefaults(cfg, raw, add)

	return issues
}

func validateGlobalEngine(cfg *Config, raw map[string]any, add addFunc) {
	engine, ok := raw[SectionEngine].(map[string]any)
	if !ok {
		return
	}
	for key := range unknownBlockKeys(engine, validEngineKeys) {
		add(validationNotSupportedFormat, engineFieldPath(key))
	}
	validateEngineDirectories(engine, add)
	backend := cfgval.String(engine[EngineKeyBackend])
	if _, err := servicemgr.ParseBackend(backend); err != nil {
		add(validationNotOneOfFormat, enginePathBackend, backend, servicemgr.BackendInitSummary)
	}
	for _, field := range []string{
		keyInterval, EngineKeyArtifactInterval, EngineKeyDefaultTimeout, EngineKeyOperationTimeout,
		EngineKeyRetention1m, EngineKeyRetention5m, EngineKeyRetention1h,
		EngineKeyRetention6h, EngineKeyRetention1d, EngineKeyRetentionEvents,
		EngineKeyRollupInterval, EngineKeyRestartOverdueAfter,
	} {
		validatePositiveDurationField(engine, field, engineFieldPath(field), add)
	}
	if v, present := engine[EngineKeyStartupDelay]; present && !isNonNegativeDuration(cfgval.String(v)) {
		add("%s %q must be a valid non-negative duration (0 disables the wait)", enginePathStartupDelay, cfgval.String(v))
	}
	if v, present := engine[EngineKeyReapOwnStrays]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanLiteralFormat, engineFieldPath(EngineKeyReapOwnStrays))
		}
	}
	if mode := cfgval.String(engine[EngineKeyUserLookup]); !process.ValidUserLookupMode(mode) {
		add(validationNotOneOfFormat, enginePathUserLookup, mode, userLookupModeSummary)
	}
	validatePositiveDurationField(engine, EngineKeyUserLookupTimeout, enginePathUserLookupTimeout, add)
	validatePositiveIntField(engine, EngineKeyMaxParallelChecks, enginePathMaxParallelChecks, add)
	if v, present := engine[EngineKeyStateCacheSize]; present {
		if _, ok := cfgval.PositiveByteSize(v); !ok {
			add("%s must be a positive size with a K/M/G suffix (e.g. 64M)", enginePathStateCacheSize)
		}
	}
	for _, key := range []string{EngineKeyAccess, EngineKeyEvents, EngineKeyDiagnostics} {
		if v, present := engine[key]; present {
			field := engineFieldPath(key)
			path := cfgval.AsString(v)
			if path == "" {
				add("%s must be a non-empty absolute path when set", field)
			} else if !filepath.IsAbs(path) {
				add("%s %q must be an absolute path", field, path)
			}
		}
	}
	if v, present := engine[EngineKeyDiagnosticsInterval]; present {
		if cfgval.String(engine[EngineKeyDiagnostics]) == "" {
			add("%s is set but %s is not configured", enginePathDiagnosticsInterval, enginePathDiagnostics)
		} else if !isPositiveDuration(cfgval.String(v)) {
			add(validationPositiveDurationFormat, enginePathDiagnosticsInterval, cfgval.String(v))
		}
	}
	validateServiceRestartNotice(engine, notifierNames(cfg.Notifiers()), add)
}

func validateServiceRestartNotice(engine map[string]any, notifiers map[string]struct{}, add addFunc) {
	raw, present := engine[EngineKeyServiceRestartNotice]
	if !present {
		return
	}
	notice, ok := raw.(map[string]any)
	if !ok {
		add(validationMappingFormat, engineFieldPath(EngineKeyServiceRestartNotice))
		return
	}
	prefix := engineFieldPath(EngineKeyServiceRestartNotice)
	for key := range unknownBlockKeys(notice, serviceRestartNoticeKeys) {
		add(validationNotSupportedFormat, prefix+"."+key)
	}
	if _, configured := notice[ServiceRestartNoticeKeyUptimeBelow]; !configured {
		add(validationRequiredFormat, prefix+"."+ServiceRestartNoticeKeyUptimeBelow)
	} else {
		validatePositiveDurationField(notice, ServiceRestartNoticeKeyUptimeBelow, prefix+"."+ServiceRestartNoticeKeyUptimeBelow, add)
	}
	if notifyRaw, configured := notice[ServiceRestartNoticeKeyNotify]; !configured {
		add(validationRequiredFormat, prefix+"."+ServiceRestartNoticeKeyNotify)
	} else {
		validateNotifySelection(prefix+"."+ServiceRestartNoticeKeyNotify, notifyRaw, notifiers, add)
	}
	if message, configured := notice[ServiceRestartNoticeKeyMessage]; !configured || strings.TrimSpace(cfgval.AsString(message)) == "" {
		add(validationRequiredFormat, prefix+"."+ServiceRestartNoticeKeyMessage)
	}
	if subject, configured := notice[ServiceRestartNoticeKeySubject]; configured && strings.TrimSpace(cfgval.AsString(subject)) == "" {
		add("%s must be a non-empty string when set", prefix+"."+ServiceRestartNoticeKeySubject)
	}
}

// validatePositiveIntField reports path when fields[key] is present but is not
// a positive integer.
func validatePositiveIntField(fields map[string]any, key, path string, add addFunc) {
	if v, present := fields[key]; present {
		if n, ok := cfgval.Int(v); !ok || n <= 0 {
			add("%s must be a positive integer", path)
		}
	}
}

// validatePositiveDurationField reports path when fields[key] is present but is
// not a positive duration.
func validatePositiveDurationField(fields map[string]any, key, path string, add addFunc) {
	if v, present := fields[key]; present && !isPositiveDuration(cfgval.String(v)) {
		add(validationPositiveDurationFormat, path, cfgval.String(v))
	}
}

func validateEngineDirectories(engine map[string]any, add addFunc) {
	for _, key := range []string{EngineKeyRuntime, EngineKeyState} {
		value, present := engine[key]
		if !present {
			continue
		}
		path, ok := value.(string)
		if !ok || path == "" || !filepath.IsAbs(path) {
			add("%s must be an absolute directory", engineFieldPath(key))
		}
	}
}

func validateGlobalPaths(cfg *Config, raw map[string]any, add addFunc) {
	paths, ok := raw[sectionPaths].(map[string]any)
	if !ok {
		return
	}
	for _, key := range slices.Sorted(maps.Keys(paths)) {
		if key == pathKeyLocks {
			add("%s is not supported; runtime locks derive from %s", pathsPathLocks, enginePathRuntime)
			continue
		}
		if _, known := validGlobalPathKeys[key]; !known {
			add(validationNotSupportedFormat, pathsFieldPath(key))
		}
	}
	if templates := cfgval.String(paths[pathKeyTemplates]); templates != "" && !filepath.IsAbs(templates) {
		add("%s %q must be an absolute directory", pathsFieldPath(pathKeyTemplates), templates)
	}
	for name, specs := range map[string][]PathSpec{
		pathKeyApps: cfg.Global.AppPaths, pathKeyNotifiers: cfg.Global.NotifierPaths,
		pathKeyServices: cfg.Global.ServicePaths, pathKeyWatches: cfg.Global.WatchPaths,
	} {
		for _, spec := range specs {
			dir := spec.Path
			if dir == "" {
				continue
			}
			if !filepath.IsAbs(dir) {
				add("%s entry %q must be an absolute directory", pathsFieldPath(name), dir)
			}
			// A `<dir>.local` sibling is discovered from the layout of the
			// directory it adjusts. Listing one here would load it twice, the
			// second time as a base directory whose duplicate names are fatal.
			if isLocalOverrideDir(dir) {
				add("%s entry %q is a per-host override directory; it is loaded from its base directory and must not be listed", pathsFieldPath(name), dir)
			}
		}
	}
}

func validateGlobalSecurity(raw map[string]any, add addFunc) {
	security, ok := raw[sectionSecurity].(map[string]any)
	if !ok {
		return
	}
	for _, key := range rejectedSecurityToggles {
		if _, present := security[key]; present {
			add("%s is a hard safety invariant and cannot be configured", securityFieldPath(key))
		}
	}
}

// validateGlobalMCP checks the mcp block through its owner, mcpaccess.
func validateGlobalMCP(raw map[string]any, add addFunc) {
	if block, present := raw[SectionMCP]; present {
		for _, issue := range mcpaccess.Check(SectionMCP, block) {
			add("%s", issue)
		}
	}
}

func validateGlobalWebAndEmission(raw map[string]any, add addFunc) {
	if webCfg, ok := raw[SectionWeb].(map[string]any); ok {
		validateWeb(webCfg, add)
	}
	validateEmission(raw, emission.Section, add)
}

func validateGlobalDefaults(cfg *Config, raw map[string]any, add addFunc) {
	notifiers := cfg.Notifiers()
	validateNotifiers(notifiers, cfg.Global.TemplateDir(), add)
	if _, present := raw[sectionNotify]; present {
		validateNotifySelection(sectionNotify, raw[sectionNotify], notifierNames(notifiers), add)
	}
	if _, present := raw[SectionEventNotify]; present {
		validateEventNotify(raw[SectionEventNotify], notifierNames(notifiers), add)
	}
	defaults := cfg.Global.Defaults()
	cooldown, present := policyCooldown(defaults)
	switch {
	case !present:
		add("%s is required and must be a positive duration", defaultsPathPolicyCooldown)
	case !isPositiveDuration(cooldown):
		add(validationPositiveDurationFormat, defaultsPathPolicyCooldown, cooldown)
	}
	validateDefaultsKeys(defaults, add)
	clearWindow, hasClearWindow := defaults[sectionClearWindow]
	validateWindowBlock(defaultsFieldPath(sectionClearWindow), sectionClearWindow, clearWindow, hasClearWindow, add)
	validateDefaultsVariables(defaults, add)
	validateDefaultsGateBlock(defaults, keyRestartOnChange, add, keyRestartConfig, keyRestartVersion)
	// reload_on_change carries only the config permission gate: paths are
	// service data, not host policy.
	validateDefaultsGateBlock(defaults, keyReloadOnChange, add, keyRestartConfig)
	for _, key := range []string{keyDryRun, keyAllowDependencies} {
		if v, present := defaults[key]; present {
			if _, ok := v.(bool); !ok {
				add(validationBooleanFormat, defaultsFieldPath(key))
			}
		}
	}
	for _, e := range validateVariableValues(cfg.globalVars()) {
		add("%s: %s", defaultsPathVariables, e)
	}
	// Unpruned: a watch gated off on this host is still validated, like the
	// unpruned service variant in validateServices.
	watches, watchErrs, _ := cfg.resolveWatches(false)
	for _, e := range watchErrs {
		add("watches: %s", e)
	}
	walkEnableIf(watches, []string{sectionWatches}, add)
	if len(watches) > 0 {
		validateWatches(watches, filepath.Join(cfg.Global.RuntimeDir(), pathKeyLocks), notifierNames(notifiers), NotifyDefault(raw), add)
	}
}

func validateDefaultsKeys(defaults map[string]any, add addFunc) {
	for key := range unknownBlockKeys(defaults, validDefaultsKeys) {
		add(validationNotSupportedFormat, defaultsFieldPath(key))
	}
}

// validateDefaultsGateBlock checks a global `defaults:` block that carries only
// permission gates: it must be a mapping, may name nothing but the gates, and
// each gate must be a boolean literal. The per-service data those blocks also
// accept (paths, apps, libraries, messages) is deliberately rejected here — a
// host decides whether a trigger fires, the catalog decides what fires it.
func validateDefaultsGateBlock(defaults map[string]any, block string, add addFunc, gates ...string) {
	raw, present := defaults[block]
	if !present {
		return
	}
	body, ok := raw.(map[string]any)
	if !ok {
		add(validationMappingFormat, defaultsFieldPath(block))
		return
	}
	prefix := defaultsFieldPath(block)
	for key := range unknownBlockKeys(body, set(gates...)) {
		add(validationNotSupportedFormat, prefix+"."+key)
	}
	validateGateFlags(prefix, body, add, gates...)
}

// registryLabel turns a document's registry namespace (registryKey) into the
// human term used in validation messages.
func registryLabel(key string) string {
	if key == catalogServiceKey {
		return "catalog service"
	}
	return key // "app", "lib", "patterns", "service"
}

func validateDocuments(cfg *Config) []Issue {
	var issues []Issue
	// Duplicate names are detected per registry namespace, so a catalog service
	// and an app may share a name (e.g. the `apache` catalog service and the
	// `apache` app that owns its binary), and a catalog service template and a
	// configured service may both be named `apache` without colliding.
	registryKeys := []string{
		catalogServiceKey, kindApp, kindLibrary, kindPatterns, kindService,
	}
	counts := map[string]map[string]int{}
	aliasOwners := map[string]map[string]string{}
	for _, key := range registryKeys {
		counts[key] = map[string]int{}
	}

	for _, doc := range cfg.docs {
		docIssues, countName := validateDocument(cfg, doc)
		issues = append(issues, docIssues...)
		if countName {
			counts[doc.registryKey()][doc.Name]++
		}
	}

	for _, doc := range cfg.docs {
		issues = append(issues, validateDocumentAliases(doc, counts, aliasOwners)...)
	}

	for _, key := range registryKeys {
		label := registryLabel(key)
		for _, name := range slices.Sorted(maps.Keys(counts[key])) {
			if counts[key][name] > 1 {
				issues = append(issues, Issue{Scope: label + " " + name, Msg: "duplicate " + label + " name"})
			}
		}
	}
	issues = append(issues, validateMaterializedNameCollisions(cfg)...)
	return issues
}

func validateDocument(cfg *Config, doc *Document) ([]Issue, bool) {
	scope := documentScope(doc)
	issues := validateDocumentMetadata(doc, scope)
	addDoc := func(format string, args ...any) {
		issues = append(issues, Issue{Scope: scope, Msg: fmt.Sprintf(format, args...)})
	}
	if doc.Kind == kindService {
		for key := range unknownBlockKeys(doc.Body, validServiceDocumentKeys) {
			addDoc(validationNotSupportedFormat, key)
		}
	}
	// mergedService folds a catalog service's body without following its own
	// `uses`; only templates inherit a base (templateBody), one level deep.
	if _, has := doc.Body[ServiceKeyUses]; has && doc.Category == CategoryService && !hasTemplateToken(doc.Name) {
		addDoc("%s is only supported on catalog service templates; nothing would inherit this base", ServiceKeyUses)
	}
	validateEnableIfTree(doc.Body, addDoc)
	validateFromFileVariables(doc.Body[sectionVariables], addDoc)
	issues = append(issues, validateBinaryVariables(doc, scope)...)
	issues = append(issues, validateVersionFrom(cfg, doc, scope)...)
	validateVersions(doc.Body, addDoc)
	issues = append(issues, validateAppLinks(cfg, doc, scope)...)
	issues = append(issues, validateVersionMatch(doc, scope)...)
	issues = append(issues, validateDocumentInterval(doc, scope)...)
	if doc.Name == "" {
		return append(issues, Issue{Scope: scope, Msg: "document has no name"}), false
	}
	if msg := DocumentNameIssue(doc.Name); msg != "" {
		issues = append(issues, Issue{Scope: scope, Msg: msg})
	}
	return issues, true
}

func validateDocumentMetadata(doc *Document, scope string) []Issue {
	var issues []Issue
	// Each key doubles as its own operator-facing field name in the message.
	for _, key := range []string{keyDescription, keyDisplayName, keyCategory} {
		if value, present := doc.Body[key]; present {
			if _, ok := value.(string); !ok {
				issues = append(issues, Issue{Scope: scope, Msg: key + " must be a string"})
			}
		}
	}
	return issues
}

func validateDocumentInterval(doc *Document, scope string) []Issue {
	if doc.Kind != kindApp && doc.Kind != kindLibrary {
		return nil
	}
	if value, present := doc.Body[keyInterval]; present && !isPositiveDuration(cfgval.String(value)) {
		return []Issue{{Scope: scope, Msg: fmt.Sprintf(validationPositiveDurationFormat, keyInterval, cfgval.String(value))}}
	}
	return nil
}

func validateDocumentAliases(doc *Document, counts map[string]map[string]int, aliasOwners map[string]map[string]string) []Issue {
	kindCounts, knownKind := counts[doc.registryKey()]
	if !knownKind || doc.Name == "" {
		return nil
	}
	scope := documentScope(doc)
	raw, present := doc.Body[keyAliases]
	if !present {
		return nil
	}
	aliases, err := cfgval.StrictStringArray(raw)
	if err != nil {
		return []Issue{{Scope: scope, Msg: "aliases must be a list of simple names"}}
	}
	// Each registry's alias owners are created on its first aliased document.
	owners := aliasOwners[doc.registryKey()]
	if owners == nil {
		owners = map[string]string{}
		aliasOwners[doc.registryKey()] = owners
	}
	var issues []Issue
	seen := map[string]bool{}
	for _, alias := range aliases {
		if issue := validateDocumentAlias(alias, doc, kindCounts, owners, seen, scope); issue != nil {
			issues = append(issues, *issue)
			// A syntactically valid alias still belongs to this document's input
			// set even when it collides with another document. Record it so a
			// later repetition reports the local duplicate instead of repeating
			// the external collision.
			if validDocumentName(alias) {
				seen[alias] = true
			}
			continue
		}
		seen[alias] = true
		owners[alias] = doc.Name
	}
	return issues
}

func validateDocumentAlias(alias string, doc *Document, kindCounts map[string]int, aliasOwners map[string]string, seen map[string]bool, scope string) *Issue {
	var message string
	switch {
	case alias == "":
		message = "aliases must not contain empty names"
	case !validDocumentName(alias):
		message = fmt.Sprintf("alias %q must be a simple name without path separators", alias)
	case alias == doc.Name:
		message = fmt.Sprintf("alias %q duplicates the document name", alias)
	case kindCounts[alias] > 0:
		message = fmt.Sprintf("alias %q conflicts with a %s name", alias, registryLabel(doc.registryKey()))
	case seen[alias]:
		message = fmt.Sprintf("duplicate alias %q", alias)
	case aliasOwners[alias] != "" && aliasOwners[alias] != doc.Name:
		message = fmt.Sprintf("alias %q is already used by %s %q", alias, registryLabel(doc.registryKey()), aliasOwners[alias])
	}
	if message == "" {
		return nil
	}
	return &Issue{Scope: scope, Msg: message}
}

func validateMaterializedNameCollisions(cfg *Config) []Issue {
	issues := make([]Issue, 0, len(cfg.materializedNameCollisions))
	for _, collision := range cfg.materializedNameCollisions {
		scope := collision.Kind + " " + collision.Name
		msg := fmt.Sprintf("materialized %s name %q from template %q conflicts with existing %s name", collision.Kind, collision.Name, collision.TemplateName, collision.Kind)
		if collision.ExistingPath != "" {
			msg += " at " + collision.ExistingPath
		}
		if collision.TemplatePath != "" {
			msg += "; template path " + collision.TemplatePath
		}
		msg += "; remove one definition or adjust the template discovery"
		issues = append(issues, Issue{Scope: scope, Msg: msg})
	}
	return issues
}

func validateVersionMatch(doc *Document, scope string) []Issue {
	raw, present := doc.Body[checks.CheckKeyVersionMatch]
	if !present {
		return nil
	}
	var issues []Issue
	if doc.Kind != kindApp {
		issues = append(issues, Issue{Scope: scope, Msg: "version_match is only supported on app catalog documents"})
	}
	if _, warn := checks.ParseVersionMatcher(raw); warn != "" {
		issues = append(issues, Issue{Scope: scope, Msg: "version_match " + warn})
	}
	if doc.Kind == kindApp && checks.ReservedCommandEntry(doc.Body, ServiceMonitorKeyVersion) == nil {
		issues = append(issues, Issue{Scope: scope, Msg: "version_match requires a version command"})
	}
	return issues
}

func validateVersionFrom(cfg *Config, doc *Document, scope string) []Issue {
	raw, present := doc.Body[keyVersionFrom]
	if !present {
		return nil
	}
	var issues []Issue
	if doc.Kind != kindApp {
		issues = append(issues, Issue{Scope: scope, Msg: "version_from is only supported on app catalog documents"})
	}
	source, ok := raw.(string)
	if !ok || source == "" {
		return append(issues, Issue{Scope: scope, Msg: "version_from must be a non-empty app name"})
	}
	if !validDocumentName(source) {
		return append(issues, Issue{Scope: scope, Msg: fmt.Sprintf("version_from %q must be a simple name without path separators", source)})
	}
	if doc.Kind != kindApp {
		return issues
	}
	provider, ok := cfg.Apps[source]
	if !ok {
		return append(issues, Issue{Scope: scope, Msg: fmt.Sprintf("version_from references unknown app %q", source)})
	}
	if provider.Name == doc.Name {
		return append(issues, Issue{Scope: scope, Msg: "version_from must not reference itself"})
	}
	if cycle := versionFromCycle(cfg, doc.Name); len(cycle) > 0 {
		issues = append(issues, Issue{Scope: scope, Msg: "version_from cycle detected: " + strings.Join(cycle, " -> ")})
	}
	return issues
}

func versionFromCycle(cfg *Config, start string) []string {
	seen := map[string]int{}
	chain := []string{}
	for name := start; ; {
		if idx, ok := seen[name]; ok {
			return append(chain[idx:], name)
		}
		seen[name] = len(chain)
		chain = append(chain, name)
		doc := cfg.Apps[name]
		if doc == nil {
			return nil
		}
		source := cfgval.String(doc.Body[keyVersionFrom])
		if source == "" {
			return nil
		}
		provider := cfg.Apps[source]
		if provider == nil {
			return nil
		}
		name = provider.Name
	}
}

func validateVersions(body map[string]any, add addFunc) {
	versions := validateMappingSection(body, keyVersions, add)
	if versions == nil {
		return
	}
	allowed := set(keyVersionsFrom, keyVersionsCurrentFrom, keyVersionsRequire, keyVersionsSuffix, keyVersionsUnversioned)
	rejectUnknownKeys(keyVersions, versions, allowed, add)
	if raw, present := versions[keyVersionsFrom]; present {
		validateVersionsFromValue(raw, add)
	}
	if raw, present := versions[keyVersionsCurrentFrom]; present {
		validateVersionItems(versionsPathCurrentFrom, raw, add, validateVersionPath)
	}
	if raw, present := versions[keyVersionsRequire]; present {
		if list, ok := raw.([]any); ok && len(list) == 0 {
			add("%s must contain at least one path", versionsPathRequire)
		}
		validateVersionItems(versionsPathRequire, raw, add, validateVersionPath)
	}
	if raw, present := versions[keyVersionsSuffix]; present {
		validateVersionItems(versionsPathSuffix, raw, add, validateVersionsSuffixValue)
	}
	if raw, present := versions[keyVersionsUnversioned]; present {
		switch v := raw.(type) {
		case bool:
		case map[string]any:
			validateGateFlags(versionsPathUnversioned, v, add, keyEnabled)
		default:
			add("%s must be a boolean or a mapping", versionsPathUnversioned)
		}
	}
}

// Discovery reads a scalar or one list level with cfgval.StringList. Recursing
// here would accept nested entries that the reader silently discards.
func validateVersionItems(path string, raw any, add addFunc, validate func(string, any, addFunc)) {
	if list, ok := raw.([]any); ok {
		for i, item := range list {
			itemPath := fmt.Sprintf(validationListIndexFormat, path, i)
			if _, ok := item.(string); !ok {
				add("%s must be a single string", itemPath)
				continue
			}
			validate(itemPath, item, add)
		}
		return
	}
	validate(path, raw, add)
}

// validateVersionsSuffixValue rejects a suffix glob that cannot leave a version
// behind. A bare wildcard would erase the whole captured value, so a suffix must
// begin with a literal character that separates it from the version.
func validateVersionsSuffixValue(path string, raw any, add addFunc) {
	v, ok := raw.(string)
	switch {
	case !ok:
		add("%s must be a suffix glob string or list of suffix glob strings", path)
	case v == "":
		add("%s must be a non-empty suffix glob", path)
	case v[0] == '*' || v[0] == '?':
		add("%s must start with a literal separator, not a wildcard: %q would consume the version itself", path, v)
	}
}

func policyCooldown(tree map[string]any) (string, bool) {
	policy, ok := tree[sectionPolicy].(map[string]any)
	if !ok {
		return "", false
	}
	v, present := policy[rules.PolicyKeyCooldown]
	if !present {
		return "", false
	}
	return cfgval.String(v), true
}

func validateVersionsFromValue(raw any, add addFunc) {
	switch v := raw.(type) {
	case string, []any:
		validateVersionItems(versionsPathFrom, raw, add, validateVersionPath)
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if key != backendSystemd && key != backendOpenRC {
				add("%s.%s is not supported; use systemd or openrc", versionsPathFrom, key)
				continue
			}
			validateVersionItems(versionsPathFrom+"."+key, v[key], add, validateVersionPath)
		}
	default:
		add("%s must be a path string, list of path strings, or map with systemd/openrc", versionsPathFrom)
	}
}

func validateVersionPath(path string, raw any, add addFunc) {
	if value, ok := raw.(string); !ok {
		add(validationPathListFormat, path)
	} else if value == "" {
		add("%s must be a non-empty path string", path)
	}
}

func validateAppLinks(cfg *Config, doc *Document, scope string) []Issue {
	var issues []Issue
	raw, present := doc.Body[keyApps]
	if !present {
		return issues
	}
	names, err := cfgval.StrictStringList(raw)
	if err != nil {
		return append(issues, Issue{Scope: scope, Msg: fmt.Sprintf(validationStringListFormat, keyApps)})
	}
	for _, name := range names {
		if strings.Contains(name, "${") {
			continue
		}
		if !validDocumentName(name) {
			issues = append(issues, Issue{Scope: scope, Msg: fmt.Sprintf("apps references invalid app name %q", name)})
			continue
		}
		if _, ok := cfg.Apps[name]; !ok {
			issues = append(issues, Issue{Scope: scope, Msg: fmt.Sprintf("apps references unknown app %q", name)})
		}
	}
	return issues
}

func validateBinaryVariables(doc *Document, scope string) []Issue {
	var issues []Issue
	vars, ok := doc.Body[sectionVariables].(map[string]any)
	if !ok {
		return issues
	}
	raw := vars[VariableKeyBinary]
	if raw == nil {
		return issues
	}
	candidates, err := cfgval.StrictStringList(raw)
	if err != nil || len(candidates) == 0 {
		issues = append(issues, Issue{Scope: scope, Msg: fmt.Sprintf(validationNonEmptyPathListFormat, variablePath(VariableKeyBinary))})
		return issues
	}
	for _, path := range candidates {
		if !filepath.IsAbs(path) {
			issues = append(issues, Issue{Scope: scope, Msg: fmt.Sprintf(validationPathAbsoluteFormat, variablePath(VariableKeyBinary), path)})
		}
	}
	return issues
}

// DocumentNameIssue says why a document cannot be called name, or "" when it can.
func DocumentNameIssue(name string) string {
	if !validDocumentName(name) {
		return fmt.Sprintf("document name %q must be a simple name without path separators", name)
	}
	// "<service>:<watch>" names a service's embedded watch, so a name holding
	// the separator would be paused and muted with an unrelated service.
	if strings.Contains(name, ":") {
		return fmt.Sprintf("document name %q must not contain ':'", name)
	}
	return ""
}

func validDocumentName(name string) bool {
	return name != "." && name != ".." && !strings.Contains(name, "/") && !strings.Contains(name, `\`)
}

func validateServices(cfg *Config) []Issue {
	var issues []Issue
	defined := notifierNames(cfg.Notifiers())
	defaultNotify := NotifyDefault(cfg.Global.Raw)
	inputs := cfg.newResolutionInputs()
	services := map[string]struct{}{}
	for _, n := range cfg.ServiceNames {
		services[n] = struct{}{}
	}
	seen := map[string]struct{}{}
	addIssue := func(issue Issue) {
		key := issue.Scope + "\x00" + issue.Msg
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		issues = append(issues, issue)
	}
	for _, name := range cfg.ServiceNames {
		if name == "" {
			continue
		}
		scope := cfg.serviceScope(name)
		gated := cfg.serviceDeclaresEnableIf(name)
		for _, pruneOptional := range []bool{false, true} {
			resolved, errs := cfg.resolveServiceWithInputs(name, pruneOptional, inputs)
			for _, e := range errs {
				addIssue(Issue{Scope: scope, Msg: e})
			}
			if resolved.Tree == nil {
				continue
			}
			for _, issue := range validateResolved(name, resolved.Tree, cfg.Global.RuntimeDir(), defined, defaultNotify, services, inputs.backend) {
				addIssue(Issue{Scope: scope, Msg: issue.Msg})
			}
			if !gated {
				break
			}
		}
	}
	return issues
}

// serviceDeclaresEnableIf reports whether the merged, unexpanded service carries
// any enable_if gate, i.e. whether the pruned variant the daemon runs can
// differ from the unpruned one. The resolved tree cannot answer this: expansion
// folds service watches into generated checks and rules and drops their gate.
func (c *Config) serviceDeclaresEnableIf(name string) bool {
	canonical, ok := c.CanonicalServiceName(name)
	if !ok {
		return false
	}
	merged, err := c.mergedService(canonical, nil)
	return err == nil && containsEnableIf(merged)
}

func validateStorageMount(mount map[string]any, add addFunc) {
	for key := range unknownBlockKeys(mount, mountKeys) {
		add("mount key %q is not supported", key)
	}
	if v, present := mount[MountKeyRefcount]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanLiteralFormat, mountPathRefcount)
		}
	}

	umount, _ := mount[MountKeyUmount].(map[string]any)
	if _, present := mount[MountKeyUmount]; present && umount == nil {
		add(validationMappingFormat, mountPathUmount)
	}
	if umount != nil {
		for key := range unknownBlockKeys(umount, mountUmountKeys) {
			add("%s key %q is not one of %s", mountPathUmount, key, mountUmountKeySummary)
		}
		for _, field := range []string{process.StopPolicyKeyTermTimeout, process.StopPolicyKeyKillTimeout} {
			validatePositiveDurationField(umount, field, mountUmountFieldPath(field), add)
		}
	}

	for key := range unknownBlockKeys(SectionMap(mount, process.SectionStopPolicy), mountStopPolicyKeys) {
		add("%s key %q is not one of %s", mountPathStopPolicy, key, process.StopPolicyKeyKillOnlyIf)
	}
	validateStopPolicy(mount, func(format string, args ...any) {
		add("%s.%s", mountPath, fmt.Sprintf(format, args...))
	})
}

// effectiveBackend returns the init backend validation should assume:
// SERMO_BACKEND, then explicit engine.backend, otherwise host-detected init.
// Both go through the parser that validation and the daemon use, which ignores
// case and surrounding space.
func effectiveBackend(cfg *Config) string {
	for _, value := range []string{envOverride(EnvBackendOverride), cfgval.String(EngineSection(cfg)[EngineKeyBackend])} {
		if backend, err := servicemgr.ParseBackend(value); err == nil && backend != servicemgr.BackendAuto {
			return string(backend)
		}
	}
	return detectedInit
}

func validateResolved(name string, tree map[string]any, runtime string, notifiers map[string]struct{}, defaultNotify []string, services map[string]struct{}, backend string) []Issue {
	var issues []Issue
	add := func(format string, args ...any) {
		issues = append(issues, Issue{Scope: name, Msg: fmt.Sprintf(format, args...)})
	}

	validatePositiveDurationField(tree, keyInterval, keyInterval, add)

	if mode, present := tree[keyMonitor]; present {
		validateMonitorMode(keyMonitor, mode, add)
	}
	if v, present := tree[keyDryRun]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, keyDryRun)
		}
	}
	// A string `enabled: no` would read as enabled and keep the worker running.
	if v, present := tree[keyEnabled]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanLiteralFormat, keyEnabled)
		}
	}
	if _, present := tree[emission.Section]; present {
		add("%s is not supported on services; configure global emission or a rules.*.emission override", emission.Section)
	}

	cooldown, present := policyCooldown(tree)
	switch {
	case !present:
		add("%s is required and must be positive after resolution", policyPathCooldown)
	case !isPositiveDuration(cooldown):
		add(validationPositiveDurationFormat, policyPathCooldown, cooldown)
	}

	walkScalars(tree, func(path, key, value string) {
		if key != checks.CheckKeyPort {
			return
		}
		// A check entry's port is validated by its typed validator; this pass
		// covers a resolved port anywhere else in the tree.
		if section, _, _ := strings.Cut(path, "."); section == sectionChecks || section == sectionPreflight || section == rules.SectionRules {
			return
		}
		if n, ok := cfgval.Int(value); !ok || !cfgval.ValidTCPPort(n) {
			add("%s = %q must resolve to a port in %s", path, value, cfgval.TCPPortRange())
		}
	})

	locksDir := filepath.Join(runtime, pathKeyLocks)
	validateCheckSection(tree, sectionChecks, locksDir, add)
	validateCheckSection(tree, sectionPreflight, locksDir, add)
	validateProcesses(tree, add)
	validatePidfiles(tree, add)
	rejectUnknownKeys(process.SectionStopPolicy, SectionMap(tree, process.SectionStopPolicy), stopPolicyKeys, add)
	validateStopPolicy(tree, add)
	validateAllowDependencies(tree, add)
	if err := ValidateOperationGroup(tree); err != nil {
		add("%s", err)
	}
	validatePolicyExtras(tree, add)
	validateControl(tree, add)
	validateServiceField(tree, add)
	validateAlsoService(tree, add)
	validateCascade(name, tree, services, add)
	validateCommands(tree, add)
	validateButtons(tree, add)
	validateReload(tree, backend, add)
	validateRuleWindow(tree, add)
	validateClearWindowSection(tree, add)
	validateServiceMonitors(tree, notifiers, add)
	validateServiceWatches(tree, locksDir, notifiers, defaultNotify, add)
	validateRules(tree, notifiers, add)

	return issues
}

type addFunc func(format string, args ...any)

func documentScope(doc *Document) string {
	kind := doc.Kind
	if kind == "" {
		kind = "document"
	}
	scope := fmt.Sprintf("%s %s", kind, filepath.Base(doc.Path))
	if doc.Name != "" {
		scope = kind + " " + doc.Name
	}
	return scope + overrideNote(doc)
}

// serviceScope is the scope of a finding in a resolved service.
func (c *Config) serviceScope(name string) string {
	return name + overrideNote(c.Services[name])
}

// overrideNote names the file the operator actually edited: a finding in a merged
// document is as likely to come from the override as from the generated base.
func overrideNote(doc *Document) string {
	if doc == nil || doc.LocalOverride == "" {
		return ""
	}
	return " (override " + doc.LocalOverride + ")"
}

var mountKeys = set(MountKeyRefcount, MountKeyUmount, process.SectionStopPolicy)

var mountUmountKeys = set(process.StopPolicyKeyTermTimeout, process.StopPolicyKeyKillTimeout)

var mountStopPolicyKeys = set(process.StopPolicyKeyKillOnlyIf)

var serviceRestartNoticeKeys = set(
	ServiceRestartNoticeKeyUptimeBelow,
	ServiceRestartNoticeKeyNotify,
	ServiceRestartNoticeKeySubject,
	ServiceRestartNoticeKeyMessage,
)
