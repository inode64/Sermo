package checks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/execx"
	"sermo/internal/hostfs"
	"sermo/internal/metrics"
	"sermo/internal/process"
)

const (
	// TerminalMultiplexerTmux selects the tmux client protocol.
	TerminalMultiplexerTmux = "tmux"
	// TerminalMultiplexerScreen selects the GNU screen client protocol.
	TerminalMultiplexerScreen = "screen"
	// terminalMultiplexerSummary is the user-facing list of supported values.
	terminalMultiplexerSummary = TerminalMultiplexerTmux + " or " + TerminalMultiplexerScreen
	// TerminalSessionStateAttached reports a session with at least one attached client.
	TerminalSessionStateAttached = "attached"
	// TerminalSessionStateDetached reports a session without an attached client.
	TerminalSessionStateDetached = "detached"
	// TerminalSessionStateUnknown reports a client state that could not be normalized.
	TerminalSessionStateUnknown = "unknown"
	// TerminalSessionStateResidual reports a screen server whose client is gone.
	TerminalSessionStateResidual = "residual"
	// TerminalSessionResidualPrefix selects a verified process close, not a client command.
	TerminalSessionResidualPrefix = "residual:"

	tmuxSessionFormat               = "#{session_name}\t#{session_attached}\t#{session_windows}\t#{session_activity}\t#{session_id}\t#{session_created}\t#{pane_pid}\t#{pane_tty}"
	screenSessionStateMultiAttached = "multi, " + TerminalSessionStateAttached
	screenSessionStateMultiDetached = "multi, " + TerminalSessionStateDetached
)

const (
	tmuxSessionNameField = iota
	tmuxSessionAttachedField
	tmuxSessionWindowsField
	tmuxSessionActivityField
	tmuxSessionIDField
	tmuxSessionCreatedField
	tmuxSessionPIDField
	tmuxSessionTTYField
	tmuxSessionFieldCount
)

const (
	screenSessionNameMatch  = 1
	screenSessionStateMatch = 2
	screenSessionMatchCount = screenSessionStateMatch + 1
	screenSessionNameParts  = 2
)

var (
	// A session name may contain spaces (`screen -S "my work"`); a tab ends it.
	screenSessionLine = regexp.MustCompile(`^\s*(\d+\.[^\t]+?)\s+(?:\([^)]*\)\s+)*\(([^)]+)\)\s*$`)
	// screenSocketSummary is the closing "N Socket(s) in DIR." line screen
	// prints only after it has read its socket directory.
	screenSocketSummary = regexp.MustCompile(`(?m)^\s*\d+ Sockets? in \S`)
)

// screenListExitCode is the status GNU screen 4.x uses to end every `-ls`,
// including a successful listing of live sessions.
const screenListExitCode = 1

// TerminalSession is one tmux or screen session reported by its own client.
// Identity is a multiplexer-owned generation marker used to reject a stale
// close request after a session name has been reused.
type TerminalSession struct {
	Multiplexer  string `json:"multiplexer"`
	Name         string `json:"name"`
	User         string `json:"user"`
	State        string `json:"state"`
	Windows      int    `json:"windows,omitempty"`
	ActivityUnix int64  `json:"activity_unix,omitempty"`
	Identity     string `json:"identity,omitempty"`
	PIDs         []int  `json:"pids,omitempty"`
	TTY          string `json:"tty,omitempty"`
}

// TerminalSessionSample is the read-only result of one configured terminal
// multiplexer query. Present distinguishes a live multiplexer namespace with
// no sessions from an absent namespace, so the Web UI does not render stale
// configured sources as empty sessions.
type TerminalSessionSample struct {
	Sessions []TerminalSession
	Present  bool
}

// TerminalSessionConfig identifies the one terminal multiplexer namespace to
// query. The explicit user prevents a root daemon from silently enumerating
// every user's private terminal sessions.
type TerminalSessionConfig struct {
	Multiplexer string
	Binary      string
	User        string
	Socket      string
	// StartTicks is injectable for deterministic screen identity tests. Nil
	// reads the kernel process generation from /proc.
	StartTicks        func(int) (uint64, bool)
	ResidualProcesses TerminalResidualSamplerFunc
}

