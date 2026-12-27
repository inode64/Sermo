# Sermo Architecture

This document describes, with diagrams, how Sermo works end to end: the daemon
and its signals, catalog resolution, the pipeline of an operation (with
preflight, guards and locks), lock states and the monitoring cycle.

The diagrams are faithful to the code; the anchor files and functions are cited
at the end of each section to keep them in sync.

---

## 1. General architecture

A single daemon (`sermod`) loads the configuration and the catalog, builds a
**fleet** of *Workers* (one per service) and *Watches* (one per host or app
resource), and runs them in a loop. The CLI (`sermoctl`) and the Web UI talk to
the daemon over HTTP and signals; `sermoctl` also runs service operations in its
own process and shares the state store with the daemon (panic flag, monitor
state, audit events). Service actions always go through `operation.Engine`,
which coordinates locks, preflight, guards and the control target's manager
(init system, Docker or libvirt).

```mermaid
flowchart TB
  subgraph clients["Clients"]
    CLI["sermoctl (CLI)"]
    BROWSER["Browser (Web UI)"]
  end

  subgraph daemon["sermod (daemon)"]
    SIG{"Signals"}
    MON["Monitor<br/>(generates and reloads)"]
    SCH["Scheduler<br/>(loop every Interval)"]
    WEB["web.Server"]
    subgraph fleet["Fleet"]
      W["Worker (1 per service)"]
      WA["Watch (1 per resource/app)"]
    end
  end

  subgraph cfg["Config + packaged catalog"]
    CAT[("catalog/<br/>services · apps · libs · patterns")]
    USR[("/etc/sermo/<br/>sermo.yml + services")]
    RES["Resolve → Resolved.Tree"]
  end

  subgraph backends["Execution"]
    OP["operation.Engine"]
    LK["locks (oplock + scanner)"]
    SM["servicemgr (systemd/openrc)<br/>dockerctl · virt (libvirt)"]
    ST[("state store<br/>SLA · events · metrics")]
    NT["notifiers (email/slack/teams/telegram/ntfy/gotify/tty/wall)"]
  end

  CLI -- "SIGHUP (daemon reload)" --> SIG
  CLI -- "HTTP /api" --> WEB
  CLI -- "start/stop/… (own process)" --> OP
  CLI -- "panic · monitor · audit" --> ST
  BROWSER --> WEB
  WEB -- "POST /api/reload → own SIGHUP" --> SIG

  SIG -- "SIGTERM/SIGINT" --> MON
  SIG -- "SIGHUP" --> MON
  MON --> SCH --> W & WA

  CAT --> RES
  USR --> RES
  RES --> W & WA

  W --> OP
  W -- "checks + rules" --> ST
  W --> NT
  WA -- "checks" --> NT
  OP --> LK
  OP --> SM
  WEB -- "service action" --> OP
  WEB --> ST
```

> Anchors: `cmd/sermod/main.go`, `internal/app/monitor.go`,
> `internal/app/scheduler.go`, `internal/app/worker.go`, `internal/app/watch.go`.

---

## 2. Catalog resolution (services / apps / libs / patterns)

The packaged catalog (loaded from the directory compiled into the binary) and
the user config are combined in three stages: **Load** (registers every
document), **applyOSSelectors** (collapses the `os:` blocks according to the
detected OS) and **Resolve** (merges defaults + catalog + user override, expands
variables and sections). The result is a flat `Resolved.Tree` consumed by the
init manager, the checks, the rules and process discovery.

```mermaid
flowchart LR
  subgraph files["YAML files"]
    S["catalog/services/*.yml"]
    A["catalog/apps/*.yml"]
    L["catalog/libs/*.yml"]
    P["catalog/patterns/*.yml"]
    U["/etc/sermo/services/*.yml<br/>(uses: catalogservice)"]
  end

  files --> LOAD["1 · Load<br/>registries: CatalogServices/Apps/Libraries/Patterns/Services"]
  LOAD --> OSC["2 · applyOSSelectors<br/>collapseOS(${os})<br/>SERMO_OS → os-release → linux"]
  OSC --> MERGE["3 · Resolve → mergedService<br/>defaults + catalog + user override"]
  MERGE --> VARS["expansionVariables<br/>${name} ${port} ${user} ${config} ${X_binary}"]
  VARS --> EXP["expandRestartOnChange · expandAppsChain<br/>expandPidfileSugar · expandAnalyze<br/>expandServiceArtifact (socket/lockfile) · expandServiceWatches"]
  EXP --> TREE[("Resolved.Tree")]

  TREE --> SC["ServiceCandidates(tree, backend, fallback)<br/>→ init unit candidates"]
  SC --> SMc["servicemgr"]
  TREE --> CHKc["checks engine"]
  TREE --> RULc["rules engine"]
  TREE --> PROCc["process discovery"]

  A -. "service apps: [app]" .-> S
  L -. "service restart_on_change.libraries: [lib]" .-> S
  P -. "checks.*.analyze.use: [pattern]" .-> S
```

