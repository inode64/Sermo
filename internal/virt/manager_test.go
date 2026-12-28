package virt

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalocean/go-libvirt"

	"sermo/internal/servicemgr"
)

type fakeClient struct {
	state      libvirt.DomainState
	states     map[string]libvirt.DomainState
	domains    []libvirt.Domain
	dom        libvirt.Domain
	calls      []string
	uri        libvirt.ConnectURI
	disc       chan struct{} // closed by Disconnect when non-nil
	resumeErr  error
	destroyErr error
}

func (c *fakeClient) ConnectToURI(uri libvirt.ConnectURI) error {
	c.calls = append(c.calls, "connect")
	c.uri = uri
	return nil
}

func (c *fakeClient) Disconnect() error {
	c.calls = append(c.calls, "disconnect")
	if c.disc != nil {
		close(c.disc)
	}
	return nil
}

func (c *fakeClient) DomainLookupByName(name string) (libvirt.Domain, error) {
	c.calls = append(c.calls, "lookup-name "+name)
	if name == "" {
		return libvirt.Domain{}, errors.New("empty name")
	}
	return libvirt.Domain{Name: name}, nil
}

func (c *fakeClient) ConnectListAllDomains(needResults int32, flags libvirt.ConnectListAllDomainsFlags) ([]libvirt.Domain, uint32, error) {
	c.calls = append(c.calls, "domains")
	if needResults != 1 || flags != libvirt.ConnectListDomainsActive|libvirt.ConnectListDomainsInactive {
		return nil, 0, errors.New("listing must return active and inactive domains")
	}
	return c.domains, uint32(len(c.domains)), nil
}

func (c *fakeClient) DomainLookupByUUID(uuid libvirt.UUID) (libvirt.Domain, error) {
	c.calls = append(c.calls, "lookup-uuid")
	c.dom.UUID = uuid
	return c.dom, nil
}

func (c *fakeClient) DomainGetState(dom libvirt.Domain, _ uint32) (int32, int32, error) {
	c.calls = append(c.calls, "state")
	if c.states != nil {
		return int32(c.states[dom.Name]), 0, nil
	}
	return int32(c.state), 0, nil
}

func (c *fakeClient) DomainCreate(libvirt.Domain) error {
	c.calls = append(c.calls, "create")
	return nil
}

func (c *fakeClient) DomainShutdown(libvirt.Domain) error {
	c.calls = append(c.calls, "shutdown")
	return nil
}

func (c *fakeClient) DomainResume(libvirt.Domain) error {
	c.calls = append(c.calls, "resume")
	return c.resumeErr
}

func (c *fakeClient) DomainPmWakeup(libvirt.Domain, uint32) error {
	c.calls = append(c.calls, "wakeup")
	return nil
}

func (c *fakeClient) DomainDestroyFlags(_ libvirt.Domain, flags libvirt.DomainDestroyFlagsValues) error {
	if flags != libvirt.DomainDestroyGraceful {
		return errors.New("destroy must not escalate to SIGKILL")
	}
	c.calls = append(c.calls, "destroy-graceful")
	return c.destroyErr
}

func (c *fakeClient) DomainSuspend(libvirt.Domain) error {
	c.calls = append(c.calls, "suspend")
	return nil
}

func managerFor(client *fakeClient, spec Spec) Manager {
	return Manager{
		Spec: spec,
		NewClient: func(Spec, time.Duration) (Client, error) {
			return client, nil
		},
	}
}

func TestStatusFromDomainState(t *testing.T) {
	tests := []struct {
		name  string
		state libvirt.DomainState
		want  servicemgr.Status
	}{
		{name: "running", state: libvirt.DomainRunning, want: servicemgr.StatusActive},
		{name: "blocked", state: libvirt.DomainBlocked, want: servicemgr.StatusActive},
		{name: "paused", state: libvirt.DomainPaused, want: servicemgr.StatusPaused},
		{name: "suspended", state: libvirt.DomainPmsuspended, want: servicemgr.StatusPaused},
		{name: "shutoff", state: libvirt.DomainShutoff, want: servicemgr.StatusInactive},
		// Shutting down: qemu is still alive, so a stop is not complete yet.
		{name: "shutdown in progress", state: libvirt.DomainShutdown, want: servicemgr.StatusUnknown},
		{name: "crashed", state: libvirt.DomainCrashed, want: servicemgr.StatusFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeClient{state: tt.state}
			mgr := managerFor(client, Spec{URI: "qemu:///system", Domain: "vm01"})
			got, err := mgr.Status(context.Background(), "svc")
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			if got.Status != tt.want {
				t.Fatalf("status = %q, want %q", got.Status, tt.want)
			}
			if got.Service != "svc" || got.Unit != "vm01" || got.Backend != servicemgr.BackendLibvirt {
				t.Fatalf("service status = %+v", got)
			}
		})
	}
}

