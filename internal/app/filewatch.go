package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/hostfs"
	"sermo/internal/notify"
	"sermo/internal/severity"
	"sermo/internal/units"
)

// fileCond is the set of attribute conditions a file watch evaluates per path.
// An empty set is invalid (rejected at build time).
type fileCond struct {
	checksumChange bool
	sizeChange     bool          // fire when size differs from the previous cycle
	sizeOp         string        // edge-triggered size threshold op ("" = none)
	sizeValue      float64       // threshold comparand
	permChange     bool          // fire when the permission bits change
	ownerChange    bool          // fire when the owning uid/gid changes
	onDelete       bool          // fire when a previously-seen path stops existing
	olderThan      time.Duration // fire when the modification age crosses this threshold
}

func (c fileCond) any() bool {
	return c.checksumChange || c.sizeChange || c.sizeOp != "" || c.permChange || c.ownerChange || c.onDelete || c.olderThan > 0
}

// fileState is the remembered attributes of one path across cycles.
type fileState struct {
	checksum   [sha256.Size]byte
	hashed     bool
	size       int64
	kind       string
	perm       uint32 // st_mode & 07777: permission bits plus setuid/setgid/sticky
	uid, gid   uint32
	breached   bool // previous size-threshold result, for edge detection
	modifiedAt time.Time
	dated      bool // older_than judges this entry's age (see scan)
	age        time.Duration
	older      bool
	olderFired bool
}

const (
	fileChangeDeleted       = "deleted"
	fileChangeChecksum      = checks.CheckKeyChecksum
	fileContentChanged      = " content changed"
	maxChecksumBytes        = 256 << 20
	fileChangeSize          = "size"
	fileChangeSizeThreshold = "size_threshold"
	fileChangePermissions   = "permissions"
	fileChangeOwner         = "owner"
	fileChangeOlderThan     = "older_than"

	fileStatePermMask = 0o7777
)

// fileWatcher monitors configured files/directories (optionally their whole
// subtrees) for attribute changes and modification age. It is stateful: it
// remembers each path's attributes across cycles and reports only transitions.
// The baseline is adopted silently on first sight except for the conditions that
// can be judged from a single observation — an already-stale path and one that
// already satisfies a size threshold.
type fileWatcher struct {
	name string
	// severity grades every change this watch reports.
	severity      severity.Level
	paths         []string
	recursive     bool
	includeHidden bool
	// absentOK inverts what a missing path means. By default the watcher asserts
	// its paths exist, which is right for a config file or a database directory.
	// A watch that exists to report a file *appearing* (/root/dead.letter, a core
	// dump, /forcefsck) asserts the opposite, and for it an absent path is the
	// healthy state rather than a permanent failure.
	absentOK  bool
	cond      fileCond
	summary   string
	check     map[string]any
	hook      HookSpec
	notifiers []notify.Notifier
	dryRun    bool
	inPanic   func() bool
	runner    HookRunner
	emit      func(Event)
	publish   func(string, string, checks.Result)
	observe   func(context.Context, checks.Result, bool)
	// recordBand persists one per-cycle state sample of the size threshold:
	// true while no watched path breaches it (an absent path counting whatever
	// absentOK says). nil disables recording. Level-triggered on purpose, where
	// the hook is edge-triggered: the band answers "when was it breached", the
	// hook answers "tell me the moment it happens".
	recordBand func(ok bool, at time.Time)
	now        func() time.Time

	baseline    map[string]fileState
	numberFiles int

	// lstat reads a watched root; nil reads the host.
	lstat func(string) (fs.FileInfo, error)
	// scanTimeout bounds the silence between the entries of a scan; a watcher
	// without one scans inline.
	scanTimeout time.Duration
}

func (w *fileWatcher) edgeMemory() any { return w.baseline }

func (w *fileWatcher) adoptEdgeMemory(memory any) {
	if restored, ok := memory.(map[string]fileState); ok {
		w.baseline = restored
	}
}

