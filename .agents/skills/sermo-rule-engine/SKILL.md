---
name: sermo-rule-engine
description: Use when changing rule conditions, windows, severity, guard evaluation or the policy that schedules alerts and remediation.
---

Rule-engine design for Sermo. The public YAML surface is in `docs/rules.md`;
the types are `RuleType`, `ActionType` and `Action` in
`internal/rules/model.go`, the condition keys in `internal/rules/keys.go` and
policy state in `internal/rules/state.go`.

## Shape

- A rule declares at most one of `for:` and `within:`, a guard neither, and
  `clear:` is valid only on alert rules. `mode` belongs only to the
  `rule_window` fallback (global `defaults`, a catalog service or a service),
  never to a rule's own window.
- Only guards use `block`, and a guard must list `blocks`.

## Invariants

- Conditions are read-only predicates. Every distinct probe (declared check or
  inline condition) runs at most once per cycle and its result is cached;
  inline `command` conditions are side-effect-free argv arrays with a timeout.
- `process` leaves use the same check executor and memo as inline probes.
  `cmd` is a host-wide argv predicate, independent of service attribution;
  an unreadable argv stays unknown under negation. Operations refresh process
  observations before evaluating guards; cmd never grants signal authority.
- Guards run before remediation; a blocked action logs the guard's block
  message and records one event.
- Automatic refusals wait the policy cooldown per rule, independently of the
  executed-action budget and backoff. An unchanged guard or preflight refusal doubles that
  wait at each re-audit, up to a day (`maxRefusalInterval`). Guards remain
  observable: a new reason is audited immediately (restarting the spacing) and
  a cleared guard releases the action. A refusal by the config preflight is
  released likewise by a fresh passing `configuration` check, rerun at most
  once a minute while it waits (`configurationRecheckInterval`). Every actual
  retry retains its result event; a refusal never suppresses severity escalation.
  The episode-local delay resets on observed recovery. Configuration reload
  preserves it and any held recovery for rules that remain configured.
- Cooldown, `max_actions`, `max_actions_window` and backoff are the per-service
  `policy`, not per-rule. The daemon consults the policy before the operation
  engine; a rule may keep firing while the policy suppresses execution.
- Manual actions bypass the whole policy (cooldown, `max_actions`, backoff)
  but never guards, locks or preflight.
- A service monitoring pause suspends its embedded watches and their queued
  alarms and reminders. Each watch retains its independent pause; resuming
  the service never overwrites it. Recovery keeps the original delivery receipt.
- One automatic exemption: the start owed after an automatic start or restart
  ended in `orphan_processes` (`runOwedStart`) skips the cooldown and backoff
  (`Policy.AllowWithinCooldown`) but not `max_actions`, guards, locks or
  preflight. It runs once, after the residual generations are proven gone, and
  its cycle evaluates no other remediation.
- An unavailable or erroring guard leaf fails closed. Unavailable or skipped
  observations remain unknown through `not` and `and`; an `or` holds as soon
  as one operand holds, so its outcome never depends on operand order.
  `Evaluator.Unknown` reports an undecided condition: the worker holds an open
  alert episode on such a cycle (only an observed false clears it), never an
  operation rule's. An operation rule's window ends on it, but that is no
  recovery: its `recovered`, the backoff decay (`State.Recover`) and the release
  of a pending refusal wait for an observed false (`restoredRules`).
  The explicit `failed` operator retains its probe-failure semantics for
  unavailable checks in ordinary rules; skipped checks never count as failures,
  nor does an unavailable result that keeps OK (a `cert` endpoint out of reach).
- A service check that no rule reads opens its episode at the second unavailable
  reading in a row (`Worker.unreadUnconfirmed`), or at the first when the
  endpoint failed. `dueChecks` repeats the first unavailable reading on the next
  cycle, so a long check interval does not hold it.
- A `configuration` check that used up its timeout (`checks.Result.TimedOut`) is
  a warning at most (`gradeConfigurationTimeout`): only a verdict says that the
  preflight refuses the next start for the configuration itself.
- A network health probe whose endpoint failed (`checks.Result.EndpointFailed`:
  refused, silent, hung up, foreign reply) stays unavailable for rules and
  guards, but a watch fires on it from the second consecutive cycle, or as its
  own window says. A fault of this host (name lookup, no route, interface, local
  file) and a condition, verdictless or `cert` check never set it.
- A busy check (`checks.Result.Busy`: the server answered it cannot serve now)
  is a failure for alerts and unknown for any rule with an operation; guards
  fail closed on it. The worker evaluates every rule with `EvalRule`, which
  decides that per rule; a plain `Eval` keeps busy unknown. A check only
  operation rules read gets its busy episode from the worker's health reporter.
  A watch withholds its actions (hook, expand, makestep, remount, drain_output) on a busy
  result. No option makes busy trigger an operation.
- Advisory evidence (`checks.Result.ActionBlocked`) is likewise unknown for a
  rule with an operation. A remediation rule that also alerts re-reads it with
  `EvalAdvisory` only to deliver that alert and record the withheld action as
  `suppressed`; nothing operates on that answer, and a busy result stays
  unknown there too. An already open remediation episode also uses that
  advisory reading to stay open, even without an attached alert: rebuilding
  `stable_for` after startup is not a recovery. It still never operates on
  advisory evidence.

## Severity

- Escalate and hold lives in `rules.WindowState` (`FiresGradedAt`): one entry
  window per severity rung, fed with "true and graded at least this level",
  reusing the owner's `for:`/`within:`. The episode severity only rises and
  resets when the episode ends; do not add a parallel ladder elsewhere.
- The grade must never change when `FiresGradedAt` fires (a property test pins
  it). The rung state, the high-water mark and the gravest level notified
  persist with the window; a recovery notification goes out at the level
  notified, not at the high-water mark.
- A rule's grade is its declared `severity:` or `Evaluator.RuleSeverity`, the
  gravest failing `failed:`/`active:` leaf outside `not:`, read from the cycle
  cache without probing.

## Evaluation order

Trace a normal service cycle in `internal/app/worker.go` (`RunCycle`).
The worker shares probe results across rules and considers remediation rules
in name order. At most one eligible remediation runs per service per cycle.
Trace both a refused and an eligible rule when changing the order. The
operation engine rechecks guards, locks and preflight before acting. Alert
rules follow remediation. Observation-only cycles skip rule evaluation.

Two kinds of state exist and must not be conflated: per-rule window history
(consecutive count or rolling matches) and per-service policy state
(`LastActionAt`, `RecentActions`, `CurrentBackoff`).

## Tests a rule change needs

```text
and/or/not truth tables and nesting
failed, active, metric comparisons and the % suffix
for and within windows; both declared is rejected
guard evaluated before remediation; guard leaf error fails closed
system-scope metric rejected in remediation
shared probe runs once per cycle
cooldown suppresses; zero or missing cooldown invalid; max_actions within window
manual action exempt from cooldown but not from guards, locks or preflight
owed start exempt from cooldown and backoff, not from max_actions; once, after proven exit
```

A required service `supervised_process` reading distinguishes a missing worker
from a live worker under a verified replaced supervisor. The latter is advisory.
Automatic restart rules share the executable's renewal slot until the holder's
checks freshly verify readiness. Keep the slot across failed operations and
configuration reloads. Contention consumes no cooldown and must leave genuine
worker absence eligible for recovery.
