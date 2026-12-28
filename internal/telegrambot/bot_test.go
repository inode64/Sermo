package telegrambot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sermo/internal/telegramapi"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// fakeReporter returns canned data for command tests.
type fakeReporter struct {
	status   StatusReport
	services []ServiceLine
	watches  []WatchLine
	sla      []SLAWindow
	slaOK    bool
	events   []EventLine
	lastN    int
	err      error
}

func (f *fakeReporter) Status(context.Context) (StatusReport, error) { return f.status, f.err }
func (f *fakeReporter) Services(context.Context) ([]ServiceLine, error) {
	return f.services, f.err
}
func (f *fakeReporter) Watches(context.Context) ([]WatchLine, error) { return f.watches, f.err }
func (f *fakeReporter) SLA(_ context.Context, _ string) ([]SLAWindow, bool, error) {
	return f.sla, f.slaOK, f.err
}
func (f *fakeReporter) Events(_ context.Context, limit int) ([]EventLine, error) {
	f.lastN = limit
	return f.events, f.err
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestParseCommand(t *testing.T) {
	cases := []struct {
		in       string
		wantName string
		wantArgs []string
	}{
		{"/status", "/status", nil},
		{"  /Status  ", "/status", nil},
		{"/status@SermoBot", "/status", nil},
		{"/sla web", "/sla", []string{"web"}},
		{"status", "/status", nil},
		{"", "", nil},
		{"   ", "", nil},
	}
	for _, c := range cases {
		name, args := parseCommand(c.in)
		if name != c.wantName {
			t.Errorf("parseCommand(%q) name = %q, want %q", c.in, name, c.wantName)
		}
		if strings.Join(args, ",") != strings.Join(c.wantArgs, ",") {
			t.Errorf("parseCommand(%q) args = %v, want %v", c.in, args, c.wantArgs)
		}
	}
}

func TestDispatch(t *testing.T) {
	rep := &fakeReporter{
		status:   StatusReport{Host: "srv1", Services: 3, OK: 2, Failing: 1},
		services: []ServiceLine{{Name: "web", State: "running", Health: "ok", Monitored: true}},
		watches:  []WatchLine{{Name: "disk", Scope: "host", State: "ok", Monitored: true}},
		sla:      []SLAWindow{{Window: "day", Ratio: "99.9%"}},
		slaOK:    true,
		events:   []EventLine{{Time: "t", Kind: "firing", Message: "down"}},
	}
	b := &Bot{reporter: rep, log: discardLogger()}
	ctx := context.Background()

	cases := []struct {
		in      string
		wantSub string
	}{
		{"/status", "Sermo status — srv1"},
		{"/services", "web: running / ok"},
		{"/services web", "State: running"},
		{"/services ghost", `No service named "ghost"`},
		{"/watches", "disk (host): ok"},
		{"/sla web", "SLA — web"},
		{"/sla", "Usage: /sla <service>"},
		{"/events", "Recent events (1)"},
		{"/help", "read-only commands"},
		{"", "read-only commands"},
		{"/bogus", "Unknown command /bogus"},
		{"/status@SomeBot", "Sermo status"},
	}
	for _, c := range cases {
		got, err := b.dispatch(ctx, c.in)
		if err != nil {
			t.Fatalf("dispatch(%q): %v", c.in, err)
		}
		if !strings.Contains(got, c.wantSub) {
			t.Errorf("dispatch(%q) = %q, want substring %q", c.in, got, c.wantSub)
		}
	}
}

func TestDispatchEventsLimitCapped(t *testing.T) {
	rep := &fakeReporter{}
	b := &Bot{reporter: rep, log: discardLogger()}
	if _, err := b.dispatch(context.Background(), "/events 9999"); err != nil {
		t.Fatal(err)
	}
	if rep.lastN != EventsMaxLimit {
		t.Fatalf("events limit = %d, want cap %d", rep.lastN, EventsMaxLimit)
	}
}

func TestDispatchPropagatesReporterError(t *testing.T) {
	b := &Bot{reporter: &fakeReporter{err: errors.New("backend down")}, log: discardLogger()}
	if _, err := b.dispatch(context.Background(), "/status"); err == nil {
		t.Fatal("expected reporter error to propagate")
	}
}

func TestHandleUpdateAuthorization(t *testing.T) {
	var sends atomic.Int32
	var lastText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/"+telegramapi.MethodSendMessage) {
			sends.Add(1)
			var body struct {
				Text string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			lastText = body.Text
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	cfg := Config{Enabled: true, Token: "t", AllowedChats: []int64{42}}
	b := &Bot{reporter: &fakeReporter{status: StatusReport{Host: "h"}}, log: discardLogger()}
	cl := testClient(srv.URL, "t")
	ctx := context.Background()

	// Unauthorized chat: no reply is ever sent.
	b.handleUpdate(ctx, cfg, cl, update{UpdateID: 1, Message: &message{Chat: chat{ID: 99}, Text: "/status"}})
	if sends.Load() != 0 {
		t.Fatalf("unauthorized chat must not get a reply, got %d sends", sends.Load())
	}

	// Authorized chat: a reply is sent.
	b.handleUpdate(ctx, cfg, cl, update{UpdateID: 2, Message: &message{Chat: chat{ID: 42}, Text: "/status"}})
	if sends.Load() != 1 {
		t.Fatalf("authorized chat should get one reply, got %d sends", sends.Load())
	}
	if !strings.Contains(lastText, "Sermo status") {
		t.Fatalf("unexpected reply text: %q", lastText)
	}
}

// A reply goes to the topic of its command. In a group without topics the
// thread of a message is not one, and the API refuses a reply that names it.
func TestHandleUpdateRepliesInTheTopic(t *testing.T) {
	for _, tc := range []struct {
		name, thread string
		want         any
	}{
		{"topic", `"message_thread_id":7,"is_topic_message":true`, float64(7)},
		{"reply in a group without topics", `"message_thread_id":7`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&sent)
				_, _ = io.WriteString(w, `{"ok":true}`)
			}))
			defer srv.Close()
			var u update
			if err := json.Unmarshal([]byte(`{"update_id":1,"message":{"chat":{"id":42},"text":"/status",`+tc.thread+`}}`), &u); err != nil {
				t.Fatal(err)
			}
			b := &Bot{reporter: &fakeReporter{status: StatusReport{Host: "h"}}, log: discardLogger()}
			b.handleUpdate(t.Context(), Config{Enabled: true, Token: "t", AllowedChats: []int64{42}}, testClient(srv.URL, "t"), u)
			if sent["text"] == nil || sent[telegramapi.FieldThreadID] != tc.want {
				t.Fatalf("reply = %v, want thread %v", sent, tc.want)
			}
		})
	}
}

