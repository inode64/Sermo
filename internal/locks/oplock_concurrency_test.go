package locks

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// TestReclaimStaleConcurrentSingleHolder guards the mutual-exclusion invariant
// under contention on a stale lock: many contenders reclaiming the same stale
// lock at once must yield exactly one holder. Before reclaimStale serialized its
// remove, an unconditional os.Remove could delete a peer's freshly created lock,
// letting two contenders both acquire. The reclaim is rare/slow so the flock
// serialization is cheap; this test pins the invariant.
func TestReclaimStaleConcurrentSingleHolder(t *testing.T) {
	dir := t.TempDir()
	// A stale lock left by a dead owner (9999 not alive).
	writeLock(t, dir, "mysql.lock", lockFile{
		Service: "mysql", OwnerPID: 9999, OwnerStartTicks: 1, ExpiresAt: fixedNow.Add(time.Hour),
	})

	const contenders = 8
	alive := map[int]bool{}
	for i := range contenders {
		alive[6000+i] = true // every contender is a live, distinct "process"
	}
	proc := fakeProc{alive: alive}

	var wg sync.WaitGroup
	var mu sync.Mutex
	successes, held := 0, 0
	for i := range contenders {
		pid := 6000 + i
		l := OperationLocker{
			Dir:  dir,
			Proc: proc,
			Now:  func() time.Time { return fixedNow },
			Self: func() (int, uint64) { return pid, uint64(pid) },
		}
		wg.Go(func() {
			h, err := l.Acquire("mysql", time.Hour)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && h != nil:
				successes++
			case isHeld(err):
				held++
			default:
				t.Errorf("unexpected Acquire result: handle=%v err=%v", h, err)
			}
		})
	}
	wg.Wait()

	if successes != 1 {
		t.Fatalf("successes = %d, want exactly 1 holder under contention", successes)
	}
	if held != contenders-1 {
		t.Fatalf("held = %d, want %d (all non-winners blocked)", held, contenders-1)
	}
}

func isHeld(err error) bool {
	_, ok := errors.AsType[*HeldError](err)
	return ok
}

func TestReclaimStaleRequiresDirectoryLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "mysql.lock")
	if reclaimStale(path, lockFile{}, fakeProc{}, func() time.Time { return fixedNow }) {
		t.Fatal("reported reclamation despite failing to open the lock directory")
	}
}

func TestAcquireDoesNotWaitForReclamation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mysql.lock")
	writeLock(t, dir, "mysql.lock", lockFile{Service: "mysql", ExpiresAt: fixedNow.Add(-time.Hour)})
	unlock, err := lockReclaimDir(path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	locker := namedLocker(dir, fakeProc{})
	done := make(chan error, 1)
	go func() {
		_, acquireErr := locker.Pin("mysql", "", "", time.Hour)
		done <- acquireErr
	}()
	select {
	case err := <-done:
		if !isHeld(err) {
			t.Fatalf("Acquire = %v, want held lock", err)
		}
	// A blocking flock would wait until the deferred unlock, so the bound only
	// has to outlast five fsynced attempts on a loaded runner.
	case <-time.After(10 * time.Second):
		t.Fatal("acquisition waited for the directory lock")
	}
	lf, err := readLockFile(path)
	if err != nil || !lf.ExpiresAt.Equal(fixedNow.Add(-time.Hour)) {
		t.Fatalf("contended reclamation changed the lock: %+v, %v", lf, err)
	}
}

func TestReleasePreservesNewAcquisitionBySameProcess(t *testing.T) {
	locker := namedLocker(t.TempDir(), fakeProc{})
	old, err := locker.Hold("mysql", "backup", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := locker.Release("mysql", "backup"); err != nil {
		t.Fatal(err)
	}
	current, err := locker.Hold("mysql", "backup", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = current.Release() }()
	if err := old.Release(); err != nil {
		t.Fatal(err)
	}
	lf, err := readLockFile(current.path)
	if err != nil || lf.AcquisitionID != current.acquisitionID {
		t.Fatalf("old handle removed the new acquisition: %+v, %v", lf, err)
	}
}

// The directory exclusion is shared by every service, so every release waits out
// a holder that is about to finish and never unlink without it.
func TestReleasesRequireDirectoryExclusion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release func(NamedLocker, *Handle) error
	}{
		{name: "owner", release: func(_ NamedLocker, h *Handle) error { return h.Release() }},
		{name: "explicit", release: func(l NamedLocker, _ *Handle) error { return l.Release("mysql", "backup") }},
		{name: "expired", release: func(l NamedLocker, _ *Handle) error {
			l.Now = func() time.Time { return fixedNow.Add(2 * time.Hour) }
			_, err := l.ReleaseInactive("mysql", "backup")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				locker := namedLocker(t.TempDir(), fakeProc{})
				h, err := locker.Hold("mysql", "backup", "", time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				unlock, err := lockReclaimDir(h.path)
				if err != nil {
					t.Fatal(err)
				}
				if err := tc.release(locker, h); err == nil {
					t.Fatal("release bypassed directory exclusion")
				}
				if _, err := readLockFile(h.path); err != nil {
					t.Fatalf("blocked release removed the lock: %v", err)
				}

				released := make(chan error, 1)
				go func() { released <- tc.release(locker, h) }()
				synctest.Wait()
				unlock()
				if err := <-released; err != nil {
					t.Fatalf("release did not wait for a brief exclusion: %v", err)
				}
				if _, err := readLockFile(h.path); !isMissingLock(err) {
					t.Fatalf("released lock is still present: %v", err)
				}
			})
		})
	}
}
