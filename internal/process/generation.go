package process

import (
	"errors"
	"fmt"

	"sermo/internal/hostfs"
)

// GenerationExited distinguishes a vanished or recycled PID from an unreadable
// live process. A zombie has exited; only its parent's bookkeeping remains.
func GenerationExited(pid int, ticks uint64) (bool, error) {
	return generationOver(pid, ticks, Identity.exited, (OSReader{ReadTTY: true}).Identity, hostfs.ReadFile)
}

// GenerationEnding is GenerationExited for a caller that only asks whether the
// process can still run its program: one that is releasing its memory cannot,
// but it still holds resources that a caller waiting for its exit needs free.
func GenerationEnding(pid int, ticks uint64) (bool, error) {
	return generationOver(pid, ticks, Identity.Ending, (OSReader{ReadTTY: true}).Identity, hostfs.ReadFile)
}

func generationOver(pid int, ticks uint64, over func(Identity) bool, identity func(int) (Identity, bool), readFile func(string) ([]byte, error)) (bool, error) {
	if pid <= 1 || ticks == 0 {
		return false, errors.New("invalid process generation")
	}
	if id, ok := identity(pid); ok && id.StartTicksOK {
		return id.StartTicks != ticks || over(id), nil
	}
	_, err := readFile(PIDPath(pid, ProcFileStat))
	if processGone(err) {
		return true, nil
	}
	return false, fmt.Errorf("cannot verify exit of pid %d", pid)
}
