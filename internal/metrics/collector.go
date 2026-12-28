package metrics

import (
	"slices"
	"sync"
	"time"
)

// Service metric names: the per-service Snapshot keys the collector emits and
// that checks/rules reference. Centralized so the vocabulary cannot drift.
const (
	MetricMemory       = "memory"
	MetricSwap         = "swap"
	MetricProcessCount = "process_count"
	MetricFds          = "fds"
	MetricThreads      = "threads"
	MetricCPU          = "cpu"
	MetricCPUThread    = "cpu_thread"
	MetricIORead       = "io_read"
	MetricIOWrite      = "io_write"
	MetricIO           = "io"
)

// System metric names: the host-scope Snapshot keys (whole-machine totals and
// load averages).
const (
	MetricTotalCPU    = "total_cpu"
	MetricCPUUser     = "cpu_user"
	MetricCPUSystem   = "cpu_system"
	MetricCPUIOWait   = "cpu_iowait"
	MetricTotalMemory = "total_memory"
	MetricTotalSwap   = "total_swap"
	MetricLoad1       = "load1"
	MetricLoad5       = "load5"
	MetricLoad15      = "load15"
)

// DefaultSystemFreshness bounds shared host observations unless a collector supplies its own window.
const DefaultSystemFreshness = 2 * time.Second

// Reader abstracts the /proc and /sys reads the collector needs, so rate and
// percentage math can be tested without real processes.
type Reader interface {
	processMetricReader
	// MemoryTotals returns one memory/swap sample no older than maxAge.
	// A non-positive maxAge requests a fresh read.
	MemoryTotals(maxAge time.Duration) MemoryTotals
	// ProcessSwap returns swapped-out bytes; false means unavailable.
	ProcessSwap(pid int) (uint64, bool)
	// ProcessFDLimit returns the soft open-file limit; false means unavailable.
	ProcessFDLimit(pid int) (uint64, bool)
	// SystemCPU returns the aggregate counters from one /proc/stat sample.
	SystemCPU() (SystemCPUTicks, bool)
	// LoadAverages returns the 1/5/15-minute load averages.
	LoadAverages() (l1, l5, l15 float64, ok bool)
	// NumCPU is the number of logical CPUs.
	NumCPU() int
	// ClockTicks is the kernel USER_HZ (jiffies per second).
	ClockTicks() float64
}

// CPUThreadSampleFloorPercent is the per-process CPU rate, as a percentage of one
// core, at or above which a process's individual threads are read so cpu_thread can
// be measured rather than bounded.
//
// Below it the process rate itself is published as an upper bound: no single thread
// can exceed the whole process, so a bound never under-reports and a saturated core
// can never hide behind one. It can only over-report, and only under this floor —
// which is why the floor must stay far below any rule threshold anyone would set
// (the packaged catalog alerts at 90%). Raising it near a rule's threshold would let
// a bound trip an alert the measurement would not.
//
// The floor exists because the read is not free: one file per thread per cycle, and
// a container runtime idling with 800 threads would otherwise pay for all of them.
const CPUThreadSampleFloorPercent = 5.0

// procCPUSample remembers each process's CPU jiffies at a time, plus per-thread
// jiffies for the processes busy enough to be worth reading, so the busiest single
// thread in the tree can be measured against one core.
type procCPUSample struct {
	ticks map[int]uint64
	// threadTicks is pid -> tid -> jiffies, populated only for the pids that met
	// CPUThreadSampleFloorPercent when this sample was taken. A rate needs the same
	// pid in two consecutive samples, so a process that just became busy is bounded
	// for one cycle and measured from the next.
	threadTicks map[int]map[int]uint64
	at          time.Time
}

// ioCounters is one process's cumulative read/write bytes.
type ioCounters struct {
	read  uint64
	write uint64
}

// procIOSample remembers each process's cumulative I/O at a time, so rates are
// summed from per-process deltas like CPU (see serviceIORates).
type procIOSample struct {
	counters map[int]ioCounters
	at       time.Time
}

