package config

import (
	"maps"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/dockerctl"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
	"sermo/internal/virt"
)

const (
	controlTypeSummary      = virt.ControlType + ", " + virt.NetworkControlType + ", " + dockerctl.ControlType
	dockerControlKeySummary = dockerctl.ControlKeyType + ", " +
		dockerctl.ControlKeySocket + ", " +
		dockerctl.ControlKeyHost + ", " +
		dockerctl.ControlKeyPort + ", " +
		dockerctl.ControlKeyTLS + ", " +
		dockerctl.ControlKeyContainer + ", " + dockerctl.ControlKeyCompose
	libvirtControlKeySummary = virt.ControlKeyType + ", " +
		virt.ControlKeyURI + ", " +
		virt.ControlKeyDomain + ", " +
		virt.ControlKeyUUID + ", " +
		virt.ControlKeySocket + ", " +
		virt.ControlKeyHost + ", " +
		virt.ControlKeyPort
	libvirtNetworkControlKeySummary = virt.ControlKeyType + ", " +
		virt.ControlKeyURI + ", " +
		virt.ControlKeyNetwork + ", " +
		virt.ControlKeySocket + ", " +
		virt.ControlKeyGuardSocket + ", " +
		virt.ControlKeyGuardURI + ", " +
		virt.ControlKeyHost + ", " +
		virt.ControlKeyPort + ", " +
		virt.ControlKeySkipWhenIdle
	processSelectorKeySummary = process.SelectorKeyExe + ", " +
		process.SelectorKeyCmd + ", " +
		process.SelectorKeyUser + ", " +
		process.SelectorKeyGroup + ", " +
		process.SelectorKeyDelegated + ", " + keyEnabled + " and " + keyEnableIf
)

var validMonitorModes = set(MonitorEnabled, MonitorDisabled, MonitorPrevious)

var validProcessSelectorKeys = set(
	process.SelectorKeyExe,
	process.SelectorKeyCmd,
	process.SelectorKeyUser,
	process.SelectorKeyGroup,
	process.SelectorKeyDelegated,
	keyDelete,
	keyEnabled,
	keyEnableIf,
)

// The keys each policy-like block of a service reads. An unread one is a typo
// that would leave the default in force: no max_actions, no keep_children.
var (
	policyKeys     = set(rules.PolicyKeyCooldown, rules.PolicyKeyMaxActions, rules.PolicyKeyMaxActionsWindow, rules.PolicyKeyBackoff)
	backoffKeys    = set(rules.BackoffKeyInitial, rules.BackoffKeyFactor, rules.BackoffKeyMax)
	reloadKeys     = set(ReloadKeyWhen, ReloadKeySignal, ReloadKeyCommand, reloadOnUpgrade)
	stopPolicyKeys = set(
		process.StopPolicyKeyGracefulTimeout, process.StopPolicyKeyTermTimeout, process.StopPolicyKeyKillTimeout,
		process.StopPolicyKeyForceKill, process.StopPolicyKeyKillOnlyIf, process.StopPolicyKeyKeepChildren,
		keyPidfileAbsent, keyFilesAbsent, keyCleanAfterStop, keyCleanOnStop,
	)
	killOnlyIfKeys      = set(process.StopPolicyKeyUsers, process.StopPolicyKeyExeAny)
	cleanOnStopKeys     = set(keyPath, keyRecursive)
	versionMonitorKeys  = set(ServiceMonitorKeyOnChange)
	configMonitorKeys   = set(ServiceMonitorKeyOnChange, checks.CheckKeyPath)
	monitorOnChangeKeys = set(rules.RuleFieldNotify, ServiceMonitorKeyLevel)
)

func validateMonitorMode(path string, mode any, add addFunc) {
	s, isStr := mode.(string)
	if _, ok := validMonitorModes[s]; !isStr || !ok {
		add(validationNotOneOfFormat, path, cfgval.String(mode), MonitorModeSummary)
	}
}

