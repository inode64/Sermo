# Configuration

Sermo configuration is split by target type: **catalog service/app/lib/pattern
definitions**, **services** as concrete monitored instances, **notifiers** as
delivery targets, and **watches** as host-level monitors. Storage capacity,
network/uplink and fstab-backed mount entries are all watch documents; operators
usually keep them in classified directories such as `storages/`, `networks/` and
`mounts/`, all listed under `paths.watches`. Watch files are single-watch
documents with `name:`; notifier files remain global fragments with a top-level
`notifiers:` map.

New configuration must use one YAML file per target. That means one catalog app,
daemon, lib or pattern per file; one service per file; one notifier per file;
and one host watch per file (`storage`, `network`, `uplink`, `load`, mount
watches and other watch documents). A file holding a second YAML document after
`---` or `...`, `sermo.yml` included, is a load error, so the bundled
[`docs/sermo-all.yml`](sermo-all.yml) has to be split before use. Notifier fragment files still have the
top-level `notifiers:` map, but that map must contain exactly one named entry.
This keeps generated configuration easy to diff, replace and clean up per
target.

A document's **kind is determined by where it lives** — its catalog subdirectory
(`services/` → service, `apps/` → app, `libs/` → lib, `patterns/` → patterns) or
the configured path it loads from (`paths.services` → service, `paths.watches`
→ watch). A catalog `services/` definition (a *catalog service*) and a
`paths.services` instance (a *configured service*) share the kind `service`;
they stay distinct by location. Omit `kind:` in both places. Under `paths.services` and `paths.watches`, a
declared kind must match the directory or loading fails. Inside the packaged
catalog, the subdirectory selects the registry and the loader ignores the
file’s `kind:` declaration.

> **Complete annotated example.** [`docs/sermo-all.yml`](sermo-all.yml) shows
> every configuration surface in one place — global config, watches, and one
> document of each kind (a catalog service, app, lib, pattern, a configured
> service, and storage/mount watches), plus a cloned service example — and is
> validated by the test suite, so it cannot
> drift from the schema. It is a reference bundle only; real deployments keep
> one target per file. The shipped operational config is `examples/sermo.yml`.

To validate the examples without installing them, run these commands from
the repository root. Validation prints `OK` on success and starts no services.

```sh
SERMO_DATADIR=$PWD make build
bin/sermoctl --config examples/sermo-dev.yml config validate
```

Running `sermod` with that development file would monitor the example targets
and open a dashboard on loopback without authentication. Configure credentials
or remove `web.port` before starting it on a shared host.

## Contents

