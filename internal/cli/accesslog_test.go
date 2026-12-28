package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sermo/internal/config"
)

// The command has already run: an audit record that cannot be written must
// reach the operator, who otherwise trusts a log with gaps.
func TestRecordAccessWarnsWhenTheRecordIsLost(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, path, want string }{
		{"written", filepath.Join(t.TempDir(), "access.log"), ""},
		{"cannot open", filepath.Join(file, "access.log"), "warning: record the command in engine.access: create log directory for"},
		{"disk full", "/dev/full", "warning: record the command in engine.access: append log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			a := App{Stderr: &stderr, Env: func(string) string { return "ops" }}
			cfg := &config.Config{Global: config.Global{Raw: map[string]any{config.SectionEngine: map[string]any{config.EngineKeyAccess: tc.path}}}}
			a.recordAccess(cfg, accessCommandLockAcquire, "web", accessStatusOK, "")
			if got := stderr.String(); (got == "") != (tc.want == "") || !strings.HasPrefix(got, tc.want) {
				t.Fatalf("stderr = %q, want %q", got, tc.want)
			}
		})
	}
}
