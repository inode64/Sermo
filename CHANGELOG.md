# Changelog

All notable changes to Sermo are documented in this file. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/).

## [1.0.1] - 2027-01-01

### Added

- `sermoctl web page` prints the dashboard for programs that manage several servers. A program can request
  read-only access with `X-Sermo-Role: guest`. When it uses the runtime token, `X-Sermo-Operator` records the
  operator's name in the access log.
- The `libvirt` check reports why a virtual machine is paused in `domain.paused_reason`. Rules can distinguish
  a disk I/O error (`ioerror`) from a pause requested by an operator (`user`).
- The `smart` check reports and graphs `offline_uncorrectable` separately from pending sectors when
  smartctl identifies ATA attribute 198 as `Offline_Uncorrectable`.

### Changed

- `sermoctl config validate` rejects a primary unit repeated in `also_service`, invalid discovery settings and
  malformed webhook URLs for enabled Gotify, ntfy, Slack and Teams notifiers. If a template has an empty
  `versions.require` list, remove the key or provide one or more paths.
- `sermoctl sessions` distinguishes an incomplete inventory or a selection with no sources from a complete
  inventory with no sessions.
- JSON checks distinguish `null` from the string `"null"` in equality and inequality tests. Quoted keys in
  paths use JSON escapes.

### Fixed

- After a daemon restart, open watch alerts respect the configured recovery period. A new failure resets it.
  The first OOM and coredump readings establish a baseline and can no longer clear an alert.
- A service that starts slowly has up to 30 seconds for its checks to pass. OpenRC also has time to find the
  pidfile of a daemon that starts in the background.
- When a service check cannot take a reading, Sermo retries it on the next cycle before raising an alarm.
  A confirmed failure or an unreachable endpoint still raises the alarm on the first reading.
- A failed required check remains visible between samples. SLA reports count a failed minute only once
  when the daemon restarts during that minute.
- Clearing events also removes expired entries from live activity and refreshes the dashboard's event pages.
  The CLI reports an error if the daemon's confirmation is missing or invalid.
- Gotify and ntfy notifications preserve escaped paths and query parameters behind a reverse proxy.

## [1.0.0] - 2026-12-29

The first published version. Until now, Sermo was built from its source.

- `sermod` checks the services of a Linux server with systemd or OpenRC, and `sermoctl` operates them.
- A restart, a stop or a recovery rule does not go ahead while the configuration of the service is broken, a
  maintenance lock is held or a guard, such as a running backup, forbids it.
- A catalog of profiles for common services, and assistants that write the settings of the ones that are running.
- Watches for disks, RAID, network, certificates and other resources of the server, with notifications.
- A web dashboard, availability history, Prometheus metrics and access for MCP clients.
- Packages for Debian and Ubuntu and archives for other distributions, on amd64 and arm64.

[1.0.1]: https://github.com/inode64/Sermo/compare/v1.0.0...v1.0.1
[1.0.0]: https://github.com/inode64/Sermo/releases/tag/v1.0.0