type terminalMultiplexerAdapter struct {
	args           func(TerminalSessionConfig) []string
	closeArgs      func(TerminalSessionConfig, TerminalSession) []string
	sessionsAbsent func(string) bool
	// listedDespiteExit reports a client that ends a complete listing with a
	// non-zero status; nil means only exit 0 is a listing.
	listedDespiteExit func(exitCode int, output string) bool
	parseSessions     func(TerminalSessionConfig, string) ([]TerminalSession, error)
}

// TerminalSessionConfigFromEntry reads the target of one terminal_sessions check.
func TerminalSessionConfigFromEntry(entry map[string]any) TerminalSessionConfig {
	return TerminalSessionConfig{
		Multiplexer: cfgval.String(entry[CheckKeyMultiplexer]),
		Binary:      cfgval.String(entry[CheckKeyBinary]),
		User:        cfgval.String(entry[CheckKeyUser]),
		Socket:      cfgval.String(entry[CheckKeySocket]),
	}
}

// Validate confirms that a terminal-session query has an explicit, bounded
// target.
func (c TerminalSessionConfig) Validate() error {
	var errs []error
	if !isTerminalMultiplexer(c.Multiplexer) {
		errs = append(errs, fmt.Errorf("multiplexer must be %s", terminalMultiplexerSummary))
	}
	if c.Binary == "" {
		errs = append(errs, errors.New("binary is required for a terminal_sessions check"))
	} else if !filepath.IsAbs(c.Binary) {
		errs = append(errs, fmt.Errorf("binary path %q must be absolute", c.Binary))
	}
	if c.User == "" {
		errs = append(errs, errors.New("user is required for a terminal_sessions check"))
	}
	if c.Socket != "" && c.Multiplexer != TerminalMultiplexerTmux {
		errs = append(errs, errors.New("socket is only supported for tmux"))
	} else if c.Socket != "" && !filepath.IsAbs(c.Socket) {
		errs = append(errs, fmt.Errorf("socket path %q must be absolute", c.Socket))
	}
	return errors.Join(errs...)
}

// isTerminalMultiplexer reports whether name is a terminal multiplexer Sermo
// can enumerate through its read-only client command.
func isTerminalMultiplexer(name string) bool {
	_, ok := terminalMultiplexerAdapterFor(name)
	return ok
}

func terminalMultiplexerAdapterFor(name string) (terminalMultiplexerAdapter, bool) {
	switch name {
	case TerminalMultiplexerTmux:
		return terminalMultiplexerAdapter{
			args:           tmuxSessionArgs,
			closeArgs:      tmuxSessionCloseArgs,
			sessionsAbsent: tmuxSessionsAbsent,
			parseSessions:  parseTmuxSessions,
		}, true
	case TerminalMultiplexerScreen:
		return terminalMultiplexerAdapter{
			args:              screenSessionArgs,
			closeArgs:         screenSessionCloseArgs,
			sessionsAbsent:    screenSessionsAbsent,
			listedDespiteExit: screenSessionsListed,
			parseSessions:     parseScreenSessions,
		}, true
	default:
		return terminalMultiplexerAdapter{}, false
	}
}

// TerminalSessionsFromData restores terminal sessions from a result data map.
// JSON-backed snapshots rehydrate slices as []any maps, so the conversion keeps
// the service detail working after a daemon restart as well as in live memory.
func TerminalSessionsFromData(data map[string]any) []TerminalSession {
	decoded := DecodeDataSlice[TerminalSession](data[DataKeyTerminalSessions])
	out := make([]TerminalSession, 0, len(decoded))
	for _, session := range decoded {
		// A row is a session only with a known multiplexer, a name, an owner and
		// a state the UI can show; counts never go negative.
		if !isTerminalMultiplexer(session.Multiplexer) || session.Name == "" || session.User == "" || !isTerminalSessionState(session.State) {
			continue
		}
		session.Windows = max(session.Windows, 0)
		session.ActivityUnix = max(session.ActivityUnix, 0)
		out = append(out, session)
	}
	return out
}

func isTerminalSessionState(state string) bool {
	return state == TerminalSessionStateAttached || state == TerminalSessionStateDetached || state == TerminalSessionStateUnknown || state == TerminalSessionStateResidual
}

// terminalSessionsCheck compares a configured session count. It does not
// create, attach, detach or signal any terminal-multiplexer process.
type terminalSessionsCheck struct {
	base
	preds  []levelPred
	config TerminalSessionConfig
	runner execx.Runner
}

