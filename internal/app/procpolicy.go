package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/process"
	"sermo/internal/strutil"
)

// processPolicyViolation is deliberately presentation-safe: it names a PID and
// resolved executable state, never the process command line or its arguments.
type processPolicyViolation struct {
	info   ProcInfo
	reason string
}

const (
	processPolicyMessagePrefix       = "process policy user "
	processPolicyReasonReplacedExe   = "replaced executable is unresolved"
	processPolicyReasonUnresolvedExe = "executable is unresolved"
	processPolicyReasonCommand       = "command does not match the execution policy"
	processPolicyReasonExecutable    = "executable is not allowlisted"
	processPolicyStateSlot           = "process-policy"
)

// processPolicyWatcher verifies that every process of one real user belongs to
// an allowlisted executable identity. It is alert-only: it has no hook, signal,
// command runner or other remediation capability.
type processPolicyWatcher struct {
	setProcessWatch
	user    string
	allows  []processIdentityRule
	resolve process.UserResolver
	// exited reports whether a sampled process generation has since exited
	// (vanished, recycled or zombie); nil keeps every unresolved process a
	// violation.
	exited func(pid int, ticks uint64) (bool, error)
}

// buildProcessPolicyWatch builds an alert-only host watch. Validation enforces
// this in normal configuration loading; the builder repeats it so callers that
// construct an unchecked Config cannot turn the watch into a control path.
func buildProcessPolicyWatch(name string, entry, checkEntry map[string]any, deps Deps, interval time.Duration) (*Watch, string) {
	user := cfgval.String(checkEntry[checks.CheckKeyUser])
	if user == "" {
		return nil, watchSubjectPrefix + name + ": process_policy check requires a user"
	}
	if err := rejectSetWatchActions(entry, config.ProcessPolicyActions); err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	allows, err := parseProcessPolicyAllows(user, checkEntry)
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	actions, err := resolveWatchActions(entry, deps, watchActionOptions{
		checkType:    checks.CheckTypeProcessPolicy,
		emptyMessage: "then " + config.ProcessPolicyActions.EmptyThenMessage(),
	})
	if err != nil {
		return nil, watchSubjectPrefix + name + ": " + err.Error()
	}
	resolve := process.DefaultUserLookup().ResolveUser
	if deps.UserLookup != nil {
		resolve = deps.UserLookup.ResolveUser
	}
	pw := &processPolicyWatcher{
		setProcessWatch: newSetProcessWatch(name, checks.CheckTypeProcessPolicy, processPolicyStateSlot, entry, checkEntry, actions, deps, watchSeverityFor(checks.CheckTypeProcessPolicy, entry, checkEntry)),
		user:            user,
		allows:          allows,
		resolve:         resolve,
		exited:          process.GenerationEnding,
	}
	// Alert-only, so it reads the daemon's shared per-cycle snapshot like the
	// process watch instead of walking /proc again.
	pw.sampler = procCycleSamplerFromDeps(deps, interval)
	watch := newStatefulWatch(name, checks.CheckTypeProcessPolicy, entry, deps, interval, pw.runCycle)
	watch.edges = pw
	return watch, ""
}

func parseProcessPolicyAllows(user string, check map[string]any) ([]processIdentityRule, error) {
	parsed, issues := config.ParseProcessPolicyAllows(check[checks.CheckKeyAllow])
	if len(issues) > 0 {
		return nil, issues[0]
	}
	return newProcessIdentityRules(parsed, user, "process_policy allow")
}

func (w *processPolicyWatcher) runCycle(ctx context.Context) {
	samples, ok := w.sampler.Sample(ProcMatch{User: w.user})
	if !ok {
		w.publishUnavailable(ctx, processPolicySubject(w.user)+sampleUnavailable, map[string]any{watchReadingFieldUser: w.user})
		return
	}
	slices.SortFunc(samples, func(a, b ProcInfo) int { return cmp.Compare(a.PID, b.PID) })
	byPID := make(map[int]ProcInfo, len(samples))
	for i := range samples {
		byPID[samples[i].PID] = samples[i]
	}
	violations := make([]processPolicyViolation, 0)
	for i := range samples {
		if ctx.Err() != nil {
			return
		}
		if reason := w.violationReason(samples[i], byPID); reason != "" {
			violations = append(violations, processPolicyViolation{info: samples[i], reason: reason})
		}
	}
	w.publishSnapshot(samples, violations)

	if observeOnlyCycle(ctx) {
		return
	}
	w.observeAlarm(ctx, len(violations))
	w.settle(ctx, len(violations), processPolicySubject(w.user)+": no violations", map[string]string{sermoEnvUser: w.user})
	keys := incidentKeys(violations, func(v processPolicyViolation) ProcInfo { return v.info })
	w.incidents.cycle(ctx, w.clock(), keys,
		func(i int, notifyNow bool) bool { return w.fire(ctx, violations[i], notifyNow) },
		func(i int) bool { return w.remind(ctx, violations[i]) })
}

func (w *processPolicyWatcher) violationReason(info ProcInfo, byPID map[int]ProcInfo) string {
	hasExecutableMatch := false
	judged := policyIdentity(info)
	for _, allow := range w.allows {
		identity, allowed := allow.match(judged, w.resolve)
		if !identity {
			continue
		}
		hasExecutableMatch = true
		if allowed {
			return ""
		}
	}
	if !judged.ExeOK {
		if info.ExePrev != "" {
			return processPolicyReasonReplacedExe
		}
		if w.exitedSinceSample(info) {
			return ""
		}
		return processPolicyReasonUnresolvedExe
	}
	if w.launchedByEntryPoint(info, byPID) {
		return ""
	}
	if hasExecutableMatch {
		return processPolicyReasonCommand
	}
	return processPolicyReasonExecutable
}

