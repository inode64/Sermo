package mcp

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"sermo/internal/mcp/mcptest"
	"sermo/internal/mcpaccess"
)

func TestEveryToolBuildsItsCommand(t *testing.T) {
	covered := map[string]bool{}
	for _, tc := range mcptest.Cases() {
		covered[tc.Tool] = true
		definition, ok := Lookup(tc.Tool)
		if !ok {
			t.Fatalf("Lookup(%q) found no tool", tc.Tool)
		}
		got, err := definition.Command(tc.Args)
		want := append([]string{"--json"}, tc.Want...)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s %v = %q, %v; want %q", tc.Tool, tc.Args, got, err, want)
		}
	}
	for _, definition := range Definitions() {
		if !covered[definition.Name] {
			t.Errorf("tool %s has no command case", definition.Name)
		}
	}
}

// A value the CLI would read as a flag, a subcommand or another argument never
// reaches it; neither does an argument the tool does not take.
func TestCommandRefusesUnsafeOrInvalidArguments(t *testing.T) {
	for _, tc := range []struct {
		args map[string]string
		tool string
		want string
	}{
		{tool: ToolServiceStatus, want: "missing service"},
		{tool: ToolServiceStatus, args: map[string]string{"service": "--config=/tmp/x.yml"}, want: `service "--config=/tmp/x.yml" is not a valid name`},
		{tool: ToolServiceStatus, args: map[string]string{"service": "-h"}, want: "is not a valid name"},
		{tool: ToolServiceStatus, args: map[string]string{"service": "web\n--json"}, want: "printable"},
		{tool: ToolServiceStatus, args: map[string]string{"service": "web\x00"}, want: "printable"},
		{tool: ToolServiceStatus, args: map[string]string{"service": "\xff"}, want: "printable"},
		{tool: ToolServiceStatus, args: map[string]string{"service": strings.Repeat("a", maxArgument+1)}, want: "printable"},
		{tool: ToolServiceStatus, args: map[string]string{"service": ""}, want: "printable"},
		{tool: ToolServiceStatus, args: map[string]string{"service": "web", "config": "/tmp/x.yml"}, want: `service_status takes no argument "config"`},
		{tool: ToolEvents, args: map[string]string{"service": "clear"}, want: `service "clear" is not a valid name`},
		{tool: ToolEvents, args: map[string]string{"limit": "0"}, want: "limit must be 1 to 500"},
		{tool: ToolEvents, args: map[string]string{"limit": "501"}, want: "limit must be 1 to 500"},
		{tool: ToolSLA, args: map[string]string{"series": "true"}, want: "series needs a target"},
		{tool: ToolSLA, args: map[string]string{"target": "web", "since": "24h"}, want: "since is only for series"},
		{tool: ToolSLA, args: map[string]string{"target": "web", "series": "yes"}, want: `series must be "true" or "false"`},
		{tool: ToolSLA, args: map[string]string{"target": "web", "series": "true", "since": "-1h"}, want: "positive duration"},
		{tool: ToolInventory, args: map[string]string{"kind": "all"}, want: "kind must be one of apps, libs"},
		{tool: ToolServiceControl, args: map[string]string{"action": "stop", "service": "web"}, want: "action must be one of monitor, unmonitor, mute, unmute"},
		{tool: ToolServiceControl, args: map[string]string{"action": "unmonitor", "service": "web", "for": "1h"}, want: "for is only for action mute"},
		{tool: ToolWatchControl, args: map[string]string{"action": "probe"}, want: "missing watch"},
		{tool: ToolServiceAction, args: map[string]string{"action": "reload", "service": "web", "no_cascade": "true"}, want: "no_cascade is only for start, stop and restart"},
		{tool: ToolServiceAction, args: map[string]string{"action": "start", "service": "web", "if_running": "true"}, want: "if_running is only for stop, restart and reload"},
		{tool: ToolWatchAction, args: map[string]string{"action": "expand", "watch": "data", "by": "lots"}, want: "positive size"},
		{tool: ToolWatchAction, args: map[string]string{"action": "resume", "watch": "data", "by": "20G"}, want: "by is only for expand"},
		{tool: ToolWatchAction, args: map[string]string{"action": "pause", "watch": "raid"}, want: "pause needs confirm"},
		{tool: ToolWatchAction, args: map[string]string{"action": "kill", "watch": "unowned"}, want: "kill needs pid"},
		{tool: ToolWatchAction, args: map[string]string{"action": "kill", "watch": "unowned", "pid": "-1"}, want: "pid must be a positive integer"},
		{tool: ToolWatchAction, args: map[string]string{"action": "kill", "watch": "unowned", "pid": "0"}, want: "pid must be a positive integer"},
		{tool: ToolWatchAction, args: map[string]string{"action": "kill", "watch": "unowned", "pid": "12 34"}, want: "pid must be a positive integer"},
		{tool: ToolWatchAction, args: map[string]string{"action": "expand", "watch": "data", "escalate": "true"}, want: "escalate is only for kill"},
		{tool: ToolSessionClose, args: map[string]string{"service": "sshd", "kind": "ssh"}, want: "ssh needs pid"},
		{tool: ToolSessionClose, args: map[string]string{"service": "sshd", "kind": "ssh", "pid": "1", "name": "x"}, want: "ssh takes no name"},
		{tool: ToolSessionClose, args: map[string]string{"service": "shell", "kind": "empty", "check": "tmux", "pid": "4"}, want: "empty takes no pid"},
		{tool: ToolQueryKill, args: map[string]string{"service": "mysql", "watch": "long-query"}, want: "missing id"},
		{tool: ToolMountAction, args: map[string]string{"action": "mount", "target": "status"}, want: `target "status" is not a valid name`},
		{tool: ToolMountAction, args: map[string]string{"action": "mount", "target": "/mnt/x", "force": "true"}, want: "force is only for umount"},
		{tool: ToolPanic, args: map[string]string{"state": "status"}, want: "state must be one of on, off"},
	} {
		definition, _ := Lookup(tc.tool)
		argv, err := definition.Command(tc.args)
		if !errors.Is(err, errRequest) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %q = %q, %v; want a refusal containing %q", tc.tool, tc.args, argv, err, tc.want)
		}
	}
}

