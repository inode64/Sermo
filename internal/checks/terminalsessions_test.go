package checks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
)

type waitingTerminalSessionRunner struct{}

type terminalSessionSequenceRunner struct {
	results []execx.Result
	calls   [][]string
}

func (r *terminalSessionSequenceRunner) Run(context.Context, string, ...string) (execx.Result, error) {
	return execx.Result{ExitCode: execx.ExitCodeRunFailure}, errors.New("Run must not be used")
}

func (r *terminalSessionSequenceRunner) RunUser(_ context.Context, user, name string, args ...string) (execx.Result, error) {
	r.calls = append(r.calls, append([]string{user, name}, args...))
	if len(r.results) == 0 {
		return execx.Result{ExitCode: execx.ExitCodeRunFailure}, errors.New("unexpected call")
	}
	result := r.results[0]
	r.results = r.results[1:]
	return result, nil
}

func (waitingTerminalSessionRunner) Run(context.Context, string, ...string) (execx.Result, error) {
	return execx.Result{ExitCode: execx.ExitCodeRunFailure}, errors.New("Run must not be used")
}

func (waitingTerminalSessionRunner) RunUser(ctx context.Context, _ string, _ string, _ ...string) (execx.Result, error) {
	<-ctx.Done()
	return execx.Result{ExitCode: execx.ExitCodeRunFailure}, ctx.Err()
}

// asciiLocaleTmuxRunner stands in for a tmux client outside a UTF-8 locale: it
// replaces control characters with underscores, the tabs of the listing format
// included, unless -u forces UTF-8 mode.
type asciiLocaleTmuxRunner struct{ waitingTerminalSessionRunner }

func (asciiLocaleTmuxRunner) RunUser(_ context.Context, _, _ string, args ...string) (execx.Result, error) {
	line := "ops\t0\t1\t200\t$2\t180\t202\t/dev/pts/2\n"
	if args[0] != "-u" {
		line = strings.ReplaceAll(line, "\t", "_")
	}
	return execx.Result{ExitCode: execx.ExitCodeSuccess, Stdout: line}, nil
}

// A daemon inherits whatever locale its init system set, often none, so the
// listing must not depend on it.
func TestTmuxListingSurvivesAClientOutsideAUTF8Locale(t *testing.T) {
	for _, socket := range []string{"", "/tmp/tmux-1000/default"} {
		config := TerminalSessionConfig{Multiplexer: TerminalMultiplexerTmux, Binary: "/usr/bin/tmux", User: "deploy", Socket: socket}
		sample, err := sampleTerminalSessions(context.Background(), asciiLocaleTmuxRunner{}, config)
		if err != nil {
			t.Fatalf("socket %q: sampleTerminalSessions: %v", socket, err)
		}
		if len(sample.Sessions) != 1 || sample.Sessions[0].Name != "ops" {
			t.Fatalf("socket %q: sessions = %+v, want ops", socket, sample.Sessions)
		}
	}
}

