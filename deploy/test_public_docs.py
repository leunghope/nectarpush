"""Tests for the public publish-scope sanitization scanner.

The scanner mirrors the publish filter (docs whitelist and explicit removals)
and must never print matched line contents.  Sensitive fixtures are assembled
at runtime so this public test file itself stays clean.
"""
from __future__ import annotations

import importlib.util
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

DEPLOY = Path(__file__).resolve().parent
REPO = DEPLOY.parent
WRAPPER = REPO / "scripts" / "check-public-docs.sh"
SCANNER_PATH = REPO / "scripts" / "public_docs_scan.py"

_spec = importlib.util.spec_from_file_location("public_docs_scan", SCANNER_PATH)
assert _spec and _spec.loader
scanner = importlib.util.module_from_spec(_spec)
sys.modules[_spec.name] = scanner
_spec.loader.exec_module(scanner)


def sample_production_path() -> str:
    return "/srv/" + "shop-prod" + "/config/" + "prod" + ".env"


def sample_production_env() -> str:
    return "prod" + ".env"


class PublicDocsScanTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name)
        subprocess.run(["git", "init", "-q", str(self.root)], check=True)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def write(self, relpath: str, content: str | bytes) -> Path:
        path = self.root / relpath
        path.parent.mkdir(parents=True, exist_ok=True)
        if isinstance(content, bytes):
            path.write_bytes(content)
        else:
            path.write_text(content, encoding="utf-8")
        return path

    def run_cli(self, *extra: str, root: Path | None = None) -> subprocess.CompletedProcess[str]:
        args = ["bash", str(WRAPPER), "--root", str(root or self.root), *extra]
        return subprocess.run(args, cwd=REPO, capture_output=True, text=True)

    def findings(self) -> list[scanner.Finding]:
        _, findings = scanner.scan_repository(self.root)
        return findings

    def test_public_filter_matches_publish_whitelist_and_removals(self) -> None:
        paths = [
            "README.md",
            "docs/API.md",
            "docs/DATABASE.md",
            "docs/openapi.yaml",
            "docs/DEPLOYMENT.md",
            "docs/api-examples/login.json",
            "docs/qa-evidence/go-migration/round2-final-verification.md",
            "docs/go-migration-exec/EXECUTION-PLAN.md",
            "scripts/publish-github.sh",
            "scripts/verify.sh",
            "PROJECT_INDEX.md",
            "AGENTS.md",
            "AGENTS.md.bak-2026",
        ]
        self.assertEqual(
            scanner.selected_public_paths(paths),
            [
                "README.md",
                "docs/API.md",
                "docs/DATABASE.md",
                "docs/openapi.yaml",
                "docs/DEPLOYMENT.md",
                "docs/api-examples/login.json",
                "scripts/verify.sh",
            ],
        )

    def test_real_repository_public_scope_is_clean(self) -> None:
        proc = self.run_cli(root=REPO)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertIn("public scan: hits=0 result=PASS", proc.stdout)
        self.assertRegex(proc.stdout, r"public files scanned: \d+")

    def test_clean_fixture_passes_cli(self) -> None:
        self.write("README.md", "# Demo\n\nNo sensitive data here.\n")
        self.write("docs/api-examples/example.json", '{"ok": true}\n')
        proc = self.run_cli()
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertIn("public files scanned: 2", proc.stdout)
        self.assertIn("public scan: hits=0 result=PASS", proc.stdout)

    def test_production_path_and_env_flagged_without_echoing_content(self) -> None:
        prod_path = sample_production_path()
        self.write("docs/DEPLOYMENT.md", f"Deploy with {prod_path} after approval.\n")
        findings = self.findings()
        self.assertEqual(
            {(f.path, f.line, f.rule) for f in findings},
            {
                ("docs/DEPLOYMENT.md", 1, "production-path"),
                ("docs/DEPLOYMENT.md", 1, "production-env-file"),
            },
        )
        proc = self.run_cli()
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("docs/DEPLOYMENT.md:1: [production-path]", proc.stdout)
        self.assertIn("docs/DEPLOYMENT.md:1: [production-env-file]", proc.stdout)
        self.assertNotIn(prod_path, proc.stdout)
        self.assertNotIn("Deploy with", proc.stdout)

    def test_bare_production_env_reference_is_flagged(self) -> None:
        env_name = sample_production_env()
        self.write("docs/DATABASE.md", f"Never publish the {env_name} example.\n")
        self.assertEqual(
            {(f.path, f.rule) for f in self.findings()},
            {("docs/DATABASE.md", "production-env-file")},
        )

    def test_personal_home_path_is_flagged(self) -> None:
        home_path = "/Users/" + "fixture-user" + "/notes.txt"
        self.write("README.md", f"Maintainer notes live at {home_path}.\n")
        self.assertIn(
            ("README.md", "personal-home-path"),
            {(f.path, f.rule) for f in self.findings()},
        )

    def test_secret_patterns_are_flagged(self) -> None:
        secrets = {
            "private-key": "-----BEGIN " + "PRIVATE KEY-----\nnot-real\n",
            "github-token": "ghp" + "_" + "A" * 36 + "\n",
            "api-key": "sk" + "-" + "B" * 24 + "\n",
            "aws-access-key": "AKIA" + "C" * 16 + "\n",
            "telegram-bot-token": "123456789" + ":" + "D" * 35 + "\n",
            "slack-token": "xoxb" + "-" + "E" * 12 + "\n",
        }
        for rule, content in secrets.items():
            with self.subTest(rule=rule):
                self.write(f"deploy/{rule}.txt", content)
                found = {f.rule for f in self.findings()}
                self.assertIn(rule, found)
                (self.root / "deploy" / f"{rule}.txt").unlink()

    def test_private_ip_only_checked_in_documentation(self) -> None:
        private_ip = "10." + "20.30.40"
        self.write("apps/example_test.go", f'addr := "{private_ip}"\n')
        self.assertEqual(self.findings(), [])
        self.write("README.md", f"Internal address {private_ip} should not be public.\n")
        self.assertIn(
            ("README.md", "private-ip"),
            {(f.path, f.rule) for f in self.findings()},
        )

    def test_internal_docs_and_excluded_files_are_not_scanned(self) -> None:
        prod_path = sample_production_path()
        sensitive = f"secret={prod_path}\n"
        self.write("docs/qa-evidence/notes.md", sensitive)
        self.write("docs/go-migration-exec/PLAN.md", sensitive)
        self.write("scripts/publish-github.sh", sensitive)
        self.write("PROJECT_INDEX.md", sensitive)
        self.write("AGENTS.md", sensitive)
        self.write("AGENTS.md.bak-1", sensitive)
        self.write("docs/API.md", "# Public API\n")
        files, findings = scanner.scan_repository(self.root)
        self.assertEqual(files, ["docs/API.md"])
        self.assertEqual(findings, [])

    def test_binary_and_missing_files_are_skipped(self) -> None:
        private_key = "-----BEGIN " + "PRIVATE KEY-----"
        self.write("assets/logo.bin", b"\x00\x01" + private_key.encode() + b"\x00")
        self.write("scripts/deleted.sh", "echo removed\n")
        subprocess.run(["git", "-C", str(self.root), "add", "-f", "scripts/deleted.sh"], check=True)
        (self.root / "scripts/deleted.sh").unlink()
        files, findings = scanner.scan_repository(self.root)
        self.assertIn("scripts/deleted.sh", files)
        self.assertEqual(findings, [])

    def test_json_output_reports_only_locations(self) -> None:
        prod_path = sample_production_path()
        self.write("docs/API.md", f"example {prod_path}\n")
        proc = self.run_cli("--json")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        payload = json.loads(proc.stdout)
        self.assertEqual(payload["hits"], len(payload["findings"]))
        self.assertEqual(payload["public_files"], 1)
        self.assertTrue(all(f.startswith("docs/API.md:1: [") for f in payload["findings"]))
        self.assertNotIn(prod_path, proc.stdout)

    def test_json_reports_distinct_scan_accounting(self) -> None:
        self.write("README.md", "# Demo\n")
        self.write("docs/API.md", "# API\n")
        self.write("assets/logo.bin", b"\x00\x01binary")
        self.write("docs/DEPLOYMENT.md", "removed\n")
        self.write("scripts/deleted.sh", "echo removed\n")
        subprocess.run(
            [
                "git",
                "-C",
                str(self.root),
                "add",
                "-f",
                "docs/DEPLOYMENT.md",
                "scripts/deleted.sh",
            ],
            check=True,
        )
        (self.root / "docs/DEPLOYMENT.md").unlink()
        (self.root / "scripts/deleted.sh").unlink()

        proc = self.run_cli("--json", "--list-files")
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        payload = json.loads(proc.stdout)

        self.assertEqual(payload["candidate_paths"], 5)
        self.assertEqual(payload["deleted_paths"], 2)
        self.assertEqual(payload["existing_files"], 3)
        self.assertEqual(payload["text_scanned"], 2)
        self.assertEqual(payload["public_files"], 3)
        self.assertEqual(
            payload["skipped"],
            {"deleted": 2, "missing": 0, "symlink": 0, "binary": 1, "non_file": 0},
        )
        self.assertEqual(payload["skipped_total"], 3)
        self.assertEqual(
            payload["files"], ["README.md", "docs/API.md"]
        )
        self.assertEqual(
            payload["paths"]["candidates"],
            [
                "README.md",
                "assets/logo.bin",
                "docs/API.md",
                "docs/DEPLOYMENT.md",
                "scripts/deleted.sh",
            ],
        )
        self.assertEqual(
            payload["paths"]["deleted"],
            ["docs/DEPLOYMENT.md", "scripts/deleted.sh"],
        )
        self.assertEqual(
            payload["paths"]["existing"],
            ["README.md", "assets/logo.bin", "docs/API.md"],
        )
        self.assertEqual(payload["paths"]["text_scanned"], ["README.md", "docs/API.md"])
        self.assertEqual(payload["hits"], 0)
        self.assertEqual(
            payload["candidate_paths"],
            payload["text_scanned"] + payload["skipped_total"],
        )
        self.assertEqual(
            payload["candidate_paths"],
            payload["existing_files"]
            + payload["skipped_total"]
            - payload["skipped"]["binary"],
        )

    def test_skip_reasons_cover_deleted_missing_symlink_binary_non_file(self) -> None:
        self.write("notes.md", "ok\n")
        self.write("assets/image.bin", b"\x00\x01")
        self.write("dir-candidate/inner.md", "inner\n")
        (self.root / "links").mkdir()
        (self.root / "links" / "current").symlink_to("../notes.md")
        candidates = [
            "notes.md",
            "assets/image.bin",
            "links/current",
            "dir-candidate",
            "ghost.md",
            "absent-untracked.md",
        ]
        report = scanner.scan_candidates(self.root, candidates, {"ghost.md"})
        self.assertEqual(report.existing, ["notes.md", "assets/image.bin"])
        self.assertEqual(report.text_scanned, ["notes.md"])
        self.assertEqual(
            report.skipped,
            {
                "deleted": ["ghost.md"],
                "missing": ["absent-untracked.md"],
                "symlink": ["links/current"],
                "binary": ["assets/image.bin"],
                "non_file": ["dir-candidate"],
            },
        )
        self.assertEqual(report.findings, [])
        self.assertEqual(
            report.counts(),
            {
                "candidate_paths": 6,
                "deleted_paths": 1,
                "existing_files": 2,
                "text_scanned": 1,
                "skipped_total": 5,
            },
        )

    def test_human_output_reports_distinct_accounting(self) -> None:
        self.write("README.md", "# Demo\n")
        self.write("assets/logo.bin", b"\x00x")
        self.write("scripts/deleted.sh", "echo removed\n")
        subprocess.run(
            ["git", "-C", str(self.root), "add", "-f", "scripts/deleted.sh"],
            check=True,
        )
        (self.root / "scripts/deleted.sh").unlink()
        proc = self.run_cli()
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        for line in [
            "public candidate paths: 3",
            "public deleted paths: 1",
            "public existing files: 2",
            "public text files scanned: 1",
            "public skipped: deleted=1 missing=0 symlink=0 binary=1 non_file=0",
            "public files scanned: 1",
            "public scan: hits=0 result=PASS",
        ]:
            with self.subTest(line=line):
                self.assertIn(line, proc.stdout)

    def test_real_repository_accounting_is_consistent(self) -> None:
        proc = subprocess.run(
            ["python3", "-B", str(SCANNER_PATH), "--root", str(REPO), "--json"],
            cwd=REPO,
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        payload = json.loads(proc.stdout)
        self.assertEqual(payload["hits"], 0)
        self.assertEqual(
            payload["candidate_paths"],
            payload["text_scanned"] + payload["skipped_total"],
        )
        self.assertEqual(
            payload["existing_files"],
            payload["text_scanned"] + payload["skipped"]["binary"],
        )
        self.assertEqual(
            payload["candidate_paths"],
            payload["existing_files"]
            + sum(
                count
                for reason, count in payload["skipped"].items()
                if reason != "binary"
            ),
        )
        self.assertEqual(payload["deleted_paths"], payload["skipped"]["deleted"])
        self.assertEqual(payload["public_files"], payload["existing_files"])
        self.assertEqual(
            sum(payload["skipped"].values()), payload["skipped_total"]
        )
        self.assertEqual(
            payload["candidate_paths"], len(payload["paths"]["candidates"])
        )

    def test_wrapper_is_shell_syntax_clean(self) -> None:
        proc = subprocess.run(["bash", "-n", str(WRAPPER)], capture_output=True, text=True)
        self.assertEqual(proc.returncode, 0, proc.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
