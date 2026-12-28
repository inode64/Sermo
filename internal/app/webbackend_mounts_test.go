package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/mountctl"
	"sermo/internal/notify"
	"sermo/internal/process"
	"sermo/internal/state"
	"sermo/internal/web"
)

type webMountRunner struct {
	mounted   *bool
	busy      bool
	signalled *int
	calls     []string
}

func (r *webMountRunner) Run(_ context.Context, name string, args ...string) (execx.Result, error) {
	r.calls = append(r.calls, strings.Join(append([]string{name}, args...), " "))
	switch name {
	case "mount":
		*r.mounted = true
		return execx.Result{}, nil
	case "umount":
		if r.busy && (r.signalled == nil || *r.signalled == 0) {
			return execx.Result{ExitCode: 32}, errors.New("run umount: exit code 32")
		}
		*r.mounted = false
		return execx.Result{}, nil
	default:
		return execx.Result{}, fmt.Errorf("unexpected command %s", name)
	}
}

type webMountSignaler struct {
	signalled *int
}

func (s webMountSignaler) SignalProcess(context.Context, process.Process, syscall.Signal) error {
	(*s.signalled)++
	return nil
}

type fakeMountAlerter struct {
	called bool
}

func TestUniqueBlockerUsers(t *testing.T) {
	blockers := []process.Process{
		{User: " zed "},
		{User: ""},
		{User: "ana"},
		{User: "zed"},
		{User: "  "},
		{User: "bob"},
	}
	if got, want := uniqueBlockerUsers(blockers), []string{"ana", "bob", "zed"}; !slices.Equal(got, want) {
		t.Fatalf("uniqueBlockerUsers() = %v, want %v", got, want)
	}
}

func (a *fakeMountAlerter) AlertMountUsers(_ context.Context, _ mountctl.Spec, blockers []process.Process) (MountAlertDelivery, error) {
	a.called = true
	users := uniqueBlockerUsers(blockers)
	return MountAlertDelivery{Users: users}, nil
}

type blockingMountRunner struct {
	mu       sync.Mutex
	mounted  bool
	entered  chan struct{}
	released chan struct{}
}

func (r *blockingMountRunner) Run(_ context.Context, name string, args ...string) (execx.Result, error) {
	if name != "umount" || len(args) != 1 || args[0] != "/mnt/backup" {
		return execx.Result{}, fmt.Errorf("unexpected command %s %v", name, args)
	}
	r.entered <- struct{}{}
	<-r.released
	r.mu.Lock()
	r.mounted = false
	r.mu.Unlock()
	return execx.Result{}, nil
}

func (r *blockingMountRunner) Mounts() ([]checks.Mount, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.mounted {
		return nil, nil
	}
	return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
}

func TestWebBackendMounts(t *testing.T) {
	root := t.TempDir()
	runtime := filepath.Join(root, "run")
	cfg := &config.Config{
		Global: config.Global{Runtime: runtime, Raw: map[string]any{
			config.SectionEngine: map[string]any{config.EngineKeyRuntime: runtime},
			"watches": map[string]any{
				"mount-backup": map[string]any{
					"name":  "mount-backup",
					"check": map[string]any{"type": "storage", "path": "/mnt/backup", "mounted": true},
					"mount": map[string]any{},
				},
			},
		}},
	}
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		MountSampler: func() ([]checks.Mount, error) {
			return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
		},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	mounts := b.Mounts(context.Background())
	if len(mounts) != 1 {
		t.Fatalf("mounts = %+v, want one entry", mounts)
	}
	if mounts[0].Name != "mount-backup" || mounts[0].Path != "/mnt/backup" || !mounts[0].Mounted {
		t.Fatalf("mount = %+v", mounts[0])
	}
	if mounts[0].State != "active" || mounts[0].Refcount != 0 || !mounts[0].CanUmount {
		t.Fatalf("mount state/refcount = %+v", mounts[0])
	}
}

