package conn

import (
	"bufio"
	"context"
	"net"
	"slices"
	"strings"
	"testing"
)

func TestGuacInstruction(t *testing.T) {
	if got := guacInstruction("select", "vnc"); got != "6.select,3.vnc;" {
		t.Fatalf("got %q, want 6.select,3.vnc;", got)
	}
	if got := guacInstruction("args"); got != "4.args;" {
		t.Fatalf("got %q, want 4.args;", got)
	}
}

func TestReadGuacInstruction(t *testing.T) {
	if op, err := readGuacInstruction(strings.NewReader("4.args,8.hostname,4.port;")); err != nil || op[0] != "args" {
		t.Fatalf("got %q/%v, want args/nil", op, err)
	}
	if op, err := readGuacInstruction(strings.NewReader("5.error,20.Protocol \"x\" missing,3.515;")); err != nil || op[0] != "error" {
		t.Fatalf("got %q/%v, want error/nil", op, err)
	}
	if _, err := readGuacInstruction(strings.NewReader("garbage")); err == nil {
		t.Fatal("a non-Guacamole reply must error")
	}
	if _, err := readGuacInstruction(strings.NewReader("9.args;")); err == nil {
		t.Fatal("a length longer than the data must error")
	}
	// An oversized wire length must be refused before allocating its payload.
	if _, err := readGuacInstruction(strings.NewReader("9223372036854775807.args;")); err == nil {
		t.Fatal("an overflowing length must error")
	}
}

func TestGuacInstructionFraming(t *testing.T) {
	want := []string{"args", "hôte;name", "", "a,b"}
	encoded := guacInstruction(want...)
	if !strings.Contains(encoded, "9.hôte;name") {
		t.Fatalf("length is not a character count: %q", encoded)
	}
	got, err := readGuacInstruction(strings.NewReader(encoded))
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("read instruction = %q, %v; want %q", got, err, want)
	}
	for _, invalid := range []string{"-1.x;", "+4.args;", ".args;", "4.args,", "4.args,1.\xff;", strings.Repeat("1", maxGuacdReplyBytes)} {
		if _, err := readGuacInstruction(strings.NewReader(invalid)); err == nil {
			t.Errorf("invalid framing accepted (length %d)", len(invalid))
		}
	}
}

func TestGuacdBusyReply(t *testing.T) {
	port := serveOnce(t, func(c net.Conn) {
		_, _ = bufio.NewReader(c).ReadString(';')
		_, _ = c.Write([]byte(guacInstruction("error", "Occupé; réessayer", "513")))
	})
	res, err := (guacdProtocol{}).Probe(context.Background(), Config{Host: "127.0.0.1", Port: port})
	if err != nil || !res.Busy || res.Extra[ExtraKeyErrorCode] != "513" || !strings.Contains(res.Failure, "Occupé; réessayer") {
		t.Fatalf("busy reply = %+v, %v", res, err)
	}
}

func TestGuacdProbeAgainstFakeServer(t *testing.T) {
	var gotSelect string
	disconnected := make(chan string, 1)
	port := serveOnce(t, func(c net.Conn) {
		r := bufio.NewReader(c)
		line, _ := r.ReadString(';')
		gotSelect = line
		_, _ = c.Write([]byte("4.args,8.hostname,4.port;"))
		line, _ = r.ReadString(';')
		disconnected <- line
	})
	res, err := guacdProtocol{}.Probe(context.Background(), Config{Host: "127.0.0.1", Port: port})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if res.Extra["opcode"] != "args" {
		t.Fatalf("opcode = %q, want args", res.Extra["opcode"])
	}
	if !strings.HasPrefix(gotSelect, "6.select,3.vnc;") {
		t.Fatalf("server received %q, want a select vnc instruction", gotSelect)
	}
	if got := <-disconnected; got != "10.disconnect;" {
		t.Fatalf("probe did not close the handshake: %q", got)
	}
}

func TestGuacdProbeCustomProtocol(t *testing.T) {
	port := serveOnce(t, func(c net.Conn) {
		_, _ = bufio.NewReader(c).ReadString(';')
		_, _ = c.Write([]byte("4.args,8.hostname;"))
	})
	// query selects the protocol (e.g. rdp instead of the default vnc).
	res, err := guacdProtocol{}.Probe(context.Background(), Config{Host: "127.0.0.1", Port: port, Query: "rdp"})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if res.Extra["select"] != "rdp" {
		t.Fatalf("select = %q, want rdp", res.Extra["select"])
	}
}

func TestGuacdProbeBoundsEndlessReply(t *testing.T) {
	port := serveEndless(t, "4.args,")
	assertProbeEndsBeforeDeadline(t, guacdProtocol{}, port)
}

func TestGuacdProbeRejectsUnusableReplies(t *testing.T) {
	for _, reply := range []string{
		"4.args",
		"4.args,8.host;",
		"4.argsx;",
		"0.;",
		"5.ready,2.id;",
		guacInstruction("error", "Protocol missing", "256"),
	} {
		t.Run(reply, func(t *testing.T) {
			port := serveOnce(t, func(c net.Conn) {
				_, _ = bufio.NewReader(c).ReadString(';')
				_, _ = c.Write([]byte(reply))
			})
			res, err := (guacdProtocol{}).Probe(context.Background(), Config{Host: "127.0.0.1", Port: port})
			if err == nil && res.Failure == "" {
				t.Fatalf("unusable reply reported healthy: %+v", res)
			}
		})
	}
}
