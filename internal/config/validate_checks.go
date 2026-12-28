package config

import (
	"encoding/json"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/conn"
	"sermo/internal/mounts"
	"sermo/internal/netutil"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
	"sermo/internal/severity"
)

const portSpecRequiredMessage = `is required (e.g. "80,443,1024-4000")`

// validateStorageFields validates a storage check's fields at prefix (the dotted path
// to the fields container, e.g. "watches.storage-root.check" or "checks.root").
// Shared by host watches and service checks. A storage check verifies space/inodes
// and/or whether the path is mounted, so at least one of the two must be present.
func validateStorageFields(prefix string, fields map[string]any, add addFunc) {
	requireCheckField(prefix, checks.CheckKeyPath, "a storage check", fields, add)
	validateStringFields(prefix, fields, add, checks.CheckKeyPath)
	preds := validatePresentThresholds(prefix, fields, checks.StoragePredFields, add)
	hasMount := validateMountConditions(prefix, fields, add)
	if preds == 0 && !hasMount {
		add("%s requires a space/inode predicate (used_pct/free_pct/used_bytes/free_bytes/inodes_*) and/or a mount condition (mounted)", prefix)
	}
}

// validateMountConditions validates the optional mount predicate of a storage
// check and reports whether it was present.
func validateMountConditions(prefix string, fields map[string]any, add addFunc) bool {
	active := false
	if v, present := fields[checks.CheckKeyMounted]; present {
		active = true
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, prefix+"."+checks.CheckKeyMounted)
		}
	}
	if v, present := fields[checks.CheckKeyReadOnly]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, prefix+"."+checks.CheckKeyReadOnly)
		}
		if mounted, _ := fields[checks.CheckKeyMounted].(bool); !mounted {
			add("%s.%s requires %s: true", prefix, checks.CheckKeyReadOnly, checks.CheckKeyMounted)
		}
	}
	for _, field := range []string{checks.CheckKeyFSType, checks.CheckKeyDevice, checks.CheckKeyOptions} {
		if _, present := fields[field]; present {
			add("%s.%s is not supported for a storage check; use mounted to verify the mount point", prefix, field)
		}
	}
	return active
}

// validateOpNumeric validates an already-extracted {op, value} threshold map (a
// storage-style comparison op and a numeric value) at the dotted label. It is the
// shared core of every delta/threshold/predicate check.
func validateOpNumeric(label string, m map[string]any, add addFunc) {
	if _, _, err := checks.ParsePredicate(label, m); err != nil {
		for detail := range strings.SplitSeq(err.Error(), "\n") {
			add("%s", detail)
		}
	}
}

// validatePresentThresholds delegates the grammar to the runtime predicate
// parser and counts present fields even when their values are invalid.
func validatePresentThresholds(prefix string, fieldsMap map[string]any, fields []string, add addFunc) int {
	preds := 0
	for _, field := range fields {
		raw, present := fieldsMap[field]
		if !present {
			continue
		}
		preds++
		if _, _, err := checks.ParsePredicate(field, raw); err != nil {
			for detail := range strings.SplitSeq(err.Error(), "\n") {
				add("%s.%s", prefix, detail)
			}
		}
	}
	return preds
}

// validateThresholdPreds validates a check whose body is a set of named threshold
// predicates (each {op, value}), requiring at least one of fields to be present.
// Shared by fds, conntrack and load.
func validateThresholdPreds(prefix string, fieldsMap map[string]any, fields []string, add addFunc) {
	if validatePresentThresholds(prefix, fieldsMap, fields, add) == 0 {
		add("%s requires at least one of %s", prefix, strings.Join(fields, "/"))
	}
}

// validateEdacFields validates the optional ce and ue predicates of an edac check;
// without any it alerts on every uncorrectable error.
func validateEdacFields(prefix string, fields map[string]any, add addFunc) {
	validatePresentThresholds(prefix, fields, checks.EdacPredFields, add)
}

// validateOomFields validates the optional delta {op, value} of an oom or
// coredump check (the default fires on any kill or dump, so a bare check is
// valid).
func validateOomFields(prefix string, fields map[string]any, add addFunc) {
	delta, present := fields[checks.CheckKeyDelta]
	if !present {
		return
	}
	m, ok := delta.(map[string]any)
	if !ok {
		add("%s.delta must be a mapping {op, value}", prefix)
		return
	}
	validateOpNumeric(prefix+"."+checks.CheckKeyDelta, m, add)
}

// validateCheckGate validates a check's interdependency fields: `requires` is a
// list of other check names in the same section (a check may not require itself or
// an unknown check), `skip_when_changed` is a list of file paths and
// `skip_when_idle` a list of systemd services. Only the daemon cycle applies the
// first two, so preflight refuses them rather than ignore them.
func validateCheckGate(section, name string, entry, entries map[string]any, add addFunc) {
	const preflightFormat = "%s.%s is not supported on a preflight check: each one runs before every operation; remove it"
	path := section + "." + name
	preflight := section == sectionPreflight
	if v, present := entry[keyRequires]; present && preflight {
		add(preflightFormat, path, keyRequires)
	} else if present {
		reqs, ok := gateStrings(v)
		if !ok {
			add("%s.requires must be a check name or a list of check names", path)
		}
		for _, dep := range reqs {
			if dep == name {
				add("%s.requires cannot reference itself", path)
			} else if _, ok := entries[dep]; !ok {
				add("%s.requires references unknown check %q", path, dep)
			}
		}
	}
	// The periodic copy of preflight.config runs in the cycle and does apply this one.
	if v, present := entry[checks.CheckKeySkipWhenChanged]; present && preflight && name != ServiceMonitorKeyConfig {
		add(preflightFormat, path, checks.CheckKeySkipWhenChanged)
	} else if present {
		if _, ok := gateStrings(v); !ok {
			add("%s.skip_when_changed must be a file path or a list of file paths", path)
		}
	}
	validateSkipWhenIdle(path, entry, add)
}

// validateWatchSkipWhenIdle validates `skip_when_idle` on a watch's check. File,
// process-scan, process policy, unowned-process and db_queries watches run their
// own state machines (internal/app/watch_build.go), not one built probe, so the
// key could not take effect there and is refused rather than ignored.
func validateWatchSkipWhenIdle(path string, check map[string]any, add addFunc) {
	if _, present := check[checks.CheckKeySkipWhenIdle]; !present {
		return
	}
	switch typ := cfgval.String(check[checks.CheckKeyType]); {
	case typ == checks.CheckTypeFile, typ == checks.CheckTypeProcessPolicy,
		typ == checks.CheckTypeUnownedProcesses, typ == checks.CheckTypeDBQueries,
		typ == checks.CheckTypeProcess && !checks.ProcessStateWatch(check):
		add("%s.%s is not supported on a %s watch, which does not run a single probe", path, checks.CheckKeySkipWhenIdle, typ)
		return
	}
	validateSkipWhenIdle(path, check, add)
}

// validateSkipWhenIdle validates a check's `skip_when_idle`: the systemd services
// whose wait for their socket, timer or path unit leaves the probe unrun. Unlike
// `requires`, it also applies to a watch's check, so watches call it directly.
func validateSkipWhenIdle(path string, entry map[string]any, add addFunc) {
	v, present := entry[checks.CheckKeySkipWhenIdle]
	if !present {
		return
	}
	units, ok := gateStrings(v)
	if !ok || len(units) == 0 {
		add("%s.%s must be a systemd service name or a list of them", path, checks.CheckKeySkipWhenIdle)
		return
	}
	for _, unit := range units {
		if !servicemgr.ValidIdleUnit(unit) {
			add("%s.%s unit %q must be one systemd service name; its socket, timer or path unit is the trigger, not the idle service", path, checks.CheckKeySkipWhenIdle, unit)
		}
	}
}

// gateStrings accepts a scalar string or a list of strings, returning the values
// and whether the shape is valid.
func gateStrings(v any) ([]string, bool) {
	list, err := cfgval.StrictStringList(v)
	return list, err == nil
}

// validateHTTPFields validates an http check at prefix: a required url, and the
// optional request (method/headers/body/json) and response-assertion fields
// (expect_body/expect_json) shapes.
func validateHTTPFields(prefix string, fields map[string]any, add addFunc) {
	requireCheckField(prefix, checks.CheckKeyURL, "an http check", fields, add)
	if v, present := fields[checks.CheckKeyMethod]; present {
		if _, warn := checks.ParseHTTPMethod(v); warn != "" {
			add("%s.%s", prefix, warn)
		}
	}
	validateHTTPTransport(prefix, fields, add)
	validateHTTPRequest(prefix, fields, add)
	validateHTTPExpectations(prefix, fields, add)
	if checks.HasHTTPCertOptions(fields) && declaresPlainURL(fields) {
		add("%s cert_* options require an https url", prefix)
	}
	validateCertOptions(prefix, fields, checks.CheckKeyCertExpiresInDays,
		[]string{checks.CheckKeyCertOnAlgorithmChange, checks.CheckKeyCertOnIssuerChange, checks.CheckKeyCertOnChange, checks.CheckKeyCertVerify}, add)
}

func validateHTTPTransport(prefix string, fields map[string]any, add addFunc) {
	if v, present := fields[checks.CheckKeyHTTP3]; present {
		if h3, ok := v.(bool); !ok {
			add(validationBooleanFormat, prefix+"."+checks.CheckKeyHTTP3)
		} else if h3 {
			// HTTP/3 runs over QUIC (TLS-only) and cannot use an HTTP proxy.
			if declaresPlainURL(fields) {
				add("%s.http3 requires an https url", prefix)
			}
			if cfgval.String(fields[checks.CheckKeyProxy]) != "" {
				add("%s.http3 and proxy are mutually exclusive", prefix)
			}
		}
	}
	if v, present := fields[checks.CheckKeyFollowRedirects]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, prefix+"."+checks.CheckKeyFollowRedirects)
		}
	}
	if p := cfgval.String(fields[checks.CheckKeyProxy]); p != "" {
		u, err := url.Parse(p)
		if err != nil || u.Host == "" {
			add("%s.proxy %q is not a valid URL", prefix, p)
		} else if !checks.IsHTTPProxyScheme(u.Scheme) {
			add("%s.proxy scheme must be %s", prefix, checks.HTTPProxySchemeList)
		}
	}
}

// declaresPlainURL reports a url that is present and not https; a missing url is
// reported on its own.
func declaresPlainURL(fields map[string]any) bool {
	raw := cfgval.String(fields[checks.CheckKeyURL])
	if raw == "" {
		return false
	}
	if parsed, err := url.Parse(raw); err == nil {
		return parsed.Scheme != checks.URLSchemeHTTPS
	}
	return true
}

func validateHTTPRequest(prefix string, fields map[string]any, add addFunc) {
	if v, present := fields[checks.CheckKeyBody]; present {
		if _, ok := v.(string); !ok {
			add("%s.body must be a string", prefix)
		}
	}
	if j, hasJSON := fields[checks.CheckKeyJSON]; hasJSON && j != nil {
		if _, hasBody := fields[checks.CheckKeyBody]; hasBody {
			add("%s.body and json are mutually exclusive", prefix)
		}
	}
	validateHeadersField(prefix, fields, add)
}

func validateHeadersField(prefix string, fields map[string]any, add addFunc) {
	if v, present := fields[checks.CheckKeyHeaders]; present {
		if _, ok := v.(map[string]any); !ok {
			add("%s.headers must be a mapping", prefix)
		}
	}
}