func TestTerminalMultiplexerAdapterParsesSessions(t *testing.T) {
	tests := []struct {
		name    string
		config  TerminalSessionConfig
		output  string
		want    []TerminalSession
		wantErr bool
	}{
		{
			name:   "tmux multiple clients and detached",
			config: TerminalSessionConfig{Multiplexer: TerminalMultiplexerTmux, User: "deploy"},
			output: "build\t2\t2\t100\t$1\t90\t201\t/dev/pts/1\nops\t0\t1\t200\t$2\t180\t202\t/dev/pts/2\n",
			want: []TerminalSession{
				{Multiplexer: TerminalMultiplexerTmux, Name: "build", User: "deploy", State: TerminalSessionStateAttached, Windows: 2, ActivityUnix: 100, Identity: "$1:90", PIDs: []int{201}, TTY: "/dev/pts/1"},
				{Multiplexer: TerminalMultiplexerTmux, Name: "ops", User: "deploy", State: TerminalSessionStateDetached, Windows: 1, ActivityUnix: 200, Identity: "$2:180", PIDs: []int{202}, TTY: "/dev/pts/2"},
			},
		},
		{
			name:   "screen states",
			config: TerminalSessionConfig{Multiplexer: TerminalMultiplexerScreen, User: "deploy", StartTicks: func(pid int) (uint64, bool) { return uint64(pid * 10), true }},
			output: "There are screens on:\n\t120.ops\t(Detached)\n\t121.build\t(Attached)\n\t122.pair\t(Multi, attached)\n\t123.batch\t(Multi, detached)\n4 Sockets in /run/screen/S-deploy.\n",
			want: []TerminalSession{
				{Multiplexer: TerminalMultiplexerScreen, Name: "120.ops", User: "deploy", State: TerminalSessionStateDetached, Identity: "120:1200", PIDs: []int{120}},
				{Multiplexer: TerminalMultiplexerScreen, Name: "121.build", User: "deploy", State: TerminalSessionStateAttached, Identity: "121:1210", PIDs: []int{121}},
				{Multiplexer: TerminalMultiplexerScreen, Name: "122.pair", User: "deploy", State: TerminalSessionStateAttached, Identity: "122:1220", PIDs: []int{122}},
				{Multiplexer: TerminalMultiplexerScreen, Name: "123.batch", User: "deploy", State: TerminalSessionStateDetached, Identity: "123:1230", PIDs: []int{123}},
			},
		},
		{
			name:   "screen names with spaces",
			config: TerminalSessionConfig{Multiplexer: TerminalMultiplexerScreen, User: "deploy", StartTicks: func(pid int) (uint64, bool) { return uint64(pid * 10), true }},
			output: "There are screens on:\n\t120.db upgrade\t(Detached)\n\t121.db (old) copy\t(12/28/26 10:15:00)\t(Attached)\n2 Sockets in /run/screen/S-deploy.\n",
			want: []TerminalSession{
				{Multiplexer: TerminalMultiplexerScreen, Name: "120.db upgrade", User: "deploy", State: TerminalSessionStateDetached, Identity: "120:1200", PIDs: []int{120}},
				{Multiplexer: TerminalMultiplexerScreen, Name: "121.db (old) copy", User: "deploy", State: TerminalSessionStateAttached, Identity: "121:1210", PIDs: []int{121}},
			},
		},
		{
			name:    "malformed tmux",
			config:  TerminalSessionConfig{Multiplexer: TerminalMultiplexerTmux, User: "deploy"},
			output:  "build\tunknown\t2",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter, ok := terminalMultiplexerAdapterFor(tt.config.Multiplexer)
			if !ok {
				t.Fatalf("terminalMultiplexerAdapterFor(%q) not found", tt.config.Multiplexer)
			}
			got, err := adapter.parseSessions(tt.config, tt.output)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseSessions() error = %v, wantErr=%v", err, tt.wantErr)
			}
			if err == nil && !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parseSessions() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestTerminalSessionsCheckRunsReadOnlyClientAsConfiguredUser(t *testing.T) {
	runner := execxtest.Fixed(execx.Result{ExitCode: execx.ExitCodeSuccess, Stdout: "ops\t1\t3\t100\t$1\t90\t201\t/dev/pts/1\nbuild\t0\t1\t200\t$2\t180\t202\t/dev/pts/2\n"}, nil)
	built, warnings := Build(map[string]any{
		"sessions": map[string]any{
			CheckKeyType:        CheckTypeTerminalSessions,
			CheckKeyMultiplexer: TerminalMultiplexerTmux,
			CheckKeyBinary:      "/usr/bin/tmux",
			CheckKeyUser:        "deploy",
			CheckKeyCount:       map[string]any{CheckKeyOp: ">", CheckKeyValue: 0},
		},
	}, Deps{DefaultTimeout: time.Second, Runner: runner})
	if len(warnings) != 0 || len(built) != 1 {
		t.Fatalf("Build() built=%d warnings=%v, want one check", len(built), warnings)
	}

	result := built[0].Check.Run(context.Background())
	if !result.OK || result.Unavailable || !result.Condition {
		t.Fatalf("result = %+v, want available firing condition", result)
	}
	calls := runner.Calls()
	if len(calls) != 1 || calls[0].User != "deploy" || calls[0].Name != "/usr/bin/tmux" || !reflect.DeepEqual(calls[0].Args, []string{"-u", "list-panes", "-a", "-F", tmuxSessionFormat}) || !runner.SawDeadline() {
		t.Fatalf("RunUser calls = %+v (deadline=%v), want configured tmux query", calls, runner.SawDeadline())
	}
	if result.Data[DataKeyCount] != 2 || result.Data[DataKeyAttached] != 1 || result.Data[DataKeyDetached] != 1 || result.Data[DataKeyPresent] != true {
		t.Fatalf("result data = %#v", result.Data)
	}
	sessions := TerminalSessionsFromData(result.Data)
	if len(sessions) != 2 || sessions[0].Name != "build" || sessions[1].State != TerminalSessionStateAttached {
		t.Fatalf("sessions = %#v, want sorted session data", sessions)
	}
}

func TestTerminalSessionsTreatsKnownEmptyClientOutputAsZero(t *testing.T) {
	tests := []struct {
		name        string
		config      TerminalSessionConfig
		result      execx.Result
		wantPresent bool
	}{
		{
			name:        "tmux without server",
			config:      TerminalSessionConfig{Multiplexer: TerminalMultiplexerTmux, Binary: "/usr/bin/tmux", User: "deploy"},
			result:      execx.Result{ExitCode: 1, Stderr: "error connecting to /tmp/tmux-1000/default (No such file or directory)"},
			wantPresent: false,
		},
		{
			name:        "screen without sockets",
			config:      TerminalSessionConfig{Multiplexer: TerminalMultiplexerScreen, Binary: "/usr/bin/screen", User: "deploy"},
			result:      execx.Result{ExitCode: 1, Stdout: "No Sockets found in /run/screen/S-deploy."},
			wantPresent: false,
		},
		{
			name:        "live tmux server without sessions",
			config:      TerminalSessionConfig{Multiplexer: TerminalMultiplexerTmux, Binary: "/usr/bin/tmux", User: "deploy"},
			result:      execx.Result{ExitCode: execx.ExitCodeSuccess},
			wantPresent: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sample, err := sampleTerminalSessions(context.Background(), execxtest.Fixed(tt.result, nil), tt.config)
			if err != nil || len(sample.Sessions) != 0 || sample.Present != tt.wantPresent {
				t.Fatalf("sampleTerminalSessions() = %#v, %v; want empty success", sample, err)
			}
		})
	}
}

// GNU screen 4.x ends a successful `-ls` with exit 1 even when it lists
// sessions; only that exact shape is accepted, any other failure stays one.
func TestScreenListingWithExitOne(t *testing.T) {
	config := TerminalSessionConfig{Multiplexer: TerminalMultiplexerScreen, Binary: "/usr/bin/screen", User: "deploy", StartTicks: func(int) (uint64, bool) { return 7, true }}
	listing := "There are screens on:\n\t120.ops\t(Detached)\n\t121.build\t(Attached)\n2 Sockets in /run/screen/S-deploy.\n"
	tests := []struct {
		name      string
		result    execx.Result
		wantCount int
		wantErr   bool
	}{
		{name: "sessions listed", result: execx.Result{ExitCode: 1, Stdout: listing}, wantCount: 2},
		{name: "one session listed", result: execx.Result{ExitCode: 1, Stdout: "There is a screen on:\n\t120.ops\t(Detached)\n1 Socket in /run/screen/S-deploy.\n"}, wantCount: 1},
		{name: "exit 1 without listing", result: execx.Result{ExitCode: 1, Stderr: "Cannot open your terminal '/dev/pts/1'"}, wantErr: true},
		{name: "other exit with listing", result: execx.Result{ExitCode: 2, Stdout: listing}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var runErr error
			if tt.result.ExitCode != execx.ExitCodeSuccess {
				runErr = fmt.Errorf("exit status %d", tt.result.ExitCode)
			}
			sample, err := sampleTerminalSessions(t.Context(), execxtest.Fixed(tt.result, runErr), config)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("sampleTerminalSessions() = %#v, want error", sample)
				}
				return
			}
			if err != nil || !sample.Present || len(sample.Sessions) != tt.wantCount {
				t.Fatalf("sampleTerminalSessions() = %#v, %v; want %d present sessions", sample, err, tt.wantCount)
			}
		})
	}
}

