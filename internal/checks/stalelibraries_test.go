package checks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"sermo/internal/process"
	"sermo/internal/servicemgr"
)

func TestStaleLibrariesStableWindowAndCache(t *testing.T) {
	now := time.Unix(1000, 0)
	calls := 0
	report := process.LibraryReport{Processes: 1, Libraries: []process.StaleLibrary{{PID: 42, StartTicks: 100, Path: "/lib/libpam.so.0", RestartEligible: true, Installed: process.ExecutableFile{Inode: 2}}}}
	var scanErr error
	c := &staleLibrariesCheck{stableFor: 5 * time.Minute, clock: func() time.Time { return now }, sample: func(context.Context) (process.LibraryReport, error) { calls++; return report, scanErr }}
	if r := c.Run(t.Context()); r.OK || !r.ActionBlocked {
		t.Fatalf("first scan: %+v", r)
	}
	now = now.Add(30 * time.Second)
	_ = c.Run(t.Context())
	if calls != 1 {
		t.Fatal("rescanned before interval")
	}
	now = now.Add(5 * time.Minute)
	if r := c.Run(t.Context()); r.OK || r.ActionBlocked {
		t.Fatalf("stable replacement: %+v", r)
	}
	report.Libraries[0].Installed.Inode++
	now = now.Add(time.Minute)
	if r := c.Run(t.Context()); !r.ActionBlocked {
		t.Fatal("new update did not reset stability")
	}
	now = now.Add(5 * time.Minute)
	scanErr = errors.New("permission denied")
	if r := c.Run(t.Context()); !r.ActionBlocked || !r.Unavailable || r.OK {
		t.Fatalf("incomplete scan: %+v", r)
	}
	now = now.Add(time.Minute)
	scanErr = nil
	if r := c.Run(t.Context()); !r.ActionBlocked {
		t.Fatal("read failure did not reset stability")
	}
	now = now.Add(5 * time.Minute)
	report.Libraries = nil
	if r := c.Run(t.Context()); !r.OK || r.ActionBlocked {
		t.Fatalf("recovery: %+v", r)
	}
}

// A forked worker inherits the replaced mappings of its main process, so a busy
// service changes its PIDs and its worker count without any update under way.
func TestStaleLibrariesStableForFollowsFilesAndMainProcess(t *testing.T) {
	principal := process.StaleLibrary{PID: 10, StartTicks: 100, Exe: "/usr/bin/daemon", Path: "/lib/libcrypt.so.2", Mapped: process.ExecutableFile{Inode: 1},
		Installed: process.ExecutableFile{Inode: 2}, Modified: 5, Changed: 6, RestartEligible: true}
	worker := func(pid int) process.StaleLibrary {
		lib := principal
		lib.PID, lib.StartTicks, lib.UID, lib.RestartEligible = pid, uint64(pid), 81, false
		return lib
	}
	replacedAgain := func(lib process.StaleLibrary) process.StaleLibrary {
		lib.Installed.Inode++
		return lib
	}
	touched := func(lib process.StaleLibrary) process.StaleLibrary {
		lib.Changed++
		return lib
	}
	otherFile := worker(20)
	otherFile.Path = "/lib/libssl.so.3"
	restarted := func(pid int, ticks uint64) process.StaleLibrary {
		lib := principal
		lib.PID, lib.StartTicks = pid, ticks
		return lib
	}
	advisory := principal
	advisory.RestartEligible = false

	type scans = [][]process.StaleLibrary
	for name, tc := range map[string]struct {
		samples     scans
		wantBlocked bool
	}{
		"worker replaced": {samples: scans{{principal, worker(20)}, {principal, worker(21)}}},
		"worker exited":   {samples: scans{{principal, worker(20)}, {principal}}},
		"worker appeared": {samples: scans{{principal}, {principal, worker(20), worker(21)}}},

		"main process replaced":       {samples: scans{{principal}, {restarted(11, 200)}}, wantBlocked: true},
		"main process PID reused":     {samples: scans{{principal}, {restarted(10, 200)}}, wantBlocked: true},
		"file replaced again":         {samples: scans{{principal}, {replacedAgain(principal)}}, wantBlocked: true},
		"file touched":                {samples: scans{{principal}, {touched(principal)}}, wantBlocked: true},
		"worker file replaced":        {samples: scans{{principal, worker(20)}, {principal, replacedAgain(worker(20))}}, wantBlocked: true},
		"worker file touched":         {samples: scans{{principal, worker(20)}, {principal, touched(worker(20))}}, wantBlocked: true},
		"worker file added":           {samples: scans{{principal, worker(20)}, {principal, worker(20), otherFile}}, wantBlocked: true},
		"main process eligible again": {samples: scans{{principal}, {advisory}, {principal}}, wantBlocked: true},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var libraries []process.StaleLibrary
			c := &staleLibrariesCheck{stableFor: 5 * time.Minute, clock: func() time.Time { return now }, sample: func(context.Context) (process.LibraryReport, error) {
				return process.LibraryReport{Processes: len(libraries), Libraries: libraries}, nil
			}}
			var r Result
			for _, libraries = range tc.samples {
				r = c.Run(t.Context())
				now = now.Add(6 * time.Minute)
			}
			if r.ActionBlocked != tc.wantBlocked {
				t.Fatalf("ActionBlocked = %t, want %t: %s", r.ActionBlocked, tc.wantBlocked, r.Message)
			}
		})
	}
}

