package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"sermo/internal/assist"
	"sermo/internal/cfgval"
	"sermo/internal/config"
	"sermo/internal/dockerctl"
	"sermo/internal/execx"
	"sermo/internal/hostfs"
	"sermo/internal/procnet"
	"sermo/internal/servicemgr"
	"sermo/internal/strutil"
	"sermo/internal/virt"
)

// listInstalledCatalogServices returns active service targets for the wizard:
// catalog services whose init unit exists, plus active backend units not backed by the
// catalog. Catalog candidates keep their resolved unit/status/default port and
// config-file hints; generic candidates write self-contained check-only service
// watches.
func listInstalledCatalogServices(ctx context.Context, cfg *config.Config, backend servicemgr.Backend, runner execx.Runner, timeout time.Duration) ([]assist.ServiceCandidate, error) {
	resolver := servicemgr.NewUnitResolver()
	resolver.Runner = runner
	resolver.Timeout = timeout
	manager, _ := servicemgr.NewManager(backend)
	catalogUnits := map[string]struct{}{}
	var out []assist.ServiceCandidate
	for _, name := range cfg.CatalogNamesInCategory(config.CategoryService) {
		resolved, errs := cfg.ResolveCatalog(config.CategoryService, name)
		if len(errs) > 0 || resolved.Tree == nil {
			continue
		}
		candidates, _ := config.ServiceCandidates(resolved.Tree, string(backend), name)
		addWizardCatalogUnits(catalogUnits, backend, candidates...)
		unit, status, err := resolveWizardServiceUnit(ctx, resolver, manager, backend, candidates)
		if err != nil {
			continue // not installed on this backend
		}
		addWizardCatalogUnits(catalogUnits, backend, unit)
		c := assist.ServiceCandidate{
			Name:        name,
			Title:       serviceTitle(resolved.Tree, name),
			Unit:        unit,
			Status:      string(status),
			UnitPresent: true,
			Port:        servicePort(resolved.Tree),
			ConfigPaths: existingConfigFiles(resolved.Tree),
		}
		if name == "ceph-mon" {
			if host, port := detectCephMonEndpoint(ctx, runner, timeout, unit); host != "" && port > 0 {
				c.Variables = map[string]any{config.VariableKeyHost: host, config.VariableKeyPort: port}
				c.Port = port
			}
		}
		// Best-effort PID source for the wizard's pidfile/command_match question.
		proc := servicemgr.DetectProcInfo(ctx, runner, nil, backend, unit)
		c.Pidfile, c.Exe, c.Cmd, c.User = proc.Pidfile, proc.Exe, proc.Cmd, proc.User
		if c.Port > 0 {
			sample := portListeners(c.Port, serviceHasVariable(resolved.Tree, config.VariableKeyHost), procSocketTables())
			c.PortListening = sample.listening
			if host, ok := specificListenerHost(sample.hosts); ok {
				mergeCandidateVariables(&c, map[string]any{config.VariableKeyHost: host})
			}
		}
		out = append(out, c)
	}

	units, err := servicemgr.ListActiveUnits(ctx, backend, runner, timeout)
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("query the init system: %w", err)
	}
	for _, unit := range units {
		if wizardUnitKnown(catalogUnits, backend, unit) {
			continue
		}
		name := wizardServiceNameForUnit(backend, unit)
		if name == "" {
			continue
		}
		c := assist.ServiceCandidate{
			Name:        name,
			Title:       name,
			Unit:        unit,
			Status:      string(servicemgr.StatusActive),
			Generic:     true,
			UnitPresent: true,
		}
		proc := servicemgr.DetectProcInfo(ctx, runner, nil, backend, unit)
		c.Pidfile, c.Exe, c.Cmd, c.User = proc.Pidfile, proc.Exe, proc.Cmd, proc.User
		out = append(out, c)
		addWizardCatalogUnits(catalogUnits, backend, unit)
	}
	slices.SortFunc(out, func(a, b assist.ServiceCandidate) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

func addWizardCatalogUnits(keys map[string]struct{}, backend servicemgr.Backend, units ...string) {
	for _, unit := range units {
		unit = strings.TrimSpace(unit)
		if unit == "" {
			continue
		}
		keys[unit] = struct{}{}
		if backend == servicemgr.BackendSystemd {
			if !strings.Contains(unit, ".") {
				keys[unit+servicemgr.SystemdServiceSuffix] = struct{}{}
			}
			if name, ok := strings.CutSuffix(unit, servicemgr.SystemdServiceSuffix); ok {
				keys[name] = struct{}{}
			}
		}
	}
}

func wizardUnitKnown(keys map[string]struct{}, backend servicemgr.Backend, unit string) bool {
	unit = strings.TrimSpace(unit)
	if unit == "" {
		return true
	}
	if _, ok := keys[unit]; ok {
		return true
	}
	if backend == servicemgr.BackendSystemd {
		if before, ok := strings.CutSuffix(unit, servicemgr.SystemdServiceSuffix); ok {
			_, ok := keys[before]
			return ok
		}
		_, ok := keys[unit+servicemgr.SystemdServiceSuffix]
		return ok
	}
	return false
}

func wizardServiceNameForUnit(backend servicemgr.Backend, unit string) string {
	name := strings.TrimSpace(unit)
	if backend == servicemgr.BackendSystemd {
		name = strings.TrimSuffix(name, servicemgr.SystemdServiceSuffix)
	}
	return name
}

func resolveWizardServiceUnit(ctx context.Context, resolver servicemgr.UnitResolver, manager servicemgr.Manager, backend servicemgr.Backend, candidates []string) (string, servicemgr.Status, error) {
	var firstUnit string
	firstStatus := servicemgr.StatusUnknown
	for _, candidate := range candidates {
		unit, err := resolver.Resolve(ctx, backend, []string{candidate}, false)
		if err != nil {
			continue
		}
		status := serviceUnitStatus(ctx, manager, unit, resolver.Timeout)
		if firstUnit == "" {
			firstUnit, firstStatus = unit, status
		}
		if status == servicemgr.StatusActive {
			return unit, status, nil
		}
	}
	if firstUnit != "" {
		return firstUnit, firstStatus, nil
	}
	return "", servicemgr.StatusUnknown, errors.New("resolve service unit: no candidate is installed")
}

// serviceUnitStatus queries unit's state under timeout (the probe default when
// unset), so one hung backend query cannot stall the wizard.
func serviceUnitStatus(ctx context.Context, manager servicemgr.Manager, unit string, timeout time.Duration) servicemgr.Status {
	if manager == nil {
		return servicemgr.StatusUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(timeout, defaultProbeCommandTimeout))
	defer cancel()
	status, err := manager.Status(ctx, unit)
	if err != nil {
		return servicemgr.StatusUnknown
	}
	return status.Status
}

func serviceTitle(tree map[string]any, fallback string) string {
	if s := cfgval.AsString(tree[config.EntryKeyDisplayName]); s != "" {
		return s
	}
	return fallback
}

// servicePort reads the catalog service's default port from its variables (0 if none).
func servicePort(tree map[string]any) int {
	vars, ok := tree[config.SectionVariables].(map[string]any)
	if !ok {
		return 0
	}
	if p, ok := cfgval.Int(vars[config.VariableKeyPort]); ok {
		if cfgval.ValidTCPPort(p) {
			return p
		}
	}
	return 0
}

func serviceHasVariable(tree map[string]any, name string) bool {
	vars, ok := tree[config.SectionVariables].(map[string]any)
	if !ok {
		return false
	}
	_, ok = vars[name]
	return ok
}

func mergeCandidateVariables(c *assist.ServiceCandidate, vars map[string]any) {
	if len(vars) == 0 {
		return
	}
	if c.Variables == nil {
		c.Variables = map[string]any{}
	}
	maps.Copy(c.Variables, vars)
}

type cephMonMetadata struct {
	Addrs string `json:"addrs"`
}

const (
	cephCommand            = "ceph"
	cephSubcommandMon      = "mon"
	cephSubcommandMetadata = "metadata"
)

func detectCephMonEndpoint(ctx context.Context, runner execx.Runner, timeout time.Duration, unit string) (string, int) {
	id := cephMonID(unit)
	if id == "" {
		return "", 0
	}
	res, err := execx.Run(ctx, runner, timeout, cephCommand, cephSubcommandMon, cephSubcommandMetadata, id)
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return "", 0
	}
	var meta cephMonMetadata
	if err := json.Unmarshal([]byte(res.Stdout), &meta); err != nil {
		return "", 0
	}
	return parseCephMonAddrs(meta.Addrs)
}

