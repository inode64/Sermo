package cli

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"sermo/internal/config"
)

func writeCompletionConfig(t *testing.T) string {
	t.Helper()
	return writeServiceConfig(t, `
paths:
  services: [ @ROOT@/services ]
  watches: [ @ROOT@/watches ]
defaults:
  policy:
    cooldown: 5m
notifiers:
  ops: { type: email, smtp: { host: localhost }, from: a@example.org, to: [b@example.org] }
`, map[string]string{
		"services/web.yml": `
name: web
buttons:
  flush: { command: [/bin/true] }
`,
		"services/mysql.yml": `
name: mysql
watches:
  long-queries:
    check: { type: db_queries, engine: mariadb, host: 127.0.0.1, port: 3306, min_duration: 5m }
`,
		"watches/backup.yml": `
name: backup
check: { type: storage, path: /mnt/backup, mounted: true }
mount: {}
`,
		"watches/root.yml": `
name: root
check: { type: storage, path: /, used_pct: { op: ">", value: "90%" } }
`,
		"watches/md0.yml": `
name: md0
check: { type: raid, array: md0 }
`,
	})
}

func complete(t *testing.T, words ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{Env: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr})
	if code := app.Run(context.Background(), append([]string{commandComplete}, words...)); code != exitSuccess || stderr.Len() != 0 {
		t.Fatalf("complete %q exit = %d, stderr %q", words, code, stderr.String())
	}
	return strings.Join(slices.Sorted(strings.FieldsSeq(stdout.String())), " ")
}

func TestCompleteOffersWhatTheUsageAndTheConfigurationHold(t *testing.T) {
	global := writeCompletionConfig(t)
	for line, want := range map[string]string{
		"mo":                                  "monitor mount",
		"help sess":                           "sessions",
		"completion ":                         "bash",
		"panic ":                              "off on status",
		"restart ":                            "mysql web",
		"restart web ":                        "--if-running --no-cascade",
		"restart web --n":                     "--no-cascade",
		"--json status w":                     "web",
		"--backend ":                          "auto openrc systemd",
		"--backend=s":                         "--backend=systemd",
		"--time":                              "--timeout",
		"mute web --for ":                     "",
		"mute --for 2h m":                     "mysql",
		"watch mon":                           "monitor",
		"watch monitor ":                      "backup md0 mysql:long-queries root",
		"watch monitor mysql:l":               "mysql:long-queries",
		"watch refresh root m":                "md0 mysql:long-queries",
		"watch pause ":                        "md0",
		"watch expand ":                       "backup root",
		"mount ":                              "alert backup list status",
		"mount status ":                       "backup",
		"umount backup --l":                   "--lazy",
		"sla m":                               "mysql",
		"notifier mute o":                     "ops",
		"services --notify ":                  "all ops tty wall",
		"button web ":                         "flush",
		"sessions kill mysql ":                "long-queries",
		"lock web --reason backup --ttl 2h -": "--backend --config --help --inactive --json --name --quiet --reason --timeout --ttl --version",
		"lock web --reason x --ttl 2h -- ":    "",
		"unknown ":                            "",
	} {
		words := append([]string{"--config", global}, strings.Split(line, " ")...)
		got := complete(t, words...)
		if got != want {
			t.Errorf("complete %q = %q, want %q", line, got, want)
		}
	}
}

// An account that cannot read the configuration still completes the rest.
func TestCompleteWithoutConfiguration(t *testing.T) {
	missing := t.TempDir() + "/sermo.yml"
	for line, want := range map[string]string{"restart ": "", "mount ": "alert list status", "services --notify ": "all"} {
		if got := complete(t, append([]string{"--config=" + missing}, strings.Split(line, " ")...)...); got != want {
			t.Errorf("complete %q = %q, want %q", line, got, want)
		}
	}
}

// Completion and the check for misplaced flags read commandUsages: a flag that
// its text misspells would be offered and then refused, and one that no help
// names would be refused by every command.
func TestUsageNamesDeclaredFlags(t *testing.T) {
	flags := newFlagSet(&options{}, new(string), new([]string))
	for _, usage := range commandUsages {
		for _, name := range append(usageFlags(usage), globalFlags()...) {
			if flags.Lookup(strings.TrimPrefix(name, "--")) == nil {
				t.Errorf("the help of %s names %s, which sermoctl does not declare", usage.Name, name)
			}
		}
	}
	flags.VisitAll(func(flag *pflag.Flag) {
		name := "--" + flag.Name
		if !slices.Contains(globalFlags(), name) && len(formsWithFlag(commandUsages, name)) == 0 {
			t.Errorf("sermoctl declares %s, which no help names", name)
		}
	})
}

func TestCompletionPrintsTheScript(t *testing.T) {
	var stdout, stderr bytes.Buffer
	app := hermeticApp(t, App{Stdout: &stdout, Stderr: &stderr, LoadConfig: func(string, ...config.Option) (*config.Config, error) {
		t.Error("completion read the configuration")
		return nil, errHostSeam
	}})
	if code := app.Run(context.Background(), []string{commandCompletion, "bash"}); code != exitSuccess {
		t.Fatalf("completion bash exit = %d", code)
	}
	if !strings.Contains(stdout.String(), " "+commandComplete+" ") {
		t.Errorf("the script does not call sermoctl %s: %q", commandComplete, stdout.String())
	}
	if code := app.Run(context.Background(), []string{commandCompletion, "tcsh"}); code != exitUsage {
		t.Errorf("completion tcsh exit = %d, want %d", code, exitUsage)
	}
}
