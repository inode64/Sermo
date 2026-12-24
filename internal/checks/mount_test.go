package checks

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/severity"
)

func fakeMounts(ms ...Mount) MountSamplerFunc {
	return func() ([]Mount, error) { return ms, nil }
}

var dataMount = Mount{Device: "/dev/sdb1", MountPoint: "/data", FSType: "ext4", Options: []string{"rw", "noatime"}}

// storageMount builds a storage check with a mount condition for the integrated
// mount tests.
func storageMount(m mountCond, sampler MountSamplerFunc) storageCheck {
	return storageCheck{name: "fs", path: "/data", mount: m, mountSampler: sampler}
}

func TestStorageMountedOK(t *testing.T) {
	c := storageMount(mountCond{active: true, expectMount: true}, fakeMounts(dataMount))
	res := c.Run(context.Background())
	if res.OK { // mounted as expected, no space pred -> not an alert
		t.Fatalf("mounted-as-expected should not alert, got %q", res.Message)
	}
	if res.Data["mounted"] != true || res.Data["fstype"] != "ext4" {
		t.Fatalf("unexpected data: %+v", res.Data)
	}
}

func TestStorageMountedPrefersRealMountOverAutofsPlaceholder(t *testing.T) {
	c := storageCheck{
		name:  "fs",
		path:  "/var/lib/libvirt/images",
		mount: mountCond{active: true, expectMount: true},
		mountSampler: fakeMounts(
			Mount{Device: "systemd-1", MountPoint: "/var/lib/libvirt/images", FSType: "autofs", Options: []string{"rw"}},
			Mount{Device: "192.0.2.100:/", MountPoint: "/var/lib/libvirt/images", FSType: "ceph", Options: []string{"rw"}},
		),
	}
	res := c.Run(context.Background())
	if res.OK {
		t.Fatalf("mounted-as-expected should not alert, got %q", res.Message)
	}
	if res.Data["fstype"] != "ceph" || res.Data["device"] != "192.0.2.100:/" {
		t.Fatalf("unexpected mount data: %+v", res.Data)
	}
}

func TestStorageNotMountedAlerts(t *testing.T) {
	c := storageMount(mountCond{active: true, expectMount: true}, fakeMounts())
	res := c.Run(context.Background())
	if !res.OK {
		t.Fatal("an unmounted path must alert (OK=true)")
	}
	if res.Data["mounted"] != false {
		t.Fatalf("data mounted should be false: %+v", res.Data)
	}
}

func TestStorageMountSamplerErrorIsPublished(t *testing.T) {
	c := storageMount(mountCond{active: true, expectMount: true}, func() ([]Mount, error) {
		return nil, errors.New("mount table unavailable")
	})
	res := c.Run(context.Background())
	if res.OK {
		t.Fatalf("mount sampler error should not alert: %+v", res)
	}
	if res.Data[DataKeyPath] != "/data" || res.Data[DataKeyMountSampleError] != "mount table unavailable" {
		t.Fatalf("mount sampler error data = %+v", res.Data)
	}
}

func TestStorageAccessMode(t *testing.T) {
	for _, tc := range []struct {
		options  []string
		readOnly bool
		fires    bool
	}{
		{[]string{"ro", "errors=remount-ro"}, false, true},
		{[]string{"rw", "errors=remount-ro"}, false, false},
		{[]string{"ro"}, true, false},
		{[]string{"rw"}, true, true},
		{nil, false, true},
	} {
		m := dataMount
		m.Options = tc.options
		cond := parseMountCond(map[string]any{"mounted": true, "read_only": tc.readOnly})
		c := storageMount(cond, fakeMounts(m))
		c.usage = func(string) (StorageStats, error) { return StorageStats{}, nil }
		res := c.Run(t.Context())
		if res.OK != tc.fires || res.Data[DataKeyMounted] != true || (res.Data[DataKeyMountFailure] == MountFailureAccess) != tc.fires {
			t.Fatalf("mode %+v: %+v", tc, res)
		}
	}
}

