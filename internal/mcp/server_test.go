package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// protocolVersions are the versions a client asks for in the tests: the SDK's
// own and a newer one, which it answers with its own.
var protocolVersions = []string{"2025-11-25", "2026-07-28"}

func connect(t *testing.T, tools []string, call Caller) *sdk.ClientSession {
	t.Helper()
	return connectVersion(t, protocolVersions[0], tools, call)
}

func connectVersion(t *testing.T, version string, tools []string, call Caller) *sdk.ClientSession {
	t.Helper()
	server, err := NewServer("test", tools, call)
	if err != nil {
		t.Fatal(err)
	}
	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	session, err := server.Connect(t.Context(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	connected, err := client.Connect(t.Context(), clientTransport, &sdk.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connected.Close() })
	return connected
}

func TestServerOffersTheGrantedToolsWithTheirRisk(t *testing.T) {
	for _, version := range protocolVersions {
		t.Run(version, func(t *testing.T) { checkGrantedTools(t, version) })
	}
}

func checkGrantedTools(t *testing.T, version string) {
	t.Helper()
	tools := []string{toolServiceAction, toolServiceControl, toolServiceStatus, toolSessions}
	levels := map[string]string{
		toolServiceAction: "admin", toolServiceControl: "write", toolServiceStatus: "read", toolSessions: "backup",
	}
	client := connectVersion(t, version, tools, func(context.Context, Request) (Reply, error) { return Reply{}, nil })
	listed, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
		hints := tool.Annotations
		if hints == nil || hints.OpenWorldHint == nil || *hints.OpenWorldHint {
			t.Fatalf("%s annotations = %+v", tool.Name, hints)
		}
		readOnly := tool.Name == toolServiceStatus || tool.Name == toolSessions
		destructive := hints.DestructiveHint != nil && *hints.DestructiveHint
		if hints.ReadOnlyHint != readOnly || destructive != (tool.Name == toolServiceAction) || (readOnly && hints.DestructiveHint != nil) {
			t.Errorf("%s: read-only %v, destructive %v", tool.Name, hints.ReadOnlyHint, destructive)
		}
		level := levels[tool.Name]
		if !strings.HasSuffix(tool.Description, "Access level: "+level+".") || tool.Meta[accessMetaKey] != level {
			t.Errorf("%s: description %q, metadata %v; want the level %s", tool.Name, tool.Description, tool.Meta, level)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, tools) {
		t.Errorf("tools = %v, want %v", names, tools)
	}
}

func TestServerCallsTheHelper(t *testing.T) {
	var got Request
	exit := 0
	client := connect(t, []string{toolServiceStatus, toolServiceAction}, func(_ context.Context, request Request) (Reply, error) {
		got = request
		return Reply{Result: &Result{Command: "sermoctl --json status web", ExitCode: exit, Data: map[string]any{"state": "inactive"}}}, nil
	})
	status := &sdk.CallToolParams{Name: toolServiceStatus, Arguments: map[string]any{"service": "web"}}
	restart := &sdk.CallToolParams{Name: toolServiceAction, Arguments: map[string]any{"action": "restart", "service": "web"}}
	for _, tc := range []struct {
		call    *sdk.CallToolParams
		exit    int
		isError bool
	}{
		{call: restart, exit: 0},
		{call: restart, exit: 1, isError: true},
		{call: status, exit: 0}, {call: status, exit: 1},
		{call: status, exit: 75, isError: true}, {call: status, exit: 2, isError: true},
	} {
		exit = tc.exit
		result, err := client.CallTool(t.Context(), tc.call)
		if err != nil || result.IsError != tc.isError || result.StructuredContent == nil {
			t.Fatalf("%s exit %d: call = %+v, %v", tc.call.Name, tc.exit, result, err)
		}
		text := result.Content[0].(*sdk.TextContent).Text
		var decoded Result
		if err := json.Unmarshal([]byte(text), &decoded); err != nil || decoded.ExitCode != tc.exit || decoded.Command != "sermoctl --json status web" {
			t.Errorf("exit %d: content = %s, %v", tc.exit, text, err)
		}
	}
	if got.Tool != toolServiceStatus || got.Arguments["service"] != "web" {
		t.Errorf("request = %+v", got)
	}
}

// An argument the tool cannot take never reaches the helper, which would refuse
// it again.
func TestServerRefusesInvalidArgumentsBeforeTheHelper(t *testing.T) {
	var calls atomic.Int32
	client := connect(t, []string{toolServiceStatus, toolEvents}, func(context.Context, Request) (Reply, error) {
		calls.Add(1)
		return Reply{}, nil
	})
	for _, tc := range []struct {
		args map[string]any
		tool string
	}{
		{tool: toolServiceStatus, args: map[string]any{}},
		{tool: toolServiceStatus, args: map[string]any{"service": "--config=/tmp/x.yml"}},
		{tool: toolServiceStatus, args: map[string]any{"service": "web", "env": "PATH=/tmp"}},
		{tool: toolEvents, args: map[string]any{"limit": 5}},
	} {
		result, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: tc.tool, Arguments: tc.args})
		if err == nil && !result.IsError {
			t.Errorf("%s %v = %+v, want a refusal", tc.tool, tc.args, result)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("the helper got %d invalid calls", calls.Load())
	}
}

