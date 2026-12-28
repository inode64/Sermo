package conn

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// syncthingTestServer serves the health endpoint and, for requests carrying the
// expected API key, the version endpoint.
func syncthingTestServer(apiKey string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/noauth/health":
			_, _ = w.Write([]byte(`{"status":"OK"}`))
		case "/rest/system/version":
			if apiKey == "" || r.Header.Get(httpHeaderSyncthingAuth) != apiKey {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"version":"v1.27.0","os":"linux","arch":"amd64"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func probeSyncthing(t *testing.T, serverURL string, cfg Config) (Result, error) {
	t.Helper()
	u, _ := url.Parse(serverURL)
	port, _ := strconv.Atoi(u.Port())
	cfg.Host, cfg.Port = u.Hostname(), port
	return syncthingProtocol{}.Probe(context.Background(), cfg)
}

func TestSyncthingProbeHealthOnly(t *testing.T) {
	srv := syncthingTestServer("")
	defer srv.Close()
	res, err := probeSyncthing(t, srv.URL, Config{})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if res.Extra["health"] != "OK" {
		t.Fatalf("extra = %v", res.Extra)
	}
	if res.Version != "" {
		t.Fatalf("no API key: version should be empty, got %q", res.Version)
	}
}

func TestSyncthingProbeWithAPIKey(t *testing.T) {
	srv := syncthingTestServer("secret-key")
	defer srv.Close()
	res, err := probeSyncthing(t, srv.URL, Config{Password: "secret-key"})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if res.Version != "v1.27.0" {
		t.Fatalf("version = %q, want v1.27.0", res.Version)
	}
	if res.Extra["os"] != "linux" || res.Extra["arch"] != "amd64" {
		t.Fatalf("extra = %v", res.Extra)
	}
}

// The API key follows a redirect within its host (the GUI sends http to https)
// and never one to another host.
func TestSyncthingProbeKeepsAPIKeyOnItsHost(t *testing.T) {
	for _, tc := range []struct {
		name, address string
		wantErr       bool
	}{
		{name: "same host", address: "127.0.0.1:0"},
		{name: "another host", address: "127.0.0.2:0", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", tc.address)
			if err != nil {
				t.Fatal(err)
			}
			target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if key := r.Header.Get(httpHeaderSyncthingAuth); tc.wantErr && key != "" {
					t.Errorf("the redirect target received the API key %q", key)
				}
				_, _ = w.Write([]byte(`{"status":"OK","version":"v1.27.0"}`))
			}))
			_ = target.Listener.Close()
			target.Listener = listener
			target.Start()
			defer target.Close()
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
			}))
			defer front.Close()

			res, err := probeSyncthing(t, front.URL, Config{Password: "secret-key"})
			if !tc.wantErr {
				if err != nil || res.Version != "v1.27.0" {
					t.Fatalf("result = %+v, %v", res, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "refused to send it the API key") || strings.Contains(err.Error(), "secret-key") {
				t.Fatalf("error = %v, want a refusal that does not show the key", err)
			}
		})
	}
}

func TestSyncthingProbeTLSSkipVerify(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"OK"}`))
	}))
	defer srv.Close()
	res, err := probeSyncthing(t, srv.URL, Config{TLS: "skip-verify"})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if res.Extra["health"] != "OK" {
		t.Fatalf("extra = %v", res.Extra)
	}
}

func TestSyncthingProbeFailures(t *testing.T) {
	// A wrong API key makes the version call 403, which fails the probe.
	srv := syncthingTestServer("right-key")
	defer srv.Close()
	if _, err := probeSyncthing(t, srv.URL, Config{Password: "wrong-key"}); err == nil {
		t.Fatal("a wrong API key must fail the probe")
	}

	// status != OK fails.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"degraded"}`))
	}))
	defer bad.Close()
	if _, err := probeSyncthing(t, bad.URL, Config{}); err == nil {
		t.Fatal("a non-OK health status must fail the probe")
	}

	// non-200 on health fails.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	if _, err := probeSyncthing(t, down.URL, Config{}); err == nil {
		t.Fatal("a 503 health response must fail the probe")
	}
}
