package config

import (
	"fmt"
	"slices"
	"testing"

	"sermo/internal/cfgval"
	"sermo/internal/rules"
)

// TestCatalogNFSRenewsMountdUnderOpenRC pins the only renewal OpenRC's mountd
// has: the nfs service runs it with no unit of its own, and a mountd left on the
// binary an nfs-utils upgrade replaced kept running for weeks because nothing
// restarted the service. Under systemd mountd is a unit of its own that the
// rpc-mountd profile renews, so the nfs profile must not restart for it there.
func TestCatalogNFSRenewsMountdUnderOpenRC(t *testing.T) {
	t.Parallel()
	const name = "restart-if-mountd-stopped-or-replaced"

	openrc := resolveCatalogService(t, "nfs", backendOpenRC)
	check := nested(t, openrc.Tree, sectionChecks, name)
	if got := cfgval.String(check["type"]); got != "process" {
		t.Fatalf("check type = %q, want process (check=%v)", got, check)
	}
	rule := nested(t, openrc.Tree, rules.SectionRules, name)
	if got := cfgval.String(nested(t, rule, rules.RuleFieldThen)[rules.RuleFieldAction]); got != "restart" {
		t.Fatalf("rule action = %q, want restart (rule=%v)", got, rule)
	}
	if got := cfgval.String(nested(t, rule, "if", "failed")["check"]); got != name {
		t.Fatalf("rule condition check = %q, want %q (rule=%v)", got, name, rule)
	}
	if got := fmt.Sprint(nested(t, rule, "for")["cycles"]); got != "2" {
		t.Fatalf("rule for.cycles = %q, want 2 (rule=%v)", got, rule)
	}

	systemd := resolveCatalogService(t, "nfs", "systemd")
	if checks, _ := systemd.Tree[sectionChecks].(map[string]any); checks[name] != nil {
		t.Fatalf("systemd must not carry the OpenRC mountd check: %v", checks[name])
	}
	if rulesMap, _ := systemd.Tree[rules.SectionRules].(map[string]any); rulesMap[name] != nil {
		t.Fatalf("systemd must not restart nfs for mountd: %v", rulesMap[name])
	}
}

