package assist

import (
	"slices"
	"strings"
	"testing"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
)

func serviceTestEnv() Env {
	return Env{
		Backend:      string(servicemgr.BackendOpenRC),
		ServiceNames: map[string]struct{}{"redis": {}}, // redis already configured -> skipped if chosen
		CatalogServices: func() ([]ServiceCandidate, error) {
			return []ServiceCandidate{
				{Name: "nginx", Title: "Nginx", Unit: "nginx", Status: string(servicemgr.StatusActive), Port: 80, UnitPresent: true, ConfigPaths: []string{"/etc/nginx/nginx.conf"}},
				{Name: "named", Title: "BIND", Unit: "named", Status: string(servicemgr.StatusActive), Port: 53, UnitPresent: true, PortListening: true},
			}, nil
		},
	}
}

// serviceEnv builds an Env whose CatalogServices returns the given candidates.
func serviceEnv(cands ...ServiceCandidate) Env {
	return Env{CatalogServices: func() ([]ServiceCandidate, error) { return cands, nil }}
}

// runServiceAssistant drives the service wizard with the newline-joined script
// steps against env and returns the result plus captured output.
func runServiceAssistant(t *testing.T, env Env, steps ...string) (Result, string) {
	t.Helper()
	return runAssistant(t, serviceAssistant{}, env, steps...)
}

func TestServiceAssistant(t *testing.T) {
	// Select nginx (1) with a port override; monitor enabled, inherit interval.
	// The wizard never asks for a name; it is the candidate's.
	res, _ := runServiceAssistant(t, serviceTestEnv(),
		"1",    // MultiChoose -> nginx
		"8080", // port override
		"y",    // add detected configuration watch
		"1",    // monitor state: enabled
		"",     // interval: inherit
		"y",    // dry-run automatic actions
	)
	svc, ok := res.Services["nginx"].(map[string]any)
	if !ok {
		t.Fatalf("expected service nginx, got %v", res.Services)
	}
	if svc[config.ServiceKeyUses] != "nginx" || svc[config.EntryKeyEnabled] != true {
		t.Fatalf("body = %v", svc)
	}
	if svc[config.EntryKeyMonitor] != config.MonitorEnabled {
		t.Fatalf("monitor = %v, want enabled", svc[config.EntryKeyMonitor])
	}
	if svc[config.EntryKeyDryRun] != true {
		t.Fatalf("dry_run = %v, want true", svc[config.EntryKeyDryRun])
	}
	vars, _ := svc[config.SectionVariables].(map[string]any)
	if vars == nil || vars[config.VariableKeyPort] != 8080 {
		t.Fatalf("expected port override 8080, got %v", svc[config.SectionVariables])
	}
	watches := svc[config.SectionWatches].(map[string]any)
	configWatch := watches[serviceConfigWatchName].(map[string]any)
	if configWatch[config.EntryKeyInterval] != serviceConfigWatchInterval {
		t.Fatalf("config watch interval = %v, want %s", configWatch[config.EntryKeyInterval], serviceConfigWatchInterval)
	}
	configCheck := configWatch[config.WatchKeyCheck].(map[string]any)
	if configCheck[checks.CheckKeyType] != checks.CheckTypeConfig || configCheck[checks.CheckKeyOnChange] != true {
		t.Fatalf("config check = %v, want config/on_change", configCheck)
	}
	paths := configCheck[checks.CheckKeyPath].([]any)
	if len(paths) != 1 || paths[0] != "/etc/nginx/nginx.conf" {
		t.Fatalf("config check paths = %v, want nginx.conf", paths)
	}
}

