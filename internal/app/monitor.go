package app

import (
	"cmp"
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"sermo/internal/config"
	"sermo/internal/metrics"
	"sermo/internal/process"
	"sermo/internal/telegrambot"
)

// Monitor runs service workers and host watches in reloadable generations.
// SIGHUP triggers Reload, which validates new config, preserves per-service
// runtime state, stops the current generation gracefully, and starts a new one.
type Monitor struct {
	ConfigPath string
	// LoadOptions are appended to every reload's config.Load; tests pin an
	// empty catalog so a reload never reads the host's installed one.
	LoadOptions []config.Option
	Logger      interface {
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}

	cfg       *config.Config
	deps      Deps
	scheduler Scheduler
	readiness *Readiness
	collector *metrics.Collector
	web       *WebBackendHolder

	mu        sync.Mutex
	workers   []*Worker
	watches   []*Watch
	genCancel context.CancelFunc
	genWG     sync.WaitGroup
	running   bool
	// startupDelayUntil is when the first boot's engine.startup_delay ends.
	startupDelayUntil time.Time
	// newProcReader wraps the /proc readers a reload rebuilds; nil reads the
	// host's /proc. Tests return a fake process table.
	newProcReader func(process.OSReader) process.Reader
	// drainTimeout overrides generationDrainTimeout for tests.
	drainTimeout time.Duration
}

const (
	monitorLogFieldError        = "error"
	monitorLogFieldServices     = "services"
	monitorLogFieldWarning      = "warning"
	monitorLogFieldWatches      = "watches"
	validationIssuePreviewLimit = 5
)

// generationDrainTimeout bounds how long a shutdown waits for the last generation.
// Every cycle observes cancellation and a guarded read gives up at its own timeout,
// so only what no context reaches outlasts it. It leaves the web server's and the
// state store's drains inside the 30 seconds OpenRC allows before SIGKILL.
const generationDrainTimeout = 15 * time.Second

// SystemFreshnessIntervalDivisor derives the shared system-sample freshness
// from an engine interval.
const SystemFreshnessIntervalDivisor = 2

// NewMonitor wires a monitor from the initial validated config and shared deps.
func NewMonitor(cfg *config.Config, deps Deps, scheduler Scheduler, readiness *Readiness, collector *metrics.Collector, web *WebBackendHolder, workers []*Worker, watches []*Watch) *Monitor {
	// The registry outlives every generation, so the scheduler carries it once.
	scheduler.Schedule = deps.WatchSchedule
	return &Monitor{
		cfg: cfg, deps: deps, scheduler: scheduler, readiness: readiness,
		collector: collector, web: web, workers: workers, watches: watches,
	}
}

// Run starts the first generation and blocks until ctx is cancelled, then stops
// workers and marks readiness shutting down. A cycle or a reload stuck where no
// context reaches is left behind after generationDrainTimeout: the process exit
// ends it, which beats waiting for the init system to kill the daemon.
func (m *Monitor) Run(ctx context.Context) {
	m.mu.Lock()
	m.running = true
	m.startGenerationLocked(ctx, true)
	m.mu.Unlock()
	<-ctx.Done()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.stopGenerationLocked(true)
		m.running = false
	}()
	drain := cmp.Or(m.drainTimeout, generationDrainTimeout)
	select {
	case <-stopped:
	case <-time.After(drain):
		m.readiness.MarkShuttingDown()
		m.Logger.Warn("stopping with a monitoring cycle still blocked", monitorLogFieldError, fmt.Sprintf("no answer within %s", drain))
	}
}

