package process

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"sermo/internal/servicemgr"
)

type fakeReader struct {
	ids map[int]Identity
}

func (r fakeReader) PIDs() ([]int, error) {
	pids := make([]int, 0, len(r.ids))
	for pid := range r.ids {
		pids = append(pids, pid)
	}
	return pids, nil
}

func (r fakeReader) Identity(pid int) (Identity, bool) {
	id, ok := r.ids[pid]
	return id, ok
}

type partialIdentityReader struct {
	fakeReader
	deniedPID int
}

func (r partialIdentityReader) IdentityWithError(pid int) (Identity, bool, error) {
	id, present := r.Identity(pid)
	if pid == r.deniedPID {
		return id, present, os.ErrPermission
	}
	return id, present, nil
}

func TestSnapshotPreservesIdentityReadErrors(t *testing.T) {
	reader := partialIdentityReader{ids: map[int]Identity{21: {PID: 21}, 22: {PID: 22}}, deniedPID: 21}
	snapshot, err := Snapshot(reader)
	if !errors.Is(err, os.ErrPermission) || len(snapshot) != 1 || snapshot[22].PID != 22 {
		t.Fatalf("Snapshot() = %v, %v; want only the readable PID and its peer's read error", snapshot, err)
	}
}

type countingReader struct {
	fakeReader
	pidCalls int
}

func (r *countingReader) PIDs() ([]int, error) {
	r.pidCalls++
	return r.fakeReader.PIDs()
}

func fakeUsers(m map[string]uint32) UserResolver {
	return func(name string) (uint32, bool) {
		uid, ok := m[name]
		return uid, ok
	}
}

func pidsOf(procs []Process) []int {
	out := make([]int, len(procs))
	for i, p := range procs {
		out[i] = p.PID
	}
	sort.Ints(out)
	return out
}

func TestCountMatching(t *testing.T) {
	// Use paths that do not exist on the test host so canonicalizePath leaves them
	// unchanged (it resolves symlinks only for existing paths). In production
	// id.Exe is the already-resolved /proc/<pid>/exe, so this stays consistent.
	reader := fakeReader{ids: map[int]Identity{
		1: {PID: 1, UID: 0, Exe: "/srv/app/bin/nginx", ExeOK: true},
		2: {PID: 2, UID: 33, Exe: "/srv/app/bin/nginx", ExeOK: true},
		3: {PID: 3, UID: 33, Exe: "/srv/app/bin/php-fpm8.3", ExeOK: true},
		4: {PID: 4, UID: 33, Exe: "/srv/application/bin/x", ExeOK: true}, // not under /srv/app
		5: {PID: 5, UID: 0, Exe: "", ExeOK: false},                       // kernel thread / unresolved
	}}
	d := Discoverer{Reader: reader, ResolveUser: fakeUsers(map[string]uint32{"www-data": 33})}

	cases := []struct {
		name              string
		user, exe, exeDir string
		want              int
	}{
		{"total host", "", "", "", 5},
		{"by user", "www-data", "", "", 3},
		{"by exact exe", "", "/srv/app/bin/nginx", "", 2},
		{"by exe + user", "www-data", "/srv/app/bin/nginx", "", 1},
		{"by exe_dir prefix", "", "", "/srv/app", 3},
		{"exe_dir excludes partial prefix", "", "", "/srv/ap", 0},
		{"exe_dir + user", "www-data", "", "/srv/app", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, known := d.CountMatching(tc.user, tc.exe, tc.exeDir); got != tc.want || !known {
				t.Fatalf("CountMatching(%q,%q,%q) = %d, known = %v, want %d", tc.user, tc.exe, tc.exeDir, got, known, tc.want)
			}
		})
	}
}

// A count from an unresolved user or a partial process table proves nothing
// about what runs: read as a number it would let a guard authorize an action.
func TestCountsAreUnknownWhenUnproven(t *testing.T) {
	const exe = "/srv/app/bin/nginx"
	selectors := []Selector{{Type: SelectorCommandMatch, Exe: exe, exePath: exe}}
	readErr := errors.New("read process identity: permission denied")
	partial := map[int]Identity{1: {PID: 1, Exe: exe, ExeOK: true}}
	cases := []struct {
		name   string
		reader Reader
		user   string
		known  bool
	}{
		{name: "complete table", reader: fakeReader{ids: partial}, known: true},
		{name: "unresolved user", reader: fakeReader{ids: partial}, user: "ghost"},
		{name: "partial table", reader: snapshotErrReader{ids: partial, err: readErr}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Discoverer{Reader: tc.reader, ResolveUser: fakeUsers(nil)}
			if _, known := d.CountMatching(tc.user, "", ""); known != tc.known {
				t.Errorf("CountMatching known = %v, want %v", known, tc.known)
			}
			if _, known := d.CountInTree(selectors, tc.user, "", ""); known != tc.known {
				t.Errorf("CountInTree known = %v, want %v", known, tc.known)
			}
			if _, known := d.CountIn(nil, tc.user, "", ""); known != tc.known {
				t.Errorf("CountIn known = %v, want %v", known, tc.known)
			}
		})
	}
}

func TestDiscoverCommandMatchExeAndUser(t *testing.T) {
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 110, User: "mysql", Exe: "/opt/sermo-test/mysqld", ExeOK: true},
		101: {PID: 101, PPID: 1, UID: 999, User: "root", Exe: "/opt/sermo-test/mysqld", ExeOK: true},       // wrong user
		102: {PID: 102, PPID: 1, UID: 110, User: "mysql", Exe: "/opt/sermo-test/mysqld-fake", ExeOK: true}, // wrong exe (no substring)
	}}
	d := Discoverer{Reader: reader, ResolveUser: fakeUsers(map[string]uint32{"mysql": 110})}

	procs, warns := d.Discover([]Selector{
		{Name: "main", Type: SelectorCommandMatch, Exe: "/opt/sermo-test/mysqld", User: "mysql"},
	})
	if len(warns) != 0 {
		t.Fatalf("warnings = %v", warns)
	}
	if got := pidsOf(procs); len(got) != 1 || got[0] != 100 {
		t.Fatalf("matched pids = %v, want [100]", got)
	}
	if procs[0].Role != "main" || procs[0].Source != SelectorCommandMatch {
		t.Errorf("role/source = %q/%q", procs[0].Role, procs[0].Source)
	}
}

func TestCountInTree(t *testing.T) {
	// Service root (100) with a child (101) and grandchild (102) worker, plus an
	// unrelated process (200) that shares the worker exe/user but is NOT in the
	// tree. Tree-scoped counting must exclude 200; host-wide CountMatching includes it.
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 500, Exe: "/opt/app/svc", ExeOK: true},
		101: {PID: 101, PPID: 100, UID: 600, Exe: "/opt/app/worker", ExeOK: true},
		102: {PID: 102, PPID: 101, UID: 600, Exe: "/opt/app/worker", ExeOK: true},
		200: {PID: 200, PPID: 1, UID: 600, Exe: "/opt/app/worker", ExeOK: true},
	}}
	d := Discoverer{Reader: reader, ResolveUser: fakeUsers(map[string]uint32{"svc": 500})}
	sel := []Selector{{Name: "main", Type: SelectorCommandMatch, Exe: "/opt/app/svc", User: "svc"}}

	if got, _ := d.CountInTree(sel, "", "", ""); got != 3 {
		t.Errorf("CountInTree whole tree = %d, want 3 (100,101,102)", got)
	}
	if got, _ := d.CountInTree(sel, "", "/opt/app/worker", ""); got != 2 {
		t.Errorf("CountInTree workers = %d, want 2 (101,102; excludes unrelated 200)", got)
	}
	// Host-wide count sees the stray worker too — the distinction the scoping fixes.
	if got, _ := d.CountMatching("", "/opt/app/worker", ""); got != 3 {
		t.Errorf("CountMatching workers = %d, want 3 (host-wide includes 200)", got)
	}
}

