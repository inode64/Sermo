package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"sermo/internal/httpx"
	"sermo/internal/webcred"
)

const headerWWWAuthenticate = "WWW-Authenticate"

func authServer(a Auth) http.Handler {
	return (&Server{Backend: StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}}, Auth: a}).Handler()
}

func req(method, path, user, pass string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	if !isReadMethod(method) {
		r.Header.Set(HeaderCSRF, "1")
		r.Header.Set(HeaderGeneration, strconv.Itoa(testGeneration))
	}
	if user != "" || pass != "" {
		r.SetBasicAuth(user, pass)
	}
	return r
}

func TestAuthStringRedactsRuntimeToken(t *testing.T) {
	const token = "runtime-admin-secret"
	auth := Auth{
		AdminCredentials: testCredentials(t, "configured-admin-secret"),
		RuntimeToken:     token,
	}
	for _, rendered := range []string{
		auth.String(),
		fmt.Sprintf("%v", auth),
		fmt.Sprintf("%+v", auth),
	} {
		if strings.Contains(rendered, token) {
			t.Errorf("rendered Auth = %q, want the runtime token redacted", rendered)
		}
		if !strings.Contains(rendered, "runtime_token: true") {
			t.Errorf("rendered Auth = %q, want token presence without its value", rendered)
		}
	}
}

type fakeReadiness struct{ rep ReadyReport }

func (f fakeReadiness) Report(_ context.Context) ReadyReport { return f.rep }

func readyWith(services int) fakeReadiness {
	return fakeReadiness{rep: ReadyReport{Ready: true, Status: apiStatusOK, Services: services}}
}

func TestLivezPublicEvenWithAuth(t *testing.T) {
	// auth required for everything else, but /livez must answer without credentials
	h := authServer(Auth{AdminCredentials: testCredentials(t, "secret")})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, routePathLivez, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/livez = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != "ok\n" {
		t.Fatalf("/livez body = %q, want \"ok\\n\"", got)
	}
	// a normal endpoint still challenges
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, APIPathServices, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/api/services without auth = %d, want 401", rec.Code)
	}
}

func TestReadyzPublicEvenWithAuth(t *testing.T) {
	h := (&Server{
		Backend:   StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}},
		Auth:      Auth{AdminCredentials: testCredentials(t, "secret")},
		Readiness: readyWith(1),
	}).Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, routePathReadyz, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != apiStatusOKLine {
		t.Fatalf("/readyz body = %q", got)
	}
}

func TestVerboseHealthRequiresAuth(t *testing.T) {
	h := (&Server{
		Backend:   StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}},
		Auth:      Auth{AdminCredentials: testCredentials(t, "secret")},
		Readiness: readyWith(1),
	}).Handler()
	for _, path := range []string{
		testFlagQuery(routePathLivez),
		testFlagQuery(routePathReadyz),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s without auth = %d, want 401", path, rec.Code)
		}

		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req(http.MethodGet, path, "admin", "secret"))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s with admin auth = %d, want 200", path, rec.Code)
		}
	}
}

func TestReadyzStartingReturns503(t *testing.T) {
	h := (&Server{
		Backend: StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}},
		Readiness: fakeReadiness{rep: ReadyReport{
			Status: "starting", Message: "monitoring has not started yet", Services: 1,
		}},
	}).Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testFlagQuery(routePathReadyz), nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz starting = %d, want 503", rec.Code)
	}
	var got ReadyReport
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Ready || got.Status != "starting" {
		t.Fatalf("report = %+v", got)
	}
}

type healthProbeBackend struct {
	*fakeBackend
	serviceReads int
}

func (b *healthProbeBackend) Services(context.Context) []Service {
	b.serviceReads++
	return nil
}

