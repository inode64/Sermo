package checks

import (
	"context"
	"fmt"
	"sermo/internal/cfgval"
	"sermo/internal/conn"
)

const interfaceResultOK = "ok"

// parseInterfaceMatch reads `interface_match` (any|all, default any → false).
// The bool reports whether ALL listed interfaces must succeed.
func parseInterfaceMatch(entry map[string]any) (all bool, warn string) {
	switch m := cfgval.AsString(entry[CheckKeyInterfaceMatch]); m {
	case "", InterfaceMatchAny:
		return false, ""
	case InterfaceMatchAll:
		return true, ""
	default:
		return false, fmt.Sprintf("interface_match %q must be %s", m, InterfaceMatchSummary)
	}
}

// firstInterface is the egress interface of a check that keeps one connection
// target for the whole run and so honors a single `interface`, the first listed.
func firstInterface(entry map[string]any) string {
	if ifaces := cfgval.StringList(entry[CheckKeyInterface]); len(ifaces) > 0 {
		return ifaces[0]
	}
	return ""
}

// tryInterfaces runs op once per interface, aggregating per matchAll: with
// matchAll=false (any) it succeeds on the first interface whose op returns nil;
// with matchAll=true (all) it fails on the first op error. With no interfaces it
// runs op once with "" (default routing). It returns the deciding interface, the
// resulting error (nil on success) and a per-interface outcome map for the
// result data. Each interface gets a share of the time left in ctx: a dead link
// that stays silent would otherwise spend it all, which is the failover case any
// exists for, and each path of all would depend on the speed of the one before.
func tryInterfaces(ctx context.Context, ifaces []string, matchAll bool, op func(ctx context.Context, iface string) error) (chosen string, perIface map[string]any, err error) {
	if len(ifaces) == 0 {
		return "", nil, op(ctx, "")
	}
	perIface = make(map[string]any, len(ifaces))
	var lastErr error
	for i, ifc := range ifaces {
		attemptCtx, cancel := conn.AttemptContext(ctx, len(ifaces)-i)
		e := op(attemptCtx, ifc)
		cancel()
		if e == nil {
			perIface[ifc] = interfaceResultOK
			chosen = ifc
			if !matchAll {
				return ifc, perIface, nil // any: first success wins
			}
		} else {
			perIface[ifc] = e.Error()
			lastErr = e
			if matchAll {
				return ifc, perIface, e // all: first failure loses
			}
		}
	}
	if matchAll {
		return chosen, perIface, nil // all succeeded
	}
	return chosen, perIface, lastErr // any: none succeeded
}

// ifaceSuffix annotates a result message with the chosen interface (when one was
// selected from a configured set).
func ifaceSuffix(iface string) string {
	if iface == "" {
		return ""
	}
	return " via " + iface
}

// ifaceData returns result data carrying the per-interface outcomes, or nil when
// no interface set was configured.
func ifaceData(perIface map[string]any) map[string]any {
	if perIface == nil {
		return nil
	}
	return map[string]any{DataKeyInterfaces: perIface}
}
