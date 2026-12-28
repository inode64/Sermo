package servicemgr

import (
	"cmp"
	"context"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"sermo/internal/execx"
	"sermo/internal/hostfs"
)

const (
	openRCVarArgv0               = "argv_0"
	openRCVarChroot              = "CHROOT"
	openRCVarCommand             = "command"
	openRCVarCommandUser         = "command_user"
	openRCVarExec                = "exec"
	openRCVarPidfile             = "pidfile"
	openRCVarPidfileUpper        = "PIDFILE"
	openRCVarPidfileSuffix       = "_PIDFILE"
	openRCVarPrefix              = "RC_PREFIX"
	openRCVarStartStopDaemonArgs = "start_stop_daemon_args"
	openRCVarSvcName             = "RC_SVCNAME"
	openRCVarSvcNameCompat       = "SVCNAME"

	openRCSuffixTrimDir = "%/"

	shellKeywordElse = "else"
	shellKeywordFi   = "fi"
	shellIfPrefix    = "if "
	shellThenSuffix  = "then"

	shellCommandSubstitutionPrefix = "$("
	shellCommandSubstitutionQuote  = "`"
	shellConditionAnd              = "&&"
	shellGlobAny                   = "*"
	shellLineContinuation          = "\\"
	shellNoOpPrefix                = ":"
	shellStatementTerminator       = ";"
	shellUserGroupSeparator        = ":"
	shellVariableMarker            = "$"
	shellVariablePrefix            = "${"
	shellVariableSuffix            = "}"

	legacyRunDir  = "/var/run"
	runtimeRunDir = "/run"

	openRCMaxValueExpansionPasses = 8

	shellClosingDelimiterBytes = 1
	shellDefaultOperatorBytes  = 2
	shellFirstByteIndex        = 0
	shellNextByteOffset        = 1
	shellQuoteBodyStart        = 1
	shellQuoteMinBytes         = 2
	shellVariablePrefixBytes   = len(shellVariablePrefix)

	systemdExecPathGroup        = 1
	openRCAssignNameGroup       = 1
	openRCAssignValueGroup      = 2
	openRCConditionLeftGroup    = 1
	openRCConditionRightGroup   = 2
	openRCValueExprGroup        = 1
	openRCUserArgGroup          = 1
	openRCVarRefNameGroup       = 1
	openRCVarRefSuffixTrimGroup = 2
	openRCVarRefPrefixTrimGroup = 3
	openRCVarRefBareNameGroup   = 4

	shellCloseBraceByte       = '}'
	shellCommentByte          = '#'
	shellDefaultAssignByte    = '='
	shellDefaultMinusByte     = '-'
	shellDefaultSeparatorByte = ':'
	shellDoubleQuoteByte      = '"'
	shellOpenBraceByte        = '{'
	shellSingleQuoteByte      = '\''
	shellVariableByte         = '$'
)

