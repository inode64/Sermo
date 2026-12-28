package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/mountctl"
	"sermo/internal/notify"
	"sermo/internal/process"
	"sermo/internal/state"
	"sermo/internal/strutil"
	"sermo/internal/web"
)

// mountUsageTTL bounds the dashboard's process-usage scan for mount units. The
// scan walks /proc/cwd, /proc/root and /proc/fd for every process, so dashboard
// refreshes share one sample for a short window while still updating quickly
// after users leave a mount.
const (
	mountBlockersNotifierName = "mount-blockers"
	mountUsageTTL             = 15 * time.Second
	mountOperationStateMount  = "mounting"
	mountOperationStateUmount = "unmounting"
)

// MountAlertDelivery reports which mount-blocking users a console alert reached
// and which it did not: a daemon account has no terminal, and a user may refuse
// messages.
type MountAlertDelivery struct {
	Users     []string
	Unreached []string
}

// MountUserAlerter sends an operator-generated alert to users blocking a mount.
type MountUserAlerter interface {
	AlertMountUsers(ctx context.Context, spec mountctl.Spec, blockers []process.Process) (MountAlertDelivery, error)
}

type ttyMountUserAlerter struct {
	notifier func(name string, users []string) (notify.Notifier, error)
}

func (a ttyMountUserAlerter) AlertMountUsers(ctx context.Context, spec mountctl.Spec, blockers []process.Process) (MountAlertDelivery, error) {
	msg := notify.Message{
		Subject: "Sermo mount unit is blocked",
		Body: fmt.Sprintf(
			"A Sermo operator requested unmount of %s (%s), but one of your processes is using that path. Please leave the directory or close open files before retry.",
			spec.Name,
			spec.Path,
		),
	}
	var delivery MountAlertDelivery
	var errs []error
	// One notifier per user, because Send succeeds as soon as one terminal takes
	// the message and does not say whose it was.
	for _, user := range uniqueBlockerUsers(blockers) {
		if err := a.alertUser(ctx, user, msg); err != nil && !errors.Is(err, notify.ErrPartialDelivery) {
			delivery.Unreached = append(delivery.Unreached, user)
			errs = append(errs, fmt.Errorf("user %s: %w", user, err))
			continue
		}
		delivery.Users = append(delivery.Users, user)
	}
	if len(delivery.Users) == 0 && len(errs) > 0 {
		return delivery, fmt.Errorf("send mount alert for %s: %w", spec.Name, errors.Join(errs...))
	}
	return delivery, nil
}

func (a ttyMountUserAlerter) alertUser(ctx context.Context, user string, msg notify.Message) error {
	notifier, err := a.notifier(mountBlockersNotifierName, []string{user})
	if err != nil {
		return fmt.Errorf("build mount blocker notifier: %w", err)
	}
	if err := notifier.Send(ctx, msg); err != nil {
		return fmt.Errorf("write to the user's terminals: %w", err)
	}
	return nil
}

func (b *WebBackend) mountController() mountctl.Controller {
	ctrl := mountctl.Controller{
		Runner:          b.execRunner,
		DiscoverUsers:   b.mountUsers,
		Signaler:        b.mountSignaler,
		CommandTimeout:  b.mountTimeout(),
		Mounts:          b.mountSampler,
		UserLookup:      b.userLookup,
		OnLockReclaimed: mountLockReclaimEvent(b.emit),
	}
	if b.cfg != nil {
		ctrl.Runtime = b.cfg.Global.RuntimeDir()
	}
	return ctrl
}

func (b *WebBackend) mountTimeout() time.Duration {
	return webMountCommandTimeout(b.operationTimeout)
}

// webMountCommandTimeout bounds one web mount command: the mount default,
// lowered to a shorter operation timeout.
func webMountCommandTimeout(operationTimeout time.Duration) time.Duration {
	timeout := mountctl.DefaultCommandTimeout
	if operationTimeout > 0 && operationTimeout < timeout {
		timeout = operationTimeout
	}
	return timeout
}

func (b *WebBackend) mountContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return withDefaultDeadline(ctx, b.mountTimeout())
}

