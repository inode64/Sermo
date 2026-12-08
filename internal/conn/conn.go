// Package conn provides connection-protocol probes behind an immutable built-in
// registry. Lookup and Prepare return runtime wrappers that resolve target
// defaults and enter one common executor before a private wire implementation
// performs I/O. It is a leaf package: it depends on neither checks nor config,
// so both can import it without a cycle.
package conn

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"sermo/internal/dockerctl"
	"sermo/internal/httpx"
	"sermo/internal/netutil"
	"sermo/internal/units"
)

// DefaultHost is the loopback host protocol probes use when config omits host.
const DefaultHost = netutil.LoopbackIPv4

const (
	numericBaseDecimal = 10
	protocolLineBreak  = '\n'
	protocolTrimCRLF   = "\r\n"
	xid32Bytes         = 4
)

// ProtocolName* constants are canonical connection protocol names shared by the
// protocol registry and check builders.
const (
	ProtocolNameACPID          = "acpid"
	ProtocolNameAJP            = "ajp"
	ProtocolNameAMQP           = "amqp"
	ProtocolNameAsterisk       = "asterisk"
	ProtocolNameAvahi          = "avahi"
	ProtocolNameCeph           = "ceph"
	ProtocolNameChrony         = "chrony"
	ProtocolNameClamd          = "clamd"
	ProtocolNameCloudflared    = "cloudflared"
	ProtocolNameDBus           = "dbus"
	ProtocolNameDHClient       = "dhclient"
	ProtocolNameDHCP           = "dhcp"
	ProtocolNameDNS            = "dns"
	ProtocolNameDocker         = dockerctl.ControlType
	ProtocolNameFail2ban       = "fail2ban"
	ProtocolNameFPM            = "fpm"
	ProtocolNameFTP            = "ftp"
	ProtocolNameGlusterFS      = "glusterfs"
	ProtocolNameGuacd          = "guacd"
	ProtocolNameIMAP           = "imap"
	ProtocolNameInfluxDB       = "influxdb"
	ProtocolNameIPP            = "ipp"
	ProtocolNameKafka          = "kafka"
	ProtocolNameLDAP           = "ldap"
	ProtocolNameLibvirt        = "libvirt"
	ProtocolNameLVMPolld       = "lvmpolld"
	ProtocolNameMemcached      = "memcached"
	ProtocolNameMongoDB        = "mongodb"
	ProtocolNameMountd         = "mountd"
	ProtocolNameMQTT           = "mqtt"
	ProtocolNameMySQL          = "mysql"
	ProtocolNameNebula         = "nebula"
	ProtocolNameNFS            = "nfs"
	ProtocolNameNNTP           = "nntp"
	ProtocolNameNTP            = "ntp"
	ProtocolNameNUT            = "nut"
	ProtocolNameOpenVPN        = "openvpn"
	ProtocolNameOpenVSwitch    = "openvswitch"
	ProtocolNamePOP            = "pop"
	ProtocolNamePostgres       = "postgres"
	ProtocolNamePrometheus     = "prometheus"
	ProtocolNameRDP            = "rdp"
	ProtocolNameRedis          = "redis"
	ProtocolNameRPCBind        = "rpcbind"
	ProtocolNameRsync          = "rsync"
	ProtocolNameRspamd         = "rspamd"
	ProtocolNameSieve          = "sieve"
	ProtocolNameSMB            = "smb"
	ProtocolNameSMTP           = "smtp"
	ProtocolNameSMTPAcceptance = "smtp_acceptance"
	ProtocolNameSNMP           = "snmp"
	ProtocolNameSpamd          = "spamd"
	ProtocolNameSSH            = "ssh"
	ProtocolNameStatd          = "statd"
	ProtocolNameSyncthing      = "syncthing"
	ProtocolNameTFTP           = "tftp"
	ProtocolNameUniFi          = "unifi"
	ProtocolNameVarnish        = "varnish"
)