// SystemCPUTicks holds cumulative whole-host counters in kernel clock ticks.
type SystemCPUTicks struct {
	Busy, Total, User, System, IOWait uint64
	HasIOWait                         bool
}

func (cur SystemCPUTicks) publish(snap Snapshot, prev *SystemCPUTicks) {
	if prev == nil {
		prev = &cur
	}
	// Linux can report a decreasing iowait. Reject impossible deltas for
	// each rate independently so a reset never wraps into a high alert.
	rate := func(before, after uint64) Reading {
		r := Reading{HasPercent: true}
		if cur.Total > prev.Total && after >= before && after-before <= cur.Total-prev.Total {
			r.Percent = float64(after-before) / float64(cur.Total-prev.Total) * PercentScale
			r.Ready = true
		}
		return r
	}
	snap[MetricTotalCPU] = rate(prev.Busy, cur.Busy)
	snap[MetricCPUUser] = rate(prev.User, cur.User)
	snap[MetricCPUSystem] = rate(prev.System, cur.System)
	if cur.HasIOWait {
		if prev.HasIOWait {
			snap[MetricCPUIOWait] = rate(prev.IOWait, cur.IOWait)
		} else {
			snap[MetricCPUIOWait] = Reading{HasPercent: true}
		}
	}
}

// Collector samples service and system metrics, remembering the previous CPU
// sample to compute rates. It is safe for concurrent use by service
// workers; system metrics are cached briefly so concurrent workers in one cycle
// share a single system computation instead of corrupting the rate.
type Collector struct {
	Reader          Reader
	Now             func() time.Time
	SystemFreshness time.Duration

	mu               sync.Mutex
	prevServiceProcs map[string]procCPUSample
	prevServiceIO    map[string]procIOSample
	prevSystem       *SystemCPUTicks
	lastSystem       Snapshot
	lastSystemA      time.Time
}

// New returns a Collector over reader.
func New(reader Reader) *Collector {
	return &Collector{
		Reader:           reader,
		Now:              time.Now,
		SystemFreshness:  DefaultSystemFreshness,
		prevServiceProcs: map[string]procCPUSample{},
		prevServiceIO:    map[string]procIOSample{},
	}
}

// ForgetService drops rate baselines for a service-like sampling key. Dynamic
// consumers such as interactive sessions call it when a target disappears so
// short-lived identities cannot grow the collector maps without bound.
func (c *Collector) ForgetService(service string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.prevServiceProcs, service)
	delete(c.prevServiceIO, service)
}

// SampleService computes the service-scope metrics over its discovered process
// set — which includes the matched processes AND their descendants, so every
// metric below sums across the whole tree (parent + children): memory (resident
// memory with shared pages counted once, see ResidentMemory; bytes and % of
// RAM), swap, cpu (whole-machine rate %), process_count,
// io/io_read/io_write (rate, bytes/s), fds and threads. Two readings are not
// sums: cpu_thread is the busiest single thread's rate against one CPU thread,
// and the fds percentage is the worst single process against its own soft
// RLIMIT_NOFILE (see fdPeak).
func (c *Collector) SampleService(service string, pids []int) Snapshot {
	return c.sampleService(service, pids, c.Reader)
}

// SampleServiceObserved computes rates from a shared cycle observation while
// retaining this collector's independent rate baselines and optional readers.
func (c *Collector) SampleServiceObserved(service string, observation *ProcessObservation) Snapshot {
	return c.sampleService(service, observation.pids, observation)
}

