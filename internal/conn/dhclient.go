package conn

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"sermo/internal/hostfs"
	"strconv"
	"strings"
	"time"

	"sermo/internal/procnet"
)

const (
	// dhclientDefaultHost is the wildcard address a DHCP client binds UDP/68
	// to; it must be receivable before the interface has an address.
	dhclientDefaultHost             = "0.0.0.0"
	dhclientAnyInterface            = "any interface"
	dhclientLeaseBlockStart         = "lease {"
	dhclientLeaseBlockEnd           = "}"
	dhclientLeaseExpireField        = "expire"
	dhclientLeaseExpirePrefix       = dhclientLeaseExpireField + " "
	dhclientLeaseFixedAddressPrefix = "fixed-address "
	dhclientLeaseInterfacePrefix    = "interface "
	dhclientLeaseQuoteCutset        = `"`
	dhclientLeaseTerminator         = ";"
	dhclientLeaseTimeLayout         = "2006/01/02 15:04:05"
	dhclientLeaseComment            = "#"
	dhclientLeaseNever              = "never"
	dhclientLeaseEpoch              = "epoch"
	dhclientLeaseExpireNeverFields  = 2
	dhclientLeaseExpireEpochFields  = 3
	dhclientLeaseExpireDateFields   = 4
	dhclientLeaseExpireFieldIndex   = 0
	dhclientLeaseExpireKindIndex    = 1
	dhclientLeaseExpireEpochIndex   = 2
	dhclientLeaseExpireDateIndex    = 2
	dhclientLeaseExpireTimeIndex    = 3
)

// dhclientProtocol verifies a local DHCP client socket. A DHCP client does not
// expose a request/response service like dhcpd does; it receives offers on UDP
// port 68. The probe therefore checks the kernel UDP socket table directly.
type dhclientProtocol struct{}

func (dhclientProtocol) Name() string       { return ProtocolNameDHClient }
func (dhclientProtocol) DefaultPort() int   { return dhcpClientPort }
func (dhclientProtocol) RequiresUser() bool { return false }

func (dhclientProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, probeErr(ProtocolNameDHClient, stepDHCPLeaseScan, err)
	}
	port := cfg.Port
	if port == 0 {
		port = dhcpClientPort
	}
	sock, err := findUDP4Socket(procnet.PathUDP, cfg.Host, port)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, probeErr(ProtocolNameDHClient, stepDHCPLeaseScan, err)
	}
	extra := map[string]string{
		extraProtocol:        networkUDP,
		ExtraKeyLocalAddress: sock.localAddress,
		ExtraKeyPort:         strconv.Itoa(sock.port),
		ExtraKeyState:        sock.state,
		ExtraKeyInode:        sock.inode,
	}
	if cfg.Query != "" {
		now := time.Now().UTC()
		lease, err := readDHClientLease(cfg.Query, cfg.Interface, now)
		if err != nil {
			return Result{}, err
		}
		extra[extraLeaseFile] = cfg.Query
		if lease.never {
			// An infinite lease has no remaining time to report.
			extra[extraLeaseExpires] = dhclientLeaseNever
		} else {
			extra[extraLeaseExpires] = lease.expires.Format(time.RFC3339)
			extra[extraLeaseSecondsRemaining] = strconv.FormatInt(int64(lease.expires.Sub(now).Seconds()), numericBaseDecimal)
		}
		if lease.interfaceName != "" {
			extra[extraInterface] = lease.interfaceName
		}
		if lease.fixedAddress != "" {
			extra[extraFixedAddress] = lease.fixedAddress
		}
	}
	return Result{Extra: extra}, nil
}

type udpSocket struct {
	localAddress string
	port         int
	state        string
	inode        string
}

