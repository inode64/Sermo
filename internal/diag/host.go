package diag

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"sermo/internal/checks"
	"sermo/internal/hostfs"
)

// OSHost implements Host against the real machine: the filesystem, the network
// interfaces and /proc/mounts.
type OSHost struct {
	stats   *hostfs.InFlight[os.FileInfo]
	timeout time.Duration
}

// NewOSHost returns the real host, each of its path lookups bounded by timeout.
// Keep one for lookups that repeat: it does not stack a second stat on a path
// whose first is still blocked.
func NewOSHost(timeout time.Duration) OSHost {
	return OSHost{stats: hostfs.NewInFlight[os.FileInfo]("stat", hostfs.ErrHung, 0), timeout: timeout}
}

// PathExists reports whether path exists on the host filesystem. A stat that
// fails for another reason, or hangs under a dead network mount, does not prove
// it missing, so the answer is then yes.
func (h OSHost) PathExists(path string) bool {
	_, err := h.stats.Do(path, h.timeout, func() (os.FileInfo, error) { return hostfs.StatTarget(path) })
	return !errors.Is(err, fs.ErrNotExist)
}

// InterfaceExists reports whether a network interface with the given name exists.
func (OSHost) InterfaceExists(name string) bool {
	return checks.InterfaceExists(name)
}

// IsMountPoint reports whether path is a mount point by the storage check's
// own rule (checks.MountAtPath), so the diagnostic and the check agree on a
// trailing slash or an autofs trigger. A mount table read failure is returned,
// never read as "not mounted".
func (OSHost) IsMountPoint(path string) (bool, error) {
	table, err := checks.DefaultMounts()
	if err != nil {
		return false, fmt.Errorf("read the mount table: %w", err)
	}
	return checks.MountAtPath(table, path) != nil, nil
}
