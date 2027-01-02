#!/usr/bin/env python3
"""Static release/workflow/public-snapshot contract checks for CI.

Replaces the inline workflow heredoc so the same contract is checkable from the
full internal candidate and from the public snapshot (which has no internal
SUMMARY, private routing, publish helper, or non-whitelisted docs).

Two layers:

* Common public contract (always executed): package version, docker-publish
  workflow invariants, Dockerfile runtime identity, no ``continue-on-error`` in
  any workflow, CI never publishes/pushes, retired Node backend paths absent,
  toolchain pins in ``.github/workflows/ci.yml`` match the authoritative public
  basis, workflow commands only reference files present in the public
  projection, and the public contract helpers are present in that projection.

* Internal scope only: static inspection of ``scripts/publish-github.sh``
  (whitelist regex parity with the public basis, dry-run support, and the
  required stripping / leak-gate / public docs scan steps) plus parity with the
  internal SUMMARY pins. The script is only read, never executed.

In public scope the internal publish-helper assertions are not applicable
because the helper is stripped; instead the public snapshot contract checks
that private files are absent and the equivalent public constraints hold.
No failure is masked and nothing is skipped when a required file is missing.
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

from check_public_docs import (
    REQUIRED_PINS,
    inventory_files,
    project_public_files,
    validate_basis_shape,
)
from ci_scope import (
    BasisError,
    ScopeError,
    detect_scope,
    load_basis,
)

VERSION_RE = re.compile(r"\d+\.\d+\.\d+([+-][0-9A-Za-z.-]+)?")
PIN_PREFIXES = {
    "SQLC_VERSION": "sqlc",
    "OAPI_CODEGEN_VERSION": "oapi-codegen",
    "GOLANGCI_LINT_VERSION": "golangci-lint",
}
REMOVED_NODE_PATHS = ("apps/api/src", "deploy/docker-compose.node.yml", "deploy/Dockerfile")
WORKFLOW_PATH_TOKEN = re.compile(
    r"(?<![\w/.-])((?:docs|apps|scripts|deploy|packages|\.github)/[A-Za-z0-9_./-]+)"
)
PIN_ASSIGNMENT = re.compile(
    r"""(?m)^\s*(SQLC_VERSION|OAPI_CODEGEN_VERSION|GOLANGCI_LINT_VERSION):\s*['"]?(v[^'"\s#]+)['"]?\s*(?:#.*)?$"""
)
REQUIRED_PUBLIC_FILES_KEYS = (
    "docs_contract_checker",
    "docs_gate",
    "contract_checker",
    "contract_negative_tests",
    "snapshot_integration_test",
    "scope_helper",
    "audit_script",
    "audit_semantics",
    "public_docs_scan_entry",
    "public_docs_scanner",
    "public_docs_tests",
)
REQUIRED_CI_COMMANDS = (
    "python3 -B deploy/check_docs_gate.py",
    "python3 -B deploy/check_ci_public_contract.py",
    "python3 -B deploy/test_ci_public_contract.py",
    "python3 -B deploy/test_public_snapshot.py",
    "python3 -B deploy/test_ci_workflow.py --audit",
)


class Report:
    def __init__(self) -> None:
        self.errors: list[str] = []
        self.checks = 0
        self.checks_internal_only = 0
        self.checks_public_specific = 0

    def require(self, condition: bool, message: str, *, layer: str = "common") -> None:
        self.checks += 1
        if layer == "internal":
            self.checks_internal_only += 1
        elif layer == "public":
            self.checks_public_specific += 1
        if not condition:
            self.errors.append(message)


def _known(token: str, collection: set[str]) -> bool:
    base = token.rstrip("/")
    if not base:
        return True
    if base in collection:
        return True
    return any(rel.startswith(base + "/") for rel in collection)


EXPECTED_PUBLISH_TOKENS = (
    ("--dry-run) DRY_RUN=1", "publish helper dry-run option"),
    ("git ls-files -z docs", "publish helper docs inventory loop"),
    ('rm -- "$f"', "publish helper removes non-whitelisted docs"),
    ("rm -- scripts/publish-github.sh", "publish helper strips itself from public snapshot"),
    ("PROJECT_INDEX.md|AGENTS.md|AGENTS.md.bak-*)", "publish helper strips private routing/AGENTS files"),
    ('rm -f -- "$f"', "publish helper removes private routing files"),
    ('find docs -type f | grep -vE "$DOCS_KEEP_RE"', "publish helper checks docs/ only has whitelist"),
    ("bash scripts/check-public-docs.sh --root \"$PWD\"", "publish helper runs public docs scan gate"),
    ("scripts/public_docs_scan.py", "publish helper requires public docs scanner"),
    ("git add -A", "publish helper stages the stripped snapshot"),
)