**Composition:** a *service* links *apps* with `apps: [..]` (merging their
preflight and variables), and can tie restarts to library changes or app
versions with `restart_on_change.libraries` / `restart_on_change.apps`;
*patterns* are referenced in `checks.*.analyze.use: [..]` to parse check output.

**OS selectors:** `collapseOS` resolves `os: { ubuntu: {...}, debian: {...},
default: {...} }` at any depth. Example: on Ubuntu, the systemd unit for `dhcpd`
is rewritten to `isc-dhcp-server`. The OS is detected from `SERMO_OS` → `ID=` in
`/etc/os-release` (then `/usr/lib/os-release`) → `linux`.

> Anchors: `internal/config/loader.go`, `internal/config/osselect.go`
> (`applyOSSelectors`/`collapseOS`), `internal/config/resolve.go`
> (`Resolve`/`mergedService`), `internal/config/model.go` (`ServiceCandidates`,
> `CategoryService`/`CategoryApp`/`CategoryLibrary`/`CategoryPatterns`).

---

## 3. The pipeline of an operation (preflight · guard · locks)

Every action on a service (`start`/`stop`/`restart`/`reload`/`resume`, plus the
manual-only `pause` and `repair`) enters through `Engine.Do` and is orchestrated
by `Engine.run`. The order is strict: the **operation lock** is acquired
(serializes per service), the **named locks** are checked (external work in
progress), then the engine runs the preflight required by the action, checks
guards, performs the operation and runs any required postflight. On any exit
path the engine emits the operation result. Stop and pause skip preflight and
postflight.

```mermaid
flowchart TD
  REQ["Action: start / stop / restart / reload / resume / pause / repair<br/>(sermoctl, Web UI or worker remediation → prepared service runtime)"] --> DO["Engine.Do → Engine.run(plan)"]
  DO --> CE{"ConfigError?"}
  CE -- "yes" --> RF1["ResultFailed"]
  CE -- "no" --> L1["Acquire service lock and configured operation group"]
  L1 -- "held (active)" --> B1["ResultBlocked<br/>operation in progress"]
  L1 -- "acquired" --> IR{"Check running state if --if-running is set"}
  IR -- "confirmed not running" --> SK["ResultSkipped"]
  IR -- "status or discovery error" --> RF2
  IR -- "running or unconditional" --> L2["Named runtime locks (scanner)"]
  SK --> EMIT
  L2 -- "active lock present" --> B2["ResultBlocked<br/>blocked by active runtime lock"]
  L2 -- "scan error" --> RF2
  L2 -- "free" --> PF{"Preflight<br/>(only start/restart/reload/resume/repair)"}
  PF -- "required check fails" --> RPF["ResultPreflightFailed<br/>(does not touch the service)"]
  PF -- "passed, optional failure or skipped" --> GD{"Evaluate applicable guard rules"}
  GD -- "blocks" --> B3["ResultBlocked: «message»<br/>(guard = rule name)"]
  GD -- "cannot evaluate" --> RF2["ResultFailed"]
  GD -- "passes" --> ACT["Run the operation plan<br/>Repair stale state and call the backend as the action requires"]
  ACT -- "error" --> RF2
  ACT -- "residuals remain" --> ROR["ResultOrphanProcesses"]
  ACT -- "stop or pause verified" --> OK
  ACT -- "requires postflight" --> POST{"Postflight"}
  POST -- "fails" --> RPOST["ResultPostflightFailed"]
  POST -- "ok" --> OK["ResultOK"]

  B1 --> EMIT
  B2 --> EMIT
  B3 --> EMIT
  RF1 --> EMIT
  RF2 --> EMIT
  ROR --> EMIT
  RPF --> EMIT
  RPOST --> EMIT
  OK --> EMIT["defer Emit(result)<br/>action / suppressed / error<br/>→ event + log + notification"]
```

