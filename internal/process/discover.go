package process

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"sermo/internal/cfgval"
	"sermo/internal/hostfs"
	"sermo/internal/mounts"
	"slices"
	"strings"
)

// Discoverer finds a service's processes through its selectors and the process
// tree.
type Discoverer struct {
	Reader       Reader
	ResolveUser  UserResolver
	ResolveGroup UserResolver // group-name -> GID (osGroupResolver); for command_match group
	// BackendPIDs reports backend-provided PIDs (systemd cgroup process set and
	// MainPID), tried first. Optional.
	//
	// The first PID is the backend's principal process when it can name one
	// (servicemgr puts systemd's MainPID ahead of the cgroup set; a container
	// reports its init PID). Stray classification relies on that order, and its
	// failure mode is safe: a backend that names no principal makes the first
	// live cgroup member look like one, which only ever leaves a stray unlabelled.
	//
	// Monitoring reads it without the query error (see DiscoveryPIDs).
	BackendPIDs func() []int
	// FreshBackendPIDs reports the same PIDs as BackendPIDs, read live, with
	// the query's error. Observe and ObserveTracked use it instead, so the
	// evidence an operation acts on never comes from a cached backend answer,
	// and a query that did not answer leaves absence unproven: a unit member no
	// selector describes (a KillMode=process remnant running another
	// executable) is visible only in the backend's set. Optional.
	FreshBackendPIDs func() ([]int, error)
	// ProcessOwnership classifies kernel cgroup evidence. foreign excludes a
	// process owned by another unit; unknown ownership forbids signaling an
	// unlinked executable found outside the attributed tree.
	ProcessOwnership func(Identity) (foreign, known bool)
	// KeepChildren is the service's stop_policy.keep_children: every discovered
	// process that is not a principal is delegated, so a stop never waits for or
	// signals it. See markKeptChildren.
	KeepChildren bool
}

// NewDiscovererWithUserLookup returns a Discoverer backed by the host /proc and
// the provided user/group lookup policy. A nil lookup uses DefaultUserLookup.
func NewDiscovererWithUserLookup(lookup *UserLookup) Discoverer {
	if lookup == nil {
		lookup = DefaultUserLookup()
	}
	return Discoverer{
		Reader:       OSReader{LookupUserName: lookup.Username},
		ResolveUser:  lookup.ResolveUser,
		ResolveGroup: lookup.ResolveGroup,
	}
}

func (d Discoverer) reader() Reader {
	if d.Reader != nil {
		return d.Reader
	}
	lookup := DefaultUserLookup()
	return OSReader{LookupUserName: lookup.Username}
}

func (d Discoverer) resolveUser() UserResolver {
	if d.ResolveUser != nil {
		return d.ResolveUser
	}
	return DefaultUserLookup().ResolveUser
}

func (d Discoverer) resolveGroup() UserResolver {
	if d.ResolveGroup != nil {
		return d.ResolveGroup
	}
	return DefaultUserLookup().ResolveGroup
}

// Discover applies backend-provided PID seeds and pidfiles first. When either
// names a live process, command selectors only label members of those trees;
// otherwise they discover roots across the snapshot. Descendants are included
// and deduplicated by PID.
// Non-fatal problems (missing pidfile, dead pid) are returned as warnings.
func (d Discoverer) Discover(selectors []Selector) ([]Process, []string) {
	reader := d.reader()
	resolve := d.resolveUser()

	backendPIDs := backendPIDSeeds(d.BackendPIDs)
	if len(backendPIDs) == 0 && len(selectors) == 0 {
		return nil, nil
	}
	idx := snapshotIndexFor(reader)
	snapshot := idx.byPID

	found := make(map[int]Process, len(backendPIDs))
	order := make([]int, 0, len(backendPIDs))
	add := func(id Identity, role, source string) {
		if _, ok := found[id.PID]; ok {
			return
		}
		found[id.PID] = ToProcess(id, role, source)
		order = append(order, id.PID)
	}

	// 0. backend-provided PIDs (systemd cgroup + MainPID).
	// principal is the unit's own process as the backend names it: the first seed
	// that is actually running. Stray classification needs it, and nothing else
	// in Discover distinguishes it — every seed gets Role "main".
	for _, pid := range backendPIDs {
		if id, ok := snapshot[pid]; ok {
			add(id, RoleMain, SourceBackend)
		}
	}
	backendCount := len(order)

	// 1. pidfiles.
	recycled := func(id Identity) bool { return d.recycledPID(selectors, id, resolve) }
	pidfileClaimed, warnings := addPidfileSelectors(selectors, snapshot, found, add, recycled, backendCount > 0)

	// 2. An attributed process tree is stronger evidence than a shared exe/user.
	// Scanning outside it would charge every PHP-FPM pool (or other instance)
	// for its neighbours' memory and treat their processes as this unit's own.
	candidates := idx.sorted
	var children []int
	childrenComputed := len(order) > 0
	if childrenComputed {
		children = descendants(idx.children, order)
	}
	if len(selectors) == 0 {
		candidates = nil
	} else if childrenComputed {
		// Backend and pidfile seeds already have a role that a command
		// match cannot override. Keep the child traversal order for step 3.
		candidates = slices.Clone(children)
		slices.Sort(candidates)
	}
	for _, pid := range candidates {
		id := snapshot[pid]
		for i := range selectors {
			if selectors[i].Type == SelectorCommandMatch && d.selects(&selectors[i], id, resolve) {
				// Outside an attributed tree a process another unit owns is
				// never this service's. The ownership verdict does not depend
				// on the selector, so it is read only for a match. A delegated
				// selector is the exception: it names a process another manager
				// owns (libvirt keeps a network's dnsmasq in its daemon's group
				// and a guest's emulator in a machine scope), and the match is
				// observe-only, so attributing it grants no signal authority.
				if childrenComputed || selectors[i].Delegated || !d.foreignProcess(id) {
					add(id, selectors[i].Name, SelectorCommandMatch)
				}
				break
			}
		}
	}

	// 3. descendants from the process tree.
	if !childrenComputed {
		children = descendants(idx.children, order)
	}
	for _, pid := range children {
		add(snapshot[pid], RoleChild, SourceChild)
	}

	// 4. delegated marking. The helper keeps the common no-delegation case on a
	// cheap fast path and owns the extra identity/tree work for the few services
	// that need it.
	d.markDelegated(selectors, found, idx, resolve)
	if d.KeepChildren {
		d.markKeptChildren(selectors, found, idx, resolve, pidfileClaimed)
	}

	// 5. stray marking, after delegation so a delegated workload is never also a
	// stray. The first live backend PID is the principal. Only additional
	// backend PIDs can be strays.
	if backendCount > 1 {
		d.markStrays(selectors, found, idx, resolve, order[0], pidfileClaimed)
	}

	result := make([]Process, 0, len(order))
	for _, pid := range order {
		result = append(result, found[pid])
	}
	return result, warnings
}

