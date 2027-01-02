package app

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/control"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/operation"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
)

// A filterless process_count inside a service must count what discovery
// attributes to that service, never the whole host: with selectors that match
// nothing (a crashed service whose binary is gone), the count is zero even
// though the host is full of processes. Host scope here once turned "fcron has
// active jobs" into 362 and latched its own block action.
func TestServiceScopedProcessCountNeverCountsTheHost(t *testing.T) {
	tree := map[string]any{
		"processes": map[string]any{
			"main": map[string]any{"exe": "/nonexistent/uninstalled-daemon", "user": "root"},
		},
	}
	// A host full of unrelated processes, none of them the service's.
	host := serviceOwnershipReader{}
	for pid := 100; pid < 110; pid++ {
		host[pid] = process.Identity{PID: pid, PPID: 1, StartTicks: uint64(pid), StartTicksOK: true, Exe: "/usr/bin/other", ExeOK: true}
	}
	runtime := BuildServiceRuntime(t.Context(), ServiceRuntimeConfig{
		Service: "gone", Unit: "gone", Tree: tree,
		Deps: Deps{
			Backend: servicemgr.BackendOpenRC, Manager: fakeManager{}, Runtime: t.TempDir(),
			ProcReader: host, ExecxRunner: &execxtest.Runner{},
		},
	})
	scoped := runtime.CheckDeps.ProcessCount
	if got, known := scoped("", "", ""); got != 0 || !known {
		t.Fatalf("scoped filterless count = %d, known = %v, want a known 0 (selectors match nothing)", got, known)
	}
	// The host-wide count the old wiring used is emphatically not zero.
	if got, _ := (process.Discoverer{Reader: host}).CountMatching("", "", ""); got != len(host) {
		t.Fatalf("sanity: host-wide count = %d, want %d", got, len(host))
	}
}

func TestBuildServiceRuntimeDetectsInitProcInfoOnce(t *testing.T) {
	runner := &countingDetectRunner{}
	BuildServiceRuntime(t.Context(), ServiceRuntimeConfig{
		Service: "web", Unit: "web.service", Tree: map[string]any{},
		Deps: Deps{
			Backend: servicemgr.BackendSystemd, Manager: fakeManager{}, Runtime: t.TempDir(),
			ExecxRunner: runner, BackendPIDs: func() []int { return []int{1} },
		},
	})
	if runner.detectCalls != 1 {
		t.Fatalf("init definition queries = %d, want one", runner.detectCalls)
	}
}

type countingDetectRunner struct {
	detectCalls int
}

func (r *countingDetectRunner) Run(_ context.Context, _ string, args ...string) (execx.Result, error) {
	if strings.Contains(strings.Join(args, " "), "PIDFile") {
		r.detectCalls++
		return execx.Result{Stdout: "Type=forking\nPIDFile=/run/web.pid\n"}, nil
	}
	return execx.Result{}, nil
}

func TestServiceBackendPIDsUsesOnlyResolvedProviders(t *testing.T) {
	explicit := func() []int { return []int{42} }
	tests := []struct {
		name       string
		backend    servicemgr.Backend
		configured func() []int
		wantNil    bool
		wantPID    int
	}{
		{name: "systemd derives", backend: servicemgr.BackendSystemd},
		{name: "openrc derives", backend: servicemgr.BackendOpenRC},
		{name: "docker without provider", backend: servicemgr.BackendDocker, wantNil: true},
		{name: "libvirt without provider", backend: servicemgr.BackendLibvirt, wantNil: true},
		{name: "explicit controlled provider wins", backend: servicemgr.BackendDocker, configured: explicit, wantPID: 42},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ServiceBackendPIDs(t.Context(), tc.backend, "svc", tc.configured, &execxtest.Runner{})
			if tc.wantNil {
				if got != nil {
					t.Fatal("ServiceBackendPIDs() is non-nil")
				}
				return
			}
			if got == nil {
				t.Fatal("ServiceBackendPIDs() is nil")
			}
			if tc.wantPID > 0 {
				pids, err := got()
				if err != nil || len(pids) != 1 || pids[0] != tc.wantPID {
					t.Fatalf("ServiceBackendPIDs() = %v, %v, want [%d]", pids, err, tc.wantPID)
				}
			}
		})
	}
}

func TestServiceActiveAfterPostflightFailureUsesBoundedFreshStatus(t *testing.T) {
	statusCalls := 0
	active := ServiceActiveAfterPostflightFailure(t.Context(), "start", operation.Result{
		Status: operation.ResultPostflightFailed,
	}, nil, func(ctx context.Context) (servicemgr.Status, error) {
		statusCalls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > serviceOperationQueryTimeout {
			t.Fatal("status query is not bounded by the canonical timeout")
		}
		return servicemgr.StatusActive, nil
	})
	if !active || statusCalls != 1 {
		t.Fatalf("active = %t, status calls = %d; want true and one fresh query", active, statusCalls)
	}

	active = ServiceActiveAfterPostflightFailure(t.Context(), "stop", operation.Result{
		Status: operation.ResultPostflightFailed,
	}, nil, func(context.Context) (servicemgr.Status, error) {
		statusCalls++
		return servicemgr.StatusActive, nil
	})
	if active || statusCalls != 1 {
		t.Fatalf("stop active = %t, status calls = %d; want false without another query", active, statusCalls)
	}
}

