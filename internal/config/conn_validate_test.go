package config

import "testing"

// Connection-check validation: each case loads one service YAML and asserts
// whether Validate reports issues against the named check. Same want/absent
// shape as TestServiceValidationIssues in validate30_test.go; kept here because
// these cases are the per-protocol connection schemas this file owns.
func TestConnCheckValidationIssues(t *testing.T) {
	tests := []struct {
		name    string
		service string
		want    []string
		absent  []string
	}{
		{
			name: "mysql check valid",
			service: `
name: db
service: x
checks:
  conn: { type: mysql, user: monitor, password: secret, port: 3306, tls: false }
`,
			absent: []string{"checks.conn"},
		},
		{
			name: "postgres sslmode accepted",
			service: `
name: db
service: x
checks:
  conn: { type: postgres, user: monitor, tls: verify-full }
`,
			absent: []string{"checks.conn"},
		},
		{
			name: "postgres alias sslmode disable accepted",
			service: `
name: db
service: x
checks:
  conn: { type: postgresql, user: monitor, tls: disable }
`,
			absent: []string{"checks.conn"},
		},
		{
			name: "sslmode rejected outside postgres",
			service: `
name: cache
service: x
checks:
  conn: { type: redis, tls: disable }
`,
			want: []string{`checks.conn.tls "disable" must be a boolean or skip-verify`},
		},
		{
			name: "sslmode rejected for mysql sql check",
			service: `
name: db
service: x
checks:
  rows: { type: sql, engine: mysql, user: u, query: "select 1", op: "==", value: 1, tls: verify-full }
`,
			want: []string{`checks.rows.tls "verify-full" must be a boolean or skip-verify`},
		},
		{
			name: "sslmode accepted for postgres sql check",
			service: `
name: db
service: x
checks:
  rows: { type: sql, engine: postgres, user: u, query: "select 1", op: "==", value: 1, tls: verify-full }
`,
			absent: []string{"checks.rows"},
		},
		{
			name: "mysql sql check with a defaults_file needs no user",
			service: `
name: db
service: x
checks:
  conns:
    type: sql
    engine: mariadb
    socket: /run/mysqld/mysqld.sock
    defaults_file: /root/.my.cnf
    query: "select 1"
    op: ">="
    value: 80
    severity: warning
    levels: { error: { op: ">=", value: 95 } }
`,
			absent: []string{"checks.conns"},
		},
		{
			name: "mysql sql check without user or defaults_file",
			service: `
name: db
service: x
checks:
  conns: { type: sql, engine: mysql, query: "select 1", op: ">=", value: 80 }
`,
			want: []string{"checks.conns.user is required for a mysql sql check without a defaults_file"},
		},
		{
			name: "sql defaults_file must be absolute",
			service: `
name: db
service: x
checks:
  conns: { type: sql, engine: mysql, defaults_file: my.cnf, query: "select 1", op: ">=", value: 80 }
`,
			want: []string{"checks.conns.defaults_file must be an absolute path"},
		},
		{
			name: "sql defaults_file is mysql only",
			service: `
name: db
service: x
checks:
  conns: { type: sql, engine: postgres, user: u, defaults_file: /root/.my.cnf, query: "select 1", op: ">=", value: 80 }
`,
			want: []string{"checks.conns.defaults_file applies to mysql and mariadb sql checks only"},
		},
		{
			name: "sqlite sql check reads absent_value for a missing database",
			service: `
name: mta
service: x
checks:
  retry: { type: sql, engine: sqlite, path: /var/spool/exim/db/retry, query: "select count(*) from tbl", op: ">", value: 5000, absent_value: 0 }
`,
			absent: []string{"checks.retry"},
		},
		{
			name: "sql absent_value is sqlite only",
			service: `
name: db
service: x
checks:
  rows: { type: sql, engine: postgres, user: u, query: "select 1", op: ">=", value: 1, absent_value: 0 }
`,
			want: []string{"checks.rows.absent_value applies to sqlite sql checks only"},
		},
		{
			name: "sql absent_value must be a scalar",
			service: `
name: mta
service: x
checks:
  retry: { type: sql, engine: sqlite, path: /db, query: "select 1", op: ">", value: 1, absent_value: [0] }
`,
			want: []string{"checks.retry.absent_value must be a scalar: the result the query stands for while the database file does not exist"},
		},
		{
			name: "sslmode rejected for mongodb query check",
			service: `
name: db
service: x
checks:
  docs: { type: mongodb-query, command: '{"ping":1}', result: ok, op: "==", value: 1, tls: prefer }
`,
			want: []string{`checks.docs.tls "prefer" must be a boolean or skip-verify`},
		},
		{
			name: "socket accepted where the probe dials it",
			service: `
name: db
service: x
checks:
  conn: { type: mariadb, user: monitor, socket: /run/mysqld/mysqld.sock }
  pg: { type: postgres, user: root, socket: /run/postgresql/.s.PGSQL.5432 }
`,
			absent: []string{"checks.conn", "checks.pg"},
		},
		{
			name: "socket rejected where the probe ignores it",
			service: `
name: db
service: x
checks:
  conn: { type: mongodb, socket: /tmp/mongodb-27017.sock }
`,
			want: []string{"checks.conn.socket is not supported by a mongodb check; use host and port"},
		},
		{
			name: "tls rejected where the probe never uses it",
			service: `
name: desktop
service: x
checks:
  conn: { type: guacd, tls: true }
  vm: { type: libvirtd, host: 10.0.0.4, tls: skip-verify }
`,
			want: []string{
				"checks.conn.tls is not supported by a guacd check, whose probe never uses TLS",
				"checks.vm.tls is not supported by a libvirtd check, whose probe never uses TLS",
			},
		},
		{
			name: "tls off accepted where the probe never uses it",
			service: `
name: desktop
service: x
checks:
  conn: { type: guacd, tls: false }
  vm: { type: libvirt, host: 10.0.0.4, tls: "off" }
`,
			absent: []string{"checks.conn", "checks.vm"},
		},
		{
			name: "host and port rejected on a D-Bus probe",
			service: `
name: bus
service: x
checks:
  conn: { type: dbus, host: 10.0.0.4, port: 1234 }
  mdns: { type: avahi-daemon, host: 10.0.0.4 }
  tcp: { type: dbus, query: "tcp:host=10.0.0.4,port=1234" }
`,
			want: []string{
				"checks.conn.host is not supported by dbus and avahi checks; use socket, or query for a D-Bus address",
				"checks.conn.port is not supported by dbus and avahi checks",
				"checks.mdns.host is not supported by dbus and avahi checks",
			},
			absent: []string{"checks.tcp"},
		},
		{
			name: "empty socket ignored",
			service: `
name: filter
service: x
checks:
  conn: { type: rspamd, socket: "" }
`,
			absent: []string{"checks.conn"},
		},
		{
			name: "cloudflared check valid",
			service: `
name: tunnel
service: cloudflared
checks:
  protocol: { type: cloudflared, host: 127.0.0.1, port: 60123, tls: false }
`,
			absent: []string{"checks.protocol"},
		},
		{
			name: "dhclient check valid",
			service: `
name: dhclient
service: dhclient
checks:
  protocol: { type: dhclient, host: 0.0.0.0, port: 68, lease_file: /var/lib/dhcp/dhclient.leases }
`,
			absent: []string{"checks.protocol"},
		},
		{
			name: "mysql check bad tls",
			service: `
name: db
service: x
checks:
  conn: { type: mariadb, user: u, tls: maybe }
`,
			want: []string{"tls"},
		},
		{
			name: "conn expect valid",
			service: `
name: dns
service: x
checks:
  resolver:
    type: dns
    host: 1.1.1.1
    expect:
      rcode: NOERROR
      answers: { op: ">", value: 0 }
`,
			absent: []string{"checks.resolver"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issues := validateService(t, tt.service)
			for _, want := range tt.want {
				mustHave(t, issues, want)
			}
			for _, absent := range tt.absent {
				mustNotHave(t, issues, absent)
			}
		})
	}
}

