package operation

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

	"sermo/internal/checks"
	"sermo/internal/process"
)

const sessionExitPollInterval = 100 * time.Millisecond

func (e Engine) closeResidualTerminalSession(ctx context.Context, target TerminalSessionTarget, result *Result) bool {
	const prefix = "close residual screen session: "
	if e.TerminalSessionVerifier == nil {
		return failSession(result, prefix, errors.New("residual session verification is unavailable"))
	}
	proc, err := e.TerminalSessionVerifier(ctx, target)
	if err != nil {
		return failSession(result, prefix, err)
	}
	return e.terminateSessionProcess(ctx, proc, result, prefix)
}

func (e Engine) closeResidualSession(ctx context.Context, target SessionTarget, boundary SessionBoundary, result *Result) bool {
	const prefix = "close residual SSH session: "
	if boundary.MonitorPID <= 1 || boundary.MonitorStartTicks == 0 || target.StartTicks == 0 || boundary.Exe == "" {
		return failSession(result, prefix, errors.New("incomplete sudo process identity"))
	}
	// The verified session evidence is the authority, as for a connected session
	// close: a remote utmp leader reparented to PID 1, the exact sudo executable,
	// the utmp user's real UID and a monitor child in the sshd listener's cgroup.
	// Only this terminal's frontend and monitor are members; the pidfd revalidates
	// each generation, and the verifier the whole boundary, before every signal.
	if !checks.IsSudoExecutable(boundary.Exe) {
		return failSession(result, prefix, fmt.Errorf("residual executable %s is not sudo", boundary.Exe))
	}
	procs := []process.Process{
		{PID: boundary.MonitorPID, StartTicks: boundary.MonitorStartTicks, Exe: boundary.Exe, ExeOK: true, UID: boundary.UID},
		{PID: target.PID, StartTicks: target.StartTicks, Exe: boundary.Exe, ExeOK: true, UID: boundary.UID},
	}
	// A survivor keeps no signal authority while the boundary is unproven, and
	// the wait goes on: what the last poll found decides the result.
	var verificationErr error
	verified := func(p process.Process) bool {
		return verificationErr == nil && process.ContainsGeneration(procs, p)
	}
	reaper := e.Reaper
	reaper.Sleep, reaper.Signaler = e.Sleep, e.SessionSignaler
	reaper.Rediscover = func() []process.Process {
		verificationErr = nil
		var remaining []process.Process
		for _, proc := range procs {
			ticks := target.StartTicks
			if proc.PID == boundary.MonitorPID {
				ticks = boundary.MonitorStartTicks
			}
			gone, err := e.sessionExited(proc.PID, ticks)
			if err != nil {
				verificationErr = err
				return procs
			}
			if !gone {
				remaining = append(remaining, proc)
			}
		}
		switch len(remaining) {
		case 0:
			return nil
		case len(procs):
			current, err := e.SessionVerifier(ctx, target)
			if err == nil && current != boundary {
				err = errors.New("sudo identity changed before escalation")
			}
			verificationErr = err
		default:
			// The evidence is the pair: the frontend with its monitor child.
			verificationErr = fmt.Errorf("sudo pid %d outlived the other process of its session, which can no longer be verified, so it gets no further signal", remaining[0].PID)
		}
		return remaining
	}
	if err := ctx.Err(); err != nil {
		return failSession(result, prefix, err)
	}
	outcome := reaper.Reap(ctx, procs, process.KillPolicy{
		ForceKill: true, Member: verified,
		TermTimeout: e.KillPolicy.TermTimeout, KillTimeout: e.KillPolicy.KillTimeout,
	})
	if outcome.OK() {
		return true
	}
	if verificationErr != nil {
		return failSession(result, prefix, verificationErr)
	}
	if err := ctx.Err(); err != nil {
		return failSession(result, prefix, err)
	}
	if len(outcome.Failed) > 0 {
		return failSession(result, prefix, outcome.Failed[0].Err)
	}
	return failSession(result, prefix, errors.New("sudo processes survived cleanup"))
}

func (e Engine) sessionExited(pid int, ticks uint64) (bool, error) {
	exited := e.SessionExited
	if exited == nil {
		exited = process.GenerationExited
	}
	return exited(pid, ticks)
}

func (e Engine) terminateSessionProcess(ctx context.Context, proc process.Process, result *Result, prefix string) bool {
	// A verifier may ignore cancellation; never deliver a signal afterwards.
	if err := ctx.Err(); err != nil {
		return failSession(result, prefix, err)
	}
	signaler := e.SessionSignaler
	if signaler == nil {
		signaler = process.OSSignaler{}
	}
	if err := signaler.SignalProcess(ctx, proc, syscall.SIGTERM); err != nil {
		return failSession(result, prefix, err)
	}
	for {
		gone, err := e.sessionExited(proc.PID, proc.StartTicks)
		if err != nil {
			return failSession(result, prefix, err)
		}
		if gone {
			return true
		}
		if err := process.Wait(ctx, e.Sleep, sessionExitPollInterval); err != nil {
			return failSession(result, prefix, fmt.Errorf("pid %d did not exit: %w", proc.PID, err))
		}
	}
}
