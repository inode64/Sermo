package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/mountctl"
	"sermo/internal/state"
)

func writeMountConfig(t *testing.T) string {
	t.Helper()
	global := writeServiceConfig(t, `
engine:
  runtime: @ROOT@/run
  state: @ROOT@/state
paths:
  services: [ @ROOT@/services ]
  watches: [ @ROOT@/mounts ]

defaults:
  policy:
    cooldown: 5m
`, map[string]string{
		"mounts/backup.yml": `
name: mount-backup
check:
  type: storage
  path: /mnt/backup
  mounted: true
mount: {}
`,
	})
	return global
}

func mountApp(t *testing.T, mounted *bool, out *bytes.Buffer) App {
	t.Helper()
	return hermeticApp(t, App{
		LoadConfig: testConfigLoader(t),
		Env:        func(string) string { return "" },
		Stdout:     out,
		Stderr:     &bytes.Buffer{},
		MountController: func(cfg *config.Config) mountctl.Controller {
			runner := &fakeMountRunner{mounted: mounted}
			return mountctl.Controller{
				Runtime: cfg.Global.RuntimeDir(),
				Runner:  runner,
				Mounts: func() ([]checks.Mount, error) {
					if *mounted {
						return []checks.Mount{{MountPoint: "/mnt/backup"}}, nil
					}
					return nil, nil
				},
				InFstab: func(path string) (bool, error) { return path == "/mnt/backup", nil },
			}
		},
	})
}

type fakeMountRunner struct{ mounted *bool }

func (r *fakeMountRunner) Run(_ context.Context, name string, args ...string) (execx.Result, error) {
	switch name {
	case mountctl.ActionMount:
		if len(args) == 1 && args[0] == "/mnt/backup" {
			*r.mounted = true
		}
	case mountctl.ActionUmount:
		if len(args) == 1 && args[0] == "/mnt/backup" {
			*r.mounted = false
		}
	}
	return execx.Result{}, nil
}

// With no configured mounts, `mount list --json` is an empty array, not null.
func TestMountListJSONEmpty(t *testing.T) {
	global := writeServiceConfig(t, servicesDirGlobal, nil)
	var out bytes.Buffer
	mounted := false
	app := mountApp(t, &mounted, &out)
	if code := app.Run(context.Background(), []string{"--config", global, "--json", "mount", "list"}); code != exitSuccess {
		t.Fatalf("exit = %d", code)
	}
	if got := strings.TrimSpace(out.String()); got != "[]" {
		t.Fatalf("mount list --json = %q, want []", got)
	}
}

// mountListConfig declares two mounts, and a third whose path does not resolve
// when broken is set.
func mountListConfig(t *testing.T, broken bool) string {
	t.Helper()
	files := map[string]string{
		"mounts/a.yml": "name: mount-a\ncheck:\n  type: storage\n  path: /mnt/a\n  mounted: true\nmount: {}\n",
		"mounts/b.yml": "name: mount-b\ncheck:\n  type: storage\n  path: /mnt/b\n  mounted: true\nmount: {}\n",
	}
	if broken {
		files["mounts/c.yml"] = "name: mount-c\ncheck:\n  type: storage\n  path: ${missing}\n  mounted: true\nmount: {}\n"
	}
	return writeServiceConfig(t, `
engine:
  runtime: @ROOT@/run
  state: @ROOT@/state
paths:
  services: [ @ROOT@/services ]
  watches: [ @ROOT@/mounts ]

defaults:
  policy:
    cooldown: 5m
`, files)
}

// A mount whose state cannot be read must not read as an absent one, and must not
// take the others with it, in text or in --json.
func TestMountListReportsAnUnreadableMount(t *testing.T) {
	global := mountListConfig(t, false)
	stateDir := filepath.Join(filepath.Dir(global), "run", "mounts", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(stateDir, "mount-a.json"), "{not json")

	var stdout, stderr bytes.Buffer
	mounted := false
	app := mountApp(t, &mounted, &stdout)
	app.Stderr = &stderr
	if code := app.Run(context.Background(), []string{"--config", global, "mount", "list"}); code != exitRuntimeError {
		t.Fatalf("exit = %d, want %d", code, exitRuntimeError)
	}
	if !strings.Contains(stdout.String(), "mount-b path=/mnt/b") || strings.Contains(stdout.String(), "mount-a") {
		t.Fatalf("stdout = %q, want only the readable mount", stdout.String())
	}
	if !strings.Contains(stderr.String(), "mount mount-a: ") {
		t.Fatalf("stderr = %q, want the unreadable mount named", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"--config", global, "--json", "mount", "list"}); code != exitRuntimeError {
		t.Fatalf("--json exit = %d, want %d", code, exitRuntimeError)
	}
	var listed []mountctl.Status
	if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil {
		t.Fatalf("--json stdout %q: %v", stdout.String(), err)
	}
	if len(listed) != 1 || listed[0].Name != "mount-b" || !strings.Contains(stderr.String(), "mount mount-a: ") {
		t.Fatalf("--json listed %+v, stderr = %q", listed, stderr.String())
	}
}

