package diag

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOSHostPathExists(t *testing.T) {
	h := NewOSHost(time.Minute)
	present := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(present, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !h.PathExists(present) || h.PathExists(present+".missing") {
		t.Fatal("PathExists misreports")
	}
}

// Only the kernel saying so makes a path missing.
func TestOSHostPathThatCannotBeLookedUpIsNotMissing(t *testing.T) {
	h := NewOSHost(time.Minute)
	if !h.PathExists(filepath.Join(t.TempDir(), strings.Repeat("n", 4096))) {
		t.Error("a path whose lookup failed was reported missing")
	}

	// A stat blocked under a dead mount: the first caller gave up on it.
	hung := filepath.Join(t.TempDir(), "hung")
	release := make(chan struct{})
	defer close(release)
	_, _ = h.stats.Do(hung, time.Millisecond, func() (os.FileInfo, error) {
		<-release
		return nil, fs.ErrNotExist
	})
	if !h.PathExists(hung) {
		t.Error("a path whose lookup is blocked was reported missing")
	}
}

func TestOSHostInterfaceExists(t *testing.T) {
	h := OSHost{}
	// The loopback interface always exists on Linux.
	if !h.InterfaceExists("lo") {
		t.Skip("no lo interface on this host")
	}
	if h.InterfaceExists("sermo-definitely-missing0") {
		t.Fatal("nonexistent interface reported present")
	}
}

func TestOSHostIsMountPoint(t *testing.T) {
	h := OSHost{}
	for _, path := range []string{"/", "/proc/"} {
		if ok, err := h.IsMountPoint(path); err != nil || !ok {
			t.Fatalf("IsMountPoint(%q) = %t, %v; want a mount point", path, ok, err)
		}
	}
	if ok, err := h.IsMountPoint(t.TempDir()); err != nil || ok {
		t.Fatalf("IsMountPoint(temp dir) = %t, %v; want not a mount point", ok, err)
	}
}
