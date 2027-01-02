// Package execx runs external commands with timeout and output handling.
package execx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// CommandDidNotStart is the operator-facing message when execx marks a run
// failure (ExitCodeRunFailure) but provides no underlying error detail.
const CommandDidNotStart = "command did not start"

const (
	// ExitCodeSuccess is the conventional successful process exit code.
	ExitCodeSuccess = 0
	// ExitCodeRunFailure is the synthetic exit code of a run that produced no exit
	// status: a start, timeout or runner failure, or a signal death.
	ExitCodeRunFailure = -1
	// NoTimeout disables execx's additional per-command deadline.
	NoTimeout time.Duration = 0
)

const (
	commandRunErrorPrefix        = "run "
	commandRunErrorSeparator     = ": "
	commandRunErrorFormat        = commandRunErrorPrefix + "%s" + commandRunErrorSeparator + "%w"
	commandRunExitCodeFormat     = commandRunErrorPrefix + "%s" + commandRunErrorSeparator + "exit code %d"
	commandRunSignalFormat       = commandRunErrorPrefix + "%s" + commandRunErrorSeparator + "%w %d (%s)"
	commandRunTimeoutAfterFormat = commandRunErrorPrefix + "%s" + commandRunErrorSeparator + "timeout after %s: %w"
	commandRunTimeoutFormat      = commandRunErrorPrefix + "%s" + commandRunErrorSeparator + "timeout: %w"
	commandWaitDelay             = 2 * time.Second

	// sessionBusAddressDisabled is a set-but-unusable D-Bus session address. Any
	// value suppresses autolaunch; an unusable one also makes a tool that really
	// wants the bus fail fast instead of running its own dbus-launch.
	sessionBusAddressPrefix   = "DBUS_SESSION_BUS_ADDRESS="
	sessionBusAddressDisabled = "disabled:"
)

// MaxCommandOutput bounds what one stream of one command keeps in memory: a
// verbose tool could otherwise grow the daemon by gigabytes within its timeout.
const MaxCommandOutput = 16 << 20

// ErrKilledBySignal marks a command that started and died from a signal. Its
// exit code stays ExitCodeRunFailure: there is no exit status, and what it
// printed may stop anywhere. A caller for which the command is the verdict
// tests this error to tell a crash from a command that never ran.
var ErrKilledBySignal = errors.New("killed by signal")

// Result contains the observable result of an external command.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Duration time.Duration
}

// Runner executes external commands. Callers must pass a context with a timeout
// (or use the package Run helper below).
//
// It serves only the cases where Go has no native API (AGENTS.md
// "Execution"). It always invokes an argv directly — never a shell — so
// check/hook commands cannot be subject to shell injection.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (Result, error)
}

// RunnerOrDefault returns runner, or the native command runner when runner is nil.
//
//nolint:ireturn // The function preserves the caller-supplied Runner abstraction.
func RunnerOrDefault(runner Runner) Runner {
	if runner == nil {
		return CommandRunner{}
	}
	return runner
}

// UserRunner is implemented by runners that can execute a command as a specific
// OS user. The user value is a username or numeric UID resolved on the host.
type UserRunner interface {
	Runner
	RunUser(ctx context.Context, user, name string, args ...string) (Result, error)
}

// CommandRunner executes commands through os/exec (argv only, no shell).
type CommandRunner struct{}

// Run executes name with args and captures stdout/stderr.
func (r CommandRunner) Run(ctx context.Context, name string, args ...string) (Result, error) {
	return r.run(ctx, "", name, args, nil, "", false)
}

// RunUser executes name with args as user and captures stdout/stderr.
func (r CommandRunner) RunUser(ctx context.Context, user, name string, args ...string) (Result, error) {
	return r.run(ctx, user, name, args, nil, "", false)
}

// run is the one body behind Run/RunUser and their probe twins: an empty user
// keeps the daemon's own identity, and probe shields a read-only observation from
// SIGHUP (see startProbe) and collects whatever it leaves running (see
// reapProcessGroup).
func (CommandRunner) run(ctx context.Context, user, name string, args, env []string, input string, probe bool) (Result, error) {
	start := time.Now()
	//nolint:gosec // G204: argv comes from operator-configured checks/hooks via execx; no shell
	cmd := exec.CommandContext(ctx, name, args...)
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	if len(env) > 0 {
		cmd.Env = env
	}
	if user != "" {
		if err := prepareCommandUser(cmd, user); err != nil {
			return Result{ExitCode: ExitCodeRunFailure, Duration: time.Since(start)}, err
		}
	}
	prepareCommandRuntime(cmd)
	return runPrepared(ctx, cmd, start, name, probe)
}

