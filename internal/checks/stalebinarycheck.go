package checks

import (
	"context"
	"fmt"
	"strings"
	"time"

	"sermo/internal/process"
)

// StaleBinariesFunc reports a service's processes whose binary was replaced or
// removed on disk.
type StaleBinariesFunc func() []process.StaleBinary

// StaleBinaryRestartHint is the remedy for a replaced executable. Both this
// check and the process check (whose exe selector stops matching such a
// process) end with it, so the two never word the same fix differently.
const StaleBinaryRestartHint = "restart to pick up the installed version"

// StaleBinaryRemovedHint is the remedy when no file is left at the path: a
// restart would stop the daemon and find nothing to start.
const StaleBinaryRemovedHint = "reinstall the package or stop the service; a restart cannot start it"

// StaleBinaryAuxiliaryHint explains why a binary replaced only beside the
// daemon (a launcher shell, su, a helper) does not restart the service.
const StaleBinaryAuxiliaryHint = "the daemon runs the installed version, so this alone does not restart the service"

// What a stale_binary finding affects (DataKeyReplacedScope), gravest first.
const (
	// StaleScopeRemoved: a binary is no longer installed, so no restart renews it.
	StaleScopeRemoved = "removed"
	// StaleScopeDaemon: the service itself runs a replaced binary.
	StaleScopeDaemon = "daemon"
	// StaleScopeHelper: only launchers and helpers beside an up-to-date daemon.
	StaleScopeHelper = "helper"
)

// staleBinaryCheck reports processes of this service still running a binary
// that was replaced or removed on disk — a package upgrade without a restart.
// It reports state by default: OK means nothing is stale, so a rule fires on it
// with `failed:` -- `active:` evaluates to the check's OK, which is the
// opposite of the condition worth acting on.
//
// It covers the two ways the condition reaches an operator today, neither of
// which is actionable on its own: a process attributed by the init backend
// keeps running with an unusable exe and nothing is reported at all, or an
// exe selector stops matching and the service merely looks like it has no
// processes.
type staleBinaryCheck struct {
	base
	stale StaleBinariesFunc
}

func (c staleBinaryCheck) Run(_ context.Context) Result {
	start := time.Now()
	if c.stale == nil {
		return c.unavailableResult("process discovery unavailable", start)
	}
	stale := c.stale()
	// Name the replaced binaries: the path is what tells the operator which
	// package to blame and what a restart would pick up.
	paths := staleBinaryPaths(stale)
	removed, replaced := splitRemovedBinaries(stale)
	own, auxiliary := splitAuxiliaryBinaries(replaced)
	var parts []string
	if len(removed) > 0 {
		parts = append(parts, fmt.Sprintf("%d process(es) run a binary no longer installed (%s); %s",
			len(removed), strings.Join(staleBinaryPaths(removed), ", "), StaleBinaryRemovedHint))
	}
	if len(own) > 0 {
		parts = append(parts, fmt.Sprintf("%d process(es) run a replaced binary (%s); %s",
			len(own), strings.Join(staleBinaryPaths(own), ", "), StaleBinaryRestartHint))
	}
	if len(auxiliary) > 0 {
		parts = append(parts, fmt.Sprintf("%d process(es) beside the daemon run a replaced binary (%s); %s",
			len(auxiliary), strings.Join(staleBinaryPaths(auxiliary), ", "), StaleBinaryAuxiliaryHint))
	}
	message := "no replaced binaries"
	if len(parts) > 0 {
		message = strings.Join(parts, "; ")
	}

	res := c.result(len(stale) == 0, message, start)
	// A restart is the remedy only while the new version is installed: with the
	// package gone it would stop a serving daemon for good. Nor is it one when
	// only launchers and helpers beside an up-to-date daemon are stale:
	// renewing a shell would cost every client of the daemon an outage. Either
	// way the reading still alerts but drives no operation.
	res.ActionBlocked = len(removed) > 0 || (len(auxiliary) > 0 && len(own) == 0)
	res.Data = map[string]any{
		DataKeyType:  CheckTypeStaleBinary,
		DataKeyValue: float64(len(stale)),
	}
	if len(stale) > 0 {
		res.Data[DataKeyPIDs] = joinedPIDs(stale, func(stale process.StaleBinary) int { return stale.PID })
		res.Data[DataKeyPath] = strings.Join(paths, ",")
		res.Data[DataKeyReplacedScope] = staleBinaryScope(removed, own)
		setReplacedAt(res.Data, own, func(s process.StaleBinary) int64 { return s.Replaced })
	}
	return res
}

func staleBinaryScope(removed, own []process.StaleBinary) string {
	switch {
	case len(removed) > 0:
		return StaleScopeRemoved
	case len(own) > 0:
		return StaleScopeDaemon
	default:
		return StaleScopeHelper
	}
}

// setReplacedAt publishes the earliest known replacement: the service has run
// outdated files since then, whatever later upgrades replaced.
func setReplacedAt[T any](data map[string]any, items []T, nanos func(T) int64) {
	var earliest int64
	for _, item := range items {
		if at := nanos(item); at > 0 && (earliest == 0 || at < earliest) {
			earliest = at
		}
	}
	if earliest > 0 {
		data[DataKeyReplacedAt] = time.Unix(0, earliest).UTC().Format(time.RFC3339)
	}
}

func splitRemovedBinaries(stale []process.StaleBinary) (removed, replaced []process.StaleBinary) {
	for _, s := range stale {
		if s.Removed {
			removed = append(removed, s)
		} else {
			replaced = append(replaced, s)
		}
	}
	return removed, replaced
}

func splitAuxiliaryBinaries(stale []process.StaleBinary) (own, auxiliary []process.StaleBinary) {
	for _, s := range stale {
		if s.Auxiliary {
			auxiliary = append(auxiliary, s)
		} else {
			own = append(own, s)
		}
	}
	return own, auxiliary
}

func staleBinaryPaths(stale []process.StaleBinary) []string {
	return sortedUnique(stale, func(s process.StaleBinary) string { return s.Path })
}
