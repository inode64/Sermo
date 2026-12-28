// Package mountctl controls fstab-backed mount points with Sermo runtime
// refcounts and conservative unmount escalation.
package mountctl

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/hostfs"
	"sermo/internal/locks"
	"sermo/internal/mounts"
	"sermo/internal/output"
	"sermo/internal/process"
)

const (
	// DefaultTermTimeout is the wait after TERM when unmount escalation is enabled.
	DefaultTermTimeout = 12 * time.Second
	// DefaultKillTimeout is the wait after KILL when unmount escalation is enabled.
	DefaultKillTimeout = 5 * time.Second
	// DefaultCommandTimeout bounds individual mount/umount command invocations.
	DefaultCommandTimeout = 30 * time.Second
	// defaultLockTTL bounds the per-mount operation lock.
	defaultLockTTL = 5 * time.Minute
	// lockTTLMargin keeps the lock alive past the operation budget it covers.
	lockTTLMargin = time.Minute
	// releaseCommandSlots counts the command-bounded steps of the longest
	// unmount: plain, forced, post-signal and lazy umount plus one blocker scan.
	releaseCommandSlots = 5
)

const (
	// ActionMount is the Result.Action value and mount(8) subcommand for mounting.
	ActionMount = "mount"
	// ActionUmount is the Result.Action value and umount(8) subcommand for unmounting.
	ActionUmount = "umount"
	// ActionRemount is the Result.Action value for repairing a hung, stale or missing mount.
	ActionRemount = "remount"

	// DefaultFstabPath is the system fstab file Sermo reads by default.
	DefaultFstabPath          = "/etc/fstab"
	mountStateDirMode         = 0o700
	mountStateFileMode        = 0o600
	processRoleMountUser      = "mount-user"
	procFileExe               = "exe"
	procFileMaps              = "maps"
	procMapsPathField         = 5
	processSourceMount        = ActionMount
	rootMountID               = "root"
	rootMountPath             = "/"
	rootUmountDisabledMessage = "root filesystem cannot be unmounted"
	runtimeDirMounts          = "mounts"
	runtimeDirOps             = "ops"
	runtimeDirState           = "state"
	stateFileExt              = ".json"
	tmpFileExt                = ".tmp"

	// ResultFailed is the Result.Status value for a failed mount/umount action.
	ResultFailed = "failed"
	// ResultOK is the Result.Status value for a successful mount/umount action.
	ResultOK = "ok"

	// MessageKillSelectorRequired refuses a blocker kill on a mount without its
	// own kill_only_if selector.
	MessageKillSelectorRequired = "kill blockers requires " + config.StorageKeyMount + "." + process.SectionStopPolicy + "." + process.StopPolicyKeyKillOnlyIf

	mountStateActive   = "active"
	mountStateInactive = "inactive"

	mountMessageAlreadyUnmounted      = "already unmounted"
	mountMessageBusy                  = "mount is busy"
	mountMessageForceUnmounted        = "force unmounted"
	mountMessageLazyUnmounted         = "lazy unmounted"
	mountMessageMounted               = "mounted"
	mountMessageRemounted             = "remounted"
	mountMessageRefcountAcquired      = "acquired, already mounted"
	mountMessageRefcountReleasedInUse = "released, still in use"
	mountMessageUnmounted             = "unmounted"
	mountMessageUnmountedAfterSignal  = "unmounted after signalling blockers"

	fstabCommentPrefix   = "#"
	fstabLineSeparator   = "\n"
	fstabMinFields       = 2
	fstabSourceIndex     = 0
	fstabPathIndex       = 1
	fstabFSTypeIndex     = 2
	fstabFSTypeMinFields = fstabFSTypeIndex + 1
)

// UmountSpec controls timeouts used when an unmount action signals blockers.
type UmountSpec struct {
	TermTimeout time.Duration
	KillTimeout time.Duration
}

// ReleaseOptions controls explicit unmount escalation requested for one action.
type ReleaseOptions struct {
	AllowForce   bool
	AllowLazy    bool
	KillBlockers bool
}

// Spec is one fstab-backed mount unit.
type Spec struct {
	Name        string
	DisplayName string
	Category    string
	Path        string
	Refcount    bool
	Umount      UmountSpec
	KillOnlyIf  process.KillSelector
	// ephemeral marks a path with no storage watch: its state is keyed by the
	// path, never by Name, which for it is only a display label.
	ephemeral bool
}