func validateHTTPExpectations(prefix string, fields map[string]any, add addFunc) {
	if v, present := fields[checks.CheckKeyExpectBody]; present {
		if m, ok := v.(map[string]any); ok {
			validateOpValue(prefix, checks.CheckKeyExpectBody, m, add)
		} else {
			add("%s.expect_body must be an {op, value} mapping", prefix)
		}
	}
	if m, ok := fields[checks.CheckKeyExpectStatus].(map[string]any); ok {
		validateOpValue(prefix, checks.CheckKeyExpectStatus, m, add)
	} else if err := checks.ValidateHTTPStatus(fields[checks.CheckKeyExpectStatus]); err != nil {
		add("%s: %v", prefix, err)
	}
	validateExpectLatency(prefix, fields, add)
	validateJSONExpectations(prefix, fields, add)
}

// validateJSONExpectations validates expect_json (JSON path -> value or {op,
// value}), shared by the http and command checks.
func validateJSONExpectations(prefix string, fields map[string]any, add addFunc) {
	value, present := fields[checks.CheckKeyExpectJSON]
	if !present {
		return
	}
	m, ok := value.(map[string]any)
	if !ok {
		add("%s.expect_json must be a mapping", prefix)
		return
	}
	for _, path := range slices.Sorted(maps.Keys(m)) {
		if _, err := checks.ParseJSONPath(path); err != nil {
			add("%s.%s: %v", prefix, checks.CheckKeyExpectJSON, err)
			continue
		}
		cond, ok := m[path].(map[string]any)
		if !ok {
			continue
		}
		if _, _, err := checks.ParseAssertion(cond, prefix+"."+checks.CheckKeyExpectJSON+"."+path, cfgval.CompareOpEqual, false); err != nil {
			add("%s", err)
		}
	}
}

// validateOutputExpectation validates an expect_stdout/expect_stderr field, shared
// by the command check and watch hooks: a string substring, an {op, value}
// comparison with a valid operator, or absent. Any other shape is rejected.
func validateOutputExpectation(prefix, field string, v any, add addFunc) {
	switch t := v.(type) {
	case nil, string:
		// absent or a substring expectation — always valid
	case map[string]any:
		validateOpValue(prefix, field, t, add)
	default:
		add("%s.%s must be a string substring or an {op, value} mapping", prefix, field)
	}
}

func validateVersionMatcherField(prefix string, v any, add addFunc) {
	if v == nil {
		return
	}
	if _, warn := checks.ParseVersionMatcher(v); warn != "" {
		add("%s.version_match %s", prefix, warn)
	}
}

func validateCommandFields(path string, entry map[string]any, validateAnalyzeFields bool, add addFunc) {
	validateCheckArgv(path, entry[checks.CheckKeyCommand], add)
	validateCommandUser(path, entry, add)
	validateCommandExpectations(path, entry, add)
	if v, present := entry[checks.CheckKeyOnChange]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, path+"."+checks.CheckKeyOnChange)
		}
	}
	validateVersionMatcherField(path, entry[checks.CheckKeyVersionMatch], add)
	validateJSONExpectations(path, entry, add)
	validateMaxIncrease(path, entry, checks.ParseJSONPath, add)
	if validateAnalyzeFields {
		validateParsedCommandFields(path, checks.ValidateAnalyzer(entry), add)
	}
	validateParsedCommandFields(path, checks.ValidateCommandExports(entry), add)
	validateParsedCommandFields(path, checks.ValidateCommandIfExists(entry), add)
}

// validateCheckArgv validates a check's command: a non-empty list of strings.
func validateCheckArgv(path string, value any, add addFunc) {
	if cfgval.IsNonEmptyStringArray(value) {
		return
	}
	if argv, ok := value.([]any); ok && len(argv) > 0 {
		add("%s command entries must be non-empty strings; quote a value YAML reads as a number or boolean", path)
		return
	}
	add("%s command must be an array, not a shell string", path)
}

func validateExpectExit(path string, entry map[string]any, add addFunc) {
	if v, present := entry[checks.CheckKeyExpectExit]; present {
		if _, ok := cfgval.IntList(v); !ok {
			add("%s expect_exit must be an integer or a non-empty list of integers", path)
		}
	}
}

func validateCommandExpectations(path string, entry map[string]any, add addFunc) {
	validateExpectExit(path, entry, add)
	validateOutputExpectation(path, checks.CheckKeyExpectStdout, entry[checks.CheckKeyExpectStdout], add)
	validateOutputExpectation(path, checks.CheckKeyExpectStderr, entry[checks.CheckKeyExpectStderr], add)
}

// validateOpValue validates an {op, value} comparison mapping (shared by the
// http response comparisons): op must be a known comparison operator, and value
// must be numeric for ordering ops and a valid regexp for =~.
func validateOpValue(prefix, label string, m map[string]any, add addFunc) {
	if _, _, err := checks.ParseAssertion(m, prefix+"."+label, "", false); err != nil {
		add("%s", err)
	}
}

// validatePortsFields validates a ports check at prefix: a parseable `ports` spec
// (list + ranges) and the enumerated expect/match values.
func validatePortsFields(prefix string, fields map[string]any, add addFunc) {
	if err := validatePortSpec(cfgval.String(fields[checks.CheckKeyPorts])); err != "" {
		add("%s.ports %s", prefix, err)
	}
	if v := cfgval.String(fields[checks.CheckKeyExpect]); v != "" && v != checks.PortStateOpen && v != checks.PortStateClosed && v != checks.PortExpectAny {
		add("%s.expect must be %s", prefix, checks.PortExpectSummary)
	}
	if v := cfgval.String(fields[checks.CheckKeyMatch]); v != "" && v != checks.PortMatchAll && v != checks.PortMatchAny && v != checks.PortMatchNone {
		add("%s.match must be %s", prefix, checks.PortMatchSummary)
	}
	if v, present := fields[checks.CheckKeyOnChange]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, prefix+"."+checks.CheckKeyOnChange)
		}
	}
	if v, present := fields[checks.CheckKeyConnectTimeout]; present && !isPositiveDuration(cfgval.String(v)) {
		add("%s.connect_timeout must be a valid positive duration", prefix)
	}
}

// validateClockFields validates a clock drift check: a time source with the
// target it needs, a positive max_offset threshold, and optional quality
// ceilings. source: ntp (the default) queries the listed remote servers;
// source: chrony reads the local daemon addressed by host/port or socket.
func validateClockFields(prefix string, fields map[string]any, add addFunc) {
	switch source := cfgval.String(fields[checks.CheckKeySource]); source {
	case "", checks.ClockSourceNTP:
		servers, err := cfgval.StrictStringList(fields[checks.CheckKeyServers])
		if err != nil || len(servers) == 0 {
			add("%s.servers must be a non-empty string or list of strings", prefix)
		}
		if _, present := fields[checks.CheckKeySocket]; present {
			add("%s.socket is only valid with source: %s; source: %s queries the remote servers",
				prefix, checks.ClockSourceChrony, checks.ClockSourceNTP)
		}
	case checks.ClockSourceChrony:
		if _, present := fields[checks.CheckKeyServers]; present {
			add("%s.servers is only valid with source: %s; source: %s reads the local chronyd addressed by host/port or socket",
				prefix, checks.ClockSourceNTP, checks.ClockSourceChrony)
		}
	default:
		add("%s.source %q must be %s", prefix, source, checks.ClockSourceSummary)
	}
	if !isPositiveDuration(cfgval.String(fields[checks.CheckKeyMaxOffset])) {
		add("%s.max_offset must be a valid positive duration", prefix)
	}
	if raw, present := fields[checks.CheckKeyMaxStratum]; present {
		n, ok := cfgval.Int(raw)
		if !ok || n < checks.ClockMinStratum || n > checks.ClockMaxStratum {
			add("%s.max_stratum must be an integer in %d..%d", prefix, checks.ClockMinStratum, checks.ClockMaxStratum)
		}
	}
	if raw, present := fields[checks.CheckKeyMaxRootDispersion]; present && !isPositiveDuration(cfgval.String(raw)) {
		add("%s.max_root_dispersion must be a valid positive duration", prefix)
	}
}

// validatePortSpec returns "" when spec is a valid comma-separated list of ports
// and inclusive ranges (e.g. "80,443,1024-4000"), else a short reason.
func validatePortSpec(spec string) string {
	if strings.TrimSpace(spec) == "" {
		return portSpecRequiredMessage
	}
	if _, err := checks.ParsePortSpec(spec); err != nil {
		msg := strings.TrimPrefix(err.Error(), "port ")
		switch {
		case strings.HasPrefix(msg, "invalid port range "):
			return "has an invalid range " + strings.TrimPrefix(msg, "invalid port range ")
		case strings.HasPrefix(msg, "invalid port "):
			return "has an invalid port " + strings.TrimPrefix(msg, "invalid port ")
		}
		if msg == "no ports specified" {
			return portSpecRequiredMessage
		}
		return msg
	}
	return ""
}

// validateLoadFields validates a load check at prefix: an optional boolean
// per_cpu and at least one load1/load5/load15 threshold.
func validateLoadFields(prefix string, fields map[string]any, add addFunc) {
	if v, present := fields[checks.CheckKeyPerCPU]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, prefix+"."+checks.CheckKeyPerCPU)
		}
	}
	validateThresholdPreds(prefix, fields, checks.LoadPredFields, add)
}

// validateHdparmFields validates an hdparm check: a required device and at least
// one of the read/cached {op, value} throughput predicates.
func validateHdparmFields(prefix string, fields map[string]any, add addFunc) {
	requireCheckField(prefix, checks.CheckKeyDevice, "an hdparm check", fields, add)
	validateStringFields(prefix, fields, add, checks.CheckKeyDevice)
	if validatePresentThresholds(prefix, fields, checks.HdparmPredFields, add) == 0 {
		add("%s requires at least one of %s {op, value}", prefix, strings.Join(checks.HdparmPredFields, "/"))
	}
}

// validateSmartFields validates a smart check: a required device and any of the
// optional {op, value} attribute predicates (without one, it alerts on a failed
// SMART health verdict).
func validateSmartFields(prefix string, fields map[string]any, add addFunc) {
	requireCheckField(prefix, checks.CheckKeyDevice, "a smart check", fields, add)
	validateStringFields(prefix, fields, add, checks.CheckKeyDevice)
	validatePresentThresholds(prefix, fields, checks.SmartPredFields, add)
}

// validateConnFields validates a connection-protocol check (mysql, …): a user
// is required (password is optional and may come from the environment), the
// port must be numeric when present, and tls must be a boolean or one of the
// known string modes.
func validateConnFields(prefix, protocol string, fields map[string]any, requireUser bool, add addFunc) {
	if requireUser && cfgval.String(fields[checks.CheckKeyUser]) == "" {
		add("%s.user is required for a connection check", prefix)
	}
	validateConnTLS(prefix, protocol, fields, add)
	validateConnExpectations(prefix, fields, add)
	validateConnChangeFlags(prefix, fields, add)
}

