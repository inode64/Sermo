package checks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/conn"
	"sermo/internal/netutil"
)

// connCheck probes a server over a connection protocol (mysql, …): it connects,
// authenticates and verifies the server responds. The protocol comes from the
// conn registry, keyed by the check type, so new protocols need no change here.
// probe defaults to proto.Probe and is injectable for tests.
type connCheck struct {
	base
	proto conn.Protocol
	cfg   conn.Config
	probe func(context.Context, conn.Config) (conn.Result, error)
	// onChange alerts when the server's fingerprint (Result.Extra[conn.ExtraKeyFingerprint],
	// e.g. an SSH host key) changes between cycles. onVersionChange alerts when the
	// server's version identity changes (its reported version, or the connection
	// greeting banner for protocols that have no version — smtp/imap/pop/ftp).
	// state holds the previous values; being a pointer, it survives across cycles
	// while the check instance is reused by a service worker or host watch. A
	// config reload/worker rebuild creates a fresh baseline, like the cert check.
	onChange        bool
	onVersionChange bool
	state           *connState
	// expect holds optional response assertions: each compares a field of the
	// probe Result ("version" or a Result.Extra key) against a value with a
	// shared operator. All must hold for the check to pass (additive to the
	// liveness probe). Reuses the expect_json assertion shape and valueMatcher.
	expect []jsonAssertion
	// expectGrades are the kept `levels:` tiers: each restates some expect
	// fields with a looser bound and raises a failure that breaches it too.
	expectGrades grades[[]jsonAssertion]
	// latencyAssertion optionally compares the probe's response time in ms
	// (expect_latency), like the http check.
	latencyAssertion valueMatcher
	// increases optionally bounds how far a numeric probe field may rise within
	// window (max_increase + within) — a key count, a queue depth, a connection
	// total. Evaluated after expect, so both a level and a growth bound can fail
	// the check. clock is injectable for tests.
	increases []fieldIncrease
	window    time.Duration
	clock     func() time.Time
	// ifaces optionally pins the probe to one or more egress interfaces
	// (name/IP/MAC); ifaceAll requires every one to succeed (else any).
	ifaces   []string
	ifaceAll bool
}

type connState struct {
	primed          bool
	lastFingerprint string
	lastVersion     string
}

// A banner can carry text that changes with the connection and not with the
// software: an RFC 5322 date (Exim and Sendmail by default) or an RFC 1939 APOP
// timestamp. Left in, on_version_change would fail every cycle.
var (
	bannerDateRE = regexp.MustCompile(`(?:(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun), +)?\d{1,2} +` +
		`(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) +\d{4} +\d{2}:\d{2}(?::\d{2})?` +
		`(?: +(?:[+-]\d{4}|[A-Z]{2,4}))?(?: +\([A-Za-z ]+\))?`)
	bannerAPOPTimestampRE = regexp.MustCompile(`<[^<>\s]+@[^<>\s]+>`)
)

// versionIdentity is the string tracked for on_version_change: the protocol's
// reported version, or the connection greeting banner when it has none (so
// smtp/imap/pop/ftp, which expose only a greeting, still detect version changes).
func versionIdentity(res conn.Result) string {
	if res.Version != "" {
		return res.Version
	}
	banner := bannerDateRE.ReplaceAllString(res.Extra[conn.ExtraKeyGreeting], "")
	return strings.TrimSpace(bannerAPOPTimestampRE.ReplaceAllString(banner, ""))
}

func trimConnResult(res conn.Result) conn.Result {
	res.Version = strings.TrimSpace(res.Version)
	res.Failure = strings.TrimSpace(res.Failure)
	if len(res.Extra) == 0 {
		return res
	}
	extra := make(map[string]string, len(res.Extra))
	for k, v := range res.Extra {
		extra[k] = strings.TrimSpace(v)
	}
	res.Extra = extra
	return res
}

