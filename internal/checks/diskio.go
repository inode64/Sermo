package checks

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"sermo/internal/hostfs"
)

const (
	diskStatsMinFields            = 13
	diskStatsDeviceFieldIndex     = 2
	diskStatsReadsCompletedIndex  = 3
	diskStatsSectorsReadIndex     = 5
	diskStatsReadTicksMsIndex     = 6
	diskStatsWritesCompletedIndex = 7
	diskStatsSectorsWrittenIndex  = 9
	diskStatsWriteTicksMsIndex    = 10
	diskStatsIOTicksMsIndex       = 12
)

// DiskIOSample is one observation of a block device's /proc/diskstats counters
// (cumulative since boot; sectors are always 512 bytes there).
type DiskIOSample struct {
	ReadsCompleted  uint64
	SectorsRead     uint64
	ReadTicksMs     uint64
	WritesCompleted uint64
	SectorsWritten  uint64
	WriteTicksMs    uint64
	IOTicksMs       uint64
}

// DiskIORates is one delta-derived view of a block device's I/O activity.
type DiskIORates struct {
	UtilPct    float64
	ReadBytes  float64
	WriteBytes float64
	AwaitMs    float64
}

// DiskIOSamplerFunc reads the current counters for a block device (e.g. "sda",
// "nvme0n1"). Injected for tests; the default reads /proc/diskstats.
type DiskIOSamplerFunc func(device string) (DiskIOSample, error)

// diskIOState carries the previous counters and their timestamp across cycles.
type diskIOState struct {
	primed bool
	t      time.Time
	last   DiskIOSample
}

// diskIOCheck is a stateful level check for per-cycle /proc/diskstats deltas.
// The first cycle only baselines; one watch ticks sequentially, so no lock.
// A disk that fell off its bus keeps its /proc/diskstats row and simply stops
// counting, which is indistinguishable from an idle disk here, so a window with
// no I/O at all is confirmed against sysfs before it is reported as idle.
type diskIOCheck struct {
	base
	device  string
	preds   []levelPred
	sampler DiskIOSamplerFunc
	probe   deviceProbe
	clock   func() time.Time
	state   *diskIOState
	last    lastSample
}

func (c *diskIOCheck) Run(_ context.Context) Result {
	start := time.Now()
	sampler := keyedSamplerOr(c.sampler, defaultDiskIOSampler)

	prefix := CheckTypeDiskIO + " " + c.device
	s, err := sampler(c.device)
	if err != nil {
		r := c.deviceFailureResult(c.probe, prefix, c.device, err.Error(), start)
		r.Data = c.last.into(r.Data, start)
		return r
	}
	now := windowClock(c.clock)()
	st := c.state
	elapsed := now.Sub(st.t)
	if !st.primed || elapsed <= 0 {
		st.primed, st.t, st.last = true, now, s
		return c.baselineResult(prefix+" baseline; waiting for a second sample", start)
	}

	rates := calculateDiskIORates(st.last, s, elapsed)
	st.t, st.last = now, s

	// Only a window that moved nothing at all can be a dead device, so a disk
	// carrying traffic never pays for the sysfs lookup.
	if diskIORatesIdle(rates) && blockDeviceMissing(c.probe.size, c.device) {
		r := c.missingDeviceResult(c.probe.identity, prefix, c.device, start)
		r.Data = c.last.into(r.Data, start)
		return r
	}

	values := map[string]float64{
		fieldUtilPct:    rates.UtilPct,
		fieldReadBytes:  rates.ReadBytes,
		fieldWriteBytes: rates.WriteBytes,
		fieldAwaitMs:    rates.AwaitMs,
	}

	ok := levelPredsHold(c.preds, values)

	c.last.record("", values, start)
	res := c.grade(c.result(ok, fmt.Sprintf("diskio %s util %.1f%% read %s write %s await %.1fms",
		c.device, rates.UtilPct, formatSummaryBytesPerSecond(rates.ReadBytes), formatSummaryBytesPerSecond(rates.WriteBytes), rates.AwaitMs), start), values)
	res.Data = withDeviceBus(DiskIOResultData(c.device, rates, s), c.device)
	res.Data[DataKeyValue] = firstPredValue(c.preds, values, rates.UtilPct)
	return res
}

// diskIORatesIdle reports a window in which the device completed no work. The
// rates derive from integer counter deltas, so an untouched device yields
// exactly zero rather than a rounded value.
func diskIORatesIdle(rates DiskIORates) bool {
	return rates.UtilPct == 0 && rates.ReadBytes == 0 && rates.WriteBytes == 0
}

