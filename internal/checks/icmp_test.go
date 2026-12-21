package checks

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestSameIPv4(t *testing.T) {
	want := net.ParseIP("192.0.2.10")
	cases := []struct {
		name string
		peer net.Addr
		ok   bool
	}{
		{"matching target", &net.IPAddr{IP: net.ParseIP("192.0.2.10")}, true},
		{"different host", &net.IPAddr{IP: net.ParseIP("192.0.2.11")}, false},
		{"nil peer", nil, false},
		{"wrong addr type", &net.UDPAddr{IP: net.ParseIP("192.0.2.10")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameIPv4(tc.peer, want); got != tc.ok {
				t.Fatalf("sameIPv4 = %v, want %v", got, tc.ok)
			}
		})
	}
}

func pinger(samples ...PingSample) PingSamplerFunc {
	i := 0
	return func(context.Context, string, string, int, time.Duration) (PingSample, error) {
		s := samples[i]
		if i < len(samples)-1 {
			i++
		}
		return s, nil
	}
}

func TestICMPStateExpect(t *testing.T) {
	mk := func(reachable bool) Check {
		return &icmpCheck{name: "p", host: "h", metric: "state", expect: "up",
			sampler: pinger(PingSample{Reachable: reachable})}
	}
	assertStateExpect(t, mk(true), mk(false), "value", "up", "host", "h")
}

func TestICMPGatewayFollowsRoute(t *testing.T) {
	var gateway, target string
	deps := Deps{
		RouteSampler: func(family string) ([]DefaultRoute, error) {
			if family != FamilyIPv4 {
				t.Fatalf("family = %q", family)
			}
			return []DefaultRoute{{Iface: "wan1", Gateway: "198.51.100.1"}, {Iface: "wan0", Gateway: gateway}}, nil
		},
		PingSampler: func(_ context.Context, host, iface string, _ int, _ time.Duration) (PingSample, error) {
			if iface != "wan0" {
				t.Fatalf("interface = %q", iface)
			}
			target = host
			return PingSample{Reachable: true}, nil
		},
	}
	check, warn := buildICMPCheck(base{}, map[string]any{
		"host": "@gateway", "interface": "wan0", "metric": "state", "expect": "up",
	}, deps)
	if warn != "" {
		t.Fatal(warn)
	}
	for _, gateway = range []string{"192.0.2.1", "192.0.2.2"} {
		if res := check.Run(t.Context()); !res.OK || target != gateway {
			t.Fatalf("target = %q, want %q, result = %+v", target, gateway, res)
		}
	}
}

func TestICMPGatewaySharesSnapshotAcrossInterfaces(t *testing.T) {
	lookups := 0
	c := &icmpCheck{
		host: "@gateway", ifaces: []string{"wan0", "wan1"}, ifaceAll: true,
		metric: IcmpMetricLatency, hasThreshold: true, op: ">", value: 100,
		routes: func(string) ([]DefaultRoute, error) {
			lookups++
			return []DefaultRoute{{Iface: "wan0", Gateway: "192.0.2.1"}, {Iface: "wan1", Gateway: "198.51.100.1"}}, nil
		},
		sampler: func(_ context.Context, host, iface string, _ int, _ time.Duration) (PingSample, error) {
			if iface == "wan0" && host == "192.0.2.1" {
				return PingSample{Reachable: true, RTTKnown: true, RTTms: 20}, nil
			}
			if iface == "wan1" && host == "198.51.100.1" {
				return PingSample{Reachable: true, RTTKnown: true, RTTms: 150}, nil
			}
			t.Fatalf("unexpected target %s via %s", host, iface)
			return PingSample{}, nil
		},
	}
	if res := c.Run(t.Context()); !res.OK || lookups != 1 || res.Data[DataKeyLatencyMS] != 150.0 {
		t.Fatalf("lookups = %d, latency result = %+v", lookups, res)
	}
}

func TestICMPGatewayUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		routes []DefaultRoute
		err    error
	}{
		{"failed lookup", nil, errors.New("netlink failed")},
		{"wrong interface", []DefaultRoute{{Iface: "wan1", Gateway: "192.0.2.1"}}, nil},
		{"no gateway", []DefaultRoute{{Iface: "wan0"}}, nil},
		{"ambiguous", []DefaultRoute{{Iface: "wan0", Gateway: "192.0.2.1"}, {Iface: "wan0", Gateway: "192.0.2.2"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &icmpCheck{
				host: "@gateway", ifaces: []string{"wan0"}, metric: NetMetricState, expect: NetStateDown,
				routes: func(string) ([]DefaultRoute, error) { return tc.routes, tc.err },
				sampler: func(context.Context, string, string, int, time.Duration) (PingSample, error) {
					t.Fatal("sent a ping without a unique gateway")
					return PingSample{}, nil
				},
			}
			if res := c.Run(t.Context()); !res.Unavailable || res.OK {
				t.Fatalf("gateway lookup = %+v", res)
			}
		})
	}
}

