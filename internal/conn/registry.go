package conn

import (
	"context"
	"errors"
	"fmt"
	"sermo/internal/dockerctl"
)

// protocolRegistration is one built-in protocol and the aliases that resolve
// to it. Keeping every registration in one immutable table makes aliases and
// registry membership reviewable without relying on package init order.
type protocolRegistration struct {
	protocol      Protocol
	aliases       []string
	defaultSocket string
	// socket marks a protocol whose probe dials a configured Unix socket
	// instead of host/port. Validation rejects `socket` for every other
	// protocol, which would otherwise ignore it and probe TCP/UDP silently.
	// A default socket or a socket-only protocol implies it.
	socket bool
	// tls marks a protocol whose probe honors `tls`. Validation rejects a value
	// that turns TLS on for every other protocol, which would probe in plaintext.
	tls bool
	// defaultHost replaces DefaultHost when a protocol's target is not a
	// loopback service. dhclient matches its UDP socket by exact bind address,
	// and a DHCP client binds the wildcard address, never 127.0.0.1.
	defaultHost string
	socketOnly  bool
}

// builtinProtocolRegistrations is the complete connection-protocol catalog.
// Protocol implementations own their wire exchange and metadata methods; this
// table is the single source of truth for membership and aliases.
var builtinProtocolRegistrations = []protocolRegistration{
	{protocol: acpidProtocol, defaultSocket: DefaultACPIDSocket, socketOnly: true},
	{protocol: ajpProtocol{}},
	{protocol: amqpProtocol{}, aliases: []string{protocolAliasRabbitMQ}, socket: true, tls: true},
	{protocol: asteriskProtocol{}, aliases: []string{protocolAliasAMI}, socket: true, tls: true},
	{protocol: avahiProtocol{}, aliases: []string{protocolAliasAvahiDaemon}, socket: true},
	{protocol: cephProtocol{}, aliases: []string{protocolAliasCephMon}, socket: true},
	{protocol: chronyProtocol{}, aliases: []string{protocolAliasChronyd}, socket: true},
	{protocol: clamdProtocol{}, aliases: []string{protocolAliasClamAV}, socket: true, tls: true},
	{protocol: cloudflaredProtocol{}, aliases: []string{protocolAliasCloudflareTunnel}, tls: true},
	{protocol: dbusProtocol{}, socket: true},
	{protocol: dhclientProtocol{}, aliases: []string{protocolAliasDHClient}, defaultHost: dhclientDefaultHost},
	{protocol: dhcpProtocol{}, aliases: []string{protocolAliasDHCPD}},
	{protocol: dnsProtocol{}},
	{protocol: dockerProtocol{}, defaultSocket: dockerctl.DefaultSocket, tls: true},
	{protocol: fail2banProtocol, defaultSocket: DefaultFail2banSocket, socketOnly: true},
	{protocol: fpmProtocol{}, aliases: []string{protocolAliasPHPFPM}, socket: true, tls: true},
	{protocol: ftpProtocol{}, socket: true, tls: true},
	{protocol: glusterfsProtocol{}, aliases: []string{protocolAliasGlusterd, protocolAliasGluster}},
	{protocol: guacdProtocol{}, aliases: []string{protocolAliasGuacamole}},
	{protocol: imapProtocol{}, socket: true, tls: true},
	{protocol: influxdbProtocol{}, aliases: []string{protocolAliasInflux}, tls: true},
	{protocol: ippProtocol{}, aliases: []string{protocolAliasCUPS}, tls: true},
	{protocol: kafkaProtocol{}, socket: true, tls: true},
	{protocol: ldapProtocol{}, tls: true},
	{protocol: libvirtProtocol{}, aliases: []string{protocolAliasLibvirtd}, defaultSocket: DefaultLibvirtSocket},
	{protocol: lvmpolldProtocol{}, defaultSocket: DefaultLVMPolldSocket, socketOnly: true},
	{protocol: memcachedProtocol{}, aliases: []string{protocolAliasMemcache}, socket: true, tls: true},
	{protocol: mongodbProtocol{}, aliases: []string{protocolAliasMongo}, tls: true},
	{protocol: mountdProtocol, aliases: []string{protocolAliasRPCMountd, protocolAliasNFSMountd}},
	{protocol: mqttProtocol{}, socket: true, tls: true},
	{protocol: mysqlProtocol{}, aliases: []string{protocolAliasMariaDB}, socket: true, tls: true},
	{protocol: nebulaProtocol{}, aliases: []string{protocolAliasNebulaVPN}},
	{protocol: nfsProtocol, aliases: []string{protocolAliasNFSServer, protocolAliasNFSD}},
	{protocol: nntpProtocol{}, aliases: []string{protocolAliasNNTPs}, socket: true, tls: true},
	{protocol: ntpProtocol{}},
	{protocol: nutProtocol{}, aliases: []string{protocolAliasUPS, protocolAliasUPSD}, socket: true, tls: true},
	{protocol: openvpnProtocol{}, aliases: []string{protocolAliasOpenVPN}},
	{protocol: openvswitchProtocol{}, aliases: []string{protocolAliasOVS, protocolAliasOVSDB, protocolAliasOVSDBServer}, socket: true, tls: true},
	{protocol: popProtocol{}, aliases: []string{protocolAliasPOP3}, socket: true, tls: true},
	{protocol: postgresProtocol{}, aliases: []string{protocolAliasPostgreSQL}, socket: true, tls: true},
	{protocol: prometheusProtocol{}, aliases: []string{protocolAliasPrometheus}, tls: true},
	{protocol: rdpProtocol{}, aliases: []string{protocolAliasMSWBTServer}},
	{protocol: redisProtocol{}, aliases: []string{protocolAliasValkey}, socket: true, tls: true},
	{protocol: rpcbindProtocol{}, aliases: []string{protocolAliasPortmap, protocolAliasPortmapper}},
	{protocol: rspamdProtocol{}, tls: true},
	{protocol: rsyncProtocol{}, aliases: []string{protocolAliasRsyncd}, socket: true, tls: true},
	{protocol: sieveProtocol{}, aliases: []string{protocolAliasManageSieve}, socket: true, tls: true},
	{protocol: smbProtocol{}, aliases: []string{protocolAliasSamba, protocolAliasCIFS}},
	{protocol: smtpProtocol{}, socket: true, tls: true},
	{protocol: smtpAcceptanceProtocol{}},
	{protocol: snmpProtocol{}},
	{protocol: spamdProtocol{}, aliases: []string{protocolAliasSpamAssassin}, socket: true, tls: true},
	{protocol: sshProtocol{}},
	{protocol: statdProtocol, aliases: []string{protocolAliasRPCStatd, protocolAliasNSM, protocolAliasNFSStatd}},
	{protocol: syncthingProtocol{}, tls: true},
	{protocol: tftpProtocol{}},
	{protocol: unifiProtocol{}, aliases: []string{protocolAliasUniFiController, protocolAliasUniFiNetwork}, tls: true},
	{protocol: varnishProtocol{}, aliases: []string{protocolAliasVarnishAdm}, socket: true, tls: true},
}

