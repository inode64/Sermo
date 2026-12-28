package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/pflag"

	"sermo/internal/app"
	"sermo/internal/assist"
	"sermo/internal/buildinfo"
	"sermo/internal/checks"
	"sermo/internal/cliutil"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/mountctl"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
	"sermo/internal/severity"
	"sermo/internal/web"
)

const (
	exitSuccess       = 0
	exitNotActive     = 1
	exitRuntimeError  = 2
	exitUsage         = 64
	exitBlocked       = 75
	exitConfigInvalid = 78
)

// Service action names dispatched by the CLI (each routes through the operation engine).
const (
	actionStart   = string(rules.ActionStart)
	actionStop    = string(rules.ActionStop)
	actionRestart = string(rules.ActionRestart)
	actionReload  = string(rules.ActionReload)
	actionResume  = string(rules.ActionResume)
	// actionRepair is manual-only and clears only proven-stale runtime pidfiles
	// before running the normal guarded start path.
	actionRepair = operation.ActionRepair
	// actionPause is manual-only: it freezes a libvirt VM or Docker container
	// in place, which remediation never does.
	actionPause = operation.ActionPause
)

const (
	defaultProbeCommandTimeout = 2 * time.Second
	defaultListCommandTimeout  = 30 * time.Second
	daemonWebClientTimeout     = 10 * time.Second
	// daemonActionAnswerMargin is what the daemon gets to answer once the work
	// a request waits for ends, the margin on its own HTTP write deadline.
	daemonActionAnswerMargin = 5 * time.Second
	defaultEventsListLimit   = 50
	tabwriterPadding         = 2
)

const (
	daemonProcessName   = "sermod"
	daemonWebSchemeHTTP = checks.URLSchemeHTTP
	daemonWebAuthUser   = "admin"
	// beforeFlagLabel names the --before flag in cutoff parse errors.
	beforeFlagLabel         = "--" + web.APIQueryBefore
	cliUnknownServiceFormat = "unknown service %q"
	cliWarningFormat        = "warning: %s\n"
)

const (
	cliFlagSetName    = "sermoctl"
	cliFlagBackend    = commandBackend
	cliFlagBefore     = web.APIQueryBefore
	cliFlagConfig     = commandConfig
	cliFlagConfirm    = "confirm"
	cliFlagConnection = checks.DBQueryKillModeConnection
	cliFlagCost       = "cost"
	cliFlagBy         = web.APIQueryBy
	cliFlagClient     = "client"
	cliFlagSudo       = "sudo"
	cliFlagEscalate   = web.APIQueryEscalate
	cliFlagFor        = web.APIQueryFor
	cliFlagForce      = "force"
	cliFlagGenerate   = "generate"
	cliFlagHash       = "hash"
	cliFlagHelp       = commandHelp
	cliFlagIfRunning  = "if-running"
	cliFlagInactive   = "inactive"
	cliFlagJSON       = "json"
	cliFlagKill       = "kill-blockers"
	cliFlagLazy       = "lazy"
	cliFlagLimit      = web.APIQueryLimit
	cliFlagLong       = "long"
	cliFlagName       = config.EntryKeyName
	cliFlagNoCascade  = "no-cascade"
	cliFlagNotify     = rules.RuleFieldNotify
	cliFlagQuiet      = "quiet"
	cliFlagReason     = "reason"
	cliFlagSeries     = "series"
	cliFlagSince      = "since"
	cliFlagStdin      = "stdin"
	cliFlagTimeout    = checks.CheckKeyTimeout
	cliFlagTTL        = "ttl"
	cliFlagVersion    = commandVersion
)

const (
	cliTextFail  = "FAIL"
	cliTextOK    = "OK"
	cliTextWarn  = "WARN"
	cliTextCrit  = "CRIT"
	cliTextInfo  = "INFO"
	cliTextDebug = "DEBUG"
)