def publish_helper_checks(script_text: str, basis: dict) -> list[tuple[bool, str]]:
    """Static checks for the internal publish helper text (never executes it)."""
    results: list[tuple[bool, str]] = []
    if 'PUBLIC_PROJECTION = ' in script_text:
        from test_public_snapshot import SnapshotError, derive_publish_rules

        try:
            rules = derive_publish_rules(script_text)
        except (SnapshotError, ValueError) as exc:
            return [(False, f'publish helper projection invalid: {exc}')]
        for key in ('docs_keep_regex', 'stripped_exact', 'stripped_prefixes'):
            actual, expected = rules.get(key), basis.get(key)
            ok = sorted(actual) == sorted(expected) if isinstance(expected, list) and isinstance(actual, list) else actual == expected
            results.append((ok, f'publish helper projection {key} differs from public basis'))
        # Structural checks complement real negative and candidate-projection tests.
        required = ('project_public_files(', 'public_docs_dependencies(', 'scan_candidates(',
                    "parser.add_argument('--output'", 'private_path(', 'safe_source(')
        for token in required:
            results.append((token in script_text, f'publish helper missing required guard: {token}'))
        for token in ('git add -A', 'git commit', 'git push', 'git tag', '--force'):
            results.append((token not in script_text, f'publish helper has forbidden Git write: {token}'))
        return results
    code_lines = [line for line in script_text.splitlines() if not line.lstrip().startswith("#")]
    code = "\n".join(code_lines)
    rules = re.findall(r"^DOCS_KEEP_RE='([^']+)'$", code, re.M)
    results.append(
        (
            rules == [basis["docs_keep_regex"]],
            "publish helper DOCS_KEEP_RE does not match public basis docs_keep_regex: "
            f"script={rules!r} basis={basis['docs_keep_regex']!r}",
        )
    )
    for token, label in EXPECTED_PUBLISH_TOKENS:
        results.append((token in code, f"{label} missing from publish helper code: {token!r}"))
    return results


def validate_publish_helper(script_text: str, basis: dict) -> list[str]:
    """Return only the failing publish-helper messages."""
    return [message for ok, message in publish_helper_checks(script_text, basis) if not ok]


