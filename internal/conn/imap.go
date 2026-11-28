package conn

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
)

const (
	imapGreetingOKPrefix      = "* OK"
	imapGreetingPreauthPrefix = "* PREAUTH"
	imapGreetingByePrefix     = "* BYE"
	imapLoginCommand          = "LOGIN"
	imapLogoutCommand         = "LOGOUT"
	imapStatusOK              = "OK"
	imapStatusFieldIndex      = 0
	imapTagLogin              = "a1"
	imapTagLogout             = "a2"
	imapTerminator            = "\r\n"
	imapUntaggedPrefix        = "* "
)

// imapProtocol probes an IMAP server natively (RFC 3501). With no credentials it
// is an anonymous connectivity check: it reads the greeting and verifies the
// server is ready. With a user/password it performs a LOGIN. TLS is implicit
// (IMAPS) when enabled — use port 993.
type imapProtocol struct{}

func (imapProtocol) Name() string       { return ProtocolNameIMAP }
func (imapProtocol) DefaultPort() int   { return defaultPortIMAP }
func (imapProtocol) RequiresUser() bool { return false }

func (imapProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	return probeBanner(ctx, cfg, defaultPortIMAP, imapHandshake)
}

// imapHandshake reads the server greeting (which must be OK or PREAUTH; a BYE
// greeting that says the refusal is temporary is a busy verdict), performs
// a LOGIN when credentials are supplied (and the server is not already
// pre-authenticated; a NO or BYE to it that says the refusal is temporary is
// busy too), and logs out. The greeting banner is returned in Extra.
func imapHandshake(rw io.ReadWriter, cfg Config) (Result, error) {
	br := bufio.NewReader(rw)
	greeting, err := readCRLFLine(br)
	if err != nil {
		return Result{}, err
	}
	res := Result{Extra: map[string]string{extraGreeting: strings.TrimSpace(greeting)}}

	if reason, bye := strings.CutPrefix(strings.TrimSpace(greeting), imapGreetingByePrefix); bye {
		if busy, ok := refusalBusy(replyBye, reason); ok {
			return busyResult(res, busy), nil
		}
		return Result{}, fmt.Errorf("server refused the connection: %s", strings.TrimSpace(greeting))
	}
	preauth := strings.HasPrefix(greeting, imapGreetingPreauthPrefix)
	if !strings.HasPrefix(greeting, imapGreetingOKPrefix) && !preauth {
		return Result{}, fmt.Errorf("unexpected greeting: %s", strings.TrimSpace(greeting))
	}

	if (cfg.User != "" || cfg.Password != "") && !preauth {
		if _, err := fmt.Fprintf(rw, "%s %s %s %s%s", imapTagLogin, imapLoginCommand, imapQuote(cfg.User), imapQuote(cfg.Password), imapTerminator); err != nil {
			return Result{}, probeErr(ProtocolNameIMAP, stepLogin, err)
		}
		ok, status, err := readIMAPTagged(br, imapTagLogin)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			word, text, _ := strings.Cut(status, " ")
			if busy, isBusy := refusalBusy(strings.ToUpper(word), text); isBusy {
				return busyResult(res, busy), nil
			}
			return Result{}, fmt.Errorf("login failed: %s", status)
		}
	}

	// Best-effort logout (reply ignored).
	_, _ = fmt.Fprintf(rw, "%s %s%s", imapTagLogout, imapLogoutCommand, imapTerminator)
	return res, nil
}

// imapQuote renders s as an IMAP quoted string, escaping backslash and quote.
func imapQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// readIMAPTagged reads response lines until the one tagged with tag, reporting
// whether its status is OK and the full status line. Untagged ("*") lines are
// skipped, except a BYE: the server closes after it, so it is the answer.
func readIMAPTagged(br *bufio.Reader, tag string) (ok bool, status string, err error) {
	for {
		line, err := readCRLFLine(br)
		if err != nil {
			return false, "", err
		}
		if after, ok0 := strings.CutPrefix(line, tag+" "); ok0 {
			rest := strings.TrimSpace(after)
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				return false, line, nil
			}
			return strings.EqualFold(fields[imapStatusFieldIndex], imapStatusOK), rest, nil
		}
		if strings.HasPrefix(line, imapGreetingByePrefix) {
			return false, strings.TrimSpace(strings.TrimPrefix(line, imapUntaggedPrefix)), nil
		}
		// otherwise an untagged "*" line — keep reading.
	}
}