func TestValidateMySQLCheckNoUserOK(t *testing.T) {
	// mysql no longer requires a user: a credential-free greeting probe is valid.
	issues := validateService(t, `
name: db
service: x
checks:
  conn: { type: mysql, port: 3306 }
`)
	mustNotHave(t, issues, "checks.conn")
}

func TestValidatePostgresCheckRequiresUser(t *testing.T) {
	mustHave(t, validateService(t, `
name: db
service: x
checks:
  conn: { type: postgres }
`), "user is required")
}

func TestValidateConnSharedFieldErrors(t *testing.T) {
	issues := validateService(t, `
name: dns
service: x
checks:
  resolver:
    type: dns
    port: 0
    tls: 1
    expect: scalar
    expect_latency: fast
    on_change: yes
    on_version_change: no
`)
	for _, want := range []string{
		"port \"0\" must be an integer",
		"tls must be a boolean or a string",
		"expect must be a mapping",
		"expect_latency must be an {op, value} mapping",
		"on_change must be a boolean",
		"on_version_change must be a boolean",
	} {
		mustHave(t, issues, want)
	}
}

func TestValidateSMTPAcceptanceCheck(t *testing.T) {
	valid := validateService(t, `
name: mail-egress
service: exim
checks:
  gmail:
    type: smtp_acceptance
    helo: mail.sender.example
    mail_from: probe@sender.example
    recipient: canary@gmail.example
    starttls: required
    interface: eth0
    timeout: 15s
`)
	mustNotHave(t, valid, "checks.gmail")

	tests := []struct {
		name  string
		entry string
		want  string
	}{
		{name: "missing fields", entry: "type: smtp_acceptance", want: "helo is required"},
		{name: "helo not fqdn", entry: "type: smtp_acceptance, helo: localhost, mail_from: probe@sender.example, recipient: canary@gmail.example", want: "helo must be a fully-qualified"},
		{name: "display-name sender", entry: `type: smtp_acceptance, helo: mail.sender.example, mail_from: "Probe <probe@sender.example>", recipient: canary@gmail.example`, want: "mail_from must be a bare"},
		{name: "invalid recipient domain", entry: "type: smtp_acceptance, helo: mail.sender.example, mail_from: probe@sender.example, recipient: canary@localhost", want: "recipient domain must be"},
		{name: "invalid starttls", entry: "type: smtp_acceptance, helo: mail.sender.example, mail_from: probe@sender.example, recipient: canary@gmail.example, starttls: disabled", want: "starttls must be required or opportunistic"},
		{name: "explicit host", entry: "type: smtp_acceptance, host: mx.example, helo: mail.sender.example, mail_from: probe@sender.example, recipient: canary@gmail.example", want: "host is not supported"},
		{name: "implicit tls", entry: "type: smtp_acceptance, tls: true, helo: mail.sender.example, mail_from: probe@sender.example, recipient: canary@gmail.example", want: "tls is not supported"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mustHave(t, validateService(t, "name: mail-egress\nservice: exim\nchecks:\n  gmail: {"+test.entry+"}\n"), test.want)
		})
	}
}

