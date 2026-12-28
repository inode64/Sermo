package conn

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseUDP4SocketTable(t *testing.T) {
	const table = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
 1576: 00000000:0044 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 37159 2 0000000000000000 0
 1577: 0100007F:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 37160 2 0000000000000000 0
`
	sock, ok, err := parseUDP4SocketTable(strings.NewReader(table), "0.0.0.0", 68)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected UDP/68 socket")
	}
	if sock.localAddress != "0.0.0.0" || sock.port != 68 || sock.state != "07" || sock.inode != "37159" {
		t.Fatalf("socket = %+v", sock)
	}

	if _, ok, err := parseUDP4SocketTable(strings.NewReader(table), "127.0.0.1", 68); err != nil || ok {
		t.Fatalf("localhost UDP/68 should be absent, ok=%v err=%v", ok, err)
	}
}

func TestParseDHClientLeases(t *testing.T) {
	const leases = `lease {
  interface "eth0";
  fixed-address 192.0.2.10;
  expire 4 2026/06/10 10:00:00;
}
lease {
  interface "eth0";
  fixed-address 192.0.2.11;
  expire 4 2026/06/12 10:00:00;
}
lease {
  interface "eth1";
  fixed-address 198.51.100.20;
  expire 4 2026/06/13 10:00:00;
}
`
	now := time.Date(2026, 6, 11, 10, 0, 0, 0, time.UTC)
	lease, ok, err := parseDHClientLeases(strings.NewReader(leases), "eth0", now)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected an active eth0 lease")
	}
	if lease.interfaceName != "eth0" || lease.fixedAddress != "192.0.2.11" {
		t.Fatalf("lease = %+v", lease)
	}

	if _, ok, err := parseDHClientLeases(strings.NewReader(leases), "eth2", now); err != nil || ok {
		t.Fatalf("eth2 should have no active lease, ok=%v err=%v", ok, err)
	}
}

// `interface` names a link by name, IP or MAC, and a lease only by name.
func TestReadDHClientLeaseResolvesTheInterface(t *testing.T) {
	if _, err := net.InterfaceByName("lo"); err != nil {
		t.Skip("no loopback interface")
	}
	path := filepath.Join(t.TempDir(), "dhclient.leases")
	const leases = "lease {\n  interface \"lo\";\n  fixed-address 192.0.2.10;\n  expire 4 2026/06/12 10:00:00;\n}\n"
	if err := os.WriteFile(path, []byte(leases), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 11, 10, 0, 0, 0, time.UTC)
	for _, iface := range []string{"lo", "127.0.0.1"} {
		lease, err := readDHClientLease(path, iface, now)
		if err != nil {
			t.Fatalf("interface %q: %v", iface, err)
		}
		if lease.fixedAddress != "192.0.2.10" {
			t.Fatalf("interface %q: lease = %+v", iface, lease)
		}
	}
	if _, err := readDHClientLease(path, "192.0.2.254", now); err == nil {
		t.Fatal("an address on no interface must fail")
	}
}

func TestUDP4SocketTableRejectsMalformedAddressBeforeFiltering(t *testing.T) {
	const row = "0: INVALID:0035 00000000:0000 07 0 0 0 0 0 1234\n"
	if _, found, err := parseUDP4SocketTable(strings.NewReader(row), dhclientDefaultHost, 68); err == nil || found {
		t.Fatalf("malformed address on another port: found=%v err=%v", found, err)
	}
}

// dhclient writes expiries in UTC dates, as epoch seconds with db-time-format
// local, or as never for an infinite lease.
func TestParseDHClientLeaseTimeForms(t *testing.T) {
	want := time.Date(2026, 6, 12, 10, 0, 0, 0, time.UTC)
	for _, line := range []string{
		"expire 5 2026/06/12 10:00:00;",
		"expire epoch 1781258400; # Fri Jun 12 12:00:00 2026",
	} {
		got, never, err := parseDHClientLeaseTime(line)
		if err != nil || never || !got.Equal(want) {
			t.Errorf("%q = %v never=%v err=%v, want %v", line, got, never, err, want)
		}
	}
	if _, never, err := parseDHClientLeaseTime("expire never;"); err != nil || !never {
		t.Errorf("expire never: never=%v err=%v", never, err)
	}
	for _, line := range []string{"expire;", "expire epoch soon;", "expire 5 2026/13/12 10:00:00;", "expire sometime;"} {
		if _, _, err := parseDHClientLeaseTime(line); err == nil {
			t.Errorf("%q must be rejected", line)
		}
	}
}

func TestParseDHClientLeasesNeverAndUnreadableBlocks(t *testing.T) {
	now := time.Date(2026, 6, 11, 10, 0, 0, 0, time.UTC)
	const leases = `lease {
  interface "eth0";
  fixed-address 192.0.2.10;
  expire 4 2026/06/12 10:00:00;
}
lease {
  interface "eth0";
  fixed-address 192.0.2.11;
  expire never;
}
lease {
  interface "eth0";
  fixed-address 192.0.2.12;
  expire garbled;
}
lease {
  interface "eth1";
  fixed-address 198.51.100.20;
  expire epoch 1781258400; # Fri Jun 12 12:00:00 2026
}
`
	lease, ok, err := parseDHClientLeases(strings.NewReader(leases), "eth0", now)
	if err != nil || !ok || !lease.never || lease.fixedAddress != "192.0.2.11" {
		t.Fatalf("eth0: lease=%+v ok=%v err=%v, want the infinite lease", lease, ok, err)
	}
	lease, ok, err = parseDHClientLeases(strings.NewReader(leases), "eth1", now)
	if err != nil || !ok || lease.fixedAddress != "198.51.100.20" {
		t.Fatalf("eth1: lease=%+v ok=%v err=%v", lease, ok, err)
	}

	// With no active lease, an unreadable block for the interface is the reason.
	const onlyBad = "lease {\n  interface \"eth0\";\n  expire garbled;\n}\nlease {\n  interface \"eth1\";\n  expire 4 2026/06/10 10:00:00;\n}\n"
	if _, ok, err := parseDHClientLeases(strings.NewReader(onlyBad), "eth0", now); ok || err == nil || !strings.Contains(err.Error(), "malformed lease expiry") {
		t.Fatalf("unreadable only lease: ok=%v err=%v", ok, err)
	}
	if _, ok, err := parseDHClientLeases(strings.NewReader(onlyBad), "eth1", now); ok || err != nil {
		t.Fatalf("another interface's unreadable block must not be the reason: ok=%v err=%v", ok, err)
	}
}
