#!/usr/bin/env python3
"""Public documentation contract check (no internal files required).

Validates the public snapshot's documentation set against the authoritative
public contract basis ``deploy/ci_public_contract.json``:

* all public root docs and whitelisted docs exist (and no extra docs leak into
  a public snapshot);
* every Markdown document is UTF-8 without BOM and has a level-1 heading;
* relative links, reference links, images, HTML links, and inline code paths in
  public docs resolve to files/directories reachable in the public snapshot;
* Markdown heading anchors resolve.

It works on both scopes: inside the full internal candidate it resolves links
against the projected public file set (computed from the actual whitelist
rules), so public docs may never depend on stripped internal files. Inside the
public snapshot it checks the real public tree directly. No `.git` directory is
required. Missing files, malformed inputs, and broken links are hard failures.
"""

from __future__ import annotations

import argparse
import posixpath
import re
import subprocess
import sys
from pathlib import Path
from urllib.parse import unquote

from ci_scope import (
    BASIS_RELATIVE,
    BasisError,
    ScopeError,
    detect_scope,
    load_basis,
)

LINK = re.compile(r'\]\(\s*(?:<([^>]+)>|((?:[^\s()]|\([^()]*\))+))(?:\s+["\'][^)]*["\'])?\s*\)')
DEFINITION = re.compile(r'^ {0,3}\[[^]]+\]:\s*(?:<([^>]+)>|(\S+))')
HTML = re.compile(r"""<(?:img|a)\b[^>]*?\b(?:src|href)=["']([^"']+)["']""", re.I)
CODE = re.compile(r'(`+)(.+?)\1')
CODE_PATH = re.compile(r'(?:docs|apps|scripts|deploy|packages)/[\w./-]+\.[\w-]+$')
RUNTIME_PATH = re.compile(r'(^|/)(dist/|node_modules/|\.env($|\.)|[^/]+\.(db|sqlite)$)')
PIN_VALUE = re.compile(r'^v\d+\.\d+\.\d+$')
REQUIRED_PINS = ("SQLC_VERSION", "OAPI_CODEGEN_VERSION", "GOLANGCI_LINT_VERSION")
DOCS_TOKEN = re.compile(r'(?<![\w/.-])(docs/[A-Za-z0-9_./-]+)')
WALK_SKIP_DIRS = {".git", "node_modules", "__pycache__", ".pytest_cache", ".mypy_cache", ".venv", "venv"}


def _walk_files(root: Path) -> list[str]:
    if not root.is_dir():
        raise RuntimeError(f"root is not a directory: {root}")
    result = []
    for path in sorted(root.rglob("*")):
        rel = path.relative_to(root)
        if any(part in WALK_SKIP_DIRS for part in rel.parts):
            continue
        if path.is_symlink() or not path.is_file():
            continue
        result.append(rel.as_posix())
    return sorted(result)


def inventory_files(root: Path) -> list[str]:
    """Return regular, non-symlink candidate files.

    Uses git's tracked + untracked (non-ignored) inventory when a work tree is
    available, matching the publish whitelist input. Falls back to a filesystem
    walk for snapshot copies without ``.git`` (the reviewer/public layout).
    """
    root = Path(root)
    if (root / ".git").exists():
        proc = subprocess.run(
            ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard"],
            cwd=root,
            check=False,
            capture_output=True,
        )
        if proc.returncode != 0:
            raise RuntimeError(
                "git inventory failed: " + proc.stderr.decode("utf-8", "replace").strip()
            )
        entries = proc.stdout.decode("utf-8", "surrogateescape").split("\0")
        files = []
        for rel in entries:
            if not rel:
                continue
            path = root / rel
            if path.is_symlink() or not path.is_file():
                continue
            files.append(Path(rel).as_posix())
        return sorted(set(files))
    return _walk_files(root)


def validate_basis_shape(basis: dict) -> list[str]:
    errors = []
    pins = basis.get("toolchain_pins")
    if not isinstance(pins, dict):
        return ["basis toolchain_pins must be an object"]
    for key in REQUIRED_PINS:
        value = pins.get(key)
        if not isinstance(value, str) or not PIN_VALUE.fullmatch(value):
            errors.append(f"basis toolchain pin {key} must look like vX.Y.Z, got {value!r}")
    extra = sorted(set(pins) - set(REQUIRED_PINS))
    if extra:
        errors.append(f"basis has unexpected toolchain pins: {', '.join(extra)}")
    keep = basis.get("docs_keep_regex", "")
    for doc in basis.get("public_docs", []):
        if not re.match(keep, doc):
            errors.append(f"basis public doc does not match docs_keep_regex: {doc}")
    for root_doc in basis.get("public_root_docs", []):
        if not root_doc.endswith(".md") or "/" in root_doc:
            errors.append(f"basis public_root_docs should be root Markdown files: {root_doc}")
    for path in basis.get("public_files", {}).values():
        if not isinstance(path, str) or not path:
            errors.append(f"basis public_files entry is invalid: {path!r}")
    return errors


