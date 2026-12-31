package checks

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func buildDiskIO(t *testing.T, entry map[string]any, samples []DiskIOSample) *diskIOCheck {
	t.Helper()
	entry["type"] = "diskio"
	if _, ok := entry["device"]; !ok {
		entry["device"] = "sda"
	}
	i := 0
	sampler := func(device string) (DiskIOSample, error) {
		if device != entry["device"] {
			t.Fatalf("sampler asked for %q", device)
		}
		s := samples[min(i, len(samples)-1)]
		i++
		return s, nil
	}
	built, warns := Build(map[string]any{"io": entry}, Deps{
		DefaultTimeout: time.Second,
		DiskIOSampler:  sampler, BlockDeviceSizer: livingDeviceSize,
	})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("diskio check should build: warns=%v", warns)
	}
	c := built[0].Check.(*diskIOCheck)
	// Deterministic 10s cycles.
	now := time.Unix(1_000_000, 0)
	c.clock = func() time.Time {
		now = now.Add(10 * time.Second)
		return now
	}
	return c
}

func TestDiskIOCheckRates(t *testing.T) {
	c := buildDiskIO(t, map[string]any{
		"util_pct":    map[string]any{"op": ">=", "value": "80%"},
		"write_bytes": map[string]any{"op": ">", "value": "1M"},
	}, []DiskIOSample{
		{},
		{
			// Over the 10s cycle: busy 9s of 10 (90%), 4096 sectors written
			// (2 MiB -> ~209715 B/s), 100 ops taking 1500ms total (15ms await).
			ReadsCompleted: 40, SectorsRead: 2048, ReadTicksMs: 500,
			WritesCompleted: 60, SectorsWritten: 4096, WriteTicksMs: 1000,
			IOTicksMs: 9000,
		},
	})

	if res := c.Run(context.Background()); res.Observation() != ObservationSkipped || !strings.Contains(res.Message, "baseline") {
		t.Fatalf("first cycle must baseline: %+v", res)
	}

	res := c.Run(context.Background())
	if res.Data["util_pct"].(float64) != 90 {
		t.Fatalf("util_pct = %v, want 90", res.Data["util_pct"])
	}
	if got := res.Data["write_bytes"].(float64); got != 4096.0*blockSectorBytes/10 {
		t.Fatalf("write_bytes = %v, want %v", got, 4096.0*blockSectorBytes/10)
	}
	if got := res.Data["read_bytes"].(float64); got != 2048.0*blockSectorBytes/10 {
		t.Fatalf("read_bytes = %v, want %v", got, 2048.0*blockSectorBytes/10)
	}
	if got := res.Data["await_ms"].(float64); got != 15 {
		t.Fatalf("await_ms = %v, want 15", got)
	}
	// 90% util but only ~0.2 MB/s written: the write predicate fails, so the
	// level check (an AND) must not fire.
	if res.OK {
		t.Fatal("AND of predicates must not fire when one fails")
	}

	utilOnly := buildDiskIO(t, map[string]any{
		"util_pct": map[string]any{"op": ">=", "value": "80%"},
	}, []DiskIOSample{
		{},
		{WritesCompleted: 60, SectorsWritten: 4096, WriteTicksMs: 1000, IOTicksMs: 9000},
	})
	utilOnly.Run(context.Background())
	if !utilOnly.Run(context.Background()).OK {
		t.Fatal("90% util alone must fire a >=80% predicate")
	}
}

func TestDiskIOCounterResetClamps(t *testing.T) {
	c := buildDiskIO(t, map[string]any{
		"util_pct": map[string]any{"op": ">", "value": 0},
	}, []DiskIOSample{
		{IOTicksMs: 50_000, SectorsWritten: 1 << 30},
		{IOTicksMs: 100, SectorsWritten: 10}, // device reset: counters went backwards
	})
	c.Run(context.Background())
	res := c.Run(context.Background())
	if res.OK || res.Data["util_pct"].(float64) != 0 {
		t.Fatalf("reset counters must clamp to zero, got %v", res.Data)
	}
	// No completed ops in the window: await_ms stays 0 (guarded by ops > 0, so
	// there is no divide-by-zero producing NaN).
	if got := res.Data["await_ms"].(float64); got != 0 {
		t.Fatalf("await_ms = %v, want 0 when there are no ops", got)
	}
}