// registry is an immutable name-to-protocol index. Registrations are complete
// before the map is published, so lookups need no daemon-hot-path lock.
type registry struct {
	byName map[string]Protocol
}

// registeredProtocol is the runtime view of one immutable registration. It
// delegates metadata to the wire implementation, while Probe always enters the
// common executor before the implementation can perform I/O.
type registeredProtocol struct {
	registration protocolRegistration
}

func (p registeredProtocol) Name() string     { return p.registration.protocol.Name() }
func (p registeredProtocol) DefaultPort() int { return p.registration.protocol.DefaultPort() }
func (p registeredProtocol) RequiresUser() bool {
	return p.registration.protocol.RequiresUser()
}

func (p registeredProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	return executeProbe(ctx, p.registration, cfg)
}

func newRegistry(registrations []protocolRegistration) (*registry, error) {
	byName := make(map[string]Protocol, len(registrations))
	for _, registration := range registrations {
		if registration.protocol == nil {
			return nil, errors.New("register connection protocol: nil implementation")
		}
		name := registration.protocol.Name()
		if name == "" {
			return nil, errors.New("register connection protocol: empty canonical name")
		}
		registered := registeredProtocol{registration: registration}
		if err := registerProtocolName(byName, name, registered); err != nil {
			return nil, err
		}
		for _, alias := range registration.aliases {
			if alias == "" {
				return nil, fmt.Errorf("register connection protocol %q: empty alias", name)
			}
			if err := registerProtocolName(byName, alias, registered); err != nil {
				return nil, err
			}
		}
	}
	return &registry{byName: byName}, nil
}