func (c *Collector) sampleService(service string, pids []int, reader processMetricReader) Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.Now()
	snap := Snapshot{}

	var peak fdPeak

	var resident ResidentMemory
	var fds, threads, swap uint64
	// Track how many processes actually contributed a successful read per metric,
	// so a gauge that summed nothing (every /proc read failed because the tree
	// exited or is unreadable) is reported as not-ready rather than a measured 0.
	// Otherwise a threshold like `fds < N` would fire spuriously and `fds > N`
	// could never fire. `present` (RSS-readable PIDs) is the alive-process count.
	var present, fdsOK, threadsOK, swapOK int
	curTicks := make(map[int]uint64, len(pids))   // per-process CPU jiffies this cycle
	curThreads := make(map[int]uint64, len(pids)) // per-process thread count, for the cpu_thread floor
	curIO := procIOSample{counters: make(map[int]ioCounters, len(pids)), at: now}
	for _, pid := range pids {
		if v, shared, ok := ProcessMemoryOf(reader, pid); ok {
			resident.Add(v, shared)
			present++
		}
		if v, ok := reader.ProcessCPU(pid); ok {
			curTicks[pid] = v
		}
		if v, ok := c.Reader.ProcessSwap(pid); ok {
			swap += v
			swapOK++
		}
		if rd, wr, ok := reader.ProcessIO(pid); ok {
			curIO.counters[pid] = ioCounters{read: rd, write: wr}
		}
		if v, ok := reader.ProcessFDs(pid); ok {
			fds += v
			fdsOK++
			peak.observeProcess(c.Reader, pid, v)
		}
		if v, ok := reader.ProcessThreads(pid); ok {
			threads += v
			threadsOK++
			curThreads[pid] = v
		}
	}

	// A per-process gauge is ready when at least one process contributed, or when
	// the tree is genuinely empty (no PIDs to read — a true zero). It is not ready
	// when PIDs were requested but none could be read (measurement failure).
	measured := func(ok bool) bool { return len(pids) == 0 || ok }

	rss := resident.Bytes()
	mem := Reading{Absolute: float64(rss), Unit: MetricUnitBytes, HasAbsolute: true, Ready: measured(present > 0)}
	totals := c.Reader.MemoryTotals(c.SystemFreshness)
	if totals.MemoryOK {
		mem.Percent = float64(rss) / float64(totals.MemoryTotal) * PercentScale
		mem.HasPercent = true
	}
	snap[MetricMemory] = mem

	// Per-service swap: total swapped-out memory of the process tree (bytes), and
	// — when a swap device exists — its share of total swap.
	sw := Reading{Absolute: float64(swap), Unit: MetricUnitBytes, HasAbsolute: true, Ready: measured(swapOK > 0)}
	if totals.SwapOK && totals.SwapTotal > 0 {
		sw.Percent = float64(swap) / float64(totals.SwapTotal) * PercentScale
		sw.HasPercent = true
	}
	snap[MetricSwap] = sw

	// process_count is the number of processes actually found alive this sample,
	// not the count of PIDs handed in (some may have exited since discovery).
	snap[MetricProcessCount] = Reading{Absolute: float64(present), HasAbsolute: true, Ready: measured(present > 0)}
	snap[MetricFds] = peak.reading(Reading{Absolute: float64(fds), HasAbsolute: true, Ready: measured(fdsOK > 0)})
	snap[MetricThreads] = Reading{Absolute: float64(threads), HasAbsolute: true, Ready: measured(threadsOK > 0)}

	// cpu_thread: the most a single core was used on this tree's behalf — the
	// busiest individual thread, normalized so 100% is one saturated core. Unlike
	// `cpu` (whole-machine), it catches one pegged thread that the machine-wide
	// percentage dilutes across every core; and unlike a per-process maximum, it does
	// not add a multithreaded process's threads together and report more than any one
	// core could deliver.
	cpuResult := c.sampleMaxCore(service, curTicks, curThreads, now, reader)
	snap[MetricCPUThread] = cpuResult.Reading
	snap[MetricCPU] = wholeMachineCPU(cpuResult, c.Reader.NumCPU())

	snap[MetricIORead], snap[MetricIOWrite], snap[MetricIO] = c.advanceServiceIO(service, curIO)

	return snap
}

// advanceServiceIO returns the I/O rates since the service's previous sample and
// makes cur the next baseline. The caller must hold c.mu.
func (c *Collector) advanceServiceIO(service string, cur procIOSample) (read, write, total Reading) {
	prev, ok := c.prevServiceIO[service]
	c.prevServiceIO[service] = cur
	return serviceIORates(prev, cur, ok)
}

