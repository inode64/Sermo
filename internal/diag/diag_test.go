package diag

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sermo/internal/config"
	"sermo/internal/severity"
)

// fakeHost answers from in-memory sets.
type fakeHost struct {
	paths    map[string]bool
	ifaces   map[string]bool
	mounts   map[string]bool
	mountErr error
}

func (h fakeHost) PathExists(p string) bool      { return h.paths[p] }
func (h fakeHost) InterfaceExists(n string) bool { return h.ifaces[n] }
func (h fakeHost) IsMountPoint(p string) (bool, error) {
	return h.mounts[p], h.mountErr
}

// loadCfg writes a base global + one service doc under a temp dir (substituting
// @ROOT@) and loads it.
func loadCfg(t *testing.T, global, svc string) *config.Config {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "services"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(rel, body string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(strings.ReplaceAll(body, "@ROOT@", root)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("sermo.yml", global)
	if svc != "" {
		write("services/svc.yml", svc)
	}
	cfg, err := config.Load(filepath.Join(root, "sermo.yml"), config.WithCatalogDirs(t.TempDir()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return cfg
}

func has(r Result, substr string) bool {
	for _, f := range r.Findings {
		if f.Level == severity.Warning && strings.Contains(f.Message, substr) {
			return true
		}
	}
	return false
}

func countLevel(r Result, level severity.Level) (n int) {
	for _, f := range r.Findings {
		if f.Level == level {
			n++
		}
	}
	return n
}

const baseGlobal = `
engine: { backend: auto, interval: 30s, state: @ROOT@/state }
paths: { services: [ @ROOT@/services ]}
defaults: { policy: { cooldown: 5m } }
`

func TestDiagnoseIntervalAlignment(t *testing.T) {
	cfg := loadCfg(t, baseGlobal, `
name: web
service: nginx
policy: { cooldown: 5m }
checks:
  ok:    { type: tcp, host: 127.0.0.1, port: 80, interval: 5m }
  odd:   { type: tcp, host: 127.0.0.1, port: 80, interval: 40s }
  small: { type: tcp, host: 127.0.0.1, port: 80, interval: 10s }
`)
	r := Diagnose(cfg, fakeHost{})
	if has(r, "check ok") {
		t.Fatal("5m is a multiple of 30s; should not warn")
	}
	if !has(r, "not a multiple") {
		t.Fatalf("40s should warn as non-multiple: %+v", r.Findings)
	}
	if !has(r, "below the 30s resolution") {
		t.Fatalf("10s should warn as below resolution: %+v", r.Findings)
	}
}

func TestDiagnoseHostResources(t *testing.T) {
	global := baseGlobal + `
watches:
  link:
    check: { type: net, interface: eth0 }
    then: { hook: { command: [/bin/true] } }
  data:
    check: { type: storage, path: /data, used_pct: { op: ">", value: 90 }, mounted: true }
    then: { hook: { command: [/bin/true] } }
`
	cfg := loadCfg(t, global, "")
	// eth0 absent, /data exists but is not a mount point
	r := Diagnose(cfg, fakeHost{paths: map[string]bool{"/data": true}})
	if !has(r, `interface "eth0" does not exist`) {
		t.Fatalf("expected missing-interface warning: %+v", r.Findings)
	}
	if !has(r, "not currently a mount point") {
		t.Fatalf("expected not-a-mount warning: %+v", r.Findings)
	}

	// with eth0 present and /data mounted -> no host warnings
	clean := Diagnose(cfg, fakeHost{
		paths:  map[string]bool{"/data": true},
		ifaces: map[string]bool{"eth0": true},
		mounts: map[string]bool{"/data": true},
	})
	if n := countLevel(clean, severity.Warning); n != 0 {
		t.Fatalf("expected no host warnings when present: %+v", clean.Findings)
	}
}

// A watch has its own ticker: unlike a service check, its interval is not rounded
// to the engine's.
func TestDiagnoseLeavesWatchIntervalsAlone(t *testing.T) {
	cfg := loadCfg(t, baseGlobal+`
watches:
  slow:
    interval: 40s
    check: { type: storage, path: /data, used_pct: { op: ">", value: 90 } }
    then: { hook: { command: [/bin/true] } }
  fast:
    interval: 10s
    check: { type: storage, path: /data, used_pct: { op: ">", value: 90 } }
    then: { hook: { command: [/bin/true] } }
`, "")
	r := Diagnose(cfg, fakeHost{paths: map[string]bool{"/data": true}})
	if n := countLevel(r, severity.Warning); n != 0 {
		t.Fatalf("a watch runs at its own interval; want no warnings: %+v", r.Findings)
	}
}

func TestDiagnoseServiceWatchAndNetCheckResources(t *testing.T) {
	cfg := loadCfg(t, baseGlobal, `
name: mail
service: postfix
checks:
  uplink: { type: net, interface: ppp0, metric: state, expect: up }
watches:
  spool:
    check: { type: storage, path: /missing/spool, used_pct: { op: ">", value: 90 } }
    then: { hook: { command: [/bin/true] } }
  link:
    check: { type: net, interface: ppp1, metric: state, expect: down }
    then: { hook: { command: [/bin/true] } }
  off:
    monitor: disabled
    check: { type: storage, path: /missing/off, used_pct: { op: ">", value: 90 } }
    then: { hook: { command: [/bin/true] } }
`)
	r := Diagnose(cfg, fakeHost{})
	got := map[string]string{}
	for _, f := range r.Findings {
		if f.Level == severity.Warning {
			got[f.Scope] = f.Message
		}
	}
	want := map[string]string{
		"service mail check uplink": `interface "ppp0" does not exist`,
		"service mail watch spool":  `path "/missing/spool" does not exist`,
		"service mail watch link":   `interface "ppp1" does not exist`,
	}
	for scope, message := range want {
		if !strings.Contains(got[scope], message) {
			t.Errorf("%s = %q, want %q", scope, got[scope], message)
		}
	}
	if len(got) != len(want) {
		t.Errorf("warnings = %v, want only %v", got, want)
	}
}

func TestDiagnoseMountedConditionFollowsItsValue(t *testing.T) {
	global := baseGlobal + `
watches:
  data:
    check: { type: storage, path: /data, mounted: false }
    then: { hook: { command: [/bin/true] } }
`
	cfg := loadCfg(t, global, "")
	present := map[string]bool{"/data": true}

	if r := Diagnose(cfg, fakeHost{paths: present}); has(r, "mount point") {
		t.Fatalf("mounted: false on an unmounted path must not warn: %+v", r.Findings)
	}
	r := Diagnose(cfg, fakeHost{paths: present, mounts: map[string]bool{"/data": true}})
	if !has(r, `"/data" has mounted: false but is currently a mount point`) {
		t.Fatalf("mounted: false on a mounted path must warn: %+v", r.Findings)
	}
}

func TestDiagnoseMountTableErrorIsNotAMissingMount(t *testing.T) {
	global := baseGlobal + `
watches:
  data:
    check: { type: storage, path: /data, mounted: true }
    then: { hook: { command: [/bin/true] } }
`
	cfg := loadCfg(t, global, "")
	r := Diagnose(cfg, fakeHost{paths: map[string]bool{"/data": true}, mountErr: errors.New("read /proc/mounts: permission denied")})
	if has(r, "not currently a mount point") {
		t.Fatalf("a mount table read error must not read as an absent mount: %+v", r.Findings)
	}
	if !has(r, `cannot tell whether "/data" is a mount point: read /proc/mounts: permission denied`) {
		t.Fatalf("expected the mount table error: %+v", r.Findings)
	}
}

func TestDiagnoseFileWatchPaths(t *testing.T) {
	global := baseGlobal + `
watches:
  files:
    check: { type: file, paths: [/present, /missing] }
    then: { hook: { command: [/bin/true] } }
`
	cfg := loadCfg(t, global, "")
	r := Diagnose(cfg, fakeHost{paths: map[string]bool{"/present": true}})
	if !has(r, `path "/missing" does not exist`) {
		t.Fatalf("expected missing file-path warning: %+v", r.Findings)
	}
	if has(r, `path "/present" does not exist`) {
		t.Fatalf("present file path must not warn: %+v", r.Findings)
	}
}

func TestDiagnoseNewCheckResources(t *testing.T) {
	global := baseGlobal + `
watches:
  sda-busy:
    check: { type: diskio, device: sdz, util_pct: { op: ">=", value: 90 } }
    then: { hook: { command: [/bin/true] } }
  disabled-mem-stall:
    monitor: disabled
    check: { type: pressure, resource: memory, some_avg60: { op: ">", value: 10 } }
  mem-stall:
    check: { type: pressure, resource: memory, some_avg60: { op: ">", value: 10 } }
    then: { hook: { command: [/bin/true] } }
  slow-disk:
    check: { type: hdparm, device: /dev/sdz, read: { op: "<", value: 100 } }
    then: { hook: { command: [/bin/true] } }
  dying-disk:
    check: { type: smart, device: /dev/sdz }
    then: { hook: { command: [/bin/true] } }
`
	cfg := loadCfg(t, global, "")

	// Nothing exists on this fake host.
	r := Diagnose(cfg, fakeHost{})
	for _, want := range []string{
		`block device "sdz" does not exist`,
		"no /proc/pressure/memory",
		`device "/dev/sdz" does not exist`,
	} {
		if !has(r, want) {
			t.Fatalf("missing warning %q in %+v", want, r.Findings)
		}
	}
	if has(r, "watch disabled-mem-stall") {
		t.Fatalf("disabled watch should not be diagnosed: %+v", r.Findings)
	}

	// With every resource present there are no warnings.
	clean := Diagnose(cfg, fakeHost{paths: map[string]bool{
		"/sys/class/block/sdz":  true,
		"/proc/pressure/memory": true,
		"/dev/sdz":              true,
	}})
	if n := countLevel(clean, severity.Warning); n != 0 {
		t.Fatalf("expected no warnings when resources exist: %+v", clean.Findings)
	}
}

func TestDiagnoseServiceCheckDeviceResources(t *testing.T) {
	// The same probes apply to a service's checks: section (unified types).
	svc := `
name: db
service: db
checks:
  io: { type: diskio, device: sdz, util_pct: { op: ">=", value: 90 } }
`
	cfg := loadCfg(t, baseGlobal, svc)
	r := Diagnose(cfg, fakeHost{})
	if !has(r, `block device "sdz" does not exist`) {
		t.Fatalf("expected service-check diskio warning: %+v", r.Findings)
	}
}