func TestTerminalSessionsCommandFailureCannotMasqueradeAsEmpty(t *testing.T) {
	check := terminalSessionsCheck{
		name: "sessions", timeout: time.Second,
		preds:  []levelPred{{field: DataKeyCount, op: ">", value: 0}},
		config: TerminalSessionConfig{Multiplexer: TerminalMultiplexerScreen, Binary: "/usr/bin/screen", User: "deploy"},
		runner: execxtest.Fixed(
			execx.Result{ExitCode: execx.ExitCodeRunFailure, Stderr: "No Sockets found in /run/screen/S-deploy."},
			errors.New("switch user failed"),
		),
	}
	result := check.Run(context.Background())
	if !result.Unavailable {
		t.Fatalf("command failure result = %+v, want unavailable failure", result)
	}
}

func TestCloseEmptyTmuxServer(t *testing.T) {
	config := TerminalSessionConfig{
		Multiplexer: TerminalMultiplexerTmux,
		Binary:      "/usr/bin/tmux",
		User:        "deploy",
		Socket:      "/tmp/tmux-1000/default",
	}
	tests := []struct {
		name      string
		results   []execx.Result
		wantErr   string
		wantCalls [][]string
	}{
		{
			name:    "closes only an empty live server",
			results: []execx.Result{{ExitCode: execx.ExitCodeSuccess}, {ExitCode: execx.ExitCodeSuccess}, {ExitCode: 1, Stderr: "no server running on /tmp/tmux-1000/default"}},
			wantCalls: [][]string{
				{"deploy", "/usr/bin/tmux", "-u", "-S", "/tmp/tmux-1000/default", "list-panes", "-a", "-F", tmuxSessionFormat},
				{"deploy", "/usr/bin/tmux", "-S", "/tmp/tmux-1000/default", "kill-server"},
				{"deploy", "/usr/bin/tmux", "-u", "-S", "/tmp/tmux-1000/default", "list-panes", "-a", "-F", tmuxSessionFormat},
			},
		},
		{
			name:    "rejects an already absent server",
			results: []execx.Result{{ExitCode: 1, Stderr: "no server running on /tmp/tmux-1000/default"}},
			wantErr: "no longer active",
			wantCalls: [][]string{
				{"deploy", "/usr/bin/tmux", "-u", "-S", "/tmp/tmux-1000/default", "list-panes", "-a", "-F", tmuxSessionFormat},
			},
		},
		{
			name:    "rejects a server that gained a session",
			results: []execx.Result{{ExitCode: execx.ExitCodeSuccess, Stdout: "ops\t0\t1\t100\t$1\t90\t201\t/dev/pts/1\n"}},
			wantErr: "has active sessions",
			wantCalls: [][]string{
				{"deploy", "/usr/bin/tmux", "-u", "-S", "/tmp/tmux-1000/default", "list-panes", "-a", "-F", tmuxSessionFormat},
			},
		},
		{
			name:    "fails when tmux does not close the server",
			results: []execx.Result{{ExitCode: execx.ExitCodeSuccess}, {ExitCode: execx.ExitCodeSuccess}, {ExitCode: execx.ExitCodeSuccess}},
			wantErr: "remains active",
			wantCalls: [][]string{
				{"deploy", "/usr/bin/tmux", "-u", "-S", "/tmp/tmux-1000/default", "list-panes", "-a", "-F", tmuxSessionFormat},
				{"deploy", "/usr/bin/tmux", "-S", "/tmp/tmux-1000/default", "kill-server"},
				{"deploy", "/usr/bin/tmux", "-u", "-S", "/tmp/tmux-1000/default", "list-panes", "-a", "-F", tmuxSessionFormat},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &terminalSessionSequenceRunner{results: tt.results}
			err := CloseEmptyTmuxServer(context.Background(), runner, config)
			if (err != nil) != (tt.wantErr != "") {
				t.Fatalf("CloseEmptyTmuxServer() error = %v, want %q", err, tt.wantErr)
			}
			if tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("CloseEmptyTmuxServer() error = %v, want %q", err, tt.wantErr)
			}
			if !reflect.DeepEqual(runner.calls, tt.wantCalls) {
				t.Fatalf("calls = %#v, want %#v", runner.calls, tt.wantCalls)
			}
		})
	}
}