// SampleServiceIO computes the io_read, io_write and io rates of a service's
// process tree for the web UI's graph, with the method of SampleService, so the
// graph and the rules read the same figure. Like SampleServiceCPU it must run on
// a collector dedicated to live web sampling.
func (c *Collector) SampleServiceIO(service string, observation *ProcessObservation) (read, write, total Reading) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := procIOSample{counters: make(map[int]ioCounters, len(observation.pids)), at: c.Now()}
	for _, pid := range observation.pids {
		if rd, wr, ok := observation.ProcessIO(pid); ok {
			cur.counters[pid] = ioCounters{read: rd, write: wr}
		}
	}
	return c.advanceServiceIO(service, cur)
}

// maxCoreSample is one cycle's CPU result for a service's process tree: the
// cpu_thread aggregate, the per-process single-core rates it was derived from, and
// per process the busiest-thread figure plus whether that figure is a measurement or
// the process-rate upper bound.
//
// Readiness lives in Reading.Ready — the maps are nil in exactly the same case, so a
// second flag would be one more thing that can disagree with itself.
type maxCoreSample struct {
	Reading   Reading
	ProcRates map[int]float64
	MaxCore   map[int]float64
	Exact     map[int]bool
}

// sampleMaxCore advances one service's per-process and per-thread CPU state and
// returns that cycle's result.
//
// It is the single implementation behind both cpu_thread paths — the stored metric in
// SampleService and the live view in SampleServiceCPU — so the number the Web UI
// shows and the number rules fire on cannot drift apart. It returns ProcRates because
// it must compute them anyway to apply the sampling floor; recomputing them in the
// caller would read prevServiceProcs after this call already advanced it, and compare
// a sample against itself.
//
// Both paths keep their state in prevServiceProcs, which is why the two must run on
// separate collectors. The caller must hold c.mu.
func (c *Collector) sampleMaxCore(service string, curTicks, threadCounts map[int]uint64, now time.Time, reader processMetricReader) maxCoreSample {
	hz := c.Reader.ClockTicks()
	prev := c.prevServiceProcs[service]
	cur := procCPUSample{ticks: curTicks, at: now}
	procRates, ready := perProcCPURates(prev, cur, hz)
	// Threads are read at this sample's instant for the processes busy enough to
	// warrant it, so the next cycle can turn them into a rate. On the first
	// observation there are no rates yet, so nothing qualifies.
	if ready {
		cur.threadTicks = readThreadTicks(reader, threadSampleTargets(procRates, threadCounts))
	}
	c.prevServiceProcs[service] = cur
	if !ready {
		return maxCoreSample{Reading: Reading{HasPercent: true}}
	}
	values, exact := maxCoreRates(prev, cur, hz, procRates)
	return maxCoreSample{
		Reading:   maxCoreReading(values),
		ProcRates: procRates,
		MaxCore:   values,
		Exact:     exact,
	}
}

// ServiceCPU is the live CPU view of a service's process tree for the web UI: the
// whole-machine rate (CPU, % of all cores), the busiest single thread against one
// core (CPUThread, 100% = one saturated core), the per-process single-core rate
// (PerProc, keyed by PID) and that same busiest-thread figure per process
// (PerProcMaxCore, with PerProcMaxCoreExact saying which entries are measurements
// rather than upper bounds). NumCPU is the logical CPU count, so the UI can
// label/normalize the bars.
type ServiceCPU struct {
	CPU                 Reading
	CPUThread           Reading
	PerProc             map[int]float64
	PerProcMaxCore      map[int]float64
	PerProcMaxCoreExact map[int]bool
	NumCPU              int
}