// severityLabel is the status tag a terminal line prints for a failure graded
// level: an unset grade is an error, so an ungraded failure still reads FAIL.
func severityLabel(level severity.Level) string {
	switch level.Resolved() {
	case severity.Critical:
		return cliTextCrit
	case severity.Warning:
		return cliTextWarn
	case severity.Info:
		return cliTextInfo
	case severity.Debug:
		return cliTextDebug
	default:
		return cliTextFail
	}
}

const (
	eventsTableTimestampWidth = 19
	eventsTableTargetWidth    = 15
	// Wide enough for the longest severity ("critical").
	eventsTableSeverityWidth = 8
	eventsTableMessageWidth  = 60
	eventsTableEllipsisWidth = 3
	eventsTableEllipsis      = "..."
)

// BackendDetector detects the service manager backend.
type BackendDetector interface {
	Detect(ctx context.Context, requested servicemgr.Backend) (servicemgr.Backend, error)
}

// App contains dependencies for the sermoctl CLI.
type App struct {
	Detector   BackendDetector
	NewManager func(servicemgr.Backend) (servicemgr.Manager, error)
	LoadConfig func(globalPath string, opts ...config.Option) (*config.Config, error)
	Discover   func(selectors []process.Selector) ([]process.Process, []string)
	// buildServiceRuntime is the hermetic test seam for the canonical runtime
	// builder. nil uses app.BuildServiceRuntime in production.
	buildServiceRuntime func(context.Context, app.ServiceRuntimeConfig) app.ServiceRuntime
	// Operate runs a start/stop/restart/reload/resume through the operation engine for a
	// resolved service. Injectable for testing; the error covers backend/wiring
	// failures (the Result carries operational outcomes).
	Operate func(ctx context.Context, opts options, cfg *config.Config, resolved config.Resolved, service, action string) (operation.Result, error)
	Env     func(string) string
	Stdout  io.Writer
	Stderr  io.Writer
	// Stdin is the interactive input source, used by `wizard`. Injectable for
	// testing; defaults to os.Stdin.
	Stdin io.Reader
	// wizardEnvFunc overrides the host facts (volumes/interfaces/notifiers) the
	// wizard offers. nil uses the real host; tests set it for hermetic runs.
	wizardEnvFunc func(*config.Config) assist.Env
	// Runner executes external commands (e.g. an app's version command for the
	// `apps` command). Injectable for testing; defaults to the real runner.
	Runner execx.Runner
	// FindPID locates running PIDs by program name, used by `daemon reload` to
	// find the daemon when no pidfile is present. Injectable for testing;
	// defaults to a native /proc scan (process.PIDsByComm).
	FindPID func(name string) ([]int, error)
	// pidfileFallbacks lists absolute pidfile locations `daemon reload` searches
	// after the configured runtime dir when resolving the daemon. nil selects
	// the production defaults; tests set it (often empty) to keep pidfile
	// discovery hermetic instead of reading the host's /run/sermo/sermod.pid.
	pidfileFallbacks []string
	// interfaceAddrs lists this host's addresses, used to tell a web.address of
	// this host from a remote daemon's. nil uses net.InterfaceAddrs.
	interfaceAddrs func() ([]net.Addr, error)
	// daemonIdentity reads the identity `daemon reload` uses to prove a PID is
	// sermod before signalling it. nil reads /proc.
	daemonIdentity func(pid int) (process.Identity, bool)
	// expectedDaemon returns the executables and real UID a reloaded sermod must
	// have. nil derives them from this sermoctl's own process identity.
	expectedDaemon func() (daemonExpectation, error)
	// signalDaemon delivers the reload signal. nil uses the pidfd signaler.
	signalDaemon func(ctx context.Context, target process.Process, sig syscall.Signal) error
	// FetchEvents is injectable for `sermoctl events` (listing recent events via
	// the daemon web API). Defaults to fetching over HTTP using the config's web
	// address/port (and password for auth if present).
	FetchEvents func(ctx context.Context, cfg *config.Config, service string, limit int) ([]web.Event, error)
	// FetchDaemonServiceState returns the daemon-computed service state, with
	// the reason behind it and the checks that do not pass, when sermod is
	// running and the web API is reachable. ok is false when unavailable.
	FetchDaemonServiceState func(ctx context.Context, cfg *config.Config, service string) (DaemonServiceState, bool)
	// FetchDaemonWatchDetail returns the current daemon-published snapshot for
	// one watch. ok is false when sermod or its web API is unavailable.
	FetchDaemonWatchDetail func(ctx context.Context, cfg *config.Config, watch string) (web.Watch, bool)
	// ProbeDaemonWatch asks the active daemon to run and record one safe manual
	// host-watch sample through the authenticated Web API.
	ProbeDaemonWatch func(ctx context.Context, cfg *config.Config, watch string) (web.ActionResult, error)
	// RefreshDaemon asks the active daemon to run the watches behind one
	// listing now, through the authenticated Web API route path.
	RefreshDaemon func(ctx context.Context, cfg *config.Config, path string) (web.ActionResult, error)
	// PruneEvents is injectable for `sermoctl events clear` and
	// `sermoctl activity clear`. Defaults to pruning the daemon's persisted event
	// feed over HTTP using the config's web address/port (and password for auth if
	// present).
	PruneEvents func(ctx context.Context, cfg *config.Config, before time.Time) (int, error)
	// MountController builds the host mount controller for `sermoctl mount|umount`.
	// nil uses the real host commands and /proc readers.
	MountController func(*config.Config) mountctl.Controller
	// BuildNotifiers constructs delivery targets for explicit CLI notifier tests.
	// nil uses the configured notifier settings, including an optional template.
	BuildNotifiers func(*config.Config) (map[string]notify.Notifier, []string)
	// BuildReportNotifiers constructs delivery targets for ad-hoc CLI reports.
	// nil uses the configured notifiers without applying alert templates.
	BuildReportNotifiers func(*config.Config) (map[string]notify.Notifier, []string)
	// InteractiveUser reports the local logged-in user for an interactive
	// terminal session. Nil uses the process stdin and environment.
	InteractiveUser func() (string, bool)
	// NotifyBlockedAction delivers best-effort terminal notices for blocked
	// manual actions that should alert the interactive operator.
	NotifyBlockedAction func(context.Context, operation.Result, string) error
	// uid and euid report the real and effective user, which `mcp` and
	// `mcp-helper` check. nil reads the process's own.
	uid  func() int
	euid func() int
	// executable reports the program this process runs, which the root MCP
	// helper checks. nil reads the process's own identity.
	executable func() (string, error)
}