// Protocol aliases accepted by the registry in addition to canonical names.
const (
	protocolAliasAMI              = "ami"
	protocolAliasAvahiDaemon      = "avahi-daemon"
	protocolAliasCephMon          = "ceph-mon"
	protocolAliasChronyd          = "chronyd"
	protocolAliasCIFS             = "cifs"
	protocolAliasClamAV           = "clamav"
	protocolAliasCloudflareTunnel = "cloudflare-tunnel"
	protocolAliasCUPS             = "cups"
	protocolAliasDHClient         = "dhcp-client"
	protocolAliasDHCPD            = "dhcpd"
	protocolAliasGluster          = "gluster"
	protocolAliasGlusterd         = "glusterd"
	protocolAliasGuacamole        = "guacamole"
	protocolAliasInflux           = "influx"
	protocolAliasLibvirtd         = "libvirtd"
	protocolAliasMariaDB          = "mariadb"
	protocolAliasManageSieve      = "managesieve"
	protocolAliasMemcache         = "memcache"
	protocolAliasMongo            = "mongo"
	protocolAliasMSWBTServer      = "ms-wbt-server"
	protocolAliasNebulaVPN        = "nebula-vpn"
	protocolAliasNFSMountd        = "nfs-mountd"
	protocolAliasNFSServer        = "nfs-server"
	protocolAliasNFSD             = "nfsd"
	protocolAliasNFSStatd         = "nfs-statd"
	protocolAliasNNTPs            = "nntps"
	protocolAliasNSM              = "nsm"
	protocolAliasOpenVPN          = "ovpn"
	protocolAliasOVS              = "ovs"
	protocolAliasOVSDB            = "ovsdb"
	protocolAliasOVSDBServer      = "ovsdb-server"
	protocolAliasPHPFPM           = "php-fpm"
	protocolAliasPOP3             = "pop3"
	protocolAliasPortmap          = "portmap"
	protocolAliasPortmapper       = "portmapper"
	protocolAliasPostgreSQL       = "postgresql"
	protocolAliasPrometheus       = "prom"
	protocolAliasRabbitMQ         = "rabbitmq"
	protocolAliasRPCMountd        = "rpc.mountd"
	protocolAliasRPCStatd         = "rpc.statd"
	protocolAliasRsyncd           = "rsyncd"
	protocolAliasSamba            = "samba"
	protocolAliasSpamAssassin     = "spamassassin"
	protocolAliasUniFiController  = "unifi-controller"
	protocolAliasUniFiNetwork     = "unifi-network"
	protocolAliasUPS              = "ups"
	protocolAliasUPSD             = "upsd"
	protocolAliasValkey           = "valkey"
	protocolAliasVarnishAdm       = "varnishadm"
)

