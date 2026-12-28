package config

import (
	"fmt"
	"iter"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/emission"
	"sermo/internal/mounts"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/severity"
	"sermo/internal/strutil"
)

const (
	unknownCatalogFormat = "unknown %s %q"
	unknownServiceFormat = "unknown service %q"
)

// Resolved is a fully flattened, variable-expanded service definition. Apps
// records the catalog apps linked by the top-level document; the public apps
// key remains consumed from Tree during resolution. PatternSets records the
// pattern sets its checks name in `analyze.use`, sorted and unique: resolution
// inlines their rules, so the names are gone from Tree.
type Resolved struct {
	Name        string
	Tree        map[string]any
	Apps        []string
	PatternSets []string
}

// resolutionInputs are invariant for one resolution pass. Keeping them local
// avoids a stale cache when a later operator request observes a changed
// from_file source, while avoiding repeated filesystem work as Validate walks
// every service and its linked apps.
type resolutionInputs struct {
	globalVars map[string]string
	backend    string
	appDocs    map[string]appResolution
}

type appResolution struct {
	resolved Resolved
	errs     []string
}

func (c *Config) newResolutionInputs() resolutionInputs {
	return resolutionInputs{
		globalVars: c.globalVars(),
		backend:    effectiveBackend(c),
		appDocs:    map[string]appResolution{},
	}
}

// Resolve flattens a single service: it applies the defaults -> uses/clone ->
// overrides precedence, then expands ${var} references once. The
// returned errors include undefined-variable and nested-variable problems; a
// nil error slice means a clean resolution.
func (c *Config) Resolve(name string) (Resolved, []string) {
	return c.resolveServiceWithInputs(name, true, c.newResolutionInputs())
}

// ServiceResolution pairs a resolved service with its resolution errors.
// Failed entries stay in the batch so callers can report each requested name.
type ServiceResolution struct {
	Resolved Resolved
	Errors   []string
}

// ResolveServices resolves names in the supplied order using inputs shared only
// within this call. Returned trees remain independent, and a later call observes
// changed environment and file variables instead of reusing an old cache.
func (c *Config) ResolveServices(names []string) []ServiceResolution {
	out := make([]ServiceResolution, len(names))
	if len(names) == 0 {
		return out
	}
	inputs := c.newResolutionInputs()
	for i, name := range names {
		out[i].Resolved, out[i].Errors = c.resolveServiceWithInputs(name, true, inputs)
	}
	return out
}

func (c *Config) resolveServiceWithInputs(name string, pruneOptional bool, inputs resolutionInputs) (Resolved, []string) {
	canonicalName, ok := c.CanonicalServiceName(name)
	if !ok {
		return Resolved{Name: name}, []string{fmt.Sprintf(unknownServiceFormat, name)}
	}
	merged, err := c.mergedService(canonicalName, nil)
	if err != nil {
		return Resolved{Name: name}, []string{err.Error()}
	}
	dropDisabledSelectors(merged)
	if pruneOptional {
		merged = pruneServiceEnableIf(merged, inputs.backend)
	}

	return c.resolveExpandedService(merged, canonicalName, inputs)
}

// pruneServiceEnableIf drops a merged service's gated-off entries. A `processes`
// section the gates emptied goes with them: what remains is a service with no
// selector on this host, whose identity comes from the init backend, and not the
// explicit `processes: {}` that declares it has no resident process.
func pruneServiceEnableIf(merged map[string]any, backend string) map[string]any {
	declared := len(SectionMap(merged, process.SectionProcesses))
	pruned := pruneEnableIfMap(merged, nil, backend)
	if declared > 0 && len(SectionMap(pruned, process.SectionProcesses)) == 0 {
		delete(pruned, process.SectionProcesses)
	}
	return pruned
}

// resolveExpandedService applies the one canonical resolution pipeline after a
// service tree has been merged. Keep post-expansion catalog sugar here so every
// resolved service has the same normalized shape.
func (c *Config) resolveExpandedService(merged map[string]any, name string, inputs resolutionInputs) (Resolved, []string) {
	if errs := serviceSectionErrors(merged); len(errs) > 0 {
		return Resolved{Name: name}, errs
	}
	errs := namedEntryFlagErrors(merged)
	prepareExpansionInputs(merged)
	vars, varErrs := c.expansionVariables(merged, name, inputs)
	errs = append(errs, varErrs...)
	expanded, expErrs := expandTree(merged, vars)
	errs = append(errs, expErrs...)
	apps := cfgval.StringList(expanded[keyApps])
	expanded[keyName] = name // labels the generated alerts; merging stripped it as a meta key
	errs = append(errs, c.expandRestartOnChange(expanded)...)
	errs = append(errs, c.resolveChangedLibraries(expanded)...)
	errs = append(errs, expandReloadOnChange(expanded)...)
	errs = append(errs, c.expandAppsChain(expanded, nil, inputs)...)
	errs = append(errs, expandConfigurationCheck(expanded)...)
	errs = append(errs, expandPidfileSugar(expanded)...)
	errs = append(errs, expandStaleBinary(expanded)...)
	errs = append(errs, expandPrivateTmp(expanded)...)
	errs = append(errs, expandStrays(expanded)...)
	errs = append(errs, expandProcessIdentity(expanded)...)
	errs = append(errs, expandFDs(expanded)...)
	patternSets := analyzePatternSets(expanded)
	errs = append(errs, c.expandServiceSugar(expanded)...)
	// After the linked apps and embedded watches: both can contribute the
	// binary, or a libraries check that names none.
	errs = append(errs, expandLibrariesBinary(expanded)...)
	resolveUpgradeActions(expanded)
	delete(expanded, keyName)
	return Resolved{Name: name, Tree: expanded, Apps: apps, PatternSets: patternSets}, errs
}

// expandPidfileSugar flattens `pidfile` (including its `{path, optional}`
// mapping) and `pidfiles` into selector paths plus their gated health checks.
// It must run before stale-binary, strays and fds: those derive the service's
// process identity from the flat selector, and would read the unflattened
// mapping as "no pidfile".
func expandPidfileSugar(expanded map[string]any) []string {
	errs := expandPidfile(expanded)
	return append(errs, expandPidfiles(expanded)...)
}

// expandServiceSugar runs the post-expansion desugar tail shared by
// resolveExpandedService and resolveDocBody: analyze, service artifacts and
// embedded watches. Both callers run expandPidfileSugar first.
func (c *Config) expandServiceSugar(expanded map[string]any) []string {
	errs := c.expandAnalyze(expanded)
	errs = append(errs, expandServiceArtifact(expanded, artifactSocket)...)
	errs = append(errs, expandServiceArtifact(expanded, artifactLockfile)...)
	errs = append(errs, expandServiceWatches(expanded)...)
	return errs
}

// ResolveStorage returns one resolved storage watch in the tree shape mount
// operations consume: top-level metadata/path/mount copied from a normal
// `check.type: storage` watch. It is an adapter for mount-facing code; storage
// watches are configured through paths.watches like every other host watch.
func (c *Config) ResolveStorage(name string) (Resolved, []string) {
	watches, errs := c.ResolveWatches()
	entry, ok := watches[name].(map[string]any)
	if !ok {
		return Resolved{Name: name}, append(errs, fmt.Sprintf("unknown storage watch %q", name))
	}
	check, _ := entry[WatchKeyCheck].(map[string]any)
	if cfgval.String(check[checks.CheckKeyType]) != checks.CheckTypeStorage {
		return Resolved{Name: name}, append(errs, fmt.Sprintf("watch %q is not a storage watch", name))
	}
	tree := storageTreeFromWatch(entry, check)
	return Resolved{Name: name, Tree: tree}, errs
}

// ResolveStorages returns every resolved storage watch in stable name order.
// The watch tree is resolved once so consumers that need the complete storage
// inventory do not repeatedly copy, default and expand the same configuration.
func (c *Config) ResolveStorages() ([]Resolved, []string) {
	if c == nil {
		return nil, nil
	}
	watches, errs := c.ResolveWatches()
	out := make([]Resolved, 0, len(watches))
	for _, name := range slices.Sorted(maps.Keys(watches)) {
		entry, _ := watches[name].(map[string]any)
		check, _ := entry[WatchKeyCheck].(map[string]any)
		if cfgval.String(check[checks.CheckKeyType]) != checks.CheckTypeStorage {
			continue
		}
		tree := storageTreeFromWatch(entry, check)
		out = append(out, Resolved{Name: name, Tree: tree})
	}
	return out, errs
}

// StorageNameByPath returns the configured storage watch name whose resolved path
// matches path, plus the errors of the watches that did not resolve. An empty
// name means no configured storage watch owns that path only when errs is
// empty: a watch that did not expand may be the owner.
func (c *Config) StorageNameByPath(path string) (name string, errs []string) {
	cleanPath := mounts.CleanPath(path)
	storages, errs := c.ResolveStorages()
	for _, resolved := range storages {
		if mounts.CleanPath(cfgval.String(resolved.Tree[keyPath])) == cleanPath {
			return resolved.Name, errs
		}
	}
	return "", errs
}

