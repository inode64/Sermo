package conn

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
)

func TestBuildMQTTConnect(t *testing.T) {
	pkt, err := buildMQTTConnect("sermo-check", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if pkt[0] != 0x10 {
		t.Fatalf("control packet = 0x%02x, want 0x10 (CONNECT)", pkt[0])
	}
	if !bytes.Contains(pkt, []byte("MQTT")) {
		t.Fatal("CONNECT must carry the MQTT protocol name")
	}
	if !bytes.Contains(pkt, []byte("sermo-check")) {
		t.Fatal("CONNECT must carry the client id")
	}

	// With credentials, the username/password flags are set.
	auth, err := buildMQTTConnect("c", "user", "pass")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(auth, []byte("user")) || !bytes.Contains(auth, []byte("pass")) {
		t.Fatal("authenticated CONNECT must carry user and pass")
	}
}

func TestParseMQTTConnack(t *testing.T) {
	if code, sp, err := parseMQTTConnack([]byte{0x20, 0x02, 0x01, 0x00}); err != nil || code != 0 || !sp {
		t.Fatalf("got code=%d sp=%v err=%v, want 0/true/nil", code, sp, err)
	}
	if code, _, err := parseMQTTConnack([]byte{0x20, 0x02, 0x00, 0x05}); err != nil || code != 5 {
		t.Fatalf("got code=%d err=%v, want 5/nil", code, err)
	}
	if _, _, err := parseMQTTConnack([]byte{0x30, 0x02, 0x00, 0x00}); err == nil {
		t.Fatal("a non-CONNACK packet must error")
	}
	if _, _, err := parseMQTTConnack([]byte{0x20, 0x02}); err == nil {
		t.Fatal("a short CONNACK must error")
	}
}

// serveMQTT accepts one connection, drains the CONNECT and replies with a
// CONNACK carrying returnCode.
func serveMQTT(t *testing.T, returnCode byte) int {
	t.Helper()
	return serveOnce(t, func(c net.Conn) {
		buf := make([]byte, 256)
		_, _ = io.ReadAtLeast(c, buf, 1)
		_, _ = c.Write([]byte{0x20, 0x02, 0x00, returnCode})
	})
}

func TestMQTTProbeAccepted(t *testing.T) {
	assertProbeExtra(t, mqttProtocol{}, serveMQTT(t, 0), "connack", "accepted")
}

func TestMQTTProbeRefused(t *testing.T) {
	if _, err := (mqttProtocol{}).Probe(context.Background(), Config{Host: "127.0.0.1", Port: serveMQTT(t, 5)}); err == nil {
		t.Fatal("a non-zero CONNACK return code must fail the probe")
	}
}

func TestBuildMQTTConnectRejectsPasswordWithoutUser(t *testing.T) {
	if _, err := buildMQTTConnect("c", "", "secret"); err == nil {
		t.Fatal("a password without a user must be rejected before it reaches the broker")
	}
}

func TestValidateMQTTCredentials(t *testing.T) {
	for _, tc := range []struct{ user, password string }{{"", ""}, {"u", ""}, {"u", "p"}} {
		if err := ValidateMQTTCredentials(tc.user, tc.password); err != nil {
			t.Errorf("user %q password %q: %v", tc.user, tc.password, err)
		}
	}
	if err := ValidateMQTTCredentials("", "p"); err == nil {
		t.Fatal("a password without a user must be rejected")
	}
}
