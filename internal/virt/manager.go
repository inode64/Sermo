// Package virt provides service-manager primitives for virtual machines.
package virt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/digitalocean/go-libvirt"

	"sermo/internal/cfgval"
	"sermo/internal/conn"
	"sermo/internal/netutil"
	"sermo/internal/servicemgr"
)

const (
	// DefaultURI is the libvirt connect URI used for local QEMU/KVM domains.
	DefaultURI = string(libvirt.QEMUSystem)
	// DefaultSocket is libvirt's traditional local control socket.
	DefaultSocket = conn.DefaultLibvirtSocket
	// defaultQEMUSocket is the modular libvirt QEMU daemon's local socket.
	defaultQEMUSocket = "/run/libvirt/virtqemud-sock"
	// DefaultPort is libvirt's plaintext TCP port.
	DefaultPort = conn.DefaultPortLibvirt
)

// ControlType is the service control.type value for libvirt-backed services.
const ControlType = conn.ProtocolNameLibvirt

const sectionControl = "control"

// ControlKey constants are keys inside a libvirt service control block.
const (
	ControlKeyType   = "type"
	ControlKeyURI    = "uri"
	ControlKeyDomain = "domain"
	ControlKeyUUID   = "uuid"
	ControlKeySocket = "socket"
	ControlKeyHost   = "host"
	ControlKeyPort   = "port"
)

const (
	controlPathDomain = sectionControl + "." + ControlKeyDomain
	controlPathHost   = sectionControl + "." + ControlKeyHost
	controlPathPort   = sectionControl + "." + ControlKeyPort
	controlPathSocket = sectionControl + "." + ControlKeySocket
	controlPathType   = sectionControl + "." + ControlKeyType
	controlPathURI    = sectionControl + "." + ControlKeyURI
	controlPathUUID   = sectionControl + "." + ControlKeyUUID
)

// Domain action labels used in operator-facing errors.
const (
	domainActionStart  = "start"
	domainActionStop   = "stop"
	domainActionResume = "resume"
	domainActionPause  = "pause"
)

// Spec describes one libvirt-controlled VM target.
type Spec struct {
	URI    string
	Domain string
	UUID   string
	Socket string
	Host   string
	Port   int
}

// SpecFromTree reads a service's optional `control: {type: libvirt, ...}` block.
func SpecFromTree(tree map[string]any) (Spec, bool, error) {
	m, present, err := cfgval.MappingSection(tree, sectionControl)
	if err != nil {
		return Spec{}, true, fmt.Errorf("libvirt: %w", err)
	}
	if !present {
		return Spec{}, false, nil
	}
	if typ := cfgval.String(m[ControlKeyType]); typ != ControlType {
		return Spec{}, true, fmt.Errorf("%s %q is not supported", controlPathType, typ)
	}
	spec := Spec{
		URI:    cfgval.String(m[ControlKeyURI]),
		Domain: cfgval.String(m[ControlKeyDomain]),
		UUID:   cfgval.String(m[ControlKeyUUID]),
		Socket: cfgval.String(m[ControlKeySocket]),
		Host:   cfgval.String(m[ControlKeyHost]),
	}
	if err := validateEndpointFields(spec.URI, spec.Socket, spec.Host); err != nil {
		return Spec{}, true, err
	}
	if spec.URI == "" {
		spec.URI = DefaultURI
	}
	if spec.Host == "" && spec.Socket == "" {
		spec.Socket = DefaultSocket
	}
	port, err := controlPort(m, spec.Host)
	if err != nil {
		return Spec{}, true, err
	}
	spec.Port = port
	if spec.Port == 0 {
		spec.Port = DefaultPort
	}
	if spec.Domain == "" {
		return Spec{}, true, fmt.Errorf("%s is required for libvirt", controlPathDomain)
	}
	if spec.UUID != "" {
		if _, err := parseUUID(spec.UUID); err != nil {
			return Spec{}, true, fmt.Errorf("%s: %w", controlPathUUID, err)
		}
	}
	return spec, true, nil
}

