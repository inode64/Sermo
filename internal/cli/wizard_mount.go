package cli

import (
	"fmt"
	"path/filepath"

	"sermo/internal/assist"
	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
)

// writeWizardMounts renders generated mount watches under paths.watches.
func (a App) writeWizardMounts(p *assist.Prompt, opts options, globalPath string, cfg *config.Config, res assist.Result, env assist.Env) int {
	docs, err := watchDocsFromEntries(res.Mounts)
	if err != nil {
		return a.fail(opts, err.Error())
	}
	paths := map[string]string{}
	watches, _ := cfg.ResolveWatches()
	for name, doc := range docs {
		if _, dup := watches[name]; dup {
			return a.fail(opts, "watch "+name+" is already configured; not overwriting")
		}
		check, _ := doc[wizardFieldCheck].(map[string]any)
		path := filepath.Clean(cfgval.String(check[wizardFieldPath]))
		if path == "." || path == "" {
			return a.fail(opts, "mount "+name+" has no path; not writing")
		}
		if code := a.refuseConfiguredStoragePath(opts, cfg, path); code != exitSuccess {
			return code
		}
		if prev := paths[path]; prev != "" {
			return a.fail(opts, fmt.Sprintf("mount path %s selected more than once (%s and %s)", path, prev, name))
		}
		paths[path] = name
	}

	confirmed, code := a.confirmWizardDocs(
		p, opts, docs, "Generated mount watches", res.Summary, "mounts",
		"Write these mount watch files and enable them?",
		"Not written — paste the blocks above into files under a directory listed in paths.watches.",
	)
	if !confirmed {
		return code
	}

	targetDir := wizardMountTargetDir(globalPath)
	deletes, err := planStaleDeletes(p, targetDir, wizardNounMount, "mount watches", detectedTargetKeys(env, wizardAssistantMount), mountStaleFile)
	if err != nil {
		return a.fail(opts, err.Error())
	}
	return a.finishWizardWrite(opts, globalPath, "mount watch", deletes, docs, writeMountFiles)
}

// refuseConfiguredStoragePath reports the storage watch that already has path.
func (a App) refuseConfiguredStoragePath(opts options, cfg *config.Config, path string) int {
	existing, errs := cfg.StorageNameByPath(path)
	if existing != "" {
		return a.fail(opts, fmt.Sprintf("storage path %s is already configured by watch %s; not overwriting", path, existing))
	}
	// A watch that did not expand may already own path.
	if len(errs) > 0 {
		a.reportError(opts, fmt.Sprintf("cannot tell whether storage path %s is already configured; not writing", path))
		a.printIssues(opts, scopedIssues("watches", errs))
		return exitConfigInvalid
	}
	return exitSuccess
}

// finishWizardWrite runs the tail shared by writeWizardMounts and
// writeWizardServices: write the generated docs, delete any stale files and
// report both counts. noun labels the files in the user-facing messages
// ("mount watch", "service").
func (a App) finishWizardWrite(opts options, globalPath, noun string, deletes []string, docs map[string]map[string]any, writeFiles func(string, map[string]map[string]any) (string, int, error)) int {
	dir, written, err := writeFiles(globalPath, docs)
	if err != nil {
		return a.fail(opts, err.Error())
	}
	fmt.Fprintf(a.Stdout, "Wrote %d %s file(s) under %s. Run `sermoctl daemon reload` to apply.\n", written, noun, dir)
	return a.deleteStaleFiles(opts, "stale "+noun, deletes)
}

func wizardMountTargetDir(globalPath string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(globalPath)), mountsConfigDir)
}

func writeMountFiles(globalPath string, docs map[string]map[string]any) (string, int, error) {
	targetDir := wizardMountTargetDir(globalPath)
	files, _, err := writeConfigDocs(globalPath, watchesConfigDir, mountsConfigDir, targetDir, wizardNounWatch, docs)
	if err != nil {
		return "", 0, err
	}
	return targetDir, len(files), nil
}

func mountStaleFile(path string, detected map[string]bool) staleFile {
	target := mountFileTarget(path)
	if unprovenTarget(target) || detected[target] {
		return staleFile{}
	}
	return staleFile{path: path, label: path + " (" + target + ")"}
}

func mountFileTarget(path string) string {
	doc := readYAMLMap(path)
	if doc == nil {
		return ""
	}
	if kind, _ := doc[wizardFieldKind].(string); kind != "" && kind != wizardNounWatch {
		return ""
	}
	if _, ok := doc[config.StorageKeyMount].(map[string]any); !ok {
		return ""
	}
	check, _ := doc[wizardFieldCheck].(map[string]any)
	if cfgval.String(check[wizardFieldType]) != checks.CheckTypeStorage {
		return ""
	}
	target := cfgval.String(check[wizardFieldPath])
	if target == "" {
		return ""
	}
	return filepath.Clean(target)
}
