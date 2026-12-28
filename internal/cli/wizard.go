package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/goccy/go-yaml"

	"sermo/internal/assist"
	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/diag"
	"sermo/internal/dockerctl"
	"sermo/internal/hostfs"
	"sermo/internal/mountctl"
	"sermo/internal/mounts"
	"sermo/internal/volume"
)

const (
	networksConfigDir = config.WatchDirNetworks
	storagesConfigDir = config.WatchDirStorages
	mountsConfigDir   = config.WatchDirMounts
	watchesConfigDir  = config.WatchDirWatches

	yamlFileExt     = ".yml"
	yamlLongFileExt = ".yaml"

	wizardAssistantMount   = assist.AssistantNameMount
	wizardAssistantNet     = assist.AssistantNameNet
	wizardAssistantService = assist.AssistantNameService
	wizardAssistantUplink  = assist.AssistantNameUplink
	wizardAssistantVolume  = assist.AssistantNameVolume

	serviceFamilyDocker = dockerctl.ControlType
	serviceFamilyVM     = assist.AssistantNameVM

	loopbackIfaceName = "lo"

	wizardConfigDirMode  = 0o755
	wizardConfigFileMode = 0o644

	wizardNounMount   = wizardAssistantMount
	wizardNounService = wizardAssistantService
	wizardNounWatch   = config.WatchCategoryWatch

	wizardFieldCheck     = config.WatchKeyCheck
	wizardFieldInterface = checks.CheckKeyInterface
	wizardFieldKind      = config.EntryKeyKind
	wizardFieldName      = config.EntryKeyName
	wizardFieldPath      = config.EntryKeyPath
	wizardFieldRecursive = checks.CheckKeyRecursive
	wizardFieldType      = config.EntryKeyType

	serviceTargetSeparator = ":"
)

// runWizard drives the interactive assistant that generates target config.
// `sermoctl wizard [name]` runs the named assistant, or lists them to choose.
func (a App) runWizard(ctx context.Context, opts options) int {
	if len(opts.args) > 1 {
		return a.commandUsageError(commandWizard, "wizard accepts at most one assistant name")
	}
	if opts.json {
		if len(opts.args) != 1 || opts.args[0] != serviceFamilyDocker {
			return a.commandUsageError(commandWizard, "wizard --json requires the docker assistant")
		}
		return a.runDockerDiscovery(ctx, opts)
	}
	code, err := a.runWizardSession(ctx, opts)
	if err != nil {
		// Piped/truncated stdin: a prompt was still waiting when input ended.
		a.reportError(opts, "wizard aborted: "+err.Error())
		return exitUsage
	}
	return code
}

