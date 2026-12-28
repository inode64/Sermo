package process

import (
	"slices"
	"testing"

	"sermo/internal/servicemgr"
)

// staleSelector is the shape a catalog service declares: processes.<name>.exe
// plus a user, the combination that stops matching when a package upgrade
// replaces the binary underneath a running process.
func staleSelector(name, exe, user string) Selector {
	return Selector{Name: name, Type: SelectorCommandMatch, Exe: exe, User: user}
}

// TestDeletedExeNeverMatches pins the safety invariant documented in
// docs/safety.md: a process whose binary was replaced resolves no exe, so it
// matches no current-executable selector. The previous path alone must never
// authorize signaling; verified cleanup uses separate file evidence.
func TestDeletedExeNeverMatches(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			10: {PID: 10, UID: 0, ExeOK: false, ExePrev: "/usr/bin/ovs-vswitchd"},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"root": 0}),
	}
	sel := staleSelector("main", "/usr/bin/ovs-vswitchd", "root")

	procs, _ := d.Discover([]Selector{sel})
	if len(procs) != 0 {
		t.Fatalf("deleted-exe process must not be discovered, got %v", pidsOf(procs))
	}
	if d.matches(&sel, fakeReaderIdentity(d, 10), d.resolveUser()) {
		t.Fatal("matches() must stay false for a deleted exe")
	}
}

// A watch can name a process the service does not attribute. ReplacedAny explains
// its absent reading; it must stay exact on path and user and skip the dead.
func TestReplacedAnyNamesOnlyLiveMatchingProcesses(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			10: {PID: 10, UID: 0, ExePrev: "/usr/bin/nmbd"},
			11: {PID: 11, UID: 0, ExePrev: "/usr/bin/smbd"},
			12: {PID: 12, UID: 33, ExePrev: "/usr/bin/rpc.mountd"},
			13: {PID: 13, UID: 0, ExePrev: "/usr/bin/winbindd", State: ProcStateZombie},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"root": 0, "www": 33}),
	}
	if got := d.ReplacedAny([]string{"/usr/bin/nmbd"}, "root"); !slices.Equal(got, []string{"/usr/bin/nmbd"}) {
		t.Fatalf("replaced = %v, want nmbd", got)
	}
	for _, tc := range []struct{ exe, user string }{
		{"/usr/bin/absent", "root"},
		{"/usr/bin/rpc.mountd", "root"},
		{"/usr/bin/winbindd", "root"},
		{"", "root"},
	} {
		if got := d.ReplacedAny([]string{tc.exe}, tc.user); len(got) != 0 {
			t.Fatalf("%s as %s: replaced = %v, want none", tc.exe, tc.user, got)
		}
	}
}

// TestStaleBinariesReportsDiscoveryMiss covers the OpenRC shape seen on
// 192.0.2.131: no backend MainPID, an exe-only selector, and a replaced
// binary. Discovery finds nothing at all, which today reaches the operator as
// an unexplained "no processes" gap.
func TestStaleBinariesReportsDiscoveryMiss(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			1928: {PID: 1928, UID: 0, ExeOK: false, ExePrev: "/usr/bin/ovs-vswitchd", ExeReplaced: 1700},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"root": 0}),
	}

	stale := d.StaleBinaries([]Selector{staleSelector("main", "/usr/bin/ovs-vswitchd", "root")})
	if len(stale) != 1 {
		t.Fatalf("want 1 stale binary, got %d (%v)", len(stale), stale)
	}
	got := stale[0]
	if got.PID != 1928 || got.Path != "/usr/bin/ovs-vswitchd" {
		t.Fatalf("unexpected report: %+v", got)
	}
}

// TestStaleBinariesReportsAttributed covers the systemd shape seen on
// 192.0.2.136: the backend supplies the PID, so the process is attributed
// normally and the replaced binary is today completely silent.
func TestStaleBinariesReportsAttributed(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			2915: {PID: 2915, UID: 0, ExeOK: false, ExePrev: "/usr/bin/rpc.mountd"},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"root": 0}),
		BackendPIDs: func() []int { return []int{2915} },
	}

	stale := d.StaleBinaries(nil)
	if len(stale) != 1 {
		t.Fatalf("want 1 stale binary, got %d (%v)", len(stale), stale)
	}
	if stale[0].Path != "/usr/bin/rpc.mountd" {
		t.Fatalf("want the replaced path, got %q", stale[0].Path)
	}
}

