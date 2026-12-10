package mcpaccess

import (
	"slices"
	"strings"
	"testing"
)

func TestLevelsParseInOrder(t *testing.T) {
	for want, name := range Names() {
		level, ok := ParseLevel(name)
		if !ok || int(level) != want || level.String() != name {
			t.Errorf("ParseLevel(%q) = %v, %v; want level %d named %q", name, level, ok, want, name)
		}
	}
	for _, name := range []string{"", "Admin", "root", "write "} {
		if _, ok := ParseLevel(name); ok {
			t.Errorf("ParseLevel(%q) accepted an unknown level", name)
		}
	}
	if got := Level(9).String(); got != "level(9)" {
		t.Errorf("Level(9).String() = %q", got)
	}
}

func TestValidClientName(t *testing.T) {
	for _, name := range []string{"oncall", "a", "helpdesk-2", "team.ops_1", strings.Repeat("x", maxClientName)} {
		if !ValidClientName(name) {
			t.Errorf("ValidClientName(%q) = false", name)
		}
	}
	for _, name := range []string{"", "-oncall", ".ops", "_x", "OnCall", "on call", "ops/1", "ops;id", strings.Repeat("x", maxClientName+1)} {
		if ValidClientName(name) {
			t.Errorf("ValidClientName(%q) = true", name)
		}
	}
}

// Without the block, or without access in it, MCP offers nothing: access to a
// supervisor that restarts services is granted, never assumed.
func TestFromConfigDefaultsToNone(t *testing.T) {
	for _, raw := range []any{nil, map[string]any{}, map[string]any{KeyRedact: []any{"x"}}} {
		policy := FromConfig(raw)
		if policy.Access != None || policy.MaxOutput != DefaultMaxOutput {
			t.Errorf("FromConfig(%v) = %+v, want access none and the default output bound", raw, policy)
		}
		if policy.Level("") != None {
			t.Errorf("FromConfig(%v).Level(\"\") = %v", raw, policy.Level(""))
		}
	}
}

func TestFromConfigReadsTheBlock(t *testing.T) {
	policy := FromConfig(map[string]any{
		KeyAccess: "read",
		KeyClients: map[string]any{
			"oncall": map[string]any{KeyAccess: "admin"},
			"audit":  map[string]any{KeyAccess: "backup"},
		},
		KeyRedact:    []any{"s3cret", "token-1"},
		KeyMaxOutput: "64K",
	})
	for client, want := range map[string]Level{"": Read, "oncall": Admin, "audit": Backup, "unknown": None} {
		if got := policy.Level(client); got != want {
			t.Errorf("Level(%q) = %v, want %v", client, got, want)
		}
	}
	if !policy.Names("oncall") || policy.Names("unknown") || policy.Names("") {
		t.Errorf("Names() does not match the clients block: %v", policy.Clients)
	}
	if !slices.Equal(policy.Redact, []string{"s3cret", "token-1"}) || policy.MaxOutput != 64<<10 {
		t.Errorf("FromConfig() = %+v", policy)
	}
}

func TestCheckAcceptsAValidBlock(t *testing.T) {
	issues := Check("mcp", map[string]any{
		KeyAccess:    "none",
		KeyClients:   map[string]any{"oncall": map[string]any{KeyAccess: "write"}},
		KeyRedact:    []any{"s3cret"},
		KeyMaxOutput: "1M",
	})
	if len(issues) != 0 {
		t.Fatalf("Check() = %q, want no issue", issues)
	}
}

func TestCheckReportsEveryProblem(t *testing.T) {
	for _, tc := range []struct {
		raw  any
		name string
		want []string
	}{
		{name: "not a mapping", raw: "admin", want: []string{"mcp must be a mapping"}},
		{name: "unknown key", raw: map[string]any{"listen": ":9000"}, want: []string{"mcp.listen is not supported"}},
		{name: "unknown level", raw: map[string]any{KeyAccess: "root"}, want: []string{`mcp.access "root" must be one of none, read, backup, write, admin`}},
		{name: "clients not a mapping", raw: map[string]any{KeyClients: []any{"oncall"}}, want: []string{"mcp.clients must be a mapping of client names"}},
		{
			name: "bad client name",
			raw:  map[string]any{KeyClients: map[string]any{"On Call": map[string]any{KeyAccess: "read"}}},
			want: []string{"mcp.clients.On Call: a client name uses lowercase letters, digits, dots, dashes and underscores, up to 64"},
		},
		{name: "client not a mapping", raw: map[string]any{KeyClients: map[string]any{"oncall": "admin"}}, want: []string{"mcp.clients.oncall must be a mapping"}},
		{
			name: "client without access",
			raw:  map[string]any{KeyClients: map[string]any{"oncall": map[string]any{"redact": []any{"x"}}}},
			want: []string{"mcp.clients.oncall.redact is not supported", "mcp.clients.oncall.access is required"},
		},
		{
			name: "client with an unknown level",
			raw:  map[string]any{KeyClients: map[string]any{"oncall": map[string]any{KeyAccess: "all"}}},
			want: []string{`mcp.clients.oncall.access "all" must be one of none, read, backup, write, admin`},
		},
		{name: "redact not a list", raw: map[string]any{KeyRedact: "s3cret"}, want: []string{"mcp.redact must be a list of non-empty strings"}},
		{name: "redact with an empty string", raw: map[string]any{KeyRedact: []any{"s3cret", ""}}, want: []string{"mcp.redact must be a list of non-empty strings"}},
		{name: "output bound too small", raw: map[string]any{KeyMaxOutput: "1K"}, want: []string{`mcp.max_output "1K" must be a size from 16K to 4M`}},
		{name: "output bound too large", raw: map[string]any{KeyMaxOutput: "1G"}, want: []string{`mcp.max_output "1G" must be a size from 16K to 4M`}},
		{name: "output bound not a size", raw: map[string]any{KeyMaxOutput: "lots"}, want: []string{`mcp.max_output "lots" must be a size from 16K to 4M`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Check("mcp", tc.raw); !slices.Equal(got, tc.want) {
				t.Errorf("Check() = %q, want %q", got, tc.want)
			}
		})
	}
}
