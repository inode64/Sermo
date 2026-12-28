package notify

import (
	"context"
	"slices"
	"strings"
	"testing"
)

type typedTestNotifier struct {
	name string
	typ  string
}

func (n typedTestNotifier) Name() string                      { return n.name }
func (n typedTestNotifier) Type() string                      { return n.typ }
func (typedTestNotifier) Send(context.Context, Message) error { return nil }

// assertBuildWebhookNotifier checks webhook validation at the public registry
// boundary, then verifies a valid entry reaches its transport constructor.
func assertBuildWebhookNotifier(t *testing.T, typ, name, goodWebhook, badWebhook string) {
	t.Helper()
	good, warnings := Build(map[string]any{name: map[string]any{KeyType: typ, KeyWebhook: goodWebhook}})
	if len(warnings) != 0 {
		t.Fatalf("valid %s warnings = %v", typ, warnings)
	}
	if good[name].Type() != typ || good[name].Name() != name {
		t.Fatalf("unexpected %s: %+v", typ, good[name])
	}
	for _, entry := range []map[string]any{
		{KeyType: typ},                         // no webhook
		{KeyType: typ, KeyWebhook: badWebhook}, // not an http(s) URL
	} {
		notifiers, warnings := Build(map[string]any{"n": entry})
		if len(notifiers) != 0 || len(warnings) == 0 {
			t.Fatalf("invalid %v: notifiers=%v warnings=%v", entry, notifiers, warnings)
		}
	}
}

// capturingPost returns a post func that asserts the label equals wantLabel and
// records the posted url and payload into the given pointers.
func capturingPost(t *testing.T, wantLabel string, url *string, payload *[]byte) func(context.Context, string, string, map[string]string, []byte) error {
	t.Helper()
	return func(_ context.Context, label, gotURL string, _ map[string]string, gotPayload []byte) error {
		t.Helper()
		if label != wantLabel {
			t.Fatalf("label = %q, want %q", label, wantLabel)
		}
		*url, *payload = gotURL, gotPayload
		return nil
	}
}

func TestTestMessage(t *testing.T) {
	msg := TestMessage()
	if msg.Subject != TestSubject || msg.Fields[TestField] != "true" || msg.Body == "" {
		t.Fatalf("TestMessage() = %+v", msg)
	}
}

func TestBuildRegistry(t *testing.T) {
	notifiers, warns := Build(map[string]any{
		"ops-email": map[string]any{
			"type": "email", "dsn": "smtp://localhost:25", "from": "sermo@x", "to": []any{"ops@x"},
		},
		"bad-type":  map[string]any{"type": "carrier-pigeon"},
		"not-a-map": "nope",
		"broken":    map[string]any{"type": "email"}, // missing dsn/from/to
	})
	if _, ok := notifiers["ops-email"]; !ok {
		t.Fatalf("ops-email should build, got %v", notifiers)
	}
	if len(notifiers) != 1 {
		t.Fatalf("only the valid notifier should build, got %d", len(notifiers))
	}
	if len(warns) != 3 {
		t.Fatalf("expected 3 warnings (bad-type, not-a-map, broken), got %v", warns)
	}
}

func TestBuildEmptyIsNoop(t *testing.T) {
	notifiers, warns := Build(nil)
	if len(notifiers) != 0 || len(warns) != 0 {
		t.Fatalf("empty config should yield nothing: %v %v", notifiers, warns)
	}
}

func TestPreferWallSuppressesOnlyTTY(t *testing.T) {
	email := typedTestNotifier{name: "email", typ: TypeEmail}
	tty := typedTestNotifier{name: "tty", typ: TypeTTY}
	wall := typedTestNotifier{name: "wall", typ: TypeWall}

	withoutWall := []Notifier{tty, email}
	if got := PreferWall(withoutWall); !slices.EqualFunc(got, withoutWall, func(a, b Notifier) bool { return a.Name() == b.Name() }) {
		t.Fatalf("PreferWall without wall = %v, want original delivery set", got)
	}
	got := PreferWall([]Notifier{tty, email, wall, tty})
	if len(got) != 2 || got[0].Name() != "email" || got[1].Name() != "wall" {
		t.Fatalf("PreferWall = %v, want email and wall in input order", got)
	}
}

func TestBuildSkipsDisabledNotifier(t *testing.T) {
	notifiers, warns := Build(map[string]any{
		"ops-email": map[string]any{
			"enabled": false,
		},
	})
	if len(warns) != 0 {
		t.Fatalf("disabled notifier should not warn, got %v", warns)
	}
	if len(notifiers) != 0 {
		t.Fatalf("disabled notifier should not be built, got %v", notifiers)
	}
}