func TestLivezVerbose(t *testing.T) {
	backend := &healthProbeBackend{fakeBackend: &fakeBackend{services: []Service{{Name: "web"}}}}
	s := &Server{Backend: StaticBackend{Backend: backend}}
	h := s.Handler() // open
	s.started = time.Now().Add(-2 * time.Minute)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testFlagQuery(routePathLivez), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/livez?verbose = %d, want 200", rec.Code)
	}
	var got struct {
		Status        string `json:"status"`
		UptimeSeconds int64  `json:"uptime_seconds"`
		Services      int    `json:"services"`
		Go            string `json:"go"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Status != apiStatusOK || got.UptimeSeconds < 120 || got.Services != 1 || got.Go == "" {
		t.Fatalf("unexpected livez verbose: %+v", got)
	}
	if backend.serviceReads != 0 {
		t.Fatal("liveness collected service status instead of reading configuration")
	}
}

func TestCSRFGuardOnUnsafeMethods(t *testing.T) {
	h := authServer(Auth{}) // open mode: even without auth, a forged request is blocked
	// no CSRF header -> rejected
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, testServicePath("web", apiActionRestart), nil)
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST without CSRF header = %d, want 403", rec.Code)
	}
	rec = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodPut, testServicePath("web", apiActionRestart), nil)
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("PUT without CSRF header = %d, want 403", rec.Code)
	}
	// with the header -> allowed
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req(http.MethodPost, testServicePath("web", apiActionRestart), "", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST with CSRF header = %d, want 200", rec.Code)
	}
}

// An unauthenticated page load goes to the /login form; everything else gets a
// plain 401. No response here carries WWW-Authenticate: on a subresource it made
// the browser throw a modal password box at someone who was only reading the
// dashboard (the page holds an EventSource on /api/stream that reconnects every
// 5s), and the form has replaced it on page loads too.
func TestUnauthenticatedPageLoadsGoToLogin(t *testing.T) {
	h := authServer(Auth{AdminCredentials: testCredentials(t, "secret")})
	tests := []struct {
		name      string
		path      string
		fetchMode string
		accept    string
		toLogin   bool
	}{
		{name: "root navigation", path: routePathRoot, fetchMode: secFetchModeNavigate, toLogin: true},
		{name: "root without headers", path: routePathRoot, toLogin: true},
		{name: "html navigation", path: APIPathServices, fetchMode: secFetchModeNavigate, toLogin: true},
		{name: "legacy html client", path: APIPathServices, accept: "text/html,*/*", toLogin: true},
		{name: "dashboard poll", path: APIPathServices, fetchMode: "cors", accept: contentTypeJSON},
		{name: "event stream reconnect", path: APIPathServices, fetchMode: "cors", accept: streamContentType},
		{name: "bare api client", path: APIPathServices},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.fetchMode != "" {
				r.Header.Set(headerSecFetchMode, tc.fetchMode)
			}
			if tc.accept != "" {
				r.Header.Set(httpx.HeaderAccept, tc.accept)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			// Authentication failures never summon the browser dialog.
			if rec.Header().Get(headerWWWAuthenticate) != "" {
				t.Fatalf("WWW-Authenticate = %q, want none", rec.Header().Get(headerWWWAuthenticate))
			}
			if tc.toLogin {
				// Relative, so it also lands right under a reverse-proxy path.
				if rec.Code != http.StatusSeeOther || landing(rec, tc.path) != routePathLogin || strings.HasPrefix(rec.Header().Get("Location"), "/") {
					t.Fatalf("page load = %d loc=%q, want a relative 303 to %s", rec.Code, rec.Header().Get("Location"), routePathLogin)
				}
				return
			}
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
		})
	}
}

func TestAdminFullAccess(t *testing.T) {
	h := authServer(Auth{AdminCredentials: testCredentials(t, "secret"), GuestCredentials: testCredentials(t, "guestpw")})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req(http.MethodPost, testServicePath("web", apiActionRestart), "admin", "secret"))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin action = %d, want 200", rec.Code)
	}
}

func TestGuestIsReadOnly(t *testing.T) {
	h := authServer(Auth{AdminCredentials: testCredentials(t, "secret"), GuestCredentials: testCredentials(t, "guestpw")})
	// guest can read
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req(http.MethodGet, APIPathServices, "guest", "guestpw"))
	if rec.Code != http.StatusOK {
		t.Fatalf("guest read = %d, want 200", rec.Code)
	}
	// guest cannot act
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req(http.MethodPost, testServicePath("web", apiActionRestart), "guest", "guestpw"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("guest action = %d, want 403", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req(http.MethodPut, testServicePath("web", apiActionRestart), "guest", "guestpw"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("guest unsafe method = %d, want 403", rec.Code)
	}
}

func TestAnonymousGuestReadOnly(t *testing.T) {
	h := authServer(Auth{AdminCredentials: testCredentials(t, "secret"), AnonymousGuest: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req(http.MethodGet, APIPathServices, "", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("anonymous read = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req(http.MethodPost, testServicePath("web", apiActionRestart), "", ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("anonymous action = %d, want 403", rec.Code)
	}
}

func TestWhoami(t *testing.T) {
	h := authServer(Auth{AdminCredentials: testCredentials(t, "secret"), AnonymousGuest: true})
	check := func(user, pass, role string, canAct bool) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req(http.MethodGet, apiPathWhoami, user, pass))
		var got struct {
			Role   string `json:"role"`
			CanAct bool   `json:"can_act"`
			Auth   bool   `json:"auth"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Role != role || got.CanAct != canAct || !got.Auth {
			t.Fatalf("whoami(%s) = %+v, want role=%s canAct=%v", user, got, role, canAct)
		}
	}
	check("admin", "secret", "admin", true)
	check("", "", "guest", false)
}