// selects reports whether discovery attributes id to a command selector. A
// delegated selector also keeps a process whose binary was replaced: the package
// upgrade that replaced dnsmasq must not make a libvirt network read as having no
// processes, and attributing to a delegated selector only observes. markDelegated
// keeps it delegated through the same deleted-executable match.
func (d Discoverer) selects(sel *Selector, id Identity, resolve UserResolver) bool {
	return d.matches(sel, id, resolve) || (sel.Delegated && d.matchesDeletedExe(sel, id, resolve))
}

// addPidfileSelectors resolves the pidfile selectors. Candidate paths (e.g.
// per-OS variants) are tried in order; the first that points at a running
// process wins, and only when none do is the most relevant failure reported —
// and only when the backend named no process, which is stronger evidence than a
// pidfile either way.
//
// The returned set records the live PIDs a pidfile named, whether or not add kept
// the label: a backend seed wins the first write, so a daemon named by its own
// pidfile would otherwise look unclaimed to stray classification.
func addPidfileSelectors(selectors []Selector, snapshot map[int]Identity, found map[int]Process, add func(Identity, string, string), recycled func(Identity) bool, hasBackendProcess bool) (map[int]bool, []string) {
	claimed := map[int]bool{}
	var warnings []string
	for i := range selectors {
		sel := &selectors[i]
		if sel.Type != SelectorPidfile {
			continue
		}
		var lastWarn, uncertainWarn string
		matched := false
		for _, path := range sel.Paths {
			pid, err := hostfs.ReadPidfile(path)
			if err != nil {
				switch {
				case errors.Is(err, fs.ErrNotExist):
					// A missing pidfile is a proven absence, not an uncertainty:
					// after a stop it is the expected healthy state. The stable
					// suffix lets UncertainWarnings tell the two apart.
					lastWarn = fmt.Sprintf("pidfile %q (%s)%s", path, sel.Name, pidfileAbsentSuffix)
				case errors.Is(err, hostfs.ErrEmptyPidfile):
					// An empty pidfile names no process either. Read as an
					// uncertainty, the one a failed start leaves behind refused
					// every later restart, keeping the service down until an
					// operator removed it.
					lastWarn = fmt.Sprintf("pidfile %q (%s)%s", path, sel.Name, pidfileEmptySuffix)
				default:
					uncertainWarn = fmt.Sprintf("pidfile %q (%s): %v", path, sel.Name, err)
				}
				continue
			}
			id, ok := snapshot[pid]
			if !ok || recycled(id) {
				lastWarn = fmt.Sprintf("pidfile %q (%s) references pid %d%s", path, sel.Name, pid, pidfileNotRunningSuffix)
				continue
			}
			add(id, sel.Name, SelectorPidfile)
			claimed[pid] = true
			// A pidfile assigned to any other role names that role, not the daemon.
			if sel.Name == RoleMain || sel.Name == SelectorPidfile {
				proc := found[pid]
				proc.MainPidfile = true
				found[pid] = proc
			}
			matched = true
			break
		}
		if uncertainWarn != "" {
			lastWarn = uncertainWarn
		}
		if !matched && lastWarn != "" && !hasBackendProcess {
			warnings = append(warnings, lastWarn)
		}
	}
	return claimed, warnings
}

// markDelegated marks processes matched by delegated selectors and propagates
// that ownership down their child trees. Most services declare no such selector,
// so they return after one selector scan without extra process matching, maps or
// tree traversal.
func (d Discoverer) markDelegated(selectors []Selector, found map[int]Process, idx *snapshotIndex, resolve UserResolver) {
	var delegatedSelectors []Selector
	for _, selector := range selectors {
		if selector.Delegated {
			delegatedSelectors = append(delegatedSelectors, selector)
		}
	}
	if len(delegatedSelectors) == 0 {
		return
	}

	// Resolve by identity rather than by role: a backend seed labels every PID
	// in the unit's cgroup Role "main" before command selectors name workload
	// children. Delegation then flows down the tree because a workload owns
	// everything it spawns.
	//
	// claimedBy also accepts a process whose binary was replaced on disk. The
	// workload remains delegated after an upgrade, independently of whether its
	// kernel-held executable can be verified for ordinary residual cleanup.
	// Delegation only ever removes authority — it can never make a process
	// signallable — so recognizing a stale-binary process here cannot widen what
	// Sermo may signal.
	delegated := map[int]bool{}
	for pid := range found {
		if d.claimedBy(delegatedSelectors, idx.byPID[pid], resolve) {
			delegated[pid] = true
		}
	}
	for _, pid := range descendants(idx.children, slices.Sorted(maps.Keys(delegated))) {
		delegated[pid] = true
	}
	for pid := range delegated {
		if proc, ok := found[pid]; ok {
			proc.Delegated = true
			found[pid] = proc
		}
	}
}

// markKeptChildren applies stop_policy.keep_children: every discovered process
// that is not a principal is delegated, so a stop neither waits for it nor
// signals it. It runs after markDelegated, so an explicit delegated selector
// still wins. Delegation only ever removes signal authority, so this cannot
// widen what Sermo may signal.
//
// A principal is a pidfile PID, a process matched by a non-delegated selector
// (a binary replaced on disk included) that descends from no process matched by
// that same selector, or — failing closed — a process whose executable cannot be
// read and that descends from no matched process at all. What the daemon forked
// is kept even when it re-executes the same binary as the same user (a cronie
// job runner); a surviving earlier daemon instance is reparented to PID 1, so it
// is still a principal and still blocks the start. This pass reads one snapshot:
// RetainSurvivors carries a kept verdict past the daemon's own exit. A supervisor
// declared by its own selector does not hide the daemon below it. The backend's
// first PID is not trusted on its own: once a systemd unit's daemon exits, the
// first PID it lists is just a kept workload process.
func (d Discoverer) markKeptChildren(selectors []Selector, found map[int]Process, idx *snapshotIndex, resolve UserResolver, pidfileClaimed map[int]bool) {
	principalSelectors := slices.DeleteFunc(slices.Clone(selectors), func(s Selector) bool { return s.Delegated })
	claims := map[int][]int{}
	for pid := range found {
		for i := range principalSelectors {
			if d.claimedBy(principalSelectors[i:i+1], idx.byPID[pid], resolve) {
				claims[pid] = append(claims[pid], i)
			}
		}
	}
	for pid, proc := range found {
		if proc.Delegated || pidfileClaimed[pid] {
			continue
		}
		id := idx.byPID[pid]
		if own := claims[pid]; len(own) > 0 {
			if !hasAncestor(idx, pid, func(ancestor int) bool { return sharesSelector(claims[ancestor], own) }) {
				continue
			}
		} else if !id.ExeOK && id.ExePrev == "" {
			if !hasAncestor(idx, pid, func(ancestor int) bool { return len(claims[ancestor]) > 0 }) {
				continue
			}
		}
		proc.Delegated, proc.Kept = true, true
		found[pid] = proc
	}
}