def project_public_files(files: list[str], basis: dict) -> list[str]:
    """Apply the public whitelist/strip rules from the public basis."""
    stripped_exact = set(basis["stripped_exact"])
    stripped_prefixes = tuple(basis["stripped_prefixes"])
    docs_keep = re.compile(basis["docs_keep_regex"])
    projected = []
    for rel in files:
        if rel in stripped_exact:
            continue
        if any(rel.startswith(prefix) for prefix in stripped_prefixes):
            continue
        if rel.startswith("docs/") and not docs_keep.match(rel):
            continue
        projected.append(rel)
    return sorted(set(projected))


def _path_or_dir_known(token: str, collection: set[str]) -> bool:
    base = token.rstrip("/")
    if base in ("", "docs"):
        return True
    if base in collection:
        return True
    prefix = base + "/"
    return any(rel.startswith(prefix) for rel in collection)


def docs_path_tokens(text: str):
    """Yield ``(line, token)`` for every ``docs/...`` path token in Markdown prose/code."""
    for number, line in visible_lines(text):
        for match in DOCS_TOKEN.finditer(line):
            token = match.group(1).rstrip(".")
            if token:
                yield number, token


def public_docs_dependencies(root: Path, basis: dict | None = None, scope: str | None = None):
    """Return ``(errors, stats, projection, files)`` for the public docs contract."""
    root = Path(root)
    errors: list[str] = []
    if basis is None:
        basis = load_basis(root)
    errors.extend(validate_basis_shape(basis))
    if scope is None:
        scope = detect_scope(root, basis)
    files = inventory_files(root)
    file_set = set(files)
    projection = project_public_files(files, basis)
    projection_set = set(projection)
    public_docs = list(basis["public_docs"])
    public_root_docs = list(basis["public_root_docs"])

    # Exact docs-whitelist agreement and public snapshot hygiene.
    all_docs = sorted(p for p in files if p.startswith("docs/"))
    expected_docs = sorted(public_docs)
    if scope == "public":
        if all_docs != expected_docs:
            missing = sorted(set(expected_docs) - set(all_docs))
            extra = sorted(set(all_docs) - set(expected_docs))
            if missing:
                errors.append("public snapshot missing whitelisted docs: " + ", ".join(missing))
            if extra:
                errors.append("public snapshot contains non-whitelisted docs: " + ", ".join(extra))
        stripped = [
            rel
            for rel in files
            if rel in set(basis["stripped_exact"])
            or any(rel.startswith(prefix) for prefix in basis["stripped_prefixes"])
        ]
        if stripped:
            errors.append("public snapshot contains stripped private files: " + ", ".join(sorted(stripped)))
        if files != projection:
            errors.append("public snapshot contains files outside the public projection")
    else:
        projected_docs = sorted(p for p in projection if p.startswith("docs/"))
        if projected_docs != expected_docs:
            missing = sorted(set(expected_docs) - set(projected_docs))
            extra = sorted(set(projected_docs) - set(expected_docs))
            if missing:
                errors.append("public projection missing whitelisted docs: " + ", ".join(missing))
            if extra:
                errors.append("public projection has unregistered whitelisted docs: " + ", ".join(extra))

    for rel in public_root_docs + public_docs:
        if rel not in file_set:
            errors.append("missing public document: " + rel)
        elif rel not in projection_set:
            errors.append("public document stripped by whitelist: " + rel)

    # Every Markdown document that ends up public must be UTF-8, BOM-free, H1.
    md_candidates = sorted(set(public_root_docs + [p for p in public_docs if p.endswith(".md")]))
    texts: dict[str, str] = {}
    for rel in md_candidates:
        if rel not in file_set or rel not in projection_set:
            continue
        try:
            raw = (root / rel).read_bytes()
            text = raw.decode("utf-8")
        except (OSError, UnicodeDecodeError) as exc:
            errors.append(f"{rel}: cannot read as UTF-8: {exc}")
            continue
        texts[rel] = text
        if text.startswith("\ufeff"):
            errors.append(f"{rel}: UTF-8 BOM is not allowed")
        if not any(line.startswith("# ") for _, line in visible_lines(text)):
            errors.append(f"{rel}: missing level-1 heading")

    slugs = {rel: headings(text) for rel, text in texts.items()}
    link_count = 0
    docs_ref_count = 0
    for source, text in sorted(texts.items()):
        for line, raw_ref, style in references(text):
            if style == "undefined-ref":
                errors.append(f"{source}:{line} undefined reference [{raw_ref}]")
                continue
            result = resolve(source, raw_ref)
            if result is None:
                continue
            target, fragment = result
            link_count += 1
            place = f"{source}:{line}"
            reachable = target in projection_set or any(
                rel.startswith(target + "/") for rel in projection_set
            )
            if target == ".." or target.startswith("../") or not reachable:
                errors.append(f"{place} unreachable {style} target after public filtering: {target}")
                continue
            if fragment and target in slugs and fragment not in slugs[target]:
                errors.append(f"{place} broken anchor: {target}#{fragment}")
        for line, token in docs_path_tokens(text):
            docs_ref_count += 1
            if _path_or_dir_known(token, projection_set):
                continue
            if _path_or_dir_known(token, file_set):
                errors.append(
                    f"{source}:{line} references internal-only docs path not in public snapshot: {token}"
                )
            else:
                errors.append(f"{source}:{line} references missing docs path: {token}")

    public_file_count = len(projection)
    stats = {
        "scope": scope,
        "root": str(root),
        "basis": basis.get("_path", BASIS_RELATIVE.as_posix()),
        "public_files": public_file_count,
        "candidate_files": len(files),
        "public_docs": len(public_docs),
        "public_root_docs": len(public_root_docs),
        "markdown_docs_checked": len(texts),
        "links_checked": link_count,
        "docs_path_tokens_checked": docs_ref_count,
        "errors": len(errors),
    }
    return errors, stats, projection, files