// Result.Extra keys shared with consumers that interpret protocol identity.
const (
	ExtraKeyFingerprint       = "fingerprint"
	ExtraKeyGreeting          = "greeting"
	ExtraKeyHostname          = "hostname"
	ExtraKeyRole              = "role"
	ExtraKeyServer            = "server"
	ExtraKeyStatus            = "status"
	ExtraKeyVersionString     = "version_string"
	ExtraKeyContainer         = "container"
	ExtraKeyContainerStatus   = "container.status"
	ExtraKeyContainerHealth   = "container.health"
	ExtraKeyContainerRunning  = "container.running"
	ExtraKeyContainerRestarts = "container.restartcount"
	ExtraKeyContainerExitCode = "container.exitcode"
	ExtraKeyConnectedClients  = "connected_clients"
	// ExtraKeyBusyReason is the server's message in a busy verdict.
	ExtraKeyBusyReason = "busy_reason"
	// ExtraKeyErrorCode is the server's own error or reply code: a busy
	// verdict's MySQL number, SQLSTATE or Redis prefix, or Kafka's error code.
	ExtraKeyErrorCode        = "error_code"
	ExtraKeyDockerContainers = "containers"
	ExtraKeyDockerRunning    = "containers.running"
	ExtraKeyDockerPaused     = "containers.paused"
	ExtraKeyDockerStopped    = "containers.stopped"
	ExtraKeyDockerImages     = "images"
	ExtraKeyDockerWarnings   = "warnings"
	ExtraKeyDNSQuery         = "query"
	ExtraKeyDNSRCode         = "rcode"
	ExtraKeyDNSAnswers       = "answers"
	ExtraKeyDNSAddresses     = "addresses"
	ExtraKeyDNSQType         = "qtype"
	ExtraKeyDNSAuthoritative = "aa"
	ExtraKeyDNSAuthenticated = "ad"
	ExtraKeyDNSTruncated     = "tc"
	ExtraKeyDomain           = "domain"
	ExtraKeyDomainCount      = "domains"
	ExtraKeyDomainActive     = "domains.active"
	ExtraKeyDomainInactive   = "domains.inactive"
	ExtraKeyDomainState      = "domain.state"
	ExtraKeyDomainRunning    = "domain.running"
	ExtraKeyInode            = "inode"
	ExtraKeyKafkaAPICount    = "api_count"
	ExtraKeyKafkaProduceAPI  = "produce_api"
	ExtraKeyKafkaVoteAPI     = "vote_api"
	ExtraKeyLocalAddress     = "local_address"
	ExtraKeyMongoReadOnly    = "read_only"
	ExtraKeyMongoSetName     = "set_name"
	ExtraKeyNodeCPUs         = "node.cpus"
	ExtraKeyNodeMemoryMB     = "node.memory_mb"
	ExtraKeyPort             = "port"
	ExtraKeyState            = "state"
)

// DNSRCodeNoErrorName is the DNS response code name for a successful response.
const DNSRCodeNoErrorName = "NOERROR"

// LibvirtDomainState* constants are stable lower-case state names emitted in
// ExtraKeyDomainState.
const (
	LibvirtDomainStateRunning     = "running"
	LibvirtDomainStateBlocked     = "blocked"
	LibvirtDomainStatePaused      = "paused"
	LibvirtDomainStateShutdown    = "shutdown"
	LibvirtDomainStateShutoff     = "shutoff"
	LibvirtDomainStateCrashed     = "crashed"
	LibvirtDomainStatePMSuspended = "pmsuspended"
	LibvirtDomainStateNoState     = "nostate"
)

// Config.Params keys consumed by protocol probes.
const (
	ParamKeyAuthSource       = "auth_source"
	ParamKeyDBusBusName      = "bus_name"
	ParamKeyDBusInterface    = "dbus_interface"
	ParamKeyDBusObjectPath   = "object_path"
	ParamKeyDBusProbe        = "probe"
	ParamKeyDBusProperty     = "property"
	ParamKeyDBusRequireOwner = "require_owner"
	ParamKeyDomain           = "domain"
	ParamKeyMAC              = "mac"
	ParamKeyResolvconf       = "resolvconf"
	ParamKeyQType            = "qtype"
	ParamKeySMTPHelo         = "helo"
	ParamKeySMTPMailFrom     = "mail_from"
	ParamKeySMTPRecipient    = "recipient"
	ParamKeySMTPStartTLS     = "starttls"
	ParamKeyTransport        = "transport"
)

// ParamValueTrue is the string form used for true boolean values in Config.Params.
const ParamValueTrue = "true"

const (
	// TLSValueSummary is the user-facing list of accepted connection-check TLS values.
	TLSValueSummary = "a boolean or " + netutil.TLSModeSkipVerify
	// PostgresTLSValueSummary extends TLSValueSummary with the sslmode names
	// only the postgres protocol accepts.
	PostgresTLSValueSummary = TLSValueSummary + ", or a PostgreSQL sslmode (" +
		tlsDisable + "/" + tlsPrefer + "/" + tlsRequire + "/" + tlsVerifyCA + "/" + tlsVerifyFull + ")"
	// TLSScalarSummary is the user-facing scalar form accepted in YAML.
	TLSScalarSummary = "true/false/" + netutil.TLSModeSkipVerify
)

