package app

import (
	"testing"
	"time"

	"sermo/internal/process"
)

func TestProcWatchCgroupExcludesManagedProcesses(t *testing.T) {
	match := ProcMatch{Name: "/usr/bin/worker", Cgroup: "/user.slice"}
	for _, tc := range []struct {
		group          string
		matched, known bool
	}{
		{"0::/user.slice/user-1000.slice/session.scope", true, true},
		{"0::/user.slice", true, true},
		{"0::/system.slice/worker.service", false, true},
		{"0::/user.slice-other/session.scope", false, true},
		{"", false, false},
		{"1:name=systemd:/user.slice/session.scope", false, false},
	} {
		id := process.Identity{PID: 42, Exe: match.Name, ExeOK: true, Cgroup: tc.group}
		got, known := procMatchesWithLookup(match, id, nil)
		if got != tc.matched || known != tc.known {
			t.Errorf("group %q = %v, %v; want %v, %v", tc.group, got, known, tc.matched, tc.known)
		}
	}
	host := serviceOwnershipReader{42: {PID: 42, Exe: match.Name, ExeOK: true, Cgroup: "0::/user.slice/session.scope"}}
	sampler := osProcSampler{host: host, counters: fakeProcCounters{}}
	w := procWatcher{match: match, resampler: sampler}
	if _, ok := w.matchingProcess(42); !ok {
		t.Fatal("eligible process not found")
	}
	id := host[42]
	id.Cgroup = "0::/system.slice/worker.service"
	host[42] = id
	if _, ok := w.matchingProcess(42); ok {
		t.Fatal("moved process retained kill eligibility")
	}
	id.Cgroup = ""
	host[42] = id
	if _, ok := sampler.Sample(match); ok {
		t.Fatal("unreadable group reported an empty healthy sample")
	}
}

func TestProcWatchCgroupBuilder(t *testing.T) {
	entry := map[string]any{"then": map[string]any{"hook": map[string]any{"command": []any{"/bin/report"}}}}
	check := map[string]any{"type": "process", "name": "worker", "for": "10m", "cgroup": "/user.slice"}
	watch, warning := buildProcWatch("workers", entry, check, Deps{}, time.Second)
	if watch == nil || warning != "" {
		t.Fatalf("build = %v, %s", watch, warning)
	}
	if got := watch.edges.(*procWatcher).match.Cgroup; got != "/user.slice" {
		t.Fatalf("cgroup = %q", got)
	}
	check["cgroup"] = "user.slice"
	if watch, warning := buildProcWatch("workers", entry, check, Deps{}, time.Second); watch != nil || warning == "" {
		t.Fatal("invalid cgroup accepted")
	}
	check["cgroup"] = "/user.slice"
	entry["then"] = map[string]any{"kill": map[string]any{"signal": "TERM"}}
	if watch, warning := buildProcWatch("workers", entry, check, Deps{}, time.Second); watch != nil || warning == "" {
		t.Fatal("cgroup granted signal authority without exact exe and user")
	}
}

// A numeric UID written without quotes must not widen the watch to every user
// nor drop a then.kill watch that validation accepted.
func TestProcessWatchKeepsANumericUser(t *testing.T) {
	for name, then := range map[string]map[string]any{
		"hook": {"hook": map[string]any{"command": []any{"/bin/true"}}},
		"kill": {"kill": map[string]any{"signal": "TERM"}},
	} {
		entry := map[string]any{
			"check": map[string]any{"type": "process", "name": "/usr/bin/worker", "user": 1000, "for": "5m"},
			"then":  then,
		}
		watches, warnings := BuildWatches(cfgWithWatches(map[string]any{"w": entry}), Deps{}, time.Minute)
		if len(watches) != 1 || len(warnings) != 0 {
			t.Fatalf("%s: built %d watches, warnings %v", name, len(watches), warnings)
		}
		if got := watches[0].edges.(*procWatcher).match.User; got != "1000" {
			t.Fatalf("%s: user = %q, want 1000", name, got)
		}
	}
}