// RunEnv is like Run, but allows providing a completely custom environment
// (instead of inheriting the current process environment). If env is nil or
// empty, it behaves like Run (inherits os.Environ).
func (CommandRunner) RunEnv(ctx context.Context, env []string, name string, args ...string) (Result, error) {
	return CommandRunner{}.run(ctx, "", name, args, env, "", false)
}

// RunInputEnv keeps sensitive resolved configuration off argv and disk.
func (r CommandRunner) RunInputEnv(ctx context.Context, input string, env []string, name string, args ...string) (Result, error) {
	return r.run(ctx, "", name, args, env, input, false)
}

// InputEnvRunner can supply both a resolved document and a controlled environment.
type InputEnvRunner interface {
	Runner
	RunInputEnv(ctx context.Context, input string, env []string, name string, args ...string) (Result, error)
}

// RunProbe is Run for a read-only observation: the command runs with SIGHUP
// blocked (see startProbe), and after it exits the rest of its process group is
// collected. See reapProcessGroup for why a probe must not be allowed to leave a
// daemon behind.
func (r CommandRunner) RunProbe(ctx context.Context, name string, args ...string) (Result, error) {
	return r.run(ctx, "", name, args, nil, "", true)
}

// RunProbeUser is RunProbe for a probe that must run as a specific OS user.
func (r CommandRunner) RunProbeUser(ctx context.Context, user, name string, args ...string) (Result, error) {
	return r.run(ctx, user, name, args, nil, "", true)
}

func prepareCommandRuntime(cmd *exec.Cmd) {
	prepareCommandProcessGroup(cmd)
	cmd.Env = withSessionBusDisabled(cmd.Env)
	cmd.Cancel = func() error {
		return cancelCommandProcessGroup(cmd)
	}
	cmd.WaitDelay = commandWaitDelay
}

// withSessionBusDisabled pins DBUS_SESSION_BUS_ADDRESS so no command can
// autolaunch a D-Bus session bus. A tool that wants one and finds the variable
// unset starts its own `dbus-launch`, and that session daemon then outlives the
// command for the life of the host, holding an inotify instance each time. None
// of Sermo's commands need a session bus, and a set-but-unusable address makes
// the attempt fail fast instead of leaking a daemon.
//
// A nil env means the command would have inherited this process's environment,
// so it is materialized here to carry the override.
func withSessionBusDisabled(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, sessionBusAddressPrefix) {
			out = append(out, entry)
		}
	}
	return append(out, sessionBusAddressPrefix+sessionBusAddressDisabled)
}

// runPrepared executes a ready-to-run *exec.Cmd (with Stdout/Stderr and Env
// already configured by the caller) and maps the result/error in the standard
// execx way. It returns after the command context is cancelled even when a child
// is stuck in uninterruptible kernel sleep and cannot be reaped immediately.
func runPrepared(ctx context.Context, cmd *exec.Cmd, start time.Time, displayName string, probe bool) (Result, error) {
	var stdout lockedBuffer
	var stderr lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	startCommand := (*exec.Cmd).Start
	if probe {
		startCommand = startProbe
	}
	if err := startCommand(cmd); err != nil {
		result := commandResult(&stdout, &stderr, start)
		result.ExitCode = ExitCodeRunFailure
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, commandContextError(displayName, result, ctxErr)
		}
		return result, fmt.Errorf(commandRunErrorFormat, displayName, err)
	}

	// Setpgid made the command its group's leader, so its pid is the group id.
	pgid := cmd.Process.Pid
	err := waitOrCancel(ctx, cmd)
	// A successful command may intentionally leave a background descendant that
	// inherited stdout/stderr. os/exec closes those pipes after WaitDelay and
	// returns ErrWaitDelay even though the command itself exited zero. Preserve
	// that successful exit: callers act on the command, not on the lifetime of
	// an unrelated descendant's inherited file descriptor.
	if ctx.Err() == nil && errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	if probe {
		reapProcessGroup(pgid)
	}
	result := commandResult(&stdout, &stderr, start)

	if err == nil {
		return result, nil
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		result.ExitCode = ExitCodeRunFailure
		return result, commandContextError(displayName, result, ctxErr)
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			result.ExitCode = ExitCodeRunFailure
			return result, fmt.Errorf(commandRunSignalFormat, displayName, ErrKilledBySignal, int(status.Signal()), status.Signal())
		}
		result.ExitCode = exitErr.ExitCode()
		return result, fmt.Errorf(commandRunExitCodeFormat, displayName, result.ExitCode)
	}

	result.ExitCode = ExitCodeRunFailure
	return result, fmt.Errorf(commandRunErrorFormat, displayName, err)
}