// StorageMounts returns the storage watches that expose mount operations, plus
// the errors of the watches that did not resolve.
func (c *Config) StorageMounts() ([]Resolved, []string) {
	storages, errs := c.ResolveStorages()
	out := make([]Resolved, 0, len(storages))
	for _, resolved := range storages {
		if _, ok := resolved.Tree[keyMount].(map[string]any); ok {
			out = append(out, resolved)
		}
	}
	return out, errs
}

// AvailabilityWatchNames returns configured host watches whose check asserts
// availability, so an availability series is a meaningful thing to keep for
// them. It is the watch counterpart of the configured service list.
func (c *Config) AvailabilityWatchNames() []string {
	if c == nil {
		return nil
	}
	watches, _ := c.ResolveWatches()
	out := make([]string, 0, len(watches))
	for _, name := range slices.Sorted(maps.Keys(watches)) {
		if watchRecordsAvailability(watches[name]) {
			out = append(out, name)
		}
	}
	return out
}

// watchRecordsAvailability reports whether a watch document keeps an
// availability series. A multi-metric watch (net/icmp) declares its metrics in a
// sibling `metrics:` map rather than on the check, and the daemon expands it
// into one watch per metric, so the document counts when *any* of its metrics is
// the availability one.
func watchRecordsAvailability(raw any) bool {
	entry, _ := raw.(map[string]any)
	check, _ := entry[WatchKeyCheck].(map[string]any)
	checkType := cfgval.String(check[checks.CheckKeyType])
	metrics, _ := entry[SectionMetrics].(map[string]any)
	return checks.ConfiguredRecordsAvailability(checkType, check, metrics)
}

func storageTreeFromWatch(entry, check map[string]any) map[string]any {
	path := cfgval.String(check[checks.CheckKeyPath])
	tree := map[string]any{keyPath: path}
	for _, key := range []string{keyDisplayName, keyDescription, keyCategory, keyDryRun, keyMonitor, keyInterval, keyMount, WatchKeySeverity} {
		if v, present := entry[key]; present {
			tree[key] = deepCopy(v)
		}
	}
	return tree
}

// Service-artifact kinds. Each top-level artifact declaration desugars into an
// auto-generated health check whose name and type are the kind string; the kind
// is also the tree key the declaration is read from (and, for socket/lockfile,
// removed at). A watches.<kind> entry collides with the generated check.
const (
	artifactPidfile  = checks.CheckTypePidfile
	artifactSocket   = checks.CheckTypeSocket
	artifactLockfile = checks.CheckTypeLockfile
)

const (
	keyReloadOnChange  = "reload_on_change"
	keyRestartOnChange = "restart_on_change"
	keyRestartConfig   = "config"
	keyRestartMessages = "messages"
	keyRestartVersion  = "version"
	keyLibraries       = checks.CheckTypeLibraries
	keyRestartApps     = keyRestartOnChange + "." + keyApps
	keyRestartPaths    = keyRestartOnChange + "." + keyPaths
	keyAnalyze         = checks.CheckKeyAnalyze
	keyAnalyzeSilence  = "silence"
	keyAnalyzeUse      = "use"
	keyRuleID          = checks.CheckKeyID
)

const reloadOnChangePathPaths = keyReloadOnChange + "." + keyPaths

// expandPidfile validates a top-level `pidfile: <path>` or candidate list and
// adds a gated `pidfile` health check. The top-level declaration remains in the
// resolved tree as the service's single pidfile source; process discovery and
// OpenRC signal reload derive their internal pidfile selector from it.
func expandPidfile(tree map[string]any) []string {
	raw, present := tree[process.ServiceKeyPidfile]
	if !present {
		return nil
	}
	decl, errs := parseServiceArtifactPaths(artifactPidfile, raw)
	if len(decl.paths) == 0 {
		return errs
	}
	errs = append(errs, validatePidfilePathsClean(artifactPidfile, decl.paths)...)
	pathValue := serviceArtifactPathValue(decl.paths)
	tree[process.ServiceKeyPidfile] = pathValue

	// Gated health check, unless the service already defines one.
	ensureServiceArtifactCheck(tree, artifactPidfile, artifactPidfile, pathValue, decl.optional)
	return errs
}

// expandPidfiles validates `pidfiles: {role: path-or-candidates}` and adds one
// gated pidfile health check per role. Unlike `pidfile: [...]`, whose list is a
// set of alternative paths for one process, `pidfiles` declares several process
// roles that must each have a live pidfile while the service is active.
func expandPidfiles(tree map[string]any) []string {
	raw, present := tree[process.ServiceKeyPidfiles]
	if !present {
		return nil
	}
	var errs []string
	if _, hasPidfile := tree[process.ServiceKeyPidfile]; hasPidfile {
		errs = append(errs, "pidfile and pidfiles are mutually exclusive")
	}
	pidfiles, ok := raw.(map[string]any)
	if !ok {
		return append(errs, validationPidfilesMappingMsg)
	}

	normalized := make(map[string]any, len(pidfiles))
	for _, role := range slices.Sorted(maps.Keys(pidfiles)) {
		path := pidfilesRolePath(role)
		if !validDocumentName(role) {
			errs = append(errs, path+" role must be a simple name without path separators")
			continue
		}
		paths, err := cfgval.StrictStringList(pidfiles[role])
		if err != nil || len(paths) == 0 {
			errs = append(errs, fmt.Sprintf(validationNonEmptyPathListFormat, path))
			continue
		}
		errs = append(errs, validateArtifactAbsolutePaths(path, paths)...)
		errs = append(errs, validatePidfilePathsClean(path, paths)...)
		pathValue := serviceArtifactPathValue(paths)
		normalized[role] = pathValue
		ensureServiceArtifactCheck(tree, artifactPidfile+"-"+role, artifactPidfile, pathValue, false)
	}
	tree[process.ServiceKeyPidfiles] = normalized
	return errs
}

// expandServiceArtifact desugars a top-level runtime-artifact declaration
// (`socket:` or `lockfile:`) into a gated health check. A service-created
// runtime artifact should not block start/restart preflight: it is checked
// while the service is active, like pidfiles. `lockfile:` is for
// service-owned runtime lock artifacts, not Sermo operation locks.
func expandServiceArtifact(tree map[string]any, artifact string) []string {
	raw, present := tree[artifact]
	if !present {
		return nil
	}
	delete(tree, artifact)

	decl, errs := parseServiceArtifactPaths(artifact, raw)
	if len(decl.paths) > 0 {
		ensureServiceArtifactCheck(tree, artifact, artifact, serviceArtifactPathValue(decl.paths), decl.optional)
	}
	return errs
}

var serviceArtifactKeys = set(keyPath, keyOptional)

type serviceArtifactPaths struct {
	paths    []string
	optional bool
}

func parseServiceArtifactPaths(kind string, raw any) (serviceArtifactPaths, []string) {
	pathRaw := raw
	optional := false
	var errs []string
	if m, ok := raw.(map[string]any); ok {
		for key := range unknownBlockKeys(m, serviceArtifactKeys) {
			errs = append(errs, fmt.Sprintf(validationNotSupportedFormat, kind+"."+key))
		}
		if m[keyOptional] != nil {
			errs = append(errs, validateGateFlags(kind, m, nil, keyOptional)...)
		}
		pathRaw = m[keyPath]
		optional = cfgval.Bool(m[keyOptional])
	}
	paths, err := cfgval.StrictStringList(pathRaw)
	if err != nil || len(paths) == 0 {
		return serviceArtifactPaths{}, append(errs, kind+" must be a non-empty path string, list or {path: ...} mapping")
	}
	return serviceArtifactPaths{paths: paths, optional: optional}, append(errs, validateArtifactAbsolutePaths(kind, paths)...)
}

func validateArtifactAbsolutePaths(kind string, paths []string) []string {
	var errs []string
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			errs = append(errs, fmt.Sprintf(validationPathAbsoluteFormat, kind, path))
		}
	}
	return errs
}

// validatePidfilePathsClean rejects an absolute pidfile path that is not clean.
// Discovery, reload and repair read it as written, and the kernel resolves ".."
// after a symlink, so a lexically cleaned form could name another file.
func validatePidfilePathsClean(kind string, paths []string) []string {
	var errs []string
	for _, path := range paths {
		if filepath.IsAbs(path) && filepath.Clean(path) != path {
			errs = append(errs, fmt.Sprintf("%s path %q must be clean (no \"..\", \".\", repeated or trailing \"/\")", kind, path))
		}
	}
	return errs
}

func ensureServiceArtifactCheck(tree map[string]any, name, checkType string, pathValue any, optional bool) {
	checksMap, isMap := tree[sectionChecks].(map[string]any)
	if _, present := tree[sectionChecks]; present && !isMap {
		// Leave malformed sections intact for validateCheckSection.
		return
	}
	if checksMap == nil {
		checksMap = map[string]any{}
	}
	if _, exists := checksMap[name]; !exists {
		entry := map[string]any{
			keyType: checkType,
			keyPath: pathValue,
		}
		if declaresServiceCheck(tree) {
			entry[keyRequires] = []any{ServiceKeyService}
		}
		if optional {
			entry[keyOptional] = true
		}
		checksMap[name] = entry
	}
	tree[sectionChecks] = checksMap
}

