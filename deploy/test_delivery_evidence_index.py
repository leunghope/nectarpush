"""Unit tests for scripts/verify_delivery_evidence_index.py.

Run from the repository root:
    python3 -B -m unittest deploy.test_delivery_evidence_index
"""
from __future__ import annotations

import hashlib
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SCRIPT = ROOT / "scripts" / "verify_delivery_evidence_index.py"


def write(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8", newline="\n")


def make_repo(base: Path) -> Path:
    repo = base / "repo"
    write(repo / "scripts" / "tool.sh", "#!/usr/bin/env bash\nbash scripts/verify.sh --go\nexit 0\n")
    write(repo / "scripts" / "rc.txt", "0\n")
    write(repo / "docs" / "a.md", "# A\n\nBody text.\n")
    write(repo / "docs" / "sub" / "c.md", "# C\n")
    (repo / "deploy").mkdir(parents=True, exist_ok=True)
    return repo


def build_report(body: str, declarations=None, claims=None) -> str:
    parts = [body.rstrip() + "\n"]
    if declarations is not None:
        block = json.dumps({"declarations": declarations}, ensure_ascii=False, indent=2)
        parts.append(
            "<!-- evidence-missing:start -->\n```json\n" + block + "\n```\n<!-- evidence-missing:end -->\n"
        )
    if claims is not None:
        block = json.dumps({"claims": claims}, ensure_ascii=False, indent=2)
        parts.append(
            "<!-- evidence-claims:start -->\n```json\n" + block + "\n```\n<!-- evidence-claims:end -->\n"
        )
    return "\n".join(parts)


def run_validator(repo: Path, base: Path, report_text: str | None = None, bom: bool = False):
    report_path = base / "report.md"
    if report_text is not None:
        data = report_text.encode("utf-8")
        if bom:
            data = b"\xef\xbb\xbf" + data
        report_path.write_bytes(data)
    index_path = base / "index.json"
    proc = subprocess.run(
        [
            sys.executable,
            "-B",
            str(SCRIPT),
            str(report_path),
            "--repo-root",
            str(repo),
            "--out",
            str(index_path),
        ],
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
    )
    index = None
    if index_path.exists():
        index = json.loads(index_path.read_text(encoding="utf-8"))
    return proc, index


class DeliveryEvidenceIndexTests(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory(prefix="np-evidence-index-test-")
        self.base = Path(self._tmp.name)
        self.repo = make_repo(self.base)

    def tearDown(self):
        self._tmp.cleanup()

    def test_valid_report_builds_detailed_index_and_passes(self):
        a_sha = hashlib.sha256((self.repo / "docs" / "a.md").read_bytes()).hexdigest()
        tool_sha = hashlib.sha256((self.repo / "scripts" / "tool.sh").read_bytes()).hexdigest()
        body = (
            "# Test report\n\n"
            "正文引用 `scripts/tool.sh`、`docs/a.md`、`docs/sub/` 目录、通配 `docs/sub/*.md`。\n"
            "锚点忽略：`scripts/tool.sh:1` 与 `docs/a.md#L1`；"
            "URL 忽略：`https://example.com/scripts/fake.sh`。\n"
            "未执行证据：`docs/missing.md`、`deploy/absent-*.yml`。\n"
        )
        declarations = [
            {"path": "docs/missing.md", "status": "缺失", "reason": "该环境未提供该文件"},
            {"path": "deploy/absent-*.yml", "status": "未执行", "reason": "本轮未执行该步骤"},
        ]
        claims = [
            {"id": "tool-go", "target": "scripts/tool.sh", "check": "contains", "value": "--go"},
            {"id": "tool-no-install", "target": "scripts/tool.sh", "check": "not_contains", "value": "--install"},
            {"id": "tool-regex", "target": "scripts/tool.sh", "check": "regex", "value": r"verify\.sh --go"},
            {"id": "tool-regex-not", "target": "scripts/tool.sh", "check": "regex_not", "value": r"--install"},
            {"id": "rc", "target": "scripts/rc.txt", "check": "equals", "value": "0"},
            {"id": "a-utf8", "target": "docs/a.md", "check": "utf8_no_bom"},
            {"id": "a-exists", "target": "docs/a.md", "check": "exists"},
            {"id": "a-sha", "target": "docs/a.md", "check": "sha256", "value": a_sha},
        ]
        report = build_report(body, declarations, claims)
        proc, index = run_validator(self.repo, self.base, report)
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertEqual(index["result"], "PASS", index["errors"])
        self.assertTrue(index["report"]["utf8_no_bom"])
        self.assertEqual(index["report"]["sha256"], hashlib.sha256((self.base / "report.md").read_bytes()).hexdigest())
        summary = index["summary"]
        self.assertEqual(summary["unresolved_entries"], 0)
        self.assertEqual(summary["declared_missing_entries"], 2)
        self.assertEqual(summary["entries"], 7)
        self.assertEqual(summary["resolved_entries"], 5)
        self.assertEqual(summary["resolved_glob_entries"], 1)
        self.assertEqual(summary["resolved_directory_entries"], 1)
        self.assertEqual(summary["resolved_file_entries"], 4)
        self.assertEqual(summary["declarations"], 2)
        self.assertEqual(summary["claims_total"], 8)
        self.assertEqual(summary["claims_passed"], 8)
        by_citation = {entry["citation"]: entry for entry in index["entries"]}
        self.assertEqual(
            set(by_citation),
            {
                "scripts/tool.sh",
                "scripts/rc.txt",
                "docs/a.md",
                "docs/sub/",
                "docs/sub/*.md",
                "docs/missing.md",
                "deploy/absent-*.yml",
            },
        )
        self.assertNotIn("scripts/fake.sh", by_citation)
        self.assertNotIn("docs/a.md#L1", by_citation)
        tool = by_citation["scripts/tool.sh"]
        self.assertEqual(tool["status"], "resolved")
        self.assertEqual(tool["kind"], "repo_file")
        self.assertEqual(tool["matches"][0]["sha256"], tool_sha)
        self.assertEqual(tool["matches"][0]["size"], (self.repo / "scripts" / "tool.sh").stat().st_size)
        self.assertIn(3, tool["line_numbers"])
        subdir = by_citation["docs/sub/"]
        self.assertEqual(subdir["kind"], "repo_dir")
        self.assertEqual(subdir["matches"][0]["type"], "directory")
        self.assertEqual(subdir["matches"][0]["entries"], 1)
        glob_entry = by_citation["docs/sub/*.md"]
        self.assertEqual(glob_entry["kind"], "repo_glob")
        self.assertEqual(glob_entry["matches"][0]["path"], "docs/sub/c.md")
        self.assertEqual(glob_entry["matches"][0]["size"], 4)
        missing = by_citation["docs/missing.md"]
        self.assertEqual(missing["status"], "declared_missing")
        self.assertEqual(missing["declared_status"], "缺失")
        self.assertEqual(missing["reason"], "该环境未提供该文件")
        self.assertTrue(all(claim["passed"] for claim in index["claims"]))
        self.assertTrue(index["declarations"][0]["cited_in_report"])
        self.assertTrue(index["declarations"][1]["cited_in_report"])

    def test_unresolved_citation_fails(self):
        proc, index = run_validator(self.repo, self.base, build_report("证据：`docs/none.md`、`docs/none-*.md`\n"))
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(index["result"], "FAIL")
        self.assertEqual(index["summary"]["unresolved_entries"], 2)
        self.assertEqual(index["summary"]["resolved_entries"], 0)
        reasons = {entry["citation"]: entry["reason"] for entry in index["entries"]}
        self.assertEqual(reasons["docs/none.md"], "not_found")
        self.assertEqual(reasons["docs/none-*.md"], "glob_no_match")
        self.assertTrue(any("docs/none.md" in error for error in index["errors"]))

    def test_stale_missing_declaration_fails(self):
        report = build_report(
            "证据：`docs/a.md`\n",
            declarations=[{"path": "docs/a.md", "status": "缺失", "reason": "声称不存在但实际存在"}],
        )
        proc, index = run_validator(self.repo, self.base, report)
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(index["result"], "FAIL")
        self.assertTrue(any("stale missing declaration docs/a.md" in error for error in index["errors"]))
        self.assertEqual(index["summary"]["declarations"], 0)
        self.assertEqual(index["summary"]["unresolved_entries"], 0)
        self.assertEqual(index["summary"]["resolved_entries"], 1)

    def test_invalid_missing_declaration_fails(self):
        bad_status = build_report(
            "证据：`docs/missing.md`\n",
            declarations=[{"path": "docs/missing.md", "status": "已执行", "reason": "状态不在允许取值内"}],
        )
        proc, index = run_validator(self.repo, self.base, bad_status)
        self.assertEqual(proc.returncode, 1)
        self.assertTrue(any("status must be one of" in error for error in index["errors"]))
        bad_reason = build_report(
            "证据：`docs/missing.md`\n",
            declarations=[{"path": "docs/missing.md", "status": "缺失", "reason": "x"}],
        )
        proc, index = run_validator(self.repo, self.base, bad_reason)
        self.assertEqual(proc.returncode, 1)
        self.assertTrue(any("reason must explain" in error for error in index["errors"]))
        undeclared = build_report("证据：`docs/missing.md`\n")
        proc, index = run_validator(self.repo, self.base, undeclared)
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(index["summary"]["unresolved_entries"], 1)

    def test_disallowed_absolute_root_fails(self):
        proc, index = run_validator(self.repo, self.base, build_report("证据：`/tmp/np2-other/secret.log`\n"))
        self.assertEqual(proc.returncode, 1)
        entry = index["entries"][0]
        self.assertEqual(entry["status"], "unresolved")
        self.assertIn("disallowed_root", entry["reason"])

    def test_bom_report_fails(self):
        proc, index = run_validator(self.repo, self.base, build_report("证据：`docs/a.md`\n"), bom=True)
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(index["result"], "FAIL")
        self.assertFalse(index["report"]["utf8_no_bom"])
        self.assertTrue(any("BOM" in error for error in index["errors"]))

    def test_failed_claims_fail_verification(self):
        report = build_report(
            "证据：`scripts/tool.sh`、`docs/a.md`\n",
            claims=[
                {"id": "tool-go", "target": "scripts/tool.sh", "check": "contains", "value": "--go"},
                {"id": "bad-install", "target": "scripts/tool.sh", "check": "contains", "value": "--install"},
                {"id": "bad-sha", "target": "docs/a.md", "check": "sha256", "value": "0" * 64},
                {"id": "bad-rc", "target": "scripts/rc.txt", "check": "equals", "value": "1"},
                {"id": "missing-target", "target": "docs/none.md", "check": "exists"},
            ],
        )
        proc, index = run_validator(self.repo, self.base, report)
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(index["result"], "FAIL")
        failed = {claim["id"] for claim in index["claims"] if not claim["passed"]}
        self.assertEqual(failed, {"bad-install", "bad-sha", "bad-rc", "missing-target"})
        self.assertTrue(any("claim bad-install failed" in error for error in index["errors"]))
        self.assertEqual(index["summary"]["claims_total"], 5)
        self.assertEqual(index["summary"]["claims_passed"], 1)

    def test_utf8_no_bom_claim_catches_bom_file(self):
        bom_file = self.repo / "docs" / "bom.md"
        bom_file.write_bytes(b"\xef\xbb\xbf# BOM\n")
        report = build_report(
            "证据：`docs/bom.md`\n",
            claims=[{"id": "bom-utf8", "target": "docs/bom.md", "check": "utf8_no_bom"}],
        )
        proc, index = run_validator(self.repo, self.base, report)
        self.assertEqual(proc.returncode, 1)
        self.assertFalse(index["claims"][0]["passed"])
        self.assertIn("BOM=True", index["claims"][0]["detail"])

    def test_missing_report_exit_code_2(self):
        index_path = self.base / "index.json"
        proc = subprocess.run(
            [
                sys.executable,
                "-B",
                str(SCRIPT),
                str(self.base / "does-not-exist.md"),
                "--repo-root",
                str(self.repo),
                "--out",
                str(index_path),
            ],
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
        )
        self.assertEqual(proc.returncode, 2)
        self.assertIn("report not found", proc.stderr)

    def test_self_output_json_and_stdout_are_skipped(self):
        out_path = self.repo / "docs" / "report-evidence-index-self.json"
        report_text = build_report(
            "证据：`docs/a.md`、`docs/report-evidence-index-self.json`、"
            "`docs/report-evidence-index-self.stdout`\n"
        )
        report_path = self.base / "report.md"
        write(report_path, report_text)
        proc = subprocess.run(
            [
                sys.executable,
                "-B",
                str(SCRIPT),
                str(report_path),
                "--repo-root",
                str(self.repo),
                "--out",
                str(out_path),
            ],
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
        )
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertTrue(out_path.exists())
        index = json.loads(out_path.read_text(encoding="utf-8"))
        self.assertEqual(index["result"], "PASS", index["errors"])
        self.assertEqual(index["summary"]["entries"], 1)
        self.assertEqual(index["summary"]["self_output_entries"], 2)
        self.assertEqual(
            {item["citation"] for item in index["self_outputs"]},
            {
                "docs/report-evidence-index-self.json",
                "docs/report-evidence-index-self.stdout",
            },
        )
        self.assertFalse(out_path.with_suffix(".stdout").exists())


if __name__ == "__main__":
    unittest.main()
