package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

type parsedOptionsView struct {
	command, config, service string
	json, quiet, noCascade   bool
	ifRunning                bool
	force, lazy, kill, help  bool
	since                    time.Duration
	notify, commandArgs      []string
	eventLimit               int
}

func optionsView(o options) parsedOptionsView {
	return parsedOptionsView{
		command: o.command, config: o.config, service: o.service(), json: o.json, quiet: o.quiet, noCascade: o.noCascade, ifRunning: o.ifRunning,
		force: o.force, lazy: o.lazy, kill: o.kill, help: o.help, since: o.since,
		notify: o.notifyNames, commandArgs: o.commandArgs, eventLimit: o.eventLimit,
	}
}

// A relative --config resolves against the working directory once, at parse
// time, into the absolute clean path every later read uses.
func TestParseArgsResolvesConfigPath(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ in, want string }{
		{"examples/sermo.yml", filepath.Join(wd, "examples", "sermo.yml")},
		{"./conf/../sermo.yml", filepath.Join(wd, "sermo.yml")},
		{"/etc//sermo/./sermo.yml", "/etc/sermo/sermo.yml"},
	} {
		o, err := parseArgs([]string{"--config", tc.in, "status"})
		if err != nil {
			t.Fatalf("parseArgs(--config %s): %v", tc.in, err)
		}
		if o.config != tc.want {
			t.Fatalf("--config %s resolved to %q, want %q", tc.in, o.config, tc.want)
		}
	}
}

func TestParseArgsSuccess(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want parsedOptionsView
	}{
		{"command only", []string{"status"}, parsedOptionsView{command: "status"}},
		{"command + positional", []string{"start", "nginx"}, parsedOptionsView{command: "start", service: "nginx"}},
		{"--config= form", []string{"--config=/etc/s.yml", "status"}, parsedOptionsView{command: "status", config: "/etc/s.yml"}},
		{"--config space form", []string{"--config", "/etc/s.yml", "status"}, parsedOptionsView{command: "status", config: "/etc/s.yml"}},
		{"bool flags", []string{"--json", "--quiet", "--no-cascade", "status"}, parsedOptionsView{command: "status", json: true, quiet: true, noCascade: true}},
		{"conditional restart", []string{"restart", "web", "--if-running"}, parsedOptionsView{command: "restart", service: "web", ifRunning: true}},
		{"conditional stop", []string{"--if-running", "stop", "web"}, parsedOptionsView{command: "stop", service: "web", ifRunning: true}},
		{"conditional reload", []string{"reload", "--if-running", "web"}, parsedOptionsView{command: "reload", service: "web", ifRunning: true}},
		{"umount escalation flags", []string{"umount", "--force", "--lazy", "--kill-blockers", "mount-backup"}, parsedOptionsView{command: "umount", service: "mount-backup", force: true, lazy: true, kill: true}},
		{"--since duration", []string{"sla", "--since", "24h"}, parsedOptionsView{command: "sla", since: 24 * time.Hour}},
		{"--notify list", []string{"services", "--notify", "ops,pager", "--notify=team"}, parsedOptionsView{command: "services", notify: []string{"ops", "pager", "team"}}},
		{"-- captures literal command", []string{"lock", "build", "--", "echo", "hi"}, parsedOptionsView{command: "lock", service: "build", commandArgs: []string{"echo", "hi"}}},
		{"-- at end is empty", []string{"lock", "build", "--"}, parsedOptionsView{command: "lock", service: "build"}},
		{"--help", []string{"--help"}, parsedOptionsView{help: true}},
		{"--limit positive", []string{"events", "--limit", "10"}, parsedOptionsView{command: "events", eventLimit: 10}},
		{"--limit unset", []string{"events"}, parsedOptionsView{command: "events"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o, err := parseArgs(c.args)
			if err != nil {
				t.Fatalf("parseArgs(%v) error = %v", c.args, err)
			}
			if got := optionsView(o); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("options = %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestParseArgsErrors(t *testing.T) {
	cases := [][]string{
		{"--config"},          // missing value
		{"--since"},           // missing value
		{"--since", "nope"},   // bad duration
		{"--timeout", "nope"}, // bad duration
		{"--since", "0"},      // would silently become the series default
		{"--since", "-1h"},    // negative
		{"--backend", "nope"}, // bad backend
		{"services", "--notify", ","},
		{"--bogus"},          // unknown flag
		{"--limit", "0"},     // explicit zero is not a valid count
		{"--limit", "-3"},    // negative
		{"--timeout", "0"},   // would silently become the command default
		{"--timeout", "-5s"}, // negative
		{"services", "--notify", ""},
		{"--config", ""},                        // would silently use the live configuration
		{"watch", "expand", "data", "--by", ""}, // would grow by the configured size
	}
	for _, args := range cases {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("parseArgs(%v) = nil error, want an error", args)
		}
	}
}
