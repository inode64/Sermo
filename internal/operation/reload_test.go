package operation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sermo/internal/servicemgr"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/process"
)

func depsWith(runner execx.Runner) checks.Deps { return checks.Deps{Runner: runner} }

func parsedReloadSpec(tree map[string]any) config.ReloadSpec {
	spec, err := config.ParseReload(tree)
	if err != nil {
		panic(err)
	}
	return spec
}

func reloadClosureForTest(tree map[string]any, deps checks.Deps, mgr servicemgr.Manager, unit string) func(context.Context) error {
	return reloadClosure(parsedReloadSpec(tree), tree, deps, mgr, "systemd", unit, process.Discoverer{}, nil)
}

type reloadProcessReader struct {
	ids map[int]process.Identity
}

func (r reloadProcessReader) PIDs() ([]int, error) {
	pids := make([]int, 0, len(r.ids))
	for pid := range r.ids {
		pids = append(pids, pid)
	}
	return pids, nil
}

func (r reloadProcessReader) Identity(pid int) (process.Identity, bool) {
	id, ok := r.ids[pid]
	return id, ok
}

func reloadDiscoverer(ids map[int]process.Identity) process.Discoverer {
	return process.Discoverer{
		Reader: reloadProcessReader{ids: ids},
		ResolveUser: func(name string) (uint32, bool) {
			if name == "svcuser" {
				return 1001, true
			}
			return 0, false
		},
	}
}