func TestManagerActions(t *testing.T) {
	tests := []struct {
		name  string
		state libvirt.DomainState // zero means running
		run   func(Manager) error
		want  []string
	}{
		{name: "start", state: libvirt.DomainShutoff, run: func(m Manager) error { return m.Start(context.Background(), "svc") }, want: []string{"connect", "lookup-name vm01", "state", "create", "disconnect"}},
		// libvirt refuses to create a running domain.
		{name: "start already running", run: func(m Manager) error { return m.Start(context.Background(), "svc") }, want: []string{"connect", "lookup-name vm01", "state", "disconnect"}},
		{name: "start paused is left to libvirt's refusal", state: libvirt.DomainPaused, run: func(m Manager) error { return m.Start(context.Background(), "svc") }, want: []string{"connect", "lookup-name vm01", "state", "create", "disconnect"}},
		{name: "stop", run: func(m Manager) error { return m.Stop(context.Background(), "svc") }, want: []string{"connect", "lookup-name vm01", "state", "shutdown", "disconnect"}},
		{name: "resume", state: libvirt.DomainPaused, run: func(m Manager) error { return m.Resume(context.Background(), "svc") }, want: []string{"connect", "lookup-name vm01", "state", "resume", "disconnect"}},
		{name: "resume suspended to RAM", state: libvirt.DomainPmsuspended, run: func(m Manager) error { return m.Resume(context.Background(), "svc") }, want: []string{"connect", "lookup-name vm01", "state", "wakeup", "disconnect"}},
		{name: "pause", run: func(m Manager) error { return m.Pause(context.Background(), "svc") }, want: []string{"connect", "lookup-name vm01", "suspend", "disconnect"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeClient{state: cmp.Or(tt.state, libvirt.DomainRunning)}
			mgr := managerFor(client, Spec{URI: "qemu:///system", Domain: "vm01"})
			if err := tt.run(mgr); err != nil {
				t.Fatalf("action error = %v", err)
			}
			if !reflect.DeepEqual(client.calls, tt.want) {
				t.Fatalf("calls = %v, want %v", client.calls, tt.want)
			}
		})
	}
}

