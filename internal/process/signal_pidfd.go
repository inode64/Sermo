package process

import (
	"context"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// SignalProcess binds delivery to the previously authorized process generation.
// Opening the pidfd before reading identity prevents PID recycling during that
// read from redirecting the eventual signal. Unsupported kernels fail closed.
func (OSSignaler) SignalProcess(ctx context.Context, target Process, sig syscall.Signal) error {
	sender := pidfdSignaler{
		open:       unix.PidfdOpen,
		close:      unix.Close,
		identity:   OSReader{}.Identity,
		pinDeleted: pinDeletedExecutable,
		send: func(fd int, sig syscall.Signal) error {
			return unix.PidfdSendSignal(fd, sig, nil, 0)
		},
	}
	return sender.signal(ctx, target, sig)
}

type pidfdSignaler struct {
	open       func(int, int) (int, error)
	close      func(int) error
	identity   signalTargetProbe
	pinDeleted func(Process) (func(), error)
	send       func(int, syscall.Signal) error
}

func (s pidfdSignaler) signal(ctx context.Context, target Process, sig syscall.Signal) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("signal cancelled: %w", err)
	}
	if target.PID <= 0 || target.StartTicks == 0 || target.signalExecutable() == "" || target.Delegated || target.SignalBlockReason != "" {
		return fmt.Errorf("incomplete or unauthorized signal identity for pid %d", target.PID)
	}
	if target.ExePrev != "" && sig != syscall.SIGTERM && sig != syscall.SIGKILL {
		return fmt.Errorf("deleted executable permits cleanup signals only for pid %d", target.PID)
	}
	fd, err := s.open(target.PID, 0)
	if err != nil {
		return fmt.Errorf("open pidfd for pid %d: %w", target.PID, err)
	}
	defer func() { _ = s.close(fd) }()
	if target.ExePrev != "" && s.pinDeleted != nil {
		release, err := s.pinDeleted(target)
		if err != nil {
			return fmt.Errorf("pin executable: %w", err)
		}
		defer release()
	}
	id, ok := s.identity(target.PID)
	if !ok || !sameSignalIdentity(target, id) {
		return fmt.Errorf("signal identity changed or unavailable for pid %d", target.PID)
	}
	if err := protectedSignalTarget(target.PID, sig, func(int) (Identity, bool) { return id, true }); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("signal cancelled: %w", err)
	}
	if err := s.send(fd, sig); err != nil {
		return fmt.Errorf("signal pid %d via pidfd: %w", target.PID, err)
	}
	if sig == syscall.SIGTERM {
		// A stopped process (SIGSTOP, a job-control stop) leaves SIGTERM pending
		// until it runs again, so a stop waited out term_timeout and ended in
		// SIGKILL, losing what a database would have saved on the way out.
		// systemd sends SIGCONT after its stop signal for the same reason. The
		// pidfd still names the generation just signalled; one that has already
		// exited has nothing to resume.
		_ = s.send(fd, syscall.SIGCONT)
	}
	return nil
}

func sameSignalIdentity(target Process, id Identity) bool {
	if !id.StartTicksOK || id.StartTicks != target.StartTicks || id.UID != target.UID {
		return false
	}
	if target.Cgroup != "" && id.Cgroup != target.Cgroup {
		return false
	}
	if target.ExePrev != "" {
		return !id.ExeOK && id.ExePrev == target.ExePrev && id.ExeFile == target.ExeFile && id.ExeFile.Inode != 0 && id.Cgroup == target.Cgroup
	}
	return id.ExeOK && id.Exe == target.Exe
}