func TestCloseEmptyTmuxServerRejectsUnsupportedSource(t *testing.T) {
	for _, config := range []TerminalSessionConfig{
		{Multiplexer: TerminalMultiplexerScreen, Binary: "/usr/bin/screen", User: "deploy"},
		{Multiplexer: TerminalMultiplexerTmux, Binary: "/usr/bin/tmux", User: "deploy"},
	} {
		runner := &terminalSessionSequenceRunner{}
		err := CloseEmptyTmuxServer(context.Background(), runner, config)
		if err == nil || !strings.Contains(err.Error(), "configured tmux socket") {
			t.Fatalf("CloseEmptyTmuxServer(%+v) error = %v", config, err)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("calls = %#v, want none", runner.calls)
		}
	}
}

func TestCloseEmptyTmuxServerRemovesUnchangedStaleSocket(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "tmux.socket")
	makeStaleUnixSocket(t, socket)
	runner := &terminalSessionSequenceRunner{results: []execx.Result{
		{ExitCode: execx.ExitCodeSuccess},
		{ExitCode: execx.ExitCodeSuccess},
		{ExitCode: 1, Stderr: "no server running on " + socket},
	}}
	err := CloseEmptyTmuxServer(context.Background(), runner, TerminalSessionConfig{
		Multiplexer: TerminalMultiplexerTmux, Binary: "/usr/bin/tmux", User: "deploy", Socket: socket,
	})
	if err != nil {
		t.Fatalf("CloseEmptyTmuxServer() error = %v", err)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Lstat(%q) error = %v, want stale socket removed", socket, err)
	}
}

