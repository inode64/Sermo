package mcp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
)

func TestSudoCallerRunsTheFixedHelper(t *testing.T) {
	for _, tc := range []struct {
		client string
		want   string
	}{
		{want: "/usr/bin/sudo -n -- /usr/bin/sermoctl mcp-helper"},
		{client: "oncall", want: "/usr/bin/sudo -n -- /usr/bin/sermoctl mcp-helper --client=oncall"},
	} {
		runner := &execxtest.Runner{Default: execx.Result{Stdout: `{"tools":["services"]}` + "\n"}}
		reply, err := SudoCaller(runner, tc.client)(context.Background(), Request{Tool: toolServices, Arguments: map[string]string{"limit": "5"}})
		if err != nil || !slices.Equal(reply.Tools, []string{"services"}) {
			t.Fatalf("SudoCaller() = %+v, %v", reply, err)
		}
		calls := runner.Calls()
		if len(calls) != 1 || calls[0].Line() != tc.want {
			t.Fatalf("calls = %q, want %q", runner.Lines(), tc.want)
		}
		if calls[0].Input != `{"arguments":{"limit":"5"},"tool":"services"}`+"\n" || !slices.Equal(calls[0].Env, helperEnvironment()) {
			t.Errorf("input = %q, env = %q", calls[0].Input, calls[0].Env)
		}
		if !runner.SawDeadline() {
			t.Error("the helper ran without a deadline")
		}
	}
}

// A client that stops waiting does not end the root helper's call: killing
// sudo would leave the helper running while the session takes another call.
func TestSudoCallerWaitsForTheHelper(t *testing.T) {
	runner := &execxtest.Runner{RespectContext: true, Default: execx.Result{Stdout: `{"tools":["services"]}` + "\n"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reply, err := SudoCaller(runner, "")(ctx, Request{})
	if err != nil || !slices.Equal(reply.Tools, []string{"services"}) || !runner.SawDeadline() {
		t.Errorf("SudoCaller() after cancel = %+v, %v; deadline %v", reply, err, runner.SawDeadline())
	}
}

// A helper that refuses to serve exits non-zero but answers why; sudo's own
// failure, or anything that is not one reply, reads as a broken helper.
func TestSudoCallerReadsOnlyAHelperReply(t *testing.T) {
	failed := errors.New("exit status 1")
	for _, tc := range []struct {
		err    error
		name   string
		stdout string
		stderr string
		reason string
		want   Reply
		broken bool
	}{
		{name: "refused with a reason", stdout: `{"error":"tool sessions needs the access level backup"}`, err: failed,
			want: Reply{Error: "tool sessions needs the access level backup"}},
		{name: "sudo asked for a password", stderr: "sudo: a password is required\n", err: failed, broken: true,
			reason: "the root helper failed (sudo: a password is required); check"},
		{name: "control characters in the message", stderr: "\n sudo: \x1b[31mno\x1b[0m\nsecond line\n", err: failed, broken: true,
			reason: "the root helper failed (sudo: [31mno[0m); check"},
		{name: "no message", err: failed, broken: true, reason: "the root helper failed; check"},
		{name: "not a reply", stdout: "sudo: a terminal is required\n", broken: true},
		{name: "unknown field", stdout: `{"tools":[],"shell":"x"}`, broken: true},
		{name: "two replies", stdout: `{"tools":[]}{"tools":[]}`, broken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &execxtest.Runner{Default: execx.Result{Stdout: tc.stdout, Stderr: tc.stderr}, Err: tc.err}
			reply, err := SudoCaller(runner, "")(context.Background(), Request{})
			if tc.broken {
				if !errors.Is(err, errHelper) || !strings.HasPrefix(err.Error(), tc.reason) {
					t.Errorf("SudoCaller() = %+v, %v; want %v starting %q", reply, err, errHelper, tc.reason)
				}
				return
			}
			if err != nil || reply.Error != tc.want.Error {
				t.Errorf("SudoCaller() = %+v, %v; want %+v", reply, err, tc.want)
			}
		})
	}
}
