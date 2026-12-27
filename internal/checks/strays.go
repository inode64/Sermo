package checks

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/process"
	"sermo/internal/strutil"
)

// StraysFunc reports a service's stray processes: the members of its init unit's
// control group that no configured selector claims and that no longer hang off
// the unit's principal process.
type StraysFunc func() []process.Process

// strayHint is what happens to an accumulating stray and how to keep one on
// purpose. Every message of the check ends with it, so they never word the same
// remedy differently.
const strayHint = "a stop or restart terminates them unless the service sets " +
	process.SectionStopPolicy + "." + process.StopPolicyKeyKeepChildren

// straysCheck reports processes the init backend attributes to this service that
// nothing in its configuration accounts for. It reports state by default, and its
// OK always means "healthy": a rule acts on it with `failed:`.
//
// Both thresholds are bounds above which the check fails, so that polarity holds
// in every form — the shape `clock.max_offset` and `firewall_rules.min_rules`
// already use. A level predicate (`count: {op, value}`) would have inverted it for
// a configured instance while the injected one kept `failed:`, which is exactly the
// confusion that once made the generated stale-binary rule fire on healthy hosts.
//
//   - max: fail above this many strays. The default 0 is the useful one — a stray
//     is unexplained by definition — and a service that legitimately parks
//     processes in its cgroup can raise the floor instead of going blind.
//   - maxIncrease over window: fail when the count grew by more than this within a
//     wall-clock span. This is growth over a window rather than a per-cycle delta
//     on purpose: an edge sensor that is true for one cycle cannot survive a rule's
//     `for:` window, and a per-check `interval:` would smear the delta across
//     reused cycles. Growth stays true for the whole window, so it composes.
type straysCheck struct {
	base
	strays StraysFunc
	max    float64
	// hasMax records an explicit max. Alone, the default 0 applies; alongside
	// max_increase only an explicit max also bounds the count, otherwise a
	// growth-only instance would fail on any stray at all.
	hasMax      bool
	maxIncrease float64
	window      time.Duration
	clock       func() time.Time
	state       *counterWindow
}

func (c straysCheck) Run(_ context.Context) Result {
	start := time.Now()
	if c.strays == nil {
		return c.unavailableResult("process discovery unavailable", start)
	}
	strays := process.Strays(c.strays())
	// Name the executables: the count alone says something accumulated, the names
	// say what, which is the difference between an alert and a diagnosis.
	exes := sortedUnique(strays, strayExecutable)
	if c.maxIncrease > 0 {
		return c.growthResult(strays, exes, start)
	}

	ok := float64(len(strays)) <= c.max
	res := c.result(ok, c.levelMessage(len(strays), exes), start)
	res.Data = straysData(strays, exes, c.max)
	res.Data[DataKeyValue] = float64(len(strays))
	return res
}

// growthResult applies the sliding-window growth bound. The baseline is the oldest
// sample still inside the window, so a count that rose and settled stops failing
// once the window has moved past the rise.
func (c straysCheck) growthResult(strays []process.Process, exes []string, start time.Time) Result {
	rise, covered := c.state.advance(windowClock(c.clock)(), len(strays), c.window)
	// A count can legitimately fall — an operator reaped, or the init cleaned the
	// cgroup — so only a rise is a growth.
	growth := max(rise, 0)
	ok := float64(growth) <= c.maxIncrease
	span := covered.Round(time.Second)

	message := fmt.Sprintf("%d stray process(es), %+d in %s (max_increase %s)",
		len(strays), growth, span, formatThreshold(c.maxIncrease))
	switch {
	case !ok:
		message = fmt.Sprintf("stray processes grew by %d in %s (max_increase %s): %d now (%s); %s",
			growth, span, formatThreshold(c.maxIncrease), len(strays), strings.Join(exes, ", "), strayHint)
	case c.hasMax && float64(len(strays)) > c.max:
		// Both bounds fail the check: a large but stable leak has no growth.
		ok = false
		message = fmt.Sprintf("%d stray process(es) above max %s, %+d in %s (%s); %s",
			len(strays), formatThreshold(c.max), growth, span, strings.Join(exes, ", "), strayHint)
	}

	res := c.result(ok, message, start)
	res.Data = straysData(strays, exes, c.maxIncrease)
	res.Data[DataKeyBaselineCount] = len(strays) - rise
	res.Data[DataKeyGrowthCount] = growth
	res.Data[DataKeyWindow] = c.window.String()
	res.Data[DataKeyValue] = float64(growth)
	return res
}

func (c straysCheck) levelMessage(count int, exes []string) string {
	if count == 0 {
		return "no stray processes"
	}
	if float64(count) <= c.max {
		return fmt.Sprintf("%d stray process(es) within max %s (%s)",
			count, formatThreshold(c.max), strings.Join(exes, ", "))
	}
	return fmt.Sprintf("%d stray process(es) unaccounted for by any selector (%s); %s",
		count, strings.Join(exes, ", "), strayHint)
}

// straysData is the payload both forms share. op and threshold describe the bound the
// check fails above, so `${check.threshold}` in an alert message resolves and the
// dashboard renders a condition row instead of a bare number.
func straysData(strays []process.Process, exes []string, threshold float64) map[string]any {
	data := map[string]any{
		DataKeyType:      CheckTypeStrays,
		DataKeyCount:     len(strays),
		DataKeyOp:        cfgval.CompareOpGreater,
		DataKeyThreshold: threshold,
	}
	if len(strays) > 0 {
		rows := make([]process.Process, len(strays))
		copy(rows, strays)
		for i := range rows {
			rows[i].Cmdline = nil
		}
		data[DataKeyProcesses] = rows
		data[DataKeyPIDs] = joinedPIDs(strays, func(stray process.Process) int { return stray.PID })
		data[DataKeyPath] = strings.Join(exes, ",")
	}
	return data
}

func joinedPIDs[T any](items []T, pid func(T) int) string {
	pids := make([]string, 0, len(items))
	for _, item := range items {
		pids = append(pids, strconv.Itoa(pid(item)))
	}
	return strings.Join(pids, ",")
}

// sortedUnique lists field of every item once, in a stable order, so a message
// and its alert do not reshuffle between cycles.
func sortedUnique[T any](items []T, field func(T) string) []string {
	values := make([]string, 0, len(items))
	for _, item := range items {
		values = append(values, field(item))
	}
	return strutil.SortedUnique(values)
}

// strayExecutable names a stray in the check's list. One whose exe cannot be
// resolved falls back to its command, then to a placeholder: an unidentifiable
// process is exactly the kind this check exists to surface, so it must never
// vanish from the list.
func strayExecutable(stray process.Process) string {
	if stray.ExeOK && stray.Exe != "" {
		return stray.Exe
	}
	if stray.ExePrev != "" {
		return stray.ExePrev
	}
	if cmd := strings.TrimSpace(strings.Join(stray.Cmdline, " ")); cmd != "" {
		return cmd
	}
	return unnamedProcess
}