func TestGrantedFollowsTheLevels(t *testing.T) {
	if got := Granted(mcpaccess.None); len(got) != 0 {
		t.Fatalf("Granted(none) = %v", got)
	}
	read, backup, write, admin := Granted(mcpaccess.Read), Granted(mcpaccess.Backup), Granted(mcpaccess.Write), Granted(mcpaccess.Admin)
	for _, tc := range []struct {
		granted []string
		has     string
		lacks   string
	}{
		{granted: read, has: ToolServiceStatus, lacks: ToolSessions},
		{granted: read, has: ToolEvents, lacks: ToolConfigValidate},
		{granted: read, has: ToolPanicStatus, lacks: ToolPreflight},
		{granted: backup, has: ToolSessions, lacks: ToolServiceControl},
		{granted: backup, has: ToolConfigValidate, lacks: ToolPreflight},
		{granted: write, has: ToolPreflight, lacks: ToolButton},
		{granted: write, has: ToolWatchControl, lacks: ToolServiceAction},
		{granted: write, has: ToolMountAlert, lacks: ToolMountAction},
		{granted: admin, has: ToolDaemonReload},
	} {
		if !slices.Contains(tc.granted, tc.has) || (tc.lacks != "" && slices.Contains(tc.granted, tc.lacks)) {
			t.Errorf("granted %v: want %s and not %q", tc.granted, tc.has, tc.lacks)
		}
	}
	if len(admin) != len(Definitions()) || !slices.IsSorted(admin) {
		t.Errorf("Granted(admin) = %v, want every tool, sorted", admin)
	}
}

func TestSchemaDescribesEveryParameter(t *testing.T) {
	for _, definition := range Definitions() {
		schema := definition.Schema()
		properties, _ := schema["properties"].(map[string]any)
		if schema["type"] != "object" || schema["additionalProperties"] != false || len(properties) != len(definition.Params) {
			t.Errorf("%s schema = %v", definition.Name, schema)
		}
		var required []string
		for _, param := range definition.Params {
			field, _ := properties[param.Name].(map[string]any)
			if field["type"] != "string" || field["description"] == "" {
				t.Errorf("%s.%s schema = %v", definition.Name, param.Name, field)
			}
			if param.Kind == kindChoice && !slices.Equal(field["enum"].([]string), param.Choices) {
				t.Errorf("%s.%s enum = %v", definition.Name, param.Name, field["enum"])
			}
			if param.Required {
				required = append(required, param.Name)
			}
		}
		got, _ := schema["required"].([]string)
		if !slices.Equal(got, required) {
			t.Errorf("%s required = %v, want %v", definition.Name, got, required)
		}
	}
}