// Init-definition patterns the wizard uses to derive a pidfile/exe. All are
// best-effort and only accept literal values (a leading `$` means the script
// builds the path from a variable we don't expand, so it's skipped).
var (
	// systemd ExecStart --value renders as `{ path=/usr/sbin/nginx ; argv[]=… }`.
	systemdExecPath = regexp.MustCompile(`path=([^ ;]+)`)
	// OpenRC shell assignments in init scripts and conf.d overrides.
	openrcAssign = regexp.MustCompile(`(?m)^[[:space:]]*(?:local[[:space:]]+)?([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)
	// OpenRC `start-stop-daemon … --pidfile /run/foo.pid`.
	openrcPidfileArg = regexp.MustCompile(`--pidfile[ =]("[^"]+"|'[^']+'|[^[:space:]\\]+)`)
	// OpenRC/OpenVPN-style `--writepid /run/foo.pid`.
	openrcWritePIDArg = regexp.MustCompile(`--writepid[ =]("[^"]+"|'[^']+'|[^[:space:]\\]+)`)
	// OpenRC `start-stop-daemon … --exec /usr/bin/foo`.
	openrcExecArg = regexp.MustCompile(`--exec[ =]("[^"]+"|'[^']+'|[^[:space:]\\]+)`)
	// OpenRC `--user user[:group]`, either in start_stop_daemon_args or inline.
	openrcUserArg = regexp.MustCompile(`--user[ =]("[^"]+"|'[^']+'|[^[:space:]\\]+)`)
	// OpenRC start-stop-daemon command after `--`, possibly on the next line.
	openrcCommandAfterDash = regexp.MustCompile(`--[[:space:]]*\\?[[:space:]]*(?:\r?\n[[:space:]]*)?("[^"]+"|'[^']+'|\$\{?[A-Za-z_][A-Za-z0-9_]*\}?|/[^[:space:]\\]+)`)
	openrcSimpleVarRef     = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?:(%/)|#([^}]*))?\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
	openrcNonEmptyCond     = regexp.MustCompile(`^\[\s+-n\s+(.+)\s+\]$`)
	openrcNotEqualCond     = regexp.MustCompile(`^\[[[:space:]]+(.+)[[:space:]]+!=[[:space:]]+(.+)[[:space:]]+\]$`)
)

// ProcInfo is the init-derived process identity the wizard can offer as a
// starting point. It is best-effort and only carries literal, resolved values.
type ProcInfo struct {
	Pidfile string
	// PidfileUnused marks a systemd unit whose Type= is not forking: systemd
	// knows the main PID it started, so the declared PIDFile= may name a file
	// nothing writes (Gentoo's loki.service). An answer without a Type leaves
	// it false, keeping the declaration binding.
	PidfileUnused bool
	Exe           string
	Cmd           string
	User          string
}

type openRCBranch struct {
	parent bool
	cond   bool
	known  bool
}

// DetectProcInfo inspects a service's init definition to derive a stable
// pidfile path and main executable, for the wizard's PID question. It is
// best-effort: a field it cannot determine comes back
// "". For systemd it reads `systemctl show` PIDFile and ExecStart; for OpenRC
// it scans the init script and its conf.d override for `pidfile=`, a
// `start-stop-daemon --pidfile`, and `command=`. It also reports a cmdline
// regex and user when OpenRC exposes command/command_user without a pidfile.
// runner/readFile are injected for tests; nil uses the host.
func DetectProcInfo(ctx context.Context, runner execx.Runner, readFile func(string) ([]byte, error), backend Backend, unit string) ProcInfo {
	if unit == "" {
		return ProcInfo{}
	}
	runner = execx.RunnerOrDefault(runner)
	if readFile == nil {
		readFile = hostfs.ReadFile
	}
	switch backend {
	case BackendSystemd:
		return detectSystemdProc(ctx, runner, unit)
	case BackendOpenRC:
		return detectOpenRCProc(readFile, unit)
	default:
		return ProcInfo{}
	}
}

// detectSystemdProc reads the three properties in one query, because its caller
// keeps the answer until the next reload: a PIDFile= whose Type= went unanswered
// would bind the pidfile check to a file nothing may write.
func detectSystemdProc(ctx context.Context, runner execx.Runner, unit string) ProcInfo {
	const keys = systemctlPropertyPIDFile + "," + systemctlPropertyType + "," + systemctlPropertyExecStart
	res, err := execx.Run(ctx, runner, defaultDetectTimeout, cmdSystemctl, systemctlCmdShow, systemctlFlagProperty, keys, commandArgTerminator, unit)
	if err != nil {
		return ProcInfo{}
	}
	props := showProperties(res.Stdout)
	info := ProcInfo{Pidfile: cleanProcPath(props[systemctlPropertyPIDFile])}
	unitType := props[systemctlPropertyType]
	info.PidfileUnused = info.Pidfile != "" && unitType != "" && unitType != systemdTypeForking
	if m := systemdExecPath.FindStringSubmatch(props[systemctlPropertyExecStart]); m != nil {
		info.Exe = cleanProcPath(m[systemdExecPathGroup])
	}
	return info
}

// UnitKeepsProcess reports whether a unit's own definition promises a resident
// process while it runs, whatever it is doing at this moment: unlike a look at
// its PIDs, the answer does not change with the time of asking. A long-running
// systemd service does; a oneshot or RemainAfterExit service stays active with
// nothing left running, and a timer, socket or mount runs nothing of its own. A
// definition that cannot be read counts as yes, so a query that did not answer
// keeps the service observed. OpenRC has no such declaration.
func UnitKeepsProcess(ctx context.Context, runner execx.Runner, backend Backend, unit string) bool {
	if backend != BackendSystemd {
		return false
	}
	unit = systemdUnit(unit)
	if !strings.HasSuffix(unit, systemdServiceSuffix) {
		return false
	}
	runner = execx.RunnerOrDefault(runner)
	unitType, err := runSystemctlShow(ctx, runner, defaultDetectTimeout, systemctlPropertyType, unit)
	if err != nil {
		return true
	}
	if strings.TrimSpace(unitType.Stdout) == systemdTypeOneshot {
		return false
	}
	remain, err := runSystemctlShow(ctx, runner, defaultDetectTimeout, systemctlPropertyRemainAfter, unit)
	return err != nil || strings.TrimSpace(remain.Stdout) != systemdPropertyYes
}

// UnitWaitsForTrigger reports whether a systemd service that is not running only
// waits for demand: a socket, timer or path unit that activates it is active. It
// answers false for anything it cannot prove, so a query that fails leaves the
// inactive reading standing.
func UnitWaitsForTrigger(ctx context.Context, runner execx.Runner, backend Backend, unit string) bool {
	if backend != BackendSystemd {
		return false
	}
	runner = execx.RunnerOrDefault(runner)
	res, err := runSystemctlShow(ctx, runner, defaultDetectTimeout, systemctlPropertyTriggeredBy, systemdUnit(unit))
	if err != nil {
		return false
	}
	triggers := strings.Fields(res.Stdout)
	if len(triggers) == 0 {
		return false
	}
	// `is-active` prints one state per unit and exits non-zero unless all are
	// active, so its exit status says nothing about any one trigger.
	states, _ := execx.Run(ctx, runner, defaultDetectTimeout, cmdSystemctl, append([]string{systemctlCmdIsActive, commandArgTerminator}, triggers...)...)
	return slices.Contains(strings.Fields(states.Stdout), string(StatusActive))
}

// UnitIdle reports whether a systemd service is stopped only because it waits
// for demand: inactive (not failed) while a socket, timer or path unit that
// activates it is active. Connecting to such a unit's socket starts it, so
// callers use this to leave it asleep. It answers false for anything it cannot
// prove, including every non-systemd backend.
func UnitIdle(ctx context.Context, runner execx.Runner, backend Backend, unit string) bool {
	if backend != BackendSystemd {
		return false
	}
	runner = execx.RunnerOrDefault(runner)
	// `is-active` exits non-zero for an inactive unit and still prints its state.
	state, _ := execx.Run(ctx, runner, defaultDetectTimeout, cmdSystemctl, systemctlCmdIsActive, commandArgTerminator, systemdUnit(unit))
	if systemdStatus(strings.TrimSpace(state.Stdout)) != StatusInactive {
		return false
	}
	return UnitWaitsForTrigger(ctx, runner, backend, unit)
}

// UnitIdleFunc answers UnitIdle for a named unit on one host.
type UnitIdleFunc func(ctx context.Context, unit string) bool

// HostUnitIdle binds UnitIdle to a host's runner and init backend.
func HostUnitIdle(runner execx.Runner, backend Backend) UnitIdleFunc {
	return func(ctx context.Context, unit string) bool {
		return UnitIdle(ctx, runner, backend, unit)
	}
}

// KeySkipWhenIdle is the configuration key, on a check and on a libvirt network
// control, that names the units UnitIdle judges. One literal serves both owners.
const KeySkipWhenIdle = "skip_when_idle" //nolint:gosec // G101: "SkipWhen" holds the letters "pW"; the value is a config key name, not a credential.

// ValidIdleUnit reports whether unit names a systemd service UnitIdle can judge:
// one name, without whitespace or path separators, whose only unit suffix may
// be ".service". A socket, timer or path unit is the trigger, never idle itself.
func ValidIdleUnit(unit string) bool {
	if unit == "" || strings.ContainsFunc(unit, func(r rune) bool { return unicode.IsSpace(r) || r == '/' }) {
		return false
	}
	return strings.HasSuffix(systemdUnit(unit), systemdServiceSuffix)
}

func detectOpenRCProc(readFile func(string) ([]byte, error), unit string) ProcInfo {
	var blob strings.Builder
	// In the order openrc-run sources them: the script's ${VAR:-default} and its
	// own assignments read what conf.d set before it.
	for _, dir := range []string{openRCConfDir, openRCInitDir} {
		path, ok := openRCUnitPath(dir, unit)
		if !ok {
			return ProcInfo{}
		}
		if data, err := readFile(path); err == nil {
			blob.Write(data)
			blob.WriteByte(serviceOutputLineByte)
		}
	}
	text := blob.String()
	vars := openRCAssignments(text, unit)
	command := cleanProcPath(vars[openRCVarCommand])
	info := ProcInfo{
		Pidfile: cleanProcPath(cmp.Or(vars[openRCVarPidfile], vars[openRCVarPidfileUpper], suffixVar(vars, openRCVarPidfileSuffix))),
		Exe:     command,
		User:    serviceUser(cmp.Or(vars[openRCVarCommandUser], userFromArgs(vars[openRCVarStartStopDaemonArgs]), userFromArgs(text))),
	}
	if info.Pidfile == "" {
		info.Pidfile = cleanProcPath(firstResolvedArg(text, vars, openrcPidfileArg, openrcWritePIDArg))
	}
	if info.Exe == "" {
		info.Exe = cleanProcPath(firstResolvedArg(text, vars, openrcExecArg, openrcCommandAfterDash))
	}
	if command != "" {
		info.Cmd = commandRegex(command)
	}
	runtime := detectOpenRCRuntimeProc(readFile, unit)
	if info.Pidfile == "" {
		info.Pidfile = runtime.Pidfile
	}
	if info.Exe == "" {
		info.Exe = runtime.Exe
	}
	if info.Cmd == "" {
		info.Cmd = runtime.Cmd
	}
	return info
}

func detectOpenRCRuntimeProc(readFile func(string) ([]byte, error), unit string) ProcInfo {
	dir, ok := openRCUnitPath(openRCDaemonsDir, unit)
	if !ok {
		return ProcInfo{}
	}
	data, err := readFile(filepath.Join(dir, "001"))
	if err != nil {
		return ProcInfo{}
	}
	vars := openRCAssignments(string(data), unit)
	argv0 := cleanProcPath(vars[openRCVarArgv0])
	info := ProcInfo{
		Pidfile: cleanProcPath(vars[openRCVarPidfile]),
		Exe:     cleanProcPath(cmp.Or(vars[openRCVarExec], argv0)),
	}
	if argv0 != "" {
		info.Cmd = commandRegex(argv0)
	}
	return info
}

func openRCAssignments(text, unit string) map[string]string {
	vars := map[string]string{
		openRCVarChroot:        "",
		openRCVarPrefix:        "",
		openRCVarSvcName:       unit,
		openRCVarSvcNameCompat: unit,
	}
	active := true
	var stack []openRCBranch
	for line := range strings.SplitSeq(text, serviceOutputLineSeparator) {
		line = strings.TrimSpace(line)
		if updateOpenRCBranch(line, &active, &stack, vars) {
			continue
		}
		if active {
			applyOpenRCAssignment(line, vars)
		}
	}
	return vars
}

func updateOpenRCBranch(line string, active *bool, stack *[]openRCBranch, vars map[string]string) bool {
	if branch, ok := openRCIfBranch(line, *active, vars); ok {
		*stack = append(*stack, branch)
		if branch.known {
			*active = branch.parent && branch.cond
		}
		return true
	}
	switch line {
	case shellKeywordElse:
		return switchOpenRCBranch(active, *stack)
	case shellKeywordFi:
		return closeOpenRCBranch(active, stack)
	default:
		return false
	}
}

func switchOpenRCBranch(active *bool, stack []openRCBranch) bool {
	if len(stack) == 0 {
		return false
	}
	branch := stack[len(stack)-1]
	if branch.known {
		*active = branch.parent && !branch.cond
	} else {
		*active = branch.parent
	}
	return true
}

func closeOpenRCBranch(active *bool, stack *[]openRCBranch) bool {
	if len(*stack) == 0 {
		return false
	}
	branch := (*stack)[len(*stack)-1]
	*stack = (*stack)[:len(*stack)-1]
	*active = branch.parent
	return true
}

func applyOpenRCAssignment(line string, vars map[string]string) {
	if after, ok := strings.CutPrefix(line, shellNoOpPrefix); ok {
		applyOpenRCDefault(strings.TrimSpace(after), vars)
		return
	}
	if match := openrcAssign.FindStringSubmatch(line); match != nil {
		assignOpenRCValue(match[openRCAssignNameGroup], match[openRCAssignValueGroup], vars)
	}
}

func applyOpenRCDefault(expr string, vars map[string]string) {
	name, _, ok := defaultExpr(expr)
	if ok {
		assignOpenRCValue(name, expr, vars)
	}
}

func assignOpenRCValue(name, expr string, vars map[string]string) {
	if value, ok := resolveOpenRCValue(expr, vars); ok {
		vars[name] = value
	}
}

func openRCIfBranch(line string, active bool, vars map[string]string) (openRCBranch, bool) {
	if !strings.HasPrefix(line, shellIfPrefix) || !strings.HasSuffix(line, shellThenSuffix) {
		return openRCBranch{}, false
	}
	expr := strings.TrimSpace(strings.TrimPrefix(line, shellIfPrefix))
	expr = strings.TrimSpace(strings.TrimSuffix(expr, shellThenSuffix))
	expr = strings.TrimSpace(strings.TrimSuffix(expr, shellStatementTerminator))
	cond, known := evalOpenRCCondition(expr, vars)
	return openRCBranch{parent: active, cond: cond, known: known}, true
}

func evalOpenRCCondition(expr string, vars map[string]string) (bool, bool) {
	result := true
	for part := range strings.SplitSeq(expr, shellConditionAnd) {
		part = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(part), shellLineContinuation))
		ok, known := evalOpenRCTerm(part, vars)
		if !known {
			return false, false
		}
		result = result && ok
	}
	return result, true
}

