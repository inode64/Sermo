package mountctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/locks"
	"sermo/internal/process"
)

type fakeRunner struct {
	mounted   *bool
	busy      bool
	force     bool
	skips     bool // mount succeeds without mounting, as with an absent nofail device
	below     int  // filesystems mounted under the topmost one
	calls     []string
	signalled *int
}

// detach takes the topmost filesystem off, as umount(8) does.
func (r *fakeRunner) detach() (execx.Result, error) {
	*r.mounted = r.below > 0
	r.below = max(r.below-1, 0)
	return execx.Result{}, nil
}

func (r *fakeRunner) Run(_ context.Context, name string, args ...string) (execx.Result, error) {
	r.calls = append(r.calls, strings.Join(append([]string{name}, args...), " "))
	switch name {
	case ActionMount:
		*r.mounted = !r.skips
		return execx.Result{}, nil
	case ActionUmount:
		if len(args) > 0 && args[0] == "-l" {
			return r.detach()
		}
		if len(args) > 0 && args[0] == "-f" {
			if r.force {
				return r.detach()
			}
			return execx.Result{ExitCode: 32}, errors.New("run umount: exit code 32")
		}
		if r.busy && (r.signalled == nil || *r.signalled == 0) {
			return execx.Result{ExitCode: 32}, errors.New("run umount: exit code 32")
		}
		return r.detach()
	default:
		return execx.Result{}, fmt.Errorf("unexpected command %s", name)
	}
}

type fakeSignaler struct{ calls int }

func (s *fakeSignaler) SignalProcess(context.Context, process.Process, syscall.Signal) error {
	s.calls++
	return nil
}

func testController(t *testing.T, mounted *bool, runner *fakeRunner) Controller {
	t.Helper()
	return Controller{
		Runtime: t.TempDir(),
		Runner:  runner,
		Mounts: func() ([]checks.Mount, error) {
			if *mounted {
				return []checks.Mount{{MountPoint: "/mnt/backup", FSType: "nfs4"}}, nil
			}
			return nil, nil
		},
		InFstab: func(path string) (bool, error) { return path == "/mnt/backup", nil },
		Sleep:   func(time.Duration) {},
	}
}

func TestResolveConfiguredSpecRequiresMountBlock(t *testing.T) {
	cfg := &config.Config{Global: config.Global{Raw: map[string]any{
		"watches": map[string]any{
			"mount-backup": map[string]any{
				"display_name": "Backup",
				"check":        map[string]any{"type": "storage", "path": "/mnt/backup"},
				"mount": map[string]any{
					"refcount": false,
					"umount": map[string]any{
						"term_timeout": "3s",
						"kill_timeout": "1s",
					},
					"stop_policy": map[string]any{
						"kill_only_if": map[string]any{"users": []any{"backup"}, "exe_any": []any{"/usr/bin/rsync"}},
					},
				},
			},
			"observed-only": map[string]any{
				"check": map[string]any{"type": "storage", "path": "/mnt/observed"},
			},
		},
	}}}

	spec, issues, hasMount := ResolveConfiguredSpec(cfg, "mount-backup")
	if len(issues) > 0 || !hasMount {
		t.Fatalf("ResolveConfiguredSpec valid issues=%v hasMount=%t", issues, hasMount)
	}
	if spec.Name != "mount-backup" || spec.DisplayName != "Backup" || spec.Path != "/mnt/backup" || spec.Refcount {
		t.Fatalf("resolved spec = %+v", spec)
	}
	if !spec.KillOnlyIf.Configured() {
		t.Fatalf("resolved kill policy = %+v, want configured", spec.KillOnlyIf)
	}
	if spec.Umount.TermTimeout != 3*time.Second || spec.Umount.KillTimeout != time.Second {
		t.Fatalf("resolved unmount timeouts = %+v", spec.Umount)
	}

	if spec, issues, hasMount := ResolveConfiguredSpec(cfg, "observed-only"); len(issues) > 0 || hasMount || spec.Name != "" || spec.Path != "" {
		t.Fatalf("storage without mount = %+v issues=%v hasMount=%t", spec, issues, hasMount)
	}
	if spec, issues, hasMount := ResolveConfiguredSpec(cfg, "unknown"); len(issues) == 0 || hasMount || spec.Name != "" || spec.Path != "" {
		t.Fatalf("unknown storage = %+v issues=%v hasMount=%t", spec, issues, hasMount)
	}
}

func TestEphemeralSpecNormalizesPathAndID(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		wantPath string
		wantID   string
	}{
		{name: "parent and duplicate separators", path: "/mnt//backup/../Daily Data/", wantPath: "/mnt/Daily Data", wantID: "mnt_Daily_Data"},
		{name: "root", path: "/./", wantPath: "/", wantID: rootMountID},
		{name: "identifier characters", path: "/srv/app.v1_data-2", wantPath: "/srv/app.v1_data-2", wantID: "srv_app.v1_data-2"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			spec := EphemeralSpec(test.path)
			if spec.Path != test.wantPath || spec.Name != test.wantID {
				t.Fatalf("EphemeralSpec(%q) = path %q name %q; want path %q name %q", test.path, spec.Path, spec.Name, test.wantPath, test.wantID)
			}
			if got := idForPath(test.path); got != test.wantID {
				t.Fatalf("idForPath(%q) = %q, want %q", test.path, got, test.wantID)
			}
			if !spec.Refcount || spec.Umount != defaultUmountSpec() {
				t.Fatalf("EphemeralSpec(%q) defaults = refcount %t umount %+v", test.path, spec.Refcount, spec.Umount)
			}
		})
	}
}

func TestUsersWithLookupStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled before the scan begins

	procs, err := usersWithLookup(ctx, "/nonexistent-mount", nil)
	if err == nil {
		t.Fatal("usersWithLookup returned nil error for a cancelled context; want context.Canceled")
	}
	if len(procs) != 0 {
		t.Fatalf("usersWithLookup returned %d processes; want none for a cancelled scan", len(procs))
	}
}

func TestPidUsesPathHonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// The current process always uses /; a cancelled context must abort before readlink.
	matches, err := pidUsesMounts(ctx, os.Getpid(), []string{"/"})
	if err == nil {
		t.Fatal("pidUsesMounts must return an error when the context is cancelled")
	}
	if len(matches) != 0 {
		t.Fatalf("pidUsesMounts must stop immediately when the context is cancelled; got %d matches", len(matches))
	}
}

func TestAcquireRefcountMountsOnlyOnFirstUse(t *testing.T) {
	mounted := false
	runner := &fakeRunner{mounted: &mounted}
	c := testController(t, &mounted, runner)
	spec := EphemeralSpec("/mnt/backup")

	for i := range 2 {
		if _, err := c.Acquire(context.Background(), spec); err != nil {
			t.Fatalf("Acquire #%d: %v", i+1, err)
		}
	}

	status, err := c.ReadStatus(spec)
	if err != nil {
		t.Fatalf("ReadStatus: %v", err)
	}
	if status.Refcount != 2 || !status.Mounted {
		t.Fatalf("status = %+v, want mounted refcount=2", status)
	}
	if got := strings.Join(runner.calls, "|"); got != "mount /mnt/backup" {
		t.Fatalf("commands = %q, want one mount", got)
	}
}

// mount(8) exits 0 for a nofail entry whose device is absent and for an NFS bg
// mount: a caller told "mounted" would write into the filesystem below.
func TestAcquireFailsWhenNothingGotMounted(t *testing.T) {
	mounted := false
	c := testController(t, &mounted, &fakeRunner{mounted: &mounted, skips: true})
	spec := EphemeralSpec("/mnt/backup")
	// Another caller's count, taken before the filesystem went away.
	if err := c.writeState(spec, State{Refcount: 1}); err != nil {
		t.Fatal(err)
	}

	res, err := c.Acquire(t.Context(), spec)
	if err == nil || !strings.Contains(err.Error(), "nothing is mounted there") {
		t.Fatalf("Acquire = %+v, %v; want a failure for an empty mount point", res, err)
	}
	if status, err := c.ReadStatus(spec); err != nil || status.Refcount != 1 || status.Mounted {
		t.Fatalf("status = %+v, %v; want the previous count of 1", status, err)
	}
}

func TestReadStatusesSamplesMountTableOnce(t *testing.T) {
	calls := 0
	c := Controller{
		Runtime: t.TempDir(),
		Mounts: func() ([]checks.Mount, error) {
			calls++
			return []checks.Mount{{MountPoint: "/mnt/backup"}}, nil
		},
	}
	specs := []Spec{
		{Name: "backup", Path: "/mnt/backup"},
		{Name: "archive", Path: "/mnt/archive"},
	}

	statuses, errs := c.ReadStatuses(specs)
	if calls != 1 {
		t.Fatalf("mount sampler calls = %d, want 1", calls)
	}
	if len(statuses) != len(specs) || len(errs) != len(specs) {
		t.Fatalf("ReadStatuses() returned %d statuses and %d errors, want %d each", len(statuses), len(errs), len(specs))
	}
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("ReadStatuses() errors = %v", errs)
	}
	if !statuses[0].Mounted || statuses[0].State != mountStateActive {
		t.Fatalf("backup status = %+v, want active", statuses[0])
	}
	if statuses[1].Mounted || statuses[1].State != mountStateInactive {
		t.Fatalf("archive status = %+v, want inactive", statuses[1])
	}
}

func TestReadStatusesReturnsSamplerErrorForEverySpec(t *testing.T) {
	wantErr := errors.New("read mount table")
	c := Controller{
		Runtime: t.TempDir(),
		Mounts:  func() ([]checks.Mount, error) { return nil, wantErr },
	}
	specs := []Spec{{Name: "backup", Path: "/mnt/backup"}, {Name: "archive", Path: "/mnt/archive"}}

	statuses, errs := c.ReadStatuses(specs)
	if len(statuses) != len(specs) || len(errs) != len(specs) {
		t.Fatalf("ReadStatuses() returned %d statuses and %d errors, want %d each", len(statuses), len(errs), len(specs))
	}
	for i, err := range errs {
		if !errors.Is(err, wantErr) {
			t.Fatalf("error[%d] = %v, want %v", i, err, wantErr)
		}
	}
}

