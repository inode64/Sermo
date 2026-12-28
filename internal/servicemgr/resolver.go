package servicemgr

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sermo/internal/execx"
)

// UnitResolver resolves a service to the concrete unit name the active backend
// knows, trying the per-backend candidate names in order.
type UnitResolver struct {
	Runner  execx.Runner
	Probe   Probe
	Manager Manager
	Timeout time.Duration
}

// NewUnitResolver returns a resolver backed by the real host.
func NewUnitResolver() UnitResolver {
	return UnitResolver{Runner: execx.CommandRunner{}, Probe: OSProbe{}, Timeout: defaultDetectTimeout}
}

// Resolve picks the first candidate the backend actually knows, normalizing
// systemd unit names. With trust=true (a scalar/shorthand service)
// the first candidate is returned as-is when none can be probed, so units the
// probe cannot surface (e.g. sysv-generated) are not wrongly rejected. With
// trust=false (an explicit per-init list) it requires a match and otherwise
// fails; an empty candidate list means the service is not available on backend.
func (r UnitResolver) Resolve(ctx context.Context, backend Backend, candidates []string, trust bool) (string, error) {
	runner := execx.RunnerOrDefault(r.Runner)
	probe := r.Probe
	if probe == nil {
		probe = OSProbe{}
	}

	var tried []string
	var known []string
	seenUnits := map[string]struct{}{}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		var path string
		if backend == BackendOpenRC {
			var ok bool
			if path, ok = openRCUnitPath(openRCInitDir, candidate); !ok {
				return "", invalidOpenRCUnit(candidate)
			}
		}
		unit := NormalizeUnit(backend, candidate)
		if _, ok := seenUnits[unit]; ok {
			continue
		}
		seenUnits[unit] = struct{}{}
		tried = append(tried, unit)
		if name, ok := r.knows(ctx, backend, unit, path, runner, probe); ok && !slices.Contains(known, name) {
			known = append(known, name)
		}
	}
	if active := r.activeKnownUnit(ctx, known); active != "" {
		return active, nil
	}
	if len(known) > 0 {
		return known[0], nil
	}

	if trust && len(tried) > 0 {
		return tried[0], nil
	}
	if len(tried) == 0 {
		return "", fmt.Errorf("service is not available on %s", backend)
	}
	return "", fmt.Errorf("no unit resolved on %s; tried: %s", backend, strings.Join(tried, ", "))
}

// knows reports whether the backend recognizes a candidate, and the name it
// gives that unit: systemd via `systemctl cat`, OpenRC via the presence of the
// init script.
func (r UnitResolver) knows(ctx context.Context, backend Backend, unit, path string, runner execx.Runner, probe Probe) (string, bool) {
	switch backend {
	case BackendSystemd:
		res, err := execx.Run(ctx, runner, r.timeout(), cmdSystemctl, systemctlCmdCat, commandArgTerminator, unit)
		if res.ExitCode == execx.ExitCodeRunFailure {
			// A PID 1 busy with a daemon-reload or a boot does not answer in
			// time, which says nothing about the unit. Read as "unknown", it
			// would leave the service on its first candidate until a reload.
			return unit, systemdUnitFileExists(probe, unit)
		}
		return systemdUnitID(res.Stdout, unit), err == nil && res.ExitCode == execx.ExitCodeSuccess
	case BackendOpenRC:
		return unit, probe.PathExists(path)
	default:
		return unit, false
	}
}

// systemdUnitID returns the name systemd runs unit under, from what `systemctl
// cat` printed for it. An alias (Debian's sshd.service is ssh.service) names no
// control group, so a service kept under it would disown its own processes.
// systemd takes the name from the file it loads, whose path heads the output,
// and puts the instance back when that file is a template.
func systemdUnitID(out, unit string) string {
	for line := range strings.Lines(out) {
		file, ok := strings.CutPrefix(strings.TrimSpace(line), "# /")
		if !ok {
			continue
		}
		name, suffix := filepath.Base(file), filepath.Ext(unit)
		if filepath.Ext(name) != suffix {
			return unit // only drop-ins: the unit has no file of its own
		}
		template, instantiated := strings.CutSuffix(name, "@"+suffix)
		if !instantiated {
			return name
		}
		_, instance, ok := strings.Cut(unit, "@")
		if !ok {
			return unit // an alias of one instance: the file does not say which
		}
		return template + "@" + instance
	}
	return unit
}

// systemdUnitFileExists looks for the file of a unit, or of its template when it
// is an instance, where packages, administrators and generators leave them.
func systemdUnitFileExists(probe Probe, unit string) bool {
	files := []string{unit}
	if name, _, ok := strings.Cut(unit, "@"); ok {
		files = append(files, name+"@"+filepath.Ext(unit))
	}
	for _, dir := range []string{
		"/etc/systemd/system", systemdRuntimeDir, "/run/systemd/generator",
		// The units that systemd generates from SysV init scripts.
		"/run/systemd/generator.late",
		"/usr/local/lib/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system",
	} {
		for _, file := range files {
			if probe.PathExists(filepath.Join(dir, file)) {
				return true
			}
		}
	}
	return false
}

// activeKnownUnit breaks a tie between known candidates. A lone known unit is
// the answer whatever its state, so querying the backend for it is skipped.
func (r UnitResolver) activeKnownUnit(ctx context.Context, units []string) string {
	if r.Manager == nil || len(units) < 2 {
		return ""
	}
	for _, unit := range units {
		status, err := r.Manager.Status(ctx, unit)
		if err == nil && status.Status == StatusActive {
			return unit
		}
	}
	return ""
}

func (r UnitResolver) timeout() time.Duration {
	if r.Timeout <= 0 {
		return defaultDetectTimeout
	}
	return r.Timeout
}
