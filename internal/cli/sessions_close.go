package cli

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"

	"sermo/internal/config"
	"sermo/internal/web"
)

const (
	commandSessionsClose      = "close"
	commandSessionsCloseEmpty = "close-empty"

	sessionsCloseKindSSH      = web.SessionKindSSH
	sessionsCloseKindSMB      = "smb"
	sessionsCloseKindTerminal = "terminal"

	// sessionsCloseSSHArgCount is `close SERVICE ssh PID`.
	sessionsCloseSSHArgCount = 4
	// sessionsCloseCheckArgCount is `close SERVICE smb|terminal CHECK ID`.
	sessionsCloseCheckArgCount = 5
	// sessionsCloseEmptyArgCount is `close-empty SERVICE CHECK`.
	sessionsCloseEmptyArgCount = 3
)

const sessionsCloseUsage = "sessions close requires SERVICE ssh PID, SERVICE smb CHECK PID or SERVICE terminal CHECK NAME"

// runSessionsClose closes one session the daemon's inventory lists, as the
// sessions panel's close does. sermoctl only names a listed row: it sends the
// identity the inventory displayed, and the daemon re-discovers the session and
// refuses a recycled PID or a changed session instead of closing it.
func (a App) runSessionsClose(ctx context.Context, opts options) int {
	args := opts.args
	if len(args) < sessionsCloseSSHArgCount {
		return a.commandUsageError(commandSessions, sessionsCloseUsage)
	}
	kind := args[2]
	want := sessionsCloseCheckArgCount
	if kind == sessionsCloseKindSSH {
		want = sessionsCloseSSHArgCount
	}
	switch {
	case kind != sessionsCloseKindSSH && kind != sessionsCloseKindSMB && kind != sessionsCloseKindTerminal:
		return a.commandUsageError(commandSessions, fmt.Sprintf("unknown session kind %q: use ssh, smb or terminal", kind))
	case len(args) != want:
		return a.commandUsageError(commandSessions, sessionsCloseUsage)
	}
	pid := 0
	if kind != sessionsCloseKindTerminal {
		var err error
		if pid, err = strconv.Atoi(args[len(args)-1]); err != nil || pid <= 0 {
			return a.commandUsageError(commandSessions, fmt.Sprintf("invalid pid %q", args[len(args)-1]))
		}
	}
	cfg, service, inventory, code := a.sessionsCloseTarget(ctx, opts, args[1])
	if cfg == nil {
		return code
	}
	var path, subject string
	var refusal string
	switch kind {
	case sessionsCloseKindSSH:
		path, subject, refusal = sshSessionClose(inventory, service, pid)
	case sessionsCloseKindSMB:
		path, subject, refusal = smbSessionClose(inventory, service, args[3], pid)
	default:
		path, subject, refusal = terminalSessionClose(inventory, service, args[3], args[4])
	}
	if refusal != "" {
		return a.fail(opts, refusal)
	}
	payload := map[string]any{cliJSONKeyService: service, cliJSONKeyKind: kind, cliJSONKeySession: subject}
	return a.runDaemonControl(ctx, opts, cfg, commandSessions+" "+commandSessionsClose, "close "+subject, path, payload)
}

// runSessionsCloseEmpty stops one configured tmux server the inventory shows
// empty; the daemon proves it still holds no session first.
func (a App) runSessionsCloseEmpty(ctx context.Context, opts options) int {
	if len(opts.args) != sessionsCloseEmptyArgCount {
		return a.commandUsageError(commandSessions, "sessions close-empty requires SERVICE CHECK")
	}
	check := opts.args[2]
	cfg, service, inventory, code := a.sessionsCloseTarget(ctx, opts, opts.args[1])
	if cfg == nil {
		return code
	}
	source, found := findSessionSource(inventory, service, check)
	switch {
	case !found:
		return a.fail(opts, fmt.Sprintf("%s:%s is not a session source the daemon lists; list them with sermoctl sessions %s", service, check, service))
	case source.State != web.SessionSourceAvailable || !source.CanCloseEmpty:
		return a.fail(opts, fmt.Sprintf("%s:%s cannot be closed as empty (state %s)", service, check, source.State))
	}
	subject := fmt.Sprintf("empty %s %s:%s", source.Kind, service, check)
	return a.runDaemonControl(ctx, opts, cfg, commandSessions+" "+commandSessionsCloseEmpty, "close "+subject,
		web.EmptyTerminalSessionClosePath(service, check), map[string]any{cliJSONKeyService: service, cliJSONKeyCheck: check})
}

