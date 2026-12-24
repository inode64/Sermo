package rules

import (
	"math"
	"testing"
	"time"
)

var t0 = time.Date(2026, 6, 6, 12, 0, 0, 0, time.UTC)

// recordActions returns a RemediationState with an action recorded at each time,
// each under a policy carrying the given max-actions window.
func recordActions(window time.Duration, times ...time.Time) *RemediationState {
	st := &RemediationState{}
	for _, at := range times {
		st.Record(at, Policy{MaxActionsWindow: window})
	}
	return st
}

func TestPolicyCooldown(t *testing.T) {
	p := Policy{Cooldown: time.Minute}
	st := &RemediationState{LastActionAt: t0}

	if ok, reason := p.Allow(st, t0.Add(30*time.Second)); ok || reason != "cooldown" {
		t.Fatalf("within cooldown: ok=%v reason=%q, want suppressed/cooldown", ok, reason)
	}
	if ok, _ := p.Allow(st, t0.Add(2*time.Minute)); !ok {
		t.Fatal("after cooldown: should allow")
	}
}

func TestPolicyFirstActionAllowed(t *testing.T) {
	p := Policy{Cooldown: time.Minute}
	if ok, _ := p.Allow(&RemediationState{}, t0); !ok {
		t.Fatal("first action (no history) should be allowed")
	}
}

func TestPolicyAllowNilState(t *testing.T) {
	p := Policy{Cooldown: time.Minute, MaxActions: 2, MaxActionsWindow: time.Hour}
	ok, reason := p.Allow(nil, t0)
	if !ok || reason != "" {
		t.Fatalf("Allow(nil) = %v, %q; want allowed like Report(nil)", ok, reason)
	}
}

func TestPolicyMaxActions(t *testing.T) {
	p := Policy{MaxActions: 2, MaxActionsWindow: time.Hour}
	st := recordActions(time.Hour, t0, t0.Add(time.Minute))

	if ok, reason := p.Allow(st, t0.Add(2*time.Minute)); ok || reason != "rate limit" {
		t.Fatalf("at max_actions: ok=%v reason=%q, want suppressed/rate limit", ok, reason)
	}
	// Once the window slides past the old actions, allow again.
	if ok, _ := p.Allow(st, t0.Add(2*time.Hour)); !ok {
		t.Fatal("after window slides, should allow")
	}
}

func TestRecordTrimsWindow(t *testing.T) {
	st := &RemediationState{}
	st.Record(t0, Policy{MaxActionsWindow: time.Hour})
	st.Record(t0.Add(2*time.Hour), Policy{MaxActionsWindow: time.Hour}) // first entry now outside the window
	if len(st.RecentActions) != 1 {
		t.Fatalf("RecentActions = %d, want 1 (old entry trimmed)", len(st.RecentActions))
	}
	if !st.LastActionAt.Equal(t0.Add(2 * time.Hour)) {
		t.Errorf("LastActionAt = %v", st.LastActionAt)
	}
}

// A policy with no rate limit has no window to trim its history by: it stops at
// maxUnwindowedActions instead of growing for the life of the service, and the
// cooldown it depends on does not read that history.
func TestRecordBoundsHistoryWithoutRateLimit(t *testing.T) {
	p := Policy{Cooldown: time.Hour}
	st := &RemediationState{}
	at := t0
	for range maxUnwindowedActions + 10 {
		at = at.Add(2 * time.Hour)
		st.Record(at, p)
	}
	if len(st.RecentActions) != maxUnwindowedActions {
		t.Fatalf("RecentActions = %d, want the newest %d", len(st.RecentActions), maxUnwindowedActions)
	}
	if !st.RecentActions[maxUnwindowedActions-1].Equal(at) || !st.LastActionAt.Equal(at) {
		t.Fatalf("newest action = %v, last action = %v, want %v", st.RecentActions[maxUnwindowedActions-1], st.LastActionAt, at)
	}
	if ok, reason := p.Allow(st, at.Add(time.Minute)); ok || reason != "cooldown" {
		t.Fatalf("Allow within the cooldown = %v, %q; want it to stay in force", ok, reason)
	}
}

