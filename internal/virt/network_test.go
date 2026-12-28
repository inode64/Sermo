package virt

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitalocean/go-libvirt"

	"sermo/internal/servicemgr"
)

const (
	testNetworkSocket = "/run/libvirt/virtnetworkd-sock"
	testNetXML        = `<network><name>default</name><bridge name='virbr0' stp='on'/><ip address='192.168.122.1' netmask='255.255.255.0'/></network>`

	domOnNetworkXML = `<domain><devices><interface type='network'><source network='default'/></interface></devices></domain>`
	domOnBridgeXML  = `<domain><devices><interface type='bridge'><source bridge='virbr0'/></interface></devices></domain>`
	domElsewhereXML = `<domain><devices><interface type='bridge'><source bridge='vbr0'/></interface></devices></domain>`
)

type fakeNetworkClient struct {
	active   int32
	netXML   string
	domains  []libvirt.Domain
	states   map[string]libvirt.DomainState
	domXML   map[string]string
	calls    []string
	sockets  []string
	xmlErr   error
	stateErr error
}

func (c *fakeNetworkClient) ConnectToURI(libvirt.ConnectURI) error {
	c.calls = append(c.calls, "connect")
	return nil
}

func (c *fakeNetworkClient) Disconnect() error {
	c.calls = append(c.calls, "disconnect")
	return nil
}

func (c *fakeNetworkClient) NetworkLookupByName(name string) (libvirt.Network, error) {
	c.calls = append(c.calls, "lookup "+name)
	if name == "" {
		return libvirt.Network{}, errors.New("empty name")
	}
	return libvirt.Network{Name: name}, nil
}

func (c *fakeNetworkClient) NetworkIsActive(libvirt.Network) (int32, error) {
	c.calls = append(c.calls, "is-active")
	return c.active, nil
}

func (c *fakeNetworkClient) NetworkCreate(libvirt.Network) error {
	c.calls = append(c.calls, "net-create")
	return nil
}

func (c *fakeNetworkClient) NetworkDestroy(libvirt.Network) error {
	c.calls = append(c.calls, "net-destroy")
	return nil
}

func (c *fakeNetworkClient) NetworkGetXMLDesc(libvirt.Network, uint32) (string, error) {
	c.calls = append(c.calls, "net-xml")
	if c.xmlErr != nil {
		return "", c.xmlErr
	}
	return c.netXML, nil
}

func (c *fakeNetworkClient) ConnectListAllDomains(needResults int32, flags libvirt.ConnectListAllDomainsFlags) ([]libvirt.Domain, uint32, error) {
	c.calls = append(c.calls, "domains")
	if needResults != 1 || flags != libvirt.ConnectListDomainsActive|libvirt.ConnectListDomainsInactive {
		return nil, 0, errors.New("listing must return active and inactive domains")
	}
	return c.domains, uint32(len(c.domains)), nil
}

func (c *fakeNetworkClient) DomainGetState(dom libvirt.Domain, _ uint32) (int32, int32, error) {
	if c.stateErr != nil {
		return 0, 0, c.stateErr
	}
	return int32(c.states[dom.Name]), 0, nil
}

func (c *fakeNetworkClient) DomainGetXMLDesc(dom libvirt.Domain, _ libvirt.DomainXMLFlags) (string, error) {
	return c.domXML[dom.Name], nil
}

func networkManagerWith(client *fakeNetworkClient) NetworkManager {
	m := NewNetworkManager(NetworkSpec{
		URI:         DefaultNetworkURI,
		Network:     "default",
		Socket:      testNetworkSocket,
		GuardSocket: defaultQEMUSocket,
		GuardURI:    DefaultURI,
	})
	m.NewClient = func(_ NetworkSpec, socket string, _ time.Duration) (NetworkClient, error) {
		client.sockets = append(client.sockets, socket)
		return client, nil
	}
	return m
}

func TestNetworkManagerStatus(t *testing.T) {
	for _, tc := range []struct {
		active int32
		want   servicemgr.Status
	}{
		{active: 1, want: servicemgr.StatusActive},
		{active: 0, want: servicemgr.StatusInactive},
	} {
		client := &fakeNetworkClient{active: tc.active, netXML: testNetXML}
		status, err := networkManagerWith(client).Status(context.Background(), "libvirt-net-default")
		if err != nil {
			t.Fatalf("Status() error = %v", err)
		}
		if status.Status != tc.want || status.Backend != servicemgr.BackendLibvirtNetwork || status.Unit != "default" {
			t.Fatalf("Status() = %+v, want status %s on backend %s", status, tc.want, servicemgr.BackendLibvirtNetwork)
		}
	}
}

