#!/usr/bin/env python3
"""发布资格判断的离线测试，所有输入均为合成数据。"""

import copy
import io
import json
import unittest
from unittest.mock import mock_open, patch

import release_gate


JOB_NAMES = [
    "Pinned Go tools (sqlc/oapi-codegen/golangci-lint)",
    "Unified verification (default, clean rebuilds + SQLite E2E)",
    "Go compatibility gate (--go)",
    "Go compatibility gate (--go-only)",
    "Explicit matrix, parity, restore/docs and publish static checks",
    "Real browser E2E (SQLite, fresh build)",
    "Real browser E2E (MySQL 8.4.2, fresh build, fresh DB)",
    "Real browser E2E (PostgreSQL 17.12, fresh build, fresh DB)",
    "Real MySQL/PostgreSQL/TLS matrix (fresh databases, unified verify.sh)",
    "Docker Compose contract checks",
    "Go image (amd64, non-root, volume)",
    "Go image (arm64, non-root, volume)",
]


def fixture():
    sha = "a" * 40
    return {
        "tag": "v2.3.4",
        "package_version": "2.3.4",
        "sha": sha,
        "run": {
            "id": 123, "path": ".github/workflows/ci.yml", "event": "push",
            "run_attempt": 1,
            "head_sha": sha, "status": "completed", "conclusion": "success",
        },
        "jobs": {
            "complete": True, "total_count": len(JOB_NAMES),
            "jobs": [
                {"name": name, "run_id": 123, "run_attempt": 1, "status": "completed",
                 "conclusion": "success"}
                for name in JOB_NAMES
            ],
        },
        "tags": {"complete": True, "total_count": 2,
                 "items": [{"name": "v2.3.3"},
                           {"name": "v2.3.4", "canonical_sha": sha,
                            "object_type": "commit"}]},
        "releases": {
            "complete": True, "total_count": 1,
            "items": [{"tag_name": "v2.3.3", "draft": False,
                       "prerelease": False}],
        },
        "image": {"version_tag_exists": False, "latest_exists": True,
                  "latest_version": "2.3.3"},
    }