// The bound applies only where nothing counts the history: a rate limit keeps
// every action it reads, however large it is.
func TestRecordKeepsEveryActionARateLimitCounts(t *testing.T) {
	maxActions := maxUnwindowedActions + 10
	for name, p := range map[string]Policy{
		"windowed":    {MaxActions: maxActions, MaxActionsWindow: 100 * 24 * time.Hour},
		"no window":   {MaxActions: maxActions},
		"window only": {MaxActionsWindow: 100 * 24 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			st := &RemediationState{}
			at := t0
			for range maxActions {
				at = at.Add(time.Minute)
				st.Record(at, p)
			}
			if len(st.RecentActions) != maxActions {
				t.Fatalf("RecentActions = %d, want all %d", len(st.RecentActions), maxActions)
			}
			if ok, reason := p.Allow(st, at.Add(time.Minute)); p.MaxActions > 0 && (ok || reason != "rate limit") {
				t.Fatalf("Allow at the limit = %v, %q; want the rate limit in force", ok, reason)
			}
		})
	}
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	p := Policy{Cooldown: time.Minute, Backoff: &Backoff{Initial: time.Minute, Factor: 2, Max: 5 * time.Minute}}
	st := &RemediationState{}

	st.Record(t0, p)
	if st.CurrentBackoff != time.Minute {
		t.Fatalf("first backoff = %v, want 1m", st.CurrentBackoff)
	}
	st.Record(t0, p)
	if st.CurrentBackoff != 2*time.Minute {
		t.Fatalf("second backoff = %v, want 2m", st.CurrentBackoff)
	}
	st.Record(t0, p) // 4m
	st.Record(t0, p) // 8m -> capped at 5m
	if st.CurrentBackoff != 5*time.Minute {
		t.Fatalf("backoff = %v, want capped at 5m", st.CurrentBackoff)
	}
}

func TestBackoffExtendsEffectiveCooldown(t *testing.T) {
	p := Policy{Cooldown: time.Minute, Backoff: &Backoff{Initial: 10 * time.Minute, Factor: 2}}
	st := &RemediationState{}
	st.Record(t0, p) // CurrentBackoff = 10m, LastActionAt = t0

	// 5 minutes later: past the 1m cooldown, but inside the 10m backoff.
	if ok, reason := p.Allow(st, t0.Add(5*time.Minute)); ok || reason != "cooldown" {
		t.Fatalf("within backoff: ok=%v reason=%q, want suppressed/cooldown", ok, reason)
	}
	// 11 minutes later: past the backoff.
	if ok, _ := p.Allow(st, t0.Add(11*time.Minute)); !ok {
		t.Fatal("after backoff window: should allow")
	}
}

// The state outlives a reload, so the policy now in force, not the one that grew
// the delay, decides how much of it still holds.
func TestBackoffFollowsThePolicyInForce(t *testing.T) {
	grown := Policy{Cooldown: time.Minute, Backoff: &Backoff{Initial: 4 * time.Hour, Factor: 2}}
	for _, tc := range []struct {
		name          string
		backoff       *Backoff
		current, cool time.Duration
	}{
		{"removed", nil, 0, time.Minute},
		{"lower max", &Backoff{Initial: time.Minute, Factor: 2, Max: 10 * time.Minute}, 10 * time.Minute, 10 * time.Minute},
		{"higher max", &Backoff{Initial: time.Minute, Factor: 2, Max: 8 * time.Hour}, 4 * time.Hour, 4 * time.Hour},
		{"no max", &Backoff{Initial: time.Minute, Factor: 2}, 4 * time.Hour, 4 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &RemediationState{}
			st.Record(t0, grown)
			p := Policy{Cooldown: time.Minute, Backoff: tc.backoff}
			rep := p.Report(st, t0)
			if rep.CurrentBackoff != tc.current || rep.EffectiveCooldown != tc.cool {
				t.Fatalf("report backoff = %s, cooldown = %s; want %s, %s", rep.CurrentBackoff, rep.EffectiveCooldown, tc.current, tc.cool)
			}
			if ok, _ := p.Allow(st, t0.Add(tc.cool)); !ok {
				t.Fatalf("Allow after %s = false, want the action allowed", tc.cool)
			}
			if ok, _ := p.Allow(st, t0.Add(tc.cool-time.Second)); ok {
				t.Fatalf("Allow before %s = true, want the cooldown to hold", tc.cool)
			}
		})
	}
}