type options struct {
	backend    servicemgr.Backend
	json       bool
	quiet      bool
	noCascade  bool   // --no-cascade: act on exactly this service, skip also_apply
	ifRunning  bool   // --if-running: omit stop/restart/reload when the service is not running
	inactive   bool   // --inactive: lock release refuses an active lock
	force      bool   // --force: allow umount -f during `sermoctl umount`
	lazy       bool   // --lazy: allow umount -l during `sermoctl umount`
	kill       bool   // --kill-blockers: allow policy-gated signalling during `sermoctl umount`
	connection bool   // --connection: `sermoctl sessions kill` closes the connection instead of cancelling the statement
	escalate   bool   // --escalate: `sermoctl watch kill` follows SIGTERM with SIGKILL after the grace
	expandBy   string // --by: the size `sermoctl watch expand` grows by instead of then.expand.by
	sudo       bool   // --sudo: `sermoctl mcp` sends each call to the root helper
	mcpClient  string // --client: the mcp client whose access level applies
	help       bool
	version    bool // --version / -V
	timeout    time.Duration
	timeoutSet bool
	config     string
	command    string
	args       []string
	given      []string // the flags on the command line, as "--name"
	// lock command flags
	name        string
	reason      string
	confirm     string
	ttl         time.Duration
	commandArgs []string // tokens after `--`
	// mute flags
	muteFor    time.Duration // --for: how long a mute lasts
	muteForSet bool
	// sla command flags
	series bool          // emit the stored availability series instead of a summary
	since  time.Duration // series lookback window (0 means the command's default)
	// apps/libs/services flags
	long        bool     // show the full raw version string instead of the short one
	notifyNames []string // --notify selection for `services` reports
	// events clear flag
	before string // --before for events clear (RFC3339 or duration)
	// events list flags
	eventLimit int
	// web hash-password flags
	generate bool   // --generate: hash a freshly generated secret and print it once
	stdin    bool   // --stdin: read the password from standard input
	hash     string // --hash: credential format (bcrypt or sha256)
	cost     int    // --cost: bcrypt work factor (0 means the default)
}