func (c terminalSessionsCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start

	sample, err := sampleTerminalSessions(ctx, c.runner, c.config)
	if err != nil {
		failure := execx.FormatContextOrError(err, c.timeout)
		res := c.unavailableResult("terminal sessions: "+failure, start)
		res.Data = map[string]any{DataKeySampleError: failure}
		return res
	}
	attached, detached := terminalSessionCounts(sample.Sessions)
	values := map[string]float64{
		DataKeyCount:    float64(len(sample.Sessions)),
		DataKeyAttached: float64(attached),
		DataKeyDetached: float64(detached),
	}
	res := c.grade(c.result(levelPredsHold(c.preds, values), terminalSessionMessage(c.config, len(sample.Sessions), attached, detached), start), values)
	res.Data = map[string]any{
		DataKeyCount:            len(sample.Sessions),
		DataKeyAttached:         attached,
		DataKeyDetached:         detached,
		DataKeyPresent:          sample.Present,
		DataKeyTerminalSessions: sample.Sessions,
		DataKeyValue:            float64(len(sample.Sessions)),
		DataKeyUnit:             metrics.MetricUnitSessions,
	}
	return res
}

func sampleTerminalSessions(ctx context.Context, runner execx.Runner, config TerminalSessionConfig) (TerminalSessionSample, error) {
	if err := config.Validate(); err != nil {
		return TerminalSessionSample{}, err
	}
	adapter, ok := terminalMultiplexerAdapterFor(config.Multiplexer)
	if !ok {
		return TerminalSessionSample{}, fmt.Errorf("unsupported terminal multiplexer %q", config.Multiplexer)
	}
	runner = execx.RunnerOrDefault(runner)
	result, err := execx.RunUser(ctx, runner, execx.NoTimeout, config.User, config.Binary, adapter.args(config)...)
	if config.Multiplexer == TerminalMultiplexerScreen && result.ExitCode == execx.ExitCodeRunFailure && errors.Is(err, fs.ErrNotExist) {
		processes, sampleErr := config.residualProcesses(ctx)
		if sampleErr != nil {
			return TerminalSessionSample{}, sampleErr
		}
		if len(processes) > 0 {
			sessions := make([]TerminalSession, 0, len(processes))
			for _, proc := range processes {
				sessions = append(sessions, residualScreenSession(config, proc))
			}
			return TerminalSessionSample{Sessions: sortedTerminalSessions(sessions), Present: true}, nil
		}
	}
	output := strings.TrimSpace(result.Stdout + "\n" + result.Stderr)
	if config.Multiplexer == TerminalMultiplexerTmux && result.ExitCode == 1 && output == "no current target" {
		return sampleEmptyTmuxServer(ctx, runner, config)
	}
	absent := adapter.sessionsAbsent(output)
	listed := adapter.listedDespiteExit != nil && adapter.listedDespiteExit(result.ExitCode, output)
	if err := terminalUserCommandError(result, err, fmt.Sprintf("list %s sessions for user %q", config.Multiplexer, config.User), absent || listed); err != nil {
		return TerminalSessionSample{}, err
	}
	if absent {
		return TerminalSessionSample{Present: false}, nil
	}
	sessions, err := adapter.parseSessions(config, result.Stdout)
	if err != nil {
		return TerminalSessionSample{}, err
	}
	return TerminalSessionSample{Sessions: sessions, Present: true}, nil
}

// list-panes cannot select a target on an empty server. Independently ask
// list-sessions before presenting an empty-server close; a newly appeared
// session or another error must never grant kill-server authority.
func sampleEmptyTmuxServer(ctx context.Context, runner execx.Runner, config TerminalSessionConfig) (TerminalSessionSample, error) {
	args := []string{"list-sessions", "-F", tmuxSessionFormat}
	if config.Socket != "" {
		args = append([]string{"-S", config.Socket}, args...)
	}
	result, err := execx.RunUser(ctx, runner, execx.NoTimeout, config.User, config.Binary, args...)
	if err := terminalUserCommandError(result, err, "verify empty tmux server", false); err != nil {
		return TerminalSessionSample{}, err
	}
	if strings.TrimSpace(result.Stdout) != "" || strings.TrimSpace(result.Stderr) != "" {
		return TerminalSessionSample{}, errors.New("tmux sessions changed while checking empty server; refresh and try again")
	}
	return TerminalSessionSample{Present: true}, nil
}

