package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
