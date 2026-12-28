// Package utmp reads the system login-accounting database (utmp) to enumerate
// active terminal sessions and logged-in users, using native Go (no `who`/`w`
// process). It is shared by the tty/wall notifiers and the `users` check so the
// binary record parsing lives in one place.
package utmp

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"time"

	"sermo/internal/hostfs"
)

// DevRoot is the canonical Linux device root used to resolve terminal lines.
const DevRoot = "/dev"

// Session is one active login session: its leader PID, user, terminal line (for
// example "pts/0" or "tty1") and remote host recorded by login accounting.
// Host is empty for local sessions.
type Session struct {
	PID  int
	User string
	Line string
	Host string
}

// Terminal is the kernel identity and last input time of a login terminal.
type Terminal struct {
	Device     uint64
	AccessedAt time.Time
}

// distinctUsers counts the unique, non-empty user names across sessions. It is
// platform-independent (the slice already comes from SessionsFrom).
func distinctUsers(sessions []Session) int {
	users := make(map[string]struct{}, len(sessions))
	for _, s := range sessions {
		if s.User != "" {
			users[s.User] = struct{}{}
		}
	}
	return len(users)
}

// Stale reports a record a forced exit left behind: a killed sshd never clears
// its own. Both the terminal and the recorded process must be proven absent, so
// one that cannot be read still counts as a login.
func (s Session) Stale(terminal func(line string) (Terminal, error), readFile func(path string) ([]byte, error)) bool {
	if s.PID <= 1 {
		return false
	}
	if _, err := terminal(s.Line); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	_, err := readFile("/proc/" + strconv.Itoa(s.PID) + "/stat")
	return errors.Is(err, os.ErrNotExist)
}

// DistinctUserCount reports the number of distinct users with an active login
// session in the system utmp database.
func DistinctUserCount() (int, error) {
	sessions, err := SessionsFrom(nil)
	if err != nil {
		return 0, err
	}
	terminal := func(line string) (Terminal, error) { return TerminalInfo(DevRoot, line) }
	return distinctUsers(slices.DeleteFunc(sessions, func(s Session) bool { return s.Stale(terminal, hostfs.ReadFile) })), nil
}

// DefaultPaths returns the usual utmp locations in lookup order. The returned
// slice is a copy; off Linux it is nil.
func DefaultPaths() []string {
	return slices.Clone(defaultPaths)
}
