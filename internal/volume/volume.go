// Package volume grows an LVM-backed filesystem natively in Go, shelling out
// only to the LVM and filesystem tools that have no native Go API (lvs, vgs,
// lvextend, resize2fs, xfs_growfs, btrfs). The orchestration — resolving a path
// to its mount and logical volume, checking the volume group's (or thin pool's)
// free space, capping the request and sequencing extend-then-grow — is all Go.
//
// Scope: LVM logical volumes with an ext2/3/4, xfs or btrfs filesystem. Non-LVM
// devices and other layouts (DRBD, plain partitions) are rejected rather than
// half-handled.
package volume

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"sermo/internal/checks"
	"sermo/internal/execx"
	"sermo/internal/mounts"
	"sermo/internal/output"
)

// DefaultCommandTimeout bounds each LVM/filesystem command the expander runs.
const DefaultCommandTimeout = 30 * time.Second

const (
	volumeNumericBaseDecimal = 10
	volumeNumericBits64      = 64
)

const (
	cmdBtrfs     = "btrfs"
	cmdLVExtend  = "lvextend"
	cmdLVS       = "lvs"
	cmdResize2FS = "resize2fs"
	cmdVGS       = "vgs"
	cmdXFSGrowFS = "xfs_growfs"

	btrfsSubcommandFilesystem = "filesystem"
	btrfsSubcommandResize     = "resize"
	btrfsResizeMax            = "max"

	lvmFlagNoHeadings = "--noheadings"
	lvmFlagOutput     = "-o"
	lvmFlagSeparator  = "--separator"
	lvmFlagSelect     = "--select"
	lvmFlagUnits      = "--units"
	lvmFlagNoSuffix   = "--nosuffix"
	lvmLVFields       = "vg_name,lv_name"
	lvmVGFreeField    = "vg_free"
	lvmCSVSeparator   = ","
	// lv_layout is itself comma-separated ("thin,sparse"), so these queries
	// use a separator LVM names and numbers never contain.
	lvmFieldSeparator     = "|"
	lvmLayoutFields       = "lv_layout,pool_lv"
	lvmLayoutThin         = "thin"
	lvmPoolFields         = "lv_size,data_percent"
	percentFull           = 100.0
	lvmByteUnit           = "b"
	devPathPrefix         = "/dev/"
	lvmLVPathFormat       = devPathPrefix + "%s/%s"
	lvExtendSizeArgFormat = "-L+%db"
	lvmSectorBytes        = 512
)

// Target is a resolved expansion target: the containing mounted filesystem and
// the LVM logical volume backing it.
type Target struct {
	Mountpoint string
	FSType     string
	VG         string
	LV         string
}

// Result describes a completed expansion.
type Result struct {
	VG        string
	LV        string
	GrewBytes int64
}

// Expander runs LVM/filesystem expansion through an injected command runner.
type Expander struct {
	Runner  execx.Runner
	Mounts  checks.MountSamplerFunc // nil -> /proc/mounts
	Timeout time.Duration           // per command; 0 -> DefaultCommandTimeout
	// FSSize reports a mounted filesystem's total size in bytes; nil uses
	// statfs(2). Injected for tests.
	FSSize func(mountpoint string) (int64, error)
}

func (e Expander) timeout() time.Duration {
	if e.Timeout > 0 {
		return e.Timeout
	}
	return DefaultCommandTimeout
}

func commandFailure(prefix string, err error, res execx.Result, timeout time.Duration) error {
	msg := execx.OperatorFailureOr(err, res, timeout, err.Error())
	if cause := output.FailureCause(res.Stdout, res.Stderr); cause != "" {
		msg += ": " + cause
	}
	return fmt.Errorf("%s: %s", prefix, msg)
}

func (e Expander) mountTable() ([]checks.Mount, error) {
	if e.Mounts != nil {
		return e.Mounts()
	}
	return procMounts()
}

