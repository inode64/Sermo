package conn

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// buildMySQLHandshake builds an Initial Handshake Packet (protocol 10) whose
// server_version is the given string.
func buildMySQLHandshake(version string) []byte {
	payload := []byte{0x0a}
	payload = append(payload, version...)
	payload = append(payload, 0, 0, 0, 0, 0)   // null terminator plus unused connection id
	hdr := []byte{byte(len(payload)), 0, 0, 0} // 3-byte LE length + seq id
	return append(hdr, payload...)
}

// serveMySQL accepts one connection and writes reply (the server speaks first).
func serveMySQL(t *testing.T, reply []byte) int {
	t.Helper()
	return serveOnce(t, func(c net.Conn) {
		_, _ = c.Write(reply)
		_, _ = io.Copy(io.Discard, c)
	})
}

func TestMySQLGreeting(t *testing.T) {
	res, err := mysqlProtocol{}.Probe(context.Background(),
		Config{Host: "127.0.0.1", Port: serveMySQL(t, buildMySQLHandshake("11.4.2-MariaDB"))})
	if err != nil {
		t.Fatalf("greeting probe: %v", err)
	}
	if res.Version != "11.4.2-MariaDB" {
		t.Fatalf("version = %q, want 11.4.2-MariaDB", res.Version)
	}
}

// mysqlERRReply builds an ERR packet: 0xff, the 2-byte LE number, then the
// message (optionally after a "#SQLSTATE" marker).
func mysqlERRReply(number uint16, message string) []byte {
	payload := append([]byte{0xff, byte(number), byte(number >> 8)}, message...)
	return append([]byte{byte(len(payload)), 0, 0, 0}, payload...)
}

// A saturation refusal is busy, with and without the SQLSTATE marker; any
// other refusal (host not allowed) stays an error carrying its number.
func TestMySQLGreetingErrPacket(t *testing.T) {
	for _, tc := range []struct {
		name    string
		number  uint16
		message string
		reason  string
	}{
		{"too many connections", 1040, "Too many connections", "Too many connections"},
		{"with sqlstate", 1040, "#08004Too many connections", "Too many connections"},
		{"host blocked", 1129, "Host 'x' is blocked because of many connection errors", "Host 'x' is blocked because of many connection errors"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := (mysqlProtocol{}).Probe(context.Background(),
				Config{Host: "127.0.0.1", Port: serveMySQL(t, mysqlERRReply(tc.number, tc.message))})
			assertBusy(t, res, err, strconv.Itoa(int(tc.number)))
			if res.Extra[ExtraKeyBusyReason] != tc.reason {
				t.Fatalf("reason = %q, want %q", res.Extra[ExtraKeyBusyReason], tc.reason)
			}
		})
	}
	_, err := (mysqlProtocol{}).Probe(context.Background(),
		Config{Host: "127.0.0.1", Port: serveMySQL(t, mysqlERRReply(1130, "Host 'x' is not allowed to connect"))})
	if err == nil || !strings.Contains(err.Error(), "(1130)") {
		t.Fatalf("a non-busy refusal must fail with its number: %v", err)
	}
}

func TestMySQLGreetingNotMySQL(t *testing.T) {
	// A peer whose first packet is not a protocol-10 handshake must fail.
	reply := []byte{0x02, 0, 0, 0, 0x99, 0x00}
	if _, err := (mysqlProtocol{}).Probe(context.Background(),
		Config{Host: "127.0.0.1", Port: serveMySQL(t, reply)}); err == nil {
		t.Fatal("a non-handshake first packet must fail the probe")
	}
}

func TestBuildDSN(t *testing.T) {
	dsn := mysqlDSNForTest(Config{
		Host: "db.example", Port: 3307, User: "monitor",
		Password: "p@ss:w/rd", Database: "app", TLS: "skip-verify",
	})
	c, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("ParseDSN(%q): %v", dsn, err)
	}
	if c.User != "monitor" || c.Passwd != "p@ss:w/rd" {
		t.Fatalf("creds = %q/%q", c.User, c.Passwd)
	}
	if c.Net != "tcp" || c.Addr != "db.example:3307" {
		t.Fatalf("addr = %s %q", c.Net, c.Addr)
	}
	if c.DBName != "app" {
		t.Fatalf("db = %q", c.DBName)
	}
	if c.TLSConfig != "skip-verify" {
		t.Fatalf("tls = %q, want skip-verify", c.TLSConfig)
	}
}

func TestBuildDSNDefaultsAndPlaintext(t *testing.T) {
	dsn := mysqlDSNForTest(Config{User: "u"})
	c, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != "127.0.0.1:3306" {
		t.Fatalf("addr = %q, want default 127.0.0.1:3306", c.Addr)
	}
	if c.TLSConfig != "" {
		t.Fatalf("tls = %q, want empty (plaintext) by default", c.TLSConfig)
	}
}

// Only the verified mode has no use on a socket: the driver refuses it there for
// want of a host name.
func TestBuildDSNDropsVerifiedTLSOnSocket(t *testing.T) {
	const socket = "/run/mysqld/mysqld.sock"
	for mode, want := range map[string]string{"true": "", "required": "", "skip-verify": "skip-verify", "preferred": "preferred"} {
		c, err := mysql.ParseDSN(mysqlDSNForTest(Config{User: "u", Socket: socket, TLS: mode}))
		if err != nil {
			t.Fatal(err)
		}
		if c.Net != networkUnix || c.Addr != socket || c.TLSConfig != want {
			t.Fatalf("tls %q: dsn = %s %q tls %q, want the socket with tls %q", mode, c.Net, c.Addr, c.TLSConfig, want)
		}
	}
}

func mysqlDSNForTest(cfg Config) string {
	return buildMySQLConfigWithTarget(newProbeTarget(Resolve(mysqlProtocol{}, cfg))).FormatDSN()
}

// TestMySQLAuthenticatedProbeUsesSocket keeps the credentialed path on the
// configured Unix socket, like the greeting path, instead of dialing TCP.
func TestMySQLAuthenticatedProbeUsesSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mysqld.sock")
	ln, err := net.Listen(networkUnix, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := make(chan struct{}, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		accepted <- struct{}{}
		_ = c.Close()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	probe, _ := Lookup(ProtocolNameMySQL)
	// The closed TCP port proves the socket, not TCP, was dialed.
	_, _ = probe.Probe(ctx, Config{User: "monitor", Password: "secret", Socket: path, Host: "127.0.0.1", Port: 1})
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("authenticated mysql probe did not dial the configured socket")
	}
}