func commandResult(stdout, stderr *lockedBuffer, start time.Time) Result {
	return Result{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: ExitCodeSuccess,
		Duration: time.Since(start),
	}
}

func waitOrCancel(ctx context.Context, cmd *exec.Cmd) error {
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = cancelCommandProcessGroup(cmd)
		timer := time.NewTimer(commandWaitDelay)
		defer timer.Stop()
		select {
		case err := <-done:
			return err
		case <-timer.C:
			return fmt.Errorf("wait for cancelled command: %w", ctx.Err())
		}
	}
}

func commandContextError(displayName string, result Result, ctxErr error) error {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		if d := result.Duration.Round(time.Millisecond); d > 0 {
			return fmt.Errorf(commandRunTimeoutAfterFormat, displayName, d, ctxErr)
		}
		return fmt.Errorf(commandRunTimeoutFormat, displayName, ctxErr)
	}
	return fmt.Errorf(commandRunErrorFormat, displayName, ctxErr)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write keeps the first MaxCommandOutput bytes and reports every byte accepted:
// the rest is read and dropped so the pipe drains and the command ends by
// itself, instead of blocking on a full pipe or dying of a broken one.
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := MaxCommandOutput - b.buf.Len(); room > 0 {
		_, _ = b.buf.Write(p[:min(len(p), room)]) // bytes.Buffer writes all bytes and never returns an error.
	}
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// CommandLookup finds executable commands.
type CommandLookup interface {
	LookPath(name string) (string, error)
}

// OSLookup finds commands using the current PATH.
type OSLookup struct{}

// LookPath implements CommandLookup.
func (OSLookup) LookPath(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("look up %s: %w", name, err)
	}
	return path, nil
}

// deadline returns a derived context with timeout applied when > 0.
// It always returns a cancel func safe to defer-call (no-op when no new
// deadline is added). Centralizes the WithTimeout pattern used by Run/RunEnv.
func deadline(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}

// bounded applies timeout to ctx and runs call under it. Every Run* variant
// passes through here, so the deadline and the error contract live once: the
// runner's error is returned verbatim, because CommandRunner already names
// the command and an injected runner's error must reach its caller unchanged.
func bounded(ctx context.Context, timeout time.Duration, call func(context.Context) (Result, error)) (Result, error) {
	ctx, cancel := deadline(ctx, timeout)
	defer cancel()
	return call(ctx)
}

// Run is a fortified wrapper that ensures the command runs under a deadline
// and then delegates to r.Run.
//
// Typical usage:
//
//	res, err := execx.Run(ctx, runner, 5*time.Second, "systemctl", "is-active", unit)
//
// If timeout <= 0 the parent's deadline (if any) is used as-is. Callers are
// still encouraged to pass a positive per-command timeout for fast-failing
// probes and queries.
func Run(ctx context.Context, r Runner, timeout time.Duration, name string, args ...string) (Result, error) {
	return bounded(ctx, timeout, func(ctx context.Context) (Result, error) { return r.Run(ctx, name, args...) })
}

// RunUser is the fortified equivalent of Run for a command that must execute as
// a specific OS user. If the runner cannot change users, it fails closed.
func RunUser(ctx context.Context, r Runner, timeout time.Duration, user, name string, args ...string) (Result, error) {
	ur, ok := r.(UserRunner)
	if !ok {
		return Result{ExitCode: ExitCodeRunFailure}, fmt.Errorf("execx: runner does not support user %q", user)
	}
	return bounded(ctx, timeout, func(ctx context.Context) (Result, error) { return ur.RunUser(ctx, user, name, args...) })
}

// EnvRunner is an optional interface implemented by runners that can execute
// commands with a caller-supplied environment (instead of always inheriting
// the current process environment). It is primarily used by hook execution.
type EnvRunner interface {
	Runner
	RunEnv(ctx context.Context, env []string, name string, args ...string) (Result, error)
}