// Resolve maps path to the filesystem at its containing mount point and the LVM
// logical volume backing that mount. The mount lookup is native (/proc/mounts);
// the device→VG/LV mapping uses `lvs` (LVM has no Go API). A device that is not
// an LVM logical volume is an error.
func (e Expander) Resolve(ctx context.Context, path string) (Target, error) {
	mountTable, err := e.mountTable()
	if err != nil {
		return Target{}, fmt.Errorf("read mounts: %w", err)
	}
	m := checks.MountForPath(mountTable, path)
	if m == nil {
		return Target{}, fmt.Errorf("no mounted filesystem contains %q", path)
	}
	t := Target{Mountpoint: m.MountPoint, FSType: m.FSType}

	args := []string{lvmFlagNoHeadings, lvmFlagOutput, lvmLVFields, lvmFlagSeparator, lvmCSVSeparator}
	if number, dm := strings.CutPrefix(m.Device, devPathPrefix+"dm-"); dm {
		// lvs treats /dev/dm-N as a volume group name. The two mount
		// tables can change between reads, so require matching minors.
		major, minor, _ := strings.Cut(m.DeviceID, ":")
		maj, majorErr := strconv.ParseUint(major, volumeNumericBaseDecimal, 32)
		minorID, minorErr := strconv.ParseUint(minor, volumeNumericBaseDecimal, 32)
		if majorErr != nil || minorErr != nil || minor != number {
			return Target{}, fmt.Errorf("cannot verify mount device %s against device number %q", m.Device, m.DeviceID)
		}
		args = append(args, lvmFlagSelect, fmt.Sprintf("lv_kernel_major=%d && lv_kernel_minor=%d", maj, minorID))
	} else {
		args = append(args, m.Device)
	}
	to := e.timeout()
	res, err := execx.Run(ctx, e.Runner, to, cmdLVS, args...)
	if err != nil {
		return Target{}, commandFailure(fmt.Sprintf("%q is not an LVM volume (%s %s)", path, cmdLVS, m.Device), err, res, to)
	}
	vg, lv, ok := strings.Cut(strings.TrimSpace(res.Stdout), lvmCSVSeparator)
	if !ok || strings.TrimSpace(vg) == "" || strings.TrimSpace(lv) == "" || strings.ContainsAny(lv, ",\n") {
		return Target{}, fmt.Errorf("expected one LVM volume for %q (%s)", path, m.Device)
	}
	t.VG, t.LV = strings.TrimSpace(vg), strings.TrimSpace(lv)
	return t, nil
}

// ExpandPath resolves path to its LVM-backed filesystem and grows it by up to
// by bytes (see Resolve and Expand). It is the one-call entry point the watch
// action uses.
func (e Expander) ExpandPath(ctx context.Context, path string, by int64) (Result, error) {
	t, err := e.Resolve(ctx, path)
	if err != nil {
		return Result{}, err
	}
	return e.Expand(ctx, t, by)
}

// Expand grows the logical volume backing t by up to by bytes, then grows the
// filesystem to fill it. The request is capped to the space that can back it
// (like a manual operator would): the volume group's free space, or for a thin
// LV its thin pool's free data space, since a thin LV grows virtually and never
// draws on vg_free. No free space is an error. Only ext2/3/4, xfs and btrfs
// filesystems are grown.
//
// An earlier expansion whose lvextend succeeded but whose filesystem grow
// failed leaves the LV larger than the filesystem. Expand first grows the
// filesystem into that space; when that recovers capacity it stops there, and
// when the grow fails it stops too, so a retry never extends the LV again on
// top of space the filesystem could not use.
func (e Expander) Expand(ctx context.Context, t Target, by int64) (Result, error) {
	if !growableFS(t.FSType) {
		return Result{}, fmt.Errorf("unsupported filesystem %q for %s", t.FSType, t.Mountpoint)
	}
	if by <= 0 {
		// Config validation already requires a positive expand.by, but Expand is
		// exported: guard so a zero/negative request never reaches lvextend as a
		// no-op or malformed `-L+<n>b` argument.
		return Result{}, fmt.Errorf("expand size must be positive, got %d bytes for %s", by, t.Mountpoint)
	}
	if grew, err := e.growPendingFS(ctx, t); err != nil || grew > 0 {
		return Result{VG: t.VG, LV: t.LV, GrewBytes: grew}, err
	}
	free, err := e.backingFreeBytes(ctx, t)
	if err != nil {
		return Result{}, err
	}
	grow := min(by,
		// use all that is available, as the operator script does
		free)
	// lvextend rejects a byte size that is not a whole number of sectors, and a
	// thin pool's free space or a fractional `by` rarely is one.
	grow -= grow % lvmSectorBytes
	if grow <= 0 {
		return Result{}, fmt.Errorf("expand size of %d bytes for %s is below one %d-byte sector", min(by, free), t.Mountpoint, lvmSectorBytes)
	}

	lv := fmt.Sprintf(lvmLVPathFormat, t.VG, t.LV)
	to := e.timeout()
	res, err := execx.Run(ctx, e.Runner, to, cmdLVExtend, fmt.Sprintf(lvExtendSizeArgFormat, grow), lv)
	if err != nil {
		return Result{}, commandFailure(cmdLVExtend+" "+lv, err, res, to)
	}
	if err := e.growFS(ctx, t); err != nil {
		return Result{}, fmt.Errorf("%s was already extended by %s: %w", lv, checks.HumanizeSignedBytes(grow), err)
	}
	return Result{VG: t.VG, LV: t.LV, GrewBytes: grow}, nil
}

