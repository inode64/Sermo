package checks

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"sermo/internal/execx"
	"sermo/internal/hostfs"
	"sermo/internal/output"
)

// configCheck verifies a service/app's configuration: it runs an optional
// config-test `command` (e.g. `apachectl configtest`, `nginx -t`, `sshd -t`) and
// alerts when it fails (invalid config), and — with on_change over the config
// `path`(s) — alerts when a config file changed since the last cycle. It is a
// health-style check (OK==true means valid and unchanged). Service workers and
// host watches reuse the check instance across cycles, so change detection
// persists until a config reload/worker rebuild creates a fresh baseline.
type configCheck struct {
	base
	runner     execx.Runner
	argv       []string // config-test command (optional)
	user       string
	ifExists   string
	expectExit []int
	format     string
	paths      []string // config file(s) to watch (optional)
	onChange   bool
	state      *cmdState
}

func (c configCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start

	paths := c.paths
	if c.format != "" {
		var err error
		paths, err = validateNativeConfig(ctx, c.format, paths)
		if err != nil {
			if errors.Is(err, errConfigSyntax) {
				return c.result(false, err.Error(), start)
			}
			return c.unavailableResult(err.Error(), start)
		}
	}
	// Validity: an unexpected exit from the config-test command means invalid config.
	if len(c.argv) > 0 && !targetAbsent(c.ifExists) {
		res, err := runCheckCommand(ctx, c.runner, c.user, c.argv)
		if res.ExitCode == execx.ExitCodeRunFailure {
			msg := execx.OperatorFailureOr(err, res, c.timeout, execx.CommandDidNotStart)
			r := c.unavailableResult("config unavailable: "+msg, start)
			r.TimedOut = errors.Is(err, context.DeadlineExceeded)
			return r
		}
		if !ExitCodeExpected(res.ExitCode, c.expectExit) {
			msg := "config invalid"
			if s := output.FirstNonEmptyLine(res.Stderr); s != "" {
				msg += ": " + s
			} else if s := output.FirstNonEmptyLine(res.Stdout); s != "" {
				msg += ": " + s
			} else if err != nil {
				msg += ": " + err.Error()
			}
			return c.result(false, msg, start)
		}
	}

	// Change detection: alert when a watched config file changed since last cycle.
	if c.onChange && len(c.paths) > 0 {
		fp, err := configFingerprint(paths)
		if err != nil {
			return c.unavailableResult("config unavailable: "+err.Error(), start)
		}
		if c.state.primed && fp != c.state.last {
			c.state.last = fp
			return c.changeResult(c.result(false, "config changed: "+strings.Join(c.paths, ", "), start))
		}
		c.state.last, c.state.primed = fp, true
	}
	return c.result(true, "config ok", start)
}

// configFingerprint summarizes the watched paths by size and mtime so a change is
// detectable across cycles. A missing file is a state to compare; any other error
// says nothing about the file.
func configFingerprint(paths []string) (string, error) {
	var b strings.Builder
	for _, p := range paths {
		fi, err := hostfs.StatTarget(p)
		if errors.Is(err, fs.ErrNotExist) {
			b.WriteString(p + ":missing;")
			continue
		}
		if err != nil {
			return "", fmt.Errorf("examine watched file: %w", err)
		}
		fmt.Fprintf(&b, "%s:%d:%d;", p, fi.Size(), fi.ModTime().UnixNano())
	}
	return b.String(), nil
}