// tmuxSessionArgs forces UTF-8 mode: outside a UTF-8 locale, which a daemon may
// well inherit, the client replaces control characters with underscores, the
// field separators of tmuxSessionFormat among them.
func tmuxSessionArgs(config TerminalSessionConfig) []string {
	args := []string{"-u"}
	if config.Socket != "" {
		args = append(args, "-S", config.Socket)
	}
	return append(args, "list-panes", "-a", "-F", tmuxSessionFormat)
}

func screenSessionArgs(TerminalSessionConfig) []string {
	return []string{"-ls"}
}

func tmuxSessionCloseArgs(config TerminalSessionConfig, session TerminalSession) []string {
	args := []string{"kill-session", "-t", "=" + session.Name}
	if config.Socket == "" {
		return args
	}
	return append([]string{"-S", config.Socket}, args...)
}

func tmuxServerCloseArgs(config TerminalSessionConfig) []string {
	return []string{"-S", config.Socket, "kill-server"}
}

func screenSessionCloseArgs(_ TerminalSessionConfig, session TerminalSession) []string {
	return []string{"-S", session.Name, "-X", "quit"}
}

func tmuxSessionsAbsent(output string) bool {
	output = strings.ToLower(output)
	return strings.Contains(output, "no server running on") ||
		(strings.Contains(output, "error connecting to") && strings.Contains(output, "no such file or directory"))
}

func screenSessionsAbsent(output string) bool {
	return strings.Contains(strings.ToLower(output), "no sockets found in")
}

// screenSessionsListed accepts screen's exit 1 only together with the socket
// summary line, so a startup or permission failure with the same status is
// still reported instead of being read as a listing.
func screenSessionsListed(exitCode int, output string) bool {
	return exitCode == screenListExitCode && screenSocketSummary.MatchString(output)
}

func parseTmuxSessions(config TerminalSessionConfig, output string) ([]TerminalSession, error) {
	if strings.TrimSpace(output) == "" {
		return nil, nil
	}
	sessions := make([]TerminalSession, 0)
	for line := range strings.SplitSeq(strings.Trim(output, "\r\n"), "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) != tmuxSessionFieldCount || parts[tmuxSessionNameField] == "" {
			return nil, fmt.Errorf("parse tmux session line %q", line)
		}
		attachedClients, err := strconv.Atoi(strings.TrimSpace(parts[tmuxSessionAttachedField]))
		if err != nil || attachedClients < 0 {
			return nil, fmt.Errorf("parse tmux session attached client count %q", parts[tmuxSessionAttachedField])
		}
		windows, err := strconv.Atoi(strings.TrimSpace(parts[tmuxSessionWindowsField]))
		if err != nil || windows < 0 {
			return nil, fmt.Errorf("parse tmux session window count %q", parts[tmuxSessionWindowsField])
		}
		activity, err := strconv.ParseInt(strings.TrimSpace(parts[tmuxSessionActivityField]), 10, 64)
		if err != nil || activity < 0 {
			return nil, fmt.Errorf("parse tmux session activity %q", parts[tmuxSessionActivityField])
		}
		created, err := strconv.ParseInt(strings.TrimSpace(parts[tmuxSessionCreatedField]), 10, 64)
		if err != nil || created <= 0 {
			return nil, fmt.Errorf("parse tmux session creation time %q", parts[tmuxSessionCreatedField])
		}
		// A dead pane kept by remain-on-exit reports an empty pane_pid: it is a
		// pane with no process, not an unreadable listing.
		var pids []int
		if raw := strings.TrimSpace(parts[tmuxSessionPIDField]); raw != "" {
			pid, err := strconv.Atoi(raw)
			if err != nil || pid <= 0 {
				return nil, fmt.Errorf("parse tmux session pane pid %q", parts[tmuxSessionPIDField])
			}
			pids = []int{pid}
		}
		sessionID := strings.TrimSpace(parts[tmuxSessionIDField])
		if sessionID == "" {
			return nil, errors.New("parse tmux session id")
		}
		state := TerminalSessionStateDetached
		if attachedClients > 0 {
			state = TerminalSessionStateAttached
		}
		sessions = append(sessions, TerminalSession{
			// The name is the close target: tmux matches it exactly, with any
			// space the user put around it.
			Multiplexer: TerminalMultiplexerTmux, Name: parts[tmuxSessionNameField], User: config.User,
			State: state, Windows: windows, ActivityUnix: activity, Identity: sessionID + ":" + strconv.FormatInt(created, 10),
			PIDs: pids, TTY: strings.TrimSpace(parts[tmuxSessionTTYField]),
		})
	}
	return sortedTerminalSessions(mergeTmuxPanes(sessions)), nil
}

