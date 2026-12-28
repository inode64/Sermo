package checks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"

	"sermo/internal/hostfs"
	"sermo/internal/severity"
)

// StorageStats is one filesystem's usage, computed from statfs. Beyond block space
// it carries inode accounting, so a watch can catch "disk full" by inode
// exhaustion (many tiny files) even when bytes are free. InodesTotal == 0 means
// the filesystem does not report inodes (e.g. btrfs); inode predicates then never
// fire instead of misreading 0/0.
type StorageStats struct {
	UsedPct    float64
	FreePct    float64
	UsedBytes  uint64
	FreeBytes  uint64
	TotalBytes uint64

	InodesUsedPct float64
	InodesFreePct float64
	InodesFree    uint64
	InodesTotal   uint64
}

// StorageUsageFunc reports usage for the filesystem containing path. Injected for
// tests; the default uses statfs.
type StorageUsageFunc func(path string) (StorageStats, error)

// storageCheck verifies a filesystem at path: optionally that it is mounted as
// expected, and that its space/inode predicates hold. OK=true
// means an alert condition: a mount problem OR a crossed threshold. Folding mount
// in here means a filesystem's mount and space are configured once, and a space
// check is never fooled by an unmounted path reading the parent filesystem.
type storageCheck struct {
	base
	path         string
	preds        []levelPred
	usage        StorageUsageFunc
	mount        mountCond
	mountSampler MountSamplerFunc
	deviceGone   mountDeviceGoneFunc
}

func (c storageCheck) Run(_ context.Context) Result {
	start := time.Now()
	data := map[string]any{DataKeyPath: c.path}

	mounts, mountErr := c.sampleMounts()

	// Mount verification takes precedence: a wrong/absent mount makes the space
	// numbers meaningless (statfs would report the parent filesystem).
	var info *Mount
	switch {
	case c.mount.active:
		if errors.Is(mountErr, errStatfsHung) {
			return c.hungMount(mountErr, data, start)
		}
		if mountErr != nil {
			data[DataKeyMountSampleError] = mountErr.Error()
			res := c.unavailableResult("mount "+c.path+": "+mountErr.Error(), start)
			res.Data = data
			return res
		}
		var reason string
		reason, info = c.mount.evaluate(mounts, c.path)
		storageMountData(data, info != nil, info)
		if reason != "" {
			if c.mount.expectMount {
				data[DataKeyMountFailure] = MountFailureMissing
			}
			return c.mountFailure(c.path+" "+reason, data, start)
		}
	case mountErr == nil:
		// The mount metadata is presentation data for the daemon-published
		// snapshot, and what tells a stale mount below. A usage-only check
		// remains independent of a failed mount-table read: it then grades the
		// space numbers as it always did.
		info = MountForPath(mounts, c.path)
		storageMountData(data, info != nil, info)
	default:
		data[DataKeyMountSampleError] = mountErr.Error()
	}

	// Before any statfs: a filesystem whose disk was pulled still answers it,
	// from the superblock the kernel holds, with numbers that mean nothing.
	if info != nil && mountStale(info, c.deviceGone) {
		data[DataKeyMountFailure] = MountFailureStale
		return c.mountFailure(fmt.Sprintf("%s is mounted from %s, a device the kernel no longer has", c.path, info.Device), data, start)
	}
	if info != nil && c.mount.access != "" && !slices.Contains(info.Options, c.mount.access) {
		data[DataKeyMountFailure] = MountFailureAccess
		return c.mountFailure(fmt.Sprintf("%s mount options %q lack required access mode %s", c.path, info.Options, c.mount.access), data, start)
	}
	if c.mount.active && len(c.preds) == 0 {
		if err := c.mountAnswers(); err != nil {
			return c.hungMount(err, data, start)
		}
		message := c.path + " mounted as expected"
		if !c.mount.expectMount {
			message = c.path + " not mounted as expected"
		}
		res := c.result(false, message, start)
		res.Data = data
		return res
	}

	st, err := boundedUsage(c.usageFunc(), c.path, c.timeout)
	if err != nil {
		if c.assertsMounted() && errors.Is(err, errStatfsHung) {
			return c.hungMount(err, data, start)
		}
		data[DataKeySampleError] = err.Error()
		res := c.unavailableResult(fmt.Sprintf("statfs %s: %v", c.path, err), start)
		if errors.Is(err, errStatfsHung) && len(c.preds) > 0 {
			// Like a missing mount, a hung one is an outage for whatever uses
			// it, not an advisory of the space ladder.
			res.Severity = severity.Max(res.Severity.Resolved(), severity.Error)
		}
		res.Data = data
		return res
	}
	values := map[string]float64{
		fieldUsedPct:   st.UsedPct,
		fieldFreePct:   st.FreePct,
		fieldUsedBytes: float64(st.UsedBytes),
		fieldFreeBytes: float64(st.FreeBytes),
	}
	// Inode fields are only comparable when the filesystem reports inodes; on a
	// 0-inode filesystem an inode predicate is "unknown" and so cannot hold (the
	// level check is an AND), which keeps it from misfiring.
	if st.InodesTotal > 0 {
		values[fieldInodesUsedPct] = st.InodesUsedPct
		values[fieldInodesFreePct] = st.InodesFreePct
		values[fieldInodesFree] = float64(st.InodesFree)
	}
	ok := levelPredsHold(c.preds, values)
	res := c.grade(c.result(ok, fmt.Sprintf("%s used %.1f%% free %.1f%% inodes %.1f%% used", c.path, st.UsedPct, st.FreePct, st.InodesUsedPct), start), values)
	data[DataKeyUsedPct] = st.UsedPct
	data[DataKeyFreePct] = st.FreePct
	data[DataKeyUsedBytes] = st.UsedBytes
	data[DataKeyFreeBytes] = st.FreeBytes
	data[DataKeyTotalBytes] = st.TotalBytes
	data[DataKeyInodesUsedPct] = st.InodesUsedPct
	data[DataKeyInodesFreePct] = st.InodesFreePct
	data[DataKeyInodesFree] = st.InodesFree
	data[DataKeyInodesTotal] = st.InodesTotal
	data[DataKeyValue] = firstPredValue(c.preds, values, st.UsedPct)
	res.Data = data
	return res
}

