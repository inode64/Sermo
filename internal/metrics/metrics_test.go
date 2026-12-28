package metrics

import (
	"testing"
	"time"
)

func TestCompare(t *testing.T) {
	pct := Reading{Percent: 45, HasPercent: true, Ready: true}
	if got, _ := Compare(pct, ">", "40%"); !got {
		t.Error("45% > 40% should be true")
	}
	if got, _ := Compare(pct, ">", "40 %"); !got {
		t.Error("45% > 40 % should be true")
	}
	if got, _ := Compare(pct, "<", "40%"); got {
		t.Error("45% < 40% should be false")
	}

	abs := Reading{Absolute: 1500, HasAbsolute: true, Ready: true}
	if got, _ := Compare(abs, ">=", "1500"); !got {
		t.Error("1500 >= 1500 should be true")
	}
	if got, _ := Compare(abs, ">=", " 1500 "); !got {
		t.Error("1500 >= 1500 with spaced threshold should be true")
	}
}

func TestCompareOperatorsAndErrors(t *testing.T) {
	r := Reading{Absolute: 50, HasAbsolute: true, Ready: true}
	for _, c := range []struct {
		op, thr string
		want    bool
	}{
		{"<=", "50", true}, {"<=", "49", false},
		{"==", "50", true}, {"==", "51", false},
		{"!=", "51", true}, {"!=", "50", false},
	} {
		if got, err := Compare(r, c.op, c.thr); err != nil || got != c.want {
			t.Errorf("Compare(50, %q, %q) = %v, %v; want %v", c.op, c.thr, got, err, c.want)
		}
	}
	if _, err := Compare(r, "=~", "50"); err == nil {
		t.Error("an unsupported metric operator must error")
	}
	if _, err := Compare(r, ">", "notanumber"); err == nil {
		t.Error("an invalid numeric threshold must error")
	}
}

func TestCompareNotReadyIsFalse(t *testing.T) {
	r := Reading{Percent: 99, HasPercent: true, Ready: false}
	if got, err := Compare(r, ">", "1%"); got || err != nil {
		t.Fatalf("not-ready reading must be false with no error, got %v/%v", got, err)
	}
}

func TestReadingValueForThreshold(t *testing.T) {
	r := Reading{Absolute: 2048, Percent: 73.5, Unit: MetricUnitBytes, HasAbsolute: true, HasPercent: true, Ready: true}
	value, unit, ok, err := ReadingValueForThreshold(r, "60%")
	if err != nil || !ok || value != 73.5 || unit != MetricUnitPercent {
		t.Fatalf("percent value = %v %q ready=%v err=%v, want 73.5 %% ready", value, unit, ok, err)
	}
	value, unit, ok, err = ReadingValueForThreshold(r, "1024")
	if err != nil || !ok || value != 2048 || unit != MetricUnitBytes {
		t.Fatalf("absolute value = %v %q ready=%v err=%v, want 2048 bytes ready", value, unit, ok, err)
	}
	value, _, ok, err = ReadingValueForThreshold(Reading{Percent: 99, HasPercent: true}, "1%")
	if err != nil || ok || value != 0 {
		t.Fatalf("not-ready value = %v ready=%v err=%v, want no value and no error", value, ok, err)
	}
}

func TestCompareFormMismatchErrors(t *testing.T) {
	// A percentage threshold against an absolute-only metric.
	r := Reading{Absolute: 5, HasAbsolute: true, Ready: true}
	if _, err := Compare(r, ">", "10%"); err == nil {
		t.Fatal("percentage threshold on an absolute-only metric should error")
	}
	// An absolute threshold against a percentage-only metric.
	r = Reading{Percent: 50, HasPercent: true, Ready: true}
	if _, err := Compare(r, ">", "10"); err == nil {
		t.Fatal("absolute threshold on a percentage-only metric should error")
	}
}

// fakeReader feeds scripted process/system values.
type fakeReader struct {
	cpu     map[int]uint64
	rss     map[int]uint64
	swap    map[int]uint64
	ioRead  map[int]uint64
	ioWrite map[int]uint64
	fds     map[int]uint64
	fdLimit map[int]uint64
	threads map[int]uint64
	// threadCPU is pid -> tid -> jiffies. threadCPUReads, when non-nil, counts every
	// ProcessThreadCPU call, so a test can pin that the sampling floor keeps an idle
	// process's threads unread rather than merely unused.
	threadCPU      map[int]map[int]uint64
	threadCPUReads *[]int
	hz             float64
	ncpu           int
	// system
	memTotal, memUsed uint64
	sysBusy, sysTotal uint64
}

func (r fakeReader) ProcessCPU(pid int) (uint64, bool) { v, ok := r.cpu[pid]; return v, ok }
func (r fakeReader) ProcessThreadCPU(pid int) (map[int]uint64, bool) {
	if r.threadCPUReads != nil {
		*r.threadCPUReads = append(*r.threadCPUReads, pid)
	}
	v, ok := r.threadCPU[pid]
	return v, ok
}

func (r fakeReader) ProcessRSS(pid int) (uint64, bool)  { v, ok := r.rss[pid]; return v, ok }
func (r fakeReader) ProcessSwap(pid int) (uint64, bool) { v, ok := r.swap[pid]; return v, ok }
func (r fakeReader) ProcessIO(pid int) (uint64, uint64, bool) {
	rd, ok := r.ioRead[pid]
	wr, ok2 := r.ioWrite[pid]
	return rd, wr, ok || ok2
}
func (r fakeReader) ProcessFDs(pid int) (uint64, bool)     { v, ok := r.fds[pid]; return v, ok }
func (r fakeReader) ProcessFDLimit(pid int) (uint64, bool) { v, ok := r.fdLimit[pid]; return v, ok }
func (r fakeReader) ProcessThreads(pid int) (uint64, bool) { v, ok := r.threads[pid]; return v, ok }
func (r fakeReader) SystemCPU() (SystemCPUTicks, bool) {
	return SystemCPUTicks{Busy: r.sysBusy, Total: r.sysTotal}, true
}
func (r fakeReader) LoadAverages() (float64, float64, float64, bool) { return 1.5, 0.7, 0.3, true }
func (r fakeReader) NumCPU() int                                     { return r.ncpu }
func (r fakeReader) ClockTicks() float64                             { return r.hz }

type combinedMemoryReader struct {
	fakeReader
	memoryTotal, memoryUsed uint64
	swapTotal, swapUsed     uint64
	memoryOK, swapOK        bool
	combinedCalls           int
}

func (r *combinedMemoryReader) MemoryTotals(_ time.Duration) MemoryTotals {
	r.combinedCalls++
	return MemoryTotals{MemoryTotal: r.memoryTotal, MemoryUsed: r.memoryUsed, MemoryOK: r.memoryOK, SwapTotal: r.swapTotal, SwapUsed: r.swapUsed, SwapOK: r.swapOK}
}

