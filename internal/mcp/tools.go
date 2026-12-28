// Package mcp serves sermoctl commands to MCP clients. Each tool is one
// sermoctl command line built from validated arguments and allowed by the
// level the `mcp` block of sermo.yml gives the client; the helper runs it
// through the same code, gates and events as an operator's sermoctl.
package mcp

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"sermo/internal/cfgval"
	"sermo/internal/mcpaccess"
)

const (
	// maxRequest bounds an MCP input frame, a helper request and the
	// arguments of one tool.
	maxRequest = 16 << 10
	// maxArgument bounds one argument value.
	maxArgument = 256
	// maxLimit bounds the events a request may list.
	maxLimit = 500
	// maxNumberDigits bounds a PID or statement id.
	maxNumberDigits = 18
	jsonFlag        = "--json"
	argTrue         = "true"
	argFalse        = "false"
)

// Tool names.
const (
	toolServices         = "services"
	toolServiceStatus    = "service_status"
	toolWatchStatus      = "watch_status"
	toolEvents           = "events"
	toolSLA              = "sla"
	toolLocks            = "locks"
	toolNotifiers        = "notifiers"
	toolMounts           = "mounts"
	toolPanicStatus      = "panic_status"
	toolInventory        = "inventory"
	toolPreflight        = "preflight"
	toolConfigValidate   = "config_validate"
	toolSessions         = "sessions"
	toolProcesses        = "processes"
	toolServiceControl   = "service_control"
	toolWatchControl     = "watch_control"
	toolNotifierControl  = "notifier_control"
	toolInventoryRefresh = "inventory_refresh"
	toolMountAlert       = "mount_alert"
	toolServiceAction    = "service_action"
	toolWatchAction      = "watch_action"
	toolSessionClose     = "session_close"
	toolQueryKill        = "query_kill"
	toolMountAction      = "mount_action"
	toolButton           = "button"
	toolPanic            = "panic"
	toolLockRelease      = "lock_release"
	toolDaemonReload     = "daemon_reload"
)

// Parameter names, shared by the tools that take them.
const (
	paramService      = "service"
	paramWatch        = "watch"
	paramTarget       = "target"
	paramLimit        = "limit"
	paramSeries       = "series"
	paramSince        = "since"
	paramKind         = "kind"
	paramAction       = "action"
	paramFor          = "for"
	paramNotifier     = "notifier"
	paramNoCascade    = "no_cascade"
	paramIfRunning    = "if_running"
	paramBy           = "by"
	paramConfirm      = "confirm"
	paramPID          = "pid"
	paramEscalate     = "escalate"
	paramCheck        = "check"
	paramName         = "name"
	paramID           = "id"
	paramConnection   = "connection"
	paramForce        = "force"
	paramLazy         = "lazy"
	paramKillBlockers = "kill_blockers"
	paramButton       = "button"
	paramState        = "state"
)

// The sermoctl words the tools build; the CLI owns them, and a tool test runs
// every command line through the CLI's own parser.
const (
	wordMute         = "mute"
	wordUnmute       = "unmute"
	wordMonitor      = "monitor"
	wordUnmonitor    = "unmonitor"
	wordRefresh      = "refresh"
	wordProbe        = "probe"
	wordApps         = "apps"
	wordLibs         = "libs"
	wordMount        = "mount"
	wordUmount       = "umount"
	wordStatus       = "status"
	wordList         = "list"
	wordAlert        = "alert"
	wordClose        = "close"
	wordCloseEmpty   = "close-empty"
	wordSessions     = "sessions"
	wordWatch        = "watch"
	wordNotifier     = "notifier"
	wordKill         = "kill"
	wordPause        = "pause"
	wordResume       = "resume"
	wordExpand       = "expand"
	wordReplication  = "replication-start"
	wordStart        = "start"
	wordStop         = "stop"
	wordRestart      = "restart"
	wordReload       = "reload"
	wordPanic        = "panic"
	sessionKindSSH   = "ssh"
	sessionKindSMB   = "smb"
	sessionKindTerm  = "terminal"
	sessionKindEmpty = "empty"
)

