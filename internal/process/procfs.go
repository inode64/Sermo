package process

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sermo/internal/hostfs"
	"strconv"
	"strings"
	"syscall"
)

const (
	procRoot        = "/proc"
	procSelf        = "self"
	procFileCmdline = "cmdline"
	procFileComm    = "comm"
	procFileExe     = "exe"
	procFileCgroup  = "cgroup"
	// ProcFileFD is the /proc/<pid>/fd directory name.
	ProcFileFD = "fd"
	// ProcFileCWD is the /proc/<pid>/cwd symlink name.
	ProcFileCWD = "cwd"
	// ProcFileRoot is the /proc/<pid>/root symlink name.
	ProcFileRoot = "root"
	// ProcFileIO is the /proc/<pid>/io file name.
	ProcFileIO = "io"
	// ProcFileLimits is the /proc/<pid>/limits file name.
	ProcFileLimits = "limits"
	// ProcFileStat is the /proc/<pid>/stat file name.
	ProcFileStat = "stat"
	// ProcFileStatm is the /proc/<pid>/statm file name.
	ProcFileStatm = "statm"
	// ProcFileStatus is the /proc/<pid>/status file name.
	ProcFileStatus = "status"
	// ProcFileTask is the /proc/<pid>/task directory name.
	ProcFileTask = "task"
	// ProcFileMountNamespace is the /proc/<pid>/ns/mnt namespace link name.
	ProcFileMountNamespace = "ns/mnt"
	// ProcFileMountInfo is the /proc/<pid>/mountinfo file name: the mount
	// table as that process's mount namespace sees it.
	ProcFileMountInfo = "mountinfo"

	procStatusState    = "State"
	procStatusPPID     = "PPid"
	procStatusUID      = "Uid"
	procStatusGID      = "Gid"
	procLineSeparator  = "\n"
	procStatTTYIndex   = 4 // tty_nr is stat field 7; post-comm fields start at field 3.
	procStatFlagsIndex = 6 // flags is stat field 9.
	numericIDBase      = 10
	numericIDBits      = 32

	procCmdlineSeparator = "\x00"
	procDeletedSuffix    = " (deleted)"
)

// StatFields reads /proc/<pid>/stat and returns the fields after the ')' that
// closes the comm field (so a comm containing spaces or parentheses cannot
// shift them): index 0 is field 3 (state), utime is index 11, stime index 12,
// starttime index 19. Shared by every /proc stat consumer so the comm-splitting
// subtlety lives in one place.
func StatFields(pid int) ([]string, bool) {
	return statFieldsAt(PIDPath(pid, ProcFileStat))
}

// ThreadStatFields is StatFields for one thread: /proc/<pid>/task/<tid>/stat,
// which carries the same field layout as the process file, so the same indices
// apply. A thread that exits between listing the task directory and this read
// simply reports not-ok, the same as a vanished process.
func ThreadStatFields(pid, tid int) ([]string, bool) {
	return statFieldsAt(ThreadPath(pid, tid, ProcFileStat))
}

// ThreadPath is one thread's procfs file: /proc/<pid>/task/<tid>/<name>.
func ThreadPath(pid, tid int, name string) string {
	return filepath.Join(PIDPath(pid, ProcFileTask), strconv.Itoa(tid), name)
}

// statFieldsAt is the shared decoder behind StatFields and ThreadStatFields: the
// comm-splitting subtlety must not be reimplemented per caller.
func statFieldsAt(path string) ([]string, bool) {
	data, err := hostfs.ReadFile(path)
	if err != nil {
		return nil, false
	}
	tail := statTail(data)
	if len(tail) == 0 {
		return nil, false
	}
	return strings.Fields(string(tail)), true
}

// A comm may contain spaces and closing parentheses. Only the last ')' ends it.
func statTail(data []byte) []byte {
	_, tail, _ := bytes.CutLast(data, []byte(")"))
	return tail
}

// procStatStartTimeIndex is starttime (stat field 22) in the post-comm fields.
const procStatStartTimeIndex = 19

// procFlagExiting is the kernel's PF_EXITING task flag (include/linux/sched.h).
const procFlagExiting = 0x4

// StartTicks reads a process's starttime (clock ticks since boot, stat field
// 22); the single decoder shared by the lock prober and the metrics reader.
func StartTicks(pid int) (uint64, bool) {
	data, err := hostfs.ReadFile(PIDPath(pid, ProcFileStat))
	if err != nil {
		return 0, false
	}
	stat, ok := statIdentity(data)
	return stat.ticks, ok
}

// procStat is what a process identity needs from one stat record.
type procStat struct {
	tty   []byte
	ticks uint64
	// exiting is PF_EXITING: the kernel is tearing the process down and it
	// never runs user code again.
	exiting bool
}

