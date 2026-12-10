// Package mcptest holds the MCP tool calls that the mcp and cli tests share:
// each call and the sermoctl command line it must become, so the command lines
// a tool builds are checked against sermoctl's own parser.
package mcptest

import "strings"

// Case is one tool call and its command line, without --json and the program.
type Case struct {
	Args map[string]string
	Tool string
	Want []string
}

// cases is one call per item: the tool, its arguments as key=value, and after
// "|" the command line it builds, without --json. No value holds a space.
const cases = `
- services                                                                               | sermoctl services
- service_status service=web                                                             | sermoctl status web
- watch_status watch=storage-root                                                        | sermoctl watch status storage-root
- events                                                                                 | sermoctl events
- events service=mysql limit=20                                                          | sermoctl events mysql --limit=20
- sla                                                                                    | sermoctl sla
- sla target=web                                                                         | sermoctl sla web
- sla target=web series=true since=168h                                                  | sermoctl sla --series --since=168h web
- sla target=web series=false                                                            | sermoctl sla web
- locks service=web                                                                      | sermoctl locks web
- notifiers                                                                              | sermoctl notifier list
- mounts                                                                                 | sermoctl mount list
- mounts target=/mnt/backup                                                              | sermoctl mount status /mnt/backup
- panic_status                                                                           | sermoctl panic status
- inventory kind=libs                                                                    | sermoctl libs
- preflight service=web                                                                  | sermoctl preflight web
- config_validate                                                                        | sermoctl config validate
- sessions                                                                               | sermoctl sessions list
- sessions service=sshd                                                                  | sermoctl sessions list sshd
- processes service=web                                                                  | sermoctl processes web
- service_control action=unmonitor service=web                                           | sermoctl unmonitor web
- service_control action=mute service=web for=2h                                         | sermoctl mute web --for=2h
- watch_control action=silence watch=load                                                | sermoctl watch silence load
- watch_control action=mute watch=load for=30m                                           | sermoctl watch mute load --for=30m
- watch_control action=refresh                                                           | sermoctl watch refresh
- notifier_control action=test notifier=ops-email                                        | sermoctl notifier test ops-email
- notifier_control action=mute notifier=ops-email for=4h                                 | sermoctl notifier mute ops-email --for=4h
- inventory_refresh kind=apps                                                            | sermoctl apps refresh
- mount_alert target=mount-backup                                                        | sermoctl mount alert mount-backup
- service_action action=restart service=web                                              | sermoctl restart web
- service_action action=stop service=web no_cascade=true if_running=true                 | sermoctl stop web --no-cascade --if-running
- service_action action=repair service=web no_cascade=false                              | sermoctl repair web
- watch_action action=expand watch=storage-data                                          | sermoctl watch expand storage-data
- watch_action action=expand watch=storage-data by=20G                                   | sermoctl watch expand storage-data --by=20G
- watch_action action=replication-start watch=replica                                    | sermoctl watch replication-start replica
- watch_action action=pause watch=raid confirm=md0                                       | sermoctl watch pause raid --confirm=md0
- watch_action action=resume watch=raid                                                  | sermoctl watch resume raid
- watch_action action=kill watch=unowned pid=6593 escalate=true                          | sermoctl watch kill unowned 6593 --escalate
- session_close service=sshd kind=ssh pid=51234                                          | sermoctl sessions close sshd ssh 51234
- session_close service=samba kind=smb check=smb-sessions pid=4100                       | sermoctl sessions close samba smb smb-sessions 4100
- session_close service=shell kind=terminal check=tmux-sessions name=build               | sermoctl sessions close shell terminal tmux-sessions build
- session_close service=shell kind=empty check=tmux-sessions                             | sermoctl sessions close-empty shell tmux-sessions
- query_kill service=mysql watch=long-query id=4242                                      | sermoctl sessions kill mysql long-query 4242
- query_kill service=postgres watch=long-query id=31337 connection=true                  | sermoctl sessions kill postgres long-query 31337 --connection
- mount_action action=mount target=/mnt/backup                                           | sermoctl mount /mnt/backup
- mount_action action=umount target=mount-backup force=true lazy=true kill_blockers=true | sermoctl umount mount-backup --force --lazy --kill-blockers
- button service=exim button=flush-queue                                                 | sermoctl button exim flush-queue
- panic state=on                                                                         | sermoctl panic on
- lock_release service=postgres-main                                                     | sermoctl lock release postgres-main --inactive
- lock_release service=postgres-main name=maintenance                                    | sermoctl lock release postgres-main --inactive --name=maintenance
- daemon_reload                                                                          | sermoctl daemon reload
`

// Cases covers every tool and every branch of its command line.
func Cases() []Case {
	var out []Case
	for line := range strings.Lines(strings.TrimSpace(cases)) {
		call, want, _ := strings.Cut(strings.TrimPrefix(line, "- "), "|")
		fields := strings.Fields(call)
		args := map[string]string{}
		for _, field := range fields[1:] {
			key, value, _ := strings.Cut(field, "=")
			args[key] = value
		}
		out = append(out, Case{Tool: fields[0], Args: args, Want: strings.Fields(want)[1:]})
	}
	return out
}