func TestNetworkManagerStatusLeavesAnIdleDaemonAsleep(t *testing.T) {
	for _, tc := range []struct {
		name      string
		unit      string
		idle      bool
		withIdle  bool
		want      servicemgr.Status
		wantDial  bool
		wantAsked []string
	}{
		{name: "idle daemon", unit: "virtnetworkd", idle: true, withIdle: true, want: servicemgr.StatusInactive, wantAsked: []string{"virtnetworkd"}},
		{name: "running daemon", unit: "virtnetworkd", withIdle: true, want: servicemgr.StatusActive, wantDial: true, wantAsked: []string{"virtnetworkd"}},
		{name: "no unit named", idle: true, withIdle: true, want: servicemgr.StatusActive, wantDial: true},
		{name: "no unit state", unit: "virtnetworkd", idle: true, want: servicemgr.StatusActive, wantDial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeNetworkClient{active: 1, netXML: testNetXML}
			m := networkManagerWith(client)
			m.Spec.SkipWhenIdle = tc.unit
			var asked []string
			if tc.withIdle {
				m.UnitIdle = func(_ context.Context, unit string) bool {
					asked = append(asked, unit)
					return tc.idle
				}
			}
			status, err := m.Status(t.Context(), "libvirt-net-default")
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			if status.Status != tc.want || status.Unit != "default" || status.Backend != servicemgr.BackendLibvirtNetwork {
				t.Fatalf("Status() = %+v, want %s for network default", status, tc.want)
			}
			if dialed := len(client.sockets) > 0; dialed != tc.wantDial {
				t.Fatalf("dialed %v, want dial = %v", client.sockets, tc.wantDial)
			}
			if !slices.Equal(asked, tc.wantAsked) {
				t.Fatalf("asked units %v, want %v", asked, tc.wantAsked)
			}
			if got := m.WaitsForTrigger(t.Context()); got != (tc.want == servicemgr.StatusInactive) {
				t.Fatalf("WaitsForTrigger() = %v, want %v", got, !got)
			}
		})
	}
}

func TestNetworkManagerStartDialsAnIdleDaemon(t *testing.T) {
	for _, tc := range []struct {
		name       string
		active     int32
		wantCreate bool
	}{
		{name: "network still down", wantCreate: true},
		// Waking the daemon started its autostart network before this call.
		{name: "network autostarted by the woken daemon", active: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeNetworkClient{active: tc.active, netXML: testNetXML}
			m := networkManagerWith(client)
			m.Spec.SkipWhenIdle = "virtnetworkd"
			m.UnitIdle = func(context.Context, string) bool { return true }
			if err := m.Start(t.Context(), "libvirt-net-default"); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			if len(client.sockets) == 0 {
				t.Fatal("an explicit start must reach the daemon")
			}
			if created := slicesContains(client.calls, "net-create"); created != tc.wantCreate {
				t.Fatalf("calls = %v, want net-create = %v", client.calls, tc.wantCreate)
			}
		})
	}
}

func TestNetworkManagerStartCreates(t *testing.T) {
	client := &fakeNetworkClient{netXML: testNetXML}
	if err := networkManagerWith(client).Start(context.Background(), "libvirt-net-default"); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if !slicesContains(client.calls, "net-create") {
		t.Fatalf("calls = %v, want net-create", client.calls)
	}
}

// TestNetworkManagerStopRefusesAttachedGuests is the hard invariant: a network
// with live guest interfaces — matched by source network or by the network's
// bridge, and including paused guests — is never destroyed.
func TestNetworkManagerStopRefusesAttachedGuests(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state libvirt.DomainState
		xml   string
	}{
		{name: "running on network", state: libvirt.DomainRunning, xml: domOnNetworkXML},
		{name: "running on bridge", state: libvirt.DomainRunning, xml: domOnBridgeXML},
		{name: "paused on network", state: libvirt.DomainPaused, xml: domOnNetworkXML},
		// on_crash=preserve/coredump keeps qemu and its tap alive.
		{name: "crashed on network", state: libvirt.DomainCrashed, xml: domOnNetworkXML},
		{name: "unknown state on network", state: libvirt.DomainNostate, xml: domOnNetworkXML},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeNetworkClient{
				active:  1,
				netXML:  testNetXML,
				domains: []libvirt.Domain{{Name: "guest1"}},
				states:  map[string]libvirt.DomainState{"guest1": tc.state},
				domXML:  map[string]string{"guest1": tc.xml},
			}
			err := networkManagerWith(client).Stop(context.Background(), "libvirt-net-default")
			if err == nil || !strings.Contains(err.Error(), "guest1") {
				t.Fatalf("Stop() error = %v, want refusal naming guest1", err)
			}
			if slicesContains(client.calls, "net-destroy") {
				t.Fatalf("calls = %v: destroy ran despite attached guest", client.calls)
			}
		})
	}
}