func TestStaleLibrariesRefreshesDependenciesAndReportsStopped(t *testing.T) {
	now := time.Unix(1000, 0)
	report := process.LibraryReport{Processes: 1, Dependencies: []string{"/lib/one.so"}}
	c := &staleLibrariesCheck{clock: func() time.Time { return now }, sample: func(context.Context) (process.LibraryReport, error) { return report, nil }}
	first := c.Run(t.Context())
	if first.Data[DataKeyComplete] != true {
		t.Fatal(first)
	}
	report.Dependencies = []string{"/lib/one.so", "/lib/plugin.so"}
	now = now.Add(time.Minute)
	if result := c.Run(t.Context()); len(result.Data[DataKeyDependencies].([]string)) != 2 {
		t.Fatal("late module missing from refreshed inventory")
	}
	report = process.LibraryReport{}
	now = now.Add(time.Minute)
	if result := c.Run(t.Context()); !result.Unavailable || !result.ActionBlocked || result.Data[DataKeyComplete] != false {
		t.Fatalf("stopped service reported empty success: %+v", result)
	}
}

func TestStaleLibrariesIdleService(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    servicemgr.Status
		scanErr   error
		statusErr error
		processes int
		wantSkip  bool
	}{
		{name: "waiting for activation", status: servicemgr.StatusIdle, wantSkip: true},
		{name: "stopped", status: servicemgr.StatusInactive},
		{name: "active without attributed processes", status: servicemgr.StatusActive},
		{name: "status unavailable", status: servicemgr.StatusIdle, statusErr: errors.New("status unavailable")},
		{name: "scan incomplete", status: servicemgr.StatusIdle, scanErr: errors.New("permission denied")},
		{name: "live processes", status: servicemgr.StatusIdle, processes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check, issue := buildStaleLibrariesCheck(base{}, nil, Deps{
				Service: "daemon",
				Status: func(context.Context) (servicemgr.Status, error) {
					if tc.processes != 0 || tc.scanErr != nil {
						t.Fatal("queried activation status without a complete empty scan")
					}
					return tc.status, tc.statusErr
				},
				StaleLibraries: func(context.Context) (process.LibraryReport, error) {
					return process.LibraryReport{Processes: tc.processes}, tc.scanErr
				},
			})
			if issue != "" {
				t.Fatal(issue)
			}
			res := check.Run(t.Context())
			if res.Skipped != tc.wantSkip || res.Unavailable != (tc.processes == 0 && !tc.wantSkip) || res.ActionBlocked != (tc.processes == 0) {
				t.Fatalf("unexpected library observation: %+v", res)
			}
		})
	}
}

