package app

import (
	"maps"
	"slices"
	"time"

	"sermo/internal/metrics"
	"sermo/internal/rules"
	"sermo/internal/severity"
	"sermo/internal/state"
)

// watchEdges is what a stateful watcher has already reported, per PID or per
// path. A reload rebuilds the watcher, and without this memory everything it
// reported would run its hook, notification or kill again.
type watchEdges interface {
	// edgeMemory returns what the watcher replacing this one adopts.
	edgeMemory() any
	adoptEdgeMemory(memory any)
}

// watchSnapshot preserves per-watch window and policy pacing state across reload.
type watchSnapshot struct {
	state           rules.WindowState
	policyState     rules.RemediationState
	firing          bool
	unavailable     bool
	lastNotifyAt    time.Time
	legacyNotified  bool
	transitionHeard severity.Level
	settled         bool
	stateLoaded     bool
	stateRestored   bool
	persistedState  state.WatchRuntimeRecord
	edges           any
	edgesConfigID   string

	// The outage not yet announced goes on through a reload. everAvailable does
	// not: a rebuilt rate check has no baseline again.
	unavailableStreak int
	unavailableSince  time.Time
}

type watchStateKey struct {
	name string
	slot string
}

func captureWatchState(watches []*Watch) map[watchStateKey]watchSnapshot {
	out := make(map[watchStateKey]watchSnapshot, len(watches))
	for _, w := range watches {
		snap := watchSnapshot{
			firing:          w.firing,
			unavailable:     w.unavailable,
			lastNotifyAt:    w.lastNotifyAt,
			legacyNotified:  w.legacyNotified,
			transitionHeard: w.transitionHeard,
			settled:         w.settled,
			stateLoaded:     w.stateLoaded,
			stateRestored:   w.stateRestored,
			persistedState:  w.persistedState,
			policyState:     *cloneRemediationState(&w.policyState),

			unavailableStreak: w.unavailableStreak,
			unavailableSince:  w.unavailableSince,
		}
		if cloned := w.state.Clone(); cloned != nil {
			snap.state = *cloned
		}
		if w.edges != nil {
			snap.edges, snap.edgesConfigID = w.edges.edgeMemory(), w.configID
		}
		out[watchStateKey{name: w.runtimeStateName(), slot: w.runtimeStateSlot()}] = snap
	}
	return out
}

// applyWatchState transfers the captured state to the new generation.
func applyWatchState(watches []*Watch, saved map[watchStateKey]watchSnapshot) {
	for _, w := range watches {
		snap, ok := saved[watchStateKey{name: w.runtimeStateName(), slot: w.runtimeStateSlot()}]
		if !ok {
			continue
		}
		w.state = snap.state
		w.firing = snap.firing
		w.unavailable = snap.unavailable
		w.unavailableStreak = snap.unavailableStreak
		w.unavailableSince = snap.unavailableSince
		w.lastNotifyAt = snap.lastNotifyAt
		w.legacyNotified = snap.legacyNotified
		w.transitionHeard = snap.transitionHeard
		w.settled = snap.settled
		w.stateLoaded = snap.stateLoaded
		w.stateRestored = snap.stateRestored
		w.persistedState = snap.persistedState
		w.policyState = snap.policyState
		// Edges a changed check established describe other processes.
		if w.edges != nil && snapshotConfigMatches(w.configID, snap.edgesConfigID) {
			w.edges.adoptEdgeMemory(snap.edges)
		}
	}
}

// workerSnapshot preserves per-service runtime state across a config reload.
type workerSnapshot struct {
	pendingSupervisors map[string]string
	cycle              int
	remediation        *rules.RemediationState
	windows            map[string]*rules.WindowState
	libBaseline        *artifactBaselineState
	checkEpisodes      map[string]checkEpisode
	owedStart          *owedStart
	// A refusal keeps its retry time and a held recovery its incident: without
	// them every reload re-runs and re-announces a refused remediation, and an
	// episode an undecided cycle ended never sends its recovery.
	refusedRemediations map[string]remediationRefusal
	restoredRules       map[string]heldRecovery
}

