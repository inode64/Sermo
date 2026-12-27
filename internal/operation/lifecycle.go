package operation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"sermo/internal/config"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
)

var (
	errProcessIdentity   = errors.New("active service has no process matching configured exact exe/user selectors")
	errProcessAbsent     = errors.New("init reports active but service process is absent")
	errReplacedBinary    = errors.New("service process runs a binary replaced on disk; restart it to verify the new one")
	errProcessesAppeared = errors.New("processes appeared before init state reconciliation")
)

// observeProcesses is deliberately separate from best-effort monitoring. Missing
// capability cannot establish absence or turn a failed command into success.
func (e Engine) observeProcesses(ctx context.Context, previous ...process.Process) (process.Observation, error) {
	if err := ctx.Err(); err != nil {
		return process.Observation{}, fmt.Errorf("observe service processes: %w", err)
	}
	observe := e.ObserveProcesses
	if len(previous) > 0 && e.ObserveTracked != nil {
		observe = func() (process.Observation, error) { return e.ObserveTracked(previous) }
	}
	if observe == nil {
		return process.Observation{}, nil
	}
	out, err := observe()
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return out, fmt.Errorf("observe service processes: %w", err)
	}
	return out, nil
}

// observeStopped is observeProcesses for the phases that follow a stop request
// or find the service down, where giving up leaves it stopped.
func (e Engine) observeStopped(ctx context.Context, previous ...process.Process) (process.Observation, error) {
	var observation process.Observation
	err := askAgain(ctx, e.Sleep, func() error {
		var err error
		observation, err = e.observeProcesses(ctx, previous...)
		return err
	})
	return observation, err
}

// askAgain repeats a query the backend did not answer within the query's own
// timeout, until it answers or the operation deadline ends. PID 1 answers no
// systemctl query while a daemon-reload runs its generators, which can take as
// long as their own 90 s timeout, and a restart that gave up there had already
// stopped its unit and never started it. A late answer is as fresh as a prompt
// one, so waiting for it grants nothing; every other error, an answered but
// incomplete observation included, still refuses at once.
func askAgain(ctx context.Context, sleep func(time.Duration), query func() error) error {
	for {
		err := query()
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return err
		}
		if process.Wait(ctx, sleep, postflightRetryInterval) != nil {
			return err
		}
	}
}

// reconcileInitState handles both directions of init/process drift before a
// start or restart. ResetState is only issued after confirmed process absence.
func (e Engine) reconcileInitState(ctx context.Context, result *Result) (bool, []process.Process, error) {
	if e.Manager == nil {
		return false, nil, nil
	}
	status, err := e.Manager.Status(ctx, e.Unit)
	if err != nil {
		return false, nil, fmt.Errorf("query init state before %s: %w", result.Action, err)
	}
	// The start that follows launches the service only if it is down: on one
	// running it succeeds and changes nothing, and no other status proves either.
	result.Relaunched = status.Status == servicemgr.StatusInactive || status.Status == servicemgr.StatusFailed
	if status.Status == servicemgr.StatusActive {
		return e.reconcileActive(ctx, result)
	}
	if status.Status != servicemgr.StatusInactive && status.Status != servicemgr.StatusFailed || e.Discover == nil {
		return false, nil, nil
	}
	outcome, err := e.clearResiduals(ctx, nil, nil)
	outcome = e.recordResidualOutcome(result, outcome)
	if ctx.Err() != nil {
		return false, outcome.remaining, fmt.Errorf("residual cleanup: %w", ctx.Err())
	}
	if err != nil {
		return false, outcome.remaining, fmt.Errorf("process discovery: %w", err)
	}
	if len(outcome.remaining) > 0 {
		return false, outcome.remaining, nil
	}
	// OpenRC holds a crashed service as started: `rc-service start` exits 0 and
	// changes nothing until the marker is gone.
	crashed := status.Status == servicemgr.StatusFailed && e.Backend == string(servicemgr.BackendOpenRC)
	if !outcome.found && !crashed {
		return false, nil, nil
	}
	if err := e.resetStopped(ctx, false); err != nil {
		return false, nil, err
	}
	return true, nil, nil
}

