package notify

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	gomail "github.com/wneessen/go-mail"
	gomailsmtp "github.com/wneessen/go-mail/smtp"

	"sermo/internal/cfgval"
	"sermo/internal/netutil"
)

// dialTimeout bounds the SMTP connection attempt, and is the fallback deadline
// for the whole SMTP conversation when the caller's context carries none, so a
// dead or stalled mail server cannot hang a watch cycle.
const dialTimeout = 15 * time.Second

// Email DSN constants are the supported SMTP URL schemes and their URL prefixes.
const (
	EmailDSNSchemeSMTP  = "smtp"
	EmailDSNSchemeSMTPS = "smtps"
)

const (
	smtpDefaultPort  = 587
	smtpsDefaultPort = 465
)

// emailDSN is a parsed SMTP DSN: smtp://[user:pass@]host[:port] (STARTTLS) or
// smtps://… (implicit TLS, default port 465).
type emailDSN struct {
	host        string
	port        int
	user        string
	pass        string
	implicitTLS bool
}

func (d emailDSN) addr() string { return netutil.JoinHostPort(d.host, d.port) }

// emailSender delivers a built message; injected so tests do not hit the network.
type emailSender func(ctx context.Context, dsn emailDSN, from string, to []string, msg Message) error

// Email is an SMTP notifier. Configured with a DSN, a from address and one or
// more recipients.
type Email struct {
	name string
	from string
	to   []string
	dsn  emailDSN
	send emailSender
}

// Name returns the notifier's configured name.
func (e *Email) Name() string { return e.name }

// Type returns the notifier type identifier.
func (*Email) Type() string { return TypeEmail }

// Send delivers the message over SMTP.
func (e *Email) Send(ctx context.Context, msg Message) error {
	return e.send(ctx, e.dsn, e.from, e.to, msg)
}

// buildEmail constructs an Email notifier from a config entry.
func buildEmail(name string, entry map[string]any) (Notifier, error) {
	dsn, err := parseEmailDSN(cfgval.String(entry[KeyDSN]))
	if err != nil {
		return nil, err
	}
	from := cfgval.String(entry[KeyFrom])
	to := cfgval.StringList(entry[KeyTo])
	return &Email{name: name, from: from, to: to, dsn: dsn, send: smtpSend}, nil
}

// parseEmailDSN parses smtp:// or smtps:// DSNs.
func parseEmailDSN(s string) (emailDSN, error) {
	u, err := url.Parse(s)
	if err != nil {
		return emailDSN{}, fmt.Errorf("invalid dsn %q", netutil.RedactURL(s))
	}
	var d emailDSN
	switch u.Scheme {
	case EmailDSNSchemeSMTP:
		d.implicitTLS = false
	case EmailDSNSchemeSMTPS:
		d.implicitTLS = true
	default:
		return emailDSN{}, fmt.Errorf("dsn scheme %q must be %s or %s", u.Scheme, EmailDSNSchemeSMTP, EmailDSNSchemeSMTPS)
	}
	d.host = u.Hostname()
	if d.host == "" {
		return emailDSN{}, errors.New("dsn requires a host")
	}
	if portText := u.Port(); portText != "" {
		port, err := strconv.Atoi(portText)
		if err != nil || !cfgval.ValidTCPPort(port) {
			return emailDSN{}, fmt.Errorf("invalid SMTP port %q", portText)
		}
		d.port = port
	} else {
		d.port = d.defaultPort()
	}
	if u.User != nil {
		d.user = u.User.Username()
		d.pass, _ = u.User.Password()
	}
	return d, nil
}

func (d emailDSN) defaultPort() int {
	if d.implicitTLS {
		return smtpsDefaultPort
	}
	return smtpDefaultPort
}

// smtpSend connects per the DSN (implicit TLS or opportunistic STARTTLS),
// authenticates when credentials are present (refusing PLAIN over cleartext),
// and delivers the message.
func smtpSend(ctx context.Context, d emailDSN, from string, to []string, msg Message) error {
	return smtpSendWithTLSConfig(ctx, d, from, to, msg, netutil.TLSClientConfig(d.host))
}

