package config

import (
	"fmt"
	"testing"

	"sermo/internal/checks"
)

func TestValidateSocketOnlyConnectionRejectsHostAndPort(t *testing.T) {
	for _, typ := range []string{"acpid", "fail2ban", "lvmpolld"} {
		t.Run(typ, func(t *testing.T) {
			issues := validateService(t, fmt.Sprintf(`
name: svc
service: svc
policy: { cooldown: 5m }
checks:
  local: { type: %s, host: 192.0.2.1, port: 1234 }
`, typ))
			mustHave(t, issues, "local.host is not supported by a socket-only connection check")
			mustHave(t, issues, "local.port is not supported by a socket-only connection check")
		})
	}
}

func TestValidateRAIDSysfsChangesMustBeBoolean(t *testing.T) {
	check := func(value string) []Issue {
		return validateService(t, `
name: svc
service: svc
policy: { cooldown: 5m }
checks:
  md: { type: raid, array: md0, sysfs_changes: `+value+` }
`)
	}
	mustHave(t, check(`"yes"`), "checks.md.sysfs_changes must be a boolean")
	mustNotHave(t, check("true"), "sysfs_changes")
}

func TestValidateExpectStatusShapes(t *testing.T) {
	check := func(expect string) []Issue {
		return validateService(t, `
name: svc
service: svc
policy: { cooldown: 5m }
checks:
  h: { type: http, url: "http://x", expect_status: `+expect+` }
`)
	}
	// Valid shapes produce no expect_status issue.
	for _, ok := range []string{`200`, `"2xx"`, `[200, "3xx"]`, `{op: "<", value: 500}`} {
		mustNotHave(t, check(ok), "expect_status")
	}
	mustHave(t, check(`999nope`), "expect_status")
	mustHave(t, check(`[200, bogus]`), "expect_status")
	mustHave(t, check(`[]`), "expect_status")

	// A host watch takes the same field and has no resolved tree of its own.
	watch := func(expect any) map[string]any {
		return watchConfig("web", map[string]any{"type": checks.CheckTypeHTTP, "url": "http://x", "expect_status": expect})
	}
	assertNoWatchIssues(t, watch([]any{200, "3xx"}))
	assertWatchIssues(t, watch("2xx,3xx"), "expect_status")
	assertWatchIssues(t, watch([]any{200, 99}), "expect_status")
}

// The builder refuses the certificate options of a plain http URL, so the check
// was accepted here and never ran.
func TestValidateHTTPCertOptionsRequireHTTPS(t *testing.T) {
	check := func(url, option string) []Issue {
		return validateService(t, `
name: svc
service: svc
checks:
  h: { type: http, url: "`+url+`", `+option+` }
`)
	}
	for _, option := range []string{"cert_expires_in_days: 14", "cert_on_change: true", "cert_verify: false"} {
		mustHave(t, check("http://x/health", option), "checks.h cert_* options require an https url")
		mustNotHave(t, check("https://x/health", option), "https url")
	}
	mustNotHave(t, check("http://x/health", "expect_status: 200"), "https url")
}

func TestValidateCountCheck(t *testing.T) {
	bad := validateService(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  no-path: { type: count, count: { op: ">", value: 1 } }
  bad-kind: { type: count, path: /var/log, of: pipe, count: { op: ">", value: 1 } }
  bad-op:   { type: count, path: /var/log, count: { op: "=>", value: 1 } }
  bad-val:  { type: count, path: /var/log, count: { op: ">", value: lots } }
  bad-rec:  { type: count, path: /var/log, recursive: "yes", count: { op: ">", value: 1 } }
  delta-no-window:
    type: count
    path: /var/log
    delta: { op: ">", value: 10 }
  delta-bad-window:
    type: count
    path: /var/log
    delta: { op: ">", value: 10 }
    within: nope
  delta-bad-op:
    type: count
    path: /var/log
    delta: { op: "=>", value: 10 }
    within: 2m
  delta-bad-val:
    type: count
    path: /var/log
    delta: { op: ">", value: many }
    within: 2m
  delta-mixed-count:
    type: count
    path: /var/log
    count: { op: ">", value: 10 }
    delta: { op: ">", value: 5 }
    within: 2m
  delta-mixed-top:
    type: count
    path: /var/log
    op: ">"
    value: 10
    delta: { op: ">", value: 5 }
    within: 2m
  window-no-delta:
    type: count
    path: /var/log
    count: { op: ">", value: 10 }
    within: 2m
`)
	mustHave(t, bad, "count check requires a path")
	mustHave(t, bad, `count `+"`of`"+` "pipe" is not one of`)
	mustHave(t, bad, "count check has an invalid op")
	mustHave(t, bad, `count check value "lots" must be numeric`)
	mustHave(t, bad, "count recursive must be a boolean")
	mustHave(t, bad, "within is required when count delta is set")
	mustHave(t, bad, `within "nope" must be a valid positive duration`)
	mustHave(t, bad, "delta has an invalid op")
	mustHave(t, bad, `delta value "many" must be numeric`)
	mustHave(t, bad, "count check must not mix a count threshold with delta")
	mustHave(t, bad, "count check takes its threshold as count: {op, value}, not top-level op/value")
	mustHave(t, bad, "within requires delta")

	good := validateService(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  tmp-files: { type: count, path: /tmp, of: file, recursive: true, count: { op: "<=", value: 100 } }
  tmp-growth:
    type: count
    path: /tmp
    of: file
    delta: { op: ">", value: 20 }
    within: 2m
`)
	mustNotHave(t, good, "count")
}