// Transport names accepted by protocol params that expose a network transport.
const (
	TransportTCP = "tcp"
	TransportUDP = "udp"
	// TransportSummary is the user-facing list of network transport names.
	TransportSummary = TransportUDP + " or " + TransportTCP
)

// Default protocol ports used when a check omits an explicit port.
const (
	defaultPortNone        = 0
	defaultPortAJP         = 8009
	defaultPortAMQP        = 5672
	defaultPortAsterisk    = 5038
	defaultPortCeph        = 3300
	defaultPortChrony      = 323
	defaultPortClamd       = 3310
	defaultPortCloudflared = 60123
	defaultPortFPM         = 9000
	defaultPortFTP         = 21
	defaultPortGlusterFS   = 24007
	defaultPortGuacd       = 4822
	defaultPortIMAP        = 143
	defaultPortInfluxDB    = 8086
	defaultPortIPP         = 631
	defaultPortKafka       = 9092
	defaultPortLDAP        = 389
	defaultPortLibvirt     = 16509
	defaultPortMemcached   = 11211
	defaultPortMongoDB     = 27017
	defaultPortMountd      = 20048
	defaultPortMQTT        = 1883
	defaultPortMySQL       = 3306
	defaultPortNebula      = 4242
	defaultPortNFS         = 2049
	defaultPortNNTP        = 119
	defaultPortNTP         = 123
	defaultPortNUT         = 3493
	defaultPortOpenVPN     = 1194
	defaultPortOpenVSwitch = 6640
	defaultPortPOP         = 110
	defaultPortPostgres    = 5432
	defaultPortPrometheus  = 9090
	defaultPortRDP         = 3389
	defaultPortRedis       = 6379
	defaultPortRPCBind     = 111
	defaultPortRsync       = 873
	defaultPortRspamd      = 11334
	defaultPortSieve       = 4190
	defaultPortSMB         = 445
	defaultPortSMTP        = 25
	defaultPortSpamd       = 783
	defaultPortSSH         = 22
	defaultPortStatd       = 662
	defaultPortSyncthing   = 8384
	defaultPortTFTP        = 69
	defaultPortUniFi       = 8443
	defaultPortVarnish     = 6082
)

// DefaultPortLibvirt is libvirt's plaintext TCP port.
const DefaultPortLibvirt = defaultPortLibvirt