var errRequest = errors.New("invalid request")

type valueKind int

const (
	// kindName is a target: a service, watch, notifier, check, session, lock,
	// button or mount. It never starts with "-", which the CLI would read as
	// a flag, and holds no control character.
	kindName valueKind = iota
	kindNumber
	kindLimit
	kindDuration
	kindSize
	kindBool
	kindChoice
)

// Param is one argument of a tool. Every value is a string.
type Param struct {
	Name        string
	Description string
	Choices     []string
	// Reserved are the subcommands the CLI would read in this position.
	Reserved []string
	Kind     valueKind
	Required bool
}

// Definition is one tool: the level it needs and the command line it builds.
type Definition struct {
	build func(args map[string]string) ([]string, error)
	// observes reports whether a call of a write or admin tool only looks, as a
	// probe does, so that exit code 1 is what it found and not a failure. Nil
	// when the tool always acts, and for the read and backup tools, which never do.
	observes    func(args map[string]string) bool
	Name        string
	Description string
	Params      []Param
	Level       mcpaccess.Level
}

// failed reports whether a command that ended with exit is an error for the
// client.
func (d Definition) failed(args map[string]string, exit int) bool {
	if exit != exitFinding {
		return exit != 0
	}
	return d.Level >= mcpaccess.Write && (d.observes == nil || !d.observes(args))
}

func nameParam(param, description string, required bool, reserved ...string) Param {
	return Param{Name: param, Description: description, Kind: kindName, Required: required, Reserved: reserved}
}

func choiceParam(param, description string, choices ...string) Param {
	return Param{Name: param, Description: description, Kind: kindChoice, Required: true, Choices: choices}
}

func boolParam(param, description string) Param {
	return Param{Name: param, Description: description + ` ("true" or "false")`, Kind: kindBool}
}

func serviceParam() Param {
	return nameParam(paramService, "Configured service name, as `services` lists it.", true)
}

func watchParam() Param {
	return nameParam(paramWatch, "Configured watch name, as `events` reports it; a service's own watch is `service:watch`.", true)
}

func forParam() Param {
	return Param{Name: paramFor, Description: "How long a mute lasts, 1m to 24h (default 1h). Only with action mute.", Kind: kindDuration}
}

// definitions lists every tool; the policy decides which ones a client sees.
func definitions() []Definition {
	return slices.Concat(readDefinitions(), backupDefinitions(), writeDefinitions(), adminDefinitions())
}

