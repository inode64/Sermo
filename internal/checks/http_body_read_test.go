package checks

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPRejectsTruncatedResponseBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("ready"))
	}))
	defer srv.Close()
	result := runHTTP(t, srv, map[string]any{
		"url":         srv.URL,
		"expect_body": map[string]any{"op": "contains", "value": "ready"},
	})
	if !result.Unavailable || !strings.Contains(result.Message, "read response body") {
		t.Fatalf("truncated response = %+v, want unavailable", result)
	}
}

// A JSON document cut at the read limit is not one the check can judge, while a
// text assertion still reads what fits.
func TestHTTPResponseOverTheReadLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ready","pad":"` + strings.Repeat("x", maxHTTPBody) + `"}`))
	}))
	defer srv.Close()

	result := runHTTP(t, srv, map[string]any{"url": srv.URL, "expect_json": map[string]any{"status": "ready"}})
	if !result.Unavailable || !strings.Contains(result.Message, "larger than 1 MiB") {
		t.Fatalf("expect_json = %+v, want unavailable because of the size", result)
	}
	contains := map[string]any{"op": "contains", "value": "ready"}
	if result := runHTTP(t, srv, map[string]any{"url": srv.URL, "expect_body": contains}); !result.OK {
		t.Fatalf("expect_body = %+v, want the text of the first MiB to match", result)
	}
}
