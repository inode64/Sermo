package execx

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCommandRunnerStdout(t *testing.T) {
	res, err := CommandRunner{}.Run(context.Background(), "sh", "-c", "printf hello")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Stdout != "hello" {
		t.Errorf("stdout = %q, want %q", res.Stdout, "hello")
	}
	if res.Stderr != "" {
		t.Errorf("stderr = %q, want empty", res.Stderr)
	}
	if res.ExitCode != 0 {
		t.Errorf("exit code = %d, want 0", res.ExitCode)
	}
	if res.Duration <= 0 {
		t.Errorf("duration = %v, want > 0", res.Duration)
	}
}

func TestCommandRunnerStderr(t *testing.T) {
	res, err := CommandRunner{}.Run(context.Background(), "sh", "-c", "printf oops >&2")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Stderr != "oops" {
		t.Errorf("stderr = %q, want %q", res.Stderr, "oops")
	}
}

func TestCommandRunnerExitCode(t *testing.T) {
	res, err := CommandRunner{}.Run(context.Background(), "sh", "-c", "exit 3")
	if err == nil {
		t.Fatal("expected an error for non-zero exit")
	}
	if res.ExitCode != 3 {
		t.Errorf("exit code = %d, want 3", res.ExitCode)
	}
	if !strings.Contains(err.Error(), "exit code 3") {
		t.Errorf("error = %q, want it to mention exit code 3", err)
	}
}

func TestCommandRunnerTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := CommandRunner{}.Run(ctx, "sleep", "5")
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "timeout after") {
		t.Errorf("error = %q, want timeout after duration", err.Error())
	}
	if res.ExitCode != -1 {
		t.Errorf("exit code = %d, want -1 on timeout", res.ExitCode)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v, expected the context to cancel it promptly", elapsed)
	}
}

func TestRunnerOrDefault(t *testing.T) {
	if _, ok := RunnerOrDefault(nil).(CommandRunner); !ok {
		t.Fatalf("RunnerOrDefault(nil) did not return CommandRunner")
	}
	runner := basicRunner{}
	if got := RunnerOrDefault(runner); got != runner {
		t.Fatalf("RunnerOrDefault() = %T, want supplied runner", got)
	}
}

func TestCommandRunnerTimeoutKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	env := []string{
		"PATH=/bin:/usr/bin",
		"SERMO_CHILD_PID=" + pidFile,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := CommandRunner{}.RunEnv(ctx, env, "sh", "-c", `sleep 5 & printf '%s' "$!" > "$SERMO_CHILD_PID"; wait`)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("took %v; child process kept command pipes open after timeout", elapsed)
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse child pid %q: %v", data, err)
	}
	if processStillExists(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("child process %d survived command timeout", pid)
	}
}

const (
	envHelperJoinPGID = "SERMO_EXECX_HELPER_JOIN_PGID"
	envHelperReady    = "SERMO_EXECX_HELPER_READY"
)