// The access mode and the published device are those of the filesystem on top
// of a stack: the one below it neither takes the writes nor refuses them.
func TestStorageAccessModeJudgesTheVisibleMount(t *testing.T) {
	writable, readOnly := dataMount, dataMount
	writable.Device, writable.Options = "/dev/sdb1", []string{"rw"}
	readOnly.Device, readOnly.Options = "/dev/sdc1", []string{"ro"}
	for _, tc := range []struct {
		name       string
		stack      []Mount
		fires      bool
		wantDevice string
	}{
		{"writable over read-only", []Mount{readOnly, writable}, false, writable.Device},
		{"read-only over writable", []Mount{writable, readOnly}, true, readOnly.Device},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := storageMount(parseMountCond(map[string]any{CheckKeyMounted: true, CheckKeyReadOnly: false}), fakeMounts(tc.stack...))
			c.usage = func(string) (StorageStats, error) { return StorageStats{}, nil }
			res := c.Run(t.Context())
			if res.OK != tc.fires || res.Data[DataKeyDevice] != tc.wantDevice {
				t.Fatalf("result = ok %v %q device %v, want ok %v device %s", res.OK, res.Message, res.Data[DataKeyDevice], tc.fires, tc.wantDevice)
			}
		})
	}
}

func TestStorageExpectUnmounted(t *testing.T) {
	mountedNow := storageMount(mountCond{active: true, expectMount: false}, fakeMounts(dataMount))
	if !mountedNow.Run(context.Background()).OK {
		t.Fatal("expected-unmounted must alert when mounted")
	}
	notMounted := storageMount(mountCond{active: true, expectMount: false}, fakeMounts())
	if notMounted.Run(context.Background()).OK {
		t.Fatal("expected-unmounted must not alert when not mounted")
	}
}

func TestStorageMountTakesPrecedenceOverSpace(t *testing.T) {
	// Not mounted: the space predicate must be skipped (statfs would read the
	// parent fs); the check alerts on the mount problem, and usage is never called.
	usageCalled := false
	c := storageCheck{
		name:         "fs",
		path:         "/data",
		preds:        []levelPred{{"used_pct", ">=", 90}},
		mount:        mountCond{active: true, expectMount: true},
		mountSampler: fakeMounts(), // not mounted
		usage:        func(string) (StorageStats, error) { usageCalled = true; return StorageStats{}, nil },
	}
	res := c.Run(context.Background())
	if !res.OK {
		t.Fatal("unmounted path must alert before checking space")
	}
	if usageCalled {
		t.Fatal("statfs must not run when the mount expectation is violated")
	}
}

func TestBuildStorageMountCheck(t *testing.T) {
	// Mount-only storage check (no space predicate) builds and runs.
	built, warns := Build(map[string]any{
		"data": map[string]any{"type": "storage", "path": "/data", "mounted": true},
	}, Deps{MountSampler: fakeMounts(dataMount)})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if len(built) != 1 || built[0].Check.Run(context.Background()).OK {
		t.Fatal("mounted-as-expected storage check should build and not alert")
	}
	// A storage check with neither space predicate nor mount condition is rejected.
	if _, warns := Build(map[string]any{"d": map[string]any{"type": "storage", "path": "/data"}}, Deps{}); len(warns) == 0 {
		t.Fatal("a storage check with no predicate and no mount condition should warn")
	}
}

