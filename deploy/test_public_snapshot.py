#!/usr/bin/env python3
"""Offline public snapshot integration test.

Builds a fresh offline copy that matches the real public publish whitelist and
runs the public-repository workflow checks inside that copy.  The point is to
catch public workflow steps that still reference internal-only files which the
publish stripping step removes.

The whitelist is not a hand-curated test list:

* In the full internal candidate, the rules are parsed from the actual
  ``scripts/publish-github.sh`` and compared with the authoritative public basis
  ``deploy/ci_public_contract.json``.
* In the public snapshot, the private helper is absent by design, so the public
  basis is the source of truth and the current tree must equal its exact
  projection.

Every check that runs in the copy fails closed: a missing checker file is an
execution error (non-zero), never a skipped step, and there is no
continue-on-error or exception swallowing path.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

from check_public_docs import inventory_files, project_public_files, validate_basis_shape
from ci_scope import BasisError, ScopeError, detect_scope, load_basis

ROOT = Path(__file__).resolve().parent.parent
EMPTY_EMBED_PATH = 'apps/api-go/internal/web/dist/.gitkeep'
EMPTY_BLOB = 'e69de29bb2d1d6434b8b29ae775ad8c2e48c5391'


def verify_empty_embed(root: Path) -> None:
    index = subprocess.run(['git', 'ls-files', '--stage', '-z', '--', EMPTY_EMBED_PATH],
                           cwd=root, capture_output=True, check=True).stdout
    head = subprocess.run(['git', 'ls-tree', '-z', 'HEAD', '--', EMPTY_EMBED_PATH],
                          cwd=root, capture_output=True, check=True).stdout
    if (index != f'100644 {EMPTY_BLOB} 0\t{EMPTY_EMBED_PATH}\0'.encode()
            or head != f'100644 blob {EMPTY_BLOB}\t{EMPTY_EMBED_PATH}\0'.encode()):
        raise SnapshotError('embed placeholder index or HEAD metadata differs from fixed empty blob')


def private_source_path(name: str) -> bool:
    for part in Path(name).parts:
        lower = part.lower()
        if (lower in {'.git', '.agents', '.codex', '.aws', '.ssh', 'node_modules', 'dist',
                      'prompt-kit', 'credentials', 'id_rsa', 'id_ed25519'}
                or lower.startswith('.env') or lower == 'agents.md' or lower.startswith('agents.md.bak-')
                or lower.endswith(('.db', '.sqlite', '.sqlite3', '.pem', '.key', '.p12', '.pfx', '.secret'))):
            return True
    return False

SHELL_SYNTAX_STEP = """set -euo pipefail
git ls-files '*.sh' | while IFS= read -r script; do
  bash -n "$script"
  first_line="$(head -n 1 "$script")"
  case "$first_line" in
    *'/sh'*) sh -n "$script" ;;
  esac
