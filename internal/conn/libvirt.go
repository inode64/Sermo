package conn

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/digitalocean/go-libvirt"

	"sermo/internal/netutil"
	"sermo/internal/units"
)

// DefaultLibvirtSocket is libvirt's local daemon socket.
const DefaultLibvirtSocket = "/run/libvirt/libvirt-sock"

// DefaultLibvirtTimeout is the fallback timeout for libvirt connections.
const DefaultLibvirtTimeout = 10 * time.Second

const (
	libvirtTransportSocket        = "socket"
	libvirtVersionMajorMultiplier = 1_000_000
	libvirtVersionMinorMultiplier = 1_000
)

// libvirtProtocol probes a libvirt daemon (libvirtd) natively over its RPC
// protocol using the pure-Go github.com/digitalocean/go-libvirt client. It opens
// a connection (CONNECT_OPEN) to a driver URI and reads the daemon's libvirt
// version; both succeeding proves libvirtd is up and answering RPC. It then reads
// (best-effort, since the connection already proved liveness) the domain counts —
// `domains.active` (running VMs), `domains.inactive`, `domains` (total) — and node
// capacity (`node.cpus`, `node.memory_mb`), so an operator can alert on them with
// `expect`. With a `domain` selected it also reports that VM's `domain.state`
// (running/paused/shutoff/…), `domain.paused_reason` and `domain.running`, and
// tracks its state with `on_change`. No write operation is performed.
//
// Transport is selected by the config: a `socket` path (or the default when
// neither socket nor host is set) uses the local Unix socket; a `host` selects
// plain TCP (port 16509). TLS/SASL is out of scope. The connect URI defaults to
// qemu:///system and is overridable via `query` (e.g. lxc:/// or xen://). Local
// socket access is governed by the socket's permissions/polkit, so no
// user/password is required here.
type libvirtProtocol struct{}

func (libvirtProtocol) Name() string       { return ProtocolNameLibvirt }
func (libvirtProtocol) DefaultPort() int   { return defaultPortLibvirt }
func (libvirtProtocol) RequiresUser() bool { return false }

func (libvirtProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	target := newProbeTarget(cfg)
	mode, addr, uri := libvirtTransportWithTarget(target)
	// Every probe context ends, even one without a deadline, so the dialed
	// connection is always closed by LibvirtDialer.
	ctx, cancel := context.WithTimeout(ctx, netutil.TimeoutFromContext(ctx, DefaultLibvirtTimeout))
	defer cancel()

	l := libvirt.NewWithDialer(LibvirtDialer{ctx: ctx, dial: func(ctx context.Context) (net.Conn, error) {
		if mode == libvirtTransportSocket {
			return dialUnix(ctx, addr)
		}
		return target.dialer().DialContext(ctx, networkTCP, addr)
	}})

	// go-libvirt's connect/RPC calls are not context-aware; probeWithDeadline
	// returns on time and LibvirtDialer releases the abandoned call.
	return probeWithDeadline(ctx, func(context.Context) (Result, error) {
		return libvirtProbe(l, uri, mode, cfg.Params)
	})
}

// LibvirtDialer closes the connection it dialed once ctx ends. go-libvirt
// waits for RPC replies without a timeout, so a daemon that accepts but never
// answers would otherwise pin the caller's goroutine, go-libvirt's reader and
// the socket forever, one set per call. A read deadline is not enough: the
// reader treats the timeout as temporary and spins; closing ends the reader
// and fails the pending call with ErrInterrupted. Closing after a normal
// Disconnect is a no-op. The probe and internal/virt's control sessions both
// dial through it.
type LibvirtDialer struct {
	ctx  context.Context //nolint:containedctx // go-libvirt's Dial() takes no context; the caller's context must reach it.
	dial func(context.Context) (net.Conn, error)
}

// NewLibvirtDialer returns a LibvirtDialer that opens its connection with dial
// and closes it once ctx ends.
func NewLibvirtDialer(ctx context.Context, dial func(context.Context) (net.Conn, error)) LibvirtDialer {
	return LibvirtDialer{ctx: ctx, dial: dial}
}

