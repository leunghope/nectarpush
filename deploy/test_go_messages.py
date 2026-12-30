"""Unit tests for check_go_messages.py (no Docker required).

The fake transport mirrors the post-envelope response shapes and persistence semantics the
real Go API exposes for login, messages, status and /api/version.  It records every call so a
restart phase can be proven to be read-only (no channel creation, no second push, unchanged
record file).
"""
from __future__ import annotations

import contextlib
import importlib.util
import io
import os
from pathlib import Path
import re
import tempfile
import unittest
import uuid as uuid_module
from unittest import mock

DEPLOY = Path(__file__).resolve().parent


def _load():
    spec = importlib.util.spec_from_file_location("check_go_messages_under_test", DEPLOY / "check_go_messages.py")
    module = importlib.util.module_from_spec(spec)
    assert spec.loader is not None
    spec.loader.exec_module(module)
    return module


cm = _load()
SEED_PASSWORD = re.search(
    r'SeedRootPassword\s*=\s*"([^"]+)"',
    (DEPLOY.parent / "apps/api-go/internal/db/seed.go").read_text(encoding="utf-8"),
)[1]
DRILL_PASSWORD = "drill-password-123"
# The Go API issues 32-char lowercase hex message UUIDs, and its public message
# routes match ^[0-9a-f]{32}$ (internal/http/session.go publicMessageUUID).
FIRST_UUID = "11111111111141118111111111111111"
SECOND_UUID = "22222222222242228222222222222222"
THIRD_UUID = "33333333333343338333333333333333"


class FakeAPI:
    """Small stateful fake of the Go HTTP API used by a drill container."""

    def __init__(self, *, version="9.9.9", commit="deadbeef", push_uuids=None, fail_statuses=None):
        self.version = version
        self.commit = commit
        self.users = {"root": {"password": SEED_PASSWORD, "must_change_password": True}}
        self.sessions = {}
        self.channels = {}
        self.messages = {}
        self.calls = []
        self.push_uuids = list(push_uuids or [])
        self.fail_statuses = set(fail_statuses or ())
        self.push_without_uuid = False
        self.omit_login_cookie = False
        self.status_uuid_override = None
        self.token_counter = 0

    def _require_session(self, cookie):
        if not cookie.startswith("sid=") or cookie[4:] not in self.sessions:
            raise RuntimeError("HTTP 401 unauthorized")
        return self.sessions[cookie[4:]]

    def _new_uuid(self):
        if self.push_uuids:
            return self.push_uuids.pop(0)
        return uuid_module.uuid4().hex

    def request(self, method, path, body=None, cookie=""):
        self.calls.append((method, path, body, cookie))
        if method == "GET" and path == "/api/version":
            return {"version": self.version, "commit": self.commit}, ""
        if method == "POST" and path == "/api/auth/login":
            username = body.get("username")
            user = self.users.get(username)
            if not user or user["password"] != body.get("password"):
                raise RuntimeError("HTTP 401 login failed")
            self.token_counter += 1
            token = str(self.token_counter)
            self.sessions[token] = username
            set_cookie = "" if self.omit_login_cookie else f"sid={token}"
            return {
                "username": username,
                "must_change_password": user["must_change_password"],
            }, set_cookie
        if method == "PATCH" and path == "/api/me":
            username = self._require_session(cookie)
            user = self.users[username]
            if user["password"] != body.get("old_password"):
                raise RuntimeError("HTTP 400 old password mismatch")
            user["password"] = body["password"]
            user["must_change_password"] = False
            return {"username": username}, ""
        if method == "POST" and path == "/api/channels":
            self._require_session(cookie)
            name = body.get("name")
            if not name:
                raise RuntimeError("HTTP 400 channel name required")
            self.channels[name] = dict(body)
            return dict(body), ""
        if method == "POST" and path == "/push/root":
            self._require_session(cookie)
            channel = body.get("channel")
            if channel not in self.channels:
                raise RuntimeError("HTTP 400 unknown channel")
            if self.push_without_uuid:
                return {}, ""
            uid = self._new_uuid()
            status = "failed" if uid in self.fail_statuses else "success"
            self.messages[uid] = {"uuid": uid, "status": status}
            return {"uuid": uid, "status": status}, ""
        if method == "GET" and path.rstrip("?").startswith("/api/messages/"):
            self._require_session(cookie)
            uid = path.split("/api/messages/", 1)[1].split("/status", 1)[0]
            if uid not in self.messages:
                raise RuntimeError("HTTP 404 message missing")
            message = self.messages[uid]
            status = "failed" if uid in self.fail_statuses else message["status"]
            reported_uuid = self.status_uuid_override or uid
            return {"uuid": reported_uuid, "status": status}, ""
        if method == "GET" and path.split("?", 1)[0] == "/api/messages":
            self._require_session(cookie)
            return {"items": list(self.messages.values()), "page": {"total": len(self.messages)}}, ""
        raise RuntimeError(f"unexpected fake request {method} {path}")