// TestHelperProcessJoinsGroup is not a test on its own: run as a command by
// TestCommandRunnerTimeoutKillsOnlyTheStartedGroup, it moves itself into the
// process group the parent names, reports its pid and waits to be killed.
func TestHelperProcessJoinsGroup(t *testing.T) {
	pgid, err := strconv.Atoi(os.Getenv(envHelperJoinPGID))
	if err != nil {
		return
	}
	if err := syscall.Setpgid(0, pgid); err != nil {
		os.Exit(2)
	}
	// The parent cancels as soon as the file exists: it must never be there
	// without the pid in it.
	ready := os.Getenv(envHelperReady)
	if err := os.WriteFile(ready+".tmp", []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		os.Exit(3)
	}
	if err := os.Rename(ready+".tmp", ready); err != nil {
		os.Exit(4)
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

// A command still shares its parent's session, so it may move into another
// group of that session — the daemon's own among them — before its deadline.
// The timeout must kill the group it was started in and the command itself,
// never the group it moved to. A decoy group stands in for the daemon's.
func TestCommandRunnerTimeoutKillsOnlyTheStartedGroup(t *testing.T) {
	decoy := exec.Command("sleep", "30")
	decoy.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := decoy.Start(); err != nil {
		t.Fatalf("start decoy: %v", err)
	}
	decoyExited := make(chan struct{})
	go func() {
		_ = decoy.Wait()
		close(decoyExited)
	}()
	defer func() {
		_ = decoy.Process.Kill()
		<-decoyExited
	}()

	ready := filepath.Join(t.TempDir(), "ready")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Cancel only once the command has left its group, so the kill is the one
	// under test rather than a race with the move.
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(ready); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	env := []string{
		envHelperJoinPGID + "=" + strconv.Itoa(decoy.Process.Pid),
		envHelperReady + "=" + ready,
	}
	_, err := CommandRunner{}.RunEnv(ctx, env, os.Args[0], "-test.run=^TestHelperProcessJoinsGroup$")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the cancellation", err)
	}

	select {
	case <-decoyExited:
		t.Fatal("cancellation killed the group the command moved into")
	case <-time.After(200 * time.Millisecond):
	}
	data, err := os.ReadFile(ready)
	if err != nil {
		t.Fatalf("read helper pid: %v", err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatalf("parse helper pid %q: %v", data, err)
	}
	if processStillExists(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("command %d survived its cancellation", pid)
	}
}

// A probe that leaves a daemon behind is the production incident in miniature:
// `influxd version` autolaunched a D-Bus session daemon that survived every
// probe, one leaked inotify instance per sampling round until uid 0 hit
// fs.inotify.max_user_instances and the host could not start a user manager.
func TestRunProbeCollectsSurvivingProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "daemon.pid")

	// The probe exits immediately; the daemon it detached keeps running.
	res, err := CommandRunner{}.RunProbe(context.Background(), "sh", "-c",
		`sleep 30 >/dev/null 2>&1 </dev/null & printf '%s' "$!" > `+pidFile+`; echo version 1.2.3`)
	if err != nil {
		t.Fatalf("probe failed: %v (%+v)", err, res)
	}
	if got := strings.TrimSpace(res.Stdout); got != "version 1.2.3" {
		t.Fatalf("stdout = %q, want the probe output", got)
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read daemon pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse daemon pid %q: %v", data, err)
	}
	// The kill is asynchronous to the daemon's own exit; give it a moment.
	for range 50 {
		if !processStillExists(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("daemon %d survived the probe", pid)
}

// `killall -HUP NAME`, meant for the daemon, also reaches the probe of the same
// name. Every other command keeps the default mask: a daemon an operation starts
// must see its own reload signal, also when a probe ran just before on its thread.
func TestOnlyProbesStartWithHangupBlocked(t *testing.T) {
	res, err := CommandRunner{}.RunProbe(t.Context(), "sh", "-c", "kill -HUP $$; echo version 1.2.3")
	if err != nil || strings.TrimSpace(res.Stdout) != "version 1.2.3" {
		t.Fatalf("probe = %+v, %v; want its output despite the hangup", res, err)
	}
	const hangupBit = 1
	for _, tc := range []struct {
		name string
		run  func(context.Context, string, ...string) (Result, error)
		want bool
	}{
		{name: "probe", run: CommandRunner{}.RunProbe, want: true},
		{name: "command", run: CommandRunner{}.Run},
	} {
		res, err := tc.run(t.Context(), "sed", "-n", "s/^SigBlk:[[:space:]]*//p", "/proc/self/status")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		blocked, err := strconv.ParseUint(strings.TrimSpace(res.Stdout), 16, 64)
		if err != nil {
			t.Fatalf("%s: parse the blocked signals: %v", tc.name, err)
		}
		if got := blocked&hangupBit != 0; got != tc.want {
			t.Errorf("%s: SIGHUP blocked = %v, want %v (mask %x)", tc.name, got, tc.want, blocked)
		}
	}
}

// Run must keep leaving background work alone: an operator hook may detach a
// process on purpose, so only probes collect their group.
func TestRunLeavesBackgroundWorkAlone(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "background.pid")

	_, err := CommandRunner{}.Run(context.Background(), "sh", "-c",
		`sleep 30 >/dev/null 2>&1 </dev/null & printf '%s' "$!" > `+pidFile)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read background pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse background pid %q: %v", data, err)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	if !processStillExists(pid) {
		t.Fatalf("background process %d was collected by a plain Run", pid)
	}
}

func TestRunAcceptsSuccessfulCommandWithInheritedOutputPipe(t *testing.T) {
	start := time.Now()
	res, err := CommandRunner{}.Run(context.Background(), "sh", "-c", "sleep 3 &")
	if err != nil {
		t.Fatalf("successful parent with inherited output pipe failed: %v (%+v)", err, res)
	}
	if res.ExitCode != ExitCodeSuccess {
		t.Fatalf("exit code = %d, want %d", res.ExitCode, ExitCodeSuccess)
	}
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Fatalf("runner waited for background descendant: %v", elapsed)
	}
}

