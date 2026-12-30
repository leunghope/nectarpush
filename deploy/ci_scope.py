#!/usr/bin/env python3
"""Deterministic repository scope detection for CI/public snapshot checks.

Scope is inferred from the presence of files that the public whitelist strips.
It never guesses from the checkout path or environment:

  * internal: private routing/index, publish helper, and non-whitelisted docs exist.
  * public:   none of those private artifacts exist (the whitelisted snapshot).
  * mixed:    any partial/ambiguous combination -> fail closed with ScopeError.

``AGENTS.md`` / ``AGENTS.md.bak-*`` are private workspace files that must not
appear in a public snapshot. They are optional for an internal checkout, but
their presence marks a tree as not-public.
"""

from __future__ import annotations

import json
import re
from pathlib import Path

BASIS_RELATIVE = Path("deploy/ci_public_contract.json")
SCOPE_INTERNAL = "internal"
SCOPE_PUBLIC = "public"
SCOPE_MIXED = "mixed"

PRIVATE_ROUTING_FILE = "PROJECT_INDEX.md"
PUBLISH_HELPER = "scripts/publish-github.sh"
AGENTS_FILE = "AGENTS.md"
AGENTS_BACKUP_PREFIX = "AGENTS.md.bak-"


class ScopeError(RuntimeError):
    """Raised when the repository scope cannot be determined safely."""


class BasisError(RuntimeError):
    """Raised when the public contract basis is missing or malformed."""


def load_basis(root: str | Path) -> dict:
    """Load and minimally validate ``deploy/ci_public_contract.json``."""
    root = Path(root)
    path = root / BASIS_RELATIVE
    try:
        raw = path.read_text(encoding="utf-8")
    except OSError as exc:
        raise BasisError(f"cannot read {BASIS_RELATIVE}: {exc}") from exc
    try:
        basis = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise BasisError(f"invalid JSON in {BASIS_RELATIVE}: {exc}") from exc
    if not isinstance(basis, dict):
        raise BasisError(f"{BASIS_RELATIVE} must be a JSON object")
    if basis.get("schema") != 1:
        raise BasisError(f"{BASIS_RELATIVE} schema must be 1, got {basis.get('schema')!r}")
    for key in ("toolchain_pins", "docs_keep_regex", "public_root_docs", "public_docs", "stripped_exact", "stripped_prefixes"):
        if key not in basis:
            raise BasisError(f"{BASIS_RELATIVE} missing key {key!r}")
    regex_text = basis.get("docs_keep_regex")
    if not isinstance(regex_text, str) or not regex_text:
        raise BasisError(f"{BASIS_RELATIVE} docs_keep_regex must be a non-empty string")
    try:
        re.compile(regex_text)
    except re.error as exc:
        raise BasisError(f"{BASIS_RELATIVE} docs_keep_regex is not a valid regex: {exc}") from exc
    for key in ("public_root_docs", "public_docs", "stripped_exact", "stripped_prefixes"):
        value = basis.get(key)
        if not isinstance(value, list) or not all(isinstance(item, str) and item for item in value):
            raise BasisError(f"{BASIS_RELATIVE} {key} must be a list of non-empty strings")
    if not isinstance(basis.get("toolchain_pins"), dict) or not basis["toolchain_pins"]:
        raise BasisError(f"{BASIS_RELATIVE} toolchain_pins must be a non-empty object")
    return basis


def _iter_existing_files(root: Path):
    """Yield repository-relative POSIX paths for regular non-symlink files.

    Skips local VCS/QA cache directories that are never part of a snapshot.
    """
    skip_dirs = {".git", "__pycache__", ".pytest_cache", ".mypy_cache", "node_modules", ".venv", "venv"}
    for path in root.rglob("*"):
        try:
            rel_parts = path.relative_to(root).parts
        except ValueError:
            continue
        if any(part in skip_dirs for part in rel_parts[:-1]):
            continue
        if path.is_symlink() or not path.is_file():
            continue
        yield path.relative_to(root).as_posix()