// SampleServiceCPU computes the live per-process and aggregate CPU rates for a
// service's process tree against the previous call for the same service. It is
// the web-only counterpart to SampleService's cpu/cpu_thread, adding the
// per-process breakdown the process table needs. It keeps its own prev state in
// prevServiceProcs, so it must run on a collector dedicated to live web
// sampling — never the engine's, or the two would corrupt each other's deltas.
func (c *Collector) SampleServiceCPU(service string, observation *ProcessObservation) ServiceCPU {
	pids, reader := observation.pids, observation
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.Now()
	ncpu := c.Reader.NumCPU()
	curTicks := make(map[int]uint64, len(pids))
	curThreads := make(map[int]uint64, len(pids))
	for _, pid := range pids {
		if v, ok := reader.ProcessCPU(pid); ok {
			curTicks[pid] = v
		}
		if v, ok := reader.ProcessThreads(pid); ok {
			curThreads[pid] = v
		}
	}

	out := ServiceCPU{NumCPU: ncpu, CPU: Reading{HasPercent: true}, CPUThread: Reading{HasPercent: true}}
	sample := c.sampleMaxCore(service, curTicks, curThreads, now, reader)
	if !sample.Reading.Ready {
		return out // first observation (or no time elapsed): no delta yet
	}
	out.PerProc = sample.ProcRates
	out.CPUThread = sample.Reading
	out.PerProcMaxCore, out.PerProcMaxCoreExact = sample.MaxCore, sample.Exact
	out.CPU = wholeMachineCPU(sample, ncpu)
	return out
}

// wholeMachineCPU is the service `cpu` metric: the sum of the per-process rates
// spread over the cores (each rate is already a percentage of one core, so
// Σ/ncpu is the percentage of all of them). Summing per-process deltas, rather
// than differencing the tree's tick total, keeps a child that exits between
// cycles from subtracting its lifetime CPU from the survivors (php-fpm, Apache
// and Postfix recycle busy children constantly), and a process that misses one
// sample from adding its lifetime back as a spike when it returns. SampleService
// and SampleServiceCPU share it, so rules and the Web UI see the same figure.
func wholeMachineCPU(sample maxCoreSample, ncpu int) Reading {
	if !sample.Reading.Ready || ncpu <= 0 {
		return Reading{HasPercent: true}
	}
	var sum float64
	for _, pct := range sample.ProcRates {
		sum += pct
	}
	return Reading{Percent: sum / float64(ncpu), HasPercent: true, Ready: true}
}

// serviceIORates returns the io_read, io_write and io bytes/second rates as the
// sum of per-process deltas over the PIDs present in both samples, for the same
// reason wholeMachineCPU sums per-process CPU. A counter that went backwards (a
// recycled PID) is skipped, as perProcCPURates does. ok is false on the first
// observation, which leaves the rates not ready.
//
// Unlike CPU ticks, the I/O counters of an exited child join those of the parent
// that waits for it, lifetime included. What the child had done by the previous
// sample was counted then, so it is taken off again when the survivors' delta
// covers it. A child reaped outside the tree gave its counters to nobody here: it
// can lower that one sample, never below zero.
func serviceIORates(prev, cur procIOSample, ok bool) (read, write, total Reading) {
	notReady := Reading{Unit: MetricUnitBytesPerSecond, HasAbsolute: true}
	wall := cur.at.Sub(prev.at).Seconds()
	if !ok || wall <= 0 {
		return notReady, notReady, notReady
	}
	var dRead, dWrite uint64
	for pid, c := range cur.counters {
		p, seen := prev.counters[pid]
		if !seen {
			continue
		}
		if c.read >= p.read {
			dRead += c.read - p.read
		}
		if c.write >= p.write {
			dWrite += c.write - p.write
		}
	}
	for _, pid := range exitedPIDs(prev, cur) {
		if p := prev.counters[pid]; dRead >= p.read && dWrite >= p.write {
			dRead -= p.read
			dWrite -= p.write
		}
	}
	rate := func(bytes uint64) Reading {
		return Reading{Absolute: float64(bytes) / wall, Unit: MetricUnitBytesPerSecond, HasAbsolute: true, Ready: true}
	}
	return rate(dRead), rate(dWrite), rate(dRead + dWrite)
}