// hasAncestor reports whether any ancestor of pid in the snapshot satisfies
// match. The walk is bounded by the snapshot size, so a malformed parent cycle
// ends.
func hasAncestor(idx *snapshotIndex, pid int, match func(int) bool) bool {
	for range len(idx.byPID) {
		id, ok := idx.byPID[pid]
		if !ok || id.PPID <= 0 || id.PPID == pid {
			return false
		}
		pid = id.PPID
		if match(pid) {
			return true
		}
	}
	return false
}

func sharesSelector(a, b []int) bool {
	return slices.ContainsFunc(a, func(i int) bool { return slices.Contains(b, i) })
}

// markStrays flags the cgroup members the init backend attributes to the unit
// that nothing claims: not the principal process, not part of its live process
// tree, named by no pidfile and matched by no command selector. Cgroup
// membership is the kernel's own attribution, so these processes do belong to
// the service even though Sermo cannot say what they are.
//
// Excluding the principal's tree is what makes the label mean something. A
// daemon's workers are its descendants, so a healthy unit produces no strays at
// all; a process that survived into the cgroup without an ancestry chain back to
// the principal was reparented to PID 1, which is exactly the leftover an
// operator needs to see. It also keeps the label from covering the daemon's own
// workers on a service that declares no `processes:` block, where every selector
// match is unavailable and reporting the whole cgroup would be noise.
//
// The label is descriptive only: a stray is signalled only as a residual of a
// stop, through KillPolicy like every other residual, so nothing here widens
// what Sermo may signal.
func (d Discoverer) markStrays(selectors []Selector, found map[int]Process, idx *snapshotIndex, resolve UserResolver, principal int, pidfileClaimed map[int]bool) {
	owned := map[int]bool{principal: true}
	for _, pid := range descendants(idx.children, []int{principal}) {
		owned[pid] = true
	}
	for pid, proc := range found {
		if proc.Source != SourceBackend || proc.Delegated || owned[pid] || pidfileClaimed[pid] {
			continue
		}
		if d.claimedBy(selectors, idx.byPID[pid], resolve) {
			continue
		}
		proc.Stray = true
		found[pid] = proc
	}
}

// StaleBinary reports one process still running a binary that was replaced or
// removed on disk — almost always a package upgrade without a service restart.
type StaleBinary struct {
	PID  int    // the running process
	Path string // the path the deleted binary occupied
	// Removed marks a path that holds no file any more: the package was
	// uninstalled, not upgraded, so a restart has nothing to start.
	Removed bool
	// Auxiliary marks a process beside the daemon a main pidfile names that
	// does not run the daemon's executable: the shell and su an init script
	// leaves above it, a helper it spawned. The daemon already runs the
	// installed version, so a restart would renew only these.
	Auxiliary bool
	// Replaced is when the binary was replaced (Unix nanoseconds); zero when
	// unknown.
	Replaced int64
}

// StaleBinariesIn lists the processes of a service whose binary was replaced on
// disk. It covers both ways the condition surfaces: a process the init backend
// or a pidfile already attributed (whose unusable exe is otherwise silent), and
// one an exe selector would have matched but could not, which makes the service
// look like it has no process at all.
//
// It takes the processes discovery already produced for this cycle rather than
// rediscovering them, and reads the snapshot the caller already holds. It is a
// read-only diagnostic: it never widens what Discover selects or authorizes
// signaling. Operation observation separately verifies cleanup candidates.
func (d Discoverer) StaleBinariesIn(attributed []Process, selectors []Selector) []StaleBinary {
	var out []StaleBinary
	var seen map[int]bool
	mark := func(pid int) bool {
		if seen[pid] {
			return false
		}
		if seen == nil {
			seen = map[int]bool{}
		}
		seen[pid] = true
		return true
	}
	daemons := daemonExecutables(attributed)
	resolve := d.resolveUser()
	for _, p := range attributed {
		if !p.Stray && !p.Kept && p.ExePrev != "" && mark(p.PID) {
			auxiliary := len(daemons) > 0 && !slices.Contains(daemons, p.ExePrev) && !d.namedDeletedProcess(selectors, p.PID, resolve)
			out = append(out, StaleBinary{PID: p.PID, Path: p.ExePrev, Auxiliary: auxiliary, Replaced: p.ExeReplaced})
		}
	}
	// A live backend or pidfile attribution is authoritative.
	// The global deleted-exe fallback exists for backends such as OpenRC that
	// cannot name their processes; using it alongside a live cgroup would claim
	// an unrelated instance merely because its old path and user match a selector.
	if hasProcessAttribution(attributed) || !hasExeSelector(selectors) {
		return out
	}

	idx := snapshotIndexFor(d.reader())
	for _, pid := range idx.deleted {
		id := idx.byPID[pid]
		// Another unit's group names another instance. Unknown ownership is not
		// foreign: OpenRC without per-service cgroups has no other evidence.
		if seen[pid] || d.foreignProcess(id) {
			continue
		}
		if d.namesDeletedExe(selectors, id, resolve) {
			mark(pid)
			out = append(out, StaleBinary{PID: pid, Path: id.ExePrev, Replaced: id.ExeReplaced})
		}
	}
	return out
}

// namesDeletedExe reports a replaced process that one of the service's own exe
// selectors would have matched: the profile names that program as its own.
func (d Discoverer) namesDeletedExe(selectors []Selector, id Identity, resolve UserResolver) bool {
	for i := range selectors {
		if !selectors[i].Delegated && selectors[i].Type == SelectorCommandMatch && d.matchesDeletedExe(&selectors[i], id, resolve) {
			return true
		}
	}
	return false
}

// namedDeletedProcess is namesDeletedExe for an attributed process. A main
// pidfile does not always name the daemon: an OpenRC supervisor writes its own
// PID there, and the program it runs would read as a helper beside it. What
// the profile declares as the service's program is never one.
func (d Discoverer) namedDeletedProcess(selectors []Selector, pid int, resolve UserResolver) bool {
	if !hasExeSelector(selectors) {
		return false
	}
	id, ok := d.reader().Identity(pid)
	return ok && d.namesDeletedExe(selectors, id, resolve)
}