func captureWorkerState(workers []*Worker) map[string]workerSnapshot {
	out := make(map[string]workerSnapshot, len(workers))
	for _, w := range workers {
		snap := workerSnapshot{cycle: w.cycle}
		if w.renewal != nil {
			snap.pendingSupervisors = maps.Clone(w.renewal.pending)
		}
		if w.State != nil {
			snap.remediation = cloneRemediationState(w.State)
		}
		if len(w.windows) > 0 {
			snap.windows = cloneWindowStates(w.windows)
		}
		// The `changed:` baseline carries both file fingerprints and app
		// versions, so a pending library or app upgrade survives the reload.
		snap.libBaseline = w.libBaseline.snapshot()
		if len(w.checkEpisodes) > 0 {
			snap.checkEpisodes = maps.Clone(w.checkEpisodes)
		}
		// A reload during the residuals' drain must not leave the service down
		// for the cooldown.
		snap.owedStart = w.owedStart
		snap.refusedRemediations = maps.Clone(w.refusedRemediations)
		snap.restoredRules = maps.Clone(w.restoredRules)
		out[w.Service] = snap
	}
	return out
}

// applyWorkerState transfers the captured state to the new generation.
func applyWorkerState(workers []*Worker, saved map[string]workerSnapshot) {
	for _, w := range workers {
		snap, ok := saved[w.Service]
		if !ok {
			continue
		}
		w.cycle = snap.cycle
		w.renewal.restore(w.Service, snap.pendingSupervisors)
		if snap.remediation != nil {
			w.State = snap.remediation
		}
		if snap.windows != nil {
			w.windows = snap.windows
		}
		if snap.libBaseline != nil {
			if w.libBaseline == nil {
				w.libBaseline = NewArtifactBaseline()
			}
			w.libBaseline.restore(*snap.libBaseline)
		}
		if snap.checkEpisodes != nil {
			w.checkEpisodes = snap.checkEpisodes
		}
		w.owedStart = snap.owedStart
		w.refusedRemediations = keepRuleState(w.Rules, snap.refusedRemediations)
		w.restoredRules = keepRuleState(w.Rules, snap.restoredRules)
	}
}

// keepRuleState returns the per-rule state of the rules the new generation
// still has; a rule the reload removed has nothing left to retry or recover.
func keepRuleState[T any](current []rules.Rule, saved map[string]T) map[string]T {
	var out map[string]T
	for _, r := range current {
		if v, ok := saved[r.Name]; ok {
			if out == nil {
				out = make(map[string]T, len(saved))
			}
			out[r.Name] = v
		}
	}
	return out
}

// resetRemovedServiceMetrics drops the in-memory metric state of services the
// new generation no longer runs. The collector and the sampler both outlive
// every reload, and each only trims a service when it records it again, so a
// removed or renamed service would otherwise stay in memory for good.
func resetRemovedServiceMetrics(collector *metrics.Collector, sampler *ServiceMetricSampler, oldWorkers, newWorkers []*Worker) {
	oldNames := workerServiceNames(oldWorkers)
	newNames := workerServiceNames(newWorkers)
	for name := range oldNames {
		if newNames[name] {
			continue
		}
		if collector != nil {
			collector.ForgetService(name)
		}
		sampler.Forget(name)
	}
}

func workerServiceNames(workers []*Worker) map[string]bool {
	names := make(map[string]bool, len(workers))
	for _, w := range workers {
		names[w.Service] = true
	}
	return names
}

func cloneRemediationState(s *rules.RemediationState) *rules.RemediationState {
	if s == nil {
		return nil
	}
	out := *s
	if len(s.RecentActions) > 0 {
		out.RecentActions = slices.Clone(s.RecentActions)
	}
	return &out
}

func cloneWindowStates(in map[string]*rules.WindowState) map[string]*rules.WindowState {
	out := make(map[string]*rules.WindowState, len(in))
	for name, ws := range in {
		out[name] = ws.Clone()
	}
	return out
}