func TestValidateConnExpectErrors(t *testing.T) {
	mustHave(t, validateService(t, `
name: dns
service: x
checks:
  resolver:
    type: dns
    expect:
      answers: { op: "~~", value: 0 }
`), "expect.answers op")
	mustHave(t, validateService(t, `
name: dns
service: x
checks:
  resolver:
    type: dns
    expect:
      answers: { op: ">", value: "abc" }
`), "must be numeric")
	mustHave(t, validateService(t, `
name: dns
service: x
checks:
  resolver:
    type: dns
    expect_latency: { op: "<", value: "abc" }
`), "must be numeric")
}

func TestValidateAnalyzeRulesShape(t *testing.T) {
	mustHave(t, validateService(t, `
name: db
service: x
checks:
  config:
    type: command
    command: ["true"]
    analyze: { rules: [ { id: a, match: "(", severity: warning } ] }
`), "invalid regex")

	mustHave(t, validateService(t, `
name: db
service: x
checks:
  config:
    type: command
    command: ["true"]
    analyze: { rules: [ { id: a, match: "x", severity: fatal } ] }
`), "severity must be")

	mustHave(t, validateService(t, `
name: db
service: x
checks:
  config:
    type: command
    command: ["true"]
    analyze: { rules: [ { id: a, severity: warning } ] }
`), "missing a match")

	// A valid analyze block produces no checks.config issue.
	issues := validateService(t, `
name: db
service: x
checks:
  config:
    type: command
    command: ["true"]
    analyze: { rules: [ { id: a, match: "(?i)deprecated", severity: warning } ] }
`)
	mustNotHave(t, issues, "checks.config")
}

func TestValidateCascadeTargets(t *testing.T) {
	// also_apply referencing an unknown service errors.
	mustHave(t, validateService(t, `
name: web
service: x
also_apply: [nope]
`), "not a configured service")

	// self-reference errors.
	mustHave(t, validateService(t, `
name: web
service: x
also_apply: [web]
`), "the service itself")

	mustHave(t, validateService(t, `
name: web
service: x
also_apply: [api, 7]
`), "also_apply must be a string or list of strings")
}

