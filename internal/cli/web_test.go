package cli

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sermo/internal/config"
	"sermo/internal/httpx"
	"sermo/internal/web"
	"sermo/internal/webcred"
)

// runWebCommand drives `sermoctl web ...` with a scripted stdin and returns the
// exit code plus both streams.
func runWebCommand(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{
		Stdout: &stdout,
		Stderr: &stderr,
		Stdin:  strings.NewReader(stdin),
		Env:    func(string) string { return "" },
	})
	code := app.Run(t.Context(), args)
	return code, stdout.String(), stderr.String()
}

func TestWebHashPassword(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		stdin     string
		wantCode  int
		wantLine  string // prefix the credential line must have
		wantErr   string
		wantLabel string
	}{
		{
			name:     "stdin defaults to bcrypt",
			args:     []string{commandWeb, commandWebHashPassword, "--" + cliFlagStdin},
			stdin:    "s3cret\n",
			wantCode: exitSuccess,
			wantLine: "$2",
		},
		{
			name:     "stdin with an explicit sha256 format",
			args:     []string{commandWeb, commandWebHashPassword, "--" + cliFlagStdin, "--" + cliFlagHash, webcred.FormatSHA256},
			stdin:    "s3cret\n",
			wantCode: exitSuccess,
			wantLine: webcred.PrefixSHA256,
			wantErr:  "only safe for a high-entropy secret",
		},
		{
			name:      "the label becomes a trailing comment",
			args:      []string{commandWeb, commandWebHashPassword, "--" + cliFlagStdin, "--" + cliFlagName, "ana"},
			stdin:     "s3cret\n",
			wantCode:  exitSuccess,
			wantLine:  "$2",
			wantLabel: "# ana",
		},
		{
			name:     "an empty password is refused",
			args:     []string{commandWeb, commandWebHashPassword, "--" + cliFlagStdin},
			stdin:    "\n",
			wantCode: exitRuntimeError,
			wantErr:  "the password is empty",
		},
		{
			name:     "a non-terminal stdin needs --stdin",
			args:     []string{commandWeb, commandWebHashPassword},
			stdin:    "s3cret\n",
			wantCode: exitRuntimeError,
			wantErr:  "standard input is not a terminal",
		},
		{
			name:     "unknown hash format",
			args:     []string{commandWeb, commandWebHashPassword, "--" + cliFlagStdin, "--" + cliFlagHash, "md5"},
			stdin:    "s3cret\n",
			wantCode: exitUsage,
			wantErr:  `unknown --hash "md5"`,
		},
		{
			name:     "a bcrypt cost out of range is refused",
			args:     []string{commandWeb, commandWebHashPassword, "--" + cliFlagStdin, "--" + cliFlagCost, "99"},
			stdin:    "s3cret\n",
			wantCode: exitRuntimeError,
			wantErr:  "out of range",
		},
		{
			name:     "hash-password takes no argument",
			args:     []string{commandWeb, commandWebHashPassword, "s3cret"},
			wantCode: exitUsage,
			wantErr:  "takes no argument",
		},
		{
			name:     "unknown subcommand",
			args:     []string{commandWeb, "whatever"},
			wantCode: exitUsage,
			wantErr:  `unknown web subcommand "whatever"`,
		},
		{
			name:     "web needs a subcommand",
			args:     []string{commandWeb},
			wantCode: exitUsage,
			wantErr:  "web requires a subcommand",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runWebCommand(t, tc.stdin, tc.args...)
			if code != tc.wantCode {
				t.Fatalf("exit = %d, want %d (stderr %q)", code, tc.wantCode, stderr)
			}
			if tc.wantErr != "" && !strings.Contains(stderr, tc.wantErr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tc.wantErr)
			}
			if tc.wantLine == "" {
				return
			}
			line := strings.TrimSpace(stdout)
			if !strings.HasPrefix(line, tc.wantLine) {
				t.Fatalf("credential line = %q, want the %s prefix", line, tc.wantLine)
			}
			if tc.wantLabel != "" && !strings.HasSuffix(line, tc.wantLabel) {
				t.Errorf("credential line = %q, want it to end in %q", line, tc.wantLabel)
			}
			// The printed line must be a credential the daemon accepts for the
			// password it was made from, and for nothing else.
			list, err := webcred.Parse(line)
			if err != nil {
				t.Fatalf("Parse(%q) error = %v", line, err)
			}
			if !list.Verify(t.Context(), strings.TrimSpace(tc.stdin)) {
				t.Errorf("the printed credential does not accept the password it was made from")
			}
			if list.Verify(t.Context(), "wrong") {
				t.Error("the printed credential accepts a wrong password")
			}
		})
	}
}

