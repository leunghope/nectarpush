#!/usr/bin/env python3
"""Scan files that would enter the public publish snapshot for sensitive data.

The publish flow copies the tracked tree of ``main``, strips internal docs and
a few private files, then pushes the result.  This scanner mirrors that public
surface on the current worktree (tracked plus untracked, non-ignored files), so
problems can be caught before a commit and before the publish script runs.

Findings report only ``path:line: [rule]``.  Matched line contents are never
printed, which keeps accidental credentials out of logs and CI output.
"""
from __future__ import annotations

import argparse
import json
import re
import stat
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

# Keep in sync with scripts/publish-github.sh (DOCS_KEEP_RE and explicit removals).
DOCS_KEEP_RE = re.compile(
    r"^docs/(API\.md|DATABASE\.md|openapi\.yaml|DEPLOYMENT\.md|api-examples/)"
)
REMOVED_EXACT = frozenset(
    {
        "scripts/publish-github.sh",
        "deploy/test_publish_candidate.py",
        "PROJECT_INDEX.md",
        "AGENTS.md",
    }
)
REMOVED_PREFIXES = ("AGENTS.md.bak-",)

# Network identifiers are only checked in documentation: public tests use
# reserved private addresses as harmless fixtures (for example database and
# rate-limit tests), while a private address in public prose/config is either a
# real internal endpoint or unsuitable documentation.
DOCUMENTATION_SUFFIXES = frozenset({".md", ".markdown", ".rst", ".txt"})

# Public candidate paths are accounted for separately from files actually
# examined.  A candidate is skipped from text scanning because the worktree
# file was deleted while still present in the git index, because a non-indexed
# path is missing, because it is a symlink (never followed outside the
# repository), because its existing regular file looks binary (NUL byte), or
# because the path is not a regular file (directory, gitlink, FIFO).
SKIP_REASONS = ("deleted", "missing", "symlink", "binary", "non_file")


@dataclass(frozen=True)
class Rule:
    name: str
    pattern: re.Pattern[str]
    documentation_only: bool = False


RULES = (
    Rule(
        "production-path",
        re.compile(
            r"(?i)(?<![\w.:-])/(?:srv|opt|var|home|data|mnt|root|Users)"
            r"(?:/[A-Za-z0-9._-]+)*/[A-Za-z0-9._-]*(?:prod|production)"
            r"[A-Za-z0-9._-]*(?:/[^\s`\"'<>|)]*)?"
        ),
    ),
    Rule(
        "production-env-file",
        re.compile(r"(?i)(?<![\w.-])(?:prod|production)\.env\b"),
    ),
    Rule(
        "personal-home-path",
        re.compile(r"/(?:Users|home)/[A-Za-z0-9._-]+/"),
    ),
    Rule(
        "private-ip",
        re.compile(
            r"\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}"
            r"|192\.168\.\d{1,3}\.\d{1,3}"
            r"|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3})\b"
        ),
        documentation_only=True,
    ),
    Rule(
        "private-key",
        re.compile(r"-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----"),
    ),
    Rule(
        "github-token",
        re.compile(
            r"\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{40,})\b"
        ),
    ),
    Rule("api-key", re.compile(r"\bsk-[A-Za-z0-9_-]{20,}\b")),
    Rule("aws-access-key", re.compile(r"\bAKIA[0-9A-Z]{16}\b")),
    Rule("telegram-bot-token", re.compile(r"\b\d{8,10}:[A-Za-z0-9_-]{35}\b")),
    Rule("slack-token", re.compile(r"\bxox[baprs]-[A-Za-z0-9-]{10,}\b")),
)


@dataclass(frozen=True)
class Finding:
    path: str
    line: int
    rule: str

    def render(self) -> str:
        return f"{self.path}:{self.line}: [{self.rule}]"


@dataclass
class ScanReport:
    """Full public scan accounting, separating candidates from scanned files.

    ``candidates`` is every public path returned by git discovery (tracked and
    untracked, including paths deleted from the worktree but still in the
    index).  ``existing`` are candidate paths present as regular, non-symlink
    files (``text_scanned`` + skipped ``binary``).  ``text_scanned`` are
    existing files whose bytes contain no NUL and were actually searched.
    ``skipped`` records why a candidate was not text-scanned; a binary file is
    both an existing file and a skipped text scan, so
    ``candidates == text_scanned + skipped_total``.
    """

    candidates: list[str]
    existing: list[str]
    text_scanned: list[str]
    skipped: dict[str, list[str]]
    findings: list[Finding]

    def counts(self) -> dict[str, int]:
        return {
            "candidate_paths": len(self.candidates),
            "deleted_paths": len(self.skipped["deleted"]),
            "existing_files": len(self.existing),
            "text_scanned": len(self.text_scanned),
            "skipped_total": sum(len(paths) for paths in self.skipped.values()),
        }


def is_public_path(relpath: str) -> bool:
    """Return True when a repository-relative path is included in the public snapshot."""
    if relpath.startswith("docs/") and not DOCS_KEEP_RE.match(relpath):
        return False
    if relpath in REMOVED_EXACT:
        return False
    if relpath.startswith(REMOVED_PREFIXES):
        return False
    return True


def is_documentation_path(relpath: str) -> bool:
    return relpath.startswith("docs/") or Path(relpath).suffix.lower() in DOCUMENTATION_SUFFIXES