func TestReloadClosureNoSpecUsesBackendReload(t *testing.T) {
	mgr := &fakeManager{canReload: true}
	reload := reloadClosureForTest(map[string]any{}, depsWith(&execxtest.Runner{}), mgr, "mysqld")
	if err := reload(context.Background()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !mgr.did("reload mysqld") {
		t.Errorf("with no reload spec the engine must call Manager.Reload; calls=%v", mgr.calls)
	}
}

func TestReloadClosureNoSpecRejectsUnsupportedBackendReload(t *testing.T) {
	mgr := &fakeManager{canReload: false}
	reload := reloadClosureForTest(map[string]any{}, depsWith(&execxtest.Runner{}), mgr, "mysqld")

	err := reload(context.Background())
	if err == nil || !strings.Contains(err.Error(), "does not support reload") {
		t.Fatalf("reload err = %v, want unsupported reload", err)
	}
	if mgr.did("reload mysqld") {
		t.Fatalf("unsupported reload called backend reload; calls=%v", mgr.calls)
	}
	if !mgr.did("supports-reload mysqld") {
		t.Fatalf("unsupported reload did not check backend support; calls=%v", mgr.calls)
	}
}

// assertReloadAutoBackend runs an auto-mode reload closure and asserts that the
// backend is used exactly when it supports reload, and the native command runs
// only otherwise.
func assertReloadAutoBackend(t *testing.T, canReload bool, tree map[string]any) {
	t.Helper()
	mgr := &fakeManager{canReload: canReload}
	runner := &execxtest.Runner{}
	reload := reloadClosureForTest(tree, depsWith(runner), mgr, "nginx")
	if err := reload(context.Background()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if mgr.did("reload nginx") != canReload {
		t.Errorf("Manager.Reload called=%t, want %t; calls=%v", mgr.did("reload nginx"), canReload, mgr.calls)
	}
	if runner.Ran("nginx") == canReload {
		t.Errorf("native command ran=%t, want %t; calls=%v", runner.Ran("nginx"), !canReload, runner.Lines())
	}
}

func TestReloadClosureAutoCommandPrefersBackendWhenSupported(t *testing.T) {
	assertReloadAutoBackend(t, true,
		map[string]any{"reload": map[string]any{"command": []any{"nginx", "-s", "reload"}, "when": "auto"}})
}

func TestReloadClosureAutoCommandFallsBackWhenUnsupported(t *testing.T) {
	assertReloadAutoBackend(t, false, // the unit has no ExecReload / reload()
		map[string]any{"reload": map[string]any{"command": []any{"nginx", "-s", "reload"}}})
}

func TestReloadClosureAutoCommandReportsBackendSupportError(t *testing.T) {
	mgr := &fakeManager{reloadSupportErr: errors.New("systemctl unavailable")}
	runner := &execxtest.Runner{}
	tree := map[string]any{"reload": map[string]any{"command": []any{"nginx", "-s", "reload"}}}
	reload := reloadClosureForTest(tree, depsWith(runner), mgr, "nginx")

	err := reload(context.Background())
	if err == nil || !strings.Contains(err.Error(), "reload support: systemctl unavailable") {
		t.Fatalf("reload err = %v, want backend support error", err)
	}
	if runner.Ran("nginx") {
		t.Fatalf("reload fell back after support error; calls=%v", runner.Lines())
	}
}

func TestReloadClosureCommandWithoutRunnerReturnsError(t *testing.T) {
	mgr := &fakeManager{canReload: false}
	tree := map[string]any{"reload": map[string]any{"command": []any{"sermo-no-such-command-xyz"}, "when": "always"}}
	reload := reloadClosureForTest(tree, checks.Deps{}, mgr, "svc")

	if err := reload(context.Background()); err == nil {
		t.Fatal("reload without an injected runner returned nil, want command error")
	}
}

func TestReloadClosureCommandDidNotStartWithoutRunnerError(t *testing.T) {
	mgr := &fakeManager{canReload: false}
	runner := &execxtest.Runner{ByName: map[string]execx.Result{
		"reloadctl": {ExitCode: -1},
	}}
	tree := map[string]any{"reload": map[string]any{"command": []any{"reloadctl"}, "when": "always"}}
	reload := reloadClosureForTest(tree, depsWith(runner), mgr, "svc")

	err := reload(context.Background())
	if err == nil || err.Error() != execx.CommandDidNotStart {
		t.Fatalf("reload err = %v, want %q", err, execx.CommandDidNotStart)
	}
}

// The runner reports a non-zero exit as an error that only repeats the code.
func TestReloadClosureCommandFailureSaysWhy(t *testing.T) {
	runner := &execxtest.Runner{
		ByName: map[string]execx.Result{"nginx": {ExitCode: 1, Stderr: "nginx: [emerg] unknown directive \"foo\" in /etc/nginx/nginx.conf:3\n"}},
		Errs:   map[string]error{"nginx": errors.New("run nginx: exit code 1")},
	}
	tree := map[string]any{"reload": map[string]any{"command": []any{"nginx", "-s", "reload"}, "when": "always"}}

	err := reloadClosureForTest(tree, depsWith(runner), &fakeManager{}, "nginx")(t.Context())

	const want = `reload command exited 1: nginx: [emerg] unknown directive "foo" in /etc/nginx/nginx.conf:3`
	if err == nil || err.Error() != want {
		t.Fatalf("reload err = %v, want %q", err, want)
	}
}

func TestReloadClosureCommandStartErrorUsesOperatorMessage(t *testing.T) {
	mgr := &fakeManager{canReload: false}
	runner := &execxtest.Runner{
		ByName: map[string]execx.Result{"reloadctl": {ExitCode: -1}},
		Errs:   map[string]error{"reloadctl": errors.New("run reloadctl: executable file not found")},
	}
	tree := map[string]any{"reload": map[string]any{"command": []any{"reloadctl"}, "when": "always"}}
	reload := reloadClosureForTest(tree, depsWith(runner), mgr, "svc")

	err := reload(context.Background())
	if err == nil || err.Error() != "executable file not found" {
		t.Fatalf("reload err = %v, want stripped operator message", err)
	}
}

func TestReloadClosureSignalSentToMainPID(t *testing.T) {
	pid := 4242
	runner := &execxtest.Runner{ByName: map[string]execx.Result{"systemctl": {Stdout: strconv.Itoa(pid) + "\n"}}}
	signaler := &pidSignaler{}
	discoverer := reloadDiscoverer(map[int]process.Identity{pid: {PID: pid, StartTicks: 42, StartTicksOK: true, UID: 1001, Exe: "/usr/sbin/svc", ExeOK: true, Cgroup: "0::/system.slice/myd.service"}})
	reload := nativeSignalReloadFunc(syscall.SIGUSR1, runner, "systemd", "myd", nil, discoverer, nil, signaler)
	if err := reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(signaler.calls) != 1 || signaler.calls[0].pid != pid || signaler.calls[0].sig != syscall.SIGUSR1 {
		t.Fatalf("signals: %v", signaler.calls)
	}
}

func TestReloadClosureSignalHonorsCanceledContext(t *testing.T) {
	mgr := &fakeManager{canReload: false}
	runner := &execxtest.Runner{
		ByName:         map[string]execx.Result{"systemctl": {Stdout: "4242" + "\n"}},
		RespectContext: true,
	}
	tree := map[string]any{"reload": map[string]any{"signal": "USR1", "when": "always"}}
	reload := reloadClosureForTest(tree, depsWith(runner), mgr, "myd")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := reload(ctx)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("reload err = %v, want cancelled", err)
	}
	if runner.Ran("systemctl") {
		t.Fatalf("reload tried MainPID resolution after cancellation; calls=%v", runner.Lines())
	}
}

func TestReloadClosureSignalUsesPidfileWhenNoMainPID(t *testing.T) {
	pid := 4242
	pidfile := t.TempDir() + "/svc.pid"
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	selectors := []process.Selector{
		{Name: "main", Type: process.SelectorPidfile, Paths: []string{pidfile}},
		{Name: "identity", Type: process.SelectorCommandMatch, Exe: "/usr/sbin/svc", User: "svcuser"},
	}
	discoverer := reloadDiscoverer(map[int]process.Identity{pid: {PID: pid, StartTicks: 42, StartTicksOK: true, UID: 1001, Exe: "/usr/sbin/svc", ExeOK: true}})
	signaler := &pidSignaler{}
	reload := nativeSignalReloadFunc(syscall.SIGUSR2, &execxtest.Runner{}, "openrc", "svc", []string{pidfile}, discoverer, selectors, signaler)
	if err := reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(signaler.calls) != 1 || signaler.calls[0].pid != pid || signaler.calls[0].sig != syscall.SIGUSR2 {
		t.Fatalf("signals: %v", signaler.calls)
	}
}

// A profile lists one pidfile per distribution: the signal goes to the principal
// whichever of them names it, past one that is absent or left behind.
func TestReloadClosureSignalUsesThePidfileOfARunningPrincipal(t *testing.T) {
	const pid = 4242
	dir := t.TempDir()
	absent, stale, live := filepath.Join(dir, "absent.pid"), filepath.Join(dir, "stale.pid"), filepath.Join(dir, "live.pid")
	for path, content := range map[string]string{stale: "999999\n", live: strconv.Itoa(pid) + "\n"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	selectors := []process.Selector{{Name: "main", Type: process.SelectorCommandMatch, Exe: "/usr/sbin/svc", User: "svcuser"}}
	discoverer := reloadDiscoverer(map[int]process.Identity{pid: {PID: pid, StartTicks: 42, StartTicksOK: true, UID: 1001, Exe: "/usr/sbin/svc", ExeOK: true}})
	signaler := &pidSignaler{}
	reload := nativeSignalReloadFunc(syscall.SIGUSR2, &execxtest.Runner{}, "openrc", "svc", []string{absent, stale, live}, discoverer, selectors, signaler)
	if err := reload(t.Context()); err != nil || len(signaler.calls) != 1 || signaler.calls[0].pid != pid {
		t.Fatalf("reload = %v, signals %v; want pid %d signalled", err, signaler.calls, pid)
	}
}

// Without an exact selector, the kernel is the only witness that MainPID still
// names the unit's daemon: a PID recycled between the systemctl query and the
// identity read sits outside the unit's control group and is never signalled.
func TestReloadClosureSignalMainPIDMustBelongToTheUnit(t *testing.T) {
	pid := 4242
	runner := &execxtest.Runner{ByName: map[string]execx.Result{"systemctl": {Stdout: strconv.Itoa(pid) + "\n"}}}
	for name, cgroup := range map[string]string{
		"another unit": "0::/system.slice/cron.service",
		"a session":    "0::/user.slice/user-1000.slice/session-3.scope",
		"unreadable":   "",
	} {
		t.Run(name, func(t *testing.T) {
			signaler := &pidSignaler{}
			discoverer := reloadDiscoverer(map[int]process.Identity{pid: {PID: pid, StartTicks: 42, StartTicksOK: true, UID: 0, Exe: "/usr/bin/other", ExeOK: true, Cgroup: cgroup}})
			reload := nativeSignalReloadFunc(syscall.SIGHUP, runner, "systemd", "myd", nil, discoverer, nil, signaler)
			if err := reload(context.Background()); err == nil || !strings.Contains(err.Error(), "control group") || len(signaler.calls) != 0 {
				t.Fatalf("reload err = %v, signals %v; want a refusal and no signal", err, signaler.calls)
			}
		})
	}
}

// A MainPID query that did not answer is not "no MainPID": without a pidfile
// the reload names the failed query instead of blaming the configuration.
func TestReloadClosureSignalReportsAFailedMainPIDQuery(t *testing.T) {
	runner := execxtest.Fixed(execx.Result{ExitCode: -1}, context.DeadlineExceeded)
	signaler := &pidSignaler{}
	reload := nativeSignalReloadFunc(syscall.SIGHUP, runner, "systemd", "myd", nil, reloadDiscoverer(nil), nil, signaler)
	err := reload(context.Background())
	if err == nil || !strings.Contains(err.Error(), "MainPID") || strings.Contains(err.Error(), "OpenRC") || len(signaler.calls) != 0 {
		t.Fatalf("reload err = %v, signals %v; want the MainPID query error and no signal", err, signaler.calls)
	}
}

func TestReloadClosureSignalNeverReachesDelegatedProcess(t *testing.T) {
	pid := 4242
	pidfile := t.TempDir() + "/svc.pid"
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	selectors := []process.Selector{
		{Name: "main", Type: process.SelectorPidfile, Paths: []string{pidfile}},
		{Name: "workload", Type: process.SelectorCommandMatch, Exe: "/usr/sbin/svc", User: "svcuser", Delegated: true},
	}
	discoverer := reloadDiscoverer(map[int]process.Identity{pid: {PID: pid, StartTicks: 42, StartTicksOK: true, UID: 1001, Exe: "/usr/sbin/svc", ExeOK: true}})
	signaler := &pidSignaler{}
	reload := nativeSignalReloadFunc(syscall.SIGUSR2, &execxtest.Runner{}, "openrc", "svc", []string{pidfile}, discoverer, selectors, signaler)

	if err := reload(context.Background()); err == nil {
		t.Fatal("reload signalled a process only a delegated selector names")
	}
	if len(signaler.calls) != 0 {
		t.Fatalf("signals: %v", signaler.calls)
	}
}

func TestReloadClosureSignalPidfileRequiresStrictIdentity(t *testing.T) {
	dir := t.TempDir()
	pidfile := dir + "/svc.pid"
	if err := os.WriteFile(pidfile, []byte("999999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := &fakeManager{canReload: false}
	tree := map[string]any{
		"pidfile": pidfile,
		"reload":  map[string]any{"signal": "HUP"},
	}
	selectors := []process.Selector{{Name: "main", Type: process.SelectorPidfile, Paths: []string{pidfile}}}
	reload := reloadClosure(parsedReloadSpec(tree), tree, depsWith(&execxtest.Runner{}), mgr, "openrc", "svc", reloadDiscoverer(nil), selectors)

	err := reload(context.Background())
	if err == nil || !strings.Contains(err.Error(), "does not match any process selector with exact exe and user") {
		t.Fatalf("reload err = %v, want strict identity failure", err)
	}
}

func TestReloadClosureSignalMainPIDRequiresStrictIdentity(t *testing.T) {
	wrongPID := 424242
	mgr := &fakeManager{canReload: false}
	runner := &execxtest.Runner{ByName: map[string]execx.Result{
		"systemctl": {Stdout: strconv.Itoa(wrongPID) + "\n"},
	}}
	tree := map[string]any{"reload": map[string]any{"signal": "HUP", "when": "always"}}
	selectors := []process.Selector{{
		Name: "main", Type: process.SelectorCommandMatch, Exe: "/usr/sbin/svc", User: "svcuser",
	}}
	reload := reloadClosure(parsedReloadSpec(tree), tree, depsWith(runner), mgr, "systemd", "svc", reloadDiscoverer(nil), selectors)

	err := reload(context.Background())
	if err == nil || !strings.Contains(err.Error(), "pid 424242 from mainpid") {
		t.Fatalf("reload err = %v, want strict MainPID identity failure", err)
	}
}

func TestReloadWaitsForInstalledCode(t *testing.T) {
	for _, cancelDrain := range []bool{false, true} {
		h := defaultHarness()
		e := h.engine()
		ctx, cancel := context.WithCancel(t.Context())
		samples := 0
		e.verifyReloaded = func(context.Context) error {
			samples++
			if samples == 1 {
				if cancelDrain {
					cancel()
				}
				return errors.New("workers still map old code")
			}
			return nil
		}
		result := e.Do(ctx, actionReload)
		cancel()
		if result.OK() == cancelDrain || result.Relaunched == cancelDrain || !h.mgr.did("reload mysqld") || h.mgr.did("stop mysqld") {
			t.Fatalf("cancelDrain=%v result=%+v calls=%v", cancelDrain, result, h.mgr.calls)
		}
	}
}

// The deadline ends the wait for a worker that does not drain. It also cuts the
// last check short, whose error must not replace what the wait was for.
func TestReloadTimeoutNamesWhatItWaitedFor(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	e.OperationTimeout = 5 * time.Millisecond
	e.verifyReloaded = func(ctx context.Context) error {
		if ctx.Err() != nil {
			return errors.New("inspect upgraded libraries: cut short")
		}
		return errors.New("process 4242 still runs replaced executable /usr/bin/php-fpm8.3")
	}
	result := e.Do(t.Context(), actionReload)
	const want = "operation timed out during reload: process 4242 still runs replaced executable /usr/bin/php-fpm8.3"
	if result.OK() || result.Message != want {
		t.Fatalf("result = %s %q, want %q", result.Status, result.Message, want)
	}
}

func TestUpgradeVerifierRequiresFreshProcessesAndCleanMappings(t *testing.T) {
	const exe = "/usr/sbin/svc"
	tree := map[string]any{"reload": map[string]any{"on_upgrade": true}}
	selectors := []process.Selector{{Name: "main", Type: process.SelectorCommandMatch, Exe: exe, User: "svcuser"}}
	d := reloadDiscoverer(map[int]process.Identity{42: {PID: 42, UID: 1001, Exe: exe, ExeOK: true}})
	for _, tc := range []struct {
		name   string
		report process.LibraryReport
		err    error
		want   string
	}{
		{"clean", process.LibraryReport{Processes: 1}, nil, ""},
		{"absent", process.LibraryReport{}, nil, "no processes"},
		{"incomplete", process.LibraryReport{Processes: 1}, errors.New("incomplete"), "incomplete"},
		{"old worker", process.LibraryReport{Processes: 2, Libraries: []process.StaleLibrary{{PID: 43, Path: "/lib/test.so"}}}, nil, "process 43"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verify := upgradeVerifier(tree, func(context.Context) (process.LibraryReport, error) { return tc.report, tc.err }, d, selectors)
			err := verify(t.Context())
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("verify = %v, want %q", err, tc.want)
			}
		})
	}
}
