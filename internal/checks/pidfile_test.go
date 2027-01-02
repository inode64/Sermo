package checks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writePid(t *testing.T, pid string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "svc.pid")
	if err := os.WriteFile(p, []byte(pid+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPidfileCheckRunningPasses(t *testing.T) {
	c := pidfileCheck{name: "pid", timeout: time.Second, paths: []string{writePid(t, "4321")}, alive: func(int) bool { return true }}
	res := c.Run(context.Background())
	if !res.OK {
		t.Fatalf("a live pidfile must pass: %s", res.Message)
	}
	if res.Data["pid"] != 4321 {
		t.Fatalf("pid data = %v, want 4321", res.Data["pid"])
	}
}

func TestPidfileCheckMissingFails(t *testing.T) {
	c := pidfileCheck{name: "pid", timeout: time.Second, paths: []string{filepath.Join(t.TempDir(), "absent.pid")}, alive: func(int) bool { return true }}
	res := c.Run(context.Background())
	if res.OK {
		t.Fatal("a missing pidfile must fail")
	}
}

func TestPidfileCheckCandidateListUsesFirstLivePidfile(t *testing.T) {
	c := pidfileCheck{
		name: "pid", timeout: time.Second,
		paths: []string{filepath.Join(t.TempDir(), "absent.pid"), writePid(t, "4321")},
		alive: func(pid int) bool { return pid == 4321 },
	}
	res := c.Run(context.Background())
	if !res.OK {
		t.Fatalf("a live candidate pidfile must pass: %s", res.Message)
	}
	if res.Data["pid"] != 4321 {
		t.Fatalf("pid data = %v, want 4321", res.Data["pid"])
	}
}

func TestPidfileCheckMissingPassesWithBackendFallback(t *testing.T) {
	c := pidfileCheck{
		name: "pid", timeout: time.Second,
		paths:        []string{filepath.Join(t.TempDir(), "absent.pid")},
		alive:        func(pid int) bool { return pid == 4321 },
		fallbackPIDs: func() ([]int, error) { return []int{0, 4321, 4321, 9999}, nil },
	}
	res := c.Run(context.Background())
	if !res.OK {
		t.Fatalf("a missing pidfile with live backend pid must pass: %s", res.Message)
	}
	pids, ok := res.Data["pids"].([]int)
	if !ok || len(pids) != 1 || pids[0] != 4321 {
		t.Fatalf("fallback pids = %#v, want [4321]", res.Data["pids"])
	}
}

// A backend PID query that did not answer cannot show the daemon is gone.
func TestPidfileCheckMissingWithFailedBackendQueryIsUnavailable(t *testing.T) {
	queryErr := errors.New("systemctl show MainPID for acpid.service: context deadline exceeded")
	absent := filepath.Join(t.TempDir(), "absent.pid")
	for _, paths := range [][]string{{absent}, {absent, absent + ".2"}} {
		c := pidfileCheck{
			name: "pid", timeout: time.Second, paths: paths,
			alive:        func(int) bool { return true },
			fallbackPIDs: func() ([]int, error) { return nil, queryErr },
		}
		res := c.Run(context.Background())
		if res.OK || !res.Unavailable || !strings.Contains(res.Message, queryErr.Error()) {
			t.Fatalf("paths %v: result = %+v, want unavailable with the query error", paths, res)
		}
	}
	// PIDs read before the failure still prove the service runs.
	c := pidfileCheck{
		name: "pid", timeout: time.Second, paths: []string{absent},
		alive:        func(pid int) bool { return pid == 4321 },
		fallbackPIDs: func() ([]int, error) { return []int{4321}, queryErr },
	}
	if res := c.Run(context.Background()); !res.OK {
		t.Fatalf("live backend PID with a partial answer = %+v, want pass", res)
	}
}

// A daemon its socket, path or timer unit has not started yet has no process,
// so no pidfile. A probe of the same cycle can wake it between the readings.
func TestPidfileCheckOfAServiceStartedOnDemand(t *testing.T) {
	noPIDs := func() ([]int, error) { return nil, nil }
	for _, tc := range []struct {
		name  string
		idle  bool
		woken func(pidfile string) // what starting the daemon leaves behind
		fresh func() ([]int, error)
		want  Result
	}{
		{name: "idle", idle: true, fresh: noPIDs, want: Result{OK: true, Skipped: true, ActionBlocked: true}},
		{name: "woken, pidfile not written yet", fresh: func() ([]int, error) { return []int{4321}, nil }, want: Result{OK: true}},
		{name: "woken, pidfile written", fresh: noPIDs, want: Result{OK: true}, woken: func(pidfile string) {
			if err := os.WriteFile(pidfile, []byte("4321\n"), 0o644); err != nil {
				t.Error(err)
			}
		}},
		{name: "active without a process", fresh: noPIDs},
		{name: "active, query unanswered", fresh: func() ([]int, error) { return nil, context.DeadlineExceeded }, want: Result{Unavailable: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidfile := filepath.Join(t.TempDir(), "svc.pid")
			res := pidfileCheck{
				base: base{name: "pid", timeout: time.Second}, paths: []string{pidfile},
				alive:        func(pid int) bool { return pid == 4321 },
				fallbackPIDs: noPIDs, freshPIDs: tc.fresh,
				idle: func(context.Context) bool {
					if tc.woken != nil {
						tc.woken(pidfile)
					}
					return tc.idle
				},
			}.Run(t.Context())
			if res.OK != tc.want.OK || res.Skipped != tc.want.Skipped || res.ActionBlocked != tc.want.ActionBlocked || res.Unavailable != tc.want.Unavailable {
				t.Fatalf("result = %+v, want %+v", res, tc.want)
			}
		})
	}
}

// The live queries cost an init-system call each, so a service whose process or
// pidfile was found pays for none.
func TestPidfileCheckQueriesTheUnitOnlyWhenNothingWasFound(t *testing.T) {
	for _, c := range []pidfileCheck{
		{paths: []string{writePid(t, "4321")}},
		{paths: []string{filepath.Join(t.TempDir(), "absent.pid")}, fallbackPIDs: func() ([]int, error) { return []int{4321}, nil }},
	} {
		c.base = base{name: "pid", timeout: time.Second}
		c.alive = func(int) bool { return true }
		c.freshPIDs = func() ([]int, error) { t.Error("backend PIDs queried"); return nil, nil }
		c.idle = func(context.Context) bool { t.Error("unit state queried"); return false }
		if res := c.Run(t.Context()); !res.OK || res.Skipped {
			t.Fatalf("result = %+v, want pass", res)
		}
	}
}

func TestPidfileCheckStaleFails(t *testing.T) {
	c := pidfileCheck{name: "pid", timeout: time.Second, paths: []string{writePid(t, "4321")}, alive: func(int) bool { return false }}
	res := c.Run(context.Background())
	if res.OK {
		t.Fatal("a pidfile pointing at a dead pid must fail")
	}
}

func TestPidfileCheckReadFailureIsUnavailable(t *testing.T) {
	c := pidfileCheck{name: "pid", timeout: time.Second, paths: []string{t.TempDir()}, alive: func(int) bool { return true }}
	res := c.Run(context.Background())
	if res.OK || !res.Unavailable {
		t.Fatalf("unreadable pidfile = %+v, want unavailable failure", res)
	}
}

func TestPidfileCheckDefaultAliveSelf(t *testing.T) {
	// With the default liveness probe, our own pid is alive and a huge pid is not.
	c := pidfileCheck{name: "pid", timeout: time.Second, paths: []string{writePid(t, "1")}}
	_ = c // pid 1 (init) always exists; just ensure default probe runs without panic
	live := pidAlive(os.Getpid())
	dead := pidAlive(1 << 30)
	if !live || dead {
		t.Fatalf("pidAlive self=%v huge=%v, want true/false", live, dead)
	}
	// pid <= 0 is never a real process (and 0 would signal the whole group):
	// pidAlive must reject it without probing.
	if pidAlive(0) || pidAlive(-1) {
		t.Fatalf("pidAlive(0)=%v pidAlive(-1)=%v, want both false", pidAlive(0), pidAlive(-1))
	}
}

func TestBuildPidfileCheckNeedsPath(t *testing.T) {
	if _, warn := buildPidfileCheck(base{}, map[string]any{}, Deps{}); warn == "" {
		t.Fatal("pidfile check without a path must warn")
	}
	if c, warn := buildPidfileCheck(base{}, map[string]any{"path": "/run/x.pid"}, Deps{}); warn != "" || c == nil {
		t.Fatalf("valid pidfile check should build: warn=%q", warn)
	}
	if c, warn := buildPidfileCheck(base{}, map[string]any{"path": []any{"/run/a.pid", "/run/b.pid"}}, Deps{}); warn != "" || c == nil {
		t.Fatalf("valid pidfile candidate list should build: warn=%q", warn)
	}
}

func TestPidfileLiveFallbackPIDsFiltersNonPositiveAndDupes(t *testing.T) {
	got, err := livePIDs(func() ([]int, error) { return []int{0, -3, 5, 5, 7}, nil }, func(int) bool { return true })
	// pid <= 0 are dropped, duplicates collapsed: [5, 7].
	if err != nil || len(got) != 2 || got[0] != 5 || got[1] != 7 {
		t.Fatalf("livePIDs = %v, %v, want [5 7]", got, err)
	}
}

// A daemon that died unnoticed can leave its PID to an unrelated process; the
// pidfile check must not report that stranger as the service running.
func TestPidfileCheckRejectsPIDTheServiceDoesNotClaim(t *testing.T) {
	tests := []struct {
		name    string
		claimed bool
		known   bool
		wantOK  bool
	}{
		{name: "claimed by a selector", claimed: true, known: true, wantOK: true},
		{name: "recycled pid", known: true},
		{name: "no exe selector to judge", wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := pidfileCheck{
				name: "pid", timeout: time.Second, paths: []string{writePid(t, "4321")},
				alive: func(int) bool { return true },
				claim: func(pid int) (bool, bool) { return pid == 4321 && tt.claimed, tt.known },
			}
			res := c.Run(t.Context())
			if res.OK != tt.wantOK || res.Unavailable {
				t.Fatalf("result = %+v, want OK=%v", res, tt.wantOK)
			}
			if !tt.wantOK && !strings.Contains(res.Message, "not a process of this service") {
				t.Fatalf("message = %q, want the identity failure", res.Message)
			}
		})
	}
}

// A zombie has exited; only its parent has not reaped it yet.
func TestPidRunningRejectsZombie(t *testing.T) {
	exists := func(int) bool { return true }
	state := func(pid int) (string, bool) {
		switch pid {
		case 10:
			return "Z", true
		case 11:
			return "S", true
		default:
			return "", false
		}
	}
	if pidRunning(10, exists, state) {
		t.Fatal("a zombie must not count as running")
	}
	if !pidRunning(11, exists, state) || !pidRunning(12, exists, state) {
		t.Fatal("a live process (state readable or not) must count as running")
	}
	if pidRunning(11, func(int) bool { return false }, state) {
		t.Fatal("an absent pid must not count as running")
	}
}