// runCycle scans the watched paths, compares each against its baseline, and
// fires one hook (and emits one event) per detected change or age breach. It is
// the Watch.Cycle implementation for a file watch. The baseline only records what
// was reported: a report that a reload or a stop cut is made again by the next
// generation, which adopts the baseline.
func (w *fileWatcher) runCycle(ctx context.Context) {
	if w.baseline == nil {
		w.baseline = map[string]fileState{}
	}
	now := w.clock()
	current, failures := w.boundedScan(ctx, now)
	paths := slices.Sorted(maps.Keys(current)) // shared deterministic order for events and health
	w.numberFiles = fileWatchNumberFiles(current)
	blind := w.blindSpot(current, failures)
	// Establish the confirmed alarm before any edge notification from this scan.
	result := w.snapshot(current, paths, failures, blind)
	if w.observe != nil {
		w.observe(ctx, result, observeOnlyCycle(ctx))
	} else if w.publish != nil {
		w.publish(w.name, checks.CheckTypeFile, result)
	}
	// The sample reads the fresh scan, never the baseline: observe-only cycles
	// rewrite the baseline's breached flag to preserve edge detection, and a
	// state series must report the level the scan actually saw.
	w.recordBandSample(current, blind, now)

	var stale []staleFile
	observeOnly := observeOnlyCycle(ctx)
	for _, p := range paths {
		if ctx.Err() != nil {
			return // shutting down: stop firing
		}
		cur := current[p]
		prev, known := w.baseline[p]
		if known && cur.older && prev.older {
			cur.olderFired = prev.olderFired
		}
		if !observeOnly && cur.older && !cur.olderFired {
			stale = append(stale, staleFile{path: p, state: cur})
		}
		if observeOnly {
			// The startup observation must not swallow the edge: recording a
			// fresh breach here would make the first real cycle see it as the
			// prior state and stay silent forever. older_than avoids this by
			// latching olderFired only on a real cycle; mirror that.
			cur.breached = known && prev.breached
			w.baseline[p] = cur
			continue
		}
		if known {
			w.baseline[p] = w.diff(ctx, p, prev, cur)
			continue
		}
		// A path seen for the first time already over its size threshold has
		// crossed into the condition as far as this watcher can tell — the same
		// rule older_than follows for a path that is already stale when first
		// seen. The change conditions (size on: change, permissions, owner) have
		// no prior to compare against and stay silent on adoption.
		if w.cond.sizeOp != "" && cur.breached {
			cur.breached = w.fireSizeThreshold(ctx, p, cur)
		}
		w.baseline[p] = cur
	}
	w.latchOlderFired(w.fireOlderThanBatch(ctx, stale))

	// Deletions: paths we tracked that are absent now.
	for _, p := range slices.Sorted(maps.Keys(w.baseline)) {
		if _, ok := current[p]; ok || failures.covering(p) != nil {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if w.cond.onDelete && !observeOnly && !w.fire(ctx, p, fileChangeDeleted, p+" no longer exists", map[string]any{
			sermoEnvOld: strconv.FormatInt(w.baseline[p].size, envFormatBase),
		}) {
			return
		}
		delete(w.baseline, p)
	}
}

// recordBandSample persists this cycle's size-threshold state. With no size
// predicate there is no band; with no watched path the state is what absentOK
// declares absence to mean — an explicit sample either way, never a gap, so a
// dead-letter file that stays absent draws an unbroken OK band rather than
// unmonitored hatching. A scan with a blind spot saw no such level.
func (w *fileWatcher) recordBandSample(current map[string]fileState, blind error, at time.Time) {
	if w.recordBand == nil || w.cond.sizeOp == "" || blind != nil {
		return
	}
	ok := w.missingRequiredRoot(current, nil) == ""
	for _, st := range current {
		if st.breached {
			ok = false
			break
		}
	}
	w.recordBand(ok, at)
}

func (w *fileWatcher) snapshot(current map[string]fileState, paths []string, failures readFailures, blind error) checks.Result {
	path, sample, roots := firstFileWatchRoot(w.paths, current)
	failedPath, trigger, message := w.failure(current, paths, failures)
	if failedPath != "" {
		path, sample = failedPath, current[failedPath]
	}
	if path == "" {
		path = w.paths[0]
	}
	data := map[string]any{checks.DataKeyPaths: w.paths, checks.DataKeyPath: path}
	result := checks.Result{Check: w.name, OK: failedPath == "", Message: message, Data: data}
	// A breach the scan did see stays a verdict; without one the cycle has no
	// answer for what it could not read.
	if failedPath == "" && blind != nil {
		result.OK, result.Unavailable, result.Message = false, true, blind.Error()
		return result
	}
	if _, present := current[path]; !present {
		if result.OK {
			result.Message = path + ": absent (ok)"
		}
		// An absent path has no measurement for a summary template. Keep the
		// absence diagnostic instead of substituting a different path's data.
		return result
	}
	data[checks.DataKeyKind] = sample.kind
	data[checks.DataKeySize] = sample.size
	data[checks.DataKeyMode] = fmt.Sprintf(checks.FileModeFormat, sample.perm)
	data[checks.CheckKeyOwner] = fmt.Sprintf(checks.FileOwnerFormat, sample.uid, sample.gid)
	data[checks.DataKeyModifiedAt] = sample.modifiedAt.UTC().Format(time.RFC3339)
	age := sample.age
	if !sample.dated {
		// A recursive root directory carries no age of its own; the freshness
		// reading is the oldest file it holds.
		age = fileWatchOldestAge(current)
	}
	if w.cond.olderThan > 0 {
		data[checks.DataKeyAge] = units.HumanizeDuration(age.Round(time.Second))
	}
	if w.recursive {
		data[watchReadingFieldEntries] = max(len(current)-roots, 0)
	}
	if result.Message == "" {
		result.Message = fmt.Sprintf("%s size %d", path, sample.size)
	}
	if w.summary != "" {
		data[checks.DataKeyNumberFiles] = w.numberFiles
		if trigger == fileChangeSizeThreshold || w.cond.olderThan == 0 {
			data[checks.DataKeyValue] = sample.size
		} else {
			data[checks.DataKeyValue] = age
			if trigger == "" {
				trigger = fileChangeOlderThan
			}
		}
		data[checks.DataKeyTrigger] = trigger
	}
	return checks.ApplySummary(w.summary, w.check, result)
}

// failure keeps level predicates separate from attribute-change edges: a stale
// or oversized file remains unhealthy until repaired, while a permission or
// ownership change alone does not create a permanent failure. Its path selects
// the same measurement for the message, structured data and summary template.
func (w *fileWatcher) failure(current map[string]fileState, paths []string, failures readFailures) (path, trigger, message string) {
	if path := w.missingRequiredRoot(current, failures); path != "" {
		return path, "", path + ": not found"
	}
	for _, path := range paths {
		st := current[path]
		if st.breached {
			return path, fileChangeSizeThreshold, w.sizeThresholdMessage(path, st)
		}
		if st.older {
			return path, fileChangeOlderThan, w.olderThanMessage(path, st)
		}
	}
	// The shared alarm publishes one episode even without direct notifiers.
	// Prefer persistent failures above so they cannot be hidden by a change.
	if w.cond.checksumChange {
		for _, path := range paths {
			if fileChecksumChanged(w.baseline[path], current[path]) {
				return path, fileChangeChecksum, path + fileContentChanged
			}
		}
	}
	return "", "", ""
}

func fileChecksumChanged(prev, cur fileState) bool {
	return prev.hashed && cur.hashed && prev.checksum != cur.checksum
}

func (w *fileWatcher) missingRequiredRoot(current map[string]fileState, failures readFailures) string {
	if !w.absentOK {
		for _, path := range w.paths {
			if _, exists := current[path]; !exists && failures[path] == nil {
				return path
			}
		}
	}
	return ""
}

// fileWatchOldestAge is the age of the oldest entry older_than judges, or zero
// when the scan dated none.
func fileWatchOldestAge(current map[string]fileState) time.Duration {
	var oldest time.Duration
	for _, state := range current {
		if state.dated {
			oldest = max(oldest, state.age)
		}
	}
	return oldest
}

func fileWatchNumberFiles(current map[string]fileState) int {
	count := 0
	for _, state := range current {
		if state.kind == checks.CountKindFile {
			count++
		}
	}
	return count
}

// readFailures are the paths a scan could not read for a reason other than their
// absence: a stale handle, an I/O error, a permission. What they hide is unknown,
// not gone, so none of it may read as a deletion.
type readFailures map[string]error

// note records err unless it says path does not exist, which the comparison
// against the baseline handles as a deletion. ENOTDIR says so too: a parent that
// is no longer a directory leaves nothing at that path.
func (f readFailures) note(path string, err error) {
	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		f[path] = err
	}
}