func evalOpenRCTerm(term string, vars map[string]string) (bool, bool) {
	if m := openrcNonEmptyCond.FindStringSubmatch(term); m != nil {
		value, ok := resolveOpenRCValue(m[openRCConditionLeftGroup], vars)
		return value != "", ok
	}
	if m := openrcNotEqualCond.FindStringSubmatch(term); m != nil {
		left, ok := resolveOpenRCValue(m[openRCConditionLeftGroup], vars)
		if !ok {
			return false, false
		}
		right := shellWord(m[openRCConditionRightGroup])
		return left != right, true
	}
	return false, false
}

func resolveOpenRCValue(raw string, vars map[string]string) (string, bool) {
	s := strings.TrimSpace(stripShellComment(raw))
	if strings.Contains(s, shellCommandSubstitutionPrefix) || strings.Contains(s, shellCommandSubstitutionQuote) {
		return "", false
	}
	s = shellWord(s)
	for range openRCMaxValueExpansionPasses {
		if name, def, ok := defaultExpr(s); ok {
			if value, exists := vars[name]; exists && value != "" {
				return value, true
			}
			s = shellWord(def)
			continue
		}
		var unresolved bool
		next := openrcSimpleVarRef.ReplaceAllStringFunc(s, func(match string) string {
			m := openrcSimpleVarRef.FindStringSubmatch(match)
			name := m[openRCVarRefNameGroup]
			if name == "" {
				name = m[openRCVarRefBareNameGroup]
			}
			value, ok := vars[name]
			if !ok {
				unresolved = true
				return match
			}
			if m[openRCVarRefSuffixTrimGroup] == openRCSuffixTrimDir {
				value = strings.TrimSuffix(value, "/")
			}
			if m[openRCVarRefPrefixTrimGroup] != "" {
				value = trimShellPrefixPattern(value, m[openRCVarRefPrefixTrimGroup])
			}
			return value
		})
		if unresolved {
			return "", false
		}
		if strings.Contains(next, shellVariableMarker) {
			return "", false
		}
		if next == s {
			return next, true
		}
		s = next
	}
	return "", false
}

