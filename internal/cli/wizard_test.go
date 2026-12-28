package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sermo/internal/assist"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/rules"
)

func TestDockerWizardJSONIsReadOnly(t *testing.T) {
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{
		Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr,
		LoadConfig: func(string, ...config.Option) (*config.Config, error) {
			t.Fatal("JSON discovery must not load or write config")
			return nil, nil
		},
		wizardEnvFunc: dockerWizardEnv,
	})
	if code := app.Run(t.Context(), []string{"wizard", "docker", "--json"}); code != exitSuccess {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	var candidates []assist.DockerCandidate
	if err := json.Unmarshal(stdout.Bytes(), &candidates); err != nil || len(candidates) != 1 || candidates[0].Container != "web" {
		t.Fatalf("JSON discovery=%s error=%v", stdout.String(), err)
	}
}

// A host without a Docker socket has no candidates, not a nil answer.
func TestDockerWizardJSONOfNoContainersIsAnEmptyList(t *testing.T) {
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{
		Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr,
		wizardEnvFunc: func(*config.Config) assist.Env {
			return assist.Env{DockerContainers: func() ([]assist.DockerCandidate, error) { return nil, nil }}
		},
	})
	code := app.Run(t.Context(), []string{"wizard", "docker", "--json"})
	if got := strings.TrimSpace(stdout.String()); code != exitSuccess || got != "[]" {
		t.Fatalf("exit=%d stdout=%q stderr=%q, want []", code, got, stderr.String())
	}
}

func fakeWizardEnv(*config.Config) assist.Env {
	return assist.Env{
		Notifiers: []string{"ops-email"},
		Volumes: func() ([]assist.Volume, error) {
			return []assist.Volume{{Mountpoint: "/mnt/backup", FSType: "ext4", Device: "/dev/mapper/vg0-data"}}, nil
		},
		Ifaces: func() ([]assist.Iface, error) { return nil, nil },
	}
}

func dockerWizardEnv(*config.Config) assist.Env {
	return assist.Env{
		ServiceNames: map[string]struct{}{},
		DockerContainers: func() ([]assist.DockerCandidate, error) {
			return []assist.DockerCandidate{{
				Name:      "docker-web",
				Title:     "web",
				Container: "web",
				Status:    "running",
				Socket:    "/run/docker.sock",
			}}, nil
		},
	}
}

func vmWizardEnv(*config.Config) assist.Env {
	return assist.Env{
		ServiceNames: map[string]struct{}{},
		VMs: func() ([]assist.VMCandidate, error) {
			return []assist.VMCandidate{{
				Name:   "vm-web01",
				Title:  "web01",
				Domain: "web01",
				Status: "running",
				URI:    "qemu:///system",
				Socket: "/run/libvirt/libvirt-sock",
			}}, nil
		},
	}
}

func mountWizardEnv(*config.Config) assist.Env {
	return assist.Env{
		Mounts: func() ([]assist.MountCandidate, error) {
			return []assist.MountCandidate{{
				Path:    "/mnt/backup",
				Source:  "UUID=backup",
				FSType:  "ext4",
				Mounted: false,
			}}, nil
		},
	}
}

func TestIfaceHasUsableAddress(t *testing.T) {
	addr := func(cidr string) net.Addr {
		ip, n, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		n.IP = ip
		return n
	}
	if ifaceHasUsableAddress([]net.Addr{addr("127.0.0.1/8"), addr("fe80::1/64")}) {
		t.Fatal("loopback/link-local addresses must not count as usable")
	}
	if !ifaceHasUsableAddress([]net.Addr{addr("192.168.1.254/24")}) {
		t.Fatal("private global-unicast IPv4 should count as usable")
	}
}

func TestListVolumesFiltersNonStorageMounts(t *testing.T) {
	volumes, err := listVolumesFrom(func() ([]checks.Mount, error) {
		return []checks.Mount{
			{MountPoint: "/var/lib/nfs/rpc_pipefs", FSType: "rpc_pipefs", Device: "rpc_pipefs"},
			{MountPoint: "/srv/data", FSType: "ext4", Device: "/dev/sdb1"},
		}, nil
	})
	if err != nil {
		t.Fatalf("listVolumesFrom: %v", err)
	}
	if len(volumes) != 1 || volumes[0].Mountpoint != "/srv/data" {
		t.Fatalf("volumes = %+v, want only /srv/data", volumes)
	}
}