// runWizardSession is runWizard's prompt-driving body. assist.Recover turns an
// input EOF mid-prompt into ErrInputClosed so a truncated pipe aborts cleanly
// instead of re-prompting forever.
func (a App) runWizardSession(ctx context.Context, opts options) (code int, err error) {
	defer assist.Recover(&err)
	globalPath := opts.globalPath()
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code, nil
	}

	p := assist.NewPrompt(a.stdinReader(), a.Stdout)

	as, code := a.selectAssistant(p, opts)
	if as == nil {
		return code, nil
	}

	env := a.wizardEnv(ctx, opts, cfg)
	res, err := as.Run(p, env)
	if errors.Is(err, assist.ErrInputClosed) {
		// The assistants recover the mid-prompt EOF themselves; bubble it up to
		// runWizard's "wizard aborted" usage exit, same as an EOF outside Run.
		return 0, fmt.Errorf("wizard input closed: %w", err)
	}
	if err != nil {
		a.reportError(opts, err.Error())
		return exitRuntimeError, nil
	}
	if len(res.Services) > 0 {
		return a.writeWizardServices(p, opts, globalPath, cfg, res, env), nil
	}
	if len(res.Mounts) > 0 {
		return a.writeWizardMounts(p, opts, globalPath, cfg, res, env), nil
	}
	if len(res.Watches) == 0 {
		fmt.Fprintln(a.Stdout, "Nothing selected; no configuration generated.")
		return exitSuccess, nil
	}

	if code := a.refuseConfiguredWatches(opts, cfg, res.Watches); code != exitSuccess {
		return code, nil
	}
	data, err := renderWizardWatchPreview(res.Watches)
	if err != nil {
		a.reportError(opts, fmt.Sprintf("render config: %v", err))
		return exitRuntimeError, nil
	}
	fmt.Fprintf(a.Stdout, "\nGenerated configuration (%s):\n\n%s\n", res.Summary, data)

	if !p.Confirm("Merge this into "+globalPath+"?", false) {
		fmt.Fprintln(a.Stdout, "Not written — paste each block above into its own YAML file loaded from paths.watches.")
		return exitSuccess, nil
	}
	detected := detectedTargetKeys(env, as.Name())
	noun := wizardNounWatch
	stalePlan := interfaceStaleFile
	if as.Name() == wizardAssistantVolume {
		stalePlan = volumeStaleFile
	}
	_, targetDir := wizardTargetDir(globalPath, as.Name(), res.Watches)
	deletes, err := planStaleDeletes(p, targetDir, noun, "existing watch", detected, stalePlan)
	if err != nil {
		a.reportError(opts, err.Error())
		return exitRuntimeError, nil
	}
	merged, err := mergeWizardWatches(globalPath, as.Name(), res.Watches)
	if err != nil {
		a.reportError(opts, err.Error())
		return exitRuntimeError, nil
	}
	if merged.Backup != "" {
		fmt.Fprintf(a.Stdout, "Updated %s paths.%s (backup: %s).\n", globalPath, watchesConfigDir, merged.Backup)
	}
	fmt.Fprintf(a.Stdout, "Wrote %d %s file(s) under %s. Run `sermoctl daemon reload` to apply.\n", merged.Count, noun, merged.Dir)
	return a.deleteStaleFiles(opts, "existing "+noun, deletes), nil
}

func renderWizardWatchPreview(entries map[string]any) ([]byte, error) {
	docs, err := watchDocsFromEntries(entries)
	if err != nil {
		return nil, err
	}
	data, err := yaml.Marshal(docsPreview(docs))
	if err != nil {
		return nil, fmt.Errorf("marshal wizard preview: %w", err)
	}
	return data, nil
}

// selectAssistant resolves the assistant from the first positional argument, or
// asks the user to pick one. It returns a nil assistant with an exit code when
// it cannot proceed.
//
//nolint:ireturn // The wizard selects one registered Assistant implementation at runtime.
func (a App) selectAssistant(p *assist.Prompt, opts options) (assist.Assistant, int) {
	if name := opts.service(); name != "" {
		as, ok := assist.Lookup(name)
		if !ok {
			a.reportError(opts, fmt.Sprintf("unknown assistant %q", name))
			return nil, exitUsage
		}
		return as, exitSuccess
	}
	all := assist.Assistants()
	labels := make([]string, len(all))
	for i, as := range all {
		labels[i] = as.Title()
	}
	return all[p.Choose("Which kind of check do you want to add?", labels)], exitSuccess
}

// stdinReader returns the interactive input source, defaulting to os.Stdin
// when no seam is injected.
func (a App) stdinReader() io.Reader {
	if a.Stdin != nil {
		return a.Stdin
	}
	return os.Stdin
}

// wizardEnv builds the host facts an assistant needs. The wizardEnvFunc seam
// lets tests supply controlled volumes/interfaces.
func (a App) wizardEnv(ctx context.Context, opts options, cfg *config.Config) assist.Env {
	if a.wizardEnvFunc != nil {
		return a.wizardEnvFunc(cfg)
	}
	backend, detectErr := a.Detector.Detect(ctx, opts.backend)
	serviceNames, serviceUnits := configuredServiceTargets(cfg, backend)
	return assist.Env{
		Notifiers:     notifierNames(cfg),
		DefaultNotify: config.NotifyDefault(cfg.Global.Raw),
		Backend:       string(backend),
		Volumes:       listVolumes,
		Mounts:        listWizardMounts,
		Ifaces:        listIfaces,
		DefaultIfaces: defaultRouteIfaces(),
		ServiceNames:  serviceNames,
		ServiceUnits:  serviceUnits,
		CatalogServices: func() ([]assist.ServiceCandidate, error) {
			if detectErr != nil {
				return nil, fmt.Errorf("detect init system: %w", detectErr)
			}
			return listInstalledCatalogServices(ctx, cfg, backend, a.Runner, opts.timeout)
		},
		DockerContainers: func() ([]assist.DockerCandidate, error) {
			return listWizardDockerContainers(ctx, opts.timeout, a.Runner)
		},
		VMs: func() ([]assist.VMCandidate, error) {
			return listWizardVMs(ctx, opts.timeout)
		},
	}
}

