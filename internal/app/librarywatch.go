package app

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"sermo/internal/appinspect"
	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/hostfs"
	"sermo/internal/rules"
	"sermo/internal/severity"
)

const (
	libraryWatchNamePrefix  = "library:"
	artifactWatchNamePrefix = "artifact:"
	artifactWatchCheckType  = "artifact"
)

// ArtifactSamples stores cadence-limited catalog app and file observations.
// Workers use it for app/library/config changed conditions instead of probing on
// every service cycle.
type ArtifactSamples struct {
	mu          sync.RWMutex
	files       map[string]artifactFileSample
	appVersions map[string]artifactAppSample
	// read fingerprints one file; nil reads the host.
	read func(string) (string, bool)
	// now stamps stored app samples; nil reads the wall clock.
	now func() time.Time
}

type artifactFileSample struct {
	fingerprint string
	sampled     bool
}

type artifactAppSample struct {
	report  appinspect.Report
	sampled bool
	// at is when the sample was stored, which tells a sample taken after a
	// relaunch from the one already in hand when the service relaunched.
	at time.Time
}

// NewArtifactSamples creates an empty artifact sample cache.
func NewArtifactSamples() *ArtifactSamples {
	return &ArtifactSamples{files: map[string]artifactFileSample{}, appVersions: map[string]artifactAppSample{}}
}

func artifactSamplesOrDefault(samples *ArtifactSamples) *ArtifactSamples {
	if samples == nil {
		return NewArtifactSamples()
	}
	return samples
}

// RegisterFile marks a file artifact before its first sample.
func (s *ArtifactSamples) RegisterFile(path string) {
	if s == nil || path == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[path]; !ok {
		s.files[path] = artifactFileSample{}
	}
}

// StoreFile records the latest filesystem fingerprint for path. The read stays
// outside the lock, which every worker's changed: conditions take. A read with no
// answer keeps the previous sample: the "" of a missing file would read as a change.
func (s *ArtifactSamples) StoreFile(path string) {
	if s == nil || path == "" {
		return
	}
	read := s.read
	if read == nil {
		read = fileFingerprint
	}
	fingerprint, answered := read(path)
	if !answered {
		return
	}
	s.mu.Lock()
	s.files[path] = artifactFileSample{fingerprint: fingerprint, sampled: true}
	s.mu.Unlock()
}

// FileFingerprint returns the cached fingerprint, whether path is tracked, and
// whether its artifact monitor has sampled it at least once.
func (s *ArtifactSamples) FileFingerprint(path string) (string, bool, bool) {
	if s == nil {
		return "", false, false
	}
	s.mu.RLock()
	entry, tracked := s.files[path]
	s.mu.RUnlock()
	return entry.fingerprint, tracked, entry.sampled
}

// RegisterApp marks an app before its first sample. A sample that survived a
// config reload is kept.
func (s *ArtifactSamples) RegisterApp(name string) {
	if s == nil || name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.appVersions[name]; !ok {
		s.appVersions[name] = artifactAppSample{}
	}
}

// StoreAppReport records one app inspection: the version and status rules
// compare, the probe's bounded output, and the full report the Web UI lists. A
// non-OK observation remains sampled so workers do not re-run its probe.
func (s *ArtifactSamples) StoreAppReport(name string, report appinspect.Report) {
	if s == nil || name == "" {
		return
	}
	at := clockOrNow(s.now)()
	s.mu.Lock()
	s.appVersions[name] = artifactAppSample{report: report, sampled: true, at: at}
	s.mu.Unlock()
}

// AppVersion returns the latest sampled app version and its probe outcome.
func (s *ArtifactSamples) AppVersion(name string) (string, string, bool) {
	if s == nil {
		return "", "", false
	}
	s.mu.RLock()
	entry, tracked := s.appVersions[name]
	s.mu.RUnlock()
	if !tracked || !entry.sampled {
		return "", "", false
	}
	return entry.report.Version, entry.report.Status, true
}

// AppReport returns the app watch's latest full inspection, so a listing can
// show it without re-running the app's version probe.
func (s *ArtifactSamples) AppReport(name string) (appinspect.Report, bool) {
	report, _, ok := s.AppSample(name)
	return report, ok
}

