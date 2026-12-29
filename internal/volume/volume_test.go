package volume

import (
	"context"
	"errors"
	"fmt"
	"sermo/internal/checks"
	"slices"
	"strings"
	"testing"
	"time"

	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
)

func staticMounts(ms ...checks.Mount) checks.MountSamplerFunc {
	return func() ([]checks.Mount, error) { return ms, nil }
}

func TestResolveLVM(t *testing.T) {
	r := &execxtest.Runner{ByName: map[string]execx.Result{
		"lvs": {Stdout: "  vg0,data\n"},
	}}
	e := Expander{
		Runner: r,
		Mounts: staticMounts(
			checks.Mount{Device: "/dev/mapper/vg0-data", MountPoint: "/mnt/backup", FSType: "ext4"},
			checks.Mount{Device: "/dev/sda1", MountPoint: "/", FSType: "ext4"},
		),
	}
	// A path *under* the mountpoint resolves to the containing mount.
	tgt, err := e.Resolve(context.Background(), "/mnt/backup/sub")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if tgt.Mountpoint != "/mnt/backup" || tgt.FSType != "ext4" {
		t.Fatalf("mount fields wrong: %+v", tgt)
	}
	if tgt.VG != "vg0" || tgt.LV != "data" {
		t.Fatalf("VG/LV = %q/%q, want vg0/data", tgt.VG, tgt.LV)
	}
}

func TestResolveDeviceMapperNumber(t *testing.T) {
	const query = "lvs --noheadings -o vg_name,lv_name --separator , --select lv_kernel_major=252 && lv_kernel_minor=17"
	for _, tt := range []struct {
		name, id, result string
		query, resolved  bool
	}{
		{"active LV", "252:17", "  vg0,system\n", true, true},
		{"non-LVM mapping", "252:17", "", true, false},
		{"ambiguous", "252:17", "vg0,data\nvg0,system\n", true, false},
		{"empty LV", "252:17", "vg0,  \n", true, false},
		{"missing mountinfo", "", "", false, false},
		{"invalid major", "x:17", "", false, false},
		{"different minor", "252:18", "", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &execxtest.Runner{ByLine: map[string]execx.Result{
				query: {Stdout: tt.result},
			}}
			e := Expander{Runner: r, Mounts: staticMounts(checks.Mount{
				Device: "/dev/dm-17", MountPoint: "/", FSType: "ext4", DeviceID: tt.id,
			})}
			got, err := e.Resolve(t.Context(), "/")
			if (err == nil) != tt.resolved || (tt.resolved && (got.VG != "vg0" || got.LV != "system")) {
				t.Fatalf("Resolve = %+v, %v", got, err)
			}
			var want []string
			if tt.query {
				want = []string{query}
			}
			assertCalls(t, r.Lines(), want)
		})
	}
}