// validateServiceMonitors validates the per-service `version:`/`config:` monitor
// blocks: their `on_change.notify` selection must reference defined notifiers (or
// the `none` sentinel). The version/config commands themselves are reused from
// the catalog service (commands.version / preflight.config) and validated there.
func validateServiceMonitors(tree map[string]any, notifiers map[string]struct{}, add addFunc) {
	for _, key := range []string{ServiceMonitorKeyVersion, ServiceMonitorKeyConfig} {
		if tree[key] == nil { // null drops an inherited monitor
			continue
		}
		block := validateMappingSection(tree, key, add)
		allowed := configMonitorKeys
		if key == ServiceMonitorKeyVersion {
			allowed = versionMonitorKeys
		}
		rejectUnknownKeys(key, block, allowed, add)
		oc, present := block[ServiceMonitorKeyOnChange]
		if !present {
			continue
		}
		ocMap, ok := oc.(map[string]any)
		if !ok {
			add(validationMappingFormat, serviceMonitorOnChangePath(key))
			continue
		}
		rejectUnknownKeys(serviceMonitorOnChangePath(key), ocMap, monitorOnChangeKeys, add)
		if _, present := ocMap[rules.RuleFieldNotify]; present {
			validateNotifySelection(serviceMonitorOnChangeFieldPath(key, rules.RuleFieldNotify), ocMap[rules.RuleFieldNotify], notifiers, add)
		}
		// `level` selects version-change granularity and only applies to the
		// version monitor, which compares version_short at major/minor/patch.
		if lv, present := ocMap[ServiceMonitorKeyLevel]; present {
			if key != ServiceMonitorKeyVersion {
				add("%s is only supported for the version monitor", serviceMonitorOnChangeFieldPath(key, ServiceMonitorKeyLevel))
			} else if _, ok := checks.VersionLevel(cfgval.String(lv)); !ok {
				add(validationNotOneOfFormat, serviceMonitorOnChangeFieldPath(ServiceMonitorKeyVersion, ServiceMonitorKeyLevel), cfgval.String(lv), checks.VersionLevelSummary)
			}
		}
	}
}

// validateAllowDependencies checks the flag that lets a start or stop propagate
// through the init system's dependency graph.
func validateAllowDependencies(tree map[string]any, add addFunc) {
	v, present := tree[keyAllowDependencies]
	if !present {
		return
	}
	if _, ok := v.(bool); !ok {
		add(validationBooleanFormat, keyAllowDependencies)
	}
}

func validateStopPolicy(tree map[string]any, add addFunc) {
	if tree[process.SectionStopPolicy] == nil { // null drops an inherited policy
		return
	}
	sp := validateMappingSection(tree, process.SectionStopPolicy, add)
	if sp == nil {
		return
	}
	// kill_only_if authorizes a SIGKILL: an extra key would read as a limit on
	// it that nothing applies.
	killPath := process.StopPolicyFieldPath(process.StopPolicyKeyKillOnlyIf)
	killOnlyIf, ok := sp[process.StopPolicyKeyKillOnlyIf].(map[string]any)
	if !ok && sp[process.StopPolicyKeyKillOnlyIf] != nil {
		add(validationMappingFormat, killPath)
	}
	rejectUnknownKeys(killPath, killOnlyIf, killOnlyIfKeys, add)
	policy, warnings := process.ParseStopPolicy(tree)
	for _, warning := range warnings {
		add("%s", warning)
	}
	// keep_children spares every process that is not a principal, so the
	// principal must be named by an identity a stop can rely on; without one the
	// daemon itself could be mistaken for a kept child.
	if policy.KeepChildren && !hasStrictPrincipal(tree) {
		add("%s requires a non-delegated %s selector with exact exe and user to identify the principal processes",
			process.StopPolicyFieldPath(process.StopPolicyKeyKeepChildren), process.SectionProcesses)
	}
	// Stopped-state invariants (verified after a clean stop). clean_after_stop is
	// the master opt-in that enables deleting stale leftovers and the clean_on_stop
	// list; with it off the invariants are only verified and warned about.
	for _, b := range []string{keyPidfileAbsent, keyCleanAfterStop} {
		if v, present := sp[b]; present {
			if _, ok := v.(bool); !ok {
				add(validationBooleanLiteralFormat, process.StopPolicyFieldPath(b))
			}
		}
	}
	if v, present := sp[keyFilesAbsent]; present && !cfgval.IsNonEmptyStringList(v) {
		add("%s must be a non-empty list of paths/globs", stopPolicyPathFilesAbsent)
	}
	validateCleanOnStop(sp[keyCleanOnStop], add)
}

