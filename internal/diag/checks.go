package diag

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/severity"
)

const (
	diagScopeServiceCheckFormat = "service %s check %s"
	diagScopeServiceWatchFormat = "service %s watch %s"
	diagScopeWatchPrefix        = "watch "
	diagMessagePathMissing      = "path %q does not exist"
)

// diagService diagnoses one service's per-check intervals and the host resources
// its checks and its own watches reference.
// Disabled services and ones with resolution errors (already reported by the
// config diagnostics) are skipped.
func diagService(b *builder, cfg *config.Config, name string, global time.Duration, host Host) {
	doc := cfg.Services[name]
	if doc == nil || cfgval.Disabled(doc.Body) {
		return
	}
	resolved, errs := cfg.Resolve(name)
	if len(errs) > 0 || resolved.Tree == nil {
		return
	}

	resolution := global
	if d := cfgval.Duration(resolved.Tree[config.EntryKeyInterval]); d > 0 {
		resolution = d
	}
	section, _ := resolved.Tree[config.SectionChecks].(map[string]any)
	for _, cn := range slices.Sorted(maps.Keys(section)) {
		entry, ok := section[cn].(map[string]any)
		if !ok {
			continue
		}
		scope := fmt.Sprintf(diagScopeServiceCheckFormat, name, cn)
		if d := cfgval.Duration(entry[config.EntryKeyInterval]); d > 0 {
			checkAlignment(b, scope, d, resolution)
		}
		diagCheckResources(b, scope, entry, host)
	}
	watches, _ := resolved.Tree[config.SectionWatches].(map[string]any)
	for _, wn := range slices.Sorted(maps.Keys(watches)) {
		diagWatch(b, fmt.Sprintf(diagScopeServiceWatchFormat, name, wn), watches[wn], host)
	}
}

// diagWatches diagnoses the host watches.
func diagWatches(b *builder, cfg *config.Config, host Host) {
	watches, _ := cfg.ResolveWatches()
	for _, name := range slices.Sorted(maps.Keys(watches)) {
		diagWatch(b, diagScopeWatchPrefix+name, watches[name], host)
	}
}

// diagWatch diagnoses the host resources of one watch, unless it is off. A watch
// runs at exactly its own interval, so there is no alignment to look at.
func diagWatch(b *builder, scope string, watch any, host Host) {
	entry, ok := watch.(map[string]any)
	if !ok || cfgval.Disabled(entry) || config.MonitorMode(entry) == config.MonitorDisabled {
		return
	}
	check, _ := entry[config.WatchKeyCheck].(map[string]any)
	diagCheckResources(b, scope, check, host)
}

// diagCheckResources flags host resources referenced by a check that do not
// exist on this host. Shared by service checks and watches.
func diagCheckResources(b *builder, scope string, entry map[string]any, host Host) {
	switch cfgval.AsString(entry[checks.CheckKeyType]) {
	case checks.CheckTypeStorage:
		diagStorageResources(b, scope, entry, host)
	case checks.CheckTypeCount:
		if p := cfgval.AsString(entry[checks.CheckKeyPath]); p != "" && !host.PathExists(p) {
			b.addf(severity.Warning, scope, "directory %q does not exist", p)
		}
	case checks.CheckTypeDiskIO:
		warnMissingKernelResource(b, scope, entry, checks.CheckKeyDevice, checks.SysBlockPath, "block device %q does not exist (no /sys/class/block entry)", host)
	case checks.CheckTypeHdparm, checks.CheckTypeSmart:
		if dev := cfgval.AsString(entry[checks.CheckKeyDevice]); dev != "" && !host.PathExists(dev) {
			b.addf(severity.Warning, scope, "device %q does not exist", dev)
		}
	case checks.CheckTypeRoute, checks.CheckTypeNet:
		warnMissingInterface(b, scope, entry, host)
	case checks.CheckTypeFile:
		diagFileResources(b, scope, entry, host)
	case checks.CheckTypePressure:
		warnMissingKernelResource(b, scope, entry, checks.CheckKeyResource, checks.ProcPressureRootPath, "kernel exposes no /proc/pressure/%s (CONFIG_PSI off?); this check will never fire", host)
	}
}

// warnMissingKernelResource reports a configured kernel resource that is not
// exposed below its expected procfs or sysfs directory.
func warnMissingKernelResource(b *builder, scope string, entry map[string]any, key, root, message string, host Host) {
	resource := cfgval.AsString(entry[key])
	if resource != "" && !host.PathExists(root+"/"+resource) {
		b.addf(severity.Warning, scope, message, resource)
	}
}

func warnMissingInterface(b *builder, scope string, entry map[string]any, host Host) {
	if iface := cfgval.AsString(entry[checks.CheckKeyInterface]); iface != "" && !host.InterfaceExists(iface) {
		b.addf(severity.Warning, scope, "network interface %q does not exist", iface)
	}
}

// diagFileResources flags the missing paths of a file watch.
func diagFileResources(b *builder, scope string, check map[string]any, host Host) {
	paths, err := config.FileWatchPaths(check)
	if err != nil {
		return // no list of paths: a service's file check, or an invalid watch the configuration diagnostics report
	}
	for _, path := range paths {
		if !host.PathExists(path) {
			b.addf(severity.Warning, scope, diagMessagePathMissing, path)
		}
	}
}

// diagStorageResources flags a storage check's path when it is missing, and a
// path whose current mount state contradicts its `mounted` condition.
func diagStorageResources(b *builder, scope string, fields map[string]any, host Host) {
	p := cfgval.AsString(fields[checks.CheckKeyPath])
	if p == "" {
		return
	}
	if !host.PathExists(p) {
		b.addf(severity.Warning, scope, diagMessagePathMissing, p)
		return
	}
	// `mounted` is the only mount condition (config validation rejects
	// fstype/device/options and a non-boolean value).
	want, ok := fields[checks.CheckKeyMounted].(bool)
	if !ok {
		return
	}
	mounted, err := host.IsMountPoint(p)
	switch {
	case err != nil:
		b.addf(severity.Warning, scope, "cannot tell whether %q is a mount point: %v", p, err)
	case want && !mounted:
		b.addf(severity.Warning, scope, "%q has mounted: true but is not currently a mount point", p)
	case !want && mounted:
		b.addf(severity.Warning, scope, "%q has mounted: false but is currently a mount point", p)
	}
}

// checkAlignment uses the same interval policy as scheduling and snapshot freshness.
func checkAlignment(b *builder, scope string, d, resolution time.Duration) {
	if _, warning := checks.ResolveInterval(d, resolution); warning != "" {
		b.addf(severity.Warning, scope, "%s", warning)
	}
}