func (c connCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start

	res, elapsed, perIface, err := c.probeResult(ctx)
	addr := targetAddress(c.resultTarget(res))
	if err != nil {
		r := c.base.unavailableResult(fmt.Sprintf("%s %s: %v", c.proto.Name(), addr, err), start)
		r.Data = c.resultData(0, perIface, res)
		delete(r.Data, DataKeyLatencyMS)
		return r
	}
	if res.Busy {
		// The server answered it cannot serve now. Return before the change
		// and growth state: a refusal carries no version or counters, so it must
		// neither read as a version change nor advance a max_increase window.
		r := c.base.busyResult(fmt.Sprintf("%s %s: %s", c.proto.Name(), addr, res.Failure), start)
		r.Data = c.resultData(elapsed, perIface, res)
		return r
	}
	// Sample every cycle, whatever on_change or expect decide: a window that
	// skipped the cycles where they failed would measure growth across a gap.
	growths := sampleFieldIncreases(c.increases, c.window, c.clock, func(inc fieldIncrease) (any, bool) {
		value, ok := res.Extra[inc.field]
		return value, ok
	})
	if problems, extra, changed := c.changed(res); changed {
		r := c.result(false, fmt.Sprintf("%s %s: %s", c.proto.Name(), addr, strings.Join(problems, "; ")), start)
		r.Data = c.resultData(elapsed, perIface, res)
		maps.Copy(r.Data, extra)
		// A move into a state the check accepts is news, not a fault: restarting
		// a container that just turned healthy undoes the recovery it reports.
		// A version change is excluded because rules are written to act on it.
		_, versionChanged := extra[DataKeyVersionOld]
		if accepted, _, _ := c.evaluateResponse(res, elapsed, addr); accepted && !versionChanged {
			r.ActionBlocked = true
		}
		return r
	}
	ok, msg, unavailable := c.evaluateResponse(res, elapsed, addr)
	if ok {
		if fail, missing := increaseFailure(growths); fail != "" {
			ok, unavailable = false, missing
			msg = fmt.Sprintf("%s %s: %s", c.proto.Name(), addr, fail)
		}
	}
	r := c.result(ok, msg, start)
	r.Unavailable = unavailable
	r = gradeExpectResult(r, c.expectGrades, res)
	r.Data = c.resultData(elapsed, perIface, res)
	if r.Observation() == ObservationHealthy {
		r.Data[DataKeySummary] = "Probe succeeded"
	}
	r.Data = increaseData(r.Data, growths, c.window)
	return r
}

// resultTarget keeps messages and structured data on the same endpoint when a
// protocol selects its peer dynamically (for example, DNS via resolv.conf).
func (c connCheck) resultTarget(res conn.Result) (socket, host string, port int) {
	if res.TargetHost != "" {
		return "", res.TargetHost, res.TargetPort
	}
	return c.cfg.Socket, c.cfg.Host, c.cfg.Port
}

// targetAddress renders a probe target for messages and result data: a Unix
// socket names itself, otherwise it is host:port. Shared with the clock check so
// both report a target the same way.
func targetAddress(socket, host string, port int) string {
	if socket != "" {
		return socket
	}
	return netutil.JoinHostPort(host, port)
}

func (c connCheck) probeResult(ctx context.Context) (conn.Result, time.Duration, map[string]any, error) {
	probe := c.probe
	if probe == nil {
		probe = c.proto.Probe
	}
	var res conn.Result
	var elapsed time.Duration
	var hasProtocolFailure bool
	_, perIface, err := tryInterfaces(ctx, c.ifaces, c.ifaceAll, func(ctx context.Context, iface string) error {
		cfg := c.cfg
		cfg.Interface = iface
		t0 := time.Now()
		r, e := probe(ctx, cfg)
		if e != nil {
			if !hasProtocolFailure {
				res = r
			}
			return e
		}
		took := time.Since(t0)
		r = trimConnResult(r)
		if r.Failure != "" {
			// A protocol verdict is a failed interface match, but it is not a
			// transport error: retain its structured evidence so Run can report a
			// normal negative result instead of marking the observation unavailable.
			res, elapsed, hasProtocolFailure = r, took, true
			return errors.New(r.Failure)
		}
		// any-match returns on the first success, so there is only one. all-match
		// runs every interface; report the worst (slowest) path, mirroring the
		// icmp check's "report the worst path" so latency reflects the bottleneck.
		if !c.ifaceAll || took >= elapsed {
			res, elapsed = r, took
		}
		return nil
	})
	if err != nil && hasProtocolFailure {
		// With any-match, an authoritative negative verdict is more informative
		// than a later transport error when no interface succeeds. Returning nil
		// here lets evaluateResponse preserve Failure and Extra as that verdict.
		err = nil
	}
	return res, elapsed, perIface, err
}