// protectedDirs are absolute paths that clean_on_stop must never delete
// recursively (the filesystem root and shallow system directories).
var protectedDirs = set("/", "/etc", "/usr", "/var", "/home", "/root", "/boot",
	"/bin", "/sbin", "/lib", "/lib32", "/lib64", "/proc", "/sys", "/dev", "/run",
	"/tmp", "/opt", "/srv", "/mnt", "/media", "/usr/bin", "/usr/sbin", "/usr/lib",
	"/usr/lib32", "/usr/lib64", "/usr/libexec", "/usr/share", "/usr/local", "/var/lib", "/var/log")

// validateCleanOnStop validates the clean_on_stop list: each entry is a path
// string or a {path, recursive} mapping; paths must be absolute, and a recursive
// entry must be a concrete (non-glob) path at least two levels deep and not a
// protected system directory.
func validateCleanOnStop(raw any, add addFunc) {
	if raw == nil {
		return
	}
	list, ok := raw.([]any)
	if !ok {
		add("%s must be a list", stopPolicyPathCleanOnStop)
		return
	}
	for i, item := range list {
		entryPath := stopPolicyCleanOnStopEntryPath(i)
		var path string
		var recursive bool
		switch e := item.(type) {
		case string:
			path = e
		case map[string]any:
			rejectUnknownKeys(entryPath, e, cleanOnStopKeys, add)
			path = cfgval.AsString(e[keyPath])
			if rawRecursive, present := e[keyRecursive]; present {
				var ok bool
				recursive, ok = rawRecursive.(bool)
				if !ok {
					add(validationBooleanFormat, entryPath+"."+keyRecursive)
				}
			}
		default:
			add("%s must be a path or a {path, recursive} mapping", entryPath)
			continue
		}
		if path == "" {
			add("%s has an empty path", entryPath)
			continue
		}
		if !filepath.IsAbs(path) {
			add(validationPathAbsoluteFormat, entryPath, path)
			continue
		}
		if recursive {
			// filepath.Clean also collapses ".." segments, so a path like
			// /var/log/../.. cannot sidestep the protected-dir check.
			clean := filepath.Clean(path)
			_, isProtected := protectedDirs[clean]
			if cfgval.IsGlobPattern(path) {
				add("%s recursive path %q must not be a glob", entryPath, path)
			} else if isProtected || pathDepth(clean) < 2 {
				add("%s refuses to recursively delete %q (root/shallow/system path)", entryPath, path)
			}
		}
	}
}

// pathDepth counts the path components below root of a filepath.Clean'ed
// absolute path ("/var/cache" -> 2, "/" -> 0).
func pathDepth(p string) int {
	if p == "/" {
		return 0
	}
	return strings.Count(p, "/")
}

func validateProcesses(tree map[string]any, add addFunc) {
	processes := validateMappingSection(tree, process.SectionProcesses, add)
	for _, name := range slices.Sorted(maps.Keys(processes)) {
		path := processEntryPath(name)
		entry, ok := processes[name].(map[string]any)
		if !ok {
			continue
		}
		for key := range unknownBlockKeys(entry, validProcessSelectorKeys) {
			add("%s.%s is not supported; processes entries accept %s", path, key, processSelectorKeySummary)
		}
	}
	for _, diagnostic := range process.ValidateSelectors(tree) {
		add("%s", diagnostic.String())
	}
}

func validatePidfiles(tree map[string]any, add addFunc) {
	pidfiles, ok := tree[process.ServiceKeyPidfiles].(map[string]any)
	if !ok {
		return
	}
	processes, _ := tree[process.SectionProcesses].(map[string]any)
	for _, role := range slices.Sorted(maps.Keys(pidfiles)) {
		path := pidfilesRolePath(role)
		entry, ok := processes[role].(map[string]any)
		if !ok {
			add("%s requires matching %s", path, processEntryPath(role))
			continue
		}
		if cfgval.String(entry[process.SelectorKeyExe]) == "" {
			add("%s requires %s for exact pidfile identity", path, processFieldPath(role, process.SelectorKeyExe))
		}
		if cfgval.String(entry[process.SelectorKeyUser]) == "" {
			add("%s requires %s for exact pidfile identity", path, processFieldPath(role, process.SelectorKeyUser))
		}
	}
}

