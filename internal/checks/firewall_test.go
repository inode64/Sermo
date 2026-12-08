package checks

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
)

func TestCountLoadedNftablesRulesHonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := countLoadedNftablesRules(ctx)
	if err == nil {
		t.Fatal("cancelled context must fail")
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("error = %q, want cancelled", err.Error())
	}
}

func TestCountIptablesRules(t *testing.T) {
	out := strings.Join([]string{
		"*filter",
		":INPUT ACCEPT [0:0]",
		"-P FORWARD DROP",
		"-A INPUT -m conntrack --ctstate ESTABLISHED -j ACCEPT",
		" -A INPUT -p tcp --dport 22 -j ACCEPT",
		"COMMIT",
	}, "\n")
	if got := countIptablesRules(out); got != 2 {
		t.Fatalf("countIptablesRules() = %d, want 2", got)
	}
}

func TestFirewallRulesCheckRun(t *testing.T) {
	tests := []struct {
		name    string
		sample  FirewallRulesSample
		err     error
		wantOK  bool
		wantMsg string
	}{
		{
			name:    "enough rules",
			sample:  FirewallRulesSample{Backend: FirewallBackendNftables, Rules: 2},
			wantOK:  true,
			wantMsg: "has 2 rules",
		},
		{
			name:    "no rules",
			sample:  FirewallRulesSample{Backend: FirewallBackendNftables, Rules: 0},
			wantOK:  false,
			wantMsg: "below min 1",
		},
		{
			name:    "sampler error",
			err:     errors.New("nft failed"),
			wantOK:  false,
			wantMsg: "nft failed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := firewallRulesCheck{
				name: "fw", timeout: time.Second,
				backend:  FirewallBackendAuto,
				minRules: 1,
				sampler: func(context.Context, string, execx.Runner) (FirewallRulesSample, error) {
					return tc.sample, tc.err
				},
			}
			res := c.Run(context.Background())
			if res.OK != tc.wantOK {
				t.Fatalf("OK = %v, want %v (%+v)", res.OK, tc.wantOK, res)
			}
			if !strings.Contains(res.Message, tc.wantMsg) {
				t.Fatalf("message = %q, want substring %q", res.Message, tc.wantMsg)
			}
			if tc.err == nil && res.Data["rules"] != tc.sample.Rules {
				t.Fatalf("data rules = %v, want %d", res.Data["rules"], tc.sample.Rules)
			}
		})
	}
}