// readerNoSwap models a reader whose process swap and fd limits are unavailable.
type readerNoSwap struct{}

func (readerNoSwap) ProcessCPU(int) (uint64, bool)        { return 0, false }
func (readerNoSwap) ProcessRSS(int) (uint64, bool)        { return 0, false }
func (readerNoSwap) ProcessIO(int) (uint64, uint64, bool) { return 0, 0, false }
func (readerNoSwap) ProcessFDs(int) (uint64, bool)        { return 0, false }
func (readerNoSwap) ProcessThreads(int) (uint64, bool)    { return 0, false }
func (readerNoSwap) SystemCPU() (SystemCPUTicks, bool)    { return SystemCPUTicks{}, false }
func (readerNoSwap) LoadAverages() (float64, float64, float64, bool) {
	return 0, 0, 0, false
}
func (readerNoSwap) NumCPU() int         { return 1 }
func (readerNoSwap) ClockTicks() float64 { return 100 }

func TestServiceIOFDsThreadsAggregateOverTree(t *testing.T) {
	clock := time.Unix(0, 0)
	// Two processes (a service main + its child): io/fds/threads should sum.
	reader := fakeReader{
		ioRead:  map[int]uint64{10: 0, 20: 0},
		ioWrite: map[int]uint64{10: 0, 20: 0},
		fds:     map[int]uint64{10: 5, 20: 7},
		threads: map[int]uint64{10: 2, 20: 3},
		hz:      100, ncpu: 1,
	}
	c := New(reader)
	c.Now = func() time.Time { return clock }

	snap := c.SampleService("svc", []int{10, 20})
	if snap["fds"].Absolute != 12 {
		t.Fatalf("fds = %v, want 12 (5+7)", snap["fds"].Absolute)
	}
	if snap["threads"].Absolute != 5 {
		t.Fatalf("threads = %v, want 5 (2+3)", snap["threads"].Absolute)
	}
	if snap["io"].Ready {
		t.Fatal("io rate must not be ready on the first cycle")
	}

	// One second later: pid 10 read 1MB, pid 20 wrote 2MB -> io = 3MB/s.
	clock = clock.Add(time.Second)
	reader.ioRead[10] = 1 << 20
	reader.ioWrite[20] = 2 << 20
	c.Reader = reader
	snap = c.SampleService("svc", []int{10, 20})

	if !snap["io"].Ready || snap["io"].Unit != MetricUnitBytesPerSecond || snap["io"].Absolute != float64(3<<20) {
		t.Fatalf("io = %+v, want 3MiB/s aggregated", snap["io"])
	}
	if snap["io_read"].Absolute != float64(1<<20) || snap["io_write"].Absolute != float64(2<<20) {
		t.Fatalf("io_read/io_write = %v/%v, want 1MiB/2MiB", snap["io_read"].Absolute, snap["io_write"].Absolute)
	}
}

// assertServiceIORate primes a one-PID service at read0/write0 bytes, advances a
// second to read1/write1, and asserts the io metric is ready with wantAbsolute
// (the clamped read+write delta).
func assertServiceIORate(t *testing.T, read0, write0, read1, write1 uint64, wantAbsolute float64) {
	t.Helper()
	clock := time.Unix(0, 0)
	reader := fakeReader{ioRead: map[int]uint64{10: read0}, ioWrite: map[int]uint64{10: write0}, hz: 100, ncpu: 1}
	c := New(reader)
	c.Now = func() time.Time { return clock }
	c.SampleService("svc", []int{10}) // prime

	clock = clock.Add(time.Second)
	reader.ioRead[10] = read1
	reader.ioWrite[10] = write1
	c.Reader = reader
	snap := c.SampleService("svc", []int{10})
	if !snap["io"].Ready || snap["io"].Absolute != wantAbsolute {
		t.Fatalf("io = %+v, want ready %v", snap["io"], wantAbsolute)
	}
}

func TestServiceIORateClampsOnShrink(t *testing.T) {
	// A child exits / counter resets -> totals drop. Rate must clamp to 0, not underflow.
	assertServiceIORate(t, 5000, 0, 1000, 0, 0)
}

// sampleServiceCycles samples pids of one service once per cycle, a second
// apart, applying each cycle's reader state first, and returns the last
// snapshot.
func sampleServiceCycles(t *testing.T, reader fakeReader, cycles []func(*fakeReader) []int) Snapshot {
	t.Helper()
	clock := time.Unix(0, 0)
	c := New(reader)
	c.Now = func() time.Time { return clock }
	var snap Snapshot
	for i, cycle := range cycles {
		if i > 0 {
			clock = clock.Add(time.Second)
		}
		pids := cycle(&reader)
		c.Reader = reader
		snap = c.SampleService("svc", pids)
	}
	return snap
}

func TestServiceRatesSurviveAnExitingChild(t *testing.T) {
	// A php-fpm child with 50 s of lifetime CPU and 80 MB of I/O exits between
	// cycles while the master keeps working. Differencing tree totals would
	// subtract the child's lifetime counters from the survivor's work and
	// report 0; the rates must be the survivor's own deltas.
	reader := fakeReader{cpu: map[int]uint64{}, ioRead: map[int]uint64{}, ioWrite: map[int]uint64{}, hz: 100, ncpu: 1}
	snap := sampleServiceCycles(t, reader, []func(*fakeReader) []int{
		func(r *fakeReader) []int {
			r.cpu[10], r.cpu[11] = 100, 5000
			r.ioRead[10], r.ioRead[11] = 0, 80<<20
			r.ioWrite[10], r.ioWrite[11] = 0, 0
			return []int{10, 11}
		},
		func(r *fakeReader) []int {
			delete(r.cpu, 11)
			delete(r.ioRead, 11)
			delete(r.ioWrite, 11)
			r.cpu[10] = 150         // 0.5 CPU-seconds in 1 s on 1 CPU = 50%
			r.ioRead[10] = 1 << 20  // 1 MiB/s
			r.ioWrite[10] = 2 << 20 // 2 MiB/s
			return []int{10}
		},
	})
	if got := snap[MetricCPU]; !got.Ready || got.Percent < 49.9 || got.Percent > 50.1 {
		t.Fatalf("cpu = %+v, want ~50%% from the surviving process", got)
	}
	if got := snap[MetricIORead]; !got.Ready || got.Absolute != float64(1<<20) {
		t.Fatalf("io_read = %+v, want 1 MiB/s", got)
	}
	if got := snap[MetricIO]; !got.Ready || got.Absolute != float64(3<<20) {
		t.Fatalf("io = %+v, want 3 MiB/s", got)
	}
}

