package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"sermo/internal/web"
	"sermo/internal/webcred"
)

const (
	// webLabelPrefix starts the trailing comment --name adds to a credential
	// line, so an operator can tell whose credential it is.
	webLabelPrefix = "#"
	// webOutputSecretLabel introduces a generated secret on stderr.
	webOutputSecretLabel = "secret:"
	webPromptPassword    = "Password: "
	webPromptRepeat      = "Repeat:   "
)

// runWeb dispatches the `web` command: hashing a password, so
// `web.password_file` never holds it in readable form, and printing the
// dashboard for a program that shows it.
func (a App) runWeb(opts options) int {
	if len(opts.args) == 0 {
		return a.commandUsageError(commandWeb, "web requires a subcommand ("+commandWebHashPassword+" or "+commandWebPage+")")
	}
	sub := opts.args[0]
	rest := opts.args[1:]
	switch sub {
	case commandWebHashPassword:
		return a.runWebHashPassword(opts, rest)
	case commandWebPage:
		return a.runWebPage(opts, rest)
	default:
		return a.commandUsageError(commandWeb, fmt.Sprintf("unknown web subcommand %q", sub))
	}
}

// runWebPage prints the dashboard as this build serves it. The nonce stays as a
// placeholder, because it belongs to the policy of whoever serves the page.
func (a App) runWebPage(opts options, rest []string) int {
	if len(rest) > 0 {
		return a.commandUsageError(commandWeb, commandWebPage+" takes no argument")
	}
	page, err := web.Page(web.PageNoncePlaceholder)
	if err != nil {
		return a.fail(opts, err.Error())
	}
	if _, err := io.WriteString(a.Stdout, page); err != nil {
		return a.fail(opts, fmt.Sprintf("write the dashboard: %v", err))
	}
	return exitSuccess
}

// runWebHashPassword prints one credential line for web.password_file. The
// password itself is never echoed back except with --generate, where the
// operator has no other way to learn the secret they must type in the browser.
func (a App) runWebHashPassword(opts options, rest []string) int {
	if len(rest) > 0 {
		return a.commandUsageError(commandWeb, commandWebHashPassword+" takes no argument; the password is read from the terminal, --stdin or --generate")
	}
	format, err := webHashFormat(opts)
	if err != nil {
		return a.commandUsageError(commandWeb, err.Error())
	}
	password, generated, err := a.webHashPasswordInput(opts)
	if interrupted, ok := errors.AsType[interruptedError](err); ok {
		a.reportError(opts, err.Error())
		return interrupted.exitCode()
	}
	if err != nil {
		return a.fail(opts, err.Error())
	}
	line, err := webcred.Hash(password, format, opts.cost)
	if err != nil {
		return a.fail(opts, fmt.Sprintf("hash password: %v", err))
	}
	label := strings.TrimSpace(opts.name)
	if strings.ContainsAny(label, "\r\n") {
		return a.commandUsageError(commandWeb, "--"+cliFlagName+" must be a single line; a newline would split the credential line in two")
	}
	if label != "" {
		line += "   " + webLabelPrefix + " " + label
	}
	if generated {
		// The secret goes to stderr, never stdout: stdout is meant to be appended
		// straight to the credential file, and a `secret: ...` line landing there
		// would become a cleartext credential of its own.
		fmt.Fprintf(a.Stderr, "%s %s\n", webOutputSecretLabel, password)
	}
	fmt.Fprintln(a.Stdout, line)
	if format == webcred.FormatSHA256 && !generated {
		fmt.Fprintf(a.Stderr, "warning: %s is only safe for a high-entropy secret; a password a person chose belongs in %s\n",
			webcred.FormatSHA256, webcred.FormatBcrypt)
	}
	return exitSuccess
}

