package app

import (
	"context"
	"fmt"
	"slices"
	"time"

	"sermo/internal/checks"
	"sermo/internal/metrics"
	"sermo/internal/state"
	"sermo/internal/web"
)

// Series returns a service's SLA availability series over the window; one of
// its checks' when check is non-empty; or one check's state-band series when
// metric names a declared band. All three share this one path so the timelines
// cannot drift apart in how they report gaps.
func (b *WebBackend) Series(_ context.Context, name, check, metric string, since time.Duration) ([]web.SeriesPoint, bool, error) {
	entry := b.entries[name]
	if entry == nil {
		return nil, false, nil
	}
	series := check
	if metric != "" {
		if check == "" || !checkBandDeclared(entry.checkBands[check], metric) {
			return nil, false, nil
		}
		series = bandSeriesName(check, metric)
	} else if check != "" {
		if _, ok := entry.checkTypes[check]; !ok {
			return nil, false, nil
		}
		// A verdictless check asserts no availability, so it has none to serve.
		// Withholding the series here rather than only hiding it in the dashboard
		// also drops whatever it accumulated before the mode was declared, which
		// would otherwise keep implying uptime the check never claimed.
		if checks.VerdictlessMode(entry.checkReports[check]) {
			return []web.SeriesPoint{}, true, nil
		}
	}
	points, err := b.availabilitySeries(name, series, since)
	return points, true, err
}

// WatchSeries returns a host watch's availability history over
// since, or one of its state bands' when metric names a declared band, in the
// same shape the service series uses so the dashboard renders both through one
// path. ok is false for an unknown watch, for an availability request on a
// watch whose check asserts none — a condition watch has no uptime to serve,
// and withholding it here rather than only hiding it keeps the API from
// implying a figure the check never claimed — and for an undeclared band.
//
// The band branch deliberately does not require availability: a file watch
// keeps no uptime at all, and its size band is exactly the series it does keep.
func (b *WebBackend) WatchSeries(_ context.Context, name, metric string, since time.Duration) ([]web.SeriesPoint, bool, error) {
	w := b.watches[name]
	if w == nil || w.disabled {
		return nil, false, nil
	}
	recorded := watchRecordsAvailability(w)
	if metric != "" {
		recorded = checkBandDeclared(w.bands, metric)
	}
	if !recorded {
		return nil, false, nil
	}
	points, err := b.availabilitySeries(WatchMonitorKey(name), metric, since)
	return points, true, err
}

// checkBandDeclared reports whether metric is one of the check's declared state
// bands — the gate that keeps the API from serving a series nothing records.
func checkBandDeclared(bands []checks.BandMetric, metric string) bool {
	return slices.ContainsFunc(bands, func(band checks.BandMetric) bool { return band.Key == metric })
}

// availabilitySeries reads one availability series and renders it as the wire
// shape. Services, their checks and host watches differ only in the key they are
// stored under, so they share everything from the read down — which is what
// keeps them reporting gaps and ratios identically.
func (b *WebBackend) availabilitySeries(key, check string, since time.Duration) ([]web.SeriesPoint, error) {
	if b.sla == nil {
		return []web.SeriesPoint{}, nil
	}
	now := b.webNow()
	points, err := b.slaSeries(key, check, now.Add(-since), now)
	if err != nil {
		return nil, err
	}
	out := make([]web.SeriesPoint, 0, len(points))
	for _, point := range points {
		out = append(out, web.SeriesPoint{
			Start:       point.Start.Format(time.RFC3339),
			Up:          point.Up,
			Total:       point.Total,
			DownBuckets: point.DownBuckets,
		})
	}
	return out, nil
}

// slaSeries reads the service-level series, or one check's when check is set.
// This is the only place the two scopes diverge; everything above and below it
// is shared, which is what keeps them reporting gaps identically.
func (b *WebBackend) slaSeries(name, check string, from, to time.Time) ([]state.SLAPoint, error) {
	if check == "" {
		points, err := b.sla.SLASeries(name, from, to)
		if err != nil {
			return nil, fmt.Errorf("read sla series for %s: %w", name, err)
		}
		return points, nil
	}
	points, err := b.sla.CheckSLASeries(name, check, from, to)
	if err != nil {
		return nil, fmt.Errorf("read sla series for %s check %s: %w", name, check, err)
	}
	return points, nil
}