// The kernel adds the lifetime counters of a child to the parent that waits for
// it, and to nobody in the tree when another process reaps it.
func TestServiceIORateOfAReapedChild(t *testing.T) {
	const lifetime, own = 80 << 20, 1 << 20
	for _, tt := range []struct {
		name string
		gain uint64 // what the surviving parent's counters grow by
		want float64
	}{
		{name: "by its parent", gain: lifetime + own, want: own},
		{name: "outside the tree", gain: own, want: own},
		{name: "outside the tree, idle parent", gain: 0, want: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := fakeReader{cpu: map[int]uint64{}, ioRead: map[int]uint64{}, ioWrite: map[int]uint64{}, hz: 100, ncpu: 1}
			snap := sampleServiceCycles(t, reader, []func(*fakeReader) []int{
				func(r *fakeReader) []int {
					r.ioRead[10], r.ioRead[11] = 0, lifetime
					r.ioWrite[10], r.ioWrite[11] = 0, lifetime
					return []int{10, 11}
				},
				func(r *fakeReader) []int {
					delete(r.ioRead, 11)
					delete(r.ioWrite, 11)
					r.ioRead[10], r.ioWrite[10] = tt.gain, tt.gain
					return []int{10}
				},
			})
			for metric, want := range map[string]float64{MetricIORead: tt.want, MetricIOWrite: tt.want, MetricIO: 2 * tt.want} {
				if got := snap[metric]; !got.Ready || got.Absolute != want {
					t.Errorf("%s = %+v, want %v bytes/s", metric, got, want)
				}
			}
		})
	}
}

func TestServiceRatesIgnoreAProcessReturningAfterAMissedSample(t *testing.T) {
	// A long-lived process drops out of one sample (its read failed) and comes
	// back: its lifetime counters must not reappear as a one-cycle spike.
	reader := fakeReader{cpu: map[int]uint64{}, ioRead: map[int]uint64{}, ioWrite: map[int]uint64{}, hz: 100, ncpu: 1}
	snap := sampleServiceCycles(t, reader, []func(*fakeReader) []int{
		func(r *fakeReader) []int {
			r.cpu[10], r.cpu[11] = 900000, 0
			r.ioRead[10], r.ioRead[11] = 1<<30, 0
			return []int{10, 11}
		},
		func(r *fakeReader) []int {
			delete(r.cpu, 10)
			delete(r.ioRead, 10)
			r.cpu[11], r.ioRead[11] = 10, 100
			return []int{10, 11}
		},
		func(r *fakeReader) []int {
			r.cpu[10] = 900010
			r.ioRead[10] = 1<<30 + 100
			r.cpu[11], r.ioRead[11] = 20, 200
			return []int{10, 11}
		},
	})
	// Only pid 11 has a baseline in the previous sample: 10 ticks = 10%.
	if got := snap[MetricCPU]; !got.Ready || got.Percent < 9.9 || got.Percent > 10.1 {
		t.Fatalf("cpu = %+v, want ~10%%", got)
	}
	if got := snap[MetricIORead]; !got.Ready || got.Absolute != 100 {
		t.Fatalf("io_read = %+v, want 100 B/s", got)
	}
}

func TestServiceMemoryAndCount(t *testing.T) {
	reader := fakeReader{rss: map[int]uint64{10: 100, 20: 300}, memTotal: 1000, hz: 100, ncpu: 1}
	c := New(reader)
	snap := c.SampleService("svc", []int{10, 20})

	if snap["memory"].Absolute != 400 || snap["memory"].Unit != MetricUnitBytes || !snap["memory"].HasPercent || snap["memory"].Percent != 40 {
		t.Fatalf("memory = %+v, want 400 bytes / 40%%", snap["memory"])
	}
	if snap["process_count"].Absolute != 2 {
		t.Fatalf("process_count = %v, want 2", snap["process_count"].Absolute)
	}
	// First cycle: cpu rate not ready.
	if snap["cpu"].Ready {
		t.Errorf("cpu must not be ready on the first cycle")
	}
}

func TestServiceGaugesNotReadyWhenAllReadsFail(t *testing.T) {
	// PIDs were discovered but every /proc read fails (they exited or are
	// unreadable). The summed gauges must be not-ready rather than a measured 0,
	// so a `fds < N` / `threads < N` threshold does not fire spuriously.
	reader := fakeReader{hz: 100, ncpu: 1} // all maps nil -> every read returns ok=false
	c := New(reader)
	snap := c.SampleService("svc", []int{10, 20})

	for _, name := range []string{"memory", "fds", "threads", "process_count"} {
		if snap[name].Ready {
			t.Errorf("%s must not be ready when no process could be read: %+v", name, snap[name])
		}
	}
	if snap["process_count"].Absolute != 0 {
		t.Fatalf("process_count = %v, want 0 found", snap["process_count"].Absolute)
	}
}

func TestServiceGaugesReadyZeroOnEmptyTree(t *testing.T) {
	// An empty process set is a genuine zero (the service has no processes), so
	// the gauges are ready, allowing a `process_count < 1` alert to fire.
	c := New(fakeReader{hz: 100, ncpu: 1})
	snap := c.SampleService("svc", nil)

	if !snap["process_count"].Ready || snap["process_count"].Absolute != 0 {
		t.Fatalf("process_count on empty tree = %+v, want ready 0", snap["process_count"])
	}
	if !snap["memory"].Ready || snap["memory"].Absolute != 0 {
		t.Fatalf("memory on empty tree = %+v, want ready 0", snap["memory"])
	}
}

func TestServiceProcessCountReflectsAlive(t *testing.T) {
	// Three PIDs handed in but only two are still readable; process_count must
	// report the two alive, not the three discovered.
	reader := fakeReader{rss: map[int]uint64{10: 100, 12: 50}, hz: 100, ncpu: 1}
	c := New(reader)
	snap := c.SampleService("svc", []int{10, 11, 12})
	if !snap["process_count"].Ready || snap["process_count"].Absolute != 2 {
		t.Fatalf("process_count = %+v, want ready 2 (11 exited)", snap["process_count"])
	}
}

func TestServiceSwapAggregatesOverTree(t *testing.T) {
	// Per-service swap must sum the parent and all children (like RSS), and report
	// its share of total swap. swapReader supplies the machine swap capacity.
	reader := swapReader{
		swap: map[int]uint64{10: 100, 11: 200, 12: 50}, // parent + two children
		hz:   100, ncpu: 1,
		swapTotal: 1000, swapOK: true,
	}
	c := New(reader)
	snap := c.SampleService("svc", []int{10, 11, 12})

	sw, ok := snap["swap"]
	if !ok {
		t.Fatal("a reader with ProcessSwap must produce a swap metric")
	}
	if sw.Absolute != 350 {
		t.Fatalf("swap absolute = %v, want 350 (sum across the tree)", sw.Absolute)
	}
	if !sw.HasPercent || sw.Percent != 35 {
		t.Fatalf("swap percent = %v (has=%v), want 35%% of total swap", sw.Percent, sw.HasPercent)
	}
}