func TestProcessCountsIncludeReplacedWorkers(t *testing.T) {
	const worker = "/opt/app/worker"
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, UID: 0, Exe: "/opt/app/supervisor", ExeOK: true},
		101: {PID: 101, PPID: 100, UID: 600, ExePrev: worker},
		102: {PID: 102, PPID: 100, UID: 600, ExePrev: worker + "-other"},
		103: {PID: 103, PPID: 100, UID: 700, ExePrev: worker},
		104: {PID: 104, PPID: 100, UID: 600, Exe: worker},
		200: {PID: 200, UID: 600, ExePrev: worker},
	}}
	d := Discoverer{Reader: reader, ResolveUser: fakeUsers(map[string]uint32{"root": 0, "worker": 600})}
	selectors := []Selector{{Type: SelectorCommandMatch, Exe: "/opt/app/supervisor", User: "root"}}
	for _, tc := range []struct {
		name, exe, dir string
		host, tree     int
	}{
		{name: "exact executable", exe: worker, host: 2, tree: 1},
		{name: "executable directory", dir: "/opt/app", host: 3, tree: 2},
		{name: "different executable", exe: "/opt/other/worker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, known := d.CountMatching("worker", tc.exe, tc.dir); !known || got != tc.host {
				t.Fatalf("host count=%d known=%v, want %d", got, known, tc.host)
			}
			if got, known := d.CountInTree(selectors, "worker", tc.exe, tc.dir); !known || got != tc.tree {
				t.Fatalf("service count=%d known=%v, want %d", got, known, tc.tree)
			}
		})
	}
	strict := []Selector{{Type: SelectorCommandMatch, Exe: worker, User: "worker"}}
	if _, matched := d.StrictMatchPID(101, strict); matched {
		t.Fatal("counting a replaced worker must not authorize its strict identity")
	}
}

func TestCountInFiltersDiscoveredProcesses(t *testing.T) {
	d := Discoverer{Reader: fakeReader{}, ResolveUser: fakeUsers(map[string]uint32{"svc": 500})}
	procs := []Process{
		{PID: 100, UID: 500, Exe: "/opt/app/main", ExeOK: true},
		{PID: 101, UID: 500, Exe: "/opt/app/worker", ExeOK: true},
		{PID: 102, UID: 600, Exe: "/opt/app/worker", ExeOK: true},
		{PID: 103, UID: 500, Exe: "/opt/app/worker", ExeOK: false},
		{PID: 104, UID: 500, Exe: "/opt/app-other/worker", ExeOK: true},
	}
	for _, tc := range []struct {
		name, user, exe, dir string
		want                 int
	}{
		{name: "all", want: 5},
		{name: "user", user: "svc", want: 4},
		{name: "exact executable", exe: "/opt/app/worker", want: 2},
		{name: "combined", user: "svc", exe: "/opt/app/worker", want: 1},
		{name: "directory boundary", dir: "/opt/app", want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, known := d.CountIn(procs, tc.user, tc.exe, tc.dir); got != tc.want || !known {
				t.Fatalf("CountIn = %d, known = %v, want %d", got, known, tc.want)
			}
		})
	}
}

func TestDiscoverEmptyInputsAvoidSnapshot(t *testing.T) {
	reader := &countingReader{ids: map[int]Identity{100: {PID: 100}}}
	d := Discoverer{Reader: reader}

	procs, warns := d.Discover(nil)
	if len(procs) != 0 || len(warns) != 0 {
		t.Fatalf("Discover(nil) = %+v, %v; want empty", procs, warns)
	}
	if reader.pidCalls != 0 {
		t.Fatalf("PIDs called %d times, want 0", reader.pidCalls)
	}
}

func TestDiscoverEmptyBackendPIDsAvoidSnapshot(t *testing.T) {
	reader := &countingReader{ids: map[int]Identity{100: {PID: 100}}}
	d := Discoverer{
		Reader:      reader,
		BackendPIDs: func() []int { return []int{0, -1, 0} },
	}

	procs, warns := d.Discover(nil)
	if len(procs) != 0 || len(warns) != 0 {
		t.Fatalf("Discover(empty backend) = %+v, %v; want empty", procs, warns)
	}
	if reader.pidCalls != 0 {
		t.Fatalf("PIDs called %d times, want 0", reader.pidCalls)
	}
}

func TestDiscoverUnresolvableExeNeverMatches(t *testing.T) {
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 110, ExeOK: false}, // exe unreadable / deleted
	}}
	d := Discoverer{Reader: reader, ResolveUser: fakeUsers(map[string]uint32{"mysql": 110})}

	procs, _ := d.Discover([]Selector{
		{Name: "main", Type: SelectorCommandMatch, Exe: "/opt/sermo-test/mysqld"},
	})
	if len(procs) != 0 {
		t.Fatalf("unresolvable exe must not match, got %v", pidsOf(procs))
	}
}

func TestDiscoverCommandMatchRequiresExeAndUser(t *testing.T) {
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 110, User: "mysql", ExeOK: false},
	}}
	d := Discoverer{Reader: reader, ResolveUser: fakeUsers(map[string]uint32{"mysql": 110})}

	procs, _ := d.Discover([]Selector{{Name: "u", Type: SelectorCommandMatch, User: "mysql"}})
	if got := pidsOf(procs); len(got) != 0 {
		t.Fatalf("user-only command_match pids = %v, want none", got)
	}
}

func TestDiscoverBuildsProcessTree(t *testing.T) {
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 110, Exe: "/opt/sermo-test/mysqld", ExeOK: true},
		200: {PID: 200, PPID: 100, UID: 110, Exe: "/opt/sermo-test/mysqld", ExeOK: true},
		300: {PID: 300, PPID: 200, UID: 110, Exe: "/bin/sh", ExeOK: true},
		400: {PID: 400, PPID: 1, UID: 0, Exe: "/sbin/init", ExeOK: true},
	}}
	d := Discoverer{Reader: reader, ResolveUser: fakeUsers(map[string]uint32{"mysql": 110})}

	procs, _ := d.Discover([]Selector{{Name: "main", Type: SelectorCommandMatch, Exe: "/opt/sermo-test/mysqld", User: "mysql"}})
	got := pidsOf(procs)
	want := []int{100, 200, 300}
	if len(got) != len(want) {
		t.Fatalf("tree pids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tree pids = %v, want %v", got, want)
		}
	}
	// 200 matched directly by exe; 300 only via the tree.
	for _, p := range procs {
		if p.PID == 300 && p.Source != SourceChild {
			t.Errorf("pid 300 source = %q, want child", p.Source)
		}
	}
}

func TestDiscoverPidfileCandidates(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "real.pid")
	if err := os.WriteFile(good, []byte("100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "absent.pid") // never created
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 110, Exe: "/opt/sermo-test/mysqld", ExeOK: true},
	}}
	d := Discoverer{Reader: reader}

	// First candidate is absent; discovery falls through to the second, no warning.
	procs, warns := d.Discover([]Selector{{Name: "pidfile", Type: SelectorPidfile, Paths: []string{missing, good}}})
	if len(warns) != 0 {
		t.Fatalf("a working fallback candidate must not warn: %v", warns)
	}
	if got := pidsOf(procs); len(got) != 1 || got[0] != 100 {
		t.Fatalf("pids = %v, want [100]", got)
	}

	// No candidate works -> exactly one (last) warning.
	if _, warns := d.Discover([]Selector{{Name: "pidfile", Type: SelectorPidfile, Paths: []string{missing, missing}}}); len(warns) != 1 {
		t.Errorf("all-missing candidates should yield one warning, got %v", warns)
	}
}