def _workflow_checks(root: Path, basis: dict, scope: str, report: Report) -> str:
    version = json.loads((root / "package.json").read_text(encoding="utf-8"))["version"]
    report.require(bool(VERSION_RE.fullmatch(version)), f"invalid package.json version: {version!r}")

    publish_path = root / ".github/workflows/docker-publish.yml"
    publish = publish_path.read_text(encoding="utf-8")
    publish_body = "\n".join(
        line for line in publish.splitlines() if not line.lstrip().startswith("#")
    )
    rules = [
        ("pull_request:" not in publish_body, "docker-publish must not run on pull_request"),
        (not re.search(r"(?m)^  pull_request:", publish_body), "docker-publish pull_request trigger present"),
        (not re.search(r"(?m)^  workflow_run:", publish_body), "docker-publish workflow_run trigger present"),
        (not re.search(r"(?m)^  schedule:", publish_body), "docker-publish schedule trigger present"),
        (not re.search(r"(?m)^  release:", publish_body), "docker-publish release trigger present"),
        (bool(re.search(r"(?m)^  push:\s*$", publish_body)), "docker-publish push trigger missing"),
        (
            bool(re.search(r"(?m)^    tags:\s*\[\s*['\"]?v\*['\"]?\s*\]\s*$", publish_body)),
            "docker-publish tags must be v*",
        ),
        (bool(re.search(r"(?m)^  workflow_dispatch:\s*$", publish_body)), "manual dispatch must be preserved"),
        ("branches:" not in publish_body, "docker-publish must not trigger on branches"),
        ("docker/build-push-action@v6" in publish_body, "buildx build action missing"),
        (
            "linux/amd64" in publish_body and "linux/arm64" in publish_body,
            "both architectures required",
        ),
        ("ubuntu-24.04-arm" in publish_body, "arm64 must use a native arm64 runner"),
        ("qemu" not in publish_body.lower(), "native multi-arch builds must not use QEMU"),
        ("push-by-digest=true" in publish_body, "per-arch digest push required"),
        ("imagetools create" in publish_body, "manifest merge required"),
        ("docker/setup-buildx-action@v3" in publish_body, "setup-buildx action missing"),
        ("docker/login-action@v3" in publish_body, "login action missing"),
        (
            "GITHUB_REF_NAME" in publish_body and "package.json" in publish_body,
            "tag/version equality check missing",
        ),
        (
            bool(re.search(r"(?m)^\s*needs:\s*\[?build\]?\s*$", publish_body)),
            "merge job must depend on build",
        ),
        (
            "permissions:" in publish_body and "packages: write" in publish_body,
            "publish permissions must be explicit",
        ),
    ]
    for condition, message in rules:
        report.require(bool(condition), message)

    dockerfile = (root / "deploy/Dockerfile.go").read_text(encoding="utf-8")
    report.require("USER 10001:10001" in dockerfile, "runtime image must run as 10001:10001")
    report.require(
        not re.search(r"(?m)^\s*USER\s+root\s*$", dockerfile),
        "runtime image must not switch back to root",
    )
    for line in dockerfile.splitlines():
        report.require(
            not re.search(r"(?m)^\s*USER\s+(0|root)(\s|$)", line),
            f"non-root runtime USER violated: {line!r}",
        )

    workflows_dir = root / ".github/workflows"
    for workflow in sorted(workflows_dir.glob("*.yml")):
        body = workflow.read_text(encoding="utf-8")
        report.require(
            "publish-github.sh" not in body,
            f"{workflow.name} must not invoke publish-github.sh",
        )
        report.require(
            "continue-on-error" not in body,
            f"{workflow.name} must not mask failures with continue-on-error",
        )

    ci_path = workflows_dir / "ci.yml"
    ci = ci_path.read_text(encoding="utf-8")
    report.require(
        "git " + "push" not in ci
        and "gh " + "release" not in ci
        and "docker " + "push" not in ci,
        "CI must not publish/push",
    )
    report.require(
        not re.search(r"(?m)^\s*run:.*publish-github\.sh", ci),
        "CI must not invoke the release helper",
    )
    for path in REMOVED_NODE_PATHS:
        report.require(
            not (root / path).exists(),
            f"removed Node backend path unexpectedly present: {path}",
        )

    pins_in_ci: dict[str, str] = {}
    for match in PIN_ASSIGNMENT.finditer(ci):
        pins_in_ci[match.group(1)] = match.group(2)
    for key in REQUIRED_PINS:
        expected = basis["toolchain_pins"].get(key)
        actual = pins_in_ci.get(key)
        report.require(
            actual is not None and actual == expected,
            f"ci.yml pin {key}={actual!r} does not match public basis {expected!r}",
        )

    for command in REQUIRED_CI_COMMANDS:
        report.require(command in ci, f"ci.yml missing required public command: {command}")

    # Every repo path referenced by CI must exist in the public projection.
    files = set(inventory_files(root))
    projection = set(project_public_files(sorted(files), basis))
    for token in sorted(set(WORKFLOW_PATH_TOKEN.findall(ci))):
        normalized = token.rstrip(".")
        if _known(normalized, projection):
            continue
        if _known(normalized, files):
            report.require(
                False,
                f"ci.yml references internal-only path stripped from public snapshot: {normalized}",
            )
        else:
            report.require(
                False,
                f"ci.yml references path missing from public snapshot: {normalized}",
            )
    return version


def _internal_checks(root: Path, basis: dict, files: set[str], projection: set[str], report: Report) -> None:
    helper_path = root / "scripts/publish-github.sh"
    report.require(helper_path.is_file(), "internal scope requires scripts/publish-github.sh", layer="internal")
    script_text = helper_path.read_text(encoding="utf-8") if helper_path.is_file() else ""
    if script_text:
        for ok, message in publish_helper_checks(script_text, basis):
            report.require(ok, message, layer="internal")
    else:
        report.require(False, "publish helper missing from internal scope", layer="internal")

    summary_path = root / "docs/go-migration-exec/SUMMARY.md"
    report.require(
        summary_path.is_file(),
        "internal scope requires docs/go-migration-exec/SUMMARY.md",
        layer="internal",
    )
    summary = summary_path.read_text(encoding="utf-8") if summary_path.is_file() else ""
    for key, prefix in PIN_PREFIXES.items():
        needle = f"{prefix} {basis['toolchain_pins'].get(key)}"
        report.require(
            needle in summary,
            f"internal SUMMARY is missing public-basis pin {needle!r}",
            layer="internal",
        )

    projected_docs = sorted(p for p in projection if p.startswith("docs/"))
    report.require(
        projected_docs == sorted(basis["public_docs"]),
        "public projection docs set does not match public basis: "
        f"projected={projected_docs} basis={sorted(basis['public_docs'])}",
        layer="internal",
    )


