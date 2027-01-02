#!/usr/bin/env python3
"""Release 文案提取的离线测试。"""

import importlib.util
import io
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest import mock


ROOT = Path(__file__).resolve().parent.parent
SPEC = importlib.util.spec_from_file_location(
    "release_notes", ROOT / "scripts" / "release_notes.py"
)
release_notes = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(release_notes)


class ReleaseNotesTests(unittest.TestCase):
    def test_candidate_body_is_preserved(self):
        body = "\n候选状态。\n\n### 验证\n\n- 待完成\n\n"
        changelog = "# 更新日志\n\n## 0.5.0（候选）\n" + body + "## [0.4.0] - 2026-01-01\n旧内容\n"
        self.assertEqual(release_notes.extract_notes(changelog, "0.5.0"), body)

    def test_formal_release_and_exact_version(self):
        changelog = "## [1.2.30] - 2026-01-01\n其他\n## [1.2.3] - 2026-01-01\n正文\n"
        self.assertEqual(release_notes.extract_notes(changelog, "1.2.3"), "正文\n")

    def test_fenced_headings_are_content(self):
        body = "\n```markdown\n## 0.5.0（候选）\n## 其他\n```\n正文\n"
        changelog = "## 0.5.0（候选）\n" + body + "## 0.4.0\n旧内容\n"
        self.assertEqual(release_notes.extract_notes(changelog, "0.5.0"), body)

    def test_missing_duplicate_and_empty_sections_are_rejected(self):
        cases = (
            "## 0.4.0\n正文\n",
            "## 0.5.0（候选）\n甲\n## [0.5.0] - 2027-01-01\n乙\n",
            "## 0.5.0（候选）\n \n## 0.4.0\n正文\n",
        )
        for changelog in cases:
            with self.subTest(changelog=changelog):
                with self.assertRaises(release_notes.ReleaseNotesError):
                    release_notes.extract_notes(changelog, "0.5.0")

    def test_published_050_notes_are_recognized(self):
        with (ROOT / "CHANGELOG.md").open(encoding="utf-8", newline="") as source:
            body = release_notes.extract_notes(source.read(), "0.5.0")
        self.assertIn("https://github.com/leunghope/nectarpush/releases/tag/v0.5.0", body)
        self.assertIn("ghcr.io/leunghope/nectarpush:0.5.0", body)
        self.assertNotIn("候选", body)
        self.assertNotIn("## [0.3.0]", body)

    def test_cli_outputs_body_and_redacts_invalid_input(self):
        stdout = io.StringIO()
        stderr = io.StringIO()
        with mock.patch.object(release_notes, "CHANGELOG") as changelog:
            changelog.open.return_value.__enter__.return_value = io.StringIO("## 1.2.3\n内容\n")
            with redirect_stdout(stdout), redirect_stderr(stderr):
                result = release_notes.main(["1.2.3"])
        self.assertEqual(result, 0)
        self.assertEqual(stdout.getvalue(), "内容\n")
        self.assertEqual(stderr.getvalue(), "")

        stdout = io.StringIO()
        stderr = io.StringIO()
        with redirect_stdout(stdout), redirect_stderr(stderr):
            result = release_notes.main(["secret-value"])
        self.assertEqual(result, 2)
        self.assertEqual(stdout.getvalue(), "")
        self.assertNotIn("secret-value", stderr.getvalue())

    def test_read_error_is_redacted(self):
        stderr = io.StringIO()
        with mock.patch.object(release_notes, "CHANGELOG") as changelog:
            changelog.open.side_effect = OSError("secret-path")
            with redirect_stderr(stderr):
                result = release_notes.main(["0.5.0"])
        self.assertEqual(result, 1)
        self.assertNotIn("secret-path", stderr.getvalue())


if __name__ == "__main__":
    unittest.main()
