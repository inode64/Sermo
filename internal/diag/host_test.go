package diag

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOSHostPathExists(t *testing.T) {
	h := OSHost{}
	present := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(present, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !h.PathExists(present) || h.PathExists(present+".missing") {
		t.Fatal("PathExists misreports")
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
