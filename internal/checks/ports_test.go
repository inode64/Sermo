package checks

import (
	"context"
	"errors"
	"net"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestParsePortSpec(t *testing.T) {
	got, err := ParsePortSpec("443,80,1024-1026,80")
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{80, 443, 1024, 1025, 1026}; !reflect.DeepEqual(got, want) {
		t.Fatalf("parsePortSpec = %v, want %v (sorted, de-duplicated)", got, want)
	}
	// 1 and 65535 are the inclusive bounds of a valid port.
	if got, err := ParsePortSpec("1,65535"); err != nil || !reflect.DeepEqual(got, []int{1, 65535}) {
		t.Fatalf("parsePortSpec(boundaries) = %v, %v; want [1 65535], nil", got, err)
	}
	for _, bad := range []string{"", "0", "70000", "100-50", "abc", "10-"} {
		if _, err := ParsePortSpec(bad); err == nil {
			t.Errorf("parsePortSpec(%q) should error", bad)
		}
	}
}

// listenTCP opens a listener and returns its port; caller closes it.
func listenTCP(t *testing.T) (int, net.Listener) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	return atoi(t, portStr), ln
}

func portsCheckFor(ports []int, expect, match string) *portsCheck {
	return &portsCheck{
		name: "p", timeout: time.Second,
		host:           "127.0.0.1",
		ports:          ports,
		expect:         expect,
		match:          match,
		connectTimeout: 300 * time.Millisecond,
	}
}

func TestPortsMatchAllAnyNone(t *testing.T) {
	openPort, ln := listenTCP(t)
	defer ln.Close()
	closedPort, ln2 := listenTCP(t)
	ln2.Close() // now closed
	ports := []int{openPort, closedPort}

	// all open -> fails (one is closed)
	if portsCheckFor(ports, "open", "all").Run(context.Background()).OK {
		t.Error("match=all expect=open should fail when one port is closed")
	}
	// any open -> passes
	if !portsCheckFor(ports, "open", "any").Run(context.Background()).OK {
		t.Error("match=any expect=open should pass with one open port")
	}
	// none open -> fails (one is open)
	if portsCheckFor(ports, "open", "none").Run(context.Background()).OK {
		t.Error("match=none expect=open should fail when a port is open")
	}
	// all closed -> fails (one is open)
	if portsCheckFor(ports, "closed", "all").Run(context.Background()).OK {
		t.Error("match=all expect=closed should fail when a port is open")
	}
	// only the open port, expect all open -> passes
	if !portsCheckFor([]int{openPort}, "open", "all").Run(context.Background()).OK {
		t.Error("a single open port with all/open should pass")
	}
}

func TestPortsOnChange(t *testing.T) {
	port, ln := listenTCP(t)
	c := &portsCheck{
		name: "p", timeout: time.Second,
		host:           "127.0.0.1",
		ports:          []int{port},
		expect:         "any", // ignore state expectation; only change matters
		match:          "all",
		onChange:       true,
		connectTimeout: 300 * time.Millisecond,
	}
	// first run primes (open), no change -> OK
	if !c.Run(context.Background()).OK {
		t.Fatal("first run should prime without firing")
	}
	// close the port -> open->closed transition -> not OK
	ln.Close()
	res := c.Run(context.Background())
	if res.OK {
		t.Fatal("a port state change must make the check fail")
	}
	// stable closed -> OK again
	if !c.Run(context.Background()).OK {
		t.Fatalf("a stable state must not keep firing: %s", c.Run(context.Background()).Message)
	}
}

