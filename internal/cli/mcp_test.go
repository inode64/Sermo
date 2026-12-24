package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"

	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/mcp"
	"sermo/internal/mcp/mcptest"
	"sermo/internal/state"
)

func asUser(uid, euid int) (func() int, func() int) {
	return func() int { return uid }, func() int { return euid }
}

// Every command line an MCP tool builds reaches the command it names, with
// its words as arguments and no value read as a flag or a usage error.
func TestMCPToolCommandsParseAsSermoctl(t *testing.T) {
	for _, tc := range mcptest.Cases() {
		definition, _ := mcp.Lookup(tc.Tool)
		argv, err := definition.Command(tc.Args)
		if err != nil {
			t.Fatalf("%s: %v", tc.Tool, err)
		}
		var stderr bytes.Buffer
		app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &bytes.Buffer{}, Stderr: &stderr})
		opts, code, done := app.prepareOptions(argv)
		if done {
			t.Errorf("%s %q: exit %d, %s", tc.Tool, argv, code, stderr.String())
			continue
		}
		var words []string
		for _, word := range tc.Want[1:] {
			if !strings.HasPrefix(word, "-") {
				words = append(words, word)
			}
		}
		_, handled := commandHandlers[opts.command]
		if !opts.json || opts.command != tc.Want[0] || !handled || !slices.Equal(opts.args, words) {
			t.Errorf("%s %q parsed as command %q args %q json %v", tc.Tool, argv, opts.command, opts.args, opts.json)
		}
	}
}

func TestMCPRefusesRootAndSetuid(t *testing.T) {
	for _, tc := range []struct {
		args      []string
		want      string
		uid, euid int
	}{
		{args: []string{"mcp"}, uid: 0, euid: 0, want: "run it as an unprivileged account"},
		{args: []string{"mcp", "--sudo"}, uid: 1000, euid: 0, want: "run it as an unprivileged account"},
		{args: []string{"mcp-helper"}, uid: 1000, euid: 0, want: "setuid execution is not supported"},
	} {
		var stderr bytes.Buffer
		uid, euid := asUser(tc.uid, tc.euid)
		app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &bytes.Buffer{}, Stderr: &stderr, uid: uid, euid: euid})
		if code := app.Run(context.Background(), tc.args); code != exitRuntimeError || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%q as %d/%d: exit %d, stderr %q; want %q", tc.args, tc.uid, tc.euid, code, stderr.String(), tc.want)
		}
	}
}

func TestMCPFlagsBelongToTheirCommands(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
		euid int
	}{
		{args: []string{"status", "web", "--sudo"}, euid: 1000, want: "--sudo is only supported by mcp"},
		{args: []string{"mcp-helper", "--sudo"}, euid: 1000, want: "--sudo is only supported by mcp"},
		{args: []string{"services", "--client=oncall"}, euid: 1000, want: "--client is only supported by mcp and mcp-helper"},
		{args: []string{"mcp", "extra"}, euid: 1000, want: "mcp takes no arguments"},
		{args: []string{"mcp-helper", "services"}, euid: 1000, want: "mcp-helper takes only --client"},
		{args: []string{"mcp", "--sudo", "--config=/srv/sermo.yml"}, euid: 1000, want: "--config cannot choose the configuration of the root helper"},
		{args: []string{"mcp-helper", "--config=/srv/sermo.yml"}, euid: 0, want: "--config cannot choose the configuration of the root helper"},
	} {
		var stderr bytes.Buffer
		uid, euid := asUser(tc.euid, tc.euid)
		app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &bytes.Buffer{}, Stderr: &stderr, uid: uid, euid: euid})
		if code := app.Run(context.Background(), tc.args); code != exitUsage || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%q: exit %d, stderr %q; want usage error %q", tc.args, code, stderr.String(), tc.want)
		}
	}
}

