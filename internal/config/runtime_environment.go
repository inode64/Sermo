package config

import (
	"slices"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
)

const keyRuntimeEnvironment = "runtime_environment"

// RuntimeEnvironment identifies where Sermo itself runs.
type RuntimeEnvironment string

// Supported runtime environments. An omitted setting preserves all watches
// and lets the dashboard identify the environment from the running system.
const (
	RuntimeNative    RuntimeEnvironment = "native"
	RuntimeVM        RuntimeEnvironment = "vm"
	RuntimeDocker    RuntimeEnvironment = "docker"
	RuntimePodman    RuntimeEnvironment = "podman"
	RuntimeLXC       RuntimeEnvironment = "lxc"
	RuntimeNspawn    RuntimeEnvironment = "systemd-nspawn"
	RuntimeContainer RuntimeEnvironment = "container"
)

// RuntimeEnvironment returns the explicitly configured environment, if any.
func (g Global) RuntimeEnvironment() RuntimeEnvironment {
	value, _ := g.Raw[keyRuntimeEnvironment].(string)
	return RuntimeEnvironment(value)
}

// IsContainer reports whether this profile shares the host's kernel.
func (r RuntimeEnvironment) IsContainer() bool {
	return slices.Contains(containerRuntimeEnvironments(), string(r))
}

func containerRuntimeEnvironments() []string {
	return []string{string(RuntimeDocker), string(RuntimePodman), string(RuntimeLXC), string(RuntimeNspawn), string(RuntimeContainer)}
}

func validateRuntimeEnvironment(g Global, add addFunc) {
	if _, present := g.Raw[keyRuntimeEnvironment]; !present {
		return
	}
	env := g.RuntimeEnvironment()
	if env == RuntimeNative || env == RuntimeVM || env.IsContainer() {
		return
	}
	values := append([]string{string(RuntimeNative), string(RuntimeVM)}, containerRuntimeEnvironments()...)
	add("%s must be one of %s", keyRuntimeEnvironment, strings.Join(values, ", "))
}

// pruneHostWatches limits the container profile to standalone host watches.
// Service checks can be referenced by rules, guards and preflight.
func (r RuntimeEnvironment) pruneHostWatches(watches map[string]any) []string {
	if !r.IsContainer() {
		return nil
	}
	var skipped []string
	for name, raw := range watches {
		entry, _ := raw.(map[string]any)
		check, _ := entry[WatchKeyCheck].(map[string]any)
		switch cfgval.AsString(check[checks.CheckKeyType]) {
		case checks.CheckTypeSensors, checks.CheckTypeEDAC, checks.CheckTypeSmart,
			checks.CheckTypeHdparm, checks.CheckTypeRAID, checks.CheckTypeStorCLI,
			checks.CheckTypeSSACLI, checks.CheckTypeUSB:
			delete(watches, name)
			if !cfgval.Disabled(entry) {
				skipped = append(skipped, name)
			}
		}
	}
	return skipped
}