const (
	networkTCP  = TransportTCP
	networkUDP  = TransportUDP
	networkUnix = netutil.NetworkUnix
	// networkUDP4 is UDP over IPv4 only, the family DHCP runs on.
	networkUDP4 = "udp4"
	// networkUnixgram is the datagram Unix-socket network. Only chronyd's command
	// socket needs it: it is SOCK_DGRAM, so the stream networkUnix cannot reach it.
	networkUnixgram = "unixgram"

	// Response limits keep service probes bounded against unexpected peers.
	maxProtocolLineBytes  = 64 * units.BytesPerKiB
	maxTextExchangeBytes  = units.BytesPerMiB
	maxHTTPProbeBody      = 64 * units.BytesPerKiB
	maxHTTPProbeLargeBody = units.BytesPerMiB
	maxHTTPProbeShortBody = 4 * units.BytesPerKiB

	httpHeaderContentType   = httpx.HeaderContentType
	httpHeaderServer        = httpx.HeaderServer
	httpHeaderSyncthingAuth = "X-Api-Key"

	// pgx's own sslmode names; the shared friendly spellings are netutil's.
	tlsDisable    = "disable"
	tlsRequire    = "require"
	tlsPrefer     = "prefer"
	tlsVerifyCA   = "verify-ca"
	tlsVerifyFull = "verify-full"
	// schemeHTTP and schemeHTTPS are the URL schemes an HTTP-based probe selects
	// by whether TLS is in use.
	schemeHTTP  = netutil.URLSchemeHTTP
	schemeHTTPS = netutil.URLSchemeHTTPS
	// extraGreeting is the Result.Extra key carrying a text-protocol server's
	// greeting/banner line (ftp, imap, pop, nntp, rsync, sieve, …).
	extraGreeting = ExtraKeyGreeting
	extraAddress  = "address"
	extraArch     = "arch"
	// extraAuthenticated marks protocols where optional auth was actually tested.
	extraAuthenticated = "authenticated"
	extraBanner        = "banner"
	extraBind          = "bind"
	extraBusID         = "bus_id"
	// extraCLIStatus is the Varnish CLI status code exposed by varnishadm.
	extraCLIStatus             = "cli_status"
	extraClientMAC             = "client_mac"
	extraConnack               = "connack"
	extraContentType           = "content_type"
	extraDatabases             = "databases"
	extraDHCPMessage           = "dhcp_message"
	extraEndpoint              = "endpoint"
	extraFixedAddress          = "fixed_address"
	extraHealth                = "health"
	extraImplementation        = "implementation"
	extraInterface             = "interface"
	extraLeap                  = "leap"
	extraLeaseExpires          = "lease_expires_at"
	extraLeaseFile             = "lease_file"
	extraLeaseSeconds          = "lease_seconds"
	extraLeaseSecondsRemaining = "lease_seconds_remaining"
	extraLibVersion            = "lib_version"
	extraLogin                 = "login"
	extraMessenger             = "messenger"
	extraMode                  = "mode"
	extraNegotiation           = "negotiation"
	extraOS                    = "os"
	extraOffsetSeconds         = "offset_seconds"
	extraOwner                 = "owner"
	extraOfferedIP             = "offered_ip"
	extraPool                  = "pool"
	extraProcessManager        = "process_manager"
	extraRC                    = "rc"
	extraReferenceID           = "reference_id"
	extraResult                = "result"
	extraRevision              = "revision"
	extraRootDelayMS           = "root_delay_ms"
	extraRootDispersionMS      = "root_dispersion_ms"
	extraRunning               = "running"
	extraSecurity              = "security"
	extraSelect                = "select"
	extraServerID              = "server_id"
	extraServerVer             = "server_version"
	extraSession               = "session_present"
	extraShareAccess           = "share_access"
	extraShares                = "shares"
	extraStratum               = "stratum"
	extraSubnetMask            = "subnet_mask"
	extraSysContact            = "sys_contact"
	extraSysLocation           = "sys_location"
	extraSysName               = "sys_name"
	extraSysUptimeSeconds      = "sys_uptime_seconds"
	extraTFTPError             = "tftp_error"
	extraTFTPErrorCode         = "tftp_error_code"
	extraUniqueName            = "unique_name"
	extraUPS                   = "ups"
	extraURI                   = "uri"
	extraUptime                = "uptime_seconds"
	extraUUID                  = "uuid"
	extraVersion               = "version"
	// extraProgram and extraRPCStatus are the Result.Extra keys of the
	// Sun-RPC probes (rpcbind, nfs, mountd, glusterfs): the queried program
	// number and the portmapper/RPC status.
	extraProgram   = "program"
	extraRPCStatus = "rpc_status"
	// extraPing is the Result.Extra key and respPong the expected reply body of
	// the ping/pong health probes (php-fpm, rspamd, spamd).
	extraPing = "ping"
	respPong  = "pong"
	// extraProtocol is the Result.Extra key carrying a negotiated protocol
	// version/dialect (ssh, smb, rsync, spamd, dhclient).
	extraProtocol = "protocol"
	// extraReply is the Result.Extra key carrying a probe's decoded reply token
	// (ajp cpong, openvpn/nebula reset, tftp op).
	extraReply = "reply"
	extraQuery = "query"
	// extraTransport is the Result.Extra key carrying the transport a probe used
	// (openvpn udp/tcp, libvirt connection mode).
	extraTransport = "transport"
	// extraSocket is the Result.Extra key carrying the unix socket path a probe
	// connected to (acpid, fail2ban, lvmpolld).
	extraSocket = "socket"
)