// notifierNames returns the configured notifier names, sorted.
func notifierNames(cfg *config.Config) []string {
	return slices.Sorted(maps.Keys(cfg.Notifiers()))
}

func listVolumes() ([]assist.Volume, error) {
	return listVolumesFrom(nil)
}

func listVolumesFrom(source checks.MountSamplerFunc) ([]assist.Volume, error) {
	volumes, err := volume.List(source)
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	out := make([]assist.Volume, len(volumes))
	for i, m := range volumes {
		out[i] = assist.Volume{Mountpoint: m.MountPoint, FSType: m.FSType, Device: m.Device}
	}
	return out, nil
}

func listWizardMounts() ([]assist.MountCandidate, error) {
	entries, err := mountctl.FstabEntries(mountctl.DefaultFstabPath)
	if err != nil {
		return nil, fmt.Errorf("read fstab %s: %w", mountctl.DefaultFstabPath, err)
	}
	mounted := map[string]bool{}
	if active, err := checks.DefaultMounts(); err == nil {
		for _, m := range active {
			mounted[filepath.Clean(m.MountPoint)] = true
		}
	}
	seen := map[string]struct{}{}
	out := make([]assist.MountCandidate, 0, len(entries))
	for _, entry := range entries {
		path := filepath.Clean(entry.Path)
		if !filepath.IsAbs(path) {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, assist.MountCandidate{
			Path:    path,
			Source:  entry.Source,
			FSType:  entry.FSType,
			Mounted: mounted[path],
		})
	}
	slices.SortFunc(out, func(a, b assist.MountCandidate) int { return cmp.Compare(a.Path, b.Path) })
	return out, nil
}

func listIfaces() ([]assist.Iface, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return listIfacesFromSysfs(checks.SysfsNetClassPath)
	}
	out := make([]assist.Iface, 0, len(ifs))
	for _, in := range ifs {
		addrs, _ := in.Addrs()
		out = append(out, assist.Iface{
			Name:       in.Name,
			Up:         in.Flags&net.FlagUp != 0 && in.Flags&net.FlagRunning != 0,
			Loopback:   in.Flags&net.FlagLoopback != 0,
			HasAddress: ifaceHasUsableAddress(addrs),
		})
	}
	if !hasNonLoopbackIface(out) {
		if sysfs, err := listIfacesFromSysfs(checks.SysfsNetClassPath); err == nil && hasNonLoopbackIface(sysfs) {
			return sysfs, nil
		}
	}
	return out, nil
}

func hasNonLoopbackIface(ifaces []assist.Iface) bool {
	for _, iface := range ifaces {
		if !iface.Loopback {
			return true
		}
	}
	return false
}

func listIfacesFromSysfs(root string) ([]assist.Iface, error) {
	entries, err := hostfs.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read network sysfs %s: %w", root, err)
	}
	out := make([]assist.Iface, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		name := entry.Name()
		dir := filepath.Join(root, name)
		loopback := checks.SysfsIfaceFlags(dir)&checks.SysfsIfaceFlagLoopback != 0 || name == loopbackIfaceName
		out = append(out, assist.Iface{Name: name, Up: checks.SysfsIfaceUp(dir), Loopback: loopback})
	}
	slices.SortFunc(out, func(a, b assist.Iface) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

func defaultRouteIfaces() []string {
	seen := map[string]bool{}
	var out []string
	for _, family := range []string{checks.FamilyIPv4, checks.FamilyIPv6} {
		routes, err := checks.SampleRoutes(family)
		if err != nil {
			continue
		}
		for _, route := range routes {
			if route.Iface == "" || seen[route.Iface] {
				continue
			}
			seen[route.Iface] = true
			out = append(out, route.Iface)
		}
	}
	slices.Sort(out)
	return out
}

func ifaceHasUsableAddress(addrs []net.Addr) bool {
	for _, addr := range addrs {
		var ip net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		if ip.IsGlobalUnicast() {
			return true
		}
	}
	return false
}

type wizardMergeResult struct {
	Backup string
	Dir    string
	Count  int
}

// refuseConfiguredWatches reports the first entry that is already configured,
// by its name or as another storage watch of its path.
func (a App) refuseConfiguredWatches(opts options, cfg *config.Config, entries map[string]any) int {
	if err := ensureNoWatchCollisions(cfg, entries); err != nil {
		return a.fail(opts, err.Error())
	}
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry, _ := entries[name].(map[string]any)
		path := watchFileTarget(entry, wizardFieldPath, checks.CheckTypeStorage)
		if path == "" {
			continue
		}
		if code := a.refuseConfiguredStoragePath(opts, cfg, path); code != exitSuccess {
			return code
		}
	}
	return exitSuccess
}