// DiskIOResultData is the persisted reading data for one disk I/O rate window. The cumulative
// totals ride along with the rates because a window of zeroes says nothing on its
// own: an idle disk and a disk nothing has ever touched look identical until you
// can see what it has moved since boot.
func DiskIOResultData(device string, rates DiskIORates, total DiskIOSample) map[string]any {
	return map[string]any{
		DataKeyDevice:              device,
		fieldUtilPct:               rates.UtilPct,
		fieldReadBytes:             rates.ReadBytes,
		fieldWriteBytes:            rates.WriteBytes,
		fieldAwaitMs:               rates.AwaitMs,
		DiskIOFieldReadTotalBytes:  float64(total.SectorsRead) * blockSectorBytes,
		DiskIOFieldWriteTotalBytes: float64(total.SectorsWritten) * blockSectorBytes,
	}
}

// calculateDiskIORates derives the same per-second rates used by the diskio
// check from two cumulative /proc/diskstats samples.
func calculateDiskIORates(prev, cur DiskIOSample, elapsed time.Duration) DiskIORates {
	elapsedMs := elapsed.Milliseconds()
	if elapsedMs <= 0 {
		return DiskIORates{}
	}
	ioTicks := deltaOrZero(cur.IOTicksMs, prev.IOTicksMs)
	rates := DiskIORates{
		UtilPct:    min(percentScale, float64(ioTicks)/float64(elapsedMs)*percentScale),
		ReadBytes:  float64(deltaOrZero(cur.SectorsRead, prev.SectorsRead)*blockSectorBytes) / elapsed.Seconds(),
		WriteBytes: float64(deltaOrZero(cur.SectorsWritten, prev.SectorsWritten)*blockSectorBytes) / elapsed.Seconds(),
	}
	ops := deltaOrZero(cur.ReadsCompleted, prev.ReadsCompleted) + deltaOrZero(cur.WritesCompleted, prev.WritesCompleted)
	if ops > 0 {
		rates.AwaitMs = float64(deltaOrZero(cur.ReadTicksMs, prev.ReadTicksMs)+deltaOrZero(cur.WriteTicksMs, prev.WriteTicksMs)) / float64(ops)
	}
	return rates
}

// defaultDiskIOSampler finds device in /proc/diskstats. Field order after the
// device name: reads, reads-merged, sectors-read, ms-reading, writes,
// writes-merged, sectors-written, ms-writing, in-flight, io-ticks-ms, ….
func defaultDiskIOSampler(device string) (DiskIOSample, error) {
	data, err := hostfs.ReadFile(procDiskstatsPath)
	if err != nil {
		return DiskIOSample{}, fmt.Errorf("read %s: %w", procDiskstatsPath, err)
	}
	for line := range strings.SplitSeq(string(data), checkLineSeparator) {
		fields := strings.Fields(line)
		if len(fields) < diskStatsMinFields || fields[diskStatsDeviceFieldIndex] != device {
			continue
		}
		sample, err := parseDiskIOSample(fields)
		if err != nil {
			return DiskIOSample{}, fmt.Errorf("device %q: %w", device, err)
		}
		return sample, nil
	}
	return DiskIOSample{}, fmt.Errorf("device %q not in /proc/diskstats", device)
}

func parseDiskIOSample(fields []string) (DiskIOSample, error) {
	var sample DiskIOSample
	for _, counter := range [...]struct {
		index int
		name  string
		value *uint64
	}{
		{diskStatsReadsCompletedIndex, "reads_completed", &sample.ReadsCompleted},
		{diskStatsSectorsReadIndex, "sectors_read", &sample.SectorsRead},
		{diskStatsReadTicksMsIndex, "read_ticks_ms", &sample.ReadTicksMs},
		{diskStatsWritesCompletedIndex, "writes_completed", &sample.WritesCompleted},
		{diskStatsSectorsWrittenIndex, "sectors_written", &sample.SectorsWritten},
		{diskStatsWriteTicksMsIndex, "write_ticks_ms", &sample.WriteTicksMs},
		{diskStatsIOTicksMsIndex, "io_ticks_ms", &sample.IOTicksMs},
	} {
		n, err := strconv.ParseUint(fields[counter.index], numericBaseDecimal, numericBits64)
		if err != nil {
			return DiskIOSample{}, fmt.Errorf("%s: %w", counter.name, err)
		}
		*counter.value = n
	}
	return sample, nil
}