// --generate prints the secret once, because the operator has no other way to
// learn what to type in the browser, plus the credential line for the file.
func TestWebHashPasswordGenerate(t *testing.T) {
	code, stdout, stderr := runWebCommand(t, "", commandWeb, commandWebHashPassword, "--"+cliFlagGenerate)
	if code != exitSuccess {
		t.Fatalf("exit = %d, want %d (stderr %q)", code, exitSuccess, stderr)
	}
	// stdout carries the credential line and nothing else: it is meant to be
	// appended straight to the credential file, where a stray `secret: ...` line
	// would become a cleartext credential of its own.
	line := strings.TrimSpace(stdout)
	if strings.Contains(line, "\n") || !strings.HasPrefix(line, webcred.PrefixSHA256) {
		t.Fatalf("stdout = %q, want only the %s credential line", stdout, webcred.PrefixSHA256)
	}
	secret, ok := strings.CutPrefix(strings.TrimSpace(stderr), webOutputSecretLabel+" ")
	if !ok || secret == "" {
		t.Fatalf("stderr = %q, want %q plus the secret", stderr, webOutputSecretLabel)
	}
	list, err := webcred.Parse(line)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if !list.Verify(t.Context(), secret) {
		t.Error("the printed credential does not accept the generated secret")
	}
	if strings.Contains(stderr, "warning") {
		t.Errorf("stderr = %q, want no warning for a generated secret", stderr)
	}
}