func TestBuildCanSkipTemplates(t *testing.T) {
	raw := map[string]any{
		"ops-email": map[string]any{
			"type": "email", "dsn": "smtp://localhost:25", "from": "sermo@x", "to": []any{"ops@x"}, "template": "default-alert",
		},
	}
	if notifiers, warns := Build(raw); len(notifiers) != 0 || len(warns) == 0 {
		t.Fatalf("template without dir should warn and skip: notifiers=%v warns=%v", notifiers, warns)
	}
	notifiers, warns := Build(raw, WithoutTemplates())
	if len(warns) != 0 {
		t.Fatalf("WithoutTemplates should ignore template warnings, got %v", warns)
	}
	if _, ok := notifiers["ops-email"]; !ok {
		t.Fatalf("ops-email should build when templates are disabled: %v", notifiers)
	}
}

func TestSupportedTypes(t *testing.T) {
	got := supportedTypes()
	want := []string{TypeEmail, TypeGotify, TypeNtfy, TypeSlack, TypeTeams, TypeTelegram, TypeTTY, TypeWall}
	if !slices.Equal(got, want) {
		t.Fatalf("supportedTypes = %v, want %v", got, want)
	}
}

func TestValidateEntryUsesTransportRegistry(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		entry   map[string]any
		wantSub string
	}{
		{"valid email", map[string]any{KeyType: TypeEmail, KeyDSN: "smtp://mail", KeyFrom: "sermo@example.com", KeyTo: "ops@example.com"}, ""},
		{"missing type", map[string]any{}, "type is required"},
		{"unknown type", map[string]any{KeyType: "pigeon"}, `type "pigeon" is not supported`},
		{"email recipients", map[string]any{KeyType: TypeEmail, KeyDSN: "smtp://mail", KeyFrom: "sermo@example.com"}, "to must list at least one address"},
		{"email with display names", map[string]any{KeyType: TypeEmail, KeyDSN: "smtp://mail", KeyFrom: "Sermo <sermo@example.com>", KeyTo: []any{"Ops <ops@example.com>", "root@localhost"}}, ""},
		{"email sender", map[string]any{KeyType: TypeEmail, KeyDSN: "smtp://mail", KeyFrom: "sermo", KeyTo: "ops@example.com"}, `from: failed to parse mail address "sermo"`},
		{"email recipient address", map[string]any{KeyType: TypeEmail, KeyDSN: "smtp://mail", KeyFrom: "sermo@example.com", KeyTo: []any{"ops@example.com", "a@example.com, b@example.com"}}, `to: failed to parse mail address "a@example.com, b@example.com"`},
		{"gotify token", map[string]any{KeyType: TypeGotify, KeyWebhook: "https://push.example"}, "token is required for a gotify notifier"},
		{"telegram parse mode", map[string]any{KeyType: TypeTelegram, KeyToken: "token", KeyChatID: "1", KeyParseMode: "rtf"}, "parse_mode must be one of"},
		{"tty users", map[string]any{KeyType: TypeTTY, KeyUsers: []any{"root", 7}}, "users must be a string or list of strings"},
		{"tty empty users", map[string]any{KeyType: TypeTTY, KeyUsers: []any{"", " "}}, "users must name at least one user"},
		{"wall users", map[string]any{KeyType: TypeWall, KeyUsers: "root"}, "users is not supported for a wall notifier"},
	}
	for _, test := range tests {
		issues := ValidateEntry(test.entry)
		if test.wantSub == "" {
			if len(issues) != 0 {
				t.Errorf("%s: issues = %v", test.name, issues)
			}
			continue
		}
		var messages []string
		for _, issue := range issues {
			messages = append(messages, issue.Field+issue.Suffix)
		}
		if !strings.Contains(strings.Join(messages, "\n"), test.wantSub) {
			t.Errorf("%s: issues = %v, want %q", test.name, issues, test.wantSub)
		}
	}
}

func TestBuildRejectsTransportValidationIssue(t *testing.T) {
	t.Parallel()
	notifiers, warnings := Build(map[string]any{
		"unsafe-wall": map[string]any{KeyType: TypeWall, KeyUsers: "root"},
	})
	if len(notifiers) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "users is not supported") {
		t.Fatalf("Build() = %v, %v", notifiers, warnings)
	}
}

func TestBuildLocalRegistry(t *testing.T) {
	for _, typ := range []string{"tty", "wall"} {
		t.Run(typ, func(t *testing.T) {
			notifiers, warns := Build(map[string]any{typ: map[string]any{"type": typ}})
			if _, ok := notifiers[typ]; !ok || len(warns) != 0 {
				t.Fatalf("%s notifier should build cleanly: %v %v", typ, notifiers, warns)
			}
		})
	}
}

func TestBuildSlackRegistry(t *testing.T) {
	notifiers, warns := Build(map[string]any{
		"team-slack": map[string]any{"type": "slack", "webhook": "https://hooks.slack.com/services/x"},
	})
	if _, ok := notifiers["team-slack"]; !ok || len(warns) != 0 {
		t.Fatalf("slack notifier should build cleanly: %v %v", notifiers, warns)
	}
}