func readDefinitions() []Definition {
	return []Definition{
		{
			Name: toolServices, Level: mcpaccess.Read,
			Description: "List the configured services (init units, Docker containers, VMs) with their state.",
			build:       fixed("services"),
		},
		{
			Name: toolServiceStatus, Level: mcpaccess.Read,
			Description: "Read one service's state, the reason behind it and its failing checks.",
			Params:      []Param{serviceParam()},
			build:       func(a map[string]string) ([]string, error) { return []string{wordStatus, a[paramService]}, nil },
		},
		{
			Name: toolWatchStatus, Level: mcpaccess.Read,
			Description: "Read one watch's state, alarm, last readings and next check time.",
			Params:      []Param{watchParam()},
			build: func(a map[string]string) ([]string, error) {
				return []string{wordWatch, wordStatus, a[paramWatch]}, nil
			},
		},
		{
			Name: toolEvents, Level: mcpaccess.Read,
			Description: "List recent events, for the host or one service, with outcome and severity.",
			Params: []Param{
				nameParam(paramService, "Only the events of this service.", false, "clear"),
				{Name: paramLimit, Description: "How many events, 1 to 500.", Kind: kindLimit},
			},
			build: buildEvents,
		},
		{
			Name: toolSLA, Level: mcpaccess.Read,
			Description: "Read availability windows of every service and availability watch, or one; with series, its stored series.",
			Params: []Param{
				nameParam(paramTarget, "A service or availability watch; required with series.", false),
				boolParam(paramSeries, "Return the stored series instead of the summary."),
				{Name: paramSince, Description: "Series lookback, such as 24h (the default) or 168h.", Kind: kindDuration},
			},
			build: buildSLA,
		},
		{
			Name: toolLocks, Level: mcpaccess.Read,
			Description: "List a service's named runtime locks. The lock of a running operation is not among them.",
			Params:      []Param{serviceParam()},
			build:       func(a map[string]string) ([]string, error) { return []string{"locks", a[paramService]}, nil },
		},
		{
			Name: toolNotifiers, Level: mcpaccess.Read,
			Description: "List the configured notifiers: type and enabled, disabled or muted.",
			build:       fixed(wordNotifier, wordList),
		},
		{
			Name: toolMounts, Level: mcpaccess.Read,
			Description: "List the configured mounts, or read one by name or absolute path.",
			Params:      []Param{nameParam(paramTarget, "A configured mount name or absolute path.", false)},
			build: func(a map[string]string) ([]string, error) {
				if a[paramTarget] == "" {
					return []string{wordMount, wordList}, nil
				}
				return []string{wordMount, wordStatus, a[paramTarget]}, nil
			},
		},
		{
			Name: toolPanicStatus, Level: mcpaccess.Read,
			Description: "Tell whether panic mode suspends hooks, alerts and automatic remediation.",
			build:       fixed(wordPanic, wordStatus),
		},
		{
			Name: toolInventory, Level: mcpaccess.Read,
			Description: "List the installed catalog applications or libraries with their versions.",
			Params:      []Param{choiceParam(paramKind, "apps or libs.", wordApps, wordLibs)},
			build:       func(a map[string]string) ([]string, error) { return []string{a[paramKind]}, nil },
		},
	}
}

func backupDefinitions() []Definition {
	return []Definition{
		{
			Name: toolSessions, Level: mcpaccess.Backup,
			Description: "List SSH, tmux/screen and SMB sessions and running database statements: users, client addresses and SQL text.",
			Params:      []Param{nameParam(paramService, "Only the sessions of this service.", false)},
			build: func(a map[string]string) ([]string, error) {
				return appendIf([]string{wordSessions, wordList}, a[paramService]), nil
			},
		},
		{
			Name: toolProcesses, Level: mcpaccess.Backup,
			Description: "List a service's processes with their full command lines, which can carry secrets.",
			Params:      []Param{serviceParam()},
			build:       func(a map[string]string) ([]string, error) { return []string{"processes", a[paramService]}, nil },
		},
		{
			Name: toolConfigValidate, Level: mcpaccess.Backup,
			Description: "Validate the whole Sermo configuration and list its issues, which can quote configured values.",
			build:       fixed("config", "validate"),
		},
	}
}