func TestValidateResourceChecksAsServiceChecks(t *testing.T) {
	// Host-resource checks (storage/load/…) are usable in a service's checks: and
	// referenceable from rules, just like tcp/http/metric.
	issues := validateService(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  rootfs: { type: storage, path: /, used_pct: { op: ">=", value: 90 } }
  sysload: { type: load, per_cpu: true, load5: { op: ">", value: 2 } }
  oomkills: { type: oom }
rules:
  alert-load:
    type: alert
    if: { active: { check: sysload } }
    then: { action: alert, message: "load high" }
`)
	if len(issues) != 0 {
		t.Fatalf("resource checks should be valid service checks, got: %v", issues)
	}
}

func TestValidateCertCheck(t *testing.T) {
	assertServiceValidation(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  api: { type: cert, host: api.example.com, port: 443, expires_in_days: 14, on_algorithm_change: true, cert_verify: true }
`, "checks.api", `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  no-host: { type: cert }
  bad-days: { type: cert, host: x, expires_in_days: 0 }
  bad-port: { type: cert, host: x, port: 70000 }
  bad-bool: { type: cert, host: x, cert_verify: "yes" }
`,
		"checks.no-host requires a host or a path",
		"checks.bad-days.expires_in_days must be a positive integer",
		`checks.bad-port.port "70000" must be an integer in 1..65535`,
		"checks.bad-bool.cert_verify must be a boolean")
}

// An https http check inspects its certificate with the same options under
// cert_* names. They were never validated: a 0, negative or text window loaded
// and silently turned the expiry warning off, and a non-boolean switch read as
// false.
func TestValidateHTTPCertOptions(t *testing.T) {
	assertServiceValidation(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  api: { type: http, url: "https://api.example.com/health", cert_expires_in_days: 14, cert_on_change: true, cert_verify: true }
`, "checks.api", `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  zero-days: { type: http, url: "https://x.example/", cert_expires_in_days: 0 }
  text-days: { type: http, url: "https://x.example/", cert_expires_in_days: soon }
  text-change: { type: http, url: "https://x.example/", cert_on_change: "yes" }
`,
		"checks.zero-days.cert_expires_in_days must be a positive integer",
		"checks.text-days.cert_expires_in_days must be a positive integer",
		"checks.text-change.cert_on_change must be a boolean")
}

func TestValidateVerifyFlag(t *testing.T) {
	// verify: true on a health check (http) is valid.
	assertServiceValidation(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  http: { type: http, url: "http://x/", verify: true }
`, "checks.http", `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  cond: { type: memory, used_pct: { op: ">", value: 90 }, verify: true }
  notbool: { type: http, url: "http://x/", verify: "yes" }
`,
		"checks.cond.verify is only valid on a health check",
		"checks.notbool.verify must be a boolean")
}