func TestDiskIOBuildErrors(t *testing.T) {
	for name, entry := range map[string]map[string]any{
		"no device":    {"type": "diskio", "util_pct": map[string]any{"op": ">", "value": 80}},
		"no predicate": {"type": "diskio", "device": "sda"},
	} {
		_, warns := Build(map[string]any{"io": entry}, Deps{DefaultTimeout: time.Second})
		if len(warns) != 1 {
			t.Errorf("%s: warns = %v, want one", name, warns)
		}
	}
}

func TestParseDiskIOSample(t *testing.T) {
	fields := []string{"8", "0", "sda", "11", "0", "22", "33", "44", "0", "55", "66", "0", "77"}
	got, err := parseDiskIOSample(fields)
	if err != nil {
		t.Fatalf("parseDiskIOSample: %v", err)
	}
	if got.ReadsCompleted != 11 || got.SectorsRead != 22 || got.ReadTicksMs != 33 ||
		got.WritesCompleted != 44 || got.SectorsWritten != 55 || got.WriteTicksMs != 66 || got.IOTicksMs != 77 {
		t.Fatalf("sample = %+v", got)
	}

	// Introduce errors from right to left so the first bad column must win.
	for _, counter := range []struct {
		index int
		name  string
	}{
		{12, "io_ticks_ms"},
		{10, "write_ticks_ms"},
		{9, "sectors_written"},
		{7, "writes_completed"},
		{6, "read_ticks_ms"},
		{5, "sectors_read"},
		{3, "reads_completed"},
	} {
		fields[counter.index] = "bad"
		sample, err := parseDiskIOSample(fields)
		if err == nil || !strings.HasPrefix(err.Error(), counter.name+":") || sample != (DiskIOSample{}) {
			t.Errorf("malformed %s: got %+v, %v", counter.name, sample, err)
		}
	}
}

func TestDefaultDiskIOSampler(t *testing.T) {
	if _, err := defaultDiskIOSampler("sermo-no-such-device"); err == nil {
		t.Fatal("unknown device must error")
	}
	device := firstNonZeroDiskstatDevice(t)
	if device == "" {
		t.Skip("no non-zero diskstats device on this host")
	}
	data, err := defaultDiskIOSampler(device)
	if err != nil {
		t.Fatalf("defaultDiskIOSampler(%q): %v", device, err)
	}
	if data.ReadsCompleted == 0 && data.SectorsRead == 0 && data.IOTicksMs == 0 {
		t.Fatalf("implausible all-zero sample: %+v", data)
	}
}

func firstNonZeroDiskstatDevice(t *testing.T) string {
	t.Helper()
	content, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		t.Skipf("read /proc/diskstats: %v", err)
	}
	for line := range strings.SplitSeq(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) < diskStatsMinFields {
			continue
		}
		data, err := defaultDiskIOSampler(fields[diskStatsDeviceFieldIndex])
		if err != nil {
			continue
		}
		if data.ReadsCompleted != 0 || data.SectorsRead != 0 || data.IOTicksMs != 0 {
			return fields[diskStatsDeviceFieldIndex]
		}
	}
	return ""
}

func TestCalculateDiskIORatesSubMillisecondWindow(t *testing.T) {
	prev := DiskIOSample{SectorsRead: 10}
	cur := DiskIOSample{SectorsRead: 20}
	// elapsed > 0 but under a millisecond rounds elapsedMs to 0, so no rate is
	// computable without a millisecond denominator.
	if rates := calculateDiskIORates(prev, cur, 500*time.Microsecond); rates != (DiskIORates{}) {
		t.Fatalf("sub-millisecond rates = %+v, want zeroes", rates)
	}
	// A full second is fine.
	if rates := calculateDiskIORates(prev, cur, time.Second); rates.ReadBytes == 0 {
		t.Fatalf("one-second rates = %+v, want a read rate", rates)
	}
}

