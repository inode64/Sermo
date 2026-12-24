package conn

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"testing/iotest"
)

func TestBuildRDPNegRequest(t *testing.T) {
	b := buildRDPNegRequest()
	if len(b) != 19 {
		t.Fatalf("len = %d, want 19", len(b))
	}
	if b[0] != 0x03 { // TPKT version
		t.Fatalf("tpkt version = 0x%02x", b[0])
	}
	if int(binary.BigEndian.Uint16(b[2:4])) != 19 {
		t.Fatalf("tpkt length = %d, want 19", binary.BigEndian.Uint16(b[2:4]))
	}
	if b[5] != 0xE0 { // X.224 CR
		t.Fatalf("x224 code = 0x%02x, want 0xE0", b[5])
	}
	if b[11] != 0x01 { // RDP_NEG_REQ type
		t.Fatalf("neg type = 0x%02x, want 0x01", b[11])
	}
	if binary.LittleEndian.Uint32(b[15:19]) != rdpRequestedProtocols {
		t.Fatalf("requested protocols = %#x", binary.LittleEndian.Uint32(b[15:19]))
	}
}

// rdpConfirm builds a TPKT + X.224 Connection Confirm with an RDP negotiation
// response of negType selecting protocol.
func rdpConfirm(negType byte, protocol uint32) []byte {
	b := make([]byte, 19)
	b[0] = 0x03 // TPKT version
	binary.BigEndian.PutUint16(b[2:4], 19)
	b[4] = 14   // X.224 LI
	b[5] = 0xD0 // CC
	b[11] = negType
	binary.LittleEndian.PutUint16(b[13:], 8)
	binary.LittleEndian.PutUint32(b[15:19], protocol)
	return b
}

func TestReadRDPConfirm(t *testing.T) {
	if s, err := readRDPConfirm(bytes.NewReader(rdpConfirm(0x02, 2))); err != nil || s != "hybrid" {
		t.Fatalf("got %q/%v, want hybrid/nil", s, err)
	}
	// A reply split across segments reads the same as a whole one.
	if s, err := readRDPConfirm(iotest.OneByteReader(bytes.NewReader(rdpConfirm(0x02, 1)))); err != nil || s != "tls" {
		t.Fatalf("got %q/%v, want tls/nil", s, err)
	}
	if s, err := readRDPConfirm(bytes.NewReader(rdpConfirm(0x03, 0))); err != nil || s != "negotiation-failure" {
		t.Fatalf("got %q/%v, want negotiation-failure/nil", s, err)
	}
	// A short Connection Confirm with no negotiation block is still RDP.
	cc := []byte{0x03, 0x00, 0x00, 0x0b, 0x06, 0xd0, 0, 0, 0, 0, 0}
	if s, err := readRDPConfirm(bytes.NewReader(cc)); err != nil || s != "rdp" {
		t.Fatalf("got %q/%v, want rdp/nil", s, err)
	}
	// Not a TPKT / not a Connection Confirm must error.
	if _, err := readRDPConfirm(bytes.NewReader([]byte{0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})); err == nil {
		t.Fatal("a non-TPKT response must error")
	}
	if _, err := readRDPConfirm(bytes.NewReader([]byte{0x03, 0, 0, 0x0b, 0x06, 0xe0, 0, 0, 0, 0, 0})); err == nil {
		t.Fatal("a non-CC (CR) response must error")
	}
	// The declared length is honoured only within what a confirm can hold.
	for name, b := range map[string][]byte{
		"too short": {0x03, 0, 0, 0x04},
		"too long":  {0x03, 0, 0xff, 0xff},
		"cut short": rdpConfirm(0x02, 2)[:12],
	} {
		if s, err := readRDPConfirm(bytes.NewReader(b)); err == nil {
			t.Errorf("%s: got %q, want an error", name, s)
		}
	}
}

func TestRDPProbeAgainstFakeServer(t *testing.T) {
	port := serveOnce(t, func(c net.Conn) {
		buf := make([]byte, 64)
		if _, err := c.Read(buf); err != nil {
			return
		}
		_, _ = c.Write(rdpConfirm(0x02, 2)) // CredSSP/NLA selected
	})
	assertProbeExtra(t, rdpProtocol{}, port, "security", "hybrid")
}