func TestServiceSwapUnavailableWithoutReadings(t *testing.T) {
	c := New(fakeReader{rss: map[int]uint64{10: 100}, ncpu: 1, hz: 100})
	if reading := c.SampleService("svc", []int{10})[MetricSwap]; reading.Ready {
		t.Fatal("unreadable process swap must not be reported as a measured zero")
	}
}

func TestSampleServiceUsesCombinedMemoryTotals(t *testing.T) {
	reader := &combinedMemoryReader{
		rss:         map[int]uint64{10: 100},
		swap:        map[int]uint64{10: 50},
		hz:          100,
		ncpu:        1,
		memoryTotal: 1000,
		memoryOK:    true,
		swapTotal:   200,
		swapOK:      true,
	}
	snap := New(reader).SampleService("svc", []int{10})

	if reader.combinedCalls != 1 {
		t.Fatalf("memory sample calls = %d, want 1", reader.combinedCalls)
	}
	if snap["memory"].Percent != 10 {
		t.Fatalf("memory percent = %v, want 10", snap["memory"].Percent)
	}
	if snap["swap"].Percent != 25 {
		t.Fatalf("swap percent = %v, want 25", snap["swap"].Percent)
	}
}

// assertServiceCPURate samples a one-PID service twice a second apart — baseTicks
// then nextTicks of cumulative CPU on a 100Hz/2-CPU reader — and asserts cpu is
// ready with a percentage accepted by wantPct.
func assertServiceCPURate(t *testing.T, baseTicks, nextTicks uint64, wantPct func(float64) bool) {
	t.Helper()
	clock := time.Unix(0, 0)
	reader := fakeReader{cpu: map[int]uint64{10: baseTicks}, hz: 100, ncpu: 2}
	c := New(reader)
	c.Now = func() time.Time { return clock }
	c.SampleService("svc", []int{10}) // baseline

	clock = clock.Add(time.Second)
	reader.cpu[10] = nextTicks
	c.Reader = reader
	snap := c.SampleService("svc", []int{10})

	if !snap["cpu"].Ready {
		t.Fatal("cpu should be ready on the second cycle")
	}
	if got := snap["cpu"].Percent; !wantPct(got) {
		t.Fatalf("cpu%% = %v", got)
	}
}

func TestServiceCPURate(t *testing.T) {
	// 100 ticks over 1s = 1 CPU-second; with 2 CPUs that is 1/(1*2)*100 = 50%.
	assertServiceCPURate(t, 0, 100, func(p float64) bool { return p >= 49.9 && p <= 50.1 })
}

func TestServiceCPURateClampsOnTickDrop(t *testing.T) {
	// When the tree's cumulative CPU ticks drop between cycles (a worker restarts,
	// or a busy PID is replaced by a fresh one), cur < prev. The rate must clamp
	// to 0, not underflow the unsigned subtraction into a bogus huge percentage.
	assertServiceCPURate(t, 500, 100, func(p float64) bool { return p == 0 })
}

func TestSampleServiceCPUPerProcessAndAggregate(t *testing.T) {
	// SampleServiceCPU is the web-only path: it returns per-process single-core
	// rates plus the cpu_thread (max) and whole-machine aggregates, against the
	// previous call for the service.
	clock := time.Unix(0, 0)
	reader := fakeReader{cpu: map[int]uint64{10: 0, 11: 0, 12: 0}, hz: 100, ncpu: 4}
	c := New(reader)
	c.Now = func() time.Time { return clock }

	first := c.SampleServiceCPU("svc", NewProcessObservation(c.Reader, []int{10, 11, 12}))
	if first.CPU.Ready || first.CPUThread.Ready {
		t.Fatal("no rate on the first observation")
	}
	if len(first.PerProc) != 0 {
		t.Fatalf("PerProc should be empty on first cycle, got %v", first.PerProc)
	}

	// One second later: pid 11 used 80 ticks (~80% of one core), pid 10 used 20,
	// pid 12 idle.
	clock = clock.Add(time.Second)
	reader.cpu[10], reader.cpu[11], reader.cpu[12] = 20, 80, 0
	c.Reader = reader
	sc := c.SampleServiceCPU("svc", NewProcessObservation(c.Reader, []int{10, 11, 12}))

	if sc.NumCPU != 4 {
		t.Fatalf("NumCPU = %d, want 4", sc.NumCPU)
	}
	if got := sc.PerProc[11]; got < 79.9 || got > 80.1 {
		t.Fatalf("PerProc[11] = %v, want ~80 (single-core)", got)
	}
	if got := sc.PerProc[10]; got < 19.9 || got > 20.1 {
		t.Fatalf("PerProc[10] = %v, want ~20", got)
	}
	if got := sc.CPUThread.Percent; got < 79.9 || got > 80.1 {
		t.Fatalf("CPUThread = %v, want ~80 (busiest single thread)", got)
	}
	// Whole-machine: 100 ticks = 1 CPU-second over 4 cores -> 25%.
	if got := sc.CPU.Percent; got < 24.9 || got > 25.1 {
		t.Fatalf("CPU (whole-machine) = %v, want ~25", got)
	}
}

func TestServiceCPUThreadMaxOverTree(t *testing.T) {
	// cpu_thread tracks the busiest single thread against ONE core, regardless
	// of how many CPUs the host has.
	clock := time.Unix(0, 0)
	reader := fakeReader{cpu: map[int]uint64{10: 0, 11: 0, 12: 0}, hz: 100, ncpu: 8}
	c := New(reader)
	c.Now = func() time.Time { return clock }

	snap := c.SampleService("svc", []int{10, 11, 12})
	if snap["cpu_thread"].Ready {
		t.Fatal("cpu_thread must not be ready on the first cycle")
	}

	// One second later: pid 11 used 95 ticks (~95% of one core), the others little.
	clock = clock.Add(time.Second)
	reader.cpu[10], reader.cpu[11], reader.cpu[12] = 10, 95, 5
	c.Reader = reader
	snap = c.SampleService("svc", []int{10, 11, 12})

	if !snap["cpu_thread"].Ready {
		t.Fatal("cpu_thread should be ready on the second cycle")
	}
	// Busiest process is pid 11 at ~95% of one thread — NOT diluted by the 8 cores
	// the way the whole-machine `cpu` metric would be.
	if got := snap["cpu_thread"].Percent; got < 94.9 || got > 95.1 {
		t.Fatalf("cpu_thread = %v, want ~95 (busiest single thread on one core)", got)
	}
	// The whole-machine cpu sums all three (110 ticks = 1.1s) over 8 cores ->
	// ~13.75%, which looks unremarkable even though one process is pegging a core.
	if got := snap["cpu"].Percent; got < 13.5 || got > 14 {
		t.Fatalf("cpu (whole-machine) = %v, want ~13.75", got)
	}
}