// openrcSupervisor is OpenRC's supervise-daemon. The pidfile it writes names
// the supervisor, and the daemon is the service's command, which it runs as its
// own child: salt-minion's Python under it read as a helper beside it, so a
// replaced interpreter never restarted the service.
const openrcSupervisor = "supervise-daemon"

// daemonExecutables are the executables of the daemon a main pidfile names —
// the replaced path when the daemon itself is stale — and, when that is
// OpenRC's supervise-daemon, of the programs it runs directly; nil when no
// main pidfile names a live process whose executable is known. Only that
// evidence says which member of a backend-attributed unit is the daemon: an
// OpenRC cgroup labels every process main, launcher shells included.
func daemonExecutables(attributed []Process) []string {
	for _, p := range attributed {
		if !p.MainPidfile {
			continue
		}
		exe := knownExecutable(p)
		if exe == "" {
			return nil
		}
		daemons := []string{exe}
		if isOpenRCSupervisor(p) {
			for _, child := range attributed {
				if child.PPID == p.PID {
					if childExe := knownExecutable(child); childExe != "" {
						daemons = append(daemons, childExe)
					}
				}
			}
		}
		return daemons
	}
	return nil
}

func isOpenRCSupervisor(p Process) bool {
	return filepath.Base(knownExecutable(p)) == openrcSupervisor
}

// SupervisedDaemonPID is the process that stands for the daemon when principal
// is the service's verified principal. For OpenRC's supervise-daemon, whose
// pidfile names the supervisor, that is the one program it runs directly: the
// service's command, tied to the strictly identified supervisor by the
// kernel's parentage. It is principal itself for any other process, and when
// the supervisor runs no attributed child, or several.
func SupervisedDaemonPID(procs []Process, principal Process) int {
	if !isOpenRCSupervisor(principal) {
		return principal.PID
	}
	child := 0
	for _, p := range procs {
		if p.PPID != principal.PID || !p.ExeOK || p.Delegated || p.Stray || p.External {
			continue
		}
		if child != 0 {
			return principal.PID
		}
		child = p.PID
	}
	if child == 0 {
		return principal.PID
	}
	return child
}

// knownExecutable is a process's replaced path when it runs a deleted binary,
// its trusted executable otherwise, or "" when neither is known.
func knownExecutable(p Process) string {
	if p.ExePrev != "" {
		return p.ExePrev
	}
	if p.ExeOK {
		return p.Exe
	}
	return ""
}

func hasProcessAttribution(processes []Process) bool {
	for _, proc := range processes {
		if proc.Source == SourceBackend || proc.Source == SelectorPidfile {
			return true
		}
	}
	return false
}

// StaleBinaries discovers the service's processes and reports the stale ones.
// Callers that already discovered this cycle should use StaleBinariesIn.
func (d Discoverer) StaleBinaries(selectors []Selector) []StaleBinary {
	attributed, _ := d.Discover(selectors)
	return d.StaleBinariesIn(attributed, selectors)
}

// hasExeSelector reports whether any selector matches on exe, the only kind a
// replaced binary can silently break.
func hasExeSelector(selectors []Selector) bool {
	for i := range selectors {
		if selectors[i].Type == SelectorCommandMatch && selectors[i].Exe != "" {
			return true
		}
	}
	return false
}

// DiscoveryPIDs adapts a backend PID query that reports its error, such as
// servicemgr.BackendPIDsFuncWithRunner, to Discoverer.BackendPIDs.
func DiscoveryPIDs(query func() ([]int, error)) func() []int {
	if query == nil {
		return nil
	}
	return func() []int {
		pids, _ := query()
		return pids
	}
}

func backendPIDSeeds(fn func() []int) []int {
	if fn == nil {
		return nil
	}
	pids := fn()
	seen := make(map[int]bool, len(pids))
	seeds := make([]int, 0, len(pids))
	for _, pid := range pids {
		if pid <= 0 || seen[pid] {
			continue
		}
		seen[pid] = true
		seeds = append(seeds, pid)
	}
	return seeds
}

// Process states reported by ObserveAnyState.
const (
	StateRunning = "running"
	StateZombie  = "zombie"
	StateAbsent  = "absent"
	// StateUnknown is an observation that proves neither presence nor
	// absence: the process table could not be read completely or the user
	// selector did not resolve. It is not a selectable state; consumers treat
	// it as unavailable so a guard fails closed instead of reading "absent".
	StateUnknown = "unknown"
	// StateSummary is the user-facing list of process watch states.
	StateSummary = StateRunning + ", " + StateZombie + ", " + StateAbsent
)

// StateObservation is ObserveAnyState's reading. For a running state it also
// names the oldest live match, so a guard that blocks on the reading, or a
// check that reports it, can say which process it saw instead of only that one
// exists. The oldest stays the same while it runs, so a healthy reading does
// not change as workers come and go. Program is the name a cmd predicate
// matched (see MatchedName), or else the executable, one of the selector's own
// paths; never the command line, whose arguments may carry secrets into
// events and notifications.
type StateObservation struct {
	State   string
	PID     int
	PPID    int
	Program string
	// Replaced is the path a running match's executable occupied before it was
	// replaced on disk, set only when no live match runs an installed binary.
	// It is presence evidence and nothing more: matches() still refuses that
	// process, so it authorizes no signal.
	Replaced string
}

