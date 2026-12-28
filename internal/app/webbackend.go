package app

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/control"
	"sermo/internal/execx"
	"sermo/internal/metrics"
	"sermo/internal/mountctl"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
	"sermo/internal/severity"
	"sermo/internal/state"
	"sermo/internal/web"
)

const (
	// serviceStatusCacheTTL bounds how often the web list re-queries systemd/OpenRC.
	// The dashboard refreshes every 30s by default, so keep status warm across
	// ordinary refreshes instead of running one init status probe per service.
	serviceStatusCacheTTL = 2 * time.Minute
	// reloadSupportCacheTTL keeps capability presentation current without adding
	// an init query per service to every browser poll.
	reloadSupportCacheTTL = serviceStatusCacheTTL
	// serviceInitQueryTimeout bounds every init-system query from the web
	// backend, including status polling and reload-capability detection.
	serviceInitQueryTimeout = 2 * time.Second
	processPIDListLimit     = 20
)

const (
	remediationStatePending  = "pending"
	remediationStateEligible = "eligible"
	remediationStateBlocked  = "blocked"
)

const (
	backendStatusError        = "error"
	watchReadingFieldError    = "error"
	watchReadingFieldWarning  = string(severity.Warning)
	watchReadingFieldCPUTicks = "cpu_ticks"
	watchReadingFieldMatches  = "matches"
	watchReadingFieldProcess  = checks.CheckTypeProcess
	watchReadingFieldResult   = checks.DataKeyResult
	watchReadingFieldRSS      = "rss"
	// watchReadingFieldRAIDArrayPrefix namespaces the per-array reading fields
	// (one reading per RAID member, suffixed with the array name).
	watchReadingFieldRAIDArrayPrefix = "raid_array_"
	watchReadingFieldSample          = "sample"
	watchReadingFieldUser            = checks.CheckKeyUser
	lockOwnerStatusLive              = "live"
	lockReleaseDefaultRule           = "default"
	unknownServiceMessage            = "unknown service "
	unknownServiceMessageFmt         = unknownServiceMessage + "%q"
	unknownWatchMessageFmt           = "unknown watch %q"
	watchReadingValueNone            = "none"
)

// webEntry is one service's web-backend record.
type webEntry struct {
	displayName       string
	category          string
	unit              string
	backend           string
	interval          time.Duration // resolved per-service cycle cadence (own interval or engine default)
	dryRun            bool
	policyCooldown    time.Duration
	engine            operation.Engine
	status            func(context.Context) (servicemgr.Status, error)
	activeUnits       *servicemgr.ActiveUnitSnapshot // shared listing status answers from; nil when it queries live
	liveStatus        func(context.Context) (servicemgr.Status, error)
	checkNames        []string          // sorted
	checkTypes        map[string]string // check name -> type
	configID          string
	checkReports      map[string]string               // check name -> checks.EntryReports
	checkBands        map[string][]checks.BandMetric  // check name -> resolved state bands
	checkGraphs       map[string][]checks.GraphMetric // check name -> resolved line metrics
	checkSeverities   map[string]string               // check name -> `severity:`, when declared
	checkIntervals    map[string]time.Duration
	renewedChecks     map[string]bool // checks whose failure makes a rule restart or reload the service
	buttons           []serviceButton
	discoverer        process.Discoverer
	selectors         []process.Selector
	processWarnings   []string
	sshSessionFilters []process.IdentityFilter
	terminalSessions  []terminalSessionSource
	smbSessions       []smbSessionSource
	noResidentProcess bool
	alsoApply         []string
	canReload         bool
	reloadSupported   func(context.Context) (bool, error)
	reloadMu          sync.Mutex
	reloadCheckedAt   time.Time
	disabled          bool // true when the service had `enabled: false` (still listed for visibility)

	statusMu     sync.Mutex
	cachedStatus string
	statusAt     time.Time
}

