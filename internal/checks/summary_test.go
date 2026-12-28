package checks

import (
	"context"
	"testing"
	"time"

	"sermo/internal/metrics"
)

type summaryTestCheck struct {
	result Result
}

func (c summaryTestCheck) Name() string { return c.result.Check }

func (c summaryTestCheck) Run(context.Context) Result { return c.result }

func TestSummaryCheckFormatsResultAndConfigurationValues(t *testing.T) {
	check := withSummary(summaryTestCheck{result: Result{
		Check: "geoip",
		OK:    true,
		Data: map[string]any{
			DataKeyValue:       481 * time.Hour,
			DataKeyNumberFiles: 12345,
			DataKeyResult:      "unused",
		},
	}}, map[string]any{
		CheckKeySummary:   "GeoIP ${value} is older than ${older_than} in ${number_files} files (${check.paths})",
		CheckKeyOlderThan: "480h",
		CheckKeyPaths:     []string{"/usr/share/GeoIP"},
	})

	result := check.Run(context.Background())
	const want = "GeoIP 20d 1h is older than 20d in 12,345 files (/usr/share/GeoIP)"
	if result.Message != want {
		t.Fatalf("summary = %q, want %q", result.Message, want)
	}
}

func TestSummaryCheckKeepsUnknownReferencesVisible(t *testing.T) {
	result := ApplySummary("value=${value}, missing=${result.missing}", nil, Result{Data: map[string]any{DataKeyValue: 42}})
	if result.Message != "value=42, missing=${result.missing}" {
		t.Fatalf("summary = %q", result.Message)
	}
}

// An unavailable observation has no reading to summarise, so the probe's own
// diagnostic must survive. The exim tidy watches shipped a summary over an
// sqlite check whose database does not exist on most hosts; every dashboard
// showed "Exim callout DB has ${value} records" instead of the open error.
func TestSummaryKeepsDiagnosticOfAResultWithoutReading(t *testing.T) {
	for name, base := range map[string]Result{
		"unavailable": {Unavailable: true, Message: `sql sqlite: unable to open database file`},
		"busy":        {Busy: true, Message: `replication mariadb: server busy: Too many connections (1040)`},
		"skipped":     {Skipped: true, Message: `baseline recorded`},
	} {
		t.Run(name, func(t *testing.T) {
			result := ApplySummary("Exim callout DB has ${value} records (limit ${check.value})",
				map[string]any{CheckKeyValue: 100}, base)
			if result.Message != base.Message {
				t.Fatalf("summary overwrote the diagnostic: got %q, want %q", result.Message, base.Message)
			}
			if result.Unavailable != base.Unavailable || result.Busy != base.Busy || result.Skipped != base.Skipped {
				t.Fatalf("summary changed the verdict: %+v, want %+v", result, base)
			}
		})
	}
}

// The guard is scoped to results without a reading: an ordinary failing result
// still gets its configured summary, which is the whole point of the field.
func TestSummaryStillAppliesToAvailableFailingResult(t *testing.T) {
	result := ApplySummary("Exim callout DB has ${value} records (limit ${check.value})",
		map[string]any{CheckKeyValue: 100},
		Result{Check: "tidy", OK: false, Data: map[string]any{DataKeyValue: 4096}})
	if want := "Exim callout DB has 4,096 records (limit 100)"; result.Message != want {
		t.Fatalf("summary = %q, want %q", result.Message, want)
	}
}

func TestFormatDisplayValueFormatsDecimalsAndThousands(t *testing.T) {
	// Canonical convention on every surface: comma thousands, dot decimal.
	if got, want := FormatDisplayValue(DataKeyValue, 12345.678), "12,345.68"; got != want {
		t.Fatalf("formatted number = %q, want %q", got, want)
	}
	if got, want := FormatDisplayValue(DataKeyValue, 2555904), "2,555,904"; got != want {
		t.Fatalf("formatted integer = %q, want %q", got, want)
	}
	if got, want := FormatDisplayValue(DataKeyValue, -1234.5), "-1,234.5"; got != want {
		t.Fatalf("formatted negative = %q, want %q", got, want)
	}
	if got, want := FormatDisplayValue(DataKeyValue, -0.001), "0"; got != want {
		t.Fatalf("formatted negative that rounds to zero = %q, want %q", got, want)
	}
}

func TestFormatDisplayValueWithUnitFormatsBytes(t *testing.T) {
	tests := []struct {
		name  string
		value any
		unit  string
		want  string
	}{
		{name: "bytes", value: 2555904, unit: metrics.MetricUnitBytes, want: "2.44 MiB"},
		{name: "threshold", value: "174159463", unit: metrics.MetricUnitBytes, want: "166.09 MiB"},
		{name: "rate", value: 1048576, unit: metrics.MetricUnitBytesPerSecond, want: "1.05 MB/s"},
		{name: "zero rate", value: 0, unit: metrics.MetricUnitBytesPerSecond, want: "0 B/s"},
		{name: "rate below unit step", value: 999, unit: metrics.MetricUnitBytesPerSecond, want: "999 B/s"},
		{name: "rate at unit step", value: 1000, unit: metrics.MetricUnitBytesPerSecond, want: "1 KB/s"},
		{name: "binary kilobyte rate", value: 1024, unit: metrics.MetricUnitBytesPerSecond, want: "1.02 KB/s"},
		{name: "rate trims trailing zeros", value: 2500000, unit: metrics.MetricUnitBytesPerSecond, want: "2.5 MB/s"},
		{name: "terabyte rate", value: 1e12, unit: metrics.MetricUnitBytesPerSecond, want: "1 TB/s"},
		{name: "grouped rate below unit step", value: 999995, unit: metrics.MetricUnitBytesPerSecond, want: "1,000 KB/s"},
		{name: "percent", value: 73.5, unit: metrics.MetricUnitPercent, want: "73.5%"},
		{name: "grouped bytes below unit step", value: 1023.75, unit: metrics.MetricUnitBytes, want: "1,023.75 B"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FormatDisplayValueWithUnit(DataKeyValue, tt.value, tt.unit); got != tt.want {
				t.Fatalf("formatted value = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSummaryFormatsMetricValuesAndThresholdsWithTheirUnit(t *testing.T) {
	result := ApplySummary("current ${value}; threshold ${threshold}; configured ${check.value}", map[string]any{
		CheckKeyValue: "174159463",
	}, Result{Data: map[string]any{
		DataKeyValue:     2555904,
		DataKeyThreshold: "174159463",
		DataKeyUnit:      metrics.MetricUnitBytes,
	}})
	const want = "current 2.44 MiB; threshold 166.09 MiB; configured 166.09 MiB"
	if result.Message != want {
		t.Fatalf("summary = %q, want %q", result.Message, want)
	}
}

func TestConfiguredSummaryOverridesCompactHint(t *testing.T) {
	original := Result{OK: true, Message: "redis 127.0.0.1:6379 ok", Data: map[string]any{DataKeySummary: "Probe succeeded", DataKeyConnectedClients: 12}}
	result := ApplySummary("Cache has ${result.connected_clients} clients", nil, original)
	if result.Message != "Cache has 12 clients" {
		t.Fatalf("message = %q", result.Message)
	}
	if _, ok := result.Data[DataKeySummary]; ok {
		t.Fatal("compact hint hides configured summary")
	}
	if original.Data[DataKeySummary] != "Probe succeeded" {
		t.Fatal("mutated the underlying result data")
	}
}
