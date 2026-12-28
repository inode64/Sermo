package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sermo/internal/cfgval"
	"sermo/internal/process"
	"slices"
	"strings"
)

// keyEnableIf is the per-entry gate key (and its label/path prefix in diagnostics).
const keyEnableIf = "enable_if"

const (
	enableIfEntryPathDepth = 2

	keyEnableIfFile     = "file"
	keyEnableIfKey      = "key"
	keyEnableIfContains = "contains"
	keyEnableIfEquals   = "equals"
	keyEnableIfMatches  = "matches"
	keyEnableIfInit     = "init"

	enableIfPredicateSummary = keyEnableIfContains + ", " + keyEnableIfEquals + " or " + keyEnableIfMatches
)

var (
	enableIfSections = set(sectionChecks, sectionPreflight, process.SectionProcesses, sectionWatches)
	enableIfKeys     = set(keyEnableIfFile, keyEnableIfKey, keyEnableIfContains, keyEnableIfEquals, keyEnableIfMatches, keyEnableIfInit)
)

func pruneEnableIf(v any, path []string, backend string) any {
	switch t := v.(type) {
	case map[string]any:
		return pruneEnableIfMap(t, path, backend)
	case []any:
		for i := range t {
			t[i] = pruneEnableIf(t[i], path, backend)
		}
		return t
	default:
		return t
	}
}

// pruneEnableIfMap consumes a private resolution tree. Callers must clone shared documents first.
func pruneEnableIfMap(tree map[string]any, path []string, backend string) map[string]any {
	out := tree
	for key, value := range tree {
		childPath := appendPath(path, key)
		if child, ok := value.(map[string]any); ok {
			if spec, has := child[keyEnableIf]; has {
				if !enableIfAllowedAt(childPath) {
					out[key] = pruneEnableIfMap(child, childPath, backend)
					continue
				}
				if !enableIfHolds(spec, backend) {
					delete(out, key)
					continue // predicate failed: drop the optional branch
				}
				delete(child, keyEnableIf)
				out[key] = pruneEnableIfMap(child, childPath, backend)
				continue
			}
		}
		out[key] = pruneEnableIf(value, childPath, backend)
	}
	return out
}

func appendPath(path []string, key string) []string {
	out := make([]string, 0, len(path)+1)
	out = append(out, path...)
	out = append(out, key)
	return out
}

func enableIfAllowedAt(path []string) bool {
	if len(path) != enableIfEntryPathDepth {
		return false
	}
	_, ok := enableIfSections[path[0]]
	return ok
}

func validateEnableIfTree(tree map[string]any, add addFunc) {
	walkEnableIf(tree, nil, add)
}

func walkEnableIf(v any, path []string, add addFunc) {
	switch t := v.(type) {
	case map[string]any:
		if spec, has := t[keyEnableIf]; has {
			label := strings.Join(path, ".")
			if label == "" {
				label = keyEnableIf
			}
			if !enableIfAllowedAt(path) {
				add("%s.enable_if is only supported on entries under checks, preflight, processes or watches", label)
			}
			validateEnableIfSpec(label+".enable_if", spec, add)
		}
		for key, child := range t {
			walkEnableIf(child, appendPath(path, key), add)
		}
	case []any:
		for i, child := range t {
			walkEnableIf(child, appendPath(path, fmt.Sprintf("[%d]", i)), add)
		}
	}
}