func TestOpenModeRejectsForeignHosts(t *testing.T) {
	h := (&Server{Backend: StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}}, Addr: "127.0.0.1:9797"}).Handler()
	serve := func(host, path string) int {
		r := req(http.MethodGet, path, "", "")
		r.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}

	// DNS rebinding lands with the attacker's hostname in Host; the open
	// (auth-less) UI must refuse it.
	if code := serve("evil.example.com", APIPathServices); code != http.StatusMisdirectedRequest {
		t.Fatalf("open mode with foreign Host = %d, want 421", code)
	}
	for _, host := range []string{"localhost:9797", "127.0.0.1:9797", "[::1]:9797", "127.0.0.1"} {
		if code := serve(host, APIPathServices); code != http.StatusOK {
			t.Fatalf("open mode with local Host %q = %d, want 200", host, code)
		}
	}
	// Plain health probes stay reachable for load balancers regardless of Host.
	if code := serve("evil.example.com", routePathLivez); code != http.StatusOK {
		t.Fatalf("plain livez with foreign Host = %d, want 200", code)
	}
}

func TestOpenModeAllowsConfiguredHosts(t *testing.T) {
	h := (&Server{
		Backend:      StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}},
		Addr:         "127.0.0.1:9797",
		AllowedHosts: []string{"sermo.internal"},
	}).Handler()
	r := req(http.MethodGet, APIPathServices, "", "")
	r.Host = "sermo.internal:8443"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("allowed_hosts entry = %d, want 200", rec.Code)
	}
}

// guest: true answers without a credential, so nothing but the Host check stands
// between a DNS-rebound page and everything a guest reads.
func TestGuestListenerRejectsForeignHosts(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth Auth
	}{
		{name: "guest only", auth: Auth{AnonymousGuest: true}},
		{name: "password and guest", auth: Auth{AdminCredentials: testCredentials(t, "secret"), AnonymousGuest: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := tc.auth
			auth.PublicURL = "https://ops.example.com:8443/sermo"
			h := (&Server{
				Backend:      StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}},
				Auth:         auth,
				Addr:         "192.0.2.10:9797",
				Readiness:    readyWith(1),
				AllowedHosts: []string{"sermo.internal"},
			}).Handler()
			serve := func(r *http.Request, host string) int {
				r.Host = host
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)
				return rec.Code
			}
			for _, r := range []*http.Request{
				req(http.MethodGet, APIPathServices, "", ""),
				req(http.MethodGet, routePathLogin, "", ""),
				req(http.MethodPost, routePathLogin, "", ""),
				req(http.MethodGet, routePathLivez+"?"+apiQueryVerbose, "", ""),
			} {
				if code := serve(r, "evil.example.com:9797"); code != http.StatusMisdirectedRequest {
					t.Fatalf("%s %s with a foreign Host = %d, want 421", r.Method, r.URL, code)
				}
			}
			for _, host := range []string{"localhost:9797", "198.51.100.7", "192.0.2.10:9797", "sermo.internal", "ops.example.com", "OPS.example.com:8443"} {
				if code := serve(req(http.MethodGet, APIPathServices, "", ""), host); code != http.StatusOK {
					t.Fatalf("Host %q = %d, want 200", host, code)
				}
				if code := serve(req(http.MethodGet, routePathLogin, "", ""), host); code != http.StatusOK {
					t.Fatalf("login form with Host %q = %d, want 200", host, code)
				}
			}
			for _, path := range []string{routePathLivez, routePathReadyz} {
				if code := serve(req(http.MethodGet, path, "", ""), "evil.example.com"); code != http.StatusOK {
					t.Fatalf("plain probe %s with a foreign Host = %d, want 200", path, code)
				}
			}
		})
	}
}