func TestBackoffCapsBeforeDurationOverflow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		initial time.Duration
		factor  float64
		limit   time.Duration
		want    time.Duration
	}{
		{name: "large factor", initial: time.Minute, factor: 1e20, limit: time.Hour, want: time.Hour},
		{name: "maximum duration", initial: time.Duration(math.MaxInt64 / 2), factor: 2, limit: time.Duration(math.MaxInt64), want: time.Duration(math.MaxInt64)},
		{name: "unbounded policy", initial: time.Minute, factor: 1e20, want: time.Duration(math.MaxInt64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := Policy{Cooldown: time.Minute, Backoff: &Backoff{Initial: tc.initial, Factor: tc.factor, Max: tc.limit}}
			st := &RemediationState{}
			st.Record(t0, policy)
			for range 2 {
				st.Record(t0, policy)
				if st.CurrentBackoff != tc.want {
					t.Fatalf("backoff = %s, want %s", st.CurrentBackoff, tc.want)
				}
				if allowed, _ := policy.Allow(st, t0.Add(2*time.Minute)); allowed {
					t.Fatal("overflow must not permit remediation before the capped backoff expires")
				}
			}
		})
	}
}

func TestPolicyReportCooldownUntil(t *testing.T) {
	p := Policy{Cooldown: time.Minute}
	st := &RemediationState{LastActionAt: t0}
	rep := p.Report(st, t0.Add(30*time.Second))
	if rep.Allowed || rep.Reason != "cooldown" {
		t.Fatalf("Report = %+v, want suppressed cooldown", rep)
	}
	wantUntil := t0.Add(time.Minute)
	if !rep.CooldownUntil.Equal(wantUntil) {
		t.Fatalf("CooldownUntil = %v, want %v", rep.CooldownUntil, wantUntil)
	}
	if !rep.NextEligibleAt.Equal(wantUntil) {
		t.Fatalf("NextEligibleAt = %v, want %v", rep.NextEligibleAt, wantUntil)
	}
	if rep.EffectiveCooldown != time.Minute {
		t.Fatalf("EffectiveCooldown = %v", rep.EffectiveCooldown)
	}
}

func TestPolicyReportRateLimit(t *testing.T) {
	p := Policy{MaxActions: 2, MaxActionsWindow: time.Hour}
	st := recordActions(time.Hour, t0, t0.Add(time.Minute))
	rep := p.Report(st, t0.Add(2*time.Minute))
	if rep.Allowed || rep.Reason != "rate limit" || rep.RecentActions != 2 {
		t.Fatalf("Report = %+v", rep)
	}
	wantUntil := t0.Add(time.Hour)
	if !rep.NextEligibleAt.Equal(wantUntil) {
		t.Fatalf("NextEligibleAt = %v, want %v", rep.NextEligibleAt, wantUntil)
	}
}

func TestPolicyReportRateLimitNextEligibleAfterEnoughActionsExpire(t *testing.T) {
	p := Policy{MaxActions: 2, MaxActionsWindow: time.Hour}
	st := recordActions(time.Hour, t0, t0.Add(time.Minute), t0.Add(2*time.Minute))

	rep := p.Report(st, t0.Add(3*time.Minute))
	if rep.Allowed || rep.Reason != "rate limit" {
		t.Fatalf("Report = %+v, want rate limit", rep)
	}
	wantUntil := t0.Add(time.Hour + time.Minute)
	if !rep.NextEligibleAt.Equal(wantUntil) {
		t.Fatalf("NextEligibleAt = %v, want %v", rep.NextEligibleAt, wantUntil)
	}
}

func TestPolicyReportRateLimitSortsRestoredHistory(t *testing.T) {
	p := Policy{MaxActions: 2, MaxActionsWindow: time.Hour}
	st := &RemediationState{RecentActions: []time.Time{
		t0.Add(2 * time.Minute),
		t0,
		t0.Add(time.Minute),
	}}
	rep := p.Report(st, t0.Add(3*time.Minute))
	wantUntil := t0.Add(time.Hour + time.Minute)
	if rep.Allowed || rep.Reason != "rate limit" || !rep.NextEligibleAt.Equal(wantUntil) {
		t.Fatalf("Report = %+v, want rate limit until %v", rep, wantUntil)
	}
	if !st.RecentActions[0].Equal(t0.Add(2 * time.Minute)) {
		t.Fatalf("Report reordered persisted history: %v", st.RecentActions)
	}
}

func TestPolicyReportMatchesAllow(t *testing.T) {
	tests := []struct {
		name   string
		policy Policy
		state  RemediationState
		now    time.Time
	}{
		{name: "allowed", policy: Policy{Cooldown: time.Minute}, now: t0},
		{name: "cooldown", policy: Policy{Cooldown: time.Minute}, state: RemediationState{LastActionAt: t0}, now: t0.Add(time.Second)},
		{name: "windowed rate limit", policy: Policy{MaxActions: 2, MaxActionsWindow: time.Hour}, state: RemediationState{RecentActions: []time.Time{t0, t0.Add(time.Minute)}}, now: t0.Add(2 * time.Minute)},
		{name: "unbounded rate limit", policy: Policy{MaxActions: 1}, state: RemediationState{RecentActions: []time.Time{t0}}, now: t0.Add(time.Hour)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allowed, reason := tt.policy.Allow(&tt.state, tt.now)
			report := tt.policy.Report(&tt.state, tt.now)
			if report.Allowed != allowed || report.Reason != reason {
				t.Fatalf("Report = (%v, %q), Allow = (%v, %q)", report.Allowed, report.Reason, allowed, reason)
			}
		})
	}
}

