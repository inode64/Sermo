//go:build linux

package notify

import (
	"context"
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"

	"sermo/internal/strutil"
	"sermo/internal/utmp"
)

func TestTTYNotifierTargetsFilterUsersAndUnsafeLines(t *testing.T) {
	n := &ttyNotifier{typ: TypeTTY, users: strutil.Set([]string{"root"}), devRoot: "/dev"}
	got := n.targetTTYs([]utmp.Session{
		{User: "root", Line: "pts/0"},
		{User: "root", Line: "../pts/1"},
		{User: "fran", Line: "pts/2"},
		{User: "root", Line: "pts/0"},
	})
	if len(got) != 1 || got[0] != (ttyTarget{path: "/dev/pts/0", user: "root"}) {
		t.Fatalf("targetTTYs = %v, want [/dev/pts/0]", got)
	}
}

func TestNewTargetedTTYRequiresAndNormalizesUsers(t *testing.T) {
	notifier, err := NewTargetedTTY(" operator ", []string{" root ", "root", "", "fran"})
	if err != nil {
		t.Fatalf("NewTargetedTTY: %v", err)
	}
	n, ok := notifier.(*ttyNotifier)
	if !ok {
		t.Fatalf("NewTargetedTTY type = %T, want *ttyNotifier", notifier)
	}
	if n.Name() != "operator" || n.Type() != TypeTTY {
		t.Fatalf("NewTargetedTTY identity = %q/%q", n.Name(), n.Type())
	}
	got := n.targetTTYs([]utmp.Session{
		{User: "root", Line: "pts/0"},
		{User: "fran", Line: "pts/1"},
		{User: "other", Line: "pts/2"},
	})
	if len(got) != 2 || got[0] != (ttyTarget{path: "/dev/pts/0", user: "root"}) || got[1] != (ttyTarget{path: "/dev/pts/1", user: "fran"}) {
		t.Fatalf("targetTTYs = %v, want only configured users", got)
	}

	for _, tc := range []struct {
		name  string
		users []string
	}{
		{name: "", users: []string{"root"}},
		{name: "operator", users: nil},
		{name: "operator", users: []string{"", "  "}},
	} {
		if _, err := NewTargetedTTY(tc.name, tc.users); err == nil {
			t.Fatalf("NewTargetedTTY(%q, %v) error = nil", tc.name, tc.users)
		}
	}
}