func TestOpenModeAcceptsPublicURLHost(t *testing.T) {
	h := (&Server{
		Backend: StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}},
		Addr:    "127.0.0.1:9797",
		Auth:    Auth{PublicURL: "https://ops.example.com/sermo"},
	}).Handler()
	r := req(http.MethodGet, APIPathServices, "", "")
	r.Host = "ops.example.com"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("public_url host = %d, want 200", rec.Code)
	}
}

func TestAuthedModeServesAnyHost(t *testing.T) {
	// With Basic auth on, a rebound origin cannot attach credentials, so the
	// Host check is not applied and reverse proxies keep working.
	h := authServer(Auth{AdminCredentials: testCredentials(t, "secret")})
	r := req(http.MethodGet, APIPathServices, "admin", "secret")
	r.Host = "public.example.com"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("authed request with proxy Host = %d, want 200", rec.Code)
	}
}

func TestGuestSeesRedactedCmdlines(t *testing.T) {
	b := &fakeBackend{
		services:      []Service{{Name: "web"}},
		mounts:        []Mount{{Name: "data", Blockers: []MountBlocker{{PID: 9, Cmdline: []string{"rsync", "--password=hunter2", "/data"}}}}},
		mountBlockers: MountBlockersResult{OK: true, Name: "data", Blockers: []MountBlocker{{PID: 9, Cmdline: []string{"rsync", "--password=hunter2", "/data"}}}},
		// The hook argv is served after ${env:…} expansion, so it can carry a
		// token the operator kept out of the config file.
		watches: []Watch{{Name: "disk", HasHook: true, HookCommand: []string{"/usr/local/bin/push", "--token", "s3cret"}}},
	}
	h := (&Server{Backend: StaticBackend{Backend: b}, Auth: Auth{AdminCredentials: testCredentials(t, "secret"), GuestCredentials: testCredentials(t, "guest")}}).Handler()

	fetch := func(path, pass string, into any) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req(http.MethodGet, path, "u", pass))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatal(err)
		}
	}

	var guestDetail Detail
	fetch(testServicePath("web"), "guest", &guestDetail)
	if got := guestDetail.Processes[0].Cmdline; len(got) != 1 || got[0] != "python3" {
		t.Fatalf("guest detail cmdline = %q, want just the executable", got)
	}
	var guestMounts []Mount
	fetch(apiPathMounts, "guest", &guestMounts)
	if got := guestMounts[0].Blockers[0].Cmdline; len(got) != 1 || got[0] != "rsync" {
		t.Fatalf("guest mount blocker cmdline = %q, want just the executable", got)
	}
	var guestBlockers MountBlockersResult
	fetch(testMountPath("data", apiSegmentBlockers), "guest", &guestBlockers)
	if got := guestBlockers.Blockers[0].Cmdline; len(got) != 1 || got[0] != "rsync" {
		t.Fatalf("guest blockers cmdline = %q, want just the executable", got)
	}
	var guestWatches []Watch
	fetch(APIPathWatches, "guest", &guestWatches)
	if got := guestWatches[0].HookCommand; len(got) != 1 || got[0] != "/usr/local/bin/push" {
		t.Fatalf("guest watch hook command = %q, want just the executable", got)
	}

	var adminDetail Detail
	fetch(testServicePath("web"), "secret", &adminDetail)
	if got := adminDetail.Processes[0].Cmdline; len(got) != 2 {
		t.Fatalf("admin detail cmdline = %q, want the full command line", got)
	}
	var adminMounts []Mount
	fetch(apiPathMounts, "secret", &adminMounts)
	if got := adminMounts[0].Blockers[0].Cmdline; len(got) != 3 {
		t.Fatalf("admin mount blocker cmdline = %q, want the full command line", got)
	}
	var adminBlockers MountBlockersResult
	fetch(testMountPath("data", apiSegmentBlockers), "secret", &adminBlockers)
	if got := adminBlockers.Blockers[0].Cmdline; len(got) != 3 {
		t.Fatalf("admin blockers cmdline = %q, want the full command line", got)
	}
	var adminWatches []Watch
	fetch(APIPathWatches, "secret", &adminWatches)
	if got := adminWatches[0].HookCommand; len(got) != 3 {
		t.Fatalf("admin watch hook command = %q, want the full command line", got)
	}
	if got := b.watches[0].HookCommand; len(got) != 3 {
		t.Fatalf("guest redaction mutated the backend's watch: %q", got)
	}
}

