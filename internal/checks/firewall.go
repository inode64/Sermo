package checks

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/execx"
	"sermo/internal/output"
)

// Firewall-backend selectors for the `firewall_rules` check's `backend:` field.
// Exported so config validation checks the same vocabulary this owner enforces.
const (
	FirewallBackendAuto     = "auto"
	FirewallBackendNftables = "nftables"
	FirewallBackendIptables = "iptables"
	// FirewallBackendSummary is the user-facing list of firewall backend selectors.
	FirewallBackendSummary = FirewallBackendAuto + ", " + FirewallBackendNftables + " or " + FirewallBackendIptables
	// FirewallDefaultMinRules is the rule count below which an unset
	// min_rules reports a firewall as missing.
	FirewallDefaultMinRules = 1
)

const (
	iptablesSaveIPv4         = "iptables-save"
	iptablesSaveIPv6         = "ip6tables-save"
	iptablesSaveCommandCount = 2
)

// FirewallRulesSample is one observation of loaded packet-filter rules.
type FirewallRulesSample struct {
	Backend string
	Rules   uint64
	// Unread names what could not be read when Rules is a partial sum: the
	// count proves a loaded firewall but not that one below min_rules is short.
	Unread string
}

// FirewallRulesSamplerFunc reads loaded nftables/iptables rules. The backend is
// auto, nftables or iptables. Injected for tests; the default reads nftables via
// netlink and iptables through iptables-save on the configured execx runner.
type FirewallRulesSamplerFunc func(ctx context.Context, backend string, runner execx.Runner) (FirewallRulesSample, error)

// firewallRulesCheck verifies that a packet-filter ruleset is actually loaded.
// It is health-style: OK==true means enough rules exist, so a host watch over it
// fires hooks when the firewall service is active but no rules are present.
type firewallRulesCheck struct {
	base
	backend  string
	minRules uint64
	runner   execx.Runner
	sampler  FirewallRulesSamplerFunc
}

func (c firewallRulesCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start

	sampler := c.sampler
	if sampler == nil {
		sampler = defaultFirewallRulesSampler
	}
	sample, err := sampler(ctx, c.backend, c.runner)
	if err != nil {
		return c.unavailableResult("firewall: "+execx.FormatContextOrError(err, c.timeout), start)
	}
	if sample.Unread != "" && sample.Rules < c.minRules {
		return c.unavailableResult(fmt.Sprintf("firewall: %d rules read, below min %d, with %s", sample.Rules, c.minRules, sample.Unread), start)
	}
	ok := sample.Rules >= c.minRules
	msg := fmt.Sprintf("firewall %s has %d rules (min %d)", sample.Backend, sample.Rules, c.minRules)
	if !ok {
		msg = fmt.Sprintf("firewall %s has %d rules, below min %d", sample.Backend, sample.Rules, c.minRules)
	}
	res := c.result(ok, msg, start)
	res.Data = map[string]any{
		DataKeyBackend:  sample.Backend,
		DataKeyRules:    sample.Rules,
		DataKeyMinRules: c.minRules,
		DataKeyValue:    sample.Rules,
	}
	return res
}

func buildFirewallRulesCheck(b base, entry map[string]any, runner execx.Runner, deps Deps) (Check, string) {
	backend, ok := ParseFirewallBackend(cfgval.AsString(entry[CheckKeyBackend]))
	if !ok {
		return nil, "firewall_rules check backend must be " + FirewallBackendSummary
	}
	minRules := uint64(FirewallDefaultMinRules)
	if v, present := entry[CheckKeyMinRules]; present {
		n, ok := cfgval.Int(v)
		if !ok || n < 1 {
			return nil, "firewall_rules check min_rules must be a positive integer"
		}
		minRules = uint64(n)
	}
	return firewallRulesCheck{
		base:     b,
		backend:  backend,
		minRules: minRules,
		runner:   runner,
		sampler:  deps.FirewallRulesSampler,
	}, ""
}

// ParseFirewallBackend reads a `backend:` selector, unset meaning auto. Config
// validation and the builder share it, so both accept the same vocabulary.
func ParseFirewallBackend(raw string) (string, bool) {
	switch raw {
	case "":
		return FirewallBackendAuto, true
	case FirewallBackendAuto, FirewallBackendNftables, FirewallBackendIptables:
		return raw, true
	default:
		return "", false
	}
}