// webWatch is a configured host-level or service-scoped watch for UI visibility.
type webWatch struct {
	name        string
	displayName string
	category    string
	checkType   string
	configID    string
	// bands and graphs are the check's resolved state and line metrics, the
	// same resolution the recorder persists from.
	bands       []checks.BandMetric
	graphs      []checks.GraphMetric
	interval    time.Duration
	disabled    bool
	monitorMode string
	fireOnFail  bool
	hookCommand []string
	notifiers   []string
	dryRun      bool
	check       map[string]any
	metrics     map[string]any
	// severity is the watch's resolved gravity: what the entry and its check
	// block declare, or the type's default. A metric block narrows it further;
	// severityFor applies that last step, so the dashboard resolves the same
	// chain the daemon builder does.
	severity severity.Level
	// declared is what the entry and check block declare, unset when neither
	// does. A manual probe hands the check exactly this, as the daemon builder
	// does, so a check that grades its own finding still can.
	declared           severity.Level
	expand             *ExpandSpec
	expandMax          int64 // expand_control.max, the largest growth an admin may choose; zero offers only then.expand.by
	raidControl        bool
	replicationControl bool
	// serviceScoped marks a watch declared inside a service's `watches:` section
	// (named "<service>:<watch>"). It is listed and controllable like any watch,
	// but does not support manual host-watch probes.
	serviceScoped bool
}

// webNotifier is a configured notification target (used by watches).
type webNotifier struct {
	name        string
	typ         string
	enabled     bool
	summary     string
	minSeverity severity.Level
}

type stateMaintainer interface {
	CompactHistory(ctx context.Context, now, before time.Time) (state.MaintainResult, error)
}

// CompactState type-asserts the store to stateMaintainer at runtime, so a signature
// change would silently degrade the web compact action to "state store unavailable"
// instead of failing a build. Pin it here: the web fake implements CompactState one
// layer up and never exercises this port.
var _ stateMaintainer = (*state.Store)(nil)

// WebBackend implements web.Backend over the daemon's services: status from the
// backend, monitoring state and SLA from the store, the latest check results from
// the shared snapshots, and start/stop/restart/reload/resume through the same safe operation
// engine the workers use.
type WebBackend struct {
	actionTimeout          time.Duration
	order                  []string
	entries                map[string]*webEntry
	watchOrder             []string
	watches                map[string]*webWatch
	notifierOrder          []string
	notifiers              map[string]*webNotifier
	notifierRegistry       map[string]notify.Notifier
	store                  MonitorStore
	panicGate              *PanicGate
	operationSettling      OperationSettlingStore
	snapshots              *Snapshots
	watchSnapshots         *WatchSnapshots
	watchAlarms            *WatchAlarms
	watchSchedule          *WatchSchedule
	settling               *Settling
	observability          *ObservabilityRegistry
	sla                    SLAReader
	events                 *EventLog
	remediation            *RemediationRegistry
	ruleWindows            *RuleWindowRegistry
	cfg                    *config.Config
	hostType               *web.HostTypeInfo
	measure                MeasurementReader
	collector              *metrics.Collector
	daemonMetrics          *DaemonMetricSampler
	serviceMetrics         *ServiceMetricSampler
	live                   *LiveMetrics
	mountSampler           checks.MountSamplerFunc
	mountSpecs             []mountctl.Spec
	raidSampler            checks.RaidSamplerFunc
	execRunner             execx.Runner
	artifactSamples        *ArtifactSamples
	expander               VolumeExpander
	userLookup             *process.UserLookup
	mountUsers             func(string) ([]process.Process, error)
	mountSignaler          process.Signaler
	mountAlerter           MountUserAlerter
	sshSessionSampler      checks.SSHSessionSamplerFunc
	terminalProcessReader  process.Reader
	terminalAccessedAt     func(uint64) (time.Time, bool)
	unowned                unownedRuntime
	unownedKiller          pidKiller
	sessionMetricCollector *metrics.Collector
	emit                   func(Event)
	defaultTimeout         time.Duration
	checkLimiter           *checks.Limiter
	operationTimeout       time.Duration
	now                    func() time.Time

	inFlight *webInFlight

	applications catalogInventoryCache
	libraries    catalogInventoryCache

	mountUsageMu     sync.Mutex
	mountUsageAt     time.Time
	mountUsage       map[string][]process.Process
	mountUsageErrors map[string]string

	sshSessionsMu     sync.Mutex
	sshSessionCache   map[string]cachedSSHSessions
	sessionMetricsMu  sync.Mutex
	sessionMetricKeys map[string]struct{}
}

