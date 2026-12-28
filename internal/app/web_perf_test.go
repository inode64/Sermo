package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"sermo/internal/process"
	"sermo/internal/servicemgr"
	"sermo/internal/web"
)

func TestServiceMetricSamplerLatest(t *testing.T) {
	s := NewServiceMetricSampler(nil)
	t0 := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	s.record(t.Context(), "web", web.ServiceRuntime{
		At:    t0.UTC().Format(time.RFC3339),
		Count: 2, RSS: 4096,
	}, process.PrincipalIdentity{Attributed: true}, t0.UTC())
	if _, _, ok := s.latest("missing"); ok {
		t.Fatal("latest on missing service should be false")
	}
	last, principal, ok := s.latest("web")
	if !ok || last.at != t0 || last.current.Count != 2 || last.current.RSS != 4096 || !principal.Attributed {
		t.Fatalf("latest = %+v principal=%+v ok=%v", last, principal, ok)
	}
	s.Forget("web")
	if _, principal, ok := s.latest("web"); ok || principal.Attributed {
		t.Fatalf("forgotten service kept principal=%+v ok=%v", principal, ok)
	}
}

func TestWebBackendListRuntimeUsesPublishedSample(t *testing.T) {
	discoverCalls := 0
	statusCalls := 0
	t0 := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	now := t0.Add(5 * time.Second)
	metrics := NewServiceMetricSampler(nil)
	metrics.record(t.Context(), "web", web.ServiceRuntime{
		At:            t0.UTC().Format(time.RFC3339),
		StartedAt:     t0.Add(-time.Hour).UTC().Format(time.RFC3339),
		UptimeSeconds: 3600,
		Count:         3, RSS: 8192, CPU: 12.5, HasCPU: true,
	}, process.PrincipalIdentity{}, t0.UTC())
	b := &WebBackend{
		order: []string{"web"},
		entries: map[string]*webEntry{
			"web": {
				interval: 30 * time.Second,
				status: func(context.Context) (servicemgr.Status, error) {
					statusCalls++
					return servicemgr.StatusActive, nil
				},
				discoverer: process.Discoverer{Reader: countingProcReader{calls: &discoverCalls}},
				selectors: []process.Selector{{
					Name: "main", Type: process.SelectorCommandMatch, Exe: "/usr/sbin/nope",
				}},
			},
		},
		serviceMetrics: metrics,
		now:            func() time.Time { return now },
	}
	svc := b.viewWithRuntime(context.Background(), "web", b.entries["web"], b.observeService("web", b.entries["web"]), nil, serviceLockView{ready: true})
	if discoverCalls != 0 {
		t.Fatalf("discover called %d times, want 0", discoverCalls)
	}
	if statusCalls != 1 {
		t.Fatalf("status called %d times, want 1", statusCalls)
	}
	if svc.RSS != 8192 || !svc.CPUReady || svc.CPU != 12.5 {
		t.Fatalf("runtime fields = %+v", svc)
	}
	if svc.UptimeSeconds != 3600 {
		t.Fatalf("uptime_seconds = %d, want 3600", svc.UptimeSeconds)
	}

	// Second view within status TTL should not re-query backend status.
	_ = b.viewWithRuntime(context.Background(), "web", b.entries["web"], b.observeService("web", b.entries["web"]), nil, serviceLockView{ready: true})
	if statusCalls != 1 {
		t.Fatalf("status called %d times after cache, want 1", statusCalls)
	}
}