// connTargetFields names the object each protocol's check reads as a string, an
// identifier that can be all digits or a path.
var connTargetFields = map[string][]string{
	conn.ProtocolNameMongoDB:  {checks.CheckKeyAuthSource},
	conn.ProtocolNameNUT:      {checks.CheckKeyUPS},
	conn.ProtocolNameDocker:   {checks.CheckKeyContainer},
	conn.ProtocolNameLibvirt:  {checks.CheckKeyDomain, checks.CheckKeyNetwork},
	conn.ProtocolNameDHClient: {checks.CheckKeyLeaseFile},
	conn.ProtocolNameFPM:      {checks.CheckKeyStatusPath},
}

// validateConnStrings rejects an account field, or one of the check's own extra
// fields, that YAML did not read as a string. The probe reads an unquoted
// `password: 12345678` as no password at all, and turning the number back into
// text would lose a leading zero. The value is left out of the message: it may
// be a secret.
func validateConnStrings(prefix string, fields map[string]any, add addFunc, extra ...string) {
	validateStringFields(prefix, fields, add, checks.CheckKeyUser, checks.CheckKeyPassword, checks.CheckKeyDatabase)
	validateStringFields(prefix, fields, add, extra...)
}

// validateStringFields reports each named field that is set to anything but a
// string: the check reads it as absent, which drops the scope it declares.
func validateStringFields(prefix string, fields map[string]any, add addFunc, keys ...string) {
	for _, key := range keys {
		if _, ok := fields[key].(string); !ok && fields[key] != nil {
			add("%s.%s must be a string; quote a value YAML reads as a number or boolean", prefix, key)
		}
	}
}

// validateDNSFields checks the dns-only keys: `resolvconf` (a boolean that
// excludes `host`), `qtype` (one of the record types the probe can send) and
// `query` (a name the probe can pack).
func validateDNSFields(prefix string, fields map[string]any, add addFunc) {
	validateParsedCheck(prefix, conn.ValidateDNSQuery(cfgval.AsString(fields[checks.CheckKeyQuery])), add)
	if v, present := fields[checks.CheckKeyResolvconf]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, prefix+"."+checks.CheckKeyResolvconf)
		} else if cfgval.Bool(v) && cfgval.String(fields[checks.CheckKeyHost]) != "" {
			add("%s host and resolvconf are mutually exclusive", prefix)
		}
	}
	if v, present := fields[checks.CheckKeyQType]; present {
		qtype, ok := v.(string)
		if !ok {
			add("%s.qtype must be one of %s", prefix, conn.DNSQTypeSummary)
		} else if _, _, err := conn.ParseDNSQType(qtype); err != nil {
			add("%s.qtype must be one of %s, got %q", prefix, conn.DNSQTypeSummary, qtype)
		}
	}
}

func validateDBusFields(prefix string, fields map[string]any, add addFunc) {
	invalid := false
	for _, field := range checks.DBusTargetStringFields() {
		if value, present := fields[field]; present && cfgval.AsString(value) == "" {
			add("%s.%s must be a non-empty string", prefix, field)
			invalid = true
		}
	}
	if invalid {
		return
	}
	if value, present := fields[checks.CheckKeyDBusRequireOwner]; present {
		if _, ok := value.(bool); !ok {
			add(validationBooleanFormat, prefix+"."+checks.CheckKeyDBusRequireOwner)
			return
		}
	}
	if err := conn.ValidateDBusTarget(checks.DBusTargetFromEntry(fields)); err != nil {
		add("%s: %v", prefix, err)
	}
}

func rejectDBusFields(prefix, typ string, fields map[string]any, add addFunc) {
	for _, field := range checks.DBusTargetStringFields() {
		if _, present := fields[field]; present {
			add("%s.%s is only supported for a dbus check, not %s", prefix, field, typ)
		}
	}
	if _, present := fields[checks.CheckKeyDBusRequireOwner]; present {
		add("%s.%s is only supported for a dbus check, not %s", prefix, checks.CheckKeyDBusRequireOwner, typ)
	}
}

// validateOptionalTCPPort validates a present port field using the shared
// connection and clock-check grammar.
func validateOptionalTCPPort(prefix string, fields map[string]any, add addFunc) {
	if v, present := fields[checks.CheckKeyPort]; present {
		if n, ok := cfgval.Int(v); !ok || !cfgval.ValidTCPPort(n) {
			add("%s.port %q must be an integer in %s", prefix, cfgval.String(v), cfgval.TCPPortRange())
		}
	}
}

// validateConnTLS validates tls against the protocol that consumes it: only
// postgres understands sslmode names, and every other transport would read one
// as "TLS on" (so `tls: disable` would enable verified TLS). A protocol whose
// probe has no TLS accepts only a value that leaves it off, since it would
// connect in plaintext whatever the value says.
func validateConnTLS(prefix, protocol string, fields map[string]any, add addFunc) {
	if !validateTLSValue(prefix, protocol, fields, add) {
		return
	}
	if netutil.NormalizeTLS(cfgval.String(fields[checks.CheckKeyTLS])) != "" && !conn.SupportsTLS(protocol) {
		add("%s.tls is not supported by a %s check, whose probe never uses TLS; remove it", prefix, protocol)
	}
}

// validateTLSValue reports a tls value that protocol, or a check that is not a
// connection protocol, cannot read. It returns whether the value can be used.
func validateTLSValue(prefix, protocol string, fields map[string]any, add addFunc) bool {
	switch t := fields[checks.CheckKeyTLS].(type) {
	case bool:
		return true
	case string:
		if conn.ValidTLSValue(protocol, t) {
			return true
		}
		add("%s.tls %q must be %s", prefix, t, conn.TLSValueSummaryFor(protocol))
	default:
		if _, present := fields[checks.CheckKeyTLS]; !present {
			return true
		}
		add("%s.tls must be a boolean or a string (%s)", prefix, conn.TLSScalarSummary)
	}
	return false
}

func validateConnExpectations(prefix string, fields map[string]any, add addFunc) {
	// expect: optional response assertions (field -> value | {op, value}),
	// compared against the probe's version / Extra fields.
	if v, present := fields[checks.CheckKeyExpect]; present {
		m, ok := v.(map[string]any)
		if !ok {
			add("%s.expect must be a mapping of field -> value or {op, value}", prefix)
		} else {
			for _, field := range slices.Sorted(maps.Keys(m)) {
				if cond, ok := m[field].(map[string]any); ok {
					validateOpValue(prefix, "expect."+field, cond, add)
				}
			}
		}
	}
	validateExpectLatency(prefix, fields, add)
	validateMaxIncrease(prefix, fields, nil, add)
}

// validateMaxIncrease validates max_increase (field -> non-negative integer) and
// its within span, shared by the connection and command checks: growth is
// measured over wall-clock time, so each requires the other. compile, when set,
// validates each field as the check's lookup path (a command's JSON path).
func validateMaxIncrease(prefix string, fields map[string]any, compile func(string) ([]string, error), add addFunc) {
	raw, hasIncrease := fields[checks.CheckKeyMaxIncrease]
	_, hasWindow := fields[checks.CheckKeyWithin]
	if !hasIncrease {
		if hasWindow {
			add("%s.%s is only accepted with %s", prefix, checks.CheckKeyWithin, checks.CheckKeyMaxIncrease)
		}
		return
	}
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		add("%s.%s must be a mapping of field -> non-negative integer", prefix, checks.CheckKeyMaxIncrease)
	} else {
		for _, field := range slices.Sorted(maps.Keys(m)) {
			if compile != nil {
				if _, err := compile(field); err != nil {
					add("%s.%s: %v", prefix, checks.CheckKeyMaxIncrease, err)
				}
			}
			if n, ok := cfgval.Int(m[field]); !ok || n < 0 {
				add("%s.%s.%s must be a non-negative integer", prefix, checks.CheckKeyMaxIncrease, field)
			}
		}
	}
	if !hasWindow {
		add("%s.%s requires %s, the wall-clock span the growth is measured over", prefix, checks.CheckKeyMaxIncrease, checks.CheckKeyWithin)
	} else if !isPositiveDuration(cfgval.String(fields[checks.CheckKeyWithin])) {
		add("%s.%s must be a valid positive duration", prefix, checks.CheckKeyWithin)
	}
}

func validateExpectLatency(prefix string, fields map[string]any, add addFunc) {
	v, present := fields[checks.CheckKeyExpectLatency]
	if !present {
		return
	}
	if m, ok := v.(map[string]any); ok {
		validateOpValue(prefix, checks.CheckKeyExpectLatency, m, add)
		return
	}
	add("%s.expect_latency must be an {op, value} mapping", prefix)
}

func validateConnChangeFlags(prefix string, fields map[string]any, add addFunc) {
	for _, key := range []string{checks.CheckKeyOnChange, checks.CheckKeyOnVersionChange} {
		if v, present := fields[key]; present {
			if _, ok := v.(bool); !ok {
				add(validationBooleanFormat, prefix+"."+key)
			}
		}
	}
}

var sqlEngines = set(
	checks.SQLEngineMySQL,
	checks.SQLEngineMariaDB,
	checks.SQLEnginePostgres,
	checks.SQLEngineSQLite,
)

// validateCheckSection validates a checks/preflight section: known types,
// optional/verify booleans, command array form, valid service/process states,
// metric grammar, and that file_exists never points at Sermo's own lock dir.
func validateCheckSection(tree map[string]any, section, locksDir string, add addFunc) {
	entries := validateMappingSection(tree, section, add)
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		path := section + "." + name
		// A check's state bands are persisted under "<check>:<metric>", so the
		// separator must never appear in a check's own name or two checks could
		// share a series.
		if strings.Contains(name, ":") {
			add("%s: check names must not contain ':'", path)
		}
		entry, ok := entries[name].(map[string]any)
		if !ok {
			add(validationMappingFormat, path)
			continue
		}
		if v, present := entry[checks.CheckKeyOptional]; present {
			if _, isBool := v.(bool); !isBool {
				add(validationBooleanFormat, path+"."+checks.CheckKeyOptional)
			}
		}
		validateCheckReporting(path, entry, add)
		validateCheckSummary(path, entry, add)
		// A per-check interval runs the check every N cycles (N rounded from
		// interval/resolution). It must be a positive duration; the daemon warns at
		// startup if it is below the resolution or not an exact multiple.
		if v, present := entry[keyInterval]; present && !isPositiveDuration(cfgval.String(v)) {
			add("%s.interval %q must be a valid positive duration", path, cfgval.String(v))
		}
		if v, present := entry[checks.CheckKeyTimeout]; present && !isPositiveDuration(cfgval.String(v)) {
			add("%s.timeout %q must be a valid positive duration", path, cfgval.String(v))
		}
		validateCheckGate(section, name, entry, entries, add)
		typ := cfgval.String(entry[checks.CheckKeyType])
		if typ == "" {
			add("%s has no type", path)
			continue
		}
		// verify: true marks a check as a post-operation start-verification probe.
		// Only health checks (OK == the service is up) can confirm a start; a
		// condition check's OK means a threshold fired, which is not verification.
		if v, present := entry[checks.CheckKeyVerify]; present {
			if b, ok := v.(bool); !ok {
				add(validationBooleanFormat, path+"."+checks.CheckKeyVerify)
			} else if b && !checks.IsHealthType(typ) {
				add("%s.verify is only valid on a health check (tcp/http/service/command/cert/…); %q is a condition check whose OK does not confirm a successful start", path, typ)
			}
		}
		validateCheckBands(path, typ, entry, add)
		if section == sectionPreflight {
			rejectLevels(path, entry, "a preflight check", add)
		} else {
			validateCheckLevels(path, typ, entry, checks.DeclaredSeverity(entry), add)
		}
		if !validateSingleShotCheckFields(path, typ, entry, locksDir, add) {
			add("%s has unknown type %q", path, typ)
			continue
		}
	}
}