func (e Engine) reconcileActive(ctx context.Context, result *Result) (bool, []process.Process, error) {
	if e.Lifecycle.ProcessMode != config.ServiceProcessResident {
		return false, nil, nil
	}
	observation, err := e.observeProcesses(ctx)
	if err != nil {
		return false, nil, err
	}
	remaining := nonDelegatedResiduals(observation.Processes)
	if err := e.identityRefusal(observation.Principal()); err != nil {
		return false, remaining, err
	}
	if len(remaining) > 0 {
		return false, nil, nil
	}
	if !observation.AbsenceKnown {
		if !observation.IdentityRequired {
			return false, nil, nil
		}
		return false, nil, errors.New("cannot prove absence of the active service process")
	}
	// OpenRC's zap clears the stale started marker. systemd needs a stop job;
	// reset-failed alone cannot deactivate an active unit.
	if e.Backend == string(servicemgr.BackendSystemd) {
		// Restart already owns the following stop phase. Running it here too
		// doubles graceful waits and consumes the same operation deadline.
		if result.Action == actionRestart {
			return true, nil, nil
		}
		stopped, _ := e.stopService(ctx, result)
		if !stopped {
			return false, result.Processes, errors.New(result.Message)
		}
		return true, nil, nil
	}
	if e.Backend != string(servicemgr.BackendOpenRC) {
		return false, nil, errors.New("backend cannot reconcile an active service without a process")
	}
	if err := e.resetStopped(ctx, false); err != nil {
		return false, nil, err
	}
	return true, nil, nil
}

// identityRefusal is the one rule that refuses to treat an active service's
// processes as its daemon: a resident service whose processes cannot be tied to
// its strict principal identity. Start and restart apply it to a fresh
// observation; ForecastActive applies it to the monitor's latest cycle.
func (e Engine) identityRefusal(p process.PrincipalIdentity) error {
	if e.Lifecycle.ProcessMode != config.ServiceProcessResident || !p.Unverified() {
		return nil
	}
	return identityError(p)
}

// identityError is errProcessIdentity with the evidence of the mismatch, when
// discovery recorded any: which selector had to match and what runs instead.
func identityError(p process.PrincipalIdentity) error {
	if p.Detail == "" {
		return errProcessIdentity
	}
	return fmt.Errorf("%w: %s", errProcessIdentity, p.Detail)
}

// healthIdentityError is why a resident service's processes cannot prove it
// healthy after an action that keeps the running generation: none attributed,
// or none matching its strict identity. A replaced binary permits a stop but
// never proves a healthy daemon. Postflight and ForecastActive share it.
func (e Engine) healthIdentityError(p process.PrincipalIdentity) error {
	switch {
	case e.Lifecycle.ProcessMode != config.ServiceProcessResident:
		return nil
	case !p.Attributed:
		return errProcessAbsent
	case !p.Required || p.Trusted:
		return nil
	case p.ReplacedExecutable:
		return errReplacedBinary
	default:
		return identityError(p)
	}
}

// reconciliationStatus classifies a refused reconciliation: an unverifiable
// process identity blocks the operation before it acts, anything else fails it.
func reconciliationStatus(err error) ResultStatus {
	if errors.Is(err, errProcessIdentity) {
		return ResultBlocked
	}
	return ResultFailed
}

