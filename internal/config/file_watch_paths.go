package config

import (
	"fmt"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
)

// FileWatchPaths returns the paths selected by a file watch.
func FileWatchPaths(check map[string]any) ([]string, error) {
	if _, present := check[checks.CheckKeyChecksum]; present && cfgval.Bool(check[checks.CheckKeyRecursive]) {
		return nil, fmt.Errorf("file %s requires explicit file paths without %s", checks.CheckKeyChecksum, checks.CheckKeyRecursive)
	}
	paths, hasPaths := check[checks.CheckKeyPaths]
	if !hasPaths {
		return nil, fmt.Errorf("file check %s is required", checks.CheckKeyPaths)
	}
	selected, err := cfgval.StrictStringArray(paths)
	if err != nil || len(selected) == 0 {
		return nil, fmt.Errorf("file check %s must be a non-empty list of strings", checks.CheckKeyPaths)
	}
	seen := make(map[string]struct{}, len(selected))
	for _, selectedPath := range selected {
		if selectedPath == "" {
			return nil, fmt.Errorf("file check %s must be a non-empty list of strings", checks.CheckKeyPaths)
		}
		if _, duplicate := seen[selectedPath]; duplicate {
			return nil, fmt.Errorf("file check %s must not contain duplicate path %q", checks.CheckKeyPaths, selectedPath)
		}
		seen[selectedPath] = struct{}{}
	}
	return selected, nil
}