def visible_lines(text: str):
    fence = ""
    for number, line in enumerate(text.splitlines(), 1):
        if fence:
            if re.fullmatch(r" {0,3}" + re.escape(fence[0]) + "{%d,}" % len(fence) + r"\s*", line):
                fence = ""
        elif match := re.match(r" {0,3}(```+|~~~+)", line):
            fence = match[1]
        else:
            yield number, line


def headings(text: str) -> set[str]:
    slugs: set[str] = set()
    for _, line in visible_lines(text):
        if match := re.match(r"^ {0,3}#{1,6}\s+(.+)", line):
            label = LINK.sub("]", match[1]).strip().lower()
            base = re.sub(r"[^\w -]", "", label).replace(" ", "-")
            slug, index = base, 0
            while slug in slugs:
                index += 1
                slug = f"{base}-{index}"
            slugs.add(slug)
    return slugs


def references(text: str):
    definitions = {
        line.split("]", 1)[0].strip()[1:].casefold()
        for _, line in visible_lines(text)
        if DEFINITION.match(line)
    }
    for number, line in visible_lines(text):
        plain = CODE.sub("", line)
        for ref in re.finditer(r"\[([^\[\]]+)\]\[([^\[\]]*)\]", plain):
            if (ref[2] or ref[1]).casefold() not in definitions:
                yield number, ref[2] or ref[1], "undefined-ref"
        for pattern in (LINK, DEFINITION, HTML):
            for match in pattern.finditer(plain):
                yield number, next(value for value in match.groups() if value), "link"
        for match in CODE.finditer(line):
            if CODE_PATH.fullmatch(match[2]) and not RUNTIME_PATH.search(match[2]):
                yield number, "/" + match[2], "path"


def resolve(source: str, ref: str):
    if re.match(r"^(?:[a-zA-Z][\w+.-]*:|//)", ref):
        return None
    path, _, anchor = ref.partition("#")
    path = unquote(path.split("?")[0])
    base = "" if path.startswith("/") else posixpath.dirname(source)
    target = posixpath.normpath(posixpath.join(base, path.lstrip("/"))) if path else source
    return target, unquote(anchor)


def run(root: str | Path, basis: dict | None = None, scope: str | None = None):
    return public_docs_dependencies(Path(root), basis=basis, scope=scope)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", default=str(Path(__file__).resolve().parent.parent))
    parser.add_argument("--json", action="store_true", help="emit machine-readable stats")
    args = parser.parse_args(argv)
    try:
        errors, stats, _, _ = public_docs_dependencies(Path(args.root))
    except (BasisError, ScopeError, RuntimeError) as exc:
        print(f"PUBLIC DOCS CONTRACT ERROR: {exc}", file=sys.stderr)
        return 2
    for error in errors:
        print("ERROR", error)
    if args.json:
        import json

        print(json.dumps(stats, ensure_ascii=False, sort_keys=True))
    if errors:
        print(
            f"public-docs-contract: FAILED scope={stats['scope']} docs={stats['public_docs']} "
            f"errors={len(errors)}"
        )
        return 1
    print(
        f"public-docs-contract: OK scope={stats['scope']} public_docs={stats['public_docs']} "
        f"root_docs={stats['public_root_docs']} markdown={stats['markdown_docs_checked']} "
        f"links={stats['links_checked']} public_files={stats['public_files']}"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
