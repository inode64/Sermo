package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"sermo/internal/metrics"
	"sermo/internal/process"
	"sermo/internal/state"
	"sermo/internal/web"
)

func TestServiceMetricSamplerReadsPersistedHistory(t *testing.T) {
	store, err := state.OpenContextWith(context.Background(), filepath.Join(t.TempDir(), state.Filename), state.Options{})
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	base := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	first := NewServiceMetricSampler(store)
	first.record(t.Context(), "web", web.ServiceRuntime{
		At:    base.UTC().Format(time.RFC3339),
		Count: 1, RSS: 1024, IORead: 1000, IOWrite: 2000, CPU: 10, HasCPU: true,
	}, process.PrincipalIdentity{}, base.UTC())
	first.record(t.Context(), "web", web.ServiceRuntime{
		At:    base.Add(time.Minute).UTC().Format(time.RFC3339),
		Count: 1, RSS: 2048, IORead: 7000, IOWrite: 5000, CPU: 20, HasCPU: true,
		IOReadRate: 100, IOWriteRate: 50, IORate: 150, IOReady: true,
	}, process.PrincipalIdentity{}, base.Add(time.Minute).UTC())

	second := NewServiceMetricSampler(store)
	afterRestart := second.Series("web", web.ServiceRuntime{
		At:    base.Add(2 * time.Minute).UTC().Format(time.RFC3339),
		Count: 1, RSS: 4096, IORead: 9000, IOWrite: 7000,
	}, time.Hour, base.Add(2*time.Minute))

	if afterRestart.CPU.Summary.Count != 2 || len(afterRestart.CPU.Points) == 0 {
		t.Fatalf("persisted CPU series not restored: summary=%+v points=%+v", afterRestart.CPU.Summary, afterRestart.CPU.Points)
	}
	if afterRestart.IO.Summary.Count != 1 || len(afterRestart.IO.Points) == 0 {
		t.Fatalf("persisted IO series not restored: summary=%+v points=%+v", afterRestart.IO.Summary, afterRestart.IO.Points)
	}
	if afterRestart.Memory.Summary.Count != 2 || len(afterRestart.Memory.Points) == 0 {
		t.Fatalf("persisted memory series not restored: summary=%+v points=%+v", afterRestart.Memory.Summary, afterRestart.Memory.Points)
	}
	if afterRestart.Current.IOReady {
		t.Fatalf("fresh sampler current IO should be measuring, got %+v", afterRestart.Current)
	}
}

func TestServiceMetricSamplerSeriesDoesNotRecordDashboardReads(t *testing.T) {
	base := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	sampler := NewServiceMetricSampler(nil)
	sampler.record(t.Context(), "web", web.ServiceRuntime{
		At:    base.UTC().Format(time.RFC3339),
		Count: 1, RSS: 1024, CPU: 10, HasCPU: true,
	}, process.PrincipalIdentity{}, base.UTC())
	current := web.ServiceRuntime{
		At:    base.Add(time.Minute).UTC().Format(time.RFC3339),
		Count: 1, RSS: 4096, CPU: 40, HasCPU: true,
	}

	first := sampler.Series("web", current, time.Hour, base.Add(time.Minute))
	second := sampler.Series("web", current, time.Hour, base.Add(time.Minute))
	if first.Memory.Summary.Count != 1 || second.Memory.Summary.Count != 1 {
		t.Fatalf("dashboard reads changed memory samples: first=%d second=%d", first.Memory.Summary.Count, second.Memory.Summary.Count)
	}
	if first.CPU.Summary.Avg != 10 || second.CPU.Summary.Avg != 10 {
		t.Fatalf("dashboard current value changed CPU history: first=%v second=%v", first.CPU.Summary.Avg, second.CPU.Summary.Avg)
	}
	if second.Current.RSS != current.RSS || second.Current.CPU != current.CPU {
		t.Fatalf("current runtime = %+v, want %+v", second.Current, current)
	}
}

func TestServiceMetricSamplerRetainsSubsecondTime(t *testing.T) {
	sampler := NewServiceMetricSampler(nil)
	at := time.Date(2026, 1, 1, 0, 0, 0, 123, time.UTC)
	sampler.record(t.Context(), "web", web.ServiceRuntime{Count: 1}, process.PrincipalIdentity{}, at)
	later := at.Add(500 * time.Millisecond)
	sampler.record(t.Context(), "web", web.ServiceRuntime{Count: 2}, process.PrincipalIdentity{}, later)
	last, _, ok := sampler.latest("web")
	if !ok || !last.at.Equal(later) || last.current.Count != 2 {
		t.Fatalf("sample=%+v present=%v", last, ok)
	}
}

func TestResetRemovedServiceMetricsForgetsRetiredServiceSamples(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sampler := NewServiceMetricSampler(nil)
	clock := at
	live := metrics.New(&liveCPUReader{ioRead: map[int]uint64{1: 100}})
	live.Now = func() time.Time { return clock }
	for _, name := range []string{"web", "old-name"} {
		sampler.record(t.Context(), name, web.ServiceRuntime{Count: 1}, process.PrincipalIdentity{}, at)
		live.SampleServiceIO(name, metrics.NewProcessObservation(live.Reader, []int{1}))
	}

	resetRemovedServiceMetrics(nil, live, sampler, []*Worker{{Service: "web"}, {Service: "old-name"}}, []*Worker{{Service: "web"}})

	if _, _, ok := sampler.latest("web"); !ok {
		t.Fatal("a service kept by the reload lost its samples")
	}
	sampler.mu.Lock()
	_, samples := sampler.samples["old-name"]
	sampler.mu.Unlock()
	if samples {
		t.Fatal("retired service still held in memory")
	}
	// Without its previous counters a service has no rate yet.
	clock = clock.Add(time.Second)
	for name, want := range map[string]bool{"web": true, "old-name": false} {
		if _, _, total := live.SampleServiceIO(name, metrics.NewProcessObservation(live.Reader, []int{1})); total.Ready != want {
			t.Errorf("%s: live I/O rate ready = %v, want %v", name, total.Ready, want)
		}
	}
}
