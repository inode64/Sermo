package conn

import (
	"bytes"
	"strings"
	"testing"
)

func TestFTPHandshakeAnonymous(t *testing.T) {
	assertHandshakeAnonymous(t, ftpHandshake, "220-Welcome\r\n220 ProFTPD 1.3 ready\r\n", "USER", "ProFTPD")
}

func TestFTPHandshakeLogin(t *testing.T) {
	replies := "220 ready\r\n" + "331 password required\r\n" + "230 user logged in\r\n"
	assertHandshakeLogin(t, ftpHandshake, replies, Config{User: "joe", Password: "secret"}, "USER joe", "PASS secret")
}

func TestFTPHandshakeUserNoPassword(t *testing.T) {
	// Server accepts the user without a password (230 straight after USER).
	replies := "220 ready\r\n" + "230 logged in\r\n"
	conn := rw{in: strings.NewReader(replies), out: &bytes.Buffer{}}
	if _, err := ftpHandshake(conn, Config{User: "guest"}); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if strings.Contains(conn.out.String(), "PASS") {
		t.Fatalf("must not send PASS when USER already returned 230: %q", conn.out.String())
	}
}

func TestFTPHandshakePasswordOnlyIsAnonymous(t *testing.T) {
	replies := "220 ready\r\n" + "331 need password\r\n" + "230 ok\r\n"
	conn := rw{in: strings.NewReader(replies), out: &bytes.Buffer{}}
	if _, err := ftpHandshake(conn, Config{Password: "me@example.com"}); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if !strings.Contains(conn.out.String(), "USER anonymous") {
		t.Fatalf("a password without a user should log in as anonymous: %q", conn.out.String())
	}
}

func TestFTPHandshakeLoginFails(t *testing.T) {
	replies := "220 ready\r\n" + "331 need password\r\n" + "530 login incorrect\r\n"
	assertHandshakeFails(t, ftpHandshake, replies, Config{User: "joe", Password: "bad"})
}

func TestFTPHandshakeBadGreeting(t *testing.T) {
	assertHandshakeFails(t, ftpHandshake, "554 no service here\r\n", Config{})
}

// A server past MaxClients (421) or one not ready yet (120) answered: busy.
func TestFTPHandshakeBusyGreeting(t *testing.T) {
	assertHandshakeBusy(t, ftpHandshake, "421 Too many users, sorry\r\n", Config{}, "421")
	assertHandshakeBusy(t, ftpHandshake, "120 Service ready in 5 minutes\r\n", Config{}, "120")
}

// A USER or PASS refused because the server will not serve now (421, or a 530
// that says a client limit was reached) is busy; a wrong password stays a
// failure (TestFTPHandshakeLoginFails).
func TestFTPHandshakeBusyLogin(t *testing.T) {
	creds := Config{User: "joe", Password: "secret"}
	for name, tc := range map[string]struct{ replies, code string }{
		"421 to USER": {"220 ready\r\n421 Too many connections\r\n", "421"},
		"421 to PASS": {"220 ready\r\n331 need password\r\n421 Service not available, closing control connection\r\n", "421"},
		"max clients": {"220 ready\r\n331 need password\r\n530 Sorry, the maximum number of clients (10) from your host are already connected.\r\n", "530"},
	} {
		t.Run(name, func(t *testing.T) {
			assertHandshakeBusy(t, ftpHandshake, tc.replies, creds, tc.code)
		})
	}
	assertHandshakeFails(t, ftpHandshake, "220 ready\r\n530 Permission denied\r\n", creds)
}

// A greeting cut before its line terminator is not a complete reply.
func TestTextGreetingCutBeforeItsTerminatorIsAnError(t *testing.T) {
	cut := func(reply string) rw {
		return rw{in: strings.NewReader(reply), out: &bytes.Buffer{}}
	}
	if res, err := ftpHandshake(cut("220 ProFTPD Server"), Config{}); err == nil {
		t.Errorf("ftp: truncated greeting read as healthy: %+v", res)
	}
	if res, err := nntpHandshake(cut("200 news server"), Config{}); err == nil {
		t.Errorf("nntp: truncated greeting read as healthy: %+v", res)
	}
	if res, err := ftpHandshake(cut("421 Too many conn"), Config{}); err == nil {
		t.Errorf("ftp: truncated refusal read as an answer: %+v", res)
	}
}