// resetStopped revalidates absence immediately before clearing init bookkeeping,
// then verifies the backend actually converged. No failure is silently discarded.
func (e Engine) resetStopped(ctx context.Context, requireAbsence bool, previous ...process.Process) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("reconcile stopped state: %w", err)
	}
	observation, err := e.observeStopped(ctx, previous...)
	// Concurrent process exits can briefly leave an unreadable executable in
	// the snapshot. Only a fresh, complete absence proof permits reconciliation.
	for attempt := 1; attempt < postflightMaxAttempts; attempt++ {
		if err != nil || !observation.IdentityRequired || observation.AbsenceKnown || len(nonDelegatedResiduals(observation.Processes)) > 0 {
			break
		}
		if waitErr := process.Wait(ctx, e.Sleep, postflightRetryInterval); waitErr != nil {
			return fmt.Errorf("wait for process absence before init state reconciliation: %w", waitErr)
		}
		observation, err = e.observeStopped(ctx, previous...)
	}
	if err != nil {
		return err
	}
	if len(nonDelegatedResiduals(observation.Processes)) > 0 {
		return errProcessesAppeared
	}
	if (observation.IdentityRequired || requireAbsence) && !observation.AbsenceKnown {
		if err := e.verifyGenerationsExited(ctx, observation, previous); err != nil {
			return fmt.Errorf("cannot prove process absence before init state reconciliation: %w", err)
		}
	}
	if e.Backend == string(servicemgr.BackendDocker) {
		if err := e.waitStoppedContainer(ctx); err != nil {
			return err
		}
	}
	resetErr := askAgain(ctx, e.Sleep, func() error { return e.Manager.ResetState(ctx, e.Unit) })
	status, err := e.Manager.Status(ctx, e.Unit)
	if resetErr != nil {
		// OpenRC cannot zap a removed script. With process absence already
		// proven, a positively missing unit has no init state left to reset.
		if err == nil && e.unitGone(ctx, status) {
			return nil
		}
		return fmt.Errorf("reset stopped init state: %w", resetErr)
	}
	if err != nil {
		return fmt.Errorf("verify reconciled init state: %w", err)
	}
	if e.Backend == string(servicemgr.BackendSystemd) && status.Status == servicemgr.StatusActive {
		return fmt.Errorf("init state after reconciliation is active: %w", errProcessesAppeared)
	}
	if status.Status != servicemgr.StatusInactive && !e.unitGone(ctx, status) {
		return fmt.Errorf("init state after reconciliation is %s, expected inactive", status.Status)
	}
	return nil
}

// A service with no strict selector has no host-wide executable identity to
// query, so it can never report AbsenceKnown. Its only absence proof is that
// every generation seen before the stop left the complete process table, and
// that its backend no longer reports it running: a container's inactive state
// is confirmed by the caller, and a native init must read inactive or failed,
// the states from which a later start reconciles without any of this proof.
// Refusing here only postponed the same reset by one cycle, with the service
// down meanwhile. An empty or failed PID lookup alone grants nothing.
func (e Engine) verifyGenerationsExited(ctx context.Context, observation process.Observation, previous []process.Process) error {
	previous = nonDelegatedResiduals(previous)
	if observation.IdentityRequired || len(previous) == 0 {
		return errNoIdentityEvidence
	}
	if err := observation.VerifyExited(previous); err != nil {
		return fmt.Errorf("verify process exit: %w", err)
	}
	if e.Backend == string(servicemgr.BackendDocker) {
		return nil
	}
	return e.awaitInitStopped(ctx, previous)
}