func (b *WebBackend) webNow() time.Time {
	return clockOrNow(b.now)()
}

func (b *WebBackend) maxOperationTimeout() time.Duration {
	if b.actionTimeout > 0 {
		return b.actionTimeout
	}
	return operation.ResolveTimeout(b.operationTimeout, nil)
}

// operationContext bounds one WebBackend operation. secondaryFallback keeps
// each action's established precedence explicit; the engine operation default
// is the final fallback for every caller.
func (b *WebBackend) operationContext(parent context.Context, secondaryFallback time.Duration) (context.Context, context.CancelFunc) {
	timeout := b.operationTimeout
	if timeout <= 0 {
		timeout = secondaryFallback
	}
	if timeout <= 0 {
		timeout = DefaultEngineOperationTimeout
	}
	return context.WithTimeout(parent, timeout)
}

// NewWebBackend resolves services for the web UI. All services present in the
// loaded configuration are included in the listing (even those with `enabled: false`)
// so that the dashboard can show the full fleet and let operators see what can be
// activated (by editing the service file and reloading). Only non-disabled services
// get a full runtime engine, checks, and operation support.
func NewWebBackend(ctx context.Context, cfg *config.Config, deps Deps) (*WebBackend, []string) {
	deps = deps.withCheckLimiter()
	if deps.UserLookup == nil {
		deps.UserLookup = EngineUserLookup(cfg, deps.ExecxRunner)
	}
	terminalReader := deps.TerminalProcessReader
	if terminalReader == nil {
		terminalReader = process.NewCachingReader(process.OSReader{
			LookupUserName: deps.UserLookup.Username, LookupGroupName: deps.UserLookup.GroupName, ReadTTY: true,
		}, deps.SystemFreshness)
	}
	sshSessionSampler := deps.SSHSessionSampler
	if sshSessionSampler == nil {
		sshSessionSampler = checks.NewSSHSessionSampler(terminalReader, deps.UserLookup)
	}
	mountAlerter := deps.MountUserAlerter
	if mountAlerter == nil {
		mountAlerter = ttyMountUserAlerter{notifier: notify.NewTargetedTTY}
	}
	operationSettling := deps.OperationSettling
	if operationSettling == nil {
		if store, ok := deps.Monitor.(OperationSettlingStore); ok {
			operationSettling = store
		}
	}
	daemonMetrics := deps.DaemonMetricSampler
	if daemonMetrics == nil {
		daemonMetrics = NewDaemonMetricSampler(deps.Collector, deps.Now, deps.DaemonMetrics)
	}
	// The dashboard's per-process kill verifies through this runtime and must
	// resolve users the same way when it signals.
	unowned := unownedRuntimeFromDeps(deps)
	wb := &WebBackend{
		actionTimeout:         MaxOperationTimeout(cfg, deps.OperationTimeout),
		entries:               map[string]*webEntry{},
		watches:               map[string]*webWatch{},
		notifiers:             map[string]*webNotifier{},
		notifierRegistry:      deps.Notifiers,
		store:                 deps.Monitor,
		panicGate:             deps.Panic,
		operationSettling:     operationSettling,
		snapshots:             deps.Snapshots,
		watchSnapshots:        deps.WatchSnapshots,
		watchAlarms:           deps.WatchAlarms,
		watchSchedule:         deps.WatchSchedule,
		settling:              deps.Settling,
		observability:         deps.Observability,
		events:                deps.Events,
		remediation:           deps.Remediation,
		ruleWindows:           deps.RuleWindows,
		cfg:                   cfg,
		hostType:              hostTypeInfo(cfg.Global.RuntimeEnvironment()),
		collector:             deps.Collector,
		daemonMetrics:         daemonMetrics,
		serviceMetrics:        deps.ServiceMetrics,
		live:                  deps.Live,
		mountSampler:          deps.MountSampler,
		mountSpecs:            configuredMountSpecs(cfg),
		raidSampler:           deps.RaidSampler,
		execRunner:            deps.ExecxRunner,
		artifactSamples:       deps.ArtifactSamples,
		expander:              configuredVolumeExpander(deps),
		userLookup:            deps.UserLookup,
		mountUsers:            deps.MountDiscoverUsers,
		mountSignaler:         deps.MountSignaler,
		mountAlerter:          mountAlerter,
		sshSessionSampler:     sshSessionSampler,
		terminalProcessReader: terminalReader,
		unowned:               unowned,
		unownedKiller:         newPIDKiller(deps, "", unowned.resolve),
		emit:                  deps.Emit,
		defaultTimeout:        deps.DefaultTimeout,
		checkLimiter:          deps.CheckLimiter,
		operationTimeout:      deps.OperationTimeout,
		now:                   deps.Now,
		inFlight:              newWebInFlight(),
		sessionMetricKeys:     map[string]struct{}{},
	}
	if deps.Collector != nil && deps.Collector.Reader != nil {
		wb.sessionMetricCollector = metrics.New(deps.Collector.Reader)
		if deps.Now != nil {
			wb.sessionMetricCollector.Now = deps.Now
		}
	}
	if wb.serviceMetrics == nil {
		wb.serviceMetrics = NewServiceMetricSampler(nil)
	}
	wb.sla, _ = deps.SLA.(SLAReader)
	wb.measure, _ = deps.SLA.(MeasurementReader)
	resolver := servicemgr.NewUnitResolver()
	resolver.Manager = deps.Manager
	if deps.ExecxRunner != nil {
		resolver.Runner = deps.ExecxRunner
	}

	// Preparing a service means resolving it and querying the init backend
	// for its unit, processes and reload support; wired one after another,
	// that stretched a loaded host's start into minutes. Services are prepared
	// side by side and registered in name order, since registration is what
	// touches the backend's own maps.
	names := cfg.SortedServiceNames()
	resolutions := cfg.ResolveServices(names)
	prepared := make([]preparedService, len(names))
	ForEachParallel(len(names), deps.MaxParallel, func(i int) {
		prepared[i] = prepareWebService(ctx, cfg, names[i], resolutions[i], resolver, deps)
	})
	warnings := make([]string, 0, len(names))
	for i, name := range names {
		p := prepared[i]
		warnings = append(warnings, p.warnings...)
		if p.entry != nil {
			wb.registerService(name, p, deps)
		}
	}

	warnings = append(warnings, wb.registerHostWatches(cfg, deps)...)
	wb.registerNotifiers(cfg)

	return wb, warnings
}