// Mount failures a storage check reports under DataKeyMountFailure. With
// `mounted: true` the path is missing, unresponsive or in the wrong access mode. With
// or without it, the filesystem at the path is still mounted from a block
// device that is gone.
const (
	MountFailureMissing = "missing"
	MountFailureAccess  = "access"
	MountFailureHung    = "hung"
	MountFailureStale   = "stale"
)

// mountFailure is the failing result of a mount assertion. A declared severity
// grades the space thresholds (the first rung of a used/free ladder): a wrong,
// absent or hung mount is never merely advisory. A mount-only check keeps its
// declaration.
func (c storageCheck) mountFailure(message string, data map[string]any, start time.Time) Result {
	res := c.result(true, message, start)
	if len(c.preds) > 0 {
		res = raiseSeverity(res, severity.Error)
	}
	res.Data = data
	return res
}

// An idle autofs mount leaves a trigger. A nested NFS export can disappear
// entirely until statfs crosses the export boundary. Only a fresh mount table
// can distinguish that export from a directory on the parent filesystem.
func (c storageCheck) sampleMounts() ([]Mount, error) {
	sampler := samplerOr(c.mountSampler, DefaultMounts)
	mounts, err := sampler()
	if err != nil || !c.assertsMounted() {
		return mounts, err
	}
	if at := MountAtPath(mounts, c.path); at == nil {
		parent := MountForPath(mounts, c.path)
		if parent == nil || (parent.FSType != "nfs" && parent.FSType != "nfs4") {
			return mounts, nil
		}
	} else if at.FSType != FSTypeAutofs {
		return mounts, nil
	}
	if err := c.mountAnswers(); err != nil {
		return mounts, err
	}
	return sampler()
}

// assertsMounted reports whether the check requires path to be a mount. Such
// a path is asserted to answer as well: a hung mount fails that assertion like
// a missing one, so the watch window grades it and then.remount can repair it,
// rather than it being a probe that could not observe.
func (c storageCheck) assertsMounted() bool {
	return c.mount.active && c.mount.expectMount
}

// Only a hung statfs proves the path does not answer. The mount table
// determines whether the expected filesystem is present.
func (c storageCheck) mountAnswers() error {
	if !c.mount.expectMount {
		return nil
	}
	if _, err := boundedUsage(c.usageFunc(), c.path, c.timeout); errors.Is(err, errStatfsHung) {
		return err
	}
	return nil
}