func validatePolicyExtras(tree map[string]any, add addFunc) {
	policy := validateMappingSection(tree, sectionPolicy, add)
	rejectUnknownKeys(sectionPolicy, policy, policyKeys, add)
	if _, present := policy[rules.PolicyKeyMaxActions]; present {
		validatePositiveIntField(policy, rules.PolicyKeyMaxActions, policyPathMaxActions, add)
		if _, hasWindow := policy[rules.PolicyKeyMaxActionsWindow]; !hasWindow {
			add("%s requires %s", policyPathMaxActions, policyPathMaxActionsWindow)
		}
	}
	validatePositiveDurationField(policy, rules.PolicyKeyMaxActionsWindow, policyPathMaxActionsWindow, add)
	bo, ok := policy[rules.PolicyKeyBackoff].(map[string]any)
	if !ok && policy[rules.PolicyKeyBackoff] != nil { // null drops an inherited backoff
		add(validationMappingFormat, policyPathBackoff)
	}
	if ok {
		rejectUnknownKeys(policyPathBackoff, bo, backoffKeys, add)
		if raw, present := bo[rules.BackoffKeyFactor]; present {
			factor, valid := cfgval.Float(raw)
			if !valid || math.IsNaN(factor) || math.IsInf(factor, 0) {
				add("%s must be a finite number", policyPathBackoffFactor)
			}
		}
		initial, initialOK := cfgval.ParseDuration(bo[rules.BackoffKeyInitial])
		limit, limitOK := cfgval.ParseDuration(bo[rules.BackoffKeyMax])
		initialOK = initialOK && initial > 0
		limitOK = limitOK && limit > 0
		if !initialOK {
			add("%s must be a valid positive duration", policyPathBackoffInitial)
		}
		if !limitOK {
			add("%s must be a valid positive duration", policyPathBackoffMax)
		}
		// Only compare once both parse cleanly: otherwise a garbage initial
		// defaulting to 0 would let any max pass, and an omitted max would
		// report the misleading ">= initial" instead of its own parse error.
		if initialOK && limitOK {
			if limit < initial {
				add("%s must be >= initial", policyPathBackoffMax)
			}
		}
	}
}

func validateControl(tree map[string]any, add addFunc) {
	raw, present := tree[SectionControl]
	if !present {
		return
	}
	control, ok := raw.(map[string]any)
	if !ok {
		add("control must be a mapping")
		return
	}
	typ := cfgval.String(control[keyType])
	switch typ {
	case virt.ControlType:
		validateControlKeys(control, libvirtControlKeys, libvirtControlKeySummary, add)
		if _, _, err := virt.SpecFromTree(tree); err != nil {
			add("%s", err)
		}
	case virt.NetworkControlType:
		validateControlKeys(control, libvirtNetworkControlKeys, libvirtNetworkControlKeySummary, add)
		if _, _, err := virt.NetworkSpecFromTree(tree); err != nil {
			add("%s", err)
		}
	case dockerctl.ControlType:
		validateControlKeys(control, dockerControlKeys, dockerControlKeySummary, add)
		if _, _, err := dockerctl.SpecFromTree(tree); err != nil {
			add("%s", err)
		}
	default:
		add(validationNotOneOfFormat, controlPathType, typ, controlTypeSummary)
	}
}

func validateControlKeys(control map[string]any, allowed map[string]struct{}, labels string, add addFunc) {
	for key := range unknownBlockKeys(control, allowed) {
		add("control key %q is not one of %s", key, labels)
	}
}

// validateReload checks the optional `reload:` block: a native reload Sermo runs
// when the init backend cannot (`when: auto`) or instead of it (`when: always`).
// Exactly one of `signal` (a known signal name) or `command` (an array) is
// required; `when`, when present, must be `auto` or `always`. A signal reload
// for a backend without a MainPID source also needs top-level pidfile: plus a
// process selector with exact exe and user so the signal target can be verified
// before signaling.
func validateReload(tree map[string]any, backend string, add addFunc) {
	rejectUnknownKeys(sectionReload, SectionMap(tree, sectionReload), reloadKeys, add)
	spec, err := ParseReload(tree)
	if err != nil {
		add("%s", err)
		return
	}
	if !spec.HasSignal || !reloadSignalNeedsPidfileIdentity(tree, backend) {
		return
	}
	if len(cfgval.StringList(tree[process.ServiceKeyPidfile])) == 0 {
		add("%s requires top-level pidfile: when the service runs on OpenRC (no MainPID)", reloadPathSignal)
	}
	// Only a strict principal (not delegated, exact exe and user) can verify
	// the pidfile PID; a delegated selector is never signalled.
	if !hasStrictPrincipal(tree) {
		add("%s requires a processes selector with both exe and user so the pidfile PID can be verified before signaling", reloadPathSignal)
	}
}

