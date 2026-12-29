---
name: sermo-code-change
description: >-
  Use when adding, extending, fixing or refactoring Sermo code: a check type or
  key, a protocol, a rule or global setting, a CLI command or flag, an MCP
  tool, a web API field or dashboard panel, a notifier, a catalog profile or
  stored state. Lists what has to change together, the omissions no gate
  reports, the defects reviews keep finding and the quickest order to verify.
  Load it with the skill that owns the decision being changed.
---

AGENTS.md owns the workflow and the final gate, and the domain skills own the
design decisions. This skill is about completeness: a Sermo feature is spread
over tables in several packages, and only some of them have a test that notices
a missing entry.

## Find the code

- `docs/configuration.md` and `docs/rules.md` have more than 5000 lines each.
  Find the heading, then print that section only:

  ```sh
  grep -n '^#' docs/rules.md | grep -i mount
  sec() { awk -v h="$2" '/^```/{f=!f} !f&&/^#+ /{n=length($1); if(on&&n<=l)exit; if(!on&&index($0,h)){on=1;l=n}} on' "$1"; }
  sec docs/rules.md 'Stale mounts (`stale_mounts`)'
  ```

- `docs/architecture.md` is short and ends each section with its anchor files.
  Read it when the change crosses the daemon, the engine and the store.
- Start from the closest existing feature, not from a blank file. Its constant
  shows every table it is in, and the commit that added it shows the rest:

  ```sh
  git grep -n -e CheckTypeStaleMounts -e stale_mounts -- ':!*_test.go' ':!internal/web/index.html'
  git log --oneline -S'"stale_mounts"' -- internal/checks/typeinfo.go   # then git show --stat
  ```

## What changes together

"Caught" names what fails when the entry is missing. "Silent" entries pass
every test and `docs-sync`: check them by hand.

| Change | Caught | Silent |
|---|---|---|
| Check type | `builtinCheckSpecs` and `singleShotCheckValidators` against each other; its row in the `docs/rules.md` table | `checkReadingsByType` and `watchTypeConditionBuilders` (the dashboard shows nothing useful), `graphMetrics`, the `levels:` table in `internal/checks/levels.go`, its own section in `docs/rules.md`, `docs/sermo-all.yml` |
| Check key | the key's name somewhere in `docs/`, if its constant is named like the others in `internal/checks/config_keys.go` | the validator: the builder reads the key, nothing checks its type or value; the condition shown in the dashboard; `docs/sermo-all.yml` |
| Key in `Result.Data` | tests that compare the whole map | the reading in `internal/app/checkreadings.go`, the data keys listed in `docs/rules.md` |
| Protocol | the protocol list in `docs/rules.md` | its options and expectations in the same document |
| CLI command | nothing | `commandUsages` and `commandGroups` in `internal/cli/usage.go`, `docs/cli.md`, the README pair if it lists commands. Once it has help, a missing group is caught. Shell completion reads its usage lines: a new placeholder in capitals needs its names in `placeholderValues` of `internal/cli/complete.go` |
| CLI flag | a flag in the help that is not declared | the command's entry in `commandUsages`, `docs/cli.md`, and the MCP tool that runs the command |
| MCP tool | its case in `internal/mcp/mcptest/cases.go` | the table in `docs/mcp.md`; the access level, which is a safety decision |
| Web API field | nothing | `internal/web/src/app.js`, a case in `tests/web/dashboard.spec.js`, `make web` |
| Operator control | nothing | the same action in the dashboard, `sermoctl` and MCP, recording the same event through `internal/app/manual_events.go` |
| Catalog profile | its YAML is validated | its section in `docs/services.md`, a test of the behavior it adds |
| Value kept between cycles | nothing | a configuration reload and a daemon restart: see below |

An unknown key in a check entry is accepted by `config validate`. So a check
key that is misspelt in the validator, the example or the documentation looks
correct everywhere. Prove the key with a test that breaks its value and expects
the error, and one that changes the check's result.

A host watch validates its `check:` block in
`internal/config/validate_watches.go` and does not pass through the section
validator of service checks. A key common to all types needs both paths.

## Defects reviews keep finding

Look for these in your own diff before you call it finished.

- **No answer read as an answer.** A timeout, a partial read or a permission
  error is not "absent", "zero" or "stopped". Return the unavailable result
  and name what could not be read. A partial count proves only what it already
  reaches. The opposite also happens: a proven absence, such as an empty
  pidfile, reported as an error blocks every later operation.
- **Builder and validator disagree.** One accepts `443` and the other only
  `"443"`, or validation accepts a key that nothing reads. Parse through
  `internal/cfgval` or one function that both call, and test the unquoted form.
- **Memory lost or repeated on reload.** Baselines, open incidents, cooldowns
  and refusals must survive a reload while their definition is unchanged, and
  go when it changes. State that could not be read at startup must not be
  overwritten, nor taken for "no history".
- **State read once, used later.** An operation, an exit or an unmount can
  happen between the check and the action. Read again just before acting, and
  discard readings taken while an operation ran.
- **Several conditions merged.** With several limits, decide whether each one
  counts on its own, and test one breached while the others hold.
- **Zero or empty dropped on the way out.** An omitted JSON field, a `0` shown
  as missing, or 99.99 rounded to 100%.

A regression test counts only if it fails without the fix. Remove the fix, see
it fail for the expected reason, and restore it.

## Verify

Install the web and Markdown tools with Node.js 24 and pnpm 12 using
`pnpm install --frozen-lockfile --ignore-scripts`. After changing the lockfile,
run `make yaml-fmt` and verify the frozen install again.

Go from cheap to expensive, and run the full gate once, at the end:

1. While editing: `go test -shuffle=on -run 'TestName' ./internal/<pkg>/`.
2. When the change is complete: `go test -shuffle=on ./cmd/... ./internal/... ./tools/...`.
   With a warm cache the whole suite takes about as long as `internal/config`
   alone, so do not guess which packages depend on yours.
3. `bin/custom-gcl run ./internal/<pkg>/...` for each package you changed.
4. `make docs-sync markdown-check` after any documentation or skill change.
5. For the dashboard: `make web`, then
   `pnpm exec playwright test --project=desktop -g 'part of the title'`. The full
   browser suite is the slowest step.
6. The final command that AGENTS.md gives for the kind of change.

Failures that come from the machine and not from the change:

- `make check` runs its steps side by side and prints each one whole when it
  ends. What failed is right above its `*** [Makefile:…]` line, not always at the
  end of the output. `GATE_JOBS=1` runs one step at a time, for a machine short of
  memory: four of the largest analyzers together take about 12 GiB.
- The Python analyzers run from `bin/python-tools`, which `make` builds at the
  versions of `scripts/requirements.txt`. After a system Python upgrade they fail
  with `No module named …`; `make -B python-tools` builds them again.
- A full `/var/tmp` or `/tmp` breaks the linters: their caches live in the first
  and the Go modules in the second, one directory per checkout path. A long
  temporary directory path breaks the tests that create Unix sockets.

Report any step you could not run and why. Do not replace it with a narrower
one without saying so.