// exitedPIDs lists the processes of prev that cur no longer has, in PID order so
// that equal samples give equal rates.
func exitedPIDs(prev, cur procIOSample) []int {
	var exited []int
	for pid := range prev.counters {
		if _, alive := cur.counters[pid]; !alive {
			exited = append(exited, pid)
		}
	}
	slices.Sort(exited)
	return exited
}

// SampleSystem computes the machine-scope metrics: total_memory (bytes and %),
// CPU rates (%), load1/5/15. The result is cached for SystemFreshness so
// concurrent workers share one computation per cycle.
func (c *Collector) SampleSystem() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.Now()
	if c.lastSystem != nil && now.Sub(c.lastSystemA) < c.SystemFreshness {
		return c.lastSystem
	}

	snap := Snapshot{}
	// The complete system snapshot is cached above; read memory fresh here so
	// the raw and derived caches cannot extend one another's age.
	totals := c.Reader.MemoryTotals(0)
	if totals.MemoryOK {
		r := Reading{Absolute: float64(totals.MemoryUsed), Unit: MetricUnitBytes, HasAbsolute: true, Ready: true,
			Percent:    float64(totals.MemoryUsed) / float64(totals.MemoryTotal) * PercentScale,
			HasPercent: true}
		r.Total, r.HasTotal = float64(totals.MemoryTotal), true
		snap[MetricTotalMemory] = r
	}

	if ticks, ok := c.Reader.SystemCPU(); ok {
		ticks.publish(snap, c.prevSystem)
		c.prevSystem = &ticks
	}

	if l1, l5, l15, ok := c.Reader.LoadAverages(); ok {
		ncpu := c.Reader.NumCPU()
		snap[MetricLoad1] = Reading{Absolute: l1, HasAbsolute: true, Total: float64(ncpu), HasTotal: ncpu > 0, Ready: true}
		snap[MetricLoad5] = Reading{Absolute: l5, HasAbsolute: true, Total: float64(ncpu), HasTotal: ncpu > 0, Ready: true}
		snap[MetricLoad15] = Reading{Absolute: l15, HasAbsolute: true, Total: float64(ncpu), HasTotal: ncpu > 0, Ready: true}
	}

	// Swap is optional: only memory totals that read it (SwapOK) contribute it,
	// and only when a swap device exists (total > 0). Percent is always computed so a
	// 0%-used swap still reports a value.
	if totals.SwapOK && totals.SwapTotal > 0 {
		snap[MetricTotalSwap] = Reading{
			Absolute:    float64(totals.SwapUsed),
			Unit:        MetricUnitBytes,
			HasAbsolute: true,
			Percent:     float64(totals.SwapUsed) / float64(totals.SwapTotal) * PercentScale,
			HasPercent:  true,
			Total:       float64(totals.SwapTotal),
			HasTotal:    true,
			Ready:       true,
		}
	}

	c.lastSystem = snap
	c.lastSystemA = now
	return snap
}

// MemoryTotals contains byte counts and availability from one memory sample.
type MemoryTotals struct {
	MemoryTotal uint64
	MemoryUsed  uint64
	MemoryOK    bool
	SwapTotal   uint64
	SwapUsed    uint64
	SwapOK      bool
}

// perProcCPURates returns each PID's CPU rate as a percentage of ONE CPU thread
// (Δticks / hz / Δwall * 100; 100% = a process pegging a full core, and a
// multi-threaded process may exceed it) between two per-process samples. Only
// PIDs present in both contribute (a process needs a baseline), and a lower
// current tick count (PID reuse / restart) is skipped. ready is false until a
// usable previous sample exists, so callers can mark their Reading not-ready.
func perProcCPURates(prev, cur procCPUSample, hz float64) (rates map[int]float64, ready bool) {
	if prev.ticks == nil || prev.at.IsZero() {
		return nil, false
	}
	wall := cur.at.Sub(prev.at).Seconds()
	if wall <= 0 || hz <= 0 {
		return nil, false
	}
	rates = make(map[int]float64, len(cur.ticks))
	for pid, curT := range cur.ticks {
		prevT, ok := prev.ticks[pid]
		if !ok || curT < prevT {
			continue
		}
		rates[pid] = float64(curT-prevT) / hz / wall * PercentScale
	}
	return rates, true
}

