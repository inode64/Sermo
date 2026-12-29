package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sermo/internal/logfile"
	"sermo/internal/mountctl"
)

func TestParseAPIAccessTarget(t *testing.T) {
	tests := []struct {
		path       string
		wantTarget string
		wantAction string
	}{
		{testServicePath("web", apiActionMonitor), "web", apiActionMonitor},
		{testWatchPath("storage-root", apiActionUnmonitor), "storage-root", apiActionUnmonitor},
		{testMountPath("backup", mountctl.ActionUmount), "backup", mountctl.ActionUmount},
		{testMountPath("backup", mountctl.ActionMount), "backup", mountctl.ActionMount},
		{testTargetPath(apiSegmentNotifiers, "ops", apiActionTest), "ops", apiActionTest},
		{testLockPath(apiActionRelease), "mysql", apiActionRelease},
		{apiPathReload, "", apiActionReload},
		{RefreshPath(APIPathWatches), "", APISegmentRefresh},
		{RefreshPath(APIPathApplications), "", APISegmentRefresh},
		// Three-part paths: the target is present even without a trailing action.
		{testServicePath("web"), "web", ""},
		{testMountPath("backup"), "backup", ""},
		{testLockPath(), "mysql", apiActionRelease},
	}
	for _, tc := range tests {
		target, action := parseAPIAccessTarget(tc.path)
		if target != tc.wantTarget || action != tc.wantAction {
			t.Fatalf("parseAPIAccessTarget(%q) = (%q,%q), want (%q,%q)", tc.path, target, action, tc.wantTarget, tc.wantAction)
		}
	}
}

type deadlineResponseRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (r *deadlineResponseRecorder) SetWriteDeadline(deadline time.Time) error {
	r.deadline = deadline
	return nil
}

func TestAccessLogPreservesActionWriteDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	log, err := logfile.Open(path)
	if err != nil {
		t.Fatalf("logfile.Open: %v", err)
	}
	defer log.Close()

	s := &Server{
		Backend:   StaticBackend{Backend: &fakeBackend{}},
		AccessLog: log,
	}
	rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
	s.Handler().ServeHTTP(rec, postReq(testServicePath("web", apiActionRestart)))
	if rec.Code != http.StatusOK {
		t.Fatalf("operate status = %d", rec.Code)
	}
	if rec.deadline.IsZero() {
		t.Fatal("access-log middleware hid the action write deadline")
	}
}

// afterActionDeadlineRecorder notes whether a write deadline was set after the
// backend action ran.
type afterActionDeadlineRecorder struct {
	*httptest.ResponseRecorder
	actionRan          func() bool
	renewedAfterAction bool
}

func (r *afterActionDeadlineRecorder) SetWriteDeadline(time.Time) error {
	r.renewedAfterAction = r.actionRan()
	return nil
}

// The engine can extend a stop's deadline at run time from the unit's own stop
// timeout, past the estimate the first write deadline used, so the response
// deadline is renewed once the action returns.
func TestOperateRenewsWriteDeadlineAfterTheAction(t *testing.T) {
	backend := &fakeBackend{}
	s := &Server{Backend: StaticBackend{Backend: backend}}
	rec := &afterActionDeadlineRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		actionRan:        func() bool { return len(backend.operated) > 0 },
	}
	s.Handler().ServeHTTP(rec, postReq(testServicePath("web", apiActionRestart)))
	if rec.Code != http.StatusOK {
		t.Fatalf("operate status = %d", rec.Code)
	}
	if !rec.renewedAfterAction {
		t.Fatal("the response write deadline was not renewed after the action returned")
	}
}

// A preflight runs a config test for up to the operation timeout.
func TestPreflightExtendsActionWriteDeadline(t *testing.T) {
	s := &Server{
		Backend: StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}},
	}
	rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
	s.Handler().ServeHTTP(rec, postReq(testServicePath("web", apiSegmentPreflight)))
	if rec.Code != http.StatusOK {
		t.Fatalf("preflight status = %d", rec.Code)
	}
	if rec.deadline.IsZero() {
		t.Fatal("preflight did not extend the action write deadline")
	}
}