// awaitInitStopped waits, within the postflight window, for a native init to
// read the service inactive or failed. The snapshot leaves zombies out, so a
// daemon killed a moment ago has already exited there while the init's own
// liveness probe (OpenRC's kill(pid, 0) on its pidfile) still finds it until
// its parent reaps it: asked at once, OpenRC answered "started" and the restart
// left the service down until the next cooldown. Every retry reads the process
// table again, so a process that appears meanwhile is never reset away.
func (e Engine) awaitInitStopped(ctx context.Context, previous []process.Process) error {
	for attempt := 1; ; attempt++ {
		status, err := e.Manager.Status(ctx, e.Unit)
		if err != nil {
			return fmt.Errorf("query init state after stop: %w", err)
		}
		if status.Status == servicemgr.StatusInactive || status.Status == servicemgr.StatusFailed {
			return nil
		}
		if status.Status != servicemgr.StatusActive || attempt == postflightMaxAttempts {
			return fmt.Errorf("init still reports %s: %w", status.Status, errNoIdentityEvidence)
		}
		if err := process.Wait(ctx, e.Sleep, postflightRetryInterval); err != nil {
			return fmt.Errorf("wait for init state after stop: %w", err)
		}
		observation, err := e.observeStopped(ctx, previous...)
		if err != nil {
			return err
		}
		if len(nonDelegatedResiduals(observation.Processes)) > 0 {
			return errProcessesAppeared
		}
		if err := observation.VerifyExited(previous); err != nil {
			return fmt.Errorf("verify process exit: %w", err)
		}
	}
}

var errNoIdentityEvidence = errors.New("no complete process identity evidence")

// observedExited reports that every process generation seen before the stop
// is gone from the complete process table. It is the only exit evidence a
// service without a strict selector can offer: such a service can never report
// AbsenceKnown, so nothing else could end its grace period early. An observe-only
// service has only delegated generations to offer. An empty earlier observation
// proves nothing.
func observedExited(observation process.Observation, previous []process.Process) bool {
	if !observation.ObserveOnly {
		previous = nonDelegatedResiduals(previous)
	}
	if observation.IdentityRequired || len(previous) == 0 {
		return false
	}
	return observation.VerifyExited(previous) == nil
}

// Docker can publish the stopped state just after the last process exits.
// Allow the same bounded convergence window as start postflight, under the
// operation deadline. Inspection errors never count as a stopped container.
func (e Engine) waitStoppedContainer(ctx context.Context) error {
	for attempt := range postflightMaxAttempts {
		status, err := e.Manager.Status(ctx, e.Unit)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("verify stopped container: %w", err)
		}
		if status.Status == servicemgr.StatusInactive {
			return nil
		}
		if attempt+1 == postflightMaxAttempts {
			return fmt.Errorf("container is %s, expected inactive", status.Status)
		}
		if err := process.Wait(ctx, e.Sleep, postflightRetryInterval); err != nil {
			return fmt.Errorf("wait for stopped container: %w", err)
		}
	}
	return nil
}

func (e Engine) stopService(ctx context.Context, result *Result) (stopped, reactivated bool) {
	before, err := e.observeProcesses(ctx)
	if err != nil {
		result.Status, result.Message = ResultFailed, err.Error()
		return false, false
	}
	if result.Action == actionRestart && !e.checkExternalResiduals(before, result) {
		return false, false
	}
	e.stopAuxiliaryUnits(ctx, result, true)
	if ctx.Err() != nil {
		_ = failPhase(ctx, result, timeoutDuring("stop"), "stop: ", ctx.Err())
		return false, false
	}
	idle := e.idleBeforeStop(ctx, before)
	grace, stopErr := e.stopPrimary(ctx)
	if idle && stopErr == nil {
		// Init already reported the unit inactive and discovery saw no process:
		// the stop request was a no-op, so there is no exit to wait for.
		grace = 0
	}
	if stopErr != nil {
		result.Warnings = append(result.Warnings, "stop command: "+stopErr.Error())
	}
	if ctx.Err() != nil {
		_ = failPhase(ctx, result, timeoutDuring("stop"), "stop: ", ctx.Err())
		return false, false
	}
	e.stopAuxiliaryUnits(ctx, result, false)
	if err := e.waitGracefulStop(ctx, before, result.Action, grace); err != nil {
		result.Status, result.Message = ResultFailed, err.Error()
		if ctx.Err() != nil {
			_ = failWait(ctx, result, "graceful stop wait")
		}
		return false, false
	}
	residuals, err := e.clearResiduals(ctx, before.Processes, func(procs []process.Process) (bool, error) {
		return e.systemdReactivated(ctx, result.Action, before, procs)
	})
	residuals = e.recordResidualOutcome(result, residuals)
	if ctx.Err() != nil {
		result.Processes = residuals.remaining
		_ = failWait(ctx, result, "residual process handling")
		return false, false
	}
	if err != nil {
		result.Status, result.Message, result.Processes = ResultFailed, "process discovery: "+err.Error(), residuals.remaining
		return false, false
	}
	if residuals.accepted {
		return true, true
	}
	if len(residuals.remaining) > 0 {
		result.Processes = residuals.remaining
		result.Status, result.Message = ResultOrphanProcesses, residualsRemain(residuals.remaining, "after stop")
		if timedOut(ctx) {
			result.Status, result.Message = ResultFailed, timeoutDuring("residual process handling")
		}
		return false, false
	}
	if err := e.resetStopped(ctx, stopErr != nil, before.Processes...); err != nil {
		// Activation can race both absence discovery and the backend reset query.
		// Only a positive activation observation permits another generation proof.
		if errors.Is(err, errProcessesAppeared) || errors.Is(err, servicemgr.ErrUnitActivating) {
			accepted, activationErr := e.lateSystemdReactivation(ctx, result.Action, before)
			if activationErr == nil && accepted {
				return true, true
			}
			err = errors.Join(err, activationErr)
		}
		result.Status, result.Message = ResultFailed, err.Error()
		return false, false
	}
	result.Warnings = append(result.Warnings, e.verifyStopped()...)
	return true, false
}