// covering returns the failure that keeps path out of sight, its own or that of
// a directory above it.
func (f readFailures) covering(path string) error {
	for failed, err := range f {
		if path == failed || strings.HasPrefix(path, failed+string(filepath.Separator)) {
			return err
		}
	}
	return nil
}

// blindSpot returns the failure that keeps a configured root or a tracked entry
// out of sight. A subdirectory that never yielded an entry tracks nothing, so it
// stays a skip instead of turning the watch unavailable for good.
func (w *fileWatcher) blindSpot(current map[string]fileState, failures readFailures) error {
	if len(failures) == 0 {
		return nil
	}
	for _, root := range w.paths {
		if err := failures[root]; err != nil {
			return err
		}
	}
	for _, path := range slices.Sorted(maps.Keys(w.baseline)) {
		if _, seen := current[path]; !seen {
			if err := failures.covering(path); err != nil {
				return err
			}
		}
	}
	return nil
}

// fileScan is one scan's outcome, returned whole through fileScans.
type fileScan struct {
	current  map[string]fileState
	failures readFailures
}

// fileScans holds the scans that have not returned. A stat or walk on a hard
// network mount whose server is gone blocks in the kernel where no context
// reaches it, and a cycle stuck there holds every reload and shutdown behind the
// generation's join. It outlives a reload, which rebuilds the watcher but must
// not stack another scan on the same tree.
var fileScans = hostfs.NewInFlight[fileScan]("scan", hostfs.ErrHung, 0)