type reloadDeadlineManager struct {
	fakeManager
	hadDeadline bool
}

func (m *reloadDeadlineManager) SupportsReload(ctx context.Context, _ string) (bool, error) {
	_, m.hadDeadline = ctx.Deadline()
	return true, nil
}

func TestServiceReloadSupportedUsesBoundedQuery(t *testing.T) {
	manager := &reloadDeadlineManager{}
	supported, err := ServiceReloadSupported(t.Context(), nil, manager, "web.service")
	if err != nil || !supported {
		t.Fatalf("ServiceReloadSupported() = %t, %v; want true, nil", supported, err)
	}
	if !manager.hadDeadline {
		t.Fatal("reload capability query had no deadline")
	}
}

type pidfileClaimReader map[int]process.Identity

func (r pidfileClaimReader) PIDs() ([]int, error) { return nil, nil }

func (r pidfileClaimReader) Identity(pid int) (process.Identity, bool) {
	id, ok := r[pid]
	return id, ok
}

func TestPidfileClaimUsesSelectorsThenBackendPIDs(t *testing.T) {
	const exe = "/opt/sermo-test/daemon"
	discoverer := process.Discoverer{
		Reader: pidfileClaimReader{
			10: {PID: 10, UID: 0, Exe: exe, ExeOK: true, State: "S"},
			11: {PID: 11, UID: 0, Exe: "/bin/sh", ExeOK: true, State: "S"},
			12: {PID: 12, UID: 0, Exe: "/usr/bin/unrelated", ExeOK: true, State: "S"},
		},
		ResolveUser: func(string) (uint32, bool) { return 0, true },
	}
	selectors := []process.Selector{{Name: "main", Type: process.SelectorCommandMatch, Exe: exe, User: "root"}}
	claim := pidfileClaim(discoverer, selectors, func() ([]int, error) { return []int{10, 11}, nil })
	for pid, want := range map[int]bool{10: true, 11: true, 12: false} {
		if claimed, known := claim(pid); !known || claimed != want {
			t.Errorf("claim(%d) = %v/%v, want %v/true", pid, claimed, known, want)
		}
	}
	if _, known := pidfileClaim(discoverer, nil, nil)(12); known {
		t.Error("a service without executable selectors cannot judge pidfile identity")
	}
}

// A pidfile check accepts systemd's live PIDs unless the unit is Type=forking:
// only then does systemd need the PIDFile= to find the main PID, so its absence
// while active is a fault. Loki's Type=simple unit names a file nothing writes.
// A query systemd left unanswered at start proves no such binding.
func TestBuildServiceRuntimePidfileFallbackFollowsUnitType(t *testing.T) {
	tree := map[string]any{
		"processes": map[string]any{"main": map[string]any{"exe": "/usr/bin/loki", "user": "loki"}},
	}
	for _, tc := range []struct {
		unitType     string
		err          error
		wantFallback bool
	}{
		{unitType: "simple", wantFallback: true},
		{unitType: "forking", wantFallback: false},
		{unitType: "unanswered", err: context.DeadlineExceeded, wantFallback: true},
	} {
		t.Run(tc.unitType, func(t *testing.T) {
			const line = "systemctl show -p PIDFile,Type,ExecStart -- loki.service"
			runner := &execxtest.Runner{
				ByLine: map[string]execx.Result{line: {Stdout: "Type=" + tc.unitType + "\nPIDFile=/run/loki.pid\n"}},
				Errs:   map[string]error{line: tc.err},
			}
			rt := BuildServiceRuntime(t.Context(), ServiceRuntimeConfig{
				Service: "loki", Unit: "loki.service", Tree: tree,
				Deps: Deps{
					Backend: servicemgr.BackendSystemd, Manager: fakeManager{}, Runtime: t.TempDir(),
					ExecxRunner: runner, BackendPIDs: func() []int { return []int{4242} },
				},
			})
			for name, fallback := range map[string]func() ([]int, error){
				"cached": rt.CheckDeps.PidfileFallbackPIDs, "fresh": rt.CheckDeps.PidfileFreshPIDs,
			} {
				if (fallback != nil) != tc.wantFallback {
					t.Fatalf("%s pidfile fallback present = %v, want %v", name, fallback != nil, tc.wantFallback)
				}
				if fallback == nil {
					continue
				}
				if pids, err := fallback(); err != nil || len(pids) != 1 || pids[0] != 4242 {
					t.Fatalf("%s fallback() = %v, %v; want [4242]", name, pids, err)
				}
			}
		})
	}
}