// preparedService is one service's web entry before registration: the
// resolved tree's facts the registration needs, plus the warnings preparing
// it raised, kept per index so NewWebBackend registers in name order.
type preparedService struct {
	entry    *webEntry
	tree     map[string]any
	warnings []string
}

func prepareWebService(ctx context.Context, cfg *config.Config, name string, resolution config.ServiceResolution, resolver servicemgr.UnitResolver, deps Deps) preparedService {
	doc := cfg.Services[name]
	if doc == nil {
		return preparedService{}
	}
	resolved, errs := resolution.Resolved, resolution.Errors
	if len(errs) > 0 {
		return preparedService{warnings: []string{"skip service " + name + ": " + errs[0]}}
	}
	p := preparedService{tree: resolved.Tree}
	target, warn := resolveServiceTarget(ctx, deps, name, resolved.Tree, resolver)
	if warn != "" {
		p.warnings = append(p.warnings, serviceResolutionNotice(name, warn, resolved.Tree, deps.Backend))
	}
	if target.Unit == "" {
		return p
	}
	interval := cfgval.Duration(resolved.Tree[config.EntryKeyInterval])
	if interval <= 0 {
		interval = config.EngineInterval(cfg)
	}
	p.entry = &webEntry{
		displayName:      config.DisplayName(resolved.Tree, name),
		category:         config.CategoryLabel(resolved.Tree, config.CategoryService),
		unit:             target.Unit,
		backend:          string(target.Backend),
		interval:         interval,
		disabled:         cfgval.Disabled(doc.Body),
		dryRun:           config.DryRun(resolved.Tree),
		policyCooldown:   rules.ParsePolicy(resolved.Tree).Cooldown,
		alsoApply:        config.CascadeTargets(resolved.Tree),
		terminalSessions: terminalSessionSources(resolved.Tree),
		smbSessions:      smbSessionSources(resolved.Tree),
		buttons:          serviceButtons(resolved.Tree),
		renewedChecks:    renewedChecks(resolved.Tree),
	}
	if p.entry.disabled {
		p.entry.noResidentProcess = noResidentProcess(resolved.Tree)
	} else {
		p.warnings = append(p.warnings, attachServiceRuntime(ctx, p.entry, name, resolved.Tree, resolved.Apps, target, deps)...)
	}
	return p
}

