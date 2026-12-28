package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"sermo/internal/config"
	"sermo/internal/locks"
	"sermo/internal/state"
)

func writeWebLockFixture(t *testing.T, dir, fileName string, payload map[string]any) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, fileName), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeOwnerTicks is a stand-in start-ticks value for lock fixtures. With
// fakeAliveProber installed the value is never compared (StartTicks reports
// ok=false), so any constant keeps the fixtures realistic without /proc.
const fakeOwnerTicks = uint64(12345)

// fakeAliveProber reports every PID as alive and declines to read start ticks,
// so classify() treats non-expired locks as active without touching /proc. This
// keeps the lock-view tests deterministic on hosts without /proc.
type fakeAliveProber struct{}

func (fakeAliveProber) Alive(int) bool                { return true }
func (fakeAliveProber) StartTicks(int) (uint64, bool) { return 0, false }

// useFakeLockProber installs fakeAliveProber for the duration of the test so the
// web backend's lock scans no longer depend on the host's /proc.
func useFakeLockProber(t *testing.T) {
	t.Helper()
	old := lockProcProber
	lockProcProber = fakeAliveProber{}
	t.Cleanup(func() { lockProcProber = old })
}

func TestWebBackendDetailLocks(t *testing.T) {
	useFakeLockProber(t)
	root := t.TempDir()
	runtime := filepath.Join(root, "run")
	locksDir := locks.RuntimeLocksDir(runtime)
	expires := time.Now().Add(time.Hour).UTC()

	writeWebLockFixture(t, locksDir, "mysql\\backup.lock", map[string]any{
		"service":           "mysql",
		"name":              "backup",
		"reason":            "backup mysql",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": fakeOwnerTicks,
		"expires_at":        expires.Format(time.RFC3339),
	})
	writeWebLockFixture(t, locksDir, "mysql.lock", map[string]any{
		"service":    "mysql",
		"owner_pid":  os.Getpid(),
		"expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	})

	cfg := &config.Config{Global: config.Global{Runtime: runtime}}
	b := &WebBackend{
		order: []string{"mysql"},
		entries: map[string]*webEntry{
			"mysql": {displayName: "mysql"},
		},
		cfg: cfg,
	}

	detail, ok := b.Detail(context.Background(), "mysql")
	if !ok {
		t.Fatal("detail not found")
	}
	if len(detail.Locks) != 2 {
		t.Fatalf("locks = %+v, want 2", detail.Locks)
	}

	byName := map[string]string{}
	for _, lk := range detail.Locks {
		byName[lk.Name] = lk.State
	}
	if byName["backup"] != "active" {
		t.Fatalf("backup lock state = %q, want active", byName["backup"])
	}
	if byName[""] != "expired" {
		t.Fatalf("default lock state = %q, want expired", byName[""])
	}
}

func TestWebBackendDetailLockWarnings(t *testing.T) {
	for name, write := range map[string]func(locksDir string) error{
		"damaged lock": func(locksDir string) error {
			return errors.Join(os.MkdirAll(locksDir, 0o755), os.WriteFile(filepath.Join(locksDir, "mysql.lock"), []byte("{bad"), 0o644))
		},
		"unreadable directory": func(locksDir string) error {
			return errors.Join(os.MkdirAll(filepath.Dir(locksDir), 0o755), os.WriteFile(locksDir, nil, 0o644))
		},
	} {
		t.Run(name, func(t *testing.T) {
			runtime := filepath.Join(t.TempDir(), "run")
			if err := write(locks.RuntimeLocksDir(runtime)); err != nil {
				t.Fatal(err)
			}

			cfg := &config.Config{Global: config.Global{Runtime: runtime}}
			b := &WebBackend{
				order:   []string{"mysql"},
				entries: map[string]*webEntry{"mysql": {}},
				cfg:     cfg,
			}

			detail, ok := b.Detail(context.Background(), "mysql")
			if !ok {
				t.Fatal("detail not found")
			}
			if len(detail.LockWarnings) != 1 {
				t.Fatalf("LockWarnings = %+v, want 1 warning", detail.LockWarnings)
			}
		})
	}
}

func TestWebBackendViewActiveLocks(t *testing.T) {
	useFakeLockProber(t)
	root := t.TempDir()
	runtime := filepath.Join(root, "run")
	locksDir := locks.RuntimeLocksDir(runtime)
	expires := time.Now().Add(time.Hour).UTC()

	writeWebLockFixture(t, locksDir, "mysql\\backup.lock", map[string]any{
		"service":           "mysql",
		"name":              "backup",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": fakeOwnerTicks,
		"expires_at":        expires.Format(time.RFC3339),
	})
	writeWebLockFixture(t, locksDir, "mysql.lock", map[string]any{
		"service":    "mysql",
		"owner_pid":  os.Getpid(),
		"expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	})

	cfg := &config.Config{Global: config.Global{Runtime: runtime}}
	b := &WebBackend{
		order: []string{"mysql"},
		entries: map[string]*webEntry{
			"mysql": {displayName: "mysql"},
		},
		cfg: cfg,
	}

	svc := b.view(context.Background(), "mysql", b.entries["mysql"])
	if len(svc.ActiveLocks) != 1 || svc.ActiveLocks[0] != "backup" {
		t.Fatalf("ActiveLocks = %+v, want [backup]", svc.ActiveLocks)
	}
}

func TestWebBackendServicesActiveLocks(t *testing.T) {
	useFakeLockProber(t)
	root := t.TempDir()
	runtime := filepath.Join(root, "run")
	locksDir := locks.RuntimeLocksDir(runtime)
	expires := time.Now().Add(time.Hour).UTC()
	ticks := fakeOwnerTicks

	writeWebLockFixture(t, locksDir, "mysql\\backup.lock", map[string]any{
		"service":           "mysql",
		"name":              "backup",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": ticks,
		"expires_at":        expires.Format(time.RFC3339),
	})
	writeWebLockFixture(t, locksDir, "redis.lock", map[string]any{
		"service":           "redis",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": ticks,
		"expires_at":        expires.Format(time.RFC3339),
	})
	writeWebLockFixture(t, locksDir, "redis\\old.lock", map[string]any{
		"service":    "redis",
		"name":       "old",
		"owner_pid":  os.Getpid(),
		"expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	})

	b := &WebBackend{
		order: []string{"mysql", "redis"},
		entries: map[string]*webEntry{
			"mysql": {},
			"redis": {},
		},
		cfg: &config.Config{Global: config.Global{Runtime: runtime}},
	}

	services := b.Services(context.Background())
	byName := map[string][]string{}
	for _, svc := range services {
		byName[svc.Name] = svc.ActiveLocks
	}
	if len(byName["mysql"]) != 1 || byName["mysql"][0] != "backup" {
		t.Fatalf("mysql ActiveLocks = %+v, want [backup]", byName["mysql"])
	}
	if len(byName["redis"]) != 1 || byName["redis"][0] != "(default)" {
		t.Fatalf("redis ActiveLocks = %+v, want [(default)]", byName["redis"])
	}
}

// An engine action holds the service's operation lock in <runtime>/ops for its
// whole duration, so the dashboard can show "operation in progress" for an
// action started anywhere — another client, sermoctl or automatic remediation —
// and keep showing it across a page reload. The named-lock scan does not see it:
// the two lock directories are separate.
func TestWebBackendServicesOperationActive(t *testing.T) {
	useFakeLockProber(t)
	root := t.TempDir()
	runtime := filepath.Join(root, "run")
	expires := time.Now().Add(time.Hour).UTC()

	writeWebLockFixture(t, locks.RuntimeOpsDir(runtime), "mysql.lock", map[string]any{
		"service":           "mysql",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": fakeOwnerTicks,
		"expires_at":        expires.Format(time.RFC3339),
	})
	// A named lock on another service must not be mistaken for an operation.
	writeWebLockFixture(t, locks.RuntimeLocksDir(runtime), "redis\\backup.lock", map[string]any{
		"service":           "redis",
		"name":              "backup",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": fakeOwnerTicks,
		"expires_at":        expires.Format(time.RFC3339),
	})

	b := &WebBackend{
		order:   []string{"mysql", "redis"},
		entries: map[string]*webEntry{"mysql": {}, "redis": {}},
		cfg:     &config.Config{Global: config.Global{Runtime: runtime}},
	}

	operating := map[string]bool{}
	locked := map[string][]string{}
	for _, svc := range b.Services(context.Background()) {
		operating[svc.Name] = svc.OperationActive
		locked[svc.Name] = svc.ActiveLocks
	}
	if !operating["mysql"] {
		t.Fatal("mysql OperationActive = false, want true while its operation lock is held")
	}
	if len(locked["mysql"]) != 0 {
		t.Fatalf("mysql ActiveLocks = %+v, want none: the operation lock is not a named lock", locked["mysql"])
	}
	if operating["redis"] {
		t.Fatal("redis OperationActive = true, want false: a named lock is not an operation")
	}
	if len(locked["redis"]) != 1 || locked["redis"][0] != "backup" {
		t.Fatalf("redis ActiveLocks = %+v, want [backup]", locked["redis"])
	}

	// The single-service path (Detail/view) scans on its own.
	if svc := b.view(context.Background(), "mysql", b.entries["mysql"]); !svc.OperationActive {
		t.Fatal("single-service view OperationActive = false, want true")
	}
}

func TestWebBackendLocksContext(t *testing.T) {
	useFakeLockProber(t)
	root := t.TempDir()
	runtime := filepath.Join(root, "run")
	locksDir := locks.RuntimeLocksDir(runtime)
	now := time.Now().UTC()

	writeWebLockFixture(t, locksDir, "mysql\\backup.lock", map[string]any{
		"service":           "mysql",
		"name":              "backup",
		"reason":            "backup mysql",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": fakeOwnerTicks,
		"created_at":        now.Add(-5 * time.Minute).Format(time.RFC3339),
		"expires_at":        now.Add(time.Hour).Format(time.RFC3339),
	})
	writeWebLockFixture(t, locksDir, "mysql\\old.lock", map[string]any{
		"service":           "mysql",
		"name":              "old",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": fakeOwnerTicks,
		"created_at":        now.Add(-2 * time.Hour).Format(time.RFC3339),
		"expires_at":        now.Add(-time.Minute).Format(time.RFC3339),
	})

	b := &WebBackend{
		order:   []string{"mysql"},
		entries: map[string]*webEntry{"mysql": {}},
		cfg:     &config.Config{Global: config.Global{Runtime: runtime}},
	}

	lockViews, err := b.Locks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]struct {
		state       string
		owner       string
		releaseable bool
		blocks      []string
	}{}
	for _, lk := range lockViews {
		byName[lk.Name] = struct {
			state       string
			owner       string
			releaseable bool
			blocks      []string
		}{lk.State, lk.OwnerStatus, lk.Releaseable, lk.BlockedActions}
		if lk.Name == "backup" && (lk.TTLRemainingSeconds <= 0 || lk.CreatedAgeSeconds <= 0) {
			t.Fatalf("active lock timing fields missing: %+v", lk)
		}
	}
	if byName["backup"].state != "active" || byName["backup"].owner != lockOwnerStatusLive || byName["backup"].releaseable || !slices.Equal(byName["backup"].blocks, serviceLifecycleActions) {
		t.Fatalf("backup context = %+v", byName["backup"])
	}
	if byName["old"].state != "expired" || !byName["old"].releaseable || len(byName["old"].blocks) != 0 {
		t.Fatalf("old context = %+v", byName["old"])
	}
}

func TestWebBackendLocksSeveralServices(t *testing.T) {
	useFakeLockProber(t)
	root := t.TempDir()
	runtime := filepath.Join(root, "run")
	locksDir := locks.RuntimeLocksDir(runtime)
	expires := time.Now().Add(time.Hour).UTC()
	ticks := fakeOwnerTicks

	writeWebLockFixture(t, locksDir, "mysql.lock", map[string]any{
		"service":           "mysql",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": ticks,
		"expires_at":        expires.Format(time.RFC3339),
	})
	writeWebLockFixture(t, locksDir, "redis\\cache.lock", map[string]any{
		"service":           "redis",
		"name":              "cache",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": ticks,
		"expires_at":        expires.Format(time.RFC3339),
	})
	writeWebLockFixture(t, locksDir, "disabled.lock", map[string]any{
		"service":           "disabled",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": ticks,
		"expires_at":        expires.Format(time.RFC3339),
	})

	b := &WebBackend{
		order: []string{"mysql", "redis", "disabled"},
		entries: map[string]*webEntry{
			"mysql":    {},
			"redis":    {},
			"disabled": {disabled: true},
		},
		cfg: &config.Config{Global: config.Global{Runtime: runtime}},
	}

	lockViews, err := b.Locks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, lk := range lockViews {
		got[lk.Service] = lk.Name
	}
	if got["mysql"] != "" || got["redis"] != "cache" {
		t.Fatalf("locks = %+v, want mysql default and redis cache", lockViews)
	}
	if _, ok := got["disabled"]; ok {
		t.Fatalf("disabled service lock should not be listed: %+v", lockViews)
	}
}

func TestWebBackendReleaseLockOnlyInactive(t *testing.T) {
	useFakeLockProber(t)
	root := t.TempDir()
	runtime := filepath.Join(root, "run")
	locksDir := locks.RuntimeLocksDir(runtime)
	ticks := fakeOwnerTicks

	writeWebLockFixture(t, locksDir, "mysql\\backup.lock", map[string]any{
		"service":           "mysql",
		"name":              "backup",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": ticks,
		"expires_at":        time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
	writeWebLockFixture(t, locksDir, "mysql\\old.lock", map[string]any{
		"service":           "mysql",
		"name":              "old",
		"owner_pid":         os.Getpid(),
		"owner_start_ticks": ticks,
		"expires_at":        time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	})

	var events []Event
	b := &WebBackend{
		order:   []string{"mysql"},
		entries: map[string]*webEntry{"mysql": {}},
		cfg:     &config.Config{Global: config.Global{Runtime: runtime}},
		emit:    func(e Event) { events = append(events, e) },
	}

	if res := b.ReleaseLock(context.Background(), "mysql", "backup"); res.OK {
		t.Fatalf("active lock release should be blocked: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(locksDir, "mysql\\backup.lock")); err != nil {
		t.Fatalf("active lock should remain: %v", err)
	}

	if res := b.ReleaseLock(context.Background(), "mysql", "old"); !res.OK {
		t.Fatalf("expired lock release failed: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(locksDir, "mysql\\old.lock")); !os.IsNotExist(err) {
		t.Fatalf("expired lock should be removed: %v", err)
	}
	if len(events) != 2 || events[0].Kind != eventKindSuppressed || events[1].Kind != eventKindAction {
		t.Fatalf("events = %+v", events)
	}
}

func TestWebBackendDetailLocksNone(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{Global: config.Global{Runtime: filepath.Join(root, "run")}}
	b := &WebBackend{
		order:   []string{"web"},
		entries: map[string]*webEntry{"web": {}},
		cfg:     cfg,
	}

	detail, ok := b.Detail(context.Background(), "web")
	if !ok {
		t.Fatal("detail not found")
	}
	if detail.Locks != nil {
		t.Fatalf("locks = %+v, want nil/empty", detail.Locks)
	}
}

type countingLockProber struct {
	fakeAliveProber
	reads int
}

func (p *countingLockProber) Alive(int) bool {
	p.reads++
	return true
}

// A stop extended by the init's own timeout outlives the marker's age limit. The
// dashboard must not expire the marker while the operation lock is still held:
// the worker would resume monitoring a deliberate stop on its next cycle.
func TestWebBackendKeepsTheMarkerOfAnOperationStillRunning(t *testing.T) {
	useFakeLockProber(t)
	runtime := t.TempDir()
	writeWebLockFixture(t, locks.RuntimeOpsDir(runtime), "db.lock", map[string]any{
		"service": "db", "owner_pid": os.Getpid(), "owner_start_ticks": fakeOwnerTicks,
		"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
	store := newFakeStore()
	store.now = func() time.Time { return time.Now().Add(-time.Hour) }
	if err := store.SetOperationSettling("db", state.OperationSettlingRunning); err != nil {
		t.Fatal(err)
	}
	b := &WebBackend{
		cfg:               &config.Config{Global: config.Global{Runtime: runtime}},
		order:             []string{"db"},
		entries:           map[string]*webEntry{"db": {noResidentProcess: true}},
		operationSettling: store,
	}

	services := b.Services(context.Background())

	if _, found, err := store.OperationSettling("db"); err != nil || !found {
		t.Fatalf("marker of the running operation: found=%v err=%v", found, err)
	}
	if len(services) != 1 || services[0].State != TargetStateStarting {
		t.Fatalf("services = %+v, want the service still settling", services)
	}

	if err := os.Remove(filepath.Join(locks.RuntimeOpsDir(runtime), "db.lock")); err != nil {
		t.Fatal(err)
	}
	b.Services(context.Background())
	if _, found, err := store.OperationSettling("db"); err != nil || found {
		t.Fatalf("abandoned marker: found=%v err=%v", found, err)
	}
}

func TestWebBackendTellsUnreadLocksFromNone(t *testing.T) {
	runtime := t.TempDir()
	b := &WebBackend{
		cfg:     &config.Config{Global: config.Global{Runtime: runtime}},
		order:   []string{"mysql"},
		entries: map[string]*webEntry{"mysql": {noResidentProcess: true}},
	}
	if lockViews, err := b.Locks(t.Context()); err != nil || lockViews == nil || len(lockViews) != 0 {
		t.Fatalf("no locks directory: locks = %#v, %v; want an empty list", lockViews, err)
	}
	if _, lockViews := b.ServicesAndLocks(t.Context()); lockViews == nil {
		t.Fatal("no locks directory: the dashboard's locks read as a failed scan")
	}

	locksDir := locks.RuntimeLocksDir(runtime)
	if err := os.MkdirAll(filepath.Dir(locksDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(locksDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if lockViews, err := b.Locks(t.Context()); err == nil {
		t.Fatalf("unreadable locks directory: locks = %#v without an error", lockViews)
	}
	if services, lockViews := b.ServicesAndLocks(t.Context()); len(services) != 1 || lockViews != nil {
		t.Fatalf("unreadable locks directory: services = %+v locks = %#v", services, lockViews)
	}
}

func TestWebBackendSharesLockReportsWithinRead(t *testing.T) {
	useFakeLockProber(t)
	prober := &countingLockProber{}
	lockProcProber = prober
	runtime := t.TempDir()
	writeWebLockFixture(t, locks.RuntimeLocksDir(runtime), "mysql\\backup.lock", map[string]any{
		"service": "mysql", "name": "backup", "owner_pid": 123,
		"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
	b := &WebBackend{
		cfg:     &config.Config{Global: config.Global{Runtime: runtime}},
		order:   []string{"mysql"},
		entries: map[string]*webEntry{"mysql": {noResidentProcess: true}},
	}
	for wantReads := 1; wantReads <= 2; wantReads++ {
		services, lockViews := b.ServicesAndLocks(context.Background())
		if prober.reads != wantReads {
			t.Fatalf("owner reads = %d, want %d", prober.reads, wantReads)
		}
		if len(services) != 1 || !slices.Equal(services[0].ActiveLocks, []string{"backup"}) || len(lockViews) != 1 {
			t.Fatalf("inconsistent sections: services=%+v locks=%+v", services, lockViews)
		}
	}
	detail, ok := b.Detail(context.Background(), "mysql")
	if !ok || len(detail.Locks) != 1 || prober.reads != 3 {
		t.Fatalf("detail=%+v found=%v reads=%d, want one additional scan", detail, ok, prober.reads)
	}
}
