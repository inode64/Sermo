package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"sermo/internal/buildinfo"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/mcp"
)

const (
	// commandMCP serves sermoctl to MCP clients on standard input and output.
	commandMCP = "mcp"
	// commandMCPHelper answers one MCP request; `sermoctl mcp --sudo` runs it
	// as root.
	commandMCPHelper = mcp.HelperCommand

	// rootHelperConfigMessage refuses --config wherever it would reach the root
	// helper.
	rootHelperConfigMessage = "--config cannot choose the configuration of the root helper, which reads " + config.DefaultGlobalPath
)

// runMCP serves the tools the `mcp` block grants, as an unprivileged account;
// --sudo sends each call to the root helper.
func (a App) runMCP(ctx context.Context, opts options) int {
	if len(opts.args) > 0 {
		return a.commandUsageError(commandMCP, "mcp takes no arguments")
	}
	if a.geteuid() == rootUID || a.getuid() != a.geteuid() {
		return a.fail(opts, "mcp: run it as an unprivileged account; --sudo runs each call through the restricted root helper")
	}
	var call mcp.Caller
	if opts.sudo {
		if opts.config != "" {
			return a.commandUsageError(commandMCP, rootHelperConfigMessage)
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
	if err := mcp.Serve(ctx, server, a.stdinReader(), a.Stdout); err != nil {
		fmt.Fprintf(a.Stderr, "mcp: %v\n", err)
		return exitRuntimeError
	}
	return exitSuccess
}

// runMCPHelper answers one request read from standard input. Run by root
// through sudo it is the privilege boundary: it reads the system
// configuration and checks the request against its mcp block again.
func (a App) runMCPHelper(ctx context.Context, opts options) int {
	if len(opts.args) > 0 {
		return a.commandUsageError(commandMCPHelper, "mcp-helper takes only --client; it reads one request on standard input")
	}
	if a.getuid() != a.geteuid() {
		return a.fail(opts, "mcp-helper: setuid execution is not supported")
	}
	privileged := a.geteuid() == rootUID
	if privileged && opts.config != "" {
		return a.commandUsageError(commandMCPHelper, rootHelperConfigMessage)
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
	if err := helper.Serve(ctx, a.stdinReader(), a.Stdout); err != nil {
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
		// A parse error quotes the lines around it, secrets included, and the
		// refusal reaches the MCP client whatever its level; as root, through
		// sudo, so does stderr.
		if !privileged {
			fmt.Fprintf(a.Stderr, "load %s: %v\n", opts.globalPath(), err)
		}
		return mcp.Helper{}, configLoadExit(err), fmt.Errorf("%s does not load; run sermoctl config validate", opts.globalPath())
	}
	policy, err := cfg.Global.MCPPolicy()
	if err != nil {
		return mcp.Helper{}, exitConfigInvalid, fmt.Errorf("%w; run sermoctl config validate", err)
	}
	nested := a
	// The command reads the configuration checked here, not a later edit whose
	// load error would reach the client.
	nested.LoadConfig = func(string, ...config.Option) (*config.Config, error) { return cfg, nil }
	if privileged {
		// Only the account behind sudo reaches a nested command, for its access
		// log entry.
		nested.Env = keepEnv(a.Env, loginUserVariables())
	}
	run := func(ctx context.Context, argv []string, stdout, stderr io.Writer) int {
		command := nested
		command.Stdout, command.Stderr, command.Stdin = stdout, stderr, strings.NewReader("")
		if opts.config != "" {
			argv = append([]string{"--" + cliFlagConfig + "=" + opts.config}, argv...)
		}
		return command.Run(ctx, argv)
	}
	return mcp.Helper{Policy: policy, Client: opts.mcpClient, Run: run}, exitSuccess, nil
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
	_, exe, err := ownIdentity()
	return exe, err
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