def classify_scope(root: str | Path, basis: dict | None = None) -> tuple[str, dict]:
    """Return ``(scope, signals)``; never raises for mixed trees (classify as mixed)."""
    root = Path(root)
    if basis is None:
        basis = load_basis(root)
    docs_regex = re.compile(basis["docs_keep_regex"])
    docs_dir = root / "docs"
    internal_docs = []
    if docs_dir.is_dir():
        for rel in _iter_existing_files(docs_dir):
            full = f"docs/{rel}"
            if not docs_regex.match(full):
                internal_docs.append(full)
    internal_docs.sort()
    agents_files = sorted(
        entry.name
        for entry in root.iterdir()
        if entry.is_file()
        and not entry.is_symlink()
        and (entry.name == AGENTS_FILE or entry.name.startswith(AGENTS_BACKUP_PREFIX))
    )
    signals = {
        "private_routing": (root / PRIVATE_ROUTING_FILE).is_file(),
        "publish_helper": (root / PUBLISH_HELPER).is_file(),
        "internal_docs_count": len(internal_docs),
        "internal_docs_sample": internal_docs[:5],
        "agents_private_files": agents_files,
    }
    private_present = signals["private_routing"] or signals["publish_helper"] or bool(internal_docs) or bool(agents_files)
    internal_markers_present = signals["private_routing"] and signals["publish_helper"] and bool(internal_docs)
    if internal_markers_present and not agents_files:
        # A fresh internal checkout may omit the git-ignored AGENTS.md.
        return SCOPE_INTERNAL, signals
    if internal_markers_present:
        return SCOPE_INTERNAL, signals
    if not private_present:
        return SCOPE_PUBLIC, signals
    return SCOPE_MIXED, signals


def detect_scope(root: str | Path, basis: dict | None = None) -> str:
    """Return ``internal`` or ``public``; raise ``ScopeError`` when mixed/missing."""
    root = Path(root)
    if basis is None:
        basis = load_basis(root)
    scope, signals = classify_scope(root, basis)
    if scope == SCOPE_MIXED:
        present = []
        if signals["private_routing"]:
            present.append(PRIVATE_ROUTING_FILE)
        if signals["publish_helper"]:
            present.append(PUBLISH_HELPER)
        if signals["internal_docs_count"]:
            present.append(
                f"{signals['internal_docs_count']} non-whitelisted docs file(s), e.g. "
                + ", ".join(signals["internal_docs_sample"])
            )
        if signals["agents_private_files"]:
            present.append(", ".join(signals["agents_private_files"]))
        raise ScopeError(
            "ambiguous repository scope (mixed internal/public tree): present="
            + "; ".join(present)
            + " — internal requires PROJECT_INDEX.md + scripts/publish-github.sh + non-whitelisted docs; "
            "public requires none of these and no private AGENTS files"
        )
    return scope


def describe_scope(root: str | Path) -> str:
    """Human-readable one-line scope classification for logs."""
    root = Path(root)
    try:
        basis = load_basis(root)
        scope, signals = classify_scope(root, basis)
        return (
            f"scope={scope} private_routing={signals['private_routing']} "
            f"publish_helper={signals['publish_helper']} "
            f"internal_docs={signals['internal_docs_count']} "
            f"agents_private={len(signals['agents_private_files'])}"
        )
    except BasisError as exc:
        return f"scope=invalid ({exc})"


if __name__ == "__main__":
    import argparse
    import sys

    parser = argparse.ArgumentParser(description="Classify NectarPush tree as internal or public snapshot.")
    parser.add_argument("--root", default=str(Path(__file__).resolve().parent.parent))
    args = parser.parse_args()
    try:
        scope = detect_scope(args.root)
    except (BasisError, ScopeError) as exc:
        print(f"SCOPE ERROR: {exc}", file=sys.stderr)
        sys.exit(2)
    print(describe_scope(args.root))