// AppSample is AppReport with the time the sample was stored.
func (s *ArtifactSamples) AppSample(name string) (appinspect.Report, time.Time, bool) {
	if s == nil {
		return appinspect.Report{}, time.Time{}, false
	}
	s.mu.RLock()
	entry, tracked := s.appVersions[name]
	s.mu.RUnlock()
	if !tracked || !entry.sampled {
		return appinspect.Report{}, time.Time{}, false
	}
	return entry.report, entry.at, true
}

type artifactCheck struct {
	name    string
	inspect func(context.Context) appinspect.Report
	samples *ArtifactSamples
	store   func(*ArtifactSamples, string, appinspect.Report)
	// activeUsers, set for an application, names the services using it that
	// are active now: a broken application an active service runs is an
	// outage, one nothing running depends on an advisory.
	activeUsers func() []string
}

func (c artifactCheck) Name() string { return c.name }

func (c artifactCheck) Run(ctx context.Context) checks.Result {
	report := c.inspect(ctx)
	if report.Hung || report.TimedOut {
		// No answer is no sample: the last one stands, and the watch reads
		// unavailable instead of broken or recovered. A probe that ran past its
		// timeout is what a loaded host says, not evidence about the app.
		return checks.Result{Check: c.name, Unavailable: true, Message: report.Status}
	}
	if c.store != nil {
		c.store(c.samples, c.name, report)
	}
	result := checks.Result{Check: c.name, OK: report.Status == appinspect.StatusOK, Message: report.Status}
	if !result.OK && report.Output != "" {
		result.Data = map[string]any{checks.DataKeyOutput: report.Output}
	}
	if !result.OK && c.activeUsers != nil {
		if users := c.activeUsers(); len(users) > 0 {
			result.Severity = severity.Error
			result.Message += " (used by active service " + strings.Join(users, displayListSeparator) + ")"
		} else {
			result.Severity = severity.Warning
		}
	}
	return result
}

// appActiveUsers returns a function naming the services of users (per
// application, the enabled services declaring it in `apps:`) active now. A
// service counts as active while its init-state check (type service) is
// healthy; one without such a check, or not observed yet, counts as active.
func appActiveUsers(users map[string][]string, snapshots *Snapshots) func(app string) []string {
	return func(app string) []string {
		var active []string
		for _, service := range users[app] {
			if serviceActive(snapshots.Get(service)) {
				active = append(active, service)
			}
		}
		return active
	}
}

// serviceActive reads a service's init state from its published check
// snapshots: active while its service-type check is healthy, and assumed
// active until one says otherwise. A service with several (its own unit and
// units it names) is active while any of them is healthy: the snapshots do not
// say which one is its own, and the answer must not depend on map order.
func serviceActive(snapshots map[string]CheckSnapshot) bool {
	observed := false
	for _, snapshot := range snapshots {
		if snapshot.CheckType != checks.CheckTypeService {
			continue
		}
		if snapshot.healthy() {
			return true
		}
		observed = true
	}
	return !observed
}

func storeLibrarySample(samples *ArtifactSamples, _ string, report appinspect.Report) {
	samples.StoreFile(report.Binary)
}

// artifactWatchInterval resolves a catalog app or library's explicit interval,
// falling back to engine.artifact_interval and then the documented five-minute default.
func artifactWatchInterval(cfg *config.Config, category, name string) time.Duration {
	resolved, errs := cfg.ResolveCatalog(category, name)
	if len(errs) > 0 {
		return serviceArtifactInterval(cfg, nil)
	}
	return serviceArtifactInterval(cfg, resolved.Tree)
}

type catalogArtifactWatchSpec struct {
	category  string
	watchName func(string) string
	appName   func(string) string
	// register records the entry's sample slot and returns the artifact key
	// (app name or file path) its watch samples in this generation.
	register func(*ArtifactSamples, appinspect.Report) string
	store    func(*ArtifactSamples, string, appinspect.Report)
	inspect  func(context.Context, execx.Runner, *config.Config, string, ...appinspect.Option) appinspect.Report
	// activeUsers, for applications, names the active services using one;
	// nil grades a failure by the watch alone.
	activeUsers func(string) []string
}