// renewedChecks names the checks whose failure drives an automatic restart or
// reload, so a stale reading of any other one waits for the operator.
func renewedChecks(tree map[string]any) map[string]bool {
	parsed, _ := rules.ParseRules(tree)
	entries, _ := tree[config.SectionChecks].(map[string]any)
	out := map[string]bool{}
	for name := range entries {
		if slices.ContainsFunc(parsed, func(r rules.Rule) bool { return r.RenewsOnFailed(name) }) {
			out[name] = true
		}
	}
	return out
}

// registerService files a prepared service in the backend's maps; it runs on
// one goroutine, in name order, after every service was prepared.
func (b *WebBackend) registerService(name string, p preparedService, deps Deps) {
	b.entries[name] = p.entry
	b.order = append(b.order, name)
	b.registerServiceWatches(name, p.tree, deps.GlobalNotify, p.entry.interval, p.entry.disabled)
}

// attachServiceRuntime wires an enabled service's entry with its operation
// engine, checks, process discovery, and reload capability.
func attachServiceRuntime(ctx context.Context, entry *webEntry, name string, tree map[string]any, apps []string, target control.Target, deps Deps) []string {
	serviceDeps := WithControlTarget(deps, target)
	runtime := BuildServiceRuntime(ctx, ServiceRuntimeConfig{
		Service: name, Unit: target.Unit, Tree: tree, Deps: serviceDeps,
		LibraryBaseline: deps.ArtifactBaselines.For(name), RecordOperation: operationEventEmitter(deps.Emit),
	})
	engine, checkDeps, discoverer := runtime.Engine, runtime.CheckDeps, runtime.Discoverer
	selectors, processWarnings := runtime.Selectors, runtime.ProcessWarnings
	catalog := checkCatalog(tree, entry.interval)
	entry.noResidentProcess = runtime.NoResidentProcess
	// The list answers from the shared unit listing, as the worker's check does:
	// on OpenRC one query per service spawns every init script, in series, each
	// time the status cache expires. Judging an operation stays a live query.
	entry.status = idleUnitStatus(serviceDeps, target.Unit, checkDeps.Status)
	if deps.Backend == target.Backend {
		entry.activeUnits = deps.ActiveUnits
		entry.status = activeUnitStatus(deps.ActiveUnits, target.Unit, entry.status)
	}
	entry.liveStatus = checkDeps.Status
	entry.checkNames = catalog.names
	entry.checkTypes = catalog.types
	entry.configID = serviceSnapshotConfigID(tree)
	// Reporting modes are static, including before the first daemon sample.
	entry.checkReports = checkFields(tree, checks.EntryReports)
	entry.checkBands = bandCheckMetrics(tree)
	entry.checkGraphs = graphableCheckMetrics(tree)
	// The published grade wins; this declaration is the fallback for restored
	// snapshots without severity, including before the first new cycle.
	entry.checkSeverities = checkFields(tree, func(check map[string]any) string {
		return cfgval.AsString(check[checks.CheckKeySeverity])
	})
	entry.checkIntervals = catalog.intervals
	entry.discoverer = discoverer
	entry.selectors = selectors
	entry.processWarnings = processWarnings
	entry.sshSessionFilters = sshSessionFilters(apps, selectors)
	engine.SessionSignaler = deps.SessionSignaler
	if len(entry.sshSessionFilters) > 0 {
		engine.SessionVerifier = freshSSHSessionVerifier(deps, entry.sshSessionFilters)
		engine.ManagedSessionCloser = managedSSHSessionCloser(deps, target.Backend)
	}
	if len(entry.terminalSessions) > 0 {
		engine.TerminalSessionVerifier = freshTerminalSessionVerifier(checks.NewTerminalResidualSampler(nil, deps.UserLookup), entry.terminalSessions)
		engine.TerminalSessionCloser = freshTerminalSessionCloser(deps.ExecxRunner, entry.terminalSessions)
		engine.EmptyTerminalSessionCloser = freshEmptyTerminalSessionCloser(deps.ExecxRunner, entry.terminalSessions)
	}
	if len(entry.smbSessions) > 0 {
		engine.SMBSessionVerifier = freshSMBSessionVerifier(entry, deps)
	}
	entry.engine = engine
	entry.reloadSupported = func(ctx context.Context) (bool, error) {
		return ServiceReloadSupported(ctx, tree, target.Manager, target.Unit)
	}
	_, reloadErr := entry.reloadSupportSnapshot(ctx, clockOrNow(deps.Now)(), true)
	if reloadErr != nil {
		return []string{serviceSubjectPrefix + name + ": reload support unavailable: " + reloadErr.Error()}
	}
	return nil
}

