package checks

import (
	"sermo/internal/conn"
	"sermo/internal/netutil"
	"sermo/internal/servicemgr"
)

// Check-entry YAML keys shared by builders, validators and web readers. These
// names are part of Sermo's public configuration surface.
const (
	CheckKeyAbsentOK              = "absent_ok"
	CheckKeyAbsentValue           = "absent_value"
	CheckKeyAnalyze               = "analyze"
	CheckKeyAllow                 = "allow"
	CheckKeyArray                 = "array"
	CheckKeyBands                 = "bands"
	CheckKeyLogicalVolume         = "logical_volume"
	CheckKeyVolumeGroup           = "volume_group"
	CheckKeyAuthSource            = "auth_source"
	CheckKeyBackend               = "backend"
	CheckKeyBinary                = "binary"
	CheckKeyBricks                = "bricks"
	CheckKeyBody                  = "body"
	CheckKeyDBusBusName           = conn.ParamKeyDBusBusName
	CheckKeyDBusInterface         = conn.ParamKeyDBusInterface
	CheckKeyDBusObjectPath        = conn.ParamKeyDBusObjectPath
	CheckKeyDBusProbe             = conn.ParamKeyDBusProbe
	CheckKeyDBusProperty          = conn.ParamKeyDBusProperty
	CheckKeyDBusRequireOwner      = conn.ParamKeyDBusRequireOwner
	CheckKeyCertExpiresInDays     = "cert_expires_in_days"
	CheckKeyCertOnAlgorithmChange = "cert_on_algorithm_change"
	CheckKeyCertOnChange          = "cert_on_change"
	CheckKeyCertOnIssuerChange    = "cert_on_issuer_change"
	CheckKeyCertVerify            = "cert_verify"
	CheckKeyChange                = "change"
	CheckKeyChangeLevel           = "change_level"
	CheckKeyChip                  = "chip"
	CheckKeyClass                 = "class"
	CheckKeyColumn                = "column"
	CheckKeyCollection            = "collection"
	CheckKeyCommand               = "command"
	CheckKeyConnectTimeout        = "connect_timeout"
	CheckKeyContainer             = "container"
	CheckKeyCount                 = "count"
	CheckKeyCounters              = "counters"
	CheckKeyDatabase              = "database"
	CheckKeyConnection            = "connection"
	CheckKeyBehind                = "behind"
	CheckKeyPendingBytes          = "pending_bytes"
	CheckKeySourceDefaultsFile    = "source_defaults_file"
	CheckKeyDefault               = "default"
	CheckKeyDelta                 = "delta"
	CheckKeyDescendants           = "descendants"
	CheckKeyDevice                = "device"
	CheckKeyDomain                = "domain"
	CheckKeyEngine                = "engine"
	CheckKeyExpect                = "expect"
	CheckKeyExpectBody            = "expect_body"
	CheckKeyExpectExit            = "expect_exit"
	CheckKeyExpectJSON            = "expect_json"
	CheckKeyExpectLatency         = "expect_latency"
	CheckKeyExpectStatus          = "expect_status"
	CheckKeyExpectStderr          = "expect_stderr"
	CheckKeyExpectStdout          = "expect_stdout"
	CheckKeyExe                   = "exe"
	CheckKeyCmd                   = "cmd"
	CheckKeyExeAny                = "exe_any"
	CheckKeyExeDir                = "exe_dir"
	CheckKeyExistence             = "existence"
	CheckKeyExpiresInDays         = "expires_in_days"
	CheckKeyExport                = "export"
	CheckKeyFamily                = "family"
	CheckKeyFilter                = "filter"
	CheckKeyFollowRedirects       = "follow_redirects"
	CheckKeyFor                   = "for"
	CheckKeyFrom                  = "from"
	CheckKeyFSType                = "fstype"
	CheckKeyGone                  = "gone"
	CheckKeyGrowBy                = "grow_by"
	CheckKeyGroup                 = "group"
	CheckKeyHeaders               = "headers"
	CheckKeyHelo                  = conn.ParamKeySMTPHelo
	CheckKeyHost                  = "host"
	CheckKeyHTTP3                 = "http3"
	CheckKeyID                    = "id"
	CheckKeyIfExists              = "if_exists"
	CheckKeyIgnore                = "ignore"
	CheckKeyIncludeHidden         = "include_hidden"
	CheckKeyIdleFor               = "idle_for"
	CheckKeyInterface             = "interface"
	CheckKeyInterfaceMatch        = "interface_match"
	CheckKeyJSON                  = "json"
	CheckKeyLabel                 = "label"
	CheckKeyLanguage              = "language"
	CheckKeyLeaseFile             = "lease_file"
	CheckKeyLevels                = "levels"
	CheckKeyMAC                   = "mac"
	CheckKeyMailFrom              = conn.ParamKeySMTPMailFrom
	CheckKeyMatch                 = "match"
	CheckKeyMax                   = "max"
	CheckKeyMinAge                = "min_age"
	CheckKeyMaxIncrease           = "max_increase"
	CheckKeyMaxOffset             = "max_offset"
	CheckKeyMaxRootDispersion     = "max_root_dispersion"
	CheckKeyMaxStratum            = "max_stratum"
	CheckKeyMaxHealEntries        = "max_heal_entries"
	CheckKeyMaxSplitBrainEntries  = "max_split_brain_entries"
	CheckKeyMethod                = "method"
	CheckKeyMetric                = "metric"
	CheckKeyMultiplexer           = "multiplexer"
	CheckKeyMinRules              = "min_rules"
	CheckKeyMounted               = "mounted"
	CheckKeyReadOnly              = "read_only"
	CheckKeyName                  = "name"
	CheckKeyNonEmpty              = "non_empty"
	CheckKeyOf                    = "of"
	CheckKeyOn                    = "on"
	CheckKeyOnAlgorithmChange     = "on_algorithm_change"
	CheckKeyOnChange              = "on_change"
	CheckKeyOnIssuerChange        = "on_issuer_change"
	CheckKeyOnVersionChange       = "on_version_change"
	CheckKeyOp                    = "op"
	CheckKeyOK                    = "ok"
	CheckKeyOptional              = "optional"
	CheckKeyOptions               = "options"
	CheckKeyOrg                   = "org"
	CheckKeyOrigin                = "origin"
	CheckKeyOwner                 = "owner"
	CheckKeyOlderThan             = "older_than"
	CheckKeyPath                  = "path"
	CheckKeyResolvedPath          = "resolved_path"
	CheckKeyNetwork               = "network"
	CheckKeyPaths                 = "paths"
	CheckKeyPassword              = "password"
	CheckKeyPerCPU                = "per_cpu"
	CheckKeyPermissions           = "permissions"
	CheckKeyChecksum              = "checksum"
	CheckKeyPeers                 = "peers"
	CheckKeyPipeline              = "pipeline"
	CheckKeyPort                  = "port"
	CheckKeyPorts                 = "ports"
	CheckKeyProtectedProcesses    = "protected_processes"
	CheckKeyProxy                 = "proxy"
	CheckKeyQuery                 = "query"
	CheckKeyQuick                 = "quick"
	CheckKeyRecursive             = "recursive"
	CheckKeyRecipient             = conn.ParamKeySMTPRecipient
	CheckKeyRegex                 = "regex"
	CheckKeyReports               = "reports"
	CheckKeyResolvconf            = "resolvconf"
	CheckKeyQType                 = "qtype"
	CheckKeyResource              = "resource"
	CheckKeyResult                = "result"
	CheckKeyRequires              = "requires"
	CheckKeyRules                 = "rules"
	CheckKeyScope                 = "scope"
	CheckKeyServerName            = "server_name"
	CheckKeyServers               = "servers"
	CheckKeySerialNumber          = "serial_number"
	CheckKeySeverity              = "severity"
	CheckKeySkipWhenChanged       = "skip_when_changed"
	CheckKeySkipWhenIdle          = servicemgr.KeySkipWhenIdle
	CheckKeySLA                   = "sla"
	CheckKeySize                  = "size"
	CheckKeySocket                = "socket"
	CheckKeySSHDExe               = "sshd_exe"
	CheckKeySource                = "source"
	CheckKeyState                 = "state"
	CheckKeySysfsChanges          = "sysfs_changes"
	CheckKeyStatusPath            = "status_path"
	CheckKeyStartTLS              = conn.ParamKeySMTPStartTLS
	CheckKeyStream                = "stream"
	CheckKeySummary               = "summary"
	CheckKeySelfHeal              = "self_heal"
	CheckKeySubprotocol           = "subprotocol"
	CheckKeyThreshold             = "threshold"
	CheckKeyTimeout               = "timeout"
	CheckKeyTLS                   = "tls"
	CheckKeyToken                 = "token"
	CheckKeyTransport             = "transport"
	CheckKeyTrim                  = "trim"
	CheckKeyType                  = "type"
	CheckKeyUnit                  = "unit"
	CheckKeyURL                   = "url"
	CheckKeyUser                  = "user"
	CheckKeyUPS                   = "ups"
	CheckKeyValue                 = "value"
	CheckKeyVerify                = "verify"
	CheckKeyVersionMatch          = "version_match"
	CheckKeyVolumes               = "volumes"
	CheckKeyWithin                = "within"
)