func cephMonID(unit string) string {
	unit = strings.TrimSuffix(strings.TrimSpace(unit), servicemgr.SystemdServiceSuffix)
	_, id, ok := strings.Cut(unit, "@")
	if !ok {
		return ""
	}
	return strings.TrimSpace(id)
}

func parseCephMonAddrs(addrs string) (string, int) {
	if host, port, ok := parseCephAddrVersion(addrs, "v2"); ok {
		return host, port
	}
	if host, port, ok := parseCephAddrVersion(addrs, "v1"); ok {
		return host, port
	}
	return "", 0
}

func parseCephAddrVersion(addrs, version string) (string, int, bool) {
	idx := strings.Index(addrs, version+":")
	if idx < 0 {
		return "", 0, false
	}
	rest := addrs[idx+len(version)+1:]
	before, _, ok := strings.Cut(rest, "/")
	if !ok {
		return "", 0, false
	}
	endpoint := strings.TrimSpace(before)
	host, portText, err := net.SplitHostPort(endpoint)
	if err != nil {
		host, portText, ok = strings.CutLast(endpoint, ":")
		if !ok {
			return "", 0, false
		}
	}
	host = strings.Trim(host, "[]")
	port, err := strconv.Atoi(portText)
	if err != nil || host == "" || !cfgval.ValidTCPPort(port) {
		return "", 0, false
	}
	return host, port, true
}

