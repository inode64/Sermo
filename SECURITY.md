# Security policy

Sermo runs as root, stops and starts services and sends signals to processes, so reports about it are welcome and come
first.

## Reporting a vulnerability

Report it in private with [Report a vulnerability](https://github.com/inode64/Sermo/security/advisories/new), in the
Security tab of the repository, and not in a public issue. Include the version (`sermoctl --version`), the part of the
configuration that matters without its credentials, and the steps to reproduce it.

You will get an answer there, and the credit in the advisory if you want it.

## Supported versions

Fixes go into the latest release. There are no maintenance branches for older ones.

## What counts

- A user without privileges, or a client with read access, who can make Sermo operate a service, signal a process, run
  a command or write a file.
- A way around the password of the dashboard, the access level of an MCP client or the protection against requests from
  other websites.
- A signal sent to a process that Sermo should have refused, against the [safety rules](docs/safety.md#hard-invariants).
- A secret that ends up in a log, a notification, the output of a command or the answer of the web or MCP server.

The configuration is trusted: whoever can write in `/etc/sermo` can run commands as root. The dashboard listens only on
the server itself, and until you set `web.password_file` it accepts every account of that server. The [Quick
start](README.md#quick-start) sets a password before it starts Sermo.
