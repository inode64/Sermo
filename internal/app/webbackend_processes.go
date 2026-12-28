package app

import (
	"sermo/internal/metrics"
	"sermo/internal/process"
	"sermo/internal/web"
)

func processToWeb(p process.Process) web.Process {
	return web.Process{
		PID:         p.PID,
		PPID:        p.PPID,
		User:        p.User,
		Exe:         p.Exe,
		ExeResolved: p.ExeOK,
		Role:        p.Role,
		Stray:       p.Stray,
		Source:      p.Source,
		Cmdline:     p.Cmdline,
		ExePrevious: p.ExePrev,
	}
}

// procMetricReader is the subset of metrics.OSReader the process table needs;
// injectable so aggregation is testable without real /proc.
type procMetricReader interface {
	ProcessRSS(pid int) (uint64, bool)
	ProcessIO(pid int) (read, write uint64, ok bool)
	ProcessFDs(pid int) (uint64, bool)
	ProcessThreads(pid int) (uint64, bool)
}

// processUsage is one process's readings; one that failed stays zero.
type processUsage struct {
	rss, shared     uint64
	ioRead, ioWrite uint64
	fds, threads    uint64
}

func readProcessUsage(r procMetricReader, pid int) processUsage {
	var u processUsage
	u.rss, u.shared, _ = metrics.ProcessMemoryOf(r, pid)
	u.ioRead, u.ioWrite, _ = r.ProcessIO(pid)
	u.fds, _ = r.ProcessFDs(pid)
	u.threads, _ = r.ProcessThreads(pid)
	return u
}

// usageTotals adds up a service's processes, counting the memory they share
// once, as the memory metric of the service's rules does.
type usageTotals struct {
	web.ProcessTotals
	resident metrics.ResidentMemory
}

func (t *usageTotals) add(u processUsage) {
	t.Count++
	t.resident.Add(u.rss, u.shared)
	t.RSS = uintToInt64(t.resident.Bytes())
	t.IORead += uintToInt64(u.ioRead)
	t.IOWrite += uintToInt64(u.ioWrite)
	t.FDs += uintToInt64(u.fds)
	t.Threads += uintToInt64(u.threads)
}

// aggregateProcesses builds the per-process rows and the service total. Because
// procs is the whole discovered tree (matched processes plus their children),
// the total reflects the service's workers and helpers, not just its main
// process. Kept children get a row but stay out of the total, which has to agree
// with the metrics the service's rules read. The total is nil when there are no
// processes.
func aggregateProcesses(procs []process.Process, r procMetricReader) ([]web.Process, *web.ProcessTotals) {
	if len(procs) == 0 {
		return nil, nil
	}
	out := make([]web.Process, 0, len(procs))
	var totals usageTotals
	for i := range procs {
		wp := processToWeb(procs[i])
		usage := readProcessUsage(r, procs[i].PID)
		wp.RSS = uintToInt64(usage.rss)
		wp.IORead, wp.IOWrite = uintToInt64(usage.ioRead), uintToInt64(usage.ioWrite)
		wp.FDs, wp.Threads = uintToInt64(usage.fds), uintToInt64(usage.threads)
		if !procs[i].Kept {
			totals.add(usage)
		}
		out = append(out, wp)
	}
	return out, &totals.ProcessTotals
}

// currentLive returns the live CPU sample of a service the daemon still samples.
func (b *WebBackend) currentLive(name string, e *webEntry) (ServiceLive, bool) {
	sample, ok := b.live.Get(name)
	return sample, ok && b.webNow().Sub(sample.At) <= runtimePublishMaxAge(e.interval)
}

// attachLiveCPU folds the per-cycle live CPU sample into a service's detail.
func attachLiveCPU(d *web.Detail, sample ServiceLive) {
	if sample.PerProcCPU != nil {
		for i := range d.Processes {
			pid := d.Processes[i].PID
			pct, ok := sample.PerProcCPU[pid]
			if !ok {
				continue
			}
			d.Processes[i].CPU = pct
			d.Processes[i].HasCPU = true
			// MaxCore rides on the same sample: without a per-thread measurement it
			// is the process rate itself, flagged inexact so the UI shows it as a
			// bound rather than a reading.
			if maxCore, ok := sample.PerProcMaxCore[pid]; ok {
				d.Processes[i].MaxCore = maxCore
				d.Processes[i].MaxCoreExact = sample.PerProcMaxCoreExact[pid]
			}
		}
	}
	// A live sample can outlast the process tree (or describe a processless
	// service). aggregateProcesses deliberately leaves its totals nil then.
	if d.ProcessTotals != nil {
		attachLiveTotals(d.ProcessTotals, sample)
	}
}

func attachLiveTotals(totals *web.ProcessTotals, sample ServiceLive) {
	totals.NumCPU = sample.NumCPU
	if sample.CPUReady {
		totals.CPU = sample.CPU
		totals.CPUThread = sample.CPUThread
		totals.HasCPU = true
	}
}
