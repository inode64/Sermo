package checks_test

import (
	"strings"
	"testing"

	"sermo/internal/checks"
	"sermo/internal/config"
)

// A bare check may lack required fields. Its type must still reach a field
// validator. An invalid timeout confirms validation visited every entry.
func TestBuiltinsHaveFieldValidators(t *testing.T) {
	t.Setenv(config.EnvBackendOverride, "systemd")
	entries := map[string]any{}
	for name := range checks.BuiltinCheckNames() {
		entries[name] = map[string]any{checks.CheckKeyType: name, checks.CheckKeyTimeout: "0s"}
	}
	cfg := &config.Config{
		ServiceNames: []string{"probe"},
		Services: map[string]*config.Document{
			"probe": {Name: "probe", Body: map[string]any{config.SectionChecks: entries}},
		},
	}

	visited := 0
	for _, issue := range config.Validate(cfg) {
		if strings.Contains(issue.Msg, "field validator is not registered") || strings.Contains(issue.Msg, "has unknown type") {
			t.Error(issue.Msg)
		}
		if strings.Contains(issue.Msg, `.timeout "0s"`) {
			visited++
		}
	}
	if visited == 0 || visited != len(entries) {
		t.Fatalf("validated %d of %d built-in check types", visited, len(entries))
	}
}
