package checks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/execx"
	"sermo/internal/hostfs"
	"sermo/internal/output"
	"sermo/internal/severity"
)

// cmdState persists on_change state while a service worker or host watch reuses
// the check instance across cycles. A config reload/worker rebuild creates a
// fresh baseline.
type cmdState struct {
	primed  bool
	last    string // comparison key (raw line, or version_short truncated to a level)
	lastRaw string // the raw line behind `last`, shown in change messages
}

// commandCheck runs a command and compares its exit code, and optionally its
// stdout/stderr or the JSON it prints, to expectations. With on_change it also
// alerts when the command's stdout changes between cycles (e.g. a `version`
// command whose output changed). The command is always an argv array, never a
// shell string.
type commandCheck struct {
	base
	runner execx.Runner
	argv   []string
	user   string
	// ifExists names the file the command works on when that file is optional:
	// while it is absent the command does not run and the check holds.
	ifExists   string
	expectExit []int
	stdout     OutputMatcher
	stderr     OutputMatcher
	// stdoutGrades are the kept `levels:` tiers of an ordered expect_stdout
	// assertion, each a looser bound that breaches when it fails as well.
	stdoutGrades grades[valueMatcher]
	version      VersionMatcher
	exports      []commandExport
	analyzer     *outputAnalyzer
	onChange     bool
	// changeLevel selects how on_change compares output: 0 compares the trimmed
	// raw line; 1/2/3 compare version_short truncated to that many components
	// (major/minor/patch), with a raw-line fallback when no version is parseable.
	changeLevel int
	state       *cmdState
	// numeric marks a check whose entry declares a `unit:`: the first numeric
	// token of stdout publishes as DataKeyValue, feeding the `value` graph
	// series DeclaredGraphMetrics offers for any check with a unit. Output that
	// carries no leading number simply publishes no sample (a graph gap), never
	// a failure — the command's exit code and matchers stay the verdict.
	numeric bool
	// expectJSON asserts values at JSON paths of the decoded stdout, with the
	// http check's expect_json semantics.
	expectJSON []jsonAssertion
	// increases bounds how far a numeric JSON value of stdout may rise within
	// window (max_increase + within) — a since-start error counter, sampled with
	// the protocol checks' growth layer. clock is injectable for tests.
	increases []fieldIncrease
	window    time.Duration
	clock     func() time.Time
}

// failureCause is the reason a command that exited unexpectedly gives. A line
// an error-grade analyze pattern matched wins over the generic first line when
// that one does not carry it: mariadbd prints "[Warning] … is deprecated"
// before "[ERROR] mariadbd: unknown variable", the line the operator needs.
func (c commandCheck) failureCause(res execx.Result) string {
	cause := output.FailureCause(res.Stdout, res.Stderr)
	if !c.analyzer.Active() {
		return cause
	}
	grade, _, line := c.analyzer.Analyze(res.Stdout, res.Stderr)
	line = strings.TrimSpace(line)
	if !grade.Valid() || grade.Advisory() || line == "" || strings.Contains(cause, line) {
		return cause
	}
	return line
}

// analyzedResult grades the output against the check's analyze patterns; ok is
// false when no pattern matched.
func (c commandCheck) analyzedResult(res execx.Result, start time.Time) (Result, bool) {
	if !c.analyzer.Active() {
		return Result{}, false
	}
	grade, id, line := c.analyzer.Analyze(res.Stdout, res.Stderr)
	if !grade.Valid() {
		return Result{}, false
	}
	r := c.result(false, fmt.Sprintf("exit %d; %s pattern %q: %s", res.ExitCode, grade, id, output.FirstNonEmptyLine(line)), start)
	// An advisory grade keeps a preflight non-blocking. The finding takes the
	// pattern's grade unless the check declares its own; a declared severity
	// grades failures, so it may lower an advisory finding but never raises a
	// deprecation notice into an outage.
	r.Optional = grade.Advisory()
	if !c.severity.Valid() || (grade.Advisory() && grade.Rank() < c.severity.Rank()) {
		r.Severity = grade
	}
	r.Data = map[string]any{DataKeyPatternID: id, DataKeyPatternSeverity: grade.String(), DataKeyPatternLine: line}
	if out := output.Bounded(res.Stdout, res.Stderr); out != "" {
		r.Data[DataKeyOutput] = out
	}
	return r, true
}