func TestResolveUsesSharedMountSelection(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		mounts     []checks.Mount
		wantMount  string
		wantFSType string
		wantDevice string
	}{
		{
			name: "deepest cleaned mount",
			path: "/data//db/./records",
			mounts: []checks.Mount{
				{Device: "/dev/mapper/vg0-root", MountPoint: "/", FSType: "ext4"},
				{Device: "/dev/mapper/vg0-data", MountPoint: "/data", FSType: "ext4"},
				{Device: "/dev/mapper/vg0-db", MountPoint: "/data/db/", FSType: "xfs"},
			},
			wantMount:  "/data/db/",
			wantFSType: "xfs",
			wantDevice: "/dev/mapper/vg0-db",
		},
		{
			name: "parent segment",
			path: "/data/../srv/records",
			mounts: []checks.Mount{
				{Device: "/dev/mapper/vg0-root", MountPoint: "/", FSType: "ext4"},
				{Device: "/dev/mapper/vg0-data", MountPoint: "/data", FSType: "ext4"},
				{Device: "/dev/mapper/vg0-srv", MountPoint: "/srv", FSType: "xfs"},
			},
			wantMount:  "/srv",
			wantFSType: "xfs",
			wantDevice: "/dev/mapper/vg0-srv",
		},
		{
			name: "real filesystem after autofs",
			path: "/mnt/archive/records",
			mounts: []checks.Mount{
				{Device: "systemd-1", MountPoint: "/mnt/archive", FSType: "autofs"},
				{Device: "/dev/mapper/vg0-archive", MountPoint: "/mnt/archive", FSType: "ext4"},
			},
			wantMount:  "/mnt/archive",
			wantFSType: "ext4",
			wantDevice: "/dev/mapper/vg0-archive",
		},
		{
			name: "filesystem mounted over another",
			path: "/data/records",
			mounts: []checks.Mount{
				{Device: "/dev/mapper/vg0-old", MountPoint: "/data", FSType: "ext4"},
				{Device: "/dev/mapper/vg0-new", MountPoint: "/data", FSType: "xfs"},
			},
			wantMount:  "/data",
			wantFSType: "xfs",
			wantDevice: "/dev/mapper/vg0-new",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &execxtest.Runner{ByName: map[string]execx.Result{
				cmdLVS: {Stdout: "vg0,data\n"},
			}}
			target, err := (Expander{Runner: r, Mounts: staticMounts(tt.mounts...)}).Resolve(context.Background(), tt.path)
			if err != nil {
				t.Fatalf("Resolve(%q): %v", tt.path, err)
			}
			if target.Mountpoint != tt.wantMount || target.FSType != tt.wantFSType {
				t.Fatalf("Resolve(%q) target = %+v, want mount %q and filesystem %q", tt.path, target, tt.wantMount, tt.wantFSType)
			}
			if len(r.Lines()) != 1 || !strings.HasSuffix(r.Lines()[0], " "+tt.wantDevice) {
				t.Fatalf("Resolve(%q) calls = %v, want lvs for %q", tt.path, r.Lines(), tt.wantDevice)
			}
		})
	}
}

func TestResolveRejectsInvalidPathBeforeLVS(t *testing.T) {
	for _, path := range []string{"", "data/records"} {
		t.Run(fmt.Sprintf("path=%q", path), func(t *testing.T) {
			r := &execxtest.Runner{ByName: map[string]execx.Result{
				cmdLVS: {Stdout: "vg0,root\n"},
			}}
			e := Expander{
				Runner: r,
				Mounts: staticMounts(checks.Mount{Device: "/dev/mapper/vg0-root", MountPoint: "/", FSType: "ext4"}),
			}
			if _, err := e.Resolve(context.Background(), path); err == nil {
				t.Fatalf("Resolve(%q) succeeded, want no containing mount", path)
			}
			if len(r.Lines()) != 0 {
				t.Fatalf("Resolve(%q) calls = %v, want no lvs command", path, r.Lines())
			}
		})
	}
}

func TestListFiltersPseudoFilesystems(t *testing.T) {
	src := staticMounts(
		checks.Mount{Device: "proc", MountPoint: "/proc", FSType: "proc"},
		checks.Mount{Device: "tmpfs", MountPoint: "/run", FSType: "tmpfs"},
		checks.Mount{Device: "systemd-1", MountPoint: "/var/lib/libvirt/images", FSType: "autofs"},
		checks.Mount{Device: "/dev/sda1", MountPoint: "/", FSType: "ext4"},
		checks.Mount{Device: "/dev/mapper/vg0-data", MountPoint: "/mnt/backup", FSType: "ext4"},
		checks.Mount{Device: "192.0.2.102:/srv/backup", MountPoint: "/srv/backup", FSType: "nfs4"},
		checks.Mount{Device: "192.0.2.100:/", MountPoint: "/var/lib/libvirt/images", FSType: "ceph"},
		checks.Mount{Device: "/dev/sda1", MountPoint: "/", FSType: "ext4"}, // dup mountpoint
		checks.Mount{Device: "/dev/sda1", MountPoint: "/srv/workspace", FSType: "ext4"},
	)
	got, err := List(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d mounts, want 4 (real storage mounts, deduped): %+v", len(got), got)
	}
	want := []string{"/", "/mnt/backup", "/srv/backup", "/var/lib/libvirt/images"}
	for i := range want {
		if got[i].MountPoint != want[i] {
			t.Fatalf("mount[%d] = %q, want %q; got %+v", i, got[i].MountPoint, want[i], got)
		}
	}
}

