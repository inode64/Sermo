package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/mcpaccess"
)

// recorder is a Runner that records each command line and answers with a
// scripted exit code and output.
type recorder struct {
	stdout string
	stderr string
	ran    [][]string
	exit   int
}

func (r *recorder) run(_ context.Context, argv []string, stdout, stderr io.Writer) int {
	r.ran = append(r.ran, argv)
	_, _ = io.WriteString(stdout, r.stdout)
	_, _ = io.WriteString(stderr, r.stderr)
	return r.exit
}

func testPolicy() mcpaccess.Policy {
	return mcpaccess.Policy{
		Access:    mcpaccess.Read,
		Clients:   map[string]mcpaccess.Level{"oncall": mcpaccess.Admin, "audit": mcpaccess.Backup, "off": mcpaccess.None},
		MaxOutput: mcpaccess.DefaultMaxOutput,
	}
}

func TestHandleListsTheToolsOfTheClient(t *testing.T) {
	for _, tc := range []struct {
		client string
		want   []string
		err    string
	}{
		{client: "", want: granted(mcpaccess.Read)},
		{client: "oncall", want: granted(mcpaccess.Admin)},
		{client: "off"},
		{client: "ghost", err: `the mcp block of sermo.yml has no client "ghost"`},
	} {
		reply := Helper{Policy: testPolicy(), Client: tc.client, Run: (&recorder{}).run}.Handle(context.Background(), Request{})
		if !slices.Equal(reply.Tools, tc.want) || reply.Error != tc.err || reply.Result != nil {
			t.Errorf("client %q: reply = %+v, want tools %v and error %q", tc.client, reply, tc.want, tc.err)
		}
	}
}

func TestHandleRunsOnlyWhatTheLevelAllows(t *testing.T) {
	for _, tc := range []struct {
		request Request
		client  string
		err     string
		ran     bool
	}{
		{request: Request{Tool: toolServiceStatus, Arguments: map[string]string{"service": "web"}}, ran: true},
		{request: Request{Tool: toolSessions}, err: "tool sessions needs the access level backup; this client has read"},
		{request: Request{Tool: toolServiceAction, Arguments: map[string]string{"action": "restart", "service": "web"}}, client: "audit",
			err: "tool service_action needs the access level admin; this client has backup"},
		{request: Request{Tool: toolServiceAction, Arguments: map[string]string{"action": "restart", "service": "web"}}, client: "oncall", ran: true},
		{request: Request{Tool: toolServices}, client: "off", err: "tool services needs the access level read; this client has none"},
		{request: Request{Tool: toolServices}, client: "ghost", err: `has no client "ghost"`},
		{request: Request{Tool: "shell"}, err: `unknown tool "shell"`},
		{request: Request{Tool: toolServiceStatus, Arguments: map[string]string{"service": "--config=/tmp/x"}}, err: "is not a valid name"},
	} {
		runner := &recorder{stdout: `{"service":"web"}`}
		reply := Helper{Policy: testPolicy(), Client: tc.client, Run: runner.run}.Handle(context.Background(), tc.request)
		if (len(runner.ran) > 0) != tc.ran || (tc.err == "") != (reply.Error == "") || !strings.Contains(reply.Error, tc.err) {
			t.Errorf("%s by %q: reply = %+v, ran %q; want error %q, ran %v", tc.request.Tool, tc.client, reply, runner.ran, tc.err, tc.ran)
		}
	}
}