func TestPanicOperationExtendsActionWriteDeadline(t *testing.T) {
	s := &Server{
		Backend: StaticBackend{Backend: &fakeBackend{}},
	}
	rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
	s.Handler().ServeHTTP(rec, postReq(testAPIPath(apiSegmentPanic, apiActionPanicOn)))
	if rec.Code != http.StatusOK {
		t.Fatalf("panic status = %d", rec.Code)
	}
	if rec.deadline.IsZero() {
		t.Fatal("panic operation did not extend the action write deadline")
	}
}

func TestRecordWebAccessReportsALostRecord(t *testing.T) {
	log, err := logfile.Open("/dev/full")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	var reported error
	s := &Server{AccessLog: log, AccessLogError: func(err error) { reported = err }}
	s.recordWebAccess(httptest.NewRequest(http.MethodPost, testServicePath("web", apiActionRestart), nil), http.StatusOK, accessActorState{})
	if reported == nil {
		t.Fatal("an audit record lost to a full disk was not reported")
	}
}

func TestRecordWebAccessLogsMountActionAndQuery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	log, err := logfile.Open(path)
	if err != nil {
		t.Fatalf("logfile.Open: %v", err)
	}
	defer log.Close()
	s := &Server{AccessLog: log}

	r := httptest.NewRequest(
		http.MethodPost,
		testPathQuery(testMountPath("backup", mountctl.ActionUmount), testQueryParam(apiQueryKill, queryBoolOne)),
		nil,
	)
	s.recordWebAccess(r, http.StatusOK, accessActorState{})

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read access log: %v", err)
	}
	var entry map[string]any
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatalf("access log line = %q: %v", data, err)
	}
	if entry[accessFieldTarget] != "backup" || entry[accessFieldAction] != mountctl.ActionUmount {
		t.Fatalf("access entry = %v, want target=backup action=umount", entry)
	}
	if entry[accessFieldQuery] != "kill=1" {
		t.Fatalf("access entry query = %v, want kill=1", entry[accessFieldQuery])
	}

	// A queryless action must not write an empty query field.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	s.recordWebAccess(httptest.NewRequest(http.MethodPost, testServicePath("web", apiActionRestart), nil), http.StatusOK, accessActorState{})
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read access log: %v", err)
	}
	entry = map[string]any{}
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatalf("access log line = %q: %v", data, err)
	}
	if _, ok := entry[accessFieldQuery]; ok {
		t.Fatalf("access entry = %v, want no query field", entry)
	}
}

func TestAccessLogRecordsAuthDeniedPost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	log, err := logfile.Open(path)
	if err != nil {
		t.Fatalf("logfile.Open: %v", err)
	}
	defer log.Close()

	s := &Server{
		Backend:   StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}},
		Auth:      Auth{AdminCredentials: testCredentials(t, "secret"), GuestCredentials: testCredentials(t, "guestpw")},
		AccessLog: log,
	}
	h := s.Handler()

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, testServicePath("web", apiActionRestart), nil)
	r.Header.Set(HeaderCSRF, "1")
	r.SetBasicAuth("guest", "guestpw")
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("guest action = %d, want 403", rec.Code)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read access log: %v", err)
	}
	var entry map[string]any
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatalf("access log line = %q: %v", data, err)
	}
	if entry[accessFieldActor] != roleGuest || entry[accessFieldStatus] != float64(http.StatusForbidden) {
		t.Fatalf("access entry = %v, want actor=guest status=403", entry)
	}
	if entry[accessFieldTarget] != "web" || entry[accessFieldAction] != apiActionRestart {
		t.Fatalf("access entry = %v, want target=web action=restart", entry)
	}
}

func TestAccessLogKeepsActorResolvedByAuth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	log, err := logfile.Open(path)
	if err != nil {
		t.Fatalf("logfile.Open: %v", err)
	}
	defer log.Close()

	s := &Server{
		Auth: Auth{
			AnonymousGuest: true,
			RuntimeToken:   "run-token",
		},
		AccessLog: log,
	}
	h := s.withAccessLog(s.withAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Simulate a credential reload after authorization but before the outer
		// access-log middleware records the completed request.
		s.Auth.RuntimeToken = ""
		w.WriteHeader(http.StatusNoContent)
	})))
	req := httptest.NewRequest(http.MethodPost, apiPathReload, nil)
	req.Header.Set(HeaderCSRF, "1")
	req.SetBasicAuth("sermoctl", "run-token")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("request status = %d, want 204", rec.Code)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read access log: %v", err)
	}
	var entry map[string]any
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatalf("access log line = %q: %v", data, err)
	}
	if entry[accessFieldActor] != roleAdmin {
		t.Fatalf("access entry actor = %v, want the authorized role %q", entry[accessFieldActor], roleAdmin)
	}
}