func TestListIfacesFromSysfs(t *testing.T) {
	root := t.TempDir()
	writeIface := func(name, flags, operstate string) {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "flags"), []byte(flags+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "operstate"), []byte(operstate+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeIface("lo", "0x9", "unknown")
	writeIface("eth0", "0x1003", "up")
	writeIface("tun0", "0x1091", "unknown")

	got, err := listIfacesFromSysfs(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("interfaces = %+v, want 3", got)
	}
	if got[0].Name != "eth0" || !got[0].Up || got[0].Loopback {
		t.Fatalf("eth0 = %+v, want up non-loopback", got[0])
	}
	if got[1].Name != "lo" || !got[1].Loopback {
		t.Fatalf("lo = %+v, want loopback", got[1])
	}
	if got[2].Name != "tun0" || !got[2].Up || got[2].Loopback {
		t.Fatalf("tun0 = %+v, want up non-loopback", got[2])
	}
}

// runWizard writes a minimal config, drives `wizard <subcommand>` with env and the
// given stdin script, asserts success, and returns the temp dir and wizard stdout.
func runWizard(t *testing.T, subcommand string, env func(*config.Config) assist.Env, script string) (tmp, out string) {
	t.Helper()
	tmp = t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	if err := os.WriteFile(cfgPath, []byte("engine:\n  interval: 30s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	app := hermeticApp(t, App{
		Stdin:         strings.NewReader(script),
		Stdout:        &stdout,
		Stderr:        &bytes.Buffer{},
		LoadConfig:    testConfigLoader(t),
		wizardEnvFunc: env,
	})
	code := app.Run(context.Background(), []string{"--config", cfgPath, "wizard", subcommand})
	if code != exitSuccess {
		t.Fatalf("exit = %d, want success; out=%s", code, stdout.String())
	}
	return tmp, stdout.String()
}

func TestRunWizardVolumeMergesConfig(t *testing.T) {
	// volume assistant: select vol 1; monitor enabled; inherit interval; free<10
	// (error and critical levels at their defaults);
	// for 3; notifier ops-email; no expand; no dry-run. then runWizard:
	// confirm merge with "y".
	script := strings.Join([]string{"1", "1", "", "1", "10", "", "", "3", "1", "n", "n", "y"}, "\n") + "\n"
	tmp, out := runWizard(t, "volume", fakeWizardEnv, script)
	cfgPath := filepath.Join(tmp, "sermo.yml")

	// The generated block was printed.
	if !strings.Contains(out, "storage-mnt-backup") || !strings.Contains(out, "free_pct") {
		t.Fatalf("generated YAML not shown: %s", out)
	}
	// The global config points paths.watches at the classified storage directory;
	// the generated target itself is written as a separate watch document.
	merged, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(merged), "storage-mnt-backup") {
		t.Fatalf("storage watch should not be in global config: %s", merged)
	}
	if !strings.Contains(string(merged), "watches:") || !strings.Contains(string(merged), "storages") {
		t.Fatalf("paths.watches not updated: %s", merged)
	}
	if !strings.Contains(string(merged), "interval: 30s") {
		t.Fatalf("merge dropped existing config: %s", merged)
	}
	watchPath := filepath.Join(tmp, "storages", "storage-mnt-backup.yml")
	watchFile, err := os.ReadFile(watchPath)
	if err != nil {
		t.Fatalf("storage watch file not written: %v", err)
	}
	if strings.Contains(string(watchFile), "watches:") || strings.Contains(string(watchFile), "capacity:") || !strings.Contains(string(watchFile), "check:") || !strings.Contains(string(watchFile), "free_pct") {
		t.Fatalf("storage watch document wrong: %s", watchFile)
	}
	loaded, err := loadTestConfig(t, cfgPath)
	if err != nil {
		t.Fatalf("load merged config: %v", err)
	}
	watches, errs := loaded.ResolveWatches()
	if len(errs) != 0 {
		t.Fatalf("ResolveWatches() errors: %v", errs)
	}
	if _, ok := watches["storage-mnt-backup"]; !ok {
		t.Fatalf("loaded config did not include generated watch: %v", watches)
	}
	bak, err := os.ReadFile(cfgPath + ".bak")
	if err != nil {
		t.Fatalf("backup not written: %v", err)
	}
	if strings.Contains(string(bak), "paths:") || strings.Contains(string(bak), "watches:") {
		t.Fatalf("backup should be the original (pre-merge): %s", bak)
	}
}