// Only the identity fields are needed for every PID in a snapshot. Stop at
// starttime without materializing the rest of the stat record.
func statIdentity(data []byte) (procStat, bool) {
	var stat procStat
	index := 0
	for field := range bytes.FieldsSeq(statTail(data)) {
		switch index {
		case procStatTTYIndex:
			stat.tty = field
		case procStatFlagsIndex:
			flags, err := strconv.ParseUint(string(field), numericIDBase, 64)
			if err != nil {
				return procStat{}, false
			}
			stat.exiting = flags&procFlagExiting != 0
		case procStatStartTimeIndex:
			ticks, err := strconv.ParseUint(string(field), numericIDBase, 64)
			if err != nil {
				return procStat{}, false
			}
			stat.ticks = ticks
			return stat, true
		}
		index++
	}
	return procStat{}, false
}

// PIDPath returns a path under /proc/<pid>.
func PIDPath(pid int, name string) string {
	return filepath.Join(procRoot, strconv.Itoa(pid), name)
}

// SelfPath returns a path under /proc/self.
func SelfPath(name string) string {
	return filepath.Join(procRoot, procSelf, name)
}

// TrimDeletedSuffix removes the kernel suffix appended to deleted file links.
func TrimDeletedSuffix(path string) string {
	return strings.TrimSuffix(path, procDeletedSuffix)
}

// Reader reads process identities from a /proc-like source. It is an interface
// so discovery can be tested without real processes.
type Reader interface {
	// PIDs lists the currently visible process IDs.
	PIDs() ([]int, error)
	// Identity reads one process. ok is false if the process has vanished.
	Identity(pid int) (Identity, bool)
}

// IdentityErrorReader distinguishes vanished identities from incomplete reads.
type IdentityErrorReader interface {
	IdentityWithError(pid int) (Identity, bool, error)
}

// Prefer error-aware readers so incomplete observations never become absences.
func readIdentity(reader Reader, pid int) (Identity, bool, error) {
	if checked, ok := reader.(IdentityErrorReader); ok {
		id, present, err := checked.IdentityWithError(pid)
		if err != nil {
			return Identity{}, false, fmt.Errorf("read process identity: %w", err)
		}
		return id, present, nil
	}
	id, present := reader.Identity(pid)
	return id, present, nil
}

// OSReader reads the host /proc filesystem.
type OSReader struct {
	// LookupUserName maps a UID to a display name. Optional: nil uses native
	// os/user lookups.
	LookupUserName func(uint32) string
	// LookupGroupName maps a GID to a display name. Optional: nil uses native
	// os/user lookups.
	LookupGroupName func(uint32) string
	// ReadTTY adds the controlling-terminal device number from /proc/<pid>/stat
	// to Identity. StartTicks is always collected for signal authorization;
	// terminal-aware checks additionally require and expose the terminal device.
	ReadTTY bool
}

// IdentityWithError retains failures on live processes for operation snapshots.
func (r OSReader) IdentityWithError(pid int) (Identity, bool, error) {
	id, ok := r.Identity(pid)
	if ok && id.StartTicksOK && !id.CmdlineUnreadable {
		return id, true, nil
	}
	if _, err := hostfs.ReadFile(PIDPath(pid, ProcFileStat)); processGone(err) {
		return Identity{}, false, nil
	}
	if ok && id.StartTicksOK {
		return id, true, nil
	}
	return id, ok, fmt.Errorf("cannot read identity of live pid %d", pid)
}

// processGone reports a failed /proc read that proves the process exited: its
// entry was already missing, or the process was reaped between open and read,
// which the kernel answers with ESRCH.
func processGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// UserResolver maps a selector's user name (or numeric id) to a real UID.
type UserResolver func(name string) (uint32, bool)