func TestServiceAssistantCatalogThenGenericServices(t *testing.T) {
	res, out := runServiceAssistant(t, serviceEnv(
		ServiceCandidate{Name: "nginx", Title: "Nginx", Unit: "nginx", Status: string(servicemgr.StatusActive), Port: 80},
		ServiceCandidate{Name: "redis", Title: "Redis", Unit: "redis", Status: string(servicemgr.StatusInactive)},
		ServiceCandidate{Name: "customd", Title: "customd", Unit: "customd", Status: string(servicemgr.StatusActive), Generic: true, Pidfile: "/run/customd.pid"},
	),
		"1", // choose nginx from the active catalog list; redis is inactive
		"",  // keep catalog port
		"1", // monitor nginx
		"",  // interval inherit
		"n", // dry-run automatic actions
		"y", // review active units without catalog profiles
		"1", // choose customd
		"",  // accept detected pidfile
		"1", // monitor customd
		"",  // interval inherit
		"n", // dry-run automatic actions
	)
	if strings.Contains(out, "Redis") {
		t.Fatalf("inactive catalog service was offered:\n%s", out)
	}
	nginx := res.Services["nginx"].(map[string]any)
	if nginx[config.ServiceKeyUses] != "nginx" {
		t.Fatalf("nginx uses = %v, want nginx", nginx[config.ServiceKeyUses])
	}
	if _, ok := nginx[process.ServiceKeyPidfile]; ok {
		t.Fatalf("catalog service must inherit pidfile from catalog: %v", nginx)
	}
	if _, ok := nginx[process.SectionProcesses]; ok {
		t.Fatalf("catalog service must inherit processes from catalog: %v", nginx)
	}
	custom := res.Services["customd"].(map[string]any)
	if _, ok := custom[config.ServiceKeyUses]; ok {
		t.Fatalf("generic service must not use catalog profile: %v", custom)
	}
	if custom[config.ServiceKeyService] != "customd" {
		t.Fatalf("generic service = %v, want customd", custom[config.ServiceKeyService])
	}
	watches := custom[config.SectionWatches].(map[string]any)
	serviceCheck := watches[serviceStatusWatchName].(map[string]any)[config.WatchKeyCheck].(map[string]any)
	if serviceCheck[checks.CheckKeyType] != checks.CheckTypeService || serviceCheck[checks.CheckKeyExpect] != string(servicemgr.StatusActive) {
		t.Fatalf("generic service check = %v, want service/active", serviceCheck)
	}
	if custom[process.ServiceKeyPidfile] != "/run/customd.pid" {
		t.Fatalf("generic pidfile = %v, want /run/customd.pid", custom[process.ServiceKeyPidfile])
	}
}

// mysql and mariadb both name mysql.service: offering both would monitor the
// unit twice, and the one already configured is the one to skip.
func TestSplitServiceCandidatesOffersOneProfilePerUnit(t *testing.T) {
	active := string(servicemgr.StatusActive)
	cands := []ServiceCandidate{
		{Name: "customd", Unit: "mysql.service", Status: active, Generic: true},
		{Name: "mariadb", Unit: "mysql.service", Status: active},
		{Name: "mysql", Unit: "mysql.service", Status: active},
		{Name: "sshd", Unit: "sshd.service", Status: active},
	}
	for _, tc := range []struct {
		configured string
		want       []string
	}{
		{want: []string{"mariadb", "sshd"}},
		{configured: "mysql", want: []string{"mysql", "sshd"}},
	} {
		catalog, generic := splitServiceCandidates(cands, map[string]struct{}{tc.configured: {}})
		var names []string
		for _, c := range catalog {
			names = append(names, c.Name)
		}
		if !slices.Equal(names, tc.want) || len(generic) != 1 {
			t.Errorf("configured %q: catalog = %v, want %v; generic = %v", tc.configured, names, tc.want, generic)
		}
	}
}

func TestServiceAssistantSkipsMissingStatus(t *testing.T) {
	res, out := runServiceAssistant(t, serviceEnv(
		ServiceCandidate{Name: "nginx", Title: "Nginx", Unit: "nginx", Status: string(servicemgr.StatusActive)},
		ServiceCandidate{Name: "redis", Title: "Redis", Unit: "redis"},
	), config.SelectionKeywordAll, "1", "", "n")
	if strings.Contains(out, "Redis") {
		t.Fatalf("missing-status service was offered:\n%s", out)
	}
	if _, ok := res.Services["redis"]; ok {
		t.Fatalf("missing-status service was configured: %v", res.Services["redis"])
	}
}