func TestWhoamiWithoutResolvedRoleFailsClosed(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	s.handleWhoami(rec, httptest.NewRequest(http.MethodGet, apiPathWhoami, nil))
	var got struct {
		Role   string `json:"role"`
		CanAct bool   `json:"can_act"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Role != roleGuest || got.CanAct {
		t.Fatalf("whoami without role = %+v, want read-only guest (never default to admin)", got)
	}
}

func TestRemovedBrowserLoginUsesDefaultAccessPolicy(t *testing.T) {
	for _, tc := range []struct {
		name           string
		password       string
		anonymousGuest bool
		navigation     bool
		want           int
	}{
		{name: "anonymous page uses form", navigation: true, want: http.StatusSeeOther},
		{name: "anonymous API denied", want: http.StatusUnauthorized},
		{name: "anonymous guest has no old route", anonymousGuest: true, want: http.StatusNotFound},
		{name: "guest session has no old route", password: "guestpw", want: http.StatusNotFound},
		{name: "admin session has no old route", password: "secret", want: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lh := newLoginHarness(Auth{
				AdminCredentials: testCredentials(t, "secret"),
				GuestCredentials: testCredentials(t, "guestpw"),
				AnonymousGuest:   tc.anonymousGuest,
			})
			r := httptest.NewRequest(http.MethodGet, "/login/basic", nil)
			if tc.navigation {
				r.Header.Set(headerSecFetchMode, secFetchModeNavigate)
			}
			if tc.password != "" {
				cookie := sessionCookieFrom(lh.do(loginPost(tc.password)))
				if cookie == nil {
					t.Fatal("form login set no session cookie")
				}
				withSession(r, cookie)
			}
			rec := lh.do(r)
			if rec.Code != tc.want || rec.Header().Get(headerWWWAuthenticate) != "" {
				t.Fatalf("removed route = %d challenge=%q, want %d without a challenge", rec.Code, rec.Header().Get(headerWWWAuthenticate), tc.want)
			}
			if tc.navigation && landing(rec, r.URL.Path) != routePathLogin {
				t.Fatalf("page load redirects to %q, want login form", rec.Header().Get(headerLocation))
			}
		})
	}
}

// Every credential configured for a role grants that role, which is what lets an
// operator rotate a password or give each person their own without a cut.
func TestRoleFromAnyCredential(t *testing.T) {
	hashes := make(map[string]string)
	for _, password := range []string{"first", "second", "hashed-admin", "guest-one", "guest-two"} {
		hash, err := webcred.HashBcrypt(password, webcred.MinBcryptCost)
		if err != nil {
			t.Fatal(err)
		}
		hashes[password] = hash
	}
	adminHash := hashes["hashed-admin"]
	admin, err := webcred.Parse(hashes["first"] + "\n" + hashes["second"] + "\n" + adminHash + "   # ana\n")
	if err != nil {
		t.Fatal(err)
	}
	guest, err := webcred.Parse(hashes["guest-one"] + "\n" + hashes["guest-two"] + "\n")
	if err != nil {
		t.Fatal(err)
	}
	h := authServer(Auth{AdminCredentials: admin, GuestCredentials: guest, RuntimeToken: "run-token"})

	tests := []struct {
		name     string
		password string
		wantRead int
		wantAct  int
	}{
		{name: "first admin credential", password: "first", wantRead: http.StatusOK, wantAct: http.StatusOK},
		{name: "second admin credential", password: "second", wantRead: http.StatusOK, wantAct: http.StatusOK},
		{name: "hashed admin credential", password: "hashed-admin", wantRead: http.StatusOK, wantAct: http.StatusOK},
		{name: "runtime token is admin", password: "run-token", wantRead: http.StatusOK, wantAct: http.StatusOK},
		{name: "first guest credential", password: "guest-one", wantRead: http.StatusOK, wantAct: http.StatusForbidden},
		{name: "second guest credential", password: "guest-two", wantRead: http.StatusOK, wantAct: http.StatusForbidden},
		{name: "the hash itself is not a password", password: adminHash, wantRead: http.StatusUnauthorized, wantAct: http.StatusUnauthorized},
		{name: "the label is not a password", password: "ana", wantRead: http.StatusUnauthorized, wantAct: http.StatusUnauthorized},
		{name: "unknown password", password: "nope", wantRead: http.StatusUnauthorized, wantAct: http.StatusUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req(http.MethodGet, APIPathServices, "anyone", tc.password))
			if rec.Code != tc.wantRead {
				t.Errorf("GET = %d, want %d", rec.Code, tc.wantRead)
			}
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, req(http.MethodPost, testServicePath("web", apiActionRestart), "anyone", tc.password))
			if rec.Code != tc.wantAct {
				t.Errorf("POST = %d, want %d", rec.Code, tc.wantAct)
			}
		})
	}
}

// A program that shows the dashboard to people who may only read asks for the
// guest role with its own admin credential. The header can never raise a role.
func TestRoleHeaderOnlyReduces(t *testing.T) {
	closed := Auth{
		AdminCredentials: testCredentials(t, "secret"), GuestCredentials: testCredentials(t, "guestpw"),
		RuntimeToken: "run-token",
	}
	tests := []struct {
		name     string
		auth     Auth
		password string
		asked    []string
		wantRead int
		wantAct  int
	}{
		{name: "token as guest", auth: closed, password: "run-token", asked: []string{roleGuest}, wantRead: http.StatusOK, wantAct: http.StatusForbidden},
		{name: "token as admin", auth: closed, password: "run-token", asked: []string{roleAdmin}, wantRead: http.StatusOK, wantAct: http.StatusOK},
		{name: "unknown role", auth: closed, password: "secret", asked: []string{"Admin"}, wantRead: http.StatusOK, wantAct: http.StatusForbidden},
		{name: "empty role", auth: closed, password: "secret", asked: []string{""}, wantRead: http.StatusOK, wantAct: http.StatusForbidden},
		{name: "two roles", auth: closed, password: "secret", asked: []string{roleAdmin, roleGuest}, wantRead: http.StatusOK, wantAct: http.StatusForbidden},
		{name: "guest as admin", auth: closed, password: "guestpw", asked: []string{roleAdmin}, wantRead: http.StatusOK, wantAct: http.StatusForbidden},
		{name: "nobody as admin", auth: closed, password: "nope", asked: []string{roleAdmin}, wantRead: http.StatusUnauthorized, wantAct: http.StatusUnauthorized},
		{name: "open dashboard as guest", auth: Auth{}, asked: []string{roleGuest}, wantRead: http.StatusOK, wantAct: http.StatusForbidden},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := authServer(tc.auth)
			ask := func(method, path string) int {
				r := req(method, path, "any", tc.password)
				r.Header[http.CanonicalHeaderKey(HeaderRole)] = tc.asked
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)
				return rec.Code
			}
			if got := ask(http.MethodGet, APIPathServices); got != tc.wantRead {
				t.Errorf("GET = %d, want %d", got, tc.wantRead)
			}
			if got := ask(http.MethodPost, testServicePath("web", apiActionRestart)); got != tc.wantAct {
				t.Errorf("POST = %d, want %d", got, tc.wantAct)
			}
		})
	}
}

// The runtime token is a way in for sermoctl, never a reason to close an open
// dashboard or to open a closed one beyond admin.
func TestRuntimeTokenDoesNotEnableAuth(t *testing.T) {
	open := Auth{RuntimeToken: "run-token"}
	if open.Enabled() {
		t.Error("Auth with only a runtime token reports auth enabled")
	}
	h := authServer(Auth{GuestCredentials: testCredentials(t, "guestpw"), RuntimeToken: "run-token"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req(http.MethodPost, testServicePath("web", apiActionRestart), "sermoctl", "run-token"))
	if rec.Code != http.StatusOK {
		t.Fatalf("token action with only guest credentials configured = %d, want 200", rec.Code)
	}
}
