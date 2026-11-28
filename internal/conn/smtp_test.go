package conn

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

func TestSMTPHandshakeAnonymous(t *testing.T) {
	replies := "220 mail.example ESMTP Postfix\r\n" +
		"250-mail.example\r\n250-PIPELINING\r\n250 AUTH PLAIN LOGIN\r\n"
	conn := rw{in: strings.NewReader(replies), out: &bytes.Buffer{}}
	res, err := smtpHandshake(conn, Config{})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	sent := conn.out.String()
	if !strings.Contains(sent, "EHLO") {
		t.Fatalf("must send EHLO: %q", sent)
	}
	if strings.Contains(sent, "AUTH") {
		t.Fatalf("anonymous check must not AUTH: %q", sent)
	}
	if !strings.Contains(res.Extra["greeting"], "Postfix") {
		t.Fatalf("greeting not captured: %v", res.Extra)
	}
}

func TestSMTPHandshakeAuthPlain(t *testing.T) {
	replies := "220 ready\r\n250 mail\r\n235 2.7.0 Authentication successful\r\n"
	conn := rw{in: strings.NewReader(replies), out: &bytes.Buffer{}}
	if _, err := smtpHandshake(conn, Config{User: "joe", Password: "secret"}); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	sent := conn.out.String()
	// Extract the AUTH PLAIN argument and verify it decodes to \0user\0pass.
	_, after, ok := strings.Cut(sent, "AUTH PLAIN ")
	if !ok {
		t.Fatalf("AUTH PLAIN not sent: %q", sent)
	}
	arg, _, _ := strings.Cut(after, "\r\n")
	raw, err := base64.StdEncoding.DecodeString(arg)
	if err != nil {
		t.Fatalf("auth arg not base64: %q", arg)
	}
	if string(raw) != "\x00joe\x00secret" {
		t.Fatalf("auth payload = %q, want \\x00joe\\x00secret", raw)
	}
}

func TestSMTPHandshakeAuthFails(t *testing.T) {
	replies := "220 ready\r\n250 mail\r\n535 5.7.8 authentication failed\r\n"
	assertHandshakeFails(t, smtpHandshake, replies, Config{User: "joe", Password: "bad"})
}

func TestSMTPHandshakeBadGreeting(t *testing.T) {
	assertHandshakeFails(t, smtpHandshake, "554 no service here\r\n", Config{})
}

// A 421 greeting (too many concurrent connections, shutting down) is busy.
func TestSMTPHandshakeBusyGreeting(t *testing.T) {
	assertHandshakeBusy(t, smtpHandshake, "421 mx.example.com Too many concurrent SMTP connections; please try again later\r\n", Config{}, "421")
}

// A 421 to EHLO or HELO is the refusal a 421 greeting is: the server closes after
// it, so asking again would only read EOF and lose the verdict.
func TestSMTPHandshakeBusyHello(t *testing.T) {
	for name, replies := range map[string]string{
		"EHLO": "220 ready\r\n421 4.3.2 Service shutting down\r\n",
		"HELO": "220 ready\r\n502 command not implemented\r\n421 4.3.2 Service shutting down\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			assertHandshakeBusy(t, smtpHandshake, replies, Config{}, "421")
		})
	}
}

func TestSMTPHandshakeHELOFallback(t *testing.T) {
	// EHLO not implemented (502) -> fall back to HELO.
	replies := "220 ready\r\n502 command not implemented\r\n250 mail\r\n"
	conn := rw{in: strings.NewReader(replies), out: &bytes.Buffer{}}
	if _, err := smtpHandshake(conn, Config{}); err != nil {
		t.Fatalf("HELO fallback should succeed: %v", err)
	}
	if !strings.Contains(conn.out.String(), "HELO ") {
		t.Fatalf("must fall back to HELO: %q", conn.out.String())
	}
}

func TestSMTPHandshakeRejectsMalformedMultilineGreeting(t *testing.T) {
	// A multi-line greeting whose continuation never terminates with the opening
	// code is malformed; the probe must fail rather than misread it.
	assertHandshakeFails(t, smtpHandshake, "220-Welcome\r\n421 service closing\r\n", Config{})
}

// An AUTH refused because the server cannot authenticate now (454 temporary
// authentication failure, 421 closing) is busy; rejected credentials (535)
// stay a failure (TestSMTPHandshakeAuthFails).
func TestSMTPHandshakeBusyAuth(t *testing.T) {
	creds := Config{User: "joe", Password: "secret"}
	for name, tc := range map[string]struct{ reply, code string }{
		"454": {"454 4.7.0 Temporary authentication failure\r\n", "454"},
		"421": {"421 4.7.0 mail.example Error: too many errors\r\n", "421"},
	} {
		t.Run(name, func(t *testing.T) {
			assertHandshakeBusy(t, smtpHandshake, "220 ready\r\n250 mail\r\n"+tc.reply, creds, tc.code)
		})
	}
}