func TestMountForPathReturnsDeepestContainingMount(t *testing.T) {
	mounts := []Mount{
		{Device: "/dev/root", MountPoint: "/", FSType: "ext4"},
		{Device: "/dev/var", MountPoint: "/var", FSType: "ext4"},
		{Device: "/dev/data", MountPoint: "/var/lib/sermo", FSType: "xfs"},
		{Device: "/dev/other", MountPoint: "/var/lib-other", FSType: "xfs"},
	}
	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "deepest", path: "/var/lib/sermo/db/state", want: "/var/lib/sermo"},
		{name: "boundary", path: "/var/lib-other/cache", want: "/var/lib-other"},
		{name: "clean separators and dot", path: "/var//lib/sermo/db/./state", want: "/var/lib/sermo"},
		{name: "clean parent", path: "/var/lib/sermo/../other", want: "/var"},
		{name: "sibling prefix", path: "/varnish/cache", want: "/"},
		{name: "relative", path: "var/lib/sermo"},
		{name: "empty", path: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MountForPath(mounts, tt.path)
			if tt.want == "" {
				if got != nil {
					t.Fatalf("MountForPath(%q) = %+v, want nil", tt.path, got)
				}
				return
			}
			if got == nil || got.MountPoint != tt.want {
				t.Fatalf("MountForPath(%q) = %+v, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestMountForPathPrefersRealMountOverAutofsPlaceholder(t *testing.T) {
	realMount := Mount{Device: "192.0.2.100:/", MountPoint: "/var/lib/libvirt/images", FSType: "ceph"}
	autofsMount := Mount{Device: "systemd-1", MountPoint: realMount.MountPoint, FSType: FSTypeAutofs}
	for _, tt := range []struct {
		name   string
		mounts []Mount
	}{
		{name: "autofs first", mounts: []Mount{autofsMount, realMount}},
		{name: "real first", mounts: []Mount{realMount, autofsMount}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := MountForPath(tt.mounts, "/var/lib/libvirt/images/base.qcow2")
			if got == nil || got.FSType != "ceph" {
				t.Fatalf("MountForPath = %+v, want ceph mount", got)
			}
		})
	}
}

// The mounts stacked on one point are listed oldest first, and only the last one
// answers for the path. An autofs trigger anywhere in the stack is not a
// filesystem and never hides one.
func TestMountSelectionReturnsTheVisibleMountOfAStack(t *testing.T) {
	hidden := Mount{Device: "/dev/sdb1", MountPoint: "/data", FSType: "ext4"}
	visible := Mount{Device: "/dev/sdc1", MountPoint: "/data", FSType: "xfs"}
	trigger := Mount{Device: "systemd-1", MountPoint: "/data", FSType: FSTypeAutofs}
	for _, tt := range []struct {
		name  string
		table []Mount
	}{
		{name: "two filesystems", table: []Mount{hidden, visible}},
		{name: "autofs below", table: []Mount{trigger, hidden, visible}},
		{name: "autofs between", table: []Mount{hidden, trigger, visible}},
		{name: "autofs on top", table: []Mount{hidden, visible, trigger}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := MountAtPath(tt.table, "/data"); got == nil || got.Device != visible.Device {
				t.Errorf("MountAtPath = %+v, want %s", got, visible.Device)
			}
			if got := MountForPath(tt.table, "/data/app"); got == nil || got.Device != visible.Device {
				t.Errorf("MountForPath = %+v, want %s", got, visible.Device)
			}
		})
	}
}

func TestMountAtPathRequiresExactMountPoint(t *testing.T) {
	mounts := []Mount{
		{Device: "/dev/root", MountPoint: "/", FSType: "ext4"},
		{Device: "systemd-1", MountPoint: "/data", FSType: "autofs"},
		{Device: "/dev/data", MountPoint: "/data", FSType: "xfs"},
	}
	if got := MountAtPath(mounts, "/data/app"); got != nil {
		t.Fatalf("MountAtPath child = %+v, want nil", got)
	}
	got := MountAtPath(mounts, "/data")
	if got == nil || got.FSType != "xfs" {
		t.Fatalf("MountAtPath exact = %+v, want xfs", got)
	}
	if got := MountAtPath(mounts, "data"); got != nil {
		t.Fatalf("MountAtPath relative = %+v, want nil", got)
	}
}

// A declared severity grades a used/free ladder; a missing mount beside it is
// never demoted to an advisory. A mount-only check keeps its declaration.
func TestStorageMountFailureIsNeverAdvisoryBesideSpaceThresholds(t *testing.T) {
	tests := []struct {
		name  string
		preds []levelPred
		want  severity.Level
	}{
		{"space ladder", []levelPred{{"used_pct", ">=", 80}}, severity.Error},
		{"mount only", nil, severity.Warning},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := storageCheck{
				name:         "fs",
				condition:    true,
				severity:     severity.Warning,
				path:         "/data",
				preds:        tt.preds,
				mount:        mountCond{active: true, expectMount: true},
				mountSampler: fakeMounts(),
			}
			res := c.Run(context.Background())
			if !res.OK || res.Severity.Resolved() != tt.want {
				t.Fatalf("result = ok %v severity %q, want failing at %q", res.OK, res.Severity, tt.want)
			}
		})
	}
}

