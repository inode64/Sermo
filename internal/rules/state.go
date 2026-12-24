package rules

import (
	"math"
	"slices"
	"time"

	"sermo/internal/cfgval"
)

const defaultBackoffFactor = 2

// maxUnwindowedActions bounds RecentActions for a policy with neither
// max_actions nor max_actions_window, where nothing would ever trim it. No gate
// reads that history: the cooldown stands on LastActionAt and CurrentBackoff, and
// a policy with max_actions never reaches this bound. The oldest entries lose only
// their share of the count `recent_actions` reports, which stops at this value.
const maxUnwindowedActions = 256

// Backoff grows the effective cooldown after consecutive remediations.
type Backoff struct {
	Initial time.Duration
	Factor  float64
	Max     time.Duration
}

// Policy is the resolved remediation policy that gates how often AUTOMATIC
// actions may run for a service.
type Policy struct {
	Cooldown         time.Duration
	MaxActions       int // 0 means unlimited
	MaxActionsWindow time.Duration
	Backoff          *Backoff // nil when disabled
}

// RemediationState is the per-service remediation history.
type RemediationState struct {
	LastActionAt   time.Time
	RecentActions  []time.Time
	CurrentBackoff time.Duration // 0 when backoff is disabled or has decayed
	// Unread marks a stored history that could not be read yet: the pacing in
	// force is unknown, so no automatic action may run on it.
	Unread bool
}

// RemediationReport is a read-only operator view of policy gating.
type RemediationReport struct {
	Allowed           bool
	Reason            string // cooldown | rate limit | unreadable history
	Cooldown          time.Duration
	EffectiveCooldown time.Duration
	CurrentBackoff    time.Duration
	LastActionAt      time.Time
	CooldownUntil     time.Time // zero when not in cooldown/backoff
	NextEligibleAt    time.Time // zero when currently allowed or unknown
	MaxActions        int
	MaxActionsWindow  time.Duration
	RecentActions     int
	// HeldRestart is the message of the guard refusing a restart or reload that
	// a firing rule asks for, "" when none is. The worker fills it: the policy
	// itself knows no guards.
	HeldRestart string
}

// Report returns whether an automatic remediation may run now and the timing
// fields that explain a suppression.
func (p Policy) Report(state *RemediationState, now time.Time) RemediationReport {
	if state == nil {
		state = &RemediationState{}
	}
	effective, until := p.cooldownStatus(state, now)
	recentActions, rateUntil := p.actionHistoryStatus(state, now)
	reason := ""
	switch {
	case state.Unread:
		reason = reasonUnread
	case !until.IsZero():
		reason = "cooldown"
	case p.rateLimited(recentActions):
		reason = reasonRateLimit
	}
	next := maxTime(until, rateUntil)
	if reason == "" {
		next = time.Time{}
	}
	return RemediationReport{
		Allowed:           reason == "",
		Reason:            reason,
		Cooldown:          p.Cooldown,
		EffectiveCooldown: effective,
		CurrentBackoff:    p.currentBackoff(state),
		LastActionAt:      state.LastActionAt,
		CooldownUntil:     until,
		NextEligibleAt:    next,
		MaxActions:        p.MaxActions,
		MaxActionsWindow:  p.MaxActionsWindow,
		RecentActions:     recentActions,
	}
}

// effectiveCooldown is the gate between actions: the configured cooldown, or the
// grown backoff when it is longer.
func (p Policy) effectiveCooldown(state *RemediationState) time.Duration {
	return max(p.currentBackoff(state), p.Cooldown)
}

// currentBackoff is the grown backoff as this policy allows it. The state
// outlives a reload, so it may hold a delay grown under a policy that has since
// dropped its backoff or lowered its max.
func (p Policy) currentBackoff(state *RemediationState) time.Duration {
	if p.Backoff == nil {
		return 0
	}
	if p.Backoff.Max > 0 {
		return min(state.CurrentBackoff, p.Backoff.Max)
	}
	return state.CurrentBackoff
}

func (p Policy) cooldownStatus(state *RemediationState, now time.Time) (effective time.Duration, until time.Time) {
	effective = p.effectiveCooldown(state)
	if effective <= 0 || state.LastActionAt.IsZero() {
		return effective, time.Time{}
	}
	if now.Sub(state.LastActionAt) < effective {
		return effective, state.LastActionAt.Add(effective)
	}
	return effective, time.Time{}
}

// actionHistoryStatus counts recent remediations and, when rate limiting is
// enabled, calculates when enough actions have expired. Report uses this once
// for both fields and supplies the same decision to Allow.
func (p Policy) actionHistoryStatus(state *RemediationState, now time.Time) (count int, until time.Time) {
	windowed := p.MaxActionsWindow > 0
	if p.MaxActions <= 0 || !windowed {
		return state.countWithin(now, p.MaxActionsWindow), time.Time{}
	}
	cutoff := now.Add(-p.MaxActionsWindow)
	relevant := make([]time.Time, 0, len(state.RecentActions))
	for _, actionAt := range state.RecentActions {
		if !actionAt.After(cutoff) {
			continue
		}
		relevant = append(relevant, actionAt)
	}
	count = len(relevant)
	if count < p.MaxActions {
		return count, time.Time{}
	}
	slices.SortFunc(relevant, func(a, b time.Time) int { return a.Compare(b) })
	until = relevant[len(relevant)-p.MaxActions].Add(p.MaxActionsWindow)
	if !now.Before(until) {
		until = time.Time{}
	}
	return count, until
}