func TestWallNotifierTargetsAllUsers(t *testing.T) {
	n, err := buildWall("wall", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	wn := n.(*ttyNotifier)
	got := wn.targetTTYs([]utmp.Session{
		{User: "root", Line: "pts/0"},
		{User: "fran", Line: "pts/1"},
	})
	// wall writes to every terminal, whoever owns it: no owner to confirm.
	if len(got) != 2 || got[0] != (ttyTarget{path: "/dev/pts/0"}) || got[1] != (ttyTarget{path: "/dev/pts/1"}) {
		t.Fatalf("wall targetTTYs = %v, want every active terminal", got)
	}
	if wn.Type() != "wall" {
		t.Fatalf("wall type = %q", wn.Type())
	}
}

func TestTTYNotifierSendToTargetsWritesEachTarget(t *testing.T) {
	var paths []string
	n := &ttyNotifier{
		name:    "tty",
		typ:     TypeTTY,
		devRoot: utmp.DevRoot,
		writeTTY: func(_ context.Context, target ttyTarget, payload []byte) error {
			paths = append(paths, target.path)
			if !strings.Contains(string(payload), "Subject") || strings.Contains(string(payload), "\x1b") {
				t.Fatalf("payload was not rendered/sanitized: %q", string(payload))
			}
			return nil
		},
		hostname: func() (string, error) { return "host\x1b[31m", nil },
		now:      func() time.Time { return time.Unix(0, 0).UTC() },
	}
	if err := n.sendToTargets(context.Background(), []ttyTarget{{path: "/dev/pts/0"}, {path: "/dev/tty1"}}, Message{Subject: "Subject"}); err != nil {
		t.Fatalf("sendToTargets error = %v", err)
	}
	if len(paths) != 2 || paths[0] != "/dev/pts/0" || paths[1] != "/dev/tty1" {
		t.Fatalf("write paths = %v", paths)
	}
}

func TestTTYPayloadSanitizesC1ControlSequences(t *testing.T) {
	// U+009B is the 8-bit CSI: xterm and other UTF-8 terminals act on it like
	// ESC [, so check output could recolour or rewrite the operator's screen.
	payload := string(ttyPayload(Message{Subject: "a\u009b31mred", Body: "b\u0085c\u009dd"}, "host", time.Unix(0, 0).UTC()))
	for _, r := range payload {
		if r >= 0x80 && r <= 0x9f {
			t.Fatalf("payload contains C1 control %U: %q", r, payload)
		}
	}
	if !strings.Contains(payload, "a?31mred") || !strings.Contains(payload, "b?c?d") {
		t.Fatalf("payload did not preserve sanitized text: %q", payload)
	}
	if got := string(ttyPayload(Message{Subject: "café ✓"}, "host", time.Unix(0, 0).UTC())); !strings.Contains(got, "café ✓") {
		t.Fatalf("printable non-ASCII text was altered: %q", got)
	}
}

func TestTTYPayloadSanitizesControlSequences(t *testing.T) {
	payload := string(ttyPayload(Message{Subject: "bad\x1bsubject", Body: "line\x00two"}, "host", time.Unix(0, 0).UTC()))
	if strings.Contains(payload, "\x1b") || strings.Contains(payload, "\x00") {
		t.Fatalf("payload contains unsafe control sequence: %q", payload)
	}
	if !strings.Contains(payload, "bad?subject") || !strings.Contains(payload, "line?two") {
		t.Fatalf("payload did not preserve sanitized text: %q", payload)
	}
}

func TestTerminalAcceptsMessagesHonoursMesg(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    uint32
		wantErr error
		wantOK  bool
	}{
		{name: "mesg y", mode: syscall.S_IFCHR | 0o620, wantOK: true},
		{name: "mesg n", mode: syscall.S_IFCHR | 0o600, wantErr: errTTYMessagesDisabled},
		{name: "regular file", mode: syscall.S_IFREG | 0o620},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := terminalAcceptsMessages(tc.mode)
			if tc.wantOK != (err == nil) || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("terminalAcceptsMessages(%o) = %v", tc.mode, err)
			}
		})
	}
}

func TestTTYNotifierSkipsTerminalsWithMessagesDisabled(t *testing.T) {
	disabled := map[string]bool{}
	n := &ttyNotifier{
		name: "wall", typ: TypeWall, devRoot: utmp.DevRoot,
		writeTTY: func(_ context.Context, target ttyTarget, _ []byte) error {
			if disabled[target.path] {
				return errTTYMessagesDisabled
			}
			return nil
		},
		hostname: func() (string, error) { return "host", nil },
		now:      func() time.Time { return time.Unix(0, 0).UTC() },
	}
	targets := []ttyTarget{{path: "/dev/pts/0"}, {path: "/dev/pts/1"}}

	disabled["/dev/pts/1"] = true
	if err := n.sendToTargets(context.Background(), targets, Message{Subject: "s"}); err != nil {
		t.Fatalf("a terminal with mesg n is skipped, not a failure: %v", err)
	}
	disabled["/dev/pts/0"] = true
	err := n.sendToTargets(context.Background(), targets, Message{Subject: "s"})
	if err == nil || !errors.Is(err, errTTYMessagesDisabled) || !strings.Contains(err.Error(), "reached no terminal") {
		t.Fatalf("every terminal refusing messages must be reported, got %v", err)
	}
}

