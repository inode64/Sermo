#!/usr/bin/env python3
"""Check the documentation against the code it describes.

Every check here was written to catch a drift that actually reached the
repository, and that no other tool in the gate can see: a document naming a
source file that was deleted, a skill naming a Go identifier that does not
exist, agent guidance losing its executable quality sources, a validated
configuration key documented nowhere, and the two README language versions
disagreeing on a number.
"""

from __future__ import annotations

import re
import subprocess
import sys
from difflib import SequenceMatcher
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]

# Documents and skills that describe the code.
DOC_GLOBS = ("docs/*.md", "*.md", ".agents/skills/*/SKILL.md", ".agents/skills/*/references/*.md")

# A source path cited in prose, e.g. `internal/web/server.go`.
# The lookbehind anchors the root: without it "tests/" matched inside any longer
# path, so `.semgrep/tests/sermo.go` was checked as the non-existent
# "tests/sermo.go" — a citation could be validated against the wrong file.
CITED_PATH = re.compile(
    r"(?<![A-Za-z0-9_./-])"
    r"((?:\.semgrep|internal|cmd|scripts|packaging|catalog|templates|examples|tests|docs)"
    r"/[A-Za-z0-9_./-]+\.(?:go|json|jsonl|js|yml|yaml|md|css|html|sh|py|toml))\b"
)
MARKDOWN_LINK = re.compile(r"\[[^\]]*\]\(([^)\s]+)\)")
MARKDOWN_HEADING = re.compile(r"#{1,6}\s+(.*?)\s*#*$")
URL_SCHEME = re.compile(r"[a-z][a-z0-9+.-]*:")
# A backticked CamelCase identifier, the form skills use for Go symbols.
CITED_IDENT = re.compile(r"`([A-Z][A-Za-z0-9]{4,})`")
# A number with an optional unit, compared position by position across languages.
NUMBER = re.compile(r"\b(\d+(?:\.\d+)?(?:ms|s|m|h|d|%|KiB|MiB|GiB|KB|MB|GB)?)\b")

# Config keys the daemon injects itself; an operator cannot write them, so they
# are deliberately absent from the documentation.
INTERNAL_CONFIG_KEYS = {"change_level"}

# The README is the only translated document; docs/ and agent guidance are
# English-only so a behavior change touches one file.
LANG_PAIRS = [
    ("README.md", "README.es.md"),
]


def docs() -> list[Path]:
    found: list[Path] = []
    for pattern in DOC_GLOBS:
        found.extend(sorted(ROOT.glob(pattern)))
    return found


def read(path: Path | str) -> str:
    return (ROOT / path).read_text(encoding="utf-8")


def tracked(pattern: str) -> list[str]:
    out = subprocess.run(
        ["git", "ls-files", pattern], cwd=ROOT, capture_output=True, text=True, check=True
    )
    # git ls-files keeps paths deleted in the working tree until the deletion is
    # committed. The validation gate runs before commits, so only inspect source
    # files that still exist in the checkout being validated.
    return [path for path in out.stdout.split() if (ROOT / path).is_file()]


def heading_anchors(text: str) -> set[str]:
    """Return the anchors GitHub generates for a Markdown document's headings."""
    anchors: set[str] = set()
    seen: dict[str, int] = {}
    fenced = False
    for line in text.splitlines():
        if line.startswith("```"):
            fenced = not fenced
        heading = MARKDOWN_HEADING.match(line)
        if fenced or heading is None:
            continue
        slug = re.sub(r"[^\w\s-]", "", heading.group(1).replace("`", "").strip().lower()).replace(" ", "-")
        count = seen.get(slug, 0)
        seen[slug] = count + 1
        anchors.add(slug if count == 0 else f"{slug}-{count}")
    return anchors


def link_problem(source: Path, target: str) -> str:
    """Return why a relative Markdown link is broken, or an empty string."""
    path, _, fragment = target.partition("#")
    destination = (source.parent / path).resolve() if path else source
    if not destination.exists():
        return f"{source.relative_to(ROOT)}: broken link {target}"
    if fragment and destination.suffix == ".md" and fragment not in heading_anchors(read(destination)):
        return f"{source.relative_to(ROOT)}: broken anchor {target}"
    return ""


def check_relative_links() -> list[str]:
    """markdownlint only resolves anchors inside one file; this crosses files."""
    problems: list[str] = []
    for path in docs():
        fenced = False
        for line in read(path).splitlines():
            if line.startswith("```"):
                fenced = not fenced
            if fenced:
                continue
            problems.extend(
                problem
                for target in MARKDOWN_LINK.findall(line)
                if not URL_SCHEME.match(target) and (problem := link_problem(path, target))
            )
    return problems


