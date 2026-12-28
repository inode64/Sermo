package appinspect

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/process"
)

// tree builds a resolved service tree around one binary path and optional
// version-command entry.
func tree(binary string, version map[string]any) map[string]any {
	t := map[string]any{"variables": map[string]any{"binary": binary}}
	if version != nil {
		t["commands"] = map[string]any{"version": version}
	}
	return t
}

func inspect(t *testing.T, runner execx.Runner, tr map[string]any) Report {
	t.Helper()
	return inspectResolved(context.Background(), runner, "app", config.Resolved{Name: "app", Tree: tr}, config.CategoryApp)
}

func writeBinary(t *testing.T, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(path, []byte("#!/bin/true\n"), mode); err != nil {
		t.Fatal(err)
	}
	// The umask took bits off the mode above.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeConfigTree writes each file (keyed by its path relative to root),
// creating parent directories as needed.
func writeConfigTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInspectBinaryStates(t *testing.T) {
	runner := fakeRunner(nil)

	if r := inspect(t, runner, tree("", nil)); r.Installed || r.Status != StatusNoBinaryConfigured {
		t.Errorf("no binary: %+v", r)
	}
	if r := inspect(t, runner, tree("/nonexistent/tool", nil)); r.Installed || r.Status != StatusNotInstalled {
		t.Errorf("missing binary: %+v", r)
	}
	if r := inspect(t, runner, tree(t.TempDir(), nil)); r.Installed || !strings.Contains(r.Status, "is a directory") {
		t.Errorf("directory binary: %+v", r)
	}
	if r := inspect(t, runner, tree(writeBinary(t, 0o644), nil)); !r.Installed || r.OK || !strings.Contains(r.Status, "not executable") || r.Permissions == "" {
		t.Errorf("non-executable binary: %+v", r)
	}
	// Executable with no version command: installed and ok without running anything.
	r := inspect(t, runner, tree(writeBinary(t, 0o755), nil))
	if !r.Installed || !r.OK || r.Status != StatusOK || !strings.Contains(r.Permissions, "0755") {
		t.Errorf("plain executable: %+v", r)
	}
}

func TestIsNotInstalledStatus(t *testing.T) {
	tests := []struct {
		status string
		want   bool
	}{
		{status: StatusNotInstalled, want: true},
		{status: StatusPrefixNotInstalled + " version mismatch", want: true},
		{status: StatusNoBinaryConfigured},
		{status: StatusPrefixError + " exit 1"},
		{status: StatusOK},
	}
	for _, tt := range tests {
		if got := IsNotInstalledStatus(tt.status); got != tt.want {
			t.Errorf("IsNotInstalledStatus(%q) = %t, want %t", tt.status, got, tt.want)
		}
	}
}

func TestInspectUsesConfiguredUserLookupForOwners(t *testing.T) {
	path := writeBinary(t, 0o755)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("stat did not return syscall.Stat_t")
	}
	uid := strconv.FormatUint(uint64(st.Uid), 10)
	gid := strconv.FormatUint(uint64(st.Gid), 10)
	runner := commandRunner(map[string]execx.Result{
		commandKey("getent", "passwd", "--", uid): {Stdout: "ldap-owner:x:" + uid + ":" + gid + "::/home/ldap-owner:/bin/bash\n"},
		commandKey("getent", "group", "--", gid):  {Stdout: "ldap-group:x:" + gid + ":ldap-owner\n"},
	})
	lookup := process.NewUserLookup(process.UserLookupConfig{
		Mode:   process.UserLookupGetent,
		Runner: runner,
	})

	report := inspectResolved(context.Background(), fakeRunner(nil), "app", config.Resolved{Name: "app", Tree: tree(path, nil)}, config.CategoryApp, WithUserLookup(lookup))
	if report.User != "ldap-owner" || report.Group != "ldap-group" {
		t.Fatalf("owner = %q/%q, want ldap-owner/ldap-group", report.User, report.Group)
	}
}

func TestInspectReportsCategory(t *testing.T) {
	bin := writeBinary(t, 0o755)
	tr := tree(bin, nil)
	tr["category"] = "database"
	r := inspect(t, fakeRunner(nil), tr)
	if r.Category != "database" {
		t.Fatalf("category = %q, want database", r.Category)
	}
}