// mergeTmuxPanes retains every pane instead of only the active pane of one window.
func mergeTmuxPanes(panes []TerminalSession) []TerminalSession {
	sessions := make([]TerminalSession, 0)
	byIdentity := make(map[string]int)
	for _, pane := range panes {
		if i, ok := byIdentity[pane.Identity]; ok {
			sessions[i].PIDs = append(sessions[i].PIDs, pane.PIDs...)
			sessions[i].TTY = cmp.Or(sessions[i].TTY, pane.TTY)
			continue
		}
		byIdentity[pane.Identity] = len(sessions)
		sessions = append(sessions, pane)
	}
	for i := range sessions {
		slices.Sort(sessions[i].PIDs)
		sessions[i].PIDs = slices.Compact(sessions[i].PIDs)
	}
	return sessions
}

func parseScreenSessions(config TerminalSessionConfig, output string) ([]TerminalSession, error) {
	sessions := make([]TerminalSession, 0)
	for line := range strings.SplitSeq(output, "\n") {
		matches := screenSessionLine.FindStringSubmatch(line)
		if len(matches) != screenSessionMatchCount {
			continue
		}
		state := TerminalSessionStateUnknown
		switch strings.ToLower(strings.TrimSpace(matches[screenSessionStateMatch])) {
		case TerminalSessionStateAttached, screenSessionStateMultiAttached:
			state = TerminalSessionStateAttached
		case TerminalSessionStateDetached, screenSessionStateMultiDetached:
			state = TerminalSessionStateDetached
		}
		name := matches[screenSessionNameMatch]
		pid, _ := strconv.Atoi(strings.SplitN(name, ".", screenSessionNameParts)[0])
		identity := ""
		if pid > 0 {
			startTicks := config.StartTicks
			if startTicks == nil {
				startTicks = process.StartTicks
			}
			if ticks, ok := startTicks(pid); ok {
				identity = strconv.Itoa(pid) + ":" + strconv.FormatUint(ticks, 10)
			}
		}
		sessions = append(sessions, TerminalSession{
			Multiplexer: TerminalMultiplexerScreen, Name: name, User: config.User, State: state,
			Identity: identity, PIDs: positivePID(pid),
		})
	}
	return sortedTerminalSessions(sessions), nil
}

func positivePID(pid int) []int {
	if pid <= 0 {
		return nil
	}
	return []int{pid}
}

// CloseTerminalSession re-lists one configured multiplexer namespace and
// closes only an exact, unchanged session through that multiplexer's own
// client. No shell or process signal is involved.
func CloseTerminalSession(ctx context.Context, runner execx.Runner, config TerminalSessionConfig, want TerminalSession) error {
	if want.Multiplexer != config.Multiplexer || want.User != config.User || want.Name == "" || want.Identity == "" {
		return errors.New("invalid terminal session target")
	}
	sample, err := sampleTerminalSessions(ctx, runner, config)
	if err != nil {
		return fmt.Errorf("refresh %s session: %w", config.Multiplexer, err)
	}
	var current *TerminalSession
	for i := range sample.Sessions {
		if sample.Sessions[i].Name == want.Name && sample.Sessions[i].User == want.User {
			current = &sample.Sessions[i]
			break
		}
	}
	if current == nil {
		return errors.New("terminal session is no longer active; refresh and try again")
	}
	if current.Identity == "" || current.Identity != want.Identity {
		return errors.New("terminal session changed; refresh and try again")
	}
	adapter, _ := terminalMultiplexerAdapterFor(config.Multiplexer)
	result, err := execx.RunUser(ctx, execx.RunnerOrDefault(runner), execx.NoTimeout, config.User, config.Binary, adapter.closeArgs(config, *current)...)
	return terminalUserCommandError(result, err, fmt.Sprintf("close %s session %q", config.Multiplexer, want.Name), false)
}