// writeMCPConfig is the catalog service config with an mcp block: read for
// the policy, write for the client oncall.
func writeMCPConfig(t *testing.T) (root, global string) {
	t.Helper()
	root, global = writeCatalogServiceConfig(t)
	file, err := os.OpenFile(global, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.WriteString("mcp: { access: read, clients: { oncall: { access: write } } }\n"); err != nil {
		t.Fatal(err)
	}
	return root, global
}

func runHelper(t *testing.T, root, global, request string, args ...string) mcp.Reply {
	t.Helper()
	var stdout bytes.Buffer
	app := monitorTestApp(t, root, &stdout)
	app.Stdin = strings.NewReader(request)
	app.uid, app.euid = asUser(1000, 1000)
	if code := app.Run(context.Background(), append([]string{"--config", global, "mcp-helper"}, args...)); code != exitSuccess {
		t.Fatalf("mcp-helper %v exit = %d, stdout %q", args, code, stdout.String())
	}
	var reply mcp.Reply
	if err := json.Unmarshal(stdout.Bytes(), &reply); err != nil {
		t.Fatalf("reply %q: %v", stdout.String(), err)
	}
	return reply
}

// The helper runs a tool as the same sermoctl command an operator types, so
// the same event is recorded, and refuses what the client's level does not
// reach without running it.
func TestMCPHelperRunsToolsThroughSermoctl(t *testing.T) {
	root, global := writeMCPConfig(t)
	stateDir := root + "/state"
	unmonitor := `{"tool":"service_control","arguments":{"action":"unmonitor","service":"web"}}`

	reply := runHelper(t, root, global, unmonitor)
	if !strings.Contains(reply.Error, "tool service_control needs the access level write; this client has read") || reply.Result != nil {
		t.Fatalf("read client reply = %+v", reply)
	}

	reply = runHelper(t, root, global, unmonitor, "--client=oncall")
	if reply.Result == nil || reply.Result.ExitCode != exitSuccess || reply.Result.Command != "sermoctl --json unmonitor web" {
		t.Fatalf("write client reply = %+v", reply)
	}
	assertLastEvent(t, stateDir, state.EventRecord{Service: "web", Kind: "action", Action: "unmonitor", Status: "ok", Message: "monitoring paused"})

	reply = runHelper(t, root, global, `{"tool":"service_status","arguments":{"service":"web"}}`)
	data, _ := reply.Result.Data.(map[string]any)
	if reply.Result.ExitCode != exitSuccess || data == nil {
		t.Fatalf("status reply = %+v", reply.Result)
	}

	reply = runHelper(t, root, global, `{}`, "--client=ghost")
	if reply.Error != `the mcp block of sermo.yml has no client "ghost"` {
		t.Errorf("unknown client reply = %+v", reply)
	}
}

// A helper that cannot load its configuration still answers, so the client
// reads why instead of a broken pipe, but not the parse error: it quotes the
// lines around it, which any client, whatever its level, would read.
func TestMCPHelperExplainsAFailedLoad(t *testing.T) {
	dir := t.TempDir()
	broken := dir + "/sermo.yml"
	if err := os.WriteFile(broken, []byte("notifiers:\n  hook: { type: slack, webhook: \"https://hooks.example/T0/S3cr3t\" }\nbroken: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir + "/missing.yml", broken} {
		var stdout, stderr bytes.Buffer
		app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr, Stdin: strings.NewReader(`{}`)})
		app.uid, app.euid = asUser(1000, 1000)
		code := app.Run(context.Background(), []string{"--config", path, "mcp-helper"})
		var reply mcp.Reply
		if err := json.Unmarshal(stdout.Bytes(), &reply); err != nil || code == exitSuccess ||
			reply.Error != path+" does not load; run sermoctl config validate" {
			t.Errorf("%s: exit %d, reply %q (%v), stderr %q", path, code, stdout.String(), err, stderr.String())
		}
		if !strings.Contains(stderr.String(), "load "+path+":") {
			t.Errorf("%s: stderr %q, want the load error for the operator", path, stderr.String())
		}
	}
}