func TestDiscoverPidfile(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "mysqld.pid")
	if err := os.WriteFile(pidfile, []byte("100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 110, User: "mysql", Exe: "/opt/sermo-test/mysqld", ExeOK: true},
	}}
	d := Discoverer{Reader: reader}

	procs, warns := d.Discover([]Selector{{Name: "pidfile", Type: SelectorPidfile, Paths: []string{pidfile}}})
	if len(warns) != 0 {
		t.Fatalf("warnings = %v", warns)
	}
	if got := pidsOf(procs); len(got) != 1 || got[0] != 100 {
		t.Fatalf("pidfile pids = %v, want [100]", got)
	}
	if procs[0].Source != SelectorPidfile {
		t.Errorf("source = %q, want pidfile", procs[0].Source)
	}
}

// A backend seed wins the role and source labels, so the pidfile's evidence has
// to survive apart from them; a pidfile assigned to another role names no daemon.
func TestDiscoverMarksMainPidfile(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "daemon.pid")
	if err := os.WriteFile(pidfile, []byte("100\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const exe = "/opt/sermo-test/daemon"
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 8, Exe: exe, ExeOK: true},
		200: {PID: 200, PPID: 1, UID: 8, Exe: exe, ExeOK: true},
	}}
	for name, tc := range map[string]struct {
		role   string
		seeded bool
		want   bool
	}{
		"top-level pidfile":                     {role: SelectorPidfile, want: true},
		"pidfiles.main":                         {role: RoleMain, want: true},
		"top-level pidfile under backend seeds": {role: SelectorPidfile, seeded: true, want: true},
		"another role":                          {role: "workers"},
		"another role under backend seeds":      {role: "workers", seeded: true},
	} {
		t.Run(name, func(t *testing.T) {
			d := Discoverer{Reader: reader}
			if tc.seeded {
				d.BackendPIDs = func() []int { return []int{200, 100} }
			}
			procs, _ := d.Discover([]Selector{{Name: tc.role, Type: SelectorPidfile, Paths: []string{pidfile}}})
			for _, proc := range procs {
				if want := tc.want && proc.PID == 100; proc.MainPidfile != want {
					t.Errorf("pid %d MainPidfile = %t, want %t", proc.PID, proc.MainPidfile, want)
				}
			}
		})
	}
}

func TestDiscoverPidfileProcessGroupMatchesLeader(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "dccifd.pid")
	if err := os.WriteFile(pidfile, []byte("-3730\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reader := &fakeReader{ids: map[int]Identity{
		3730: {PID: 3730, PPID: 3729, UID: 0, Exe: "/usr/sbin/dccifd", ExeOK: true, Cmdline: []string{"/usr/sbin/dccifd"}},
	}}
	d := Discoverer{Reader: reader}
	procs, warnings := d.Discover([]Selector{{Name: "main", Type: SelectorPidfile, Paths: []string{pidfile}}})
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	if len(procs) != 1 || procs[0].PID != 3730 || procs[0].Source != SelectorPidfile {
		t.Fatalf("procs = %+v, want the group leader 3730 from the pidfile", procs)
	}
}

func TestDiscoverPidfileDeadPIDWarns(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "mysqld.pid")
	if err := os.WriteFile(pidfile, []byte("999"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := Discoverer{Reader: fakeReader{ids: map[int]Identity{}}}

	procs, warns := d.Discover([]Selector{{Name: "pidfile", Type: SelectorPidfile, Paths: []string{pidfile}}})
	if len(procs) != 0 {
		t.Fatalf("dead pid should yield no process, got %v", pidsOf(procs))
	}
	if len(warns) != 1 {
		t.Fatalf("expected 1 warning, got %v", warns)
	}
}

// A daemon that died leaves its pidfile, and the kernel gives the number to
// another unit's process: the pidfile then names no process of the service and
// must not hide the daemon that runs. Another unit's group alone is no such
// proof while a selector claims the process, or none names an executable.
func TestDiscoverPidfileOfARecycledPID(t *testing.T) {
	const own, other = "0::/system.slice/svc.service", "0::/system.slice/other.service"
	pidfile := filepath.Join(t.TempDir(), "svc.pid")
	if err := os.WriteFile(pidfile, []byte("500\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	exact := Selector{Name: RoleMain, Type: SelectorCommandMatch, Exe: "/usr/sbin/svc", User: "root"}
	byCmd := Selector{Name: RoleMain, Type: SelectorCommandMatch, Cmd: "svc"}
	for _, tc := range []struct {
		name, exe, cgroup string
		selector          Selector
		want              []int
	}{
		{name: "another unit's process", exe: "/usr/sbin/other", cgroup: other, selector: exact, want: []int{900}},
		{name: "claimed in another unit", exe: "/usr/sbin/svc", cgroup: other, selector: exact, want: []int{500, 501}},
		{name: "no executable to judge by", exe: "/usr/sbin/other", cgroup: other, selector: byCmd, want: []int{500, 501}},
		{name: "own unit", exe: "/usr/sbin/other", cgroup: own, selector: exact, want: []int{500, 501}},
		{name: "no control group", exe: "/usr/sbin/other", selector: exact, want: []int{500, 501}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Discoverer{
				Reader: fakeReader{ids: map[int]Identity{
					500: {PID: 500, PPID: 1, Exe: tc.exe, ExeOK: true, Cgroup: tc.cgroup},
					501: {PID: 501, PPID: 500, Exe: tc.exe, ExeOK: true, Cgroup: tc.cgroup},
					900: {PID: 900, PPID: 1, Exe: "/usr/sbin/svc", ExeOK: true, Cgroup: own},
				}},
				ResolveUser:      fakeUsers(map[string]uint32{"root": 0}),
				ProcessOwnership: func(id Identity) (bool, bool) { return servicemgr.CgroupOwnership(id.Cgroup, "svc.service") },
			}
			procs, warnings := d.Discover([]Selector{{Name: SelectorPidfile, Type: SelectorPidfile, Paths: []string{pidfile}}, tc.selector})
			got := pidsOf(procs)
			if !slices.Equal(got, tc.want) || len(UncertainWarnings(warnings)) != 0 {
				t.Fatalf("pids = %v, warnings %v; want %v", got, warnings, tc.want)
			}
		})
	}
}

func TestDiscoverSuppressesPidfileWarningWhenBackendFoundProcess(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.pid")
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 110, Exe: "/usr/bin/node_exporter", ExeOK: true},
	}}
	d := Discoverer{
		Reader:      reader,
		BackendPIDs: func() []int { return []int{100} },
	}

	procs, warns := d.Discover([]Selector{{Name: "pidfile", Type: SelectorPidfile, Paths: []string{missing}}})
	if len(warns) != 0 {
		t.Fatalf("warnings = %v, want none because backend found the process", warns)
	}
	if got := pidsOf(procs); len(got) != 1 || got[0] != 100 {
		t.Fatalf("pids = %v, want [100]", got)
	}
}