// idleBeforeStop reports a stop request against a service that was already
// down: init stopped before the request and no process observed. Only the
// state sampled before the request counts — an inactive unit after it says
// nothing about processes a failed PID lookup never saw. A service with a
// strict selector keeps the AbsenceKnown path instead.
func (e Engine) idleBeforeStop(ctx context.Context, before process.Observation) bool {
	if e.Manager == nil || e.ObserveProcesses == nil || before.IdentityRequired || len(before.Processes) > 0 ||
		e.Lifecycle.ProcessMode == config.ServiceProcessNone {
		return false
	}
	status, err := e.Manager.Status(ctx, e.Unit)
	return err == nil && e.initStopped(status.Status)
}

// initStopped reports an init state with nothing left to stop. systemd keeps a
// failed unit failed through `systemctl stop` until reset-failed, so waiting for
// inactive would spend the whole grace period on a unit that has no process.
func (e Engine) initStopped(status servicemgr.Status) bool {
	return status == servicemgr.StatusInactive ||
		e.Backend == string(servicemgr.BackendSystemd) && status == servicemgr.StatusFailed
}

// Docker's synchronous stop waits indefinitely after SIGTERM (t=-1), so its
// request must not consume the residual-cleanup and start budget. Share one
// grace period between the request and observation; only the parent deadline
// cancels the whole operation. A native init request keeps the parent
// deadline. systemd's stop timeout is added to that deadline, but OpenRC's
// retry= is shell the deadline cannot read, so its request shares the grace:
// start-stop-daemon spent retry=30 on a SIGSTOPped keydb, the full grace
// followed, and the restart ran out of time after keydb had started again.
func (e Engine) stopPrimary(ctx context.Context) (time.Duration, error) {
	grace := e.KillPolicy.GracefulTimeout
	stopCtx := ctx
	docker := e.Backend == string(servicemgr.BackendDocker)
	// Read before the deadline is armed, so a request that ran into it has spent
	// the whole grace.
	started := time.Now()
	if docker {
		if grace <= 0 {
			grace = defaultDockerStopTimeout
		}
		var cancel context.CancelFunc
		stopCtx, cancel = context.WithTimeout(ctx, grace)
		defer cancel()
	}
	err := e.Manager.Stop(stopCtx, e.Unit)
	if docker || e.Backend == string(servicemgr.BackendOpenRC) {
		grace = max(0, grace-time.Since(started))
	}
	if err != nil {
		return grace, fmt.Errorf("request stop: %w", err)
	}
	return grace, nil
}