func (c connCheck) changed(res conn.Result) (problems []string, extra map[string]any, changed bool) {
	if !c.onChange && !c.onVersionChange {
		return nil, nil, false
	}
	const connChangeExtraInitialCapacity = 2

	extra = make(map[string]any, connChangeExtraInitialCapacity)
	// An observation that carries no identity cannot be compared as one, and must
	// not overwrite the identity already on record. A D-Bus name that is
	// activatable but not currently activated answers without an owner, and several
	// probes read their version best effort, so treating "" as an identity would
	// report a change every time such a service started or stopped on demand or an
	// INFO failed — and again on the first real reading, against a baseline that was
	// never observed.
	track := func(identity string, last *string, key, oldKey string) {
		if identity == "" {
			return
		}
		if c.state.primed && *last != "" && identity != *last {
			problems = append(problems, fmt.Sprintf("%s changed (%s -> %s)", key, *last, identity))
			extra[oldKey] = *last
		}
		*last, extra[key] = identity, identity
	}
	if c.onChange {
		track(res.Extra[conn.ExtraKeyFingerprint], &c.state.lastFingerprint, DataKeyFingerprint, DataKeyFingerprintOld)
	}
	if c.onVersionChange {
		track(versionIdentity(res), &c.state.lastVersion, DataKeyVersion, DataKeyVersionOld)
	}
	primed := c.state.primed
	c.state.primed = true
	return problems, extra, primed && len(problems) > 0
}

func (c connCheck) evaluateResponse(res conn.Result, elapsed time.Duration, addr string) (bool, string, bool) {
	msg := fmt.Sprintf("%s %s ok", c.proto.Name(), addr)
	if res.Version != "" {
		msg += " (" + res.Version + ")"
	}
	ok := true
	unavailable := false
	if res.Failure != "" {
		ok, msg = false, fmt.Sprintf("%s %s: %s", c.proto.Name(), addr, res.Failure)
	} else if fail, missing := c.evalExpect(res); fail != "" {
		ok, msg = false, fmt.Sprintf("%s %s: %s", c.proto.Name(), addr, fail)
		unavailable = missing
	}
	if ok && c.latencyAssertion.op != "" {
		ms := strconv.FormatInt(elapsed.Milliseconds(), numericBaseDecimal)
		pass, lerr := c.latencyAssertion.compare(ms)
		switch {
		case lerr != nil:
			ok, msg = false, fmt.Sprintf("%s %s: latency: %v", c.proto.Name(), addr, lerr)
		case !pass:
			ok, msg = false, fmt.Sprintf("%s %s: latency %sms not %s %s", c.proto.Name(), addr, ms, c.latencyAssertion.op, c.latencyAssertion.value)
		}
	}
	return ok, msg, unavailable
}

func (c connCheck) resultData(elapsed time.Duration, perIface map[string]any, res conn.Result) map[string]any {
	data := map[string]any{DataKeyProtocol: c.proto.Name(), DataKeyLatencyMS: elapsed.Milliseconds()}
	socket, host, port := c.resultTarget(res)
	if socket != "" {
		data[DataKeySocket] = socket
	} else {
		data[DataKeyHost], data[DataKeyPort] = host, port
	}
	if perIface != nil {
		data[DataKeyInterfaces] = perIface
	}
	if res.Version != "" {
		data[DataKeyVersion] = res.Version
	}
	for k, v := range res.Extra {
		data[k] = v
	}
	return data
}

// expectField returns the probe value an expect assertion reads: "version" (the
// Result.Version) or a key of Result.Extra. Several probes read the version best
// effort, so an empty one is a field the probe did not return.
func expectField(res conn.Result, path string) (string, bool) {
	if path == DataKeyVersion {
		return res.Version, res.Version != ""
	}
	v, ok := res.Extra[path]
	return v, ok
}

// gradeExpectResult raises a failed check to the highest tier one of whose looser
// assertions fails too. A field the probe did not return, or one a tier cannot
// compare (not a number), never escalates: the base failure already reports it.
func gradeExpectResult(r Result, tiers grades[[]jsonAssertion], res conn.Result) Result {
	if len(tiers) == 0 || r.Observation() != ObservationFailing {
		return r
	}
	return raiseSeverity(r, tiers.highest(func(assertions []jsonAssertion) bool {
		for _, a := range assertions {
			got, ok := expectField(res, a.path)
			if !ok {
				continue
			}
			if pass, err := a.compare(got); err == nil && !pass {
				return true
			}
		}
		return false
	}))
}