func TestDiscoverBackendMainPIDSeedsTree(t *testing.T) {
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 110, Exe: "/usr/sbin/mysqld", ExeOK: true},
		200: {PID: 200, PPID: 100, UID: 110, Exe: "/bin/sh", ExeOK: true}, // child of MainPID
		400: {PID: 400, PPID: 1, UID: 0, Exe: "/sbin/init", ExeOK: true},  // unrelated
	}}
	d := Discoverer{
		Reader:      reader,
		ResolveUser: fakeUsers(nil),
		BackendPIDs: func() []int { return []int{100} },
	}

	procs, _ := d.Discover(nil) // no selectors: backend MainPID is the only seed
	got := pidsOf(procs)
	if len(got) != 2 || got[0] != 100 || got[1] != 200 {
		t.Fatalf("pids = %v, want [100 200] (MainPID + child)", got)
	}
	for _, p := range procs {
		if p.PID == 100 && p.Source != SourceBackend {
			t.Errorf("MainPID source = %q, want backend", p.Source)
		}
	}
}

func TestDiscoverMainPIDDedupedWithSelector(t *testing.T) {
	reader := fakeReader{ids: map[int]Identity{
		100: {PID: 100, PPID: 1, UID: 110, Exe: testExe, ExeOK: true},
	}}
	d := Discoverer{
		Reader:      reader,
		ResolveUser: fakeUsers(map[string]uint32{"mysql": 110}),
		BackendPIDs: func() []int { return []int{100} },
	}
	// The same PID is found by MainPID and command_match; it appears once,
	// keeping the backend source (found first).
	procs, _ := d.Discover([]Selector{{Name: "m", Type: SelectorCommandMatch, Exe: testExe, User: "mysql"}})
	if len(procs) != 1 || procs[0].Source != SourceBackend {
		t.Fatalf("procs = %+v, want one process from the backend source", procs)
	}
}

func TestObserveAnyStateSingleExe(t *testing.T) {
	d := func(ids map[int]Identity) Discoverer {
		return Discoverer{Reader: fakeReader{ids: ids}, ResolveUser: fakeUsers(map[string]uint32{"mysql": 110})}
	}

	running := d(map[int]Identity{100: {PID: 100, UID: 110, Exe: testExe, ExeOK: true, State: "S"}})
	if got := running.ObserveAnyState(t.Context(), []string{testExe}, "mysql", nil).State; got != StateRunning {
		t.Errorf("ObserveAnyState = %q, want running", got)
	}

	zombie := d(map[int]Identity{100: {PID: 100, UID: 110, Exe: testExe, ExeOK: true, State: "Z"}})
	if got := zombie.ObserveAnyState(t.Context(), []string{testExe}, "mysql", nil).State; got != StateZombie {
		t.Errorf("ObserveAnyState = %q, want zombie", got)
	}

	absent := d(map[int]Identity{100: {PID: 100, UID: 999, Exe: testExe, ExeOK: true, State: "S"}})
	if got := absent.ObserveAnyState(t.Context(), []string{testExe}, "mysql", nil).State; got != StateAbsent {
		t.Errorf("ObserveAnyState = %q, want absent (wrong user)", got)
	}

	// The unreadable exe could be the selector's, so the user's live process
	// proves neither presence nor absence.
	unresolved := d(map[int]Identity{100: {PID: 100, UID: 110, ExeOK: false, State: "S"}})
	if got := unresolved.ObserveAnyState(t.Context(), []string{testExe}, "mysql", nil).State; got != StateUnknown {
		t.Errorf("ObserveAnyState = %q, want unknown (unresolvable exe)", got)
	}
}

// A backup tool whose binary a package upgrade replaced mid-dump is still
// running: reading it as absent let the catalog backup guard allow a restart.
// The observation is presence only and must not lend the process to a signal.
func TestObserveAnyStateCountsAReplacedBinaryAsPresent(t *testing.T) {
	const dump = "/usr/bin/mariadb-dump"
	replaced := Identity{PID: 200, PPID: 1, UID: 110, ExePrev: dump, ExeFile: ExecutableFile{Device: 1, Inode: 7}, State: "S", Cmdline: []string{dump, "--all-databases"}}
	users := fakeUsers(map[string]uint32{"mysql": 110, "backup": 34})
	for _, tc := range []struct {
		name string
		ids  map[int]Identity
		user string
		cmd  *regexp.Regexp
		want StateObservation
	}{
		{
			name: "replaced binary of the user", ids: map[int]Identity{200: replaced}, user: "mysql",
			want: StateObservation{State: StateRunning, PID: 200, PPID: 1, Program: dump, Replaced: dump},
		},
		{
			name: "replaced binary matching cmd", ids: map[int]Identity{200: replaced}, user: "mysql", cmd: regexp.MustCompile(`mariadb-dump`),
			want: StateObservation{State: StateRunning, PID: 200, PPID: 1, Program: "mariadb-dump", Replaced: dump},
		},
		{
			name: "installed binary wins", user: "mysql",
			ids:  map[int]Identity{200: replaced, 300: {PID: 300, PPID: 1, UID: 110, Exe: dump, ExeOK: true, State: "S"}},
			want: StateObservation{State: StateRunning, PID: 300, PPID: 1, Program: dump},
		},
		{name: "replaced binary of another user", ids: map[int]Identity{200: replaced}, user: "backup", want: StateObservation{State: StateAbsent}},
		{name: "replaced binary outside cmd", ids: map[int]Identity{200: replaced}, user: "mysql", cmd: regexp.MustCompile(`--single-transaction`), want: StateObservation{State: StateAbsent}},
		{name: "another replaced binary", ids: map[int]Identity{200: {PID: 200, UID: 110, ExePrev: "/usr/bin/other", State: "S"}}, user: "mysql", want: StateObservation{State: StateAbsent}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Discoverer{Reader: fakeReader{ids: tc.ids}, ResolveUser: users}
			if got := d.ObserveAnyState(t.Context(), []string{dump}, tc.user, tc.cmd); got != tc.want {
				t.Fatalf("observation = %+v, want %+v", got, tc.want)
			}
		})
	}
	d := Discoverer{Reader: fakeReader{ids: map[int]Identity{200: replaced}}, ResolveUser: users}
	if _, ok := d.StrictMatchPID(200, []Selector{{Name: "dump", Type: SelectorCommandMatch, Exe: dump, User: "mysql"}}); ok {
		t.Fatal("a replaced binary observed as present must still not match a signal selector")
	}
}