// declaresServiceCheck reports whether the `service` check the generated artifact
// checks gate on will exist. An override may disable or delete that watch, and a
// requirement nobody wrote must not then fail validation. It may be a watch still
// to be promoted, which one with only side effects (hook, notify) never is.
func declaresServiceCheck(tree map[string]any) bool {
	if _, declared := SectionMap(tree, sectionChecks)[ServiceKeyService]; declared {
		return true
	}
	watch, declared := SectionMap(tree, sectionWatches)[ServiceKeyService].(map[string]any)
	if !declared || cfgval.Disabled(watch) {
		return false
	}
	rawThen, hasThen := watch[rules.RuleFieldThen]
	then, _ := rawThen.(map[string]any)
	return !hasThen || isRuleClassAction(cfgval.String(then[rules.RuleFieldAction]))
}

func serviceArtifactPathValue(paths []string) any {
	if len(paths) == 1 {
		return paths[0]
	}
	return stringValues(paths)
}

// expandAnalyze resolves each check's `analyze` block into the flat rule list the
// checks package consumes: the check's local `rules:` first, then the `rules`
// of every `use:` pattern set (in order) minus any id in `silence:`, and
// replaces the block with `{rules: [...]}`. An
// unknown set name, a `silence` id absent from the inherited sets, or a duplicate
// id in the resolved list is an error. Checks without `analyze` are untouched.
// Check-only service watches are processed before they desugar into `checks:`.
func (c *Config) expandAnalyze(tree map[string]any) []string {
	var errs []string
	forEachAnalyzeEntry(tree, func(scope string, entry map[string]any) {
		errs = append(errs, c.expandAnalyzeEntry(scope, entry)...)
	})
	return errs
}

// forEachAnalyzeEntry visits, in stable order, every entry that may carry an
// `analyze` block: checks, preflight and service watch checks.
func forEachAnalyzeEntry(tree map[string]any, fn func(scope string, entry map[string]any)) {
	for _, section := range []string{sectionChecks, sectionPreflight} {
		entries, ok := tree[section].(map[string]any)
		if !ok {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			if entry, ok := entries[name].(map[string]any); ok {
				fn(section+"."+name, entry)
			}
		}
	}

	watches, ok := tree[sectionWatches].(map[string]any)
	if !ok {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(watches)) {
		entry, ok := watches[name].(map[string]any)
		if !ok {
			continue
		}
		if check, ok := entry[WatchKeyCheck].(map[string]any); ok {
			fn(watchCheckPath(name), check)
		}
	}
}

// analyzePatternSets returns the pattern-set names tree's analyze blocks use,
// sorted and unique. It must run before expandAnalyze replaces those blocks.
func analyzePatternSets(tree map[string]any) []string {
	var names []string
	forEachAnalyzeEntry(tree, func(_ string, entry map[string]any) {
		if analyze, ok := entry[keyAnalyze].(map[string]any); ok {
			names = append(names, cfgval.StringList(analyze[keyAnalyzeUse])...)
		}
	})
	return strutil.SortedUnique(names)
}

func (c *Config) expandAnalyzeEntry(scope string, entry map[string]any) []string {
	analyze, ok := entry[keyAnalyze].(map[string]any)
	if !ok {
		if _, present := entry[keyAnalyze]; present {
			return []string{fmt.Sprintf(validationAnalyzeMappingFormat, scope)}
		}
		return nil
	}
	ruleList, errs := c.resolveAnalyze(scope+".analyze", analyze)
	entry[keyAnalyze] = map[string]any{rules.SectionRules: ruleList}
	return errs
}

// resolveAnalyze builds the flat, ordered rule list for one check's analyze block.
func (c *Config) resolveAnalyze(scope string, analyze map[string]any) ([]any, []string) {
	// Read strictly: a lenient reader turns a mapping into nothing and skips
	// non-string entries, so with local rules present the block would load
	// while the inherited sets or silences it names silently vanished.
	silenced, errs := stringListField(scope+"."+keyAnalyzeSilence, analyze[keyAnalyzeSilence])
	use, useErrs := stringListField(scope+"."+keyAnalyzeUse, analyze[keyAnalyzeUse])
	errs = append(errs, useErrs...)
	silence := map[string]bool{}
	for _, id := range silenced {
		silence[id] = true
	}
	seenSilence := map[string]bool{}

	var ruleList []any
	ids := map[string]bool{}
	addRule := func(r any) {
		rm, ok := r.(map[string]any)
		if !ok {
			errs = append(errs, scope+": each rule must be a mapping")
			return
		}
		id := cfgval.AsString(rm[keyRuleID])
		if id != "" && ids[id] {
			errs = append(errs, fmt.Sprintf("%s: duplicate rule id %q", scope, id))
			return
		}
		ids[id] = true
		ruleList = append(ruleList, r)
	}

	// Local rules come FIRST so the service takes precedence: a local rule (e.g.
	// an `ok` whitelist for a known-benign line) wins over an inherited rule that
	// would otherwise match the same line, since evaluation is first-match-wins.
	local, ok := analyze[rules.SectionRules].([]any)
	if _, present := analyze[rules.SectionRules]; present && !ok {
		errs = append(errs, scope+".rules must be a list")
	}
	for _, r := range local {
		addRule(r)
	}

	// Inherited rules from each `use` set, in order, minus silenced ids.
	for _, setName := range use {
		doc, ok := c.Patterns[setName]
		if !ok {
			errs = append(errs, fmt.Sprintf("%s.use references %q, which is not a patterns set", scope, setName))
			continue
		}
		setRules, _ := doc.Body[rules.SectionRules].([]any)
		for _, r := range setRules {
			if rm, ok := r.(map[string]any); ok {
				if id := cfgval.AsString(rm[keyRuleID]); id != "" && silence[id] {
					seenSilence[id] = true
					continue
				}
			}
			addRule(r)
		}
	}

	// A silence id that matched no inherited rule is a typo worth catching.
	for _, id := range silenced {
		if !seenSilence[id] {
			errs = append(errs, fmt.Sprintf("%s.silence references id %q not present in the inherited sets", scope, id))
		}
	}

	return ruleList, errs
}

// expandReloadOnChange desugars a `reload_on_change: {paths: [...]}` block into
// one remediation rule per path that *reloads* the service (re-reads its config
// in place, no restart) when that file changes. It is the non-disruptive analog
// of restart_on_change, for catalog services whose config can be reloaded (udev rules,
// nginx vhosts, named zones, …). The block is removed; an empty paths list is a
// no-op.
//
// `config: false` suppresses the generated rules, the same permission gate
// restart_on_change.config offers. It is what lets one host turn config-driven
// reloads off without editing the catalog: global `defaults:` merges into this
// block, so the flag lands here while the catalog keeps owning `paths`.
func expandReloadOnChange(tree map[string]any) []string {
	roc, ok := tree[keyReloadOnChange].(map[string]any)
	if !ok {
		if _, present := tree[keyReloadOnChange]; present {
			delete(tree, keyReloadOnChange)
			return []string{"reload_on_change must be a mapping with a paths list"}
		}
		return nil
	}
	delete(tree, keyReloadOnChange)

	errs := validateReloadOnChangeKeys(roc)

	// Read the list the strict way restart_on_change does: cfgval.StringList
	// swallows a non-string entry, so `paths: [123]` used to be dropped in
	// silence. Both the type check and the key check above run whichever way the
	// gate is set — it suppresses the generated rules, not the checking of what
	// would have generated them, so a block that is off today still fails loudly
	// instead of hiding a typo until someone turns it on.
	paths, pathErrs := stringListField(reloadOnChangePathPaths, roc[keyPaths])
	errs = append(errs, pathErrs...)
	if !restartOnChangeAllowed(roc, keyRestartConfig) {
		return errs
	}

	ruleMap, _ := tree[rules.SectionRules].(map[string]any)
	if ruleMap == nil {
		ruleMap = map[string]any{}
	}
	for i, p := range paths {
		key := fmt.Sprintf("reload-on-change-%d", i+1)
		changed := map[string]any{rules.FieldPath: p}
		then := map[string]any{rules.RuleFieldAction: string(rules.ActionReload)}
		if err := addChangedRemediationRule(ruleMap, keyReloadOnChange, key, changed, then); err != nil {
			errs = append(errs, err.Error())
			continue
		}
	}
	if len(ruleMap) > 0 {
		tree[rules.SectionRules] = ruleMap
	}
	return errs
}