// controlPort reads and validates the optional control.port shared by libvirt
// domain and network controls.
func controlPort(fields map[string]any, host string) (int, error) {
	value, present := fields[ControlKeyPort]
	if !present {
		return 0, nil
	}
	port, ok := cfgval.Int(value)
	if !ok || !validHostPort(host, port) {
		return 0, fmt.Errorf("%s must be an integer in %s", controlPathPort, cfgval.TCPPortRange())
	}
	return port, nil
}

func validateEndpointFields(uri, socket, host string) error {
	if uri != "" && strings.TrimSpace(uri) == "" {
		return fmt.Errorf("%s must not be blank", controlPathURI)
	}
	if socket != "" && !validSocketPath(socket) {
		return fmt.Errorf("%s %q must be an absolute path", controlPathSocket, socket)
	}
	if host != "" && strings.TrimSpace(host) == "" {
		return fmt.Errorf("%s must not be blank", controlPathHost)
	}
	if socket != "" && host != "" {
		return errors.New("control must not set both socket and host")
	}
	return nil
}

// Manager implements service management over libvirt domains.
type Manager struct {
	servicemgr.ExternalLifecycle

	Spec      Spec
	NewClient func(Spec, time.Duration) (Client, error)
}

var _ servicemgr.Manager = Manager{}

// NewManager returns a libvirt Manager for spec.
func NewManager(spec Spec) Manager {
	return Manager{Spec: spec}
}

// Client is the small libvirt surface Manager needs. Tests inject a fake.
type Client interface {
	rpcSession
	domainPower
	ConnectListAllDomains(needResults int32, flags libvirt.ConnectListAllDomainsFlags) ([]libvirt.Domain, uint32, error)
	DomainLookupByName(name string) (libvirt.Domain, error)
	DomainLookupByUUID(domainUUID libvirt.UUID) (libvirt.Domain, error)
	DomainGetState(dom libvirt.Domain, flags uint32) (int32, int32, error)
}

// domainPower is the part of Client that changes whether a guest runs.
type domainPower interface {
	DomainCreate(dom libvirt.Domain) error
	DomainShutdown(dom libvirt.Domain) error
	DomainResume(dom libvirt.Domain) error
	DomainPmWakeup(dom libvirt.Domain, flags uint32) error
	DomainSuspend(dom libvirt.Domain) error
	DomainDestroyFlags(dom libvirt.Domain, flags libvirt.DomainDestroyFlagsValues) error
}

// qemuResetRequired is QEMU's answer to `cont` once the guest stopped for good
// (internal error, guest panic, guest-initiated shutdown): only a reset could
// run it again. libvirt passes it untranslated inside its localized message.
const qemuResetRequired = "Resetting the Virtual Machine is required"

// Status returns the normalized state of the managed domain.
func (m Manager) Status(ctx context.Context, service string) (servicemgr.ServiceStatus, error) {
	status, err := m.withDomainStatus(ctx)
	if err != nil {
		return servicemgr.ServiceStatus{}, err
	}
	return servicemgr.ServiceStatus{
		Service: service,
		Backend: servicemgr.BackendLibvirt,
		Unit:    m.Spec.Domain,
		Status:  status,
	}, nil
}

// DomainSummary is one libvirt domain discovered for the wizard.
type DomainSummary struct {
	Name   string
	Status servicemgr.Status
}

// ListDomains lists active and inactive libvirt domains with normalized status.
func ListDomains(ctx context.Context, spec Spec) ([]DomainSummary, error) {
	return listDomains(ctx, Manager{Spec: spec})
}

func listDomains(ctx context.Context, m Manager) ([]DomainSummary, error) {
	return runWithClient(ctx, m, func(c Client) ([]DomainSummary, error) {
		domains, err := allDomains(c)
		if err != nil {
			return nil, err
		}
		out := make([]DomainSummary, 0, len(domains))
		for _, dom := range domains {
			if strings.TrimSpace(dom.Name) == "" {
				continue
			}
			state, _, err := c.DomainGetState(dom, 0)
			if err != nil {
				return nil, fmt.Errorf("domain %q state: %w", dom.Name, err)
			}
			out = append(out, DomainSummary{
				Name:   dom.Name,
				Status: statusFromDomainState(libvirt.DomainState(state)),
			})
		}
		return out, nil
	})
}

