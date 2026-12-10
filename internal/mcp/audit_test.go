package mcp

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeEntry is one path of a fake filesystem.
type fakeEntry struct {
	target string
	mode   fs.FileMode
	uid    uint32
}

type fakeInfo struct {
	entry fakeEntry
	name  string
}

func (i fakeInfo) Name() string      { return i.name }
func (fakeInfo) Size() int64         { return 0 }
func (i fakeInfo) Mode() fs.FileMode { return i.entry.mode }
func (fakeInfo) ModTime() time.Time  { return time.Time{} }
func (i fakeInfo) IsDir() bool       { return i.entry.mode.IsDir() }
func (i fakeInfo) Sys() any          { return &syscall.Stat_t{Uid: i.entry.uid} }

func fakeChecker(entries map[string]fakeEntry) pathChecker {
	return pathChecker{
		lstat: func(path string) (fs.FileInfo, error) {
			entry, ok := entries[path]
			if !ok {
				return nil, fs.ErrNotExist
			}
			return fakeInfo{entry: entry, name: filepath.Base(path)}, nil
		},
		readlink: func(path string) (string, error) { return entries[path].target, nil },
	}
}

// rootTree is a root-owned /etc/sermo/sermo.yml and /usr/bin/sermoctl.
func rootTree() map[string]fakeEntry {
	dir := fakeEntry{mode: fs.ModeDir | 0o755}
	return map[string]fakeEntry{
		"/":                     dir,
		"/etc":                  dir,
		"/etc/sermo":            dir,
		"/etc/sermo/sermo.yml":  {mode: 0o640},
		"/usr":                  dir,
		"/usr/bin":              dir,
		"/usr/bin/sermoctl":     {mode: 0o755},
		"/home":                 dir,
		"/home/ops":             {mode: fs.ModeDir | 0o755, uid: 1000},
		"/home/ops/sermo.yml":   {mode: 0o644},
		"/srv":                  dir,
		"/srv/shared":           {mode: fs.ModeDir | 0o777},
		"/srv/shared/sermo.yml": {mode: 0o644},
	}
}

func TestTrustedPathAcceptsARootOwnedTree(t *testing.T) {
	tree := rootTree()
	tree["/etc/sermo/current.yml"] = fakeEntry{mode: fs.ModeSymlink | 0o777, target: "sermo.yml"}
	tree["/usr/local"] = fakeEntry{mode: fs.ModeDir | 0o755}
	tree["/usr/local/bin"] = fakeEntry{mode: fs.ModeSymlink | 0o777, target: "../bin"}
	for _, path := range []string{"/etc/sermo/sermo.yml", "/usr/bin/sermoctl", "/etc/sermo/current.yml", "/usr/local/bin/sermoctl"} {
		if err := fakeChecker(tree).trusted(path); err != nil {
			t.Errorf("trusted(%s) = %v", path, err)
		}
	}
}

// Whoever can write a directory on the way, or the one a symlink leads to, can
// swap the file root reads.
func TestTrustedPathRefusesWhatAnotherAccountCanChange(t *testing.T) {
	for _, tc := range []struct {
		change func(map[string]fakeEntry)
		name   string
		path   string
		want   string
	}{
		{name: "file owned by another account", path: "/etc/sermo/sermo.yml", want: "/etc/sermo/sermo.yml must be owned by root",
			change: func(tree map[string]fakeEntry) { tree["/etc/sermo/sermo.yml"] = fakeEntry{mode: 0o640, uid: 1000} }},
		{name: "group-writable file", path: "/etc/sermo/sermo.yml", want: "/etc/sermo/sermo.yml must be owned by root",
			change: func(tree map[string]fakeEntry) { tree["/etc/sermo/sermo.yml"] = fakeEntry{mode: 0o660} }},
		{name: "world-writable directory", path: "/etc/sermo/sermo.yml", want: "/etc/sermo must be owned by root",
			change: func(tree map[string]fakeEntry) { tree["/etc/sermo"] = fakeEntry{mode: fs.ModeDir | 0o777} }},
		{name: "world-writable root", path: "/usr/bin/sermoctl", want: "/ must be owned by root",
			change: func(tree map[string]fakeEntry) { tree["/"] = fakeEntry{mode: fs.ModeDir | 0o777} }},
		{name: "symlink owned by another account", path: "/etc/sermo/sermo.yml", want: "/etc/sermo must be owned by root",
			change: func(tree map[string]fakeEntry) {
				tree["/etc/sermo"] = fakeEntry{mode: fs.ModeSymlink | 0o777, target: "/srv/sermo", uid: 1000}
			}},
		{name: "root symlink to a directory another account owns", path: "/etc/sermo/sermo.yml", want: "/home/ops must be owned by root",
			change: func(tree map[string]fakeEntry) {
				tree["/etc/sermo"] = fakeEntry{mode: fs.ModeSymlink | 0o777, target: "/home/ops"}
			}},
		{name: "relative symlink to a world-writable directory", path: "/etc/sermo/sermo.yml", want: "/srv/shared must be owned by root",
			change: func(tree map[string]fakeEntry) {
				tree["/etc/sermo"] = fakeEntry{mode: fs.ModeSymlink | 0o777, target: "../srv/shared"}
			}},
		{name: "symlink before a target's ..", path: "/etc/sermo/sermo.yml", want: "/home/ops must be owned by root",
			change: func(tree map[string]fakeEntry) {
				tree["/opt"] = fakeEntry{mode: fs.ModeDir | 0o755}
				tree["/opt/real"] = fakeEntry{mode: fs.ModeDir | 0o755}
				tree["/opt/real/sermo.yml"] = fakeEntry{mode: 0o640}
				tree["/opt/link"] = fakeEntry{mode: fs.ModeSymlink | 0o777, target: "/home/ops/sub"}
				tree["/etc/sermo"] = fakeEntry{mode: fs.ModeSymlink | 0o777, target: "/opt/link/../real"}
			}},
		{name: "symlink loop", path: "/etc/sermo/sermo.yml", want: "too many symlinks",
			change: func(tree map[string]fakeEntry) {
				tree["/etc/sermo"] = fakeEntry{mode: fs.ModeSymlink | 0o777, target: "/etc/sermo"}
			}},
		{name: "missing file", path: "/etc/sermo/missing.yml", want: "check /etc/sermo/missing.yml", change: func(map[string]fakeEntry) {}},
		{name: "relative path", path: "etc/sermo/sermo.yml", want: "not an absolute path", change: func(map[string]fakeEntry) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := rootTree()
			tc.change(tree)
			err := fakeChecker(tree).trusted(tc.path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("trusted(%s) = %v, want %q", tc.path, err, tc.want)
			}
		})
	}
}

// The real filesystem reader refuses a file this test created: the test does
// not run as root, or its temporary directory is shared.
func TestTrustedPathReadsTheHostFilesystem(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sermo.yml")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := TrustedPath(path); !errors.Is(err, errUntrusted) {
		t.Errorf("TrustedPath(%s) = %v, want %v", path, err, errUntrusted)
	}
}
