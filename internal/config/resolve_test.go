package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
)

func TestResolveMergesDefaultsServiceOverrides(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/services/apache.yml": `
name: apache
variables:
  host: 127.0.0.1
  port: 8080
checks:
  http:
    type: http
    url: "http://${host}:${port}/health"
    expect_status: 200
policy:
  max_actions: 3
`,
		"services/apache-main.yml": `
name: apache-main
uses: apache
checks:
  http:
    url: "http://${host}:${port}/"
`,
	})

	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	resolved, errs := cfg.Resolve("apache-main")
	if len(errs) != 0 {
		t.Fatalf("Resolve() errors = %v", errs)
	}

	http := nested(t, resolved.Tree, "checks", "http")
	if got := http["url"]; got != "http://127.0.0.1:8080/" {
		t.Errorf("url = %v, want override expanded", got)
	}
	if got := cfgval.String(http["expect_status"]); got != "200" {
		t.Errorf("expect_status = %v, want inherited 200", got)
	}
	policy := nested(t, resolved.Tree, "policy")
	if got := cfgval.String(policy["cooldown"]); got != "5m" {
		t.Errorf("cooldown = %v, want default 5m", got)
	}
	if got := cfgval.String(policy["max_actions"]); got != "3" {
		t.Errorf("max_actions = %v, want service 3", got)
	}
	stop := nested(t, resolved.Tree, "stop_policy")
	if got := cfgval.String(stop["graceful_timeout"]); got != "30s" {
		t.Errorf("graceful_timeout = %v, want default 30s", got)
	}
}

func TestResolveDryRunDefaultsTargets(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": `
engine:
  runtime: /run/sermo
  backend: auto
paths:
  services: [ @ROOT@/services ]
  watches: [ @ROOT@/watches ]

defaults:
  dry_run: true
  policy: { cooldown: 5m }
watches:
  load-live:
    dry_run: false
    check:
      type: load
      load1: { op: ">", value: 10 }
    then: { notify: [none] }
`,
		"catalog/services/demo.yml": `
name: demo
service: demo
`,
		"services/demo.yml": `
name: demo
uses: demo
`,
		"watches/data.yml": `
name: data
check:
  type: storage
  path: /data
  used_pct: { op: ">=", value: "90%" }
`,
	})

	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	svc, errs := cfg.Resolve("demo")
	if len(errs) != 0 {
		t.Fatalf("Resolve() errors = %v", errs)
	}
	if !DryRun(svc.Tree) {
		t.Fatal("service should inherit defaults.dry_run")
	}
	storage, errs := cfg.ResolveStorage("data")
	if len(errs) != 0 {
		t.Fatalf("ResolveStorage() errors = %v", errs)
	}
	if !DryRun(storage.Tree) {
		t.Fatal("storage should inherit defaults.dry_run")
	}
	watches, errs := cfg.ResolveWatches()
	if len(errs) != 0 {
		t.Fatalf("ResolveWatches() errors = %v", errs)
	}
	watch, ok := watches["load-live"].(map[string]any)
	if !ok {
		t.Fatalf("watch not resolved: %v", watches)
	}
	if DryRun(watch) {
		t.Fatal("watch dry_run false should override defaults.dry_run")
	}
	capacity, ok := watches["data"].(map[string]any)
	if !ok {
		t.Fatalf("storage watch not resolved: %v", watches)
	}
	if !DryRun(capacity) {
		t.Fatal("storage watch should inherit defaults.dry_run")
	}
}

func TestCloneOverridesVariableBeforeExpansion(t *testing.T) {
	assertResolvedCheckField(t, map[string]string{
		"sermo.yml": baseGlobal,
		"services/redis-main.yml": `
name: redis-main
variables:
  port: 6379
checks:
  ping:
    type: tcp
    port: "${port}"
`,
		"services/redis-cache.yml": `
name: redis-cache
clone: redis-main
variables:
  port: 6380
`,
	}, "redis-cache", "ping", "port", "6380")
}

// The daemon builds workers from the documents' own `enabled`, so the resolved
// tree the CLI reads must not take the clone source's switch either.
func TestCloneDoesNotInheritEnabled(t *testing.T) {
	cfg, err := loadConfig(t, writeConfig(t, map[string]string{
		"sermo.yml":              baseGlobal,
		"services/base.yml":      "name: base\nservice: base\nenabled: false\n",
		"services/instance.yml":  "name: instance\nclone: base\nservice: instance\n",
		"services/chained.yml":   "name: chained\nclone: instance\nservice: chained\n",
		"services/off-clone.yml": "name: off-clone\nclone: chained\nservice: off-clone\nenabled: false\n",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got, want := cfg.EnabledServiceNames(), []string{"chained", "instance"}; !slices.Equal(got, want) {
		t.Fatalf("EnabledServiceNames() = %v, want %v", got, want)
	}
	for name, disabled := range map[string]bool{"base": true, "instance": false, "chained": false, "off-clone": true} {
		resolved, errs := cfg.Resolve(name)
		if len(errs) != 0 {
			t.Fatalf("Resolve(%s) errors = %v", name, errs)
		}
		if got := cfgval.Disabled(resolved.Tree); got != disabled {
			t.Fatalf("Resolve(%s) disabled = %t, want %t (tree %v)", name, got, disabled, resolved.Tree)
		}
	}
}

func TestMultiInstanceServiceOverridesPerInstance(t *testing.T) {
	// Two services share one catalog service (same binary, checks and rules) but each
	// overrides only the variables that make an instance unique: listen port,
	// pidfile and config path. This is the supported pattern for running e.g.
	// two MariaDB or php-fpm instances off a single catalog service — no new mechanism
	// is needed beyond `uses` + per-instance `variables`.
	cfg, err := loadConfig(t, writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/services/dbserver.yml": `
name: dbserver
service:
  systemd: [dbserver]
variables:
  host: 127.0.0.1
  port: 3306
  pidfile: /run/dbserver/main.pid
  config: /etc/dbserver/main.cnf
pidfile: "${pidfile}"
checks:
  tcp:
    type: tcp
    host: "${host}"
    port: "${port}"
  config:
    type: command
    command: ["dbserverd", "--defaults-file=${config}", "--help"]
`,
		"services/db-inst1.yml": `
name: db-inst1
uses: dbserver
service: db-inst1
variables:
  port: 3306
  pidfile: /run/dbserver/inst1.pid
  config: /etc/dbserver/inst1.cnf
`,
		"services/db-inst2.yml": `
name: db-inst2
uses: dbserver
service: db-inst2
variables:
  port: 3307
  pidfile: /run/dbserver/inst2.pid
  config: /etc/dbserver/inst2.cnf
`,
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	type want struct{ port, pidfile, config string }
	cases := map[string]want{
		"db-inst1": {port: "3306", pidfile: "/run/dbserver/inst1.pid", config: "/etc/dbserver/inst1.cnf"},
		"db-inst2": {port: "3307", pidfile: "/run/dbserver/inst2.pid", config: "/etc/dbserver/inst2.cnf"},
	}
	for name, w := range cases {
		resolved, errs := cfg.Resolve(name)
		if len(errs) != 0 {
			t.Fatalf("Resolve(%s) errors = %v", name, errs)
		}
		if got := cfgval.String(nested(t, resolved.Tree, "checks", "tcp")["port"]); got != w.port {
			t.Errorf("%s tcp.port = %q, want %q", name, got, w.port)
		}
		if got := cfgval.String(resolved.Tree["pidfile"]); got != w.pidfile {
			t.Errorf("%s pidfile = %q, want %q", name, got, w.pidfile)
		}
		if got := cfgval.String(nested(t, resolved.Tree, "checks", "pidfile")["path"]); got != w.pidfile {
			t.Errorf("%s checks.pidfile.path = %q, want %q", name, got, w.pidfile)
		}
		cmd, _ := nested(t, resolved.Tree, "checks", "config")["command"].([]any)
		if joined := fmt.Sprint(cmd...); !strings.Contains(joined, w.config) {
			t.Errorf("%s config check command = %v, want to contain %q", name, cmd, w.config)
		}
	}
}

func TestExpandAnalyzeResolvesUseSilenceRules(t *testing.T) {
	resolved := resolveInstance(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/patterns/common.yml": `
name: common
rules:
  - { id: dep,  match: "(?i)deprecated", severity: warning }
  - { id: note, match: "(?i)note",       severity: warning }
`,
		"catalog/services/svc.yml": `
name: svc
variables:
  binary: /bin/true
watches:
  config-files:
    check:
      type: command
      command: ["${binary}"]
      analyze:
        use: [common]
        silence: [dep]
        rules:
          - { id: local, match: "(?i)ok", severity: ok }
`,
		"services/svc-main.yml": "name: svc-main\nuses: svc\n",
	}, "svc-main")
	checkEntries := resolved.Tree["checks"].(map[string]any)
	analyze := checkEntries["config-files"].(map[string]any)["analyze"].(map[string]any)
	ruleEntries := analyze["rules"].([]any)
	if len(ruleEntries) != 2 {
		t.Fatalf("want 2 resolved rules (note + local), got %d: %v", len(ruleEntries), ruleEntries)
	}
	ids := []string{idOf(ruleEntries[0]), idOf(ruleEntries[1])}
	if ids[0] != "local" || ids[1] != "note" {
		t.Fatalf("resolved rule order = %v, want [local note] (local first for precedence, dep silenced)", ids)
	}
	if _, present := analyze["use"]; present {
		t.Errorf("use must be consumed during resolution")
	}
	if _, present := analyze["silence"]; present {
		t.Errorf("silence must be consumed during resolution")
	}
}

func TestExpandAnalyzeUnknownSetAndBadSilence(t *testing.T) {
	mk := func(analyze string) []string {
		global := writeConfig(t, map[string]string{
			"sermo.yml":                   baseGlobal,
			"catalog/patterns/common.yml": "name: common\nrules:\n  - { id: dep, match: x, severity: warning }\n",
			"catalog/services/svc.yml":    "name: svc\nvariables:\n  binary: /bin/true\nwatches:\n  config-files:\n    check:\n      type: command\n      command: [\"${binary}\"]\n      analyze:\n" + analyze,
			"services/svc-main.yml":       "name: svc-main\nuses: svc\n",
		})
		cfg, err := loadConfig(t, global)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		_, errs := cfg.Resolve("svc-main")
		return errs
	}
	if errs := mk("        use: [nope]\n"); !hasSub(errs, "not a patterns set") {
		t.Errorf("unknown set should error, got %v", errs)
	}
	if errs := mk("        use: [common]\n        silence: [ghost]\n"); !hasSub(errs, "not present in the inherited sets") {
		t.Errorf("bad silence id should error, got %v", errs)
	}
	// With local rules present a malformed use/silence used to vanish: the
	// check ran on its local rules alone and nothing reported it.
	local := "        rules:\n          - { id: own, match: y, severity: warning }\n"
	for field, block := range map[string]string{
		"use":     "        use: { common: true }\n" + local,
		"use ":    "        use: [common, 7]\n" + local,
		"silence": "        use: [common]\n        silence: { dep: true }\n" + local,
	} {
		want := "analyze." + strings.TrimSpace(field) + " must be a string or list of strings"
		if errs := mk(block); !hasSub(errs, want) {
			t.Errorf("malformed %s = %v, want %q", field, errs, want)
		}
	}
}

func TestExpandAnalyzeRejectsMalformedLocalRules(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rules   string
		wantErr bool
	}{
		{name: "absent"},
		{name: "empty list", rules: "[]"},
		{name: "valid list", rules: "[{ id: own, match: y, severity: warning }]"},
		{name: "null", rules: "null", wantErr: true},
		{name: "mapping", rules: "{ id: own, match: y, severity: warning }", wantErr: true},
		{name: "string", rules: "warning", wantErr: true},
		{name: "number", rules: "42", wantErr: true},
	} {
		for _, inherited := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/inherited=%t", tc.name, inherited), func(t *testing.T) {
				block := ""
				if inherited {
					block += "        use: [common]\n"
				}
				if tc.rules != "" {
					block += "        rules: " + tc.rules + "\n"
				}
				analyze := "      analyze: {}\n"
				if block != "" {
					analyze = "      analyze:\n" + block
				}
				global := writeConfig(t, map[string]string{
					"sermo.yml":                   baseGlobal,
					"catalog/patterns/common.yml": "name: common\nrules:\n  - { id: dep, match: x, severity: warning }\n",
					"catalog/services/svc.yml":    "name: svc\nwatches:\n  config-files:\n    check:\n      type: command\n      command: [/test/tool]\n" + analyze,
					"services/svc-main.yml":       "name: svc-main\nuses: svc\n",
				})
				cfg, err := loadConfig(t, global)
				if err != nil {
					t.Fatalf("Load() error = %v", err)
				}
				_, errs := cfg.Resolve("svc-main")
				if tc.wantErr {
					if !hasSub(errs, "watches.config-files.check.analyze.rules must be a list") {
						t.Fatalf("Resolve() errors = %v, want malformed rules rejected", errs)
					}
				} else if len(errs) != 0 {
					t.Fatalf("Resolve() errors = %v, want valid local rules accepted", errs)
				}
			})
		}
	}
}

func TestExpandPidfileDesugars(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/services/svc.yml": `
name: svc
pidfile: /run/svc.pid
checks:
  service: { type: service, expect: active }
`,
		"services/svc-main.yml": "name: svc-main\nuses: svc\n",
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	resolved, errs := cfg.Resolve("svc-main")
	if len(errs) != 0 {
		t.Fatalf("Resolve() errors = %v", errs)
	}
	if got := cfgval.String(resolved.Tree["pidfile"]); got != "/run/svc.pid" {
		t.Fatalf("pidfile = %q, want /run/svc.pid", got)
	}
	if _, present := resolved.Tree["processes"]; present {
		t.Fatalf("pidfile must not create public processes entry: %v", resolved.Tree["processes"])
	}
	// Gated health check.
	checkEntries := resolved.Tree["checks"].(map[string]any)
	chk := checkEntries["pidfile"].(map[string]any)
	if chk["type"] != "pidfile" || chk["path"] != "/run/svc.pid" {
		t.Fatalf("pidfile check = %v", chk)
	}
	req, _ := chk["requires"].([]any)
	if len(req) != 1 || req[0] != "service" {
		t.Fatalf("pidfile check requires = %v, want [service]", chk["requires"])
	}
}

func TestExpandPidfileCandidateListDesugars(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/services/svc.yml": `
name: svc
pidfile:
  - /run/svc-main.pid
  - /run/svc-legacy.pid
checks:
  service: { type: service, expect: active }
`,
		"services/svc-main.yml": "name: svc-main\nuses: svc\n",
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	resolved, errs := cfg.Resolve("svc-main")
	if len(errs) != 0 {
		t.Fatalf("Resolve() errors = %v", errs)
	}
	want := []string{"/run/svc-main.pid", "/run/svc-legacy.pid"}
	if got := cfgval.StringList(resolved.Tree["pidfile"]); !slices.Equal(got, want) {
		t.Fatalf("pidfile paths = %v, want %v", got, want)
	}
	checkEntries := resolved.Tree["checks"].(map[string]any)
	chk := checkEntries["pidfile"].(map[string]any)
	if got := cfgval.StringList(chk["path"]); !slices.Equal(got, want) {
		t.Fatalf("check pidfile paths = %v, want %v", got, want)
	}
}

func TestExpandPidfileOptionalMapDesugars(t *testing.T) {
	resolved := resolveInstance(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/services/svc.yml": `
name: svc
pidfile:
  path: /run/svc.pid
  optional: true
checks:
  service: { type: service, expect: active }
`,
		"services/svc-main.yml": "name: svc-main\nuses: svc\n",
	}, "svc-main")
	if got := cfgval.String(resolved.Tree["pidfile"]); got != "/run/svc.pid" {
		t.Fatalf("pidfile = %q, want /run/svc.pid", got)
	}
	chk := nested(t, resolved.Tree, "checks", "pidfile")
	if optional, _ := chk["optional"].(bool); !optional {
		t.Fatalf("pidfile check optional = %v, want true", chk["optional"])
	}
}

func TestExpandPidfilesDesugarsByRole(t *testing.T) {
	resolved := resolveInstance(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/services/svc.yml": `
name: svc
pidfiles:
  main:
    - /run/svc-main.pid
    - /run/svc.pid
  helper: /run/svc-helper.pid
processes:
  main:
    exe: /usr/sbin/svc
    user: svc
  helper:
    exe: /usr/sbin/svc-helper
    user: svc
checks:
  service: { type: service, expect: active }
`,
		"services/svc-main.yml": "name: svc-main\nuses: svc\n",
	}, "svc-main")
	pidfiles := resolved.Tree["pidfiles"].(map[string]any)
	if got, want := cfgval.StringList(pidfiles["main"]), []string{"/run/svc-main.pid", "/run/svc.pid"}; !slices.Equal(got, want) {
		t.Fatalf("pidfiles.main = %v, want %v", got, want)
	}
	if got := cfgval.String(pidfiles["helper"]); got != "/run/svc-helper.pid" {
		t.Fatalf("pidfiles.helper = %q, want /run/svc-helper.pid", got)
	}
	checkEntries := resolved.Tree["checks"].(map[string]any)
	main := checkEntries["pidfile-main"].(map[string]any)
	if got := cfgval.StringList(main["path"]); !slices.Equal(got, []string{"/run/svc-main.pid", "/run/svc.pid"}) {
		t.Fatalf("check pidfile-main path = %v", got)
	}
	helper := checkEntries["pidfile-helper"].(map[string]any)
	if got := cfgval.String(helper["path"]); got != "/run/svc-helper.pid" {
		t.Fatalf("check pidfile-helper path = %v", got)
	}
}

func TestExpandFileShorthandsDesugar(t *testing.T) {
	tests := []struct {
		name, shorthand string
		paths           []string
	}{
		{"socket", "socket", []string{"/run/svc-main.sock", "/run/svc-legacy.sock"}},
		{"lockfile", "lockfile", []string{"/run/lock/svc-main.lock", "/run/lock/svc-legacy.lock"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			global := writeConfig(t, map[string]string{
				"sermo.yml":                baseGlobal,
				"catalog/services/svc.yml": fmt.Sprintf("name: svc\n%s:\n  path:\n    - %s\n    - %s\n  optional: true\nchecks:\n  service: { type: service, expect: active }\n", tc.shorthand, tc.paths[0], tc.paths[1]),
				"services/svc-main.yml":    "name: svc-main\nuses: svc\n",
			})
			cfg, err := loadConfig(t, global)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			resolved, errs := cfg.Resolve("svc-main")
			if len(errs) != 0 {
				t.Fatalf("Resolve() errors = %v", errs)
			}
			if _, present := resolved.Tree[tc.shorthand]; present {
				t.Errorf("top-level %s key must be consumed", tc.shorthand)
			}
			chk := nested(t, resolved.Tree, "checks", tc.shorthand)
			if chk["type"] != tc.shorthand || !slices.Equal(cfgval.StringList(chk["path"]), tc.paths) {
				t.Fatalf("%s check = %v, want candidate list %v", tc.shorthand, chk, tc.paths)
			}
			if optional, _ := chk["optional"].(bool); !optional {
				t.Fatalf("%s optional = %v, want true", tc.shorthand, chk["optional"])
			}
			req, _ := chk["requires"].([]any)
			if len(req) != 1 || req[0] != "service" {
				t.Fatalf("%s requires = %v, want [service]", tc.shorthand, chk["requires"])
			}
		})
	}
}

func TestExpandLockfileUsesVariable(t *testing.T) {
	assertExpandedVar(t, "lockfile", "/run/lock/svc.lock")
}

func TestExpandLockfileRejectsRelativeCandidate(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/services/svc.yml": `
name: svc
lockfile: run/lock/svc.lock
checks:
  service: { type: service, expect: active }
`,
		"services/svc-main.yml": "name: svc-main\nuses: svc\n",
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	_, errs := cfg.Resolve("svc-main")
	if !hasSub(errs, `lockfile path "run/lock/svc.lock" must be absolute`) {
		t.Fatalf("Resolve() errors = %v, want relative lockfile path error", errs)
	}
}

func TestResolveWatchesExpandsCustomVars(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": `
engine: { backend: auto, runtime: /run/sermo }
paths:
  services: [ @ROOT@/services ]

defaults:
  policy: { cooldown: 5m }
  variables: { cdir: /var/spool }
watches:
  w: { check: { type: file_exists, path: "${cdir}/flag" } }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	watches, errs := cfg.ResolveWatches()
	if len(errs) != 0 {
		t.Fatalf("ResolveWatches: %v", errs)
	}
	got := watches["w"].(map[string]any)["check"].(map[string]any)["path"]
	if got != "/var/spool/flag" {
		t.Fatalf("watch custom var not expanded: %v", got)
	}
}