func TestListRejectsNonStorageMounts(t *testing.T) {
	src := staticMounts(
		checks.Mount{Device: "none", MountPoint: "/run/credentials/x.service", FSType: "tmpfs"},
		checks.Mount{Device: "systemd-1", MountPoint: "/proc/sys/fs/binfmt_misc", FSType: "autofs"},
		checks.Mount{Device: "systemd-1", MountPoint: "/mnt/placeholder", FSType: "autofs"},
		checks.Mount{Device: "rpc_pipefs", MountPoint: "/run/rpc_pipefs", FSType: "rpc_pipefs"},
	)
	got, err := List(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("unexpected mounts: %+v", got)
	}
}

func TestExpandExt4CapsToFreeAndGrows(t *testing.T) {
	r := &execxtest.Runner{ByName: map[string]execx.Result{
		"vgs": {Stdout: "  2147483648\n"}, // 2 GiB free
	}}
	e := Expander{Runner: r, FSSize: steadyFSSize}
	tgt := Target{Mountpoint: "/mnt/backup", FSType: "ext4", VG: "vg0", LV: "data"}

	// Request 5 GiB but only 2 GiB free -> cap to 2 GiB.
	res, err := e.Expand(context.Background(), tgt, 5<<30)
	if err != nil {
		t.Fatalf("Expand: %v", err)
	}
	if res.GrewBytes != 2<<30 {
		t.Fatalf("GrewBytes = %d, want %d", res.GrewBytes, 2<<30)
	}
	want := []string{
		"resize2fs /dev/vg0/data", // no pending growth: a no-op
		"lvs --noheadings -o lv_layout,pool_lv --separator | vg0/data",
		"vgs --noheadings -o vg_free --units b --nosuffix vg0",
		"lvextend -L+2147483648b /dev/vg0/data",
		"resize2fs /dev/vg0/data",
	}
	assertCalls(t, r.Lines(), want)
}

// steadyFSSize is a filesystem that already fills its LV.
func steadyFSSize(string) (int64, error) { return 10 << 30, nil }

// growingFSSize reports sizes in turn, as statfs does around a grow.
func growingFSSize(sizes ...int64) func(string) (int64, error) {
	return func(string) (int64, error) {
		size := sizes[0]
		if len(sizes) > 1 {
			sizes = sizes[1:]
		}
		return size, nil
	}
}

// An earlier run extended the LV but its resize2fs failed. The retry must grow
// the filesystem into that space, not extend the LV a second time.
func TestExpandFinishesPendingFilesystemGrowWithoutReextending(t *testing.T) {
	r := &execxtest.Runner{ByName: map[string]execx.Result{"vgs": {Stdout: "2147483648"}}}
	e := Expander{Runner: r, FSSize: growingFSSize(10<<30, 12<<30)}
	tgt := Target{Mountpoint: "/mnt/backup", FSType: "ext4", VG: "vg0", LV: "data"}

	res, err := e.Expand(context.Background(), tgt, 2<<30)
	if err != nil {
		t.Fatalf("Expand: %v", err)
	}
	if res.GrewBytes != 2<<30 {
		t.Fatalf("GrewBytes = %d, want the recovered 2 GiB", res.GrewBytes)
	}
	assertCalls(t, r.Lines(), []string{"resize2fs /dev/vg0/data"})
}

