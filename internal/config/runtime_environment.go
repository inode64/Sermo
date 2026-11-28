package config

import (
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
	switch r {
	case RuntimeDocker, RuntimePodman, RuntimeLXC, RuntimeNspawn, RuntimeContainer:
		return true
	default:
		return false
	}
}

func validateRuntimeEnvironment(g Global, add addFunc) {
	if _, present := g.Raw[keyRuntimeEnvironment]; !present {
		return
	}
	env := g.RuntimeEnvironment()
	if env == RuntimeNative || env == RuntimeVM || env.IsContainer() {
		return
	}
	add("%s must be one of %s, %s, %s, %s, %s, %s, %s", keyRuntimeEnvironment,
		RuntimeNative, RuntimeVM, RuntimeDocker, RuntimePodman, RuntimeLXC, RuntimeNspawn, RuntimeContainer)
}

// skipHostWatch limits the container profile to standalone host watches.
// Service checks can be referenced by rules, guards and preflight.
func (r RuntimeEnvironment) skipHostWatch(entry map[string]any) bool {
	if !r.IsContainer() {
		return false
	}
	check, _ := entry[WatchKeyCheck].(map[string]any)
	switch cfgval.AsString(check[checks.CheckKeyType]) {
	case checks.CheckTypeSensors, checks.CheckTypeEDAC, checks.CheckTypeSmart,
		checks.CheckTypeHdparm, checks.CheckTypeRAID, checks.CheckTypeStorCLI,
		checks.CheckTypeSSACLI, checks.CheckTypeUSB:
		return true
	default:
		return false
	}
}
