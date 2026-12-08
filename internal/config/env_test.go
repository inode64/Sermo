package config

import "testing"

func TestExpandEnvString(t *testing.T) {
	t.Setenv("SECRET_TOKEN", "s3cret")
	cases := []struct{ in, want string }{
		{"Bearer ${env:SECRET_TOKEN}", "Bearer s3cret"},
		{"${env:MISSING}", ""},                              // unset -> empty
		{"${env:MISSING:-fallback}", "fallback"},            // unset -> default
		{"${env:SECRET_TOKEN:-fallback}", "s3cret"},         // set -> value (not default)
		{"${other} ${env:SECRET_TOKEN}", "${other} s3cret"}, // leaves non-env refs alone
		{"no refs here", "no refs here"},
	}
	for _, tc := range cases {
		if got := expandEnvString(tc.in); got != tc.want {
			t.Errorf("expandEnvString(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestServiceCheckUsesEnvSecret(t *testing.T) {
	t.Setenv("API_TOKEN", "tok-123")
	issues := validateService(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  api:
    type: http
    url: "https://api/health"
    headers: { Authorization: "Bearer ${env:API_TOKEN}" }
`)
	if len(issues) != 0 {
		t.Fatalf("env ref should resolve cleanly: %v", issues)
	}
	// the resolved tree carries the secret from the environment
	cfg := loadServiceConfig(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  api: { type: http, url: "https://api/health", headers: { Authorization: "Bearer ${env:API_TOKEN}" } }
`)
	resolved, errs := cfg.Resolve("svc")
	if len(errs) != 0 {
		t.Fatalf("resolve errs: %v", errs)
	}
	got := resolved.Tree["checks"].(map[string]any)["api"].(map[string]any)["headers"].(map[string]any)["Authorization"]
	if got != "Bearer tok-123" {
		t.Fatalf("Authorization = %v, want Bearer tok-123", got)
	}
}

func TestEnvSecretMissingDoesNotError(t *testing.T) {
	// A secret that is not set at validate time must not fail validation.
	issues := validateService(t, `
name: svc
service: x
policy: { cooldown: 5m }
checks:
  api: { type: http, url: "https://api/health", headers: { Authorization: "Bearer ${env:DEFINITELY_UNSET_TOKEN}" } }
`)
	if len(issues) != 0 {
		t.Fatalf("an unset env secret must not error: %v", issues)
	}
}

func TestGlobalEnvSecret(t *testing.T) {
	t.Setenv("SMTP_DSN", "smtp://user:pw@mail.example.com:587")
	global := writeConfig(t, map[string]string{"sermo.yml": `
paths: { services: [ @ROOT@/services ] }
defaults: { policy: { cooldown: 5m } }
notifiers:
  ops:
    type: email
    dsn: "${env:SMTP_DSN}"
    from: "x@y"
    to: [a@b]
`})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatal(err)
	}
	n := cfg.Global.Raw["notifiers"].(map[string]any)["ops"].(map[string]any)
	if n["dsn"] != "smtp://user:pw@mail.example.com:587" {
		t.Fatalf("global env not expanded: %v", n["dsn"])
	}
}

// loadServiceConfig builds a Config from a single service document on the base
// global, for resolution tests.
func loadServiceConfig(t *testing.T, serviceYAML string) *Config {
	t.Helper()
	global := writeConfig(t, map[string]string{
		"sermo.yml":        baseGlobal,
		"services/svc.yml": serviceYAML,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	return cfg
}

// An environment value is data: a `${...}` inside it is not expanded again, in
// a watch document, an inline global watch or a service check alike.
func TestEnvValueIsNotExpandedAgain(t *testing.T) {
	t.Setenv("SERMO_TEST_HEADER", "Bearer ${token}")
	const header = "Bearer ${token}"
	global := writeConfig(t, map[string]string{
		"sermo.yml": `
paths:
  services: [ @ROOT@/services ]
  watches: [ @ROOT@/watches ]
variables:
  token: from-variable
defaults: { policy: { cooldown: 5m } }
watches:
  inline:
    check: { type: http, url: "https://inline/health", headers: { Authorization: "${env:SERMO_TEST_HEADER}" } }
`,
		"watches/document.yml": `
name: document
check: { type: http, url: "https://document/health", headers: { Authorization: "${env:SERMO_TEST_HEADER}" } }
`,
		"services/svc.yml": `
name: svc
service: x
checks:
  api: { type: http, url: "https://svc/health", headers: { Authorization: "${env:SERMO_TEST_HEADER}" } }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	watches, errs := cfg.ResolveWatches()
	if len(errs) != 0 {
		t.Fatalf("ResolveWatches() errors = %v", errs)
	}
	for _, name := range []string{"inline", "document"} {
		check := SectionMap(watches[name].(map[string]any), WatchKeyCheck)
		if got := SectionMap(check, "headers")["Authorization"]; got != header {
			t.Fatalf("watch %s Authorization = %v, want %q", name, got, header)
		}
	}
	resolved, errs := cfg.Resolve("svc")
	if len(errs) != 0 {
		t.Fatalf("Resolve(svc) errors = %v", errs)
	}
	api := SectionMap(SectionMap(resolved.Tree, "checks"), "api")
	if got := SectionMap(api, "headers")["Authorization"]; got != header {
		t.Fatalf("service Authorization = %v, want %q", got, header)
	}
}

// An environment value is data also when it arrives through the global
// defaults: it is not expanded a second time per service.
func TestDefaultsEnvValueIsNotExpandedAgain(t *testing.T) {
	t.Setenv("SERMO_TEST_A", "x${env:SERMO_TEST_B}y")
	t.Setenv("SERMO_TEST_B", "SECRET")
	t.Setenv("SERMO_TEST_EXE", "/opt/${name}/bin")
	global := writeConfig(t, map[string]string{
		"sermo.yml": `
paths:
  services: [ @ROOT@/services ]
defaults:
  policy: { cooldown: 5m }
  variables:
    gtoken: "${env:SERMO_TEST_A}"
  stop_policy:
    kill_only_if:
      users: [root]
      exe_any: [ "${env:SERMO_TEST_EXE}" ]
`,
		"services/svc.yml": `
name: svc
service: x
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.globalVars()["gtoken"]; got != "x${env:SERMO_TEST_B}y" {
		t.Errorf("defaults.variables.gtoken = %q, want the environment value verbatim", got)
	}
	resolved, _ := cfg.Resolve("svc")
	exes := SectionMap(SectionMap(resolved.Tree, "stop_policy"), "kill_only_if")["exe_any"]
	if list, _ := exes.([]any); len(list) != 1 || list[0] != "/opt/${name}/bin" {
		t.Errorf("stop_policy.kill_only_if.exe_any = %v, want the environment value verbatim", exes)
	}
}