func TestRemoveUnchangedUnixSocket(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "tmux.socket")
	makeStaleUnixSocket(t, socket)
	before, socketPresent, err := unixSocketInfo(socket)
	if err != nil || !socketPresent {
		t.Fatalf("unixSocketInfo(%q) = %v, %v, %v; want socket", socket, before, socketPresent, err)
	}
	if err := removeUnchangedUnixSocket(socket, before); err != nil {
		t.Fatalf("removeUnchangedUnixSocket() error = %v", err)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Lstat(%q) error = %v, want not exist", socket, err)
	}
}

func TestRemoveUnchangedUnixSocketKeepsReplacement(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "tmux.socket")
	makeStaleUnixSocket(t, socket)
	before, socketPresent, err := unixSocketInfo(socket)
	if err != nil || !socketPresent {
		t.Fatalf("unixSocketInfo(%q) = %v, %v, %v; want socket", socket, before, socketPresent, err)
	}
	// Recreate until the path is a new generation. Prefer an inode reuse case
	// (SameFile true, ModTime different) when the kernel offers one so the
	// mtime half of sameUnixSocketGeneration is exercised; otherwise any
	// replacement still must be retained.
	var after os.FileInfo
	for range 64 {
		if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Remove(%q) error = %v", socket, err)
		}
		// Burn an extra inode so reuse of before's number is more likely on
		// tmpfs, matching the CI flake that only SameFile could not catch.
		burn := filepath.Join(t.TempDir(), "burn.socket")
		makeStaleUnixSocket(t, burn)
		_ = os.Remove(burn)
		makeStaleUnixSocket(t, socket)
		var present bool
		after, present, err = unixSocketInfo(socket)
		if err != nil || !present {
			t.Fatalf("unixSocketInfo(%q) = %v, %v, %v; want socket", socket, after, present, err)
		}
		if !before.ModTime().Equal(after.ModTime()) {
			break
		}
	}
	if before.ModTime().Equal(after.ModTime()) && os.SameFile(before, after) {
		t.Fatal("could not create a distinct socket generation for the test")
	}
	if err := removeUnchangedUnixSocket(socket, before); err != nil {
		t.Fatalf("removeUnchangedUnixSocket() error = %v", err)
	}
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("Lstat(%q) error = %v, want replacement retained", socket, err)
	}
}