func TestFstabEntriesParsesEscapedMountpoints(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fstab")
	body := "# comment\n" +
		"UUID=backup /mnt/backup ext4 defaults,noauto 0 2\n" +
		"/dev/sdb1 /srv/My\\040Data xfs nofail 0 2\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := FstabEntries(path)
	if err != nil {
		t.Fatalf("FstabEntries: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %+v, want two", entries)
	}
	if entries[0].Path != "/mnt/backup" || entries[0].FSType != "ext4" {
		t.Fatalf("first entry = %+v", entries[0])
	}
	if entries[1].Path != "/srv/My Data" || entries[1].Source != "/dev/sdb1" {
		t.Fatalf("escaped entry = %+v", entries[1])
	}
}

func TestReleaseUnmountsOnlyWhenRefcountReachesZero(t *testing.T) {
	mounted := false
	runner := &fakeRunner{mounted: &mounted}
	c := testController(t, &mounted, runner)
	spec := EphemeralSpec("/mnt/backup")

	if _, err := c.Acquire(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Acquire(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if res, err := c.ReleaseWithOptions(context.Background(), spec, ReleaseOptions{}); err != nil || res.Refcount != 1 || !mounted {
		t.Fatalf("first Release = %+v/%v mounted=%t, want refcount=1 mounted", res, err, mounted)
	}
	if res, err := c.ReleaseWithOptions(context.Background(), spec, ReleaseOptions{}); err != nil || res.Refcount != 0 || mounted {
		t.Fatalf("second Release = %+v/%v mounted=%t, want refcount=0 unmounted", res, err, mounted)
	}
	if got := strings.Join(runner.calls, "|"); got != "mount /mnt/backup|umount /mnt/backup" {
		t.Fatalf("commands = %q", got)
	}
}

func TestReleaseSaysWhyItFailedAfterUnmounting(t *testing.T) {
	mounted := true
	c := testController(t, &mounted, &fakeRunner{mounted: &mounted})
	spec := EphemeralSpec("/mnt/backup")
	// A directory where the temporary file goes blocks the write of the state.
	if err := os.MkdirAll(c.statePath(spec)+tmpFileExt, 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := c.ReleaseWithOptions(context.Background(), spec, ReleaseOptions{})
	if err == nil || mounted {
		t.Fatalf("Release = %+v/%v mounted=%t, want an unmounted path and an error", res, err, mounted)
	}
	if res.Status != ResultFailed || !strings.Contains(res.Message, err.Error()) {
		t.Fatalf("Release = %+v, want failed with the reason %q", res, err)
	}
}

func TestReleaseRefusesRootMount(t *testing.T) {
	mounted := true
	runner := &fakeRunner{mounted: &mounted}
	c := testController(t, &mounted, runner)
	discovered := 0
	c.DiscoverUsers = func(string) ([]process.Process, error) {
		discovered++
		return []process.Process{{PID: 123}}, nil
	}
	spec := EphemeralSpec("/")
	// Two earlier `mount /`: a release that only lowered the count would answer ok.
	if err := c.writeState(spec, State{Refcount: 2}); err != nil {
		t.Fatal(err)
	}

	res, err := c.ReleaseWithOptions(context.Background(), spec, ReleaseOptions{})
	if err == nil {
		t.Fatal("Release / succeeded")
	}
	if res.Status != ResultFailed || res.Action != ActionUmount || !res.Mounted {
		t.Fatalf("Release / = %+v, want failed mounted umount result", res)
	}
	if !strings.Contains(res.Message, "root filesystem cannot be unmounted") {
		t.Fatalf("Release / message = %q", res.Message)
	}
	if len(runner.calls) != 0 || discovered != 0 {
		t.Fatalf("commands=%v discovered=%d, want no umount, blockers or signals", runner.calls, discovered)
	}
}

func TestAcquireRequiresFstabWhenMounting(t *testing.T) {
	mounted := false
	runner := &fakeRunner{mounted: &mounted}
	c := testController(t, &mounted, runner)
	c.InFstab = func(string) (bool, error) { return false, nil }

	if _, err := c.Acquire(context.Background(), EphemeralSpec("/mnt/backup")); err == nil {
		t.Fatal("Acquire without fstab entry succeeded")
	}
	if len(runner.calls) != 0 {
		t.Fatalf("commands = %v, want none", runner.calls)
	}
}

func TestStateIDScrubsConfiguredName(t *testing.T) {
	got := stateID(Spec{Name: "../escape"})
	if got == ".." || strings.Contains(got, "/") || strings.Contains(got, `\`) {
		t.Fatalf("stateID = %q, want simple safe filename", got)
	}
}

// Distinct mounts must never share a refcount file or operation lock.
func TestStateIDIsInjectiveAcrossMounts(t *testing.T) {
	specs := []Spec{
		EphemeralSpec("/mnt/a/b"),
		EphemeralSpec("/mnt/a_b"),
		EphemeralSpec("/mnt/a%2Fb"),
		EphemeralSpec("/backup"),
		{Name: "backup", Path: "/srv/backup"},
		{Name: "mnt_a_b", Path: "/srv/x"},
		{Name: "a:b", Path: "/srv/y"},
		{Name: "a_b", Path: "/srv/z"},
	}
	seen := map[string]string{}
	for _, spec := range specs {
		id := stateID(spec)
		if strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
			t.Fatalf("stateID(%+v) = %q, want a simple filename", spec, id)
		}
		key := spec.Name + "|" + spec.Path
		if other, dup := seen[id]; dup {
			t.Fatalf("stateID %q shared by %s and %s", id, other, key)
		}
		seen[id] = key
	}
	if got := stateID(Spec{Name: "nfs_data-1.x", Path: "/srv/data"}); got != "nfs_data-1.x" {
		t.Fatalf("stateID of a plain configured name = %q, want it unchanged", got)
	}
}

// The reported scenario: releasing one of two colliding ephemeral mounts must
// not consume the other's reference and must actually unmount it.
func TestReleaseDoesNotShareRefcountWithCollidingPath(t *testing.T) {
	mountedAB, mountedA := true, true
	runner := &fakeRunner{mounted: &mountedA}
	c := testController(t, &mountedA, runner)
	c.Mounts = func() ([]checks.Mount, error) {
		var out []checks.Mount
		if mountedAB {
			out = append(out, checks.Mount{MountPoint: "/mnt/a/b"})
		}
		if mountedA {
			out = append(out, checks.Mount{MountPoint: "/mnt/a_b"})
		}
		return out, nil
	}
	c.InFstab = func(string) (bool, error) { return true, nil }
	if _, err := c.Acquire(context.Background(), EphemeralSpec("/mnt/a/b")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Acquire(context.Background(), EphemeralSpec("/mnt/a_b")); err != nil {
		t.Fatal(err)
	}
	res, err := c.ReleaseWithOptions(context.Background(), EphemeralSpec("/mnt/a_b"), ReleaseOptions{})
	if err != nil {
		t.Fatalf("Release: %v", err)
	}
	if res.Message == mountMessageRefcountReleasedInUse || res.Refcount != 0 {
		t.Fatalf("Release = %+v, want the last reference of /mnt/a_b released", res)
	}
}

// A persisted state for another path is never adopted as this mount's count.
func TestReadStateRejectsStateOfAnotherPath(t *testing.T) {
	mounted := true
	c := testController(t, &mounted, &fakeRunner{mounted: &mounted})
	spec := Spec{Name: "backup", Path: "/srv/backup", Refcount: true}
	if err := c.writeState(Spec{Name: "backup", Path: "/srv/old-backup"}, State{Refcount: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.readState(spec); err == nil || !strings.Contains(err.Error(), "/srv/old-backup") {
		t.Fatalf("readState error = %v, want refusal naming the other path", err)
	}
}

// State written under the previous (lossy) identifier is still honoured for
// the same path, so an upgrade does not drop a live reference count.
func TestReadStateAdoptsLegacyStateForSamePath(t *testing.T) {
	mounted := true
	c := testController(t, &mounted, &fakeRunner{mounted: &mounted})
	spec := EphemeralSpec("/mnt/data")
	dir := mountStateDir(c.runtime())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(dir, "mnt_data"+stateFileExt)
	if err := os.WriteFile(legacy, []byte(`{"name":"mnt_data","path":"/mnt/data","refcount":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := c.readState(spec)
	if err != nil || state.Refcount != 2 {
		t.Fatalf("readState = %+v, %v; want the legacy refcount 2", state, err)
	}
	if err := c.writeState(spec, state); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy state should be retired after the new state is written, err=%v", err)
	}
	other := EphemeralSpec("/mnt_data")
	if err := os.WriteFile(legacy, []byte(`{"name":"mnt_data","path":"/mnt/data","refcount":5}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if state, err := c.readState(other); err != nil || state.Refcount != 0 {
		t.Fatalf("readState(%s) = %+v, %v; must not adopt another path's legacy state", other.Path, state, err)
	}
}

func TestReleaseBusyWithoutLazyReportsBlockers(t *testing.T) {
	mounted := true
	runner := &fakeRunner{mounted: &mounted, busy: true}
	c := testController(t, &mounted, runner)
	c.DiscoverUsers = func(string) ([]process.Process, error) {
		return []process.Process{{PID: 123, Exe: "/usr/bin/rsync", ExeOK: true, UID: 1000}}, nil
	}

	res, err := c.ReleaseWithOptions(context.Background(), EphemeralSpec("/mnt/backup"), ReleaseOptions{})
	if err == nil {
		t.Fatal("Release busy mount succeeded")
	}
	if len(res.Blockers) != 1 || !mounted {
		t.Fatalf("Release = %+v mounted=%t, want blocker and mounted", res, mounted)
	}
}

func TestBlockersScansOnlyWhenMounted(t *testing.T) {
	mounted := false
	runner := &fakeRunner{mounted: &mounted}
	c := testController(t, &mounted, runner)
	scans := 0
	c.DiscoverUsers = func(string) ([]process.Process, error) {
		scans++
		return []process.Process{{PID: 123, User: "backup"}}, nil
	}
	spec := EphemeralSpec("/mnt/backup")

	blockers, err := c.Blockers(context.Background(), spec)
	if err != nil {
		t.Fatalf("Blockers unmounted: %v", err)
	}
	if len(blockers) != 0 || scans != 0 {
		t.Fatalf("unmounted blockers=%+v scans=%d, want no scan", blockers, scans)
	}

	mounted = true
	blockers, err = c.Blockers(context.Background(), spec)
	if err != nil {
		t.Fatalf("Blockers mounted: %v", err)
	}
	if len(blockers) != 1 || blockers[0].PID != 123 || scans != 1 {
		t.Fatalf("mounted blockers=%+v scans=%d", blockers, scans)
	}
}

// assertReleaseBusyDiscoveryError drives a busy mount whose blocker discovery
// fails with discErr and asserts Release errors, surfacing wantMsg.
func assertReleaseBusyDiscoveryError(t *testing.T, discErr error, wantMsg string) {
	t.Helper()
	mounted := true
	runner := &fakeRunner{mounted: &mounted, busy: true}
	c := testController(t, &mounted, runner)
	c.DiscoverUsers = func(string) ([]process.Process, error) { return nil, discErr }

	res, err := c.ReleaseWithOptions(context.Background(), EphemeralSpec("/mnt/backup"), ReleaseOptions{})
	if err == nil {
		t.Fatal("Release busy mount succeeded")
	}
	if !strings.Contains(res.Message, wantMsg) {
		t.Fatalf("Release message = %q, want %q", res.Message, wantMsg)
	}
}

func TestReleaseBusySurfacesCanceledDiscoveryError(t *testing.T) {
	assertReleaseBusyDiscoveryError(t, context.Canceled, "could not enumerate blockers: cancelled")
}

func TestReleaseBusySurfacesDiscoveryError(t *testing.T) {
	assertReleaseBusyDiscoveryError(t, errors.New("read /proc: permission denied"), "could not enumerate blockers")
}

// umount(8) exits 32 for a busy mount and for a refused request alike, and
// translates its messages: only what it said tells the operator which it was.
func TestReleaseSaysWhyUmountFailed(t *testing.T) {
	exited := errors.New("run umount: exit code 32")
	rsync := []process.Process{{PID: 123, Exe: "/usr/bin/rsync", ExeOK: true, UID: 1000}}
	for _, tc := range []struct {
		name     string
		res      execx.Result
		err      error
		blockers []process.Process
		want     string
	}{
		{name: "not root", res: execx.Result{ExitCode: 32, Stderr: "umount: /mnt/backup: must be superuser to unmount.\n"}, err: exited,
			want: "umount /mnt/backup: exit code 32: umount: /mnt/backup: must be superuser to unmount."},
		{name: "timeout", res: execx.Result{ExitCode: execx.ExitCodeRunFailure}, err: context.DeadlineExceeded,
			want: "umount /mnt/backup: timeout after 30s"},
		{name: "busy without a visible blocker", res: execx.Result{ExitCode: 32, Stderr: "umount: /mnt/backup: target is busy.\n"}, err: exited,
			want: "mount is busy: umount /mnt/backup: exit code 32: umount: /mnt/backup: target is busy."},
		{name: "busy in another language", res: execx.Result{ExitCode: 32, Stderr: "umount: /mnt/backup: el destino está ocupado.\n"}, err: exited, blockers: rsync,
			want: "mount is busy: umount /mnt/backup: exit code 32: umount: /mnt/backup: el destino está ocupado."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mounted := true
			c := testController(t, &mounted, nil)
			c.Runner = execxtest.Fixed(tc.res, tc.err)
			c.DiscoverUsers = func(string) ([]process.Process, error) { return tc.blockers, nil }

			res, err := c.ReleaseWithOptions(t.Context(), EphemeralSpec("/mnt/backup"), ReleaseOptions{})
			if err == nil || res.Message != tc.want || !res.Mounted || len(res.Blockers) != len(tc.blockers) {
				t.Fatalf("Release = %+v, %v; want %q", res, err, tc.want)
			}
		})
	}
}

// umount(8) detaches the topmost filesystem of a stack and exits 0. The path is
// not released, and the escalation allowed for the first one stays off the next.
func TestReleaseReportsAFilesystemMountedBelow(t *testing.T) {
	mounted := true
	runner := &fakeRunner{mounted: &mounted, below: 1}
	c := testController(t, &mounted, runner)
	spec := EphemeralSpec("/mnt/backup")

	res, err := c.ReleaseWithOptions(t.Context(), spec, ReleaseOptions{AllowForce: true, AllowLazy: true})
	if err == nil || !res.Mounted || !strings.Contains(res.Message, "another filesystem is still mounted at /mnt/backup") {
		t.Fatalf("Release = %+v, %v; want the remaining filesystem reported", res, err)
	}
	if got := strings.Join(runner.calls, "|"); got != "umount /mnt/backup" {
		t.Fatalf("commands = %q, want one umount and no escalation", got)
	}
	if res, err := c.ReleaseWithOptions(t.Context(), spec, ReleaseOptions{}); err != nil || res.Mounted {
		t.Fatalf("second Release = %+v, %v; want the path unmounted", res, err)
	}
}

// assertReleaseUnmountsWith drives a busy mount released under opts and asserts the
// mount is gone, flag(res) holds, and the exact umount command sequence ran.
func assertReleaseUnmountsWith(t *testing.T, runnerForce bool, opts ReleaseOptions, flag func(Result) bool, wantCommands string) {
	t.Helper()
	mounted := true
	runner := &fakeRunner{mounted: &mounted, busy: true, force: runnerForce}
	c := testController(t, &mounted, runner)

	res, err := c.ReleaseWithOptions(context.Background(), EphemeralSpec("/mnt/backup"), opts)
	if err != nil {
		t.Fatalf("Release: %v", err)
	}
	if !flag(res) || mounted {
		t.Fatalf("Release = %+v mounted=%t, want unmounted with flag set", res, mounted)
	}
	if got := strings.Join(runner.calls, "|"); got != wantCommands {
		t.Fatalf("commands = %q, want %q", got, wantCommands)
	}
}

func TestReleaseAllowsLazyOnlyWhenExplicit(t *testing.T) {
	assertReleaseUnmountsWith(t, false, ReleaseOptions{AllowLazy: true},
		func(r Result) bool { return r.Lazy }, "umount /mnt/backup|umount -l /mnt/backup")
}

func TestReleaseAllowsForceOnlyWhenRequested(t *testing.T) {
	assertReleaseUnmountsWith(t, true, ReleaseOptions{AllowForce: true},
		func(r Result) bool { return r.Forced }, "umount /mnt/backup|umount -f /mnt/backup")
}

func TestReleaseSignalsOnlyWithKillPolicy(t *testing.T) {
	mounted := true
	signalled := 0
	runner := &fakeRunner{mounted: &mounted, busy: true, signalled: &signalled}
	c := testController(t, &mounted, runner)
	sig := &fakeSignaler{}
	c.Signaler = sig
	c.ResolveUser = func(name string) (uint32, bool) {
		if name == "backup" {
			return 1000, true
		}
		return 0, false
	}
	c.DiscoverUsers = func(string) ([]process.Process, error) {
		if sig.calls > 0 {
			signalled = sig.calls
			return nil, nil
		}
		return []process.Process{{PID: 123, Exe: "/usr/bin/rsync", ExeOK: true, UID: 1000}}, nil
	}
	spec := EphemeralSpec("/mnt/backup")
	spec.KillOnlyIf = process.NewKillSelector([]string{"backup"}, []string{"/usr/bin/rsync"})

	res, err := c.ReleaseWithOptions(context.Background(), spec, ReleaseOptions{KillBlockers: true})
	if err != nil {
		t.Fatalf("Release with signalling: %v", err)
	}
	if sig.calls == 0 || mounted {
		t.Fatalf("signals=%d mounted=%t res=%+v, want signalled and unmounted", sig.calls, mounted, res)
	}
}

// A mount that goes away on its own once its blocker ends (a FUSE daemon, an
// automounter) makes the umount after the signal fail with "not mounted": the
// release still reached its goal.
func TestReleaseAfterSignalAcceptsAMountAlreadyGone(t *testing.T) {
	mounted := true
	runner := &fakeRunner{mounted: &mounted, busy: true}
	c := testController(t, &mounted, runner)
	sig := &fakeSignaler{}
	c.Signaler = sig
	c.ResolveUser = func(name string) (uint32, bool) { return 1000, name == "backup" }
	c.DiscoverUsers = func(string) ([]process.Process, error) {
		if sig.calls > 0 {
			mounted = false
			return nil, nil
		}
		return []process.Process{{PID: 123, Exe: "/usr/bin/rsync", ExeOK: true, UID: 1000}}, nil
	}
	spec := EphemeralSpec("/mnt/backup")
	spec.KillOnlyIf = process.NewKillSelector([]string{"backup"}, []string{"/usr/bin/rsync"})

	res, err := c.ReleaseWithOptions(t.Context(), spec, ReleaseOptions{KillBlockers: true})
	if err != nil || res.Status != ResultOK || res.Mounted || len(res.Signalled) != 1 {
		t.Fatalf("Release = %+v err=%v, want unmounted after the signal", res, err)
	}
}

// The production signaler refuses a target without its kernel start time, so a
// blocker built from /proc must carry it or --kill-blockers can never signal.
func TestMountUserProcessCarriesStartTicks(t *testing.T) {
	id := process.Identity{PID: 123, StartTicks: 884512, StartTicksOK: true, UID: 1000, Exe: "/usr/bin/rsync", ExeOK: true}
	if got := mountUserProcess(id); got.StartTicks != 884512 || got.Exe != id.Exe || !got.ExeOK || got.UID != id.UID {
		t.Fatalf("mountUserProcess = %+v, want start ticks and exact identity", got)
	}
	id.StartTicksOK = false
	if got := mountUserProcess(id); got.StartTicks != 0 {
		t.Fatalf("StartTicks = %d with unreadable stat, want 0 (never signalable)", got.StartTicks)
	}
}

type failingSignaler struct{ calls int }

func (s *failingSignaler) SignalProcess(context.Context, process.Process, syscall.Signal) error {
	s.calls++
	return errors.New("signal identity changed or unavailable")
}

func TestReleaseReportsSignalFailures(t *testing.T) {
	mounted := true
	runner := &fakeRunner{mounted: &mounted, busy: true}
	c := testController(t, &mounted, runner)
	sig := &failingSignaler{}
	c.Signaler = sig
	c.ResolveUser = func(name string) (uint32, bool) { return 1000, name == "backup" }
	c.DiscoverUsers = func(string) ([]process.Process, error) {
		return []process.Process{{PID: 123, StartTicks: 7, Exe: "/usr/bin/rsync", ExeOK: true, UID: 1000}}, nil
	}
	spec := EphemeralSpec("/mnt/backup")
	spec.KillOnlyIf = process.NewKillSelector([]string{"backup"}, []string{"/usr/bin/rsync"})

	res, err := c.ReleaseWithOptions(context.Background(), spec, ReleaseOptions{KillBlockers: true})
	if err == nil || !mounted || sig.calls == 0 {
		t.Fatalf("Release = %+v err=%v mounted=%t calls=%d, want busy failure after attempted signal", res, err, mounted, sig.calls)
	}
	if !strings.Contains(res.Message, "signal failed: pid 123") || !strings.Contains(err.Error(), "signal identity changed") {
		t.Fatalf("message = %q err=%v, want signal failure surfaced", res.Message, err)
	}
}

func TestReleaseKillBlockersRequiresSelector(t *testing.T) {
	mounted := true
	runner := &fakeRunner{mounted: &mounted, busy: true}
	c := testController(t, &mounted, runner)
	c.DiscoverUsers = func(string) ([]process.Process, error) {
		return []process.Process{{PID: 123, Exe: "/usr/bin/rsync", ExeOK: true, UID: 1000}}, nil
	}

	res, err := c.ReleaseWithOptions(context.Background(), EphemeralSpec("/mnt/backup"), ReleaseOptions{KillBlockers: true})
	if err == nil {
		t.Fatal("Release with kill blockers and no selector succeeded")
	}
	if res.Message != MessageKillSelectorRequired || len(res.Blockers) != 1 {
		t.Fatalf("Release = %+v, want selector error with blockers", res)
	}
}

type slowMountRunner struct{}

func (slowMountRunner) Run(ctx context.Context, name string, _ ...string) (execx.Result, error) {
	<-ctx.Done()
	return execx.Result{ExitCode: -1}, fmt.Errorf("run %s: %w", name, ctx.Err())
}

func TestControllerRunTimeoutMessage(t *testing.T) {
	c := Controller{Runner: slowMountRunner{}, CommandTimeout: time.Millisecond}
	err := c.run(context.Background(), ActionUmount, "/mnt/backup")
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

// A blocker that ignores TERM holds an unmount for its whole term_timeout. The
// lock must outlive that wait: expired, another action would reclaim it from a
// live owner and overwrite the refcount.
func TestMountLockOutlivesTheOperationBudget(t *testing.T) {
	mounted := true
	c := testController(t, &mounted, &fakeRunner{mounted: &mounted})
	spec := EphemeralSpec("/mnt/backup")
	spec.Umount.TermTimeout = 30 * time.Minute

	var ttl time.Duration
	sample := c.Mounts
	c.Mounts = func() ([]checks.Mount, error) {
		ttl = heldLockTTL(t, c.Runtime)
		return sample()
	}
	if _, err := c.ReleaseWithOptions(context.Background(), spec, ReleaseOptions{}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if budget := c.OperationBudget(spec); ttl <= budget {
		t.Fatalf("lock TTL = %s, want more than the operation budget %s", ttl, budget)
	}
}

// heldLockTTL reads the lifetime of the one mount operation lock held now.
func heldLockTTL(t *testing.T, runtime string) time.Duration {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(mountOpsDir(runtime), "*.lock"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("lock files = %v, %v, want one", paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		CreatedAt time.Time `json:"created_at"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(data, &lock); err != nil {
		t.Fatal(err)
	}
	return lock.ExpiresAt.Sub(lock.CreatedAt)
}

// A stale mount operation lock the controller reclaims reaches OnLockReclaimed,
// so every path that mounts or unmounts can audit it.
func TestWithLockReportsReclaimedStaleLock(t *testing.T) {
	mounted := false
	runner := &fakeRunner{mounted: &mounted}
	c := testController(t, &mounted, runner)
	spec := EphemeralSpec("/mnt/backup")
	stale := locks.NewOperationLocker(mountOpsDir(c.Runtime))
	stale.Now = func() time.Time { return time.Now().Add(-2 * time.Hour) }
	if _, err := stale.Acquire(stateID(spec), time.Hour); err != nil {
		t.Fatal(err)
	}
	var reclaimed []string
	c.OnLockReclaimed = func(got Spec, reason string) { reclaimed = append(reclaimed, got.Path+":"+reason) }
	if _, err := c.Acquire(t.Context(), spec); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if len(reclaimed) != 1 || reclaimed[0] != "/mnt/backup:expired" {
		t.Fatalf("reclaims = %v", reclaimed)
	}
}

// An automount point (x-systemd.automount or an autofs direct map) keeps its
// autofs trigger in the mount table while the real filesystem is absent.
func TestAutofsTriggerAloneIsNotMounted(t *testing.T) {
	mounted := false
	runner := &fakeRunner{mounted: &mounted}
	c := testController(t, &mounted, runner)
	c.Mounts = func() ([]checks.Mount, error) {
		table := []checks.Mount{{MountPoint: "/mnt/backup", FSType: checks.FSTypeAutofs}}
		if mounted {
			table = append(table, checks.Mount{MountPoint: "/mnt/backup", FSType: "nfs4"})
		}
		return table, nil
	}
	spec := EphemeralSpec("/mnt/backup")

	status, err := c.ReadStatus(spec)
	if err != nil || status.Mounted || status.State != mountStateInactive {
		t.Fatalf("ReadStatus = %+v, %v; want inactive with only the autofs trigger", status, err)
	}
	if res, err := c.ReleaseWithOptions(context.Background(), spec, ReleaseOptions{}); err != nil || res.Message != mountMessageAlreadyUnmounted {
		t.Fatalf("Release = %+v, %v; want already unmounted", res, err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("commands = %q, want no umount of the automount point", runner.calls)
	}

	if res, err := c.Acquire(context.Background(), spec); err != nil || !res.Mounted {
		t.Fatalf("Acquire = %+v, %v; want mounted", res, err)
	}
	if status, err := c.ReadStatus(spec); err != nil || !status.Mounted {
		t.Fatalf("ReadStatus after mount = %+v, %v; want mounted over the trigger", status, err)
	}
	if _, err := c.ReleaseWithOptions(context.Background(), spec, ReleaseOptions{}); err != nil {
		t.Fatalf("Release after mount: %v", err)
	}
	if got := strings.Join(runner.calls, "|"); got != "mount /mnt/backup|umount /mnt/backup" {
		t.Fatalf("commands = %q, want one mount and one umount of the real filesystem", got)
	}
}

// A file mapped after its descriptor was closed still keeps the mount busy.
func TestPidUsesMountsSeesMappedFileWithoutDescriptor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mapped")
	if err := os.WriteFile(path, []byte("mapped"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, len("mapped"), syscall.PROT_READ, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		t.Fatalf("mmap: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Munmap(data) })

	matches, err := pidUsesMounts(context.Background(), os.Getpid(), []string{dir})
	if err != nil || len(matches) != 1 || matches[0] != dir {
		t.Fatalf("pidUsesMounts = %v, %v; want the mount holding the mapping", matches, err)
	}
}

func TestPidUsesMountsSeesExecutable(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exeDir := filepath.Dir(exe)
	matches, err := pidUsesMounts(context.Background(), os.Getpid(), []string{exeDir})
	if err != nil || len(matches) != 1 || matches[0] != exeDir {
		t.Fatalf("pidUsesMounts = %v, %v; want the mount holding the executable", matches, err)
	}
}

func TestMappedMountMatchesParsesPathnames(t *testing.T) {
	listing := "" +
		"55d0c0a00000-55d0c0a21000 rw-p 00000000 00:00 0                          [heap]\n" +
		"7f1c2a000000-7f1c2a021000 rw-p 00000000 00:00 0 \n" +
		"7f1c2b000000-7f1c2b100000 r-xp 00000000 08:01 1234                       /mnt/backup/lib/libfoo.so\n" +
		"7f1c2c000000-7f1c2c001000 r--s 00000000 08:01 99                         /srv/My Data/cache.db (deleted)\n" +
		"7f1c2d000000-7f1c2d001000 r--p 00000000 08:01 7                          /mnt/backupx/other\n" +
		"7ffd1a000000-7ffd1a021000 rw-p 00000000 00:00 0                          [stack]"
	matches := map[string]struct{}{}
	mappedMountMatches(listing, []string{"/mnt/backup", "/srv/My Data", "/opt"}, matches)
	got := slices.Sorted(maps.Keys(matches))
	if want := []string{"/mnt/backup", "/srv/My Data"}; !slices.Equal(got, want) {
		t.Fatalf("matches = %q, want %q", got, want)
	}
}
