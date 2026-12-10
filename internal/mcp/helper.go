package mcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"sermo/internal/mcpaccess"
)

const (
	// HelperCommand is the sermoctl command of the single-request helper.
	HelperCommand = "mcp-helper"
	// requestReadTimeout bounds reading the request, so a peer that never
	// writes one cannot hold the helper.
	requestReadTimeout = 10 * time.Second
	// replyWriteTimeout bounds writing the reply to a peer that stopped
	// reading.
	replyWriteTimeout = 10 * time.Second
	// commandCeiling is a last bound on one command. sermoctl commands bound
	// themselves (engine.operation_timeout for operations, fixed limits for
	// queries); this only ends a command that never returns.
	commandCeiling = 30 * time.Minute
)

// Audit events.
const (
	auditStart  = "start"
	auditFinish = "finish"
)

// Request names a tool, never a program, command line or client. An empty
// Tool asks for the tools the client may use.
type Request struct {
	Arguments map[string]string `json:"arguments,omitempty"`
	Tool      string            `json:"tool,omitempty"`
}

// Reply carries the tools a client may use, one result, or why the request
// was refused.
type Reply struct {
	Result *Result  `json:"result,omitempty"`
	Error  string   `json:"error,omitempty"`
	Tools  []string `json:"tools,omitempty"`
}

// Runner runs one sermoctl command line in this process, writing its output
// to stdout and stderr, and returns its exit code.
type Runner func(ctx context.Context, argv []string, stdout, stderr io.Writer) int

// Auditor records the start and finish of one tool call. A privileged helper
// must have one: a call it cannot record does not run.
type Auditor func(ctx context.Context, event, client, tool string, exit int) error

// Helper checks each request against the policy and runs the tool's command.
// Run as root through sudo it is the privilege boundary: it trusts nothing
// the unprivileged server checked.
type Helper struct {
	Run   Runner
	Audit Auditor
	// Client is the mcp.clients entry whose level applies; empty for the
	// block's own access. It comes from the helper's command line, which a
	// sudoers rule can pin, never from a request.
	Client string
	Policy mcpaccess.Policy
	// readTimeout replaces requestReadTimeout in tests.
	readTimeout time.Duration
}

// Caller sends one request to a helper.
type Caller func(ctx context.Context, request Request) (Reply, error)

// Caller serves requests with this helper in the same process, for a server
// that runs with its user's own permissions.
func (h Helper) Caller() Caller {
	return func(ctx context.Context, request Request) (Reply, error) {
		return h.Handle(ctx, request), nil
	}
}

// Handle answers one request.
func (h Helper) Handle(ctx context.Context, request Request) Reply {
	level, known := h.Policy.Level(h.Client)
	if !known {
		return Reply{Error: fmt.Sprintf("the mcp block of sermo.yml has no client %q", h.Client)}
	}
	if request.Tool == "" {
		return Reply{Tools: granted(level)}
	}
	definition, known := Lookup(request.Tool)
	if !known {
		return Reply{Error: fmt.Sprintf("unknown tool %q", request.Tool)}
	}
	if definition.Level > level {
		return Reply{Error: fmt.Sprintf("tool %s needs the access level %s; this client has %s", definition.Name, definition.Level, level)}
	}
	argv, err := definition.Command(request.Arguments)
	if err != nil {
		return Reply{Error: err.Error()}
	}
	if err := h.audit(ctx, auditStart, request, 0); err != nil {
		return Reply{Error: err.Error()}
	}
	stdout := &limitedBuffer{limit: h.Policy.MaxOutput}
	stderr := &limitedBuffer{limit: h.Policy.MaxOutput}
	runCtx, cancel := context.WithTimeout(ctx, commandCeiling)
	exit := h.Run(runCtx, argv, stdout, stderr)
	cancel()
	result := newResult(h.Policy, level, argv, exit, stdout, stderr)
	// The command already ran: say so even when its record is lost, so a
	// client does not repeat an operation it cannot see.
	if err := h.audit(ctx, auditFinish, request, exit); err != nil {
		return Reply{Error: fmt.Sprintf("%s ran with exit code %d, but %v", result.Command, exit, err)}
	}
	return Reply{Result: result}
}

func (h Helper) audit(ctx context.Context, event string, request Request, exit int) error {
	if h.Audit == nil {
		return nil
	}
	if err := h.Audit(ctx, event, h.Client, request.Tool, exit); err != nil {
		return fmt.Errorf("record the MCP audit event: %w", err)
	}
	return nil
}

// granted lists the tools a level reaches.
func granted(level mcpaccess.Level) []string {
	var tools []string
	for _, definition := range definitions() {
		if level > mcpaccess.None && definition.Level <= level {
			tools = append(tools, definition.Name)
		}
	}
	slices.Sort(tools)
	return tools
}

// Serve reads one request from in and writes its reply to out.
func (h Helper) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	var request Request
	readCtx, cancel := context.WithTimeout(ctx, cmp.Or(h.readTimeout, requestReadTimeout))
	err := waitIO(readCtx, func() error { return decodeLimited(in, &request, maxRequest) })
	cancel()
	reply := Reply{Error: "invalid helper request"}
	if err == nil {
		reply = h.Handle(ctx, request)
	}
	writeCtx, cancel := context.WithTimeout(ctx, replyWriteTimeout)
	defer cancel()
	return waitIO(writeCtx, func() error { return WriteReply(out, reply) })
}

// WriteReply writes reply as the helper's one line of output.
func WriteReply(out io.Writer, reply Reply) error {
	encoded, err := encodeReply(reply)
	if err != nil {
		return err
	}
	if _, err := out.Write(encoded); err != nil {
		return fmt.Errorf("write the MCP reply: %w", err)
	}
	return nil
}

// waitIO returns at ctx's deadline even when operation is blocked in a read or
// write on an inherited pipe that Close cannot interrupt; the single-request
// helper then exits.
func waitIO(ctx context.Context, operation func() error) error {
	finished := make(chan error, 1)
	go func() { finished <- operation() }()
	select {
	case err := <-finished:
		return err
	case <-ctx.Done():
		return fmt.Errorf("MCP helper stream: %w", ctx.Err())
	}
}

var errDecode = errors.New("expected one JSON object")

// decodeLimited reads one JSON object of at most limit bytes into target,
// refusing unknown fields and anything after it.
func decodeLimited(in io.Reader, target any, limit int) error {
	content, err := io.ReadAll(io.LimitReader(in, int64(limit)+1))
	if err != nil {
		return fmt.Errorf("read the MCP request: %w", err)
	}
	if len(content) > limit || !bytes.HasPrefix(bytes.TrimSpace(content), []byte("{")) {
		return errDecode
	}
	if err := decodeOne(content, target); err != nil {
		return fmt.Errorf("decode the MCP request: %w", err)
	}
	return nil
}

// decodeOne decodes the one JSON value content holds into target, keeping the
// precision of every number and refusing unknown fields and anything after it.
func decodeOne(content []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("%w: %w", errDecode, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errDecode
	}
	return nil
}