// ObserveAnyState reports the state of processes matching any exact resolved
// executable in exes, the real user and the optional cmd predicate (ANDed).
// With cmd and no exes it observes argv independently of executable identity:
//
//   - running: at least one live (non-zombie) process matches, including one
//     whose executable was replaced on disk (Replaced names it);
//   - zombie:  matches exist but all are defunct;
//   - absent:  no process matches in a complete process table;
//   - unknown: no live match, and the table was incomplete, the user
//     selector could not be resolved, or a live process of that user has an
//     executable that could not be read.
func (d Discoverer) ObserveAnyState(ctx context.Context, exes []string, user string, cmd *regexp.Regexp) StateObservation {
	reader := d.reader()
	resolve := d.resolveUser()
	selectors := make([]Selector, 0, len(exes))
	for _, exe := range exes {
		if exe == "" {
			continue
		}
		selectors = append(selectors, Selector{Type: SelectorCommandMatch, Exe: exe, exePath: canonicalizePath(exe)})
	}
	if len(selectors) == 0 && cmd == nil {
		return StateObservation{State: StateAbsent}
	}
	// An unresolvable user (NSS/LDAP outage) matches nothing, which would read
	// as "absent" and let a backup guard allow a restart mid-backup.
	var uid uint32
	if user != "" {
		var ok bool
		if uid, ok = resolve(user); !ok {
			return StateObservation{State: StateUnknown}
		}
	}

	snapshot, snapshotErr := SnapshotContext(ctx, reader)
	var oldest, oldestReplaced oldestMatch
	matched := false
	unknown := snapshotErr != nil
	for _, id := range snapshot {
		if ctx.Err() != nil {
			break
		}
		kind := d.anyStateExeMatch(selectors, id, resolve)
		if kind == exeMatchNone || user != "" && id.UID != uid {
			continue
		}
		matches, known := MatchCommand(cmd, id)
		unknown = unknown || !known
		if !matches {
			continue
		}
		switch {
		case kind == exeMatchUnreadable:
			unknown = true
		case id.State == ProcStateZombie:
			matched = true
		case kind == exeMatchReplaced:
			oldestReplaced.offer(id)
		default:
			oldest.offer(id)
		}
	}
	// A live match is positive evidence even in a partial table; a missing or
	// defunct-only match is not, because the unread PIDs may hold the process.
	if oldest.found {
		return StateObservation{State: StateRunning, PID: oldest.id.PID, PPID: oldest.id.PPID, Program: observedProgram(cmd, oldest.id)}
	}
	if oldestReplaced.found {
		id := oldestReplaced.id
		program := id.ExePrev
		if cmd != nil {
			program = MatchedName(cmd, id)
		}
		return StateObservation{State: StateRunning, PID: id.PID, PPID: id.PPID, Program: program, Replaced: id.ExePrev}
	}
	if unknown || ctx.Err() != nil {
		return StateObservation{State: StateUnknown}
	}
	if matched {
		return StateObservation{State: StateZombie}
	}
	return StateObservation{State: StateAbsent}
}

// exeMatch is how a process relates to ObserveAnyState's executables.
type exeMatch int

const (
	exeMatchNone exeMatch = iota
	exeMatchExact
	// exeMatchReplaced runs one of the executables after it was replaced on
	// disk (a package upgrade during a backup): the file changed, not whether
	// the process exists, and reading it as absent let a backup guard allow a
	// restart mid-dump.
	exeMatchReplaced
	// exeMatchUnreadable could run any of them, so it proves neither presence
	// nor absence. Kernel threads and zombies never resolve an exe, and an
	// exiting process never runs one again, so they are not candidates.
	exeMatchUnreadable
)

func (d Discoverer) anyStateExeMatch(selectors []Selector, id Identity, resolve UserResolver) exeMatch {
	switch {
	case len(selectors) == 0 || d.matchesAny(selectors, id, resolve):
		return exeMatchExact
	case id.ExePrev != "" && d.anyMatchesDeletedExe(selectors, id, resolve):
		return exeMatchReplaced
	case !id.ExeOK && id.ExePrev == "" && id.State != ProcStateZombie && !id.Exiting && !ProtectedIdentity(id):
		return exeMatchUnreadable
	}
	return exeMatchNone
}

// oldestMatch keeps the oldest live match. The snapshot is a map, so this names
// the same process on every cycle, and it is the one that started the rest (a
// glus run before the emerge it launched).
type oldestMatch struct {
	id    Identity
	found bool
}

func (m *oldestMatch) offer(id Identity) {
	if !m.found || startedBefore(id, m.id) {
		m.id, m.found = id, true
	}
}

// observedProgram names a matched process: the name cmd matched, or else the
// executable, which an exact-exe selector only matches once resolved.
func observedProgram(cmd *regexp.Regexp, id Identity) string {
	if cmd != nil {
		return MatchedName(cmd, id)
	}
	return id.Exe
}

// startedBefore orders processes by kernel start time, then PID. A process
// whose start time could not be read sorts after one whose start time is known.
func startedBefore(a, b Identity) bool {
	if a.StartTicksOK != b.StartTicksOK {
		return a.StartTicksOK
	}
	if a.StartTicksOK && a.StartTicks != b.StartTicks {
		return a.StartTicks < b.StartTicks
	}
	return a.PID < b.PID
}

// ReplacedAny names the executables in exes that a live process of user still
// runs after they were replaced on disk. ObserveAnyState reports one such
// process; this lists every replaced executable, for a process the service does
// not attribute (a Samba nmbd or NFS rpc.mountd a watch names without owning
// it), and authorizes nothing.
func (d Discoverer) ReplacedAny(exes []string, user string) []string {
	resolve := d.resolveUser()
	var replaced []string
	snapshot, _ := Snapshot(d.reader())
	for _, id := range snapshot {
		if id.State == ProcStateZombie {
			continue
		}
		for _, exe := range exes {
			selector := Selector{Type: SelectorCommandMatch, Exe: exe, User: user, exePath: canonicalizePath(exe)}
			if exe != "" && d.matchesDeletedExe(&selector, id, resolve) {
				replaced = append(replaced, exe)
			}
		}
	}
	return replaced
}

// CountMatching counts processes matching the given filter. Each non-empty
// field narrows the count (ANDed); an all-empty filter counts every process on
// the host. user is the real-UID owner, exe is the exact resolved
// /proc/<pid>/exe (including its previous path after replacement), and exeDir
// matches any process whose executable is under that directory. Reuses the
// Discoverer's process snapshot (shared cache in the daemon). known is false
// when the count proves nothing, because the process table is incomplete or the
// user did not resolve.
func (d Discoverer) CountMatching(user, exe, exeDir string) (int, bool) {
	f, ok := d.buildProcessFilter(user, exe, exeDir)
	if !ok {
		return 0, false
	}
	snapshot, err := Snapshot(d.reader())
	if err != nil {
		return 0, false
	}
	n := 0
	for _, id := range snapshot {
		if f.matchesIdentity(id) {
			n++
		}
	}
	return n, true
}

// CountInTree counts the service's OWN processes — its selector matches plus
// their descendants (the PID tree, parent and children) — that also pass the
// optional user/exe/exe_dir filter. An all-empty filter counts the whole tree.
// This scopes a process_count check to the service's PID set instead of the
// whole host, so it is safe against unrelated same-user/same-exe processes.
// known reads as in CountMatching.
func (d Discoverer) CountInTree(selectors []Selector, user, exe, exeDir string) (int, bool) {
	procs, _ := d.Discover(selectors)
	return d.CountIn(procs, user, exe, exeDir)
}

// CountIn counts a discovered process set using the same optional identity
// filters as CountInTree, without performing another discovery. known reads as
// in CountMatching.
func (d Discoverer) CountIn(procs []Process, user, exe, exeDir string) (int, bool) {
	f, ok := d.buildProcessFilter(user, exe, exeDir)
	if !ok {
		return 0, false
	}
	// Discover cannot report a partial table, and procs may come from a reader
	// that shares its walk, whose failure it retains.
	if _, err := Snapshot(d.reader()); err != nil {
		return 0, false
	}
	return f.count(procs), true
}