func TestWebBackendMountSpecRejectsStorageWithoutMount(t *testing.T) {
	cfg := &config.Config{Global: config.Global{Raw: map[string]any{
		"watches": map[string]any{
			"observed-only": map[string]any{
				"check": map[string]any{"type": "storage", "path": "/mnt/observed"},
			},
		},
	}}}
	b := &WebBackend{cfg: cfg}

	if spec, ok, msg := b.mountSpec("observed-only"); ok || spec.Name != "" || spec.Path != "" || msg != "storage watch observed-only has no mount block" {
		t.Fatalf("storage without mount spec=%+v ok=%t msg=%q", spec, ok, msg)
	}
	if spec, ok, msg := b.mountSpec("unknown"); ok || spec.Name != "" || spec.Path != "" || !strings.Contains(msg, "unknown storage watch") {
		t.Fatalf("unknown storage spec=%+v ok=%t msg=%q", spec, ok, msg)
	}
}

func TestWebBackendMountsUsesGenerationSpecsAndOneMountSample(t *testing.T) {
	runtime := t.TempDir()
	cfg := &config.Config{
		Global: config.Global{Runtime: runtime, Raw: map[string]any{
			config.SectionEngine: map[string]any{config.EngineKeyRuntime: runtime},
			"watches": map[string]any{
				"mount-archive": map[string]any{
					"check": map[string]any{"type": "storage", "path": "/mnt/archive", "mounted": true},
					"mount": map[string]any{},
				},
				"mount-backup": map[string]any{
					"check": map[string]any{"type": "storage", "path": "/mnt/backup", "mounted": true},
					"mount": map[string]any{},
				},
			},
		}},
	}
	mountSamples := 0
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		MountSampler: func() ([]checks.Mount, error) {
			mountSamples++
			return []checks.Mount{
				{MountPoint: "/mnt/archive", Device: "/dev/sdb1"},
				{MountPoint: "/mnt/backup", Device: "/dev/sdc1"},
			}, nil
		},
		MountDiscoverUsers: func(string) ([]process.Process, error) { return nil, nil },
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	delete(cfg.Global.Raw, "watches")

	mounts := b.Mounts(t.Context())
	if mountSamples != 1 {
		t.Fatalf("mount sampler calls = %d, want 1", mountSamples)
	}
	if len(mounts) != 2 {
		t.Fatalf("mounts = %+v, want specs materialized with backend generation", mounts)
	}
	if mounts[0].Name != "mount-archive" || mounts[1].Name != "mount-backup" {
		t.Fatalf("mount names = %q, %q, want mount-archive, mount-backup", mounts[0].Name, mounts[1].Name)
	}
}

func TestWebBackendMountTimeoutDoesNotUseCheckTimeout(t *testing.T) {
	b := &WebBackend{
		defaultTimeout:   10 * time.Second,
		operationTimeout: 90 * time.Second,
	}
	if got := b.mountTimeout(); got != mountctl.DefaultCommandTimeout {
		t.Fatalf("mountTimeout() = %s, want mount command default %s", got, mountctl.DefaultCommandTimeout)
	}

	b.operationTimeout = 5 * time.Second
	if got := b.mountTimeout(); got != 5*time.Second {
		t.Fatalf("mountTimeout() with smaller operation timeout = %s, want 5s", got)
	}
}

