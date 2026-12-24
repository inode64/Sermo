package app

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/locks"
	"sermo/internal/operation"
	"sermo/internal/rules"
)

// maxRefusalInterval caps how far apart an unchanged refusal is
// audited. A guard that keeps refusing for the same reason (host
// infrastructure, logged-in users, a dependency that must stay up) usually
// will until an operator acts, and auditing it every cooldown only buries the
// event log; once a day still shows the rule wants to act.
const maxRefusalInterval = 24 * time.Hour

// configurationRecheckInterval paces the configuration check while a refusal by
// the config preflight waits: often enough that a fixed file is retried within
// about a minute instead of after the whole cooldown, rarely enough that a
// slow config test (named-checkconf -z, a JAR walk) stays off most cycles.
const configurationRecheckInterval = time.Minute

type remediationRefusal struct {
	guard, reason string
	retryAt       time.Time
	attempted     bool
	preflight     bool
	// configPreflight marks an engine refusal by the required config
	// preflight: the configuration check that repeats that command can
	// release it, as a cleared guard releases a guard refusal.
	configPreflight bool
	// repeats counts the audits of this same refusal after the first:
	// each one doubles the wait before the next.
	repeats int
	// held is the block message while the guard refuses the renewal of the
	// service; "" once it clears, although the refusal itself is kept for its
	// audit spacing until the action runs or the rule recovers.
	held string
}

// Retry and notification decisions compare causes. Command diagnostics often
// include the PID of each invocation and its timestamp. Keep exit codes,
// configuration line numbers and the complete audit message intact.
var (
	preflightProcessID = regexp.MustCompile(`(?i)\b((?:pid|tid)[ =:]+)\d+\b`)
	preflightTimestamp = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
)

func preflightCause(message string) string {
	message = preflightProcessID.ReplaceAllString(message, "${1}<id>")
	return preflightTimestamp.ReplaceAllString(message, "<timestamp>")
}

// recordEngineRefusal records an operation the engine refused (a failed
// preflight, a blocked or skipped action) for its retry after the cooldown.
func (w *Worker) recordEngineRefusal(rule string, result operation.Result, at time.Time) {
	reason := result.Message
	repeats := 0
	if result.Status == operation.ResultPreflightFailed {
		// The summary is identical for every failed preflight. Its audit
		// details identify which check refused this attempt and why.
		reason = preflightCause(result.AuditMessage())
		if previous := w.refusedRemediations[rule]; previous.preflight && previous.reason == reason {
			repeats = previous.repeats + 1
		}
	}
	wait := refusalInterval(w.Policy.Cooldown, repeats)
	if until, ok := locksExpire(result.Locks); ok {
		wait = min(wait, max(until.Sub(at), 0))
	}
	w.recordRefusalAfter(rule, "", reason, at, wait, repeats)
	if refusal, ok := w.refusedRemediations[rule]; ok && result.Status == operation.ResultPreflightFailed {
		refusal.preflight = true
		refusal.configPreflight = refusedByConfigPreflight(result)
		w.refusedRemediations[rule] = refusal
	}
}

// locksExpire is when every lock that blocked an operation has expired. An
// operation or group lock is a lease bounded by its holder's operation
// timeout, so the refused action is retried when the lease ends rather than a
// whole cooldown later: rpcbind, blocked a few seconds by rpc-statd's restart
// in their shared group, waited 30 minutes. A lock without an expiry keeps the
// cooldown.
func locksExpire(held []locks.Lock) (time.Time, bool) {
	var until time.Time
	for _, lock := range held {
		if lock.ExpiresAt.IsZero() {
			return time.Time{}, false
		}
		if lock.ExpiresAt.After(until) {
			until = lock.ExpiresAt
		}
	}
	return until, !until.IsZero()
}

func refusedByConfigPreflight(result operation.Result) bool {
	if result.Status != operation.ResultPreflightFailed {
		return false
	}
	configFailed := false
	for _, check := range result.Checks {
		if check.OK || check.Optional {
			continue
		}
		if check.Check != config.ServiceMonitorKeyConfig {
			return false
		}
		configFailed = true
	}
	return configFailed
}

