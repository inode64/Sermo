# Changelog

All notable changes to Sermo are documented in this file. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/).

## [Unreleased]

- `sermoctl web page` prints the web dashboard, so a program that manages several servers can show it as one of its own
  pages. With `X-Sermo-Role: guest` the program only reads, and `X-Sermo-Operator` writes in the access log for whom
  it asks.
- A restart is no longer reported as failed while the service is still starting: its checks have up to 30 seconds to
  pass, a slow start after a slow stop is not cut off, and OpenRC has a few seconds to find the pidfile of a daemon that
  starts in the background.
- One command that times out on a loaded host no longer reports a service as failed: its check runs again on the next
  cycle, and only a second reading without an answer raises the alarm.
- The `libvirt` check reports why a virtual machine is paused in `domain.paused_reason`, so a rule can resume one that
  QEMU stopped because its disk was full.

## [1.0.0] - 2026-12-29

The first published version. Until now, Sermo was built from its source.

- `sermod` checks the services of a Linux server with systemd or OpenRC, and `sermoctl` operates them.
- A restart, a stop or a recovery rule does not go ahead while the configuration of the service is broken, a
  maintenance lock is held or a guard, such as a running backup, forbids it.
- A catalog of profiles for common services, and assistants that write the settings of the ones that are running.
- Watches for disks, RAID, network, certificates and other resources of the server, with notifications.
- A web dashboard, availability history, Prometheus metrics and access for MCP clients.
- Packages for Debian and Ubuntu and archives for other distributions, on amd64 and arm64.

[1.0.0]: https://github.com/inode64/Sermo/releases/tag/v1.0.0