func TestWebBackendMountsIncludesUsageAndCaches(t *testing.T) {
	now := time.Unix(100, 0)
	calls := 0
	cfg := mountTestConfig(t)
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		Now: func() time.Time { return now },
		MountSampler: func() ([]checks.Mount, error) {
			return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
		},
		MountDiscoverUsers: func(path string) ([]process.Process, error) {
			calls++
			if path != "/mnt/backup" {
				t.Fatalf("MountDiscoverUsers path = %q, want /mnt/backup", path)
			}
			return []process.Process{{
				PID: 123, User: "backup", UID: 1000, Group: "backup", GID: 1000, Exe: "/usr/bin/rsync", ExeOK: true, Source: "mount",
			}}, nil
		},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	mounts := b.Mounts(context.Background())
	if calls != 1 {
		t.Fatalf("usage discovery calls = %d, want 1", calls)
	}
	if len(mounts) != 1 || len(mounts[0].Blockers) != 1 {
		t.Fatalf("mounts = %+v, want one blocker", mounts)
	}
	if !mounts[0].Blockers[0].Killable || mounts[0].Blockers[0].User != "backup" || mounts[0].Blockers[0].Group != "backup" {
		t.Fatalf("blocker = %+v, want policy-killable backup user", mounts[0].Blockers[0])
	}

	mounts = b.Mounts(context.Background())
	if calls != 1 || len(mounts) != 1 || len(mounts[0].Blockers) != 1 {
		t.Fatalf("cached mounts = %+v calls=%d, want cache hit with one blocker", mounts, calls)
	}
	now = now.Add(mountUsageTTL + time.Nanosecond)
	_ = b.Mounts(context.Background())
	if calls != 2 {
		t.Fatalf("usage discovery calls after ttl = %d, want 2", calls)
	}
}

func TestWebBackendMountUsageCacheIgnoresCancelledRequests(t *testing.T) {
	now := time.Unix(100, 0)
	calls := 0
	cfg := mountTestConfig(t)
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		Now: func() time.Time { return now },
		MountSampler: func() ([]checks.Mount, error) {
			return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
		},
		MountDiscoverUsers: func(string) ([]process.Process, error) {
			calls++
			return []process.Process{{
				PID: 123, User: "backup", UID: 1000, Group: "backup", GID: 1000, Exe: "/usr/bin/rsync", ExeOK: true, Source: "mount",
			}}, nil
		},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	// A cancelled request cannot probe blockers; it reports the cancellation
	// for its own viewer but must not cache it for everyone else.
	mounts := b.Mounts(cancelled)
	if calls != 0 || len(mounts) != 1 || mounts[0].BlockerError == "" {
		t.Fatalf("cancelled mounts = %+v calls=%d, want uncached blocker error", mounts, calls)
	}

	mounts = b.Mounts(context.Background())
	if calls != 1 || len(mounts) != 1 || mounts[0].BlockerError != "" || len(mounts[0].Blockers) != 1 {
		t.Fatalf("mounts after cancelled request = %+v calls=%d, want fresh probe with one blocker", mounts, calls)
	}

	// After expiry a cancelled request is served the previous complete usage
	// instead of replacing it with cancellation errors.
	now = now.Add(mountUsageTTL + time.Nanosecond)
	mounts = b.Mounts(cancelled)
	if calls != 1 || len(mounts) != 1 || mounts[0].BlockerError != "" || len(mounts[0].Blockers) != 1 {
		t.Fatalf("cancelled mounts after expiry = %+v calls=%d, want previous usage", mounts, calls)
	}
}

func TestWebBackendMountsReportsUsageError(t *testing.T) {
	cfg := mountTestConfig(t)
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		MountSampler: func() ([]checks.Mount, error) {
			return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
		},
		MountDiscoverUsers: func(string) ([]process.Process, error) {
			return nil, errors.New("proc scan failed")
		},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	mounts := b.Mounts(context.Background())
	if len(mounts) != 1 {
		t.Fatalf("mounts = %+v, want one entry", mounts)
	}
	if mounts[0].State != "active" || mounts[0].BlockerError != "proc scan failed" {
		t.Fatalf("mount = %+v, want active mount with blocker error", mounts[0])
	}
}