// validateCheckBands validates a check's `bands:` block: which numeric states
// render as availability-style bands instead of line charts. Each key must be a
// state the type can band — a registry default, a declared graph metric of the
// type, or the file watch's size threshold — and each entry is either `false`
// (disable a default) or a mapping of `ok: {op, value}` and/or `severity:`.
// A graph metric converted to a band must supply its `ok:` predicate: no
// default exists for an arbitrary metric, and a band whose OK never holds would
// record permanent downtime.
func validateCheckBands(path, typ string, entry map[string]any, add addFunc) {
	raw, present := entry[checks.CheckKeyBands]
	if !present {
		return
	}
	block, ok := raw.(map[string]any)
	if !ok {
		add(validationMappingFormat, path+"."+checks.CheckKeyBands)
		return
	}
	defaults := checks.BandKeys(checks.DeclaredBandMetrics(typ, map[string]any{
		checks.CheckKeySize: entry[checks.CheckKeySize],
	}))
	for _, key := range slices.Sorted(maps.Keys(block)) {
		bandPath := path + "." + checks.CheckKeyBands + "." + key
		graphed := checks.DeclaredGraphMetricKey(typ, key)
		if !defaults[key] && !graphed {
			add("%s: %q is not a state %s publishes", bandPath, key, typ)
			continue
		}
		value := block[key]
		if _, isBool := value.(bool); isBool {
			continue
		}
		override, isMap := value.(map[string]any)
		if !isMap {
			add("%s must be a mapping or false", bandPath)
			continue
		}
		hasOK := validateBandOverride(bandPath, override, add)
		if graphed && !defaults[key] && !hasOK {
			add("%s converts a graph metric to a band and must declare ok: {op, value}", bandPath)
		}
	}
}

// validateCheckReporting validates the two declarations that describe what a
// check's result means rather than how it is probed: the `reports:` mode and the
// `unit:` label for its scalar value.
func validateCheckReporting(path string, entry map[string]any, add addFunc) {
	if v, present := entry[checks.CheckKeyReports]; present && !checks.IsReportingMode(cfgval.String(v)) {
		add("%s.%s %q must be one of %s", path, checks.CheckKeyReports, cfgval.String(v),
			strings.Join(checks.ReportingModes(), ", "))
	}
	validateSeverityField(path, entry, add)
	// `unit:` is a display label for the check's scalar result, not an
	// enumeration: a sql check reports whatever its query returns.
	if v, present := entry[checks.CheckKeyUnit]; present && cfgval.String(v) == "" {
		add("%s.%s must be a non-empty string naming the unit of the check's value", path, checks.CheckKeyUnit)
	}
}

// validateBandOverride validates one band entry's `ok:` and `severity:` fields
// and reports whether a usable OK predicate was declared.
func validateBandOverride(bandPath string, override map[string]any, add addFunc) bool {
	hasOK := false
	if pred, present := override[checks.CheckKeyOK]; present {
		predMap, isMap := pred.(map[string]any)
		if !isMap {
			add("%s.ok must be a mapping {op, value}", bandPath)
		} else {
			op := cfgval.AsString(predMap[checks.CheckKeyOp])
			if !cfgval.IsCompareOp(op) {
				add("%s.ok has invalid op %q (%s)", bandPath, op, cfgval.CompareOpSummary)
			}
			if _, numeric := cfgval.Float(predMap[checks.CheckKeyValue]); !numeric {
				add("%s.ok value must be numeric", bandPath)
			} else if cfgval.IsCompareOp(op) {
				hasOK = true
			}
		}
	}
	if declared, present := override[checks.CheckKeySeverity]; present {
		if s := cfgval.AsString(declared); !validSeverity(s) {
			add("%s.severity %q must be %s", bandPath, s, severity.Summary)
		}
	}
	return hasOK
}

// validateSeverityField validates a `severity:` declaration wherever one is
// allowed: a check entry, a watch entry, or one metric block. The last two carry
// a severity but none of the other fields of validateCheckReporting.
func validateSeverityField(path string, entry map[string]any, add addFunc) {
	if v, present := entry[checks.CheckKeySeverity]; present && !validSeverity(cfgval.String(v)) {
		add("%s.%s %q must be one of %s", path, checks.CheckKeySeverity, cfgval.String(v), severity.Summary)
	}
}

// validSeverity reports whether s names one of the five severity levels.
func validSeverity(s string) bool {
	_, ok := severity.Parse(s)
	return ok
}

func validateCheckSummary(path string, entry map[string]any, add addFunc) {
	if value, present := entry[checks.CheckKeySummary]; present {
		if _, ok := value.(string); !ok {
			add("%s.%s must be a string", path, checks.CheckKeySummary)
		}
	}
}

// validateParsedCommandFields keeps every parser diagnostic attached to the
// command's dotted configuration path.
func validateParsedCommandFields(path string, err error, add addFunc) {
	if err == nil {
		return
	}
	for detail := range strings.SplitSeq(err.Error(), "\n") {
		add("%s.%s", path, detail)
	}
}

type singleShotCheckValidator func(path string, entry map[string]any, locksDir string, add addFunc)

var singleShotCheckValidators = map[string]singleShotCheckValidator{
	checks.CheckTypeTCP:   validateTCPCheck,
	checks.CheckTypeHTTP:  singleShotNoLock(validateHTTPFields),
	checks.CheckTypePorts: singleShotNoLock(validatePortsFields),
	checks.CheckTypeCommand: func(path string, entry map[string]any, _ string, add addFunc) {
		validateCommandFields(path, entry, true, add)
	},
	checks.CheckTypeClock:   singleShotNoLock(validateClockFields),
	checks.CheckTypeService: validateServiceCheck,
	checks.CheckTypeSupervisedProcess: singleShotNoLock(func(path string, entry map[string]any, add addFunc) {
		if _, err := checks.SupervisedProcessConfig(entry); err != nil {
			add("%s: %v", path, err)
		}
	}),
	checks.CheckTypeProcess:         validateProcessCheck,
	checks.CheckTypeStaleBinary:     singleShotNoLock(ownProcessesCheck(checks.CheckTypeStaleBinary)),
	checks.CheckTypePrivateTmp:      singleShotNoLock(ownProcessesCheck(checks.CheckTypePrivateTmp)),
	checks.CheckTypeProcessIdentity: singleShotNoLock(ownProcessesCheck(checks.CheckTypeProcessIdentity)),
	checks.CheckTypeStaleLibraries:  singleShotNoLock(validateStaleLibrariesCheck),
	checks.CheckTypeTerminalOutput: singleShotNoLock(func(path string, entry map[string]any, add addFunc) {
		if _, _, err := checks.TerminalOutputConfig(entry); err != nil {
			add("%s: %v", path, err)
		}
	}),
	checks.CheckTypeStrays: singleShotNoLock(validateStraysCheck),
	checks.CheckTypeNFSdV3: singleShotNoLock(func(path string, entry map[string]any, add addFunc) {
		if _, ok := entry[checks.CheckKeyPath]; ok {
			add("%s.path cannot override the kernel version list", path)
		}
	}),
	checks.CheckTypeFileExists: validateFileExistsCheck,
	checks.CheckTypeFile:       validateSingleShotFileCheck,
	checks.CheckTypeLockfile:   validateLockfileCheck,
	checks.CheckTypeBinary: func(path string, entry map[string]any, _ string, add addFunc) {
		validateRequiredStringField(path, entry, checks.CheckKeyPath, checks.CheckTypeBinary, add)
		if _, present := entry[checks.CheckKeyResolvedPath]; present {
			validateRequiredStringField(path, entry, checks.CheckKeyResolvedPath, checks.CheckTypeBinary, add)
			validateAbsoluteCheckPaths(path, entry, add, checks.CheckKeyResolvedPath)
		}
	},
	checks.CheckTypePidfile: func(path string, entry map[string]any, _ string, add addFunc) {
		validateRequiredStringListField(path, entry, checks.CheckKeyPath, checks.CheckTypePidfile, add)
	},
	checks.CheckTypeSocket: func(path string, entry map[string]any, _ string, add addFunc) {
		validateRequiredStringListField(path, entry, checks.CheckKeyPath, checks.CheckTypeSocket, add)
	},
	checks.CheckTypeLibraries: func(path string, entry map[string]any, _ string, add addFunc) {
		validateRequiredStringField(path, entry, checks.CheckKeyBinary, checks.CheckTypeLibraries, add)
	},
	checks.CheckTypeMetric: func(path string, entry map[string]any, _ string, add addFunc) {
		validateMetric(entry, path, true, add)
	},
	checks.CheckTypeCount:              singleShotParsed(checks.ValidateCountCheck),
	checks.CheckTypeLog:                singleShotParsed(checks.ValidateLogCheck),
	checks.CheckTypeStorage:            singleShotNoLock(validateStorageFields),
	checks.CheckTypeLoad:               singleShotNoLock(validateLoadFields),
	checks.CheckTypeUsers:              singleShotThreshold(checks.UsersPredFields),
	checks.CheckTypeSSHIdle:            validateSSHIdleCheck,
	checks.CheckTypeSMBSessions:        validateSMBSessionsCheck,
	checks.CheckTypeTerminalSessions:   validateTerminalSessionsCheck,
	checks.CheckTypeProcessCount:       validateProcessCountCheck,
	checks.CheckTypeHdparm:             singleShotNoLock(validateHdparmFields),
	checks.CheckTypeSensors:            validateSensorsCheck,
	checks.CheckTypeSmart:              singleShotNoLock(validateSmartFields),
	checks.CheckTypeRAID:               validateRAIDCheck,
	checks.CheckTypeStorCLI:            validateHardwareRAIDCheck,
	checks.CheckTypeSSACLI:             validateHardwareRAIDCheck,
	checks.CheckTypeGlusterCluster:     singleShotNoLock(validateGlusterClusterCheck),
	checks.CheckTypeLVM:                validateLVMCheck,
	checks.CheckTypeEDAC:               singleShotNoLock(validateEdacFields),
	checks.CheckTypeConfig:             validateConfigCheck,
	checks.CheckTypeFDS:                singleShotThreshold(checks.FdsPredFields),
	checks.CheckTypeMemory:             singleShotThreshold(checks.MemoryPredFields),
	checks.CheckTypePressure:           singleShotNoLock(validatePressureFields),
	checks.CheckTypePIDs:               singleShotThreshold(checks.PidsPredFields),
	checks.CheckTypeDiskIO:             singleShotNoLock(validateDiskIOFields),
	checks.CheckTypeConntrack:          singleShotThreshold(checks.ConntrackPredFields),
	checks.CheckTypeFirewallRules:      singleShotNoLock(validateFirewallRulesFields),
	checks.CheckTypeFailedUnits:        singleShotNoLock(validateFailedUnitsFields),
	checks.CheckTypeStaleMounts:        singleShotNoLock(validateStaleMountsFields),
	checks.CheckTypeUsersWithoutLinger: singleShotNoLock(validateLogindNamesFields),
	checks.CheckTypeSeatedSessions:     singleShotNoLock(validateSeatedSessionsFields),
	checks.CheckTypeInotify:            singleShotThreshold(checks.InotifyPredFields),
	checks.CheckTypeNet:                validateNetSingleShotCheck,
	checks.CheckTypeICMP:               validateICMPSingleShotCheck,
	checks.CheckTypeSwap:               validateSwapSingleShotCheck,
	checks.CheckTypeRoute:              validateRouteCheck,
	checks.CheckTypeUSB:                validateUSBCheck,
	checks.CheckTypeZombies:            singleShotThreshold(checks.ZombiePredFields),
	checks.CheckTypeOOM:                singleShotNoLock(validateOomFields),
	checks.CheckTypeCoredump:           singleShotNoLock(validateOomFields),
	checks.CheckTypeCert:               singleShotNoLock(validateCertFields),
	checks.CheckTypeSQLite:             validateSQLiteCheck,
	checks.CheckTypeSQL:                singleShotNoLock(validateSQLFields),
	checks.CheckTypeReplication:        singleShotNoLock(validateReplicationFields),
	checks.CheckTypeMongoDBQuery:       singleShotNoLock(validateMongoFields),
	checks.CheckTypeInfluxDBQuery:      singleShotNoLock(validateInfluxFields),
	checks.CheckTypeSize:               singleShotParsed(checks.ValidateSizeCheck),
	checks.CheckTypeWebsocket:          singleShotNoLock(validateWebsocketFields),

	checks.CheckTypeTCPConnections: validateTCPConnectionsCheck,
}

