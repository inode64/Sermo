#!/usr/bin/env python3
"""Fail when CodeQL SARIF contains a high-severity security finding.

Usage:
  python3 scripts/codeql_fail_on_findings.py results/
  python3 scripts/codeql_fail_on_findings.py results/ --dismissed alerts.json --commit SHA

GitHub's analyze action uploads alerts without failing the job. This gate
reads the SARIF written next to that upload and exits 1 when any result is
an error or has security-severity >= 7.0 (High).

A finding that a maintainer dismissed on GitHub, where the reason is recorded,
does not block. --dismissed takes the alerts that
`gh api --paginate --slurp .../code-scanning/alerts?state=dismissed` prints.
An alert keeps the position of the last commit where it was seen, so only those
seen in the analyzed commit count: an older one could hide a new finding that
happens to be at the same place.
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path
from typing import Any

HIGH_SECURITY_SEVERITY = 7.0
EXIT_OK = 0
EXIT_FINDINGS = 1

# Rule, path, start line, end line, start column and end column of a finding.
Place = tuple[Any, ...]


def rule_index(run: dict[str, Any]) -> dict[str, dict[str, Any]]:
    """Map rule id to its rule object.

    The analyze action groups the rules by query pack, which puts them in the
    tool extensions and leaves the driver without any.
    """
    tool = run.get("tool") or {}
    components = [tool.get("driver") or {}, *(tool.get("extensions") or [])]
    return {
        rule["id"]: rule
        for component in components
        for rule in component.get("rules") or []
        if rule.get("id")
    }


def security_severity(result: dict[str, Any], rules: dict[str, dict[str, Any]]) -> float | None:
    """Return CVSS-like security-severity from the result or its rule."""
    props = result.get("properties") or {}
    raw = props.get("security-severity")
    if raw is None:
        rule = rules.get(result.get("ruleId") or "")
        if rule:
            raw = (rule.get("properties") or {}).get("security-severity")
    if raw is None:
        return None
    try:
        return float(raw)
    except (TypeError, ValueError):
        return None


def result_level(result: dict[str, Any], rules: dict[str, dict[str, Any]]) -> str:
    """SARIF level: result override, else the rule default, else warning."""
    if level := result.get("level"):
        return str(level)
    rule = rules.get(result.get("ruleId") or "")
    if rule:
        default = (rule.get("defaultConfiguration") or {}).get("level")
        if default:
            return str(default)
    return "warning"


def result_message(result: dict[str, Any]) -> str:
    message = result.get("message") or {}
    if text := message.get("text"):
        return str(text)
    return ""


def result_location(result: dict[str, Any]) -> str:
    for loc in result.get("locations") or []:
        phys = (loc.get("physicalLocation") or {})
        art = (phys.get("artifactLocation") or {})
        uri = art.get("uri") or ""
        region = phys.get("region") or {}
        line = region.get("startLine")
        if uri and line:
            return f"{uri}:{line}"
        if uri:
            return str(uri)
    return ""


def result_place(result: dict[str, Any]) -> Place | None:
    """Return where the result is, with the defaults SARIF lets a region omit."""
    for loc in result.get("locations") or []:
        phys = loc.get("physicalLocation") or {}
        region = phys.get("region") or {}
        start = region.get("startLine")
        return (
            result.get("ruleId"),
            (phys.get("artifactLocation") or {}).get("uri"),
            start,
            region.get("endLine", start),
            region.get("startColumn", 1),
            region.get("endColumn"),
        )
    return None


def dismissed_places(pages: list[list[dict[str, Any]]], commit: str) -> set[Place]:
    """Return the places of the dismissed alerts seen in the analyzed commit."""
    places: set[Place] = set()
    for alert in (alert for page in pages for alert in page):
        instance = alert.get("most_recent_instance") or {}
        if alert.get("state") != "dismissed" or instance.get("commit_sha") != commit:
            continue
        loc = instance.get("location") or {}
        places.add(
            (
                (alert.get("rule") or {}).get("id"),
                loc.get("path"),
                loc.get("start_line"),
                loc.get("end_line"),
                loc.get("start_column"),
                loc.get("end_column"),
            )
        )
    return places


def is_blocking(result: dict[str, Any], rules: dict[str, dict[str, Any]]) -> bool:
    if result_level(result, rules) == "error":
        return True
    severity = security_severity(result, rules)
    return severity is not None and severity >= HIGH_SECURITY_SEVERITY


def findings_from_sarif(
    data: dict[str, Any], dismissed: frozenset[Place] | set[Place] = frozenset()
) -> list[str]:
    lines: list[str] = []
    for run in data.get("runs") or []:
        rules = rule_index(run)
        for result in run.get("results") or []:
            if not is_blocking(result, rules) or result_place(result) in dismissed:
                continue
            rule = result.get("ruleId") or "unknown"
            loc = result_location(result)
            msg = result_message(result)
            prefix = f"{loc}: " if loc else ""
            lines.append(f"{prefix}{rule}: {msg}".rstrip())
    return lines


def sarif_files(path: Path) -> list[Path]:
    if path.is_dir():
        return sorted(path.glob("*.sarif"))
    return [path] if path.exists() else []


def collect(files: list[Path], dismissed: frozenset[Place] | set[Place] = frozenset()) -> list[str]:
    findings: list[str] = []
    for sarif in files:
        data = json.loads(sarif.read_text(encoding="utf-8"))
        findings.extend(findings_from_sarif(data, dismissed))
    return findings


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(prog="codeql_fail_on_findings")
    parser.add_argument("sarif", type=Path, help="SARIF file, or directory with them")
    parser.add_argument("--dismissed", type=Path, help="dismissed alerts, as pages of the GitHub API")
    parser.add_argument("--commit", help="analyzed commit; required with --dismissed")
    args = parser.parse_args(argv[1:])
    if bool(args.dismissed) != bool(args.commit):
        parser.error("--dismissed and --commit go together")
    files = sarif_files(args.sarif)
    if not files:
        parser.error(f"no SARIF file in {args.sarif}")
    dismissed: set[Place] = set()
    if args.dismissed:
        dismissed = dismissed_places(json.loads(args.dismissed.read_text(encoding="utf-8")), args.commit)
    findings = collect(files, dismissed)
    if not findings:
        return EXIT_OK
    print(f"codeql_fail_on_findings: {len(findings)} high-severity finding(s)", file=sys.stderr)
    for line in findings:
        print(line, file=sys.stderr)
    return EXIT_FINDINGS


if __name__ == "__main__":
    sys.exit(main(sys.argv))