// Start boots a defined, inactive libvirt domain. One already running is left
// alone, as a started init unit is; a paused one still fails, because only
// Resume makes it run again.
func (m Manager) Start(ctx context.Context, _ string) error {
	return m.withDomainAction(ctx, domainActionStart, func(c Client, dom libvirt.Domain) error {
		if state, _, err := c.DomainGetState(dom, 0); err == nil && statusFromDomainState(libvirt.DomainState(state)) == servicemgr.StatusActive {
			return nil
		}
		return c.DomainCreate(dom)
	})
}

// Stop requests a graceful ACPI shutdown for the libvirt domain; a domain that
// is already shut off needs none, as a stopped init unit needs no stop. A paused
// or crashed guest cannot act on the request (libvirt rejects it as not
// running), so it is resumed first. When QEMU refuses because the guest can
// never run again, there is no guest left to shut down: the domain is powered
// off with a SIGTERM-only destroy, which never escalates to SIGKILL. Any other
// refusal, such as a libvirt job holding the pause, is returned untouched.
func (m Manager) Stop(ctx context.Context, _ string) error {
	return m.withDomainAction(ctx, domainActionStop, func(c Client, dom libvirt.Domain) error {
		state, _, err := c.DomainGetState(dom, 0)
		if err != nil {
			return fmt.Errorf("state: %w", err)
		}
		switch s := libvirt.DomainState(state); {
		case s == libvirt.DomainShutoff:
			return nil
		case s != libvirt.DomainPaused && s != libvirt.DomainCrashed:
			return c.DomainShutdown(dom)
		}
		switch err := c.DomainResume(dom); {
		case err == nil:
			return c.DomainShutdown(dom)
		case resetRequired(err):
			if err := c.DomainDestroyFlags(dom, libvirt.DomainDestroyGraceful); err != nil {
				return fmt.Errorf("power off guest that requires a reset: %w", err)
			}
			return nil
		default:
			return fmt.Errorf("resume before shutdown: %w", err)
		}
	})
}

func resetRequired(err error) bool {
	var libvirtErr libvirt.Error
	return errors.As(err, &libvirtErr) && libvirtErr.Code == uint32(libvirt.ErrInternalError) &&
		strings.Contains(libvirtErr.Message, qemuResetRequired)
}

// Reload is not meaningful for a VM domain. SupportsReload and
// ResetState come from the embedded servicemgr.ExternalLifecycle.
func (Manager) Reload(context.Context, string) error {
	return errors.New("reload is not supported for libvirt domains")
}

// Resume unpauses a paused libvirt domain. A guest that suspended itself to RAM
// also reads as paused, but libvirt refuses to resume it: it has to be woken.
func (m Manager) Resume(ctx context.Context, _ string) error {
	return m.withDomainAction(ctx, domainActionResume, func(c Client, dom libvirt.Domain) error {
		state, _, err := c.DomainGetState(dom, 0)
		if err != nil {
			return fmt.Errorf("state: %w", err)
		}
		if libvirt.DomainState(state) == libvirt.DomainPmsuspended {
			return c.DomainPmWakeup(dom, 0)
		}
		return c.DomainResume(dom)
	})
}

// Pause suspends a running libvirt domain in place (virsh suspend): its vCPUs
// stop and its memory stays resident until Resume.
func (m Manager) Pause(ctx context.Context, _ string) error {
	return m.withDomainAction(ctx, domainActionPause, func(c Client, dom libvirt.Domain) error {
		return c.DomainSuspend(dom)
	})
}

func (m Manager) withDomainStatus(ctx context.Context) (servicemgr.Status, error) {
	return runWithClient(ctx, m, func(c Client) (servicemgr.Status, error) {
		dom, err := lookupDomain(c, m.Spec)
		if err != nil {
			return "", err
		}
		state, _, err := c.DomainGetState(dom, 0)
		if err != nil {
			return "", fmt.Errorf("domain %q state: %w", m.Spec.Domain, err)
		}
		return statusFromDomainState(libvirt.DomainState(state)), nil
	})
}