// artifactOwned is the set of app names or file paths that one generation's
// catalog watches sample. It is rebuilt on every build: the ArtifactSamples
// store outlives config reloads so that samples survive them, and deciding
// ownership from its registrations made a reload skip every artifact sampler as
// already owned while the previous generation's were cancelled.
type artifactOwned map[string]bool

// artifactStat bounds the daemon's stat of a catalog binary by the engine's
// default timeout.
func artifactStat(deps Deps) appinspect.Option {
	return appinspect.WithStat(hostfs.StatTarget, cmp.Or(deps.DefaultTimeout, DefaultEngineCheckTimeout))
}

func buildCatalogArtifactWatches(ctx context.Context, cfg *config.Config, deps Deps, spec catalogArtifactWatchSpec) ([]*Watch, artifactOwned) {
	samples := deps.ArtifactSamples
	runner := deps.ExecxRunner
	lookup := appinspect.WithUserLookup(deps.UserLookup)
	stat := artifactStat(deps)
	// Presence decides which entries get a watch; the version and health
	// probes belong to the watch cycles. Running them here held a loaded host's
	// start for minutes on one slow version command.
	reports := appinspect.List(ctx, runner, cfg, spec.category, false, lookup, stat, appinspect.WithoutProbes())
	owned := artifactOwned{}
	if len(reports) == 0 {
		return nil, owned
	}
	notifiers := resolveNotifiers(deps.GlobalNotify, deps.Notifiers)
	usersOf := spec.activeUsers
	out := make([]*Watch, 0, len(reports))
	for i := range reports {
		report := reports[i]
		name := report.Name
		owned[spec.register(samples, report)] = true
		watch := newWatchRuntime(spec.watchName(name), spec.category, deps, artifactWatchInterval(cfg, spec.category, name))
		watch.App = spec.appName(name)
		check := artifactCheck{
			name: name, samples: samples, store: spec.store,
			inspect: func(ctx context.Context) appinspect.Report {
				return spec.inspect(ctx, runner, cfg, name, lookup, stat)
			},
		}
		if usersOf != nil {
			check.activeUsers = func() []string { return usersOf(name) }
		}
		watch.Check = check
		watch.FireOnFail = true
		watch.Notifiers = notifiers
		out = append(out, watch)
	}
	return out, owned
}

// buildLibraryWatches builds one monitor for every installed catalog library and
// returns the library files they sample. Library events are regular watches
// named "library:<name>" so they remain distinct from application events without
// expanding the persisted event schema.
func buildLibraryWatches(ctx context.Context, cfg *config.Config, deps Deps) ([]*Watch, artifactOwned) {
	return buildCatalogArtifactWatches(ctx, cfg, deps, catalogArtifactWatchSpec{
		category:  config.CategoryLibrary,
		watchName: func(name string) string { return libraryWatchNamePrefix + name },
		appName:   func(string) string { return "" },
		register: func(samples *ArtifactSamples, report appinspect.Report) string {
			samples.RegisterFile(report.Binary)
			return report.Binary
		},
		store: storeLibrarySample,
		inspect: func(ctx context.Context, runner execx.Runner, cfg *config.Config, name string, options ...appinspect.Option) appinspect.Report {
			return appinspect.InspectCategoryOne(ctx, runner, cfg, config.CategoryLibrary, name, options...)
		},
	})
}

// BuildArtifactWatches builds all cadence-limited catalog and service artifact
// monitors. Service workers consume their samples rather than re-probing a
// changed artifact on every service cycle.
func BuildArtifactWatches(ctx context.Context, cfg *config.Config, deps Deps) []*Watch {
	if cfg == nil {
		return nil
	}
	samples := artifactSamplesOrDefault(deps.ArtifactSamples)
	deps.ArtifactSamples = samples
	out, ownedFiles := buildLibraryWatches(ctx, cfg, deps)
	dependencies := collectArtifactDependencies(cfg)
	appWatches, ownedApps := buildAppWatches(ctx, cfg, deps, dependencies.appUsers)
	out = append(out, appWatches...)
	out = append(out, buildArtifactAppWatches(cfg, deps, samples, dependencies.apps, ownedApps)...)
	return append(out, buildArtifactPathWatches(deps, samples, dependencies.paths, ownedFiles)...)
}