// boundedScan runs scan under fileScans. Only silence gives a scan up: a large
// tree keeps answering, and a limit on the whole walk would fail it the same way
// on every cycle. ctx ends the wait, so a slow scan holds no reload. The scan keeps
// to its own results, so abandoning it leaves nothing behind but the goroutine. A
// scan that gave no answer says nothing about any path: every root counts as a
// read failure, the path that keeps the baselines and reports the cycle unavailable.
func (w *fileWatcher) boundedScan(ctx context.Context, now time.Time) (map[string]fileState, readFailures) {
	key := fmt.Sprintf("%s\x00%v\x00%v", w.name, w.paths, w.check)
	scan, err := fileScans.DoSteps(ctx, key, w.scanTimeout, func(step func()) (fileScan, error) {
		current, failures := w.scan(now, step)
		return fileScan{current: current, failures: failures}, nil
	})
	if err == nil {
		return scan.current, scan.failures
	}
	failures := readFailures{}
	for _, root := range w.paths {
		failures[root] = fmt.Errorf("%s: %w", root, err)
	}
	return map[string]fileState{}, failures
}

// scan returns the current attributes of the watched path and, when recursive
// and the path is a directory, every entry in its subtree, plus the paths it
// could not read. Symlinks are stat'd as links (never followed), so a link is
// watched as itself, not its target. step is called for every entry read.
//
// A recursive scan dates only regular files for older_than: a symlink's own
// mtime never moves when its target is refreshed, and a directory's moves only
// when entries are added or removed, so neither says how old the data is. A
// compatibility link left in a database directory would otherwise keep a
// freshness watch failing forever.
func (w *fileWatcher) scan(now time.Time, step func()) (map[string]fileState, readFailures) {
	out := map[string]fileState{}
	failures := readFailures{}
	lstat := w.lstat
	if lstat == nil {
		lstat = hostfs.LstatTarget
	}
	for _, root := range w.paths {
		info, err := lstat(root)
		step()
		if err != nil {
			failures.note(root, err)
			continue
		}
		state := w.stateOf(info, now, !w.recursive || info.Mode().IsRegular())
		if w.cond.checksumChange {
			if err := state.hashContent(root, info); err != nil {
				failures[root] = err
				continue
			}
		}
		out[root] = state
		if w.recursive && info.IsDir() {
			w.scanDir(root, now, step, out, failures)
		}
	}
	return out, failures
}

func (w *fileWatcher) scanDir(root string, now time.Time, step func(), out map[string]fileState, failures readFailures) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		step()
		if walkErr != nil {
			failures.note(p, walkErr)
			return nil // the rest of the tree is still scanned
		}
		if p == root {
			return nil // skip the root; it was already added above
		}
		if !w.includeHidden && checks.IsHiddenDescendant(root, p, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, infoErr := d.Info()
		if infoErr != nil {
			failures.note(p, infoErr)
			return nil // the rest of the tree is still scanned
		}
		out[p] = w.stateOf(fi, now, fi.Mode().IsRegular())
		return nil
	})
}