// defaultFirewallRulesSampler reads loaded nftables/iptables rules.
func defaultFirewallRulesSampler(ctx context.Context, backend string, runner execx.Runner) (FirewallRulesSample, error) {
	switch backend {
	case FirewallBackendAuto:
		nft, nftErr := sampleNftablesRules(ctx)
		if nftErr == nil && nft.Rules > 0 {
			return nft, nil
		}
		iptables, err := sampleIptablesRules(ctx, runner)
		switch {
		// Zero iptables rules stand only when nftables was read too: with its
		// read failed, the rules may be in the tables that could not be read.
		case err == nil && (iptables.Rules > 0 || nftErr == nil):
			if nftErr != nil {
				iptables.Unread = joinFirewallErrors([]error{nftErr, errors.New(iptables.Unread)}).Error()
			}
			return iptables, nil
		case nftErr == nil && errors.Is(err, errIptablesNotInstalled):
			return nft, nil
		}
		var errs []error
		if nftErr != nil {
			errs = append(errs, nftErr) // sampleNftablesRules names the backend
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("iptables: %w", err))
		}
		return FirewallRulesSample{}, joinFirewallErrors(errs)
	case FirewallBackendNftables:
		return sampleNftablesRules(ctx)
	case FirewallBackendIptables:
		return sampleIptablesRules(ctx, runner)
	default:
		return FirewallRulesSample{}, fmt.Errorf("unknown backend %q", backend)
	}
}

func sampleNftablesRules(ctx context.Context) (FirewallRulesSample, error) {
	rules, err := nftablesRuleCounter(ctx)
	if err != nil {
		return FirewallRulesSample{}, fmt.Errorf("nftables: %w", err)
	}
	return FirewallRulesSample{Backend: FirewallBackendNftables, Rules: rules}, nil
}

// errIptablesNotInstalled marks a host with neither legacy tool, which auto
// mode reads as "no iptables" rather than as a failed read.
var errIptablesNotInstalled = errors.New(iptablesSaveIPv4 + " and " + iptablesSaveIPv6 + " are not installed")

// sampleIptablesRules sums both families. A family whose tool is not installed
// contributes nothing; any other failure leaves a zero sum unproven, so it is
// reported instead of a count that would read as "no firewall".
func sampleIptablesRules(ctx context.Context, runner execx.Runner) (FirewallRulesSample, error) {
	var rules uint64
	var errs []error
	read, missing := 0, 0
	for _, command := range [...]string{iptablesSaveIPv4, iptablesSaveIPv6} {
		res, err := runner.Run(ctx, command)
		if err != nil || res.ExitCode != execx.ExitCodeSuccess {
			if execx.IsCommandNotFound(err) {
				missing++
			}
			errs = append(errs, commandResultError(command, res, err))
			continue
		}
		read++
		rules += countIptablesRules(res.Stdout)
	}
	switch {
	case missing == iptablesSaveCommandCount:
		return FirewallRulesSample{}, errIptablesNotInstalled
	case read == 0 || (rules == 0 && read+missing < iptablesSaveCommandCount):
		return FirewallRulesSample{}, joinFirewallErrors(errs)
	}
	sample := FirewallRulesSample{Backend: FirewallBackendIptables, Rules: rules}
	if read+missing < iptablesSaveCommandCount {
		sample.Unread = joinFirewallErrors(errs).Error()
	}
	return sample, nil
}

func joinFirewallErrors(errs []error) error {
	parts := make([]string, 0, len(errs))
	for _, err := range errs {
		if text := err.Error(); text != "" {
			parts = append(parts, text)
		}
	}
	return errors.New(strings.Join(parts, "; "))
}

func commandResultError(command string, res execx.Result, err error) error {
	if res.ExitCode == execx.ExitCodeRunFailure {
		msg := execx.OperatorFailureOr(err, res, execx.NoTimeout, execx.CommandDidNotStart)
		return fmt.Errorf("%s: %s", command, msg)
	}
	msg := output.FirstNonEmptyLine(res.Stderr)
	if msg == "" {
		msg = output.FirstNonEmptyLine(res.Stdout)
	}
	if msg != "" {
		return fmt.Errorf("%s: %s", command, msg)
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%s exit %d", command, res.ExitCode)
}

func countIptablesRules(out string) uint64 {
	var rules uint64
	for line := range strings.SplitSeq(out, checkLineSeparator) {
		if strings.HasPrefix(strings.TrimSpace(line), "-A ") {
			rules++
		}
	}
	return rules
}