func (c commandCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start

	if targetAbsent(c.ifExists) {
		return c.result(true, c.ifExists+" does not exist; command not run", start)
	}
	res, err := runCheckCommand(ctx, c.runner, c.user, c.argv)
	if res.ExitCode == execx.ExitCodeRunFailure {
		msg := execx.OperatorFailureOr(err, res, c.timeout, execx.CommandDidNotStart)
		r := c.outputFailure(res, msg, start)
		r.Unavailable = true
		r.Died = errors.Is(err, execx.ErrKilledBySignal) && !c.condition && !VerdictlessMode(c.reports)
		r.TimedOut = errors.Is(err, context.DeadlineExceeded)
		return r
	}
	// Whatever expect_exit lists: an interpreter that dies of an import error
	// exits 1, the code a plugin may use for "warning".
	if res.ExitCode != 0 {
		if missing := output.MissingLibrary(res.Stdout, res.Stderr); missing != "" {
			return c.missingLibraryResult(res, missing, start)
		}
	}
	if !ExitCodeExpected(res.ExitCode, c.expectExit) {
		msg := fmt.Sprintf("exit %d (want %s)", res.ExitCode, ExpectExitText(c.expectExit))
		if cause := c.failureCause(res); cause != "" {
			msg += ": " + cause
		} else if err != nil {
			msg += ": " + err.Error()
		}
		return c.outputFailure(res, msg, start)
	}
	// Sample every cycle the command answered, whatever the assertions below
	// decide: a window that skipped the cycles where another assertion failed
	// would measure growth across a gap. A run failure or an unexpected exit
	// returned above, so a tool that could not report leaves the windows alone.
	doc, decoded := c.stdoutJSON(res.Stdout)
	var growths []fieldGrowth
	if decoded {
		growths = sampleFieldIncreases(c.increases, c.window, c.clock, func(inc fieldIncrease) (any, bool) {
			return jsonLookup(doc, inc.path)
		})
	}
	r := c.outputResult(res, doc, decoded, growths, start)
	r.Data = increaseData(r.Data, growths, c.window)
	return r
}

// missingLibraryResult reports a command whose own program could not load a
// library it needs. The probed service may be serving normally, so the finding
// is a warning unless the check declares its grade. As with a busy server, a
// health check reads it as failing — it could not confirm health — while a
// condition or verdictless check has no reading. A lifecycle operation cannot
// install a library, so the finding alerts but never drives one; a preflight
// that runs it still blocks, since that reads OK and Optional, not the grade.
func (c commandCheck) missingLibraryResult(res execx.Result, missing string, start time.Time) Result {
	r := c.outputFailure(res, fmt.Sprintf("exit %d; program could not load a library: %s", res.ExitCode, missing), start)
	r.ActionBlocked = true
	r.Unavailable = c.condition || VerdictlessMode(c.reports)
	if !c.severity.Valid() {
		r.Severity = severity.Warning
	}
	if r.Data == nil {
		r.Data = map[string]any{}
	}
	r.Data[DataKeyMissingLibrary] = missing
	return r
}

// outputFailure builds a failing result and attaches the bounded command output
// so the emitted event can show WHY the command failed.
func (c commandCheck) outputFailure(res execx.Result, msg string, start time.Time) Result {
	r := c.result(false, msg, start)
	if out := output.Bounded(res.Stdout, res.Stderr); out != "" {
		r.Data = map[string]any{DataKeyOutput: out}
	}
	return r
}

// outputResult evaluates the output of a command that exited as expected, in
// order: expect_stdout/expect_stderr, version_match, expect_json, max_increase,
// analyze and on_change.
func (c commandCheck) outputResult(res execx.Result, doc any, decoded bool, growths []fieldGrowth, start time.Time) Result {
	fail := func(msg string) Result { return c.outputFailure(res, msg, start) }
	if ok, detail := c.stdout.Match(res.Stdout); !ok {
		return gradeStdout(fail(fmt.Sprintf("exit %d; stdout %s", res.ExitCode, detail)), c.stdoutGrades, res.Stdout)
	}
	if ok, detail := c.stderr.Match(res.Stderr); !ok {
		return fail(fmt.Sprintf("exit %d; stderr %s", res.ExitCode, detail))
	}
	if ok, detail := c.version.Match(VersionOutput(res.Stdout, res.Stderr)); !ok {
		return fail(fmt.Sprintf("exit %d; version %s", res.ExitCode, detail))
	}
	if detail, unavailable := c.jsonFailure(doc, decoded, growths); detail != "" {
		r := fail(fmt.Sprintf("exit %d; %s", res.ExitCode, detail))
		r.Unavailable = unavailable
		return r
	}
	if r, matched := c.analyzedResult(res, start); matched {
		return r
	}
	if c.onChange {
		raw := strings.TrimSpace(res.Stdout)
		key := c.changeKey(raw)
		if c.state.primed && key != c.state.last {
			r := c.changeResult(c.result(false, fmt.Sprintf("output changed (%s -> %s)", output.FirstNonEmptyLine(c.state.lastRaw), output.FirstNonEmptyLine(raw)), start))
			r.Data = map[string]any{DataKeyOld: c.state.lastRaw, DataKeyNew: raw}
			c.state.last, c.state.lastRaw = key, raw
			return r
		}
		c.state.last, c.state.lastRaw, c.state.primed = key, raw, true
	}
	r := c.result(true, fmt.Sprintf("exit %d (want %s)", res.ExitCode, ExpectExitText(c.expectExit)), start)
	data := c.exportData(res.Stdout, res.Stderr)
	if c.numeric {
		if v, ok := firstNumericToken(res.Stdout); ok {
			if data == nil {
				data = map[string]any{}
			}
			data[DataKeyValue] = v
			// Only the first line joins the message: a verbose command with a
			// unit must not bloat every event with its whole stdout.
			r.Message = fmt.Sprintf("%s: %s", output.FirstNonEmptyLine(res.Stdout), r.Message)
		}
	}
	if len(data) > 0 {
		r.Data = data
	}
	return r
}