func ensureNoWatchCollisions(cfg *config.Config, entries map[string]any) error {
	watches, _ := cfg.ResolveWatches()
	for name := range entries {
		if _, exists := watches[name]; exists {
			return fmt.Errorf("watch %q already exists in loaded config; not overwriting", name)
		}
	}
	return nil
}

// mergeWizardWatches writes one generated watch per YAML file under a classified
// directory loaded from paths.watches.
func mergeWizardWatches(path, wizard string, entries map[string]any) (wizardMergeResult, error) {
	relDir, targetDir := wizardTargetDir(path, wizard, entries)
	docs, err := watchDocsFromEntries(entries)
	if err != nil {
		return wizardMergeResult{}, err
	}
	files, bak, err := writeConfigDocs(path, watchesConfigDir, relDir, targetDir, wizardNounWatch, docs)
	if err != nil {
		return wizardMergeResult{}, err
	}
	return wizardMergeResult{Backup: bak, Dir: targetDir, Count: len(files)}, nil
}

func watchDocsFromEntries(entries map[string]any) (map[string]map[string]any, error) {
	out := make(map[string]map[string]any, len(entries))
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		doc, err := watchDocFromEntry(name, entries[name])
		if err != nil {
			return nil, err
		}
		out[name] = doc
	}
	return out, nil
}

func watchDocFromEntry(name string, raw any) (map[string]any, error) {
	entry, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("watch %q is not a mapping", name)
	}
	doc := make(map[string]any, len(entry)+1)
	maps.Copy(doc, entry)
	doc[wizardFieldName] = name
	return doc, nil
}

func wizardTargetDir(path, wizard string, entries map[string]any) (string, string) {
	dirName := wizardConfigDirName(wizard, entries)
	base := filepath.Dir(filepath.Clean(path))
	return dirName, filepath.Join(base, dirName)
}

func wizardConfigDirName(wizard string, entries map[string]any) string {
	if wizard == wizardAssistantVolume {
		return storagesConfigDir
	}
	dirName := ""
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		checkType := watchEntryCheckType(entries[name])
		if checkType == "" {
			continue
		}
		next := watchTypeDirName(checkType)
		if dirName == "" {
			dirName = next
			continue
		}
		if dirName != next {
			dirName = ""
			break
		}
	}
	if dirName == "" {
		dirName = watchesConfigDir
	}
	return dirName
}

func watchEntryCheckType(v any) string {
	entry, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	check, ok := entry[wizardFieldCheck].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := check[wizardFieldType].(string)
	return s
}

func watchTypeDirName(checkType string) string {
	switch strings.ToLower(checkType) {
	case wizardAssistantNet, config.WatchCategoryNetwork, checks.CheckTypeICMP:
		return networksConfigDir
	default:
		return watchesConfigDir
	}
}

// staleFile is a managed config file whose target is no longer detected on the
// host, offered for deletion by the wizard's cleanup step. label is the path plus a
// human hint (the watch names, or the catalog service a service uses).
type staleFile struct {
	path  string
	label string
}

type staleFilePlanner func(path string, detected map[string]bool) staleFile