// existingConfigFiles returns the catalog service's declared `config_files` that exist on
// the host (a catalog hint; empty when not declared).
func existingConfigFiles(tree map[string]any) []string {
	var out []string
	for _, f := range cfgval.StringList(tree[config.ServiceKeyConfigFiles]) {
		if pathExists(f) {
			out = append(out, f)
		}
	}
	return out
}

type procSocketTable struct {
	path   string
	states map[string]bool
	ipv6   bool
}

func procSocketTables() []procSocketTable {
	return []procSocketTable{
		{path: procnet.PathTCP, states: map[string]bool{procnet.StateListen: true}},
		{path: procnet.PathTCP6, states: map[string]bool{procnet.StateListen: true}, ipv6: true},
		{path: procnet.PathUDP, states: map[string]bool{procnet.StateUDPReady: true}},
		{path: procnet.PathUDP6, states: map[string]bool{procnet.StateUDPReady: true}, ipv6: true},
	}
}

type portListenerSample struct {
	listening bool
	hosts     []string
}

// portListeners reads each table once for both presence and optional host hints.
// Without host hints it stops at the first listener; otherwise all addresses
// must be collected so an ambiguous binding never selects an arbitrary host.
func portListeners(port int, collectHosts bool, tables []procSocketTable) portListenerSample {
	var sample portListenerSample
	for _, table := range tables {
		current := readPortListeners(port, collectHosts, table)
		sample.listening = sample.listening || current.listening
		sample.hosts = append(sample.hosts, current.hosts...)
		if sample.listening && !collectHosts {
			break
		}
	}
	return sample
}

func readPortListeners(port int, collectHosts bool, table procSocketTable) portListenerSample {
	f, err := hostfs.Open(table.path)
	if err != nil {
		return portListenerSample{}
	}
	defer func() { _ = f.Close() }()
	sample, _ := parseProcSocketTable(f, port, table, collectHosts)
	return sample
}