// LevelField suffixes classify storage-style threshold fields by value form.
const (
	LevelFieldSuffixBytes = "_bytes"
	LevelFieldSuffixPct   = "_pct"
)

// CommandDefaultExpectedExit is the implicit successful command exit code.
const CommandDefaultExpectedExit = 0

// ports check expect/match values.
const (
	PortStateOpen   = "open"
	PortStateClosed = "closed"
	PortExpectAny   = "any"
	PortMatchAll    = "all"
	PortMatchAny    = "any"
	PortMatchNone   = "none"
	// PortExpectSummary is the user-facing list of ports expect values.
	PortExpectSummary = PortStateOpen + ", " + PortStateClosed + " or " + PortExpectAny
	// PortMatchSummary is the user-facing list of ports match values.
	PortMatchSummary = PortMatchAll + ", " + PortMatchAny + " or " + PortMatchNone
)

// count check entry-kind values.
const (
	CountKindAny     = "any"
	CountKindFile    = "file"
	CountKindDir     = "dir"
	CountKindSymlink = "symlink"
	// CountKindSummary is the user-facing list of count entry-kind values.
	CountKindSummary = CountKindAny + ", " + CountKindFile + ", " + CountKindDir + " or " + CountKindSymlink
)

// version_match mapping keys.
const (
	VersionMatchKeyContains = "contains"
	VersionMatchKeyExcludes = "excludes"
	VersionMatchKeyRegex    = "regex"
	// VersionMatchKeySummary is the user-facing list of version_match keys.
	VersionMatchKeySummary = VersionMatchKeyContains + ", " + VersionMatchKeyExcludes + " or " + VersionMatchKeyRegex
)

// interface_match values.
const (
	InterfaceMatchAny = "any"
	InterfaceMatchAll = "all"
	// InterfaceMatchSummary is the user-facing list of interface_match modes.
	InterfaceMatchSummary = InterfaceMatchAny + " or " + InterfaceMatchAll
)

// URL schemes accepted by checks.
const (
	URLSchemeHTTP    = netutil.URLSchemeHTTP
	URLSchemeHTTPS   = netutil.URLSchemeHTTPS
	URLSchemeWS      = "ws"
	URLSchemeWSS     = "wss"
	URLSchemeSOCKS5  = "socks5"
	URLSchemeSOCKS5H = "socks5h"
	// WebsocketURLSchemeSummary is the user-facing list of accepted websocket URL schemes.
	WebsocketURLSchemeSummary = URLSchemeWS + ", " + URLSchemeWSS + ", " + URLSchemeHTTP + " or " + URLSchemeHTTPS
)
