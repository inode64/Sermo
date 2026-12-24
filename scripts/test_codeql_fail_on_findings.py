#!/usr/bin/env python3
"""Tests for the CodeQL SARIF high-severity gate."""

from __future__ import annotations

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

    def test_collect_reads_directory(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            (path / "go.sarif").write_text(
                json.dumps(
                    sarif(
                        {
                            "ruleId": "go/path-injection",
                            "level": "error",
                            "message": {"text": "tainted path"},
                        }
                    )
                ),
                encoding="utf-8",
            )
            (path / "ignored.txt").write_text("not sarif", encoding="utf-8")
            findings = gate.collect(path)
        self.assertEqual(findings, ["go/path-injection: tainted path"])


if __name__ == "__main__":
    unittest.main()