func writeDefinitions() []Definition {
	return []Definition{
		{
			Name: toolServiceControl, Level: mcpaccess.Write,
			Description: "Pause or resume a service's monitoring and remediation, or mute its notifications. Reversible; stops no service.",
			Params: []Param{
				choiceParam(paramAction, "The control.", wordMonitor, wordUnmonitor, wordMute, wordUnmute),
				serviceParam(), forParam(),
			},
			build: func(a map[string]string) ([]string, error) {
				return withFor([]string{a[paramAction], a[paramService]}, a)
			},
		},
		{
			Name: toolWatchControl, Level: mcpaccess.Write,
			Description: "Pause, resume, mute, unmute or silence a watch, take one probe sample, or refresh watches now (every one without watch).",
			Params: []Param{
				choiceParam(paramAction, "The control.", wordMonitor, wordUnmonitor, wordMute, wordUnmute, "silence", wordProbe, wordRefresh),
				nameParam(paramWatch, "The watch; optional only for refresh.", false),
				forParam(),
			},
			build:    buildWatchControl,
			observes: func(a map[string]string) bool { return a[paramAction] == wordProbe },
		},
		{
			Name: toolNotifierControl, Level: mcpaccess.Write,
			Description: "Send a test message through a notifier, or mute or unmute everything it sends.",
			Params: []Param{
				choiceParam(paramAction, "The control.", "test", wordMute, wordUnmute),
				nameParam(paramNotifier, "Notifier name, as `notifiers` lists it.", true),
				forParam(),
			},
			build: func(a map[string]string) ([]string, error) {
				return withFor([]string{wordNotifier, a[paramAction], a[paramNotifier]}, a)
			},
		},
		{
			Name: toolInventoryRefresh, Level: mcpaccess.Write,
			Description: "Re-inspect every installed application or library now.",
			Params:      []Param{choiceParam(paramKind, "apps or libs.", wordApps, wordLibs)},
			build:       func(a map[string]string) ([]string, error) { return []string{a[paramKind], wordRefresh}, nil },
		},
		{
			Name: toolPreflight, Level: mcpaccess.Write,
			Description: "Run a service's preflight checks, its configured commands included, without starting or stopping it.",
			Params:      []Param{serviceParam()},
			build:       func(a map[string]string) ([]string, error) { return []string{"preflight", a[paramService]}, nil },
			observes:    func(map[string]string) bool { return true },
		},
		{
			Name: toolMountAlert, Level: mcpaccess.Write,
			Description: "Send a console message to the logged-in users whose processes keep a configured mount busy.",
			Params:      []Param{nameParam(paramTarget, "A configured mount name or absolute path.", true)},
			build: func(a map[string]string) ([]string, error) {
				return []string{wordMount, wordAlert, a[paramTarget]}, nil
			},
		},
	}
}

func adminDefinitions() []Definition {
	return []Definition{
		{
			Name: toolServiceAction, Level: mcpaccess.Admin,
			Description: "Start, stop, restart, reload, pause, resume or repair a service through Sermo's operation engine (guards, locks, preflight).",
			Params: []Param{
				choiceParam(paramAction, "The operation.", wordStart, wordStop, wordRestart, wordReload, wordPause, wordResume, "repair"),
				serviceParam(),
				boolParam(paramNoCascade, "Act on this service alone, without its also_apply targets; start, stop and restart."),
				boolParam(paramIfRunning, "Do nothing when the service is not running; stop, restart and reload."),
			},
			build: buildServiceAction,
		},
		{
			Name: toolWatchAction, Level: mcpaccess.Admin,
			Description: "Grow a storage watch's volume, start a stopped replication, pause or resume a RAID resync, or kill a process an unowned-process watch lists.",
			Params: []Param{
				choiceParam(paramAction, "The operation.", wordExpand, wordReplication, wordPause, wordResume, wordKill),
				watchParam(),
				{Name: paramBy, Description: "expand: the growth with a K/M/G/T suffix, up to expand_control.max; then.expand.by without it.", Kind: kindSize},
				nameParam(paramConfirm, "pause: the md array the watch reports, such as md0.", false),
				{Name: paramPID, Description: "kill: the PID the watch lists.", Kind: kindNumber},
				boolParam(paramEscalate, "kill: follow SIGTERM with SIGKILL after the grace."),
			},
			build: buildWatchAction,
		},
		{
			Name: toolSessionClose, Level: mcpaccess.Admin,
			Description: "Close one session the sessions tool lists: an SSH terminal by PID, an SMB connection by worker PID, a tmux/screen session by name, or an empty tmux server.",
			Params: []Param{
				serviceParam(),
				choiceParam(paramKind, "ssh, smb, terminal or empty.", sessionKindSSH, sessionKindSMB, sessionKindTerm, sessionKindEmpty),
				nameParam(paramCheck, "smb, terminal and empty: the check that lists the session.", false),
				{Name: paramPID, Description: "ssh and smb: the PID the inventory lists.", Kind: kindNumber},
				nameParam(paramName, "terminal: the session name.", false),
			},
			build: buildSessionClose,
		},
		{
			Name: toolQueryKill, Level: mcpaccess.Admin,
			Description: "Cancel one running database statement the sessions tool lists, or close its connection.",
			Params: []Param{
				serviceParam(), watchParam(),
				{Name: paramID, Description: "The statement id the inventory lists.", Kind: kindNumber, Required: true},
				boolParam(paramConnection, "Close the statement's connection instead of cancelling it."),
			},
			build: func(a map[string]string) ([]string, error) {
				argv := []string{wordSessions, wordKill, a[paramService], a[paramWatch], a[paramID]}
				return appendFlag(argv, a[paramConnection], "--connection"), nil
			},
		},
		{
			Name: toolMountAction, Level: mcpaccess.Admin,
			Description: "Mount or unmount an fstab mount, by its sermo.yml mount name or its path; umount can allow umount -f, -l and policy-gated blocker kills.",
			Params: []Param{
				choiceParam(paramAction, "mount or umount.", wordMount, wordUmount),
				nameParam(paramTarget, "A configured mount name or absolute path.", true, wordStatus, wordList, wordAlert),
				boolParam(paramForce, "umount: allow umount -f after the normal unmount fails."),
				boolParam(paramLazy, "umount: allow umount -l as the last fallback."),
				boolParam(paramKillBlockers, "umount: signal blockers that match mount.stop_policy.kill_only_if."),
			},
			build: buildMountAction,
		},
		{
			Name: toolButton, Level: mcpaccess.Admin,
			Description: "Run one of a service's configured operator buttons.",
			Params:      []Param{serviceParam(), nameParam(paramButton, "The button name.", true)},
			build: func(a map[string]string) ([]string, error) {
				return []string{"button", a[paramService], a[paramButton]}, nil
			},
		},
		{
			Name: toolPanic, Level: mcpaccess.Admin,
			Description: "Turn panic mode on (suspend hooks, alerts and automatic remediation daemon-wide) or off.",
			Params:      []Param{choiceParam(paramState, "on or off.", "on", "off")},
			build:       func(a map[string]string) ([]string, error) { return []string{wordPanic, a[paramState]}, nil },
		},
		{
			Name: toolLockRelease, Level: mcpaccess.Admin,
			Description: "Release a service's stale or expired named runtime lock; an active lock, such as a running backup's, is refused.",
			Params:      []Param{serviceParam(), nameParam(paramName, "The lock name; the service's default lock without it.", false)},
			build: func(a map[string]string) ([]string, error) {
				return appendOption([]string{"lock", "release", a[paramService], "--inactive"}, a[paramName], "--name"), nil
			},
		},
		{
			Name: toolDaemonReload, Level: mcpaccess.Admin,
			Description: "Make sermod reload its configuration; services are not restarted.",
			build:       fixed("daemon", "reload"),
		},
	}
}

