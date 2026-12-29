package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestStreamDisabledWithoutBroadcaster(t *testing.T) {
	rec := httptest.NewRecorder()
	newServer(&fakeBackend{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testAPIPath(apiSegmentStream), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("stream without broadcaster = %d, want 404", rec.Code)
	}
}

func TestStreamPushesChangeSignal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		changes := NewBroadcaster()
		server := &Server{Backend: StaticBackend{Backend: &fakeBackend{}}, Changes: changes}
		srv := httptest.NewTestServer(t, server.Handler())
		client := srv.Client()
		client.Timeout = 30 * time.Second
		res, err := client.Get(srv.URL + testAPIPath(apiSegmentStream))
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		defer func() { _ = res.Body.Close() }()
		if ct := res.Header.Get(headerContentType); ct != streamContentType {
			t.Fatalf("content type = %q, want %q", ct, streamContentType)
		}

		readFrame := func(want string) {
			t.Helper()
			frame := make([]byte, len(want))
			if _, err := io.ReadFull(res.Body, frame); err != nil {
				t.Fatalf("read stream frame: %v", err)
			}
			if string(frame) != want {
				t.Fatalf("stream frame = %q, want %q", frame, want)
			}
		}
		readFrame("retry: 5000\n\n")
		changes.Notify()
		readFrame("event: change\ndata: 1\n\n")
		readFrame(": ping\n\n")
	})
}

type streamOpeningRecorder struct {
	*httptest.ResponseRecorder
	changes *Broadcaster
	err     error
}

func (w streamOpeningRecorder) FlushError() error {
	if !w.Flushed {
		w.changes.Notify()
	}
	w.Flush()
	return w.err
}

func TestStreamOpeningFlush(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"change during opening", nil, streamRetryHint + streamChangeMessage},
		{"disconnected on opening", io.ErrClosedPipe, streamRetryHint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				s := Server{Changes: NewBroadcaster()}
				rec := streamOpeningRecorder{httptest.NewRecorder(), s.Changes, tc.err}
				s.handleStream(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, apiPathStream, nil))
				if got := rec.Body.String(); got != tc.want {
					t.Errorf("stream = %q, want %q", got, tc.want)
				}
				if len(s.Changes.subs) != 0 {
					t.Error("closed stream retained its subscription")
				}
			})
		})
	}
}

func TestBroadcasterCoalescesPendingSignals(t *testing.T) {
	changes := NewBroadcaster()
	ch := changes.subscribe()
	defer changes.unsubscribe(ch)
	changes.Notify()
	changes.Notify() // second signal coalesces into the pending one
	select {
	case <-ch:
	default:
		t.Fatal("subscriber should have a pending signal")
	}
	select {
	case <-ch:
		t.Fatal("coalesced signals should deliver exactly once")
	default:
	}
}