func TestRecoverResetsBackoff(t *testing.T) {
	st := &RemediationState{CurrentBackoff: 8 * time.Minute}
	st.Recover()
	if st.CurrentBackoff != 0 {
		t.Fatalf("Recover should reset backoff, got %v", st.CurrentBackoff)
	}
}

func TestParseBackoff(t *testing.T) {
	tree := map[string]any{"policy": map[string]any{
		"cooldown": "5m",
		"backoff":  map[string]any{"initial": "1m", "factor": 3, "max": "30m"},
	}}
	p := ParsePolicy(tree)
	if p.Backoff == nil || p.Backoff.Initial != time.Minute || p.Backoff.Factor != 3 || p.Backoff.Max != 30*time.Minute {
		t.Fatalf("backoff = %+v", p.Backoff)
	}
}

func TestParsePolicy(t *testing.T) {
	tree := map[string]any{"policy": map[string]any{
		"cooldown":           "5m",
		"max_actions":        3,
		"max_actions_window": "1h",
	}}
	p := ParsePolicy(tree)
	if p.Cooldown != 5*time.Minute || p.MaxActions != 3 || p.MaxActionsWindow != time.Hour {
		t.Fatalf("policy = %+v", p)
	}
}

func TestCountWithinZeroWindowCountsAll(t *testing.T) {
	now := time.Unix(1000, 0)
	s := &RemediationState{RecentActions: []time.Time{now.Add(-time.Hour), now.Add(-time.Minute)}}
	// window <= 0 disables the time window: every recorded action is counted.
	if got := s.countWithin(now, 0); got != 2 {
		t.Fatalf("countWithin(0 window) = %d, want 2", got)
	}
}

func TestPolicyCooldownExactBoundary(t *testing.T) {
	p := Policy{Cooldown: time.Minute}
	st := &RemediationState{LastActionAt: t0}
	// Exactly at the cooldown the window has elapsed (strict <), so it allows.
	if ok, _ := p.Allow(st, t0.Add(time.Minute)); !ok {
		t.Fatal("at exactly the cooldown boundary should allow")
	}
	// One tick earlier is still suppressed.
	if ok, _ := p.Allow(st, t0.Add(time.Minute-time.Nanosecond)); ok {
		t.Fatal("just before the cooldown boundary must suppress")
	}
}

func TestRecentActionsExactCutoffExpires(t *testing.T) {
	policy := Policy{MaxActions: 1, MaxActionsWindow: time.Hour}
	now := t0.Add(time.Hour)
	state := &RemediationState{RecentActions: []time.Time{t0}}

	if allowed, reason := policy.Allow(state, now); !allowed || reason != "" {
		t.Fatalf("Allow() = (%v, %q), want allowed at exact cutoff", allowed, reason)
	}
	if report := policy.Report(state, now); !report.Allowed || report.RecentActions != 0 {
		t.Fatalf("Report() = %+v, want allowed with no recent actions", report)
	}

	state.Record(now, policy)
	if len(state.RecentActions) != 1 || !state.RecentActions[0].Equal(now) {
		t.Fatalf("RecentActions = %v, want only the newly recorded action", state.RecentActions)
	}
}

func TestRateLimitUntilDisabledGuards(t *testing.T) {
	// MaxActions <= 0 disables rate limiting entirely.
	st := &RemediationState{RecentActions: []time.Time{t0, t0.Add(time.Minute)}}
	_, got := (Policy{MaxActions: 0, MaxActionsWindow: time.Hour}).actionHistoryStatus(st, t0.Add(2*time.Minute))
	if !got.IsZero() {
		t.Fatalf("MaxActions 0 must disable rate limiting, got %v", got)
	}
	// MaxActionsWindow <= 0 likewise disables it.
	fut := &RemediationState{RecentActions: []time.Time{t0.Add(time.Minute), t0.Add(2 * time.Minute)}}
	_, got = (Policy{MaxActions: 2, MaxActionsWindow: 0}).actionHistoryStatus(fut, t0)
	if !got.IsZero() {
		t.Fatalf("MaxActionsWindow 0 must disable rate limiting, got %v", got)
	}
}