func maxTime(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero():
		return a
	case a.After(b):
		return a
	default:
		return b
	}
}

// Allow decides whether an automatic action may run now, returning a reason when
// suppressed:
//
//  1. the stored history could not be read -> suppress;
//  2. else within cooldown of the last action -> suppress;
//  3. else max_actions reached inside the window -> suppress;
//  4. else allow.
func (p Policy) Allow(state *RemediationState, now time.Time) (bool, string) {
	report := p.Report(state, now)
	return report.Allowed, report.Reason
}

// AllowWithinCooldown decides whether the start owed to a service its own
// operation left stopped may run now. The cooldown and backoff exist to space
// disruptive actions, and that start disrupts nothing: the service is already
// down. max_actions stays the hard cap on automatic actions.
func (p Policy) AllowWithinCooldown(state *RemediationState, now time.Time) (bool, string) {
	switch report := p.Report(state, now); {
	case report.Reason == reasonUnread:
		return false, reasonUnread
	case p.rateLimited(report.RecentActions):
		return false, reasonRateLimit
	default:
		return true, ""
	}
}

const (
	// reasonRateLimit is the suppression reason once max_actions is reached.
	reasonRateLimit = "rate limit"
	// reasonUnread is the suppression reason while the stored history is unread.
	reasonUnread = "stored action history unreadable"
)

// rateLimited reports whether recent automatic actions reached max_actions.
func (p Policy) rateLimited(recent int) bool {
	return p.MaxActions > 0 && recent >= p.MaxActions
}

// Record updates the state after an executed automatic remediation: stamps the
// time, trims the rate-limit window or bounds a history no window trims, and
// grows the backoff if enabled.
// Blocked and preflight-failed operations must not call Record.
func (s *RemediationState) Record(now time.Time, p Policy) {
	s.LastActionAt = now
	s.RecentActions = append(s.RecentActions, now)
	switch {
	case p.MaxActionsWindow > 0:
		s.trimRecentActions(now.Add(-p.MaxActionsWindow))
	case p.MaxActions <= 0:
		s.RecentActions = s.RecentActions[max(len(s.RecentActions)-maxUnwindowedActions, 0):]
	}
	if p.Backoff != nil {
		s.growBackoff(p.Backoff)
	}
}

func (s *RemediationState) trimRecentActions(cutoff time.Time) {
	kept := s.RecentActions[:0]
	for _, t := range s.RecentActions {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	s.RecentActions = kept
}

// growBackoff advances the effective cooldown: initial, then ×factor each
// consecutive remediation, capped at max.
func (s *RemediationState) growBackoff(b *Backoff) {
	if s.CurrentBackoff <= 0 {
		s.CurrentBackoff = b.Initial
	} else {
		limit := b.Max
		if limit <= 0 {
			limit = time.Duration(math.MaxInt64)
		}
		// Cap before converting: an overflowing float-to-duration conversion
		// can turn the backoff negative and bypass the extended cooldown.
		next := float64(s.CurrentBackoff) * b.Factor
		if next >= float64(limit) {
			s.CurrentBackoff = limit
		} else {
			s.CurrentBackoff = time.Duration(next)
		}
	}
	if b.Max > 0 {
		s.CurrentBackoff = min(s.CurrentBackoff, b.Max)
	}
}

// Recover resets the backoff after a healthy cycle with no firing rule.
func (s *RemediationState) Recover() {
	s.CurrentBackoff = 0
}

// RecoverAfterCooldown is Recover for an owner with no healthy cycle to reset on
// at once: a watch whose episodes end and return. It waits for the cooldown the
// backoff set to run out, so the cooldown in force is never cut short and a
// target that flaps keeps paying for it.
func (p Policy) RecoverAfterCooldown(state *RemediationState, now time.Time) {
	if _, until := p.cooldownStatus(state, now); until.IsZero() {
		state.Recover()
	}
}

func (s *RemediationState) countWithin(now time.Time, window time.Duration) int {
	if window <= 0 {
		return len(s.RecentActions)
	}
	cutoff := now.Add(-window)
	n := 0
	for _, t := range s.RecentActions {
		if t.After(cutoff) {
			n++
		}
	}
	return n
}

// ParsePolicy reads the resolved `policy` section into a Policy.
func ParsePolicy(tree map[string]any) Policy {
	p := Policy{}
	section, ok := tree[SectionPolicy].(map[string]any)
	if !ok {
		return p
	}
	p.Cooldown = cfgval.Duration(section[PolicyKeyCooldown])
	p.MaxActionsWindow = cfgval.Duration(section[PolicyKeyMaxActionsWindow])
	if n, ok := cfgval.Int(section[PolicyKeyMaxActions]); ok {
		p.MaxActions = n
	}
	if bo, ok := section[PolicyKeyBackoff].(map[string]any); ok {
		b := &Backoff{
			Initial: cfgval.Duration(bo[BackoffKeyInitial]),
			Factor:  floatOrZero(bo[BackoffKeyFactor]),
			Max:     cfgval.Duration(bo[BackoffKeyMax]),
		}
		if b.Factor <= 0 {
			b.Factor = defaultBackoffFactor
		}
		p.Backoff = b
	}
	return p
}

func floatOrZero(v any) float64 {
	f, _ := cfgval.Float(v)
	return f
}