func TestHandleUpdateSplitsLongReply(t *testing.T) {
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if telegramapi.TextLength(body.Text) > telegramapi.MaxTextLength {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"ok":false,"description":"Bad Request: message is too long"}`)
			return
		}
		texts = append(texts, body.Text)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	services := make([]ServiceLine, 400)
	for i := range services {
		services[i] = ServiceLine{Name: fmt.Sprintf("service-with-a-long-name-%03d", i), State: "running"}
	}
	cfg := Config{Enabled: true, Token: "t", AllowedChats: []int64{42}}
	b := &Bot{reporter: &fakeReporter{services: services}, log: discardLogger()}
	b.handleUpdate(context.Background(), cfg, testClient(srv.URL, "t"), update{UpdateID: 1, Message: &message{Chat: chat{ID: 42}, Text: "/services"}})
	if len(texts) < 2 {
		t.Fatalf("a reply over the limit must arrive in several messages, got %d", len(texts))
	}
	joined := strings.Join(texts, "\n")
	if !strings.Contains(joined, "service-with-a-long-name-000") || !strings.Contains(joined, "service-with-a-long-name-399") {
		t.Fatal("split reply lost services")
	}
}

// fakeBotAPI is an in-memory Bot API: per token, a queue of updates that
// getUpdates serves from the requested offset, plus the replies sent. arrivals
// are queued only after the token's first getUpdates, so they model commands
// sent once the bot is polling.
type fakeBotAPI struct {
	mu       sync.Mutex
	queued   map[string][]update
	arrivals map[string][]update
	polled   map[string]bool
	replies  map[string][]string
	// outage is how many requests still fail before the API answers.
	outage atomic.Int32
}

// fakeBotAPIPageSize is getUpdates' default limit.
const fakeBotAPIPageSize = 100

func newFakeBotAPI() *fakeBotAPI {
	return &fakeBotAPI{queued: map[string][]update{}, arrivals: map[string][]update{}, polled: map[string]bool{}, replies: map[string][]string{}}
}

func (f *fakeBotAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/bot"), "/")
	token, method := parts[0], parts[1]
	if f.outage.Add(-1) >= 0 {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	switch method {
	case telegramapi.MethodGetUpdates:
		var body struct {
			Offset  int64 `json:"offset"`
			Timeout int   `json:"timeout"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := f.take(token, body.Offset)
		if len(out) == 0 && body.Timeout > 0 {
			// Long polling: an empty queue holds the request open.
			select {
			case <-time.After(time.Duration(body.Timeout) * time.Second):
			case <-r.Context().Done():
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": out})
	case telegramapi.MethodSendMessage:
		var body struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.replies[token] = append(f.replies[token], body.Text)
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"ok":true}`)
	}
}

// take answers one getUpdates with the Bot API's semantics: a negative offset
// returns the last -offset updates and forgets the earlier ones; otherwise at
// most one page of updates from the offset on.
func (f *fakeBotAPI) take(token string, offset int64) []update {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []update
	queued := f.queued[token]
	if offset < 0 {
		queued = queued[max(len(queued)+int(offset), 0):]
		f.queued[token] = queued
	}
	for _, u := range queued {
		if (offset < 0 || u.UpdateID >= offset) && len(out) < fakeBotAPIPageSize {
			out = append(out, u)
		}
	}
	if !f.polled[token] {
		f.polled[token] = true
		f.queued[token] = append(f.queued[token], f.arrivals[token]...)
	}
	return out
}

func (f *fakeBotAPI) repliesFor(token string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.replies[token]...)
}

func commandUpdate(id int64, text string) update {
	return update{UpdateID: id, Message: &message{Chat: chat{ID: 42}, Text: text}}
}

// setBotConfig swaps config and client together, pointing the client at the
// fake API (UpdateConfig would build one against the real endpoint).
func setBotConfig(b *Bot, cfg Config, srv *httptest.Server) {
	httpClient := srv.Client() // first: srv.URL is empty until then
	cl := testClient(srv.URL, cfg.Token)
	cl.http = httpClient
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cfg, b.client = cfg, cl
}

// startBot runs b against the fake API until the test ends. Call it inside a
// synctest bubble: polling and idling then take no real time.
func startBot(t *testing.T, api *fakeBotAPI, cfg Config) (b *Bot, srv *httptest.Server) {
	t.Helper()
	srv = httptest.NewTestServer(t, api)
	b = &Bot{reporter: &fakeReporter{status: StatusReport{Host: "h"}}, log: discardLogger()}
	setBotConfig(b, cfg, srv)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return b, srv
}

// requireStatusReply waits long enough for the bot to poll again and fails
// unless token was answered exactly once, with the status.
func requireStatusReply(t *testing.T, api *fakeBotAPI, token string) {
	t.Helper()
	synctest.Sleep(time.Minute)
	if replies := api.repliesFor(token); len(replies) != 1 || !strings.Contains(replies[0], "Sermo status") {
		t.Fatalf("replies = %q, want only the /status sent while the bot was polling", replies)
	}
}

func TestRunSkipsBacklogAfterTokenChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newFakeBotAPI()
		api.queued["a"] = []update{commandUpdate(100, "/help")}
		// The new bot's update ids are lower than the old bot's offset. Its backlog
		// (5) predates the switch; 6 is sent afterwards and must be answered.
		api.queued["b"] = []update{commandUpdate(5, "/help")}
		api.arrivals["b"] = []update{commandUpdate(6, "/status")}
		cfg := Config{Enabled: true, Token: "a", AllowedChats: []int64{42}, PollInterval: time.Second}
		b, srv := startBot(t, api, cfg)

		synctest.Wait()
		cfg.Token = "b"
		setBotConfig(b, cfg, srv)
		requireStatusReply(t, api, "b")
		if got := api.repliesFor("a"); len(got) != 0 {
			t.Fatalf("old backlog replayed: %q", got)
		}
	})
}

// A backlog longer than one getUpdates page is still skipped whole: commands
// queued before the bot started are never run, however many there are.
func TestRunSkipsBacklogLongerThanOnePage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newFakeBotAPI()
		for id := range int64(fakeBotAPIPageSize + 50) {
			api.queued["a"] = append(api.queued["a"], commandUpdate(id+1, "/help"))
		}
		api.arrivals["a"] = []update{commandUpdate(fakeBotAPIPageSize+51, "/status")}
		startBot(t, api, Config{Enabled: true, Token: "a", AllowedChats: []int64{42}, PollInterval: time.Second})
		requireStatusReply(t, api, "a")
	})
}

// The network is often not up yet when the daemon starts: a first call that
// fails must not let the commands queued before it through.
func TestRunSkipsBacklogAfterAFailedStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newFakeBotAPI()
		api.outage.Store(2)
		api.queued["a"] = []update{commandUpdate(7, "/help"), commandUpdate(8, "/help")}
		api.arrivals["a"] = []update{commandUpdate(9, "/status")}
		startBot(t, api, Config{Enabled: true, Token: "a", AllowedChats: []int64{42}, PollInterval: time.Second})
		requireStatusReply(t, api, "a")
	})
}

func TestRunSkipsBacklogWhenEnabledAfterStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newFakeBotAPI()
		api.queued["a"] = []update{commandUpdate(7, "/help")}
		api.arrivals["a"] = []update{commandUpdate(8, "/status")}
		cfg := Config{Enabled: false, Token: "a", AllowedChats: []int64{42}, PollInterval: time.Second}
		b, srv := startBot(t, api, cfg)

		synctest.Wait()
		cfg.Enabled = true
		setBotConfig(b, cfg, srv)
		requireStatusReply(t, api, "a")
	})
}