func parseProcSocketTable(r io.Reader, port int, table procSocketTable, collectHosts bool) (portListenerSample, error) {
	var sample portListenerSample
	parseHost := procnet.ParseIPv4Host
	if table.ipv6 {
		parseHost = procnet.ParseIPv6Host
	}
	err := procnet.ScanPortState(r, port, table.states, func(hostHex string) bool {
		sample.listening = true
		if !collectHosts {
			return false
		}
		if host, ok := parseHost(hostHex); ok {
			sample.hosts = append(sample.hosts, host)
		}
		return true
	})
	sample.hosts = strutil.Unique(sample.hosts)
	if err != nil {
		return sample, fmt.Errorf("scan proc socket rows: %w", err)
	}
	return sample, nil
}

func specificListenerHost(hosts []string) (string, bool) {
	var specific []string
	for _, host := range strutil.Unique(hosts) {
		ip := net.ParseIP(host)
		if ip == nil || ip.IsUnspecified() || ip.IsLoopback() {
			continue
		}
		specific = append(specific, host)
	}
	if len(specific) != 1 {
		return "", false
	}
	return specific[0], true
}

func pathExists(p string) bool {
	_, err := hostfs.StatTarget(p)
	return err == nil
}

// servicesIncludeDir is the explicit services subdirectory the service wizard
// writes kind:service files into.
const servicesIncludeDir = config.ConfigDirServices

// writeWizardServices renders the generated services, confirms, then writes one
// `kind: service` file per service into the services directory and ensures that
// directory is listed in paths.services.
func (a App) writeWizardServices(p *assist.Prompt, opts options, globalPath string, cfg *config.Config, res assist.Result, env assist.Env) int {
	existing := serviceNameSet(cfg)
	docs := map[string]map[string]any{}
	for name, body := range res.Services {
		if _, dup := existing[name]; dup {
			return a.fail(opts, "service "+name+" is already configured; not overwriting")
		}
		// The services directory determines the kind on load, so no `kind:` is written.
		doc := map[string]any{wizardFieldName: name}
		if b, ok := body.(map[string]any); ok {
			maps.Copy(doc, b)
		}
		docs[name] = doc
	}

	confirmed, code := a.confirmWizardDocs(
		p, opts, docs, "Generated services", res.Summary, "services",
		"Write these service files and enable them?",
		"Not written — paste the blocks above into files under a paths.services directory.",
	)
	if !confirmed {
		return code
	}

	// Cleanup: offer to delete managed service files whose catalog service
	// is no longer detected on this host.
	targetDir := filepath.Join(filepath.Dir(filepath.Clean(globalPath)), servicesIncludeDir)
	deletes, err := planStaleDeletes(p, targetDir, wizardNounService, "services", detectedTargetKeys(env, wizardAssistantService), serviceStaleFile(cfg))
	if err != nil {
		return a.fail(opts, err.Error())
	}
	return a.finishWizardWrite(opts, globalPath, wizardNounService, deletes, docs, writeServiceFiles)
}

func serviceStaleFile(cfg *config.Config) staleFilePlanner {
	return func(path string, detected map[string]bool) staleFile {
		target := serviceFileTarget(cfg, path)
		if unprovenTarget(target) || !serviceTargetFamilyDetected(target, detected) || detected[target] {
			return staleFile{}
		}
		return staleFile{path: path, label: path + " (" + target + ")"}
	}
}

// unprovenTarget reports whether target cannot be compared with what detection
// lists: the file names none, or holds a variable this raw read does not expand.
func unprovenTarget(target string) bool {
	return target == "" || strings.Contains(target, "${")
}

