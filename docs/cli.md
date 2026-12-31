# CLI

`sermoctl` is the operator and scripting interface. Run it with no arguments
or `--help` for the command index, and use `sermoctl help COMMAND` or
`sermoctl COMMAND --help` for focused usage, flags and examples.

## Root flags

```text
--config /etc/sermo/sermo.yml
--backend auto|systemd|openrc
--json
--quiet / -q
--timeout duration
--version / -V
--help / -h
```

Global flags may be placed before or after the command. Command-specific flags
are shown by `sermoctl help COMMAND`; one that the command or its subcommand
does not take, such as `sermoctl panic on --for 1h` or `sermoctl lock release
mysql --ttl 1h`, is a usage error (exit `64`), and so is a flag with an empty
value (`--config ""`).

## Permissions

`status`, `services`, `apps` and `config validate` can run without root.
What you can inspect depends on the files and backends your account can access.

- `sermoctl status nginx` can query the init unit directly. If the config
  [cannot be loaded](#exit-codes), use the unit name because Sermo cannot
  resolve a configured alias.
- `services`, `apps` and `config validate` need readable configuration.
  `apps` and `services catalog` can run version commands from the catalog.
- `status` and `services` use the daemon's view when available. Local queries
  need access to the service backend. If the state store is unreadable, local
  results can omit a monitoring pause. `status` can also miss a notification mute.
- `locks`, `sla`, `notifier list` and `panic status` need access to the runtime
  or state directory. The packaged defaults, `/run/sermo` and `/var/lib/sermo`,
  belong to root with mode `0700`.

## Shell completion

`make install` puts a bash completion script in
`/usr/share/bash-completion/completions`, which the `bash-completion` package
loads by itself. Without that package, or with a binary copied by hand, load it
from `~/.bashrc`:

```bash
source <(sermoctl completion bash)
```

It completes commands, subcommands, flags and some of their values, and the
names of services, watches, mounts, notifiers and operator buttons. The names
come from the configuration, `--config` included, so an account that cannot
read it, such as the one that types `sudo sermoctl …`, completes only the rest.

## Timeouts

Without an explicit `--timeout`, live service queries (`status` and
`is-active`) and `metrics` use the default engine check budget of `10s`.
Service operations, `preflight` and `watch pause|resume` use
`engine.operation_timeout` (default `90s`). As in the daemon and web UI, a
service's `stop_policy` can raise the operation budget, as can the systemd
unit's `TimeoutStopSec=` for a stop or restart.

The CLI adds five seconds to each budget below for the daemon to reply.

| Request | Budget before the reply |
| --- | --- |
| `watch probe` | Check `timeout` or `engine.default_timeout` per reading |
| `button` | Button `timeout` or `engine.operation_timeout` |
| `sessions kill`, `sessions close`, `sessions close-empty` | `engine.operation_timeout` |
| `watch expand`, `watch replication-start`, `mount alert` | `engine.operation_timeout` |
| `apps refresh`, `libs refresh`, `watch refresh` | `engine.operation_timeout` |

A manual `diskio` probe takes two readings with a two-second pause between
them. With a check timeout of `30s`, `watch probe` waits up to `67s` for
`diskio` and `35s` for `hdparm`. An explicit `--timeout` sets the limit
for the whole request, including the reply.

Other requests to the daemon keep a 10-second web client bound unless the
command has a deadline. `notifier test` uses
`engine.default_timeout` (default `10s`), like the Web UI's test button.
`services` gives its configured-service listing (and a `--notify` send) 30
seconds each, and `state compact` 90 seconds. A daemon that has not answered
`services` in half of the listing's time is left out, and the rest goes to
probing the services locally. Other short probe commands keep
their 2-second CLI budget.
`--timeout` must be a positive duration; `0` or a negative value is a usage
error (exit `64`).
For `status`, `is-active` and `preflight`, an explicit `--timeout` bounds the
whole command, not each of its queries.
For service operations, an explicit `--timeout` bounds backend preparation and
every operation phase after configuration and audit-store initialization.
Stop-policy budgets cannot extend this deadline; expiration prevents subsequent
lifecycle steps. Recording the outcome retains its separate storage timeout.

## sermod daemon flags

`sermod` is the long-running monitoring daemon. Packaged units normally start it
with the standard config path:

```bash
sermod run --config /etc/sermo/sermo.yml
```

Manual runs support these flags:

```text
sermod run [--config PATH] [--verbose|-v]
sermod version
sermod --version | -V
```

- `--config PATH` loads the global config file. The default is
  `/etc/sermo/sermo.yml`. A relative path is resolved against the current
  directory when the command starts. Use the same path with
  `sermoctl --config` when validating or reloading a non-standard tree.
- `--verbose` / `-v` enables debug logging, including config load details,
  backend detection and monitor-target counts.

Use `sermoctl daemon reload` to ask a running daemon to re-read the config file
it was started with. It signals only the `sermod` installed alongside this
`sermoctl` (its sibling binary or `../sbin/sermod`, symlinks resolved) running as
the caller's own user, or under any account when the caller is root; a process
merely named `sermod` is refused with the reason, and a daemon whose binary a package upgrade replaced must be restarted
instead.

## Command surface

```bash
sermoctl help [COMMAND]
sermoctl backend
sermoctl version
sermoctl completion bash               # see Shell completion
sermoctl status SERVICE
sermoctl is-active SERVICE
sermoctl watch status WATCH
sermoctl watch monitor WATCH
sermoctl watch unmonitor WATCH
sermoctl watch mute WATCH [--for DURATION]
sermoctl watch unmute WATCH
sermoctl watch silence WATCH
sermoctl watch probe WATCH
sermoctl watch refresh [WATCH...]      # run an extra cycle of every enabled watch, or of the named ones, now
sermoctl watch kill UNOWNED_WATCH PID [--escalate]
sermoctl watch pause RAID_WATCH --confirm MD_ARRAY
sermoctl watch resume RAID_WATCH
sermoctl watch expand STORAGE_WATCH [--by SIZE]     # grow its LVM volume now (see Dashboard controls)
sermoctl watch replication-start REPLICATION_WATCH
sermoctl start SERVICE [--no-cascade]
sermoctl stop SERVICE [--no-cascade] [--if-running]
sermoctl restart SERVICE [--no-cascade] [--if-running]
sermoctl pause SERVICE                  # libvirt VM (suspend) or Docker container only
sermoctl resume SERVICE
sermoctl reload SERVICE [--if-running]
sermoctl repair SERVICE                 # manual-only: clear a proven-stale pidfile, then a guarded start

sermoctl mount TARGET                 # TARGET is a configured mount name or absolute path
sermoctl umount TARGET [--force] [--lazy] [--kill-blockers]
sermoctl mount status TARGET
sermoctl mount list
sermoctl mount alert TARGET           # TTY alert to logged-in users keeping a configured mount busy

sermoctl preflight SERVICE
sermoctl processes SERVICE
sermoctl sessions [list] [SERVICE]     # SSH, tmux/screen, SMB and running database statements
sermoctl sessions kill SERVICE WATCH ID [--connection]   # cancel one listed statement (or close its connection)
sermoctl sessions close SERVICE ssh PID                   # close one listed session (see Sessions)
sermoctl sessions close SERVICE smb CHECK PID
sermoctl sessions close SERVICE terminal CHECK NAME
sermoctl sessions close-empty SERVICE CHECK
sermoctl button SERVICE BUTTON         # run one configured operator button
sermoctl locks SERVICE
sermoctl monitor SERVICE
sermoctl unmonitor SERVICE
sermoctl mute SERVICE [--for DURATION]  # withhold notifications for 1m-24h (default 1h); see Notification mute
sermoctl unmute SERVICE

sermoctl panic on|off|status          # daemon-wide emergency switch (see Panic mode)

sermoctl config validate

sermoctl web hash-password [--stdin|--generate] [--hash bcrypt|sha256] [--cost N] [--name LABEL]
                                       # print one credential line for web.password_file
sermoctl web page                      # print the dashboard, for a program that shows it

sermoctl daemon reload                 # reload sermod config, not services
sermoctl notifier list                 # configured notifiers: type and enabled, disabled or muted
sermoctl notifier test NAME            # send an explicit test message through one notifier
sermoctl notifier mute NAME [--for DURATION]   # withhold everything from one notifier; see Notification mute
sermoctl notifier unmute NAME

sermoctl services [--notify NAME[,NAME]|all]                         # configured services (init, docker, VMs)
sermoctl services libraries [SERVICE...] [--json]                      # inspect mapped libraries on the host
sermoctl services catalog [all] [--long] [--notify NAME[,NAME]|all]   # catalog inventory
sermoctl apps [all] [--long]                                          # catalog apps (see Catalog inventory)
sermoctl apps refresh                                                 # make sermod re-inspect every installed app now
sermoctl libs [all] [--long]
sermoctl libs refresh
sermoctl patterns [catalog]                                           # pattern sets in use (catalog: all)

sermoctl sla [TARGET]                   # availability windows for every service and availability watch, or one
sermoctl sla --series TARGET [--since DURATION]   # stored series; --since default 24h
                                        # --since needs --series and a positive duration

sermoctl metrics                        # the daemon's view as Prometheus text (see Metrics)

sermoctl events [SERVICE] [--limit N]   # list recent events (global or for SERVICE), with outcome and severity
                                        # the newest 50, or N up to 1000
sermoctl events clear [--before TIME]   # omit TIME to clear all; TIME may be non-future RFC3339 or positive duration
                                        # only events strictly before the timestamp are removed
                                        # an empty or repeated --before is rejected
sermoctl activity clear [--before TIME] # clears the same log shown in Events
                                        # both clears reject --since, --limit and --for

sermoctl state compact [--before TIME]  # consolidates and prunes stored history, then vacuums the state database
                                        # omit TIME for the configured retention; TIME additionally drops older history (non-future RFC3339 or positive duration)
                                        # like `sla`, refused until sermod has converted the history of an earlier release (it does when it starts)

sermoctl lock SERVICE [--name NAME] --reason REASON --ttl DURATION -- COMMAND...
sermoctl lock acquire SERVICE [--name NAME] --reason REASON --ttl DURATION
sermoctl lock release SERVICE [--name NAME] [--inactive]

sermoctl wizard
sermoctl wizard service|docker|vm|mount|volume|net|uplink
sermoctl wizard docker --json          # read-only discovery and validated Compose recovery references

sermoctl mcp [--sudo] [--client NAME]  # serve sermoctl to an MCP client on stdio (see docs/mcp.md)
sermoctl mcp-helper [--client NAME]    # one MCP request as root; what `mcp --sudo` runs through sudo
```

The `sermoctl events` table names outcomes in **EVENT**, such as `Recovered`,
`Restart completed`, `Restart blocked` or `Restart failed`. A recovery's
**SEVERITY** cell is `-`; its message carries **Previous incident severity**
and identifies a cleared rule through **RULE**. The rule name and outcome
remain complete, so similarly named rules and long action names stay distinct.
The JSON output retains the original event kind, severity, status and message.

`sermoctl events clear` and `sermoctl activity clear` use the same daemon
endpoint and require administrator access. With `--json`, a successful clear
prints the number of deleted events, for example `{"pruned":0}` when none
matched. If the daemon's confirmation is missing or invalid, the command
exits `2`. Inspect `sermoctl events` before retrying because the daemon may
already have applied the request.

`sermoctl state compact` opens the configured SQLite database directly. It
applies the configured retentions first, even with `--before`. See
[history maintenance](configuration.md#diagnostics) for cutoff examples.
With `--json`, `pruned` is the sum of `archives` and `events`. The CLI
includes both counts even when zero. On an empty database with no explicit
cutoff, a successful run prints

```json
{"archives":0,"before":"","events":0,"pruned":0,"rolled":0,"vacuum":true}
```

## Availability

`sermoctl sla` divides successful cycles by observed cycles. With no observations
the table shows `n/a` and the JSON field `ratio` is `null`. Gaps in monitoring
contribute no downtime.

`sermoctl sla --series TARGET` reads stored observations from SQLite. A live
dashboard can include samples from the current minute before the CLI sees
them. The first line of a nonempty table gives the
[time per row](configuration.md#stored-history-resolution). The JSON field
`since` gives the requested lookback for the whole series.

The `AFFECTED_MIN` column (`down_buckets` in JSON) counts distinct UTC minutes
with at least one failure. If two of four cycles fail in the same minute,
availability is 50% and the affected minute count is 1. This count cannot
tell you how many seconds the service was down.

A target is a configured service **or** a host watch whose check asserts
availability — `tcp`, `ports`, `http`, `route`, the `state` metric of `net` and
`icmp`, and the endpoint form of `cert`. Those are the checks whose failing half
is genuinely something not answering; a `cert` check reading a file on disk is a
certificate nearing expiry, which is a condition, not a host being unreachable. A condition watch keeps no series: a filesystem crossing 90% used
is a threshold being met, not an outage, and reporting it as availability would
give a percentage that reads like uptime while meaning something else. A check's
[`sla:`](rules.md#opting-a-watch-into-availability-sla) boolean overrides this
default in either direction. The same
exclusions the services already apply carry over — a verdictless watch
(`reports: state`) is a sensor and an advisory (`severity: warning`) is a thing
to look at, so neither is downtime. A name is resolved as a service first, so an
existing service name never changes meaning.

Examples:

```bash
sermoctl sla
sermoctl sla nginx
sermoctl sla --series nginx --since 24h
sermoctl --json sla --series nginx --since 1h
```

## Notification mute

A notification mute withholds one service's or one watch's notifications for a
while, for a maintenance window on that service, say, without stopping
monitoring. Checks, rules, hooks and automatic remediation keep running; only
delivery stops, and each withheld delivery is logged as a `notify-suppressed`
event that names the notifier. A service's watches follow its mute.

A notifier can be muted too, for the whole host: nothing the daemon monitors
reaches that one channel, whichever service or watch reports, while the other
notifiers keep receiving. Use it when a chat or a mailbox must stay quiet for
a while and the rest of the on-call routing must not.

```bash
sermoctl mute mysql-main --for 4h                    # 1m to 24h; 1h when --for is omitted
sermoctl watch mute mail-queue:deferred-backlog --for 30m
sermoctl status mysql-main                           # shows "notifications muted until ..."
sermoctl unmute mysql-main                           # end it early

sermoctl notifier mute ops-telegram --for 4h         # one channel, every service and watch
sermoctl notifier list                               # shows "muted until ..." per notifier
sermoctl notifier unmute ops-telegram
```

Every mute ends on its own, so a forgotten one cannot hide the next outage;
muting again replaces the end, shorter or longer. The mute is persisted in
`engine.state`, survives daemon restarts and works without the web UI; the
daemon reads it on every notification. What opens or recovers during the mute
is never sent later, as in panic mode: a recovery of an alert nobody received
would announce an incident nobody opened. A reminder of an incident announced
before the mute waits until it ends, and so does an event that was already in
the summary queue. A service watch muted through its service cannot be unmuted
on its own; unmute the service.

A muted notifier still delivers what an operator sends on purpose:
`sermoctl notifier test`, the web UI test button and
`sermoctl services --notify`. One case differs from a service's or watch's
mute: a rule's `notify` and a watch's `then.notify` remember who heard an
alert by severity, not by notifier, so a notifier muted when an alert opened
can receive its recovery if that comes after the mute ended. `event_notify`
keeps one record per notifier and never does.

In the web UI the speaker button on each service, watch and notifier row
mutes it and asks for 15 minutes, 1 hour, 4 hours or 24 hours; pressed, its
tooltip says until when, and a click unmutes it.

## Panic mode

Panic mode is a daemon-wide emergency switch for maintenance windows, attacks,
denial-of-service, system malfunction or overload. While it is on, the daemon
keeps running its checks (so status stays visible) but **suspends all hooks,
alert notifications and automatic remediation**. Manual operations (`start`,
`stop`, `restart`, `reload`, `pause`, `resume`, `repair`) stay available, so you can drive services
by hand without the daemon fighting you.

```bash
sermoctl panic on        # suspend hooks, alerts and automatic remediation
sermoctl panic status    # show the current state (default when no argument)
sermoctl panic off       # resume normal operation
```

The flag is persisted in the state database (`engine.state`), so it survives
daemon restarts until you turn it off, and the CLI works without the web UI
enabled. The running daemon picks up a change within ~1 second. While active,
the daemon status reported by `/readyz` and the web header shows **`panic
mode`**. In the web UI the same toggle is the red **panic mode** button in the
top bar's menu; it asks for confirmation in both directions so it is not
triggered by accident. The CLI applies the change immediately without a prompt.

If the initial state read fails after daemon startup, automatic side effects
stay suspended until a successful read establishes the panic flag. Checks and
manual operations remain available. Later read failures retain the last
successfully read value. Failed reads are retried after the same one-second
cache interval, measured from the end of the previous read.

## Service target resolution

For a configured service, `sermoctl status`, `is-active` and service operations
resolve the same control target that `sermod` and the web UI use. When `sermod`
is running with `web` enabled, `sermoctl status` prefers the daemon's computed
state (including `starting` during startup settling); if the web API is
unreachable it falls back to the init backend plus local monitor metadata, as
before. Service states are: `disabled`, `stopped`, `started` (backend active but
not monitored), `paused` (an unmonitored VM or container the backend reports
frozen, as a manual `pause` leaves it), `starting` (startup/operation settling),
`active` (active and monitored with a trusted service process confirmed, while
the remaining indicators are still being collected), `collecting` (active
and monitored, but graphs/indicators are not complete yet), `warning` (active
with an advisory problem such as an invalid application configuration, an
unattributed process tree, or an init unit failed while an exact process and its
functional checks remain healthy), `restart_required`, `restart_waiting` and
`maintenance_pending` (active and observed but running files that were replaced
on disk: a restart that needs attention, one that a guard holds, and one that
the configuration leaves to you; see [services waiting for a
restart](configuration.md#services-waiting-for-a-restart)), `monitored` (active,
monitored and observability-ready) and `failed`. Without the daemon view, a
configured active monitored service falls back to `collecting`; an active
service that is not known to be monitored falls back to `started`.

For the last warning case, `status` remains `failed` in the API: operations
still follow the init backend and retain their normal locks, guards and
preflight gates. The warning only prevents a working workload from being
presented as an application outage.

`sermoctl status SERVICE` exposes these states directly,
and with the daemon view it says why: a `reason:` line carries the state's
cause (`stale_binary`, `stale_libraries`, …) and one line per check that does
not pass names it with its message, `optional check …` for an optional one, as
an operation's event words it. For a pending restart it adds `restart pending
since:` and, while a guard holds it, `restart held by:`. With `--json` they are
`state_reason`, `failing_checks`, `restart_pending_since` and `restart_held_by`.
A slower check keeps its last failure between runs while
the daemon considers the result current. A sensor that passes no verdict (`reports: state` or
`value`) is never listed.
For a configuration warning, `sermoctl preflight SERVICE` reruns the same
bounded `preflight.config` command and prints its current output.

A backend status of `unknown` is not a verdict of "down" — a transitional
systemd state such as `activating`/`deactivating`, an init script that replaces
`status` with its own report, or a query that timed out can read unknown while
the service runs normally — so it never yields `failed` on its own. The service's
own checks decide instead: a failing required check still reads
`failed`, and healthy checks read `active` or `collecting` rather than
`monitored`, because a backend that would not answer cannot underwrite the
full-observability claim.

Each manual service operation persists exactly one result in the shared event
feed, so `sermoctl events` and the Web UI show the same action outcome. Sermoctl
does not start an operation when the state database cannot be opened for that
audit record.

`sermoctl is-active` uses the backend for its exit code and plain-text output.
With `--json`, it reports the backend verdict in `status` and the same
display `state` as `sermoctl status`. During startup, for example, the daemon
can report `"state":"starting"` while the backend still reports
`"status":"inactive"`. The command exits **1** until the backend reports active.

The same preference applies to the STATUS column of `sermoctl apps` for
installed applications monitored by the daemon, except that an application the
daemon reports only as `failed` keeps the `error: ...` reason the command found.
Catalog apps whose binary is not installed are omitted from `sermoctl apps` and
do not participate in startup settling.

Only the daemon observes watches, so `sermoctl watch status WATCH` reports the
daemon's computed state. `WATCH` must be a configured watch (a host watch or
`"<service>:<watch>"`); an unknown name is an error. When `sermod` is stopped or
its web API does not answer (web disabled, token rejected), the command prints
`state=unknown` (also in `--json`), warns on stderr and exits `2`, so a
monitoring script never reads an unobserved watch as healthy.

When the daemon has current watch readings, `sermoctl watch status WATCH` also
prints them (including RAID operation and rebuild percentage) and the
last-check and next-check timestamps; `--json` exposes the same readings in a
`readings` array, and the timestamps as `last_checked_at` and `next_check_at`.
A numeric reading there also carries `number`, its value in the reading's own
unit (bytes, seconds, percent, a count), beside the formatted `value`; scripts
compare that instead of parsing `1.2 GiB`.

`sermoctl watch monitor|unmonitor WATCH` pauses or resumes a single watch,
persisted under `engine.state` and read live by the daemon. `WATCH` is a host
watch name or a service-embedded watch `"<service>:<watch>"`. A service watch
keeps its own pause: `unmonitor` on the service also suspends its watches, and
`monitor` on the service does not resume one paused on its own.
A service watch keeps that name only when it is a `process_policy`,
`unowned_processes` or `db_queries` watch, or its `then` runs no rule action (a
hook, say). Resolution turns every other one (its `port` probe, its `service`
state) into a check of the service, which follows the service's own
`monitor`/`unmonitor`; every `watch` subcommand names such a check as one
instead of reporting a typo. Repeating either command after that state is already effective is
a successful no-op and preserves the original monitor source and change time.

`sermoctl watch silence WATCH` acknowledges the watch's current alarm through
sermod's authenticated web API. It silences notifications until a confirmed
state change; sampling and configured actions continue. The acknowledgement
survives daemon restarts and unchanged configuration reloads. A stale request
is refused, so it cannot silence a newer incident. `watch status` shows the
silenced alarm alongside the actual health; `--json` includes its `alarm`
record. See [watch alarm control](configuration.md#silencing-a-watch-alarm).

`sermoctl watch kill UNOWNED_WATCH PID` is the dashboard's per-row kill of an
[`unowned_processes`](configuration.md#unowned_processes--processes-no-unit-or-package-accounts-for)
watch from the command line. It looks the PID up in the daemon's listing and
sends only that displayed incarnation (PID and start time) to the daemon, which
re-reads the process, requires it to be still listed with a verified identity
(an exact executable, or one replaced or removed on disk by its kernel-held
file) and sends SIGTERM through the same kill gate; `--escalate` adds SIGKILL
after the grace period. A row the daemon marks not killable is refused with its
`kill_reason`, a refusal by the daemon exits `75`, and a dry-run watch reports
the signal it would send.

```sh
sermoctl watch kill watch-unowned-processes 6593
sermoctl --json watch kill watch-unowned-processes 6593 --escalate
```

`sermoctl watch probe WATCH` asks the running daemon to run one fresh sample for
a host `diskio`, `hdparm`, `lvm`, `raid`, `smart`, `storcli` or `ssacli` watch
and prints the resulting readings when available (for hardware RAID this
includes one reading per controller, cache, virtual volume and physical drive,
with identity/capacity, controller RAM, controller SMART and rebuild progress
where reported). Every probe except `smart` is read-only. A `smart` probe starts the
device's short SMART self-test with `smartctl --test=short DEVICE`; success means
the device accepted the test, not that it has passed it. Normal scheduled SMART
checks remain read-only health/attribute reads. The command records a `probe`
event and last-check time, but does not run rules, notifications or remediation.
Its status line names the result's [severity](rules.md#severity-severity):
`OK`, or `DEBUG`, `INFO`, `WARN`, `FAIL` (error) or `CRIT` for a failing sample.
The command exits `1` for a failed sample, including a graded result returned
with HTTP `409`. It exits `2` if it cannot reach the daemon.

A RAID watch with `raid_control.pause_resume: true` and an explicit `check.array` also
supports `watch pause` and `watch resume`.
Pausing requires `--confirm MD_ARRAY` in addition to naming the watch; both
actions re-check the array, use an exclusive runtime operation lock and verify
the resulting kernel state. Pause freezes the array (`sync_action` `frozen`);
resume accepts any currently frozen configured array, including one frozen
outside Sermo.

The daemon records both `probe/running` when a manual sample starts and its
`probe/ok` or `probe/failed` completion event with the elapsed time. A SMART
self-test remains `testing` in `watch status` until the device reports it has
ended. RAID/LVM device work is also reported as `testing`, `recovering`,
`rebuilding`, `repairing`, `moving` or `merging`, including the reported
percentage where available; those states describe work, not health, so a watch
whose check fails stays `failed` or `warning` meanwhile. Only one
manual sample for a watch may run at once; `sermoctl watch probe` waits for that
same daemon task and reports an already-running sample instead of starting a
second disk, LVM, RAID or SMART command.

`sermoctl watch refresh [WATCH...]` asks the running daemon to run an extra
cycle of every enabled watch now, or only of the named ones (a host watch or
`"<service>:<watch>"`), and waits for those cycles; each watch keeps its
schedule, so a check due in two hours still runs in two hours. Unlike `probe`
it is not a separate sample: it is the watch's own cycle, so it updates the
watch's state, fires or recovers it and runs its notifications, hook and
`then` actions as a scheduled cycle would — see [safety](safety.md#scheduler-and-concurrency) for what that means
for windows and actions. A watch whose monitoring is paused is skipped, and a
named watch is reported as not scheduled while it has no running cycle: during
`engine.startup_delay`, or when it belongs to a service whose unit the daemon
could not resolve.

`sermoctl apps refresh` and `sermoctl libs refresh` do the same for the watches
behind those listings: every installed application or library is inspected now,
besides its `engine.artifact_interval` schedule, and the next Web UI listing is
rebuilt from those cycles. The `apps` and `libs` listings already inspect the host
themselves; the refresh brings the daemon's state, events, `changed:` samples
and dashboard up to date, for example right after a package upgrade. Each
refresh prints `OK` and the daemon's outcome; when a watch was not refreshed by
`engine.operation_timeout`, no watch is scheduled yet, or a named watch has no
running cycle, it prints `FAIL` with that outcome and exits `1`.

Sermo reads the service's `service:` candidates, picks the first unit known by
the active backend, and normalizes systemd names with `.service` when needed.

If the backend probe cannot surface a configured init unit but the service still
has a usable configured seed, Sermo falls back to that unit and prints a warning,
matching the daemon/web behavior used for historic init-service setups. There is
no fallback for invalid `control:` targets or a per-backend `service:` map with
no candidate for the active backend; those are configuration errors.

## Configured services

`sermoctl services` lists every service configured under `paths.services`,
whatever its control backend: init units, Docker containers
(`control: {type: docker}`) and libvirt VMs or networks
(`control: {type: libvirt|libvirt-network}`). Disabled services are listed as
`disabled`.

```text
SERVICE      TYPE     STATE      MONITORED
nginx-main   systemd  monitored  yes
web-ctr      docker   paused     no
vm-web01     libvirt  disabled   no
```

`TYPE` is the control backend. When `sermod` answers on its web API, `STATE` and
`MONITORED` are the daemon's computed view (one `GET /api/services`), the same
as the web UI **Services** panel. A service the daemon does not report, such as
one added since its last reload, or every service when `sermod` is down, is
probed locally the way `sermoctl status` does. A service that does not resolve is
listed with state `error` and a warning on stderr.

`--json` prints `{"services": [{"name", "display_name", "backend", "unit",
"state", "monitored", "enabled", "error"}]}`. `--notify` sends a configured
services health report: a monitored service in a failed, warning or
restart-required state, and any service in the `error` state, counts as an
issue, and disabled or unmonitored services are counted apart. Every selected
notifier is tried: one that fails is named on stderr (`notify_failed`, a list of
`{notifier, error}`, with `--json`), the others and the listing still go out, and
the command exits `2`.

`sermoctl patterns` lists only the output-analysis pattern sets that configured
services name in `analyze.use`, with their rule count and the services using
them (`USED BY`).

## Metrics

`sermoctl metrics` prints what the running daemon knows about its services and
watches in the Prometheus text format (0.0.4) and ends. It asks the daemon's
[web API](configuration.md#web-ui) and probes nothing itself, so it needs
`sermod` running with a `web` block. Run it as root, which can read
`web.token`, or set `SERMO_WEB_PASSWORD`.

| Metric (all gauges) | Labels | Value |
| --- | --- | --- |
| `sermo_service_state` | `service`, `state` | Always 1; `state` is the one `sermoctl services` shows |
| `sermo_service_needs_attention` | `service` | 1 in the `failed`, `warning` and `restart_required` states, else 0 |
| `sermo_service_monitored` | `service` | 1 while Sermo monitors the service, else 0 |
| `sermo_service_start_time_seconds` | `service` | Start of its principal process, or of its oldest one when none is clearly the principal, as Unix time |
| `sermo_service_resident_memory_bytes` | `service` | Resident memory of its processes |
| `sermo_service_open_fds` | `service` | Open file descriptors of its processes |
| `sermo_service_threads` | `service` | Threads of its processes |
| `sermo_service_cpu_ratio` | `service` | Share of all the host's CPUs its processes use, from 0 to 1 |
| `sermo_watch_state` | `watch`, `state` | Always 1; `state` is the one the dashboard shows |
| `sermo_watch_alarm` | `watch` | 1 while the watch has a confirmed alarm, silenced or not, else 0 |

The labels are only the configured names of services and watches and their
states. A value the daemon does not have, such as the memory of a stopped
service, is left out.

If the daemon gives only services or only watches, the command prints those, a
warning on stderr, and exits `0`. If it gives neither, it prints no metrics and
exits `2` with the reason on stderr. `--json` is a usage error.

For the textfile collector of `node_exporter`, run this from a timer as root.
Writing beside the target and renaming keeps the collector from reading half a
file. After a failure the old file stays, so alert on the age of
`node_textfile_mtime_seconds` too:

```sh
dir=/var/lib/node_exporter/textfile
sermoctl metrics > "$dir/sermo.prom.new" && mv "$dir/sermo.prom.new" "$dir/sermo.prom"
```

## Catalog inventory

`sermoctl services catalog`, `sermoctl apps`, `sermoctl libs` and
`sermoctl patterns catalog` list **catalog definitions** shipped in the packaged
catalog (see [services.md](services.md)): which profiles are installed, the
version their version command reports, and whether they resolve. Add `all` to
include absent entries for services, apps and libs. Use `patterns catalog` for
all pattern sets.

To see what a running service actually maps after an upgrade, use
`sermoctl services libraries [SERVICE...] --json`. It inspects native services
on the host and reports mapped libraries and ELF dependencies when available.
For scripts, inspect each row’s `complete`, `skipped` and `errors`: the
command can return a partial inventory with exit status zero.

| Question | Where to look |
| --- | --- |
| Which services does this host supervise, and in what state? | `sermoctl services` |
| Which catalog service profiles exist / are installed? | `sermoctl services catalog [all]` |
| Which catalog apps / libs exist? | `sermoctl apps`, `sermoctl libs` |
| Which pattern sets are in use / exist? | `sermoctl patterns`, `sermoctl patterns catalog` |
| One configured service's live state | `sermoctl status SERVICE`, `sermoctl is-active SERVICE` |
| Availability history for services and availability watches | `sermoctl sla [TARGET]` |

The web UI uses the same split: **Services** shows configured runtime services,
like `sermoctl services`; **Applications** (`GET /api/applications`) and
**Libraries** (`GET /api/libraries`) are installed catalog inventories, aligned
with `sermoctl apps` and `sermoctl libs`.

`sermoctl config validate` prints each validation error as `ERROR` and exits
`78`. It also prints advisory findings as `WARN` and still exits `0`, since the
configuration loads and runs: a [`levels:`](rules.md#graded-levels-levels) tier
Sermo ignores because it is not stricter than the threshold below it, a watch
skipped for the configured `runtime_environment`, and an `enabled: false` under a
service's `watches` or `processes` whose name matches no inherited entry, usually
a typo that leaves the entry it meant active. `--json` lists them under
`warnings`.

## Stray processes

`sermoctl processes SERVICE` marks with `stray=true` each process the init
backend places in the service's control group that no `processes:` selector or
pidfile claims and that no longer hangs off the unit's principal process. The
injected `strays` check reports the same set every cycle. It is a diagnostic: no
command signals a stray as such. A stop or restart does not wait for it to exit
on its own; as a residual it receives `SIGTERM` when the kernel places it in the
unit's own control group (`SIGKILL` too with `force_kill: true` or `auto`), and
a survivor ends the operation in `orphan_processes`. A service that sets
`stop_policy.keep_children: true` has no strays: it keeps them. See
[safety.md](safety.md#stray-processes).

When the init system cannot be detected or the service's `control:` target does
not resolve, the command fails with the reason (exit `2`) instead of printing a
list that lacks what only they report.

## Sessions

`sermoctl sessions` prints the running daemon's session inventory — the same
data as the Web UI's [Sessions panel](configuration.md#sessions-panel): SSH
terminals, tmux/screen sessions, SMB connections grouped by worker, and the statements each
[`db_queries`](rules.md#running-database-statements-db_queries) watch last
sampled. It needs `sermod` with `web.port` set (the same credentials as other
daemon queries) and never connects to a database itself.

```bash
sermoctl sessions                 # every source on this host
sermoctl sessions mysql           # only the rows and sources of one service
sermoctl --json sessions mysql    # filtered inventory, including source states
```

```text
Database statements:
SERVICE  WATCH                        ENGINE   ID    USER  DB    RUNNING   LONG  QUERY
mysql    alert-if-query-long-running  mariadb  4242  app   shop  1h 2m 3s  LONG  SELECT * FROM orders WHERE note LIKE '%gift%' AND created > …
mysql    alert-if-query-long-running  mariadb  4250  app   shop  4s        -     UPDATE carts SET touched = NOW() WHERE id = 991
```

`LONG` marks statements that meet the filters and reach `min_duration` on a
duration-only watch. With resource thresholds, check `matched` in the JSON
output. `STOPPING` takes precedence when the database is stopping a statement.

The table shows up to 60 characters of each query. An ellipsis means the
CLI or the daemon shortened the text. Use `--json` to see the redacted text
the daemon kept. A row with `truncated: true` was already shortened before
the CLI received it. See [`max_query_length`](rules.md#running-database-statements-db_queries).

When there are no rows, read the message on stdout before assuming the
service is idle.

| Message | Meaning |
|---|---|
| `no sessions or running statements` | All selected sources completed their samples and reported no rows. |
| `session inventory incomplete` | At least one source is still collecting, unavailable or partial. Active sessions may be missing. |
| `no session sources for this selection` | The inventory contains no sources for the selected scope. |

With text output, stderr identifies each incomplete source and includes any
reason and SSH attribution issues, even when other sources returned rows.
For scripts, check that `sources` is nonempty and every `sources[].state`
is `available` before treating empty lists as an idle result. A successful
request can return an incomplete inventory.

`sermoctl sessions kill SERVICE WATCH ID` cancels one statement. It reads the
inventory first to obtain the statement's exact identity — an id that is not
listed fails with "not listed; refresh" — then asks the daemon to cancel it.
`--connection` closes the statement's connection instead. The daemon re-lists
the server and refuses if the statement changed or ended, and the kill goes
through the service's operation lock, guards (`blocks: [kill_query]`) and
audit event; see [safety](safety.md#database-statement-kills).

```bash
sermoctl sessions kill mysql alert-if-query-long-running 4242
sermoctl sessions kill postgres alert-if-query-long-running 31337 --connection
```

Exit codes: `0` cancelled, `75` refused by the daemon (statement changed or
finished, guard, lock), `2` when the statement is not listed or cannot be
killed, or the daemon cannot be reached. `--connection` is rejected by every
other command.

`sermoctl sessions close` ends one listed session, as the panel's close button
does: an SSH terminal by its PID (an attributed session, or a terminal its
source lists as unattributed but closable), an SMB connection by its worker PID,
or a tmux/screen session by name. It sends the identity the inventory displayed;
the daemon re-discovers the session and refuses a recycled PID or a changed
session. A session name that several users or multiplexers share is refused:
close that one from the dashboard. `sermoctl sessions close-empty SERVICE CHECK`
stops a configured tmux server the inventory shows empty, once the daemon has
proved it still holds no session.

```bash
sermoctl sessions close sshd ssh 51234
sermoctl sessions close samba smb smb-sessions 4100
sermoctl sessions close shell terminal tmux-sessions build
sermoctl sessions close-empty shell tmux-sessions
```

The exit codes are those of `sessions kill`.

## Dashboard controls

`sermoctl events` and the dashboard's activity feed read the same event log.
Clearing events and compacting state leave no new entry in that feed. To audit
those commands, check the access log configured with `engine.access`.

- `sermoctl` applies the controls on persisted state itself: `monitor` and
  `unmonitor`, `mute` and `unmute` (of a service, watch or notifier), `panic
  on|off`, `lock release --inactive`, `watch pause|resume`, `notifier test`,
  and the monitoring change of a manual operation or `mount`/`umount`. The events it
  records never notify: notifiers receive only what `sermod` emits, so a manual
  control does not page anyone.
- The controls that act through the running daemon are requests to it, which
  needs `sermod` with `web.port` set: `watch expand`, `watch replication-start`,
  `mount alert`, `button`, `sessions close|close-empty|kill`, `watch kill`,
  `watch probe` and `watch silence`. The daemon applies the same administrator,
  lock, guard and identity checks as for the dashboard, and records the event;
  `mount alert` only writes to the blocking users' terminals and records none,
  from either. Its answer names the users it reached and those it did not: one
  without a terminal, such as a daemon account, or with `mesg n`.

```bash
sermoctl watch expand storage-data             # grow by then.expand.by
sermoctl watch expand storage-data --by 20G    # a chosen size, up to expand_control.max
sermoctl watch replication-start mysql-replication
sermoctl mount alert mount-backup
sermoctl button exim flush-queue
```

`--by` takes a size with a `K`/`M`/`G`/`T` suffix and needs `expand_control` on
the watch (see [`then.expand`](configuration.md#thenexpand--volume-growth-storage-watch)).
The daemon caps the growth to the free space of the volume group or thin pool.
Exit codes: `0` done, `75` when the daemon refused the control or ran it and it
failed, such as a button whose command exits non-zero, `2` when the target is
unknown (for `button`, also when the service has no button of that name) or the
daemon cannot be reached. The message says which `75` it was: do not retry on the
code alone. `watch pause|resume`, which needs no daemon, also exits `75` for both.

## Exit codes

```text
0   success / active / allowed
1   expected false condition, such as inactive or a failed check
2   internal or runtime error / backend not detected
64  usage error (bad flags or arguments)
75  temporarily blocked action, such as an active backup lock or guard,
    or a manual control that was refused or failed (see Dashboard controls)
78  configuration invalid (syntax, schema or `config validate` failure)
```

The `2` vs `78` distinction: use `78` whenever the problem is in the config
files the operator can fix (YAML syntax, missing kind/name, unknown variable,
unresolved uses/clone, failed `config validate`). `2` is everything else that
is not a clean false (`1`), a usage error (`64`) or a temporary block (`75`):
I/O errors, backend not detected, an exec that could not be launched, an
unexpected panic recovered at the top level.

`is-active` maps directly: `0` active, `1` not active (including a
backend-`paused` container or VM), `2` error. Pausing daemon monitoring with
`unmonitor` does not change the answer.

Service operations (`start`, `stop`, `restart`, `reload`, `pause`, `resume`,
`repair`) exit `0` on `ok` or `skipped`, `75` when `blocked` (operation in progress, an
active named lock or a guard), `1` on `preflight_failed`, `postflight_failed`
or `orphan_processes`, and `2` on `failed`. With `--json` they print the
operation result: `service`, `action`, `status` and, when set, `message`,
`requested_action`, `created_container`, `guard` (the guard rule that blocked the
action), `guard_evidence` (the readings that made it hold), `backend`, `warnings`,
`checks`, `locks`, `processes` and `signals`, plus a `cascade` array with one
`{service, action, status, message, error}` entry per `also_apply` target that
`start`, `stop` or `restart` reached. `repair` is manual-only; see
[safety](safety.md#the-operation-engine) for what it may remove.
An operation that has begun finishes, cascade included, even when the reader of
its output leaves first, as in `sermoctl stop web | head -1`.

A service with `enabled: false` is still operated when you name it: only the
daemon, the Web UI and a cascade leave it alone.

Use `--if-running` with `stop`, `restart` or `reload` to leave stopped services
alone, for example `sermoctl restart nginx-main --if-running`. The operation
checks the backend state under its operation lock before preflight, guards or
reconciliation. Inactive, failed, paused and positively absent targets return
`status: skipped` and exit `0`, without running hooks or changing monitoring.
Unknown state, query errors and timeouts remain errors. A resident service also
needs a fresh process observation: confirmed absence skips the action, while
uncertain discovery or an unverifiable identity refuses it. Process-free services
use the backend state. Active targets retain all normal locks, guards, required
preflight and postflight checks. Each `also_apply` target is evaluated separately;
use `--no-cascade` to limit the action to the named service. The flag does not
apply to `sermoctl daemon reload`.

`status` and `is-active` still answer for a raw init unit when there is no
config. When the config file exists but does not load (for example a YAML
syntax error), they print `warning: config not loaded, treating SERVICE as an
init unit: …` on stderr (unless `--quiet`), because a configured alias such as
`mysql-main` then reads as an unknown unit.

## Named locks

`lock acquire` and the `lock SERVICE -- COMMAND` wrapper require a configured
service (a name or alias `status` accepts): the engine checks locks by the
canonical service name, so a lock on a mistyped name would protect nothing.
`lock release` also accepts a service that is no longer configured, to clean up
its leftover lock; when no such lock exists (for example a mistyped `--name`) it
prints `no named lock SERVICE[.NAME] to release` and exits `1`. Without
`--inactive` it removes the lock even while it is active, so the holder of `lock
acquire` can release it when its work ends. With `--inactive` it releases only
a stale or expired lock, as the dashboard's release does: an active lock, such
as one a running backup holds, is refused with exit `75` and a blocked event.
With `--json`, `lock acquire` prints `{"ok":true,"service":…,"lock":…,"path":…}`
and `lock release` prints `{"ok":true|false,"service":…,"lock":…}` (plus
`message` when nothing was released or with `--inactive`); `locks --json` and `mount list --json` print an
empty array rather than `null` when there is nothing to list.

`sermoctl lock SERVICE --reason R --ttl D -- COMMAND...` holds the named lock
while `COMMAND` runs; the lock's owner is the `sermoctl` process. `sermoctl`
therefore stays alive until `COMMAND` exits: it forwards `SIGTERM` and `SIGHUP`
to `COMMAND`, and it neither dies on nor forwards `SIGINT`/`SIGQUIT` (typed at a
terminal they already reach `COMMAND` through the foreground process group).
The wrapper removes its lock when the command exits. The TTL is an independent
deadline: once it expires, the lock stops blocking operations even if the
command is still running. Allow time for the backup and its cleanup. `SIGKILL` of `sermoctl` cannot
be caught; the lock then turns stale (dead owner) and stops blocking.

The wrapper exits with `COMMAND`'s exit status, or `128 + signal` when a signal
killed `COMMAND` (for example `143` for `SIGTERM`), as a shell reports it.

## Mounts

Mount actions are fstab-backed and use storage watch files with a `mount:` block
from directories listed in `paths.watches` (the wizard writes
`/etc/sermo/mounts` by default). A path target that is not configured is still
accepted with safe defaults: mounting it needs its `/etc/fstab` entry,
unmounting it does not. While a
watch does not resolve, a path target exits `78` without mounting or unmounting,
because that watch may be the one that owns the path. See
[storage and mount units](configuration.md#storage-and-mount-units).
`sermoctl umount /` is always rejected; Sermo never unmounts the root
filesystem.
`sermoctl mount TARGET` fails when nothing is mounted at the path afterwards,
even if `mount` exited 0, as it does for a `nofail` entry whose device is
absent. `sermoctl umount TARGET` fails when another filesystem remains mounted
on the same path.
`sermoctl umount TARGET --force` permits `umount -f` after the normal unmount
fails, `--lazy` permits `umount -l` as the last fallback, and
`--kill-blockers` signals only blockers that match
`mount.stop_policy.kill_only_if`.
`sermoctl mount list` names any mount it cannot read on stderr, lists the others
and exits `2`, or `78` when a watch does not resolve.

`sermoctl wizard mount` lists mount points declared in `/etc/fstab` and writes
safe storage watch files under `mounts/`, adding that directory to
`paths.watches`; it does not execute mount or umount while generating the config.
An NFS mount also gets `then.remount` with a `30m` cooldown.
It refuses to write and exits `78` while a watch does not resolve.
