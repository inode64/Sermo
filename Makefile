BIN := bin
CGO_ENABLED ?= 0
GOAMD64 ?= v1
GO_BUILD_ENV := CGO_ENABLED=$(CGO_ENABLED) GOAMD64=$(GOAMD64)
PRODUCT_GO_PACKAGES := ./cmd/... ./internal/...
TOOL_GO_PACKAGES := ./tools/...
# Test-support packages are imported only from _test files, so no product
# entrypoint reaches them; production-deadcode and unused-globals skip them and
# every other gate still analyzes them.
TEST_SUPPORT_GO_PACKAGES := sermo/internal/execx/execxtest sermo/internal/mcp/mcptest
PRODUCT_ANALYSIS_PACKAGES = $(filter-out $(TEST_SUPPORT_GO_PACKAGES),$(shell go list $(PRODUCT_GO_PACKAGES)))
GO_PACKAGES := $(PRODUCT_GO_PACKAGES) $(TOOL_GO_PACKAGES)

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# Go linker flags for -ldflags. Named GO_LDFLAGS (not LDFLAGS) so Gentoo and
# other distro build environments can export LDFLAGS=-Wl,... without breaking
# go build. GO_BUILD_LDFLAGS appends Sermo's required metadata so overriding
# GO_LDFLAGS cannot detach the binary from SERMO_DATADIR's catalog.
GO_LDFLAGS ?= -s -w
GO_BUILD_LDFLAGS = $(GO_LDFLAGS) -X sermo/internal/buildinfo.Version=$(VERSION) -X sermo/internal/config.defaultCatalogDir=$(SERMO_DATADIR)/catalog

# Standard GNU-style install variables. Override on the command line, e.g.
#   make install DESTDIR=/tmp/stage PREFIX=/usr
# DESTDIR stages the install under a temporary root (for packaging); the rest
# follow the GNU directory conventions.
DESTDIR ?=
PREFIX ?= /usr
prefix ?= $(PREFIX)
exec_prefix ?= $(prefix)
bindir ?= $(exec_prefix)/bin
# On merged-/usr systems (for example Gentoo hosts with /usr/sbin -> /usr/bin),
# staging a package with a real usr/sbin directory can replace that symlink when
# the archive is extracted. If the live sbin path is a symlink to bindir, collapse
# the default install path for sermod to bindir. Packagers can still override
# sbindir explicitly when they need a distinct sbin directory.
default_sbindir = $(shell sbin='$(exec_prefix)/sbin'; bin='$(bindir)'; if [ -L "$$sbin" ] && [ "$$(readlink -f "$$sbin" 2>/dev/null)" = "$$(readlink -f "$$bin" 2>/dev/null)" ]; then printf '%s' "$$bin"; else printf '%s' "$$sbin"; fi)
sbindir ?= $(default_sbindir)
datarootdir ?= $(prefix)/share
datadir ?= $(datarootdir)
sysconfdir ?= /etc
localstatedir ?= /var

# Sermo-specific locations derived from the standard dirs.
SERMO_CONFDIR ?= $(sysconfdir)/sermo
SERMO_DATADIR ?= $(datadir)/sermo
SERMO_EXAMPLEDIR ?= $(SERMO_DATADIR)/examples
SERMO_RUNDIR ?= /run/sermo
SERMO_STATEDIR ?= $(localstatedir)/lib/sermo
SYSTEMD_UNITDIR ?= /usr/lib/systemd/system
TMPFILESDIR ?= /usr/lib/tmpfiles.d
OPENRC_INITDIR ?= $(sysconfdir)/init.d
# The interpreter of the OpenRC scripts, which tells whether this host has OpenRC.
OPENRC_RUN ?= /sbin/openrc-run
LOGROTATEDIR ?= $(sysconfdir)/logrotate.d
MCP_PROGRAMSDIR ?= /usr/share/mcp-programs
BASH_COMPLETIONDIR ?= $(datadir)/bash-completion/completions

INSTALL ?= install
install_dirs = @set -e; for d in $(1); do \
	if [ ! -d "$$d" ]; then \
		$(INSTALL) -d -m 755 "$$d"; \
	fi; \
done

# Nested module for the dashboard bundler. esbuild is a tool dependency of
# this package only; sermod embeds the committed index.html and never links it.
WEB_BUILD_DIR := internal/web/build

# Developer tools: Go binaries in ~/go/bin; user scripts in ~/.local/bin.
LINT_PATH = PATH="$(HOME)/go/bin:$(HOME)/.local/bin:$(PATH)"
# Go, npm, staticcheck and golangci-lint write caches. Keep the defaults outside
# ~/.cache for restricted shells, but scope them to the checkout path so agent
# worktrees do not reuse stale absolute paths after a worktree is removed.
# They take gigabytes and /tmp is often in memory, so they go to /var/tmp where
# the shell may write there. The modules stay in /tmp: systemd-tmpfiles removes
# from /var/tmp the files written 30 days ago, and Go never renews a module.
ifeq ($(origin LINT_CACHE_DIR),undefined)
LINT_CACHE_NAME := sermo-lint-cache-$(shell pwd | sed 's#[^A-Za-z0-9_.-]#_#g')
LINT_CACHE_DIR := $(shell test -w /var/tmp && echo /var/tmp || echo /tmp)/$(LINT_CACHE_NAME)
GOMODCACHE ?= /tmp/$(LINT_CACHE_NAME)/go-mod
endif
GOCACHE ?= $(LINT_CACHE_DIR)/go-build
GOMODCACHE ?= $(LINT_CACHE_DIR)/go-mod
npm_config_cache ?= $(LINT_CACHE_DIR)/npm
export GOCACHE GOMODCACHE npm_config_cache
LINT_CACHE_ENV = $(LINT_PATH) XDG_CACHE_HOME="$${XDG_CACHE_HOME:-$(LINT_CACHE_DIR)}" GOCACHE="$${GOCACHE:-$(LINT_CACHE_DIR)/go-build}"