func TestStorageConcurrentStatfsSharesPendingSample(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "healthy"},
		{name: "unavailable", err: errors.New("filesystem unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				var calls atomic.Int32
				c := storageCheck{
					name: "fs", condition: true, timeout: time.Second,
					path:  "/concurrent-" + t.Name(),
					preds: []levelPred{{"free_pct", "<", 20}},
					usage: func(string) (StorageStats, error) {
						calls.Add(1)
						<-release
						return StorageStats{FreePct: 50, UsedPct: 50}, tc.err
					},
					mountSampler: fakeMounts(),
				}
				first := make(chan Result, 1)
				second := make(chan Result, 1)
				go func() { first <- c.Run(context.Background()) }()
				synctest.Wait()
				go func() { second <- c.Run(context.Background()) }()
				synctest.Wait()
				select {
				case res := <-second:
					t.Fatalf("concurrent sample returned before statfs completed: %+v", res)
				default:
				}
				release <- struct{}{}
				synctest.Wait()
				for _, result := range []<-chan Result{first, second} {
					select {
					case res := <-result:
						if tc.err == nil {
							if res.Observation() != ObservationHealthy {
								t.Fatalf("shared sample = %+v, want healthy", res)
							}
						} else if res.Observation() != ObservationUnavailable || !strings.Contains(res.Message, tc.err.Error()) {
							t.Fatalf("shared sample = %+v, want unavailable with %v", res, tc.err)
						}
					default:
						t.Fatal("shared statfs sample did not complete")
					}
				}
				if calls.Load() != 1 {
					t.Fatalf("statfs calls = %d, want one", calls.Load())
				}
			})
		})
	}
}