func fixed(words ...string) func(map[string]string) ([]string, error) {
	return func(map[string]string) ([]string, error) { return slices.Clone(words), nil }
}

func appendIf(argv []string, value string) []string {
	if value == "" {
		return argv
	}
	return append(argv, value)
}

func appendFlag(argv []string, value, flag string) []string {
	if value == argTrue {
		return append(argv, flag)
	}
	return argv
}

// appendOption adds flag=value when value is set.
func appendOption(argv []string, value, flag string) []string {
	if value == "" {
		return argv
	}
	return append(argv, flag+"="+value)
}

func withFor(argv []string, a map[string]string) ([]string, error) {
	if err := onlyFor(a, []string{wordMute}, paramFor); err != nil {
		return nil, err
	}
	return appendOption(argv, a[paramFor], "--for"), nil
}

// onlyFor refuses params, set to anything but false, unless the action is one
// of the actions they belong to.
func onlyFor(a map[string]string, actions []string, params ...string) error {
	if slices.Contains(actions, a[paramAction]) {
		return nil
	}
	for _, param := range params {
		if a[param] != "" && a[param] != argFalse {
			return fmt.Errorf("%w: %s is only for %s", errRequest, param, strings.Join(actions, ", "))
		}
	}
	return nil
}

func buildEvents(a map[string]string) ([]string, error) {
	return appendOption(appendIf([]string{"events"}, a[paramService]), a[paramLimit], "--limit"), nil
}