# Rewrite the directories baked into the packaged files to the chosen ones. The
# word boundary keeps /run/sermod.pid, the pidfile of OpenRC's supervisor.
dirs_subst = -e 's|/etc/sermo|$(SERMO_CONFDIR)|g' -e 's|/run/sermo\b|$(SERMO_RUNDIR)|g' -e 's|/var/lib/sermo|$(SERMO_STATEDIR)|g'
unit_subst = sed -e 's|/usr/bin/sermod|$(sbindir)/sermod|g' $(dirs_subst)
mcp_program_subst = sed -e 's|/usr/bin/sermoctl|$(bindir)/sermoctl|g'
config_subst = sed -e 's|/usr/share/sermo|$(SERMO_DATADIR)|g' $(dirs_subst)
tmpfiles_subst = sed $(dirs_subst)

.PHONY: all build build-candidate-sermoctl test unit-test vet fmt fmt-check lint go-fix-check staticcheck golangci govulncheck web-build-lint production-staticcheck production-deadcode unused-globals modules-check actions-lint analyzer-pins-check race fuzz deadcode capslock quality-report cover-gate custom-gcl scripts-lint scripts-test semgrep yaml-fmt yaml-fmt-check yaml-lint yaml-validate markdown-check web web-check web-lint web-e2e validate check check-code cover tidy clean \
        install install-bin install-catalog install-examples install-config install-templates install-tmpfiles install-systemd install-openrc install-mcp-programs install-completion \
        uninstall release

all: build

build:
	$(GO_BUILD_ENV) go build -trimpath -buildvcs=false -ldflags '$(GO_BUILD_LDFLAGS)' -o $(BIN)/sermoctl ./cmd/sermoctl
	$(GO_BUILD_ENV) go build -trimpath -buildvcs=false -ldflags '$(GO_BUILD_LDFLAGS)' -o $(BIN)/sermod ./cmd/sermod

# The fleet updater builds this second CLI with SERMO_DATADIR pointing at its
# run-specific remote staging tree. It validates the candidate binary and
# candidate catalog together before any live path is replaced.
build-candidate-sermoctl:
	$(GO_BUILD_ENV) go build -trimpath -buildvcs=false -ldflags '$(GO_BUILD_LDFLAGS)' -o $(BIN)/sermoctl-candidate ./cmd/sermoctl

# Python analyzers, at the versions CI runs. Like CUSTOM_GCL, they are built into
# bin/ from the file that pins them, and again only when it changes.
PYTHON_TOOLS_DIR := bin/python-tools
PYTHON_TOOLS := $(PYTHON_TOOLS_DIR)/.installed

$(PYTHON_TOOLS): scripts/requirements.txt
	@echo "python-tools"
	@python3 -m venv --clear $(PYTHON_TOOLS_DIR)
	@$(PYTHON_TOOLS_DIR)/bin/pip install --quiet --disable-pip-version-check -r $<
	@touch $@

.PHONY: python-tools
python-tools: $(PYTHON_TOOLS)

# The gates run their steps side by side: most steps are one analyzer that keeps a
# few cores busy for a few seconds, and the browser tests mostly wait. Each step
# prints its output whole when it ends. GATE_JOBS=1 runs them one after another.
GATE_JOBS ?= 4
run_steps = @$(MAKE) --no-print-directory --jobs=$(GATE_JOBS) --output-sync=target

# yamlfmt comes from go install; the Python tools from PYTHON_TOOLS.
YAMLFMT ?= yamlfmt
YAMLLINT ?= $(PYTHON_TOOLS_DIR)/bin/yamllint
MARKDOWNLINT ?= ./node_modules/.bin/markdownlint
PLAYWRIGHT ?= ./node_modules/.bin/playwright
SHELLCHECK ?= shellcheck
RUFF ?= $(PYTHON_TOOLS_DIR)/bin/ruff
MYPY ?= $(PYTHON_TOOLS_DIR)/bin/mypy
SEMGREP ?= $(PYTHON_TOOLS_DIR)/bin/semgrep
# For the scripts that import PyYAML, which yamllint brings along.
PYTHON_YAML := $(PYTHON_TOOLS_DIR)/bin/python3
SEMGREP_TARGETS = cmd internal tools
DEADCODE_PRODUCTION_ALLOWLIST := tools/deadcode-production.allow
CAPSLOCK_MODULE := github.com/google/capslock/cmd/capslock
CAPSLOCK_VERSION := v0.3.4
ACTIONLINT ?= actionlint
FUZZ_TIME ?= 15s
# gocognit, gocyclo, dupl and perfsprint are blocking linters. Keep a focused
# cyclomatic-complexity report available for direct inspection.
QUALITY_REPORT_LINTERS = gocyclo
SCRIPT_SH = .githooks/commit-msg .githooks/pre-push internal/cli/sermoctl.bash packaging/release.sh \
	packaging/debian/postinst packaging/debian/prerm packaging/debian/postrm