// A hard network mount whose server is gone blocks statfs in the kernel. The
// check must answer unavailable within its timeout — graded as the outage a
// hung mount is — and later cycles must fail fast rather than stack another
// blocked call on the same mount.
func TestStorageHungStatfsIsBoundedAndNotStacked(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	c := storageCheck{
		name:      "fs",
		condition: true,
		severity:  severity.Warning,
		timeout:   20 * time.Millisecond,
		path:      "/hung-" + t.Name(),
		preds:     []levelPred{{"free_pct", "<", 20}},
		usage: func(string) (StorageStats, error) {
			calls.Add(1)
			<-release
			return StorageStats{FreePct: 50, UsedPct: 50}, nil
		},
		mountSampler: fakeMounts(),
	}
	first := c.Run(context.Background())
	if first.Observation() != ObservationUnavailable || !strings.Contains(first.Message, "no answer within") || first.Severity != severity.Error {
		t.Fatalf("first result = %+v, want unavailable at error after the timeout", first)
	}
	second := c.Run(context.Background())
	if !strings.Contains(second.Message, "still blocked") || calls.Load() != 1 {
		t.Fatalf("second result = %q after %d calls, want a fast failure without a new call", second.Message, calls.Load())
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for {
		res := c.Run(context.Background())
		if res.Observation() == ObservationHealthy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the mount answered again but the check still reports %q", res.Message)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A path that must be mounted and does not answer fails the mount assertion:
// the watch window grades it like a missing mount and then.remount can act on
// it, instead of an unavailable probe that never runs an action.
func TestStorageHungMountFailsTheMountAssertion(t *testing.T) {
	nfs := Mount{Device: "nas:/linux", MountPoint: "/net/nas/linux", FSType: "nfs"}
	for _, tc := range []struct {
		name  string
		preds []levelPred
		want  severity.Level
	}{
		{"mount only", nil, severity.Warning},
		{"with space thresholds", []levelPred{{"free_pct", "<", 20}}, severity.Error},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			c := storageCheck{
				name: "fs", condition: true, severity: severity.Warning,
				timeout: 10 * time.Millisecond,
				path:    nfs.MountPoint + "-" + t.Name(),
				preds:   tc.preds,
				mount:   mountCond{active: true, expectMount: true},
				usage: func(string) (StorageStats, error) {
					<-release
					return StorageStats{}, nil
				},
			}
			nfs.MountPoint = c.path
			c.mountSampler = fakeMounts(nfs)
			res := c.Run(context.Background())
			if !res.OK || res.Observation() == ObservationUnavailable || res.Data[DataKeyMountFailure] != MountFailureHung || res.Severity.Resolved() != tc.want {
				t.Fatalf("result = ok %v observation %v data %v severity %q", res.OK, res.Observation(), res.Data, res.Severity)
			}
		})
	}
}

func TestStorageMissingMountRecordsTheFailure(t *testing.T) {
	c := storageMount(mountCond{active: true, expectMount: true}, fakeMounts())
	if res := c.Run(context.Background()); !res.OK || res.Data[DataKeyMountFailure] != MountFailureMissing {
		t.Fatalf("result = ok %v data %v, want a missing mount failure", res.OK, res.Data)
	}
}

// An automount point whose automount fails keeps only its autofs trigger in the
// table: that is a missing mount, and nothing mounted for mounted: false.
func TestStorageBareAutofsTriggerIsNotMounted(t *testing.T) {
	trigger := Mount{Device: "systemd-1", MountPoint: "/data", FSType: FSTypeAutofs, Options: []string{"rw"}}
	c := storageCheck{
		name: "fs", path: "/data",
		mount:        mountCond{active: true, expectMount: true},
		mountSampler: fakeMounts(trigger),
		usage:        func(string) (StorageStats, error) { return StorageStats{}, syscall.ENODEV },
	}
	res := c.Run(context.Background())
	if !res.OK || res.Data[DataKeyMountFailure] != MountFailureMissing {
		t.Errorf("mounted: true over a bare trigger: OK=%v failure=%v message=%q, want mount_failure=missing",
			res.OK, res.Data[DataKeyMountFailure], res.Message)
	}

	c.mount = mountCond{active: true, expectMount: false}
	if res := c.Run(context.Background()); res.OK || res.Message != "/data not mounted as expected" {
		t.Errorf("mounted: false over a bare trigger: fired=%v message=%q", res.OK, res.Message)
	}
}

// An idle automount point is mounted by the probe itself and reads as mounted.
func TestStorageIdleAutomountIsMountedByTheProbe(t *testing.T) {
	trigger := Mount{Device: "systemd-1", MountPoint: "/data", FSType: FSTypeAutofs, Options: []string{"rw"}}
	table := []Mount{trigger}
	c := storageCheck{
		name: "fs", path: "/data",
		mount:        mountCond{active: true, expectMount: true},
		mountSampler: func() ([]Mount, error) { return table, nil },
		usage: func(string) (StorageStats, error) {
			table = []Mount{trigger, dataMount}
			return StorageStats{}, nil
		},
	}
	if res := c.Run(context.Background()); res.OK || res.Data["fstype"] != "ext4" {
		t.Errorf("idle automount: OK=%v data=%v message=%q, want mounted as ext4", res.OK, res.Data, res.Message)
	}
}

func TestStorageNFSSubmount(t *testing.T) {
	const path = "/net/nas/archive"
	child := Mount{Device: "nas:/linux/archive", MountPoint: path, FSType: "nfs4"}
	for _, tc := range []struct {
		name        string
		parent      string
		expectMount bool
		appears     bool
		wantProbe   bool
		wantFailure string
	}{
		{"nested export", "nfs4", true, true, true, ""},
		{"ordinary directory", "nfs", true, false, true, MountFailureMissing},
		{"negative assertion", "nfs4", false, false, false, ""},
		{"local parent", "ext4", true, false, false, MountFailureMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := nfsMount
			parent.FSType = tc.parent
			table := []Mount{parent}
			probed := false
			c := storageMount(mountCond{active: true, expectMount: tc.expectMount}, func() ([]Mount, error) {
				return table, nil
			})
			c.path = path
			c.usage = func(p string) (StorageStats, error) {
				if p != path {
					t.Fatalf("probed %q, want %q", p, path)
				}
				probed = true
				if tc.appears {
					table = []Mount{parent, child}
				}
				return StorageStats{}, nil
			}
			res := c.Run(t.Context())
			failure, _ := res.Data[DataKeyMountFailure].(string)
			if probed != tc.wantProbe || failure != tc.wantFailure || res.OK != (tc.wantFailure != "") {
				t.Fatalf("probed=%v result=%+v", probed, res)
			}
			if tc.appears && res.Data[DataKeyDevice] != child.Device {
				t.Fatalf("mount data = %v, want the nested export", res.Data)
			}
		})
	}
}

func TestStorageNFSSubmountProbeErrors(t *testing.T) {
	c := storageMount(mountCond{active: true, expectMount: true}, fakeMounts(nfsMount))
	c.path = nfsMount.MountPoint + "/archive"
	c.usage = func(string) (StorageStats, error) { return StorageStats{}, errStatfsHung }
	if res := c.Run(t.Context()); !res.OK || res.Data[DataKeyMountFailure] != MountFailureHung {
		t.Fatalf("hung submount probe = %+v", res)
	}

	probed := false
	c.usage = func(string) (StorageStats, error) {
		probed = true
		return StorageStats{}, nil
	}
	c.mountSampler = func() ([]Mount, error) {
		if probed {
			return nil, syscall.EIO
		}
		return []Mount{nfsMount}, nil
	}
	if res := c.Run(t.Context()); !res.Unavailable || res.Data[DataKeyMountFailure] != nil {
		t.Fatalf("unreadable mount table after probe = %+v", res)
	}
}
