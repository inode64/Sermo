# Checks, conditions and rules

## Contents

- [Checks](#checks)
  - [Grading output with analyze: (pattern sets)](#grading-output-with-analyze-pattern-sets)
  - [Service health conditions (version / state / config)](#service-health-conditions-version--state--config)
  - [Egress interface (interface)](#egress-interface-interface)
  - [Check interdependencies (requires / skip_when_changed / skip_when_idle)](#check-interdependencies-requires--skip_when_changed--skip_when_idle)
  - [Reporting mode (reports)](#reporting-mode-reports)
  - [Severity (severity)](#severity-severity)
  - [TCP connections (tcp_connections)](#tcp-connections-tcp_connections)
  - [SSH terminal idle (ssh_idle)](#ssh-terminal-idle-ssh_idle)
  - [SMB sessions (smb_sessions)](#smb-sessions-smb_sessions)
  - [Terminal sessions (terminal_sessions)](#terminal-sessions-terminal_sessions)
  - [Ports](#ports)
  - [HTTP](#http)
  - [Cert](#cert)
  - [Database connection (mysql / mariadb)](#database-connection-mysql--mariadb)
  - [SQLite integrity (sqlite)](#sqlite-integrity-sqlite)
  - [Gluster cluster (gluster_cluster)](#gluster-cluster-gluster_cluster)
  - [Replication (replication)](#replication-replication)
  - [SQL query (sql)](#sql-query-sql)
  - [Running database statements (db_queries)](#running-database-statements-db_queries)
  - [MongoDB query (mongodb-query)](#mongodb-query-mongodb-query)
  - [InfluxDB query (influxdb-query)](#influxdb-query-influxdb-query)
  - [Size growth (size)](#size-growth-size)
  - [WebSocket (websocket)](#websocket-websocket)
  - [Clock drift (clock)](#clock-drift-clock)
  - [Edge sensors: a for: window suppresses them](#edge-sensors-a-for-window-suppresses-them)
  - [Default route (route)](#default-route-route)
  - [Firewall rules (firewall_rules)](#firewall-rules-firewall_rules)
  - [Failed init units (failed_units)](#failed-init-units-failed_units)
  - [An unreachable ceiling is not a ceiling](#an-unreachable-ceiling-is-not-a-ceiling)
  - [inotify limits (inotify)](#inotify-limits-inotify)
  - [USB device (usb)](#usb-device-usb)
  - [Stale mounts (stale_mounts)](#stale-mounts-stale_mounts)
  - [Seated sessions (seated_sessions)](#seated-sessions-seated_sessions)
  - [Users without linger (users_without_linger)](#users-without-linger-users_without_linger)
  - [Disk throughput (hdparm)](#disk-throughput-hdparm)
  - [Missing devices](#missing-devices)
  - [What a device that stopped answering still reports](#what-a-device-that-stopped-answering-still-reports)
  - [Hardware sensors](#hardware-sensors)
  - [Count](#count)
  - [Log matches (log)](#log-matches-log)
- [Metrics](#metrics)
- [Rules](#rules)
  - [Windows](#windows)
  - [Guards](#guards)
- [Remediation policy](#remediation-policy)
  - [Explicit init-unit checks](#explicit-init-unit-checks)
  - [Supervised workers (supervised_process)](#supervised-workers-supervised_process)

## Checks

Checks are single-shot probes under `checks` (and `preflight`, which reuses
the same schema without `requires` and `skip_when_changed`). A `checks` entry flagged `verify: true` also runs as the
post-operation start verification. Supported types:

The complete set of single-shot check types is defined centrally. Tests lock that list against the builder dispatch and configuration validation, and lock the connection-protocol list below against the `conn` registry, so advertised check types cannot drift from the code. (Multi-metric watch forms such as `net`/`icmp`/`swap` and `file`/`process` watches expand on these primitives.)

Connection-protocol checks (MySQL, PostgreSQL, Redis, Docker, libvirt, etc.) are registered by their protocol name with common aliases (e.g. `mysql`/`mariadb`, `fpm`/`php-fpm`).

| type          | style | passes when                                                        |
|---------------|-----------|--------------------------------------------------------------------|
| `tcp`         | health | a TCP connection to `host:port` succeeds                           |
| `tcp_connections` | condition | the number of local `ESTABLISHED` TCP sockets on `port` satisfies `count {op, value}` |
| `ssh_idle`    | condition | interactive SSH terminals idle for `idle_for`, or protected terminal sessions, satisfy their configured count predicate |
| `smb_sessions` | condition | Samba logical sessions satisfy a `count` predicate; groups workers for resource accounting and manual close |
| `terminal_sessions` | condition | the configured user's `tmux` or `screen` sessions satisfy a `count`/`attached`/`detached` predicate |
| `ports`       | health | a set of `host` ports satisfy an open/closed expectation (see Ports)|
| `http`        | health | the response matches `expect_status` (and optional headers/body/JSON, see HTTP)|
| `command`     | health | the command exits with `expect_exit` (default 0) and its output matches optional `expect_stdout`/`expect_stderr`; optional `user` runs it as a specific OS user; `on_change` alerts when its output changes (e.g. a version), array form only |
| `config`      | health | a native XML/JAR validator or config-test command (`apachectl configtest`, `nginx -t`, …) passes, and (with `on_change`) the config `path` is unchanged (see Service health conditions)|
| `supervised_process` | health | exactly one verified supervisor and worker in a unified cgroup, with a bounded respawn grace |
| `service`     | health | the backend status equals `expect` (active/inactive/paused/failed/unknown)|
| `nfsd_v3` | health | the kernel lists the exact `+3` token in `/proc/fs/nfsd/versions` |
| `file_exists` | health | a foreign flag/lock file exists (never under `<runtime>/locks`)     |
| `file`        | health | a path exists and is a regular file                                |
| `lockfile`    | health | one service-created regular lockfile candidate exists — gate with `requires: [service]`; it does not block operations |
| `binary`      | health | a path exists and is executable; optional `resolved_path` requires its fully resolved path to equal that absolute path                                    |
| `pidfile`     | health | a pidfile exists and references a running, non-zombie process that the service's `exe` selectors or init backend claim; executable identity is read live so a new daemon is not judged against an older process snapshot — gate with `requires: [service]` so a missing/stale pidfile is an error only while the service is active. A systemd service that is stopped and waits for its socket, path or timer unit has no pidfile yet, and the check is skipped |
| `socket`      | health | one Unix socket candidate exists — gate with `requires: [service]` for sockets created by the service |
| `libraries`   | health | all DT_NEEDED shared libraries of the binary can be resolved with the binary's ELF class and machine, each library's own RUNPATH/`$ORIGIN` searched first (native debug/elf, no ldd); `binary` is followed through its links on every run, and in a service it may be omitted to take the service's own executable, so a shared policy never pins a versioned file a package upgrade deletes; a script is followed to the absolute interpreter its first line names (one level; `#!/usr/bin/env` is not followed), so a Python daemon needs no `binary: /usr/bin/python3.13` that the next interpreter upgrade breaks |
| `process`     | health | a process matching `exe`/`exe_any`, `user` and/or `cmd` is in `state` (running/zombie/absent); a process still running a binary replaced on disk reads as running and names it: a health check that wants its daemon `running` becomes a verdictless state (the service reads `restart_required`, not failed) |
| `process_policy` | health | every process of a user account satisfies the allow/deny policy (alert-only; see configuration.md) |
| `unowned_processes` | health | no process sits outside every init unit or runs an executable no installed package owns (watch-only; optional `then.kill` gated by `kill_only_if`; see configuration.md) |
| `db_queries` | health | no MySQL/MariaDB/PostgreSQL statement matches the configured duration or resource thresholds; incidents tracked per statement (watch-only; see Running database statements) |
| `metric`      | condition | a sampled metric satisfies `op value` (see Metrics)                |
| `count`       | condition | the number of entries in a directory satisfies `op value` (see Count)|
| `log`         | condition | the lines appended to a log file (or glob) that match `regex` within `within` satisfy `count {op, value}` (see Log matches) |
| `storage`     | condition | a filesystem's space/inode predicates hold (`*_pct` accepts `%`; `*_bytes` requires K/M/G/T) |
| `load`        | condition | a load-average threshold holds (load1/load5/load15, optional per_cpu)|
| `users`       | condition | the count of logged-in users (from utmp) satisfies `count {op, value}`|
| `process_count` | condition | the number of processes (host-wide, or filtered by `user`/`exe`/`exe_dir`) satisfies `count {op, value}`; unavailable when the process table is incomplete or `user` does not resolve, so a guard denies |
| `hdparm`      | condition | a disk's `hdparm` read throughput crosses a threshold (`read`/`cached` MB/s) (see Disk throughput)|
| `sensors`     | condition | hwmon hardware sensors cross a threshold (`temp` °C / `fan` RPM / `voltage` V) (see Hardware sensors)|
| `smart`       | condition | a drive's SMART health/attributes and identity (failed verdict, `reallocated`, `pending_sectors`, `offline_uncorrectable`, `crc_errors`, `media_errors`, `wear`, `temperature`, `power_on_hours`) (see Hardware sensors)|
| `storcli`     | health | MegaRAID controller, enclosure, virtual/physical drive, cache protection, SMART/error and temperature health from StorCLI (see Hardware sensors)|
| `ssacli`      | health | HPE Smart Array controller, logical/physical drive, cache, battery/capacitor, SMART/media-error and temperature health from SSA CLI (see Hardware sensors)|
| `raid`        | condition | a Linux md software-RAID array is degraded/recovering (`degraded`/`recovering`/`arrays`) (see Hardware sensors)|
| `lvm`         | health | every LVM volume group and logical volume reports healthy (see Hardware sensors) |
| `stale_binary` | state | no attributed process runs a binary replaced on disk since it started (service-injected; also available explicitly) |
| `private_tmp` | state | no attributed process lost its systemd `PrivateTmp` directory on the host (service-injected, with `restart-if-private-tmp-lost`) |
| `process_identity` | health | the service's processes match one of its strict `main` selectors, the rule a start or restart applies before acting (service-injected; see [services](services.md#processes-by-executable-or-cmdline)) |
| `stale_libraries` | state | no executable shared-library mapping differs from the installed inode; `failed:` alerts, explicit service rules can restart after stable, complete main-process evidence; host inventories are advisory |
| `terminal_output` | health | no verified parent/child PTY output wait cycle persists; exact process selectors and unchanged evidence gate optional native output recovery (see [configuration](configuration.md#terminal_output--blocked-terminal-output)) |
| `strays`      | state | the init unit's control group holds no process outside the configured selectors (service-injected; also available explicitly) |
| `edac`        | condition | ECC memory errors from EDAC (`ce` correctable / `ue` uncorrectable) (see Hardware sensors)|
| `memory`      | condition | system RAM vs the kernel's MemAvailable (used_pct/available_pct/available_bytes) |
| `pressure`    | condition | kernel PSI stall time for cpu/memory/io (`some_*`/`full_*` avg10/60/300) |
| `fds`         | condition | system file descriptors vs `fs.file-max` (used_pct/free/allocated)  |
| `pids`        | condition | the kernel PID table vs the tighter of `kernel.pid_max` and `kernel.threads-max` (used_pct/free/count) |
| `diskio`      | condition | a block device's per-cycle I/O rates (util_pct/read_bytes/write_bytes/await_ms), plus cumulative read/written totals as readings |
| `conntrack`   | condition | the netfilter conntrack table vs its max (used_pct/free/count)      |
| `firewall_rules` | health | nftables/iptables has at least `min_rules` loaded rules (see Firewall rules) |
| `failed_units` | condition | the count of init units in a failed state satisfies `count {op, value}` (default `> 0`; see Failed init units) |
| `stale_mounts` | condition | the count of filesystems still mounted from a block device the kernel no longer has satisfies `count {op, value}` (default `> 0`; see Stale mounts) |
| `seated_sessions` | condition | the count of systemd-logind sessions attached to a seat, optionally of the listed `class`, satisfies `count {op, value}` (default `> 0`; see Seated sessions) |
| `users_without_linger` | condition | the count of users systemd-logind tracks that have no linger file satisfies `count {op, value}` (default `> 0`; see Users without linger) |
| `inotify` | condition | the per-user inotify instance/watch limits satisfy their `{op, value}` predicates (see inotify limits) |
| `route`       | health | an up default route exists, optionally egressing a given `interface` (see Default route)|
| `usb`         | health | a USB device matching `device` (vendor:product) and/or `serial_number` is connected (see USB device) |
| `clock`       | health | local wall-clock offset stays within `max_offset`, measured against the configured NTP `servers` or (`source: chrony`) the local chronyd |
| `net`         | condition | one interface metric (`metric: state\|speed\|errors\|address`) holds — single-metric form of the net watch |
| `icmp`        | condition | one ping metric (`metric: state\|latency`) against `host`, optionally bound to an `interface` |
| `swap`        | condition | one swap metric (`metric: usage\|io`) holds — single-metric form of the swap watch |
| `zombies`     | condition | the count of zombie processes satisfies `count {op, value}`         |
| `oom`         | condition | the kernel OOM-kill count rose by `delta {op, value}` since last cycle|
| `coredump`    | condition | systemd-coredump took in more core dumps than `delta {op, value}` since last cycle (default `> 0`) |
| `cert`        | health | a TLS certificate is expiring/invalid, or its algorithm/issuer changed (see Cert)|
| `mysql` / `mariadb` | health | a MySQL/MariaDB server answers: with no credentials it reads the handshake greeting (liveness + version); with a user/password it authenticates and reads the version in one query (see Database) |
| `mongodb` / `mongo` | health | a connection to a MongoDB server authenticates, pings and reports its version and replica-set `role` for `expect`/`on_change` (see Database) |
| `postgres` / `postgresql` | health | a connection to a PostgreSQL server authenticates and responds (see Database) |
| `redis` / `valkey` | health | a connection to a Redis/Valkey server authenticates and answers PING; exposes role, replication, persistence and memory from INFO for `expect` (see Database) |
| `memcached` / `memcache` | health | a memcached server answers `stats`; exposes version, connections, hits/misses, items, bytes and evictions for `expect` (see Database) |
| `imap`        | health | an IMAP server greets OK (anonymous) and, with credentials, LOGIN succeeds (see Database) |
| `pop` / `pop3` | health | a POP3 server greets +OK (anonymous) and, with credentials, USER/PASS succeeds (see Database) |
| `smtp`        | health | an SMTP server greets 220 + EHLO (anonymous) and, with credentials, AUTH PLAIN succeeds (see Database) |
| `smtp_acceptance` | health | a destination MX accepts this host's SMTP envelope through `RCPT TO`; the probe never sends `DATA` (see Database) |
| `nntp` / `nntps` | health | an NNTP server greets 200/201 (anonymous) and, with credentials, AUTHINFO USER/PASS succeeds (see Database) |
| `ftp`         | health | an FTP server greets 220 (anonymous) and, with credentials, USER/PASS login succeeds (see Database) |
| `ssh`         | health | an SSH server completes key exchange (anonymous: host key + banner); with credentials, login succeeds; `on_change` alerts on host-key change (see Database) |
| `fpm` / `php-fpm` | health | a PHP-FPM pool answers a FastCGI `/ping` with `pong`; an optional `status_path` exposes pool metrics for `expect` (Unix socket or TCP, see Database) |
| `dns`         | health | a DNS server answers a query (NOERROR/NXDOMAIN) for `query` (see Database) |
| `ntp`         | health | an NTP server answers with a synchronized time (server mode, stratum 1–15); exposes leap, precision, root delay/dispersion and reference id for `expect` (see Database) |
| `chrony` / `chronyd` | health | the local chronyd answers on its command port; exposes tracking (stratum, offset, leap, skew, frequency) and source counts for `expect` — use this, not `ntp`, for a chrony client that serves no NTP (see Database) |
| `snmp`        | health | an SNMP agent answers a system GET (v2c community or v3 user/password); exposes sys name/contact/location/uptime for `expect`; `on_change` alerts on device-identity change (see Database) |
| `tftp`        | health | a TFTP server answers an RRQ with a valid packet (DATA or ERROR) (see Database) |
| `ldap`        | health | an LDAP directory accepts an anonymous bind, or a simple bind with credentials (see Database) |
| `ajp`         | health | an AJP13 connector (e.g. Tomcat's 8009) answers a CPing with CPong (see Database) |
| `ipp` / `cups` | health | an IPP server (CUPS/cupsd) answers an IPP request with a valid response (see Database) |
| `rsync` / `rsyncd` | health | an rsync daemon sends its `@RSYNCD:` greeting (see Database) |
| `dhcp` / `dhcpd` | health | a DHCP server answers a DHCPDISCOVER with a DHCPOFFER (see Database) |
| `dhclient` / `dhcp-client` | health | a local DHCP client has UDP/68 bound in `/proc/net/udp` (see Database) |
| `rspamd`      | health | an rspamd worker answers `GET /ping` with `pong` (see Database) |
| `libvirt` / `libvirtd` | health | a libvirt daemon answers RPC; exposes VM counts (`domains.active`…), node capacity and a VM's state for `expect`/`on_change` (see Database) |
| `dbus`        | health | a D-Bus daemon answers `GetId`; named objects support read-only peer, introspection and scalar-property probes without activation (see Database) |
| `avahi` / `avahi-daemon` | health | the Avahi daemon answers `GetVersionString` over its D-Bus API (see Database) |
| `syncthing`   | health | a Syncthing instance answers `/rest/noauth/health` with `{"status":"OK"}` (see Database) |
| `docker`      | health | the Docker Engine answers `/info`, exposing container counts (running/paused/stopped), images and a container's state/health for `expect`/`on_change` (see Database) |
| `unifi` / `unifi-controller` / `unifi-network` | health | a UniFi Network controller answers `GET /status` with `meta.rc == "ok"` on 8443 (see Database) |
| `influxdb` / `influx` | health | an InfluxDB server answers `/health` (or `/ping`) and reports its version on 8086 (see Database) |
| `prometheus` / `prom` | health | a Prometheus server answers `/api/v1/status/buildinfo` (or `/-/healthy`) on 9090 (see Database) |
| `cloudflared` / `cloudflare-tunnel` | health | a Cloudflare Tunnel daemon answers `/metrics` on 60123 with `cloudflared_` metrics (see Database) |
| `clamd` / `clamav` | health | a ClamAV daemon answers `VERSION` with its engine version (see Database) |
| `spamd` / `spamassassin` | health | the SpamAssassin daemon answers `PING` with `PONG` (see Database) |
| `nut` / `ups` / `upsd` | health | NUT's upsd answers `VER`; a UPS exposes its variables (status, battery charge/runtime, load, voltages) for `expect`/`on_change` (see Database) |
| `smb` / `samba` / `cifs` | health | an SMB/CIFS server negotiates (and, with credentials, authenticates) (see Database) |
| `acpid`       | health | the ACPI event daemon accepts a connection on its Unix socket (see Database) |
| `fail2ban`    | health | fail2ban-server accepts a connection on its control socket (see Database) |
| `lvmpolld`    | health | LVM's poll daemon answers a `hello` request with `OK` over its socket (see Database) |
| `rpcbind` / `portmap` / `portmapper` | health | the RPC portmapper answers an RPC NULL call (see Database) |
| `nfs` / `nfs-server` / `nfsd` | health | an NFS server answers an RPC NULL call on 2049 (see Database) |
| `mountd` / `rpc.mountd` / `nfs-mountd` | health | the NFS mount daemon answers an RPC NULL call to MOUNT (100005) (see Database) |
| `statd` / `rpc.statd` / `nsm` / `nfs-statd` | health | the NFS status monitor answers an RPC NULL call to NSM (100024) (see Database) |
| `nebula` / `nebula-vpn` | health | a Nebula mesh-VPN node answers an unknown-tunnel packet with a `recv_error` on 4242/udp (see Database) |
| `openvpn` / `ovpn` | health | an OpenVPN server answers a hard-reset-client with a hard-reset-server on 1194 (see Database) |
| `rdp` / `ms-wbt-server` | health | a Remote Desktop server answers the X.224 connection negotiation (see Database) |
| `guacd` / `guacamole` | health | the Guacamole proxy daemon answers a `select` with a complete `args` instruction (see Database) |
| `asterisk` / `ami` | health | an Asterisk PBX sends its AMI `Asterisk Call Manager/<version>` greeting (see Database) |
| `sieve` / `managesieve` | health | a ManageSieve server sends its capability greeting ending in `OK` (see Database) |
| `mqtt`        | health | an MQTT broker accepts a CONNECT (CONNACK return code 0) (see Database) |
| `amqp` / `rabbitmq` | health | an AMQP 0-9-1 broker sends a valid Connection.Start greeting (see Database) |
| `kafka`       | health | a Kafka broker/controller answers an unauthenticated `ApiVersions` request; exposes the listener `role` (broker/controller) and `produce_api`/`vote_api` flags for `expect` (see Database) |
| `varnish` / `varnishadm` | health | the Varnish or Vinyl Cache management CLI answers with its banner/auth challenge (see Database) |
| `ceph` / `ceph-mon` | health | a Ceph monitor sends its messenger `ceph v…` banner (see Database) |
| `glusterfs` / `glusterd` / `gluster` | health | a GlusterFS node accepts TCP connections to glusterd on 24007 (see Database) |
| `gluster_cluster` | health | the local Gluster CLI verifies peer membership, volume/bricks/self-heal state and optional heal limits (see Gluster cluster) |
| `openvswitch` / `ovs` / `ovsdb` / `ovsdb-server` | health | ovsdb-server serves a readable `Open_vSwitch` database over OVSDB JSON-RPC (see Database) |
| `sqlite` | health | a SQLite database file passes `PRAGMA integrity_check` (see SQLite) |
| `replication` | health | MySQL/MariaDB replication is healthy: both replica threads run, lag optionally bounded (see Replication) |
| `sql`         | condition | a SQL query's scalar result compares (`== != > >= < <= contains =~`) against a value (see SQL query) |
| `mongodb-query` | condition | a MongoDB document count / aggregation / command result compares against a value (see MongoDB query) |
| `influxdb-query` | condition | an InfluxQL (1.x) or Flux (2.x) query's scalar result compares against a value (see InfluxDB query) |
| `size`        | condition | the total size of a file, directory or glob pattern exceeds `max`, or grows by at least `grow_by` within `within` (runaway growth) (see Size growth) |
| `websocket` | health | a WebSocket endpoint completes the RFC 6455 opening handshake (see WebSocket) |

The `storage` check also verifies the **mount** of its `path` — see
[storage and mount units](configuration.md#storage-and-mount-units).

`process` checks and process condition leaves match real UID/GID values read
from `/proc/<pid>/status`. A configured `user:` or `group:` name is resolved
through `engine.user_lookup`; if the name cannot be resolved it fails closed and
matches no process. Numeric UID/GID values avoid host identity-service ambiguity.

The `command` check asserts the command's outcome: `expect_exit` (default 0,
or a list such as `[0, 1]`) and optional `expect_stdout` / `expect_stderr`
matchers — a plain string requires that substring, or an `{op, value}` mapping
compares the trimmed output (`== != > >= < <= contains =~`). A command killed by
a signal has no exit code to compare: it fails a health check whatever
`expect_exit` lists, and a guard or a condition reads it as unavailable, never
as a false condition. A failed command's message quotes the reason it printed:
the first line of stderr (of stdout when stderr is empty), joined with the next
when it only introduces it, or, for a Python traceback, the line that names
its exception (the last one shaped like `ValueError: …`, past any note and the
frames an exception group draws). Sermo keeps the first 16 MiB of each of stdout and stderr
and discards the rest while the command runs on, so a matcher or an `analyze:`
pattern never sees what comes after.

A command whose **own program cannot load a library** it needs observed
nothing about its target: the dynamic loader's `error while loading shared
libraries` or `version … not found (required by …)`, a Python traceback that
ends in `ModuleNotFoundError` or `ImportError`, or Perl's `Can't locate … in
@INC`. On a non-zero exit, whatever `expect_exit` lists, the result reads
`exit 1; program could not load a library: ModuleNotFoundError: No module
named 'prettytable'`, carries that line as `missing_library`, is graded
`warning` unless the check declares a `severity`, and is
[advisory](#advisory-evidence-in-a-rule-that-alerts-and-acts): no restart can
install the library. A health check reads it as failing and a condition or
verdictless one as unavailable; an active service shows `warning` with
`state_reason: check_library_missing`, and its SLA is unaffected. A preflight
that runs the same program still blocks the operation.

```yaml
checks:
  queue-drained:
    type: command
    user: appqueue             # optional: username or numeric UID on the host
    command: [/usr/local/bin/queue-depth]
    expect_exit: 0
    expect_stdout: { op: "<", value: 100 }   # fewer than 100 items queued
    expect_stderr: { op: "==", value: "" }   # nothing written to stderr
```

`if_exists: /absolute/path` is for a command that works on an optional file: a
validator of a config file the daemon runs fine without. While that path is
absent the command does not run and the check holds (`… does not exist; command
not run`); once it exists the command is the verdict. It replaces a shell
wrapper around `test -e`:

```yaml
preflight:
  config:
    type: command
    command: [/usr/bin/dockerd, --validate, --config-file=/etc/docker/daemon.json]
    if_exists: /etc/docker/daemon.json
```

`user` runs the command as that OS user (Linux only). Sermo still executes the
argv directly, never through a shell; the daemon/CLI process must have permission
to switch user (normally by running as root), and an unresolved user or unsupported
runner fails the check closed. Like `runuser`, the command gets that user's
`HOME`, `USER` and `LOGNAME`, so clients find their own `~/.my.cnf` or
`~/.pgpass`.

With a `unit:`, the first numeric token of the command's stdout publishes as
the check's `value` series in that unit — `exim -bpc` becomes a queue-depth
graph with two lines of YAML. Output with no leading number — including `nan`
and `inf`, which are not readings — simply records no sample (a gap), never a
failure; the exit code and matchers stay the verdict. The same holds for the
`value` of a `sql`, `mongodb-query` or `influxdb-query` result.

**JSON output.** A command that prints JSON (`vinylstat -1 -j`,
`varnishstat -1 -j`, a tool's `--format json`) can be asserted the way an `http`
check asserts its response. `expect_json` maps a [JSON path](#json-paths) to a
scalar (equality) or an `{op, value}` comparison, with the `http` semantics.
`max_increase` + `within` bound how far a numeric value may rise inside a
sliding window, exactly like the protocol checks' growth bound (see **Growth
bound** under the connection-protocol checks): a bound of `0` turns a
since-start error counter into an event.

In the same batch the Varnish and Vinyl counter checks for one service share
a single `-1 -j` sample with their combined `-I` filters. The binary, runner
and timeout must agree. Each alert keeps its own counters and window.
Checks that require a specific user or match raw output run separately.

```yaml
watches:
  alert-if-child-crashed:
    check:
      type: command
      # Quote "-1": an argv is a list of strings, and YAML reads -1 as a number.
      command: [/usr/bin/vinylstat, "-1", -j, -I, MGT.child_panic, -I, MGT.child_died]
      timeout: 10s
      severity: error
      max_increase:                               # any new panic or child death…
        'counters["MGT.child_panic"].value': 0
        'counters["MGT.child_died"].value': 0
      within: 15m                                 # …inside the last 15 minutes
    then:
      action: alert
      message: Vinyl Cache child process crashed
```

Stdout is decoded once per cycle. Once the exit code,
`expect_stdout`/`expect_stderr` and `version_match` pass, `expect_json` is
evaluated, then `max_increase`, then `analyze:` and `on_change`. Stdout that is
not JSON fails the check, and so does a missing `expect_json` path; a
`max_increase` value that is missing or not a number makes the check
unavailable. Every cycle whose output decodes advances the
windows, even when an earlier assertion fails; a run failure or a timeout
(unavailable) and an unexpected exit (failing) advance none.

The same `expect_exit` / `expect_stdout` / `expect_stderr` fields are available
on a watch hook (`then.hook`) to validate the hook command's result, but
`then.hook` does not use `user`. A hook's `timeout` is optional: without one it
gets `engine.default_timeout`, so no hook command runs unbounded. A single-check watch may also declare
`then.recover_hook` with the same shape: it runs **once on the failed-to-ok
edge** — when a firing watch stops firing — never while healthy and never per
healthy cycle, with the same environment as `then.hook` plus
`SERMO_EVENT=recovered`. Dry-run reports it instead of executing it, and panic
mode suppresses it. The stateful `file`/`process` watches fire per path/PID and
do not accept it.

For systemd jobs that fail and immediately restart, sampling current failed
units can miss the failure. A bounded journal query can retain that evidence
in a host watch (or the same check in a service's `watches`):

```yaml
name: recent-job-failures
interval: 1m
check:
  type: command
  command:
    - journalctl
    - --since=-10min
    - --no-pager
    - --quiet
    - --output=cat
    - --lines=20
    - --grep=Failed with result '(timeout|exit-code|signal)'
  expect_exit: [0, 1]  # journalctl returns 1 when no lines match
  expect_stdout: { op: "==", value: "" }
  expect_stderr: { op: "==", value: "" }  # do not accept journal read errors
  timeout: 5s
```

An empty result passes; matching failures remain visible for ten minutes.
Choose a narrow expression for the jobs of interest. Unlike a `log` check,
this queries retained journal history even on its first cycle and after reload.
It requires readable systemd journals and a journalctl version with `--grep`.

### Grading output with `analyze:` (pattern sets)

`expect_*` is a single pass/fail assertion. To grade an *otherwise-passing*
command's output into **warning** or **error**, add an `analyze:` block. It references reusable rule sets from `catalog/patterns/`
(category `patterns`; `sermoctl patterns catalog` lists them all,
`sermoctl patterns` those in use) and can add or silence rules per
check:

```yaml
checks:
  config:
    type: command
    command: ["/usr/bin/named-checkconf"]
    analyze:
      use: [common]            # inherit catalog/patterns sets, in order
      silence: [deprecated]     # drop inherited rules by id
      rules:                    # service-local rules, evaluated FIRST (precedence)
        - { id: zone-ok, match: "(?i)loaded serial", severity: ok }
```

A pattern set is a `patterns` document (under `catalog/patterns/`) with an ordered, id'd rule list:

```yaml
name: common
rules:
  - { id: backup-now, match: "BACK UP DATA NOW",   severity: error }
  - { id: deprecated, match: "(?i)deprecated",      severity: warning }
```

- `match` is a Go RE2 regex (`(?i)` for case-insensitive); `severity` is `ok`
  or one of the [severity levels](#severity-severity) (`debug` | `info` |
  `warning` | `error` | `critical`); optional `stream` is `stdout` | `stderr` |
  `both` (default `both`).
- **Evaluation:** the resolved rule list is the check's local `rules` first (so a
  service `ok` whitelist or stricter rule overrides an inherited one), then the
  `use` sets in order (minus `silence`d ids). Per output line the first matching
  rule wins (an `ok` match whitelists that line); the check's severity is the
  maximum over all lines.
- **Validation:** local `rules` must be a list, even when `use` supplies inherited
  patterns. Omit it or use `rules: []` when there are no local rules; a mapping,
  scalar or `null` is rejected rather than silently dropped.
- **Result:** `error` or `critical` → the check fails as required; `warning`,
  `info` or `debug` → the check fails as *optional* (does not block
  start/restart/reload/resume or drive remediation by itself); no match → the
  check passes. When the check declares no `severity:` of its own, the
  matched grade is the failure's severity. A declared severity grades the
  check's failures: it may lower an advisory match, but never raises one — a
  `deprecated` warning stays a warning under `severity: error`. The matched
  `pattern_id` and line are in the result data.
- **Precedence:** exit-code → `expect_*` → `analyze`. The analyzer only grades a
  command that already passed its exit-code and `expect_*` checks.

### Service health conditions (version / state / config)

A resolved service that has `preflight.config` automatically receives the
periodic check `checks.configuration` (default interval `15m`). A failure is an
`error` incident unless `preflight.config` declares another `severity:`, because
the required preflight then refuses every operation on the service, automatic
recovery included. A test that does not finish within its `timeout` is a
`warning` at most: it found nothing wrong, and a host whose disks are saturated
can run it out of time with a valid configuration. A failure makes an active
service `warning` with `state_reason: configuration_invalid`
(`configuration_warning` when only an `analyze:` pattern graded `warning`
matched) rather than `failed`, remains outside SLA, and is visible in the Web UI
and through `sermoctl status`; `sermoctl preflight SERVICE` reruns the required
form on demand. The required preflight still blocks an
operation. The `config.on_change` block below is optional and adds persistent
change detection plus notifications; it is not required for health visibility.

A service can enable three standard health monitors with two short
declarative blocks — **`version:`** and **`config:`** — that **reuse the version
and config commands the catalog service already defines** (`commands.version` and
`preflight.config`). Sermo synthesizes a per-service monitor (a watch, built once
so change detection persists) from each:

```yaml
# catalog service (e.g. apache.yml) — already defines these, unchanged:
commands:
  version: { command: [apachectl, -v] }
preflight:
  config: { type: command, command: [apachectl, configtest] }

# service (services/apache.yml) — opt into the monitors:
uses: apache
version:
  on_change: { notify: [ops-email] }      # alert when the version changes
  # on_change: { notify: [ops-email], level: minor }   # …only on major/minor bumps
config:
  on_change: { notify: [ops-email] }      # alert when the config is invalid…
  path: [/etc/apache2/apache2.conf]       # …or (optional) when this file changes
```

- **Version changed** — `version.on_change` runs the catalog service's version command and
  alerts (notifying the listed notifiers) when its version changes — an unexpected
  upgrade/downgrade. Needs `commands.version` (or `preflight.version`) in the
  catalog service. The comparison is on the numeric **`version_short`** (`a.b.c`),
  so noise in the version banner (build dates, suffixes) does not trigger it. An
  optional **`level`** chooses the significant granularity:
  - `major` — only `a` changes fire (`1.4.2 → 1.9.0` is ignored; `1.x → 2.x` fires).
  - `minor` — `a` or `b` changes fire (patch releases ignored).
  - `patch` *(default)* — any `a.b.c` change fires.

  When the version output carries no parseable number, the monitor falls back to
  comparing the raw line so a change is never missed.
- **Config invalid / changed notification** — `config.on_change` runs the catalog service's
  `preflight.config` test and alerts when it **fails** (invalid config); with a
  `path` it also alerts when a config file changes. A **custom `preflight:`** on
  the service replaces the catalog service's `preflight.config`, and the monitor then uses
  that command, including its `user` field when present.
- **State not errored** — the existing `service` check covers this: it alerts when
  the unit is not in the expected state (`failed`/`unknown`) or the backend cannot
  be queried.

  ```yaml
  checks:
    state: { type: service, expect: active }
  ```

  A systemd service that is inactive while an active socket, timer or path unit
  would start it on demand reads `idle`: it passes `expect: active` and shows no
  missing processes. `virtlogd` on a host with no running guest is the usual case.
  A `control: libvirt-network` service reads `idle` the same way while the daemon
  named by its `control.skip_when_idle` waits for its socket.
  The inline `service:` and `failed: {service: …}` leaves of the service's rules
  read the same state, so `service: {state: inactive}` does not hold for an idle
  unit and a start rule leaves it to its activation unit.
  Operations are unaffected: `sermoctl stop` and `start` still see it inactive.

`on_change.notify` follows the usual notify precedence (omit to inherit the global
`notify` default, or `none` to suppress). A service-level `dry_run: true`
suppresses non-console notification delivery for these service-owned monitors;
`wall` still delivers. Top-level `event_notify` can independently deliver
their alarm events. The underlying `command` (`on_change`) and `config` check
types can also be used as host watch documents when you want a hook or a
standalone command.

#### Native XML and Java archive validation

A `config` check with `format: xml` or `format: jar` validates `path` without
starting a command. `path` is an absolute clean path or a list of paths;
`format` and `command` are mutually exclusive. Both formats work in preflight,
service checks and host watches. Invalid content fails health; an unreadable
file or canceled observation is unavailable. Both block required preflight.

```yaml
preflight:
  config: { type: config, format: xml, path: /etc/app/server.xml }
  archives: { type: config, format: jar, path: /usr/share/app/app.jar }
```

`xml` checks a single complete XML document, matching elements, namespaces and
attributes. It accepts UTF-8 XML 1.0 without DTDs or entity declarations, with
limits of 16 MiB per file and 256 nested elements. It checks document syntax,
not the application's schema; keep application validators such as `nginx -t`
when they enforce application-specific rules.

`jar` verifies every ZIP member's CRC and follows the main manifest's
`Class-Path`, including continuation lines. Only local JAR references are
accepted. Archives and their resolved parent directories must be root-owned
and not writable by group or others. Root archives must exist and be nonempty
regular files. Missing optional manifest dependencies are allowed only below
verified safe parents. Limits: 256 archives, 512 MiB per compressed archive,
1 GiB of expanded content across the closure, and 64 KiB for each manifest's main section.
`on_change` also fingerprints manifest dependencies, including missing ones,
so installing an optional dependency is observable. A watched file that cannot
be examined, for example on a stale network mount, makes the check unavailable
and is not a change.

### Egress interface (`interface`)

On a **multi-homed host** (several NICs) a network check can be pinned to leave
through a specific interface with the optional **`interface`** field. The value
may be an **interface name**, an **IP** the interface carries, or its **MAC**, and
may be a **single value or a list**:

```yaml
checks:
  gw-via-wan:
    type: icmp
    host: 8.8.8.8
    metric: state
    expect: up
    reports: health                 # `expect: up` names the healthy side
    interface: eth1                 # by name
  db-on-mgmt:
    type: tcp
    host: 10.0.0.5
    port: 5432
    interface: 192.168.1.2          # by IP it carries
  api-by-mac:
    type: http
    url: https://10.0.0.9/health
    interface: "00:11:22:33:44:55"  # by MAC
  gw-redundant:
    type: icmp
    host: 8.8.8.8
    metric: state
    expect: up
    reports: health
    interface: [eth0, eth1]         # two uplinks
    interface_match: any            # any (default) | all
```

- **Optional.** Omit `interface` (the default) and the probe uses normal routing
  across **all** interfaces, exactly as before — nothing changes unless you set it.
- **Value forms.** `eth0` (name), `192.168.1.2` (an address on the interface), or
  `00:11:22:33:44:55` (MAC) — all resolve to the same interface. A **list** pins
  the check to several interfaces.
- **`interface_match`** (only meaningful with a list): **`any`** (default) — the
  check passes if the probe succeeds through **at least one** interface (failover/
  redundant-link monitoring); **`all`** — it passes only if the probe succeeds
  through **every** listed interface (verify each path independently). The
  per-interface outcome is in the result data under `interfaces`. Interfaces are
  tried in order, each with an equal share of the time left in `timeout`
  (`connect_timeout` for a `ports` check), so a silent link cannot use up the
  next one's time. Size it for the slowest path you expect.
- **Mechanism.** For TCP/UDP — including HTTP/3's QUIC socket — it binds the
  socket with `SO_BINDTODEVICE`, forcing egress through that interface
  regardless of the routing table; for `icmp` it binds the probe to the
  interface's IPv4 (the `ping -I <addr>` mechanism).
  **Linux only**, and `SO_BINDTODEVICE` needs `CAP_NET_RAW` (root) — if the
  interface does not exist or the daemon lacks privilege the check **fails** rather
  than silently using the wrong link.
- **Where it applies.** `tcp`, `ports`, `icmp`, `websocket`, `clock`, and every
  connection-protocol check that dials TCP/UDP — native probes and driver-backed
  probes with a custom dialer such as `mysql`, `postgres`, `mongodb`, `ldap`,
  `libvirt`, `redis`, `smtp`, `smtp_acceptance`, `dns`, `ntp`, `chrony`, `nfs`, `dhcp`, `openvpn`,
  `nebula`, `tftp`, …, plus HTTP-based protocol probes such as
  `influxdb`/`prometheus`/`cloudflared`/`syncthing`/`unifi`/`rspamd`/`ipp` —
  honors the **full list + `interface_match`**. The standalone `http` check,
  `cert` with a `host`, `sql`, `replication` (its source connection too),
  `mongodb-query`, `influxdb-query` and a `db_queries` watch honor a **single**
  interface (the first listed). A check that dials a Unix
  socket instead of a host (`chrony` with `socket:`, `docker`, `libvirt`, …) has
  no egress link, so an `interface` pin does not apply to it.

`icmp` shares the check's `timeout` across DNS resolution and all interface
attempts. Cancelling the cycle interrupts name resolution and pending echo I/O.
A failed lookup or cancelled sample is unavailable and leaves change baselines
unchanged.

### Check interdependencies (`requires` / `skip_when_changed` / `skip_when_idle`)

Any entry under `checks` may declare interdependencies so it is **skipped** (not
counted, no alert, shown as `skipped`) on a cycle where it should not apply:

```yaml
checks:
  port:
    type: tcp
    host: 127.0.0.1
    port: 3306
  query:
    type: command
    command: ["/usr/bin/mysqladmin", "ping"]
    requires: [port]                              # skip while `port` is failing
    skip_when_changed: ["/etc/my.cnf", "/etc/pam.d/mysql"]  # skip while these changed
```

- **`requires: [check, …]`** — skip this check while any listed check **failed**
  this cycle (a condition check fails while it fires; a `reports: state` sensor
  gates while it reads inactive). This avoids cascading alerts: if MySQL's `port` is down, the deeper
  `query` check is skipped rather than also reported as failing. A dependency's
  own result counts even when its gate skips it, so in a chain where `deep`
  requires `query` and `query` requires `port`, `deep` is skipped whenever
  `query` failed. Only a dependency that ran this cycle counts: one waiting for
  its longer `interval` neither skips the check nor releases one it skipped, so
  give a gating sensor the same `interval` as the check it gates.
- **`skip_when_changed: [path, …]`** — skip this check while any listed file
  differs from its acknowledged baseline (e.g. a config file or library was just
  updated). The baseline is re-acknowledged after a successful (re)start, by a
  rule or by an operator, so the check resumes once the service is reconciled.

Both accept a single value or a list. Gates are evaluated **after** the cycle's
checks run, so the probe still executes but its result is suppressed; use a check's
`interval` or remove it to avoid running it at all.

- **`skip_when_idle: [unit, …]`** — do not run the probe at all while a listed
  systemd service is stopped and only waits for its socket, timer or path unit
  (the state a `service` check reads as `idle`). Connecting to a
  socket-activated daemon starts it, so without this a probe that connects
  (`libvirt`, `tcp`, `http`…) wakes the daemon on every cycle — and at
  boot it starts the daemon at Sermo's first cycle, whatever ordering the units
  declare. The result is `skipped`, like the gates above: no alert and no
  failure, so ordinary rules and remediation do not match it, while a guard that
  reads it fails closed as it does on any skipped check. A unit that is running, failed, stopped
  without an active trigger or unreadable runs the probe as usual, so an outage
  is still reported.

  ```yaml
  watches:
    restart-if-libvirt-failed:
      check:
        type: libvirt
        socket: /run/libvirt/virtnetworkd-sock
        skip_when_idle: virtnetworkd
        verify: true
      for: { cycles: 3 }
      then: { action: restart }
  ```

  Unlike `requires` and `skip_when_changed`, which only the daemon cycle applies,
  it is decided **before** the probe runs and also applies to preflight checks and
  to a host watch's `check:`.
  Validation refuses it on `file`, `process_policy`, `unowned_processes`,
  `db_queries` and process-scan `process` watches, which run their own state
  machine rather than one probe. Name a service, with or
  without `.service`: its trigger is found through systemd's `TriggeredBy`. Each
  run costs one `systemctl is-active` while the unit is running and two more
  queries while it is stopped. On OpenRC, and for a unit with no trigger, it
  never skips. A probe skipped this way runs again on its next cycle once the
  unit is active, within its `interval`. A `socket` check only looks at the
  path and needs none. The catalog's `libvirtd`, `virtqemud` and `virtnetworkd`
  profiles set it on their `libvirt` probe, and `docker`, `cockpit` and `clamd`
  on the probe of the socket or port systemd listens on for them; a
  `control: libvirt-network` service
  sets the same key on its control (see [services](services.md#control-libvirt-network--libvirt-virtual-networks)).

To **restart** a service when a library, file or app version is updated (the
other half of the example — "if the pam library was updated, restart"), use a
remediation rule with a [`changed:`](#rules) condition (or
`restart_on_change: {paths: […], libraries: […], apps: […]}`):

```yaml
rules:
  restart-on-pam:
    type: remediation
    if: { changed: { library: pam } }   # or { path: /lib64/security/pam_unix.so }
    then:
      actions:
        - type: alert
          message: "${service} will restart after library change: ${change.library}"
        - type: restart
```

### Reporting mode (`reports`)

`reports:` declares what a check's result *means*, which is what decides
availability, SLA and how the dashboard labels it. It does not change how the
probe runs, and **rules are unaffected**: `active:` / `failed:` keep reading the
check's raw outcome.

| mode | meaning | dashboard | SLA |
|---|---|---|---|
| `health` | OK means the target is available | `ok` / `fail` | counted |
| `condition` | OK means the condition fired, so availability is inverted | `ok` / `fail` | counted |
| `state` | OK means a sensed state is present; neither side is good or bad | `active` / `inactive` | `n/a` |
| `value` | the check measures and passes no judgement | `measured` plus the reading | `n/a` |

Omitted, the check **type** supplies the default: health-style types
(`tcp`, `http`, `service`, the connection protocols, …) default to `health`, the
threshold and metric types to `condition`, and the inventories whose OK means
"nothing found" (`stale_binary`, `stale_libraries`, `private_tmp`, `strays`) to
`state`. The type is only a default — the same type can be a health assertion in
one service and a sensor in another, so the check has the last word.

The `state` and `value` modes record no availability, so their SLA column reads
`n/a` rather than an empty series: there is no uptime to accumulate, and any
windows recorded before the mode was declared are dropped instead of ageing out.
The readings of a `state` sensor keep their own colours — informative for a live
state, muted for an idle one — so neither is mistaken for the ok/fail verdict.

#### Health changes reach the event log on their own

A required check that starts failing records a `firing` event, and a `recovered`
event when it passes again — without needing a rule. Service events used to come
only from rules, so a required check with nothing bound to it moved the service
to `failed` on the dashboard and wrote nothing at all: the outage was visible
only to someone already looking at that service.

The reporting is edge-triggered on the observed value, so a condition that
persists is recorded once rather than every cycle. Optional, skipped and
verdictless (`state`/`value`) checks never raise one, a result reused from the
cache because of a per-check `interval` is not a fresh observation, and a check
some rule already reads is left to that rule so one incident does not become two
events. A check this host could not take (`systemctl` or a config test that
timed out, for example) runs again on the next cycle whatever its `interval`,
and only a second reading in a row without an answer records the event. An
endpoint that did not answer is the service's own failure and is recorded at
once. Besides the event log, these events reach the
[`event_notify`](configuration.md#fleet-wide-event-alerts) route at the check's
grade, where each target's `min_severity` decides whether it hears them; no
rule's `notify` list is involved.

A `condition` check still reads `ok` / `fail`, not `active` / `inactive`: unlike
a state sensor, its firing side really is a problem and has to look like one.

#### Graphing a check's numbers

A check that computes a figure every cycle and compares it against a limit has a
figure worth plotting: the limit says when to look, and the graph says what led
there. Every level check therefore graphs the numbers it already publishes with
no configuration at all — `storage` its used and inode percentages, `load` its
three averages, `diskio` its utilisation, throughput and await, and so on: each
type's own section below names its series.

This applies to a **host watch** exactly as it does to a service check: the watch
expansion draws the same panel on the same window selector, reading
`GET /api/watches/{name}/metrics?metric=NAME`. A watch has one check, so the
metric name alone identifies the series.

#### State metrics render as bands (`bands`)

Some of a check's numbers are states, not magnitudes: RAID's `degraded` and
`recovering` are 0 or 1, and a dead-letter file's size matters only as "over the
threshold or not". A line chart through a boolean draws slopes that never
happened, so these render as an **availability-style band** instead — the same
strip, panel and window selector a service's SLA timeline uses — green while the
OK predicate holds, affected while it does not. Severity grades the failing
colour: an `error` band reads red on the usual down-share scale, a `warning`
band caps at amber, because an array rebuilding is a thing to watch, not an
outage.

The daemon records one state sample per cycle (`up`/`down` under the check's own
key), and the dashboard reads it from `/api/.../sla?metric=NAME`. Known boolean
states come banded out of the box — `raid` ships `degraded` (error) and
`recovering` (warning) — and a `file` watch with a `size:` predicate derives its
band automatically as that predicate's negation, an absent path counting
whatever `absent_ok` says. So both of these need **no configuration at all**:

```yaml
watches:
  raid-md126:
    check: { type: raid, array: md126 }          # two bands, zero YAML
  watch-dead-letter:
    check:
      type: file
      paths: [/root/dead.letter]
      size: { op: ">", value: 0 }                # band = size <= 0, absent ok
      absent_ok: true
```

The `bands:` block adjusts or extends that, on any check or watch check block:

```yaml
    check:
      type: raid
      bands:
        degraded: { severity: warning }          # keep the default ok, demote to amber
        recovering: false                        # drop a default band
    check:
      type: load
      bands:
        load1: { ok: { op: "<", value: 8 }, severity: warning }  # line chart -> band
```

A graph metric converted to a band must declare its `ok:` predicate — no default
exists for an arbitrary metric — and its value series stops being recorded: a
state draws as a band or as a line, never both. Check names may not contain `:`;
the band series is keyed `check:metric`.

#### Opting a watch into availability (`sla`)

The availability set is deliberately narrow — a threshold firing is not downtime
— but the operator who wrote the threshold may know better: a clock offset
breach, a firewall with its rules gone, or an unmounted filesystem *is* downtime
for whatever depends on it. `sla: true` on a watch's check block records its
verdict as an availability series and gives it the Availability panel; `sla:
false` silences a type that would record by default. The verdict gates still
apply: a `reports:` sensor or a `severity: warning` advisory never enters the
series. A `file` watch takes the key too. `process_policy`, `unowned_processes`
and a `process` watch that scans for PIDs refuse it: they report single
processes, which have no availability to record.

```yaml
watches:
  watch-clock-drift:
    check: { type: clock, servers: [pool.ntp.org], max_offset: 100ms, sla: true }
  storage-mnt-backup:
    check: { type: storage, path: /mnt/backup, used_pct: { op: ">=", value: "90%" }, sla: true }
```

#### Graphing a check's value (`unit`)

Most check types declare their graphable metrics statically, but some cannot: a
`sql` check's unit depends on its query, so five sensors on one service can
report MiB, seconds and a bare count. `unit:` declares it per check, and the
check's scalar result is then recorded and graphed like any other metric:

```yaml
alert-if-replication-slot-backlog:
  check:
    type: sql
    engine: postgres
    query: "SELECT …"     # returns MiB
    op: ">"
    value: 1024
    unit: MiB             # graph the result, labelled MiB
```

It is independent of `reports:` — a `condition` check keeps its threshold verdict
*and* gets a graph — and it adds to whatever the type already publishes.

Use `state` for a check that exists to answer "is this happening right now?"
rather than to assert something must hold. The catalog's `backup` watch is the
case: it detects a running backup so a guard can block a restart, and a host
with no backup in progress is normal, not unhealthy.

```yaml
watches:
  backup:
    check:
      type: process
      reports: state              # active / inactive, no verdict, no SLA
      exe_any: [/usr/bin/pg_dump, /usr/bin/pgbackrest]
      user: postgres
      state: running              # what is sensed — unrelated to `reports`
rules:
  block-restart-during-backup:
    type: guard
    blocks: [restart]
    if:
      active: { check: backup }   # still reads the raw outcome
    then:
      action: block
      message: backup is running; restart denied
```

Without it, such a check is a health assertion that fails whenever the state is
absent — a permanent red `fail` and a 0% availability series for what is in fact
the normal condition.

### Severity (`severity`)

`severity:` grades how serious a failure is. It never changes the verdict — the
check fails exactly when it failed before — only how loudly that failure is
reported and who hears it. There are five levels, in ascending order:

| value | meaning | dashboard | daemon log | aggregate health and SLA | actions |
|---|---|---|---|---|---|
| `debug` | diagnostic chatter you opt into | amber row, `debug` badge | `level=DEBUG` | excluded | run |
| `info` | news worth recording, no action needed | amber row, `info` badge | `level=INFO` | excluded | run |
| `warning` | a degradation worth seeing, not worth waking anyone | amber, state `warning` | `level=WARN` | excluded | run |
| `error` (default) | an outage to act on | red, state `failed` | `level=ERROR` | counted against the target | run |
| `critical` | an outage that needs someone now | red, `critical` badge | `level=ERROR` | counted against the target | run |

`debug`, `info` and `warning` are **advisories**. An advisory **still fires**:
its `for:` window, its `then.hook`, its `then.notify` and its notification
cadence are untouched. What changes is that it stops competing for attention
with a real outage: it does not turn the watch row red, does not raise the
daemon's error count, does not hold against the service in the aggregate
health badge, and records no SLA series.

The level travels into every notification: the subject is tagged
`[sermo][warning]`, `[sermo][critical]` and so on (an `error` keeps the plain
`[sermo]` subject it always had), the message carries `SERMO_SEVERITY`, and
each notifier's [`min_severity`](configuration.md#notifications) decides
whether it receives the message at all. That is how noise is routed: a chat
channel at `warning` sees advisories and outages, an on-call phone at
`critical` only what needs someone now.

Nothing that gates an automatic action reads it. Rule guards (`active:`,
`failed:`), remediation and start verification keep reading the check's raw
outcome, so an advisory can never be mistaken for a healthy target.

It can be declared at three levels, and the narrowest one wins:

```yaml
name: net-enp1s0
severity: warning                 # widest: the whole watch, and its default
check:
  type: net
  interface: enp1s0
  severity: error                 # narrower: this check and every metric under it
metrics:
  state:                          # inherits error — a link going down is an outage
    expect: down
    for: { cycles: 3 }
  errors:
    severity: warning             # narrowest: only this metric is an advisory
    delta: { op: ">", value: 100 }
    for: { cycles: 3 }
```

A service check declares it the same way, beside `reports:` and `timeout:`. A
service watch declares it on the entry or its `check:` block; when the watch
desugars into a check plus a rule, the entry's severity grades that check. An
alert or remediation rule may declare its own `severity:` too; without one, the
rule takes the gravest grade among the failing checks its `failed:`/`active:`
conditions read (outside `not:`), and `error` when none carries one. A check
that passes no verdict (`reports: state` or `value`) never grades the rule that
tests it, so a service watch over one gives its generated rule the severity the
check declares. A guard reports no incident and accepts no severity.

`optional: true` remains the older, narrower spelling: it also keeps a failure
out of the service's availability, and it emits no warn-level log, but only
inside a `checks:` section. It does **not** keep the service out of the amber
state — an optional check that fails still reads the service `warning`, which is
what makes a mistuned threshold visible instead of silently swallowed.

The measurements worth grading as advisories are the ones that **degrade**
rather than break: `hdparm` throughput, `icmp` latency, and a `net` interface's
error counters. A disk answering from standby is the clearest case —
`hdparm -t` wakes it and times its spin-up, so it honestly reports a fraction of
a MB/s for a disk that is perfectly healthy.

Some check types grade their own findings when nothing declares `severity:`,
because they mix a verdict with early-warning counters:

- **`service`** — a service proven not to be running (`expect: active` and a
  status other than `active` or `unknown`) is `critical`. An `unknown` status
  proves nothing and keeps `error`.
- **`process`** — a daemon expected `running` that is absent or a zombie is
  `critical`.
- **`cert`** and **`http`** certificate options — a certificate inside its
  `expires_in_days` (`cert_expires_in_days`) window is a `warning`; one that
  already expired, is not yet valid, or whose file is gone is `critical`; a
  broken chain or an unexpected algorithm, issuer or certificate change is
  `error`. The gravest problem decides.
- **`command`** `on_change` and **`config`** file-change detection — a changed
  output or configuration file is `info`; a failing command or an invalid
  configuration keeps `error`.
- **`smart`** — a predicate that holds (`reallocated`, `pending_sectors`,
  `offline_uncorrectable`, `media_errors`, `crc_errors`, `temperature`, `wear`, `power_on_hours`) while
  the drive's own verdict is **PASSED** or unknown is a `warning`: the disk
  works, it is starting to go. So is a SCSI/SAS drive's warning-class
  exception (sense code `0Bh`, reported as `health=WARNING`): a background scan
  found a medium error and the drive remapped the sector, or a temperature was
  exceeded — a lost sector, not a predicted failure. The **FAILED** verdict (an
  ATA prefail attribute past its threshold, a SCSI failure prediction `5Dh`) and
  a drive `smartctl` cannot read stay `error`.
- **`swap`** — every finding is a `warning`: a full swap area or steady paging
  is memory pressure to plan around, not an outage; the `memory` check owns the
  alarm for a host that runs out.
- **`storcli` / `ssacli`** — error counters on members whose state is still OK
  (media, other and predictive error counts, a volume's unrecoverable media
  errors) and the `temperature` predicate are `warning`; any state finding — a
  degraded controller, cache, battery, volume or drive, an inaccessible or
  inconsistent volume, unfinished parity or rebuild work, a drive's own SMART
  alert — is `error`, and outranks the advisories beside it.
- **`lvm`** — a configured `free_pct` threshold alone is a `warning`, including
  0 % free: the VG has little room to allocate or grow LVs, but its filesystems
  can still have free space. Missing, partial or suspended volumes and thin-pool
  capacity thresholds remain `error`; a volume fault outranks low VG headroom.
- **`analyze`** rules grade a `command` check's output match (see
  [Grading output with `analyze:`](#grading-output-with-analyze-pattern-sets)).

A declared `severity:` on the watch, check or metric always wins over that
grade: `severity: warning` keeps every finding an advisory, `severity: error`
makes the counters outages again. One exception keeps a space ladder from
hiding a lost filesystem: on a **`storage`** check that declares both
`mounted:` and a space threshold, the declared `severity:` grades the
thresholds, and a wrong or absent mount is at least `error`. A mount-only
check keeps its declaration. A stale mount — one whose block device is gone
— is graded the same way. So is a hung one: `statfs` on a hard network mount
whose server is gone blocks in the kernel, so the check gives it its `timeout`
(the engine's `default_timeout` unless set) and then reports the path
unavailable — `error` beside space thresholds — and later cycles fail at once
instead of stacking another blocked call on the same mount. The grade travels with the result, so the
row, the event's severity, the daemon log level, the notification subject and
the SLA follow it.

#### Graded levels (`levels:`)

One measurement often deserves several grades: a disk at 80 % is worth a look,
at 95 % it is an outage, at 99 % someone must act now. `levels:` grades the
same sample on stricter thresholds, inside the check entry:

```yaml
check:
  type: storage
  path: /
  used_pct: { op: ">=", value: "80%" }   # fires, graded by severity:
  severity: warning
  levels:
    error:    { used_pct: { op: ">=", value: "95%" } }
    critical: { used_pct: { op: ">=", value: "99%" } }
for: { cycles: 3 }
```

- The base threshold decides whether the check fails, and fails at the
  resolved severity (the declaration, or the type's self-grade).
- Each key of `levels:` is a severity; its value restates the type's own
  threshold keys with a stricter value, in the same grammar. A level repeats
  only the keys it tightens. A `count` or `log` threshold is restated in its
  nested form, `{ count: { op, value } }`. An equality (`==`, `!=`) cannot
  tighten a shared key and is ignored.
- When a level's thresholds breach too, the failure is raised to that level:
  the highest breaching level wins. Levels read the sample the check already
  took — nothing probes twice — and never grade an unavailable, skipped or
  verdictless result. A check that measures only what it is asked about
  (`hdparm` timings, `inotify` watches) takes a reading a level names in that
  same sample.
- What "breach" means follows the check's style. For a condition check
  (`storage`, `memory`, `load`, `log`, `count`, `metric`, …) every predicate of
  the level holds. For `command` `expect_stdout`, whose assertion states the
  passing side, the level loosens the bound and breaches when that looser
  assertion fails too: base `{ op: "<=", value: 200 }` warns above 200 messages,
  level `error: { expect_stdout: { op: "<=", value: 1000 } }` escalates above
  1000. Output that is not a number never escalates. A connection protocol's
  `expect:` works the same way per field: a level restates some of the base's
  ordered fields, `error: { expect: { maxmemory_used_pct: { op: "<", value: 85 } } }`,
  and breaches when one of them fails too; a field the base does not bound with
  an ordered comparison cannot be graded. For `cert` and `http`, a
  level `{ expires_in_days: 7 }` breaches when fewer than 7 days remain,
  including an expired certificate. `smart` and `sensors` OR their
  predicates, as their base does.
- `levels` lives in the check entry: a host or service watch's `check:`, a
  service `checks:` entry, or — for `net`, `icmp` and `swap` — each metric block,
  since those grade one metric at a time. A preflight check and an inline rule
  probe read only the verdict and reject it.
- `levels: false` drops a block inherited from the catalog; `levels.error:
  false` drops one tier. A partial override merges into the inherited tier.

A level that cannot escalate is **ignored, not rejected**, so a configuration
keeps loading: one that is not strictly stricter than the threshold below it
(typical when an operator raises a catalog base threshold above a catalog
level), one that compares in the opposite direction or in the other metric
form (percentage versus absolute), or one that is not above the check's own
severity (`levels.error` under `severity: error`). For `oom`, `coredump`,
`failed_units`, `stale_mounts`, `seated_sessions`, `users_without_linger`,
`edac` and `raid` with no declared threshold, the one they fire on (any kill,
core dump, failed unit, stale mount, seated session, user without linger,
uncorrectable error or degraded array: `> 0`) is the threshold
below the first level. A whole block under a `reports:` other than the type's
default is ignored too: the verdict it would grade is inverted or gone, which
is what happens when an override turns a catalog check into a sensor.
`sermoctl config validate` prints each as `WARN` and still succeeds, and
`sermod` logs it at load and reload. Raise the level with the base, or drop it
with `false`. Malformed blocks — an unknown severity name, a key that is not a
threshold of the type, an unsupported type — are validation errors. An
override that changes a check's `type:` never inherits the base's `levels:`,
which restate the old type's thresholds: it keeps none, or only the ones it
declares.

Types that accept `levels:`, and the threshold keys a level restates:

| Threshold form | Types | Level keys |
|---|---|---|
| level predicates | `storage`, `memory`, `load`, `pressure`, `fds`, `pids`, `conntrack`, `inotify`, `diskio`, `sensors`, `hdparm`, `users`, `tcp_connections`, `ssh_idle`, `terminal_sessions`, `smb_sessions`, `process_count`, `edac`, `raid`, `smart` | the type's predicate fields |
| single count | `zombies`, `failed_units`, `stale_mounts`, `seated_sessions`, `users_without_linger`, `log` | `count` |
| counter delta | `oom`, `coredump` | `delta` |
| count or growth | `count` | `count`, or `delta` in growth mode |
| per metric | `swap` | `usage`: `used_pct` / `free_pct` / `free_bytes`; `io`: `delta` |
| per metric | `net` | `errors`: `delta` |
| per metric | `icmp` | `latency` with `threshold`: `threshold` |
| metric threshold | `metric`, `sql` | `op` + `value` |
| output assertion | `command` | `expect_stdout` (`{op, value}` with `>`, `>=`, `<`, `<=`) |
| field assertions | connection protocols (`redis`, `mysql`, …) | `expect` (its ordered `{op, value}` fields) |
| expiry window | `cert` | `expires_in_days` |
| expiry window | `http` | `cert_expires_in_days` |

Latency probes (`tcp`, `http` latency, a connection protocol's
`expect_latency`), composite health verdicts (`lvm`, `storcli`, `ssacli`), the host `process`, `process_policy`
and `db_queries` watches, and state, speed, address and change metrics have no single ordered
threshold and reject `levels:`. A `max_increase` growth bound (on a connection
protocol or a `command` check) has no level form either: `levels:` never grades
it, so declare the grade it fails at with `severity:`.

#### Escalate and hold

A graded watch or rule escalates its open episode only when a graver level has
held for the owner's own window — the same `for:` or `within:` that opened the
episode. With `for: { cycles: 3 }` a disk must read above 95 % for three
consecutive cycles before the warning becomes an error; one spike does not
page anyone.

Inside an episode the grade only rises. Each escalation is announced once — a
firing event at the new severity and a new `then.notify` message — and the
episode keeps the gravest level it reached even when the value eases off, so a
value oscillating around a threshold costs at most one message per level per
episode. Reminders (`notify_interval`, `event_notify.repeat_interval`,
`emission: every_cycle`) repeat the held level. When the episode ends, the
`recovered` event and the recover hook's `SERMO_SEVERITY` carry that
high-water mark, and the recovery notification goes out at the gravest level
that was actually delivered, so exactly the notifiers that heard the incident
hear that it is over. A remediation rule whose action a cooldown holds back
still announces an escalation through its alert. A service check's health edge
has no window, so it escalates on the cycle its grade rises; after a daemon
restart it resumes from the last recorded grade.

### TCP connections (`tcp_connections`)

`tcp_connections` is a local, condition-style check: it counts IPv4 and IPv6
TCP sockets in `ESTABLISHED` state whose local port equals `port`. It reads
`/proc/net/tcp` and `/proc/net/tcp6`; it does not open a network connection.
An unreadable table makes the check unavailable rather than report a partial
count. The one exception is a host booted with `ipv6.disable=1`: the kernel then
has no `/proc/net/tcp6` and no IPv6 sockets, so only the IPv4 table is counted.

```yaml
checks:
  ftp-control-connections:
    type: tcp_connections
    port: 21
    count: { op: ">", value: 5 }
    reports: state              # expose active/inactive without changing SLA
```

Its result is a transport connection count, not an authenticated-user count.
For FTP it covers control connections only: passive data sockets, TLS session
state and login identity are deliberately not inferred. The same check is useful
for connection thresholds on SSH, HTTP and other TCP services. Configure it on
the host that owns the listening port; a reused port cannot be attributed to one
service.

If `/proc` cannot be read, the check is unavailable rather than reporting zero.
When a guard references it, Sermo denies the operation conservatively. Set an
appropriate `interval` when using it as a long-running watch; a guard always
runs its check again immediately before an operation.

### SSH terminal idle (`ssh_idle`)

`ssh_idle` is a Linux condition-style check for **interactive SSH terminals**.
It reads utmp, the terminal input-access time and the process ancestry on that
TTY. `sshd_exe` is required and must name the exact resolved `sshd` executable;
this keeps local pseudo-terminals from being mistaken for SSH sessions.
It accepts one absolute path or a list of absolute paths when distributions use
different `sshd` locations.

```yaml
checks:
  idle-ssh:
    type: ssh_idle
    idle_for: 30m
    sshd_exe: /usr/sbin/sshd
    count: { op: ">", value: 0 }
    reports: state
    protected_processes:
      deploy-account: { user: deploy }
      dba-account: { group: database }
      codex: { exe: /usr/local/bin/codex, user: deploy }
      mysql-backup: { exe: /usr/bin/mysqldump, user: backup }
```

`protected_processes` is a named map: entries are ORed, while its supplied
`exe`, `user` and `group` fields are ANDed. `exe` is an exact resolved
`/proc/<pid>/exe` path; `user` and `group` compare real UID and primary GID
(names or numeric IDs). An entry with only `user` or `group` is valid because
the candidate processes are already limited to that session's TTY. It never
widens service-process discovery or authorizes a signal.

`count` is the number of unprotected SSH sessions at least `idle_for` old.
`protected_count` is the number excluded by `protected_processes`, and
`oldest_idle_seconds` is the maximum input-idle duration among unprotected SSH
sessions. A `screen` or `tmux` window is the multiplexer's terminal, not
another SSH session, so it never adds to `count` or `oldest_idle_seconds`; a
protected process running in a window still adds to `protected_count`, even
when the multiplexer session is detached. To make a guard retain a protected
account or job, configure a second `ssh_idle` check with
`protected_count: { op: ">", value: 0 }` and reference it from the guard. The check itself never closes an SSH session.

SFTP/scp without a terminal and port-forward-only connections are deliberately
outside this check; use `tcp_connections` for transport connections. Terminal
atime depends on the host's atime policy. If utmp, a terminal, process ancestry,
an executable needed by a protection filter, or owner resolution cannot be read,
the check is unavailable; a guard therefore denies the operation rather than
assuming that no session is protected. A remote login whose terminal no
configured `sshd` accounts for reads the same way: a split OpenSSH session that
outlived a listener restart, or a residual `sudo` terminal, keeps the check
unavailable until it ends.

This fail-closed check behavior is independent from the dashboard inventory.
The dashboard may show a source as `partial`, retaining exactly verified SSH
rows while exposing each unverifiable terminal as an unavailable issue. On
systemd, a remote issue with a live utmp leader can be closed only through
login1's independently revalidated session identity; Sermo never signals that
uncertain PID directly. Such a terminal is not counted as a local console session.

### SMB sessions (`smb_sessions`)

`smb_sessions` reads the local Samba session registry using
[`smbstatus --json --processes`](https://www.samba.org/samba/docs/current/man-html/smbstatus.1.html).
It requires an installed `smbstatus` with JSON support and permission to read
Samba's status databases, normally root. `binary` is its absolute path; optional
`path` selects the absolute `smb.conf` of this instance. No passwords are needed.
Missing tools, permission errors, timeouts and malformed output are unavailable,
not zero sessions. `count` counts logical sessions, even when several share a worker.

```yaml
watches:
  sessions:
    check:
      type: smb_sessions
      binary: /usr/bin/smbstatus
      # path: /etc/samba/smb.conf
      count: { op: ">=", value: 0 }
      reports: value
      optional: true
      timeout: 5s
```

The `smb` and `smbd` catalog profiles include this informational watch. Sessions appear in
**Sessions** and `sermoctl sessions list`: Samba usernames, client IPs, PID,
logical session count, CPU and RAM. Each row groups one worker. CPU is its share
of host CPUs, and RAM is its RSS; neither is a per-user estimate. Metrics require
a verified local process generation, and CPU needs two samples. The dashboard
reads daemon-published inventory; refreshing the page does not execute `smbstatus`.
Host watches also provide inventory and metrics, but are observe-only.

An administrator can close a service's worker from its session row. The confirmation
names the users and client and warns that every session and transfer on that worker
will disconnect. The operation re-reads Samba's registry and rejects changes to the
displayed group or process generation. The live parent must match the configured
exact executable and real Unix user. The worker must run the same executable and
either match that user or belong to the service's own kernel cgroup, which permits
Samba's impersonation of connected users. The worker's current UID, executable,
generation and cgroup are revalidated through the pidfd. The Samba login name
never grants signal authority. The service listener, delegated or orphaned workers,
replaced binaries and uncertain ownership cannot be closed this way.

The close uses operation locks, named locks, `close_session` guards and a deadline,
then pidfd-bound `SIGTERM` and exit verification. It never escalates to `SIGKILL`.
Closing is scoped to the whole worker, including logins arriving during delivery;
clients may reconnect. SMB multichannel can retain other connections. CTDB cluster
entries are displayed without local metrics or close capability, because their PIDs
cannot safely identify a process on this host.

### Terminal sessions (`terminal_sessions`)

`terminal_sessions` lists the active sessions of one explicitly configured
user through the installed `tmux` or GNU `screen` client. It is a
condition-style check; use `reports: state` to make it an informational
active/inactive sensor. The result exposes total `count`, `attached` and
`detached` sessions. The Web UI shows the individual sessions in its top-level
Sessions panel, together with SSH sessions. An administrator may close a session row;
the action re-lists that configured namespace and requires the same session
generation before invoking the multiplexer client's exact close command.
If the screen client was removed, a verified surviving server is listed as
`residual` with its PID. It contributes to `count`, but not `attached` or
`detached`; those states cannot be queried. Its manual close uses the verified
process identity instead of the missing client; see
[session safety](safety.md#the-operation-engine).
Closing a session terminates all its windows, panes and programs and disconnects
attached clients. Associated process rows retain their own selected-process
action and authorization; they never redirect to whole-session close.
An explicitly socket-configured tmux server that is live but has zero sessions
appears as `empty`; an administrator may close that server manually. Sermo
re-lists it, refuses the action if a session appeared, then invokes tmux's
`kill-server` command. If that tmux version leaves a stale socket, Sermo
removes only the same socket inode it observed before the close and only after
the namespace has disappeared. A namespace that is no longer present is
omitted from the Sessions panel.

```yaml
watches:
  tmux-sessions:
    check:
      type: terminal_sessions
      multiplexer: tmux       # tmux | screen
      binary: /usr/bin/tmux   # absolute path
      user: deploy            # account whose session namespace is queried
      count: { op: ">", value: 0 }
      reports: state
  screen-sessions:
    check:
      type: terminal_sessions
      multiplexer: screen
      binary: /usr/bin/screen
      user: backup
      detached: { op: ">", value: 0 }
      reports: state
```

All queries run as the configured account with a bounded argv-only command; the
check itself does not inspect process names, enumerate unconfigured users,
attach to a session, or send a signal. A normal no-server/no-socket reply is an empty,
available sample. A `tmux` check may set an absolute `socket:` to query a
non-default server socket; `screen` has no `socket:` option. Command,
permission, timeout and malformed-output failures are unavailable rather than
reported as zero sessions.
For informational terminal inventory attached to SSH, set `severity: warning`
so an unavailable multiplexer remains visible without declaring SSH unavailable.
A successful `reports: state` sample still has no effect on service health.

### Ports

A `ports` check probes several TCP ports on a host at once and evaluates a
quantified open/closed expectation. It is health-style (`OK == true` means the
expectation holds), so a watch over it fires its hook when the expectation breaks.

```yaml
checks:
  web-ports:
    type: ports
    host: 10.0.0.5             # default 127.0.0.1
    ports: "80,443,1024-4000"  # comma-separated single ports and inclusive ranges
    expect: open               # per-port desired state: open | closed | any (default open)
    match: all                 # quantifier: all (AND) | any (OR) | none (NOT) (default all)
    on_change: false           # also fail when any port flips open<->closed between cycles
    connect_timeout: 1s        # per-port dial timeout (default 1s)
```

`expect` is each port's desired state and `match` the quantifier over the ports in
that state: **`all`** = every port (AND), **`any`** = at least one (OR), **`none`**
= no port (NOT). So `expect: open, match: all` passes when **every** port is open;
`expect: closed, match: any` passes when **at least one** is closed. A port is
*open* when it accepts a TCP connection within `connect_timeout`, and *closed*
when it refuses, the network rejects it, or nothing answers in time. A dial that
learns neither (an unresolved host, no route, an interface that cannot be bound,
a socket the host cannot open) makes the whole check unavailable and leaves the
`on_change` baseline alone.

With an interface list, `expect: closed` requires every listed interface to
report the port closed. `expect: open` follows `interface_match`: one open path
is enough for `any`, while `all` requires every path to open. A port open on
only some paths therefore fails both `all`/`open` and `closed`. The `open` count
and `on_change` track whether **any** path exposes the port, including partial
openings under `interface_match: all`.

`expect: any` skips the state expectation entirely — combine it with
`on_change: true` to alert purely on **state transitions** (a port that was open
becoming closed, or vice versa). Result data exposes `open`, `closed`, `total` and
`changed`. Ports are de-duplicated; a scan is capped at 16384 ports and runs
concurrently, but a large range of *filtered* ports (no response) is bounded only
by `connect_timeout`, so prefer tight ranges and a short timeout.

Like `cert`, the `on_change` detection is **stateful** (it remembers the previous
states across cycles). It works in service checks and host watches while the same
check instance is alive; the baseline is reset when the service worker or watch
is rebuilt, for example after a config reload.

### HTTP

Beyond the status code, an `http` check can send a method, headers and a body
(raw or JSON) and assert the response:

```yaml
checks:
  api:
    type: http
    url: "https://api.example.com/v1/health"
    method: POST                       # any HTTP verb (default GET) — see below
    headers:
      Authorization: "Bearer ${token}" # any request headers
    json:                              # request body as JSON (sets Content-Type
      probe: true                      # automatically; or use `body:` for raw text)
    expect_status: 200                 # code, class (2xx), list, or { op, value }
    follow_redirects: true             # optional; false evaluates a 3xx as-is
    expect_body: { op: contains, value: "ready" } # body comparison (see below)
    expect_latency: { op: "<", value: 800 }   # optional: response time in ms
    proxy: "http://user:pass@squid:3128"   # optional: route the request through a proxy (Squid)
    expect_json:                       # optional: every JSON path must match
      status: ok                       # equality (scalar)
      data.replicas: { op: ">=", value: 2 }   # operator: >, >=, <, <=, ==, !=, contains, =~
      data.message: { op: contains, value: "healthy" }
      data.version: { op: "=~", value: "^v[0-9]+" }   # regex (Go/RE2)
```

It passes (health-style, `OK == true`) when the status matches **and** every
assertion holds. **`method`** accepts any standard HTTP verb — `GET` (default),
`HEAD`, `POST`, `PUT`, `PATCH`, `DELETE`, `OPTIONS`, `TRACE`, `CONNECT` —
written in any case (it is normalized to upper-case); an unknown verb is
rejected at config validation. A request `body`/`json` is sent for any method
that carries one (`POST`/`PUT`/`PATCH`/…). **`http3: true`** sends the request
over **HTTP/3 (QUIC)** instead of TCP — see below. **`proxy`** routes the
request through a forward proxy such as **Squid**
(`http://[user:pass@]host:port`; `http`, `https`, `socks5` or `socks5h` schemes
— credentials, when present, go in the URL). This both monitors that the proxy
forwards correctly and that the target is reachable through it; for an
`https://` target the proxy is used via `CONNECT`, and certificate inspection
(below) still applies to the target's certificate. Without `proxy`, the check
(like every HTTP-based protocol probe) connects directly: the `HTTP_PROXY`,
`HTTPS_PROXY` and `NO_PROXY` environment variables are ignored.

`json:` marshals the value and sets `Content-Type: application/json` (override
it via `headers`). `headers: {Host: app.example.com}` selects an HTTP virtual
host while the URL still determines the connection address and TLS hostname.
`body:` sends a raw string. The response is only read when
`expect_body`/`expect_json` is set. At most 1 MiB is read: `expect_body`
compares that part, and `expect_json` makes the check unavailable when the
response is larger. `expect_json` checks each [JSON path](#json-paths) in the
response. A scalar means equality (`==`). Use `{op, value}` for other operators.
Equality and inequality distinguish JSON null from the string `"null"`. For
other values they compare numbers when both sides parse as numbers and text
otherwise. Ordering operators require numbers. The `contains` and `=~`
operators search the text for a substring or a regular expression.

A response-body read error (including a timeout or premature disconnect) makes
the check unavailable, and a watch
[fires on it](configuration.md#an-endpoint-that-fails); a matching partial body
does not count as success.

By default the check follows HTTP redirects using Go's standard client policy.
Set `follow_redirects: false` when the redirect itself is the health signal, for
example a local HTTP listener that intentionally redirects every request to
HTTPS.

**Response comparisons.** `expect_body` and `expect_latency` use an `{op, value}`
mapping. `expect_status` accepts either a code/class/non-empty list form or the same
`{op, value}` mapping. Operators are `== != > >= < <=` (numeric, or string for
`==`/`!=`), `contains` (substring) and `=~` (Go/RE2 regular expression) — the
same operators as the [`sql`](#sql-query-sql) check:

- `expect_status: { op: "<", value: 500 }` — compare the status code numerically
  (in addition to the code/class/list forms).
- `expect_body: { op: "=~", value: "^OK" }` — compare the **trimmed** response
  body: numeric when both sides parse as numbers (`>`, `<`, …), otherwise string
  equality, `contains` substring matching, or a regex with `=~`.
- `expect_latency: { op: "<", value: 800 }` — fail when the response time in
  milliseconds does not satisfy the comparison.

Result data carries `status`, `latency_ms` and `protocol` for every complete
answer, also when an assertion or a certificate condition fails, so a `summary`
can name them. Only the message says which assertion failed, so a check with a
[`summary`](configuration.md#check-summaries) does not report it.

**One connection per probe.** Every `http` probe (and every HTTP-based protocol
probe) opens its own connection and closes it after the exchange; it never
reuses a pooled keep-alive connection. A probe exists to exercise the target's
accept path each cycle: a daemon that stopped accepting connections — listen
backlog full, file descriptors exhausted — keeps answering on the sockets it
already owns, so a pooled connection opened before the collapse would report it
healthy while every new client times out. The cost is one TCP (and TLS)
handshake per probe; for an expensive endpoint, space probes with `interval:`
rather than sharing a connection. The same applies to the QUIC session of an
`http3` check.

On an `https://` URL the same check can also inspect the **server certificate**
presented on the request connection, so one check covers reachability *and* TLS
health. Add any of these optional keys (they reuse the `cert` check's logic):

```yaml
checks:
  api:
    type: http
    url: "https://api.example.com/v1/health"
    expect_status: 200
    cert_expires_in_days: 14         # warn this many days before expiry
    cert_verify: true                # verify chain + hostname (default true here)
    cert_on_change: false            # alert on any rotation (leaf fingerprint)
    cert_on_issuer_change: false     # alert when the issuer changes
    cert_on_algorithm_change: false  # alert when the signature algorithm changes
```

Certificate inspection activates when **any** `cert_*` key is present, and
requires an `https` URL — setting one on an `http://` URL is a configuration
error. A certificate problem (expired/not-yet-valid, inside the
`cert_expires_in_days` window, failing verification, or a change between cycles)
**fails** the `http` check, keeping its health-style semantics (`OK == true`
means healthy), the same polarity as the standalone `cert` check. When
an HTTPS request redirects to plain HTTP, certificate inspection fails because
the final response has no certificate to inspect. When
redirects change the hostname, certificate verification uses the final URL's
hostname. When
inspection runs, the result data carries the same certificate fields the `cert`
check exposes (`issuer`, `subject`, `dns_names`, `not_after`, `days_left`,
`fingerprint`, …). To read the certificate even when it is expired or otherwise
invalid, the request skips transport-level verification and verifies the chain
manually; `cert_verify: false` disables that verification. The change conditions
are **stateful** (they remember the previous cycle). They work in service checks
and host watches while the same check instance is alive, and reset when the
service worker or watch is rebuilt. For raw TLS endpoints or local certificate
files, use the standalone [`cert`](#cert) check.

**HTTP/3 (QUIC).** Set `http3: true` to send the request over **HTTP/3** (QUIC,
UDP) instead of TCP:

```yaml
checks:
  api-h3:
    type: http
    url: "https://api.example.com/health"   # https only (QUIC is always TLS 1.3)
    http3: true
    interface: eth1                         # bind the QUIC UDP socket
    expect_status: 200
    expect_latency: { op: "<", value: 300 }
```

All the assertions above (status, body, JSON, latency, methods, and certificate
inspection) work the same over HTTP/3. The QUIC transport **never falls back to
TCP**, so a server that does not speak HTTP/3 — or a blocked UDP/443 — makes the
check fail: a `failed:` rule fires, and so does a host watch, with its hook and
notification. That is how you monitor that HTTP/3 stays available. The
negotiated protocol is reported in result data as
`protocol` (e.g. `HTTP/3.0`; for normal checks it is `HTTP/2.0` or `HTTP/1.1`).
HTTP/3 requires an `https` URL and cannot be combined with `proxy` (both rejected
at config validation). It can be combined with `interface`; the standalone
`http` check uses the first listed interface for both the request and certificate
inspection, and fails rather than falling back to the default route if the UDP
socket cannot be bound. Uses `github.com/quic-go/quic-go` (pure Go).

#### JSON paths

`expect_json` on HTTP responses and command output uses the same object paths
as `max_increase` on command output. Separate nested keys with dots.
`data.replicas` reads 3 from `{"data": {"replicas": 3}}`.

For a key containing a dot or bracket, put a JSON string in brackets.
`counters["MAIN.backend_fail"].value` looks up the single counter named
`MAIN.backend_fail`. Use `[""]` for an empty key. Single-quote the entire
path in YAML to preserve JSON escapes such as `\"`, `\\`, `\/` and `\u0061`.
Replace Go-only escapes such as `\x61` with `a` or `\u0061`.

This service check accepts a response of
`{"error":null,"label":"null","counters":{"http/2.errors":0}}`.

```yaml
checks:
  health:
    type: http
    url: http://127.0.0.1:8080/health
    expect_json:
      error: null
      label: "null"
      'counters["http\/2.errors"]': 0
```

`error: null` requires JSON null. The string `"null"` and the empty string
`""` both fail that assertion. To require a present, non-null field, use
`error: { op: "!=", value: null }`. A missing path fails every `expect_json`
assertion on that path, including `!=`.

Configuration validation rejects empty paths, empty unquoted keys (`a..b`,
`.a`, `a.`), array indexes (`a[0]`), unquoted or unclosed bracket keys
(`a[x]`, `a["x"`) and text immediately after a bracket (`a["x"]b`).

### Cert

A `cert` check inspects TLS material — either a **live TLS endpoint** (`host`) or
a **local file** (`path`). It is health-style: `OK == true` means the certificate
or key material is acceptable, and any configured certificate problem makes the
check fail (`OK == false`). In rules, alert on certificate problems with
`failed: {check: api-cert}`. As a watch, the hook/notify fires when the check
fails.

```yaml
checks:
  api-cert:                    # live endpoint
    type: cert
    host: api.example.com      # host XOR path (exactly one required)
    port: 443                  # optional, default 443
    server_name: api.example.com   # optional SNI + hostname to verify (default = host)
    expires_in_days: 14        # optional: warn this many days before expiry
    cert_verify: true          # optional, default true: chain + hostname + validity
    on_algorithm_change: true  # optional: alert when the signature algorithm changes
    on_issuer_change: true     # optional: alert when the issuer (CA) changes / re-issue
    on_change: false           # optional: alert on any certificate rotation (fingerprint)

  tls-keypair:                 # local file
    type: cert
    path: /etc/ssl/private/api.key   # host XOR path
    on_change: true            # optional: alert if the file's fingerprint changes

rules:
  alert-api-cert:
    type: alert
    if:
      failed: { check: api-cert }
    then:
      action: alert
      message: "api.example.com certificate is invalid, expiring soon or changed"
```

**Host source.** It fails when the certificate is **expired or not yet valid**,
**expires within `expires_in_days`**, fails chain/hostname **verification**
(`cert_verify`, on by default — catches self-signed, wrong host, expired chains), or —
between cycles — its **signature algorithm**, **issuer** or **fingerprint** changes.
A network/TLS error fetching the cert is **not** a certificate verdict: a
`failed:` rule on the check does not fire, so a certificate alert never doubles
as a reachability alert (use a `tcp`/`http` check for that). The cycle is still an
**unavailable** observation, like any probe that could not look: it counts
against the service's health and SLA, a host watch or a service watch with a
`hook` reports it through its `error` ("check unavailable") event, a guard reading
it denies the action, and a required `preflight:` or `verify: true` check fails. In
a service, a check that a rule reads leaves its events to that rule, and so does a
service watch whose `then` sets an `action`: while the endpoint does not answer,
the service shows `failed` and no event says why, so pair it with the `tcp` or
`http` check. Grade the check `severity: warning` (see
[Severity](#severity-severity)) to keep an unreachable endpoint amber instead of
red.

**File source (`path`).** Reads and parses a local file, recognising natively (no
external tools): PEM **certificate**, **certificate request** (CSR), PKCS#1 / EC /
PKCS#8 **private keys**, PKIX **public key**, **OpenSSH** private key, and **OpenSSH**
public key (`authorized_keys` line). Certificates are checked for expiry/validity as
above; material that does not expire (keys, CSRs) fails only on
`on_change`/`on_algorithm_change`, which for a key compares its own algorithm
(RSA, ECDSA, …) because it carries no signature. A **missing file makes the
check fail** (a
local configuration problem, unlike a transient network error); a file that
cannot be read or parsed is an unavailable observation. `cert_verify`, `port`
and `server_name` do not apply to files.

For a PEM bundle, the check inspects the **first certificate**, even when a
private key or CSR appears before it. Keep the leaf certificate before its
intermediates. Its validity, fingerprint and issuer drive the result; a
decoded certificate block with invalid X.509 data fails parsing instead of
falling back to the key.
When a file contains no certificate, the first PEM block supplies the key,
request or parameter information described above; the curve that
`openssl ecparam -genkey` writes before a key is skipped.

**Result data** exposes `kind` (certificate / certificate_request / private_key /
public_key / openssh_private_key / openssh_public_key / …), `source`,
`signature_algorithm`, `public_key_algorithm`, `key_bits`, `subject` and
`fingerprint`. Certificates additionally expose `days_left`, `not_before`,
`not_after`, `issuer`, `serial_number` (hex) and `dns_names` (SANs).

The change conditions are **stateful** (they remember the previous value across
cycles). They work in service checks and host watches while the same check
instance is alive; the baseline is reset when the service worker or watch is
rebuilt, for example after a config reload.

Each check has an optional `timeout` (else `engine.default_timeout`) and an
optional `interval` to run it less often than the worker cycle — every
`round(interval / resolution)` cycles, reusing its last result in between (see
[per-check interval](configuration.md#per-check-interval)).

A check that reads the path it names (`file_exists`, `file`, `lockfile`, `socket`,
`pidfile`, `binary`, `count`, `size`, `log`, `sqlite`, `libraries`, and `cert` or
`config` with a `path`) keeps that timeout even when the read blocks in the kernel,
as it does on a hard network mount whose server is gone. It reports the path
unavailable a moment after the timeout and frees its slot in
`engine.max_parallel_checks`, and later cycles fail at once until the blocked read
returns, so one hung path costs no other check its turn. A run that is merely slow
still reports its own timeout.

A health check (`tcp`/`http`/`service`/`command`/`cert`/…) may also set
`verify: true` to double as the **post-operation start verification**: after a
successful start/restart/reload/resume/repair the engine runs every `verify: true`
check up to five times, one second apart, within the operation timeout. A
reload ends as soon as they pass; the other actions keep reading the init state
for the rest of the window, to catch a service that fails right after its start.
The operation fails (`postflight_failed`) if a required check is still not OK —
its `for`/`within` window and any remediation are ignored, only the direct probe
result counts, and `optional: true` makes a failure a warning. This replaces the
retired `postflight:` section, so the health probe is defined once and serves
both periodic monitoring and start verification. `verify: true` is rejected on
condition checks (`metric`/`storage`/`load`/`fds`/…) whose OK does not confirm a
successful start.

### Database connection (`mysql` / `mariadb`)

A connection-protocol check connects to a server over its wire protocol and
verifies it responds; the check type **is** the protocol name. A few conventions
keep the per-protocol entries short:

- **`tls`** (where listed) accepts `false` (plaintext, the default), `true`
  (verified TLS) or `skip-verify` (TLS without certificate verification). Entries
  add only protocol-specific notes — the implicit-TLS port (e.g. IMAPS 993) or
  extra modes. The PostgreSQL sslmodes are accepted only by `postgres` (and a
  `sql` check with a postgres engine); validation rejects them elsewhere, so
  `tls: disable` can never switch TLS on for another protocol. It also rejects a
  value that turns TLS on for a protocol whose probe never uses it, such as
  `guacd`, `libvirt`, `smb` or `ssh`. `amqp` (AMQPS, port 5671) and `spamd` accept
  `tls` too, and so do `clamd`, `fpm` and `varnish`, for a daemon behind a TLS
  wrapper such as stunnel.
- **Auth** is noted per entry; many protocols are anonymous. Quote an all-digit
  user, password or name (`password: "12345678"`): validation rejects an
  unquoted number.
- **`socket`** (a Unix socket path) dials the socket instead of `host`/`port`
  for the protocols that can reach a Unix endpoint: `amqp`, `asterisk`, `avahi`,
  `ceph`, `chrony`, `clamd`, `dbus`, `docker`, `fpm`, `ftp`, `imap`, `kafka`, `libvirt`,
  `memcached`, `mqtt`, `mysql`, `nntp`, `nut`, `openvswitch`, `pop`, `postgres`,
  `redis`, `rsync`, `sieve`, `smtp`, `spamd`, `varnish` and the socket-only daemons
  (`acpid`, `fail2ban`, `lvmpolld`). Validation rejects `socket` for any other
  protocol, which only dials `host`/`port`, and rejects `host` and `port` for the
  socket-only daemons, `dbus` and `avahi`.
- **`query`** is the per-protocol lookup target (e.g. the DNS name for `dns`).
- Shared text-protocol banner and line readers accept at most 64 KiB per line,
  including its terminator. Oversized lines fail the exchange.
- The replies of one `ftp`, `memcached`, `nntp`, `nut` or `smtp` exchange are
  limited to 1 MiB in total. `smtp_acceptance` reads through Go's `net/smtp`, so
  only that total applies to it, counted on the wire including any TLS handshake.

HTTP-based protocol exchanges reject response-body read errors, including
timeouts and premature disconnects; a matching partial response is not accepted.

#### Advisory library observations

`stale_libraries` returns `action_blocked: true` while its inventory is
incomplete, replacements are missing or unstable, the installed main executable
would not resolve its libraries, only child processes are affected, or its
scope is the host. Alerts can report the finding; rules with
operations treat that observation as unknown, including under `not`. Guards
fail closed. Host watches notify but withhold both firing and recovery hooks.
See [running library checks](configuration.md#stale_libraries--processes-using-replaced-shared-libraries)
for update locks, ownership requirements and the opt-in restart example.

#### Advisory evidence in a rule that alerts and acts

A reading that may alert but must never drive an operation is **advisory**
(`action_blocked: true`): the library observations above, a
[`stale_binary`](configuration.md#stale_binary--service-running-a-replaced-binary)
reading whose binary is no longer installed or was replaced only beside the
daemon, a `process` check whose executable was uninstalled, a `command` check
whose program cannot load a library, and an identity probe's move into a state
it accepts. A remediation rule that also alerts
(`then: { actions: [ { type: alert, message: "..." }, { type: restart } ] }`, the
shape of the generated `restart-on-stale-binary`) still delivers its alert on such a reading, with the
advisory readings as its output, records the withheld action as one
`suppressed` event per episode naming those readings, and runs nothing. Its
episode recovers like an alert's, and acts on its next cycle if the same
reading becomes actionable. A remediation rule without an alert stays
undecided on advisory evidence, except when a check it reads cannot load its
program's library: that remediation stays idle until an operator installs the
library, so the rule records the same `suppressed` event, without an alert or
a notification. A busy reading stays unknown for both.

An already open remediation episode, including one restored after a daemon
restart, stays open while advisory evidence still reports its problem, even
without an attached alert. Rebuilding a library check's `stable_for` window
does not mean its stale mappings recovered. The rule runs no operation during
that advisory interval; fresh actionable evidence can resume it, and an
observed clear condition closes it once.

#### Busy servers

A server that answers "too many connections", "loading", "starting up" or
"try again later" is **alive**: it refused this client, it did not crash. The
cause is never the daemon itself (a full disk, a leaking client, a load
spike, a dataset still loading), so restarting it cannot fix it — it drops
every client still being served and usually makes the outage longer. Sermo
reports such an answer as **busy**:

- the check result carries `busy_reason` (the server's message) and
  `error_code` (its own code, when it sends one), and its message reads
  `<protocol> <address>: server busy: Too many connections (1040)`;
- a health check (`mysql`, `redis`, `postgres`, …) reads it as **failing**,
  so dashboards, SLA and `event_notify` see the outage; a condition or
  verdictless check (`sql`, `reports: state`) reads it as **unavailable**,
  because it never got the reading its comparison needs;
- **no operation ever fires on it**: a rule or watch whose `then` restarts,
  starts, stops, reloads or resumes the service reads a busy check as unknown,
  so it does not fire and a busy cycle resets its `for:` window. Alert rules
  see the failure; guards fail closed, as they do on any unavailable check
  (see [the evaluation table](#unavailable-and-busy-observations));
- when only such operation rules read the check, Sermo raises the alarm
  itself: one `firing` event ending in "automatic remediation withheld (the
  server answered)", and one `recovered` event when the server serves again.
  Within the service's `policy.cooldown` after an automatic operation of
  Sermo's own, that notice waits: a database still recovering or a dataset
  still loading is the service settling, and it is announced only if it is
  still busy once the cooldown ends;
- a watch whose check is busy announces and notifies its firing but runs no
  action — no `hook`, `expand`, `makestep` or `remount` — and records a
  `suppressed` event saying so, so a hook cannot restart a saturated server.

A server that does not answer at all — connection refused, timeout, a closed
socket — is not busy: a restart rule still fires for it, and so does a
[watch](configuration.md#an-endpoint-that-fails).

| Protocol | Busy answers |
|---|---|
| `ssh` | Exact pre-identification `Not allowed at this time` (OpenSSH 9.8 and later) or `Exceeded MaxStartups` (earlier releases) refusal followed by EOF (OpenSSH connection admission limits) |
| `mysql` / `mariadb` | errors 1040 too many connections, 1041 out of resources, 1129 host blocked, 1135 cannot create thread, 1203 `max_user_connections`, 1226 user resource limit |
| `postgres` | SQLSTATE class `53` (too many clients, disk full, out of memory, configuration limit) and `57P03` (starting up, in recovery, shutting down) |
| `redis` (Valkey, KeyDB) | `LOADING`, `BUSY`, `MASTERDOWN`, `MISCONF`, `ERR max number of clients reached` (with `cluster-enabled`, `ERR max number of clients + cluster connections reached`) |
| `memcached` | `ERROR Too many open connections` |
| `mqtt` | CONNACK return code 3, server unavailable |
| `smtp` | reply 421 to the greeting, `EHLO` or `HELO`; with `user`, reply 421 or 454 to `AUTH`, or another refusal that says it is temporary |
| `smtp_acceptance` | reply 421 at any stage |
| `ftp` | greeting 421 or 120; with credentials, reply 421 to `USER` or `PASS`, or another refusal that says it is temporary |
| `ldap` | bind result `busy` (51) or `unavailable` (52), with or without credentials |
| `nntp` | greeting 400; with `user`, reply 400 to `AUTHINFO`, or another refusal that says it is temporary |
| `imap`, `sieve` | a `BYE` (sieve also `NO`) instead of the greeting, when it says the refusal is temporary; for `imap` with credentials, also a `NO` or `BYE` to `LOGIN` |
| `pop` | a `-ERR` to the greeting, or with `user` to `USER` or `PASS`, when it says the refusal is temporary |
| `guacd` | an `error` reply with status 513, `SERVER_BUSY` |

The `sql` and `replication` checks and the `db_queries` watch classify their
MySQL and PostgreSQL driver errors with the same codes. A mail greeting
refusal, or a refusal of the login a check with credentials performs, is busy
only when its code or text says it is temporary: the RFC response codes
`[UNAVAILABLE]`, `[LIMIT]`, `[SYS/TEMP]`, `[IN-USE]` or `TRYLATER`, or words
such as "too many", "try again", "temporarily", "shutting down", "maximum
number" or "busy". A server whose authentication backend is down answers that
way, and restarting the mail or FTP daemon would not bring the backend back.
Any other refusal — `* BYE Internal error`, `-ERR [SYS/PERM]`, rejected
credentials such as `NO [AUTHENTICATIONFAILED]`, `-ERR [AUTH]`, SMTP `535` or
FTP `530 Login incorrect` — stays an ordinary failure, so a broken server is
still restarted.

Some saturated servers never answer: a postfix whose smtpd processes are all
busy leaves the connection in the backlog until it times out, and mosquitto
at `max_connections` closes the socket without a CONNACK. Those look exactly
like a dead server, so they stay unavailable. Watch connection usage before the
limit instead: the `mysql`, `mariadb`, `postgres`, `redis` and `keydb` catalog
services ship `alert-if-connections-near-limit`, and `memcached` ships
`alert-if-connections-rejected` (see
[services](services.md#saturated-servers)).

Protocols, in the order of the table above:

- `mysql` (alias `mariadb`) — default port 3306; `tls` supported. `user` is
  **optional**: with no user/password it reads the server's initial handshake
  packet (sent before auth) to prove liveness and report the version — no
  credentials, like the smtp/amqp greeting probes. Give a **remote** server a
  user: it counts every handshake left unfinished against this host's address
  and, after `max_connect_errors` in a row (100 by default) with no successful
  login, refuses every client on this host with error 1129 until
  `mysqladmin flush-hosts`. Loopback and socket connections are not counted.
  With a user/password the probe
  authenticates and reads `SELECT VERSION()` in one round trip via
  `github.com/go-sql-driver/mysql` (the deeper
  check). An ERR handshake that says the server is saturated (too many
  connections, host blocked, …) is [busy](#busy-servers); any other ERR fails
  the probe with the server's message and error number. `socket` takes the
  socket file, such as `/run/mysqld/mysqld.sock`. A socket has no host name to
  verify, so `tls: true` is ignored there; `tls: skip-verify` still encrypts, for
  an account that requires TLS.
- `mongodb` (alias `mongo`) — default port 27017; `tls` supported. `user` is
  **optional** (MongoDB may run without auth); with credentials it authenticates
  against `auth_source` (defaults to `database`, then `admin`). It connects
  directly to the configured node — replica-set discovery is off, so a
  secondary answers as itself and no primary is needed — verifies a `ping`, and
  reads the version via `buildInfo`. A `hello` (with the legacy
  `isMaster` as fallback) reports the replica-set `role`
  (`primary`/`secondary`/`arbiter`/`standalone`), `set_name` and `read_only`, so
  an `expect:` rule can assert e.g. `role == primary`. When the node answers
  neither, the three fields are absent and that rule is unavailable, not failed.
  To run a query and compare a result, see the **MongoDB query** check. Uses
  `go.mongodb.org/mongo-driver/v2`.
- `postgres` (alias `postgresql`) — default port 5432; `tls` supported, plus the
  PostgreSQL sslmodes (`disable`/`require`/`prefer`/`verify-ca`/`verify-full`).
  `tls: true` is `sslmode=verify-full` (certificate chain and host name checked
  against the system roots); `skip-verify` is `sslmode=require` (encrypted,
  unverified). Uses `github.com/jackc/pgx/v5`. A startup refusal with SQLSTATE
  class `53` or `57P03` is [busy](#busy-servers). `socket` takes the socket
  file, such as `/run/postgresql/.s.PGSQL.5432`; the server offers no TLS
  there, so `tls` is ignored, as `psql` does. Over the socket, `peer`
  authentication matches the role to sermod's system user, root, so a `root`
  role connects without a password.
- `redis` (alias `valkey`) — default port 6379; `tls` supported. `user` is
  **optional** (legacy `requirepass` uses a password only, or no auth at all); a
  password-only check sends `AUTH <password>`. Verifies `PING` → `PONG` over RESP
  (no driver). A single `INFO all` (one round trip, understood by every Redis,
  Valkey and KeyDB) then reports the server `version` (pair with
  `on_version_change`) plus health fields exposed for `expect:`: `role`,
  `master_link_status` (replicas), `rdb_last_bgsave_status`,
  `aof_last_write_status`, `loading`, `used_memory`, `maxmemory`,
  `maxmemory_policy`, `evicted_keys`, `sync_full` (full resynchronizations
  served to replicas), `mem_fragmentation_ratio`, `connected_clients`,
  `maxclients` and `uptime_seconds`. Four fields are derived:
  `maxmemory_used_pct` is `used_memory` as a percentage of `maxmemory` (`0` when
  no limit is configured), `connected_clients_pct` is `connected_clients` as a
  percentage of `maxclients` (absent when the server does not report
  `maxclients`; a server whose INFO predates the field, before Redis 6.2 and
  KeyDB 6.3, is asked with `CONFIG GET maxclients`, and the field is left out
  only when that is refused too), `keys` is the key count summed over every
  database, and `rejected_calls` sums the commands refused before they ran
  (an `OOM` under `noeviction`, `LOADING`, a wrong arity) over every command of
  the reply's `commandstats` section; a server that predates the counter leaves
  it out. `evicted_keys`, `sync_full` and `rejected_calls` count
  since the server started, so bound their rise with `max_increase` rather
  than their value. Under `maxmemory-policy noeviction` a full server rejects writes
  while still answering `PING`, so assert `maxmemory_used_pct` where that
  matters; pair `keys` with `max_increase` to catch a store filling up fast.
  A `LOADING`, `BUSY`, `MASTERDOWN`, `MISCONF` or maxclients answer to `PING`
  or `AUTH` is [busy](#busy-servers).
- `memcached` (alias `memcache`) — default port 11211; `socket` supported (Unix
  socket), `tls` supported. No auth (the ASCII text protocol). Sends a single
  `stats` command and verifies the server answers `STAT` lines terminated by
  `END` — proof the daemon is up. Reports the server `version` (pair with
  `on_version_change`) plus counters exposed for `expect:`: `uptime`,
  `curr_connections`, `total_connections`, `rejected_connections`, `cmd_get`,
  `cmd_set`, `get_hits`, `get_misses`, `curr_items`, `total_items`, `bytes`,
  `evictions`, `limit_maxbytes` and `threads` (all numeric, so `>`/`<`/`==` work).
  Past its connection limit (`-c`) memcached answers `ERROR Too many open
  connections`, which is [busy](#busy-servers); bound `rejected_connections`
  with `max_increase` to see it before it happens to the probe.
- `imap` — default port 143; `tls` supported (implicit TLS / IMAPS — use port
  993). `user` is **optional**: with no credentials it verifies the server greets
  `* OK`; with a user/password it performs an IMAP `LOGIN`. A `* BYE` greeting
  that says the refusal is temporary (a connection limit, a shutdown) is
  [busy](#busy-servers). RFC 3501.
- `pop` (alias `pop3`) — default port 110; `tls` supported (POP3S — use port 995).
  `user` is **optional**: anonymous verifies the `+OK` greeting; with a
  user/password it performs `USER`/`PASS`. A `-ERR` greeting
  that says the refusal is temporary is [busy](#busy-servers). RFC 1939.
- `smtp` — default port 25; `tls` supported (SMTPS — use port 465; submission
  587). `user` is **optional**: anonymous checks the `220` greeting + `EHLO`; with
  a user/password it performs `AUTH PLAIN`. A `421` greeting or reply to
  `EHLO`/`HELO` (too many concurrent connections, shutting down) is
  [busy](#busy-servers). RFC 5321.
- `smtp_acceptance` — default port 25. Resolves the MX records of `recipient`,
  connects through the selected `interface`, sends `EHLO`, upgrades with
  STARTTLS, then tests `MAIL FROM` and `RCPT TO`. On acceptance it sends `RSET`
  and `QUIT`; it has no code path that sends `DATA`, so it never transfers or
  queues a message. `helo`, `mail_from`, and `recipient` are required bare
  identities; the recipient must be a canary mailbox controlled by the
  operator. `starttls` is `required` by default or may be `opportunistic`.
  Result data includes `mx_host`, `recipient_domain`, `starttls`, `accepted`,
  `smtp_stage`, and `smtp_status` (`accepted`, `temporary`, `permanent`,
  `policy`, or `protocol`); an SMTP rejection also includes `smtp_code`, the
  bounded `smtp_reply`, and the enhanced status when supplied. A `421` at any
  stage is also [busy](#busy-servers). MX targets are tried in preference order,
  up to three, each with an equal share of the time left in `timeout`, so size
  it for the slowest greeting you expect: a transport failure advances to the
  next target, while the first SMTP or local-policy verdict is retained so a
  lower-priority MX cannot mask it. A STARTTLS certificate that fails
  verification counts as such a verdict (`policy` at the `starttls` stage),
  not as a transport failure. A null MX is reported as a `policy`
  failure. A pre-DATA acceptance detects connection, TLS and early
  reputation/policy blocks; it cannot prove content acceptance, inbox
  placement, DKIM signing or spam classification.
- `nntp` (alias `nntps`) — default port 119; `tls` supported (NNTPS — use port
  563). `user` is **optional**: anonymous checks the greeting (`200` posting
  allowed / `201` prohibited — reported as `posting_allowed`); with a user/password
  it performs `AUTHINFO USER`/`PASS`. RFC 3977/4643.
- `ftp` — default port 21; `tls` supported (FTPS — use port 990). `user` is
  **optional**: anonymous checks the `220` greeting; with a user/password it
  performs `USER`/`PASS` (a password with no user logs in as `anonymous`). A
  `421` or `120` greeting is [busy](#busy-servers). RFC 959.
- `ssh` — default port 22 (no `tls`: SSH has its own transport crypto). `user` is
  **optional**: without a password, the probe verifies the key-exchange signature
  and captures the server's host key, then disconnects before attempting login.
  This avoids invalid-user authentication failures from monitoring. With a
  user/password, login must succeed. Result data: `fingerprint` (SHA256 of the host key),
  `host_key_algo`, `server_version`, `protocol`. Set **`on_change: true`** to
  alert when the host-key fingerprint changes — a possible re-key or
  man-in-the-middle. Uses `golang.org/x/crypto/ssh`.
- `fpm` (alias `php-fpm`) — PHP-FPM over FastCGI. Set `socket` to the pool's Unix
  socket (e.g. `/run/php/php8.2-fpm.sock`), or use `host`/`port` (default 9000) for
  a TCP pool. No auth. Performs a FastCGI request to `/ping` and expects `pong`, so
  the pool must have **`ping.path = /ping`** enabled. Each FastCGI response is
  limited to 1 MiB, including record headers and padding. Set **`status_path`** (the
  pool's `pm.status_path`) to additionally fetch the status page and expose pool
  metrics for `expect:`: `pool`, `process_manager`, `active_processes`,
  `idle_processes`, `total_processes`, `listen_queue`, `max_listen_queue`,
  `max_active_processes`, `max_children_reached`, `slow_requests`,
  `accepted_conn` and `uptime_seconds`.
- `dns` — default port 53 (UDP). No auth. Sends a query for `query` (default
  `localhost`; configuration validation rejects a name that cannot be sent,
  such as an empty label in `example..com` or a label over 63 bytes) of type
  `qtype` (default `A`; also `AAAA`, `CNAME`, `MX`, `NS`, `PTR`, `SOA`, `SRV`,
  `TXT`) and verifies the answer: `NOERROR`/`NXDOMAIN` pass
  (the server is up and speaking DNS). `SERVFAIL`, `REFUSED` and the other error
  rcodes are a **protocol verdict**: the server answered and rejected the lookup,
  so the check **fails** (firing, then recovered once the server answers again)
  with the rcode kept in its result data — never an *unavailable* observation.
  A timeout or a transport error is unavailable for rules and guards, and a watch
  [fires on it](configuration.md#an-endpoint-that-fails). A resolver that refuses
  a client's address (`allow-query`/`allow-recursion` ACLs) or that cannot validate a domain (DNSSEC → `SERVFAIL`)
  therefore shows as a failing watch, not as a broken check.
  Result data: the `rcode`, `qtype`, answer count and the resolved `addresses`
  (the answer's A/AAAA records, sorted and comma-joined), plus the header flags
  `aa` (authoritative answer: the data came from the zone the server serves),
  `ad` (authenticated data: a validating resolver verified the DNSSEC chain; the
  probe sets the AD bit in its query so validating resolvers report it) and `tc`
  (truncated reply) as `true`/`false` — so `expect` can require an actual
  resolution (`rcode: NOERROR`, `answers: {op: ">", value: 0}`), a specific
  address (`addresses: {op: "=~", value: "93\\.184\\..*"}`), that a zone is
  served with authority (`qtype: SOA`, `aa: true`) or that DNSSEC validation is
  in effect for a signed name (`ad: true`). Set `query` to a name the server
  should answer (e.g. a zone it is authoritative for), or to a reverse name
  with `qtype: PTR`. With `resolvconf: true` (instead of `host`, mutually exclusive) the
  probe asks the first `nameserver` of `/etc/resolv.conf` — the server the
  system would ask first; with pppd's `usepeerdns`, the provider's
  resolver, which is how the `pppd` catalog service verifies resolution through
  the uplink. If that resolver is local to the host (loopback such as
  `127.0.0.0/8`/`::1`, or any address assigned to a local interface), an
  `interface` pin is ignored for the DNS packet because the resolver must be
  reached locally. RFC 1035.
- `ntp` — default port 123 (UDP). No auth. Sends a client request and verifies the
  server answers in **server mode** with a synchronized **stratum (1–15)**; a
  kiss-o'-death (stratum 0) or unsynchronized (stratum 16) reply fails. Result
  data: `stratum`, the clock `offset_seconds`, the `leap` indicator
  (`none`/`add-second`/`del-second`/`unsynchronized`), `precision_seconds`,
  `root_delay_ms`, `root_dispersion_ms` and the `reference_id` (a stratum-1
  refclock label such as `GPS`, or the upstream server's IP). So an `expect:`
  rule can assert e.g. `leap == none` or a `root_dispersion_ms` ceiling. RFC 5905.
- `chrony` (alias `chronyd`) — default port 323 (UDP, chronyd's command port), or
  `socket` for its command socket (usually `/run/chrony/chronyd.sock`). No auth.
  This is the probe for a host running chrony: a chrony **client-only**
  configuration serves no NTP on port 123 at all, so the `ntp` probe cannot see
  it, while chrony's own command protocol reports the daemon's view of the clock.
  It reads the daemon's tracking state and its source counters. The *probe* never
  issues a command that changes anything; the one mutating command Sermo speaks
  is reachable only from a clock watch's `then.makestep` action, never from a
  check, and only over the command socket. Result data shares the `ntp` names where the
  meaning matches — `stratum`, `offset_seconds` (chronyd's correction to the
  system clock), `leap`, `root_delay_ms`, `root_dispersion_ms`, `reference_id` —
  plus `synchronized`, `reference_address`, `reference_time`,
  `reference_age_seconds`, `skew_ppm` (already an unsigned error bound), plus
  `frequency_ppm` and `residual_frequency_ppm` — each of those two also as
  `frequency_abs_ppm` / `residual_frequency_abs_ppm`, since `expect:` has no
  absolute-value operator —
  `rms_offset_seconds`, `last_offset_seconds`, `update_interval_seconds` and
  `sources`, `sources_online`, `sources_offline`, `sources_burst_online`,
  `sources_burst_offline`, `sources_unresolved`. A daemon that is running but not
  yet disciplining the clock answers normally with `synchronized: false` — that is
  a live daemon, so give sync loss its own watch with a `for:` window rather than
  expecting the probe to fail. **UDP is the default because it is chronyd's
  monitoring-only channel**: it refuses privileged commands, while the command
  socket is the fully privileged one. `reference_id` is chrony's *hash* of the
  peer address rather than the address itself, so it is reported as hex (an ASCII
  refclock label for stratum 1, as with `ntp`); the real peer is
  `reference_address` — which is also the key to match on when a rule must work
  against both probes, since chrony derives an IPv6 peer's identifier by
  hashing it but uses an IPv4 peer's address verbatim, so the same upstream can
  read `192.168.1.10` from `ntp` and `C0A8010A` from `chrony`. chronyd reports
  no version over this protocol, so
  `on_version_change` is inert — use the `chronyd` app's `--version` preflight.
  Prefer `type: clock` with `source: chrony` when you want drift thresholds and a
  graph rather than field assertions (see Clock drift).
- `snmp` — default port 161 (UDP). With **no `user`** it uses **SNMPv2c** with a
  community string (`password`, default `public` — the anonymous/shared-secret
  model). With a **`user`** it uses **SNMPv3 USM**: a `password` adds SHA
  authentication (authNoPriv), otherwise noAuthNoPriv. It reads the system group;
  result data carries `sys_object_id`, `snmp_version`, the description (as the
  version banner) and — when the agent exposes them — `sys_name`, `sys_contact`,
  `sys_location` and `sys_uptime_seconds` (assertable via `expect:`). Set
  **`on_change: true`** to alert when `sysObjectID` (the device identity —
  model/firmware) changes. Uses `github.com/gosnmp/gosnmp`.
- `tftp` — default port 69 (UDP). No auth. Sends a read request (RRQ) for `query`
  (default `sermo-tftp-check`) and verifies a valid TFTP packet: a `DATA` reply
  (the file is served) or an `ERROR` reply (e.g. file not found) both pass. Only
  datagrams from the server's address count, and a transfer the probe opened is
  ended at once with a TFTP `ERROR`, so the server does not retransmit. Result
  data: the `reply` kind and, for an error, `tftp_error_code` and `tftp_error`
  (its message). RFC 1350.
- `ldap` — default port 389; `tls` supported (implicit TLS / LDAPS — use port
  636). `user` is **optional**: with no credentials it does an **anonymous bind** (a
  successful bind, or an LDAP-level rejection, both prove the directory is up —
  only a transport error fails); with a user/password it does a **simple bind**
  where `user` is the bind DN and must succeed. Result data: the bind mode and
  result. Uses `github.com/go-ldap/ldap/v3`.
- `ajp` — default port 8009 (TCP). No auth. Sends an **AJP13 CPing** and expects a
  **CPong** — the same liveness probe Apache/nginx use against Tomcat's AJP
  connector.
- `ipp` (alias `cups`) — default port 631; `tls` supported (IPPS). No auth. POSTs
  an IPP `CUPS-Get-Default` request (asking only for `printer-name`, so the
  reply stays small) over HTTP and verifies a valid IPP response —
  any parseable reply proves cupsd is up and speaking IPP. Result data: the IPP
  version and status. Encoding and parsing use `github.com/OpenPrinting/goipp`;
  Sermo retains HTTP transport, interface binding, TLS and response limits. RFC
  8010/8011.
- `rsync` (alias `rsyncd`) — default port 873 (TCP). No auth. Reads the rsync
  daemon's `@RSYNCD: <version>` greeting; receiving it proves the daemon is up.
  A `socket` selects a Unix endpoint; `tls` supports a TLS-wrapped daemon endpoint.
  Result data carries the protocol version.
- `dhcp` (alias `dhcpd`) — default port 67 (UDP). **Linux only.** No auth. Sends a
  `DHCPDISCOVER` and verifies the server replies with a `DHCPOFFER` — proof it is
  up and handing out leases. It never sends a `DHCPREQUEST`, so **no real lease is
  consumed**. Two modes: set `interface` to **broadcast** the DISCOVER out that
  link and discover any server (`255.255.255.255`); omit it to **unicast** to
  `host` (a known server or relay). The client hardware address is a random,
  anonymous locally-administered MAC by default; set `mac` to a fixed 6-byte
  Ethernet address (e.g. for a server that only answers reserved clients);
  configuration validation rejects any other form. Result data: `offered_ip` and,
  when the offer carries them, `server_id`, `subnet_mask` and `lease_seconds`.
  **Requires elevated privileges** to bind the DHCP client port 68, like the
  `icmp` check; the host should not run a competing DHCP client on that
  interface. RFC 2131.

  Unlike the other probes, the per-interface mode pins the link with `IP_PKTINFO`
  per datagram instead of binding the socket to the device, and filters replies by
  the link they arrived on. That is what lets it check a DHCP server running on
  **this same host**: such a server answers with a broadcast the kernel loops
  back, and the looped-back copy does not carry the LAN device
  `SO_BINDTODEVICE` matches on, so a device-bound socket never sees the offer and
  the probe times out while the server answers every cycle. Egress is pinned just
  as strictly either way. Note the loopback caveat for the **unicast** mode: a
  server on this host will not answer a request aimed at `127.0.0.1`, or at the
  host's own LAN address, because the packet reaches it over `lo`, where it has no
  address pool — use the per-interface mode for a local server.

  ```yaml
  checks:
    dhcp-broadcast:
      type: dhcp
      interface: eth0            # broadcast on this link (discovers any server)
      mac: "02:00:00:ab:cd:ef"   # optional; default is a random anonymous MAC
    dhcp-unicast:
      type: dhcp
      host: 10.0.0.1             # unicast to a known server/relay (no interface)
  ```

- `dhclient` (alias `dhcp-client`) — default port 68 (UDP). **Linux only.** This
  is a local DHCP client check: `dhclient` receives offers on UDP/68 and does not
  provide a request/response server protocol. The check reads `/proc/net/udp` and
  passes when it finds a local UDP socket bound exactly to `host:port`. Unlike
  the other protocols, `host` defaults to the wildcard `0.0.0.0` (where a DHCP
  client binds), not `127.0.0.1`. It does not send packets and does not consume
  a lease. Set `lease_file` (the packaged catalog service defaults to
  `/var/lib/dhcp/dhclient.leases`; override it when your distribution stores ISC
  dhclient leases elsewhere) to also require an unexpired lease. If `interface`
  is set, the lease must belong to that interface. Expiries in UTC dates,
  `expire epoch N;` (dhclient's `db-time-format local`) and `expire never;`
  are read; an infinite lease reports `lease_expires_at: never` and no
  `lease_seconds_remaining`. A lease block whose expiry cannot be read is
  skipped, and its error is reported only when no unexpired lease remains.
- `rspamd` — default port 11334 (the controller worker); `tls` supported (HTTPS).
  No auth. Sends `GET /ping` and expects `200` with a `pong` body — the
  unauthenticated liveness endpoint every rspamd worker exposes (point `port` at
  11333 for the normal scanning worker or 11332 for the proxy). Result data: the
  rspamd version, read from the `Server` header.
- `libvirt` (alias `libvirtd`) — opens an RPC connection to a libvirt daemon and
  reads its version; both succeeding prove libvirtd is up. It runs no write
  operation. **Transport:** with no `socket`, `host` or `port` it dials the local
  Unix socket `/run/libvirt/libvirt-sock`; set `socket` for a different path such
  as `/run/libvirt/virtqemud-sock` on modular libvirt hosts, or set `host` and/or
  `port` to use plain **TCP** (default `127.0.0.1:16509`). TLS/SASL is not
  supported. On a socket-activated daemon the connection itself starts it; set
  [`skip_when_idle`](#check-interdependencies-requires--skip_when_changed--skip_when_idle)
  to the daemon's unit to leave it asleep until something else needs it.
  **Connect URI:** `query` selects the driver, default `qemu:///system` (e.g.
  `lxc:///`, `xen://`). No auth — local socket access is governed by the socket's
  permissions/polkit. Uses `github.com/digitalocean/go-libvirt`.

  Beyond liveness it exposes variables for conditions (best-effort — a driver that
  rejects them still reports up): **`domains.active`** (running VMs),
  `domains.inactive`, `domains` (total), and node capacity `node.cpus`,
  `node.memory_mb`. Set **`domain`** to a VM name to also read its `domain.state`
  (`running`/`paused`/`shutoff`/`crashed`/…), `domain.running` and
  `domain.paused_reason`; `on_change` then alerts on that VM's state transitions,
  and an unknown domain fails the check. `domain.paused_reason` is `none` unless
  the domain is paused, and otherwise why: `ioerror` (QEMU stopped the guest
  because its disk returned an error, a full host filesystem included), `user`,
  `migration`, `save`, `dump`, `snapshot`, `from_snapshot`, `watchdog`, `crashed`,
  `shutting_down`, `starting_up`, `postcopy`, `postcopy_failed`, `api_error` or
  `unknown`. See [resuming a guest after a disk error](services.md#resuming-a-guest-after-a-disk-error).
  Set **`network`** to a virtual network name to read `network.active` (boolean).
  An unknown network or unreadable state fails the check. For example,
  `expect: { network.active: { op: "==", value: true } }` checks that it is active
  without starting it. Network state also participates in `on_change`.
  Result data also carries the libvirt version, also as `lib_version`, the connect
  `uri`, the `transport` and the `hostname`.

  ```yaml
  checks:
    libvirt-local:
      type: libvirt              # dials /run/libvirt/libvirt-sock
      expect:
        domains.active: { op: ">=", value: 3 }   # alert if fewer than 3 VMs are running
    libvirt-modular:
      type: libvirt
      socket: /run/libvirt/virtqemud-sock
      query: "qemu:///system"
    libvirt-tcp:
      type: libvirt
      host: 10.0.0.4             # plain TCP on 16509
      query: "qemu:///system"    # optional connect URI (default qemu:///system)
    db-vm:
      type: libvirt
      domain: db01               # watch a single VM
      on_change: true            # alert on its state transitions
      expect:
        domain.state: { op: "==", value: running }
  ```

- `dbus` — connects to a D-Bus daemon and completes its SASL auth +
  `org.freedesktop.DBus.Hello` handshake — which alone proves the bus is up — then
  calls `org.freedesktop.DBus.GetId` to read the bus UUID. With both `bus_name`
  and `object_path`, it also resolves the well-known name with `GetNameOwner`
  and probes the returned unique owner. `probe` selects one of three constrained
  read-only operations: `peer` (the default) calls
  `org.freedesktop.DBus.Peer.Ping`; `introspect` parses
  `org.freedesktop.DBus.Introspectable.Introspect` and, when `dbus_interface` is
  set, requires that interface; `property` calls
  `org.freedesktop.DBus.Properties.Get` and requires both `dbus_interface` and
  `property`. Property values must be scalar (string, boolean, number or object
  path); use `expect.property_value` to assert the observed value. Every call
  sets `NO_AUTO_START`, so monitoring never activates a service and a call
  cannot race onto a replacement owner. By default, a name with no current
  owner is checked against
  `org.freedesktop.DBus.ListActivatableNames` before it counts as a failure: an
  activatable name is installed and starts on demand — `systemd-networkd` routes
  traffic perfectly while `org.freedesktop.network1` sits unactivated — so the
  check passes and reports `activatable`. Set `require_owner: true` for a
  resident daemon: `GetNameOwner` must then return a unique owner, and a merely
  activatable name fails. This detects a unit that remains active after losing
  its D-Bus connection. A name that is neither owned nor activatable really is
  absent, and still fails. `require_owner` is a boolean and requires the same
  `bus_name` plus `object_path` target. There is no
  arbitrary-method mode. Omitting all target fields keeps the bus-only probe;
  `bus_name` and `object_path` must otherwise be set together. It runs no write
  operation. **Target:** defaults to the system bus
  (`unix:path=/run/dbus/system_bus_socket`); set `socket` for a different
  socket path, or `query` for a full D-Bus address (`unix:abstract=…`,
  `tcp:host=…,port=…`). Socket-based, so there is no TCP port. No auth — access is
  governed by the socket's permissions. Result data: `bus_id`, the bus `address`
  and the connection's `unique_name`; a named-service probe also reports `bus_name`,
  `object_path`, `probe`, its unique `owner` (the `on_change` fingerprint), and
  any configured `dbus_interface`, `property` and `property_value`. A name that
  passed because it is activatable reports `activatable` instead of an `owner`.
  Uses `github.com/godbus/dbus/v5`. With `interface`
  and a TCP `query`, use exactly `tcp:host=…,port=…`; address alternatives,
  `nonce-tcp` and other D-Bus TCP transport options are rejected so Sermo never
  silently drops egress-interface binding. Unix-only alternatives remain local
  and therefore need no interface binding.

  ```yaml
  checks:
    dbus-system:                 # dials unix:path=/run/dbus/system_bus_socket
      type: dbus
    dbus-custom:
      type: dbus
      socket: /run/dbus/system_bus_socket   # or use `query` for a full address
    login1:
      type: dbus
      bus_name: org.freedesktop.login1
      object_path: /org/freedesktop/login1
      require_owner: true
    udisks2:
      type: dbus
      bus_name: org.freedesktop.UDisks2
      object_path: /org/freedesktop/UDisks2/Manager
      require_owner: true
    libvirt-dbus:
      type: dbus
      bus_name: org.libvirt
      object_path: /org/libvirt
      require_owner: true
    gdm-version:
      type: dbus
      bus_name: org.gnome.DisplayManager
      object_path: /org/gnome/DisplayManager/Manager
      require_owner: true
      probe: property
      dbus_interface: org.gnome.DisplayManager.Manager
      property: Version
      expect:
        property_value: { op: "=~", value: "^[0-9]+\\." }
  ```

- `avahi` (alias `avahi-daemon`) — the Avahi mDNS/DNS-SD (zeroconf) daemon, probed
  over its D-Bus API (`org.freedesktop.Avahi`). Connects to the system bus (SASL
  auth + Hello), resolves Avahi's unique owner without activation, and calls
  `org.freedesktop.Avahi.Server.GetVersionString` on that owner with
  `NO_AUTO_START` — a reply proves avahi-daemon is up and registered on the bus — reporting the `version`
  (pair with `on_version_change`) and, best-effort, the `hostname` and server
  `state` (Avahi's number: `2` is AVAHI_SERVER_RUNNING, which also sets
  `running: true`). **Target:** like `dbus`, defaults
  to the system bus; set `socket` for a different bus socket or `query` for a full
  D-Bus address. Socket-based, no TCP port, no auth. Uses
  `github.com/godbus/dbus/v5`. The same `interface` + TCP `query` restriction as
  `dbus` applies.
- `syncthing` — default port 8384; `tls` supported (`skip-verify` covers
  Syncthing's default self-signed GUI certificate). Sends `GET /rest/noauth/health`
  and expects `200` with `{"status":"OK"}` — the unauthenticated liveness endpoint.
  With an **API key** in `password` (sent as `X-API-Key`) it also reads
  `/rest/system/version` and reports the Syncthing version (`os`/`arch` too); a
  rejected key fails the check. The key follows a redirect within the same host,
  such as the GUI's from http to https; one to another host fails the check. No user.

  ```yaml
  checks:
    syncthing:
      type: syncthing
      host: 127.0.0.1
      # tls: skip-verify            # if the GUI is on HTTPS
      # password: "${env:ST_KEY}"   # optional API key -> also reports version
  ```

- `unifi` (aliases `unifi-controller`, `unifi-network`) — a UniFi Network
  controller (Ubiquiti). Default port 8443, **HTTPS-only** with a self-signed
  certificate, so `tls` here selects only verification: it is **skipped by
  default**; set `tls: true` to require a valid certificate. No user. Sends `GET
  /status` (the unauthenticated liveness endpoint) and expects `200` with JSON
  `meta.rc == "ok"`, reporting `server_version` (pair with `on_version_change`) and
  `uuid`. Targets the self-hosted UniFi Network application; on a UniFi OS console
  (UDM/Cloud Key) the controller is proxied under `/proxy/network/`, which this
  check does not follow.
- `influxdb` (alias `influx`) — an InfluxDB server. Default port 8086; `tls`
  supported (`true`/`skip-verify` → https; plain HTTP by default). No auth. GETs
  `/health` (InfluxDB 2.x / 1.8+) and verifies a JSON `status` of `pass`, reporting
  the server `version` (pair with `on_version_change`); on older servers without
  `/health` it falls back to `/ping`, which answers `204` with the version in the
  `X-Influxdb-Version` header. A `200` there needs that header or a JSON body, so
  another web server's page fails. A liveness/version check; to run an InfluxQL
  query and compare a result, see the **InfluxDB query** check.
- `prometheus` (alias `prom`) — a Prometheus server. Default port 9090; `tls`
  supported (https). GETs `/api/v1/status/buildinfo` and requires HTTP 200 with
  a JSON `success` status, reporting the server `version` (pair with `on_version_change`); on older
  servers it falls back to `/-/healthy` (liveness only), whose text must say
  `Healthy`. An optional `user`/`password` is sent as HTTP Basic auth (for a
  reverse proxy fronting the API).
- `cloudflared` (alias `cloudflare-tunnel`) — Cloudflare Tunnel's local metrics
  endpoint. Default port 60123; `tls` supported (https, plaintext by default).
  GETs `/metrics`, requires HTTP 200, and verifies that the Prometheus text
  contains `cloudflared_` metric names. This confirms the cloudflared daemon's own
  endpoint is responding instead of only checking that TCP accepts connections.
- `clamd` (alias `clamav`) — default port 3310 (TCP), or a Unix socket via `socket`
  (e.g. `/run/clamav/clamd.ctl`). No auth. Sends the clamd `VERSION` command
  and verifies a `ClamAV <version>/…` reply. Result data: the engine `version` (the
  daily signature-database part is dropped, so `on_version_change` stays quiet
  across routine DB updates) and the full `version_string`.
- `spamd` (alias `spamassassin`) — default port 783 (TCP), or a Unix socket via
  `socket`. No auth. Sends a SPAMC/SPAMD `PING` and verifies spamd answers
  `SPAMD/<v> 0 PONG`. Result data: the SPAMD protocol version.
- `nut` (aliases `ups`, `upsd`) — NUT (Network UPS Tools) upsd; default port 3493
  (TCP), `tls` supported (implicit TLS — upsd's `STARTTLS` upgrade is not used).
  `user`/`password` are **optional**: anonymously it sends `VER` and reports the
  upsd `version` (pair with `on_version_change`). With credentials it `LOGIN`-s to
  the UPS to verify access (`USERNAME`/`PASSWORD` alone are not checked by upsd).

  Set **`ups`** to the device name (or omit it when the server has a single UPS —
  it is auto-detected; an answer to `LIST UPS` that is not upsd's fails the
  check) to read its variables into the result, where you alert on
  them with `expect` or on state changes with `on_change`. Exposed variables
  (when present): `ups.status` (the power/battery state — `OL` online, `OB` on
  battery, `LB` low battery, `RB` replace battery, `CHRG`/`DISCHRG` …), `ups.load`,
  `ups.temperature`, `ups.power`/`ups.realpower`, `battery.charge`,
  `battery.charge.low`, `battery.runtime`/`battery.runtime.low`, `battery.voltage`,
  `input.voltage`, `input.frequency`, `output.voltage`, `ups.mfr`, `ups.model`. An
  unknown `ups` fails the check.

  ```yaml
  checks:
    ups:
      type: nut
      host: 192.168.1.10
      ups: myups                              # omit to auto-detect a single UPS
      user: monuser                           # optional (verifies access via LOGIN)
      password: ${env:NUT_PASS}
      on_change: true                         # alert on any ups.status transition
      expect:
        ups.status: { op: "=~", value: "OL" }  # alert when not online (use =~: status is "OL CHRG")
        battery.charge: { op: ">", value: 30 } # alert when charge drops to 30%
  ```

  `on_change` tracks `ups.status`; for the upsd software version use
  `on_version_change`. Because `ups.status` is a space-separated flag list (e.g.
  `OL CHRG`), match it with `=~` rather than `==`.
- `docker` — the Docker Engine API. By default it talks to the local Unix socket
  `/run/docker.sock`; set `host` and/or `port` (default `127.0.0.1`, port 2375)
  for a TCP daemon, or `socket` for a non-default path. `tls` supported; it does
  not change the default port, so set `port: 2376` with it. No `user`. It GETs `/info`
  (proving the daemon is up), reports the engine `version` (pair with
  `on_version_change`), and exposes counts: **`containers`**,
  **`containers.running`**, `containers.paused`, `containers.stopped`, `images`,
  and `warnings` (number of daemon warnings). Set **`container`** (name or id) to
  also read that container's `container.status` (`running`/`exited`/`restarting`/…),
  `container.health` (`healthy`/`unhealthy`/`starting`/`none`), `container.running`,
  `container.restartcount` and `container.exitcode`; `on_change` then alerts on its
  state/health transitions. An unknown container fails the check.
  With `memory: true`, a selected running container also reports
  `memory.used_bytes` (raw usage including cache), `memory.limit_bytes` (the
  effective limit reported by Docker), `memory.limited` and `memory.used_pct`.
  The sample uses the inspected container ID and a single non-streaming stats
  request. Unlimited containers report `limited: false`, zero limit and zero
  percentage; assert `memory.limited` if a limit is required. Missing stats or a
  changed container identity fail the probe. For example, use
  `expect: { memory.used_pct: { op: "<", value: 80 } }`.
  On every probe that tracks an identity (`docker`, `libvirt`, `nut`, `ssh`,
  `snmp`, `dbus`), `on_change` reports a transition as a failed cycle, but a move
  into a state the check accepts never drives a `start`/`restart` rule: a
  container that has just turned healthy is already repaired. To restart on a
  persistent bad state, assert it with `expect`, as
  `container.health: { op: "!=", value: unhealthy }`.

  ```yaml
  checks:
    docker:
      type: docker                            # local socket by default
      expect:
        containers.running: { op: ">=", value: 4 }  # alert if fewer than 4 are up
        containers.stopped: { op: "==", value: 0 }  # alert on any stopped container
        warnings: { op: "==", value: 0 }            # alert on daemon warnings
    web-container:
      type: docker
      container: web                          # watch one container
      on_change: true                         # alert on status/health transitions
      expect:
        container.health: { op: "==", value: healthy }
        container.restartcount: { op: "<", value: 5 } # alert on a restart loop
  ```

  Most interesting conditions: `containers.running` (expected services up),
  `containers.stopped` (crashed/exited containers), per-`container` `status`/`health`
  and `restartcount` (restart loops), `warnings`, and `on_version_change` for engine
  upgrades. The Docker check is read-only. To let Sermo start, stop, restart,
  pause or resume that same container through the safe operation engine, add a
  service-level `control: { type: docker, container: ... }` block.
- `smb` (aliases `samba`, `cifs`) — default port 445 (TCP). `user` is **optional**.
  It first runs an SMB2 `NEGOTIATE` (proving the server is up) and reports the
  negotiated **dialect** as the `version` (`2.0.2`/`2.1`/`3.0`/`3.0.2`/`3.1.1` —
  pair with `on_version_change`), the `protocol` family (`SMB2`/`SMB3`) and whether
  **signing is required**. With a `user` it then authenticates over **NTLM** (a
  failed login fails the check), counts the shares (`shares`), and — if a share is
  named in `query` — verifies it can be **mounted** (`share_access`). The domain
  may be embedded in `user` (`DOMAIN\user` or `user@domain`). The NEGOTIATE is
  native; the authenticated session uses `github.com/cloudsoda/go-smb2`.

  ```yaml
  checks:
    fileserver:
      type: smb
      host: 10.0.0.9
      user: "WORKGROUP\\monitor"     # optional; enables NTLM auth + share checks
      password: "${env:SMB_PASS}"
      query: "data"                   # optional: verify this share mounts
  ```

- `acpid` — the ACPI event daemon. **Socket-only** (no TCP port; `host` and
  `port` are rejected; defaults to
  `/run/acpid.socket`, override with `socket`). It is an event broadcaster with
  no request/response protocol, so the check is the **connect itself**: a
  successful connection proves acpid is listening (a stale socket left by a dead
  daemon refuses the connection). It reads nothing — reading would block until an
  ACPI event — and there is no version. No auth.
- `fail2ban` — fail2ban-server. **Socket-only** (`host` and `port` are
  rejected; defaults to
  `/run/fail2ban/fail2ban.sock`, override with `socket`). Its Python pickle
  command protocol is not worth reimplementing for a liveness check, so — like
  `acpid` — the check is the **connect itself**; it exchanges no commands. No auth.
- `lvmpolld` — LVM's poll daemon. **Socket-only** (`host` and `port` are
  rejected; defaults to
  `/run/lvm/lvmpolld.socket`, override with `socket`). Unlike acpid/fail2ban it is
  probed by protocol: it speaks LVM's generic daemon framework, so the check sends
  a `hello` request and verifies the daemon replies `OK`, also guarding against a
  different LVM daemon (lvmetad, dmeventd) by the reported protocol name. Result
  data: the `protocol` and `protocol_version` (the handshake exposes no lvm2
  software version). No auth.
- `rpcbind` (aliases `portmap`, `portmapper`) — default port 111 (UDP). No auth.
  Sends an **ONC RPC NULL** call (RFC 5531/1833) to the portmapper program (100000
  v2) and verifies that the requested program is present: a successful reply or a
  program-version mismatch passes, while an unavailable program, denied reply or
  another acceptance status fails. Result data carries the `rpc_status`. The same
  NULL-call probe backs the `nfs`/`mountd`/`statd` checks below.
  Set `transport: tcp` to use TCP record marking. Explicit `program` and/or
  `version` require an exact successful NULL reply; a version mismatch then
  fails. For another program Sermo first asks portmapper v2 GETPORT for that
  program/version/transport, rejects an unregistered port and probes the
  returned endpoint. Example: `{ type: rpcbind, host: 127.0.0.1,
  transport: tcp, program: 100024, version: 1 }`. Result data includes
  `program` and, for explicit targets, `program_version`.
- `nfs` (aliases `nfs-server`, `nfsd`) — an ONC RPC NULL to the NFS program
  (100003) over TCP (record marking), like `rpcbind`; default port 2049. A
  version-mismatch reply (e.g. an NFSv4-only server answering a v3 NULL) still
  passes. NFS-family RPC replies are limited to 1 MiB in total across fragments.
- `mountd` (aliases `rpc.mountd`, `nfs-mountd`) — the NFS mount daemon: an ONC RPC
  NULL to the MOUNT program (100005) over TCP, like `nfs`. **No fixed well-known
  port** — mountd registers a (often random) port with rpcbind; default 20048,
  override `port` (find it with `rpcinfo -p <host>`).
- `statd` (aliases `rpc.statd`, `nsm`, `nfs-statd`) — the NFS status-monitor (NSM,
  used for lock recovery): an ONC RPC NULL to the NSM program (100024), like
  `mountd`. Default port 662; same no-fixed-port caveat — override `port`
  (`rpcinfo -p <host>`).
- `nebula` (alias `nebula-vpn`) — a [Nebula](https://github.com/slackhq/nebula)
  mesh-VPN node. Default port 4242 (**UDP**). No auth. A real tunnel needs a
  CA-signed certificate, but a node answers a data packet for a tunnel index it
  does not know with a plaintext **recv_error** (telling the sender to
  re-handshake), so the check sends a Nebula `message` packet carrying a random
  index and verifies the node replies with a `recv_error` echoing it — proof the
  node is up, with no credentials. The reply is governed by the node's
  `listen.send_recv_error` setting (default `always`); a node set to `never` — or to
  `private` when probed from a public address — stays silent and reads as down, so
  probe lighthouses/nodes from an address their config answers.
- `openvpn` (alias `ovpn`) — an OpenVPN server. Default port 1194; `transport`
  selects the transport (`udp`, the default, or `tcp` — match the server's
  `proto`). No auth. The first step of the OpenVPN handshake is unauthenticated
  (TLS comes after): the check sends a `P_CONTROL_HARD_RESET_CLIENT_V2` carrying a
  random session id and verifies the server answers with a
  `P_CONTROL_HARD_RESET_SERVER_V2` acknowledging it. Result data: the `transport`.
  **Caveat:** the reset only gets a reply from a server without `tls-auth`/
  `tls-crypt`; those HMAC-wrap (or encrypt) control packets, so a bare reset is
  dropped — silence is then expected and is not proof it is down.
- `rdp` (alias `ms-wbt-server`) — default port 3389 (TCP). No auth. Sends an X.224
  **Connection Request** with an RDP Negotiation Request and verifies the server
  answers with an X.224 **Connection Confirm**; a negotiation failure still counts
  as up (the server answered). Result data: the negotiated `security` protocol
  (`rdp` = standard RDP security, `tls`, `hybrid` = CredSSP/NLA, `hybrid-ex`).
  MS-RDPBCGR; the negotiation precedes authentication, so no credentials.
- `guacd` (alias `guacamole`) — default port 4822 (TCP). No auth. Opens the
  Guacamole handshake by sending a `select` instruction for a protocol (`query`,
  default `vnc`) and requires a complete, correctly framed `args` reply proving
  that the selected protocol plugin loaded. An `error` reply fails the check;
  `SERVER_BUSY` (513) is busy evidence and cannot trigger remediation. Truncated
  or unexpected instructions also fail. Result data: the selected protocol and
  the reply `opcode`. This checks plugin availability, without authenticating or
  connecting to a remote desktop. The probe sends `disconnect` after `args`.
  The daemon runs one Guacamole handshake at a time per configured host and
  port so a new guacd child is less likely to inherit another probe's socket.
  Queued probes use no shared check slot and start their timeout when admitted.
  Older guacd versions ignore this instruction during the handshake and log an
  error; [GUACAMOLE-2369](https://github.com/apache/guacamole-server/commit/610559ed95619ee89c4eccdf2d9b148d4da41e4d)
  makes that intentional disconnect quiet.
- `asterisk` (alias `ami`) — default port 5038 (TCP); `tls` supported (AMI over
  TLS). No auth. On connect, Asterisk's Manager Interface sends an `Asterisk Call
  Manager/<version>` greeting before any login; reading it yields the manager
  `version` (result data also carries the full `banner`). Pair with
  `on_version_change` to alert on an Asterisk upgrade.
- `sieve` (alias `managesieve`) — default port 4190 (TCP); `tls` supported
  (implicit TLS). No auth. On connect the server sends a greeting of capability
  lines terminated by an `OK` response (RFC 5804); reading it and seeing the `OK`
  proves the server is up. The `IMPLEMENTATION` capability is reported as the server
  `version`. A `NO`/`BYE` greeting that says the refusal is temporary, such as a
  connection limit, is [busy](#busy-servers).
- `mqtt` — default port 1883 (TCP); `tls` supported (MQTTS, port 8883). Performs an
  MQTT 3.1.1 `CONNECT` handshake and verifies the broker answers `CONNACK`
  accepting the connection (return code 0). With no credentials it is an anonymous
  connect; `user`/`password` authenticate (MQTT 3.1.1 allows no `password`
  without a `user`, so configuration validation rejects one). Return code 3
  (`server-unavailable`) is [busy](#busy-servers); any other refused CONNACK
  (e.g. `not-authorized`, `bad-username-or-password`) fails the check with the
  reason; result data: the `connack` status. The probe ends with `DISCONNECT`, so
  the broker does not log a lost connection.
- `amqp` (alias `rabbitmq`) — default port 5672 (TCP); no auth. Sends the AMQP
  0-9-1 protocol header and verifies the broker's unprompted Connection.Start
  method. Reports the broker `version` plus best-effort `product`, `platform`
  and `cluster_name` fields for `expect`/`on_version_change`.
- `kafka` — default port 9092 (TCP); `tls` supported. No auth. Sends an
  `ApiVersions` request (API key 18, v0), which a broker or a KRaft controller
  answers before authentication, and verifies the reply's correlation id matches —
  proof the peer speaks the Kafka wire protocol. From the advertised API set it
  derives `role` (`broker` when the data-plane Produce API is present, `controller`
  when the Raft `Vote` quorum API is, and Produce is not) and the `produce_api` /
  `vote_api` (`yes`/`no`) flags, plus `api_count` and `error_code` — all assertable
  via `expect`. Used by the `kafka-broker` (9092, `expect role=broker`) and
  `kafka-controller` (9093, `expect role=controller`) catalog services.
- `varnish` (alias `varnishadm`) — default port 6082 (TCP, the `-T` management
  CLI of Varnish Cache and of Vinyl Cache, its renamed successor, whose `vinyld`
  keeps the same protocol). No auth. On connect the daemon sends a CLI response
  (a `<status> <length>` line and a body); status **200** carries the banner
  (with the version) and **107** is an authentication challenge (a CLI secret is
  set) — either proves the management CLI is up. Any other status, or a body
  shorter than its declared length, fails the check. Result data: the
  `cli_status`, `auth_required: true` for a challenge and, for a banner, the
  `version` (`varnish-7.4.1` or `vinyl-cache-9.1.0` → the number). The CLI secret
  authentication is not performed (liveness only). Without `-T` the daemon binds
  the CLI to a random localhost port, so pin it (`-T 127.0.0.1:6082`) before
  probing it.
- `ceph` (alias `ceph-mon`) — default port 3300 (TCP, the Ceph monitor's messenger
  v2; use port 6789 for the legacy v1). No auth. On connect a Ceph daemon sends a
  messenger banner (`ceph v2\n` for v2, `ceph v027` for v1); reading a `ceph v`
  banner proves it is a Ceph endpoint. Result data: the `messenger` version
  (`v1`/`v2`). The banner precedes the authenticated handshake, so no credentials.
  With `socket` it asks one daemon (mon, mgr, mds or osd) over its **admin
  socket** instead, natively and read-only, as `ceph --admin-daemon` does:
  `query` names the admin command (default `status`; a monitor answers
  `mon_status`), sent as a JSON command, and the check passes when the daemon
  answers with JSON, an object or a list (`session ls`, `dump_watchers`). An
  unknown command or any other reply fails with the daemon's own first line. Result data: the `socket`, the `query` and the
  daemon's `state` when it reports one (`peon`, `leader`, `active`,
  `up:active`…; a manager reports none). No auth beyond the socket's
  permissions.

  ```yaml
  checks:
    osd-admin:
      type: ceph
      socket: /run/ceph/ceph-osd.0.asok
    mon-admin:
      type: ceph
      socket: /run/ceph/ceph-mon.node1.asok
      query: mon_status
  ```

- `glusterfs` (aliases `glusterd`, `gluster`) — default port 24007 (TCP, the
  glusterd management daemon). No auth. The check only establishes a TCP
  connection: GlusterFS deliberately leaves the RPC NULL actor in its handshake
  program unimplemented, and calling it logs a false error in current glusterd
  releases. This is a node liveness check; use `gluster_cluster` for the local
  node's view of cluster health.
- `openvswitch` (aliases `ovs`, `ovsdb`, `ovsdb-server`) — default port 6640 (TCP,
  the Open vSwitch configuration database server `ovsdb-server`), or a Unix socket
  via `socket` (commonly `/run/openvswitch/db.sock`); `tls` supported (SSL). No
  auth. Issues an OVSDB (RFC 7047) `list_dbs` JSON-RPC request, requires the
  `Open_vSwitch` database, then uses a `transact` select to require its readable
  root row. The probe reports `ovs_version` as `version` when it is a string or
  a set containing one string. An empty set means the version is absent.
  A JSON `null` or malformed set fails the check. Result data also carries
  the `databases` list. The `ovsdb-server` catalog profile additionally runs the
  read-only `ovsdb-client needs-conversion` check every 10 minutes. It passes only
  when the live database schema matches the installed
  `/usr/share/openvswitch/vswitch.ovsschema` (output `no`); `yes` or a client error
  reports the schema watch unhealthy without converting the database. A separate
  daily `database-integrity` watch runs the read-only `ovsdb-tool show-log` over
  `/var/lib/openvswitch/conf.db` (override the profile's `database` variable when the
  file lives elsewhere). It parses every log record and works with standalone,
  active-backup and clustered files; an unreadable, truncated or malformed log
  fails the watch. For a clustered deployment, an operator may additionally run
  `ovsdb-tool check-cluster DB...` with copies from the different cluster members
  to check self-consistency and cross-consistency; Sermo does not infer or collect
  those remote files.

### SQLite integrity (`sqlite`)

A `sqlite` check verifies a local SQLite database file is healthy by running
SQLite's integrity check. It is a **local file** check (not a network protocol).

```yaml
checks:
  app-db:
    type: sqlite
    path: /var/lib/app/app.db   # required
    quick: false                # optional: true runs the faster PRAGMA quick_check
```

It passes (health-style, `OK == true`) when `PRAGMA integrity_check` reports
`ok`. A missing file or reported corruption fails the check with the detail; an
unreadable file or one that is not a SQLite database makes it unavailable. The file is opened
**read-only**, so the check never modifies it. `quick: true` runs
`PRAGMA quick_check` (faster, skips some per-row checks) for large databases.

### Gluster cluster (`gluster_cluster`)

A `gluster_cluster` check is a **local, read-only** view of the node's own
cluster state — not a network protocol, so it is documented here rather than in
the protocol list. It runs the installed `gluster --mode=script --xml` client
under the check timeout, using the host's existing Gluster management
credentials and trust configuration, and never changes cluster state. One run is
several commands in series, so without a `timeout` it gets at least 30 seconds
rather than `engine.default_timeout`. Use
`glusterfs` for a plain node-liveness probe of the management port.

Supply one or both of `peers` and `volumes`: every configured peer must be
present, connected and a cluster member, and a disconnected peer returned by
Gluster also fails the check. A disconnected peer is reported once under its
Gluster hostname, even when configured through an alias. Every configured
volume must exist, be started and
have exactly its configured number of `bricks` online. Only entries of
`gluster volume status` with a brick directory count as bricks; the quota,
bitrot, scrubber, snapshot and NFS daemons listed beside them do not, and a
brick the status omits (its peer dropped out) is reported as missing. `self_heal: true` requires
a running self-heal daemon; `max_heal_entries` and `max_split_brain_entries` are
optional non-negative limits (use `0` to require no pending entries).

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

The heal limits only apply to replicated volumes: `gluster volume heal` fails on
a pure distribute volume, so declaring them for one makes the whole check report
Unavailable. An absent or stopped volume is not asked for its heal entries: the
check fails and names that volume.

A brick that cannot answer a heal query — Gluster reports `-` instead of a count,
usually for a disconnected one — is listed as its own issue naming the brick and
the status Gluster gave for it. It never makes the check Unavailable: the peer,
volume, brick and self-heal state already collected stays reported.

### Replication (`replication`)

A `replication` check watches MySQL/MariaDB replication — a master-master pair
above all — through the server's own status rows. It is a **health** check
(`OK == true` means every watched connection replicates): both replica threads
must be `Yes`, and the lag may carry an explicit `behind` bound. The status
query is tried newest-vocabulary-first (`SHOW ALL SLAVES STATUS`,
`SHOW REPLICA STATUS`, `SHOW SLAVE STATUS`), so one check covers MariaDB,
MySQL 8 and older servers, whichever column spelling they answer with. The next
spelling is tried only after a syntax error; any other error, such as a missing
privilege, is the one reported.

```yaml
watches:
  db-replication:
    category: database
    interval: 1m
    check:
      type: replication
      engine: mariadb              # mysql | mariadb (default mariadb; same wire protocol)
      socket: /run/mysqld/mysqld.sock   # or host/port, the same fields as the mysql checks
      defaults_file: /root/.my.cnf # [client] account of the option file (root when it names none)
      # user: monitor              # or name the account: user plus
      # password: "${env:SERMO_MYSQL_PASSWORD}"
      behind: { op: "<", value: 60 }   # optional: fail when the lag breaks this bound
      # source_defaults_file: /etc/sermo/mariadb-source.cnf  # optional: measure the binlog pending from the source
      # pending_bytes: { op: "<", value: 512M }   # optional, needs source_defaults_file
      # connection: primary        # optional: scope to one MariaDB multi-source connection
    replication_control:
      start: true                  # offer the manual START REPLICA repair in the dashboard
```

- **Credentials** resolve like the [`sql`](#sql-query-sql) check with a
  `defaults_file`: the check's own `user`, `password`, `socket`, `host` and
  `port` first, then the option file's `[client]` groups, so the account
  `mysql` run by root uses needs no secret in the Sermo configuration. Without
  a `defaults_file` the check must name its `user`. The account needs
  `REPLICA MONITOR` (MariaDB 10.5.9 and later; `REPLICATION CLIENT` on MySQL),
  and `replication_control` needs the privilege to start the replica.
- With **no `connection`**, every replication connection the server reports must
  be healthy; the published lag is the **worst** across connections. With
  `connection:`, only that MariaDB multi-source connection (or MySQL channel) is
  judged, and an unknown name fails the check by name.
- **Pending binlog** (`source_defaults_file`, an absolute path): an option file
  whose `[client]` groups name an account on the source. The check asks each
  connection's source, at the status row's `Master_Host`/`Master_Port` (the
  option file's own host, port and socket are not used), for
  `SHOW BINARY LOGS`, and publishes in bytes of the source's binary log what
  the replica has not received yet (`unreceived_bytes`: from the IO thread's
  read position to the end of the source's current log), what it has received
  but not applied (`unapplied_bytes`) and their sum `pending_bytes`, which
  graphs. `Seconds_Behind_Master` cannot see the first part: an IO thread
  whose connection died without notice still reads `Yes` until
  `slave_net_timeout` (an hour by default), and with its relay log applied the
  replica reports 0 seconds behind. `pending_bytes: {op, value}` (a size such as
  `512M` or `1G`) fails the check when the backlog breaks it or cannot be
  measured: source unreachable, account refused, or a position in a binary log
  the source has already purged. A saturated source makes that failure
  [busy](#busy-servers), so no rule restarts a healthy replica over it. Without
  the bound an unmeasured backlog only shows in the message. The account needs
  `BINLOG MONITOR` on the source
  (`REPLICATION CLIENT` on MySQL); the source connection does not use TLS.
  With several connections each source is asked once per run and the worst
  backlog is published.
- **Thread states** publish as `io_stopped`/`sql_stopped` (0 ok / 1 stopped) and
  render as SLA-style **bands**; the lag graphs as `behind_seconds`. A stopped
  thread's message and reading quote the server's own `Last_IO_Error`/
  `Last_SQL_Error` — the text a DBA acts on. An IO thread in `Connecting` state
  is not replicating and does not pass.
- **`replication_control.start: true`** offers the manual repair in the
  dashboard: Sermo revalidates live status, runs `START REPLICA` (or the
  engine's older spelling, the MariaDB named-connection form, or MySQL's
  `FOR CHANNEL` form) exactly as the manual process would, then re-reads status
  until both threads run. Without
  `connection` on a MariaDB server with named connections it runs
  `START ALL SLAVES`, since plain `START SLAVE` would start only the default
  connection while the check covers them all. It is an
  explicitly requested admin action behind confirmation — never autonomous —
  and it cannot skip or discard replication events.
- A server with no replication configured fails the check: declaring the watch
  asserts replication exists. The `mariadb` and `mysql` catalog services ship it
  disabled as
  [`alert-if-replication-broken`](services.md#mariadb-and-mysql-replication-watch).

### SQL query (`sql`)

A `sql` check runs a query against a database and compares its **scalar result**
(the first column of the first row) against a `value`. It is **condition-style**
(`OK == true` means the comparison holds), so in rules `active: {check: …}`
fires on it. It uses the same connection fields as the MySQL/PostgreSQL checks
and opens SQLite databases read-only.

```yaml
checks:
  jobs-backlog:
    type: sql
    engine: postgres            # mysql | mariadb | postgres | sqlite
    host: 127.0.0.1             # mysql/postgres: host/port/user/password/database/tls
    user: monitor
    password: "${env:PGPASS}"
    database: app
    query: "SELECT count(*) FROM jobs WHERE state = 'queued'"
    op: ">"                     # == | != | > | >= | < | <= | contains | =~
    value: "100"
  schema-version:
    type: sql
    reports: health             # here a match is the expected state, not the alarm
    engine: sqlite
    path: /var/lib/app/app.db   # sqlite: a path, opened read-only
    query: "SELECT value FROM meta WHERE key = 'schema'"
    op: "=~"                    # regular expression (Go/RE2)
    value: "^v[0-9]+$"
```

- **Operators:** `>`, `>=`, `<`, `<=` compare numerically (result and `value`
  must parse as numbers); `==` / `!=` compare numerically when both are numbers,
  otherwise as strings (equal/different); `contains` is a substring match; `=~`
  matches the result against `value` as a Go (RE2) regular expression.
- **Engines:** `mysql`/`mariadb` and `postgres` use the same connection fields
  as their protocol checks (`host`/`port`/`user`/`password`/`database`/`tls`)
  and **require a `user`**; `sqlite` takes a `path` and opens it **read-only**. The `mysql`/`mariadb` and `postgres` engines also accept `socket`
  (a Unix socket path, e.g. `/run/mysqld/mysqld.sock` or
  `/run/postgresql/.s.PGSQL.5432`) in place of `host`/`port`; the
  `replication` check honours it the same way. PostgreSQL ignores `tls` on a
  socket and MySQL ignores `tls: true`, because there is no host name to verify.
- **`defaults_file`** (`mysql`/`mariadb` only, an absolute path) reads a MySQL
  option file exactly as [`db_queries`](#running-database-statements-db_queries)
  does: the `[client]` groups fill every connection field the check leaves
  unset, and `user` is no longer required (it defaults to `root`). That is how
  the mysql client run by root connects, and root keeps the server's one
  reserved connection, so the check still reads while ordinary clients get
  "too many connections".
- **`absent_value`** (`sqlite` only, a scalar) is the result the query stands
  for while the database file does not exist. Use it for a program that
  creates its database on first use, so that the file's absence is the normal
  state rather than a failed reading. Exim's hints databases are an example:
  `absent_value: 0` makes a cleanup watch read "0 records" until the first
  deferral creates the file. Only a missing file takes this value; any other
  error opening or querying the database keeps the check unavailable.
- **`levels:`** restate `op` + `value` with a stricter bound to escalate a
  matching result, e.g. warning from 80 and error from 95:

  ```yaml
  checks:
    connections:
      type: sql
      engine: mariadb
      socket: /run/mysqld/mysqld.sock
      defaults_file: /root/.my.cnf
      query: SELECT ROUND(100 * COUNT(*) / @@GLOBAL.max_connections, 1) FROM information_schema.PROCESSLIST
      op: ">="
      value: 80
      severity: warning
      levels:
        error: { op: ">=", value: 95 }
  ```

- Result data carries `engine`, `query`, `op`, `threshold`, the raw `result`
  string and, when numeric, a `value` for hooks/rules. A query error, a missing
  database without `absent_value` or a `NULL` result makes the check
  unavailable, not a threshold verdict. A server that refuses the
  connection or the query as saturated or not ready is
  [busy](#busy-servers), with `busy_reason` and `error_code`. The check only
  reads — point it at a read-only user.

### Running database statements (`db_queries`)

A `db_queries` watch lists the statements a MySQL, MariaDB or PostgreSQL server
is running and alerts **per statement** on duration, CPU or memory thresholds. It
is watch-only (a host watch under `watches:` or a service watch); it cannot be a
service `checks:` entry or a preflight. The catalog `mysql`, `mariadb` and
`postgres` services ship one as `alert-if-query-long-running` (see
[services](services.md#long-running-database-statements)).

PostgreSQL activity sampling selects the columns available on the server,
including the `procpid`/`current_query` layout used before 9.2. Cancellation
requires PostgreSQL 10 or newer so the atomic identity check can also verify
that the target is a client backend. Older servers remain available for
read-only monitoring; they are not authorized for cancellation.

```yaml
watches:
  long-queries:
    interval: 30s
    check:
      type: db_queries
      engine: mariadb            # mysql | mariadb | postgres
      socket: /run/mysqld/mysqld.sock   # or host/port
      defaults_file: /root/.my.cnf      # mysql/mariadb only
      min_duration: 5m           # duration-only alert
      exclude_users: [backup]    # optional filters: which statements alert
      severity: warning
      summary: "query ${id} by ${user} on ${database} running ${elapsed}: ${query}"
```

- **`engine`** (required): `mysql`/`mariadb` read
  `information_schema.PROCESSLIST`, `postgres` reads
  `pg_stat_activity`. A MySQL/MariaDB server's flavour and whether it answers
  the thread columns (MariaDB `TID`, MySQL `performance_schema.threads`) are
  detected once, so a sample is one query; a failed sample detects them again.
- **`host`, `port`, `user`, `password`, `database`, `tls`**: the usual database
  connection fields; PostgreSQL requires `user`.
- **`socket`**: a Unix socket path instead of `host`/`port`, such as
  `/run/mysqld/mysqld.sock` or `/run/postgresql/.s.PGSQL.5432`.
- **`interface`**: the [egress interface](#egress-interface-interface) of a
  connection to `host`/`port`; of a list, the first.
- **`defaults_file`** (MySQL/MariaDB only): an option file read natively for the
  fields the check leaves unset (see Credentials below).
- **`min_duration`**: without resource thresholds, a statement running at least
  this long is an incident. With resource thresholds, this is an optional minimum
  age before resources are evaluated. If supplied, it must be positive. At least
  `min_duration` or one resource threshold is required.
  Only a duration-only watch marks a statement as long-running; passing a
  resource watch's age gate does not itself mark or alert the statement.
- **`cpu`**, **`cpu_thread`**, **`memory`**: optional `{op, value}` resource
  predicates, evaluated against each statement's own sample. Any matching
  resource predicate triggers the statement's incident, after `min_duration`
  when set and only within the account/database filters. `cpu` is a percentage
  of all host CPUs; `cpu_thread` is a percentage of one logical CPU (100% means
  one fully occupied CPU). CPU thresholds accept numbers or `%` in 0..100.
  `memory` is bytes and requires a size suffix, for example `256MiB` or `1G`.
  It is MariaDB's per-connection memory or a PostgreSQL backend's resident
  memory; MySQL does not supply per-connection memory.
- **`users`/`exclude_users`**, **`databases`/`exclude_databases`**: only
  statements of (not of) these accounts, in (not in) these databases, alert.
  Quote a name YAML reads as a number or a boolean, such as `"1000"`.
- **`states`** (PostgreSQL only): the `pg_stat_activity.state` values listed
  (default `[active]`; add `idle in transaction` to see open transactions).
- **`max_query_length`**: statement text kept per row, in characters (default
  `1000`). **`max_rows`**: rows published to the dashboard, longest first
  (default `50`).
- **`timeout`**, **`severity`**, **`summary`**: as for any check.

For example, this service watch alerts when a statement at least 30 seconds old
exceeds **either** 90% of one CPU **or** 256 MiB. Add `cpu` to watch total CPU
share as another independent limit. On eight logical CPUs, a thread using 100%
has a total CPU share of 12.5%.

```yaml
watches:
  resource-heavy-queries:
    interval: 30s
    check:
      type: db_queries
      engine: mariadb
      socket: /run/mysqld/mysqld.sock
      defaults_file: /root/.my.cnf
      min_duration: 30s
      cpu_thread: { op: ">", value: "90%" }
      memory: { op: ">", value: 256MiB }
      exclude_users: [backup]
      severity: warning
```

The same check works in a host watch. Omit `min_duration` to evaluate resource
limits as soon as the readings are ready; CPU still needs two samples. CPU
requires a local database and a readable, verified server thread. PostgreSQL
memory also requires a local backend; MariaDB reports its connection memory
through SQL, including for remote connections. Missing readings are unknown,
never zero: a known matching resource can fire, but otherwise a missing reading
makes the result unavailable. An open incident stays open through missing
samples. These watches do not support `for:`, `within:` or `levels:`.
If the statement's OS thread changes, CPU and IO need a new baseline on the
verified replacement thread; counters from different threads are never combined.
The dashboard's check predicates show every configured resource threshold and
the minimum age when present.

**What is listed.** The watch's own connection never appears. MySQL/MariaDB
skip idle and server threads: `Sleep`, `Daemon`, `Binlog Dump*`, `Slave_*`,
`Connect` and `Register Slave` commands, the `system user` and
`event_scheduler` accounts, and rows with no statement text. PostgreSQL lists
client backends only, in the configured `states`. The filters decide which
statements *alert*; the dashboard still lists every statement, so a filtered one
is visible but never an incident. MariaDB reports elapsed time to the
millisecond; MySQL's `TIME` counts whole seconds.

**Credentials.** `defaults_file` reads the `[client]`, `[client-server]`,
`[client-mariadb]` and `[mysql]` groups of a MySQL option file (`user`,
`password`, `socket`, `host`, `port`) for every field the check does not set
itself — the same credentials the `mysql` client run by root uses. The file's
`socket` applies only when the check sets no `host` or `port` and the file's
`host` is absent or `localhost`; a check with just `port: 3307` connects to
`127.0.0.1:3307` or to the file's `host`. A missing
file means no options, and `user` defaults to `root`. MySQL needs the `PROCESS`
privilege to list other accounts' threads; PostgreSQL needs `pg_monitor` (or
superuser) to read other roles' statement text.

**Per-statement incidents.** Each matching statement emits one `firing` event
at the watch's `severity`, whose
message names the engine, connection id, elapsed time, user, database, client
host, command/state and the statement text; a resource alert also names the
matching thresholds and their measured values. A resource incident recovers
when a valid sample no longer meets any configured threshold, and can fire
again if usage rises. When the statement finishes — or
its connection starts another one — the watch emits `recovered`. Each statement
is its own incident in [`event_notify`](configuration.md#fleet-wide-event-alerts)
(the event's check is `query:<key>`), so two slow statements are two alerts,
each recovered on its own, and every target's `min_severity` applies. The
watch's published result is failing while any statement is over the threshold,
with `count`, `long_count` and `oldest_seconds` in its data. Resource watches
also publish `matched_count`, and `unknown_count` when readings are missing.

A server that refuses the watch's own connection as saturated ("Too many
connections", "sorry, too many clients already") is [busy](#busy-servers): the
watch reports `server busy: Too many connections (1040)` with `busy_reason` and
`error_code` instead of a driver error, and keeps its open incidents.

**Bounded samples.** Each cycle evaluates at most the 500 oldest statements.
The sampler reads one extra row to detect an incomplete list; exactly 500 rows
can still be complete. An incomplete sample publishes `complete: false` and
cannot report a healthy watch just because none of the sampled statements
matches. Counts describe the sampled rows. Open incidents for unlisted statements
stay pending until a later observation establishes their recovery. A different
statement observed on the same connection confirms that the previous one ended,
even in a partial sample. Pending incidents are persisted separately from the
current statement list and are not
shown as live sessions or considered for automatic cancellation. The Sessions
source reads `partial` when the list is incomplete or required resource readings
are missing, even when another statement has already crossed a threshold.

**Restarts.** The alerted statements are persisted with the watch's sample. A
restarted or reloaded `sermod` restores them as already announced: a statement
still running is not alerted twice. The initial observation-only cycle does not
fire hooks, send notifications or close incidents, including when a connection
has started a replacement statement. Pending recoveries survive another restart
and are dispatched on a live cycle once the observation confirms them.

The Sessions expansion follows the same statement across refreshes, including
small changes in MySQL's estimated start time. Its stable presentation identity
is separate from the latest identity used to re-verify cancellation; a new
statement on the same connection starts collapsed.

**Failures and stopped services.** A connection or query failure publishes the
watch as unavailable and reports one availability incident; it recovers on the
first good sample. A service watch skips its sample while the service is not
`active`, so a stopped database is not reported as a broken probe.

**Hooks and notifiers.** `then.notify` and `then.hook` work as on any watch,
once per statement incident. When it ends, the hook runs again, and the notifiers
that announced the statement live hear its recovery; those a mute, panic mode or
`dry_run` kept quiet do not. The hook environment adds `SERMO_DB_ENGINE`,
`SERMO_DB_QUERY_ID`, `SERMO_DB_USER`, `SERMO_DB_NAME`, `SERMO_DB_HOST`,
`SERMO_ELAPSED_SECONDS`, `SERMO_QUERY` and `SERMO_CHANGE` (`long` for a duration
alert, `threshold` for a resource alert, `cleared` when resource usage recovers,
`ended` when the statement finishes). Measured samples also supply `SERMO_CPU`,
`SERMO_CPU_THREAD` (percentages) and `SERMO_MEMORY` (bytes). `summary:` may use
`${id}`, `${user}`, `${database}`, `${host}`, `${query}`, `${elapsed}` and
`${value}` (elapsed duration), plus `${cpu}`, `${cpu_thread}` and `${memory}`
(bytes); a missing resource renders as `unavailable`. `levels:` and
`then.action` are rejected: each statement uses the watch's own `severity`.

**Redaction.** Statement text is redacted before it is stored, shown, logged or
handed to a hook: the secret after `IDENTIFIED BY`, `PASSWORD(...)`,
`SET PASSWORD`, `MASTER_PASSWORD`/`SOURCE_PASSWORD` and PostgreSQL's
`PASSWORD '...'` (also written `E'...'`, `U&'...'` or `$$...$$`), and the
password of a connection string inside a literal
(`password=...`, `scheme://user:...@host`), becomes `'***'`. Whitespace is
collapsed to single spaces, then the text is cut to `max_query_length`. A SQL
password literal is masked in full even when it contains connection-string
syntax or escaped quotes.

**Killing a statement.** The dashboard's Sessions panel and
`sermoctl sessions kill` cancel one listed statement of a *service* watch
(`kill_query`, a guard-blockable manual action; see
[safety](safety.md#database-statement-kills)). A service watch may also opt
into an automatic kill:

```yaml
# services/mariadb.yml
uses: mariadb
watches:
  alert-if-query-long-running:
    check:
      min_duration: 5m
    then:
      kill_query:
        after: 30m               # required; at least check.min_duration
        mode: query              # query (default) | connection
        users: [report]          # users and/or databases: required
        databases: [analytics]
    policy:
      cooldown: 10m              # required, positive
      max_actions: 3
      max_actions_window: 1h
```

The kill is never shipped by the catalog and only exists on a service watch: it
runs through the service's operation engine. At most one statement is killed per
cycle, the longest eligible one first, and only one the watch counts as long —
past `min_duration` and within the check's own `users`/`exclude_users`/
`databases`/`exclude_databases` filters, so it never stops a statement it was
told to ignore — that has run at least `after` and matches the kill's
`users`/`databases` (both lists, when given, must match). Immediately before
acting, the engine re-reads only the target and requires the same statement
identity and the same `after`, selector and filter condition; otherwise it does
nothing. The watch's own `policy:` paces the kills, separately from the
service's restart budget, and only a kill that stopped a statement spends it (a
held-back kill is reported once per statement). `dry_run: true` reports `would
kill_query` once per statement, panic mode holds the kill back until it clears,
and a guard that blocks `kill_query` blocks it. A PostgreSQL session `idle in
transaction` runs no statement to cancel: `mode: query` refuses it, so watching
that state with an automatic kill needs `mode: connection`. `policy:` is only
accepted together with `then.kill_query`.

Resource thresholds cannot be combined with `then.kill_query`: its fresh target
read revalidates duration and selectors, but cannot revalidate a CPU rate
without a second sample. Use a separate duration-only watch for automatic
cancellation. Resource watches still permit manual cancellation through the
usual identity verification, operation locks and guards.

### MongoDB query (`mongodb-query`)

A `mongodb-query` check runs a MongoDB query, compares a **scalar result** with
`value`, and is **condition-style** (`OK == true` means the comparison holds).
It uses the same connection variables as the `mongodb` connection check
(`host`/`port`/`user`/`password`/`database`/`tls`, plus `auth_source`), the same
direct connection to that node, and the official MongoDB driver. Three query shapes are supported:

```yaml
checks:
  failed-jobs:                    # 1) document count
    type: mongodb-query
    host: 127.0.0.1               # host/port/user/password/database/tls/auth_source
    user: monitor
    password: "${env:MGPASS}"
    database: app
    collection: jobs
    filter: '{"status":"failed"}' # optional JSON filter; default {} (count all)
    op: ">="                      # == | != | > | >= | < | <= | contains | =~
    value: "10"
  queued-jobs:                    # 2) aggregation pipeline (scalar at `result`)
    type: mongodb-query
    database: app
    collection: jobs
    pipeline: '[{"$match":{"state":"queued"}},{"$count":"n"}]'
    result: "n"                   # dotted path into the first result document
    op: ">"
    value: "100"
  connections:                    # 3) database command (scalar at `result`)
    type: mongodb-query
    database: app                 # command runs here; defaults to admin
    command: '{"serverStatus":1}'
    result: "connections.current" # dotted path into the reply
    op: ">="
    value: "5000"
```

- **Query shapes** (exactly one): a **`collection`** (+ optional JSON `filter`)
  compares the matching **document count**; a `collection` + JSON **`pipeline`**
  runs an aggregation; a **`command`** runs a database command. `pipeline` and
  `command` extract a scalar at the dotted **`result`** path (a collection count
  needs no `result`). `filter`/`pipeline`/`command` accept relaxed **extended
  JSON** (so `$oid`, `$date`, etc. work). `filter` belongs to a count and cannot
  be combined with a `command`, nor with a `pipeline`, which selects with its own
  `$match` stage. A collection query requires a `database`; `command` defaults to
  `admin`.
- **Operators** behave exactly as the `sql` check's (`>` `>=` `<` `<=` numeric;
  `==`/`!=` numeric-or-string; `contains` substring; `=~` RE2 regexp).
- **Auth:** with a `user`, credentials are checked against `auth_source` (default
  `database`, then `admin`). The check only reads — point it at a read-only user.
- Result data carries `mode`, `op`, `threshold`, the raw `result` and, when
  numeric, a `value` for hooks/rules.

### InfluxDB query (`influxdb-query`)

An `influxdb-query` check runs an InfluxDB query, compares a **scalar result**
with `value`, and is **condition-style** (`OK == true` means the comparison
holds). It uses the `influxdb` connection variables (`host`/`port`/`user`/
`password`/`tls`). The **`language`** selects the query API:

- **`influxql`** (default) — InfluxDB **1.x** `GET /query` against a `database`.
- **`flux`** — InfluxDB **2.x** `POST /api/v2/query` against an `org` with a
  `token`.

```yaml
checks:
  cpu-load:                     # InfluxQL (1.x)
    type: influxdb-query
    host: 127.0.0.1             # host/port/user/password/tls (https when tls set)
    user: monitor               # optional: sent as HTTP Basic auth
    password: "${env:INFLUXPW}"
    database: telegraf          # required for influxql
    query: "SELECT mean(usage_user) FROM cpu WHERE time > now() - 5m"
    op: ">="                    # == | != | > | >= | < | <= | contains | =~
    value: "80"
  disk-flux:                    # Flux (2.x)
    type: influxdb-query
    language: flux
    host: 127.0.0.1
    tls: true                   # InfluxDB 2.x is usually https
    org: my-org                 # required for flux
    token: "${env:INFLUX_TOKEN}" # required for flux (Authorization: Token …)
    query: >
      from(bucket: "telegraf")
        |> range(start: -5m)
        |> filter(fn: (r) => r._measurement == "disk" and r._field == "used_percent")
        |> mean()
    op: ">="
    value: "90"
```

- **Scalar selection.** *InfluxQL* returns rows of `[time, …]`; by default the
  result is the **last column** of the first row of the first series (the
  aggregate value, since `time` is first). *Flux* returns annotated CSV; by
  default the result is the **`_value`** column of the first data row. Set
  **`column`** to read a named column in either mode. A query that matches nothing
  makes the check unavailable ("no value").
- **Operators** behave exactly as the `sql` check's (`>` `>=` `<` `<=` numeric;
  `==`/`!=` numeric-or-string; `contains` substring; `=~` RE2 regexp).
- **Auth.** *InfluxQL:* a `user`/`password` is sent as HTTP Basic auth; an
  optional `token` (1.8+/2.x compatibility) is sent as `Authorization: Token …`
  and takes precedence. *Flux:* the `token` is required. The check only reads —
  point it at a read-only user/token.
- Result data carries `language`, `query`, `op`, `threshold`, the `database`/`org`
  in use, the raw `result` and, when numeric, a `value` for hooks/rules. A query
  error (e.g. unknown database, bad token) makes the check unavailable.
  An incomplete response, a body-read timeout or a response larger than 1 MiB
  also makes it unavailable, even if the received prefix contains a scalar.

### Size growth (`size`)

A `size` check measures a file, a directory (recursive sum of its regular
files) or a **glob pattern** (sum of every match) and **alerts when the total
exceeds `max`**, or **grows** by at least `grow_by` within the `within`
window — useful to catch a runaway log, a disk-filling spool, a leaking cache
or database binary logs that stop expiring. Configure `max`, `grow_by` with
`within`, or both: each is an independent condition and either trips the
check. They are still one check with one incident: while `max` already holds
it open, growth adds its cause to the message but sends no second alert. An
empty value counts as absent, so a catalog variable set to `""` switches its
limit off. Only **increases** trip the growth window: a steady or shrinking
path passes. It is **condition-style** (`OK == true` means "too big" or "grew too
fast", so `active: {check: …}` fires) and **stateful**. Growth history persists
while the service worker or watch is alive and resets when that worker/watch is
rebuilt, for example after a config reload.

```yaml
watches:
  log-runaway:
    check:
      type: size
      path: /var/log/app.log   # a file, or a directory (recursive sum of file sizes)
      grow_by: 1GB             # alert if it grows at least this much…
      within: 1h               # …within this sliding window
    then:
      notify: [ops-email]      # and/or a hook
  binlogs:
    check:
      type: size
      path: "/var/lib/mysql/mariadb*"   # a glob: the sum of every match
      max: 20G                          # alert while the total is over this…
      grow_by: 1G                       # …or when it grows 1 GiB
      within: 30m                       #    within half an hour
      severity: error
```

(The examples in this file use compact global `watches:` maps. In a file under
`paths.watches`, write the same watch as a `name: log-runaway` document and keep
the inner fields at the top level.)

(Note `within` here is the size check's **own field** — the duration of its
growth window — not the watch-level `within: {cycles|duration, min_matches}`
firing window, which a size watch normally does not need.)

`path` must be absolute. When it contains `*`, `?` or `[` it is a glob
pattern, and a malformed one is a validation error. Every match — a file or a
whole directory tree — is summed, and a name the pattern selects is measured
even when it starts with `.`. A pattern that matches nothing measures
**0 bytes** and is healthy, because an empty binlog set is a fine answer. The
directory before the first wildcard must exist, though: a missing one makes
the check unavailable, exactly like a missing literal path, so a wrong
directory is never read as "nothing there". A match that vanishes between the
glob and its stat — a log rotated away — is skipped, as a directory entry that
vanishes during the walk is.

Each cycle it samples the total and compares it against the sample nearest to
the start of the window, `within` ago (see **Growth bound** for how that sample
is chosen).
`max` trips when `current > max`, from the very first cycle: it is an absolute
limit and needs no baseline. The growth window trips when
`current − baseline ≥ grow_by`; its first cycle only baselines (no alert).
`max` and `grow_by` use the same size grammar as every other size field
(`free_bytes`, `expand.by`): an explicit `K`/`M`/`G`/`T` suffix (optional
`B`/`iB`), binary units (`1G` = 2³⁰), with plain byte counts rejected. Each
must be positive and fit a signed 64-bit byte count; `grow_by` and `within`
come together. The message names the measured total, the number of files when
it is not exactly one, the `max` it is over (or under) and the growth over the
window. Result data carries `current_bytes`, `files`, `max_bytes` when `max`
is set and, when a window is set, `baseline_bytes`, `growth_bytes` and the
`window`; `value` is the growth when a window is configured, otherwise the
current total. A selected path that is a symlink is measured through its target,
including a directory target; symlinks encountered inside that directory are
not followed. A directory walk skips hidden descendants by default; set
`include_hidden: true` to include them. A hidden path named directly is
always sampled. Point it at a bounded path.

### WebSocket (`websocket`)

A `websocket` check verifies a WebSocket endpoint completes the RFC 6455 opening
handshake: it sends the HTTP `Upgrade` request and checks the server answers
`101 Switching Protocols` with a `Sec-WebSocket-Accept` matching the sent key
(so it confirms a real WebSocket server, not just any HTTP 101).

```yaml
checks:
  realtime:
    type: websocket
    url: "wss://example.com/socket"   # ws:// | wss:// | http:// | https://
    # tls: skip-verify                # accept a self-signed cert (wss/https)
    # origin: "https://example.com"   # optional Origin header
    # subprotocol: "chat"             # optional Sec-WebSocket-Protocol
    # headers: { Authorization: "Bearer ${token}" }   # optional extra headers
```

It passes (health-style, `OK == true`) when the handshake completes. `ws`/`http`
connect in plaintext; `wss`/`https` use TLS (`tls: skip-verify` accepts a
self-signed certificate). The default port follows the scheme (80 / 443) unless
the URL gives one. `headers: {Host: app.example.com}` selects a virtual host
while the URL still determines the connection address and TLS hostname. Result
data carries the negotiated `subprotocol`. Probed
natively (no external library).

```yaml
checks:
  db:
    type: mysql                 # any protocol from the supported-types table above
    # Auth depends on protocol: postgres requires user; mysql/mongodb can probe without it;
    # redis/imap/pop/smtp may be anonymous; fpm/dns/amqp use no auth.
    host: 127.0.0.1             # default 127.0.0.1
    port: 3306                  # default: the protocol's port (mysql 3306, postgres 5432)
    user: monitor               # optional/required by protocol
    password: "${env:DB_PASS}"  # resolved from the environment at load (never store secrets in plaintext)
    database: ""                # optional
    tls: false                  # optional (see per-protocol values above)
    timeout: 5s                 # optional (engine.default_timeout)
```

It passes (health-style, `OK == true`) when it connects, authenticates as
`user`, and the server answers a ping. Result data exposes `protocol`, `host`,
`port` and the server `version`. A network/auth failure fails the check with the
error. In service/catalog profiles, add it as a check-only `watches:` entry; use
explicit `checks:` when a hand-written rule must share the same probe.

**Response comparisons (`expect`).** Any protocol check can assert the values
its probe returns — the server `version` or any field the protocol puts in its
result data (e.g. `answers`/`rcode` for `dns`, `stratum`/`offset_seconds` for
`ntp`, `sys_object_id` for `snmp`, `offered_ip`/`lease_seconds` for `dhcp`,
`ipp_version` for `ipp`, …). `expect` is a mapping of field → value (equality) or
field → `{op, value}` using the shared operators `== != > >= < <=` (numeric, or
string for `==`/`!=`), `contains` (substring) and `=~` (Go/RE2 regex). All
assertions must hold, **in
addition** to the probe succeeding:

```yaml
checks:
  resolver:
    type: dns
    host: 1.1.1.1
    query: example.com
    expect:
      rcode: NOERROR                 # equality (scalar)
      answers: { op: ">", value: 0 } # operator comparison
  clock:
    type: ntp
    host: pool.ntp.org
    expect:
      stratum: { op: "<=", value: 3 }
```

A referenced field the probe did not return makes the check unavailable, with a
clear message. The same comparison operators work for every registered protocol field.

**Response latency (`expect_latency`).** Any protocol check also accepts
`expect_latency: { op, value }` (milliseconds), like the `http` check — it fails
when the probe's response time does not satisfy the comparison. Result data
always carries `latency_ms`:

```yaml
checks:
  cache:
    type: redis
    password: "${env:REDIS_PASS}"
    expect_latency: { op: "<", value: 50 }   # alert when Redis answers slowly
```

**Growth bound (`max_increase` + `within`).** Any protocol check, and a
`command` check that prints JSON, can also bound how fast a numeric field rises.
`max_increase` maps a result field (for a `command`, a [JSON path](#json-paths)
into its stdout; see **JSON output** under Checks) to the largest
rise allowed inside the sliding `within` window; the check fails while the rise
since the start of the window exceeds it. A bound of `0` fails on any
rise, which turns a since-start counter into an event: the check fails for one
`within` after the counter moves, then recovers. Both keys are required
together. It is evaluated after `expect`, so one check can hold a level and a
growth bound:

```yaml
checks:
  sessions:
    type: redis
    expect:
      keys: { op: "<", value: 250000 }  # level: fail above this many keys
    max_increase: { keys: 20000 }       # growth: fail on +20000 keys…
    within: 10m                         # …inside this sliding window
  evictions:
    type: redis
    severity: error
    max_increase: { evicted_keys: 0, rejected_calls: 0, sync_full: 0 }  # any new one
    within: 15m
```

The first cycle only baselines, a falling value is not growth, and a field that
is missing or not a number makes the check unavailable. The baseline is the
stored sample nearest to `within` ago, preferring the later one on a tie: a cycle
that runs a few ms late still measures from the sample one window back instead
of losing a whole interval, the measured span stays within half an interval of
`within`, and a `within` no longer than the check's interval baselines on the
previous sample. The samples live in the check instance, so a
config reload or daemon restart re-baselines. Result data carries
`<field>_increase` (the path as written for a `command`, e.g.
`counters["MGT.child_panic"].value_increase`) and `window`. A growth bound
fails at the check's `severity:`; [`levels:`](#graded-levels-levels) does not
grade it.

A counter that resets is a blind spot. When the server restarts, its
since-start counters start again from zero, but the higher sample taken before
the restart stays the baseline until it slides out of the window: growth reads
0 meanwhile (until the new count passes the old one), so a rise during the
first `within` after a restart can go unseen. Watch the restart itself (the
service check, a crash counter such as Vinyl Cache's `MGT.child_died`) to
cover that gap.

**Version-change detection (`on_version_change`).** Set `on_version_change: true`
on a service check or host watch to alert when the server's version changes
between cycles — e.g. after a package upgrade. The tracked identity is the
protocol's reported `version` — for connection-protocol checks such as `mysql`,
`postgres`, `redis`, `ssh`, `snmp`, `rspamd`, `libvirt` or `syncthing` — or, for
protocols that only return a greeting banner (such as `smtp`, `imap`, `pop`,
`ftp`), that banner, compared without any date or APOP timestamp it carries (the
`greeting` result stays as the server sent it). Any registered connection protocol that reports a version or
banner participates; these names are examples, not the full set. The first cycle baselines silently;
a later change **fails** the check and the result data carries
`version`/`version_old`. A cycle that reports no version keeps the baseline. The baseline lives in the check instance, so it persists
while the service worker or watch is alive and resets when that worker/watch is
rebuilt, for example after a config reload. It composes with `on_change` (the
SSH/SNMP fingerprint identity) — both can be enabled at once.

```yaml
watches:
  mail-version:
    monitor: disabled
    check:
      type: smtp
      host: mail.example.com
      on_version_change: true   # alert when the SMTP banner/version changes
      expect_latency: { op: "<", value: 500 }
    then:
      notify: [ops-email]
```

More protocols are added the same way — the check type, dispatch and validation
are protocol-agnostic, so a new protocol only registers itself.

For an outbound mail host, declare one host watch per provider. The domain is
derived from the canary recipient and resolved through MX on every run; do not
hard-code a provider's current MX hostname. Two consecutive failures debounce a
single remote throttle. The safe example records state without sending a
notification after it is configured and enabled; replace `none` with an
operator-owned notifier to alert. It does not remediate because restarting the
local MTA cannot repair a remote reputation decision:

```yaml
name: mail-egress-gmail
display_name: Gmail outbound acceptance
category: messaging
monitor: disabled # Replace all three identities below before enabling.
interval: 15m
check:
  type: smtp_acceptance
  helo: mail.sender.example
  mail_from: probe@sender.example
  recipient: your-owned-canary@gmail.com
  starttls: required
  timeout: 15s
for: { cycles: 2 }
then:
  notify: [none] # Replace with an operator-owned notifier to send alerts.
```

### Clock drift (`clock`)

The `clock` check measures this host's wall-clock offset by querying one or more
remote NTP servers as a client. It does **not** require a local NTP daemon, and
the check itself never sets the system clock — checks are read-only. Correction
is a watch *action*: a clock watch may carry
[`then.makestep`](configuration.md#thenmakestep--forced-clock-correction-clock-watch),
which asks the local chronyd to step the clock, or a hook running a script you own.

```yaml
watches:
  clock-drift:
    monitor: disabled
    interval: 5m
    check:
      type: clock
      servers:
        - time.cloudflare.com
        - pool.ntp.org
      max_offset: 2s
      max_stratum: 4              # optional, default 15
      max_root_dispersion: 250ms  # optional
      timeout: 3s
    for: { cycles: 2 }
    then:
      notify: [ops-email]
      hook:
        command: [/usr/local/sbin/sermo-sync-clock.sh]
        timeout: 2m
        expect_exit: 0
```

`servers` and `max_offset` are required. The check tries the servers in order and
passes when one server answers with synchronized NTP data whose absolute
`offset_seconds` is within `max_offset`, whose `stratum` is at most
`max_stratum`, and whose `root_dispersion_ms` is within
`max_root_dispersion` when that ceiling is configured. Result data carries the
selected `server`, `port`, `offset_seconds`, `offset_abs_seconds`, `stratum`,
`leap`, `precision_seconds`, `root_delay_ms`, `root_dispersion_ms` and
`reference_id`; hooks receive the same values as `SERMO_*` environment fields.
A **failing** result additionally carries `clock_failure`, naming which rule was
broken — `offset`, `unsynchronized`, `stratum` or `root_dispersion` — so an
action can tell a drift it can correct from a source it cannot. A sample that
breaks several is never `offset`: that one means the source passed every other
rule.

A source that answers but is not synchronized — stratum 0, or a `leap` of
`unsynchronized` — always fails, whatever `max_stratum` allows: its offset is
near zero and would otherwise look like the best sample available.

To correct the drift rather than only report it, a chrony host can carry
[`then.makestep`](configuration.md#thenmakestep--forced-clock-correction-clock-watch).
ntpd and systemd-timesyncd expose no step command at all, so the shipped `ntpd`
and `systemd-timesyncd` catalog services force the correction by **restarting the
daemon** instead, through the safe operation path. That route fires on any check
failure — an unreachable NTP server included — which is why it ships with two
servers and a 15-minute window.

#### Reading a local chronyd (`source: chrony`)

`source:` selects where the sample comes from: `ntp` (the default) queries the
remote `servers` above, and `chrony` reads the local chronyd over its command
protocol. Use `chrony` on a host where chrony runs as a client — it serves no NTP
of its own to query, and its own tracking data is the authoritative answer for
how far this clock is from true time.

```yaml
watches:
  chrony-drift:
    interval: 5m
    check:
      type: clock
      source: chrony
      host: 127.0.0.1       # optional, this is the default
      port: 323             # optional, chronyd's command port
      # socket: /run/chrony/chronyd.sock   # instead of host/port
      max_offset: 100ms
      max_stratum: 4
      max_root_dispersion: 200ms
      unit: s               # graph the offset over time
      timeout: 3s
```

With `source: chrony`, `servers` is rejected (the target is the local daemon, not
a remote list) and `host`/`port`/`socket` address it instead; `max_offset` is
still required and the thresholds mean the same thing. `offset_seconds` is
chronyd's own correction to the system clock — what `chronyc tracking` prints as
"System time … of NTP time" — so it is directly comparable to the `ntp` source.

Result data adds the daemon's own diagnostics on top of the shared fields:
`synchronized`, `reference_address`, `reference_time`, `reference_age_seconds`,
`skew_ppm`, `frequency_ppm`, `residual_frequency_ppm`, `rms_offset_seconds`,
`last_offset_seconds`, `update_interval_seconds` and `sources`, `sources_online`,
`sources_offline`, `sources_unresolved`. As numbers in the result they are
graphable and reach hooks as `SERMO_*` fields. For assertions on individual
fields — a minimum source count, a skew ceiling — use the `chrony` check type
directly with `expect:`; the shipped `chronyd` catalog service does both.

Every type above is a **single-shot check** (`Check.Run → Result`) and is usable in
**both** places:

- a service's check-only `watches:` entries, or explicit `checks:`/`preflight:` referenced from rules,
- a host **watch** document (or global `watches:` entry, firing a hook) — see [configuration](configuration.md#host-watches), and
- a service's own embedded `watches:` block (hook/notification entries scoped to the service, or compact `then.action`, including the service-scoped `service`/`metric` types and the service-scoped `process_count`, which counts everything discovery attributes to the service — the init unit's control group included) — see [Service watches](configuration.md#service-watches-scoped-to-a-service).

Every check type is one of two styles — the **style** column of the type table
above is the authority, locked to the code by test. A **condition** check's
`OK == true` means there is a problem (a threshold crossed, a count exceeded),
so in rules `active: {check: x}` fires on it and as a watch the hook fires on
it. A **health** check is the opposite (`OK == true` is healthy), so as a watch
it fires the hook on **failure**; every connection-protocol check is
health-style. A target that does not answer gives neither verdict: the
observation is [unavailable](#unavailable-and-busy-observations) for rules and
guards. A watch on a health check
[fires when its endpoint fails](configuration.md#an-endpoint-that-fails); one on
a condition check runs no hook.

### Edge sensors: a `for:` window suppresses them

A few checks report an **increment** rather than a state: `oom` reads the kernel's
cumulative `oom_kill` counter and `coredump` the dumps systemd-coredump has taken
in, and both report the per-cycle delta, so a kill or a crash makes the condition
true for exactly **one** cycle and false again on the next.

A `for:` window asks the condition to hold for several consecutive cycles, and a
`within:` window with `min_matches` above 1 asks for several matching cycles. One
event can satisfy neither, so **the window silences the sensor** — the watch stays
green right through the event. A `within:` window with the default `min_matches: 1`
fires on the first increment, but adds nothing. Configure an edge sensor with no
entry window at all, so it fires on the first increment:

```yaml
name: watch-oom
interval: 30s
check: { type: oom }
clear: { duration: 1h }   # how long the alert stays up; see below
```

Without an entry window the alert would also *end* on the next cycle, one 30s flash
nobody sees. That is what `clear:` is for — it holds the firing episode open while the
condition is quiet, so an edge sensor's whole visible alert life is its clear window.
The lifecycle:

| Cycle | What happens |
|---|---|
| the kill | condition true → fires immediately → `firing` event + one notification |
| next cycles | delta back to 0; the clear window holds the alert up; no repeat actions |
| after `clear:` | `recovered` event → sensor back to `ok` |

Notifications are sent once per episode, on the rising edge; add
`then.notify_interval` if you want reminders while the alert is up. A later increment
after recovery opens a fresh episode and notifies again.

Sermo warns at startup when a watch gates an increment-only check behind a window it
cannot satisfy, naming the watch and the ceiling. It is a warning and not an error so
an upgrade is never blocked by a config that predates the check. Rate-shaped deltas
(`swap` io, `net` errors) are *not* edge sensors — they stay true while the pressure
lasts, so a window is legitimate hysteresis for them. A `count` delta, a `log`
check, a `max_increase` and a `size` with `grow_by` and no `max` hold for their own
`within` span and are only flagged when the rule window outlasts it. A `net` or
`icmp` metric that fires on a change holds for one cycle, like `oom`.

The multi-metric watches (`net`, `icmp`, `swap`) keep their `metrics:` map shape
(one hook per metric) watch-only, but their **single-metric form** — an explicit
`metric:` field producing one result, e.g. `{type: net, interface: ppp0, metric:
state, expect: up, reports: health}` or `{type: icmp, host: 1.1.1.1, metric:
state, expect: up, reports: health}` —
works as a service check-only watch or explicit `checks:` entry (used by the
`pppd` catalog daemon to watch its uplink). The multi-target watches (`file`, `process`, one
event/hook per changed path or matching pid) stay watch-only.
`metric`/`process` checks and implicit `service` checks need per-service context (backend status, a
metric sampler, process discovery) and so are not available as standalone
watches.

### Default route (`route`)

The `route` check verifies the kernel has an **up default route** — read
natively through netlink from the IPv4 (the default) or IPv6 (`family: ipv6`)
routing tables. A route or multipath hop the kernel flags `linkdown` (the
interface is up but has no carrier) or `dead` does not count. With
`interface`, a default route must egress through that interface. It is a
health check (OK means the route is there); as a watch it fires when the route
disappears or its link goes down.

It closes the uplink gap the link and ping layers leave: after a failed PPP
renegotiation the interface can stay `up` with the default route gone, and a
ping bound to the interface cannot tell "no route" from "provider down". The
`pppd` catalog service layers all three (`net` state, `route`, `icmp`).

```yaml
checks:
  route:
    type: route          # IPv4 by default; family: ipv6 for the v6 table
    interface: ppp0      # optional: the default route must leave through ppp0
```

The result reports the matched egress interface and gateway (when the route
has one — point-to-point links have none) in its data, and `value` carries the
number of matching default routes.

### Firewall rules (`firewall_rules`)

The `firewall_rules` check verifies that nftables or iptables rules are loaded.
It is health-style: a service or watch fails when the rule count is below
`min_rules` (default `1`). `backend: auto` tries nftables first (read via
netlink, no `nft` binary required) and falls back to iptables/ip6tables. The
nftables walk honors the check's timeout and cancellation: it closes pending
netlink I/O and stops before returning, without leaving a background recount
running into later cycles. A cancelled walk never publishes a partial count.
A zero is published only when every backend and family it sums was read: a
family whose tool is not installed counts as empty, but any other failure
(a netlink error, `iptables-save` failing while `ip6tables-save` answers
empty) makes the check unavailable instead of reporting a firewall with no
rules. On a legacy-only kernel without nf_tables, set `backend: iptables`.

```yaml
checks:
  service: { type: service, expect: active }
  firewall:
    type: firewall_rules
    backend: auto        # auto | nftables | iptables
    min_rules: 1
    requires: [service]  # useful for oneshot firewall loaders
```

As a watch, it fires the hook when the firewall rules disappear. Hook extras:
`SERMO_BACKEND`, `SERMO_RULES`, `SERMO_MIN_RULES`.

### Failed init units (`failed_units`)

The `failed_units` check counts the init units the host reports as failed and
names them. It exists because service monitoring only covers *configured*
services: a site-local unit with no catalog profile — a nightly backup job, say —
is otherwise invisible, and so is a failed `.mount` or `.timer`. The listing is
therefore not restricted to `.service`.

```yaml
watches:
  watch-failed-units:
    category: system
    interval: 1m
    check:
      type: failed_units
      backend: systemd     # optional: auto (default) | systemd | openrc
      count: { op: ">", value: 0 }   # optional; this is the default
```

`backend: auto` detects the init system on every cycle, so a generated
configuration names the host's real backend instead. On systemd the units come
from `systemctl list-units --state=failed`; on OpenRC from the `crashed` and
`unsupervised` (their `supervise-daemon` died) services in `rc-status --all`.

The check is condition-style and has **no remediation action**: restarting an
arbitrary unit Sermo knows nothing about is not a safe action, so a failed unit
is reported and left alone. Data keys are `backend`, `count` and `units` (the
joined unit names), and the dashboard shows all three.

A `systemd-coredump@…` instance is not counted. It is the handler of one crash,
and when that dump times out or is killed it stays failed until
`systemctl reset-failed`, which would turn one crash into an alert that never
clears. The crash itself is what a
[`coredump`](configuration.md#coredump--process-core-dumps) watch reports.

### An unreachable ceiling is not a ceiling

`fds`, `pids` and `conntrack` measure a count against a kernel ceiling. Two
kernels give them nothing to measure against: one that reports no ceiling, and
one that reports an unreachable one — `fs.file-max` reads `9223372036854775807`
on a host that lifts the cap, and 879116 descriptors of that is `0.0%`.

Neither is a denominator, so neither produces a percentage. The check publishes
its count and says why the rest is missing — `fds 879116 allocated (no kernel
limit)`, or `(limit unknown)` — and omits `used_pct`, `free` and the ceiling
itself rather than reporting them as zero. The count is what its scalar carries,
the panel shows it as a value instead of a gauge, and no flat `0%` series is
recorded.

A ceiling also has to be the one that binds. `pids` counts threads, and both
`kernel.pid_max` and `kernel.threads-max` cap them; it measures against the
smaller. Dividing by `pid_max` alone reports whichever is looser — on a host with
`pid_max` 4194304 and `threads-max` 1027204 that understates utilisation fourfold,
so a table a quarter full reads as one-sixteenth full.

The consequence is worth stating plainly: **a `used_pct` threshold cannot fire on
such a host**. It never could — it just used to look green rather than say so. To
watch descriptors there, write the threshold against the count:

```yaml
watches:
  watch-fds:
    check:
      type: fds
      allocated: { op: ">", value: 2000000 }   # a count, not a share of nothing
```

### inotify limits (`inotify`)

The `inotify` check reports the two per-user kernel limits,
`fs.inotify.max_user_instances` and `fs.inotify.max_user_watches`, for the user
closest to each of them.

It exists because no other check can see this exhaustion. `fds` compares
system-wide allocated descriptors against `fs.file-max`, which is effectively
unlimited on a modern kernel, so a host whose uid 0 held all `1024` inotify
instances — every new login failing to start a user manager, every new session bus
failing to initialise inotify, `systemctl is-system-running` reporting `degraded`
— showed nothing at all in `fds`. It no longer reports that as `0.0%`; see
[An unreachable ceiling is not a ceiling](#an-unreachable-ceiling-is-not-a-ceiling).

```yaml
watches:
  watch-inotify:
    category: system
    interval: 1m
    check:
      type: inotify
      used_pct: { op: ">=", value: "80%" }   # the worse of both limits
      # instances_used_pct / instances_free / instances
      # watches_used_pct   / watches_free   / watches
    for: { cycles: 3 }
```

**`used_pct` is the worse of the two utilisations**, and it is the field the
generated watch uses. Level predicates are ANDed, so a check carrying both
`instances_used_pct` and `watches_used_pct` would have stayed silent on the host
above: `100%` of the instance limit and `0.7%` of the watch limit. The prefixed
fields are there for an operator who knows which limit they care about — a build
host that legitimately holds many watches can threshold `instances_used_pct`
alone.

Both limits are charged per user, so the check reports the **worst single user**
per limit, and the two can be different users: root leaking instances while a
desktop user holds every watch. An aggregate would report `120%` while nobody is
anywhere near being denied an `inotify_init`.

Counting instances costs one `readlink` per open descriptor. Counting watches is
gated on a `watches`/`used_pct` predicate being present, in the check or in one of
its `levels:`, and then costs one streamed `fdinfo` read per descriptor already
known to be an inotify one — so it is proportional to inotify descriptors, not to
all descriptors. Data keys are
`instances`, `instances_max`, `instances_uid`, `watches`, `watches_max`,
`watches_uid`, `dimension` (which limit is binding), `users`, `holders` (the
process names holding the instances, which is usually the whole diagnosis) and
`unreadable`.

The check needs root: `/proc/<pid>/fd` is owner-only, so an unprivileged run
counts only its own processes. Rather than report a reassuring `ok` from a partial
walk, it reports how many fd tables were unreadable and marks the sample a lower
bound.

The instance count is an **upper bound**: it counts inotify descriptors, and a
descriptor inherited across `fork` without `exec`, or duplicated with `dup`,
refers to an instance the kernel charged once, to the user that created it.
procfs cannot tell those copies from separate instances, and guessing would
risk a false `ok`, so a process tree that shares one instance reads high;
`holders` names the processes to inspect.

### USB device (`usb`)

The `usb` check verifies that a USB device the host depends on is connected: a
backup disk, a UPS, a modem, a licence dongle. It is a health check (OK means
the device is there); as a watch it fires while the device is unplugged, and
under a service's `checks:` it fails that service's health the same way.

```yaml
watches:
  usb-backup-disk:
    category: system
    interval: 1m
    for: { cycles: 10 }           # ride out the minutes a disk swap takes
    check:
      type: usb
      device: "0480:a00c"                # vendor:product, as lsusb prints it
      serial_number: "20231012004242F"   # optional: this unit and no other
    then: { notify: [ops-email] }
```

Give `device`, `serial_number` or both. The device is selected by what it is,
never by the port or the kernel name it happens to get, both of which change
with the socket it is plugged into. Without `serial_number`, any unit of that
model satisfies the check, which is what a rotated set of backup disks needs.
Quote both values: an unquoted run of digits is a YAML number and loses its
leading zeros.

The devices are read from `/sys/bus/usb/devices`, so `lsusb` does not have to
be installed. Hubs, the root hub of each controller included, are never
candidates. To see what a host has connected:

```sh
grep -H . /sys/bus/usb/devices/*/{idVendor,idProduct,product,serial} 2>/dev/null
```

Data keys are `device`, `model`, `serial_number` and `bus_port` (where the
matched device is plugged in, e.g. `3-2`), `count` (devices connected, hubs
excluded) and `value` (how many match). When none matches, `connected` lists
what is plugged in instead, so the alert already says whether another unit is
there or nothing is. A hook receives them as `SERMO_DEVICE`, `SERMO_MODEL`,
`SERMO_SERIAL_NUMBER`, `SERMO_BUS_PORT`, `SERMO_COUNT` and `SERMO_CONNECTED`.

A host that exposes no USB bus makes the check *unavailable* rather than
failing: there is nothing there to be unplugged.

The check answers whether the device is there, not whether what was mounted
from it survived a swap: a disk unplugged while mounted leaves a
[stale mount](#stale-mounts-stale_mounts) behind, which has its own check.

### Stale mounts (`stale_mounts`)

A disk pulled while it is mounted — a USB backup drive unplugged, a hot-swap
bay opened — leaves its filesystem in the mount table. `statfs`
keeps answering from what the kernel holds in memory, so a space check reads it
as healthy, while every read and write fails with an I/O error and the next disk
plugged in gets another name. The `stale_mounts` check finds those mounts on
the whole host and names them:

```yaml
watches:
  stale-mounts:
    category: storage
    interval: 1m
    check:
      type: stale_mounts
      count: { op: ">", value: 0 }   # optional; this is the default
    then: { notify: [ops-email] }
```

A mount is stale when the block device it sits on — the `major:minor` of
`/proc/self/mountinfo` — has no entry left under `/sys/dev/block`, or has one
sized `0`. Only the mount table and sysfs are read, never the mount point: the
check does not trigger an automount, does not keep one from expiring and cannot
hang on a dead filesystem, so one watch covers every mount without naming a
path. Only a filesystem mounted from a device node under `/dev` is judged.
Those the kernel numbers under major `0` are not, because no single block
device stands for them: network filesystems, `tmpfs`, `btrfs`, ZFS and
overlays.

The verdict is about the device the filesystem is mounted from, not about what
lies beneath it. A filesystem on LVM, LUKS, multipath or an md array is mounted
from the mapped device, which stays when a disk under it goes, so it is not
reported; neither is a partition of a disk that stopped answering but kept its
place on the bus. Those are for [`lvm`, `raid`](configuration.md#host-watches)
and [`smart`](#missing-devices) watches. A host where the check cannot judge at
all — no device numbers in the mount table, or no `/sys/dev/block` — makes it
*unavailable* rather than passing.

The check is condition-style and has **no remediation action**: it sees every
mount of the host, and which of them may be detached is a decision for one
path. A [`storage`](configuration.md#mount-conditions) watch
on that path reports the same condition as `mount_failure: stale` when the
stale filesystem is the one the path reaches (a replacement disk mounted over
it is not), and its
[`then.remount`](configuration.md#thenremount--repair-a-hung-stale-or-missing-mount-storage-watch)
detaches the dead filesystem and mounts the path again. Data keys are `count`
and `mounts` (each as `mount point (fstype on device)`), and the dashboard shows
both.

To require that the disk is plugged in at all, pair it with a
[`usb`](#usb-device-usb) watch.

### Seated sessions (`seated_sessions`)

A session on a local seat (a console or graphical login) holds device
descriptors, DRM and input, that systemd-logind may release when it stops; an
SSH or background session has no seat. The `seated_sessions` check names the
seated sessions, so a guard can hold a logind stop or restart:

```yaml
watches:
  seated-sessions:
    check:
      type: seated_sessions
      reports: state                 # a guard sensor, not service health
      optional: true
      count: { op: ">", value: 0 }   # optional; this is the default
      class: user                    # optional; a class or a list, every class when absent
```

`class` keeps only the sessions of those logind classes. `class: user` counts
the people logged in on a seat (a graphical session or a console login) and
leaves out a display manager's own greeter, which is a seated session of class
`greeter` for as long as the login screen is up. A seated record that names no
class still counts.

It reads logind's own session records under `/run/systemd/sessions`, where
logind writes a `SEAT=` line only for a seated session, instead of calling
login1 over D-Bus: the records stay readable when logind has lost the system
bus, which is when it needs a restart. The `.ref` FIFO logind keeps beside each
record is skipped, and every record is opened without blocking. An unreadable
directory or record, or one that is not a regular file, makes the check
*unavailable*, so a guard denies instead of calling the host seatless.

The check is condition-style and has **no remediation action**. Data keys are
`count` and `sessions` (each as `id (user on seat)`), and the dashboard shows
both. The
[`systemd-logind`](services.md#login-sessions-and-registered-machines) profile
uses it to guard its own stop and restart, and the `gdm` profile, with
`class: user`, to keep a restart from ending a graphical session.

### Users without linger (`users_without_linger`)

A restarted systemd-logind may not restore the sessions it tracked. It then
collects every user it knows that has no session left and no linger file, and
stops that user's manager (`user@UID.service`) with everything under it: user
services, and the panes of a `tmux` started from SSH. The
`users_without_linger` check names the users at risk, so a guard can hold the
restart:

```yaml
watches:
  users-without-linger:
    check:
      type: users_without_linger
      reports: state                 # a guard sensor, not service health
      optional: true
      count: { op: ">", value: 0 }   # optional; this is the default
```

The users come from logind's own records under `/run/systemd/users` (one file
per UID, read for its `NAME=`), the set logind would collect, and each name is
looked up in `/var/lib/systemd/linger` the way logind does it: any entry counts,
following symlinks. Create `/var/lib/systemd/linger/<user>` to protect a user.
`loginctl enable-linger` does the same but needs logind on the bus, which a
logind in need of a restart may have lost. A record with no `NAME=`, one that is
not a regular file, an unreadable directory or a name that is not a plain file
name makes the check *unavailable*, so a guard denies instead of reading an
unknown user as lingering.

The check is condition-style and has **no remediation action**. Data keys are
`count` and `users` (the joined names), and the dashboard shows both. The
[`systemd-logind`](services.md#login-sessions-and-registered-machines) profile
uses it to guard its own restart.

### Disk throughput (`hdparm`)

The `hdparm` check times a disk's read throughput and alerts when it crosses a
threshold — useful to catch a **gradually degrading** drive. It runs `hdparm` on
`device` and exposes two MB/s values: **`read`** (buffered disk reads, `hdparm -t`
— the real device speed) and **`cached`** (cached reads, `hdparm -T` — memory/cache
throughput). Predicates are `{op, value}` in **MB/s**; at least one of `read`/
`cached` is required, and **only the timings a predicate needs are run** (a
`cached`-only check skips the slow buffered pass).

```yaml
watches:
  disk-speed:
    interval: 24h                       # hdparm -t reads ~3s and adds I/O — run rarely
    check:
      type: hdparm
      device: /dev/sda
      timeout: 30s                      # give the benchmark room
      read:   { op: "<", value: 100 }   # alert when buffered reads drop below 100 MB/s
      # cached: { op: "<", value: 3000 }  # ANDed with read: use a watch of its own
    then:
      notify: [ops-email]
```

`hdparm` is **condition-style**: a predicate expresses the *alerting* condition
(e.g. `read < 100`), so the watch hook/notify fires when it holds.
**`hdparm` needs root** (raw device access); without it the
check fails with hdparm's error. A run that exits non-zero, or that lacks a
timing a predicate asks for (a disk that fell off its bus still answers `-T`
from cache before `-t` fails), is an unavailable observation, never a sample
judged on the half that came back. Because `-t` reads from the platter for a few
seconds and adds real I/O load, schedule it on a **long `interval`** (e.g. `24h`)
with a generous `timeout`. The measured `read`/`cached` are placed in the result
data (and the `SERMO_READ`/`SERMO_CACHED` hook variables), and are **recorded as a
time series and graphed** in the service detail (web UI) so you can spot **gradual
degradation** of a drive over time. (This per-check named-metric graphing is
generic: any check that publishes numeric `Result.Data` fields can opt in.)

A disk that has **spun down** cannot be benchmarked. `hdparm -t` wakes it, the
spin-up eats the whole timing window, and the drive reports a single block in
several seconds — a fraction of a MB/s, which hdparm prints as `kB/sec` instead
of `MB/sec`. Sermo reads both spellings and always records MB/s, so that sample
is a real, very low `read` and will cross a `read <` threshold. Point a
throughput watch at disks that stay awake, or grade it `severity: warning` (see
[Severity](#severity-severity)) so the drive's own power management reads amber
rather than red.

### Missing devices

`smart`, `hdparm` and `diskio` publish the transport their device sits on —
`sata`, `usb`, `nvme`, `scsi`, `virtio`, `mmc` or `virtual` — read from the sysfs
path the kernel links the device to. It explains behaviour the numbers alone do
not: a USB disk parks itself, so it answers a throughput benchmark with its own
spin-up rather than with its media speed.

`smart`, `hdparm` and `diskio` address a block device by name, and a disk that
dies rarely disappears: it keeps its `/dev` node and its `/proc/diskstats` row
and simply stops answering. Left alone, each check reads that as good news —
`smartctl` returns a report with no verdict, `hdparm` an unreadable timing,
`diskio` a window with no I/O — so a dead drive would show as healthy.

All three therefore classify the device before they classify the reading. When
`smartctl` reports it could not open or identify the drive, or sysfs no longer
sizes the device (`/sys/class/block/<device>/size` gone or `0`), the check
publishes **`missing`**: an *unavailable* observation, never a passing one. The
dashboard shows `missing` as the watch state and health, and the row reads as a
failure. `diskio` consults sysfs only for a window that moved nothing at all, so
a disk carrying traffic never pays for the lookup. The row is not left otherwise
blank: see [What a device that stopped answering still
reports](#what-a-device-that-stopped-answering-still-reports).

A `missing` device is unavailable, not firing, so — like every unavailable
observation — it never triggers automatic actions. It is reported through the
watch's `error` event and the dashboard.

### What a device that stopped answering still reports

An unavailable sample is the moment an operator most needs to know *which* disk
this is, so `smart`, `hdparm` and `diskio` do not fall back to the word
`missing` alone.

**Identity** comes from sysfs, which keeps publishing what the kernel learned
from the drive's last successful identification long after the drive stops
answering: `model`, `serial_number`, `firmware`, `wwn` (the World Wide Name, as
`/dev/disk/by-id` spells it) and `rotation_rate`, the medium the drive uses.
`capacity_bytes` is the exception — sysfs sizes a dead device at 0 — so it is
reported only while the device is still sized. A
`smart` sample that *did* reach the drive uses smartctl's own richer answer
instead, which is where a full serial number comes from: sysfs truncates a SATA
model to 16 characters and publishes no serial for it at all.

**Last known readings** come from the check's own memory of the newest sample
the device answered: `last_health` and one `last_<field>` per reading, dated by
`last_seen_seconds`. They are deliberately published under their own keys and
labelled `(last)` in the dashboard, never under the live key, because the
recorder graphs every numeric a result carries — republishing a dead drive's
final temperature as `temperature` would draw a flat line at it forever.

That memory belongs to the running check, so it is empty after a daemon restart:
Sermo reports only samples it actually took. Identity survives a restart because
the kernel, not Sermo, is the one remembering it.

**A network interface is the exception that proves the rule.** Unlike a disk,
which keeps its `/dev` node and its sysfs identity after it goes quiet, an
interface that is removed or renamed takes its whole `/sys/class/net` directory
with it, so there is nothing left to read. A `net` check therefore remembers the
identity it last observed and reports that: `mac`, `driver`, `bus` (the device's
address in its bus tree, which is what distinguishes one port of a multi-port
card), `mtu`, `duplex` and — for a virtual interface, which has no driver to
name — `kind`, the `bridge`/`vlan`/`bond`/`veth` the kernel calls it. A live
sample carries the same rows plus `carrier_changes`, the kernel's count of every
link transition since the interface appeared: a link that is up now but has
flapped two hundred times is not the same situation as one that has been up since
boot, and a check sampling once a cycle cannot see the flaps between its own
samples.

### Hardware sensors

Physical-health checks are **condition-style**: predicates are alerting
conditions. `storcli`, `ssacli` and `lvm` are the exception: they are health
checks, `ok` when the hardware is healthy. Numeric values are **recorded over
time and graphed** in the service detail so gradual degradation is visible.

- **`sensors`** — lm-sensors-style **hwmon** inputs (no external tool; reads
  `/sys/class/hwmon`). Aggregates: `temp` (the hottest matching temperature, °C),
  `fan` (the slowest matching fan, RPM — catches a stalled fan) and `voltage` (the
  lowest matching rail, V). At least one predicate is required. Each predicate is
  its own alarm, as in `smart`: any one that holds fires the check, and the
  message names it (`temp 99 > 85`). Optional `chip` and `label` substrings
  narrow which inputs count, for every kind: a predicate whose kind has no
  matching input (`fan` under `chip: coretemp`, which exposes no fans) never
  holds and leaves the others in force. When no predicate has a reading, the
  result is unavailable. An input that measures nothing is
  left out: a channel its driver disabled (`_enable` 0) or flags faulty (`_fault`
  1), and a temperature outside -55..125 °C — the saturated 127 or -128 °C an
  unused probe input (a board's AUXTIN) reports.

  ```yaml
  checks:
    board-sensors:
      type: sensors
      temp: { op: ">", value: 85 }   # alert when the hottest input exceeds 85 °C
      fan: { op: "<", value: 400 }   # or when the slowest fan stalls
    cpu-temp:
      type: sensors
      chip: coretemp                 # optional: only this chip (it has no fans)
      temp: { op: ">", value: 85 }
  ```

- **`smart`** — a drive's **SMART** health via
  `smartctl -i -H -A -c -l selftest -j` (needs smartmontools and root). With no
  predicate it alerts when the overall SMART verdict is **FAILED**; predicates
  add `temperature` (°C), `reallocated` (sector count, an HDD failure sign; the
  grown defect list on a SAS drive),
  `pending_sectors` (sectors the drive could not read and has not managed to
  reallocate), `offline_uncorrectable` (the raw count from ATA attribute 198
  when smartctl names it `Offline_Uncorrectable`). An offline scan can report
  errors even when the pending count is zero. Keep the two counts separate
  because the same sector can appear in both. Other predicates are `crc_errors`
  (corrupted transfers on the link itself, which blames the cable or the
  backplane rather than the media), `media_errors` (the NVMe counterpart of
  `reallocated`: NVMe drives publish no attribute table), `wear` (SSD/NVMe
  percentage used) and `power_on_hours`. Complements `hdparm` (throughput) with
  failure prediction. The drive's **FAILED** verdict and every configured
  predicate are independent alert conditions: any one is enough. They are not
  graded alike: a predicate holding under a **PASSED** (or unknown) verdict is
  a `warning` — amber, out of aggregate health and the SLA, notified as
  `[sermo][warning]` — while the **FAILED** verdict and an unreadable drive are
  `error`, unless the check declares `severity:` (see
  [Severity](#severity-severity)). The `health` reading keeps saying `PASSED`
  beside the amber row, which is exactly the situation it describes. A missing
  transport-specific field never suppresses another field, so an ATA drive can
  alert on `pending_sectors` while omitting NVMe-only `media_errors`. A report
  with neither a verdict nor a reading for any configured predicate (the drive
  failed the SMART read, or a virtual disk or USB bridge has no SMART) makes the
  result unavailable, with the reason `smartctl` gave.

  Every sample also carries what the drive **is** — `model`, `serial_number`,
  `firmware`, `wwn`, `capacity_bytes` and `rotation_rate` — plus `power_cycles`
  and `self_test`, the drive's own verdict on the last self-test it ran and the
  lifetime hour it ran at. Those name the disk an operator has to pull out of a
  bay, which a device node does not. `rotation_rate` is the drive's own figure
  (`7200 rpm`, or `SSD` for flash); an NVMe drive reports none, so the kernel's
  coarser answer (`rotational` or `SSD`) stands in. It is what makes the rest of
  the readings mean something: `wear` is the number that matters on flash,
  `reallocated` on platters. A drive `smartctl` cannot open or identify is reported
  **missing** and unavailable — see [Missing devices](#missing-devices).

  ```yaml
  checks:
    sata-health:
      type: smart
      device: /dev/sda
      interval: 1h
      reallocated: { op: ">", value: 0 }       # any reallocated sector
      pending_sectors: { op: ">", value: 0 }   # unreadable sectors awaiting reallocation
      offline_uncorrectable: { op: ">", value: 0 }  # ATA offline scan errors
      crc_errors: { op: ">", value: 0 }        # link errors: suspect the cable
    nvme-health:
      type: smart
      device: /dev/nvme0
      interval: 1h
      media_errors: { op: ">", value: 0 }      # data the drive could not read back
      wear: { op: ">", value: 90 }             # nearly worn out
  ```

- **`storcli` / `ssacli`** — read-only hardware-RAID health. These are host
  watches, not service-process checks: the utilities do not run as daemons and
  the controller hardware belongs to the host. `binary` must be an absolute
  executable path. StorCLI reads controller/enclosure, physical-drive and
  virtual-drive JSON reports; SSA CLI reads `ctrl all show config detail`.
  Sermo alerts on unhealthy controllers, arrays/volumes, drives, enclosures,
  cache or battery/capacitor protection; preserved offline cache, safe mode,
  shutdown requirements; unrecoverable media, memory, other or predictive
  errors; SMART alerts/wearout; inconsistent or inaccessible volumes; and
  incomplete parity/rebuild work. The findings are graded: a **state** finding
  (any of those components not OK, memory errors, a drive's SMART alert or
  wearout, unfinished parity or rebuild work) is an `error`, while a **counter**
  finding on members whose state is still OK — media, other or predictive error
  counts, a volume reporting unrecoverable media errors, the `temperature`
  predicate — is a `warning` unless the check declares `severity:`. The
  `health` reading says `ok`, `warning` or `error` accordingly, `raid_issues`
  lists every finding and `raid_advisories` the counter subset. Each controller, cache, virtual volume and
  physical drive is exposed as its own reading. Controller readings include
  model, firmware and on-board RAM/cache; volume readings include RAID level,
  capacity, Linux device, cache policy and active operation; drive readings
  include bay, state, capacity, media/interface, model, serial, firmware,
  temperature, error counters and the controller's physical-drive SMART
  verdict. Rebuild/reconstruct progress is attached to the affected volume or
  drive and also exposed as `raid_progress_pct`. `temperature` optionally alerts on the
  hottest controller, cache-protection module or drive; a report with no
  temperature at all publishes no `temperature` reading (the message says
  `max_temperature=unknown`) and the predicate does not hold. Counts, reasons and the
  maximum temperature are exposed as readings, and temperature/error/progress
  history is graphed. Do not add a `smart` watch for an OS device that is one of
  these virtual volumes: smartctl sees the logical volume, while this controller
  watch is the source of truth for the member drives.

  ```yaml
  checks:
    controller:
      type: storcli                 # use ssacli for HPE Smart Array
      binary: /usr/bin/storcli64
      timeout: 2m
      temperature: { op: ">", value: 70 }
  ```

  Sermo never invokes configuration, rebuild, patrol-read or write commands.
  Fleet generation creates a watch only after the installed utility answers a
  read-only controller query, so a vendor CLI package with no matching
  controller does not create a permanently unavailable watch.

- **`raid`** — Linux **md software-RAID** from `/proc/mdstat` and read-only
  `/sys/block/md*/md` data (native). With no predicate it alerts when any
  array is **degraded**; an `inactive` array (listed but not started, so its
  data is unavailable) counts as degraded and reads `inactive`, except an IMSM
  or DDF container, which is always inactive and leaves its health to the
  volumes inside it. A `broken` raid0 or linear array (it lost a member) also
  counts as degraded. Predicates add
  `degraded`, `recovering` and `arrays` counts. `array: md0` scopes the check to one array. With `sysfs_changes: true`,
  Sermo tracks `mismatch_cnt` and each member's `state`, `errors` and
  `bad_blocks` between cycles. A host with no md
  arrays does not alert by default, but a named `array` that is absent does
  (`array not found`), and so does an `arrays` predicate that 0 satisfies.

  ```yaml
  checks:
    raid: { type: raid }                   # alert if any md array is degraded
  ```

  A RAID host watch can filter its `then.notify` targets to lifecycle transitions
  with `then.notify_on`: `on_degraded`, `on_recovering`, `on_good` (repair
  complete) and `on_array_change`. These notifications receive `SERMO_RAID_EVENT`,
  `SERMO_RAID_ARRAY`, operation/progress and, for sysfs changes, member, field,
  old and new values; notifier templates can use those fields to render a
  different message.

  A host watch can additionally opt into manual reconstruction pause/resume
  with `raid_control: { pause_resume: true }`; see
  [Manual RAID reconstruction control](configuration.md#manual-raid-reconstruction-control).

- **`lvm`** — Linux LVM health and capacity from read-only `lvs` JSON. It is a
  health check: `ok` means the selected VG/LV is usable and its configured
  limits are respected. A breached `free_pct` threshold alone reports `warning` by
  default, even at 0 %: VG allocation headroom is not filesystem free space.
  `error` covers an absent, partial or suspended LV, a snapshot that overflowed
  or failed to merge, a reported LV health fault, or a configured thin-pool
  capacity threshold. A RAID1 leg marked `writemostly` is not a fault. Explicit
  `severity:` overrides the default grade without changing the raw check verdict.
  Select a target
  with `volume_group` and optional `logical_volume`; `free_pct`, `thin_data_pct`
  and `thin_metadata_pct` are ordinary numeric predicates, and breaching any one
  of them is enough: a pool with full metadata fails while its data still fits. Without
  `logical_volume` the watch covers every LV of the group, hidden ones
  included: any faulty LV or any thin pool over its threshold fails it,
  `lvm_reasons` names each faulty LV (`data:partial`), and the thin-pool
  readings report the fullest pool. Result readings
  include `health`, `volume_group`, `logical_volume`, `lvm_reasons`,
  `vg_free_bytes`, `vg_size_bytes`, `vg_used_bytes` and the configured
  percentage fields. `lvs` runs with `LC_ALL=C`, so its percentages parse the
  same on every host locale. When `lvs` exits non-zero and the target is not in
  its report (a locked or unreadable volume group), the result is unavailable
  with the first line of its stderr, not `absent`; rows it did print for the
  target are still judged when another group fails. A watch without
  `volume_group` covers every group, so when `lvs` exits non-zero it reports the
  faults found in the rows it got, and is unavailable if there are none.

  ```yaml
  watches:
    lvm-vg0-root:
      check:
        type: lvm
        volume_group: vg0
        logical_volume: root
        thin_data_pct: { op: ">=", value: "80%" }
      then:
        notify: [ops]
        notify_on: [on_change]
  ```

  `on_change` is LVM-only and sends one notification when the effective health
  changes between `ok`, `warning` and `error`, including an advisory escalating
  to a volume fault; it does not notify repeatedly while the same state persists. Templates receive VG/LV, current and previous states, current
  reasons and recovered reasons. Panic mode suppresses that delivery and records
  the state transition as a `panic-suppressed` event.

- **`edac`** — **ECC memory errors** from the kernel EDAC subsystem (native,
  `/sys/devices/system/edac`). `ce` is the cumulative correctable count and `ue`
  the uncorrectable count; with no predicate it alerts on `ue > 0`. Predicates
  replace that default and AND together, so `ue` and `ce` belong in separate
  checks: in one, an uncorrectable error stays silent until correctable errors
  cross their threshold too. The check is unavailable when the platform exposes
  no EDAC controllers (so you notice ECC isn't reported).

  ```yaml
  checks:
    ecc:
      type: edac                           # alerts on any uncorrectable error
    ecc-correctable:
      type: edac
      ce: { op: ">", value: 100 }          # many correctable errors: a failing DIMM
      severity: warning
  ```

### Count

Numeric resource and counter predicates (`{op, value}`) require finite values;
`NaN` and infinities are rejected during configuration validation as well as
check construction. Percentage predicates remain bounded to 0–100, and byte
predicates require an explicit size suffix.

A `count` check tallies the entries in a directory and either compares the total
to a threshold, or alerts when the total grows by a `delta` within a time
window. It is **condition-style** (`OK == true` means the comparison holds), so
in rules `active: {check: …}` fires when the comparison holds and
`failed: {check: …}` fires when it does not.

```yaml
checks:
  spool-backlog:
    type: count
    path: /var/spool/myapp        # required: directory to scan
    of: file                      # any (default) | file | dir | symlink
    name: "*.msg"                 # optional: only entries whose name matches
    recursive: false              # optional, default false
    include_hidden: false         # optional, default false for recursive scans
    count: { op: ">", value: 1000 } # >=, >, <=, <, ==, != and a numeric threshold
```

```yaml
checks:
  spool-growth:
    type: count
    path: /var/spool/myapp
    of: file
    delta: { op: ">", value: 200 } # alert if the count grows by >200…
    within: 2m                     # …within this sliding window
```

- **`of`** selects which entries are counted. Entries are classified by their own
  type without following symlinks, so a symlink counts as `symlink` (never as the
  file or directory it points to); `any` counts every entry.
- **`name`** keeps only the entries whose file name matches a shell pattern
  (`*`, `?`, `[a-z]`), as `find -name` does; it never matches a path. A mail
  spool that stores two files per message is counted by one of them: the `exim`
  catalog service reads its queue depth as `name: "*-H"` under the spool's
  `input` directory, without running `exim -bpc`.
- **`recursive: true`** descends the whole subtree (the directory itself is never
  counted); unreadable subdirectories are skipped. Hidden descendants (names starting
  with `.`) and their subtrees are skipped by default; set `include_hidden: true` to
  count them. Default counts only the immediate entries. A `path` that is a symlink
  is read through its target in both modes; symlinks found inside are not followed.
- A missing or unreadable `path` makes the check unavailable. The observed total is
  exposed in the check's result data as `count`.
- The threshold is the `count: {op, value}` predicate, the `{op, value}` form
  the other checks use; a top-level `op`/`value` is rejected.
- **`delta` + `within`** is stateful. Each cycle samples the count and compares
  it against the sample nearest to `within` ago, as the growth bound does (see
  **Growth bound** under the connection-protocol checks). With a `within` no
  longer than the check's interval the previous sample is the baseline, so
  growth is measured cycle to cycle instead of reading `+0` forever; the message
  shows the real span. The first cycle only
  baselines (no alert), and only
  increases can trip the check; steady or shrinking directories pass. Result data
  carries `count`, `baseline_count`, `growth_count`, `window` and `value` (the
  growth). Use either `count` or `delta`/`within`, not both.

### Log matches (`log`)

A `log` check follows a log file like `tail -f` and counts the lines appended
within a sliding window that match a regular expression. It is
**condition-style** (`OK == true` means the comparison holds), so a watch with
`count: { op: ">", value: 3 }` fires its `then:` when more than three matching
lines arrived within `within`, and releases once the window has slid past them.
It exists for the failure a service reports only in its own log: a consumer
whose telemetry exporter times out on every message
(`cURL error 28: Connection timed out`) keeps its init unit `active` and its
process alive while it crawls.

```yaml
checks:
  otlp-export-timeouts:
    type: log
    path: /var/www/app/current/var/log/symfony-messenger_*_err.log  # absolute; a glob sums its files
    regex: 'cURL error 28: (Connection|Operation) timed out'          # Go/RE2, matched per line
    count: { op: ">", value: 3 }                                       # matching lines within the window
    within: 5m
    optional: true
```

- **`path`** must be absolute and point to regular files. FIFOs, sockets,
  directories and devices are rejected, including through symlinks; opening a
  FIFO does not wait for a writer. A glob (`*`, `?`, `[`) matches files whose
  matches are summed; the result data reports `files`. A malformed pattern is
  a validation error, and the directory before the first wildcard must exist. Prefer a glob for active logs. A rename within the glob preserves the cursor.
- **The first cycle only baselines** at the end of every file: lines already
  there are history, not news. From then on each cycle reads what each file
  gained. A trailing partial line waits for its newline. A log that did not
  exist in the first cycle is read from its first line once it is created,
  provided its directory was there.
- **A missing line is a finding only after a whole `within`.** A check that
  fires when no line matches, such as a heartbeat with
  `count: { op: "<", value: 1 }`, reads `skipped` until it has followed the log
  for that long, and starts again after a reload or a restart. A guard cannot
  read a `log` check, since an operation runs its checks anew.
- **`within` counts observation time**, not timestamps embedded in log text.
  Each batch stays in the window from the cycle that read its complete lines.
  New matches still count after a pause longer than the window, or when the
  check interval exceeds it; matches from older observations expire normally.
- **Rotation** is handled by identity and size: a new inode under the same name
  (logrotate's rename + create) or a file that shrank (`copytruncate`,
  `truncate`) is read again from its start, and a file that vanished is
  forgotten. After a rename, unread lines are drained from the old inode if it
  is still available in the same directory. Deletion, compression or moving it
  outside that directory can leave a gap, reported as `truncated: true`.
- **Read budget**: one cycle reads at most 8 MiB across the matched files,
  including bytes of partial lines that must be re-read next cycle. Past
  that the remainder is skipped, the result carries `truncated: true` and the
  message identifies the count as a lower bound. The flag stays set until the
  last incomplete observation falls outside the counting window.
- **State is in memory.** Like `count`'s `delta` and `size`, the offsets and
  the window live in the built check: `sermoctl daemon reload` or a restart
  re-baselines, and lines written meanwhile are not counted.
- **Named groups name the matches.** When `regex` declares named groups
  (`(?P<process>[^)]*)`), each matching line contributes the values they
  captured, and the message lists the distinct ones within the window with
  their line counts (`…; process=imap signal=6/ABRT (8)`, at most five, then
  how many more). Unnamed groups capture nothing, and a regex without named
  groups keeps the plain count. Capture only what may appear in a notification.
- Result data carries `count` (matches within the window, also the graphed
  `value` in `lines`), `regex`, `window`, `files`, `bytes_read` and
  `truncated`. A missing or unreadable file makes the check unavailable; with
  `optional: true` that is a warning rather than a failure.

## Metrics

Service metrics measure the discovered process set; system metrics measure the
machine. `value` is a number with an optional trailing `%`.

```text
scope: service   memory, swap, cpu, cpu_thread, process_count, io, io_read, io_write, fds, threads
scope: system    total_memory, total_swap, total_cpu, cpu_user, cpu_system, cpu_iowait, load1, load5, load15
```

**A `scope: system` metric may only drive `alert` rules, never remediation.** It
describes the whole machine, not one service, so a remediation or guard rule
that reads a system metric — directly, or through a `failed`/`active` reference
to a `type: metric, scope: system` check — is a configuration validation error,
and one that reaches the rule engine anyway is dropped with a warning. This is
a safety invariant: a system-wide signal must never act on an individual
service (see [docs/safety.md](safety.md)).

**Service metrics include the daemon and its attributed workers.** Children
kept by `stop_policy.keep_children` still have individual process rows but
are excluded from the service totals used by rules. Matches of a
`delegated: true` selector contribute metrics. See [Kept children](safety.md#kept-children-keep_children). `io`/`io_read`/`io_write` are byte/second rates over actual
block-layer I/O (`io` is read+write); `fds` is the open file-descriptor count
(summed) and `threads` the thread count. The `fds` **percentage** is the one
per-process figure: the process of the tree that is closest to its own soft
`RLIMIT_NOFILE` (`/proc/<pid>/limits`, "Max open files"), because the limit is
per process and the process about to hit `EMFILE` is the one that stops
accepting connections whatever the rest of the tree holds.

The rates (`cpu`, `io`, `io_read`, `io_write`) add up each process's own
change since the previous sample, counting only processes seen in both samples.
A child that exits between cycles (php-fpm `pm.max_requests`, Apache
`MaxConnectionsPerChild`, Postfix `smtpd`) therefore does not subtract its
lifetime totals from the rest of the tree, and a process that missed one sample
does not come back as a spike. The CPU time a process used in the interval in
which it started or exited is not counted. Its I/O in that interval is, when a
process of the tree reaps it: the kernel then adds the child's lifetime counters
to its parent's, and Sermo takes off again what the child had done by the
previous sample. For a child that another process reaps, such as init, that
correction can lower the I/O rate of that one sample, never below zero.

`memory` is the **resident memory** of the process tree, as bytes and as a
percentage of total RAM, with memory the processes share counted once: each
process's private resident pages add up, and the largest shared part (file
mappings and shared memory, `statm`'s third field) stands for all of them. A
plain RSS sum counted a shared cache once per worker — 120 php-fpm workers read
107% of RAM while they held 32% — and the kernel's exact PSS is too costly to
read on every cycle. A single-process service reads its RSS unchanged, and the
detail view's process total uses the same figure. `swap` is the summed **swapped-out** memory
(`VmSwap`) of the tree, as bytes and — when a swap device exists — as a
percentage of total swap; it is reported only on hosts where swap accounting is
readable.

The `cpu` percentage is the service's summed CPU time (parent + children) over
the elapsed wall-clock, **normalized by the server's total logical CPUs** (the
hardware threads, counted from `/proc/stat` so the figure reflects the whole
machine even if Sermo is pinned to a CPU subset). So `100%` means the service's
processes are saturating every CPU thread of the server, and a single fully-busy
core on an 8-thread host reads `~12.5%`. `total_cpu` uses the same whole-machine
basis: the non-idle share of the aggregate `/proc/stat` line, where virtual
machines' guest time is counted once, inside user time, as `top` does.
The same sample supplies `cpu_user` (user plus nice), `cpu_system` (system,
excluding IRQ and softirq) and `cpu_iowait` (time waiting for I/O). All
three use a percentage of the total elapsed CPU ticks. I/O wait is excluded
from `total_cpu`. Each rate needs two samples with a valid counter delta.
A decreasing I/O wait counter leaves that rate unavailable for the interval.

`cpu_thread` complements `cpu` for the **single-thread** case: it is the **busiest
single thread** in the tree (of the parent or of any child) measured against **one**
CPU thread, so `100%` means one thread is saturating a full core and the metric never
reads above `100%` — no single core can give more. Because the whole-machine `cpu`
dilutes one hot thread across all cores (a core-bound process on an 8-thread host
shows only `~12.5%` there), `cpu_thread` is what you alert on to catch a thread
pegging its core. A check entry is
`{ type: metric, scope: service, name: cpu_thread, op: ">", value: "90%" }`. `cpu_thread` is a rate, so it is not ready on the first cycle.

Reading a process's individual threads costs one file per thread per cycle, so it is
done only for processes at or above **5% of one core**. Below that the process's own
rate is published as an **upper bound**: no thread can exceed the whole process, so a
saturated core can never hide behind a bound — it can only over-report, and only far
below any threshold worth alerting on. Keep rule thresholds above that floor;
a threshold under it would compare against a bound rather than a measurement. A
process that has just become busy is bounded for one cycle and measured from the next,
because a per-thread rate needs two per-thread samples. The Web UI's process table
shows the per-process figure, with its tooltip saying whether that figure was measured
per thread or bounded by the process rate. The cell itself carries no marker: below the
floor a bound and a measurement are indistinguishable for any decision, and on an idle
host every non-zero row is a bound — a marker on every row distinguishes nothing.

The CPU and `io*` metrics are rates: they are **not
ready** on the first cycle. A condition over a not-ready value is unknown, not
false: it does not hold under `not:` either, and a guard denies. A `%`
threshold needs a metric with a percentage form (`memory`, `swap`, `cpu`,
`cpu_thread`, `fds`, `total_memory`, `total_swap`, `total_cpu`, `cpu_user`, `cpu_system`, `cpu_iowait`;
`swap`/`memory`/`fds`/`total_memory`/`total_swap` also have an absolute form); a bare number needs an absolute form (everything else, including
`io*`/`threads`, which are absolute only). Reading another process's I/O, fd
count or limits requires privilege, so those sum only the processes the daemon
can read, and the `fds` percentage is absent when no limit could be read or the
limit is `unlimited`.

Because `io*`/`threads` have no percentage form, a packaged threshold for them
cannot be normalized to the host the way `memory` and `cpu_thread` are, and a
service-scoped absolute count can include workers across the service cgroup. A catalog default is therefore a
deliberately generous ceiling rather than a tuned number, and the host that needs
a different one says so in `services.local/` (see
[per-host overrides](configuration.md#per-host-overrides-dirlocal)). `fds` is
the exception: its percentage is measured per process against that process's
own limit. For services with attributable processes, Sermo generates
`restart-if-fds-high` with a default alert threshold of `80%` (`fds_limit`).
It omits the sensor for services that delegate processes or keep their children,
and when `fds_limit: false`. Restart requires
`restart_on_fds_high: true`. Tune the threshold against representative load:
closeness to the limit is not proof of a leak. An absolute ceiling such as
`50000` can never fire for a daemon whose
limit is `32768`, which is how a collector leaking one socket per accepted
connection reached `32761/32768` unnoticed. When a service metric includes
delegated processes, a high absolute count can come from a guest or container
workload. A host watch can alert on host-wide descriptor exhaustion.

## Rules

The worker considers firing remediation rules in sorted name order. At most
**one remediation action runs per service per cycle**: the first permitted by
the guards and service policy. Alert rules are evaluated afterwards. Every declared check
and inline condition probe runs **at most once per cycle**; rules read the
cached results.

```yaml
rules:
  http-down:
    type: alert
    if: { failed: { check: http } }   # references the service’s HTTP check
    for: { cycles: 3 }
    clear: { duration: 6m }
    then: { action: alert, message: "HTTP check failed" }
```

For a rolling window, replace `for:` with `within: { cycles: 15, min_matches: 5 }`.
A guard evaluates the current observation and accepts neither window.
See [Windows](#windows) for duration-based forms.

A rule's **`notify`** selects which notifiers receive its `alert` messages,
overriding the global default ([Notifications](configuration.md#default-selection-and-precedence)):
an explicit list wins, `notify: none` suppresses, and omitting it inherits the
global `notify` default. It applies to the rule's alert messages; remediation
operations are reported as events, not notifications. By default those automatic
alert events and notifications are emitted only when the rule enters a firing
episode, then `recovered` is emitted when it clears; remediation rules emit
that `recovered` event too. Use rule-level
`emission.events` or `emission.notify` (`on_change` | `every_cycle`) to override
the global emission policy for that rule. Operation result events remain audit
events and are recorded whenever the operation is attempted. While panic mode
suppresses an operation, its accompanying alert follows the configured emission
policy: `on_change` records episode transitions and severity escalation without
repeating the same alert each cycle. No action cooldown is recorded until an
operation is attempted.

The separate [fleet-wide `event_notify` route](configuration.md#fleet-wide-event-alerts)
can send these alert and recovery events even when the service is in `dry_run`.
It also covers service check failures that have no notification rule.

For a recovered rule with exactly one direct check or metric leaf, the event also
records the current formatted value and its configured operator and threshold.
Byte sizes use IEC binary units — `B`, `KiB`, `MiB`, `GiB` or `TiB` — matching
how size suffixes are parsed in configuration, including the configured
threshold; byte rates use SI decimal units — `B/s`, `KB/s`, `MB/s`, `GB/s` or
`TB/s`. This makes threshold flapping visible without having to reconstruct the
sample from the metrics history.

Every operator-facing number follows one canonical convention on every surface
(events, notifications, `sermoctl` and the web UI): comma as the thousands
separator and dot as the decimal mark (`12,345.68`), with byte sizes always
humanized to IEC units (`2.44 MiB`) and byte rates to decimal units
(`1.02 KB/s`) by the same formatter. Durations render as space-separated whole
components, greatest-first with zeros omitted (`2h 3m 20s`,
`3y 2mo 10d 12h 20s`), promoting the head unit only well past its boundary:
bare seconds up to 360s, hours up to 72h (`70h 15m`), days up to 120d, months
(30 days) up to 24, then years (12 such months). Rule-window progress
(`3m/6m`) is the one exception: it echoes the operator's configured window in
its own spelling. Event
timestamps are always rendered in UTC, so the same instant reads identically
before and after a daemon restart.

Actions and types are coupled: the operation actions (`restart`, `start`,
`stop`, `reload`, `resume`) belong to `type: remediation` rules — required there (a
notify-only rule is `type: alert`) and rejected elsewhere. `alert` (with a
`message`) may accompany any rule's actions; `block` is guard-only. A `then`
may carry one `action` or an `actions` list (e.g. alert + restart together).
Those operations use the same safety engine as manual CLI/Web actions, including
the active-service exact process identity gate before `restart`.

`repair` is deliberately not a rule action. It is available only to an operator
through `sermoctl repair` and the dashboard for a failed or inactive service
whose residual runtime or init state needs the extra, guarded recovery steps;
normal failure remediation uses `restart`.

Conditions form a logical tree with `and`/`or`/`not` and leaves:

```yaml
if:
  or:
    - failed: { check: http }      # a named check failed
    - active: { check: backup-flag } # a named check passed
    - file: { path: /run/x, exists: true }
    - command: { user: postgres, command: ["/usr/local/bin/can-restart", "${service}"], timeout: 5s, expect_exit: 0 }
    - service: { state: active }
    - process: { exe: /usr/bin/mysqld, user: mysql, state: running }
    - metric: { scope: service, name: cpu, op: ">", value: 30% }
    - changed: { path: /lib64/libc.so.6 }  # the file changed since the last cycle
    - changed: { app: containerd, level: patch }  # app version changed
```

`command` is a direct condition leaf whose truth is the same as a command check:
exit status/output expectations pass. It must use array argv form and declare a
`timeout`; `user` is available with the same meaning as on a command check. It is
run without a shell, cached for the cycle like other inline probes, and must be
side-effect-free. `on_change` and `max_increase` are refused: a condition has no
earlier run to compare with. `failed`/`active` may also take an inline
probe (`tcp`, `command`, ...) instead of a `check:` reference when you need the
named success/failure polarity. For the same reason an inline probe cannot be a
check that compares two samples (the list under [Guards](#guards)) nor enable an
option that does, such as `on_version_change` or `max_increase`: declare that
check under `checks:` and refer to it with `check:`.

`file` and `changed` take one literal path: they do not expand `*`, `?` or `[`.
To test whether any file matches a pattern, use a `count` check with `name`.

A rule cannot read a check with `enabled: false`: it has no result, so the
condition would never hold. Disable the rule too, or enable the check. Of a rule
with `enabled: false`, validation only looks for unknown keys.

`process` inspects the host's process table natively, including processes outside
the service. It accepts `exe` or `exe_any` (exact resolved executable paths),
`user` (real UID) and `cmd` (a Go RE2 regular expression over the complete argv,
joined with spaces). At least one of `exe`, `exe_any` or `cmd` is required;
supplied filters are ANDed. A `cmd`-only predicate also detects scripts run by an
interpreter. It supplies no ownership or signal authority. The same fields work
on `type: process` checks. Invalid or empty `cmd` patterns fail validation.

A process that keeps running an executable a package upgrade replaced on disk
still matches `exe`/`exe_any` by its previous path, so a backup guard keeps
blocking while a dump started before the upgrade runs. A live process of the
selected `user` whose executable cannot be read could be any of those paths:
with no other match, the reading is unknown, never absent. A process the kernel
is already tearing down (`PF_EXITING`) does not count: it never runs code again.

The leaf uses the check executor, with an optional positive `timeout` (otherwise
the engine's default), and shares its result within the evaluation cycle. A
guard that must wait until package updates finish can use:

```yaml
rules:
  block-during-package-update:
    type: guard
    blocks: [start, stop, restart, reload, resume]
    if:
      not:
        process:
          cmd: '(^|[[:space:]/])(emerge|apt|apt-get|dpkg|dnf|yum|rpm|pacman|apk|zypper)([[:space:]]|$)'
          state: absent
          timeout: 5s
    then:
      action: block
      message: Package update is running or cannot be inspected
```

This permits the operation only after observed absence. Unreadable argv needed
by `cmd`, an incomplete process table or an expired timeout stays unknown under
`not`, so the guard denies. A successfully read empty argv is distinct from a
read error. Matching all arguments can also match an argument that merely names
the tool; choose the pattern for the jobs that should block the operation.
Operations refresh the shared process snapshot before evaluating their guards.

A `running` reading names the oldest matching process, so a blocked action says
which process held the guard:

```text
guard: Package update is running or cannot be inspected; observed process: state running (want absent): pid 1310048 (ppid 1) emerge
```

The program is the name `cmd` matched, reduced to its last path element
(`emerge` for `python3.13 /usr/lib/python-exec/python3.13/emerge -vp`, not the
interpreter), or the executable for an `exe` selector. Arguments are left out
because they can carry credentials, and a match that is not a plain name of
letters, digits and `._+-` names no program. The oldest match stays the same
while it runs, so a healthy reading does not change as workers come and go. A
`ppid 1` on a package manager that should have finished usually means an
orphan left by a closed session: inspect it with
`ps -o pid,lstart,etime,args -p PID` before ending it.

`changed` is true when the file at `path` differs (size/mtime) from the baseline
tracked across artifact samples, or when `app` names a linked app whose version
changed at the selected `level` (`major`, `minor` or `patch`; default `patch`).
`library` in place of `path` names a catalog library (`catalog/libs/`) and
watches its file. The first cycle adopts the current value (a daemon start
never fires), and a successful `restart`, or a `start` that found the service
down, re-baselines it, from a rule, the Web UI or `sermoctl`: `sermod` adopts an
operator's on its next cycle of that service, also under `dry_run`. App versions
are sampled every artifact interval, so the version in hand at that relaunch can
predate the upgrade that caused it (a `restart-on-stale-binary` that ran first);
the first app sample taken after the relaunch is therefore adopted as the
version the relaunched service loaded, instead of restarting it a second time. A `start` on a
service already running changes nothing and leaves the change pending, except
that a rule answering `changed:` with `start` consumes its own trigger. A rule's successful
`reload` or `resume` re-baselines everything except what a `restart` or `start`
rule reads: that keeps the running code, so the change stays pending and its rule
acts once the cooldown ends. A target the acting rule reads too is consumed with
it. A failed app version command is an
invalid sample: it does not fire and does not update the baseline. One that
only ran past its timeout (a loaded host), or exited cleanly but printed no
version, remains unknown through `and`/`or`/`not`:
ordinary rules do not fire or report an evaluation error, and guards fail closed.
The app's own watch reports the slow probe, and the next successful sample is
compared with the baseline. An app that
is not installed (including a failed `version_match`) is an unavailable sample:
it is false without a rule-evaluation error and does not set a baseline. When it
is later installed, its first version establishes that baseline. This does not
relax the linked app's normal operation preflight. The `path` form is the
primitive behind `restart_on_change.libraries` (see Services →
Library services); the `app` form is the primitive behind
`restart_on_change.apps` for service-owned binaries such as `containerd`.
For service paths, linked apps and catalog libraries, the samples run at
`engine.artifact_interval` (or their local `interval`), not on every service cycle.
A stat that does not answer, as on a dead network mount, is no reading: the last
sample stands, so a hung path never reads as a change or as the end of one.

### Windows

Without `for`/`within`, a rule fires the cycle its condition is true.
`for` is consecutive: `for: {cycles: N}` requires N consecutive true cycles,
while `for: {duration: 6m}` requires the condition to stay true for at least
that wall-clock duration. `within` is a rolling window:
`within: {cycles: N, min_matches: M}` requires M true cycles out of the last N,
while `within: {duration: 30m, min_matches: M}` requires M true observed cycles
inside the last 30 minutes. `min_matches` is optional and defaults to `1`
(true at least once within the window). A rule cannot use both `for` and
`within`; a single window must choose either `cycles` or `duration`, not both.

A `within` window stays satisfied after its condition clears, until its matches
age out, and the rule's episode stays open that long. A rule with an operation
acts only on a cycle whose condition holds, so the restart that cured a service
does not repeat on every cooldown while old matches remain in the window.

`clear` is the recovery-side window (anti-flapping hysteresis): once the rule is
in a firing episode, `clear: {cycles: N}` or `clear: {duration: 4m}` keeps the
episode open until the condition has stayed false for the whole window, so a
metric oscillating around its threshold produces one episode (one alert, one
`recovered`) instead of one per crossing. A cycle where the condition is true
again resets the clear progress and continues the same episode without a second
alert. A clear window only extends an episode — it never cuts the entry window
short. `clear` is only valid on `type: alert` rules and on watches: a
remediation or guard rule held firing on a false condition would keep acting on
it, so validation rejects it there.

Every alert rule and watch has a clear window: when the target declares no
`clear:` of its own, the `clear_window: {cycles | duration}` fallback applies —
configurable in global `defaults` and per service, like `rule_window` — and
without that the built-in default is **5 minutes**. `clear: {cycles: 1}` (or a
`clear_window` of one cycle) opts a target back into immediate clearing: one
false cycle ends the episode.

Only an observed false counts toward clearing. While an alert rule is firing,
a cycle in which its condition cannot be decided — its check unavailable,
[busy](#busy-servers) or skipped, or an error evaluating it, such as the version
command of a `changed: {app: ...}` that no longer runs — holds the episode as it
is: it neither
recovers it nor advances its clear window. A `clear: {duration}` window starts
again at the next observed false, since the condition was not seen false for
all of it; a watch holds its episode the same way on an unavailable or skipped
result, unless the [endpoint itself failed](configuration.md#an-endpoint-that-fails),
which keeps it firing. A connection-usage alert therefore
stays open while the saturated server also refuses the monitor's own
connection. A rule with an operation is not held: an unknown cycle reads as
false, so it never acts on what it could not observe. That cycle is no recovery
either: its incident stays open without a `recovered` event, a pending refusal
keeps its retry time and the `backoff` does not decay. The episode recovers at
the next observed false, or continues when the condition holds again.

Service rule-window progress is persisted in `engine.state`. If `sermod`
restarts while a `for` window is at 2/3 consecutive matches, the next observed
matching cycle continues from 2/3 instead of starting from zero. Duration-based
windows persist their timestamps too, so a restart does not restart a pending
`for: {duration: ...}` window. The firing episode and clear progress persist the
same way, so a restart neither re-alerts an open episode nor drops a pending
clear window. If the stored windows cannot be read at startup (database locked),
Sermo leaves them as they are and reads them again on each cycle, before the rules
use them. A stored window that is damaged starts over.

Watches also keep their recovery progress across restarts. A healthy first
observation counts toward `clear:`. If the problem is still present, the quiet
period starts over on the next healthy reading. A skipped counter baseline
cannot confirm recovery.

That state belongs to a service the configuration runs. When `sermod` starts
or reloads without a service (removed, or `enabled: false`), it deletes the
service's persisted windows, episodes, check readings, cooldown and backoff, and does the same
for a watch it no longer builds, with its silenced alarm, and for a metric
removed from a watch's `metrics:`. Configuring the service, watch or metric
again later starts it from scratch, so it alerts on its next failure instead of
inheriting an old open episode or a `for:` window started weeks ago. A service
that is still enabled keeps its state even when its unit cannot be resolved this time.

A configuration reload keeps the windows too, except when it changes the rule's
`if`, a check that condition reads, or the check of a host watch. The matches
counted so far belong to the old condition, so the `for` or `within` window starts
over. An episode that is already open stays open until its condition is observed
false. A `sermod` restart does not compare the configuration: it continues the
stored windows of every rule and watch it still has.

A reload or a stop does not wait for a rule's or a watch's alert or recovery that
is being sent: it cancels the delivery, and the daemon that goes on sends the
message again, as long as it still applies: a recovery is dropped if the condition
is back first. A notifier that had already accepted it can therefore receive it
twice. A recovery hook that was cut runs again from the start. The notice of a
completed maintenance operation is not sent again; its event is in the history.

A restored window start, clear start or action time later than the clock
(the clock went back between two runs) is discarded. The window or cooldown
starts again from the next cycle instead of waiting out the clock skew. A last
notification later than the clock counts as sent at the restore, so the next
`notify_interval` reminder comes one interval later.

A pause is different: a target that is unmonitored, or stopped by hand, is not
observed, so a pending `for` window starts over when monitoring resumes instead
of counting the pause as time the condition held. An open episode stays open,
and a `within` window keeps its matches.

### Guards

Guard rules block unsafe actions and use `action: block` with a `message`:

```yaml
block-during-backup:
  type: guard
  blocks: [restart, stop]
  if: { file: { path: /run/backup/in-progress, exists: true } }
  then: { action: block, message: "Backup is running" }
```

Guard rules evaluate their condition at the moment an action is requested, so
they do not support `for:` or `within:` windows; declaring either on a guard is
a validation error. So is a guard that reads a check which compares two samples,
since an operation takes only the first one: `diskio`, `log`, `oom`, `coredump`,
net `errors` and `speed`, swap `io`, a `count` with `delta`, a `size` with
`grow_by` and no `max`, a `strays` with `max_increase` and no `max`, net `state`
or `address` and icmp `state` without `expect`, and icmp `latency` with `change`.
Block on a level instead, such as swap `usage`, or use an alert rule. `changed`
with `app` is refused in a guard for the same reason: an operation keeps no
earlier version to compare with.

A blocked action's event, `sermoctl` and the Web UI give the guard's `message`
followed by the readings that made its condition hold:
`; observed <check>: <result>`; an operation's JSON result keeps them apart in
`guard_evidence`. The `message` expands `${event}` and the other runtime
built-ins, while the readings quote the host as written. Only the readings
that decide the condition are named — the true operand of an `or`, the false
operands of an `and` that fails — and a `metric:` or `changed:` leaf, or an
unavailable check, has none: a guard whose verdict needed such a leaf names no
readings rather than credit the others alone. For the guard above, a backup in
progress reads `Backup is running; observed file: /run/backup/in-progress exists`.

`blocks:` accepts `restart`, `start`, `stop`, `reload`, `resume` and the
manual-only operations `pause` (freezing a VM or container in place), `repair`,
`close_session` (closing an SSH or terminal session),
`close_terminal_source` (closing an empty tmux server) and `kill_query`
(cancelling a database statement listed by a [`db_queries`](#running-database-statements-db_queries)
watch, manually or through its opt-in `then.kill_query`). Any other value is a
validation error, so a typo cannot silently disable a guard. A guard applies to
the action it names **and** to every action that performs that step:

| `blocks:` entry | also denies |
|---|---|
| `start` | `restart`, `repair` |
| `stop` | `restart`, `pause` |

Session closes signal one session process and do not start or stop the service,
so only `close_session` / `close_terminal_source` deny them. Likewise only
`kill_query` denies a statement kill:

```yaml
rules:
  no-kills-during-batch:
    type: guard
    blocks: [kill_query]
    if: { file: { path: /run/batch/nightly.lock, exists: true } }
    then: { action: block, message: "nightly batch running; statements are not cancelled" }
```

#### Connection guards

Connection thresholds are workload policy, so catalog services do not enable
them by default. Add an explicit guard when an operation must wait for clients:

```yaml
checks:
  ftp-control-connections:
    type: tcp_connections
    port: 21
    count: { op: ">", value: 5 }
    reports: state

rules:
  block-restart-with-active-connections:
    type: guard
    blocks: [restart, stop]
    if: { active: { check: ftp-control-connections } }
    then:
      action: block
      message: "${display_name} has active TCP connections; restart denied"
```

The operation engine evaluates this guard immediately before both manual and
automatic actions. An unavailable connection check denies the action rather than
treating an observation failure as an empty connection set.

This fail-closed rule applies to every check and to `metric:`, `process:` and
`changed:` condition leaves: a timeout, unreadable source, malformed sample,
missing source, not-ready metric or a metric the sample does not carry in the
threshold's form (a `%` on a host with no swap) is an unavailable observation,
not a valid false condition. Value and state predicates do not match when an evaluated
leaf is unavailable or skipped, including beneath `not`. An `and` fails as
soon as one of its operands fails and an `or` holds as soon as one holds; each
is unknown only when no operand decides it and one could not be observed, so
neither depends on the order of its operands. A guard still denies when any
operand of its `and` could not be observed. In particular,
`file: { exists: false }` requires observed absence, and `active` never treats
a skipped check as a successful observation. Guards deny the operation on
these gaps. The explicit `failed` operator retains its check-failure contract: an
unavailable probe counts as a failure for ordinary rules (for example, an HTTP
probe timeout), but a skipped probe does not, nor an unavailable one that still
states no failure (a library inventory left incomplete that found no stale
mapping, or a `private_tmp` scan that could not read the mounts): that one stays
unknown. Guards still reject unavailable
probes even under `failed`. A valid sample that simply does not satisfy its
predicate remains an ordinary false result. For `process:` leaves and `type: process`
checks, an incomplete process table or a `user` that does not resolve (for
example an NSS/LDAP outage) proves neither presence nor absence and is
unavailable; a live match is still reported as `running`.

For MySQL/MariaDB and PostgreSQL, use a read-only `sql` check that counts the
application sessions you want to preserve; this is more accurate than sockets
and requires a monitoring account allowed to see other sessions. Redis/Valkey
already exposes `connected_clients` through its `redis` check, and Memcached
exposes `curr_connections`. Ready-to-copy service overrides cover
[MySQL](../examples/services/mysql-active-connections-guard.yml),
[PostgreSQL](../examples/services/postgres-active-connections-guard.yml),
[Redis](../examples/services/redis-active-connections-guard.yml), and
[ProFTPD](../examples/services/proftpd-active-connections-guard.yml).

The shipped MySQL, MariaDB and PostgreSQL catalog services include a default
optional `backup` process check and a
`block-restart-during-backup` guard. The check matches common local backup
tools by exact resolved executable path (`exe_any`) and database backup user
(`backup_user`, defaulting to `mysql` or `postgres`). Override that check locally
when your backup runs under another user or from non-standard paths. The
OpenLDAP (`slapd`) service ships the same guard for `slapcat`, matched by
command line (`cmd`) for any user: the tool is a link to the `slapd` binary, so
its executable path is the daemon's. If a
logged-in terminal user runs `sermoctl restart` while this backup guard blocks
the action, Sermo also sends that user a best-effort native TTY notice; cron and
other non-interactive runs are not notified. The notice follows the guard by
name (`block-restart-during-backup`, or Backrest's
`block-restart-during-backup-or-restore`, which blocks while any restic
process runs), so an override that rewords its
message keeps it, and no other block raises it.

The examples
[`examples/services/mariadb-backup-guard.yml`](../examples/services/mariadb-backup-guard.yml)
and
[`examples/services/mysql-wal-g-backup-guard.yml`](../examples/services/mysql-wal-g-backup-guard.yml)
show the same shape for extra app-linked tools or site-specific overrides. The
`apps:` list is an override, so a service that adds a backup app must keep the
database app too, for example `apps: [mysql, wal-g-mysql]` or
`apps: [mariadb, wal-g-mysql]`.

For PostgreSQL site-specific WAL-G paths, use the concrete materialized catalog
daemon and app for the installed version (for example `postgres-16`) and add
`wal-g-pg`:

```yaml
name: postgres-main
uses: postgres-16
apps: [postgres-16, wal-g-pg]

checks:
  wal-g-pg:
    type: process
    optional: true
    exe_any: ["${wal_g_pg_binary}", /usr/local/bin/wal-g-pg]
    user: postgres
    state: running

rules:
  block-restart-during-wal-g-pg:
    type: guard
    blocks: [restart, stop]
    if:
      active:
        check: wal-g-pg
    then:
      action: block
      message: "${display_name} WAL-G backup is running"
```

Guards are evaluated before remediation; a remediation action that a guard
blocks never runs.

`message:` strings may use runtime built-ins. `${date}` is the current RFC3339
timestamp, `${event}` is the firing rule's name and `${action}` is the rule's
primary action. `${rule.duration}` is the configured rule span (`10m`,
`3 cycles`, or `current cycle`) and `${rule.window}` is the fuller window
description (`for 10m`, `within 15 cycles (min 3)`, `immediate`). `${service}`
and `${host}` are resolved during configuration.

For rules whose condition has exactly one direct check or metric leaf, alert
messages may also use `${check.name}`, `${check.type}`, `${check.metric}`,
`${check.scope}`, `${check.op}`, `${check.threshold}` and `${check.value}`.
Complex conditions with multiple checks leave those `${check.*}` values empty
instead of guessing which check should describe the alert.
Byte-valued metric placeholders use the same IEC presentation (`B` through
`TiB`; byte rates `B/s` through `TB/s`) as
recovery events, for both the current value and the threshold.

For rules driven by a `changed:` leaf, alert messages may use
`${change.path}`, `${change.library}`, `${change.app}`, `${change.level}`,
`${change.old_version}` and `${change.new_version}`. Version old/new values are
filled for `changed: {app: ...}` rules.

```yaml
rules:
  alert-if-memory-high:
    type: alert
    if:
      active:
        check: memory-high
    for:
      duration: 10m
    then:
      action: alert
      message: >-
        During ${rule.duration}, ${service} ${check.metric} stayed above
        ${check.threshold} (current ${check.value}) at ${date}
```

A `sql` check turns a scalar query into the same kind of threshold watch. Its
`value` is compared numerically and does **not** accept the `K`/`M`/`G` size
suffixes that `storage` byte fields take, so a query that reports a size should
convert it in SQL and name the unit in the message. The PostgreSQL catalog
service uses this shape to watch WAL retained by a replication slot:

```yaml
watches:
  alert-if-replication-slot-backlog:
    check:
      type: sql
      engine: postgres
      host: 127.0.0.1
      port: ${port}
      user: ${monitor_user}
      database: ${database}
      optional: true
      query: >-
        SELECT round(coalesce(max(pg_wal_lsn_diff(pg_current_wal_lsn(),
        restart_lsn)), 0) / 1048576.0, 1) FROM pg_replication_slots
      op: ">"
      value: 1024          # MiB, a plain number: no size suffix here
    for:
      duration: 10m
    then:
      action: alert
      message: >-
        During ${rule.duration}, ${service} kept retaining ${check.value} MiB of
        WAL for a replication slot (limit ${check.threshold} MiB)
```

Because a `sql` check reports a failed connection as unavailable rather than as
a threshold verdict, a database that is down never raises the threshold alert —
cover that case with a separate connection check (`type: postgres`,
`type: mysql`, …) rather than by relaxing the query.

#### Unavailable and busy observations

How a `failed:` leaf, and every other leaf, reads a check that could not
observe (unavailable) or whose server answered it is [busy](#busy-servers):

| Who evaluates | `failed:` on an unavailable check that reports failure | `failed:` on a busy check | other leaves, also under `not:` |
|---|---|---|---|
| a guard | error: the action is denied | error: the action is denied | error: the action is denied |
| a rule whose `then` restarts, starts, stops, reloads or resumes | true | unknown: no match, and the `for:` window resets | unknown: no match |
| an alert rule, or a remediation with no operation | true | true | unknown, except a busy health check, which is a plain failing value |

A skipped check supplies no observation. An unavailable probe can also keep
its result OK. For example, a host `cert` check that cannot reach its endpoint
has no evidence about certificate validity. Ordinary rules read that result
as unknown, and a guard that needs it denies the action. No option makes a busy check trigger an operation: the cause
of a busy server is outside the daemon, and a restart would only drop the clients
it still serves.

## Remediation policy

```yaml
policy:
  cooldown: 5m
  max_actions: 5
  max_actions_window: 1h
  backoff: { initial: 1m, factor: 2, max: 30m }
```

Policy gates *automatic* remediation (only `sermod`, never manual `sermoctl`
actions): an action is suppressed within `cooldown` (extended by `backoff`
after consecutive remediations) or once `max_actions` is reached in the window.
`for`/`within` decide *when* a rule fires; policy decides whether it may act
*now*. A cycle that cannot read the service's operation marker from
`engine.state` (disk full, database locked) holds remediation with a
`suppressed` event until a read succeeds, because an operation may still be in
progress; checks and alerts keep running. A manual action in that state warns
and leaves the marker as it found it.

A refused automatic operation (including a failed preflight, and a guard, a lock
or a configuration that could not be read) retries that rule
after `policy.cooldown`, without consuming `max_actions` or increasing backoff.
An operation that a configuration reload cancels before it is authorized, for
example during its preflight, was not refused: the next cycle tries it again.
A refusal by a busy lock (another operation's lease, an `operation_group` or a
named runtime lock) is retried once that lock expires, if that comes sooner.
Each attempt retains its audit result. A refusal by the service's
`preflight.config` ends sooner: while it waits, the `configuration` check (the
same command) reruns every minute instead of every 15, and the first pass
releases the rule, so a configuration fixed after a crash is retried within
about a minute rather than after a 30-minute cooldown. An unchanged preflight
failure doubles the wait up to one day. The comparison ignores numeric PID/TID
fields and ISO timestamps. The audit retains their original values. A different
failure starts at the policy
cooldown again. Its error and recovery share the rule incident for notifications.
A configuration reload keeps the wait of a rule it still has, so reloading
does not rerun or re-announce a refused operation; a `sermod` restart drops it.
An undecided cycle (busy, skipped or unevaluable) retains the incident's severity
and notification history. If the condition fires again, it continues that
incident: with default emission, only a higher severity announces another alert,
and recovery still reaches the audience of the original incident.
An unchanged guard refusal is audited
again after `policy.cooldown`, then after twice as long each time the same
guard refuses for the same reason (30m, 1h, 2h… with a 30m cooldown), up to
once a day, even with `emission.events: every_cycle`: a guard that keeps
refusing (logged-in users, host infrastructure) usually will until an operator
acts. The reason is the guard's `message`; the observed readings it carries
(another PID, a new latency) do not make a refusal new. Guards are still
observed each cycle, so a changed reason is audited immediately and starts the
spacing again, and a cleared guard releases the action. A more severe incident
still alerts while waiting. These per-rule refusal delays end with the incident
or a daemon restart; a configuration reload preserves them. Manual
operations remain immediately available through the normal safety checks.

A cycle runs at most one automatic operation per service. Another rule that
fires in the cycle where one acted waits for the next cycle: it records a
`suppressed` event that names the rule that acted, and still delivers its alert
if it has one.

An executed attempt that fails arms the cooldown like a successful one, with
an exception for a service left down by its own remediation. The worker owes the
service a start when an automatic `start` or `restart` ends in one of these ways:

- in `orphan_processes`: the engine refused to start beside processes that
  outlived the stop (see [safety.md](safety.md#rate-limiting)). The event ends
  with "start follows once these processes exit";
- cancelled by a configuration reload after the engine had authorized it. The
  event ends with "start follows after the configuration reload, unless sermod
  is stopping".

That start follows these rules:

- once a cycle proves every listed process generation exited, it runs one
  `start` inside the cooldown and backoff, still counted against
  `max_actions` and through the same guards, locks, preflight and
  reconciliation;
- that cycle runs no other remediation, as after any operation;
- a dry-run rule records `would start`, and panic mode or `max_actions`
  record it as `suppressed`;
- `unmonitor`, a manual `stop` or any other operation drops it, and a
  configuration reload keeps it under the reloaded rule (a removed rule, or one
  that no longer starts or restarts, drops it); it lives in memory, so a
  `sermod` restart drops it too;
- a refused or failed owed start, or one that itself ends in
  `orphan_processes`, leaves the service to its rules and the cooldown that
  attempt armed.

`backoff` grows the effective cooldown after each consecutive remediation:
`initial` the first time, then multiplied by `factor` each subsequent time,
capped at `max`, including when `factor` is very large. After a reload the policy
in force applies: a removed `backoff` stops counting and a lower `max` caps the
delay already grown. It resets after a cycle
that observed every remediation rule false; a cycle in which one of them could
not be decided (busy, skipped or unevaluable) leaves it as it is. `factor` must be a finite
number; it **defaults to `2`** when omitted (or set to ≤0).
Automatic-remediation state is also persisted in `engine.state`: `LastActionAt`,
recent action timestamps used by `max_actions`, and the current backoff survive a
`sermod` restart, so restarting the daemon does not bypass cooldown or rate
limits. If that history cannot be read (a locked or damaged database), no
automatic action runs until a later cycle reads it: each is suppressed with
`stored action history unreadable`. The same applies to the paced actions of a
host watch and to the automatic kill of a `db_queries` watch.

Use `dry_run: true` on a service (or in `defaults`) when you want remediation
rules to evaluate windows, guards and policy without executing the resulting
start/stop/restart/reload/resume operation. It emits `dry-run` events and does
not advance live remediation cooldown state. Dry-run also suppresses automatic
rule notifications except `wall`; manual operator actions are unaffected. See
[configuration](configuration.md#host-watches) for examples covering watches and
global defaults. `dry_run: true` on one alert or remediation rule rehearses that
rule alone; its `false` cannot lift a service's dry run, and a guard refuses the
key, because it refuses operations in dry-run mode too.

### Explicit init-unit checks

A `service` check may name `service: example` and `backend: systemd` or
`backend: openrc`, in service checks, preflight, guards or host watches. Without
an explicit target it retains the enclosing service's backend status.

```yaml
check:
  type: service
  backend: systemd
  service: example.service
  expect: active
```

A list such as `service: [example.service, example.socket]` passes when at least
one unit matches `expect`, preserving `systemctl is-active`'s multi-unit
semantics. If none matches and any observation is incomplete, the check is
unavailable. All targets share the check's timeout.

Explicit systemd targets use read-only D-Bus properties without activating or
loading units. An unloaded unit or a transitional state is unavailable. Use
`expect_result: success` instead of `expect` to check a loaded service unit's
last Result, including an idle service activated on demand.

Explicit OpenRC targets read runtime state and registered daemon identities.
An incomplete process observation, transition, chroot or custom `status()` function is
unavailable; keep the application's status command when it implements additional
readiness semantics. Runtime state alone does not hide a crashed registered
daemon. These observations grant no authority to signal a process.

### Supervised workers (`supervised_process`)

This native check observes exactly one worker and one supervisor in an explicit
cgroup v2 path. It is available in services, preflight and host watches. Both
identities require an exact resolved executable and real user; process names and
arguments do not substitute for them. No process is signalled.

```yaml
check:
  type: supervised_process
  exe: /usr/bin/php
  user: app
  cgroup: /openrc.app-worker
  supervisor: { exe: /usr/bin/supervise-daemon, user: root }
  respawn_grace: 8s
  timeout: 10s
```

The check reads at most 64 cgroup members and revalidates process generations,
executables, users and cgroup membership. A worker may respawn within the grace
(default 8s) while the same supervisor stays alive. Missing or duplicate
supervisors, duplicate workers, or a worker still missing after the grace fail
health. Unreadable identities, changed supervisor generations and outer timeouts
are unavailable. Cgroup membership changes are retried within the same grace.
If observations are still unstable when the grace expires, the check is unavailable.
The timeout defaults to at least 10s and must exceed the grace; set an explicit
timeout when increasing it. It reads the target cgroup rather than scanning all
host processes, and never accepts cached identities during the wait.

If the supervisor still runs a replaced executable, a verified worker in its
cgroup remains present. The check reports the previous executable path in
`replaced_supervisor`. This reading alerts and withholds the worker-missing
action. A missing worker still fails after its configured respawn grace.

For services with a required `supervised_process` check, the daemon uses a fresh
observation before a rule restarts the service. Services whose supervisors run
the same replaced executable renew one at a time, whichever restart rule fires.
The next service waits for a fresh observation of the installed supervisor and
worker on the previous service. An unsuccessful restart keeps the group waiting
for recovery. A guard or preflight refusal before execution leaves the group
available. Waiting services are reconsidered on their next eligible cycle and
keep their remediation budget. Reloading the configuration preserves pending
renewals for checks still configured. Manual maintenance uses the usual
operation locks and preflight.