// reloadSignalNeedsPidfileIdentity reports whether a signal-based reload
// requires pidfile-identity verification: OpenRC-capable or backend-neutral
// services need it because OpenRC has no MainPID source. Systemd-only services
// can rely on the backend MainPID path instead.
func reloadSignalNeedsPidfileIdentity(tree map[string]any, backend string) bool {
	svc, ok := tree[ServiceKeyService].(map[string]any)
	if !ok {
		return backend == backendOpenRC
	}
	_, hasSystemd := svc[backendSystemd]
	_, hasOpenrc := svc[backendOpenRC]
	if backend == backendOpenRC {
		return hasOpenrc || !hasSystemd
	}
	return hasOpenrc && !hasSystemd
}

// validateCommands checks the optional `commands` section: each entry uses array
// form with an optional valid duration timeout and output expectations.
// Reserved names are consumed by features — `health`, `version`
// and `version_short` by the apps listings, and `version` by the
// version.on_change monitor; any other entry is informational.
func validateCommands(tree map[string]any, add addFunc) {
	commands := validateMappingSection(tree, sectionCommands, add)
	for _, name := range slices.Sorted(maps.Keys(commands)) {
		path := sectionCommands + "." + name
		entry, ok := commands[name].(map[string]any)
		if !ok {
			add(validationMappingFormat, path)
			continue
		}
		validateCommandFields(path, entry, false, add)
		if v, present := entry[checks.CheckKeyTimeout]; present && !isPositiveDuration(cfgval.String(v)) {
			add("%s timeout %q must be a valid positive duration", path, cfgval.String(v))
		}
	}
}

// validateServiceField checks the `service` field: a scalar unit name or a
// per-init map of systemd/openrc candidate lists.
func validateServiceField(tree map[string]any, add addFunc) {
	s, present := tree[ServiceKeyService]
	if !present {
		return
	}
	switch v := s.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			add("service must not be empty")
		} else {
			// A scalar names the unit on every init, OpenRC included.
			validateOpenRCUnitName(ServiceKeyService, v, add)
		}
	case map[string]any:
		if len(v) == 0 {
			add("service map must define systemd and/or openrc")
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			switch k {
			case backendSystemd, backendOpenRC:
				if !cfgval.IsNonEmptyStringArray(v[k]) {
					add("%s must be a non-empty list", serviceBackendPath(k))
				}
				if k == backendOpenRC {
					for _, unit := range cfgval.StringList(v[k]) {
						validateOpenRCUnitName(serviceBackendPath(k), unit, add)
					}
				}
			default:
				add("service key %q is not one of %s", k, initBackendSummary)
			}
		}
	default:
		add("service must be a unit name or a per-init map (systemd/openrc)")
	}
}

// validateOpenRCUnitName rejects a unit rc-service would resolve outside
// /etc/init.d: an absolute path, a traversal or more than one component.
func validateOpenRCUnitName(path, unit string, add addFunc) {
	if !servicemgr.ValidOpenRCUnit(unit) {
		add("%s unit %q must be a single init script name, without path separators or traversal", path, unit)
	}
}

// validateAlsoService checks the `also_service` field: a per-init map of
// systemd/openrc unit lists (auxiliary units acted on with the primary). Units
// must be non-empty and must not repeat the primary `service` unit for that
// backend (a self-reference).
func validateAlsoService(name string, tree map[string]any, add addFunc) {
	a, present := tree[ServiceKeyAlsoService]
	if !present {
		return
	}
	m, ok := a.(map[string]any)
	if !ok {
		add("also_service must be a per-init map (systemd/openrc)")
		return
	}
	// External control targets never fall back to the service name as an init unit.
	if _, external := tree[SectionControl]; external {
		name = ""
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if k != backendSystemd && k != backendOpenRC {
			add("also_service key %q is not one of %s", k, initBackendSummary)
			continue
		}
		entries, ok := m[k].([]any)
		if !ok || len(entries) == 0 {
			add("%s must be a non-empty list", alsoServiceBackendPath(k))
		}
		for _, entry := range entries {
			validateAuxiliaryEntry(alsoServiceBackendPath(k), entry, add)
		}
		backend := servicemgr.Backend(k)
		candidates, _ := ServiceCandidates(tree, k, name)
		primary := map[string]bool{}
		for _, candidate := range candidates {
			if candidate != "" {
				primary[servicemgr.NormalizeUnit(backend, candidate)] = true
			}
		}
		for _, auxiliary := range AdditionalUnits(tree, k) {
			u := auxiliary.Unit
			if strings.TrimSpace(u) == "" {
				add("%s contains an empty unit", alsoServiceBackendPath(k))
			} else if k == backendOpenRC {
				validateOpenRCUnitName(alsoServiceBackendPath(k), u, add)
			}
			if primary[servicemgr.NormalizeUnit(backend, u)] {
				add("%s lists %q, which is the primary service unit", alsoServiceBackendPath(k), u)
			}
		}
	}
}