// livingDeviceSectors is the capacity livingDeviceSize reports, for the cases
// that need the number rather than the sampler.
const livingDeviceSectors = 3907029168

// diskIOWithSize builds a diskio check with an injected sampler and sysfs sizer,
// on the deterministic 10s clock the other diskio tests use.
func diskIOWithSize(sampler DiskIOSamplerFunc, sectors uint64, sampleErr error) *diskIOCheck {
	now := time.Unix(1_000_000, 0)
	return &diskIOCheck{
		name: "io", timeout: time.Second,
		device:  "sda",
		sampler: sampler,
		probe: deviceProbe{
			size:     func(string) (uint64, error) { return sectors, sampleErr },
			identity: testDeviceIdentity,
		},
		state: &diskIOState{},
		last:  lastSample{},
		clock: func() time.Time {
			now = now.Add(10 * time.Second)
			return now
		},
	}
}

func TestDiskIOCheckReportsMissingDevice(t *testing.T) {
	idle := func(string) (DiskIOSample, error) { return DiskIOSample{}, nil }
	gone := func(string) (DiskIOSample, error) {
		return DiskIOSample{}, errors.New(`device "sda" not in /proc/diskstats`)
	}

	for _, tc := range []struct {
		name    string
		sampler DiskIOSamplerFunc
		cycles  int
	}{
		// The row vanished from /proc/diskstats altogether.
		{name: "no diskstats row", sampler: gone, cycles: 1},
		// The row lingers and simply stops counting, which on its own is
		// indistinguishable from an idle disk.
		{name: "row stops counting", sampler: idle, cycles: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := diskIOWithSize(tc.sampler, 0, nil)
			var res Result
			for range tc.cycles {
				res = c.Run(context.Background())
			}
			if !res.Unavailable {
				t.Errorf("Unavailable = false, want true: a dead disk is not an idle disk")
			}
			if got := res.Data[DataKeyDeviceState]; got != DeviceStateMissing {
				t.Errorf("device state = %v, want %q", got, DeviceStateMissing)
			}
		})
	}
}

func TestDiskIOCheckKeepsIdleDeviceHealthy(t *testing.T) {
	c := diskIOWithSize(func(string) (DiskIOSample, error) { return DiskIOSample{}, nil }, livingDeviceSectors, nil)
	c.Run(context.Background())
	res := c.Run(context.Background())
	if res.Unavailable {
		t.Errorf("Unavailable = true, want false: an idle disk sysfs still sizes is present")
	}
	if got := res.Data[DataKeyDeviceState]; got == DeviceStateMissing {
		t.Errorf("device state = %v, want no missing marker for an idle but present disk", got)
	}
}

// A window of zeroes is the same for a disk that happens to be idle right now and
// one nothing has ever touched. The cumulative totals are what tell them apart,
// so they ride along with every rate sample.
func TestDiskIOCheckPublishesCumulativeTotals(t *testing.T) {
	const (
		sectorsRead    = 25210
		sectorsWritten = 112
	)
	// Both samples carry the same counters: the rate window is empty, which is
	// exactly the case the totals exist for.
	idle := DiskIOSample{SectorsRead: sectorsRead, SectorsWritten: sectorsWritten}
	c := diskIOWithSize(func(string) (DiskIOSample, error) { return idle, nil }, livingDeviceSectors, nil)
	c.Run(context.Background())
	res := c.Run(context.Background())

	if got := res.Data[fieldReadBytes]; got != 0.0 {
		t.Fatalf("read rate = %v, want an empty window", got)
	}
	if got, want := res.Data[DiskIOFieldReadTotalBytes], float64(sectorsRead*blockSectorBytes); got != want {
		t.Errorf("read total = %v, want %v: the disk has been read even though it is idle now", got, want)
	}
	if got, want := res.Data[DiskIOFieldWriteTotalBytes], float64(sectorsWritten*blockSectorBytes); got != want {
		t.Errorf("written total = %v, want %v", got, want)
	}
}
