package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sermo/internal/cfgval"
)

func TestCollectVariablesFirstExistingPath(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "usr-lib-binary")
	if err := os.WriteFile(present, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "lib-binary")

	// First candidate is missing, second exists: resolves to the second.
	vars := collectVariables(map[string]any{
		"variables": map[string]any{
			"tool": []any{missing, present},
		},
	})
	if vars["tool"] != present {
		t.Errorf("tool = %q, want first existing %q", vars["tool"], present)
	}

	// Stops at the first hit even when a later candidate also exists.
	vars = collectVariables(map[string]any{
		"variables": map[string]any{
			"tool": []any{present, missing},
		},
	})
	if vars["tool"] != present {
		t.Errorf("tool = %q, want %q", vars["tool"], present)
	}

	// None exist: falls back to the first candidate so the value stays usable.
	other := filepath.Join(dir, "also-missing")
	vars = collectVariables(map[string]any{
		"variables": map[string]any{
			"tool": []any{missing, other},
		},
	})
	if vars["tool"] != missing {
		t.Errorf("tool = %q, want fallback to first %q", vars["tool"], missing)
	}

	// A null/empty first element must not become the fallback: the value should
	// stay a well-formed (if missing) path, not an empty string.
	vars = collectVariables(map[string]any{
		"variables": map[string]any{
			"tool": []any{nil, missing},
		},
	})
	if vars["tool"] != missing {
		t.Errorf("tool = %q, want fallback to first non-empty %q", vars["tool"], missing)
	}
}

