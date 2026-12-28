package app

import (
	"maps"
	"reflect"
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
	notifyOwed      bool
	recoveryOwed    owedRecovery
	transitionsOwed []owedTransition
	legacyNotified  bool
	transitionHeard severity.Level
	settled         bool
	stateLoaded     bool
	stateRestored   bool
	stateDirty      bool
	persistedState  state.WatchRuntimeRecord
	edges           any
	configID        string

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
			notifyOwed:      w.notifyOwed,
			recoveryOwed:    w.recoveryOwed,
			transitionsOwed: w.transitionsOwed,
			legacyNotified:  w.legacyNotified,
			transitionHeard: w.transitionHeard,
			settled:         w.settled,
			stateLoaded:     w.stateLoaded,
			stateRestored:   w.stateRestored,
			stateDirty:      w.stateDirty,
			persistedState:  w.persistedState,
			policyState:     *cloneRemediationState(&w.policyState),
			configID:        w.configID,

			unavailableStreak: w.unavailableStreak,
			unavailableSince:  w.unavailableSince,
		}
		if cloned := w.state.Clone(); cloned != nil {
			snap.state = *cloned
		}
		if w.edges != nil {
			snap.edges = w.edges.edgeMemory()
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
		w.lastNotifyAt, w.notifyOwed = snap.lastNotifyAt, snap.notifyOwed
		w.recoveryOwed, w.transitionsOwed = snap.recoveryOwed, snap.transitionsOwed
		w.legacyNotified = snap.legacyNotified
		w.transitionHeard = snap.transitionHeard
		w.settled = snap.settled
		w.stateLoaded = snap.stateLoaded
		w.stateRestored, w.stateDirty = snap.stateRestored, snap.stateDirty
		w.persistedState = snap.persistedState
		w.policyState = snap.policyState
		// The matches and the edges of a changed check describe something else.
		if !snapshotConfigMatches(w.configID, snap.configID) {
			forgetMatches(&w.state)
		} else if w.edges != nil {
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
	// conditions tells which windows still count what they counted.
	conditions map[string]ruleCondition
	// windowsUnread marks windows of a generation that never read the stored
	// ones: they hold only what it observed itself.
	windowsUnread bool
}

// ruleCondition is what a rule's window counts: its condition and the definition
// of each check the condition reads.
type ruleCondition struct {
	when   map[string]any
	checks map[string]any
}

func (c ruleCondition) equal(old ruleCondition) bool {
	return reflect.DeepEqual(c.when, old.when) && reflect.DeepEqual(c.checks, old.checks)
}

func (w *Worker) ruleConditions() map[string]ruleCondition {
	out := make(map[string]ruleCondition, len(w.Rules))
	for _, r := range w.Rules {
		var read []ruleCheckCandidate
		collectRuleCheckCandidates(r.If, &read)
		condition := ruleCondition{when: r.If, checks: make(map[string]any, len(read))}
		for _, c := range read {
			if c.ref != "" { // an inline metric is part of the condition
				condition.checks[c.ref] = w.MetricChecks[c.ref]
			}
		}
		out[r.Name] = condition
	}
	return out
}

// adoptWindows takes over the old generation's windows and held recoveries. A
// window counts matches of one condition, so a rule whose condition changed starts
// counting again.
func (w *Worker) adoptWindows(snap workerSnapshot) {
	windows := keepRuleState(w.Rules, snap.windows)
	for name, condition := range w.ruleConditions() {
		if window := windows[name]; window != nil && !condition.equal(snap.conditions[name]) {
			forgetMatches(window)
		}
	}
	stored, held := w.windows, w.restoredRules
	w.windows, w.restoredRules = windows, keepRuleState(w.Rules, snap.restoredRules)
	switch {
	case !snap.windowsUnread:
		w.windowStore = nil
	case w.windowStore == nil:
		// This generation read what the old one could not.
		w.adoptStored(stored, held)
	}
}

// forgetMatches drops the matches a window counted for another condition. Only
// an observation may close an open episode, so that one stays.
func forgetMatches(window *rules.WindowState) {
	if window.Firing() {
		window.Unobserved()
		return
	}
	*window = rules.WindowState{}
}

func captureWorkerState(workers []*Worker) map[string]workerSnapshot {
	out := make(map[string]workerSnapshot, len(workers))
	for _, w := range workers {
		snap := workerSnapshot{cycle: w.cycle, conditions: w.ruleConditions(), windowsUnread: w.windowStore != nil}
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
		snap.checkEpisodes = maps.Clone(w.checkEpisodes)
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
		w.adoptWindows(snap)
		if snap.libBaseline != nil {
			if w.libBaseline == nil {
				w.libBaseline = NewArtifactBaseline()
			}
			w.libBaseline.restore(*snap.libBaseline)
		}
		// None is an answer too: a snapshot of an observe-only cycle holds a
		// failure nobody has announced yet.
		w.checkEpisodes = snap.checkEpisodes
		w.owedStart = snap.owedStart
		w.refusedRemediations = keepRuleState(w.Rules, snap.refusedRemediations)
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
// new generation no longer runs. The two collectors, the rules' and the live
// view's, and the sampler outlive every reload, and each only trims a service
// when it records it again, so a removed or renamed service would otherwise stay
// in memory for good.
func resetRemovedServiceMetrics(collector, live *metrics.Collector, sampler *ServiceMetricSampler, oldWorkers, newWorkers []*Worker) {
	oldNames := workerServiceNames(oldWorkers)
	newNames := workerServiceNames(newWorkers)
	for name := range oldNames {
		if newNames[name] {
			continue
		}
		for _, c := range []*metrics.Collector{collector, live} {
			if c != nil {
				c.ForgetService(name)
			}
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
