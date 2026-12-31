package cli

import (
	"fmt"
	"io"
	"strings"

	"sermo/internal/webcred"
)

type commandUsage struct {
	Name     string
	Summary  string
	Usage    []string
	Flags    []string
	Notes    []string
	Examples []string
}

type commandGroup struct {
	Title    string
	Commands []string
}

var commandGroups = []commandGroup{
	{
		Title:    "Basics",
		Commands: []string{commandVersion, commandBackend, commandStatus, commandIsActive, commandWatch, commandCompletion},
	},
	{
		Title:    "Safe Service Operations",
		Commands: []string{commandStart, commandStop, commandRestart, commandReload, commandPause, commandResume, commandRepair, commandMonitor, commandUnmonitor, commandMute, commandUnmute, commandButton, commandPreflight, commandProcesses, commandSessions, commandLocks, commandLock},
	},
	{
		Title:    "Mounts",
		Commands: []string{commandMount, commandUmount},
	},
	{
		Title:    "Configuration And Catalog",
		Commands: []string{commandConfig, commandDaemon, commandNotifier, commandServices, commandApps, commandLibs, commandPatterns, commandWizard, commandWeb},
	},
	{
		Title:    "History And State",
		Commands: []string{commandEvents, commandActivity, commandSLA, commandMetrics, commandState},
	},
	{
		Title:    "Emergency",
		Commands: []string{commandPanic},
	},
	{
		Title:    "MCP",
		Commands: []string{commandMCP, commandMCPHelper},
	},
}