func validateAuxiliaryEntry(path string, entry any, add addFunc) {
	if _, ok := entry.(string); ok {
		return
	}
	fields, ok := entry.(map[string]any)
	if !ok {
		add("%s must be a non-empty list of units or unit mappings", path)
		return
	}
	if unit, ok := fields[AuxiliaryKeyUnit].(string); !ok || strings.TrimSpace(unit) == "" {
		add("%s.unit must be a non-empty string", path)
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
		switch key {
		case AuxiliaryKeyUnit:
		case AuxiliaryKeyOptional, AuxiliaryKeyStartAfterPrimary:
			if _, ok := value.(bool); !ok {
				add(validationBooleanFormat, path+"."+key)
			}
		default:
			add("%s has unknown key %q", path, key)
		}
	}
}

// validateCascade checks `also_apply`: each entry must be a known service and not
// the service itself. Targets receive the same action via their own operation.
func validateCascade(name string, tree map[string]any, services map[string]struct{}, add addFunc) {
	targets, err := cfgval.StrictStringList(tree[ServiceKeyAlsoApply])
	if err != nil {
		add(validationStringListFormat, ServiceKeyAlsoApply)
		return
	}
	for _, target := range targets {
		if target == name {
			add("also_apply lists %q, the service itself", target)
			continue
		}
		if _, ok := services[target]; !ok {
			add("also_apply references %q, which is not a configured service", target)
		}
	}
}

// buttonName confines a button key to what can ride a URL path segment and a
// DOM attribute without escaping ambiguity.
var buttonName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// validateButtons validates the per-service operator-button block: each entry
// is a named command the dashboard offers as an explicit admin action, so the
// name must be URL-safe, the command a non-empty argv array and the timeout,
// when given, a positive duration.
func validateButtons(tree map[string]any, add addFunc) {
	section := validateMappingSection(tree, sectionButtons, add)
	for _, name := range slices.Sorted(maps.Keys(section)) {
		path := sectionButtons + "." + name
		if !buttonName.MatchString(name) {
			add("%s: button names use lowercase letters, digits, '-' and '_'", path)
		}
		entry, ok := section[name].(map[string]any)
		if !ok {
			add(validationMappingFormat, path)
			continue
		}
		rejectUnknownKeys(path, entry, buttonKeys, add)
		if !cfgval.IsNonEmptyStringArray(entry[ButtonKeyCommand]) {
			add("%s.%s must be a non-empty array", path, ButtonKeyCommand)
		}
		if v, present := entry[ButtonKeyLabel]; present && cfgval.String(v) == "" {
			add("%s.%s must be a non-empty string", path, ButtonKeyLabel)
		}
		validatePositiveDurationField(entry, ButtonKeyTimeout, path+"."+ButtonKeyTimeout, add)
	}
}

var libvirtControlKeys = set(virt.ControlKeyType, virt.ControlKeyURI, virt.ControlKeyDomain, virt.ControlKeyUUID, virt.ControlKeySocket, virt.ControlKeyHost, virt.ControlKeyPort)
var libvirtNetworkControlKeys = set(virt.ControlKeyType, virt.ControlKeyURI, virt.ControlKeyNetwork, virt.ControlKeySocket, virt.ControlKeyGuardSocket, virt.ControlKeyGuardURI, virt.ControlKeyHost, virt.ControlKeyPort, virt.ControlKeySkipWhenIdle)
var dockerControlKeys = set(dockerctl.ControlKeyType, dockerctl.ControlKeySocket, dockerctl.ControlKeyHost, dockerctl.ControlKeyPort, dockerctl.ControlKeyTLS, dockerctl.ControlKeyContainer, dockerctl.ControlKeyCompose)
var buttonKeys = set(ButtonKeyLabel, ButtonKeyCommand, ButtonKeyTimeout)

func hasStrictPrincipal(tree map[string]any) bool {
	selectors, _ := process.ParseSelectors(tree)
	return process.HasStrictPrincipal(selectors)
}