// When the filesystem grow keeps failing, extending the LV again only piles
// up space nothing can use.
func TestExpandDoesNotExtendWhenFilesystemGrowFails(t *testing.T) {
	r := &execxtest.Runner{
		ByName: map[string]execx.Result{"vgs": {Stdout: "2147483648"}, "resize2fs": failedResize2FS},
		Errs:   map[string]error{"resize2fs": errResize2FS},
	}
	e := Expander{Runner: r, FSSize: steadyFSSize}
	tgt := Target{Mountpoint: "/mnt/backup", FSType: "ext4", VG: "vg0", LV: "data"}

	_, err := e.Expand(context.Background(), tgt, 1<<30)
	if err == nil || !strings.Contains(err.Error(), "refusing to extend vg0/data") {
		t.Fatalf("Expand error = %v, want refusal before lvextend", err)
	}
	if !strings.HasSuffix(err.Error(), "exit code 1: resize2fs: Device or resource busy") {
		t.Fatalf("Expand error = %v, want the reason resize2fs gave", err)
	}
	for _, call := range r.Lines() {
		if strings.HasPrefix(call, "lvextend") {
			t.Fatalf("calls = %v; lvextend must not run while the filesystem cannot grow", r.Lines())
		}
	}
}

// failedResize2FS is a refusal as resize2fs prints it, below its version.
var (
	failedResize2FS = execx.Result{ExitCode: 1, Stderr: "resize2fs 1.47.4 (6-Mar-2025)\nresize2fs: Device or resource busy\n"}
	errResize2FS    = errors.New("run resize2fs: exit code 1")
)

// growFailsOnceExtended fails the filesystem grow that follows an lvextend, not
// the one that looks for pending space.
type growFailsOnceExtended struct{ *execxtest.Runner }

func (r growFailsOnceExtended) Run(ctx context.Context, name string, args ...string) (execx.Result, error) {
	res, err := r.Runner.Run(ctx, name, args...)
	if name == cmdResize2FS && slices.ContainsFunc(r.Lines(), func(call string) bool { return strings.HasPrefix(call, cmdLVExtend) }) {
		return failedResize2FS, errResize2FS
	}
	return res, err
}

// The volume group has already lost the space when the grow after lvextend
// fails, and an error naming only the filesystem would hide it.
func TestExpandSaysTheVolumeWasExtendedWhenTheGrowFails(t *testing.T) {
	r := growFailsOnceExtended{&execxtest.Runner{ByName: map[string]execx.Result{"vgs": {Stdout: "2147483648"}}}}
	e := Expander{Runner: r, FSSize: steadyFSSize}
	tgt := Target{Mountpoint: "/mnt/backup", FSType: "ext4", VG: "vg0", LV: "data"}

	_, err := e.Expand(t.Context(), tgt, 1<<30)
	if err == nil || !strings.Contains(err.Error(), "/dev/vg0/data was already extended by 1 GiB") {
		t.Fatalf("Expand error = %v, want it to say the volume was extended", err)
	}
}

// A thin LV grows virtually: vg_free says nothing about whether the pool can
// back it. The cap is the pool's free data space.
func TestExpandThinLVCapsToPoolFreeSpace(t *testing.T) {
	r := &execxtest.Runner{
		ByLine: map[string]execx.Result{
			"lvs --noheadings -o lv_layout,pool_lv --separator | vg0/data":                          {Stdout: "  thin,sparse|pool0\n"},
			"lvs --noheadings -o lv_size,data_percent --separator | --units b --nosuffix vg0/pool0": {Stdout: "  10737418240|90.00\n"},
		},
		ByName: map[string]execx.Result{"vgs": {Stdout: "107374182400"}},
	}
	e := Expander{Runner: r, FSSize: steadyFSSize}
	tgt := Target{Mountpoint: "/mnt/backup", FSType: "xfs", VG: "vg0", LV: "data"}

	res, err := e.Expand(context.Background(), tgt, 5<<30)
	if err != nil {
		t.Fatalf("Expand: %v", err)
	}
	if res.GrewBytes != 1<<30 {
		t.Fatalf("GrewBytes = %d, want the pool's free 1 GiB, not vg_free", res.GrewBytes)
	}
	for _, call := range r.Lines() {
		if strings.HasPrefix(call, "vgs") {
			t.Fatalf("calls = %v; a thin LV must not be capped by vg_free", r.Lines())
		}
	}
}