// policyIdentity is the identity a process is judged by. A process whose binary
// was replaced on disk after it started — a package upgrade without a restart,
// which stale-binary reports — is judged by the path it was started from, as
// long as the kernel still holds that file: only what stood at that path then
// could have been started from it. Judged as unresolved instead, every process
// an allowlisted daemon forks read as a breach (283 firing and recovered
// events in a day on one host, from postgres backends). The policy authorizes no
// signal, so this never reaches a kill path, which keeps its own rule.
func policyIdentity(info ProcInfo) ProcInfo {
	if info.ExeOK || info.ExePrev == "" || info.ExeFile.Inode == 0 {
		return info
	}
	info.Exe, info.ExeOK = info.ExePrev, true
	return info
}

// processMaxAncestors bounds a walk up a process's parents: a tree this deep
// under one account is not a job a reviewed entry point launched, nor a shell
// a terminal multiplexer runs.
const processMaxAncestors = 64

// launchedByEntryPoint reports whether an allow entry with `descendants`
// matches one of info's ancestors. The walk follows PPIDs through this
// account's own processes only, so it stops at the first ancestor another
// user runs (init, a root daemon such as cron): a shell a database backend
// spawns has the server, not an entry point, above it, and a process
// reparented to init is judged on its own identity.
func (w *processPolicyWatcher) launchedByEntryPoint(info ProcInfo, byPID map[int]ProcInfo) bool {
	ppid := info.PPID
	for range processMaxAncestors {
		parent, sampled := byPID[ppid]
		if ppid <= 1 || !sampled {
			return false
		}
		for _, allow := range w.allows {
			if !allow.descendants {
				continue
			}
			if identity, allowed := allow.match(policyIdentity(parent), w.resolve); identity && allowed {
				return true
			}
		}
		ppid = parent.PPID
	}
	return false
}

// exitedSinceSample reports whether a process whose executable could not be
// resolved was exiting rather than hiding it: the kernel drops the exe link
// when a process exits, so a short-lived child (a parallel worker, an
// archive_command shell) sampled as it ends, or a zombie awaiting its parent,
// reads as unresolved while executing nothing. A database backend spends long
// enough between the two, releasing the shared buffers it had mapped, to be
// found there by both reads. A generation that cannot be verified stays a
// violation.
func (w *processPolicyWatcher) exitedSinceSample(info ProcInfo) bool {
	if info.Ending() {
		return true
	}
	if w.exited == nil || !info.StartTicksOK {
		return false
	}
	exited, err := w.exited(info.PID, info.StartTicks)
	return err == nil && exited
}

func (w *processPolicyWatcher) publishSnapshot(samples []ProcInfo, violations []processPolicyViolation) {
	message := fmt.Sprintf("%s: %d active process%s, %d violation%s", processPolicySubject(w.user), len(samples), pluralSuffix(len(samples), "process"), len(violations), pluralSuffix(len(violations), "violation"))
	if len(violations) > 0 {
		message += ": " + processPolicyViolationList(violations)
	}
	w.publishResult(checks.Result{OK: len(violations) == 0, Message: message, Data: processPolicyData(w.user, samples, violations)})
}

func processPolicyData(user string, samples []ProcInfo, violations []processPolicyViolation) map[string]any {
	return map[string]any{
		watchReadingFieldUser:        user,
		watchReadingFieldMatches:     len(samples),
		checks.DataKeyViolationCount: len(violations),
		checks.DataKeyViolations:     processPolicyViolationList(violations),
		checks.DataKeyPIDs:           processPolicyViolationPIDs(violations),
	}
}

func processPolicyViolationList(violations []processPolicyViolation) string {
	return strutil.LimitedList(violations, processPIDListLimit, processPolicyViolationText)
}

func processPolicyViolationPIDs(violations []processPolicyViolation) string {
	return strutil.LimitedList(violations, processPIDListLimit, func(violation processPolicyViolation) string {
		return strconv.Itoa(violation.info.PID)
	})
}

func processPolicyViolationText(violation processPolicyViolation) string {
	message := fmt.Sprintf("pid %d: %s", violation.info.PID, violation.reason)
	if violation.info.ExeOK {
		message += " (" + violation.info.Exe + ")"
	}
	return message
}

func processPolicySubject(user string) string {
	return processPolicyMessagePrefix + user
}

func (w *processPolicyWatcher) fire(ctx context.Context, violation processPolicyViolation, notifyNow bool) bool {
	message, env := w.message(violation)
	w.emitEvent(Event{Watch: w.name, Kind: eventKindFiring, Severity: w.severity, Message: message})
	return !notifyNow || w.notify(ctx, message, env)
}

func (w *processPolicyWatcher) remind(ctx context.Context, violation processPolicyViolation) bool {
	message, env := w.message(violation)
	return w.notify(ctx, message, env)
}

func (w *processPolicyWatcher) message(violation processPolicyViolation) (string, map[string]string) {
	message := processPolicySubject(w.user) + ": " + processPolicyViolationText(violation)
	return message, w.env(message, map[string]string{sermoEnvPID: strconv.Itoa(violation.info.PID), sermoEnvUser: w.user})
}