// An exe that could not be read hides which binary the process runs. With no
// live match it leaves the reading unknown, so a guard denies, unless the
// process is outside the selector (another user, cmd that cannot match) or a
// kernel thread, which never runs a selector's executable.
func TestObserveAnyStateUnreadableExeIsUnknown(t *testing.T) {
	unreadable := Identity{PID: 200, PPID: 1, UID: 110, State: "S", Cmdline: []string{"mariadb-dump"}}
	for _, tc := range []struct {
		name string
		ids  map[int]Identity
		cmd  *regexp.Regexp
		want string
	}{
		{name: "same user", ids: map[int]Identity{200: unreadable}, want: StateUnknown},
		{name: "another user", ids: map[int]Identity{200: {PID: 200, PPID: 1, UID: 999, State: "S"}}, want: StateAbsent},
		{name: "cmd cannot match", ids: map[int]Identity{200: unreadable}, cmd: regexp.MustCompile(`pg_dump`), want: StateAbsent},
		{name: "kernel thread", ids: map[int]Identity{200: {PID: 200, PPID: 2, UID: 110, State: "S"}}, want: StateAbsent},
		{name: "zombie", ids: map[int]Identity{200: {PID: 200, PPID: 1, UID: 110, State: ProcStateZombie}}, want: StateAbsent},
		{name: "exiting", ids: map[int]Identity{200: {PID: 200, PPID: 1, UID: 110, State: "R", Exiting: true}}, want: StateAbsent},
		{
			name: "live match wins",
			ids:  map[int]Identity{200: unreadable, 300: {PID: 300, UID: 110, Exe: testExe, ExeOK: true, State: "S", Cmdline: []string{"mariadb-dump"}}},
			want: StateRunning,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Discoverer{Reader: fakeReader{ids: tc.ids}, ResolveUser: fakeUsers(map[string]uint32{"mysql": 110})}
			if got := d.ObserveAnyState(t.Context(), []string{testExe}, "mysql", tc.cmd).State; got != tc.want {
				t.Fatalf("ObserveAnyState = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestObserveAnyState(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			100: {PID: 100, UID: 110, Exe: "/usr/bin/xtrabackup", ExeOK: true, State: "S"},
			200: {PID: 200, UID: 999, Exe: "/usr/bin/mysqldump", ExeOK: true, State: "S"},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"mysql": 110}),
	}

	got := d.ObserveAnyState(t.Context(), []string{"/usr/bin/mysqldump", "/usr/bin/xtrabackup"}, "mysql", nil).State
	if got != StateRunning {
		t.Fatalf("ObserveAnyState = %q, want running", got)
	}
}

// snapshotErrReader serves a partial process table plus the error that made it
// partial, as the daemon's CachingReader does after a failed /proc walk.
type snapshotErrReader struct {
	fakeReader
	err error
}

func (r snapshotErrReader) SnapshotWithError() (map[int]Identity, error) {
	return r.ids, r.err
}

// A guard on a backup process must not read an unreadable table or an
// unresolvable user (NSS outage) as "absent": that would allow a restart
// in the middle of the backup.
func TestObserveAnyStateUnknownWhenUnproven(t *testing.T) {
	backup := Identity{PID: 100, UID: 110, Exe: testExe, ExeOK: true, State: "S"}
	users := fakeUsers(map[string]uint32{"mysql": 110})
	readErr := errors.New("read process identity: permission denied")
	cases := []struct {
		name   string
		reader Reader
		user   string
		want   string
	}{
		{name: "partial table without match", reader: snapshotErrReader{err: readErr}, user: "mysql", want: StateUnknown},
		{name: "partial table with zombie only", reader: snapshotErrReader{fakeReader: fakeReader{ids: map[int]Identity{100: {PID: 100, UID: 110, Exe: testExe, ExeOK: true, State: "Z"}}}, err: readErr}, user: "mysql", want: StateUnknown},
		{name: "partial table with live match", reader: snapshotErrReader{fakeReader: fakeReader{ids: map[int]Identity{100: backup}}, err: readErr}, user: "mysql", want: StateRunning},
		{name: "unresolvable user", reader: fakeReader{ids: map[int]Identity{100: backup}}, user: "ldap-backup", want: StateUnknown},
		{name: "complete table without match", reader: fakeReader{ids: map[int]Identity{}}, user: "mysql", want: StateAbsent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Discoverer{Reader: tc.reader, ResolveUser: users}
			if got := d.ObserveAnyState(t.Context(), []string{testExe}, tc.user, nil).State; got != tc.want {
				t.Fatalf("ObserveAnyState = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStrictMatchPIDRequiresExactExeAndUser(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			100: {PID: 100, UID: 110, Exe: testExe, ExeOK: true, State: "S"},
			101: {PID: 101, UID: 999, Exe: testExe, ExeOK: true, State: "S"},
			102: {PID: 102, UID: 110, Exe: "/opt/sermo-test/other", ExeOK: true, State: "S"},
			103: {PID: 103, UID: 110, ExeOK: false, State: "S"},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"mysql": 110}),
	}
	selectors := []Selector{
		{Name: "pidfile", Type: SelectorPidfile, Paths: []string{"/run/mysqld.pid"}},
		{Name: "cmd-only", Type: SelectorCommandMatch, Cmd: "mysqld"},
		{Name: "exe-only", Type: SelectorCommandMatch, Exe: testExe},
		{Name: "main", Type: SelectorCommandMatch, Exe: testExe, User: "mysql"},
	}

	proc, ok := d.StrictMatchPID(100, selectors)
	if !ok || proc.PID != 100 || proc.Source != SelectorCommandMatch {
		t.Fatalf("StrictMatchPID matched = %+v/%v, want command_match pid 100", proc, ok)
	}
	for _, pid := range []int{101, 102, 103, 999} {
		if proc, ok := d.StrictMatchPID(pid, selectors); ok {
			t.Fatalf("StrictMatchPID(%d) = %+v, want no strict match", pid, proc)
		}
	}
}

func TestStrictMatchPIDIgnoresDelegatedSelectors(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			100: {PID: 100, UID: 110, Exe: testExe, ExeOK: true, State: "S"},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"mysql": 110}),
	}
	delegated := []Selector{{Name: "workload", Type: SelectorCommandMatch, Exe: testExe, User: "mysql", Delegated: true}}

	if proc, ok := d.StrictMatchPID(100, delegated); ok {
		t.Fatalf("StrictMatchPID matched delegated selector: %+v", proc)
	}
}

func TestClaimsPIDNamesOnlySelectorProcesses(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			100: {PID: 100, UID: 110, Exe: testExe, ExeOK: true, State: "S"},
			101: {PID: 101, UID: 110, ExePrev: testExe, State: "S"},
			102: {PID: 102, UID: 110, Exe: "/opt/sermo-test/other", ExeOK: true, State: "S"},
			103: {PID: 103, UID: 999, Exe: testExe, ExeOK: true, State: "S"},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"mysql": 110}),
	}
	selectors := []Selector{
		{Name: "pidfile", Type: SelectorPidfile, Paths: []string{"/run/mysqld.pid"}},
		{Name: "main", Type: SelectorCommandMatch, Exe: testExe, User: "mysql"},
	}
	for pid, want := range map[int]bool{100: true, 101: true, 102: false, 103: false, 999: false} {
		if claimed, known := d.ClaimsPID(pid, selectors); !known || claimed != want {
			t.Errorf("ClaimsPID(%d) = %v/%v, want %v/true", pid, claimed, known, want)
		}
	}
	if _, known := d.ClaimsPID(100, selectors[:1]); known {
		t.Error("a pidfile-only selector set cannot judge identity")
	}
}

func TestClaimsPIDReadsLiveIdentityAfterPidfileChanges(t *testing.T) {
	inner := fakeReader{ids: map[int]Identity{
		100: {PID: 100, UID: 110, Exe: testExe, ExeOK: true},
	}}
	cached := NewCachingReader(inner, time.Minute)
	cached.Snapshot()
	inner.ids[101] = Identity{PID: 101, UID: 110, Exe: testExe, ExeOK: true}
	inner.ids[100] = Identity{PID: 100, UID: 999, Exe: testExe, ExeOK: true}
	d := Discoverer{Reader: cached, ResolveUser: fakeUsers(map[string]uint32{"mysql": 110})}
	selectors := []Selector{{Type: SelectorCommandMatch, Exe: testExe, User: "mysql"}}
	for _, tt := range []struct {
		name string
		pid  int
		want bool
	}{
		{name: "new daemon after snapshot", pid: 101, want: true},
		{name: "recycled pid with different owner", pid: 100},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if claimed, known := d.ClaimsPID(tt.pid, selectors); !known || claimed != tt.want {
				t.Fatalf("ClaimsPID(%d) = %v/%v, want %v/true", tt.pid, claimed, known, tt.want)
			}
		})
	}
}