func TestWebBackendRuntimeSeriesNeverDiscoversProcesses(t *testing.T) {
	t0 := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		published bool
		wantRSS   int64
	}{
		{name: "published stale sample", published: true, wantRSS: 8192},
		{name: "no published sample"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			discoverCalls := 0
			var sampler *ServiceMetricSampler
			if tt.published {
				sampler = NewServiceMetricSampler(nil)
				sampler.record(t.Context(), "web", web.ServiceRuntime{
					At:    t0.Format(time.RFC3339),
					Count: 1, RSS: tt.wantRSS,
				}, process.PrincipalIdentity{}, t0)
			}
			b := &WebBackend{
				entries: map[string]*webEntry{
					"web": {
						interval:   30 * time.Second,
						discoverer: process.Discoverer{Reader: countingProcReader{calls: &discoverCalls}},
						selectors: []process.Selector{{
							Name: "main", Type: process.SelectorCommandMatch, Exe: "/usr/sbin/nope",
						}},
					},
				},
				serviceMetrics: sampler,
				now:            func() time.Time { return t0.Add(5 * time.Minute) },
			}

			got, ok := b.ServiceRuntime(context.Background(), "web", time.Hour)
			if !ok {
				t.Fatal("ServiceRuntime not found")
			}
			if discoverCalls != 0 {
				t.Fatalf("discover called %d times, want 0", discoverCalls)
			}
			if got.Current.RSS != tt.wantRSS {
				t.Fatalf("current RSS = %d, want %d", got.Current.RSS, tt.wantRSS)
			}
		})
	}
}

func TestWebBackendListRuntimeHiddenWhenServiceStopped(t *testing.T) {
	t0 := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	now := t0.Add(5 * time.Second)
	metrics := NewServiceMetricSampler(nil)
	metrics.record(t.Context(), "lldpd", web.ServiceRuntime{
		At:            t0.UTC().Format(time.RFC3339),
		StartedAt:     t0.Add(-time.Hour).UTC().Format(time.RFC3339),
		UptimeSeconds: 3600,
		Count:         2, RSS: 8192, CPU: 12.5, HasCPU: true,
	}, process.PrincipalIdentity{}, t0.UTC())
	b := &WebBackend{
		order: []string{"lldpd"},
		entries: map[string]*webEntry{
			"lldpd": {
				interval: 30 * time.Second,
				status: func(context.Context) (servicemgr.Status, error) {
					return servicemgr.StatusInactive, nil
				},
			},
		},
		serviceMetrics: metrics,
		now:            func() time.Time { return now },
	}

	svc := b.viewWithRuntime(context.Background(), "lldpd", b.entries["lldpd"], b.observeService("lldpd", b.entries["lldpd"]), nil, serviceLockView{ready: true})
	if svc.State != TargetStateFailed || svc.Status != "inactive" {
		t.Fatalf("state = %q status=%q, want failed/inactive", svc.State, svc.Status)
	}
	if svc.RSS != 0 || svc.CPUReady || svc.CPU != 0 {
		t.Fatalf("stopped service should not expose runtime fields: %+v", svc)
	}
}

func TestWebBackendBackendStatusCacheTTL(t *testing.T) {
	if serviceStatusCacheTTL < time.Minute {
		t.Fatalf("serviceStatusCacheTTL = %s, want at least 1m to cover normal web refreshes", serviceStatusCacheTTL)
	}

	var calls atomic.Int32
	now := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	e := &webEntry{
		status: func(context.Context) (servicemgr.Status, error) {
			calls.Add(1)
			return servicemgr.StatusActive, nil
		},
	}
	if got := cachedBackendStatus(e, context.Background(), now); got != "active" || calls.Load() != 1 {
		t.Fatalf("first status = %q calls=%d", got, calls.Load())
	}
	if got := cachedBackendStatus(e, context.Background(), now.Add(5*time.Second)); got != "active" || calls.Load() != 1 {
		t.Fatalf("cached status = %q calls=%d", got, calls.Load())
	}
	if status, observedAt := e.backendStatusSnapshot(context.Background(), now.Add(5*time.Second)); status != "active" || !observedAt.Equal(now) {
		t.Fatalf("cached status snapshot = %q at %v, want active at %v", status, observedAt, now)
	}
	refreshedAt := now.Add(serviceStatusCacheTTL)
	if got := cachedBackendStatus(e, context.Background(), refreshedAt); got != "active" || calls.Load() != 2 {
		t.Fatalf("expired status = %q calls=%d", got, calls.Load())
	}
	if _, observedAt := e.backendStatusSnapshot(context.Background(), refreshedAt); !observedAt.Equal(refreshedAt) {
		t.Fatalf("refreshed status observed at %v, want %v", observedAt, refreshedAt)
	}
	e.invalidateStatusCache(refreshedAt)
	if got := cachedBackendStatus(e, context.Background(), now.Add(serviceStatusCacheTTL)); got != "active" || calls.Load() != 3 {
		t.Fatalf("after invalidate = %q calls=%d", got, calls.Load())
	}
}

