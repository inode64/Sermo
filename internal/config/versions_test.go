package config

import (
	"testing"
)

func TestTrimVersionSuffix(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		globs   []string
		want    string
		trimmed bool
	}{
		{name: "subcommand suffix", value: "5.3_archive", globs: []string{"_*"}, want: "5.3", trimmed: true},
		{name: "longest suffix wins", value: "5.3_log_verify", globs: []string{"_*"}, want: "5.3", trimmed: true},
		{name: "bare version untouched", value: "5.3", globs: []string{"_*"}, want: "5.3"},
		{name: "no suffix match", value: "8.332-p09", globs: []string{"_*"}, want: "8.332-p09"},
		{name: "several globs", value: "1.2-beta", globs: []string{"_*", "-*"}, want: "1.2", trimmed: true},
		{name: "would empty the value", value: "_archive", globs: []string{"_*"}, want: "_archive"},
		{name: "trims to the shortest remainder", value: "5.3", globs: []string{".3"}, want: "5", trimmed: true},
		{name: "no globs", value: "5.3_archive", want: "5.3_archive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, trimmed := trimVersionSuffix(tt.value, tt.globs)
			if got != tt.want || trimmed != tt.trimmed {
				t.Fatalf("trimVersionSuffix(%q, %v) = (%q, %v), want (%q, %v)", tt.value, tt.globs, got, trimmed, tt.want, tt.trimmed)
			}
		})
	}
}

func TestValidateVersionsCurrentFromSpecs(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/apps/java.yml": `
name: java-%i-%v
versions:
  current_from:
    - ""
    - { path: /usr/lib/jvm/static/bin/java }
    - 42
preflight:
  binary: { type: binary, path: "${binary}" }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	issues := Validate(cfg)
	mustHave(t, issues, "versions.current_from[0] must be a non-empty path string")
	mustHave(t, issues, "versions.current_from[1] must be a single string")
	mustHave(t, issues, "versions.current_from[2] must be a single string")
}

func TestValidateVersionsSuffixSpecs(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": baseGlobal,
		"catalog/apps/db.yml": `
name: db%v
versions:
  from: /usr/bin/db${version}
  suffix:
    - "_*"
    - ""
    - "*"
    - 42
preflight:
  binary: { type: binary, path: "${binary}" }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	issues := Validate(cfg)
	mustHave(t, issues, "versions.suffix[1] must be a non-empty suffix glob")
	mustHave(t, issues, `versions.suffix[2] must start with a literal separator, not a wildcard: "*" would consume the version itself`)
	mustHave(t, issues, "versions.suffix[3] must be a single string")
}

func TestInvalidVersionsDoNotDiscoverInstances(t *testing.T) {
	missing := t.TempDir() + "/${instance}.yml"
	for _, tc := range []struct {
		name, versions, want string
	}{
		{"wrong block", "false", "versions must be a mapping"},
		{"misspelled key", "{ requires: true }", "versions.requires is not supported"},
		{"mapped requirement", "{ require: { path: \"" + missing + "\" } }", "versions.require must be a path string"},
		{"empty requirement", "{ require: '' }", "versions.require must be a non-empty path string"},
		{"empty list", "{ require: [] }", "versions.require must contain at least one path"},
		{"mixed list", "{ require: [\"" + missing + "\", false] }", "versions.require[1] must be a single string"},
		{"nested list", "{ require: [[\"" + missing + "\"]] }", "versions.require[0] must be a single string"},
		{"misplaced backend", "{ from: [{ systemd: \"" + missing + "\" }] }", "versions.from[0] must be a single string"},
		{"nested suffix", "{ suffix: [['_*']] }", "versions.suffix[0] must be a single string"},
		{"quoted flag", "{ unversioned: 'true' }", "versions.unversioned must be a boolean or a mapping"},
		{"quoted override", "{ unversioned: { enabled: 'true' } }", "versions.unversioned.enabled must be true or false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global := writeConfig(t, map[string]string{
				"sermo.yml":                baseGlobal,
				"catalog/services/vpn.yml": "name: vpn-%i\nservice: vpn@${instance}\nversions: " + tc.versions + "\n",
			})
			cfg, err := loadConfig(t, global, withServiceUnits(backendSystemd, []string{"vpn@a.service"}))
			if err != nil {
				t.Fatal(err)
			}
			if _, found := cfg.CatalogServices["vpn-a"]; found {
				t.Error("discovered vpn-a from invalid template metadata")
			}
			mustHave(t, Validate(cfg), tc.want)
		})
	}
}

func TestTemplateValidatesInheritedRequirements(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.yml", "enabled: true\n")
	for _, tc := range []struct {
		name, require string
		valid         bool
	}{
		{"invalid", "true", false},
		{"second candidate", "[\"" + dir + "/missing\", \"" + dir + "/${instance}.yml\"]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global := writeConfig(t, map[string]string{
				"sermo.yml":                 baseGlobal,
				"catalog/services/base.yml": "name: base\nservice: base\nversions: { require: " + tc.require + " }\n",
				"catalog/services/vpn.yml":  "name: vpn-%i\nuses: base\nservice: vpn@${instance}\n",
			})
			cfg, err := loadConfig(t, global, withServiceUnits(backendSystemd, []string{"vpn@a.service", "vpn@b.service"}))
			if err != nil {
				t.Fatal(err)
			}
			if _, found := cfg.CatalogServices["vpn-a"]; found != tc.valid || cfg.CatalogServices["vpn-b"] != nil {
				t.Errorf("unexpected instances for require %s: %v", tc.require, cfg.CatalogServiceNames)
			}
			issues := Validate(cfg)
			if !tc.valid {
				mustHave(t, issues, "versions.require must be a path string")
			} else if len(issues) != 0 {
				t.Fatalf("valid inherited requirement rejected: %v", issues)
			}
		})
	}
}