// planStaleDeletes finds managed YAML files whose planner can prove their
// target is no longer detected, then delegates the interactive confirmation.
// Each wizard keeps its own target parser and stale policy; only filesystem
// traversal and operator prompts are shared. Empty detection never proposes
// deletion: the planner must have evidence that a target is absent.
func planStaleDeletes(p *assist.Prompt, dir, noun, directoryLabel string, detected map[string]bool, plan staleFilePlanner) ([]string, error) {
	if len(detected) == 0 {
		return nil, nil
	}
	entries, err := hostfs.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s directory %s: %w", directoryLabel, dir, err)
	}
	var stale []staleFile
	for _, entry := range entries {
		if entry.IsDir() || !isYAMLFile(entry.Name()) {
			continue
		}
		file := plan(filepath.Join(dir, entry.Name()), detected)
		if file.path != "" {
			stale = append(stale, file)
		}
	}
	return confirmStaleDeletes(p, dir, noun, stale), nil
}

func isYAMLFile(name string) bool {
	return strings.HasSuffix(name, yamlFileExt) || strings.HasSuffix(name, yamlLongFileExt)
}

// confirmStaleDeletes asks whether to review the stale files, then confirms each
// one, returning the paths the operator chose to delete. noun is the file kind
// ("watch" / "service") used in the prompts. With no stale files it asks nothing
// and returns nil. Shared by the watch and service cleanup planners.
func confirmStaleDeletes(p *assist.Prompt, dir, noun string, stale []staleFile) []string {
	if len(stale) == 0 {
		return nil
	}
	// Deleting config is destructive and detection can be incomplete, so both
	// questions default to no.
	if !p.Confirm(fmt.Sprintf("Found %d managed %s file(s) in %s whose target is no longer detected. Review them for deletion?", len(stale), noun, dir), false) {
		return nil
	}
	var deletes []string
	for _, f := range stale {
		if p.Confirm("Delete stale "+noun+" file "+f.label+"?", false) {
			deletes = append(deletes, f.path)
		}
	}
	return deletes
}

// detectedTargetKeys returns the set of host targets the wizard currently
// detects for an assistant, so the cleanup step can tell which managed files are
// orphaned. Keys mirror the targets of each wizard's planner: mountpoints for
// volume and mount, interface names for net/uplink and service target names for
// the service wizard. It reads from the same Env the assistant used, so tests control it.
func detectedTargetKeys(env assist.Env, wizard string) map[string]bool {
	keys := map[string]bool{}
	switch wizard {
	case wizardAssistantVolume:
		addDetectedTargetKeys(keys, env.Volumes, func(volume assist.Volume) string { return volume.Mountpoint })
	case wizardAssistantMount:
		addDetectedTargetKeys(keys, env.Mounts, func(mount assist.MountCandidate) string { return filepath.Clean(mount.Path) })
	case wizardAssistantNet, wizardAssistantUplink:
		addDetectedTargetKeys(keys, env.Ifaces, func(iface assist.Iface) string { return iface.Name })
	case wizardAssistantService:
		addDetectedServiceKeys(keys, wizardNounService, env.CatalogServices, func(service assist.ServiceCandidate) string { return service.Name })
		addDetectedServiceKeys(keys, serviceFamilyDocker, env.DockerContainers, func(container assist.DockerCandidate) string { return container.Container })
		addDetectedServiceKeys(keys, serviceFamilyVM, env.VMs, func(vm assist.VMCandidate) string { return vm.Domain })
	}
	return keys
}

func addDetectedTargetKeys[T any](keys map[string]bool, detect func() ([]T, error), target func(T) string) {
	if detect == nil {
		return
	}
	items, err := detect()
	if err != nil {
		return
	}
	for _, item := range items {
		keys[target(item)] = true
	}
}

func addDetectedServiceKeys[T any](keys map[string]bool, family string, detect func() ([]T, error), target func(T) string) {
	if detect == nil {
		return
	}
	items, err := detect()
	if err != nil || len(items) == 0 {
		return
	}
	keys[serviceDetectedFamilyKey(family)] = true
	for _, item := range items {
		keys[serviceTargetKey(family, target(item))] = true
	}
}