// Reload loads config from disk, validates it, and swaps in a new worker
// generation. Invalid config or an empty fleet is rejected and the current
// generation keeps running.
func (m *Monitor) Reload(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.ConfigPath == "" {
		m.emitReloadError("config path is not set")
		return
	}
	if !m.running {
		m.emitReloadError("monitor is not running")
		return
	}
	newCfg := m.loadReloadConfig(ctx)
	if newCfg == nil {
		return
	}
	if msg := reloadConfigCompatibilityError(m.cfg, newCfg); msg != "" {
		m.emitReloadError(msg)
		return
	}

	oldWorkers := m.workers
	oldWatches := m.watches
	// Stop the current generation before capturing state. This ensures no
	// scheduler goroutines are calling RunCycle (which mutates cycle, State,
	// windows and libBaseline) on the old workers while we snapshot them.
	// See reload state preservation.
	m.stopGenerationLocked(false)

	savedWorkers := captureWorkerState(oldWorkers)
	savedWatches := captureWatchState(oldWatches)
	prevCfg := m.cfg
	prevDeps := m.deps
	prevScheduler := m.scheduler

	workers, watches, hostWatches, warnings := m.buildGenerationLocked(ctx, newCfg)
	if len(workers) == 0 && hostWatches == 0 && !HasConfiguredTargets(newCfg) {
		// Rollback: restore previous generation and restart it (we stopped above).
		m.cfg = prevCfg
		m.deps = prevDeps
		if m.deps.CheckLimiter != nil {
			m.deps.CheckLimiter.SetLimit(prevDeps.MaxParallel)
		}
		m.scheduler = prevScheduler
		if m.collector != nil && prevDeps.SystemFreshness > 0 {
			m.collector.SystemFreshness = prevDeps.SystemFreshness
		}
		m.workers = oldWorkers
		m.watches = oldWatches
		m.emitReloadError("no services or watches configured")
		m.startGenerationLocked(ctx, false)
		return
	}

	applyWorkerState(workers, savedWorkers)
	applyWatchState(watches, savedWatches)
	resetRemovedServiceMetrics(m.collector, m.deps.LiveCollector, m.deps.ServiceMetrics, oldWorkers, workers)

	m.installGenerationLocked(ctx, newCfg, workers, watches, warnings)
}

// loadReloadConfig loads and validates the config for a reload, emitting a
// reload error and returning nil when the current generation must keep running.
func (m *Monitor) loadReloadConfig(ctx context.Context) *config.Config {
	// WithLoadContext binds ctx for service-unit discovery during Load.
	opts := append([]config.Option{config.WithLoadContext(ctx)}, m.LoadOptions...)
	newCfg, err := config.Load(m.ConfigPath, opts...) //nolint:contextcheck // option injects ctx; Load's signature has no context param
	if err != nil {
		m.emitReloadError(fmt.Sprintf("load config: %v", err))
		return nil
	}
	if issues := config.Validate(newCfg); len(issues) > 0 {
		m.emitReloadError("config invalid: " + formatValidationIssues(issues))
		return nil
	}
	LogBuildNotices(m.Logger, "config warning", ConfigWarnings(newCfg))
	return newCfg
}

// buildGenerationLocked applies the new config to the monitor's deps and builds
// the replacement workers and watches. hostWatches counts only the host-scoped
// watches, which the empty-fleet rollback check inspects separately.
func (m *Monitor) buildGenerationLocked(ctx context.Context, newCfg *config.Config) (workers []*Worker, watches []*Watch, hostWatches int, warnings []string) {
	m.applyConfig(newCfg)
	if m.deps.ArtifactSamples == nil {
		m.deps.ArtifactSamples = NewArtifactSamples()
	}
	// Fresh resolution cache per reload generation: workers and the web backend
	// resolve each service unit once against the new config, and share each
	// service's `changed:` baseline (Reload restores it from the old worker
	// before the web backend reloads).
	m.deps = m.deps.WithGenerationCaches()

	reloadDeps := m.deps
	workers, svcWatches, warnings := BuildWorkers(ctx, newCfg, reloadDeps, m.collector)
	watches, watchWarnings := BuildWatches(newCfg, m.deps, m.deps.Interval)
	hostWatches = len(watches)
	watches = append(watches, svcWatches...)
	watches = append(watches, BuildArtifactWatches(ctx, newCfg, reloadDeps)...)
	return workers, watches, hostWatches, append(warnings, watchWarnings...)
}

// installGenerationLocked swaps in the already-built generation, propagates the
// reload to the web backend, starts the schedulers, and reports the outcome.
func (m *Monitor) installGenerationLocked(ctx context.Context, newCfg *config.Config, workers []*Worker, watches []*Watch, warnings []string) {
	if m.deps.EventNotify != nil {
		m.deps.EventNotify.Update(config.EventNotifyConfig(newCfg.Global.Raw), m.deps.Notifiers)
	}
	m.cfg = newCfg
	m.workers = workers
	m.watches = watches
	if m.readiness != nil {
		m.readiness.UpdateCounts(len(workers), len(watches))
	}
	if m.web != nil {
		LogBuildNotices(m.Logger, "reload web backend", m.web.Reload(ctx, newCfg, m.deps))
	}
	if m.deps.DiagnosticLog != nil {
		m.deps.DiagnosticLog.UpdateConfig(newCfg)
		go m.deps.DiagnosticLog.Export()
	}
	if m.deps.TelegramBot != nil {
		m.deps.TelegramBot.UpdateConfig(telegrambot.ParseConfig(config.SectionMap(newCfg.Global.Raw, config.SectionTelegramBot)))
	}
	LogBuildNotices(m.Logger, "reload build", warnings)

	m.startGenerationLocked(ctx, false)

	emitSafe(m.deps.Emit, Event{
		Kind:    eventKindReload,
		Message: fmt.Sprintf("config reloaded (%d services, %d watches)", len(workers), len(watches)),
	})
	m.Logger.Info("config reloaded", monitorLogFieldServices, len(workers), monitorLogFieldWatches, len(watches))
}