func TestWebBackendRootMountCannotUnmountOrScanBlockers(t *testing.T) {
	mounted := true
	signalled := 0
	scans := 0
	runner := &webMountRunner{mounted: &mounted}
	cfg := rootMountTestConfig(t)
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		ExecxRunner: runner,
		MountSampler: func() ([]checks.Mount, error) {
			return []checks.Mount{{MountPoint: "/", Device: "/dev/sda1"}}, nil
		},
		MountDiscoverUsers: func(string) ([]process.Process, error) {
			scans++
			return []process.Process{{
				PID: 1, User: "root", UID: 0, Exe: "/sbin/init", ExeOK: true, Source: "mount",
			}}, nil
		},
		MountSignaler: webMountSignaler{signalled: &signalled},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	reason := mountctl.UmountDisabledReason("/")

	mounts := b.Mounts(context.Background())
	if len(mounts) != 1 {
		t.Fatalf("mounts = %+v, want one root mount", mounts)
	}
	if mounts[0].CanUmount || mounts[0].UmountReason != reason || len(mounts[0].Blockers) != 0 {
		t.Fatalf("root mount = %+v, want unmount disabled without blockers", mounts[0])
	}
	if scans != 0 {
		t.Fatalf("root mount usage scans = %d, want none", scans)
	}

	blockers := b.MountBlockers(context.Background(), "mount-root")
	if !blockers.OK || blockers.CanUmount || blockers.CanKill || blockers.CanAlert || blockers.Message != reason || len(blockers.Blockers) != 0 {
		t.Fatalf("root blockers = %+v, want read-only disabled response", blockers)
	}
	res := b.MountAction(context.Background(), "mount-root", "umount", web.MountActionOptions{KillBlockers: true})
	if res.OK || res.Message != reason || !res.Mounted {
		t.Fatalf("root kill umount = %+v, want blocked mounted result", res)
	}
	alert := b.AlertMountUsers(context.Background(), "mount-root")
	if alert.OK || alert.Message != reason {
		t.Fatalf("root alert = %+v, want blocked alert", alert)
	}
	if len(runner.calls) != 0 || signalled != 0 || scans != 0 || !mounted {
		t.Fatalf("commands=%v signals=%d scans=%d mounted=%t, want no host action", runner.calls, signalled, scans, mounted)
	}
}

// mountBlockersBackend builds a WebBackend over cfg with a single /mnt/backup
// mount held by one backup rsync process, failing on setup warnings.
func mountBlockersBackend(t *testing.T, cfg *config.Config) *WebBackend {
	t.Helper()
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		MountSampler: func() ([]checks.Mount, error) {
			return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
		},
		MountDiscoverUsers: func(string) ([]process.Process, error) {
			return []process.Process{{
				PID: 123, User: "backup", UID: 1000, Group: "backup", GID: 1000, Exe: "/usr/bin/rsync", ExeOK: true, Source: "mount",
			}}, nil
		},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	return b
}

func TestWebBackendMountBlockersMarksPolicyKillable(t *testing.T) {
	cfg := mountTestConfig(t)
	b := mountBlockersBackend(t, cfg)
	res := b.MountBlockers(context.Background(), "mount-backup")
	if !res.OK || !res.CanUmount || !res.HasKillPolicy || !res.CanKill || !res.CanAlert || len(res.Blockers) != 1 {
		t.Fatalf("MountBlockers = %+v", res)
	}
	if !res.Blockers[0].Killable || res.Blockers[0].User != "backup" || res.Blockers[0].Group != "backup" {
		t.Fatalf("blocker = %+v, want policy-killable backup user", res.Blockers[0])
	}
}

func TestWebBackendMountBlockersShowsProcessesWithoutKillPolicy(t *testing.T) {
	cfg := mountTestConfig(t)
	watches, _ := cfg.Global.Raw["watches"].(map[string]any)
	mountBackup, _ := watches["mount-backup"].(map[string]any)
	mount, _ := mountBackup["mount"].(map[string]any)
	delete(mount, "stop_policy")
	b := mountBlockersBackend(t, cfg)
	res := b.MountBlockers(context.Background(), "mount-backup")
	if !res.OK || !res.CanUmount || res.HasKillPolicy || res.CanKill || len(res.Blockers) != 1 {
		t.Fatalf("MountBlockers = %+v, want blocker table without kill policy", res)
	}
	if res.Blockers[0].Killable || res.Blockers[0].User != "backup" || res.Blockers[0].Group != "backup" {
		t.Fatalf("blocker = %+v, want non-killable backup process", res.Blockers[0])
	}
}