func TestValidateHTTPFields(t *testing.T) {
	assertServiceValidation(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  api:
    type: http
    url: "https://api/health"
    method: POST
    headers: { Authorization: "Bearer t" }
    json: { ping: true }
    expect_status: 200
    expect_json: { status: ok }
    expect_body: { op: contains, value: ok }
`, "checks.api", `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  no-url: { type: http, method: POST }
  bad-headers: { type: http, url: "http://x", headers: "nope" }
  bad-json: { type: http, url: "http://x", expect_json: "nope" }
  bad-op: { type: http, url: "http://x", expect_json: { n: { op: "=>", value: 1 } } }
`,
		"checks.no-url.url is required for an http check",
		"checks.bad-headers.headers must be a mapping",
		"checks.bad-json.expect_json must be a mapping",
		"checks.bad-op.expect_json.n op \"=>\" is not one of")
}

func TestValidatePortsCheck(t *testing.T) {
	assertServiceValidation(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  scan: { type: ports, host: 127.0.0.1, ports: "80,443,1024-4000", expect: open, match: any, on_change: true, connect_timeout: 500ms }
`, "checks.scan", `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  no-ports:   { type: ports, host: x }
  bad-range:  { type: ports, ports: "100-50" }
  bad-port:   { type: ports, ports: "70000" }
  too-many:   { type: ports, ports: "1-20000" }
  bad-expect: { type: ports, ports: "80", expect: weird }
  bad-match:  { type: ports, ports: "80", match: most }
  bad-timeout: { type: ports, ports: "80", connect_timeout: fast }
`,
		"checks.no-ports.ports is required",
		`checks.bad-range.ports range "100-50" is out of 1..65535`,
		`checks.bad-port.ports range "70000" is out of 1..65535`,
		"checks.too-many.ports too many ports",
		"checks.bad-expect.expect must be open, closed or any",
		"checks.bad-match.match must be all, any or none",
		"checks.bad-timeout.connect_timeout must be a valid positive duration")
}

func TestValidateCheckGate(t *testing.T) {
	assertServiceValidation(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  tcp:   { type: tcp, host: 127.0.0.1, port: 3306 }
  query: { type: command, command: ["/bin/true"], requires: [tcp], skip_when_changed: ["/etc/my.cnf"] }
  asleep: { type: command, command: ["/bin/true"], skip_when_idle: [virtnetworkd, virtqemud.service] }
  one:   { type: command, command: ["/bin/true"], skip_when_idle: virtnetworkd }
`, "checks.", `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  tcp:   { type: tcp, host: 127.0.0.1, port: 3306 }
  self:  { type: tcp, host: 127.0.0.1, port: 80, requires: [self] }
  ghost: { type: tcp, host: 127.0.0.1, port: 80, requires: [missing] }
  badsk: { type: tcp, host: 127.0.0.1, port: 80, skip_when_changed: 5 }
  badreqlist: { type: tcp, host: 127.0.0.1, port: 80, requires: [123] }
  badsklist: { type: tcp, host: 127.0.0.1, port: 80, skip_when_changed: [123] }
  badidle: { type: tcp, host: 127.0.0.1, port: 80, skip_when_idle: 5 }
  emptyidle: { type: tcp, host: 127.0.0.1, port: 80, skip_when_idle: [] }
  socketidle: { type: tcp, host: 127.0.0.1, port: 80, skip_when_idle: [virtnetworkd.socket] }
`,
		"checks.self.requires cannot reference itself",
		`checks.ghost.requires references unknown check "missing"`,
		"checks.badsk.skip_when_changed must be a file path or a list",
		"checks.badreqlist.requires must be a check name or a list of check names",
		"checks.badsklist.skip_when_changed must be a file path or a list",
		"checks.badidle.skip_when_idle must be a systemd service name or a list of them",
		"checks.emptyidle.skip_when_idle must be a systemd service name or a list of them",
		`checks.socketidle.skip_when_idle unit "virtnetworkd.socket" must be one systemd service name`)
}

// TestValidatePreflightGates pins that preflight refuses the gates it never
// applied: `requires` left the operation blocked by the check it was to skip. The
// periodic copy of preflight.config does honor skip_when_changed.
func TestValidatePreflightGates(t *testing.T) {
	assertServiceValidation(t, `
name: svc
service: x
policy: { cooldown: 5m }
preflight:
  config: { type: command, command: ["/bin/true"], skip_when_changed: /etc/x.conf, skip_when_idle: virtqemud }
`, "", `
name: svc
service: x
policy: { cooldown: 5m }
preflight:
  binary: { type: binary, path: /usr/bin/x }
  config: { type: command, command: ["/bin/true"], requires: [binary] }
  tables: { type: command, command: ["/bin/true"], skip_when_changed: /etc/x.conf }
`,
		"preflight.config.requires is not supported on a preflight check",
		"preflight.tables.skip_when_changed is not supported on a preflight check")
}

func TestValidateSkipWhenIdleOnWatchChecks(t *testing.T) {
	assertServiceValidation(t, `
name: svc
service: x
policy: { cooldown: 5m }
watches:
  libvirt:
    check: { type: command, command: ["/bin/true"], skip_when_idle: virtnetworkd }
`, "skip_when_idle", `
name: svc
service: x
policy: { cooldown: 5m }
watches:
  libvirt:
    check: { type: command, command: ["/bin/true"], skip_when_idle: "two units" }
`, `skip_when_idle unit "two units" must be one systemd service name`)
}

// assertCheckRequiresPath asserts that a check of the given type reports
// "path is required for a <type> check" both when path is omitted and when path
// is a list containing a non-string element.
func assertCheckRequiresPath(t *testing.T, checkType string) {
	t.Helper()
	want := "path is required for a " + checkType + " check"
	mustHave(t, validateService(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  c: { type: `+checkType+` }
`), want)
	mustHave(t, validateService(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  c: { type: `+checkType+`, path: [/run/svc, 7] }
`), want)
}

func TestValidatePidfileCheckRequiresPath(t *testing.T) {
	assertCheckRequiresPath(t, "pidfile")
}

func TestValidateSocketCheckRequiresPath(t *testing.T) {
	assertCheckRequiresPath(t, "socket")
}

func TestValidateRequiredScalarCheckFields(t *testing.T) {
	tests := []struct {
		name  string
		entry string
		want  string
	}{
		{
			name:  "file missing path",
			entry: "type: file",
			want:  "path is required for a file check",
		},
		{
			name:  "file empty path",
			entry: `type: file, path: ""`,
			want:  "path is required for a file check",
		},
		{
			name:  "binary missing path",
			entry: "type: binary",
			want:  "path is required for a binary check",
		},
		{
			name:  "binary empty path",
			entry: `type: binary, path: ""`,
			want:  "path is required for a binary check",
		},
		{
			name:  "libraries missing binary",
			entry: "type: libraries",
			want:  "binary is required for a libraries check",
		},
		{
			name:  "libraries empty binary",
			entry: `type: libraries, binary: ""`,
			want:  "binary is required for a libraries check",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issues := validateService(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  target: { `+tt.entry+` }
`)
			mustHave(t, issues, tt.want)
		})
	}
}