func TestParsePolicyBackoffFactorDefault(t *testing.T) {
	// A non-positive (or absent) backoff factor defaults to 2x.
	p := ParsePolicy(map[string]any{"policy": map[string]any{
		"backoff": map[string]any{"initial": "1m", "factor": 0},
	}})
	if p.Backoff == nil || p.Backoff.Factor != 2 {
		t.Fatalf("backoff = %+v, want factor defaulted to 2", p.Backoff)
	}
}

func TestRecordNoTrimWithoutWindow(t *testing.T) {
	// With no max_actions_window, Record has no age to trim the action history by.
	st := &RemediationState{}
	st.Record(t0, Policy{})
	st.Record(t0.Add(time.Hour), Policy{})
	if len(st.RecentActions) != 2 {
		t.Fatalf("RecentActions = %d, want 2 (no window -> no trim)", len(st.RecentActions))
	}
}

// A backoff outlives a brief recovery: it ends only once the cooldown it set has
// run out, so a target that flaps keeps paying for it, and the configured
// cooldown still stands afterwards.
func TestRecoverAfterCooldownNeverShortensTheCooldownInForce(t *testing.T) {
	p := Policy{Cooldown: time.Minute, Backoff: &Backoff{Initial: time.Hour, Factor: 2}}
	st := &RemediationState{}
	st.Record(t0, p)

	p.RecoverAfterCooldown(st, t0.Add(59*time.Minute))
	if st.CurrentBackoff != time.Hour {
		t.Fatalf("backoff = %s inside its own cooldown, want it kept", st.CurrentBackoff)
	}
	if ok, _ := p.Allow(st, t0.Add(59*time.Minute)); ok {
		t.Fatal("the cooldown in force must keep holding")
	}

	p.RecoverAfterCooldown(st, t0.Add(time.Hour))
	if st.CurrentBackoff != 0 {
		t.Fatalf("backoff = %s after its cooldown ran out, want 0", st.CurrentBackoff)
	}
	if got := p.Report(st, t0.Add(time.Hour)).EffectiveCooldown; got != time.Minute {
		t.Fatalf("effective cooldown = %s, want the configured one", got)
	}
}

// The start owed to a service its own operation left stopped ignores the
// cooldown and backoff, but max_actions stays the hard cap.
func TestPolicyAllowWithinCooldown(t *testing.T) {
	p := Policy{Cooldown: time.Hour, MaxActions: 2, MaxActionsWindow: time.Hour, Backoff: &Backoff{Initial: time.Hour, Factor: 2, Max: 4 * time.Hour}}
	st := recordActions(time.Hour, t0)
	st.CurrentBackoff = 2 * time.Hour
	if ok, _ := p.Allow(st, t0.Add(time.Minute)); ok {
		t.Fatal("Allow inside the cooldown, want suppressed")
	}
	if ok, reason := p.AllowWithinCooldown(st, t0.Add(time.Minute)); !ok || reason != "" {
		t.Fatalf("AllowWithinCooldown = %v, %q; want allowed inside the cooldown", ok, reason)
	}
	st = recordActions(time.Hour, t0, t0.Add(time.Minute))
	if ok, reason := p.AllowWithinCooldown(st, t0.Add(2*time.Minute)); ok || reason != "rate limit" {
		t.Fatalf("AllowWithinCooldown at max_actions = %v, %q; want suppressed/rate limit", ok, reason)
	}
	if ok, _ := p.AllowWithinCooldown(nil, t0); !ok {
		t.Fatal("AllowWithinCooldown(nil) should allow")
	}
}

// An unread history may hold an action inside any cooldown, so it allows none,
// not even under a policy that limits nothing.
func TestPolicyHoldsEveryActionWhileTheHistoryIsUnread(t *testing.T) {
	st := &RemediationState{Unread: true}
	for _, p := range []Policy{{}, {Cooldown: time.Minute, MaxActions: 2, MaxActionsWindow: time.Hour}} {
		if ok, reason := p.Allow(st, t0); ok || reason != reasonUnread {
			t.Errorf("Allow(%+v) = %v, %q; want held", p, ok, reason)
		}
		if ok, reason := p.AllowWithinCooldown(st, t0); ok || reason != reasonUnread {
			t.Errorf("AllowWithinCooldown(%+v) = %v, %q; want held", p, ok, reason)
		}
	}
}