func TestMountListNeverClaimsNoMountsAfterAFailure(t *testing.T) {
	global := mountListConfig(t, false)
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{
		LoadConfig: testConfigLoader(t), Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr,
		MountController: func(*config.Config) mountctl.Controller {
			return mountctl.Controller{
				Runtime: t.TempDir(),
				Mounts:  func() ([]checks.Mount, error) { return nil, errors.New("mount table unreadable") },
			}
		},
	})
	if code := app.Run(context.Background(), []string{"--config", global, "mount", "list"}); code != exitRuntimeError {
		t.Fatalf("exit = %d, want %d", code, exitRuntimeError)
	}
	if strings.Contains(stdout.String(), "no configured mounts") {
		t.Fatalf("stdout = %q, want no claim that nothing is configured", stdout.String())
	}
	if !strings.Contains(stderr.String(), "mount table unreadable") {
		t.Fatalf("stderr = %q, want the failure", stderr.String())
	}
}

// A watch that does not resolve is a configuration fault, and the mounts that do
// resolve still list.
func TestMountListReportsAWatchThatDoesNotResolve(t *testing.T) {
	global := mountListConfig(t, true)
	var stdout, stderr bytes.Buffer
	mounted := false
	app := mountApp(t, &mounted, &stdout)
	app.Stderr = &stderr
	if code := app.Run(context.Background(), []string{"--config", global, "mount", "list"}); code != exitConfigInvalid {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q, want %d", code, stdout.String(), stderr.String(), exitConfigInvalid)
	}
	if !strings.Contains(stdout.String(), "mount-a path=/mnt/a") || !strings.Contains(stdout.String(), "mount-b path=/mnt/b") {
		t.Fatalf("stdout = %q, want the mounts that resolve", stdout.String())
	}
	if !strings.Contains(stderr.String(), "missing") {
		t.Fatalf("stderr = %q, want the resolution error", stderr.String())
	}
}

// A watch that does not expand must not turn a path into an ephemeral mount:
// that spec has its own refcount and lock, so a umount by path would unmount a
// configured mount that other holders still use.
func TestMountByPathFailsClosedWhenAWatchDoesNotExpand(t *testing.T) {
	global := mountListConfig(t, true)
	for _, target := range []string{"/mnt/a", "/mnt/elsewhere"} {
		for _, command := range []string{"mount", "umount"} {
			var stdout, stderr bytes.Buffer
			mounted := false
			app := mountApp(t, &mounted, &stdout)
			app.Stderr = &stderr
			if code := app.Run(context.Background(), []string{"--config", global, command, target}); code != exitConfigInvalid {
				t.Fatalf("%s %s exit = %d, want %d; stdout=%q stderr=%q", command, target, code, exitConfigInvalid, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), "missing") {
				t.Fatalf("%s %s stderr = %q, want the expansion error", command, target, stderr.String())
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(global), "run", "mounts")); !os.IsNotExist(err) {
				t.Fatalf("%s %s touched mount state: %v", command, target, err)
			}
		}
	}
}