func validateGlusterClusterCheck(path string, entry map[string]any, add addFunc) {
	hasPeers := validateGlusterPeers(path, entry[checks.CheckKeyPeers], add)
	hasVolumes := validateGlusterVolumes(path, entry[checks.CheckKeyVolumes], add)
	if !hasPeers && !hasVolumes {
		add("%s requires %s and/or %s", path, checks.CheckKeyPeers, checks.CheckKeyVolumes)
	}
}

func validateGlusterPeers(path string, raw any, add addFunc) bool {
	if raw == nil {
		return false
	}
	peers, err := cfgval.StrictStringArray(raw)
	if err != nil || len(peers) == 0 {
		add("%s.%s must be a non-empty list of names", path, checks.CheckKeyPeers)
		return false
	}
	seen := make(map[string]struct{}, len(peers))
	for _, peer := range peers {
		peer = strings.TrimSpace(peer)
		if peer == "" {
			add("%s.%s must not contain empty names", path, checks.CheckKeyPeers)
			continue
		}
		if _, exists := seen[peer]; exists {
			add("%s.%s must not contain duplicate name %q", path, checks.CheckKeyPeers, peer)
		}
		seen[peer] = struct{}{}
	}
	return true
}

func validateGlusterVolumes(path string, raw any, add addFunc) bool {
	if raw == nil {
		return false
	}
	volumes, ok := raw.(map[string]any)
	if !ok || len(volumes) == 0 {
		add("%s.%s must be a non-empty mapping", path, checks.CheckKeyVolumes)
		return false
	}
	for _, name := range slices.Sorted(maps.Keys(volumes)) {
		volumePath := path + "." + checks.CheckKeyVolumes + "." + name
		if !checks.IsGlusterVolumeName(name) {
			add("%s volume name %q is unsafe", path+"."+checks.CheckKeyVolumes, name)
		}
		entry, ok := volumes[name].(map[string]any)
		if !ok {
			add(validationMappingFormat, volumePath)
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(entry)) {
			if !checks.IsGlusterClusterVolumeField(key) {
				add(validationNotSupportedFormat, volumePath+"."+key)
			}
		}
		bricks, ok := cfgval.Int(entry[checks.CheckKeyBricks])
		if !ok || bricks <= 0 {
			add("%s.%s is required and must be a positive integer", volumePath, checks.CheckKeyBricks)
		}
		if selfHeal, present := entry[checks.CheckKeySelfHeal]; present {
			if _, ok := selfHeal.(bool); !ok {
				add(validationBooleanFormat, volumePath+"."+checks.CheckKeySelfHeal)
			}
		}
		validateGlusterLimit(volumePath, entry, checks.CheckKeyMaxHealEntries, add)
		validateGlusterLimit(volumePath, entry, checks.CheckKeyMaxSplitBrainEntries, add)
	}
	return true
}

func validateGlusterLimit(path string, entry map[string]any, key string, add addFunc) {
	value, present := entry[key]
	if !present {
		return
	}
	limit, ok := cfgval.Int(value)
	if !ok || limit < 0 {
		add("%s.%s must be a non-negative integer", path, key)
	}
}

func singleShotNoLock(validate func(string, map[string]any, addFunc)) singleShotCheckValidator {
	return func(path string, entry map[string]any, _ string, add addFunc) {
		validate(path, entry, add)
	}
}

func singleShotParsed(validate func(map[string]any) error) singleShotCheckValidator {
	return func(path string, entry map[string]any, _ string, add addFunc) {
		validateParsedCheck(path, validate(entry), add)
	}
}

func singleShotThreshold(fields []string) singleShotCheckValidator {
	return func(path string, entry map[string]any, _ string, add addFunc) {
		validateThresholdPreds(path, entry, fields, add)
	}
}

func validateSingleShotCheckFields(path, typ string, entry map[string]any, locksDir string, add addFunc) bool {
	// Every check type that takes a port takes a TCP/UDP port number; the
	// range is checked once here, so a type's own validator only has to say
	// whether the key is required.
	validateOptionalTCPPort(path, entry, add)
	// The same goes for what a check reaches and asks for: it reads a list or a
	// number there as unset, and would probe its default target instead.
	validateStringFields(path, entry, add, checks.CheckKeyHost, checks.CheckKeyURL, checks.CheckKeySocket,
		checks.CheckKeyQuery, checks.CheckKeyResult, checks.CheckKeyOrigin, checks.CheckKeySubprotocol)
	if !checks.IsSingleShotType(typ) {
		// A connection-protocol check (mysql, …): the type names a protocol in
		// the conn registry, validated generically below.
		if proto, isProto := conn.Lookup(typ); isProto {
			validateConnFields(path, typ, entry, proto.RequiresUser(), add)
			validateConnStrings(path, entry, add, connTargetFields[proto.Name()]...)
			switch proto.Name() {
			case conn.ProtocolNameRPCBind:
				validateParsedCheck(path, conn.ValidateRPCBindParams(checks.RPCBindParams(entry)), add)
			case conn.ProtocolNameMQTT:
				validateParsedCheck(path, conn.ValidateMQTTCredentials(
					cfgval.AsString(entry[checks.CheckKeyUser]), cfgval.AsString(entry[checks.CheckKeyPassword])), add)
			case conn.ProtocolNameDHCP:
				validateParsedCheck(path, conn.ValidateDHCPMAC(cfgval.AsString(entry[checks.CheckKeyMAC])), add)
			case conn.ProtocolNameOpenVPN:
				_, err := checks.OpenVPNTransport(entry)
				validateParsedCheck(path, err, add)
			case conn.ProtocolNameDBus, conn.ProtocolNameAvahi:
				rejectConnHostPort(path, "dbus and avahi checks; use socket, or query for a D-Bus address", entry, add)
			}
			if proto.Name() == conn.ProtocolNameDocker {
				validateParsedCheck(path, checks.DockerMemoryFields(entry), add)
			}
			validateConnSocketFields(path, typ, entry, add)
			validateInterfaceFields(path, entry, add)
			if proto.Name() == conn.ProtocolNameSMTPAcceptance {
				validateSMTPAcceptanceFields(path, entry, add)
			}
			if proto.Name() == conn.ProtocolNameDBus {
				validateDBusFields(path, entry, add)
			} else {
				rejectDBusFields(path, typ, entry, add)
			}
			if proto.Name() == conn.ProtocolNameDNS {
				validateDNSFields(path, entry, add)
			}
			return true
		}
		return false
	}
	validateInterfaceFields(path, entry, add)
	validate := singleShotCheckValidators[typ]
	if validate == nil {
		add("%s type %q is unavailable because its field validator is not registered", path, typ)
		return true
	}
	validate(path, entry, locksDir, add)
	return true
}

// validateConnSocketFields keeps the target fields consistent with how the
// protocol dials: a socket-only protocol ignores host/port, and a host/port
// protocol would silently ignore socket and probe TCP/UDP instead.
func validateConnSocketFields(path, typ string, entry map[string]any, add addFunc) {
	if conn.SocketOnly(typ) {
		rejectConnHostPort(path, "a socket-only connection check; use socket", entry, add)
	}
	if cfgval.String(entry[checks.CheckKeySocket]) != "" && !conn.SupportsSocket(typ) {
		add("%s.socket is not supported by a %s check; use host and port", path, typ)
	}
}

// rejectConnHostPort reports host and port on a check whose probe ignores them.
// target completes the sentence: the checks concerned and the keys they take.
func rejectConnHostPort(path, target string, entry map[string]any, add addFunc) {
	if host := cfgval.String(entry[checks.CheckKeyHost]); host != "" {
		add("%s.host is not supported by %s", path, target)
	}
	if _, present := entry[checks.CheckKeyPort]; present {
		add("%s.port is not supported by %s", path, target)
	}
}

func validateSMTPAcceptanceFields(path string, entry map[string]any, add addFunc) {
	for _, field := range checks.SMTPAcceptanceUnsupportedFields() {
		if _, present := entry[field]; present {
			add("%s.%s is not supported for an %s check", path, field, conn.ProtocolNameSMTPAcceptance)
		}
	}

	helo := validateSMTPAcceptanceString(path, entry, checks.CheckKeyHelo, add)
	if helo != "" && !conn.ValidSMTPHelo(helo) {
		add("%s.%s must be a fully-qualified DNS name", path, checks.CheckKeyHelo)
	}
	mailFrom := validateSMTPAcceptanceString(path, entry, checks.CheckKeyMailFrom, add)
	if mailFrom != "" {
		if _, _, err := conn.ParseSMTPMailbox(mailFrom); err != nil {
			add("%s.%s %v", path, checks.CheckKeyMailFrom, err)
		}
	}
	recipient := validateSMTPAcceptanceString(path, entry, checks.CheckKeyRecipient, add)
	if recipient != "" {
		if _, _, err := conn.ParseSMTPMailbox(recipient); err != nil {
			add("%s.%s %v", path, checks.CheckKeyRecipient, err)
		}
	}
	if value, present := entry[checks.CheckKeyStartTLS]; present {
		startTLS, ok := value.(string)
		if !ok || !conn.ValidSMTPStartTLS(startTLS) {
			add("%s.%s must be %s", path, checks.CheckKeyStartTLS, conn.SMTPStartTLSValueSummary)
		}
	}
}

func validateSMTPAcceptanceString(path string, entry map[string]any, field string, add addFunc) string {
	value, ok := entry[field].(string)
	if !ok || value == "" {
		add("%s.%s is required and must be a non-empty string", path, field)
		return ""
	}
	return value
}

func validateTCPCheck(path string, entry map[string]any, _ string, add addFunc) {
	validateCheckPort(path, entry, checks.CheckTypeTCP, add)
}

func validateTCPConnectionsCheck(path string, entry map[string]any, _ string, add addFunc) {
	validateCheckPort(path, entry, checks.CheckTypeTCPConnections, add)
	validateThresholdPreds(path, entry, checks.TCPConnectionsPredFields, add)
}