// PIDs lists numeric entries under /proc.
func (OSReader) PIDs() ([]int, error) {
	entries, err := hostfs.ReadDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", procRoot, err)
	}
	pids := make([]int, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// Identity reads PPID, real UID, resolved exe and cmdline for a process.
func (r OSReader) Identity(pid int) (Identity, bool) {
	device, stat, statOK := terminalIdentity(pid)
	ppid, uid, gid, state, ok := readStatus(pid)
	if !ok {
		return Identity{}, false
	}
	id := Identity{
		PID:          pid,
		StartTicks:   stat.ticks,
		StartTicksOK: statOK,
		Exiting:      stat.exiting,
		PPID:         ppid,
		UID:          uid,
		GID:          gid,
		User:         r.userName(uid),
		Group:        r.groupName(gid),
		State:        state,
	}
	id.Cmdline, id.CmdlineUnreadable = readCmdlineAt(PIDPath(pid, procFileCmdline))
	if r.ReadTTY {
		id.TTY, id.TTYOK = device, statOK
		if !id.TTYOK {
			return Identity{}, false
		}
	}
	id.Exe, id.ExeOK, id.ExePrev = readExe(pid)
	if cgroup, err := hostfs.ReadFile(PIDPath(pid, procFileCgroup)); err == nil {
		id.Cgroup = strings.TrimSpace(string(cgroup))
	}
	if id.ExePrev != "" {
		id.ExeFile = deletedExecutableIdentity(pid, id.ExePrev)
		id.ExeReplaced = executableReplaced(PIDPath(pid, procFileExe))
	}
	return id, true
}

// terminalIdentity reads the controlling terminal device number and process
// start time from one stat record. Terminal-aware readers need both values, so
// keeping the parse together avoids a second procfs read per process.
func terminalIdentity(pid int) (device uint64, stat procStat, ok bool) {
	data, err := hostfs.ReadFile(PIDPath(pid, ProcFileStat))
	if err != nil {
		return 0, procStat{}, false
	}
	return parseTerminalIdentity(data)
}

func parseTerminalIdentity(data []byte) (device uint64, stat procStat, ok bool) {
	stat, ok = statIdentity(data)
	if !ok {
		return 0, procStat{}, false
	}
	value, err := strconv.ParseInt(string(stat.tty), numericIDBase, 64)
	if err != nil || value < 0 {
		return 0, procStat{}, false
	}
	return uint64(value), stat, true
}

func (r OSReader) userName(uid uint32) string {
	if r.LookupUserName != nil {
		return r.LookupUserName(uid)
	}
	if name, ok := nativeUserName(uid); ok {
		return name
	}
	return ""
}

func (r OSReader) groupName(gid uint32) string {
	if r.LookupGroupName != nil {
		return r.LookupGroupName(gid)
	}
	if name, ok := nativeGroupName(gid); ok {
		return name
	}
	return ""
}

func readStatus(pid int) (ppid int, uid, gid uint32, state string, ok bool) {
	data, err := hostfs.ReadFile(PIDPath(pid, ProcFileStatus))
	if err != nil {
		return 0, 0, 0, "", false
	}
	return parseStatus(data)
}

func parseStatus(data []byte) (ppid int, uid, gid uint32, state string, ok bool) {
	// The four lines come early in the file; stop once all are read.
	var gotPPID, gotUID, seenState, seenGID bool
	for line := range bytes.SplitSeq(data, []byte(procLineSeparator)) {
		key, value, found := bytes.Cut(line, []byte(":"))
		if !found {
			continue
		}
		switch string(key) {
		case procStatusState:
			seenState = true
			// Retain only the state token for the lifetime of the snapshot.
			if field := firstStatusField(value); field != nil {
				state = string(field)
			}
		case procStatusPPID:
			if v, err := strconv.Atoi(string(bytes.TrimSpace(value))); err == nil {
				ppid, gotPPID = v, true
			}
		case procStatusUID:
			if v, valid := realID(value); valid {
				uid, gotUID = v, true
			}
		case procStatusGID:
			seenGID = true
			if v, valid := realID(value); valid {
				gid = v
			}
		}
		if seenState && gotPPID && gotUID && seenGID {
			break
		}
	}
	return ppid, uid, gid, state, gotPPID && gotUID
}

func firstStatusField(value []byte) []byte {
	for field := range bytes.FieldsSeq(value) {
		return field
	}
	return nil
}

// Linux reports the real ID before the effective, saved and filesystem IDs.
func realID(value []byte) (uint32, bool) {
	id, err := strconv.ParseUint(string(firstStatusField(value)), numericIDBase, numericIDBits)
	return uint32(id), err == nil
}

// Executable reads only the current executable path. Missing and deleted
// executables report not-ok, as they do in Identity.
func Executable(pid int) (string, bool) {
	exe, ok, _ := readExe(pid)
	return exe, ok
}

// readExe resolves /proc/<pid>/exe. It returns ok=false when the link cannot be
// read or points at a deleted binary, so such a process never matches an exe
// selector.
//
// A deleted binary additionally reports prev = the path it occupied. That is
// not sufficient signal authority: ok stays false. OSReader separately verifies
// the kernel-held file for residual cleanup; a pathname alone authorizes nothing.
func readExe(pid int) (exe string, ok bool, prev string) {
	return readExeAt(PIDPath(pid, procFileExe))
}

func readExeAt(path string) (exe string, ok bool, prev string) {
	target, err := hostfs.Readlink(path)
	if err != nil || target == "" {
		return "", false, ""
	}
	if strings.HasSuffix(target, procDeletedSuffix) {
		return "", false, filepath.Clean(TrimDeletedSuffix(target))
	}
	return filepath.Clean(target), true, ""
}

func readCmdlineAt(path string) (argv []string, unreadable bool) {
	data, err := hostfs.ReadFile(path)
	if err != nil {
		return nil, true
	}
	if len(data) == 0 {
		return nil, false
	}
	parts := strings.Split(strings.TrimRight(string(data), procCmdlineSeparator), procCmdlineSeparator)
	return parts, false
}

// osUserResolver resolves a selector user name (or numeric id) to a real UID
// through the passwd database.
func osUserResolver(name string) (uint32, bool) {
	if uid, err := strconv.ParseUint(name, numericIDBase, numericIDBits); err == nil {
		return uint32(uid), true
	}
	return nativeUserID(name)
}

// osGroupResolver resolves a group name (or numeric gid string) to its GID via
// the OS group database — the group analog of osUserResolver, native Go.
func osGroupResolver(name string) (uint32, bool) {
	if gid, err := strconv.ParseUint(name, numericIDBase, numericIDBits); err == nil {
		return uint32(gid), true
	}
	return nativeGroupID(name)
}

// canonicalizePath resolves symlinks where possible, falling back to a lexical
// clean for paths that do not exist on this host.
func canonicalizePath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}
