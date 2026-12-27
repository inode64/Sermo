package app

import (
	"context"
	"slices"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
)

// HookRunnerFunc adapts a plain error-returning function to HookRunner; the
// returned Result is the zero value (a clean exit 0), so test stubs that signal
// failure by returning a non-nil error keep working unchanged. It exists only
// for tests, so it lives here rather than in the production hook.go.
type HookRunnerFunc func(ctx context.Context, argv []string, env map[string]string, timeout time.Duration) error

// RunHook calls the adapted function, mapping its error to a (zero Result, err).
func (f HookRunnerFunc) RunHook(ctx context.Context, argv []string, env map[string]string, timeout time.Duration) (execx.Result, error) {
	return execx.Result{}, f(ctx, argv, env, timeout)
}

// stubHookRunner returns a fixed result/error, for exercising HookSpec.Run's
// exit-code and stdout/stderr assertions without spawning a process.
type stubHookRunner struct {
	res execx.Result
	err error
}

func (s stubHookRunner) RunHook(context.Context, []string, map[string]string, time.Duration) (execx.Result, error) {
	return s.res, s.err
}

func TestHookSpecRunExpectations(t *testing.T) {
	emptyStderr, warning := checks.ParseOutputMatcher(map[string]any{"op": "==", "value": ""})
	if warning != "" {
		t.Fatal(warning)
	}
	cases := []struct {
		name    string
		spec    HookSpec
		res     execx.Result
		err     error
		wantErr bool
	}{
		{"default exit 0 ok", HookSpec{Command: []string{"x"}}, execx.Result{ExitCode: 0}, nil, false},
		{"default exit nonzero fails", HookSpec{Command: []string{"x"}}, execx.Result{ExitCode: 1, Stderr: "boom\n"}, nil, true},
		{"expect_exit matches nonzero", HookSpec{Command: []string{"x"}, ExpectExit: []int{2}}, execx.Result{ExitCode: 2}, nil, false},
		{"expect_exit matches one of several exits", HookSpec{Command: []string{"x"}, ExpectExit: []int{0, 2}}, execx.Result{ExitCode: 2}, nil, false},
		{"expect_exit mismatch", HookSpec{Command: []string{"x"}, ExpectExit: []int{2}}, execx.Result{ExitCode: 0}, nil, true},
		{"stdout substring ok", HookSpec{Command: []string{"x"}, Stdout: checks.OutputMatcher{Substring: "done"}}, execx.Result{Stdout: "all done\n"}, nil, false},
		{"stdout substring missing", HookSpec{Command: []string{"x"}, Stdout: checks.OutputMatcher{Substring: "done"}}, execx.Result{Stdout: "nope\n"}, nil, true},
		{"stderr op ok", HookSpec{Command: []string{"x"}, Stderr: emptyStderr}, execx.Result{Stderr: ""}, nil, false},
		{"stderr op fail", HookSpec{Command: []string{"x"}, Stderr: emptyStderr}, execx.Result{Stderr: "warn\n"}, nil, true},
		{"runner error is fatal", HookSpec{Command: []string{"x"}}, execx.Result{ExitCode: -1}, context.DeadlineExceeded, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.spec.Run(context.Background(), stubHookRunner{res: c.res, err: c.err}, nil)
			if (err != nil) != c.wantErr {
				t.Fatalf("Run() err = %v, wantErr %v", err, c.wantErr)
			}
		})
	}
}