func TestInspectVersionCommandOutcomes(t *testing.T) {
	bin := writeBinary(t, 0o755)
	version := func(extra map[string]any) map[string]any {
		v := map[string]any{"command": []any{bin, "--version"}}
		maps.Copy(v, extra)
		return v
	}

	ok := inspect(t, fakeRunner(map[string]execx.Result{
		bin: {Stdout: "\nTool v2.8.4.1-extra\n", ExitCode: 0},
	}), tree(bin, version(nil)))
	if !ok.OK || ok.Version != "Tool v2.8.4.1-extra" || ok.VersionShort != "2.8.4" {
		t.Errorf("success: %+v", ok)
	}

	// Tools that print their version to stderr (a classic) still report one.
	stderrVer := inspect(t, fakeRunner(map[string]execx.Result{
		bin: {Stderr: "Tool 1.2\n", ExitCode: 0},
	}), tree(bin, version(nil)))
	if !stderrVer.OK || stderrVer.Version != "Tool 1.2" {
		t.Errorf("stderr version: %+v", stderrVer)
	}

	wrongExit := inspect(t, fakeRunner(map[string]execx.Result{
		bin: {Stderr: "boom\n", ExitCode: 2},
	}), tree(bin, version(nil)))
	if wrongExit.OK || !strings.Contains(wrongExit.Status, "exit 2 (want 0)") || !strings.Contains(wrongExit.Status, "boom") {
		t.Errorf("wrong exit: %+v", wrongExit)
	}

	expectedExit := inspect(t, fakeRunner(map[string]execx.Result{
		bin: {Stdout: "Tool 3.0\n", ExitCode: 3},
	}), tree(bin, version(map[string]any{"expect_exit": 3})))
	if !expectedExit.OK || expectedExit.Version != "Tool 3.0" {
		t.Errorf("expect_exit: %+v", expectedExit)
	}

	expectedExitList := inspect(t, fakeRunner(map[string]execx.Result{
		bin: {Stdout: "Tool 3.1\n", ExitCode: 1},
	}), tree(bin, version(map[string]any{"expect_exit": []any{0, 1}})))
	if !expectedExitList.OK || expectedExitList.Version != "Tool 3.1" {
		t.Errorf("expect_exit list: %+v", expectedExitList)
	}

	mosquittoHelp := inspect(t, fakeRunner(map[string]execx.Result{
		bin: {Stdout: "\nmosquitto version 2.0.22\n\nmosquitto is an MQTT broker\n", ExitCode: 1},
	}), tree(bin, version(map[string]any{"expect_exit": 1})))
	if !mosquittoHelp.OK || mosquittoHelp.Version != "mosquitto version 2.0.22" || mosquittoHelp.VersionShort != "2.0.22" {
		t.Errorf("mosquitto-style help version: %+v", mosquittoHelp)
	}

	badStdout := inspect(t, fakeRunner(map[string]execx.Result{
		bin: {Stdout: "garbage\n", ExitCode: 0},
	}), tree(bin, version(map[string]any{"expect_stdout": "Tool"})))
	if badStdout.OK || !strings.Contains(badStdout.Status, "stdout") {
		t.Errorf("stdout mismatch: %+v", badStdout)
	}

	failed := inspect(t, runnerWithErr(map[string]execx.Result{bin: {ExitCode: 0}}, errors.New("exec format error")), tree(bin, version(nil)))
	if failed.OK || !strings.Contains(failed.Status, "exec format error") {
		t.Errorf("runner error: %+v", failed)
	}

	optionalFailure := inspect(t, fakeRunner(map[string]execx.Result{
		bin: {Stderr: "wrapper requires a login shell\n", ExitCode: 126},
	}), tree(bin, version(map[string]any{"optional": true})))
	if !optionalFailure.OK || optionalFailure.Status != StatusOK || optionalFailure.Version != "" {
		t.Errorf("optional version failure should not fail the app: %+v", optionalFailure)
	}
}