// Every command carries a set-but-unusable session bus address, so no tool can
// autolaunch its own bus daemon.
func TestSessionBusAutolaunchIsDisabled(t *testing.T) {
	res, err := CommandRunner{}.Run(context.Background(), "sh", "-c", `printf '%s' "$DBUS_SESSION_BUS_ADDRESS"`)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if res.Stdout != sessionBusAddressDisabled {
		t.Fatalf("DBUS_SESSION_BUS_ADDRESS = %q, want %q", res.Stdout, sessionBusAddressDisabled)
	}

	// A caller-supplied environment keeps its own variables and still gets the override.
	res, err = CommandRunner{}.RunEnv(context.Background(),
		[]string{"PATH=/bin:/usr/bin", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/0/bus", "KEEP=yes"},
		"sh", "-c", `printf '%s|%s' "$DBUS_SESSION_BUS_ADDRESS" "$KEEP"`)
	if err != nil {
		t.Fatalf("run with env failed: %v", err)
	}
	if want := sessionBusAddressDisabled + "|yes"; res.Stdout != want {
		t.Fatalf("stdout = %q, want %q", res.Stdout, want)
	}
}

func TestCommandRunnerNotFound(t *testing.T) {
	res, err := CommandRunner{}.Run(context.Background(), "sermo-no-such-command-xyz")
	if err == nil {
		t.Fatal("expected an error for a missing command")
	}
	if res.ExitCode != -1 {
		t.Errorf("exit code = %d, want -1 when the command cannot start", res.ExitCode)
	}
}

func processStillExists(pid int) bool {
	for range 20 {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

func TestIsCommandNotFound(t *testing.T) {
	res, err := CommandRunner{}.Run(context.Background(), "sermo-no-such-command-xyz")
	if !IsCommandNotFound(err) || res.ExitCode != ExitCodeRunFailure {
		t.Fatalf("missing command: res=%+v err=%v, want a not-found run failure", res, err)
	}
	for _, err := range []error{nil, errors.New("exit 1"), context.DeadlineExceeded} {
		if IsCommandNotFound(err) {
			t.Errorf("IsCommandNotFound(%v) = true, want false", err)
		}
	}
}

func TestOSLookup(t *testing.T) {
	path, err := OSLookup{}.LookPath("sh")
	if err != nil {
		t.Fatalf("LookPath(sh): %v", err)
	}
	if path == "" {
		t.Error("LookPath(sh) returned an empty path")
	}

	if _, err := (OSLookup{}).LookPath("sermo-no-such-command-xyz"); err == nil {
		t.Error("expected LookPath to fail for a missing command")
	} else if !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("error = %v, want it to wrap exec.ErrNotFound", err)
	}
}

func TestPackageRun(t *testing.T) {
	t.Run("applies timeout when given", func(t *testing.T) {
		start := time.Now()
		_, err := Run(context.Background(), CommandRunner{}, 30*time.Millisecond, "sleep", "2")
		if err == nil {
			t.Fatal("expected timeout error")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Errorf("took too long (%v); timeout was not effective", elapsed)
		}
	})

	t.Run("timeout=0 uses parent ctx as-is (no extra deadline added)", func(t *testing.T) {
		// We can't easily assert "no deadline was added" from outside without
		// inspecting the child, but we can at least prove it doesn't blow up
		// and that a very quick command succeeds.
		res, err := Run(context.Background(), CommandRunner{}, 0, "sh", "-c", "printf ok")
		if err != nil {
			t.Fatalf("unexpected error with timeout=0: %v", err)
		}
		if res.Stdout != "ok" {
			t.Errorf("stdout = %q, want ok", res.Stdout)
		}
	})

	t.Run("respects already-deadlined parent even with long timeout arg", func(t *testing.T) {
		parent, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := Run(parent, CommandRunner{}, 5*time.Second, "sleep", "2")
		if err == nil {
			t.Fatal("expected deadline from parent to win")
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Errorf("parent deadline was not effective (took %v)", elapsed)
		}
	})
}

func TestPackageRunUser(t *testing.T) {
	t.Run("rejects runners that do not implement UserRunner", func(t *testing.T) {
		res, err := RunUser(context.Background(), basicRunner{}, 0, "postgres", "echo", "hi")
		if err == nil || !strings.Contains(err.Error(), "does not support user") {
			t.Fatalf("expected missing UserRunner support, got: %v", err)
		}
		if res.ExitCode != -1 {
			t.Fatalf("reject exit code = %d, want -1 (run failure, not a real exit)", res.ExitCode)
		}
	})

	t.Run("unknown user fails before command starts", func(t *testing.T) {
		res, err := RunUser(context.Background(), CommandRunner{}, time.Second, "sermo-no-such-user-xyz", "sh", "-c", "exit 0")
		if err == nil {
			t.Fatal("expected unknown user error")
		}
		if res.ExitCode != -1 {
			t.Fatalf("exit code = %d, want -1", res.ExitCode)
		}
		if !strings.Contains(err.Error(), "command user") {
			t.Fatalf("error = %q, want command user detail", err)
		}
	})
}

func TestCommandRunnerRunEnv(t *testing.T) {
	t.Run("custom env is passed to command", func(t *testing.T) {
		res, err := CommandRunner{}.RunEnv(context.Background(),
			[]string{"CUSTOM_VAR=from_test", "PATH=/bin"},
			"sh", "-c", "printf %s $CUSTOM_VAR")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Stdout != "from_test" {
			t.Errorf("stdout = %q, want from_test (custom env was not used)", res.Stdout)
		}
	})

	t.Run("nil env inherits process environment (like normal Run)", func(t *testing.T) {
		// We set a unique var in the test process and verify the child sees it.
		unique := "SERMO_TEST_HOOK_ENV_" + time.Now().Format("20060102150405")
		t.Setenv(unique, "inherited")

		res, err := CommandRunner{}.RunEnv(context.Background(), nil, "sh", "-c", "printf %s $"+unique)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Stdout != "inherited" {
			t.Errorf("stdout = %q, want inherited (nil env should inherit)", res.Stdout)
		}
	})
}

func TestPackageRunEnv(t *testing.T) {
	t.Run("applies timeout and custom env", func(t *testing.T) {
		env := []string{"HOOK_VAR=hook_value"}
		start := time.Now()
		_, err := RunEnv(context.Background(), CommandRunner{}, env, 40*time.Millisecond, "sleep", "1")
		if err == nil {
			t.Fatal("expected timeout")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Errorf("timeout was not effective")
		}
	})

	t.Run("rejects runners that do not implement EnvRunner", func(t *testing.T) {
		// A minimal runner that only implements Runner, not EnvRunner.
		basic := basicRunner{}
		_, err := RunEnv(context.Background(), basic, nil, 0, "echo", "hi")
		if err == nil || !strings.Contains(err.Error(), "does not support custom environment") {
			t.Errorf("expected error about missing EnvRunner support, got: %v", err)
		}
	})

	t.Run("success path with timeout>0 and timeout=0 for quick command", func(t *testing.T) {
		env := []string{"REVIEW_VAR=from_review_test"}
		// timeout=0: parent as-is
		res, err := RunEnv(context.Background(), CommandRunner{}, env, 0, "sh", "-c", "printf $REVIEW_VAR")
		if err != nil {
			t.Fatalf("RunEnv timeout=0 quick: %v", err)
		}
		if res.Stdout != "from_review_test" {
			t.Errorf("stdout = %q, want from_review_test", res.Stdout)
		}
		// positive timeout that succeeds
		res, err = RunEnv(context.Background(), CommandRunner{}, env, 2*time.Second, "sh", "-c", "printf ok")
		if err != nil {
			t.Fatalf("RunEnv positive-timeout quick: %v", err)
		}
		if res.Stdout != "ok" {
			t.Errorf("stdout = %q, want ok", res.Stdout)
		}
	})
}

// basicRunner is a test double that only satisfies Runner (not EnvRunner).
type basicRunner struct{}

func (basicRunner) Run(ctx context.Context, name string, args ...string) (Result, error) {
	return Result{}, nil
}

// A signal leaves a command with no exit status, so the run stays a run failure
// for every caller that must not trust its output, and the error names what
// happened instead of a synthetic exit code.
func TestCommandRunnerReportsSignalDeath(t *testing.T) {
	res, err := CommandRunner{}.Run(context.Background(), "sh", "-c", "kill -KILL $$")
	if !errors.Is(err, ErrKilledBySignal) {
		t.Fatalf("error = %v, want ErrKilledBySignal", err)
	}
	if res.ExitCode != ExitCodeRunFailure {
		t.Fatalf("exit code = %d, want the run failure marker", res.ExitCode)
	}
	if got, want := OperatorFailure(err, res, 0), "killed by signal 9 (killed)"; got != want {
		t.Fatalf("operator failure = %q, want %q", got, want)
	}
}

// The cap protects the daemon, not the command: every byte past it is accepted
// and dropped, so the pipe keeps draining and the command ends on its own.
func TestLockedBufferKeepsTheFirstBytesAndDrainsTheRest(t *testing.T) {
	var buffer lockedBuffer
	chunk := bytes.Repeat([]byte{'x'}, 1<<20)
	for range MaxCommandOutput>>20 + 2 {
		if n, err := buffer.Write(chunk); n != len(chunk) || err != nil {
			t.Fatalf("Write = %d, %v, want the whole chunk accepted", n, err)
		}
	}
	if got := len(buffer.String()); got != MaxCommandOutput {
		t.Fatalf("kept %d bytes, want %d", got, MaxCommandOutput)
	}
}

func TestCommandRunnerFinishesPastTheOutputCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := CommandRunner{}.Run(ctx, "head", "-c", strconv.Itoa(MaxCommandOutput+1<<20), "/dev/zero")
	if err != nil || res.ExitCode != ExitCodeSuccess {
		t.Fatalf("Run = exit %d, %v, want a clean exit", res.ExitCode, err)
	}
	if got := len(res.Stdout); got != MaxCommandOutput {
		t.Fatalf("kept %d bytes, want %d", got, MaxCommandOutput)
	}
}