// evalExpect checks every configured assertion against the probe result and
// returns the first failure ("" when all hold or none are configured), plus
// whether the value needed to evaluate it was unavailable. A field is "version"
// (the Result.Version) or a key of Result.Extra.
func (c connCheck) evalExpect(res conn.Result) (string, bool) {
	for _, a := range c.expect {
		got, ok := expectField(res, a.path)
		if !ok {
			return fmt.Sprintf("field %q not available", a.path), true
		}
		ok, err := a.compare(got)
		if err != nil {
			return fmt.Sprintf("%s: %v", a.path, err), true
		}
		if !ok {
			return fmt.Sprintf("%s %q %s %q not satisfied", a.path, got, a.op, a.value), false
		}
	}
	return "", false
}

// buildConnCheck builds a connection-protocol check for a registered protocol.
// The password arrives already resolved from ${env:...} by the config loader.
func buildConnCheck(b base, proto conn.Protocol, entry map[string]any) (Check, string) {
	protoName := proto.Name()
	cfg := databaseConnectionConfig(entry)
	if cfg.User == "" && proto.RequiresUser() {
		return nil, protoName + " check requires a user"
	}
	cfg.Port = connectionPort(entry)
	cfg.Socket = cfgval.AsString(entry[CheckKeySocket])
	cfg.Query = cfgval.AsString(entry[CheckKeyQuery])
	// connCheck.Run replaces cfg.Interface per attempt from the interface set; it
	// pins the probe's egress (SO_BINDTODEVICE) on multi-homed hosts.
	if err := configureConnProtocol(&cfg, protoName, entry); err != nil {
		return nil, err.Error()
	}
	cfg = conn.Resolve(proto, cfg)
	c := connCheck{base: b, proto: proto, cfg: cfg}
	// Optional response assertions: a mapping of field -> value | {op, value},
	// compared against the probe Result (version / Extra) — works for any protocol.
	expect, ewarn := parseAssertionMap(entry[CheckKeyExpect], CheckKeyExpect)
	if ewarn != "" {
		return nil, protoName + " check: " + ewarn
	}
	c.expect = expect
	c.expectGrades = parseGrades(b.levels, func(tier map[string]any) ([]jsonAssertion, bool) {
		assertions, warn := parseAssertionMap(tier[CheckKeyExpect], CheckKeyExpect)
		return assertions, warn == "" && len(assertions) > 0
	})
	lop, lval, lwarn := parseExpectLatency(entry)
	if lwarn != "" {
		return nil, protoName + " check: " + lwarn
	}
	c.latencyAssertion = newValueMatcher(lop, lval)
	increases, window, iwarnMax := parseFieldIncreases(entry, nil)
	if iwarnMax != "" {
		return nil, protoName + " check: " + iwarnMax
	}
	c.increases, c.window = increases, window
	c.onChange = cfgval.Bool(entry[CheckKeyOnChange])
	c.onVersionChange = cfgval.Bool(entry[CheckKeyOnVersionChange])
	if c.onChange || c.onVersionChange {
		c.state = &connState{}
	}
	c.ifaces = cfgval.StringList(entry[CheckKeyInterface])
	all, iwarn := parseInterfaceMatch(entry)
	if iwarn != "" {
		return nil, protoName + " check: " + iwarn
	}
	c.ifaceAll = all
	return c, ""
}

func baseConnectionConfig(entry map[string]any) conn.Config {
	cfg := conn.Config{
		Host:      cfgval.AsString(entry[CheckKeyHost]),
		User:      cfgval.AsString(entry[CheckKeyUser]),
		Password:  cfgval.AsString(entry[CheckKeyPassword]),
		TLS:       tlsString(entry[CheckKeyTLS]),
		Interface: firstInterface(entry),
	}
	return cfg
}

func databaseConnectionConfig(entry map[string]any) conn.Config {
	cfg := baseConnectionConfig(entry)
	cfg.Database = cfgval.AsString(entry[CheckKeyDatabase])
	return cfg
}

// connectionPort is the check's own port, or 0 to let the protocol's default
// apply.
func connectionPort(entry map[string]any) int {
	if port, ok := cfgval.Int(entry[CheckKeyPort]); ok {
		return port
	}
	return 0
}

func preparedConnectionConfig(protocol string, cfg conn.Config, entry map[string]any) conn.Config {
	cfg.Port = connectionPort(entry)
	if _, resolved, ok := conn.Prepare(protocol, cfg); ok {
		return resolved
	}
	return cfg
}