func TestWebBackendReloadSupportCacheTTL(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	supported := false
	var calls atomic.Int32
	e := &webEntry{
		reloadSupported: func(context.Context) (bool, error) {
			calls.Add(1)
			return supported, nil
		},
	}
	if e.cachedReloadSupported(context.Background(), now) || calls.Load() != 1 {
		t.Fatalf("first capability = %v calls=%d, want false/1", e.canReload, calls.Load())
	}
	supported = true
	if e.cachedReloadSupported(context.Background(), now.Add(time.Second)) || calls.Load() != 1 {
		t.Fatalf("cached capability = %v calls=%d, want false/1", e.canReload, calls.Load())
	}
	if !e.cachedReloadSupported(context.Background(), now.Add(reloadSupportCacheTTL)) || calls.Load() != 2 {
		t.Fatalf("refreshed capability = %v calls=%d, want true/2", e.canReload, calls.Load())
	}
}

// A failing capability query (hung or degraded init) is cached like a success,
// keeping the last known answer: otherwise every service row of every poll
// would wait up to serviceInitQueryTimeout for the init system again.
func TestWebBackendReloadSupportCachesFailure(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	e := &webEntry{
		canReload: true,
		reloadSupported: func(context.Context) (bool, error) {
			calls.Add(1)
			return false, errors.New("systemctl show: timeout")
		},
	}
	if !e.cachedReloadSupported(context.Background(), now) || calls.Load() != 1 {
		t.Fatalf("first capability calls=%d, want the previous answer after one query", calls.Load())
	}
	if !e.cachedReloadSupported(context.Background(), now.Add(time.Second)) || calls.Load() != 1 {
		t.Fatalf("cached failure calls=%d, want no second query within the TTL", calls.Load())
	}
	if _, err := e.reloadSupportSnapshot(context.Background(), now.Add(time.Second), true); err == nil || calls.Load() != 2 {
		t.Fatalf("refresh err=%v calls=%d, want an explicit refresh to query and report the failure", err, calls.Load())
	}
	e.cachedReloadSupported(context.Background(), now.Add(time.Second+reloadSupportCacheTTL))
	if calls.Load() != 3 {
		t.Fatalf("calls=%d, want a retry after the TTL", calls.Load())
	}
}

func TestEventLogLastWatchActivityIndex(t *testing.T) {
	l := NewEventLog(10)
	t0 := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return t0 }
	l.Add(Event{Watch: "storage-root", Kind: eventKindNotify})
	l.now = func() time.Time { return t0.Add(time.Minute) }
	l.Add(Event{Watch: "storage-root", Kind: eventKindHookFail})

	watch, ok := l.LastWatchActivity("storage-root")
	if !ok || watch.Kind != eventKindHookFail {
		t.Fatalf("LastWatchActivity(storage-root) = %+v ok=%v", watch, ok)
	}
}

type countingProcReader struct {
	calls *int
}

func (r countingProcReader) PIDs() ([]int, error) {
	(*r.calls)++
	return nil, nil
}

func (r countingProcReader) Identity(int) (process.Identity, bool) {
	return process.Identity{}, false
}
