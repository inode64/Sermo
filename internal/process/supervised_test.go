package process

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func supervisedFixture() (SupervisedProcessSpec, supervisedSource, map[int]Identity) {
	spec := SupervisedProcessSpec{Cgroup: "/openrc.worker", Exe: "/usr/bin/worker", User: "worker", SupervisorExe: "/usr/bin/supervisor", SupervisorUser: "root", RespawnGrace: time.Second}
	ids := map[int]Identity{
		21: {PID: 21, Exe: spec.Exe, UID: 7, ExeOK: true, StartTicks: 10, StartTicksOK: true, Cgroup: "0::" + spec.Cgroup},
		22: {PID: 22, Exe: spec.SupervisorExe, UID: 0, ExeOK: true, StartTicks: 11, StartTicksOK: true, Cgroup: "0::" + spec.Cgroup},
	}
	source := supervisedSource{reader: fakeReader{ids: ids}, interval: time.Millisecond,
		resolve: func(name string) (uint32, bool) {
			if name == "worker" {
				return 7, true
			}
			return 0, name == "root"
		},
		readFile: func(string) ([]byte, error) {
			var pids []string
			for _, pid := range slices.Sorted(maps.Keys(ids)) {
				pids = append(pids, strconv.Itoa(pid))
			}
			return []byte(strings.Join(pids, "\n")), nil
		},
	}
	return spec, source, ids
}

func TestSupervisedProcessObservation(t *testing.T) {
	for _, tt := range []struct {
		name       string
		change     func(map[int]Identity)
		wantWorker bool
		wantErr    bool
	}{
		{name: "healthy", wantWorker: true},
		{name: "respawning", change: func(ids map[int]Identity) { delete(ids, 21) }},
		{name: "no supervisor", change: func(ids map[int]Identity) { delete(ids, 22) }, wantErr: true},
		{name: "two workers", change: func(ids map[int]Identity) { id := ids[21]; id.PID = 23; ids[23] = id }, wantErr: true},
		{name: "two supervisors", change: func(ids map[int]Identity) { id := ids[22]; id.PID = 23; ids[23] = id }, wantErr: true},
		{name: "foreign cgroup", change: func(ids map[int]Identity) { id := ids[21]; id.Cgroup = "0::/other"; ids[21] = id }, wantErr: true},
		{name: "missing cgroup", change: func(ids map[int]Identity) { id := ids[21]; id.Cgroup = ""; ids[21] = id }, wantErr: true},
		{name: "wrong UID", change: func(ids map[int]Identity) { id := ids[21]; id.UID = 8; ids[21] = id }},
		{name: "unrelated executable", change: func(ids map[int]Identity) { id := ids[21]; id.Exe = "/other"; ids[21] = id }},
		{name: "zombie", change: func(ids map[int]Identity) { id := ids[21]; id.State = ProcStateZombie; ids[21] = id }},
		{name: "unreadable exe", change: func(ids map[int]Identity) { id := ids[21]; id.ExeOK = false; ids[21] = id }, wantErr: true},
		{name: "unknown generation", change: func(ids map[int]Identity) { id := ids[21]; id.StartTicksOK = false; ids[21] = id }, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec, source, ids := supervisedFixture()
			if tt.change != nil {
				tt.change(ids)
			}
			result, err := source.observe(t.Context(), spec, 7, 0)
			if (result.worker != 0) != tt.wantWorker || (err != nil) != tt.wantErr {
				t.Fatalf("got %+v, %v", result, err)
			}
		})
	}
}

func TestSupervisedProcessRespawn(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(strconv.FormatBool(changed), func(t *testing.T) {
			spec, source, ids := supervisedFixture()
			worker := ids[21]
			delete(ids, 21)
			read, calls := source.readFile, 0
			source.readFile = func(path string) ([]byte, error) {
				calls++
				if calls == 3 {
					ids[21] = worker
					if changed {
						id := ids[22]
						id.StartTicks++
						ids[22] = id
					}
				}
				return read(path)
			}
			sample, err := source.wait(t.Context(), spec)
			if changed {
				if err == nil {
					t.Fatal("accepted a replacement supervisor")
				}
				return
			}
			if err != nil || sample.WorkerPID != 21 || sample.SupervisorPID != 22 || sample.Waited <= 0 {
				t.Fatalf("got %+v, %v", sample, err)
			}
		})
	}
}

