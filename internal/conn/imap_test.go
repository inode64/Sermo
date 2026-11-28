package conn

import (
	"bytes"
	"strings"
	"testing"
)

func TestIMAPHandshakeAnonymous(t *testing.T) {
	// Anonymous: only the greeting is read; no LOGIN is sent.
	assertHandshakeAnonymous(t, imapHandshake, "* OK [CAPABILITY IMAP4rev1] Dovecot ready.\r\n", "LOGIN", "Dovecot ready")
}

func TestIMAPHandshakeLogin(t *testing.T) {
	replies := "* OK ready\r\n" + "a1 OK [CAPABILITY IMAP4rev1] Logged in\r\n"
	// The quote in the password must arrive escaped inside the quoted string.
	assertHandshakeLogin(t, imapHandshake, replies, Config{User: "joe@x.com", Password: "p\"ss"},
		"LOGIN", "joe@x.com", `"p\"ss"`)
}

func TestIMAPHandshakeLoginFails(t *testing.T) {
	replies := "* OK ready\r\n" + "a1 NO [AUTHENTICATIONFAILED] Invalid credentials\r\n"
	assertHandshakeFails(t, imapHandshake, replies, Config{User: "u", Password: "bad"})
}

func TestIMAPHandshakeBadGreeting(t *testing.T) {
	assertHandshakeFails(t, imapHandshake, "garbage\r\n", Config{})
}

// A BYE greeting that says the refusal is temporary is busy; any other BYE
// (an internal error) stays a failure, so a broken server can be restarted.
func TestIMAPHandshakeBusyGreeting(t *testing.T) {
	assertHandshakeBusy(t, imapHandshake, "* BYE Too many connections\r\n", Config{}, "BYE")
	assertHandshakeBusy(t, imapHandshake, "* BYE [UNAVAILABLE] Server shutting down\r\n", Config{}, "BYE")
	assertHandshakeFails(t, imapHandshake, "* BYE Internal error occurred. Refer to server log\r\n", Config{})
}

func TestIMAPHandshakePreauth(t *testing.T) {
	// PREAUTH greeting means already authenticated; no LOGIN needed even with creds.
	conn := rw{in: strings.NewReader("* PREAUTH IMAP4rev1 server ready\r\n"), out: &bytes.Buffer{}}
	if _, err := imapHandshake(conn, Config{User: "u", Password: "p"}); err != nil {
		t.Fatalf("preauth greeting should pass: %v", err)
	}
	if strings.Contains(conn.out.String(), "LOGIN") {
		t.Fatalf("PREAUTH must skip LOGIN: %q", conn.out.String())
	}
}

// A LOGIN refused because the server cannot authenticate now (its auth
// backend is down, a per-user connection limit) is busy; rejected credentials
// stay a failure (TestIMAPHandshakeLoginFails).
func TestIMAPHandshakeBusyLogin(t *testing.T) {
	creds := Config{User: "u", Password: "p"}
	for name, tc := range map[string]struct{ reply, code string }{
		"unavailable": {"a1 NO [UNAVAILABLE] Temporary authentication failure. [mx:2026-11-28 10:00:00]\r\n", "NO"},
		"bye":         {"* BYE Maximum number of connections from user+IP exceeded (mail_max_userip_connections=10)\r\n", "BYE"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := imapHandshake(newRW("* OK ready\r\n"+tc.reply), creds)
			assertBusy(t, res, err, tc.code)
			if res.Extra[extraGreeting] != "* OK ready" {
				t.Fatalf("busy login must keep the greeting: %v", res.Extra)
			}
		})
	}
	assertHandshakeFails(t, imapHandshake, "* OK ready\r\n* BYE Internal error occurred. Refer to server log\r\n", creds)
}