// volumeStaleFile offers a storage watch only once its path is gone from the
// host. Not being detected proves nothing by itself: the volume list leaves out
// tmpfs and nested bind mounts, and a storage watch may name a plain directory.
// A watch with a mount: block follows /etc/fstab, which only the mount wizard
// reads.
func volumeStaleFile(path string, detected map[string]bool) staleFile {
	doc := readYAMLMap(path)
	if _, fstabBacked := doc[config.StorageKeyMount]; fstabBacked {
		return staleFile{}
	}
	target := watchFileTarget(doc, wizardFieldPath, checks.CheckTypeStorage)
	if unprovenTarget(target) || detected[filepath.Clean(target)] || !pathGone(target) {
		return staleFile{}
	}
	return staleFile{path: path, label: path + " (" + target + ")"}
}

// interfaceStaleFile offers a watch of one of the types the net and uplink
// wizards bind to an interface. Any other check that names an interface watches
// something else through it, so a missing one is what it has to report. Detection
// lists names, so an interface selected by its IP or MAC proves nothing.
func interfaceStaleFile(path string, detected map[string]bool) staleFile {
	target := watchFileTarget(readYAMLMap(path), wizardFieldInterface, checks.CheckTypeNet, checks.CheckTypeRoute, checks.CheckTypeICMP)
	if unprovenTarget(target) || detected[target] || interfaceAddress(target) {
		return staleFile{}
	}
	return staleFile{path: path, label: path + " (" + target + ")"}
}

func interfaceAddress(id string) bool {
	_, err := net.ParseMAC(id)
	return err == nil || net.ParseIP(id) != nil
}

// watchFileTarget returns check.<key> of a watch whose check is one of types,
// or "" for any other document.
func watchFileTarget(doc map[string]any, key string, types ...string) string {
	check, _ := doc[wizardFieldCheck].(map[string]any)
	if !slices.Contains(types, cfgval.AsString(check[wizardFieldType])) {
		return ""
	}
	return cfgval.AsString(check[key])
}

// pathGone reports whether the host has no such path. A stat that fails for
// another reason, or hangs under a dead network mount, proves nothing.
func pathGone(path string) bool {
	return !diag.NewOSHost(defaultProbeCommandTimeout).PathExists(path)
}

// deleteStaleFiles deletes the files the operator chose. It runs once the
// generated files are written: a refused write must not cost a file.
func (a App) deleteStaleFiles(opts options, label string, files []string) int {
	for _, file := range files {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return a.fail(opts, fmt.Sprintf("delete %s file %s: %v", label, file, err))
		}
	}
	if len(files) > 0 {
		fmt.Fprintf(a.Stdout, "Deleted %d %s file(s).\n", len(files), label)
	}
	return exitSuccess
}

// confirmWizardDocs renders the generated documents and asks for the one
// explicit write confirmation shared by service and mount wizard output.
func (a App) confirmWizardDocs(p *assist.Prompt, opts options, docs map[string]map[string]any, heading, summary, renderLabel, question, declined string) (bool, int) {
	preview, err := yaml.Marshal(docsPreview(docs))
	if err != nil {
		return false, a.fail(opts, fmt.Sprintf("render %s: %v", renderLabel, err))
	}
	fmt.Fprintf(a.Stdout, "\n%s (%s):\n\n%s\n", heading, summary, preview)
	if p.Confirm(question, false) {
		return true, exitSuccess
	}
	fmt.Fprintln(a.Stdout, declined)
	return false, exitSuccess
}

func watchConfigFileName(name string) string {
	base := safeConfigPathName(name)
	if base == "" {
		base = wizardNounWatch
	}
	return base + yamlFileExt
}

type plannedConfigFile struct {
	path string
	data []byte
}

func planConfigFiles(targetDir, noun string, docs map[string]map[string]any) ([]plannedConfigFile, error) {
	files := make([]plannedConfigFile, 0, len(docs))
	plannedPaths := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(docs)) {
		file := filepath.Join(targetDir, watchConfigFileName(name))
		if previous, exists := plannedPaths[file]; exists {
			return nil, fmt.Errorf("%s files %q and %q both map to %s; not overwriting", noun, previous, name, file)
		}
		plannedPaths[file] = name
		if _, err := hostfs.Stat(file); err == nil {
			return nil, fmt.Errorf("%s file %s already exists; not overwriting", noun, file)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("stat %s: %w", file, err)
		}
		data, err := yaml.Marshal(docs[name])
		if err != nil {
			return nil, fmt.Errorf("render %s: %w", file, err)
		}
		files = append(files, plannedConfigFile{path: file, data: data})
	}
	return files, nil
}