// assertWizardWritesService runs `wizard <subcommand>` with env as the host-facts
// seam, feeding the default "monitor + write service file" script. It asserts the
// generated serviceFile contains every substring in wants (and never a kind:) and
// that the merged config includes serviceName.
func assertWizardWritesService(t *testing.T, subcommand string, env func(*config.Config) assist.Env, serviceFile, serviceName string, wants []string) {
	t.Helper()
	script := strings.Join([]string{
		"1", // select target
		"1", // monitor enabled
		"",  // interval inherit
		"n", // no dry-run
		"y", // write service file
	}, "\n") + "\n"
	tmp, _ := runWizard(t, subcommand, env, script)
	cfgPath := filepath.Join(tmp, "sermo.yml")
	servicePath := filepath.Join(tmp, servicesIncludeDir, serviceFile)
	data, err := os.ReadFile(servicePath)
	if err != nil {
		t.Fatalf("service file not written: %v", err)
	}
	text := string(data)
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("service file missing %q:\n%s", want, text)
		}
	}
	// kind is derived from the services directory, so it is no longer written.
	if strings.Contains(text, "kind:") {
		t.Fatalf("service file should not write a kind:\n%s", text)
	}
	loaded, err := loadTestConfig(t, cfgPath)
	if err != nil {
		t.Fatalf("load merged config: %v", err)
	}
	if _, ok := loaded.Services[serviceName]; !ok {
		t.Fatalf("loaded config did not include %s: %v", serviceName, loaded.ServiceNames)
	}
}

func TestRunWizardDockerWritesService(t *testing.T) {
	assertWizardWritesService(t, "docker", dockerWizardEnv, "docker-web.yml", "docker-web", []string{
		"name: docker-web",
		"type: docker",
		"container: web",
		"socket: /run/docker.sock",
		"container.status",
	})
}

func TestRunWizardVMWritesService(t *testing.T) {
	assertWizardWritesService(t, "vm", vmWizardEnv, "vm-web01.yml", "vm-web01", []string{
		"name: vm-web01",
		"type: libvirt",
		"domain: web01",
		"uri: qemu:///system",
		"socket: /run/libvirt/libvirt-sock",
		"domain.state",
	})
}

func TestRunWizardMountWritesStorageMountUnit(t *testing.T) {
	script := strings.Join([]string{
		"1", // select /mnt/backup
		"y", // use refcounting
		"y", // write mount watch file
	}, "\n") + "\n"
	tmp, _ := runWizard(t, "mount", mountWizardEnv, script)
	cfgPath := filepath.Join(tmp, "sermo.yml")
	mountPath := filepath.Join(tmp, mountsConfigDir, "mount-mnt-backup.yml")
	data, err := os.ReadFile(mountPath)
	if err != nil {
		t.Fatalf("mount watch file not written: %v", err)
	}
	text := string(data)
	for _, want := range []string{
		"name: mount-mnt-backup",
		"check:",
		"type: storage",
		"path: /mnt/backup",
		"free_pct:",
		"value: 5",
		"mount:",
		"refcount: true",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("mount watch file missing %q:\n%s", want, text)
		}
	}
	for _, retired := range []string{"allow_sigkill", "allow_lazy"} {
		if strings.Contains(text, retired) {
			t.Fatalf("mount watch file contains retired key %q:\n%s", retired, text)
		}
	}
	if strings.Contains(text, "kind:") {
		t.Fatalf("mount watch file should not write a kind:\n%s", text)
	}
	merged, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(merged), "watches:") || !strings.Contains(string(merged), "mounts") {
		t.Fatalf("paths.watches not updated with mounts: %s", merged)
	}
	loaded, err := loadTestConfig(t, cfgPath)
	if err != nil {
		t.Fatalf("load merged config: %v", err)
	}
	watches, errs := loaded.ResolveWatches()
	if len(errs) != 0 {
		t.Fatalf("ResolveWatches() errors: %v", errs)
	}
	if _, ok := watches["mount-mnt-backup"]; !ok {
		t.Fatalf("loaded config did not include mount-mnt-backup: %v", watches)
	}
	mounts, _ := loaded.StorageMounts()
	if !slices.ContainsFunc(mounts, func(mount config.Resolved) bool { return mount.Name == "mount-mnt-backup" }) {
		t.Fatalf("loaded config did not include mount-capable watch: %v", mounts)
	}
}