func TestLibraryBinaryVariableIsPlainVariable(t *testing.T) {
	cfg := loadCatalog(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/libs/libdemo.yml": `
name: libdemo
variables:
  binary: /usr/lib64/libdemo.so.1
preflight:
  version: { type: command, command: ["/usr/bin/strings", "${binary}"], timeout: 10s, optional: true }
`,
	})
	resolved, errs := cfg.ResolveCatalog(CategoryLibrary, "libdemo")
	if len(errs) != 0 {
		t.Fatalf("ResolveCatalog() errors = %v", errs)
	}
	vars := nested(t, resolved.Tree, "variables")
	if got := cfgval.String(vars["binary"]); got != "/usr/lib64/libdemo.so.1" {
		t.Fatalf("variables.binary = %q, want library path", got)
	}
	preflight := nested(t, resolved.Tree, "preflight")
	if _, present := preflight["binary"]; present {
		t.Fatalf("library must not generate executable binary preflight: %v", preflight)
	}
}

func TestBuiltinNameAndDisplayNameVariables(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/services/db.yml": `
name: db
display_name: "MariaDB"
rules:
  guard-backup:
    type: guard
    blocks: [restart]
    if:
      active:
        check: service
    then:
      action: block
      message: "${display_name} backup is running on ${name}"
`,
		// Inherits the catalog service's display_name; name is its own.
		"services/db-main.yml": `
name: db-main
uses: db
service: db
`,
		// No display_name anywhere: ${display_name} must fall back to name.
		"services/plain.yml": `
name: plain
service: plain
rules:
  alert-x:
    type: alert
    if:
      failed:
        check: service
    then:
      action: alert
      message: "${display_name} is down"
`,
		// Explicit variable overrides the built-in.
		"services/custom.yml": `
name: custom
service: custom
variables:
  display_name: "Overridden"
rules:
  alert-y:
    type: alert
    if:
      failed:
        check: service
    then:
      action: alert
      message: "${display_name}"
`,
	})

	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	check := func(service, rule string, want string) {
		t.Helper()
		resolved, errs := cfg.Resolve(service)
		if len(errs) != 0 {
			t.Fatalf("Resolve(%q) errors = %v", service, errs)
		}
		then := nested(t, resolved.Tree, "rules", rule, "then")
		if got := cfgval.String(then["message"]); got != want {
			t.Errorf("%s message = %q, want %q", service, got, want)
		}
	}

	check("db-main", "guard-backup", "MariaDB backup is running on db-main")
	check("plain", "alert-x", "plain is down")
	check("custom", "alert-y", "Overridden")
}

func TestBuiltinHostServiceAndRuntimeVars(t *testing.T) {
	old := detectedHost
	detectedHost = "myhost"
	defer func() { detectedHost = old }()

	resolved := resolveInstance(t, map[string]string{
		"sermo.yml": baseGlobal,
		"services/web.yml": `
name: web
service: nginx
checks:
  ping:
    type: tcp
    host: "${host}"
    port: "80"
rules:
  alert-down:
    type: alert
    if: { failed: { check: ping } }
    then:
      action: alert
      message: "${service} on ${host}: ${event}/${action} at ${date}; ${rule.duration}/${rule.window}; ${check.name}/${check.type}/${check.metric}/${check.scope}/${check.op}/${check.threshold}/${check.value}"
`,
	}, "web")
	// ${host} falls back to the hostname (no user-defined host variable).
	if got := cfgval.String(nested(t, resolved.Tree, "checks", "ping")["host"]); got != "myhost" {
		t.Errorf("ping host = %q, want myhost", got)
	}
	// ${service} → the backend unit name; ${host} resolved; runtime vars deferred.
	msg := cfgval.String(nested(t, resolved.Tree, "rules", "alert-down", "then")["message"])
	if !strings.Contains(msg, "nginx on myhost") {
		t.Errorf("message = %q, want service/host substituted", msg)
	}
	for _, lit := range []string{
		"${event}",
		"${action}",
		"${date}",
		"${rule.duration}",
		"${rule.window}",
		"${check.name}",
		"${check.type}",
		"${check.metric}",
		"${check.scope}",
		"${check.op}",
		"${check.threshold}",
		"${check.value}",
	} {
		if !strings.Contains(msg, lit) {
			t.Errorf("message = %q, want %s left for runtime", msg, lit)
		}
	}
}

func TestBuiltinInitUserPidfileVars(t *testing.T) {
	oldInit, oldUser := detectedInit, detectedUser
	detectedInit, detectedUser = "openrc", "sermo"
	defer func() { detectedInit, detectedUser = oldInit, oldUser }()

	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"services/db.yml": `
name: db
service: postgresql
pidfile: "${pidfile}"
checks:
  who: { type: command, command: ["id", "-u", "${user}"] }
  init: { type: command, command: ["echo", "${init}"] }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	resolved, errs := cfg.Resolve("db")
	if len(errs) != 0 {
		t.Fatalf("Resolve() errors = %v", errs)
	}
	if got := cfgval.String(resolved.Tree["pidfile"]); got != "/run/postgresql.pid" {
		t.Errorf("${pidfile} = %q, want /run/postgresql.pid", got)
	}
	who, _ := nested(t, resolved.Tree, "checks", "who")["command"].([]any)
	if len(who) != 3 || who[2] != "sermo" {
		t.Errorf("${user} = %v, want sermo", who)
	}
	in, _ := nested(t, resolved.Tree, "checks", "init")["command"].([]any)
	if len(in) != 2 || in[1] != "openrc" {
		t.Errorf("${init} = %v, want openrc", in)
	}
}

func TestUserVariableOverridesBuiltinUserPidfile(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"services/db.yml": `
name: db
service: postgresql
variables:
  user: postgres
  pidfile: /run/postgresql/main.pid
pidfile: "${pidfile}"
checks:
  who: { type: command, command: ["id", "${user}"] }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	resolved, _ := cfg.Resolve("db")
	if got := cfgval.String(resolved.Tree["pidfile"]); got != "/run/postgresql/main.pid" {
		t.Errorf("pidfile = %q, want the explicit variable", got)
	}
	who, _ := nested(t, resolved.Tree, "checks", "who")["command"].([]any)
	if len(who) != 2 || who[1] != "postgres" {
		t.Errorf("user = %v, want explicit postgres", who)
	}
}

func TestUserHostVariableOverridesBuiltin(t *testing.T) {
	assertResolvedCheckField(t, map[string]string{
		"sermo.yml": baseGlobal,
		"services/web.yml": `
name: web
service: web
variables:
  host: 127.0.0.1
checks:
  ping: { type: tcp, host: "${host}", port: "80" }
`,
	}, "web", "ping", "host", "127.0.0.1")
}

func TestBuiltinPortVariable(t *testing.T) {
	// A top-level `port:` field feeds the built-in ${port}.
	assertResolvedCheckField(t, map[string]string{
		"sermo.yml": baseGlobal,
		"services/db.yml": `
name: db
service: db
port: 6379
checks:
  ping: { type: tcp, host: "127.0.0.1", port: "${port}" }
`,
	}, "db", "ping", "port", "6379")
}

func TestUserPortVariableOverridesBuiltin(t *testing.T) {
	// An explicit variables.port wins over the top-level `port:` field.
	assertResolvedCheckField(t, map[string]string{
		"sermo.yml": baseGlobal,
		"services/db.yml": `
name: db
service: db
port: 6379
variables: { port: 7000 }
checks:
  ping: { type: tcp, host: "127.0.0.1", port: "${port}" }
`,
	}, "db", "ping", "port", "7000")
}

// TestPortFieldReplacesInheritedPort pins the contract of the field: an instance
// sets its port once. The catalog's own variables.port won over it, so the checks
// probed the first instance and their rules restarted this one.
func TestPortFieldReplacesInheritedPort(t *testing.T) {
	cases := []struct {
		name, service, local, want string
	}{
		{"over the catalog service", "uses: db\nport: 3307\n", "", "3307"},
		{"over the clone source", "clone: first\nport: 3308\n", "", "3308"},
		{"over a global variable", "service: db\nport: 3309\nwatches: { ping: { check: { type: tcp, host: h, port: \"${port}\" } } }\n", "", "3309"},
		{"from a local override", "uses: db\nport: 3307\n", "port: 3310\n", "3310"},
		{"local override of a variable", "uses: db\nvariables: { port: 3307 }\n", "port: 3311\n", "3311"},
		{"variable in the same document wins", "uses: db\nport: 3307\nvariables: { port: 3312 }\n", "", "3312"},
		{"variable in a later document wins", "uses: db\nport: 3307\n", "variables: { port: 3313 }\n", "3313"},
		{"with a reference", "uses: db\nport: \"${listen}\"\nvariables: { listen: 3314 }\n", "", "3314"},
		{"empty", "uses: db\nport: \"\"\n", "", "3306"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"sermo.yml":               baseGlobal + "  variables: { port: 1 }\n",
				"catalog/services/db.yml": "name: db\nservice: db\nvariables: { port: 3306 }\nwatches: { ping: { check: { type: tcp, host: h, port: \"${port}\" } } }\n",
				"services/first.yml":      "name: first\nuses: db\n",
				"services/svc.yml":        "name: svc\n" + tc.service,
			}
			if tc.local != "" {
				files["services.local/svc.yml"] = "name: svc\n" + tc.local
			}
			assertResolvedCheckField(t, files, "svc", "ping", "port", tc.want)
		})
	}
}

func TestUndefinedPortVariableErrors(t *testing.T) {
	// With neither a top-level port nor a variables.port, ${port} is undefined.
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"services/db.yml": `
name: db
service: db
checks:
  ping: { type: tcp, host: "127.0.0.1", port: "${port}" }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if _, errs := cfg.Resolve("db"); len(errs) == 0 {
		t.Fatal("a ${port} with no port defined must error")
	}
}

func TestGlobalCustomVariables(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": `
engine: { backend: auto, runtime: /run/sermo }
paths:
  services: [ @ROOT@/services ]

defaults:
  policy: { cooldown: 5m }
  variables:
    cvar: /opt/data
    host: 10.0.0.9
`,
		"catalog/services/svc.yml": `
name: svc
checks:
  f: { type: file_exists, path: "${cvar}/file" }
  h: { type: command, command: ["echo", "${host}"] }
`,
		"services/a.yml": "name: a\nuses: svc\n",
		// b overrides the custom host with its own variable.
		"services/b.yml": "name: b\nuses: svc\nvariables: { host: 127.0.0.1 }\n",
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// custom var used in a service-level variable, then in a check.
	ra, errs := cfg.Resolve("a")
	if len(errs) != 0 {
		t.Fatalf("resolve a: %v", errs)
	}
	checkEntries := ra.Tree["checks"].(map[string]any)
	if got := checkEntries["f"].(map[string]any)["path"]; got != "/opt/data/file" {
		t.Fatalf("custom var not expanded: %v", got)
	}
	// custom host overrides the builtin host (custom > builtins).
	if got := checkEntries["h"].(map[string]any)["command"].([]any)[1]; got != "10.0.0.9" {
		t.Fatalf("custom host should override builtin, got %v", got)
	}
	// a service's own variable overrides the custom one (service > custom).
	rb, _ := cfg.Resolve("b")
	cmd := rb.Tree["checks"].(map[string]any)["h"].(map[string]any)["command"].([]any)
	if cmd[1] != "127.0.0.1" {
		t.Fatalf("service variable should override custom, got %v", cmd[1])
	}
}

// TestValidateRejectsMappingDocumentVariable pins that a service or catalog
// variable holding a mapping other than a from_file spec is an error, as in
// defaults.variables, instead of expanding to Go's map literal.
func TestValidateRejectsMappingDocumentVariable(t *testing.T) {
	issues := Validate(loadCatalog(t, map[string]string{
		"sermo.yml":                 baseGlobal,
		"catalog/services/base.yml": "name: base\nservice: base\nvariables:\n  opts: { bar: 1 }\n",
		"services/svc.yml": `name: svc
uses: base
variables:
  foo: { bar: 1 }
  conf: { from_file: /etc/x.conf, directive: port, default: "1" }
`,
	}))
	mustHave(t, issues, "variables.foo must be a scalar, a list or a from_file spec, not a mapping")
	mustHave(t, issues, "variables.opts must be a scalar, a list or a from_file spec, not a mapping")
	mustNotHave(t, issues, "variables.conf must be")
}

// TestVariableFromFileExtraction covers a variable whose value is read from a
// config file: `directive: port` extracts the value after "port" (OpenVPN
// style), `pattern:` extracts a regex group, and `default:` applies when neither
// the file nor the key is present.
func TestVariableFromFileExtraction(t *testing.T) {
	root := t.TempDir()
	vpnConf := filepath.Join(root, "vpn.conf")
	if err := os.WriteFile(vpnConf, []byte("# comment\nproto udp\nport 1195\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tomcatConf := filepath.Join(root, "server.xml")
	if err := os.WriteFile(tomcatConf, []byte(`<Connector port="8081" protocol="HTTP/1.1"/>`), 0o644); err != nil {
		t.Fatal(err)
	}
	nebulaConf := filepath.Join(root, "nebula.yml")
	if err := os.WriteFile(nebulaConf, []byte(`static_host_map:
  "203.0.113.1": ["203.0.113.216:4243"]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	catalogDir := filepath.Join(root, "catalog", "services")
	servicesDir := filepath.Join(root, "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(catalogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(file, content string) {
		if err := os.WriteFile(filepath.Join(catalogDir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	enable := func(name, service string) {
		body := fmt.Sprintf("name: %s\nuses: %s\n", name, service)
		if err := os.WriteFile(filepath.Join(servicesDir, name+".yml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	enable("myvpn", "vpn")
	enable("mycat", "cat")
	enable("mynb", "nebula")
	enable("mydfl", "dfl")
	write("vpn.yml", fmt.Sprintf(`
name: vpn
service: vpn
variables:
  config: "%s"
  port: { from_file: "${config}", directive: port, default: 1194 }
checks:
  tcp: { type: tcp, host: 127.0.0.1, port: "${port}", timeout: 2s }
`, vpnConf))
	write("cat.yml", fmt.Sprintf(`
name: cat
service: cat
variables:
  config: "%s"
  port: { from_file: "${config}", pattern: '<Connector[^>]*?\bport="(\d+)"', default: 8080 }
checks:
  tcp: { type: tcp, host: 127.0.0.1, port: "${port}", timeout: 2s }
`, tomcatConf))
	write("nebula.yml", fmt.Sprintf(`
name: nebula
service: nebula
variables:
  config: "%s"
  host:
    from_file: "${config}"
    pattern: '(?m)^\s*static_host_map:\s*\n\s*(?:"[^"]+"|[^:\n]+)\s*:\s*\[\s*"\[?([^"\]]+)\]?:(?:\d+)"'
    default: 127.0.0.1
  port:
    from_file: "${config}"
    pattern: '(?m)^\s*static_host_map:\s*\n\s*(?:"[^"]+"|[^:\n]+)\s*:\s*\[\s*"[^"]+:(\d+)"'
    default: 4242
checks:
  tcp: { type: tcp, host: "${host}", port: "${port}", timeout: 2s }
`, nebulaConf))
	write("dfl.yml", `
name: dfl
service: dfl
variables:
  config: "/nonexistent/path.conf"
  port: { from_file: "${config}", directive: port, default: 1194 }
checks:
  tcp: { type: tcp, host: 127.0.0.1, port: "${port}", timeout: 2s }
`)
	global := filepath.Join(root, "sermo.yml")
	if err := os.WriteFile(global, fmt.Appendf(nil, `
engine: { backend: auto, runtime: /run/sermo }
paths: { services: [ %s ]}
defaults: { policy: { cooldown: 5m } }
`, servicesDir), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	for _, tc := range []struct{ name, want string }{
		{"myvpn", "1195"},
		{"mycat", "8081"},
		{"mynb", "4243"},
		{"mydfl", "1194"},
	} {
		resolved, errs := cfg.Resolve(tc.name)
		if len(errs) != 0 {
			t.Fatalf("Resolve(%s) errors = %v", tc.name, errs)
		}
		if got := cfgval.String(nested(t, resolved.Tree, "checks", "tcp")["port"]); got != tc.want {
			t.Errorf("%s: port = %q, want %q", tc.name, got, tc.want)
		}
		if tc.name == "mynb" {
			if got := cfgval.String(nested(t, resolved.Tree, "checks", "tcp")["host"]); got != "203.0.113.216" {
				t.Errorf("%s: host = %q, want 203.0.113.216", tc.name, got)
			}
		}
	}
}

// TestCatalogVariablesReadEveryConfigForm runs the packaged patterns over the
// forms their files admit. A form a pattern misses falls back to the default or
// takes a neighbour's value, and the probe then dials an address nobody set.
func TestCatalogVariablesReadEveryConfigForm(t *testing.T) {
	root := repoRoot(t)
	for _, tc := range []struct{ service, conf, variable, want string }{
		{"nebula-%i", "static_host_map:\n  192.0.2.1: [203.0.113.7:4243, 198.51.100.9:4244]\n", "host", "203.0.113.7"},
		{"nebula-%i", "static_host_map:\n  192.0.2.1: [203.0.113.7:4243, 198.51.100.9:4244]\n", "port", "4243"},
		{"nebula-%i", "static_host_map:\n  '192.0.2.1': ['203.0.113.7:4243', '198.51.100.9:4244']\n", "host", "203.0.113.7"},
		{"nebula-%i", "static_host_map:\n  '192.0.2.1': ['203.0.113.7:4243', '198.51.100.9:4244']\n", "port", "4243"},
		{"nebula-%i", "static_host_map:\n  \"192.0.2.1\": [\"[2001:db8::7]:4243\"]\n", "host", "2001:db8::7"},
		{"nebula-%i", "static_host_map:\n  'fd00::1':\n    - '203.0.113.7:4243'\n", "host", "203.0.113.7"},
		{"nebula-%i", "static_host_map:\n  192.0.2.1:\n    - vpn.example.com:4243\n    - 198.51.100.9:4244\n", "port", "4243"},
		{"nebula-mgmt", "listen: \":9000\"\n", "port", "9000"},
		{"nebula-mgmt", "listen: 192.0.2.5:9000\n", "port", "9000"},
		{"nebula-mgmt", "listen: '[::1]:9000'\n", "port", "9000"},
		{"upsdrv", "[ups1]\n\tdriver = \"snmp-ups\"\n\tport = \"192.0.2.10\"\n", "driver", "snmp-ups"},
		{"upsdrv", "[ups1]\n\tdriver = blazer_ser # rack\n", "driver", "blazer_ser"},
		{"upsdrv.%i", "[ups1]\n\tdriver = \"snmp-ups\"\n[ups2]\n\tdriver = usbhid-ups\n", "driver", "snmp-ups"},
	} {
		spec := nested(t, catalogDocByName(t, root, "services", tc.service), "variables", tc.variable)
		pattern := strings.ReplaceAll(cfgval.String(spec["pattern"]), "${instance}", "ups1")
		got := ""
		if match := regexp.MustCompile(pattern).FindStringSubmatch(tc.conf); match != nil {
			got = match[1]
		}
		if got != tc.want {
			t.Errorf("%s %s from %q = %q, want %q", tc.service, tc.variable, tc.conf, got, tc.want)
		}
	}
}

func TestNUTDriverServiceResolvesUPSConfigDriver(t *testing.T) {
	root := t.TempDir()
	upsConf := filepath.Join(root, "ups.conf")
	if err := os.WriteFile(upsConf, []byte(`
[sai1]
  driver = usbhid-ups
  port = auto

[rack.snmp]
  driver = snmp-ups
  port = 192.0.2.10
`), 0o644); err != nil {
		t.Fatal(err)
	}
	catalogDir := filepath.Join(root, "catalog", "services")
	servicesDir := filepath.Join(root, "services")
	if err := os.MkdirAll(catalogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	nutBody := fmt.Sprintf(`
display_name: NUT UPS Drivers
category: hardware
service:
  systemd:
    - nut-driver.target
  openrc:
    - upsdrv
variables:
  config: %s
  instance:
    from_file: ${config}
    pattern: (?m)^\s*\[([A-Za-z0-9_.-]+)\]\s*$
    default: ""
  driver:
    from_file: ${config}
    pattern: (?m)^\s*driver\s*=\s*([A-Za-z0-9_.-]+)\s*$
    default: usbhid-ups
pidfile: /run/nut/${driver}-${instance}.pid
processes:
  main:
    cmd: /nut/${driver}(?:\s|$)
checks:
  process:
    type: process
    exe_any:
      - /usr/lib64/nut/${driver}
      - /lib64/nut/${driver}
`, upsConf)
	write(filepath.Join(catalogDir, "upsdrv.yml"), "name: upsdrv\n"+nutBody)
	write(filepath.Join(catalogDir, "upsdrv-instance.yml"), fmt.Sprintf(`name: upsdrv.%%i
display_name: NUT UPS Driver ${instance}
category: hardware
service:
  systemd:
    - nut-driver@${instance}
  openrc:
    - upsdrv.${instance}
variables:
  config: %s
  driver:
    from_file: ${config}
    pattern: (?ms)^\s*\[${instance}\]\s*$.*?^\s*driver\s*=\s*([A-Za-z0-9_.-]+)\s*$
    default: usbhid-ups
pidfile: /run/nut/${driver}-${instance}.pid
checks:
  process:
    type: process
    exe_any:
      - /usr/lib64/nut/${driver}
      - /lib64/nut/${driver}
`, upsConf))
	write(filepath.Join(servicesDir, "upsdrv.yml"), "name: upsdrv-main\nuses: upsdrv\n")
	write(filepath.Join(servicesDir, "rack.yml"), "name: rack\nuses: upsdrv.rack.snmp\n")
	global := filepath.Join(root, "sermo.yml")
	write(global, fmt.Sprintf(`
engine: { backend: systemd, runtime: /run/sermo }
paths: { services: [ %s ]}
defaults: { policy: { cooldown: 5m } }
`, servicesDir))

	cfg, err := loadConfig(t, global, withServiceUnits("systemd", []string{"nut-driver@rack.snmp.service"}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if _, ok := cfg.CatalogServices["upsdrv.rack.snmp"]; !ok {
		t.Fatal("expected materialized upsdrv.rack.snmp catalog service")
	}

	base, errs := cfg.Resolve("upsdrv-main")
	if len(errs) != 0 {
		t.Fatalf("Resolve(upsdrv-main) errors = %v", errs)
	}
	if got := cfgval.String(base.Tree["pidfile"]); got != "/run/nut/usbhid-ups-sai1.pid" {
		t.Fatalf("base pidfile = %q, want /run/nut/usbhid-ups-sai1.pid", got)
	}
	baseExes := cfgval.StringList(nested(t, base.Tree, "checks", "process")["exe_any"])
	if !slices.Contains(baseExes, "/usr/lib64/nut/usbhid-ups") {
		t.Fatalf("base process exe_any = %v, want usbhid-ups path", baseExes)
	}

	inst, errs := cfg.Resolve("rack")
	if len(errs) != 0 {
		t.Fatalf("Resolve(rack) errors = %v", errs)
	}
	if got := ServiceUnit(inst.Tree, "rack"); got != "nut-driver@rack.snmp" {
		t.Fatalf("instance service = %q, want nut-driver@rack.snmp", got)
	}
	if got := cfgval.String(inst.Tree["pidfile"]); got != "/run/nut/snmp-ups-rack.snmp.pid" {
		t.Fatalf("instance pidfile = %q, want /run/nut/snmp-ups-rack.snmp.pid", got)
	}
	instExes := cfgval.StringList(nested(t, inst.Tree, "checks", "process")["exe_any"])
	if !slices.Contains(instExes, "/usr/lib64/nut/snmp-ups") {
		t.Fatalf("instance process exe_any = %v, want snmp-ups path", instExes)
	}
}

// TestFromFilePathUsesBuiltins pins that a from_file path sees resolved built-ins
// and global variables: ${service} still held the field's own references, so the
// default was used without a word, and an app's path failed only in the services
// that link the app.
func TestFromFilePathUsesBuiltins(t *testing.T) {
	old := detectedHostname
	detectedHostname = "host-a"
	t.Cleanup(func() { detectedHostname = old })
	dir := t.TempDir()
	writeFile(t, dir, "mon@host-a.conf", "port 1234\ninstance b\n")
	writeFile(t, dir, "tool-host-a.conf", "port 5678\n")
	cases := []struct {
		name, body, arg, want string
	}{
		{"service field in the path", "service: \"mon@${hostname}\"\nvariables:\n  port: { from_file: \"${confdir}/${service}.conf\", directive: port, default: 99 }\n", "${port}", "1234"},
		{"file value in the service field", "service: \"mon@${inst}\"\nvariables:\n  inst: { from_file: \"${confdir}/mon@host-a.conf\", directive: instance, default: x }\n", "${service}", "mon@b"},
		{"path of a linked app", "service: x\napps: [tool]\n", "${port}", "5678"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolved := resolveInstance(t, map[string]string{
				"sermo.yml":             baseGlobal + "  variables: { confdir: " + dir + " }\n",
				"catalog/apps/tool.yml": "name: tool\nvariables:\n  port: { from_file: \"${confdir}/${name}-${hostname}.conf\", directive: port, default: 99 }\n",
				"services/svc.yml":      "name: svc\n" + tc.body + "commands:\n  show: { command: [\"/bin/echo\", \"" + tc.arg + "\"] }\n",
			}, "svc")
			if got := cfgval.StringArray(nested(t, resolved.Tree, "commands", "show")["command"]); len(got) != 2 || got[1] != tc.want {
				t.Fatalf("command = %q, want %s", got, tc.want)
			}
		})
	}
}

// TestFromFileChainsInDependencyOrder covers a from_file variable whose path is
// another from_file variable (an include directive). Reading them in map order
// made the result flip between the included file's value and the default from
// one resolution to the next; a reference cycle has no correct order at all.
func TestFromFileChainsInDependencyOrder(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "main.conf")
	inc := filepath.Join(dir, "inc.conf")
	if err := os.WriteFile(main, []byte("include "+inc+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inc, []byte("port 4242\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := loadCatalog(t, map[string]string{
		"sermo.yml": baseGlobal,
		"services/chain.yml": fmt.Sprintf(`
name: chain
service: chain
variables:
  main: %q
  a_port: { from_file: "${z_inc}", directive: port, default: 1 }
  z_inc: { from_file: "${main}", directive: include, default: /nonexistent }
checks:
  tcp: { type: tcp, host: 127.0.0.1, port: "${a_port}" }
`, main),
		"services/loop.yml": `
name: loop
service: loop
variables:
  a: { from_file: "/etc/${b}", directive: x, default: a }
  b: { from_file: "/etc/${a}", directive: x, default: b }
`,
	})
	for range 20 {
		resolved, errs := cfg.Resolve("chain")
		if len(errs) != 0 {
			t.Fatalf("Resolve(chain) errors = %v", errs)
		}
		if got := cfgval.String(nested(t, resolved.Tree, "checks", "tcp")["port"]); got != "4242" {
			t.Fatalf("chained from_file port = %q, want 4242 from the included file", got)
		}
	}
	_, errs := cfg.Resolve("loop")
	if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, "cycle: a -> b -> a") }) {
		t.Fatalf("Resolve(loop) errors = %v, want a from_file cycle", errs)
	}
}

// TestFromFileReadsThePathAsWritten pins that a path the operator composes is
// read, not refused for its form: `${dir}/x.conf` with a trailing slash in dir
// holds a double slash, and hostfs.ReadFile's clean-path rule made that look like
// a missing file, so the default took over with no diagnostic. A relative path has
// no base a daemon and a sermoctl share, so it is a configuration error instead.
func TestFromFileReadsThePathAsWritten(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "vpn.conf"), []byte("port 1234\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, confdir, wantPort, wantErr string }{
		{name: "clean", confdir: root, wantPort: "1234"},
		{name: "trailing slash", confdir: root + "/", wantPort: "1234"},
		{name: "traversal", confdir: root + "/sub/..", wantPort: "1234"},
		{name: "missing file keeps the default", confdir: root + "/absent", wantPort: "99"},
		{name: "relative path", confdir: "etc", wantErr: `variables.port.from_file "etc/vpn.conf" must be an absolute path`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfig(t, writeConfig(t, map[string]string{
				"sermo.yml": baseGlobal,
				"services/svc.yml": fmt.Sprintf(`
name: svc
service: svc
variables:
  confdir: "%s"
  port: { from_file: "${confdir}/vpn.conf", directive: port, default: 99 }
checks:
  tcp: { type: tcp, host: 127.0.0.1, port: "${port}", timeout: 2s }
`, tc.confdir),
			}))
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			resolved, errs := cfg.Resolve("svc")
			if tc.wantErr != "" {
				if !slices.Contains(errs, tc.wantErr) {
					t.Fatalf("Resolve() errors = %v, want %q", errs, tc.wantErr)
				}
				return
			}
			if len(errs) != 0 {
				t.Fatalf("Resolve() errors = %v", errs)
			}
			if got := nested(t, resolved.Tree, "checks", "tcp")["port"]; got != tc.wantPort {
				t.Fatalf("port = %v, want %s", got, tc.wantPort)
			}
		})
	}
}

// TestBuiltinsFromFieldsResolveTheirReferences pins that a built-in read from a
// service field carries the field's resolved value. It was copied raw and
// expansion runs once, so ${service} on a `foo@${hostname}` unit came out literal.
func TestBuiltinsFromFieldsResolveTheirReferences(t *testing.T) {
	old := detectedHostname
	detectedHostname = "host-a"
	t.Cleanup(func() { detectedHostname = old })
	cases := []struct {
		name, body, arg, want string
	}{
		{"service", "service: \"foo@${hostname}\"\n", "${service} ${pidfile}", "foo@host-a /run/foo@host-a.pid"},
		{"per-init service", "service: { systemd: [\"foo@${hostname}\"] }\n", "${service} ${pidfile}", "foo@host-a /run/foo@host-a.pid"},
		{"port", "service: foo\nport: \"${listen}\"\nvariables: { listen: 8080 }\n", "${port}", "8080"},
		{"display name", "service: foo\ndisplay_name: \"${hostname} cache\"\n", "${display_name}", "host-a cache"},
		{"explicit variable stays", "service: \"foo@${hostname}\"\nvariables: { service: bar }\n", "${service} ${pidfile}", "bar /run/bar.pid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfig(t, writeConfig(t, map[string]string{
				"sermo.yml":        baseGlobal,
				"services/svc.yml": "name: svc\n" + tc.body + "processes: {}\ncommands:\n  show: { command: [\"/bin/echo\", \"" + tc.arg + "\"] }\n",
			}))
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			resolved, errs := cfg.Resolve("svc")
			if len(errs) != 0 {
				t.Fatalf("Resolve() errors = %v", errs)
			}
			got := cfgval.StringArray(nested(t, resolved.Tree, "commands", "show")["command"])
			if len(got) != 2 || got[1] != tc.want {
				t.Fatalf("command = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("a broken field reports once", func(t *testing.T) {
		cfg, err := loadConfig(t, writeConfig(t, map[string]string{
			"sermo.yml":        baseGlobal,
			"services/svc.yml": "name: svc\nservice: \"foo@${missing}\"\nprocesses: {}\n",
		}))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		_, errs := cfg.Resolve("svc")
		if want := []string{"variable ${missing} used in service but not defined"}; !slices.Equal(errs, want) {
			t.Fatalf("Resolve() errors = %v, want %v", errs, want)
		}
	})
}
