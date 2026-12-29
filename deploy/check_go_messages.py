"""Probe only the disposable, network-isolated containers in test_go_volume.sh."""
import http.client
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import sys
from typing import Any, Optional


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


def check(container: str, phase: str, record: Path) -> None:
    if phase not in ("seed", "restore", "rollback"):
        raise ValueError("unknown drill phase")
    password = os.environ["NP_DRILL_PASSWORD"]
    login = "/api/auth/login"
    if phase == "seed":
        seed = Path(__file__).resolve().parents[1] / "apps/api-go/internal/db/seed.go"
        match = re.search(r'SeedRootPassword\s*=\s*"([^"]+)"', seed.read_text())
        if not match:
            raise RuntimeError("missing bootstrap fixture")
        initial = match[1]
        user, cookie = request(container, "POST", login, {"username": "root", "password": initial})
        if not user["must_change_password"]:
            raise RuntimeError("expected a fresh database")
        request(container, "PATCH", "/api/me", {"old_password": initial, "password": password}, cookie)

    _, cookie = request(container, "POST", login, {"username": "root", "password": password})
    if phase == "seed":
        request(container, "POST", "/api/channels",
                {"type": "none", "name": "drill", "config": {}, "enabled": True}, cookie)
    ids = [] if phase == "seed" else [record.read_text()]
    if phase in ("seed", "restore"):
        message, _ = request(container, "POST", "/push/root", {"channel": "drill", "description": phase})
        ids.append(message["uuid"])
        if phase == "seed":
            record.write_text(ids[0])
    history, _ = request(container, "GET", "/api/messages", cookie=cookie)
    if history["page"]["total"] != len(ids) or len(set(ids)) != len(ids):
        raise RuntimeError(f"{phase}: unexpected history")
    for uid in ids:
        state, _ = request(container, "GET", f"/api/messages/{uid}/status", cookie=cookie)
        if state["status"] != "success" or state["uuid"] != uid:
            raise RuntimeError(f"{phase}: expected a successful delivery")
    print(f"{phase}: login and {len(ids)} message(s) verified")


if __name__ == "__main__":
    check(sys.argv[1], sys.argv[2], Path(sys.argv[3]))
