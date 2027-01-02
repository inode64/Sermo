# Services

A catalog service is a reusable base definition for an application. A configured
service `uses` a catalog service and overrides only what differs. A service file
lives under `paths.services`, which is what marks it as a configured service — no
`kind:` is needed (see
[configuration](configuration.md): a document's kind is derived from its
location).

```yaml
name: apache-main
uses: apache
variables:
  health_path: /health
watches:
  restart-if-http-failed:
    check:
      url: "http://${host}:${port}${health_path}"
```

The packaged catalog covers common service families such as web servers,
databases, container runtimes, NFS/libvirt helpers, observability daemons such
as Rsyslog, and hardware/system services.
In the source tree this is `catalog/`; in packaged builds Sermo reads the catalog
directory compiled into the binary. Catalog profiles define variables,
preflight, processes, watches, stop_policy, remediation policy and rules so a
configured service usually only sets a few overrides. High-impact catalog
services such as databases, caches and queues may carry stricter local `policy`
settings than the global defaults, with longer cooldowns, rate limits and
backoff to avoid restart loops.

The packaged `snmpd` profile runs its unauthenticated local SNMP protocol
probe only when the first `rocommunity` line in `/etc/snmp/snmpd.conf` grants
the `public` community to localhost (no source, or a `default`/loopback one). An agent
that restricts v1/v2c to remote manager networks, or serves SNMPv3 users only,
skips that probe. Its init-state and process resource checks still run.
To probe a different community, override both the check’s `password` and its
`enable_if` condition. [Packaged snmpd profile](../catalog/services/snmpd.yml)

The `monit` profile checks its control interface with
`monit -B -c ${config} summary`. The native client reads the listener, TLS and authentication settings
from Monit's control file; override `config` when it differs from
`/etc/monitrc`. This avoids incomplete TLS connections from a plain TCP probe.
The check remains optional for installations without the HTTP interface and
keeps the watch name `port`. It checks that Monit answers, independently of the
health of the services Monit supervises. It does not change Monit's monitoring
modes or its service controls.

The `postgres_exporter` profile monitors the PostgreSQL exporter's init unit,
exact executable and user, and HTTP `/metrics` endpoint. Override `host`, `port`
and `user` when they differ from `127.0.0.1`, `9187` and `postgres_exporter`.
HTTP availability proves the exporter responds; PostgreSQL health belongs to
the database service's checks.

The `varnish_exporter` profile does the same for the Prometheus Varnish
exporter (`127.0.0.1`, `9131`, `varnish_exporter`), which serves Varnish Cache
through `varnishstat` and Vinyl Cache through `vinylstat`
(`-varnishstat-path`). The exporter keeps answering 200 when it cannot read the
stats tool, so the optional `stats-readable` check also requires
`varnish_up 1` in the body; its user must belong to the cache's group
(`varnish` or `vinyl`) to read the shared memory.

The `vinylncsa` profile restarts Vinyl Cache's request logger when its unit
stays inactive for three cycles: the cache keeps serving while the logger is
down, so only the request log would show it. Every instance runs the same
binary as the same user and is told apart by the pidfile it was started with
(`-P /run/<unit>.pid`, as the OpenRC script passes). A second instance, such
as an OpenRC `vinylncsa.backend` link that logs only failed backend fetches,
materializes from the `vinylncsa.%i` template: the base profile with the
instance's own unit and pidfile.

The profile assumes Gentoo, which runs the logger as `root`. On Debian set
`user: vinyllog` and `pidfile: /run/vinyl-cache/vinylncsa.pid`. A unit that
starts it without `-P` also needs its own `processes.main.cmd`.

The `dcc` profile accepts either `dcc` or `dccifd` as the systemd unit name;
on OpenRC it uses `dcc`. Its Unix socket remains the primary liveness check
alongside the init unit because the daemon's pidfile varies across packages.

## Contents