func writeConfigDocs(globalPath, pathKey, relDir, targetDir, noun string, docs map[string]map[string]any) ([]plannedConfigFile, string, error) {
	files, err := planConfigFiles(targetDir, noun, docs)
	if err != nil {
		return nil, "", err
	}
	bak, err := ensureConfigPathDir(globalPath, pathKey, relDir, targetDir)
	if err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(targetDir, wizardConfigDirMode); err != nil { //nolint:gosec // G301: matches the 0755 config tree `make install` creates under SERMO_CONFDIR.
		return nil, "", fmt.Errorf("create %s: %w", targetDir, err)
	}
	for _, file := range files {
		if err := writeFileAtomic(file.path, file.data, wizardConfigFileMode); err != nil {
			return nil, "", err
		}
	}
	return files, bak, nil
}

// ensureConfigPathDir makes sure targetDir (whose path relative to the config
// dir is relDir) is listed in paths.<pathKey> of the global config, rewriting
// the file only when a change is needed. The original is first copied to a
// backup that never replaces an earlier one, and the new text replaces the
// config atomically, so an interrupted write cannot leave a truncated
// sermo.yml that sermod refuses to load. It returns the backup path written, or
// "" when paths.<pathKey> already covered it.
func ensureConfigPathDir(globalPath, pathKey, relDir, targetDir string) (string, error) {
	// Relative entries belong to the directory of the path the loader is given.
	base := filepath.Dir(filepath.Clean(globalPath))
	// Rewrite the file a symlinked sermo.yml points at, not the link itself.
	if resolved, err := filepath.EvalSymlinks(globalPath); err == nil {
		globalPath = resolved
	}
	orig, err := hostfs.ReadFile(globalPath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", globalPath, err)
	}
	var root map[string]any
	if err := yaml.Unmarshal(orig, &root); err != nil {
		return "", fmt.Errorf("parse %s: %w", globalPath, err)
	}
	if root == nil {
		root = map[string]any{}
	}
	if !ensureConfigPathList(root, base, pathKey, relDir, targetDir) {
		return "", nil
	}
	out, err := renderConfigPathAppend(orig, pathKey, relDir, root)
	if err != nil {
		return "", fmt.Errorf("render %s: %w", globalPath, err)
	}
	info, err := hostfs.Stat(globalPath)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", globalPath, err)
	}
	bak, err := writeConfigBackup(globalPath, orig, info.Mode().Perm())
	if err != nil {
		return "", err
	}
	if err := replaceFileAtomic(globalPath, out, info); err != nil {
		return "", err
	}
	return bak, nil
}

func ensureConfigPathList(root map[string]any, base, pathKey, relDir, targetDir string) bool {
	paths, _ := root[config.SectionPaths].(map[string]any)
	if paths == nil {
		paths = map[string]any{}
		root[config.SectionPaths] = paths
	}
	current := paths[pathKey]
	list, isList := current.([]any)
	if !isList && current != nil && current != "" {
		list = []any{current}
	}
	for _, item := range list {
		if configPathCovers(base, item, targetDir) {
			return false
		}
	}
	paths[pathKey] = append(list, relDir)
	return true
}

// configPathCovers reports whether a paths.* entry, a path string or a
// {path, recursive} mapping, already loads target. Listing a directory below a
// recursive entry again would load its files twice.
func configPathCovers(base string, item any, target string) bool {
	path := cfgval.AsString(item)
	recursive := false
	if spec, ok := item.(map[string]any); ok {
		path = cfgval.AsString(spec[wizardFieldPath])
		recursive = cfgval.Bool(spec[wizardFieldRecursive])
	}
	if path == "" {
		return false
	}
	normalize := func(path string) string {
		if !filepath.IsAbs(path) {
			path = filepath.Join(base, path)
		}
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		return filepath.Clean(path)
	}
	path, target = normalize(path), normalize(target)
	return path == target || recursive && mounts.PathUnder(target, path)
}

func safeConfigPathName(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(name) {
		ok := unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.'
		if ok {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-.")
}