func (m *Monitor) applyConfig(cfg *config.Config) {
	m.cfg = cfg
	ApplyEngineConfig(&m.deps, cfg, m.newProcReader)
	m.scheduler.Interval = m.deps.Interval
	if m.collector != nil && m.deps.SystemFreshness > 0 {
		m.collector.SystemFreshness = m.deps.SystemFreshness
	}
	notifiers, warns := BuildNotifiers(cfg)
	m.deps.Notifiers = notifiers
	for _, w := range warns {
		m.Logger.Warn("reload notifiers", monitorLogFieldWarning, w)
	}
}

func (m *Monitor) startGenerationLocked(ctx context.Context, firstBoot bool) {
	genCtx, cancel := context.WithCancel(ctx)
	m.genCancel = cancel

	// Before any worker can open a new incident, drop the open ones this
	// generation no longer has a target to close. A stop during the start cuts
	// the detection short: the targets it did not reach are not gone.
	if ctx.Err() == nil {
		scope := eventNotifyScopeOf(m.workers, m.watches)
		m.deps.PersistenceEvents.retain(scope)
		m.deps.EventNotify.Retain(scope)
		restoreServiceIncidents(m.workers, m.deps.EventNotify.openServiceIncidents())
		m.retainTargetStateLocked()
	}

	sched := m.scheduler
	// startup_delay applies once per process: the first boot fixes its deadline
	// and a later generation only waits for what is left of it, so a reload
	// during the wait neither repeats it nor lets the new generation check and
	// remediate before the host has settled. The first-cycle gate ignores
	// generations started after the daemon is ready.
	if firstBoot {
		m.startupDelayUntil = time.Now().Add(sched.StartupDelay)
	}
	sched.StartupDelay = time.Until(m.startupDelayUntil)

	// firstCycles counts the keys armed below, so each target's pause state is
	// read once per generation (see Scheduler.Run).
	firstCycles := 0
	if m.deps.Settling != nil {
		var preserved []string
		if !firstBoot {
			for _, w := range m.workers {
				// The cycle count marks a service the previous generation ran;
				// only Settling, before Reset, knows whether a cycle completed.
				if w != nil && w.cycle > 0 && m.deps.Settling.Observed(SettlingServiceKey(w.Service)) {
					preserved = append(preserved, SettlingServiceKey(w.Service))
				}
			}
			for _, wt := range m.watches {
				if wt != nil && wt.settled {
					preserved = append(preserved, settlingKeyForWatch(wt))
				}
			}
		}
		m.deps.Settling.Reset(monitorTargetNames(m.workers, m.watches))
		m.deps.Settling.MarkObservedBulk(preserved)
		firstCycles = m.deps.Settling.Pending()
	}

	m.genWG.Go(func() {
		sched.Run(genCtx, m.workers, m.watches, m.readiness, firstCycles)
	})
	if sampler := m.deps.DaemonMetricSampler; sampler != nil {
		interval := m.deps.Interval
		m.genWG.Go(func() {
			sampler.Run(genCtx, interval)
		})
	}
}