// CloseEmptyTmuxServer re-lists one explicitly configured tmux namespace and
// closes its server only when it is still present and has no sessions. Some
// tmux versions leave a stale socket after kill-server, so Sermo removes it
// only when it is the same socket observed before the close and the namespace
// has subsequently been proven absent.
func CloseEmptyTmuxServer(ctx context.Context, runner execx.Runner, config TerminalSessionConfig) error {
	if config.Multiplexer != TerminalMultiplexerTmux || config.Socket == "" {
		return errors.New("empty terminal source close requires a configured tmux socket")
	}
	socketBefore, _, _ := unixSocketInfo(config.Socket)
	sample, err := sampleTerminalSessions(ctx, runner, config)
	if err != nil {
		return fmt.Errorf("refresh tmux server: %w", err)
	}
	if !sample.Present {
		return errors.New("tmux server is no longer active; refresh and try again")
	}
	if len(sample.Sessions) != 0 {
		return errors.New("tmux server has active sessions; refresh and try again")
	}
	result, err := execx.RunUser(ctx, execx.RunnerOrDefault(runner), execx.NoTimeout, config.User, config.Binary, tmuxServerCloseArgs(config)...)
	if err := terminalUserCommandError(result, err, "close empty tmux server", false); err != nil {
		return err
	}
	verified, err := sampleTerminalSessions(ctx, runner, config)
	if err != nil {
		return fmt.Errorf("verify empty tmux server close: %w", err)
	}
	if verified.Present {
		return errors.New("tmux server remains active after close")
	}
	if err := removeUnchangedUnixSocket(config.Socket, socketBefore); err != nil {
		return fmt.Errorf("remove stale tmux socket: %w", err)
	}
	return nil
}

// terminalUserCommandError classifies a RunUser result uniformly for session
// reads and close operations. A tolerated non-zero exit (an absent session
// server, or a listing the client ends with a non-zero status) succeeds only
// after a command that did start, so startup failures remain unavailable even
// when their output resembles the client's response.
func terminalUserCommandError(result execx.Result, runErr error, action string, tolerated bool) error {
	if result.ExitCode == execx.ExitCodeRunFailure {
		if runErr == nil {
			runErr = errors.New(execx.CommandDidNotStart)
		}
		return fmt.Errorf("%s: %w", action, runErr)
	}
	if tolerated {
		return nil
	}
	if runErr != nil {
		return fmt.Errorf("%s: %w", action, runErr)
	}
	if result.ExitCode != execx.ExitCodeSuccess {
		return fmt.Errorf("%s: exit %d", action, result.ExitCode)
	}
	return nil
}

// unixSocketInfo returns lstat metadata only for an existing Unix socket.
// Callers use it as a generation marker before a close operation, never as
// permission to remove a newly created path.
func unixSocketInfo(path string) (fs.FileInfo, bool, error) {
	info, err := hostfs.LstatTarget(path)
	if err != nil {
		return nil, false, fmt.Errorf("lstat socket %q: %w", path, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return nil, false, nil
	}
	return info, true, nil
}

// removeUnchangedUnixSocket removes a stale Unix socket only when it is still
// the generation recorded before tmux was closed. A later tmux server must
// leave a different generation, so its socket is not removed by this cleanup.
func removeUnchangedUnixSocket(path string, before fs.FileInfo) error {
	if before == nil {
		return nil
	}
	after, socket, err := unixSocketInfo(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !socket || !sameUnixSocketGeneration(before, after) {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove socket %q: %w", path, err)
	}
	return nil
}

// sameUnixSocketGeneration reports whether after is still the socket captured
// in before. os.SameFile alone is not enough: after unlink+recreate the kernel
// may reuse the inode number (common on tmpfs under load), so a new server
// would look identical. Matching ModTime rejects that recycled-inode case.
func sameUnixSocketGeneration(before, after fs.FileInfo) bool {
	if before == nil || after == nil || !os.SameFile(before, after) {
		return false
	}
	return before.ModTime().Equal(after.ModTime())
}

func sortedTerminalSessions(sessions []TerminalSession) []TerminalSession {
	slices.SortFunc(sessions, func(a, b TerminalSession) int {
		return strings.Compare(a.Name, b.Name)
	})
	return sessions
}

func terminalSessionCounts(sessions []TerminalSession) (attached, detached int) {
	for _, session := range sessions {
		switch session.State {
		case TerminalSessionStateAttached:
			attached++
		case TerminalSessionStateDetached:
			detached++
		}
	}
	return attached, detached
}

func terminalSessionMessage(config TerminalSessionConfig, total, attached, detached int) string {
	return fmt.Sprintf("%d %s session(s) for %s (%d attached, %d detached)", total, config.Multiplexer, config.User, attached, detached)
}