// Dial implements go-libvirt's socket.Dialer.
func (d LibvirtDialer) Dial() (net.Conn, error) {
	c, err := d.dial(d.ctx)
	if err != nil {
		return nil, probeErr(ProtocolNameLibvirt, stepDial, err)
	}
	context.AfterFunc(d.ctx, func() { _ = c.Close() })
	return c, nil
}

// libvirtProbe opens the connection, reads the version (and hostname), domain
// counts, node capacity and an optional single domain's state, then closes.
func libvirtProbe(l *libvirt.Libvirt, uri, mode string, params map[string]string) (Result, error) {
	if err := l.ConnectToURI(libvirt.ConnectURI(uri)); err != nil {
		return Result{}, probeErr(ProtocolNameLibvirt, stepConnect, err)
	}
	defer func() { _ = l.Disconnect() }()

	ver, err := l.ConnectGetLibVersion()
	if err != nil {
		return Result{}, probeErr(ProtocolNameLibvirt, stepVersion, err)
	}
	version := formatLibvirtVersion(ver)
	extra := map[string]string{extraURI: uri, extraLibVersion: version, extraTransport: mode}
	if hostname, err := l.ConnectGetHostname(); err == nil && hostname != "" {
		extra[ExtraKeyHostname] = hostname
	}

	// Domain counts and node capacity are best-effort: the connect + version above
	// already proved liveness, so a driver that rejects these still reports up.
	if active, err := l.ConnectNumOfDomains(); err == nil {
		extra[ExtraKeyDomainActive] = strconv.Itoa(int(active))
		if inactive, err := l.ConnectNumOfDefinedDomains(); err == nil {
			extra[ExtraKeyDomainInactive] = strconv.Itoa(int(inactive))
			extra[ExtraKeyDomainCount] = strconv.Itoa(int(active) + int(inactive))
		}
	}
	if _, mem, cpus, _, _, _, _, _, err := l.NodeGetInfo(); err == nil {
		extra[ExtraKeyNodeCPUs] = strconv.Itoa(int(cpus))
		extra[ExtraKeyNodeMemoryMB] = strconv.FormatUint(mem/units.KiBPerMiB, numericBaseDecimal)
	}

	// Optional single-domain state — fails the check when the VM is unknown.
	if domain := params[ParamKeyDomain]; domain != "" {
		dom, err := l.DomainLookupByName(domain)
		if err != nil {
			return Result{}, fmt.Errorf("domain %q: %w", domain, err)
		}
		state, reason, err := l.DomainGetState(dom, 0)
		if err != nil {
			return Result{}, fmt.Errorf("domain %q state: %w", domain, err)
		}
		s := libvirtDomainState(state)
		extra[ExtraKeyDomain] = domain
		extra[ExtraKeyDomainState] = s
		extra[ExtraKeyDomainPaused] = libvirtPausedReason(state, reason)
		extra[ExtraKeyDomainRunning] = strconv.FormatBool(libvirt.DomainState(state) == libvirt.DomainRunning)
		extra[ExtraKeyFingerprint] = s // on_change tracks the VM's state
	}

	if network := params[ParamKeyNetwork]; network != "" {
		active, err := libvirtNetworkActive(l, network)
		if err != nil {
			return Result{}, err
		}
		extra[ExtraKeyNetwork] = network
		extra[ExtraKeyNetworkActive] = strconv.FormatBool(active)
		extra[ExtraKeyFingerprint] += ";network.active=" + strconv.FormatBool(active)
	}

	return Result{Version: version, Extra: extra}, nil
}

// libvirtDomainState maps a libvirt DomainState code to a stable lower-case name.
func libvirtDomainState(s int32) string {
	switch libvirt.DomainState(s) {
	case libvirt.DomainRunning:
		return LibvirtDomainStateRunning
	case libvirt.DomainBlocked:
		return LibvirtDomainStateBlocked
	case libvirt.DomainPaused:
		return LibvirtDomainStatePaused
	case libvirt.DomainShutdown:
		return LibvirtDomainStateShutdown
	case libvirt.DomainShutoff:
		return LibvirtDomainStateShutoff
	case libvirt.DomainCrashed:
		return LibvirtDomainStateCrashed
	case libvirt.DomainPmsuspended:
		return LibvirtDomainStatePMSuspended
	default:
		return LibvirtDomainStateNoState
	}
}