func configureConnProtocol(cfg *conn.Config, protoName string, entry map[string]any) error {
	switch protoName {
	case conn.ProtocolNameDNS:
		return configureDNS(cfg, entry)
	case conn.ProtocolNameDHCP:
		return configureDHCP(cfg, entry)
	case conn.ProtocolNameMQTT:
		if err := conn.ValidateMQTTCredentials(cfg.User, cfg.Password); err != nil {
			return fmt.Errorf("mqtt check: %w", err)
		}
	case conn.ProtocolNameDHClient:
		setConnQuery(cfg, entry, CheckKeyLeaseFile)
	case conn.ProtocolNameOpenVPN:
		return configureOpenVPN(cfg, entry)
	case conn.ProtocolNameMongoDB:
		setConnParam(cfg, conn.ParamKeyAuthSource, cfgval.AsString(entry[CheckKeyAuthSource]))
	case conn.ProtocolNameSMTPAcceptance:
		return configureSMTPAcceptance(cfg, entry)
	case conn.ProtocolNameFPM:
		setConnQuery(cfg, entry, CheckKeyStatusPath)
	case conn.ProtocolNameNUT:
		setConnQuery(cfg, entry, CheckKeyUPS)
	case conn.ProtocolNameDocker:
		setConnQuery(cfg, entry, CheckKeyContainer)
		if err := DockerMemoryFields(entry); err != nil {
			return err
		}
		if cfgval.Bool(entry[CheckKeyMemory]) {
			setConnParam(cfg, conn.ParamKeyDockerMemory, conn.ParamValueTrue)
		}
	case conn.ProtocolNameRPCBind:
		params := RPCBindParams(entry)
		if err := conn.ValidateRPCBindParams(params); err != nil {
			return fmt.Errorf("rpcbind check: %w", err)
		}
		for key, value := range params {
			setConnParam(cfg, key, value)
		}
	case conn.ProtocolNameLibvirt:
		setConnParam(cfg, conn.ParamKeyDomain, cfgval.AsString(entry[CheckKeyDomain]))
		setConnParam(cfg, conn.ParamKeyNetwork, cfgval.AsString(entry[CheckKeyNetwork]))
	case conn.ProtocolNameDBus:
		cfg.Socket = conn.DBusAddress(cfgval.AsString(entry[CheckKeySocket]), cfgval.AsString(entry[CheckKeyQuery]))
		for _, field := range DBusTargetStringFields() {
			setConnParam(cfg, field, cfgval.AsString(entry[field]))
		}
		if cfgval.Bool(entry[CheckKeyDBusRequireOwner]) {
			setConnParam(cfg, conn.ParamKeyDBusRequireOwner, conn.ParamValueTrue)
		}
		if err := conn.ValidateDBusTarget(DBusTargetFromEntry(entry)); err != nil {
			return fmt.Errorf("dbus check: %w", err)
		}
	case conn.ProtocolNameAvahi:
		cfg.Socket = conn.DBusAddress(cfgval.AsString(entry[CheckKeySocket]), cfgval.AsString(entry[CheckKeyQuery]))
	}
	return nil
}

func configureSMTPAcceptance(cfg *conn.Config, entry map[string]any) error {
	for _, field := range SMTPAcceptanceUnsupportedFields() {
		if _, present := entry[field]; present {
			return fmt.Errorf("%s check does not support %s", conn.ProtocolNameSMTPAcceptance, field)
		}
	}

	envelope, err := conn.ParseSMTPAcceptanceEnvelope(
		cfgval.AsString(entry[CheckKeyHelo]),
		cfgval.AsString(entry[CheckKeyMailFrom]),
		cfgval.AsString(entry[CheckKeyRecipient]),
		cfgval.AsString(entry[CheckKeyStartTLS]),
	)
	if err != nil {
		return fmt.Errorf("%s check: %w", conn.ProtocolNameSMTPAcceptance, err)
	}

	cfg.Host = envelope.RecipientDomain
	setConnParam(cfg, conn.ParamKeySMTPHelo, envelope.Helo)
	setConnParam(cfg, conn.ParamKeySMTPMailFrom, envelope.MailFrom)
	setConnParam(cfg, conn.ParamKeySMTPRecipient, envelope.Recipient)
	setConnParam(cfg, conn.ParamKeySMTPStartTLS, envelope.StartTLS)
	return nil
}