// Activation units go down before their primary so traffic cannot revive it
// during stop. Dependents also stop first; other companions stop after the
// primary. Both groups preserve reverse declaration order and warnings.
func (e Engine) stopAuxiliaryUnits(ctx context.Context, result *Result, beforePrimary bool) {
	for _, auxiliary := range slices.Backward(e.Lifecycle.AuxiliaryUnits) {
		unit := auxiliary.Unit
		activates := auxiliary.StartAfterPrimary || e.Backend == string(servicemgr.BackendSystemd) && servicemgr.IsSystemdActivationUnit(unit)
		if activates != beforePrimary || ctx.Err() != nil {
			continue
		}
		present, err := e.auxiliaryPresent(ctx, auxiliary)
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("also_service presence %s: %v", unit, err))
			continue
		}
		if !present {
			continue
		}
		if err := e.Manager.Stop(ctx, unit); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("also_service stop %s: %v", unit, err))
		}
	}
}

// waitGracefulStop treats graceful_timeout as a maximum, not a fixed pause after
// a synchronous backend stop. Only fresh, complete evidence may end it early.
func (e Engine) waitGracefulStop(ctx context.Context, before process.Observation, action string, grace time.Duration) error {
	if grace <= 0 || e.ObserveProcesses == nil {
		if err := process.Wait(ctx, e.Sleep, grace); err != nil {
			return fmt.Errorf("wait for graceful stop: %w", err)
		}
		return nil
	}
	// The init's stop never addresses a stray, so it will not exit on its own:
	// waiting for one only prolongs the outage, and residual handling deals with
	// it as soon as the service's own processes are gone.
	strays := process.Strays(before.Processes)
	previous := withoutGenerations(before.Processes, strays)
	_, err := process.WaitUntil(ctx, e.Sleep, grace, func() (bool, error) {
		if e.Lifecycle.ProcessMode == config.ServiceProcessNone {
			status, err := e.Manager.Status(ctx, e.Unit)
			if err != nil {
				return false, fmt.Errorf("query init state during stop: %w", err)
			}
			return e.initStopped(status.Status), nil
		}
		observation, err := e.observeStopped(ctx, before.Processes...)
		if err != nil {
			return false, err
		}
		remaining := withoutGenerations(nonDelegatedResiduals(observation.Processes), strays)
		if len(remaining) == 0 {
			if observation.AbsenceKnown {
				return true, nil
			}
			// Missing exit proof keeps the grace period open; final
			// reconciliation still requires positive evidence before start.
			if !observedExited(observation, previous) {
				return false, nil
			}
			status, err := e.Manager.Status(ctx, e.Unit)
			if err != nil {
				return false, fmt.Errorf("query init state during stop: %w", err)
			}
			// systemd records a daemon that died of the stop signal as failed
			// (exit 143 without SuccessExitStatus). With every old generation
			// proven gone that is a completed stop, not a reason to keep waiting.
			return status.Status == servicemgr.StatusInactive || status.Status == servicemgr.StatusFailed || e.unitGone(ctx, status), nil
		}
		// A replacement may start while the old generation is still exiting.
		// Keep waiting until that exception is fully verified; clearResiduals
		// will verify it again before deciding whether to skip primary start.
		accepted, _ := e.systemdReactivated(ctx, action, before, remaining)
		return accepted, nil
	})
	if err != nil {
		return fmt.Errorf("wait for graceful stop: %w", err)
	}
	return nil
}