func (m Manager) withDomainAction(ctx context.Context, action string, fn func(Client, libvirt.Domain) error) error {
	_, err := runWithClient(ctx, m, func(c Client) (struct{}, error) {
		dom, err := lookupDomain(c, m.Spec)
		if err != nil {
			return struct{}{}, err
		}
		if err := fn(c, dom); err != nil {
			return struct{}{}, fmt.Errorf("%s domain %q: %w", action, m.Spec.Domain, err)
		}
		return struct{}{}, nil
	})
	return err
}

func lookupDomain(c Client, spec Spec) (libvirt.Domain, error) {
	if spec.UUID != "" {
		u, err := parseUUID(spec.UUID)
		if err != nil {
			return libvirt.Domain{}, err
		}
		dom, err := c.DomainLookupByUUID(u)
		if err != nil {
			return libvirt.Domain{}, fmt.Errorf("domain uuid %q: %w", spec.UUID, err)
		}
		return dom, nil
	}
	dom, err := c.DomainLookupByName(spec.Domain)
	if err != nil {
		return libvirt.Domain{}, fmt.Errorf("domain %q: %w", spec.Domain, err)
	}
	return dom, nil
}

// domainLister is the listing call both libvirt client surfaces share.
type domainLister interface {
	ConnectListAllDomains(needResults int32, flags libvirt.ConnectListAllDomainsFlags) ([]libvirt.Domain, uint32, error)
}

// listAllDomainsNeedResults asks libvirt for the domains themselves, not only
// their count.
const listAllDomainsNeedResults = 1

// allDomains lists every defined domain, active or not, as `virsh list --all`
// does; go-libvirt's deprecated Domains wraps exactly this call.
func allDomains(c domainLister) ([]libvirt.Domain, error) {
	domains, _, err := c.ConnectListAllDomains(listAllDomainsNeedResults, libvirt.ConnectListDomainsActive|libvirt.ConnectListDomainsInactive)
	if err != nil {
		return nil, fmt.Errorf("list domains: %w", err)
	}
	return domains, nil
}

func runWithClient[T any](ctx context.Context, m Manager, fn func(Client) (T, error)) (T, error) {
	return runWithSession(ctx, m.Spec.URI, m.client, fn)
}

// rpcSession is the connect/disconnect surface shared by every libvirt client
// interface; *libvirt.Libvirt and the test fakes satisfy it.
type rpcSession interface {
	ConnectToURI(uri libvirt.ConnectURI) error
	Disconnect() error
}

func runWithSession[C rpcSession, T any](ctx context.Context, uri string, newClient func(context.Context, time.Duration) (C, error), fn func(C) (T, error)) (T, error) {
	type out struct {
		value T
		err   error
	}
	ch := make(chan out, 1)
	timeout := netutil.TimeoutFromContext(ctx, conn.DefaultLibvirtTimeout)
	// Every session context ends, even a caller's without a deadline, so the
	// connection conn.LibvirtDialer opened is always closed and an abandoned
	// connect, RPC or Disconnect cannot pin the goroutine.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	go func() {
		client, err := newClient(ctx, timeout)
		if err != nil {
			ch <- out{err: err}
			return
		}
		if err := client.ConnectToURI(libvirt.ConnectURI(uri)); err != nil {
			ch <- out{err: err}
			return
		}
		// A connect that returned after the caller gave up must not start the
		// operation: the caller has already reported a timeout.
		if err := ctx.Err(); err != nil {
			_ = client.Disconnect()
			ch <- out{err: err}
			return
		}
		// Disconnect exactly once, and do it promptly when the caller's context
		// ends: a cancelled or timed-out call would otherwise keep the libvirt
		// connection (and its in-flight RPC) open until fn returned on its own,
		// so repeated timeouts could pile up live connections. The dialer also
		// closes the socket when the context ends, which interrupts an RPC the
		// daemon never answers, Disconnect's own included.
		var once sync.Once
		disconnect := func() { once.Do(func() { _ = client.Disconnect() }) }
		stop := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				disconnect()
			case <-stop:
			}
		}()
		value, err := fn(client)
		close(stop)  // release the watcher
		disconnect() // close the connection before handing back the result
		ch <- out{value: value, err: err}
	}()
	select {
	case <-ctx.Done():
		var zero T
		return zero, fmt.Errorf("wait for libvirt operation: %w", ctx.Err())
	case result := <-ch:
		return result.value, result.err
	}
}

