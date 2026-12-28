package notify

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A failure that may pass (a 4xx reply, a refused or dropped connection, a
// failed lookup) is Temporary so the event notifier retries it; a 5xx reply is
// definitive, also when the server hangs up right after it.
func TestSMTPSendMarksTransientFailuresTemporary(t *testing.T) {
	tests := []struct {
		name      string
		greeting  string
		rcptReply string
		hangUp    bool
		temporary bool
	}{
		{name: "greeting 421", greeting: "421 4.3.2 service not available", temporary: true},
		{name: "rcpt 450", rcptReply: "450 4.2.1 mailbox busy", temporary: true},
		{name: "rcpt 550", rcptReply: "550 5.1.1 no such user", temporary: false},
		{name: "rcpt 554 then hang up", rcptReply: "554 5.7.1 rejected", hangUp: true, temporary: false},
		{name: "dropped before greeting", hangUp: true, temporary: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer ln.Close()
			go serveScriptedSMTP(ln, test.greeting, test.rcptReply, test.hangUp)

			err = sendTestEmail(t, ln.Addr().String())
			if err == nil {
				t.Fatal("smtpSend succeeded; want the scripted failure")
			}
			if IsTemporary(err) != test.temporary {
				t.Fatalf("IsTemporary(%v) = %v, want %v", err, IsTemporary(err), test.temporary)
			}
		})
	}
}

func TestSMTPSendMarksConnectionRefusedTemporary(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	if err := sendTestEmail(t, addr); !IsTemporary(err) {
		t.Fatalf("smtpSend to a closed port = %v, want a Temporary error", err)
	}
}

func TestSMTPFailureMarksLookupFailureTemporary(t *testing.T) {
	err := fmt.Errorf("send email via mail.invalid:587: dial failed: %w",
		&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "mail.invalid", IsNotFound: true}})
	if !IsTemporary(smtpFailure(err)) {
		t.Fatalf("smtpFailure(%v) is not Temporary", err)
	}
	if plain := errors.New("from address: mail: no address"); IsTemporary(smtpFailure(plain)) {
		t.Fatalf("smtpFailure(%v) is Temporary; want definitive", plain)
	}
}

func sendTestEmail(t *testing.T, addr string, to ...string) error {
	t.Helper()
	if len(to) == 0 {
		to = []string{"to@example.com"}
	}
	host, port, _ := net.SplitHostPort(addr)
	dsn := emailDSN{host: host, port: smtpPort(t, port)}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return smtpSend(ctx, dsn, "from@example.com", to, Message{Subject: "s", Body: "b"})
}

// serveScriptedSMTP answers one client: greeting replaces the 220 banner,
// rcptReply answers RCPT TO, and hangUp closes the connection after the first
// scripted reply (or before any reply when neither is set).
func serveScriptedSMTP(ln net.Listener, greeting, rcptReply string, hangUp bool) {
	c, err := ln.Accept()
	if err != nil {
		return
	}
	defer c.Close()
	write := func(text string) { _, _ = fmt.Fprint(c, text+"\r\n") }
	if greeting == "" && rcptReply == "" && hangUp {
		return
	}
	if greeting != "" {
		write(greeting)
		if hangUp {
			return
		}
	} else {
		write("220 local test smtp")
	}
	br := bufio.NewReader(c)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		upper := strings.ToUpper(strings.TrimRight(line, "\r\n"))
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			write("250 localhost")
		case strings.HasPrefix(upper, "RCPT") && rcptReply != "":
			write(rcptReply)
			if hangUp {
				return
			}
		case strings.HasPrefix(upper, "QUIT"):
			write("221 bye")
			return
		default:
			write("250 ok")
		}
	}
}