// sessionsCloseTarget loads the config, resolves the service and reads the
// daemon's current inventory, the only source of a closable identity. A nil
// config means the command already failed with the returned code.
func (a App) sessionsCloseTarget(ctx context.Context, opts options, name string) (*config.Config, string, web.SessionInventory, int) {
	cfg, code := a.loadConfig(opts)
	if cfg == nil {
		return nil, "", web.SessionInventory{}, code
	}
	service, ok := cfg.CanonicalServiceName(name)
	if !ok {
		return nil, "", web.SessionInventory{}, a.fail(opts, fmt.Sprintf("unknown service %q", name))
	}
	inventory, err := a.fetchDaemonSessions(ctx, cfg)
	if err != nil {
		return nil, "", web.SessionInventory{}, a.fail(opts, "sessions close: "+err.Error())
	}
	return cfg, service, inventory, exitSuccess
}

// sshSessionClose finds a listed SSH terminal of service by PID: an attributed
// session or a terminal its source could not attribute but may still close.
func sshSessionClose(inventory web.SessionInventory, service string, pid int) (path, subject, refusal string) {
	for _, row := range inventory.SSH {
		if row.Service == service && row.PID == pid {
			return sshClose(service, pid, row.StartTicks, row.Terminal, row.User, row.ManagedByLogind, row.CanClose)
		}
	}
	for _, source := range inventory.Sources {
		if source.Kind != web.SessionKindSSH || source.Service != service {
			continue
		}
		for _, issue := range source.Issues {
			if issue.PID == pid {
				return sshClose(service, pid, issue.StartTicks, issue.Terminal, issue.User, issue.ManagedByLogind, issue.CanClose)
			}
		}
	}
	return "", "", fmt.Sprintf("pid %d is no SSH session the daemon lists for %s; list them with sermoctl sessions %s", pid, service, service)
}

func sshClose(service string, pid int, startTicks uint64, terminal, user string, managedByLogind, canClose bool) (path, subject, refusal string) {
	subject = fmt.Sprintf("SSH session of %s on %s (pid %d)", sessionsCell(user), terminal, pid)
	if !canClose || startTicks == 0 || terminal == "" {
		return "", subject, subject + " cannot be closed: the daemon has no exact identity for it"
	}
	return web.SSHSessionClosePath(service, pid, startTicks, terminal, managedByLogind), subject, ""
}

// smbSessionClose finds a listed SMB connection of one check by its worker PID.
func smbSessionClose(inventory web.SessionInventory, service, check string, pid int) (path, subject, refusal string) {
	for i := range inventory.SMB {
		row := &inventory.SMB[i]
		if row.Service != service || row.Check != check || row.PID != pid {
			continue
		}
		subject = fmt.Sprintf("SMB connection of %s from %s (pid %d)", sessionsCell(row.User), sessionsCell(row.Client), pid)
		if !row.CanClose || row.Identity == "" {
			return "", subject, subject + " cannot be closed: " + cmp.Or(row.Message, "the daemon has no exact identity for it")
		}
		return web.SMBSessionClosePath(*row), subject, ""
	}
	return "", "", fmt.Sprintf("pid %d is no SMB connection %s:%s lists; list them with sermoctl sessions %s", pid, service, check, service)
}

// terminalSessionClose finds a listed tmux or screen session of one check by
// name. A name shared by sessions of several users or multiplexers is refused:
// the command closes exactly one session or none.
func terminalSessionClose(inventory web.SessionInventory, service, check, name string) (path, subject, refusal string) {
	var matches []web.TerminalSession
	for _, row := range inventory.Terminal {
		if row.Service == service && row.Check == check && row.Name == name {
			matches = append(matches, row)
		}
	}
	switch len(matches) {
	case 0:
		return "", "", fmt.Sprintf("%q is no terminal session %s:%s lists; list them with sermoctl sessions %s", name, service, check, service)
	case 1:
	default:
		owners := make([]string, 0, len(matches))
		for _, row := range matches {
			owners = append(owners, row.Multiplexer+" of "+row.User)
		}
		return "", "", fmt.Sprintf("%d terminal sessions of %s:%s are named %q (%s); close the one you mean from the dashboard",
			len(matches), service, check, name, strings.Join(owners, ", "))
	}
	row := matches[0]
	subject = fmt.Sprintf("%s session %s of %s", row.Multiplexer, row.Name, sessionsCell(row.User))
	if !row.CanClose || row.Identity == "" {
		return "", subject, subject + " cannot be closed: the daemon has no exact identity for it"
	}
	return web.TerminalSessionClosePath(row), subject, ""
}

func findSessionSource(inventory web.SessionInventory, service, check string) (web.SessionSource, bool) {
	for _, source := range inventory.Sources {
		if source.Service == service && source.Check == check {
			return source, true
		}
	}
	return web.SessionSource{}, false
}
