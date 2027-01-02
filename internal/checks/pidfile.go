package checks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"sermo/internal/hostfs"
	"sermo/internal/process"
)

// pidfileCheck passes when the pidfile exists and references a running process.
// It is meant to be gated with `requires: [service]` so a stopped service (whose
// pidfile is legitimately absent) is skipped, and a *missing or stale* pidfile is
// an error only while the service is active — which means the daemon died or lost
// its pidfile without the service manager noticing. The `alive` probe is
// injectable for tests; it defaults to a /proc-or-signal liveness check.
//
// Liveness alone cannot tell the daemon from an unrelated process that
// recycled its PID after it died, which is exactly the failure this check
// exists for. claim, when set, reports whether the service's own process
// selectors name the PID; known is false when they cannot judge it.
//
// idle reports, live, whether the service only waits for its socket, path or
// timer unit; freshPIDs is fallbackPIDs without its cache. Both are read only
// when the pidfile is absent and no process was found.
type pidfileCheck struct {
	base
	paths        []string
	alive        func(int) bool
	claim        func(pid int) (claimed, known bool)
	fallbackPIDs func() ([]int, error)
	freshPIDs    func() ([]int, error)
	idle         func(context.Context) bool
}

func (c pidfileCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	res, absent := c.observe(c.fallbackPIDs, run.start)
	if !absent || c.idle == nil {
		return res
	}
	if c.idle(ctx) {
		// No process means no pidfile: there is nothing to judge until the
		// activation unit starts the daemon.
		res = c.result(true, "service idle: no pidfile until its activation unit starts it", run.start)
		res.Skipped, res.ActionBlocked = true, true
		return res
	}
	// A probe of this same cycle can wake the daemon after the first reading, and
	// the cached PIDs can predate it. Only a reading taken after the service is
	// known to be running can show that it lost its pidfile.
	res, _ = c.observe(c.freshPIDs, run.start)
	return res
}

// observe reads the candidates once. absent reports that none exists and that
// fallbackPIDs found no process either.
func (c pidfileCheck) observe(fallbackPIDs func() ([]int, error), start time.Time) (res Result, absent bool) {
	alive := c.alive
	if alive == nil {
		alive = pidAlive
	}
	match := firstPathMatch(c.paths, func(path string) pathMatch {
		pid, err := hostfs.ReadPidfile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return pathMatch{missing: true}
			}
			return pathMatch{failure: fmt.Sprintf("%s: %v", path, err), unavailable: true}
		}
		if !alive(pid) {
			return pathMatch{failure: fmt.Sprintf("%s references pid %d which is not running", path, pid)}
		}
		if c.claim != nil {
			if claimed, known := c.claim(pid); known && !claimed {
				return pathMatch{failure: fmt.Sprintf("%s references pid %d which is running but is not a process of this service (pid reused?)", path, pid)}
			}
		}
		return pathMatch{message: fmt.Sprintf("%s -> pid %d running", path, pid), data: map[string]any{DataKeyPID: pid, DataKeyPath: path}}
	}, CheckTypePidfile)
	if match.failure != "" {
		if match.unavailable {
			return c.unavailableResult(match.failure, start), false
		}
		return c.result(false, match.failure, start), false
	}
	if !match.missing {
		result := c.result(true, match.message, start)
		result.Data = match.data
		return result, false
	}
	fallback, queryErr := livePIDs(fallbackPIDs, alive)
	if len(c.paths) == 1 {
		path := c.paths[0]
		if len(fallback) > 0 {
			r := c.result(true, fmt.Sprintf("%s absent; backend reports %d running pid(s)", path, len(fallback)), start)
			r.Data = map[string]any{DataKeyPIDs: fallback, DataKeySource: DataSourceBackend}
			return r, false
		}
		return c.absentResult(path+" does not exist", queryErr, start), true
	}
	if len(fallback) > 0 {
		r := c.result(true, fmt.Sprintf("no pidfile candidate exists (%s); backend reports %d running pid(s)", strings.Join(c.paths, ", "), len(fallback)), start)
		r.Data = map[string]any{DataKeyPIDs: fallback, DataKeySource: DataSourceBackend, DataKeyPaths: c.paths}
		return r, false
	}
	return c.absentResult(fmt.Sprintf("none of pidfile candidates exist (%s)", strings.Join(c.paths, ", ")), queryErr, start), true
}

// absentResult fails an active service whose pidfile is absent, unless the
// backend PID query that could have found its process did not answer: that
// cannot show the daemon is gone, so the observation is unavailable.
func (c pidfileCheck) absentResult(absent string, queryErr error, start time.Time) Result {
	if queryErr != nil {
		return c.unavailableResult(fmt.Sprintf("%s and the backend PID query failed: %v", absent, queryErr), start)
	}
	return c.result(false, absent+" (service active but no pidfile)", start)
}

// livePIDs returns the distinct running PIDs query reports; a nil query has none.
func livePIDs(query func() ([]int, error), alive func(int) bool) ([]int, error) {
	if query == nil {
		return nil, nil
	}
	pids, err := query()
	seen := map[int]bool{}
	var out []int
	for _, pid := range pids {
		if pid <= 0 || seen[pid] || !alive(pid) {
			continue
		}
		seen[pid] = true
		out = append(out, pid)
	}
	return out, err
}

// pidAlive reports whether a process with the given PID exists and has not
// exited. Linux/Unix, matching the rest of the daemon.
func pidAlive(pid int) bool {
	return pidRunning(pid, pidExists, pidState)
}

// pidRunning rejects a zombie: it has exited and only waits for its parent to
// reap it, so a daemon that died that way is not running. An unreadable state
// keeps the existence answer, since /proc may be restricted for other users.
func pidRunning(pid int, exists func(int) bool, state func(int) (string, bool)) bool {
	if pid <= 0 || !exists(pid) {
		return false
	}
	st, ok := state(pid)
	return !ok || st != process.ProcStateZombie
}

// pidExists probes existence with signal 0, which does not affect the target;
// EPERM means it exists but is owned by another user (still alive).
func pidExists(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

func pidState(pid int) (string, bool) {
	fields, ok := process.StatFields(pid)
	if !ok || len(fields) == 0 {
		return "", false
	}
	return fields[0], true
}