// Filesystem types Expand can grow.
const (
	fsExt2  = "ext2"
	fsExt3  = "ext3"
	fsExt4  = "ext4"
	fsXFS   = "xfs"
	fsBtrfs = "btrfs"
)

// growableFS reports whether Expand can grow a filesystem of this type.
func growableFS(fstype string) bool {
	switch fstype {
	case fsExt2, fsExt3, fsExt4, fsXFS, fsBtrfs:
		return true
	default:
		return false
	}
}

// growFS grows the filesystem onto the newly extended volume. ext* resize by
// device; xfs and btrfs resize by mount point.
func (e Expander) growFS(ctx context.Context, t Target) error {
	lv := fmt.Sprintf(lvmLVPathFormat, t.VG, t.LV)
	to := e.timeout()
	var (
		res execx.Result
		err error
	)
	switch t.FSType {
	case fsExt2, fsExt3, fsExt4:
		res, err = execx.Run(ctx, e.Runner, to, cmdResize2FS, lv)
		// resize2fs opens stderr with its version, which would pass for the reason.
		if banner, rest, ok := strings.Cut(res.Stderr, "\n"); ok && strings.HasPrefix(banner, cmdResize2FS+" ") {
			res.Stderr = rest
		}
	case fsXFS:
		res, err = execx.Run(ctx, e.Runner, to, cmdXFSGrowFS, t.Mountpoint)
	case fsBtrfs:
		res, err = execx.Run(ctx, e.Runner, to, cmdBtrfs, btrfsSubcommandFilesystem, btrfsSubcommandResize, btrfsResizeMax, t.Mountpoint)
	}
	if err != nil {
		return commandFailure(fmt.Sprintf("grow %s filesystem on %s", t.FSType, t.Mountpoint), err, res, to)
	}
	return nil
}

// growPendingFS grows the filesystem into any LV space it does not use yet and
// reports how many bytes of capacity that recovered. The grow tools are no-ops
// when the filesystem already fills its device.
func (e Expander) growPendingFS(ctx context.Context, t Target) (int64, error) {
	before, err := e.fsSize(t.Mountpoint)
	if err != nil {
		return 0, err
	}
	if err := e.growFS(ctx, t); err != nil {
		return 0, fmt.Errorf("refusing to extend %s/%s: %w", t.VG, t.LV, err)
	}
	after, err := e.fsSize(t.Mountpoint)
	if err != nil {
		return 0, err
	}
	return max(after-before, 0), nil
}

