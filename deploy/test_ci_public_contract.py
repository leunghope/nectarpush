#!/usr/bin/env python3
"""Negative regression tests for the public CI contract and snapshot checks.

These tests build isolated repository fixtures from the current public
projection, then inject violations (missing public basis/helpers, forbidden
internal references, stripped/private files, publish-rule drift,
continue-on-error, workflow internal-path references, missing internal
SUMMARY) and prove that the contract checks fail closed.

The internal-scope fixtures use a synthetic, public-contract-derived publish
helper and SUMMARY placeholder so the tests run identically in the full
internal checkout and in the stripped public snapshot (no private content is
copied into this file).
"""

from __future__ import annotations

import shutil
import tempfile
import unittest
from pathlib import Path

from check_ci_public_contract import run_checks, validate_publish_helper
from check_public_docs import inventory_files, project_public_files, public_docs_dependencies
from ci_scope import BasisError, ScopeError, detect_scope, load_basis
from test_public_snapshot import SnapshotError, derive_publish_rules, plan_snapshot

REPO_ROOT = Path(__file__).resolve().parent.parent

HELPER_DOCS_KEEP_RE = r"^docs/(API\.md|DATABASE\.md|openapi\.yaml|DEPLOYMENT\.md|api-examples/)"

SYNTHETIC_PUBLISH_HELPER = """#!/usr/bin/env bash
set -euo pipefail
DOCS_KEEP_RE='__DOCS_KEEP_RE__'
DRY_RUN=0
case "${1:-}" in
  --dry-run) DRY_RUN=1 ;;
esac
while IFS= read -r -d '' f; do
  if [[ ! "$f" =~ $DOCS_KEEP_RE ]]; then
    rm -- "$f"
  fi
done < <(git ls-files -z docs)
rm -- scripts/publish-github.sh
rm -- deploy/test_publish_candidate.py
while IFS= read -r -d '' f; do
  case "$f" in
    PROJECT_INDEX.md|AGENTS.md|AGENTS.md.bak-*) rm -f -- "$f" ;;
  esac
done < <(git ls-files -z)
find docs -type f | grep -vE "$DOCS_KEEP_RE" || true
bash scripts/check-public-docs.sh --root "$PWD"
python3 -B scripts/public_docs_scan.py --root "$PWD"
git add -A
"""

SYNTHETIC_SUMMARY = """# Synthetic internal summary fixture

- sqlc v1.31.1
- oapi-codegen v2.9.0
- golangci-lint v2.15.0
"""


def _copy_public_projection(dest: Path, basis: dict) -> None:
    source_files = inventory_files(REPO_ROOT)
    for rel in project_public_files(source_files, basis):
        source = REPO_ROOT / rel
        if source.is_symlink() or not source.is_file():
            raise RuntimeError(f"missing public fixture source: {rel}")
        target = dest / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(source, target)


def make_fixture(parent: Path, *, internal: bool = False) -> Path:
    """Create a temporary repo fixture from the public projection only."""
    basis = load_basis(REPO_ROOT)
    dest = parent / ("internal-fixture" if internal else "public-fixture")
    dest.mkdir(parents=True)
    _copy_public_projection(dest, basis)
    if internal:
        (dest / "scripts/publish-github.sh").write_text(
            SYNTHETIC_PUBLISH_HELPER.replace("__DOCS_KEEP_RE__", HELPER_DOCS_KEEP_RE),
            encoding="utf-8",
        )
        (dest / "docs/go-migration-exec").mkdir(parents=True, exist_ok=True)
        (dest / "docs/go-migration-exec/SUMMARY.md").write_text(SYNTHETIC_SUMMARY, encoding="utf-8")
        (dest / "docs/INTERNAL.md").write_text("# Internal fixture doc\n", encoding="utf-8")
        (dest / "PROJECT_INDEX.md").write_text("# Internal routing fixture\n", encoding="utf-8")
        (dest / "AGENTS.md").write_text("# Private rules fixture\n", encoding="utf-8")
    return dest


def _append_to(path: Path, text: str) -> None:
    path.write_text(path.read_text(encoding="utf-8") + text, encoding="utf-8")


class PublicContractFixtureTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="np-contract-test-")
        self.addCleanup(self._tmp.cleanup)
        self.tmp = Path(self._tmp.name)
        self.basis = load_basis(REPO_ROOT)

    def test_public_fixture_passes_contract_checks(self) -> None:
        root = make_fixture(self.tmp)
        self.assertEqual(detect_scope(root, self.basis), "public")
        errors, stats = run_checks(root, self.basis, "public")
        self.assertEqual(errors, [])
        self.assertEqual(stats["scope"], "public")
        self.assertGreater(stats["checks_public_equivalent"], 0)
        self.assertEqual(stats["checks_internal_only"], 0)

    def test_internal_fixture_passes_contract_checks(self) -> None:
        root = make_fixture(self.tmp, internal=True)
        self.assertEqual(detect_scope(root, self.basis), "internal")
        errors, stats = run_checks(root, self.basis, "internal")
        self.assertEqual(errors, [])
        self.assertEqual(stats["scope"], "internal")
        self.assertGreater(stats["checks_internal_only"], 0)
        self.assertGreater(stats["checks_public_equivalent"], 0)

    def test_public_fixture_passes_docs_contract(self) -> None:
        root = make_fixture(self.tmp)
        errors, stats, _, _ = public_docs_dependencies(root, self.basis, "public")
        self.assertEqual(errors, [])
        self.assertEqual(stats["scope"], "public")

    def test_missing_public_basis_fails_closed(self) -> None:
        root = make_fixture(self.tmp)
        (root / "deploy/ci_public_contract.json").unlink()
        with self.assertRaises(BasisError):
            run_checks(root)
        with self.assertRaises(BasisError):
            detect_scope(root)

    def test_missing_public_contract_helper_fails(self) -> None:
        root = make_fixture(self.tmp)
        (root / "deploy/check_docs_gate.py").unlink()
        errors, _ = run_checks(root, self.basis, "public")
        self.assertTrue(
            any("public contract file missing: deploy/check_docs_gate.py" in error for error in errors),
            errors,
        )

    def test_missing_public_document_fails(self) -> None:
        root = make_fixture(self.tmp)
        (root / "docs/API.md").unlink()
        errors, _ = run_checks(root, self.basis, "public")
        self.assertTrue(any("public document missing from tree: docs/API.md" in e for e in errors), errors)
        docs_errors, _, _, _ = public_docs_dependencies(root, self.basis, "public")
        self.assertTrue(any("missing public document: docs/API.md" in e for e in docs_errors), docs_errors)

    def test_public_snapshot_rejects_private_files(self) -> None:
        root = make_fixture(self.tmp)
        (root / "PROJECT_INDEX.md").write_text("# private routing\n", encoding="utf-8")
        with self.assertRaises(ScopeError):
            detect_scope(root, self.basis)
        with self.assertRaises(ScopeError):
            run_checks(root, self.basis)

    def test_public_snapshot_rejects_non_whitelisted_doc(self) -> None:
        root = make_fixture(self.tmp)
        (root / "docs/INTERNAL.md").write_text("# internal doc\n", encoding="utf-8")
        with self.assertRaises(ScopeError):
            detect_scope(root, self.basis)
        docs_errors, _, _, _ = public_docs_dependencies(root, self.basis, "public")
        self.assertTrue(
            any("non-whitelisted docs" in error for error in docs_errors), docs_errors
        )

    def test_public_docs_reject_internal_and_missing_references(self) -> None:
        root = make_fixture(self.tmp)
        (root / "CONTRIBUTING.md").write_text(
            (root / "CONTRIBUTING.md").read_text(encoding="utf-8")
            + "\nSee [internal](docs/INTERNAL.md) and [gone](docs/NO_SUCH.md).\n",
            encoding="utf-8",
        )
        # Without the internal file this is a missing docs path.
        errors, _, _, _ = public_docs_dependencies(root, self.basis, "public")
        self.assertTrue(any("references missing docs path: docs/INTERNAL.md" in e for e in errors), errors)
        # With an internal-only file present but filtered, the contract must call
        # out the internal-only reference explicitly.
        (root / "docs/INTERNAL.md").write_text("# internal doc\n", encoding="utf-8")
        errors, _, _, _ = public_docs_dependencies(root, self.basis, "public")
        self.assertTrue(
            any("references internal-only docs path not in public snapshot: docs/INTERNAL.md" in e for e in errors),
            errors,
        )

    def test_continue_on_error_is_rejected(self) -> None:
        root = make_fixture(self.tmp)
        ci_path = root / ".github/workflows/ci.yml"
        text = ci_path.read_text(encoding="utf-8")
        self.assertNotIn("continue-on-error", text)
        ci_path.write_text(
            text.replace(
                "      - name: Publish and workflow static contract checks\n",
                "      - name: Publish and workflow static contract checks\n        continue-on-error: true\n",
                1,
            ),
            encoding="utf-8",
        )
        errors, _ = run_checks(root, self.basis, "public")
        self.assertTrue(any("continue-on-error" in error for error in errors), errors)

    def test_ci_workflow_internal_path_reference_is_rejected(self) -> None:
        root = make_fixture(self.tmp)
        ci_path = root / ".github/workflows/ci.yml"
        _append_to(
            ci_path,
            "\n      - name: internal reference fixture\n"
            "        run: test -f docs/go-migration-exec/SUMMARY.md\n",
        )
        errors, _ = run_checks(root, self.basis, "public")
        self.assertTrue(
            any("docs/go-migration-exec/SUMMARY.md" in e and "missing from public snapshot" in e for e in errors),
            errors,
        )

    def test_ci_workflow_publish_helper_reference_is_rejected(self) -> None:
        root = make_fixture(self.tmp)
        ci_path = root / ".github/workflows/ci.yml"
        _append_to(
            ci_path,
            "\n      - name: publish helper fixture\n"
            "        run: bash scripts/publish-github.sh --dry-run\n",
        )
        errors, _ = run_checks(root, self.basis, "public")
        self.assertTrue(any("publish-github.sh" in e for e in errors), errors)

    def test_publish_helper_rule_drift_is_rejected(self) -> None:
        helper = SYNTHETIC_PUBLISH_HELPER.replace("__DOCS_KEEP_RE__", HELPER_DOCS_KEEP_RE)
        self.assertEqual(validate_publish_helper(helper, self.basis), [])
        # A different docs whitelist regex must be caught.
        drifted = helper.replace(HELPER_DOCS_KEEP_RE, r"^docs/(API\.md)$")
        errors = validate_publish_helper(drifted, self.basis)
        self.assertTrue(any("DOCS_KEEP_RE does not match public basis" in e for e in errors), errors)
        # A removed stripping step must be caught.
        missing_strip = helper.replace("rm -- scripts/publish-github.sh", "true")
        errors = validate_publish_helper(missing_strip, self.basis)
        self.assertTrue(any("scripts/publish-github.sh" in e for e in errors), errors)

    def test_snapshot_whitelist_parser_matches_basis(self) -> None:
        helper = SYNTHETIC_PUBLISH_HELPER.replace("__DOCS_KEEP_RE__", HELPER_DOCS_KEEP_RE)
        rules = derive_publish_rules(helper)
        self.assertEqual(rules["docs_keep_regex"], self.basis["docs_keep_regex"])
        self.assertEqual(rules["stripped_exact"], sorted(self.basis["stripped_exact"]))
        self.assertEqual(rules["stripped_prefixes"], sorted(self.basis["stripped_prefixes"]))
        root = make_fixture(self.tmp, internal=True)
        errors, _, expected, source, _ = plan_snapshot(root, self.basis, "internal")
        self.assertEqual(errors, [])
        self.assertEqual(source, "scripts/publish-github.sh")
        self.assertIn("scripts/publish-github.sh", set(inventory_files(root)) - set(expected))
        with self.assertRaises(SnapshotError):
            derive_publish_rules(helper.replace("rm -- scripts/publish-github.sh", "true"))

    def test_snapshot_plan_catches_missing_helper_and_whitelist_drift(self) -> None:
        root = make_fixture(self.tmp)
        (root / "deploy/test_public_snapshot.py").unlink()
        errors, _, _, _, _ = plan_snapshot(root, self.basis, "public")
        self.assertTrue(
            any("deploy/test_public_snapshot.py" in error for error in errors), errors
        )
        internal_root = make_fixture(self.tmp, internal=True)
        helper_path = internal_root / "scripts/publish-github.sh"
        helper_path.write_text(
            helper_path.read_text(encoding="utf-8").replace(HELPER_DOCS_KEEP_RE, r"^docs/(API\.md)$"),
            encoding="utf-8",
        )
        errors, _, _, _, _ = plan_snapshot(internal_root, self.basis, "internal")
        self.assertTrue(any("DOCS_KEEP_RE differs from public basis" in error for error in errors), errors)

    def test_internal_scope_requires_internal_summary_and_helper(self) -> None:
        root = make_fixture(self.tmp, internal=True)
        summary = root / "docs/go-migration-exec/SUMMARY.md"
        summary.unlink()
        errors, stats = run_checks(root, self.basis, "internal")
        self.assertEqual(stats["scope"], "internal")
        self.assertTrue(
            any("docs/go-migration-exec/SUMMARY.md" in error for error in errors), errors
        )
        helper = root / "scripts/publish-github.sh"
        helper.unlink()
        with self.assertRaises(ScopeError):
            run_checks(root, self.basis)

    def test_missing_required_ci_command_is_rejected(self) -> None:
        root = make_fixture(self.tmp)
        ci_path = root / ".github/workflows/ci.yml"
        text = ci_path.read_text(encoding="utf-8")
        ci_path.write_text(
            text.replace(
                "        run: python3 -B deploy/test_ci_workflow.py --audit\n",
                "        run: python3 -B deploy/test_ci_workflow.py\n",
            ),
            encoding="utf-8",
        )
        errors, _ = run_checks(root, self.basis, "public")
        self.assertTrue(
            any("ci.yml missing required public command: python3 -B deploy/test_ci_workflow.py --audit" in e for e in errors),
            errors,
        )


if __name__ == "__main__":
    unittest.main(verbosity=2)