func TestResolveWatchesDoesNotMutateLoadedTree(t *testing.T) {
	configured := map[string]any{
		"disk": map[string]any{
			WatchKeyCheck: map[string]any{
				checks.CheckKeyType: checks.CheckTypeStorage,
				keyPath:             "/srv/${data}",
			},
		},
	}
	cfg := &Config{Global: Global{
		Raw: map[string]any{
			sectionWatches: configured,
			sectionDefaults: map[string]any{
				keyDryRun:        true,
				sectionVariables: map[string]any{"data": "data"},
			},
		},
	}}

	resolved, errs := cfg.ResolveWatches()
	if len(errs) > 0 {
		t.Fatalf("ResolveWatches() errors = %v", errs)
	}
	entry := resolved["disk"].(map[string]any)
	if got := entry[keyDryRun]; got != true {
		t.Fatalf("resolved dry_run = %v, want true", got)
	}
	check := entry[WatchKeyCheck].(map[string]any)
	if got := check[keyPath]; got != "/srv/data" {
		t.Fatalf("resolved path = %q, want /srv/data", got)
	}
	loaded := configured["disk"].(map[string]any)
	if _, present := loaded[keyDryRun]; present {
		t.Fatal("ResolveWatches() added dry_run to the loaded watch")
	}
	loadedCheck := loaded[WatchKeyCheck].(map[string]any)
	if got := loadedCheck[keyPath]; got != "/srv/${data}" {
		t.Fatalf("ResolveWatches() changed loaded path to %q", got)
	}
}