func TestICMPStateOnChange(t *testing.T) {
	c := &icmpCheck{name: "p", host: "h", metric: "state",
		sampler: pinger(PingSample{Reachable: true}, PingSample{Reachable: false})}
	if c.Run(context.Background()).OK {
		t.Fatal("first cycle primes")
	}
	res := c.Run(context.Background())
	if !res.OK || res.Data["old"] != "up" || res.Data["new"] != "down" {
		t.Fatalf("state change should fire with old/new: %+v", res)
	}
}

func TestICMPLatencyThreshold(t *testing.T) {
	c := &icmpCheck{name: "p", host: "h", metric: "latency", hasThreshold: true, op: ">", value: 100,
		sampler: pinger(PingSample{Reachable: true, RTTms: 150, RTTKnown: true})}
	if !c.Run(context.Background()).OK {
		t.Fatal("rtt 150 > 100 should fire")
	}
	c2 := &icmpCheck{name: "p", host: "h", metric: "latency", hasThreshold: true, op: ">", value: 100,
		sampler: pinger(PingSample{Reachable: true, RTTms: 50, RTTKnown: true})}
	if c2.Run(context.Background()).OK {
		t.Fatal("rtt 50 should not fire")
	}
}

func TestICMPLatencyThresholdUnreachable(t *testing.T) {
	c := &icmpCheck{name: "p", host: "h", metric: "latency", hasThreshold: true, op: ">", value: 0,
		sampler: pinger(PingSample{Reachable: false, RTTKnown: false})}
	if c.Run(context.Background()).OK {
		t.Fatal("unreachable must not fire latency")
	}
}

func TestICMPLatencyChange(t *testing.T) {
	c := &icmpCheck{name: "p", host: "h", metric: "latency", delta: 50,
		sampler: pinger(
			PingSample{Reachable: true, RTTms: 20, RTTKnown: true},
			PingSample{Reachable: true, RTTms: 100, RTTKnown: true}, // |100-20|=80 > 50
		)}
	baseline := c.Run(context.Background())
	if baseline.OK {
		t.Fatal("first reachable cycle primes")
	}
	jump := c.Run(context.Background())
	if !jump.OK {
		t.Fatal("latency jump should fire")
	}
	// The latency graph is offered for every metric: latency watch, so the
	// change form must write its series too, baseline cycle included.
	if got := baseline.Data[DataKeyLatencyMS]; got != 20.0 {
		t.Errorf("baseline Data[%s] = %v, want 20", DataKeyLatencyMS, got)
	}
	if got := jump.Data[DataKeyLatencyMS]; got != 100.0 {
		t.Errorf("change Data[%s] = %v, want 100", DataKeyLatencyMS, got)
	}
}

func TestICMPLatencyChangeUnreachableNoCorrupt(t *testing.T) {
	c := &icmpCheck{name: "p", host: "h", metric: "latency", delta: 50,
		sampler: pinger(
			PingSample{Reachable: true, RTTms: 20, RTTKnown: true}, // prime baseline 20
			PingSample{Reachable: false, RTTKnown: false},          // no fire, no baseline update
			PingSample{Reachable: true, RTTms: 25, RTTKnown: true}, // |25-20|=5 < 50 -> no fire
		)}
	c.Run(context.Background()) // prime
	if c.Run(context.Background()).OK {
		t.Fatal("unreachable cycle must not fire")
	}
	if c.Run(context.Background()).OK {
		t.Fatal("baseline must be preserved (25 vs primed 20, not vs unreachable)")
	}
}

func TestICMPSamplerError(t *testing.T) {
	c := &icmpCheck{name: "p", host: "h", metric: "state", expect: "up",
		sampler: func(context.Context, string, string, int, time.Duration) (PingSample, error) {
			return PingSample{}, errors.New("boom")
		}}
	if c.Run(context.Background()).OK {
		t.Fatal("sampler error must not fire")
	}
}

func TestICMPLatencyChangeBoundaries(t *testing.T) {
	// A 40ms decrease is |Δ|=40 < 50: measured as a difference (not a sum) and
	// strictly below the delta, so it must not fire.
	dec := &icmpCheck{name: "p", host: "h", metric: "latency", delta: 50,
		sampler: pinger(
			PingSample{Reachable: true, RTTms: 100, RTTKnown: true},
			PingSample{Reachable: true, RTTms: 60, RTTKnown: true},
		)}
	dec.Run(context.Background()) // prime 100
	if dec.Run(context.Background()).OK {
		t.Fatal("a 40ms decrease must not fire a 50ms-delta change")
	}
	// A jump of exactly the delta does not fire (strict >).
	eq := &icmpCheck{name: "p", host: "h", metric: "latency", delta: 50,
		sampler: pinger(
			PingSample{Reachable: true, RTTms: 100, RTTKnown: true},
			PingSample{Reachable: true, RTTms: 150, RTTKnown: true},
		)}
	eq.Run(context.Background()) // prime 100
	if eq.Run(context.Background()).OK {
		t.Fatal("a change of exactly the delta must not fire")
	}
}
