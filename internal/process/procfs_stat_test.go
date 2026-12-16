package process

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The comm field is operator-controlled text in parentheses and may itself
// contain ") ", so the fields start after the last parenthesis.
func TestStatFieldsAtSplitsAfterTheLastParen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, stat string
		want       []string
		ok         bool
	}{
		{name: "plain", stat: "42 (sermod) S 1 42\n", want: []string{"S", "1", "42"}, ok: true},
		{name: "comm with parens", stat: "42 (a) Z 9 (b) R 1 42\n", want: []string{"R", "1", "42"}, ok: true},
		{name: "no paren", stat: "42 sermod S 1 42\n"},
		{name: "nothing after comm", stat: "42 (sermod)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "stat")
			if err := os.WriteFile(path, []byte(tc.stat), 0o600); err != nil {
				t.Fatal(err)
			}
			got, ok := statFieldsAt(path)
			if ok != tc.ok || !slices.Equal(got, tc.want) {
				t.Fatalf("statFieldsAt(%q) = %q, %v; want %q, %v", tc.stat, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestStatIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tty, start string
		wantTicks        uint64
		terminalOK       bool
	}{
		{"nested comm", "42", "9876543210 123", 9876543210, true},
		{"invalid tty", "bad", "123", 123, false},
		{"negative tty", "-1", "123", 123, false},
		{"missing start", "42", "", 0, false},
		{"invalid start", "42", "bad 123", 0, false},
		{"overflow", "42", "18446744073709551616", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stat := []byte("89 (a) Z 0 (b) S 1 2 3\t" + tc.tty + " 5 6 7 8 9 10 11 12 13 14 15 16 17 18  " + tc.start)
			parsed, valid := statIdentity(stat)
			if parsed.ticks != tc.wantTicks || valid != (tc.wantTicks != 0) {
				t.Fatalf("start ticks = %d, %v", parsed.ticks, valid)
			}
			device, terminal, ok := parseTerminalIdentity(stat)
			if ok != tc.terminalOK || ok && (device != 42 || terminal.ticks != tc.wantTicks) || !ok && (device != 0 || terminal.ticks != 0) {
				t.Fatalf("terminal identity = %d, %d, %v", device, terminal.ticks, ok)
			}
		})
	}
}

// A process the kernel is tearing down keeps a running state while it frees a
// large address space; only the PF_EXITING bit of the flags field says so.
func TestStatIdentityExitingFlag(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, flags string
		exiting     bool
		ok          bool
	}{
		{name: "running", flags: "4194560", ok: true},
		{name: "exiting", flags: "4194380", exiting: true, ok: true},
		{name: "invalid flags", flags: "bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stat := []byte("89 (a b) R 1 89 89 0 -1 " + tc.flags + " 0 0 0 0 1 2 0 0 20 0 1 0 1234 0")
			parsed, ok := statIdentity(stat)
			if ok != tc.ok || parsed.exiting != tc.exiting || ok && parsed.ticks != 1234 {
				t.Fatalf("statIdentity(%q) = %+v, %v; want exiting=%v", stat, parsed, ok, tc.exiting)
			}
		})
	}
}

func TestParseStatusRealIDs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, status string
		ppid         int
		uid, gid     uint32
		state        string
		ok           bool
	}{
		{"real IDs", "Name:\tworker\nState:\tS (sleeping)\nPPid:\t21\nUid:\t42 0 0 0\nGid:\t17 0 0 0\n", 21, 42, 17, "S", true},
		{"optional fields", "Uid: 0\nPPid: 0", 0, 0, 0, "", true},
		{"invalid group", "Gid: bad 5\nUid: 33\nPPid: 4\nState: Z (zombie)", 4, 33, 0, "Z", true},
		{"no real UID", "PPid: 1\nUid: bad 0 0", 1, 0, 0, "", false},
		{"overflow", "PPid: 1\nUid: 4294967296", 1, 0, 0, "", false},
		{"invalid parent", "PPid: 1 2\nUid: 9", 0, 9, 0, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ppid, uid, gid, state, ok := parseStatus([]byte(tc.status))
			if ppid != tc.ppid || uid != tc.uid || gid != tc.gid || state != tc.state || ok != tc.ok {
				t.Fatalf("status = %d, %d, %d, %q, %v", ppid, uid, gid, state, ok)
			}
		})
	}
}