func TestCPUThreadCanExceed100ForMultithreaded(t *testing.T) {
	// A multi-threaded process accrues utime+stime across its threads, so its
	// single-thread rate can exceed 100% (it spans more than one core).
	clock := time.Unix(0, 0)
	reader := fakeReader{cpu: map[int]uint64{10: 0}, hz: 100, ncpu: 4}
	c := New(reader)
	c.Now = func() time.Time { return clock }
	c.SampleService("svc", []int{10})

	clock = clock.Add(time.Second)
	reader.cpu[10] = 250 // 2.5 cores' worth in one second
	c.Reader = reader
	snap := c.SampleService("svc", []int{10})
	if got := snap["cpu_thread"].Percent; got < 249.9 || got > 250.1 {
		t.Fatalf("cpu_thread = %v, want ~250", got)
	}
}

func TestServiceCPUAggregatesOverTree(t *testing.T) {
	// CPU% must sum the parent and all child processes of the service.
	clock := time.Unix(0, 0)
	reader := fakeReader{cpu: map[int]uint64{10: 0, 11: 0, 12: 0}, hz: 100, ncpu: 4}
	c := New(reader)
	c.Now = func() time.Time { return clock }

	c.SampleService("svc", []int{10, 11, 12}) // parent + two children, 0 ticks

	// One second later: parent +100, child +200, child +100 = 400 ticks =
	// 4 CPU-seconds. With 4 CPUs that is 4/(1*4)*100 = 100%.
	clock = clock.Add(time.Second)
	reader.cpu[10], reader.cpu[11], reader.cpu[12] = 100, 200, 100
	c.Reader = reader
	snap := c.SampleService("svc", []int{10, 11, 12})

	if !snap["cpu"].Ready {
		t.Fatal("cpu should be ready on the second cycle")
	}
	if got := snap["cpu"].Percent; got < 99.9 || got > 100.1 {
		t.Fatalf("cpu%% = %v, want ~100 (sum across the tree)", got)
	}
}

func TestCountCPULines(t *testing.T) {
	stat := "cpu  100 0 50 800 0 0 0 0 0 0\n" +
		"cpu0 25 0 12 200 0 0 0 0 0 0\n" +
		"cpu1 25 0 13 200 0 0 0 0 0 0\n" +
		"cpu2 25 0 13 200 0 0 0 0 0 0\n" +
		"cpu3 25 0 12 200 0 0 0 0 0 0\n" +
		"intr 12345\nctxt 67890\nbtime 1700000000\nprocesses 100\n"
	if n := countCPULines([]byte(stat)); n != 4 {
		t.Fatalf("countCPULines = %d, want 4 (the aggregate 'cpu' line is excluded)", n)
	}
	if n := countCPULines([]byte("cpu 1 2 3\n")); n != 0 {
		t.Fatalf("countCPULines with only the aggregate line = %d, want 0", n)
	}
}

func TestSampleSystemUsesCombinedMemoryTotals(t *testing.T) {
	reader := &combinedMemoryReader{
		hz: 100, ncpu: 1,
		memoryTotal: 1000,
		memoryUsed:  250,
		memoryOK:    true,
		swapTotal:   2000,
		swapUsed:    500,
		swapOK:      true,
	}
	snap := New(reader).SampleSystem()

	if reader.combinedCalls != 1 {
		t.Fatalf("memory sample calls = %d, want 1", reader.combinedCalls)
	}
	if snap["total_memory"].Percent != 25 {
		t.Fatalf("total_memory percent = %v, want 25", snap["total_memory"].Percent)
	}
	if snap["total_swap"].Percent != 25 {
		t.Fatalf("total_swap percent = %v, want 25", snap["total_swap"].Percent)
	}
}

func TestSystemCPUModesUseOneDelta(t *testing.T) {
	snap := Snapshot{}
	first, ok := parseSystemCPU("cpu 10 5 20 50 15 0 0 0 8 1")
	if !ok {
		t.Fatal("missing initial sample")
	}
	first.publish(snap, nil)
	for _, key := range []string{MetricCPUUser, MetricCPUSystem, MetricCPUIOWait} {
		if snap[key].Ready {
			t.Fatalf("%s ready without baseline", key)
		}
	}
	next, ok := parseSystemCPU("cpu 30 10 30 95 30 3 2 0 24 2")
	if !ok {
		t.Fatal("missing second sample")
	}
	next.publish(snap, &first)
	for key, want := range map[string]float64{MetricTotalCPU: 40, MetricCPUUser: 25, MetricCPUSystem: 10, MetricCPUIOWait: 15} {
		if r := snap[key]; !r.Ready || !r.HasPercent || r.Percent != want {
			t.Errorf("%s = %+v, want %v%%", key, r, want)
		}
	}
	reset := next
	reset.IOWait--
	reset.Total += 10
	reset.publish(snap, &next)
	if snap[MetricCPUIOWait].Ready || !snap[MetricCPUUser].Ready {
		t.Fatal("iowait reset must invalidate only its rate")
	}
	old, _ := parseSystemCPU("cpu 10 5 20 50")
	snap = Snapshot{}
	old.publish(snap, nil)
	if _, present := snap[MetricCPUIOWait]; present {
		t.Fatal("fabricated iowait")
	}
	next.publish(snap, &old)
	if snap[MetricCPUIOWait].Ready {
		t.Fatal("iowait requires two samples")
	}
}

func TestSystemCPURateAndFreshness(t *testing.T) {
	clock := time.Unix(0, 0)
	reader := fakeReader{memTotal: 1000, memUsed: 250, sysBusy: 0, sysTotal: 0, hz: 100, ncpu: 1}
	c := New(reader)
	c.Now = func() time.Time { return clock }

	c.SampleSystem() // baseline

	clock = clock.Add(10 * time.Second)
	reader.sysBusy = 30
	reader.sysTotal = 100
	c.Reader = reader
	snap := c.SampleSystem()

	if got := snap["total_cpu"].Percent; got < 29.9 || got > 30.1 {
		t.Fatalf("total_cpu%% = %v, want ~30", got)
	}
	if snap["total_memory"].Percent != 25 {
		t.Fatalf("total_memory%% = %v, want 25", snap["total_memory"].Percent)
	}
	if snap["load1"].Absolute != 1.5 {
		t.Fatalf("load1 = %v, want 1.5", snap["load1"].Absolute)
	}

	// A second call within the freshness window returns the cached snapshot
	// (does not advance the rate baseline).
	reader.sysBusy = 999
	c.Reader = reader
	cached := c.SampleSystem()
	if cached["total_cpu"].Percent != snap["total_cpu"].Percent {
		t.Fatalf("system sample within freshness window should be cached")
	}
}