func TestDefaultFirewallRulesSampler(t *testing.T) {
	tests := []struct {
		name    string
		backend string
		nft     func(context.Context) (uint64, error)
		runner  firewallRuns
		want    FirewallRulesSample
		wantErr string
	}{
		{
			name:    "auto prefers nftables when rules exist",
			backend: FirewallBackendAuto,
			nft:     func(context.Context) (uint64, error) { return 1, nil },
			want:    FirewallRulesSample{Backend: FirewallBackendNftables, Rules: 1},
		},
		{
			name:    "auto falls back to iptables when nftables has no rules",
			backend: FirewallBackendAuto,
			nft:     func(context.Context) (uint64, error) { return 0, nil },
			runner: firewallRuns{
				"iptables-save":  {result: execx.Result{Stdout: "-A INPUT -j ACCEPT\n-A OUTPUT -j ACCEPT\n"}},
				"ip6tables-save": {result: execx.Result{Stdout: "-A INPUT -j ACCEPT\n"}},
			},
			want: FirewallRulesSample{Backend: FirewallBackendIptables, Rules: 3},
		},
		{
			name:    "auto returns nftables zero when legacy tools are unavailable",
			backend: FirewallBackendAuto,
			nft:     func(context.Context) (uint64, error) { return 0, nil },
			want:    FirewallRulesSample{Backend: FirewallBackendNftables, Rules: 0},
		},
		{
			name:    "explicit nftables netlink error",
			backend: FirewallBackendNftables,
			nft:     func(context.Context) (uint64, error) { return 0, errors.New("permission denied") },
			wantErr: "nftables: permission denied",
		},
		{
			name:    "auto names each failed backend once",
			backend: FirewallBackendAuto,
			nft:     func(context.Context) (uint64, error) { return 0, errors.New("permission denied") },
			wantErr: "nftables: permission denied; iptables: ",
		},
		{
			// iptables-nft reads the same nftables tables whose read failed:
			// its zero proves nothing, and publishing it would alert "no firewall".
			name:    "auto reports a failed nftables read instead of a zero iptables count",
			backend: FirewallBackendAuto,
			nft:     func(context.Context) (uint64, error) { return 0, errors.New("netlink receive: interrupted") },
			runner: firewallRuns{
				"iptables-save":  {result: execx.Result{Stdout: "*filter\nCOMMIT\n"}},
				"ip6tables-save": {result: execx.Result{Stdout: "*filter\nCOMMIT\n"}},
			},
			wantErr: "nftables: netlink receive: interrupted",
		},
		{
			name:    "auto reports a failed iptables read instead of the nftables zero",
			backend: FirewallBackendAuto,
			runner: firewallRuns{
				"iptables-save":  {result: execx.Result{ExitCode: 1, Stderr: "iptables-save: can't initialize iptables table `filter'\n"}},
				"ip6tables-save": {result: execx.Result{Stdout: "*filter\nCOMMIT\n"}},
			},
			wantErr: "iptables: iptables-save: iptables-save: can't initialize",
		},
		{
			name:    "iptables reports a failed family instead of a zero sum",
			backend: FirewallBackendIptables,
			runner: firewallRuns{
				"iptables-save":  {result: execx.Result{ExitCode: 1, Stderr: "iptables-save: Permission denied\n"}},
				"ip6tables-save": {result: execx.Result{Stdout: "*filter\nCOMMIT\n"}},
			},
			wantErr: "iptables-save: Permission denied",
		},
		{
			name:    "iptables counts a failed family's peer when it has rules",
			backend: FirewallBackendIptables,
			runner: firewallRuns{
				"iptables-save":  {result: execx.Result{ExitCode: 1, Stderr: "iptables-save: Permission denied\n"}},
				"ip6tables-save": {result: execx.Result{Stdout: "-A INPUT -j ACCEPT\n"}},
			},
			want: FirewallRulesSample{Backend: FirewallBackendIptables, Rules: 1},
		},
		{
			name:    "iptables tolerates an uninstalled family",
			backend: FirewallBackendIptables,
			runner: firewallRuns{
				"iptables-save": {result: execx.Result{Stdout: "*filter\nCOMMIT\n"}},
			},
			want: FirewallRulesSample{Backend: FirewallBackendIptables, Rules: 0},
		},
		{
			name:    "iptables with neither tool installed",
			backend: FirewallBackendIptables,
			wantErr: "iptables-save and ip6tables-save are not installed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.nft == nil {
				tc.nft = func(context.Context) (uint64, error) { return 0, nil }
			}
			prev := nftablesRuleCounter
			nftablesRuleCounter = tc.nft
			defer func() { nftablesRuleCounter = prev }()

			got, err := defaultFirewallRulesSampler(context.Background(), tc.backend, firewallRunner(tc.runner))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Count(err.Error(), "nftables:") > 1 {
					t.Fatalf("error = %v, want substring %q naming nftables at most once", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("defaultFirewallRulesSampler() error = %v", err)
			}
			if strings.Contains(tc.name, "failed family's peer") && got.Unread == "" {
				t.Fatalf("sample = %+v, want the unread family named", got)
			}
			got.Unread = ""
			if got != tc.want {
				t.Fatalf("sample = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestBuildFirewallRulesCheck(t *testing.T) {
	built, warns := Build(map[string]any{
		"fw": map[string]any{"type": "firewall_rules", "backend": "nftables", "min_rules": 2},
	}, Deps{FirewallRulesSampler: func(context.Context, string, execx.Runner) (FirewallRulesSample, error) {
		return FirewallRulesSample{Backend: FirewallBackendNftables, Rules: 2}, nil
	}})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(built) != 1 || !built[0].Check.Run(context.Background()).OK {
		t.Fatal("firewall_rules check should build and pass")
	}

	if _, warns := Build(map[string]any{"fw": map[string]any{"type": "firewall_rules", "backend": "pf"}}, Deps{}); len(warns) == 0 {
		t.Fatal("invalid firewall backend should warn")
	}
	if _, warns := Build(map[string]any{"fw": map[string]any{"type": "firewall_rules", "min_rules": 0}}, Deps{}); len(warns) == 0 {
		t.Fatal("invalid min_rules should warn")
	}
	// min_rules=1 is the lowest valid value (the guard rejects n < 1, not n <= 1).
	if _, warns := Build(map[string]any{
		"fw": map[string]any{"type": "firewall_rules", "backend": "nftables", "min_rules": 1},
	}, Deps{FirewallRulesSampler: func(context.Context, string, execx.Runner) (FirewallRulesSample, error) {
		return FirewallRulesSample{Backend: FirewallBackendNftables, Rules: 1}, nil
	}}); len(warns) != 0 {
		t.Fatalf("min_rules=1 must be valid, got warnings: %v", warns)
	}
}

type firewallRun struct {
	result execx.Result
	err    error
}

func TestFirewallRulesCheckCanceledSampler(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := firewallRulesCheck{
		name: "fw", timeout: time.Millisecond,
		backend: FirewallBackendNftables,
		sampler: func(context.Context, string, execx.Runner) (FirewallRulesSample, error) {
			return FirewallRulesSample{}, context.Canceled
		},
	}
	res := c.Run(ctx)
	if res.OK {
		t.Fatal("canceled firewall sampler must fail")
	}
	if !strings.Contains(res.Message, "firewall: cancelled") {
		t.Fatalf("message = %q, want firewall: cancelled", res.Message)
	}
}

type firewallRuns map[string]firewallRun

// firewallRunner scripts the legacy iptables tools: runs answer exact command
// lines and any other tool fails to start, as an absent binary would.
func firewallRunner(runs firewallRuns) *execxtest.Runner {
	byLine := make(map[string]execx.Result, len(runs))
	errs := make(map[string]error, len(runs))
	for line, run := range runs {
		byLine[line] = run.result
		if run.err != nil {
			errs[line] = run.err
		}
	}
	return &execxtest.Runner{ByLine: byLine, Errs: errs, Default: execx.Result{ExitCode: execx.ExitCodeRunFailure}, Err: fmt.Errorf("legacy firewall tool: %w", exec.ErrNotFound)}
}

// A family that could not be read leaves a sum below min_rules unproven.
func TestFirewallPartialSumBelowMinIsUnavailable(t *testing.T) {
	prev := nftablesRuleCounter
	nftablesRuleCounter = func(context.Context) (uint64, error) { return 0, nil }
	defer func() { nftablesRuleCounter = prev }()
	runner := firewallRunner(firewallRuns{
		"iptables-save":  {result: execx.Result{ExitCode: 4, Stderr: "Another app is currently holding the xtables lock\n"}},
		"ip6tables-save": {result: execx.Result{Stdout: "-A INPUT -j ACCEPT\n-A INPUT -j DROP\n-A OUTPUT -j ACCEPT\n"}},
	})
	c := firewallRulesCheck{name: "fw", timeout: time.Second, backend: FirewallBackendIptables, minRules: 50, runner: runner}
	if res := c.Run(context.Background()); !res.Unavailable {
		t.Fatalf("IPv4 family unread: %q (ok=%v), want unavailable", res.Message, res.OK)
	}
	c.minRules = 1
	if res := c.Run(context.Background()); res.Unavailable || !res.OK {
		t.Fatalf("partial sum reaching min_rules: %q (ok=%v unavailable=%v), want healthy", res.Message, res.OK, res.Unavailable)
	}
}