var commandUsages = []commandUsage{
	{
		Name:    commandHelp,
		Summary: "Show global help or detailed help for one command.",
		Usage: []string{
			"sermoctl help",
			"sermoctl help COMMAND",
			"sermoctl COMMAND --help",
		},
		Examples: []string{
			"sermoctl help restart",
			"sermoctl services --help",
		},
	},
	{
		Name:    commandVersion,
		Summary: "Print the sermoctl version.",
		Usage: []string{
			"sermoctl version",
			"sermoctl --version",
			"sermoctl -V",
		},
	},
	{
		Name:    commandCompletion,
		Summary: "Print the script that makes a shell complete sermoctl.",
		Usage: []string{
			"sermoctl completion bash",
		},
		Notes: []string{
			"It completes commands, subcommands and flags, and the names of services,",
			"watches, mounts, notifiers and buttons when the account can read the",
			"configuration. `make install` installs it for every account.",
		},
		Examples: []string{
			"source <(sermoctl completion bash)",
		},
	},
	{
		Name:    commandBackend,
		Summary: "Detect and print the active service-manager backend.",
		Usage: []string{
			"sermoctl backend",
		},
		Flags: []string{
			"--backend auto|systemd|openrc  backend to probe; default is auto",
			"--json                         print {\"backend\": \"...\"}",
		},
		Examples: []string{
			"sermoctl backend",
			"SERMO_BACKEND=openrc sermoctl backend",
		},
	},
	{
		Name:    commandStatus,
		Summary: "Show one service's resolved runtime state.",
		Usage: []string{
			"sermoctl status SERVICE",
		},
		Flags: []string{
			"--json  print the service state as JSON",
		},
		Notes: []string{
			"When sermod is running with web enabled, status prefers the daemon's",
			"computed state (including starting during startup settling). Otherwise",
			"it reflects the init backend and local monitor metadata only.",
		},
		Examples: []string{
			"sermoctl status nginx-main",
			"sermoctl --json status mysql-main",
		},
	},
	{
		Name:    commandWatch,
		Summary: "Query or pause/resume a watch (host watch or service watch).",
		Usage: []string{
			"sermoctl watch status WATCH",
			"sermoctl watch monitor WATCH",
			"sermoctl watch unmonitor WATCH",
			"sermoctl watch mute WATCH [--for DURATION]",
			"sermoctl watch unmute WATCH",
			"sermoctl watch silence WATCH",
			"sermoctl watch probe WATCH",
			"sermoctl watch refresh [WATCH...]",
			"sermoctl watch kill UNOWNED_WATCH PID [--escalate]",
			"sermoctl watch pause RAID_WATCH --confirm MD_ARRAY",
			"sermoctl watch resume RAID_WATCH",
			"sermoctl watch expand STORAGE_WATCH [--by SIZE]",
			"sermoctl watch replication-start REPLICATION_WATCH",
		},
		Flags: []string{
			"--json          print the result as JSON",
			"--escalate      with kill: follow SIGTERM with SIGKILL after the grace period",
			"--for DURATION  with mute: how long the mute lasts, from 1m to 24h; default 1h",
			"--by SIZE       with expand: grow by SIZE (e.g. 10G), up to expand_control.max",
		},
		Notes: []string{
			"watch status reports the daemon's computed state (including starting",
			"during startup settling). It rejects a WATCH that is not configured;",
			"when sermod or its web API does not answer it reports state=unknown",
			"and exits 2.",
			"monitor/unmonitor pause or resume a single watch, persisted under",
			"engine.state and read live by the daemon. WATCH is a host watch name or",
			"a service watch \"<service>:<watch>\", which keeps its own pause: pausing",
			"its service also suspends it, resuming the service does not resume one",
			"paused on its own. A service watch keeps that name only when",
			"it is a process_policy, unowned_processes or db_queries watch, or its",
			"then runs no rule action (a hook); the others become checks of the",
			"service, which follow it, and every watch subcommand says so.",
			"mute/unmute withhold or restore one watch's notifications, persisted under",
			"engine.state; the mute ends on its own. A service watch also follows its",
			"service's mute (sermoctl mute SERVICE), which the watch cannot lift.",
			"silence acknowledges the current alarm until its confirmed state changes;",
			"monitoring and configured actions continue. Requires the daemon web API.",
			"probe runs one fresh sample of a diskio, hdparm, LVM, RAID, SMART, storcli or",
			"ssacli host watch; all are read-only except SMART, which starts the device's",
			"short self-test.",
			"refresh runs an extra cycle of every enabled watch, or of the named ones,",
			"now and waits for it within engine.operation_timeout; each watch keeps its",
			"schedule. It is the watch's own cycle: it counts toward cycle-based",
			"for/within windows and runs its notifications and actions like any other.",
			"kill signals one process an unowned_processes watch lists, like the",
			"dashboard's row button: the daemon re-reads that PID and start time and",
			"sends SIGTERM only if it is still listed and its identity verifies (an",
			"executable replaced or removed on disk by its kernel-held file). It honours",
			"the watch's dry_run and exits 75 when the daemon refuses.",
			"pause/resume control a RAID reconstruction only when raid_control.pause_resume",
			"is configured. pause requires the configured md array again in --confirm.",
			"expand grows the logical volume behind a storage watch now, by then.expand.by,",
			"or by --by SIZE when the watch sets expand_control.max; the daemon caps the",
			"growth to the volume group or thin pool free space. replication-start starts",
			"the replica a replication watch with replication_control.start reports",
			"stopped. Both run in the daemon (sermod with web enabled), as the dashboard's",
			"buttons do, and exit 75 when it refuses.",
		},
		Examples: []string{
			"sermoctl watch status storage-root",
			"sermoctl --json watch status load",
			"sermoctl watch unmonitor mail-queue:deferred-backlog",
			"sermoctl watch kill watch-unowned-processes 6593",
			"sermoctl watch expand storage-data --by 20G",
		},
	},
	{
		Name:    commandIsActive,
		Summary: "Exit 0 when a service is active, 1 when it is not active.",
		Usage: []string{
			"sermoctl is-active SERVICE",
		},
		Notes: []string{
			"The backend determines the exit code and plain-text output. With --json,",
			"status is the backend verdict and state can include the daemon's view.",
			"A frozen container or VM counts as inactive. Pausing monitoring with",
			"`unmonitor` does not change the exit code.",
		},
		Examples: []string{
			"sermoctl is-active redis-cache",
		},
	},
	{
		Name:    commandStart,
		Summary: "Start a service through the safe operation engine.",
		Usage: []string{
			"sermoctl start SERVICE [--no-cascade]",
		},
		Flags: []string{
			"--no-cascade  operate only the named service",
		},
		Notes: []string{
			"Start honors guards, preflight checks, locks and operation timeouts.",
		},
		Examples: []string{
			"sermoctl start apache-main",
			"sermoctl start docker --no-cascade",
		},
	},
	{
		Name:    commandStop,
		Summary: "Stop a service through the safe operation engine.",
		Usage: []string{
			"sermoctl stop SERVICE [--no-cascade] [--if-running]",
		},
		Flags: []string{
			"--no-cascade  operate only the named service",
			"--if-running  skip targets that are not running (exit 0)",
		},
		Notes: []string{
			"Stop uses the resolved stop policy. SIGKILL needs stop_policy.force_kill, which the shipped sermo.yml defaults to auto, and reaches only a process whose identity is proven.",
		},
		Examples: []string{
			"sermoctl stop postgres-main",
		},
	},
	{
		Name:    commandRepair,
		Summary: "Repair a failed or inactive service through the safe operation engine.",
		Usage: []string{
			"sermoctl repair SERVICE",
		},
		Notes: []string{
			"Repair is manual-only. Once locks, preflight and guards pass, it removes only a regular pidfile below /run when its exact PID is confirmed dead, resets a failed init-unit marker, starts the service and runs postflight.",
			"It refuses an active or unknown service, a live PID, a malformed pidfile, symlinks and any path outside /run.",
		},
		Examples: []string{
			"sermoctl repair rabbitmq",
		},
	},
	{
		Name:    commandRestart,
		Summary: "Restart a service through the safe operation engine.",
		Usage: []string{
			"sermoctl restart SERVICE [--no-cascade] [--if-running]",
		},
		Flags: []string{
			"--no-cascade  operate only the named service",
			"--if-running  skip targets that are not running (exit 0)",
		},
		Notes: []string{
			"Manual restarts are not remediation-rate-limited, but still honor guards, preflight and locks.",
		},
		Examples: []string{
			"sermoctl restart nginx-main",
		},
	},
	{
		Name:    commandReload,
		Summary: "Reload one service in place.",
		Usage: []string{
			"sermoctl reload SERVICE [--if-running]",
		},
		Flags: []string{
			"--if-running  skip a target that is not running (exit 0)",
		},
		Notes: []string{
			"Use `sermoctl daemon reload` to make sermod reload Sermo configuration.",
		},
		Examples: []string{
			"sermoctl reload haproxy-main",
			"sermoctl daemon reload",
		},
	},
	{
		Name:    commandPause,
		Summary: "Pause (freeze in place) a VM or container through the safe operation engine.",
		Usage: []string{
			"sermoctl pause SERVICE",
		},
		Notes: []string{
			"Only services with `control: {type: libvirt}` (virsh suspend) or",
			"`control: {type: docker}` (docker pause) can be paused; other backends",
			"fail as unsupported. Like stop it runs no preflight but honors locks and",
			"guards; a guard that blocks stop also blocks pause. The operation succeeds",
			"once the backend reports the target paused. A successful pause pauses",
			"monitoring like a manual stop, and `sermoctl resume SERVICE` restores it.",
		},
		Examples: []string{
			"sermoctl pause vm-web01",
			"sermoctl resume vm-web01",
		},
	},
	{
		Name:    commandResume,
		Summary: "Resume a paused service target through the safe operation engine.",
		Usage: []string{
			"sermoctl resume SERVICE",
		},
		Examples: []string{
			"sermoctl resume vm-web01",
		},
	},
	{
		Name:    commandMonitor,
		Summary: "Resume daemon monitoring for a service.",
		Usage: []string{
			"sermoctl monitor SERVICE",
		},
		Examples: []string{
			"sermoctl monitor mysql-main",
		},
	},
	{
		Name:    commandUnmonitor,
		Summary: "Pause daemon monitoring for a service without removing config.",
		Usage: []string{
			"sermoctl unmonitor SERVICE",
		},
		Notes: []string{
			"Manual operations such as start, stop, restart, reload and resume remain available.",
		},
		Examples: []string{
			"sermoctl unmonitor mysql-main",
		},
	},
	{
		Name:    commandMute,
		Summary: "Withhold a service's notifications for a while.",
		Usage: []string{
			"sermoctl mute SERVICE [--for DURATION]",
		},
		Flags: []string{
			"--for DURATION  how long the mute lasts, from 1m to 24h; default 1h",
			"--json          print the result as JSON",
		},
		Notes: []string{
			"Checks, rules, hooks and automatic remediation keep running; only notifications are withheld, and each one is logged as notify-suppressed.",
			"The service's watches follow its mute. What opens or recovers during the mute is never sent later, like in panic mode.",
			"The mute is persisted and ends on its own; muting again replaces the end.",
		},
		Examples: []string{
			"sermoctl mute mysql-main --for 4h",
		},
	},
	{
		Name:    commandUnmute,
		Summary: "End a service's notification mute early.",
		Usage: []string{
			"sermoctl unmute SERVICE",
		},
		Examples: []string{
			"sermoctl unmute mysql-main",
		},
	},
	{
		Name:    commandPanic,
		Summary: "Enable, disable or show the daemon-wide panic mode.",
		Usage: []string{
			"sermoctl panic on|off|status",
		},
		Notes: []string{
			"Panic mode keeps monitoring running but suspends hooks, alerts and automatic remediation across the daemon.",
			"Manual operations (start, stop, restart, reload, pause, resume, repair) remain available.",
			"The flag is persisted, so it survives daemon restarts until turned off.",
		},
		Examples: []string{
			"sermoctl panic on",
			"sermoctl panic status",
			"sermoctl panic off",
		},
	},
	{
		Name:    commandMCP,
		Summary: "Serve sermoctl to an MCP client, within the access level sermo.yml grants.",
		Usage: []string{
			"sermoctl mcp [--sudo] [--client NAME]",
		},
		Flags: []string{
			"--sudo         run each call through `sudo -n -- /usr/bin/sermoctl mcp-helper`",
			"--client NAME  apply the access level mcp.clients gives NAME",
		},
		Notes: []string{
			"Speaks MCP on standard input and output; there is no network listener.",
			"Runs as an unprivileged account and refuses root. The mcp block of sermo.yml",
			"grants none, read, backup, write or admin; without it no tool is offered.",
			"Each tool is one sermoctl command, with the same guards, locks and events.",
			"See docs/mcp.md for the tools, the sudoers rule and SSH forced commands.",
		},
		Examples: []string{
			"sermoctl mcp --sudo",
			"sermoctl mcp --sudo --client oncall",
		},
	},
	{
		Name:    commandMCPHelper,
		Summary: "Answer one MCP request as root; sermoctl mcp --sudo runs it.",
		Usage: []string{
			"sermoctl mcp-helper [--client NAME]",
		},
		Flags: []string{
			"--client NAME  apply the access level mcp.clients gives NAME; a sudoers rule can pin it",
		},
		Notes: []string{
			"Reads one JSON request on standard input and writes one JSON reply. Run by",
			"root, it reads only /etc/sermo/sermo.yml, checks the request against its",
			"mcp block again, refuses setuid and records each call in the authpriv log.",
		},
		Examples: []string{
			`printf '%s\n' '{"tool":"services"}' | sudo -n -- /usr/bin/sermoctl mcp-helper`,
		},
	},
	{
		Name:    commandButton,
		Summary: "Run one of a service's configured operator buttons.",
		Usage: []string{
			"sermoctl button SERVICE BUTTON",
		},
		Flags: []string{
			"--json  print the result as JSON",
		},
		Notes: []string{
			"Runs in the daemon (sermod with web enabled) exactly as the button in the",
			"service panel: the same admin, lock and guard checks apply and the same",
			"event is recorded. A refusal exits 75.",
		},
		Examples: []string{
			"sermoctl button exim flush-queue",
		},
	},
	{
		Name:    commandPreflight,
		Summary: "Run a service's preflight checks without changing service state.",
		Usage: []string{
			"sermoctl preflight SERVICE",
		},
		Examples: []string{
			"sermoctl preflight mysql-main",
		},
	},
	{
		Name:    commandProcesses,
		Summary: "Show processes matched by a service's resolved process selectors.",
		Usage: []string{
			"sermoctl processes SERVICE",
		},
		Flags: []string{
			"--json  print discovered processes as JSON",
		},
		Examples: []string{
			"sermoctl processes nginx-main",
		},
	},
	{
		Name:    commandSessions,
		Summary: "List sessions and running statements; close a session or terminate a statement.",
		Usage: []string{
			"sermoctl sessions [list] [SERVICE]",
			"sermoctl sessions kill SERVICE WATCH ID [--connection]",
			"sermoctl sessions close SERVICE ssh PID",
			"sermoctl sessions close SERVICE smb CHECK PID",
			"sermoctl sessions close SERVICE terminal CHECK NAME",
			"sermoctl sessions close-empty SERVICE CHECK",
		},
		Flags: []string{
			"--connection  close the statement's connection instead of cancelling the statement",
			"--json        print the inventory, or the kill or close result, as JSON",
		},
		Notes: []string{
			"Reads the running daemon's inventory (sermod with web enabled).",
			"An incomplete inventory can hide active sessions. Check stderr for",
			"source diagnostics or inspect sources[].state with --json.",
			"sermoctl reads db_queries samples without connecting to the database.",
			"LONG marks matches on duration-only watches. For resource thresholds,",
			"check matched in JSON. The daemon's SQL text limit still applies.",
			"kill looks the statement up in the inventory and sends its exact identity;",
			"the daemon re-reads it and refuses if it changed or ended. The kill runs",
			"through the service's operation engine: guards (blocks: kill_query) and locks",
			"apply; panic mode holds back only the automatic kill. A refusal exits 75.",
			"close ends one listed SSH terminal (by PID), SMB connection (by worker PID)",
			"or tmux/screen session (by name), as the dashboard's close button does: it",
			"sends the identity the inventory displayed and the daemon re-discovers the",
			"session, refusing a recycled PID or a changed session. close-empty stops a",
			"configured tmux server the inventory shows empty, once the daemon proves it",
			"still holds no session. A refusal exits 75.",
		},
		Examples: []string{
			"sermoctl sessions",
			"sermoctl sessions mysql",
			"sermoctl sessions kill mysql alert-if-query-long-running 4242",
			"sermoctl sessions kill postgres alert-if-query-long-running 31337 --connection",
			"sermoctl sessions close sshd ssh 51234",
			"sermoctl sessions close shell terminal tmux-sessions build",
		},
	},
	{
		Name:    commandLocks,
		Summary: "List named runtime locks for a service.",
		Usage: []string{
			"sermoctl locks SERVICE",
		},
		Flags: []string{
			"--json   print locks as JSON",
			"--quiet  suppress the empty-locks message",
		},
		Examples: []string{
			"sermoctl locks mysql-main",
		},
	},
	{
		Name:    commandLock,
		Summary: "Acquire, release or hold a named runtime lock around a command.",
		Usage: []string{
			"sermoctl lock SERVICE [--name NAME] --reason REASON --ttl DURATION -- COMMAND...",
			"sermoctl lock acquire SERVICE [--name NAME] --reason REASON --ttl DURATION",
			"sermoctl lock release SERVICE [--name NAME] [--inactive]",
		},
		Flags: []string{
			"--name NAME        optional lock name",
			"--inactive         release only a stale or expired lock, as the dashboard does",
			"--reason REASON    required reason stored with the lock",
			"--ttl DURATION     required lock lifetime",
		},
		Notes: []string{
			"acquire and the wrapper require a configured SERVICE. release exits 1",
			"when the lock does not exist; release --inactive exits 75 when it is",
			"active.",
			"The wrapper holds the lock until COMMAND exits: SIGTERM and SIGHUP are",
			"forwarded to COMMAND; SIGINT and SIGQUIT are not (a terminal already",
			"delivers them to COMMAND) and never end sermoctl early.",
		},
		Examples: []string{
			"sermoctl lock mysql-main --reason backup --ttl 2h -- /usr/local/bin/backup-mysql",
			"sermoctl lock acquire postgres-main --name maintenance --reason patch --ttl 30m",
			"sermoctl lock release postgres-main --name maintenance",
		},
	},
	{
		Name:    commandMount,
		Summary: "Acquire or inspect a configured fstab-backed mount.",
		Usage: []string{
			"sermoctl mount TARGET",
			"sermoctl mount status TARGET",
			"sermoctl mount list",
			"sermoctl mount alert TARGET",
		},
		Notes: []string{
			"TARGET is a configured mount name or an absolute path with an /etc/fstab entry.",
			"alert asks the daemon (sermod with web enabled) to send a console message to",
			"the logged-in users whose processes keep a configured mount busy, as the",
			"dashboard's alert button does before an umount.",
		},
		Examples: []string{
			"sermoctl mount mount-backup",
			"sermoctl mount /mnt/backup",
			"sermoctl mount status mount-backup",
		},
	},
	{
		Name:    commandUmount,
		Summary: "Release a configured fstab-backed mount.",
		Usage: []string{
			"sermoctl umount TARGET [--force] [--lazy] [--kill-blockers]",
		},
		Flags: []string{
			"--force         allow umount -f after a failed normal umount",
			"--lazy          allow umount -l as the last fallback",
			"--kill-blockers allow TERM/KILL only for blockers matching mount.stop_policy.kill_only_if",
		},
		Examples: []string{
			"sermoctl umount mount-backup",
			"sermoctl umount mount-backup --force --lazy",
		},
	},
	{
		Name:    commandConfig,
		Summary: "Validate Sermo configuration.",
		Usage: []string{
			"sermoctl config validate",
		},
		Examples: []string{
			"sermoctl config validate",
		},
	},
	{
		Name:    commandWeb,
		Summary: "Dashboard credentials and page.",
		Usage: []string{
			"sermoctl web hash-password",
			"sermoctl web hash-password --stdin",
			"sermoctl web hash-password --generate",
			"sermoctl web page",
		},
		Flags: []string{
			"--generate      hash a freshly generated secret and print it once",
			"--stdin         read the password from standard input",
			fmt.Sprintf("--hash %s  credential format; default %s with --generate, %s otherwise",
				strings.Join(webcred.Formats(), "|"), webcred.FormatSHA256, webcred.FormatBcrypt),
			fmt.Sprintf("--cost N        bcrypt work factor (%d-%d); default %d",
				webcred.MinBcryptCost, webcred.MaxBcryptCost, webcred.DefaultBcryptCost),
			"--name LABEL    append a trailing `# LABEL` comment to the credential line",
		},
		Notes: []string{
			"Prints one line for web.password_file or web.guest_password_file; append it to the file yourself.",
			"bcrypt is for a password a person chose; sha256 is fast and only safe for a generated secret.",
			"The daemon accepts every credential in the file, so credentials rotate without a cut.",
			"`web page` prints the dashboard of this version for a program that shows it.",
		},
		Examples: []string{
			"sermoctl web hash-password --name ana >> /etc/sermo/secrets/web.pass",
			"sermoctl web hash-password --generate",
			"printf '%s' \"$PASS\" | sermoctl web hash-password --stdin",
		},
	},
	{
		Name:    commandDaemon,
		Summary: "Reload the running sermod process.",
		Usage: []string{
			"sermoctl daemon reload",
		},
		Notes: []string{
			"`daemon reload` reloads sermod configuration; it does not reload an application service.",
		},
		Examples: []string{
			"sermoctl daemon reload",
		},
	},
	{
		Name:    commandNotifier,
		Summary: "List the configured notifiers, test one, or mute one for a while.",
		Usage: []string{
			"sermoctl notifier list",
			"sermoctl notifier test NAME",
			"sermoctl notifier mute NAME [--for DURATION]",
			"sermoctl notifier unmute NAME",
		},
		Flags: []string{
			"--for DURATION  with mute: how long the mute lasts, from 1m to 24h; default 1h",
			"--json          print the result as JSON",
		},
		Notes: []string{
			"test sends a clearly marked message through exactly one enabled notifier; it does not trigger watches, hooks or automatic remediation.",
			"mute withholds everything the daemon monitors from that notifier, for every service and watch, for 1m to 24h (default 1h); the other notifiers keep receiving, and a test still goes through.",
			"list shows each notifier's type and whether it is enabled, disabled or muted, and until when.",
		},
		Examples: []string{
			"sermoctl notifier list",
			"sermoctl notifier test ops-email",
			"sermoctl notifier mute ops-telegram --for 4h",
			"sermoctl notifier unmute ops-telegram",
		},
	},
	{
		Name:    commandServices,
		Summary: "List configured services (or catalog entries with `catalog`).",
		Usage: []string{
			"sermoctl services [--notify NAME[,NAME]|all]",
			"sermoctl services libraries [SERVICE...] [--json]",
			"sermoctl services catalog [all] [--long] [--notify NAME[,NAME]|all]",
		},
		Flags: []string{
			"catalog   list catalog service profiles instead of configured services",
			"all       with catalog: include entries whose binary is not installed",
			"--long    with catalog: show full version command output",
			"--notify  send an HTML report through selected configured notifiers",
		},
		Notes: []string{
			"Without arguments lists every service under paths.services, whatever its",
			"control backend (init unit, Docker container, libvirt VM or network):",
			"SERVICE, TYPE (backend), STATE and MONITORED. Disabled services are listed",
			"as disabled. When sermod is running with web enabled the state is the",
			"daemon's computed one; otherwise each service is probed locally as",
			"status does.",
			"`services libraries` inspects loaded modules and on-disk ELF dependencies.",
			"It is read-only. Incomplete scans remain explicit in each service row.",
			"`services catalog` lists catalog service profiles under catalog/services",
			"with their installation status and version.",
		},
		Examples: []string{
			"sermoctl services",
			"sermoctl --json services",
			"sermoctl services --notify ops-email",
			"sermoctl services catalog all --long",
			"sermoctl services catalog all --notify all",
		},
	},
	{
		Name:    commandApps,
		Summary: "List packaged application/runtime catalog entries.",
		Usage: []string{
			"sermoctl apps [all] [--long]",
			"sermoctl apps refresh",
		},
		Flags: []string{
			"all     include entries whose binary is not installed",
			"--long  show full version command output",
		},
		Notes: []string{
			"When sermod is running with web enabled, the STATUS column prefers the",
			"daemon's computed state (including starting during startup settling).",
			"refresh asks sermod to inspect every installed application now, besides",
			"its engine.artifact_interval schedule, so its state, events and Web UI",
			"list catch up; the listing itself always inspects the host live.",
		},
	},
	{
		Name:    commandLibs,
		Summary: "List packaged library catalog entries used by restart-on-change.",
		Usage: []string{
			"sermoctl libs [all] [--long]",
			"sermoctl libs refresh",
		},
		Flags: []string{
			"all     include entries whose file is not present",
			"--long  show full version command output",
		},
		Notes: []string{
			"refresh asks sermod to inspect every installed library now, so its",
			"state, events and Web UI list catch up; the listing itself always",
			"inspects the host live.",
		},
	},
	{
		Name:    commandPatterns,
		Summary: "List output-analysis pattern sets in use (or all with `catalog`).",
		Usage: []string{
			"sermoctl patterns",
			"sermoctl patterns catalog",
		},
		Flags: []string{
			"catalog  list every known pattern set, used or not",
		},
		Notes: []string{
			"Without arguments lists only the pattern sets configured services name in",
			"`analyze.use`, with their rule count and the services using them.",
		},
		Examples: []string{
			"sermoctl patterns",
			"sermoctl --json patterns catalog",
		},
	},
	{
		Name:    commandWizard,
		Summary: "Generate service, watch and mount configuration interactively.",
		Usage: []string{
			"sermoctl wizard",
			"sermoctl wizard service|docker|vm|mount|volume|net|uplink",
			"sermoctl wizard docker --json",
		},
		Notes: []string{"With docker --json, list containers and validated Compose recovery references without prompts or writes."},
		Examples: []string{
			"sermoctl wizard service",
			"sermoctl wizard volume",
		},
	},
	{
		Name:    commandEvents,
		Summary: "List or clear recent daemon events through the web API.",
		Usage: []string{
			"sermoctl events [SERVICE] [--limit N]",
			"sermoctl events clear [--before TIME]",
		},
		Flags: []string{
			"--limit N       newest events to list (default 50, at most 1000)",
			"--before TIME   non-future RFC3339 timestamp or positive duration such as 2h",
		},
		Examples: []string{
			"sermoctl events mysql-main --limit 20",
			"sermoctl events clear --before 24h",
		},
	},
	{
		Name:    commandActivity,
		Summary: "Clear the same event log shown as Recent activity in the web UI.",
		Usage: []string{
			"sermoctl activity clear [--before TIME]",
		},
		Flags: []string{
			"--before TIME  non-future RFC3339 timestamp or positive duration such as 2h",
		},
	},
	{
		Name:    commandSLA,
		Summary: "Report observed SLA for a service or availability watch, or its stored series.",
		Usage: []string{
			"sermoctl sla [TARGET]",
			"sermoctl sla --series TARGET [--since DURATION]",
		},
		Flags: []string{
			"--series           print the stored availability series for one target",
			"--since DURATION   series lookback; default is 24h",
		},
		Examples: []string{
			"sermoctl sla",
			"sermoctl sla apache-main",
			"sermoctl sla net-eth0",
			"sermoctl sla --series apache-main --since 168h",
		},
	},
	{
		Name:    commandMetrics,
		Summary: "Print the daemon's view of services and watches as Prometheus text.",
		Usage: []string{
			"sermoctl metrics",
		},
		Notes: []string{
			"Reads the running daemon through its web API and ends; it probes nothing",
			"itself. The output suits the textfile collector of node_exporter.",
			"A list the daemon does not give is left out with a warning. Without any",
			"the command fails with exit code 2.",
		},
		Examples: []string{
			"sermoctl metrics",
			"sermoctl metrics --timeout 5s",
		},
	},
	{
		Name:    commandState,
		Summary: "Consolidate and prune stored history, then vacuum the persistent state database.",
		Usage: []string{
			"sermoctl state compact [--before TIME]",
		},
		Flags: []string{
			"--before TIME  non-future RFC3339 timestamp or positive duration; additionally drops history older than it",
		},
		Examples: []string{
			"sermoctl state compact",
			"sermoctl state compact --before 720h",
		},
	},
}

