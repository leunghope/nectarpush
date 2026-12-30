"""Verify the disposable, network-isolated Go containers started by test_go_volume.sh.

Phases:
- seed:    fresh volume, rotate the bootstrap root password, create a channel, write 1 message.
- restore: restored volume, login with the drill password, write a *second* message.
- restart: same volume restarted after the write; only read/login, never seed or write again.

Every phase also verifies the serving version (and optional commit) so a restart cannot silently
fall back to another build. ``rollback`` is intentionally not a valid phase: version rollback was
removed from the delivery contract.
"""
from __future__ import annotations

import http.client
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import sys
from typing import Any, Callable, Optional

SUPPORTED_PHASES = ("seed", "restore", "restart")

RequestFn = Callable[..., tuple[dict[str, Any], str]]


def validate_phase(phase: str) -> str:
    """Return a supported drill phase or raise ValueError (including legacy ``rollback``)."""
    if phase not in SUPPORTED_PHASES:
        raise ValueError(
            f"unknown drill phase: {phase!r} (supported: {', '.join(SUPPORTED_PHASES)})"
        )
    return phase


def request(container: str, method: str, path: str, body: Optional[dict[str, Any]] = None,
            cookie: str = "") -> tuple[dict[str, Any], str]:
    # Keep stdin open until the response arrives. Closing it immediately can
    # cancel an in-flight update. No host port or external network is needed.
    client, peer = socket.socketpair()
    client.settimeout(10)
    cmd = ["docker", "exec", "-i", container, "nc", "127.0.0.1", "3000"]
    with client, peer, subprocess.Popen(cmd, stdin=peer, stdout=peer) as proc:
        peer.close()
        conn = http.client.HTTPConnection("127.0.0.1", 3000)
        conn.sock = client
        try:
            headers = {"Connection": "close", "Content-Type": "application/json", "Cookie": cookie}
            conn.request(method, path, json.dumps(body) if body else None, headers)
            with conn.getresponse() as response:
                result = json.load(response)
                if response.status >= 300 or not result.get("success"):
                    raise RuntimeError(f"{method} {path.split('/')[2]} HTTP {response.status}")
                return result.get("data") or {}, response.getheader("Set-Cookie", "").split(";")[0]
        finally:
            conn.close()
            client.close()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                raise


def _verify_version(request_fn: RequestFn, expected_version: str, expected_commit: str) -> tuple[str, str]:
    info, _ = request_fn("GET", "/api/version")
    version = str(info.get("version") or "").strip()
    commit = str(info.get("commit") or "").strip()
    if not version:
        raise RuntimeError("/api/version returned an empty version")
    if expected_version and version != expected_version:
        raise RuntimeError(f"version mismatch: got {version!r}, expected {expected_version!r}")
    if expected_commit:
        if not commit:
            raise RuntimeError("/api/version returned an empty commit")
        if commit != expected_commit:
            raise RuntimeError(f"commit mismatch: got {commit!r}, expected {expected_commit!r}")
    return version, commit


def run_check(
    phase: str,
    record: Path,
    request_fn: RequestFn,
    password: str,
    expected_version: str = "",
    expected_commit: str = "",
) -> tuple[str, list[str]]:
    """Run one drill phase against ``request_fn(method, path, body=None, cookie="")``.

    The injected request function must return ``(data_envelope_data, set_cookie_header)`` just
    like :func:`request`; it lets unit tests exercise every phase without Docker.
    """
    validate_phase(phase)
    login = "/api/auth/login"
    served_version, served_commit = _verify_version(
        request_fn, expected_version.strip(), expected_commit.strip()
    )

    if phase == "seed":
        seed = Path(__file__).resolve().parents[1] / "apps/api-go/internal/db/seed.go"
        match = re.search(r'SeedRootPassword\s*=\s*"([^"]+)"', seed.read_text())
        if not match:
            raise RuntimeError("missing bootstrap fixture")
        initial = match[1]
        user, cookie = request_fn("POST", login, {"username": "root", "password": initial})
        if not user.get("must_change_password"):
            raise RuntimeError("expected a fresh database")
        if not cookie:
            raise RuntimeError("bootstrap login did not return a session cookie")
        request_fn("PATCH", "/api/me", {"old_password": initial, "password": password}, cookie)

    login_user, cookie = request_fn("POST", login, {"username": "root", "password": password})
    if login_user.get("must_change_password"):
        raise RuntimeError("root still requires a password change")
    if not cookie:
        raise RuntimeError("login did not return a session cookie")

    if phase == "seed":
        request_fn(
            "POST",
            "/api/channels",
            {"type": "none", "name": "drill", "config": {}, "enabled": True},
            cookie,
        )

    ids: list[str] = []
    if phase in ("restore", "restart"):
        stored = record.read_text().strip() if record.exists() else ""
        if not stored:
            raise RuntimeError(f"{phase}: missing recorded first-message UUID")
        ids.append(stored)

    if phase in ("seed", "restore"):
        message, _ = request_fn(
            "POST", "/push/root", {"channel": "drill", "description": phase}, cookie
        )
        uuid = str(message.get("uuid") or "").strip()
        if not uuid:
            raise RuntimeError(f"{phase}: push response did not include a message UUID")
        ids.append(uuid)
        if phase == "seed":
            record.write_text(uuid + "\n")

    if len(set(ids)) != len(ids):
        raise RuntimeError(f"{phase}: duplicate message UUIDs")

    history, _ = request_fn("GET", "/api/messages", cookie=cookie)
    total = history.get("page", {}).get("total") if isinstance(history.get("page"), dict) else None
    if total != len(ids):
        raise RuntimeError(f"{phase}: unexpected history total {total!r}, expected {len(ids)}")
    if phase == "restart":
        # The restart phase must not append anything; verify the stored message survived as-is.
        if ids != [record.read_text().strip()]:
            raise RuntimeError("restart: recorded UUID changed")

    for uid in ids:
        state, _ = request_fn("GET", f"/api/messages/{uid}/status", cookie=cookie)
        if state.get("status") != "success" or state.get("uuid") != uid:
            raise RuntimeError(f"{phase}: expected a successful delivery for {uid}")

    print(
        f"{phase}: login and {len(ids)} message(s) verified"
        f" (version {served_version}, commit {served_commit or 'unspecified'})"
    )
    return served_version, ids


def check(
    container: str,
    phase: str,
    record: Path,
    *,
    request_fn: Optional[RequestFn] = None,
    password: Optional[str] = None,
    expected_version: Optional[str] = None,
    expected_commit: Optional[str] = None,
) -> tuple[str, list[str]]:
    validate_phase(phase)
    if password is None:
        password = os.environ.get("NP_DRILL_PASSWORD", "")
        if not password:
            raise RuntimeError("NP_DRILL_PASSWORD is required")
    if expected_version is None:
        expected_version = os.environ.get("NP_EXPECTED_VERSION", "")
    if expected_commit is None:
        expected_commit = os.environ.get("NP_EXPECTED_COMMIT", "")
    transport: RequestFn = request_fn or (
        lambda method, path, body=None, cookie="": request(container, method, path, body, cookie)
    )
    return run_check(phase, record, transport, password, expected_version, expected_commit)


if __name__ == "__main__":
    if len(sys.argv) != 4:
        raise SystemExit("usage: check_go_messages.py <container> <seed|restore|restart> <record-file>")
    check(sys.argv[1], sys.argv[2], Path(sys.argv[3]))