func TestPortsCheckRespectsTimeout(t *testing.T) {
	ports := make([]int, 200)
	for i := range ports {
		ports[i] = 10000 + i
	}
	c := &portsCheck{
		name: "p", timeout: 50 * time.Millisecond,
		host:           "192.0.2.1",
		ports:          ports,
		expect:         "closed",
		match:          "all",
		connectTimeout: 30 * time.Second,
		// Block every dial until the check's context is cancelled, so the
		// global timeout reliably fires mid-scan regardless of how the host's
		// network treats unreachable addresses (hang vs. instant ENETUNREACH).
		dialFunc: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	start := time.Now()
	res := c.Run(context.Background())
	elapsed := time.Since(start)
	if res.OK {
		t.Fatal("a timed-out ports scan must fail")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("check should honor the global timeout, took %v", elapsed)
	}
	if !strings.Contains(res.Message, "timeout after 50ms") {
		t.Fatalf("timeout message = %q", res.Message)
	}
}

func TestBuildPortsCheck(t *testing.T) {
	built, warns := Build(map[string]any{
		"scan": map[string]any{"type": "ports", "host": "127.0.0.1", "ports": "80,443,1024-1026", "match": "any"},
	}, Deps{})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("ports check should build: warns=%v built=%d", warns, len(built))
	}
	if _, warns := Build(map[string]any{"bad": map[string]any{"type": "ports", "ports": "nope"}}, Deps{}); len(warns) == 0 {
		t.Fatal("an invalid ports spec should warn")
	}
	if _, warns := Build(map[string]any{"bad": map[string]any{"type": "ports", "ports": "80", "expect": "weird"}}, Deps{}); len(warns) == 0 {
		t.Fatal("an invalid expect should warn")
	}
	if _, warns := Build(map[string]any{"bad": map[string]any{"type": "ports", "ports": "80", "connect_timeout": "fast"}}, Deps{}); len(warns) == 0 {
		t.Fatal("an invalid connect_timeout should warn")
	}
}

// interface_match: any exists for failover, and the link that fails that way
// drops the SYN: a silent first interface must leave the next one time to dial.
// The fake clock keeps a loaded host from using up that time.
func TestPortsSilentInterfaceLeavesTimeForTheNext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := portsCheckFor([]int{443}, PortStateOpen, PortMatchAll)
		c.host, c.ifaces, c.connectTimeout = "192.0.2.1", []string{"wan1", "wan2"}, 100*time.Millisecond
		c.dialFunc = func(ctx context.Context, iface, _ string) (net.Conn, error) {
			if iface == "wan1" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			client, server := net.Pipe()
			_ = server.Close()
			return client, nil
		}
		if res := c.Run(t.Context()); !res.OK {
			t.Fatalf("result = %+v, want the port open through wan2", res)
		}
	})
}

// A dial that never reached the target says nothing about the port: read as
// closed it would pass `expect: closed` on a host nobody probed and report every
// port of a watched host as changed on one failed lookup.
func TestPortsVerdictNeedsAnAnswerFromTheTarget(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	tests := []struct {
		name            string
		dialErr         error
		wantUnavailable bool
	}{
		{name: "refused", dialErr: refused},
		{name: "no answer in time", dialErr: context.DeadlineExceeded},
		{name: "rejected by a firewall", dialErr: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}},
		{name: "unresolved name", dialErr: &net.DNSError{Err: "no such host", Name: "host-a.example", IsNotFound: true}, wantUnavailable: true},
		{name: "lookup timeout", dialErr: &net.DNSError{Err: "i/o timeout", Name: "host-a.example", IsTimeout: true}, wantUnavailable: true},
		{name: "no route", dialErr: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}, wantUnavailable: true},
		{name: "no descriptor", dialErr: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("socket", syscall.EMFILE)}, wantUnavailable: true},
		{name: "interface not bound", dialErr: errors.New("bind interface: no such device"), wantUnavailable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := portsCheckFor([]int{22}, PortStateClosed, PortMatchAll)
			c.dialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, tt.dialErr }
			res := c.Run(context.Background())
			if res.Unavailable != tt.wantUnavailable || res.OK == tt.wantUnavailable {
				t.Fatalf("result = %+v, want unavailable=%v", res, tt.wantUnavailable)
			}
		})
	}
}

func TestPortsUnobservedCycleKeepsTheChangeBaseline(t *testing.T) {
	var dialErr error
	c := portsCheckFor([]int{443}, PortExpectAny, PortMatchAll)
	c.onChange = true
	c.dialFunc = func(context.Context, string, string) (net.Conn, error) {
		if dialErr != nil {
			return nil, dialErr
		}
		client, server := net.Pipe()
		_ = server.Close()
		return client, nil
	}
	if res := c.Run(context.Background()); !res.OK {
		t.Fatalf("baseline = %+v", res)
	}
	dialErr = &net.DNSError{Err: "no such host", Name: "host-a.example", IsNotFound: true}
	if res := c.Run(context.Background()); !res.Unavailable {
		t.Fatalf("failed lookup = %+v, want unavailable", res)
	}
	dialErr = nil
	if res := c.Run(context.Background()); !res.OK {
		t.Fatalf("after the failed lookup = %+v, want no change", res)
	}
}