func TestSelectorHasStrictIdentity(t *testing.T) {
	tests := []struct {
		name     string
		selector Selector
		want     bool
	}{
		{name: "exact exe and user", selector: Selector{Type: SelectorCommandMatch, Exe: testExe, User: "mysql"}, want: true},
		{name: "cmd narrows exact identity", selector: Selector{Type: SelectorCommandMatch, Exe: testExe, User: "mysql", Cmd: "mysqld"}, want: true},
		{name: "command only", selector: Selector{Type: SelectorCommandMatch, Cmd: "mysqld"}},
		{name: "exe only", selector: Selector{Type: SelectorCommandMatch, Exe: testExe}},
		{name: "user only", selector: Selector{Type: SelectorCommandMatch, User: "mysql"}},
		{name: "pidfile with exe and user", selector: Selector{Type: SelectorPidfile, Exe: testExe, User: "mysql"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.selector.HasStrictIdentity(); got != tt.want {
				t.Errorf("HasStrictIdentity() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseSelectors(t *testing.T) {
	tree := map[string]any{
		"pidfile": "/run/x.pid",
		"processes": map[string]any{
			"command": map[string]any{"exe": "/opt/sermo-test/mysqld", "user": "mysql"},
			"user":    map[string]any{"user": "mysql"},
		},
	}
	selectors, warnings := ParseSelectors(tree)
	if len(selectors) != 2 {
		t.Fatalf("selectors = %+v, want 2 valid", selectors)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "requires exe or cmd") {
		t.Fatalf("warnings = %v, want partial selector warning", warnings)
	}
}

func TestParseSelectorsRejectsNonBooleanDelegated(t *testing.T) {
	tree := map[string]any{
		"processes": map[string]any{
			"shim": map[string]any{
				"exe":       "/opt/sermo-test/containerd-shim",
				"user":      "root",
				"delegated": "true",
			},
		},
	}

	selectors, warnings := ParseSelectors(tree)
	if len(selectors) != 0 {
		t.Fatalf("selectors = %+v, want malformed delegated selector dropped", selectors)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "delegated must be a boolean") {
		t.Fatalf("warnings = %v, want delegated boolean warning", warnings)
	}
	diagnostics := ValidateSelectors(tree)
	if len(diagnostics) != 1 || diagnostics[0].String() != warnings[0] {
		t.Fatalf("ValidateSelectors() = %v, want runtime warning %q", diagnostics, warnings[0])
	}
}

func TestParseSelectorsPidfilesByRole(t *testing.T) {
	tree := map[string]any{
		"pidfiles": map[string]any{
			"main": []any{"/run/main.pid", "/run/main-legacy.pid"},
			"side": "/run/side.pid",
		},
		"processes": map[string]any{
			"main": map[string]any{"exe": "/opt/sermo-test/main", "user": "svc"},
			"side": map[string]any{"exe": "/opt/sermo-test/side", "user": "svc"},
		},
	}
	selectors, warnings := ParseSelectors(tree)
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	if len(selectors) != 4 {
		t.Fatalf("selectors = %+v, want 4", selectors)
	}
	if selectors[0].Type != SelectorPidfile || selectors[0].Name != "main" || strings.Join(selectors[0].Paths, ",") != "/run/main.pid,/run/main-legacy.pid" {
		t.Fatalf("first selector = %+v, want main pidfile candidates", selectors[0])
	}
	if selectors[1].Type != SelectorPidfile || selectors[1].Name != "side" || strings.Join(selectors[1].Paths, ",") != "/run/side.pid" {
		t.Fatalf("second selector = %+v, want side pidfile", selectors[1])
	}
}

func TestParseSelectorsCanonicalizesExe(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "mysqld")
	link := filepath.Join(dir, "mysqld-link")
	if err := os.WriteFile(target, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	tree := map[string]any{
		"processes": map[string]any{
			"main": map[string]any{"exe": link},
		},
	}

	selectors, warnings := ParseSelectors(tree)
	if len(warnings) != 0 || len(selectors) != 1 {
		t.Fatalf("selectors=%+v warnings=%v, want one selector", selectors, warnings)
	}
	if selectors[0].exePath != target {
		t.Fatalf("exePath = %q, want %q", selectors[0].exePath, target)
	}
}

func TestMatchesCmdAndGroup(t *testing.T) {
	d := Discoverer{
		ResolveUser:  func(string) (uint32, bool) { return 1000, true },
		ResolveGroup: func(string) (uint32, bool) { return 2000, true },
	}
	id := Identity{PID: 7, UID: 1000, GID: 2000, ExeOK: true, Exe: "/usr/bin/java", Cmdline: []string{"java", "-jar", "/opt/unifi/lib/ace.jar"}}

	// cmd regex matches the joined cmdline; user/group also AND-checked.
	if !d.matches(&Selector{Type: "command_match", Cmd: "unifi", User: "u", Group: "g"}, id, d.ResolveUser) {
		t.Fatal("cmd+user+group selector should match")
	}
	// cmd that does not appear in cmdline must not match.
	if d.matches(&Selector{Type: "command_match", Cmd: "postgres"}, id, d.ResolveUser) {
		t.Fatal("non-matching cmd must not match")
	}
	// group mismatch fails even when cmd matches.
	d2 := Discoverer{ResolveUser: d.ResolveUser, ResolveGroup: func(string) (uint32, bool) { return 9999, true }}
	if d2.matches(&Selector{Type: "command_match", Cmd: "unifi", Group: "g"}, id, d2.ResolveUser) {
		t.Fatal("group mismatch must fail the match")
	}
	// a selector with neither exe nor cmd never matches.
	if d.matches(&Selector{Type: "command_match", User: "u"}, id, d.ResolveUser) {
		t.Fatal("user-only selector must never match")
	}
}

// A delegated process owns everything it spawns: an SSH session owns the user's
// shell and whatever that shell runs, and none of those match a selector of their
// own. Without inheritance the tail of the tree counts as residuals of the stop,
// and a staged restart never reaches its start phase while anyone is logged in.
func TestDiscoverDelegationFlowsDownTheTree(t *testing.T) {
	reader := fakeReader{ids: map[int]Identity{
		10: {PID: 10, PPID: 1, UID: 0, User: "root", Exe: "/opt/sermo-test/sshd", ExeOK: true,
			Cmdline: []string{"sshd:", "/opt/sermo-test/sshd", "-D", "[listener]"}},
		11: {PID: 11, PPID: 10, UID: 0, User: "root", Exe: "/opt/sermo-test/sshd-session", ExeOK: true,
			Cmdline: []string{"sshd-session:", "fran", "[priv]"}},
		12: {PID: 12, PPID: 11, UID: 500, User: "fran", Exe: "/opt/sermo-test/sshd-session", ExeOK: true,
			Cmdline: []string{"sshd-session:", "fran@pts/0"}},
		13: {PID: 13, PPID: 12, UID: 500, User: "fran", Exe: "/bin/bash", ExeOK: true,
			Cmdline: []string{"-bash"}},
	}}
	d := Discoverer{Reader: reader, ResolveUser: fakeUsers(map[string]uint32{"root": 0})}

	procs, warns := d.Discover([]Selector{
		{Name: "main", Type: SelectorCommandMatch, Exe: "/opt/sermo-test/sshd", User: "root"},
		{Name: "session", Type: SelectorCommandMatch, Cmd: `^sshd(-session)?: [^ /]+(@| \[priv\])`, Delegated: true},
	})
	if len(warns) != 0 {
		t.Fatalf("warnings = %v", warns)
	}
	byPID := map[int]Process{}
	for _, proc := range procs {
		byPID[proc.PID] = proc
	}

	listener, ok := byPID[10]
	if !ok {
		t.Fatal("the listener was not discovered")
	}
	if listener.Delegated {
		t.Fatal("the listener must stay signallable; only its sessions are delegated")
	}
	for _, pid := range []int{11, 12, 13} {
		proc, ok := byPID[pid]
		if !ok {
			t.Fatalf("pid %d was not discovered", pid)
		}
		if !proc.Delegated {
			t.Fatalf("pid %d (%v) must inherit delegation from its session", pid, proc.Cmdline)
		}
	}
}

func TestDiscoverWithoutDelegatedSelectorsSkipsDelegationRematch(t *testing.T) {
	reader := fakeReader{ids: map[int]Identity{
		10: {
			PID: 10, PPID: 1, UID: 0, User: "root",
			Exe: "/opt/sermo-test/daemon", ExeOK: true,
		},
	}}
	resolveCalls := 0
	d := Discoverer{
		Reader: reader,
		ResolveUser: func(string) (uint32, bool) {
			resolveCalls++
			return 0, true
		},
	}

	procs, warnings := d.Discover([]Selector{
		{Name: RoleMain, Type: SelectorCommandMatch, Exe: "/opt/sermo-test/daemon", User: "root"},
	})
	if len(warnings) != 0 || len(procs) != 1 {
		t.Fatalf("processes=%+v warnings=%v, want one process", procs, warnings)
	}
	if resolveCalls != 1 {
		t.Fatalf("user resolutions = %d, want 1 without a delegated rematch", resolveCalls)
	}
}

// A package update that replaces a binary without restarting the daemon leaves
// the process with an unresolvable exe, which already makes it unkillable. If
// delegation also stopped recognizing it, the process would be a residual that
// nothing may signal — and every staged stop would end in orphan_processes with
// the service left stopped. Observed in production on libvirt's dnsmasq pair.
func TestDiscoverDelegatesProcessWithReplacedBinary(t *testing.T) {
	const exe = "/opt/sermo-test/dnsmasq"
	reader := fakeReader{ids: map[int]Identity{
		20: {PID: 20, PPID: 1, UID: 0, User: "root", Exe: "/opt/sermo-test/virtnetworkd", ExeOK: true,
			Cmdline: []string{"/opt/sermo-test/virtnetworkd"}},
		21: {PID: 21, PPID: 1, UID: 0, User: "root", ExeOK: false, ExePrev: exe,
			Cmdline: []string{exe, "--conf-file=/var/lib/libvirt/dnsmasq/default.conf"}},
	}}
	d := Discoverer{
		Reader:      reader,
		BackendPIDs: func() []int { return []int{20, 21} },
		ResolveUser: fakeUsers(map[string]uint32{"root": 0}),
	}

	procs, warns := d.Discover([]Selector{
		{Name: "main", Type: SelectorCommandMatch, Exe: "/opt/sermo-test/virtnetworkd", User: "root"},
		{Name: "dnsmasq", Type: SelectorCommandMatch, Exe: exe, Cmd: "/var/lib/libvirt/dnsmasq/", User: "root", Delegated: true},
	})
	if len(warns) != 0 {
		t.Fatalf("warnings = %v", warns)
	}
	byPID := map[int]Process{}
	for _, proc := range procs {
		byPID[proc.PID] = proc
	}

	daemon, ok := byPID[20]
	if !ok {
		t.Fatal("the daemon was not discovered")
	}
	if daemon.Delegated {
		t.Fatal("the daemon itself must stay signallable")
	}
	stale, ok := byPID[21]
	if !ok {
		t.Fatal("the process with the replaced binary was not discovered")
	}
	if stale.ExeOK {
		t.Fatal("this case is only meaningful while the exe stays unresolvable")
	}
	if !stale.Delegated {
		t.Fatal("a delegated selector must still claim its process after the binary was replaced")
	}
}

// libvirt's dnsmasq pair has no unit of its own, so its selector is all that
// finds it: after a package upgrade the network must keep its processes, stay
// delegated, and no non-delegated selector may match on the replaced path.
func TestDiscoverAttributesReplacedBinaryOnlyToDelegatedSelector(t *testing.T) {
	const exe = "/opt/sermo-test/dnsmasq"
	reader := fakeReader{ids: map[int]Identity{
		21: {PID: 21, PPID: 1, UID: 0, User: "root", ExeOK: false, ExePrev: exe,
			Cmdline: []string{exe, "--conf-file=/var/lib/libvirt/dnsmasq/default.conf"}},
	}}
	d := Discoverer{Reader: reader, ResolveUser: fakeUsers(map[string]uint32{"root": 0})}
	selector := Selector{Name: "dnsmasq", Type: SelectorCommandMatch, Exe: exe, Cmd: "/var/lib/libvirt/dnsmasq/default", User: "root"}

	if procs, _ := d.Discover([]Selector{selector}); len(procs) != 0 {
		t.Fatalf("a non-delegated selector must not match a replaced binary: %+v", procs)
	}

	selector.Delegated = true
	procs, warns := d.Discover([]Selector{selector})
	if len(warns) != 0 {
		t.Fatalf("warnings = %v", warns)
	}
	if len(procs) != 1 || procs[0].PID != 21 || !procs[0].Delegated || procs[0].ExePrev != exe {
		t.Fatalf("procs = %+v, want pid 21 delegated with its previous path", procs)
	}
	if procs[0].signalExecutable() != "" {
		t.Fatal("a replaced binary without kernel-file proof must not be signallable")
	}

	selector.Cmd = "/var/lib/libvirt/dnsmasq/other"
	if procs, _ := d.Discover([]Selector{selector}); len(procs) != 0 {
		t.Fatalf("the rest of the selector must still narrow: %+v", procs)
	}
}

// Discovery warnings split into proven absences (safe to operate on) and
// genuine uncertainty (must block operations); the producer suffixes and the
// classifier must agree.
func TestUncertainWarningsDropsProvenAbsences(t *testing.T) {
	warnings := []string{
		`pidfile "/run/x.pid" (pidfile) is absent`,
		`pidfile "/run/y.pid" (pidfile) references pid 42 which is not running`,
		`pidfile "/run/e.pid" (pidfile) is empty`,
		`pidfile "/run/z.pid" (pidfile): read pidfile /run/z.pid: permission denied`,
	}
	got := UncertainWarnings(warnings)
	if len(got) != 1 || got[0] != warnings[3] {
		t.Fatalf("UncertainWarnings = %v, want only the unreadable pidfile", got)
	}
}

// The producer really emits the stable absence suffix for a missing pidfile,
// so the classifier can never drift from it.
func TestAbsentPidfileWarningCarriesTheStableSuffix(t *testing.T) {
	d := NewDiscovererWithUserLookup(nil)
	_, warnings := d.Discover([]Selector{{Type: SelectorPidfile, Name: "pidfile", Paths: []string{"/nonexistent/dir/x.pid"}}})
	if len(warnings) != 1 || !strings.HasSuffix(warnings[0], " is absent") {
		t.Fatalf("warnings = %v, want one warning with the absence suffix", warnings)
	}
	if len(UncertainWarnings(warnings)) != 0 {
		t.Fatalf("a missing pidfile must classify as proven absence: %v", warnings)
	}
}

func TestDiscoverAttributedInstanceExcludesSharedExecutable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend []int
		pidfile string
		want    []int
	}{
		{name: "backend", backend: []int{100, 102}, want: []int{100, 101, 102}},
		{name: "pidfile", pidfile: "100", want: []int{100, 101}},
		{name: "dead backend falls back", backend: []int{999}, want: []int{100, 101, 200, 201}},
		{name: "dead pidfile falls back", pidfile: "999", want: []int{100, 101, 200, 201}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Discoverer{
				Reader: fakeReader{ids: map[int]Identity{
					100: {PID: 100, PPID: 1, UID: 0, Exe: testExe, ExeOK: true},
					101: {PID: 101, PPID: 100, UID: 33, Exe: testExe, ExeOK: true},
					102: {PID: 102, PPID: 1, UID: 33, Exe: "/opt/sermo-test/helper", ExeOK: true},
					200: {PID: 200, PPID: 1, UID: 0, Exe: testExe, ExeOK: true},
					201: {PID: 201, PPID: 200, UID: 33, Exe: testExe, ExeOK: true},
					300: {PID: 300, PPID: 1, UID: 0, ExePrev: testExe},
				}},
				ResolveUser: fakeUsers(map[string]uint32{"root": 0, "www-data": 33}),
				BackendPIDs: func() []int { return tc.backend },
			}
			selectors := []Selector{
				{Name: "master", Type: SelectorCommandMatch, Exe: testExe, User: "root"},
				{Name: "workers", Type: SelectorCommandMatch, Exe: testExe, User: "www-data"},
			}
			if tc.pidfile != "" {
				path := filepath.Join(t.TempDir(), "instance.pid")
				if err := os.WriteFile(path, []byte(tc.pidfile), 0o600); err != nil {
					t.Fatal(err)
				}
				selectors = append(selectors, Selector{Name: "main", Type: SelectorPidfile, Paths: []string{path}})
			}
			procs, _ := d.Discover(selectors)
			if got := pidsOf(procs); !slices.Equal(got, tc.want) {
				t.Fatalf("instance pids = %v, want %v", got, tc.want)
			}
			if len(tc.want) < 4 && len(d.StaleBinariesIn(procs, selectors)) != 0 {
				t.Fatal("another instance's replaced executable must not require this instance to restart")
			}
			for _, proc := range procs {
				if proc.PID == 101 && proc.Role != "workers" {
					t.Fatalf("owned worker lost its selector role: %+v", proc)
				}
				if proc.PID == 102 && !proc.Stray {
					t.Fatalf("unclaimed cgroup member must remain visible as a stray: %+v", proc)
				}
			}
		})
	}
}

func TestObserveAnyStateLiveMatchWinsOverZombies(t *testing.T) {
	for _, tc := range []struct {
		name string
		live Identity
		want string
	}{
		{name: "matching live process", live: Identity{PID: 101, UID: 110, Exe: testExe, ExeOK: true, State: "S"}, want: StateRunning},
		{name: "wrong live owner", live: Identity{PID: 101, UID: 999, Exe: testExe, ExeOK: true, State: "S"}, want: StateZombie},
		{name: "unresolved live executable", live: Identity{PID: 101, UID: 110, Exe: testExe, State: "S"}, want: StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Discoverer{Reader: fakeReader{ids: map[int]Identity{
				100: {PID: 100, UID: 110, Exe: testExe, ExeOK: true, State: ProcStateZombie},
				101: tc.live,
			}}, ResolveUser: fakeUsers(map[string]uint32{"mysql": 110})}
			for range 20 {
				if got := d.ObserveAnyState(t.Context(), []string{testExe}, "mysql", nil).State; got != tc.want {
					t.Fatalf("state = %q, want %q", got, tc.want)
				}
			}
		})
	}
}

func TestPidfileCandidatesPreserveUncertainty(t *testing.T) {
	dir := t.TempDir()
	unreadable := filepath.Join(dir, "loop.pid")
	if err := os.Symlink(unreadable, unreadable); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.pid")
	dead := filepath.Join(dir, "dead.pid")
	if err := os.WriteFile(dead, []byte("999"), 0o600); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, "live.pid")
	if err := os.WriteFile(live, []byte("100"), 0o600); err != nil {
		t.Fatal(err)
	}
	// rpc.statd leaves its pidfile empty when rpcbind refuses its registration.
	empty := filepath.Join(dir, "empty.pid")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		paths   []string
		backend []int
		known   bool
	}{
		{"error then missing", []string{unreadable, missing}, nil, false},
		{"error then dead", []string{unreadable, dead}, nil, false},
		{"missing then error", []string{missing, unreadable}, nil, false},
		{"all absent", []string{missing, dead}, nil, true},
		{"empty is absent", []string{empty}, nil, true},
		{"empty then error", []string{empty, unreadable}, nil, false},
		{"live fallback", []string{unreadable, live}, nil, true},
		{"backend evidence", []string{unreadable, missing}, []int{100}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Discoverer{Reader: fakeReader{ids: map[int]Identity{100: {PID: 100, Exe: testExe, ExeOK: true}}}, ResolveUser: fakeUsers(map[string]uint32{"root": 0}), BackendPIDs: func() []int { return tc.backend }}
			out, err := d.Observe([]Selector{{Name: "pidfile", Type: SelectorPidfile, Paths: tc.paths}, {Name: RoleMain, Type: SelectorCommandMatch, Exe: "/opt/other", User: "root"}})
			if (err == nil) != tc.known || out.AbsenceKnown != tc.known {
				t.Fatalf("observation=%+v error=%v, want known=%v", out, err, tc.known)
			}
			if !tc.known && len(UncertainWarnings(out.Warnings)) == 0 {
				t.Fatal("lost unreadable pidfile warning")
			}
		})
	}
}