func TestSameUnixSocketGenerationRejectsRecycledInode(t *testing.T) {
	// Synthetic: SameFile would pass on equal identity, but unequal mtime must
	// still mean "not the same generation".
	socket := filepath.Join(t.TempDir(), "tmux.socket")
	makeStaleUnixSocket(t, socket)
	before, ok, err := unixSocketInfo(socket)
	if err != nil || !ok {
		t.Fatalf("unixSocketInfo(%q) = %v, %v, %v; want socket", socket, before, ok, err)
	}
	if err := os.Chtimes(socket, before.ModTime().Add(-time.Second), before.ModTime().Add(-time.Second)); err != nil {
		t.Fatalf("Chtimes(%q) error = %v", socket, err)
	}
	after, ok, err := unixSocketInfo(socket)
	if err != nil || !ok {
		t.Fatalf("unixSocketInfo(%q) = %v, %v, %v; want socket", socket, after, ok, err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("precondition: SameFile should hold after Chtimes on the same path")
	}
	if sameUnixSocketGeneration(before, after) {
		t.Fatal("sameUnixSocketGeneration() = true, want false when mtime differs")
	}
}

func makeStaleUnixSocket(t *testing.T, path string) {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatalf("ListenUnix(%q) error = %v", path, err)
	}
	listener.SetUnlinkOnClose(false)
	if err := listener.Close(); err != nil {
		t.Fatalf("Close(%q) error = %v", path, err)
	}
}

func TestTerminalSessionsFromDataAcceptsJSONHydration(t *testing.T) {
	sessions := TerminalSessionsFromData(map[string]any{DataKeyTerminalSessions: []any{
		map[string]any{CheckKeyMultiplexer: TerminalMultiplexerTmux, CheckKeyName: "ops", CheckKeyUser: "deploy", CheckKeyState: TerminalSessionStateAttached, "windows": float64(2)},
		map[string]any{CheckKeyMultiplexer: TerminalMultiplexerScreen, CheckKeyName: "120.backup", CheckKeyUser: "backup", CheckKeyState: TerminalSessionStateDetached},
		map[string]any{CheckKeyMultiplexer: "unknown", CheckKeyName: "skip", CheckKeyUser: "root", CheckKeyState: TerminalSessionStateAttached},
	}})
	want := []TerminalSession{
		{Multiplexer: TerminalMultiplexerTmux, Name: "ops", User: "deploy", State: TerminalSessionStateAttached, Windows: 2},
		{Multiplexer: TerminalMultiplexerScreen, Name: "120.backup", User: "backup", State: TerminalSessionStateDetached},
	}
	if !reflect.DeepEqual(sessions, want) {
		t.Fatalf("TerminalSessionsFromData() = %#v, want %#v", sessions, want)
	}
}

func TestCloseTerminalSessionRevalidatesIdentityBeforeExactTmuxClose(t *testing.T) {
	line := "ops\t0\t1\t100\t$7\t90\t201\t/dev/pts/1\n"
	runner := &terminalSessionSequenceRunner{results: []execx.Result{
		{ExitCode: execx.ExitCodeSuccess, Stdout: line},
		{ExitCode: execx.ExitCodeSuccess},
	}}
	config := TerminalSessionConfig{Multiplexer: TerminalMultiplexerTmux, Binary: "/usr/bin/tmux", User: "deploy", Socket: "/run/user/1000/tmux.sock"}
	err := CloseTerminalSession(context.Background(), runner, config, TerminalSession{
		Multiplexer: TerminalMultiplexerTmux, Name: "ops", User: "deploy", Identity: "$7:90",
	})
	if err != nil {
		t.Fatalf("CloseTerminalSession() error = %v", err)
	}
	wantClose := []string{"deploy", "/usr/bin/tmux", "-S", "/run/user/1000/tmux.sock", "kill-session", "-t", "=ops"}
	if len(runner.calls) != 2 || !reflect.DeepEqual(runner.calls[1], wantClose) {
		t.Fatalf("calls = %#v, want exact close %#v", runner.calls, wantClose)
	}
}