// Each call leaves a start and a finish record; a call it cannot record does
// not run, and a finished call whose record is lost still says it ran.
func TestHandleAuditsEveryCall(t *testing.T) {
	var lines []string
	audit := func(_ context.Context, event, client, tool string, exit int) error {
		lines = append(lines, fmt.Sprintf("%s %s %s %d", event, client, tool, exit))
		return nil
	}
	runner := &recorder{exit: 75}
	request := Request{Tool: toolServiceAction, Arguments: map[string]string{"action": "stop", "service": "web"}}
	reply := Helper{Policy: testPolicy(), Client: "oncall", Run: runner.run, Audit: audit}.Handle(context.Background(), request)
	if reply.Result == nil || reply.Result.ExitCode != 75 || !slices.Equal(lines, []string{"start oncall service_action 0", "finish oncall service_action 75"}) {
		t.Fatalf("reply = %+v, audit = %q", reply, lines)
	}

	failStart := func(_ context.Context, event, _, _ string, _ int) error {
		return errors.New("syslog is down")
	}
	runner = &recorder{}
	reply = Helper{Policy: testPolicy(), Client: "oncall", Run: runner.run, Audit: failStart}.Handle(context.Background(), request)
	if len(runner.ran) != 0 || !strings.Contains(reply.Error, "record the MCP audit event: syslog is down") {
		t.Errorf("unrecorded start: reply = %+v, ran %q", reply, runner.ran)
	}

	failFinish := func(_ context.Context, event, _, _ string, _ int) error {
		if event == auditFinish {
			return errors.New("syslog is down")
		}
		return nil
	}
	runner = &recorder{}
	reply = Helper{Policy: testPolicy(), Client: "oncall", Run: runner.run, Audit: failFinish}.Handle(context.Background(), request)
	want := "sermoctl --json stop web ran with exit code 0, but record the MCP audit event: syslog is down"
	if len(runner.ran) != 1 || reply.Result != nil || reply.Error != want {
		t.Errorf("unrecorded finish: reply = %+v, want error %q", reply, want)
	}
}

