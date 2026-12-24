package checks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/conn"
)

type fakeProto struct{}

func (fakeProto) Name() string       { return "mysql" }
func (fakeProto) DefaultPort() int   { return 3306 }
func (fakeProto) RequiresUser() bool { return true }
func (fakeProto) Probe(context.Context, conn.Config) (conn.Result, error) {
	return conn.Result{}, nil
}

func buildConnCheckForTest(t *testing.T, name string, entry map[string]any) connCheck {
	t.Helper()
	built, warns := Build(map[string]any{name: entry}, Deps{DefaultTimeout: time.Second})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("%s check should build: warns=%v", name, warns)
	}
	return built[0].Check.(connCheck)
}

func TestConnectionConfigDefaultsAndOverrides(t *testing.T) {
	entry := map[string]any{
		"host":     "db.internal",
		"user":     "monitor",
		"password": "secret",
		"database": "metrics",
		"tls":      "skip-verify",
		"port":     7443,
	}
	base := baseConnectionConfig(entry)
	if base.Host != "db.internal" || base.User != "monitor" || base.Password != "secret" || base.TLS != "skip-verify" {
		t.Fatalf("baseConnectionConfig = %+v", base)
	}
	database := databaseConnectionConfig(entry)
	if database.Database != "metrics" {
		t.Fatalf("databaseConnectionConfig = %+v", database)
	}
	if port := connectionPort(entry); port != 7443 {
		t.Fatalf("connectionPort override = %d, want 7443", port)
	}
	if port := connectionPort(map[string]any{}); port != 0 {
		t.Fatalf("connectionPort unset = %d, want 0 for the protocol default", port)
	}
}

func assertCredentialTLSCheck(t *testing.T, name, protocol string, defaultPort, tlsPort int) {
	t.Helper()
	plain := buildConnCheckForTest(t, name, map[string]any{"type": protocol, "host": "127.0.0.1"})
	if plain.proto.Name() != protocol || plain.cfg.Port != defaultPort {
		t.Fatalf("plain cfg = %+v", plain.cfg)
	}
	secure := buildConnCheckForTest(t, name, map[string]any{"type": protocol, "port": tlsPort, "tls": true, "user": "u", "password": "p"})
	if secure.cfg.Port != tlsPort || secure.cfg.User != "u" || secure.cfg.TLS != "true" {
		t.Fatalf("secure cfg = %+v", secure.cfg)
	}
}

func assertProtocolAliases(t *testing.T, name string, types []string, protocol string, port int) {
	t.Helper()
	for _, typ := range types {
		cc := buildConnCheckForTest(t, name, map[string]any{"type": typ, "host": "127.0.0.1"})
		if cc.proto.Name() != protocol || cc.cfg.Port != port {
			t.Fatalf("%s cfg = %+v", typ, cc.cfg)
		}
	}
}

// assertBuildConnCheck builds a single conn check entry and asserts the
// resolved protocol and port, plus an optional extra predicate on the config.
func assertBuildConnCheck(t *testing.T, name string, entry map[string]any, wantProto string, wantPort int, extra func(conn.Config) bool) {
	t.Helper()
	cc := buildConnCheckForTest(t, name, entry)
	if cc.proto.Name() != wantProto || cc.cfg.Port != wantPort || (extra != nil && !extra(cc.cfg)) {
		t.Fatalf("cfg = %+v", cc.cfg)
	}
}

// assertBuildConnCheckVariants builds a protocol's anonymous and credentialed
// entries, asserting each resolved connCheck against its predicate. It captures
// the "build twice, assert cfg" shape shared across the credential/on_change
// conn-check build tests.
func assertBuildConnCheckVariants(t *testing.T, name string,
	anon map[string]any, anonCheck func(connCheck) bool,
	creds map[string]any, credsCheck func(connCheck) bool) {
	t.Helper()
	if cc := buildConnCheckForTest(t, name, anon); !anonCheck(cc) {
		t.Fatalf("%s anonymous cfg = %+v (proto %s)", name, cc.cfg, cc.proto.Name())
	}
	if cc := buildConnCheckForTest(t, name, creds); !credsCheck(cc) {
		t.Fatalf("%s credentialed cfg = %+v", name, cc.cfg)
	}
}

func assertUnixSocketCheck(t *testing.T, name, protocol, socket string) {
	t.Helper()
	defaultCheck := buildConnCheckForTest(t, name, map[string]any{"type": protocol})
	if defaultCheck.proto.Name() != protocol || defaultCheck.cfg.Port != 0 || defaultCheck.cfg.Socket != socket {
		t.Fatalf("default cfg = %+v", defaultCheck.cfg)
	}
	explicit := buildConnCheckForTest(t, name, map[string]any{"type": protocol, "socket": socket})
	if explicit.cfg.Socket != socket {
		t.Fatalf("explicit socket = %q, want %q", explicit.cfg.Socket, socket)
	}
}

func TestConnCheckRunOKWithVersion(t *testing.T) {
	var gotCfg conn.Config
	c := connCheck{
		name: "db", timeout: time.Second,
		proto: fakeProto{},
		cfg:   conn.Config{Host: "127.0.0.1", Port: 3306, User: "monitor"},
		probe: func(_ context.Context, cfg conn.Config) (conn.Result, error) {
			gotCfg = cfg
			return conn.Result{Version: "8.0.36"}, nil
		},
	}
	res := c.Run(context.Background())
	if !res.OK {
		t.Fatalf("expected OK, got %q", res.Message)
	}
	if gotCfg.User != "monitor" {
		t.Fatalf("probe got cfg %+v", gotCfg)
	}
	if res.Data["version"] != "8.0.36" || res.Data["protocol"] != "mysql" {
		t.Fatalf("data = %v", res.Data)
	}
	if !strings.Contains(res.Message, "8.0.36") {
		t.Fatalf("message should carry version: %q", res.Message)
	}
}

func TestConnCheckReportsTargetOnSuccessAndError(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		cfg                   conn.Config
		probe                 conn.Result
		address, host, socket string
		port                  int
	}{
		{name: "configured", cfg: conn.Config{Host: "127.0.0.1", Port: 53}, address: "127.0.0.1:53", host: "127.0.0.1", port: 53},
		{name: "dynamic", cfg: conn.Config{Host: "127.0.0.1", Port: 53}, probe: conn.Result{TargetHost: "192.0.2.53", TargetPort: 5353}, address: "192.0.2.53:5353", host: "192.0.2.53", port: 5353},
		{name: "dynamic IPv6", cfg: conn.Config{Host: "127.0.0.1", Port: 53}, probe: conn.Result{TargetHost: "2001:db8::53", TargetPort: 5353}, address: "[2001:db8::53]:5353", host: "2001:db8::53", port: 5353},
		{name: "socket", cfg: conn.Config{Socket: "/run/probe.sock"}, address: "/run/probe.sock", socket: "/run/probe.sock"},
		{name: "dynamic replaces socket", cfg: conn.Config{Socket: "/run/probe.sock"}, probe: conn.Result{TargetHost: "192.0.2.53", TargetPort: 5353}, address: "192.0.2.53:5353", host: "192.0.2.53", port: 5353},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, probeErr := range []error{nil, context.DeadlineExceeded} {
				c := connCheck{name: "dns", timeout: time.Second, proto: fakeProto{}, cfg: tt.cfg,
					probe: func(context.Context, conn.Config) (conn.Result, error) { return tt.probe, probeErr }}
				res := c.Run(t.Context())
				if !strings.Contains(res.Message, tt.address) || res.Unavailable != (probeErr != nil) {
					t.Fatalf("target result: %+v", res)
				}
				if tt.socket != "" {
					if res.Data[DataKeySocket] != tt.socket || res.Data[DataKeyHost] != nil || res.Data[DataKeyPort] != nil {
						t.Fatalf("socket target data: %v", res.Data)
					}
				} else if res.Data[DataKeyHost] != tt.host || res.Data[DataKeyPort] != tt.port || res.Data[DataKeySocket] != nil {
					t.Fatalf("host target data: %v", res.Data)
				}
			}
		})
	}
}

func TestConnCheckAllMatchReportsWorstPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// In interface_match: all every interface must succeed; the reported
		// latency/version should reflect the worst (slowest) path, not whichever
		// interface happened to be probed last.
		c := connCheck{
			name: "db", timeout: time.Second,
			proto: fakeProto{},
			cfg:   conn.Config{Host: "127.0.0.1", Port: 3306, User: "monitor"},
			probe: func(_ context.Context, cfg conn.Config) (conn.Result, error) {
				if cfg.Interface == "eth0" {
					time.Sleep(20 * time.Millisecond)
					return conn.Result{Version: "slow-path"}, nil
				}
				return conn.Result{Version: "fast-path"}, nil
			},
			ifaces:   []string{"eth0", "eth1"},
			ifaceAll: true,
		}
		res := c.Run(context.Background())
		if !res.OK {
			t.Fatalf("expected OK, got %q", res.Message)
		}
		if res.Data["version"] != "slow-path" {
			t.Fatalf("all-match should report the slowest path, got version %v", res.Data["version"])
		}
	})
}

func TestConnCheckSilentInterfaceLeavesTimeForTheNext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := connCheck{
			name: "db", timeout: 200 * time.Millisecond,
			proto: fakeProto{},
			cfg:   conn.Config{Host: "192.0.2.1", Port: 3306, User: "monitor"},
			probe: func(ctx context.Context, cfg conn.Config) (conn.Result, error) {
				if cfg.Interface == "wan1" {
					<-ctx.Done()
					return conn.Result{}, ctx.Err()
				}
				if err := ctx.Err(); err != nil {
					return conn.Result{}, err
				}
				return conn.Result{Version: "wan2"}, nil
			},
			ifaces: []string{"wan1", "wan2"},
		}
		if res := c.Run(context.Background()); !res.OK {
			t.Fatalf("result = %+v, want the probe through wan2 to answer", res)
		}
	})
}

func TestConnCheckTrimsCapturedText(t *testing.T) {
	c := connCheck{
		name: "db", timeout: time.Second,
		proto: fakeProto{},
		cfg:   conn.Config{Host: "127.0.0.1", Port: 3306, User: "monitor"},
		probe: func(context.Context, conn.Config) (conn.Result, error) {
			return conn.Result{
				Version: "\n8.0.36\n",
				Extra: map[string]string{
					"greeting": "\nready\n",
				},
			}, nil
		},
	}
	res := c.Run(context.Background())
	if !res.OK {
		t.Fatalf("expected OK, got %q", res.Message)
	}
	if res.Data["version"] != "8.0.36" || res.Data["greeting"] != "ready" {
		t.Fatalf("data should carry trimmed text: %v", res.Data)
	}
	if !strings.Contains(res.Message, "(8.0.36)") || strings.Contains(res.Message, "\n") {
		t.Fatalf("message should carry trimmed version: %q", res.Message)
	}
}

func TestConnCheckOnChangeFingerprint(t *testing.T) {
	fp := "SHA256:aaa"
	c := connCheck{
		name: "ssh", timeout: time.Second,
		proto: fakeProto{},
		cfg:   conn.Config{Host: "h", Port: 22},
		probe: func(context.Context, conn.Config) (conn.Result, error) {
			return conn.Result{Extra: map[string]string{"fingerprint": fp}}, nil
		},
		onChange: true,
		state:    &connState{},
	}
	// First cycle primes; no alert.
	if res := c.Run(context.Background()); !res.OK {
		t.Fatalf("first cycle must prime, not alert: %q", res.Message)
	}
	// Same fingerprint: still ok.
	if res := c.Run(context.Background()); !res.OK {
		t.Fatalf("unchanged fingerprint must stay ok: %q", res.Message)
	}
	// Fingerprint changes: alert (fails).
	fp = "SHA256:bbb"
	res := c.Run(context.Background())
	if res.OK {
		t.Fatal("a changed fingerprint must fail the check")
	}
	if res.Data["fingerprint_old"] != "SHA256:aaa" || res.Data["fingerprint"] != "SHA256:bbb" {
		t.Fatalf("data should carry old/new: %v", res.Data)
	}
	// After alerting once, the new value becomes the baseline (no repeat alert).
	if res := c.Run(context.Background()); !res.OK {
		t.Fatalf("must not keep alerting on a stable fingerprint: %q", res.Message)
	}
}

// A transition into a state the check accepts reports the change but must not
// drive an operation: a container that just turned healthy was already repaired,
// and restarting it for that is the fault. A transition into a state the check
// rejects stays actionable.
func TestConnCheckChangeBlocksActionsOnlyWhenTheNewStateIsAccepted(t *testing.T) {
	cases := []struct {
		name    string
		failure string
		blocked bool
	}{
		{name: "accepted state", blocked: true},
		{name: "rejected state", failure: "container unhealthy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp, failure := "running/starting", ""
			c := connCheck{
				name: "docker", timeout: time.Second,
				proto: fakeProto{},
				cfg:   conn.Config{Host: "h", Port: 1},
				probe: func(context.Context, conn.Config) (conn.Result, error) {
					return conn.Result{Failure: failure, Extra: map[string]string{"fingerprint": fp}}, nil
				},
				onChange: true,
				state:    &connState{},
			}
			c.Run(context.Background())
			fp, failure = "running/healthy", tc.failure
			res := c.Run(context.Background())
			if res.OK {
				t.Fatal("the transition must still be reported as a failure")
			}
			if res.ActionBlocked != tc.blocked {
				t.Fatalf("ActionBlocked = %v, want %v: %q", res.ActionBlocked, tc.blocked, res.Message)
			}
		})
	}
}

