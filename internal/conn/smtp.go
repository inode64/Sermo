package conn

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
)

// smtpProtocol probes an SMTP server natively (RFC 5321). With no user it is an
// anonymous connectivity check (greeting + EHLO). With a user/password it
// performs AUTH PLAIN. TLS is implicit (SMTPS) when enabled — use port 465.
type smtpProtocol struct{}

func (smtpProtocol) Name() string       { return ProtocolNameSMTP }
func (smtpProtocol) DefaultPort() int   { return defaultPortSMTP }
func (smtpProtocol) RequiresUser() bool { return false }

const (
	smtpAuthPlainDelimiter      = "\x00"
	smtpCommandAuthPlainFormat  = "AUTH PLAIN %s\r\n"
	smtpCommandEHLO             = "EHLO sermo\r\n"
	smtpCommandHELO             = "HELO sermo\r\n"
	smtpCommandQuit             = "QUIT\r\n"
	smtpStatusAuthSucceeded     = 235
	smtpStatusGreetingReady     = 220
	smtpStatusRequestedActionOK = 250
)

func (smtpProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	return probeBanner(ctx, cfg, defaultPortSMTP, smtpHandshake)
}

// smtpHandshake reads the 220 greeting, greets with EHLO (falling back to HELO),
// authenticates with AUTH PLAIN when a user is supplied, and quits. A 421
// greeting or reply to EHLO/HELO is a busy verdict, and so is a 421, a 454 or a
// temporary refusal to AUTH. The multi-line RFC 959 reply format is parsed by
// net/textproto.
func smtpHandshake(rw io.ReadWriter, cfg Config) (Result, error) {
	tp, code, greeting, err := readTextGreeting(rw)
	if err != nil {
		return Result{}, err
	}
	res := Result{Extra: map[string]string{extraGreeting: greeting}}
	if busy, ok := greetingBusy(code, greeting, replyCodeServiceNotAvailable); ok {
		return busyResult(res, busy), nil
	}
	if code != smtpStatusGreetingReady {
		return Result{}, unexpectedGreeting(code, greeting)
	}

	code, text, err := sendTextCommand(rw, tp, smtpCommandEHLO)
	if err != nil {
		return Result{}, err
	}
	// Older servers may not support EHLO. A 421 is not that: the server closes
	// after it, so a HELO would read EOF and lose the verdict.
	if code != smtpStatusRequestedActionOK && code != replyCodeServiceNotAvailable {
		if code, text, err = sendTextCommand(rw, tp, smtpCommandHELO); err != nil {
			return Result{}, err
		}
	}
	if busy, ok := greetingBusy(code, text, replyCodeServiceNotAvailable); ok {
		return busyResult(res, busy), nil
	}
	if code != smtpStatusRequestedActionOK {
		return Result{}, fmt.Errorf("EHLO/HELO refused: %d %s", code, text)
	}

	if cfg.User != "" {
		token := base64.StdEncoding.EncodeToString([]byte(smtpAuthPlainDelimiter + cfg.User + smtpAuthPlainDelimiter + cfg.Password))
		code, text, err := sendTextCommand(rw, tp, fmt.Sprintf(smtpCommandAuthPlainFormat, token))
		if err != nil {
			return Result{}, err
		}
		if code != smtpStatusAuthSucceeded {
			if busy, ok := loginRefusalBusy(code, text, replyCodeServiceNotAvailable, smtpReplyCodeTemporaryAuth); ok {
				return busyResult(res, busy), nil
			}
			return Result{}, fmt.Errorf("auth failed: %d %s", code, text)
		}
	}

	_, _ = fmt.Fprint(rw, smtpCommandQuit) // best effort
	return res, nil
}