// TestCatalogNFSRepairsLostRPCRegistrations pins the repair of a restarted
// rpcbind: it forgot nfsd and mountd while both kept running, and every new
// NFSv3 mount failed for two days. The nfs profile restarts when nfsd serves v3
// but a live portmapper has no v3 registration for it, and mountd (inside nfs
// under OpenRC, its own unit under systemd) restarts when it alone is
// unregistered. Every watch is gated so an NFSv4-only server, which never
// registers v3 or mountd, is never restarted for it. A lockd that the restart
// cannot register again, because a client mount keeps it running, alerts.
func TestCatalogNFSRepairsLostRPCRegistrations(t *testing.T) {
	t.Parallel()
	const (
		mountd = "restart-if-mountd-unregistered"
		nfsd   = "restart-if-nfsd-unregistered"
	)
	expectCheck := func(t *testing.T, label string, check map[string]any, want map[string]string) {
		t.Helper()
		for key, value := range want {
			if got := fmt.Sprint(check[key]); got != value {
				t.Fatalf("%s: check %s = %q, want %q (check=%v)", label, key, got, value, check)
			}
		}
	}
	expectRestart := func(t *testing.T, label string, tree map[string]any, name string) {
		t.Helper()
		rule := nested(t, tree, rules.SectionRules, name)
		if got := cfgval.String(nested(t, rule, rules.RuleFieldThen)[rules.RuleFieldAction]); got != "restart" {
			t.Fatalf("%s: %s action = %q, want restart (rule=%v)", label, name, got, rule)
		}
		if got := cfgval.String(nested(t, rule, "if", "failed")["check"]); got != name {
			t.Fatalf("%s: %s condition check = %q, want %q (rule=%v)", label, name, got, name, rule)
		}
		if got := fmt.Sprint(nested(t, rule, "for")["cycles"]); got != "3" {
			t.Fatalf("%s: %s for.cycles = %q, want 3 (rule=%v)", label, name, got, rule)
		}
	}

	for _, backend := range []string{backendOpenRC, "systemd"} {
		tree := resolveCatalogService(t, "nfs", backend).Tree
		expectCheck(t, backend+" portmapper", nested(t, tree, sectionChecks, "portmapper"),
			map[string]string{"type": "rpcbind", "program": "100000", "version": "2", "reports": "state"})
		served := nested(t, tree, sectionChecks, "nfsd-serves-v3")
		expectCheck(t, backend+" nfsd-serves-v3", served,
			map[string]string{"type": "command", "expect_stdout": "+3", "reports": "state"})
		if got := cfgval.StringList(served["command"]); !slices.Equal(got, []string{"/bin/cat", "/proc/fs/nfsd/versions"}) {
			t.Fatalf("%s: nfsd-serves-v3 command = %v, want the kernel's version list", backend, got)
		}
		check := nested(t, tree, sectionChecks, nfsd)
		expectCheck(t, backend+" "+nfsd, check,
			map[string]string{"type": "rpcbind", "program": "100003", "version": "3", "transport": "tcp"})
		if got := cfgval.StringList(check["requires"]); !slices.Equal(got, []string{"nfs", "nfsd-serves-v3", "portmapper"}) {
			t.Fatalf("%s: %s requires = %v, want nfs, nfsd-serves-v3 and portmapper", backend, nfsd, got)
		}
		expectRestart(t, backend, tree, nfsd)
	}

	for _, backend := range []string{backendOpenRC, "systemd"} {
		tree := resolveCatalogService(t, "nfs", backend).Tree
		const lockd = "alert-if-lockd-unregistered"
		check := nested(t, tree, sectionChecks, lockd)
		expectCheck(t, backend+" "+lockd, check,
			map[string]string{"type": "rpcbind", "program": "100021", "version": "4", "transport": "tcp"})
		if got := cfgval.StringList(check["requires"]); !slices.Equal(got, []string{nfsd}) {
			t.Fatalf("%s: %s requires = %v, want [%s]", backend, lockd, got, nfsd)
		}
		rule := nested(t, tree, rules.SectionRules, lockd)
		if got := cfgval.String(rule[rules.RuleFieldType]); got != string(rules.RuleAlert) {
			t.Fatalf("%s: %s must alert, not restart an NFS server it cannot repair (rule=%v)", backend, lockd, rule)
		}
	}

	openrc := resolveCatalogService(t, "nfs", backendOpenRC).Tree
	check := nested(t, openrc, sectionChecks, mountd)
	expectCheck(t, "openrc "+mountd, check,
		map[string]string{"type": "rpcbind", "program": "100005", "version": "3", "transport": "tcp"})
	if got := cfgval.StringList(check["requires"]); !slices.Equal(got, []string{nfsd}) {
		t.Fatalf("openrc: %s requires = %v, want [%s]", mountd, got, nfsd)
	}
	expectRestart(t, "openrc", openrc, mountd)
	systemd := resolveCatalogService(t, "nfs", "systemd").Tree
	if checks, _ := systemd[sectionChecks].(map[string]any); checks[mountd] != nil {
		t.Fatalf("systemd nfs must leave mountd's registration to the rpc-mountd profile: %v", checks[mountd])
	}

	unit := resolveCatalogService(t, "rpc-mountd", "systemd").Tree
	expectCheck(t, "rpc-mountd nfs-v3-registered", nested(t, unit, sectionChecks, "nfs-v3-registered"),
		map[string]string{"type": "rpcbind", "program": "100003", "version": "3", "reports": "state"})
	check = nested(t, unit, sectionChecks, mountd)
	expectCheck(t, "rpc-mountd "+mountd, check,
		map[string]string{"type": "rpcbind", "program": "100005", "version": "3", "transport": "tcp"})
	if got := cfgval.StringList(check["requires"]); !slices.Equal(got, []string{"nfs-v3-registered"}) {
		t.Fatalf("rpc-mountd: %s requires = %v, want [nfs-v3-registered]", mountd, got)
	}
	expectRestart(t, "rpc-mountd", unit, mountd)
}
