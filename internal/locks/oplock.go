package locks

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sermo/internal/hostfs"
	"time"

	"golang.org/x/sys/unix"
)

// maxAcquireAttempts bounds the reclaim/retry loop so a heavily contended lock
// fails fast as held rather than spinning.
const maxAcquireAttempts = 5

// Owner and explicit release retry the directory exclusion briefly. Every
// release and reclaim in the directory — of any service, and each goroutine in
// sermod with its own open file description — holds it for one read and unlink,
// so a single non-blocking attempt could strand a finished operation's lock
// until its TTL and block that service with "operation in progress". The total
// wait stays well under a second; exhausting it still never removes without
// exclusion.
const (
	releaseExclusionAttempts   = 12
	releaseExclusionBackoff    = 2 * time.Millisecond
	releaseExclusionMaxBackoff = 100 * time.Millisecond
)

// HeldError is returned by Acquire when an active operation lock already exists.
// The operation engine maps it to a blocked result (exit code 75).
type HeldError struct {
	Service string
	Lock    Lock
}

func (*HeldError) Error() string { return "operation in progress" }

// Handle is an operation or named lock this process acquired. Its release is
// owner-checked: the file is removed only while it still carries this owner's
// identity; a lock reclaimed by someone else is left untouched.
type Handle struct {
	path            string
	ownerPID        int
	ownerStartTicks uint64
	acquisitionID   string
	released        bool
}

// Release removes the lock, but only if it is still this owner's lock. Safe on
// a nil handle, so callers can defer it unconditionally.
func (h *Handle) Release() error {
	if h == nil {
		return nil
	}
	if h.released {
		return nil
	}
	unlock, err := lockReleaseDir(h.path)
	if err != nil {
		if isMissingLock(err) {
			h.released = true
			return nil
		}
		return err
	}
	defer unlock()
	current, err := readLockFile(h.path)
	if err != nil {
		if isMissingLock(err) {
			h.released = true
			return nil
		}
		return err
	}
	if current.OwnerPID == h.ownerPID && current.OwnerStartTicks == h.ownerStartTicks && current.AcquisitionID == h.acquisitionID {
		if err := os.Remove(h.path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("release lock %s: %w", h.path, err)
		}
	}
	h.released = true
	return nil
}

// OperationLocker acquires the internal operation lock that serializes
// start/stop/restart/reload/resume for one service. It lives under
// <engine.runtime>/ops, separate from named runtime locks.
type OperationLocker struct {
	Dir  string
	Proc ProcessProber
	Now  func() time.Time
	// Self reports the current process identity written into the lock.
	Self func() (pid int, startTicks uint64)
	// OnReclaim is called for each stale lock an acquisition reclaimed, with
	// the reason (expired, dead owner, pid reuse), once that acquisition holds
	// the lock or has given up, so callers can audit it without leaving the
	// path free meanwhile.
	OnReclaim func(service, reason string)
}

// NewOperationLocker returns a locker over dir (<engine.runtime>/ops) using the
// real host for process probing, the wall clock and this process's identity.
func NewOperationLocker(dir string) OperationLocker {
	return OperationLocker{Dir: dir, Proc: OSProcessProber{}, Now: time.Now}
}

// Acquire atomically creates the operation lock for service with the given TTL.
// If an active lock already exists it returns *HeldError and never waits. A
// stale lock (expired TTL or dead/reused owner) is reclaimed and acquisition
// proceeds.
func (l OperationLocker) Acquire(service string, ttl time.Duration) (*Handle, error) {
	if err := validateIdentifier(lockIdentifierService, service, false); err != nil {
		return nil, err
	}

	proc, now := procNowDefaults(l.Proc, l.Now)

	if err := os.MkdirAll(l.Dir, lockDirMode); err != nil {
		return nil, fmt.Errorf("create ops dir %s: %w", l.Dir, err)
	}

	path, err := lockPath(l.Dir, service+lockSuffix)
	if err != nil {
		return nil, err
	}
	pid, ticks, err := selfOr(l.Self)
	if err != nil {
		return nil, err
	}

	var onReclaim func(string)
	if l.OnReclaim != nil {
		onReclaim = func(reason string) { l.OnReclaim(service, reason) }
	}
	ol, err := acquireExclusive(path, lockFile{
		Service: service, OwnerPID: pid, OwnerStartTicks: ticks,
	}, ttl, proc, now, onReclaim)
	if err != nil {
		return nil, err
	}
	return &ol, nil
}