func TestValidateLockfileCheckRequiresPath(t *testing.T) {
	assertCheckRequiresPath(t, "lockfile")
}

func TestValidateCertServerNameAndFileScope(t *testing.T) {
	issues := validateService(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  bad-sni:  { type: cert, host: api.example.com, server_name: 443 }
  pem-file: { type: cert, path: /etc/ssl/api.pem, port: 443, server_name: api.example.com }
`)
	mustHave(t, issues, "server_name must be a string")
	mustHave(t, issues, "port does not apply to a PEM file path")
	mustHave(t, issues, "server_name does not apply to a PEM file path")

	good := validateService(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  api: { type: cert, host: 10.0.0.5, port: 8443, server_name: api.example.com, expires_in_days: 14 }
  pem: { type: cert, path: /etc/ssl/api.pem, expires_in_days: 14 }
`)
	mustNotHave(t, good, "cert")
	mustNotHave(t, good, "server_name")
}

func TestValidateMemoryCheckBothSurfaces(t *testing.T) {
	// In a service's checks: (unified check types — same validator as watches).
	assertServiceValidationTokens(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  ram: { type: memory, used_pct: { op: ">=", value: "90%" } }
`, []string{"memory", "ram"}, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  no-pred:  { type: memory }
  bad-size: { type: memory, available_bytes: { op: "<", value: 1024 } }
`,
		"checks.no-pred requires at least one of used_pct/available_pct/available_bytes",
		`available_bytes value "1024" must include a size suffix`)
}