func validateSSHIdleCheck(path string, entry map[string]any, _ string, add addFunc) {
	idleFor := cfgval.String(entry[checks.CheckKeyIdleFor])
	if !isPositiveDuration(idleFor) {
		add(validationPositiveDurationFormat, path+"."+checks.CheckKeyIdleFor, idleFor)
	}
	if !cfgval.IsNonEmptyStringList(entry[checks.CheckKeySSHDExe]) {
		add("%s.%s is required for an ssh_idle check", path, checks.CheckKeySSHDExe)
	} else {
		for _, exe := range cfgval.StringList(entry[checks.CheckKeySSHDExe]) {
			if !filepath.IsAbs(exe) {
				add("%s.%s path %q must be absolute", path, checks.CheckKeySSHDExe, exe)
			}
		}
	}
	validateThresholdPreds(path, entry, checks.SSHIdlePredFields, add)
	validateSSHProtectedProcesses(path, entry[checks.CheckKeyProtectedProcesses], add)
}

func validateTerminalSessionsCheck(path string, entry map[string]any, _ string, add addFunc) {
	multiplexer := cfgval.String(entry[checks.CheckKeyMultiplexer])
	if !checks.IsTerminalMultiplexer(multiplexer) {
		add("%s.%s must be %s", path, checks.CheckKeyMultiplexer, checks.TerminalMultiplexerSummary)
	}
	binary := cfgval.String(entry[checks.CheckKeyBinary])
	if binary == "" {
		add("%s.%s is required for a terminal_sessions check", path, checks.CheckKeyBinary)
	} else if !filepath.IsAbs(binary) {
		add("%s.%s path %q must be absolute", path, checks.CheckKeyBinary, binary)
	}
	if cfgval.String(entry[checks.CheckKeyUser]) == "" {
		add("%s.%s is required for a terminal_sessions check", path, checks.CheckKeyUser)
	}
	if socket, present := entry[checks.CheckKeySocket]; present {
		socketPath := cfgval.String(socket)
		switch {
		case socketPath == "":
			add("%s.%s must be a non-empty absolute path", path, checks.CheckKeySocket)
		case multiplexer != checks.TerminalMultiplexerTmux:
			add("%s.%s is only supported for tmux", path, checks.CheckKeySocket)
		case !filepath.IsAbs(socketPath):
			add("%s.%s path %q must be absolute", path, checks.CheckKeySocket, socketPath)
		}
	}
	validateThresholdPreds(path, entry, checks.TerminalSessionPredFields, add)
}

func validateSSHProtectedProcesses(path string, raw any, add addFunc) {
	if raw == nil {
		return
	}
	entries, ok := raw.(map[string]any)
	if !ok {
		add(validationMappingFormat, path+"."+checks.CheckKeyProtectedProcesses)
		return
	}
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entryPath := path + "." + checks.CheckKeyProtectedProcesses + "." + name
		entry, ok := entries[name].(map[string]any)
		if !ok {
			add(validationMappingFormat, entryPath)
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(entry)) {
			if !checks.IsSSHProtectedProcessField(key) {
				add("%s.%s is not supported; protected_processes entries accept %s", entryPath, key, checks.SSHProtectedProcessFieldSummary)
			}
		}
		exe, user, group := cfgval.AsString(entry[checks.CheckKeyExe]), cfgval.AsString(entry[checks.CheckKeyUser]), cfgval.AsString(entry[checks.CheckKeyGroup])
		if exe == "" && user == "" && group == "" {
			add("%s requires exe, user or group", entryPath)
			continue
		}
		for _, field := range checks.SSHProtectedProcessFields() {
			if value, present := entry[field]; present && cfgval.AsString(value) == "" {
				add("%s.%s must be a non-empty string", entryPath, field)
			}
		}
		if exe != "" && !filepath.IsAbs(exe) {
			add("%s.%s path %q must be absolute", entryPath, checks.CheckKeyExe, exe)
		}
	}
}

func validateServiceCheck(path string, entry map[string]any, _ string, add addFunc) {
	validateParsedCheck(path, checks.ServiceCheckFields(entry), add)
}

// ownProcessesCheck rejects selector fields on a check that inspects the
// service's own processes:/pidfile: declarations (stale_binary, private_tmp),
// where an exe or user would look meaningful and silently do nothing.
func ownProcessesCheck(typ string) func(path string, entry map[string]any, add addFunc) {
	return func(path string, entry map[string]any, add addFunc) {
		for _, key := range []string{checks.CheckKeyExe, checks.CheckKeyExeAny, checks.CheckKeyUser, checks.CheckKeyState} {
			if _, present := entry[key]; present {
				add("%s.%s is not accepted; %s inspects the service's own processes and pidfile selectors", path, key, typ)
			}
		}
	}
}

// validateStraysCheck accepts only the two bounds a strays check understands.
//
// Selector fields are rejected because what counts as a stray follows from the
// service's own selectors and its control group. `op`/`value` are rejected because
// the bounds are deliberately not level predicates: in a level check OK means "the
// predicate holds", which would invert `failed:` for a configured instance while
// the injected one keeps it — the polarity trap that once made the generated
// stale-binary rule fire on every healthy service.
func validateStraysCheck(path string, entry map[string]any, add addFunc) {
	for _, key := range []string{checks.CheckKeyExe, checks.CheckKeyExeAny, checks.CheckKeyUser, checks.CheckKeyState} {
		if _, present := entry[key]; present {
			add("%s.%s is not accepted; strays reports the service's control-group members that no selector claims", path, key)
		}
	}
	for _, key := range []string{checks.CheckKeyOp, checks.CheckKeyValue} {
		if _, present := entry[key]; present {
			add("%s.%s is not accepted; use %s to raise the failing bound (op/value would invert the check's polarity)", path, key, checks.CheckKeyMax)
		}
	}
	if raw, present := entry[checks.CheckKeyMax]; present {
		if n, ok := cfgval.Int(raw); !ok || n < 0 {
			add("%s.%s must be a non-negative integer", path, checks.CheckKeyMax)
		}
	}
	_, hasIncrease := entry[checks.CheckKeyMaxIncrease]
	_, hasWindow := entry[checks.CheckKeyWithin]
	if hasIncrease {
		if n, ok := cfgval.Int(entry[checks.CheckKeyMaxIncrease]); !ok || n < 1 {
			add("%s.%s must be a positive integer", path, checks.CheckKeyMaxIncrease)
		}
		if !hasWindow {
			add("%s.%s requires %s, the wall-clock span the growth is measured over", path, checks.CheckKeyMaxIncrease, checks.CheckKeyWithin)
		} else if !isPositiveDuration(cfgval.String(entry[checks.CheckKeyWithin])) {
			add("%s.%s must be a valid positive duration", path, checks.CheckKeyWithin)
		}
	} else if hasWindow {
		add("%s.%s is only accepted with %s", path, checks.CheckKeyWithin, checks.CheckKeyMaxIncrease)
	}
}

func validateProcessCheck(path string, entry map[string]any, _ string, add addFunc) {
	if _, present := entry[checks.CheckKeyCgroup]; present {
		add("%s.cgroup requires a per-PID watch without state", path)
	}
	_, hasCmd, err := checks.ProcessCommandPattern(entry)
	if err != nil {
		add("%s.%s", path, err.Error())
	}
	hasExe := cfgval.String(entry[checks.CheckKeyExe]) != ""
	exeAny, hasExeAnyField := entry[checks.CheckKeyExeAny]
	hasExeAny := cfgval.IsNonEmptyStringList(exeAny)
	if hasExeAnyField && !hasExeAny {
		add("%s.exe_any must be a string or non-empty list of strings", path)
	}
	switch {
	case !hasExe && !hasExeAnyField && !hasCmd:
		add("%s.exe, exe_any or cmd is required for a process check", path)
	case hasExe && hasExeAny:
		add("%s must define only one of exe or exe_any", path)
	}
	validateAbsoluteCheckPaths(path, entry, add, checks.CheckKeyExe)
	for _, candidate := range cfgval.StringList(exeAny) {
		if !filepath.IsAbs(candidate) {
			add(validationPathAbsoluteFormat, path+"."+checks.CheckKeyExeAny, candidate)
		}
	}
	if state := cfgval.String(entry[checks.CheckKeyState]); state != "" {
		if _, ok := processStates[state]; !ok {
			add("%s state %q is not one of %s", path, state, process.StateSummary)
		}
	}
}

func validateFileExistsCheck(path string, entry map[string]any, locksDir string, add addFunc) {
	filePath := cfgval.String(entry[checks.CheckKeyPath])
	if filePath == "" {
		add("%s.path is required for a file_exists check", path)
	} else if mounts.PathUnder(filePath, locksDir) {
		add("%s file_exists must not point under the runtime lock dir %s", path, locksDir)
	}
	validateStringFields(path, entry, add, checks.CheckKeyPath)
}

func validateSingleShotFileCheck(path string, entry map[string]any, _ string, add addFunc) {
	validateRequiredStringField(path, entry, checks.CheckKeyPath, checks.CheckTypeFile, add)
	if v, present := entry[checks.CheckKeyNonEmpty]; present {
		if _, ok := v.(bool); !ok {
			add("%s.non_empty must be a boolean", path)
		}
	}
}

func validateLockfileCheck(path string, entry map[string]any, locksDir string, add addFunc) {
	if !cfgval.IsNonEmptyStringList(entry[checks.CheckKeyPath]) {
		add("%s.path is required for a lockfile check", path)
		return
	}
	for _, lockfile := range cfgval.StringList(entry[checks.CheckKeyPath]) {
		if mounts.PathUnder(lockfile, locksDir) {
			add("%s lockfile must not point under the runtime lock dir %s", path, locksDir)
			return
		}
	}
}

func validateRequiredStringField(path string, entry map[string]any, field, checkType string, add addFunc) {
	if cfgval.String(entry[field]) == "" {
		add("%s.%s is required for a %s check", path, field, checkType)
	}
	validateStringFields(path, entry, add, field)
}

func validateRequiredStringListField(path string, entry map[string]any, field, checkType string, add addFunc) {
	if !cfgval.IsNonEmptyStringList(entry[field]) {
		add("%s.%s is required for a %s check", path, field, checkType)
	}
}

// validateParsedCheck adds configuration identity to every parser diagnostic.
func validateParsedCheck(path string, err error, add addFunc) {
	if err == nil {
		return
	}
	for detail := range strings.SplitSeq(err.Error(), "\n") {
		add("%s %s", path, detail)
	}
}

func validateProcessCountCheck(path string, entry map[string]any, _ string, add addFunc) {
	validateThresholdPreds(path, entry, checks.ProcessCountPredFields, add)
	validateAbsoluteCheckPaths(path, entry, add, checks.CheckKeyExe, checks.CheckKeyExeDir)
}

// validateAbsoluteCheckPaths reports each named check field that is set to a
// relative path.
func validateAbsoluteCheckPaths(prefix string, fields map[string]any, add addFunc, keys ...string) {
	for _, key := range keys {
		if value := cfgval.String(fields[key]); value != "" && !filepath.IsAbs(value) {
			add("%s.%s must be an absolute path", prefix, key)
		}
	}
}