// D-Bus Result.Extra keys shared with config checks and Web UI readings.
const (
	ExtraKeyDBusAddress       = extraAddress
	ExtraKeyDBusBusID         = extraBusID
	ExtraKeyDBusBusName       = ParamKeyDBusBusName
	ExtraKeyDBusInterface     = ParamKeyDBusInterface
	ExtraKeyDBusObjectPath    = ParamKeyDBusObjectPath
	ExtraKeyDBusOwner         = extraOwner
	ExtraKeyDBusProbe         = ParamKeyDBusProbe
	ExtraKeyDBusProperty      = ParamKeyDBusProperty
	ExtraKeyDBusPropertyValue = "property_value"
	ExtraKeyDBusUniqueName    = extraUniqueName
	// ExtraKeyDBusActivatable marks a name the bus can start on demand that had
	// no owner when probed. The service is installed and reachable; it simply
	// has not been activated, which is not an outage.
	ExtraKeyDBusActivatable = "activatable"
)

// ExtraKeySocket is the Result.Extra key carrying the Unix socket path a probe used.
const ExtraKeySocket = extraSocket

// Numeric rendering shared by the probes that report measurements as Extra
// strings, so two probes reporting the same field render it identically.
const (
	formatFixed = 'f'
	formatBits  = 64
	msPerSecond = 1000
	// msPrecision keeps microsecond resolution in a millisecond field.
	msPrecision = 3
	// secondsPrecision keeps nanosecond resolution in a seconds field, the
	// resolution the time protocols measure an offset at.
	secondsPrecision = 9
)

// Vocabulary shared by the time protocols: NTP's leap indicator (RFC 5905) and
// chrony's leap_status use the same 0..3 encoding, so both probes report the
// same values under Result.Extra["leap"] and an expect: rule reads identically
// against either.
const (
	leapNameNone           = "none"
	leapNameAddSecond      = "add-second"
	leapNameDelSecond      = "del-second"
	leapNameUnsynchronized = "unsynchronized"
	leapNameUnknown        = "unknown"
	// primaryStratum is the lowest real stratum: a reference clock. Below it
	// (stratum 0) a source is not serving usable time.
	primaryStratum = 1
	// refIDBytes is the width of a reference identifier.
	refIDBytes = 4
)

// leapNames indexes the leap-indicator codes 0..3.
var leapNames = [...]string{leapNameNone, leapNameAddSecond, leapNameDelSecond, leapNameUnsynchronized}

// Config is the connection target for a protocol probe. Fields that do not apply
// to a protocol are ignored by it.
type Config struct {
	Host     string
	Port     int
	Socket   string // Unix socket path; when set, protocols dial it instead of host:port
	User     string
	Password string
	Database string
	Query    string // protocol-specific lookup target (e.g. the DNS name to resolve)
	TLS      string // "" / "false" (plaintext), "true", "skip-verify"
	// Interface, when set, is the network interface the probe must egress through
	// (Linux SO_BINDTODEVICE) — for multi-homed hosts. Empty means default routing.
	Interface string
	Params    map[string]string
}

// Result is what a successful probe observed.
type Result struct {
	Version string
	Extra   map[string]string
	// TargetHost and TargetPort report a dynamically selected peer, including
	// on errors (for example a DNS nameserver selected from resolv.conf).
	TargetHost string
	TargetPort int
	// Failure is a trustworthy negative protocol verdict. Unlike an I/O or
	// decoding error, it means the peer answered and rejected the requested
	// operation, so consumers can preserve Extra as structured evidence.
	Failure string
	// Busy marks a Failure in which the peer said it is alive but cannot serve
	// now (see Busy): saturated, loading or starting up. It is reported as a
	// failure and is never a reason for a lifecycle action.
	Busy bool
}