// processFilter is the resolved user/exe/exe_dir predicate shared by the
// host-wide CountMatching and the tree-scoped CountInTree.
type processFilter struct {
	uid     uint32
	haveUID bool
	exePath string
	dir     string
}

// buildProcessFilter resolves the filter fields once; ok is false when the user
// name is unknown (nothing can match).
func (d Discoverer) buildProcessFilter(user, exe, exeDir string) (processFilter, bool) {
	var f processFilter
	if user != "" {
		u, ok := d.resolveUser()(user)
		if !ok {
			return f, false
		}
		f.uid, f.haveUID = u, true
	}
	if exe != "" {
		f.exePath = canonicalizePath(exe)
	}
	if exeDir != "" {
		f.dir = canonicalizePath(exeDir)
	}
	return f, true
}

func (f processFilter) count(procs []Process) int {
	n := 0
	for i := range procs {
		if f.matchesProcess(&procs[i]) {
			n++
		}
	}
	return n
}

func (f processFilter) match(uid uint32, exeOK bool, exe string) bool {
	if f.haveUID && uid != f.uid {
		return false
	}
	if f.exePath != "" && (!exeOK || exe != f.exePath) {
		return false
	}
	if f.dir != "" && (!exeOK || !mounts.PathStrictlyUnder(exe, f.dir)) {
		return false
	}
	return true
}

func (f processFilter) matchesIdentity(id Identity) bool {
	// Replacement changes the file on disk, not whether the process exists.
	// This observation never participates in selector or signal authorization.
	if !id.ExeOK && id.ExePrev != "" {
		return f.match(id.UID, true, id.ExePrev)
	}
	return f.match(id.UID, id.ExeOK, id.Exe)
}

func (f processFilter) matchesProcess(p *Process) bool {
	if !p.ExeOK && p.ExePrev != "" {
		return f.match(p.UID, true, p.ExePrev)
	}
	return f.match(p.UID, p.ExeOK, p.Exe)
}

func (d Discoverer) matchesAny(selectors []Selector, id Identity, resolve UserResolver) bool {
	for i := range selectors {
		if d.matches(&selectors[i], id, resolve) {
			return true
		}
	}
	return false
}

func (d Discoverer) anyMatchesDeletedExe(selectors []Selector, id Identity, resolve UserResolver) bool {
	for i := range selectors {
		if d.matchesDeletedExe(&selectors[i], id, resolve) {
			return true
		}
	}
	return false
}

// claimedBy reports whether any selector in the set names id. Unlike matchesAny
// it also accepts a process whose binary was replaced on disk, matched through
// ExePrev. This diagnostic authorizes nothing by itself: matches() stays false,
// and cleanup requires separate executable-file and ownership verification.
//
// The two identity-resolved post-passes share this predicate so "a selector names
// this process" cannot come to mean two different things: markDelegated removes
// authority over what it claims, markStrays labels what it does not.
func (d Discoverer) claimedBy(selectors []Selector, id Identity, resolve UserResolver) bool {
	return d.matchesAny(selectors, id, resolve) || d.anyMatchesDeletedExe(selectors, id, resolve)
}

// StrictMatchPID reports whether pid currently matches a strict principal
// selector: not delegated, exact resolved exe and real user. Pidfile-only
// evidence is intentionally ignored: callers that are about to signal a process
// need the stronger identity check used by the signaling safety invariants, and
// a delegated selector never authorizes a signal.
func (d Discoverer) StrictMatchPID(pid int, selectors []Selector) (Process, bool) {
	if pid <= 0 {
		return Process{}, false
	}
	id, ok := d.reader().Identity(pid)
	if !ok {
		return Process{}, false
	}
	resolve := d.resolveUser()
	for i := range selectors {
		if !selectors[i].IsStrictPrincipal() {
			continue
		}
		if d.matches(&selectors[i], id, resolve) {
			return ToProcess(id, selectors[i].Name, SelectorCommandMatch), true
		}
	}
	return Process{}, false
}

// ClaimsPID reports whether pid is currently a process one of the command
// selectors names by exact executable, including one whose binary was replaced
// on disk. It serves observation-only identity checks (a pidfile check telling
// its daemon from a process that recycled the PID) and authorizes nothing.
// known is false when no selector declares an executable, so identity cannot
// be judged and the caller keeps its liveness-only answer.
func (d Discoverer) ClaimsPID(pid int, selectors []Selector) (claimed, known bool) {
	for i := range selectors {
		if selectors[i].Type == SelectorCommandMatch && selectors[i].Exe != "" {
			known = true
			break
		}
	}
	if !known || pid <= 0 {
		return false, known
	}
	reader := d.reader()
	// The pidfile was read live. Its PID may have appeared or been recycled
	// since the shared snapshot; read only that identity, without a host scan.
	if cached, ok := reader.(*CachingReader); ok {
		reader = cached.inner
	}
	id, ok := reader.Identity(pid)
	if !ok {
		return false, true
	}
	return d.claimedBy(selectors, id, d.resolveUser()), true
}

// matches reports whether a process satisfies a command selector. Every
// configured field is ANDed. Exe is matched by exact resolved /proc/<pid>/exe;
// cmd is an explicit regex over argv that narrows a shared binary down to one
// role. cmd never authorizes signaling on its own — a killable process must
// still match the exact resolved exe and the real UID — but it does narrow the
// identity derived by EnableAutomaticReaping, so a selector that distinguishes
// a daemon from its workload children keeps that distinction when signalling.
func (d Discoverer) matches(sel *Selector, id Identity, resolve UserResolver) bool {
	// At least one process-shape matcher is required; a selector is never user/group-only
	// (so a bare owner can never select unrelated processes).
	if sel.Exe == "" && sel.Cmd == "" {
		return false
	}
	if sel.Exe != "" {
		// Fail-safe exe match: exact resolved /proc/<pid>/exe, never cmdline.
		if !id.ExeOK || !selectorNamesExe(sel, id.Exe) {
			return false
		}
	}
	return d.matchesNonExe(sel, id, resolve)
}

// selectorExePath returns the selector's canonical exe path, canonicalizing
// lazily when ParseSelectors did not.
func selectorExePath(sel *Selector) string {
	if sel.exePath != "" {
		return sel.exePath
	}
	return canonicalizePath(sel.Exe)
}

