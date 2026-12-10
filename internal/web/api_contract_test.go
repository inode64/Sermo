package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestAPIContractPaths(t *testing.T) {
	paths := map[string]string{
		"applications": APIPathApplications,
		"events":       APIPathEvents,
		"events clear": APIPathEventsClear,
		"services":     APIPathServices,
		"watches":      APIPathWatches,
	}
	for name, path := range paths {
		if len(path) <= len(APIPathRoot) || path[:len(APIPathRoot)] != APIPathRoot {
			t.Errorf("%s path %q is not below API root %q", name, path, APIPathRoot)
		}
	}
	if got, want := APIPathEventsClear, APIPathEvents+"/clear"; got != want {
		t.Errorf("events clear path = %q, want %q", got, want)
	}
}

// sermoctl builds its requests with the shared route builders; each must reach
// the handler the dashboard reaches, with every identity field intact.
func TestRouteBuildersReachTheirHandlers(t *testing.T) {
	b := &smbTestBackend{}
	h := newServer(b)
	post := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, postReq(path))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s: code=%d body=%s", path, rec.Code, rec.Body.String())
		}
		return rec
	}

	post(SSHSessionClosePath("ssh", 4242, 77, "pts/1", true))
	if got := b.sshSessionsClosed; len(got) != 1 || got[0].PID != 4242 || got[0].StartTicks != 77 ||
		got[0].Terminal != "pts/1" || !got[0].ManagedByLogind {
		t.Fatalf("SSH close = %+v", got)
	}

	post(TerminalSessionClosePath(TerminalSession{Service: "shell", Check: "tmux", Multiplexer: SessionKindTmux, Name: "build 1", User: "ops", Identity: "gen:9"}))
	if got := b.terminalSessionsClosed; len(got) != 1 || got[0].Check != "tmux" || got[0].Multiplexer != SessionKindTmux ||
		got[0].Name != "build 1" || got[0].User != "ops" || got[0].Identity != "gen:9" {
		t.Fatalf("terminal close = %+v", got)
	}

	post(EmptyTerminalSessionClosePath("shell", "tmux"))
	if !slices.Equal(b.emptyTerminalSessionsClosed, []string{"shell/tmux"}) {
		t.Fatalf("empty close = %v", b.emptyTerminalSessionsClosed)
	}

	post(SMBSessionClosePath(SMBSession{Identity: "generation:1234", Service: "smb", Check: "sessions"}))
	if b.service != "smb" || b.check != "sessions" || b.identity != "generation:1234" {
		t.Fatalf("SMB close = %s/%s/%s", b.service, b.check, b.identity)
	}

	post(ServiceButtonPath("web", "flush cache"))
	if !slices.Equal(b.buttonsPressed, []string{"web/flush cache"}) {
		t.Fatalf("buttons = %v", b.buttonsPressed)
	}

	post(WatchExpandPath("storage-root", ""))
	post(WatchExpandPath("storage-root", "10G"))
	if !slices.Equal(b.watchExpanded, []string{"storage-root", "storage-root"}) || !slices.Equal(b.watchExpandBy, []string{"", "10G"}) {
		t.Fatalf("expands = %v by %q", b.watchExpanded, b.watchExpandBy)
	}

	post(WatchReplicationStartPath("db:replica"))
	if !slices.Equal(b.replicationStarted, []string{"db:replica"}) {
		t.Fatalf("replication starts = %v", b.replicationStarted)
	}

	post(WatchProbePath("db:replica"))
	if !slices.Equal(b.watchProbed, []string{"db:replica"}) {
		t.Fatalf("probes = %v", b.watchProbed)
	}

	// The fake refuses a silence without a revision, so a 200 proves it arrived.
	post(WatchSilencePath("storage-root", "rev 1"))

	var alert MountAlertResult
	if err := json.Unmarshal(post(MountAlertPath("/srv/data")).Body.Bytes(), &alert); err != nil || alert.Name != "/srv/data" {
		t.Fatalf("mount alert = %+v, %v", alert, err)
	}
}