// globalPath returns the --config path, or the packaged default.
func (o options) globalPath() string {
	if o.config != "" {
		return o.config
	}
	return config.DefaultGlobalPath
}

// service returns the first positional argument after the command.
func (o options) service() string {
	if len(o.args) == 0 {
		return ""
	}
	return o.args[0]
}

// wrapsCommand reports whether the command runs the tokens after `--`. Any other
// one would drop them and leave the operator believing they ran.
func (o options) wrapsCommand() bool {
	return o.command == commandLock && o.service() != commandLockAcquire && o.service() != commandLockRelease
}

// Main runs sermoctl using process IO.
func Main(ctx context.Context, args []string) int {
	cliApp := App{
		Detector:   servicemgr.NewDetector(),
		NewManager: servicemgr.NewManager,
		LoadConfig: config.Load,
		Env:        os.Getenv,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
		Stdin:      os.Stdin,
	}
	return cliApp.Run(ctx, args)
}

func (a App) withDefaults() App {
	if a.Env == nil {
		a.Env = os.Getenv
	}
	if a.Stdout == nil {
		a.Stdout = io.Discard
	}
	if a.Stderr == nil {
		a.Stderr = io.Discard
	}
	if a.Detector == nil {
		a.Detector = servicemgr.NewDetector()
	}
	if a.NewManager == nil {
		a.NewManager = servicemgr.NewManager
	}
	if a.LoadConfig == nil {
		a.LoadConfig = config.Load
	}
	if a.FetchEvents == nil {
		a.FetchEvents = a.fetchEvents
	}
	if a.FetchDaemonServiceState == nil {
		a.FetchDaemonServiceState = a.fetchDaemonServiceStateWithConfig
	}
	if a.FetchDaemonWatchDetail == nil {
		a.FetchDaemonWatchDetail = a.fetchDaemonWatchDetail
	}
	if a.ProbeDaemonWatch == nil {
		a.ProbeDaemonWatch = a.probeDaemonWatch
	}
	if a.RefreshDaemon == nil {
		a.RefreshDaemon = a.refreshDaemon
	}
	if a.PruneEvents == nil {
		a.PruneEvents = a.pruneDaemonEvents
	}
	a.Runner = execx.RunnerOrDefault(a.Runner)
	if a.BuildNotifiers == nil {
		a.BuildNotifiers = buildConfiguredNotifiers
	}
	if a.BuildReportNotifiers == nil {
		a.BuildReportNotifiers = buildReportNotifiers
	}
	return a
}

func (a App) runActionCommand(ctx context.Context, opts options) int {
	return a.runAction(ctx, opts, opts.command)
}

// Run executes the CLI.
func (a App) Run(ctx context.Context, args []string) int {
	return a.withDefaults().run(ctx, args)
}

type commandHandler func(App, context.Context, options) int