// expandServiceWatches desugars service watches that are not runtime side effects:
// check-only entries become a generated `checks:` probe, and entries whose `then`
// declares a rule-class action (restart/start/stop/reload/resume → remediation,
// block → guard, alert → alert) become that check plus the equivalent `rules:`
// entry. What remains under `watches:` is only the fire-and-forget entries
// (hook/notify/expand/kill), built by the Watch runtime.
//
// The generated check embeds the watch's `check:` block verbatim and carries
// verify/requires/optional/interval when present. The rule's condition polarity
// follows the check type: a health check fires on failure (`failed`), a condition
// check on its threshold (`active`), as checks.FiresOnFailure says. The check and
// rule take the watch's name; a collision with an existing check/rule is an
// error. Reusing an existing check is expressed with an explicit rules: entry.
func expandServiceWatches(tree map[string]any) []string {
	watches, ok := tree[sectionWatches].(map[string]any)
	if !ok {
		return nil
	}
	checksMap, _ := tree[sectionChecks].(map[string]any)
	if checksMap == nil {
		checksMap = map[string]any{}
	}
	rulesMap, _ := tree[rules.SectionRules].(map[string]any)
	if rulesMap == nil {
		rulesMap = map[string]any{}
	}
	var errs []string
	add := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }
	for _, name := range slices.Sorted(maps.Keys(watches)) {
		entry, ok := watches[name].(map[string]any)
		if !ok {
			continue
		}
		// A disabled service-watch override must be removed before a check or
		// rule is generated. Otherwise a derived remediation rule can outlive
		// its disabled check and continually report it as unknown.
		if cfgval.Disabled(entry) {
			delete(watches, name)
			continue
		}
		// Checked here because promotion consumes most entries before the
		// resolved-tree validators run, and drops any key it does not copy.
		for key := range unknownBlockKeys(entry, validServiceWatchKeys) {
			add(validationNotSupportedFormat, watchFieldPath(name, key))
		}
		if check, _ := entry[WatchKeyCheck].(map[string]any); isWatchOnlyType(check) {
			// A stateful watch that tracks a set of items has no single-shot
			// check to promote (validateServiceWatches owns it).
			continue
		}
		rawThen, hasThen := entry[rules.RuleFieldThen]
		then, _ := rawThen.(map[string]any)
		action := cfgval.String(then[rules.RuleFieldAction])
		if !hasThen {
			check, ok := entry[WatchKeyCheck].(map[string]any)
			if !ok {
				add(validationRequiredFormat, watchCheckPath(name))
				continue
			}
			// This entry is removed before the resolved-tree validators run.
			validateServiceWatchGrading(name, entry, add)
			validatePromotedWatch(name, "", entry, add)
			if _, ok := promoteServiceWatchCheck(checksMap, name, entry, check, add); !ok {
				continue
			}
			delete(watches, name)
			continue
		}
		if action == "" || !isRuleClassAction(action) {
			continue // fire-and-forget watch (or invalid action): left for validateServiceWatches
		}
		// Validate the action grammar here (this entry is removed before the
		// resolved-tree validators run, so they never see it). An unsound action
		// still promotes its check, but emits no rule: the rule validator would
		// only repeat the same issues under rules.<name>.
		actionOK := validateWatchThenAction(watchPath(name), action, then, add)
		validateServiceWatchGrading(name, entry, add)
		validatePromotedWatch(name, action, entry, add)
		check, ok := entry[WatchKeyCheck].(map[string]any)
		if !ok {
			add(validationRequiredFormat, watchCheckPath(name))
			continue
		}
		if promoteServiceWatchRule(checksMap, rulesMap, name, entry, check, serviceWatchAction{then: then, action: action, sound: actionOK}, add) {
			delete(watches, name)
		}
	}

	if len(checksMap) > 0 {
		tree[sectionChecks] = checksMap
	}
	if len(rulesMap) > 0 {
		tree[rules.SectionRules] = rulesMap
	}
	if len(watches) == 0 {
		delete(tree, sectionWatches)
	}
	inheritDryRun(tree[keyDryRun], watches)
	return errs
}

func isWatchOnlyType(check map[string]any) bool {
	_, ok := checks.WatchOnlyTypeInfo(cfgval.String(check[checks.CheckKeyType]))
	return ok
}

// inheritDryRun gives each watch the dry_run its owner declares — the global
// defaults for host watches, the service for its own watches — unless the watch
// sets its own. A watch runs its hooks and native actions itself, so without
// this a dry-run service would let its watches act for real.
func inheritDryRun(v any, watches map[string]any) {
	if v == nil {
		return
	}
	for _, raw := range watches {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, present := entry[keyDryRun]; !present {
			entry[keyDryRun] = deepCopy(v)
		}
	}
}

type serviceWatchRuleTarget struct {
	checkName string
	checkType string
	// severity grades the generated rule when the check passes no verdict
	// (reports state or value): such a result never grades the rule that
	// tests it, which would otherwise alert at the error default.
	severity string
}

var serviceWatchCheckEntryFields = [...]string{keyEnabled, keyVerify, keyRequires, keyOptional, keyInterval}

// serviceWatchAction is a service watch's then.action as the desugarer read
// it; sound is the grammar validator's verdict.
type serviceWatchAction struct {
	then   map[string]any
	action string
	sound  bool
}

// promoteServiceWatchRule promotes an action watch's check and, for a sound
// action, emits its remediation rule. It reports whether the watch entry was
// consumed; a rule of the same name or an unpromotable check leaves it alone.
func promoteServiceWatchRule(checksMap, rulesMap map[string]any, name string, entry, check map[string]any, act serviceWatchAction, add addFunc) bool {
	if _, exists := rulesMap[name]; exists {
		add("%s would overwrite existing rule %q; rename the watch", watchPath(name), name)
		return false
	}
	target, ok := promoteServiceWatchCheck(checksMap, name, entry, check, add)
	if !ok {
		return false
	}
	if act.sound {
		rulesMap[name] = buildServiceWatchRule(entry, act.then, act.action, target)
	}
	return true
}

// promoteServiceWatchCheck promotes an embedded watch check to checks.<watch-name>,
// returning the generated rule target.
func promoteServiceWatchCheck(checksMap map[string]any, name string, entry, check map[string]any, add addFunc) (serviceWatchRuleTarget, bool) {
	if _, exists := checksMap[name]; exists {
		add("%s would overwrite existing check %q; rename the watch", watchPath(name), name)
		return serviceWatchRuleTarget{}, false
	}
	checkType := cfgval.String(check[checks.CheckKeyType])
	if checkType == "" {
		add(validationRequiredFormat, watchCheckFieldPath(name, checks.CheckKeyType))
		return serviceWatchRuleTarget{}, false
	}
	genCheck := cloneMap(check)
	for _, k := range serviceWatchCheckEntryFields {
		if v, has := entry[k]; has {
			genCheck[k] = v
		}
	}
	// The entry's gravity grades the generated check, exactly as it grades a
	// host watch's; a severity the check block declares is narrower and wins.
	// An invalid one is reported on the watch entry the operator wrote.
	if v, has := entry[WatchKeySeverity]; has && validSeverity(cfgval.String(v)) {
		if _, own := genCheck[checks.CheckKeySeverity]; !own {
			genCheck[checks.CheckKeySeverity] = v
		}
	}
	checksMap[name] = genCheck
	target := serviceWatchRuleTarget{checkName: name, checkType: checkType}
	if checks.VerdictlessMode(checks.EntryReports(genCheck)) {
		target.severity = checks.DeclaredSeverity(genCheck).String()
	}
	return target, true
}

func buildServiceWatchRule(entry, then map[string]any, action string, target serviceWatchRuleTarget) map[string]any {
	rule := map[string]any{rules.RuleFieldIf: serviceWatchRuleCondition(target)}
	if w, has := entry[rules.RuleFieldFor]; has {
		rule[rules.RuleFieldFor] = w
	}
	if w, has := entry[rules.RuleFieldWithin]; has {
		rule[rules.RuleFieldWithin] = w
	}
	if w, has := entry[rules.RuleFieldClear]; has {
		rule[rules.RuleFieldClear] = w
	}

	thenOut := map[string]any{rules.RuleFieldAction: action}
	if msg := cfgval.String(then[rules.RuleFieldMessage]); msg != "" {
		thenOut[rules.RuleFieldMessage] = msg
	}
	if target.severity != "" && action != string(rules.ActionBlock) {
		rule[rules.RuleFieldSeverity] = target.severity
	}
	switch rules.ActionType(action) {
	case rules.ActionBlock:
		rule[rules.RuleFieldType] = string(rules.RuleGuard)
		if b := cfgval.StringList(then[rules.RuleFieldBlocks]); len(b) > 0 {
			rule[rules.RuleFieldBlocks] = then[rules.RuleFieldBlocks]
		}
	case rules.ActionAlert:
		rule[rules.RuleFieldType] = string(rules.RuleAlert)
	default:
		rule[rules.RuleFieldType] = string(rules.RuleRemediation)
	}
	// A rule's notify is an entry-level field (ParseRules reads entry[rules.RuleFieldNotify]),
	// not part of then; a guard never notifies. Nor does it rehearse: dry_run has
	// to reach the rule, or a watch declared as a rehearsal acts for real.
	if action != string(rules.ActionBlock) {
		if n, has := then[rules.RuleFieldNotify]; has {
			rule[rules.RuleFieldNotify] = n
		}
		if cfgval.Bool(entry[keyDryRun]) {
			rule[rules.RuleFieldDryRun] = true
		}
		if e, has := entry[emission.Section]; has {
			rule[emission.Section] = e
		}
	}
	rule[rules.RuleFieldThen] = thenOut
	return rule
}