func TestStaleLibrariesAdvisoryCases(t *testing.T) {
	for _, name := range []string{"host", "child", "missing", "unstartable", "unverifiable", "cancelled", "concurrent"} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			lib := process.StaleLibrary{PID: 42, Path: "/lib/libpam.so.0", RestartEligible: true}
			if name == "child" {
				lib.RestartEligible = false
			}
			if name == "missing" {
				lib.Missing = true
			}
			c := &staleLibrariesCheck{stableFor: time.Minute, clock: func() time.Time { return now }, since: now.Add(-time.Hour), previous: libraryEvidence([]process.StaleLibrary{lib})}
			if name != "host" {
				c.sample = func(context.Context) (process.LibraryReport, error) {
					report := process.LibraryReport{Libraries: []process.StaleLibrary{lib}}
					switch name {
					case "unstartable":
						report.ExecutableUnresolved = []string{"libgone.so.1"}
					case "unverifiable":
						report.ExecutableError = "resolve /usr/sbin/sshd dependencies: truncated"
					}
					return report, nil
				}
			}
			var r Result
			switch name {
			case "host":
				r = c.libraryResult(process.LibraryReport{Libraries: []process.StaleLibrary{lib}}, nil, now, now)
			case "cancelled":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				r = c.Run(ctx)
			case "concurrent":
				c.mu.Lock()
				r = c.Run(t.Context())
				c.mu.Unlock()
			default:
				r = c.Run(t.Context())
			}
			// Unsafe is a result that could drive an action: one not blocked,
			// or one claiming a complete clean inventory.
			if !r.ActionBlocked || (r.OK && !r.Unavailable) {
				t.Fatalf("unsafe result: %+v", r)
			}
		})
	}
}

