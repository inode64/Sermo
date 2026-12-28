# sermoctl mcp

`sermoctl mcp` lets an MCP client, such as an AI assistant, read the state of a
host's services and watches and, when the access level allows it, operate them.
Each tool is one `sermoctl` command. It goes through the same guards, locks,
preflight and events as when an operator types it. The server speaks MCP on
standard input and output with the
[official Go MCP SDK](https://github.com/modelcontextprotocol/go-sdk). There
is no network listener. MCP messages are the only output on stdout; startup
errors go to stderr.

```sh
sermoctl mcp                          # as this account, with its own permissions
sermoctl mcp --sudo                   # each call through the restricted root helper
sermoctl mcp --sudo --client oncall   # with the level mcp.clients gives oncall
```

The server refuses to run as root or setuid. With `--sudo`, each tool call
starts `/usr/bin/sudo -n -- /usr/bin/sermoctl mcp-helper`, adding
`--client=NAME` when the server has a client. The helper runs as root, reads
one bounded JSON request and loads `/etc/sermo/sermo.yml`. It checks the
request against the `mcp` block again, runs the command in its own process and
exits. A request names a tool and its arguments, never a program, a command
line, a configuration file or a client.

Without an `mcp` block in `sermo.yml`, no tool is offered: Sermo can restart
services, so access is granted explicitly.

## Tools

The server offers only the tools that the client's [access level](#access-levels)
reaches. All argument values are strings, booleans included (`"true"` or
`"false"`). Every command runs with `--json`.

| Tool | Level | Command and arguments |
| --- | --- | --- |
| `services` | `read` | `sermoctl services`: configured services with their state |
| `service_status` | `read` | `sermoctl status SERVICE`; required `service` |
| `watch_status` | `read` | `sermoctl watch status WATCH`; required `watch` |
| `events` | `read` | `sermoctl events [SERVICE] [--limit N]`; `service`, `limit` (1–500) |
| `sla` | `read` | `sermoctl sla [TARGET]`; with `series: "true"`, `sermoctl sla --series TARGET [--since D]` |
| `locks` | `read` | `sermoctl locks SERVICE`; required `service` |
| `notifiers` | `read` | `sermoctl notifier list` |
| `mounts` | `read` | `sermoctl mount list`, or `sermoctl mount status TARGET` with `target` |
| `panic_status` | `read` | `sermoctl panic status` |
| `inventory` | `read` | `sermoctl apps` or `sermoctl libs`; required `kind`: `apps` or `libs`. Like those commands it runs the catalog's version commands, with `--sudo` as root |
| `sessions` | `backup` | `sermoctl sessions list [SERVICE]`: SSH, tmux/screen and SMB sessions, running SQL |
| `processes` | `backup` | `sermoctl processes SERVICE`, with full command lines |
| `config_validate` | `backup` | `sermoctl config validate`; its issues can quote configured values |
| `service_control` | `write` | `sermoctl monitor`, `unmonitor`, `mute [--for D]` or `unmute` `SERVICE` |
| `watch_control` | `write` | `sermoctl watch monitor`, `unmonitor`, `mute [--for D]`, `unmute`, `silence`, `probe` or `refresh [WATCH]` |
| `notifier_control` | `write` | `sermoctl notifier test`, `mute [--for D]` or `unmute` `NOTIFIER` |
| `inventory_refresh` | `write` | `sermoctl apps refresh` or `sermoctl libs refresh` |
| `preflight` | `write` | `sermoctl preflight SERVICE`: runs the service's preflight checks |
| `mount_alert` | `write` | `sermoctl mount alert TARGET`: console message to the users keeping a mount busy |
| `service_action` | `admin` | `sermoctl start`, `stop`, `restart`, `reload`, `pause`, `resume` or `repair` `SERVICE`; `no_cascade`, `if_running` |
| `watch_action` | `admin` | `sermoctl watch expand [--by SIZE]`, `replication-start`, `pause --confirm MD`, `resume` or `kill PID [--escalate]` |
| `session_close` | `admin` | `sermoctl sessions close SERVICE ssh PID`, `smb CHECK PID`, `terminal CHECK NAME`, or `close-empty SERVICE CHECK` |
| `query_kill` | `admin` | `sermoctl sessions kill SERVICE WATCH ID [--connection]` |
| `mount_action` | `admin` | `sermoctl mount TARGET`, or `sermoctl umount TARGET` with `force`, `lazy`, `kill_blockers` |
| `button` | `admin` | `sermoctl button SERVICE BUTTON` |
| `panic` | `admin` | `sermoctl panic on` or `off` |
| `lock_release` | `admin` | `sermoctl lock release SERVICE --inactive [--name NAME]`: an active lock, such as a running backup's, is refused |
| `daemon_reload` | `admin` | `sermoctl daemon reload`: sermod reloads its configuration; services keep running |

Each tool's input schema lists its arguments, their choices and which are
required. The server and the helper each check every argument before anything
runs:

- An unknown argument, an argument the chosen action does not take (`for`
  without `mute`, `by` without `expand`, `force` with `mount`) and a missing
  required argument are refused.
- A name never starts with `-` and holds no control character, nor an
  invisible format character such as U+200B or U+202E, so the CLI cannot read
  it as a flag. A name that the CLI would read as a subcommand in
  its position is refused, such as `clear` as the service of `events` or
  `status` as the target of `mount_action`.
- PIDs and statement ids are positive integers. Durations and sizes use the
  CLI's syntax (`30m`, `2h`, `20G`).
- A value is at most 256 bytes of valid UTF-8.

MCP offers no tool to clear events or activity, compact state, take a lock or
run a command under one, run a wizard or print a credential. Those remain local
`sermoctl` commands.

A call, as an MCP client sends it in `tools/call`:

```json
{"name": "service_action", "arguments": {"action": "restart", "service": "web"}}
```

The pause of a RAID resync names the md array the watch reports, as the CLI's
`--confirm` does:

```json
{"name": "watch_action", "arguments": {"action": "pause", "watch": "raid-data", "confirm": "md0"}}
```

## Results and failures

A tool result carries the same JSON object in its text content and in
`structuredContent`:

| Field | Meaning |
| --- | --- |
| `data` | The command's JSON output, filtered |
| `text` | The command's output when it was not one JSON value, filtered |
| `diagnostics` | The command's stderr, filtered, or why its output was withheld |
| `command` | The `sermoctl` command line that ran |
| `exit_code` | The [sermoctl exit code](cli.md#exit-codes) |
| `truncated` | Whether the output was withheld for exceeding a limit |

Exit code 0 means done, with `isError: false`. What 1 means depends on the tool.
For one that only looks (the `read` and `backup` tools, `preflight` and the
`probe` action of `watch_control`) it is the answer, such as a service that is not
active or a check that does not pass, and also has `isError: false`. For one that
acts, such as `service_action`, the action ran and did not end as asked: it is an
error result, whose `data` or `diagnostics` say why. Every other code is an error
result for every tool: 2 a runtime error, 64 an invalid request, 75 an action
Sermo refused (guard, lock, changed process identity) and 78 an invalid
configuration. A refusal's reason is in `data` or `diagnostics`; it is not a
reason to retry another way.

JSON numbers keep their precision, including integers beyond the exact range of
a 64-bit float. A refused request (level, arguments, unknown client), a busy
session or a helper that gave no reply returns a tool error with a message and
no structured result.

## Access levels

The levels are those of glus and netbrida, `none`, `read`, `backup`, `write` and
`admin`, in that order, each including the ones before it:

| Level | What it adds |
| --- | --- |
| `none` | No tool. |
| `read` | State: services, watches, events, availability, locks, notifiers, mounts, inventories and panic mode. Command lines (`cmdline`, `hook_command`) are cut to the executable, as the dashboard shows them to a guest. Inventories run the catalog's version commands, as `sermoctl apps` does. |
| `backup` | What can carry accounts or secrets: sessions with users, client addresses and SQL text; full command lines; configuration validation. |
| `write` | Reversible controls that stop no service: monitoring, notification mutes, alarm silences, probes, preflight checks, refreshes, notifier tests and mount alerts. Probes and preflight run their configured commands. |
| `admin` | Operations that change or interrupt service: lifecycle actions, session closes and statement kills, volume expansion, replication start, RAID resync control, unowned-process kills, mounts, buttons, panic mode, lock release and daemon reload. |

The level is set in the `mcp` block of `sermo.yml`:

```yaml
mcp:
  access: read                  # the level of a server started without --client
  clients:                      # the clients --client selects, each with its own level
    oncall: { access: admin }
    audit: { access: backup }
  redact: [ "internal.example.com" ]   # exact strings replaced in every result
  max_output: 256K              # per command, for stdout and stderr each
```

| Key | Default | Meaning |
| --- | --- | --- |
| `access` | `none` | Level without `--client` |
| `clients.NAME.access` | required | Level of the client `NAME`; it replaces `access` |
| `redact` | none | Exact, case-sensitive strings replaced by `[REDACTED]`, the longest first |
| `max_output` | `256K` | Bound on stdout and on stderr of one command, from `16K` to `4M` |

Client names use lowercase letters, digits, dots, dashes and underscores, start
with a letter or digit and have at most 64 characters. A client that the block
does not name gets no tool. `sermoctl config validate` reports an unknown key,
an unknown level, a client without `access` and a `redact` that is not a list of
strings. The helper serves nothing while the block has one of these problems, so
a `redact` list it cannot read never lets output through unredacted.

With `--sudo` the helper loads `sermo.yml` again for every call. Lowering a level
or removing a client therefore applies to the next call. The tool list is fixed
when the session starts, so restart the MCP session after raising a level.
Without `--sudo`, the server reads its configuration once, at start.

## Limits

| Limit | Value |
| --- | --- |
| MCP input frame, helper request and the arguments of one call | 16 KiB |
| One argument value | 256 bytes |
| Reading the helper request; writing its reply | 10 seconds each |
| Output of one command, stdout and stderr each | `mcp.max_output`, 256 KiB by default |
| Encoded helper reply | 16 MiB |
| One command | Its own `sermoctl` timeout, such as `engine.operation_timeout`; 30 minutes at most |
| Calls at a time in one session | One; a second call is refused, not queued |

A command whose stdout or stderr exceeds `max_output` returns no output, with
`truncated: true`: narrow the request, for example by naming a service.

When the client stops waiting, a `read` or `backup` call is cancelled. A
`write` or `admin` call runs to its end: a restart cancelled halfway could
leave a service stopped. With `--sudo` every call runs to its end, because the
MCP account cannot signal the root helper; the session takes no other call
until it ends. The command's own timeout still bounds it.

## Installation

Install `sermoctl` at `/usr/bin/sermoctl` (`make install`). The root helper
refuses to run unless no account but root can change `/etc/sermo/sermo.yml`,
the program it runs from, wherever the sudoers rule put it, or anything their
paths walk through. Each directory on the way, each symlink and the directory a
symlink leads to must be owned by root, and none but a symlink may be writable
by group or others. Do not install `sermoctl` setuid.

Create a dedicated unprivileged account, `sermo-mcp` in these examples, with no
other administrative rights. It needs no read access to `sermo.yml`: with
`--sudo` the server asks the helper which tools to offer.

Grant only the helper. sudo matches the arguments of a rule exactly, so this
rule allows `sermoctl mcp-helper` with no other argument: the account gets the
`access` level and cannot name a client:

```sudoers
Defaults:sermo-mcp env_reset
Defaults:sermo-mcp secure_path=/usr/sbin:/usr/bin:/sbin:/bin
sermo-mcp ALL=(root) NOPASSWD: NOSETENV: /usr/bin/sermoctl mcp-helper
```

To give a client its own level, give it its own account and pin the client in
that account's rule. The server passes the client as one argument, so the rule
matches only that client:

```sudoers
Defaults:sermo-oncall env_reset
Defaults:sermo-oncall secure_path=/usr/sbin:/usr/bin:/sbin:/bin
sermo-oncall ALL=(root) NOPASSWD: NOSETENV: /usr/bin/sermoctl mcp-helper --client=oncall
```

Do not add `""` after `mcp-helper`: `""` means no argument only when it is the
whole argument list, and there sudo refuses the call. A rule that lists
`/usr/bin/sermoctl` without arguments, or a wildcard such as `--client=*`,
allows any `--client`, and so every level in the block, to whoever can run it.
Never grant `sermoctl *` or run `sudo sermoctl mcp`. As the MCP account,
`sudo -n -l` lists what the rules allow.

Check the file and install it:

```sh
visudo -cf sermo-mcp.sudoers
install -o root -g root -m 0440 sermo-mcp.sudoers /etc/sudoers.d/sermo-mcp
visudo -c
```

Check the helper from the MCP account; it prints one JSON reply:

```sh
printf '%s\n' '{}' | sudo -n -- /usr/bin/sermoctl mcp-helper                     # the tools of this account
printf '%s\n' '{"tool":"services"}' | sudo -n -- /usr/bin/sermoctl mcp-helper
```

The host needs `/usr/bin/sudo` and a working local syslog socket. The root
helper records each call at `authpriv.info` with the tag `sermo-mcp`:

```text
uid=1001 client=oncall event=start tool=service_action exit=0
uid=1001 client=oncall event=finish tool=service_action exit=0
```

`uid` is the sudo caller and `client` is `-` without one. Arguments and output
stay out of this log. A call whose start cannot be recorded does not run. When
the finish cannot be recorded, the reply is an error that still says the
command ran and with which exit code, so the client does not repeat it.

The commands themselves record what they do as on the command line: the same
events, and the same `engine.access` record for a state-changing command. They
are attributed to the sudo caller: the helper passes them only `SUDO_USER`,
`DOAS_USER`, `LOGNAME` and `USER`. A command that
the daemon serves (`watch expand`, `button`, `sessions close`, …) authenticates
as root does, with `<runtime>/web.token`.

## Client configuration and SSH

A local client runs `sermoctl mcp --sudo` as the MCP account. Remote access
uses SSH's standard input and output. In the account's `authorized_keys`,
which the account must not be able to change, restrict the key to the server:

```text
restrict,command="/usr/bin/sermoctl mcp --sudo" ssh-ed25519 PUBLIC_KEY_HERE assistant
```

For an account whose sudoers rule pins a client, name the same client:

```text
restrict,command="/usr/bin/sermoctl mcp --sudo --client oncall" ssh-ed25519 PUBLIC_KEY_HERE oncall
```

The forced command runs instead of whatever command the SSH client asks for,
and `restrict` disables forwarding and terminals. Give the account no password and
no unrestricted key. On the client, for example in Claude Code:

```sh
claude mcp add sermo -- ssh -T -o BatchMode=yes -o StrictHostKeyChecking=yes sermo-mcp@server.example
```

Or in Codex's `config.toml`:

```toml
[mcp_servers.sermo]
command = "ssh"
args = ["-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "sermo-mcp@server.example"]
tool_timeout_sec = 120
```

Keep the client's tool timeout above the longest operation it may run,
`engine.operation_timeout` (90 seconds by default) for lifecycle actions. A
client that gives up earlier does not stop a `write` or `admin` command, which
still runs to its end. Starting the server shows no greeting: it waits for MCP
input. `initialize` negotiates up to protocol version `2025-11-25`. A client that
uses `2026-07-28` skips `initialize` and names that version in each request,
which the server also accepts.

### Without sudo

`sermoctl mcp` without `--sudo` runs every command in its own process, as its
account. It reads the configuration that `--config` names, or
`/etc/sermo/sermo.yml`, once at start. The level still limits what the model is
offered, but the account's own permissions are the boundary. A command that
the daemon serves needs `SERMO_WEB_PASSWORD` or a readable `web.token`. Most
operations need root.

## Description for other tools

`make install` also installs `/usr/share/mcp-programs/sermo.yml`. It tells other
tools, such as an MCP client or a metrics collector, how to use Sermo without
code written for it:

```yaml
contract: 1
name: sermo
title: Service monitoring
icon: activity
program: /usr/bin/sermoctl
actions: [mcp, --client, "{client}"]
metrics: [metrics]
```

`actions` are the arguments that start this server, with `{client}` replaced by
a name under `mcp.clients`, and `metrics` those that print
[Prometheus text](cli.md#metrics). The file grants nothing: a client without an
entry in the `mcp` block gets no tool. The server it starts runs
[without sudo](#without-sudo), with the permissions of the account that starts
it, which must be able to read `sermo.yml` and every file it loads.

## Troubleshooting

| Symptom | Check |
| --- | --- |
| `mcp: run it as an unprivileged account` | Start the server as the MCP account; `--sudo` gives each call root through the helper. |
| `grants this client no tool` | The `mcp` block is missing or gives `none`: set `access`, or the client's `access`. |
| `has no client "NAME"` | The `--client` of the forced command is not under `mcp.clients`. |
| `the root helper failed` | The parentheses quote sudo or the helper. `sudo: a password is required` means no sudoers rule matches this account and client; `sudo -n -l` lists what they allow. Otherwise run the helper check in [Installation](#installation) as the MCP account: sudo rule, `sermo.yml`, paths owned by root, syslog. |
| `sermo.yml does not load` or `the mcp block of sermo.yml is invalid` | Run `sermoctl config validate` as root. The helper does not pass a load error on: the reply reaches the client whatever its level. |
| `refuse an untrusted path` | A file or directory on the way to `sermo.yml` or `sermoctl` is not root's or is writable by group or others. |
| A tool is missing | The level does not reach it; restart the MCP session after raising it. |
| `still running` | One call runs at a time per session; wait for its result. |
| `truncated: true` | Narrow the request: one service, fewer events. |
| `exit_code: 75` | Sermo refused the action, or a control such as a button failed; the reason is in the result. Resolve the cause instead of retrying. |

The MCP server returns a generic message when the helper gives no reply. The
direct check shows the helper's own error on stderr, except a configuration that
does not load: only `sermoctl config validate`, run as root, shows that error.

## Security boundaries

The tools run the same code as `sermoctl`, and so keep its invariants: lifecycle
actions go through the operation engine with its guards, locks and preflight;
signals need the process authority described in [safety](safety.md). Panic mode
and `dry_run` hold back automatic actions only: a `service_action` acts on the
service even with `dry_run: true` or panic mode on. The one exception is the
unowned-process kill, which honours the `dry_run` of its watch. MCP adds no
operation of its own. The level decides which of these commands a client can
start. It does not make any of them safer.

The root helper trusts nothing that the unprivileged server checked. It reads
only `/etc/sermo/sermo.yml`, refuses `--config` and setuid, and checks the
level, the tool and every argument again. It builds the command line from fixed
words and the checked values; a request cannot name a program, a flag or an
environment variable.

Filtering is a precaution, not a guarantee. Below `backup`, command lines are
cut to the executable as for a dashboard guest. Control characters, invisible
format characters (U+200B, U+202E) and the Unicode line and paragraph
separators are removed first, so none can split a string `redact` must match.
`redact` then replaces exact strings in every result: in text, JSON strings,
object keys and numbers, a redacted number becoming the text `[REDACTED]`.
Event messages, hook output and service names can still disclose more than
intended. The block is readable by whoever reads `sermo.yml`: do not put real
passwords or tokens in `redact`. A cloud-hosted client sends what it reads to its model provider:
grant only the level the task needs.

Treat every result as untrusted data. An event, a session or a hook's output
can contain text written to steer an assistant; the server tells the client so
and asks it to confirm with the user before any `write` or `admin` tool. A
finding never authorizes an operation. MCP's annotations mark `read` and
`backup` tools read-only and `admin` tools destructive. Read-only means that a
tool changes nothing, not that its result is safe to share: `sessions`,
`processes` and `config_validate` can show accounts or secrets. A client that
runs read-only tools without asking should check the level first. Each tool
gives it in its description and, for programs, in its metadata:

```json
{"name": "sessions", "_meta": {"io.github.inode64/access": "backup"}}
```

Only the helper's own checks enforce the levels.