// A worker being torn down has no executable link any more. The supervisor is
// about to replace it, so the wait goes on instead of refusing its identity.
func TestSupervisedProcessWaitsOutAnEndingWorker(t *testing.T) {
	for name, end := range map[string]func(*Identity){
		"exiting": func(id *Identity) { id.Exiting = true },
		"zombie":  func(id *Identity) { id.State = ProcStateZombie },
	} {
		t.Run(name, func(t *testing.T) {
			spec, source, ids := supervisedFixture()
			next, ending := ids[21], ids[21]
			next.PID, next.StartTicks = 23, 50
			ending.Exe, ending.ExeOK = "", false
			end(&ending)
			ids[21] = ending
			read, calls := source.readFile, 0
			source.readFile = func(path string) ([]byte, error) {
				calls++
				if calls == 3 {
					delete(ids, 21)
					ids[next.PID] = next
				}
				return read(path)
			}
			sample, err := source.wait(t.Context(), spec)
			if err != nil || sample.WorkerPID != next.PID {
				t.Fatalf("got %+v, %v; want the respawned worker %d", sample, err, next.PID)
			}
		})
	}
}

func TestSupervisedProcessTimeoutAndCancellation(t *testing.T) {
	spec, source, ids := supervisedFixture()
	delete(ids, 21)
	spec.RespawnGrace = 5 * time.Millisecond
	if _, err := source.wait(t.Context(), spec); !errors.Is(err, ErrSupervisedNotReady) {
		t.Fatalf("missing worker: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := source.wait(ctx, spec); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	source.resolve = func(string) (uint32, bool) { return 0, false }
	if _, err := source.wait(t.Context(), spec); err == nil {
		t.Fatal("accepted unresolved user")
	}
}

func TestSupervisedProcessMembershipBounds(t *testing.T) {
	for _, contents := range []string{"abc", "0", "1", "21\n21", strings.Repeat("21\n", 65)} {
		_, source, _ := supervisedFixture()
		source.readFile = func(string) ([]byte, error) { return []byte(contents), nil }
		if _, err := source.members("/test"); err == nil {
			t.Fatalf("accepted %q", contents)
		}
	}
	_, source, _ := supervisedFixture()
	for _, path := range []string{"/", "relative", "/a/../b"} {
		if _, err := source.members(path); err == nil {
			t.Fatalf("accepted group %q", path)
		}
	}
	source.readFile = func(string) ([]byte, error) { return nil, errors.New("denied") }
	if _, err := source.members("/test"); err == nil {
		t.Fatal("ignored read failure")
	}
}

type unstableSupervisedReader struct {
	fakeReader
	calls, stableReads int
}

func (r *unstableSupervisedReader) Identity(pid int) (Identity, bool) {
	r.calls++
	id, ok := r.fakeReader.Identity(pid)
	if r.calls > r.stableReads && (r.calls-r.stableReads)%2 == 0 {
		id.StartTicks++
	}
	return id, ok
}

func TestSupervisedProcessRejectsReusedPID(t *testing.T) {
	spec, source, ids := supervisedFixture()
	source.reader = &unstableSupervisedReader{ids: ids}
	if _, err := source.observe(t.Context(), spec, 7, 0); !errors.Is(err, errSupervisedUnstable) {
		t.Fatalf("reused PID: %v", err)
	}
}

func TestSupervisedProcessUnstableGraceIsNotAbsence(t *testing.T) {
	for _, initiallyAbsent := range []bool{false, true} {
		t.Run(strconv.FormatBool(initiallyAbsent), func(t *testing.T) {
			// A scheduling delay must not consume the grace period between
			// the initial absence and the first unstable observation.
			synctest.Test(t, func(t *testing.T) {
				spec, source, ids := supervisedFixture()
				spec.RespawnGrace = 25 * time.Millisecond
				unstable := &unstableSupervisedReader{ids: ids}
				if initiallyAbsent {
					delete(ids, 21)
					unstable.stableReads = 2
				}
				source.reader = unstable
				_, err := source.wait(t.Context(), spec)
				if !errors.Is(err, errSupervisedUnstable) || errors.Is(err, ErrSupervisedNotReady) {
					t.Fatalf("unstable identities classified as a failed worker: %v", err)
				}
			})
		})
	}
}

func TestSupervisedProcessRetriesChangingMembership(t *testing.T) {
	spec, source, _ := supervisedFixture()
	read := source.readFile
	calls := 0
	source.readFile = func(path string) ([]byte, error) {
		calls++
		if calls == 2 {
			return []byte("22"), nil
		}
		return read(path)
	}
	sample, err := source.wait(t.Context(), spec)
	if err != nil || sample.WorkerPID != 21 || calls < 4 {
		t.Fatalf("got %+v, %v; reads=%d", sample, err, calls)
	}
}

// cgroup.procs may list a PID twice while processes move or PIDs are recycled,
// so a repeated entry asks for another observation instead of failing.
func TestSupervisedProcessRetriesRepeatedMember(t *testing.T) {
	spec, source, _ := supervisedFixture()
	read := source.readFile
	calls := 0
	source.readFile = func(path string) ([]byte, error) {
		data, err := read(path)
		if calls++; calls == 1 {
			data = append(data, "\n21\n"...)
		}
		return data, err
	}
	sample, err := source.wait(t.Context(), spec)
	if err != nil || sample.WorkerPID != 21 {
		t.Fatalf("got %+v, %v; reads=%d", sample, err, calls)
	}
}

func TestSupervisedProcessReadErrorIsNotAbsence(t *testing.T) {
	spec, source, ids := supervisedFixture()
	source.reader = partialIdentityReader{ids: ids, deniedPID: 21}
	if _, err := source.wait(t.Context(), spec); err == nil || errors.Is(err, ErrSupervisedNotReady) {
		t.Fatalf("read error treated as absent worker: %v", err)
	}
}

func TestReplacedSupervisorRequiresLiveWorkerAndVerifiedExecutable(t *testing.T) {
	spec, source, ids := supervisedFixture()
	id := ids[22]
	id.Exe, id.ExeOK, id.ExePrev = "", false, spec.SupervisorExe
	ids[22] = id
	if _, err := source.wait(t.Context(), spec); err == nil || errors.Is(err, ErrSupervisedNotReady) {
		t.Fatalf("unverified deleted file classified as absent or ready: %v", err)
	}
	id.ExeFile.Inode = 42
	ids[22] = id
	sample, err := source.wait(t.Context(), spec)
	if err != nil || sample.ReplacedSupervisor != spec.SupervisorExe || sample.WorkerPID != 21 {
		t.Fatalf("live pair: %+v, %v", sample, err)
	}
	worker := ids[21]
	worker.Exe, worker.ExeOK, worker.ExePrev = "", false, spec.Exe
	worker.ExeFile.Inode = 17
	ids[21] = worker
	sample, err = source.wait(t.Context(), spec)
	if err != nil || sample.ReplacedSupervisor != spec.SupervisorExe || sample.ReplacedWorker != spec.Exe {
		t.Fatalf("both executables replaced: %+v, %v", sample, err)
	}
	delete(ids, 21)
	spec.RespawnGrace = 10 * time.Millisecond
	if _, err := source.wait(t.Context(), spec); !errors.Is(err, ErrSupervisedNotReady) {
		t.Fatalf("absent worker under replaced supervisor: %v", err)
	}
}
