// Package process discovers the processes that belong to a service.
//
// Identity is security-critical because kill decisions depend on it: Exe is the
// resolved target of /proc/<pid>/exe, and the user match is on the real UID.
// Cmdline may be used only by an explicit process cmd selector to narrow
// discovery for shared binaries; it never authorizes signaling. An unresolvable
// exe never matches an exe selector. Deleted-executable cleanup additionally
// requires a verified kernel-held file and service ownership.
//
// Reads /proc directly through the Reader interface (hermetic in tests)
// rather than pulling a procfs dependency, matching how internal/locks reads
// /proc and keeping precise control over the fail-safe exe semantics.
package process

import (
	"regexp"
	"slices"
)

// Process is a discovered process belonging to a service.
type Process struct {
	// StartTicks binds signal authorization to the discovered process generation.
	StartTicks uint64   `json:"start_ticks,omitempty"`
	PID        int      `json:"pid"`
	PPID       int      `json:"ppid"`
	User       string   `json:"user,omitempty"`
	UID        uint32   `json:"uid"`
	Group      string   `json:"group,omitempty"`
	GID        uint32   `json:"gid"`
	Exe        string   `json:"exe,omitempty"`     // resolved /proc/<pid>/exe; empty if unresolvable
	ExeOK      bool     `json:"exe_resolved"`      // false when exe could not be trusted
	Cmdline    []string `json:"cmdline,omitempty"` // display data; an explicit process cmd may filter on it
	Role       string   `json:"role,omitempty"`    // selector name, "main" for backend seeds, or "child" for tree members
	Source     string   `json:"source"`            // backend | pidfile | command_match | child

	// MainPidfile marks the process a top-level pidfile or pidfiles.main names.
	// Source cannot carry it: a backend seed wins that label, so under a control
	// group the daemon reads "backend" like every other process of its unit.
	MainPidfile bool `json:"-"`

	// Delegated marks a process the service owns for observability but that
	// Sermo must never signal: a workload descendant the init unit deliberately
	// keeps alive across a daemon restart (GlusterFS bricks, container shims).
	// It is resolved by identity rather than by role because a backend seed
	// claims Role "main" for every PID in the unit's cgroup, before a command
	// selector gets the chance to name one of them.
	Delegated bool `json:"delegated,omitempty"`

	// Kept marks a Delegated process that only stop_policy.keep_children
	// delegated: the daemon's workload rather than the daemon. Service metrics
	// leave it out, so a busy container never reads as a busy containerd. A
	// selector's delegated process stays measured: observing it is the point of
	// the service that names it.
	Kept bool `json:"kept,omitempty"`

	// Stray marks a process the init backend attributes to the unit's control
	// group that no configured selector claims and that no longer hangs off the
	// unit's principal process — the signature of a leftover reparented to PID 1
	// while still counted against the unit (a probe that daemonized, a child the
	// daemon never reaped, a survivor of an earlier incarnation).
	//
	// It is resolved by identity for the same reason Delegated is: a backend seed
	// labels every cgroup PID Role "main" before a command selector can name one.
	// The label authorizes nothing on its own: a stray is signalled only as a
	// residual of a stop, through the same gates as every other residual.
	Stray bool `json:"stray,omitempty"`

	// ExePrev is the path of a binary replaced or removed on disk while this
	// process kept running — typically a package upgrade without a restart.
	// ExeOK stays false: this cannot prove a healthy new start. Cleanup may
	// authorize it only with ExeFile and a matching exact path/real UID.
	ExePrev string `json:"exe_previous,omitempty"`
	// ExeFile identifies the still-open unlinked executable, not its replacement
	// at ExePrev. It is collected only for deleted executables.
	ExeFile ExecutableFile `json:"exe_file,omitzero"`
	// ExeReplaced is when the binary at ExePrev was replaced (Unix nanoseconds);
	// zero when unknown.
	ExeReplaced int64 `json:"-"`
	// External marks a deleted-executable candidate outside the attributed tree.
	External bool `json:"external,omitempty"`
	// SignalBlockReason retains an ownership refusal from fresh observation.
	SignalBlockReason string `json:"signal_block_reason,omitempty"`
	// Cgroup retains kernel ownership evidence for revalidation before a signal.
	Cgroup string `json:"cgroup,omitempty"`
}