// A backward CPU counter (a reset) must not underflow into a bogus rate: the
// sample is simply not ready, like the per-process and IO rate samplers.
func TestSampleSystemCPUCounterReset(t *testing.T) {
	clock := time.Unix(0, 0)
	reader := fakeReader{memTotal: 1000, memUsed: 250, sysBusy: 100, sysTotal: 200, hz: 100, ncpu: 1}
	c := New(reader)
	c.Now = func() time.Time { return clock }
	c.SampleSystem() // baseline

	clock = clock.Add(time.Hour) // past the freshness window
	reader.sysBusy = 50          // counter went backward
	reader.sysTotal = 300
	c.Reader = reader
	r := c.SampleSystem()["total_cpu"]

	if r.Ready {
		t.Fatalf("total_cpu must not be ready after a backward counter, got Percent=%v", r.Percent)
	}
	if r.Percent != 0 {
		t.Fatalf("total_cpu%% = %v, want 0 (no underflow rate)", r.Percent)
	}
}

func TestCountCPULinesEdgeLines(t *testing.T) {
	// A bare "cpu" line (length 3) must be skipped without indexing line[3].
	if n := countCPULines([]byte("cpu\n")); n != 0 {
		t.Fatalf("bare cpu line = %d, want 0", n)
	}
	// "cpu9" counts: line[3]=='9' is within the inclusive digit range.
	if n := countCPULines([]byte("cpu9 1 2 3\n")); n != 1 {
		t.Fatalf("cpu9 = %d, want 1", n)
	}
}

func TestServiceIOCombinedSumsReadAndWrite(t *testing.T) {
	// io = Δ(read+write) = (4000+6000)-(1000+2000) = 7000 B over 1s.
	assertServiceIORate(t, 1000, 2000, 4000, 6000, 7000)
}

func TestSystemCPUDeltaWithNonzeroBaseline(t *testing.T) {
	clock := time.Unix(0, 0)
	reader := fakeReader{sysBusy: 100, sysTotal: 500, hz: 100, ncpu: 1}
	c := New(reader)
	c.Now = func() time.Time { return clock }
	c.SystemFreshness = 0 // no caching between cycles
	c.SampleSystem()      // baseline busy=100 total=500

	clock = clock.Add(time.Second)
	reader.sysBusy, reader.sysTotal = 130, 700
	c.Reader = reader
	// Δbusy=30, Δtotal=200 -> 15% (subtraction against the nonzero baseline).
	if got := c.SampleSystem()["total_cpu"].Percent; got < 14.9 || got > 15.1 {
		t.Fatalf("total_cpu = %v, want 15", got)
	}

	clock = clock.Add(time.Second)
	reader.sysTotal = 900 // busy unchanged at 130, total advances
	c.Reader = reader
	// busy unchanged is still a valid 0%% sample (busy >= prev, not strictly >).
	if got := c.SampleSystem()["total_cpu"]; !got.Ready || got.Percent != 0 {
		t.Fatalf("idle-system sample = %+v, want ready 0%%", got)
	}
}

func TestServiceFDsAndThreadsAggregate(t *testing.T) {
	reader := fakeReader{fds: map[int]uint64{10: 7, 20: 11}, threads: map[int]uint64{10: 3, 20: 5}, hz: 100, ncpu: 1}
	snap := New(reader).SampleService("svc", []int{10, 20})
	if !snap["fds"].Ready || snap["fds"].Absolute != 18 {
		t.Fatalf("fds = %+v, want ready 18", snap["fds"])
	}
	if !snap["threads"].Ready || snap["threads"].Absolute != 8 {
		t.Fatalf("threads = %+v, want ready 8", snap["threads"])
	}
}

// The fds percentage is the worst single process against its own soft
// RLIMIT_NOFILE: the limit is per process, so a tree sum against any one limit
// would be meaningless, and the process about to hit EMFILE is the one that
// matters (a collector that leaked to 32761/32768 stopped accepting connections
// while the tree sum looked unremarkable).
func TestServiceFDsPercentIsWorstProcessAgainstItsLimit(t *testing.T) {
	reader := fakeReader{
		fds:     map[int]uint64{10: 100, 20: 900, 30: 50},
		fdLimit: map[int]uint64{10: 1000, 20: 1000, 30: 100},
		hz:      100, ncpu: 1,
	}
	fds := New(reader).SampleService("svc", []int{10, 20, 30})["fds"]
	if !fds.Ready || !fds.HasAbsolute || fds.Absolute != 1050 {
		t.Fatalf("fds absolute = %+v, want the tree sum 1050", fds)
	}
	if !fds.HasPercent || fds.Percent != 90 {
		t.Fatalf("fds percent = %+v, want 90 (pid 20: 900/1000)", fds)
	}
	if fds.HasTotal {
		t.Fatalf("fds = %+v, must not publish a Total: the sum and the per-process limit do not combine", fds)
	}
}

// A count above the soft limit is not exhaustion: the limit was lowered after
// the descriptors were opened, which is how a privilege-separated child
// sandboxes itself (sshd's pre-authentication session holds six descriptors
// under RLIMIT_NOFILE 1). It must not become the tree's peak.
func TestServiceFDsPercentIgnoresProcessAboveItsLimit(t *testing.T) {
	reader := fakeReader{
		fds:     map[int]uint64{10: 100, 20: 6},
		fdLimit: map[int]uint64{10: 1000, 20: 1},
		hz:      100, ncpu: 1,
	}
	fds := New(reader).SampleService("svc", []int{10, 20})["fds"]
	if !fds.HasPercent || fds.Percent != 10 {
		t.Fatalf("fds percent = %+v, want 10 (pid 10: 100/1000), not the sandboxed pid 20", fds)
	}
	if fds.Absolute != 106 {
		t.Fatalf("fds absolute = %+v, want the tree sum 106 to keep counting the sandboxed process", fds)
	}
	t.Run("only a sandboxed process", func(t *testing.T) {
		reader := fakeReader{fds: map[int]uint64{20: 6}, fdLimit: map[int]uint64{20: 1}, hz: 100, ncpu: 1}
		fds := New(reader).SampleService("svc", []int{20})["fds"]
		if fds.HasPercent {
			t.Fatalf("fds = %+v, want no percentage when no process reports a usable limit", fds)
		}
	})
}

func TestServiceFDsNoPercentWithoutLimit(t *testing.T) {
	t.Run("reader with unavailable fd limits", func(t *testing.T) {
		fds := New(readerNoSwap{}).SampleService("svc", []int{10})["fds"]
		if fds.HasPercent {
			t.Fatalf("fds = %+v, want no percentage when the reader cannot read limits", fds)
		}
	})
	t.Run("limit unreadable or unlimited", func(t *testing.T) {
		reader := fakeReader{fds: map[int]uint64{10: 7}, fdLimit: map[int]uint64{}, hz: 100, ncpu: 1}
		fds := New(reader).SampleService("svc", []int{10})["fds"]
		if !fds.Ready || fds.Absolute != 7 || fds.HasPercent {
			t.Fatalf("fds = %+v, want ready 7 without a percentage", fds)
		}
	})
}

