#!/usr/bin/env python3
"""发行恢复判断的合成快照测试，不访问外部资源。"""

import copy
import unittest

import release_recovery


def digest(character):
    return "sha256:" + character * 64


def fixture():
    commit = "a" * 40
    platforms = {"linux/amd64": digest("b"), "linux/arm64": digest("c")}
    release = {"tag_name": "v2.3.4", "commit": commit, "draft": False,
               "prerelease": False, "body_digest": digest("d")}
    return {
        "snapshot_complete": True,
        "exclusive_write": True,
        "target": {"tag": "v2.3.4", "commit": commit,
                   "manifest_digest": digest("e"), "platforms": platforms,
                   "promote_latest": True, "release": release},
        "tag": {"name": "v2.3.4", "object_type": "commit", "canonical_sha": commit},
        "images": {"complete": True, "total_count": 3, "items": [
            {"name": "2.3.4", "exists": False},
            {"name": "2.3", "exists": False},
            {"name": "latest", "exists": False},
        ]},
        "releases": {"complete": True, "total_count": 0, "items": []},
    }


def publish_image(data, index):
    data["images"]["items"][index].update(
        exists=True, manifest_digest=data["target"]["manifest_digest"],
        platforms=copy.deepcopy(data["target"]["platforms"]))


def publish_release(data):
    data["releases"]["items"].append(copy.deepcopy(data["target"]["release"]))
    data["releases"]["total_count"] += 1