type artifactDependencies struct {
	apps  []string
	paths map[string]time.Duration
	// appUsers names, per application, the enabled services declaring it.
	appUsers map[string][]string
}

// collectArtifactDependencies resolves each enabled service once to find the
// app and file artifacts its changed conditions need. A path used by several
// services runs at the shortest configured service interval.
func collectArtifactDependencies(cfg *config.Config) artifactDependencies {
	appSet := map[string]struct{}{}
	pathIntervals := map[string]time.Duration{}
	appUsers := map[string][]string{}
	for _, resolution := range cfg.ResolveServices(cfg.EnabledServiceNames()) {
		resolved, errs := resolution.Resolved, resolution.Errors
		if len(errs) > 0 || resolved.Tree == nil {
			continue
		}
		for _, app := range resolved.Apps {
			appUsers[app] = append(appUsers[app], resolved.Name)
		}
		for _, app := range changedRuleValues(resolved.Tree, rules.FieldApp) {
			appSet[app] = struct{}{}
		}
		interval := serviceArtifactInterval(cfg, resolved.Tree)
		for _, path := range changedRuleValues(resolved.Tree, rules.FieldPath) {
			if prior, found := pathIntervals[path]; !found || interval < prior {
				pathIntervals[path] = interval
			}
		}
	}
	return artifactDependencies{apps: slices.Sorted(maps.Keys(appSet)), paths: pathIntervals, appUsers: appUsers}
}

// buildArtifactAppWatches samples changed-app dependencies which do not have a
// regular app watch because they are currently not installed. The cycle is
// intentionally silent: its only purpose is to refresh the shared sample, so a
// failed app probe is cached at the artifact cadence rather than retried by each
// service rule.
func buildArtifactAppWatches(cfg *config.Config, deps Deps, samples *ArtifactSamples, apps []string, owned artifactOwned) []*Watch {
	if len(apps) == 0 {
		return nil
	}

	runner := deps.ExecxRunner
	out := make([]*Watch, 0, len(apps))
	for _, name := range apps {
		if owned[name] {
			continue // This generation's installed-app watch already samples it.
		}
		samples.RegisterApp(name)
		appName := name
		watch := newWatchRuntime(artifactWatchNamePrefix+appName, artifactWatchCheckType, deps,
			artifactWatchInterval(cfg, config.CategoryApp, appName))
		watch.Cycle = func(ctx context.Context) {
			report := appinspect.InspectOne(ctx, runner, cfg, appName,
				appinspect.WithUserLookup(deps.UserLookup), artifactStat(deps))
			if !report.Hung {
				samples.StoreAppReport(appName, report)
			}
		}
		out = append(out, watch)
	}
	return out
}

func buildArtifactPathWatches(deps Deps, samples *ArtifactSamples, paths map[string]time.Duration, owned artifactOwned) []*Watch {
	if len(paths) == 0 {
		return nil
	}
	out := make([]*Watch, 0, len(paths))
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		if owned[path] {
			continue // This generation's library watch already samples the file.
		}
		samples.RegisterFile(path)
		name := artifactWatchNamePrefix + path
		artifactPath := path
		watch := newWatchRuntime(name, artifactWatchCheckType, deps, paths[path])
		watch.Cycle = func(context.Context) { samples.StoreFile(artifactPath) }
		out = append(out, watch)
	}
	return out
}

func changedRuleValues(tree map[string]any, field string) []string {
	raw, _ := tree[rules.SectionRules].(map[string]any)
	if len(raw) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	for _, entry := range raw {
		rule, _ := entry.(map[string]any)
		rules.WalkConditionLeaves(rule[rules.RuleFieldIf], func(operator string, operand any) bool {
			if operator != rules.ConditionChanged {
				return false
			}
			changed, ok := operand.(map[string]any)
			if !ok {
				return false
			}
			if value := cfgval.String(changed[field]); value != "" {
				seen[value] = struct{}{}
			}
			return false
		})
	}
	return slices.Sorted(maps.Keys(seen))
}

func serviceArtifactInterval(cfg *config.Config, tree map[string]any) time.Duration {
	if interval := cfgval.Duration(tree[config.EntryKeyInterval]); interval > 0 {
		return interval
	}
	return config.EngineDuration(cfg, config.EngineKeyArtifactInterval, DefaultEngineArtifactInterval)
}
