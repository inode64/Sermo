package cli

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"sermo/internal/app"
	"sermo/internal/web"
)

const (
	serviceMetricPrefix = "sermo_service_"
	watchMetricPrefix   = "sermo_watch_"

	metricLabelService = "service"
	metricLabelState   = "state"
	metricLabelWatch   = "watch"

	// cpuPercentPerRatio turns the daemon's percentage into a Prometheus ratio.
	cpuPercentPerRatio = 100
)

// runMetrics prints the running daemon's view as Prometheus text. Unlike
// `services` it never probes locally: a collector may run it every few seconds.
func (a App) runMetrics(ctx context.Context, opts options) int {
	if len(opts.args) > 0 {
		return a.commandUsageError(commandMetrics, commandMetrics+" takes no arguments")
	}
	if opts.json {
		return a.commandUsageError(commandMetrics, commandMetrics+" prints Prometheus text, not JSON")
	}
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return code
	}
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()

	var services []web.Service
	servicesErr := a.daemonAPIRead(ctx, cfg, web.APIPathServices, &services)
	var watches []web.Watch
	watchesErr := a.daemonAPIRead(ctx, cfg, web.APIPathWatches, &watches)
	switch {
	case servicesErr != nil && watchesErr != nil:
		return a.fail(opts, fmt.Sprintf("metrics failed: %v", servicesErr))
	case servicesErr != nil:
		fmt.Fprintf(a.Stderr, cliWarningFormat, fmt.Sprintf("metrics without services: %v", servicesErr))
	case watchesErr != nil:
		fmt.Fprintf(a.Stderr, cliWarningFormat, fmt.Sprintf("metrics without watches: %v", watchesErr))
	}

	var out bytes.Buffer
	writeServiceMetrics(&out, services)
	writeWatchMetrics(&out, watches)
	if _, err := out.WriteTo(a.Stdout); err != nil {
		return a.fail(opts, fmt.Sprintf("write metrics: %v", err))
	}
	return exitSuccess
}

func writeServiceMetrics(out *bytes.Buffer, services []web.Service) {
	gauge := func(name, help string, value func(*web.Service) (float64, bool)) {
		writeGauge(out, serviceMetricPrefix+name, help, services, func(s *web.Service) (string, float64, bool) {
			v, ok := value(s)
			return metricLabel(metricLabelService, s.Name), v, ok
		})
	}
	writeGauge(out, serviceMetricPrefix+metricLabelState, "Current state of the service, as a label. Always 1.", services, func(s *web.Service) (string, float64, bool) {
		return metricLabel(metricLabelService, s.Name) + "," + metricLabel(metricLabelState, s.State), 1, true
	})
	gauge("needs_attention", "Whether the state of the service needs attention (1) or not (0).", func(s *web.Service) (float64, bool) {
		return metricBool(app.ServiceStateNeedsAttention(s.State)), true
	})
	gauge("monitored", "Whether Sermo monitors the service (1) or not (0).", func(s *web.Service) (float64, bool) {
		return metricBool(s.Monitored), true
	})
	gauge("start_time_seconds", "Start time of the principal process of the service, or of its oldest one when none is clearly the principal, in seconds since the Unix epoch.", func(s *web.Service) (float64, bool) {
		started, err := time.Parse(time.RFC3339, s.StartedAt)
		return float64(started.Unix()), err == nil
	})
	gauge("resident_memory_bytes", "Resident memory of the processes of the service.", func(s *web.Service) (float64, bool) {
		return measured(s.RSS)
	})
	gauge("open_fds", "Open file descriptors of the processes of the service.", func(s *web.Service) (float64, bool) {
		return measured(s.FDs)
	})
	gauge("threads", "Threads of the processes of the service.", func(s *web.Service) (float64, bool) {
		return measured(s.Threads)
	})
	gauge("cpu_ratio", "Share of all the CPUs of the host that the processes of the service use, from 0 to 1.", func(s *web.Service) (float64, bool) {
		return s.CPU / cpuPercentPerRatio, s.CPUReady
	})
}

func writeWatchMetrics(out *bytes.Buffer, watches []web.Watch) {
	writeGauge(out, watchMetricPrefix+metricLabelState, "Current state of the watch, as a label. Always 1.", watches, func(w *web.Watch) (string, float64, bool) {
		return metricLabel(metricLabelWatch, w.Name) + "," + metricLabel(metricLabelState, w.State), 1, true
	})
	writeGauge(out, watchMetricPrefix+"alarm", "Whether the watch has a confirmed alarm (1), silenced or not, or none (0).", watches, func(w *web.Watch) (string, float64, bool) {
		return metricLabel(metricLabelWatch, w.Name), metricBool(w.Alarm.Active), true
	})
}

// writeGauge writes one metric with a sample for each row that has a value, and
// nothing when no row has one.
func writeGauge[T any](out *bytes.Buffer, name, help string, rows []T, sample func(*T) (labels string, value float64, ok bool)) {
	described := false
	for i := range rows {
		labels, value, ok := sample(&rows[i])
		if !ok {
			continue
		}
		if !described {
			fmt.Fprintf(out, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
			described = true
		}
		fmt.Fprintf(out, "%s{%s} %s\n", name, labels, strconv.FormatFloat(value, 'f', -1, 64))
	}
}

// metricLabel escapes what the text format reserves in a label value: the name
// of a service or a watch is any YAML key.
func metricLabel(name, value string) string {
	return name + `="` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(value) + `"`
}

func metricBool(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

// measured reports a process total of the daemon, which leaves out the ones it
// has not read.
func measured(value int64) (float64, bool) {
	return float64(value), value > 0
}