- **Operation lock** (`oplock`): serializes start/stop/restart of the same
  service; if it is held by another active operation, it returns `ResultBlocked`.
- **Named locks**: represent external work (e.g. a backup that took a named
  lock). While they are **active** they block the service's actions.
- **Preflight**: checks that must pass *before* touching the service (e.g.
  `dhcpd` validates its config with `preflight: { config: { type: command, ... } }`).
  A required failure aborts the action. An optional failure is a warning.
- **Guard**: `type: guard` rules with `blocks: [restart, start]` and an
  `if: { failed: { check: X } }` condition. They are evaluated **at that moment**
  (not over a window): each check a guard references runs fresh, at most once
  per evaluation, and a check that cannot be observed fails the operation
  instead of letting it through. A guard on `stop` or `start` also covers the
  actions that perform them (`restart`; `pause` for `stop`, `repair` for
  `start`). Guards run in name order; the first one that fires blocks with its
  `message`, and the result's `guard` field names it.

> Anchors: `internal/operation/engine.go` (`Do`/`run`),
> `internal/operation/build.go` (`sectionRunner`, `guardClosure`),
> `internal/rules/eval.go` (`Guard`/`Evaluator.Eval`),
> `internal/rules/model.go` (`guardedBy`).

---

## 4. Lock states (`classify`)