// Metrics returns a check's measured metric series over the window.
func (b *WebBackend) Metrics(_ context.Context, name, check, metric string, since time.Duration) (web.MetricSeries, bool, error) {
	entry, ok := b.enabledEntry(name)
	if !ok {
		return web.MetricSeries{}, false, nil
	}
	checkType, ok := entry.checkTypes[check]
	if !ok {
		return web.MetricSeries{}, false, nil
	}
	now := b.webNow()

	if metric == "" {
		if !checks.RecordsLatency(checkType) {
			return web.MetricSeries{}, false, nil
		}
		out, err := b.latencySeries(name, check, since, now)
		return out, true, err
	}

	// The resolved set, not the type's static one: the same resolution the
	// recorder and the payload use, so a metric the panel is offered is served
	// and a banded or out-of-scope one is refused.
	unit, published := resolvedGraphUnit(entry.checkGraphs[check], metric)
	if !published {
		return web.MetricSeries{}, false, nil
	}
	out, err := b.metricSeries(name, check, metric, unit, since, now)
	return out, true, err
}

// latencySeries reads a check's latency history and renders it as the wire shape.
func (b *WebBackend) latencySeries(name, check string, since time.Duration, now time.Time) (web.MetricSeries, error) {
	out := web.MetricSeries{Check: check, Since: since.String(), Unit: metrics.MetricUnitMilliseconds}
	if b.measure == nil {
		return out, nil
	}
	summary, err := b.measure.MeasurementSummary(name, check, since, now)
	if err != nil {
		return out, fmt.Errorf("read latency summary for %s check %s: %w", name, check, err)
	}
	points, err := b.measure.MeasurementSeries(name, check, now.Add(-since), now)
	if err != nil {
		return out, fmt.Errorf("read latency series for %s check %s: %w", name, check, err)
	}
	out.Summary, out.Points = metricSummary(summary), measurementPoints(points)
	return out, nil
}

// resolvedGraphUnit looks metric up in a check's resolved line metrics.
func resolvedGraphUnit(graphs []checks.GraphMetric, metric string) (string, bool) {
	for _, graph := range graphs {
		if graph.Key == metric {
			return graph.Unit, true
		}
	}
	return "", false
}

// WatchMetrics returns one numeric series a host watch's check publishes, in the
// shape the service metrics route serves so the dashboard draws both with the
// same panel. ok is false for an unknown or disabled watch and for a metric its
// check does not publish.
//
// A watch has exactly one check, so its type names the series the way a service's
// check name does, and the series is keyed by WatchMonitorKey — the same
// "watch:<name>" spelling availability uses, so a watch and a service of the same
// name never share a series.
func (b *WebBackend) WatchMetrics(_ context.Context, name, metric string, since time.Duration) (web.MetricSeries, bool, error) {
	w := b.watches[name]
	if w == nil || w.disabled || metric == "" {
		return web.MetricSeries{}, false, nil
	}
	unit, published := resolvedGraphUnit(w.graphs, metric)
	if !published {
		return web.MetricSeries{}, false, nil
	}
	out, err := b.metricSeries(WatchMonitorKey(name), w.checkType, metric, unit, since, b.webNow())
	return out, true, err
}

// metricSeries reads one named metric series and renders it as the wire shape.
// Services and host watches differ only in the key they are stored under and in
// what names the check, so they share everything from the read down.
func (b *WebBackend) metricSeries(key, check, metric, unit string, since time.Duration, now time.Time) (web.MetricSeries, error) {
	out := web.MetricSeries{Check: check, Metric: metric, Since: since.String(), Unit: unit}
	if b.measure == nil {
		return out, nil
	}
	summary, err := b.measure.MetricSummary(key, check, metric, since, now)
	if err != nil {
		return out, fmt.Errorf("read %s summary for %s check %s: %w", metric, key, check, err)
	}
	points, err := b.measure.MetricSeries(key, check, metric, now.Add(-since), now)
	if err != nil {
		return out, fmt.Errorf("read %s series for %s check %s: %w", metric, key, check, err)
	}
	out.Summary, out.Points = metricSummary(summary), measurementPoints(points)
	return out, nil
}

func measurementPoints(points []state.MeasurementPoint) []web.MetricPoint {
	out := make([]web.MetricPoint, 0, len(points))
	for _, point := range points {
		out = append(out, web.MetricPoint{
			Start: point.Start.Format(time.RFC3339),
			N:     point.N,
			Avg:   point.Avg,
			Min:   point.Min,
			Max:   point.Max,
		})
	}
	return out
}