// retainTargetStateLocked drops the persisted rule, check and watch state of the
// services, watches and watch metrics this generation does not run, so one
// configured again later opens a fresh episode instead of inheriting an old
// firing flag, window start, cooldown or silenced alarm. A service the config
// still enables keeps its state, and so do its watches, even when its unit
// failed to resolve: a transient resolution failure must not reset its cooldown
// or backoff. Workers already loaded the state they keep, and the previous
// generation has stopped writing.
func (m *Monitor) retainTargetStateLocked() {
	services := map[string]bool{}
	if m.cfg != nil {
		for _, name := range m.cfg.EnabledServiceNames() {
			services[name] = true
		}
	}
	built := make(map[string]bool, len(m.workers))
	for _, w := range m.workers {
		if w != nil {
			services[w.Service] = true
			built[w.Service] = true
		}
	}
	if store := m.deps.RuleState; store != nil {
		if err := store.RetainRuleStates(func(service string) bool { return services[service] }); err != nil {
			m.Logger.Error("drop rule state of services no longer run", monitorLogFieldError, err)
		}
	}
	m.deps.Snapshots.retain(func(service string) bool { return services[service] })
	watches := make(map[string]bool, len(m.watches))
	slots := make(map[[2]string]bool, len(m.watches))
	for _, w := range m.watches {
		if w != nil {
			watches[w.Name] = true
			watches[w.runtimeStateName()] = true
			slots[[2]string{w.runtimeStateName(), w.runtimeStateSlot()}] = true
		}
	}
	keep := func(watch string) bool {
		if watches[watch] {
			return true
		}
		service, _, scoped := strings.Cut(watch, serviceWatchNameSeparator)
		return scoped && services[service] && !built[service]
	}
	m.deps.WatchSnapshots.retain(keep)
	if err := m.deps.WatchAlarms.retain(keep); err != nil {
		m.Logger.Error("drop alarms of watches no longer run", monitorLogFieldError, err)
	}
	if store := m.deps.WatchState; store != nil {
		// Only a metric's slot is named by the configuration; the others belong to
		// the watch whatever it declares.
		keepSlot := func(watch, slot string) bool {
			removed := watches[watch] && strings.HasPrefix(slot, metricStateSlotPrefix) && !slots[[2]string{watch, slot}]
			return keep(watch) && !removed
		}
		if err := store.RetainWatchRuntimeStates(keepSlot); err != nil {
			m.Logger.Error("drop runtime state of watches no longer run", monitorLogFieldError, err)
		}
	}
}

// restoreServiceIncidents hands each worker of a generation that has not
// started yet the open incidents of its service.
func restoreServiceIncidents(workers []*Worker, open map[string]serviceIncidents) {
	for _, w := range workers {
		if w == nil {
			continue
		}
		if incidents, ok := open[w.Service]; ok {
			w.restoreIncidents(incidents)
		}
	}
}

func (m *Monitor) stopGenerationLocked(final bool) {
	if m.genCancel == nil {
		return
	}
	m.genCancel()
	m.genWG.Wait()
	m.genCancel = nil
	if final && m.readiness != nil {
		m.readiness.MarkShuttingDown()
	}
}

func (m *Monitor) emitReloadError(msg string) {
	m.Logger.Warn("config reload rejected", monitorLogFieldError, msg)
	emitSafe(m.deps.Emit, Event{Kind: eventKindError, Action: eventActionReload, Message: msg})
}

// reloadConfigCompatibilityError reports a configuration change that cannot be
// applied while this daemon retains process-lifetime resources. Runtime holds
// the singleton and operation locks; state is the open persistent store.
func reloadConfigCompatibilityError(current, next *config.Config) string {
	if current == nil || next == nil {
		return ""
	}
	if current.Global.RuntimeDir() != next.Global.RuntimeDir() {
		return "engine.runtime changed; restart sermod"
	}
	if current.Global.StateDir() != next.Global.StateDir() {
		return "engine.state changed; restart sermod"
	}
	if !reflect.DeepEqual(current.Global.Raw[config.SectionWeb], next.Global.Raw[config.SectionWeb]) {
		return "web configuration changed; restart sermod"
	}
	return ""
}

// monitorTargetNames returns the settling keys of active workers and watches.
func monitorTargetNames(workers []*Worker, watches []*Watch) []string {
	names := make([]string, 0, len(workers)+len(watches))
	for _, w := range workers {
		if monitorTargetActive(w) {
			names = append(names, SettlingServiceKey(w.Service))
		}
	}
	for _, wt := range watches {
		if watchTargetActive(wt) {
			names = append(names, settlingKeyForWatch(wt))
		}
	}
	return names
}

// formatValidationIssues joins the first few validation findings for reload errors.
func formatValidationIssues(issues []config.Issue) string {
	msgs := make([]string, 0, min(len(issues), validationIssuePreviewLimit))
	for i, issue := range issues {
		if i >= validationIssuePreviewLimit {
			msgs = append(msgs, fmt.Sprintf("... and %d more", len(issues)-validationIssuePreviewLimit))
			break
		}
		msgs = append(msgs, issue.Msg)
	}
	return strings.Join(msgs, "; ")
}