// enabledEntry returns the named service entry when it exists and is not
// disabled in configuration.
func (b *WebBackend) enabledEntry(name string) (*webEntry, bool) {
	e := b.entries[name]
	if e == nil || e.disabled {
		return nil, false
	}
	return e, true
}

func (b *WebBackend) registerServiceWatches(service string, tree map[string]any, globalNotify []string, interval time.Duration, disabled bool) {
	watches, ok := tree[config.SectionWatches].(map[string]any)
	if !ok {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(watches)) {
		entry, ok := watches[name].(map[string]any)
		if !ok || reservedServiceWatchName(name) || unsupportedServiceWatchType(entry) != "" {
			continue
		}
		fullName := service + ":" + name
		watch, _ := newWebWatch(fullName, entry, globalNotify, interval, true)
		if disabled {
			watch.disabled = true
		}
		b.watches[fullName] = watch
		b.watchOrder = append(b.watchOrder, fullName)
	}
}

func (b *WebBackend) registerHostWatches(cfg *config.Config, deps Deps) []string {
	raw, _ := cfg.ResolveWatches()
	if len(raw) == 0 {
		return nil
	}
	// The daemon runs host watches without their own interval at
	// engine.interval; the listing and its snapshot freshness follow suit.
	defaultInterval := config.EngineInterval(cfg)
	var warnings []string
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		entry, _ := raw[name].(map[string]any)
		watch, warn := newWebWatch(name, entry, deps.GlobalNotify, defaultInterval, false)
		if warn != "" {
			warnings = append(warnings, watchSubjectPrefix+name+": "+warn)
		}
		b.watches[name] = watch
		b.watchOrder = append(b.watchOrder, name)
	}
	return warnings
}

func (b *WebBackend) registerNotifiers(cfg *config.Config) {
	notifiers := cfg.Notifiers()
	for _, name := range slices.Sorted(maps.Keys(notifiers)) {
		entry, _ := notifiers[name].(map[string]any)
		typ := cfgval.AsString(entry[notify.KeyType])
		b.notifiers[name] = &webNotifier{name: name, typ: typ, enabled: !cfgval.Disabled(entry), summary: notify.ConfigSummary(typ, entry), minSeverity: notify.EntryMinSeverity(entry)}
		b.notifierOrder = append(b.notifierOrder, name)
	}
}