// An address the server refuses must not silence the others: each one that is
// accepted gets the message, and the error names the ones that did not.
func TestSMTPSendRefusedRecipientDoesNotSilenceTheOthers(t *testing.T) {
	to := []string{"ops@example.com", "gone@example.com", "oncall@example.com"}
	for _, tc := range []struct {
		name          string
		refuse        map[string]string
		wantDelivered []string
		wantPartial   bool
		wantTemporary bool
	}{
		{"one closed mailbox", map[string]string{"gone@example.com": "550 5.1.1 no such user"}, []string{"ops@example.com", "oncall@example.com"}, true, false},
		{"one busy mailbox", map[string]string{"gone@example.com": "450 4.2.1 mailbox busy"}, []string{"ops@example.com", "oncall@example.com"}, true, false},
		{"all refused", map[string]string{to[0]: "550 no", to[1]: "550 no", to[2]: "550 no"}, nil, false, false},
		{"all refused, one busy", map[string]string{to[0]: "550 no", to[1]: "450 later", to[2]: "550 no"}, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			delivered := make(chan []string, 1)
			go func() { delivered <- serveSelectiveSMTP(ln, tc.refuse) }()

			err = sendTestEmail(t, ln.Addr().String(), to...)
			if err == nil || errors.Is(err, ErrPartialDelivery) != tc.wantPartial || IsTemporary(err) != tc.wantTemporary {
				t.Errorf("send = %v, want partial=%t temporary=%t", err, tc.wantPartial, tc.wantTemporary)
			}
			if got := <-delivered; !slices.Equal(got, tc.wantDelivered) {
				t.Errorf("delivered to %q, want %q", got, tc.wantDelivered)
			}
			if tc.wantPartial && !strings.Contains(err.Error(), "not gone@example.com") {
				t.Errorf("error %q does not name the address that got nothing", err)
			}
		})
	}
}

// serveSelectiveSMTP answers one client, refusing the recipients in refuse with
// their reply, and returns the recipients whose message it accepted.
func serveSelectiveSMTP(ln net.Listener, refuse map[string]string) []string {
	c, err := ln.Accept()
	if err != nil {
		return nil
	}
	defer c.Close()
	write := func(text string) { _, _ = fmt.Fprint(c, text+"\r\n") }
	write("220 local test smtp")
	var accepted, delivered []string
	inData := false
	for lines := bufio.NewScanner(c); lines.Scan(); {
		line := lines.Text()
		_, address, _ := strings.Cut(strings.Trim(line, ">"), "<")
		switch verb, _, _ := strings.Cut(line, " "); {
		case inData && line != ".":
		case inData:
			inData, delivered = false, append(delivered, accepted...)
			write("250 queued")
		case verb == "RCPT" && refuse[address] != "":
			write(refuse[address])
		case verb == "RCPT":
			accepted = append(accepted, address)
			write("250 ok")
		case verb == "RSET":
			accepted = nil
			write("250 ok")
		case verb == "DATA":
			inData = true
			write("354 go ahead")
		case verb == "QUIT":
			write("221 bye")
			return delivered
		default:
			write("250 ok")
		}
	}
	return delivered
}

// serveAcceptingSMTP accepts every message with 250 after DATA and then
// misbehaves on the command named by breakOn ("" drops the connection right
// after the 250). accepted counts the messages the server took.
func serveAcceptingSMTP(ln net.Listener, breakOn, reply string, accepted *atomic.Int32) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			br := bufio.NewReader(c)
			write := func(text string) { _, _ = fmt.Fprint(c, text+"\r\n") }
			write("220 local test smtp")
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				upper := strings.ToUpper(strings.TrimRight(line, "\r\n"))
				switch {
				case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
					write("250 localhost")
				case strings.HasPrefix(upper, "DATA"):
					write("354 go ahead")
					for {
						data, err := br.ReadString('\n')
						if err != nil {
							return
						}
						if strings.TrimRight(data, "\r\n") == "." {
							break
						}
					}
					accepted.Add(1)
					write("250 2.0.0 queued")
					if breakOn == "" {
						return
					}
				case breakOn != "" && strings.HasPrefix(upper, breakOn):
					write(reply)
					return
				case strings.HasPrefix(upper, "QUIT"):
					write("221 bye")
					return
				default:
					write("250 ok")
				}
			}
		}()
	}
}

func TestSMTPSendAcceptedMessageIsNotAFailure(t *testing.T) {
	for _, tc := range []struct{ name, breakOn, reply string }{
		{"connection dropped after 250", "", ""},
		{"RSET answered 451", "RSET", "451 4.3.0 try later"},
		{"QUIT answered 421", "QUIT", "421 4.4.2 closing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			var accepted atomic.Int32
			go serveAcceptingSMTP(ln, tc.breakOn, tc.reply, &accepted)
			d := emailDSN{host: "127.0.0.1", port: ln.Addr().(*net.TCPAddr).Port}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = smtpSendWithTLSConfig(ctx, d, "a@example.com", []string{"b@example.com"},
				Message{Subject: "s", Body: "b"}, &tls.Config{ServerName: "127.0.0.1"})
			if err != nil {
				t.Errorf("accepted message reported as failed: %v", err)
			}
			if accepted.Load() != 1 {
				t.Errorf("server accepted %d copies, want 1", accepted.Load())
			}
		})
	}
}