func (e Expander) fsSize(mountpoint string) (int64, error) {
	if e.FSSize != nil {
		return e.FSSize(mountpoint)
	}
	var s unix.Statfs_t
	if err := unix.Statfs(mountpoint, &s); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", mountpoint, err)
	}
	if s.Bsize <= 0 {
		return 0, fmt.Errorf("statfs %s: invalid block size %d", mountpoint, s.Bsize)
	}
	bsize := uint64(s.Bsize)
	total := s.Blocks * bsize
	if s.Blocks > math.MaxInt64/bsize || total > math.MaxInt64 {
		return 0, fmt.Errorf("statfs %s: size of %d blocks overflows", mountpoint, s.Blocks)
	}
	return int64(total), nil
}

// backingFreeBytes reports the space that can back an extension of t: the thin
// pool's free data space for a thin LV, the volume group's free space
// otherwise.
func (e Expander) backingFreeBytes(ctx context.Context, t Target) (int64, error) {
	lv := t.VG + "/" + t.LV
	to := e.timeout()
	res, err := execx.Run(ctx, e.Runner, to, cmdLVS, lvmFlagNoHeadings, lvmFlagOutput, lvmLayoutFields, lvmFlagSeparator, lvmFieldSeparator, lv)
	if err != nil {
		return 0, commandFailure(cmdLVS+" "+lv, err, res, to)
	}
	layout, pool, _ := strings.Cut(strings.TrimSpace(res.Stdout), lvmFieldSeparator)
	if !slices.Contains(strings.Split(strings.TrimSpace(layout), lvmCSVSeparator), lvmLayoutThin) {
		free, err := e.vgFreeBytes(ctx, t.VG)
		if err == nil && free <= 0 {
			err = fmt.Errorf("no free space in volume group %q to expand %s", t.VG, t.Mountpoint)
		}
		return free, err
	}
	pool = strings.TrimSpace(pool)
	if pool == "" {
		return 0, fmt.Errorf("thin LV %s reports no thin pool", lv)
	}
	free, err := e.thinPoolFreeBytes(ctx, t.VG, pool)
	if err == nil && free <= 0 {
		err = fmt.Errorf("no free data space in thin pool %s/%s to expand %s", t.VG, pool, t.Mountpoint)
	}
	return free, err
}

// thinPoolFreeBytes reports the unallocated data space of a thin pool. Growing
// a thin LV beyond it over-commits the pool, which turns I/O errors or a
// read-only filesystem into the failure mode when the pool fills.
func (e Expander) thinPoolFreeBytes(ctx context.Context, vg, pool string) (int64, error) {
	lv := vg + "/" + pool
	to := e.timeout()
	res, err := execx.Run(ctx, e.Runner, to, cmdLVS, lvmFlagNoHeadings, lvmFlagOutput, lvmPoolFields, lvmFlagSeparator, lvmFieldSeparator, lvmFlagUnits, lvmByteUnit, lvmFlagNoSuffix, lv)
	if err != nil {
		return 0, commandFailure(cmdLVS+" "+lv, err, res, to)
	}
	sizeText, percentText, ok := strings.Cut(strings.TrimSpace(res.Stdout), lvmFieldSeparator)
	if !ok {
		return 0, fmt.Errorf("parse thin pool %s: unexpected output %q", lv, res.Stdout)
	}
	size, err := parseInt(sizeText)
	if err != nil {
		return 0, fmt.Errorf("parse thin pool %s size: %w", lv, err)
	}
	// data_percent follows the numeric locale; accept a decimal comma.
	used, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(percentText), ",", "."), volumeNumericBits64)
	if err != nil || used < 0 || used > percentFull {
		return 0, fmt.Errorf("parse thin pool %s data_percent %q", lv, percentText)
	}
	return int64(float64(size) * (percentFull - used) / percentFull), nil
}

// vgFreeBytes reports the free space of volume group vg in bytes.
func (e Expander) vgFreeBytes(ctx context.Context, vg string) (int64, error) {
	to := e.timeout()
	res, err := execx.Run(ctx, e.Runner, to, cmdVGS, lvmFlagNoHeadings, lvmFlagOutput, lvmVGFreeField, lvmFlagUnits, lvmByteUnit, lvmFlagNoSuffix, vg)
	if err != nil {
		return 0, commandFailure(cmdVGS+" "+vg, err, res, to)
	}
	free, err := parseInt(res.Stdout)
	if err != nil {
		return 0, fmt.Errorf("parse vg_free for %q: %w", vg, err)
	}
	return free, nil
}

