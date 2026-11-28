package conn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// popProtocol probes a POP3 server natively (RFC 1939). With no user it is an
// anonymous connectivity check (verify the server greets +OK). With a
// user/password it performs USER/PASS authentication. TLS is implicit (POP3S)
// when enabled — use port 995.
type popProtocol struct{}

func (popProtocol) Name() string       { return ProtocolNamePOP }
func (popProtocol) DefaultPort() int   { return defaultPortPOP }
func (popProtocol) RequiresUser() bool { return false }

const (
	popCommandPassFormat = "PASS %s\r\n"
	popCommandQuit       = "QUIT\r\n"
	popCommandUserFormat = "USER %s\r\n"
	popReplyERR          = "-ERR"
	popReplyOK           = "+OK"
)

func (popProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	return probeBanner(ctx, cfg, defaultPortPOP, popHandshake)
}

// popHandshake reads the +OK greeting, authenticates with USER/PASS when a user
// is supplied, and quits. POP3 has no password-only or pre-auth mode, so auth is
// gated on a username; with none it is an anonymous connectivity check.
func popHandshake(rw io.ReadWriter, cfg Config) (Result, error) {
	br := bufio.NewReader(rw)
	greeting, err := readPOPReply(br)
	if err != nil {
		return popRefused(Result{}, "greeting", err)
	}
	res := Result{Extra: map[string]string{extraGreeting: greeting}}

	if cfg.User != "" {
		if _, err := fmt.Fprintf(rw, popCommandUserFormat, cfg.User); err != nil {
			return Result{}, probeErr(ProtocolNamePOP, stepPOPUser, err)
		}
		if _, err := readPOPReply(br); err != nil {
			return popRefused(res, "user", err)
		}
		if _, err := fmt.Fprintf(rw, popCommandPassFormat, cfg.Password); err != nil {
			return Result{}, probeErr(ProtocolNamePOP, stepPOPPass, err)
		}
		if _, err := readPOPReply(br); err != nil {
			return popRefused(res, "pass", err)
		}
	}

	_, _ = fmt.Fprint(rw, popCommandQuit) // best effort
	return res, nil
}

// popRefused reports a failed greeting, USER or PASS stage. A -ERR that says
// the refusal is temporary ([SYS/TEMP], [IN-USE], too many connections,
// shutting down) is busy: the server is alive but not serving now.
func popRefused(res Result, stage string, err error) (Result, error) {
	if refused, ok := errors.AsType[replyError](err); ok {
		if busy, ok := refusalBusy(popReplyERR, string(refused)); ok {
			return busyResult(res, busy), nil
		}
	}
	return Result{}, fmt.Errorf("%s: %w", stage, err)
}

// readPOPReply reads one status line: "+OK <text>" returns the text; "-ERR
// <text>" returns it as a replyError.
func readPOPReply(br *bufio.Reader) (string, error) {
	line, err := readCRLFLine(br)
	if err != nil {
		return "", err
	}
	switch {
	case strings.HasPrefix(line, popReplyOK):
		return strings.TrimSpace(strings.TrimPrefix(line, popReplyOK)), nil
	case strings.HasPrefix(line, popReplyERR):
		return "", replyError(strings.TrimSpace(strings.TrimPrefix(line, popReplyERR)))
	default:
		return "", fmt.Errorf("unexpected reply: %s", line)
	}
}