func TestMountCommandByName(t *testing.T) {
	global := writeMountConfig(t)
	mounted := false
	var out bytes.Buffer
	app := mountApp(t, &mounted, &out)

	code := app.Run(context.Background(), []string{"--config", global, "mount", "mount-backup"})
	if code != exitSuccess {
		t.Fatalf("Run exit = %d, want success", code)
	}
	if !strings.Contains(out.String(), "mount-backup: mounted") {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestMountControllerUsesMountDefaultTimeoutUnlessFlagSet(t *testing.T) {
	global := writeMountConfig(t)
	cfg, err := loadTestConfig(t, global)
	if err != nil {
		t.Fatal(err)
	}
	app := hermeticApp(t, App{Runner: execx.CommandRunner{}})

	ctrl := app.mountController(cfg, options{timeout: time.Hour})
	if ctrl.CommandTimeout != 0 {
		t.Fatalf("CommandTimeout without explicit flag = %s, want mountctl default", ctrl.CommandTimeout)
	}

	ctrl = app.mountController(cfg, options{timeout: 5 * time.Second, timeoutSet: true})
	if ctrl.CommandTimeout != 5*time.Second {
		t.Fatalf("CommandTimeout with explicit flag = %s, want 5s", ctrl.CommandTimeout)
	}
}

func TestConfiguredMountSpecPreservesFailureExitCodes(t *testing.T) {
	cfg := &config.Config{Global: config.Global{Raw: map[string]any{
		"watches": map[string]any{
			"observed-only": map[string]any{
				"check": map[string]any{"type": "storage", "path": "/mnt/observed"},
			},
		},
	}}}
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{Stdout: &stdout, Stderr: &stderr})

	if _, code := app.configuredMountSpec(options{}, cfg, "observed-only"); code != exitRuntimeError {
		t.Fatalf("storage without mount exit = %d, want %d", code, exitRuntimeError)
	}
	if got := stderr.String(); !strings.Contains(got, `storage watch "observed-only" has no mount block`) {
		t.Fatalf("storage without mount stderr = %q", got)
	}

	stderr.Reset()
	if _, code := app.configuredMountSpec(options{}, cfg, "unknown"); code != exitConfigInvalid {
		t.Fatalf("unknown storage exit = %d, want %d", code, exitConfigInvalid)
	}
}

func TestMountStatusByPathUsesConfiguredMount(t *testing.T) {
	global := writeMountConfig(t)
	mounted := true
	var out bytes.Buffer
	app := mountApp(t, &mounted, &out)

	code := app.Run(context.Background(), []string{"--config", global, "mount", "status", "/mnt/backup"})
	if code != exitSuccess {
		t.Fatalf("Run exit = %d, want success", code)
	}
	if got := out.String(); !strings.Contains(got, "name: mount-backup") || !strings.Contains(got, "mounted: true") {
		t.Fatalf("stdout = %q", got)
	} else if strings.Contains(got, "source:") {
		t.Fatalf("stdout should not expose mount source: %q", got)
	}
}

func TestUmountRootIsRejected(t *testing.T) {
	global := writeMountConfig(t)
	mounted := true
	var out bytes.Buffer
	app := mountApp(t, &mounted, &out)

	code := app.Run(context.Background(), []string{"--config", global, "umount", "/"})
	if code != exitRuntimeError {
		t.Fatalf("umount / exit = %d, want runtime error", code)
	}
	if got := out.String(); !strings.Contains(got, "root filesystem cannot be unmounted") {
		t.Fatalf("stdout = %q, want root protection message", got)
	}
	if !mounted {
		t.Fatal("umount / changed mounted state")
	}
}

func TestUmountCommandPausesStorageWatch(t *testing.T) {
	global := writeMountConfig(t)
	root := filepath.Dir(global)
	mounted := true
	var out bytes.Buffer
	app := mountApp(t, &mounted, &out)

	code := app.Run(context.Background(), []string{"--config", global, "umount", "mount-backup"})
	if code != exitSuccess {
		t.Fatalf("umount exit = %d, want success", code)
	}
	store, err := state.OpenContextWith(context.Background(), filepath.Join(root, "state", state.Filename), state.Options{})
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	rec, found, err := store.MonitorState("watch:mount-backup")
	if err != nil || !found || rec.Active || rec.Source != state.SourceCLIMountUmount {
		t.Fatalf("state after umount = %+v found=%v err=%v", rec, found, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close state: %v", err)
	}

	out.Reset()
	code = app.Run(context.Background(), []string{"--config", global, "mount", "mount-backup"})
	if code != exitSuccess {
		t.Fatalf("mount exit = %d, want success", code)
	}
	store, err = state.OpenContextWith(context.Background(), filepath.Join(root, "state", state.Filename), state.Options{})
	if err != nil {
		t.Fatalf("reopen state: %v", err)
	}
	defer store.Close()
	rec, found, err = store.MonitorState("watch:mount-backup")
	if err != nil || !found || !rec.Active || rec.Source != state.SourceCLI {
		t.Fatalf("state after mount = %+v found=%v err=%v", rec, found, err)
	}
}

// Two holders mounted the storage; the first umount only releases one
// reference and the filesystem stays mounted, so its storage watch keeps being
// monitored.
func TestUmountThatOnlyReleasesAReferenceKeepsStorageWatchMonitored(t *testing.T) {
	global := writeMountConfig(t)
	root := filepath.Dir(global)
	mounted := false
	var out bytes.Buffer
	app := mountApp(t, &mounted, &out)
	ctx := context.Background()

	for range 2 {
		if code := app.Run(ctx, []string{"--config", global, "mount", "mount-backup"}); code != exitSuccess {
			t.Fatalf("mount exit = %d", code)
		}
	}
	out.Reset()
	if code := app.Run(ctx, []string{"--config", global, "umount", "mount-backup"}); code != exitSuccess {
		t.Fatalf("umount exit = %d", code)
	}
	if !mounted || !strings.Contains(out.String(), "refcount=1") {
		t.Fatalf("mounted=%v out=%q, want still mounted with refcount=1", mounted, out.String())
	}
	store, err := state.OpenContextWith(ctx, filepath.Join(root, "state", state.Filename), state.Options{})
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	defer store.Close()
	rec, found, err := store.MonitorState("watch:mount-backup")
	if err != nil {
		t.Fatal(err)
	}
	if found && !rec.Active {
		t.Fatalf("storage watch paused (source=%s) while the mount is still held: %q", rec.Source, out.String())
	}
}