// Protocol describes and runs one registered connection probe. Values returned
// by Lookup or Prepare always route Probe through the common executor.
//
// Every implementation must honor cfg.Interface (egress binding via
// SO_BINDTODEVICE): stream probes construct a probeTarget or dial through
// BindDialer, packet listeners use bindListenConfig, and dhcp pins its link with
// IP_PKTINFO. When simplifying a probe with a Go
// module, preserve interface binding: a codec-only library is ideal (keep the
// existing dial, e.g. DNS with x/net/dnsmessage); a library that does its own
// I/O is only acceptable if it takes a custom dialer routed through BindDialer
// (e.g. NTP via beevik/ntp's Dialer callback). A library that dials internally
// with no such hook must not be adopted — keep the hand-rolled probe (e.g.
// DHCP). See the AGENTS.md "Domain pointers" bullet on protocol probes.
type Protocol interface {
	Name() string     // canonical type token, e.g. "mysql"
	DefaultPort() int // used when the config omits a port
	// RequiresUser reports whether a user is mandatory. Some protocols can
	// prove liveness from an unauthenticated greeting; others need a user.
	RequiresUser() bool
	Probe(ctx context.Context, cfg Config) (Result, error)
}

// ValidTLSValue reports whether value is a TLS mode the named protocol accepts:
// the shared spellings from netutil.ValidTLSValue, plus the sslmode names for
// postgres only. Any other protocol treats a non-empty unknown mode as TLS, so
// accepting "disable" there would silently turn on verified TLS.
func ValidTLSValue(protocol, value string) bool {
	if netutil.ValidTLSValue(value) {
		return true
	}
	if !isPostgresProtocol(protocol) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case tlsDisable, tlsRequire, tlsPrefer, tlsVerifyCA, tlsVerifyFull:
		return true
	default:
		return false
	}
}

// TLSValueSummaryFor returns the user-facing list of TLS values protocol
// accepts, matching ValidTLSValue.
func TLSValueSummaryFor(protocol string) string {
	if isPostgresProtocol(protocol) {
		return PostgresTLSValueSummary
	}
	return TLSValueSummary
}

// isPostgresProtocol reports whether name (canonical or alias) selects the
// postgres protocol, whose driver owns the sslmode vocabulary.
func isPostgresProtocol(name string) bool {
	protocol, ok := Lookup(name)
	return ok && protocol != nil && protocol.Name() == ProtocolNamePostgres
}

var errTextExchangeTooLong = fmt.Errorf("text exchange exceeds %d bytes", maxTextExchangeBytes)

// readCRLFLine reads one CRLF/LF-terminated line, trimmed — the line shape
// every text protocol probe (redis RESP, imap, nut, …) reads.
func readCRLFLine(br *bufio.Reader) (string, error) {
	s, err := readProtocolLine(br)
	return strings.TrimRight(s, protocolTrimCRLF), err
}

// readCRLFLineLenient accepts a final unterminated line when any bytes arrived.
// Framed protocols keep using readCRLFLine so truncation remains an error.
func readCRLFLineLenient(br *bufio.Reader) (string, error) {
	line, err := readProtocolLine(br)
	if line != "" {
		err = nil
	}
	return strings.TrimRight(line, protocolTrimCRLF), err
}

