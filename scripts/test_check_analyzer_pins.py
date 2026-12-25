#!/usr/bin/env python3
"""Tests for the reproducible static-analyzer pin contract."""

from __future__ import annotations

import unittest

import check_analyzer_pins as checker

WORKFLOW = """
      - name: Install analyzers
        run: |
          go install honnef.co/go/tools/cmd/staticcheck@v0.8.1
          go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.13.2
          go install golang.org/x/vuln/cmd/govulncheck@v1.7.0
          go install golang.org/x/tools/cmd/goimports@v0.49.1-0.20260828025639-2e922938d07f
          go install golang.org/x/tools/cmd/deadcode@v0.49.1-0.20260828025639-2e922938d07f
          pip install 'yamllint==1.38.0' 'ruff==0.16.6' 'semgrep==1.176.1'
"""

CUSTOM_GCL = """
version: v2.13.2
name: custom-gcl
plugins:
  - module: go.uber.org/nilaway
    import: go.uber.org/nilaway/cmd/gclplugin
    version: v0.0.0-20260808063849-8649a03c818a
"""


class AnalyzerPinContractTest(unittest.TestCase):
    """Keep every analyzer install immutable and shared owners synchronized."""

    def test_accepts_exact_consistent_pins(self) -> None:
        self.assertEqual(checker.validate_pins(WORKFLOW, CUSTOM_GCL), [])

    def test_rejects_custom_golangci_version_drift(self) -> None:
        custom = CUSTOM_GCL.replace("version: v2.13.2", "version: v2.13.1", 1)

        self.assertIn(
            "golangci-lint is v2.13.2 in CI but v2.13.1 in .custom-gcl.yml",
            checker.validate_pins(WORKFLOW, custom),
        )

    def test_rejects_ambiguous_go_pins_on_every_surface(self) -> None:
        for version in ("v2", "v2.13", "vbranch", "v2.13.2-", "v02.13.2", "v2.13.2-01"):
            with self.subTest(version=version):
                workflow = WORKFLOW.replace("@v2.13.2", "@" + version)
                custom = CUSTOM_GCL.replace("v2.13.2", version).replace(
                    "v0.0.0-20260808063849-8649a03c818a", version
                )
                problems = checker.validate_pins(workflow, custom)
                self.assertIn(
                    f"Go analyzer {checker.GOLANGCI_MODULE} uses mutable pin {version}", problems
                )
                self.assertIn(f"custom golangci-lint uses mutable pin {version}", problems)
                self.assertIn(f"NilAway uses mutable pin {version}", problems)

    def test_accepts_full_release_prerelease_and_pseudoversions(self) -> None:
        for version in (
            "v2.13.2", "v2.13.2-rc.1", "v2.13.2+incompatible",
            "v0.0.0-20260808063849-8649a03c818a",
            "v0.49.1-0.20260828025639-2e922938d07f",
            "v1.2.3-rc.1.0.20260828025639-2e922938d07f",
        ):
            with self.subTest(version=version):
                workflow = WORKFLOW.replace("@v2.13.2", "@" + version)
                custom = CUSTOM_GCL.replace("v2.13.2", version)
                self.assertEqual(checker.validate_pins(workflow, custom), [])

    def test_rejects_wildcard_python_pin(self) -> None:
        workflow = WORKFLOW.replace("ruff==0.16.6", "ruff==0.16.*")
        self.assertIn(
            "Python analyzer ruff==0.16.* is not exactly pinned",
            checker.validate_pins(workflow, CUSTOM_GCL),
        )

    def test_requirements_file_holds_only_exact_pins(self) -> None:
        self.assertEqual(
            checker.requirements_problems("# analyzers\nruff==0.17.6\n\nmypy==2.4.1  # typed\n"), []
        )
        for line in ("ruff", "ruff>=0.17", "ruff==0.17.*", "-r other.txt"):
            with self.subTest(line=line):
                self.assertEqual(
                    checker.requirements_problems(f"mypy==2.4.1\n{line}\n"),
                    [f"Python analyzer {line} is not exactly pinned"],
                )

    def test_rejects_x_tools_version_drift(self) -> None:
        workflow = WORKFLOW.replace(
            "deadcode@v0.49.1-0.20260828025639-2e922938d07f",
            "deadcode@v0.49.0",
        )

        self.assertIn(
            "goimports and deadcode must use the same golang.org/x/tools version",
            checker.validate_pins(workflow, CUSTOM_GCL),
        )

    def test_accepts_actions_pinned_to_a_commit_and_local_actions(self) -> None:
        workflow = (
            "      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1  # v7.0.1\n"
            "      - uses: ./.github/actions/local\n"
        )
        self.assertEqual(checker.action_pin_problems("ci.yml", workflow), [])

    def test_rejects_action_tags_branches_and_short_shas(self) -> None:
        for reference in ("actions/checkout@v7", "actions/checkout@main", "actions/checkout@3d3c42e", "actions/checkout"):
            with self.subTest(reference=reference):
                problems = checker.action_pin_problems("ci.yml", f"      - uses: {reference}\n")
                self.assertEqual(problems, [f"ci.yml uses {reference} instead of a full commit SHA"])

    def test_rejects_mutable_go_and_python_pins(self) -> None:
        workflow = WORKFLOW.replace("staticcheck@v0.8.1", "staticcheck@latest")
        workflow = workflow.replace("'ruff==0.16.6'", "'ruff>=0.16.6'")
        custom = CUSTOM_GCL.replace(
            "v0.0.0-20260808063849-8649a03c818a", "main"
        )

        problems = checker.validate_pins(workflow, custom)

        self.assertIn(
            "Go analyzer honnef.co/go/tools/cmd/staticcheck uses mutable pin latest",
            problems,
        )
        self.assertIn("Python analyzer ruff>=0.16.6 is not exactly pinned", problems)
        self.assertIn("NilAway uses mutable pin main", problems)


if __name__ == "__main__":
    unittest.main()