class Helpers:
    @staticmethod
    def seeded_api(*, version="9.9.9", commit="deadbeef"):
        """State after a successful seed phase: password rotated, drill channel, 1 message."""
        api = FakeAPI(version=version, commit=commit)
        api.users["root"] = {"password": DRILL_PASSWORD, "must_change_password": False}
        api.channels["drill"] = {"type": "none", "name": "drill", "config": {}, "enabled": True}
        api.messages[FIRST_UUID] = {"uuid": FIRST_UUID, "status": "success"}
        return api

    @staticmethod
    def run_quiet(phase, record, api, **kwargs):
        options = {"expected_version": "9.9.9", "expected_commit": ""}
        options.update(kwargs)
        with contextlib.redirect_stdout(io.StringIO()) as output:
            result = cm.run_check(phase, record, api.request, DRILL_PASSWORD, **options)
        return result, output.getvalue()


class PhaseValidationTest(unittest.TestCase):
    def test_supported_phases_are_seed_restore_restart_only(self):
        self.assertEqual(cm.SUPPORTED_PHASES, ("seed", "restore", "restart"))
        for phase in ("seed", "restore", "restart"):
            self.assertEqual(cm.validate_phase(phase), phase)

    def test_rollback_and_unknown_phase_are_rejected(self):
        for phase in ("rollback", "seed ", "", "ROLLBACK", "restore-again"):
            with self.subTest(phase=phase):
                with self.assertRaises(ValueError) as caught:
                    cm.validate_phase(phase)
                self.assertIn("unknown drill phase", str(caught.exception))
                with tempfile.TemporaryDirectory() as tmp:
                    api = Helpers.seeded_api()
                    with self.assertRaises(ValueError):
                        cm.run_check(phase, Path(tmp) / "first", api.request, DRILL_PASSWORD)
                    self.assertEqual(api.calls, [], "invalid phase must be rejected before HTTP calls")

    def test_check_wrapper_reads_env_and_injected_transport(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api(version="9.9.9")
            with mock.patch.dict(
                os.environ,
                {
                    "NP_DRILL_PASSWORD": DRILL_PASSWORD,
                    "NP_EXPECTED_VERSION": "9.9.9",
                    "NP_EXPECTED_COMMIT": "deadbeef",
                },
                clear=False,
            ):
                with contextlib.redirect_stdout(io.StringIO()):
                    version, ids = cm.check(
                        "unused-container", "restart", record, request_fn=api.request
                    )
            self.assertEqual(version, "9.9.9")
            self.assertEqual(ids, [FIRST_UUID])
            self.assertEqual(len(api.messages), 1)

    def test_check_wrapper_requires_drill_password(self):
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.dict(os.environ, {}, clear=True):
                with self.assertRaises(RuntimeError) as caught:
                    cm.check("unused", "restart", Path(tmp) / "first", request_fn=lambda *a, **k: ({}, ""))
                self.assertIn("NP_DRILL_PASSWORD", str(caught.exception))


class SeedPhaseTest(unittest.TestCase):
    def test_fresh_seed_rotates_password_creates_channel_and_first_message(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            api = FakeAPI(push_uuids=[FIRST_UUID])
            (version, ids), _ = Helpers.run_quiet("seed", record, api)
            self.assertEqual(version, "9.9.9")
            self.assertEqual(ids, [FIRST_UUID])
            self.assertEqual(record.read_text(), FIRST_UUID + "\n")
            self.assertEqual(api.users["root"]["password"], DRILL_PASSWORD)
            self.assertFalse(api.users["root"]["must_change_password"])
            self.assertIn("drill", api.channels)
            self.assertEqual(list(api.messages), [FIRST_UUID])
            self.assertTrue(any(call[0] == "GET" and call[1] == "/api/version" for call in api.calls))
            self.assertTrue(any(call[0] == "GET" and call[1] == "/api/messages" for call in api.calls))
            self.assertTrue(any(call[0] == "GET" and call[1] == f"/api/messages/{FIRST_UUID}/status" for call in api.calls))

    def test_seed_refuses_non_fresh_database(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            api = FakeAPI()
            api.users["root"] = {"password": SEED_PASSWORD, "must_change_password": False}
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("seed", record, api)
            self.assertIn("fresh database", str(caught.exception))
            self.assertFalse(record.exists())

    def test_seed_push_without_uuid_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            api = FakeAPI()
            api.push_without_uuid = True
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("seed", record, api)
            self.assertIn("message UUID", str(caught.exception))
            self.assertFalse(record.exists())


class RestorePhaseTest(unittest.TestCase):
    def test_restore_writes_second_message_and_verifies_both(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api()
            api.push_uuids = [SECOND_UUID]
            (version, ids), _ = Helpers.run_quiet("restore", record, api)
            self.assertEqual(version, "9.9.9")
            self.assertEqual(ids, [FIRST_UUID, SECOND_UUID])
            self.assertEqual(list(api.messages), [FIRST_UUID, SECOND_UUID])
            self.assertEqual(record.read_text(), FIRST_UUID + "\n")
            status_calls = [c[1] for c in api.calls if c[1].startswith("/api/messages/")]
            self.assertEqual(status_calls, [f"/api/messages/{FIRST_UUID}/status", f"/api/messages/{SECOND_UUID}/status"])

    def test_restore_requires_recorded_uuid(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            api = Helpers.seeded_api()
            for setup in (lambda: None, lambda: record.write_text(""), lambda: record.write_text("  \n")):
                with self.subTest():
                    setup()
                    with self.assertRaises(RuntimeError) as caught:
                        Helpers.run_quiet("restore", record, api)
                    self.assertIn("missing recorded first-message UUID", str(caught.exception))
                    self.assertEqual(len(api.messages), 1, "no push may happen when record is missing")

    def test_restore_detects_duplicate_uuid(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api()
            api.push_uuids = [FIRST_UUID]
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restore", record, api)
            self.assertIn("duplicate message UUIDs", str(caught.exception))

    def test_restore_detects_total_mismatch(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api()
            api.messages[THIRD_UUID] = {"uuid": THIRD_UUID, "status": "success"}
            api.push_uuids = [SECOND_UUID]
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restore", record, api)
            self.assertIn("unexpected history total", str(caught.exception))

    def test_restore_detects_failed_status_and_status_uuid_mismatch(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api()
            api.fail_statuses.add(FIRST_UUID)
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restore", record, api)
            self.assertIn("successful delivery", str(caught.exception))
            api = Helpers.seeded_api()
            api.status_uuid_override = THIRD_UUID
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restore", record, api)
            self.assertIn("successful delivery", str(caught.exception))


class RestartPhaseTest(unittest.TestCase):
    def test_restart_is_read_only_and_verifies_existing_account_message_status_uuid(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            before = record.read_bytes()
            api = Helpers.seeded_api()
            (version, ids), _ = Helpers.run_quiet("restart", record, api)
            self.assertEqual(version, "9.9.9")
            self.assertEqual(ids, [FIRST_UUID])
            self.assertEqual(record.read_bytes(), before, "restart must not rewrite the recorded UUID")
            self.assertEqual(list(api.messages), [FIRST_UUID], "restart must not write a second message")
            pushed = [c for c in api.calls if c[0] == "POST" and c[1] == "/push/root"]
            channels = [c for c in api.calls if c[0] == "POST" and c[1] == "/api/channels"]
            self.assertEqual(pushed, [], "restart must never POST /push/root")
            self.assertEqual(channels, [], "restart must never create channels")
            self.assertTrue(any(c[0] == "POST" and c[1] == "/api/auth/login" for c in api.calls))
            self.assertTrue(any(c[0] == "GET" and c[1] == "/api/version" for c in api.calls))
            self.assertTrue(any(c[0] == "GET" and c[1] == f"/api/messages/{FIRST_UUID}/status" for c in api.calls))
            self.assertTrue(any(c[0] == "GET" and c[1] == "/api/messages" for c in api.calls))

    def test_restart_detects_duplicate_second_message(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api()
            api.messages[SECOND_UUID] = {"uuid": SECOND_UUID, "status": "success"}
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restart", record, api)
            self.assertIn("unexpected history total", str(caught.exception))
            self.assertEqual(api.messages[FIRST_UUID]["status"], "success")

    def test_restart_detects_missing_message_or_bad_status(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api()
            api.messages.clear()
            with self.assertRaises(RuntimeError):
                Helpers.run_quiet("restart", record, api)
            api = Helpers.seeded_api()
            api.fail_statuses.add(FIRST_UUID)
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restart", record, api)
            self.assertIn("successful delivery", str(caught.exception))

    def test_restart_requires_a_changed_password_and_record(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api()
            api.users["root"] = {"password": SEED_PASSWORD, "must_change_password": True}
            api.users["root"]["password"] = DRILL_PASSWORD
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restart", record, api)
            self.assertIn("still requires a password change", str(caught.exception))
            api = Helpers.seeded_api()
            record.unlink()
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restart", record, api)
            self.assertIn("missing recorded first-message UUID", str(caught.exception))


class VersionAndLoginTest(unittest.TestCase):
    def test_version_must_be_nonempty_and_match_expected(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api()
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restart", record, api, expected_version="8.8.8")
            self.assertIn("version mismatch", str(caught.exception))
            api = Helpers.seeded_api(version="")
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restart", record, api, expected_version="")
            self.assertIn("empty version", str(caught.exception))

    def test_commit_is_checked_only_when_expected(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api(commit="abc123")
            Helpers.run_quiet("restart", record, api, expected_commit="")
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restart", record, api, expected_commit="other")
            self.assertIn("commit mismatch", str(caught.exception))
            api = Helpers.seeded_api(commit="")
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restart", record, api, expected_commit="abc123")
            self.assertIn("empty commit", str(caught.exception))
            api = Helpers.seeded_api(commit="abc123")
            Helpers.run_quiet("restart", record, api, expected_commit="abc123")

    def test_wrong_password_or_missing_cookie_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            record.write_text(FIRST_UUID + "\n")
            api = Helpers.seeded_api()
            api.users["root"]["password"] = "different"
            with self.assertRaises(RuntimeError):
                Helpers.run_quiet("restart", record, api)
            api = Helpers.seeded_api()
            api.omit_login_cookie = True
            with self.assertRaises(RuntimeError) as caught:
                Helpers.run_quiet("restart", record, api)
            self.assertIn("did not return a session cookie", str(caught.exception))

    def test_version_is_checked_in_every_phase(self):
        with tempfile.TemporaryDirectory() as tmp:
            record = Path(tmp) / "first"
            api = FakeAPI(push_uuids=[FIRST_UUID])
            Helpers.run_quiet("seed", record, api)
            api.push_uuids = [SECOND_UUID]
            Helpers.run_quiet("restore", record, api)
            # A second message now exists, so restart must fail the history count check, not skip
            # version verification; use a one-message state for the pass case.
            api2 = Helpers.seeded_api()
            with self.assertRaises(RuntimeError):
                Helpers.run_quiet("restart", record, api2, expected_version="7.7.7")
            self.assertTrue(any(c[0] == "GET" and c[1] == "/api/version" for c in api2.calls))


class UuidContractTest(unittest.TestCase):
    def test_fixture_and_generated_uuids_match_go_public_route_shape(self):
        for value in (FIRST_UUID, SECOND_UUID, THIRD_UUID):
            with self.subTest(value=value):
                self.assertRegex(value, r"^[0-9a-f]{32}$")
        self.assertRegex(FakeAPI()._new_uuid(), r"^[0-9a-f]{32}$")


if __name__ == "__main__":
    unittest.main()