// ExecutableFile binds a deleted executable to the kernel's file object. The
// path and real UID still authorize it; these numbers only bind revalidation.
type ExecutableFile struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

func (p Process) signalExecutable() string {
	if p.ExeOK && p.Exe != "" {
		return p.Exe
	}
	if p.ExePrev != "" && p.ExeFile.Inode != 0 {
		return p.ExePrev
	}
	return ""
}

// SameGeneration reports whether p and o are one process generation: the same
// PID started at the same kernel tick. A recycled PID is a different process,
// and an unknown start tick (0) proves no generation, so it never matches.
func (p Process) SameGeneration(o Process) bool {
	return p.PID == o.PID && p.StartTicks != 0 && p.StartTicks == o.StartTicks
}

// ContainsGeneration reports whether procs holds p's generation; a process with
// an unknown start tick is never held.
func ContainsGeneration(procs []Process, p Process) bool {
	return slices.ContainsFunc(procs, p.SameGeneration)
}

// Strays keeps the processes the unit's control group attributes to the service
// that no selector claims. It is the single definition of "which of these
// processes are strays", shared by the `strays` check and every report that
// names them.
//
// Delegated is re-checked here even though classification already excludes it: a
// delegated or kept process must never be reported as a stray through a future
// change to either side.
func Strays(procs []Process) []Process {
	var out []Process
	for _, proc := range procs {
		if proc.Stray && !proc.Delegated {
			out = append(out, proc)
		}
	}
	return out
}

// Selector kinds.
const (
	SelectorPidfile      = "pidfile"
	SelectorCommandMatch = "command_match"
)

// SelectorDiagnostic describes one invalid process selector field. Path uses
// the public processes.<name>[.<field>] vocabulary shared by config and runtime
// diagnostics.
type SelectorDiagnostic struct {
	Path    string
	Problem string
}

// String renders the complete selector diagnostic.
func (d SelectorDiagnostic) String() string { return d.Path + " " + d.Problem }

// Resolved service-tree process discovery keys.
const (
	// ServiceKeyPidfile is the top-level pidfile field parsed into a pidfile selector.
	ServiceKeyPidfile = "pidfile"
	// ServiceKeyPidfiles is the named pidfile roles field parsed into pidfile selectors.
	ServiceKeyPidfiles = "pidfiles"
	// SectionProcesses is the public block of named command-match selectors.
	SectionProcesses = "processes"
)

// Selector field keys.
const (
	// SelectorKeyExe is a process selector's exact executable path field.
	SelectorKeyExe = "exe"
	// SelectorKeyCmd is a process selector's command-line regex field.
	SelectorKeyCmd = "cmd"
	// SelectorKeyUser is a process selector's real-user field.
	SelectorKeyUser = "user"
	// SelectorKeyGroup is a process selector's real-group field.
	SelectorKeyGroup = "group"
	// SelectorKeyDelegated marks a selector's processes as owned by the service
	// but never signallable: they are discovered and monitored, yet excluded from
	// residual reporting and from every kill decision.
	SelectorKeyDelegated = "delegated"
)

// Stop policy field keys parsed by process kill policy.
const (
	// SectionStopPolicy is the block governing stop-time cleanup and signal escalation.
	SectionStopPolicy = "stop_policy"
	// StopPolicyKeyGracefulTimeout is stop_policy.graceful_timeout.
	StopPolicyKeyGracefulTimeout = "graceful_timeout"
	// StopPolicyKeyTermTimeout is stop_policy.term_timeout.
	StopPolicyKeyTermTimeout = "term_timeout"
	// StopPolicyKeyKillTimeout is stop_policy.kill_timeout.
	StopPolicyKeyKillTimeout = "kill_timeout"
	// StopPolicyKeyForceKill is stop_policy.force_kill.
	StopPolicyKeyForceKill = "force_kill"
	// StopPolicyForceKillAuto enables residual reaping from strict named process
	// selectors when no explicit kill_only_if selector is configured.
	StopPolicyForceKillAuto = "auto"
	// StopPolicyKeyKillOnlyIf is stop_policy.kill_only_if.
	StopPolicyKeyKillOnlyIf = "kill_only_if"
	// StopPolicyKeyKeepChildren is stop_policy.keep_children: only the principal
	// processes must exit on stop; every other process is kept alive.
	StopPolicyKeyKeepChildren = "keep_children"
	// StopPolicyKeyUsers is stop_policy.kill_only_if.users.
	StopPolicyKeyUsers = "users"
	// StopPolicyKeyExeAny is stop_policy.kill_only_if.exe_any.
	StopPolicyKeyExeAny = "exe_any"
)