class ReleaseGateTests(unittest.TestCase):
    def setUp(self):
        self.data = fixture()

    def assert_rejected(self, reason):
        self.assertEqual(release_gate.evaluate(self.data),
                         {"eligible": False, "reason": reason})

    def test_valid_and_pure(self):
        original = copy.deepcopy(self.data)
        self.assertEqual(release_gate.evaluate(self.data),
                         {"eligible": True, "reason": "eligible"})
        self.assertEqual(self.data, original)

    def test_pre_tag_check_is_disjoint_from_publication(self):
        self.assertEqual(release_gate.check_candidate(self.data),
                         {"ready_for_tag": False, "reason": "version_conflict"})
        self.data["tags"]["items"].pop()
        self.data["tags"]["total_count"] -= 1
        self.assertEqual(release_gate.check_candidate(self.data),
                         {"ready_for_tag": True, "reason": "ready_for_tag"})
        self.assert_rejected("invalid_target_tag")
        for field, key, value in (("image", "version_tag_exists", True), ("image", "latest_version", "3.0.0"),
                                  ("jobs", "complete", False), ("run", "conclusion", "cancelled"),
                                  ("tags", "total_count", 3), ("releases", "complete", False)):
            data = copy.deepcopy(self.data)
            data[field][key] = value
            self.assertFalse(release_gate.check_candidate(data)["ready_for_tag"])

    def test_invalid_versions(self):
        for tag in ("2.3.4", "v02.3.4", "v2.03.4", "v2.3.04",
                    "v2.3", "v2.3.4-rc.1", "v2.3.4+build",
                    "v2.3.4\n", "v٢.3.4", None, 123):
            with self.subTest(tag=tag):
                self.data = fixture()
                self.data["tag"] = tag
                self.assert_rejected("invalid_version")
        self.data = fixture()
        self.data["package_version"] = "2.3.5"
        self.assert_rejected("invalid_version")

    def test_sha_validation_and_exact_match(self):
        for sha in ("a" * 39, "a" * 41, "g" * 40, "a" * 39 + "\n", None):
            with self.subTest(sha=sha):
                self.data = fixture()
                self.data["sha"] = sha
                self.assert_rejected("invalid_sha")
        self.data = fixture()
        self.data["run"]["head_sha"] = "A" * 40
        self.assert_rejected("invalid_run")

    def test_run_requirements(self):
        for field, value in (("id", True), ("id", 0), ("path", "ci.yml"),
                             ("run_attempt", None), ("run_attempt", True),
                             ("run_attempt", 0),
                             ("path", ".github/workflows/other.yml"),
                             ("event", "pull_request"), ("head_sha", "b" * 40),
                             ("status", "in_progress"), ("conclusion", "failure"),
                             ("conclusion", None)):
            with self.subTest(field=field, value=value):
                self.data = fixture()
                self.data["run"][field] = value
                self.assert_rejected("invalid_run")

    def test_each_required_job_is_mandatory(self):
        for index, name in enumerate(JOB_NAMES):
            with self.subTest(name=name):
                self.data = fixture()
                del self.data["jobs"]["jobs"][index]
                self.data["jobs"]["total_count"] -= 1
                self.assert_rejected("invalid_jobs")

    def test_jobs_reject_duplicates_failures_and_wrong_run(self):
        for field, value in (("conclusion", "skipped"), ("conclusion", "failure"),
                             ("conclusion", "cancelled"), ("conclusion", None),
                             ("status", "in_progress"), ("run_id", 124),
                             ("run_id", True), ("name", "")):
            with self.subTest(field=field, value=value):
                self.data = fixture()
                self.data["jobs"]["jobs"][0][field] = value
                self.assert_rejected("invalid_jobs")
        self.data = fixture()
        self.data["jobs"]["jobs"].append(copy.deepcopy(self.data["jobs"]["jobs"][0]))
        self.data["jobs"]["total_count"] += 1
        self.assert_rejected("invalid_jobs")
        self.data = fixture()
        self.data["jobs"]["jobs"].append({"name": "extra", "run_id": 123,
                                            "run_attempt": 1, "status": "completed",
                                            "conclusion": "skipped"})
        self.data["jobs"]["total_count"] += 1
        self.assert_rejected("invalid_jobs")

    def test_attempts_must_match_for_every_job(self):
        for value in (None, True, 0, 2, "1"):
            with self.subTest(value=value):
                self.data = fixture()
                self.data["jobs"]["jobs"][0]["run_attempt"] = value
                self.assert_rejected("invalid_jobs")
        self.data = fixture()
        self.data["run"]["run_attempt"] = 2
        self.assert_rejected("invalid_jobs")
        for job in self.data["jobs"]["jobs"]:
            job["run_attempt"] = 2
        self.assertTrue(release_gate.evaluate(self.data)["eligible"])

    def test_inventory_completeness_and_types(self):
        for section, reason in (("jobs", "invalid_jobs"), ("tags", "invalid_inventory"),
                                ("releases", "invalid_inventory")):
            for field, value in (("complete", False), ("complete", 1),
                                 ("total_count", 100), ("total_count", True)):
                with self.subTest(section=section, field=field, value=value):
                    self.data = fixture()
                    self.data[section][field] = value
                    self.assert_rejected(reason)
            self.data = fixture()
            del self.data[section]
            self.assert_rejected(reason)
        for field in ("draft", "prerelease"):
            self.data = fixture()
            del self.data["releases"]["items"][0][field]
            self.assert_rejected("invalid_inventory")
        for section in ("tags", "releases"):
            self.data = fixture()
            items = self.data[section]["items"]
            items.append(copy.deepcopy(items[0]))
            self.data[section]["total_count"] += 1
            self.assert_rejected("invalid_inventory")

    def test_existing_version_and_rollback(self):
        for section, key in (("tags", "name"), ("releases", "tag_name")):
            for name, reason in (("v2.3.10", "latest_rollback"),
                                 ("v10.0.0", "latest_rollback")):
                with self.subTest(section=section, name=name):
                    self.data = fixture()
                    self.data[section]["items"][0][key] = name
                    self.assert_rejected(reason)
        self.data = fixture()
        self.data["releases"]["items"][0].update(
            tag_name="v2.3.4", draft=True, prerelease=True)
        self.assert_rejected("version_conflict")

    def test_nonstable_history_and_arbitrary_length_components(self):
        self.data["tags"]["items"][0]["name"] = "v999.0.0-rc.1"
        self.assert_rejected("latest_rollback")
        huge = "9" * 5000
        self.data["tags"]["items"][0]["name"] = "v" + huge + ".0.0"
        self.assert_rejected("latest_rollback")

    def test_target_tag_must_resolve_to_commit(self):
        for field, value in (("canonical_sha", None), ("canonical_sha", "b" * 40),
                             ("canonical_sha", "A" * 40), ("object_type", None),
                             ("object_type", "tag"), ("object_type", "tree")):
            with self.subTest(field=field, value=value):
                self.data = fixture()
                self.data["tags"]["items"][1][field] = value
                self.assert_rejected("invalid_target_tag")
        self.data = fixture()
        self.data["tags"]["items"].pop()
        self.data["tags"]["total_count"] -= 1
        self.assert_rejected("invalid_target_tag")
        self.data = fixture()
        self.data["tags"]["items"][1] = {"name": "v2.3.4"}
        self.assert_rejected("invalid_target_tag")

    def test_release_history_includes_drafts_and_prereleases(self):
        for name in ("2.3.4", "v2.3.4+build.1", "2.3.4+build"):
            for draft in (False, True):
                for prerelease in (False, True):
                    with self.subTest(name=name, draft=draft, prerelease=prerelease):
                        self.data = fixture()
                        self.data["releases"]["items"][0].update(
                            tag_name=name, draft=draft, prerelease=prerelease)
                        self.assert_rejected("version_conflict")
        for draft in (False, True):
            for prerelease in (False, True):
                for name, reason in (("v2.3.4", "version_conflict"),
                                     ("v3.0.0-rc.1", "latest_rollback")):
                    with self.subTest(draft=draft, prerelease=prerelease, name=name):
                        self.data = fixture()
                        self.data["releases"]["items"][0].update(
                            tag_name=name, draft=draft, prerelease=prerelease)
                        self.assert_rejected(reason)
        self.data = fixture()
        self.data["releases"]["items"][0].update(
            tag_name="v2.3.4-rc.1", draft=True, prerelease=True)
        self.assertTrue(release_gate.evaluate(self.data)["eligible"])
        self.data["releases"]["items"][0]["tag_name"] = "v3.0"
        self.assert_rejected("invalid_inventory")

    def test_image_inventory_and_latest_versions(self):
        self.data["image"]["version_tag_exists"] = True
        self.assert_rejected("image_version_conflict")
        for field, value in (("version_tag_exists", None), ("version_tag_exists", 0),
                             ("latest_exists", None), ("latest_exists", 1),
                             ("latest_version", None), ("latest_version", "latest"),
                             ("latest_version", "sha256:" + "a" * 64),
                             ("latest_version", "v2.3.03"),
                             ("latest_version", "2.3.4-rc.01")):
            with self.subTest(field=field, value=value):
                self.data = fixture()
                self.data["image"][field] = value
                self.assert_rejected("invalid_image")
        for value in ("2.3.3", "v2.3.4", "2.3.4-rc.1", "v2.3.4+build.1"):
            with self.subTest(latest=value):
                self.data = fixture()
                self.data["image"]["latest_version"] = value
                self.assertTrue(release_gate.evaluate(self.data)["eligible"])
        for value in ("v2.3.5", "3.0.0-rc.1"):
            self.data = fixture()
            self.data["image"]["latest_version"] = value
            self.assert_rejected("latest_rollback")
        self.data = fixture()
        self.data["image"].update(latest_exists=False, latest_version=None)
        self.assertTrue(release_gate.evaluate(self.data)["eligible"])
        self.data["image"]["latest_version"] = "2.3.3"
        self.assert_rejected("invalid_image")
        self.data = fixture()
        del self.data["image"]["latest_version"]
        self.assert_rejected("invalid_image")

    def test_cli_output_and_invalid_json(self):
        for source, code, reason in ((json.dumps(fixture()), 0, "eligible"),
                                     ("{", 1, "invalid_input"),
                                     ('{"tag":1,"tag":2}', 1, "invalid_input"),
                                     ("NaN", 1, "invalid_input")):
            with self.subTest(reason=reason, source=source[:20]):
                output = io.StringIO()
                with patch("builtins.open", mock_open(read_data=source)), patch("sys.stdout", output):
                    self.assertEqual(release_gate.main(["--input", "fixture.json"]), code)
                self.assertEqual(json.loads(output.getvalue()),
                                 {"eligible": code == 0, "reason": reason})
        output = io.StringIO()
        with patch("builtins.open", side_effect=OSError("secret")), patch("sys.stdout", output):
            self.assertEqual(release_gate.main(["--input", "missing"]), 1)
        self.assertNotIn("secret", output.getvalue())


if __name__ == "__main__":
    unittest.main()