// stdoutJSON decodes stdout once for expect_json and max_increase; decoded is
// false when it is not JSON or the check uses neither.
func (c commandCheck) stdoutJSON(stdout string) (doc any, decoded bool) {
	if len(c.expectJSON) == 0 && len(c.increases) == 0 {
		return nil, false
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		return nil, false
	}
	return doc, true
}

// jsonFailure evaluates expect_json and then max_increase against the decoded
// stdout and describes the first that does not hold ("" when both do). A
// missing expect_json path fails, as in the http check; a max_increase value
// that is missing or not a number leaves the result unavailable, as in a
// protocol check.
func (c commandCheck) jsonFailure(doc any, decoded bool, growths []fieldGrowth) (string, bool) {
	if len(c.expectJSON) == 0 && len(c.increases) == 0 {
		return "", false
	}
	if !decoded {
		return "stdout is not JSON", false
	}
	if detail := jsonAssertionFailure(doc, c.expectJSON); detail != "" {
		return detail, false
	}
	return increaseFailure(growths)
}

// firstNumericToken parses the first whitespace-separated token of a command's
// stdout as a float. `exim -bpc` prints "17"; a wrapped tool may prefix it.
func firstNumericToken(stdout string) (float64, bool) {
	fields := strings.Fields(stdout)
	if len(fields) == 0 {
		return 0, false
	}
	return parseFiniteFloat(fields[0])
}

// changeKey turns a trimmed command output into the value on_change compares
// across cycles. With changeLevel==0 the raw line is the key. With a level set
// (version monitor), the key is version_short truncated to that level so only a
// change at or above the chosen granularity fires; when no version is parseable
// it falls back to the raw line so a change is never silently missed.
func (c commandCheck) changeKey(raw string) string {
	if c.changeLevel <= 0 {
		return raw
	}
	if short := TruncateVersion(ShortVersion(raw), c.changeLevel); short != "" {
		return short
	}
	return raw
}

// targetAbsent reports whether the if_exists path is missing. Only observed
// absence skips the command: any other answer lets it run and report on the
// path itself.
func targetAbsent(path string) bool {
	if path == "" {
		return false
	}
	_, err := hostfs.StatTarget(path)
	return errors.Is(err, fs.ErrNotExist)
}

// runCheckCommand runs a check's argv, switching to user when configured.
func runCheckCommand(ctx context.Context, runner execx.Runner, user string, argv []string) (execx.Result, error) {
	var (
		res execx.Result
		err error
	)
	if user != "" {
		res, err = execx.RunUser(ctx, runner, execx.NoTimeout, user, argv[0], argv[1:]...)
	} else {
		res, err = runner.Run(ctx, argv[0], argv[1:]...)
	}
	if err != nil {
		return res, fmt.Errorf("run command: %w", err)
	}
	return res, nil
}

// ExitCodeExpected reports whether got matches one of the expected command exit
// codes. A nil or empty expected list means the default success code, 0.
func ExitCodeExpected(got int, want []int) bool {
	if len(want) == 0 {
		want = []int{CommandDefaultExpectedExit}
	}
	return slices.Contains(want, got)
}

// ExpectExitText formats expected exit codes for operator-facing messages.
func ExpectExitText(want []int) string {
	if len(want) == 0 {
		return strconv.Itoa(CommandDefaultExpectedExit)
	}
	parts := make([]string, 0, len(want))
	for _, n := range want {
		parts = append(parts, strconv.Itoa(n))
	}
	return strings.Join(parts, " or ")
}

func (c commandCheck) exportData(stdout, stderr string) map[string]any {
	if len(c.exports) == 0 {
		return nil
	}
	out := make(map[string]any, len(c.exports))
	for _, e := range c.exports {
		out[e.name] = e.value(stdout, stderr)
	}
	return out
}

// outputGrades parses the kept tiers of a command check: each restates the
// expect_stdout assertion with a looser bound.
func outputGrades(specs []levelSpec) grades[valueMatcher] {
	return parseGrades(specs, func(tier map[string]any) (valueMatcher, bool) {
		assertion, ok := tier[CheckKeyExpectStdout].(map[string]any)
		if !ok {
			return valueMatcher{}, false
		}
		return newValueMatcher(cfgval.String(assertion[CheckKeyOp]), cfgval.String(assertion[CheckKeyValue])), true
	})
}

// gradeStdout raises a failed stdout assertion to the highest tier whose
// looser assertion fails too. Output a tier cannot compare (not a number)
// never escalates: the base failure already reports it.
func gradeStdout(res Result, tiers grades[valueMatcher], stdout string) Result {
	trimmed := strings.TrimSpace(stdout)
	return raiseSeverity(res, tiers.highest(func(m valueMatcher) bool {
		pass, err := m.compare(trimmed)
		return err == nil && !pass
	}))
}