func TestWebBackendUnmountDoesNotSignalUnlessRequested(t *testing.T) {
	mounted := true
	signalled := 0
	runner := &webMountRunner{mounted: &mounted, busy: true, signalled: &signalled}
	cfg := mountTestConfig(t)
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		ExecxRunner: runner,
		MountSampler: func() ([]checks.Mount, error) {
			if mounted {
				return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
			}
			return nil, nil
		},
		MountDiscoverUsers: func(string) ([]process.Process, error) {
			if signalled > 0 {
				return nil, nil
			}
			return []process.Process{{
				PID: 123, User: "backup", UID: 1000, Exe: "/usr/bin/rsync", ExeOK: true, Source: "mount",
			}}, nil
		},
		MountSignaler: webMountSignaler{signalled: &signalled},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	res := b.MountAction(context.Background(), "mount-backup", "umount", web.MountActionOptions{})
	if res.OK || signalled != 0 || !mounted {
		t.Fatalf("normal umount = %+v signalled=%d mounted=%t, want busy without signal", res, signalled, mounted)
	}

	res = b.MountAction(context.Background(), "mount-backup", "umount", web.MountActionOptions{KillBlockers: true})
	if !res.OK || signalled == 0 || mounted {
		t.Fatalf("kill umount = %+v signalled=%d mounted=%t", res, signalled, mounted)
	}
}

func TestWebBackendMountActionSyncsStorageWatchMonitoring(t *testing.T) {
	mounted := true
	store := newFakeStore()
	store.active[WatchMonitorKey("mount-backup")] = true
	var events []Event
	cfg := mountTestConfig(t)
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		Monitor:     store,
		ExecxRunner: &webMountRunner{mounted: &mounted},
		MountSampler: func() ([]checks.Mount, error) {
			if mounted {
				return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
			}
			return nil, nil
		},
		Emit: func(e Event) { events = append(events, e) },
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	res := b.MountAction(context.Background(), "mount-backup", "umount", web.MountActionOptions{})
	if !res.OK || mounted {
		t.Fatalf("umount = %+v mounted=%t", res, mounted)
	}
	if store.active[WatchMonitorKey("mount-backup")] || store.source[WatchMonitorKey("mount-backup")] != state.SourceWebMountUmount {
		t.Fatalf("watch after umount active=%v source=%q", store.active[WatchMonitorKey("mount-backup")], store.source[WatchMonitorKey("mount-backup")])
	}
	watches := b.Watches(context.Background())
	if len(watches) != 1 || watches[0].State != TargetStateDisabled || watches[0].Storage != nil {
		t.Fatalf("watch view after umount = %+v", watches)
	}

	mounted = true // already-mounted path avoids using the host /etc/fstab in the test.
	res = b.MountAction(context.Background(), "mount-backup", "mount", web.MountActionOptions{})
	if !res.OK {
		t.Fatalf("mount = %+v", res)
	}
	if !store.active[WatchMonitorKey("mount-backup")] || store.source[WatchMonitorKey("mount-backup")] != state.SourceWeb {
		t.Fatalf("watch after mount active=%v source=%q", store.active[WatchMonitorKey("mount-backup")], store.source[WatchMonitorKey("mount-backup")])
	}
	if len(events) != 2 || events[0].Action != "unmonitor" || events[1].Action != "monitor" {
		t.Fatalf("monitor events = %+v", events)
	}
}

