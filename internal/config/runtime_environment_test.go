package config

import "testing"

func TestRuntimeEnvironmentWatches(t *testing.T) {
	const watches = `
paths:
  watches: [watches]
defaults:
  policy: { cooldown: 5m }
  variables:
    usb_type: usb
watches:
  devices:
    check: { type: "${usb_type}", device: "0480:a00c" }
  root-space:
    check: { type: storage, path: /, used_pct: { op: ">", value: 90 } }
`
	tests := []struct {
		env  RuntimeEnvironment
		skip bool
	}{
		{"", false}, {RuntimeNative, false}, {RuntimeVM, false},
		{RuntimeDocker, true}, {RuntimePodman, true}, {RuntimeLXC, true},
		{RuntimeNspawn, true}, {RuntimeContainer, true},
	}
	for _, tt := range tests {
		t.Run(string(tt.env), func(t *testing.T) {
			global := watches
			if tt.env != "" {
				global = keyRuntimeEnvironment + ": " + string(tt.env) + "\n" + watches
			}
			cfg := loadCatalog(t, map[string]string{
				"sermo.yml": global,
				"watches/disks.yml": `
name: disks
check: { type: raid }
`,
				"services/device-consumer.yml": `
name: device-consumer
service: device-consumer
checks:
  connected: { type: usb, device: "0480:a00c" }
`,
			})
			if issues := Validate(cfg); len(issues) > 0 {
				t.Fatalf("Validate() = %v", issues)
			}
			if got := cfg.Global.RuntimeEnvironment(); got != tt.env {
				t.Fatalf("RuntimeEnvironment() = %q, want %q", got, tt.env)
			}
			resolved, errs := cfg.ResolveWatches()
			if len(errs) > 0 || resolved["root-space"] == nil {
				t.Fatalf("ResolveWatches() = %v, %v", resolved, errs)
			}
			warnings := Warnings(cfg)
			for _, name := range []string{"devices", "disks"} {
				if _, present := resolved[name]; present == tt.skip {
					t.Errorf("watch %q present = %t in %q", name, present, tt.env)
				}
				if got := hasIssue(warnings, watchPath(name)+" skipped for runtime_environment"); got != tt.skip {
					t.Errorf("Warnings() = %v, unexpected result for %q in %q", warnings, name, tt.env)
				}
			}
			svc, errs := cfg.Resolve("device-consumer")
			if len(errs) > 0 || SectionMap(svc.Tree, SectionChecks)["connected"] == nil {
				t.Fatalf("service lost its hardware check: %v, %v", svc.Tree, errs)
			}
		})
	}
}

func TestRuntimeEnvironmentValidation(t *testing.T) {
	for _, value := range []string{"typo", "true", "null", "''", "[lxc]", "{type: lxc}"} {
		t.Run(value, func(t *testing.T) {
			assertValidateIssue(t, map[string]string{
				"sermo.yml": keyRuntimeEnvironment + ": " + value + "\n",
			}, keyRuntimeEnvironment+" must be one of")
		})
	}
	assertValidateIssue(t, map[string]string{
		"sermo.yml": `
runtime_environment: lxc
watches:
  devices:
    check: { type: usb }
`,
	}, "requires device (vendor:product) and/or serial_number")
}