// libvirtPausedReason names why libvirt holds a domain paused. QEMU itself
// pauses a guest whose disk returned an I/O error, a full host filesystem
// included, and nothing resumes it once the cause is gone; one an operator or a
// backup paused must stay as it is. The state alone reads the same for both.
func libvirtPausedReason(state, reason int32) string {
	if libvirt.DomainState(state) != libvirt.DomainPaused {
		return LibvirtPausedReasonNone
	}
	names := map[libvirt.DomainPausedReason]string{
		libvirt.DomainPausedUnknown:        "unknown",
		libvirt.DomainPausedUser:           "user",
		libvirt.DomainPausedMigration:      "migration",
		libvirt.DomainPausedSave:           "save",
		libvirt.DomainPausedDump:           "dump",
		libvirt.DomainPausedIoerror:        "ioerror",
		libvirt.DomainPausedWatchdog:       "watchdog",
		libvirt.DomainPausedFromSnapshot:   "from_snapshot",
		libvirt.DomainPausedShuttingDown:   "shutting_down",
		libvirt.DomainPausedSnapshot:       "snapshot",
		libvirt.DomainPausedCrashed:        "crashed",
		libvirt.DomainPausedStartingUp:     "starting_up",
		libvirt.DomainPausedPostcopy:       "postcopy",
		libvirt.DomainPausedPostcopyFailed: "postcopy_failed",
		libvirt.DomainPausedAPIError:       "api_error",
	}
	return cmp.Or(names[libvirt.DomainPausedReason(reason)], names[libvirt.DomainPausedUnknown])
}

// libvirtTransport decides the transport, dial address and connect URI from the
// config: an explicit socket path, otherwise plain TCP to host:port. The connect
// URI defaults to qemu:///system.
func libvirtTransportWithTarget(target probeTarget) (mode, addr, uri string) {
	cfg := target.cfg
	uri = cfg.Query
	if uri == "" {
		uri = string(libvirt.QEMUSystem)
	}
	if cfg.Socket != "" {
		return libvirtTransportSocket, cfg.Socket, uri
	}
	return networkTCP, target.address(), uri
}

// formatLibvirtVersion renders libvirt's packed version (major*1e6 + minor*1e3 +
// micro) as "major.minor.micro".
func formatLibvirtVersion(v uint64) string {
	return fmt.Sprintf("%d.%d.%d", v/libvirtVersionMajorMultiplier, (v%libvirtVersionMajorMultiplier)/libvirtVersionMinorMultiplier, v%libvirtVersionMinorMultiplier)
}

type libvirtNetworkReader interface {
	NetworkLookupByName(name string) (libvirt.Network, error)
	NetworkIsActive(network libvirt.Network) (int32, error)
}

func libvirtNetworkActive(client libvirtNetworkReader, name string) (bool, error) {
	network, err := client.NetworkLookupByName(name)
	if err != nil {
		return false, fmt.Errorf("network %q: %w", name, err)
	}
	active, err := client.NetworkIsActive(network)
	if err != nil {
		return false, fmt.Errorf("network %q state: %w", name, err)
	}
	return active != 0, nil
}

// Libvirt selectors and result fields share the public check vocabulary.
const (
	// ExtraKeyDomainPaused is why a paused domain is paused.
	ExtraKeyDomainPaused = "domain.paused_reason"
	// LibvirtPausedReasonNone is ExtraKeyDomainPaused of a domain that is not
	// paused; libvirtPausedReason names the other values.
	LibvirtPausedReasonNone = "none"

	ParamKeyNetwork       = "network"
	ExtraKeyNetwork       = "network"
	ExtraKeyNetworkActive = "network.active"
)