func TestWebBackendMountActionPublishesOperationWhileRunning(t *testing.T) {
	runner := &blockingMountRunner{
		mounted:  true,
		entered:  make(chan struct{}, 1),
		released: make(chan struct{}),
	}
	cfg := mountTestConfig(t)
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		ExecxRunner:  runner,
		MountSampler: runner.Mounts,
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	done := make(chan web.MountActionResult, 1)
	go func() {
		done <- b.MountAction(context.Background(), "mount-backup", mountctl.ActionUmount, web.MountActionOptions{})
	}()
	select {
	case <-runner.entered:
	case <-time.After(time.Second):
		t.Fatal("umount command did not start")
	}

	mounts := b.Mounts(context.Background())
	if len(mounts) != 1 || mounts[0].Operation == nil {
		t.Fatalf("mounts while running = %+v, want operation", mounts)
	}
	if op := mounts[0].Operation; op.Action != mountctl.ActionUmount || op.State != mountOperationStateUmount || op.StartedAt == "" {
		t.Fatalf("operation = %+v, want unmounting umount with start time", op)
	}

	duplicate := b.MountAction(context.Background(), "mount-backup", mountctl.ActionUmount, web.MountActionOptions{})
	if duplicate.OK || duplicate.Message != "mount operation already running" || duplicate.Operation == nil {
		t.Fatalf("duplicate action = %+v, want operation conflict", duplicate)
	}

	close(runner.released)
	select {
	case res := <-done:
		if !res.OK {
			t.Fatalf("umount result = %+v, want ok", res)
		}
	case <-time.After(time.Second):
		t.Fatal("umount command did not finish")
	}

	mounts = b.Mounts(context.Background())
	if len(mounts) != 1 || mounts[0].Operation != nil {
		t.Fatalf("mounts after finish = %+v, want operation cleared", mounts)
	}
}

func TestWebBackendMountActionPreservesManualUnmonitor(t *testing.T) {
	mounted := true
	store := newFakeStore()
	store.active[WatchMonitorKey("mount-backup")] = false
	store.source[WatchMonitorKey("mount-backup")] = state.SourceWeb
	cfg := mountTestConfig(t)
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		Monitor:     store,
		ExecxRunner: &webMountRunner{mounted: &mounted},
		MountSampler: func() ([]checks.Mount, error) {
			return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
		},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	res := b.MountAction(context.Background(), "mount-backup", "mount", web.MountActionOptions{})
	if !res.OK {
		t.Fatalf("mount = %+v", res)
	}
	if store.active[WatchMonitorKey("mount-backup")] || store.source[WatchMonitorKey("mount-backup")] != state.SourceWeb {
		t.Fatalf("manual unmonitor was not preserved: active=%v source=%q", store.active[WatchMonitorKey("mount-backup")], store.source[WatchMonitorKey("mount-backup")])
	}
}

func TestWebBackendMountActionIgnoresDryRunForManualCommands(t *testing.T) {
	mounted := true
	store := newFakeStore()
	store.active[WatchMonitorKey("mount-backup")] = true
	runner := &webMountRunner{mounted: &mounted}
	cfg := dryRunMountTestConfig(t)
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		Monitor:     store,
		ExecxRunner: runner,
		MountSampler: func() ([]checks.Mount, error) {
			if mounted {
				return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
			}
			return nil, nil
		},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	res := b.MountAction(context.Background(), "mount-backup", "umount", web.MountActionOptions{})
	if !res.OK || res.Message != "unmounted" || res.Mounted || mounted {
		t.Fatalf("manual dry-run umount = %+v mounted=%t, want real unmount", res, mounted)
	}
	if !slices.Equal(runner.calls, []string{"umount /mnt/backup"}) {
		t.Fatalf("manual dry-run umount calls = %v", runner.calls)
	}
	if store.active[WatchMonitorKey("mount-backup")] || store.source[WatchMonitorKey("mount-backup")] != state.SourceWebMountUmount {
		t.Fatalf("manual dry-run umount monitoring active=%v source=%q, want disabled by web mount action", store.active[WatchMonitorKey("mount-backup")], store.source[WatchMonitorKey("mount-backup")])
	}

	if !slices.Equal(runner.calls, []string{"umount /mnt/backup"}) {
		t.Fatalf("manual dry-run calls = %v", runner.calls)
	}
}