func TestInspectHealthCommandTakesPriority(t *testing.T) {
	bin := writeBinary(t, 0o755)
	version := map[string]any{"command": []any{bin, "--version"}}
	health := map[string]any{
		"type":          "command",
		"command":       []any{bin, "-h"},
		"expect_stdout": "this matcher is ignored for health",
	}
	tr := tree(bin, version)
	tr["preflight"] = map[string]any{"health": health}

	r := inspect(t, commandRunner(map[string]execx.Result{
		commandKey(bin, "-h"):        {Stdout: "usage without a version\n", Stderr: "noise\n", ExitCode: 0},
		commandKey(bin, "--version"): {Stderr: "not supported\n", ExitCode: 2},
	}), tr)
	if !r.OK || r.Status != StatusOK {
		t.Fatalf("health success should make app ok regardless of output/version failure: %+v", r)
	}
	if r.Version != "" || r.VersionShort != "" {
		t.Fatalf("failing version command should not populate version when health succeeds: %+v", r)
	}

	r = inspect(t, commandRunner(map[string]execx.Result{
		commandKey(bin, "-h"):        {Stdout: "usage without a version\n", Stderr: "health details\n", ExitCode: 1},
		commandKey(bin, "--version"): {Stdout: "Tool 9.9.9\n", ExitCode: 0},
	}), tr)
	if r.OK || !strings.Contains(r.Status, "exit 1 (want 0)") {
		t.Fatalf("health failure should take priority over version success: %+v", r)
	}
	// The exit code alone decides health; the reason the command printed is
	// the cause the alert shows, and the version probe never runs after it.
	if !strings.HasSuffix(r.Status, "exit 1 (want 0): health details") || r.Version != "" {
		t.Fatalf("health failure must state its cause and not run version after failure: %+v", r)
	}
}