func trimShellPrefixPattern(value, pattern string) string {
	if after, ok := strings.CutPrefix(pattern, shellGlobAny); ok {
		suffix := after
		if suffix == "" {
			return value
		}
		if _, after, ok := strings.Cut(value, suffix); ok {
			return after
		}
		return value
	}
	return strings.TrimPrefix(value, pattern)
}

func defaultExpr(s string) (name, def string, ok bool) {
	if !strings.HasPrefix(s, shellVariablePrefix) || !strings.HasSuffix(s, shellVariableSuffix) {
		return "", "", false
	}
	body := s[shellVariablePrefixBytes : len(s)-shellClosingDelimiterBytes]
	depth := 0
	for i := shellFirstByteIndex; i < len(body)-shellNextByteOffset; i++ {
		next := body[i+shellNextByteOffset]
		if body[i] == shellVariableByte && next == shellOpenBraceByte {
			depth++
			i++
			continue
		}
		if body[i] == shellCloseBraceByte && depth > 0 {
			depth--
			continue
		}
		if depth == 0 && body[i] == shellDefaultSeparatorByte && (next == shellDefaultMinusByte || next == shellDefaultAssignByte) {
			name = strings.TrimSpace(body[:i])
			def = strings.TrimSpace(body[i+shellDefaultOperatorBytes:])
			return name, def, name != "" && def != ""
		}
	}
	return "", "", false
}