// maxCoreRates reports, per process, the highest CPU rate any one of its threads
// sustained against one core — the most a single core was used on that process's
// behalf — and whether each figure is a measurement or the process-rate upper bound.
//
// A process is measured when the same pid carries per-thread jiffies in both
// samples; otherwise its own rate stands in, which is exact for a single-threaded
// process and a true upper bound for the rest.
func maxCoreRates(prev, cur procCPUSample, hz float64, procRates map[int]float64) (map[int]float64, map[int]bool) {
	wall := cur.at.Sub(prev.at).Seconds()
	values := make(map[int]float64, len(procRates))
	exact := make(map[int]bool, len(procRates))
	for pid, procRate := range procRates {
		peak, ok := maxThreadRate(prev.threadTicks[pid], cur.threadTicks[pid], hz, wall)
		// A measured peak above the process's own rate cannot happen physically;
		// clamping keeps a mid-cycle thread churn from reporting more than the
		// process as a whole did.
		if ok && peak <= procRate {
			values[pid], exact[pid] = peak, true
			continue
		}
		// A zero bound is not an estimate: rates cannot be negative, so a process that
		// used no CPU had no thread use any. Reporting it as approximate would put a
		// "≤" on the common idle row and imply uncertainty that does not exist.
		values[pid], exact[pid] = procRate, procRate == 0
	}
	return values, exact
}

// maxThreadRate is the busiest thread's rate between two per-thread tick maps, or
// ok=false when either sample is missing. A thread absent from the previous sample,
// or whose counter went backwards (a tid recycled between cycles), is skipped the
// same way perProcCPURates skips a replaced pid.
func maxThreadRate(prev, cur map[int]uint64, hz, wall float64) (float64, bool) {
	if len(prev) == 0 || len(cur) == 0 || wall <= 0 || hz <= 0 {
		return 0, false
	}
	peak, found := 0.0, false
	for tid, curT := range cur {
		prevT, ok := prev[tid]
		if !ok || curT < prevT {
			continue
		}
		found = true
		if rate := float64(curT-prevT) / hz / wall * PercentScale; rate > peak {
			peak = rate
		}
	}
	return peak, found
}

// maxCoreReading is the service-level cpu_thread: the highest per-process figure in
// the tree. Callers handle the no-previous-sample case before reaching here, since
// that is also when there is nothing to read threads for.
func maxCoreReading(values map[int]float64) Reading {
	peak := 0.0
	for _, pct := range values {
		if pct > peak {
			peak = pct
		}
	}
	return Reading{Percent: peak, HasPercent: true, Ready: true}
}

// threadSampleTargets picks the pids whose threads to read this cycle: those at or
// above the floor. Processes with a single thread are skipped — their own rate is
// already exact.
//
// The condition is the current rate and nothing else, deliberately. Carrying the
// previous cycle's per-thread state forward as a reason to keep sampling would latch:
// each cycle repopulates that state, so one spike above the floor would pin a
// hundreds-of-threads process to a read per thread per cycle, forever — the cost the
// floor exists to bound. The price is that a single-cycle spike is bounded rather than
// measured, since a per-thread rate needs two consecutive samples. Alert rules use
// `for:` durations, so anything sustained enough to fire is sampled on both cycles.
func threadSampleTargets(procRates map[int]float64, threadCounts map[int]uint64) []int {
	var targets []int
	for pid, rate := range procRates {
		if threadCounts[pid] > 1 && rate >= CPUThreadSampleFloorPercent {
			targets = append(targets, pid)
		}
	}
	return targets
}