// mountActionContext bounds a whole mount or unmount by the controller's
// escalation budget rather than one command timeout, so a hung first umount
// leaves the requested -f, reap and -l steps their own time.
func mountActionContext(ctx context.Context, ctrl mountctl.Controller, spec mountctl.Spec) (context.Context, context.CancelFunc) {
	return withDefaultDeadline(ctx, ctrl.OperationBudget(spec))
}

func withDefaultDeadline(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

// maxMountActionTimeout is the longest web mount action any configured mount
// unit may need, so the HTTP write deadline outlives the escalation budget.
func maxMountActionTimeout(cfg *config.Config, operationTimeout time.Duration) time.Duration {
	ctrl := mountctl.Controller{CommandTimeout: webMountCommandTimeout(operationTimeout)}
	var longest time.Duration
	for _, spec := range configuredMountSpecs(cfg) {
		longest = max(longest, ctrl.OperationBudget(spec))
	}
	return longest
}

func mountOperationState(action string) string {
	switch action {
	case mountctl.ActionMount:
		return mountOperationStateMount
	case mountctl.ActionUmount:
		return mountOperationStateUmount
	default:
		return action
	}
}

func (b *WebBackend) beginMountOperation(spec mountctl.Spec, action string) (*web.MountOperation, bool) {
	b.inFlight.mu.Lock()
	defer b.inFlight.mu.Unlock()
	if op, ok := b.inFlight.mountOperations[spec.Name]; ok {
		return &op, false
	}
	op := web.MountOperation{
		Action:    action,
		State:     mountOperationState(action),
		StartedAt: b.webNow().Format(time.RFC3339),
		Message:   fmt.Sprintf("%s %s", mountOperationState(action), spec.Path),
	}
	b.inFlight.mountOperations[spec.Name] = op
	return &op, true
}

func (b *WebBackend) endMountOperation(name string) {
	b.inFlight.mu.Lock()
	delete(b.inFlight.mountOperations, name)
	b.inFlight.mu.Unlock()
}

func (b *WebBackend) mountOperation(name string) *web.MountOperation {
	if b.inFlight == nil {
		return nil
	}
	b.inFlight.mu.Lock()
	defer b.inFlight.mu.Unlock()
	op, ok := b.inFlight.mountOperations[name]
	if !ok {
		return nil
	}
	return &op
}

func (b *WebBackend) mountSpec(name string) (mountctl.Spec, bool, string) {
	if b.cfg == nil {
		return mountctl.Spec{}, false, "no configuration loaded"
	}
	spec, errs, hasMount := mountctl.ResolveConfiguredSpec(b.cfg, name)
	if len(errs) > 0 {
		return mountctl.Spec{}, false, errs[0]
	}
	if !hasMount {
		return mountctl.Spec{}, false, "storage watch " + name + " has no mount block"
	}
	return spec, true, ""
}

func configuredMountSpecs(cfg *config.Config) []mountctl.Spec {
	storages, errs := cfg.ResolveStorages()
	if len(errs) > 0 {
		return nil
	}
	specs := make([]mountctl.Spec, 0, len(storages))
	for _, storage := range storages {
		if _, ok := storage.Tree[config.StorageKeyMount].(map[string]any); !ok {
			continue
		}
		specs = append(specs, mountctl.SpecFromStorageTree(storage.Name, storage.Tree))
	}
	return specs
}

// Mounts returns configured fstab-backed mount units with live mount/refcount status.
func (b *WebBackend) Mounts(ctx context.Context) []web.Mount {
	if len(b.mountSpecs) == 0 {
		return nil
	}
	ctrl := b.mountController()
	type mountRow struct {
		spec   mountctl.Spec
		status mountctl.Status
		err    error
	}
	statuses, statusErrs := ctrl.ReadStatuses(b.mountSpecs)
	rows := make([]mountRow, 0, len(b.mountSpecs))
	specs := make([]mountctl.Spec, 0, len(b.mountSpecs))
	mounted := map[string]bool{}
	for i, spec := range b.mountSpecs {
		status := statuses[i]
		err := statusErrs[i]
		rows = append(rows, mountRow{spec: spec, status: status, err: err})
		if err != nil {
			continue
		}
		specs = append(specs, spec)
		if status.Mounted {
			mounted[spec.Path] = true
		}
	}
	usage, usageErrors := b.mountUsageCached(ctx, specs, mounted)
	out := make([]web.Mount, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		umountReason := mountctl.UmountDisabledReason(row.spec.Path)
		view := web.Mount{
			Name: row.spec.Name, DisplayName: row.spec.DisplayName, Category: row.spec.Category, Path: row.spec.Path,
			Operation: b.mountOperation(row.spec.Name), Refcounted: row.spec.Refcount,
			CanUmount: umountReason == "", UmountReason: umountReason,
		}
		if row.err != nil {
			view.State, view.Message = backendStatusError, row.err.Error()
		} else {
			view.Name, view.Path = row.status.Name, row.status.Path
			view.Mounted, view.Refcount, view.State = row.status.Mounted, row.status.Refcount, row.status.State
			view.Blockers, view.BlockerError = b.mountBlockers(row.spec, usage[row.spec.Path]), usageErrors[row.spec.Path]
		}
		out = append(out, view)
	}
	return out
}

func (b *WebBackend) mountUsageCached(ctx context.Context, specs []mountctl.Spec, mounted map[string]bool) (map[string][]process.Process, map[string]string) {
	paths := mountedMountPaths(specs, mounted)
	if len(paths) == 0 {
		return nil, nil
	}
	now := b.webNow()
	b.mountUsageMu.Lock()
	defer b.mountUsageMu.Unlock()
	if b.mountUsage != nil && now.Sub(b.mountUsageAt) < mountUsageTTL && mountUsageCovers(b.mountUsage, paths) {
		return b.mountUsage, b.mountUsageErrors
	}
	usage := map[string][]process.Process{}
	usageErrors := map[string]string{}
	opCtx, cancel := b.mountContext(ctx)
	defer cancel()
	if b.mountUsers == nil {
		byMount, err := mountctl.ProcessesByMount(opCtx, paths, b.userLookup)
		if err != nil {
			for _, path := range paths {
				usageErrors[path] = err.Error()
			}
		}
		usage = byMount
	} else {
		for _, path := range paths {
			if err := opCtx.Err(); err != nil {
				usageErrors[path] = err.Error()
				continue
			}
			blockers, err := b.mountUsers(path)
			if err != nil {
				usageErrors[path] = err.Error()
				continue
			}
			usage[path] = blockers
		}
	}
	usage = ensureMountUsagePaths(usage, paths)
	if ctx.Err() != nil {
		// A cancelled request marks every path with its cancellation error;
		// caching that would show a bogus blocker error to every viewer for
		// the full TTL. Prefer the previous complete cache when there is one.
		if b.mountUsage != nil && mountUsageCovers(b.mountUsage, paths) {
			return b.mountUsage, b.mountUsageErrors
		}
		return usage, usageErrors
	}
	b.mountUsage = usage
	b.mountUsageErrors = usageErrors
	b.mountUsageAt = now
	return usage, usageErrors
}

func ensureMountUsagePaths(usage map[string][]process.Process, paths []string) map[string][]process.Process {
	if usage == nil {
		usage = map[string][]process.Process{}
	}
	for _, path := range paths {
		if _, ok := usage[path]; !ok {
			usage[path] = nil
		}
	}
	return usage
}

func mountedMountPaths(specs []mountctl.Spec, mounted map[string]bool) []string {
	seen := map[string]struct{}{}
	paths := make([]string, 0, len(specs))
	for i := range specs {
		if !mountctl.CanUmountPath(specs[i].Path) {
			continue
		}
		if !mounted[specs[i].Path] {
			continue
		}
		if _, ok := seen[specs[i].Path]; ok {
			continue
		}
		seen[specs[i].Path] = struct{}{}
		paths = append(paths, specs[i].Path)
	}
	slices.Sort(paths)
	return paths
}

func mountUsageCovers(usage map[string][]process.Process, paths []string) bool {
	for _, path := range paths {
		if _, ok := usage[path]; !ok {
			return false
		}
	}
	return true
}

func (b *WebBackend) invalidateMountUsage() {
	b.mountUsageMu.Lock()
	b.mountUsage = nil
	b.mountUsageErrors = nil
	b.mountUsageAt = time.Time{}
	b.mountUsageMu.Unlock()
}

// MountBlockers reports processes currently using a configured mount unit.
func (b *WebBackend) MountBlockers(ctx context.Context, name string) web.MountBlockersResult {
	spec, ok, msg := b.mountSpec(name)
	if !ok {
		return web.MountBlockersResult{OK: false, Name: name, Message: msg}
	}
	if reason := mountctl.UmountDisabledReason(spec.Path); reason != "" {
		return web.MountBlockersResult{
			OK:           true,
			Name:         spec.Name,
			CanUmount:    false,
			UmountReason: reason,
			Message:      reason,
		}
	}
	opCtx, cancel := b.mountContext(ctx)
	defer cancel()
	ctrl := b.mountController()
	status, err := ctrl.ReadStatus(spec)
	if err != nil {
		return web.MountBlockersResult{OK: false, Name: name, Message: err.Error()}
	}
	if !status.Mounted {
		return web.MountBlockersResult{
			OK:        true,
			Name:      spec.Name,
			CanUmount: true,
			Message:   "not mounted",
		}
	}
	blockers, err := ctrl.Blockers(opCtx, spec)
	if err != nil {
		return web.MountBlockersResult{OK: false, Name: spec.Name, Message: err.Error()}
	}
	webBlockers := b.mountBlockers(spec, blockers)
	return web.MountBlockersResult{
		OK:            true,
		Name:          spec.Name,
		CanUmount:     true,
		HasKillPolicy: spec.KillOnlyIf.Configured(),
		CanKill:       mountCanKill(webBlockers),
		CanAlert:      len(uniqueBlockerUsers(blockers)) > 0,
		Blockers:      webBlockers,
	}
}

// MountAction runs mount or umount for a configured mount unit.
func (b *WebBackend) MountAction(ctx context.Context, name, action string, opts web.MountActionOptions) web.MountActionResult {
	spec, ok, msg := b.mountSpec(name)
	if !ok {
		return web.MountActionResult{OK: false, Name: name, Action: action, Message: msg}
	}
	ctrl := b.mountController()
	switch action {
	case mountctl.ActionMount:
	case mountctl.ActionUmount:
		if reason := mountctl.UmountDisabledReason(spec.Path); reason != "" {
			return web.MountActionResult{
				OK:      false,
				Name:    spec.Name,
				Path:    spec.Path,
				Action:  action,
				Status:  mountctl.ResultFailed,
				Message: reason,
				Mounted: true,
			}
		}
		if opts.KillBlockers && !spec.KillOnlyIf.Configured() {
			return web.MountActionResult{
				OK:      false,
				Name:    spec.Name,
				Path:    spec.Path,
				Action:  action,
				Status:  mountctl.ResultFailed,
				Message: mountctl.MessageKillSelectorRequired,
			}
		}
	default:
		return web.MountActionResult{OK: false, Name: spec.Name, Path: spec.Path, Action: action, Message: "unknown mount action " + action}
	}
	operation, started := b.beginMountOperation(spec, action)
	if !started {
		return web.MountActionResult{
			OK:        false,
			Name:      spec.Name,
			Path:      spec.Path,
			Action:    action,
			Status:    mountctl.ResultFailed,
			Message:   "mount operation already running",
			Operation: operation,
		}
	}
	defer b.endMountOperation(spec.Name)
	opCtx, cancel := mountActionContext(ctx, ctrl, spec)
	defer cancel()
	var (
		res mountctl.Result
		err error
	)
	switch action {
	case mountctl.ActionMount:
		res, err = ctrl.Acquire(opCtx, spec)
	case mountctl.ActionUmount:
		res, err = ctrl.ReleaseWithOptions(opCtx, spec, mountctl.ReleaseOptions{
			AllowForce:   opts.AllowForce,
			AllowLazy:    opts.AllowLazy,
			KillBlockers: opts.KillBlockers,
		})
	}
	b.invalidateMountUsage()
	out := b.mountActionResult(spec, res, err)
	b.syncStorageMountMonitoring(spec.Name, action, StorageMountChanged(action, res, err))
	return out
}

func (b *WebBackend) syncStorageMountMonitoring(storage, action string, resultOK bool) {
	w, ok := b.watches[storage]
	if !ok || w.checkType != checks.CheckTypeStorage {
		return
	}
	change, err := SyncStorageMountMonitoring(
		b.store,
		storage,
		action,
		resultOK,
		w.monitorMode,
		w.disabled,
		state.SourceWebMountUmount,
		state.SourceWeb,
	)
	ReportManualMonitorChange(SubjectEmitter(Event{Watch: storage}, b.emit), action, change, err)
}

// AlertMountUsers sends a native TTY warning to users currently blocking a mount.
func (b *WebBackend) AlertMountUsers(ctx context.Context, name string) web.MountAlertResult {
	spec, ok, msg := b.mountSpec(name)
	if !ok {
		return web.MountAlertResult{OK: false, Name: name, Message: msg}
	}
	if reason := mountctl.UmountDisabledReason(spec.Path); reason != "" {
		return web.MountAlertResult{OK: false, Name: spec.Name, Path: spec.Path, Message: reason}
	}
	opCtx, cancel := b.mountContext(ctx)
	defer cancel()
	ctrl := b.mountController()
	blockers, err := ctrl.Blockers(opCtx, spec)
	if err != nil {
		return web.MountAlertResult{OK: false, Name: spec.Name, Path: spec.Path, Message: err.Error()}
	}
	users := uniqueBlockerUsers(blockers)
	if len(users) == 0 {
		return web.MountAlertResult{OK: true, Name: spec.Name, Path: spec.Path, Message: "no logged-in blocking users found"}
	}
	delivery, err := b.mountAlerter.AlertMountUsers(opCtx, spec, blockers)
	if err != nil {
		return web.MountAlertResult{
			OK:      false,
			Name:    spec.Name,
			Path:    spec.Path,
			Message: err.Error(),
		}
	}
	message := "alert sent to " + strings.Join(delivery.Users, displayListSeparator)
	if len(delivery.Unreached) > 0 {
		message += "; not reached: " + strings.Join(delivery.Unreached, displayListSeparator)
	}
	return web.MountAlertResult{OK: true, Name: spec.Name, Path: spec.Path, Message: message}
}

func (b *WebBackend) mountActionResult(spec mountctl.Spec, res mountctl.Result, err error) web.MountActionResult {
	if res.Name == "" {
		res.Name = spec.Name
	}
	if res.Path == "" {
		res.Path = spec.Path
	}
	out := web.MountActionResult{
		OK:       err == nil && res.Status == mountctl.ResultOK,
		Name:     res.Name,
		Path:     res.Path,
		Action:   res.Action,
		Status:   res.Status,
		Message:  res.Message,
		Mounted:  res.Mounted,
		Refcount: res.Refcount,
		Lazy:     res.Lazy,
		Blockers: b.mountBlockers(spec, res.Blockers),
	}
	if out.Message == "" && err != nil {
		out.Message = err.Error()
	}
	return out
}

func (b *WebBackend) mountBlockers(spec mountctl.Spec, blockers []process.Process) []web.MountBlocker {
	if len(blockers) == 0 {
		return nil
	}
	resolve := b.resolveUser
	out := make([]web.MountBlocker, 0, len(blockers))
	for i := range blockers {
		out = append(out, web.MountBlocker{
			PID:         blockers[i].PID,
			PPID:        blockers[i].PPID,
			User:        blockers[i].User,
			UID:         blockers[i].UID,
			Group:       blockers[i].Group,
			GID:         blockers[i].GID,
			Exe:         blockers[i].Exe,
			ExeResolved: blockers[i].ExeOK,
			Cmdline:     blockers[i].Cmdline,
			Killable:    mountctl.CanUmountPath(spec.Path) && spec.KillOnlyIf.Killable(blockers[i], resolve),
		})
	}
	return out
}

func (b *WebBackend) resolveUser(name string) (uint32, bool) {
	if b.userLookup != nil {
		return b.userLookup.ResolveUser(name)
	}
	return process.DefaultUserLookup().ResolveUser(name)
}

func mountCanKill(blockers []web.MountBlocker) bool {
	return slices.ContainsFunc(blockers, func(blocker web.MountBlocker) bool { return blocker.Killable })
}

func uniqueBlockerUsers(blockers []process.Process) []string {
	users := make([]string, len(blockers))
	for i := range blockers {
		users[i] = blockers[i].User
	}
	return strutil.SortedUnique(users)
}