// A numeric UID written without quotes is a YAML integer; validation reads it
// as a user, so the selector must keep it.
func TestParseSelectorsKeepsANumericUser(t *testing.T) {
	selectors, warnings := ParseSelectors(map[string]any{
		"processes": map[string]any{"main": map[string]any{"exe": "/usr/sbin/x", "user": 1000}},
	})
	if len(warnings) != 0 || len(selectors) != 1 || selectors[0].User != "1000" {
		t.Fatalf("selectors = %+v warnings = %v, want user 1000", selectors, warnings)
	}
}

// A field dropped here leaves a selector that matches more processes than the
// one written, so every scalar must reach it and anything else must be reported.
func TestParseSelectorsNeverDropsAField(t *testing.T) {
	selectors, warnings := ParseSelectors(map[string]any{
		"processes": map[string]any{"main": map[string]any{"exe": "/usr/sbin/x", "cmd": 8080, "group": 1000}},
	})
	if len(warnings) != 0 || len(selectors) != 1 || selectors[0].Cmd != "8080" || selectors[0].Group != "1000" {
		t.Fatalf("selectors = %+v warnings = %v, want cmd 8080 and group 1000", selectors, warnings)
	}

	for _, key := range []string{SelectorKeyExe, SelectorKeyCmd, SelectorKeyUser, SelectorKeyGroup} {
		entry := map[string]any{SelectorKeyExe: "/usr/sbin/x", SelectorKeyCmd: "x"}
		entry[key] = []any{"a", "b"}
		tree := map[string]any{"processes": map[string]any{"main": entry}}
		selectors, warnings := ParseSelectors(tree)
		if len(selectors) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "processes.main."+key+" must be a string") {
			t.Errorf("list %s: selectors = %+v warnings = %v, want it reported", key, selectors, warnings)
		}
		if got := ValidateSelectors(tree); len(got) != 1 {
			t.Errorf("list %s: ValidateSelectors = %v, want it reported", key, got)
		}
	}
}

func TestDescendantsPreservesBreadthFirstOrderAcrossCycles(t *testing.T) {
	t.Parallel()
	children := map[int][]int{1: {2, 4}, 2: {3}, 3: {1}, 4: {5}, 5: {6}}
	seeds := []int{1, 4, 99}
	got := descendants(children, seeds[:2])
	if !slices.Equal(got, []int{2, 5, 3, 6}) || seeds[2] != 99 {
		t.Fatalf("descendants = %v, seed storage = %v", got, seeds)
	}
}
