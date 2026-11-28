package checks_test

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml"

	"sermo/internal/checks"
	"sermo/internal/process"
	"sermo/internal/rules"
)

// identityReader serves a fixed process table.
type identityReader map[int]process.Identity

func (r identityReader) PIDs() ([]int, error) {
	pids := make([]int, 0, len(r))
	for pid := range r {
		pids = append(pids, pid)
	}
	return pids, nil
}

func (r identityReader) Identity(pid int) (process.Identity, bool) {
	id, ok := r[pid]
	return id, ok
}

// The database profiles' block-restart-during-backup guard reads the backup
// process check with `active:`. A package upgrade that replaces the dump tool
// while it runs must not let a restart through: with the replaced binary read
// as absent, the guard stopped blocking mid-backup. The profile is read from the
// shipped catalog so the guard and its check stay the ones operators run.
func TestCatalogBackupGuardBlocksWhileAReplacedDumpRuns(t *testing.T) {
	for _, tc := range []struct{ profile, dump string }{
		{profile: "mariadb.yml", dump: "/usr/bin/mariadb-dump"},
		{profile: "postgres.yml", dump: "/usr/bin/pg_dump"},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "catalog", "services", tc.profile))
			if err != nil {
				t.Fatal(err)
			}
			var profile map[string]any
			if err := yaml.Unmarshal(raw, &profile); err != nil {
				t.Fatal(err)
			}
			backupUser, _ := profile["variables"].(map[string]any)["backup_user"].(string)
			entry := backupCheckEntry(t, profile)
			entry[checks.CheckKeyUser] = strings.ReplaceAll(entry[checks.CheckKeyUser].(string), "${backup_user}", backupUser)
			ruleSet, warns := rules.ParseRules(map[string]any{rules.SectionRules: profile[rules.SectionRules]})
			if len(warns) != 0 {
				t.Fatalf("ParseRules warnings: %v", warns)
			}

			// Selectors resolve their exe through symlinks on the host running
			// the test (/usr/bin/pg_dump links into a versioned directory on
			// Gentoo), as /proc/PID/exe would report it.
			exe := tc.dump
			if resolved, err := filepath.EvalSymlinks(exe); err == nil {
				exe = resolved
			}
			const uid = 110
			dumpProcess := process.Identity{PID: 4242, PPID: 1, UID: uid, State: "S", Cmdline: []string{tc.dump}}
			for _, sc := range []struct {
				name      string
				id        process.Identity
				wantBlock bool
			}{
				{name: "installed binary", id: withExe(dumpProcess, exe), wantBlock: true},
				{name: "binary replaced mid-backup", id: withReplacedExe(dumpProcess, exe), wantBlock: true},
				{name: "no backup", id: process.Identity{PID: 4242, PPID: 1, UID: uid, State: "S", Exe: "/usr/bin/bash", ExeOK: true}},
			} {
				t.Run(sc.name, func(t *testing.T) {
					discoverer := process.Discoverer{
						Reader:      identityReader{sc.id.PID: sc.id},
						ResolveUser: func(name string) (uint32, bool) { return uid, name == backupUser },
					}
					built, buildWarns := checks.Build(map[string]any{"backup": entry}, checks.Deps{
						DefaultTimeout: time.Second,
						ProcessesAny:   discoverer.ObserveAnyState,
						ProcessesReplaced: func(exes []string, user string) []string {
							return discoverer.ReplacedAny(exes, user)
						},
					})
					if len(buildWarns) != 0 || len(built) != 1 {
						t.Fatalf("Build = %d checks, warnings %v", len(built), buildWarns)
					}
					cache := map[string]checks.Result{"backup": built[0].Check.Run(t.Context())}
					block, err := rules.Guard(t.Context(), ruleSet, "restart", &rules.Evaluator{Cache: cache})
					if err != nil {
						t.Fatalf("Guard: %v (backup reading %+v)", err, cache["backup"])
					}
					if blocked := block.Rule == "block-restart-during-backup"; blocked != sc.wantBlock {
						t.Fatalf("guard rule = %q, want blocked %v (backup reading %+v)", block.Rule, sc.wantBlock, cache["backup"])
					}
				})
			}
		})
	}
}

// backupCheckEntry copies the profile's backup process check, declared as a
// check or as a watch's check.
func backupCheckEntry(t *testing.T, profile map[string]any) map[string]any {
	t.Helper()
	section, _ := profile["checks"].(map[string]any)
	entry, ok := section["backup"].(map[string]any)
	if !ok {
		watches, _ := profile["watches"].(map[string]any)
		watch, _ := watches["backup"].(map[string]any)
		entry, ok = watch["check"].(map[string]any)
	}
	if !ok {
		t.Fatal("profile declares no backup check")
	}
	out := make(map[string]any, len(entry))
	maps.Copy(out, entry)
	return out
}

func withExe(id process.Identity, exe string) process.Identity {
	id.Exe, id.ExeOK = exe, true
	return id
}

func withReplacedExe(id process.Identity, exe string) process.Identity {
	id.ExePrev, id.ExeFile = exe, process.ExecutableFile{Device: 1, Inode: 7}
	return id
}