done
"""

# Public checks executed inside the freshly extracted offline copy.  The
# snapshot script itself is intentionally not in this list (avoid recursion);
# it is exercised as its own workflow step by the evidence run and CI.
PUBLIC_CHECK_COMMANDS = (
    ("docs_gate", [sys.executable, "-B", "deploy/check_docs_gate.py"]),
    ("publish_workflow_contract", [sys.executable, "-B", "deploy/check_ci_public_contract.py"]),
    ("public_contract_negative_tests", [sys.executable, "-B", "deploy/test_ci_public_contract.py"]),
    ("workflow_audit", [sys.executable, "-B", "deploy/test_ci_workflow.py", "--audit"]),
    ("ci_unit_tests", [sys.executable, "-B", "deploy/test_ci_workflow.py"]),
    ("public_docs_tests", [sys.executable, "-B", "deploy/test_public_docs.py"]),
    ("restore_tests", [sys.executable, "-B", "deploy/test_restore.py"]),
    ("public_docs_scan", ["bash", "scripts/check-public-docs.sh"]),
    ("shell_syntax_workflow_step", ["bash", "-c", SHELL_SYNTAX_STEP]),
)


class SnapshotError(RuntimeError):
    """Raised when the snapshot cannot be built from the actual whitelist."""


def derive_publish_rules(script_text: str) -> dict:
    """Parse the actual publish whitelist rules from ``scripts/publish-github.sh``.

    The current helper declares its projection as JSON. Legacy helper fixtures
    retain their original stripping-token checks.
    """
    marker = re.search(r'(?m)^PUBLIC_PROJECTION = (\{.*\})$', script_text)
    if marker:
        try:
            rules = json.loads(marker.group(1))
            if set(rules) != {"docs_keep_regex", "stripped_exact", "stripped_prefixes"}:
                raise ValueError("invalid rule keys")
            re.compile(rules["docs_keep_regex"])
            if not all(isinstance(rules[key], list) and all(isinstance(item, str) for item in rules[key])
                       for key in ("stripped_exact", "stripped_prefixes")):
                raise ValueError("invalid strip rules")
        except (ValueError, TypeError, re.error) as exc:
            raise SnapshotError(f"invalid public projection: {exc}") from exc
        return rules
    code_lines = [line for line in script_text.splitlines() if not line.lstrip().startswith("#")]
    code = "\n".join(code_lines)
    required = (
        "git ls-files -z docs",
        'rm -- "$f"',
        'if [[ ! "$f" =~ $DOCS_KEEP_RE ]]',
        "rm -- scripts/publish-github.sh",
        "git ls-files -z",
    )
    missing = [token for token in required if token not in code]
    if missing:
        raise SnapshotError(
            "publish helper is missing required whitelist stripping tokens: " + ", ".join(missing)
        )
    regexes = re.findall(r"^DOCS_KEEP_RE='([^']+)'$", code, re.M)
    if len(regexes) != 1:
        raise SnapshotError(
            f"publish helper must define exactly one DOCS_KEEP_RE; found {regexes!r}"
        )
    exact: set[str] = set()
    prefixes: set[str] = set()
    match = re.search(
        r'(?m)^\s*([A-Za-z0-9_.*-]+(?:\|[A-Za-z0-9_.*-]+)+)\)\s*rm -f -- "\$f"\s*(?:;;)?\s*$',
        code,
    )
    if not match:
        raise SnapshotError("publish helper private-routing strip case pattern not found")
    for alternative in match.group(1).split("|"):
        if alternative.endswith("*"):
            prefixes.add(alternative[:-1])
        else:
            exact.add(alternative)
    if "scripts/publish-github.sh" not in code:
        raise SnapshotError("publish helper self-strip rule not found")
    exact.add("scripts/publish-github.sh")
    if "rm -- deploy/test_publish_candidate.py" in code:
        exact.add("deploy/test_publish_candidate.py")
    required_exact = {"PROJECT_INDEX.md", "AGENTS.md"}
    if not required_exact.issubset(exact):
        raise SnapshotError(f"publish helper stripped exact set incomplete: {sorted(exact)}")
    if "AGENTS.md.bak-" not in prefixes:
        raise SnapshotError(f"publish helper stripped prefix set incomplete: {sorted(prefixes)}")
    return {
        "docs_keep_regex": regexes[0],
        "stripped_exact": sorted(exact),
        "stripped_prefixes": sorted(prefixes),
    }


def _project_with_rules(files: list[str], rules: dict) -> list[str]:
    stripped_exact = set(rules["stripped_exact"])
    prefixes = tuple(rules["stripped_prefixes"])
    docs_keep = re.compile(rules["docs_keep_regex"])
    projected = []
    for rel in files:
        if rel in stripped_exact:
            continue
        if any(rel.startswith(prefix) for prefix in prefixes):
            continue
        if rel.startswith("docs/") and not docs_keep.match(rel):
            continue
        projected.append(rel)
    return sorted(set(projected))


def _rules_parity_errors(rules: dict, basis: dict) -> list[str]:
    errors = []
    if rules["docs_keep_regex"] != basis["docs_keep_regex"]:
        errors.append(
            "publish helper DOCS_KEEP_RE differs from public basis: "
            f"helper={rules['docs_keep_regex']!r} basis={basis['docs_keep_regex']!r}"
        )
    if sorted(rules["stripped_exact"]) != sorted(basis["stripped_exact"]):
        errors.append(
            "publish helper stripped exact files differ from public basis: "
            f"helper={sorted(rules['stripped_exact'])} basis={sorted(basis['stripped_exact'])}"
        )
    if sorted(rules["stripped_prefixes"]) != sorted(basis["stripped_prefixes"]):
        errors.append(
            "publish helper stripped prefixes differ from public basis: "
            f"helper={sorted(rules['stripped_prefixes'])} basis={sorted(basis['stripped_prefixes'])}"
        )
    return errors


def plan_snapshot(root: Path, basis: dict, scope: str):
    """Return ``(errors, files, rules_source, public_files, candidate_files)``."""
    root = Path(root)
    errors: list[str] = []
    if scope == 'internal' and (root / '.git').exists():
        proc = subprocess.run(['git', 'ls-files', '-z', '--cached'],
                              cwd=root, capture_output=True, check=True)
        names = {os.fsdecode(item) for item in proc.stdout.split(b'\0') if item}
        additions = subprocess.run(['git', 'diff', '--cached', '--name-only', '--diff-filter=A', '-z'],
                                   cwd=root, capture_output=True, check=True)
        names -= {os.fsdecode(item) for item in additions.stdout.split(b'\0') if item}
        verify_empty_embed(root)
        candidate_files = sorted(name for name in names if name == EMPTY_EMBED_PATH or
                                 (not private_source_path(name) and not (root / name).is_symlink()
                                  and (root / name).is_file()))
    else:
        candidate_files = inventory_files(root)
    if scope == "internal":
        helper = root / "scripts/publish-github.sh"
        if not helper.is_file():
            raise SnapshotError("internal scope requires scripts/publish-github.sh to derive whitelist")
        rules = derive_publish_rules(helper.read_text(encoding="utf-8"))
        errors.extend(_rules_parity_errors(rules, basis))
        rules_source = "scripts/publish-github.sh"
        expected = _project_with_rules(candidate_files, rules)
        stripped = sorted(set(candidate_files) - set(expected))
    elif scope == "public":
        rules_source = "deploy/ci_public_contract.json"
        expected = project_public_files(candidate_files, basis)
        stripped = sorted(set(candidate_files) - set(expected))
        extras = sorted(set(candidate_files) - set(expected))
        if extras:
            errors.append(
                "public snapshot contains files outside the public projection: " + ", ".join(extras)
            )
        if sorted(candidate_files) != sorted(expected):
            missing = sorted(set(expected) - set(candidate_files))
            if missing:
                errors.append("public snapshot missing files from projection: " + ", ".join(missing))
    else:
        raise SnapshotError(f"unsupported scope for snapshot: {scope}")

    # Required public files/docs must survive the actual whitelist.
    expected_set = set(expected)
    for key, rel in sorted(basis["public_files"].items()):
        if rel not in expected_set:
            errors.append(f"public contract helper {rel} ({key}) missing from public snapshot")
    for rel in list(basis["public_root_docs"]) + list(basis["public_docs"]):
        if rel not in expected_set:
            errors.append(f"public document {rel} missing from public snapshot")

    # The whitelist must not leak anything the public basis declares private.
    for rel in stripped:
        if rel in expected_set:
            errors.append(f"stripped file unexpectedly present in public snapshot: {rel}")

    # Docs set must exactly equal the public whitelist; root markdown must be
    # the public root docs set.
    docs = sorted(p for p in expected if p.startswith("docs/"))
    if docs != sorted(basis["public_docs"]):
        errors.append(
            "public snapshot docs set does not equal basis public_docs: "
            f"projected={docs} basis={sorted(basis['public_docs'])}"
        )
    root_md = sorted(p for p in expected if "/" not in p and p.endswith(".md"))
    if root_md != sorted(basis["public_root_docs"]):
        errors.append(
            "public snapshot root markdown set does not equal basis public_root_docs: "
            f"projected={root_md} basis={sorted(basis['public_root_docs'])}"
        )
    for rel in basis["stripped_exact"]:
        if rel in expected_set:
            errors.append(f"public snapshot includes stripped exact file: {rel}")
    for prefix in basis["stripped_prefixes"]:
        for rel in expected:
            if rel.startswith(prefix):
                errors.append(f"public snapshot includes stripped-prefix file: {rel}")
    return errors, candidate_files, expected, rules_source, stripped


def copy_snapshot(root: Path, files: list[str], dest: Path) -> None:
    dest.mkdir(parents=True, exist_ok=True)
    for rel in files:
        target = dest / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        if rel == EMPTY_EMBED_PATH and (root / '.git').exists():
            verify_empty_embed(root)
            target.write_bytes(b'')
            target.chmod(0o644)
        else:
            source = root / rel
            if source.is_symlink() or not source.is_file():
                raise SnapshotError(f"snapshot source is not a regular file: {rel}")
            shutil.copy2(source, target)


def init_snapshot_git(dest: Path) -> None:
    """Initialize an index so workflow steps using ``git ls-files`` run."""
    env = dict(os.environ)
    env.setdefault("GIT_CONFIG_NOSYSTEM", "1")
    for command in ("git -c core.hooksPath=/dev/null init -q", "git -c core.hooksPath=/dev/null add -A"):
        proc = subprocess.run(command.split(), cwd=dest, env=env, capture_output=True, text=True)
        if proc.returncode != 0:
            raise SnapshotError(
                f"snapshot git setup failed ({command}): {proc.stderr.strip()}"
            )


def run_public_checks(copy_root: Path) -> list[dict]:
    """Run all public checks in ``copy_root``; no step is skipped on missing files."""
    results: list[dict] = []
    for name, command in PUBLIC_CHECK_COMMANDS:
        print(f"### CHECK {name}: {' '.join(command)}", flush=True)
        try:
            proc = subprocess.run(command, cwd=copy_root, capture_output=True, text=True)
            code = proc.returncode
            stdout = proc.stdout
            stderr = proc.stderr
        except FileNotFoundError as exc:
            code = 127
            stdout = ""
            stderr = f"checker executable/file missing: {exc}"
        if stdout:
            print(stdout, end="" if stdout.endswith("\n") else "\n", flush=True)
        if stderr:
            print(stderr, end="" if stderr.endswith("\n") else "\n", file=sys.stderr, flush=True)
        print(f"### CHECK {name}: exit={code}", flush=True)
        results.append({"name": name, "command": command, "exit_code": code})
    return results


def run_snapshot(root: Path, *, verbose: bool = True) -> dict:
    root = Path(root).resolve()
    basis = load_basis(root)
    scope = detect_scope(root, basis)
    shape_errors = validate_basis_shape(basis)
    errors, candidate_files, expected, rules_source, stripped = plan_snapshot(root, basis, scope)
    errors = shape_errors + errors
    if verbose:
        print(
            f"public snapshot plan: scope={scope} candidate_files={len(candidate_files)} "
            f"public_files={len(expected)} rules={rules_source} stripped={len(stripped)}"
        )
    checks: list[dict] = []
    snapshot_files: list[str] = []
    if not errors:
        with tempfile.TemporaryDirectory(prefix="np-public-snapshot-") as tmp:
            dest = Path(tmp) / "public"
            copy_snapshot(root, expected, dest)
            snapshot_files = sorted(inventory_files(dest))
            if snapshot_files != sorted(expected):
                errors.append(
                    "copied snapshot file set differs from plan: "
                    f"extra={sorted(set(snapshot_files) - set(expected))} "
                    f"missing={sorted(set(expected) - set(snapshot_files))}"
                )
            if not errors:
                init_snapshot_git(dest)
                indexed = sorted(inventory_files(dest))
                if indexed != sorted(expected):
                    errors.append(
                        "git-indexed snapshot file set differs from plan: "
                        f"extra={sorted(set(indexed) - set(expected))} "
                        f"missing={sorted(set(expected) - set(indexed))}"
                    )
            if not errors:
                checks = run_public_checks(dest)
    failed_checks = [c["name"] for c in checks if c["exit_code"] != 0]
    ok = not errors and len(checks) == len(PUBLIC_CHECK_COMMANDS) and not failed_checks
    result = {
        "scope": scope,
        "root": str(root),
        "rules_source": rules_source,
        "candidate_files": len(candidate_files),
        "public_files": len(expected),
        "stripped_files": len(stripped),
        "snapshot_files": len(expected),
        "checks": checks,
        "errors": errors,
        "failed_checks": failed_checks,
        "ok": ok,
    }
    if verbose:
        for error in errors:
            print(f"SNAPSHOT ERROR: {error}", file=sys.stderr)
        print(
            f"public snapshot result: {'PASS' if ok else 'FAIL'} scope={scope} "
            f"public_files={len(expected)} checks={len(checks)}/{len(PUBLIC_CHECK_COMMANDS)} "
            f"failed={failed_checks}"
        )
    return result


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", default=str(ROOT))
    parser.add_argument("--json", action="store_true", help="emit machine-readable summary")
    args = parser.parse_args(argv)
    try:
        result = run_snapshot(Path(args.root))
    except (BasisError, ScopeError, SnapshotError, RuntimeError, OSError, json.JSONDecodeError) as exc:
        print(f"PUBLIC SNAPSHOT ERROR: {exc}", file=sys.stderr)
        return 2
    if args.json:
        print(json.dumps(result, ensure_ascii=False, sort_keys=True))
    return 0 if result["ok"] else 1


if __name__ == "__main__":
    sys.exit(main())