// The digest stays in the per-path baseline. A replacement during the scan
// must not pair metadata from one inode with the contents of another.
func (s *fileState) hashContent(path string, info fs.FileInfo) error {
	if !info.Mode().IsRegular() || info.Size() > maxChecksumBytes {
		return fmt.Errorf("checksum %s requires a regular file of at most %d bytes", path, maxChecksumBytes)
	}
	f, err := hostfs.OpenNoFollowTarget(path)
	if err != nil {
		return fmt.Errorf("open %s for checksum: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s for checksum: %w", path, err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return fmt.Errorf("%s replaced while opening for checksum", path)
	}
	h := sha256.New()
	size, err := io.Copy(h, io.LimitReader(f, info.Size()+1))
	if err != nil {
		return fmt.Errorf("checksum %s: %w", path, err)
	}
	after, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s after checksum: %w", path, err)
	}
	if size != info.Size() || after.Size() != size || !after.ModTime().Equal(info.ModTime()) {
		return fmt.Errorf("%s changed while computing checksum", path)
	}
	h.Sum(s.checksum[:0])
	s.hashed = true
	return nil
}

// stateOf reads one entry's attributes; dated says whether older_than judges
// its modification age (see scan).
func (w *fileWatcher) stateOf(info fs.FileInfo, now time.Time, dated bool) fileState {
	st := fileState{size: info.Size(), kind: checks.FileKind(info.Mode()), modifiedAt: info.ModTime(), dated: dated}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		// Mode is uint32 on every Linux GOARCH we target (see syscall.Stat_t).
		st.perm = sys.Mode & fileStatePermMask
		st.uid, st.gid = sys.Uid, sys.Gid
	}
	if w.cond.sizeOp != "" {
		st.breached = cfgval.CompareFloat(float64(st.size), w.cond.sizeOp, w.cond.sizeValue)
	}
	if w.cond.olderThan > 0 && dated {
		st.age = now.Sub(st.modifiedAt)
		st.older = st.age > w.cond.olderThan
	}
	return st
}

// fireSizeThreshold reports a path whose size satisfies the configured
// threshold, whether it crossed into it while being watched or arrived that way.
func (w *fileWatcher) fireSizeThreshold(ctx context.Context, path string, cur fileState) bool {
	val := strconv.FormatFloat(w.cond.sizeValue, envFloatFormat, envFloatPrecisionAuto, envFloatBits)
	return w.fire(ctx, path, fileChangeSizeThreshold,
		w.sizeThresholdMessage(path, cur), map[string]any{
			sermoEnvSize:  cur.size,
			sermoEnvOp:    w.cond.sizeOp,
			sermoEnvValue: val,
		})
}

func (w *fileWatcher) sizeThresholdMessage(path string, cur fileState) string {
	value := strconv.FormatFloat(w.cond.sizeValue, envFloatFormat, envFloatPrecisionAuto, envFloatBits)
	return fmt.Sprintf("%s size %d %s %s", path, cur.size, w.cond.sizeOp, value)
}

// diff fires a hook for each configured attribute that changed between prev and
// cur for one path. It returns the state to remember: an attribute whose report
// was cut keeps its previous value, so that the change is still seen.
func (w *fileWatcher) diff(ctx context.Context, path string, prev, cur fileState) fileState {
	c, reported := w.cond, cur
	if c.checksumChange && fileChecksumChanged(prev, cur) &&
		!w.fire(ctx, path, fileChangeChecksum, path+fileContentChanged, nil) {
		reported.checksum = prev.checksum
	}
	if c.sizeChange && cur.size != prev.size &&
		!w.fire(ctx, path, fileChangeSize, fmt.Sprintf("%s size %d -> %d", path, prev.size, cur.size), map[string]any{
			sermoEnvOld:  strconv.FormatInt(prev.size, envFormatBase),
			sermoEnvNew:  strconv.FormatInt(cur.size, envFormatBase),
			sermoEnvSize: cur.size,
		}) {
		reported.size = prev.size
	}
	// Edge-triggered: fire only when the threshold is newly crossed.
	if c.sizeOp != "" && cur.breached && !prev.breached {
		reported.breached = w.fireSizeThreshold(ctx, path, cur)
	}
	if c.permChange && cur.perm != prev.perm &&
		!w.fire(ctx, path, fileChangePermissions, fmt.Sprintf("%s permissions "+checks.FileModeFormat+" -> "+checks.FileModeFormat, path, prev.perm, cur.perm), map[string]any{
			sermoEnvOld: fmt.Sprintf(checks.FileModeFormat, prev.perm),
			sermoEnvNew: fmt.Sprintf(checks.FileModeFormat, cur.perm),
		}) {
		reported.perm = prev.perm
	}
	if c.ownerChange && (cur.uid != prev.uid || cur.gid != prev.gid) &&
		!w.fire(ctx, path, fileChangeOwner,
			fmt.Sprintf("%s owner %d:%d -> %d:%d", path, prev.uid, prev.gid, cur.uid, cur.gid), map[string]any{
				sermoEnvOld: fmt.Sprintf(checks.FileOwnerFormat, prev.uid, prev.gid),
				sermoEnvNew: fmt.Sprintf(checks.FileOwnerFormat, cur.uid, cur.gid),
			}) {
		reported.uid, reported.gid = prev.uid, prev.gid
	}
	return reported
}