// The root helper trusts the program actually running as root, wherever the
// sudoers rule put it: a copy in a directory others can write is refused
// before any configuration is read.
func TestMCPRootHelperRefusesAnUntrustedProgram(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	program := dir + "/sermoctl"
	if err := os.WriteFile(program, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr, Stdin: strings.NewReader(`{}`)})
	app.uid, app.euid = asUser(0, 0)
	app.executable = func() (string, error) { return program, nil }
	app.LoadConfig = func(string, ...config.Option) (*config.Config, error) {
		t.Error("the helper read a configuration before trusting its program")
		return nil, errHostSeam
	}
	code := app.Run(context.Background(), []string{"mcp-helper"})
	var reply mcp.Reply
	if err := json.Unmarshal(stdout.Bytes(), &reply); err != nil || code != exitConfigInvalid ||
		!strings.Contains(reply.Error, "refuse an untrusted path") || !strings.Contains(reply.Error, "must be owned by root") {
		t.Errorf("exit %d, reply %q (%v), stderr %q", code, stdout.String(), err, stderr.String())
	}
}

func TestMCPWithoutGrantedToolsDoesNotServe(t *testing.T) {
	_, global := writeCatalogServiceConfig(t)
	var stderr bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &bytes.Buffer{}, Stderr: &stderr, Stdin: strings.NewReader("")})
	app.uid, app.euid = asUser(1000, 1000)
	if code := app.Run(context.Background(), []string{"--config", global, "mcp"}); code != exitRuntimeError || !strings.Contains(stderr.String(), "grants this client no tool") {
		t.Errorf("exit %d, stderr %q", code, stderr.String())
	}
}

// With --sudo the server asks the root helper, through the exact sudo command
// a sudoers rule grants, which tools the client may use.
func TestMCPSudoAsksTheRootHelper(t *testing.T) {
	runner := &execxtest.Runner{Default: execx.Result{Stdout: `{"tools":["services"]}`}}
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr, Stdin: strings.NewReader(""), Runner: runner})
	app.uid, app.euid = asUser(1000, 1000)
	code := app.Run(context.Background(), []string{"mcp", "--sudo", "--client", "oncall"})
	want := "/usr/bin/sudo -n -- /usr/bin/sermoctl mcp-helper --client=oncall"
	if lines := runner.Lines(); len(lines) != 1 || lines[0] != want {
		t.Fatalf("sudo calls = %q, want %q (exit %d, stderr %q)", lines, want, code, stderr.String())
	}
	if code != exitSuccess {
		t.Errorf("a client that closes standard input ends the session: exit %d, stderr %q", code, stderr.String())
	}
}

// The packaged description tells other tools which commands to run, so it must
// name the ones sermoctl has.
func TestPackagedDescriptionNamesRealCommands(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "packaging", "mcp-programs", "sermo.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var description struct {
		Program string   `yaml:"program"`
		Actions []string `yaml:"actions"`
		Metrics []string `yaml:"metrics"`
	}
	if err := yaml.Unmarshal(data, &description); err != nil {
		t.Fatal(err)
	}
	if description.Program != "/usr/bin/sermoctl" {
		t.Errorf("program = %q", description.Program)
	}
	for i, arg := range description.Actions {
		description.Actions[i] = strings.ReplaceAll(arg, "{client}", "oncall")
	}
	if opts, err := parseArgs(description.Actions); err != nil || opts.command != commandMCP || opts.mcpClient != "oncall" || len(opts.args) > 0 {
		t.Errorf("actions %q = %+v, %v; want the MCP server for the client", description.Actions, opts, err)
	}
	if opts, err := parseArgs(description.Metrics); err != nil || opts.command != commandMetrics || len(opts.args) > 0 {
		t.Errorf("metrics %q = %+v, %v; want the metrics command", description.Metrics, opts, err)
	}
}
