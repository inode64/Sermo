package servicemgr

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
)

func TestSystemdUnitNormalization(t *testing.T) {
	cases := map[string]string{
		"nginx":         "nginx.service",
		"nginx.service": "nginx.service",
		"sshd.socket":   "sshd.socket",
		"backup.timer":  "backup.timer",
	}
	for input, want := range cases {
		if got := systemdUnit(input); got != want {
			t.Errorf("systemdUnit(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSystemdManagerStatus(t *testing.T) {
	cases := []struct {
		name     string
		result   execx.Result
		runErr   error
		want     Status
		wantUnit string
	}{
		{name: "active", result: execx.Result{Stdout: "active\n"}, want: StatusActive, wantUnit: "nginx.service"},
		{name: "inactive", result: execx.Result{Stdout: "inactive\n", ExitCode: 3}, runErr: errors.New("exit 3"), want: StatusInactive, wantUnit: "nginx.service"},
		{name: "failed", result: execx.Result{Stdout: "failed\n", ExitCode: 3}, runErr: errors.New("exit 3"), want: StatusFailed, wantUnit: "nginx.service"},
		{name: "activating", result: execx.Result{Stdout: "activating\n", ExitCode: 3}, runErr: errors.New("exit 3"), want: StatusUnknown, wantUnit: "nginx.service"},
		{name: "deactivating", result: execx.Result{Stdout: "deactivating\n", ExitCode: 3}, runErr: errors.New("exit 3"), want: StatusUnknown, wantUnit: "nginx.service"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := systemdManager{runner: &execxtest.Runner{Default: tc.result, Err: tc.runErr}}
			got, err := m.Status(context.Background(), "nginx")
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			if got.Status != tc.want {
				t.Errorf("Status = %q, want %q", got.Status, tc.want)
			}
			if got.Unit != tc.wantUnit {
				t.Errorf("Unit = %q, want %q", got.Unit, tc.wantUnit)
			}
			if got.Backend != BackendSystemd {
				t.Errorf("Backend = %q, want systemd", got.Backend)
			}
		})
	}
}

// systemctl prints TimeoutStopUSec as a systemd timespan; infinity and 0 put no
// bound on the stop job, and a failed query reports none either.
func TestSystemdManagerStopTimeout(t *testing.T) {
	const show = "systemctl show -p TimeoutStopUSec --value -- apache2.service"
	cases := []struct {
		stdout string
		err    error
		want   time.Duration
		ok     bool
	}{
		{stdout: "1min 30s\n", want: 90 * time.Second, ok: true},
		{stdout: "15min\n", want: 15 * time.Minute, ok: true},
		{stdout: "1h 2min 3s 500ms\n", want: time.Hour + 2*time.Minute + 3500*time.Millisecond, ok: true},
		{stdout: "2.5s\n", want: 2500 * time.Millisecond, ok: true},
		{stdout: "infinity\n"},
		{stdout: "0\n"},
		{stdout: "1min soon\n"},
		{stdout: "\n"},
		{stdout: "1min 30s\n", err: errors.New("systemctl timed out")},
	}
	for _, tc := range cases {
		t.Run(strings.TrimSpace(tc.stdout), func(t *testing.T) {
			m := systemdManager{runner: &execxtest.Runner{
				ByLine: map[string]execx.Result{show: {Stdout: tc.stdout}},
				Errs:   map[string]error{show: tc.err},
			}}
			got, ok := m.StopTimeout(t.Context(), "apache2")
			if got != tc.want || ok != tc.ok {
				t.Fatalf("StopTimeout() = %v, %v; want %v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// A failed unit's main process exit, signal or core dump and systemd's Result
// name the failure; a query that fails or says nothing gives no cause.
func TestSystemdManagerFailureCause(t *testing.T) {
	const show = "systemctl show -p Result,ExecMainCode,ExecMainStatus -- postgres_exporter.service"
	const journal = "; journalctl -u postgres_exporter.service has its output"
	cases := []struct {
		name   string
		stdout string
		exit   int
		err    error
		want   string
	}{
		{name: "exited", stdout: "Result=exit-code\nExecMainCode=1\nExecMainStatus=1\n", want: "main process exited with status 1, systemd result exit-code" + journal},
		{name: "killed", stdout: "ExecMainStatus=9\nExecMainCode=2\nResult=signal\n", want: "main process was killed by signal 9, systemd result signal" + journal},
		{name: "dumped", stdout: "Result=core-dump\nExecMainCode=3\nExecMainStatus=11\n", want: "main process dumped core on signal 11, systemd result core-dump" + journal},
		{name: "start timeout", stdout: "Result=timeout\nExecMainCode=0\nExecMainStatus=0\n", want: "systemd result timeout" + journal},
		{name: "nothing recorded", stdout: "Result=success\nExecMainCode=0\nExecMainStatus=0\n"},
		{name: "query failed", stdout: "Result=exit-code\n", exit: 1},
		{name: "query timed out", err: errors.New("systemctl timed out")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := systemdManager{runner: &execxtest.Runner{
				ByLine: map[string]execx.Result{show: {Stdout: tc.stdout, ExitCode: tc.exit}},
				Errs:   map[string]error{show: tc.err},
			}}
			if got := m.FailureCause(t.Context(), "postgres_exporter"); got != tc.want {
				t.Fatalf("FailureCause() = %q, want %q", got, tc.want)
			}
		})
	}
}

// `systemctl is-active` prints "inactive" for a unit systemd cannot find, so a
// misspelled or absent unit is otherwise reported as a permanent failure that
// looks exactly like a real outage. LoadState is what separates the two.
func TestSystemdManagerStatusSeparatesMissingUnitFromStopped(t *testing.T) {
	const isActive = "systemctl is-active -- nginx.service"
	const loadState = "systemctl show -p LoadState --value -- nginx.service"
	inactive := runnerResult{result: execx.Result{Stdout: "inactive\n", ExitCode: 3}, err: errors.New("exit 3")}

	for _, tc := range []struct {
		name      string
		loadState runnerResult
		want      Status
	}{
		{"missing unit", runnerResult{result: execx.Result{Stdout: "not-found\n"}}, StatusUnknown},
		{"stopped unit", runnerResult{result: execx.Result{Stdout: "loaded\n"}}, StatusInactive},
		{"masked unit stays inactive", runnerResult{result: execx.Result{Stdout: "masked\n"}}, StatusInactive},
		// An unreadable LoadState is not evidence of a missing unit.
		{"unreadable load state", runnerResult{result: execx.Result{ExitCode: -1}, err: errors.New("boom")}, StatusInactive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := multiResultRunner(map[string]runnerResult{isActive: inactive, loadState: tc.loadState})
			got, err := systemdManager{runner: runner}.Status(context.Background(), "nginx")
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			if got.Status != tc.want {
				t.Errorf("Status = %q, want %q", got.Status, tc.want)
			}
		})
	}
}

// An active reading must not pay for the LoadState confirmation: the daemon
// queries every service every cycle and most services are running.
func TestSystemdManagerStatusSkipsLoadStateWhenActive(t *testing.T) {
	runner := multiResultRunner(map[string]runnerResult{
		"systemctl is-active -- nginx.service": {result: execx.Result{Stdout: "active\n"}},
	})
	if _, err := (systemdManager{runner: runner}).Status(context.Background(), "nginx"); err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if len(runner.Lines()) != 1 {
		t.Fatalf("calls = %v, want only the is-active query", runner.Lines())
	}
}

func TestSystemdManagerStatusLaunchFailure(t *testing.T) {
	m := systemdManager{runner: &execxtest.Runner{Default: execx.Result{ExitCode: -1}, Err: errors.New("not found")}}
	if _, err := m.Status(context.Background(), "nginx"); err == nil {
		t.Fatal("Status() error = nil, want launch failure")
	}
}

func TestOpenRCManagerStatus(t *testing.T) {
	cases := []struct {
		name   string
		result execx.Result
		want   Status
	}{
		{name: "started stdout", result: execx.Result{Stdout: " * status: started\n"}, want: StatusActive},
		{name: "stopped stdout", result: execx.Result{Stdout: " * status: stopped\n", ExitCode: 3}, want: StatusInactive},
		{name: "not started stdout", result: execx.Result{Stdout: " * status: not started\n", ExitCode: 3}, want: StatusInactive},
		{name: "crashed stdout", result: execx.Result{Stdout: " * status: crashed\n", ExitCode: 1}, want: StatusFailed},
		{name: "exit code fallback active", result: execx.Result{ExitCode: 0}, want: StatusActive},
		{name: "own report of a stopped thing", result: execx.Result{Stdout: "Chain INPUT: 12 rules\nstopped-hosts all -- 0.0.0.0/0\n"}, want: StatusActive},
		{name: "own report beside the verdict", result: execx.Result{Stdout: "last job crashed\n * status: started\n"}, want: StatusActive},
		{name: "exit code fallback inactive", result: execx.Result{ExitCode: 3}, want: StatusInactive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := openrcManager{runner: &execxtest.Runner{Default: tc.result}}
			got, err := m.Status(context.Background(), "nginx")
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			if got.Status != tc.want {
				t.Errorf("Status = %q, want %q", got.Status, tc.want)
			}
			if got.Unit != "nginx" {
				t.Errorf("Unit = %q, want nginx", got.Unit)
			}
		})
	}
}

// A status() cut off by its deadline has printed something, but proved nothing:
// it must read as a failed query, never as a verdict about the service.
func TestOpenRCManagerStatusTimeoutWithPartialOutputIsAnError(t *testing.T) {
	m := openrcManager{runner: &execxtest.Runner{Default: execx.Result{Stdout: " * Showing FireHOL status ...\nChain INPUT\n", ExitCode: execx.ExitCodeRunFailure}}}
	if got, err := m.Status(context.Background(), "firehol"); err == nil {
		t.Fatalf("Status = %+v, want a query error", got)
	}
}

func TestOpenRCManagerStatusFallsBackToRCStatus(t *testing.T) {
	runner := multiResultRunner(map[string]runnerResult{
		"rc-service firehol status": {
			result: execx.Result{
				Stdout:   " * Showing FireHOL status ...\n'unknown': I need something more specific.\n",
				ExitCode: 1,
			},
			err: errors.New("exit 1"),
		},
		"rc-status -a": {
			result: execx.Result{Stdout: " sshd [  started  ]\n firehol [  started  ]\n"},
		},
	})

	m := openrcManager{runner: runner}
	got, err := m.Status(context.Background(), "firehol")
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if got.Status != StatusActive {
		t.Fatalf("Status = %q, want %q", got.Status, StatusActive)
	}
	if calls := strings.Join(runner.Lines(), ","); calls != "rc-service firehol status,rc-status -a" {
		t.Fatalf("calls = %v", runner.Lines())
	}
}

// A service whose supervise-daemon died reads `unsupervised`, on standard error
// from rc-service: `rc-service start` does nothing on it, as on a crashed one.
func TestOpenRCUnsupervisedIsAFailure(t *testing.T) {
	m := openrcManager{runner: multiResultRunner(map[string]runnerResult{
		"rc-service netbox status": {
			result: execx.Result{Stderr: " * status: unsupervised\n", ExitCode: 64},
			err:    errors.New("exit 64"),
		},
		"rc-status -a": {
			result: execx.Result{Stdout: " sshd [  started  ]\n netbox [  unsupervised  ]\n"},
		},
	})}
	got, err := m.Status(t.Context(), "netbox")
	if err != nil || got.Status != StatusFailed {
		t.Fatalf("Status() = %q, %v; want %q", got.Status, err, StatusFailed)
	}
}

// OpenRC's `inactive` means started with readiness pending (openvpn uses
// mark_service_inactive until its tunnel is up). Reporting it as a stable stop
// would let start reconciliation treat the live daemon as a residual.
func TestOpenRCInactiveIsNotAStableStop(t *testing.T) {
	runner := multiResultRunner(map[string]runnerResult{
		"rc-service openvpn.tun1 status": {
			result: execx.Result{Stderr: " * status: inactive\n", ExitCode: 16},
			err:    errors.New("exit 16"),
		},
		"rc-status -a": {
			result: execx.Result{Stdout: " sshd [  started  ]\n openvpn.tun1 [  inactive  ]\n"},
		},
	})

	m := openrcManager{runner: runner}
	got, err := m.Status(context.Background(), "openvpn.tun1")
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if got.Status != StatusUnknown {
		t.Fatalf("Status = %q, want %q", got.Status, StatusUnknown)
	}
	for _, text := range []string{"inactive", "  Inactive ", " * status: inactive"} {
		if status := openrcStateTextStatus(text); status != StatusUnknown {
			t.Errorf("openrcStateTextStatus(%q) = %q, want %q", text, status, StatusUnknown)
		}
	}
}

func TestOpenRCStatusLineMatchesExactService(t *testing.T) {
	out := "firehol-extra [  started  ]\nfirehol [  stopped  ]\n"
	got, ok := openrcStatusLine(out, "firehol")
	if !ok {
		t.Fatal("openrcStatusLine ok = false")
	}
	if got != StatusInactive {
		t.Fatalf("status = %q, want %q", got, StatusInactive)
	}
}

func TestSystemdManagerActionsUseRunner(t *testing.T) {
	rec := &execxtest.Runner{}
	m := systemdManager{runner: rec}
	ctx := context.Background()

	if err := m.Start(ctx, "nginx"); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := m.Stop(ctx, "nginx"); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := m.Stop(ctx, "nginx"); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	// Isolated by default: a start or stop must not propagate through the
	// dependency graph, so restarting one service cannot restart others.
	want := []string{
		"systemctl show -p NeedDaemonReload --value -- nginx.service",
		"systemctl start --job-mode=ignore-dependencies -- nginx.service",
		"systemctl stop --job-mode=ignore-dependencies -- nginx.service",
		"systemctl stop --job-mode=ignore-dependencies -- nginx.service",
	}
	if len(rec.Lines()) != len(want) {
		t.Fatalf("calls = %v, want %v", rec.Lines(), want)
	}
	for i := range want {
		if rec.Lines()[i] != want[i] {
			t.Errorf("call[%d] = %q, want %q", i, rec.Lines()[i], want[i])
		}
	}
}

// A package upgrade replaces a unit file without telling systemd. The start
// and the reload load it first, so they run the new definition; the stop of a
// restart keeps the loaded one. A failed daemon-reload does not keep the
// service down.
func TestSystemdManagerLoadsChangedUnitFileBeforeStartAndReload(t *testing.T) {
	const (
		need   = "systemctl show -p NeedDaemonReload --value -- rspamd.service"
		reload = "systemctl daemon-reload"
		start  = "systemctl start --job-mode=ignore-dependencies -- rspamd.service"
	)
	cases := []struct {
		name      string
		stdout    string
		queryErr  error
		reloadErr error
		want      []string
	}{
		{name: "changed", stdout: "yes\n", want: []string{need, reload, start}},
		{name: "unchanged", stdout: "no\n", want: []string{need, start}},
		{name: "query fails", queryErr: errors.New("systemctl timed out"), want: []string{need, start}},
		{name: "daemon-reload fails", stdout: "yes\n", reloadErr: errors.New("exit 1"), want: []string{need, reload, start}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &execxtest.Runner{
				ByLine: map[string]execx.Result{need: {Stdout: tc.stdout}},
				Errs:   map[string]error{need: tc.queryErr, reload: tc.reloadErr},
			}
			m := systemdManager{runner: rec}
			if err := m.Stop(t.Context(), "rspamd"); err != nil {
				t.Fatalf("Stop() error = %v", err)
			}
			if err := m.Start(t.Context(), "rspamd"); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			want := append([]string{"systemctl stop --job-mode=ignore-dependencies -- rspamd.service"}, tc.want...)
			if got := rec.Lines(); !slices.Equal(got, want) {
				t.Fatalf("calls = %q, want %q", got, want)
			}
		})
	}
	rec := &execxtest.Runner{ByLine: map[string]execx.Result{need: {Stdout: "yes\n"}}}
	if err := (systemdManager{runner: rec}).Reload(t.Context(), "rspamd"); err != nil {
		t.Fatalf("Reload() error = %v", err)
	}
	if want := []string{need, reload, "systemctl reload -- rspamd.service"}; !slices.Equal(rec.Lines(), want) {
		t.Fatalf("reload calls = %q, want %q", rec.Lines(), want)
	}
}

func TestSystemdManagerActionFailureUsesStderr(t *testing.T) {
	m := systemdManager{runner: &execxtest.Runner{
		Default: execx.Result{Stderr: "Unit nginx.service not found.\n", ExitCode: 5},
		Err:     errors.New("exit 5"),
	}}
	err := m.Start(context.Background(), "nginx")
	if err == nil {
		t.Fatal("Start() error = nil, want failure")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error = %v, want stderr detail", err)
	}
}

func TestSystemdManagerActionTimeoutMessage(t *testing.T) {
	m := systemdManager{runner: &execxtest.Runner{
		Default: execx.Result{ExitCode: -1, Duration: 2 * time.Second},
		Err:     fmt.Errorf("run systemctl: timeout after 2s: %w", context.DeadlineExceeded),
	}}
	err := m.Start(context.Background(), "nginx")
	if err == nil {
		t.Fatal("Start() error = nil, want failure")
	}
	if !strings.Contains(err.Error(), "timeout after 2s") {
		t.Fatalf("error = %v, want timeout after duration", err)
	}
	if strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("error = %v, want operator-facing timeout without raw context error", err)
	}
}

func TestOpenRCManagerActionUsesRunner(t *testing.T) {
	rec := &execxtest.Runner{}
	m := openrcManager{runner: rec}
	if err := m.Stop(context.Background(), "nginx"); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	// Isolated by default; rc-service takes its options before the service name.
	if len(rec.Lines()) != 1 || rec.Lines()[0] != "rc-service --nodeps nginx stop" {
		t.Fatalf("calls = %v, want [rc-service --nodeps nginx stop]", rec.Lines())
	}
}

// A service that opts back in gets the plain command, so the init system
// handles its dependencies as before.
func TestManagerActionsAllowDependenciesWhenOptedIn(t *testing.T) {
	ctx := context.Background()

	sysRec := &execxtest.Runner{}
	sysMgr := systemdManager{runner: sysRec, opts: Options{AllowDependencies: true}}
	if err := sysMgr.Stop(ctx, "nginx"); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if len(sysRec.Lines()) != 1 || sysRec.Lines()[0] != "systemctl stop -- nginx.service" {
		t.Fatalf("systemd calls = %v, want the plain stop", sysRec.Lines())
	}

	rcRec := &execxtest.Runner{}
	rcMgr := openrcManager{runner: rcRec, opts: Options{AllowDependencies: true}}
	if err := rcMgr.Stop(ctx, "nginx"); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if len(rcRec.Lines()) != 1 || rcRec.Lines()[0] != "rc-service nginx stop" {
		t.Fatalf("openrc calls = %v, want the plain stop", rcRec.Lines())
	}
}

// Only state-changing verbs propagate; querying, reloading and clearing failed
// state must stay untouched so the flag cannot alter unrelated commands.
func TestManagerNonStateVerbsCarryNoIsolationFlag(t *testing.T) {
	ctx := context.Background()

	sysRec := &execxtest.Runner{Default: execx.Result{Stdout: "failed\n"}}
	sysMgr := systemdManager{runner: sysRec}
	if err := sysMgr.Reload(ctx, "nginx"); err != nil {
		t.Fatalf("Reload() error = %v", err)
	}
	if err := sysMgr.ResetState(ctx, "nginx"); err != nil {
		t.Fatalf("ResetState() error = %v", err)
	}
	want := []string{
		"systemctl show -p NeedDaemonReload --value -- nginx.service",
		"systemctl reload -- nginx.service",
		"systemctl show -p ActiveState --value -- nginx.service",
		"systemctl reset-failed -- nginx.service",
	}
	for i := range want {
		if sysRec.Lines()[i] != want[i] {
			t.Errorf("call[%d] = %q, want %q", i, sysRec.Lines()[i], want[i])
		}
	}
}

func TestResetStateReconcilesInitState(t *testing.T) {
	sysRec := &execxtest.Runner{Default: execx.Result{Stdout: "failed\n"}}
	if err := (systemdManager{runner: sysRec}).ResetState(context.Background(), "nginx"); err != nil {
		t.Fatalf("systemd ResetState() error = %v", err)
	}
	if len(sysRec.Lines()) != 2 || sysRec.Lines()[1] != "systemctl reset-failed -- nginx.service" {
		t.Fatalf("systemd calls = %v, want state query then reset-failed", sysRec.Lines())
	}

	rcRec := &execxtest.Runner{}
	if err := (openrcManager{runner: rcRec}).ResetState(context.Background(), "nginx"); err != nil {
		t.Fatalf("openrc ResetState() error = %v", err)
	}
	if len(rcRec.Lines()) != 1 || rcRec.Lines()[0] != "rc-service nginx zap" {
		t.Fatalf("openrc calls = %v, want [rc-service nginx zap]", rcRec.Lines())
	}
}

func TestNewManagerUnsupportedBackend(t *testing.T) {
	if _, err := newManager(BackendAuto, &execxtest.Runner{}, Options{}); err == nil {
		t.Fatal("newManager(auto) error = nil, want unsupported error")
	}
}

func TestSystemdManagerSupportsReload(t *testing.T) {
	cases := []struct {
		stdout string
		want   bool
	}{
		{"yes\n", true},
		{"no\n", false},
		{"", false},
	}
	for _, tc := range cases {
		m := systemdManager{runner: &execxtest.Runner{Default: execx.Result{Stdout: tc.stdout}}}
		got, err := m.SupportsReload(context.Background(), "nginx")
		if err != nil {
			t.Fatalf("SupportsReload(%q): %v", tc.stdout, err)
		}
		if got != tc.want {
			t.Errorf("CanReload=%q -> SupportsReload=%v, want %v", tc.stdout, got, tc.want)
		}
	}
}

// A CanReload query that failed reads as an error, never as "no reload": a
// reload would otherwise take the native fallback or be refused unread.
func TestSystemdManagerSupportsReloadFailedQuery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result execx.Result
		err    error
	}{
		{name: "systemctl exits non-zero", result: execx.Result{ExitCode: 1, Stderr: "Failed to connect to bus: No such file or directory"}, err: errors.New("systemctl: exit status 1")},
		{name: "non-zero exit without a runner error", result: execx.Result{ExitCode: 1}},
		{name: "run failure", result: execx.Result{ExitCode: execx.ExitCodeRunFailure}, err: errors.New("systemctl: executable file not found")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := systemdManager{runner: execxtest.Fixed(tc.result, tc.err)}
			supported, err := m.SupportsReload(t.Context(), "nginx")
			if err == nil || supported {
				t.Fatalf("SupportsReload = %v, %v; want an error", supported, err)
			}
			if !strings.Contains(err.Error(), "query CanReload for nginx.service") {
				t.Fatalf("error = %q, want the failed query named", err)
			}
		})
	}
}