func TestSampleServiceCPUNoCPUCount(t *testing.T) {
	clock := time.Unix(0, 0)
	reader := fakeReader{cpu: map[int]uint64{10: 0}, hz: 100, ncpu: 0}
	c := New(reader)
	c.Now = func() time.Time { return clock }
	c.SampleServiceCPU("svc", NewProcessObservation(c.Reader, []int{10})) // prime

	clock = clock.Add(time.Second)
	reader.cpu[10] = 100
	c.Reader = reader
	sc := c.SampleServiceCPU("svc", NewProcessObservation(c.Reader, []int{10}))
	// With ncpu == 0 the whole-machine CPU% is not computable (ncpu > 0 guard).
	if sc.CPU.Ready {
		t.Fatalf("ncpu 0 must leave CPU not ready: %+v", sc.CPU)
	}
	// The per-process thread rate is still produced.
	if !sc.CPUThread.Ready {
		t.Fatal("CPUThread should still be ready")
	}
}

func TestServiceSwapNoPercentWhenZeroTotal(t *testing.T) {
	// A host with a swap device reporting 0 total (swapOK true, swapTotal 0) must
	// not compute a percentage (no divide by zero).
	reader := swapReader{
		swap: map[int]uint64{10: 50}, hz: 100, ncpu: 1,
		swapTotal: 0, swapOK: true,
	}
	sw := New(reader).SampleService("svc", []int{10})["swap"]
	if sw.Absolute != 50 {
		t.Fatalf("swap absolute = %v, want 50", sw.Absolute)
	}
	if sw.HasPercent {
		t.Fatalf("zero swap total must not yield a percent: %+v", sw)
	}
}

func TestSampleSystemFreshnessBoundary(t *testing.T) {
	clock := time.Unix(0, 0)
	reader := fakeReader{memTotal: 1000, memUsed: 250, sysBusy: 0, sysTotal: 0, hz: 100, ncpu: 1}
	c := New(reader)
	c.Now = func() time.Time { return clock }
	c.SampleSystem() // baseline at t0

	clock = clock.Add(c.SystemFreshness) // exactly the freshness window
	reader.sysBusy, reader.sysTotal = 60, 100
	c.Reader = reader
	// The cache is valid for strictly-less-than SystemFreshness, so at exactly the
	// window it must recompute (fresh 60% rate), not return the stale baseline.
	got := c.SampleSystem()["total_cpu"]
	if !got.Ready || got.Percent < 59.9 || got.Percent > 60.1 {
		t.Fatalf("sample at the freshness boundary must recompute, got %+v", got)
	}
}

// TestCPUThreadMeasuresBusiestThread drives the stored-metric path end to end. pid 10
// burns 300% of one core across three threads; cpu_thread must report the 100% a
// single core actually gave it, not the 300% sum.
//
// It also pins the one-cycle delay: deciding whether a process is worth thread-reading
// needs its rate, which needs two process samples, so the first cycle with a rate can
// only bound.
func TestCPUThreadMeasuresBusiestThread(t *testing.T) {
	clock := time.Unix(0, 0)
	reader := fakeReader{
		cpu:     map[int]uint64{10: 0},
		threads: map[int]uint64{10: 3},
		threadCPU: map[int]map[int]uint64{
			10: {101: 0, 102: 0, 103: 0},
		},
		hz: 100, ncpu: 8,
	}
	c := New(reader)
	c.Now = func() time.Time { return clock }

	if snap := c.SampleService("svc", []int{10}); snap[MetricCPUThread].Ready {
		t.Fatal("cpu_thread must not be ready on the first cycle: no delta yet")
	}

	// Cycle 2: the process rate appears (300% of one core) but no per-thread delta
	// exists yet, so the reading is the process-rate bound.
	clock = clock.Add(time.Second)
	reader.cpu[10] = 300
	reader.threadCPU[10] = map[int]uint64{101: 100, 102: 100, 103: 100}
	c.Reader = reader
	snap := c.SampleService("svc", []int{10})
	if got := snap[MetricCPUThread]; !got.Ready || got.Percent != 300 {
		t.Fatalf("cycle 2 (bound): got %+v, want the 300%% process bound", got)
	}

	// Cycle 3: two per-thread samples exist, so the measurement replaces the bound.
	clock = clock.Add(time.Second)
	reader.cpu[10] = 600
	reader.threadCPU[10] = map[int]uint64{101: 200, 102: 200, 103: 200}
	c.Reader = reader
	snap = c.SampleService("svc", []int{10})
	if got := snap[MetricCPUThread]; !got.Ready || got.Percent != 100 {
		t.Fatalf("cycle 3 (measured): got %+v, want 100%% — one core's worth, not the 300%% sum", got)
	}
}

// TestCPUThreadFloorLeavesIdleThreadsUnread is the cost guard: a container runtime
// idling with hundreds of threads must not cost one file read each, every cycle.
func TestCPUThreadFloorLeavesIdleThreadsUnread(t *testing.T) {
	clock := time.Unix(0, 0)
	var reads []int
	reader := fakeReader{
		cpu:     map[int]uint64{10: 0},
		threads: map[int]uint64{10: 800},
		hz:      100, ncpu: 8,
		threadCPUReads: &reads,
	}
	c := New(reader)
	c.Now = func() time.Time { return clock }
	c.SampleService("svc", []int{10})

	// One tick of CPU over a second: 1% of one core, far below the floor.
	clock = clock.Add(time.Second)
	reader.cpu[10] = 1
	c.Reader = reader
	snap := c.SampleService("svc", []int{10})

	if len(reads) != 0 {
		t.Errorf("idle process was thread-read %d time(s) (pids %v); the floor exists to prevent that", len(reads), reads)
	}
	if got := snap[MetricCPUThread]; !got.Ready || got.Percent != 1 {
		t.Fatalf("unsampled process: got %+v, want its own 1%% rate as the bound", got)
	}
}