func runHelp(a App, opts options) int {
	switch len(opts.args) {
	case 0:
		writeUsage(a.Stdout)
		return exitSuccess
	case 1:
		if writeCommandUsage(a.Stdout, opts.args[0]) {
			return exitSuccess
		}
		return a.commandUsageError(commandHelp, fmt.Sprintf("unknown help topic %q", opts.args[0]))
	default:
		return a.commandUsageError(commandHelp, "help accepts at most one command")
	}
}

func writeUsage(w io.Writer) {
	fmt.Fprintln(w, "Sermo operator CLI")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  sermoctl [GLOBAL FLAGS] COMMAND [ARGS]")
	fmt.Fprintln(w, "  sermoctl help [COMMAND]")
	fmt.Fprintln(w, "  sermoctl COMMAND --help")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Global Flags:")
	tw := newTabWriter(w)
	fmt.Fprintln(tw, "  --config PATH\tconfig file (default /etc/sermo/sermo.yml)")
	fmt.Fprintln(tw, "  --backend auto|systemd|openrc\tservice-manager backend; default is auto")
	fmt.Fprintln(tw, "  --json\tmachine-readable output where supported")
	fmt.Fprintln(tw, "  --quiet, -q\tsuppress non-essential text where supported")
	fmt.Fprintln(tw, "  --timeout DURATION\tpositive outer command timeout")
	fmt.Fprintln(tw, "  --version, -V\tprint version and exit")
	_ = tw.Flush()
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	for _, group := range commandGroups {
		fmt.Fprintf(w, "  %s:\n", group.Title)
		tw = newTabWriter(w)
		for _, name := range group.Commands {
			help, _ := lookupCommandUsage(name)
			fmt.Fprintf(tw, "    %s\t%s\n", help.Name, help.Summary)
		}
		_ = tw.Flush()
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Use `sermoctl help COMMAND` for command-specific usage and examples.")
}

func writeCommandUsage(w io.Writer, topic string) bool {
	help, ok := lookupCommandUsage(topic)
	if !ok {
		return false
	}
	fmt.Fprintf(w, "Command: sermoctl %s\n", help.Name)
	fmt.Fprintln(w)
	fmt.Fprintln(w, help.Summary)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	for _, line := range help.Usage {
		fmt.Fprintf(w, "  %s\n", line)
	}
	if len(help.Flags) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Command Flags And Arguments:")
		for _, line := range help.Flags {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
	if len(help.Notes) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Notes:")
		for _, line := range help.Notes {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
	if len(help.Examples) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Examples:")
		for _, line := range help.Examples {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Global flags may be placed before or after the command. Use `sermoctl help` to list them.")
	return true
}

func lookupCommandUsage(topic string) (commandUsage, bool) {
	for _, help := range commandUsages {
		if help.Name == topic {
			return help, true
		}
	}
	return commandUsage{}, false
}

func (a App) commandUsageError(command, msg string) int {
	fmt.Fprintln(a.Stderr, "usage error: "+msg)
	if !writeCommandUsage(a.Stderr, command) {
		writeUsage(a.Stderr)
	}
	return exitUsage
}
