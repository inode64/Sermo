package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sermo/internal/assist"
	"sermo/internal/config"
)

// A storage watch that does not expand may already own the detected path, so
// the mount wizard refuses to write a second watch for it.
func TestRunWizardMountRefusesWhenAStorageWatchDoesNotExpand(t *testing.T) {
	global := writeServiceConfig(t, `
engine:
  runtime: @ROOT@/run
  state: @ROOT@/state
paths:
  services: [ @ROOT@/services ]
  watches: [ @ROOT@/mounts ]
`, map[string]string{
		"mounts/broken.yml": "name: broken\ncheck:\n  type: storage\n  path: ${missing}/backup\n  mounted: true\nmount: {}\n",
	})
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{
		Stdin:         strings.NewReader("1\ny\ny\n"),
		Stdout:        &stdout,
		Stderr:        &stderr,
		LoadConfig:    testConfigLoader(t),
		wizardEnvFunc: mountWizardEnv,
	})
	if code := app.Run(context.Background(), []string{"--config", global, "wizard", "mount"}); code != exitConfigInvalid {
		t.Fatalf("exit = %d, want %d; stdout=%s stderr=%s", code, exitConfigInvalid, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "cannot tell whether storage path /mnt/backup is already configured") || !strings.Contains(stderr.String(), "missing") {
		t.Fatalf("stderr = %q, want the refusal and the expansion error", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(global), mountsConfigDir, "mount-mnt-backup.yml")); !os.IsNotExist(err) {
		t.Fatalf("mount watch written despite the unresolved storage watch: %v", err)
	}
}

// The written file carries the whole generated watch: an NFS mount repairs
// itself through then.remount, which needs its cooldown.
func TestRunWizardMountWritesNFSRemount(t *testing.T) {
	env := func(*config.Config) assist.Env {
		return assist.Env{Mounts: func() ([]assist.MountCandidate, error) {
			return []assist.MountCandidate{{Path: "/mnt/nas", Source: "nas:/export", FSType: "nfs4"}}, nil
		}}
	}
	tmp, _ := runWizard(t, "mount", env, "1\ny\ny\n")
	cfg, err := loadTestConfig(t, filepath.Join(tmp, "sermo.yml"))
	if err != nil {
		t.Fatal(err)
	}
	watches, errs := cfg.ResolveWatches()
	if len(errs) != 0 {
		t.Fatalf("ResolveWatches() errors: %v", errs)
	}
	watch, _ := watches["mount-mnt-nas"].(map[string]any)
	then, _ := watch[config.WatchKeyThen].(map[string]any)
	if _, ok := then[config.WatchThenKeyRemount]; !ok {
		t.Fatalf("written NFS mount watch has no then.remount: %v", watch)
	}
	for _, issue := range config.Validate(cfg) {
		if strings.Contains(issue.Msg, "watches.") {
			t.Errorf("written NFS mount watch failed validation: %s", issue)
		}
	}
}

// The cleanup reads the file without expanding it, so a path with a variable
// is not proof that the mount left /etc/fstab.
func TestMountStaleFileSparesUnexpandedPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.yml")
	mustWrite(t, path, "name: host\ncheck: { type: storage, path: \"/mnt/${hostname}\", mounted: true }\nmount: {}\n")
	if got := mountStaleFile(path, map[string]bool{"/mnt/backup": true}); got.path != "" {
		t.Fatalf("mountStaleFile() = %+v, want no stale file", got)
	}
}