// TestSampleServiceCPUReportsPerProcessMaxCore covers the live Web UI path. It must
// agree with the stored metric — same helper underneath — and additionally say, per
// process, whether the figure was measured or bounded, since the table marks a bound.
func TestSampleServiceCPUReportsPerProcessMaxCore(t *testing.T) {
	clock := time.Unix(0, 0)
	reader := fakeReader{
		cpu:     map[int]uint64{10: 0, 20: 0},
		threads: map[int]uint64{10: 4, 20: 1},
		threadCPU: map[int]map[int]uint64{
			10: {101: 0, 102: 0},
		},
		hz: 100, ncpu: 4,
	}
	c := New(reader)
	c.Now = func() time.Time { return clock }
	c.SampleServiceCPU("svc", NewProcessObservation(c.Reader, []int{10, 20}))

	// Two more cycles so pid 10's threads have a delta of their own: 400% of one core
	// each cycle, split 300/100 between two threads. The second cycle's result is the
	// one under test — re-sampling without advancing the clock would leave no delta.
	var out ServiceCPU
	// pid 20 keeps burning CPU too, so its rate stays non-zero: a zero bound would be
	// reported as exact (nothing can be below zero), which is not the case under test.
	for _, ticks := range []struct{ proc, p20, t1, t2 uint64 }{{400, 50, 300, 100}, {800, 100, 600, 200}} {
		clock = clock.Add(time.Second)
		reader.cpu[10] = ticks.proc
		reader.cpu[20] = ticks.p20
		reader.threadCPU[10] = map[int]uint64{101: ticks.t1, 102: ticks.t2}
		c.Reader = reader
		out = c.SampleServiceCPU("svc", NewProcessObservation(c.Reader, []int{10, 20}))
	}

	if got := out.PerProcMaxCore[10]; got != 300 {
		t.Errorf("pid 10 max core: got %v, want 300%% (its busiest thread, not the 400%% tree)", got)
	}
	if !out.PerProcMaxCoreExact[10] {
		t.Error("pid 10 was thread-sampled, so its figure must be reported as measured")
	}
	// pid 20 is single-threaded: never read, and its own rate is already exact.
	if out.PerProcMaxCoreExact[20] {
		t.Error("pid 20 was never thread-sampled, so its figure must be reported as a bound")
	}
	if !out.CPUThread.Ready || out.CPUThread.Percent != 300 {
		t.Errorf("aggregate cpu_thread: got %+v, want the 300%% busiest thread", out.CPUThread)
	}
}

// TestCPUThreadFloorReleasesACooledProcess guards the floor against latching. A
// process that spikes once must go back to being bounded: if carrying per-thread
// state were enough to keep sampling, every cycle would repopulate that state and a
// single spike would pin hundreds of reads per cycle forever — exactly the cost the
// floor exists to bound.
func TestCPUThreadFloorReleasesACooledProcess(t *testing.T) {
	clock := time.Unix(0, 0)
	var reads []int
	reader := fakeReader{
		cpu:       map[int]uint64{10: 0},
		threads:   map[int]uint64{10: 800},
		threadCPU: map[int]map[int]uint64{10: {101: 0}},
		hz:        100, ncpu: 8,
		threadCPUReads: &reads,
	}
	c := New(reader)
	c.Now = func() time.Time { return clock }
	c.SampleService("svc", []int{10})

	// One hot cycle: 50% of one core, above the floor, so its threads are read.
	clock = clock.Add(time.Second)
	reader.cpu[10] = 50
	reader.threadCPU[10] = map[int]uint64{101: 50}
	c.Reader = reader
	c.SampleService("svc", []int{10})
	if len(reads) == 0 {
		t.Fatal("a process above the floor must have its threads read")
	}

	// Now idle for several cycles. Reads must stop, not continue forever.
	before := len(reads)
	for range 4 {
		clock = clock.Add(time.Second)
		c.Reader = reader // cpu unchanged: 0% this cycle
		c.SampleService("svc", []int{10})
	}
	after := len(reads) - before
	// One trailing read is the intended courtesy: it completes the measurement for the
	// cycle the process was still hot in. Four is the latch.
	if after > 1 {
		t.Errorf("cooled process was thread-read %d more time(s) over 4 idle cycles; want at most 1", after)
	}
}

func TestSystemLoadCarriesHostCPUCapacity(t *testing.T) {
	for _, ncpu := range []int{0, 8} {
		snapshot := New(fakeReader{ncpu: ncpu}).SampleSystem()
		for _, name := range []string{MetricLoad1, MetricLoad5, MetricLoad15} {
			r := snapshot[name]
			if !r.HasAbsolute || r.Total != float64(ncpu) || r.HasTotal != (ncpu > 0) {
				t.Fatalf("%s with %d host CPUs: %+v", name, ncpu, r)
			}
		}
	}
}

func (readerNoSwap) ProcessSwap(int) (uint64, bool)            { return 0, false }
func (readerNoSwap) ProcessFDLimit(int) (uint64, bool)         { return 0, false }
func (readerNoSwap) MemoryTotals(_ time.Duration) MemoryTotals { return MemoryTotals{} }

func (r fakeReader) MemoryTotals(_ time.Duration) MemoryTotals {
	return MemoryTotals{MemoryTotal: r.memTotal, MemoryUsed: r.memUsed, MemoryOK: r.memTotal > 0}
}

// sharedMemoryReader adds per-process shared memory to fakeReader.
type sharedMemoryReader struct {
	fakeReader
	shared map[int]uint64
}

func (r sharedMemoryReader) ProcessMemory(pid int) (uint64, uint64, bool) {
	v, ok := r.rss[pid]
	return v, r.shared[pid], ok
}

func TestResidentMemoryCountsSharedPagesOnce(t *testing.T) {
	var single ResidentMemory
	single.Add(1000, 400)
	if got := single.Bytes(); got != 1000 {
		t.Fatalf("one process = %d, want its RSS 1000", got)
	}
	var workers ResidentMemory
	for range 100 {
		workers.Add(150, 100) // 50 private each, a 100-byte cache they all map
	}
	if got := workers.Bytes(); got != 100*50+100 {
		t.Fatalf("100 workers = %d, want their private parts plus one shared part (%d)", got, 100*50+100)
	}
	var odd ResidentMemory
	odd.Add(10, 20)
	if got := odd.Bytes(); got != 10 {
		t.Fatalf("shared above resident = %d, want it clamped to the RSS 10", got)
	}
}

// Summing each worker's RSS counted a shared cache once per worker: on one
// host, 120 php-fpm workers read 107% of RAM while their PSS was 32%, and an
// alert-if-memory-high above 30% fired on hosts whose workers held 6-9%.
func TestSampleServiceCountsSharedMemoryOnce(t *testing.T) {
	r := sharedMemoryReader{
		rss: map[int]uint64{1: 400, 2: 300, 3: 300}, memTotal: 10000, hz: 100, ncpu: 1,
		shared: map[int]uint64{1: 200, 2: 250, 3: 250},
	}
	snap := New(r).SampleService("php-fpm", []int{1, 2, 3})
	mem := snap[MetricMemory]
	if want := float64(200 + 50 + 50 + 250); mem.Absolute != want || !mem.Ready {
		t.Fatalf("memory = %+v, want %v bytes", mem, want)
	}
	if mem.Percent != 5.5 {
		t.Fatalf("memory percent = %v, want 5.5", mem.Percent)
	}
}