// HasStrictIdentity reports whether a selector carries an identity strong enough to
// authorize signalling: a command selector with both an exact executable and a
// real user. Safety invariants 5 and 7 are stated in exactly those terms, so the
// derived kill authority, strict PID match, and restart identity guard share one
// definition of it rather than restating the predicate apart from each other.
func (s Selector) HasStrictIdentity() bool {
	return s.Type == SelectorCommandMatch && s.Exe != "" && s.User != ""
}

// IsStrictPrincipal reports a selector that names the service's own processes
// with a strict identity: not delegated, exact executable and real user. It is
// the identity a stop can rely on and the only one that derives kill authority.
func (s Selector) IsStrictPrincipal() bool {
	return !s.Delegated && s.HasStrictIdentity()
}

// HasStrictPrincipal reports whether any selector is a strict principal.
func HasStrictPrincipal(selectors []Selector) bool {
	return slices.ContainsFunc(selectors, Selector.IsStrictPrincipal)
}

// IsMainRole reports a role that names the service's main process: `main` or
// one of its `main-<variant>` identities.
func IsMainRole(role string) bool {
	return role == RoleMain || strings.HasPrefix(role, mainVariantPrefix)
}

// MainIdentities returns the strict principal selectors that name the main
// process. They are the evidence that tells the daemon from its workers, which
// often run the same executable; every site that asks "is this the daemon"
// reads them from here so a second declared identity counts at all of them.
func MainIdentities(selectors []Selector) []Selector {
	var main []Selector
	for _, sel := range selectors {
		if IsMainRole(sel.Name) && sel.IsStrictPrincipal() {
			main = append(main, sel)
		}
	}
	return main
}

// selectorCmdRegexp returns the selector's compiled cmd regex, compiling lazily
// when ParseSelectors did not and nil when the selector declares no cmd or the
// pattern does not compile. A nil result means "this selector adds no cmd
// constraint", so callers must treat it as no-match only where cmd was declared.
func selectorCmdRegexp(sel *Selector) *regexp.Regexp {
	if sel.Cmd == "" {
		return nil
	}
	if sel.cmdRe != nil {
		return sel.cmdRe
	}
	re, err := regexp.Compile(sel.Cmd)
	if err != nil {
		return nil
	}
	return re
}

// matchesDeletedExe reports whether sel would have matched id if id's binary had
// not been replaced on disk: the deleted path is the selector's exe, or the
// previous version of the versioned file its link points to, and every other
// field matches. It authorizes nothing — matches() still returns false for
// such a process. Cleanup needs additional kernel-file proof. This exists only
// so a package upgrade that silently breaks discovery can be reported, and its
// daemon stopped through the backend, instead of surfacing as an unexplained
// absence of processes.
func (d Discoverer) matchesDeletedExe(sel *Selector, id Identity, resolve UserResolver) bool {
	if sel.Exe == "" || id.ExePrev == "" {
		return false
	}
	if !selectorNamedReplacedExe(sel, id.ExePrev) {
		return false
	}
	return d.matchesNonExe(sel, id, resolve)
}

// matchesNonExe applies the cmd, user and group fields, which are shared by the
// live and deleted-exe matchers.
func (d Discoverer) matchesNonExe(sel *Selector, id Identity, resolve UserResolver) bool {
	if sel.Cmd != "" {
		re := selectorCmdRegexp(sel)
		matched, known := MatchCommand(re, id)
		if re == nil || !known || !matched {
			return false
		}
	}
	if sel.User != "" {
		uid, ok := resolve(sel.User)
		if !ok || uid != id.UID {
			return false
		}
	}
	if sel.Group != "" {
		groupResolve := d.resolveGroup()
		gid, ok := groupResolve(sel.Group)
		if !ok || gid != id.GID {
			return false
		}
	}
	return true
}

// ToProcess carries over all the evidence signal delivery verifies, the
// kernel-held file of a replaced executable included. role and source say how
// discovery attributed the process; both are empty when nothing did.
func ToProcess(id Identity, role, source string) Process {
	return Process{
		PID:        id.PID,
		StartTicks: id.StartTicks,
		PPID:       id.PPID,
		User:       id.User,
		UID:        id.UID,
		Group:      id.Group,
		GID:        id.GID,
		Exe:        id.Exe,
		ExeOK:      id.ExeOK,
		ExeFile:    id.ExeFile,
		Cgroup:     id.Cgroup,
		Cmdline:    id.Cmdline,
		Role:       role,
		Source:     source,

		ExePrev:     id.ExePrev,
		ExeReplaced: id.ExeReplaced,
	}
}

// snapshotIndex pairs an identity snapshot with the derived structures every
// Discover call walks: the sorted PID order (deterministic command_match scan)
// and the parent-to-children map (tree expansion). Building it once per /proc
// walk — instead of once per service discovery — keeps the per-cycle cost flat
// as services multiply.
type snapshotIndex struct {
	byPID    map[int]Identity
	sorted   []int
	children map[int][]int
	// deleted lists the PIDs whose binary was replaced on disk, collected in
	// the pass that builds children. Doing it here means every service shares
	// one scan per snapshot refresh instead of each sweeping all PIDs to find
	// a set that is normally empty.
	deleted []int
}

func buildSnapshotIndex(snapshot map[int]Identity) *snapshotIndex {
	idx := &snapshotIndex{
		byPID:    snapshot,
		sorted:   slices.Sorted(maps.Keys(snapshot)),
		children: map[int][]int{},
	}
	for _, pid := range idx.sorted {
		id := snapshot[pid]
		idx.children[id.PPID] = append(idx.children[id.PPID], pid)
		if id.ExePrev != "" {
			idx.deleted = append(idx.deleted, pid)
		}
	}
	return idx
}

// indexedSnapshotReader is the optional capability the shared CachingReader
// implements: serve the index built once per snapshot refresh.
type indexedSnapshotReader interface {
	snapshotIndex() *snapshotIndex
}

func snapshotIndexFor(reader Reader) *snapshotIndex {
	if ir, ok := reader.(indexedSnapshotReader); ok {
		return ir.snapshotIndex()
	}
	return buildSnapshotIndex(snapshotIdentities(reader))
}

// descendants returns every PID reachable as a child of the seed PIDs, excluding
// the seeds themselves, in a stable order. children is the prebuilt
// parent-to-children map of the snapshot being walked.
func descendants(children map[int][]int, seeds []int) []int {
	seen := make(map[int]bool, len(seeds))
	for _, pid := range seeds {
		seen[pid] = true
	}
	// The breadth-first queue already holds the result in discovery order.
	queue := slices.Clone(seeds)
	for i := 0; i < len(queue); i++ {
		pid := queue[i]
		for _, child := range children[pid] {
			if seen[child] {
				continue
			}
			seen[child] = true
			queue = append(queue, child)
		}
	}
	return queue[len(seeds):]
}