// lvextend refuses a byte size that is not a whole number of sectors, so a size
// derived from a pool's percentage or a fractional `by` is rounded down first.
func TestExpandRoundsDownToWholeSectors(t *testing.T) {
	thinPool := map[string]execx.Result{
		"lvs --noheadings -o lv_layout,pool_lv --separator | vg0/data":                          {Stdout: "  thin,sparse|pool0\n"},
		"lvs --noheadings -o lv_size,data_percent --separator | --units b --nosuffix vg0/pool0": {Stdout: "  1073741824|12.34\n"},
	}
	tests := []struct {
		name string
		r    *execxtest.Runner
		by   int64
		want int64
	}{
		{name: "thin pool free space", r: &execxtest.Runner{ByLine: thinPool}, by: 5 << 30, want: 941241856},
		{name: "fractional by", r: &execxtest.Runner{ByName: map[string]execx.Result{"vgs": {Stdout: "107374182400"}}}, by: 1181116006, want: 1181115904},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := Expander{Runner: tc.r, FSSize: steadyFSSize}
			tgt := Target{Mountpoint: "/mnt/backup", FSType: "xfs", VG: "vg0", LV: "data"}
			res, err := e.Expand(context.Background(), tgt, tc.by)
			if err != nil {
				t.Fatalf("Expand: %v", err)
			}
			if res.GrewBytes != tc.want {
				t.Fatalf("GrewBytes = %d, want %d", res.GrewBytes, tc.want)
			}
			if want := fmt.Sprintf("lvextend -L+%db /dev/vg0/data", tc.want); !slices.Contains(tc.r.Lines(), want) {
				t.Fatalf("calls = %v, want %q", tc.r.Lines(), want)
			}
		})
	}
}

func TestExpandBelowOneSectorErrors(t *testing.T) {
	r := &execxtest.Runner{ByName: map[string]execx.Result{"vgs": {Stdout: "2147483648\n"}}}
	e := Expander{Runner: r, FSSize: steadyFSSize}
	tgt := Target{Mountpoint: "/mnt/backup", FSType: "xfs", VG: "vg0", LV: "data"}
	if _, err := e.Expand(context.Background(), tgt, lvmSectorBytes-1); err == nil {
		t.Fatal("Expand below one sector succeeded")
	}
	for _, call := range r.Lines() {
		if strings.HasPrefix(call, "lvextend") {
			t.Fatalf("calls = %v; lvextend must not run without a whole sector", r.Lines())
		}
	}
}

func TestExpandThinLVFullPoolErrors(t *testing.T) {
	r := &execxtest.Runner{ByLine: map[string]execx.Result{
		"lvs --noheadings -o lv_layout,pool_lv --separator | vg0/data":                          {Stdout: "thin,sparse|pool0"},
		"lvs --noheadings -o lv_size,data_percent --separator | --units b --nosuffix vg0/pool0": {Stdout: "10737418240|100,00"},
	}}
	e := Expander{Runner: r, FSSize: steadyFSSize}
	tgt := Target{Mountpoint: "/mnt/backup", FSType: "ext4", VG: "vg0", LV: "data"}
	if _, err := e.Expand(context.Background(), tgt, 1<<30); err == nil || !strings.Contains(err.Error(), "thin pool vg0/pool0") {
		t.Fatalf("Expand error = %v, want a full thin pool refusal", err)
	}
	for _, call := range r.Lines() {
		if strings.HasPrefix(call, "lvextend") {
			t.Fatalf("calls = %v; must not lvextend into a full thin pool", r.Lines())
		}
	}
}

func TestExpandXFSAndBtrfsUseMountpoint(t *testing.T) {
	for _, tc := range []struct {
		fs   string
		grow string
	}{
		{"xfs", "xfs_growfs /mnt/backup"},
		{"btrfs", "btrfs filesystem resize max /mnt/backup"},
	} {
		r := &execxtest.Runner{ByName: map[string]execx.Result{"vgs": {Stdout: "1073741824"}}}
		e := Expander{Runner: r, FSSize: steadyFSSize}
		tgt := Target{Mountpoint: "/mnt/backup", FSType: tc.fs, VG: "vg0", LV: "data"}
		if _, err := e.Expand(context.Background(), tgt, 512<<20); err != nil {
			t.Fatalf("%s Expand: %v", tc.fs, err)
		}
		if got := r.Lines()[len(r.Lines())-1]; got != tc.grow {
			t.Fatalf("%s last call = %q, want %q", tc.fs, got, tc.grow)
		}
	}
}

