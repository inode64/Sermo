package process

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestReadExeDeletedDiagnostic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, target, exe, previous string
		ok                          bool
	}{
		{name: "current", target: testExe, exe: testExe, ok: true},
		{name: "deleted", target: testExe + " (deleted)", previous: testExe},
		{name: "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "exe")
			if tc.target != "" {
				if err := os.Symlink(tc.target, path); err != nil {
					t.Fatal(err)
				}
			}
			exe, ok, previous := readExeAt(path)
			if exe != tc.exe || ok != tc.ok || previous != tc.previous {
				t.Fatalf("exe=%q ok=%v previous=%q", exe, ok, previous)
			}
		})
	}
}

func TestOpenDeletedExecutablePinsUnlinkedFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                                string
		linked, noExec, otherNamespace, badLink, unreadable bool
		want                                                bool
	}{
		{name: "unlinked executable", want: true},
		{name: "literal suffix is not unlink", linked: true},
		{name: "permissions cleared after execution", noExec: true, want: true},
		{name: "cleared permissions do not prove unlink", noExec: true, linked: true},
		{name: "other namespace", otherNamespace: true},
		{name: "changed proc link", badLink: true},
		{name: "unreadable", unreadable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "executable")
			mode := os.FileMode(0o700)
			if err := os.WriteFile(path, []byte("fixture"), mode); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			if tc.noExec {
				if err := f.Chmod(0); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.linked {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			r := executableReader{
				open: func(string) (*os.File, error) {
					if tc.unreadable {
						return nil, os.ErrPermission
					}
					return f, nil
				},
				readlink: func(p string) (string, error) {
					if strings.HasSuffix(p, "ns/mnt") {
						if tc.otherNamespace && p != SelfPath("ns/mnt") {
							return "mnt:[2]", nil
						}
						return "mnt:[1]", nil
					}
					if tc.badLink {
						return "/other (deleted)", nil
					}
					return testExe + procDeletedSuffix, nil
				},
			}
			got, identity, err := r.openDeleted(100, testExe)
			if (err == nil) != tc.want {
				t.Fatalf("file=%v identity=%+v err=%v", got, identity, err)
			}
			if tc.want && (got != f || identity.Inode == 0) {
				t.Fatalf("unpinned identity: %+v", identity)
			}
			if !tc.want && !tc.otherNamespace && !tc.unreadable {
				if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
					t.Fatalf("failed verification left file open: %v", err)
				}
			}
		})
	}
}

// Unlinking is the last change the old inode gets, so its change time dates the
// replacement however many upgrades follow at the same path.
func TestExecutableReplacedIsTheUnlinkTime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path, held := filepath.Join(dir, "daemon"), filepath.Join(dir, "held")
	if err := os.WriteFile(path, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The second name stands for the kernel's reference to the running file.
	if err := os.Link(path, held); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(held)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("no file identity")
	}
	if got := executableReplaced(held); got == 0 || got != stat.Ctim.Nano() {
		t.Fatalf("replaced = %d, want the change time %d", got, stat.Ctim.Nano())
	}
	if got := executableReplaced(filepath.Join(dir, "exited")); got != 0 {
		t.Fatalf("replaced = %d for a process that is gone, want unknown", got)
	}
}