// commandHandlers centralizes command dispatch. Commands with a narrower
// signature adapt here while their implementation stays in its owning module.
var commandHandlers = map[string]commandHandler{
	commandHelp: func(a App, _ context.Context, opts options) int { return runHelp(a, opts) },
	commandVersion: func(a App, _ context.Context, _ options) int {
		fmt.Fprintln(a.Stdout, buildinfo.String())
		return exitSuccess
	},
	commandBackend:   App.runBackend,
	commandStatus:    App.runStatus,
	commandIsActive:  App.runIsActive,
	commandReload:    App.runServiceReload,
	commandStart:     App.runActionCommand,
	commandStop:      App.runActionCommand,
	commandRestart:   App.runActionCommand,
	commandResume:    App.runActionCommand,
	commandRepair:    App.runActionCommand,
	commandPause:     App.runActionCommand,
	commandMount:     App.runMount,
	commandUmount:    App.runUmount,
	commandConfig:    func(a App, _ context.Context, opts options) int { return a.runConfig(opts) },
	commandLocks:     func(a App, _ context.Context, opts options) int { return a.runLocks(opts) },
	commandProcesses: App.runProcesses,
	commandPreflight: App.runPreflight,
	commandDaemon:    App.runDaemon,
	commandNotifier:  App.runNotifier,
	commandWatch:     App.runWatch,
	commandEvents:    App.runEvents,
	commandActivity:  App.runActivity,
	commandApps:      App.runApps,
	commandLibs:      App.runLibs,
	commandPatterns:  func(a App, _ context.Context, opts options) int { return a.runPatterns(opts) },
	commandServices:  App.runServices,
	commandSessions:  App.runSessions,
	commandButton:    App.runButton,
	commandState:     App.runState,
	commandLock:      App.runLock,
	commandUnmonitor: func(a App, ctx context.Context, opts options) int { return a.runMonitor(ctx, opts, true) },
	commandMonitor:   func(a App, ctx context.Context, opts options) int { return a.runMonitor(ctx, opts, false) },
	commandPanic:     App.runPanic,
	commandMute:      func(a App, ctx context.Context, opts options) int { return a.runMute(ctx, opts, true) },
	commandUnmute:    func(a App, ctx context.Context, opts options) int { return a.runMute(ctx, opts, false) },
	commandSLA:       App.runSLA,
	commandMetrics:   App.runMetrics,
	commandWizard:    App.runWizard,
	commandWeb:       func(a App, _ context.Context, opts options) int { return a.runWeb(opts) },

	commandCompletion: func(a App, _ context.Context, opts options) int { return a.runCompletion(opts) },
}

func (a App) run(ctx context.Context, args []string) int {
	// The words of an unfinished line are not yet arguments that parse.
	if len(args) > 0 && args[0] == commandComplete {
		return a.runComplete(args[1:])
	}
	opts, code, done := a.prepareOptions(args)
	if done {
		return code
	}
	return a.dispatchCommand(ctx, opts)
}

func (a App) prepareOptions(args []string) (options, int, bool) {
	opts, err := parseArgs(args)
	if err != nil {
		fmt.Fprintf(a.Stderr, "usage error: %v\n", err)
		writeUsage(a.Stderr)
		return options{}, exitUsage, true
	}
	// `--version`/`-V` is parsed as a global flag (so it is never mistaken for the
	// *value* of another flag, e.g. `lock svc --reason -V`); the `version`
	// subcommand is handled in the command switch below.
	if opts.version {
		fmt.Fprintln(a.Stdout, buildinfo.String())
		return options{}, exitSuccess, true
	}
	if opts.help {
		if opts.command != "" {
			if !writeCommandUsage(a.Stdout, opts.command) {
				fmt.Fprintf(a.Stderr, "usage error: unknown help topic %q\n", opts.command)
				writeUsage(a.Stderr)
				return options{}, exitUsage, true
			}
		} else {
			writeUsage(a.Stdout)
		}
		return options{}, exitSuccess, true
	}
	if opts.timeout <= 0 {
		opts.timeout = defaultTimeout(opts.command)
	}
	if opts.backend == "" {
		envBackend, err := servicemgr.ParseBackend(a.Env(config.EnvBackendOverride))
		if err != nil {
			fmt.Fprintf(a.Stderr, "usage error: %s: %v\n", config.EnvBackendOverride, err)
			return options{}, exitUsage, true
		}
		opts.backend = envBackend
	}
	if msg := opts.misplaced(); msg != "" {
		return options{}, a.commandUsageError(opts.command, msg), true
	}
	return opts, exitSuccess, false
}