func TestResolveServicesWithInputsCachesLinkedApps(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/apps/runtime.yml": `
name: runtime
variables:
  binary: /usr/bin/runtime
preflight:
  binary: { type: binary, path: "${binary}" }
`,
		"services/one.yml": `
name: one
apps: [runtime]
`,
		"services/two.yml": `
name: two
apps: [runtime]
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	inputs := cfg.newResolutionInputs()
	for _, name := range []string{"one", "two"} {
		if _, errs := cfg.resolveServiceWithInputs(name, false, inputs); len(errs) > 0 {
			t.Fatalf("resolveServiceWithInputs(%q) errors = %v", name, errs)
		}
	}
	if got := len(inputs.appDocs); got != 1 {
		t.Fatalf("cached linked app resolutions = %d, want 1", got)
	}
}

func TestChangedLibraryConditionResolvesPath(t *testing.T) {
	// The documented shorthand `changed: {library: X}` resolves the library to
	// its watched file anywhere in a rule's condition tree, exactly like the
	// restart_on_change desugar.
	resolved := resolveInstance(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/libs/glibc.yml": `
name: glibc
variables:
  binary: "/lib64/libc.so.6"
`,
		"services/web.yml": `
name: web
service: web
rules:
  glibc-changed:
    type: alert
    if:
      or:
        - not:
            changed: { library: glibc }
        - changed: { path: /etc/web.conf }
    then: { action: alert, message: "glibc changed" }
`,
	}, "web")
	or, ok := nested(t, resolved.Tree, "rules", "glibc-changed", "if")["or"].([]any)
	if !ok || len(or) != 2 {
		t.Fatalf("if.or = %v", or)
	}
	changed := nested(t, or[0].(map[string]any), "not", "changed")
	if cfgval.String(changed["path"]) != "/lib64/libc.so.6" {
		t.Errorf("changed.path = %v, want /lib64/libc.so.6", changed["path"])
	}
}

func TestChangedUnknownLibraryErrors(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"services/web.yml": `
name: web
service: web
rules:
  ghost-changed:
    type: alert
    if: { changed: { library: ghost } }
    then: { action: alert, message: "x" }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	_, errs := cfg.Resolve("web")
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, `"ghost"`) || !strings.Contains(joined, "not a library") {
		t.Fatalf("expected unknown-library error, got %v", errs)
	}
}