- [Schema changes](#schema-changes)
- [Layout](#layout)
- [Runtime environment](#runtime-environment)
- [Storage and mount units](#storage-and-mount-units)
- [Engine settings](#engine-settings)
  - [Rotating the export logs](#rotating-the-export-logs)
  - [Principal-process restart notice](#principal-process-restart-notice)
  - [Per-service interval](#per-service-interval)
  - [Operator buttons (buttons:)](#operator-buttons-buttons)
  - [Per-check interval](#per-check-interval)
- [Web UI](#web-ui)
  - [Sessions panel](#sessions-panel)
  - [Authentication](#authentication)
  - [Behind a reverse proxy (required to expose it)](#behind-a-reverse-proxy-required-to-expose-it)
  - [Liveness (/livez)](#liveness-livez)
  - [Readiness (/readyz)](#readiness-readyz)
  - [Latency graph](#latency-graph)
- [Availability (SLA)](#availability-sla)
  - [Availability time series](#availability-time-series)
- [Notifications](#notifications)
  - [Notification templates](#notification-templates)
  - [Default selection and precedence](#default-selection-and-precedence)
  - [Fleet-wide event alerts](#fleet-wide-event-alerts)
- [Telegram report bot](#telegram-report-bot)
- [MCP access (mcp:)](#mcp-access-mcp)
- [Host watches](#host-watches)
  - [then.expand — volume growth (storage watch)](#thenexpand--volume-growth-storage-watch)
  - [then.remount — repair a hung, stale or missing mount (storage watch)](#thenremount--repair-a-hung-stale-or-missing-mount-storage-watch)
  - [then.makestep — forced clock correction (clock watch)](#thenmakestep--forced-clock-correction-clock-watch)
  - [Manual RAID reconstruction control](#manual-raid-reconstruction-control)
  - [Service watches (scoped to a service)](#service-watches-scoped-to-a-service)
  - [net — network interface](#net--network-interface)
  - [icmp — external host (ping)](#icmp--external-host-ping)
  - [clock — wall-clock drift](#clock--wall-clock-drift)
  - [swap — system swap](#swap--system-swap)
  - [load — system load average](#load--system-load-average)
  - [memory — system RAM](#memory--system-ram)
  - [pressure — kernel PSI stall time](#pressure--kernel-psi-stall-time)
  - [oom — kernel OOM kills](#oom--kernel-oom-kills)
  - [coredump — process core dumps](#coredump--process-core-dumps)
  - [fds — system file descriptors](#fds--system-file-descriptors)
  - [diskio — block-device I/O rates](#diskio--block-device-io-rates)
  - [pids — kernel PID table](#pids--kernel-pid-table)
  - [conntrack — netfilter connection table](#conntrack--netfilter-connection-table)
  - [firewall_rules — loaded firewall rules](#firewall_rules--loaded-firewall-rules)
  - [zombies — defunct processes](#zombies--defunct-processes)
  - [Check summaries](#check-summaries)
  - [Checks that cannot observe](#checks-that-cannot-observe)
  - [file — file/directory attributes and freshness](#file--filedirectory-attributes-and-freshness)
  - [stale_binary — service running a replaced binary](#stale_binary--service-running-a-replaced-binary)
  - [private_tmp — systemd private /tmp deleted under a running unit](#private_tmp--systemd-private-tmp-deleted-under-a-running-unit)
  - [terminal_output — blocked terminal output](#terminal_output--blocked-terminal-output)
  - [stale_libraries — processes using replaced shared libraries](#stale_libraries--processes-using-replaced-shared-libraries)
  - [fds — descriptors against the process limit (fds_limit)](#fds--descriptors-against-the-process-limit-fds_limit)
  - [strays — processes the service cannot account for](#strays--processes-the-service-cannot-account-for)
  - [process — process by name](#process--process-by-name)
  - [process_policy — alert-only user execution policy](#process_policy--alert-only-user-execution-policy)
  - [unowned_processes — processes no unit or package accounts for](#unowned_processes--processes-no-unit-or-package-accounts-for)
- [Global defaults](#global-defaults)
- [Resolution order](#resolution-order)
- [Merge rules](#merge-rules)
- [Per-host overrides (&lt;dir&gt;.local)](#per-host-overrides-dirlocal)
- [Binary resource variables](#binary-resource-variables)
  - [${bindir} search prefix](#bindir-search-prefix)
- [Variables](#variables)
  - [Global custom variables (defaults.variables)](#global-custom-variables-defaultsvariables)
  - [Secrets from the environment](#secrets-from-the-environment)
- [Validating](#validating)
- [Diagnostics](#diagnostics)

## Schema changes

The documented schema is the current contract. When a Sermo-owned configuration
field, alias or YAML shape is removed, do not keep compatibility fixtures or
tests that still spell the removed form. Tests should cover the canonical
current shape and, when strict validation needs coverage, use generic unknown
fields or types instead of retired configuration names. External compatibility
requirements, such as Linux/init metadata that still reports `/var/run` and is
normalized to `/run`, must be documented as explicit exceptions at the owner.

## Layout

```text
/etc/sermo/sermo.yml              global config
/usr/share/sermo/catalog/{services,apps,libs,patterns}/*.yml   packaged catalog
/usr/share/sermo/examples/        packaged examples operators may copy/adapt
/etc/sermo/services/*.yml concrete service documents
/etc/sermo/apps/*.yml     host-specific app documents
/etc/sermo/notifiers/*.yml notifier fragments
/etc/sermo/watches/*.yml  generic host watch documents
/etc/sermo/networks/*.yml network/uplink watch documents
/etc/sermo/storages/*.yml storage watch documents
/etc/sermo/mounts/*.yml   fstab-backed storage mount watch documents
/etc/sermo/templates/*.yml notification templates
/etc/sermo/<dir>.local/*.yml per-host overrides a deployment never overwrites
```

`paths` locates configuration documents and templates. `engine.runtime` and
`engine.state` locate the engine's volatile and persistent data directories:

```yaml
engine:
  runtime: /run/sermo
  state: /var/lib/sermo
paths:
  services:
    - /etc/sermo/services
  apps:
    - /etc/sermo/apps
  notifiers:
    - /etc/sermo/notifiers
  watches:
    - /etc/sermo/watches
    - /etc/sermo/networks
    - /etc/sermo/storages
    - /etc/sermo/mounts
  templates: /etc/sermo/templates
```

The packaged catalog is always loaded from the catalog directory compiled into
the binary. The project Makefile sets that to `$(SERMO_DATADIR)/catalog`, which
defaults to `/usr/share/sermo/catalog` in packaged builds. If a service is not
in the packaged catalog yet, define it as a normal local service under
`paths.services`.

Directory lists under `paths.services`, `paths.apps`, `paths.notifiers` and
`paths.watches` accept either a path string or an explicit mapping:

```yaml
paths:
  services:
    - /etc/sermo/services          # recursive: false
    - path: /etc/sermo/services.d
      recursive: true
```

When `recursive` is omitted it defaults to `false`. A non-recursive entry loads
only `.yml`/`.yaml` files directly inside that directory. `recursive: true`
descends the whole subtree, still loading files in deterministic sorted order.
Files and directories whose name starts with `.` are skipped.
Unknown keys under `paths` are rejected so typos do not silently disable a
configured source.

`engine.runtime` (default `/run/sermo`) is the root for named runtime locks (`<runtime>/locks`, one file
per lock named `<service>[\<name>].lock`, with a literal backslash) and internal operation locks
(`<runtime>/ops/<service>.lock`). It lives on tmpfs and is wiped on reboot.
`paths.locks` is **not** supported. See [Locks](safety.md#locks) for the TTL and
stale-reclaim semantics.

Only service and app document directories have config-relative fallbacks. If
`paths.services` or `paths.apps` is omitted or empty, Sermo falls back to
`services/` or `apps/` next to the loaded `sermo.yml` file. With the standard
`/etc/sermo/sermo.yml` this means `/etc/sermo/services` and `/etc/sermo/apps`.

Optional include directories have no implicit fallback. If `paths.notifiers`,
or `paths.watches` is omitted or empty, Sermo loads no notifiers or host watch
documents; sibling `notifiers/`, `watches/`, `networks/`, `storages/` or
`mounts/` directories next to `sermo.yml` are ignored until listed explicitly
under `paths`.

Every new service document, notifier fragment or watch document under configured
directories should be isolated in its own `.yml` file, even when several targets
are generated in the same wizard run. A storage watch may expose mount
operations with a top-level `mount:` block while keeping capacity monitoring in
the same target.

Use `/run` for runtime paths in Sermo configuration and examples. Do not write
new `/var/run` pidfiles, sockets, lockfiles or runtime directories in
Sermo-owned config.
Linux keeps `/var/run` as a compatibility path for `/run`, and older init
scripts, service managers or packaged configs may still report it; Sermo
normalizes those host-provided paths to the equivalent `/run/...` spelling.
Use `pidfile:` for one logical process with candidate pidfile paths, and
`pidfiles:` for several required process roles. `pidfiles.<role>` must have a
matching `processes.<role>` with exact `exe` and `user`.
When a pidfile is backend-specific, `pidfile: {path: /run/name.pid,
optional: true}` keeps the discovery source but downgrades the generated
health check to a warning.
Use `lockfile:` only for a regular runtime file created by the service itself;
it is a health artifact like `socket:`, not an operation lock.

Before adding a new runtime path, resolve it on the target host:

```sh
readlink -f /var/run/example.pid
namei -l /var/run/example.pid
```

If the path resolves through a symlink, configure the canonical target path
instead. This is especially common for Linux `/var/run` → `/run` compatibility,
but can also happen with app-specific runtime directories.

Catalog apps may declare `version_from: <app-name>` when a different binary from
the same package has the authoritative version probe. The app still checks its
own `variables.binary` for installation and health; `version_from` only fills
the displayed
version when the app has no local version result. Local `health`, `version` and
`version_short` commands still win. The referenced app must be another catalog
app addressed by its canonical name, and `version_from` chains must not cycle.
This is not an operational dependency and does not inject preflight checks into
services.

Catalog apps may also declare `version_match` to prove the identity of a
compatibility binary before considering the app installed. The matcher is
evaluated against the combined stdout/stderr of the app's `version` command and
supports `contains`, `excludes` and `regex` string matchers. A failed
`version_match` marks the app as not installed, even when the binary exists; this
lets MariaDB use an older `/usr/sbin/mysqld` fallback without also showing the
MySQL catalog app on MariaDB hosts. Only a matcher that rejects the output means
absence: a `version` command that times out or fails is reported as an error (an
invalid sample), because it proves nothing about which implementation answered.
At daemon start such an app gets no version watch until its identity is
confirmed by a later reload or restart. When a service links the app through
`apps:`, the matcher is copied into that app's namespaced version preflight.

Catalog and service documents may declare `aliases: [...]`, a list of alternate
simple names. Aliases are metadata: they resolve names but never merge into the
runtime service body. Catalog aliases let `uses:` accept distro spellings such
as `apache2` for the canonical `apache` profile. Service aliases let
`sermoctl` commands accept alternate names and operate on the canonical
configured service. Aliases must not duplicate another name or alias of the same
document kind.

When a catalog service or service lists apps, every app variable is also
available to that catalog service/service with a normalized app-name prefix: an
app with `variables: { binary: /usr/bin/cupsd, cups_config: /usr/bin/cups-config
}` exposes `${cupsd_binary}` and `${cupsd_cups_config}`. Command preflight
entries named `version` or `version_short` also declare `${cupsd_version}` and
`${cupsd_version_short}` with empty defaults; an explicit command `export:` may
declare additional variables. At runtime, successful command checks publish the
same exported names in the check result `data`; a `version` command also derives
`version_short` from its stdout, preferring `major.minor[.patch]` and accepting
guarded integer-only `version N` output, including date-coded releases, when no
dotted version is present.

Dashes and other non-alphanumeric characters become underscores. This lets a
service reuse binary paths owned by one or more apps without naming collisions.

When exactly one app is linked, its variables are also exposed without the
prefix as defaults, so a service can use `${binary}` while the app remains the
owner of the binary path. A local `variables:` entry with the same prefixed or
unprefixed name still wins for host-specific overrides. When several apps are
linked, use the prefixed names to avoid ambiguity.

`engine.state` (default `/var/lib/sermo`) is the root for the persistent state
database `sermo.db` (SQLite). Unlike `engine.runtime`, it survives reboots, which
is what lets a service's or watch's `monitor: previous` flag restore its last
monitoring state. It also stores automatic-remediation cooldown/backoff, rule
`for`/`within` window progress and the latest service-check and host-watch
readings, so restarting `sermod` does not reset when a rule may act again or make
the dashboard lose the last real daemon-cycle result. SLA and check measurements,
plus service and daemon process metric history shown in the web UI live there too.

Both engine directory settings must be non-empty absolute path strings when
specified. They are global settings and are not inherited by services or watches.

Both directories are created **0700, owner root**. On systemd they come from the
shipped `tmpfiles.d/sermo.conf` (installed at `/usr/lib/tmpfiles.d/sermo.conf`),
applied at boot by `systemd-tmpfiles-setup` or immediately with
`systemd-tmpfiles --create sermo.conf` rather than from the `sermod.service`
unit's `RuntimeDirectory=`/`StateDirectory=`. On OpenRC the init script's `checkpath`
creates them at 0700. The daemon also creates either at 0700 if it has to, so the
mode holds even outside the packaging.

`paths.templates` (default `/etc/sermo/templates`) is the directory for
notification templates. `make install` creates it and installs
`default-alert.yml`.

## Runtime environment

Set `runtime_environment` at the top level of `sermo.yml` to describe where
Sermo itself runs:

```yaml
runtime_environment: lxc
```

| Value | Standalone host watches |
| --- | --- |
| `native`, `vm` | Run as configured. |
| `docker`, `podman`, `lxc`, `systemd-nspawn`, `container` | Skip checks for physical host hardware. |

Use `container` for another container runtime. When the setting is omitted,
Sermo runs all configured watches as before and detects the environment for the
dashboard. An explicit value supplies the dashboard label.

The container profile skips host watches of type `sensors`, `edac`, `smart`,
`hdparm`, `raid`, `storcli`, `ssacli` and `usb`. These watches normally
belong on the host that owns the devices. Sermo still validates their
configuration. `sermoctl config validate` and the daemon log name the skipped
watches. Storage capacity, network tests and filesystem checks continue to run.
Service checks and service-embedded watches can feed rules and guards, so they
keep their configured behavior, as do preflight checks and the init backend.

## Storage and mount units

A storage watch defines a named filesystem target in any directory listed under
`paths.watches` (commonly `/etc/sermo/storages` or `/etc/sermo/mounts`). It uses
`check.type: storage` for capacity and mount-state monitoring, and may add a
top-level `mount:` block for `sermoctl mount`/`sermoctl umount`. Mount operations
deliberately use `/etc/fstab` as the source of truth: the YAML contains the mount
path and Sermo policy only, not `source`, `fstype`, `options` or class metadata.
When a storage watch has `mount:`, set `check.mounted: true` when the path must
be a mounted mountpoint.

```yaml
name: mount-backup
display_name: Backup mount
category: storage

monitor: previous
interval: 30s

check:
  type: storage
  path: /mnt/backup
  mounted: true
  used_pct: { op: ">=", value: "90%" }
for: { cycles: 3 }
then:
  notify: [ops-email]

mount:
  refcount: true
  umount:
    term_timeout: 12s
    kill_timeout: 5s
  stop_policy:
    kill_only_if:
      users: [backup]
      exe_any: [/usr/bin/rsync]
```

The CLI accepts either the configured storage name or the absolute mount path:

```sh
sermoctl mount mount-backup
sermoctl mount /mnt/backup
sermoctl umount mount-backup
sermoctl umount mount-backup --force --lazy
sermoctl umount mount-backup --kill-blockers
sermoctl umount /mnt/backup
sermoctl mount status mount-backup
sermoctl mount list
sermoctl mount alert mount-backup      # TTY alert to logged-in users keeping it busy
```

The Web UI's **Mount units** panel exposes storage watches that have a `mount:`
block. It can mount/unmount, show the same busy-process blockers before
unmounting, send a native TTY alert to logged-in users who are blocking the
mount (`sermoctl mount alert`, through the daemon), and let the operator choose `force`, `lazy` and `kill blockers` for that
single unmount attempt. The `kill blockers` option only signals current blockers
that match `mount.stop_policy.kill_only_if`; every blocker remains visible in
the confirmation table even when no kill policy is configured.
The root filesystem (`path: /`) is read-only from mount operations: Sermo will
show it as mounted, but CLI and Web/API `umount`, blocker alerts and
blocker signalling are rejected.

With `mount.refcount: true` (the default), every successful `mount` increments
Sermo's runtime counter and `umount` decrements it. The real `umount` only runs
when the counter reaches zero; if the path is not mounted yet, the first
`mount` runs `mount <path>` and requires a matching `/etc/fstab` entry. The
counter is kept under `<engine.runtime>/mounts/state`, and each mount operation
uses a per-target lock under `<engine.runtime>/mounts/ops`. Both are keyed by
the storage watch name, or by the escaped path for a path with no storage
watch, so two different mounts never share a counter or a lock. A counter file
that records a different path is refused rather than reused.

After `mount <path>` Sermo reads the mount table. With nothing mounted at the
path the action fails, even when the command exited 0, and the counter keeps its
previous value. `mount` exits 0 without mounting for a `nofail` entry whose
device is absent, and for an NFS `bg` entry whose server does not answer; it
keeps retrying the second one in the background, so that filesystem can still
appear later.

An automount point (`x-systemd.automount` in `/etc/fstab`, or an autofs direct
map) is mounted only while the real filesystem sits over its autofs trigger.
The trigger alone reads as not mounted: `mount` runs `mount <path>`, and
`umount` reports the path already unmounted instead of unmounting the
automount point itself.
A `storage` check with `mounted: true` probes an idle automount point or a
missing mount point below an NFS filesystem. This lets Linux mount a nested
export on demand. The check then reads the mount table again and requires
a real mount at the exact path. An ordinary directory on the parent export
still fails the check. With `mounted: false`, the mount assertion leaves idle
mounts alone.

Normal unmount is conservative: Sermo first runs `umount <path>`. If the mount
is still busy, `sermoctl umount --force` or the Web UI `force` checkbox permits
`umount -f <path>`. `--kill-blockers` or the Web UI `kill blockers` checkbox
then permits TERM/KILL only for blockers that match
`mount.stop_policy.kill_only_if`; cmdline is display data and never authorizes a
kill. `--lazy` or the Web UI `lazy` checkbox permits `umount -l <path>` as the
last fallback.

A failed unmount reports what `umount` answered (no privilege, a timeout, a busy
target). The message starts with `mount is busy` when Sermo found a process
using the mount or `umount` said so. `umount` takes off one filesystem: with
another one mounted below it on the same path, the action fails, says so and
does not use `-f`, blocker signalling or `-l` on that one. Run the unmount again
to remove it.

## Engine settings

The `engine` block is daemon-wide configuration consumed by `sermod`; it never
merges into a service:

```yaml
engine:
  backend: auto               # auto | systemd | openrc
  interval: 30s               # default cycle interval; per-service overridable
  max_parallel_checks: 8        # shared concurrent probe limit (services and watches)
  default_timeout: 10s        # default per-check timeout
  operation_timeout: 90s        # outer deadline for safe service actions
  artifact_interval: 5m       # cadence for apps, libraries and service config/version artifacts
  restart_overdue_after: 720h # when a restart that waits for you or for a guard needs attention
  startup_delay: 0            # grace period before the first cycle (0 disables)
  user_lookup: auto           # auto | native | getent | numeric
  user_lookup_timeout: 250ms  # per-getent lookup timeout; cached in-process
  reap_own_strays: true       # SIGTERM leftovers of a previous sermod in its own cgroup at startup
  state_cache_size: 64M       # SQLite page cache for the state database
  retention_1m: 3h            # per-minute history (the 1h graphs)
  retention_5m: 30h           # 5-minute history (the 24h graphs)
  retention_1h: 216h            # hourly history (the 7d graphs)
  retention_6h: 912h           # 6-hourly history (the 30d graphs)
  retention_1d: 8784h          # daily history (the 1y graphs, rolling-year SLA)
  retention_events: 720h       # event/activity feed
  rollup_interval: 5m         # consolidation + prune cadence
  # service_restart_notice:    # optional normal alert for a newly started principal process
  #   uptime_below: 5m
  #   notify: [ops-email]      # explicit targets; does not inherit top-level notify
  #   subject: "[sermo][warning] ${restart.service}: main process restarted"
  #   message: "${restart.service} PID ${restart.pid} started ${restart.uptime} ago"
  # Optional append-only JSONL export logs (opt-in: omit a key to disable it).
  # access: /var/log/sermo/access.log
  # events: /var/log/sermo/event.log
  # diagnostics: /var/log/sermo/diagnostics.log
  # diagnostics_interval: 1h  # scheduled diagnostics when diagnostics is set
```

`max_parallel_checks` is shared by all service checks, host and service watches,
inline rule probes, and operation preflight/postflight checks in one daemon.
A check's timeout starts when it gets a slot, so a check queued behind a burst
(the daemon's first cycles, several `hdparm` benchmarks, an init system that
stalls after a reload) runs late instead of reporting unavailable. A monitoring
cycle sets no deadline of its own, so its checks wait for as long as the slots
stay taken. Cancellation while queued (shutdown, reload, the deadline of an
operation or of a manual probe) returns an unavailable observation without
starting the probe. When such a deadline passes because a host stall holds every
slot, the daemon records one `alert` notice (`warning`) as the episode begins,
not one per check. Reload preserves running
checks in the same budget. A standalone `sermoctl` command has its own budget;
separate processes do not share this in-memory limit.

Optional `engine.access`, `engine.events` and `engine.diagnostics` enable
append-only JSON Lines export under absolute paths. Each path must be absolute
when set; parent directories are created as needed (`0750` dirs, `0640` files).
Omit a key to leave that channel off. A record that cannot be written, for
example on a full disk, is lost: `sermod` logs the failure at most once a minute
and `sermoctl` prints a warning.

- `engine.events` mirrors every daemon event the web UI and `sermoctl events`
  already record (actions, alerts, hooks, suppressions, …) in addition to the
  SQLite store.
- `engine.access` records mutating operator traffic: POST actions through the web
  API and state-changing `sermoctl` commands (`monitor`, `start`, `lock`,
  `mount`, `watch pause`, `notifier test`, …), with the flags that change the
  action of an `umount`.
  Web records carry the parsed target and action (services, watches, mounts,
  locks, …) and the request query string when present (for example
  `umount?kill=1` or `clear?before=24h`), so action-changing flags are audited.
  `operator` is the person that [another program](#inside-another-program) names.
  A nested route records its last segment as the action: `close` for a session,
  `close-empty` for an empty tmux server, `kill` for a database statement.
  Routine GET polling is not logged.
- `engine.diagnostics` runs scheduled configuration/host diagnostics in the
  background (default interval `1h`, overridable with `engine.diagnostics_interval`)
  and appends each snapshot as one JSON line to the file. Rotate and retain the
  file with your host's log tooling (for example logrotate); Sermo does not prune
  it.

### Rotating the export logs

Sermo never prunes these files. `sermod` opens them once at startup; on every
`SIGHUP` (`systemctl reload sermod`, `rc-service sermod reload` or
`sermoctl daemon reload`) it reopens each one at its configured path *before*
reloading the configuration, so a rotation by rename is followed even when the
edited configuration is rejected. A reopen that fails is logged and `sermod`
keeps writing to the previous file. `sermoctl` opens `engine.access` for each
record and needs no signal. With logrotate's default `create` mode, reload the
daemon after rotating:

```text
/var/log/sermo/*.log {
    weekly
    rotate 8
    compress
    delaycompress
    missingok
    notifempty
    create 0640 root root
    sharedscripts
    postrotate
        systemctl reload sermod >/dev/null 2>&1 || true
    endscript
}
```

On OpenRC use `rc-service sermod reload` in `postrotate`. The reload also
re-reads `sermo.yml` and swaps the configuration in place (see the daemon reload
notes under [Engine settings](#engine-settings)). To rotate without any signal, use
`copytruncate` instead of `create`: the files are opened with `O_APPEND`, so
writes continue at the truncated end (logrotate may lose lines written between
its copy and truncate). The log paths themselves are read at startup: changing
`engine.access`, `engine.events` or `engine.diagnostics` takes effect after a
full `sermod` restart.

`engine.interval` is the default cadence of a service cycle. Each cycle
considers every check; a check with its own `interval` reuses its last result
until that interval is due (see [Per-check interval](#per-check-interval)).

### Principal-process restart notice

`engine.service_restart_notice` is opt-in. When configured, Sermo emits one
normal `alert` event for each new identity of a service's trusted principal
process whose real uptime is below `uptime_below`. It runs in the first active
daemon cycle too, so it detects a restart that occurred while `sermod` was
stopped. This is an event and notification only: it never changes the service,
does not affect SLA, and appears through the normal Web UI and `sermoctl
events` feed.

```yaml
engine:
  service_restart_notice:
    uptime_below: 5m       # required, strictly positive
    notify: [ops-email]    # required; `none` records the event without delivery
    subject: "[sermo][warning] ${restart.service}: main process restarted"  # optional
    message: >-            # required
      ${restart.service} principal process ${restart.process}
      (PID ${restart.pid}) started at ${restart.started_at};
      uptime ${restart.uptime}.
```

The selection in `notify` is deliberately explicit and never inherits the
top-level `notify` default. `subject` defaults to
`[sermo][warning] ${restart.service}: main process restarted`. The message and subject
may use `${restart.service}`, `${restart.unit}`, `${restart.process}`,
`${restart.pid}`, `${restart.uptime}`, `${restart.uptime_seconds}`,
`${restart.started_at}`, and `${restart.threshold}`, as well as the standard
runtime variables such as `${date}` and `${event}`.

Sermo trusts only a backend or an explicit service identity: systemd's `MainPID`,
Docker's init PID, or an OpenRC pidfile / named `processes.main` selector. If it
cannot identify one principal process safely, it does not guess and emits no
restart notice. The PID and kernel start time (clock ticks since boot) are
kept in the state database, so each process generation produces at most one
notice across daemon restarts, and a clock step after boot (chronyd
`makestep`) does not repeat it. A Sermo
operation is recorded but deliberately not notified during its settling cycle,
which prevents a CLI, Web UI, or automatic Sermo restart from being reported as
external.

Outbound delivery follows normal alert safety: panic mode suppresses it and
dry-run mode delivers only to `wall` notifiers. A notifier template also
receives `SERMO_RESTART_SERVICE`, `SERMO_RESTART_UNIT`,
`SERMO_RESTART_PROCESS`, `SERMO_RESTART_PID`, `SERMO_RESTART_UPTIME`,
`SERMO_RESTART_UPTIME_SECONDS`, `SERMO_RESTART_STARTED_AT`, and
`SERMO_RESTART_UPTIME_BELOW` as structured fields.

`engine.artifact_interval` (default `5m`) is the cadence at which the daemon
inspects installed catalog apps, catalog libraries, and service version/config
artifacts. An app or library profile may set its top-level `interval`; a service
uses its own top-level `interval` for version/config monitors and changed paths.
A service worker may still run more often, but reads the latest shared artifact
sample instead of re-running a version command or filesystem probe each cycle.
A catalog app or library whose file does not answer a stat within
`engine.default_timeout`, as on a dead network mount, or whose version or health
command runs past its timeout, as on a loaded host, reports its watch unavailable
and keeps its last sample: neither says anything about the app itself.
The Web UI Applications list reads the same samples; it runs an app's version
command itself only when no sample exists yet, such as for an app installed
after the daemon started. The internal `artifact:*` samplers only refresh those shared samples: they do
not emit firing/recovered events or notifications. Service operations still run
their normal preflight checks directly.

An installed app whose binary, version or health probe fails fires on the App
dimension. It is an `error` when an active service declares the app in
`apps:` — the service runs a broken program — and a `warning` otherwise. A
service counts as active while its `service`-type check is healthy (any of
them, when it declares several), and until one has been observed. The message states the probe's cause and names the
services, for example `error: exit 127 (want 0): php: error while loading shared
libraries: libicuuc.so.74 (used by active service php-fpm8.4)`.

`engine.backend: auto` detects the init system: probe systemd (`systemctl`
exists, `/run/systemd/system` exists, `is-system-running` usable — `degraded`
counts as usable) and OpenRC (`rc-service` exists, `/run/openrc` exists or
`rc-status --runlevel` works). With exactly one available it is used; with
both, the **active init system wins** (PID 1 / systemd state, else a working
OpenRC) — never mere command presence; with neither, or an unresolvable tie,
startup fails asking for `--backend`, `SERMO_BACKEND` or `engine.backend`.
That is also the override order: CLI flag > environment > config >
auto-detection.
For OpenRC oneshot services whose `status` command cannot report cleanly, Sermo
falls back to `rc-status -a` and trusts the init state.

The daemon's `service` checks read the active units from one shared listing
(`systemctl list-units --type=service --state=active`, or `rc-status --all`),
taken at most every half `engine.interval`, instead of querying each unit on
every cycle. A unit the listing names active passes without its own query; any
other reading — stopped, failed, transitional, or a unit the listing omits
(an OpenRC boot-runlevel service, a systemd alias) — is confirmed with the live
`systemctl is-active` or `rc-service SERVICE status`. A stale listing can delay
a failure verdict by up to half an interval but never report one. Preflight,
operation verification, the gate that decides whether to observe a service
right after an operation, `sermoctl` and a service whose own `interval` is
shorter than `engine.interval` always query live.

Safe service actions (`start`, `stop`, `restart`, `reload`, `resume`) run
without a global concurrency cap. Each service is still serialized by its own
cross-process operation lock (`<engine.runtime>/ops/<service>.lock`), automatic
remediation is rate-limited by the mandatory per-service `policy` block
(cooldown, `max_actions`, backoff), and every action is bounded by
`engine.operation_timeout`.

An optional per-service [`operation_group`](services.md#serializing-related-operations-operation_group)
adds a shared lock under `<engine.runtime>/ops/groups/` for explicitly related
services. Group contention blocks the action before preflight or backend work;
it does not block checks or unrelated services.

`engine.operation_timeout` is the outer deadline for a safe
start/stop/restart/reload/resume/repair. The engine may raise it per service when the resolved
`stop_policy` needs longer: the graceful stop, the signal escalation and 90
seconds for the start and its checks, so a daemon that loads its data before it
goes to the background is not cut off half-started after a slow stop. A `stop` or
`restart` of a systemd unit also covers the unit's `TimeoutStopSec=`:
`systemctl stop` can wait that long before systemd's final SIGKILL, so the
deadline is at least that timeout plus the `stop_policy` budget and 90 seconds
for the start and its checks. With both at the default 90 seconds, a restart
whose stop ran into systemd's timeout used the whole deadline and left the
service stopped. A unit with `TimeoutStopSec=infinity`, or one a day or longer,
keeps the configured deadline, and a hanging `ExecStop=` (which systemd waits
out once more before signalling) is not covered. The same
limit applies to automatic remediation, `sermoctl` actions and web-initiated
operations. An extended operation keeps monitoring alerts and remediation
suppressed while its operation lock is active, even past the usual expiry of
the running marker. When the web UI is enabled, `sermod` also sets the HTTP server's
initial write timeout from the longest resolved deadline — including a watch
probe's check `timeout:`, a `buttons.<name>.timeout`, and an `also_apply`
cascade, which the web runs member by member (each under its own deadline,
with one retry when a member is blocked) — and extends each long action response from the
active configuration after a reload and again when the action returns, so an
operation or a manual probe is not cut off mid-request. The default is `90s`.

`engine.startup_delay` is a non-negative duration that holds the daemon before
it starts its first check cycle, giving the host time to finish booting so
services that are still coming up are not flagged or remediated prematurely. The
wait applies once, on startup, before any worker runs; a shutdown signal during
the wait aborts cleanly without starting any worker. The default `0` disables it.

`engine.reap_own_strays` is startup hygiene for sermod itself: on start, before it
has spawned anything of its own, sermod sends `SIGTERM` to every process left in
its **own** init unit control group. A unit configured `KillMode=process` or
`KillMode=none` leaves the previous incarnation's children there, and each one
keeps holding its descriptors, inotify instances and memory. It runs only when
sermod's control group is a systemd **service** unit — never from a login shell,
where it would share a scope with the operator's own shell — sends only `SIGTERM`,
and emits one event per process signalled. It defaults to on; set it to `false` to
turn it off. See [safety.md](safety.md).

`engine.user_lookup` controls how Sermo turns user/group names into UID/GID
values for runtime process identity:

- `auto` (default): if the binary was built with CGO enabled, Go's `os/user`
  uses libc/NSS, so LDAP/SSSD/NIS-backed users resolve through the host's normal
  identity stack. If the binary was built static with `CGO_ENABLED=0`, Sermo
  first uses the native passwd/group reader and then falls back to `getent
  passwd` / `getent group` so the static binary can still ask the host NSS
  setup.
- `native`: use only Go's `os/user`. With CGO disabled this normally means
  local `/etc/passwd` and `/etc/group`.
- `getent`: prefer `getent passwd|group`, then fall back to native lookup.
- `numeric`: disable name lookup. Numeric UID/GID selectors still work; named
  selectors fail closed and owner columns show numeric IDs when no name is
  available.

`engine.user_lookup_timeout` bounds each `getent` call; results, including
misses, are cached in the running process so normal monitoring does not spawn a
command for every process every cycle. If a name cannot be resolved, Sermo does
not guess: process selectors and `kill_only_if.users` using that name do not
match. Sermo ends getent's options with `--` and accepts a record only when its
name (or UID/GID, for a numeric lookup) is the one asked for, so a name such as
`-A` resolves to nothing rather than to the first record of the database. For critical stop policies, numeric UIDs/GIDs are the most deterministic
form.

`engine.state_cache_size` (default `64M`) sets the SQLite page cache for the
state database (`engine.state`). The state DB accumulates SLA, measurement and
metric history whose indexes grow into the tens of MB; the cache
keeps those hot pages in memory so a per-cycle write burst does not read them back
from disk and stall an interactive `monitor`/`unmonitor` (every statement shares
one connection). Raise it on hosts with a large history and spare RAM (the value
is a byte size with a `K`/`M`/`G` suffix); it is taken from the running daemon's
config and applies the next time `sermod` opens the database (a restart, since the
handle is held open for the daemon's lifetime).

#### Stored history resolution

Sermo keeps one archive per graph window instead of per-minute history for a year.
Every chart draws a fixed number of columns — 120 for the metric charts, 90 for the
SLA strip — so a bucket finer than `window / columns` would be stored and never
displayed. Each archive holds the bucket span its window actually draws, and is
retained just past that window:

| Bucket span | `engine` key | Default | Serves |
|---|---|---|---|
| 1 minute | `retention_1m` | `3h` | the `1h` graphs, and recent-incident detail |
| 5 minutes | `retention_5m` | `30h` | the `24h` graphs |
| 1 hour | `retention_1h` | `216h` (9 days) | the `7d` graphs |
| 6 hours | `retention_6h` | `912h` (38 days) | the `30d` graphs |
| 1 day | `retention_1d` | `8784h` (366 days) | the `1y` graphs and the rolling-year SLA |

Samples for the minute still open are kept in memory and written once that minute
has ended — by the next cycle, by the consolidation pass, or when `sermod` stops —
so each series is written once a minute instead of on every cycle. The daemon's own
graphs and SLA figures include that minute; `sermoctl`, which reads the database,
sees it once written. A `sermod` crash loses at most that minute.

Each archive is consolidated from the one below it, not from the live samples, so a
long daemon outage cannot lose a resolution. **Consolidation is exact**:
availability sums its counters, metrics sum the sample count and total (keeping the
average weighted, never an average of averages) and carry the minimum and maximum
through. A ratio, average or extreme read from the daily archive equals the one
computed from its minute buckets.

Rolling summaries and series include both the bucket containing the requested
start time and the one containing the end time. At one-minute resolution, a
window from 11:00:30 to 12:00:00 UTC includes the 11:00 and 12:00 buckets
when observed. Samples within a bucket cannot be split by their original
timestamps. If the host clock moves backwards, later buckets stay stored
but do not affect the current report.

What consolidation does give up is *when*: past `retention_1m` an incident is
located to its bucket, not to its minute. The count survives — each bucket records
how many one-minute buckets inside it saw a failure — so a window reports "3
affected minutes" however coarse it has become, and the SLA strip colours those
buckets accordingly (see [Web UI](#web-ui)).
For the exact timestamp of an old incident, use the event/activity feed, retained
separately by `engine.retention_events` (default `720h`, 30 days).

`engine.rollup_interval` (default `5m`) is how often `sermod` consolidates and
prunes. Keep it well under `retention_1m`: the per-minute archive is the source
every coarser one reads, and its prune is floored at the consolidation watermark
(less the two trailing buckets each pass re-consolidates), so a slower cadence or a
retention shorter than the next archive's two buckets delays reclaiming space
rather than losing history. A pass consolidates an archive only once the archive
below it has started a new bucket: the 5-minute and hourly archives follow every
pass, the 6-hour archive follows the hourly one and the daily archive the 6-hour
one, so those two stop rewriting every series every few minutes. The `24h` and
`7d` windows are therefore at most one interval behind the live samples, the
`30d` window up to an hour and the `1y` window up to six hours; the `1h` window
reads per-minute buckets and is immediate. A `sermod` restart consolidates every
archive on its first pass.

Raising a retention costs proportionally more disk at that resolution. `sermod`
reads the retentions and `engine.rollup_interval` at startup only, so a changed
value needs a restart, not a configuration reload: a lowered retention then prunes on
the first maintenance pass. `sermoctl state compact` applies the configured
retentions at once, and performs the `VACUUM` that reclaims the freed pages.

Each series' name (its service, check and metric) is stored once and its buckets
refer to it by number, so a long service or check name costs the same as a short one.
Archive maintenance seeks to each series' buckets instead of carrying secondary
`(res, bucket)` indexes. A complete ladder with the default retentions holds about
1270 buckets per series: budget some 65 KiB for each metric and 30 KiB for each
availability series, plus normal SQLite/WAL headroom.

A database written by a release that repeated the name in every bucket is converted
once, when `sermod` starts and before it begins monitoring. `sermod` logs `converting
stored history to the current layout`, then `converted stored history` with the rows
moved and the time taken. Allow it, and the `VACUUM` described below that follows it,
free disk space of about one and a quarter times the database. The conversion is one
transaction: if it is interrupted or fails, `sermod` logs why, keeps monitoring
without the earlier history in its graphs and tries again at its next start.
`sermoctl` never converts, because the `sermod` still running may be the release that
writes the earlier layout; until `sermod` has restarted, `sermoctl sla` and
`sermoctl state compact` say so and stop. Going back to
the earlier release works, but it starts its graphs and SLA figures empty; the
history is not lost, and updating again joins both stretches.

Opening the database drops the tables and indexes earlier releases created and
the current layout no longer uses (such as the per-sample history tables), which some
long-lived hosts still carried as most of their file. At startup `sermod` then
rewrites the database once with `VACUUM` when
at least a quarter of its pages are free and they add up to at least 16 MiB,
logging `compacted state database` with the size before and after. Below that,
SQLite reuses the free pages as history grows.

The write-ahead log (`sermo.db-wal`) is copied into the database every 8000
pages, about 32 MiB, instead of SQLite's default 1000: each cycle rewrites the
page holding every series' newest bucket, and a larger log lets one copy cover
several cycles. Budget up to 32 MiB for that file; it is truncated back to that
size after a larger transaction.

When `sermoctl daemon reload` asks the running daemon to reload, `sermod` reads
the configuration from the path passed to `sermod run --config` (the same file
`sermoctl` uses). `sermod` validates the new config, rebuilds its service
workers and host watches, and swaps them in without restarting the process.
Per-service runtime state is preserved across reload: monitoring cycle counters
and the watched-file and app-version baselines for `changed:` conditions stay in
memory, while
remediation cooldown/backoff and rule `for`/`within` windows are also persisted
in `engine.state` and survive a full `sermod` process restart. A `process`,
`process_policy` or `unowned_processes` watch keeps in memory what it already
reported for each PID, so a reload does not report those PIDs again unless its
`check` changed, and a `file` watch keeps the baseline of each path, so a
file already over its threshold is not reported again; a `sermod` restart
starts over. What the reload interrupts (a hook, a notification, a kill still in
its grace period) counts as not reported: the new generation does it again from
the start. Invalid config, or
a config with no included services or watches, is rejected and the current
generation keeps running; a `reload` or `error` event is recorded. Reload does
not repeat `startup_delay` and does not mark `/readyz` as shutting down. A reload
during the startup wait keeps only what is left of it, and a reload before every
target has completed its first cycle keeps `/readyz` at `starting` until the new
generation's targets have reported.

`engine.runtime` and `engine.state` are process-lifetime resources: they contain
the daemon singleton/operation locks and its open persistent store. Changing
either requires a full `sermod` restart; a configuration reload rejects that
change and leaves the current generation running.

The `web` block is also startup-only: its listener address/port, authentication
and guest policy are installed on the HTTP server when `sermod` starts. Change
those settings with a full restart; a configuration reload rejects them rather
than leaving the old web access policy active.

`engine.interval` remains reloadable and immediately reschedules services that
inherit the global cadence. `engine.operation_timeout` is also reloadable; web
action responses extend their deadline from the active configuration, including
a resolved per-service `stop_policy` timeout. Per-service CPU rate baselines are
reset only when a service is removed from the running config; persisted metric
and event history remains in `engine.state` until the configured retention prunes
it or an explicit `sermoctl state compact` runs.

Trigger a daemon configuration reload with:

```sh
sermoctl daemon reload
```

Installed service managers expose the same in-place reload through their native
interface:

```sh
systemctl reload sermod  # systemd
rc-service sermod reload # OpenRC
```

Both send `SIGHUP` to the init-tracked `sermod` process; they validate and swap
the configuration in place rather than restarting the daemon. As with
`sermoctl daemon reload`, an invalid configuration leaves the current generation
running and is reported in Sermo's event log and daemon log. A YAML error names
the file, line, column and fault without quoting the file's lines, which can hold
a webhook or a token: the event reaches every `event_notify` target. `sermod` claims
`SIGHUP` as soon as it starts: a reload requested while it is still building
its workers (for example a `systemctl reload` right after a start) is applied
once startup completes, and several such requests coalesce into one reload.

Only one `sermod` instance may run per `<engine.runtime>` directory (default
`/run/sermo`). At startup it takes an exclusive lock on
`<engine.runtime>/sermod.lock`; if another instance already holds it, the new
process logs a warning, exits with status **1**, and does not start a second
monitor loop.

The daemon writes `<engine.runtime>/sermod.pid` (default `/run/sermo/sermod.pid`,
mode `0600`) at startup to make `sermoctl daemon reload` reliable. Before signalling, the CLI
checks that the PID runs the `sermod` installed alongside this `sermoctl`, as the
calling user (root may reload any account's); a pidfile left behind by a killed
daemon whose PID now belongs to another program is skipped, never signalled. If
no pidfile names a live
`sermod`, `sermoctl daemon reload` falls back to locating the running `sermod`
process by name — a native scan of `/proc`, no external `pidof`/`pgrep` needed —
and applies the same executable check to each candidate.

While the dashboard requires authentication, the daemon also writes
`<engine.runtime>/web.token` (mode `0600`, removed when it stops): the admin
credential `sermoctl` uses to reach the web API, which hashed passwords cannot
supply. See [Hash formats](#hash-formats).

`sermoctl daemon reload` reloads `sermod`'s own configuration (as above).
`sermoctl reload <service>` is a different operation — it reloads *that service*
in place through the engine (preflight → reload → health). How a service reloads,
including the `reload:` block that lets Sermo signal a service when its init unit
has no reload, is documented in
[services.md](services.md#reload-on-config-change-reload_on_change).
If neither the init backend nor a valid `reload.command`/`reload.signal`
fallback can reload the service, `sermoctl reload <service>` is rejected before
execution.

### Per-service interval

`engine.interval` sets the default for every service. A service may override it
with its own top-level `interval`, so cheap services can be checked often and
expensive ones rarely without changing the global default:

```yaml
name: nginx
interval: 10s            # optional, default engine.interval; positive duration
watches:
  http:
    check: { type: http, url: "http://127.0.0.1/health", expect_status: 200 }
```

The override governs the whole worker cycle for that service (its checks, rules
and remediation), exactly like the global interval — only its cadence differs.
Window counts (`for`/`within` with `cycles`) are therefore counted in that
service's own cycles; duration windows use wall-clock elapsed time between those
observed cycles. Worker starts are still spread across one global interval so a
fleet of services does not all probe on the same tick.

### Operator buttons (`buttons:`)

A service may declare **operator buttons**: named commands the dashboard offers
as explicit admin actions next to the built-in verbs. Pressing one confirms,
runs the exact configured argv (never a shell) bounded by its timeout, records
an action event with the outcome, and shows the command's first output line.
Buttons are manual by definition, so `dry_run` does not gate them — pressing
one is the operator acting, not the daemon deciding.

```yaml
buttons:
  flush-queue:
    label: "Flush queue"          # button text; defaults to the entry name
    command: [/usr/sbin/exim, -qff]
    timeout: 5m                    # optional; defaults to the operation timeout
```

Button names use lowercase letters, digits, `-` and `_` (they ride the API
path). Only the name and label reach the browser; the command stays
server-side, admin-only, behind the same CSRF and generation gates as every
action. `sermoctl button SERVICE BUTTON` presses one from the command line
through the same daemon request.

### Per-check interval

An individual check may run **less often** than the worker cycle with
`interval`. The worker keeps ticking at its resolution; the check runs every
`round(interval / resolution)` cycles and **reuses its last result** between
runs, keeping check caches and rule windows complete. On startup, reload or any
config change that introduces a check, Sermo runs it once immediately when no
cached result exists, then applies the configured cadence. The cycle that
observes a finished operation (a remediation, or a manual start or restart from
`sermoctl` or the dashboard) also runs every check, whatever its interval, so no
rule acts on a reading taken before the operation: a library check from just
before a manual restart would otherwise drive a second restart. The first cycle
that runs checks again after one that ran none (monitoring paused, an operation
in progress, or a unit found inactive while Sermo only observed) does the same.

```yaml
interval: 30s            # the service resolution (or engine.interval)
watches:
  http:
    check:
      type: http
      url: "http://127.0.0.1/health"   # runs every cycle (30s)
  version:
    interval: 30m                       # runs every 60 cycles (30m / 30s)
    check:
      type: command
      command: ["/usr/bin/nginx", "-v"]
```

A watch takes its own settings (`interval`, `for`, `clear`, `then`, `policy`,
`dry_run`, `monitor`, `enabled`) beside `check`. Nothing reads them inside the
`check` block, and `sermoctl config validate` warns about the ones it finds
there. Two cases differ: the `for` of a `process` check is the age of the process,
and a service watch without `then`, or with a service action, also reads
`interval` and `enabled` inside `check`.

A per-check `interval` **cannot be shorter than the resolution** and should be a
**multiple** of it. If it isn't, the daemon rounds it to the nearest multiple
(at least one cycle) and **logs a warning at startup** — it never fails to start.
A service check whose reading came back unavailable runs once more on the next
cycle, whatever its interval, and then returns to it.

For a GlusterFS service, `gluster_cluster` is a local service watch that uses
the already configured `gluster` client to check peer membership, volume and
brick availability, self-heal daemons, and optional pending-heal limits. See [the check reference](rules.md#gluster-cluster-gluster_cluster) for its full contract.

```yaml
watches:
  cluster:
    interval: 2m
    check:
      type: gluster_cluster
      peers: [node-b, node-c]
      volumes:
        images:
          bricks: 3
          self_heal: true
          max_heal_entries: 0
          max_split_brain_entries: 0
```

## Web UI

The daemon can serve a small web dashboard to view services and watches.
Admins can monitor/unmonitor both, mute their notifications or one notifier
for a while (see [Notification mute](cli.md#notification-mute)), and can
start/stop/restart/reload/resume/repair services over the same safe operation
engine the CLI uses.

The page keeps one sticky bar — the host name with its uptime and the daemon's
state, a search that opens any service, watch, application, library or mount by
name (`Ctrl K`), refresh and a menu — over one page that stacks every
section. The daemon's state is an icon: a pulse while it runs, and a clock, a warning sign or
a power sign with the word **starting**, **panic mode** or **stopping** beside
it otherwise; its tooltip carries the detail, such as the startup progress.

**Last activity**, **Last checked** and the Events **Time** column show elapsed
time without an “ago” suffix. Seconds are shown up to five minutes; older
timestamps show whole minutes (for example, `2h 3m`). **Last activity** shows
`—` once the event is more than 15 days old; **Last checked** and Events keep
showing older ages. These ages advance on screen even when auto-refresh is
stopped; they do not trigger new checks. Hover over a time for the exact UTC
and local timestamp. The exact UTC timestamp also remains available to screen
readers.

Event labels describe the outcome: **Recovered**, **Restart completed**,
**Restart blocked**, **Restart failed**, or **Dry run**. Recoveries are green;
their former grade appears as neutral **Previous incident severity** context.
A rule's recovery means **Rule condition cleared**, limited to that named
rule; it does not confirm a restart or the health of the whole service.
Blocked actions are amber, failures red, and simulations neutral; their
messages give the reason. Alerts show their current severity. Event details and
Last activity use the same colours; on phones the label moves into the message
so the outcome and reason remain visible. Historical events and notification
severity retain their original values.

Each lifecycle button draws its glyph in its own colour: start green, stop
red, restart orange and reload blue. The power button takes the colour of the
action it shows. The colour only identifies the action; the outcome marks
below draw a ring around the button.

Service action buttons mark only current operation forecasts. A past failure
does not leave a red or amber mark on a restart, reload, power or pause/resume
button. Immediate operation feedback still reports failures and blocks.
For a service or container whose backend reports it inactive, the power button
shows the play icon and **Start** label. It still sends the guarded `restart`
operation, including its confirmation and residual-process checks.
**Last operation (history)** keeps the original result with its timestamp;
expand it to read the recorded status and message. A later recovery or an
active service does not rewrite that historical result as success.

| Section | Tile that leads to it | Panels |
|---|---|---|
| **Sessions** | Sessions | SSH terminals, tmux/screen sessions, SMB connections and running database statements |
| **Services** | Services | services, containers, virtual machines, runtime locks |
| **Watches** | Watches | every watch, grouped by system, storage, network and security |
| **Mounts** | Mounts | mount units |
| **Software** | Software | installed applications and libraries |
| **Events** | Events | the event log |
| **Notifiers** | — | the configured notifiers |
| **Daemon** | CPU, Memory, Swap and Load | the daemon, its engine settings and its metrics |

The sections follow each other in that order and all of them are always on the
page; a section with nothing to list is left out, together with its tile. The
overview tiles are both the host's vital signs and the shortcuts: a tile scrolls
to its section and opens it when it was collapsed. They always fill whole rows:
one on a desktop, two on a tablet or a phone. A tile counts the targets in its
section and takes the colour of the worst state among them. Each line of
**Needs attention** goes further than a tile: it opens the panel that holds the
problem with the matching filter applied, clearing any other filter that panel had. Its counter and the browser tab prefix
count **groups** of notices; each line gives the number of affected items in
that group. One item can appear in more than one group. The
menu holds auto-refresh, browser notifications, keyboard shortcuts and, for
administrators, **reload config**, **compact state** and **panic mode**.
Browser notifications announce a target that starts failing while the tab is
hidden. A hidden tab keeps refreshing at the auto-refresh interval only while
they are on; with auto-refresh stopped there are none.

In an expanded service, **Checks** and **Rules** are disclosures that open with
a click, tap or keyboard. They start collapsed on phones and open on wider
screens. A phone keeps the check name, state and diagnostic message visible
when Checks is opened; Rules lays out each rule vertically with its type,
action, condition, window, progress and state. Diagnostic messages and complete
rule definitions remain available at every width. Refreshing an open service
preserves its disclosure choices.

When an active service declares exact `processes:` identity (`exe` plus `user`),
`restart` first verifies that at least one live process still matches that
identity. If the init backend says the unit is active but Sermo cannot match the
configured executable/user, the restart is blocked before stop/start so a bad
daemon binary path cannot make Sermo act on an untrusted service identity.

The dashboard forecasts from the monitor's latest cycle what an action on an
active service would record before anyone presses it, and draws a ring around
its button. An amber ring with `!` means the action would be **blocked** before
acting and leave the service as it is; a red ring with `✕` means it would
**fail**. A forecast that changes pulses three times, and the tooltip and the
screen-reader hint give the reason. Restart
turns amber when the identity check above would refuse it, and Reload turns red
when it would run and then fail its health check, because only a process that
matches the configured executable and user proves the reloaded daemon healthy.
Both happen when a unit runs the daemon as `root` while the catalog selector
expects its packaged user; Reload alone when the running binary was replaced on
disk (restart instead). Override the selector's user variable to clear the
first case (the Grafana Alloy profile reads `variables.user` on systemd and
`variables.openrc_user` on OpenRC):

```yaml
# /etc/sermo/services.local/alloy.yml
name: alloy
variables:
  user: root
```

A service normally resolves to a systemd/OpenRC unit. It can instead declare a
per-service `control:` target for non-init resources: `control.type: libvirt`
for QEMU/libvirt VMs or `control.type: docker` for Docker containers. Those
targets still use the same locks, guards, preflight checks and operation
timeouts; see [services](services.md#control-docker--docker-containers).

The **Software** section lists **installed applications** (catalog
app daemons whose binary is present) and **installed libraries** (catalog
library files whose `preflight.file` is present). Both inventories show name and
short version when available; an app `health` command, when configured, decides
OK/error from its exit code before the version command is considered. If no
`health` command is configured, the `version` command is the fallback probe
while fetching the displayed version.

The lists are sortable by name or version; applications can also be sorted by
category. Expanding a row reveals the category, full version string, file
location and permissions. When a version is
inherited through `version_from`, the API row includes `version_source` with the
provider app name. Services, applications and libraries can be filtered and
grouped by their top-level `category` metadata field. Services and libraries
keep the category in their details and group headings instead of a table column;
mount units likewise keep their group filter and headings without a Group column.
Applications hide their Category column while grouped and restore it when
ungrouped, where the screen has room for it. The same data is available
from `sermoctl apps`, `sermoctl libs`, `GET /api/applications` and `GET
/api/libraries`. The dashboard caches each inventory for up to 5 minutes, so
auto-refreshes do not rerun every version probe. Each row shows when those
version/status probes actually ran; serving a cached response does not advance
that sample time.

**The web UI is only activated when `web.port` is explicitly defined.** If the
`web:` block is omitted, or if a `web:` block is present without a `port` key
(even if other keys such as `address` are set), the HTTP server is not started.
At startup `sermod` logs a warning: "web ui disabled; no port will be opened".

```yaml
web:
  address: 127.0.0.1        # optional, default 127.0.0.1 (loopback only)
  port: 9797                # REQUIRED to activate the web UI (9797 recommended)
```

`address` accepts a hostname or an IPv4/IPv6 literal. Write IPv6 literals
without URL brackets (for example, `address: "::1"`); Sermo adds the brackets
when it builds the listener and API endpoints.

- **Activation rule:** the web UI ("servicio web") is **not started** unless
  `web.port` is present and valid. Omitting the key (or the whole `web:` block)
  leaves the dashboard disabled; `sermod` logs the exact reason at startup.
- **Bind failure:** `sermod` binds the listener before it logs
  `sermod web ui listening`. When the address cannot be bound (the port is
  taken, or `address` names an interface that is not up yet) it logs
  `web ui cannot listen` with the error, keeps monitoring, and tries again
  every 30 seconds; the `listening` line appears once the bind succeeds. The
  dashboard, its API and `sermoctl` calls through it are unavailable until
  then.
- **Recommended port: `9797`.** It is easy to remember and avoids the common
  monitoring ports (`9090` Prometheus, `9093` Alertmanager, `9100` node-exporter,
  `3000` Grafana, `8080`).
- The default address is **loopback (`127.0.0.1`)**. Set `password_file`
  before enabling `port`. With neither credential file configured and
  `guest` off, any local user who can reach the dashboard has administrator
  access. The installed `sermo.yml` leaves `port` commented out.

### Sessions panel

The heading counts verified sessions and sampled database statements, followed
separately by notices about unavailable sources, attribution issues or empty
terminal servers. For example, **Sessions 7 · 2 notices** has **9 rows**. The
type filters count rows, including notices, so their counts add up to **all**;
search results also state how many rows they show. The Sessions overview tile
counts sessions and statements only. Database queries use the same distinction
between statements and source notices in their subheading.

The dashboard's **Sessions** panel lists, for the whole host:

- interactive SSH terminals of SSH services, and tmux/screen sessions from
  [`terminal_sessions`](rules.md#terminal-sessions-terminal_sessions) checks,
  with idle time and process-tree CPU, memory and IO; an administrator can close
  one verified row (see [safety](safety.md));
- SMB connections from [`smb_sessions`](rules.md#smb-sessions-smb_sessions). A worker may
  serve several logins. Closing its row disconnects all of them.
- the statements each [`db_queries`](rules.md#running-database-statements-db_queries)
  watch last sampled (the catalog `mysql`, `mariadb` and `postgres` services
  ship one): engine, user, database, session ID, command/state, running time,
  thread CPU, total CPU, memory and IO read/write, longest first. Click anywhere on the row, except
  its action button, or use the user toggle with the keyboard to read the
  redacted SQL across the full table width, together with the source service and
  check, client, query ID when available and sample time. Details omit fields
  already visible in the summary columns. As the viewport narrows on tablets
  and phones, fields from hidden columns appear in the expansion automatically.
  MySQL and MariaDB show the connection ID separately from the reported OS thread ID
  (TID); PostgreSQL shows its backend PID. Missing thread IDs remain unknown.
  Truncated SQL is labelled. The expansion follows the exact statement through
  refresh, sorting and filtering; a replacement statement or an expired sample
  closes it. Statements without an exact identity close on the next refresh.
  On phones, the summary keeps the user, running time and action, with all other
  fields available in the expansion.
  A duration-only watch marks a statement past `min_duration` as long. With
  resource thresholds, `min_duration` only gates evaluation; a matching resource
  highlights the row without marking it as a duration incident. Incomplete
  sampling or missing required readings mark the SQL source as partial, even
  when another statement already exceeds its threshold;
  see [per-statement resource thresholds](rules.md#running-database-statements-db_queries).
  For a local server (Unix socket or loopback), CPU and IO are what the statement's
  own thread (MySQL/MariaDB, read under `/proc/<pid>/task/<tid>`) or backend
  process (PostgreSQL) used since the previous sample. **CPU thread** (`cpu_thread`)
  is relative to one logical CPU: 100% means the thread occupied a whole CPU.
  **CPU total** (`cpu`) is that same usage as a share of all host CPUs; on a host
  with eight logical CPUs, 100% thread CPU equals 12.5% total CPU. Both need two
  samples (`cpu_ready`); an unknown reading shows a dash, while a measured idle
  thread shows 0%. IO is storage bytes per second (MySQL/MariaDB write mostly from
  background threads, so a statement's write rate is usually low); memory is
  MariaDB's per-connection `MEMORY_USED`
  or the PostgreSQL backend's resident memory. CPU, IO and PostgreSQL memory
  require a local server and a thread that belongs to the server's own executable
  (`mysqld`, `mariadbd`, `postgres`) — a containerized server reached over
  loopback reports ids from another PID namespace. MariaDB reports connection
  memory through SQL, including remotely. MySQL reports no
  per-connection memory, and MySQL thread CPU and IO need read access to
  `performance_schema.threads`. On a service watch, an
  administrator can **cancel** a statement or **close its connection**; Sermo
  re-reads the target and refuses if the statement changed or ended
  ([contract](safety.md#database-statement-kills)).

Closing or killing any session shows its progress in place, like a service
operation: the row reads `closing…` or `killing…` from the confirmation until
the next sample no longer lists it, and a statement the server is already
stopping (`Killed`) reads `killing…`.

Every source also reports its state: `collecting` before its first sample (or
when the sample is stale), `unavailable` with the reason when the database or
multiplexer could not be read or the service is not active. The panel never
opens a database connection itself: it reads the daemon's published samples.
`sermoctl sessions` prints the same inventory ([cli](cli.md#sessions)).

### Authentication

Set hashed credential files on the `web` block for HTTP Basic auth with two
roles:

```yaml
web:
  port: 9797
  password_file: /etc/sermo/credentials.env        # admin: read + actions
  guest_password_file: /etc/sermo/guest-credentials.env # optional: read-only login
  guest: true                  # optional: allow anonymous read-only access
```

- **admin** — full access. Granted by a hash in `password_file`.
- **guest** — **read-only**: can view everything but every action (a `POST`) is
  refused with `403`. Granted by a hash in `guest_password_file`, and/or to anyone when
  `guest: true` (anonymous read-only). Process **command lines are redacted to
  the executable** for guests (service process trees, mount blockers and watch
  hook commands, which are shown after `${env:…}` expansion): arguments can
  carry secrets that only admins should see.

#### Credential files

Credentials come only from **files**, so neither `sermo.yml` nor the credential
file contains a readable password. A secrets manager or configuration tool can
provision the hashed file:

```yaml
web:
  port: 9797
  password_file: /etc/sermo/credentials.env
  guest_password_file: /etc/sermo/guest-credentials.env
```

- The file holds **one credential per line**. Blank lines and lines starting
  with `#` are ignored; surrounding whitespace and the trailing newline every
  editor adds are stripped. A file with no usable credential is a configuration
  error rather than an empty password.
- **Any** credential in the file grants that file's role. That is how a password
  rotates without a cut, and how each operator gets their own.
- A **relative** path resolves against the directory holding `sermo.yml`, like
  the `paths.*` directories. `${env:...}` works in the path as anywhere else.
- A key the `web` block does not document is rejected, the retired `password`
  and `guest_password` included. A misspelt `password_file` therefore never
  leaves the dashboard open, and a readable password cannot be reintroduced
  into `sermo.yml` by mistake.
- If the file cannot be read, `sermod` **refuses to start** (exit `78`, the
  standard configuration-error code) and logs the reason. It never falls back to
  an open dashboard. `sermoctl` still runs, and `config validate` reports the
  same message.
- The credential keys may sit under an [`os:`](services.md#os-specific-blocks-os)
  selector. A listening `web` block whose selector names them for other systems
  and has no branch for this host is a configuration error rather than an open
  dashboard: add a `default` branch, or an empty branch for this system if the
  dashboard is meant to be open here.
- Keep the file readable by the daemon user only (`chmod 0600`). Hashes remain
  sensitive authentication data and should be treated as such. `sermod`
  logs a warning at startup when the file is readable beyond its owner.

#### Logging in

Browsers log in on the **`/login` form**: one password field
(`autocomplete="current-password"`), no username. The password alone decides
the role, so there is nothing else to ask, and a password manager such as
Bitwarden fills and saves it like any other login form. Opening the dashboard
(`/`) without a session sends you there.

A correct password starts a **session**: an opaque random cookie
(`sermo_session_<hostname>`, `HttpOnly`, `SameSite=Lax`, `Path=/`) that carries
the role it granted. The host identity in its name keeps two dashboards reached
on one host name — `localhost:9797` and `localhost:9798` through SSH tunnels —
from overwriting each other's login. It lasts `web.session_ttl` (default `12h`):

```yaml
web:
  port: 9797
  password_file: /etc/sermo/web.passwords
  session_ttl: 8h          # how long a dashboard login lasts (default 12h)
  public_url: "https://ops.example.com/sermo"
```

- Sessions live in the daemon's memory: restarting `sermod` logs everyone out,
  and a password manager logs you back in with one click. A reload keeps them.
  Logging in again replaces the browser's previous session.
- The cookie is marked `Secure` when the request reached Sermo over https: the
  proxy sent `X-Forwarded-Proto: https`, or the request names the host of an
  `https://` `web.public_url`. Sermo serves no TLS itself, so opening
  `host:9797` directly still works. Redirects are relative, so the form works
  however the dashboard is reached, including under a reverse-proxy path.
- **log out** in the top bar's menu ends a form session. It is offered only for one:
  the server cannot make a browser forget a cached Basic credential.
- Every password attempt counts against its client — on the form and as HTTP
  Basic auth alike — from the moment it starts, and only an admin success
  clears the count; a guest success gives back its own attempt and keeps the
  earlier ones, so the guest password is no way around the limit on the admin
  password. After **5 attempts that did not succeed in 15 minutes** the client is
  refused (the form answers `429` with `Retry-After`) until that window ends, and
  more than five simultaneous attempts are refused even with the right password,
  so a burst of guesses cannot slip in under the limit. The runtime token
  `sermoctl` sends as Basic auth is outside the limit: it spends no attempt, and
  a lockout does not refuse it. The client is the peer
  address, or, with `web.trusted_proxy: true` and a loopback peer (the reverse
  proxy on this host), the address the proxy appended to `X-Forwarded-For`, so
  one guesser cannot lock out everyone behind the proxy. Without that option the
  header is ignored: a direct local client or an SSH tunnel is a loopback peer
  too, and could otherwise pick a fresh key for every guess or spend another
  operator's attempts. Only a valid IP address from the last forwarded hop is
  accepted; malformed values fall back to the peer. Addresses are normalized, including
  IPv4-mapped IPv6, so alternate spellings share the same attempt counter.
- The form only accepts a POST the browser marks as same-origin
  (`Sec-Fetch-Site`), or, from a browser that does not send that, one whose
  `Origin` names this server (`Host`, `X-Forwarded-Host` or `web.public_url`),
  so another site cannot log a browser in. Every login, good or bad, is written
  to the access log (`engine.access`) without the password, and to the daemon
  log with the validated client IP address, never raw forwarded-header text.
- A notification's link to a row (`#…`) survives the detour through the form.
- `web.login_message` adds a short note under the host name on the form — say
  `"Producción · solo sysadmins"`. It is one line of plain text (at most 200
  characters, no markup: the page is served before anyone logs in), read when
  `sermod` starts like the rest of the `web` block.
- A guest password starts a read-only session; an anonymous guest escalates by
  following **log in** in the top bar.

**HTTP Basic auth keeps working** for API clients: `sermoctl` (with the runtime
token), `curl -u any:PASSWORD` and scripts send the password on every request,
with any username. Browser login uses only the **`/login` form** and its session
cookie. A request that carries a valid session cookie is that session: a Basic
header it also carries is not checked and spends no attempt.

Sermo never answers with a `WWW-Authenticate` challenge: the JSON API and
`/api/stream`, the Server-Sent Events channel the dashboard keeps open, get a
plain `401`. The stream reconnects on its own every five seconds, and when those
replies carried the challenge the browser raised a modal password box at an
operator who was only reading. The dashboard handles a bare `401` itself by
going to the login form. A client that sets neither `Sec-Fetch-Mode` nor
`Accept` is treated as an API caller, except on `/`, which always sends a person
to the form.

#### Hash formats

A credential may be stored **hashed**, so the file never holds a password anyone
can read — the `/etc/shadow` model, with no decryption key to provision:

```text
# /etc/sermo/secrets/web.pass
$2a$12$K3JqR7uH...                          # ana
$sha256$c2FsdA$9b74c9bd...                  # provisioning
```

`sermoctl web hash-password` writes the line for you:

```console
$ sermoctl web hash-password --name ana >> /etc/sermo/secrets/web.pass
Password: ****
Repeat:   ****

$ sermoctl web hash-password --generate      # a generated secret, shown once
secret: X7KGiJqO-stXR3W1dlWLqzguYt-TJkZYCgiP2hP0XcA
$sha256$i6xhXZ6zQlQpysyEusOo4A$2PnStYnKgGXhXLNqy2a/gEBn5EuBv9HmWOZjVJigIys

$ printf '%s' "$PASS" | sermoctl web hash-password --stdin
```

The interactive prompt turns terminal echo off while you type; interrupting it
(Ctrl-C) restores echo before `sermoctl` exits with status `130`.

- **`$2a$` / `$2b$` / `$2y$` (bcrypt)** is for a password a **person chose**: it
  is deliberately slow, which is what makes a stolen file hard to crack. `--cost`
  sets the work factor (default 12).
- **`$sha256$`** is for a **generated** secret (`--generate`). Verification costs
  microseconds instead of a quarter second; against a 256-bit random secret there
  is nothing to guess, so the hashing cost buys nothing. Do not use it for a
  password a person invented.
- A line starting with `$` is always read as a hash. An **unrecognized** `$...$`
  format is a configuration error, never a literal password — a mistyped hash
  must not silently become the password itself.
- A non-comment line that does not contain a supported hash is a configuration
  error. Plaintext credentials are never accepted. On a hashed line, anything
  after the hash is a comment.
- A single source holds at most **64** credentials: every failed attempt is
  checked against all of them.
- Verification results are cached briefly, so the bcrypt cost is paid once per
  credential rather than on every request. A burst of wrong passwords evicts
  other cached failures first, never a cached correct password.
- Credentials are read **when the daemon starts**, not on `sermoctl daemon
  reload`: editing the file takes effect on the next `sermod` restart. Adding the
  new credential before removing the old one is still what rotates without a cut.

Because a hash cannot be turned back into a password, `sermoctl` cannot send one.
It authenticates with the **runtime token** `sermod` writes to
`<engine.runtime>/web.token` (mode `0600`, removed when the daemon stops), which
grants admin access to whoever can read it. `sermoctl` resolves its credential in
this order:

1. `$SERMO_WEB_PASSWORD` — needed for a remote daemon, or when running as a user
   that cannot read the token.
2. `<engine.runtime>/web.token`, when `web.address` is this host: loopback, a
   wildcard or an address of one of its interfaces.

These requests never use `HTTP_PROXY`: a credential goes straight to the daemon,
and a wildcard `web.address` is dialed over loopback.

The **password**, not the username, selects the role — on the `/login` form, or
as the HTTP Basic password with any username; passwords are compared in constant
time. With `guest: true` the dashboard loads read-only without logging in, and a
**"log in"** link (`GET /login`) opens the form to escalate to admin. The UI
hides the action buttons for guests; the API enforces it regardless. When no
password/guest is set, auth is disabled (open) and the daemon **logs a warning**
at startup. `GET /api/whoami` reports the caller's role.

In **open mode**, and with `guest: true`, a request needs no credential, so the
server additionally validates the request `Host` header (DNS-rebinding
protection): `localhost`, IP-literal Hosts, the bind address and the host of
`web.public_url` are accepted, any other DNS name is refused with `421`. A rebound
hostile page necessarily presents its own domain in `Host`, while direct browsing
by IP or localhost is unaffected. If such a deployment sits behind a proxy that
forwards another hostname, list it explicitly:

```yaml
web:
  port: 9797
  allowed_hosts: [dashboard.internal]   # extra Host names accepted without a credential
```

When every request needs a password the check does not apply — a rebound origin
cannot attach Basic credentials, and proxies keep whatever `Host` they use. Plain
`/livez` and `/readyz` probes are always exempt.

`public_url` is the address operators open this dashboard at — the proxy's
address, or the host name and port on a private network. Notifications link to
it ([Notifications](#notifications)): an absolute `http://` or `https://` URL,
optionally under a proxy path, without a query or fragment.

```yaml
web:
  port: 9797
  public_url: "http://web01.example.com:9797"   # notifications open the failing row here
```

### Behind a reverse proxy (required to expose it)

The web server speaks **plain HTTP only** and binds to loopback by default. To
reach it from anything but the local host, **put it behind a reverse proxy**
(nginx, Apache, …) that terminates **TLS** — do **not** widen `web.address` to a
public interface. Keep Sermo on `127.0.0.1` and let the proxy be the only client:

```yaml
web:
  address: 127.0.0.1   # leave on loopback
  port: 9797
  password_file: /etc/sermo/credentials.env
  trusted_proxy: true  # the proxy below sets X-Forwarded-For
```

**nginx** (TLS in front, proxy to loopback):

```nginx
server {
    listen 443 ssl;
    server_name sermo.example.com;
    ssl_certificate     /etc/ssl/certs/sermo.crt;
    ssl_certificate_key /etc/ssl/private/sermo.key;

    location / {
        proxy_pass         http://127.0.0.1:9797;
        proxy_set_header   Host $host;
        proxy_set_header   X-Forwarded-Proto $scheme;
        proxy_set_header   X-Forwarded-For $remote_addr;
    }
}
```

**Apache** (`mod_ssl` + `mod_proxy` + `mod_proxy_http`):

```apache
<VirtualHost *:443>
    ServerName sermo.example.com
    SSLEngine on
    SSLCertificateFile    /etc/ssl/certs/sermo.crt
    SSLCertificateKeyFile /etc/ssl/private/sermo.key

    ProxyPreserveHost On
    ProxyPass        / http://127.0.0.1:9797/
    ProxyPassReverse / http://127.0.0.1:9797/
</VirtualHost>
```

Notes:

- The proxy and the dashboard share an **origin**, so the `X-Sermo-Csrf` header and
  Sermo's own admin/guest auth keep working through it — the browser forwards the
  session cookie and any `Authorization` header. Have the proxy send
  `X-Forwarded-Proto` (or set `web.public_url` to its `https://` address) so the
  session cookie is `Secure`, and `X-Forwarded-For` with `web.trusted_proxy:
  true` so failed logins are counted per browser: Sermo reads the last hop,
  the one the proxy itself added (Apache's `mod_proxy_http` appends it by
  default). Without `trusted_proxy`, every client the proxy forwards shares one
  login counter. You can rely on Sermo's roles, add the proxy's own auth
  (basic/OIDC/mTLS) on top, or both. With the proxy's own Basic auth, drop the
  header it consumed so Sermo does not check the proxy's password as its own:
  each check before a session exists is a failed attempt for that client. Use
  `proxy_set_header Authorization "";` in nginx, or
  `RequestHeader unset Authorization` (`mod_headers`) in Apache.
- Redirect HTTP→HTTPS at the proxy and let it handle certificates (Sermo has no
  native TLS). Restrict access there too (allow-lists, SSO) if needed.
- Never publish port `9797` directly; only the proxy should connect to it.

### Inside another program

A program that manages several servers can show this dashboard as one of its own
pages. `sermoctl web page` prints the page of the installed version, so the
program does not have to run code that a server sends to it:

- Replace each `{{CSP_NONCE}}` with the nonce of the policy that serves the page.
- The page only asks for paths relative to its own address, such as
  `api/dashboard`, with `fetch`. The program can answer them itself, for example
  from a sandboxed frame without network access.
- The program can use the [runtime token](#hash-formats) as its credential,
  which only root reads. It is always an administrator, so for a person who may
  only read, send `X-Sermo-Role: guest` with each request: the answers are the
  ones of a guest, and `GET /api/whoami` confirms the role. Any value but
  `admin` asks for the guest role, and the header never gives more than the
  credential.
- `X-Sermo-Operator: NAME` tells for whom the program asks. With the runtime
  token, the access log keeps it as `operator`; with any other credential it is
  ignored.
- `EventSource` and `localStorage` are optional. Without the first one the page
  only refreshes on its timer, and without the second one it forgets what the
  operator chose.

Read-only endpoints:

- `GET /` — the dashboard.
- `GET /livez` — liveness, see below.
- `GET /readyz` — readiness, see below. The dashboard reads `/readyz?verbose` to
  show **starting** or **stopping** beside the daemon's state icon.
- `GET /api/whoami` — `role` of the caller, `can_act` (whether it may use the
  state-changing endpoints), `auth` (whether authentication is configured) and
  `session` (whether the caller came through the login page).
- `GET /api/stream` — Server-Sent Events for dashboard updates. A client is
  subscribed when it receives the opening `retry: 5000`. Each `change` event
  carries only `data: 1`. Several changes can share one signal, so fetch the
  current data through the JSON API. Keep polling for metric samples and
  changes missed while disconnected. The server sends a `: ping` comment
  every 25 seconds to keep the stream open.
- `GET /api/dashboard?since=24h` — aggregate snapshot used by the Web UI for
  frequently refreshed service, host and daemon panels. Its `generation` field
  and the `X-Sermo-Generation` header on dashboard data responses prevent the UI from
  combining data across a concurrent daemon reload. `locks` is left out when the
  locks directory cannot be read, and is an empty list when there are none.
  Individual endpoints below remain available and are used as a browser fallback.
- `GET /api/services` — **configured runtime** service list (the service
  files under `paths.services`): name, `state` (`disabled`, `stopped`,
  `started`, `paused`, `starting`, `active`, `collecting`, `monitored`,
  `maintenance_pending`, `restart_waiting`, `restart_required`, `warning`,
  `failed`), backend status,
  `check_health`, `observability_ready`,
  `observability_missing`, `state_reason`, `restart_pending_since` and
  `restart_held_by` for a [pending restart](#services-waiting-for-a-restart),
  active locks, monitor state/source/timestamp,
  backend, unit, cooldown, remediation state, next eligible action, last
  event, `last_operation` (the newest lifecycle operation outcome, which later
  events of other kinds never replace) and `operation_forecast` (one
  `action`, `status`, `message` entry per action the engine would refuse
  (`blocked`) or that would fail its health check (`failed`) right now;
  present only while the service is active). `sermoctl services` reads this list for its STATE and MONITORED columns —
  see [cli.md](cli.md#configured-services). Process age is exposed as `uptime_seconds`;
  clients format the duration for display.
- `GET /api/services/{name}` — service detail: latest checks, named runtime
  locks, discovered processes, automatic remediation policy state and rule
  window progress. Its availability is at `/api/services/{name}/sla`.
  A check with `ran: false` can still have a current result from an earlier
  cycle. Its `at` holds the last sample time even after it becomes stale.
  The action confirmation counts current required failures between runs.
  It excludes stale, skipped and optional checks, grades below error and
  sensors that report only a state or value.
- `GET /api/sessions` — SSH terminals, tmux and screen sessions, SMB connections, running database statements and the state of
  each configured session source. A `partial` SSH source keeps every exactly
  verified session and reports each terminal whose `sshd` ancestry cannot be
  verified as an unavailable issue; it never turns that terminal into a
  local-console count. On systemd, a remote issue with a live utmp leader may be
  closed through login1 after exact session revalidation; no uncertain PID is
  signalled. Rows expose PID separately from the session text, plus idle time
  and process-tree CPU, resident memory and IO rates when attributable; tmux and
  screen inventory still comes from published check samples rather than an
  HTTP-time client run. After a forced close, a stale utmp entry is ignored only
  when both its terminal and recorded process are proven absent. Permission or
  other read errors remain visible; Sermo does not rewrite login accounting.
  The `smb` list groups Samba sessions by worker. CPU and memory belong to the
  worker, which may serve several logins. See [SMB sessions](rules.md#smb-sessions-smb_sessions).
  The `database` list carries the statements every `db_queries` watch last
  published (`service` — empty for a host watch —, `watch`, `engine`, `id`,
  `query_id` and `os_tid` when available, `at` (RFC3339 sample time),
  `user`, `host`, `database`, `command`, `state`, `elapsed_seconds`, `query`,
  `truncated`, `long`, `identity`, `can_kill`, `stopping` — the server is
  already stopping it —, and the usage fields of the
  other session rows: `cpu`/`cpu_ready`, `rss`/`memory_ready`,
  `io_read`/`io_write`/`io_ready`), longest first,
  and each such
  watch adds a source of kind `database`. It is read from the published samples;
  the request never connects to a database.

- `GET /api/services/{name}/sla?since=24h` — availability history. The API
  uses `24h` for a missing, invalid or nonpositive `since`, then caps the
  duration at the longest of the five [archive retentions](#stored-history-resolution)
  (366 days by default). Event retention has no effect on this cap. The
  response gives the effective `since` and a `points` array. Each point
  exposes `start`, `up`, `total` and `down_buckets`. Compute availability as
  `up / total` when `total > 0`. A zero total means no observations.
- `GET /api/services/{name}/metrics?check=NAME&since=24h` — check latency
  history + summary. Add `metric=KEY` for a named numeric metric published by
  that check, see below. When the state store cannot give the history, this
  endpoint, `sla` and those of the watches answer `500` with the reason in
  `error`, not an empty series.
- `GET /api/services/{name}/runtime?since=24h` — service process tree CPU,
  memory and IO history. Its current value is the latest worker-published
  sample (with its original `at` timestamp); API reads never trigger another
  process discovery pass. Process age uses `uptime_seconds`, as in the service list.
- `GET /api/services/{name}/events?limit=N` — events for one service.
  `GET /api/applications/{name}/events?limit=N` gives those of one installed
  application.
- `GET /api/watches` — host-level and service-scoped watches, their `scope`,
  monitor state, conditions, notifications, live readings when available and
  recent activity. Service-scoped names use `service:watch`. `last_checked_at`
  is the latest completed check and `next_check_at` when the daemon starts the
  next scheduled one (both RFC3339); `next_check_at` is absent for a disabled or
  paused watch and before the scheduler has started it, and a manual refresh
  does not move it. The dashboard shows both in each watch's detail, with how
  long ago the last check ran and a countdown to the next.
- `GET /api/watches/{name}/sla?since=24h` — availability history of one watch, in
  the shape of the service one.
- `GET /api/watches/{name}/metrics?metric=KEY&since=24h` — history of one numeric
  metric the watch publishes; `metric` is required.
- `GET /api/mounts`, `GET /api/mounts/{name}/blockers` — mount units and the
  processes keeping one busy.
- `GET /api/notifiers` — configured notifier targets. A muted one reports
  `notify_muted_until` and `notify_mute_source`.
- `GET /api/applications` — installed catalog applications.
- `GET /api/libraries` — installed catalog libraries.
- `GET /api/daemon` — daemon/backend/runtime settings and host uptime.
  `active_users`, the number of distinct users logged in, is absent when the
  login records (`/run/utmp`) cannot be read.
- `GET /api/daemon/metrics?since=24h` — persistent sermod CPU, memory and IO
  history for the current daemon process, plus current PID, file descriptors and
  threads.
- `GET /api/host` — current host-level CPU, memory and load metrics.
- `GET /api/locks` — named runtime locks with TTL, owner status, age, blocked
  actions and release eligibility. Answers HTTP 500 when the locks directory
  cannot be read.
- `GET /api/activity` — recent activity summary used by the dashboard:
  `errors` counts the recent errors still standing and `error_targets` names
  what they are about. An error stops counting once a later event shows that
  what failed works again: the same target recovered under the same rule, or
  the same action later succeeded on it.
- `GET /api/monitoring` — monitoring-enabled vs paused counts for non-disabled
  services.
- `GET /api/events?limit=N` — global event feed as `{events, next_before_id,
  has_more}`, newest first. Optional filters: `service`, `watch`, `kind`, `status`
  and `only_errors=1`. Pass `before_id` from a response to continue toward older
  rows. Cursor pages also accept a positive `since` duration such as `24h`.

State-changing endpoints are CSRF-protected for every non-GET/HEAD request and
require admin permissions when auth is enabled:

Target-scoped requests (service, watch, mount, notifier, lock and preflight)
must also send `X-Sermo-Generation` with the generation most recently returned
by the dashboard data API. The daemon returns `428` when it is missing and
`412` when a reload has made it stale; fetch a fresh dashboard snapshot before
retrying. The daemon pins that generation until the request finishes, so an
accepted operation cannot switch targets during a concurrent reload.

- `POST /api/services/{name}/preflight` — run the same preflight checks as
  `sermoctl preflight SERVICE`, without starting or stopping anything, and
  within the deadline of a service operation (`engine.operation_timeout`).
- `POST /api/services/{name}/{action}` — service action. `action` is `monitor`,
  `unmonitor`, `mute`, `unmute`, `start`, `stop`, `restart`, `reload`, `pause`,
  `resume` or `repair`. `mute` requires `for=DURATION` (`1m` to `24h`) and
  withholds the service's notifications, its watches' included, until then;
  `unmute` ends it. The list reports a mute in `notify_muted_until` and
  `notify_mute_source`. Start/stop/restart/reload/pause/resume/repair go through the safe operation
  engine (`pause` only for a backend that can freeze the target, a libvirt VM or
  a Docker container). `no_cascade=1` acts on this service alone, without its
  `also_apply` targets, like `sermoctl … --no-cascade`. `repair`
  is manual-only: it accepts only a failed/inactive service, removes a regular
  pidfile under `/run` only after confirming its PID is dead, resets a failed
  init-unit marker through the backend manager, then uses the same guarded start
  path. It refuses live PIDs, symlinks, malformed pidfiles and paths outside
  `/run`. The response is `{"ok": …, "message": …, "status": …}` with HTTP `200`
  on success and `409` otherwise; `status` is the operation's result status
  (see [safety.md](safety.md#the-operation-engine)), so a client can tell a
  `blocked` request, which changed nothing, from a failed one.
- `POST /api/services/{name}/sessions/{pid}/close?start_ticks=TICKS&terminal=PTS`
  — close one freshly revalidated SSH terminal with `SIGTERM`; a residual
  `sudo` terminal also gets `SIGKILL` after the service's
  `stop_policy.term_timeout` if both of its processes survive (see
  [safety](safety.md#the-operation-engine)). Equivalent to
  `sermoctl sessions close SERVICE ssh PID`.
- `POST /api/services/{name}/smb-sessions/{check}/close?identity=IDENTITY`
  — close the selected Samba worker and all sessions it serves. Use the
  identity of a closable row from `GET /api/sessions`. Sermo refreshes the
  worker’s session membership and refuses a stale selection. Equivalent to
  `sermoctl sessions close SERVICE smb CHECK PID`.
- `POST /api/services/{name}/terminal-sessions/{check}/close?multiplexer=TYPE&session=NAME&user=USER&identity=IDENTITY`
  — close one freshly revalidated tmux or screen session through its configured
  client. The operation requires the exact published generation identity and
  shares the service lock, guards, timeout and event path. Equivalent to
  `sermoctl sessions close SERVICE terminal CHECK NAME`.
- `POST /api/services/{name}/terminal-sessions/{check}/close-empty`
  — close one freshly revalidated empty tmux server with an explicit configured
  socket. The server must still have zero sessions; Sermo invokes tmux's exact
  `kill-server` argv, verifies the namespace has disappeared and removes only
  an unchanged stale socket left by tmux. Equivalent to
  `sermoctl sessions close-empty SERVICE CHECK`.
- `POST /api/services/{name}/button/{button}` — run one of the service's
  [operator buttons](#operator-buttons-buttons). Equivalent to
  `sermoctl button SERVICE BUTTON`.
- `POST /api/services/{name}/db-queries/{watch}/kill?id=ID&identity=IDENTITY&mode=query|connection`
  — cancel one statement listed by the service's `db_queries` watch (`mode`
  defaults to `query`; `connection` closes the connection). `id` and `identity`
  come from `GET /api/sessions`; the connection comes from the watch's own
  configuration. Sermo re-reads the target and requires the same statement
  before acting, through the service's operation lock, guards (`blocks:
  [kill_query]`), timeout and event path. Answers `200` when cancelled and
  `409` when refused (changed or finished statement, guard, lock). Equivalent
  to `sermoctl sessions kill`. See [safety](safety.md#database-statement-kills).
- `POST /api/applications/refresh`, `POST /api/libraries/refresh` and
  `POST /api/watches/refresh?name=WATCH` — run an extra cycle of every
  installed application's or library's watch, or of every enabled watch
  (repeat `name` to pick some), now, leaving each watch's schedule unchanged,
  and wait for those cycles within
  `engine.operation_timeout`; the next application or library listing is
  rebuilt from them. It is
  each watch's own cycle, with its rules, notifications and actions (see
  [safety](safety.md#scheduler-and-concurrency)). The response is
  `{"ok": …, "message": …}`: `200` when every cycle completed, `409` with the
  outcome when a watch was not refreshed by the deadline, no watch is scheduled
  yet (during `engine.startup_delay` or a reload), a named watch has no running
  cycle (also the watches of a service whose unit the daemon could not
  resolve), or a name is unknown or disabled. Equivalent to
  `sermoctl apps refresh`, `libs refresh` and `watch refresh`.
- `POST /api/notifiers/{name}/test` — sends an explicit test message through one enabled notifier.
- `POST /api/notifiers/{name}/{action}` — `mute` with `for=DURATION` (`1m` to
  `24h`) withholds everything the daemon monitors from that notifier, for every
  service and watch, until then; `unmute` ends it.
- `POST /api/watches/{name}/{action}` — watch action. `action` is
  `monitor`, `unmonitor`, `mute`, `unmute`, `silence`, `expand`, `probe`,
  `pause`, `resume` or `replication-start`. `mute` takes `for` as for a
  service; a watch muted only through its service reports
  `notify_mute_from_service` and cannot be unmuted on its own. For `silence`, see [Silencing a watch alarm](#silencing-a-watch-alarm). `probe` takes one explicit sample of a host diskio,
  LVM, RAID (`raid`, `storcli`, `ssacli`), SMART or hdparm watch; it is
  read-only except for SMART, where it starts a short self-test (see below).
  `pause`/`resume` require the RAID control block below; `replication-start`
  requires a `replication` watch with `replication_control.start: true` (see
  [rules](rules.md#replication-replication)). `expand` grows by `then.expand.by`,
  or by `by=SIZE` within the watch's `expand_control.max` (see
  [`then.expand`](#thenexpand--volume-growth-storage-watch)). `expand` and
  `replication-start` are also `sermoctl watch expand` and
  `sermoctl watch replication-start`.
- `POST /api/mounts/{name}/{action}` — `mount`, `umount` (optional `force=1`,
  `lazy=1`, `kill=1`) or `alert`.
- `POST /api/panic/{action}` — turn panic mode `on` or `off`.
- `POST /api/locks/{service}/release?name=NAME` — release an inactive
  stale/expired named runtime lock; active locks are refused.
- `POST /api/events/clear?before=TIME` — clear the persisted event/activity log;
  `before` may be a positive duration or a non-future RFC3339 timestamp. Omit it
  to clear all events. Both clear and compact accept only a single non-empty
  `before` when a query is supplied. Malformed queries return `400` without
  modifying history. Timestamps outside the Unix-nanosecond range (including
  the zero date `0001-01-01T00:00:00Z`) are rejected before deleting anything.
  Success returns `200` with `ok: true` and a nonnegative integer `pruned`.
  Both the dashboard and the CLI require these fields to confirm the clear.
  The dashboard reloads the first event page and discards any older pages
  and pending replies from before the clear.
  A failed database delete answers `500` with `ok: false`
  and leaves the live feed unchanged.
- `POST /api/state/compact?before=TIME` — consolidate and prune stored history to
  the configured retention, then vacuum the state database. `before` optionally
  drops whatever history remains older than an explicit cutoff. The dashboard
  requires `ok: true` and a nonnegative integer `pruned` to confirm success.
  This total counts deleted archive rows and events. The API includes `events`
  only when it deleted events, and `before` only for an explicit cutoff.
  The requesting tab reloads the event feed from the first page when events
  were deleted. Compacting only archives preserves the loaded event pages.
  Failures include `message`.
- `POST /api/reload` — request a `sermod` configuration reload, equivalent to
  `sermoctl daemon reload`.

### Liveness (`/livez`)

`GET /livez` is a liveness probe for the daemon: if its web server answers, the
process is alive, so it always returns **200**. A plain request returns
`text/plain` body `ok`; this plain probe is served **without authentication** so a
monitor, load balancer, container orchestrator or reverse proxy can probe it with
no credentials. `GET /livez?verbose` returns JSON with `status`,
`uptime_seconds`, `started_at`, `now`, the number of `services`, and the Go
runtime version; when web auth is configured, the verbose form follows normal
read authentication like the dashboard:

```sh
curl -fsS http://127.0.0.1:9797/livez            # -> ok
curl -fsS -u admin:secret http://127.0.0.1:9797/livez?verbose
```

The verbose service count comes from the loaded configuration, including disabled
services. It does not collect service status or read the database or host files.
It reports process liveness only; for configuration/host/database health use
[diagnostics](#diagnostics).

### Readiness (`/readyz`)

`GET /readyz` is a readiness probe: it returns **200** only after `sermod` has
finished `engine.startup_delay` (if any) **and every monitored target —
services, host watches and installed apps — has completed its first cycle**, so
the daemon actually has data rather than merely having launched. While settling,
the verbose `message` reports progress (`starting: 3/10 monitored targets have
reported`) and the web UI's top bar shows **starting** with a neutral grey tab
favicon. Each monitored service, host watch and installed app also reports
`state: starting` until its first observation cycle has completed, except a
service with fresh trusted process evidence may report `state: active` (process
confirmed, not check health). A service whose init
backend is inactive completes settling on the first status probe (it surfaces as
`failed` while inactive): that first cycle runs no checks and no rules, and the
next one runs both.
If the backend explicitly reports `failed` but Sermo has fresh evidence of an
exact live process and every functional check passes, the aggregated service
state is `warning`, not `failed`. The API still exposes `status: failed`: this
is a workload that remains available while its init unit needs operator repair,
and service operations continue to respect that backend state.

Only **installed** catalog applications with an active app-monitor participate
in that settling registry; catalog entries whose binary is not present are
omitted from `GET /api/applications` and never show `starting`. During settling,
installed apps may appear with `state: starting` before their first app-watch
cycle completes. The first cycle of each target only observes: it suppresses
alerts, hooks, notifications and automatic remediation, and for a service whose
backend is inactive it runs no checks either.

During the startup grace period, the first-cycle settling, or while the daemon
is shutting down, it returns **503**. To avoid a startup stampede the first
cycle of the whole fleet is staggered across one `engine.interval` (the slow
per-app cadence is used only after that first check); a **config reload does not
re-gate** `/readyz` — the daemon stays `ready` and the web header/favicon do not
return to the grey `starting` state. Newly added or changed monitored targets
can still report `state: starting` individually until their first observation
cycle completes.

A plain request returns `ok` or `starting` / `shutting_down` as `text/plain`;
`GET /readyz?verbose` returns JSON with `ready`, `status`, `backend`,
`services`, `watches` (host watches, service watches and the monitors of
installed apps, libraries and service artifacts) and an optional
`message`. While panic mode is on, a ready daemon still answers `200` (plain
`ok`), and the verbose form adds `panic: true` with `status: panic mode`. Like
`/livez`, only the plain probe is public; the verbose form
follows normal read authentication when web auth is configured:

```sh
curl -fsS http://127.0.0.1:9797/readyz                 # -> ok (when monitoring)
curl -fsS -u admin:secret http://127.0.0.1:9797/readyz?verbose
```

Use `/livez` to know the process is alive; use `/readyz` before sending traffic or
to gate a reverse proxy until monitoring has actually begun.

A **monitored service whose init backend stays inactive** (for example a unit you
intentionally keep stopped) completes startup observation on the first status
probe: it reports `state: failed` and no longer blocks `/readyz`. Only that first
cycle skips its checks and rules. From the next one on, a rule such as
`restart-if-down` can start the unit, so pause its monitoring with
`sermoctl unmonitor SERVICE` if it must stay stopped.
Service workers, host watches and installed-app monitors use separate settling
keys, so a service and a catalog app that share a name (for example `redis`)
both count toward readiness independently.

Service operations use the same observation-only settling after startup:
`start`, `restart`, `reload` and `resume` from automatic remediation, the web UI
or `sermoctl` suppress service alerts, notifications, automatic remediation and
SLA samples while the operation is running and through one following
observation. That observation publishes fresh check data when init is active
or unknown, or when the status query does not answer. A verdict that the
service is not running ends it on the status probe, with nothing published.
`stop` suppresses cycles while the operation is running; a successful manual
stop then pauses monitoring as described below.
This per-service settling does not re-gate `/readyz`.

Events are the daemon's activity — actions, alerts, suppressions, hook/notify
results and errors — kept in the persistent state store and mirrored to the
daemon log. `limit` defaults to 100 (max 1000). The dashboard shows a global
feed; a service's detail shows its own events.

The detail's check results are the **latest observed** by the worker (published
each cycle), so they cost nothing to view and reflect each check's own cadence
(see [per-check interval](#per-check-interval)); they are rehydrated from
`engine.state` after a daemon restart, and a check not run yet shows "not run
yet". `sermod` writes a reading to `engine.state` only when it changes and
stores the latest check times when it stops cleanly, unless state maintenance
is still running at shutdown; after a crash, or a stop that skipped that
write, a reading that had not changed comes back with the time it was last
stored, so it shows stale until its next cycle. A service result is used only
through its normal freshness window (two effective check intervals, with a
30-second minimum) and while it still matches the configured check type;
otherwise the detail marks it stale and waits for a new cycle rather than
showing old values.
Host-watch readings use the same persisted latest-observed path, with stale
samples hidden after their normal freshness window.

Before the service graphs, connection details group the current checks by their
host/port or Unix socket. Target, protocol and reported version appear once per
target. Connections use the newest available sample for each protocol, with the
source check and sample age shown; equal timestamps use check-name order. Samples
are never added or averaged. Stale and skipped samples do not populate this
summary. Multiple ports, sockets and differing reported versions stay distinct.
These fields are also available in host-watch readings.

Check rows show compact readings and, where the check supplies one, a short
success message. Shared connection fields, latency readings and the original
message behind a compact success result are omitted from the check table.
Failures, warnings, state sensors, configured `summary:` messages and results
without a compact representation retain their diagnostic text. Connection
details remain above the graphs at every width.
For `terminal_sessions`, use [Sessions](#sessions-panel) to see current tmux
and screen sessions. The service summary and routine check results omit the
counts. **Checks** keeps the state and any diagnostics, and **Graphs** shows
the history of total, attached and detached sessions.
In the service's general information, the state and its explanation appear on
separate lines.

The Graphs section uses one window selector for SLA and runtime measurements. Its SLA timeline comes from the same data as `sermoctl sla`: it
plots the stored buckets of the selected window (1h/24h/7d/30d/1y, at the
resolution [Stored history resolution](#stored-history-resolution) gives it),
marks each bucket that saw a degraded minute as an incident at its local time,
and leaves gaps where the service was unmonitored.

### Latency graph

For each `tcp`, `ports`, `http` and `service` check, the daemon records the
check's **latency** (milliseconds) every observed cycle — the same idea as the
`icmp` latency metric — and the service detail draws a **latency graph** for the
selected check. A window selector covers the **last hour, day, week, month and
year**, and for the chosen period the panel shows the **average, minimum and
maximum** plus a line (average over time) with a min–max band. The data is at
`GET /api/services/{name}/metrics?check=NAME&since=DURATION` as `{summary:{count,
avg,min,max}, points:[{start,n,avg,min,max}], unit:"ms"}`. Add `metric=KEY` to
read a named numeric metric for checks that publish one, such as `hdparm`
`read`/`cached`, `sensors` `temp`/`fan`/`voltage`, `smart` `temperature`/`wear`,
`storcli`/`ssacli` `temperature`/`raid_progress_pct`/hardware-error counters
or `edac` `ce`/`ue`; in that case `unit` is the metric's unit instead of `ms`.
Measurements follow the same archive ladder as the SLA samples ([Stored history
resolution](#stored-history-resolution)), so the minimum and maximum of a spike
survive at every resolution; a check that only runs every N cycles ([per-check
interval](#per-check-interval)) records a sample only when it actually runs, so
the average is not skewed.

The `Daemon / Engine settings` process charts use the same persistent state
database for sermod's own CPU, memory and IO history, so those graphs survive a
daemon restart or host reboot. They follow the same archive ladder as every other
stored series.

The service detail's CPU, memory and IO charts use the same persistent state
database for each service process tree, so those graphs also survive a daemon
restart or host reboot. They start filling as soon as the service is monitored;
CPU and IO rates need two cycles before the first rate point exists, while
memory can render from the first process sample. Runtime metric buckets follow the
same archive ladder as every other stored series. Services that declare an
empty `processes: { }` map have no resident process tree; the dashboard omits
their process table and latency/CPU/memory/IO charts. So do undeclared services
whose unit runs nothing while active (`Type=oneshot`, `RemainAfterExit=yes`, or
a timer, socket or mount): a long-running unit stays observed even when sermod
starts ahead of it.

Web-triggered monitor changes are recorded with source `web` in the state store.
A repeated web or CLI request for the already-effective monitor state is a
successful no-op and preserves the previous source and timestamp;
manual stops from the web UI or CLI use `web-manual-stop` / `cli-manual-stop`
until a later successful start restores the previous monitored state. A manual
`stop` or `pause` keeps that pause across daemon restarts and configuration
reloads even with `monitor: enabled`, for services, Docker containers and
virtual machines alike. `sermoctl monitor` can explicitly resume monitoring. A
successful storage `umount` pauses that storage watch with `web-mount-umount` or
`cli-mount-umount`; a later successful `mount` restores it only when that umount
created the pause. That pause survives a daemon restart or reload even under
`monitor: enabled`, because the mount is released on purpose and reporting it as
down would be false; `sermoctl watch monitor` resumes the watch without a mount.

The dashboard and `GET /api/services` / `GET /api/watches` expose `state`,
`monitored`, `monitor_source` and `monitor_changed_at` separately. A service can
show `started` while its backend is active but monitoring is paused, `paused`
for a frozen VM or container (libvirt suspend, Docker pause) whose monitoring
is paused, `active` while fresh process evidence confirms the daemon but its
check or runtime indicators are still filling,
`collecting` while monitoring is active but runtime/check/SLA indicators are
still filling, `warning` when an optional or advisory check fails,
the application configuration check fails,
a check's own program cannot load a library (`state_reason:
check_library_missing`, see [the `command` check](rules.md#checks)),
or the only indicator left is one that will not
arrive — the unit is active and its checks pass, but a completed daemon cycle
attributed no process to it, so `observability_missing` reports `service
processes` —, `restart_required`, `restart_waiting` or `maintenance_pending`
when it is observed and healthy but runs [replaced
files](#services-waiting-for-a-restart), and `monitored` once those indicators
are ready. Host
watches do not have service-manager `started` or `stopped` states; their `state`
is `disabled` when configuration or monitor state excludes them from active
checks, `starting` before the first monitored sample, `failed` for an active
failing condition, `warning` for an advisory one, `collecting` or `stale` while
the latest sample is missing or past its freshness window, a device-operation
state (`testing`, `recovering`, … — see the RAID/LVM/SMART notes under [Host
watches](#host-watches)) while a device whose check passes works, and `ok`
otherwise. Their
separate monitor flag is still exposed for actions and metadata.

Operations take the per-service operation lock, so they never overlap a worker's
action on the same service. The state store also carries a short-lived
operation-settling marker so `sermoctl`-initiated actions and web actions both
hold back service alerts until the daemon has a post-operation sample.

Because the daemon runs as root, the UI is hardened: it binds to loopback by
default, supports auth (above), sets HTTP timeouts, and requires an
**`X-Sermo-Csrf`** header on every action (POST) request — the dashboard sends it;
an API client must too (e.g. `curl -H 'X-Sermo-Csrf: 1' -X POST …`). This blocks
cross-site request forgery from a browser. The header's value is not a secret:
the protection is the OWASP custom-request-header pattern — browsers refuse to
attach custom headers to cross-site requests without a CORS preflight, and the
server never answers preflights. That guarantee holds only while the server
sends no `Access-Control-Allow-Origin` header; do not add permissive CORS. See
[safety](safety.md#trust-model).

## Availability (SLA)

The daemon records one availability sample per monitoring cycle per service, so
you can see how often each service has been healthy over time. No configuration
is needed — it is on for every monitored service.

A service is **available** in a cycle when none of its **required** checks
failed. Optional checks (warnings) do not affect it, and a service with no
required checks is always available. Health-style checks (`tcp`, `http`,
`service`, `process`, `cert`, `firewall_rules`, etc.) fail when `OK=false`;
condition-style checks (`fds`, `oom`, resource thresholds, etc.) fail only when
the alerting condition fires. Samples are accumulated into per-minute buckets in
the state DB (`<engine.state>/sermo.db`, by default `/var/lib/sermo/sermo.db`)
and consolidated into coarser archives; `sermod` prunes each archive to its
retention at startup and every `engine.rollup_interval` (see [Stored history
resolution](#stored-history-resolution)).

When a resolved service declares `preflight.config`, Sermo also injects a
periodic service check named `configuration`. It reuses that exact command,
user, timeout, analyzer and `skip_when_changed` (which the preflight itself does
not apply), defaults to a `15m` interval, and has
`severity: error`: while it fails, the required preflight refuses every start,
restart, reload and resume, so Sermo can no longer recover the service by
itself. The incident therefore reaches notifiers that take `error`; declare
`severity: warning` on `preflight.config` for a test whose failures a host
treats as routine. A test that does not finish within its `timeout` is a
`warning` at most, because it says nothing about the configuration. The check
never reduces SLA and leaves an active service `warning`
(`state_reason: configuration_invalid`) rather than `failed`: it judges the next
start, not the running service. Its message states the cause — the command's first line, with
the next one when it only introduces the reason (Apache's `Syntax error on line
N of FILE:` and the rejected directive) — and the notification body carries the
command's full output. An explicit `interval` on `preflight.config` overrides the default. The
original preflight remains required and still blocks start, restart, reload and
resume. A service with no `preflight.config` makes no configuration-health
claim. Invalid Sermo YAML is a separate boundary: reload is rejected and the
running daemon keeps its previous valid generation.

Only **observed** cycles count, so these periods are **excluded** from the SLA
rather than counted as downtime:

- **Sermo itself is stopped** — no cycles run, so those minutes have no samples.
- **The service is paused** (`unmonitor`, or `monitor: disabled`) — the cycle
  returns before any check, recording nothing.
- **The service is disabled** (`enabled: false`) — no worker is built for it.
- **A check is disabled/removed** — it is absent from the cycle, so it neither
  passes nor fails; availability reflects only the checks that actually ran.

So maintenance windows and outages of Sermo itself never depress a service's SLA.

Report availability over rolling windows (the last hour, day, week, month and
year) with `sermoctl sla`:

```sh
sermoctl sla                 # every configured service and availability watch
sermoctl sla apache-main     # one service (or watch)
sermoctl --json sla          # machine-readable: up/total/down_buckets/ratio per window
```

A window with no samples reads `n/a` (availability unknown), not `0%`. Which
host watches keep an availability series is described in
[cli.md](cli.md#availability).

### Availability time series

The stored buckets are also the raw **time series** a graph is built from.
Export one target's series (oldest first) with `--series`. The bucket span is
that of the archive the window resolves to ([Stored history
resolution](#stored-history-resolution)); the table states it on its first line:

```sh
sermoctl sla --series apache-main                  # last 24h (default): 5-minute rows
sermoctl sla --series apache-main --since 168h     # last 7 days: hourly rows
sermoctl --json sla --series apache-main           # series: start, up, total, down_buckets, ratio
```

Each point is one observed bucket; **unobserved buckets are absent** (gaps), so
a graph can render an excluded period (Sermo down, or the service
paused/disabled) distinctly from real downtime. `down_buckets` counts the
one-minute buckets inside the point that saw a failure. Failures on both sides
of a clean daemon restart in the same UTC minute count as one affected minute.
Each observed cycle still contributes to the [availability ratio](cli.md#availability).
The web dashboard uses the same points for its SLA strip and incident markers.

## Notifications

`notifiers` are named, typed delivery targets that a watch can send to when it
fires, as an alternative or complement to running a local hook. They are global
daemon configuration; they never merge into a service. Each notifier has a
**name** (the map key) referenced from a watch's `then.notify` list, so different
watches can notify different targets.

Notifier fragments live under directories listed in `paths.notifiers` (commonly
`/etc/sermo/notifiers`). Each file contains exactly one notifier under the
top-level `notifiers:` map:

```yaml
# /etc/sermo/notifiers/ops-email.yml
notifiers:
  ops-email:                 # the name referenced by then.notify
    enabled: true             # optional; defaults to true
    type: email
    template: default-alert    # optional; loads /etc/sermo/templates/default-alert.yml
    dsn: "smtp://user:pass@smtp.example.com:587"   # smtp:// (STARTTLS) or smtps:// (implicit TLS)
    from: "Sermo <sermo@example.com>"
    to: [ops@example.com, oncall@example.com]       # one or more recipients
```

Notifier types:

- **`email`** — sends over SMTP.
  - **`dsn`** — `smtp://[user:pass@]host[:port]` (STARTTLS when offered; default
    port 587) or `smtps://…` (implicit TLS; default port 465). Credentials, when
    present, are only sent over an encrypted connection.
  - **`from`** — the sender address (a bare `addr` or `Name <addr>`).
  - **`to`** — one or more recipient addresses, one per list entry, in the same
    form. Each recipient gets a message of its own, so an address the server
    refuses does not keep the message from the others; the error names it.
    An address that cannot be parsed is a configuration error.

  Bodies are UTF-8 sent as `quoted-printable`, so every line stays within SMTP
  limits and the message is 7-bit clean: relays without `8BITMIME` accept it and
  long command output or the one-line HTML report is never folded or rejected.
- **`gotify`** — pushes to a **[Gotify](https://gotify.net) server**
  (self-hosted push with its own mobile app).
  - **`webhook`** — the server base URL, including any reverse-proxy path.
    Sermo appends `/message` to the path and keeps the query string.
    The example below posts to `/gotify/message?tenant=ops`.
  - **`token`** — the Gotify application token, sent as the `X-Gotify-Key`
    header so it never appears in a URL. The subject travels as the title and
    the detail (the `SERMO_*` fields) as the message.

```yaml
# /etc/sermo/notifiers/ops-gotify.yml
notifiers:
  ops-gotify:
    type: gotify
    webhook: "https://push.example.net/gotify/?tenant=ops"
    token: "A.XXXXXXXX"
```

- **`ntfy`** — publishes to an **[ntfy](https://ntfy.sh) topic** (self-hosted or
  ntfy.sh): push notifications on phone and desktop with no external
  dependency.
  - **`webhook`** — the full topic URL. Sermo decodes the last path segment
    and sends it as the `topic` in the JSON body. It preserves the encoded
    proxy path and query string. The example below posts to
    `/org%2Fops?tenant=ops` with topic `sermo-alerts`.
    A `token` takes precedence over `user:password@` in the URL.
    The subject travels as the notification title and the detail (the
    `SERMO_*` fields) as the message. A message over ntfy's default 4096-byte
    limit is cut and ends with `… (truncated)`, so ntfy never turns the alert
    into a file attachment or rejects it.
  - **`token`** — optional access token for a protected topic (sent as an
    `Authorization: Bearer` header). The dashboard shows only the server host;
    the topic name stays private.

```yaml
# /etc/sermo/notifiers/ops-ntfy.yml
notifiers:
  ops-ntfy:
    type: ntfy
    webhook: "https://ntfy.example.net/org%2Fops/sermo-alerts?tenant=ops"
    token: "tk_XXXXXXXX"   # optional
```

- **`slack`** — posts to a Slack **incoming webhook**.
  - **`webhook`** — the incoming-webhook URL (`https://hooks.slack.com/services/…`).
    The notification's subject is the lead line and its detail (the `SERMO_*`
    fields) follows in a code block.

```yaml
# /etc/sermo/notifiers/team-slack.yml
notifiers:
  team-slack:
    type: slack
    webhook: "https://hooks.slack.com/services/T0000/B0000/XXXXXXXX"
```

- **`teams`** — posts to a Microsoft Teams **incoming webhook** (a Teams
  Workflows / Power Automate "when a webhook request is received" URL).
  - **`webhook`** — the workflow's HTTP POST URL. The notification is sent as
    an Adaptive Card: the subject as the bold lead line, the detail (the
    `SERMO_*` fields) in a monospace block.

```yaml
# /etc/sermo/notifiers/ops-teams.yml
notifiers:
  ops-teams:
    type: teams
    webhook: "https://prod-01.westeurope.logic.azure.com:443/workflows/…"
```

- **`telegram`** — sends through a **Telegram bot** (`sendMessage`).
  - **`token`** — the bot token from `@BotFather`. It stays inside the API URL
    and never appears on the dashboard. Prefer `${env:...}`; when it resolves
    empty (the variable is unset) the notifier stays inactive instead of failing
    config load.
  - **`chat_id`** — the numeric chat/group id or an `@channel` name. The
    subject is the lead line and the detail (the `SERMO_*` fields) follows as
    plain text.
  - **`parse_mode`** *(optional)* — `MarkdownV2`, `Markdown` or `HTML` to render
    the message as formatted text (bold, code, links) instead of plain text. Omit
    for plain text. Sermo's generated subject and body are plain text, so Sermo
    escapes them for the selected mode (`[sermo]`, `SERMO_*`, `<`, `&`, `.` and
    the like arrive literally). The formatting itself comes from a
    [notification template](#notification-templates): the template's own text is
    sent as written, while every value it inserts (`.Subject`, `.Body`,
    `.Field`, `.SortedFields`) is already escaped for the mode.
  - **`silent`** *(optional)* — `true` delivers the message quietly, with no
    sound or vibration (Bot API `disable_notification`).
  - **`message_thread_id`** *(optional)* — an integer forum-topic id, to post
    into a specific topic within a group.

  Telegram accepts at most 4096 characters per message. A longer notification
  is sent as plain text (without `parse_mode`, because cutting formatted text
  could leave it unparsable), truncated and ending with `… (truncated)`.

```yaml
# /etc/sermo/notifiers/telegram.yml
notifiers:
  ops-telegram:
    type: telegram
    token: "123456789:AAF...XXXX"
    chat_id: -1001234567890
    # parse_mode: MarkdownV2       # optional: format the message text
    # silent: true                 # optional: deliver without sound
    # message_thread_id: 42        # optional: post into a forum topic
```

- **`tty`** — writes directly to active Linux terminal sessions, similar to
  `write(1)` but implemented inside Sermo without invoking an external command.
  The built-in notifier named `tty` is always available and can be overridden to
  target specific users:

```yaml
notify: [tty]      # optional global default: notify logged-in terminal users
```

  To customize or disable it, define a normal notifier with the same name:

```yaml
# /etc/sermo/notifiers/tty.yml
notifiers:
  tty:
    type: tty
    users: [root, deploy]   # optional; omit to target every active terminal
```

  A `users` that names nobody, such as a `${env:NAME}` that is not set, is a
  configuration error.

  The `tty` notifier reads `/run/utmp` (falling back to `/var/run/utmp`) and
  writes to the corresponding `/dev/<tty>` device with non-blocking native Go
  I/O. It honours `mesg n` like `write` and `wall` do, even though `sermod`
  runs as root: a terminal without group write permission is skipped, and so is
  a session whose device does not exist (the `:0` of a display manager, or a
  stale utmp record). If no targeted terminal accepts the message, or the daemon
  cannot write a terminal, Sermo records a `notify-failed` event. With `users`,
  a terminal is written only while its device still belongs to that user, so a
  stale utmp record whose terminal was reused by someone else does not leak the
  message to them.

- **`wall`** — broadcasts to every active Linux terminal session using the same
  native Go utmp/TTY implementation as `tty`, but with no user filter. The
  built-in notifier named `wall` is always available:

```yaml
notify: [wall]     # broadcast to every logged-in terminal session
```

  `wall` intentionally has no `users` option; use `tty` when you need to target
  only selected users.

The supported notifier types today are `email`, `ntfy`, `gotify`, `telegram`,
`slack`, `teams`, `tty` and `wall`.

For enabled Gotify, ntfy, Slack and Teams notifiers, `sermoctl config validate`
checks that `webhook` starts with `http://` or `https://` and has a host.
An explicit port must be in the range 1–65535. Invalid percent escapes in
the path also fail validation. The error names the field without printing the
URL. Validation does not contact the server. URL fragments never reach it.

The HTTP notifiers (`gotify`, `ntfy`, `slack`, `teams`, `telegram`) and the
Telegram bot never follow a redirect: a `3xx` answer is a failed delivery
(`notify-failed`). Following it would replay the POST as a bodyless GET, and
send the old URL (with a Telegram token) as `Referer` and the Gotify key to the
new host. Configure the final `https://` URL.

Set **`enabled: false`** on any notifier to keep it defined but skip delivery.
Disabled notifiers may still be referenced by `notify` selections.

Set **`min_severity`** on any notifier to the lowest
[severity](rules.md#severity-severity) it receives from monitoring: `debug`,
`info`, `warning`, `error` or `critical`. Without it the notifier receives
everything (`debug`), as before. This is where alert noise is routed: every
watch, rule, event and reminder carries a severity, and each notifier only
hears the ones at or above its minimum.

```yaml
notifiers:
  team-slack:
    type: slack
    webhook: "https://hooks.slack.com/services/T0000/B0000/XXXXXXXX"
    min_severity: warning     # advisories and outages, no info chatter
  oncall-telegram:
    type: telegram
    token: "${env:TELEGRAM_TOKEN}"
    chat_id: "-1001234567890"
    min_severity: critical    # only what needs someone now
```

Each transport also shows the grade at a glance, and a recovery as good news
whatever grade the incident reached:

| Transport | Colour | Panel link |
|---|---|---|
| `slack` | attachment bar: grey debug, blue info, amber warning, red error, purple critical, green recovery | the title opens the row |
| `teams` | lead line colour (`accent`, `warning`, `attention`, `good`) | an **Open in Sermo** button |
| `telegram` | a leading ⚪ 🔵 🟡 🔴 🟣 🟢 mark | last line of the text |
| `ntfy`, `gotify` | priority (ntfy 1–5, Gotify 2–10) | tapping the notification |
| `email` | the `[sermo][<level>]` subject tag | last line of the body |

The link needs [`web.public_url`](#web-ui): with it every notification opens the
dashboard at the row it is about — the service (`#svc:NAME`), else the app
(`#app:NAME`), else the watch (`#wat:NAME`) — and templates receive it as
`SERMO_URL`. Without it messages carry no link.

A notifier that the opening alert did not reach is not sent the recovery
either, so a channel never sees a recovery for an incident it never heard of;
a notifier that heard an escalation hears the recovery at that level. The
filter applies to monitoring only: `sermoctl notifier test`, the web UI test
button and `sermoctl services --notify` always deliver.

To keep one notifier quiet for a while without editing the configuration,
mute it: `sermoctl notifier mute NAME --for 4h` or the speaker button on its
row of the Notifiers panel. See [Notification mute](cli.md#notification-mute).

Use `sermoctl notifier test NAME` to send a clearly marked test message through
one enabled notifier. The Notifiers panel offers the same action to WebUI
administrators. Both paths use the configured delivery target and timeout, do
not trigger watches, hooks or remediation, and reject disabled notifiers.

`sermoctl services --notify NAME[,NAME]` sends an ad-hoc health report of the
configured services through configured notifiers, and
`sermoctl services catalog [all] --notify NAME[,NAME]` the catalog inventory
report. Email notifiers receive a multipart
plain-text/HTML message with summary cards and a service table; Slack and Teams
receive the text fallback, and terminal notifiers write the text report to
logged-in TTY sessions. `--notify all` targets every enabled notifier, including
the built-in `tty` and `wall` notifiers unless they have been explicitly
disabled. When a notify selection contains both `tty` and `wall`, Sermo sends
only `wall` because it already covers every active terminal. The `tty` still
gets an alert that the `wall` does not send, because it is muted or the alert is
below its `min_severity`. The CLI renders
this report directly; notifier templates are not used.

`none` is a **reserved keyword** and cannot be used as a notifier name.

### Notification templates

Any notifier can opt into a named template with `template: <name>`. Names map to
`<paths.templates>/<name>.yml`, so `template: default-alert` loads
`/etc/sermo/templates/default-alert.yml` by default. The install target ships
that template as a neutral baseline:

```yaml
subject: "{{ .Subject }}"
body: |
  {{ .Body }}
```

Templates are Go `text/template` files wrapped in YAML with optional `subject`
and `body` keys. If either key is omitted, Sermo keeps the original generated
subject or body for that part. The available data is:

- **`.Subject`** — the subject generated by Sermo.
- **`.Body`** — the body generated by Sermo.
- **`.Field "SERMO_SERVICE"`** — a structured context field by name; missing
  fields render as an empty string.
- **`.SortedFields`** — all structured fields as stable `{Name, Value}` entries,
  useful for `range`.

On a Telegram notifier with `parse_mode`, these values arrive already escaped
for that mode, so a template writes markup around them (`*{{ .Subject }}*`,
`<pre>{{ .Body }}</pre>`) without escaping anything itself. Compare a field with
`eq` only against text that needs no escaping in the mode.

Every monitoring notification carries **`SERMO_SEVERITY`** — the level the
message was graded at (`debug` … `critical`) — so a template can mark or route
it, for example `{{ if eq (.Field "SERMO_SEVERITY") "critical" }}🚨 {{ end }}`.
`event_notify` messages also carry `SERMO_EVENT` (the event kind) and the
`SERMO_SERVICE`, `SERMO_WATCH`, `SERMO_APP` or `SERMO_RULE` they concern, in
their reminders too; a notification summary concerns several, so it carries only
`SERMO_SEVERITY`. A recovery carries `SERMO_EVENT=recovered`, and with
`web.public_url` every message carries its dashboard link as `SERMO_URL`.

A principal-process restart notice supplies the structured fields
`SERMO_RESTART_SERVICE`, `SERMO_RESTART_UNIT`, `SERMO_RESTART_PROCESS`,
`SERMO_RESTART_PID`, `SERMO_RESTART_UPTIME`, `SERMO_RESTART_UPTIME_SECONDS`,
`SERMO_RESTART_STARTED_AT`, and `SERMO_RESTART_UPTIME_BELOW`; it also sets the
usual `SERMO_SERVICE`, `SERMO_RULE` and `SERMO_EVENT` fields.

Example:

```yaml
subject: '[{{ .Field "SERMO_SERVICE" }}] {{ .Subject }}'
body: |
  {{ .Body }}

  Context:
  {{ range .SortedFields }}{{ .Name }}={{ .Value }}
  {{ end }}
```

Template names may contain letters, digits, `_`, `-` and `.`, but no path
separators or `..`. Sermo validates referenced template files when the
configuration is loaded. A missing or invalid template is a configuration error:
`sermod` refuses to start (exit `78`), and a reload keeps the running
configuration.

### Default selection and precedence

A top-level **`notify`** key sets the default notifiers that apply to every notify
site (a watch's `then.notify` and a rule's `notify`) — so you configure routing
once instead of repeating it on every watch and rule:

```yaml
notify: [ops-email]      # default for every site that declares none of its own
# notify: none           # (or omit the key) for no default
```

Each site then **overrides** the default — the per-site choice always wins:

- an explicit list (`notify: [team-slack]`) replaces the default for that site;
- `notify: none` suppresses delivery for that site — valid **anywhere a notify
  selection is**, with or without a global default configured. A watch whose
  only action is `notify: [none]` (inside an explicit `then`) is a deliberate
  *monitor-only* watch: it still runs, shows its state in the dashboard and
  records events, it just never delivers;
- omitting `notify` (inside an explicit `then`) inherits the global default.

When an episode that notified ends, the same site sends a recovery message —
`<subject tag> <name>: recovered: <message>` — at the gravest level it actually
delivered, so exactly the notifiers that heard the incident receive it (an
escalation held back by panic mode or a remediation cooldown does not count,
and neither does a dry-run notification, which only reaches the console).
The subject tag names that level (`[sermo][critical]`; an error keeps plain
`[sermo]`), and for a rule `<name>` is the service. A `process_policy` watch
sends one when all its violations clear, if a violation was delivered. A watch
that announces its own RAID/LVM transitions (`notify_on`) sends no separate
recovery: its healthy transition (`on_good`, LVM back to `ok`) is graded at the
gravest failing transition it delivered since the last healthy one (kept
across a daemon restart), and `info` when there was none. The one-shot `file`
and `process` watches send no recovery.

`none` cannot be combined with notifier names in the same list. Omitting the
entire `then` key on a watch (or per-metric) is another way to get pure
alert-only behaviour (firing state + events in the UI and log, but no actions
and no inheritance of globals). See the host watches section below for the
bare `check` + `for` example.

### Fleet-wide event alerts

Use top-level `event_notify` to deliver Sermo alarm events from every enabled
service, host watch, service watch and application watch, including targets
with no `then` or rule notification action:

```yaml
event_notify:
  targets: [ops-slack]
  # repeat_interval: 24h  # optional reminder while an incident stays open
  # exclude: ["watch:ping-lab-*"]  # optional subject globs
```

`exclude` withholds this route's notifications for matching subjects, including
queued messages, retries and reminders. Patterns use shell glob syntax (`*`,
`?`, `[abc]`) against `service:<name>`, `watch:<name>` or `app:<name>`; service
watches use their qualified name, for example `watch:web:port`. A pattern that
can match none of them, such as `ping-lab-*`, is a configuration error. Excluding a
watch keeps its checks, dashboard and event history. A recovery for an excluded
subject closes an existing delivery receipt quietly. Reloading the configuration
applies the filter to pending deliveries too. Explicit rule/watch `notify`
actions are independent; use `notify: none` there when both routes must be quiet.

This route sends `firing`, `alert`, `recovered`, `error`, failed watch-action
events, and automatic service remediation outcomes (including
`dry-run` and `suppressed`). It includes the host and target in the message and
does not send routine manual successful actions. Successful automatic configuration
reloads and binary or library renewals are one-shot informational notices: they
do not open an incident, send reminders or announce a recovery. This applies to
rules whose sole condition is `changed`, or `failed` on a `stale_binary` or
`stale_libraries` check. Failed or blocked maintenance and repairs triggered by
health failures keep their incident severity and recovery notifications.
An alert message attached to an automatic maintenance operation waits for its
outcome: success makes it an informational notice too, on both the global route
and explicit rule notifiers. Failed, blocked or suppressed operations keep the
alert's severity. Alert-only rules requesting manual maintenance keep their
normal incident lifecycle.
The first failure or warning
for each service check, rule, watch or app is sent immediately within the
burst budget described below, and each metric of a `net`, `icmp` or `swap` watch
counts as its own incident; unchanged
incidents are suppressed even when their event text or PID changes. An
escalation to a graver severity, a recovery, or a new episode is eligible
for immediate delivery; a lower severity inside an open incident is held (see
[Escalate and hold](rules.md#escalate-and-hold)). Each target's `min_severity`
applies: a target below the incident's level is skipped and keeps no record of
it, and a recovery goes to exactly the targets that heard the incident, at the
gravest level each one heard.
Pausing service monitoring withholds open-incident reminders for that service.
Confirmed deliveries still receive the recovery when observation resumes.
A watch whose check becomes unavailable and later available again tracks that
as its own incident at every severity: the check coming back closes that
incident with a recovery and never announces a still-firing watch as recovered.
A delivery that fails for a reason that may pass — a connection or DNS
failure, an HTTP 429 or 5xx answer, an SMTP 4xx reply — is retried twice, after
2 and 5 seconds, before it is logged as `event notification failed`; a rejected
message (a wrong URL or token, an SMTP 5xx reply) is not retried at once. Either way the message then waits in the
summary queue described below, which tries again at most once a minute, so a
recovery that could not be sent still closes its incident once it gets through.
A message that reached some of a notifier's recipients (its mailboxes or
terminals) counts as delivered: the failure is logged and nobody receives it twice.
After a failure that may pass, the notifier's next messages go straight to its
summary queue, which makes a single attempt a minute, until a delivery works
again: a notifier that does not answer does not hold back the others.
Retries run on the notification queue and never delay a monitoring cycle or a
configuration reload. An alert whose service or watch a reload removes while it
is being sent opens no incident.
Delivery state survives daemon restarts and config reloads when it can be
persisted. If SQLite cannot write (for example, a full root filesystem),
confirmed deliveries remain in a bounded memory overlay. That overlay also
holds recovery and reminder receipts, so an old database row cannot repeat an
already delivered message. Persistence retries at most once per minute during
an outage, even without reminders configured; recovery flushes receipts without
resending them. A restart before the receipts become durable can repeat an
initial alert. If a receipt lookup fails, the daemon keeps the latest event for
each affected incident and channel and retries it on the next minute scan, even
with reminders disabled. Up to 256 such pairs fit in memory. Further new pairs
are dropped while the queue is full, and a daemon restart clears the queue.
At 4096 pending write receipts, new deliveries are skipped and a bounded
error is logged; existing receipts are never evicted to make room. An open incident
whose service, check, rule, watch, metric or app is no longer configured (or no
longer enabled) after a restart or reload is forgotten, since nothing can send its
recovery any more; it is not reminded again. An open incident of a service
check or rule that is still configured is handed to the new worker, even when
the service's configuration changed: its first healthy observation sends the
recovery and closes it, and a check or rule that is still failing continues the
incident without announcing it again. An open incident of a watch or application watch
whose restored state shows it already over gets the recovery it never delivered
(still queued when `sermod` stopped, a delivery that failed, a full queue, or a
notifier removed and added back while the incident was open); one the watch
still holds open is kept. The `process`, `process_policy`, `unowned_processes`
and `db_queries` watches keep their incidents in their own state and close them
themselves. If `repeat_interval` is set, an open incident is reminded at that interval, even
when the underlying check emits no new event. Without it, open incidents are
announced only on state changes. A remediation rule's episode closes with the
`recovered` event emitted when its condition clears, so its next firing is a
new episode. Operational errors without a recovery edge are limited to once
per 24 hours by default, or to `repeat_interval` when set. One-shot notices (a
service restart notice, a reclaimed stale lock, a process a `process` watch
reports, a change a `file` watch sees) are sent every time
they occur, subject to the burst budget; they open no incident and are never
reminded.
The detailed event log remains unchanged, including per-PID `process_policy`
events; Slack groups those under their watch. A
[`db_queries`](rules.md#running-database-statements-db_queries) watch opens one
incident **per statement** (its event check is `query:<key>`): each long
statement is announced on its own and recovered when it ends, with each target's
`min_severity` applied as usual. A `process_policy` watch emits
one aggregate recovery when its violations clear, including after a daemon
restart.

**Burst protection.** Per daemon and named notifier, `event_notify` allows 20
individual delivery attempts per minute, plus 5 reserved for critical alerts or
severity escalations. Excess deliveries are coalesced by incident into at most
one summary per minute, with up to 20 entries, highest severity first. The
summary names affected targets and includes shortened details; the ordinary
event history remains available subject to storage health. Only a successfully
delivered summary advances the included incidents' delivery state. Transport
retries retain the bounded retry policy above.
A queued escalation keeps its highest severity when the individual-delivery
budget resets; a lower-grade sample cannot erase it before delivery.

The summary queue holds at most 256 incident entries per notifier; additional
omitted deliveries are counted in the next summary. A fault that clears before
its opening summary is delivered is dropped without an orphan recovery; a
one-shot notice waits for the summary even when its rule recovers. If a
newer event is waiting for a receipt lookup, its summary entry waits for that
lookup as well. Other incidents remain eligible for delivery. Queued
summaries are memory-only and can be lost on restart, and so can an alert this
route had queued or was sending when `sermod` stopped: the incident continues after
the restart without being announced again. These budgets apply to
services, watches, apps, one-shot notices and reminders on this route; per-site
`then.notify`/rule notifications are independent. To avoid duplicate messages,
use a single route to each channel (for example, `event_notify` plus explicit
`notify: none` on action sites that would otherwise reach that channel).

Internal service-cycle, rule and watch state-write errors are grouped into one daemon
`state-persistence` incident. The event/log reports at most once per minute while
writers fail, and recovery follows when the failing writers succeed or are
removed from configuration. Watch cycles retry failed state writes even when
the monitored state stops changing; retrying a saved action's policy state
does not execute the action again. After a restart, the first successful state write
can close a previously delivered persistence incident. Snapshot/event-log write errors and notification
queue overflow logs are also rate-limited. Service operation outcomes keep their
individual audit events.

This route is independent of per-site `notify` selections and of `dry_run`:
it delivers health events while automatic remediation and hooks stay simulated.
Panic mode suppresses delivery. A recovery during panic mode sends nothing but
still closes its incident, so it is not reminded afterwards and the next failure
is announced as a new incident. A target with an ordinary notification action
can still produce a second message from that separate route. Delivery is best
effort through a bounded queue so a slow notifier cannot stop monitoring;
overflow and delivery errors are logged. Use `targets: none` to disable the
route. A config reload updates the selected notifiers and reminder interval.

## Telegram report bot

The optional top-level **`telegram_bot`** section runs an interactive,
**read-only** Telegram bot inside `sermod`. Where a `telegram` notifier *pushes*
alerts, the bot lets an operator *ask* for reports on demand: send it `/status`
and it replies with the current fleet summary. It can never change the host — it
only reads the same state the web dashboard serves.

It receives commands over Bot API **long polling** (`getUpdates`), so it needs
no inbound port, no public exposure and no reverse proxy — matching Sermo's
outbound-only posture. The bot token stays inside the API URL and is scrubbed
from logs and errors, exactly like the `telegram` notifier.

```yaml
# /etc/sermo/sermo.yml
telegram_bot:
  token: "${env:TELEGRAM_BOT_TOKEN}"   # bot token from @BotFather
  allowed_chats:                       # required: only these chats are answered
    - 123456789
    - -1001234567890
  # poll_interval: 30s                 # optional getUpdates long-poll timeout
  # enabled: false                     # optional; omitted => enabled
```

- **`token`** — the bot token from `@BotFather` (used for both `getUpdates` and
  replies). Prefer `${env:...}` so it is not written in a file. Optional: when it
  resolves empty (the env var is unset) the bot simply stays inactive and the
  rest of the config still loads.
- **`allowed_chats`** — the list of numeric chat ids the bot answers. A message
  from any other chat is ignored, never answered. This is the access control:
  keep it to the operators/groups that may query the daemon.
- **`poll_interval`** *(optional)* — the long-poll timeout, default `30s`,
  clamped to `1s`–`10m`.
- **`enabled`** *(optional)* — set `false` to keep the section but stop polling.

Commands (all read-only):

| Command | Reply |
| --- | --- |
| `/status` | fleet summary: services ok/failing, monitored/paused, recent errors, host uptime |
| `/services [name]` | the service list, or one named service's state and health |
| `/watches` | host and service watch states |
| `/sla <service>` | availability windows (hour…year) for a service |
| `/events [count]` | the most recent events (default 10, max 50) |
| `/help` | the command list |

A reply longer than Telegram's 4096-character message limit arrives as several
consecutive messages, split at line breaks; beyond eight messages the rest is
cut and marked `… (truncated)`.

Reloading (`sermoctl daemon reload` / `SIGHUP`) applies changes to `token`,
`allowed_chats` and `poll_interval` without a restart. The bot starts only at
boot, when the section is present and enabled. **Enabling it after `sermod`
started without it, `enabled: false` included, requires a restart** (the same
rule the web UI follows for its port).
On startup, after a reload that changes the `token`, and when a bot with
`enabled: false` is enabled again, the bot discards the commands already queued
for that token, so it never replays old requests.

## MCP access (`mcp:`)

The optional top-level **`mcp`** block sets what MCP clients, such as AI
assistants, may do through `sermoctl mcp`. Each MCP tool is one `sermoctl`
command, with the same guards, locks and events. Without the block no tool is
offered.

```yaml
mcp:
  access: read                 # level of a server started without --client
  clients:
    oncall: { access: admin }  # `sermoctl mcp --client oncall`
  redact: ["internal.example.com"]
  max_output: 256K
```

| Key | Default | Meaning |
| --- | --- | --- |
| `access` | `none` | `none`, `read`, `backup`, `write` or `admin`, each including the ones before it |
| `clients.NAME.access` | required | The level of the client `NAME`, which replaces `access` |
| `redact` | none | Exact strings replaced by `[REDACTED]` in every result |
| `max_output` | `256K` | Bound on a command's stdout and stderr each, `16K` to `4M` |

`read` reports state with command lines cut to the executable; `backup` adds
sessions, full command lines and configuration validation; `write` adds
reversible controls (monitoring, mutes, silences, probes, preflight, refreshes,
notifier tests, mount alerts); `admin` adds service operations, session closes,
expansion, mounts, buttons, panic mode, lock release and daemon reload. The
tools of each level, the root helper, its sudoers rule and SSH access are in
[docs/mcp.md](mcp.md). sermod does not read this block.

## Host watches

The sections below document each type's **watch form** — cadence, `for:`
windows, actions. The check semantics themselves (fields, verdicts, result
data) are documented once per type in [Checks](rules.md#checks); where a type
appears in both documents, rules.md is the reference and this page points to it.

`watches` monitor host-level resources independently of any service and run a
**hook** (a local command) and/or send **notifications** (to named `notifiers`)
when a threshold is crossed. They are daemon configuration; a global `watches`
document never merges into a service. (A service can also declare its own
`watches:` block scoped to that service — see
[Service watches](#service-watches-scoped-to-a-service) below.)

> **Tip — generate configuration interactively.** `sermoctl wizard` can write
> three different surfaces. The storage assistant (`volume`) prints storage
> watch documents and writes one file per target under `/etc/sermo/storages`.
> Watch assistants (`net`, `uplink`) print watch document previews and, if
> accepted, write one watch per file under a watch-type directory such as
> `/etc/sermo/networks` or `/etc/sermo/watches`; the wizard adds that directory
> to `paths.watches`. That edit keeps the file's comments and key order when it
> can (a flow-style `paths: {…}` mapping or an empty file is re-rendered without
> comments), copies the original to `sermo.yml.bak` first — or to a timestamped
> `sermo.yml.bak.<UTC time>` when that backup already exists, so the original is
> never overwritten — and replaces `sermo.yml` atomically with its mode and owner.
> Service assistants (`service`, `docker`, `vm`) write
> one service file per target under `services/` and ensure that
> `paths.services` loads it; `docker` and `vm` add `control.type: docker` or
> `control.type: libvirt` plus matching check-only watches. The mount assistant
> (`mount`) lists `/etc/fstab` mount points and writes safe storage watch files
> with a `mount:` block under `/etc/sermo/mounts`; it does not mount or unmount
> while generating config.
>
> `sermoctl wizard volume` creates storage checks for mounted local and
> network/distributed filesystems (threshold as a percent or size, optional
> auto-expand for LVM-backed filesystems), excluding pseudo/control filesystems
> such as `rpc_pipefs`. `sermoctl wizard net` covers interface state, errors,
> speed and address; type `active` to pick currently up non-loopback
> interfaces. `sermoctl wizard uplink` generates the layered internet-uplink set
> for an interface: link state, assigned address, default route, bound ping and
> DNS resolution through the system resolver; type `default` to use the detected
> default-route interface.
> `sermoctl wizard service` detects installed catalog services and enables them
> with service files (see [services](services.md)); when several services
> are selected, port overrides are skipped unless explicitly reviewed, and known
> config files can be added as a periodic `watches.config-files` check-only entry
> with a default `60m` interval. Run with no argument to choose from the list.
>
> A target that is already configured is not written again, whatever name it has
> there: the service assistants skip a unit, container or domain that a service
> covers, and `volume` and `mount` refuse a path that has a `storage` watch.
>
> On finishing, the wizard offers to delete managed files whose target is no
> longer detected from the current generated output directories; both questions
> suggest `n` and need an explicit answer, and nothing is deleted unless the new
> files were written. For services it only offers files
> that `uses:` a catalog service no longer installed, or whose Docker container
> or libvirt domain no longer exists; a service without `uses:` (a generic unit,
> which is detected only while active, or a hand-written service) is never
> offered, nor is one with its own `service:` unit or a container or domain on
> another endpoint; an alias in `uses:` counts as the service it names. For
> volumes it only offers `storage` watches without
> `mount:` whose path no longer exists, and for `net` and `uplink` only `net`,
> `route` and `icmp` watches whose interface is missing, never one that selects
> it by IP or MAC. A target written with a `${variable}` is never offered. New assistant
> types can be added over time. At any multi-select prompt you can
> type item numbers (`1,3`), the keyword `all`, or an option's name. When asked
> for notification targets the numbered list shows only the notifiers defined in
> the config; the reserved answers `all` / `none` / `default` are offered in the
> question itself — even when the config defines no notifiers: type `all` to
> notify every configured notifier, `default` to inherit the global default, or
> `none` to generate `notify: [none]` and suppress delivery. `none` and
> `default` are always accepted. When `default` has nothing to inherit (no
> global `notify` configured) it degrades to a monitor-only watch
> (`notify: [none]`) with a one-line note — it never re-asks or aborts. The
> wizard asks for monitor state (`enabled`/`disabled`/`previous`) and an optional
> check interval. The mount assistant skips both questions: `sermod` monitors its
> watches from startup at the global interval, so one for a `noauto` mount fails
> while that is not mounted.

A watch's `then` block (when present) declares the actions taken when it
fires — a `hook`, a `notify` list, an `expand` or `remount` (storage only), a
`kill` (`process` and `unowned_processes` only), a `makestep` (clock only), a
`kill_query` (service `db_queries` only), a `drain_output` (`terminal_output`
only), or any combination. A single-check
watch may add a `recover_hook` that runs once when it stops firing (see
[Checks](rules.md#checks)).

**Omitting `then` entirely** is supported and means *alert-only / monitor-only*:
the `check` + `for` (or per-metric conditions) are still evaluated; when the
window is satisfied the watch emits a `firing` event (visible in the web UI
Watches tile, "failed" state badge, failed filter, and in the event log under
the watch expansion). When a previously firing watch clears, it emits
`recovered` and the watch returns to `ok`. No hook is executed and no
notifications are delivered (global `notify:` defaults are **not** inherited
for bare watches).

A `process` watch, and a `file` watch for a change that is over once it is seen
(size, permissions, owner, a deleted optional path), record one `firing` event
per process or change, with or without `then`. No `recovered` follows, so the
event does not mark the watch as failed.

With no firing actions configured, `dry_run` and panic mode add no simulated or
suppressed-action event: the finding itself is still recorded.

```yaml
watches:
  memory:
    monitor: disabled
    interval: 30s
    check:
      type: memory
      used_pct: { op: ">=", value: "90%" }
    for: { cycles: 3 }
    # no then: alert-only (web + events only; no notify/hook even if globals exist)
```

If you want actions, write an explicit `then:` block. Inside it, omitting the
`notify` sub-key inherits the global default (or you can list names, or use
`notify: [none]` to opt out while still declaring e.g. a hook).

Use `notify: [none]` (in an explicit `then`) to suppress notifications: alongside
another action (for example `expand`), or on its own as a monitor-only watch
(state and events without delivery). It is always valid, whether or not a
global `notify` default is configured.

**Notification cadence.** A firing watch delivers its `notify` **once**, on the
rising edge — when the alert starts. It does not re-notify every cycle while the
condition persists, and by default the `firing` event is also recorded only on
that edge. The `hook` still runs each firing cycle. When the watch clears and
later fires again, the next episode notifies afresh. To get a periodic
**reminder** while a watch stays firing, set `then.notify_interval` to a
positive duration: the notification is re-sent once that interval elapses. It
only affects delivery, so it requires `notify` targets. Both the edge-triggered
default and `notify_interval` apply to storage watches, the standard
single-shot service checks, and the `net`/`icmp`/`swap` metric watches. The
`file` and `process` watches have their own notification model — one event per
changed path or matching pid — and ignore `notify_interval`. A `process_policy`
watch records an alert for every sample whose PID lacks a readable start time,
because it cannot safely identify that PID incarnation; if configured,
`notify_interval` still paces notifier delivery for those alerts.

**Event/notification emission.** Automatic `firing`/`alert` events and their
notifications default to `on_change`: emit when a watch or rule enters a firing
episode, then emit `recovered` when it clears. Set top-level `emission` to
restore per-cycle output globally, or override only a specific rule/watch with
its own `emission:` block:

Watch episodes, `for`/`within` progress, reminder timing and automatic-action
pacing survive daemon restarts; an unchanged active condition is not emitted or
notified again merely because `sermod` restarted. An alert or a recovery whose
notification a reload or a stop interrupts is sent again by the daemon that goes
on; a notifier that had already accepted it can therefore receive it twice.

```yaml
emission:
  events: on_change    # on_change | every_cycle
  notify: on_change    # on_change | every_cycle

watches:
  storage-root:
    emission: { events: every_cycle }
    # ...

rules:
  warn-down:
    emission: { notify: every_cycle }
    # ...
```

`emission` is valid only globally, under `rules.*`, and under `watches.*`; a
service does not have a service-wide emission override. Real operation result
events remain audit events and are recorded whenever an operation is attempted.
A remediation rule announces its alert with each attempt that runs, which the
cooldown spaces. An attempt the engine refuses before acting (blocked, skipped
or failed preflight) starts no cooldown and is tried again after the refusal
wait in [remediation policy](rules.md#remediation-policy): those attempts share
the episode's one alert, each with its own result event.

`emission.events` also governs the `error` events a worker emits for failures it
cannot act on: a rule condition that cannot be evaluated at all (a version probe
whose binary refuses to run), a guard that cannot be evaluated while its rule
keeps firing, and a failing state store (a full disk). Under `on_change` each is
reported when it appears and again whenever its message changes or it returns
after a clean cycle, not once per cycle for as long as the host stays broken.
Store-level errors belong to no rule and follow the global policy.

```yaml
# /etc/sermo/storages/storage-root.yml
name: storage-root
monitor: previous
check:
  type: storage
  path: /
  used_pct: { op: ">=", value: "90%" }
for: { cycles: 3 }
then:
  notify: [ops-email]
  notify_interval: 30m     # re-notify every 30m while still firing
```

Use `dry_run: true` when you want automatic actions wired for a trial run, but
you do not want non-console side effects yet. It is available in `defaults`, in
each service, in each watch entry and in each alert or remediation rule. A
target-level setting overrides `defaults.dry_run`. A rule, or a service watch
with `then.action`, can only add a rehearsal: its `dry_run: false` does not make
a dry-run service act.

Dry-run applies only to automatic actions driven by monitoring/rules:

- service remediation operations (`start`, `stop`, `restart`, `reload`,
  `resume`) are evaluated but not executed, including when another service's
  remediation cascades to the service through `also_apply`;
- service-owned `version.on_change` / `config.on_change` monitors inherit the
  service's `dry_run` flag, so their non-console notifications are suppressed;
- watch actions (`hook`, `recover_hook`, `expand`, `remount`, `kill`,
  `kill_query`, `makestep`, `drain_output`) are evaluated but not executed;
- notifications are suppressed except `wall`, which is still delivered for local
  console visibility. The separate top-level `event_notify` event route remains
  active unless panic mode is enabled.

Manual operator actions are not dry-run gated: CLI/Web start, stop, restart,
reload, resume, monitor/unmonitor, mount/umount and other explicit operations
still execute normally.

A dry-run watch still runs its check and window, emits the normal `firing` event
when it would fire, then emits a `dry-run` event describing the actions it would
run. If an expansion or remediation would currently be blocked by policy, the
`dry-run` event reports the suppression, but dry-run does not advance
cooldown/backoff state.

```yaml
# /etc/sermo/sermo.yml
defaults:
  dry_run: true
```

```yaml
# /etc/sermo/services/apache-main.yml
name: apache-main
uses: apache
dry_run: false  # override the global default for this service
checks:
  http: { type: http, url: "http://127.0.0.1/" }
rules:
  restart-http:
    type: remediation
    if: { failed: { check: http } }
    then: { action: restart }
```

```yaml
# /etc/sermo/sermo.yml
watches:
  load:
    monitor: previous
    dry_run: true
    check:
      type: load
      per_cpu: true
      load5: { op: ">", value: 1.5 }
    for: { cycles: 3 }
    then:
      hook: { command: [/usr/local/bin/sermo-load-alert.sh] }
      notify: [ops-email]
```

Use `dry_run` for host watches while you are proving thresholds, hook argv/env,
notifier routing or `then.expand` / `then.remount` / `then.makestep` policy gating. Remove it when
automatic actions should actually execute. If you only want a long-term
dashboard/log signal, omit `then` entirely or use `notify: [none]`; those are
monitor-only configurations, not action rehearsals.

A watch supports the same top-level `monitor` flag as a service/daemon:
`enabled` (the default) forces monitoring on at daemon start/reload, except for
the pause of a storage `umount`, `disabled`
builds the watch but starts it paused, and `previous` restores the last persisted
runtime state. This is distinct from `enabled: false`, which disables the watch
entry structurally and no runtime watch is built. Use `monitor: disabled` when
you want the watch visible in the web UI and available for an admin to resume
with **monitor**.

Storage, network and generic host monitors all live in watch documents loaded
from `paths.watches`. The directory name is just classification for operators:
`storages/`, `networks/`, `mounts/` and `watches/` are all normal watch dirs
when listed under `paths.watches`. A watch document is a normal YAML file with
top-level `name`, optional `display_name` / `category`, and the watch fields:

```yaml
# /etc/sermo/storages/storage-root.yml
name: storage-root
category: storage
monitor: previous
check:
  type: storage
  path: /
  used_pct: { op: ">=", value: "90%" }
then:
  notify: [ops-email]
```

```yaml
# /etc/sermo/watches/memory.yml
name: memory
category: host
monitor: previous
check: { type: memory, used_pct: { op: ">=", value: "90%" } }
then:
  notify: [ops-email]
```

Keeping wizard output in separate files makes it easy to remove or review one
target without rewriting the whole global config. Notifier fragments follow the
same one-entry rule under a top-level `notifiers:` map in `paths.notifiers`.
The compact reference examples below still use global `watches:` maps; when you
store the same watch under a directory listed in `paths.watches`, move the entry
name to top-level `name:` and keep the inner fields at the top level.

These conventions keep the per-type sections below short:

- **Hook environment.** Every watch hook receives `SERMO_WATCH` (the watch name),
  `SERMO_CHECK_TYPE`, `SERMO_VALUE` (the breaching reading) and `SERMO_MESSAGE`,
  plus **every key the check puts in its result `Data`, exported as
  `SERMO_<UPPER_KEY>`** (non-alphanumeric characters become `_`). Each type lists
  only its notable extra keys as *Hook extras*.
- **Hook outcome.** A hook can assert what its command returned. By default a
  non-zero exit makes the hook fail (a `hook-failed` event); set `expect_exit`
  to treat another code, or a list of codes such as `[0, 1]`, as success.
  `expect_stdout` / `expect_stderr` additionally check the captured output — a
  plain string requires that substring, or an `{op, value}` mapping compares the
  trimmed output with the same operators as an http check's `expect_body`
  (`== != > >= < <= contains =~`). A failed assertion is a `hook-failed` event
  with the mismatch detail.

  ```yaml
  then:
    hook:
      command: [/usr/local/bin/notify, alert]
      timeout: 10s                            # optional; default engine.default_timeout
      expect_exit: 0                          # default; success exit code
      expect_stdout: "queued"                 # output must contain this
      expect_stderr: { op: "==", value: "" }  # …or an {op, value} comparison
  ```

  The same `expect_exit` / `expect_stdout` / `expect_stderr` fields work on a
  `command` check (see [Checks](rules.md#checks)). Command checks also support
  `user` to run the argv as a specific OS user; hook commands do not. A hook
  accepts `command`, `timeout` and these three fields; any other is an error.
- **Evaluation model.** A **level check** (any condition-style type with
  numeric predicates — see the type table's style column in
  [Checks](rules.md#checks)) fires
  when **every present predicate holds** (on `smart`, `sensors` and `lvm` any one
  is enough) — a predicate is `{op, value}` with the operator set `>= > <= < == !=`; declare
  at least one, and add `for: { cycles: N }` or `for: { duration: 6m }` to
  require a sustained condition first.
  Predicate values share one grammar across every level check: a `*_pct` field
  accepts a number or an explicit `%` suffix in 0–100 (`90` or `"90%"`), a
  `*_bytes` field **requires** a size suffix (`K`/`M`/`G`/`T`, e.g. `10G`), and
  any other field is a plain number. A
  **stateful check** (counter deltas — net `errors`, swap `io`, `oom`, `coredump`; count
  growth with `delta`/`within`; and change detection — net/icmp
  `state`/`speed`/`latency`, `file`, `process`; and rate
  computation — `diskio`) compares
  against a baseline carried across cycles: the **first cycle primes the baseline
  and never fires**, and a counter reset clamps the per-cycle delta to zero. For
  net `errors`, swap `io`, `diskio`, `oom` and `coredump` that first cycle reads
  `skipped`. An open alert waits for a measured delta before it can clear. An
  operation only takes that first sample, so
  [a guard cannot read a stateful check](rules.md#guards).

### Silencing a watch alarm

The bell button on a watch acknowledges its current alarm until the watch's
confirmed state changes. It is available to administrators for both host and
service watches. A crossed bell and `alarm silenced` identify an acknowledged
alarm; the row, health totals, readings and history still show its actual state.
The attention banner, favicon and browser notifications omit the silenced watch.

Silencing suppresses the watch's `then.notify`, global `event_notify`, reminders
and queued notification summaries. A message already handed to a transport
cannot be recalled. Sampling, history, hooks and other configured actions keep
running, including automatic remediation. Use `unmonitor` to pause monitoring.

The alarm rearms on confirmed recovery, escalation, loss or return of observation,
a device health transition, or an incident change in another metric or database
statement. Changes to a value, message or timestamp alone do not rearm it. Normal
`for`, `within` and `clear` windows still apply. An unchanged configuration reload,
daemon restart or browser refresh preserves the acknowledgement; changing the
watch definition invalidates it on the next observation.

The command-line equivalent is `sermoctl watch silence WATCH`. API clients read
`alarm.revision` from the watch listing and submit
`POST /api/watches/{name}/silence?revision=REVISION`, using the usual administrator,
CSRF and configuration-generation gates. A revision from an older state is
rejected. The acknowledgement is persisted under `engine.state` and its operator
outcome is recorded in the event log; there is no YAML setting to disable alarms.

### `then.expand` — volume growth (storage watch)

A storage watch can grow the LVM-backed filesystem under the checked path
automatically when it runs low. The expansion is native (Sermo
orchestrates it in Go, invoking only `lvs`/`vgs`/`lvextend` and the filesystem
grow tool — `resize2fs`, `xfs_growfs` or `btrfs` — which have no Go API):

```yaml
# /etc/sermo/storages/expand-backup.yml
name: expand-backup
monitor: previous
check:
  type: storage
  path: /mnt/backup
  free_pct: { op: "<", value: "10%" }
for: { cycles: 3 }                    # confirm low for 3 cycles first
policy: { cooldown: 30m }             # at most one expansion per 30m (see below)
then:
  expand: { by: 5G }                  # grow by up to 5G (capped to VG free)
  notify: [ops-email]                 # optional: report the outcome
```

`expand.by` is the amount to grow by (`K`/`M`/`G`/`T`, binary units). It is
**capped to the volume group's free space**, and when the VG has no free space
the action fails and is reported — Sermo never shrinks or reformats. A thin
logical volume grows virtually and never uses VG free space, so it is capped to
its **thin pool's free data space** instead, and a full pool fails the action
rather than over-committing it. Scope: LVM logical volumes with an ext2/3/4,
xfs or btrfs filesystem; a non-LVM or otherwise unsupported volume fails
cleanly rather than guessing.

For a mount reported as `/dev/dm-N`, Sermo looks up the kernel device
number from `/proc/self/mountinfo` in LVM. Growth requires a matching
minor number and exactly one logical volume for that major and minor.

Each expansion first runs the filesystem grow tool, a no-op when the filesystem
already fills its volume. If an earlier attempt extended the LV but its
filesystem grow failed, that step recovers the space and the expansion stops
there; if the grow still fails, the LV is not extended again. The failure of a
grow that follows `lvextend` says by how much the LV was already extended, and
every failure carries the reason the tool gave.

Because watch actions are evaluated while the condition holds, an `expand`
action should always carry a watch-level **`policy`** block (same fields as
service remediation: `cooldown`, `backoff`, `max_actions`/`max_actions_window`)
so the volume is not extended on every tick while it stays low. A watch's
`policy` paces only the actions `expand`, `remount`, `makestep`, `drain_output`
and `kill_query`, never a hook or a notification: `sermoctl config validate`
warns about a policy on a watch with none of them. The action runs
at most once per cooldown window; each attempt — success or failure — starts the
cooldown, so a failing expansion is not retried every cycle. A `backoff` ends on
the first cycle the watch is not firing after the cooldown it set has run out, so
the next incident starts again from `initial`, and a watch that flaps inside
that cooldown keeps paying for it. Outcomes are
recorded as `expand` / `expand-skipped` / `expand-failed` events; cooldown skips
follow the watch's event emission policy (`on_change` by default,
`every_cycle` when configured).

When the web UI is enabled, a storage watch with `then.expand` also shows an
**expand** action, and `sermoctl watch expand WATCH` runs the same request from
the command line. It grows the volume behind the configured `check.path` by
`expand.by`; the request names neither a path nor a size.

To let an administrator choose the size of a manual expansion, add
`expand_control` with the largest growth one request may ask for:

```yaml
# /etc/sermo/storages/expand-backup.yml (continued)
expand_control:
  max: 50G                            # a manual expand may ask for up to 50G
```

The dashboard's expand action then asks for a size (empty keeps `expand.by`),
and `sermoctl watch expand WATCH --by 20G` sends one. A size above `max`, or
without a `K`/`M`/`G`/`T` suffix, is refused and recorded as `expand-skipped`.
The chosen size is still capped to the volume group's or thin pool's free space,
like `expand.by`. `expand_control` alone, without `then.expand`, offers only the
manual expansion: the watch never grows the volume by itself, and each request
must name a size. The automatic action always uses `expand.by`.

Manual and automatic expansions of the same `check.path` share one operation
lock under `<engine.runtime>/ops`, and each is bounded by
`engine.operation_timeout`. An expansion requested while another one of that
path is still running is refused, not queued, so the volume never grows twice
for one request; the refusal is recorded as `expand-skipped`, and when it hits
the automatic action it also starts that watch's cooldown.

### `then.remount` — repair a hung, stale or missing mount (storage watch)

A storage watch whose check asserts `mounted: true` can repair its mount: when
the path is not mounted, is mounted but does not answer (an NFS server that
went away, a mount left hung by a network cut), or is still mounted from a
block device that is gone (a disk unplugged while mounted), Sermo detaches it
and mounts it again. One entry serves any such mount, from `/etc/fstab` or from
autofs:

```yaml
# /etc/sermo/mounts/mount-nas.yml
name: mount-nas
category: storage
interval: 1m
check:
  type: storage
  path: /mnt/nas
  mounted: true                       # required: it reports the mount hung or missing
  free_pct: { op: "<", value: "10%" }
  timeout: 10s                        # how long statfs may take before the mount is hung
for: { cycles: 3 }                    # a slow server that wakes up within 3 cycles is left alone
policy: { cooldown: 30m }             # required: at most one remount per 30m
then:
  remount: {}
  notify: [ops-email]
```

The repair, all under the mount's operation lock (the one manual
`sermoctl mount`/`umount` use):

1. a forced unmount (`umount2` with `MNT_FORCE`, which fails the requests a
   dead NFS server left pending), then a lazy one (`MNT_DETACH`) if the
   filesystem is still there. Sermo calls the system call itself: `umount(8)`
   resolves the path and its NFS helper talks to the server, so on a hung
   mount they hang as well;
2. `mount <path>` when `/etc/fstab` declares the path, or nothing when an
   autofs mount (the path itself or a parent such as `/net`) mounts it again on
   access. A path that is neither is a failure, reported as such;
3. a `statfs` of the path within 30 seconds confirms the new mount answers, and
   the mount table that something is mounted there. A `mount` that exits 0
   without mounting (`nofail` with the disk absent, an NFS `bg` entry whose
   server does not answer) is a failure.

It never signals the processes using the mount; a process blocked in the old
mount gets an I/O error when the forced unmount aborts its request. The
refcount of a `mount:` block is not touched. The root filesystem is refused.

The action runs only when the check reports a mount failure — `mount_failure`
is `missing`, `hung` or `stale` (`SERMO_MOUNT_FAILURE` to a hook). A stale
mount is detached the same way; mounting it again succeeds once a disk is back,
and until then each attempt is a `remount-failed` event, one per cooldown. A watch firing for
space alone is not remounted, and a watch firing for its mount never runs
`then.expand`, which would grow the volume under the parent filesystem.

**`policy.cooldown` is required and must be positive**, as for `then.makestep`:
every attempt, successful or not, starts it, so a server that stays down is not
unmounted on every cycle. Outcomes are recorded as `remount` /
`remount-skipped` / `remount-failed` events, and top-level `event_notify`
delivers a failure. `dry_run: true` reports `would run remount` instead, and
panic mode suppresses it like every other action.

### `then.makestep` — forced clock correction (clock watch)

A `clock` watch may carry a native `then.makestep` action: Sermo asks the local
chronyd to correct the system clock immediately. It sends chrony's `REQ_MAKESTEP`
— the command `chronyc makestep` sends — over chronyd's Unix command socket. No
external process, no operator script.

```yaml
watches:
  clock-step:
    interval: 1m
    check:
      type: clock
      source: chrony
      socket: /run/chrony/chronyd.sock
      max_offset: 5s
      timeout: 3s
    for: { cycles: 3 }
    policy:
      cooldown: 30m
    then:
      makestep:
        socket: /run/chrony/chronyd.sock
      notify: [ops-email]
```

`socket` is the only field and defaults to `/run/chrony/chronyd.sock`. There is
no host/port form and a `host:` or `port:` here is rejected, not ignored:
chronyd's UDP command port is its monitoring-only channel and refuses privileged
commands outright, so the step is only ever possible over the socket. sermod runs
as root and must be able to write to it.

**`policy.cooldown` is required and must be positive.** Unlike `then.expand`, a
watch that omits it is rejected at validation and refused by the builder: a step
is a clock *discontinuity*, not an idempotent nudge, and an ungated action runs
on every firing cycle. Each attempt — success or failure — starts the cooldown,
so a daemon that refuses is not hammered.

**The action only ever fires on an offset breach.** A clock check fails for
several reasons, and only an offset breach is one a step can fix; stepping
because the source is unsynchronized, too distant or too dispersed would jump the
clock by an unknown or zero correction. The check reports which one it was as
`clock_failure` (`offset`, `unsynchronized`, `stratum`, `root_dispersion`, and so
`SERMO_CLOCK_FAILURE` to a hook), and any value other than `offset` is skipped
with the reason recorded.

`dry_run` suppresses watch action-site notifiers except `wall`; it is for
rehearsing a watch you intend to arm. For an alert-only tier, configure a watch
without the action — that is what `examples/watches/clock.yml` and
`examples/watches/clock-ceph.yml` do (`clock-makestep.yml` carries the
action). Top-level `event_notify`
can separately deliver the watch's alarm events while it stays in dry-run.

Results are recorded as `makestep` / `makestep-skipped` / `makestep-failed`
events. `dry_run: true` and panic mode both suppress it exactly like the other
actions, and there is deliberately **no** web action button: a one-click clock
step does not belong in a browser.

Pointing the check at the same `socket:` the action will command is worth doing —
a passing check is then standing evidence that the socket is reachable before the
action ever needs it.

**`then.makestep` is chrony-only, because chrony is the only one of the three
time daemons that offers a "correct the clock now" command.** ntpd exposes none,
and systemd-timesyncd's entire D-Bus surface is `SetRuntimeNTPServers` — while
`org.freedesktop.timedate1.SetTime` is refused outright whenever NTP
synchronization is enabled, which is exactly when a time daemon is running. For
those two the forced correction is a **restart of the daemon**, which is what the
shipped `ntpd` and `systemd-timesyncd` catalog services do:

```yaml
# catalog/services/ntpd.yml (and systemd-timesyncd.yml)
watches:
  restart-if-clock-drifting:
    check:
      type: clock
      servers: [time.cloudflare.com, pool.ntp.org]
      max_offset: 5s
      optional: true
    for: { duration: 15m }
    then:
      action: restart
```

That route goes through the **safe operation engine** — locks, guards, preflight
and the service's `policy.cooldown` — exactly like a manual `sermoctl restart`.
Two differences from `then.makestep` are worth knowing: it restarts the daemon
rather than stepping the clock in place, and a rule fires on *any* check failure,
so an unreachable NTP server can trigger it. Hence the two servers and the long
window; point `servers:` at your own NTP hosts.

**Never enable this on a ceph mon or osd host.** A clock jump can cost a monitor
its quorum. Use an alert-only watch there; see `examples/watches/clock-ceph.yml`.

`then.notify` lists notifier names (each must be defined under `notifiers`). For
the multi-metric watches (`net`, `icmp`, `swap`) the `notify`/`hook` live in each
metric's own `then`, so a metric can have its own targets. The notification's
subject/body carry the watch's message and the same `SERMO_*` fields a hook
receives.

For a `raid` watch, `then.notify_on` filters when its normal `then.notify`
targets receive delivery: `on_degraded`, `on_recovering`, `on_good`, or
`on_array_change`. Define as many named notifiers and templates as needed; every
selected notifier receives the structured RAID fields. It cannot be combined
with `then.notify_interval`. Transitions, like those of an `lvm` watch, compare two
samples of the running configuration: a change that happens while `sermod` is
stopped or reloading, or whose delivery a stop cuts, is not notified.

### Manual RAID reconstruction control

Manual RAID control is disabled unless a single-array RAID watch opts in:

```yaml
name: raid-md0
check:
  type: raid
  array: md0
raid_control:
  pause_resume: true
then:
  notify: [ops]
```

The CLI and WebUI can run a short probe for this watch. Pausing reconstruction
uses two confirmations in the WebUI (and `--confirm md0` in the CLI), then
validates the live reconstruction state, locks the array and freezes it by
writing `frozen` to the native md `sync_action` (writing `idle` would only
interrupt the running pass; md relaunches it at once). Resume has the same
preflight, lock and post-write check: it writes `idle`, which clears the freeze
so md restarts whatever recovery or resync the array still needs. It can resume
any frozen configured array; Sermo does not require ownership of the original
pause. While frozen, md starts no resync, recovery or check at all — including
a rebuild onto a newly added spare — so resume the array when the maintenance
window ends; reassembling the array or rebooting also clears the freeze.
`dry_run: true` reports the intended operation without writing.

For an `lvm` watch, `then.notify_on: [on_change]` notifies only when its
effective health changes between `ok`, `warning` and `error`, including recovery.
It cannot be combined with `then.notify_interval`. Panic mode suppresses that
delivery and records the state transition as a `panic-suppressed` event.

**Checks and watches share the same check types.** Any single-shot check —
host-resource and service checks alike, the full set is the type table in
[Checks](rules.md#checks) — can be used as a watch here, and the host-resource
ones can equally be used in a service's check-only `watches:` entries or
explicit `checks:`/rules. Only the multi-metric watch forms (`net`/`icmp`/`swap`
metric blocks) and the stateful `file`/`process` watches are watch-specific.

A `dbus` check without a target verifies the bus itself. To verify a named
service, set both `bus_name` and `object_path`; Sermo resolves its unique owner
with D-Bus auto-activation disabled. The default `probe: peer` checks liveness;
`probe: introspect` can require a `dbus_interface`, and `probe: property` reads
one scalar `property` from the required `dbus_interface`. An unowned but
activatable name passes by default; set `require_owner: true` for a resident
daemon so losing its D-Bus owner is a failure even while its unit remains
active. These fields work unchanged in host watches and service-embedded
watches. See
[the D-Bus check](rules.md#database-connection-mysql--mariadb).

A watch fires its hook on the check's **alert** outcome: threshold crossed for
condition checks, **failure** for health checks
(`http`/`firewall_rules`/`cert`/…), so e.g. an `http` watch alerts when the
answer has the wrong status, a `firewall_rules` watch alerts when the loaded rule
count is below `min_rules`, and a `cert` watch alerts when the certificate is
invalid or expiring. A `tcp`, `http`, `websocket` or connection-protocol watch
also fires when its [endpoint fails](#an-endpoint-that-fails): refused, timed
out, hung up. The multi-metric (`net`, `icmp`, `swap`) watch shape below (a
`metrics:` map, one hook per metric) and the multi-target (`file`, `process`)
types are watch-only; the single-metric form of `net`/`icmp`/`swap` (an explicit
`metric:` field) also works as a service check-only watch or explicit `checks:`
entry (see [Checks](rules.md#checks)).

When the Web UI is enabled, `GET /api/watches` renders watch readings from the
latest daemon watch cycle; it does not start its own command, network, SQL,
firewall, count, disk I/O, `hdparm` or `smart` probes on each dashboard poll.
The Web UI and `sermoctl watch probe` can request one explicit sample for
configured `diskio`, `hdparm`, `lvm`, `raid`, `storcli`, `ssacli` and `smart`
host watches. All but `smart` are read-only samples — a `diskio` probe reads the
counters twice around a short (2s) pause, because its rates are the delta between two
readings and a single one would only be a baseline; the check `timeout:` bounds each
reading, not the pause; a manual `smart` probe instead starts the device's
short self-test with `smartctl --test=short DEVICE`. Its successful command
acknowledgement means the self-test was scheduled, not that the drive is
healthy; scheduled SMART cycles continue to read the drive's identity, health,
attributes and self-test log with `smartctl -i -H -A -c -l selftest -j`.

While a self-test is in progress, the shared Web/CLI state is `testing`; later
daemon samples clear it when the device reports that the test ended. RAID and
LVM watches likewise surface device work as `testing`, `recovering`,
`rebuilding`, `repairing`, `moving` or `merging`, with their reported progress
where available. These are device-operation states, not health verdicts: a
watch whose check fails stays `failed` or `warning` while its device works. The
daemon records the probe and event for the shared Web/CLI view, but does not
evaluate its watch window or run a rule, notifier, hook or remediation action.
To run a watch's real next cycle now instead — its window, notifications and
actions included — use **check now** beside *Next check* in the watch's
expansion, the Watches panel's refresh button for every watch, or
`sermoctl watch refresh` (see [CLI](cli.md)). Both buttons ask first, and only
an operator who may act sees them.

### Service watches (scoped to a service)

A service can carry its own `watches:` block — the same entry shape as a host
watch (a `check:`, an optional `for`/`within` window, and a `then` block with a
fire-and-forget `hook`, `recover_hook`, `notify`, `expand`, `remount`,
`makestep`, `drain_output` or a `db_queries` watch's `kill_query`, or a service
`action`) —
declared **inside the service document**. Events are labelled
`<service>:<watch>`, so a service name, a host watch name and a check name
must not contain `:`. Fire-and-forget entries reuse the host-watch runtime
(firing/recovered windows, hooks, notifiers, dry-run); entries with
`then.action` are desugared to `checks:` + `rules:`.

A stateful `file` watch with `then.notify` or `then.hook` uses `check.paths`
(a list) and the same change conditions as a
[host file watch](#file--filedirectory-attributes-and-freshness),
including `older_than`. A check-only `file` entry, or one with `then.action`,
uses the single-shot file check's `path` and optional `non_empty` instead.

What "inside a service" adds over a host watch is the service's **check
context**, scoped to **everything discovery attributes to the service**: on an
init backend that reports them, the unit's whole control group, plus the
`processes:`/`pidfile:` selector matches and their descendants. That set is wider
than the main process's PID tree — a control-group member whose parent has exited
is still in it (see [`strays`](#strays--processes-the-service-cannot-account-for)):

- `process_count` counts only that set, so it is immune to unrelated host
  processes that share a user or exe. An optional `user`/`exe`/`exe_dir` narrows
  *within* it. Executable filters also count a live process whose executable was
  replaced on disk, using the previous path reported by the kernel. This applies
  to host counts too: an upgrade does not make a running worker absent. The
  separate replaced-binary check still reports its need for renewal, and the
  count grants no signal authority.
- `metric` (`cpu`, `cpu_thread`, `memory`, `io`, …) reads the **service scope**
  by default — the summed reading over that same tree — from a dedicated per-watch
  collector, so its rate deltas never collide with the engine's metric sampling.
- `service` binds to this service's unit.

Host-global checks (`fds`, `storage`, `count`, `load`, `http`,
`tcp_connections`, `ssh_idle`, `terminal_sessions`, …) read the same host resource on either surface — a service
watch does not per-service-clamp them. `tcp_connections` is scoped to a local
listening port, not a service PID tree, so use it only where that port uniquely
identifies the service.

Use fire-and-forget entries for a **hook/notification** tied to a service-local
signal: a growing spool directory, a CPU-hot worker thread, a backlog of files.
Use `then.action` for the compact operation/guard/alert form described below.
The check kinds **not** available here are `net`/`icmp`/`swap` (host/network
multi-metric watches — use the global `watches:` section) and the **`process`
watch** (it matches processes host-wide and can `kill`, which is unsafe from a
service scope — use `process_count`/`metric` for service-scoped process
monitoring, or a host watch). A system-scope metric, `scope: system`, is allowed
but only ever alerts — it must never drive a service operation action.

The watch name must not be `version` or `config` (reserved for the service's
version/config monitors). An entry that keeps its own watch runtime (a `then`
without `action`) appears in the web UI Watches panel and responds to
`sermoctl watch monitor|unmonitor <service>:<watch>`. Pausing the service also
suspends it, and resuming the service does not resume a watch paused on its own.
A check-only or `then.action` entry becomes a check
of the service and follows `sermoctl monitor|unmonitor <service>`.

#### Unified `then.action` (operation / guard / alert)

A service watch's `then` may declare an **`action`** instead of the fire-and-forget
`hook`/`expand`/`kill`, so one `watches:` entry expresses a check **and** its
remediation/guard/alert together:

- `action: restart | start | stop | reload | resume` — a **remediation** that runs
  through the operation engine (service lock, guards, cooldown/backoff/rate-limit,
  post-operation settling, panic mode) exactly like a `rules:` remediation.
- `action: block` with `blocks: [restart, start, …]` and `message` — a **guard**
  evaluated *during* an operation that refuses the listed actions while the check
  fails. Guards do not notify.
- `action: alert` with `message` and optional `notify` — an **alert**.

Such an entry is **desugared** to the equivalent `checks:` + `rules:` entry, so it
is exactly equivalent to writing that check + rule by hand and inherits every
safety gate (including the rule that a `scope: system` metric can never drive a
service action). Its `message` supports the rule runtime placeholders documented
in [rules](rules.md), including `${rule.duration}`, `${check.threshold}` and
`${check.value}` for single-check conditions and `${change.path}` /
`${change.old_version}` for `changed:` conditions. Because the result is a rule,
not a watch-runtime notifier, `then.notify_interval` is not supported with
`then.action`. The `check:` is always
**embedded** (`check: { type: http, … }`) and is generated as a check named after
the watch. Two watches embedding the same endpoint probe it twice. If a
remediation must reuse an existing shared health/`verify: true` check without a
second probe, write the classic `checks:` + `rules:` form explicitly.

The condition polarity follows the check: a **health** check (tcp/http/service/
command/cert/…) fires on **failure**; a **condition** check (metric/storage/load/…)
fires when its **threshold** is met (mark an embedded condition check
`optional: true` so it does not affect the service's availability/SLA). An
inventory (`stale_binary`, `stale_libraries`, `private_tmp`, `strays`) fires on
**failure** too, when it found something.

The generated rule takes the entry's `dry_run` and `emission`, so a watch can
rehearse its action on a service that otherwise acts for real. `dry_run` is
refused with `action: block`, because a guard refuses operations in dry-run mode
too. `monitor`, `policy`, `metrics`, `mount`, `raid_control`,
`replication_control` and `expand_control` belong to the watch runtime and are refused on an entry
that becomes a check or rule, because no watch is left to read them; use
`enabled: false` to turn such an entry off, and the service's `policy` to pace it.

A [`severity:`](rules.md#severity-severity) on the watch entry grades the
generated check, exactly as on a host watch; one on the `check:` block is
narrower and wins. The generated rule takes that grade — and any
[`levels:`](rules.md#graded-levels-levels) escalation of the check — for its
alert, its events and its notifications. Catalog resource alerts use this:
`alert-if-memory-high` warns at its threshold and escalates to error above a
higher one.

A service watch with no `then` is a check-only entry: on resolution it becomes
`checks.<watch>` and participates in service health/SLA/post-operation
verification exactly like a hand-written check. It is graded on every cycle,
so `for`, `within` and `clear` are refused on it: only the rule a `then.action`
generates reads a window. To wait before announcing a failure, add
`then: { action: alert, message: … }`. A watch with `then` is **either**
an operation/alert (`then.action`) **or** a fire-and-forget side effect
(`hook`/`expand`/`kill`) — not both. The classic `checks:` + `rules:` sections
remain fully valid for hand-written sharing, but catalog service profiles use
`watches:` with embedded checks for standalone checks and compact actions.

```yaml
watches:
  restart-if-tcp-failed:       # desugars to checks.restart-if-tcp-failed + a remediation rule
    check: { type: tcp, host: "${host}", port: "${port}" }
    for: { cycles: 3 }
    then: { action: restart }
  block-restart-during-backup: # a guard: refuse restart while the backup process runs
    check: { type: process_count, exe: "${backup_binary}", count: { op: ">", value: 0 } }
    then: { action: block, blocks: [restart], message: "backup running" }
```

```yaml
# services/mail-queue.yml — a watch scoped to this service
name: mail-queue
uses: postfix

watches:
  deferred-backlog:            # emitted as "mail-queue:deferred-backlog"
    interval: 1m
    check:
      type: count
      path: /var/spool/postfix/deferred
      of: file
      recursive: true
      count: { op: ">=", value: 5000 }
    for: { cycles: 3 }
    then:
      hook: { command: [/usr/local/bin/drain-queue.sh] }
      notify: [ops-email]
  worker-runaway:              # process_count over the service's PID tree
    check:
      type: process_count      # no user/exe needed — counts only this service's tree
      count: { op: ">", value: 40 }
    then:
      notify: [ops-email]
  thread-hot:                  # cpu_thread of the service tree, from a dedicated collector
    interval: 30s
    check: { type: metric, scope: service, name: cpu_thread, op: ">", value: "90%" }
    for: { duration: 6m }
    then:
      notify: [ops-email]
```

```yaml
# /etc/sermo/storages/storage-root.yml
name: storage-root
monitor: enabled       # optional, default enabled
interval: 1m           # optional, default engine.interval
check:
  type: storage
  path: /
  used_pct: { op: ">=", value: "90%" } # check fires when crossed
for: { cycles: 3 }     # optional window; reuses the rules engine
clear: { cycles: 3 }   # recovery hysteresis; default 5m via defaults.clear_window (Rules → Windows)
then:
  hook:
    command: [/usr/local/bin/alert-storage.sh, "/"]
    timeout: 10s       # optional, default engine.default_timeout
```

The generated `storage` check reads filesystem usage for `path` and is true when
every present predicate holds (`op ∈ >=,>,<=,<,==,!=`). Predicates cover **block space** —
`used_pct`, `free_pct`, `used_bytes`, `free_bytes` — and **inodes** —
`inodes_used_pct`, `inodes_free_pct`, `inodes_free` (absolute count).
Block percentages match `df`'s `Use%`: `used_pct` is used / (used + available)
and `free_pct` is available / (used + available), so they sum to 100. Blocks
reserved for root (5 % by default on ext4) are in neither, so `used_pct` reaches
100 % exactly when unprivileged writes start failing with `ENOSPC`; `free_bytes`
is the space available to unprivileged users and `total_bytes` the raw
filesystem size.
`*_pct.value` accepts a number or an explicit `%` suffix in 0–100, e.g. `90` or `90%`.
`*_bytes.value` must include a size suffix (`K`/`M`/`G`/`T`, with optional
`B`/`iB`), e.g. `10G`; unitless byte values such as `10` are rejected.
Inode predicates catch the "disk full" that `df` hides: a filesystem out of
inodes (millions of tiny files) rejects new files while bytes are still free.

```yaml
# /etc/sermo/storages/storage-root.yml
name: storage-root
check:
  type: storage
  path: /
  used_pct: { op: ">=", value: "90%" }       # block space
  free_bytes: { op: "<", value: 10G }        # absolute free space
  inodes_used_pct: { op: ">=", value: "90%" } # inode table
then:
  hook: { command: [/usr/local/bin/alert-storage.sh, "/"] }
```

A filesystem that does not report inodes (`inodes_total == 0`, e.g. btrfs) never
fires an inode predicate, so it cannot misread `0/0`.

#### Mount conditions

The `storage` check also verifies the **mount** of its `path`, so a filesystem's
mount and its space are configured in one entry (no duplicated `path`). This also
makes a space check trustworthy: a path that should be a mount but isn't would
otherwise make `statfs` silently report the *parent* filesystem. Add `mounted`
when you want to assert the path's mount state:

```yaml
# /etc/sermo/storages/data.yml
name: data
check:
  type: storage
  path: /data
  mounted: true            # require it to be a mount point (set false to require NOT mounted)
  read_only: false         # optional, require the mounted filesystem to be writable
  used_pct: { op: ">=", value: "90%" } # space predicate(s), optional alongside mount
then:
  hook: { command: [/usr/local/bin/alert-storage.sh, "/data"] }
```

A storage check needs **at least one** of a space/inode predicate or a mount
condition (mount-only is fine). With `mounted: true` the path must also answer:
a `statfs` that does not return within the check's `timeout` (a hard NFS mount
whose server is gone) fails the mount condition as `hung`, exactly like a
missing mount, so the watch's `for` window grades it and
[`then.remount`](#thenremount--repair-a-hung-stale-or-missing-mount-storage-watch)
can repair it. The failure is reported as `mount_failure` (`missing` or `hung`).
With or without `mounted`, a filesystem still mounted from a block device the
kernel no longer has (a disk unplugged while mounted) fails the check as
`mount_failure: stale` before `statfs` is consulted, since the numbers it would
return describe a filesystem that can no longer be read; see
[Stale mounts](rules.md#stale-mounts-stale_mounts).
Concurrent probes of the same path share the pending `statfs` result. Once a
probe times out, later probes fail immediately until that call returns; they
never stack additional blocked calls on the path.
With `mounted: true`, add `read_only: false` to alert if a writable filesystem
loses its `rw` flag. Use `read_only: true` to require `ro` on a protected mount.
Omit `read_only` to accept either mode. Sermo checks the mount flags without
writing a test file. A mismatch skips capacity evaluation and never requests
`then.remount` or `then.expand`. The kernel may have protected a damaged filesystem.
When several filesystems are mounted on the same path, the check judges and
reports the last one mounted, which is the one the path reaches.

Without `mounted: true` a hung mount makes the check unavailable instead. The mount is checked first from `/proc/mounts`: if
it is missing when `mounted: true` (or present when `mounted: false`), the check
alerts on that and the space predicates are skipped (their numbers would be
meaningless). `fstype`, `device` and `options` are not configurable predicates;
they are reported as result data and, while fresh, shown in the Web UI from the
daemon-cycle snapshot. This is the safe filesystem check for ext2/3/4, XFS, btrfs, vfat
and other mounted filesystems: it checks the mounted path, capacity and inode
data where the filesystem exposes it, and never runs a repair/`fsck` command on
a live filesystem.

When the condition holds for the `for`/`within` window, the hook runs (argv only,
never a shell) and/or the notifiers fire, with these environment variables:
`SERMO_WATCH`, `SERMO_CHECK_TYPE`, `SERMO_PATH`, `SERMO_VALUE` (the first
predicate's reading), `SERMO_MESSAGE`, plus the rest of the check's data
(`SERMO_USED_PCT`, `SERMO_INODES_USED_PCT`, `SERMO_MOUNTED`, `SERMO_FSTYPE`, …).

### `net` — network interface

A `net` watch monitors one interface, grouped under a single entry that names the
interface once and lists the metrics it cares about. Each metric is independent:
it has its own condition **and its own hook**. Internally the entry expands into
one watch per metric, so the metrics never share state and fire (and remediate)
separately.

```yaml
watches:
  net-eth0:
    monitor: disabled
    interval: 30s
    check: { type: net, interface: eth0 }
    metrics:
      state:                       # interface up/down
        on: change                 # fire on any state change; or `expect: up|down`
        then:
          hook:
            command: [/usr/local/bin/sermo-net-state.sh, eth0]
      speed:                       # link speed (Mbps)
        on: change                 # speed only supports change detection
        then:
          hook:
            command: [/usr/local/bin/sermo-net-speed.sh, eth0]
      errors:                      # rx/tx error counters
        counters: [rx_errors, tx_errors]   # optional, this is the default
        delta: { op: ">", value: 100 }     # fire when the per-cycle delta crosses
        then:
          hook:
            command: [/usr/local/bin/sermo-net-errors.sh, eth0]
      address:                     # assigned IP addresses (non-link-local)
        on: change                 # fire on renumbering; or `expect: present|absent`
        then:
          hook:
            command: [/usr/local/bin/sermo-ddns-update.sh, eth0]
```

Each metric's block takes its condition, `then`, `for`/`within`, `clear`,
`emission` and the check fields that may differ per metric, such as `severity`,
`levels` or `timeout`, which override the ones in `check:` for that metric;
`icmp` and `swap` work the same way. What applies to the
whole watch (`enabled`, `monitor`, `interval`, `dry_run`, `policy`) goes at the
top of the watch and is an error inside a metric.

The four metrics and their conditions:

- **`state`** — interface up/down. Use `on: change` to fire on any transition, or
  `expect: up` / `expect: down` to fire whenever the state **is** the expected
  value.
- **`speed`** — link speed in Mbps. Supports `on: change` only (fires when the
  speed differs from the baseline).
- **`errors`** — sums the named `counters` (default `rx_errors`, `tx_errors`) and
  fires when the per-cycle **delta** satisfies `delta: {op, value}`. A named
  counter that is missing or unreadable makes the result unavailable and keeps
  the previous total as the baseline, so the next complete sample's delta
  covers only what changed since that total. After startup or a configuration
  reload, the first sample sets the baseline; an open alarm stays open until a
  measured delta clears it.
- **`address`** — the interface's assigned addresses (IPv4 + global IPv6;
  link-local is excluded). Use `on: change` to fire when the set changes — a
  provider-forced renumbering or reconnect, the natural trigger for a dynamic-DNS
  hook — or `expect: present` / `expect: absent` to fire whenever addresses
  **are** in the expected state (a PPP session can be up with IPCP failed and no
  address assigned; the `pppd` catalog service uses `expect: present`). When
  the addresses cannot be listed (netlink unavailable, e.g. in a restricted
  container, while sysfs still shows the interface) the result is unavailable:
  it neither satisfies `expect: absent` nor moves the `on: change` baseline.

Hook extras: `SERMO_INTERFACE`, `SERMO_METRIC`, and — for the change metrics
(`state`/`speed`/`address`) — `SERMO_OLD`/`SERMO_NEW`.

`errors` is the metric worth grading `severity: warning` (see
[Severity](rules.md#severity-severity)): a climbing error counter is degradation
to look at, while the link going down is the outage. Declared per metric, the
link keeps its red and the counter reads amber:

```yaml
metrics:
  state:
    expect: down
  errors:
    severity: warning
    delta: { op: ">", value: 100 }
```

### `icmp` — external host (ping)

An `icmp` watch monitors an **external host** by ICMP echo (ping): reachability
and round-trip latency. The host is named once and each metric is independent,
with its own condition **and its own hook**. The entry expands into one watch
per metric, so metrics do not share state.

```yaml
watches:
  ping-gw:
    monitor: disabled
    interval: 30s
    check: { type: icmp, host: 8.8.8.8, count: 3 }   # count optional, default 3
    metrics:
      state:                       # reachable / unreachable
        on: change                 # fire on any transition; or `expect: up|down`
        then:
          hook:
            command: [/usr/local/bin/sermo-host-state.sh, "8.8.8.8"]
      latency:                     # round-trip time (ms)
        threshold: { op: ">", value: 100 }   # fire when rtt crosses the threshold
        then:
          hook:
            command: [/usr/local/bin/sermo-host-latency.sh, "8.8.8.8"]
```

On a link where DHCP can change the router, use
`check: { type: icmp, host: "@gateway", interface: wlan0 }`. Each sample looks
up the current IPv4 default gateway for each selected interface. Without
`interface`, the lookup covers all interfaces. Each lookup needs exactly one
up default route with a gateway. A missing, ambiguous or gateway-less route
makes that attempt unavailable and sends no ping. Use a
[`route` check](rules.md#default-route-route) to alert on a missing route.
The same target works in a single-metric service check.

The two metrics and their conditions:

- **`state`** — host reachable (`up`) or unreachable (`down`). Use `on: change`
  to fire on any transition, or `expect: up` / `expect: down` to fire whenever the
  state **is** the expected value.
- **`latency`** — round-trip time in milliseconds. Use either
  `threshold: {op, value}` (same operator set as storage) to fire when the RTT
  crosses a fixed bound, **or** `change: {delta}` to fire on an abrupt jump
  (`|rtt − rtt_prev| > delta`); set exactly one. Latency conditions only apply
  while the host is reachable; an unreachable cycle never fires latency and never
  updates the change baseline (so the baseline is the last *reachable* RTT).

Hook extras: `SERMO_HOST`, `SERMO_METRIC`, and — for the change metrics —
`SERMO_OLD`/`SERMO_NEW`.

`latency` is the metric worth grading `severity: warning` (see
[Severity](rules.md#severity-severity)): a slow gateway is degradation, while an
unreachable one is the outage its `state` metric already reports.

ICMP requires elevated privileges: the daemon needs the `CAP_NET_RAW` capability
to open a raw ICMP socket. This iteration is **IPv4-only**.

### `clock` — wall-clock drift

A `clock` watch checks this host's wall-clock offset against NTP servers (or a
local chronyd via `source: chrony`) and leaves correction to a watch action —
[`then.makestep`](#thenmakestep--forced-clock-correction-clock-watch) on a
chrony host, or your hook script. The check's full reference — fields,
thresholds, the chrony source, result data and hook extras — lives in
[Clock drift](rules.md#clock-drift-clock); everything there applies unchanged
when the check backs a watch like this:

```yaml
watches:
  clock-drift:
    interval: 5m
    check:
      type: clock
      servers: [time.cloudflare.com, pool.ntp.org]
      max_offset: 2s
    for: { cycles: 2 }
    then: { notify: [ops-email] }
```

### `swap` — system swap

A `swap` watch monitors system swap as two independent metrics, grouped like
`net`/`icmp` (each with its own condition **and its own hook**). `usage` catches
swap filling up (a level check); `io` catches swap thrashing (a counter delta —
heavy paging in/out, a classic sign of memory pressure).

```yaml
watches:
  swap:
    monitor: disabled
    interval: 30s
    check: { type: swap }
    metrics:
      usage:                                 # how full swap is (level check)
        used_pct: { op: ">=", value: 80 }    # any of used_pct / free_pct / free_bytes
        then: { hook: { command: [/usr/local/bin/sermo-swap-usage.sh] } }
      io:                                    # paging activity (counter delta)
        delta: { op: ">", value: 1000 }      # pages swapped in+out per cycle
        then: { hook: { command: [/usr/local/bin/sermo-swap-io.sh] } }
```

- **`usage`** predicates: `used_pct`, `free_pct` (of total swap) and `free_bytes`
  (a size with a `K`/`M`/`G`/`T` suffix, e.g. `1G` — same grammar as the storage
  check). A host with **no swap configured** never fires (so a `free_bytes`
  predicate does not misfire on a swapless box). Missing or invalid swap
  counters make the sample unavailable; they do not mean no swap is configured.
- **`io`** sums the pages swapped **in and out** (`pswpin`+`pswpout` from
  `/proc/vmstat`); the `delta` threshold is pages per interval, so it scales with
  `interval`. After startup or a configuration reload, the first sample sets
  the baseline. An open paging alarm stays open until a measured delta clears
  it. An unreadable file or missing counter makes the sample unavailable and
  does not advance its baseline. The `usage` metric does not
  require `/proc/vmstat`.
- Hook extras: `SERMO_METRIC` (`usage`|`io`), `SERMO_TOTAL_BYTES`,
  `SERMO_FREE_BYTES`.

### `load` — system load average

A `load` watch checks the 1/5/15-minute load averages against thresholds. With
`per_cpu: true` the loads are divided by the CPU count first, so a threshold means
**load per core** (≈1.0 is fully utilized) and the same config works on any
machine size.

```yaml
watches:
  load:
    monitor: disabled
    interval: 30s
    check:
      type: load
      per_cpu: true                  # optional, default false: divide by NumCPU
      load5: { op: ">", value: 1.5 }    # any of load1 / load5 / load15
      load15: { op: ">", value: 1.0 }
    for: { cycles: 3 }
    then: { hook: { command: [/usr/local/bin/sermo-load-alert.sh] } }
```

Predicates: `load1`, `load5`, `load15`. Prefer `load5`/`load15` for sustained
saturation (`load1` is spiky). Hook extras: `SERMO_LOAD1`/`SERMO_LOAD5`/
`SERMO_LOAD15` (raw) and `SERMO_NUM_CPU`.

### `memory` — system RAM

A `memory` watch checks system RAM against thresholds. It is built on the
kernel's **MemAvailable** estimate (from `/proc/meminfo`) — the memory new
allocations can claim without swapping — so page cache and reclaimable buffers
never read as "used". Catches the slow leak or over-packed host before the OOM
killer does. Memory and swap checks share a `/proc/meminfo` observation for at
most two seconds. Failed or incomplete reads are retried; they do not reuse a
previous successful observation.

```yaml
check:                                   # in a watch body like `load` above
  type: memory
  used_pct: { op: ">=", value: "90%" }   # (total - available) / total
  # available_bytes: { op: "<", value: 1G }   # absolute headroom, alternatively
```

Predicates: `used_pct`, `available_pct` (of total RAM) and `available_bytes`
(size suffix required, e.g. `1G` — the shared size grammar). A host whose
`/proc/meminfo` reports no valid total or available count has an unavailable
sample, which cannot trigger the condition. Available memory greater than the
total is also rejected. Pair with `for: { cycles: 3 }` so
a momentary spike does not alert. Hook extras: `SERMO_TOTAL_BYTES`,
`SERMO_AVAILABLE_BYTES`, `SERMO_USED_PCT`, `SERMO_AVAILABLE_PCT`.

### `pressure` — kernel PSI stall time

A `pressure` watch checks a kernel **PSI** resource (`/proc/pressure/cpu`,
`memory` or `io`) against stall-percentage thresholds. PSI reports the share of
wall time tasks spent **stalled** waiting on the resource — the kernel's own
"this host is struggling" signal. It complements `load` (queue depth) and
`memory` (headroom) with actual experienced stall: a host can look fine on both
and still be thrashing.

```yaml
check:                                   # in a watch body like `load` above
  type: pressure
  resource: memory                       # required: cpu | memory | io
  some_avg10: { op: ">", value: 10 }     # % of time SOME tasks stalled (10s avg)
  # full_avg60: { op: ">", value: 5 }    # % of time ALL tasks stalled (60s avg)
```

Predicates (each a stall percentage, 10s/60s/300s rolling windows):
`some_avg10`/`some_avg60`/`some_avg300` and `full_avg10`/`full_avg60`/
`full_avg300`. `some` means at least one task stalled; `full` means every
non-idle task stalled (the severe form; for `cpu` it is 0 or absent on older
kernels). Prefer `some_avg60`/`full_avg60` with a `for` window for sustained
pressure. A kernel built without PSI (`CONFIG_PSI=n`) makes the check
unavailable: no condition fires, but after two cycles (or the `for:` window, if
longer) the watch emits one `error` event, which `event_notify` delivers. Hook
extras: `SERMO_RESOURCE` and all six `SERMO_SOME_*`/`SERMO_FULL_*` averages.

### `oom` — kernel OOM kills

An `oom` watch fires when the kernel out-of-memory killer has reaped processes
since the last cycle — a counter delta on the cumulative `oom_kill` counter from
`/proc/vmstat`.

```yaml
watches:
  oom:
    check: { type: oom }            # delta optional; default fires on any kill (> 0)
    then: { hook: { command: [/usr/local/bin/sermo-oom-alert.sh] } }
```

The common case is "alert on any OOM kill", so `delta` may be omitted (defaults to
`> 0`); set a higher threshold to alert only on a burst. A kernel that does not
expose `oom_kill` makes the check unavailable, which the watch reports as one
`error` event, as for [`pressure`](#pressure--kernel-psi-stall-time).
Hook extras: `SERMO_TOTAL` (cumulative kills).

### `coredump` — process core dumps

A `coredump` watch fires when processes have dumped core since the last cycle.
A crashed daemon is often restarted by its unit, or a dead worker silently
replaced, so the dump is the only trace of the crash. The check reads how many
dumps `systemd-coredump.socket` has accepted (its `NAccepted` count, over the
system D-Bus), which includes a dump whose handler then timed out or was killed
and left neither a journal entry nor a core file.

```yaml
watches:
  watch-coredump:
    interval: 30s
    check: { type: coredump }       # delta optional; default fires on any dump (> 0)
    clear: { duration: 1h }         # how long the alert stays up after the last dump
```

Like `oom` it is an edge sensor: a crash is true for one cycle, so give it no
`for:` window and keep it visible with `clear:` (see
[edge sensors](rules.md#edge-sensors-a-for-window-suppresses-them)). The first
cycle after a start or reload only records the total. The result says how many
dumps arrived and the total since the socket started, and names the crashed
processes from the files systemd-coredump stored in `/var/lib/systemd/coredump`
(`core dumps +2 (total 11): pmdalinux (pid 232600), pmdalinux (pid 239961)`, at
most five, then how many more); the dashboard graphs the per-cycle count. A dump
still being written, or one systemd-coredump did not store (`Storage=none`, over
its size limit), stays unnamed: `coredumpctl list` shows it. During a crash
storm past the socket's `MaxConnections`, refused dumps are not counted, so the
count is a lower bound.

The check is unavailable, rather than silently green, when
`kernel.core_pattern` does not pipe dumps to `systemd-coredump`, when the socket
unit is not loaded, or when the system bus does not answer — an OpenRC host has
no such socket even when `core_pattern` names the binary. Hook extras:
`SERMO_TOTAL` (dumps since the socket started).

### `fds` — system file descriptors

An `fds` watch checks the system-wide open file descriptors against the kernel
maximum (`fs.file-max`, from `/proc/sys/fs/file-nr`). Fd exhaustion makes every
`open()`/`socket()`/`accept()` fail with `EMFILE`/`ENFILE`, so it is worth
catching early.

```yaml
check:                                   # in a watch body like `load` above
  type: fds
  used_pct: { op: ">=", value: 85 }      # allocated / file-max
  # free: { op: "<", value: 10000 }      # absolute headroom, alternatively
```

Predicates: `used_pct` (percent of the limit), `free` (`file-max − allocated`) and
`allocated` (absolute). Hook extras: `SERMO_ALLOCATED`, `SERMO_MAX`,
`SERMO_USED_PCT`, `SERMO_FREE`.

### `diskio` — block-device I/O rates

A `diskio` watch monitors one block device's I/O, computed from per-cycle
`/proc/diskstats` deltas: **utilization** (share of wall time the device was
busy), **throughput** and **average request latency**. Use it for saturated or
degraded disks that storage-space checks cannot see. It is **stateful**: the
first cycle after startup or a configuration reload only baselines (it never
fires, and an open alarm stays open until a measured window clears it), and a
counter reset clamps the delta to zero.

```yaml
watches:
  sda-busy:
    interval: 30s
    check:
      type: diskio
      device: sda                          # required: a /proc/diskstats name
      util_pct: { op: ">=", value: 90 }    # % of the cycle the device was busy
      await_ms: { op: ">", value: 50 }     # avg ms per completed request
      # read_bytes:  { op: ">", value: 100M }  # bytes/second, size suffix
      # write_bytes: { op: ">", value: 50M }
    for: { cycles: 3 }
    then: { hook: { command: [/usr/local/bin/sermo-diskio-alert.sh, sda] } }
```

Predicates: `util_pct` (0–100), `await_ms` (plain ms), and `read_bytes`/
`write_bytes` — **bytes per second**, written with the shared size grammar
(`50M` = 50 MiB/s = 52,428,800 B/s; note rates are *displayed* in SI decimal
units, so that threshold reads back as `52.43 MB/s` in events and the web UI).
All present predicates must hold (AND), so `util_pct` +
`await_ms` together distinguish "busy and slow" from merely busy. A device
missing from `/proc/diskstats` makes the check unavailable, which the watch
reports as one `error` event, as for
[`pressure`](#pressure--kernel-psi-stall-time). Hook extras:
`SERMO_DEVICE`, `SERMO_UTIL_PCT`, `SERMO_READ_BYTES`, `SERMO_WRITE_BYTES`,
`SERMO_AWAIT_MS`.

### `pids` — kernel PID table

A `pids` watch checks the kernel PID table — the total scheduling entities
alive (threads; each consumes a PID, from the fourth `/proc/loadavg` field)
against the smaller of `kernel.pid_max` and `kernel.threads-max`. A full table
makes every `fork()`/`clone()` fail with `EAGAIN` host-wide: the end state a
runaway fork loop or a leaking thread pool reaches, and where the
[`zombies`](#zombies--defunct-processes) growth warning ultimately lands.

```yaml
check:                                   # in a watch body like `load` above
  type: pids
  used_pct: { op: ">=", value: 90 }      # threads / the smaller limit
  # free: { op: "<", value: 5000 }       # absolute headroom, alternatively
```

Predicates: `used_pct` (percent of the limit), `free` (`limit − threads`) and
`count` (absolute threads). When neither limit can be read, `used_pct`/`free` are
unknown (they never fire); `count` still works. Hook extras: `SERMO_COUNT`,
`SERMO_MAX`, `SERMO_USED_PCT`, `SERMO_FREE`.

### `conntrack` — netfilter connection table

A `conntrack` watch checks the netfilter connection-tracking table against its
maximum (`nf_conntrack_max`, from `/proc/sys/net/netfilter`). A full table
silently **drops new connections** (and logs `nf_conntrack: table full`), so it is
worth catching on busy gateways, proxies and NAT boxes before it saturates.

```yaml
check:                                   # in a watch body like `load` above
  type: conntrack
  used_pct: { op: ">=", value: 90 }      # count / nf_conntrack_max
  # free: { op: "<", value: 20000 }      # absolute headroom, alternatively
```

Predicates: `used_pct` (percent of the max), `free` (`nf_conntrack_max − count`)
and `count` (absolute). Needs the `nf_conntrack` module loaded; without it the
check is unavailable, which the watch reports as one `error` event, as for
[`pressure`](#pressure--kernel-psi-stall-time). Hook extras:
`SERMO_COUNT`, `SERMO_MAX`, `SERMO_USED_PCT`, `SERMO_FREE`.

### `firewall_rules` — loaded firewall rules

Use `firewall_rules` for firewall loaders such as FireHOL that exit after
installing rules: as a watch it fires when the loaded nftables/iptables rule
count drops below `min_rules` (default `1`). Fields, backends and hook extras
are documented once in [Firewall rules](rules.md#firewall-rules-firewall_rules).

### `zombies` — defunct processes

A `zombies` watch counts processes in the zombie (defunct) run state — those that
have exited but whose parent has not reaped them — against a threshold. A few are
transient and normal; a growing count means a parent is leaking child slots and
will eventually exhaust the PID table.

```yaml
check:                                   # in a watch body like `load` above
  type: zombies
  count: { op: ">", value: 20 }          # fire when more than 20 zombies persist
```

The single `count: {op, value}` predicate is required; pair it with a `for` window
so a momentary burst of exiting children does not fire. Hook extras:
`SERMO_ZOMBIES` (the same value as `SERMO_VALUE`, the count).

### Check summaries

Every check accepts an optional `summary` string. When present, it replaces the
check's normal message in the dashboard, emitted events, notifications and
`SERMO_MESSAGE` for hooks. Without it, Sermo keeps the existing checker-specific
message and display.

`summary` is rendered after the check runs. `${value}` is the observed value used
by the comparison, `${trigger}` is the active trigger when the checker exposes
one, and every resolved check field can be referenced directly or through
`${check.<field>}`. Result data is also available as `${result.<field>}`. Numbers
follow the canonical convention described in [rules.md](rules.md) — comma as the
thousands separator and dot as the decimal mark (`12,345.68`); durations and
timestamps use the normal readable format. Unknown references remain visible,
which makes a mistaken field name easy to identify.

A check that could not observe at all keeps its own message: an unavailable
result — an unreadable source, a timeout, a database that will not open — has no
reading to summarise, so the probe's diagnostic is what reaches the dashboard
instead of the template. Rendering the summary over it would both hide the cause
and, since the observation produced no data, leave `${value}` on screen. The same
goes for a [busy](rules.md#busy-servers) server and for a `skipped` cycle, such
as the first sample of a check that compares two.

```yaml
check:
  type: file
  paths: [/usr/share/GeoIP]
  recursive: true
  older_than: 480h
  summary: "GeoIP ${value} is older than ${older_than} in ${number_files} files"
```

For a non-recursive regular file, `${number_files}` is `1`; with a recursive
directory it is the number of regular files scanned. Normal configuration
variables are resolved before the summary runs, so service checks can combine
runtime values with service variables:

Metric summaries preserve the metric unit: byte values render in IEC binary
units (`B`, `KiB`, `MiB`, `GiB` or `TiB`, matching how size suffixes are parsed
in configuration), and byte rates in SI decimal units (`B/s`, `KB/s`, `MB/s`,
`GB/s` or `TB/s`).

```yaml
check:
  type: sql
  engine: sqlite
  path: ${db_dir}/retry
  query: "SELECT count(*) FROM tblblob"
  op: ">"
  value: ${db_cleanup_record_limit}
  summary: "Retry DB has ${value} records (limit ${check.value}); cleanup age ${db_cleanup_age}"
```

### Checks that cannot observe

A health `command` killed by a signal is not unavailable: it ran and did not
exit with `expect_exit`, so the watch fails and runs its actions.

#### An endpoint that fails

A `tcp`, `http`, `websocket` or connection-protocol (`mysql`, `redis`, `smtp`,
`dns`, …) watch is there to say that its endpoint is down, so it fires, runs its
hook and sends its `then.notify` when the endpoint:

- refuses the connection, is unreachable, or does not answer before the timeout;
- closes the connection halfway, or its Unix socket does not exist;
- answers something the probe cannot accept: a rejected certificate, a foreign
  protocol, a refused login.

One lost probe is not an outage. Without a window of its own, the watch fires on
the second consecutive cycle that fails this way; with `for:` or `within:`, each
such cycle counts in the window. The second probe two seconds later, described
below, applies here too. A watch that keeps an
[availability series](cli.md#availability) records these cycles as downtime.

```yaml
name: api-port
check: { type: tcp, host: 192.0.2.10, port: 443 }
for: { cycles: 3 }          # default: two consecutive cycles
then:
  notify: [ops]
  hook: { command: [/usr/local/bin/failover] }
```

The notification goes out once per outage, but the hook runs on every firing
cycle until the endpoint answers: write it so that running it again is harmless.

A server too busy to answer in time looks like a dead one, so a hook that
restarts it needs a `for:` longer than its load peaks. One that says it is
[busy](rules.md#busy-servers) never runs the hook.

What this host could not even try stays an unavailable observation, without
actions, because it proves nothing about the endpoint: a name that does not
resolve, no route, an `interface` that cannot be bound, a file it cannot read. So
does a check with nothing to judge (`reports: state`, or a condition such as a
`sql` threshold) and `cert`, which grades the certificate and not the server.

#### Unavailable observations

Unavailable observations are unhealthy, but they never satisfy a watch
condition and never run watch actions. One cycle without a reading is a
measurement that failed (a probe timing out on a loaded host, a dropped packet),
not news: the watch announces the loss only once observation has stayed
unavailable for two consecutive cycles, and for its whole `for:` window when
that is longer (`for: { cycles: 3 }` waits three cycles, `for: { duration: 5m }`
five minutes). A pause starts that count again; a configuration reload does not.
It then emits one `error` event, and one `recovered` event when a
valid sample returns; a cycle that answers before that leaves no event at all.
This edge state survives daemon restarts and configuration reloads. Within a
cycle, a watch that had observed before probes once more, two seconds later,
before counting it as unavailable, so a single lookup timeout does not even
start the count. A `process` watch that scans for PIDs, a `process_policy` and an
`unowned_processes` watch show the same unavailable state when the process list
cannot be read, but record no `error` event.

### `file` — file/directory attributes and freshness

A `file` watch monitors one or more files/directories for attribute changes —
size, checksum, permissions, owner, deletion and modification age — and runs the entry's
hook **once per path change or freshness breach**. `paths:` is a required non-empty
list. With `recursive: true` it watches every subtree, so a hook fires per changed
or stale entry.

```yaml
watches:
  app-data:
    monitor: disabled
    interval: 30s
    check:
      type: file
      paths:                          # one or more files/directories
        - /var/lib/myapp
        - /srv/myapp/incoming
      recursive: true                 # optional, default false (whole subtree)
      include_hidden: true            # optional, default false (include .files/.dirs)
      absent_ok: true                 # optional, default false (a missing path is healthy)
      older_than: 24h                 # optional: mtime age; any stale path fires
      summary: "${path} age ${value}, limit ${older_than}, files ${number_files}"
      size: { op: ">", value: 1048576 }   # edge threshold; or `size: { on: change }`
      permissions: { on: change }     # mode bits (perm + setuid/setgid/sticky)
      owner: { on: change }           # owning uid/gid
      existence: { on: delete }       # a previously-seen path is gone
    then:
      hook:
        command: [/usr/local/bin/sermo-file-change.sh]
        timeout: 10s
```

The conditions (declare at least one):

- **`size`** — either `{ on: change }` (fire whenever the byte size differs from
  the last cycle) or a threshold `{op, value}` (same operator set as storage). The
  threshold is **edge-triggered**: it fires once when the size crosses into the
  condition and re-arms only after it drops back out — not every cycle while
  breached. A path first seen *already* satisfying the threshold counts as a
  crossing and fires, the same way `older_than` reports a path that is already
  stale, so a file whose very appearance is the event (a `dead.letter`, a crash
  dump) is caught — on the first real cycle, since the startup observation cycle
  reports nothing. The baseline survives a reload unless the watch's `check`
  changed. A `sermod` restart re-arms it and reports a still-breaching path once
  more, exactly as `older_than` behaves.
- **`checksum`** — `{ on: change }` reports one transition per changed file,
  including rewrites of the same size. List regular files explicitly in `paths`
  and leave `recursive` off. Each cycle streams up to 256 MiB per file through
  SHA-256. Choose an interval appropriate for the total size. The first sample
  establishes an in-memory baseline. Symlinks, larger files and unreadable
  samples make the check unavailable and preserve the last good digest.
  The watch alarm reports the first changed path and clears on a stable
  sample when all other conditions are healthy. Direct actions receive each
  changed path without the digest. Choose one delivery route per channel.
- **`permissions`** — `on: change`; fires when the permission bits change.
- **`owner`** — `on: change`; fires when the owning uid or gid changes.
- **`existence`** — `on: delete`; fires when a path that existed stops existing
  (re-creation is then adopted silently). Deletion is the only transition reported.
  Only a path the kernel reports as absent counts, a parent that became a file
  included. Any other read failure (a stale NFS handle, an I/O error, a denied
  permission) keeps the path's baseline and reports the check unavailable, as does
  an unreadable directory that hides entries a recursive watch tracks.
- **`older_than`** — a positive duration such as `24h`; fires when the elapsed
  time since a path's modification time (`mtime`) becomes greater than that
  duration. A path already stale on the first cycle fires immediately; it re-arms
  once the path is modified or removed. With `recursive: true` only regular
  files are judged: a symlink's own `mtime` does not move when its target is
  refreshed, and a directory's moves only when entries are added or removed, so
  a compatibility link or a subdirectory never makes a data directory stale. The
  age reading of a recursive directory is its oldest regular file. A path named
  without `recursive` is judged as written, directory or link included.

A scan must keep answering: `check.timeout` (`engine.default_timeout` when unset)
bounds the silence between one entry and the next, not the whole walk, so a large
tree only delays its own watch. A scan that goes silent, because a dead network
mount blocks the read, reports the check unavailable and keeps every baseline, and
later cycles do not start another until it returns, so a hung mount costs one
blocked read instead of stopping a reload. A reload or shutdown does not wait for a
scan either; a slow one runs on for the next cycle of the same configuration to
share. Raise the timeout only for a single directory so large that listing it takes
longer than that.

The watch's state remains failed while any path breaches a `size` threshold or
`older_than`, or while a configured root is missing. These conditions open one
global `event_notify` incident per watch, including in `dry_run`, and recover
when every path is healthy. Attribute changes keep their edge-triggered actions;
they do not by themselves make the watch permanently unhealthy.
Set **`absent_ok: true`** for a watch whose job is to report a file *appearing* —
`/root/dead.letter`, a crash dump, `/forcefsck`. Absence is then healthy, but a
present file over its size or age threshold still reports a failure. The size
history records a down sample whenever any required root is missing, even if
the remaining files are within the threshold.

The failed watch's message, measured values and `summary` describe the path
causing the failure, including a descendant of a recursive watch. A size breach
uses the measured size for `${value}`; an age breach uses its age. Missing paths
keep the explicit absence message because there is no sample for the template.

When `recursive: true` and a selected path is a directory, every entry in that
subtree is tracked independently (symlinks are watched as links, never followed).
By default, descendants whose name starts with `.` are skipped, including their
subtrees. Set `include_hidden: true` to track them. A hidden path named directly
in `path` or `paths` is always tracked.
New entries are adopted silently unless already stale or already over a `size`
threshold — the two conditions judgeable from a single observation. The others
(`size: {on: change}`, `checksum`, `permissions`, `owner`, `existence`) name a transition, so
they have no prior to compare against and stay silent on adoption. Deleted entries
fire `existence` if configured. Each detected change is **one event and one hook
run**, so a cycle that finds several changed paths fires several times — except
`older_than`: when several paths cross the age threshold in the same cycle, the
hook still runs once per path (with its own `SERMO_PATH`), but they produce
**one aggregated event and notification** naming the count and up to 5 paths
(`12 files older than 2w6d: a, b, … (+7 more)`), so a directory of stale files
cannot burst identical events with the same timestamp. A condition that lasts (a
`size` threshold, `older_than`, a missing required path) and a `checksum` change
share one episode per watch: one `firing` event and one `recovered`, while the
hook still runs for each path.

Hook extras: `SERMO_PATH` (the changed path), `SERMO_CHANGE`
(`size`|`size_threshold`|`checksum`|`permissions`|`owner`|`deleted`|`older_than`),
`SERMO_OLD`/`SERMO_NEW` (old/new value), and `SERMO_SIZE`/`SERMO_OP` for size
conditions. An `older_than` event also sets `SERMO_MODIFIED_AT`,
`SERMO_AGE_SECONDS` and `SERMO_VALUE` (the configured duration).

### `stale_binary` — service running a replaced binary

Service-scoped. Reports the service's processes whose executable was replaced or
removed on disk — the normal result of upgrading a package without restarting
the service, which keeps serving the previous version indefinitely.

You do not write this check: Sermo injects it, named `stale-binary`, into every
service whose processes discovery can attribute — the ones it declares with
`processes:`, `pidfile:` or `pidfiles:`, and, for a service that declares none,
the ones the init backend names for its unit — together with a rule
(`restart-on-stale-binary`) that alerts and then restarts. Only a service with
an explicitly empty `processes: {}`, and a service driven by an external
`control:` backend (a container or a virtual machine) that declares no
processes of its own, get neither. It takes no fields; the selectors it
inspects are the service's own.

When the init backend supplies a live process set (for example, a systemd
cgroup), that attribution is authoritative: deleted processes elsewhere on the
host are not assigned to the service merely because their former path and user
match a selector. The selector fallback remains available when the backend
cannot name the service's processes, as on many OpenRC services.

It exists because the condition is otherwise invisible or misleading. A process
identified through the init backend keeps running with an unusable executable
and nothing is reported at all; a process matched only by an `exe:` selector
stops matching entirely, so the service merely looks like it has no processes
and reads as `warning` with no stated cause.

`stale_binary` is diagnostic rather than an availability failure: it does not
reduce service health or SLA. When it finds a replaced executable, the service
shows that it [waits for a restart](#services-waiting-for-a-restart) with
`state_reason: stale_binary`, while
its generated rule continues to alert and, where allowed, restart safely. That
rule is graded **`warning`**, not `error`: the service still serves (the old
version), so a notifier with `min_severity: error` does not page for it.

A path that holds no file any more means the package was **uninstalled**, not
upgraded: a restart would stop the daemon and find nothing to start. The check
then says `N process(es) run a binary no longer installed (PATH); reinstall the
package or stop the service`, and its reading blocks every operation, so
`restart-on-stale-binary` only alerts. The `process` check of such a service
names the removal the same way and blocks restart rules keyed on it. A path
counts as uninstalled only when the service's own program is gone too, the
binary its preflight or linked app names, or the interpreter that binary's
first line names when it is a script. An interpreter upgrade removes
`/usr/bin/python3.13` while the daemon's script, which now starts with
`#!/usr/bin/python3.14`, stays installed: the reading is a replacement, so the
rule may restart the service, which still has to pass its required preflight
first. A service that names no binary cannot tell the two apart, and its gone
path stays uninstalled.

When a live main `pidfile:` names the daemon, a replaced binary drives the
restart only if it is the daemon's own executable: the daemon itself, or a
worker that runs the same executable. A launcher that an init script leaves
above the daemon (`sh`, `su`), or a helper the daemon spawned, may run another
binary that an upgrade replaced. The check then says `N process(es) beside the
daemon run a replaced binary (PATH); the daemon runs the installed version, so
this alone does not restart the service`. The service keeps its healthy state
and the rule still alerts, with that reading as its output,
but no restart runs: renewing a shell would cut every client of the daemon off
(see [advisory evidence](rules.md#advisory-evidence-in-a-rule-that-alerts-and-acts)).
A process that one of the service's own `processes:` selectors names, by exact
`exe` and its `user`, is the service's program wherever the pidfile points:
OpenRC's `supervise-daemon` writes its own PID there, and the daemon it runs is
not a helper beside it. That holds without a selector too: when the pidfile
names `supervise-daemon`, the programs it runs directly are the daemon, so a
Python daemon whose interpreter was replaced restarts, while the loggers its
`output_logger` starts stay helpers.
Without a live main pidfile Sermo cannot tell the daemon from its launcher, so
every replaced binary keeps the restart. The RabbitMQ profile names the
broker's own pidfile for this reason: the OpenRC script's pidfile names the
launcher shell above the Erlang VM.

Restarting is the default. Set `restart_on_stale_binary: false` on a service
to keep the alert and the notification but drop the restart, and `true` to
turn the restart back on for a service whose catalog profile vetoes it:

```yaml
# /etc/sermo/services/ovs-vswitchd.yml
name: ovs-vswitchd
restart_on_stale_binary: false   # restarting the dataplane cuts the host off
```

The packaged profiles that veto the restart are `docker` (restarting the daemon
stops every container without live-restore), `lxcfs` (stopping it unmounts the
`/proc` view that running containers use), `pve-container` (it reboots the
guest), `watchdog-mux` (it feeds the watchdog that fences a Proxmox node),
`ovs-vswitchd`, `ovsdb-server`, `ovsdb-client`, `pmlogger_farm` and `pmie_farm`
(`pmlogger` and `pmie` are `BindsTo=` their farm, so restarting the farm alone
stops them; their own restart renews the farm); every other profile restarts.
The flag governs this trigger only: a version change in `restart_on_change.apps`
still restarts, so the OVS profiles list no app there, while `docker`
does. A manual `sermoctl restart`, and remediation that restarts the service
after a real failure, are unaffected. It inherits from `defaults:` like
`dry_run`, so a whole host can opt out at once, and the host's per-service file
beats both the default and the catalog.

A service with a `delegated` selector, such as a generated VM or libvirt network,
only alerts, whatever the flag says: its processes belong to another manager,
and restarting a VM to renew its QEMU would reboot the guest. Kept children
(`stop_policy.keep_children`) are not reported at all, because their daemon's
restart would not renew them.

A process whose executable was replaced still resolves no exe, so it matches no
`exe` selector and is never signalled — see [safety.md](safety.md). This check
reports the condition; it does not relax that rule.

A package that installs one versioned file per release behind a stable name
(`/usr/bin/rspamd -> rspamd-4.2.3`) deletes the previous file on upgrade. When a
selector's `exe` is that link, the daemon still running `rspamd-4.1.1` is
reported as the service's replaced binary and the restart stops it through the
init system; the new process verifies against the link's current target even
if the configuration was loaded before the upgrade. Details in
[safety.md](safety.md#process-identity-and-matching).

#### Services waiting for a restart

A healthy service that still runs a replaced binary or replaced libraries shows
one of three states, by who has to act:

| State | Meaning | Needs attention |
|---|---|---|
| `restart_required` | an automatic restart should have run and has not (cooldown, dry run, failed preflight), the program is no longer installed, or the wait is overdue | yes |
| `restart_waiting` | a rule wants to restart the service and a [guard](rules.md) refuses it; `restart_held_by` carries the guard's message | no |
| `maintenance_pending` | no rule restarts or reloads the service for this cause, so the restart is yours to plan | no |

Sermo reads the difference from the resolved rules: `restart_on_stale_binary:
false`, a `delegated` selector, or a libraries rule that only alerts all leave
the restart to the operator. A service that runs both a replaced binary and
replaced libraries shows `maintenance_pending` only if no rule restarts it for
either. Of the three states, only `restart_required` counts as an issue in
`sermoctl services --notify` and colours the dashboard's Services tile; the other
two have their own status chip in the Services panel. Alerts do not change: each
rule still notifies as configured.

`restart_pending_since` says when the oldest file the service still runs was
replaced. For a binary it is when the running file was unlinked, so later
upgrades do not move it. For libraries it is when the installed copy last
changed, so another upgrade of the same library starts the wait again. After
`engine.restart_overdue_after` (default `720h`, 30 days) both quiet states become
`restart_required`, so a security update does not wait unnoticed:

```yaml
engine:
  restart_overdue_after: 336h   # look at planned restarts after two weeks
```

A binary that only the service's `process` check notices is always
`restart_required`: that check has no date and no rule of its own.

### `private_tmp` — systemd private /tmp deleted under a running unit

Service-scoped. Reports the service's processes whose systemd `PrivateTmp=yes`
mount, `/tmp` or `/var/tmp`, lost its directory on the host:
`/tmp/systemd-private-<boot>-<unit>-<random>/tmp` deleted by a cleanup that does
not know systemd's exclusion (`systemd-tmpfiles` keeps them), or by hand. The
daemon keeps serving, but systemd rebuilds the unit's mount namespace from those
directories for every `ExecReload`, `ExecStop` and `ExecStartPost`, so each one
fails with `status=226/NAMESPACE` (`Failed to set up mount namespacing: /tmp/: No
such file or directory`) until the unit restarts. A `sermoctl reload` of such a
service fails the same way.

You do not write this check: Sermo injects it, named `private-tmp`, into the
same services as [`stale-binary`](#stale_binary--service-running-a-replaced-binary)
(those whose processes discovery can attribute), together with a rule
(`restart-if-private-tmp-lost`) that alerts and then restarts through the normal
operation path (guards, preflight, cooldown), which gives the unit a new
namespace and new directories. A service with a `delegated: true` selector only
alerts. It takes no fields and runs every 5 minutes. It reads
`/proc/<pid>/mountinfo` of one process per mount namespace of the service other
than Sermo's own, and fails when the kernel reports the root of the `/tmp` or
`/var/tmp` mount as a `/systemd-private-…` directory ending in `//deleted`. A
child process that the kernel places in another unit's control group, such as
those inside an LXC container that the service starts, is not inspected: its
directories belong to the systemd that runs there. When the mounts of a process
cannot be read, the check is unavailable and the rule neither alerts nor
restarts. Like `stale_binary` it is a state sensor that does not reduce health
or SLA; its rule is graded `warning`. Under OpenRC, and for a unit without `PrivateTmp`, it
finds no private mount and stays OK. It inspects the service's own processes, so
it exists only in services, not as a host watch.

### `terminal_output` — blocked terminal output

An opt-in, read-only check for a specific PTY wait cycle: a single-threaded
parent owns the only master descriptor and waits for a child whose descendant
is blocked writing stdout or stderr to that terminal. The check verifies the
actual terminal device, process generations and unchanged I/O counters. A long
runtime, a process name or an idle terminal alone does not satisfy it.

Use explicit `processes` selectors with an exact `exe` and `user`; `cmd` may
narrow that identity. Delegated selectors are rejected. Service checks also
require the owner to remain one of that service's strict principals. The scan
runs at most once per minute, with a default timeout of 30 seconds.
`stable_for` defaults to five minutes and must be positive. Unreadable evidence
reports unavailable, resets the stability window and blocks automatic actions.

```yaml
watches:
  recover-build-output:
    interval: 1m
    dry_run: false
    check:
      type: terminal_output
      processes:
        main:
          exe: /usr/bin/python3.13
          user: root
          cmd: '^/usr/bin/python3[.]13 /usr/lib/python-exec/python3[.]13/emerge '
      timeout: 30s
      stable_for: 5m
    policy:
      cooldown: 30m
    then:
      drain_output:
        log_file: /var/log/sermo/terminal-output.log
      notify: [none]
```

`then.drain_output` is a native watch action available only for this check and
requires a positive `policy.cooldown`. It revalidates the evidence, pins both
processes with pidfds and verifies the borrowed master against the writer's
actual PTY peer before reading. It neither signals processes nor writes terminal
input. Blocking masters and packet mode are unsupported; Sermo never changes
shared descriptor flags. Kernel or permission limitations fail closed.

Each attempt handles one target, for at most 30 seconds. It appends recovered
bytes to a private regular file owned by the daemon, reserves space before
reading and caps the entire file at 8 MiB. The parent directory must be owned
by the daemon and must not be writable by group or others. Symlinks, hard links,
public files and concurrent capture to the same file are rejected. Rotate the
capture file before its limit is reached; the bytes may contain sensitive job
output and are never included in dashboard events.

The check exposes stable targets in `data.terminal_output`. Native outcomes
`drain_output`, `drain_output-failed` and `drain_output-skipped` audit preserved
and read byte counts, log offset and whether the attempt reached a limit.
A successful capture means output was preserved; it does not assert that the
job finished. Dry-run and panic mode prevent recovery, and cooldown also
applies after a failed or skipped attempt.

### `stale_libraries` — processes using replaced shared libraries

Opt-in on services and host watches. Reads `/proc/PID/maps` in native Go,
including executable `.so`/`.so.*` mappings loaded dynamically (PAM modules,
OpenSSL, NSS and other plugins). Compares the mapped device/inode with the
current regular file as the process itself would open it, through
`/proc/PID/root`, so a service in its own mount namespace (a systemd unit with
`PrivateTmp` or `ProtectSystem`) is inspected as well. It detects replacements
that happened before Sermo started. Unlike `libraries`, this examines running processes; unlike
`restart_on_change.libraries`, it does not need a previous installed-file
baseline. Anonymous mappings, memfd/JIT mappings and the main executable are
excluded. Libraries without `.so` names and in-place writes to an unchanged
inode are outside this check's coverage.

When an update removes a versioned library filename, the scanner reads the old
ELF's SONAME through its kernel-held `map_files` entry. It accepts the SONAME
alias in the same directory only when the installed ELF has that same SONAME,
class and architecture and both file identities can be verified. The finding
retains the original `path` and records the alias as `replacement_path`.

A removed library can also have moved to another directory: a compiler slot
change removes the old compiler's runtime directory, and the processes keep
`libstdc++.so.6` and `libgcc_s.so.1` from it while the new compiler provides
them elsewhere. Such a library counts as replaced only when the SONAME belongs
to the process executable's own `DT_NEEDED` closure, which the dynamic loader
searches by SONAME at start, and that closure, resolved inside the process
root with the same rules as the `libraries` preflight, finds an ELF with the
same SONAME, class and architecture. `replacement_path` then names that file.
A plugin or PAM module loaded by path is outside that closure and stays
missing. If the old ELF cannot be read, no replacement is found or the
evidence differs, the replacement remains missing and cannot trigger an
automatic restart.

A restart runs the executable installed now. When the main process has stale
libraries, the check also resolves that executable's closure (for a script,
its interpreter, which is what the process runs); a SONAME it can no longer
find, or a closure it cannot read, withholds the restart (`action_blocked`)
with the missing names in the message.

Default reporting is `state`, severity `warning`: an old library does not by
itself mean the service is down. `OK` means no stale libraries; use `failed:`,
not `active:`, to alert. A service `watches:` entry with `then: {action: alert}`
generates that `failed:` condition automatically, as the host watch does, at
the severity its check declares. The catalog profiles of php-fpm, nginx, Apache, Exim, Dovecot,
ProFTPD, MariaDB, PostgreSQL and Gitea ship that advisory alert
(`alert-if-libraries-replaced`); no restart rule is injected automatically.
OpenSSH does not: its sessions survive a restart and would keep the alert
firing until they close.

```yaml
# Merge into an existing service file.
checks:
  loaded-libraries:
    type: stale_libraries
    interval: 1m
    timeout: 30s
    stable_for: 5m
    reports: state
rules:
  old-libraries:
    type: alert
    severity: warning
    if: { failed: { check: loaded-libraries } }
    then: { action: alert, message: "Processes still use replaced libraries; inspect loaded-libraries" }
```

The result contains PID, process start ticks, library path, old/new device and
inode, replacement timestamps, missing-file status and restart eligibility in
`data.libraries`. The check details show paths and PIDs. A stable, actionable
service finding shows that the service [waits for a
restart](#services-waiting-for-a-restart) with `state_reason: stale_libraries`.
An incomplete scan retains available findings and reports unavailable; one that
found no stale mapping states no failure, so an alert on it stays quiet. A
service with no processes is skipped when its init status confirms it is idle
and waiting on an active socket, timer or path unit. This does not authorize
remediation or clear an existing alert. Without that confirmation, an empty
service inventory remains unavailable. A
process that exits while it is scanned — a worker a web server recycles, now a
zombie or its PID another process's — is dropped and does not make the scan
incomplete. The
result also includes `data.dependencies`, the unique paths of all loaded shared
objects (including current modules), and `data.complete`. This inventory is
refreshed on each actual scan; a module loaded later appears on the next scan.
A stopped service has an incomplete inventory, never a successful empty one.

For deployment discovery, run `sermoctl services libraries [SERVICE...] --json`.
Without names it inspects configured services; explicit names may also select
catalog services before enabling them. Configured overrides take precedence.
The command performs fresh read-only inspection with the candidate binary,
without contacting the daemon or running service actions. Each `services` row
contains `complete`, `mapped` (loaded dependencies and stale findings), and
`elf` (the executable's on-disk transitive dependencies and missing SONAMEs).
`check_enabled` identifies a configured library scanner; `errors` and
`skipped` explain incomplete or unsupported inspection. Empty process
inventories include the backend `state`, distinguishing stopped services from
active services with failed process attribution. A script's `elf` is the tree
of the interpreter its first line names, which `elf.interpreter` gives; a
script that names none (`#!/usr/bin/env python3`) or whose interpreter is
itself a script carries `elf_skipped`, and its interpreter and modules remain
observable in mappings. Exit zero
means the report was produced, not that every row is complete. Automation must
inspect those fields before changing configuration. ELF resolution uses the
same search rules and limitations as the `libraries` preflight; mappings add
runtime modules that ELF metadata alone cannot enumerate. No restart policy
is inferred from discovery, and PID/inode evidence belongs in reports, not YAML.

Scanning has an internal minimum interval of one minute; `interval` can make
it less frequent. `stable_for` defaults to five minutes and must be positive.
The replaced files and the main process that maps them must remain unchanged
across samples for that long: a changed file, a new main process or a read error
resets the window. Forked workers do not, because they inherit the main process's
mappings and come and go with load; a worker mapping a file no other process
reports counts as a changed file. Restarting Sermo also resets the window. This
is an observation window, **not proof that a package transaction finished**.

To authorize automatic restart, add a separate service remediation rule:

```yaml
policy:
  cooldown: 30m
  max_actions: 1
  max_actions_window: 1h
rules:
  reload-installed-libraries:
    type: remediation
    if: { failed: { check: loaded-libraries } }
    then: { action: restart }
```

Before enabling this rule, arrange for package updates to hold Sermo's named
lock for every service allowed to restart. For one service, for example:

```sh
sermoctl lock sshd --name package-update --reason "PAM update" --ttl 2h -- emerge --oneshot sys-libs/pam
```

Choose a TTL longer than the update and use the actual configured service name.
Unwrapped package-manager commands are not detected automatically. Locks,
guards, required preflight, operation deadlines and the service action budget
apply through the normal operation engine. Multiple stale libraries produce
one check verdict and one service restart. Normal health verification follows
the operation; the next library scan confirms that the new mappings are clean.

Automatic action additionally requires a unique main process matching the
service's exact executable and real-user selector, complete reads, a stable
replacement file and the same filesystem root as Sermo (the mount namespace
may differ). When that process is OpenRC's `supervise-daemon` (its pidfile
names the supervisor), the one program it runs directly stands for it: the
stale libraries of salt-minion's Python under it restart the service, while
the processes that Python starts, its loggers included, still never do.
Sandboxed units are inspected through `/proc/PID/root`, using the files visible
to that process. A chrooted process, such as Dovecot's `imap-login`, is compared
through the real root of its mount namespace. Sermo first tries to pin that root
by walking kernel-held parent directory descriptors to a fixed point with the
same device, inode and mount identity. That root must match Sermo's root
device/inode. It pins the mount namespace too and verifies that the process
root, its mount and namespace remain unchanged. This preserves private mounts
without depending on another process keeping its root open. Such a finding
sets `namespace_root_verified: true`; only the service's unique strict main
process can then contribute to an automatic restart. The original process-root
descriptor also stays open, preventing mount ID reuse during the scan. A
namespace cache warmed by a sibling never substitutes for the main process's
own pinned root.
If only Sermo's view or a namespace peer can supply the root, the finding remains
advisory. Child processes never authorize a restart. A foreign namespace root
that cannot be verified, an unreadable parent or the bounded ancestor traversal
being exhausted leaves the inventory incomplete. Kernels that cannot report
mount identities cannot supply this additional restart proof.
Missing replacements, foreign containers/chroots, PID/identity changes,
unreadable maps, ambiguous masters and child-only findings set
`action_blocked: true`. These observations can alert but cannot drive an
operation, even through a negated rule condition. Old SSH sessions therefore
remain visible for separate closure instead of repeatedly restarting a clean
listener. Keep SSH, databases and D-Bus advisory until their restart policy and
update locking have been reviewed.

A host inventory uses the same check and is always advisory; watch hooks and
other actions are withheld, while notifications remain available:

```yaml
# /etc/sermo/watches/stale-libraries.yml
name: stale-libraries
interval: 5m
check:
  type: stale_libraries
  timeout: 30s
then:
  notify: [ops-email]  # use an existing notifier name
```

### `fds` — descriptors against the process limit (`fds_limit`)

Service-scoped. A `metric` check on the service `fds` metric: the process of
the tree closest to its own soft `RLIMIT_NOFILE`, as a percentage (see
[Metrics](rules.md#metrics)). The limit is per process, so the process about to
fail `accept()` with `EMFILE` is the one that matters, whatever the rest of the
tree holds. A process holding more descriptors than its limit allows is
ignored: the limit was lowered after they were opened, which is how a
privilege-separated child sandboxes itself (sshd's pre-authentication session
holds six under a limit of one), not exhaustion.

You do not write this check: Sermo injects it, named `fds`, into every service
whose processes discovery can attribute — the same population as
[`stale_binary`](#stale_binary--service-running-a-replaced-binary) — together
with a rule named `restart-if-fds-high`. By default it is an **alert** rule:
it reports usage that stays above the threshold for three minutes and does
not restart the service. The alert is a `warning` that
[escalates](rules.md#escalate-and-hold) to `error` above 95 %, where a process
is about to refuse connections; a `fds_limit` at or above 95 % keeps a single
warning threshold. The historical rule name stays the same when the
action changes, so existing rule state and references remain identifiable.
Set `restart_on_fds_high: true` explicitly to alert and then restart through
the normal operation guards, preflight and remediation policy.

High FD use can be normal for a workload, including database processes that
cache open files. The percentage detects proximity to the process limit; it
does not prove a leak or replace a measured per-service baseline. `fds_limit`
is an alarm threshold, not a change to the process's `RLIMIT_NOFILE`.

Two service keys govern the sensor; both inherit from `defaults:` like
`dry_run`:

| Key | Default | Meaning |
|---|---|---|
| `fds_limit` | `80%` | share of a process's soft open-files limit that fires the rule as a warning (it escalates to error above 95 %); `false` injects neither the check nor the rule |
| `restart_on_fds_high` | `false` | alert only by default; `true` explicitly permits an alert followed by restart |

```yaml
# /etc/sermo/services/mariadb.yml — this host's database sits at 85% by design
name: mariadb
uses: mariadb
fds_limit: 95%

# /etc/sermo/services/gitea.yml — keep alerts even if host defaults enable restart
name: gitea
uses: gitea
restart_on_fds_high: false
```

A service with any observe-only selector (`processes.<name>.delegated: true`,
such as a generated libvirt VM or network target) or that keeps its children
(`stop_policy.keep_children: true`: SSH sessions, cron jobs, container shims,
Gluster bricks) gets no sensor: the metric is measured over every process
discovery attributes, and a guest, a container or a user's shell near its own
limit says nothing about the daemon. Among the packaged profiles that skips
`ssh`, `glusterd`, `docker`, `containerd`, `virtnetworkd`, `virtqemud`,
`libvirtd`, `cron`, `fcron`, `networkmanager` and `lxc-monitord`, all through
`keep_children`; `libvirtd` and `pve-container` set an explicit
`fds_limit: false`. Like
every remediation the restart only simulates under `dry_run: true`.

Choose host-specific thresholds from representative normal and peak load.
Keep automatic restarts disabled while investigating a high reading. The
names are reserved: a service declaring its own `fds` check or watch fails to resolve, and the
message names the sugar. Tune with `fds_limit` instead. An additional absolute
FD-count alarm uses a separately named service metric check and alert rule;
its threshold compares the sum across the attributed process tree, unlike the
per-process percentage. Do not derive it from a single sample.

On upgrade, services without an explicit `restart_on_fds_high: true` now alert
without restarting. Existing explicit `true` and `false` values keep their
meaning. An alert still follows the configured notification selection; target
`dry_run: true` suppresses rule/action-site notifications other than `wall`.
Top-level `event_notify` can still deliver the resulting alarm events.

### `strays` — processes the service cannot account for

Service-scoped. Reports the members of the service's init unit control group that
no configured selector claims and that no longer hang off the unit's principal
process — a probe that daemonized, a child the daemon abandoned, a survivor of
an earlier incarnation. A process kept by `stop_policy.keep_children` or matched
by a `delegated` selector is never a stray. See
[safety.md](safety.md#stray-processes) for the full definition.

Sermo injects it, named `strays`, into every init-managed service that declares
`processes:` or `pidfile:`, with no fields: what counts as a stray follows from the
service's own selectors and its control group, and the expected count is zero.

OpenRC hosts using unified cgroups are included when the init definition supplies
a pidfile whose live PID belongs to `/sys/fs/cgroup/openrc.<service>/cgroup.procs`.
That PID is the principal; reparented members outside its live tree can therefore
be reported instead of silently disappearing from the inventory. Without both
pieces of evidence, Sermo does not guess ownership from a process name.

Two optional bounds are accepted when you declare your own instance:

| Field | Meaning |
| --- | --- |
| `max` | fail above this many strays (default `0`) |
| `max_increase` + `within` | fail when the count grew by more than this over that wall-clock span |

Both are **bounds above which the check fails**, so `OK` always means healthy and a
rule keeps using `failed:`. When one instance sets both, it fails if either bound
is exceeded; with `max_increase` alone the count itself is not bounded (the
default `max: 0` applies only to an instance without `max_increase`). That is why they are not `{op, value}` predicates: in a
level check like `process_count`, OK means "the predicate holds", which would invert
`failed:` for a configured instance while the injected one kept it. `op` and `value`
are rejected at validation time for that reason.

`max_increase` measures growth against the sample nearest to `within` ago, not
against the previous cycle. A per-cycle delta is true for exactly one cycle, so a
rule's `for:` window would silence it permanently; growth stays true for the whole
span and composes with rule windows. With a window no longer than the check
interval the previous sample is the baseline, so growth is still measured cycle
to cycle. A count that falls never
reports negative growth.

It reports **state**: the count and the executables appear in the dashboard and in
`sermoctl status`, and never reduce service health or SLA. The daemon is serving;
something merely accumulated beside it.

A replaced executable belonging only to a stray is reported here, not as a
`stale_binary` reason to restart the service: restarting the listener cannot
repair a detached user's old workload.
Kept children and delegated processes are also excluded from `stale_binary`:
updating them is the responsibility of their owner, not a reason to restart this
service.

Unlike `stale_binary`, **no rule is injected with it**. A stray is a leftover
beside a serving daemon, not an outage, and on a fleet the raw condition mostly
reports incomplete catalog coverage — whose remedy is `keep_children` or a
selector in the profile. Alerting is therefore the operator's call.

The injected check is enough for "tell me when anything is unaccounted for":

```yaml
rules:
  alert-on-strays:
    type: alert
    if: { failed: { check: strays } }
    for: { cycles: 3 }        # ignore a leftover that clears itself
    then:
      action: alert
      message: "${display_name} accumulated ${check.value} unaccounted-for process(es)"
```

For a threshold or a sudden jump, declare your own instances — one check per
condition, since a check ANDs its bounds — and OR them in one rule:

```yaml
checks:
  strays-high:
    type: strays
    max: 20                   # a busy host parks a few; twenty is a leak
  strays-growing:
    type: strays
    max_increase: 5
    within: 30m               # five new ones in half an hour is a leak too

rules:
  alert-on-stray-leak:
    type: alert
    notify: [ops-email]
    if:
      or:
        - failed: { check: strays-high }
        - failed: { check: strays-growing }
    then:
      action: alert
      message: "${display_name}: stray processes need attention"
```

With a single check leaf the message can also name the numbers —
`${check.value}` (the count, or the growth for a `max_increase` instance) and
`${check.threshold}` (the bound). An `or:` of two checks leaves both empty, because
Sermo cannot tell which leaf to describe; keep the numbers in per-check rules if you
want them in the text.

`notify:` follows the normal two-layer selection (rule-level, else the global
`notify:` default), and `emission:` the normal repeat suppression — by default one
alert per episode, on the rising edge.

Services with an external `control:` backend (docker, libvirt) get no injected
check: there the whole container or domain PID set is attributed to the service,
so a process no selector names is ordinary rather than a leftover.

The check never signals anything, and no rule action targets a stray as such.
On a stop or restart a stray is a residual like any other: it receives `SIGTERM`
when the kernel places it in the service's own control group (`SIGKILL` only with
`force_kill`), and one that survives or lacks that proof leaves the service
stopped with `orphan_processes`; see [safety.md](safety.md#stray-processes).

#### Why this is not a process count

A stray is, by construction, **the opposite of a child**: classification builds the
principal's live tree and labels only what is *not* in it. A process reachable by
walking PPID down from the main process is a worker; a control-group member whose
PPID chain does not reach it was reparented to PID 1, which is what makes it a
leftover. The two sets are disjoint.

Every other instrument counts a superset and cannot separate them:

| Instrument | Counts | Includes strays |
| --- | --- | --- |
| `process_count` in a service's `checks:` or `watches:` | everything discovery attributes to the service, narrowed by `user`/`exe`/`exe_dir` | yes |
| `process_count` metric (`scope: service`) | the same set, sampled per cycle | yes |
| Dashboard process totals (count, memory, FDs, threads) | the same set | yes |
| `strays` | that set minus the principal, its live tree, pidfile and selector matches, and delegated or kept processes | it is only that |

Two consequences worth knowing:

- A leak **does** inflate the service's `process_count`, memory, FD and thread
  figures, and that is correct — the resources really are consumed. What none of
  those numbers can say is that the growth is unexplained, which is why they need a
  per-service threshold and `strays` does not (its expected value is zero
  everywhere).
- Counting only true descendants would make the leak **invisible**: the leftover
  left the tree the moment its parent exited. Sermo therefore has no
  descendants-only counter at all.

Both counts are graphed, so an accumulation shows up as a rising `strays` series
beside a rising process count — the shape that distinguishes a leak from load.

### `process` — process by name

A process watch with an explicit `state` checks whether the whole selector is
`running`, `absent` or `zombie`. It uses the same native process observation as
a service's `process` check, including exact resolved executable and real user
matching. It detects a missing process on the first sample even if Sermo has
never seen a PID for it. The alarm remains active until the expected state
returns; `for` and `clear` can require consecutive samples.

```yaml
watches:
  worker-running:
    monitor: disabled
    interval: 30s
    check:
      type: process
      exe: /usr/bin/worker
      user: worker
      state: running
      timeout: 3s
    for: { cycles: 2 }
    clear: { cycles: 2 }
```

Use `exe_any` instead of `exe` for alternative executable paths, or `cmd` for
an RE2 expression over argv; combine `cmd` with `exe` and `user` to narrow a
selector. Unreadable process evidence is unavailable, never confirmed absence.
A process still running a binary replaced on disk counts as running, and the
reading names the replaced path.
A `running` reading names the oldest matching process by PID, parent PID and
program, never its arguments; see the [`process` condition](rules.md#rules).
This form works in host watches and service watches and grants no signal
authority: `then.kill` is rejected. It cannot mix `state` with the per-PID
fields `name`, `gone`, `for`, `cpu`, `memory` or `io` inside `check`. The
entry-level `for` above is an alarm window, not a minimum process age.

For application health, combine this with an HTTP watch that asserts its
documented status and response body or JSON. Process presence, a TCP connection
and a valid certificate do not prove that an application can serve requests.
See [HTTP response comparisons](rules.md#http) and
[`application-health.yml`](../examples/watches/application-health.yml).
For a daemon that must write a progress file periodically, use the native
[`file` freshness watch](#file--filedirectory-attributes-and-freshness) with an
explicit `older_than`; a quiet log is not a heartbeat unless regular writes
are part of that application's contract.

A `process` watch without `state` tracks processes whose **name** matches (the resolved exe
basename or its full path) and/or whose `cmd` matches a Go RE2 regex over argv
joined with spaces, optionally filtered by owning `user` (one name or numeric
UID), and fires the
hook **once per matching PID** when that process has been alive at least `for`
and/or its CPU/memory/IO crosses a threshold. It is distinct from the
per-service `process` check, which reports running/zombie/absent state.

At least one of `name` or `cmd` is required; all supplied filters are ANDed.
`cmd` alone can observe interpreted scripts. An empty or invalid pattern is a
configuration error. Unreadable argv makes a cmd-filtered sample unavailable,
preserving tracked PIDs rather than firing `gone`. `cmd` supplies no signal
authority: `then.kill` still requires an absolute executable `name` and `user`.
For an operation guard on host-wide presence or absence, use the native
[`process` condition](rules.md#rules) instead.

An optional `cgroup: /user.slice` restricts the match to that cgroup v2 path
and its descendants, so a user-launched server can be distinguished from the
same executable inside a system service. The path must be absolute and clean.
Missing or unreadable unified membership makes the sample unavailable, rather
than reporting tracked processes gone. Per-PID watches are host-only because
they match across services; service-scoped process monitoring uses
`process_count` or `metric`. Whole-selector `state` checks and guards use a
different observer and reject `cgroup`. It grants no signal authority;
native kills recheck the complete selector and cgroup membership before delivery.

```yaml
watches:
  hot-workers:
    monitor: disabled
    interval: 30s
    check:
      type: process
      name: myworker                  # exe basename (e.g. myworker) or full path
      user: www-data                  # optional: also match the owning user
      for: 5m                         # optional: alive at least this long (process start time)
      cpu: { op: ">", value: 80 }     # optional: CPU % (rate)
      memory: { op: ">", value: 524288000 }   # optional: RSS bytes
      io: { op: ">", value: 10485760 }         # optional: read+write bytes/sec
      gone: true                      # optional: fire when a tracked PID disappears
    then:
      hook:
        command: [/usr/local/bin/sermo-proc-alert.sh]
        timeout: 10s
```

Declare at least one of `for`, `cpu`, `memory`, `io`, `gone`. The presence
conditions (`for`/`cpu`/`memory`/`io`) **all** must hold for a PID to fire (AND),
and firing is **edge-triggered per PID**: the hook runs once when the conditions
become true and re-arms only after they stop holding — not every cycle. `cpu` and
`io` are rates, so they need two samples: a new PID never fires on them in its
first cycle. A counter that cannot be read is no reading: a condition on `memory`,
`cpu` or `io` does not hold that cycle, and a rate waits for two good samples.
Each matching PID is tracked independently — **one event and one
hook per PID** — so a worker pool produces one hook per offending worker. The
event is recorded without a `then` too, and no `recovered` follows it.

A `policy:` block is rejected, as on a `file` watch: each PID or path acts once
when it fires, and there is nothing to pace. `sla` is rejected too, because the
watch reports single processes and has no availability of its own.

`gone: true` is the inverse — it fires once when a previously-seen matching PID
**disappears** (and re-arms if it returns), so it never fires merely because the
process is present. Set it alone for a pure liveness alert ("nginx is gone"), or
alongside the presence conditions. With multiple matching PIDs it fires per exited
PID. A PID the kernel recycled between two cycles counts as a disappearance too:
the number is still in the sample, but the start time proves another process is
behind it, so the one that ended is reported gone.

A process whose binary was replaced on disk, as a package upgrade does, keeps
matching under its previous path: it is still measured, and it reports `gone`
only when it exits. This is observation only: `then.kill` needs the exact
resolved `exe`, so it refuses that process and records `kill-failed`.

Hook extras: `SERMO_PID` (the matching pid), `SERMO_PROCESS` (the configured
name, or the `cmd` pattern for a cmd-only watch), `SERMO_CHANGE` (`threshold` for a presence fire, `gone` for a
disappearance), `SERMO_USER` (if set), `SERMO_AGE_SECONDS`, `SERMO_MEMORY` (RSS
bytes, absent when it could not be read), and — once a rate is available — `SERMO_CPU` (percent) and `SERMO_IO`
(bytes/sec).

`for` is measured from the **process's own start time** (`/proc/<pid>/stat` field
22 against the boot time), not from when the daemon first saw it: a daemon
restart does not reset it, and a process already older than `for` when it is
first sampled fires as soon as the watch is evaluated — the settling cycle after
startup only observes, so on the cycle after that, `then.kill` included. When the
start time is unreadable the watch falls back to its first observation of that
PID.

`io` reads `/proc/<pid>/io`, which requires the daemon to have permission to read
it (typically running as root); when it is unreadable the IO condition never fires.
The kernel adds to those counters everything a child did in its lifetime when the
process reaps it, so a parent that reaps a busy child shows that I/O as a rate in
one sample. To alert on a service's I/O, use its `io`
[metric](rules.md#metrics), which corrects for it.
The optional `user:` filter is resolved through `engine.user_lookup`; numeric
UIDs are accepted and avoid host identity-service ambiguity. The WebUI shows
current matches, PIDs and aggregate RSS/IO counters.

### `process_policy` — alert-only user execution policy

A `process_policy` host watch audits **every process whose real UID belongs to
one configured user**. It is for service accounts that must execute a small,
reviewed set of binaries: a process must match one `allow` entry with an exact,
absolute `exe` path and, when configured, an anchored RE2 `cmd` expression.
A process whose `/proc/<pid>/exe` target is marked `(deleted)` — its binary was
replaced on disk after it started, typically by a package upgrade without a
restart — is judged by the path it was started from, provided the kernel still
holds that file: only what stood at that path then could have been started from
it, and `stale_binary` already reports the upgrade. Judging it as unresolved made
every process an allowlisted daemon forks (a PostgreSQL backend per connection)
read as a breach. A replaced binary whose kernel file cannot be identified, and
any other unresolved executable, is a violation. The one exception is a process
that was exiting when sampled: the kernel drops its executable link as it exits,
so an unresolved process that is a zombie or is releasing its memory, or whose
PID has since vanished or been reused, executes nothing and is skipped. When that exit cannot be verified,
the process stays a violation. The policy authorizes no signal, so this never
widens what Sermo may kill.

```yaml
name: security-user-postgres
display_name: PostgreSQL execution policy
category: security
monitor: enabled
interval: 30s
check:
  type: process_policy
  user: postgres
  allow:
    postgres-18:
      exe: /usr/lib/postgresql/18/bin/postgres
    postgres-17:
      exe: /usr/lib/postgresql/17/bin/postgres
      cmd: '^/usr/lib/postgresql/17/bin/postgres(?: .*)?$'
    nightly-backup:            # the job and everything it runs (df, awk, pg_dump…)
      exe: /usr/bin/bash
      cmd: '^/bin/bash /usr/local/sbin/pg-backup\.sh$'
      descendants: true
then:                         # optional; omit for dashboard/event-only alerting
  notify: [security]
  notify_interval: 15m
```

`allow` is non-empty. Each named entry accepts only `exe`, optional `cmd` and
optional `descendants`: `exe` must be a clean absolute path, and `cmd` must
compile and start with `^` and end with `$`. The expression always matches the whole command line (the
space-joined argv): a top-level alternation such as `^foo --a|--b$` means
`^(?:foo --a|--b)$`, not "starts with `foo --a` or ends with `--b`". A
basename, glob or partial command is rejected. The command
line is used only to make an allow entry narrower; it is never copied into the
WebUI, events, notification environment or generated inventory.

`descendants: true` makes an entry a reviewed entry point: every process of the
same account it launched, directly or through intermediate processes of that
account, is allowed too. A backup script runs whatever utilities it needs
without listing each one, while a shell the database server spawns is still a
violation, because the server, not the entry point, is above it. The parent
walk stops at the first ancestor of another user (init, a root cron daemon), so
a process reparented to init is judged on its own identity. A descendant whose
executable is unresolved is still reported. Anything that can start
an entry point can run arbitrary programs under it, so pair `descendants` with
a narrow `cmd`, and prefer scripts the watched account cannot modify.

This is intentionally an **alert-only** check. Its `then:` block may contain
only `notify` and `notify_interval`; `hook`, `kill`, `expand`, `remount`, `makestep` and a
`policy:` block are invalid. It cannot restart, signal, repair or otherwise
change the watched account. Violations fire once per PID incarnation (PID plus
start time), re-arming for a new process that reuses the same PID. The
announced incarnations are kept in the state database with the kernel boot ID,
so a daemon restart announces only processes it has not reported yet; after a
host reboot every violation is announced again. When the
start time cannot be read, Sermo records a firing event for every current
violating sample rather than risk suppressing a reused PID; `notify_interval`,
when configured, still paces notifier delivery. The WebUI shows the account,
active-match and violation counts, PIDs and a safe reason, but no command
arguments. The watch also emits one aggregate `recovered` event when all
violations clear; that transition survives a daemon restart.

#### `then.kill` — terminate the matched process

A process watch can **terminate the matched PID natively**, without an external
hook script, with a `then.kill` action. It reuses the same guarded signal path
as service residual cleanup and mount blocker signalling. Because it signals real
processes, `then.kill` requires `check.name` to be an absolute resolved
`/proc/<pid>/exe` path and `check.user` to be set; basename-only process watches
may still monitor and notify, but cannot kill.

```yaml
watches:
  kill-stale-sudo:
    monitor: enabled
    interval: 1m
    check:
      type: process
      name: /usr/bin/sudo
      user: root
      for: 120m            # alive at least 120 minutes (process start time)
    then:
      kill:
        signal: TERM       # optional, default TERM; TERM or KILL
        # escalate: true     # optional: follow the signal with SIGKILL for a survivor
        # term_timeout: 10s  # optional (escalate only): grace before SIGKILL
        # kill_timeout: 5s   # optional (escalate only): grace after SIGKILL
```

- **`signal`** is the signal to send, `TERM` (default) or `KILL`. It is validated
  by the same parser the daemon uses, so a typo or an inappropriate signal fails
  `config validate`.
- The kill target is the process `check` selects: the matched PID's resolved exe
  must exactly equal `check.name`, and its real UID must resolve from
  `check.user`. An unresolvable exe is never killed. A `kill_only_if` is an error
  here, since it would not narrow that selection.
- **`escalate: true`** turns the single signal into the stop-policy TERM→KILL
  model: send the signal, wait `term_timeout`, and — after **re-verifying the PID
  still matches this watch** (defending against PID reuse over the grace period) —
  send `SIGKILL` to a survivor. Every PID a cycle fires gets its first signal, and
  its notification, at once; the escalations are then finished together, waiting
  each grace period once for the whole cycle.
- It fires with the same **edge-triggered, once-per-PID** semantics as the hook,
  and only on a **presence** fire (`for`/`cpu`/`memory`/`io`) — never on a `gone`
  fire, which has nothing to signal. Each signal delivery is recorded as a `kill`
  (or `kill-failed`) event visible in the watch's activity.
- `dry_run: true` and panic mode **suppress** the kill (a `dry-run` /
  `panic-suppressed` event is emitted instead), like hooks and non-console
  notifications.
- `kill` can stand alone (a pure kill watch) or accompany a `hook` and/or
  `notify`. It is **only valid on a `process` or
  [`unowned_processes`](#unowned_processes--processes-no-unit-or-package-accounts-for)
  watch** (like `then.expand` is storage-only). Because it signals real
  processes, the daemon must have permission to do so (typically running as
  root). The absolute `name` plus `user` pair scopes which PIDs can be killed;
  every matching PID that crosses the condition.

Other resource types will be added as new check `type` values using the same
watch/hook structure.

### `unowned_processes` — processes no unit or package accounts for

An `unowned_processes` host watch scans the **whole process table** and lists
every process that no running service accounts for: one that sits outside every
init unit, or one — outside every unit — whose executable belongs to no
installed package. A member of a service, scope or user-manager unit is that
unit's process whatever its binary (a daemon installed outside the package
manager, a service's plugin helpers, `sermod` itself) and is never listed. It is
the host-wide counterpart of the service-scoped [`strays`](#strays--processes-the-service-cannot-account-for)
check, which only looks inside one unit's control group.

A process no unit owns is listed for one or both of these reasons:

| Reason | Evidence |
| --- | --- |
| `outside every init unit` | its control group is the root group (or a bare slice) on a host whose init places every process in a unit: systemd always, OpenRC only with per-service cgroups (`rc_cgroup_mode=unified`) |
| `outlived its closed login session` | its control group is a host logind `session-N.scope` whose session logind no longer records, or records as `closing` — the `nohup … &` that survived a logout. A screen or tmux server and everything it runs are exempt: a detached terminal session outlives its login by design and the Sessions panel lists it; a multiplexer binary no installed package owns does not vouch for its children |
| `executable belongs to no installed package` | it runs in a login session or the root group and its resolved `/proc/<pid>/exe` (or, for a replaced binary, the previous path) is in no package of the host's database — on OpenRC, which has no session scopes, a member of sshd's own group counts as a login session for this criterion, since every remote login and what it starts stays there: Gentoo (`/var/db/pkg`), dpkg, pacman and apk are read natively; rpm is asked with one `rpm -qf` per cycle |

Processes in another mount namespace than PID 1 (containers) are never judged by
either criterion: a container under a cgroupfs driver sits in `/docker/<id>`,
`/kubepods/…` or `/lxc/<name>`, a path that names no host unit yet is no stray,
and its `/usr/bin` is not the host's. Only a process confirmed in init's mount
namespace is judged by those two criteria; when the daemon cannot read PID 1's
namespace, or a process's own, the message says so (`init mount namespace
unreadable`, `N with unreadable mount namespace`) and those processes are not
listed on either criterion. A `session-N.scope` member is judged by logind's own
record, which needs no such confirmation; a record logind still holds but the
daemon cannot read is never called closed, and when the session directory itself
cannot be listed the message says `logind session records unreadable` and no
session is called closed.
On dpkg, a file that `dpkg-divert` moved still belongs to its package. A
packaged executable under a directory you replaced with a symlink (`/opt` moved to
`/srv/opt`) runs from a path no package lists: add that path to `ignore`.
Everything under `init.scope`, a service, a non-session scope (`docker-*`,
`machine-*`), a mount, swap or socket unit, a libvirt domain group
(`/machine/qemu-*.libvirt-qemu`), a `user@N.service` user manager or a login
session a container's own logind opened (a `session-N.scope` below the
container's group, such as `/lxc/<id>/ns/user.slice/…`) counts as owned. So does a usermode helper the kernel spawned (child of `kthreadd`) and a
child of PID 1 whose exact command line is a `respawn` entry of `/etc/inittab`,
such as the consoles of a sysvinit host. When attribution
is impossible — no per-unit control groups, no package database, an executable
the daemon cannot read — the watch says so in its message and lists nothing on
that criterion: absence of evidence is never a finding.

A `users` name the host cannot resolve is reported in the message
(`unresolved users: …`); the scan still runs over the accounts that resolve.
When none resolves every process is excluded, and the watch is unavailable
instead of reporting a clean host.

```yaml
name: unowned-processes
display_name: Unowned processes
category: security
monitor: enabled
interval: 5m
dry_run: true
check:
  type: unowned_processes
  min_age: 5m                       # optional, default 5m: younger processes are never listed
  users: [root, www-data]           # optional: only these accounts (names or numeric ids)
  ignore:                           # optional: exact executables to leave alone
    agent:
      exe: /opt/acme/bin/agent
      cmd: '^/opt/acme/bin/agent --daemon$'   # anchored RE2 that narrows the entry
then:                               # optional; omit for dashboard/event-only alerting
  notify: [security]
  notify_interval: 1h
  kill:                             # optional: signal the listed processes kill_only_if authorizes
    signal: TERM                    # TERM (default) or KILL
    escalate: true                  # follow TERM with SIGKILL for a survivor
    term_timeout: 10s
    kill_timeout: 5s
    kill_only_if:                   # required with kill: both users and exe_any
      users: [www-data]
      exe_any: [/usr/bin/php, /usr/bin/python3.12]
```

Never listed: PID 1 and kernel threads, zombies (see [`zombies`](#zombies--defunct-processes)),
processes younger than `min_age` or whose start time cannot be read, accounts
outside `users:`, and processes matching an `ignore` entry. Each `ignore` entry
uses the `process_policy` allow grammar: a clean absolute resolved `exe` path and
an optional `cmd` expression anchored with `^` and `$`.
A process whose binary was replaced on disk, as an upgrade does, keeps matching
its entry by its previous path while the kernel still holds the file it runs.

Findings are graded `warning` unless the entry declares a `severity:`; they
fire **once per PID incarnation** (PID plus start time) and re-arm for a new
process that reuses the PID; `notify_interval` paces reminders while a process
stays listed. Like `process_policy`, a daemon restart within the same boot
announces only processes not reported before. The watch emits one aggregate
`recovered` event when
nothing is left, and that transition survives a daemon restart. Its `then:`
block accepts only `notify`, `notify_interval` and `kill`; `hook`, `expand`,
`remount`, `makestep`, a `policy:` block and the entry-level `for`/`within`/
`clear` fields are rejected. It is host-only: declare it under the global
`watches:` section.

The published result carries `scanned`, `violation_count`, `violations`,
`pids`, `unit_attribution` (`available` or `unavailable`), `package_db`
(`gentoo`, `dpkg`, `pacman`, `apk`, `rpm` or `none`) and `processes`: up to 100
rows with `pid`, `start_ticks`, `user`, `exe`, `rss`, `cpu` (from the second
cycle a process is listed), the `reason`, and `can_kill` with a `kill_reason`
when the dashboard may not signal it. The dashboard shows those rows as a
process table with a kill button per row. No row, event or notification ever
carries a command line.

**Killing.** Being listed authorizes nothing (see [safety.md](safety.md), invariant 10):

- `then.kill` signals, when a finding fires, only the listed processes its own
  `kill_only_if` selector names — the same paired real-user plus exact-executable
  gate `stop_policy` uses. Everything else stays listed and untouched.
  The signal, escalation and grace fields are those of the `process` watch's
  [`then.kill`](#thenkill--terminate-the-matched-process); the escalated SIGKILL
  re-verifies that the PID still belongs to the same process and is still
  unowned. Every finding a cycle signals gets its first signal as it fires; the
  escalations are then finished together, waiting each grace period once for
  the whole cycle rather than once per finding.
- The dashboard's per-row kill (`POST /api/watches/{name}/processes/{pid}/kill?start_ticks=…&escalate=…`,
  administrators only) re-reads the process immediately before acting: same
  PID and start time as displayed, an exact resolved executable and still
  classified unowned by the watch's own rules. A binary replaced or uninstalled
  since the process started qualifies by its previous path while the kernel
  still holds the file the sample identified; delivery through the pidfd then
  requires that same file, device and inode. An unreadable executable, or a
  replaced one whose file cannot be identified, is refused, which the row shows
  as `kill_reason`. `then.kill` never signals a replaced executable. It sends SIGTERM through a
  selector bound to that verified identity, and SIGKILL after the TERM grace
  only when the operator ticked the escalation. One kill runs at a time per
  watch.
- With `dry_run: true` both record a `dry-run` event naming the signal they
  would send and signal nothing; the manual kill answers with that message.

## Global defaults

Only target-safe parts of `defaults` merge into configured targets:
`dry_run` applies to services and watches; `clear_window` is the recovery
window fallback for service rules and watches; `allow_dependencies`,
`stop_policy`, `policy`, `rule_window`, `restart_on_stale_binary`, `fds_limit`
and `restart_on_fds_high` apply to services; `restart_on_change` applies to
services only for the inherited `config`/`version` permission flags, and
`reload_on_change` only for its `config` flag. `defaults.variables` is covered
under [Global custom variables](#global-custom-variables-defaultsvariables).
Any other key under `defaults` is rejected. Engine-wide settings (every
`engine.*` key, see [Engine settings](#engine-settings)) are daemon
configuration and never merge into a service.

For service residual cleanup, `defaults.stop_policy.force_kill` accepts `false`,
`true` or `auto`. `true` requires an explicit `kill_only_if` selector. `auto`
reuses only strict named `processes:` identities that declare both `exe` and
`user`; it does not authorize a process by name or cmdline and leaves services
without a verified identity as `orphan_processes`. Independently of
`force_kill`, a residual the kernel places in the service's own control group
receives `SIGTERM` (and `SIGKILL` with `force_kill: true` or `auto`); with
`stop_policy.keep_children: true` every non-principal process is kept instead,
so only a surviving principal can be such a residual; see
[services.md](services.md#kept-children-stop_policykeep_children).

`defaults.dry_run` is optional and defaults to `false`; a service or watch may
override it with its own top-level `dry_run`. A watch declared inside a service
(`watches:` in the service document) inherits that service's `dry_run` unless it
sets its own, so a dry-run service never runs a watch hook or native action
(such as a `db_queries` `then.kill_query`) for real.

Service restarts always use verified stop and start phases. See
[verified restart](services.md#verified-restart).

`defaults.policy.cooldown` is **required and positive**: every resolved service
inherits a loop-prevention cooldown unless it overrides it.

`defaults.restart_on_change` controls only the inherited permission flags for
automatic restart-on-change sugar. It may not declare global `paths`, `apps`,
`libraries` or `messages`; those sources stay local to a catalog service or
configured service.

```yaml
defaults:
  restart_on_change:
    config: false   # block generated restart_on_change.paths rules by default
    version: true   # allow generated restart_on_change.apps/libraries rules
```

A service can override either flag in its own `restart_on_change` block. Missing
flags default to allowed, so existing service-local `restart_on_change` entries
keep their behavior.

`defaults.rule_window` is the **fallback firing window** for any rule that
declares neither its own `for` nor `within` (see the rules section). It accepts:

```yaml
defaults:
  rule_window:
    cycles: 1            # choose cycles or duration, not both
    # duration: 6m
    mode: consecutive    # consecutive (a `for` window) | within (a sliding window)
    # min_matches: 1     # mode: within only — optional, defaults to 1 (true at least once)
```

`cycles: 1` + `mode: consecutive` is also the built-in default (fire the moment a
rule's condition is true), so the shipped `sermo.yml` carries this block only as
a commented reference.
Raise `cycles` (e.g. `3`) or set `duration` (e.g. `6m`) to require a longer
consecutive window before every window-less rule fires, or use `mode: within`
with `min_matches` for a sliding window. A rule's own `for`/`within` always
overrides the fallback, and like the other per-service defaults it can be
overridden per catalog service or service.

## Resolution order

A service is resolved into a flat definition, lowest precedence first:

1. The effective global `defaults` (target-safe parts).
2. The `uses` daemon, or the `clone` chain, merged on top.
3. The service's own fields, with its `<dir>.local` override folded in (highest
   precedence).
4. `${var}` expansion, once, over the merged result.
5. Validation of the flattened service.

```text
global defaults  <  daemon (uses) or clone source  <  service overrides  <  host override
```

`uses` and `clone` are taken **unexpanded**, so a clone can override a single
variable and have every `${var}` reference resolve to the new value.

## Merge rules

- Scalars and lists overwrite.
- Maps merge recursively.
- Named sections (`checks`, `preflight`, `processes`, `rules`, `watches`)
  are maps keyed by name, so a child can override one field of one entry.
- Disable an inherited entry with `enabled: false`; delete it with
  `delete: true`. Both take the literals `true` or `false`: YAML 1.2 reads
  `no`, `yes` and quoted `"false"` as strings, and validation rejects them.
  Disabled checks do not run or appear as pending checks in service monitoring.
  Disable the [rules](rules.md) that read a disabled check too: validation
  refuses a rule that waits for it.
  A disabled `processes` selector stops identifying the service; when disabling
  or deleting leaves none, the service takes its process identity from the init
  backend. A clone can re-enable a disabled one with `enabled: true`, retaining
  the inherited selector fields
  through the whole clone chain.

## Per-host overrides (`<dir>.local`)

Every directory in `paths.services`, `paths.apps`, `paths.notifiers` and
`paths.watches` may have a sibling `<dir>.local`. Sermo loads it when it exists —
`services.local`, `apps.local`, `notifiers.local`, `watches.local`,
`networks.local`, `storages.local`, `mounts.local` — and folds each document onto
the one of the same `name:`:

```yaml
# /etc/sermo/services.local/prometheus.yml — this host moves a lot of data
name: prometheus
watches:
  alert-if-io-high:
    check:
      value: 838860800           # warning above 800 MB/s
      levels:                    # raise the error level with it
        error: { op: '>', value: 1677721600 }
```

The layer exists because a fleet's servers do not share one workload. Packaged
thresholds are chosen to be true everywhere, which on any individual host makes
some of them wrong; `<dir>.local` is where that host says so, once, without
editing a generated file.

It is discovered from the layout rather than registered in `paths`, and that is
deliberate: `sermo.yml` is regenerated wholesale by the deployment scripts, so an
override registered there would be de-registered by exactly the event this layer
exists to survive. Listing a `.local` directory in `paths` is rejected.

- **A document merges onto its base when one exists, otherwise it is loaded as an
  ordinary document.** One rule: `watches.local` can retune a generated watch and
  can add a host-only one.
- **The [merge rules](#merge-rules) above apply unchanged** — maps merge
  recursively, scalars and lists overwrite, `enabled: false` disables an
  inherited entry and `delete: true` removes it. A watch or notifier override
  whose own top level sets `delete: true` removes that whole watch or notifier
  from this host.
- **The override sits above the host document**, so the order is
  `defaults < catalog < host document < host override`.
- **It is taken unexpanded**, like `uses`/`clone`. Redefining one variable
  therefore reaches every `${var}` that reads it in the base document.
- **The merged result is fully validated.** An override cannot bypass an
  invariant, and `sermoctl config validate` names the `.local` file in the
  diagnostics of a service or app. A finding in a watch or notifier names its
  entry only.
- **Overrides target materialized instances, not templates.** A
  `services.local` document that sets `uses:` to an instance of a `%i` or `%n`
  catalog template keeps that instance available while its unit is
  stopped, exactly like a base service document. An `apps.local` document named
  after a version template (`php%v`) is rejected: override the materialized
  instance (`php8.4`) instead.
- **One override per name.** The four classified watch directories share a single
  namespace, so a watch may be overridden from any of their `.local` siblings —
  but only from one.
- **`templates.local` is the exception**: a template is a whole file with no named
  entries to merge, so `templates.local/<name>.yml` shadows the packaged template
  entirely rather than merging into it.

Worked examples (cloning, disabling, multiple instances) live in
[services](services.md#cloning). Catalog templates for installed
versions/instances use `%v`, `%n` and `%i`; see [versioned
services](services.md#versioned-services).

When simple `%v` or `%n` templates also have an active-slot binary without a
suffix, such as `php` next to `php8.4` or `python` next to `python3`, Sermo
materializes that unversioned entry automatically. Composite templates with
extra tokens do not infer an active slot from `versions.from`; declare
`versions.current_from` for compatibility entries such as `/usr/bin/java`
alongside Java version discovery. `current_from` may be a path or a list of
paths. Set `versions.unversioned: false` only when the marker-less or
`current_from` active slot should be ignored. A materialized name must not
collide with an explicit document in the same category; validation reports that
as a configuration error. When a template uses `${current}`, inventory listings
also mark a versioned entry as current when the active-slot wrapper and that
entry report the same `version_short`.

`versions.from` may be a backend-neutral path/list, or a map with `systemd` and
`openrc` branches. Map branches are exclusive: Sermo selects only the active
init backend from `engine.backend` or `SERMO_BACKEND`, falling back to detected
`${init}`. Catalog service templates should put tokens in `service:` instead;
active systemd/OpenRC units materialize their daemon instances for discovery.
When a configured service explicitly names a materialized instance in `uses:`,
that instance remains available while its unit is stopped or failed, or its
package is not installed, so validation and monitoring can report its state.
Linked apps own binary discovery and validation.

Use [`versions.require`](services.md#service-owned-discovery) to filter
discovered instances by the presence of a file. Supply one path or a nonempty
list of alternative paths. A configured instance named in `uses` can still be
monitored when its required file is missing. Invalid discovery settings fail
`sermoctl config validate` even if the template has no matches.

## Binary resource variables

Declare executable candidates as a normal variable and select them through
`preflight.binary`:

```yaml
variables:
  binary:
    - /usr/bin/php-fpm${version}
    - /usr/sbin/php-fpm${version}
preflight:
  binary: { type: binary, path: "${binary}" }
```

The resource preflight entry narrows `${binary}` to the first candidate matching
the declared type. `binary` requires a regular executable file; `file` requires
a regular file; `lockfile` requires a regular file; `pidfile` requires a
regular file; `socket` requires a Unix socket. If none currently matches, Sermo
keeps the first literal candidate — or the first candidate outright when every
one is a pattern — so the runtime preflight reports the bad path explicitly
instead of expanding to an empty string. Paths must be absolute after
templating.

A candidate may be a glob pattern (it contains `*`, `?` or `[`). A pattern
resolves to its lexically first match — with a resource preflight, its first
match of the declared type — so one rung covers every layout of a family
instead of naming each one. The library catalog leans on this for multi-arch
distributions:

```yaml
variables:
  binary:
    - /usr/lib64/libz.so.1                 # Gentoo, Fedora, RHEL, SUSE, Arch
    - "/usr/lib/*-linux-gnu*/libz.so.1"    # Debian/Ubuntu multi-arch triplets
    - /usr/lib/libz.so.1                   # Alpine and plain-lib layouts
```

### `${bindir}` search prefix

When the only difference between the candidates is the standard binary
directory, use the `${bindir}` prefix instead of listing them by hand. It
expands at load time into one candidate per standard search directory, in order:

```text
/usr/bin → /usr/sbin → /usr/local/bin → /usr/local/sbin
```

So `binary: ${bindir}/mysqld` is shorthand for:

```yaml
variables:
  binary:
    - /usr/bin/mysqld
    - /usr/sbin/mysqld
    - /usr/local/bin/mysqld
    - /usr/local/sbin/mysqld
```

`${bindir}` is a prefix, not a standalone value: always write `${bindir}/<name>`.
It composes with `${version}` templates (`${bindir}/php-fpm${version}`) and may
be mixed with explicit paths inside a list when a binary also lives outside the
standard directories. It expands in `variables`, `versions.from` (including
its `systemd` and `openrc` branches) and `versions.current_from`. The latter
accepts a path or a list of paths. Write out the paths in `versions.require`
because it does not expand `${bindir}`. When several binary candidates exist,
the first matching candidate in the list wins. For binaries
outside these four directories (e.g. `/opt/...`, `/usr/lib/...`), keep an
explicit path.

Use `variables.binary` plus an explicit
preflight entry for apps, daemons and services. Libraries use the same pattern
with `type: file`:

```yaml
name: glibc
variables:
  binary: /lib64/libc.so.6
preflight:
  file: { type: file, path: "${binary}" }
```

In this single-path form the check passes when `path` exists and is a regular
file. Add `non_empty: true` when a zero-byte file must fail too — useful for a
generated config or a certificate bundle that a failed build can leave empty:

```yaml
preflight:
  bundle: { type: file, path: /etc/ssl/certs/ca-bundle.crt, non_empty: true }
```

Command checks can declare variables too. `from: stdout` and `trim: true` are the
defaults; `default` is optional and otherwise empty, and a variable set under
`variables:` keeps its value in `${...}` references. When the command succeeds,
those values are also attached to the result `data`. The built-in `version` and
`version_short` command names already export `version` and `version_short`; a
`version` command also derives `version_short` from stdout, so only special
values need an explicit `export:`:

```yaml
preflight:
  api:
    type: command
    command: ["/usr/bin/tool", "api-version"]
    export:
      api: { regex: "API ([0-9]+)", default: "" }
```

## Variables

```yaml
variables:
  host: 127.0.0.1
  port: 8080
watches:
  http:
    check:
      type: http
      url: "http://${host}:${port}/health"
```

- Variables are flat literal strings; a value must not itself contain another
  `${var}` (but `${env:...}` is allowed — see below). Catalog version/instance
  templates may use their template placeholders such as `${version}` or `${n}`
  in path variables before materialization.
- Expansion is a single pass: any `${...}` left afterward is an undefined
  variable and a validation error.
- Numeric fields (`port`, `expect_status`) accept an int, a quoted string, or a
  `${var}`, and are parsed after expansion.

### Global custom variables (`defaults.variables`)

Declare variables once under `defaults.variables` and use them as `${name}`
**anywhere** values are expanded — every service, daemon and host `watches:`
entry:

```yaml
defaults:
  policy: { cooldown: 5m }
  # dry_run simulates automatic service, storage and watch actions without
  # executing service operations, hook/expand/kill actions, or non-console
  # notifications. Manual operator actions are unaffected. A target-level
  # dry_run setting overrides the default.
  dry_run: false

  variables:
    custom_var1: /opt/myapp
    custom_var2: 8443
    libdir: [/usr/lib64, /usr/lib]   # list = first existing path
```

- **Precedence:** a service's own `variables.X` wins over `defaults.variables.X`,
  which wins over the builtins (`${host}`, `${port}`, `${hostname}`, …). So a
  custom `host`/`port` overrides the builtin for every service that does not set
  its own.
- **Names:** must be unique (a duplicated YAML key is a load error) and must not
  be a **reserved name** — the selection keywords `all`/`none`/`default` and the
  runtime tokens `date`/`event`/`action` are rejected. `binary` is allowed; a
  list takes its first existing path, because `preflight.binary` narrows only
  candidates in a service's `variables`. Builtin
  names (`host`, `port`, …) are allowed and override the builtin (see precedence).
- Values support `${env:...}` and list-first-existing exactly like per-service
  variables. They cannot contain another `${var}` (no nesting), like any variable.
- An undefined `${custom_x}` is a validation error in services **and** watches.

### Secrets from the environment

`${env:NAME}` resolves to the environment variable `NAME` **anywhere** in the
config — service fields *and* the global blocks (notifier DSNs/webhooks and
tokens, the web credential file paths, …) — so secrets are never written in the
file:

```yaml
watches:
  api:
    check:
      type: http
      url: "https://api.example.com/health"
      headers:
        Authorization: "Bearer ${env:API_TOKEN}"   # read from the daemon's env

notifiers:
  ops:
    type: email
    dsn: "${env:SMTP_DSN}"
    from: sermo@example.com
    to: [ops@example.com]
```

- A shell-style default is supported: `${env:NAME:-fallback}` uses `fallback` when
  `NAME` is unset or empty.
- An unset variable expands to its default (or empty) and is **never** a
  validation error — but if it feeds a required field (a notifier `dsn`, the web
  `password_file`), that field then reads as missing. Run `config validate` with the
  same environment as the daemon (e.g. systemd's `EnvironmentFile`) to check the
  secrets resolve.
- Unlike `${var}`, `${env:...}` is resolved separately, so it also works in the
  global config (which has no `variables` section) and inside a variable's value.

## Validating

```sh
sermoctl config validate          # whole Sermo configuration
```

`config validate` exits `78` on a configuration error. See
[rules](rules.md) for what each section may contain.

Unknown top-level keys are errors in `sermo.yml`, in service and catalog
service documents and in host watch documents, as they are under `engine`,
`paths`, `defaults` and `web`, and in each `rules.<name>` and service
`watches.<name>` entry. The same holds inside a rule's conditions and `then`,
in `rule_window`, `policy`, `stop_policy`, `reload`, `version`, `config`,
`pidfile`, `socket` and `lockfile`, and in a watch's `metrics.<name>` block,
hooks and `expand`.
The exceptions are a notifier's entry, the entries of `checks`, `preflight` and
`commands`, a watch's `check:` (other than `db_queries`), and an inline
`failed`/`active` probe other than `command`, `metric` and `process`: a field they
do not read is not reported, except a watch setting written inside its `check:`,
which gives a [warning](#per-check-interval).
Everywhere else a misspelling is an error: `dryrun: true`, ignored,
would leave the service
performing real remediation, and a misspelt `for:` would let a restart act on
the first failing cycle.

## Diagnostics

`config validate` checks that the configuration is *well-formed*. When
`engine.diagnostics` is set, `sermod` also runs scheduled checks against the
**live host** and appends each snapshot to the log file.

Each JSON line includes `time` (RFC3339), `errors`, `warnings` and a `findings`
array. Every finding has `level` (`error` / `warning` / `info`), `scope` and
`message`. The checks cover:

- **Configuration** — every `config validate` issue (errors).
- **Interval alignment** — `interval`s of service checks that are **not a multiple
  of the service's `interval`** (or `engine.interval`) or below it, so they will be
  rounded (see [per-check interval](#per-check-interval)). A watch runs at its own
  `interval`, so none is reported.
- **Host resources** — things that service checks, service watches and host
  watches reference and that **do not exist on this host**:
  network interfaces (`net`, `route`), files/directories (`storage`/`count` checks,
  `file` watches), **mount points** (a `storage` check whose path's current
  mount state contradicts its `mounted` value: `mounted: true` on a path that is
  not mounted, or `mounted: false` on one that is; an unreadable mount table is
  reported as such), **block devices** (`diskio` names without a
  `/sys/class/block` entry; `hdparm`/`smart` device paths) and **kernel PSI**
  (a `pressure` check on a kernel without `/proc/pressure` — `CONFIG_PSI=n` —
  which reports the check unavailable). A path that cannot be looked up, such as
  one under a network mount that does not answer, is not reported as missing.
- **Locks** — malformed lock files under `<engine.runtime>/locks`.

Rotate and retain `engine.diagnostics` with your host's log tooling (see
[Rotating the export logs](#rotating-the-export-logs)); Sermo does not prune
that file.

To reclaim old state-database history intentionally, use:

```sh
sermoctl state compact                  # configured retention, then VACUUM
sermoctl state compact --before 720h    # also drop history older than 30 days
sermoctl state compact --before 2026-01-01T00:00:00Z
```

`state compact` runs the same consolidation and prune pass `sermod` runs on its
`engine.rollup_interval`, then checkpoints and vacuums the SQLite state database so
freed pages can return to the filesystem. `--before` additionally drops whatever
history remains older than an explicit cutoff, at every resolution; it must be a
positive duration or a non-future RFC3339 timestamp. A bucket that straddles the
cutoff is kept, so the cutoff never deletes samples newer than itself.
Explicit timestamps must fit the Unix-nanosecond range used by the event log;
out-of-range dates are rejected before maintenance starts.

When scheduled maintenance or a dashboard request removes events, `sermod`
also drops expired watch and application activity from memory. The
[`sermoctl state compact` command](cli.md#command-surface) runs in a separate
process. It leaves the running daemon's in-memory activity unchanged. Reload
an open dashboard tab to discard event pages cached before a cleanup elsewhere.