// readProtocolLine bounds a peer-controlled line before appending each fragment.
// Oversized input returns no partial line, so lenient banner readers also fail.
func readProtocolLine(br *bufio.Reader) (string, error) {
	var line []byte
	for {
		part, err := br.ReadSlice(protocolLineBreak)
		if len(part) > maxProtocolLineBytes-len(line) {
			return "", fmt.Errorf("protocol line exceeds %d bytes", maxProtocolLineBytes)
		}
		line = append(line, part...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return string(line), err
	}
}

// textLineReader hands a net/textproto reader one bounded line at a time, because
// textproto has no limit of its own, on one line or across the continuation lines
// of a reply. A line past the limit never reaches it: bufio's ReadLine would drop
// a read error that follows a partial line and return that line as complete.
type textLineReader struct {
	lines   *bufio.Reader
	pending string
	total   int
}

func (r *textLineReader) Read(p []byte) (int, error) {
	if r.pending == "" {
		line, err := readProtocolLine(r.lines)
		if line == "" {
			return 0, err
		}
		// A line cut before its terminator is not a reply: textproto would
		// take it for a complete one.
		if err != nil && !strings.HasSuffix(line, "\n") {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		if r.total += len(line); r.total > maxTextExchangeBytes {
			return 0, errTextExchangeTooLong
		}
		r.pending = line
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// readGreetingLine reads one CR/LF-terminated greeting line from a fresh reader
// over r, trimmed. It tolerates a read error as long as some data arrived — a
// server that sends its banner then closes without a final newline — returning
// the error only when nothing was read. For single-line greetings; a probe that
// reads more lines must keep its own bufio.Reader.
func readGreetingLine(r io.Reader) (string, error) {
	line, err := readCRLFLineLenient(bufio.NewReader(r))
	if err != nil {
		return "", fmt.Errorf("read greeting line: %w", err)
	}
	return line, nil
}

// randXID32 returns a random 32-bit transaction id for the RPC and DHCP probes.
func randXID32() uint32 {
	var b [xid32Bytes]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}

// fixedString renders v in fixed-point notation with prec decimals. The probes
// that publish measurements as Extra strings share it so the same field renders
// identically whichever probe produced it.
func fixedString(v float64, prec int) string {
	return strconv.FormatFloat(v, formatFixed, prec, formatBits)
}

// msString renders a duration in seconds as milliseconds, and secondsString a
// duration in seconds. The time protocols share both because they publish the
// same offset and root delay / dispersion keys.
func msString(seconds float64) string      { return fixedString(seconds*msPerSecond, msPrecision) }
func secondsString(seconds float64) string { return fixedString(seconds, secondsPrecision) }

// leapName renders a leap indicator code, or "unknown" for a code outside 0..3.
func leapName(code int) string {
	if code < 0 || code >= len(leapNames) {
		return leapNameUnknown
	}
	return leapNames[code]
}

// Synchronized reports whether a time source sample is disciplining the clock.
// A source that is up but not synchronized reports stratum 0 and a leap status
// saying so; both the chrony probe and the clock check judge it by this one
// rule so they cannot drift apart.
func Synchronized(stratum int, leap string) bool {
	return stratum >= primaryStratum && leap != leapNameUnsynchronized
}

// refIDLabel renders a reference identifier's four bytes as an ASCII refclock
// label (e.g. "GPS", "PPS"), or "" when they do not spell a printable one.
func refIDLabel(id uint32) string {
	var b [refIDBytes]byte
	binary.BigEndian.PutUint32(b[:], id)
	label := strings.TrimRight(string(b[:]), "\x00 ")
	if label == "" {
		return ""
	}
	for i := range len(label) {
		if label[i] < ' ' || label[i] > '~' {
			return ""
		}
	}
	return label
}

// queryVersion reads the server version with versionQuery, the probe tail
// shared by the SQL-backed protocols. The query opens the pool's connection,
// so answering it proves connect + auth in one round trip; any account may run
// it, so a failure is the server's, not a missing privilege. A server that
// answers it is saturated or not ready yet is a busy verdict, not an error.
func queryVersion(ctx context.Context, db *sql.DB, versionQuery string) (Result, error) {
	var version string
	if err := db.QueryRowContext(ctx, versionQuery).Scan(&version); err != nil {
		if busy, ok := AsBusy(err); ok {
			return busyResult(Result{}, busy), nil
		}
		return Result{}, fmt.Errorf("query: %w", err)
	}
	return Result{Version: version}, nil
}

// hostPortDefaults returns cfg's host and port with the probe defaults applied:
// DefaultHost when the host is empty, defaultPort when the port is zero.
func (cfg Config) hostPortDefaults(defaultPort int) (string, int) {
	host := cfg.Host
	if host == "" {
		host = DefaultHost
	}
	port := cfg.Port
	if port == 0 {
		port = defaultPort
	}
	return host, port
}