// misplaced describes a flag, or a command after `--`, given to a command that
// would ignore it; it is empty when there is none. The help of a command decides
// which flags it takes; the cases before it name the subcommand that does.
func (o options) misplaced() string {
	switch {
	case o.command != commandLock && o.inactive:
		return "--inactive is only supported by " + commandLock + " " + commandLockRelease
	case o.command != commandSessions && o.connection:
		return "--connection is only supported by " + commandSessions + " kill"
	case o.command != commandWatch && o.escalate:
		return "--escalate is only supported by " + commandWatch + " " + commandWatchKill
	case o.command != commandWatch && o.expandBy != "":
		return "--by is only supported by " + commandWatch + " " + commandWatchExpand
	case o.since != 0 && (o.command != commandSLA || !o.series):
		return "--since is only supported by " + commandSLA + " --series"
	case o.muteForSet && o.service() != commandMute && (o.command == commandWatch || o.command == commandNotifier):
		return "--for is only supported by " + o.command + " " + commandMute
	case len(o.commandArgs) > 0 && !o.wrapsCommand():
		return "a command after -- is only supported by " + commandLock + " SERVICE"
	}
	for _, flag := range o.given {
		if slices.Contains(globalFlags(), flag) {
			continue
		}
		if commands := commandsWithFlag(flag); !slices.Contains(commands, o.command) {
			return flag + " is only supported by " + strings.Join(commands, ", ")
		}
	}
	return ""
}

func (a App) dispatchCommand(ctx context.Context, opts options) int {
	// The MCP commands run other commands through Run, so commandHandlers,
	// whose initializer cannot refer back to itself, does not hold them.
	switch opts.command {
	case commandMCP:
		return a.runMCP(ctx, opts)
	case commandMCPHelper:
		return a.runMCPHelper(ctx, opts)
	}
	if handler, ok := commandHandlers[opts.command]; ok {
		return handler(a, ctx, opts)
	}
	if opts.command == "" {
		fmt.Fprintln(a.Stderr, "usage error: missing command")
		writeUsage(a.Stderr)
		return exitUsage
	}
	fmt.Fprintf(a.Stderr, "usage error: unknown command %q\n", opts.command)
	writeUsage(a.Stderr)
	return exitUsage
}

// requireSingleServiceName runs the shared usage guard for commands that take
// exactly one service name: a missing name and extra arguments are usage
// errors. noun names the command in the usage messages.
func (a App) requireSingleServiceName(hasService bool, argCount int, cmd, noun string) int {
	if !hasService {
		return a.commandUsageError(cmd, noun+" requires a service name")
	}
	if argCount > 1 {
		return a.commandUsageError(cmd, noun+" takes exactly one service name")
	}
	return exitSuccess
}

// resolveServiceCommand runs the shared single-service command header: usage
// guards, config load, service canonicalization and resolve. These commands
// name themselves in their usage messages, so cmd is both the command and the
// noun; the multi-word subcommands that need a separate noun (e.g. "lock
// acquire") call requireSingleServiceName directly.
func (a App) resolveServiceCommand(opts options, cmd string) (cfg *config.Config, service string, resolved config.Resolved, code int) {
	if code := a.requireSingleServiceName(opts.service() != "", len(opts.args), cmd, cmd); code != exitSuccess {
		return nil, "", config.Resolved{}, code
	}
	service = opts.service()

	cfg, code = a.loadConfig(opts)
	if cfg == nil {
		return nil, "", config.Resolved{}, code
	}
	service, code = a.canonicalService(opts, cfg, service)
	if code != exitSuccess {
		return nil, "", config.Resolved{}, code
	}
	resolved, code = a.resolveService(opts, cfg, service)
	if code != exitSuccess {
		return nil, "", config.Resolved{}, code
	}
	return cfg, service, resolved, exitSuccess
}