// A guest whose vCPUs are stopped cannot act on an ACPI request: libvirt
// rejects DomainShutdown with "domain is not running".
func TestStopDomainThatIsNotRunning(t *testing.T) {
	// The QEMU text arrives untranslated inside libvirt's localized message.
	resetRequired := libvirt.Error{
		Code:    uint32(libvirt.ErrInternalError),
		Message: "error interno: no es posible ejecutar el comando QEMU 'cont': Resetting the Virtual Machine is required",
	}
	stateLock := libvirt.Error{
		Code:    uint32(libvirt.ErrOperationTimeout),
		Message: "Timed out during operation: cannot acquire state change lock (held by monitor=remoteDispatchDomainMigratePerform3Params)",
	}
	migrating := libvirt.Error{
		Code:    uint32(libvirt.ErrInternalError),
		Message: "internal error: unable to execute QEMU command 'cont': Migration is not finalized yet",
	}
	destroyFailed := libvirt.Error{
		Code:    uint32(libvirt.ErrSystemError),
		Message: "Failed to terminate process 4242 with SIGTERM: Device or resource busy",
	}
	tests := []struct {
		name       string
		state      libvirt.DomainState
		resumeErr  error
		destroyErr error
		wantErr    error
		want       []string
	}{
		{
			// systemd and Docker accept a stop of a stopped target; so must a
			// restart of a domain that is already shut off.
			name:  "shut off domain needs no shutdown",
			state: libvirt.DomainShutoff,
			want:  []string{"connect", "lookup-name vm01", "state", "disconnect"},
		},
		{
			name:  "paused guest resumes and shuts down gracefully",
			state: libvirt.DomainPaused,
			want:  []string{"connect", "lookup-name vm01", "state", "resume", "shutdown", "disconnect"},
		},
		{
			name:      "paused guest that requires a reset is powered off",
			state:     libvirt.DomainPaused,
			resumeErr: resetRequired,
			want:      []string{"connect", "lookup-name vm01", "state", "resume", "destroy-graceful", "disconnect"},
		},
		{
			name:      "crashed guest that requires a reset is powered off",
			state:     libvirt.DomainCrashed,
			resumeErr: resetRequired,
			want:      []string{"connect", "lookup-name vm01", "state", "resume", "destroy-graceful", "disconnect"},
		},
		{
			name:      "pause held by a libvirt job is never destroyed",
			state:     libvirt.DomainPaused,
			resumeErr: stateLock,
			wantErr:   stateLock,
			want:      []string{"connect", "lookup-name vm01", "state", "resume", "disconnect"},
		},
		{
			name:      "other QEMU refusal is never destroyed",
			state:     libvirt.DomainPaused,
			resumeErr: migrating,
			wantErr:   migrating,
			want:      []string{"connect", "lookup-name vm01", "state", "resume", "disconnect"},
		},
		{
			name:       "failed power off is reported",
			state:      libvirt.DomainPaused,
			resumeErr:  resetRequired,
			destroyErr: destroyFailed,
			wantErr:    destroyFailed,
			want:       []string{"connect", "lookup-name vm01", "state", "resume", "destroy-graceful", "disconnect"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeClient{state: tt.state, resumeErr: tt.resumeErr, destroyErr: tt.destroyErr}
			err := managerFor(client, Spec{URI: DefaultURI, Domain: "vm01"}).Stop(context.Background(), "svc")
			if tt.wantErr == nil && err != nil {
				t.Fatalf("Stop() error = %v", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("Stop() error = %v, want %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(client.calls, tt.want) {
				t.Fatalf("calls = %v, want %v", client.calls, tt.want)
			}
		})
	}
}

func TestListDomains(t *testing.T) {
	client := &fakeClient{
		domains: []libvirt.Domain{{Name: "web01"}, {Name: "db01"}},
		states: map[string]libvirt.DomainState{
			"web01": libvirt.DomainRunning,
			"db01":  libvirt.DomainShutoff,
		},
	}
	const uri = "lxc:///system"
	got, err := listDomains(context.Background(), managerFor(client, Spec{URI: uri, Socket: DefaultSocket}))
	if err != nil {
		t.Fatalf("listDomains() error = %v", err)
	}
	if client.uri != uri {
		t.Fatalf("connected to %q, want the configured %q", client.uri, uri)
	}
	want := []DomainSummary{{Name: "web01", Status: servicemgr.StatusActive}, {Name: "db01", Status: servicemgr.StatusInactive}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("listDomains() = %+v, want %+v", got, want)
	}
}

func TestManagerUsesUUIDLookup(t *testing.T) {
	uuid := "2b3f3d26-bb45-4b25-b65a-1e3ef86fc1a4"
	client := &fakeClient{}
	mgr := managerFor(client, Spec{URI: "qemu:///system", Domain: "vm01", UUID: uuid})
	if _, err := mgr.Status(context.Background(), "svc"); err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	want := []string{"connect", "lookup-uuid", "state", "disconnect"}
	if !reflect.DeepEqual(client.calls, want) {
		t.Fatalf("calls = %v, want %v", client.calls, want)
	}
	if parsed, err := parseUUID(uuid); err != nil || client.dom.UUID != parsed {
		t.Fatalf("uuid lookup = %v, %v", client.dom.UUID, err)
	}
}

func TestSpecFromTree(t *testing.T) {
	spec, ok, err := SpecFromTree(map[string]any{
		sectionControl: map[string]any{
			ControlKeyType:   ControlType,
			ControlKeyDomain: "vm01",
		},
	})
	if err != nil || !ok {
		t.Fatalf("SpecFromTree() ok=%v err=%v", ok, err)
	}
	if spec.URI != DefaultURI || spec.Socket != DefaultSocket || spec.Domain != "vm01" {
		t.Fatalf("spec = %+v", spec)
	}
}

func TestSpecFromTreeRequiresDomain(t *testing.T) {
	_, ok, err := SpecFromTree(map[string]any{sectionControl: map[string]any{ControlKeyType: ControlType}})
	if !ok || err == nil {
		t.Fatalf("SpecFromTree() ok=%v err=%v, want domain error", ok, err)
	}
}

func TestSpecFromTreeRejectsInvalidEndpoint(t *testing.T) {
	t.Parallel()
	for _, fields := range []map[string]any{
		{ControlKeyDomain: "vm01", ControlKeySocket: "relative.sock"},
		{ControlKeyDomain: "vm01", ControlKeyHost: "   "},
		{ControlKeyDomain: "vm01", ControlKeySocket: DefaultSocket, ControlKeyHost: "127.0.0.1"},
		{ControlKeyDomain: "vm01", ControlKeyPort: 70000},
	} {
		fields[ControlKeyType] = ControlType
		if _, controlled, err := SpecFromTree(map[string]any{sectionControl: fields}); !controlled || err == nil {
			t.Errorf("SpecFromTree(%v) = controlled %v, error %v", fields, controlled, err)
		}
	}
}

func TestFirstExistingLocalSocket(t *testing.T) {
	probeErr := errors.New("probe failed")
	tests := []struct {
		name    string
		exists  map[string]bool
		errPath string
		want    string
		wantOK  bool
		wantErr bool
	}{
		{
			name:   "traditional socket wins",
			exists: map[string]bool{DefaultSocket: true, defaultQEMUSocket: true},
			want:   DefaultSocket,
			wantOK: true,
		},
		{
			name:   "modular qemu socket fallback",
			exists: map[string]bool{defaultQEMUSocket: true},
			want:   defaultQEMUSocket,
			wantOK: true,
		},
		{
			name:   "no socket",
			exists: map[string]bool{},
		},
		{
			name:    "probe error",
			errPath: DefaultSocket,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := FirstExistingLocalSocket(func(path string) (bool, error) {
				if path == tt.errPath {
					return false, probeErr
				}
				return tt.exists[path], nil
			})
			if tt.wantErr {
				if !errors.Is(err, probeErr) {
					t.Fatalf("err = %v, want %v", err, probeErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if got != tt.want || ok != tt.wantOK {
				t.Fatalf("FirstExistingLocalSocket() = %q, %v; want %q, %v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

// TestRunWithClientDisconnectsOnContextCancel verifies that cancelling the
// context tears the libvirt connection down promptly, rather than leaving it
// open until fn returns on its own (which would let repeated timeouts pile up
// live connections).
func TestRunWithClientDisconnectsOnContextCancel(t *testing.T) {
	client := &fakeClient{disc: make(chan struct{})}
	mgr := managerFor(client, Spec{URI: "qemu:///system", Domain: "vm01"})

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() {
		_, _ = runWithClient(ctx, mgr, func(Client) (struct{}, error) {
			close(started)
			<-ctx.Done() // simulate a long/blocked RPC
			return struct{}{}, ctx.Err()
		})
	}()

	<-started
	cancel()
	select {
	case <-client.disc:
		// disconnected promptly after cancellation
	case <-time.After(2 * time.Second):
		t.Fatal("connection was not disconnected promptly after context cancel")
	}
}

// A libvirtd that accepts but never answers must not pin the session: the
// connection closes at the caller's deadline and the operation never runs.
func TestRunWithClientReleasesHungDaemonConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "libvirt-sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	closed := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			closed <- err
			return
		}
		defer func() { _ = c.Close() }()
		// Never reply; the read ends only when the client closes.
		_, err = io.Copy(io.Discard, c)
		closed <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var ran atomic.Bool
	mgr := Manager{Spec: Spec{URI: "qemu:///system", Socket: path, Domain: "vm01"}}
	if _, err := runWithClient(ctx, mgr, func(Client) (struct{}, error) {
		ran.Store(true)
		return struct{}{}, nil
	}); err == nil {
		t.Fatal("session with a silent daemon succeeded")
	}
	select {
	case err := <-closed:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			t.Fatalf("server side ended with %v, want client close", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("libvirt session left the connection open after its deadline")
	}
	if ran.Load() {
		t.Fatal("operation ran after the caller's deadline")
	}
}