// Discovery source labels.
const (
	// SourceBackend identifies a process reported by the service backend (for
	// example systemd's control group or a container's init PID set).
	SourceBackend = "backend"
	// SourceChild identifies a descendant added while expanding a discovered
	// service process tree.
	SourceChild = RoleChild
)

// Process Role labels for non-selector members: backend seeds are the service's
// main process, and tree members discovered via PPID are children.
const (
	// RoleMain is the canonical role for the primary service process selector.
	RoleMain = "main"
	// mainVariantPrefix opens the name of a selector that declares another
	// identity of the main process (`main-root`, `main-openrc`). A selector holds
	// one user, and a daemon that drops privileges only when its init options
	// ask for it runs as one of two.
	mainVariantPrefix = RoleMain + "-"
	// RoleChild marks descendant processes discovered from a primary process.
	RoleChild = "child"
)

// Selector is one internal process discovery source. Public `processes` entries
// are command-match selectors; pidfile selectors are derived from top-level
// service `pidfile:` or per-role `pidfiles:`.
type Selector struct {
	Name  string   // selector key used as Role when matched; backend seeds use Role "main"
	Type  string   // pidfile | command_match
	Paths []string // pidfile: candidate paths, tried in order (first running pid wins)
	Exe   string   // exact /proc/<pid>/exe
	Cmd   string   // RE2 regex matched against the joined cmdline (argv)
	User  string   // real UID owner
	Group string   // real GID owner
	// Delegated marks the matched processes as observability-only: never a
	// residual, never signalled. See Process.Delegated.
	Delegated bool

	cmdRe   *regexp.Regexp // compiled Cmd, set by ParseSelectors; matches compiles lazily if empty
	exePath string         // canonicalized Exe, set by ParseSelectors; matches canonicalizes lazily if empty
}

// Identity is the raw per-process data read from /proc. ExeOK is false when the
// exe symlink could not be read or resolved to a real path (e.g. "(deleted)").
//
// ExePrev discriminates the "(deleted)" case from an unreadable link, which
// ExeOK alone cannot: it is set only when the binary was replaced, and holds
// the path it occupied. ExeOK stays false: a replaced binary cannot prove a
// healthy new start. ExeFile permits separately authorized residual cleanup
// (see docs/safety.md).
type Identity struct {
	PID  int
	PPID int
	// TTY is the Linux device number of the controlling terminal. TTYOK is
	// false when the reader was not asked to collect terminal identity or the
	// kernel stat record could not be read.
	TTY   uint64
	TTYOK bool
	// StartTicks is the kernel start time (clock ticks since boot) read with
	// process identity. It lets signal delivery reject a recycled PID.
	StartTicks   uint64
	StartTicksOK bool
	UID          uint32
	GID          uint32
	User         string
	Group        string
	Exe          string
	ExeOK        bool
	ExePrev      string // path of the replaced binary; empty unless it was deleted
	ExeFile      ExecutableFile
	// ExeReplaced is when the binary at ExePrev was unlinked (Unix nanoseconds):
	// the change time of the inode the process still holds open. Zero when
	// unknown. It dates the replacement and proves nothing about the file.
	ExeReplaced int64
	Cgroup      string
	State       string // /proc/<pid>/stat run state: R, S, D, Z (zombie), ...
	Cmdline     []string
	// CmdlineUnreadable distinguishes an unreadable argv from a successfully
	// read empty one (kernel threads and zombies). Only cmd predicates need it.
	CmdlineUnreadable bool
	// Exiting reports the kernel's PF_EXITING flag. Such a process has already
	// released its memory map, so its exe link is unreadable, yet it can take
	// seconds to become a zombie while a large address space is freed.
	Exiting bool
}

func (id Identity) exited() bool { return id.State == ProcStateZombie }

// Ending reports a process that runs no code any more: a zombie, or one the
// kernel is tearing down.
func (id Identity) Ending() bool { return id.exited() || id.Exiting }

// Raw process states read from /proc status/stat files.
const (
	ProcStateZombie = "Z"
)