func TestStaleBinariesBackendAttributionExcludesForeignDeletedSelectorMatch(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			10: {PID: 10, UID: 301, Exe: "/usr/bin/squid", ExeOK: true},
			20: {PID: 20, UID: 301, ExeOK: false, ExePrev: "/usr/libexec/squid/pinger"},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"squid": 301}),
		BackendPIDs: func() []int { return []int{10} },
	}

	selectors := []Selector{staleSelector("pinger", "/usr/libexec/squid/pinger", "squid")}
	if stale := d.StaleBinaries(selectors); len(stale) != 0 {
		t.Fatalf("foreign deleted selector match must not override backend attribution, got %v", stale)
	}
}

// Two instances share one binary. The stopped one has nothing to restart: the
// replaced process sits in the group of the other. Without a group to read
// (OpenRC without cgroups) the executable is the only evidence and stands.
func TestStaleBinariesLeavesAnotherUnitsProcess(t *testing.T) {
	for _, tc := range []struct {
		name, cgroup string
		want         int
	}{
		{name: "another instance", cgroup: "0::/system.slice/redis-b.service"},
		{name: "own unit", cgroup: "0::/system.slice/redis-a.service", want: 1},
		{name: "no control group", want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Discoverer{
				Reader: fakeReader{ids: map[int]Identity{
					20: {PID: 20, UID: 0, ExePrev: "/usr/bin/redis-server", Cgroup: tc.cgroup},
				}},
				ResolveUser:      fakeUsers(map[string]uint32{"root": 0}),
				ProcessOwnership: func(id Identity) (bool, bool) { return servicemgr.CgroupOwnership(id.Cgroup, "redis-a.service") },
			}
			stale := d.StaleBinaries([]Selector{staleSelector("main", "/usr/bin/redis-server", "root")})
			if len(stale) != tc.want {
				t.Fatalf("stale binaries = %v, want %d", stale, tc.want)
			}
		})
	}
}

func TestStaleBinariesReportsDeletedBackendMember(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			10: {PID: 10, UID: 301, Exe: "/usr/bin/squid", ExeOK: true},
			20: {PID: 20, UID: 301, ExeOK: false, ExePrev: "/usr/libexec/squid/pinger", ExeReplaced: 1700},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"squid": 301}),
		BackendPIDs: func() []int { return []int{10, 20} },
	}

	selectors := []Selector{staleSelector("pinger", "/usr/libexec/squid/pinger", "squid")}
	stale := d.StaleBinaries(selectors)
	if len(stale) != 1 || stale[0].PID != 20 || stale[0].Path != "/usr/libexec/squid/pinger" || stale[0].Replaced != 1700 {
		t.Fatalf("deleted cgroup member must remain visible, got %v", stale)
	}
}

// TestStaleBinariesIgnoresHealthyAndForeign keeps the report scoped: a live
// binary is not stale, and a deleted binary belonging to some other program is
// not this service's problem.
func TestStaleBinariesIgnoresHealthyAndForeign(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			1: {PID: 1, UID: 0, Exe: "/usr/bin/ovs-vswitchd", ExeOK: true},
			2: {PID: 2, UID: 0, ExeOK: false, ExePrev: "/usr/bin/unrelated"},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"root": 0}),
	}

	if stale := d.StaleBinaries([]Selector{staleSelector("main", "/usr/bin/ovs-vswitchd", "root")}); len(stale) != 0 {
		t.Fatalf("want no stale binaries, got %v", stale)
	}
}

// TestStaleBinariesHonoursUserSelector proves the deleted-exe path reuses the
// same non-exe matching rules, so it cannot report a process owned by someone
// the selector excludes.
func TestStaleBinariesHonoursUserSelector(t *testing.T) {
	d := Discoverer{
		Reader: fakeReader{ids: map[int]Identity{
			7: {PID: 7, UID: 1000, ExeOK: false, ExePrev: "/usr/bin/ovs-vswitchd"},
		}},
		ResolveUser: fakeUsers(map[string]uint32{"root": 0}),
	}

	if stale := d.StaleBinaries([]Selector{staleSelector("main", "/usr/bin/ovs-vswitchd", "root")}); len(stale) != 0 {
		t.Fatalf("selector user must still apply, got %v", stale)
	}
}

func fakeReaderIdentity(d Discoverer, pid int) Identity {
	id, _ := d.reader().Identity(pid)
	return id
}