// webHashFormat resolves --hash, defaulting to the fast form for a generated
// secret and to bcrypt for anything a person may have chosen.
func webHashFormat(opts options) (string, error) {
	switch {
	case opts.hash == "" && opts.generate:
		return webcred.FormatSHA256, nil
	case opts.hash == "":
		return webcred.FormatBcrypt, nil
	case slices.Contains(webcred.Formats(), opts.hash):
		return opts.hash, nil
	default:
		return "", fmt.Errorf("unknown --%s %q (expected %s)", cliFlagHash, opts.hash, strings.Join(webcred.Formats(), " or "))
	}
}

// webHashPasswordInput returns the password to hash and whether it was
// generated here (and therefore must be printed once).
func (a App) webHashPasswordInput(opts options) (string, bool, error) {
	switch {
	case opts.generate:
		if opts.stdin {
			return "", false, fmt.Errorf("--%s and --%s are mutually exclusive", cliFlagGenerate, cliFlagStdin)
		}
		return webcred.GenerateSecret(), true, nil
	case opts.stdin:
		password, err := readPasswordLine(bufio.NewReader(a.stdinReader()))
		if err != nil {
			return "", false, err
		}
		return password, false, nil
	default:
		password, err := a.promptPassword()
		return password, false, err
	}
}

// promptPassword reads a password twice from the terminal with echo disabled. A
// non-terminal stdin is a usage error rather than a silent read: piping a
// password into an interactive prompt would echo it into the transcript.
func (a App) promptPassword() (string, error) {
	if !stdinIsTerminal(a.stdinReader()) {
		return "", fmt.Errorf("standard input is not a terminal; use --%s or --%s", cliFlagStdin, cliFlagGenerate)
	}
	// One buffered reader for both prompts: a second one could not see input the
	// first had already buffered.
	reader := bufio.NewReader(a.stdinReader())
	first, err := a.readHiddenPassword(reader, webPromptPassword)
	if err != nil {
		return "", err
	}
	again, err := a.readHiddenPassword(reader, webPromptRepeat)
	if err != nil {
		return "", err
	}
	if first != again {
		return "", errors.New("the two passwords do not match")
	}
	return first, nil
}

func (a App) readHiddenPassword(reader *bufio.Reader, prompt string) (string, error) {
	fmt.Fprint(a.Stderr, prompt)
	defer fmt.Fprintln(a.Stderr)
	restore, err := disableEcho(a.stdinReader())
	if err != nil {
		return "", err
	}
	defer restore()
	// Ctrl-C (or a hangup/kill) at the prompt must not end the process with
	// echo still off: the terminal would stay silent in the operator's shell.
	// Catch the signal, return through the deferred restore, and exit 128+sig.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	return readUntilSignal(func() (string, error) { return readPasswordLine(reader) }, sigs)
}

// interruptedError reports a prompt abandoned because of a signal.
type interruptedError struct{ sig syscall.Signal }

func (e interruptedError) Error() string { return "interrupted by " + e.sig.String() }

// exitCode follows the shell convention for a signal: 128 + signal number.
func (e interruptedError) exitCode() int { return shellSignalExitBase + int(e.sig) }

// readUntilSignal runs read, returning early with an interruptedError when a
// signal arrives first. The abandoned read finishes (or dies with the process)
// in the background; its result is discarded.
func readUntilSignal(read func() (string, error), sigs <-chan os.Signal) (string, error) {
	type result struct {
		line string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		line, err := read()
		done <- result{line: line, err: err}
	}()
	select {
	case r := <-done:
		return r.line, r.err
	case sig := <-sigs:
		s, _ := sig.(syscall.Signal)
		return "", interruptedError{sig: s}
	}
}

// readPasswordLine reads a single line and strips the trailing newline every
// editor and `echo` appends, exactly as the daemon does when reading a
// credential file.
func readPasswordLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	line = strings.TrimRight(line, "\r\n")
	if err != nil && line == "" {
		return "", fmt.Errorf("read password: %w", err)
	}
	if line == "" {
		return "", errors.New("the password is empty")
	}
	return line, nil
}