func registerProtocolName(byName map[string]Protocol, name string, protocol Protocol) error {
	if previous, exists := byName[name]; exists {
		return fmt.Errorf("register connection protocol name %q for %q: already owned by %q", name, protocol.Name(), previous.Name())
	}
	byName[name] = protocol
	return nil
}

func mustRegistry(registrations []protocolRegistration) *registry {
	registry, err := newRegistry(registrations)
	if err != nil {
		panic(err)
	}
	return registry
}

//nolint:ireturn // A registry lookup returns the protocol selected at runtime.
func (r *registry) lookup(name string) (Protocol, bool) {
	protocol, ok := r.byName[name]
	if !ok || protocol == nil {
		return nil, false
	}
	return protocol, true
}

// defaultRegistry holds the immutable protocols compiled into the binary.
var defaultRegistry = mustRegistry(builtinProtocolRegistrations)

// Lookup returns the protocol registered under name (canonical or alias).
//
//nolint:ireturn // The public registry API returns the protocol interface selected at runtime.
func Lookup(name string) (Protocol, bool) { return defaultRegistry.lookup(name) }

// Unknown names have no capabilities. The zero registration keeps all
// capability queries consistent for missing protocols and aliases.
func lookupRegistration(name string) protocolRegistration {
	protocol, _ := Lookup(name)
	registration, _ := protocolRegistrationFor(protocol)
	return registration
}

// SocketOnly reports whether name selects a protocol that can only be reached
// through a Unix socket. Such a protocol cannot honor host or port settings.
func SocketOnly(name string) bool {
	return lookupRegistration(name).socketOnly
}

// SupportsTLS reports whether name selects a protocol whose probe honors `tls`.
func SupportsTLS(name string) bool {
	return lookupRegistration(name).tls
}

// SupportsSocket reports whether name selects a protocol whose probe honors a
// configured Unix socket. The other protocols only dial host/port.
func SupportsSocket(name string) bool {
	registration := lookupRegistration(name)
	return registration.socket || registration.socketOnly || registration.defaultSocket != ""
}

// Prepare returns the registered protocol selected by name together with a
// config whose target defaults are resolved. The returned protocol always
// enters the common executor when Probe is called.
//
//nolint:ireturn // Preparation returns the protocol interface selected at runtime.
func Prepare(name string, cfg Config) (Protocol, Config, bool) {
	protocol, ok := Lookup(name)
	if !ok {
		return nil, cfg, false
	}
	return protocol, Resolve(protocol, cfg), true
}

// Resolve applies one protocol's target defaults to cfg. An explicit socket,
// host or port always wins; when none of them was selected, a protocol with a
// well-known local socket prefers it over loopback TCP. A port alone selects
// loopback TCP on that port.
func Resolve(protocol Protocol, cfg Config) Config {
	if protocol == nil {
		return cfg
	}
	registration, registered := protocolRegistrationFor(protocol)
	if registered {
		return resolveProtocolTarget(registration, cfg)
	}
	return resolveProtocolTarget(protocolRegistration{protocol: protocol}, cfg)
}

func protocolRegistrationFor(protocol Protocol) (protocolRegistration, bool) {
	registered, ok := protocol.(registeredProtocol)
	if !ok {
		return protocolRegistration{}, false
	}
	return registered.registration, true
}

func resolveProtocolTarget(registration protocolRegistration, cfg Config) Config {
	if cfg.Socket == "" && cfg.Host == "" && cfg.Port == 0 {
		cfg.Socket = registration.defaultSocket
	}
	if cfg.Host == "" {
		cfg.Host = registration.defaultHost
	}
	if cfg.Host == "" {
		cfg.Host = DefaultHost
	}
	if cfg.Port == 0 {
		cfg.Port = registration.protocol.DefaultPort()
	}
	return cfg
}