// State is the persisted runtime refcount for one mount.
type State struct {
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Refcount  int       `json:"refcount"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Result describes one mount or umount operation.
type Result struct {
	Name      string            `json:"name"`
	Path      string            `json:"path"`
	Action    string            `json:"action"`
	Status    string            `json:"status"`
	Message   string            `json:"message"`
	Mounted   bool              `json:"mounted"`
	Refcount  int               `json:"refcount"`
	Forced    bool              `json:"forced,omitempty"`
	Lazy      bool              `json:"lazy,omitempty"`
	Signalled []int             `json:"signalled,omitempty"`
	Blockers  []process.Process `json:"blockers,omitempty"`
}

// Status is the read-only view for status/list.
type Status struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Mounted  bool   `json:"mounted"`
	Refcount int    `json:"refcount"`
	State    string `json:"state"`
}

// FstabEntry is one mount target declared in an fstab file.
type FstabEntry struct {
	Source string
	Path   string
	FSType string
}

// Controller executes mount operations. All host access is injectable for tests.
type Controller struct {
	Runtime        string
	Runner         execx.Runner
	Mounts         checks.MountSamplerFunc
	InFstab        func(string) (bool, error)
	DiscoverUsers  func(string) ([]process.Process, error)
	Signaler       process.Signaler
	ResolveUser    process.UserResolver
	UserLookup     *process.UserLookup
	Sleep          func(time.Duration)
	Now            func() time.Time
	CommandTimeout time.Duration
	LockTTL        time.Duration
	// OnLockReclaimed, when non-nil, audits a stale mount operation lock this
	// controller reclaimed, with the reason it was stale.
	OnLockReclaimed func(spec Spec, reason string)
	// Unmount detaches the mount at a path with umount2(2) flags; nil uses the
	// system call. Remount calls it directly: umount(8) canonicalizes the path
	// and its NFS helper talks to the server, so on a hung mount it hangs too.
	Unmount func(path string, flags int) error
	// Answers probes that a path answers statfs within a timeout; nil uses
	// checks.StatfsAnswers.
	Answers func(path string, timeout time.Duration) error
}

// OperationBudget is the longest a mount or unmount of spec may take when
// every escalation is requested: each step is bounded by CommandTimeout and
// the blocker reap by the TERM and KILL waits. A caller that imposes one
// deadline on the whole operation must use at least this budget, or a hung
// first umount would consume the time the requested escalation needs.
func (c Controller) OperationBudget(spec Spec) time.Duration {
	return releaseCommandSlots*c.commandTimeout() + spec.Umount.TermTimeout + spec.Umount.KillTimeout
}

func (c Controller) commandTimeout() time.Duration {
	if c.CommandTimeout > 0 {
		return c.CommandTimeout
	}
	return DefaultCommandTimeout
}

// ResolveConfiguredSpec resolves one storage watch and requires it to expose a
// mount block before projecting it onto the mount controller contract. Issues
// come directly from config resolution. When issues is empty, hasMount reports
// whether the storage watch authorizes mount operations.
func ResolveConfiguredSpec(cfg *config.Config, name string) (spec Spec, issues []string, hasMount bool) {
	resolved, issues := cfg.ResolveStorage(name)
	if len(issues) > 0 {
		return Spec{}, issues, false
	}
	if _, ok := resolved.Tree[config.StorageKeyMount].(map[string]any); !ok {
		return Spec{}, nil, false
	}
	return SpecFromStorageTree(name, resolved.Tree), nil, true
}

// SpecFromStorageTree reads a resolved storage watch tree with a mount block.
func SpecFromStorageTree(name string, tree map[string]any) Spec {
	mount, _ := tree[config.StorageKeyMount].(map[string]any)
	umount, _ := mount[config.MountKeyUmount].(map[string]any)
	spec := Spec{
		Name:        name,
		DisplayName: cfgval.String(tree[config.EntryKeyDisplayName]),
		Category:    cfgval.String(tree[config.EntryKeyCategory]),
		Path:        filepath.Clean(cfgval.String(tree[config.EntryKeyPath])),
		Refcount:    true,
		Umount:      defaultUmountSpec(),
	}
	if ref, ok := mount[config.MountKeyRefcount].(bool); ok {
		spec.Refcount = ref
	}
	if d := cfgval.Duration(umount[process.StopPolicyKeyTermTimeout]); d > 0 {
		spec.Umount.TermTimeout = d
	}
	if d := cfgval.Duration(umount[process.StopPolicyKeyKillTimeout]); d > 0 {
		spec.Umount.KillTimeout = d
	}
	if sp, ok := mount[process.SectionStopPolicy].(map[string]any); ok {
		if koi, ok := sp[process.StopPolicyKeyKillOnlyIf].(map[string]any); ok {
			spec.KillOnlyIf = process.KillSelectorFromConfig(koi)
		}
	}
	return spec
}

// EphemeralSpec returns the safe default spec for a path not present in config.
func EphemeralSpec(path string) Spec {
	clean := filepath.Clean(path)
	return Spec{
		Name:      idForCleanPath(clean),
		Path:      clean,
		Refcount:  true,
		Umount:    defaultUmountSpec(),
		ephemeral: true,
	}
}

func defaultUmountSpec() UmountSpec {
	return UmountSpec{
		TermTimeout: DefaultTermTimeout,
		KillTimeout: DefaultKillTimeout,
	}
}

// CanUmountPath reports whether Sermo is allowed to unmount path.
func CanUmountPath(path string) bool {
	return filepath.Clean(path) != rootMountPath
}

// UmountDisabledReason reports why path cannot be unmounted, or an empty string.
func UmountDisabledReason(path string) string {
	if CanUmountPath(path) {
		return ""
	}
	return rootUmountDisabledMessage
}

// idForPath derives a simple stable identifier from a mount path.
func idForPath(path string) string {
	return idForCleanPath(filepath.Clean(path))
}

func idForCleanPath(cleanPath string) string {
	trimmed := strings.Trim(cleanPath, "/")
	if trimmed == "" || trimmed == "." {
		return rootMountID
	}
	var b strings.Builder
	for _, r := range trimmed {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// Acquire increments the mount refcount and mounts the path on the 0->1 edge.
func (c Controller) Acquire(ctx context.Context, spec Spec) (Result, error) {
	return c.withLock(spec, func() (Result, error) {
		state, err := c.readState(spec)
		if err != nil {
			return Result{}, err
		}
		prev := state.Refcount
		if spec.Refcount {
			state.Refcount++
		}
		mounted, err := c.isMounted(spec.Path)
		if err != nil {
			return Result{}, err
		}
		mountedHere := false
		if !mounted {
			ok, err := c.inFstab(spec.Path)
			if err != nil {
				return Result{}, err
			}
			if !ok {
				return Result{}, fmt.Errorf("%s is not declared in /etc/fstab", spec.Path)
			}
			if err := c.mount(ctx, spec.Path); err != nil {
				if spec.Refcount {
					state.Refcount = prev
					_ = c.writeState(spec, state)
				}
				return Result{}, err
			}
			mountedHere = true
		}
		if err := c.writeState(spec, state); err != nil {
			if mountedHere {
				// We mounted on this call but could not persist the new refcount.
				// Unmount so we never leave a mounted filesystem recorded as
				// refcount 0, which a later Release would then unmount out from
				// under a still-active user.
				_ = c.run(ctx, ActionUmount, spec.Path)
			}
			return Result{}, err
		}
		mounted, _ = c.isMounted(spec.Path)
		msg := mountMessageMounted
		if mounted && prev > 0 {
			msg = mountMessageRefcountAcquired
		}
		return Result{Name: spec.Name, Path: spec.Path, Action: ActionMount, Status: ResultOK, Message: msg, Mounted: mounted, Refcount: state.Refcount}, nil
	})
}

func (c Controller) mount(ctx context.Context, path string) error {
	if err := c.run(ctx, ActionMount, path); err != nil {
		return err
	}
	return c.confirmMounted(path)
}

// confirmMounted fails when nothing is mounted at path after a mount that
// reported success: mount(8) also exits 0 when it skips a nofail entry whose
// device is absent, and when it leaves an NFS bg mount for later.
func (c Controller) confirmMounted(path string) error {
	if c.stillMounted(path) {
		return nil
	}
	return fmt.Errorf("mount %s: it reported success but nothing is mounted there; the usual cause is an /etc/fstab entry with nofail and its device absent, or with bg and its NFS server not answering", path)
}

// ReleaseWithOptions decrements the mount refcount and unmounts the path when
// it reaches 0. opts applies explicit unmount escalation when the real unmount
// is attempted.
func (c Controller) ReleaseWithOptions(ctx context.Context, spec Spec, opts ReleaseOptions) (Result, error) {
	if reason := UmountDisabledReason(spec.Path); reason != "" {
		return disabledUmountResult(spec, reason), errors.New(reason)
	}
	return c.withLock(spec, func() (Result, error) {
		state, err := c.readState(spec)
		if err != nil {
			return Result{}, err
		}
		if spec.Refcount && state.Refcount > 0 {
			state.Refcount--
		}
		if spec.Refcount && state.Refcount > 0 {
			if err := c.writeState(spec, state); err != nil {
				return Result{}, err
			}
			mounted, _ := c.isMounted(spec.Path)
			return Result{Name: spec.Name, Path: spec.Path, Action: ActionUmount, Status: ResultOK, Message: mountMessageRefcountReleasedInUse, Mounted: mounted, Refcount: state.Refcount}, nil
		}

		unmount, err := c.unmount(ctx, spec, opts)
		state.Refcount = 0
		if werr := c.writeState(spec, state); werr != nil && err == nil {
			err = werr
			// Only the message is shown: without the reason, a failed release
			// reads as "unmounted".
			unmount.Message += ", but " + werr.Error()
		}
		if err != nil {
			unmount.Status = ResultFailed
			unmount.Refcount = state.Refcount
			return unmount, err
		}
		unmount.Refcount = state.Refcount
		return unmount, nil
	})
}

// ReadStatus reports the current mount status and refcount.
func (c Controller) ReadStatus(spec Spec) (Status, error) {
	statuses, errs := c.ReadStatuses([]Spec{spec})
	return statuses[0], errs[0]
}

// ReadStatuses reports several mount statuses from one mount-table sample.
// Results and errors remain aligned with specs so callers can retain per-mount
// failures without resampling the host for every configured mount.
func (c Controller) ReadStatuses(specs []Spec) ([]Status, []error) {
	if len(specs) == 0 {
		return []Status{}, []error{}
	}
	statuses := make([]Status, len(specs))
	errs := make([]error, len(specs))
	entries, err := c.sampleMounts()
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return statuses, errs
	}
	for i, spec := range specs {
		state, err := c.readState(spec)
		if err != nil {
			errs[i] = err
			continue
		}
		statuses[i] = statusFromMounts(spec, state, entries)
	}
	return statuses, errs
}

func statusFromMounts(spec Spec, state State, entries []checks.Mount) Status {
	mounted := realMountAt(entries, spec.Path)
	st := mountStateInactive
	if mounted {
		st = mountStateActive
	}
	return Status{Name: spec.Name, Path: spec.Path, Mounted: mounted, Refcount: state.Refcount, State: st}
}

// Blockers reports processes currently using the mount path. An unmounted path
// has no live blockers, so it returns an empty list without scanning /proc.
func (c Controller) Blockers(ctx context.Context, spec Spec) ([]process.Process, error) {
	mounted, err := c.isMounted(spec.Path)
	if err != nil {
		return nil, err
	}
	if !mounted {
		return nil, nil
	}
	return c.discoverUsers(ctx, spec.Path)
}

func (c Controller) withLock(spec Spec, fn func() (Result, error)) (Result, error) {
	ttl := c.LockTTL
	if ttl <= 0 {
		// The lock must outlive the operation it guards: an expired lock is
		// reclaimed from a live owner, and a mount acquired meanwhile would lose
		// its refcount to the unmount still running.
		ttl = max(c.OperationBudget(spec)+lockTTLMargin, defaultLockTTL)
	}
	locker := locks.NewOperationLocker(mountOpsDir(c.runtime()))
	if c.OnLockReclaimed != nil {
		locker.OnReclaim = func(_, reason string) { c.OnLockReclaimed(spec, reason) }
	}
	handle, err := locker.Acquire(stateID(spec), ttl)
	if err != nil {
		return Result{}, fmt.Errorf("acquire mount operation lock for %s: %w", spec.Path, err)
	}
	defer func() { _ = handle.Release() }()
	return fn()
}

func (c Controller) unmount(ctx context.Context, spec Spec, opts ReleaseOptions) (Result, error) {
	mounted, err := c.isMounted(spec.Path)
	if err != nil {
		return Result{}, err
	}
	if !mounted {
		return Result{Name: spec.Name, Path: spec.Path, Action: ActionUmount, Status: ResultOK, Message: mountMessageAlreadyUnmounted, Mounted: false}, nil
	}
	// A umount that fails because the mount went away meanwhile reached its goal.
	// Only treat the path as unmounted when the recheck succeeds and reports so;
	// a read failure must not be mistaken for "unmounted" and skip escalation.
	var reason string
	unmounted := func(args ...string) bool {
		err := c.run(ctx, ActionUmount, args...)
		if err == nil {
			return true
		}
		reason = err.Error()
		mounted, err := c.isMounted(spec.Path)
		return err == nil && !mounted
	}
	if unmounted(spec.Path) {
		return c.unmountedResult(Result{Name: spec.Name, Path: spec.Path, Action: ActionUmount, Message: mountMessageUnmounted})
	}
	if opts.AllowForce && unmounted("-f", spec.Path) {
		return c.unmountedResult(Result{Name: spec.Name, Path: spec.Path, Action: ActionUmount, Message: mountMessageForceUnmounted, Forced: true})
	}

	blockers, derr := c.discoverUsers(ctx, spec.Path)
	result := Result{Name: spec.Name, Path: spec.Path, Action: ActionUmount, Status: ResultFailed, Mounted: true, Blockers: blockers}
	var notes string
	if derr != nil {
		// A discovery failure must not masquerade as "no blockers": surface it so
		// the operator knows escalation could not be attempted, rather than
		// silently reporting a clean busy mount.
		notes = fmt.Sprintf(" (could not enumerate blockers: %s)", execx.FormatContextOrError(derr, c.commandTimeout()))
	}
	if opts.KillBlockers && !spec.KillOnlyIf.Configured() {
		result.Message = MessageKillSelectorRequired
		return result, fmt.Errorf("%s", result.Message)
	}
	if opts.KillBlockers && len(blockers) > 0 {
		reaper := process.Reaper{
			Rediscover: func() []process.Process {
				procs, _ := c.discoverUsers(ctx, spec.Path)
				return procs
			},
			Signaler:    c.signaler(),
			ResolveUser: c.resolveUser(),
			Sleep:       c.Sleep,
		}
		reaped := reaper.Reap(ctx, blockers, process.KillPolicy{
			TermTimeout: spec.Umount.TermTimeout,
			KillTimeout: spec.Umount.KillTimeout,
			ForceKill:   true,
			KillOnlyIf:  spec.KillOnlyIf,
		})
		result.Signalled = reaped.Signalled
		result.Blockers = reaped.Remaining
		if len(reaped.Failed) > 0 {
			// A refused or failed delivery (identity changed, pidfd unavailable)
			// explains why an authorized blocker is still there; without it the
			// operator only sees "mount is busy".
			failures := make([]string, 0, len(reaped.Failed))
			for _, failure := range reaped.Failed {
				failures = append(failures, fmt.Sprintf("pid %d: %v", failure.PID, failure.Err))
			}
			notes += fmt.Sprintf(" (signal failed: %s)", strings.Join(failures, "; "))
		}
		if unmounted(spec.Path) {
			return c.unmountedResult(Result{Name: spec.Name, Path: spec.Path, Action: ActionUmount, Message: mountMessageUnmountedAfterSignal, Signalled: reaped.Signalled})
		}
	}
	if opts.AllowLazy && unmounted("-l", spec.Path) {
		result.Message, result.Lazy = mountMessageLazyUnmounted, true
		return c.unmountedResult(result)
	}
	result.Message = umountFailure(reason, len(result.Blockers) > 0) + notes
	return result, errors.New(result.Message)
}

// unmountedResult completes res after a umount that worked. umount(8) detaches
// only the topmost filesystem of a path, so one mounted below it is still there
// and the path is not released. The request named one unmount: the next layer
// is reported, never taken off by the escalation meant for the first.
func (c Controller) unmountedResult(res Result) (Result, error) {
	res.Status, res.Mounted = ResultOK, false
	if mounted, err := c.isMounted(res.Path); err == nil && mounted {
		res.Status, res.Mounted = ResultFailed, true
		res.Message += ", but another filesystem is still mounted at " + res.Path
		return res, errors.New(res.Message)
	}
	return res, nil
}

// umountFailure words a umount that failed for reason. umount(8) exits with the
// same code whether the mount is busy or the request is refused, and translates
// its words: "busy" needs a blocker or the untranslated word, and what umount
// said always follows.
func umountFailure(reason string, blocked bool) string {
	if blocked || strings.Contains(reason, "busy") {
		return mountMessageBusy + ": " + reason
	}
	return reason
}

func disabledUmountResult(spec Spec, message string) Result {
	return Result{
		Name:    spec.Name,
		Path:    spec.Path,
		Action:  ActionUmount,
		Status:  ResultFailed,
		Message: message,
		Mounted: true,
	}
}

func (c Controller) readState(spec Spec) (State, error) {
	path := c.statePath(spec)
	state, found, err := readStateFile(path)
	if err == nil && !found {
		// A count written under the previous lossy identifier still belongs to
		// this mount when it records the same path; dropping it on upgrade
		// would let one consumer's release unmount under another.
		if legacy := c.legacyStatePath(spec); legacy != path {
			path = legacy
			state, found, err = readStateFile(legacy)
			found = found && samePath(state.Path, spec.Path)
		}
	}
	if err != nil {
		return State{}, err
	}
	if !found {
		return State{Name: spec.Name, Path: spec.Path}, nil
	}
	if state.Path != "" && !samePath(state.Path, spec.Path) {
		return State{}, fmt.Errorf("mount state %s counts %s, not %s; refusing to reuse another mount's refcount", path, state.Path, spec.Path)
	}
	if state.Refcount < 0 {
		state.Refcount = 0
	}
	state.Name = spec.Name
	state.Path = spec.Path
	return state, nil
}

func readStateFile(path string) (State, bool, error) {
	data, err := hostfs.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return State{}, false, nil
		}
		return State{}, false, fmt.Errorf("read mount state %s: %w", path, err)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return State{}, false, fmt.Errorf("parse mount state %s: %w", path, err)
	}
	return state, true, nil
}

func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}

func (c Controller) writeState(spec Spec, state State) error {
	dir := mountStateDir(c.runtime())
	if err := os.MkdirAll(dir, mountStateDirMode); err != nil {
		return fmt.Errorf("create mount state dir %s: %w", dir, err)
	}
	state.Name = spec.Name
	state.Path = spec.Path
	state.UpdatedAt = c.now()
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal mount state %s: %w", spec.Path, err)
	}
	path := c.statePath(spec)
	tmp := path + tmpFileExt
	if err := os.WriteFile(tmp, append(data, '\n'), mountStateFileMode); err != nil {
		return fmt.Errorf("write mount state %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("replace mount state %s: %w", path, err)
	}
	c.retireLegacyState(spec, path)
	return nil
}

// retireLegacyState removes this mount's state under the previous identifier
// once the current file holds the count, so a later read cannot adopt a stale
// copy. Another mount's legacy state (different path) is left alone.
func (c Controller) retireLegacyState(spec Spec, current string) {
	legacy := c.legacyStatePath(spec)
	if legacy == current {
		return
	}
	if state, found, err := readStateFile(legacy); err == nil && found && samePath(state.Path, spec.Path) {
		_ = os.Remove(legacy)
	}
}

func (c Controller) statePath(spec Spec) string {
	return filepath.Join(mountStateDir(c.runtime()), stateID(spec)+stateFileExt)
}

func (c Controller) legacyStatePath(spec Spec) string {
	return filepath.Join(mountStateDir(c.runtime()), legacyStateID(spec)+stateFileExt)
}

func mountOpsDir(runtime string) string {
	return filepath.Join(runtime, runtimeDirMounts, runtimeDirOps)
}

func mountStateDir(runtime string) string {
	return filepath.Join(runtime, runtimeDirMounts, runtimeDirState)
}

// stateID keys a mount's refcount file and operation lock. It must be
// injective: two mounts sharing it would share one count and one lock. A
// configured mount is keyed by its storage watch name, an ephemeral one by its
// absolute path. Escaping is reversible, and since a watch name never contains
// '/', an ephemeral key (always starting with the escaped '/') never equals a
// configured one. Plain names keep their previous identifier.
func stateID(spec Spec) string {
	if spec.ephemeral || spec.Name == "" {
		return escapeStateID(filepath.Clean(spec.Path))
	}
	return escapeStateID(spec.Name)
}

// legacyStateID is the previous lossy identifier, read only to carry a live
// count across an upgrade.
func legacyStateID(spec Spec) string {
	if spec.Name != "" {
		return idForPath(spec.Name)
	}
	return idForPath(spec.Path)
}

// escapeStateID keeps [A-Za-z0-9._-] and writes every other byte as %XX, so
// the result is a single path component that decodes back to its input.
func escapeStateID(value string) string {
	var b strings.Builder
	for i := range len(value) {
		ch := value[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9',
			ch == '.', ch == '-', ch == '_':
			b.WriteByte(ch)
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func (c Controller) run(ctx context.Context, name string, args ...string) error {
	runner := c.Runner
	runner = execx.RunnerOrDefault(runner)
	timeout := c.commandTimeout()
	res, err := execx.Run(ctx, runner, timeout, name, args...)
	if err != nil {
		msg := execx.OperatorFailureOr(err, res, timeout, err.Error())
		if cause := output.FailureCause(res.Stdout, res.Stderr); cause != "" {
			msg += ": " + cause
		}
		return fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), msg)
	}
	return nil
}

// isMounted reports a real filesystem at path. An autofs trigger alone is not
// one: counting it would answer a mount without running mount(8) and send
// umount(8) at the automount point itself.
func (c Controller) isMounted(path string) (bool, error) {
	entries, err := c.sampleMounts()
	if err != nil {
		return false, err
	}
	return realMountAt(entries, path), nil
}

func (c Controller) sampleMounts() ([]checks.Mount, error) {
	mountSampler := c.Mounts
	if mountSampler == nil {
		mountSampler = checks.DefaultMounts
	}
	return mountSampler()
}

func (c Controller) inFstab(path string) (bool, error) {
	if c.InFstab != nil {
		return c.InFstab(path)
	}
	return pathInFstab(path)
}

func (c Controller) discoverUsers(ctx context.Context, path string) ([]process.Process, error) {
	if c.DiscoverUsers != nil {
		return c.DiscoverUsers(path)
	}
	return usersWithLookup(ctx, path, c.userLookup())
}

func (c Controller) signaler() process.Signaler {
	if c.Signaler != nil {
		return c.Signaler
	}
	return process.OSSignaler{}
}

func (c Controller) resolveUser() process.UserResolver {
	if c.ResolveUser != nil {
		return c.ResolveUser
	}
	return c.userLookup().ResolveUser
}

func (c Controller) userLookup() *process.UserLookup {
	if c.UserLookup != nil {
		return c.UserLookup
	}
	return process.DefaultUserLookup()
}

func (c Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c Controller) runtime() string {
	if c.Runtime != "" {
		return c.Runtime
	}
	return config.DefaultRuntime
}

// FstabEntries reads fstabPath and returns its mount entries. An empty path
// means /etc/fstab.
func FstabEntries(fstabPath string) ([]FstabEntry, error) {
	if fstabPath == "" {
		fstabPath = DefaultFstabPath
	}
	data, err := hostfs.ReadFile(fstabPath)
	if err != nil {
		return nil, fmt.Errorf("read fstab %s: %w", fstabPath, err)
	}
	var entries []FstabEntry
	for line := range strings.SplitSeq(string(data), fstabLineSeparator) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, fstabCommentPrefix) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < fstabMinFields {
			continue
		}
		entry := FstabEntry{
			Source: mounts.UnescapeField(fields[fstabSourceIndex]),
			Path:   filepath.Clean(mounts.UnescapeField(fields[fstabPathIndex])),
		}
		if len(fields) >= fstabFSTypeMinFields {
			entry.FSType = fields[fstabFSTypeIndex]
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// pathInFstab reports whether path is a mountpoint in /etc/fstab.
func pathInFstab(path string) (bool, error) {
	entries, err := FstabEntries(DefaultFstabPath)
	if err != nil {
		return false, err
	}
	cleanPath := filepath.Clean(path)
	return slices.ContainsFunc(entries, func(e FstabEntry) bool { return e.Path == cleanPath }), nil
}

// usersWithLookup is the context-aware scan: it walks /proc and stops early if
// ctx is cancelled, so a hung mount (e.g. a dead NFS server stalling readlink on
// a /proc fd) cannot block umount escalation past the operation deadline.
func usersWithLookup(ctx context.Context, mountPath string, lookup *process.UserLookup) ([]process.Process, error) {
	byMount, err := ProcessesByMount(ctx, []string{mountPath}, lookup)
	return byMount[filepath.Clean(mountPath)], err
}

// ProcessesByMount reports processes currently using each mount path. It walks
// /proc once for all paths and uses the same cwd/root/exe/fd/maps path-prefix semantics
// as the single-mount blocker scan.
func ProcessesByMount(ctx context.Context, mountPaths []string, lookup *process.UserLookup) (map[string][]process.Process, error) {
	return processesByMount(ctx, mountPaths, lookup, hostMountNamespaces())
}

func processesByMount(ctx context.Context, mountPaths []string, lookup *process.UserLookup, namespaces mountNamespaces) (map[string][]process.Process, error) {
	if lookup == nil {
		lookup = process.DefaultUserLookup()
	}
	reader := process.OSReader{LookupUserName: lookup.Username, LookupGroupName: lookup.GroupName}
	pids, err := reader.PIDs()
	if err != nil {
		return nil, fmt.Errorf("list process IDs for mount scan: %w", err)
	}
	cleanMounts := cleanMountPaths(mountPaths)
	out := make(map[string][]process.Process, len(cleanMounts))
	if len(cleanMounts) == 0 {
		return out, nil
	}
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return out, fmt.Errorf("scan mount users: %w", err)
		}
		matches, err := pidUsesMounts(ctx, pid, cleanMounts)
		if err != nil {
			return out, err
		}
		if len(matches) == 0 {
			continue
		}
		matches, signalBlock := namespaces.confirm(pid, matches)
		if len(matches) == 0 {
			continue
		}
		if id, ok := reader.Identity(pid); ok {
			proc := mountUserProcess(id)
			proc.SignalBlockReason = signalBlock
			for _, mountPath := range matches {
				out[mountPath] = append(out[mountPath], proc)
			}
		}
	}
	for mountPath := range out {
		slices.SortFunc(out[mountPath], func(a, b process.Process) int { return cmp.Compare(a.PID, b.PID) })
	}
	return out, nil
}

// mountUserProcess builds a blocker from its identity. It carries the kernel
// start time because the pidfd signaler binds delivery to that generation and
// refuses a target without it; an unreadable start time stays zero so the
// blocker is still reported but can never be signalled.
func mountUserProcess(id process.Identity) process.Process {
	proc := process.Process{
		PID:     id.PID,
		PPID:    id.PPID,
		User:    id.User,
		UID:     id.UID,
		Group:   id.Group,
		GID:     id.GID,
		Exe:     id.Exe,
		ExeOK:   id.ExeOK,
		Cmdline: id.Cmdline,
		Role:    processRoleMountUser,
		Source:  processSourceMount,
	}
	if id.StartTicksOK {
		proc.StartTicks = id.StartTicks
	}
	return proc
}

func cleanMountPaths(mountPaths []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(mountPaths))
	for _, mountPath := range mountPaths {
		clean := mounts.CleanPath(mountPath)
		if !filepath.IsAbs(clean) {
			continue
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	slices.Sort(out)
	return out
}

func pidUsesMounts(ctx context.Context, pid int, mountPaths []string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("scan process %d mount usage: %w", pid, err)
	}
	matches := map[string]struct{}{}
	for _, name := range []string{process.ProcFileCWD, process.ProcFileRoot, procFileExe} {
		if err := linkMountMatches(ctx, process.PIDPath(pid, name), mountPaths, matches); err != nil {
			return nil, err
		}
	}
	fdDir := process.PIDPath(pid, process.ProcFileFD)
	entries, err := hostfs.ReadDir(fdDir)
	if err == nil {
		for _, entry := range entries {
			if err := linkMountMatches(ctx, filepath.Join(fdDir, entry.Name()), mountPaths, matches); err != nil {
				return nil, err
			}
		}
	}
	// A mapped file keeps its filesystem busy after its descriptor is closed,
	// as the dynamic loader does with every shared object. One read of maps
	// costs less than a readlink per map_files entry and names the same files.
	if data, err := hostfs.ReadFile(process.PIDPath(pid, procFileMaps)); err == nil {
		mappedMountMatches(string(data), mountPaths, matches)
	}
	return slices.Sorted(maps.Keys(matches)), nil
}

func linkMountMatches(ctx context.Context, link string, mountPaths []string, matches map[string]struct{}) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("inspect mount link context: %w", err)
	}
	if target, err := hostfs.Readlink(link); err == nil {
		pathMountMatches(target, mountPaths, matches)
	}
	return nil
}

// mappedMountMatches adds the mounts holding a file-backed mapping of a
// /proc/PID/maps listing. The pathname is everything after the fifth field
// (address, perms, offset, dev, inode) and may itself contain spaces.
func mappedMountMatches(listing string, mountPaths []string, matches map[string]struct{}) {
	for line := range strings.Lines(listing) {
		rest := line
		for range procMapsPathField {
			_, rest, _ = strings.Cut(strings.TrimLeft(rest, " "), " ")
		}
		pathMountMatches(strings.TrimLeft(strings.TrimSuffix(rest, "\n"), " "), mountPaths, matches)
	}
}

func pathMountMatches(target string, mountPaths []string, matches map[string]struct{}) {
	if !filepath.IsAbs(target) {
		return
	}
	cleanTarget := filepath.Clean(process.TrimDeletedSuffix(target))
	for _, mountPath := range mountPaths {
		if mounts.PathUnder(cleanTarget, mountPath) {
			matches[mountPath] = struct{}{}
		}
	}
}