func findUDP4Socket(path, host string, port int) (udpSocket, error) {
	f, err := hostfs.Open(path)
	if err != nil {
		return udpSocket{}, fmt.Errorf("dhclient: read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	if sock, ok, err := parseUDP4SocketTable(f, host, port); err != nil {
		return udpSocket{}, err
	} else if ok {
		return sock, nil
	}
	want := "*"
	if host != "" {
		want = host
	}
	return udpSocket{}, fmt.Errorf("dhclient: no UDP socket bound on %s:%d", want, port)
}

func parseUDP4SocketTable(r io.Reader, host string, port int) (udpSocket, bool, error) {
	var socket udpSocket
	found := false
	err := procnet.ScanSocketRows(r, procnet.InodeMinFields, func(fields []string) (bool, error) {
		addr, p, err := procnet.ParseIPv4Socket(fields[procnet.LocalAddressIndex])
		if err != nil {
			return false, fmt.Errorf("decode UDP address: %w", err)
		}
		if p != port || (host != "" && addr != host) {
			return true, nil
		}
		socket = udpSocket{localAddress: addr, port: p, state: fields[procnet.StateIndex], inode: fields[procnet.InodeIndex]}
		found = true
		return false, nil
	})
	if err != nil {
		return udpSocket{}, false, fmt.Errorf("dhclient: read UDP socket table: %w", err)
	}
	return socket, found, nil
}

type dhclientLease struct {
	interfaceName string
	fixedAddress  string
	expires       time.Time
	// never is an infinite lease ("expire never;"), which outlasts any other.
	never bool
	// unreadable is why the block's expiry could not be parsed.
	unreadable error
}

func (l dhclientLease) activeAt(now time.Time) bool { return l.never || l.expires.After(now) }

func (l dhclientLease) outlasts(other dhclientLease) bool {
	return !other.never && (l.never || l.expires.After(other.expires))
}

func readDHClientLease(path, iface string, now time.Time) (dhclientLease, error) {
	// A lease names its link; `interface` may name it by IP or MAC as well.
	if iface != "" {
		name, err := resolveInterfaceName(iface)
		if err != nil {
			return dhclientLease{}, fmt.Errorf("dhclient: %w", err)
		}
		iface = name
	}
	f, err := hostfs.Open(path)
	if err != nil {
		return dhclientLease{}, fmt.Errorf("dhclient: read lease file %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	lease, ok, err := parseDHClientLeases(f, iface, now)
	if err != nil {
		return dhclientLease{}, err
	}
	if !ok {
		target := dhclientAnyInterface
		if iface != "" {
			target = dhclientLeaseInterfacePrefix + iface
		}
		return dhclientLease{}, fmt.Errorf("dhclient: no unexpired lease in %s for %s", path, target)
	}
	return lease, nil
}

// parseDHClientLeases returns the longest-lasting active lease for iface (any
// interface when empty). dhclient appends a block per renewal, so one block
// Sermo cannot read is skipped instead of hiding the valid leases around it; the
// error of such a block for iface is returned only when no active lease was
// found.
func parseDHClientLeases(r io.Reader, iface string, now time.Time) (dhclientLease, bool, error) {
	sc := bufio.NewScanner(r)
	var cur dhclientLease
	inLease := false
	var best dhclientLease
	var found bool
	var unreadable error
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == dhclientLeaseBlockStart:
			inLease = true
			cur = dhclientLease{}
		case inLease && line == dhclientLeaseBlockEnd:
			switch {
			case iface != "" && cur.interfaceName != iface:
			case cur.unreadable != nil:
				unreadable = cur.unreadable
			case cur.activeAt(now) && (!found || cur.outlasts(best)):
				best, found = cur, true
			}
			inLease = false
		case inLease && strings.HasPrefix(line, dhclientLeaseInterfacePrefix):
			cur.interfaceName = strings.Trim(strings.TrimSuffix(strings.TrimPrefix(line, dhclientLeaseInterfacePrefix), dhclientLeaseTerminator), dhclientLeaseQuoteCutset)
		case inLease && strings.HasPrefix(line, dhclientLeaseFixedAddressPrefix):
			cur.fixedAddress = strings.TrimSuffix(strings.TrimPrefix(line, dhclientLeaseFixedAddressPrefix), dhclientLeaseTerminator)
		case inLease && strings.HasPrefix(line, dhclientLeaseExpirePrefix):
			expires, never, err := parseDHClientLeaseTime(line)
			if err != nil {
				cur.unreadable = err
				continue
			}
			cur.expires, cur.never = expires, never
		}
	}
	if err := sc.Err(); err != nil {
		return dhclientLease{}, false, fmt.Errorf("dhclient: read lease file: %w", err)
	}
	if !found && unreadable != nil {
		return dhclientLease{}, false, unreadable
	}
	return best, found, nil
}

// parseDHClientLeaseTime reads the three forms ISC dhclient writes: "expire
// <weekday> <yyyy/mm/dd> <hh:mm:ss>;" in UTC, "expire epoch <seconds>; # <local
// time>" with db-time-format local, and "expire never;" for an infinite lease.
func parseDHClientLeaseTime(line string) (expires time.Time, never bool, err error) {
	value, _, _ := strings.Cut(line, dhclientLeaseComment)
	fields := strings.Fields(strings.TrimSuffix(strings.TrimSpace(value), dhclientLeaseTerminator))
	if len(fields) < dhclientLeaseExpireNeverFields || fields[dhclientLeaseExpireFieldIndex] != dhclientLeaseExpireField {
		return time.Time{}, false, fmt.Errorf("dhclient: malformed lease expiry %q", line)
	}
	switch {
	case len(fields) == dhclientLeaseExpireNeverFields && fields[dhclientLeaseExpireKindIndex] == dhclientLeaseNever:
		return time.Time{}, true, nil
	case len(fields) == dhclientLeaseExpireEpochFields && fields[dhclientLeaseExpireKindIndex] == dhclientLeaseEpoch:
		seconds, err := strconv.ParseInt(fields[dhclientLeaseExpireEpochIndex], numericBaseDecimal, 64)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("dhclient: malformed lease expiry %q: %w", line, err)
		}
		return time.Unix(seconds, 0).UTC(), false, nil
	case len(fields) == dhclientLeaseExpireDateFields:
		t, err := time.ParseInLocation(dhclientLeaseTimeLayout, fields[dhclientLeaseExpireDateIndex]+" "+fields[dhclientLeaseExpireTimeIndex], time.UTC)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("dhclient: malformed lease expiry %q: %w", line, err)
		}
		return t, false, nil
	default:
		return time.Time{}, false, fmt.Errorf("dhclient: malformed lease expiry %q", line)
	}
}