func TestOpenrcManagerSupportsReload(t *testing.T) {
	cases := []struct {
		name   string
		script string
		want   bool
	}{
		{"reload func", "#!/sbin/openrc-run\nreload() {\n\tstart-stop-daemon --signal HUP\n}\n", true},
		{"reload func with space", "#!/sbin/openrc-run\nreload () {\n\t:\n}\n", true},
		{"extra_started_commands", "extra_started_commands=\"reload\"\n", true},
		{"extra_commands with others", "extra_commands=\"checkconfig reload\"\n", true},
		{"description_reload", "description_reload=\"reload config\"\n", true},
		{"no reload", "#!/sbin/openrc-run\nstart() { :; }\n", false},
		{"commented out", "#!/sbin/openrc-run\n# extra_commands=\"reload\"\n", false},
		{"forcereload substring", "extra_commands=\"forcereload\"\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := openrcManager{readFile: func(string) ([]byte, error) { return []byte(tc.script), nil }}
			got, err := m.SupportsReload(context.Background(), "svc")
			if err != nil {
				t.Fatalf("SupportsReload: %v", err)
			}
			if got != tc.want {
				t.Errorf("script %q -> %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestOpenrcManagerSupportsReloadUnreadableScript(t *testing.T) {
	m := openrcManager{readFile: func(string) ([]byte, error) { return nil, errors.New("no such file") }}
	got, err := m.SupportsReload(context.Background(), "svc")
	if err != nil {
		t.Fatalf("unreadable script must not error: %v", err)
	}
	if got {
		t.Error("an unreadable init script must report reload unsupported (false)")
	}
}

type runnerResult struct {
	result execx.Result
	err    error
}

func TestActionErrorPrefersRunErrorOnLaunchFailure(t *testing.T) {
	// ExitCode -1 with a runner error is a launch failure: the message comes from
	// the run error, not from stale stderr of a process that never ran.
	err := actionError("systemctl start x", execx.Result{ExitCode: -1, Stderr: "stderr-msg"}, errors.New("boom"))
	if err == nil || !strings.Contains(err.Error(), "boom") || strings.Contains(err.Error(), "stderr-msg") {
		t.Fatalf("actionError = %v, want it to surface the run error 'boom', not stderr", err)
	}
}

// Empty stdout with a zero exit is not a launch failure (only ExitCode < 0 is),
// so Status/SupportsReload must not return a query error across managers.
func TestManagerEmptyZeroExitNotError(t *testing.T) {
	systemd := systemdManager{runner: &execxtest.Runner{Default: execx.Result{Stdout: "", ExitCode: 0}}}
	openrc := openrcManager{runner: &execxtest.Runner{Default: execx.Result{Stdout: "", ExitCode: 0}}}
	cases := []struct {
		name string
		call func() error
	}{
		{"systemd Status", func() error { _, err := systemd.Status(context.Background(), "nginx"); return err }},
		{"systemd SupportsReload", func() error { _, err := systemd.SupportsReload(context.Background(), "nginx"); return err }},
		{"openrc Status", func() error { _, err := openrc.Status(context.Background(), "nginx"); return err }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := c.call(); err != nil {
				t.Fatalf("empty output with exit 0 must not error: %v", err)
			}
		})
	}
}

// OpenRC exits non-zero when a starting service is held in `inactive` awaiting
// its readiness callback (openvpn until the tunnel is up). That is a running
// daemon, not a failure: the action succeeds and status verification owns
// convergence. Any other non-zero start still errors.
func TestOpenrcStartAcceptsStartedButInactive(t *testing.T) {
	inactive := &execxtest.Runner{
		Default: execx.Result{ExitCode: 1, Stderr: " * WARNING: openvpn.tun1 has started, but is inactive"},
		Err:     errors.New("exit status 1"),
	}
	m := openrcManager{runner: inactive}
	if err := m.Start(context.Background(), "openvpn.tun1"); err != nil {
		t.Fatalf("started-but-inactive must be a successful submission, got %v", err)
	}
	failed := &execxtest.Runner{
		Default: execx.Result{ExitCode: 1, Stderr: " * ERROR: openvpn.tun1 failed to start"},
		Err:     errors.New("exit status 1"),
	}
	m = openrcManager{runner: failed}
	if err := m.Start(context.Background(), "openvpn.tun1"); err == nil {
		t.Fatal("a genuinely failed start must still error")
	}
}

// multiResultRunner answers exact command lines with the scripted result and
// error; unknown commands succeed with no output.
func multiResultRunner(results map[string]runnerResult) *execxtest.Runner {
	byLine := make(map[string]execx.Result, len(results))
	errs := make(map[string]error, len(results))
	for line, res := range results {
		byLine[line] = res.result
		if res.err != nil {
			errs[line] = res.err
		}
	}
	return &execxtest.Runner{ByLine: byLine, Errs: errs}
}