// acquireExclusive is the bounded create/reclaim loop shared by the operation
// and named lockers. On success it returns the owned lock. It stamps a fresh
// payload on each attempt, deriving the
// expiry from the exact creation timestamp. OnReclaim, when non-nil, is invoked
// with the stale reason of every lock this call reclaimed, once acquisition has
// settled: a reclaim is reported (and may be audited, which can take a while)
// only after this call holds the lock or has given up, never while the path
// stands free for another acquirer. After a failed reclaim the lock is re-read:
// if it turned active it is reported as held, otherwise the loop retries.
// Bounding the loop at maxAcquireAttempts keeps a pathologically contended lock
// from spinning without limit.
func acquireExclusive(path string, payload lockFile, ttl time.Duration, proc ProcessProber, now func() time.Time, onReclaim func(string)) (Handle, error) {
	payload.AcquisitionID = rand.Text()
	var reclaimed []string
	defer func() {
		if onReclaim != nil {
			for _, reason := range reclaimed {
				onReclaim(reason)
			}
		}
	}()
	for range maxAcquireAttempts {
		payload.CreatedAt = now()
		payload.ExpiresAt = payload.CreatedAt.Add(ttl)
		err := writeLockFileExclusive(path, payload)
		if err == nil {
			return Handle{path: path, ownerPID: payload.OwnerPID, ownerStartTicks: payload.OwnerStartTicks, acquisitionID: payload.AcquisitionID}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return Handle{}, fmt.Errorf(lockAcquireErrorFormat, path, err)
		}

		existing, rerr := readLockFile(path)
		if rerr != nil {
			// A lock that disappeared is retried. A malformed published payload
			// is a diagnostic error, not a holder or a publication in progress.
			if isMissingLock(rerr) {
				continue
			}
			return Handle{}, fmt.Errorf(lockAcquireErrorFormat, path, rerr)
		}

		state, staleReason := classify(existing, now(), proc)
		if state == StateActive {
			return Handle{}, &HeldError{Service: payload.Service, Lock: toLock(existing, path, state, staleReason)}
		}

		if reclaimStale(path, existing, proc, now) {
			reclaimed = append(reclaimed, staleReason)
			continue // reclaimed; retry the exclusive create
		}
		// Could not reclaim: it changed under us. Re-classify; if it went active,
		// it is held, otherwise loop and try again.
		if cur, err := readLockFile(path); err == nil {
			if st, rs := classify(cur, now(), proc); st == StateActive {
				return Handle{}, &HeldError{Service: payload.Service, Lock: toLock(cur, path, st, rs)}
			}
		}
	}

	return Handle{}, &HeldError{Service: payload.Service, Lock: Lock{Service: payload.Service, Name: payload.Name, Path: path, State: StateActive}}
}

// reclaimStale re-reads a lock, confirms it is still the same stale lock, and
// unlinks it. It returns false if the lock changed or turned active between the
// classify and the unlink. Shared by the
// operation and named lockers.
//
// The re-read → classify → unlink runs under an advisory lock on the containing
// directory so two contenders can never both reclaim the same stale lock. Without
// it, the unlink was unconditional: process A could classify a stale lock, then —
// after B reclaimed it and created a fresh lock at the same path — delete B's live
// lock, leaving both A and B believing they held it (mutual exclusion violated).
// The no-replace publication outside this section stays safe: a remove only
// happens under this same exclusion, including explicit and owner releases.
func reclaimStale(path string, expected lockFile, proc ProcessProber, now func() time.Time) bool {
	unlock, err := lockReclaimDir(path)
	if err != nil {
		return false
	}
	defer unlock()
	return removeStale(path, expected, proc, now)
}

// removeStale is the part of reclaimStale that runs under the directory
// exclusion, which the caller holds.
func removeStale(path string, expected lockFile, proc ProcessProber, now func() time.Time) bool {
	current, err := readLockFile(path)
	if err != nil {
		return isMissingLock(err)
	}
	if current.OwnerPID != expected.OwnerPID ||
		current.OwnerStartTicks != expected.OwnerStartTicks ||
		!current.ExpiresAt.Equal(expected.ExpiresAt) || current.AcquisitionID != expected.AcquisitionID {
		return false
	}
	if state, _ := classify(current, now(), proc); state == StateActive {
		return false
	}
	if err := os.Remove(path); err != nil {
		return isMissingLock(err)
	}
	return true
}

// lockReclaimDir attempts an exclusive advisory lock without waiting on the
// directory holding path. flock is per-open-file-description and works
// across processes; the lock directory lives on tmpfs. A failure to acquire
// this exclusion must prevent reclamation.
func lockReclaimDir(path string) (func(), error) {
	dir := filepath.Dir(path)
	d, err := hostfs.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open lock directory %s: %w", dir, err)
	}
	if err := unix.Flock(int(d.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = d.Close()
		return nil, fmt.Errorf("lock directory %s: %w", dir, err)
	}
	return func() {
		_ = unix.Flock(int(d.Fd()), unix.LOCK_UN)
		_ = d.Close()
	}, nil
}

// lockReleaseDir is lockReclaimDir with a bounded retry while another holder
// has the directory exclusion. Any other failure returns immediately.
func lockReleaseDir(path string) (func(), error) {
	backoff := releaseExclusionBackoff
	for attempt := 1; ; attempt++ {
		unlock, err := lockReclaimDir(path)
		if err == nil || !errors.Is(err, unix.EWOULDBLOCK) || attempt >= releaseExclusionAttempts {
			return unlock, err
		}
		<-time.After(backoff)
		backoff = min(backoff+backoff, releaseExclusionMaxBackoff)
	}
}

// writeLockFileExclusive stages a complete, synced payload in an exclusively
// created temporary file, then publishes it with a no-replace hard link. A crash
// before publication leaves only an ignored temporary file, never a partial
// lock. An existing destination yields os.ErrExist.
func writeLockFileExclusive(path string, lf lockFile) error {
	data, err := json.Marshal(lf)
	if err != nil {
		return fmt.Errorf("marshal lock %s: %w", path, err)
	}
	temporary := path + "." + rand.Text() + ".tmp"
	f, err := hostfs.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, lockFileMode)
	if err != nil {
		return fmt.Errorf("create lock staging file %s: %w", temporary, err)
	}
	defer func() { _ = os.Remove(temporary) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write lock %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync lock %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close lock %s: %w", path, err)
	}
	if err := os.Link(temporary, path); err != nil {
		return fmt.Errorf("publish lock %s: %w", path, err)
	}
	syncDir(filepath.Dir(path))
	return nil
}

// syncDir best-effort fsyncs a directory so a newly created lock is durable.
func syncDir(dir string) {
	d, err := hostfs.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func selfIdentity() (int, uint64, error) {
	pid := os.Getpid()
	ticks, ok := OSProcessProber{}.StartTicks(pid)
	if !ok || ticks == 0 {
		return 0, 0, fmt.Errorf("cannot verify lock owner pid %d start time", pid)
	}
	return pid, ticks, nil
}