// serviceWatchRuleCondition preserves watch polarity: health checks fire on
// failure, while condition checks fire when their threshold is active. The
// polarity is the one host watches use for the same check type.
func serviceWatchRuleCondition(target serviceWatchRuleTarget) map[string]any {
	operand := map[string]any{rules.FieldCheck: target.checkName}
	if checks.FiresOnFailure(target.checkType) {
		return map[string]any{rules.ConditionFailed: operand}
	}
	return map[string]any{rules.ConditionActive: operand}
}

const (
	builtinPidfileDir = "/run"
	pidfileExt        = ".pid"
)

// injectBuiltinVariables makes the document's identity available for ${...}
// expansion: ${name} (the resolved service name), ${display_name} (the
// display_name field, falling back to name), ${service} (the primary unit),
// ${host} (the detected hostname), ${hostname} (the short hostname, for
// host-keyed systemd instance units such as ceph-mon@${hostname}), ${init} (the
// detected init system), ${user} (the Sermo user, a fallback for service
// accounts), ${pidfile} (the conventional /run/<unit>.pid) and ${port} (the
// top-level `port:` field, when set). They let catalog services parameterize strings — e.g. a tcp check
// port: "${port}" or message: "${display_name} backup is running".
// Injected after validateVariableValues so a display_name carrying its own
// ${...} is not mistaken for a nested variable; an explicit `variables` entry of
// the same name takes precedence and is left untouched.
func injectBuiltinVariables(vars map[string]string, name string, merged map[string]any, backend string) {
	if _, ok := vars[keyName]; !ok {
		vars[keyName] = name
	}
	if _, ok := vars[keyDisplayName]; !ok {
		vars[keyDisplayName] = DisplayName(merged, name)
	}
	if _, ok := vars[VariableKeyService]; !ok {
		vars[VariableKeyService] = serviceUnitFor(merged, backend, name)
	}
	injectHostBuiltins(vars)
	// ${pidfile} falls back to the conventional /run/<unit>.pid; an explicit
	// `pidfile` variable always wins.
	if _, ok := vars[VariableKeyPidfile]; !ok {
		vars[VariableKeyPidfile] = builtinPidfileDir + "/" + vars[VariableKeyService] + pidfileExt
	}
	// ${port} mirrors the top-level `port:` field; unlike the others it has no
	// fallback, so it is injected only when the field is set — leaving ${port}
	// undefined (and so a clear error) when nothing provides a port.
	if _, ok := vars[VariableKeyPort]; !ok {
		if p := cfgval.String(merged[VariableKeyPort]); p != "" {
			vars[VariableKeyPort] = p
		}
	}
}

// fieldBuiltins are the built-ins injectBuiltinVariables copies from unexpanded
// service fields, in the order that lets each read the ones before it.
var fieldBuiltins = []string{VariableKeyPort, VariableKeyService, VariableKeyPidfile, keyDisplayName}

// injectHostBuiltins fills the service-independent (host-level) builtins —
// host/hostname/init/user — when absent. Shared by injectBuiltinVariables and
// the watch expansion (watches have no service-specific builtins).
func injectHostBuiltins(vars map[string]string) {
	if _, ok := vars[VariableKeyHost]; !ok {
		vars[VariableKeyHost] = detectedHost
	}
	if _, ok := vars[VariableKeyHostname]; !ok {
		vars[VariableKeyHostname] = detectedHostname
	}
	if _, ok := vars[VariableKeyInit]; !ok {
		vars[VariableKeyInit] = detectedInit
	}
	if _, ok := vars[VariableKeyUser]; !ok {
		vars[VariableKeyUser] = detectedUser
	}
}

// globalVars returns the custom variables declared under `defaults.variables`,
// processed through collectVariables so they get the same env (${env:...}) and
// list-first-existing handling as per-service variables. They form the lowest
// explicit layer (a service's own variables override them; builtins fill gaps).
func (c *Config) globalVars() map[string]string {
	return collectVariables(map[string]any{sectionVariables: c.Global.Defaults()[sectionVariables]})
}

func (c *Config) expansionVariables(tree map[string]any, name string, inputs resolutionInputs) (map[string]string, []string) {
	vars := maps.Clone(inputs.globalVars)
	appVars, errs := c.appVariables(tree, inputs)
	maps.Copy(vars, appVars)
	if cfgval.String(tree[VariableKeyPort]) != "" {
		delete(vars, VariableKeyPort) // the service's port: overrides the app and global one too
	}
	maps.Copy(vars, collectVariables(tree)) // service/doc variables override app and global custom ones
	errs = append(errs, validateVariableValues(vars)...)
	copied := slices.DeleteFunc(slices.Clone(fieldBuiltins), func(key string) bool {
		_, set := vars[key]
		return set
	})
	injectBuiltinVariables(vars, name, tree, inputs.backend)
	raw := maps.Clone(vars)
	// Expansion is one pass, so a raw copy would leave ${service} on a
	// `foo@${hostname}` unit literal. A reference that fails here is reported
	// where the field itself expands.
	expandCopied := func() {
		for _, key := range copied {
			if value, ok := raw[key]; ok {
				var reported []string
				vars[key] = expandString(value, vars, key, &reported)
			}
		}
	}
	// Either side can name the other: a from_file path ${service}, and a field a
	// variable read from a file.
	expandCopied()
	errs = append(errs, resolveFileVars(vars, tree)...)
	expandCopied()
	return vars, errs
}

func (c *Config) appVariables(tree map[string]any, inputs resolutionInputs) (map[string]string, []string) {
	names := cfgval.StringList(tree[keyApps])
	if len(names) == 0 {
		return nil, nil
	}

	var errs []string
	out := map[string]string{}
	source := map[string]string{}
	exposeDefaults := len(names) == 1
	for _, name := range names {
		doc, ok := c.Apps[name]
		if !ok {
			continue // expandApps reports the missing app in the usual place.
		}
		body := stripMeta(doc.Body)
		prepareExpansionInputs(body)
		appVars := collectVariables(body)
		// A from_file path resolves here as it does for the app alone, but the
		// service receives only the app's own variables.
		scope := maps.Clone(inputs.globalVars)
		maps.Copy(scope, appVars)
		injectBuiltinVariables(scope, name, body, inputs.backend)
		errs = append(errs, resolveFileVars(scope, body)...)
		for varName := range appVars {
			appVars[varName] = scope[varName]
		}
		// Iterate variable names in sorted order so conflict errors surface in a
		// stable, reproducible order (map ranging is randomized).
		varNames := slices.Sorted(maps.Keys(appVars))
		if exposeDefaults {
			for _, varName := range varNames {
				errs = append(errs, addAppVariable(out, source, varName, name, appVars[varName])...)
			}
		}
		prefixes := []string{appVariablePrefix(name)}
		if doc.Name != name {
			prefixes = append(prefixes, appVariablePrefix(doc.Name))
		}
		for _, varName := range varNames {
			value := appVars[varName]
			for _, prefix := range prefixes {
				key := appVariableKey(prefix, varName)
				errs = append(errs, addAppVariable(out, source, key, name, value)...)
			}
		}
	}
	return out, errs
}

func addAppVariable(out, source map[string]string, key, appName, value string) []string {
	if key == "" {
		return nil
	}
	if prev, exists := out[key]; exists && prev != value {
		return []string{fmt.Sprintf("apps variable ${%s} from app %q conflicts with app %q", key, appName, source[key])}
	}
	out[key] = value
	source[key] = appName
	return nil
}

func appVariableKey(prefix, name string) string {
	suffix := appVariablePrefix(name)
	if prefix == "" || suffix == "" {
		return ""
	}
	return prefix + "_" + suffix
}

func appVariablePrefix(name string) string {
	var b strings.Builder
	lastUnderscore := false
	for _, r := range name {
		switch {
		case r == '_':
			if b.Len() > 0 && !lastUnderscore {
				b.WriteRune('_')
				lastUnderscore = true
			}
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
			lastUnderscore = false
		default:
			if b.Len() > 0 && !lastUnderscore {
				b.WriteRune('_')
				lastUnderscore = true
			}
		}
	}
	return strings.TrimRight(b.String(), "_")
}

// ResolveWatches returns the global `watches` section with ${var} expanded
// against the custom global variables and the host-level builtins, and with
// watches excluded by `enable_if` or `runtime_environment` dropped. Watches
// have no per-watch builtins (name/port/pidfile).
// nil when no watches are configured.
func (c *Config) ResolveWatches() (map[string]any, []string) {
	watches, errs, _ := c.resolveWatches(true)
	return watches, errs
}