func TestWebBackendAlertMountUsers(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *config.Config
	}{
		{"default", mountTestConfig(t)},
		{"ignores dry-run for manual command", dryRunMountTestConfig(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alerter := &fakeMountAlerter{}
			scans := 0
			b, warns := NewWebBackend(t.Context(), tc.cfg, Deps{
				MountSampler: func() ([]checks.Mount, error) {
					return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
				},
				MountDiscoverUsers: func(string) ([]process.Process, error) {
					scans++
					return []process.Process{{PID: 123, User: "backup", UID: 1000}}, nil
				},
				MountUserAlerter: alerter,
			})
			if len(warns) != 0 {
				t.Fatalf("unexpected warnings: %v", warns)
			}

			res := b.AlertMountUsers(context.Background(), "mount-backup")
			if !res.OK || !alerter.called || scans != 1 || res.Message != "alert sent to backup" {
				t.Fatalf("AlertMountUsers = %+v called=%v scans=%d", res, alerter.called, scans)
			}
		})
	}
}

// userTerminal is the targeted notifier of one user, with the outcome its
// terminals give.
type userTerminal struct {
	typedNotifier
	err error
}

func (n userTerminal) Send(context.Context, notify.Message) error { return n.err }

// Only the users whose terminal took the message were alerted: a daemon account
// that holds the mount has none.
func TestWebBackendMountAlertNamesTheUsersItReached(t *testing.T) {
	outcomes := map[string]error{
		"alice":    nil,
		"bob":      fmt.Errorf("tty notifier %w: delivered to 1 terminal(s), failed on 1", notify.ErrPartialDelivery),
		"www-data": errors.New("tty notifier found no active terminal sessions"),
	}
	for _, tc := range []struct {
		users  []string
		wantOK bool
		want   string
	}{
		{[]string{"alice", "bob", "www-data"}, true, "alert sent to alice, bob; not reached: www-data"},
		{[]string{"www-data"}, false, "found no active terminal sessions"},
	} {
		b, warns := NewWebBackend(t.Context(), mountTestConfig(t), Deps{
			MountSampler: func() ([]checks.Mount, error) {
				return []checks.Mount{{MountPoint: "/mnt/backup", Device: "/dev/sdb1"}}, nil
			},
			MountDiscoverUsers: func(string) ([]process.Process, error) {
				var blockers []process.Process
				for i, user := range tc.users {
					blockers = append(blockers, process.Process{PID: 100 + i, User: user, UID: 1000})
				}
				return blockers, nil
			},
			MountUserAlerter: ttyMountUserAlerter{notifier: func(_ string, users []string) (notify.Notifier, error) {
				var errs []error
				for _, user := range users {
					if outcomes[user] == nil {
						return userTerminal{}, nil
					}
					errs = append(errs, outcomes[user])
				}
				return userTerminal{err: errors.Join(errs...)}, nil
			}},
		})
		if len(warns) != 0 {
			t.Fatalf("unexpected warnings: %v", warns)
		}
		if res := b.AlertMountUsers(t.Context(), "mount-backup"); res.OK != tc.wantOK || !strings.Contains(res.Message, tc.want) {
			t.Errorf("alert to %v = %+v, want OK %v and %q", tc.users, res, tc.wantOK, tc.want)
		}
	}
}