func TestNetworkManagerStopGuardsOverGuardSocket(t *testing.T) {
	client := &fakeNetworkClient{active: 1, netXML: testNetXML}
	if err := networkManagerWith(client).Stop(context.Background(), "libvirt-net-default"); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	found := false
	for _, s := range client.sockets {
		if s == defaultQEMUSocket {
			found = true
		}
	}
	if !found {
		t.Fatalf("sockets dialed = %v, want the guard session on %s", client.sockets, defaultQEMUSocket)
	}
}

func TestNetworkManagerStopDestroysIdleNetwork(t *testing.T) {
	client := &fakeNetworkClient{
		active:  1,
		netXML:  testNetXML,
		domains: []libvirt.Domain{{Name: "guest1"}, {Name: "off"}},
		states: map[string]libvirt.DomainState{
			"guest1": libvirt.DomainRunning,
			"off":    libvirt.DomainShutoff,
		},
		domXML: map[string]string{
			"guest1": domElsewhereXML,
			"off":    domOnNetworkXML, // shut off: holds no tap
		},
	}
	if err := networkManagerWith(client).Stop(context.Background(), "libvirt-net-default"); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if !slicesContains(client.calls, "net-destroy") {
		t.Fatalf("calls = %v, want net-destroy", client.calls)
	}
}

// libvirt refuses to destroy an inactive network. A restart stops first, so that
// refusal, or one because of the guests that lost the network and still name it,
// would keep a network that is down from ever being started.
func TestNetworkManagerStopLeavesAnInactiveNetworkAlone(t *testing.T) {
	client := &fakeNetworkClient{
		netXML:  testNetXML,
		domains: []libvirt.Domain{{Name: "guest1"}},
		states:  map[string]libvirt.DomainState{"guest1": libvirt.DomainRunning},
		domXML:  map[string]string{"guest1": domOnNetworkXML},
	}
	if err := networkManagerWith(client).Stop(t.Context(), "libvirt-net-default"); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if slicesContains(client.calls, "net-destroy") {
		t.Fatalf("calls = %v, want no destroy of an inactive network", client.calls)
	}
}

// Stopping the daemon leaves its networks up, and Status reads them inactive
// until it runs again: a stop that trusted Status would report a network gone
// that still is there.
func TestNetworkManagerStopDialsAnIdleDaemon(t *testing.T) {
	client := &fakeNetworkClient{active: 1, netXML: testNetXML}
	m := networkManagerWith(client)
	m.Spec.SkipWhenIdle = "virtnetworkd"
	m.UnitIdle = func(context.Context, string) bool { return true }
	if err := m.Stop(t.Context(), "libvirt-net-default"); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if !slicesContains(client.calls, "net-destroy") {
		t.Fatalf("calls = %v, want net-destroy", client.calls)
	}
}

// TestNetworkManagerStopFailsClosedOnUnverifiableGuests: when the network XML
// cannot be read the bridge attachment cannot be proven absent, so the destroy
// must not run.
func TestNetworkManagerStopFailsClosedOnUnverifiableGuests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		netXML string
		xmlErr error
	}{
		{name: "read error", netXML: testNetXML, xmlErr: errors.New("xml unavailable")},
		{name: "invalid xml", netXML: "<network><bridge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeNetworkClient{
				active:  1,
				netXML:  tc.netXML,
				xmlErr:  tc.xmlErr,
				domains: []libvirt.Domain{{Name: "guest1"}},
				states:  map[string]libvirt.DomainState{"guest1": libvirt.DomainRunning},
				domXML:  map[string]string{"guest1": domElsewhereXML},
			}
			err := networkManagerWith(client).Stop(context.Background(), "libvirt-net-default")
			if err == nil {
				t.Fatal("Stop() = nil, want fail-closed error")
			}
			if slicesContains(client.calls, "net-destroy") {
				t.Fatalf("calls = %v: destroy ran without verification", client.calls)
			}
		})
	}
}