// A version change keeps driving the rules written for it, whatever else the
// probe reports: only an identity transition is advisory.
func TestConnCheckVersionChangeStaysActionable(t *testing.T) {
	version := "1.0"
	c := connCheck{
		name: "app", timeout: time.Second,
		proto: fakeProto{},
		cfg:   conn.Config{Host: "h", Port: 1},
		probe: func(context.Context, conn.Config) (conn.Result, error) {
			return conn.Result{Version: version}, nil
		},
		onVersionChange: true,
		state:           &connState{},
	}
	c.Run(context.Background())
	version = "2.0"
	res := c.Run(context.Background())
	if res.OK || res.ActionBlocked {
		t.Fatalf("version change must fail and stay actionable: %+v", res)
	}
}

func TestConnCheckChangeRetainsProbeData(t *testing.T) {
	fingerprint := "SHA256:old"
	version := "v1"
	c := connCheck{
		name: "ssh", timeout: time.Second,
		proto: fakeProto{},
		cfg:   conn.Config{Socket: "/run/sermo/probe.sock"},
		probe: func(context.Context, conn.Config) (conn.Result, error) {
			return conn.Result{Version: version, Extra: map[string]string{conn.ExtraKeyFingerprint: fingerprint}}, nil
		},
		onChange: true,
		state:    &connState{},
		ifaces:   []string{"lo"},
	}
	if res := c.Run(t.Context()); !res.OK {
		t.Fatalf("first cycle must prime, got %q", res.Message)
	}
	fingerprint, version = "SHA256:new", "v2"
	res := c.Run(t.Context())
	if res.OK {
		t.Fatal("changed fingerprint must fail")
	}
	if res.Data[DataKeySocket] != "/run/sermo/probe.sock" || res.Data[DataKeyVersion] != "v2" {
		t.Fatalf("change data lost socket or version: %v", res.Data)
	}
	interfaces, ok := res.Data[DataKeyInterfaces].(map[string]any)
	if !ok || interfaces["lo"] != interfaceResultOK {
		t.Fatalf("change data lost interface evidence: %v", res.Data)
	}
}

func TestConnCheckRunFailure(t *testing.T) {
	c := connCheck{
		name: "db", timeout: time.Second,
		proto: fakeProto{},
		cfg:   conn.Config{Host: "db", Port: 3306, User: "u"},
		probe: func(context.Context, conn.Config) (conn.Result, error) {
			return conn.Result{}, errors.New("access denied")
		},
	}
	res := c.Run(context.Background())
	if res.OK {
		t.Fatal("a probe error must fail the check")
	}
	if !res.Unavailable {
		t.Fatal("a probe error must be unavailable for guards")
	}
	if !strings.Contains(res.Message, "access denied") {
		t.Fatalf("message should carry the error: %q", res.Message)
	}
}

func TestConnCheckMissingExpectedFieldIsUnavailable(t *testing.T) {
	c := connCheck{
		name: "cache", timeout: time.Second,
		proto:  fakeProto{},
		cfg:    conn.Config{Host: "cache", Port: 6379},
		expect: []jsonAssertion{{path: DataKeyConnectedClients, valueMatcher: newValueMatcher(">", "50")}},
		probe: func(context.Context, conn.Config) (conn.Result, error) {
			return conn.Result{Extra: map[string]string{}}, nil
		},
	}
	res := c.Run(context.Background())
	if res.OK || !res.Unavailable {
		t.Fatalf("missing expected field = %+v, want unavailable failure", res)
	}
}

func TestBuildMySQLCheck(t *testing.T) {
	assertBuildConnCheck(t, "db", map[string]any{
		"type": "mysql", "user": "monitor", "password": "secret",
		"host": "10.0.0.5", "port": 3307, "tls": "skip-verify",
	}, "mysql", 3307, func(c conn.Config) bool {
		return c.Host == "10.0.0.5" && c.User == "monitor" && c.Password == "secret" && c.TLS == "skip-verify"
	})
}