func (a App) reportError(opts options, msg string) {
	if opts.json {
		writeJSON(a.Stdout, map[string]string{cliJSONKeyError: msg})
		return
	}
	fmt.Fprintln(a.Stderr, msg)
}

// fail reports msg and returns the runtime-error exit code — the pairing almost
// every command's error path uses. Commands whose error path returns extra
// values (or a different exit code) keep calling reportError directly.
func (a App) fail(opts options, msg string) int {
	a.reportError(opts, msg)
	return exitRuntimeError
}

// defaultTimeout returns the per-command outer deadline used when --timeout is
// not given. Backend actions can legitimately take much longer than a probe.
func defaultTimeout(command string) time.Duration {
	switch command {
	case commandStart, commandStop, commandRestart, commandReload, commandResume, commandPause, commandRepair, commandMount, commandUmount, commandState:
		return app.DefaultEngineOperationTimeout
	case commandStatus, commandIsActive, commandMetrics:
		// Config loading and control-target resolution are part of a live service
		// query. On large hosts they can legitimately exceed the short probe CLI
		// budget before the init backend is reached. metrics waits for the daemon,
		// which may query the init system for every service first.
		return app.DefaultEngineCheckTimeout
	case commandServices:
		return defaultListCommandTimeout
	default:
		return defaultProbeCommandTimeout
	}
}

