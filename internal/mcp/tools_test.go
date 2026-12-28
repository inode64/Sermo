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
	for _, definition := range definitions() {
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
		{tool: toolServiceStatus, want: "missing service"},
		{tool: toolServiceStatus, args: map[string]string{"service": "--config=/tmp/x.yml"}, want: `service "--config=/tmp/x.yml" is not a valid name`},
		{tool: toolServiceStatus, args: map[string]string{"service": "-h"}, want: "is not a valid name"},
		{tool: toolServiceStatus, args: map[string]string{"service": "web\n--json"}, want: "printable"},
		{tool: toolServiceStatus, args: map[string]string{"service": "web\x00"}, want: "printable"},
		{tool: toolServiceStatus, args: map[string]string{"service": "\xff"}, want: "printable"},
		{tool: toolServiceStatus, args: map[string]string{"service": "web\u202e"}, want: "printable"},
		{tool: toolServiceStatus, args: map[string]string{"service": strings.Repeat("a", maxArgument+1)}, want: "printable"},
		{tool: toolServiceStatus, args: map[string]string{"service": ""}, want: "printable"},
		{tool: toolServiceStatus, args: map[string]string{"service": "web", "config": "/tmp/x.yml"}, want: `service_status takes no argument "config"`},
		{tool: toolEvents, args: map[string]string{"service": "clear"}, want: `service "clear" is not a valid name`},
		{tool: toolEvents, args: map[string]string{"limit": "0"}, want: "limit must be 1 to 500"},
		{tool: toolEvents, args: map[string]string{"limit": "501"}, want: "limit must be 1 to 500"},
		{tool: toolSLA, args: map[string]string{"series": "true"}, want: "series needs a target"},
		{tool: toolSLA, args: map[string]string{"target": "web", "since": "24h"}, want: "since is only for series"},
		{tool: toolSLA, args: map[string]string{"target": "web", "series": "yes"}, want: `series must be "true" or "false"`},
		{tool: toolSLA, args: map[string]string{"target": "web", "series": "true", "since": "-1h"}, want: "positive duration"},
		{tool: toolInventory, args: map[string]string{"kind": "all"}, want: "kind must be one of apps, libs"},
		{tool: toolServiceControl, args: map[string]string{"action": "stop", "service": "web"}, want: "action must be one of monitor, unmonitor, mute, unmute"},
		{tool: toolServiceControl, args: map[string]string{"action": "unmonitor", "service": "web", "for": "1h"}, want: "for is only for mute"},
		{tool: toolWatchControl, args: map[string]string{"action": "probe"}, want: "missing watch"},
		{tool: toolServiceAction, args: map[string]string{"action": "reload", "service": "web", "no_cascade": "true"}, want: "no_cascade is only for start, stop, restart"},
		{tool: toolServiceAction, args: map[string]string{"action": "start", "service": "web", "if_running": "true"}, want: "if_running is only for stop, restart, reload"},
		{tool: toolWatchAction, args: map[string]string{"action": "expand", "watch": "data", "by": "lots"}, want: "positive size"},
		{tool: toolWatchAction, args: map[string]string{"action": "resume", "watch": "data", "by": "20G"}, want: "by is only for expand"},
		{tool: toolWatchAction, args: map[string]string{"action": "pause", "watch": "raid"}, want: "pause needs confirm"},
		{tool: toolWatchAction, args: map[string]string{"action": "kill", "watch": "unowned"}, want: "kill needs pid"},
		{tool: toolWatchAction, args: map[string]string{"action": "kill", "watch": "unowned", "pid": "-1"}, want: "pid must be a positive integer"},
		{tool: toolWatchAction, args: map[string]string{"action": "kill", "watch": "unowned", "pid": "0"}, want: "pid must be a positive integer"},
		{tool: toolWatchAction, args: map[string]string{"action": "kill", "watch": "unowned", "pid": "12 34"}, want: "pid must be a positive integer"},
		{tool: toolWatchAction, args: map[string]string{"action": "expand", "watch": "data", "escalate": "true"}, want: "escalate is only for kill"},
		{tool: toolSessionClose, args: map[string]string{"service": "sshd", "kind": "ssh"}, want: "ssh needs pid"},
		{tool: toolSessionClose, args: map[string]string{"service": "sshd", "kind": "ssh", "pid": "1", "name": "x"}, want: "ssh takes no name"},
		{tool: toolSessionClose, args: map[string]string{"service": "shell", "kind": "empty", "check": "tmux", "pid": "4"}, want: "empty takes no pid"},
		{tool: toolQueryKill, args: map[string]string{"service": "mysql", "watch": "long-query"}, want: "missing id"},
		{tool: toolMountAction, args: map[string]string{"action": "mount", "target": "status"}, want: `target "status" is not a valid name`},
		{tool: toolMountAction, args: map[string]string{"action": "mount", "target": "/mnt/x", "force": "true"}, want: "force is only for umount"},
		{tool: toolPanic, args: map[string]string{"state": "status"}, want: "state must be one of on, off"},
	} {
		definition, _ := Lookup(tc.tool)
		argv, err := definition.Command(tc.args)
		if !errors.Is(err, errRequest) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %q = %q, %v; want a refusal containing %q", tc.tool, tc.args, argv, err, tc.want)
		}
	}
}