- [Categories](#categories)
- [Library services](#library-services)
- [Reload on config change (reload_on_change)](#reload-on-config-change-reload_on_change)
  - [Native reload (reload:) — when the init can't, Sermo can](#native-reload-reload--when-the-init-cant-sermo-can)
- [App dependencies (apps)](#app-dependencies-apps)
- [Metadata fields](#metadata-fields)
  - [Built-in variables](#built-in-variables)
  - [OS-specific blocks (os:)](#os-specific-blocks-os)
  - [control: libvirt — QEMU/libvirt virtual machines](#control-libvirt--qemulibvirt-virtual-machines)
  - [control: docker — Docker containers](#control-docker--docker-containers)
  - [Verified restart](#verified-restart)
  - [also_service — auxiliary init units](#also_service--auxiliary-init-units)
  - [also_apply — cascade to other services](#also_apply--cascade-to-other-services)
  - [Serializing related operations (operation_group)](#serializing-related-operations-operation_group)
  - [processes: by executable or cmdline](#processes-by-executable-or-cmdline)
  - [Stopped-state invariants (stop_policy)](#stopped-state-invariants-stop_policy)
  - [Stray processes](#stray-processes)
  - [Session closes](#session-closes)
  - [pidfile: and pidfiles: shorthand (selectors + health checks)](#pidfile-and-pidfiles-shorthand-selectors--health-checks)
  - [socket: shorthand (gated health check)](#socket-shorthand-gated-health-check)
  - [lockfile: shorthand (gated health check)](#lockfile-shorthand-gated-health-check)
- [Versioned services](#versioned-services)
  - [Integer and instance placeholders](#integer-and-instance-placeholders)
  - [Composite names with a separator (%s)](#composite-names-with-a-separator-s)
  - [Service-owned discovery](#service-owned-discovery)
  - [Optional components (enable_if)](#optional-components-enable_if)
  - [Variables read from a config file (from_file)](#variables-read-from-a-config-file-from_file)
  - [Listing installed applications](#listing-installed-applications)
- [Service unit](#service-unit)
- [Cloning](#cloning)
- [Multiple instances of one application](#multiple-instances-of-one-application)
- [Catalog health policies](#catalog-health-policies)
- [Disabling and deleting inherited entries](#disabling-and-deleting-inherited-entries)
- [Monitoring flag](#monitoring-flag)
- [Blocking operations while clients are connected](#blocking-operations-while-clients-are-connected)
- [Long-running database statements](#long-running-database-statements)
- [Saturated servers](#saturated-servers)
- [Binary log size](#binary-log-size)
- [MariaDB and MySQL replication watch](#mariadb-and-mysql-replication-watch)
- [PostgreSQL replication watches](#postgresql-replication-watches)
- [Exim hints database maintenance](#exim-hints-database-maintenance)
- [Exim mail-volume alerts](#exim-mail-volume-alerts)
- [Grafana Alloy saturation restarts](#grafana-alloy-saturation-restarts)
- [File-descriptor alerts (restart-if-fds-high)](#file-descriptor-alerts-restart-if-fds-high)
- [Auxiliary commands](#auxiliary-commands)

## Categories

Catalog documents are grouped by the subdirectory they live in under the
packaged catalog root:

```text
catalog/
  services/   # long-running services (apache, nginx, mariadb, ...)
  apps/       # installed tools/runtimes (java, perl, sqlite, go, git, ...)
  libs/       # shared libraries used as restart triggers (glibc, pam)
  patterns/   # output-analysis rule sets referenced by a check's analyze: block
```

The directory sets the catalog category (`service` / `app` / `library` /
`patterns`) and therefore the document's kind (`service` / `app` / `lib` /
`patterns`), so a top-level `kind:` is redundant and omitted; files placed
directly in the packaged catalog root are rejected. Use one YAML file per catalog
document: one service, app, lib or pattern in each file.
`sermoctl services catalog`, `sermoctl apps` and `sermoctl libs` list each
category, showing which are installed, the version their version command
reports, and whether they resolve without error (add `all` to include the
not-installed). Plain `sermoctl services` lists the configured service instances
(under `paths.services`) instead — see [cli.md](cli.md#configured-services).
`sermoctl patterns catalog` lists every pattern set and its rule count, and
`sermoctl patterns` only the sets configured services use (see the `analyze:`
block in [rules.md](rules.md)).

Catalog documents may declare `aliases: [...]` for distro or package names that
operators naturally type. For example, the canonical catalog service
`name: apache` can carry aliases such as `apache2` and `httpd`, so a configured
service may write `uses: apache2` while resolving to the same catalog profile. A
configured service may also declare aliases; `sermoctl` normalizes those aliases to
the canonical configured service name before status, start, stop, restart,
reload, monitor, SLA and process/lock commands. Catalog aliases are also usable
as service names only in the conservative one-service case where a configured
service has the same name as the catalog service, such as `name: smb`,
`uses: smb`, with catalog alias `samba`.

The SSH profile opens one connection per cycle to verify the SSH banner. That
probe also verifies the TCP listener; adding a separate TCP check doubles
unauthenticated connections and the corresponding sshd log entries.

The `systemd-machined` profile skips D-Bus introspection while systemd
reports the service idle behind its active socket. A running daemon must
own `org.freedesktop.machine1` and expose its manager interface.

### InfluxDB 2

The required configuration check runs `influxd print-config` as the service
user. It reads `/etc/influxdb2/config.toml` or, when that file does not exist,
`/etc/influxdb/config.toml`, which the InfluxData packages write. Set
`variables.config` when the daemon reads another file. Sermo passes that
path as `INFLUXD_CONFIG_PATH` and requests only `http-bind-address` to keep
other settings out of the output. InfluxDB 2.7 accepts a missing file and
uses defaults, so a separate required preflight checks that the file exists
and is non-empty. The parser cannot catch every invalid setting or reproduce
extra flags supplied by the init service.

Before upgrading from 1.x, lock the service and plan the data and client
migration. A healthy 2.x endpoint can serve a different store. Keep the 1.x
package and its own `influxd config -config` preflight until migration.

### GlusterFS thin arbiter

The `gluster-ta-volume` profile requires a non-empty volume file at
`/var/lib/glusterd/thin-arbiter/thin-arbiter.vol`. Override `variables.config`
when the systemd unit uses another path. Installing the GlusterFS binary alone
does not configure the arbiter; Sermo blocks operations that require preflight
when this file is missing or empty. `sermoctl repair` does not generate it.

The packaged arbiter unit and `glusterd` both use port 24007. Check the listening
addresses and the clients' arbiter endpoint before configuring them on one host.
Changing only the arbiter's listening port does not update its clients. The
profile monitors the arbiter unit; an active unit does not establish volume
quorum or replication health. Follow the
[GlusterFS thin-arbiter setup](https://docs.gluster.org/en/latest/Administrator-Guide/Thin-Arbiter-Volumes/)
for the storage configuration.

## Library services

A library service describes a shared library so configured services can restart
when it is upgraded. It only needs identity plus the file to watch:

```yaml
name: glibc
display_name: "GNU C Library"
description: "Standard C library (libc)"
variables:
  binary: "/lib64/libc.so.6"        # the file watched for changes (and its version)
preflight:
  file: { type: file, path: "${binary}" }
```

Set a top-level `interval` on an app or library profile to override the global
`engine.artifact_interval` (default `5m`) used for artifact inspection.
For processes that still map an older library after an update, use the opt-in
[`stale_libraries` check](configuration.md#stale_libraries--processes-using-replaced-shared-libraries).
It inspects running mappings and also detects updates made before Sermo started.
When a service subscribes through `restart_on_change.libraries` (and its
`version` gate is not `false`), Sermo also adds that library file as a required
preflight check for start, restart, reload, resume and repair; a missing, non-regular
or empty library file blocks the operation. A subscribed library with no
installed candidate on the host is skipped, like an app that is not installed:
no restart rule and no preflight. A catalog profile can therefore list every
security-relevant library its daemon may load (the php-fpm, nginx, Apache,
Exim, Dovecot and ProFTPD profiles do), and a library installed later is picked
up at the next configuration load. The OpenSSH profile lists only what its
listener maps: a restart keeps every session, and each new connection already
runs a freshly executed process that loads the updated libraries.

A configured service (or catalog service definition) opts in with
`restart_on_change`. Packaged catalog services that link versioned apps declare
the app form by default; custom services can use the same shape. `paths` is for
configuration files that require a full restart rather than a reload:

```yaml
restart_on_change:
  config: true
  version: true
  paths:
    - ${config}
  libraries: [glibc, pam]
  apps:
    containerd:
      level: minor
  messages:
    path: "${display_name} will restart after config change: ${change.path}"
    app: "${display_name} will restart after version change of ${change.app}: ${change.old_version} -> ${change.new_version}"
```

On resolution this desugars into one remediation rule per path that restarts the
service when that config path changes, one rule per library that restarts the
service when that library's file changes, and one rule per app that restarts the
service when the linked app's version changes at the selected level. Each
generated rule alerts first, inheriting the normal rule/global notifiers, then
runs the restart action through the safe operation engine:

```yaml
rules:
  restart-on-change-config-1:
    type: remediation
    if: { changed: { path: /etc/containerd/config.toml } }
    then:
      actions:
        - type: alert
          message: "containerd will restart after config change: ${change.path}"
        - type: restart
  restart-on-change-glibc:
    type: remediation
    if: { changed: { library: glibc, path: /lib64/libc.so.6 } }
    then:
      actions:
        - type: alert
          message: "containerd will restart after library change: ${change.library} (${change.path})"
        - type: restart
  restart-on-change-containerd-version:
    type: remediation
    if: { changed: { app: containerd, level: minor } }
    then:
      actions:
        - type: alert
          message: "containerd will restart after version change of ${change.app}: ${change.old_version} -> ${change.new_version}"
        - type: restart
```

The daemon samples these paths and linked app versions at `engine.artifact_interval`
(or the applicable local `interval`). A service may evaluate rules more often,
but it reuses that sample; detection is therefore delayed by at most one artifact
cadence plus one scheduler tick.

The optional `config` and `version` booleans are inherited permissions. When
absent they default to allowed, preserving the current service behavior.
`config: false` suppresses generated `paths` restart rules. `version: false`
suppresses generated `apps` and `libraries` restart rules. Global defaults may
set only these two booleans:

```yaml
defaults:
  restart_on_change:
    config: false
    version: true
```

A catalog service or configured service may override either flag in its local
`restart_on_change` block.

### Turning restart-on-update off per host

Four mechanisms restart or reload a service when something it depends on
changes or it nears its open-files limit. Each has a permission gate, and every
gate is settable per host:

| Mechanism | Trigger | Gate | Notifies |
|---|---|---|---|
| `restart_on_change` | app version, library, config path | `config:` / `version:` | yes — alert, then restart (app version and library changes are graded `warning`) |
| `reload_on_change` | config path | `config:` | **no** — reload only, no alert action |
| [`restart_on_stale_binary`](configuration.md#stale_binary--service-running-a-replaced-binary) | binary replaced on disk | the flag itself | yes — alert, then restart (graded `warning`) |
| [`restart_on_fds_high`](configuration.md#fds--descriptors-against-the-process-limit-fds_limit) | a process above `fds_limit` of its open-files limit for 3 minutes | explicit `true` (default `false`) | yes — alert; restart only when enabled |

A service whose restart you turn off this way shows `maintenance_pending` instead
of `restart_required` while it runs the old files, until
`engine.restart_overdue_after` passes (see [services waiting for a
restart](configuration.md#services-waiting-for-a-restart)).

Two levels of granularity, both on the host, neither requiring a catalog edit:

```yaml
# /etc/sermo/sermo.yml — the whole host
defaults:
  restart_on_change: { version: false }   # no version-driven restarts here
  reload_on_change:  { config: false }    # no config-driven reloads either
  restart_on_stale_binary: false
```

```yaml
# /etc/sermo/services/nginx.yml — just this service, on this host
name: nginx
uses: nginx
restart_on_change: { version: true }      # …except nginx
```

The merge is **deep**, which is what makes the host level usable: setting only
the gate in `defaults:` folds into the catalog's block instead of replacing it,
so the `paths`, `apps` and `messages` the catalog ships survive. Precedence is
`defaults:` < catalog < the host's per-service file — see
[Resolution order](configuration.md#resolution-order). A scalar the catalog sets
explicitly (as the `docker` and OVS profiles do for `restart_on_stale_binary`)
therefore beats a host-wide default; override it in the per-service file
instead.

Global `defaults:` accepts **only the gates**, never `paths`/`apps`/`libraries`/
`messages`: a host decides *whether* these restarts happen, the catalog decides
*what* triggers them.

`messages` is optional and local to the service or catalog service. It accepts
`path`, `app` and `library` templates. The templates are expanded like normal
service strings first (`${display_name}`, `${config}`, …), then rule runtime
placeholders such as `${change.path}`, `${change.app}`, `${change.old_version}`
and `${change.new_version}` are filled when the alert is emitted.

The restart runs through the normal safe engine (guards, cooldown, max_actions),
and the change is acknowledged once the restart succeeds, so it fires once per
upgrade rather than every cycle. Referenced library names must be `library`
services. Referenced app names must also appear in the service's `apps:` list,
and the app must provide a `version` preflight command. App levels are
`major`, `minor` and `patch` (default for the short form `apps: [containerd]`).
If the app binary or version command is broken, Sermo treats the version sample
as invalid, does not update the version baseline, and does not restart the
service.

## Reload on config change (`reload_on_change`)

Many services re-read their configuration **without a restart** — systemd
(`systemctl daemon-reload`), nginx (`nginx -s reload`), named (`rndc reload`),
rsyslog, … `reload_on_change` watches config files/directories and, when one
changes, runs the **reload** action instead of a disruptive restart:

```yaml
# catalog/services/systemd.yml
reload:
  command: ["systemctl", "daemon-reload"]
  when: always
reload_on_change:
  paths: [/etc/systemd/system, /lib/systemd/system]
```

On resolution this desugars into one remediation rule per path:

```yaml
rules:
  reload-on-change-1:
    type: remediation
    if: { changed: { path: /etc/systemd/system } }
    then: { action: reload }
```

Note the single action. Unlike `restart_on_change`, the generated rule carries
**no `alert` action, so a reload sends no notification** — it is recorded as an
operation-result event and nothing more. That is deliberate for a non-disruptive
reload; if you want to be told, add your own alert rule on the same `changed:`
condition. Set `reload_on_change: { config: false }` to suppress the generated
rules entirely, per service or per host.

By default, a reload keeps the running code, so it does not consume a pending
`restart_on_change` target. When a package upgrade changes both a reloaded config
file and a library, the reload runs and the restart follows once the cooldown
ends. When the upgrade replaced the daemon's own executable, an automatic reload
is held instead (`reload withheld: …`, a `suppressed` event): it would make the
old process load the installed version's modules, which kills Apache
(`mod_rewrite.so: undefined symbol`). The `restart-on-stale-binary` restart
renews the daemon and picks up the configuration. A manual `sermoctl reload`
is not held, and neither is a reload when only helpers beside the daemon were
replaced.

The **`reload`** action runs through the same safe engine as restart but in
place: it runs **preflight first** (so an invalid config — caught by the
service's `config` check — blocks the reload), reloads, then verifies health.
`reload` is also a valid rule action on its own (`then: { action: reload }`) and
is blocked by guards that list `reload`, like any other service action.

PHP-FPM re-executes the installed binary on USR2. Its profile declares
`reload.on_upgrade: true`. With this setting, a remediation rule whose sole
condition is a changed app or library, or a failed `stale_binary` or
`stale_libraries` check, uses reload for its restart action. This includes
existing instance rules and preserves their windows, guards and cooldowns.
Service failure still uses its configured recovery. A reload waits within the
operation timeout for a trusted running process, the installed executable and
clean library mappings before acknowledging the upgrade; one that runs out of
time names what it was still waiting for. Configure this only for a reload that
re-executes the program and drains its old workers.

**What "reload" runs.** By default it is the backend per-unit reload —
`systemctl reload <unit>` (which runs the unit's `ExecReload`, e.g. `nginx -s
reload`) or OpenRC's init-script `reload`. A catalog service can override this with
**`reload.command`** when the reload is not a per-unit operation — systemd
itself reloads with `systemctl daemon-reload`, not `systemctl reload systemd`:

```yaml
reload:
  command: ["systemctl", "daemon-reload"]
  when: always
```

If the init backend reports no reload support and the service has no valid
`reload.command` or `reload.signal` fallback, Sermo rejects the `reload` action
before execution. The CLI reports the unsupported reload and the web UI disables
the reload button through `can_reload=false`.

### Native reload (`reload:`) — when the init can't, Sermo can

Some services reload in place (e.g. `sshd`, `snmpd`, `proftpd` and `prometheus`
re-read their config on **`SIGHUP`**) but their **systemd** unit defines
**no `ExecReload`**, so `systemctl reload <unit>` fails — even though the service
itself supports it (the same service under OpenRC usually does reload, via an
init-script `reload()` that sends the signal). The `reload:` block closes that
gap: it declares a **native reload** Sermo performs itself, by signalling the
service's main process or running a command.

```yaml
reload:
  signal: HUP        # send this signal to the main process (HUP, USR1, USR2, …)
  when: auto         # auto (default): use the init's reload if the unit/script
                     #   has one, otherwise do this; always: never use the init,
                     #   always do this
# or, instead of a signal, a command:
reload:
  command: ["nginx", "-s", "reload"]
  when: auto
```

To replace an inherited `command` with a signal, set `command: null` beside
`signal`; validation rejects both together.

- **`when: auto`** (default) asks the backend whether it can reload — systemd's
  `CanReload` (the unit has an `ExecReload`), or an OpenRC init script that
  defines `reload`. If it can, the init reload runs; if it can't, Sermo runs the
  native reload. So the *same* catalog service definition reloads correctly on a host
  whose unit exposes reload **and** on one whose unit doesn't.
- **`when: always`** always runs the native reload and never the init's — the
  right choice for reloads that are not per-unit operations. A bare
  `reload: { command: [...] }` defaults to `when: auto`, so set `when: always`
  when the command must always run.
- **Signal target.** The signal goes to systemd's `MainPID`, or — on OpenRC, or
  any unit with no MainPID — to the PID in the service's `pidfile:`. The pidfile
  fallback is only used when that PID also matches a `processes:` selector with
  exact `exe` and `user`; a stale pidfile must not signal an unrelated process.
  `MainPID` is held to the same selector when the service declares one, and
  otherwise must sit in the unit's own control group, so a PID recycled after
  the daemon died is never signalled. A signal reload with neither target
  available fails. Services without pidfile
  metadata reload by signal only on systemd; on OpenRC they rely on the init
  script's own `reload` (`when: auto`).

#### Catalog author checklist: init scripts and fallbacks

Before shipping or changing a catalog service with `reload.signal`, verify every
init backend listed in `service:` and every fallback Sermo may use. Do not check
only the platform where the profile was first written.

1. Inspect the real packaged init definitions. For OpenRC, read
   `/etc/init.d/<unit>` and the matching `/etc/conf.d/<unit>`; for systemd, read
   the unit and its reported reload/PID metadata.
2. Record whether the init backend can reload by itself. With `when: auto`, Sermo
   prefers the backend reload when systemd reports `CanReload=yes` or the OpenRC
   script defines `reload()`. If a host lacks that path, Sermo's native fallback
   must still be safe.
3. For any OpenRC-capable `reload.signal`, declare a canonical `/run/...`
   `pidfile:` candidate and a `processes:` selector with exact `exe` and `user`.
   The executable must be the resolved `/proc/<pid>/exe` path (usually through
   the linked app's binary variable), and the user should be a service variable
   so local packaging differences can override it.
4. If OpenRC scripts differ by distribution, encode the real pidfile candidates
   as a list or an `os:` branch. Do not ship a single path that was verified on
   only one distro.
5. If a backend has no pidfile or no trustworthy `exe` plus `user` identity, do
   not rely on `reload.signal` for that backend. Use an argv `reload.command`, or
   rely only on the init backend's reload when every configured backend validates.
6. Run the catalog validation tests for both init backends before release.

For example, inspect the installed nginx unit and the paths it uses.
Adjust the binary and pidfile paths to match your package. Gentoo typically
uses `/run/nginx/nginx.pid`.

```bash
case "$(sermoctl backend)" in
  systemd)
    systemctl cat nginx.service
    systemctl show -p CanReload -p MainPID -p PIDFile -p User nginx.service
    ;;
  openrc)
    sed -n '/^reload()/,/^}/p' /etc/init.d/nginx
    grep -E '^(command|command_user|pidfile|.*PIDFILE)=' /etc/init.d/nginx /etc/conf.d/nginx
    ;;
esac
readlink -f /usr/sbin/nginx
namei -l /run/nginx.pid
```

Run the catalog checks for both backends from the repository root.

```bash
go test ./internal/config -run 'TestRealCatalog(AllServicesValidate|ReloadServicesResolve)$' -count=1
```

The reload path chosen by the backend or by `reload:` is what the **`reload`
action**, `reload_on_change`, the `sermoctl reload <svc>` command and the web UI
reload button all run. It is a service-control concept: it applies to services,
not to host watches, which observe host metrics and fire hooks rather than
reload a unit.

## App dependencies (`apps`)

A service can link one or more **apps** from `catalog/apps` (java, openssl,
perl, …). An app owns the tool's **binary**, **health** and **version** checks.
Link them with `apps:`:

```yaml
# catalog/services/tomcat.yml — Tomcat runs on the JVM
apps: [java, "tomcat-${version}"]
```

On resolution each linked app's preflight checks are injected into the service's
preflight under keys namespaced by the app name (`<app>-<check>`), carrying the
app's own `variables.binary` path, health probe and version command. Link an app
only when the service action itself requires it. For example, Backrest can be
monitored and restarted without `restic`; `restic` is required by a backup
operation, which reports its own error if the binary is absent. Likewise,
Samba's `winbindd` belongs in an `enable_if`-guarded process/watch, not in
`apps`, because it depends on the host's Samba configuration. A client a profile
runs only to probe its daemon is a variable, not a linked app: `syslog-ng`
declares `ctl_binary: ${bindir}/syslog-ng-ctl` for its control-socket probe and
`ovsdb-server` declares `ovsdb_client_binary`, so a client that cannot load a
library never blocks a restart of the daemon. `ovsdb-tool` stays linked because
`ovs-ctl` creates or converts the database with it on start.

When a service links several required apps, each one's checks stay distinct:

```yaml
preflight:
  java-binary:  { type: binary, path: /usr/bin/java }
  java-version: { type: command, command: ["/usr/bin/java", "-version"] }
```

App variables are also available to the service. They are always exposed with a
normalized app-name prefix (`${java_binary}`, `${php_fpm_binary}`, ...). If the
service links exactly one app, those variables are additionally available without
the prefix as defaults, so service-specific checks can use `${binary}` while the
app keeps ownership of the actual path. Local `variables:` entries on the catalog
service or configured service override either form; when several apps are linked,
use the prefixed names.

Because they run in **preflight**, a missing or wrong-version runtime fails the
service's preflight, which **blocks start/restart/reload/resume/repair** (a
preflight-failed operation never executes the action) — you do not start,
restart, reload or resume a service whose runtime is absent.
The link is many-to-many: a service lists several apps, and one app is shared by
every service that lists it. Validation reports an `apps:` entry that does not
resolve to a catalog app, so dangling runtime links are caught before deployment.
The service keeps its own `variables.binary`,
`version` and `config` checks (the **config** test is always service-specific,
never moved to an app). Referenced names must be `app` services.

## Metadata fields

A catalog service or configured service may carry optional human-facing metadata:

```yaml
name: mariadb
display_name: "MariaDB"      # pretty label; falls back to name when absent
description: "..."           # free-text note; shown verbatim, nothing when absent
category: "database"         # optional WebUI grouping/filter label
type: "database"             # optional free-form classification; recorded, not acted on
```

These fields are optional and behave differently when missing:

- **`display_name`** is the label used wherever Sermo shows the catalog entry to
  a human (e.g. `sermoctl services catalog`, `sermoctl apps` and the Web UI). When it is
  absent or blank, Sermo falls back to `name`. Set it only when it adds something
  over `name` — a proper brand (`MariaDB`, `PostgreSQL`, `OpenSSH`) or a version
  (`PHP-FPM 8.3`). If the display name would just repeat `name`, leave it out and
  let the fallback apply.
- **`description`** is an optional free-text note. It has **no fallback**: when it
  is absent, nothing is shown for it — Sermo never substitutes `name`. Use it for
  a real sentence, not a restatement of the name.
- **`category`** groups and filters Services, Installed applications and
  Installed libraries in the WebUI. When absent or blank, services use
  `service`, apps use `app` and libraries use `library`.
- **`type`** is an optional free-form classification label (e.g. `database`,
  `cache`, `queue`, `webserver`, `appserver`, `tunnel`) used in the catalog to
  organize entries. It is recorded but **not currently consumed** by the engine
  and has no effect on monitoring, grouping or remediation.

`display_name`, `description` and `category` must be strings if present;
validation rejects non-string values.

A catalog service may also list its configuration files in `config_files`. Only
`sermoctl wizard service` reads it: it offers a watch on the listed files that
exist on the host.

### Built-in variables

The variables in the table below are always available during resolution
**without being declared** under `variables` — so a catalog service can parameterize
human-facing strings (and paths) instead of hardcoding them:

```yaml
rules:
  block-restart-during-maintenance:
    type: guard
    blocks: [restart, stop]
    then:
      action: block
      message: "${display_name} maintenance is active" # → "MariaDB maintenance is active"
variables:
  binary: "/usr/bin/qemu-system-${arch}"             # → /usr/bin/qemu-system-x86_64
preflight:
  binary: { type: binary, path: "${binary}" }
```

An explicit `variables` entry of the same name takes precedence over a
built-in resolved per service. `${arch}`/`${os}` are baked **on load**
(everywhere — variable values and app discovery paths included), so a variable
cannot override them; the rest resolve per service, and
the runtime ones (`${date}`/`${event}`/`${action}`) only in rule `message:`
strings. The `SERMO_ARCH` / `SERMO_OS` / `SERMO_HOST` / `SERMO_HOSTNAME` /
`SERMO_INIT` / `SERMO_USER` environment variables override the matching built-in
(handy for testing or building config off-host).

`${user}` is a config-load built-in. It uses `SERMO_USER` when set, otherwise
the user running Sermo. It is intentionally separate from the runtime
`engine.user_lookup` resolver used for process selectors and `kill_only_if`; set
`SERMO_USER` when you need `${user}` to be deterministic while generating or
validating config off-host.

| Variable          | Value                                          | Resolved        |
|-------------------|------------------------------------------------|-----------------|
| `${name}`         | the resolved service name                     | resolution      |
| `${display_name}` | the display name (falls back to name)          | resolution      |
| `${service}`      | the primary unit name for the active backend   | resolution      |
| `${host}`         | hostname (`SERMO_HOST` override)               | resolution¹     |
| `${hostname}`     | short hostname (`SERMO_HOSTNAME`)              | resolution⁵     |
| `${init}`         | detected init system (`SERMO_INIT`)            | resolution      |
| `${user}`         | Sermo's user (`SERMO_USER` override)           | resolution⁴     |
| `${pidfile}`      | conventional `/run/<unit>.pid`                 | resolution⁴     |
| `${port}`         | the top-level `port:` field (when set)         | resolution³     |
| `${arch}`         | machine architecture (`SERMO_ARCH`)            | load (baked)    |
| `${os}`           | os-release id (`SERMO_OS`)                     | load (baked)    |
| `${date}`         | event timestamp (RFC3339)                      | runtime²        |
| `${event}`        | the firing rule's name                         | runtime²        |
| `${action}`       | the action taken (restart/start/stop/reload/resume) | runtime²        |

¹ `${host}` only applies when the service does not define a `host` variable (a
bind address like `127.0.0.1`); an explicit `host` always wins.

⁵ `${hostname}` is the **short** hostname — the first label before the first dot
(`node1` on `node1.example.com`) — distinct from `${host}` (which keeps the full
detected hostname / bind-address fallback). Use it for systemd instance units
keyed by host identity, e.g. `service: "ceph-mon@${hostname}"` → `ceph-mon@node1`.
For numeric multi-instance services (e.g. one OSD per device) use a `%n` service
template whose `service:` carries `${n}`. Sermo materializes `ceph-osd-0…N` from
active units such as `ceph-osd@0.service`, then links the generic `ceph-osd` app
for binary validation. An explicit `hostname` variable (or `SERMO_HOSTNAME`)
wins.

⁴ `${user}` and `${pidfile}` are fallbacks: a service's own `user` (a service
account such as `www-data`) or `pidfile` variable always wins. Put the pidfile
variable in the service-level `pidfile: "${pidfile}"`, and use `user: "${user}"`
inside any `processes:` selector that should be tied to the service account.

Runtime paths in Sermo config use the canonical `/run` spelling. Do not write
new `/var/run` pidfiles, sockets or lockfiles in catalog services, generated
services or examples. Linux keeps `/var/run` as compatibility for `/run`, and
older init scripts, service managers or packaged configs may still report that
spelling; detected paths should be normalized to `/run/...` before they are
committed to config.
Before adding a new runtime path, check whether it or a parent directory is a
symlink (`readlink -f <path>` or `namei -l <path>`), then record the canonical
target path rather than the alias.

² `${date}`/`${event}`/`${action}` are substituted when the worker emits a rule
message, so they belong in `message:` strings — e.g.
`message: "[${host}] ${service}: ${event} → ${action} at ${date}"`. Elsewhere they
stay literal.

³ `${port}` mirrors a top-level `port:` field on the configured service (or catalog
service), so an instance can set its listen port once and have every `${port}`
reference resolve to it:

```yaml
name: db-inst2
uses: dbserver
port: 3307          # → ${port} everywhere in the catalog service
```

It replaces the `variables.port` that the service inherits from its catalog
service, its clone source, a linked app or `defaults.variables`; a
`variables.port` in the same document wins over it. Unlike the other built-ins it
has **no fallback**: declare one of the two wherever `${port}` is used, or
resolution reports `${port}` as undefined. This is the first-class equivalent of
putting `port` under `variables:` (as the multi-instance example below still
shows).

### OS-specific blocks (os:)

Beyond the `${os}` string, an `os:` key anywhere in a document selects a whole
sub-block by OS. The block for the detected OS (or a `default` block) is merged
into its parent and the rest discarded — at load, before resolution. It is not
limited to the service block; use it in checks, processes, policy, variables, anywhere:

```yaml
service:
  os:
    gentoo: { systemd: [apache],  openrc: [apache]  }
    debian: { systemd: [apache2], openrc: [apache2] }

watches:
  http:
    check:
      type: http
      timeout: 5s          # kept for every OS
      os:
        gentoo: { url: "http://localhost/gentoo-health" }
        debian: { url: "http://localhost/debian-health" }

policy:
  os:
    debian:  { cooldown: 1m }
    default: { cooldown: 9m }   # used when the OS has no branch
```

Siblings of `os:` are preserved and the selected branch merges over them. `os` is
reserved as a selector key wherever its value is a map, except a comparison: a
map with `op` or `value` stays an ordinary field, so an assertion on a probe
field named `os` survives, as in `expect: { os: { op: "==", value: linux } }` on
a `syncthing` check or the same under `expect_json`. A host watch cannot be
named `os` either.

A branch may also be a **list or scalar** instead of a map. When `os:` is the only
key in its parent, the selected branch *replaces* the value (rather than merging),
which is handy for OS-specific candidate lists such as pidfile paths:

```yaml
pidfile:                        # the resolved value becomes the OS's list
  os:
    fedora: [/run/postgres.pid]
    gentoo: ["/run/postgres${port}.pid", /run/postgres.pid]
    default: [/run/postgres.pid]
```

The service-level `pidfile:` accepts a single path or a **list of candidates**.
Discovery tries them in order and uses the first that points at a running
process, so per-OS or versioned pidfile locations all resolve without personal
config. Use `pidfiles:` instead when one service intentionally owns several
resident processes that each have their own pidfile.

The `rest-server` profile discovers its resident process using the linked
application's `rest_server_binary` and an exact `user` (default `root`), including
on OpenRC installations without a pidfile. Set `variables.user` to the account
that runs your instance; set `variables.rest_server_binary` when it lives outside
the discovered binary directories. Both values must match for process and FD
metrics to be attributed to the service.

For oneshot services that do not keep a resident process (for example firewall
loaders or SNTP), set `processes: {}` explicitly. That prevents Sermo from deriving a
process selector from init metadata and keeps the WebUI from showing CPU/memory
process totals for a service that cannot have them.

This also omits the generated file-descriptor and stale-binary checks and rules. An
`expect: active` service check is appropriate only if the unit remains active
after completing. A systemd oneshot skipped by `Condition*` can be inactive
without failing; monitor its result with a read-only host watch instead:

```yaml
name: boot-task-result
interval: 5m
check:
  type: command
  command: [systemctl, show, boot-task.service, "--property=LoadState,Result"]
  expect_stdout:
    op: "=~"
    value: '^(LoadState=loaded\nResult=success|Result=success\nLoadState=loaded)$'
  timeout: 5s
```

This checks the last result, not whether the task has ever run or how recently
it completed. `LoadState=loaded` also ensures a removed unit fails the check,
even if systemd still reports its default `Result=success`.

When a timer schedules the oneshot, make the **timer** the controlled unit: it
is what an operator enables, starts and stops, and it stays `active` between
runs, so the `service` check and start verification apply to it. Read the
oneshot's last result with the same `command` check as a service watch, and
watch the freshness of whatever the task writes to prove it keeps running. The
`logrotate` profile is the reference: `logrotate.timer` is the service, a
`last-run` watch reads `logrotate.service`'s result, a monitor-only `file` watch
alerts when the state file is older than two scheduled runs, and the config
preflight runs `logrotate --debug` so a broken file under `/etc/logrotate.d` is
reported before the night it is skipped. OpenRC installations run logrotate from
`cron.daily` and have no unit, so the profile declares none for that backend.

### `control: libvirt` — QEMU/libvirt virtual machines

A service can be controlled as a libvirt/QEMU virtual machine instead of a
systemd/OpenRC unit:

```yaml
name: vm-web01
control:
  type: libvirt
  uri: qemu:///system
  domain: web01
  socket: /run/libvirt/libvirt-sock     # or /run/libvirt/virtqemud-sock on modular libvirt

watches:
  vm:
    check:
      type: libvirt
      socket: /run/libvirt/libvirt-sock
      query: qemu:///system
      params: { domain: web01 }

processes:
  main:                                 # observe-only: libvirt owns the guest
    cmd: '^\S*qemu-system\S* -name guest=web01,.*$'
    delegated: true
```

`control.domain` is the libvirt domain Sermo operates. `uri` defaults to
`qemu:///system`; `socket` defaults to `/run/libvirt/libvirt-sock` unless `host`
is set for a remote libvirt TCP connection. Modular libvirt deployments often
expose QEMU domains through `/run/libvirt/virtqemud-sock`; set `socket` to that
path when the monolithic socket is absent. `uuid` is optional and, when set,
Sermo looks up the domain by UUID instead of name.

The safe operation engine is unchanged: locks, guards, preflight, postflight,
operation timeouts and remediation policy still apply. The primitive actions are
libvirt operations:

- `start` creates/boots the defined domain (`DomainCreate`). A running domain is
  left as it is and the start succeeds; a paused one fails, because it needs
  `resume`.
- `stop` requests a graceful guest shutdown (`DomainShutdown`). A domain that
  is already shut off needs no request, so stopping or restarting it does not
  fail. The guest runs its whole shutdown sequence (databases, containers), so
  give the VM a `stop_policy.graceful_timeout` that covers it — libvirt-guests
  waits 300 seconds by default. With a shorter wait, a restart fails while the
  guest is still shutting down, and the guest then stays off; the wait ends as
  soon as QEMU exits, so a long limit costs time only when the guest ignores
  the request. A paused or crashed guest cannot act on that request, so `stop` resumes it first
  (`DomainResume`) and then asks for the shutdown. When QEMU refuses to resume
  with `Resetting the Virtual Machine is required` (the guest hit an internal
  error, panicked or shut itself down, and can never run again), there is no
  guest left to shut down: `stop` powers the domain off with a SIGTERM-only
  destroy (`DomainDestroyFlags` with `VIR_DOMAIN_DESTROY_GRACEFUL`), which
  never escalates to `SIGKILL`. Any other refusal — a migration, save or
  snapshot job holding the pause, for example — fails the stop and destroys
  nothing.
- `restart` is still Sermo's safe stop+start flow.
- `pause` suspends a running domain in place (`DomainSuspend`, like
  `virsh suspend`): its vCPUs stop and its memory stays resident.
- `resume` resumes a paused domain (`DomainResume`). A guest suspended to RAM
  (`pmsuspended`) is woken instead (`DomainPmWakeup`). libvirt refuses to shut
  such a guest down, so `stop` and `restart` fail until it is resumed.
- `reload` is unsupported for VM domains unless a future service-specific
  mechanism is added.

Libvirt status maps to Sermo status as follows: running/blocked → `active`,
paused/pmsuspended → `paused`, shutoff/nostate → `inactive`, crashed →
`failed`, and shutdown (a guest still shutting down) → `unknown`, so a stop or
restart keeps waiting until the domain is shut off. The CLI and web UI still expose backend `status=paused`; the aggregated
service state is `failed` while monitoring is active, or `paused` when Sermo
monitoring is paused.

#### Resuming a guest after a disk error

QEMU pauses a guest whose virtual disk returns an I/O error, for example when the
host filesystem that holds the image, or a backup's scratch file, fills up. The
guest stays paused after the space is back. `domain.paused_reason` tells that
pause from one an operator, a backup or a migration made, so a rule can resume
only the first:

```yaml
policy:
  cooldown: 5m
checks:
  paused-by-disk-error:
    type: libvirt
    socket: /run/libvirt/libvirt-sock
    domain: db01
    expect:
      domain.paused_reason: { op: "==", value: ioerror }
    reports: state
    optional: true
rules:
  resume-after-disk-error:
    type: remediation
    if: { active: { check: paused-by-disk-error } }
    for: { cycles: 2 }
    then: { action: resume }
```

A guest whose disk still fails is paused again by QEMU without losing the write,
and the rule tries again after the cooldown. Leave the rule out for a guest whose
storage you want to inspect before it writes again.

Process discovery is explicit for VM domains. To give the row uptime, CPU,
memory, FDs, IO, runtime graphs and stale-binary reporting for the guest's QEMU
process, attribute it with an observe-only selector as above. The `cmd` regex
matches the `-name guest=<domain>,` argument libvirt passes to QEMU, the one
handle that stays stable across guest restarts (the systemd scope name embeds a
changing domain id); keep it single-quoted, because a double-quoted YAML scalar
treats `\S` as an escape. `delegated: true` keeps the guest out of every kill
decision: Sermo observes QEMU and never signals it, the stop never counts it as
a residual, and it authorizes nothing. Lifecycle stays with libvirt. With every
selector delegated, the observed process is still the proof behind the verdict:
a start, restart or resume fails when the domain is active and the selector finds
no process, and a stop ends its wait when the processes it saw are gone and
libvirt reports the domain shut off. The fleet installer generates VM services
with exactly this selector.

A guest whose RAM is shared with vhost-user backends launched outside libvirt —
typically socket-activated `virtiofsd` units behind a filesystem's
`<source socket=…>` — needs those backends attributed too. They map the guest's
memory and can outlive QEMU by a moment after a stop. With hugepage-backed RAM,
a restart that starts the guest before they exit fails with `unable to map
backing store for guest RAM: Cannot allocate memory`. Add a delegated selector
that matches the directories they serve; the stop then waits for those
generations as well, and a replaced `virtiofsd` binary reports on the VM, the
one target whose restart renews it:

```yaml
processes:
  main:
    cmd: '^\S*qemu-system\S* -name guest=web01,.*$'
    delegated: true
  virtiofsd:                            # observe-only: the guest's shares
    exe: /usr/libexec/virtiofsd
    user: root
    cmd: '(^|\s)--shared-dir[= ](/srv/virtiofs/web01/data|/srv/virtiofs/web01/db)(\s|$)'
    delegated: true
```

Match the shared directory, not the socket: a socket-activated `virtiofsd` gets
only `--fd=N` on its command line. A directory served to two domains cannot tell
their backends apart, so leave it out of both. A `virtiofsd` that libvirt spawns
itself (a `<binary>` with no `socket`) is stopped by libvirt with the domain and
needs no selector. The fleet installer adds this selector for the backends it
finds connected to a running domain's virtiofs sockets; `sermoctl wizard vm`
does not detect them.

`sermoctl wizard vm` can generate the `control:` block and its check from domains
detected through the local libvirt socket; it writes no `processes:` selector, so
add that one yourself. It probes both
`/run/libvirt/libvirt-sock` and `/run/libvirt/virtqemud-sock` and writes the
socket it actually used into the generated service and check.

### `control: libvirt-network` — libvirt virtual networks

A service can control one libvirt **virtual network** (`virsh net-start` /
`net-destroy` territory) instead of a domain:

```yaml
name: libvirt-net-default
category: virtual-network
control:
  type: libvirt-network
  uri: network:///system
  network: default
  socket: /run/libvirt/virtnetworkd-sock
  guard_socket: /run/libvirt/virtqemud-sock

processes:
  dnsmasq-root:
    exe: /usr/bin/dnsmasq
    cmd: '--conf-file=/var/lib/libvirt/dnsmasq/default\.conf([[:space:]]|$)'
    user: root
    delegated: true
```

`control.network` is the libvirt network name. Network RPC runs over
`socket`/`uri` (defaults `/run/libvirt/libvirt-sock` and `network:///system`,
which monolithic libvirtd accepts too); the guest-attachment guard below needs
**domain** APIs, which on modular libvirt live on a different daemon, so it
dials `guard_socket`/`guard_uri` (defaults: the network socket and
`qemu:///system`). `host`/`port` select a TCP endpoint exactly like
`control: libvirt`, shared by both sessions.

`control.skip_when_idle` names the local systemd service behind `socket`
(`virtnetworkd`, or `libvirtd` on a monolithic host). While that daemon is
stopped and waits for its socket, Sermo reads the network without dialing:
operations see it inactive and monitoring reads it `idle`, which `expect:
active` accepts, so nothing alerts or starts it. libvirt does not let the daemon
time out while a network is active, but a `systemctl stop` of the daemon leaves
its networks and dnsmasq running: until the daemon starts again, such a network
also reads inactive (`idle`). That lets the daemon stay
socket-activated: it starts when a client needs it, typically when the first
guest starts, and starts its autostart networks then. The unit's `[Install]`
lists its three sockets under `Also=`, so disabling the service disables them
too; enable them again, or nothing listens after the next boot:

```sh
systemctl disable virtnetworkd.service
systemctl enable virtnetworkd.socket virtnetworkd-ro.socket virtnetworkd-admin.socket
```

Without the key, every status
read dials the socket and starts the daemon at Sermo's first cycle. A
`start`, `stop` or `restart` still dials, and so starts the daemon. The key
cannot be combined with `host`: only a local unit's state can be read.

```yaml
control:
  type: libvirt-network
  network: default
  socket: /run/libvirt/virtnetworkd-sock
  guard_socket: /run/libvirt/virtqemud-sock
  skip_when_idle: virtnetworkd
```

Why socket activation matters for a NAT network: with firewalld 2.5 and later
its unit no longer waits for D-Bus, and libvirt sets the bridge's firewalld zone
only if firewalld is already registered on the bus when the network starts.
A `virtnetworkd.service` started at boot can win that race and leave the bridge
in the default zone, which blocks the guests' DHCP, DNS and forwarding. The
check-level form, `skip_when_idle` on a probe of the daemon's own socket, is in
[rules](rules.md#check-interdependencies-requires--skip_when_changed--skip_when_idle).

The safe operation engine is unchanged: locks, guards, preflight, operation
timeouts and remediation policy still apply. The primitive actions are libvirt
network operations:

- `start` starts the defined network (`NetworkCreate`); a network already
  active, such as one the daemon autostarted when the start woke it, is left
  as it is.
- `stop` destroys the network (`NetworkDestroy`); one already inactive needs no
  destroy, so stopping or restarting it does not fail, even with a live guest
  that still names it. While the network is active it **hard-refuses while any
  live guest has an interface on the network** (matched by source network name
  or by the network's bridge, and counting paused and crashed guests: their
  taps stay attached; only a shut-off guest is free). Destroying such a network
  cuts guest connectivity and the taps do not reattach on the next start. No
  configuration option relaxes this guard, and an unverifiable guest blocks the
  destroy rather than being skipped. The guard sees only the domains of
  `guard_uri`: guests of another driver or of a session URI on the same bridge
  are not inspected.
- `restart` is still Sermo's safe stop+start flow, so it inherits the guard.
- `reload`, `pause` and `resume` are unsupported for virtual networks.

Network state maps active → `active` and inactive → `stopped`/`failed`
following the usual monitoring semantics, or `idle` while the daemon named by
`skip_when_idle` waits for its socket.

Why manage networks at all: libvirt spawns one dnsmasq pair per NAT network,
and that pair deliberately survives daemon restarts (the packaged
`virtnetworkd` profile keeps it with `stop_policy.keep_children`). After a
dnsmasq package upgrade those processes keep running the replaced binary and only a
**network** restart renews them — so the generated network service is the one
target whose `stale-binary` finding a restart genuinely fixes. Sermo alerts and
leaves that restart to the operator. Attribute the
pair with observe-only `delegated: true` selectors like the example above:
Sermo observes it and never signals it, libvirt owns its lifecycle.

The fleet installer generates one such service per **active network with a
libvirt-owned IP** (the shape that spawns dnsmasq); bridge-mode networks are
recorded as skipped because a restart renews nothing on them, and a host with
no domain-API socket is skipped too — without one the attachment guard could
not verify guests, and an unverifiable destroy target must not exist.

### `control: docker` — Docker containers

A service can be controlled as one Docker container instead of a systemd/OpenRC
unit:

```yaml
name: web-container
control:
  type: docker
  container: web
  socket: /run/docker.sock

watches:
  docker:
    check:
      type: docker
      socket: /run/docker.sock
      container: web
      on_change: true
      expect:
        container.status: { op: "==", value: running }
        container.health: { op: "==", value: healthy }
```

`control.container` is the Docker container name or full 64-character id Sermo
operates. Before every action, status read or PID lookup Sermo inspects it and
refuses a container whose name and full id both differ from the configured
value: Docker also resolves a unique id prefix, which could name another
container. The action then targets the verified full id. With no
`socket` or `host`, control uses `/run/docker.sock`; set `socket` for another
local socket, or set `host` and optional `port`/`tls` for a TCP Docker API
endpoint. `control.interface` is not supported for control; interface-bound
egress remains available on Docker checks.

The safe operation engine is unchanged: locks, guards, preflight, postflight,
operation timeouts and remediation policy still apply. The primitive actions are
Docker Engine API operations:

- `start` calls the container start endpoint.
- `stop` calls the container stop endpoint with no Docker-side kill escalation;
  the request and subsequent graceful observation share
  `stop_policy.graceful_timeout` (10 seconds when omitted or zero). If that
  deadline expires, Sermo records the request error, discovers residuals and
  applies its stop policy. The overall operation timeout still bounds every
  phase; expiring or cancelling it prevents further escalation and start.
- `restart` uses Sermo's safe stop+start flow for a running container. If Docker
  confirms `created` or `exited`, it only starts the container and records
  `action=start` with the original restart request in the audit message.
- `pause` freezes every process of a running container (`POST /pause`).
- `resume` unpauses a paused container.
- `reload` is unsupported for Docker containers unless a future
  service-specific mechanism is added.

Docker status maps to Sermo status as follows: running -> `active`, paused ->
`paused`, created/exited -> `inactive`, restarting/dead/removing -> `failed`.
The CLI and web UI still expose backend `status=paused`; the aggregated service
state is `failed` while monitoring is active, or `paused` when Sermo monitoring
is paused.

For process metrics and residual-process reporting, Sermo reads the container's
`State.Pid` from Docker inspect and discovers that process tree. You normally do
not need a `processes:` selector for a controlled container. Residual signaling
is still authorized only by `stop_policy`: `kill_only_if`, or the exact
selector identities `force_kill: auto` derives. A container has no init unit
control group, so membership authorizes nothing.
After a timed-out stop request, a container without selectors is considered
stopped only when a fresh process snapshot proves the previous process
generations exited and Docker confirms the container is inactive. An empty PID
lookup or incomplete process snapshot is insufficient.
After process exit, Sermo allows up to four seconds for Docker to publish its
inactive state, within the same operation deadline. Inspection errors or a
container that remains active block the following start.
The same evidence ends the graceful wait early when the container has already
stopped; a successful stop need not consume the entire grace period.

Reloading Sermo while a container is stopped preserves process observation for
its next start. Service events, including automatic recovery, refresh the web
status cache so a completed repair does not leave the previous inactive status
displayed until the periodic backend refresh.

`sermoctl wizard docker` can generate this service shape from containers
detected through the local Docker socket. The generated check requires
`container.status == running` and `container.health != unhealthy`, so an
unhealthy container remains a failure even without a new state transition.
Becoming healthy clears an open incident or completes startup quietly.
Containers without a Docker health check and those still in the health check's
startup grace period are not rejected by the health predicate. Configure
`container.health == healthy` explicitly when readiness must also be required.

#### Recreating a missing Docker container

A Docker container name is not a creation definition. To let an authorized
`start` or `restart` recreate a missing container, register its Compose source:

```yaml
control:
  type: docker
  container: web
  socket: /run/docker.sock
  compose:
    project: application
    directory: /srv/application
    files: [/srv/application/compose.yml]
    env_files: [/srv/application/.env]
    service: web
    image: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
```

`image` is the full image ID observed on this Docker daemon, obtainable with
`docker inspect --format '{{.Image}}' web`. It pins recovery to that local
image even if a tag has moved. `files` and `env_files` are ordered lists of
absolute clean paths; `env_files` is optional. Only explicitly listed environment
files are used: Sermo does not inherit shell interpolation variables or implicitly
load `.env`. The Compose files remain the source of runtime settings and secrets.
Refresh the registration when intentionally changing the deployed image.

The Docker wizard discovers these references from Compose labels and validates
the source against the existing container's Compose configuration hash. Missing
files, shell-only overrides, changed sources or unsupported resources leave the
container manageable but mark recreation unavailable. For read-only automation,
`sermoctl wizard docker --json` returns candidates, validated `compose` references
and `recovery_warning` messages without prompts or configuration writes. Save the
reference before removing the container; its labels disappear with it. Containers
created with `docker run` need an operator-supplied equivalent Compose definition.
Recreated containers retain the source reference in Sermo labels, so subsequent
discovery can validate and register it again.

Recreation requires the Docker CLI with its Compose plugin, a local Unix Docker
socket, and a single-container Compose service. After the usual locks, preflight
and guards, only an inspect HTTP 404 authorizes creation. Permission, transport
and server errors fail without creating anything. Paused, transitional and failed
Docker states are not treated as stopped containers. Use `resume` for a pause.

Sermo resolves Compose once, retains only the target service, pins its image,
and verifies its existing bind sources, named volumes, networks and secret/config
files. It passes that resolved definition on stdin with a controlled environment;
credentials are not written to temporary files or recorded in command diagnostics.
Compose creates the target stopped, with no build, pull, dependency startup or
replacement of an existing container. Sermo then verifies its ownership and starts
the exact new ID through the operation engine, followed by normal postflight.
If the configured name appears concurrently, Sermo refuses to claim or start it;
verification also rejects a changed generation. The operation lock coordinates
Sermo actions; schedule external Compose deployments outside a recovery operation.
The single audit event includes the created ID when observed, including when
creation succeeds but start fails.

Existing named volumes and networks are made external for this operation; missing
resources block recovery. An implicit or anonymous image volume is rejected unless
the service explicitly maps it to an existing source. Sermo cannot recover deleted
data, and it will not substitute a new empty volume. Use a mount preflight when a
bind source must reside on a particular mounted filesystem. Scaled services, jobs,
Compose lifecycle hooks, providers, model services, and references that share
another container's namespace are not eligible for automatic recreation.

Adding `control.compose` grants creation capability to existing start/restart
requests; it does not add a remediation rule or enable monitoring. Existing
Docker failure rules can retain `then: { action: restart }`: the operation engine
starts stopped containers and recreates missing ones with a registered source.

### Verified restart

`sermoctl restart SERVICE` composes stop and start inside one operation:
one lock, one timeout, required preflight, guards, process identity verification,
postflight and one auditable result. Sermo does not invoke the init backend's
`restart` command.
On systemd, a start or reload first reads the unit's `NeedDaemonReload`. When
a package upgrade has replaced the unit file or its drop-ins, Sermo runs
`systemctl daemon-reload` before it, so the service comes back with the new
definition. The stop of a restart keeps the definition that started the
running process. A failed query or daemon-reload does not block the start.
Docker targets already confirmed stopped use only the start phase; missing Docker
targets require the registered creation definition described above. Guards still
evaluate the original restart request, including its implied stop/start blocks.

Before start or restart, Sermo compares the init state with a fresh process
observation. An active resident service with no processes can be reconciled only
when absence is demonstrated by configured exact executable/user identities and
complete process discovery. Missing identity, unreadable procfs, an unresolvable
user or uncertain pidfile data cannot authorize this recovery. Services declared
without a resident process retain their existing lifecycle semantics: active
without a PID is valid for them.
Zombies do not count as running processes and cannot restrict discovery to a
dead process tree; monitoring can still report them independently.

- **Init active, daemon absent:** OpenRC clears its stale started marker with
  `rc-service SERVICE zap`; systemd first runs `systemctl stop UNIT`, then clears
  failed bookkeeping with `systemctl reset-failed UNIT`. Sermo verifies that init
  is inactive before proceeding. A restart uses its normal stop phase for this
  reconciliation, without a second stop or graceful wait. `reset-failed` cannot
  deactivate an active unit.
- **Init inactive/failed, daemon alive:** Sermo handles survivors under the same
  `stop_policy` as a stop, excluding delegated and kept processes. Any
  surviving orphan or discovery error blocks a following start. A successful cleanup reconciles init
  before proceeding.
- **OpenRC `crashed`, daemon absent:** OpenRC still counts the service as started
  and `rc-service SERVICE start` would exit 0 without doing anything, so Sermo
  first runs `rc-service SERVICE zap`, after verifying process absence as above.
  systemd starts a `failed` unit on its own. `unsupervised`, a service whose
  `supervise-daemon` died, is handled the same way: its daemon may still run,
  and is then a survivor like the ones above.

The stop phase runs the backend stop, waits up to `graceful_timeout` for fresh
process observations to confirm exit, handles residuals, reconciles init and
verifies the stopped state. It proceeds immediately when the backend has already
stopped the processes; process-free services instead wait for inactive init state.
The signal escalation limits `term_timeout` and `kill_timeout` also end early
when fresh discovery confirms that no residual remains. These are maximum grace
periods, not fixed delays added to every restart. The operation deadline adds
systemd's `TimeoutStopSec` to them, but it cannot read OpenRC's `retry=` (shell
in the init script and `conf.d`), so on OpenRC the time the stop request itself
waited counts against `graceful_timeout`: a hung daemon that
`start-stop-daemon` could not stop in its 30 s still leaves room in the
deadline for Sermo's SIGTERM/SIGKILL, the start and postflight. A nonzero command result does
not by itself prove that stopping failed: when Sermo demonstrates that the daemon
is gone and init can be reconciled, it continues and records the command error
as a warning. Otherwise it fails without starting a replacement. A service with
a strict `processes:` selector demonstrates it by that identity being absent
from the whole process table; a process already exiting does not count against
that proof (see [safety](safety.md)). One without a strict selector has no identity to
look for: it is gone when every process seen before the stop has left the
process table, none is attributed to it now, and its init reports it inactive
or failed (OpenRC's `crashed` or `unsupervised`). The init gets the start
postflight's window to say so, five reads a second apart with the process table
read again each time: a daemon killed a moment ago is a zombie until its parent
reaps it, and OpenRC still reads it as started meanwhile. A daemon that takes
longer to exit than its init script waits therefore still restarts in one
operation, with the
init's error as a warning. A failed reset
or an init state that remains inconsistent is an operation failure, unless the
backend positively confirms that the unit has been removed after process
absence was proven. In particular, OpenRC cannot run `zap` without its init
script; that missing script does not turn a completed stop into a failure.
Stop-command, auxiliary-stop and stopped-artifact warnings stay in the result
and audit event even if a later phase fails or times out. An error during
residual rediscovery stops further signal escalation and blocks start.

The start phase verifies both the init state and the expected resident process,
then runs postflight. A command error can be recovered only with a trusted live
process and an active init state; the error remains visible in the result.
An executable replaced on disk can justify stopping the old daemon when its
previous path and real user match the configured identity. It cannot verify a
successful start: that requires the current executable. When `main` declares an
exact executable/user identity, a surviving worker or an unrelated deleted
executable cannot stand in for that main process.

The init state has five reads, one second apart, to settle. OpenRC's `crashed`
counts as settling until the last of them, because a daemon that
`start-stop-daemon --background` launches reads that way until its pidfile is
written; systemd's `failed` ends the operation at once. The `verify: true`
checks of a start, restart or repair then have up to 30 seconds to pass while
the init keeps reporting the service active, so a daemon that loads its data
before it binds its port is not reported as a failed start. A service that dies
or stops in that window ends it, and a reload keeps the five attempts.

Postflight must still pass. Reload and resume errors are not recovered merely
because the service remains active: that does not prove their requested effect.
Cancellation and timeout stop the flow; recovery never creates a new deadline.

Socket/D-Bus activation can replace the daemon while stop is settling. Sermo
accepts this only for an active systemd unit with verified backend-attributed
processes from a new generation (PID plus start time), with none of the old
non-delegated generations remaining anywhere in the observed process table.
Leaving the unit's cgroup or process tree does not prove that an old daemon
exited. It then verifies health without issuing a
redundant primary start. Auxiliary units stopped by this operation are started
again before health verification. Finding the unchanged daemon active is not
proof of a restart.

This requires an exact executable and user in the service's process selectors.
The `systemd-networkd`, `systemd-resolved`, `systemd-logind`, `systemd-machined`
and `bluetooth` catalog profiles supply that identity through their linked
apps' binary discovery and validation. A custom executable belongs in the app's
`variables.binary` override; a custom account in the service's `variables.user`.
The local-seat session guard still applies before stopping `systemd-logind`.

Kept children (`stop_policy.keep_children`: container shims, Gluster bricks,
SSH sessions) and processes matched by a `delegated` selector remain excluded
from residual cleanup. Auxiliary units declared by `also_service`
participate in the same stop/start ordering below.

### `also_service` — auxiliary init units

Use `also_service` to start and stop companion units in the same operation as
the [primary unit](#service-unit). List them by init system, even when
`service` is a single name. This example starts and stops the Docker socket
alongside the daemon on systemd. On OpenRC it controls only the daemon.

```yaml
name: docker-engine
service: docker
also_service:
  systemd: [docker.socket]
```

Run `sermoctl config validate` after changing either field. Sermo checks
both lists, even on a host that uses only one of them. Each auxiliary unit
must differ from every primary candidate for its own init system, including
those inherited from the catalog. In this example, replacing `docker.socket` with
`docker.service` repeats the primary unit and validation exits with code
`78`. Remove the repeated entry even if it is marked `optional: true`.
Check host-specific aliases separately. Validation compares configured
names without asking systemd to resolve aliases.

The service manager controls auxiliary units directly. Use `also_apply` for
separately monitored services. By default, companions start **before** the
primary in declaration order. A failure aborts the operation before the
primary starts. On systemd, auxiliary `.socket`, `.timer` and `.path`
units stop **before** the primary, preventing activation during its shutdown.
Other auxiliary units stop **after** the primary. Each stop group runs in
reverse declaration order. Stop failures remain best-effort warnings in the
operation result. Cancellation stops the sequence. A restart combines stop
and start. A reload touches only the primary. The primary's guards, locks and
preflight wrap the whole operation. Each OpenRC entry must name a single
init script.

Use a mapping for an optional companion or one that depends on the primary.

```yaml
also_service:
  systemd:
    - unit: systemd-networkd-persistent-storage.service
      optional: true
      start_after_primary: true
```

`optional: true` skips only a unit confirmed absent by the init backend. A failed
presence query or a present unit that cannot start still fails the start phase;
stop failures remain warnings. `start_after_primary: true` starts the companion
after the primary and stops it before the primary. It also restores the companion
when socket activation has already restarted the primary. Both options default
to `false`; a string entry has those defaults. The networkd catalog uses this
form to restore its `BindsTo` persistent-storage companion on systems providing it,
and the cockpit catalog to stop its socket-activated `cockpit.service` before
`cockpit.socket`: a worker left running makes systemd refuse to listen again.
Cockpit also checks the worker's last systemd result: two consecutive failed
results request a guarded restart even if the socket still listens. An idle
worker with a successful result remains healthy and this check does not wake it;
the port probe is skipped while the worker is idle, for the same reason.
Its operations allow dependency propagation so starting the worker also brings
up its required wsinstance sockets and their dynamic user. An isolated start
can otherwise fail because `/run/cockpit/wsinstance` does not exist.

The `acpid` profile includes `acpid.socket` as an optional companion: it stops
before the daemon and starts before it, while hosts without that unit and OpenRC
use the daemon alone. Its ACPI socket probe verifies operation health and requests
a guarded restart after two consecutive failures, even when the service check
reports `idle` because systemd still has an active activation socket. This covers
a stale socket path that refuses connections; an active unit alone does not prove
that clients can connect. The probe only connects and closes, without generating
ACPI events. Automatic recovery respects the service's cooldown and monitoring
pause, so an intentional `sermoctl stop acpid` stays stopped until monitoring is
resumed or an operator starts it.

### `also_apply` — cascade to other services

Where `also_service` acts on *init units of this service*, `also_apply` acts on
**other Sermo services**: when this service is started/stopped/restarted (by a
remediation rule, `sermoctl` or the Web UI), the same action runs on each listed
service through **its own** guarded operation.

```yaml
also_apply: [nginx, varnish]
```

- **Dependency-aware order**: on `start`/`restart` the primary acts first, then
  the additionals (a dependent comes up after what it depends on); on `stop` the
  additionals act first, then the primary.
- **Each target keeps its own guards/locks/preflight** (it runs its real
  operation). A target's remediation cooldown and paused/`unmonitor` state are
  *not* consulted — `also_apply` is an explicit relationship. When a remediation
  cascade restarts a target, or starts one that was down, the target also
  acknowledges its pending `changed:` baseline, as its own restart would, so
  its own `restart_on_change` rule does not restart it a second time.
- **A target in `dry_run` stays simulated**: a remediation cascade that reaches
  it runs nothing on it, nor on what it lists in its own `also_apply`. It records
  a `dry-run` event, its pending `changed:` baseline stays pending, and it does
  not count against the cascade. Automatic cascades also skip a service whose
  monitoring is paused and any dependants reached only through it. A cascade
  from `sermoctl` or the Web UI is an operator action, which `dry_run` never gates.
- **A target with `enabled: false` is not operated**: a cascade from `sermoctl` or
  the Web UI reports `service NAME is disabled in configuration` for it and fails.
- **Best-effort & loop-safe**: a blocked target is retried once; if it remains
  blocked, it is reported by a non-fatal `cascade` event. A failed or unresolved
  target is also reported and makes the overall cascade result fail, while the
  remaining targets are still attempted. A primary that succeeded on its own
  then records that failed result (`cascade target failed`) after its own
  success event, so its dashboard buttons show the cascade failed. Cycles are
  cut by a visited set. These ordering, retry and result rules are identical
  for remediation, CLI and Web UI actions.
- **A refused primary carries nothing**: on `start`/`restart`, when the engine
  refuses the primary (still `blocked` after its retry, `preflight_failed`, or
  `failed` because a guard, a lock or its configuration could not be read)
  or its operation ends in an error, no additional is operated. Each one is
  reported by a `cascade` event with status `skipped`, and the cascade result is
  the primary's own. A refused remediation counts nothing against the primary's
  cooldown, `max_actions` or backoff, so operating the additionals anyway would
  restart them on every retry. A primary that ran, even into a failure, or that
  skipped a conditional action, still carries the action. On `stop` the
  additionals act first, so a primary refused afterwards cannot hold them back:
  they stay stopped, and a retry that stops them again relaunches nothing.
- Entries must be configured services and must not include the service itself.
- `sermoctl start|stop|restart <svc> --no-cascade` acts on exactly one service.
  Without it, text output adds one `cascade <target>: <action> <status>` line
  per target; with `--json` the single JSON result gains a `cascade` array of
  `{service, action, status, message, error}` objects (the final outcome of a
  retried target) instead.
- `sermoctl reload <svc>`, `sermoctl pause <svc>` and `sermoctl resume <svc>` act on the primary only
  (no cascade). Use `sermoctl daemon reload` to reload the running `sermod`
  configuration. In the web UI the per-service **reload** button is enabled only
  when the service is `active` and Sermo reports `can_reload=true` from either
  the init backend (`ExecReload`/OpenRC `reload`) or a valid `reload:` fallback;
  VM and container rows carry one **pause** toggle: it pauses an `active`
  target and, latched while the target is `paused`, resumes it. A paused row
  is tinted in its own colour and its state reads `paused`.

`also_apply` (other services) and `also_service` (this service's init units) are
complementary; a service may use both.

### `processes:` by executable or cmdline

A `processes:` selector matches a process by the **AND** of the fields you set;
at least one of `exe`/`cmd` is required. The map key is the selector's role name
in status, metrics and alerts:

```yaml
processes:
  main: { exe: "${java_binary}", cmd: "java .*unifi", user: unifi, group: unifi }
  mongo: { exe: "${mongod_binary}", user: unifi }
```

The UniFi catalog names its JVM `main` with an exact executable and user so
an interrupted restart can identify its own replaced MongoDB child before
starting another controller. On Gentoo, the JVM executable is
`/etc/java-config-2/current-system-vm/bin/java`; `/usr/bin/java` is a launcher.
If UniFi uses a separate `JAVA_HOME`, override `processes.main.exe` with that
runtime's `bin/java`. Its stop policy gives the embedded database 120 seconds
to stop gracefully and another 60 seconds after SIGTERM before escalation.

- `exe` — exact resolved `/proc/<pid>/exe` (fail-safe; never cmdline). A
  daemon written in an interpreted language runs the **interpreter**, not its
  launcher script: PM2's daemon is `node`, Patroni's is `python3.x`. Name the
  interpreter in `exe` and narrow it with `cmd`, or the selector matches no
  process. The `pm2` profile matches the title the daemon gives itself; the
  `patroni` profile reads the interpreter from its launcher's `#!` line with a
  [`from_file`](#variables-read-from-a-config-file-from_file) variable and
  requires the launcher as an argument. If a package update retargets a symlink
  to a versioned executable or its containing runtime directory, Sermo verifies
  the new exact target without requiring a configuration reload. A matching
  basename alone never establishes identity.
- `cmd` — a Go RE2 regex matched against the process **cmdline** (argv joined).
  Use it for shared binaries (`java .*unifi`, `openvpn .*tun1\.conf`) when one
  executable serves several instances. The cmdline is spoofable, so `cmd` never
  authorizes signaling by itself — a kill still demands the exact resolved exe
  **and** the real UID — but it does narrow the identity `force_kill: auto`
  derives, so a daemon that shares its executable with its own workload keeps
  that distinction when residuals are signalled.
- `delegated` — `true` makes the selector **observe-only**. Sermo attributes the
  matched processes, and everything they spawn, to the service for monitoring —
  uptime, CPU, memory, FDs, IO, graphs, stale-binary reporting — but never
  signals them, never counts them as residuals of a stop, takes no kill
  authority from them and never reports them as strays. A delegated selector
  keeps its processes after a package upgrade replaces their binary, which no
  other selector does. Use it for a target
  whose lifecycle another backend owns: the generated libvirt VM services
  ([`control: libvirt`](#control-libvirt--qemulibvirt-virtual-machines)) and
  libvirt network services (the network's `dnsmasq` pair), where libvirt, not
  Sermo, starts and stops those processes. The packaged catalog ships no
  `delegated` selector.

  To keep a daemon's own workload alive across its restart, use
  [`stop_policy.keep_children`](#kept-children-stop_policykeep_children)
  instead: it needs no process title or regex. The SSH profile relies on it, so
  every session tree, connections still authenticating and a detached `tmux`
  server that outlived its SSH parent are kept without matching a title.
- `user` / `group` — the process real UID / GID owner.

A selector named `main` with an exact `exe` and `user` is the identity of the
daemon itself: with one declared, a worker that runs the same executable
cannot stand in for it, and start and restart refuse to act while no process
matches it. A daemon that drops privileges only when its init options ask for
it runs as one of two users, and a selector holds one. Declare the second
identity as `main-<variant>`; every selector named `main` or `main-…` counts
as the daemon. The packaged `rpc-statd` and `ntpd` profiles do so:

```yaml
processes:
  main: { exe: "${rpc_statd_binary}", user: "${user}" }
  main-root: { exe: "${rpc_statd_binary}", user: root }
```

That refusal is announced before it matters. Every service with a strict
selector gets a generated `process-identity` check: it fails while the
service is active and none of its processes matches, and its message names
both sides, for example `main wants exe=/usr/bin/pm2 user=root; running: pid
4642 exe=/usr/bin/node user=root`. The service then reads `warning` (the
check is optional, so availability and SLA are untouched) and, after three
cycles, the generated `alert-if-process-identity-unverified` rule records a
warning alert. The refusal of a start or restart quotes the same evidence.
Correct the selector, or the variable it takes its `exe` or `user` from, in
the service; nothing restarts or signals anything to resolve it.

Do not use a generic helper executable shared by several units as a service
selector. On systemd, cgroup attribution identifies the unit's processes; where
there is no unique exact identity, leave the helper unselected. A broad helper
selector can cross-attribute another unit's live process as a residual and safely
block the restart.

When the init backend or a pidfile identifies a live process, discovery stays
within those attributed process trees (including all backend cgroup members).
Selectors label processes inside that scope instead of adding other instances
that happen to share an executable and user. This keeps per-instance memory,
CPU and replaced-binary notices separate. With no live backend or pidfile root,
selectors still discover processes across the host, except those in another
unit's control group or scope, or in a container: a group outside every slice
(`/docker/<id>`, `/kubepods/…`, `/lxc.payload.<name>`), where a process can show
the same path and UID as the host's daemon, and a unit inside such a group, which
is the guest's even when it shares the service's name. Shared executables need a
restrictive instance-specific `cmd` for that fallback. A `delegated: true`
selector keeps matching there too: libvirt runs a network's `dnsmasq` pair in its daemon's own
service and a guest's emulator in a machine scope, and an observe-only match
grants no signal authority.

These feed monitoring **and** residual cleanup, so a richer selector lets a
stop catch and kill more leftovers (an unkillable residual stays
`orphan_processes`). The `process` *check* still matches by `exe`/`user` only.

Set `stop_policy.force_kill: auto` to make every named selector that has both
an exact `exe` and `user` authorize cleanup of that same residual identity. An
explicit `kill_only_if` under `auto` replaces these derived pairs.
Sermo keeps each executable/user pair together — plus that selector's `cmd`, when
it declares one — sends TERM, rediscovers, then sends KILL only to the same
verified survivor. A selector with only `cmd`, an unresolved executable, a
`delegated` selector, or a process outside the configured identities authorizes
nothing. Such a residual still receives `SIGTERM` when the kernel places it in
the unit's own control group (`SIGKILL` too with `force_kill: true` or `auto`);
with `keep_children` only a surviving principal can be such a residual. One that
survives, or that has no control-group proof, remains an `orphan_processes`
failure and the restart never starts a second daemon; an automatic one starts
the service once those processes exit ([rules.md](rules.md#remediation-policy)).
`force_kill: true` still requires the explicit `kill_only_if` selector and is
the appropriate override when the configured process identities are not the
desired kill set; `force_kill: false` rules out `SIGKILL` altogether.

### Serializing related operations (`operation_group`)

Services that depend on one another may fail when their automatic restarts
overlap. For example, `rpc.statd` cannot register while `rpcbind` is stopped.
Give both services the same optional `operation_group` to serialize their safe
operations across the daemon, CLI and web. The packaged `rpcbind` and
`rpc-statd` profiles already share `operation_group: rpcbind-statd`; this is
how the pair is declared, here with the cascade a host may add:

```yaml
# services/rpcbind.yml
name: rpcbind
uses: rpcbind
operation_group: rpcbind-statd
also_apply: [rpc-statd]
```

```yaml
# services/rpc-statd.yml
name: rpc-statd
uses: rpc-statd
operation_group: rpcbind-statd
```

The group adds a lock to each member's existing operation lock, guards and
preflight. A busy group returns immediately a blocked outcome that names the
group; an automatic action does not consume its cooldown and is retried on the
first cycle after the busy lease expires, or after the cooldown if that comes
first. Checks and unrelated operations continue normally. Group leases use the
operation's timeout/TTL and audit stale-lock reclamation. Group names must be
simple names without path separators or NUL bytes; an absent or empty group
keeps independent operations.

A group provides mutual exclusion, not ordering or implicit actions on other
services. The example also declares `also_apply` so restarting the portmapper
then restarts its status monitor, renewing its RPC registration. Each cascade
step releases its operation/group locks before the next step takes its own.

The packaged `rpc-statd` profile repairs a registration lost any other way. Its
`restart-if-statd-failed` watch asks rpcbind for the NSM port (program 100024)
and calls statd there, wherever statd listens, and restarts statd after three
failed cycles; the same probe verifies every start. Its `block-without-portmapper`
guard refuses to start or restart statd while the portmapper does not answer,
because statd could not register then.

The NFS server profiles repair the same loss, which leaves every new NFSv3
mount failing while `nfsd` and `mountd` keep running. The `nfs` profile's
`restart-if-nfsd-unregistered` watch asks rpcbind for `nfsd` v3 (program
100003) and restarts the server after three failed cycles, which registers
`nfsd`, `mountd` and, usually, the lock manager again. It runs only while
`nfsd` answers on its port, its `nfsd-serves-v3` sensor finds the exact `+3`
token in `/proc/fs/nfsd/versions` and its `portmapper` sensor gets an answer
from rpcbind. The native `nfsd_v3` check reads up to 4 KiB plus one byte to
detect overflow. An unreadable, empty or oversized list leaves the check
unavailable and prevents this restart. An NFSv4-only server never registers v3, and a stopped or masked
portmapper proves nothing. `restart-if-mountd-unregistered` restarts what runs
`mountd` (`nfs` under OpenRC, the `rpc-mountd` unit under systemd) after three
cycles in which rpcbind has no `mountd` v3 (program 100005) beside a registered
`nfsd`. `alert-if-lockd-unregistered` only alerts when the lock manager
(program 100021) stays unregistered: an NFS mount of the host as a client keeps
lockd running through the restart, and only unmounting or a reboot registers it
again. `rpcinfo -p` shows what the portmapper knows.

### Dependency isolation (`allow_dependencies`)

Every start and stop Sermo issues is isolated from the init system's dependency
graph, so restarting one service can never restart others. A restart is composed
as stop then start, and both halves carry the flag — on systemd it is the stop
that would otherwise drag down units bound to this one.

For a socket-activated systemd unit, leaving its socket untouched can make
systemd start that **same unit** again immediately after the isolated stop. When
the stop succeeded, every live residual is attributed by the backend to that
unit, and its state is again `active`, Sermo treats that as the completed restart:
it runs postflight but does not issue a second start or touch the activating
socket. This is not an exception for arbitrary leftovers: a selector-only
residual, an inactive/unknown unit, or any non-systemd backend still returns
`orphan_processes` and never starts the service.

| Backend | Command |
|---|---|
| systemd | `systemctl <verb> --job-mode=ignore-dependencies -- <unit>` |
| OpenRC | `rc-service --nodeps <service> <verb>` |

Only state-changing verbs are isolated. Status queries, `reload` and
`reset-failed`/`zap` never propagate, so they are issued unchanged.

**This cuts both ways, deliberately.** Isolation also means a start does *not*
pull up what the service requires: if a dependency is down, the start proceeds
and the service may fail on its own. systemd's documentation warns that
`ignore-dependencies` can leave the system inconsistent — that is the trade
accepted here, in exchange for never taking down a service nobody asked to
touch.

Measured on real hosts, `nfs-server` is the catalog exception that needs normal
dependency propagation. It `ConsistsOf` `nfs-mountd` and `nfs-idmapd`; an
isolated restart stops those companions but cannot pull the required
mount daemon up again, leaving NFSv3 mount requests unavailable while the kernel
NFS port remains healthy. The packaged `nfs` profile therefore sets
`allow_dependencies: true`. The NFS profile itself is a no-resident-process
service because its server runs in the kernel; the separate `rpc-mountd` profile
owns process discovery and stale-binary reporting for the userspace daemon.
OpenRC has no mountd service of its own: its `nfs` service starts `rpc.mountd`,
so under OpenRC the profile restarts `nfs` once mountd has been gone, or has
run a binary an upgrade replaced, for two cycles while the service is up
(`restart-if-mountd-stopped-or-replaced`). A mountd whose binary was
uninstalled only alerts, because a restart could not start it again.

`pmlogger` and `pmie` set it for the same reason. Each is `BindsTo=` its farm
(`pmlogger_farm`, `pmie_farm`), which is `PartOf=` it. An isolated restart of
the primary leaves the farm running the binary it started with, and systemd
enforces `BindsTo=` whatever the job mode: an isolated restart of the farm
stops the primary and nothing starts it again. Through the init graph, the
primary's restart stops and starts the farm with it. The farms themselves set
`restart_on_stale_binary: false`, so a package update renews the stack through
the primary only.

Set the flag only on a service that is useless without the units it requires,
and where you would rather it pull them up than fail:

```yaml
name: some-service
allow_dependencies: true
```

Only the packaged `nfs`, `pmlogger`, `pmie` and `cockpit` services ship with it, because
the init graph is part of their lifecycle. For ordinary companion units,
`also_service:` is the explicit form and remains preferable to relying on the
init system's graph.

It inherits from global `defaults:` like `dry_run`, so a whole host can opt back
in at once:

```yaml
defaults:
  allow_dependencies: true
```

Docker and libvirt services are unaffected: their backends have no dependency
graph of this kind.

### Stopped-state invariants (`stop_policy`)

After a **clean** stop, the engine can verify the service left nothing behind:

```yaml
stop_policy:
  graceful_timeout: 30s
  pidfile_absent: true                      # the declared pidfile must be gone
  files_absent:                            # this instance's sockets/locks
    - /run/postgresql/.s.PGSQL.5432
    - /run/postgresql/.s.PGSQL.5432.lock
  clean_after_stop: false                   # master opt-in: delete on stop
```

- A lingering pidfile or `files_absent` match is a **warning** (the stop still
  succeeds, `ResultOK`) folded into the result message and surfaced in CLI/web —
  it means the service crashed or left junk. Residual *processes* keep their
  stronger `orphan_processes` (red) handling through residual cleanup.
- **`clean_after_stop`** is the single master switch for *all* active deletion
  after a clean stop. It is **opt-in (default `false`)**: with it off the engine
  only **verifies and warns** — it never deletes. Set it to `true` to enable
  cleanup, which then does two things:
  1. **deletes** any lingering `pidfile_absent`/`files_absent` artifact (the old
     `rm`-on-stop behavior), re-warning only if the delete fails; and
  2. **deletes** the `clean_on_stop` list below.

On Gentoo, PostgreSQL's init script can refuse to start after a crash because a
stale socket still exists. Once the instance's socket directory and port are
confirmed, opt into `clean_after_stop` with those exact paths so a Sermo restart
removes the stale socket after proving the processes have exited. Avoid a
wildcard spanning other PostgreSQL instances in the same directory.

`clean_on_stop` lists files and directories to **delete** on a clean stop (a
maintenance cleanup, distinct from the `files_absent` invariant). It only deletes
when `clean_after_stop: true`; listed without the master flag it is inert (so you
can stage the list and enable it later):

```yaml
stop_policy:
  clean_after_stop: true                        # required to actually delete
  clean_on_stop:
    - /run/svc/foo.tmp                          # a file
    - /tmp/svc-*.lock                           # a glob (files)
    - { path: /var/cache/svc, recursive: true } # a directory tree
```

- A plain entry (string or glob) is deleted with `Remove` (file or empty dir);
  `{ path, recursive: true }` deletes a directory tree (`RemoveAll`).
- **Safety (strict):** every path must be absolute; a `recursive` entry must be a
  concrete (non-glob) path at least two levels deep and not the filesystem root or
  a shallow system directory (`/`, `/etc`, `/usr`, `/var`, `/var/lib`, …) — those
  are refused at validation time. A delete failure is a warning, not a failure.

### Kept children (`stop_policy.keep_children`)

Some daemons hand their clients to processes that must survive a daemon
restart: SSH sessions, GlusterFS bricks, libvirt guests and network `dnsmasq`,
container shims, running cron jobs. Others must take every client down with
them — a restarted Samba should not leave old `smbd` children serving clients.
`keep_children` chooses per service:

```yaml
stop_policy:
  keep_children: true   # default false
processes:
  main:                 # the principal: required, exact exe + user
    exe: /usr/sbin/sshd
    user: root
```

- **`true`** — only the **principal** processes must exit: a process matched by
  a non-delegated selector that descends from no process matched by the same
  selector, a pidfile PID, and — failing closed — a process whose executable
  cannot be read outside any matched tree. Everything else the service owns
  is kept: never a residual, never signalled, never blocking the start. A process
  the daemon forked is kept even when it runs the same binary (a cron job runner),
  but an earlier daemon instance reparented to PID 1 is still a principal, so a
  second daemon is never started beside it. That same-binary child is kept by the
  stop or restart that sees it under its daemon; a later operation reads it as a
  principal once it hangs off PID 1, unless a `cmd` on the principal selector
  names only the daemon. Validation requires a non-delegated
  selector with an exact `exe` and `user`. Kept processes stay in the process
  list but out of the service's metrics, totals and graphs: containerd's memory
  and `cpu_thread` describe containerd, not the containers it runs, so a busy
  container can never trigger a containerd rule.
- **`false`** (default) — every residual must go before the start. A residual the
  kernel places in the unit's own control group receives `SIGTERM`, and `SIGKILL`
  with `force_kill: true` or `auto`; a survivor, or a residual with no
  control-group proof,
  is `orphan_processes` and the service is not started.

`delegated` and `keep_children` both keep Sermo from signalling a process and
from treating it as a residual, but they answer different questions:

| | `delegated: true` (selector) | `keep_children: true` (stop_policy) |
|---|---|---|
| Purpose | observe processes another backend owns | keep the daemon's own workload alive across a restart |
| Names | the processes to observe, by exe and/or cmdline | the **principal** that must exit |
| Any other non-principal process | is a residual | is kept |
| Service metrics and totals | counted | left out; each keeps its process row |
| Breaks when | the observed process's cmdline or path changes | the principal selector is wrong |

Use `keep_children` for a unit whose workload outlives the daemon by design
(systemd `KillMode=process`). The packaged profiles that keep children are ssh,
glusterd, libvirtd, virtqemud, virtnetworkd, containerd, docker, cron, fcron,
networkmanager and lxc-monitord; none of them declares a `delegated` selector.
Use `delegated` for a target whose processes another manager starts and stops,
such as the generated libvirt VM and network services.
See [safety.md](safety.md#kept-children-keep_children) for the exact rules.

### Residuals after a package upgrade

A stopped service can leave an auxiliary process whose binary was replaced by
an upgrade. Both `sermoctl start SERVICE` and `sermoctl restart SERVICE` clean
up authorized residuals before starting, using the same `stop_policy` as stop.
`force_kill: false` still rules out `SIGKILL` there, while a residual proven to
belong to the unit's own control group still receives `SIGTERM`. A deleted
executable needs the
additional kernel-file and ownership verification described in
[safety.md](safety.md#stop-and-signal-escalation); no extra YAML switch is needed.

Use `sermoctl processes SERVICE` to inspect the same deleted-executable candidates
that an operation sees. They retain their selector role and expose
`exe_previous`, `external` and `signal_block_reason` where applicable. An external
candidate that cannot be cleaned up blocks restart before stopping a healthy
current daemon. A helper is never evidence of a successful new main process.

### Stray processes

The init backend attributes a whole control group to the service, so Sermo sees
processes there that no `processes:` selector claims. When such a process is also
outside the unit's principal process tree — reparented to PID 1 while still
counted against the unit — it is a **stray**: a probe that daemonized, a child the
daemon abandoned, a survivor of an earlier incarnation. A process kept by
`stop_policy.keep_children` or matched by a `delegated` selector is never a stray.

Strays are a diagnostic. `sermoctl processes` shows them as `stray=true`, the
dashboard shows them in the process table and the Strays column, and Sermo
injects a `strays` check into every init-managed service that declares
selectors, reporting the count and the executables without alerting. See
[configuration.md](configuration.md#strays--processes-the-service-cannot-account-for).

No command or rule action signals a process for being a stray. On a stop or
restart it is a residual like any other: one the kernel places in the unit's own
control group receives `SIGTERM`, and `SIGKILL` with `force_kill: true` or
`auto`; one that survives, or that has no control-group proof, leaves the
service stopped with
`orphan_processes`. When a unit keeps such a workload on purpose, set
`stop_policy.keep_children: true`; when it is a role Sermo should know, add a
selector. See [safety.md](safety.md#stray-processes) for the full contract.

### Session closes

In one browser tab, confirmed session closes for the same service run in order.
Later rows show **queued** until the preceding request finishes; other services
remain independent. Each request retains the confirmed identity and
configuration generation, which the server revalidates before acting. Failures
remain visible beside the affected row's button and can be retried explicitly.
Operations from other tabs or clients can still hold the service lock; a refusal
is reported rather than retried automatically.

Whole-session close is offered only on a tmux or screen session row and
terminates its windows, panes and programs. Tmux session names retain every
space, including names made entirely of spaces; closing a session uses that
exact name and revalidates its identity. When pane listing reports no current
target, a separate successful empty session listing is required before Sermo
offers to close an empty tmux server. Do not infer that a detached session is
abandoned work.

On cgroup v2 hosts, the SSH inventory also recognizes a split OpenSSH
`sshd-session` server reparented to PID 1 after the listener was restarted.
Recognition requires the remote utmp leader, its terminal's live ancestry,
a known absolute OpenSSH helper path, the configured listener's real UID and
shared non-root cgroup. A replaced helper additionally needs its verified
kernel-held executable. Manual close sends SIGTERM through the operation engine
and verifies exit; it never terminates the current listener. Unverifiable
sessions remain unavailable. Local graphical consoles are not SSH sessions.

A terminal that `sudo` kept alive after the SSH client disconnected is listed as
`residual`. Closing it needs no configuration: the authority is the verified
session evidence — a remote utmp leader reparented to PID 1, the exact
`/usr/bin/sudo` or `/bin/sudo` executable, the utmp user's real UID, a monitor
child running the same executable, both in the sshd listener's cgroup — re-checked
before each signalling round, with every delivery revalidated through a pidfd.
Sermo sends `SIGTERM`, then
`SIGKILL` after the service's `stop_policy.term_timeout` if both processes
survive; one that outlives the other gets no further signal and the close fails.
See [safety.md](safety.md#the-operation-engine).
A missing utmp database still makes the SSH source unavailable; it does not
prevent independent tmux or screen sources from working.

If the configured screen client was removed but its server is still running,
Sessions shows a `PID.residual` row with a close button. Sermo requires the exact
configured executable's previous path, the configured user's real UID, a
verified kernel-held executable and a daemonized server with no controlling
terminal. Close revalidates that identity, sends SIGTERM through a pidfd and
waits for exit; it does not execute `/proc/PID/exe`. The original session name
and attached/detached state are unavailable without the client.

If no verified server remains, the missing-client source stays unavailable;
disable its obsolete `terminal_sessions` watch in `services.local` after
reviewing the remaining processes. If upgraded, update its `binary` to the
installed, resolved executable. A tmux namespace still requires its client:
one tmux server may own multiple sessions, so its PID cannot identify one session.

### `pidfile:` and `pidfiles:` shorthand (selectors + health checks)

A catalog service can declare a top-level `pidfile: <path>` to wire **both** uses of a
pidfile from one line:

```yaml
pidfile: /run/named/named.pid
```

When a catalog service legitimately uses different pidfile names across distributions,
declare candidates in preference order:

```yaml
pidfile:
  - /run/mysqld/mariadb.pid
  - /run/mysqld/mysqld.pid
```

When the pidfile is useful on one backend but legitimately absent on another
(for example OpenRC writes one while a systemd unit runs the daemon in the
foreground), keep the pidfile source for discovery but make the generated health
check auxiliary:

```yaml
pidfile: { path: /run/rngd.pid, optional: true }
```

Use `/run` here, not `/var/run`. If a distro init script or service manager
reports `/var/run/...`, write the equivalent `/run/...` path in the catalog
service definition while preserving Linux/init compatibility. Before committing a new
pidfile or socket path, resolve it with `readlink -f` or inspect it with
`namei -l`; if any component is a symlink, use the resolved canonical target.
Sermo reads only the first line of a regular file there (at most 4 KiB); a FIFO,
device or directory at the pidfile path is reported as unreadable rather than
waited on.

On resolution this creates (a) an internal pidfile discovery selector — so the
parent process **and its descendants** are discovered and monitored without
adding a public `processes:` entry — and (b) a `pidfile` health check gated by
`requires: [service]`. Because of the gate, a missing or stale pidfile is
reported as an **error only while the service is active** (it means the service
died or lost its pidfile without the service manager noticing); a legitimately
stopped service is skipped, not alarmed. A service with no `service` check, because
it declares none, an override disabled or deleted it, or its `service` watch runs a
`then` without an `action`, gets the check ungated, so a stopped service then
reports it.

A zombie PID counts as stale. When the service declares a `processes:` selector
with an exact `exe`, the check also fails if the live PID is neither named by
one of those selectors (a binary replaced on disk still counts) nor reported by
the init backend for the unit: after the daemon died, its PID may have been
recycled by an unrelated process. Without an `exe` selector (and in host
watches) the check can only verify that the PID is alive.

A check already named `pidfile` is respected, so a catalog service that needs a
custom check can still spell it out. Public `processes:` entries stay limited to
`exe`/`cmd` selectors with optional `user`/`group`; do not put `pidfile` under
`processes:`. The shorthand path can reference variables (e.g. `pidfile:
"${pidfile}"`) and accepts a scalar path, a candidate list, or `{path: ...,
optional: true}`. Each path must be absolute and clean (no `..`, `.`, repeated
or trailing `/`): the kernel resolves `..` after a symlink, so a lexically
cleaned form could name another file. Candidate lists are tried in order and pass on the first live
pidfile; if none exists, the backend PID fallback can still satisfy the gated
health check. On systemd that fallback applies unless the unit declares
`PIDFile=` with `Type=forking`: systemd needs that file to find the main PID, so
its absence while the unit is active is a fault. Any other `Type=` tracks the
process systemd started, so a `PIDFile=` that nothing writes does not fail the
check. When that backend query does not answer (systemd can stall for
seconds right after a `daemon-reload`), the check is unavailable instead of
failed, and a live PID the selectors do not name is not judged as recycled.
`optional: true` keeps a missing pidfile as a warning instead of making the
service unhealthy.

When a single service owns several independent resident processes, use
`pidfiles:` as a map keyed by process role. Each role must also exist under
`processes:` with exact `exe` and `user`, so the pidfile PID can be tied back to
the process identity Sermo is allowed to observe:

```yaml
pidfiles:
  smbd: /run/samba/smbd.pid
  nmbd: /run/samba/nmbd.pid

processes:
  smbd:
    exe: "${smbd_binary}"
    user: root
  nmbd:
    exe: "${nmbd_binary}"
    user: root
```

Each `pidfiles.<role>` creates its own internal pidfile selector and its own
gated health check (`pidfile-smbd`, `pidfile-nmbd`, ...). A value may still be a
candidate list for that specific role. Do not combine `pidfile:` and
`pidfiles:` in the same service: `pidfile:` means "one logical PID with
candidate paths"; `pidfiles:` means "all of these roles must have a live
pidfile."

### `socket:` shorthand (gated health check)

A catalog service can declare a top-level Unix socket path when the active service should
leave a socket behind:

```yaml
variables:
  socket: /run/cups/cups.sock
socket: { path: "${socket}", optional: true }
```

On resolution this creates a `socket` health check gated by `requires: [service]`
and removes the top-level key. Like `pidfile:`, `socket:` accepts a scalar path,
a candidate list, or `{path: ..., optional: true}`. Use it for runtime sockets
owned by the service; protocol checks such as `redis`, `dbus` or `libvirt` still
use their own `socket` field inside the check body.

### `lockfile:` shorthand (gated health check)

A catalog service can declare one regular lockfile created by the active service:

```yaml
lockfile: /run/lock/subsys/smb
```

On resolution this creates a `lockfile` health check gated by
`requires: [service]` and removes the top-level key. Like `socket:`, `lockfile:`
accepts a scalar path, a candidate list, or `{path: ..., optional: true}`. It is
only evidence that the service left its own runtime lock artifact; it does not
block start/stop/restart/reload/resume and must not point under
`<engine.runtime>/locks`, which is reserved for Sermo named runtime locks.

### D-Bus service health

Use an embedded `type: dbus` watch when a daemon owns a stable system-bus name.
The catalog profiles for systemd managers, NetworkManager, firewalld, TuneD,
GDM and several desktop/hardware daemons use the same check path as host
watches. Prefer the default `peer` probe when the object implements it; use
`introspect` to require a public interface, or `property` to read one stable
scalar property. Set `require_owner: true` for these resident daemons so an
active unit with a lost D-Bus registration fails instead of passing as merely
activatable. These probes disable D-Bus auto-activation and do not permit
arbitrary method calls. Adding a check-only watch does not add remediation;
attach a `then:` action only when that action has been reviewed independently.
See [the D-Bus check reference](rules.md#database-connection-mysql--mariadb).

### Proxmox VE and supporting host daemons

The packaged catalog includes the resident Proxmox VE control-plane daemons,
LXC/LXCFS, the Proxmox firewall variants, HA managers, API/SPICE proxies,
QEMU event handling and ZFS ZED. It also includes commonly adjacent host
daemons discovered on Proxmox nodes: Amazon SSM Agent, Cron, KSM tuning, the
pNFS block mapper, and Prometheus IPMI/NUT exporters.

`pve-container-%n` is an instanced systemd profile. An active unit such as
`pve-container@101.service` materializes `pve-container-101`; inactive container
units are not inferred. Proxmox Perl daemons match the exact resolved Perl
executable and configured user before their narrow process title is considered.
The command line never authorizes signaling by itself. Exporter profiles verify
their local `/metrics` endpoint, while `pvedaemon`, `pveproxy` and `spiceproxy`
use TCP reachability because their HTTP endpoints intentionally require a
protocol-specific request or authentication.

These profiles add monitoring and normal init-backed operator controls. They
declare no restart rule and no `force_kill` of their own. The restarts that Sermo
generates for every service still apply, above all the one for a
[binary replaced on disk](configuration.md#stale_binary--service-running-a-replaced-binary).
`lxcfs`, `pve-container-%n` and `watchdog-mux` only alert about it, and an upgrade
inside a container raises that alert for its unit. Set
`restart_on_stale_binary: false` where another restart must wait for the operator.
Boot setup units, systemd infrastructure, filesystem mount helpers and hardware state belong to
their existing host watches rather than duplicate catalog services. Debian's
`dm-event` and `smartmontools` unit names are service candidates of the
existing `dmeventd` and `smartd` profiles, not catalog `aliases:`.

## Versioned services

Some applications ship one binary per version and several can be installed at
once (php-fpm, postgres, tomcat, erlang/beam, berkeley db). Instead of one file
per version, write a single **app version template** whose `name:` contains
`%v`, with `${version}` in the discovery path. A service template with the same
token links that app.

The optional `versions` mapping accepts `from`, `current_from`, `require`,
`suffix` and `unversioned`. Only `from` can select discovery paths by init
backend. Run `sermoctl config validate` after editing a template. It reports
invalid fields even when no unit or file matches. A template with invalid
discovery settings produces no instances.

```yaml
name: postgres-%v
display_name: "PostgreSQL ${version}"
variables:
  binary: "/usr/lib64/postgresql-${version}/bin/postgres"
preflight:
  binary: { type: binary, path: "${binary}" }
  version: { type: command, command: ["${binary}", "--version"], timeout: 10s }

---
name: postgres-%v
display_name: "PostgreSQL ${version}"
service:
  systemd: ["postgresql-${version}", "postgres-${version}"]
  openrc: ["postgresql-${version}", "postgres-${version}"]
apps: ["postgres-${version}"]
variables:
  data_dir: /var/lib/postgresql/${version}/data
pidfile: "${data_dir}/postmaster.pid"
```

On load, Sermo discovers app versions by globbing the linked app's
`variables.binary` path with `${version}` wildcarded (here
`/usr/lib64/postgresql-*/bin/postgres`) and extracting what filled it. Service
templates in `catalog/services` prefer the active init service as source of
truth: token-bearing `service:` candidates are matched against the active
systemd service units or the services OpenRC holds started (read from
`/run/openrc/started`, so an instance whose daemon crashed still
materializes), and when any unit matches only the matching services
materialize. With no matching unit, a service template falls back to its
own `versions.from`, then to the linked app's `versions.from` or
`variables.binary` glob. Each match becomes a
concrete app or service with `%v` and `${version}` substituted everywhere (name,
display_name, service, app links, ...) — `postgres-14`, `postgres-16`, ... — and
the templates themselves are dropped. If none of these sources finds anything,
the template yields nothing. The YAML filename does not have
to match `name:`; keep one descriptive file for the template and treat `name:`
as the catalog identifier. `%v` may sit anywhere in the name (`db%vsql` →
`db4.8sql`). Note: `%v` is substituted only in the name; inside the body always
use `${version}` (e.g. in `service` or `apps`).

On Debian and Ubuntu the packaged `postgres` profile manages the cluster named
`main` (`postgresql@16-main`), because `postgresql.service` is active there even
when no cluster runs. For another cluster, set `service`, `variables.data_dir`
and `variables.config_dir` in the configured service.

Prefer application discovery in `catalog/apps` when the installed binary path
identifies the version or instance. A versioned or instanced service that links a
matching app, such as `apps: ["postgres-${version}"]` or
`apps: ["php-fpm${version}"]`, uses that app for runtime binary validation. For
catalog services, put the same tokens in `service:` so the service materializes
from the unit that is actually active on the selected init backend.

`variables.binary` may be a string or a candidate list. Use it when the
versioned path is also the runtime executable that preflight and version checks
should probe. For app and library templates that discover from `versions.from`
and do not declare `variables.binary`, the materialized document binds
`${binary}` to the path that matched; keep `versions.from` for discovery sources
that are not the runtime executable.

When an app or library cannot discover from its runtime executable, use
`versions.from` there and link the generic or versioned app that owns the binary:

```yaml
name: myservice-%i
versions:
  from: "/etc/myservice/${instance}.conf"
variables:
  binary: /usr/sbin/myservice
preflight:
  binary: { type: binary, path: "${binary}" }
```

`versions.from` is discovery-only metadata; it never appears in materialized apps
or services. Its path must contain every value marker in the template name
(`${version}`, `${n}` and/or `${instance}`; `${sep}` is optional); otherwise it is
ignored and apps/libraries fall back to `variables.binary`. Matches are de-duplicated
by their materialized token tuple.

A discovered version must start with a digit, so siblings of an unbounded
trailing placeholder (a bare `php-fpm` symlink, a `php-fpm.conf`) are not mistaken
for versions. Even so, a placeholder bounded on both sides (e.g.
`/usr/lib64/php${version}/bin/php-fpm`, in the app `variables.binary` path) discovers most
precisely.

### Trailing subcommand suffixes

Some packages ship one binary per subcommand and no plain versioned entry point:
Berkeley DB installs `db5.3_archive`, `db5.3_dump`, `db5.3_stat`, … and no
`db5.3`. A trailing `${version}` captures everything after the name, so each
subcommand would materialize its own app (`Berkeley DB 5.3_archive`,
`Berkeley DB 5.3_dump`, …).

`versions.suffix` names the part of the captured value that is not the version.
It takes one glob or a list of them, anchored at the end of the value; the
longest match is trimmed, and every trimmed value then de-duplicates into a
single instance:

```yaml
name: db%v
display_name: "Berkeley DB ${version}"
versions:
  from: ${bindir}/db${version}
  suffix: "_*"
variables:
  binary:
    - ${bindir}/db${version}_dump
    - ${bindir}/db${version}_stat
preflight:
  binary: { type: binary, path: "${binary}" }
  version: { type: command, command: ["${binary}", "-V"], timeout: 10s }
```

`db5.3_archive`, `db5.3_dump` and `db5.3_stat` all trim to `5.3`, so one
`db5.3` app is registered per installed release. A value the suffix does not
match, or would consume entirely, is kept whole — a bare `db6.2` still
registers as `6.2`. A suffix must begin with a literal separator; a leading `*`
or `?` is rejected because it would swallow the version itself.

Pin `variables.binary` when the family is discovered this way. Discovery from
`versions.from` leaves the declared binary alone, so the candidate list decides
which subcommand preflight probes instead of whichever one globbed first — it
matters when some of them behave differently (`db5.3_tuner` rejects `-V`).

### Integer and instance placeholders

`%v`/`${version}` accepts a digit-leading version (`8.3`, `12.0.2`); use
`%n`/`${n}` when the value is a **plain integer** — it matches only whole
numbers, otherwise working exactly like `%v`:

```yaml
name: python%n
display_name: "Python ${n}"
variables:
  binary: "/usr/bin/python${n}"
preflight:
  binary: { type: binary, path: "${binary}" }
```

`/usr/bin/python*` then materializes `python2`/`python3`, but not `python3.11` or
`python-config`.

When a simple `%v` or `%n` template also has an unversioned active-slot binary,
Sermo materializes it automatically. If `/usr/bin/python` exists, this registers
`python` in addition to `python2`/`python3`; when it is absent, only the numbered
binaries are registered. The empty token is substituted before `name`,
`display_name` and `description` are trimmed, so `display_name: "Python ${n}"`
becomes `Python` for the active slot. Composite templates (`%i` plus `%v`, a
separator token, etc.) do not infer that entry from `versions.from`; declare
`versions.current_from` when they have a concrete active-slot executable such as
`/usr/bin/java`. That path materializes the unversioned base name before the
first token (`java-%i-%v` -> `java`) and becomes its `${binary}`, replacing a
declared one. `current_from` may also be a list of direct paths:

```yaml
versions:
  current_from: /usr/bin/java
```

Set `versions.unversioned: false` to ignore the marker-less or `current_from`
active slot. To override fields for the active slot, use a mapping. The optional
`enabled` key in that mapping defaults to true. Use unquoted booleans for both
forms.

```yaml
name: python%n
display_name: "Python ${n}"
versions:
  unversioned:
    description: "Active Python interpreter"
variables:
  binary: "/usr/bin/python${n}"
preflight:
  binary: { type: binary, path: "${binary}" }
```

An app or library template materializes one instance per real binary and
version. When overlapping `binary:` candidates match the same file and version
with different token values — `/usr/lib/jvm/openjdk-bin-17` read as instance `openjdk` by
`${instance}-bin-${version}` and as `openjdk-bin` by `${instance}-${version}` —
the first candidate in the list wins, so list the most specific pattern first.
Different versions sharing one wrapper (Gentoo links `python2` and `python3` to
the same `python-exec`) stay separate. The unversioned active slot is kept alongside its versioned instance, and catalog
service templates are not affected: their instances are init units, and several
of them (PHP-FPM pools, Tomcat instances) share one binary.

If a template would materialize a `name:` that already exists as an explicit
document in the same catalog category, validation reports a collision. Remove
one definition or adjust the template discovery; Sermo does not silently choose
between an explicit document and a generated one.

Templates may also use `${current}` in `display_name` or `description`. During
materialization it becomes `current` only for the versioned entry whose binary is
the same filesystem entry as the active-slot binary, whether discovered from the
marker-less path or declared with `versions.current_from` (for example
`/usr/bin/php -> /usr/bin/php8.2` or `/usr/bin/java` pointing at the active JVM);
otherwise it becomes empty before metadata is trimmed. This lets
`display_name: "PHP ${version} ${current}"` render as `PHP 8.2 current` for the
active version and `PHP 8.3` for the others without running version commands
during config load. Symlinks are resolved before comparison. App
inventory commands may still add the `current` label at inspection time when an
active-slot wrapper reports the same `version_short` as one materialized
version, which keeps wrappers such as Gentoo Java generic without `from_file`
catalog metadata.

Use `%i`/`${instance}` for named init instances discovered from bounded service
metadata. Scope backend-specific discovery to matching service candidates; for
example, an OpenRC-specific profile can expose only `service.openrc:
["openvpn.${instance}"]`, while a systemd template can expose
`service.systemd: ["openvpn-client@${instance}"]`.

### Composite names with a separator (`%s`)

Some services encode **both** a version and an environment/pool in one name, joined
by `-` or `_` — `tomcat-8.5-main`, `tomcat-9-guacamole`, `php-fpm8.4_airbnb`. Use
`%s`/`${sep}` for that joining separator, which matches an empty string, `-` or
`_`. A name may carry several tokens (`tomcat-%v%s%i`); for service templates they
are discovered together from active service units whose `service:` candidates
contain the same markers, and bound everywhere at once. A non-final `%v` is
bounded so it stops at the separator (`8.5`), and the instance may be empty —
when it is, the separator collapses too, so a bare `tomcat@8.5.service`
materializes `tomcat-8.5` with no trailing `-`:

```yaml
name: tomcat-%v%s%i
service:
  openrc: ["tomcat-${version}${sep}${instance}"]
  systemd: ["tomcat@${version}${sep}${instance}"]
```

### Service-owned discovery

A service template in `catalog/services` normally discovers from active init
units. Put every supported service spelling in `service:` and split it by backend
when systemd/OpenRC names differ. The linked app (generic like `openvpn`, or
versioned like `php-fpm${version}`) still supplies `${binary}` for preflight and
process identity. A service never discovers from its own *binary*.

When several daemons use the same unit naming pattern, use `versions.require`
to check which daemon owns a discovered instance. Supply one path or a
nonempty, flat list of paths. Sermo substitutes the captured values and keeps
the instance if **any** of the paths exists.

```yaml
name: worker-%i
service:
  systemd: ["worker@${instance}"]
  openrc: ["worker.${instance}"]
versions:
  require:
    - "/etc/worker/${instance}.yml"
    - "/etc/worker.d/${instance}.yml"
```

With `worker@blue.service` and `worker@red.service` active and only
`/etc/worker.d/blue.yml` present, discovery adds `worker-blue`. A configured
service that names `uses: worker-red` keeps `worker-red` in the catalog even
when its files are missing. `require` only filters discovery. Add a file
check if you need an alert when a file disappears.

Omit `require` to skip this filter unless a base service supplies it. A
template's own list replaces the inherited list. An empty list, a mapping or
a non-string item fails validation.

When discovery comes from init service metadata, let the linked app own runtime
binary validation when it is versioned. For example, PHP-FPM links
`php-fpm${version}`; that app already validates `/usr/sbin/php-fpm${version}` or
`/usr/bin/php-fpm${version}`, so the service does not repeat the same candidates
in `versions.require`:

```yaml
service:
  systemd:
    - "php-fpm@${version}${sep}${instance}"
    - "php-fpm@php${version}${sep}${instance}"
    - "php-fpm-php${version}${sep}${instance}"
    - "php${version}${sep}${instance}-fpm"
    - "php-fpm${version}"
    - "php${version}-fpm"
  openrc:
    - "php-fpm-php${version}${sep}${instance}"
    - "php${version}${sep}${instance}"
    - "php-fpm${version}${sep}${instance}"
    - "php-fpm"
    - "php-fpm${version}"
    - "php${version}"
apps: ["php-fpm${version}"]
pidfile:                      # also generates the gated, optional pidfile check
  optional: true
  path:
    - "/run/php-fpm-${version}${sep}${instance}.pid"
    - "/run/php-fpm/php-fpm-${version}${sep}${instance}.pid"
    - "/run/php-fpm/php-fpm-php${version}${sep}${instance}.pid"
    - "/run/php-fpm-php${version}${sep}${instance}.pid"
```

Put the exact systemd instance first in `service.systemd`, e.g.
`php-fpm@${version}${sep}${instance}` for `php-fpm@8.2.service`. Avoid a generic
`php-fpm` systemd fallback in versioned templates: it can make several
discovered PHP-FPM versions operate on the same unit. The pidfile check is
optional because some systemd units publish `MainPID` even when the declared
`PIDFile=` is not written.

PHP-FPM's worker selector and residual cleanup policy use `variables.user`:
`apache` on Gentoo and `www-data` otherwise. Set this variable to the pool's
actual user when it differs. After a master crash, workers can survive without
a usable pidfile; their exact executable and user must still match before
Sermo can clean them up and start the service.

### Optional components (`enable_if`)

An entry under `processes`, `checks`, `watches` or `preflight` may carry an
`enable_if` guard that keeps it only when a key in a distro config file satisfies
a predicate; otherwise the entry is dropped during service resolution. This
models components that are optional per host — e.g. a Samba profile monitors
`winbindd` only when `/etc/conf.d/samba`'s `daemon_list` names it. Do not link
such a component under `apps`, because linked apps are mandatory preflight
dependencies for service operations:

```yaml
processes:
  winbindd:
    exe: ${winbindd_binary}
    enable_if:
      file: /etc/conf.d/samba
      key: daemon_list
      contains: winbindd          # or: equals: <value> | matches: <regex>
watches:
  winbindd:
    enable_if:
      file: /etc/conf.d/samba
      key: daemon_list
      contains: winbindd
    check:
      type: process
      exe: ${winbindd_binary}
      state: running
```

The key is read from `KEY="val"`, `key: val`, `key = val` and whitespace-only
`key val` lines alike (OpenRC and dnsmasq, YAML, exim.conf, snmpd.conf); the
first line that starts with the key wins, a key alone on its line is a flag
with an empty value, and a trailing comment stays part of the value.
A missing file or absent key prunes the entry (fail-safe). The guard is stripped
from surviving entries. A service or app guard is evaluated before variables are
expanded, so write its values out: validation rejects a `${...}` there, other
than those fixed at load, such as `${arch}` and `${os}`. A host
watch document (under `paths.watches`) accepts
the same top-level `enable_if`; the daemon then skips that watch on hosts where
the gate fails. `config validate` still checks disabled entries before
they are pruned, so typos in optional process/check definitions are reported.
`enable_if` is intentionally not supported under `rules`, `policy`, `guards` or
other safety-affecting sections.

Instead of a config-file predicate, `enable_if` may name the init backend the
entry belongs to: `enable_if: { init: openrc }` (or `systemd`) keeps the entry
only when that backend is active. Beside a `file`/`key` predicate both must hold,
for a config file that exists under an init system that never reads it: Gentoo
ships `/etc/conf.d/samba` on systemd hosts too. Use it for components that exist
under one init system only. The packaged
`salt-minion` profile gates its Gentoo `supervise-daemon` selector this way:
under OpenRC the supervisor is the one strict identity Sermo may signal, while
on Gentoo running systemd no supervisor exists, and an exact selector that can
never match a live process would make the restart identity guard block every
operation on the unit:

```yaml
processes:
  supervisor:
    exe: /usr/bin/supervise-daemon
    user: root
    enable_if: { init: openrc }
```

When the gates remove every entry under `processes`, or an override disables or
deletes them all, the service takes its process identity from the init backend,
as if it declared no selector. Only an explicit `processes: {}` declares a
service with no resident process.

The config reader accepts `key=value` assignments, YAML `key: value` block
mappings and bare `key` feature flags.
Use `equals: ""` to match a bare flag. The packaged `dnsmasq` profile uses
`matches:` to add its DHCP check only when `/etc/dnsmasq.conf` has `dhcp-range=...`, and its
TFTP check only when that file has `enable-tftp`. If those directives live in a
file under `/etc/dnsmasq.d`, override the corresponding
`watches.dhcp.enable_if.file` or `watches.tftp.enable_if.file` in the configured
service. Override `dhcp_host`/`dhcp_port` or
`tftp_host`/`tftp_port`/`tftp_query` when the local endpoint differs.

The packaged `cloudflared` profile is the YAML case: `cloudflared tunnel ingress
validate` only validates locally declared ingress rules, so it fails on a
remotely-managed tunnel whose `config.yml` carries just a `token:` — and a failed
preflight blocks every operation, restart included. Its config preflight is
therefore gated on `ingress` being present in the file.

A config preflight covers only what its command reads. MariaDB's
`--help --verbose` exits 0 when a plugin option has a bad value
(`innodb_buffer_pool_size=abc`) and only logs `[ERROR] … Disabling plugin`;
the real start then aborts without InnoDB, so the `mariadb` profile grades an
`[ERROR]` line as a failure and leaves `[Warning]` lines (deprecated options)
alone. PostgreSQL's `postgres -C` never reads `pg_hba.conf`, although the
server will not start with a line it cannot parse. A check that asks the
running server cannot be a preflight, because it would block the restart a
hung server needs, so the `postgres` profile reports the server's own parse
instead: `alert-if-hba-invalid` reads `pg_hba_file_rules` every 5 minutes as
the service's `user` (the view needs a superuser) and raises an error-grade
alert while any line is invalid. Fix the file before the next restart. The view
exists from PostgreSQL 10; on an older server the `hba-rules-view` state sensor
skips the alert instead of leaving the service in `warning` with an SQL error.

### Variables read from a config file (`from_file`)

A variable may take its value from a config file instead of a literal, useful when
a port or path is defined in the service's own config. `directive:` reads the token
after a `key value` line (OpenVPN/sshd style); `pattern:` reads capture group 1 of
a regex; `default:` applies when the file or key is absent. The expanded path is
read as written and must be absolute; a relative one is a configuration error:

```yaml
variables:
  config: "/etc/openvpn/${instance}.conf"
  port:
    from_file: "${config}"
    directive: port              # "port 1194" -> 1194
    default: 1194               # required fallback when file/key is absent
  # tomcat: pattern: '<Connector[^>]*?\bport="(\d+)"'
```

It is evaluated during resolution (so it can reference other variables such as
`${config}`) and re-evaluated on every config reload. A `from_file` path or
`pattern` may also name another `from_file` variable, for example an include
file read from the main config; such variables are read in dependency order,
so each sees the file value of the one it names, and a reference cycle is a
validation error. `pattern` may also
reference variables such as `${instance}`; those values are escaped as regex
literals before the file is read. The variable spec must define `from_file`,
`default`, and exactly one of `directive` or `pattern`. `pattern` must compile
and include a capture group. A missing file or unmatched key uses `default`;
malformed specs or unknown variables in `from_file` / `pattern` are validation
errors.

### Listing installed applications

`sermoctl apps` reports the applications described by catalog apps: which are
installed (their binary is present and executable), whether their `health`
command succeeds when configured, and the version their `version` command
reports. The VERSION column shows the short version by default; add `--long` to
show the full raw string.

```text
APPLICATION   VERSION  STATUS
Nginx         1.24.0   ok
Python 3      3.11.2   ok
Redis         -        error: /usr/bin/redis-server is not executable
```

```text
$ sermoctl apps --long
APPLICATION   VERSION                      STATUS
Nginx         nginx version: nginx/1.24.0  ok
Python 3      Python 3.11.2                ok
```

Only installed applications are shown; `sermoctl apps all` also lists the rest as
`not installed`. The same `--long` and `all` apply to `sermoctl libs` and
`sermoctl services catalog`. With version templates this lists each installed version as
its own row (e.g. `PHP-FPM 8.3`, `PHP-FPM 7.4`). For `sermoctl services catalog`, version
commands are best-effort inventory data: a failed distro-specific version probe
leaves the version unknown instead of marking the installed service as an error.
`--json` is unaffected by `--long` — it always emits both, with the structured
`name`, `display_name`, `binary`, `version`, `version_short`,
`version_source`, `installed`, `ok` and `status`.

When an app declares `health`, Sermo uses it as the preferred health probe for
`sermoctl apps`/`libs`/`services catalog` and the WebUI application list. Only the exit
code is evaluated (`expect_exit`, default `0`, or a list such as `[0, 1]`);
stdout/stderr matchers and the printed output are ignored for health. The
`version` command is only used as a fallback health probe when no `health`
command exists; when `health` exists, `version` reports display data and a
version failure does not override health.
The catalog accepts both exit codes `0` and `1` for `slapd -VVV` and
`irqbalance --version`, whose successful version commands differ across releases.
Do not mark an app `version` probe optional unless the app also has a `health`
probe; otherwise Sermo can only prove that the binary exists, not that it can run.
For catalog apps that are separate binaries from the same package, `version_from`
can point at another catalog app whose version probe supplies the displayed
version. The app still checks its own `variables.binary` and health;
`version_from` only
sets `version`/`version_short` when the app has no local version result.

Catalog apps can use `version_match` when a binary name is shared by compatible
implementations. It runs against the combined stdout/stderr of the local
`version` command and supports `contains`, `excludes` and `regex`. If it fails,
the app is treated as not installed rather than as an installed app with a bad
version. For example, MariaDB accepts `mysqld` only when the output contains
`MariaDB`, while MySQL excludes that token so MariaDB's compatibility `mysqld`
does not appear as MySQL.

`version` is the raw first line the version command prints (e.g. `nginx version:
nginx/1.30.2`); `version_short` reduces it to just the numeric version and at
most the patchlevel (`1.30.2`), taking the first `major.minor[.patch]` token and
dropping any further build components and suffixes (so `12.4.3+security-02`
becomes `12.4.3` and `1.3.9a` becomes `1.3.9`). A few families keep their native
form: OpenSSH (`9.9p2`), ntpd (`4.2.8p18`), ISC DHCP `-P` releases and the
four-component NET-SNMP, Network UPS Tools and xinetd versions (`2.8.4.1`). If
there is no dotted token, a guarded
integer-only `version N` token is accepted for projects such as polkit and
date-coded numad releases. It is empty when the version line carries no
recognizable number.

A catalog service may instead declare a dedicated `version_short` command (under
`preflight` or `commands`, alongside `version`) that prints the bare version
itself, sidestepping the regex when a tool can report it directly. Its first
non-empty output line is then used verbatim. The packaged interpreter apps do
this with their resolved binary — e.g. PHP runs `php -r 'echo PHP_VERSION;'`,
Python runs `python -c 'import platform;print(platform.python_version())'`, Node
`node -p process.versions.node` — so their short version never depends on
parsing. When no such command is configured (or it errors or prints nothing),
`version_short` falls back to parsing the `version` line as above.

```yaml
preflight:
  health:        { type: command, command: ["${binary}","-h"], timeout: 10s }
  version:       { type: command, command: ["${binary}","-v"], timeout: 10s }
  version_short: { type: command, command: ["${binary}","-r","echo PHP_VERSION;"], timeout: 10s }
```

A service template may `uses` a base catalog service to inherit its checks,
processes and rules, while a linked app supplies the instance- or
version-specific binary:

```yaml
name: myvpn-%i
uses: myvpn                   # an existing catalog service, not a template
display_name: "MyVPN ${instance}"
service: { systemd: ["myvpn@${instance}"], openrc: ["myvpn.${instance}"] }
apps: ["myvpn-${instance}"]
```

Only a template's `uses` is followed, and only one level deep. Validation
rejects a template whose `uses` names a missing catalog service or another
template, and `uses` on a catalog service that is not a template, since
nothing would inherit it.

A configured service then targets a concrete instance: the packaged `nebula-%i`
template materializes `nebula-nebula0` from `nebula@nebula0.service`, and a
service file selects it with `uses: nebula-nebula0`.
Active systemd/OpenRC units normally materialize catalog instances for discovery.
An explicitly configured `uses:` instance also materializes when its unit is
stopped or failed, when its package is not installed, or when no
`versions.require` path exists, so `sermod` can report that service state instead
of rejecting the whole configuration. So does an app version that a service links
in `apps:`; its preflight names the missing binary.

Nebula Mesh's accompanying components are cataloged separately as
`nebula-agent` and `nebula-mgmt`. Both resolve their native systemd or OpenRC
unit and exact process identity. The management-server profile reads `listen:`
from `/etc/nebula-mgmt/server.yml` (falling back to `127.0.0.1:8080`) and checks
its unauthenticated `/readyz` endpoint. These profiles declare no restart rule of
their own. The restarts that Sermo generates for every service still apply, above
all the one for a
[binary replaced on disk](configuration.md#stale_binary--service-running-a-replaced-binary):
set `restart_on_stale_binary: false` where the restart must wait for the
operator.

## Service unit

The service's identity is its `name`; `service` declares the init-unit
name(s) to operate on. The simplest form is a single name that works on both
init systems:

```yaml
service: apache2
```

When the unit name differs across init systems, list per-init candidates; among
those the active backend actually knows (systemd via `systemctl cat`, OpenRC via
the init script), Sermo resolves the first one that is active, else the first
known one:

```yaml
service:
  systemd: [apache2, httpd]
  openrc:  [apache2, apache]
```

For systemd, Sermo adds `.service` to a name without a recognized unit suffix.
`apache2` and `apache2.service` identify the same unit. A name such as
`apache2.socket` keeps its own suffix. Sermo deduplicates candidates and uses
the resolved unit name for later operations. For example, on Debian the
`sshd` alias resolves to `ssh.service`.

OpenRC uses literal script names. Each `openrc` entry and any scalar
`service` must name a single init script. Sermo rejects absolute paths,
`..` and names containing `/` to keep `rc-service` inside `/etc/init.d`.

Sermo trusts a **scalar** `service` even when the probe cannot find the unit
(for example, a generated SysV unit). With a **per-init list**, if the probe
cannot find any candidate, Sermo warns and falls back to the first configured
candidate for that backend. If the map omits the active init system entirely,
`sermod` skips the service and logs an informational notice. Services using
`control:` (libvirt/docker) do not use the init-unit fallback.

An instance can override the unit with a scalar such as `service: redis-cache`.
Omitting `service` preserves inherited candidates. If the merged configuration
defines neither `service` nor `control`, Sermo uses the instance's `name` as
the primary unit. Keep it out of the corresponding
[`also_service` list](#also_service--auxiliary-init-units).

## Cloning

A service may `clone` another service to make a second instance:

```yaml
name: redis-cache
clone: redis-main
service: redis-cache             # the second instance's own unit
variables:
  port: 6380
pidfile: /run/redis-cache/redis.pid
```

Always name the unit of a second instance. A clone inherits the source's
`service`, so without its own both would operate the same unit: a failure of the
second instance would restart the healthy first one.

Clone copies the source **before** variable expansion, so overriding the `port`
variable is enough for the checks — each one that references `${port}` resolves to
the new value. The redis catalog service lists its pidfiles directly rather than
through a variable, so the clone overrides `pidfile` itself. Clone chains
resolve transitively; cycles are rejected. A clone does not inherit the
source's top-level `enabled`: a disabled service can still serve as the source
of an enabled clone, and only the clone's own `enabled: false` disables it.

## Multiple instances of one application

To run several instances of the same application — same binary, same checks and
rules, different listen port, pidfile and config file — let each instance `uses`
the catalog service and override only its unique variables.

The catalog service parametrizes everything that varies with `${...}` placeholders and
threads each one into the commands and checks that consume it. In particular the
config-file path should be a variable wired into every command that reads it, so
two instances never pick up each other's configuration:

```yaml
name: dbserver
variables:
  port:    3306
  pidfile: /run/dbserver/main.pid
  config:  /etc/dbserver/main.cnf
pidfile: "${pidfile}"
watches:
  tcp:
    check: { type: tcp, port: "${port}" }
  config:
    check: { type: command, command: ["dbserverd", "--defaults-file=${config}", "--help"] }
```

Each instance overrides the three variables and gives itself an init unit (a
systemd template instance or a distinct unit name) with a scalar `service`:

```yaml
name: db-inst1
uses: dbserver
service: db-inst1
variables:
  port:    3306
  pidfile: /run/dbserver/inst1.pid
  config:  /etc/dbserver/inst1.cnf
```

A second instance is the same file with its own name/unit and variables (e.g.
`name: db-inst2`, `service: db-inst2`, `port: 3307`, the `inst2.*` paths).

Prefer `uses` over [`clone`](#cloning) here: every instance derives from the
*catalog service* and only overrides variables. Reach for `clone` only when one instance
should copy *another concrete service* almost verbatim. See [`docs/sermo-all.yml`](sermo-all.yml)
for a complete worked configuration.

## Catalog health policies

Network probes in a profile use its `variables.host` and `variables.port`;
override these on the service instance when the listener differs from the
catalog default. Protocol-specific ports, such as Dovecot's `pop_port`, remain
separate variables.

Catalog alerts are graded (see [Severity](rules.md#severity-severity)) so each
notifier's `min_severity` can filter them. The resource alerts are advisories
that escalate: `alert-if-memory-high` warns above 30 % of host RAM and becomes
an error above 50 %, `alert-if-cpu-thread-high` warns above 90 % of one core and
becomes an error above 98 %, and `alert-if-connections-near-limit` warns at
80 % of the server's connection limit and becomes an error at 95 % (see
[saturated servers](#saturated-servers)). A stopped service or missing daemon is `critical`;
a certificate inside its renewal window is a `warning` and an expired one is
`critical`. The `apache`, `exim` and `postfix` profiles alert with those grades
too, but their certificate check is optional, because the server may offer no
implicit TLS: the service itself reads at most `warning`, and a port that does
not answer raises no alert. Override the base threshold and the level together
on an instance that needs different numbers, for example
`levels: { error: { op: ">", value: 70% } }` beside `value: 50%`.

MySQL and MariaDB validate the selected `variables.config` with
`--defaults-file=... --help --verbose`. The defaults-file argument comes first
and a missing or invalid file fails the preflight. This is a compatible option
parser check, not a full startup or data-integrity check. High service memory
usage only alerts; `memory_alert_threshold` defaults to `80%` of host RAM and
should reflect the instance's buffer-pool budget. The alert is a `warning` and
escalates to `error` past `memory_error_threshold` (`90%`); raise both
together. The separate `memory` check
still reports usage over 60%. MySQL, MariaDB, PostgreSQL, OpenLDAP and Backrest
backup guards block both `stop` and `restart`; Sermo named locks remain the preferred
way to protect jobs that can be wrapped with `sermoctl lock`.

Grafana's health check requires HTTP 200 and JSON `database: ok`. Prometheus
also checks `/-/ready` with HTTP 200, so a live process still loading its TSDB
does not count as ready. Both checks verify startup and alert after three
failed cycles; neither adds automatic restarts.

Gitea's health check reads `/api/healthz` and requires HTTP 200 and JSON
`status: pass`, so an unreachable database or cache fails it; it verifies
startup and alerts after three failed cycles. Its process selector names the
`gitea web` subcommand: OpenSSH runs `gitea serv` from the same binary and user
for each Git operation over SSH, and those session processes are not the
service. A host that changes Gitea's `HTTP_PORT` sets `variables.port` in its
`services.local` file.

The `pm2.%i` template covers the PM2 of one user run from an OpenRC
`pm2.<user>` link (`pm2.apache` runs as `apache`). OpenRC reads the unit as
started whatever its God Daemon does, so the instance adds a `god-daemon`
process check on the daemon's own title and user (no executable, so a daemon
left on a deleted `node` after an upgrade still reads alive until its
stale-binary restart), and its pidfile is the one
in that user's `~/.pm2`, the home taken from `/etc/passwd`.

The three ONLYOFFICE Docs (Document Server) services are separate profiles
over the `ds-docservice`, `ds-converter` and `ds-metrics` units, run as `ds`.
DocService's health check requires `/healthcheck` on port 8000 to answer
`true`, which it does only while it reaches its database, Redis and RabbitMQ;
it verifies startup and alerts after three failed cycles. The converter's
selectors name its own workers and the `x2t` children of each conversion, so
a stop ends the conversions in flight. The paths are those of Gentoo's
package, under `/usr/share/onlyoffice/documentserver`; the Debian and RPM
packages install under `/var/www/onlyoffice/documentserver`, so a host with
them overrides `variables.binary` (and the converter's `x2t_binary`).

The `watchdog` profile covers the software watchdog daemon. Its stop writes
the magic close and disarms `/dev/watchdog`, unless the kernel was built with
`nowayout`: then the timer keeps running and a stop longer than its timeout
reboots the host, which a restart stays well inside.

The Healthchecks workers (`healthchecks-sendalerts` and
`healthchecks-sendreports`, units `ht-sendalerts` and `ht-sendreports`) and the
Redmine MCP server are Python programs. Their selectors find the worker by its
command line and user, so they authorize no signal on the shared interpreter,
and a `process` check (Healthchecks) or the listener (MCP) says the worker is
alive. When a Python upgrade removes the interpreter they run, a service
restarts onto the new one only if its own program is still installed: the
Redmine MCP server names its python-exec wrapper, `/usr/bin/mcp-redmine`, but
`manage.py` lives wherever each Healthchecks webapp is installed, so the
workers only alert until the host sets `variables.binary` to it. The Grafana MCP server is a Go binary selected by executable and user,
and restarts after a version change of its app. Both MCP servers listen on
`127.0.0.1:8000` by default; a host that moves them sets `variables.port`.

Redis and KeyDB provide an opt-in AOF write check. Enable it only on instances
with `appendonly yes`: servers without AOF may omit `aof_last_write_status`.
The monitoring user must be allowed to run `PING` and `INFO`. Missing fields,
denied INFO access and a write error fail the enabled check.

```yaml
name: redis-main
uses: redis                  # keydb supports the same watch
watches:
  alert-if-aof-write-failed:
    enabled: true
```

Redis and KeyDB also provide an opt-in `alert-if-maxmemory-near-limit` watch:
a warning when `used_memory` stays at or above `variables.maxmemory_used_limit`
percent of `maxmemory` (default `90`) for five minutes, escalating to an error
at `variables.maxmemory_used_error_limit` (default `98`). Enable it where reaching
the limit hurts — under `maxmemory-policy noeviction` a full server rejects
writes while the process, the port and `PING` all stay healthy, and a session
store under an LRU policy silently evicts live sessions. Leave it disabled on a
pure LRU cache, which sits at its limit by design.

```yaml
name: redis-main
uses: redis                  # keydb supports the same watch
variables:
  maxmemory_used_limit: 85
  maxmemory_used_error_limit: 95
watches:
  alert-if-maxmemory-near-limit:
    enabled: true
```

BIND's `named` profile keeps one liveness probe (`port`: an `A` query for
`variables.query`, default `localhost`) and offers two opt-in watches for a
recursive resolver. `recursion` asks `variables.host` to resolve
`variables.recursion_query` (default `example.com`) and fails on `REFUSED`
(an `allow-recursion`/`allow-query` ACL that leaves out the probed address) or
`SERVFAIL` (upstream unreachable, DNSSEC validation failure), with the rcode in
the watch data; the liveness probe alone keeps passing because the daemon is
up. Declare one such watch per listener address a client population uses
(LAN, VPN) so an ACL that covers only some networks is caught. `resolver`
resolves the same name through the host's own `/etc/resolv.conf`
(`resolvconf: true`) and belongs on a host whose resolver is this server with
no fallback: when named stops answering, the host itself loses name
resolution, including the one Sermo needs to deliver notifications. Both
alert after a second failed cycle; the check still grades health on every
cycle. A watch added for another listener needs its own `then.action: alert`
to wait for that window.

```yaml
name: named
uses: named
watches:
  recursion:
    enabled: true
  recursion-vpn:            # a second listener address with its own ACL
    check:
      type: dns
      host: 10.200.200.1
      query: example.com
      timeout: 3s
      expect: { rcode: NOERROR, answers: { op: ">", value: 0 } }
    for: { cycles: 2 }
    then:
      action: alert
      message: named on the VPN has not resolved example.com for ${rule.duration}
  resolver:
    enabled: true
  zone-authoritative:       # the zone the server is primary for is loaded
    check:
      type: dns
      host: 127.0.0.1
      query: example.internal
      qtype: SOA
      expect: { rcode: NOERROR, aa: true }
```

A log watch on named's own log catches what a probe from one address cannot:
`security: info: client ... denied (allow-` lines name every client an ACL
rejected, and `lame-servers: info: (broken trust chain|no valid RRSIG|RRSIG
failed to verify)` lines are real DNSSEC validation failures (each one a
`SERVFAIL` to a client). The `dnssec: info: validating ...: no valid signature
found` lines are not: a validating resolver logs them for every unsigned
delegation it proves insecure and still answers `NOERROR`.

PHP-FPM's `fpm` check compares the current `listen_queue` with
`variables.listen_queue_max` (default `0`). Add a sustained alert after
configuring the pool's `ping.path` and `pm.status_path`; the rule reuses the
existing check. The cumulative `max_children_reached` counter is informational,
since an old peak alone does not indicate current saturation.

```yaml
name: php-fpm8.4
uses: php-fpm8.4
variables:
  status_path: /status
  listen_queue_max: 5
watches:
  fpm:
    check:
      socket: /run/php/php8.4-fpm.sock
      optional: false
rules:
  alert-if-listen-queue-high:
    type: alert
    if:
      failed: { check: fpm }
    for: { duration: 2m }
    then:
      action: alert
      message: PHP-FPM ping/status is unavailable or its listen queue is high
```

The catalog leaves this rule opt-in so installations that disable the `fpm`
watch have no dangling check reference. Remove or disable the rule when disabling
that watch: validation refuses a rule that reads a disabled check. The rule alerts after two minutes of failed checks, including unavailable
ping/status endpoints. No pool configuration is changed by Sermo. For deeper
database checks, use an account restricted to monitoring; see
[`mysql-query-health.yml`](../examples/services/mysql-query-health.yml) for an
authenticated query check. The default credential-free MySQL/MariaDB probe
only reads the server greeting.

## Disabling and deleting inherited entries

```yaml
watches:
  http:
    enabled: false   # keep but disable
  ping:
    delete: true     # remove the inherited entry
rules:
  restart-if-http-fails:
    enabled: false   # a rule cannot read a disabled check
```

## Monitoring flag

The top-level `monitor` flag sets a service's monitoring behavior when the
daemon starts or reloads its configuration:

```yaml
name: web
uses: nginx
monitor: enabled    # enabled (default) | disabled | previous
```

- **`enabled`** (the default when the flag is absent): monitor on startup,
  preserving a pause created by a successful manual `stop` or `pause` through
  Sermo. This also applies to Docker containers and virtual machines.
- **`disabled`**: start paused on every daemon start or reload. The worker
  exists, so an operator can resume it with `sermoctl monitor SERVICE`.
- **`previous`**: restore the runtime state the service had before the daemon
  last stopped. On the very first run (no recorded state) it defaults to
  monitored.

Top-level `enabled: false` disables the service entirely; no worker is built.
With `monitor`, the worker exists and only check/rule execution changes.

The live state is toggled at runtime with `sermoctl monitor <svc>` /
`sermoctl unmonitor <svc>` and persisted in the state database under
`engine.state` (see [configuration](configuration.md)). Because that database
survives reboots, a `previous` service comes back up in whatever state an
operator last left it.

A pause created by a manual `stop` or `pause` survives daemon restarts and
configuration reloads even with `monitor: enabled`. A later successful manual
`start`, `restart`, `resume` or `repair` restores monitoring; `sermoctl monitor`
can also resume it explicitly. An independent `unmonitor` request survives
startup only with `monitor: previous`. See [Pausing monitoring](safety.md#pausing-monitoring).

Host watch documents use the same top-level
`monitor: enabled | disabled | previous` values; see
[configuration](configuration.md#host-watches).

A service may also carry its own `watches:` block — per-service watches that can
fire a hook/notification or compact `then.action`, and can use the service-scoped
`service`/`metric`/`process_count` check types. See
[Service watches](configuration.md#service-watches-scoped-to-a-service).
Host-global checks such as `terminal_sessions` also work there: place a
`tmux` or `screen` check under the SSH service to show its
configured users' terminal sessions in the Web UI Sessions panel. It does
not create a systemd/OpenRC service. Administrators may close one exact
displayed session; Sermo freshly revalidates its multiplexer-owned generation
and uses the configured client as that user, without signalling a guessed PID.
The windows inside a screen or tmux server are terminals of that session, not
SSH sessions: the SSH source leaves them out even though screen records them
in utmp with a remote-looking host, and closing the multiplexer session closes
them.
The remote deployment generator creates these checks for active multiplexer
namespaces that its read-only inventory can attribute to a local user; named
`tmux` sockets are kept separate, while inactive or unattributable namespaces
are omitted.

The packaged `fcron` profile treats more than one process in the service tree as
an active scheduled job. While that condition is active, its guard blocks
`restart` and `stop`, allowing the job to finish before an operator retries the
operation.

## Blocking operations while clients are connected

Restarting a database, cache or FTP server with active clients is a site policy,
not a catalog default. Add one of the opt-in examples to the concrete service
you enable: [MySQL](../examples/services/mysql-active-connections-guard.yml),
[PostgreSQL](../examples/services/postgres-active-connections-guard.yml),
[Redis](../examples/services/redis-active-connections-guard.yml), or
[ProFTPD](../examples/services/proftpd-active-connections-guard.yml). The
database examples count application sessions with read-only SQL; Redis uses its
native `connected_clients` metric; FTP uses `tcp_connections`, which counts
control-channel TCP sockets rather than authenticated users. See
[connection guards](rules.md#connection-guards) for the safety behavior.

## Login sessions and registered machines

The `systemd-machined` profile permits restart while virtual machines and
containers are registered. Their processes run in separate scope units, and
machined restores its registration state when it starts. Neither registered
guests nor the special `.host` entry block the operation. Its management API is
temporarily unavailable during restart; operations that use it may need retrying.

The `systemd-logind` profile permits restart with SSH and background sessions
that have no local seat. Its `block-stop-during-local-sessions` guard blocks
`stop` and `restart` if any session is attached to a seat, because Sermo's
stop/start sequence can release the device descriptors used by local sessions.
The guard reads its
[`seated_sessions`](rules.md#seated-sessions-seated_sessions) sensor, which
reads logind's own session records under `/run/systemd/sessions` instead of
asking logind over D-Bus: those records stay readable when logind has lost the
system bus, which is the state a restart has to repair. A seated session, or a
record or directory it cannot read, blocks the operation. Starting an inactive
manager remains available.

A restarted logind may not restore the sessions it tracked; it has been seen
dropping every session record on restart. logind then stops the manager
(`user@UID.service`) and everything under it of each user left with no session
and no linger file, including the panes of a `tmux` started from SSH. The `block-restart-while-users-unlingered` guard therefore
blocks `stop` and `restart` while the
[`users_without_linger`](rules.md#users-without-linger-users_without_linger)
sensor names any user logind tracks without
`/var/lib/systemd/linger/<user>`, or cannot read logind's user records. Create
that file for every user that must keep its processes (`loginctl enable-linger`
needs logind on the bus) or wait until they log out; the guard then permits the
operation.

The `gdm` profile holds `stop` and `restart` while a user is logged in on a
local seat. Restarting GDM ends every graphical session it hosts, so the
restart Sermo would run after a package update (a replaced binary, a stale
library, a new app version) must not happen under a logged-in user. Its
`block-stop-during-user-sessions` guard reads a `seated_sessions` sensor with
`class: user`: the greeter of the login screen is GDM's own session and does
not count, so GDM restarts normally while nobody is logged in. With a user
logged in each attempt is recorded, and notified, as blocked; the restart goes
through after the logout. A console login on the seat blocks it too, and so
does a session directory that cannot be read. To restart GDM anyway, log out
first or use `systemctl restart gdm`.

logind does not reconnect to a restarted system bus: the unit stays active
while `org.freedesktop.login1` has no owner, and every new login fails to get a
session scope (`Transport endpoint is not connected`). The `login1` watch
restarts logind after three consecutive cycles in that state. It requires the
`service` and `bus` watches, so a stopped unit or a dead bus skips it instead
of counting toward the restart. The restart passes the same guards: with a
logged-in user without linger it is blocked, and the block recorded, until
that user lingers or logs out. The profile's policy allows two restarts per
hour with a 15-minute cooldown.

The `dbus` profile's `block-restart-under-systemd` guard blocks `stop` and
`restart` of a running system bus on a host booted with systemd
(`/run/systemd/system` exists; the `systemd_booted_path` variable changes the
path). logind, NetworkManager, firewalld and other clients keep their dead
connection to the old bus, so a new bus is loaded by rebooting. A failed or
stopped bus can still be started, and OpenRC hosts keep the operation.

The local-seat and linger guards apply to manual operations and automatic restarts.
Session enumeration is a snapshot; a local login can arrive after inspection.
Use a maintenance window when new local sessions must also be prevented.
Both profiles retain operation locks, required preflight, exact process
identity checks and postflight health verification. Operator-supplied guards,
such as a package-update guard, continue to apply.

## Long-running database statements

The `mysql`, `mariadb` and `postgres` catalog services ship the
`alert-if-query-long-running` watch, a [`db_queries`](rules.md#running-database-statements-db_queries)
sensor: one `warning` per statement that runs longer than
`long_query_duration` (default `5m`), with the statement text, user, database
and client host, recovered when the statement ends. Each statement is its own
`event_notify` incident. The dashboard's Sessions panel and
`sermoctl sessions SERVICE` list the running statements.

| service | variable | default | meaning |
|---|---|---|---|
| `mysql`, `mariadb` | `db_socket` | `/run/mysqld/mysqld.sock` | Unix socket the watch connects to |
| `mysql`, `mariadb` | `defaults_file` | `/root/.my.cnf` | option file whose `[client]` credentials it uses |
| `postgres` | `host`, `port`, `monitor_user`, `database` | `127.0.0.1`, `5432`, `postgres`, `postgres` | connection, shared with the replication watches |
| all three | `long_query_duration` | `5m` | the alert threshold |

**Credentials.** On MySQL/MariaDB the watch connects the way `mysql` run by
root does: over `db_socket`, with the `user`/`password` of the `[client]`
(also `[client-server]`, `[client-mariadb]`, `[mysql]`) groups of
`defaults_file`. A missing file just means no password and the user defaults
to `root`, which works with the `unix_socket` authentication most
distributions give root. To list other accounts' statements the account needs
`PROCESS`; to cancel them from the Sessions panel it needs `CONNECTION_ADMIN`
(MySQL 8) or `SUPER`, or it can only cancel its own. On PostgreSQL
`monitor_user` needs `pg_monitor` to read other roles' statement text (the
default `postgres` superuser has it) and `pg_signal_backend` (or ownership of
the backend) to cancel a statement.

Debian and Ubuntu answer TCP logins on `127.0.0.1` with `scram-sha-256`, so
the passwordless `postgres` login fails there. Their `pg_hba.conf` does accept
`peer` logins on the Unix socket. Connect the watch through the socket as a
`root` role that holds only the two monitoring grants; `pg_hba.conf` stays
unchanged and no password is stored:

```sh
runuser -u postgres -- psql -c 'CREATE ROLE root LOGIN IN ROLE pg_monitor, pg_signal_backend'
```

```yaml
# /etc/sermo/services.local/postgres-16.yml — Debian/Ubuntu, peer on the socket
name: postgres-16
watches:
  alert-if-query-long-running:
    check:
      socket: /run/postgresql/.s.PGSQL.5432
      user: root
```

**Tuning per host** — a `services.local` override, without editing the service
file:

```yaml
# /etc/sermo/services.local/mariadb.yml — reporting server: long queries are normal
name: mariadb
variables:
  long_query_duration: 30m
watches:
  alert-if-query-long-running:
    check:
      exclude_users: [backup, etl]
```

```yaml
# /etc/sermo/services.local/mysql.yml — no statement alerts on this host
name: mysql
watches:
  alert-if-query-long-running:
    enabled: false
```

The catalog never ships an automatic kill. To cancel statements automatically,
add an explicit, scoped `then.kill_query` with its own `policy:` to the
concrete service — see [killing a statement](rules.md#running-database-statements-db_queries)
and [safety](safety.md#database-statement-kills).

## Saturated servers

A database or cache that answers "too many connections", "loading" or
"starting up" is [busy](rules.md#busy-servers): alive, refusing new work for a
cause outside the daemon. The catalog restart watches (`restart-if-ping-failed`,
`restart-if-ready-failed`, `restart-if-memcached-failed`, …) never fire on that
answer; the service shows as failing with the server's reason, and when only a
restart watch reads the probe Sermo sends one event saying the remediation was
withheld. A server that stops answering at all is still restarted.

To see saturation coming, these services also warn before the limit:

| service | watch | reading |
|---|---|---|
| `mysql`, `mariadb` | `alert-if-connections-near-limit` | `PROCESSLIST` rows as a share of `max_connections`, read as root through `db_socket` and `defaults_file` |
| `postgres` | `alert-if-connections-near-limit` | backends attached to a database as a share of `max_connections` minus `superuser_reserved_connections`, read as `monitor_user` (PostgreSQL 8.2 or later) |
| `redis`, `keydb` | `alert-if-connections-near-limit` | `connected_clients_pct`, `connected_clients` as a share of `maxclients` (from INFO, or `CONFIG GET` on an older server) |
| `memcached` | `alert-if-connections-rejected` | any rise of `rejected_connections` within 10 minutes, an `error` |

The `alert-if-connections-near-limit` watches are a `warning` from
`connections_used_limit` (80 %) and an `error` from
`connections_used_error_limit` (95 %), held for 2 minutes. Raise both together
on an instance that runs close to its limit by design:

```yaml
# /etc/sermo/services.local/mariadb.yml — a pooled application keeps 85 % open
name: mariadb
variables:
  connections_used_limit: 90
  connections_used_error_limit: 98
```

The MySQL and MariaDB reading connects like the mysql client run by root, which
keeps the server's one reserved connection, so it still answers while ordinary
clients already get error 1040. Find who holds the connections with
`sermoctl sessions mariadb` and the Sessions panel.

A cache that is merely busy is not broken either: `redis`, `keydb`,
`memcached` and `vinyld` (Vinyl Cache) alert on a hot worker thread (`alert-if-cpu-thread-high`, a
`warning` above 90 % of one core for 5 minutes, an `error` above 98 %) instead
of restarting it, which would drop every client and empty or reload the
dataset.

## Binary log size

The `mysql` and `mariadb` catalog services also ship `alert-if-binlog-large`,
a [`size`](rules.md#size-growth-size) check over the binary logs. It opens one
`error` incident while the files matching `binlog_pattern` take more than
`binlog_max_size` in total, or after they grow by `binlog_grow_by` within
`binlog_grow_within` — a bulk load, a replica that stopped purging or an
`expire_logs_days` that no longer fits the volume. Both limits belong to the
same check: while the total is already over `binlog_max_size`, a burst of
growth keeps that incident open and its message names both causes, but it
does not send a second alert. The check reports a measured `value` and the
watch carries its own alert rule: the incident is about what the server keeps
on disk, so it never reads the service `failed`.

The default pattern matches the usual basenames (`mariadb-bin.000123`,
`mysql-bin.000123`, `<host>-bin.000123`, `binlog.000123`) and the relay logs
under `/var/lib/mysql`. A host without binary logging matches nothing and
stays healthy. The directory before the first wildcard must exist: when
`datadir` lives elsewhere the check is unavailable until `binlog_pattern`
points at it, so a wrong path is never mistaken for "no binlogs".

| variable | default | meaning |
|---|---|---|
| `binlog_pattern` | `/var/lib/mysql/*bin*.[0-9]*` | glob summed on each run; set it when `datadir` or `log_bin_basename` differ |
| `binlog_max_size` | `20G` | error while the total exceeds this |
| `binlog_grow_by`, `binlog_grow_within` | `1G`, `30m` | error when the total grows this much within this window |
| `binlog_check_interval` | `5m` | how often the check runs; one glob and one `stat` per binlog each time |

Set a limit's variables to `""` to switch that limit off; at least one must
stay configured.

```yaml
# /etc/sermo/services.local/mariadb.yml — 7-day retention on a large volume,
# no growth alert
name: mariadb
variables:
  binlog_max_size: 60G
  binlog_pattern: "/srv/mysql/mariadb-bin.[0-9]*"
  binlog_grow_by: ""
  binlog_grow_within: ""
```

## MariaDB and MySQL replication watch

The `mariadb` and `mysql` catalog services ship `alert-if-replication-broken`, a
[`replication`](rules.md#replication-replication) check that opens one `error`
incident when, for 5 minutes, a replica thread (IO or SQL) is not running or the
replica is more than `replication_behind_limit` seconds (default `900`) behind its
source. The alert quotes the server's `Last_IO_Error` or `Last_SQL_Error`, for
example a source binlog cut short when the source ran out of disk. A replica
whose IO thread stops this way stays stopped until an administrator moves it
to the next binary log; nothing restarts it on its own.

It connects like the other catalog database watches, as the mysql client run
by root does: over `db_socket`, with the `[client]` account of `defaults_file`.
No password goes into the Sermo configuration.

The watch ships **disabled**, because a server without replication fails the
check. Enable it on every replica. In a master-master pair each node is the
other's replica, so enable it on both:

```yaml
# /etc/sermo/services.local/mariadb.yml — this server replicates
name: mariadb
watches:
  alert-if-replication-broken:
    enabled: true
```

Raise `replication_behind_limit` on a replica that applies large transactions,
where the lag spikes while one of them runs. Add
`replication_control: {start: true}` to the watch to offer the confirmed manual
`START REPLICA` in the dashboard.

The lag alone misses a replica that stopped receiving: until
`slave_net_timeout` expires its IO thread still reads `Yes` and, with its relay
log applied, it reports 0 seconds behind. To measure the
[binlog still pending](rules.md#replication-replication) from the source, give
the replica an account on the source with only `BINLOG MONITOR`, in an option
file, and add it to the watch with a bound. In a master-master pair the
account statements replicate to the other node:

```sql
-- on the source
CREATE USER 'sermo'@'10.0.0.%' IDENTIFIED BY 'change-me';
GRANT BINLOG MONITOR ON *.* TO 'sermo'@'10.0.0.%';
```

```ini
# /etc/sermo/mariadb-source.cnf on the replica, owned by root, mode 0600
[client]
user=sermo
password=change-me
```

```yaml
# /etc/sermo/services.local/mariadb.yml
name: mariadb
watches:
  alert-if-replication-broken:
    enabled: true
    check:
      source_defaults_file: /etc/sermo/mariadb-source.cnf
      pending_bytes: { op: '<', value: 1G }
```

The watch then also opens its incident when, for 5 minutes, more than 1 GiB
of the source's binary log is pending (not received or not applied), or when
the source cannot be asked.

## PostgreSQL replication watches

The `postgres` catalog service ships five replication sensors built on the `sql`
check: `alert-if-replication-slot-backlog`, `alert-if-logical-slot-unconfirmed`,
`alert-if-replication-slot-inactive`, `alert-if-replication-replay-lag` and
`alert-if-standby-replay-delay`. They are tuned by these variables:

| variable | default | meaning |
|---|---|---|
| `monitor_user` | `postgres` | role the replication queries connect as |
| `database` | `postgres` | database the queries connect to |
| `slot_backlog_mib` | `1024` | WAL retained by the most lagging slot, in MiB (warning) |
| `slot_backlog_error_mib` | `4096` | the same, escalating to error |
| `logical_unconfirmed_mib` | `512` | data a logical consumer has not confirmed, in MiB (warning) |
| `logical_unconfirmed_error_mib` | `2048` | the same, escalating to error |
| `replay_lag_mib` | `256` | sent but not replayed by the most lagging replica, in MiB (warning) |
| `replay_lag_error_mib` | `1024` | the same, escalating to error |
| `standby_delay_seconds` | `300` | how far behind a standby may fall, in seconds (warning) |
| `standby_delay_error_seconds` | `1800` | the same, escalating to error |

Each sensor is a `warning` at its first variable and
[escalates](rules.md#escalate-and-hold) to `error` past the `*_error_*` one;
raise both together. `alert-if-replication-slot-inactive` counts idle slots and
stays a `warning`: the WAL they retain is what the backlog watch grades.

The thresholds are plain numbers because a `sql` check compares numerically and
does not take size suffixes, so the queries return MiB and seconds directly.
Pick them well above the idle baseline: a healthy primary already retains around
16 MiB (one WAL segment) because a logical slot's `restart_lsn` trails by design.

**`monitor_user` must hold `pg_monitor`** (the default `postgres` superuser
does). A role without `pg_monitor` or `pg_read_all_stats` still sees rows in
`pg_stat_replication`, but with `sent_lsn`/`replay_lsn` as NULL for other
backends — the aggregate then collapses to `0` and the lag watches never fire,
silently. `pg_replication_slots` is readable by any role, so the slot watches
are unaffected.

These watches only make sense where replication actually happens. They ship
enabled; disable the ones that do not match the PostgreSQL role and replication
features on that host.

## Exim hints database maintenance

The `exim` catalog service exposes separate confirmed operator buttons for
`exim_tidydb` on the `callout` and `retry` hints databases. Its matching
service watches count the records, publish `records` metric series and can run
the same bounded cleanup command when the configured limit is exceeded.

Exim 4.99 and newer name the SQLite record table `tblblob`; older supported
releases use `tbl`. The catalog defaults `callout_db_table` and
`retry_db_table` to `tblblob`; set either to `tbl` on an older release. Where
a hints database is not SQLite, disable only its record watch
(`tidy-callout-db-if-large` or `tidy-retry-db-if-large`); the `exim_tidydb`
buttons remain available because that utility supports Exim's native hints
backend independently of the graph query.

## Exim mail-volume alerts

The `exim` catalog service alerts on a mass mailing (a stolen password, a
looping application, a spam run) from three angles, each tunable through a
variable:

| Watch | Signal | Warning variable (default) | Error variable (default) |
|---|---|---|---|
| `alert-if-queue-high` | queued messages (`-H` files under `spool_dir`/input, the figure `exim -bpc` prints) above the limit for 3 minutes | `queue_limit` (`200`) | `queue_error_limit` (`1000`) |
| `alert-if-msglog-backlog-high` | files under `msglog_dir`, counted recursively | `msglog_backlog_limit` (`200`) | `msglog_backlog_error_limit` (`1000`) |
| `alert-if-msglog-backlog-growing-fast` | msglog growth inside `msglog_growth_window` | `msglog_growth_limit` (`100`), `msglog_growth_window` (`2m`) | `msglog_growth_error_limit` (`500`) |
| `alert-if-memory-high` | resident memory of the Exim processes | `memory_limit_bytes` (`104857600`, 100 MiB) | `memory_error_limit_bytes` (`524288000`, 500 MiB) |

Each alert is a `warning` at its first variable and
[escalates](rules.md#escalate-and-hold) to `error` past the second, so a small
backlog reaches the chat channel while a mass mailing also reaches a notifier
with `min_severity: error`.

`alert-if-queue-high` also publishes the queue depth as a `messages` series.
The msglog counts are recursive because
`split_spool_directory` (the usual production setting) spreads the files over
62 hashed subdirectories, where a flat count reads zero. The memory ceiling is
absolute rather than a host percentage because Exim idles at a few tens of MB
and a mailing that pushes it to 3 GB is still under 5% of a 64 GB host.

Raise `queue_limit` on a relay that legitimately holds a deep queue, and raise
`queue_error_limit` with it: an error level that is not above the warning
threshold is ignored (`sermoctl config validate` warns about it). A
service-level override keeps the rest of the profile:

```yaml
name: exim
uses: exim
variables:
  queue_limit: "2000"
  queue_error_limit: "10000"
```

## Grafana Alloy saturation restarts

The `alloy` catalog service watches the collector from the outside, the way
its clients see it, and restarts it when it stops serving them. It was
reshaped after an Alloy built with Go 1.26 leaked one `MPTCP` socket per
accepted OTLP connection on a kernel with `net.mptcp.enabled=1`: at
`32761/32768` open files it stopped accepting connections — listen backlog
full, thousands of `CLOSE-WAIT` — while its own API kept answering over the two
keep-alive connections the monitor already held, and every local exporter
timed out for ten hours. The next day the leak came back on two hosts and the
profile, which only alerted, watched it happen again. The readiness and OTLP
watches now request a restart when the collector stops responding. FD usage
alone raises an alert unless the operator explicitly permits a restart.

| Watch | Signal | Action | Variable (default) |
|---|---|---|---|
| `ready` | `GET /-/ready` on the API port, on a fresh connection each cycle | restart after 2 minutes unreachable; also the `verify: true` check a restart must pass | `host` (`127.0.0.1`), `port` (`12345`) |
| `otlp` | disabled by default; when enabled, a valid empty JSON `POST /v1/logs` on the OTLP/HTTP receiver must answer 200 | restart after 2 minutes of failure | `otlp_port` (`4318`) |
| `restart-if-fds-high` | the worst process against its own soft open-files limit; the sensor Sermo injects into every service | alert after 3 minutes above the limit; restart requires explicit permission | `fds_limit` (`80%`), a service key rather than a variable |

`metrics` (`GET /metrics`) stays graph-only. The service `policy` bounds the
retries — `cooldown: 15m`, `max_actions: 2` per hour, backoff to one hour — so a
receiver that stops answering because of a downstream failure (a Loki that
rejects every push) costs at most two restarts an hour while the cause is
fixed. Like every remediation, these rules only simulate under
`dry_run: true`: the host's `defaults.dry_run` or the service's own `dry_run`
must be `false` for the restart to run, otherwise the daemon records
`would restart` events and nothing else.

A restart must also be able to clear the previous incarnation. An OpenRC
supervisor restart that leaves the old Alloy alive keeps `:4318` bound, and the
new process starts without its OTLP receiver (`bind: address already in use`,
which Alloy does not retry) while `/-/ready` still answers. The profile
therefore declares one exact `processes:` identity per init backend —
`main` (`user: ${user}`, default `alloy`, the packaged systemd unit) under
systemd and `main-openrc` (`user: ${openrc_user}`, default `root`, OpenRC's
`command_user`) under OpenRC — with `stop_policy.force_kill: auto`, so the stop
phase signals a residual Alloy it can verify and never a process it cannot
name. Override the variable of your backend when the host runs Alloy as another
user (a systemd drop-in with `User=root`, for example, needs `variables.user:
root`); an exact selector that never matches a live process blocks restart and
start (a reload still runs, then fails its health check), and the dashboard
marks Restart amber and Reload red until it matches. Any other survivor the kernel still places in the unit's own control
group receives `SIGTERM`, and `SIGKILL` through `force_kill: auto`; one without
that proof stays `orphan_processes` and the restart does not start a second
Alloy beside it.

Enable `otlp` only on an Alloy instance with an OTLP/HTTP receiver, and
override the port if needed:

```yaml
name: alloy
uses: alloy
dry_run: false
variables:
  otlp_port: 4319
watches:
  otlp:
    enabled: true
```

The probe sends `{"resourceLogs":[]}` with `Content-Type: application/json`.
It creates no log records but detects HTTP rejections, server errors and
timeouts. It cannot prove that nonempty exports reach a downstream destination.
Opening `/v1/logs` in a browser sends `GET` and normally returns 405; that does
not indicate a failed receiver. The check remains opt-in because an Alloy
instance without an OTLP/HTTP receiver must not enter a restart loop.

`optional: true` on this check makes a failed observation a warning for service
health; it does **not** suppress its rule. Once enabled, an absent or
unreachable receiver must still restart. Leave the watch disabled on instances
without that receiver.

## File-descriptor alerts (restart-if-fds-high)

Every catalog service whose processes discovery can attribute gets the `fds`
sensor Sermo injects: a service metric watching the process closest to its own
soft `RLIMIT_NOFILE`, and a rule, `restart-if-fds-high`, that alerts after
three minutes above `fds_limit` (`80%`). Restart is disabled by default;
`restart_on_fds_high: true` explicitly enables it. No profile
writes it; the profiles that used to ship an `alert-if-fds-high` watch, or an
absolute `fds` ceiling such as `50000` that never fires for a daemon whose
limit is `32768`, now rely on the injected sensor. The percentage is measured
per process — the process closest to its own limit — because the limit is per
process and that is the one that will fail `accept()` with `EMFILE`; see
[Metrics](rules.md#metrics) and
[`fds_limit`](configuration.md#fds--descriptors-against-the-process-limit-fds_limit).

If no process supplies a usable open-file limit, the percentage is unavailable;
it is not zero and the configured percentage threshold is still valid. An
absolute descriptor count can remain available. The service-state check reports
a stopped service independently.

Services whose control group holds workload they do not own get no sensor: a
service with any `delegated` selector or with `stop_policy.keep_children` is
skipped automatically. Among the packaged profiles that is `ssh`, `glusterd`,
`docker`, `containerd`, `virtnetworkd`, `virtqemud`, `libvirtd`, `cron`,
`fcron`, `networkmanager` and `lxc-monitord`, all through `keep_children`;
`libvirtd` also sets an explicit `fds_limit: false`, because a guest's helper
near its own limit describes the guest rather than the daemon. A host that runs a daemon with a deliberately
small limit, or one that lives near it by design, tunes or vetoes the sensor
per service without a catalog edit:

```yaml
name: mariadb
uses: mariadb
fds_limit: 95%              # or false to drop check and rule
restart_on_fds_high: false  # alert only (the default; overrides host opt-in)
```

## Auxiliary commands

`commands` declares named auxiliary commands. Sermo never runs them as generic
checks, but the **reserved names** are consumed by features:

- **`health`** — run by the `sermoctl apps`/`libs`/`services` listings and the
  WebUI application list to decide whether an installed application is healthy.
  It uses the same `preflight.<name>` then `commands.<name>` lookup as
  `version`, but only checks the exit code. When present, it takes precedence
  over `version` for app health; `version` remains display-only.
- **`version`** (and `version_short`) — run by the `sermoctl apps`/`libs`/
  `services` listings to report a service's version, and **each cycle** by the
  `version.on_change` monitor (see [Service health conditions](rules.md#service-health-conditions-version--state--config)).
  That monitor compares the numeric `version_short`, and an optional
  `version.on_change.level` (`major`/`minor`/`patch`, default `patch`) selects at
  which `a.b.c` granularity a change should alert.
  The monitor inherits the service's `dry_run` flag, so non-console notification
  delivery through that monitor is suppressed while the service is in dry-run
  mode. Top-level `event_notify` may still deliver its alarm events.
  When both exist, `preflight.version` takes precedence over `commands.version`.
  A version or health probe has the name of its program, so a `killall` meant for
  the daemon reaches it too. It runs with `SIGHUP` blocked, the signal that asks a
  daemon to reload. One that another signal ends runs once more a second later,
  and the app fails only when the second run fails.
  They also declare `version` and `version_short` variables with empty defaults
  for expansion; linked apps expose them to services as `${app_version}` and
  `${app_version_short}`. Other command-derived values can be declared with
  `export:`, whose default source is trimmed stdout and whose default value is
  empty.

Any other entry is informational only. A run can assert its outcome, the same
way a watch hook or `command` check does: `expect_exit` (default 0, or a list
such as `[0, 1]`) and optional `expect_stdout`/`expect_stderr` matchers — a
substring or an `{op, value}` comparison (`== != > >= < <= contains =~`).
Reserved commands may also set `user` (username or numeric UID) to execute the
argv as that OS user when Sermo has permission to switch users.

```yaml
commands:
  version:
    user: www-data
    command: ["apachectl", "-v"]
    timeout: 5s
    expect_exit: 0                                   # optional, default 0
    expect_stdout: { op: "=~", value: "Apache/2" }   # optional: match the output
```
