package servicemgr

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"sermo/internal/execx"
)

func runSystemctlShow(ctx context.Context, runner execx.Runner, timeout time.Duration, property, unit string) (execx.Result, error) {
	switch property {
	case systemctlPropertyActiveState, systemctlPropertyLoadState, systemctlPropertyMainPID:
		if values, ok := nativeProperties(ctx, runner, unit, property); ok {
			return execx.Result{Stdout: values[property]}, nil
		}
	}
	res, err := execx.Run(ctx, runner, timeout, cmdSystemctl, systemctlCmdShow, systemctlFlagProperty, property, systemctlFlagValue, commandArgTerminator, unit)
	if err != nil {
		return res, fmt.Errorf("systemctl show %s for %s: %w", property, unit, err)
	}
	return res, nil
}

// systemdTimespanUnits are the suffixes systemctl prints for a timespan
// property, up to hours; a longer span reads as unbounded.
var systemdTimespanUnits = map[string]time.Duration{
	"us":  time.Microsecond,
	"ms":  time.Millisecond,
	"s":   time.Second,
	"min": time.Minute,
	"h":   time.Hour,
}

// parseSystemdTimespan parses a timespan as systemctl prints it ("1min 30s",
// "2.5s"). infinity, 0 and anything unrecognized report no bound.
func parseSystemdTimespan(s string) (time.Duration, bool) {
	var total time.Duration
	for part := range strings.FieldsSeq(s) {
		split := strings.IndexFunc(part, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
		if split <= 0 {
			return 0, false
		}
		unit, known := systemdTimespanUnits[part[split:]]
		value, err := strconv.ParseFloat(part[:split], 64)
		if !known || err != nil {
			return 0, false
		}
		total += time.Duration(value * float64(unit))
	}
	return total, total > 0
}

func showProperties(text string) map[string]string {
	props := map[string]string{}
	for line := range strings.Lines(text) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[key] = value
		}
	}

	return props
}

func unitProcesses(ctx context.Context, runner execx.Runner, unit string) (int, string, error) {
	const keys = systemctlPropertyMainPID + "," + systemctlPropertyCGroup
	if props, ok := nativeProperties(ctx, runner, unit, systemctlPropertyMainPID, systemctlPropertyCGroup); ok {
		if pid, err := strconv.Atoi(props[systemctlPropertyMainPID]); err == nil {
			return pid, props[systemctlPropertyCGroup], nil
		}
	}
	// --all keeps an empty ControlGroup distinguishable from a partial response.
	result, err := execx.Run(ctx, runner, defaultDetectTimeout, cmdSystemctl, systemctlCmdShow, systemctlFlagProperty, keys, "--all", commandArgTerminator, unit)
	if err != nil {
		return 0, "", fmt.Errorf("systemctl show %s for %s: %w", keys, unit, err)
	}
	props := showProperties(result.Stdout)
	pid, parseErr := strconv.Atoi(props[systemctlPropertyMainPID])
	group, present := props[systemctlPropertyCGroup]
	if parseErr != nil || pid < 0 || !present || result.ExitCode != 0 {
		return max(0, pid), group, fmt.Errorf("systemctl show %s for %s: incomplete response", keys, unit)
	}
	return pid, group, nil
}