func stripShellComment(s string) string {
	inSingle, inDouble := false, false
	var prev rune
	for i, r := range s {
		switch r {
		case shellSingleQuoteByte:
			if !inDouble {
				inSingle = !inSingle
			}
		case shellDoubleQuoteByte:
			if !inSingle {
				inDouble = !inDouble
			}
		case shellCommentByte:
			if !inSingle && !inDouble && (i == shellFirstByteIndex || unicode.IsSpace(prev)) {
				return s[:i]
			}
		}
		prev = r
	}
	return s
}

func shellWord(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= shellQuoteMinBytes {
		last := len(s) - shellClosingDelimiterBytes
		if (s[shellFirstByteIndex] == shellDoubleQuoteByte && s[last] == shellDoubleQuoteByte) ||
			(s[shellFirstByteIndex] == shellSingleQuoteByte && s[last] == shellSingleQuoteByte) {
			return strings.TrimSpace(s[shellQuoteBodyStart:last])
		}
	}
	return s
}

func firstResolvedArg(text string, vars map[string]string, exprs ...*regexp.Regexp) string {
	for _, expr := range exprs {
		for _, m := range expr.FindAllStringSubmatch(text, -1) {
			if value, ok := resolveOpenRCValue(m[openRCValueExprGroup], vars); ok && value != "" {
				return value
			}
		}
	}
	return ""
}