// resolveWatches expands the global watches. Validation keeps every watch.
// Runtime resolution also returns the names skipped by runtime_environment.
func (c *Config) resolveWatches(pruneOptional bool) (expanded map[string]any, expErrs, skipped []string) {
	configured, ok := c.Global.Raw[sectionWatches].(map[string]any)
	if !ok || len(configured) == 0 {
		return nil, nil, nil
	}
	vars := c.globalVars()
	injectHostBuiltins(vars)
	// Every key here is a watch name, so each entry is expanded as a value.
	// expandTree would treat a watch named `variables` as the variables section:
	// copied unexpanded and shared with Global.Raw, where applyWatchDefaults
	// would then write into the published config.
	expanded = make(map[string]any, len(configured))
	for name, entry := range configured {
		expanded[name] = expandValue(entry, vars, name, &expErrs)
	}
	if pruneOptional {
		// The gate is evaluated after expansion so its file may use ${var}.
		expanded = pruneEnableIfMap(expanded, []string{sectionWatches}, effectiveBackend(c))
		skipped = c.Global.RuntimeEnvironment().pruneHostWatches(expanded)
	}
	// expandValue returns fresh maps, so defaults can be injected here without
	// first cloning the complete loaded watches section.
	c.applyWatchDefaults(expanded)
	return expanded, expErrs, skipped
}

// restartOnChangeApp is one app-version restart subscription.
type restartOnChangeApp struct {
	name  string
	level string
}

type restartOnChangeMessages struct {
	path    string
	app     string
	library string
}

// expandRestartOnChange desugars `restart_on_change` into remediation restart
// rules. `paths` watches config files/directories. `libraries` watches shared
// library files. `apps` watches linked app version probes at major/minor/patch
// granularity. The block is removed; unknown or non-library references,
// unlinked apps and invalid app levels error. Optional `config` and `version`
// flags are inherited permissions; absent means allowed for compatibility.
func (c *Config) expandRestartOnChange(tree map[string]any) []string {
	raw, present := tree[keyRestartOnChange]
	if !present {
		return nil
	}
	delete(tree, keyRestartOnChange)
	if raw == nil {
		return nil
	}
	roc, ok := raw.(map[string]any)
	if !ok {
		return []string{fmt.Sprintf(validationMappingFormat, keyRestartOnChange)}
	}

	var errs []string
	for key := range unknownBlockKeys(roc, restartOnChangeKeys) {
		errs = append(errs, fmt.Sprintf("%s.%s is not supported", keyRestartOnChange, key))
	}
	errs = append(errs, validateGateFlags(keyRestartOnChange, roc, nil, keyRestartConfig, keyRestartVersion)...)
	configAllowed := restartOnChangeAllowed(roc, keyRestartConfig)
	versionAllowed := restartOnChangeAllowed(roc, keyRestartVersion)
	messages, messageErrs := restartOnChangeMessagesFrom(roc[keyRestartMessages])
	errs = append(errs, messageErrs...)
	displayName := restartOnChangeDisplayName(tree)
	upgradeAction := rules.ActionRestart
	if ReloadOnUpgrade(tree) {
		upgradeAction = rules.ActionReload
	}

	rulesMap, _ := tree[rules.SectionRules].(map[string]any)
	if rulesMap == nil {
		rulesMap = map[string]any{}
	}
	paths, pathErrs := stringListField(keyRestartPaths, roc[keyPaths])
	errs = append(errs, pathErrs...)
	if configAllowed {
		errs = append(errs, addRestartOnChangePathRules(rulesMap, paths, messages.pathMessage(displayName))...)
	}
	libraries, libraryErrs := stringListField(keyRestartOnChange+"."+keyLibraries, roc[keyLibraries])
	errs = append(errs, libraryErrs...)
	if versionAllowed {
		errs = append(errs, c.addRestartOnChangeLibraryRules(tree, rulesMap, libraries, messages.libraryMessage(displayName, upgradeAction))...)
	}
	apps, appErrs := restartOnChangeApps(roc[keyApps])
	errs = append(errs, appErrs...)
	if versionAllowed {
		errs = append(errs, addRestartOnChangeAppRules(tree, rulesMap, apps, messages.appMessage(displayName, upgradeAction))...)
	}
	if len(rulesMap) > 0 {
		tree[rules.SectionRules] = rulesMap
	}
	return errs
}

func addRestartOnChangePathRules(rulesMap map[string]any, paths []string, message string) []string {
	var errs []string
	for i, path := range paths {
		key := fmt.Sprintf("restart-on-change-config-%d", i+1)
		changed := map[string]any{rules.FieldPath: path}
		if err := addChangedRemediationRule(rulesMap, keyRestartOnChange, key, changed, restartOnChangeThen(message)); err != nil {
			errs = append(errs, err.Error())
			continue
		}
	}
	return errs
}

func (c *Config) addRestartOnChangeLibraryRules(tree, rulesMap map[string]any, libraries []string, message string) []string {
	preflight, _ := tree[sectionPreflight].(map[string]any)
	if preflight == nil {
		preflight = map[string]any{}
	}
	var errs []string
	for _, library := range libraries {
		path, installed, known := c.libraryFile(library)
		switch {
		case !known:
			errs = append(errs, fmt.Sprintf("restart_on_change references %q, which is not a library", library))
			continue
		case path == "":
			errs = append(errs, fmt.Sprintf("library %q has no binary to watch", library))
			continue
		case !installed:
			// Absent from this host, like an app that is not installed: there is
			// nothing to watch, and requiring the file would block every
			// operation of a service a catalog profile subscribed to a library
			// some hosts never install.
			continue
		}
		preflightKey := "library-" + library + "-file"
		if _, exists := preflight[preflightKey]; exists {
			errs = append(errs, fmt.Sprintf("restart_on_change would overwrite preflight %q; rename that preflight", preflightKey))
			continue
		}
		preflight[preflightKey] = map[string]any{checks.CheckKeyType: checks.CheckTypeFile, checks.CheckKeyPath: path, checks.CheckKeyNonEmpty: true}
		key := "restart-on-change-" + library
		changed := map[string]any{rules.FieldLibrary: library, rules.FieldPath: path}
		if err := addBinaryChangeRule(rulesMap, key, changed, restartOnChangeThen(message)); err != nil {
			errs = append(errs, err.Error())
			continue
		}
	}
	if len(preflight) > 0 {
		tree[sectionPreflight] = preflight
	}
	return errs
}

func addRestartOnChangeAppRules(tree, rulesMap map[string]any, apps []restartOnChangeApp, message string) []string {
	linkedApps := set(cfgval.StringList(tree[keyApps])...)
	var errs []string
	for _, app := range apps {
		if _, linked := linkedApps[app.name]; !linked {
			errs = append(errs, fmt.Sprintf("restart_on_change app %q must also be listed in apps", app.name))
			continue
		}
		key := "restart-on-change-" + app.name + "-version"
		changed := map[string]any{rules.FieldApp: app.name, rules.FieldLevel: app.level}
		if err := addBinaryChangeRule(rulesMap, key, changed, restartOnChangeThen(message)); err != nil {
			errs = append(errs, err.Error())
			continue
		}
	}
	return errs
}

// binaryChangeSeverity grades the rules a changed binary drives: a library or
// app upgraded under a running service, or a process still running a binary
// replaced on disk. The service keeps serving the previous version, so it
// needs attention — usually a restart — but it is not an outage.
const binaryChangeSeverity = severity.Warning

// addBinaryChangeRule adds a restart_on_change rule for a library or app
// binary, graded binaryChangeSeverity.
func addBinaryChangeRule(rulesMap map[string]any, key string, changed, then map[string]any) error {
	if err := addChangedRemediationRule(rulesMap, keyRestartOnChange, key, changed, then); err != nil {
		return err
	}
	if rule, ok := rulesMap[key].(map[string]any); ok {
		rule[rules.RuleFieldSeverity] = string(binaryChangeSeverity)
	}
	return nil
}

// addChangedRemediationRule adds one generated remediation rule whose condition
// is a changed: operand. The reload_on_change and restart_on_change sugars use
// different actions but share collision handling and the canonical rule shape.
func addChangedRemediationRule(rulesMap map[string]any, source, key string, changed, then map[string]any) error {
	if _, exists := rulesMap[key]; exists {
		return fmt.Errorf("%s would overwrite existing rule %q; rename that rule", source, key)
	}
	rulesMap[key] = map[string]any{
		rules.RuleFieldType: string(rules.RuleRemediation),
		rules.RuleFieldIf:   map[string]any{rules.ConditionChanged: changed},
		rules.RuleFieldThen: then,
	}
	return nil
}

var restartOnChangeKeys = set(
	keyApps,
	keyLibraries,
	keyRestartMessages,
	keyPaths,
	keyRestartConfig,
	keyRestartVersion,
)

var restartOnChangeMessageKeys = set(rules.FieldApp, rules.FieldLibrary, rules.FieldPath)