def discover_candidates(root: Path) -> list[str]:
    """List tracked and untracked non-ignored files in the worktree."""
    proc = subprocess.run(
        ["git", "-C", str(root), "ls-files", "-z", "--cached", "--others", "--exclude-standard"],
        check=True,
        capture_output=True,
        text=True,
    )
    return sorted({p for p in proc.stdout.split("\0") if p})


def discover_index_paths(root: Path) -> set[str]:
    """List paths recorded in the git index (including deleted worktree files)."""
    proc = subprocess.run(
        ["git", "-C", str(root), "ls-files", "-z", "--cached"],
        check=True,
        capture_output=True,
        text=True,
    )
    return {p for p in proc.stdout.split("\0") if p}


def selected_public_paths(paths: list[str]) -> list[str]:
    return [p for p in paths if is_public_path(p)]


def scan_text(relpath: str, text: str) -> list[Finding]:
    findings: list[Finding] = []
    documentation = is_documentation_path(relpath)
    for lineno, line in enumerate(text.splitlines(), start=1):
        for rule in RULES:
            if rule.documentation_only and not documentation:
                continue
            if rule.pattern.search(line):
                findings.append(Finding(relpath, lineno, rule.name))
    return findings


def scan_candidates(
    root: Path,
    candidates: list[str],
    index_paths: set[str] | None = None,
) -> ScanReport:
    """Classify and scan explicit public candidate paths."""
    indexed = index_paths or set()
    skipped: dict[str, list[str]] = {reason: [] for reason in SKIP_REASONS}
    existing: list[str] = []
    text_scanned: list[str] = []
    findings: list[Finding] = []
    for relpath in candidates:
        path = root / relpath
        try:
            mode = path.lstat().st_mode
        except FileNotFoundError:
            skipped["deleted" if relpath in indexed else "missing"].append(relpath)
            continue
        # Symlinks are skipped rather than followed outside the repository.
        if stat.S_ISLNK(mode):
            skipped["symlink"].append(relpath)
            continue
        if not stat.S_ISREG(mode):
            skipped["non_file"].append(relpath)
            continue
        existing.append(relpath)
        try:
            data = path.read_bytes()
        except FileNotFoundError:
            existing.pop()
            skipped["deleted" if relpath in indexed else "missing"].append(relpath)
            continue
        if b"\0" in data:
            skipped["binary"].append(relpath)
            continue
        text_scanned.append(relpath)
        findings.extend(scan_text(relpath, data.decode("utf-8", errors="replace")))
    return ScanReport(
        candidates=list(candidates),
        existing=existing,
        text_scanned=text_scanned,
        skipped=skipped,
        findings=findings,
    )


def scan_repository_report(root: Path) -> ScanReport:
    """Scan the public publish surface and return the detailed accounting."""
    candidates = selected_public_paths(discover_candidates(root))
    return scan_candidates(root, candidates, discover_index_paths(root))


def scan_repository(root: Path) -> tuple[list[str], list[Finding]]:
    """Backward-compatible API: return public candidates and findings."""
    report = scan_repository_report(root)
    return report.candidates, report.findings


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument(
        "--root",
        type=Path,
        default=Path(__file__).resolve().parent.parent,
        help="repository root to scan (default: this checkout)",
    )
    parser.add_argument("--json", action="store_true", help="emit machine-readable output")
    parser.add_argument("--list-files", action="store_true", help="include the scanned file list")
    args = parser.parse_args(argv)

    root = args.root.resolve()
    try:
        report = scan_repository_report(root)
    except subprocess.CalledProcessError as exc:
        print(f"public scan error: git file discovery failed: {exc}", file=sys.stderr)
        return 2
    findings = report.findings

    if args.json:
        payload: dict[str, object] = {
            "root": str(root),
            "candidate_paths": len(report.candidates),
            "deleted_paths": len(report.skipped["deleted"]),
            "existing_files": len(report.existing),
            "text_scanned": len(report.text_scanned),
            # Backward-compatible count of files that actually exist and were
            # eligible for scanning (text + binary); deleted paths excluded.
            "public_files": len(report.existing),
            "skipped": {
                reason: len(paths) for reason, paths in report.skipped.items()
            },
            "skipped_total": sum(
                len(paths) for paths in report.skipped.values()
            ),
            "hits": len(findings),
            "findings": [f.render() for f in findings],
            "paths": {
                "candidates": report.candidates,
                "deleted": report.skipped["deleted"],
                "existing": report.existing,
                "text_scanned": report.text_scanned,
                "skipped": report.skipped,
            },
        }
        if args.list_files:
            payload["files"] = report.text_scanned
        print(json.dumps(payload, ensure_ascii=False, indent=2))
    else:
        if args.list_files:
            for relpath in report.text_scanned:
                print(f"file: {relpath}")
            for reason in SKIP_REASONS:
                for relpath in report.skipped[reason]:
                    print(f"skipped[{reason}]: {relpath}")
        print(f"public candidate paths: {len(report.candidates)}")
        print(f"public deleted paths: {len(report.skipped['deleted'])}")
        print(f"public existing files: {len(report.existing)}")
        print(f"public text files scanned: {len(report.text_scanned)}")
        print(
            "public skipped: "
            + " ".join(
                f"{reason}={len(report.skipped[reason])}" for reason in SKIP_REASONS
            )
        )
        print(f"public files scanned: {len(report.text_scanned)}")
        for finding in findings:
            print(finding.render())
        print(f"public scan: hits={len(findings)} result={'FAIL' if findings else 'PASS'}")
    return 1 if findings else 0


if __name__ == "__main__":
    raise SystemExit(main())