func suffixVar(vars map[string]string, suffix string) string {
	// Iterate keys in sorted order: map ranging is randomized, so when more than
	// one variable ends with suffix (e.g. several *_PIDFILE) the chosen value
	// would otherwise vary between runs and a daemon could be matched to the
	// wrong pidfile non-reproducibly.
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		if value := vars[name]; strings.HasSuffix(name, suffix) && value != "" {
			return value
		}
	}
	return ""
}

func userFromArgs(s string) string {
	if m := openrcUserArg.FindStringSubmatch(s); m != nil {
		return shellWord(m[openRCUserArgGroup])
	}
	return ""
}

func serviceUser(s string) string {
	s = shellWord(s)
	user, _, _ := strings.Cut(s, shellUserGroupSeparator)
	return strings.TrimSpace(user)
}

func commandRegex(command string) string {
	return `(^|[[:space:]])` + regexp.QuoteMeta(command) + `($|[[:space:]])`
}

func cleanProcPath(s string) string {
	if strings.HasPrefix(s, "/") {
		clean := filepath.Clean(s)
		if clean == legacyRunDir {
			return runtimeRunDir
		}
		if after, ok := strings.CutPrefix(clean, legacyRunDir+"/"); ok {
			return runtimeRunDir + "/" + after
		}
		return clean
	}
	return ""
}