// List returns real storage mounts, skipping pseudo filesystems (tmpfs, proc,
// sysfs, cgroup, ...), autofs placeholders and duplicate mount points. It is
// the candidate list the volume wizard offers. source is injectable for tests;
// nil reads /proc/mounts.
func List(source checks.MountSamplerFunc) ([]checks.Mount, error) {
	if source == nil {
		source = procMounts
	}
	all, err := source()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []checks.Mount
	for _, m := range all {
		if !isStorageMount(m) || seen[m.MountPoint] {
			continue
		}
		seen[m.MountPoint] = true
		out = append(out, m)
	}
	return pruneNestedSameDeviceMounts(out), nil
}

// isStorageMount reports whether a mount table entry is a real storage
// filesystem candidate for generated storage watches.
func isStorageMount(m checks.Mount) bool {
	if m.MountPoint == "" || m.FSType == "" {
		return false
	}
	if pseudoFilesystem(m.FSType) {
		return false
	}
	if strings.HasPrefix(m.Device, devPathPrefix) {
		return true
	}
	return storageFilesystem(m.FSType)
}

func pseudoFilesystem(fstype string) bool {
	switch fstype {
	case "autofs", "binfmt_misc", "bpf", "cgroup", "cgroup2", "configfs",
		"debugfs", "devpts", "devtmpfs", "efivarfs", "fusectl", "hugetlbfs",
		"mqueue", "nsfs", "proc", "pstore", "ramfs", "rpc_pipefs",
		"securityfs", "sysfs", "tracefs", "tmpfs":
		return true
	default:
		return false
	}
}

// storageFilesystem reports whether a filesystem type backs real storage even
// though its device is not under /dev — network and pooled filesystems, plus any
// fuse.* mount. isStorageMount takes the /dev shortcut first, so device-backed
// types (ext4, xfs, btrfs, …) deliberately do not appear here.
//
// Lustre is deliberately absent: the config generator never emitted a watch for
// it, so listing it here only produced a runtime watch no generated
// configuration matched. Both sides now agree that Lustre is unsupported.
func storageFilesystem(fstype string) bool {
	switch fstype {
	case "ceph", "cifs", "glusterfs", "gfs2", "nfs", "nfs4",
		"ocfs2", "smb3", "zfs":
		return true
	default:
		return strings.HasPrefix(fstype, "fuse.")
	}
}

func pruneNestedSameDeviceMounts(table []checks.Mount) []checks.Mount {
	slices.SortStableFunc(table, func(a, b checks.Mount) int {
		return cmp.Compare(len(cleanMountpoint(a.MountPoint)), len(cleanMountpoint(b.MountPoint)))
	})
	out := make([]checks.Mount, 0, len(table))
	for _, m := range table {
		if hasParentMountOnSameDevice(out, m) {
			continue
		}
		out = append(out, m)
	}
	return out
}

func hasParentMountOnSameDevice(existing []checks.Mount, child checks.Mount) bool {
	for _, parent := range existing {
		if parent.Device == child.Device && mounts.PathStrictlyUnder(child.MountPoint, parent.MountPoint) {
			return true
		}
	}
	return false
}

func cleanMountpoint(path string) string {
	if clean := mounts.CleanPath(path); clean != "" {
		return clean
	}
	return "/"
}

// procMounts reads the mount table via the shared /proc/mounts parser.
func procMounts() ([]checks.Mount, error) {
	entries, err := checks.DefaultMounts()
	if err != nil {
		return nil, fmt.Errorf("read /proc/mounts: %w", err)
	}
	return entries, nil
}

// parseInt trims and parses a decimal integer from command output.
func parseInt(s string) (int64, error) {
	value, err := strconv.ParseInt(strings.TrimSpace(s), volumeNumericBaseDecimal, volumeNumericBits64)
	if err != nil {
		return 0, fmt.Errorf("parse volume size %q: %w", s, err)
	}
	return value, nil
}
