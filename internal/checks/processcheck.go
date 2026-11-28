package checks

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"sermo/internal/process"
	"sermo/internal/strutil"
)

// ProcessesAnyFunc observes host-wide processes matching any of exes, the real
// user and the cmd predicate (see process.Discoverer.ObserveAnyState).
type ProcessesAnyFunc func(ctx context.Context, exes []string, user string, cmd *regexp.Regexp) process.StateObservation

// processCheck passes when the observed state of processes matching its
// exe/user/cmd selector equals the expected state. Executable and user filters
// retain the exact resolved-exe and real-UID rules.
type processCheck struct {
	base
	exes       []string
	user       string
	cmd        *regexp.Regexp
	expect     string
	observeAny ProcessesAnyFunc
	// stale reports the service's processes whose binary was replaced on disk.
	// It names every replaced executable a daemon health reading reports, and
	// tells an upgrade from an uninstall.
	stale StaleBinariesFunc
	// replacedAny does the same for a process the service does not attribute,
	// which a watch can name without owning.
	replacedAny func(exes []string, user string) []string
}

func (c processCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start
	if c.observeAny == nil {
		return c.unavailableResult("process discovery unavailable", start)
	}
	observed := c.observeAny(ctx, c.exes, c.user, c.cmd)
	state := observed.State
	if err := ctx.Err(); err != nil {
		return c.unavailableResult("process observation: "+err.Error(), start)
	}
	if state == process.StateUnknown {
		// Neither presence nor absence is proven; a guard on this check must
		// deny rather than read the gap as the process being gone.
		return c.unavailableResult(fmt.Sprintf("state unknown (want %s): process table, exe or cmd unreadable, or user %q unresolved", c.expect, c.user), start)
	}
	ok := state == c.expect
	label := state
	if observed.Replaced != "" {
		label += " on a replaced binary"
	}
	message := fmt.Sprintf("state %s (want %s)", label, c.expect)
	if state == process.StateRunning {
		// "state running" alone, on a guard that waits for absence, left the
		// operator hunting for the process that held it.
		message += ": " + describeLiveMatch(observed)
	}
	if observed.Replaced != "" && c.expect == process.StateRunning && !c.condition && !VerdictlessMode(c.reports) {
		return c.replacedDaemonResult(observed, message, start)
	}
	if observed.Replaced != "" {
		// A state sensor or condition asks only whether the process is there
		// (a backup guard), and it is.
		message += "; " + observed.Replaced + " was replaced on disk"
	}
	res := c.result(ok, message, start)
	if !ok && c.expect == process.StateRunning && !c.severity.Valid() {
		// The daemon is proven gone (absent) or dead (zombie).
		res.Severity = serviceDownSeverity
	}
	return res
}

// replacedDaemonResult reads a health check whose daemon is serving from a binary
// replaced on disk as the stale-binary check does: a verdictless state that says
// why, keeps rules keyed on this check firing (a restart picks up the installed
// version), and books no outage in health or SLA accounting for a service that
// is serving. A passing reading would hide the pending restart; a bare failure
// sent the operator after a process that was there all along.
func (c processCheck) replacedDaemonResult(observed process.StateObservation, message string, start time.Time) Result {
	replaced, removed := c.replacedBinaries()
	if replaced == "" {
		replaced = observed.Replaced
	}
	if removed {
		message += fmt.Sprintf("; %s is no longer installed; %s", replaced, StaleBinaryRemovedHint)
	} else {
		message += fmt.Sprintf("; %s was replaced on disk; %s", replaced, StaleBinaryRestartHint)
	}
	res := c.result(false, message, start)
	res.Reports = ReportsState
	res.Data = map[string]any{DataKeyReplacedBinaries: replaced}
	// Nothing installed to start: a rule keyed on this reading still alerts,
	// but no restart may act on it.
	res.ActionBlocked = removed
	return res
}

// replacedBinaries names this service's replaced executables that one of this
// check's selectors would have matched, or "" when none apply. removed reports
// that every one of them was uninstalled rather than upgraded.
func (c processCheck) replacedBinaries() (paths string, removed bool) {
	var matched []string
	removed = true
	if c.stale != nil {
		for _, s := range c.stale() {
			if slices.Contains(c.exes, s.Path) {
				matched = append(matched, s.Path)
				removed = removed && s.Removed
			}
		}
	}
	if len(matched) == 0 && c.replacedAny != nil {
		matched = c.replacedAny(c.exes, c.user)
		removed = false
	}
	if len(matched) == 0 {
		return "", false
	}
	return strings.Join(strutil.Unique(matched), ", "), removed
}

// describeLiveMatch names the oldest matching process by PID, parent PID and
// program.
func describeLiveMatch(observed process.StateObservation) string {
	text := fmt.Sprintf("pid %d (ppid %d)", observed.PID, observed.PPID)
	if observed.Program != "" {
		text += " " + observed.Program
	}
	return text
}