func TestCloseTerminalSessionRejectsChangedGenerationWithoutCloseCommand(t *testing.T) {
	runner := &terminalSessionSequenceRunner{results: []execx.Result{{
		ExitCode: execx.ExitCodeSuccess,
		Stdout:   "ops\t0\t1\t100\t$8\t91\t201\t/dev/pts/1\n",
	}}}
	config := TerminalSessionConfig{Multiplexer: TerminalMultiplexerTmux, Binary: "/usr/bin/tmux", User: "deploy"}
	err := CloseTerminalSession(context.Background(), runner, config, TerminalSession{
		Multiplexer: TerminalMultiplexerTmux, Name: "ops", User: "deploy", Identity: "$7:90",
	})
	if err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("CloseTerminalSession() error = %v, want changed generation", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("calls = %#v, want list only", runner.calls)
	}
}

func TestCloseTerminalSessionUsesExactScreenClientTarget(t *testing.T) {
	runner := &terminalSessionSequenceRunner{results: []execx.Result{
		{ExitCode: execx.ExitCodeSuccess, Stdout: "\t120.ops\t(Detached)\n"},
		{ExitCode: execx.ExitCodeSuccess},
	}}
	config := TerminalSessionConfig{
		Multiplexer: TerminalMultiplexerScreen, Binary: "/usr/bin/screen", User: "deploy",
		StartTicks: func(pid int) (uint64, bool) { return uint64(pid * 10), true },
	}
	err := CloseTerminalSession(context.Background(), runner, config, TerminalSession{
		Multiplexer: TerminalMultiplexerScreen, Name: "120.ops", User: "deploy", Identity: "120:1200",
	})
	if err != nil {
		t.Fatalf("CloseTerminalSession() error = %v", err)
	}
	wantClose := []string{"deploy", "/usr/bin/screen", "-S", "120.ops", "-X", "quit"}
	if len(runner.calls) != 2 || !reflect.DeepEqual(runner.calls[1], wantClose) {
		t.Fatalf("calls = %#v, want exact close %#v", runner.calls, wantClose)
	}
}

func TestTmuxSessionsIncludeAllPanes(t *testing.T) {
	rows := "main\t1\t2\t100\t$0\t90\t201\t/dev/pts/1\nmain\t1\t2\t100\t$0\t90\t202\t/dev/pts/2\nother\t0\t1\t100\t$1\t91\t203\t/dev/pts/3"
	sessions, err := parseTmuxSessions(TerminalSessionConfig{User: "root"}, rows)
	if err != nil || len(sessions) != 2 || !reflect.DeepEqual(sessions[0].PIDs, []int{201, 202}) {
		t.Fatalf("sessions=%+v err=%v", sessions, err)
	}
}

func TestTmuxRetainedDeadPaneHasNoTTY(t *testing.T) {
	sessions, err := parseTmuxSessions(TerminalSessionConfig{User: "root"}, "finished\t0\t1\t100\t$0\t90\t201\t\n")
	if err != nil || len(sessions) != 1 || sessions[0].Identity != "$0:90" || sessions[0].TTY != "" {
		t.Fatalf("sessions=%+v err=%v", sessions, err)
	}
}

// A dead pane can report no pane_pid at all. It is a pane without a process:
// rejecting the whole listing would make every tmux session unavailable and
// block its close, while the live panes still carry the process evidence.
func TestTmuxDeadPaneWithoutPIDIsAPaneWithoutProcess(t *testing.T) {
	rows := "main\t0\t2\t100\t$0\t90\t\t\nmain\t0\t2\t100\t$0\t90\t202\t/dev/pts/2\nfinished\t0\t1\t100\t$1\t91\t\t\n"
	sessions, err := parseTmuxSessions(TerminalSessionConfig{User: "root"}, rows)
	if err != nil || len(sessions) != 2 {
		t.Fatalf("sessions=%+v err=%v, want both sessions listed", sessions, err)
	}
	byName := map[string]TerminalSession{sessions[0].Name: sessions[0], sessions[1].Name: sessions[1]}
	if main := byName["main"]; !reflect.DeepEqual(main.PIDs, []int{202}) || main.TTY != "/dev/pts/2" || main.Identity != "$0:90" {
		t.Errorf("main = %+v, want the live pane's pid and tty", main)
	}
	if finished := byName["finished"]; len(finished.PIDs) != 0 || finished.Identity != "$1:91" {
		t.Errorf("finished = %+v, want a closable identity with no pids", finished)
	}
	if _, err := parseTmuxSessions(TerminalSessionConfig{User: "root"}, "main\t0\t1\t100\t$0\t90\tabc\t/dev/pts/1\n"); err == nil {
		t.Error("a malformed pane_pid must still reject the listing")
	}
}