// configurationFixed reports that a config-preflight refusal no longer holds:
// the configuration check, which runs the same command, ran this cycle and
// passed. Without a fresh pass the refusal keeps its retry time.
func (w *Worker) configurationFixed(refusal remediationRefusal, cache map[string]checks.Result) bool {
	if !refusal.configPreflight || (w.cycleRan != nil && !w.cycleRan[config.ConfigurationCheckName]) {
		return false
	}
	result, ok := cache[config.ConfigurationCheckName]
	return ok && !result.Skipped && result.Healthy()
}

// configurationRecheckDue returns the configuration check to run this cycle
// beyond its own interval while a config-preflight refusal waits, at most once
// per configurationRecheckInterval.
func (w *Worker) configurationRecheckDue(built []checks.Built, at time.Time) []checks.Built {
	if w.cycleRan[config.ConfigurationCheckName] || at.Before(w.configurationRecheckAt) || !w.configRefusalWaiting() {
		return nil
	}
	for _, b := range built {
		if b.Check.Name() == config.ConfigurationCheckName {
			w.configurationRecheckAt = at.Add(configurationRecheckInterval)
			return []checks.Built{b}
		}
	}
	return nil
}

func (w *Worker) configRefusalWaiting() bool {
	for _, refusal := range w.refusedRemediations {
		if refusal.guard == "" && refusal.configPreflight {
			return true
		}
	}
	return false
}

func (w *Worker) recordRefusalAfter(rule, guard, reason string, at time.Time, wait time.Duration, repeats int) {
	if w.refusedRemediations == nil {
		w.refusedRemediations = make(map[string]remediationRefusal)
	}
	w.refusedRemediations[rule] = remediationRefusal{guard: guard, reason: reason, retryAt: at.Add(wait),
		attempted: guard == "" || w.refusedRemediations[rule].attempted, repeats: repeats}
}

// refusalInterval is the wait before the repeats-th re-audit of an
// unchanged refusal: the cooldown, doubled each time, never longer than
// maxRefusalInterval nor shorter than the cooldown itself.
func refusalInterval(cooldown time.Duration, repeats int) time.Duration {
	ceiling := max(cooldown, maxRefusalInterval)
	wait := cooldown
	for range repeats {
		if wait >= ceiling/2 {
			return ceiling
		}
		wait *= 2
	}
	return wait
}

// holdRenewal records what holds back a rule's restart or reload, or with an
// empty message that nothing does any more.
func (w *Worker) holdRenewal(rule, message string) {
	if refusal, ok := w.refusedRemediations[rule]; ok && refusal.held != message {
		refusal.held = message
		w.refusedRemediations[rule] = refusal
	}
}

// heldRestart is the guard message of a renewal held back now, the first by
// rule name when several are.
func (w *Worker) heldRestart() string {
	for _, rule := range slices.Sorted(maps.Keys(w.refusedRemediations)) {
		if held := w.refusedRemediations[rule].held; held != "" {
			return held
		}
	}
	return ""
}

func (w *Worker) refuseGuard(ctx context.Context, ev *rules.Evaluator, firing firingRule, action string, block rules.GuardBlock, at time.Time) {
	previous, exists := w.refusedRemediations[firing.Name]
	unchanged := exists && previous.guard == block.Rule && previous.reason == block.Reason
	if !unchanged || !at.Before(previous.retryAt) {
		// The guard is still read every cycle, so a new reason is audited at
		// once and a cleared guard releases the action; only the repetition of
		// the same refusal is spaced out.
		repeats := 0
		if unchanged {
			repeats = previous.repeats + 1
		}
		w.recordRefusalAfter(firing.Name, block.Rule, block.Reason, at, refusalInterval(w.Policy.Cooldown, repeats), repeats)
		event := Event{Kind: eventKindSuppressed, Severity: firing.severity, Rule: firing.Name,
			Action: action, Status: string(operation.ResultBlocked)}
		event.Message = "guard: " + block.MessageWith(w.expandRuntime(block.Reason, event))
		w.emitLiteral(event)
	}
	if action == string(rules.ActionRestart) || action == string(rules.ActionReload) {
		w.holdRenewal(firing.Name, w.expandRuntime(block.Reason, Event{Rule: firing.Name, Action: action}))
	}
	// Cooldown limits repeated refusals, not the alert for a graver incident.
	if firing.escalated {
		w.emitAlerts(ctx, ev, firing.Rule, true, firing.change, firing.severity)
	}
}