func TestValidateCleanOnStop(t *testing.T) {
	bad := validateService(t, `
name: s
service: x
stop_policy:
  clean_on_stop:
    - relative/path
    - { path: /var, recursive: true }
    - { path: "/var/cache/*", recursive: true }
    - { path: /var/cache/svc, recursive: yes }
`)
	mustHave(t, bad, "must be absolute")
	mustHave(t, bad, "refuses to recursively delete")
	mustHave(t, bad, "must not be a glob")
	mustHave(t, bad, "recursive must be a boolean")

	// On a 64-bit host /usr/lib64 holds the libraries and /lib64 links to it.
	for _, dir := range []string{"/usr/lib", "/usr/lib32", "/usr/lib64", "/usr/libexec", "/usr/share"} {
		mustHave(t, validateService(t, "\nname: s\nservice: x\nstop_policy:\n  clean_on_stop:\n    - { path: "+dir+", recursive: true }\n"),
			"refuses to recursively delete \""+dir+"\"")
	}

	ok := validateService(t, `
name: s
service: x
stop_policy:
  clean_on_stop:
    - /run/svc/foo.tmp
    - /tmp/svc-*.lock
    - { path: /var/cache/svc, recursive: true }
`)
	mustNotHave(t, ok, "clean_on_stop")
}

func TestValidateConnMaxIncrease(t *testing.T) {
	if issues := validateService(t, `
name: cache
service: x
checks:
  growth:
    type: redis
    max_increase: { keys: 20000, evicted_keys: 0 }
    within: 10m
`); len(issues) != 0 {
		t.Fatalf("valid max_increase rejected: %v", issues)
	}

	for body, want := range map[string]string{
		"max_increase: 5\n    within: 10m":            "max_increase must be a mapping of field -> non-negative integer",
		"max_increase: { keys: -1 }\n    within: 10m": "max_increase.keys must be a non-negative integer",
		"max_increase: { keys: 10 }":                  "max_increase requires within",
		"max_increase: { keys: 10 }\n    within: no":  "within must be a valid positive duration",
		"within: 10m": "within is only accepted with max_increase",
	} {
		mustHave(t, validateService(t, "\nname: cache\nservice: x\nchecks:\n  growth:\n    type: redis\n    "+body+"\n"), want)
	}
}

func TestValidateCommandJSONOptions(t *testing.T) {
	if issues := validateService(t, `
name: cache
service: x
checks:
  crashes:
    type: command
    command: [/usr/bin/vinylstat, "-1", -j]
    expect_json:
      version: 1
      'counters["MAIN.sess_dropped"].value': { op: "<=", value: 0 }
    max_increase:
      'counters["MGT.child_panic"].value': 0
      counters.plain: 5
    within: 15m
watches:
  alert-if-child-crashed:
    check:
      type: command
      command: [/usr/bin/vinylstat, "-1", -j]
      max_increase: { 'counters["MGT.child_died"].value': 0 }
      within: 15m
    then:
      action: alert
      message: crashed
`); len(issues) != 0 {
		t.Fatalf("valid command JSON options rejected: %v", issues)
	}

	for body, want := range map[string]string{
		"expect_json: nope":                            "checks.c.expect_json must be a mapping",
		"expect_json: { a..b: 1 }":                     `checks.c.expect_json: JSON path "a..b" has an empty key`,
		"expect_json: { .a: 1 }":                       "has an empty key",
		"expect_json: { 'a.': 1 }":                     "has an empty key",
		"expect_json: { 'a[': 1 }":                     "double-quoted key",
		`expect_json: { 'a["x"': 1 }`:                  "closed by ]",
		"expect_json: { 'a[x]': 1 }":                   "double-quoted key",
		`expect_json: { 'a["x"]b': 1 }`:                "followed by . or [",
		`expect_json: { a: { op: "=>", value: 1 } }`:   `checks.c.expect_json.a op "=>" is not one of`,
		"max_increase: 5\n    within: 10m":             "max_increase must be a mapping of field -> non-negative integer",
		"max_increase: { a: -1 }\n    within: 10m":     "max_increase.a must be a non-negative integer",
		"max_increase: { a: lots }\n    within: 10m":   "max_increase.a must be a non-negative integer",
		"max_increase: { 'a[0]': 1 }\n    within: 10m": "checks.c.max_increase: JSON path",
		"max_increase: { a: 1 }":                       "max_increase requires within",
		"max_increase: { a: 1 }\n    within: 0s":       "within must be a valid positive duration",
		"within: 10m":                                  "within is only accepted with max_increase",
	} {
		mustHave(t, validateService(t, "\nname: cache\nservice: x\nchecks:\n  c:\n    type: command\n    command: [/usr/bin/vinylstat]\n    "+body+"\n"), want)
	}
}