`classify` decides a lock's state in a fixed order: first expiry (TTL), then
owner liveness and finally PID-reuse detection. Reuse counts only when the
owner is alive and both start ticks (field 22 of `/proc/<pid>/stat`) are known,
non-zero and different. A missing owner PID, or a live owner whose start time
was not recorded or cannot be read, stays **active** until the TTL elapses.
Only **active** locks block actions; **expired**/**stale** ones are
reclaimable.

```mermaid
flowchart TD
  C["classify(lock, now, ProcessProber)"] --> Q1{"now ≥ expires_at?"}
  Q1 -- "yes" --> EXP["StateExpired<br/>(TTL elapsed · reclaimable)"]
  Q1 -- "no" --> Q2{"owner_pid > 0?"}
  Q2 -- "no" --> ACTV["StateActive<br/>(blocks actions)"]
  Q2 -- "yes" --> Q3{"Alive(pid)?<br/>(syscall.Kill(pid, 0))"}
  Q3 -- "no" --> STD["StateStale: dead owner"]
  Q3 -- "yes" --> Q4{"both start ticks known,<br/>non-zero and different?"}
  Q4 -- "yes" --> STR["StateStale: pid reuse"]
  Q4 -- "no: equal, zero or unreadable" --> ACTV

  ACTV -. "ReleaseInactive → rejected" .-> KEEP["kept"]
  EXP -. "reclaimStale → deletes" .-> GONE["released"]
  STD -. "reclaimStale → deletes" .-> GONE
  STR -. "reclaimStale → deletes" .-> GONE
```

**Lock types:** `OperationLocker` (in `<RuntimeDir>/ops/`, serializes actions),
`NamedLocker` (in `<RuntimeDir>/locks/`, `Hold`/`Pin`/`Release`/`ReleaseInactive`
for external work) and `Scanner` (reads and classifies locks for the UI and the
engine). The `ProcessProber` (interface `Alive`/`StartTicks`) abstracts access
to `/proc` to detect dead owners and PID reuse.

> Anchors: `internal/locks/lock.go` (`classify`, `ProcessProber`),
> `internal/locks/oplock.go`, `named.go`, `scanner.go`, `proc.go`.

---

## 5. Signals and lifecycle

Startup loads config, detects the init manager, opens the state store (converting
once the history an earlier release stored), builds the fleet, writes the pidfile,
brings up the web server and enters the `Scheduler` loop. **SIGHUP** (sent by
`sermoctl daemon reload` or the `POST /api/reload`
endpoint) triggers a reload without stopping the daemon: it reopens the
`engine.access|events|diagnostics` export logs (following a logrotate rename),
then validates the new config, captures the in-flight state, rebuilds the fleet
and restores it. SIGHUP is claimed before startup work begins, so one received
while the fleet is still being built is applied once the loop runs.
**SIGTERM/SIGINT** cancel the context for an orderly shutdown.

```mermaid
flowchart TD
  subgraph boot["Startup (main.run)"]
    A1["Load + Validate config"] --> A2["Detect servicemgr"]
    A2 --> A3["Instance lock (anti-duplicate)"]
    A3 --> A4["Open state store"]
    A4 --> A5["Build notifiers"]
    A5 --> A6["BuildWorkers / BuildWatches<br/>/ BuildArtifactWatches"]
    A6 --> A7["Write pidfile<br/>/run/sermo/sermod.pid"]
    A7 --> A8["web.Server (goroutine)"]
    A8 --> A9["Monitor.Run → Scheduler"]
  end

  A9 --> LOOP["Scheduler: stagger + runCycler<br/>each Worker/Watch in its goroutine, at its own interval<br/>(default engine.interval)"]

  SH["SIGHUP<br/>(sermoctl daemon reload / POST /api/reload)"] --> RELOAD["Monitor.Reload:<br/>validate new config → stop generation →<br/>capture state → rebuild → restore state → new generation"]
  RELOAD --> LOOP

  STERM["SIGTERM / SIGINT"] --> SHUT["cancel ctx → drain workers/watches<br/>→ remove pidfile → close store"]
```

> Anchors: `cmd/sermod/main.go` (startup, signal handlers),
> `internal/app/monitor.go` (`Reload`), `internal/app/scheduler.go` (`Run`,
> `runCycler`).

---

## 6. A Worker's cycle (per service)

On a normal cycle, each worker runs its checks, publishes service state for the
Web UI and records SLA. It updates remediation rule windows and runs at most
one eligible action in rule-name order, subject to guards and policy. It then
evaluates alert rules.

A paused service is skipped. So is a cycle that arrives while an operation on
that service is still running; if startup settling was still open, that skip
marks the service observed, so the operation does not hold readiness. The
first cycle after startup, the first cycle of a service a reload added, the
cycle that replaces a first cycle a reload cancelled, and the first cycle
after an operation are observation-only when they run checks:
they publish those readings, run no rules and record no SLA sample. If the
init backend answers with a verdict other than `active` or `unknown`, that
observation ends on the status probe: no checks run, nothing is published and
no rules run, so a stopped service leaves `starting` without blocking
readiness. An unanswered status query is not that verdict, and the
observation-only cycle still runs its checks. See
[Readiness](configuration.md#readiness-readyz).

```mermaid
flowchart LR
  RC["Worker.RunCycle"] --> P{"paused or<br/>operation still running?"}
  P -- "yes" --> SKIP["skip"]
  P -- "no" --> INACT{"startup, reload or<br/>post-operation, and backend<br/>verdict other than active/unknown?"}
  INACT -- "yes" --> MARK["mark observed<br/>no checks, no publish, no rules"]
  INACT -- "no" --> SAMP["Sample metrics"]
  SAMP --> RUN["Run checks + applyGates"]
  RUN --> PUB["Publish to Web<br/>SLA only when not observation-only"]
  PUB --> OBS{"observation-only?"}
  OBS -- "yes" --> DONE["mark observed<br/>no rules"]
  OBS -- "no" --> HC["check health-change events"]
  HC --> REM["runRemediation:<br/>update windows → Guard? → Policy.Allow? → dry run / panic? → Operate/Cascade"]
  REM --> AL["runAlerts → notifications"]
  AL --> PS["publish rule windows → PersistState"]
```

The same guard mechanism (`rules.Guard`) that protects the operation pipeline
applies here before remediating. The `checks` feed the health-checks, the
preflight/postflight and the rule conditions all at once; the notifiers are
pluggable (email/slack/teams/telegram/ntfy/gotify/tty/wall). Every check — service
checks, watches, inline rule probes and operation preflight/postflight — waits
for a slot in the daemon's shared check limiter (`engine.max_parallel_checks`),
and its timeout starts only once it has the slot; see
[configuration](configuration.md#engine-settings).

> Anchors: `internal/app/worker.go` (`RunCycle`, `prepareCycle`,
> `runRemediation`, `runAlerts`), `internal/rules/eval.go` (`Guard`),
> `internal/checks/limiter.go` (`Limiter`).