func TestServiceAssistantCatalogDetectedPidfileIsInherited(t *testing.T) {
	// Catalog service profiles own PID detection. A detected pidfile must not be
	// written into the generated service override.
	// select; monitor enabled; interval inherit; no dry-run
	res, _ := runServiceAssistant(t, serviceEnv(
		ServiceCandidate{Name: "nginx", Title: "Nginx", Unit: "nginx", Status: string(servicemgr.StatusActive), Pidfile: "/run/nginx.pid"},
	), "1", "1", "", "n")
	svc := res.Services["nginx"].(map[string]any)
	if _, ok := svc[process.ServiceKeyPidfile]; ok {
		t.Fatalf("catalog service must not write pidfile override: %v", svc)
	}
	if _, ok := svc[process.SectionProcesses]; ok {
		t.Fatalf("catalog service must not write processes override: %v", svc)
	}
}

func TestServiceAssistantCatalogDetectedVariablesAreWritten(t *testing.T) {
	res, _ := runServiceAssistant(t, serviceEnv(ServiceCandidate{
		Name:      "ceph-mon",
		Title:     "Ceph Monitor",
		Unit:      "ceph-mon@node1.service",
		Status:    string(servicemgr.StatusActive),
		Port:      3300,
		Variables: map[string]any{"host": "192.0.2.102", "port": 3300},
	}), "1", "", "1", "", "n")
	svc := res.Services["ceph-mon"].(map[string]any)
	vars := svc[config.SectionVariables].(map[string]any)
	if vars[config.VariableKeyHost] != "192.0.2.102" || vars[config.VariableKeyPort] != 3300 {
		t.Fatalf("variables = %v, want detected ceph endpoint", vars)
	}
}

func TestServiceAssistantGenericDetectedPidfile(t *testing.T) {
	// Generic services have no catalog service profile, so accepting the detected
	// pidfile writes it into the generated service entry.
	// review generic; select; pidfile=default; monitor enabled; interval inherit; no dry-run
	res, _ := runServiceAssistant(t, serviceEnv(
		ServiceCandidate{Name: "customd", Title: "customd", Unit: "customd", Status: string(servicemgr.StatusActive), Generic: true, Pidfile: "/run/customd.pid"},
	), "y", "1", "", "1", "", "n")
	svc := res.Services["customd"].(map[string]any)
	if svc[process.ServiceKeyPidfile] != "/run/customd.pid" {
		t.Fatalf("pidfile = %v, want /run/customd.pid", svc[process.ServiceKeyPidfile])
	}
}

func TestServiceAssistantSkipsGenericServicesWithNone(t *testing.T) {
	res, _ := runServiceAssistant(t, serviceEnv(
		ServiceCandidate{Name: "customd", Title: "customd", Unit: "customd", Status: string(servicemgr.StatusActive), Generic: true, Pidfile: "/run/customd.pid"},
	), "y", config.SelectionKeywordNone)
	if len(res.Services) != 0 {
		t.Fatalf("services = %v, want none", res.Services)
	}
}

// A port outside the TCP range would make the written service fail validation.
func TestServiceAssistantRepromptsForAnInvalidPort(t *testing.T) {
	res, out := runServiceAssistant(t, serviceTestEnv(), "2", "70000", "0", "5353", "1", "", "n")
	body, _ := res.Services["named"].(map[string]any)
	vars, _ := body[config.SectionVariables].(map[string]any)
	if vars[config.VariableKeyPort] != 5353 {
		t.Fatalf("port = %v, want 5353", vars[config.VariableKeyPort])
	}
	if got := strings.Count(out, "use a port in"); got != 2 {
		t.Fatalf("re-prompted %d times, want 2:\n%s", got, out)
	}
}

