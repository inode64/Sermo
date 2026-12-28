package utmp

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func record(typ uint16, pid int32, line, user, host string) []byte {
	rec := make([]byte, recordSize(runtime.GOARCH))
	binary.NativeEndian.PutUint16(rec[:2], typ)
	binary.NativeEndian.PutUint32(rec[pidOffset:pidOffset+pidSize], uint32(pid))
	copy(rec[lineOffset:lineOffset+lineSize], line)
	copy(rec[userOffset:userOffset+userSize], user)
	copy(rec[hostOffset:hostOffset+hostSize], host)
	return rec
}

func TestParseKeepsOnlyUserProcesses(t *testing.T) {
	data := append(record(userProcess, 4242, "pts/0", "root", "192.0.2.10"), record(2, 1, "tty1", "login", "")...)
	data = append(data, record(userProcess, 4343, "pts/1", "fran", "")...)

	got := parse(data, recordSize(runtime.GOARCH))
	if len(got) != 2 {
		t.Fatalf("parse returned %d sessions: %+v", len(got), got)
	}
	if got[0] != (Session{PID: 4242, User: "root", Line: "pts/0", Host: "192.0.2.10"}) || got[1] != (Session{PID: 4343, User: "fran", Line: "pts/1"}) {
		t.Fatalf("parse = %+v", got)
	}
}

// glibc's struct utmp is 400 bytes on arm64 and 384 on x86-64. With the wrong
// one, only the first login of the file is read in place.
func TestParseFollowsTheRecordSizeOfTheArchitecture(t *testing.T) {
	for arch, size := range map[string]int{"amd64": 384, "arm64": 400} {
		t.Run(arch, func(t *testing.T) {
			var data []byte
			for _, user := range []string{"alice", "bob"} {
				login := make([]byte, size)
				copy(login, record(userProcess, 42, "pts/0", user, "")[:hostOffset+hostSize])
				data = append(data, login...)
			}
			got := parse(data, recordSize(arch))
			if len(got) != 2 || got[0].User != "alice" || got[1].User != "bob" {
				t.Fatalf("parse = %+v, want alice and bob", got)
			}
		})
	}
}

func TestDefaultPaths(t *testing.T) {
	got := DefaultPaths()
	if len(got) != 2 || got[0] != utmpRunPath || got[1] != utmpLegacyRunPath {
		t.Fatalf("DefaultPaths() = %v, want [%s %s]", got, utmpRunPath, utmpLegacyRunPath)
	}
	got[0] = "mutated"
	if DefaultPaths()[0] != utmpRunPath {
		t.Fatal("DefaultPaths returned a shared backing array")
	}
}

func TestSessionsFromFallsBackAndReads(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "absent")
	present := filepath.Join(dir, "utmp")
	data := append(record(userProcess, 42, "pts/0", "fran", "192.0.2.10"), record(userProcess, 43, "pts/1", "fran", "192.0.2.11")...)
	if err := os.WriteFile(present, data, 0o644); err != nil {
		t.Fatal(err)
	}

	sessions, err := SessionsFrom([]string{missing, present})
	if err != nil {
		t.Fatalf("SessionsFrom: %v", err)
	}
	if distinctUsers(sessions) != 1 {
		t.Fatalf("sessions = %+v, want one distinct user", sessions)
	}

	if _, err := SessionsFrom([]string{missing}); err == nil {
		t.Fatal("SessionsFrom with no readable file must error")
	}
}

// A killed sshd leaves its login record. Neither its terminal nor its process
// exists, so nobody is logged in; a record of a live process still counts.
func TestDistinctUserCountDropsStaleRecords(t *testing.T) {
	const absentPID, absentLine = 1 << 30, "pts/99999"
	path := filepath.Join(t.TempDir(), "utmp")
	data := append(record(userProcess, absentPID, absentLine, "alice", "192.0.2.10"),
		record(userProcess, int32(os.Getpid()), absentLine, "bob", "192.0.2.11")...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	orig := defaultPaths
	defaultPaths = []string{path}
	t.Cleanup(func() { defaultPaths = orig })

	if got, err := DistinctUserCount(); err != nil || got != 1 {
		t.Fatalf("DistinctUserCount() = %d, %v; want only the live login", got, err)
	}
}

func TestSessionsReadsDefaultPaths(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "absent")
	present := filepath.Join(dir, "utmp")
	data := record(userProcess, 42, "pts/0", "fran", "192.0.2.10")
	if err := os.WriteFile(present, data, 0o644); err != nil {
		t.Fatal(err)
	}

	orig := defaultPaths
	defaultPaths = []string{missing, present}
	t.Cleanup(func() { defaultPaths = orig })

	got, err := SessionsFrom(nil)
	if err != nil {
		t.Fatalf("SessionsFrom(nil): %v", err)
	}
	if distinctUsers(got) != 1 {
		t.Fatalf("SessionsFrom(nil) = %+v, want one distinct user", got)
	}
}