// The checks read these fields as strings: an unquoted number would reach the
// server as an empty password or name, or leave the check without its scope, and
// a list of targets would probe the default one.
func TestConnStringsRejectUnquotedScalars(t *testing.T) {
	const quote = " must be a string; quote a value YAML reads as a number or boolean"
	for _, tc := range []struct {
		name, check string
		fields      []string
	}{
		{"connection", "{ type: mysql, user: 1001, password: 12345678, database: 2024 }", []string{"user", "password", "database"}},
		{"mongodb", "{ type: mongodb, user: m, password: 'x', auth_source: 1 }", []string{"auth_source"}},
		{"docker", "{ type: docker, container: 20240101 }", []string{"container"}},
		{"libvirt", "{ type: libvirt, domain: 100, network: 200 }", []string{"domain", "network"}},
		{"nut", "{ type: nut, ups: 1500 }", []string{"ups"}},
		{"dhclient", "{ type: dhclient, lease_file: [/var/lib/dhcp/a.leases, /var/lib/dhcp/b.leases] }", []string{"lease_file"}},
		{"fpm", "{ type: fpm, status_path: [/status, /ping] }", []string{"status_path"}},
		{"sql", `{ type: sql, engine: mysql, user: 1001, password: 12345678, query: "select 1", op: "==", value: 1 }`, []string{"user", "password"}},
		{"replication", "{ type: replication, engine: mysql, user: m, password: 12345678, connection: 2 }", []string{"password", "connection"}},
		{"mongodb query", "{ type: mongodb-query, password: 12345678, database: 2024, collection: 7, op: '>', value: 1 }", []string{"password", "database", "collection"}},
		{"influxdb query", "{ type: influxdb-query, token: 12345678, org: 42, column: 7, query: 'x', op: '>', value: 1 }", []string{"token", "org", "column"}},
		{"tcp", "{ type: tcp, host: [192.0.2.5, 192.0.2.6], port: 5432 }", []string{"host"}},
		{"http", "{ type: http, url: ['http://a.example/', 'http://b.example/'] }", []string{"url"}},
		{"socket", "{ type: mysql, socket: 7 }", []string{"socket"}},
		{"dns", "{ type: dns, query: [a.example, b.example] }", []string{"query"}},
		{"mongodb result", `{ type: mongodb-query, command: '{"ping":1}', result: 1, op: '==', value: 1 }`, []string{"result"}},
		{"websocket", "{ type: websocket, url: 'ws://h/s', origin: 1, subprotocol: 2 }", []string{"origin", "subprotocol"}},
		{"certificate file", "{ type: cert, path: [/a.pem, /b.pem] }", []string{"path"}},
		{"sqlite file", "{ type: sqlite, path: [/a.db, /b.db] }", []string{"path"}},
		{"sqlite sql file", `{ type: sql, engine: sqlite, path: [/a.db, /b.db], query: "select 1", op: "==", value: 1 }`, []string{"path"}},
		{"sensors", "{ type: sensors, chip: 7, label: 1, temp: { op: '>', value: 80 } }", []string{"chip", "label"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues := validateService(t, "\nname: db\nservice: x\nchecks:\n  c: "+tc.check+"\n")
			for _, field := range tc.fields {
				mustHave(t, issues, "checks.c."+field+quote)
			}
			mustNotHave(t, issues, "12345678")
		})
	}

	// A reference always expands to a string, whatever its value looks like.
	t.Setenv("DB_PASS", "12345678")
	mustNotHave(t, validateService(t, `
name: db
service: x
variables: { pw: 12345678 }
checks:
  quoted: { type: mysql, user: "1001", password: "0123" }
  reference: { type: mysql, user: probe, password: "${pw}" }
  env: { type: mysql, user: probe, password: "${env:DB_PASS}" }
`), "must be a string")
}