// Exit code 1 is the answer of a tool that looks and the failure of one that acts.
func TestExitOneIsAFailureOnlyForAToolThatActs(t *testing.T) {
	looks := func(definition Definition, args map[string]string) bool {
		return definition.Level < mcpaccess.Write || definition.Name == toolPreflight ||
			definition.Name == toolWatchControl && args[paramAction] == wordProbe
	}
	for _, tc := range mcptest.Cases() {
		definition, _ := Lookup(tc.Tool)
		if got, want := definition.failed(tc.Args, exitFinding), !looks(definition, tc.Args); got != want {
			t.Errorf("%s %v: exit 1 is a failure = %v, want %v", tc.Tool, tc.Args, got, want)
		}
		if definition.failed(tc.Args, 0) || !definition.failed(tc.Args, 2) || !definition.failed(tc.Args, 75) {
			t.Errorf("%s %v misreads exit 0, 2 or 75", tc.Tool, tc.Args)
		}
	}
}

func TestGrantedFollowsTheLevels(t *testing.T) {
	if got := granted(mcpaccess.None); len(got) != 0 {
		t.Fatalf("granted(none) = %v", got)
	}
	read, backup, write, admin := granted(mcpaccess.Read), granted(mcpaccess.Backup), granted(mcpaccess.Write), granted(mcpaccess.Admin)
	for _, tc := range []struct {
		granted []string
		has     string
		lacks   string
	}{
		{granted: read, has: toolServiceStatus, lacks: toolSessions},
		{granted: read, has: toolEvents, lacks: toolConfigValidate},
		{granted: read, has: toolPanicStatus, lacks: toolPreflight},
		{granted: backup, has: toolSessions, lacks: toolServiceControl},
		{granted: backup, has: toolConfigValidate, lacks: toolPreflight},
		{granted: write, has: toolPreflight, lacks: toolButton},
		{granted: write, has: toolWatchControl, lacks: toolServiceAction},
		{granted: write, has: toolMountAlert, lacks: toolMountAction},
		{granted: admin, has: toolDaemonReload},
	} {
		if !slices.Contains(tc.granted, tc.has) || (tc.lacks != "" && slices.Contains(tc.granted, tc.lacks)) {
			t.Errorf("granted %v: want %s and not %q", tc.granted, tc.has, tc.lacks)
		}
	}
	if len(admin) != len(definitions()) || !slices.IsSorted(admin) {
		t.Errorf("granted(admin) = %v, want every tool, sorted", admin)
	}
}

func TestSchemaDescribesEveryParameter(t *testing.T) {
	for _, definition := range definitions() {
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