func buildSLA(a map[string]string) ([]string, error) {
	if a[paramSeries] != argTrue {
		if a[paramSince] != "" {
			return nil, fmt.Errorf("%w: since is only for series", errRequest)
		}
		return appendIf([]string{"sla"}, a[paramTarget]), nil
	}
	if a[paramTarget] == "" {
		return nil, fmt.Errorf("%w: series needs a target", errRequest)
	}
	return append(appendOption([]string{"sla", "--series"}, a[paramSince], "--since"), a[paramTarget]), nil
}

func buildWatchControl(a map[string]string) ([]string, error) {
	if a[paramWatch] == "" && a[paramAction] != wordRefresh {
		return nil, fmt.Errorf("%w: missing watch", errRequest)
	}
	return withFor(appendIf([]string{wordWatch, a[paramAction]}, a[paramWatch]), a)
}

func buildServiceAction(a map[string]string) ([]string, error) {
	if err := onlyFor(a, []string{wordStart, wordStop, wordRestart}, paramNoCascade); err != nil {
		return nil, err
	}
	if err := onlyFor(a, []string{wordStop, wordRestart, wordReload}, paramIfRunning); err != nil {
		return nil, err
	}
	argv := appendFlag([]string{a[paramAction], a[paramService]}, a[paramNoCascade], "--no-cascade")
	return appendFlag(argv, a[paramIfRunning], "--if-running"), nil
}

func buildWatchAction(a map[string]string) ([]string, error) {
	action := a[paramAction]
	for _, err := range []error{
		onlyFor(a, []string{wordExpand}, paramBy),
		onlyFor(a, []string{wordPause}, paramConfirm),
		onlyFor(a, []string{wordKill}, paramPID, paramEscalate),
	} {
		if err != nil {
			return nil, err
		}
	}
	argv := []string{wordWatch, action, a[paramWatch]}
	switch action {
	case wordExpand:
		argv = appendOption(argv, a[paramBy], "--by")
	case wordPause:
		if a[paramConfirm] == "" {
			return nil, fmt.Errorf("%w: pause needs confirm, the md array the watch reports", errRequest)
		}
		argv = append(argv, "--confirm="+a[paramConfirm])
	case wordKill:
		if a[paramPID] == "" {
			return nil, fmt.Errorf("%w: kill needs pid", errRequest)
		}
		argv = appendFlag(append(argv, a[paramPID]), a[paramEscalate], "--escalate")
	}
	return argv, nil
}

func buildSessionClose(a map[string]string) ([]string, error) {
	service, check, pid, session := a[paramService], a[paramCheck], a[paramPID], a[paramName]
	need := func(kind string, wanted map[string]bool) error {
		for param, value := range map[string]string{paramCheck: check, paramPID: pid, paramName: session} {
			switch {
			case wanted[param] && value == "":
				return fmt.Errorf("%w: %s needs %s", errRequest, kind, param)
			case !wanted[param] && value != "":
				return fmt.Errorf("%w: %s takes no %s", errRequest, kind, param)
			}
		}
		return nil
	}
	switch kind := a[paramKind]; kind {
	case sessionKindSSH:
		return []string{wordSessions, wordClose, service, sessionKindSSH, pid}, need(kind, map[string]bool{paramPID: true})
	case sessionKindSMB:
		return []string{wordSessions, wordClose, service, sessionKindSMB, check, pid}, need(kind, map[string]bool{paramCheck: true, paramPID: true})
	case sessionKindTerm:
		return []string{wordSessions, wordClose, service, sessionKindTerm, check, session}, need(kind, map[string]bool{paramCheck: true, paramName: true})
	default:
		return []string{wordSessions, wordCloseEmpty, service, check}, need(kind, map[string]bool{paramCheck: true})
	}
}

func buildMountAction(a map[string]string) ([]string, error) {
	if a[paramAction] == wordMount {
		if err := onlyFor(a, []string{wordUmount}, paramForce, paramLazy, paramKillBlockers); err != nil {
			return nil, err
		}
		return []string{wordMount, a[paramTarget]}, nil
	}
	argv := []string{wordUmount, a[paramTarget]}
	argv = appendFlag(argv, a[paramForce], "--force")
	argv = appendFlag(argv, a[paramLazy], "--lazy")
	return appendFlag(argv, a[paramKillBlockers], "--kill-blockers"), nil
}