// Another program can only serve the page with its own nonce if both elements
// that need one still have the placeholder.
func TestWebPage(t *testing.T) {
	code, page, stderr := runWebCommand(t, "", commandWeb, commandWebPage)
	if code != exitSuccess || stderr != "" {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if got := strings.Count(page, `nonce="`+web.PageNoncePlaceholder+`"`); got != 2 {
		t.Errorf("nonce placeholders = %d, want 2", got)
	}
	if !strings.HasPrefix(page, "<!") || !strings.HasSuffix(strings.TrimSpace(page), "</html>") {
		t.Error("the page is not whole")
	}
	if strings.Contains(page, "{{VERSION}}") {
		t.Error("the page does not say its version")
	}

	code, _, stderr = runWebCommand(t, "", commandWeb, commandWebPage, "extra")
	if code != exitUsage || !strings.Contains(stderr, "takes no argument") {
		t.Errorf("extra argument: exit = %d, stderr = %q", code, stderr)
	}
}

// A label is a comment on the credential line, so it must not be able to add a
// line of its own.
func TestWebHashPasswordRejectsMultilineLabel(t *testing.T) {
	code, stdout, stderr := runWebCommand(t, "s3cret\n", commandWeb, commandWebHashPassword,
		"--"+cliFlagStdin, "--"+cliFlagName, "ana\nsmuggled-password")
	if code != exitUsage {
		t.Fatalf("exit = %d, want %d", code, exitUsage)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want nothing written", stdout)
	}
	if !strings.Contains(stderr, "single line") {
		t.Errorf("stderr = %q, want it to explain the single-line rule", stderr)
	}
}

func TestWebHashPasswordGenerateRejectsStdin(t *testing.T) {
	code, _, stderr := runWebCommand(t, "s3cret\n", commandWeb, commandWebHashPassword, "--"+cliFlagGenerate, "--"+cliFlagStdin)
	if code != exitRuntimeError {
		t.Fatalf("exit = %d, want %d", code, exitRuntimeError)
	}
	if !strings.Contains(stderr, "mutually exclusive") {
		t.Errorf("stderr = %q, want a mutual-exclusion error", stderr)
	}
}

func TestWebAPIBase(t *testing.T) {
	tests := []struct {
		name    string
		web     any
		want    string
		wantErr string
	}{
		{name: "no web section", wantErr: "web UI is not enabled in config (no web: block or no port); the event API is exposed by the running daemon"},
		{name: "port missing", web: map[string]any{}, wantErr: "web.port is not set in config"},
		{name: "default address", web: map[string]any{config.WebKeyPort: 9797}, want: "http://127.0.0.1:9797"},
		{name: "IPv6 loopback", web: map[string]any{config.WebKeyAddress: "::1", config.WebKeyPort: 9797}, want: "http://[::1]:9797"},
		{name: "IPv4 wildcard dials loopback", web: map[string]any{config.WebKeyAddress: "0.0.0.0", config.WebKeyPort: 9797}, want: "http://127.0.0.1:9797"},
		{name: "IPv6 wildcard dials loopback", web: map[string]any{config.WebKeyAddress: "::", config.WebKeyPort: 9797}, want: "http://[::1]:9797"},
		{name: "quoted port accepted", web: map[string]any{config.WebKeyPort: "8080"}, want: "http://127.0.0.1:8080"},
		{name: "port zero", web: map[string]any{config.WebKeyPort: 0}, wantErr: "web.port must be in 1..65535 (got 0)"},
		{name: "port above range", web: map[string]any{config.WebKeyPort: 65536}, wantErr: "web.port must be in 1..65535 (got 65536)"},
		{name: "port not a number", web: map[string]any{config.WebKeyPort: "abc"}, wantErr: "web.port is not a number (string)"},
		{name: "address not a string", web: map[string]any{config.WebKeyAddress: 7, config.WebKeyPort: 9797}, wantErr: "web.address must be a string (got int)"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := map[string]any{}
			if tc.web != nil {
				raw[config.SectionWeb] = tc.web
			}
			got, err := webAPIBase(&config.Config{Global: config.Global{Raw: raw}})
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("webAPIBase() error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("webAPIBase() error = %v", err)
			}
			if got != tc.want {
				t.Errorf("webAPIBase() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The runtime token is an admin credential for this host's daemon alone, so an
// ambient proxy must not carry a request that holds it. net/http keeps its
// environment proxy for the process lifetime, so the proxy is set on the default
// transport the client would inherit.
func TestDaemonWebRequestBypassesProxy(t *testing.T) {
	proxied := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied <- r.Header.Get(httpx.HeaderAuthorization)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer daemon.Close()
	host, port, err := net.SplitHostPort(daemon.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = &http.Transport{Proxy: http.ProxyURL(proxyURL)}

	runtimeDir := t.TempDir()
	mustWrite(t, filepath.Join(runtimeDir, config.DaemonWebTokenFilename), "runtime-token\n")
	cfg := &config.Config{Global: config.Global{
		Runtime: runtimeDir,
		Raw: map[string]any{config.SectionWeb: map[string]any{
			config.WebKeyAddress: host,
			config.WebKeyPort:    port,
		}},
	}}
	app := hermeticApp(t, App{Env: func(string) string { return "" }})
	resp, err := app.daemonWebDo(t.Context(), cfg, http.MethodGet, "test", false, func(base string) string { return base + web.APIPathServices })
	if err != nil {
		t.Fatalf("daemonWebDo() error = %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want the daemon's %d", resp.StatusCode, http.StatusNoContent)
	}
	select {
	case authorization := <-proxied:
		t.Fatalf("proxy received the request with Authorization %q", authorization)
	default:
	}
}

func TestDaemonIsLocal(t *testing.T) {
	hostAddrs := func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.IPv4(127, 0, 0, 1), Mask: net.CIDRMask(8, 32)},
			&net.IPNet{IP: net.IPv4(192, 0, 2, 10), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("2001:db8::10"), Mask: net.CIDRMask(64, 128)},
		}, nil
	}
	tests := []struct {
		name  string
		web   any
		addrs func() ([]net.Addr, error)
		want  bool
	}{
		{name: "no web section", want: false},
		{name: "missing port", web: map[string]any{}, want: false},
		{name: "default loopback", web: map[string]any{config.WebKeyPort: 9797}, want: true},
		{name: "localhost", web: map[string]any{config.WebKeyAddress: "localhost", config.WebKeyPort: 9797}, want: true},
		{name: "localhost subdomain", web: map[string]any{config.WebKeyAddress: "api.localhost", config.WebKeyPort: 9797}, want: true},
		{name: "IPv4 loopback", web: map[string]any{config.WebKeyAddress: "127.0.0.2", config.WebKeyPort: 9797}, want: true},
		{name: "IPv6 loopback", web: map[string]any{config.WebKeyAddress: "::1", config.WebKeyPort: 9797}, want: true},
		{name: "IPv4 wildcard", web: map[string]any{config.WebKeyAddress: "0.0.0.0", config.WebKeyPort: 9797}, want: true},
		{name: "IPv6 wildcard", web: map[string]any{config.WebKeyAddress: "::", config.WebKeyPort: 9797}, want: true},
		{name: "remote IP", web: map[string]any{config.WebKeyAddress: "198.51.100.9", config.WebKeyPort: 9797}, addrs: hostAddrs, want: false},
		{name: "remote hostname", web: map[string]any{config.WebKeyAddress: "sermo.example", config.WebKeyPort: 9797}, addrs: hostAddrs, want: false},
		{name: "IPv4 of this host", web: map[string]any{config.WebKeyAddress: "192.0.2.10", config.WebKeyPort: 9797}, addrs: hostAddrs, want: true},
		{name: "IPv6 of this host", web: map[string]any{config.WebKeyAddress: "2001:db8::10", config.WebKeyPort: 9797}, addrs: hostAddrs, want: true},
		{
			name: "an unreadable address list proves nothing", web: map[string]any{config.WebKeyAddress: "192.0.2.10", config.WebKeyPort: 9797},
			addrs: func() ([]net.Addr, error) { return nil, errors.New("netlink refused") }, want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := map[string]any{}
			if tc.web != nil {
				raw[config.SectionWeb] = tc.web
			}
			app := hermeticApp(t, App{interfaceAddrs: tc.addrs})
			if got := app.daemonIsLocal(&config.Config{Global: config.Global{Raw: raw}}); got != tc.want {
				t.Errorf("daemonIsLocal() = %v, want %v", got, tc.want)
			}
		})
	}
}

// The credential sermoctl sends follows a fixed precedence, because a hashed
// password file leaves nothing for it to send.
func TestDaemonWebPasswordPrecedence(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "run")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(runtimeDir, config.DaemonWebTokenFilename)

	localCfg := &config.Config{Global: config.Global{
		Runtime: runtimeDir,
		Raw: map[string]any{config.SectionWeb: map[string]any{
			config.WebKeyPort: 9797,
		}},
	}}
	// A daemon on another host never knows this host's runtime token.
	remoteCfg := &config.Config{Global: config.Global{
		Runtime: runtimeDir,
		Raw: map[string]any{config.SectionWeb: map[string]any{
			config.WebKeyAddress: "10.0.0.9",
			config.WebKeyPort:    9797,
		}},
	}}

	tests := []struct {
		name  string
		cfg   *config.Config
		env   string
		token string
		want  string
	}{
		{name: "environment wins", cfg: localCfg, env: "from-env", token: "from-token", want: "from-env"},
		{name: "local token", cfg: localCfg, token: "from-token", want: "from-token"},
		{name: "no credential available", cfg: localCfg, want: ""},
		{name: "a remote daemon never gets the local token", cfg: remoteCfg, token: "from-token", want: ""},
		{name: "the environment still reaches a remote daemon", cfg: remoteCfg, env: "from-env", token: "from-token", want: "from-env"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.token != "" {
				mustWrite(t, tokenPath, tc.token+"\n")
			} else if err := os.RemoveAll(tokenPath); err != nil {
				t.Fatal(err)
			}
			app := hermeticApp(t, App{Env: func(name string) string {
				if name == config.EnvWebPassword {
					return tc.env
				}
				return ""
			}})
			if got := app.daemonWebPassword(tc.cfg); got != tc.want {
				t.Errorf("daemonWebPassword() = %q, want %q", got, tc.want)
			}
		})
	}
}