func TestServerReportsHelperRefusals(t *testing.T) {
	for _, tc := range []struct {
		err   error
		reply Reply
		want  string
	}{
		{reply: Reply{Error: "tool sessions needs the access level backup; this client has read"}, want: "needs the access level backup"},
		{err: errHelper, want: "the root helper failed"},
		{reply: Reply{}, want: "The helper returned no result."},
	} {
		client := connect(t, []string{toolSessions}, func(context.Context, Request) (Reply, error) { return tc.reply, tc.err })
		result, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: toolSessions, Arguments: map[string]any{}})
		if err != nil || !result.IsError || !strings.Contains(result.Content[0].(*sdk.TextContent).Text, tc.want) {
			t.Errorf("call = %+v, %v; want a tool error containing %q", result, err, tc.want)
		}
	}
}

func TestNewServerNeedsKnownTools(t *testing.T) {
	call := func(context.Context, Request) (Reply, error) { return Reply{}, nil }
	if _, err := NewServer("test", nil, call); !errors.Is(err, errNoTools) {
		t.Errorf("NewServer(no tools) = %v", err)
	}
	if _, err := NewServer("test", []string{"shell"}, call); err == nil || !strings.Contains(err.Error(), `unknown tool "shell"`) {
		t.Errorf("NewServer(unknown tool) = %v", err)
	}
}

func callRequest(args string) *sdk.CallToolRequest {
	return &sdk.CallToolRequest{Params: &sdk.CallToolParamsRaw{Arguments: json.RawMessage(args)}}
}

// One call runs at a time; a second one is refused rather than queued behind
// an operation that may take minutes.
func TestHandlerRunsOneCallAtATime(t *testing.T) {
	definition, _ := Lookup(toolServices)
	started, release := make(chan struct{}), make(chan struct{})
	busy := make(chan struct{}, 1)
	handle := handler(definition, busy, func(context.Context, Request) (Reply, error) {
		close(started)
		<-release
		return Reply{Result: &Result{}}, nil
	})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		if _, err := handle(context.Background(), callRequest(`{}`)); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first call did not start")
	}
	result, err := handle(context.Background(), callRequest(`{}`))
	if err != nil || !result.IsError || !strings.Contains(result.Content[0].(*sdk.TextContent).Text, "still running") {
		t.Errorf("second call = %+v, %v", result, err)
	}
	close(release)
	<-finished
}

// A client that stops waiting cancels a query, never a change half way.
func TestHandlerKeepsChangesRunningAfterTheClientLeaves(t *testing.T) {
	for _, tc := range []struct {
		tool, args string
		cancelled  bool
	}{
		{tool: toolServices, args: `{}`, cancelled: true},
		{tool: toolServiceControl, args: `{"action":"unmonitor","service":"web"}`},
		{tool: toolServiceAction, args: `{"action":"restart","service":"web"}`},
	} {
		definition, _ := Lookup(tc.tool)
		var sawCancel bool
		handle := handler(definition, make(chan struct{}, 1), func(ctx context.Context, _ Request) (Reply, error) {
			sawCancel = ctx.Err() != nil
			return Reply{Result: &Result{}}, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := handle(ctx, callRequest(tc.args)); err != nil {
			t.Fatal(err)
		}
		if sawCancel != tc.cancelled {
			t.Errorf("%s: helper saw cancellation %v, want %v", tc.tool, sawCancel, tc.cancelled)
		}
	}
}