// fileOlderThanListedPaths bounds how many stale paths an aggregated
// older-than event names; the rest collapse into a "(+N more)" suffix.
const fileOlderThanListedPaths = 5

// staleFile is one path that crossed older_than this cycle.
type staleFile struct {
	path  string
	state fileState
}

// fireOlderThanBatch fires the paths that crossed older_than this cycle. A
// single path keeps the classic per-file fire; several paths run the hook once
// per file (its SERMO_PATH contract) but emit ONE aggregated event and
// notification, so a directory of stale files cannot burst identical events
// with the same timestamp. It returns the ones reported in full: a reload or a
// stop may cut the rest.
func (w *fileWatcher) fireOlderThanBatch(ctx context.Context, stale []staleFile) []staleFile {
	if len(stale) == 0 {
		return nil
	}
	if len(stale) == 1 {
		s := stale[0]
		if !w.fire(ctx, s.path, fileChangeOlderThan, w.olderThanMessage(s.path, s.state), w.olderThanExtra(s.state)) {
			return nil
		}
		return stale
	}
	if len(w.hook.Command) > 0 && !w.dryRun && !w.panicking() {
		for i, s := range stale {
			if ctx.Err() == nil && w.runOlderThanHook(ctx, s.path, s.state) {
				continue
			}
			if len(w.notifiers) > 0 {
				return nil // the notification that names them all is owed too
			}
			return stale[:i]
		}
	}
	msg := w.olderThanBatchMessage(stale)
	env := map[string]string{
		sermoEnvWatch:     w.name,
		sermoEnvCheckType: checks.CheckTypeFile,
		sermoEnvChange:    fileChangeOlderThan,
		sermoEnvMessage:   msg,
		sermoEnvValue:     w.cond.olderThan.String(),
	}
	// The hook already ran per file above, so the aggregated dispatch carries
	// no hook of its own.
	if !w.dispatch(ctx, HookSpec{}, msg, env) {
		return nil
	}
	return stale
}

func (w *fileWatcher) latchOlderFired(stale []staleFile) {
	for _, s := range stale {
		reported := w.baseline[s.path]
		reported.olderFired = true
		w.baseline[s.path] = reported
	}
}

func (w *fileWatcher) runOlderThanHook(ctx context.Context, path string, cur fileState) bool {
	extra := w.olderThanExtra(cur)
	msg := w.summaryMessage(path, fileChangeOlderThan, w.olderThanMessage(path, cur), extra)
	env := map[string]string{
		sermoEnvWatch:     w.name,
		sermoEnvCheckType: checks.CheckTypeFile,
		sermoEnvPath:      path,
		sermoEnvChange:    fileChangeOlderThan,
		sermoEnvMessage:   msg,
		sermoEnvSeverity:  w.severity.Resolved().String(),
	}
	watchValuesEnv(env, extra)
	return runWatchHook(ctx, w.hook, w.runner, w.emitEvent, w.name, msg, env)
}

func (w *fileWatcher) olderThanBatchMessage(stale []staleFile) string {
	listed := make([]string, 0, min(len(stale), fileOlderThanListedPaths))
	for i := range min(len(stale), fileOlderThanListedPaths) {
		listed = append(listed, stale[i].path)
	}
	msg := fmt.Sprintf("%d files older than %s: %s", len(stale), units.HumanizeDuration(w.cond.olderThan), strings.Join(listed, displayListSeparator))
	if extra := len(stale) - len(listed); extra > 0 {
		msg += fmt.Sprintf(" (+%d more)", extra)
	}
	return msg
}