// threadCPUReader is the optional half of Reader that resolves cpu_thread to a
// measurement instead of an upper bound. It is optional for process observations, so a
// reader that cannot enumerate threads still produces a correct, if bounded,
// cpu_thread rather than failing.
type threadCPUReader interface {
	// ProcessThreadCPU returns accumulated CPU jiffies per thread, keyed by tid.
	// Callers gate it behind CPUThreadSampleFloorPercent: it costs one read per
	// thread.
	ProcessThreadCPU(pid int) (map[int]uint64, bool)
}

// readThreadTicks reads per-thread jiffies for the given pids, or nothing at all
// when the reader cannot enumerate threads.
func readThreadTicks(reader processMetricReader, pids []int) map[int]map[int]uint64 {
	threads, ok := reader.(threadCPUReader)
	if !ok || len(pids) == 0 {
		return nil
	}
	out := make(map[int]map[int]uint64, len(pids))
	for _, pid := range pids {
		if ticks, ok := threads.ProcessThreadCPU(pid); ok && len(ticks) > 0 {
			out[pid] = ticks
		}
	}
	return out
}

// CPUPercent derives a host-normalized CPU percentage from two cumulative
// process tick readings. A counter decrease cannot yield a valid rate; callers
// that aggregate a changing process set may clamp it before calling.
func CPUPercent(prevTicks, curTicks uint64, prevAt, curAt time.Time, hz float64, ncpu int) (float64, bool) {
	if curTicks < prevTicks {
		return 0, false
	}
	wall := curAt.Sub(prevAt).Seconds()
	if wall <= 0 || ncpu <= 0 || hz <= 0 {
		return 0, false
	}
	cpuSeconds := float64(curTicks-prevTicks) / hz
	return cpuSeconds / (wall * float64(ncpu)) * PercentScale, true
}

// BytesPerSecond derives a rate from two cumulative byte readings. A counter
// decrease cannot yield a valid rate; callers that aggregate changing sources
// may clamp it before calling.
func BytesPerSecond(prevBytes, curBytes uint64, prevAt, curAt time.Time) (float64, bool) {
	if curBytes < prevBytes {
		return 0, false
	}
	wall := curAt.Sub(prevAt).Seconds()
	if wall <= 0 {
		return 0, false
	}
	return float64(curBytes-prevBytes) / wall, true
}

// fdPeak tracks the process of a tree that is closest to its own soft
// RLIMIT_NOFILE. The limit is per process, so a tree sum compared against any
// one limit would be meaningless; the process about to hit EMFILE is the one
// that stops accepting connections, whatever the rest of the tree holds.
type fdPeak struct {
	pct float64
	ok  bool
}

// fdLimitReader is the capability used to calculate the fds percentage.
type fdLimitReader interface {
	ProcessFDLimit(pid int) (uint64, bool)
}

// observeProcess folds one process in; an unreadable/unlimited limit leaves
// the peak untouched.
func (p *fdPeak) observeProcess(r fdLimitReader, pid int, count uint64) {
	limit, ok := r.ProcessFDLimit(pid)
	if !ok || limit == 0 {
		return
	}
	// A process cannot open more descriptors than its soft limit allows, so a
	// count above the limit means the limit was lowered after the descriptors
	// were opened: a privilege-separated child that sandboxed itself (sshd's
	// pre-authentication sessions set RLIMIT_NOFILE to 1 while holding six).
	// Such a process is not about to fail accept(); reading it as 600% would
	// make every service with a sandboxed helper look exhausted.
	if count > limit {
		return
	}
	pct := float64(count) / float64(limit) * PercentScale
	if !p.ok || pct > p.pct {
		p.pct, p.ok = pct, true
	}
}

// reading adds the percentage form to the fds reading when a limit was seen.
// It deliberately publishes no Total: Absolute is the tree sum while Percent is
// per process, and a consumer deriving "free" from the pair would be misled.
func (p *fdPeak) reading(r Reading) Reading {
	if p.ok {
		r.Percent, r.HasPercent = p.pct, true
	}
	return r
}