// smtpSendWithTLSConfig sends each recipient a message of its own over one
// connection: an address the server refuses ends its whole transaction, so in a
// shared message one closed mailbox would silence every other recipient.
func smtpSendWithTLSConfig(ctx context.Context, d emailDSN, from string, to []string, msg Message, tlsCfg *tls.Config) error {
	mails := make([]*gomail.Msg, len(to))
	for i, address := range to {
		m, err := buildMailMessage(from, address, msg)
		if err != nil {
			return err
		}
		mails[i] = m
	}
	client, err := newSMTPClient(d, tlsCfg, netutil.TimeoutFromContext(ctx, dialTimeout))
	if err != nil {
		return err
	}
	if err := client.DialAndSendWithContext(ctx, mails...); err != nil {
		return smtpResult(to, mails, fmt.Errorf("send email via %s: %w", d.addr(), err))
	}
	return nil
}

// smtpResult grades a send that ended in err by the mails the server took, one
// per address of to. It takes a mail with its 250 after DATA: a failed RSET,
// QUIT or close afterwards must not make the caller send it again.
func smtpResult(to []string, mails []*gomail.Msg, err error) error {
	var missed []string
	for i, m := range mails {
		if !m.IsDelivered() {
			missed = append(missed, to[i])
		}
	}
	switch {
	case len(missed) == 0:
		return nil
	case len(missed) < len(mails):
		return fmt.Errorf("%w, not %s: %w", ErrPartialDelivery, strings.Join(missed, ", "), err)
	case slices.ContainsFunc(mails, (*gomail.Msg).SendErrorIsTemp):
		return Temporary(err)
	default:
		return smtpFailure(err)
	}
}

// smtpFailure marks as Temporary a failure that may pass: a 4xx reply (the
// server's own "try again later"), or a connection or DNS failure and a
// connection the server dropped. A 5xx reply stays definitive even when the
// server then closed the connection and the QUIT failed too, so the reply
// codes are read before the transport errors.
func smtpFailure(err error) error {
	if sendErr, ok := errors.AsType[*gomail.SendError](err); ok {
		if sendErr.IsTemp() {
			return Temporary(err)
		}
		if sendErr.ErrorCode() != 0 {
			return err
		}
	}
	if reply, ok := errors.AsType[*textproto.Error](err); ok {
		if reply.Code/smtpReplyClass == smtpTransientClass {
			return Temporary(err)
		}
		return err
	}
	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return Temporary(err)
	}
	return err
}

// smtpReplyClass divides a three-digit SMTP reply code into its class; class 4
// is a transient negative completion (RFC 5321 section 4.2.1).
const (
	smtpReplyClass     = 100
	smtpTransientClass = 4
)

func newSMTPClient(d emailDSN, tlsCfg *tls.Config, timeout time.Duration) (*gomail.Client, error) {
	opts := []gomail.Option{
		gomail.WithPort(d.port),
		gomail.WithTimeout(timeout),
		gomail.WithTLSConfig(tlsCfg),
		gomail.WithoutNoop(),
	}

	var implicitTLS *tls.Config
	switch {
	case d.implicitTLS:
		implicitTLS = tlsCfg
		opts = append(opts, gomail.WithSSL())
	case d.user != "":
		opts = append(opts, gomail.WithTLSPolicy(gomail.TLSMandatory))
	default:
		opts = append(opts, gomail.WithTLSPolicy(gomail.TLSOpportunistic))
	}
	opts = append(opts, gomail.WithDialContextFunc(smtpDialContext(timeout, implicitTLS)))

	if d.user != "" {
		auth := gomailsmtp.PlainAuth("", d.user, d.pass, d.host, false)
		opts = append(opts, gomail.WithSMTPAuthCustom(auth))
	}

	client, err := gomail.NewClient(d.host, opts...)
	if err != nil {
		return nil, fmt.Errorf("build SMTP client: %w", err)
	}
	return client, nil
}