// Only the runtime token proves that the caller is a program of this server that
// may speak for a person; a password could name anybody.
func TestAccessLogNamesTheOperatorOfTheRuntimeToken(t *testing.T) {
	tests := []struct {
		name     string
		password string
		operator string
		want     any
	}{
		{name: "runtime token", password: "run-token", operator: "ana", want: "ana"},
		{name: "runtime token without a person", password: "run-token"},
		{name: "admin password", password: "secret", operator: "ana"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "access.log")
			log, err := logfile.Open(path)
			if err != nil {
				t.Fatalf("logfile.Open: %v", err)
			}
			defer log.Close()
			h := (&Server{
				Backend:   StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}},
				Auth:      Auth{AdminCredentials: testCredentials(t, "secret"), RuntimeToken: "run-token"},
				AccessLog: log,
			}).Handler()
			r := req(http.MethodPost, testServicePath("web", apiActionRestart), "any", tc.password)
			r.Header.Set(HeaderOperator, tc.operator)

			h.ServeHTTP(httptest.NewRecorder(), r)

			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read access log: %v", err)
			}
			var entry map[string]any
			if err := json.Unmarshal(data, &entry); err != nil {
				t.Fatalf("access log line = %q: %v", data, err)
			}
			if entry[accessFieldActor] != roleAdmin || entry[accessFieldOperator] != tc.want {
				t.Errorf("access entry = %v, want actor=admin operator=%v", entry, tc.want)
			}
		})
	}
}

func TestAccessLogRecordsResolvedActorOnEarlyAuthDenial(t *testing.T) {
	adminCredentials := testCredentials(t, "secret")
	tests := []struct {
		name       string
		auth       Auth
		addr       string
		host       string
		password   string
		wantStatus int
	}{
		{
			name:       "admin missing CSRF",
			auth:       Auth{AdminCredentials: adminCredentials},
			password:   "secret",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "open mode foreign host",
			addr:       "127.0.0.1:9797",
			host:       "evil.example.com",
			wantStatus: http.StatusMisdirectedRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "access.log")
			log, err := logfile.Open(path)
			if err != nil {
				t.Fatalf("logfile.Open: %v", err)
			}
			defer log.Close()
			s := &Server{Auth: tt.auth, Addr: tt.addr, AccessLog: log}
			req := httptest.NewRequest(http.MethodPost, apiPathReload, nil)
			if tt.host != "" {
				req.Host = tt.host
			}
			if tt.password != "" {
				req.SetBasicAuth("admin", tt.password)
			}
			rec := httptest.NewRecorder()

			s.Handler().ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("request status = %d, want %d", rec.Code, tt.wantStatus)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read access log: %v", err)
			}
			var entry map[string]any
			if err := json.Unmarshal(data, &entry); err != nil {
				t.Fatalf("access log line = %q: %v", data, err)
			}
			if entry[accessFieldActor] != roleAdmin {
				t.Fatalf("access entry actor = %v, want %q", entry[accessFieldActor], roleAdmin)
			}
		})
	}
}

func TestAccessLogRecordsUnsafeDeniedMethods(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	log, err := logfile.Open(path)
	if err != nil {
		t.Fatalf("logfile.Open: %v", err)
	}
	defer log.Close()

	s := &Server{
		Backend:   StaticBackend{Backend: &fakeBackend{services: []Service{{Name: "web"}}}},
		Auth:      Auth{AdminCredentials: testCredentials(t, "secret")},
		AccessLog: log,
	}
	h := s.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, testServicePath("web", apiActionRestart), nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unsafe method without CSRF = %d, want 403", rec.Code)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read access log: %v", err)
	}
	var entry map[string]any
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatalf("access log line = %q: %v", data, err)
	}
	if entry[accessFieldMethod] != http.MethodPut || entry[accessFieldActor] != accessActorAnonymous {
		t.Fatalf("access entry = %v, want anonymous PUT", entry)
	}
	if entry[accessFieldStatus] != float64(http.StatusForbidden) ||
		entry[accessFieldTarget] != "web" || entry[accessFieldAction] != apiActionRestart {
		t.Fatalf("access entry = %v, want denied web restart", entry)
	}
}