func TestBuildStaleLibraries(t *testing.T) {
	for _, raw := range []any{"0s", "bad", -1, true} {
		if _, issue := buildStaleLibrariesCheck(base{}, map[string]any{CheckKeyStableFor: raw}, Deps{}); issue == "" {
			t.Fatalf("accepted %v", raw)
		}
	}
	if _, issue := buildStaleLibrariesCheck(base{}, nil, Deps{Service: "sshd"}); issue == "" {
		t.Fatal("service silently became host inventory")
	}
	c, err := BuildInline("libraries", map[string]any{CheckKeyType: CheckTypeStaleLibraries}, Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if metadata := checkResultMetadata(c); metadata.Reports != ReportsState {
		t.Fatalf("default must not count stale libraries as outage: %+v", metadata)
	}
}

// Both scans walk every process's maps or descriptors, so the engine default
// that bounds one probe is too short; an explicit timeout stays the operator's
// and a longer engine default is kept.
func TestProcessScanChecksRaiseTheEngineDefaultTimeout(t *testing.T) {
	for _, typ := range []string{CheckTypeStaleLibraries, CheckTypeTerminalOutput} {
		for _, tc := range []struct {
			name     string
			inherit  time.Duration
			declared any
			want     time.Duration
		}{
			{"default raised", 10 * time.Second, nil, 30 * time.Second},
			{"longer engine default kept", time.Minute, nil, time.Minute},
			{"declared timeout kept", 10 * time.Second, "5s", 5 * time.Second},
		} {
			entry := map[string]any{CheckKeyType: typ}
			if tc.declared != nil {
				entry[CheckKeyTimeout] = tc.declared
			}
			_, b, failure := buildCheckBase("scan", entry, Deps{DefaultTimeout: tc.inherit})
			if failure != nil || b.timeout != tc.want {
				t.Errorf("%s %s: timeout = %v (failure %+v), want %v", typ, tc.name, b.timeout, failure, tc.want)
			}
		}
	}
}

func TestStaleLibrariesExecutionFailureStaysAdvisory(t *testing.T) {
	c := &staleLibrariesCheck{clock: time.Now, stableFor: time.Minute, sample: func(context.Context) (process.LibraryReport, error) { panic("fixture") }}
	if r := Execute(t.Context(), c); !r.Unavailable || !r.ActionBlocked {
		t.Fatalf("panic authorized an action: %+v", r)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	limited := withLimiter(c, NewLimiter(1), time.Second)
	if r := Execute(ctx, limited); !r.Unavailable || !r.ActionBlocked {
		t.Fatalf("cancelled queue authorized an action: %+v", r)
	}
}

// An inventory that a recycled worker left incomplete proves only what it
// found: no stale mapping states no failure (an alert must not read it as
// replaced libraries), a stale one stays evidence; neither may drive an action.
func TestStaleLibrariesIncompleteInventoryStatesOnlyItsFindings(t *testing.T) {
	now := time.Unix(1000, 0)
	errChurn := errors.New("scan service libraries: pid 42: process identity changed or cannot be verified")
	for _, tc := range []struct {
		name   string
		libs   []process.StaleLibrary
		wantOK bool
	}{
		{"nothing found", nil, true},
		{"stale found", []process.StaleLibrary{{PID: 7, Path: "/lib/libssl.so.3", RestartEligible: true}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &staleLibrariesCheck{stableFor: time.Minute, clock: func() time.Time { return now }, sample: func(context.Context) (process.LibraryReport, error) {
				return process.LibraryReport{Processes: 12, Libraries: tc.libs}, errChurn
			}}
			r := c.Run(t.Context())
			if r.OK != tc.wantOK || !r.Unavailable || !r.ActionBlocked || r.Data[DataKeyComplete] != false {
				t.Fatalf("result = %+v, want OK=%t, unavailable and blocked", r, tc.wantOK)
			}
		})
	}
}

// A restart runs the executable installed now: one that would not resolve its
// libraries is named, and the restart withheld, ahead of every other reason.
func TestStaleLibrariesNamesAnExecutableThatWouldNotStart(t *testing.T) {
	now := time.Unix(1000, 0)
	lib := process.StaleLibrary{PID: 42, Path: "/lib/libpam.so.0", RestartEligible: true, Missing: true}
	for _, tc := range []struct {
		report process.LibraryReport
		want   string
	}{
		{process.LibraryReport{ExecutableUnresolved: []string{"libz.so.1", "libgone.so.1", "libz.so.1"}},
			"the installed executable would not start: missing libgone.so.1, libz.so.1"},
		{process.LibraryReport{ExecutableError: "resolve /usr/sbin/sshd dependencies: truncated"},
			"cannot verify that the installed executable would start: resolve /usr/sbin/sshd dependencies: truncated"},
	} {
		c := &staleLibrariesCheck{stableFor: time.Minute, clock: func() time.Time { return now }, since: now.Add(-time.Hour), previous: libraryEvidence([]process.StaleLibrary{lib}),
			sample: func(context.Context) (process.LibraryReport, error) { return process.LibraryReport{}, nil }}
		tc.report.Libraries = []process.StaleLibrary{lib}
		tc.report.Processes = 1
		r := c.libraryResult(tc.report, nil, now, now)
		if !r.ActionBlocked || !strings.HasSuffix(r.Message, "; "+tc.want) {
			t.Fatalf("result = blocked %v %q, want blocked with %q", r.ActionBlocked, r.Message, tc.want)
		}
	}
}

func TestStaleLibrariesPublishSinceWhen(t *testing.T) {
	now := time.Unix(10000, 0)
	c := &staleLibrariesCheck{stableFor: time.Minute, clock: func() time.Time { return now }, sample: func(context.Context) (process.LibraryReport, error) {
		return process.LibraryReport{Processes: 1, Libraries: []process.StaleLibrary{
			{PID: 42, Path: "/lib/libssl.so.3", Changed: time.Unix(7200, 0).UnixNano()},
			{PID: 42, Path: "/lib/libz.so.1", Changed: time.Unix(3600, 0).UnixNano()},
			{PID: 42, Path: "/lib/libgone.so.1", Missing: true},
		}}, nil
	}}
	if got := c.Run(t.Context()).Data[DataKeyReplacedAt]; got != "1970-01-01T01:00:00Z" {
		t.Fatalf("since = %v, want the first library replaced", got)
	}
}