// SMTPAcceptanceUnsupportedFields returns fields whose ordinary connection
// meaning would conflict with the recipient-derived MX target and STARTTLS
// policy of an SMTP acceptance check.
func SMTPAcceptanceUnsupportedFields() [7]string {
	return [7]string{
		CheckKeyHost, CheckKeySocket, CheckKeyUser, CheckKeyPassword,
		CheckKeyDatabase, CheckKeyQuery, CheckKeyTLS,
	}
}

// DBusTargetStringFields returns the string-valued YAML fields that define a
// named D-Bus target. It returns an array copy so callers cannot alter the
// canonical check schema. require_owner is validated and copied separately as
// a boolean.
func DBusTargetStringFields() [5]string {
	return [5]string{
		CheckKeyDBusBusName,
		CheckKeyDBusObjectPath,
		CheckKeyDBusProbe,
		CheckKeyDBusInterface,
		CheckKeyDBusProperty,
	}
}

// DBusTargetFromEntry reads the named D-Bus target from a check entry. Field
// type errors remain the configuration validator's responsibility.
func DBusTargetFromEntry(entry map[string]any) conn.DBusTarget {
	return conn.DBusTarget{
		BusName:       cfgval.AsString(entry[CheckKeyDBusBusName]),
		ObjectPath:    cfgval.AsString(entry[CheckKeyDBusObjectPath]),
		Probe:         cfgval.AsString(entry[CheckKeyDBusProbe]),
		DBusInterface: cfgval.AsString(entry[CheckKeyDBusInterface]),
		Property:      cfgval.AsString(entry[CheckKeyDBusProperty]),
		RequireOwner:  cfgval.Bool(entry[CheckKeyDBusRequireOwner]),
	}
}

func configureDNS(cfg *conn.Config, entry map[string]any) error {
	if err := conn.ValidateDNSQuery(cfg.Query); err != nil {
		return fmt.Errorf("dns check: %w", err)
	}
	if qtype := cfgval.AsString(entry[CheckKeyQType]); qtype != "" {
		_, name, err := conn.ParseDNSQType(qtype)
		if err != nil {
			return fmt.Errorf("dns check: %w", err)
		}
		setConnParam(cfg, conn.ParamKeyQType, name)
	}
	if !cfgval.Bool(entry[CheckKeyResolvconf]) {
		return nil
	}
	if cfgval.AsString(entry[CheckKeyHost]) != "" {
		return errors.New("dns check: host and resolvconf are mutually exclusive")
	}
	setConnParam(cfg, conn.ParamKeyResolvconf, conn.ParamValueTrue)
	return nil
}

func configureDHCP(cfg *conn.Config, entry map[string]any) error {
	mac := cfgval.AsString(entry[CheckKeyMAC])
	if err := conn.ValidateDHCPMAC(mac); err != nil {
		return fmt.Errorf("dhcp check: %w", err)
	}
	setConnParam(cfg, conn.ParamKeyMAC, mac)
	return nil
}

func configureOpenVPN(cfg *conn.Config, entry map[string]any) error {
	transport, err := OpenVPNTransport(entry)
	if err != nil {
		return fmt.Errorf("openvpn check: %w", err)
	}
	setConnParam(cfg, conn.ParamKeyTransport, transport)
	return nil
}

// OpenVPNTransport reads an openvpn check's transport, or "" when it declares
// none and the probe picks its default.
func OpenVPNTransport(entry map[string]any) (string, error) {
	transport := strings.ToLower(cfgval.String(entry[CheckKeyTransport]))
	switch transport {
	case "", conn.TransportUDP, conn.TransportTCP:
		return transport, nil
	default:
		return "", fmt.Errorf("%s must be %s, got %q", CheckKeyTransport, conn.TransportSummary, transport)
	}
}

func setConnQuery(cfg *conn.Config, entry map[string]any, key string) {
	if value := cfgval.AsString(entry[key]); value != "" {
		cfg.Query = value
	}
}

func setConnParam(cfg *conn.Config, key, value string) {
	if value == "" {
		return
	}
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params[key] = value
}

// tlsString reads a tls field that may be a YAML bool (true/false) or a string
// (e.g. "skip-verify").
func tlsString(v any) string {
	switch t := v.(type) {
	case bool:
		return strconv.FormatBool(t)
	case string:
		return t
	default:
		return ""
	}
}
