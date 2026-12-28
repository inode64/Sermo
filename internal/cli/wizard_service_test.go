package cli

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sermo/internal/assist"
	"sermo/internal/cfgval"
	"sermo/internal/config"
	"sermo/internal/dockerctl"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/servicemgr"
)

func TestParseProcSocketTableTCPListen(t *testing.T) {
	const table = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 12345 1 0000000000000000 100 0 0 10 0
   1: 0100007F:1FBB 00000000:0000 01 00000000:00000000 00:00000000 00000000     0        0 12346 1 0000000000000000 100 0 0 10 0
`
	sample, err := parseProcSocketTable(strings.NewReader(table), 80, procSocketTable{states: map[string]bool{"0A": true}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !sample.listening {
		t.Fatal("TCP LISTEN port 80 should be detected")
	}
	sample, err = parseProcSocketTable(strings.NewReader(table), 8123, procSocketTable{states: map[string]bool{"0A": true}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if sample.listening {
		t.Fatal("established TCP socket must not count as listening")
	}
}

func TestParseProcSocketTableUDP(t *testing.T) {
	const table = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
 1576: 00000000:0043 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 37159 2 0000000000000000 0
`
	sample, err := parseProcSocketTable(strings.NewReader(table), 67, procSocketTable{states: map[string]bool{"07": true}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !sample.listening {
		t.Fatal("UDP port 67 should be detected")
	}
}

// assertParseHosts parses table with parseProcSocketTable (port 9104, state
// 0A) and asserts the extracted hosts equal want.
func assertParseHosts(t *testing.T, table string, ipv6 bool, want ...string) {
	t.Helper()
	sample, err := parseProcSocketTable(strings.NewReader(table), 9104, procSocketTable{states: map[string]bool{"0A": true}, ipv6: ipv6}, true)
	if err != nil {
		t.Fatal(err)
	}
	assertStringsEqual(t, sample.hosts, want)
}

func TestParseProcSocketTableHostsIPv4(t *testing.T) {
	const table = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 160200C0:2390 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 12345 1 0000000000000000 100 0 0 10 0
	1: 160200C0:2390 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 12346 1 0000000000000000 100 0 0 10 0
	2: 176433C6:2390 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 12347 1 0000000000000000 100 0 0 10 0
	3: 0100007F:2390 00000000:0000 01 00000000:00000000 00:00000000 00000000     0        0 12348 1 0000000000000000 100 0 0 10 0
`
	assertParseHosts(t, table, false, "192.0.2.22", "198.51.100.23")
}

func TestParseProcSocketTableHostsIPv6(t *testing.T) {
	const table = `  sl  local_address                         rem_address                         st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000001000000:2390 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 12345 1 0000000000000000 100 0 0 10 0
`
	assertParseHosts(t, table, true, "::1")
}

func TestSpecificListenerHostRequiresOneNonLoopbackAddress(t *testing.T) {
	tests := []struct {
		name  string
		hosts []string
		want  string
		ok    bool
	}{
		{name: "specific", hosts: []string{"192.0.2.22"}, want: "192.0.2.22", ok: true},
		{name: "repeated specific", hosts: []string{"192.0.2.22", "192.0.2.22"}, want: "192.0.2.22", ok: true},
		{name: "loopback", hosts: []string{"127.0.0.1", "::1"}},
		{name: "wildcard", hosts: []string{"0.0.0.0", "::"}},
		{name: "ambiguous", hosts: []string{"192.0.2.22", "198.51.100.22"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := specificListenerHost(tc.hosts)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("specificListenerHost() = %q, %v; want %q, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestMergeCandidateVariablesPreservesDetectedValues(t *testing.T) {
	c := assist.ServiceCandidate{Variables: map[string]any{config.VariableKeyPort: 3300}}
	mergeCandidateVariables(&c, map[string]any{config.VariableKeyHost: "192.0.2.22"})
	if c.Variables[config.VariableKeyPort] != 3300 || c.Variables[config.VariableKeyHost] != "192.0.2.22" {
		t.Fatalf("variables = %#v, want existing port and detected host", c.Variables)
	}
}

func TestDaemonHasVariable(t *testing.T) {
	tree := map[string]any{config.SectionVariables: map[string]any{config.VariableKeyHost: "127.0.0.1"}}
	if !serviceHasVariable(tree, config.VariableKeyHost) {
		t.Fatal("serviceHasVariable(host) = false, want true")
	}
	if serviceHasVariable(tree, config.VariableKeyPort) {
		t.Fatal("serviceHasVariable(port) = true, want false")
	}
}

func TestResolveWizardServiceUnitPrefersActiveCandidate(t *testing.T) {
	resolver := servicemgr.UnitResolver{Probe: wizardProbe{paths: map[string]bool{
		"/etc/init.d/php-fpm": true,
		"/etc/init.d/php8.2":  true,
	}}}
	unit, status, err := resolveWizardServiceUnit(
		context.Background(),
		resolver,
		wizardManager{statuses: map[string]servicemgr.Status{"php-fpm": servicemgr.StatusInactive, "php8.2": servicemgr.StatusActive}},
		servicemgr.BackendOpenRC,
		[]string{"php-fpm", "php8.2"},
	)
	if err != nil {
		t.Fatalf("resolveWizardServiceUnit: %v", err)
	}
	if unit != "php8.2" || status != servicemgr.StatusActive {
		t.Fatalf("unit/status = %s/%s, want php8.2/active", unit, status)
	}
}

// A hung init backend must not stall the wizard: every unit status query runs
// under the resolver's timeout, or the probe default when it has none.
func TestServiceUnitStatusIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{name: "resolver timeout", timeout: 7 * time.Second, want: 7 * time.Second},
		{name: "probe default", want: defaultProbeCommandTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deadlines []time.Duration
			manager := wizardManager{statuses: map[string]servicemgr.Status{"nginx": servicemgr.StatusActive}, deadlines: &deadlines}
			if got := serviceUnitStatus(context.Background(), manager, "nginx", tc.timeout); got != servicemgr.StatusActive {
				t.Fatalf("status = %s, want active", got)
			}
			if len(deadlines) != 1 || deadlines[0] > tc.want || deadlines[0] < tc.want-time.Second {
				t.Fatalf("deadlines = %v, want about %v", deadlines, tc.want)
			}
		})
	}
}

func TestParseSystemdActiveUnits(t *testing.T) {
	const stdout = `nginx.service loaded active running A high performance web server
sshd.service loaded active running OpenSSH server daemon
dbus.socket loaded active running D-Bus System Message Bus Socket
`
	got := servicemgr.ParseSystemdActiveUnits(stdout)
	want := []string{"nginx.service", "sshd.service"}
	assertStringsEqual(t, got, want)
}

func TestParseOpenRCActiveUnits(t *testing.T) {
	const stdout = `Runlevel: sysinit
 dmesg                                                             [  started  ]
 sysfs                                                             [  started  ]
Runlevel: boot
 localmount                                                        [  started  ]
Runlevel: default
 bluetooth                                                         [  started  ]
 mqtt-exporter                                                     [  crashed  ]
Dynamic Runlevel: needed/wanted
 rpcbind                                                           [  started  ]
Dynamic Runlevel: manual
 zigbee2mqtt                                                       [  started  ]
`
	got := servicemgr.ParseOpenRCActiveUnits(stdout)
	want := []string{"bluetooth", "rpcbind", "zigbee2mqtt"}
	assertStringsEqual(t, got, want)
}

// A service started in two matched runlevels, interleaved with other services,
// produces non-adjacent duplicates that slices.Compact would not collapse.
func TestParseOpenRCActiveUnitsDedupsAcrossRunlevels(t *testing.T) {
	const stdout = `Runlevel: default
 sshd                                                              [  started  ]
 cron                                                              [  started  ]
Dynamic Runlevel: manual
 sshd                                                              [  started  ]
`
	got := servicemgr.ParseOpenRCActiveUnits(stdout)
	want := []string{"sshd", "cron"}
	assertStringsEqual(t, got, want)
}

// Several profiles can name one unit. Detection lists each of them: the cleanup
// reads a profile it does not list as no longer installed.
func TestListInstalledCatalogServicesKeepsProfilesSharingAUnit(t *testing.T) {
	const profile = "category: service\nservice:\n  systemd: [ mysql ]\n"
	catalog := t.TempDir()
	mustWrite(t, filepath.Join(catalog, "services", "mariadb.yml"), "name: mariadb\n"+profile)
	mustWrite(t, filepath.Join(catalog, "services", "mysql.yml"), "name: mysql\n"+profile)
	cfg, err := loadTestConfig(t, writeServiceConfig(t, servicesDirGlobal, nil), config.WithCatalogDirs(catalog))
	if err != nil {
		t.Fatal(err)
	}
	runner := &execxtest.Runner{
		ByLine:  map[string]execx.Result{"systemctl cat -- mysql.service": {}},
		Default: execx.Result{ExitCode: 1},
	}
	cands, err := listInstalledCatalogServices(t.Context(), cfg, servicemgr.BackendSystemd, runner, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(cands))
	for i, c := range cands {
		names[i] = c.Name
	}
	assertStringsEqual(t, names, []string{"mariadb", "mysql"})
}

// A failed detection is not a host without services.
func TestWizardServiceReportsFailedDetection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		detector fakeBackendDetector
		want     string
	}{
		{"init system", fakeBackendDetector{err: errors.New("no init system detected")}, "no init system detected"},
		{"active units", fakeBackendDetector{detection: servicemgr.BackendSystemd}, "list active systemd units: systemctl exited with code 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			app := hermeticApp(t, App{
				Stdin:    strings.NewReader("\n"),
				Stderr:   &stderr,
				Detector: tc.detector,
				Runner:   execxtest.Fixed(execx.Result{ExitCode: 1}, errors.New("systemctl exited with code 1")),
			})
			code := app.Run(t.Context(), []string{"--config", writeServiceConfig(t, servicesDirGlobal, nil), "wizard", "service"})
			if code != exitRuntimeError || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("exit = %d, stderr = %q; want %q", code, stderr.String(), tc.want)
			}
		})
	}
}

// parseCephMonAddrs picks one endpoint out of a mon_addrs list: v2 wins over v1
// when both are advertised, and a bracketed IPv6 literal must come back
// unbracketed.
func TestParseCephMonAddrs(t *testing.T) {
	tests := []struct {
		name     string
		addrs    string
		wantHost string
		wantPort int
	}{
		{
			name:     "prefers v2",
			addrs:    "[v2:192.0.2.102:3300/0,v1:192.0.2.102:6789/0]",
			wantHost: "192.0.2.102",
			wantPort: 3300,
		},
		{
			name:     "falls back to v1",
			addrs:    "[v1:192.0.2.102:6789/0]",
			wantHost: "192.0.2.102",
			wantPort: 6789,
		},
		{
			name:     "IPv6",
			addrs:    "[v2:[fd00::102]:3300/0,v1:[fd00::102]:6789/0]",
			wantHost: "fd00::102",
			wantPort: 3300,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, port := parseCephMonAddrs(tt.addrs)
			if host != tt.wantHost || port != tt.wantPort {
				t.Fatalf("endpoint = %s:%d, want %s:%d", host, port, tt.wantHost, tt.wantPort)
			}
		})
	}
}

func TestCephMonIDFromSystemdUnit(t *testing.T) {
	if got := cephMonID("ceph-mon@node1.service"); got != "node1" {
		t.Fatalf("cephMonID = %q, want node1", got)
	}
}

func TestEnsureConfigPathListRecognizesAbsolutePathForRelativeTarget(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	root := map[string]any{
		"paths": map[string]any{
			"services": []any{filepath.Join(tmp, servicesIncludeDir)},
		},
	}

	if ensureConfigPathList(root, ".", "services", servicesIncludeDir, servicesIncludeDir) {
		t.Fatal("ensureConfigPathList changed config despite existing absolute path")
	}
	paths := root["paths"].(map[string]any)
	got, err := cfgval.StrictStringList(paths["services"])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(tmp, servicesIncludeDir)}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("paths.services = %v, want %v", got, want)
	}
}

func TestDetectedServiceTargetKeysIncludeControlledServices(t *testing.T) {
	env := assist.Env{
		CatalogServices: func() ([]assist.ServiceCandidate, error) {
			return []assist.ServiceCandidate{{Name: "nginx"}}, nil
		},
		DockerContainers: func() ([]assist.DockerCandidate, error) {
			return []assist.DockerCandidate{{Name: "docker-web", Container: "web"}}, nil
		},
		VMs: func() ([]assist.VMCandidate, error) {
			return []assist.VMCandidate{{Name: "vm-web01", Domain: "web01"}}, nil
		},
	}
	keys := detectedTargetKeys(env, "service")
	for _, want := range []string{"service:nginx", "docker:web", "vm:web01"} {
		if !keys[want] {
			t.Fatalf("detected service keys = %v, missing %s", keys, want)
		}
	}
}

// wizardCatalogConfig loads a config whose catalog holds the services the
// cleanup tests name.
func wizardCatalogConfig(t *testing.T) *config.Config {
	t.Helper()
	catalog := t.TempDir()
	for name, aliases := range map[string]string{"apache": "[ apache2 ]", "mysql": "[]", "nginx": "[]", "redis": "[]"} {
		mustWrite(t, filepath.Join(catalog, "services", name+".yml"), "name: "+name+"\naliases: "+aliases+"\ncategory: web\nservice: "+name+"\n")
	}
	cfg, err := loadTestConfig(t, writeServiceConfig(t, servicesDirGlobal, nil), config.WithCatalogDirs(catalog))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The assistants name a target themselves, so they must know the targets that
// another name already covers.
func TestConfiguredServiceTargets(t *testing.T) {
	catalog := t.TempDir()
	mustWrite(t, filepath.Join(catalog, "services", "apache.yml"), "name: apache\ncategory: web\nservice:\n  systemd: [ apache2, httpd ]\n")
	cfg, err := loadTestConfig(t, writeServiceConfig(t, servicesDirGlobal, map[string]string{
		"services/www.yml":    "name: www\nuses: apache\n",
		"services/shop.yml":   "name: shop\ncontrol: { type: docker, container: web }\n",
		"services/guest.yml":  "name: guest\ncontrol: { type: libvirt, domain: web01 }\n",
		"services/remote.yml": "name: remote\ncontrol: { type: docker, host: 192.0.2.4, container: db }\n",
	}), config.WithCatalogDirs(catalog))
	if err != nil {
		t.Fatal(err)
	}
	names, units := configuredServiceTargets(cfg, servicemgr.BackendSystemd)
	assertStringsEqual(t, slices.Sorted(maps.Keys(names)), []string{"docker-web", "guest", "remote", "shop", "vm-web01", "www"})
	assertStringsEqual(t, slices.Sorted(maps.Keys(units)), []string{"apache2", "apache2.service", "httpd", "httpd.service"})
}

func TestServiceFileTargetControlledServices(t *testing.T) {
	tmp := t.TempDir()
	cfg := wizardCatalogConfig(t)
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "docker",
			body: "name: docker-web\ncontrol: {type: docker, container: web}\n",
			want: "docker:web",
		},
		{
			name: "vm",
			body: "name: vm-web01\ncontrol: {type: libvirt, domain: web01}\n",
			want: "vm:web01",
		},
		{
			name: "catalog",
			body: "name: nginx-main\nuses: nginx\n",
			want: "service:nginx",
		},
		{
			name: "catalog by alias",
			body: "name: web\nuses: apache2\n",
			want: "service:apache",
		},
		{
			name: "unknown catalog name",
			body: "name: web\nuses: retired\n",
		},
		{
			// Generic units are detected only while active; a stopped or
			// failed one must never look orphaned.
			name: "generic unit",
			body: "name: web\nenabled: true\nservice: web.service\n",
		},
		{
			name: "hand-written",
			body: "name: web\nservice: nginx\n",
		},
		{
			// Detection looks for the unit the catalog names.
			name: "catalog with its own unit",
			body: "name: replica\nuses: mysql\nservice: mysql@replica\n",
		},
		{
			name: "remote docker",
			body: "name: docker-web\ncontrol: {type: docker, host: 192.0.2.4, container: web}\n",
		},
		{
			name: "rootless docker",
			body: "name: docker-web\ncontrol: {type: docker, socket: /run/user/1000/docker.sock, container: web}\n",
		},
		{
			name: "docker by full id",
			body: "name: docker-web\ncontrol: {type: docker, container: " + strings.Repeat("ab", dockerContainerIDLength/2) + "}\n",
		},
		{
			name: "vm behind the modular socket",
			body: "name: vm-web01\ncontrol: {type: libvirt, domain: web01, socket: /run/libvirt/virtqemud-sock}\n",
			want: "vm:web01",
		},
		{
			name: "remote vm",
			body: "name: vm-web01\ncontrol: {type: libvirt, domain: web01, host: 192.0.2.4}\n",
		},
		{
			name: "session vm",
			body: "name: vm-web01\ncontrol: {type: libvirt, domain: web01, uri: 'qemu:///session'}\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(tmp, tc.name+".yml")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := serviceFileTarget(cfg, path); got != tc.want {
				t.Fatalf("serviceFileTarget() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The service cleanup offers only catalog files whose catalog service is no
// longer installed; stopped generic units and hand-written services stay, and
// the prompts suggest "no".
func TestPlanStaleServiceDeletesSparesGenericAndHandWritten(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"gone.yml":    "name: redis-main\nuses: redis\n",
		"present.yml": "name: nginx-main\nuses: nginx\n",
		"alias.yml":   "name: web3\nuses: apache2\n",
		"stopped.yml": "name: web\nenabled: true\nservice: web.service\n",
		"manual.yml":  "name: web2\nservice: nginx\n",
		"named.yml":   "name: app\ncontrol: { type: docker, container: \"${name}\" }\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	detected := map[string]bool{
		serviceDetectedFamilyKey(wizardNounService):   true,
		serviceTargetKey(wizardNounService, "nginx"):  true,
		serviceTargetKey(wizardNounService, "apache"): true,
		serviceDetectedFamilyKey(serviceFamilyDocker): true,
		serviceTargetKey(serviceFamilyDocker, "app"):  true,
	}
	var out strings.Builder
	p := assist.NewPrompt(strings.NewReader("y\ny\n"), &out)
	deletes, err := planStaleDeletes(p, dir, wizardNounService, "services", detected, serviceStaleFile(wizardCatalogConfig(t)))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(dir, "gone.yml")}; !slices.Equal(deletes, want) {
		t.Fatalf("deletes = %v, want %v", deletes, want)
	}
	if !strings.Contains(out.String(), "Found 1 managed service file(s)") || strings.Contains(out.String(), "[Y/n]") {
		t.Fatalf("prompts = %q, want one stale file and y/N hints", out.String())
	}
}

// assertWriteFilesRejectsExisting seeds subdir with an existing file, then asserts
// write refuses the collision ("already exists") without mutating the global
// config or leaving a .bak behind.
func assertWriteFilesRejectsExisting(t *testing.T, subdir, existingName, existingBody string, write func(string, map[string]map[string]any) (string, int, error), docs map[string]map[string]any) {
	t.Helper()
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	original := []byte("engine:\n  interval: 30s\n")
	if err := os.WriteFile(cfgPath, original, 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, subdir)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, existingName), []byte(existingBody), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, _, err := write(cfgPath, docs); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("write error = %v, want existing-file error", err)
	}
	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, original) {
		t.Fatalf("global config changed after rejected write:\n%s", after)
	}
	if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("backup should not be written when file preflight fails, stat err=%v", err)
	}
}

func TestWriteServiceFilesRejectsExistingFileBeforeUpdatingConfig(t *testing.T) {
	assertWriteFilesRejectsExisting(t, servicesIncludeDir, "docker-web.yml", "name: old\n", writeServiceFiles, map[string]map[string]any{
		"docker-web": {
			config.EntryKeyName: "docker-web",
			config.SectionControl: map[string]any{
				dockerctl.ControlKeyType:      dockerctl.ControlType,
				dockerctl.ControlKeyContainer: "web",
			},
		},
	})
}

func TestDockerWizardContainerNameSkipsLinkAliases(t *testing.T) {
	got := dockerWizardContainerName(dockerctl.ContainerSummary{Names: []string{"/client/db", "/db"}})
	if got != "db" {
		t.Fatalf("dockerWizardContainerName() = %q, want the container's own name db", got)
	}
}

func TestWizardManagedServiceName(t *testing.T) {
	if got := wizardManagedServiceName("docker", "/stack/web.1"); got != "docker-stack-web.1" {
		t.Fatalf("wizardManagedServiceName() = %q, want docker-stack-web.1", got)
	}
}

// assertStringsEqual fails the test unless got and want hold the same strings in
// the same order.
func assertStringsEqual(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

type wizardProbe struct {
	paths map[string]bool
}

func (p wizardProbe) CommandExists(string) bool { return false }
func (p wizardProbe) PathExists(path string) bool {
	return p.paths[path]
}
func (p wizardProbe) ReadFile(string) ([]byte, error) { return nil, wizardNotFoundError{} }

type wizardNotFoundError struct{}

func (wizardNotFoundError) Error() string { return "not found" }

type wizardManager struct {
	statuses map[string]servicemgr.Status
	// deadlines records, per Status call, the deadline its context carried.
	deadlines *[]time.Duration
}

func (m wizardManager) Status(ctx context.Context, service string) (servicemgr.ServiceStatus, error) {
	if m.deadlines != nil {
		deadline, ok := ctx.Deadline()
		if !ok {
			return servicemgr.ServiceStatus{}, errors.New("status query without a deadline")
		}
		*m.deadlines = append(*m.deadlines, time.Until(deadline))
	}
	status := m.statuses[service]
	if status == "" {
		status = servicemgr.StatusUnknown
	}
	return servicemgr.ServiceStatus{Service: service, Backend: servicemgr.BackendOpenRC, Unit: service, Status: status}, nil
}
func (m wizardManager) Start(context.Context, string) error                  { return nil }
func (m wizardManager) Stop(context.Context, string) error                   { return nil }
func (m wizardManager) Restart(context.Context, string) error                { return nil }
func (m wizardManager) Reload(context.Context, string) error                 { return nil }
func (m wizardManager) SupportsReload(context.Context, string) (bool, error) { return false, nil }
func (m wizardManager) ResetState(context.Context, string) error             { return nil }

func TestPortListenersSharedSample(t *testing.T) {
	dir := t.TempDir()
	var tables []procSocketTable
	for i, row := range []string{"0: 160200C0:2390 00000000:0000 0A\n", "0: 176433C6:2390 00000000:0000 0A\n"} {
		path := filepath.Join(dir, []string{"tcp", "tcp6"}[i])
		if err := os.WriteFile(path, []byte(row), 0o600); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, procSocketTable{path: path, states: map[string]bool{"0A": true}})
	}
	tables = append(tables, procSocketTable{path: filepath.Join(dir, "missing")})
	for _, tc := range []struct {
		name         string
		port         int
		collectHosts bool
		listening    bool
		hosts        []string
	}{
		{name: "presence only", port: 9104, listening: true},
		{name: "all host hints", port: 9104, collectHosts: true, listening: true, hosts: []string{"192.0.2.22", "198.51.100.23"}},
		{name: "absent", port: 80, collectHosts: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sample := portListeners(tc.port, tc.collectHosts, tables)
			if sample.listening != tc.listening || !slices.Equal(sample.hosts, tc.hosts) {
				t.Fatalf("sample = %+v, want listening=%v hosts=%v", sample, tc.listening, tc.hosts)
			}
		})
	}
}
