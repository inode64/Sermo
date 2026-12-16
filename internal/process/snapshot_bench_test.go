package process

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Keep the changing kernel table and filesystem latency out of the cost of
// decoding and indexing a full refresh.
type procFixture struct {
	pids         []int
	status, stat [][]byte
}

func (f *procFixture) PIDs() ([]int, error) { return f.pids, nil }

func (f *procFixture) Identity(pid int) (Identity, bool) {
	ppid, uid, gid, state, ok := parseStatus(f.status[pid])
	tty, stat, valid := parseTerminalIdentity(f.stat[pid])
	return Identity{PID: pid, PPID: ppid, UID: uid, GID: gid, State: state,
		TTY: tty, TTYOK: valid, StartTicks: stat.ticks, StartTicksOK: valid, Exiting: stat.exiting}, ok && valid
}

func BenchmarkProcessRefresh(b *testing.B) {
	const count = 8192
	f := &procFixture{stat: make([][]byte, count+1), status: make([][]byte, count+1)}
	tail := strings.Repeat("VmSize:\t   123456 kB\n", 64)
	for pid := 1; pid <= count; pid++ {
		f.pids = append(f.pids, pid)
		f.status[pid] = fmt.Appendf(nil, "Name:\tworker\nState:\tS (sleeping)\nTgid:\t%d\nPid:\t%d\nPPid:\t%d\nUid:\t42 42 42 42\nGid:\t12 12 12 12\n%s", pid, pid, pid/8, tail)
		f.stat[pid] = fmt.Appendf(nil, "%d (worker) S %d 1 1 0 -1 4194560 1234 0 0 0 9 2 0 0 20 0 1 0 128375 9876543 1234%s\n", pid, pid/8, strings.Repeat(" 0", 28))
	}
	reader := NewCachingReader(f, 0)
	for b.Loop() {
		if len(reader.Snapshot()) != count {
			b.Fatal("incomplete snapshot")
		}
	}
	b.ReportMetric(count, "procs")
}

func BenchmarkDiscoverWorkers(b *testing.B) {
	const count = 4096
	const worker = "/srv/worker"
	ids := make(map[int]Identity, count)
	pids := make([]int, count)
	for i := range pids {
		pid := i + 1
		pids[i] = pid
		ids[pid] = Identity{PID: pid, PPID: i/64 + 1, Exe: worker, ExeOK: true}
	}
	ids[1] = Identity{PID: 1}
	reader := NewCachingReader(fakeReader{ids: ids}, time.Hour)
	reader.Snapshot()
	selectors := []Selector{{Name: "worker", Type: SelectorCommandMatch, Exe: worker, exePath: worker}}
	for _, tc := range []struct {
		name      string
		seeds     []int
		selectors []Selector
	}{
		{"main", pids[:1], nil},
		{"mainWithSelector", pids[:1], selectors},
		{"cgroupWithSelector", pids, selectors},
	} {
		b.Run(tc.name, func(b *testing.B) {
			d := Discoverer{Reader: reader, BackendPIDs: func() []int { return tc.seeds }}
			for b.Loop() {
				procs, _ := d.Discover(tc.selectors)
				if len(procs) != count {
					b.Fatal("incomplete tree")
				}
			}
			b.ReportMetric(count, "procs")
		})
	}
}