// serviceFileTarget returns the typed target a managed service file controls,
// or "" when the cleanup cannot prove anything about it. Catalog services use
// "service:<uses>", Docker services "docker:<container>" and libvirt VM
// services "vm:<domain>". A service without `uses:` (a generic init unit the
// wizard found active, or a hand-written service) is never a target: generic
// detection only sees active units, so a stopped or failed unit — exactly the
// one worth monitoring — would otherwise be offered for deletion. Neither is
// one that points where detection does not look: its own `service:` unit, or a
// container or domain behind another endpoint.
func serviceFileTarget(cfg *config.Config, path string) string {
	doc := readYAMLMap(path)
	if doc == nil {
		return ""
	}
	if target, controlled := controlledServiceTarget(doc); controlled {
		return target
	}
	if _, ownUnit := doc[config.ServiceKeyService]; ownUnit {
		return ""
	}
	// Detection lists canonical names, and `uses:` may hold an alias.
	uses, _ := doc[config.ServiceKeyUses].(string)
	name, _ := cfg.CanonicalCatalogName(config.CategoryService, uses)
	return serviceTargetKey(wizardNounService, name)
}

// controlledServiceTarget returns the target key of the container or domain
// tree controls, "" for one that detection does not list. controlled is false
// for a service of the init system.
func controlledServiceTarget(tree map[string]any) (target string, controlled bool) {
	if spec, present, err := dockerctl.SpecFromTree(tree); present {
		// Detection lists containers by name, so a full ID matches none.
		if err != nil || spec.Socket != dockerctl.DefaultSocket || len(spec.Container) == dockerContainerIDLength {
			return "", true
		}
		return serviceTargetKey(serviceFamilyDocker, spec.Container), true
	}
	if spec, present, err := virt.SpecFromTree(tree); present {
		if err != nil || spec.URI != virt.DefaultURI || !localLibvirtSocket(spec.Socket) {
			return "", true
		}
		return serviceTargetKey(serviceFamilyVM, spec.Domain), true
	}
	return "", false
}

func localLibvirtSocket(path string) bool {
	_, local, _ := virt.FirstExistingLocalSocket(func(socket string) (bool, error) { return socket == path, nil })
	return local
}

func serviceTargetKey(family, name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	return family + serviceTargetSeparator + name
}

func serviceDetectedFamilyKey(family string) string {
	return "__detected:" + family
}

func serviceTargetFamilyDetected(target string, detected map[string]bool) bool {
	family, _, ok := strings.Cut(target, serviceTargetSeparator)
	return ok && detected[serviceDetectedFamilyKey(family)]
}

func docsPreview(docs map[string]map[string]any) []any {
	out := make([]any, 0, len(docs))
	for _, n := range slices.Sorted(maps.Keys(docs)) {
		out = append(out, docs[n])
	}
	return out
}

// writeServiceFiles writes each service doc to its own file under the services
// dir, ensuring that dir is in paths.services.
func writeServiceFiles(globalPath string, docs map[string]map[string]any) (string, int, error) {
	targetDir := filepath.Join(filepath.Dir(filepath.Clean(globalPath)), servicesIncludeDir)
	files, _, err := writeConfigDocs(globalPath, servicesIncludeDir, servicesIncludeDir, targetDir, wizardNounService, docs)
	if err != nil {
		return "", 0, err
	}
	return targetDir, len(files), nil
}

// configuredServiceTargets returns what the service assistants must not offer
// again: the configured names, with the ones they would give the containers and
// domains already controlled under another, and the init units already watched.
func configuredServiceTargets(cfg *config.Config, backend servicemgr.Backend) (names, units map[string]struct{}) {
	names, units = serviceNameSet(cfg), map[string]struct{}{}
	for _, name := range cfg.ServiceNames {
		resolved, _ := cfg.Resolve(name)
		if target, controlled := controlledServiceTarget(resolved.Tree); controlled {
			if family, item, ok := strings.Cut(target, serviceTargetSeparator); ok {
				names[wizardManagedServiceName(family, item)] = struct{}{}
			}
			continue
		}
		candidates, _ := config.ServiceCandidates(resolved.Tree, string(backend), name)
		addWizardCatalogUnits(units, backend, candidates...)
	}
	return names, units
}

func serviceNameSet(cfg *config.Config) map[string]struct{} {
	out := make(map[string]struct{}, len(cfg.ServiceNames))
	for _, n := range cfg.ServiceNames {
		out[n] = struct{}{}
	}
	return out
}