func (w *fileWatcher) olderThanMessage(path string, cur fileState) string {
	return fmt.Sprintf("%s was modified at %s and is older than %s", path, cur.modifiedAt.UTC().Format(time.RFC3339), units.HumanizeDuration(w.cond.olderThan))
}

func (w *fileWatcher) olderThanExtra(cur fileState) map[string]any {
	return map[string]any{
		sermoEnvModifiedAt: cur.modifiedAt.UTC().Format(time.RFC3339),
		sermoEnvAgeSeconds: cur.age,
		sermoEnvValue:      w.cond.olderThan.String(),
	}
}

func (w *fileWatcher) panicking() bool {
	return w.inPanic != nil && w.inPanic()
}

func (w *fileWatcher) clock() time.Time {
	return clockOrNow(w.now)()
}

// firstFileWatchRoot returns the first configured root that exists, which the
// reading describes, and how many configured roots exist, so the entry count
// excludes every root rather than only the first.
func firstFileWatchRoot(paths []string, current map[string]fileState) (path string, root fileState, present int) {
	seen := make(map[string]bool, len(paths))
	for _, candidate := range paths {
		state, ok := current[candidate]
		if !ok || seen[candidate] {
			continue
		}
		seen[candidate] = true
		if present == 0 {
			path, root = candidate, state
		}
		present++
	}
	return path, root, present
}

// fire runs the watch's hook for one change and emits a matching event. A hook
// failure is reported but never aborts the cycle (other changes still fire). It
// reports false when a reload or a stop cut it.
func (w *fileWatcher) fire(ctx context.Context, path, change, msg string, extra map[string]any) bool {
	if ctx.Err() != nil {
		return false
	}
	msg = w.summaryMessage(path, change, msg, extra)
	if !w.levelChange(path, change) {
		w.emitEvent(Event{Watch: w.name, Kind: eventKindFiring, Severity: w.severity, Check: change, Message: msg, Notice: true})
	}
	env := map[string]string{
		sermoEnvWatch:     w.name,
		sermoEnvCheckType: checks.CheckTypeFile,
		sermoEnvPath:      path,
		sermoEnvChange:    change,
		sermoEnvMessage:   msg,
	}
	watchValuesEnv(env, extra)
	return w.dispatch(ctx, w.hook, msg, env)
}

// levelChange reports whether the published result carries the change too, so
// that the watch's own episode records it (see failure). Any other change is over
// once it is seen: its event is a notice that no recovery closes.
func (w *fileWatcher) levelChange(path, change string) bool {
	switch change {
	case fileChangeSizeThreshold, fileChangeOlderThan, fileChangeChecksum:
		return true
	case fileChangeDeleted:
		return !w.absentOK && slices.Contains(w.paths, path)
	default:
		return false
	}
}

func (w *fileWatcher) summaryMessage(path, change, message string, extra map[string]any) string {
	if w.summary == "" {
		return message
	}
	data := map[string]any{
		checks.DataKeyPath:        path,
		checks.DataKeyTrigger:     change,
		checks.DataKeyNumberFiles: w.numberFiles,
	}
	addSummaryAge(data, extra)
	if size, ok := extra[sermoEnvSize].(int64); ok {
		data[checks.DataKeySize] = size
		data[checks.DataKeyValue] = size
	}
	if value, ok := extra[sermoEnvValue]; ok {
		if _, found := data[checks.DataKeyValue]; !found {
			data[checks.DataKeyValue] = value
		}
	}
	return checks.ApplySummary(w.summary, w.check, checks.Result{Check: w.name, Message: message, Data: data}).Message
}

func (w *fileWatcher) emitEvent(e Event) { emitSafe(w.emit, e) }

// dispatch runs a change's actions, with the hook that is still to run for it. An
// alert-only watch has none, whatever the dry-run or panic mode.
func (w *fileWatcher) dispatch(ctx context.Context, hook HookSpec, msg string, env map[string]string) bool {
	if len(w.hook.Command) == 0 && len(w.notifiers) == 0 {
		return true
	}
	return dispatchWatchFire(ctx, watchFireSpec{
		name:        w.name,
		hook:        hook,
		runner:      w.runner,
		notifiers:   w.notifiers,
		inPanic:     w.inPanic,
		dryRun:      w.dryRun,
		emit:        w.emitEvent,
		dryRunLabel: watchDryRunMessage(w.hook, w.notifiers),
		panicLabel:  "panic mode: hook/notify suppressed",
		severity:    w.severity,
	}, msg, env)
}