func TestValidatePressureCheck(t *testing.T) {
	assertServiceValidationTokens(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  mem-stall: { type: pressure, resource: memory, some_avg10: { op: ">", value: 10 } }
`, []string{"pressure", "mem-stall"}, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  bad-res: { type: pressure, resource: disk, some_avg10: { op: ">", value: 10 } }
  no-pred: { type: pressure, resource: cpu }
`,
		"checks.bad-res.resource must be cpu, memory or io",
		"checks.no-pred requires at least one of some_avg10/some_avg60/some_avg300/full_avg10/full_avg60/full_avg300")
}

func TestValidateDiskIOCheck(t *testing.T) {
	assertServiceValidation(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  db-disk: { type: diskio, device: nvme0n1, util_pct: { op: ">=", value: "90%" }, write_bytes: { op: ">", value: 50M } }
`, "db-disk", `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  no-dev:  { type: diskio, util_pct: { op: ">=", value: 90 } }
  no-pred: { type: diskio, device: sda }
  raw-bps: { type: diskio, device: sda, read_bytes: { op: ">", value: 1048576 } }
`,
		"checks.no-dev.device is required for a diskio check",
		"checks.no-pred requires at least one of util_pct/read_bytes/write_bytes/await_ms",
		`read_bytes value "1048576" must include a size suffix`)
}

func TestValidateRejectsMalformedServiceSections(t *testing.T) {
	for _, section := range []string{"checks", "preflight", "rules", "processes", "commands"} {
		for _, value := range []string{"oops", "42", "true", "[broken]", "null"} {
			t.Run(section+"/"+value, func(t *testing.T) {
				issues := validateService(t, fmt.Sprintf("name: svc\nservice: svc\npolicy: {cooldown: 5m}\n%s: %s\n", section, value))
				mustHave(t, issues, section+" must be a mapping")
			})
		}
	}
}

func TestValidateArtifactsPreserveMalformedChecks(t *testing.T) {
	for name, artifact := range map[string]string{
		"pidfile": "pidfile: /run/svc.pid", "pidfiles": "pidfiles: {main: /run/svc.pid}", "socket": "socket: /run/svc.sock", "lockfile": "lockfile: /run/svc.lock",
	} {
		for _, value := range []string{"null", "[broken]", "oops"} {
			t.Run(name+"/"+value, func(t *testing.T) {
				issues := validateService(t, fmt.Sprintf("name: svc\nservice: svc\npolicy: {cooldown: 5m}\n%s\nchecks: %s\n", artifact, value))
				mustHave(t, issues, "checks must be a mapping")
			})
		}
	}
}

func TestValidateGeneratedEntriesDoNotHideMalformedSections(t *testing.T) {
	for _, section := range []string{"checks", "preflight", "rules", "processes", "commands"} {
		for name, sugar := range map[string]string{
			"watch":   "watches: {probe: {check: {type: tcp, port: 80}, then: {action: alert, message: problem}}}",
			"reload":  "reload_on_change: {paths: [/etc/svc.conf]}",
			"restart": "restart_on_change: {paths: [/etc/svc.conf]}",
		} {
			t.Run(section+"/"+name, func(t *testing.T) {
				issues := validateService(t, fmt.Sprintf("name: svc\nservice: svc\npolicy: {cooldown: 5m}\n%s: [broken]\n%s\n", section, sugar))
				mustHave(t, issues, section+" must be a mapping")
			})
		}
	}
}

// A probe parameter the probe would reject on every cycle is a configuration
// error, not a recurring outage.
func TestValidateProbeParameters(t *testing.T) {
	issues := validateService(t, `
name: svc
service: svc
policy: { cooldown: 5m }
checks:
  broker: { type: mqtt, host: 127.0.0.1, password: secret }
  leases: { type: dhcp, interface: eth0, mac: "aa:bb:cc:dd:ee:ff:00:11" }
  resolver: { type: dns, host: 127.0.0.1, query: example..com }
`)
	mustHave(t, issues, "checks.broker mqtt password requires a user")
	mustHave(t, issues, "checks.leases mac")
	mustHave(t, issues, "checks.resolver query")
	good := validateService(t, `
name: svc
service: svc
policy: { cooldown: 5m }
checks:
  broker: { type: mqtt, host: 127.0.0.1, user: sermo, password: secret }
  leases: { type: dhcp, interface: eth0, mac: "aa:bb:cc:dd:ee:ff" }
  resolver: { type: dns, host: 127.0.0.1, query: example.com }
`)
	if len(good) > 0 {
		t.Fatalf("valid probe parameters: %v", good)
	}
}