func TestListFiltersMissingBinaries(t *testing.T) {
	root := t.TempDir()
	installed := writeBinary(t, 0o755)
	writeConfigTree(t, root, map[string]string{
		"catalog/apps/present.yml": "name: present\nvariables:\n  binary: " + installed + "\n",
		"catalog/apps/absent.yml":  "name: absent\nvariables:\n  binary: /nonexistent/absent\n",
		"services/.keep":           "",
		"sermo.yml": "engine: { backend: systemd }\n" +
			"paths:\n  services: [" + filepath.Join(root, "services") + "]\n" +
			"defaults:\n  policy: { cooldown: 5m }\n",
	})
	cfg, err := config.Load(filepath.Join(root, "sermo.yml"), config.WithCatalogDirs(filepath.Join(root, "catalog")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	only := List(context.Background(), fakeRunner(nil), cfg, config.CategoryApp, false)
	if len(only) != 1 || only[0].Name != "present" {
		t.Fatalf("installed-only = %+v, want [present]", only)
	}
	all := List(context.Background(), fakeRunner(nil), cfg, config.CategoryApp, true)
	if len(all) != 2 {
		t.Fatalf("includeMissing = %+v, want 2 reports", all)
	}
	// The CLI prints the list as JSON: nothing installed is [], not null.
	if none := List(context.Background(), fakeRunner(nil), cfg, config.CategoryLibrary, false); none == nil || len(none) != 0 {
		t.Fatalf("no entry = %#v, want an empty list", none)
	}
	if List(context.Background(), fakeRunner(nil), nil, config.CategoryApp, true) != nil {
		t.Fatal("nil config must yield nil")
	}
}

func TestListVersionMatchDistinguishesMySQLAndMariaDB(t *testing.T) {
	tests := []struct {
		name         string
		versionByBin map[string]string
		wantApps     string
		wantServices string
		wantRejected string
		wantBinary   string
	}{
		{
			name:         "old MariaDB only has mysqld",
			versionByBin: map[string]string{"mysqld": "/usr/sbin/mysqld Ver 10.11.11-MariaDB for Linux\n"},
			wantApps:     "mariadb",
			wantServices: "mariadb",
			wantRejected: "mysql",
		},
		{
			name:         "new MariaDB has mariadbd and compatibility mysqld",
			versionByBin: map[string]string{"mariadbd": "/usr/sbin/mariadbd Ver 11.8.5-MariaDB for Linux\n", "mysqld": "/usr/sbin/mysqld Ver 11.8.5-MariaDB for Linux\n"},
			wantApps:     "mariadb",
			wantServices: "mariadb",
			wantRejected: "mysql",
			wantBinary:   "mariadbd",
		},
		{
			name:         "Oracle MySQL mysqld is not MariaDB",
			versionByBin: map[string]string{"mysqld": "/usr/sbin/mysqld  Ver 8.4.6 for Linux on x86_64 (MySQL Community Server - GPL)\n"},
			wantApps:     "mysql",
			wantServices: "mysql",
			wantRejected: "mariadb",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, runner, binDir := setupVersionMatchCatalog(t, tc.versionByBin)

			apps := List(context.Background(), runner, cfg, config.CategoryApp, false)
			if got := strings.Join(reportNames(apps), ","); got != tc.wantApps {
				t.Fatalf("apps = %s, want %s; reports=%+v", got, tc.wantApps, apps)
			}
			services := List(context.Background(), runner, cfg, config.CategoryService, false, WithOptionalVersion())
			if got := strings.Join(reportNames(services), ","); got != tc.wantServices {
				t.Fatalf("services = %s, want %s; reports=%+v", got, tc.wantServices, services)
			}

			allApps := reportsByName(List(context.Background(), runner, cfg, config.CategoryApp, true))
			rejected := allApps[tc.wantRejected]
			if rejected.Installed || !strings.HasPrefix(rejected.Status, "not installed: version ") {
				t.Fatalf("rejected app %q report = %+v, want version identity rejection", tc.wantRejected, rejected)
			}
			if tc.wantBinary != "" {
				if got, want := allApps["mariadb"].Binary, filepath.Join(binDir, tc.wantBinary); got != want {
					t.Fatalf("MariaDB binary = %q, want official %q", got, want)
				}
			}
		})
	}
}

func setupVersionMatchCatalog(t *testing.T, versionByBin map[string]string) (*config.Config, *execxtest.Runner, string) {
	t.Helper()
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	catalogDir := filepath.Join(root, "catalog")
	servicesDir := filepath.Join(root, "services")
	for _, dir := range []string{binDir, filepath.Join(catalogDir, "apps"), filepath.Join(catalogDir, "services"), servicesDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name := range versionByBin {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeVersionMatchCatalog(t, root, binDir, servicesDir)
	cfg, err := config.Load(filepath.Join(root, "sermo.yml"), config.WithCatalogDirs(catalogDir))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	runner := commandRunner(map[string]execx.Result{})
	for name, output := range versionByBin {
		runner.ByLine[commandKey(filepath.Join(binDir, name), "--version")] = execx.Result{Stdout: output, ExitCode: 0}
	}
	return cfg, runner, binDir
}

func writeVersionMatchCatalog(t *testing.T, root, binDir, servicesDir string) {
	t.Helper()
	files := map[string]string{
		"catalog/apps/mariadb.yml": fmt.Sprintf(`
name: mariadb
display_name: "MariaDB"
version_match: { contains: MariaDB }
variables:
  binary: [%q, %q]
preflight:
  binary: { type: binary, path: "${binary}" }
  version: { type: command, command: ["${binary}", "--version"] }
`, filepath.Join(binDir, "mariadbd"), filepath.Join(binDir, "mysqld")),
		"catalog/apps/mysql.yml": fmt.Sprintf(`
name: mysql
display_name: "MySQL"
version_match: { excludes: MariaDB }
variables:
  binary: %q
preflight:
  binary: { type: binary, path: "${binary}" }
  version: { type: command, command: ["${binary}", "--version"] }
`, filepath.Join(binDir, "mysqld")),
		"catalog/services/mariadb.yml": "name: mariadb\ndisplay_name: \"MariaDB\"\nservice: { systemd: [mariadb] }\napps: [mariadb]\n",
		"catalog/services/mysql.yml":   "name: mysql\ndisplay_name: \"MySQL\"\nservice: { systemd: [mysql] }\napps: [mysql]\n",
		"sermo.yml": "engine: { backend: systemd }\n" +
			"paths:\n  services: [" + servicesDir + "]\n" +
			"defaults:\n  policy: { cooldown: 5m }\n",
	}
	writeConfigTree(t, root, files)
}

func reportNames(reports []Report) []string {
	names := make([]string, 0, len(reports))
	for _, report := range reports {
		names = append(names, report.Name)
	}
	return names
}

func reportsByName(reports []Report) map[string]Report {
	out := make(map[string]Report, len(reports))
	for _, report := range reports {
		out[report.Name] = report
	}
	return out
}

func TestListAppVersionFromProvider(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string) string {
		t.Helper()
		path := filepath.Join(binDir, name)
		if err := os.WriteFile(path, []byte("#!/bin/true\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	rpcbind := write("rpcbind")
	nfsdcld := write("nfsdcld")
	rpcmountd := write("rpc.mountd")
	local := write("local")

	writeConfigTree(t, root, map[string]string{
		"catalog/apps/rpcbind.yml": fmt.Sprintf(`
name: rpcbind
variables:
  binary: %q
version_from: rpc-mountd
`, rpcbind),
		"catalog/apps/nfsdcld.yml": fmt.Sprintf(`
name: nfsdcld
variables:
  binary: %q
version_from: rpc-mountd
`, nfsdcld),
		"catalog/apps/rpc-mountd.yml": fmt.Sprintf(`
name: rpc-mountd
variables:
  binary: %q
preflight:
  version: { type: command, command: [%q, "-v"] }
`, rpcmountd, rpcmountd),
		"catalog/apps/local.yml": fmt.Sprintf(`
name: local
variables:
  binary: %q
version_from: rpc-mountd
preflight:
  version: { type: command, command: [%q, "--version"] }
`, local, local),
		"services/.keep": "",
		"sermo.yml": "engine: { backend: systemd }\n" +
			"paths:\n  services: [" + filepath.Join(root, "services") + "]\n" +
			"defaults:\n  policy: { cooldown: 5m }\n",
	})
	cfg, err := config.Load(filepath.Join(root, "sermo.yml"), config.WithCatalogDirs(filepath.Join(root, "catalog")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	runner := commandRunner(map[string]execx.Result{
		commandKey(rpcmountd, "-v"):    {Stdout: "rpc.mountd version 2.8.5\n", ExitCode: 0},
		commandKey(local, "--version"): {Stdout: "Local 9.1.0\n", ExitCode: 0},
	})

	reports := List(context.Background(), runner, cfg, config.CategoryApp, false)
	byName := map[string]Report{}
	for _, report := range reports {
		byName[report.Name] = report
	}
	for _, name := range []string{"rpcbind", "nfsdcld"} {
		report := byName[name]
		if report.Version != "rpc.mountd version 2.8.5" || report.VersionShort != "2.8.5" || report.VersionSource != "rpc-mountd" {
			t.Fatalf("%s inherited version = %+v, want rpc-mountd 2.8.5", name, report)
		}
	}
	if report := byName["local"]; report.Version != "Local 9.1.0" || report.VersionSource != "" {
		t.Fatalf("local version should win over version_from: %+v", report)
	}
	if got := runner.Count(rpcmountd, "-v"); got != 1 {
		t.Fatalf("provider version command ran %d times, want 1", got)
	}
}

func TestListIncludesUnversionedTemplateApp(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"php", "php8.4"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeConfigTree(t, root, map[string]string{
		"catalog/apps/php.yml": fmt.Sprintf(`
name: php%%v
display_name: "PHP ${version}"
variables:
  binary: %q
preflight:
  binary: { type: binary, path: "${binary}" }
`, filepath.Join(binDir, "php${version}")),
		"services/.keep": "",
		"sermo.yml": "engine: { backend: systemd }\n" +
			"paths:\n  services: [" + filepath.Join(root, "services") + "]\n" +
			"defaults:\n  policy: { cooldown: 5m }\n",
	})
	cfg, err := config.Load(filepath.Join(root, "sermo.yml"), config.WithCatalogDirs(filepath.Join(root, "catalog")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	reports := List(context.Background(), fakeRunner(nil), cfg, config.CategoryApp, false)
	var names []string
	for _, report := range reports {
		names = append(names, report.Name)
		if !report.Installed || !report.OK {
			t.Fatalf("report %+v should be installed and ok", report)
		}
	}
	if strings.Join(names, ",") != "php,php8.4" {
		t.Fatalf("listed apps = %v, want php,php8.4", names)
	}
}

// fakeRunner answers by binary path; commands without an entry fail like a
// missing binary would.
func fakeRunner(byPath map[string]execx.Result) *execxtest.Runner {
	return &execxtest.Runner{ByName: byPath, Default: execx.Result{ExitCode: 127, Stderr: "not found"}}
}

// commandRunner answers by full command line (see commandKey); any other
// command fails as not found.
func commandRunner(byCommand map[string]execx.Result) *execxtest.Runner {
	return &execxtest.Runner{ByLine: byCommand, Default: execx.Result{ExitCode: 127, Stderr: "not found"}, Err: errors.New("not found")}
}

func commandKey(name string, args ...string) string {
	return execxtest.Line(name, args...)
}

// runnerWithErr answers like fakeRunner but every configured binary also
// reports err, as a broken executable would.
func runnerWithErr(byPath map[string]execx.Result, err error) *execxtest.Runner {
	r := fakeRunner(byPath)
	r.Errs = make(map[string]error, len(byPath))
	for name := range byPath {
		r.Errs[name] = err
	}
	return r
}

// The daemon registers its app watches from presence alone: a slow version
// command (salt-minion starts a Python interpreter) held a loaded host's start
// for minutes. Without probes an installed app reports ok with no version, a
// missing one still reads not installed, and no command runs at all.
func TestListWithoutProbesRunsNoCommand(t *testing.T) {
	root := t.TempDir()
	present := filepath.Join(root, "present")
	if err := os.WriteFile(present, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{AppNames: []string{"missing", "present"}, Apps: map[string]*config.Document{}}
	for name, bin := range map[string]string{"present": present, "missing": filepath.Join(root, "missing")} {
		cfg.Apps[name] = &config.Document{Name: name, Body: map[string]any{
			"name": name,
			"preflight": map[string]any{
				"binary":  map[string]any{"type": "binary", "path": bin},
				"version": map[string]any{"type": "command", "command": []any{bin, "--version"}},
				"health":  map[string]any{"type": "command", "command": []any{bin, "--health"}},
			},
		}}
	}
	reports := List(t.Context(), refusingRunner{t}, cfg, config.CategoryApp, true, WithoutProbes())
	if len(reports) != 2 {
		t.Fatalf("reports = %d, want 2", len(reports))
	}
	byName := map[string]Report{}
	for _, r := range reports {
		byName[r.Name] = r
	}
	if r := byName["present"]; !r.Installed || !r.OK || r.Status != StatusOK || r.Version != "" || r.Binary != present {
		t.Fatalf("present = %+v, want installed and ok with no version", r)
	}
	if r := byName["missing"]; r.Installed || r.Status != StatusNotInstalled {
		t.Fatalf("missing = %+v, want not installed", r)
	}
}

// TestListWithoutProbesStillProbesIdentity pins that an app whose presence is
// decided by version_match is not reported installed from its binary alone: on a
// MariaDB host /usr/sbin/mysqld is mariadbd, and registering a `mysql` watch from
// the path made its first cycle fire "not installed" on every such host.
func TestListWithoutProbesStillProbesIdentity(t *testing.T) {
	root := t.TempDir()
	mysqld := filepath.Join(root, "mysqld")
	if err := os.WriteFile(mysqld, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{AppNames: []string{"mysql"}, Apps: map[string]*config.Document{
		"mysql": {Name: "mysql", Body: map[string]any{
			"name": "mysql",
			"preflight": map[string]any{
				"binary": map[string]any{"type": "binary", "path": mysqld},
				"version": map[string]any{
					"type":          "command",
					"command":       []any{mysqld, "--version"},
					"version_match": map[string]any{"excludes": "MariaDB"},
				},
			},
		}},
	}}
	runner := testRunner{mysqld: {Stdout: "mysqld  Ver 11.4.5-MariaDB for Linux on x86_64\n"}}
	reports := List(t.Context(), runner, cfg, config.CategoryApp, true, WithoutProbes())
	if len(reports) != 1 || reports[0].Installed {
		t.Fatalf("reports = %+v, want mysql not installed (MariaDB answered)", reports)
	}
}

// TestListWithoutProbesIdentityOutcomes pins the startup presence decision for
// an app with version_match: a confirmed identity registers, while a probe that
// timed out leaves the app unregistered (a watch registered on a MariaDB host
// whose probe was merely slow would fire "not installed" on its first cycle).
func TestListWithoutProbesIdentityOutcomes(t *testing.T) {
	root := t.TempDir()
	mysqld := filepath.Join(root, "mysqld")
	if err := os.WriteFile(mysqld, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{AppNames: []string{"mysql"}, Apps: map[string]*config.Document{
		"mysql": {Name: "mysql", Body: map[string]any{
			"name": "mysql",
			"preflight": map[string]any{
				"binary": map[string]any{"type": "binary", "path": mysqld},
				"version": map[string]any{
					"type":          "command",
					"command":       []any{mysqld, "--version"},
					"version_match": map[string]any{"excludes": "MariaDB"},
				},
			},
		}},
	}}
	confirmed := List(t.Context(), testRunner{mysqld: {Stdout: "mysqld  Ver 8.4.3 for Linux on x86_64 (MySQL Community Server - GPL)\n"}}, cfg, config.CategoryApp, false, WithoutProbes())
	if len(confirmed) != 1 || !confirmed[0].Installed || confirmed[0].Status != StatusOK {
		t.Fatalf("confirmed identity: reports = %+v, want mysql installed", confirmed)
	}
	unconfirmed := List(t.Context(), timeoutRunner{}, cfg, config.CategoryApp, true, WithoutProbes())
	if len(unconfirmed) != 1 || unconfirmed[0].Installed {
		t.Fatalf("timed-out identity probe: reports = %+v, want mysql left unregistered", unconfirmed)
	}
}

// refusingRunner fails the test on any command: presence must be decided from
// the filesystem alone.
type refusingRunner struct{ t *testing.T }

func (r refusingRunner) Run(_ context.Context, name string, args ...string) (execx.Result, error) {
	r.t.Helper()
	r.t.Fatalf("command run without probes: %s %v", name, args)
	return execx.Result{}, nil
}

// hungStat blocks like a stat on a hard mount gone dead, until the test ends.
func hungStat(t *testing.T) (stat func(string) (os.FileInfo, error), calls *atomic.Int32) {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	calls = &atomic.Int32{}
	return func(string) (os.FileInfo, error) {
		calls.Add(1)
		<-release
		return nil, fs.ErrNotExist
	}, calls
}

func libraryConfig(name, path string) *config.Config {
	return &config.Config{
		LibraryNames: []string{name},
		Libraries: map[string]*config.Document{
			name: {Name: name, Body: map[string]any{
				"name":      name,
				"preflight": map[string]any{"file": map[string]any{"type": "file", "path": path}},
			}},
		},
	}
}

// A stat with no answer proves nothing about the binary, so it is not "not
// installed", and an inspection or listing that waits for it would hold a watch's
// cycle or a reload's build for as long as the mount stays dead.
func TestInspectGivesUpOnAHungBinary(t *testing.T) {
	const budget = 5 * time.Second
	path := filepath.Join(t.TempDir(), "libhung.so")
	stat, calls := hungStat(t)
	cfg := libraryConfig("libhung", path)

	reports := make(chan Report, 1)
	go func() {
		reports <- InspectCategoryOne(context.Background(), testRunner{}, cfg, config.CategoryLibrary, "libhung", WithStat(stat, 10*time.Millisecond))
	}()
	var report Report
	select {
	case report = <-reports:
	case <-time.After(budget):
		t.Fatalf("inspection did not finish within %s", budget)
	}
	if !report.Hung || !report.Installed || report.OK || IsNotInstalledStatus(report.Status) || !strings.Contains(report.Status, path) {
		t.Fatalf("report = %+v, want a hung binary that is not read as absent", report)
	}

	listed := List(context.Background(), testRunner{}, cfg, config.CategoryLibrary, false, WithStat(stat, 10*time.Millisecond), WithoutProbes())
	if len(listed) != 1 || !listed[0].Hung {
		t.Fatalf("listing = %+v, want the entry kept so its watch survives a reload", listed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("blocked stats = %d, want the first one only", got)
	}
}