def check_cited_paths() -> list[str]:
    """Every source path a document names must exist."""
    problems = []
    for doc in docs():
        for lineno, line in enumerate(read(doc).split("\n"), 1):
            for match in CITED_PATH.finditer(line):
                if not (ROOT / match.group(1)).exists():
                    rel = doc.relative_to(ROOT)
                    problems.append(f"{rel}:{lineno}: cites missing path {match.group(1)}")
    return problems


def check_skill_identifiers() -> list[str]:
    """Every Go identifier a skill names must exist; skills steer agents to reuse."""
    code = "".join(read(f) for f in tracked("*.go")) + read("Makefile")
    problems = []
    for pattern in (".agents/skills/*/SKILL.md", ".agents/skills/*/references/*.md"):
        for skill in sorted(ROOT.glob(pattern)):
            for lineno, line in enumerate(read(skill).split("\n"), 1):
                for match in CITED_IDENT.finditer(line):
                    ident = match.group(1)
                    if not re.search(rf"\b{re.escape(ident)}\b", code):
                        rel = skill.relative_to(ROOT)
                        problems.append(f"{rel}:{lineno}: names unknown identifier {ident}")
    return problems


def check_agent_quality_sources() -> list[str]:
    """Agent guidance must point to executable quality sources instead of copying them."""
    required = ("`Makefile`", "`.golangci.yml`", "`make check`")
    text = read("AGENTS.md")
    return [
        f"AGENTS.md: does not point to executable quality source {source}"
        for source in required
        if source not in text
    ]


def check_config_keys() -> list[str]:
    """Every operator-writable config key must appear in docs/."""
    key_decl = re.compile(
        r"(?:CheckKey|WatchKey|SectionKey|PolicyKey|StopPolicyKey|RuleField)"
        r"[A-Za-z0-9]+\s*=\s*\"([a-z0-9_]+)\""
    )
    keys: set[str] = set()
    for path in tracked("internal/*/[a-z]*.go"):
        if path.endswith("_test.go"):
            continue
        keys.update(key_decl.findall(read(path)))
    documented = "".join(read(f) for f in sorted(ROOT.glob("docs/*.md")))
    return [
        f"docs/: configuration key {key} is validated but undocumented"
        for key in sorted(keys - INTERNAL_CONFIG_KEYS)
        if not re.search(rf"\b{re.escape(key)}\b", documented)
    ]


def check_language_pairs_complete() -> list[str]:
    """Every Spanish twin in the tree is listed in LANG_PAIRS, and every listed file exists."""
    listed = {es for _, es in LANG_PAIRS}
    problems = [
        f"{path.relative_to(ROOT)}: Spanish twin missing from LANG_PAIRS"
        for path in sorted(ROOT.glob("*.es.md")) + sorted(ROOT.glob("docs/*.es.md"))
        if str(path.relative_to(ROOT)) not in listed
    ]
    problems.extend(
        f"{en}/{es}: paired file {name} does not exist"
        for en, es in LANG_PAIRS
        for name in (en, es)
        if not (ROOT / name).is_file()
    )
    return problems


def check_language_parity() -> list[str]:
    """The two language versions must agree on headings and on every number."""
    problems = []
    for en, es in LANG_PAIRS:
        english, spanish = read(en), read(es)
        heads_en = len(re.findall(r"^#", english, re.MULTILINE))
        heads_es = len(re.findall(r"^#", spanish, re.MULTILINE))
        if heads_en != heads_es:
            problems.append(f"{en}/{es}: {heads_en} vs {heads_es} headings")
        # A unit written apart ("360 s") is typography, not a different value.
        nums_en = [n.rstrip("smhd% ") for n in NUMBER.findall(english)]
        nums_es = [n.rstrip("smhd% ") for n in NUMBER.findall(spanish)]
        # Report where the sequences diverge, not which values are absent: the
        # same number usually appears in both files, just not in the same place.
        for tag, i1, i2, j1, j2 in SequenceMatcher(None, nums_en, nums_es).get_opcodes():
            if tag == "equal":
                continue
            problems.append(
                f"{en}/{es}: {tag} at position {i1} — EN has {nums_en[i1:i2][:4]}, "
                f"ES has {nums_es[j1:j2][:4]}"
            )
    return problems


CHECKS = (
    ("cited paths exist", check_cited_paths),
    ("relative links and anchors resolve", check_relative_links),
    ("skill identifiers exist", check_skill_identifiers),
    ("agent quality sources are linked", check_agent_quality_sources),
    ("configuration keys are documented", check_config_keys),
    ("language versions agree", check_language_parity),
    ("language pairs are complete", check_language_pairs_complete),
)


def main() -> int:
    failed = 0
    for label, check in CHECKS:
        problems = check()
        status = "ok" if not problems else f"{len(problems)} problem(s)"
        print(f"  {label}: {status}")
        for problem in problems:
            print(f"    {problem}")
        failed += len(problems)
    if failed:
        print(f"docs-sync: {failed} problem(s)", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