func mountTestConfig(t *testing.T) *config.Config {
	t.Helper()
	root := t.TempDir()
	runtime := filepath.Join(root, "run")
	return &config.Config{
		Global: config.Global{Runtime: runtime, Raw: map[string]any{
			config.SectionEngine: map[string]any{config.EngineKeyRuntime: runtime},
			"watches": map[string]any{
				"mount-backup": map[string]any{
					"name":  "mount-backup",
					"check": map[string]any{"type": "storage", "path": "/mnt/backup", "mounted": true},
					"mount": map[string]any{
						"refcount": false,
						"umount": map[string]any{
							"term_timeout": time.Nanosecond.String(),
							"kill_timeout": time.Nanosecond.String(),
						},
						"stop_policy": map[string]any{
							"kill_only_if": map[string]any{
								"users":   []any{"1000"},
								"exe_any": []any{"/usr/bin/rsync"},
							},
						},
					},
				},
			},
		}},
	}
}

func dryRunMountTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := mountTestConfig(t)
	watches, _ := cfg.Global.Raw["watches"].(map[string]any)
	mountBackup, _ := watches["mount-backup"].(map[string]any)
	mountBackup["dry_run"] = true
	return cfg
}

func rootMountTestConfig(t *testing.T) *config.Config {
	t.Helper()
	root := t.TempDir()
	runtime := filepath.Join(root, "run")
	return &config.Config{
		Global: config.Global{Runtime: runtime, Raw: map[string]any{
			config.SectionEngine: map[string]any{config.EngineKeyRuntime: runtime},
			"watches": map[string]any{
				"mount-root": map[string]any{
					"name":  "mount-root",
					"check": map[string]any{"type": "storage", "path": "/", "mounted": true},
					"mount": map[string]any{
						"refcount": false,
						"stop_policy": map[string]any{
							"kill_only_if": map[string]any{
								"users":   []any{"root"},
								"exe_any": []any{"/sbin/init"},
							},
						},
					},
				},
			},
		}},
	}
}

// hangingUmountRunner models a hung NFS mount: the plain umount only returns
// when its per-command deadline expires, while `umount -f` succeeds as long as
// the operation context is still alive.
type hangingUmountRunner struct {
	mu      sync.Mutex
	mounted bool
	calls   []string
}

func (r *hangingUmountRunner) Run(ctx context.Context, name string, args ...string) (execx.Result, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	r.mu.Lock()
	r.calls = append(r.calls, line)
	r.mu.Unlock()
	switch line {
	case "umount /mnt/backup":
		<-ctx.Done()
		return execx.Result{}, ctx.Err()
	case "umount -f /mnt/backup":
		if err := ctx.Err(); err != nil {
			return execx.Result{}, err
		}
		r.mu.Lock()
		r.mounted = false
		r.mu.Unlock()
		return execx.Result{}, nil
	default:
		return execx.Result{}, fmt.Errorf("unexpected command %s", line)
	}
}

func (r *hangingUmountRunner) Mounts() ([]checks.Mount, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.mounted {
		return nil, nil
	}
	return []checks.Mount{{MountPoint: "/mnt/backup", Device: "nfs:/backup"}}, nil
}

// The operation timeout bounds each mount command, not the whole unmount: a
// plain umount that hangs until its own deadline must still leave time for the
// requested `umount -f` escalation, as the CLI does.
func TestWebBackendUmountEscalatesAfterCommandTimeout(t *testing.T) {
	runner := &hangingUmountRunner{mounted: true}
	b, warns := NewWebBackend(t.Context(), mountTestConfig(t), Deps{
		ExecxRunner:  runner,
		MountSampler: runner.Mounts,
		// The hung umount spends one command slot of the five-slot budget; the
		// other four must absorb a stalled CI runner before `umount -f` runs.
		OperationTimeout: 250 * time.Millisecond,
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	res := b.MountAction(context.Background(), "mount-backup", mountctl.ActionUmount, web.MountActionOptions{AllowForce: true})
	if !res.OK || res.Mounted {
		t.Fatalf("forced umount = %+v calls=%v, want escalation to umount -f to succeed", res, runner.calls)
	}
	if !slices.Contains(runner.calls, "umount -f /mnt/backup") {
		t.Fatalf("calls = %v, want umount -f", runner.calls)
	}
}