// newFlagSet declares every flag of sermoctl over opts. backend and notifyValues
// receive the text of two flags that parseArgs still has to read.
func newFlagSet(opts *options, backend *string, notifyValues *[]string) *pflag.FlagSet {
	fs := pflag.NewFlagSet(cliFlagSetName, pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.SetInterspersed(true)
	fs.BoolVarP(&opts.help, cliFlagHelp, "h", false, "")
	fs.BoolVarP(&opts.version, cliFlagVersion, "V", false, "")
	fs.BoolVar(&opts.json, cliFlagJSON, false, "")
	fs.BoolVarP(&opts.quiet, cliFlagQuiet, "q", false, "")
	fs.BoolVar(&opts.noCascade, cliFlagNoCascade, false, "")
	fs.BoolVar(&opts.ifRunning, cliFlagIfRunning, false, "")
	fs.BoolVar(&opts.inactive, cliFlagInactive, false, "")
	fs.BoolVar(&opts.force, cliFlagForce, false, "")
	fs.BoolVar(&opts.lazy, cliFlagLazy, false, "")
	fs.BoolVar(&opts.kill, cliFlagKill, false, "")
	fs.BoolVar(&opts.connection, cliFlagConnection, false, "")
	fs.BoolVar(&opts.escalate, cliFlagEscalate, false, "")
	fs.StringVar(&opts.expandBy, cliFlagBy, "", "")
	fs.BoolVar(&opts.sudo, cliFlagSudo, false, "")
	fs.StringVar(&opts.mcpClient, cliFlagClient, "", "")
	fs.BoolVar(&opts.series, cliFlagSeries, false, "")
	fs.BoolVar(&opts.long, cliFlagLong, false, "")
	fs.StringArrayVar(notifyValues, cliFlagNotify, nil, "")
	fs.DurationVar(&opts.since, cliFlagSince, 0, "")
	fs.Func(cliFlagBefore, "", func(value string) error {
		if value == "" || opts.before != "" {
			return errors.New("supply exactly one non-empty cutoff")
		}
		opts.before = value
		return nil
	})
	fs.IntVar(&opts.eventLimit, cliFlagLimit, 0, "")
	fs.BoolVar(&opts.generate, cliFlagGenerate, false, "")
	fs.BoolVar(&opts.stdin, cliFlagStdin, false, "")
	fs.StringVar(&opts.hash, cliFlagHash, "", "")
	fs.IntVar(&opts.cost, cliFlagCost, 0, "")
	fs.StringVar(backend, cliFlagBackend, "", "")
	fs.DurationVar(&opts.timeout, cliFlagTimeout, 0, "")
	fs.StringVar(&opts.config, cliFlagConfig, "", "")
	fs.StringVar(&opts.name, cliFlagName, "", "")
	fs.StringVar(&opts.reason, cliFlagReason, "", "")
	fs.StringVar(&opts.confirm, cliFlagConfirm, "", "")
	fs.DurationVar(&opts.ttl, cliFlagTTL, 0, "")
	fs.DurationVar(&opts.muteFor, cliFlagFor, 0, "")
	return fs
}

func parseArgs(args []string) (options, error) {
	opts := options{backend: ""}
	flagArgs, commandArgs := splitCommandArgs(args)
	opts.commandArgs = append(opts.commandArgs, commandArgs...)

	var backend string
	var notifyValues []string
	fs := newFlagSet(&opts, &backend, &notifyValues)
	if err := fs.Parse(flagArgs); err != nil {
		return opts, cliutil.NormalizePflagError(err) //nolint:wrapcheck // the normalized message is printed verbatim as the usage error; wrapping would re-add the pflag prefix noise the helper strips
	}
	if opts.config != "" {
		abs, err := cliutil.AbsPath(cliFlagConfig, opts.config)
		if err != nil {
			return opts, err //nolint:wrapcheck // AbsPath already names the flag and value
		}
		opts.config = abs
	}
	var empty string
	var given []string
	fs.Visit(func(flag *pflag.Flag) {
		given = append(given, "--"+flag.Name)
		if flag.Value.Type() == "string" && flag.Value.String() == "" {
			empty = flag.Name
		}
	})
	// An empty value, often an unset variable of a script, reads as an absent flag:
	// the command would run with its default, --config with the live configuration.
	if empty != "" {
		return opts, fmt.Errorf("--%s needs a value that is not empty", empty)
	}
	opts.given = given
	opts.timeoutSet = fs.Changed(cliFlagTimeout)
	opts.muteForSet = fs.Changed(cliFlagFor)
	// An explicit 0 or negative timeout would silently become the command's
	// default while still counting as an operator override (for example 2s
	// instead of engine.operation_timeout for `watch pause`).
	if opts.timeoutSet && opts.timeout <= 0 {
		return opts, errors.New("--timeout must be a positive duration")
	}
	if fs.Changed(cliFlagSince) && opts.since <= 0 {
		return opts, errors.New("--since must be a positive duration")
	}
	// --limit defaults to 0 (unset → runEvents applies its default). An explicit
	// 0 or negative is rejected rather than silently falling back to the default,
	// which the bare `> 0` guard could not distinguish from "unset".
	if fs.Changed(cliFlagLimit) && opts.eventLimit < 1 {
		return opts, errors.New("--limit must be a positive integer")
	}
	if backend != "" {
		parsedBackend, err := servicemgr.ParseBackend(backend)
		if err != nil {
			return opts, fmt.Errorf("parse backend %q: %w", backend, err)
		}
		opts.backend = parsedBackend
	}
	for _, value := range notifyValues {
		opts.notifyNames = append(opts.notifyNames, splitFlagList(value)...)
	}
	if len(notifyValues) > 0 && len(opts.notifyNames) == 0 {
		return opts, errors.New("--notify needs a notifier name, or all")
	}
	rest := fs.Args()
	if len(rest) > 0 {
		opts.command = rest[0]
		opts.args = append(opts.args, rest[1:]...)
	}
	return opts, nil
}

// splitCommandArgs preserves the lock wrapper convention: everything after a
// literal `--` is a command payload, not another sermoctl flag or argument.
func splitCommandArgs(args []string) (flagArgs, commandArgs []string) {
	if i := slices.Index(args, "--"); i >= 0 {
		return args[:i], args[i+1:]
	}
	return args, nil
}

func writeJSON(w io.Writer, value any) {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value) //nolint:errchkjson // best-effort CLI output of internal result structs; a write error to stdout has no recovery
}

// newTabWriter builds the standard column writer used for CLI tables.
func newTabWriter(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 0, tabwriterPadding, ' ', 0)
}