// The pidfile check of a daemon its socket unit has not started yet, run through
// the built runtime: once woken, its PID must not come from the cached answer
// taken while it slept.
func TestBuildServiceRuntimeJudgesNoPidfileOfASleepingService(t *testing.T) {
	const mainPID = "systemctl show -p MainPID,ControlGroup --all -- acpid.service"
	runner := &execxtest.Runner{ByLine: map[string]execx.Result{
		"systemctl show -p PIDFile,Type,ExecStart -- acpid.service": {Stdout: "Type=simple\nPIDFile=\n"},
		"systemctl show -p TriggeredBy --value -- acpid.service":    {Stdout: "acpid.socket acpid.path\n"},
		"systemctl is-active -- acpid.socket acpid.path":            {Stdout: "active\nactive\n"},
		"systemctl is-active -- acpid.service":                      {Stdout: "inactive\n", ExitCode: 3},
		mainPID:                                                     {Stdout: "MainPID=0\nControlGroup=\n"},
	}}
	tree := map[string]any{"checks": map[string]any{
		"pidfile": map[string]any{"type": "pidfile", "path": filepath.Join(t.TempDir(), "acpid.pid")},
	}}
	rt := BuildServiceRuntime(t.Context(), ServiceRuntimeConfig{
		Service: "acpid", Unit: "acpid.service", Tree: tree,
		Deps: Deps{
			Backend: servicemgr.BackendSystemd, Manager: fakeManager{}, Runtime: t.TempDir(), ExecxRunner: runner,
			Targets: control.NewTargetCache(), SystemFreshness: time.Hour,
		},
	})
	built, warnings := checks.Build(tree["checks"].(map[string]any), rt.CheckDeps)
	if len(built) != 1 || len(warnings) != 0 {
		t.Fatalf("built %d checks, warnings %v", len(built), warnings)
	}
	if res := built[0].Check.Run(t.Context()); !res.OK || !res.Skipped {
		t.Fatalf("asleep: %+v, want skipped", res)
	}
	runner.ByLine["systemctl is-active -- acpid.service"] = execx.Result{Stdout: "active\n"}
	runner.ByLine[mainPID] = execx.Result{Stdout: "MainPID=" + strconv.Itoa(os.Getpid()) + "\nControlGroup=\n"}
	if res := built[0].Check.Run(t.Context()); !res.OK || res.Skipped {
		t.Fatalf("woken: %+v, want the daemon's fresh PID accepted", res)
	}
}

// The worker and web runtimes of one unit share its backend PID query within
// SystemFreshness; an operation's observation still queries the backend live.
func TestBuildServiceRuntimeSharesBackendPIDsPerUnit(t *testing.T) {
	runner := &countingMainPIDRunner{}
	host := serviceOwnershipReader{
		700: {PID: 700, PPID: 1, StartTicks: 700, StartTicksOK: true, Exe: "/usr/sbin/nginx", ExeOK: true},
	}
	deps := Deps{
		Backend: servicemgr.BackendSystemd, Manager: fakeManager{}, Runtime: t.TempDir(),
		ProcReader: host, ExecxRunner: runner, Targets: control.NewTargetCache(), SystemFreshness: time.Hour,
	}
	build := func() ServiceRuntime {
		return BuildServiceRuntime(t.Context(), ServiceRuntimeConfig{Service: "web", Unit: "nginx.service", Tree: map[string]any{}, Deps: deps})
	}
	worker, web := build(), build()
	worker.Discoverer.Discover(worker.Selectors)
	web.Discoverer.Discover(web.Selectors)
	if runner.mainPIDCalls != 1 {
		t.Fatalf("MainPID queries = %d, want one shared by both runtimes", runner.mainPIDCalls)
	}
	if _, err := web.Discoverer.Observe(web.Selectors); err != nil {
		t.Fatal(err)
	}
	if runner.mainPIDCalls != 2 {
		t.Fatalf("MainPID queries = %d, want an operation observation to query live", runner.mainPIDCalls)
	}
}

type countingMainPIDRunner struct {
	mu           sync.Mutex
	mainPIDCalls int
}

func (r *countingMainPIDRunner) Run(_ context.Context, _ string, args ...string) (execx.Result, error) {
	if strings.Contains(strings.Join(args, " "), "-p MainPID") {
		r.mu.Lock()
		r.mainPIDCalls++
		r.mu.Unlock()
		if strings.Contains(strings.Join(args, " "), "MainPID,ControlGroup") {
			return execx.Result{Stdout: "MainPID=700\nControlGroup=\n"}, nil
		}
		return execx.Result{Stdout: "700\n"}, nil
	}
	return execx.Result{}, nil
}
