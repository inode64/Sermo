package conn

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"sermo/internal/netutil"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBuildLDAPURL(t *testing.T) {
	tests := []struct {
		name    string
		host    string
		port    int
		tlsMode string
		wantURL string
		wantTLS bool
	}{
		{name: "plain", host: "dir.example", port: 389, wantURL: "ldap://dir.example:389"},
		{name: "TLS", host: "dir.example", port: 636, tlsMode: "true", wantURL: "ldaps://dir.example:636", wantTLS: true},
		{name: "skip verify", host: "d", port: 636, tlsMode: "skip-verify", wantURL: "ldaps://d:636", wantTLS: true},
		{name: "IPv6", host: "2001:db8::1", port: 636, tlsMode: "true", wantURL: "ldaps://[2001:db8::1]:636", wantTLS: true},
		{name: "zoned IPv6", host: "fe80::1%eth0", port: 389, wantURL: "ldap://[fe80::1%25eth0]:389"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gotURL, gotTLS := buildLDAPURL(test.host, test.port, test.tlsMode)
			if gotURL != test.wantURL || gotTLS != test.wantTLS {
				t.Fatalf("buildLDAPURL() = %q, %v; want %q, %v", gotURL, gotTLS, test.wantURL, test.wantTLS)
			}
		})
	}
}

// A zone left unescaped ends the probe in go-ldap's URL parser, before any dial.
func TestLDAPProbeDialsAZonedHost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, err := ldapProbe(ctx, Config{Host: "fe80::1%sermo-no-such-link", Port: defaultPortLDAP})
	if err == nil || strings.Contains(err.Error(), "invalid URL escape") {
		t.Fatalf("ldapProbe() error = %v, want a dial failure", err)
	}
}

func TestLDAPSucceeds(t *testing.T) {
	// Anonymous: success if the server responded at all (bind ok OR an LDAP-level
	// rejection), not on a network error.
	if !ldapSucceeds(true, true, false) {
		t.Fatal("anonymous bind ok must succeed")
	}
	if !ldapSucceeds(false, true, false) {
		t.Fatal("anonymous: an LDAP rejection still proves the server is up")
	}
	if ldapSucceeds(false, false, false) {
		t.Fatal("anonymous: a network error must fail")
	}
	// Credentialed: the bind must succeed.
	if ldapSucceeds(false, true, true) {
		t.Fatal("credentialed: a bind rejection must fail")
	}
	if !ldapSucceeds(true, true, true) {
		t.Fatal("credentialed: a successful bind must pass")
	}
}

// TestLDAPProbeHonorsDeadlineAfterSlowHandshake covers an LDAPS server whose
// handshake consumes most of the budget and which then never answers the bind:
// the probe must end at its deadline, not a full timeout after the dial.
func TestLDAPProbeHonorsDeadlineAfterSlowHandshake(t *testing.T) {
	serverTLS, _ := smtpAcceptanceTestTLS(t)
	port := serveOnce(t, func(c net.Conn) {
		time.Sleep(300 * time.Millisecond)
		tc := tls.Server(c, serverTLS)
		if err := tc.Handshake(); err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, tc) // never reply to the bind
	})
	const budget = 500 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	probe, _ := Lookup(ProtocolNameLDAP)
	start := time.Now()
	_, err := probe.Probe(ctx, Config{Host: "127.0.0.1", Port: port, TLS: netutil.TLSModeSkipVerify})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("probe of a silent directory succeeded")
	}
	if elapsed > budget+200*time.Millisecond {
		t.Fatalf("probe took %v, want it to end near its %v deadline", elapsed, budget)
	}
}

// ldapResultServer answers every bind with the given LDAP result code.
func ldapResultServer(t *testing.T, resultCode byte) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				buf := make([]byte, 512)
				n, err := c.Read(buf)
				if err != nil || n < 5 {
					return
				}
				id := buf[4] // 30 LL 02 01 ID
				_, _ = c.Write([]byte{0x30, 0x0c, 0x02, 0x01, id, 0x61, 0x07, 0x0a, 0x01, resultCode, 0x04, 0x00, 0x04, 0x00})
				_ = c.SetReadDeadline(time.Now().Add(time.Second))
				_, _ = c.Read(buf)
			}()
		}
	}()
	host, portText, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portText)
	return host, port
}

// busy(51) and unavailable(52) mean the directory answered that it cannot
// serve now: busy evidence with or without credentials, never healthy.
func TestLDAPProbeBusyResultCodes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, code := range []byte{51, 52} {
		host, port := ldapResultServer(t, code)
		for _, cfg := range []Config{
			{Host: host, Port: port, User: "cn=probe", Password: "x"},
			{Host: host, Port: port},
		} {
			res, err := ldapProtocol{}.Probe(ctx, cfg)
			if err != nil || !res.Busy {
				t.Errorf("code %d user %q: res=%+v err=%v, want busy", code, cfg.User, res, err)
			}
		}
	}
}