func TestBuildMySQLCheckDefaultsAndOptionalUser(t *testing.T) {
	// mariadb alias resolves; no user is fine now — a credential-free greeting
	// liveness probe (mysql no longer requires a user).
	built, warns := Build(map[string]any{
		"db": map[string]any{"type": "mariadb"},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("mariadb without a user should build (greeting mode): warns=%v", warns)
	}
	cc := built[0].Check.(connCheck)
	if cc.cfg.Host != "127.0.0.1" || cc.cfg.Port != 3306 {
		t.Fatalf("defaults = %+v, want 127.0.0.1:3306", cc.cfg)
	}

	// With a user it still builds (the deeper authenticated mode).
	built, warns = Build(map[string]any{
		"db": map[string]any{"type": "mariadb", "user": "u"},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("mariadb with user should build: warns=%v", warns)
	}
}

func TestBuildPostgresCheck(t *testing.T) {
	// The generic dispatch picks up any registered protocol — postgres needed no
	// change to buildCheck. Alias "postgresql" resolves too.
	for _, typ := range []string{"postgres", "postgresql"} {
		assertBuildConnCheck(t, "db", map[string]any{"type": typ, "user": "monitor"}, "postgres", 5432,
			func(c conn.Config) bool { return c.Host == "127.0.0.1" })
	}
}

func TestBuildRedisCheckUserOptional(t *testing.T) {
	// redis does not require a user (password-only / no-auth) — must build with
	// just a password, and default to port 6379.
	assertBuildConnCheck(t, "cache", map[string]any{"type": "redis", "password": "secret"}, "redis", 6379,
		func(c conn.Config) bool { return c.Password == "secret" })
}

func TestBuildIMAPCheckAnonymousAndLogin(t *testing.T) {
	assertBuildConnCheckVariants(t, "mail",
		// Anonymous: no user/password — must build (imap allows it), default port 143.
		map[string]any{"type": "imap", "host": "mail.example"},
		func(cc connCheck) bool {
			return cc.proto.Name() == "imap" && cc.cfg.Port == 143 && cc.cfg.Host == "mail.example"
		},
		// With credentials + implicit TLS on 993.
		map[string]any{"type": "imap", "port": 993, "tls": true, "user": "joe", "password": "p"},
		func(cc connCheck) bool { return cc.cfg.Port == 993 && cc.cfg.User == "joe" && cc.cfg.TLS == "true" })
}

func TestBuildPOPCheck(t *testing.T) {
	// Anonymous (no user), default port 110; alias pop3 resolves.
	assertProtocolAliases(t, "mail", []string{"pop", "pop3"}, "pop", 110)
}

func TestBuildNNTPCheck(t *testing.T) {
	// Anonymous (no user), default port 119; alias nntps resolves.
	assertProtocolAliases(t, "news", []string{"nntp", "nntps"}, "nntp", 119)

	// NNTPS with credentials on 563.
	built, warns := Build(map[string]any{
		"news": map[string]any{"type": "nntp", "port": 563, "tls": true, "user": "joe", "password": "p"},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("nntps with creds should build: warns=%v", warns)
	}
	if cc := built[0].Check.(connCheck); cc.cfg.Port != 563 || cc.cfg.TLS != "true" || cc.cfg.User != "joe" {
		t.Fatalf("cfg = %+v", cc.cfg)
	}
}

func TestBuildSMTPCheck(t *testing.T) {
	assertBuildConnCheckVariants(t, "mx",
		// Anonymous (no user), default port 25.
		map[string]any{"type": "smtp", "host": "mail.example"},
		func(cc connCheck) bool { return cc.proto.Name() == "smtp" && cc.cfg.Port == 25 },
		// Submission with credentials on 587.
		map[string]any{"type": "smtp", "port": 587, "user": "joe", "password": "p"},
		func(cc connCheck) bool { return cc.cfg.Port == 587 })
}

func TestBuildSMTPAcceptanceCheck(t *testing.T) {
	cc := buildConnCheckForTest(t, "gmail", map[string]any{
		"type":      conn.ProtocolNameSMTPAcceptance,
		"helo":      "mail.sender.example",
		"mail_from": "probe@sender.example",
		"recipient": "canary@Gmail.Example",
		"starttls":  "opportunistic",
		"port":      2525,
		"interface": "eth1",
	})
	if cc.proto.Name() != conn.ProtocolNameSMTPAcceptance || cc.cfg.Host != "gmail.example" || cc.cfg.Port != 2525 {
		t.Fatalf("cfg = %+v, proto = %s", cc.cfg, cc.proto.Name())
	}
	want := map[string]string{
		conn.ParamKeySMTPHelo:      "mail.sender.example",
		conn.ParamKeySMTPMailFrom:  "probe@sender.example",
		conn.ParamKeySMTPRecipient: "canary@Gmail.Example",
		conn.ParamKeySMTPStartTLS:  conn.SMTPStartTLSOpportunistic,
	}
	for key, value := range want {
		if cc.cfg.Params[key] != value {
			t.Errorf("params[%s] = %q, want %q", key, cc.cfg.Params[key], value)
		}
	}
	if len(cc.ifaces) != 1 || cc.ifaces[0] != "eth1" {
		t.Fatalf("interfaces = %v", cc.ifaces)
	}
}

func TestBuildSMTPAcceptanceRejectsAmbiguousTarget(t *testing.T) {
	_, warns := Build(map[string]any{
		"gmail": map[string]any{
			"type": conn.ProtocolNameSMTPAcceptance, "host": "mx.example",
			"helo": "mail.sender.example", "mail_from": "probe@sender.example", "recipient": "canary@gmail.example",
		},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) != 1 || !strings.Contains(warns[0], "does not support host") {
		t.Fatalf("warnings = %v", warns)
	}
}

func TestSMTPAcceptanceUnsupportedFields(t *testing.T) {
	want := [7]string{
		CheckKeyHost, CheckKeySocket, CheckKeyUser, CheckKeyPassword,
		CheckKeyDatabase, CheckKeyQuery, CheckKeyTLS,
	}
	if got := SMTPAcceptanceUnsupportedFields(); got != want {
		t.Fatalf("SMTPAcceptanceUnsupportedFields() = %v, want %v", got, want)
	}
}

func TestBuildFPMCheck(t *testing.T) {
	assertBuildConnCheckVariants(t, "php",
		// Unix socket form: no user; socket carried into the config.
		map[string]any{"type": "fpm", "socket": "/run/php/php8.2-fpm.sock"},
		func(cc connCheck) bool {
			return cc.proto.Name() == "fpm" && cc.cfg.Socket == "/run/php/php8.2-fpm.sock"
		},
		// TCP form via the php-fpm alias, default port 9000.
		map[string]any{"type": "php-fpm", "host": "127.0.0.1"},
		func(cc connCheck) bool { return cc.cfg.Port == 9000 })
}

func TestBuildDNSCheck(t *testing.T) {
	assertBuildConnCheck(t, "resolver",
		map[string]any{"type": "dns", "host": "1.1.1.1", "query": "example.com"},
		"dns", 53, func(c conn.Config) bool { return c.Query == "example.com" })
	_, warns := Build(map[string]any{
		"resolver": map[string]any{"type": "dns", "host": "1.1.1.1", "query": "example..com"},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) == 0 || !strings.Contains(warns[0], "not a valid DNS name") {
		t.Fatalf("an unpackable query should fail the build, got %v", warns)
	}
}

func TestBuildFTPCheck(t *testing.T) {
	assertCredentialTLSCheck(t, "ftp", "ftp", 21, 990)
}

func TestBuildSSHCheck(t *testing.T) {
	assertBuildConnCheckVariants(t, "ssh",
		// Anonymous (no user), default port 22, with fingerprint-change detection.
		map[string]any{"type": "ssh", "host": "host.example", "on_change": true},
		func(cc connCheck) bool {
			return cc.proto.Name() == "ssh" && cc.cfg.Port == 22 && cc.onChange && cc.state != nil
		},
		// With credentials.
		map[string]any{"type": "ssh", "host": "host.example", "user": "admin", "password": "p"},
		func(cc connCheck) bool { return cc.cfg.User == "admin" && cc.cfg.Password == "p" })
}

func TestBuildNTPCheck(t *testing.T) {
	assertBuildConnCheck(t, "clock",
		map[string]any{"type": "ntp", "host": "pool.ntp.org"}, "ntp", 123, nil)
}

func TestBuildSNMPCheck(t *testing.T) {
	assertBuildConnCheckVariants(t, "router",
		// v2c anonymous (community), default port 161, with identity-change detection.
		map[string]any{"type": "snmp", "host": "10.0.0.1", "on_change": true},
		func(cc connCheck) bool {
			return cc.proto.Name() == "snmp" && cc.cfg.Port == 161 && cc.onChange
		},
		// v3 with user/password.
		map[string]any{"type": "snmp", "host": "10.0.0.1", "user": "monitor", "password": "p"},
		func(cc connCheck) bool { return cc.cfg.User == "monitor" && cc.cfg.Password == "p" })
}

func TestBuildTFTPCheck(t *testing.T) {
	assertBuildConnCheck(t, "pxe",
		map[string]any{"type": "tftp", "host": "10.0.0.2", "query": "pxelinux.0"},
		"tftp", 69, func(c conn.Config) bool { return c.Query == "pxelinux.0" })
}

func TestBuildLDAPCheck(t *testing.T) {
	assertBuildConnCheckVariants(t, "dir",
		// Anonymous (no user), default port 389.
		map[string]any{"type": "ldap", "host": "ldap.example"},
		func(cc connCheck) bool { return cc.proto.Name() == "ldap" && cc.cfg.Port == 389 },
		// LDAPS + simple bind.
		map[string]any{"type": "ldap", "host": "ldap.example", "port": 636, "tls": true,
			"user": "cn=monitor,dc=example,dc=com", "password": "p"},
		func(cc connCheck) bool { return cc.cfg.Port == 636 && cc.cfg.TLS == "true" && cc.cfg.User != "" })
}

func TestBuildAJPCheck(t *testing.T) {
	assertBuildConnCheck(t, "tomcat",
		map[string]any{"type": "ajp", "host": "127.0.0.1"}, "ajp", 8009, nil)
}

func TestBuildIPPCheck(t *testing.T) {
	assertProtocolAliases(t, "printer", []string{"ipp", "cups"}, "ipp", 631)
}

func TestBuildRsyncCheck(t *testing.T) {
	assertProtocolAliases(t, "backup", []string{"rsync", "rsyncd"}, "rsync", 873)
}

func TestBuildSyncthingCheck(t *testing.T) {
	assertBuildConnCheckVariants(t, "sync",
		// Anonymous health check: no user, default port 8384.
		map[string]any{"type": "syncthing", "host": "127.0.0.1"},
		func(cc connCheck) bool { return cc.proto.Name() == "syncthing" && cc.cfg.Port == 8384 },
		// API key (password) + HTTPS skip-verify carried through.
		map[string]any{"type": "syncthing", "password": "the-key", "tls": "skip-verify"},
		func(cc connCheck) bool { return cc.cfg.Password == "the-key" && cc.cfg.TLS == "skip-verify" })
}

func TestBuildPrometheusCheck(t *testing.T) {
	assertProtocolAliases(t, "mon", []string{"prometheus", "prom"}, "prometheus", 9090)
}

func TestBuildCloudflaredCheck(t *testing.T) {
	assertProtocolAliases(t, "tunnel", []string{"cloudflared", "cloudflare-tunnel"}, "cloudflared", 60123)
}

func TestBuildInfluxdbCheck(t *testing.T) {
	assertProtocolAliases(t, "tsdb", []string{"influxdb", "influx"}, "influxdb", 8086)
	// https via tls is carried through.
	if cc := buildConnCheckForTest(t, "tsdb", map[string]any{"type": "influxdb", "host": "127.0.0.1", "tls": "skip-verify"}); cc.cfg.TLS != "skip-verify" {
		t.Fatalf("tls = %q", cc.cfg.TLS)
	}
}

func TestBuildUnifiCheck(t *testing.T) {
	assertProtocolAliases(t, "unifi", []string{"unifi", "unifi-controller", "unifi-network"}, "unifi", 8443)
	// tls: true (require a valid certificate) is carried through.
	built, _ := Build(map[string]any{
		"unifi": map[string]any{"type": "unifi", "host": "10.0.0.1", "tls": true},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.TLS != "true" {
		t.Fatalf("tls = %q", cc.cfg.TLS)
	}
}

func TestBuildDBusCheck(t *testing.T) {
	// No socket/query -> the system bus default address; default port 0.
	built, warns := Build(map[string]any{
		"bus": map[string]any{"type": "dbus"},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("dbus check should build: warns=%v", warns)
	}
	cc := built[0].Check.(connCheck)
	if cc.proto.Name() != "dbus" || cc.cfg.Port != 0 {
		t.Fatalf("cfg = %+v", cc.cfg)
	}
	if cc.cfg.Socket != "unix:path=/run/dbus/system_bus_socket" {
		t.Fatalf("default address = %q", cc.cfg.Socket)
	}

	// A socket path is wrapped as unix:path=.
	built, _ = Build(map[string]any{
		"bus": map[string]any{"type": "dbus", "socket": "/run/dbus/system_bus_socket"},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.Socket != "unix:path=/run/dbus/system_bus_socket" {
		t.Fatalf("socket address = %q", cc.cfg.Socket)
	}

	// A full D-Bus address in query is used verbatim.
	built, _ = Build(map[string]any{
		"bus": map[string]any{"type": "dbus", "query": "tcp:host=10.0.0.5,port=44444"},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.Socket != "tcp:host=10.0.0.5,port=44444" {
		t.Fatalf("query address = %q", cc.cfg.Socket)
	}

	// A named service carries both stable target fields without losing either
	// one in the protocol params map.
	built, warns = Build(map[string]any{
		"libvirt-dbus": map[string]any{
			"type":           "dbus",
			"bus_name":       "org.libvirt",
			"object_path":    "/org/libvirt",
			"probe":          "property",
			"dbus_interface": "org.libvirt.Connect",
			"property":       "Version",
			"require_owner":  true,
		},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("named dbus check should build: warns=%v", warns)
	}
	cc = built[0].Check.(connCheck)
	if cc.cfg.Params[conn.ParamKeyDBusBusName] != "org.libvirt" ||
		cc.cfg.Params[conn.ParamKeyDBusObjectPath] != "/org/libvirt" ||
		cc.cfg.Params[conn.ParamKeyDBusProbe] != conn.DBusProbeProperty ||
		cc.cfg.Params[conn.ParamKeyDBusInterface] != "org.libvirt.Connect" ||
		cc.cfg.Params[conn.ParamKeyDBusProperty] != "Version" ||
		cc.cfg.Params[conn.ParamKeyDBusRequireOwner] != conn.ParamValueTrue {
		t.Fatalf("named dbus params = %v", cc.cfg.Params)
	}
}

func TestBuildDBusCheckRejectsInvalidTarget(t *testing.T) {
	tests := []struct {
		name  string
		entry map[string]any
		want  string
	}{
		{name: "missing object path", entry: map[string]any{"type": "dbus", "bus_name": "org.libvirt"}, want: "object_path is required"},
		{name: "missing bus name", entry: map[string]any{"type": "dbus", "object_path": "/org/libvirt"}, want: "bus_name is required"},
		{name: "invalid bus name", entry: map[string]any{"type": "dbus", "bus_name": ":1.42", "object_path": "/org/libvirt"}, want: "not a valid well-known"},
		{name: "invalid object path", entry: map[string]any{"type": "dbus", "bus_name": "org.libvirt", "object_path": "org/libvirt"}, want: "not a valid D-Bus object path"},
		{name: "unknown probe", entry: map[string]any{"type": "dbus", "bus_name": "org.libvirt", "object_path": "/org/libvirt", "probe": "call"}, want: "probe must be"},
		{name: "peer interface", entry: map[string]any{"type": "dbus", "bus_name": "org.libvirt", "object_path": "/org/libvirt", "dbus_interface": "org.libvirt.Connect"}, want: "dbus_interface is not supported"},
		{name: "property missing interface", entry: map[string]any{"type": "dbus", "bus_name": "org.libvirt", "object_path": "/org/libvirt", "probe": "property", "property": "Version"}, want: "dbus_interface is required"},
		{name: "property missing property", entry: map[string]any{"type": "dbus", "bus_name": "org.libvirt", "object_path": "/org/libvirt", "probe": "property", "dbus_interface": "org.libvirt.Connect"}, want: "property is required"},
		{name: "owner required without target", entry: map[string]any{"type": "dbus", "require_owner": true}, want: "bus_name is required when require_owner is set"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			built, warns := Build(map[string]any{"target": test.entry}, Deps{DefaultTimeout: time.Second})
			if len(built) != 0 || len(warns) != 1 || !strings.Contains(warns[0], test.want) {
				t.Fatalf("Build() = built %v warns %v, want %q", built, warns, test.want)
			}
		})
	}
}

func TestDBusTargetEntrySchema(t *testing.T) {
	wantFields := [5]string{"bus_name", "object_path", "probe", "dbus_interface", "property"}
	if got := DBusTargetStringFields(); got != wantFields {
		t.Fatalf("DBusTargetStringFields() = %v, want %v", got, wantFields)
	}
	entry := map[string]any{
		CheckKeyDBusBusName:      "org.libvirt",
		CheckKeyDBusObjectPath:   "/org/libvirt",
		CheckKeyDBusProbe:        conn.DBusProbeProperty,
		CheckKeyDBusInterface:    "org.libvirt.Connect",
		CheckKeyDBusProperty:     "Version",
		CheckKeyDBusRequireOwner: true,
	}
	wantTarget := conn.DBusTarget{
		BusName:       "org.libvirt",
		ObjectPath:    "/org/libvirt",
		Probe:         conn.DBusProbeProperty,
		DBusInterface: "org.libvirt.Connect",
		Property:      "Version",
		RequireOwner:  true,
	}
	if got := DBusTargetFromEntry(entry); got != wantTarget {
		t.Fatalf("DBusTargetFromEntry() = %+v, want %+v", got, wantTarget)
	}
}

func TestBuildAvahiCheck(t *testing.T) {
	// No socket/query -> the system bus default address; default port 0; alias
	// avahi-daemon resolves.
	for _, typ := range []string{"avahi", "avahi-daemon"} {
		built, warns := Build(map[string]any{
			"mdns": map[string]any{"type": typ},
		}, Deps{DefaultTimeout: time.Second})
		if len(warns) != 0 || len(built) != 1 {
			t.Fatalf("%s check should build: warns=%v", typ, warns)
		}
		cc := built[0].Check.(connCheck)
		if cc.proto.Name() != "avahi" || cc.cfg.Port != 0 {
			t.Fatalf("%s cfg = %+v", typ, cc.cfg)
		}
		if cc.cfg.Socket != "unix:path=/run/dbus/system_bus_socket" {
			t.Fatalf("default address = %q", cc.cfg.Socket)
		}
	}

	// A full D-Bus address in query is used verbatim.
	built, _ := Build(map[string]any{
		"mdns": map[string]any{"type": "avahi", "query": "tcp:host=10.0.0.5,port=44444"},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.Socket != "tcp:host=10.0.0.5,port=44444" {
		t.Fatalf("query address = %q", cc.cfg.Socket)
	}
}

func TestBuildLibvirtCheck(t *testing.T) {
	// No socket and no host -> default to the local Unix socket; alias libvirtd
	// resolves; default TCP port 16509.
	for _, typ := range []string{"libvirt", "libvirtd"} {
		built, warns := Build(map[string]any{
			"vm": map[string]any{"type": typ},
		}, Deps{DefaultTimeout: time.Second})
		if len(warns) != 0 || len(built) != 1 {
			t.Fatalf("%s check should build: warns=%v", typ, warns)
		}
		cc := built[0].Check.(connCheck)
		if cc.proto.Name() != "libvirt" || cc.cfg.Port != 16509 {
			t.Fatalf("%s cfg = %+v", typ, cc.cfg)
		}
		if cc.cfg.Socket != "/run/libvirt/libvirt-sock" {
			t.Fatalf("%s should default to the local socket, got %q", typ, cc.cfg.Socket)
		}
	}

	// An explicit host selects TCP: no default socket is injected.
	built, warns := Build(map[string]any{
		"vm": map[string]any{"type": "libvirt", "host": "10.0.0.4", "query": "lxc:///"},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("tcp libvirt should build: warns=%v", warns)
	}
	cc := built[0].Check.(connCheck)
	if cc.cfg.Socket != "" || cc.cfg.Host != "10.0.0.4" || cc.cfg.Query != "lxc:///" {
		t.Fatalf("cfg = %+v", cc.cfg)
	}

	// An explicit socket is kept verbatim.
	built, _ = Build(map[string]any{
		"vm": map[string]any{"type": "libvirt", "socket": "/run/libvirt/libvirt-sock"},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.Socket != "/run/libvirt/libvirt-sock" {
		t.Fatalf("cfg = %+v", cc.cfg)
	}
}

func TestBuildRspamdCheck(t *testing.T) {
	assertBuildConnCheck(t, "spam",
		map[string]any{"type": "rspamd", "host": "127.0.0.1", "tls": "skip-verify"},
		"rspamd", 11334, func(c conn.Config) bool { return c.TLS == "skip-verify" })
}

func TestBuildDHCPCheck(t *testing.T) {
	// Broadcast form: interface + optional fixed MAC carried into Params; alias
	// dhcpd resolves; default port 67.
	for _, typ := range []string{"dhcp", "dhcpd"} {
		built, warns := Build(map[string]any{
			"leases": map[string]any{"type": typ, "interface": "eth0", "mac": "aa:bb:cc:dd:ee:ff"},
		}, Deps{DefaultTimeout: time.Second})
		if len(warns) != 0 || len(built) != 1 {
			t.Fatalf("%s check should build: warns=%v", typ, warns)
		}
		cc := built[0].Check.(connCheck)
		if cc.proto.Name() != "dhcp" || cc.cfg.Port != 67 {
			t.Fatalf("%s cfg = %+v", typ, cc.cfg)
		}
		if len(cc.ifaces) != 1 || cc.ifaces[0] != "eth0" || cc.cfg.Params["mac"] != "aa:bb:cc:dd:ee:ff" {
			t.Fatalf("%s ifaces=%v params=%v", typ, cc.ifaces, cc.cfg.Params)
		}
	}

	// Unicast form: no interface, no MAC params.
	built, warns := Build(map[string]any{
		"leases": map[string]any{"type": "dhcp", "host": "10.0.0.1"},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("unicast dhcp should build: warns=%v", warns)
	}
	if cc := built[0].Check.(connCheck); cc.cfg.Host != "10.0.0.1" || len(cc.cfg.Params) != 0 {
		t.Fatalf("cfg = %+v", cc.cfg)
	}

	// An invalid MAC, or one that is not a 6-byte Ethernet address, fails the
	// build with a clear message.
	for _, mac := range []string{"not-a-mac", "aa:bb:cc:dd:ee:ff:00:11"} {
		_, warns = Build(map[string]any{
			"leases": map[string]any{"type": "dhcp", "interface": "eth0", "mac": mac},
		}, Deps{DefaultTimeout: time.Second})
		if len(warns) == 0 || !strings.Contains(warns[0], "mac") {
			t.Fatalf("mac %q should warn, got %v", mac, warns)
		}
	}
}

func TestBuildDHClientCheck(t *testing.T) {
	for _, typ := range []string{"dhclient", "dhcp-client"} {
		built, warns := Build(map[string]any{
			"client": map[string]any{"type": typ, "host": "0.0.0.0"},
		}, Deps{DefaultTimeout: time.Second})
		if len(warns) != 0 || len(built) != 1 {
			t.Fatalf("%s check should build: warns=%v", typ, warns)
		}
		cc := built[0].Check.(connCheck)
		if cc.proto.Name() != "dhclient" || cc.cfg.Port != 68 || cc.cfg.Host != "0.0.0.0" {
			t.Fatalf("%s cfg = %+v", typ, cc.cfg)
		}
	}

	built, warns := Build(map[string]any{
		"client": map[string]any{"type": "dhclient", "lease_file": "/var/lib/dhcp/dhclient.leases"},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("dhclient lease_file check should build: warns=%v", warns)
	}
	if cc := built[0].Check.(connCheck); cc.cfg.Query != "/var/lib/dhcp/dhclient.leases" {
		t.Fatalf("lease file query = %q", cc.cfg.Query)
	}
}

func TestBuildSMBCheck(t *testing.T) {
	// Anonymous (no user): builds, default port 445.
	assertProtocolAliases(t, "share", []string{"smb", "samba", "cifs"}, "smb", 445)
	// With credentials + a share to verify.
	built, _ := Build(map[string]any{
		"share": map[string]any{"type": "smb", "host": "fs", "user": `WG\joe`, "password": "p", "query": "data"},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.User != `WG\joe` || cc.cfg.Query != "data" {
		t.Fatalf("cfg = %+v", cc.cfg)
	}
}

func TestBuildSpamdCheck(t *testing.T) {
	assertProtocolAliases(t, "sa", []string{"spamd", "spamassassin"}, "spamd", 783)
	// Unix socket form.
	built, _ := Build(map[string]any{
		"sa": map[string]any{"type": "spamd", "socket": "/run/spamd.sock"},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.Socket != "/run/spamd.sock" {
		t.Fatalf("socket = %q", cc.cfg.Socket)
	}
}

func TestBuildClamdCheck(t *testing.T) {
	assertProtocolAliases(t, "av", []string{"clamd", "clamav"}, "clamd", 3310)

	// Unix socket form, and the inherited on_version_change toggle.
	built, _ := Build(map[string]any{
		"av": map[string]any{"type": "clamd", "socket": "/run/clamav/clamd.ctl", "on_version_change": true},
	}, Deps{DefaultTimeout: time.Second})
	cc := built[0].Check.(connCheck)
	if cc.cfg.Socket != "/run/clamav/clamd.ctl" || !cc.onVersionChange {
		t.Fatalf("cfg = %+v onVersionChange=%v", cc.cfg, cc.onVersionChange)
	}
}

func TestBuildGlusterFSCheck(t *testing.T) {
	assertProtocolAliases(t, "gfs", []string{"glusterfs", "glusterd", "gluster"}, "glusterfs", 24007)
}

func TestBuildCephCheck(t *testing.T) {
	assertProtocolAliases(t, "mon", []string{"ceph", "ceph-mon"}, "ceph", 3300)
}

func TestBuildVarnishCheck(t *testing.T) {
	assertProtocolAliases(t, "cache", []string{"varnish", "varnishadm"}, "varnish", 6082)
}

func TestBuildOpenvswitchCheck(t *testing.T) {
	assertProtocolAliases(t, "sw", []string{"openvswitch", "ovs", "ovsdb", "ovsdb-server"}, "openvswitch", 6640)
	// Unix socket form.
	built, _ := Build(map[string]any{
		"sw": map[string]any{"type": "ovs", "socket": "/run/openvswitch/db.sock"},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.Socket != "/run/openvswitch/db.sock" {
		t.Fatalf("socket = %q", cc.cfg.Socket)
	}
}

func TestBuildMQTTCheck(t *testing.T) {
	assertCredentialTLSCheck(t, "broker", "mqtt", 1883, 8883)
	_, warns := Build(map[string]any{
		"broker": map[string]any{"type": "mqtt", "host": "127.0.0.1", "password": "p"},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) == 0 || !strings.Contains(warns[0], "password requires a user") {
		t.Fatalf("a password without a user should fail the build, got %v", warns)
	}
}

func TestBuildSieveCheck(t *testing.T) {
	assertProtocolAliases(t, "filter", []string{"sieve", "managesieve"}, "sieve", 4190)
}

func TestBuildAsteriskCheck(t *testing.T) {
	assertProtocolAliases(t, "pbx", []string{"asterisk", "ami"}, "asterisk", 5038)
}

func TestBuildGuacdCheck(t *testing.T) {
	assertProtocolAliases(t, "guac", []string{"guacd", "guacamole"}, "guacd", 4822)

	// query selects the Guacamole protocol to handshake with.
	if cc := buildConnCheckForTest(t, "guac", map[string]any{"type": "guacd", "host": "127.0.0.1", "query": "rdp"}); cc.cfg.Query != "rdp" {
		t.Fatalf("query = %q, want rdp", cc.cfg.Query)
	}
}

func TestBuildRDPCheck(t *testing.T) {
	assertProtocolAliases(t, "desktop", []string{"rdp", "ms-wbt-server"}, "rdp", 3389)
}

func TestBuildNFSCheck(t *testing.T) {
	assertProtocolAliases(t, "share", []string{"nfs", "nfs-server", "nfsd"}, "nfs", 2049)
}

func TestBuildMountdCheck(t *testing.T) {
	assertProtocolAliases(t, "mnt", []string{"mountd", "rpc.mountd", "nfs-mountd"}, "mountd", 20048)
	// An explicit port (mountd often runs on a configured/random port) is kept.
	built, _ := Build(map[string]any{
		"mnt": map[string]any{"type": "mountd", "host": "127.0.0.1", "port": 32767},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.Port != 32767 {
		t.Fatalf("port = %d", cc.cfg.Port)
	}
}

func TestBuildStatdCheck(t *testing.T) {
	assertProtocolAliases(t, "sm", []string{"statd", "rpc.statd", "nsm", "nfs-statd"}, "statd", 662)
	// An explicit port (statd often runs on a configured/random port) is kept.
	built, _ := Build(map[string]any{
		"sm": map[string]any{"type": "statd", "host": "127.0.0.1", "port": 32765},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.Port != 32765 {
		t.Fatalf("port = %d", cc.cfg.Port)
	}
}

func TestBuildOpenVPNCheck(t *testing.T) {
	for _, typ := range []string{"openvpn", "ovpn"} {
		built, warns := Build(map[string]any{
			"vpn": map[string]any{"type": typ, "host": "10.0.0.1"},
		}, Deps{DefaultTimeout: time.Second})
		if len(warns) != 0 || len(built) != 1 {
			t.Fatalf("%s check should build: warns=%v", typ, warns)
		}
		cc := built[0].Check.(connCheck)
		if cc.proto.Name() != "openvpn" || cc.cfg.Port != 1194 {
			t.Fatalf("%s cfg = %+v", typ, cc.cfg)
		}
		if cc.cfg.Params["transport"] != "" {
			t.Fatalf("default transport should be unset (udp), got %q", cc.cfg.Params["transport"])
		}
	}
	// transport: tcp is carried through params.
	built, _ := Build(map[string]any{
		"vpn": map[string]any{"type": "openvpn", "host": "10.0.0.1", "transport": "TCP"},
	}, Deps{DefaultTimeout: time.Second})
	if cc := built[0].Check.(connCheck); cc.cfg.Params["transport"] != "tcp" {
		t.Fatalf("transport = %q", cc.cfg.Params["transport"])
	}
	// An invalid transport is rejected.
	if _, warns := Build(map[string]any{
		"vpn": map[string]any{"type": "openvpn", "host": "10.0.0.1", "transport": "sctp"},
	}, Deps{DefaultTimeout: time.Second}); len(warns) == 0 {
		t.Fatal("an invalid transport must warn")
	}
}

func TestBuildNebulaCheck(t *testing.T) {
	assertProtocolAliases(t, "mesh", []string{"nebula", "nebula-vpn"}, "nebula", 4242)
}

func TestBuildRpcbindCheck(t *testing.T) {
	assertProtocolAliases(t, "rpc", []string{"rpcbind", "portmap", "portmapper"}, "rpcbind", 111)
}

func TestBuildUnixSocketChecks(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, socket string
	}{
		{"fail2ban", "fail2ban", "/run/fail2ban/fail2ban.sock"},
		{"lvmpolld", "lvmpolld", "/run/lvm/lvmpolld.socket"},
		{"acpid", "acpid", "/run/acpid.socket"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertUnixSocketCheck(t, tc.name, tc.protocol, tc.socket)
		})
	}
}

// A ceph check with a socket asks that daemon's admin socket; `query` is the
// admin command it sends.
func TestBuildCephAdminSocketCheck(t *testing.T) {
	c := buildConnCheckForTest(t, "admin", map[string]any{
		"type": "ceph", "socket": "/run/ceph/ceph-mon.node1.asok", "query": "mon_status",
	})
	if c.proto.Name() != conn.ProtocolNameCeph || c.cfg.Socket != "/run/ceph/ceph-mon.node1.asok" || c.cfg.Query != "mon_status" {
		t.Fatalf("cfg = %+v", c.cfg)
	}
}

func TestBuildUnknownTypeStillWarns(t *testing.T) {
	_, warns := Build(map[string]any{
		"x": map[string]any{"type": "nope"},
	}, Deps{DefaultTimeout: time.Second})
	if len(warns) == 0 || !strings.Contains(warns[0], "nope") {
		t.Fatalf("unknown type should still warn, got %v", warns)
	}
}

// An observation that carries no identity must neither report a change nor
// overwrite the identity on record. A D-Bus name that is activatable but not
// currently activated answers without an owner, so a service that starts and
// stops on demand would otherwise alert on every transition.
func TestConnCheckOnChangeIgnoresAnIdentitylessObservation(t *testing.T) {
	fp := ""
	c := connCheck{
		name: "dbus", timeout: time.Second,
		proto: fakeProto{},
		cfg:   conn.Config{Host: "h", Port: 0},
		probe: func(context.Context, conn.Config) (conn.Result, error) {
			return conn.Result{Extra: map[string]string{"fingerprint": fp}}, nil
		},
		onChange: true,
		state:    &connState{},
	}
	// Two cycles with no owner at all: nothing to compare, nothing to report.
	for i := range 2 {
		if res := c.Run(context.Background()); !res.OK {
			t.Fatalf("cycle %d: an unowned activatable name must stay ok: %q", i, res.Message)
		}
	}
	// The service is activated: this is the first identity ever observed, so it
	// becomes the baseline rather than a change against a phantom "" baseline.
	fp = ":1.42"
	if res := c.Run(context.Background()); !res.OK {
		t.Fatalf("the first observed identity must prime, not alert: %q", res.Message)
	}
	// It goes idle again: still no change, and the baseline must survive.
	fp = ""
	if res := c.Run(context.Background()); !res.OK {
		t.Fatalf("going unowned again must not alert: %q", res.Message)
	}
	// A genuinely different owner is still reported.
	fp = ":1.99"
	res := c.Run(context.Background())
	if res.OK {
		t.Fatal("a real owner change must still fail the check")
	}
	if res.Data["fingerprint_old"] != ":1.42" || res.Data["fingerprint"] != ":1.99" {
		t.Fatalf("the retained baseline must be the last real identity: %v", res.Data)
	}
}

func TestConnCheckCompactSummaryAndFailedTarget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		result      conn.Result
		err         error
		wantSummary bool
	}{
		{name: "success", result: conn.Result{Version: "8.0"}, wantSummary: true},
		{name: "protocol failure", result: conn.Result{Failure: "access denied"}},
		{name: "timeout", err: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := connCheck{name: "db", timeout: time.Second, proto: fakeProto{}, cfg: conn.Config{Host: "db.test", Port: 3306},
				probe: func(context.Context, conn.Config) (conn.Result, error) { return tc.result, tc.err }}
			res := c.Run(t.Context())
			if _, ok := res.Data[DataKeySummary]; ok != tc.wantSummary {
				t.Fatalf("compact summary = %v", res.Data)
			}
			if res.Data[DataKeyHost] != "db.test" || res.Data[DataKeyPort] != 3306 {
				t.Fatalf("target lost: %v", res.Data)
			}
			if tc.err != nil {
				if _, ok := res.Data[DataKeyLatencyMS]; ok {
					t.Fatal("timeout reports a successful latency sample")
				}
				if !res.Unavailable || !strings.Contains(res.Message, tc.err.Error()) {
					t.Fatalf("diagnostic lost: %+v", res)
				}
			}
		})
	}
}

func TestConnCheckProtocolFailureIsFailingNotUnavailable(t *testing.T) {
	c := connCheck{name: "resolver", timeout: time.Second, proto: fakeProto{}, cfg: conn.Config{Host: "10.0.0.1", Port: 53},
		expect: []jsonAssertion{{path: "rcode", valueMatcher: newValueMatcher("==", "NOERROR")}},
		probe: func(context.Context, conn.Config) (conn.Result, error) {
			return conn.Result{Failure: `DNS query for "example.com" returned REFUSED`, Extra: map[string]string{"rcode": "REFUSED", "answers": "0"}}, nil
		}}
	res := c.Run(t.Context())
	if res.Unavailable || res.Observation() != ObservationFailing {
		t.Fatalf("a protocol verdict must fail the check, not mark it unavailable: %+v", res)
	}
	if !strings.Contains(res.Message, "REFUSED") || res.Data["rcode"] != "REFUSED" {
		t.Fatalf("verdict evidence lost: %+v", res)
	}
}

func TestConfigureDNSQType(t *testing.T) {
	var cfg conn.Config
	if err := configureDNS(&cfg, map[string]any{CheckKeyQType: "soa"}); err != nil || cfg.Params[conn.ParamKeyQType] != "SOA" {
		t.Fatalf("qtype not normalised into params: %v %v", cfg.Params, err)
	}
	cfg = conn.Config{}
	if err := configureDNS(&cfg, map[string]any{}); err != nil || cfg.Params[conn.ParamKeyQType] != "" {
		t.Fatalf("absent qtype must leave params alone: %v %v", cfg.Params, err)
	}
	if err := configureDNS(&cfg, map[string]any{CheckKeyQType: "ANY"}); err == nil || !strings.Contains(err.Error(), "qtype") {
		t.Fatalf("unsupported qtype must be rejected: %v", err)
	}
}