func validateEnableIfSpec(path string, spec any, add addFunc) {
	m, ok := spec.(map[string]any)
	if !ok {
		add(validationMappingFormat, path)
		return
	}
	for key := range unknownBlockKeys(m, enableIfKeys) {
		add("%s.%s is not supported; enable_if accepts init, file, key and one of %s", path, key, enableIfPredicateSummary)
	}
	if _, has := m[keyEnableIfInit]; has {
		validateEnableIfInit(path, m, add)
		if len(m) == 1 {
			return
		}
	}
	file := cfgval.String(m[keyEnableIfFile])
	if file == "" {
		add("%s.file is required", path)
	} else if !filepath.IsAbs(file) {
		add("%s.file %q must be absolute", path, file)
	}
	if cfgval.String(m[keyEnableIfKey]) == "" {
		add("%s.key is required", path)
	}
	// A service or app gate is evaluated before expansion and would compare the
	// reference itself; a host watch's is evaluated after it and has none left.
	for _, field := range []string{keyEnableIfFile, keyEnableIfKey, keyEnableIfContains, keyEnableIfEquals, keyEnableIfMatches} {
		if value := cfgval.String(m[field]); varRef.MatchString(value) {
			add("%s.%s %q uses a variable, but the gate is evaluated before variables are expanded; write the value itself", path, field, value)
		}
	}
	if predicates := validateEnableIfPredicates(path, m, add); predicates != 1 {
		add("%s must define exactly one of %s", path, enableIfPredicateSummary)
	}
}

// validateEnableIfInit checks the init-backend form: `enable_if: {init: openrc}`
// keeps the entry only on that init system. Beside a file predicate both must
// hold: a distro config file can exist under an init that never reads it, as
// Gentoo's /etc/conf.d/samba does on a systemd host.
func validateEnableIfInit(path string, m map[string]any, add addFunc) {
	switch cfgval.String(m[keyEnableIfInit]) {
	case backendSystemd, backendOpenRC:
	default:
		add("%s.init must be %s or %s", path, backendSystemd, backendOpenRC)
	}
}

func validateEnableIfPredicates(path string, m map[string]any, add addFunc) int {
	predicates := 0
	if _, has := m[keyEnableIfContains]; has {
		predicates++
		if cfgval.String(m[keyEnableIfContains]) == "" {
			add("%s.contains must be non-empty", path)
		}
	}
	if _, has := m[keyEnableIfEquals]; has {
		predicates++
	}
	if _, has := m[keyEnableIfMatches]; has {
		predicates++
		pat := cfgval.String(m[keyEnableIfMatches])
		if pat == "" {
			add("%s.matches must be non-empty", path)
		} else if _, err := regexp.Compile(pat); err != nil {
			add("%s.matches is not a valid regex: %v", path, err)
		}
	}
	return predicates
}

// enableIfHolds evaluates an enable_if predicate against a distro config file
// or the active init backend. It is fail-safe: a malformed spec, an unreadable
// file, or an absent key all yield false, so an optional component stays
// disabled unless explicitly turned on. Predicates: `contains` (substring),
// `equals` (exact), `matches` (regex), and `init` (active backend), which may
// stand alone or further narrow one of the others.
func enableIfHolds(spec any, backend string) bool {
	m, ok := spec.(map[string]any)
	if !ok {
		return false
	}
	valid := true
	validateEnableIfSpec(keyEnableIf, spec, func(string, ...any) {
		valid = false
	})
	if !valid {
		return false
	}
	if want, has := m[keyEnableIfInit]; has {
		if cfgval.String(want) != backend {
			return false
		}
		if len(m) == 1 {
			return true
		}
	}
	file, key := cfgval.String(m[keyEnableIfFile]), cfgval.String(m[keyEnableIfKey])
	val, ok := configKeyValue(file, key)
	if !ok {
		return false
	}
	return enableIfPredicateMatches(m, val)
}

func enableIfPredicateMatches(m map[string]any, val string) bool {
	if want := cfgval.String(m[keyEnableIfContains]); want != "" {
		return strings.Contains(val, want)
	}
	if want, has := m[keyEnableIfEquals]; has {
		return val == cfgval.String(want)
	}
	if pat := cfgval.String(m[keyEnableIfMatches]); pat != "" {
		return regexp.MustCompile(pat).MatchString(val)
	}
	return false
}

func containsEnableIf(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		if _, found := v[keyEnableIf]; found {
			return true
		}
		for _, child := range v {
			if containsEnableIf(child) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, containsEnableIf)
	}
	return false
}