func validateSensorsCheck(path string, entry map[string]any, _ string, add addFunc) {
	validateStringFields(path, entry, add, checks.CheckKeyChip, checks.CheckKeyLabel)
	if validatePresentThresholds(path, entry, checks.SensorPredFields, add) == 0 {
		add("%s requires at least one of %s {op, value}", path, strings.Join(checks.SensorPredFields, "/"))
	}
}

func validateRAIDCheck(path string, entry map[string]any, _ string, add addFunc) {
	validatePresentThresholds(path, entry, checks.RaidPredFields, add)
	if array, present := entry[checks.CheckKeyArray]; present && cfgval.String(array) == "" {
		add("%s.%s must be a non-empty string", path, checks.CheckKeyArray)
	}
	if v, present := entry[checks.CheckKeySysfsChanges]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, path+"."+checks.CheckKeySysfsChanges)
		}
	}
}

func validateHardwareRAIDCheck(path string, entry map[string]any, _ string, add addFunc) {
	binary := cfgval.String(entry[checks.CheckKeyBinary])
	switch {
	case binary == "":
		add("%s.%s is required for a hardware RAID check", path, checks.CheckKeyBinary)
	case !filepath.IsAbs(binary):
		add("%s.%s path %q must be absolute", path, checks.CheckKeyBinary, binary)
	}
	validatePresentThresholds(path, entry, checks.HardwareRAIDPredFields, add)
}

func validateLVMCheck(path string, entry map[string]any, _ string, add addFunc) {
	validatePresentThresholds(path, entry, checks.LVMPredFields, add)
	volumeGroup := cfgval.String(entry[checks.CheckKeyVolumeGroup])
	logicalVolume := cfgval.String(entry[checks.CheckKeyLogicalVolume])
	if _, present := entry[checks.CheckKeyVolumeGroup]; present && volumeGroup == "" {
		add("%s.%s must be a non-empty string", path, checks.CheckKeyVolumeGroup)
	}
	if _, present := entry[checks.CheckKeyLogicalVolume]; present && logicalVolume == "" {
		add("%s.%s must be a non-empty string", path, checks.CheckKeyLogicalVolume)
	}
	if logicalVolume != "" && volumeGroup == "" {
		add("%s.%s requires %s", path, checks.CheckKeyLogicalVolume, checks.CheckKeyVolumeGroup)
	}
}

func validateConfigCheck(path string, entry map[string]any, _ string, add addFunc) {
	if err := checks.ValidateConfigFormat(entry); err != nil {
		add("%s: %v", path, err)
	}
	_, hasCommand := entry[checks.CheckKeyCommand]
	_, hasPath := entry[checks.CheckKeyPath]
	if !hasCommand && !hasPath {
		add("%s requires a command and/or path", path)
	}
	if hasCommand {
		validateCheckArgv(path, entry[checks.CheckKeyCommand], add)
		validateCommandUser(path, entry, add)
		validateExpectExit(path, entry, add)
	}
	if hasPath && !cfgval.IsNonEmptyStringList(entry[checks.CheckKeyPath]) {
		add("%s.path must be a string or non-empty list of strings", path)
	}
	if v, present := entry[checks.CheckKeyOnChange]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, path+"."+checks.CheckKeyOnChange)
		}
	}
	validateParsedCheck(path, checks.ValidateCommandIfExists(entry), add)
}

func validateNetSingleShotCheck(path string, entry map[string]any, _ string, add addFunc) {
	validateNetInterface(path+"."+checks.CheckKeyInterface, entry[checks.CheckKeyInterface], add)
	validateNetMetricCondition(path, cfgval.String(entry[checks.CheckKeyMetric]), entry, add)
}

// validateNetInterface requires one interface name for a net check. A list
// would pass a non-empty test, and the builder, which reads a single string,
// would then drop the check with a warning.
func validateNetInterface(path string, value any, add addFunc) {
	switch v := value.(type) {
	case nil:
	case string:
		if v != "" {
			return
		}
	default:
		add("%s must be a single interface name for a net check", path)
		return
	}
	add("%s is required for a net check", path)
}

func validateICMPSingleShotCheck(path string, entry map[string]any, _ string, add addFunc) {
	if cfgval.String(entry[checks.CheckKeyHost]) == "" {
		add("%s.host is required for an icmp check", path)
	}
	validatePositiveIntField(entry, checks.CheckKeyCount, path+"."+checks.CheckKeyCount, add)
	validateICMPMetricCondition(path, cfgval.String(entry[checks.CheckKeyMetric]), entry, add)
}

func validateSwapSingleShotCheck(path string, entry map[string]any, _ string, add addFunc) {
	validateSwapMetricCondition(path, cfgval.String(entry[checks.CheckKeyMetric]), entry, add)
}

func validateRouteCheck(path string, entry map[string]any, _ string, add addFunc) {
	if family := cfgval.String(entry[checks.CheckKeyFamily]); family != "" && family != checks.FamilyIPv4 && family != checks.FamilyIPv6 {
		add("%s.family must be %s", path, checks.RouteFamilySummary)
	}
	if v, present := entry[checks.CheckKeyInterface]; present {
		if _, ok := v.(string); !ok {
			add("%s.interface must be a single interface name for a route check", path)
		}
	}
}

// validateUSBCheck validates a usb check: a vendor:product device ID and/or a
// serial number. Both must be YAML strings, because an unquoted run of digits
// arrives as a number with its leading zeros already gone.
func validateUSBCheck(path string, entry map[string]any, _ string, add addFunc) {
	device, hasDevice := entry[checks.CheckKeyDevice]
	serial, hasSerial := entry[checks.CheckKeySerialNumber]
	if !hasDevice && !hasSerial {
		add("%s requires device (vendor:product) and/or serial_number for a usb check", path)
	}
	if hasDevice {
		id, _ := device.(string)
		if _, ok := checks.ParseUSBDeviceID(id); !ok {
			add("%s.device must be %s", path, checks.USBDeviceIDSummary)
		}
	}
	if text, _ := serial.(string); hasSerial && strings.TrimSpace(text) == "" {
		add("%s.serial_number must be a non-empty quoted string", path)
	}
}

func validateSQLiteCheck(path string, entry map[string]any, _ string, add addFunc) {
	if cfgval.String(entry[checks.CheckKeyPath]) == "" {
		add("%s.path is required for a sqlite check", path)
	}
	validateStringFields(path, entry, add, checks.CheckKeyPath)
	if v, present := entry[checks.CheckKeyQuick]; present {
		if _, ok := v.(bool); !ok {
			add(validationBooleanFormat, path+"."+checks.CheckKeyQuick)
		}
	}
}

func validateCommandUser(path string, entry map[string]any, add addFunc) {
	raw, present := entry[checks.CheckKeyUser]
	if !present {
		return
	}
	user, ok := raw.(string)
	if !ok || strings.TrimSpace(user) == "" {
		add("%s user must be a non-empty string", path)
	}
}

func validateFirewallRulesFields(prefix string, fields map[string]any, add addFunc) {
	if _, ok := checks.ParseFirewallBackend(cfgval.String(fields[checks.CheckKeyBackend])); !ok {
		add("%s.backend must be %s", prefix, checks.FirewallBackendSummary)
	}
	if v, present := fields[checks.CheckKeyMinRules]; present {
		n, ok := cfgval.Int(v)
		if !ok || n < 1 {
			add("%s.min_rules must be a positive integer", prefix)
		}
	}
}

// validateFailedUnitsFields validates a failed_units check: an optional init
// backend selector and an optional count predicate, which defaults to firing on
// any failed unit.
func validateFailedUnitsFields(prefix string, fields map[string]any, add addFunc) {
	if _, err := servicemgr.ParseBackend(cfgval.String(fields[checks.CheckKeyBackend])); err != nil {
		add("%s.backend must be %s", prefix, servicemgr.BackendInitSummary)
	}
	validatePresentThresholds(prefix, fields, checks.FailedUnitsPredFields, add)
}

// validateStaleMountsFields validates a stale_mounts check: its only field is
// an optional count predicate, which defaults to firing on any stale mount.
func validateStaleMountsFields(prefix string, fields map[string]any, add addFunc) {
	validatePresentThresholds(prefix, fields, checks.StaleMountsPredFields, add)
}

func validateLogindNamesFields(prefix string, fields map[string]any, add addFunc) {
	validatePresentThresholds(prefix, fields, checks.LogindNamesPredFields, add)
}

// validateSeatedSessionsFields validates a seated_sessions check: the count
// predicate and the optional class filter.
func validateSeatedSessionsFields(prefix string, fields map[string]any, add addFunc) {
	validateLogindNamesFields(prefix, fields, add)
	if _, err := cfgval.StrictStringList(fields[checks.CheckKeyClass]); err != nil {
		add("%s.class must be a string or a list of strings", prefix)
	}
}

// validateWebsocketFields validates a websocket check: a required url with a
// ws/wss/http/https scheme.
func validateWebsocketFields(prefix string, fields map[string]any, add addFunc) {
	validateTLSValue(prefix, checks.CheckTypeWebsocket, fields, add)
	validateHeadersField(prefix, fields, add)
	raw := cfgval.String(fields[checks.CheckKeyURL])
	if raw == "" {
		add("%s.url is required for a websocket check", prefix)
		return
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		add("%s.url %q is not a valid URL", prefix, raw)
		return
	}
	switch u.Scheme {
	case checks.URLSchemeWS, checks.URLSchemeWSS, checks.URLSchemeHTTP, checks.URLSchemeHTTPS:
	default:
		add("%s.url scheme must be %s", prefix, checks.WebsocketURLSchemeSummary)
	}
}

// validateMongoFields validates a mongodb-query check: a valid op and value, a
// coherent query shape (count via collection[+filter] / aggregate via
// collection+pipeline / command), JSON-parseable filter/pipeline/command, and a
// result path where one is needed.
func validateMongoFields(prefix string, fields map[string]any, add addFunc) {
	validateAssertionFields(prefix, fields, add)
	validateConnTLS(prefix, conn.ProtocolNameMongoDB, fields, add)
	validateConnStrings(prefix, fields, add, checks.CheckKeyAuthSource, checks.CheckKeyCollection)

	collection := cfgval.String(fields[checks.CheckKeyCollection])
	command := cfgval.String(fields[checks.CheckKeyCommand])
	pipeline := cfgval.String(fields[checks.CheckKeyPipeline])
	result := cfgval.String(fields[checks.CheckKeyResult])

	switch {
	case command != "":
		if collection != "" || pipeline != "" {
			add("%s: command cannot be combined with collection/pipeline", prefix)
		}
		if result == "" {
			add("%s.result is required with command", prefix)
		}
		validateMongoJSON(prefix, checks.CheckKeyCommand, command, add)
	case collection != "":
		requireCheckField(prefix, checks.CheckKeyDatabase, "a collection query", fields, add)
		filter := cfgval.String(fields[checks.CheckKeyFilter])
		if filter != "" {
			validateMongoJSON(prefix, checks.CheckKeyFilter, filter, add)
		}
		if pipeline != "" {
			if filter != "" {
				add("%s: filter cannot be combined with pipeline; use a $match stage", prefix)
			}
			if result == "" {
				add("%s.result is required with pipeline", prefix)
			}
			validateMongoJSON(prefix, checks.CheckKeyPipeline, pipeline, add)
		}
	default:
		add("%s requires a collection (+filter), a collection+pipeline, or a command", prefix)
	}
}