// Activating can precede the new PID's appearance. Wait only for that evidence;
// readiness and generation validation remain owned by systemdReactivated.
func (e Engine) lateSystemdReactivation(ctx context.Context, action string, before process.Observation) (bool, error) {
	if action != actionRestart || e.Backend != string(servicemgr.BackendSystemd) {
		return false, nil
	}
	for attempt := range postflightMaxAttempts {
		after, err := e.observeStopped(ctx, before.Processes...)
		if err != nil {
			return false, err
		}
		residuals := nonDelegatedResiduals(after.Processes)
		if len(residuals) > 0 {
			return e.systemdReactivated(ctx, action, before, residuals)
		}
		if attempt+1 == postflightMaxAttempts {
			break
		}
		if err := process.Wait(ctx, e.Sleep, postflightRetryInterval); err != nil {
			return false, fmt.Errorf("wait for reactivated systemd process: %w", err)
		}
	}
	return false, errors.New("no systemd replacement appeared after stop")
}

// systemdReactivated accepts only a verified new generation of this same unit.
// A cancelled stop job and an unchanged live daemon are not a restart.
func (e Engine) systemdReactivated(ctx context.Context, action string, before process.Observation, residuals []process.Process) (bool, error) {
	if action != actionRestart || e.Backend != string(servicemgr.BackendSystemd) || len(residuals) == 0 {
		return false, nil
	}
	for _, proc := range residuals {
		if proc.Source != process.SourceBackend {
			return false, nil
		}
	}
	if ready, err := e.systemdReactivationReady(ctx, before, residuals); err != nil || !ready {
		return false, err
	}
	after, err := e.observeStopped(ctx)
	if err != nil {
		return false, err
	}
	if (!before.Trusted && !before.ReplacedExecutable) || !after.Trusted {
		return false, errors.New("cannot verify active systemd process generation after stop")
	}
	old := nonDelegatedResiduals(before.Processes)
	replaced, err := replacedGeneration(old, nonDelegatedResiduals(after.Processes))
	if err != nil || !replaced {
		return false, err
	}
	if err := after.VerifyExited(old); err != nil {
		return false, fmt.Errorf("verify systemd reactivation: %w", err)
	}
	return true, nil
}

// A replacement in activating is not a surviving old daemon. Give systemd the
// normal readiness window before rejecting it, without authorizing cleanup of
// that new generation. Identity and exit proof still follow once it is active.
func (e Engine) systemdReactivationReady(ctx context.Context, before process.Observation, residuals []process.Process) (bool, error) {
	for attempt := range postflightMaxAttempts {
		status, err := e.Manager.Status(ctx, e.Unit)
		if err != nil {
			return false, fmt.Errorf("verify systemd reactivation: %w", err)
		}
		if status.Status == servicemgr.StatusActive {
			return true, nil
		}
		if attempt == 0 {
			if status.Status != servicemgr.StatusUnknown {
				return false, nil
			}
			replaced, err := replacedGeneration(nonDelegatedResiduals(before.Processes), residuals)
			if err != nil || !replaced {
				return false, err
			}
		}
		if attempt+1 == postflightMaxAttempts {
			break
		}
		if err := process.Wait(ctx, e.Sleep, postflightRetryInterval); err != nil {
			return false, fmt.Errorf("wait for systemd reactivation: %w", err)
		}
	}
	return false, errors.New("systemd replacement did not become active after stop")
}

func replacedGeneration(before, after []process.Process) (bool, error) {
	if len(before) == 0 || len(after) == 0 {
		return false, errors.New("missing process generation during systemd reactivation")
	}
	retained, replaced := false, false
	for _, proc := range after {
		if proc.Source != process.SourceBackend || proc.StartTicks == 0 {
			return false, errors.New("unverified process generation during systemd reactivation")
		}
		same := false
		for _, old := range before {
			if old.StartTicks == 0 {
				return false, errors.New("unverified process generation before stop")
			}
			same = same || old.SameGeneration(proc)
		}
		retained = retained || same
		replaced = replaced || !same
	}
	if retained && replaced {
		return false, errors.New("old and new systemd process generations coexist after stop")
	}
	return replaced, nil
}