func (m Manager) client(ctx context.Context, timeout time.Duration) (Client, error) {
	if m.NewClient != nil {
		return m.NewClient(m.Spec, timeout)
	}
	return newLibvirtRPC(ctx, m.Spec.Socket, m.Spec.Host, m.Spec.Port, timeout), nil
}

// newLibvirtRPC builds the RPC client for a local socket or a remote
// host:port; shared by the domain and network managers. Its connection closes
// when ctx ends.
func newLibvirtRPC(ctx context.Context, socket, host string, port int, timeout time.Duration) *libvirt.Libvirt {
	network, address := netutil.NetworkUnix, filepath.Clean(cmp.Or(socket, DefaultSocket))
	if host != "" {
		network, address = conn.TransportTCP, net.JoinHostPort(host, strconv.Itoa(port))
	}
	dialer := net.Dialer{Timeout: timeout}
	return libvirt.NewWithDialer(conn.NewLibvirtDialer(ctx, func(ctx context.Context) (net.Conn, error) {
		return dialer.DialContext(ctx, network, address)
	}))
}

func statusFromDomainState(state libvirt.DomainState) servicemgr.Status {
	switch state {
	case libvirt.DomainRunning, libvirt.DomainBlocked:
		return servicemgr.StatusActive
	case libvirt.DomainPaused, libvirt.DomainPmsuspended:
		return servicemgr.StatusPaused
	case libvirt.DomainShutoff, libvirt.DomainNostate:
		return servicemgr.StatusInactive
	case libvirt.DomainCrashed:
		return servicemgr.StatusFailed
	default:
		// Includes DomainShutdown: shutting down, the guest and its qemu
		// process are still alive. Stop verification must keep waiting for
		// shut off, or a restart could call DomainCreate on a running domain.
		return servicemgr.StatusUnknown
	}
}

// parseUUID accepts the forms uuid.Parse does: canonical 8-4-4-4-12, compact
// 32-hex, braced or urn:uuid:.
func parseUUID(value string) (libvirt.UUID, error) {
	u, err := uuid.Parse(strings.TrimSpace(value))
	if err != nil {
		return libvirt.UUID{}, fmt.Errorf("expected a UUID such as 12345678-90ab-cdef-1234-567890abcdef: %w", err)
	}
	return libvirt.UUID(u), nil
}

// validSocketPath reports whether path is a usable absolute local socket path.
func validSocketPath(path string) bool {
	return path == "" || filepath.IsAbs(path)
}

// validHostPort reports whether the remote host and port pair is structurally valid.
func validHostPort(host string, port int) bool {
	if !cfgval.ValidTCPPort(port) {
		return false
	}
	if host == "" {
		return true
	}
	_, _, err := net.SplitHostPort(netutil.JoinHostPort(host, port))
	return err == nil
}

// localSocketCandidates returns local libvirt sockets in preferred order.
func localSocketCandidates() []string {
	return []string{DefaultSocket, defaultQEMUSocket}
}

// FirstExistingLocalSocket returns the first known local libvirt socket present
// on the host. It lets callers support both monolithic libvirtd and modular
// virtqemud deployments without probing libvirt itself when no socket exists.
func FirstExistingLocalSocket(exists func(string) (bool, error)) (string, bool, error) {
	for _, socket := range localSocketCandidates() {
		ok, err := exists(socket)
		if err != nil {
			return "", false, err
		}
		if ok {
			return socket, true, nil
		}
	}
	return "", false, nil
}