// Lookup finds a tool by name.
func Lookup(tool string) (Definition, bool) {
	all := definitions()
	index := slices.IndexFunc(all, func(d Definition) bool { return d.Name == tool })
	if index < 0 {
		return Definition{}, false
	}
	return all[index], true
}

// Command validates args and returns the sermoctl command line, without the
// program name; --json comes first so every command answers in JSON.
func (d Definition) Command(args map[string]string) ([]string, error) {
	for key, value := range args {
		param, known := d.param(key)
		if !known {
			return nil, fmt.Errorf("%w: %s takes no argument %q", errRequest, d.Name, key)
		}
		if err := param.check(value); err != nil {
			return nil, err
		}
	}
	for _, param := range d.Params {
		if param.Required && args[param.Name] == "" {
			return nil, fmt.Errorf("%w: missing %s", errRequest, param.Name)
		}
	}
	argv, err := d.build(args)
	if err != nil {
		return nil, err
	}
	return append([]string{jsonFlag}, argv...), nil
}

func (d Definition) param(key string) (Param, bool) {
	index := slices.IndexFunc(d.Params, func(p Param) bool { return p.Name == key })
	if index < 0 {
		return Param{}, false
	}
	return d.Params[index], true
}

func (p Param) check(value string) error {
	if value == "" || len(value) > maxArgument || !utf8.ValidString(value) || strings.ContainsFunc(value, hidden) {
		return fmt.Errorf("%w: %s must be 1 to %d printable bytes", errRequest, p.Name, maxArgument)
	}
	switch p.Kind {
	case kindName:
		if strings.HasPrefix(value, "-") || slices.Contains(p.Reserved, value) {
			return fmt.Errorf("%w: %s %q is not a valid name", errRequest, p.Name, value)
		}
	case kindNumber:
		if n, err := strconv.ParseUint(value, 10, 64); err != nil || n == 0 || len(value) > maxNumberDigits {
			return fmt.Errorf("%w: %s must be a positive integer", errRequest, p.Name)
		}
	case kindLimit:
		if n, err := strconv.Atoi(value); err != nil || n < 1 || n > maxLimit {
			return fmt.Errorf("%w: %s must be 1 to %d", errRequest, p.Name, maxLimit)
		}
	case kindDuration:
		if d, ok := cfgval.ParseDuration(value); !ok || d <= 0 {
			return fmt.Errorf("%w: %s must be a positive duration such as 30m or 2h", errRequest, p.Name)
		}
	case kindSize:
		if _, ok := cfgval.PositiveByteSize(value); !ok {
			return fmt.Errorf("%w: %s must be a positive size with a K/M/G/T suffix (e.g. 10G)", errRequest, p.Name)
		}
	case kindBool:
		if value != argTrue && value != argFalse {
			return fmt.Errorf("%w: %s must be \"true\" or \"false\"", errRequest, p.Name)
		}
	case kindChoice:
		if !slices.Contains(p.Choices, value) {
			return fmt.Errorf("%w: %s must be one of %s", errRequest, p.Name, strings.Join(p.Choices, ", "))
		}
	}
	return nil
}

// Schema is the tool's input schema; the helper validates every argument
// again, whatever the client sent.
func (d Definition) Schema() map[string]any {
	properties := make(map[string]any, len(d.Params))
	var required []string
	for _, param := range d.Params {
		field := map[string]any{"type": "string", "minLength": 1, "maxLength": maxArgument, "description": param.Description}
		switch param.Kind {
		case kindChoice:
			field["enum"] = param.Choices
		case kindBool:
			field["enum"] = []string{argTrue, argFalse}
		case kindName, kindNumber, kindLimit, kindDuration, kindSize:
		}
		properties[param.Name] = field
		if param.Required {
			required = append(required, param.Name)
		}
	}
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}
