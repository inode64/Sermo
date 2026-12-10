package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/syslog"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"sermo/internal/hostfs"
)

const (
	auditTag = "sermo-mcp"
	// auditTimeout bounds one write to a syslog socket that stopped reading.
	auditTimeout = 5 * time.Second
	// maxSymlinkHops bounds the symlinks TrustedPath follows.
	maxSymlinkHops = 40
	// groupOrOtherWrite is the permission that lets an account other than
	// root change a file or directory.
	groupOrOtherWrite fs.FileMode = 0o022
)

var errUntrusted = errors.New("must be owned by root and not writable by group or others")

// SyslogAuditor opens the authpriv log a privileged helper records each tool
// call to, as uid (the sudo caller), client, event, tool and exit code. The
// arguments and output stay out of the log.
func SyslogAuditor(uid string) (Auditor, func(), error) {
	writer, err := syslog.New(syslog.LOG_AUTHPRIV|syslog.LOG_INFO, auditTag)
	if err != nil {
		return nil, nil, fmt.Errorf("open the authpriv log: %w", err)
	}
	audit := func(ctx context.Context, event, client, tool string, exit int) error {
		ctx, cancel := context.WithTimeout(ctx, auditTimeout)
		defer cancel()
		return waitIO(ctx, func() error {
			line := fmt.Sprintf("uid=%s client=%s event=%s tool=%s exit=%d", cmp.Or(uid, "-"), cmp.Or(client, "-"), event, tool, exit)
			if _, err := writer.Write([]byte(line)); err != nil {
				return fmt.Errorf("write the authpriv log: %w", err)
			}
			return nil
		})
	}
	return audit, func() { _ = writer.Close() }, nil
}

// TrustedPath checks that no account but root can change path or what it
// resolves to: "/" and every entry the path walks through, symlinks and the
// directories they lead to included, are owned by root, and none but a
// symlink is writable by group or others.
func TrustedPath(path string) error {
	return pathChecker{lstat: hostfs.Lstat, readlink: hostfs.Readlink}.trusted(path)
}

// pathChecker reads the filesystem through lstat and readlink, which tests
// replace.
type pathChecker struct {
	lstat    func(string) (fs.FileInfo, error)
	readlink func(string) (string, error)
}

func (c pathChecker) trusted(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s: not an absolute path", path)
	}
	pending := filepath.Clean(path)
	for range maxSymlinkHops {
		next, err := c.walk(pending)
		if err != nil || next == "" {
			return err
		}
		pending = next
	}
	return fmt.Errorf("%s: too many symlinks", path)
}

// walk checks path from "/" one entry at a time, as the kernel resolves it.
// At the first symlink it returns the path with that link replaced by its
// target, to walk again; "" when every entry is checked.
func (c pathChecker) walk(path string) (string, error) {
	current := "/"
	if _, err := c.checkEntry(current); err != nil {
		return "", err
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		next := filepath.Join(current, part)
		symlink, err := c.checkEntry(next)
		if err != nil {
			return "", err
		}
		if symlink {
			target, err := c.readlink(next)
			if err != nil {
				return "", fmt.Errorf("check %s: %w", next, err)
			}
			// current holds no symlink, so a relative target and its ".."
			// resolve lexically from it.
			if !filepath.IsAbs(target) {
				target = filepath.Join(current, target)
			}
			return filepath.Join(append([]string{target}, parts[i+1:]...)...), nil
		}
		current = next
	}
	return "", nil
}

// checkEntry checks one entry and reports whether it is a symlink.
func (c pathChecker) checkEntry(path string) (bool, error) {
	info, err := c.lstat(path)
	if err != nil {
		return false, fmt.Errorf("check %s: %w", path, err)
	}
	symlink := info.Mode()&fs.ModeSymlink != 0
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 || (!symlink && info.Mode().Perm()&groupOrOtherWrite != 0) {
		return false, fmt.Errorf("%s %w", path, errUntrusted)
	}
	return symlink, nil
}