// validateInterfaceFields validates the optional egress-interface selection
// shared by network checks: `interface` is a string or a list of strings (a
// name/IP/MAC), and `interface_match` is any|all.
func validateInterfaceFields(prefix string, fields map[string]any, add addFunc) {
	if v, ok := fields[checks.CheckKeyInterface]; ok {
		switch t := v.(type) {
		case string:
		case []any:
			for _, e := range t {
				if _, ok := e.(string); !ok {
					add("%s.interface list entries must be strings (name/IP/MAC)", prefix)
					break
				}
			}
		default:
			add("%s.interface must be a string or a list of strings (name/IP/MAC)", prefix)
		}
	}
	if m := cfgval.String(fields[checks.CheckKeyInterfaceMatch]); m != "" && m != checks.InterfaceMatchAny && m != checks.InterfaceMatchAll {
		add("%s.interface_match %q must be %s", prefix, m, checks.InterfaceMatchSummary)
	}
}

// validateInfluxFields validates an influxdb-query check: a query, a valid op and
// a value, plus the language-specific target — InfluxQL needs a `database`, Flux
// needs an `org` and `token`.
func validateInfluxFields(prefix string, fields map[string]any, add addFunc) {
	requireCheckField(prefix, checks.CheckKeyQuery, "an influxdb-query check", fields, add)
	validateAssertionFields(prefix, fields, add)
	validateConnTLS(prefix, conn.ProtocolNameInfluxDB, fields, add)
	validateConnStrings(prefix, fields, add, checks.CheckKeyOrg, checks.CheckKeyToken, checks.CheckKeyColumn)
	language := cfgval.String(fields[checks.CheckKeyLanguage])
	if language == "" {
		language = checks.InfluxLanguageInfluxQL
	}
	switch language {
	case checks.InfluxLanguageInfluxQL:
		requireCheckField(prefix, checks.CheckKeyDatabase, "an influxql query", fields, add)
	case checks.InfluxLanguageFlux:
		requireCheckField(prefix, checks.CheckKeyOrg, "a flux query", fields, add)
		requireCheckField(prefix, checks.CheckKeyToken, "a flux query", fields, add)
	default:
		add("%s.language %q must be %s", prefix, language, checks.InfluxLanguageSummary)
	}
}

// validateMongoJSON validates the extended JSON of a filter, command or
// pipeline. The driver ignores what follows a complete document, so the JSON
// syntax is checked apart from the values the driver reads.
func validateMongoJSON(prefix, key, text string, add addFunc) {
	kind, open, parse := "object", "{", checks.ValidateMongoDocument
	if key == checks.CheckKeyPipeline {
		kind, open, parse = "array", "[", checks.ValidateMongoPipeline
	}
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, open) || !json.Valid([]byte(text)) {
		add("%s.%s must be a JSON %s", prefix, key, kind)
		return
	}
	if err := parse(text); err != nil {
		add("%s.%s: %v", prefix, key, err)
	}
}

// validateSQLFields validates a sql check: a known engine, a query, a valid op
// and value, plus engine-specific connection requirements.
func validateSQLFields(prefix string, fields map[string]any, add addFunc) {
	engine := cfgval.String(fields[checks.CheckKeyEngine])
	if _, ok := sqlEngines[engine]; !ok {
		add("%s.engine must be one of %s", prefix, checks.SQLEngineSummary)
	}
	requireCheckField(prefix, checks.CheckKeyQuery, "a sql check", fields, add)
	validateAssertionFields(prefix, fields, add)
	defaultsFile := cfgval.String(fields[checks.CheckKeyDefaultsFile])
	switch engine {
	case checks.SQLEngineSQLite:
		requireCheckField(prefix, checks.CheckKeyPath, "a sqlite sql check", fields, add)
		validateStringFields(prefix, fields, add, checks.CheckKeyPath)
	case checks.SQLEngineMySQL, checks.SQLEngineMariaDB:
		validateMySQLAccount(prefix, "a "+engine+" sql check", fields, add)
		validateConnTLS(prefix, engine, fields, add)
	case checks.SQLEnginePostgres:
		requireCheckField(prefix, checks.CheckKeyUser, "a "+engine+" sql check", fields, add)
		validateConnTLS(prefix, engine, fields, add)
		validateConnStrings(prefix, fields, add)
	}
	if defaultsFile != "" && !checks.IsMySQLEngine(engine) {
		add("%s.%s applies to mysql and mariadb sql checks only", prefix, checks.CheckKeyDefaultsFile)
	}
	if raw, present := fields[checks.CheckKeyAbsentValue]; present {
		if engine != checks.SQLEngineSQLite {
			add("%s.%s applies to sqlite sql checks only", prefix, checks.CheckKeyAbsentValue)
		}
		switch raw.(type) {
		case nil, map[string]any, []any:
			add("%s.%s must be a scalar: the result the query stands for while the database file does not exist", prefix, checks.CheckKeyAbsentValue)
		}
	}
}

// validateMySQLAccount validates how a mysql/mariadb check (sql, replication)
// authenticates: a defaults_file supplies the account (root when it names
// none), the way the mysql client run by root connects; without one the check
// must name its user. what names the check, with its article.
func validateMySQLAccount(prefix, what string, fields map[string]any, add addFunc) {
	if cfgval.String(fields[checks.CheckKeyDefaultsFile]) == "" {
		requireCheckField(prefix, checks.CheckKeyUser, what+" without a defaults_file", fields, add)
	}
	validateConnStrings(prefix, fields, add)
	validateAbsoluteCheckPaths(prefix, fields, add, checks.CheckKeyDefaultsFile)
}

// validateReplicationFields validates a replication check: a mysql/mariadb
// engine (defaulting to mariadb), a user or a defaults_file, optional
// connection scope, an optional behind {op, value} lag bound, and the source
// account (source_defaults_file) that a pending_bytes bound needs.
func validateReplicationFields(prefix string, fields map[string]any, add addFunc) {
	if engine := cfgval.String(fields[checks.CheckKeyEngine]); engine != "" &&
		engine != checks.SQLEngineMySQL && engine != checks.SQLEngineMariaDB {
		add("%s.engine must be mysql or mariadb for a replication check", prefix)
	}
	validateMySQLAccount(prefix, "a replication check", fields, add)
	validateStringFields(prefix, fields, add, checks.CheckKeyConnection)
	validateConnTLS(prefix, conn.ProtocolNameMySQL, fields, add)
	validatePresentThresholds(prefix, fields, checks.ReplicationPredFields, add)
	validateAbsoluteCheckPaths(prefix, fields, add, checks.CheckKeySourceDefaultsFile)
	if _, hasPending := fields[checks.CheckKeyPendingBytes]; hasPending &&
		cfgval.String(fields[checks.CheckKeySourceDefaultsFile]) == "" {
		add("%s.%s requires %s", prefix, checks.CheckKeyPendingBytes, checks.CheckKeySourceDefaultsFile)
	}
}

// requireCheckField reports the shared "field is required" issue when the check
// left key empty. what completes the sentence and carries its own article, e.g.
// "an http check" or "a sqlite sql check", so the message names the check type
// the operator wrote rather than a generic one.
func requireCheckField(prefix, key, what string, fields map[string]any, add addFunc) {
	if cfgval.String(fields[key]) == "" {
		add("%s.%s is required for %s", prefix, key, what)
	}
}

func validateAssertionFields(prefix string, fields map[string]any, add addFunc) {
	if _, _, err := checks.ParseAssertion(fields, prefix, "", true); err != nil {
		add("%s", err)
	}
}

// validateCertFields validates a cert check at prefix: exactly one of host (a
// live TLS endpoint) or path (a PEM file), optional valid TCP port, optional
// positive expires_in_days, and boolean toggles. New certificate conditions add
// here.
func validateCertFields(prefix string, fields map[string]any, add addFunc) {
	host := cfgval.String(fields[checks.CheckKeyHost])
	path := cfgval.String(fields[checks.CheckKeyPath])
	switch {
	case host == "" && path == "":
		add("%s requires a host or a path", prefix)
	case host != "" && path != "":
		add("%s.host and %s.path are mutually exclusive", prefix, prefix)
	}
	validateStringFields(prefix, fields, add, checks.CheckKeyPath)
	if v, present := fields[checks.CheckKeyServerName]; present {
		if _, ok := v.(string); !ok {
			add("%s.server_name must be a string (SNI + hostname to verify)", prefix)
		}
	}
	// A PEM file has no endpoint: port and server_name only make sense with host.
	if host == "" && path != "" {
		for _, key := range []string{checks.CheckKeyPort, checks.CheckKeyServerName} {
			if _, present := fields[key]; present {
				add("%s.%s does not apply to a PEM file path", prefix, key)
			}
		}
	}
	validateCertOptions(prefix, fields, checks.CheckKeyExpiresInDays,
		[]string{checks.CheckKeyOnAlgorithmChange, checks.CheckKeyOnIssuerChange, checks.CheckKeyOnChange, checks.CheckKeyCertVerify}, add)
}

// validateCertOptions validates the expiry window and the boolean switches of a
// certificate inspection. The cert check and an https http check name them
// differently but read them the same way: a window that is not a positive
// integer reads as 0 and turns the expiry warning off, and a switch that is not
// a boolean reads as false.
func validateCertOptions(prefix string, fields map[string]any, expiresKey string, boolKeys []string, add addFunc) {
	if v, present := fields[expiresKey]; present {
		if n, ok := cfgval.Int(v); !ok || n < 1 {
			add("%s.%s must be a positive integer", prefix, expiresKey)
		}
	}
	for _, key := range boolKeys {
		if v, present := fields[key]; present {
			if _, ok := v.(bool); !ok {
				add(validationBooleanFormat, prefix+"."+key)
			}
		}
	}
}

// validateDiskIOFields validates a diskio check: a required block device name
// and at least one rate predicate.
func validateDiskIOFields(prefix string, fields map[string]any, add addFunc) {
	requireCheckField(prefix, checks.CheckKeyDevice, "a diskio check (e.g. sda, nvme0n1)", fields, add)
	validateStringFields(prefix, fields, add, checks.CheckKeyDevice)
	validateThresholdPreds(prefix, fields, checks.DiskIOPredFields, add)
}

// validatePressureFields validates a pressure (PSI) check: a required resource
// (cpu, memory or io) and at least one some_*/full_* stall predicate.
func validatePressureFields(prefix string, fields map[string]any, add addFunc) {
	switch cfgval.String(fields[checks.CheckKeyResource]) {
	case checks.PressureResourceCPU, checks.PressureResourceMemory, checks.PressureResourceIO:
	default:
		add("%s.resource must be %s for a pressure check", prefix, checks.PressureResourceSummary)
	}
	validateThresholdPreds(prefix, fields, checks.PressurePredFields, add)
}

// validateCheckPort requires the port key; its range is validated once by
// validateSingleShotCheckFields for every check type.
func validateCheckPort(path string, entry map[string]any, typ string, add addFunc) {
	if _, present := entry[checks.CheckKeyPort]; !present {
		add("%s.port is required for a %s check", path, typ)
	}
}

func validateSMBSessionsCheck(path string, entry map[string]any, _ string, add addFunc) {
	if err := checks.SMBSessionConfigFromEntry(entry).Validate(); err != nil {
		add("%s: %s", path, err)
	}
	validateThresholdPreds(path, entry, checks.SMBSessionPredFields, add)
}