// RunEnv is the fortified equivalent of Run for cases that need a custom
// environment (e.g. hooks that inject SERMO_* variables). A runner that cannot
// take an environment fails closed (in normal Sermo usage hooks always get
// CommandRunner).
func RunEnv(ctx context.Context, r Runner, env []string, timeout time.Duration, name string, args ...string) (Result, error) {
	er, ok := r.(EnvRunner)
	if !ok {
		return Result{}, fmt.Errorf("execx: runner does not support custom environment (got %T)", r)
	}
	return bounded(ctx, timeout, func(ctx context.Context) (Result, error) { return er.RunEnv(ctx, env, name, args...) })
}

// ProbeRunner is an optional interface implemented by runners that collect a
// finished command's process group. Catalog version/preflight probes use it so an
// observation cannot leave a daemon running on the host.
type ProbeRunner interface {
	Runner
	RunProbe(ctx context.Context, name string, args ...string) (Result, error)
	RunProbeUser(ctx context.Context, user, name string, args ...string) (Result, error)
}

// RunProbe is the fortified equivalent of Run for a catalog probe. Unlike
// RunEnv it falls back to r.Run when the runner cannot collect process groups:
// the collection is hardening, not a capability the caller's result depends on,
// so a test fake stays usable.
func RunProbe(ctx context.Context, r Runner, timeout time.Duration, name string, args ...string) (Result, error) {
	if pr, ok := r.(ProbeRunner); ok {
		return bounded(ctx, timeout, func(ctx context.Context) (Result, error) { return pr.RunProbe(ctx, name, args...) })
	}
	return Run(ctx, r, timeout, name, args...)
}

// RunProbeUser is RunProbe for a probe that must execute as a specific OS user.
// It falls back to the plain user run when the runner cannot collect process
// groups, and fails closed when it cannot change users at all.
func RunProbeUser(ctx context.Context, r Runner, timeout time.Duration, user, name string, args ...string) (Result, error) {
	if pr, ok := r.(ProbeRunner); ok {
		return bounded(ctx, timeout, func(ctx context.Context) (Result, error) { return pr.RunProbeUser(ctx, user, name, args...) })
	}
	return RunUser(ctx, r, timeout, user, name, args...)
}

// IsContextErr reports whether err is a context cancellation or deadline.
func IsContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// ContextFailure formats a context deadline or cancel error for operator-facing
// check messages when the timeout is enforced by context.WithTimeout rather than
// execx.Run directly.
func ContextFailure(err error, timeout time.Duration) string {
	return OperatorFailure(err, Result{ExitCode: ExitCodeRunFailure}, timeout)
}

// ContextError wraps ContextFailure as an error, preserving a nil err. For
// callers that propagate the operator-facing message as an error value.
func ContextError(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(ContextFailure(err, NoTimeout))
}

// IsCommandNotFound reports whether a run failed because PATH holds no such
// command: an absent tool, as opposed to one that started and failed. Callers
// outside execx cannot import os/exec to ask.
func IsCommandNotFound(err error) bool {
	return errors.Is(err, exec.ErrNotFound)
}

// FormatContextOrError returns an operator-facing message for context errors, or
// err.Error() for other failures.
func FormatContextOrError(err error, timeout time.Duration) string {
	if IsContextErr(err) {
		return ContextFailure(err, timeout)
	}
	return err.Error()
}

// OperatorFailure formats a command run failure for check, probe and hook status
// messages. ExitCodeRunFailure from execx marks a run failure (timeout, missing
// binary, ...), not a real process exit status. Timeouts are reported as
// "timeout after <duration>" instead of "exit -1" or "context deadline exceeded".
func OperatorFailure(err error, res Result, timeout time.Duration) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		d := timeout
		if d <= 0 && res.Duration > 0 {
			d = res.Duration.Round(time.Millisecond)
		}
		if d > 0 {
			return fmt.Sprintf("timeout after %s", d)
		}
		return "timeout"
	}
	msg := err.Error()
	if after, ok := strings.CutPrefix(msg, commandRunErrorPrefix); ok {
		if _, detail, ok := strings.Cut(after, commandRunErrorSeparator); ok {
			return detail
		}
	}
	return msg
}

// OperatorFailureOr returns the operator-facing failure message, or fallback
// when the runner did not provide one.
func OperatorFailureOr(err error, res Result, timeout time.Duration, fallback string) string {
	if msg := OperatorFailure(err, res, timeout); msg != "" {
		return msg
	}
	return fallback
}