// One interface that could not be tried cannot prove a port closed, and cannot
// hide that another interface reached it.
func TestPortsVerdictAcrossInterfaces(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	unresolved := &net.DNSError{Err: "no such host", Name: "host-a.example", IsNotFound: true}
	tests := []struct {
		name            string
		ifaceAll        bool
		first, second   error
		wantUnavailable bool
		wantOpen        int
	}{
		{name: "refused on both", first: refused, second: refused},
		{name: "refused then unobserved", first: refused, second: unresolved, wantUnavailable: true},
		{name: "unobserved then refused", first: unresolved, second: refused, wantUnavailable: true},
		{name: "unobserved then open", first: unresolved, wantOpen: 1},
		{name: "all open", ifaceAll: true, wantOpen: 1},
		{name: "all refused", ifaceAll: true, first: refused, second: refused},
		{name: "all refused then open", ifaceAll: true, first: refused, wantOpen: 1},
		{name: "all open then refused", ifaceAll: true, second: refused, wantOpen: 1},
		{name: "all refused then unobserved", ifaceAll: true, first: refused, second: unresolved, wantUnavailable: true},
		{name: "all unobserved then refused", ifaceAll: true, first: unresolved, second: refused, wantUnavailable: true},
		{name: "all unobserved then open", ifaceAll: true, first: unresolved, wantUnavailable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := portsCheckFor([]int{443}, PortExpectAny, PortMatchAll)
			c.ifaces, c.ifaceAll = []string{"wan1", "wan2"}, tt.ifaceAll
			c.dialFunc = func(_ context.Context, iface, _ string) (net.Conn, error) {
				err := tt.first
				if iface == "wan2" {
					err = tt.second
				}
				if err != nil {
					return nil, err
				}
				client, server := net.Pipe()
				_ = server.Close()
				return client, nil
			}
			res := c.Run(context.Background())
			if res.Unavailable != tt.wantUnavailable {
				t.Fatalf("result = %+v, want unavailable=%v", res, tt.wantUnavailable)
			}
			if !tt.wantUnavailable && res.Data[PortStateOpen] != tt.wantOpen {
				t.Fatalf("data = %+v, want %d open", res.Data, tt.wantOpen)
			}
		})
	}
}

func TestPortsOpenClosedCounts(t *testing.T) {
	openPort, ln := listenTCP(t)
	defer ln.Close()
	closedPort, ln2 := listenTCP(t)
	ln2.Close() // free the port so it refuses connections

	res := portsCheckFor([]int{openPort, closedPort}, "open", "any").Run(context.Background())
	if res.Data["open"] != 1 || res.Data["closed"] != 1 {
		t.Fatalf("open/closed = %v/%v, want 1/1", res.Data["open"], res.Data["closed"])
	}
}

func TestPortsAllInterfacesRejectsPartialClosure(t *testing.T) {
	for _, silent := range []bool{false, true} {
		t.Run(map[bool]string{false: "refused", true: "silent"}[silent], func(t *testing.T) {
			c := portsCheckFor([]int{443}, PortStateClosed, PortMatchAll)
			c.ifaces, c.ifaceAll, c.onChange = []string{"wan1", "wan2"}, true, true
			secondOpen := false
			calls := 0
			c.dialFunc = func(ctx context.Context, iface, _ string) (net.Conn, error) {
				calls++
				if iface == "wan2" && secondOpen {
					client, server := net.Pipe()
					_ = server.Close()
					return client, nil
				}
				if silent && iface == "wan1" {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return nil, syscall.ECONNREFUSED
			}
			if res := c.Run(t.Context()); !res.OK || calls != 2 {
				t.Fatalf("closed baseline = %+v, dials = %d, want 2", res, calls)
			}
			secondOpen = true
			res := c.Run(t.Context())
			if res.OK || res.Unavailable || res.Data[PortStateOpen] != 1 || res.Data[DataKeyChanged] != "443 closed->open" {
				t.Fatalf("partly open = %+v, want failed closed expectation and opening event", res)
			}
			c.expect, c.onChange = PortStateOpen, false
			if res := c.Run(t.Context()); res.OK || res.Unavailable {
				t.Fatalf("partly open all/open = %+v, want failed expectation", res)
			}
		})
	}
}