# OpenRC's interpreter is unknown to shellcheck; the script body is POSIX sh.
OPENRC_SCRIPT = packaging/openrc/sermod
SCRIPT_PY = scripts/*.py
PRIVATE_SCRIPT_PATHS = scripts/remote-deploy scripts/open_sermo_dashboards.py scripts/test_open_sermo_dashboards.py
# The fleet-name scan has to know the fleet, so it lives in the operator's private
# repository next to this checkout, which also installs it as a pre-push hook.
# Without it, as in CI, the scan is skipped.
PRIVACY_CHECK ?= ../herramientas-proyectos/comprobar-privacidad.py

yaml-fmt: $(PYTHON_TOOLS)
	@$(LINT_PATH) YAMLFMT="$(YAMLFMT)" $(PYTHON_YAML) scripts/yaml_format_check.py --write

yaml-fmt-check: $(PYTHON_TOOLS)
	@$(LINT_PATH) YAMLFMT="$(YAMLFMT)" $(PYTHON_YAML) scripts/yaml_format_check.py

yaml-lint: $(PYTHON_TOOLS)
	@$(LINT_PATH) YAMLLINT="$(YAMLLINT)" $(PYTHON_YAML) scripts/yaml_format_check.py --lint

yaml-validate: yaml-fmt-check yaml-lint

# Markdown lint for tracked docs and agent guidance (markdownlint-cli via npm).
markdown-check:
	@git ls-files -z -- '*.md' | $(LINT_PATH) xargs -0 -r $(MARKDOWNLINT) --config .markdownlint.yml

# Regenerate the embedded dashboard (internal/web/index.html) and login page
# (internal/web/login.html) from their sources
# in internal/web/src using esbuild's Go API (in-process, no Node/npm). esbuild
# lives in the nested WEB_BUILD_DIR module so sermod/sermoctl never require it.
# Run this after editing anything under internal/web/src and commit the result.
web:
	go run -C $(WEB_BUILD_DIR) . -src ../src -out ../index.html -login-out ../login.html

# Fail if the committed internal/web/index.html is out of date with its sources.
# Modeled on fmt-check; runs in CI via validate so a stale bundle can't land.
web-check:
	@set -e; tmp="$$(mktemp)"; tmplogin="$$(mktemp)"; \
	trap 'rm -f "$$tmp" "$$tmplogin"' EXIT; \
	go run -C $(WEB_BUILD_DIR) . -src ../src -out "$$tmp" -login-out "$$tmplogin"; \
	if ! cmp -s "$$tmp" internal/web/index.html || ! cmp -s "$$tmplogin" internal/web/login.html; then \
		echo "internal/web/index.html or login.html is stale; run 'make web' and commit the result"; \
		exit 1; \
	fi

# Static analysis for the authored dashboard modules and browser tests. The
# vendored lit-html module and generated bundle are excluded in eslint.config.mjs.
web-lint:
	@npm run --silent lint:web
	@npm run --silent lint:css

# Browser-level dashboard flows and WCAG 2.2 AA checks. The fixture server
# serves the committed bundle and Playwright intercepts APIs with deterministic
# data, so this never starts sermod or performs service operations.
# The bundle is checked here and not in a prerequisite: make starts a goal that
# has to wait for one after all the others, and this is the longest step.
web-e2e:
	@$(MAKE) --no-print-directory web-check
	@$(PLAYWRIGHT) test

# Known vulnerabilities in the npm dependency tree, the JavaScript counterpart
# of govulncheck. Manual and advisory, not part of `make check`: every npm
# dependency is a development tool, and an advisory in a transitive package with
# no patched release would hold the gate red with nothing to fix in this tree.
# Dependabot (.github/dependabot.yml) raises the updates that do exist.
npm-audit:
	@echo "npm audit"
	@npm audit --audit-level=high

# Shell and Python helper scripts (git hooks, gates, YAML normalization).
scripts-lint: $(PYTHON_TOOLS)
	@echo "shellcheck $(SCRIPT_SH)"
	@$(LINT_PATH) $(SHELLCHECK) $(SCRIPT_SH)
	@$(LINT_PATH) $(SHELLCHECK) --shell=sh $(OPENRC_SCRIPT)
	@echo "ruff check $(SCRIPT_PY)"
	@$(LINT_PATH) $(RUFF) check $(SCRIPT_PY)
	@echo "mypy --strict $(SCRIPT_PY)"
	@$(LINT_PATH) $(MYPY) --strict --ignore-missing-imports --cache-dir "$(LINT_CACHE_DIR)/mypy" $(SCRIPT_PY)

scripts-test: $(PYTHON_TOOLS)
	@echo "script unit tests"
	@$(PYTHON_YAML) -m unittest discover -s scripts -p 'test_*.py'

# The custom golangci-lint binary and x/tools commands have multiple install
# surfaces. Keep their shared versions synchronized and every CI pin immutable.
analyzer-pins-check:
	@$(LINT_PATH) python3 scripts/check_analyzer_pins.py

privacy-check:
	@tracked="$$(git ls-files -- $(PRIVATE_SCRIPT_PATHS))"; \
	if [ -n "$$tracked" ]; then \
		echo "operator-owned scripts must remain untracked:"; \
		echo "$$tracked"; \
		exit 1; \
	fi
	@if [ -f "$(PRIVACY_CHECK)" ]; then python3 "$(PRIVACY_CHECK)" .; \
	else echo "privacy-check: no $(PRIVACY_CHECK); fleet-name scan skipped"; fi

# Documentation that describes the code must keep describing the code: cited
# source paths, identifiers named by skills, the linter roll-call, operator
# config keys and EN/ES parity. Each check exists because that drift reached the
# repository at least once and no other tool in the gate can see it.
docs-sync:
	@echo "docs-sync"
	@$(LINT_PATH) python3 scripts/docs_sync_check.py

LINT_STEPS := golangci staticcheck deadcode production-staticcheck unused-globals govulncheck semgrep web-build-lint fmt-check go-fix-check analyzer-config-check
VALIDATE_STEPS := $(LINT_STEPS) yaml-fmt-check yaml-lint docs-sync modules-check markdown-check web-lint privacy-check scripts-lint scripts-test actions-lint analyzer-pins-check
TEST_STEPS := unit-test cover-gate

# Some browser tests assert on short time windows, so the other steps leave the CPU
# to them. make runs a recipe line as SHELL .SHELLFLAGS LINE.
$(TEST_STEPS) vet $(VALIDATE_STEPS): SHELL := nice
$(TEST_STEPS) vet $(VALIDATE_STEPS): .SHELLFLAGS := /bin/sh -c

# These run in full every time, with nothing cached, and spend a third of their CPU
# collecting garbage. golangci-lint is left out: it would take 8 GiB.
$(TEST_STEPS) deadcode production-deadcode unused-globals govulncheck: export GOGC ?= 400

# Formatting and static analysis gates, and the browser tests.
validate:
	$(run_steps) web-e2e $(VALIDATE_STEPS)

# GO_TEST_FLAGS defaults to -shuffle=on so order-dependent tests surface
# locally and in CI. Override for a stable order when debugging:
#   make test GO_TEST_FLAGS=
GO_TEST_FLAGS ?= -shuffle=on

# Tests never see the host's installed catalog: on a workstation that runs Sermo
# the default catalog directory would otherwise validate every fixture against
# whatever version is installed there. CI has no such directory, so pointing the
# default at a path that cannot exist makes both environments identical.
GO_TEST_LDFLAGS = -X sermo/internal/config.defaultCatalogDir=/nonexistent/sermo-test-catalog

# Every package but the safety ones, whose only run is the one cover-gate measures.
UNIT_TEST_PACKAGES = $(filter-out $(SAFETY_PACKAGES:./%=sermo/%),$(shell go list $(GO_PACKAGES)))

unit-test:
	@echo "go test $(GO_PACKAGES) minus the packages of cover-gate"
	@go test $(GO_TEST_FLAGS) -ldflags '$(GO_TEST_LDFLAGS)' $(UNIT_TEST_PACKAGES)
	go test -C $(WEB_BUILD_DIR) $(GO_TEST_FLAGS) .

test:
	$(run_steps) web-e2e $(TEST_STEPS) $(VALIDATE_STEPS)

vet:
	go vet $(GO_PACKAGES)
	go vet -C $(WEB_BUILD_DIR) .

fmt:
	gofmt -w internal cmd tools
	$(LINT_PATH) goimports -w internal cmd tools

fmt-check:
	@out="$$(gofmt -l internal cmd tools)"; \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	@out="$$( $(LINT_PATH) goimports -l internal cmd tools)"; \
	if [ -n "$$out" ]; then echo "goimports needed:"; echo "$$out"; exit 1; fi

# Safety packages for NilAway and cover-gate. Operation/process own start/stop/
# signal paths; locks/rules/config gate remediation policy and untrusted YAML.
SAFETY_PACKAGES := ./internal/operation ./internal/process ./internal/locks ./internal/rules ./internal/config
# golangci-lint carrying the NilAway module plugin. NilAway is not a stock
# linter, so the gate needs a bespoke binary built from .custom-gcl.yml; plain
# `golangci-lint run` fails with `plugin "nilaway" not found` against our config.
# That file only pins what to compile in — every linter, NilAway included, is
# configured in .golangci.yml and runs in the single `custom-gcl run` below.
# Both versions are pinned there, so the binary is rebuilt only when it changes.
CUSTOM_GCL := bin/custom-gcl

$(CUSTOM_GCL): .custom-gcl.yml
	@echo "golangci-lint custom"
	@$(LINT_CACHE_ENV) golangci-lint custom

custom-gcl: $(CUSTOM_GCL)

# Exercise the actual config against forbidden imports and permitted exceptions.
# Schema validation alone cannot detect a glob that silently matches no files.
.PHONY: analyzer-config-check
analyzer-config-check: $(CUSTOM_GCL) $(PYTHON_TOOLS)
	@$(LINT_CACHE_ENV) $(CUSTOM_GCL) config verify
	@$(LINT_CACHE_ENV) $(PYTHON_YAML) scripts/check_depguard.py --binary $(CUSTOM_GCL)

# Static analysis. Finds Go-installed tools in ~/go/bin: staticcheck, govulncheck
# and deadcode. custom-gcl carries gosec, NilAway, revive and focused bug
# analyzers, all configured in .golangci.yml; unusedglobals is repository code.
lint:
	$(run_steps) $(LINT_STEPS)

go-fix-check:
	@echo "go fix -diff $(GO_PACKAGES)"
	@go fix -diff $(GO_PACKAGES)

staticcheck:
	@echo "staticcheck -checks=all $(GO_PACKAGES)"
	@$(LINT_CACHE_ENV) staticcheck -checks=all $(GO_PACKAGES)

golangci: $(CUSTOM_GCL)
	@echo "custom-gcl run (includes nilaway, revive)"
	@$(LINT_CACHE_ENV) $(CUSTOM_GCL) run $(GO_PACKAGES)

govulncheck:
	@echo "govulncheck $(GO_PACKAGES)"
	@$(LINT_CACHE_ENV) govulncheck $(GO_PACKAGES)

web-build-lint: $(CUSTOM_GCL)
	@echo "web-build nested module (vet, staticcheck, custom-gcl, govulncheck)"
	@go vet -C $(WEB_BUILD_DIR) .
	@go fix -C $(WEB_BUILD_DIR) -diff .
	@$(LINT_CACHE_ENV) sh -c 'cd $(WEB_BUILD_DIR) && staticcheck -checks=all . && govulncheck . && "$(CURDIR)/$(CUSTOM_GCL)" run --disable=gomodguard_v2 .'

# The ordinary Staticcheck pass includes tests, so a private production symbol
# referenced only by a test appears live. Cover both shipped Linux build
# variants: build-tag drift must not hide dead code in either CGO implementation.
# The additional unparam pass checks private signatures with its defaults.
# Exported interface implementations retain the full configured lint pass above.
production-staticcheck: $(CUSTOM_GCL)
	@set -e; for cgo in 0 1; do \
		echo "CGO_ENABLED=$$cgo staticcheck -tests=false -checks=U1000 $(PRODUCT_GO_PACKAGES)"; \
		CGO_ENABLED=$$cgo $(LINT_CACHE_ENV) staticcheck -tests=false -checks=U1000 $(PRODUCT_GO_PACKAGES); \
		CGO_ENABLED=$$cgo $(LINT_CACHE_ENV) $(CUSTOM_GCL) run --no-config --allow-parallel-runners --tests=false --enable-only=unparam $(PRODUCT_GO_PACKAGES); \
	done
	@echo "web-build staticcheck -tests=false -checks=U1000 ."
	@$(LINT_CACHE_ENV) sh -c 'cd $(WEB_BUILD_DIR) && staticcheck -tests=false -checks=U1000 .'

# Constants, variables and type aliases are legal even with no readers, and
# exported objects are intentionally outside Staticcheck U1000. Resolve all
# production references across package boundaries, and distinguish struct-field
# writes from reads, while excluding _test.go and loading both Linux CGO variants.
unused-globals:
	@set -e; for cgo in 0 1; do \
		echo "CGO_ENABLED=$$cgo unusedglobals $(PRODUCT_GO_PACKAGES) minus $(TEST_SUPPORT_GO_PACKAGES)"; \
		CGO_ENABLED=$$cgo go run ./tools/unusedglobals $(PRODUCT_ANALYSIS_PACKAGES); \
	done
	@echo "unusedglobals -dir $(WEB_BUILD_DIR) ."
	@go run ./tools/unusedglobals -dir $(WEB_BUILD_DIR) .

# Repository invariants that no generic Go linter can express: depguard bounds
# imports, these bound what may be *called* once an import is allowed. Each rule
# in .semgrep/rules/ is verified in both directions, and the --test pass makes
# that permanent: .semgrep/tests/ annotates the lines each rule must flag and
# the lines it must not, and semgrep exits non-zero when a rule stops agreeing.
# A rule that matches nothing is the same silent no-op that govet and revive
# were here before, so it has to prove itself on every run.
# --strict fails on a file semgrep only partly parses: its Go grammar lags the
# language (1.189 cannot parse Go 1.27 generic methods) and would otherwise skip
# that code with a warning --quiet hides. It also fails on a rule that runs out
# of time, so --timeout leaves a loaded machine more than the default 5 s for
# each rule and file.
semgrep: $(PYTHON_TOOLS)
	@echo "semgrep --test .semgrep/rules"
	@out="$$($(LINT_PATH) $(SEMGREP) --test --config .semgrep/rules/ --metrics=off .semgrep/tests/ 2>&1)" \
	  || { echo "$$out"; exit 1; }
	@echo "semgrep .semgrep/rules"
	@$(LINT_PATH) $(SEMGREP) --config .semgrep/rules/ --metrics=off --error --quiet --strict --timeout 60 $(SEMGREP_TARGETS)

# Verify module checksums and fail when the dependency manifests are not tidy.
modules-check:
	@go mod verify
	@go mod tidy -diff
	@go -C $(WEB_BUILD_DIR) mod verify
	@go -C $(WEB_BUILD_DIR) mod tidy -diff

# Validate GitHub Actions syntax, expressions, action inputs, and unsafe shell use.
actions-lint:
	@$(LINT_PATH) $(ACTIONLINT)

# Race instrumentation is substantially slower than normal tests, so CI runs it
# in its own job instead of extending the default PR gate.
race:
	go test -race -count=1 $(GO_TEST_FLAGS) -ldflags '$(GO_TEST_LDFLAGS)' $(GO_PACKAGES)

# Keep fuzzing bounded and focused on untrusted configuration and safety
# parsers. Each Fuzz* runs for FUZZ_TIME; scheduled CI can raise FUZZ_TIME.
# GO_TEST_FLAGS is intentionally not applied: -shuffle is meaningless for -fuzz.
fuzz:
	@echo "fuzz config (LoadGlobal, LoadDocument) $(FUZZ_TIME)"
	go test -run '^$$' -fuzz '^FuzzLoadGlobal$$' -fuzztime=$(FUZZ_TIME) ./internal/config
	go test -run '^$$' -fuzz '^FuzzLoadDocument$$' -fuzztime=$(FUZZ_TIME) ./internal/config
	@echo "fuzz process (ParseSelectors, ParseStopPolicy, ParseKillOnlyIf, ParseSignal, ParseKillSignal) $(FUZZ_TIME)"
	go test -run '^$$' -fuzz '^FuzzParseSelectors$$' -fuzztime=$(FUZZ_TIME) ./internal/process
	go test -run '^$$' -fuzz '^FuzzParseStopPolicy$$' -fuzztime=$(FUZZ_TIME) ./internal/process
	go test -run '^$$' -fuzz '^FuzzParseKillOnlyIf$$' -fuzztime=$(FUZZ_TIME) ./internal/process
	go test -run '^$$' -fuzz '^FuzzParseSignal$$' -fuzztime=$(FUZZ_TIME) ./internal/process
	go test -run '^$$' -fuzz '^FuzzParseKillSignal$$' -fuzztime=$(FUZZ_TIME) ./internal/process
	@echo "fuzz rules (ParseRules) $(FUZZ_TIME)"
	go test -run '^$$' -fuzz '^FuzzParseRules$$' -fuzztime=$(FUZZ_TIME) ./internal/rules

# deadcode exits successfully on findings. Fail on its output too, including
# unused test helpers, before looking for functions reached only by tests.
deadcode:
	@set -eu; tmp=$$(mktemp); trap 'rm -f "$$tmp"' EXIT; \
		for cgo in 0 1; do \
			echo "CGO_ENABLED=$$cgo deadcode -test $(GO_PACKAGES)"; \
			CGO_ENABLED=$$cgo $(LINT_PATH) deadcode -test $(GO_PACKAGES) > "$$tmp"; \
			cat "$$tmp"; test ! -s "$$tmp"; \
			$(MAKE) --no-print-directory production-deadcode CGO_ENABLED=$$cgo; \
		done

# Production-only: functions reachable solely from tests look live to
# `deadcode -test`. Reflection and build tags can still false-positive, so
# tools/deadcode-production.allow is the reviewed exception list. Unexpected
# or stale entries fail the gate.
production-deadcode:
	@echo "deadcode production-only $(PRODUCT_GO_PACKAGES) minus $(TEST_SUPPORT_GO_PACKAGES)"
	@set -e; tmp="$$(mktemp)"; trap 'rm -f "$$tmp"' EXIT; \
		$(LINT_PATH) deadcode -f='{{range .Funcs}}{{printf "%s\t%s\t%v\n" $$.Path .Name .Position}}{{end}}' $(PRODUCT_ANALYSIS_PACKAGES) >"$$tmp"; \
		awk -F '\t' ' \
			FILENAME == ARGV[1] { if ($$0 !~ /^#/ && NF >= 2) allowed[$$1 FS $$2] = 1; next } \
			{ key = $$1 FS $$2; if (key in allowed) { seen[key] = 1; permitted++; next } unexpected++; print $$3 ": unreachable in production: " $$2 } \
			END { \
				for (key in allowed) if (!(key in seen)) { stale++; print "stale deadcode allowlist entry: " key } \
				print "deadcode production-only summary: " (permitted + 0) " permitted, " (unexpected + 0) " unexpected, " (stale + 0) " stale"; \
				if ((unexpected + stale) > 0) exit 1 \
			}' $(DEADCODE_PRODUCTION_ALLOWLIST) "$$tmp"

# Advisory only (not part of lint/check): capability report for cmd and
# internal packages. It classifies privileged stdlib reachability (network,
# exec, filesystem, unsafe) so a new dependency's extra powers are visible
# without failing the PR gate.
capslock:
	@echo "capslock -packages ./cmd/...,./internal/..."
	@$(LINT_CACHE_ENV) go run $(CAPSLOCK_MODULE)@$(CAPSLOCK_VERSION) -packages ./cmd/...,./internal/...

# Advisory only (not part of lint/check): keep the remaining cyclomatic
# complexity baseline visible while it is reduced in focused refactors.
# golangci-lint uses exit code 1 when it reports findings; preserve other
# non-zero codes as analyzer failures.
#
# It must use the custom binary like `lint` does: .golangci.yml declares the
# NilAway module plugin, so a stock golangci-lint exits 3 with `plugin
# "nilaway" not found` — a code this target correctly refuses to swallow.
quality-report: $(CUSTOM_GCL)
	@out="$$(mktemp)"; status=0; \
	$(LINT_CACHE_ENV) $(CUSTOM_GCL) run --enable-only=$(QUALITY_REPORT_LINTERS) --output.text.path "$$out" $(GO_PACKAGES) || status="$$?"; \
	cat "$$out"; \
	rm -f "$$out"; \
	if [ "$$status" -ne 0 ] && [ "$$status" -ne 1 ]; then exit "$$status"; fi

# Everything CI enforces: vet, formatting, static analysis, YAML gates, tests,
# and the safety-package coverage floor.
check:
	$(run_steps) web-e2e $(TEST_STEPS) vet $(VALIDATE_STEPS)

# `make check` without the browser tests, which CI runs in jobs of their own.
check-code:
	$(run_steps) $(TEST_STEPS) vet web-check $(VALIDATE_STEPS)

# Coverage: print the total and write a browsable HTML report.
cover: validate
	go test $(GO_TEST_FLAGS) -ldflags '$(GO_TEST_LDFLAGS)' -coverprofile=coverage.out $(GO_PACKAGES)
	@go tool cover -func=coverage.out | tail -1
	@go tool cover -html=coverage.out -o coverage.html
	@echo "wrote coverage.html"

# No-regression statement-coverage floor on safety packages (see scripts/cover_gate.py).
# The only run of these packages in `make test` and `make check`.
cover-gate:
	@echo "cover-gate $(SAFETY_PACKAGES)"
	@go test $(GO_TEST_FLAGS) -ldflags '$(GO_TEST_LDFLAGS)' -coverprofile=coverage-safety.out $(SAFETY_PACKAGES)
	@$(LINT_PATH) python3 scripts/cover_gate.py coverage-safety.out

tidy:
	go mod tidy

clean:
	rm -rf $(BIN)
	rm -f coverage.out coverage.html coverage-safety.out

# Full install: binaries, the catalog, examples, sample config, tmpfiles.d, both
# init systems, and the description other tools read. The persistent state
# directory is intentionally not created here; tmpfiles.d creates it with the
# same policy as the runtime directory.
# On Debian and Ubuntu, systemctl enable fails while /etc/init.d has a script
# without LSB runlevels. A direct install therefore adds the OpenRC one only on a
# host with OpenRC. A staged tree has both, because its host is unknown.
install: install-bin install-catalog install-examples install-config install-templates install-tmpfiles install-systemd $(if $(DESTDIR)$(wildcard $(OPENRC_RUN)),install-openrc) install-mcp-programs install-completion

install-bin: build
	$(INSTALL) -Dm755 $(BIN)/sermoctl $(DESTDIR)$(bindir)/sermoctl
	$(INSTALL) -Dm755 $(BIN)/sermod $(DESTDIR)$(sbindir)/sermod

# Install the whole catalog preserving the services/apps/libs/patterns layout.
install-catalog:
	@set -e; find catalog -type f -name '*.yml' | sed 's|^catalog/||' | while read -r f; do \
		echo "  install catalog/$$f"; \
		$(INSTALL) -Dm644 "catalog/$$f" "$(DESTDIR)$(SERMO_DATADIR)/catalog/$$f"; \
	done

# Install optional examples operators can copy or adapt.
install-examples:
	@set -e; find examples -type f -name '*.yml' | sed 's|^examples/||' | while read -r f; do \
		echo "  install examples/$$f"; \
		$(INSTALL) -Dm644 "examples/$$f" "$(DESTDIR)$(SERMO_EXAMPLEDIR)/$$f"; \
	done

# Install the global config (kept if one already exists) and create the
# configured directories for services, host-specific apps, notifier fragments
# and classified watch documents — each with its `.local` sibling, the per-host
# override layer a deployment never overwrites.
install-config:
	$(call install_dirs,$(DESTDIR)$(SERMO_CONFDIR)/services $(DESTDIR)$(SERMO_CONFDIR)/apps $(DESTDIR)$(SERMO_CONFDIR)/notifiers $(DESTDIR)$(SERMO_CONFDIR)/storages $(DESTDIR)$(SERMO_CONFDIR)/networks $(DESTDIR)$(SERMO_CONFDIR)/mounts $(DESTDIR)$(SERMO_CONFDIR)/watches)
	$(call install_dirs,$(DESTDIR)$(SERMO_CONFDIR)/services.local $(DESTDIR)$(SERMO_CONFDIR)/apps.local $(DESTDIR)$(SERMO_CONFDIR)/notifiers.local $(DESTDIR)$(SERMO_CONFDIR)/storages.local $(DESTDIR)$(SERMO_CONFDIR)/networks.local $(DESTDIR)$(SERMO_CONFDIR)/mounts.local $(DESTDIR)$(SERMO_CONFDIR)/watches.local $(DESTDIR)$(SERMO_CONFDIR)/templates.local)
	@if [ -f "$(DESTDIR)$(SERMO_CONFDIR)/sermo.yml" ]; then \
		echo "  keeping existing $(DESTDIR)$(SERMO_CONFDIR)/sermo.yml"; \
	else \
		echo "  install $(SERMO_CONFDIR)/sermo.yml"; \
		$(config_subst) examples/sermo.yml > $(DESTDIR)$(SERMO_CONFDIR)/sermo.yml; \
		chmod 644 $(DESTDIR)$(SERMO_CONFDIR)/sermo.yml; \
	fi

install-templates:
	@if [ -f "$(DESTDIR)$(SERMO_CONFDIR)/templates/default-alert.yml" ]; then \
		echo "  keeping existing $(DESTDIR)$(SERMO_CONFDIR)/templates/default-alert.yml"; \
	else \
		echo "  install $(SERMO_CONFDIR)/templates/default-alert.yml"; \
		$(INSTALL) -Dm644 templates/default-alert.yml "$(DESTDIR)$(SERMO_CONFDIR)/templates/default-alert.yml"; \
	fi

# systemd-tmpfiles config that creates /run/sermo and the state dir at 0700.
# Apply on a live system with: systemd-tmpfiles --create sermo.conf
install-tmpfiles:
	$(call install_dirs,$(DESTDIR)$(TMPFILESDIR))
	$(tmpfiles_subst) packaging/systemd/sermo.conf > $(DESTDIR)$(TMPFILESDIR)/sermo.conf
	chmod 644 $(DESTDIR)$(TMPFILESDIR)/sermo.conf

install-systemd:
	$(call install_dirs,$(DESTDIR)$(SYSTEMD_UNITDIR))
	$(unit_subst) packaging/systemd/sermod.service > $(DESTDIR)$(SYSTEMD_UNITDIR)/sermod.service
	chmod 644 $(DESTDIR)$(SYSTEMD_UNITDIR)/sermod.service

# The OpenRC service logs to /var/log/sermod.log; its logrotate rule ships with it.
install-openrc:
	$(call install_dirs,$(DESTDIR)$(OPENRC_INITDIR) $(DESTDIR)$(LOGROTATEDIR))
	$(unit_subst) packaging/openrc/sermod > $(DESTDIR)$(OPENRC_INITDIR)/sermod
	chmod 755 $(DESTDIR)$(OPENRC_INITDIR)/sermod
	$(INSTALL) -m644 packaging/logrotate/sermod $(DESTDIR)$(LOGROTATEDIR)/sermod

# Tells other tools how to start `sermoctl mcp` and `sermoctl metrics`. See
# docs/mcp.md.
install-mcp-programs:
	$(call install_dirs,$(DESTDIR)$(MCP_PROGRAMSDIR))
	$(mcp_program_subst) packaging/mcp-programs/sermo.yml > $(DESTDIR)$(MCP_PROGRAMSDIR)/sermo.yml
	chmod 644 $(DESTDIR)$(MCP_PROGRAMSDIR)/sermo.yml

# bash-completion loads the file that has the name of the command.
install-completion:
	$(call install_dirs,$(DESTDIR)$(BASH_COMPLETIONDIR))
	$(INSTALL) -m 644 internal/cli/sermoctl.bash $(DESTDIR)$(BASH_COMPLETIONDIR)/sermoctl

# The assets of a published version, in bin/release: a tar.gz and a .deb for the baseline of each architecture, and
# their checksums. Every directory is given, so that the build host's own layout does not decide where sermod goes.
# Building the .deb needs dpkg-deb.
RELEASE_ARCHES ?= amd64 arm64
RELEASE_DIR ?= $(BIN)/release
release:
	@case "$(VERSION)" in \
	''|[!a-zA-Z0-9]*|*[!a-zA-Z0-9._+-]*) \
		echo 'VERSION must start with a letter or digit and contain only letters, digits, dots, underscores, + or -.' >&2; \
		exit 2 ;; \
	esac
	rm -rf $(RELEASE_DIR)
	@set -eu; for arch in $(RELEASE_ARCHES); do \
		$(MAKE) install DESTDIR="$(abspath $(RELEASE_DIR))/root-$$arch" BIN="$(RELEASE_DIR)/build-$$arch" \
			PREFIX=/usr sbindir=/usr/sbin GOOS=linux GOARCH="$$arch" GOAMD64=v1 GOARM64=v8.0 CGO_ENABLED=0 \
			VERSION="$(VERSION)"; \
		packaging/release.sh "$(VERSION)" $(RELEASE_DIR) "$$arch"; \
		rm -rf "$(RELEASE_DIR)/build-$$arch"; \
	done
	cd $(RELEASE_DIR) && sha256sum sermo-linux-*.tar.gz sermo_*.deb > SHA256SUMS

uninstall:
	rm -f $(DESTDIR)$(bindir)/sermoctl $(DESTDIR)$(sbindir)/sermod
	rm -f $(DESTDIR)$(SYSTEMD_UNITDIR)/sermod.service $(DESTDIR)$(OPENRC_INITDIR)/sermod $(DESTDIR)$(LOGROTATEDIR)/sermod
	rm -f $(DESTDIR)$(TMPFILESDIR)/sermo.conf
	rm -f $(DESTDIR)$(MCP_PROGRAMSDIR)/sermo.yml
	rm -f $(DESTDIR)$(BASH_COMPLETIONDIR)/sermoctl
	rm -rf $(DESTDIR)$(SERMO_DATADIR)/catalog
	rm -rf $(DESTDIR)$(SERMO_EXAMPLEDIR)
	@echo "left $(DESTDIR)$(SERMO_CONFDIR) (config) in place"
	@echo "left $(DESTDIR)$(SERMO_STATEDIR) (state database) in place"