func TestTmuxEmptyPaneListRequiresIndependentEmptySessionList(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  execx.Result
		wantErr bool
	}{
		{name: "empty", result: execx.Result{ExitCode: 0}},
		{name: "session appeared", result: execx.Result{ExitCode: 0, Stdout: "ops\t0\t1\t100\t$7\t90\t201\t/dev/pts/1"}, wantErr: true},
		{name: "error", result: execx.Result{ExitCode: 1, Stderr: "denied"}, wantErr: true},
		{name: "command unavailable", result: execx.Result{ExitCode: execx.ExitCodeRunFailure}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &terminalSessionSequenceRunner{results: []execx.Result{{ExitCode: 1, Stderr: "no current target"}, tc.result}}
			sample, err := sampleTerminalSessions(t.Context(), runner, TerminalSessionConfig{Multiplexer: TerminalMultiplexerTmux, Binary: "/usr/bin/tmux", User: "root", Socket: "/tmp/tmux-0/default"})
			if (err != nil) != tc.wantErr || !tc.wantErr && (!sample.Present || len(sample.Sessions) != 0) {
				t.Fatalf("sample=%+v err=%v", sample, err)
			}
			if len(runner.calls) != 2 || !reflect.DeepEqual(runner.calls[1], []string{"root", "/usr/bin/tmux", "-S", "/tmp/tmux-0/default", "list-sessions", "-F", tmuxSessionFormat}) {
				t.Fatalf("calls=%v", runner.calls)
			}
		})
	}
}

// Debian, Ubuntu and Fedora patch screen -ls to print the creation date before
// the state; the state is the last parenthesized column.
func TestParseScreenSessionsWithADateColumn(t *testing.T) {
	out := "There are screens on:\n" +
		"\t1234.work\t(12/07/2026 10:00:00 AM)\t(Detached)\n" +
		"\t1300.build\t(12/07/2026 10:05:00 AM)\t(Attached)\n" +
		"\t1400.plain\t(Detached)\n" +
		"3 Sockets in /run/screen/S-root.\n"
	cfg := TerminalSessionConfig{Multiplexer: TerminalMultiplexerScreen, User: "root", StartTicks: func(int) (uint64, bool) { return 1, true }}
	sessions, err := parseScreenSessions(cfg, out)
	if err != nil || len(sessions) != 3 {
		t.Fatalf("sessions=%v err=%v", sessions, err)
	}
	want := map[string]string{
		"1234.work": TerminalSessionStateDetached, "1300.build": TerminalSessionStateAttached, "1400.plain": TerminalSessionStateDetached,
	}
	for _, s := range sessions {
		if s.State != want[s.Name] {
			t.Errorf("session %s: state %q, want %q", s.Name, s.State, want[s.Name])
		}
	}
}

// tmux addresses a session by its exact name: kill-session -t "=pad" does not
// find a session the user named " pad ".
func TestTmuxSessionNameKeepsItsSpaces(t *testing.T) {
	config := TerminalSessionConfig{Multiplexer: TerminalMultiplexerTmux, User: "root"}
	for _, name := range []string{" pad", "pad ", " pad ", "   "} {
		t.Run(name, func(t *testing.T) {
			sessions, err := parseTmuxSessions(config, name+"\t0\t1\t100\t$0\t90\t201\t/dev/pts/3\n")
			if err != nil || len(sessions) != 1 {
				t.Fatalf("sessions=%v err=%v", sessions, err)
			}
			if got := tmuxSessionCloseArgs(config, sessions[0]); !slices.Equal(got, []string{"kill-session", "-t", "=" + name}) {
				t.Errorf("close args = %q, want the session's exact name", got)
			}
		})
	}
}