func TestServiceAssistantRejectsAPidfileTheConfigurationRefuses(t *testing.T) {
	for _, answer := range []string{"/run//customd.pid", "/run/customd.pid/", "/run/../customd.pid", "run/customd.pid", "y"} {
		// review generic; select; invalid pidfile; accept default; monitor enabled; inherit interval; no dry-run
		res, out := runServiceAssistant(t, serviceEnv(
			ServiceCandidate{Name: "customd", Title: "customd", Unit: "customd", Status: string(servicemgr.StatusActive), Generic: true, Pidfile: "/run/customd.pid"},
		), "y", "1", answer, "", "1", "", "n")
		if !strings.Contains(out, "pidfile must be an absolute path without") {
			t.Fatalf("%q: expected validation message, got:\n%s", answer, out)
		}
		svc := res.Services["customd"].(map[string]any)
		if svc[process.ServiceKeyPidfile] != "/run/customd.pid" {
			t.Fatalf("%q: pidfile = %v, want /run/customd.pid", answer, svc[process.ServiceKeyPidfile])
		}
	}
}

// A blank line accepts the detected pidfile, so the prompt names the word that
// declines it.
func TestServiceAssistantDeclinesADetectedPidfile(t *testing.T) {
	// review generic; select; no pidfile; match-by-exe yes; monitor enabled; inherit interval; no dry-run
	res, out := runServiceAssistant(t, serviceEnv(
		ServiceCandidate{Name: "customd", Title: "customd", Unit: "customd", Status: string(servicemgr.StatusActive), Generic: true, Pidfile: "/run/customd.pid", Exe: "/usr/sbin/customd"},
	), "y", "1", "none", "y", "1", "", "n")
	if !strings.Contains(out, "Pidfile path for customd (none to skip)") {
		t.Fatalf("prompt does not say how to skip a detected pidfile:\n%s", out)
	}
	svc := res.Services["customd"].(map[string]any)
	if _, present := svc[process.ServiceKeyPidfile]; present || svc[process.SectionProcesses] == nil {
		t.Fatalf("service = %v, want the executable instead of the declined pidfile", svc)
	}
}

// sermod refuses a configuration with a service named like these systemd units.
func TestServiceAssistantSkipsAUnitThatCannotNameAService(t *testing.T) {
	for _, unit := range []string{`systemd-fsck@dev-disk-by\x2dlabel-EFI`, "dbus-:1.3-org.freedesktop.problems@0"} {
		// review generic; select; and the answers a unit with a valid name takes
		res, out := runServiceAssistant(t, serviceEnv(
			ServiceCandidate{Name: unit, Title: unit, Unit: unit, Status: string(servicemgr.StatusActive), Generic: true},
		), "y", "1", "", "1", "", "n")
		if len(res.Services) != 0 {
			t.Errorf("%s: wrote %v", unit, res.Services)
		}
		if !strings.Contains(out, "cannot be monitored under its own name: document name") {
			t.Errorf("%s: the reason is missing from:\n%s", unit, out)
		}
	}
}

func TestServiceAssistantCommandMatchFallback(t *testing.T) {
	// No pidfile, but an exe was detected: accepting the fallback writes a
	// process selector.
	// review generic; select; pidfile skip; match-by-exe yes; monitor enabled; interval inherit; no dry-run
	res, _ := runServiceAssistant(t, serviceEnv(
		ServiceCandidate{Name: "sshd", Title: "OpenSSH", Unit: "sshd", Status: string(servicemgr.StatusActive), Generic: true, Exe: "/usr/sbin/sshd"},
	), "y", "1", "", "y", "1", "", "n")
	procs := res.Services["sshd"].(map[string]any)[process.SectionProcesses].(map[string]any)
	main := procs[process.RoleMain].(map[string]any)
	if _, present := main[config.EntryKeyType]; present || main[process.SelectorKeyExe] != "/usr/sbin/sshd" {
		t.Fatalf("processes.main = %v, want /usr/sbin/sshd without type", main)
	}
}