// validateGateFlags checks that each named permission gate, when present, is a
// boolean literal. It keeps the dual mode the desugarer and the validation layer
// both need: add != nil reports through it, otherwise the messages are returned.
func validateGateFlags(prefix string, block map[string]any, add addFunc, gates ...string) []string {
	var errs []string
	for _, key := range gates {
		if _, present := block[key]; !present {
			continue
		}
		if _, ok := block[key].(bool); ok {
			continue
		}
		msg := fmt.Sprintf(validationBooleanLiteralFormat, prefix+"."+key)
		if add != nil {
			add("%s", msg)
			continue
		}
		errs = append(errs, msg)
	}
	return errs
}

// reloadOnChangeKeys are the only sub-keys reload_on_change accepts. Unlike
// restart_on_change it has no apps/libraries/messages: a reload re-reads files,
// so a version bump is not its trigger.
var reloadOnChangeKeys = set(keyPaths, keyRestartConfig)

// validateReloadOnChangeKeys rejects unknown sub-keys and a non-boolean gate, so
// a typo in the flag fails loudly instead of silently leaving reloads enabled.
func validateReloadOnChangeKeys(roc map[string]any) []string {
	var errs []string
	for key := range unknownBlockKeys(roc, reloadOnChangeKeys) {
		errs = append(errs, fmt.Sprintf(validationNotSupportedFormat, keyReloadOnChange+"."+key))
	}
	return append(errs, validateGateFlags(keyReloadOnChange, roc, nil, keyRestartConfig)...)
}

// unknownBlockKeys yields unsupported keys in stable order. Callers retain
// their context-specific diagnostics without repeating the traversal.
func unknownBlockKeys(block map[string]any, allowed map[string]struct{}) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, key := range slices.Sorted(maps.Keys(block)) {
			if _, ok := allowed[key]; !ok && !yield(key) {
				return
			}
		}
	}
}

func restartOnChangeAllowed(roc map[string]any, key string) bool {
	v, present := roc[key]
	if !present {
		return true
	}
	allowed, ok := v.(bool)
	return ok && allowed
}

func restartOnChangeThen(message string) map[string]any {
	return map[string]any{rules.RuleFieldActions: []any{
		map[string]any{rules.RuleFieldType: string(rules.ActionAlert), rules.RuleFieldMessage: message},
		map[string]any{rules.RuleFieldType: string(rules.ActionRestart)},
	}}
}

func restartOnChangeDisplayName(tree map[string]any) string {
	if displayName := cfgval.String(tree[keyDisplayName]); displayName != "" {
		return displayName
	}
	if name := cfgval.String(tree[keyName]); name != "" {
		return name
	}
	// `service:` may be a per-init mapping ({systemd: [...], openrc: [...]}).
	// Coercing that with cfgval.String yields the Go map literal, which then
	// travels verbatim into the operator-facing alert text. ServiceUnit picks
	// the primary unit name for either shape.
	if service := ServiceUnit(tree, ""); service != "" {
		return service
	}
	return "service"
}

func restartOnChangeMessagesFrom(raw any) (restartOnChangeMessages, []string) {
	if raw == nil {
		return restartOnChangeMessages{}, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return restartOnChangeMessages{}, []string{keyRestartOnChange + "." + keyRestartMessages + " must be a mapping"}
	}
	var out restartOnChangeMessages
	var errs []string
	for _, key := range slices.Sorted(maps.Keys(m)) {
		if _, ok := restartOnChangeMessageKeys[key]; !ok {
			errs = append(errs, fmt.Sprintf("%s.%s.%s is not supported", keyRestartOnChange, keyRestartMessages, key))
			continue
		}
		value := cfgval.AsString(m[key])
		if value == "" {
			errs = append(errs, fmt.Sprintf("%s.%s.%s must be a non-empty string", keyRestartOnChange, keyRestartMessages, key))
			continue
		}
		switch key {
		case rules.FieldPath:
			out.path = value
		case rules.FieldApp:
			out.app = value
		case rules.FieldLibrary:
			out.library = value
		}
	}
	return out, errs
}

func (m restartOnChangeMessages) pathMessage(displayName string) string {
	if m.path != "" {
		return m.path
	}
	return displayName + " will restart after config change: ${change.path}"
}

func (m restartOnChangeMessages) appMessage(displayName string, action rules.ActionType) string {
	if m.app != "" {
		return m.app
	}
	return displayName + " will " + string(action) + " after version change of ${change.app}: ${change.old_version} -> ${change.new_version}"
}

func (m restartOnChangeMessages) libraryMessage(displayName string, action rules.ActionType) string {
	if m.library != "" {
		return m.library
	}
	return displayName + " will " + string(action) + " after library change: ${change.library} (${change.path})"
}

// stringListField reads a string-or-list field strictly, reporting a mapping or
// a non-string entry at path instead of dropping it.
func stringListField(path string, raw any) ([]string, []string) {
	names, err := cfgval.StrictStringList(raw)
	if err != nil {
		return nil, []string{fmt.Sprintf(validationStringListFormat, path)}
	}
	return names, nil
}

func restartOnChangeApps(raw any) ([]restartOnChangeApp, []string) {
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case string, []any, []string:
		names, err := cfgval.StrictStringList(v)
		if err != nil {
			return nil, []string{keyRestartApps + " must be a string, list of strings, or mapping"}
		}
		apps := make([]restartOnChangeApp, 0, len(names))
		for _, name := range names {
			apps = append(apps, restartOnChangeApp{name: name, level: checks.VersionLevelPatch})
		}
		return apps, nil
	case map[string]any:
		apps := make([]restartOnChangeApp, 0, len(v))
		var errs []string
		for _, name := range slices.Sorted(maps.Keys(v)) {
			fields, ok := v[name].(map[string]any)
			if !ok {
				errs = append(errs, fmt.Sprintf("%s.%s must be a mapping", keyRestartApps, name))
				continue
			}
			for _, key := range slices.Sorted(maps.Keys(fields)) {
				if key != rules.FieldLevel {
					errs = append(errs, fmt.Sprintf("%s.%s.%s is not supported", keyRestartApps, name, key))
				}
			}
			level := cfgval.String(fields[rules.FieldLevel])
			if level == "" {
				level = checks.VersionLevelPatch
			}
			if _, ok := checks.VersionLevel(level); !ok {
				errs = append(errs, fmt.Sprintf("%s.%s.%s %q is not one of %s", keyRestartApps, name, rules.FieldLevel, level, checks.VersionLevelSummary))
				continue
			}
			apps = append(apps, restartOnChangeApp{name: name, level: level})
		}
		return apps, errs
	default:
		return nil, []string{keyRestartApps + " must be a string, list of strings, or mapping"}
	}
}

// libraryFile resolves a library name to the file its library watches (the
// `binary` variable) and reports whether that file is installed on this host.
// known is false when no library has that name; an empty path with known=true
// means the library declares no binary. Shared by expandRestartOnChange and the
// `changed: {library: X}` condition rewrite.
func (c *Config) libraryFile(lib string) (path string, installed, known bool) {
	doc, ok := c.Libraries[lib]
	if !ok {
		return "", false, false
	}
	path, installed = resolveCandidatePath(documentBinaryCandidates(doc.Body))
	return path, installed, true
}

// resolveChangedLibraries fills the `path` of a hand-written
// `changed: {library: X}` condition in every rule's if-tree, resolving the
// library exactly like restart_on_change does — so the documented shorthand
// works anywhere a condition does. Conditions already carrying a path are left
// untouched (the restart_on_change desugar emits both keys).
func (c *Config) resolveChangedLibraries(tree map[string]any) []string {
	rulesMap, ok := tree[rules.SectionRules].(map[string]any)
	if !ok {
		return nil
	}
	var errs []string
	for _, name := range slices.Sorted(maps.Keys(rulesMap)) {
		rule, ok := rulesMap[name].(map[string]any)
		if !ok {
			continue
		}
		if ifNode, ok := rule[rules.RuleFieldIf].(map[string]any); ok {
			errs = append(errs, c.fillChangedLibraryPaths(ifNode, rules.SectionRules+"."+name)...)
		}
	}
	return errs
}

// fillChangedLibraryPaths walks one condition node (recursing through and/or/
// not) and rewrites its changed-library leaf, collecting resolution errors.
func (c *Config) fillChangedLibraryPaths(node map[string]any, scope string) []string {
	var errs []string
	rules.WalkConditionLeaves(node, func(operator string, operand any) bool {
		if operator != rules.ConditionChanged {
			return false
		}
		changed, ok := operand.(map[string]any)
		if !ok {
			return false
		}
		lib := cfgval.String(changed[rules.FieldLibrary])
		if lib == "" || cfgval.String(changed[rules.FieldPath]) != "" {
			return false
		}
		path, _, known := c.libraryFile(lib)
		switch {
		case !known:
			errs = append(errs, fmt.Sprintf("%s: changed references %q, which is not a library", scope, lib))
		case path == "":
			errs = append(errs, fmt.Sprintf("%s: library %q has no binary to watch", scope, lib))
		default:
			changed[rules.FieldPath] = path
		}
		return false
	})
	return errs
}

