package diag

import (
	"fmt"

	"sermo/internal/checks"
	"sermo/internal/hostfs"
)

// OSHost implements Host against the real machine: the filesystem, the network
// interfaces and /proc/mounts.
type OSHost struct{}

// PathExists reports whether path exists on the host filesystem.
func (OSHost) PathExists(path string) bool {
	_, err := hostfs.StatTarget(path)
	return err == nil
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