func TestServiceAssistantCommandPatternFallback(t *testing.T) {
	// A shared runtime/script service should use the detected cmdline pattern and
	// owner instead of assuming the configured command is the resolved exe.
	// review generic; select; pidfile skip; match-by-cmd yes; monitor enabled; interval inherit; no dry-run
	res, _ := runServiceAssistant(t, serviceEnv(
		ServiceCandidate{Name: "homeassistant", Title: "Home Assistant", Unit: "homeassistant", Status: string(servicemgr.StatusActive), Generic: true, Cmd: `(^|[[:space:]])/usr/bin/hass($|[[:space:]])`, User: "homeassistant"},
	), "y", "1", "", "y", "1", "", "n")
	procs := res.Services["homeassistant"].(map[string]any)[process.SectionProcesses].(map[string]any)
	main := procs[process.RoleMain].(map[string]any)
	if _, present := main[config.EntryKeyType]; present || main[process.SelectorKeyCmd] != `(^|[[:space:]])/usr/bin/hass($|[[:space:]])` || main[process.SelectorKeyUser] != "homeassistant" {
		t.Fatalf("processes.main = %v, want cmd+user without type", main)
	}
}

func TestServiceAssistantBatchMonitoring(t *testing.T) {
	// Selecting two services and answering "apply to all" asks monitor+interval
	// once and applies them to every selected service.
	// select 1,2; batch=yes; monitor disabled; interval 30s; dry-run=no.
	res, _ := runServiceAssistant(t, serviceEnv(
		ServiceCandidate{Name: "nginx", Unit: "nginx", Status: string(servicemgr.StatusActive)},
		ServiceCandidate{Name: "sshd", Unit: "sshd", Status: string(servicemgr.StatusActive)},
	), "1,2", "y", "2", "30s", "n")
	for _, name := range []string{"nginx", "sshd"} {
		svc := res.Services[name].(map[string]any)
		if svc[config.EntryKeyMonitor] != config.MonitorDisabled || svc[config.EntryKeyInterval] != "30s" {
			t.Fatalf("%s monitor/interval = %v / %v, want disabled / 30s", name, svc[config.EntryKeyMonitor], svc[config.EntryKeyInterval])
		}
	}
}

func TestServiceAssistantBatchSkipsPortPromptsByDefault(t *testing.T) {
	// select all; do not review port overrides; batch=yes; monitor enabled;
	// inherit interval; dry-run=yes. The script deliberately has no blank lines
	// for individual port prompts.
	res, _ := runServiceAssistant(t, serviceEnv(
		ServiceCandidate{Name: "apache", Unit: "apache2", Status: string(servicemgr.StatusActive), Port: 80},
		ServiceCandidate{Name: "redis", Unit: "redis", Status: string(servicemgr.StatusActive), Port: 6379},
	), config.SelectionKeywordAll, "n", "y", "1", "", "y")
	for _, name := range []string{"apache", "redis"} {
		svc := res.Services[name].(map[string]any)
		if _, hasVars := svc[config.SectionVariables]; hasVars {
			t.Fatalf("%s should not have port override variables when review is skipped: %v", name, svc)
		}
		if svc[config.EntryKeyDryRun] != true {
			t.Fatalf("%s dry_run = %v, want true", name, svc[config.EntryKeyDryRun])
		}
	}
}

// The unit is what must not be watched twice, whatever name its service has.
func TestServiceAssistantSkipsAUnitWatchedUnderAnotherName(t *testing.T) {
	env := serviceEnv(ServiceCandidate{Name: "nginx", Title: "Nginx", Unit: "nginx.service", Status: string(servicemgr.StatusActive)})
	env.ServiceUnits = map[string]struct{}{"nginx.service": {}}
	res, out := runServiceAssistant(t, env, "1", "1", "", "n")
	if len(res.Services) != 0 || !strings.Contains(out, `"nginx" is already configured; skipping`) {
		t.Fatalf("services = %v, want nginx skipped:\n%s", res.Services, out)
	}
}

func TestServiceLabel(t *testing.T) {
	got := serviceLabel(ServiceCandidate{Title: "Nginx", Unit: "nginx", Port: 80, PortListening: true, Variables: map[string]any{"host": "192.0.2.22"}, UnitPresent: true, ConfigPaths: []string{"/etc/nginx/nginx.conf"}})
	for _, want := range []string{"Nginx", "unit: nginx", "port 80 (listening)", "host: 192.0.2.22", "config: /etc/nginx/nginx.conf"} {
		if !strings.Contains(got, want) {
			t.Fatalf("label %q missing %q", got, want)
		}
	}
}