func TestResultFiltersTheOutput(t *testing.T) {
	policy := testPolicy()
	policy.Redact = []string{"s3cret", "s3cret-longer", "4242"}
	for _, tc := range []struct {
		check  func(*testing.T, *Result)
		name   string
		stdout string
		stderr string
		client string
		exit   int
	}{
		{
			name: "JSON keeps numbers exact", stdout: `{"pid": 9007199254740993, "state": "active"}` + "\n",
			check: func(t *testing.T, r *Result) {
				t.Helper()
				data, _ := r.Data.(map[string]any)
				if data["pid"] != json.Number("9007199254740993") || data["state"] != "active" || r.Text != "" {
					t.Errorf("result = %+v", r)
				}
			},
		},
		{
			name: "text, redacted longest first, without control characters", stdout: "token s3cret-longer and s3cret\x1b[31m red\x07\n", stderr: "warning s3cret\n",
			check: func(t *testing.T, r *Result) {
				t.Helper()
				if r.Text != "token [REDACTED] and [REDACTED][31m red" || r.Diagnostics != "warning [REDACTED]" || r.Data != nil {
					t.Errorf("result = %+v", r)
				}
			},
		},
		{
			name: "hidden characters neither split a secret nor reach the client", stdout: "s3\u200bcret, s3\x07cret\u202e and a\u2028b\n",
			check: func(t *testing.T, r *Result) {
				t.Helper()
				if r.Text != "[REDACTED], [REDACTED] and ab" {
					t.Errorf("result = %+v", r)
				}
			},
		},
		{
			name: "JSON keys and numbers are redacted", stdout: `{"s3cret.example":{"port":4242,"count":7}}`,
			check: func(t *testing.T, r *Result) {
				t.Helper()
				encoded, _ := json.Marshal(r.Data)
				if string(encoded) != `{"[REDACTED].example":{"count":7,"port":"[REDACTED]"}}` {
					t.Errorf("data = %s", encoded)
				}
			},
		},
		{
			name: "two JSON values are text", stdout: `{"a":1}{"b":2}`,
			check: func(t *testing.T, r *Result) {
				t.Helper()
				if r.Data != nil || r.Text != `{"a":1}{"b":2}` {
					t.Errorf("result = %+v", r)
				}
			},
		},
		{
			name: "command lines cut below backup", stdout: `{"processes":[{"cmdline":["mysqld","--password=s3cret"],"hook_command":["/bin/x","y"]}]}`,
			check: func(t *testing.T, r *Result) {
				t.Helper()
				encoded, _ := json.Marshal(r.Data)
				if string(encoded) != `{"processes":[{"cmdline":["mysqld"],"hook_command":["/bin/x"]}]}` {
					t.Errorf("data = %s", encoded)
				}
			},
		},
		{
			name: "command lines whole from backup", client: "audit", stdout: `{"cmdline":["mysqld","--port=3306","--password=s3cret"]}`,
			check: func(t *testing.T, r *Result) {
				t.Helper()
				encoded, _ := json.Marshal(r.Data)
				if string(encoded) != `{"cmdline":["mysqld","--port=3306","--password=[REDACTED]"]}` {
					t.Errorf("data = %s", encoded)
				}
			},
		},
		{
			name: "output over the bound is withheld", stdout: strings.Repeat("x", mcpaccess.DefaultMaxOutput+1), exit: 0,
			check: func(t *testing.T, r *Result) {
				t.Helper()
				if !r.Truncated || r.Text != "" || r.Data != nil || !strings.Contains(r.Diagnostics, "mcp.max_output") {
					t.Errorf("result = %+v", r)
				}
			},
		},
		{
			name: "not active is a finding, refused is an error", exit: 1,
			check: func(t *testing.T, r *Result) {
				t.Helper()
				if r.failed() || !(&Result{ExitCode: 75}).failed() || !(&Result{ExitCode: 2}).failed() {
					t.Errorf("failed() misreads exit codes")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &recorder{stdout: tc.stdout, stderr: tc.stderr, exit: tc.exit}
			client := tc.client
			if client == "" {
				client = "oncall-read"
				policy.Clients[client] = mcpaccess.Read
			}
			reply := Helper{Policy: policy, Client: client, Run: runner.run}.Handle(context.Background(), Request{Tool: toolServices})
			if reply.Result == nil || reply.Result.Command != "sermoctl --json services" || reply.Result.ExitCode != tc.exit {
				t.Fatalf("reply = %+v", reply)
			}
			tc.check(t, reply.Result)
		})
	}
}

func TestCommandLineQuotesWhatAReaderCouldMisread(t *testing.T) {
	got := commandLine([]string{"status", "my service", `a"b`, "web"})
	if want := `sermoctl status "my service" "a\"b" web`; got != want {
		t.Errorf("commandLine() = %s, want %s", got, want)
	}
}

func TestServeAnswersOneRequest(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "list", input: `{}` + "\n", want: `{"tools":["events","inventory",`},
		{name: "call", input: `{"tool":"services"}`, want: `{"result":{"data":{"services":[]},"command":"sermoctl --json services","exit_code":0,"truncated":false}}`},
		{name: "not JSON", input: "services\n", want: `{"error":"invalid helper request"}`},
		{name: "unknown field", input: `{"tool":"services","client":"oncall"}`, want: `{"error":"invalid helper request"}`},
		{name: "two requests", input: `{"tool":"services"}{"tool":"services"}`, want: `{"error":"invalid helper request"}`},
		{name: "arguments not strings", input: `{"tool":"events","arguments":{"limit":5}}`, want: `{"error":"invalid helper request"}`},
		{name: "oversized", input: `{"tool":"services","arguments":{"service":"` + strings.Repeat("a", maxRequest) + `"}}`, want: `{"error":"invalid helper request"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			helper := Helper{Policy: testPolicy(), Run: (&recorder{stdout: `{"services":[]}`}).run}
			if err := helper.Serve(context.Background(), strings.NewReader(tc.input), &out); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(out.String(), tc.want) || !strings.HasSuffix(out.String(), "\n") || strings.Count(out.String(), "\n") != 1 {
				t.Errorf("Serve() wrote %q, want %q", out.String(), tc.want)
			}
		})
	}
}

// blockingReader never returns, like a pipe whose writer never writes.
type blockingReader struct{ release chan struct{} }

func (r blockingReader) Read([]byte) (int, error) {
	<-r.release
	return 0, io.EOF
}

func TestServeStopsWaitingForARequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := blockingReader{release: make(chan struct{})}
		defer close(reader.release)
		var out bytes.Buffer
		started := time.Now()
		if err := (Helper{Policy: testPolicy()}).Serve(context.Background(), reader, &out); err != nil {
			t.Fatal(err)
		}
		if out.String() != `{"error":"invalid helper request"}`+"\n" {
			t.Errorf("Serve() wrote %q", out.String())
		}
		if waited := time.Since(started); waited != requestReadTimeout {
			t.Errorf("Serve() waited %s for a request, want %s", waited, requestReadTimeout)
		}
	})
}

func TestEncodeReplyBoundsTheResult(t *testing.T) {
	huge := &Result{Command: "sermoctl --json services", Text: strings.Repeat("x", replyLimit)}
	encoded, err := encodeReply(Reply{Result: huge})
	if err != nil {
		t.Fatal(err)
	}
	var reply Reply
	if err := json.Unmarshal(encoded, &reply); err != nil || reply.Result == nil || !reply.Result.Truncated || reply.Result.Text != "" {
		t.Errorf("encodeReply() = %.200s, %v", encoded, err)
	}
}