func TestWriteMountFilesRejectsExistingFileBeforeUpdatingConfig(t *testing.T) {
	assertWriteFilesRejectsExisting(t, mountsConfigDir, "mount-mnt-backup.yml",
		"name: old\ncheck: { type: storage, path: /old, mounted: true }\nmount: {}\n",
		writeMountFiles, map[string]map[string]any{
			"mount-mnt-backup": {
				config.EntryKeyName:    "mount-mnt-backup",
				config.WatchKeyCheck:   map[string]any{checks.CheckKeyType: checks.CheckTypeStorage, checks.CheckKeyPath: "/mnt/backup", checks.CheckKeyMounted: true},
				config.StorageKeyMount: map[string]any{},
			},
		})
}

func TestPlanConfigFilesRejectsBatchFilenameCollision(t *testing.T) {
	tmp := t.TempDir()
	_, err := planConfigFiles(tmp, "watch", map[string]map[string]any{
		"net eth0": {"name": "net eth0"},
		"net:eth0": {"name": "net:eth0"},
	})
	if err == nil || !strings.Contains(err.Error(), "both map to") {
		t.Fatalf("planConfigFiles error = %v, want batch filename collision", err)
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		t.Fatalf("planConfigFiles should not write files, entries=%v err=%v", entries, err)
	}
}

func TestRunWizardUnknownAssistant(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	_ = os.WriteFile(cfgPath, []byte("engine: {}\n"), 0o644)
	app := hermeticApp(t, App{
		Stdin:         strings.NewReader(""),
		Stdout:        &bytes.Buffer{},
		Stderr:        &bytes.Buffer{},
		LoadConfig:    testConfigLoader(t),
		wizardEnvFunc: fakeWizardEnv,
	})
	if code := app.Run(context.Background(), []string{"--config", cfgPath, "wizard", "nope"}); code != exitUsage {
		t.Fatalf("unknown assistant exit = %d, want usage error", code)
	}
}