// newWebWatch builds the web-listing model for one watch entry, shared by host
// watches and service-embedded watches. defaultInterval is used when the entry
// sets no interval; serviceScoped marks it as a service watch (manual probing
// disabled). warn is a non-empty message when the expand action is malformed.
func newWebWatch(name string, entry map[string]any, globalNotify []string, defaultInterval time.Duration, serviceScoped bool) (*webWatch, string) {
	ctype := ""
	if ce, ok := entry[config.WatchKeyCheck].(map[string]any); ok {
		ctype = cfgval.AsString(ce[checks.CheckKeyType])
	}
	iv := cfgval.Duration(entry[config.EntryKeyInterval])
	if iv <= 0 {
		iv = defaultInterval
	}
	raidControl := false
	if raidControlConfig, ok := entry[config.WatchKeyRAIDControl].(map[string]any); ok {
		raidControl = cfgval.Bool(raidControlConfig[config.RAIDControlKeyPauseResume])
	}
	replicationControl := false
	if controlConfig, ok := entry[config.WatchKeyReplicationControl].(map[string]any); ok {
		replicationControl = cfgval.Bool(controlConfig[config.ReplicationControlKeyStart])
	}
	w := &webWatch{
		name:               name,
		displayName:        config.DisplayName(entry, name),
		category:           config.CategoryLabel(entry, config.WatchCategoryWatch),
		checkType:          ctype,
		configID:           watchSnapshotConfigID(entry),
		bands:              checks.DeclaredBandMetrics(ctype, checkMap(entry)),
		graphs:             resolveWatchGraphs(ctype, checkMap(entry), metricsMap(entry)),
		interval:           iv,
		disabled:           cfgval.Disabled(entry),
		monitorMode:        config.MonitorMode(entry),
		fireOnFail:         checks.FiresOnFailure(ctype),
		dryRun:             config.DryRun(entry),
		check:              checkMap(entry),
		metrics:            metricsMap(entry),
		severity:           watchSeverityFor(ctype, entry, checkMap(entry)),
		declared:           checks.DeclaredSeverity(entry, checkMap(entry)),
		expandMax:          parseExpandControl(entry, ctype),
		raidControl:        raidControl,
		replicationControl: replicationControl,
		serviceScoped:      serviceScoped,
	}
	if !checks.IsMultiMetricType(ctype) {
		if err := w.addActions(entry, globalNotify); err != nil {
			return w, err.Error()
		}
		return w, ""
	}
	for _, metric := range slices.Sorted(maps.Keys(w.metrics)) {
		block, _ := w.metrics[metric].(map[string]any)
		if err := w.addActions(block, globalNotify); err != nil {
			return w, config.SectionMetrics + "." + metric + ": " + err.Error()
		}
	}
	return w, ""
}

// addActions adds what a `then` block runs to the row, by the grammar the
// daemon builds from: a malformed block is the row's warning, never a silently
// empty action. A multi-metric watch has one block per metric, and the row
// names every notifier but, having room for one command, the first hook.
func (w *webWatch) addActions(block map[string]any, globalNotify []string) error {
	then, err := thenMap(block)
	if err != nil || then == nil {
		return err
	}
	hook, names, err := parseActions(then)
	if err != nil {
		return err
	}
	if len(w.hookCommand) == 0 {
		w.hookCommand = hook.Command
	}
	for _, name := range effectiveNotify(names, globalNotify) {
		if !slices.Contains(w.notifiers, name) {
			w.notifiers = append(w.notifiers, name)
		}
	}
	w.expand, err = parseExpand(then, w.checkType)
	return err
}

// resolveWatchGraphs is the payload's line-metric resolution for one watch,
// including the `metrics:` expansion form: each expansion runs the base check
// with its own `metric:` key injected, so the watch's series are the union of
// what each expansion resolves — exactly what the per-expansion recorders
// persist under the shared watch key.
func resolveWatchGraphs(ctype string, check, metricBlocks map[string]any) []checks.GraphMetric {
	unit := cfgval.AsString(check[checks.CheckKeyUnit])
	out := checks.ResolvedGraphMetrics(ctype, unit, check)
	seen := map[string]bool{}
	for _, m := range out {
		seen[m.Key] = true
	}
	for metric := range metricBlocks {
		composed := make(map[string]any, len(check)+1)
		maps.Copy(composed, check)
		composed[checks.CheckKeyMetric] = metric
		for _, g := range checks.ResolvedGraphMetrics(ctype, unit, composed) {
			if !seen[g.Key] {
				seen[g.Key] = true
				out = append(out, g)
			}
		}
	}
	return out
}

// checkFields collects what field reads from each configured check. Both callers
// read configuration because these are static declarations: sourcing them here
// keeps them correct on the first cycle and across a daemon restart.
func checkFields(tree map[string]any, field func(map[string]any) string) map[string]string {
	section, ok := tree[config.SectionChecks].(map[string]any)
	if !ok {
		return nil
	}
	out := map[string]string{}
	for name, raw := range section {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if v := field(m); v != "" {
			out[name] = v
		}
	}
	return out
}