func TestExpandRejectsNonPositiveSize(t *testing.T) {
	for _, by := range []int64{0, -1 << 20} {
		r := &execxtest.Runner{ByName: map[string]execx.Result{"vgs": {Stdout: "2147483648"}}}
		e := Expander{Runner: r, FSSize: steadyFSSize}
		tgt := Target{Mountpoint: "/mnt/backup", FSType: "ext4", VG: "vg0", LV: "data"}
		if _, err := e.Expand(context.Background(), tgt, by); err == nil {
			t.Fatalf("Expand(by=%d) must error, not run lvextend", by)
		}
		for _, call := range r.Lines() {
			if strings.HasPrefix(call, "lvextend") {
				t.Fatalf("Expand(by=%d) ran %q; lvextend must not run for a non-positive size", by, call)
			}
		}
	}
}

func TestExpandNoFreeSpaceErrors(t *testing.T) {
	r := &execxtest.Runner{ByName: map[string]execx.Result{"vgs": {Stdout: "0"}}}
	e := Expander{Runner: r, FSSize: steadyFSSize}
	tgt := Target{Mountpoint: "/mnt/backup", FSType: "ext4", VG: "vg0", LV: "data"}
	if _, err := e.Expand(context.Background(), tgt, 1<<30); err == nil {
		t.Fatal("expand with zero VG free must error")
	}
	for _, c := range r.Lines() {
		if strings.HasPrefix(c, "lvextend") {
			t.Fatalf("must not lvextend when the VG is full: %v", r.Lines())
		}
	}
}

func TestExpandUnknownFSErrors(t *testing.T) {
	r := &execxtest.Runner{ByName: map[string]execx.Result{"vgs": {Stdout: "1073741824"}}}
	e := Expander{Runner: r, FSSize: steadyFSSize}
	tgt := Target{Mountpoint: "/x", FSType: "reiserfs", VG: "vg0", LV: "data"}
	if _, err := e.Expand(context.Background(), tgt, 1<<20); err == nil {
		t.Fatal("unknown fstype must error")
	}
}

func assertCalls(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("call[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestResolveNotLVM(t *testing.T) {
	r := &execxtest.Runner{
		ByName: map[string]execx.Result{"lvs": {ExitCode: 5}},
		Errs:   map[string]error{"lvs": context.DeadlineExceeded},
	}
	e := Expander{
		Runner: r,
		Mounts: staticMounts(checks.Mount{Device: "/dev/sda1", MountPoint: "/data", FSType: "xfs"}),
	}
	if _, err := e.Resolve(context.Background(), "/data"); err == nil {
		t.Fatal("a non-LVM device must error")
	}
}

func TestResolveUnknownPath(t *testing.T) {
	e2 := Expander{Runner: &execxtest.Runner{}, Mounts: staticMounts(checks.Mount{Device: "/dev/sdb1", MountPoint: "/srv", FSType: "ext4"})}
	if _, err := e2.Resolve(context.Background(), "/mnt/x"); err == nil {
		t.Fatal("a path with no containing mount must error")
	}
}

type slowVolumeRunner struct{}

func (slowVolumeRunner) Run(ctx context.Context, name string, _ ...string) (execx.Result, error) {
	<-ctx.Done()
	return execx.Result{ExitCode: -1}, fmt.Errorf("run %s: %w", name, ctx.Err())
}

func TestResolveLVSTimeoutMessage(t *testing.T) {
	e := Expander{
		Runner:  slowVolumeRunner{},
		Timeout: time.Millisecond,
		Mounts: staticMounts(
			checks.Mount{Device: "/dev/mapper/vg0-data", MountPoint: "/data", FSType: "ext4"},
		),
	}
	_, err := e.Resolve(context.Background(), "/data/sub")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "timeout after 1ms") {
		t.Fatalf("error = %q, want timeout after duration", err.Error())
	}
	if strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("error = %q, want operator-facing timeout without raw context error", err.Error())
	}
}