func TestNetworkManagerUnparseableDomainCountsAsAttached(t *testing.T) {
	client := &fakeNetworkClient{
		active:  1,
		netXML:  testNetXML,
		domains: []libvirt.Domain{{Name: "guest1"}},
		states:  map[string]libvirt.DomainState{"guest1": libvirt.DomainRunning},
		domXML:  map[string]string{"guest1": "<domain><devices><interface"},
	}
	err := networkManagerWith(client).Stop(context.Background(), "libvirt-net-default")
	if err == nil || !strings.Contains(err.Error(), "guest1") {
		t.Fatalf("Stop() error = %v, want refusal naming the unparseable guest", err)
	}
}

func TestNetworkManagerReloadAndResumeUnsupported(t *testing.T) {
	m := networkManagerWith(&fakeNetworkClient{netXML: testNetXML})
	if err := m.Reload(context.Background(), "x"); err == nil {
		t.Fatal("Reload() = nil, want unsupported error")
	}
	// Resume is not implemented at all: the engine reports an absent optional
	// verb as unsupported, so a stub returning an error would only duplicate it.
	if _, ok := any(m).(interface {
		Resume(context.Context, string) error
	}); ok {
		t.Fatal("NetworkManager must not implement Resume; a virtual network has no paused state")
	}
	if ok, err := m.SupportsReload(context.Background(), "x"); err != nil || ok {
		t.Fatalf("SupportsReload() = %v, %v; want false, nil", ok, err)
	}
}

func TestNetworkSpecFromTree(t *testing.T) {
	tree := map[string]any{"control": map[string]any{
		"type": NetworkControlType, "network": "default",
	}}
	spec, controlled, err := NetworkSpecFromTree(tree)
	if err != nil || !controlled {
		t.Fatalf("NetworkSpecFromTree() = %v, %v", controlled, err)
	}
	if spec.Network != "default" || spec.URI != DefaultNetworkURI || spec.Socket != DefaultSocket || spec.Port != DefaultPort {
		t.Fatalf("spec = %+v, want defaults applied", spec)
	}
	if spec.GuardURI != DefaultURI || spec.GuardSocket != DefaultSocket {
		t.Fatalf("spec = %+v, want guard defaults following the network socket", spec)
	}
	if _, _, err := NetworkSpecFromTree(map[string]any{"control": map[string]any{"type": NetworkControlType}}); err == nil {
		t.Fatal("NetworkSpecFromTree() without network = nil error, want required-network error")
	}
	tree["control"].(map[string]any)[ControlKeySkipWhenIdle] = "virtnetworkd"
	if spec, _, err := NetworkSpecFromTree(tree); err != nil || spec.SkipWhenIdle != "virtnetworkd" {
		t.Fatalf("NetworkSpecFromTree() skip_when_idle = %q, %v; want virtnetworkd", spec.SkipWhenIdle, err)
	}
}

func TestNetworkSpecFromTreeRejectsInvalidEndpoint(t *testing.T) {
	t.Parallel()
	for _, fields := range []map[string]any{
		{ControlKeyNetwork: "default", ControlKeySocket: "relative.sock"},
		{ControlKeyNetwork: "default", ControlKeyGuardSocket: "relative.sock"},
		{ControlKeyNetwork: "default", ControlKeyHost: "   "},
		{ControlKeyNetwork: "default", ControlKeySocket: DefaultSocket, ControlKeyHost: "127.0.0.1"},
		{ControlKeyNetwork: "default", ControlKeyPort: 70000},
		{ControlKeyNetwork: "default", ControlKeySkipWhenIdle: ""},
		{ControlKeyNetwork: "default", ControlKeySkipWhenIdle: "virtnetworkd.socket"},
		{ControlKeyNetwork: "default", ControlKeySkipWhenIdle: "virtnetworkd", ControlKeyHost: "10.0.0.1"},
	} {
		fields[ControlKeyType] = NetworkControlType
		if _, controlled, err := NetworkSpecFromTree(map[string]any{sectionControl: fields}); !controlled || err == nil {
			t.Errorf("NetworkSpecFromTree(%v) = controlled %v, error %v", fields, controlled, err)
		}
	}
}

func slicesContains(calls []string, want string) bool {
	return slices.Contains(calls, want)
}
