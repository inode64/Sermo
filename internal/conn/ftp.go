package conn

import (
	"context"
	"fmt"
	"io"
)

// ftpProtocol probes an FTP server natively (RFC 959). With no credentials it is
// an anonymous connectivity check (verify the server greets 220). With a
// user/password it performs USER/PASS login; a password with no user logs in as
// "anonymous". TLS is implicit (FTPS) when enabled — use port 990.
type ftpProtocol struct{}

func (ftpProtocol) Name() string       { return ProtocolNameFTP }
func (ftpProtocol) DefaultPort() int   { return defaultPortFTP }
func (ftpProtocol) RequiresUser() bool { return false }

const (
	ftpAnonymousUser     = "anonymous"
	ftpCommandPassFormat = "PASS %s\r\n"
	ftpCommandQuit       = "QUIT\r\n"
	ftpCommandUserFormat = "USER %s\r\n"
	ftpStatusLoggedIn    = 230
	ftpStatusNeedAccount = 332
	ftpStatusNeedPass    = 331
	ftpStatusReady       = 220
)

func (ftpProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	return probeBanner(ctx, cfg, defaultPortFTP, ftpHandshake)
}

// ftpHandshake reads the 220 greeting (421 and 120 are busy verdicts), logs in
// with USER/PASS when credentials are supplied (a 421 or a temporary refusal,
// such as ProFTPD's MaxClients 530, is busy), and quits. FTP shares SMTP's
// multi-line reply format.
func ftpHandshake(rw io.ReadWriter, cfg Config) (Result, error) {
	tp, code, greeting, err := readTextGreeting(rw)
	if err != nil {
		return Result{}, err
	}
	res := Result{Extra: map[string]string{extraGreeting: greeting}}
	if busy, ok := greetingBusy(code, greeting, replyCodeServiceNotAvailable, ftpReplyCodeReadyLater); ok {
		return busyResult(res, busy), nil
	}
	if code != ftpStatusReady {
		return Result{}, unexpectedGreeting(code, greeting)
	}

	if cfg.User != "" || cfg.Password != "" {
		user := cfg.User
		if user == "" {
			user = ftpAnonymousUser
		}
		code, text, err := sendTextCommand(rw, tp, fmt.Sprintf(ftpCommandUserFormat, user))
		if err != nil {
			return Result{}, err
		}
		switch {
		case code == ftpStatusLoggedIn: // logged in, no password needed
		case code == ftpStatusNeedPass || code == ftpStatusNeedAccount: // password (or account) required
			code, text, err = sendTextCommand(rw, tp, fmt.Sprintf(ftpCommandPassFormat, cfg.Password))
			if err != nil {
				return Result{}, err
			}
			if code != ftpStatusLoggedIn {
				if busy, ok := loginRefusalBusy(code, text, replyCodeServiceNotAvailable); ok {
					return busyResult(res, busy), nil
				}
				return Result{}, fmt.Errorf("login failed: %d %s", code, text)
			}
		default:
			if busy, ok := loginRefusalBusy(code, text, replyCodeServiceNotAvailable); ok {
				return busyResult(res, busy), nil
			}
			return Result{}, fmt.Errorf("USER refused: %d %s", code, text)
		}
	}

	_, _ = fmt.Fprint(rw, ftpCommandQuit) // best effort
	return res, nil
}
