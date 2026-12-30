#!/usr/bin/env python3
"""Documentation gate for both repository scopes (public snapshot and full candidate).

Always runs the public documentation contract (``deploy/check_public_docs.py``):
public docs may only reference files reachable after the public whitelist is
applied, and in a public snapshot the docs set must equal the contract exactly.

Additionally, when the deterministic scope is ``internal`` (full development
checkout), this gate runs the internal-only documentation maintenance checks
(``docs/maintenance/check_docs.py`` and its unit tests). Those scripts and the
internal docs they inspect are stripped from the public snapshot by the publish
whitelist, so the internal scope cannot run in public; the gate reports that
scope boundary explicitly instead of treating missing files as a pass.

Exit codes: 0 pass; 1 contract/check failure; 2 scope, basis, or required
internal gate file error.
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
from pathlib import Path

from ci_scope import BasisError, ScopeError, detect_scope, load_basis

PUBLIC_DOCS_CHECKER = "deploy/check_public_docs.py"
INTERNAL_DOCS_CHECKER = "docs/maintenance/check_docs.py"
INTERNAL_DOCS_TESTS = "docs/maintenance/test_check_docs.py"


def _run(cmd: list[str], root: Path, env: dict[str, str] | None = None) -> int:
    print(f"[docs-gate] RUN {' '.join(cmd)}", flush=True)
    proc = subprocess.run(cmd, cwd=root, env=env, check=False)
    print(f"[docs-gate] EXIT {proc.returncode}", flush=True)
    return proc.returncode


def run_gate(root: str | Path, scope: str | None = None) -> tuple[list[str], list[dict], str, str]:
    root = Path(root)
    basis = load_basis(root)
    if scope is None:
        scope = detect_scope(root, basis)
    print(
        f"[docs-gate] scope={scope} root={root} basis=deploy/ci_public_contract.json",
        flush=True,
    )

    errors: list[str] = []
    checks: list[dict] = []

    checker = root / PUBLIC_DOCS_CHECKER
    public_cmd = [sys.executable, "-B", PUBLIC_DOCS_CHECKER]
    if checker.is_file():
        rc = _run(public_cmd, root)
        checks.append({"check": "public_docs_contract", "command": public_cmd[1:], "exit": rc})
        if rc != 0:
            errors.append(f"public docs contract failed (exit {rc})")
    else:
        print(f"[docs-gate] ERROR required public contract checker missing: {PUBLIC_DOCS_CHECKER}")
        errors.append(f"required public docs checker missing: {PUBLIC_DOCS_CHECKER}")
        checks.append(
            {"check": "public_docs_contract", "command": public_cmd[1:], "exit": 2, "missing": True}
        )

    if scope == "internal":
        internal_cmd = [sys.executable, "-B", INTERNAL_DOCS_CHECKER]
        if (root / INTERNAL_DOCS_CHECKER).is_file():
            rc = _run(internal_cmd, root)
            checks.append(
                {"check": "internal_docs_maintenance", "command": ["python3", "-B", INTERNAL_DOCS_CHECKER], "exit": rc}
            )
            if rc != 0:
                errors.append(f"internal docs maintenance check failed (exit {rc})")
        else:
            print(f"[docs-gate] ERROR internal scope requires {INTERNAL_DOCS_CHECKER}")
            errors.append(f"internal scope requires missing docs maintenance checker: {INTERNAL_DOCS_CHECKER}")
            checks.append(
                {"check": "internal_docs_maintenance", "command": ["python3", "-B", INTERNAL_DOCS_CHECKER], "exit": 2}
            )

        tests_cmd = [sys.executable, "-B", "-m", "unittest", INTERNAL_DOCS_TESTS]
        if (root / INTERNAL_DOCS_TESTS).is_file():
            env = dict(os.environ)
            env["PYTHONPATH"] = "docs/maintenance" + (
                os.pathsep + env["PYTHONPATH"] if env.get("PYTHONPATH") else ""
            )
            rc = _run(tests_cmd, root, env=env)
            checks.append(
                {
                    "check": "internal_docs_unit_tests",
                    "command": ["PYTHONPATH=docs/maintenance", "python3", "-B", "-m", "unittest", INTERNAL_DOCS_TESTS],
                    "exit": rc,
                }
            )
            if rc != 0:
                errors.append(f"internal docs maintenance unit tests failed (exit {rc})")
        else:
            print(f"[docs-gate] ERROR internal scope requires {INTERNAL_DOCS_TESTS}")
            errors.append(f"internal scope requires missing docs maintenance tests: {INTERNAL_DOCS_TESTS}")
            checks.append(
                {
                    "check": "internal_docs_unit_tests",
                    "command": ["PYTHONPATH=docs/maintenance", "python3", "-B", "-m", "unittest", INTERNAL_DOCS_TESTS],
                    "exit": 2,
                }
            )
        scope_note = (
            "internal docs maintenance scope: ACTIVE (scope=internal; internal docs maintenance gate and unit tests ran)"
        )
    else:
        scope_note = (
            "internal docs maintenance scope: NOT APPLICABLE in public snapshot "
            "(scope=public; private docs/maintenance scripts and internal docs are excluded by the public whitelist); "
            "the public docs contract ran above and must pass"
        )
        print(f"[docs-gate] {scope_note}")

    print(f"[docs-gate] checks_run={len(checks)} errors={len(errors)}")
    return errors, checks, scope, scope_note


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", default=str(Path(__file__).resolve().parent.parent))
    parser.add_argument("--json", action="store_true", help="emit machine-readable summary")
    args = parser.parse_args(argv)
    try:
        errors, checks, scope, scope_note = run_gate(args.root)
    except (BasisError, ScopeError, RuntimeError) as exc:
        print(f"DOCS GATE ERROR: {exc}", file=sys.stderr)
        return 2
    if args.json:
        print(
            json.dumps(
                {
                    "scope": scope,
                    "checks": checks,
                    "errors": errors,
                    "scope_note": scope_note,
                },
                ensure_ascii=False,
                sort_keys=True,
            )
        )
    for error in errors:
        print(f"[docs-gate] FAIL {error}")
    if errors:
        print(f"docs-gate: FAILED scope={scope} checks={len(checks)} errors={len(errors)}")
        return 1
    print(f"docs-gate: OK scope={scope} checks={len(checks)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
