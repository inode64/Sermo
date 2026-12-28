package checks

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"sermo/internal/conn"
)

// Only what the endpoint did, or left undone, lets a watch act: a fault of this
// host would run the hook of a server that may be working.
func TestEndpointFailedTellsTheEndpointFromThisHost(t *testing.T) {
	socketError := func(op, call string, errno syscall.Errno) error {
		return fmt.Errorf("probe: %w", &net.OpError{Op: op, Net: "tcp", Err: os.NewSyscallError(call, errno)})
	}
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "refused", err: socketError("dial", "connect", syscall.ECONNREFUSED), want: true},
		{name: "host unreachable", err: socketError("dial", "connect", syscall.EHOSTUNREACH), want: true},
		{name: "no answer in time", err: context.DeadlineExceeded, want: true},
		{name: "silent after connecting", err: &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, want: true},
		{name: "UDP port closed", err: socketError("read", "read", syscall.ECONNREFUSED), want: true},
		{name: "connection reset", err: socketError("read", "read", syscall.ECONNRESET), want: true},
		{name: "hung up", err: fmt.Errorf("banner: %w", io.EOF), want: true},
		{name: "missing Unix socket", err: socketError("dial", "connect", syscall.ENOENT), want: true},
		{name: "certificate rejected", err: x509.UnknownAuthorityError{}, want: true},
		{name: "foreign reply", err: errors.New("not a Redis server"), want: true},

		{name: "unresolved name", err: &net.DNSError{Err: "no such host", Name: "host-a.example", IsNotFound: true}},
		{name: "lookup timeout", err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "i/o timeout", Name: "host-a.example", IsTimeout: true}}},
		{name: "no route", err: socketError("dial", "connect", syscall.ENETUNREACH)},
		{name: "no descriptor", err: socketError("dial", "socket", syscall.EMFILE)},
		{name: "no permission on the socket", err: socketError("dial", "connect", syscall.EACCES)},
		{name: "interface not bound", err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New(`interface "eth9" is not a known name, IP or MAC`)}},
		{name: "local port taken", err: socketError("listen", "bind", syscall.EADDRINUSE)},
		{name: "send blocked by the local firewall", err: socketError("write", "sendto", syscall.EPERM)},
		{name: "unreadable local file", err: &os.PathError{Op: "open", Path: "/etc/resolv.conf", Err: syscall.EACCES}},
		{name: "daemon stopping", err: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := endpointFailed(tt.err); got != tt.want {
				t.Fatalf("endpointFailed(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// closedPort returns the address of a loopback port nobody listens on.
func closedPort(t *testing.T) (host, port string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	host, port, err = net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

// Each network probe marks the failure of its endpoint and stays unavailable for
// the guards; one that has no reading to compare blames nobody.
func TestNetworkProbesMarkAFailedEndpoint(t *testing.T) {
	host, port := closedPort(t)
	hangUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("ready"))
	}))
	defer hangUp.Close()
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	defer untrusted.Close()

	for _, tt := range []struct {
		name  string
		entry map[string]any
		want  bool
	}{
		{name: "tcp", entry: map[string]any{CheckKeyType: CheckTypeTCP, CheckKeyHost: host, CheckKeyPort: port}, want: true},
		{name: "http", entry: map[string]any{CheckKeyType: CheckTypeHTTP, "url": "http://" + net.JoinHostPort(host, port)}, want: true},
		{name: "http cut body", entry: map[string]any{CheckKeyType: CheckTypeHTTP, "url": hangUp.URL,
			"expect_body": map[string]any{CheckKeyOp: "contains", CheckKeyValue: "ready"}}, want: true},
		{name: "http untrusted certificate", entry: map[string]any{CheckKeyType: CheckTypeHTTP, "url": untrusted.URL}, want: true},
		{name: "websocket", entry: map[string]any{CheckKeyType: CheckTypeWebsocket, "url": "ws://" + net.JoinHostPort(host, port)}, want: true},
		{name: "protocol", entry: map[string]any{CheckKeyType: conn.ProtocolNameRedis, CheckKeyHost: host, CheckKeyPort: port}, want: true},
		{name: "missing Unix socket", entry: map[string]any{CheckKeyType: conn.ProtocolNameDocker, CheckKeySocket: filepath.Join(t.TempDir(), "docker.sock")}, want: true},

		{name: "tcp through a missing interface", entry: map[string]any{CheckKeyType: CheckTypeTCP, CheckKeyHost: host, CheckKeyPort: port, CheckKeyInterface: "sermo-none0"}},
		{name: "verdictless", entry: map[string]any{CheckKeyType: CheckTypeTCP, CheckKeyHost: host, CheckKeyPort: port, CheckKeyReports: ReportsState}},
		{name: "certificate", entry: map[string]any{CheckKeyType: CheckTypeCert, CheckKeyHost: host, CheckKeyPort: port}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			built, warns := Build(map[string]any{"probe": tt.entry}, Deps{DefaultTimeout: 3 * time.Second})
			if len(warns) != 0 {
				t.Fatalf("build: %s", strings.Join(warns, "; "))
			}
			res := built[0].Check.Run(t.Context())
			if !res.Unavailable || res.EndpointFailed != tt.want {
				t.Fatalf("result = %+v, want unavailable with endpoint failed %v", res, tt.want)
			}
		})
	}
}