// TestResolveWatchesExpandsWatchNamedVariables pins that a host watch key is a
// watch name, never the variables section: a watch named `variables` is
// expanded like any other and its resolved copy is independent of Global.Raw.
func TestResolveWatchesExpandsWatchNamedVariables(t *testing.T) {
	cfg := loadCatalog(t, map[string]string{
		"sermo.yml": `
engine:
  runtime: /run/sermo
paths: { watches: [ "@ROOT@/watches" ]}
defaults: { policy: { cooldown: 5m }, dry_run: true }
`,
		"watches/variables.yml": "name: variables\ncheck: { type: file, path: \"${undefined_var}\" }\n",
	})
	watches, errs := cfg.ResolveWatches()
	if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, "undefined_var") }) {
		t.Errorf("ResolveWatches() errors = %v, want the undefined variable reported", errs)
	}
	if got, _ := watches["variables"].(map[string]any)[keyDryRun].(bool); !got {
		t.Errorf("resolved watch did not inherit defaults.dry_run: %v", watches["variables"])
	}
	raw, _ := cfg.Global.Raw[sectionWatches].(map[string]any)
	if _, leaked := raw["variables"].(map[string]any)[keyDryRun]; leaked {
		t.Errorf("ResolveWatches wrote dry_run into the loaded config: %v", raw["variables"])
	}
}

// A service watch runs its own hooks and native actions (db_queries
// kill_query), so it must not act for real while its service is dry-run.
func TestServiceWatchesInheritServiceDryRun(t *testing.T) {
	tree := map[string]any{
		"dry_run": true,
		"watches": map[string]any{
			"long":     map[string]any{"check": map[string]any{"type": "db_queries", "engine": "mariadb", "min_duration": "5m"}},
			"explicit": map[string]any{"dry_run": false, "check": map[string]any{"type": "db_queries", "engine": "mariadb", "min_duration": "5m"}},
		},
	}
	if errs := expandServiceWatches(tree); len(errs) != 0 {
		t.Fatalf("errs = %v", errs)
	}
	watches := tree["watches"].(map[string]any)
	if watches["long"].(map[string]any)["dry_run"] != true {
		t.Fatalf("long = %+v, want the service's dry_run", watches["long"])
	}
	if watches["explicit"].(map[string]any)["dry_run"] != false {
		t.Fatalf("explicit = %+v, an explicit watch dry_run wins", watches["explicit"])
	}
}