// usageFunc is the injected usage sampler, or statfs.
func (c storageCheck) usageFunc() StorageUsageFunc {
	if c.usage != nil {
		return c.usage
	}
	return statfsUsage
}

func (c storageCheck) hungMount(err error, data map[string]any, start time.Time) Result {
	data[DataKeyMountFailure] = MountFailureHung
	data[DataKeySampleError] = err.Error()
	return c.mountFailure(fmt.Sprintf("%s %v", c.path, err), data, start)
}

func storageMountData(data map[string]any, mounted bool, info *Mount) {
	data[DataKeyMounted] = mounted
	if info == nil {
		return
	}
	data[DataKeyFSType], data[DataKeyDevice] = info.FSType, info.Device
	data[DataKeyMountPoint] = info.MountPoint
	data[DataKeyOptions] = strings.Join(info.Options, ",")
}

// errStatfsHung marks a statfs that did not answer: the mount is hung.
var errStatfsHung = errors.New("hung mount")

// statfsInFlight holds the paths whose statfs has not returned yet. On a hard
// network mount whose server is gone, statfs blocks in the kernel and cannot be
// interrupted; the check reports it unavailable after its timeout, and later
// cycles fail fast instead of stacking another blocked call on the same mount.
var statfsInFlight = hostfs.NewInFlight[StorageStats]("statfs", errStatfsHung, 0)

// StatfsAnswers reports whether path answers statfs within timeout: nil when it
// does, an error wrapping the hung-mount cause when it does not. It shares the
// in-flight guard of the storage check's usage sample.
func StatfsAnswers(path string, timeout time.Duration) error {
	_, err := boundedUsage(statfsUsage, path, timeout)
	return err
}

// boundedUsage runs usage for path within timeout (unbounded when timeout is
// not positive).
func boundedUsage(usage StorageUsageFunc, path string, timeout time.Duration) (StorageStats, error) {
	return statfsInFlight.Do(path, timeout, func() (StorageStats, error) { return usage(path) }) //nolint:wrapcheck // usage's own error or errStatfsHung, which both already name the statfs
}

// statfsUsage is the default StorageUsageFunc backed by statfs(2).
func statfsUsage(path string) (StorageStats, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return StorageStats{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	return storageStatsFromStatfs(path, &s)
}

// storageStatsFromStatfs converts statfs(2) counters. The percentages use df's
// base, used/(used+available): blocks reserved for root are neither, so on a
// filesystem with a 5 % reserve a total-based used_pct tops out near 95 % while
// every unprivileged write already fails with ENOSPC. used_pct and free_pct
// therefore sum to 100 and match df's Use%; TotalBytes stays the raw size.
func storageStatsFromStatfs(path string, s *syscall.Statfs_t) (StorageStats, error) {
	// The block counts are in fragments. A FUSE server can report a fragment far
	// smaller than its preferred I/O size, which is what f_bsize holds.
	unit := cmp.Or(s.Frsize, s.Bsize)
	if unit <= 0 {
		return StorageStats{}, fmt.Errorf("statfs %q returned invalid block size %d", path, unit)
	}
	bsize := uint64(unit)
	total := s.Blocks * bsize
	free := s.Bavail * bsize // space available to unprivileged users
	used := total - s.Bfree*bsize
	var usedPct, freePct float64
	if base := used + free; base > 0 {
		usedPct = float64(used) / float64(base) * percentScale
		freePct = float64(free) / float64(base) * percentScale
	}

	// Inode accounting (f_files/f_ffree); 0 total means the filesystem does not
	// track inodes. Files/Ffree are already uint64 on every Linux GOARCH we target.
	inodesTotal := s.Files
	inodesFree := s.Ffree
	var inUsedPct, inFreePct float64
	if inodesTotal > 0 {
		inUsedPct = float64(inodesTotal-inodesFree) / float64(inodesTotal) * percentScale
		inFreePct = float64(inodesFree) / float64(inodesTotal) * percentScale
	}

	return StorageStats{
		UsedPct: usedPct, FreePct: freePct,
		UsedBytes: used, FreeBytes: free, TotalBytes: total,
		InodesUsedPct: inUsedPct, InodesFreePct: inFreePct,
		InodesFree: inodesFree, InodesTotal: inodesTotal,
	}, nil
}
