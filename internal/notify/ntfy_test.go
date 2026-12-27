package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"sermo/internal/httpx"
)

func TestBuildNtfyRequiresWebhook(t *testing.T) {
	assertBuildWebhookNotifier(t, "ntfy", "push",
		"https://ntfy.sh/sermo-alerts", "ntfy.sh/sermo-alerts")
}

func TestBuildNtfyRequiresTopic(t *testing.T) {
	for _, webhook := range []string{"https://ntfy.sh", "https://ntfy.sh/"} {
		notifiers, warnings := Build(map[string]any{"push": map[string]any{KeyType: TypeNtfy, KeyWebhook: webhook}})
		if len(notifiers) != 0 || len(warnings) == 0 {
			t.Fatalf("webhook %q: notifiers=%v warnings=%v", webhook, notifiers, warnings)
		}
	}
}

func TestNtfySubpathInstallKeepsPrefix(t *testing.T) {
	base, topic, err := parseNtfyWebhook("https://host.example.net/ntfy/sermo-alerts")
	if err != nil {
		t.Fatal(err)
	}
	if base != "https://host.example.net/ntfy" || topic != "sermo-alerts" {
		t.Fatalf("subpath parse = base %q topic %q, want the /ntfy prefix kept", base, topic)
	}
}

func TestNtfySendPublishesTopicJSON(t *testing.T) {
	var gotURL string
	var gotHeaders map[string]string
	var gotPayload []byte
	n, err := buildNtfy("push", map[string]any{
		"type": "ntfy", "webhook": "https://ntfy.example.net/sermo-alerts", "token": "tk_secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	wn := n.(*webhookNotifier)
	wn.post = func(_ context.Context, label, url string, headers map[string]string, payload []byte) error {
		if label != TypeNtfy {
			t.Fatalf("label = %q, want ntfy", label)
		}
		gotURL, gotHeaders, gotPayload = url, headers, payload
		return nil
	}
	if err := n.Send(context.Background(), Message{Subject: "[sermo] storage-root: 95% used", Body: "SERMO_PATH=/"}); err != nil {
		t.Fatal(err)
	}
	// Publishing goes to the server root with the topic in the JSON body.
	if gotURL != "https://ntfy.example.net" {
		t.Fatalf("posted to %q, want the server root", gotURL)
	}
	if gotHeaders[httpx.HeaderAuthorization] != "Bearer tk_secret" {
		t.Fatalf("authorization header = %q", gotHeaders[httpx.HeaderAuthorization])
	}
	var body struct {
		Topic   string `json:"topic"`
		Title   string `json:"title"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(gotPayload, &body); err != nil {
		t.Fatalf("payload not JSON: %v (%s)", err, gotPayload)
	}
	if body.Topic != "sermo-alerts" || body.Title != "[sermo] storage-root: 95% used" || body.Message != "SERMO_PATH=/" {
		t.Fatalf("unexpected ntfy body: %+v", body)
	}
}

func TestNtfySubjectOnlyTravelsAsMessage(t *testing.T) {
	var body map[string]any
	if err := json.Unmarshal(ntfyPayload("alerts", Message{Subject: "recovered"}), &body); err != nil {
		t.Fatal(err)
	}
	if body["message"] != "recovered" {
		t.Fatalf("message = %q, want the subject", body["message"])
	}
	if _, hasTitle := body["title"]; hasTitle {
		t.Fatalf("subject-only notification should omit the title: %v", body)
	}
}

func TestNtfyTruncatesMessageOverTheSizeLimit(t *testing.T) {
	// ntfy turns a message over 4096 bytes into an attachment, or rejects it
	// when attachments are disabled; the alert text must stay inline.
	var body map[string]any
	long := "SERMO_OUTPUT=" + strings.Repeat("é", ntfyMessageLimit)
	if err := json.Unmarshal(ntfyPayload("alerts", Message{Subject: "[sermo] x", Body: long}), &body); err != nil {
		t.Fatal(err)
	}
	got, _ := body["message"].(string)
	if len(got) > ntfyMessageLimit || !utf8.ValidString(got) || !strings.HasPrefix(got, "SERMO_OUTPUT=é") || !strings.HasSuffix(got, truncatedMarker) {
		t.Fatalf("message = %d bytes (valid UTF-8 %v)", len(got), utf8.ValidString(got))
	}
	short := Message{Subject: "s", Body: strings.Repeat("x", ntfyMessageLimit)}
	if err := json.Unmarshal(ntfyPayload("alerts", short), &body); err != nil {
		t.Fatal(err)
	}
	if body["message"] != short.Body {
		t.Fatal("a message at the limit must stay unchanged")
	}
}

// A server behind Basic auth, or one that takes its credentials in ?auth=, is
// configured in the URL: both must reach the publish request.
func TestNtfyWebhookKeepsCredentialsInTheURL(t *testing.T) {
	var gotAuth, gotQuery, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		gotAuth, gotQuery, gotPath = r.Header.Get(httpx.HeaderAuthorization), r.URL.RawQuery, r.URL.Path
	}))
	defer srv.Close()
	webhook := strings.Replace(srv.URL, "http://", "http://bot:pw@", 1) + "/ntfy/alerts?auth=QmVhcmVy"

	for _, tc := range []struct{ name, token, wantAuth string }{
		{name: "userinfo", wantAuth: "Basic Ym90OnB3"},
		{name: "token wins", token: "tk_secret", wantAuth: "Bearer tk_secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, err := buildNtfy("push", map[string]any{KeyType: TypeNtfy, KeyWebhook: webhook, KeyToken: tc.token})
			if err != nil {
				t.Fatal(err)
			}
			if err := n.Send(t.Context(), Message{Subject: "recovered"}); err != nil {
				t.Fatal(err)
			}
			if gotAuth != tc.wantAuth || gotQuery != "auth=QmVhcmVy" || gotPath != "/ntfy" {
				t.Fatalf("authorization = %q, query = %q, path = %q", gotAuth, gotQuery, gotPath)
			}
		})
	}
}
