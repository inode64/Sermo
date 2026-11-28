package config

import (
	"errors"
	"fmt"
	"strings"

	"sermo/internal/checks"
	"sermo/internal/hostfs"
)

// osMarker is the built-in ${os} reference, substituted with the detected OS id
// (os-release ID: gentoo, debian, ubuntu, ...).
const osMarker = "${os}"

const keyOSDefault = SelectionKeywordDefault

const (
	osReleaseEtcPath = "/etc/os-release"
	osReleaseUsrPath = "/usr/lib/os-release"
	osReleaseTrimSet = `"'`
	// OSReleaseKeyID is the os-release distribution id `os:` selectors match.
	OSReleaseKeyID = "ID"
	// OSReleaseKeyPrettyName is the os-release label the dashboard shows.
	OSReleaseKeyPrettyName = "PRETTY_NAME"
)

// detectedOS holds the OS id used for ${os} and `os:` selectors. Resolved once at
// package load; tests may override it before calling Load.
var detectedOS = detectOS()

func detectOS() string {
	if v := envOverride(envOSOverride); v != "" {
		return strings.ToLower(v)
	}
	if id := OSReleaseValue(OSReleaseKeyID); id != "" {
		return strings.ToLower(id)
	}
	return "linux"
}

// OSReleasePaths returns the os-release files checked in priority order.
func OSReleasePaths() []string {
	return []string{osReleaseEtcPath, osReleaseUsrPath}
}

// OSReleaseValue returns the unquoted value of key from the first os-release
// file in OSReleasePaths that sets it non-empty, or "".
func OSReleaseValue(key string) string {
	for _, path := range OSReleasePaths() {
		if data, err := hostfs.ReadFile(path); err == nil {
			if v := ParseOSReleaseValue(data, key); v != "" {
				return v
			}
		}
	}
	return ""
}

// ParseOSReleaseValue extracts the unquoted value of key from os-release
// content, or "" when it is absent or empty.
func ParseOSReleaseValue(data []byte, key string) string {
	prefix := key + "="
	for line := range strings.SplitSeq(string(data), configLineSeparator) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			if v = strings.Trim(v, osReleaseTrimSet); v != "" {
				return v
			}
		}
	}
	return ""
}

// collapseDocumentOS collapses every `os:` selector in one document's body. It
// is shared by the load-time pass over c.docs and by the local-override pass,
// whose documents are deliberately not in c.docs but must be prepared the same
// way before they merge.
func collapseDocumentOS(doc *Document) error {
	body, err := collapseOS(doc.Body, detectedOS)
	if err != nil {
		return fmt.Errorf("collapse os selector in %s: %w", doc.Path, err)
	}
	selected, ok := body.(map[string]any)
	if !ok {
		return fmt.Errorf("collapse os selector in %s: document must resolve to a mapping", doc.Path)
	}
	doc.Body = selected
	return nil
}

// applyOSSelectors collapses every `os:` selector block in every loaded document.
// An `os:` key holding a map of os-id -> block selects the branch for the detected
// OS (or a `default` branch), merges it into the surrounding map, and discards the
// rest. It works at any depth — service, checks, processes, policy, ... — and runs
// at load, before resolution.
func (c *Config) applyOSSelectors() error {
	for _, doc := range c.docs {
		if err := collapseDocumentOS(doc); err != nil {
			return err
		}
	}
	// Watch documents and notifier fragments were folded into Global.Raw after
	// loadGlobal collapsed sermo.yml, and they are not in c.docs.
	if c.Global.Raw != nil {
		raw, err := collapseOS(c.Global.Raw, detectedOS)
		if err != nil {
			return fmt.Errorf("collapse os selector in global config: %w", err)
		}
		selected, ok := raw.(map[string]any)
		if !ok {
			return errors.New("collapse os selector in global config: document must resolve to a mapping")
		}
		c.Global.Raw = selected
	}
	return nil
}

func collapseOS(v any, osID string) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		return collapseOSMap(t, osID)
	case []any:
		return collapseOSList(t, osID)
	default:
		return t, nil
	}
}

func collapseOSMap(values map[string]any, osID string) (any, error) {
	out, selector, err := collapseOSMapEntries(values, osID)
	if err != nil || selector == nil {
		return out, err
	}
	branch := selectOSBranch(selector, osID)
	if branch == nil {
		return out, nil
	}
	if selected, ok := branch.(map[string]any); ok {
		return mergeOSMapBranch(out, selected, osID)
	}
	if len(out) == 0 {
		// A list/scalar branch (e.g. os-specific pidfile path candidates) replaces
		// the value when `os:` is the only key.
		return collapseOS(branch, osID)
	}
	return out, nil
}

func collapseOSMapEntries(values map[string]any, osID string) (map[string]any, map[string]any, error) {
	out := make(map[string]any, len(values))
	var selector map[string]any
	for key, value := range values {
		if key == keyOS {
			if selected, ok := value.(map[string]any); ok && !isComparison(selected) {
				selector = selected
				continue
			}
		}
		collapsed, err := collapseOS(value, osID)
		if err != nil {
			return nil, nil, err
		}
		out[key] = collapsed
	}
	return out, selector, nil
}

// isComparison reports whether an `os:` mapping is an {op, value} assertion on
// a data field named os (a probe's expect, an expect_json path) rather than a
// selector: no OS id is op or value, and collapsing it would drop the assertion.
func isComparison(m map[string]any) bool {
	_, hasOp := m[checks.CheckKeyOp]
	_, hasValue := m[checks.CheckKeyValue]
	return hasOp || hasValue
}

func mergeOSMapBranch(out, branch map[string]any, osID string) (map[string]any, error) {
	collapsed, err := collapseOS(branch, osID)
	if err != nil {
		return nil, err
	}
	selected, ok := collapsed.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("os branch %q must resolve to a mapping when merged", osID)
	}
	return mergeMaps(out, selected), nil
}

func collapseOSList(values []any, osID string) ([]any, error) {
	out := make([]any, len(values))
	for i, value := range values {
		collapsed, err := collapseOS(value, osID)
		if err != nil {
			return nil, err
		}
		out[i] = collapsed
	}
	return out, nil
}

// selectOSBranch returns the branch for osID, else a `default` branch, else nil.
// The branch may be a map (merged into the parent) or a list/scalar (which
// replaces the parent value when `os:` is the only key).
func selectOSBranch(selector map[string]any, osID string) any {
	if b, ok := selector[osID]; ok {
		return b
	}
	if b, ok := selector[keyOSDefault]; ok {
		return b
	}
	return nil
}
