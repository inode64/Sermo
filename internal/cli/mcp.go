package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"sermo/internal/buildinfo"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/mcp"
	"sermo/internal/process"
)

const (
	// commandMCP serves sermoctl to MCP clients on standard input and output.
	commandMCP = "mcp"
	// commandMCPHelper answers one MCP request; `sermoctl mcp --sudo` runs it
	// as root.
	commandMCPHelper = mcp.HelperCommand
)

// sudoIdentity are the variables a command run by the root helper keeps: the
// account behind sudo, for the access log and blocked-action notices.
func sudoIdentity() []string { return []string{"SUDO_USER", "SUDO_UID", "LOGNAME", "USER"} }

// runMCP serves the tools the `mcp` block grants, as an unprivileged account;
// --sudo sends each call to the root helper.
func (a App) runMCP(ctx context.Context, opts options) int {
	if len(opts.args) > 0 {
		return a.commandUsageError(commandMCP, "mcp takes no arguments")
	}
	if a.geteuid() == 0 || a.getuid() != a.geteuid() {
		return a.fail(opts, "mcp: run it as an unprivileged account; --sudo runs each call through the restricted root helper")
	}
	var call mcp.Caller
	if opts.sudo {
		if opts.config != "" {
			return a.commandUsageError(commandMCP, "--config cannot choose the configuration of the root helper, which reads "+config.DefaultGlobalPath)
		}
		runner, ok := a.Runner.(execx.InputEnvRunner)
		if !ok {
			return a.fail(opts, "mcp: the command runner cannot pass a request to sudo")
		}
		call = mcp.SudoCaller(runner, opts.mcpClient)
	} else {
		helper, code, err := a.mcpHelper(opts, false)
		if err != nil {
			fmt.Fprintf(a.Stderr, "mcp: %v\n", err)
			return code
		}
		call = helper.Caller()
	}
	listed, err := call(ctx, mcp.Request{})
	switch {
	case err != nil:
		return a.fail(opts, "mcp: "+err.Error())
	case listed.Error != "":
		return a.fail(opts, "mcp: "+listed.Error)
	}
	server, err := mcp.NewServer(buildinfo.Short(), listed.Tools, call)
	if err != nil {
		return a.fail(opts, "mcp: "+err.Error())
	}
	stdin := a.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	if err := mcp.Serve(ctx, server, stdin, a.Stdout); err != nil {
		fmt.Fprintf(a.Stderr, "mcp: %v\n", err)
		return exitRuntimeError
	}
	return exitSuccess
}

// runMCPHelper answers one request read from standard input. Run by root
// through sudo it is the privilege boundary: it reads the system
// configuration and checks the request against its mcp block again.
func (a App) runMCPHelper(ctx context.Context, opts options) int {
	if len(opts.args) > 0 || opts.sudo {
		return a.commandUsageError(commandMCPHelper, "mcp-helper takes only --client; it reads one request on standard input")
	}
	if a.getuid() != a.geteuid() {
		return a.fail(opts, "mcp-helper: setuid execution is not supported")
	}
	privileged := a.geteuid() == 0
	if privileged && opts.config != "" {
		return a.commandUsageError(commandMCPHelper, "--config cannot choose the configuration of the root helper, which reads "+config.DefaultGlobalPath)
	}
	// A helper that cannot serve still answers, so the client reads why.
	refuse := func(code int, err error) int {
		fmt.Fprintf(a.Stderr, "mcp-helper: %v\n", err)
		_ = mcp.WriteReply(a.Stdout, mcp.Reply{Error: err.Error()})
		return code
	}
	helper, code, err := a.mcpHelper(opts, privileged)
	if err != nil {
		return refuse(code, err)
	}
	if privileged {
		audit, closeAudit, err := mcp.SyslogAuditor(strings.TrimSpace(a.Env("SUDO_UID")))
		if err != nil {
			return refuse(exitRuntimeError, err)
		}
		defer closeAudit()
		helper.Audit = audit
	}
	stdin := a.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	if err := helper.Serve(ctx, stdin, a.Stdout); err != nil {
		fmt.Fprintf(a.Stderr, "mcp-helper: %v\n", err)
		return exitRuntimeError
	}
	return exitSuccess
}

// mcpHelper builds the helper from the configuration. A privileged helper
// first checks that only root can change the program running as root, wherever
// the sudoers rule put it, and the configuration it reads.
func (a App) mcpHelper(opts options, privileged bool) (mcp.Helper, int, error) {
	if privileged {
		self, err := a.ownExecutable()
		if err != nil {
			return mcp.Helper{}, exitRuntimeError, err
		}
		for _, path := range []string{self, config.DefaultGlobalPath} {
			if err := mcp.TrustedPath(path); err != nil {
				return mcp.Helper{}, exitConfigInvalid, fmt.Errorf("refuse an untrusted path: %w", err)
			}
		}
	}
	cfg, err := a.LoadConfig(opts.globalPath())
	if err != nil {
		return mcp.Helper{}, configLoadExit(err), fmt.Errorf("load %s: %w; run sermoctl config validate", opts.globalPath(), err)
	}
	nested := a
	if privileged {
		nested.Env = keepEnv(a.Env, sudoIdentity())
	}
	run := func(ctx context.Context, argv []string, stdout, stderr io.Writer) int {
		command := nested
		command.Stdout, command.Stderr, command.Stdin = stdout, stderr, strings.NewReader("")
		if opts.config != "" {
			argv = append([]string{"--" + cliFlagConfig + "=" + opts.config}, argv...)
		}
		return command.Run(ctx, argv)
	}
	return mcp.Helper{Policy: cfg.Global.MCPPolicy(), Client: opts.mcpClient, Run: run}, exitSuccess, nil
}

// keepEnv returns an environment that answers only names.
func keepEnv(env func(string) string, names []string) func(string) string {
	return func(name string) string {
		if slices.Contains(names, name) {
			return env(name)
		}
		return ""
	}
}

// ownExecutable is the program this process runs, as the kernel resolved it:
// the path the root helper must trust, whatever path sudo was given.
func (a App) ownExecutable() (string, error) {
	if a.executable != nil {
		return a.executable()
	}
	self, ok := process.OSReader{}.Identity(os.Getpid())
	exe := identityExecutable(self)
	if !ok || exe == "" {
		return "", errors.New("cannot read this sermoctl's own executable")
	}
	return exe, nil
}

func (a App) getuid() int {
	if a.uid != nil {
		return a.uid()
	}
	return os.Getuid()
}

func (a App) geteuid() int {
	if a.euid != nil {
		return a.euid()
	}
	return os.Geteuid()
}