// expandAppsChain is expandApps with cycle tracking: chain carries the app names
// already being resolved on this path so a self- or mutually-referential
// `apps:` linkage (an app document that itself lists `apps:`) fails as a config
// error instead of recursing until the stack overflows. chain holds app names
// only — a catalog service/service that links an app of the same name is not a cycle.
func (c *Config) expandAppsChain(tree map[string]any, chain []string, inputs resolutionInputs) []string {
	_, present := tree[keyApps]
	names := cfgval.StringList(tree[keyApps])
	delete(tree, keyApps)
	if !present {
		return nil
	}

	var errs []string
	preflight, _ := tree[sectionPreflight].(map[string]any)
	if preflight == nil {
		preflight = map[string]any{}
	}
	for _, name := range names {
		if slices.Contains(chain, name) {
			cycle := append(append([]string{}, chain...), name)
			errs = append(errs, "apps cycle detected: "+strings.Join(cycle, " -> "))
			continue
		}
		doc, ok := c.Apps[name]
		if !ok {
			errs = append(errs, fmt.Sprintf("apps references %q, which is not an app", name))
			continue
		}
		resolved, rerrs := c.resolveDocBody(doc, name, append(append([]string{}, chain...), name), inputs)
		if len(rerrs) > 0 {
			errs = append(errs, rerrs...)
			continue
		}
		appPre, _ := resolved.Tree[sectionPreflight].(map[string]any)
		for checkName, check := range appPre {
			key := fmt.Sprintf("%s-%s", name, checkName)
			if _, exists := preflight[key]; exists {
				errs = append(errs, fmt.Sprintf("apps preflight key %q would overwrite an existing preflight check; rename one of the checks", key))
				continue
			}
			if checkName == checks.DataKeyVersion {
				if match, present := resolved.Tree[checks.CheckKeyVersionMatch]; present {
					if checkMap, ok := check.(map[string]any); ok {
						// Build a fresh map: the asserted value may be a nil map,
						// which maps.Clone would pass through and the write below
						// would panic on.
						withMatch := make(map[string]any, len(checkMap)+1)
						maps.Copy(withMatch, checkMap)
						withMatch[checks.CheckKeyVersionMatch] = match
						check = withMatch
					}
				}
			}
			// Cached app trees belong to this resolution pass. Each service owns
			// its attached check, including nested matcher and command values.
			preflight[key] = deepCopy(check)
		}
	}
	if len(preflight) > 0 {
		tree[sectionPreflight] = preflight
	}
	return errs
}

// catalogRegistry returns the registry that holds a given category's
// definitions (apps, libraries, patterns, else the catalog services).
func (c *Config) catalogRegistry(category string) map[string]*Document {
	_, registry := c.catalogSet(category)
	return registry
}

// ResolveCatalog expands a catalog definition from the registry for its category
// (service | app | library). It lets category-scoped listings (`apps`, `libs`,
// `services`) resolve a name in its own registry, since names may repeat across
// kinds.
func (c *Config) ResolveCatalog(category, name string) (Resolved, []string) {
	canonicalName, ok := c.CanonicalCatalogName(category, name)
	if !ok {
		return Resolved{Name: name}, []string{fmt.Sprintf(unknownCatalogFormat, category, name)}
	}
	doc := c.catalogRegistry(category)[canonicalName]
	if doc == nil {
		return Resolved{Name: name}, []string{fmt.Sprintf(unknownCatalogFormat, category, name)}
	}
	// Top level (catalog service / service): its apps: links start a fresh app
	// chain. The top-level name is a different namespace than apps, so a catalog service
	// linking an app of the same name is not a cycle.
	return c.resolveDocBody(doc, canonicalName, nil, c.newResolutionInputs())
}

// resolveDocBody expands doc's own body and its apps: links, threading appChain
// (the app names already being resolved on this path) so expandAppsChain can
// detect a cyclic apps: linkage instead of recursing into a stack overflow.
func (c *Config) resolveDocBody(doc *Document, name string, appChain []string, inputs resolutionInputs) (Resolved, []string) {
	cacheKey := strings.Join(appChain, "\x00")
	if cacheKey != "" {
		if cached, ok := inputs.appDocs[cacheKey]; ok {
			return cached.resolved, cached.errs
		}
	}
	body := stripMeta(doc.Body)
	if errs := serviceSectionErrors(body); len(errs) > 0 {
		return Resolved{Name: name}, errs
	}
	// An apps.local override merges `delete: true` into the app body; this is
	// the app's only merge point, as mergedService is for services.
	errs := namedEntryFlagErrors(body)
	applyDeletes(body)
	dropDisabledSelectors(body)
	body = pruneEnableIfMap(body, nil, inputs.backend)
	prepareExpansionInputs(body)
	vars, varErrs := c.expansionVariables(body, name, inputs)
	errs = append(errs, varErrs...)
	expanded, expErrs := expandTree(body, vars)
	errs = append(errs, expErrs...)
	apps := cfgval.StringList(expanded[keyApps])
	if doc.Kind == CategoryService {
		errs = append(errs, c.expandRestartOnChange(expanded)...)
	}
	errs = append(errs, c.expandAppsChain(expanded, appChain, inputs)...)
	errs = append(errs, expandPidfileSugar(expanded)...)
	errs = append(errs, c.expandServiceSugar(expanded)...)
	resolved := Resolved{Name: name, Tree: expanded, Apps: apps}
	if cacheKey != "" {
		inputs.appDocs[cacheKey] = appResolution{resolved: resolved, errs: errs}
	}
	return resolved, errs
}

// mergedService returns the merged-but-unexpanded body for a service, following
// its uses/clone layering. name must be canonical; chain tracks the active clone
// path for cycle detection.
func (c *Config) mergedService(name string, chain []string) (map[string]any, error) {
	if slices.Contains(chain, name) {
		cycle := append(append([]string{}, chain...), name)
		return nil, fmt.Errorf("clone cycle detected: %s", strings.Join(cycle, " -> "))
	}

	doc, ok := c.Services[name]
	if !ok {
		return nil, fmt.Errorf(unknownServiceFormat, name)
	}

	var merged map[string]any
	if clone := cfgval.String(doc.Body[keyClone]); clone != "" {
		// clone and uses are mutually exclusive: the clone branch ignores uses
		// entirely, so accepting both would silently drop the catalog service the author
		// asked to inherit. Surface it instead.
		if uses := cfgval.String(doc.Body[ServiceKeyUses]); uses != "" {
			return nil, fmt.Errorf("service %q sets both clone and uses, which are mutually exclusive", name)
		}
		canonicalClone, ok := c.CanonicalServiceName(clone)
		if !ok {
			return nil, fmt.Errorf(unknownServiceFormat, clone)
		}
		src, err := c.mergedService(canonicalClone, append(chain, name))
		if err != nil {
			return nil, err
		}
		// enabled switches one document's worker on or off; the daemon reads it
		// from that document, so a disabled source must not disable its clones.
		delete(src, keyEnabled)
		merged = src
	} else {
		merged = c.defaultsPerService()
		if uses := cfgval.String(doc.Body[ServiceKeyUses]); uses != "" {
			catalogName, ok := c.CanonicalCatalogName(CategoryService, uses)
			if !ok {
				return nil, fmt.Errorf("service %q uses unknown catalog service %q", name, uses)
			}
			base := c.CatalogServices[catalogName]
			if base == nil {
				return nil, fmt.Errorf("service %q uses catalog service %q with no document", name, catalogName)
			}
			merged = mergeMaps(merged, base.Body)
		}
	}

	merged = mergeDocument(merged, doc.Body)
	for key := range metaKeys {
		delete(merged, key)
	}
	applyDeletes(merged)
	return merged, nil
}

// defaultsPerService returns a fresh copy of global defaults that apply to
// services.
func (c *Config) defaultsPerService() map[string]any {
	out := map[string]any{}
	defaults := c.Global.Defaults()
	for _, key := range perServiceDefaults {
		if v, ok := defaults[key]; ok {
			out[key] = deepCopy(v)
		}
	}
	return out
}

func (c *Config) applyWatchDefaults(raw map[string]any) {
	inheritDryRun(c.Global.Defaults()[keyDryRun], raw)
}

// stripMeta returns a copy of a document body without the resolution-control
// keys (metaKeys: aliases/name/uses/clone), which are not part of the merged
// service.
func stripMeta(body map[string]any) map[string]any {
	out := make(map[string]any, len(body))
	for k, v := range body {
		if _, meta := metaKeys[k]; meta {
			continue
		}
		out[k] = deepCopy(v)
	}
	return out
}

// withoutMeta borrows nested values for read-only consumers and merge inputs.
// Callers that mutate nested values must use stripMeta instead.
func withoutMeta(body map[string]any) map[string]any {
	out := maps.Clone(body)
	for key := range metaKeys {
		delete(out, key)
	}
	return out
}