func TestHookRunnerPassesArgvEnvTimeout(t *testing.T) {
	var gotArgv []string
	var gotEnv map[string]string
	var gotTimeout time.Duration
	runner := HookRunnerFunc(func(_ context.Context, argv []string, env map[string]string, timeout time.Duration) error {
		gotArgv, gotEnv, gotTimeout = argv, env, timeout
		return nil
	})

	spec := HookSpec{Command: []string{"/bin/echo", "hi"}, Timeout: 5 * time.Second}
	err := spec.Run(context.Background(), runner, map[string]string{"SERMO_WATCH": "storage-root"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(gotArgv) != 2 || gotArgv[0] != "/bin/echo" {
		t.Fatalf("argv = %v", gotArgv)
	}
	if gotEnv["SERMO_WATCH"] != "storage-root" {
		t.Fatalf("env = %v", gotEnv)
	}
	if gotTimeout != 5*time.Second {
		t.Fatalf("timeout = %v", gotTimeout)
	}
}

func TestHookRunnerRejectsEmptyCommand(t *testing.T) {
	spec := HookSpec{}
	err := spec.Run(context.Background(), HookRunnerFunc(func(context.Context, []string, map[string]string, time.Duration) error { return nil }), nil)
	if err == nil {
		t.Fatal("expected error for empty command")
	}
}

func TestOSHookRunnerExecutesViaExecx(t *testing.T) {
	// The hook runs through execx with its argv, the merged environment and its
	// exit status asserted; a scripted runner stands in for the processes.
	fake := &execxtest.Runner{ByName: map[string]execx.Result{
		"/usr/local/bin/ok":   {ExitCode: 0},
		"/usr/local/bin/fail": {ExitCode: 1},
	}}
	spec := HookSpec{Command: []string{"/usr/local/bin/ok", "--now"}, Timeout: time.Second}
	if err := spec.Run(context.Background(), OSHookRunner{Runner: fake}, map[string]string{"SERMO_WATCH": "test-watch"}); err != nil {
		t.Fatalf("successful hook failed: %v", err)
	}
	calls := fake.Calls()
	if len(calls) != 1 || calls[0].Line() != "/usr/local/bin/ok --now" || !slices.Contains(calls[0].Env, "SERMO_WATCH=test-watch") {
		t.Fatalf("calls = %+v, want the argv with SERMO_WATCH in its environment", calls)
	}

	// A non-zero exit surfaces as an error.
	spec = HookSpec{Command: []string{"/usr/local/bin/fail"}, Timeout: time.Second}
	if err := spec.Run(context.Background(), OSHookRunner{Runner: fake}, nil); err == nil {
		t.Fatal("hook exiting 1 should have returned an error")
	}
}

// The output of a failing command reaches its hook in SERMO_OUTPUT. The kernel
// refuses to start a program with a NUL in its environment, so one in that output
// must not keep the hook from running.
func TestOSHookRunnerDropsNULFromValues(t *testing.T) {
	fake := &execxtest.Runner{}
	if _, err := (OSHookRunner{Runner: fake}).RunHook(t.Context(), []string{"/usr/local/bin/ok"}, map[string]string{"SERMO_OUTPUT": "a.log\x00b.log"}, time.Second); err != nil {
		t.Fatal(err)
	}
	if calls := fake.Calls(); len(calls) != 1 || !slices.Contains(calls[0].Env, "SERMO_OUTPUT=a.log b.log") {
		t.Fatalf("calls = %+v, want SERMO_OUTPUT without the NUL", calls)
	}
}

// hangingRunner blocks every command until its context ends, as a hung hook
// would, and reports the cancellation the way the real runner does.
type hangingRunner struct{}

func (hangingRunner) Run(ctx context.Context, _ string, _ ...string) (execx.Result, error) {
	<-ctx.Done()
	return execx.Result{ExitCode: execx.ExitCodeRunFailure}, ctx.Err()
}

func (r hangingRunner) RunEnv(ctx context.Context, _ []string, name string, args ...string) (execx.Result, error) {
	return r.Run(ctx, name, args...)
}

func TestOSHookRunnerRespectsTimeout(t *testing.T) {
	// A hook that never returns is cut off by its timeout.
	spec := HookSpec{Command: []string{"/usr/local/bin/hang"}, Timeout: 50 * time.Millisecond}
	start := time.Now()
	err := spec.Run(context.Background(), OSHookRunner{Runner: hangingRunner{}}, nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from long-running hook")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("hook did not respect timeout (took %v)", elapsed)
	}
}

func TestOSHookRunnerWithInjectedExecxRunner(t *testing.T) {
	fake := &execxtest.Runner{
		Default: execx.Result{ExitCode: 0},
	}
	spec := HookSpec{Command: []string{"/bin/echo", "hello"}, Timeout: 123 * time.Second}
	injectedEnv := map[string]string{
		"SERMO_WATCH": "my-watch",
		"SERMO_FOO":   "bar",
	}
	err := spec.Run(context.Background(), OSHookRunner{Runner: fake}, injectedEnv)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fake.Calls()) != 1 {
		t.Fatalf("expected 1 call to execx, got %d", len(fake.Calls()))
	}
	call := fake.Calls()[0]
	if call.Name != "/bin/echo" || len(call.Args) != 1 || call.Args[0] != "hello" {
		t.Fatalf("bad argv passed to execx: name=%s args=%v", call.Name, call.Args)
	}
	// Verify that the full env passed to execx contains both os.Environ() base + injected SERMO_ vars
	hasWatch := false
	hasFoo := false
	for _, e := range call.Env {
		if e == "SERMO_WATCH=my-watch" {
			hasWatch = true
		}
		if e == "SERMO_FOO=bar" {
			hasFoo = true
		}
	}
	if !hasWatch || !hasFoo {
		t.Fatalf("injected SERMO_ vars not found in env passed to execx; env had %d entries, sample: %v", len(call.Env), call.Env[:min(5, len(call.Env))])
	}
}

func TestOSHookRunnerRejectsRunnerWithoutEnvironmentSupport(t *testing.T) {
	runner := execxtest.Outputs("unexpected")
	_, err := (OSHookRunner{Runner: execxtest.RunOnly{Runner: runner}}).RunHook(t.Context(), []string{"probe"}, map[string]string{"SERMO_WATCH": "test"}, time.Second)
	if err == nil || len(runner.Calls()) != 0 {
		t.Fatalf("unsupported environment runner: err=%v calls=%v", err, runner.Calls())
	}
}