def _public_checks(root: Path, basis: dict, files: set[str], projection: set[str], report: Report) -> None:
    stripped = sorted(
        rel
        for rel in files
        if rel in set(basis["stripped_exact"])
        or any(rel.startswith(prefix) for prefix in basis["stripped_prefixes"])
    )
    report.require(
        not stripped,
        "public snapshot contains stripped private files: " + ", ".join(stripped),
        layer="public",
    )
    docs_files = sorted(p for p in files if p.startswith("docs/"))
    report.require(
        docs_files == sorted(basis["public_docs"]),
        "public snapshot docs set is not exactly the public whitelist: "
        f"found={docs_files} expected={sorted(basis['public_docs'])}",
        layer="public",
    )
    report.require(
        sorted(projection) == sorted(files),
        "public snapshot contains files outside the public projection",
        layer="public",
    )
    report.require(
        not (root / "scripts/publish-github.sh").exists(),
        "public snapshot must not contain scripts/publish-github.sh",
        layer="public",
    )
    report.require(
        (root / "deploy/check_docs_gate.py").is_file(),
        "public snapshot is missing deploy/check_docs_gate.py",
        layer="public",
    )


def run_checks(root: str | Path, basis: dict | None = None, scope: str | None = None):
    root = Path(root)
    if basis is None:
        basis = load_basis(root)
    errors: list[str] = []
    shape_errors = validate_basis_shape(basis)
    for key in REQUIRED_PUBLIC_FILES_KEYS:
        rel = basis.get("public_files", {}).get(key)
        if not rel:
            shape_errors.append(f"basis public_files missing key {key!r}")
            continue
        if not (root / rel).is_file():
            shape_errors.append(f"public contract file missing: {rel}")
    if scope is None:
        scope = detect_scope(root, basis)
    report = Report()
    report.errors.extend(shape_errors)
    files = set(inventory_files(root))
    projection = set(project_public_files(sorted(files), basis))
    for key in REQUIRED_PUBLIC_FILES_KEYS:
        rel = basis.get("public_files", {}).get(key)
        if rel:
            report.require(rel in files, f"public basis helper missing from tree: {rel}")
            report.require(rel in projection, f"public basis helper stripped from public projection: {rel}")
    for rel in basis["public_root_docs"] + basis["public_docs"]:
        report.require(rel in files, f"public document missing from tree: {rel}")
        report.require(rel in projection, f"public document stripped from public projection: {rel}")

    version = _workflow_checks(root, basis, scope, report)
    if scope == "internal":
        _internal_checks(root, basis, files, projection, report)
    elif scope == "public":
        _public_checks(root, basis, files, projection, report)
    else:  # detect_scope never returns mixed, but fail closed if invariant changes
        report.require(False, f"unsupported scope: {scope}")
    stats = {
        "scope": scope,
        "root": str(root),
        "version": version,
        "candidate_files": len(files),
        "public_files": len(projection),
        "checks": report.checks,
        "checks_internal_only": report.checks_internal_only,
        "checks_public_equivalent": report.checks - report.checks_internal_only,
        "checks_public_specific": report.checks_public_specific,
        "errors": len(report.errors),
    }
    return report.errors, stats


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", default=str(Path(__file__).resolve().parent.parent))
    parser.add_argument("--json", action="store_true", help="emit machine-readable stats")
    args = parser.parse_args(argv)
    try:
        errors, stats = run_checks(Path(args.root))
    except (BasisError, ScopeError, RuntimeError, OSError, json.JSONDecodeError) as exc:
        print(f"CI PUBLIC CONTRACT ERROR: {exc}", file=sys.stderr)
        return 2
    for error in errors:
        print("FAIL", error)
    if args.json:
        print(json.dumps(stats, ensure_ascii=False, sort_keys=True))
    if errors:
        print(
            f"ci-public-contract: FAILED scope={stats['scope']} checks={stats['checks']} "
            f"errors={len(errors)}"
        )
        return 1
    if stats["scope"] == "internal":
        print(
            "ci-public-contract: OK scope=internal "
            f"checks={stats['checks']} (internal_only={stats['checks_internal_only']}, "
            f"public_equivalent={stats['checks_public_equivalent']}) "
            f"public_files={stats['public_files']} version={stats['version']}"
        )
        print(
            "  internal-only checks: publish helper whitelist/dry-run/strip/leak-gate/public-scan rules + "
            "SUMMARY pin parity; public equivalents: static workflow/Dockerfile/pin/path/projection checks"
        )
    else:
        print(
            "ci-public-contract: OK scope=public "
            f"checks={stats['checks']} (public_equivalent={stats['checks_public_equivalent']}; "
            f"internal_only=0 applicable because scripts/publish-github.sh is stripped) "
            f"public_files={stats['public_files']} version={stats['version']}"
        )
        print(
            "  public equivalent checks executed: public docs/root docs set+presence, stripped private files absent, "
            "static workflow/Dockerfile/pin checks, ci.yml public-only path references, helper presence"
        )
    return 0


if __name__ == "__main__":
    sys.exit(main())