class ReleaseRecoveryTests(unittest.TestCase):
    def setUp(self):
        self.data = fixture()

    def assert_stopped(self, reason):
        self.assertEqual(release_recovery.evaluate(self.data),
                         {"decision": "stop", "reason": reason, "pending": []})

    def test_unstarted_partial_and_complete(self):
        self.assertEqual(release_recovery.evaluate(self.data), {
            "decision": "not_started", "reason": "no_publication",
            "pending": ["2.3.4", "2.3", "latest", "release"]})
        publish_image(self.data, 0)
        self.assertEqual(release_recovery.evaluate(self.data), {
            "decision": "continue", "reason": "matching_state",
            "pending": ["2.3", "latest", "release"]})
        publish_image(self.data, 1)
        publish_image(self.data, 2)
        publish_release(self.data)
        self.assertEqual(release_recovery.evaluate(self.data), {
            "decision": "continue", "reason": "matching_state", "pending": []})
        self.assertEqual(release_recovery.evaluate(self.data), release_recovery.evaluate(self.data))

    def test_release_first_and_optional_latest(self):
        self.data["target"]["promote_latest"] = False
        publish_release(self.data)
        self.assertEqual(release_recovery.evaluate(self.data)["pending"], ["2.3.4", "2.3"])
        self.assertEqual(release_recovery.evaluate(self.data)["decision"], "continue")

    def test_invalid_or_forged_target(self):
        for field, value in (("tag", "v2.3.04"), ("commit", "g" * 40),
                             ("manifest_digest", digest("g")), ("promote_latest", 1),
                             ("release", None), ("platforms", {})):
            with self.subTest(field=field):
                self.data = fixture()
                self.data["target"][field] = value
                self.assert_stopped("invalid_target")
        self.data = fixture()
        self.data["target"]["release"]["commit"] = "f" * 40
        self.assert_stopped("invalid_target")

    def test_target_tag_must_be_resolved_to_authorized_commit(self):
        for field, value in (("name", "v2.3.5"), ("object_type", "tag"),
                             ("canonical_sha", "f" * 40), ("canonical_sha", None)):
            with self.subTest(field=field):
                self.data = fixture()
                self.data["tag"][field] = value
                self.assert_stopped("target_tag_mismatch")
        self.data["tag"] = None
        self.assert_stopped("target_tag_mismatch")

    def test_unknown_concurrency_and_incomplete_inventories(self):
        for field, value in (("snapshot_complete", False), ("snapshot_complete", 1),
                             ("exclusive_write", None), ("exclusive_write", False)):
            with self.subTest(field=field, value=value):
                self.data = fixture()
                self.data[field] = value
                self.assert_stopped("uncertain_snapshot")
        for collection in ("images", "releases"):
            for field, value in (("complete", False), ("complete", 1),
                                 ("total_count", True), ("total_count", 99)):
                with self.subTest(collection=collection, field=field):
                    self.data = fixture()
                    self.data[collection][field] = value
                    self.assert_stopped("incomplete_inventory")
            self.data = fixture()
            del self.data[collection]
            self.assert_stopped("incomplete_inventory")

    def test_each_image_conflict_including_latest(self):
        for index, name in enumerate(("2.3.4", "2.3", "latest")):
            for field in ("manifest_digest", "platforms"):
                with self.subTest(name=name, field=field):
                    self.data = fixture()
                    self.data["target"]["promote_latest"] = False
                    publish_image(self.data, index)
                    image = self.data["images"]["items"][index]
                    if field == "manifest_digest":
                        image[field] = digest("f")
                    else:
                        image[field]["linux/arm64"] = digest("f")
                    self.assert_stopped("image_conflict:" + name)

    def test_platforms_must_be_complete_distinct_and_well_formed(self):
        for value in ({"linux/amd64": digest("b")},
                      {"linux/amd64": digest("b"), "linux/arm64": digest("b")},
                      {"linux/amd64": digest("b"), "linux/arm64": "fake"},
                      {"linux/amd64": digest("b"), "linux/arm64": digest("c"),
                       "linux/386": digest("d")}):
            with self.subTest(value=value):
                self.data = fixture()
                self.data["target"]["platforms"] = value
                self.assert_stopped("invalid_target")
                self.data = fixture()
                publish_image(self.data, 0)
                self.data["images"]["items"][0]["platforms"] = value
                self.assert_stopped("invalid_images")

    def test_duplicate_missing_and_contradictory_images(self):
        self.data["images"]["items"][1] = copy.deepcopy(self.data["images"]["items"][0])
        self.assert_stopped("invalid_images")
        self.data = fixture()
        self.data["images"]["items"].pop()
        self.data["images"]["total_count"] -= 1
        self.assert_stopped("incomplete_inventory")
        self.data = fixture()
        self.data["images"]["items"][0]["manifest_digest"] = digest("e")
        self.assert_stopped("invalid_images")

    def test_release_conflicts_and_duplicates(self):
        for field, value in (("commit", "f" * 40), ("body_digest", digest("f")),
                             ("draft", True), ("prerelease", True)):
            with self.subTest(field=field):
                self.data = fixture()
                publish_release(self.data)
                self.data["releases"]["items"][0][field] = value
                self.assert_stopped("release_conflict")
        self.data = fixture()
        publish_release(self.data)
        publish_release(self.data)
        self.assert_stopped("invalid_releases")
        self.data = fixture()
        publish_release(self.data)
        del self.data["releases"]["items"][0]["body_digest"]
        self.assert_stopped("invalid_releases")

    def test_higher_release_blocks_recovery_for_every_release_state(self):
        for name in ("v2.3.10", "v10.0.0", "v3.0.0-rc.1",
                     "v" + "9" * 5000 + ".0.0"):
            for draft in (False, True):
                for prerelease in (False, True):
                    for promote_latest in (False, True):
                        with self.subTest(name=name[:30], draft=draft,
                                          prerelease=prerelease, promote_latest=promote_latest):
                            self.data = fixture()
                            self.data["target"]["promote_latest"] = promote_latest
                            publish_image(self.data, 0)
                            publish_release(self.data)
                            historical = copy.deepcopy(self.data["target"]["release"])
                            historical.update(tag_name=name, draft=draft, prerelease=prerelease)
                            self.data["releases"]["items"].append(historical)
                            self.data["releases"]["total_count"] += 1
                            self.assert_stopped("latest_rollback")

    def test_release_version_aliases_and_unknown_versions_stop(self):
        for name, reason in (("2.3.4", "version_conflict"),
                             ("v2.3.4+build.1", "version_conflict"),
                             ("2.3.4+build.2", "version_conflict"),
                             ("v2.3.04", "unknown_release_version"),
                             ("v3.0", "unknown_release_version"),
                             ("release-next", "unknown_release_version")):
            with self.subTest(name=name):
                self.data = fixture()
                historical = copy.deepcopy(self.data["target"]["release"])
                historical["tag_name"] = name
                self.data["releases"]["items"].append(historical)
                self.data["releases"]["total_count"] += 1
                self.assert_stopped(reason)

    def test_older_and_same_version_prereleases_allow_recovery(self):
        for name in ("v2.3.3", "v2.3.4-rc.1", "2.3.4-rc.1+build.2"):
            for draft, prerelease in ((False, False), (True, True)):
                with self.subTest(name=name, draft=draft, prerelease=prerelease):
                    self.data = fixture()
                    historical = copy.deepcopy(self.data["target"]["release"])
                    historical.update(tag_name=name, draft=draft, prerelease=prerelease)
                    self.data["releases"]["items"].append(historical)
                    self.data["releases"]["total_count"] += 1
                    self.assertEqual(release_recovery.evaluate(self.data)["decision"],
                                     "not_started")

    def test_draft_and_prerelease_targets_cannot_promote_latest(self):
        for field in ("draft", "prerelease"):
            with self.subTest(field=field):
                self.data = fixture()
                self.data["target"]["release"][field] = True
                self.assert_stopped("invalid_target")
                self.data["target"]["promote_latest"] = False
                self.assertEqual(release_recovery.evaluate(self.data)["pending"],
                                 ["2.3.4", "2.3", "release"])

    def test_input_is_not_mutated(self):
        publish_image(self.data, 0)
        before = copy.deepcopy(self.data)
        release_recovery.evaluate(self.data)
        self.assertEqual(self.data, before)


if __name__ == "__main__":
    unittest.main()