// snapshotIdentities reads every visible process identity for ordinary process
// discovery. Discovery remains best-effort, so it retains the partial snapshot
// when /proc cannot be listed; safety-sensitive callers use Snapshot directly
// and handle its error.
func snapshotIdentities(reader Reader) map[int]Identity {
	snapshot, _ := Snapshot(reader)
	return snapshot
}

// readSnapshot walks /proc once via the reader, reading each PID's identity.
// Identities that vanish during the walk are omitted; an unreadable PID list is
// returned to callers that must fail closed instead of accepting an empty view.
func readSnapshot(reader Reader) (map[int]Identity, error) {
	pids, err := reader.PIDs()
	if err != nil {
		return map[int]Identity{}, fmt.Errorf("list process IDs: %w", err)
	}
	snapshot := make(map[int]Identity, len(pids))
	var failures []error
	for _, pid := range pids {
		id, present, err := readIdentity(reader, pid)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if present {
			snapshot[pid] = id
		}
	}
	return snapshot, errors.Join(failures...)
}

// Discovery warning fragments shared by the producers above and the
// UncertainWarnings classifier, so the two can never drift apart.
const (
	pidfileAbsentSuffix     = " is absent"
	pidfileEmptySuffix      = " is empty"
	pidfileNotRunningSuffix = " which is not running"
)

// UncertainWarnings filters discovery warnings down to the ones that state an
// uncertainty — an unreadable pidfile, an unresolvable user — and drops the
// proven absences (a pidfile that does not exist, is empty, or names a PID that
// is not running). An operation may safely proceed on a proven absence: after a
// stop it is the expected state, and aborting a restart on it left the very
// service the operator asked to repair stopped. Anything uncertain still
// blocks, because signalling on top of it could target the wrong processes.
func UncertainWarnings(warnings []string) []string {
	var out []string
	for _, w := range warnings {
		if strings.HasSuffix(w, pidfileAbsentSuffix) || strings.HasSuffix(w, pidfileEmptySuffix) || strings.HasSuffix(w, pidfileNotRunningSuffix) {
			continue
		}
		out = append(out, w)
	}
	return out
}

// ParseSelectors extracts typed process selectors from a resolved service tree.
// Top-level `pidfile:` becomes one internal pidfile selector. `pidfiles:`
// becomes one pidfile selector per process role. Public `processes:` entries
// are command-match selectors and use exe/cmd directly.
func ParseSelectors(tree map[string]any) ([]Selector, []string) {
	var selectors []Selector
	if paths := cfgval.StringList(tree[ServiceKeyPidfile]); len(paths) > 0 {
		selectors = append(selectors, Selector{
			Name:  string(SelectorPidfile),
			Type:  SelectorPidfile,
			Paths: paths,
		})
	}
	if pidfiles, ok := tree[ServiceKeyPidfiles].(map[string]any); ok {
		for _, role := range slices.Sorted(maps.Keys(pidfiles)) {
			paths := cfgval.StringList(pidfiles[role])
			if len(paths) == 0 {
				continue
			}
			selectors = append(selectors, Selector{
				Name:  role,
				Type:  SelectorPidfile,
				Paths: paths,
			})
		}
	}

	commandSelectors, diagnostics := parseCommandSelectors(tree, true)
	selectors = append(selectors, commandSelectors...)
	warnings := make([]string, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		warnings = append(warnings, diagnostic.String())
	}
	return selectors, warnings
}

// ValidateSelectors returns the same selector diagnostics ParseSelectors emits
// without resolving executable symlinks or constructing runtime selectors.
func ValidateSelectors(tree map[string]any) []SelectorDiagnostic {
	_, diagnostics := parseCommandSelectors(tree, false)
	return diagnostics
}

// nonScalarSelectorKey names the first predicate of a processes entry that holds
// a list or a mapping. A number is a scalar: YAML reads an unquoted UID, GID or
// port in a command line as one.
func nonScalarSelectorKey(entry map[string]any) (string, bool) {
	for _, key := range []string{SelectorKeyExe, SelectorKeyCmd, SelectorKeyUser, SelectorKeyGroup} {
		switch entry[key].(type) {
		case []any, map[string]any:
			return key, true
		}
	}
	return "", false
}

func parseCommandSelectors(tree map[string]any, build bool) ([]Selector, []SelectorDiagnostic) {
	raw, ok := tree[SectionProcesses].(map[string]any)
	if !ok {
		return nil, nil
	}
	var selectors []Selector
	var diagnostics []SelectorDiagnostic
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		path := SectionProcesses + "." + name
		entry, ok := raw[name].(map[string]any)
		if !ok {
			diagnostics = append(diagnostics, SelectorDiagnostic{Path: path, Problem: "must be a mapping"})
			continue
		}
		delegated := false
		// A malformed delegated flag must drop the selector. Reading it as false
		// would silently re-authorize a workload the operator meant to protect.
		if value, present := entry[SelectorKeyDelegated]; present {
			var valid bool
			delegated, valid = value.(bool)
			if !valid {
				diagnostics = append(diagnostics, SelectorDiagnostic{Path: path + "." + SelectorKeyDelegated, Problem: "must be a boolean"})
				continue
			}
		}
		// Dropping one predicate would leave a selector that matches more processes
		// than the one written.
		if key, ok := nonScalarSelectorKey(entry); ok {
			diagnostics = append(diagnostics, SelectorDiagnostic{Path: path + "." + key, Problem: "must be a string"})
			continue
		}
		sel := Selector{
			Name:      name,
			Type:      SelectorCommandMatch,
			Exe:       cfgval.String(entry[SelectorKeyExe]),
			Cmd:       cfgval.String(entry[SelectorKeyCmd]),
			User:      cfgval.String(entry[SelectorKeyUser]),
			Group:     cfgval.String(entry[SelectorKeyGroup]),
			Delegated: delegated,
		}
		if sel.Exe != "" {
			if build {
				sel.exePath = canonicalizePath(sel.Exe)
			}
		}
		if sel.Exe == "" && sel.Cmd == "" {
			diagnostics = append(diagnostics, SelectorDiagnostic{Path: path, Problem: "requires exe or cmd"})
			continue
		}
		if sel.Cmd != "" {
			re, err := regexp.Compile(sel.Cmd)
			if err != nil {
				diagnostics = append(diagnostics, SelectorDiagnostic{Path: path + "." + SelectorKeyCmd, Problem: "is not a valid regex: " + err.Error()})
				continue
			}
			if build {
				sel.cmdRe = re
			}
		}
		if build {
			selectors = append(selectors, sel)
		}
	}
	return selectors, diagnostics
}