// smtpDialContext dials with every later deadline clamped to the context's:
// go-mail restarts its own timeout at each step of the conversation. It also
// leaves the TLS of an smtps connection to a custom dialer, so a non-nil
// implicitTLS is negotiated here, over the clamped connection.
func smtpDialContext(timeout time.Duration, implicitTLS *tls.Config) gomail.DialContextFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		dialer := &net.Dialer{Timeout: timeout}
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, fmt.Errorf("dial SMTP %s: %w", address, err)
		}
		if deadline, ok := ctx.Deadline(); ok {
			conn = &boundedDeadlineConn{Conn: conn, limit: deadline}
		}
		if implicitTLS == nil {
			return conn, nil
		}
		tlsConn := tls.Client(conn, implicitTLS)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SMTP TLS handshake with %s: %w", address, err)
		}
		return tlsConn, nil
	}
}

// deadlineKind* name each deadline in the error a failed SetDeadline reports.
const (
	deadlineKindConnection = "connection"
	deadlineKindRead       = "read"
	deadlineKindWrite      = "write"
)

type boundedDeadlineConn struct {
	net.Conn
	limit time.Time
}

func (c *boundedDeadlineConn) SetDeadline(t time.Time) error {
	return c.bound(deadlineKindConnection, c.Conn.SetDeadline, t)
}

func (c *boundedDeadlineConn) SetReadDeadline(t time.Time) error {
	return c.bound(deadlineKindRead, c.Conn.SetReadDeadline, t)
}

func (c *boundedDeadlineConn) SetWriteDeadline(t time.Time) error {
	return c.bound(deadlineKindWrite, c.Conn.SetWriteDeadline, t)
}

// bound applies set with t clamped to the connection's overall limit, naming
// which of the three deadlines failed.
func (c *boundedDeadlineConn) bound(kind string, set func(time.Time) error, t time.Time) error {
	if err := set(c.deadline(t)); err != nil {
		return fmt.Errorf("set %s deadline: %w", kind, err)
	}
	return nil
}

func (c *boundedDeadlineConn) deadline(t time.Time) time.Time {
	if c.limit.IsZero() {
		return t
	}
	if t.IsZero() || t.After(c.limit) {
		return c.limit
	}
	return t
}

func buildMailMessage(from, to string, msg Message) (*gomail.Msg, error) {
	// Quoted-printable keeps every line within 76 octets and the body 7-bit:
	// the services report HTML is a single line of tens of KB and check output
	// can exceed the 998-octet SMTP line limit, which relays fold (corrupting
	// it) or reject, and a relay without 8BITMIME refuses an 8-bit body. Plain
	// ASCII text stays readable in the raw message.
	m := gomail.NewMsg(gomail.WithCharset(gomail.CharsetUTF8), gomail.WithEncoding(gomail.EncodingQP))
	if err := m.From(from); err != nil {
		return nil, fmt.Errorf("from address: %w", err)
	}
	if err := m.To(to); err != nil {
		return nil, fmt.Errorf("to address: %w", err)
	}
	m.Subject(sanitizeHeader(msg.Subject))
	m.SetDate()
	m.SetBodyString(gomail.TypeTextPlain, crlfBody(emailTextBody(msg)))
	if msg.HTML != "" {
		m.AddAlternativeString(gomail.TypeTextHTML, crlfBody(msg.HTML))
	}
	return m, nil
}

// emailTextBody is the plain-text body, ending with the dashboard link when
// the daemon has a public URL.
func emailTextBody(msg Message) string {
	if msg.Link == "" {
		return msg.Body
	}
	if msg.Body == "" {
		return panelLinkLabel + ": " + msg.Link
	}
	return msg.Body + notifyLF + notifyLF + panelLinkLabel + ": " + msg.Link
}

func crlfBody(body string) string {
	body = strings.ReplaceAll(body, notifyCRLF, notifyLF)
	body = strings.ReplaceAll(body, notifyCR, notifyLF)
	body = strings.ReplaceAll(body, notifyLF, notifyCRLF)
	if !strings.HasSuffix(body, notifyCRLF) {
		body += notifyCRLF
	}
	return body
}

// sanitizeHeader strips CR/LF to prevent header injection from a check message.
func sanitizeHeader(s string) string {
	return strings.NewReplacer(notifyCR, notifySP, notifyLF, notifySP).Replace(s)
}