func TestTerminalOwnedByRejectsReusedTerminal(t *testing.T) {
	names := map[uint32]string{0: "root", 1000: "fran"}
	nameOf := func(uid uint32) string { return names[uid] }
	for _, tc := range []struct {
		name    string
		uid     uint32
		user    string
		wantErr bool
	}{
		{name: "owner matches", uid: 0, user: "root"},
		// A stale root session whose pts now belongs to fran.
		{name: "reused by another user", uid: 1000, user: "root", wantErr: true},
		{name: "unknown owner", uid: 4242, user: "root"},
		{name: "no user filter (wall)", uid: 1000, user: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := terminalOwnedBy(tc.uid, tc.user, nameOf)
			if tc.wantErr != (err != nil) || (err != nil && !errors.Is(err, errTTYOtherOwner)) {
				t.Fatalf("terminalOwnedBy(%d, %q) = %v", tc.uid, tc.user, err)
			}
		})
	}
}

func TestTTYNotifierSkipsStaleSessionTerminal(t *testing.T) {
	n := &ttyNotifier{
		name: "tty", typ: TypeTTY, devRoot: utmp.DevRoot,
		writeTTY: func(_ context.Context, target ttyTarget, _ []byte) error {
			if target.path == "/dev/pts/1" {
				return errTTYOtherOwner
			}
			return nil
		},
		hostname: func() (string, error) { return "host", nil },
		now:      func() time.Time { return time.Unix(0, 0).UTC() },
	}
	if err := n.sendToTargets(context.Background(), []ttyTarget{{path: "/dev/pts/0", user: "root"}, {path: "/dev/pts/1", user: "root"}}, Message{Subject: "s"}); err != nil {
		t.Fatalf("a reused terminal is skipped, not a failure: %v", err)
	}
	if err := n.sendToTargets(context.Background(), []ttyTarget{{path: "/dev/pts/1", user: "root"}}, Message{Subject: "s"}); !errors.Is(err, errTTYOtherOwner) {
		t.Fatalf("no terminal reached must be reported, got %v", err)
	}
}

// A session whose terminal has no device must not turn a delivery the others
// received into a failure, nor pass for one when it is the only session.
func TestTTYNotifierSkipsMissingTerminal(t *testing.T) {
	dev := t.TempDir()
	n := newTTY("wall", TypeWall, nil)
	n.devRoot = dev
	n.writeTTY = func(ctx context.Context, target ttyTarget, payload []byte) error {
		if target.path == dev+"/pts/0" {
			return nil
		}
		return writeTTYLinux(ctx, target, payload)
	}
	live, display, stale := utmp.Session{User: "root", Line: "pts/0"}, utmp.Session{User: "fran", Line: ":0"}, utmp.Session{User: "root", Line: "pts/7"}
	if err := n.sendToTargets(t.Context(), n.targetTTYs([]utmp.Session{live, display, stale}), Message{Subject: "s"}); err != nil {
		t.Fatalf("a terminal without a device is skipped, not a failure: %v", err)
	}
	if err := n.sendToTargets(t.Context(), n.targetTTYs([]utmp.Session{display, stale}), Message{Subject: "s"}); err == nil || errors.Is(err, ErrPartialDelivery) {
		t.Fatalf("no terminal reached must be reported as a failure, got %v", err)
	}
}

func TestTTYNotifierPartialFailureReportsError(t *testing.T) {
	n := &ttyNotifier{
		name:    "tty",
		typ:     TypeTTY,
		devRoot: utmp.DevRoot,
		writeTTY: func(_ context.Context, target ttyTarget, _ []byte) error {
			if target.path == "/dev/pts/1" {
				return errors.New("denied")
			}
			return nil
		},
		hostname: func() (string, error) { return "host", nil },
		now:      func() time.Time { return time.Unix(0, 0).UTC() },
	}
	targets := n.targetTTYs([]utmp.Session{{User: "root", Line: "pts/0"}, {User: "root", Line: "pts/1"}})
	if len(targets) != 2 {
		t.Fatalf("targets = %v", targets)
	}
	err := n.sendToTargets(context.Background(), targets, Message{Subject: "s"})
	if !errors.Is(err, ErrPartialDelivery) || !strings.Contains(err.Error(), "delivered to 1 terminal") {
		t.Fatalf("partial failure error = %v", err)
	}
}
