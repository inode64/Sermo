package config

import "testing"

func TestValidateProcessWatchCgroup(t *testing.T) {
	check := map[string]any{"type": "process", "name": "worker", "for": "10m", "cgroup": "/user.slice"}
	entry := map[string]any{"check": check, "then": map[string]any{"hook": map[string]any{"command": []any{"/bin/report"}}}}
	doc := map[string]any{"watches": map[string]any{"workers": entry}}
	assertNoWatchIssues(t, doc)
	for _, invalid := range []any{"", "user.slice", "/user.slice/", "/user.slice/../system.slice", []any{"/user.slice"}} {
		check["cgroup"] = invalid
		assertWatchIssues(t, doc, "cgroup must be a clean absolute path")
	}
	issues := validateService(t, `
name: svc
service: svc
watches:
  workers:
    check: {type: process, name: worker, for: 10m, cgroup: /user.slice}
    then: {hook: {command: [/bin/report]}}
`)
	mustHave(t, issues, "matches host-wide (and can kill)")
	issues = validateService(t, `
name: svc
service: svc
checks:
  workers: {type: process, exe: /usr/bin/worker, cgroup: /user.slice}
`)
	mustHave(t, issues, "cgroup requires a per-PID watch without state")
}
