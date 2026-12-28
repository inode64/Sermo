#!/usr/bin/env python3
"""Tests for the CodeQL SARIF high-severity gate."""

from __future__ import annotations

import contextlib
import io
import json
import tempfile
import unittest
from pathlib import Path
from typing import Any

import codeql_fail_on_findings as gate


def sarif(*results: dict[str, Any], rules: list[dict[str, Any]] | None = None) -> dict[str, Any]:
    run: dict[str, Any] = {"results": list(results)}
    if rules is not None:
        run["tool"] = {"driver": {"rules": rules}}
    return {"runs": [run]}


COMMIT = "a" * 40


def certificate_sarif(start_line: int = 12) -> dict[str, Any]:
    """Build the shape the analyze action writes: rules in the query pack, defaults omitted."""
    data = sarif(
        {
            "ruleId": "go/disabled-certificate-check",
            "message": {"text": "InsecureSkipVerify"},
            "locations": [
                {
                    "physicalLocation": {
                        "artifactLocation": {"uri": "internal/x.go"},
                        "region": {"startLine": start_line, "endColumn": 27},
                    }
                }
            ],
        }
    )
    data["runs"][0]["tool"] = {
        "driver": {"name": "CodeQL"},
        "extensions": [
            {
                "name": "codeql/go-queries",
                "rules": [
                    {
                        "id": "go/disabled-certificate-check",
                        "defaultConfiguration": {"level": "warning"},
                        "properties": {"security-severity": "7.5"},
                    }
                ],
            },
            {"name": "codeql/go-all"},
        ],
    }
    return data


def certificate_alert(**changes: Any) -> dict[str, Any]:
    """Build the alert GitHub keeps for certificate_sarif."""
    location = {
        "path": "internal/x.go",
        "start_line": 12,
        "end_line": 12,
        "start_column": 1,
        "end_column": 27,
    }
    alert = {"rule": "go/disabled-certificate-check", "state": "dismissed", "commit": COMMIT} | changes
    return {
        "state": alert["state"],
        "rule": {"id": alert["rule"]},
        "most_recent_instance": {"commit_sha": alert["commit"], "location": location},
    }


class CodeQLFailOnFindingsTest(unittest.TestCase):
    def test_empty_results_are_clean(self) -> None:
        self.assertEqual(gate.findings_from_sarif(sarif()), [])

    def test_note_and_low_warning_are_ignored(self) -> None:
        data = sarif(
            {"ruleId": "js/unused", "level": "note", "message": {"text": "unused"}},
            {
                "ruleId": "js/xss",
                "level": "warning",
                "properties": {"security-severity": "3.1"},
                "message": {"text": "low xss"},
            },
        )
        self.assertEqual(gate.findings_from_sarif(data), [])

    def test_error_level_blocks(self) -> None:
        data = sarif(
            {
                "ruleId": "go/unsafe-use",
                "level": "error",
                "message": {"text": "unsafe.Pointer"},
                "locations": [
                    {
                        "physicalLocation": {
                            "artifactLocation": {"uri": "internal/x.go"},
                            "region": {"startLine": 12},
                        }
                    }
                ],
            }
        )
        self.assertEqual(
            gate.findings_from_sarif(data),
            ["internal/x.go:12: go/unsafe-use: unsafe.Pointer"],
        )

    def test_high_security_severity_on_rule_blocks(self) -> None:
        data = sarif(
            {"ruleId": "go/sql-injection", "message": {"text": "query concat"}},
            rules=[
                {
                    "id": "go/sql-injection",
                    "properties": {"security-severity": "8.1"},
                    "defaultConfiguration": {"level": "warning"},
                }
            ],
        )
        self.assertEqual(
            gate.findings_from_sarif(data),
            ["go/sql-injection: query concat"],
        )

    def test_rules_of_a_query_pack_block(self) -> None:
        self.assertEqual(
            gate.findings_from_sarif(certificate_sarif()),
            ["internal/x.go:12: go/disabled-certificate-check: InsecureSkipVerify"],
        )

    def test_only_the_alert_dismissed_at_that_place_and_commit_passes(self) -> None:
        # The alert may be on any page of the answer.
        cases: list[tuple[str, dict[str, Any], int, bool]] = [
            ("dismissed", certificate_alert(), 12, True),
            ("still open", certificate_alert(state="open"), 12, False),
            ("seen in an older commit", certificate_alert(commit="b" * 40), 12, False),
            ("another rule", certificate_alert(rule="go/sql-injection"), 12, False),
            ("another line", certificate_alert(), 13, False),
        ]
        for name, alert, line, passes in cases:
            with self.subTest(name):
                dismissed = gate.dismissed_places([[], [alert]], COMMIT)
                findings = gate.findings_from_sarif(certificate_sarif(line), dismissed)
                self.assertEqual(findings == [], passes)

    def test_main_reads_directory(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            (path / "ignored.txt").write_text("not sarif", encoding="utf-8")
            alerts = path / "dismissed.json"
            alerts.write_text(json.dumps([[certificate_alert()]]), encoding="utf-8")
            dismissed = ["--dismissed", str(alerts), "--commit", COMMIT]
            with contextlib.redirect_stderr(io.StringIO()) as stderr:
                with self.assertRaises(SystemExit) as no_results:
                    gate.main(["gate", tmp])
                (path / "go.sarif").write_text(json.dumps(certificate_sarif()), encoding="utf-8")
                with self.assertRaises(SystemExit) as no_commit:
                    gate.main(["gate", tmp, *dismissed[:2]])
                self.assertEqual(gate.main(["gate", tmp]), gate.EXIT_FINDINGS)
                self.assertEqual(gate.main(["gate", tmp, *dismissed]), gate.EXIT_OK)
        self.assertEqual((no_results.exception.code, no_commit.exception.code), (2, 2))
        self.assertIn("internal/x.go:12: go/disabled-certificate-check", stderr.getvalue())


if __name__ == "__main__":
    unittest.main()