func TestWizardRejectsLoadedWatchCollision(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	if err := os.WriteFile(cfgPath, []byte("watches:\n  storage-root: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadTestConfig(t, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureNoWatchCollisions(cfg, map[string]any{"storage-root": map[string]any{}}); err == nil {
		t.Fatal("merging a watch that already exists must error")
	}
}

func TestMergeWizardWatchesRejectsExistingFile(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	if err := os.WriteFile(cfgPath, []byte("paths:\n  watches: [storages]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(tmp, "storages"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "storages", "storage-root.yml"), []byte("name: storage-root\ncheck: { type: storage, path: /, used_pct: { op: \">=\", value: 90 } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mergeWizardWatches(cfgPath, "volume", map[string]any{"storage-root": map[string]any{
		config.WatchKeyCheck: map[string]any{checks.CheckKeyType: checks.CheckTypeStorage, checks.CheckKeyPath: "/"},
	}}); err == nil {
		t.Fatal("existing storage watch file must not be overwritten")
	}
}

func TestMergeWizardWatchesAddsStoragesDirToWatchesPath(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	if err := os.WriteFile(cfgPath, []byte("paths:\n  services: [services]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	merged, err := mergeWizardWatches(cfgPath, "volume", map[string]any{"storage-root": map[string]any{
		config.WatchKeyCheck: map[string]any{checks.CheckKeyType: checks.CheckTypeStorage, checks.CheckKeyPath: "/"},
		config.WatchKeyThen:  map[string]any{rules.RuleFieldNotify: []any{"ops"}},
	}})
	if err != nil {
		t.Fatalf("mergeWizardWatches: %v", err)
	}
	if merged.Backup == "" {
		t.Fatal("adding paths.watches should rewrite global config")
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "services:") || !strings.Contains(string(data), "watches:") || !strings.Contains(string(data), "storages") {
		t.Fatalf("paths.services should be preserved while paths.watches adds storages: %s", data)
	}
}

func TestMergeWizardWatchesWritesWatchDocuments(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	if err := os.WriteFile(cfgPath, []byte("engine:\n  interval: 30s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	merged, err := mergeWizardWatches(cfgPath, "net", map[string]any{
		"net-eth0": map[string]any{
			config.EntryKeyCategory: config.WatchCategoryNetwork,
			config.WatchKeyCheck:    map[string]any{checks.CheckKeyType: checks.CheckTypeNet, checks.CheckKeyInterface: "eth0"},
			config.SectionMetrics:   map[string]any{checks.NetMetricState: map[string]any{checks.CheckKeyExpect: checks.NetStateUp}},
		},
	})
	if err != nil {
		t.Fatalf("mergeWizardWatches: %v", err)
	}
	if merged.Count != 1 {
		t.Fatalf("merge result = %+v, want one watch path update", merged)
	}
	data, err := os.ReadFile(filepath.Join(tmp, "networks", "net-eth0.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, "watches:") || !strings.Contains(text, "name: net-eth0") || !strings.Contains(text, "category: network") {
		t.Fatalf("watch document wrong: %s", text)
	}
}

func TestWizardConfigDirNameUsesWatchType(t *testing.T) {
	tests := []struct {
		name    string
		wizard  string
		entries map[string]any
		want    string
	}{
		{
			name:   "volume assistant writes storages directory",
			wizard: "volume",
			entries: map[string]any{
				"storage-root": map[string]any{config.WatchKeyCheck: map[string]any{checks.CheckKeyType: checks.CheckTypeStorage}},
			},
			want: "storages",
		},
		{
			name:   "net assistant writes networks directory",
			wizard: "net",
			entries: map[string]any{
				"net-eth0": map[string]any{config.WatchKeyCheck: map[string]any{checks.CheckKeyType: checks.CheckTypeNet}},
			},
			want: "networks",
		},
		{
			name:   "custom storage watch writes generic watches directory",
			wizard: "custom wizard",
			entries: map[string]any{
				"storage-root": map[string]any{config.WatchKeyCheck: map[string]any{checks.CheckKeyType: checks.CheckTypeStorage}},
			},
			want: "watches",
		},
		{
			name:   "missing type falls back to watches directory",
			wizard: "custom wizard",
			entries: map[string]any{
				"watch": map[string]any{},
			},
			want: "watches",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := wizardConfigDirName(tt.wizard, tt.entries); got != tt.want {
				t.Fatalf("wizardConfigDirName() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWizardTargetDirUsesClassifiedOutputDir(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	tests := []struct {
		name    string
		wizard  string
		entries map[string]any
		want    []string
	}{
		{
			name:   "volume checks storages dir",
			wizard: "volume",
			entries: map[string]any{
				"storage-root": map[string]any{config.WatchKeyCheck: map[string]any{checks.CheckKeyType: checks.CheckTypeStorage}},
			},
			want: []string{filepath.Join(tmp, "storages")},
		},
		{
			name:   "net checks networks dir",
			wizard: "net",
			entries: map[string]any{
				"net-eth0": map[string]any{config.WatchKeyCheck: map[string]any{checks.CheckKeyType: checks.CheckTypeNet}},
			},
			want: []string{filepath.Join(tmp, "networks")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, got := wizardTargetDir(cfgPath, tt.wizard, tt.entries)
			if got != tt.want[0] {
				t.Fatalf("wizardTargetDir() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunWizardVolumeCanDeleteExistingStorageFilesIndividually(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	storageDir := filepath.Join(tmp, "storages")
	if err := os.Mkdir(storageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("paths:\n  watches: [storages]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// An existing managed storage watch for a mountpoint that the env no longer
	// detects (fakeWizardEnv only reports /mnt/backup) and that is gone from the
	// host, so it is offered as stale.
	oldFile := filepath.Join(storageDir, "storage-old.yml")
	if err := os.WriteFile(oldFile, []byte("name: storage-old\ncheck: { type: storage, path: "+tmp+"/old, free_pct: { op: \"<\", value: 5 } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// volume assistant answers (monitor enabled, inherit interval), then: confirm
	// merge, review stale files, delete the orphaned file.
	script := strings.Join([]string{"1", "1", "", "1", "10", "", "", "3", "1", "n", "n", "y", "y", "y"}, "\n") + "\n"

	var out bytes.Buffer
	app := hermeticApp(t, App{
		Stdin:         strings.NewReader(script),
		Stdout:        &out,
		Stderr:        &bytes.Buffer{},
		LoadConfig:    testConfigLoader(t),
		wizardEnvFunc: fakeWizardEnv,
	})
	code := app.Run(context.Background(), []string{"--config", cfgPath, "wizard", "volume"})
	if code != exitSuccess {
		t.Fatalf("exit = %d, want success; out=%s", code, out.String())
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("old storage watch file should be deleted, stat err=%v", err)
	}
	newFile := filepath.Join(tmp, "storages", "storage-mnt-backup.yml")
	if _, err := os.Stat(newFile); err != nil {
		t.Fatalf("new storage watch file not written: %v", err)
	}
	if !strings.Contains(out.String(), "Deleted 1 existing watch file(s)") {
		t.Fatalf("delete summary not shown: %s", out.String())
	}
}

// A refused write must not cost the stale file the operator agreed to delete.
func TestRunWizardKeepsStaleFilesWhenTheWriteIsRefused(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "old")
	for _, tc := range []struct {
		wizard, answers string
		env             func(*config.Config) assist.Env
		files           map[string]string
		stale           string
	}{
		{
			wizard: "volume", answers: "1,1,,1,10,,,3,1,n,n,y,y,y", env: fakeWizardEnv,
			files: map[string]string{
				"storages/storage-mnt-backup.yml": "name: scratch\ncheck: { type: storage, path: /, free_pct: { op: \"<\", value: 5 } }\n",
				"storages/storage-old.yml":        "name: storage-old\ncheck: { type: storage, path: " + gone + ", free_pct: { op: \"<\", value: 5 } }\n",
			},
			stale: "storages/storage-old.yml",
		},
		{
			wizard: "docker", answers: "1,1,,n,y,y,y", env: dockerWizardEnv,
			files: map[string]string{
				"services/docker-web.yml": "name: replica\ncontrol: { type: docker, host: 192.0.2.4, container: web }\n",
				"services/docker-old.yml": "name: docker-old\ncontrol: { type: docker, container: old }\n",
			},
			stale: "services/docker-old.yml",
		},
	} {
		t.Run(tc.wizard, func(t *testing.T) {
			global := writeServiceConfig(t, "paths:\n  services: [ services ]\n  watches: [ storages ]\n", tc.files)
			var stdout, stderr bytes.Buffer
			app := hermeticApp(t, App{
				Stdin:         strings.NewReader(strings.ReplaceAll(tc.answers, ",", "\n") + "\n"),
				Stdout:        &stdout,
				Stderr:        &stderr,
				wizardEnvFunc: tc.env,
			})
			code := app.Run(t.Context(), []string{"--config", global, "wizard", tc.wizard})
			if code != exitRuntimeError || !strings.Contains(stderr.String(), "already exists; not overwriting") ||
				!strings.Contains(stdout.String(), filepath.Base(tc.stale)) {
				t.Fatalf("exit = %d, stderr = %q; want the write refused after offering %s\n%s", code, stderr.String(), tc.stale, stdout.String())
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(global), tc.stale)); err != nil {
				t.Fatalf("the stale file is gone without its replacement: %v", err)
			}
		})
	}
}

// Two watches of one path would alert twice and be paused one at a time.
func TestRunWizardVolumeRefusesAPathConfiguredUnderAnotherName(t *testing.T) {
	global := writeServiceConfig(t, "paths:\n  watches: [ storages ]\n", map[string]string{
		"storages/data.yml": "name: data\ncheck: { type: storage, path: /mnt/backup, free_pct: { op: \"<\", value: 5 } }\n",
	})
	var stderr bytes.Buffer
	app := hermeticApp(t, App{
		Stdin:         strings.NewReader("1\n1\n\n1\n10\n\n\n3\n1\nn\nn\ny\n"),
		Stderr:        &stderr,
		wizardEnvFunc: fakeWizardEnv,
	})
	code := app.Run(t.Context(), []string{"--config", global, "wizard", "volume"})
	if code != exitRuntimeError || !strings.Contains(stderr.String(), "storage path /mnt/backup is already configured by watch data") {
		t.Fatalf("exit = %d, stderr = %q; want the configured path refused", code, stderr.String())
	}
}

// uplink shares watches/ with every other kind of watch, so its cleanup must
// tell the watches of a missing interface from the rest.
func TestRunWizardUplinkDeletesOnlyWatchesOfMissingInterfaces(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	mustWrite(t, cfgPath, "paths:\n  watches: [watches]\n")
	stale := filepath.Join(tmp, "watches", "old-link.yml")
	mustWrite(t, stale, "name: old-link\ncheck: { type: route, interface: eth9 }\nthen: { notify: [none] }\n")
	passwd := filepath.Join(tmp, "watches", "passwd.yml")
	mustWrite(t, passwd, "name: passwd\ncheck: { type: file, path: /etc/passwd }\nthen: { notify: [none] }\n")

	// The uplink answers, then merge, review and a yes to anything offered.
	script := strings.Join([]string{"1", "1", "", "", "", "", "1", "n", "y", "y", "y", "y"}, "\n") + "\n"
	var out, errOut bytes.Buffer
	app := hermeticApp(t, App{
		Stdin:  strings.NewReader(script),
		Stdout: &out,
		Stderr: &errOut,
		wizardEnvFunc: func(*config.Config) assist.Env {
			return assist.Env{
				Notifiers: []string{"ops-email"},
				Ifaces:    func() ([]assist.Iface, error) { return []assist.Iface{{Name: "eth0", Up: true}}, nil },
			}
		},
	})
	if code := app.Run(t.Context(), []string{"--config", cfgPath, "wizard", "uplink"}); code != exitSuccess {
		t.Fatalf("exit = %d, want success; out=%s err=%s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("watch of the missing interface should be deleted, stat err=%v; out=%s", err, out.String())
	}
	if _, err := os.Stat(passwd); err != nil {
		t.Fatalf("file watch should be kept: %v; out=%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(tmp, "watches", "uplink-eth0.yml")); err != nil {
		t.Fatalf("uplink watch not written: %v", err)
	}
}

func TestWatchStaleFilePlanners(t *testing.T) {
	host := t.TempDir()
	detected := map[string]bool{"eth0": true, "/mnt/backup": true}
	for _, tc := range []struct {
		name string
		plan staleFilePlanner
		body string
		want bool
	}{
		{"missing interface", interfaceStaleFile, "check: { type: net, interface: eth9 }", true},
		{"missing interface pinged through", interfaceStaleFile, "check: { type: icmp, host: 192.0.2.1, interface: eth9 }", true},
		{"detected interface", interfaceStaleFile, "check: { type: net, interface: eth0 }", false},
		{"interface variable", interfaceStaleFile, "check: { type: net, interface: '${nic}' }", false},
		{"several interfaces", interfaceStaleFile, "check: { type: icmp, host: 192.0.2.1, interface: [eth8, eth9] }", false},
		{"interface by address", interfaceStaleFile, "check: { type: icmp, host: 192.0.2.1, interface: 192.0.2.10 }", false},
		{"interface by MAC", interfaceStaleFile, "check: { type: icmp, host: 192.0.2.1, interface: '00:00:5e:00:53:01' }", false},
		{"route through any interface", interfaceStaleFile, "check: { type: route }", false},
		{"service probed through an interface", interfaceStaleFile, "check: { type: tcp, host: 192.0.2.1, port: 22, interface: tun0 }", false},
		{"file for an interface wizard", interfaceStaleFile, "check: { type: file, path: /etc/passwd }", false},
		{"volume for an interface wizard", interfaceStaleFile, "check: { type: storage, path: " + host + "/gone }", false},

		{"missing path", volumeStaleFile, "check: { type: storage, path: " + host + "/gone/ }", true},
		{"detected volume", volumeStaleFile, "check: { type: storage, path: /mnt/backup/ }", false},
		{"undetected path that exists", volumeStaleFile, "check: { type: storage, path: " + host + " }", false},
		{"path variable", volumeStaleFile, "check: { type: storage, path: '" + host + "/${hostname}' }", false},
		{"fstab mount", volumeStaleFile, "check: { type: storage, path: " + host + "/gone }\nmount: {}", false},
		{"file for the volume wizard", volumeStaleFile, "check: { type: file, path: " + host + "/gone }", false},
		{"interface for the volume wizard", volumeStaleFile, "check: { type: net, interface: eth9 }", false},

		{"no check", volumeStaleFile, "display_name: web", false},
		{"invalid YAML", interfaceStaleFile, "check: { type: net, interface: eth9", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "watch.yml")
			mustWrite(t, path, "name: watch\n"+tc.body+"\n")
			if got := tc.plan(path, detected); (got.path == path) != tc.want {
				t.Fatalf("stale file = %+v, want offered %v", got, tc.want)
			}
		})
	}
	absent := filepath.Join(host, "absent.yml")
	if got := interfaceStaleFile(absent, detected); got.path != "" {
		t.Fatalf("unreadable file offered: %+v", got)
	}
}

func TestPlanStaleDeletesWithoutDetectionOffersNothing(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "net.yml"), "name: net\ncheck: { type: net, interface: eth9 }\n")
	// A nil prompt: asking anything would panic.
	deletes, err := planStaleDeletes(nil, dir, wizardNounWatch, "existing watch", nil, interfaceStaleFile)
	if err != nil || deletes != nil {
		t.Fatalf("planStaleDeletes() = %v, %v; want nothing", deletes, err)
	}
}

func TestPlanStaleMountDeletes(t *testing.T) {
	dir := t.TempDir()
	oldFile := filepath.Join(dir, "old.yml")
	if err := os.WriteFile(oldFile, []byte("name: mount-old\ncheck: { type: storage, path: /old, mounted: true }\nmount: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	currentFile := filepath.Join(dir, "current.yml")
	if err := os.WriteFile(currentFile, []byte("name: mount-current\ncheck: { type: storage, path: /mnt/current, mounted: true }\nmount: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	storageOnly := filepath.Join(dir, "storage.yml")
	if err := os.WriteFile(storageOnly, []byte("name: storage-old\ncheck: { type: storage, path: /old, free_pct: { op: \"<\", value: 10 } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := assist.NewPrompt(strings.NewReader("y\ny\n"), &strings.Builder{})
	deletes, err := planStaleDeletes(p, dir, wizardNounMount, "mount watches", map[string]bool{"/mnt/current": true}, mountStaleFile)
	if err != nil {
		t.Fatalf("planStaleDeletes: %v", err)
	}
	if len(deletes) != 1 || deletes[0] != oldFile {
		t.Fatalf("deletes = %v, want [%s]", deletes, oldFile)
	}
	if _, err := os.Stat(storageOnly); err != nil {
		t.Fatalf("storage-only watch file should not be touched, stat err=%v", err)
	}
}

func TestConfirmStaleDeletes(t *testing.T) {
	stale := []staleFile{{path: "/a.yml", label: "/a.yml (a)"}, {path: "/b.yml", label: "/b.yml (b)"}}

	// Declining the review deletes nothing.
	p := assist.NewPrompt(strings.NewReader("n\n"), &strings.Builder{})
	if got := confirmStaleDeletes(p, "/dir", "watch", stale); got != nil {
		t.Fatalf("declining review must delete nothing, got %v", got)
	}

	// Review yes; delete the first, keep the second.
	p = assist.NewPrompt(strings.NewReader("y\ny\nn\n"), &strings.Builder{})
	if got := confirmStaleDeletes(p, "/dir", "watch", stale); len(got) != 1 || got[0] != "/a.yml" {
		t.Fatalf("got %v, want [/a.yml]", got)
	}

	// No stale files: no prompt is issued (safe to pass a nil prompt), nil result.
	if got := confirmStaleDeletes(nil, "/dir", "service", nil); got != nil {
		t.Fatalf("no stale files must return nil, got %v", got)
	}
}

func TestRunWizardAbortsOnTruncatedInput(t *testing.T) {
	// A truncated pipe used to spin the re-prompt loop forever at 100% CPU;
	// now the wizard must abort cleanly with a usage error. The test itself is
	// the regression guard: a hang here fails on the test timeout.
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sermo.yml")
	if err := os.WriteFile(cfgPath, []byte("engine:\n  interval: 30s\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	app := hermeticApp(t, App{
		// One unusable answer for the volume menu, then EOF.
		Stdin:         strings.NewReader("zzz\n"),
		Stdout:        &out,
		Stderr:        &errOut,
		LoadConfig:    testConfigLoader(t),
		wizardEnvFunc: fakeWizardEnv,
	})
	code := app.Run(context.Background(), []string{"--config", cfgPath, "wizard", "volume"})
	if code != exitUsage {
		t.Fatalf("exit = %d, want %d (usage); out=%s err=%s", code, exitUsage, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "wizard aborted") {
		t.Fatalf("stderr = %q, want a wizard-aborted message", errOut.String())
	}
}

// TestStorageMountTargetOmittedKind verifies a mount watch is recognized without
// a `kind:`, while a conflicting kind is still ignored.
func TestStorageMountTargetOmittedKind(t *testing.T) {
	tmp := t.TempDir()
	noKind := filepath.Join(tmp, "m.yml")
	if err := os.WriteFile(noKind, []byte("name: mount-demo\ncheck: { type: storage, path: /mnt/demo, mounted: true }\nmount: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := mountFileTarget(noKind); got != "/mnt/demo" {
		t.Fatalf("mountFileTarget(no kind) = %q, want /mnt/demo", got)
	}
	conflicting := filepath.Join(tmp, "o.yml")
	if err := os.WriteFile(conflicting, []byte("kind: service\nname: x\ncheck: { type: storage, path: /mnt/x, mounted: true }\nmount: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := mountFileTarget(conflicting); got != "" {
		t.Fatalf("mountFileTarget(non-mount kind) = %q, want empty", got)
	}
	storageOnly := filepath.Join(tmp, "storage.yml")
	if err := os.WriteFile(storageOnly, []byte("name: storage-demo\ncheck: { type: storage, path: /mnt/demo, free_pct: { op: \"<\", value: 10 } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := mountFileTarget(storageOnly); got != "" {
		t.Fatalf("mountFileTarget(storage-only watch) = %q, want empty", got)
	}
}
