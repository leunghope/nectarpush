"""End-to-end regression tests for the NectarPush SQLite backup/restore tools.

Every directory-mode test invokes the real shell entrypoints
(``deploy/backup.sh`` and ``deploy/restore.sh``) through ``subprocess`` so
argument parsing, shell safety, archive publication, SQLite validation and
rollback behaviour are all exercised together.  Regardless of host Docker
availability, container/volume code paths are driven by a small fake
``docker`` CLI placed first in ``PATH`` that records every invocation and
simulates volume state with real directory trees.  The fake CLI is only used
for orchestration assertions; all archive/DB integrity checks still run in
the real scripts.
"""
from __future__ import annotations

import gzip
import hashlib
import io
import json
import os
import shutil
import sqlite3
import stat
import subprocess
import sys
import tarfile
import tempfile
import textwrap
import time
import unittest
import uuid
from pathlib import Path

DEPLOY = Path(__file__).resolve().parent
REPO = DEPLOY.parent
BACKUP_SH = DEPLOY / "backup.sh"
RESTORE_SH = DEPLOY / "restore.sh"
CHECK_PY = DEPLOY / "check_sqlite.py"
MIGRATIONS = REPO / "apps/api-go/internal/db/migrations"
EXPECTED_MIGRATIONS = (
    "20261108152739_init",
    "20261113035000_oauth_bindings",
    "20261114160000_rename_custom_to_webhook",
)
DB_NAME = "nectarpush.db"
LOCK_NAME = DB_NAME + ".migrate.lock"
LEDGER_IDS = (
    "11111111-1111-4111-8111-111111111111",
    "22222222-2222-4222-8222-222222222222",
    "33333333-3333-4333-8333-333333333333",
)
LEDGER_DDL = (
    'CREATE TABLE "_prisma_migrations" ('
    '"id" TEXT PRIMARY KEY NOT NULL, '
    '"checksum" TEXT NOT NULL, '
    '"finished_at" DATETIME, '
    '"migration_name" TEXT NOT NULL, '
    '"logs" TEXT, '
    '"rolled_back_at" DATETIME, '
    '"started_at" DATETIME NOT NULL DEFAULT current_timestamp, '
    '"applied_steps_count" INTEGER UNSIGNED NOT NULL DEFAULT 0)'
)

MIGRATION_FILES = sorted(MIGRATIONS.glob("*.sql"))
if tuple(p.stem for p in MIGRATION_FILES) != EXPECTED_MIGRATIONS:
    raise RuntimeError(
        "unexpected SQLite migrations: "
        f"{[p.name for p in MIGRATION_FILES]} (expected {list(EXPECTED_MIGRATIONS)})"
    )


def clean_env(extra: dict[str, str] | None = None) -> dict[str, str]:
    env = {
        key: value
        for key, value in os.environ.items()
        if not key.startswith("NP_") and key != "DATABASE_URL"
    }
    env["PYTHON"] = sys.executable
    env["PYTHONDONTWRITEBYTECODE"] = "1"
    if extra:
        env.update(extra)
    return env


def run_cmd(cmd: list[str], *, env: dict[str, str] | None = None, timeout: int = 120):
    return subprocess.run(
        cmd,
        env=env if env is not None else clean_env(),
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        timeout=timeout,
    )


def file_sha256(path: Path) -> str:
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def _migration_checksum(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


# ---------------------------------------------------------------------------
# Valid fixture data
# ---------------------------------------------------------------------------

USER_ROWS_LEGACY = [
    (1, "root", "管理员 O'Neil", None, "root", "active", "root@example.test", None,
     "tok-root", 1, 0, 1, None, None, "2026-01-01 00:00:00", "github", "oauth-root-legacy"),
    (2, "alice", "Alice", "hash", "user", "active", "alice@example.test", "email",
     "tok-alice", 0, 1, 1, None, None, "2026-01-02 03:04:05", "gitlab", "oauth-alice-legacy"),
]
USER_COLUMNS_BASE = (
    "id", "username", "displayName", "passwordHash", "role", "status", "email",
    "defaultChannel", "accessToken", "mustChangePassword", "allowSendEmailToOthers",
    "allowSaveMessage", "sessionsRevokedAt", "deletedAt", "createdAt",
)
USER_COLUMNS_LEGACY = USER_COLUMNS_BASE + ("oauthProvider", "oauthId")

CHANNEL_ROWS = [
    (1, 1, "邮件通道 / e-mail", "email", "说明 'quoted'", 1,
     '{"host":"smtp.example.test","port":465}', "chan-token-1", "2026-01-03 00:00:00"),
]
MESSAGE_ROWS = [
    (1, 1, str(uuid.UUID("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")), "标题 O'Neil",
     "描述", "第一行\n第二行 '单引号' \"双引号\" 😀", "https://example.test/a?x=1&y=2",
     "邮件通道 / e-mail", "email", "user@example.test", "markdown", "success", 1,
     "2026-01-04 01:02:03"),
    (2, 2, str(uuid.UUID("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")), None, None,
     "纯文本", None, "undeclared-channel", "custom", None, "markdown", "failed", None,
     "2026-01-05 04:05:06"),
]
DELIVERY_ROWS = [
    (1, 1, 1, "邮件通道 / e-mail", "success", 12, None, "2026-01-04 01:02:04"),
    (2, 2, None, "undeclared-channel", "failed", 500, "smtp timeout", "2026-01-05 04:05:07"),
]
WEBHOOK_ROWS = [
    (1, 1, "webhook-1", "hook-token", "email", 1, '{"title":"$.title"}',
     '{"content":"$.body"}', "2026-01-06 00:00:00"),
]
OPTION_ROWS = [("siteName", "NectarPush 测试站"), ("emptyOption", "")]
EMAIL_CODE_ROWS = [
    (1, "code@example.test", "123456", "login", "token-1", 0, 1767000900000,
     "2026-01-07 00:00:00"),
]
OAUTH_ROWS = [
    (1, 1, "github", "oauth-root", "2026-01-08 00:00:00"),
    (2, 2, "gitlab", "oauth-alice", "2026-01-08 00:00:01"),
]


def _insert_seed_rows(conn: sqlite3.Connection, migration_count: int) -> None:
    conn.execute("PRAGMA foreign_keys = ON")
    if migration_count == 1:
        placeholders = ",".join("?" * len(USER_COLUMNS_LEGACY))
        cols = ",".join(f'"{c}"' for c in USER_COLUMNS_LEGACY)
        conn.executemany(f'INSERT INTO "User" ({cols}) VALUES ({placeholders})', USER_ROWS_LEGACY)
    else:
        placeholders = ",".join("?" * len(USER_COLUMNS_BASE))
        cols = ",".join(f'"{c}"' for c in USER_COLUMNS_BASE)
        conn.executemany(
            f'INSERT INTO "User" ({cols}) VALUES ({placeholders})',
            [row[: len(USER_COLUMNS_BASE)] for row in USER_ROWS_LEGACY],
        )
    conn.executemany(
        'INSERT INTO "Channel" ("id","ownerId","name","type","description","enabled",'
        '"config","accessToken","createdAt") VALUES (?,?,?,?,?,?,?,?,?)',
        CHANNEL_ROWS,
    )
    conn.executemany(
        'INSERT INTO "Message" ("id","ownerId","uuid","title","description","content",'
        '"url","channelName","channelType","to","renderMode","status","channelId","createdAt") '
        "VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        MESSAGE_ROWS,
    )
    conn.executemany(
        'INSERT INTO "MessageDelivery" ("id","messageId","channelId","channelName","status",'
        '"latencyMs","error","createdAt") VALUES (?,?,?,?,?,?,?,?)',
        DELIVERY_ROWS,
    )
    conn.executemany(
        'INSERT INTO "Webhook" ("id","ownerId","name","link","targetChannel","enabled",'
        '"extractRule","constructRule","createdAt") VALUES (?,?,?,?,?,?,?,?,?)',
        WEBHOOK_ROWS,
    )
    conn.executemany('INSERT INTO "Option" ("key","value") VALUES (?,?)', OPTION_ROWS)
    conn.executemany(
        'INSERT INTO "EmailCode" ("id","email","code","purpose","token","used",'
        '"expiresAt","createdAt") VALUES (?,?,?,?,?,?,?,?)',
        EMAIL_CODE_ROWS,
    )
    if migration_count >= 2:
        conn.executemany(
            'INSERT INTO "OAuthBinding" ("id","userId","provider","oauthId","createdAt") '
            "VALUES (?,?,?,?,?)",
            OAUTH_ROWS,
        )


def create_valid_db(
    path: Path,
    *,
    migration_count: int = 3,
    with_rows: bool = True,
    mutate=None,
) -> Path:
    """Build a schema-and-ledger-valid SQLite DB from the embedded migrations."""
    if not 1 <= migration_count <= len(MIGRATION_FILES):
        raise ValueError(f"migration_count must be 1..{len(MIGRATION_FILES)}")
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(path))
    try:
        for migration in MIGRATION_FILES[:migration_count]:
            conn.executescript(migration.read_text(encoding="utf-8"))
        conn.execute(LEDGER_DDL)
        for index, migration in enumerate(MIGRATION_FILES[:migration_count]):
            conn.execute(
                'INSERT INTO "_prisma_migrations" ("id","checksum","finished_at",'
                '"migration_name","logs","rolled_back_at","started_at","applied_steps_count") '
                "VALUES (?,?,?,?,?,?,?,?)",
                (
                    LEDGER_IDS[index],
                    _migration_checksum(migration),
                    1767000001000 + index,
                    migration.stem,
                    None,
                    None,
                    1767000000000 + index,
                    1,
                ),
            )
        if with_rows:
            _insert_seed_rows(conn, migration_count)
        if mutate is not None:
            mutate(conn)
        conn.commit()
    finally:
        conn.close()
    return path


_DB_BYTES_CACHE: dict[int, bytes] = {}


def valid_db_bytes(migration_count: int = 3) -> bytes:
    if migration_count not in _DB_BYTES_CACHE:
        with tempfile.TemporaryDirectory(prefix="np-db-bytes-") as tmp:
            path = Path(tmp) / DB_NAME
            create_valid_db(path, migration_count=migration_count)
            _DB_BYTES_CACHE[migration_count] = path.read_bytes()
    return _DB_BYTES_CACHE[migration_count]


def business_tables(db_path: Path) -> list[str]:
    conn = sqlite3.connect(str(db_path))
    try:
        names = [
            row[0]
            for row in conn.execute(
                "SELECT name FROM sqlite_master WHERE type='table' "
                "AND name NOT LIKE 'sqlite_%' AND name <> '_prisma_migrations' ORDER BY name"
            )
        ]
    finally:
        conn.close()
    return names


def dump_business_rows(db_path: Path) -> dict[str, list[tuple]]:
    conn = sqlite3.connect(str(db_path))
    result: dict[str, list[tuple]] = {}
    try:
        for table in business_tables(db_path):
            quoted = '"' + table.replace('"', '""') + '"'
            result[table] = list(conn.execute(f"SELECT * FROM {quoted} ORDER BY 1"))
    finally:
        conn.close()
    return result


def dump_ledger(db_path: Path) -> list[tuple]:
    conn = sqlite3.connect(str(db_path))
    try:
        return list(
            conn.execute(
                'SELECT "id","checksum","finished_at","migration_name","logs",'
                '"rolled_back_at","started_at","applied_steps_count" '
                'FROM "_prisma_migrations" ORDER BY "migration_name"'
            )
        )
    finally:
        conn.close()


# ---------------------------------------------------------------------------
# Archive builders
# ---------------------------------------------------------------------------


def tar_bytes(
    files: dict[str, bytes | str] | None = None,
    *,
    symlinks: dict[str, str] | None = None,
    directories: list[str] | None = None,
    root_dot: bool = True,
    duplicates: list[tuple[str, bytes | str]] | None = None,
    modes: dict[str, int] | None = None,
) -> bytes:
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode="w") as tar:
        if root_dot:
            info = tarfile.TarInfo(".")
            info.type = tarfile.DIRTYPE
            info.mode = 0o700
            info.mtime = 0
            tar.addfile(info)
        for name in directories or []:
            info = tarfile.TarInfo(name)
            info.type = tarfile.DIRTYPE
            info.mode = 0o700
            info.mtime = 0
            tar.addfile(info)
        items = list((files or {}).items())
        if duplicates:
            items.extend(duplicates)
        for name, content in items:
            data = content.encode("utf-8") if isinstance(content, str) else bytes(content)
            info = tarfile.TarInfo(name)
            info.size = len(data)
            info.mode = (modes or {}).get(name, 0o600)
            info.mtime = 0
            tar.addfile(info, io.BytesIO(data))
        for name, target in (symlinks or {}).items():
            info = tarfile.TarInfo(name)
            info.type = tarfile.SYMTYPE
            info.linkname = target
            info.mode = 0o777
            info.mtime = 0
            tar.addfile(info)
    return buffer.getvalue()


def make_archive(testcase: unittest.TestCase, entries: dict, **kwargs) -> Path:
    data = gzip.compress(tar_bytes(entries, **kwargs), mtime=0)
    path = Path(testcase.root) / f"fixture-{uuid.uuid4().hex}.tar.gz"
    path.write_bytes(data)
    return path


def corrupt_page(data: bytes, page_size: int | None = None, page_index: int = 2) -> bytes:
    """Overwrite one full data page with a fixed pattern (header page intact)."""
    if page_size is None:
        page_size = int.from_bytes(data[16:18], "big")
    start = page_size * (page_index - 1)
    return data[:start] + b"\xa5" * page_size + data[start + page_size:]


# ---------------------------------------------------------------------------
# Fake Docker CLI (orchestration only; real tar/data operations happen on disk)
# ---------------------------------------------------------------------------

FAKE_DOCKER_SOURCE = r'''#!/usr/bin/env python3
import json, os, shutil, subprocess, sys
from pathlib import Path

STATE = Path(os.environ.get("FAKE_DOCKER_STATE", ""))
LOG = os.environ.get("FAKE_DOCKER_LOG")
argv = sys.argv[1:]


def log():
    if LOG:
        with open(LOG, "a", encoding="utf-8") as fh:
            fh.write(json.dumps(argv) + "\n")


def fail(msg, rc=1):
    sys.stderr.write(msg + "\n")
    sys.exit(rc)


def running_file():
    return STATE / "running"


def is_running():
    p = running_file()
    return True if not p.exists() else p.read_text().strip() == "true"


def set_running(value):
    STATE.mkdir(parents=True, exist_ok=True)
    running_file().write_text("true" if value else "false")


def volume_dir(name):
    return STATE / "volumes" / name / "data"


def volume_label_file(name):
    return STATE / "volumes" / name / "label"


def parse_flags(rest):
    with_value = {"--user", "-u", "--network", "--entrypoint", "--mount", "-v",
                  "--workdir", "-w", "--format", "-f", "--label", "--name", "-e",
                  "--env", "--platform", "--pull"}
    flags, values, positional = [], [], []
    i = 0
    while i < len(rest):
        token = rest[i]
        if token.startswith("--") and "=" in token:
            key, val = token.split("=", 1)
            flags.append(key); values.append((key, val))
            i += 1
        elif token in with_value:
            key = token
            val = rest[i + 1] if i + 1 < len(rest) else ""
            flags.append(key); values.append((key, val))
            i += 2
        elif token.startswith("-") and token != "-" and len(token) > 1 and not token[1:].isdigit():
            flags.append(token)
            i += 1
        else:
            positional.append(token)
            i += 1
    return flags, values, positional


def value_of(values, *keys, default=None):
    for k, v in values:
        if k in keys:
            return v
    return default


def add_log():
    log()


def main():
    if not argv:
        fail("no args")
    cmd = argv[0]
    if cmd == "inspect":
        flags, values, positional = parse_flags(argv[1:])
        if os.environ.get("FAKE_DOCKER_EXISTS", "1") != "1":
            fail("Error: No such object")
        fmt = value_of(values, "-f", "--format")
        if fmt is None:
            print("[]")
            return
        if "Config.Image" in fmt:
            image = os.environ.get("FAKE_DOCKER_IMAGE", "fake-image:test")
            if os.environ.get("FAKE_DOCKER_IMAGE_MISSING") == "1":
                fail("Error: No such image")
            print(image)
            return
        running = is_running()
        if "State.Health" in fmt and "State.Running" in fmt:
            print("%s %s" % ("true" if running else "false",
                             os.environ.get("FAKE_DOCKER_HEALTH", "healthy")))
            return
        if "State.Health" in fmt:
            health = os.environ.get("FAKE_DOCKER_HEALTH", "healthy")
            if health:
                print(health)
            return
        if "State.Running" in fmt:
            print("true" if running else "false")
            return
        print("[]")
        return
    if cmd == "stop":
        flags, values, positional = parse_flags(argv[1:])
        rc = int(os.environ.get("FAKE_DOCKER_STOP_RC", "0"))
        if rc != 0:
            fail("Error response from daemon: stop failed", rc)
        set_running(False)
        print(positional[-1] if positional else "")
        return
    if cmd == "start":
        flags, values, positional = parse_flags(argv[1:])
        marker = STATE / "start_failed_once"
        if os.environ.get("FAKE_DOCKER_START_FAIL_ONCE") == "1" and not marker.exists():
            STATE.mkdir(parents=True, exist_ok=True)
            marker.write_text("1")
            fail("Error response from daemon: start failed once", 1)
        rc = int(os.environ.get("FAKE_DOCKER_START_RC", "0"))
        if rc != 0:
            fail("Error response from daemon: start failed", rc)
        set_running(True)
        print(positional[-1] if positional else "")
        return
    if cmd == "image" or cmd == "volume":
        sub = argv[1] if len(argv) > 1 else ""
        flags, values, positional = parse_flags(argv[2:])
        if cmd == "image" and sub == "inspect":
            if os.environ.get("FAKE_DOCKER_IMAGE_MISSING") == "1":
                fail("Error: No such image")
            fmt = value_of(values, "-f", "--format", default="")
            if "Config.User" in fmt:
                print(os.environ.get("FAKE_DOCKER_USER", "10001:10001"))
            else:
                print("[]")
            return
        if cmd == "volume" and sub == "inspect":
            name = positional[-1] if positional else ""
            if not volume_dir(name).is_dir():
                fail("Error: No such volume: " + name)
            fmt = value_of(values, "-f", "--format", default="")
            if "Labels" in fmt:
                lf = volume_label_file(name)
                print(lf.read_text() if lf.exists() else "")
            else:
                print("[]")
            return
        if cmd == "volume" and sub == "create":
            name = positional[-1] if positional else ""
            label = value_of(values, "--label", default="")
        if not volume_dir(name).is_dir():
            volume_dir(name).mkdir(parents=True, exist_ok=True)
            if label:
                # Docker labels are key=value pairs; inspect --format
                # '{{index .Labels "key"}}' prints only the value.
                volume_label_file(name).write_text(label.split("=", 1)[1] if "=" in label else label)
            print(name)
            return
        fail("unsupported " + cmd + " " + sub)
    if cmd == "run":
        flags, values, positional = parse_flags(argv[1:])
        entrypoint = value_of(values, "--entrypoint")
        user = value_of(values, "--user", "-u")
        mounts = []
        for k, v in values:
            if k == "--mount":
                parts = dict(item.split("=", 1) for item in v.split(",") if "=" in item)
                mounts.append(parts)
            elif k == "-v":
                segs = v.split(":")
                if len(segs) >= 2:
                    mounts.append({"type": "volume", "source": segs[0], "target": segs[1]})
        if not positional:
            fail("run: missing image")
        image = positional[0]
        args = positional[1:]
        if entrypoint == "tar" or (args and args[0] == "czf"):
            mount = next((m for m in mounts if m.get("target") == "/data"), None)
            if not mount:
                fail("run tar: missing /data mount")
            src = volume_dir(mount["source"])
            if not src.is_dir():
                fail("run tar: no volume data")
            # macOS bsdtar otherwise injects AppleDouble "._." members for
            # xattrs on the directory, unlike the Linux tar inside a real
            # container.  Disable that so the export matches container tar.
            tar_env = dict(os.environ)
            tar_env["COPYFILE_DISABLE"] = "1"
            proc = subprocess.run(
                ["tar", "czf", "-", "-C", str(src), "."],
                env=tar_env,
            )
            sys.exit(proc.returncode)
        if entrypoint in ("sh", "/bin/sh") or "-ec" in args:
            script = ""
            rest = []
            if "-ec" in args:
                idx = args.index("-ec")
                script = args[idx + 1] if idx + 1 < len(args) else ""
                rest = args[idx + 2:]
            else:
                rest = args
            mode = "restore"
            name = ""
            for i, tok in enumerate(rest):
                if tok in ("restore", "verify"):
                    mode = tok
                    name = rest[i + 1] if i + 1 < len(rest) else ""
                    break
            bind = next((m for m in mounts if m.get("target") == "/restore"), None)
            vol = next((m for m in mounts if m.get("target") == "/data"), None)
            if not vol:
                fail("run sh: missing /data mount")
            if mode == "restore" and not bind:
                fail("run sh: missing /restore mount")
            stage = Path(bind["source"]) if bind else None
            dest = volume_dir(vol["source"])
            if mode == "restore":
                rc = int(os.environ.get("FAKE_DOCKER_RESTORE_RC", "0"))
                if rc:
                    fail("fake restore failed", rc)
                if not list(dest.iterdir()):
                    for item in stage.iterdir():
                        if item.is_file():
                            shutil.copyfile(item, dest / item.name)
                            os.chmod(dest / item.name, 0o750)
                else:
                    fail("run sh: volume not empty")
                src_file = stage / name
                if not src_file.exists():
                    fail("run sh: staged db missing: " + name)
                if not (dest / name).is_file():
                    fail("run sh: dest db missing: " + name)
                return
            if mode == "verify":
                rc = int(os.environ.get("FAKE_DOCKER_VERIFY_RC", "0"))
                if rc:
                    fail("fake verify failed", rc)
                db = dest / name
                if not db.is_file() or not db.stat().st_size:
                    fail("verify: missing or empty db")
                with open(db, "ab") as fh:
                    fh.write(b"")
                probe = dest / ".verify-probe"
                probe.write_text("ok")
                probe.unlink()
                return
            fail("unsupported run mode")
        fail("unsupported run invocation: " + json.dumps(argv))
    fail("unsupported docker command: " + cmd)


if __name__ == "__main__":
    log()
    main()
'''


def install_fake_docker(testcase: unittest.TestCase) -> tuple[Path, Path, Path, dict[str, str]]:
    """Create a fake docker CLI and state directory; return (bin, state, log, env)."""
    bin_dir = Path(testcase.root) / "fakebin"
    bin_dir.mkdir(exist_ok=True)
    docker = bin_dir / "docker"
    docker.write_text(FAKE_DOCKER_SOURCE, encoding="utf-8")
    docker.chmod(0o755)
    state = Path(testcase.root) / "docker-state"
    state.mkdir(exist_ok=True)
    (state / "running").write_text("true")
    (state / "volumes").mkdir(exist_ok=True)
    log = Path(testcase.root) / "docker.log"
    env = clean_env({"PATH": f"{bin_dir}{os.pathsep}{os.environ.get('PATH', '')}",
                     "FAKE_DOCKER_STATE": str(state),
                     "FAKE_DOCKER_LOG": str(log),
                     "FAKE_DOCKER_EXISTS": "1"})
    return bin_dir, state, log, env


def docker_calls(log: Path) -> list[list[str]]:
    if not log.exists():
        return []
    return [json.loads(line) for line in log.read_text(encoding="utf-8").splitlines() if line]


def summarize_calls(log: Path) -> list[str]:
    out = []
    for argv in docker_calls(log):
        if argv and argv[0] in ("stop", "start"):
            out.append(argv[0])
        elif len(argv) > 1 and argv[0] in ("image", "volume"):
            out.append(f"{argv[0]} {argv[1]}")
        else:
            out.append(argv[0] if argv else "")
    return out


# ---------------------------------------------------------------------------
# Base test case
# ---------------------------------------------------------------------------

class DeployTestCase(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory(prefix="np-restore-test-")
        self.addCleanup(self._tmp.cleanup)
        self.root = Path(self._tmp.name)
        self.src = self.root / "src"
        self.src.mkdir(mode=0o700)
        self.db_name = DB_NAME
        self.db_path = self.src / self.db_name
        create_valid_db(self.db_path)
        self.rows = dump_business_rows(self.db_path)
        self.ledger = dump_ledger(self.db_path)
        # Fake docker CLI for orchestration/volume/container tests.  Data
        # integrity validation always runs in the real Python/shell scripts.
        (
            self.fake_bin,
            self.docker_state,
            self.docker_log,
            self.fake_env,
        ) = install_fake_docker(self)

    def docker_env(self, **overrides: str) -> dict[str, str]:
        env = dict(self.fake_env)
        env.update({key: str(value) for key, value in overrides.items()})
        return env

    def docker_calls(self) -> list[list[str]]:
        return docker_calls(self.docker_log)

    def docker_call_names(self) -> list[str]:
        return summarize_calls(self.docker_log)

    def volume_data(self, name: str) -> Path:
        return self.docker_state / "volumes" / name / "data"

    def set_container_running(self, running: bool) -> None:
        (self.docker_state / "running").write_text("true" if running else "false")

    def container_running(self) -> bool:
        return (self.docker_state / "running").read_text().strip() == "true"

    def db_bytes(self, *, migration_count: int = 3, with_rows: bool = True, mutate=None) -> bytes:
        """Build a valid (or deliberately mutated) database and return its bytes."""
        path = self.root / f"gen-{uuid.uuid4().hex[:10]}" / DB_NAME
        create_valid_db(path, migration_count=migration_count, with_rows=with_rows, mutate=mutate)
        return path.read_bytes()

    # -- command helpers ---------------------------------------------------
    def run_backup(self, args, env=None):
        return run_cmd(["bash", str(BACKUP_SH), *map(str, args)], env=env)

    def run_restore(self, args, env=None):
        return run_cmd(["bash", str(RESTORE_SH), *map(str, args)], env=env)

    def run_check(self, *args, env=None):
        return run_cmd([sys.executable, "-B", str(CHECK_PY), *map(str, args)], env=env)

    def make_backup(self, *, src=None, out=None, name="backups", extra_args=(), env=None):
        src = src or self.src
        out = out or (self.root / name)
        proc = self.run_backup(["-d", str(src), "-o", str(out), *extra_args], env=env)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        archives = sorted(out.glob("*.tar.gz"))
        self.assertEqual(len(archives), 1, [p.name for p in out.glob("*")])
        return archives[0], out, proc

    def make_target(self, name="target", *, nonempty_file=False):
        target = self.root / name
        target.mkdir(mode=0o700)
        if nonempty_file:
            (target / "keep.txt").write_text("keep-me\n", encoding="utf-8")
        return target

    def make_existing_data_target(self, name="target"):
        target = self.root / name
        target.mkdir(mode=0o700)
        shutil.copyfile(self.db_path, target / self.db_name)
        os.chmod(target / self.db_name, 0o600)
        conn = sqlite3.connect(str(target / self.db_name))
        try:
            conn.execute('UPDATE "Option" SET value = ? WHERE key = ?', ("旧数据-应保留", "siteName"))
            conn.execute('INSERT INTO "Option" ("key","value") VALUES (?,?)', ("oldOnly", "yes"))
            conn.commit()
        finally:
            conn.close()
        return target

    def assert_rejected(self, proc, *fragments):
        self.assertNotEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        combined = proc.stdout + proc.stderr
        for fragment in fragments:
            self.assertIn(fragment, combined)
        self.assertNotIn("Traceback (most recent call last)", proc.stderr)


class SchemaContractTests(DeployTestCase):
    """check_sqlite.py dir: real schema/ledger/layout/durability rejection matrix."""

    def build_dir(self, mutate=None, *, name=None, migration_count=3, with_rows=True, raw=None, setup=None):
        directory = self.root / (name or f"case-{uuid.uuid4().hex[:8]}")
        directory.mkdir(mode=0o700)
        db = directory / DB_NAME
        if raw is not None:
            db.write_bytes(raw)
        else:
            create_valid_db(db, migration_count=migration_count, with_rows=with_rows, mutate=mutate)
        if setup is not None:
            setup(directory)
        return directory

    def check_dir(self, directory, extra=()):
        return self.run_check("dir", str(directory), *extra)

    # -- acceptance --------------------------------------------------------
    def test_accepts_current_schema_with_rows(self):
        directory = self.build_dir()
        proc = self.check_dir(directory)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        info = json.loads(proc.stdout)
        self.assertEqual(info["database"], DB_NAME)
        self.assertEqual(info["schema_version"], "current")
        self.assertEqual(info["migrations"], list(EXPECTED_MIGRATIONS))
        self.assertEqual(info["business_rows"], sum(len(rows) for rows in self.rows.values()))
        expected_counts = {table: len(rows) for table, rows in self.rows.items()}
        self.assertEqual(info["table_counts"], expected_counts)

    def test_accepts_two_migration_schema_with_rows(self):
        directory = self.build_dir(migration_count=2)
        proc = self.check_dir(directory)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        info = json.loads(proc.stdout)
        self.assertEqual(info["schema_version"], "current")
        self.assertEqual(info["migrations"], list(EXPECTED_MIGRATIONS[:2]))
        self.assertEqual(info["business_rows"], 13)

    def test_accepts_legacy_init_schema_with_rows(self):
        directory = self.build_dir(migration_count=1)
        proc = self.check_dir(directory)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        info = json.loads(proc.stdout)
        self.assertEqual(info["schema_version"], "historical-init")
        self.assertEqual(info["migrations"], [EXPECTED_MIGRATIONS[0]])
        self.assertNotIn("OAuthBinding", info["table_counts"])
        self.assertEqual(info["business_rows"], 11)

    def test_accepts_zero_byte_go_migrate_lock_sidecar(self):
        # The Go backend keeps a persistent zero-byte ``<db>.migrate.lock``
        # beside the SQLite database.  It is part of the real data directory
        # layout and must be validated as a 0-byte regular file while the DB
        # itself remains the only database file checked for schema/content.
        directory = self.build_dir(setup=lambda d: (d / LOCK_NAME).write_bytes(b""))
        proc = self.check_dir(directory)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        info = json.loads(proc.stdout)
        self.assertEqual(info["database"], DB_NAME)
        self.assertEqual(
            info["files"][LOCK_NAME],
            {"size": 0, "sha256": hashlib.sha256(b"").hexdigest()},
        )
        self.assertEqual(info["files"][DB_NAME]["size"], (directory / DB_NAME).stat().st_size)
        self.assertEqual(info["business_rows"], sum(len(rows) for rows in self.rows.values()))

    def test_accepts_go_migrate_lock_for_custom_expected_name(self):
        directory = self.root / "custom-lock-name"
        directory.mkdir(mode=0o700)
        shutil.copyfile(self.db_path, directory / "other.db")
        (directory / "other.db.migrate.lock").write_bytes(b"")
        proc = self.check_dir(directory, ("--expect-name", "other.db"))
        self.assertEqual(proc.returncode, 0, proc.stderr)
        info = json.loads(proc.stdout)
        self.assertEqual(info["database"], "other.db")
        self.assertEqual(info["files"]["other.db.migrate.lock"]["size"], 0)
        self.assertNotIn(LOCK_NAME, [path.name for path in directory.iterdir()])

    # -- forged / corrupt database bytes -----------------------------------
    def test_rejects_forged_sqlite_header(self):
        cases = {
            "magic_garbage": (
                b"SQLite format 3\x00" + b"not a database" * 20,
                "SQLite 页大小无效",
            ),
            "plausible_header_garbage_pages": (
                (lambda b: (
                    b.__setitem__(slice(0, 16), b"SQLite format 3\x00"),
                    b.__setitem__(slice(16, 18), (4096).to_bytes(2, "big")),
                    b.__setitem__(18, 1),
                    b.__setitem__(19, 1),
                    bytes(b),
                )[4])(bytearray(8192)),
                "完整性检查失败",
            ),
            "zero_header": (b"\x00" * 8192, "数据库文件头无效"),
        }
        for label, (blob, fragment) in cases.items():
            with self.subTest(label=label):
                directory = self.build_dir(raw=blob)
                self.assert_rejected(self.check_dir(directory), fragment)

    def test_rejects_corrupted_page(self):
        directory = self.build_dir()
        data = bytearray(self.db_path.read_bytes())
        page_size = int.from_bytes(data[16:18], "big")
        start = page_size  # second page; header page intact
        data[start:start + page_size] = b"\xa5" * page_size
        (directory / DB_NAME).write_bytes(bytes(data))
        self.assert_rejected(self.check_dir(directory), "完整性检查失败")

    def test_rejects_truncated_database(self):
        directory = self.build_dir()
        data = self.db_path.read_bytes()
        # Unaligned truncation is detected before opening SQLite.
        (directory / DB_NAME).write_bytes(data[:-77])
        self.assert_rejected(self.check_dir(directory), "截断")
        # Half-file truncation fails SQLite integrity/structure checks.
        (directory / DB_NAME).write_bytes(data[: len(data) // 2])
        self.assert_rejected(self.check_dir(directory), "完整性检查失败")

    def test_rejects_empty_database_file(self):
        directory = self.build_dir(raw=b"")
        self.assert_rejected(self.check_dir(directory), "数据库文件为空")

    # -- schema contract ---------------------------------------------------
    def test_rejects_missing_table(self):
        directory = self.build_dir(lambda conn: conn.execute('DROP TABLE "Option"'))
        self.assert_rejected(self.check_dir(directory), "缺少 NectarPush 必需表", "Option")

    def test_rejects_missing_column(self):
        directory = self.build_dir(
            lambda conn: conn.execute('ALTER TABLE "Webhook" DROP COLUMN "constructRule"')
        )
        self.assert_rejected(self.check_dir(directory), "缺少列", "constructRule")

    def test_rejects_extra_column(self):
        directory = self.build_dir(
            lambda conn: conn.execute('ALTER TABLE "Option" ADD COLUMN "extraCol" TEXT')
        )
        self.assert_rejected(self.check_dir(directory), "额外列", "extraCol")

    def test_rejects_extra_table_with_row(self):
        def mutate(conn):
            conn.execute('CREATE TABLE "ExtraTable" ("id" INTEGER PRIMARY KEY, "value" TEXT)')
            conn.execute('INSERT INTO "ExtraTable" VALUES (1, \'injected\')')

        directory = self.build_dir(mutate)
        self.assert_rejected(self.check_dir(directory), "额外表", "ExtraTable")

    def test_rejects_column_drift_on_all_eight_business_tables(self):
        renamed_columns = {
            "User": "displayName",
            "Channel": "description",
            "Message": "title",
            "MessageDelivery": "latencyMs",
            "Webhook": "targetChannel",
            "Option": "value",
            "EmailCode": "code",
            "OAuthBinding": "createdAt",
        }
        for table, column in renamed_columns.items():
            with self.subTest(table=table, column=column):
                def mutate(conn, table=table, column=column):
                    conn.execute(
                        f'ALTER TABLE "{table}" RENAME COLUMN "{column}" TO "{column}_drifted"'
                    )

                directory = self.build_dir(mutate)
                self.assert_rejected(
                    self.check_dir(directory),
                    "列不符合业务契约",
                    f"表 {table}",
                    "缺少列",
                    f"{column}_drifted",
                )

    def test_rejects_view_and_trigger_objects(self):
        for kind, sql in (
            ("view", 'CREATE VIEW "FakeView" AS SELECT 1 AS x'),
            (
                "trigger",
                'CREATE TRIGGER "FakeTrigger" AFTER INSERT ON "Option" '
                'BEGIN SELECT 1; END',
            ),
        ):
            with self.subTest(kind=kind):
                directory = self.build_dir(lambda conn, sql=sql: conn.execute(sql))
                self.assert_rejected(self.check_dir(directory), "不允许的对象类型")

    def test_rejects_index_drift(self):
        def mutate(conn):
            conn.execute('DROP INDEX "User_username_key"')
            conn.execute('CREATE INDEX "User_username_key" ON "User"("email")')

        directory = self.build_dir(mutate)
        self.assert_rejected(
            self.check_dir(directory), "索引", "User_username_key", "不符合业务契约"
        )

    def test_rejects_foreign_key_drift(self):
        def mutate(conn):
            conn.execute("PRAGMA foreign_keys = OFF")
            conn.execute('DROP TABLE "Webhook"')
            conn.execute(
                'CREATE TABLE "Webhook" ('
                '"id" INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT, '
                '"ownerId" INTEGER NOT NULL, "name" TEXT NOT NULL, "link" TEXT NOT NULL, '
                '"targetChannel" TEXT NOT NULL, "enabled" BOOLEAN NOT NULL DEFAULT true, '
                '"extractRule" TEXT NOT NULL DEFAULT \'{}\', '
                '"constructRule" TEXT NOT NULL DEFAULT \'{}\', '
                '"createdAt" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)'
            )
            conn.execute(
                'CREATE UNIQUE INDEX "Webhook_link_key" ON "Webhook"("link")'
            )
            conn.execute(
                'CREATE UNIQUE INDEX "Webhook_ownerId_name_key" ON "Webhook"("ownerId","name")'
            )

        directory = self.build_dir(mutate)
        self.assert_rejected(self.check_dir(directory), "外键不符合业务契约")

    def test_rejects_empty_business_rows(self):
        directory = self.build_dir(with_rows=False)
        self.assert_rejected(self.check_dir(directory), "业务表合计行数为 0")

    def test_rejects_broken_foreign_key(self):
        def mutate(conn):
            conn.commit()
            conn.execute("PRAGMA foreign_keys = OFF")
            conn.execute(
                'INSERT INTO "MessageDelivery" '
                '("id","messageId","channelId","channelName","status","latencyMs","error","createdAt") '
                "VALUES (999, 999, NULL, 'ghost', 'failed', 1, NULL, '2026-01-09 00:00:00')"
            )

        directory = self.build_dir(mutate)
        proc = self.check_dir(directory)
        self.assert_rejected(proc, "外键")

    # -- migration ledger --------------------------------------------------
    def test_rejects_unknown_migration_version(self):
        directory = self.build_dir(
            lambda conn: conn.execute(
                'UPDATE "_prisma_migrations" SET "migration_name"=? '
                'WHERE "migration_name"=?',
                ("20991231235959_future", EXPECTED_MIGRATIONS[-1]),
            )
        )
        self.assert_rejected(
            self.check_dir(directory), "未知迁移版本", "20991231235959_future"
        )

    def test_rejects_duplicate_migration_row(self):
        def mutate(conn):
            conn.execute(
                'UPDATE "_prisma_migrations" SET "migration_name"=? '
                'WHERE "migration_name"=?',
                (EXPECTED_MIGRATIONS[0], EXPECTED_MIGRATIONS[1]),
            )

        directory = self.build_dir(mutate)
        self.assert_rejected(self.check_dir(directory), "重复迁移记录", EXPECTED_MIGRATIONS[0])

    def test_rejects_too_many_ledger_rows(self):
        def mutate(conn):
            conn.execute(
                'INSERT INTO "_prisma_migrations" '
                '("id","checksum","finished_at","migration_name","logs","rolled_back_at",'
                '"started_at","applied_steps_count") VALUES (?,?,?,?,?,?,?,?)',
                (
                    "44444444-4444-4444-8444-444444444444",
                    _migration_checksum(MIGRATION_FILES[0]),
                    1767000001999,
                    EXPECTED_MIGRATIONS[0],
                    None,
                    None,
                    1767000000999,
                    1,
                ),
            )

        # The row-count guard fires before per-row duplicate detection.
        directory = self.build_dir(mutate)
        proc = self.check_dir(directory)
        self.assert_rejected(proc, "超过已知")

    def test_rejects_invalid_migration_id(self):
        def mutate(conn):
            conn.execute('DROP TABLE "_prisma_migrations"')
            conn.execute(LEDGER_DDL)
            for index, migration in enumerate(MIGRATION_FILES):
                conn.execute(
                    'INSERT INTO "_prisma_migrations" '
                    '("id","checksum","finished_at","migration_name","logs","rolled_back_at",'
                    '"started_at","applied_steps_count") VALUES (?,?,?,?,?,?,?,?)',
                    (
                        "not-a-uuid" if index == 0 else LEDGER_IDS[index],
                        _migration_checksum(migration),
                        1767000001000 + index,
                        migration.stem,
                        None,
                        None,
                        1767000000000 + index,
                        1,
                    ),
                )

        directory = self.build_dir(mutate)
        self.assert_rejected(self.check_dir(directory), "不是有效 UUID")

    def test_rejects_bad_migration_checksum(self):
        def mutate(conn):
            conn.execute(
                'UPDATE "_prisma_migrations" SET "checksum"=? WHERE "migration_name"=?',
                ("0" * 64, EXPECTED_MIGRATIONS[0]),
            )

        directory = self.build_dir(mutate)
        self.assert_rejected(self.check_dir(directory), "checksum 与已知迁移文件不符")

    def test_rejects_missing_ledger_table(self):
        directory = self.build_dir(lambda conn: conn.execute('DROP TABLE "_prisma_migrations"'))
        self.assert_rejected(self.check_dir(directory), "缺少迁移账本 _prisma_migrations")

    def test_rejects_empty_ledger_table(self):
        directory = self.build_dir(lambda conn: conn.execute('DELETE FROM "_prisma_migrations"'))
        self.assert_rejected(self.check_dir(directory), "迁移账本为空")

    def test_rejects_incomplete_or_rolled_back_migrations(self):
        cases = {
            "rolled_back": (
                'UPDATE "_prisma_migrations" SET "rolled_back_at"=? WHERE "migration_name"=?',
                (1767000000001, EXPECTED_MIGRATIONS[0]),
                "已回滚迁移",
            ),
            "null_finished_at": (
                'UPDATE "_prisma_migrations" SET "finished_at"=NULL WHERE "migration_name"=?',
                (EXPECTED_MIGRATIONS[0],),
                "时间戳必须为整数毫秒值",
            ),
            "text_timestamp": (
                'UPDATE "_prisma_migrations" SET "started_at"=? WHERE "migration_name"=?',
                ("yesterday", EXPECTED_MIGRATIONS[0]),
                "时间戳必须为整数毫秒值",
            ),
            "finished_before_started": (
                'UPDATE "_prisma_migrations" SET "finished_at"=1 WHERE "migration_name"=?',
                (EXPECTED_MIGRATIONS[0],),
                "finished_at < started_at",
            ),
            "logs_not_empty": (
                'UPDATE "_prisma_migrations" SET "logs"=? WHERE "migration_name"=?',
                ("host crashed mid-migration", EXPECTED_MIGRATIONS[0]),
                "非空 logs",
            ),
            "steps_not_one": (
                'UPDATE "_prisma_migrations" SET "applied_steps_count"=0 WHERE "migration_name"=?',
                (EXPECTED_MIGRATIONS[0],),
                "applied_steps_count 必须为 1",
            ),
            "ledger_gap": (
                'DELETE FROM "_prisma_migrations" WHERE "migration_name"=?',
                (EXPECTED_MIGRATIONS[1],),
                "未知迁移版本",
            ),
        }
        for label, (sql, params, fragment) in cases.items():
            with self.subTest(label=label):
                def mutate(conn, sql=sql, params=params):
                    conn.execute(sql, params)

                directory = self.build_dir(mutate)
                self.assert_rejected(self.check_dir(directory), fragment)

    # -- data directory layout / database identity -------------------------
    def test_rejects_wrong_database_filename(self):
        directory = self.root / "wrong-name"
        directory.mkdir()
        shutil.copyfile(self.db_path, directory / "other.db")
        self.assert_rejected(self.check_dir(directory), "other.db")

    def test_rejects_second_database_file(self):
        directory = self.build_dir()
        # Copy a valid DB under another SQLite-looking filename.
        shutil.copyfile(self.db_path, directory / "shadow.db")
        self.assert_rejected(self.check_dir(directory), "shadow.db")

    def test_rejects_unknown_file_sidecar(self):
        directory = self.build_dir()
        (directory / "notes.txt").write_text("hello", encoding="utf-8")
        self.assert_rejected(self.check_dir(directory), "notes.txt")

    def test_rejects_invalid_go_migrate_lock_sidecar(self):
        with self.subTest(case="non-zero_lock"):
            directory = self.build_dir(setup=lambda d: (d / LOCK_NAME).write_bytes(b"x"))
            self.assert_rejected(
                self.check_dir(directory),
                "Go 迁移锁侧车文件必须为 0 字节",
                LOCK_NAME,
            )
        with self.subTest(case="wrong_lock_name"):
            directory = self.build_dir(
                setup=lambda d: (d / "other.db.migrate.lock").write_bytes(b"")
            )
            self.assert_rejected(
                self.check_dir(directory),
                "额外条目",
                "other.db.migrate.lock",
            )
        with self.subTest(case="symlink_lock"):
            directory = self.build_dir()
            os.symlink(self.db_path, directory / LOCK_NAME)
            self.assert_rejected(self.check_dir(directory), "符号链接", LOCK_NAME)
        with self.subTest(case="directory_lock"):
            directory = self.build_dir(setup=lambda d: (d / LOCK_NAME).mkdir())
            self.assert_rejected(self.check_dir(directory), "子目录", LOCK_NAME)

    def test_rejects_subdirectory_and_symlink_layout(self):
        directory = self.build_dir()
        (directory / "nested").mkdir()
        self.assert_rejected(self.check_dir(directory), "子目录", "nested")

        directory2 = self.root / "symlink-layout"
        directory2.mkdir()
        os.symlink(self.db_path, directory2 / DB_NAME)
        self.assert_rejected(self.check_dir(directory2), "符号链接")

    def test_rejects_missing_directory_and_file_path(self):
        missing = self.root / "does-not-exist"
        self.assert_rejected(self.check_dir(missing), "不存在")
        file_path = self.root / "not-a-dir"
        file_path.write_text("x", encoding="utf-8")
        self.assert_rejected(self.check_dir(file_path), "不是目录")
        symlink_path = self.root / "data-link"
        os.symlink(self.src, symlink_path)
        self.assert_rejected(self.check_dir(symlink_path), "符号链接")

    def test_rejects_bad_expected_name_and_case_mismatch(self):
        directory = self.build_dir()
        for bad_name, fragment in (
            ("../evil.db", "路径分隔符"),
            ("sub/evil.db", "路径分隔符"),
            (".hidden.db", "开头"),
            ("-leading.db", "开头"),
            ("", "不能为空"),
        ):
            with self.subTest(name=bad_name):
                self.assert_rejected(
                    self.check_dir(directory, (f"--expect-name={bad_name}",)), fragment
                )
        self.assert_rejected(
            self.check_dir(directory, ("--expect-name", "Nectarpush.db")),
            "Nectarpush.db",
        )

    def test_rejects_conflicting_url_and_expect_name(self):
        directory = self.build_dir()
        self.assert_rejected(
            self.check_dir(
                directory,
                (
                    "--database-url",
                    f"file:{self.src}/{DB_NAME}",
                    "--expect-name",
                    "other.db",
                ),
            ),
            "冲突",
        )

    def test_rejects_remote_or_relative_database_url(self):
        directory = self.build_dir()
        for url, fragment in (
            ("mysql://user:pass@db.internal:3306/app", "拒绝远端或非 SQLite 数据库配置"),
            ("file://remotehost/tmp/nectarpush.db", "拒绝远端或非本地 file: 主机"),
            ("file:relative/nectarpush.db", "必须是绝对路径"),
            ("relative/nectarpush.db", "拒绝相对路径"),
            ("file:/data/sub/../nectarpush.db", ".."),
        ):
            with self.subTest(url=url):
                self.assert_rejected(
                    self.check_dir(directory, ("--database-url", url)), fragment
                )

    def test_rejects_mount_mismatch(self):
        directory = self.build_dir()
        proc = self.check_dir(
            directory,
            (
                "--strict-mount",
                "--mode",
                "dir",
                "--database-url",
                "file:/srv/other-data/nectarpush.db",
            ),
        )
        self.assert_rejected(proc, "不匹配", "挂载错位")


class BackupScriptTests(DeployTestCase):
    def test_backup_directory_success_outputs_archive_and_roundtrip(self):
        src_hash = file_sha256(self.db_path)
        archive, out, proc = self.make_backup()
        self.assertEqual(proc.returncode, 0, proc.stderr)
        lines = [line for line in proc.stdout.splitlines() if line.strip()]
        self.assertEqual(len(lines), 3, proc.stdout)
        self.assertEqual(lines[0], str(archive))
        self.assertIn("备份完成", lines[1])
        self.assertIn(archive.name, lines[1])
        self.assertTrue(lines[2].startswith("sha256："), lines[2])
        self.assertEqual(file_sha256(archive), lines[2].split("：", 1)[1].strip())
        self.assertEqual(stat.S_IMODE(archive.stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(out.stat().st_mode), 0o700)
        self.assertEqual(file_sha256(self.db_path), src_hash)
        self.assertEqual([path.name for path in out.iterdir()], [archive.name])
        check = self.run_check("archive", str(archive))
        self.assertEqual(check.returncode, 0, check.stderr)
        info = json.loads(check.stdout)
        self.assertEqual(info["business_rows"], sum(len(rows) for rows in self.rows.values()))
        self.assertEqual(info["table_counts"], {name: len(rows) for name, rows in self.rows.items()})
        self.assertEqual(info["migrations"], list(EXPECTED_MIGRATIONS))
        target = self.make_target("restore-target")
        archive_hash = file_sha256(archive)
        restore = self.run_restore(["-d", str(target), str(archive)])
        self.assertEqual(restore.returncode, 0, restore.stderr)
        self.assertEqual(file_sha256(archive), archive_hash)
        self.assertEqual(dump_business_rows(target / DB_NAME), self.rows)
        self.assertEqual(dump_ledger(target / DB_NAME), self.ledger)
        self.assertEqual([path.name for path in target.iterdir()], [DB_NAME])

    def test_backup_directory_with_go_migrate_lock_roundtrip(self):
        lock_path = self.src / LOCK_NAME
        lock_path.write_bytes(b"")
        os.chmod(lock_path, 0o600)
        src_hash = file_sha256(self.db_path)
        archive, out, proc = self.make_backup(name="backups-with-lock")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(file_sha256(self.db_path), src_hash)
        self.assertEqual(lock_path.read_bytes(), b"")
        self.assertEqual(stat.S_IMODE(lock_path.stat().st_mode), 0o600)
        check = self.run_check("archive", str(archive))
        self.assertEqual(check.returncode, 0, check.stderr)
        info = json.loads(check.stdout)
        self.assertEqual(info["database"], DB_NAME)
        self.assertEqual(
            info["files"][LOCK_NAME],
            {"size": 0, "sha256": hashlib.sha256(b"").hexdigest()},
        )
        self.assertEqual(info["business_rows"], sum(len(rows) for rows in self.rows.values()))
        with tarfile.open(archive, "r:gz") as tar:
            names = tar.getnames()
        self.assertTrue(any(Path(name).name == LOCK_NAME for name in names), names)
        target = self.make_target("lock-restore-target")
        restore = self.run_restore(["-d", str(target), str(archive)])
        self.assertEqual(restore.returncode, 0, restore.stderr)
        result = json.loads(restore.stdout)
        self.assertEqual(result["database"], DB_NAME)
        self.assertEqual(
            result["files"][LOCK_NAME],
            {"size": 0, "sha256": hashlib.sha256(b"").hexdigest()},
        )
        self.assertEqual(sorted(p.name for p in target.iterdir()), sorted([DB_NAME, LOCK_NAME]))
        self.assertEqual((target / LOCK_NAME).read_bytes(), b"")
        self.assertEqual(stat.S_IMODE((target / LOCK_NAME).stat().st_mode), 0o600)
        self.assertEqual(dump_business_rows(target / DB_NAME), self.rows)
        self.assertEqual(dump_ledger(target / DB_NAME), self.ledger)

    def test_backup_rejects_invalid_migrate_lock_without_archive(self):
        def non_zero(directory):
            (directory / LOCK_NAME).write_bytes(b"x")

        def wrong_name(directory):
            (directory / "other.db.migrate.lock").write_bytes(b"")

        def symlink_lock(directory):
            os.symlink(self.db_path, directory / LOCK_NAME)

        def directory_lock(directory):
            (directory / LOCK_NAME).mkdir()

        cases = (
            ("non_zero", non_zero, ("Go 迁移锁侧车文件必须为 0 字节", LOCK_NAME)),
            ("wrong_name", wrong_name, ("额外条目", "other.db.migrate.lock")),
            ("symlink", symlink_lock, ("符号链接", LOCK_NAME)),
            ("directory", directory_lock, ("子目录", LOCK_NAME)),
        )
        for label, setup, fragments in cases:
            with self.subTest(case=label):
                src = self.root / f"lock-src-{label}"
                src.mkdir(mode=0o700)
                create_valid_db(src / DB_NAME)
                setup(src)
                out = self.root / f"lock-out-{label}"
                proc = self.run_backup(["-d", str(src), "-o", str(out)])
                self.assert_rejected(proc, *fragments)
                self.assertEqual(list(out.glob("*.tar.gz")), [])

    def test_backup_accepts_env_variables_and_long_options(self):
        out_env = self.root / "env-out"
        archive = self._single_archive(
            self.run_backup(
                [],
                env=clean_env(
                    {"NP_DATA_DIR": str(self.src), "NP_BACKUP_ROOT": str(out_env)}
                ),
            ),
            out_env,
        )
        self.assertEqual(dump_business_rows(self.src / DB_NAME), self.rows)
        self.assertTrue(archive.name.startswith("nectarpush-"))
        self.assertTrue(archive.name.endswith(".tar.gz"))
        out_legacy = self.root / "legacy-out"
        self._single_archive(
            self.run_backup(
                [],
                env=clean_env(
                    {"NP_DATA": str(self.src), "NP_BACKUP_DIR": str(out_legacy)}
                ),
            ),
            out_legacy,
        )
        out_long = self.root / "long-out"
        self._single_archive(
            self.run_backup(
                [
                    "--data-dir",
                    str(self.src),
                    "--out",
                    str(out_long),
                    "--database-url",
                    f"file:{self.src}/{DB_NAME}",
                    "--expect-name",
                    DB_NAME,
                ]
            ),
            out_long,
        )
        # -d/-o short options and explicit --mode=backup style are covered by make_backup.
        self.assertFalse((out_env / "unexpected").exists())

    def _single_archive(self, proc, out):
        self.assertEqual(proc.returncode, 0, proc.stderr)
        archives = sorted(out.glob("*.tar.gz"))
        self.assertEqual(len(archives), 1, list(out.iterdir()))
        return archives[0]

    def test_backup_rejects_invalid_sources_and_layouts_without_publishing(self):
        # Missing source directory.
        out = self.root / "out-missing"
        proc = self.run_backup(["-d", str(self.root / "missing-src"), "-o", str(out)])
        self.assert_rejected(proc, "数据目录不存在")
        self.assertFalse(out.exists())
        # Source is a file.
        src_file = self.root / "file-src"
        src_file.write_text("not a dir")
        proc = self.run_backup(["-d", str(src_file), "-o", str(out)])
        self.assert_rejected(proc, "数据目录不存在")
        # Source is a symlink.
        link = self.root / "link-src"
        link.symlink_to(self.src)
        proc = self.run_backup(["-d", str(link), "-o", str(out)])
        self.assert_rejected(proc, "拒绝把符号链接作为数据目录")
        # Empty source directory.
        empty = self.root / "empty-src"
        empty.mkdir()
        out_empty = self.root / "out-empty"
        proc = self.run_backup(["-d", str(empty), "-o", str(out_empty)])
        self.assert_rejected(proc, "数据目录未通过严格校验", "未找到配置期望的数据库文件")
        self.assertEqual(list(out_empty.iterdir()), [])
        # Extra file: must fail before ever stopping the container.
        (self.src / "notes.txt").write_text("unexpected")
        out_extra = self.root / "out-extra"
        proc = self.run_backup(
            ["-d", str(self.src), "-o", str(out_extra), "--container", "nectarpush-test"],
            env=self.docker_env(),
        )
        self.assert_rejected(proc, "数据目录未通过严格校验", "额外")
        self.assertEqual(self.docker_calls(), [])
        self.assertTrue(self.container_running())
        self.assertEqual(list(out_extra.iterdir()), [])
        (self.src / "notes.txt").unlink()
        # Extra table in the source database.
        bad_src = self.root / "extra-table-src"
        bad_src.mkdir()
        create_valid_db(
            bad_src / DB_NAME,
            mutate=lambda conn: conn.execute(
                'CREATE TABLE "ExtraTable" (id INTEGER PRIMARY KEY)'
            ),
        )
        out_bad = self.root / "out-bad-src"
        proc = self.run_backup(["-d", str(bad_src), "-o", str(out_bad)])
        self.assert_rejected(proc, "数据目录未通过严格校验", "额外表", "ExtraTable")
        self.assertEqual(list(out_bad.iterdir()), [])
        # Forged SQLite header.
        forge_src = self.root / "forge-src"
        forge_src.mkdir()
        (forge_src / DB_NAME).write_bytes(b"SQLite format 3\x00" + b"junk" * 100)
        out_forge = self.root / "out-forge-src"
        proc = self.run_backup(["-d", str(forge_src), "-o", str(out_forge)])
        self.assert_rejected(proc, "数据目录未通过严格校验", "SQLite")
        self.assertEqual(list(out_forge.iterdir()), [])
        # Source layout with extra sidecar-like file is also strict.
        (self.src / "stray.db").write_bytes(b"x")
        out_stray = self.root / "out-stray"
        proc = self.run_backup(["-d", str(self.src), "-o", str(out_stray)])
        self.assert_rejected(proc, "数据目录未通过严格校验", "额外")
        (self.src / "stray.db").unlink()

    def test_backup_rejects_wrong_schema_and_unversioned_sources(self):
        cases = (
            (
                "missing_table",
                "缺少 NectarPush 必需表",
                "Option",
                lambda conn: conn.execute('DROP TABLE "Option"'),
            ),
            (
                "missing_column",
                "缺少列",
                "constructRule",
                lambda conn: conn.execute('ALTER TABLE "Webhook" DROP COLUMN "constructRule"'),
            ),
            (
                "unknown_migration",
                "未知迁移版本",
                "20990101000000_future_unknown",
                lambda conn: conn.execute(
                    'UPDATE "_prisma_migrations" SET "migration_name" = ?',
                    ("20990101000000_future_unknown",),
                ),
            ),
            (
                "extra_table",
                "额外表",
                "RogueTable",
                lambda conn: conn.execute(
                    'CREATE TABLE "RogueTable" (id INTEGER PRIMARY KEY)'
                ),
            ),
        )
        for label, first, second, mutate in cases:
            with self.subTest(case=label):
                src = self.root / f"schema-src-{label}"
                src.mkdir()
                create_valid_db(src / DB_NAME, mutate=mutate)
                out = self.root / f"out-schema-{label}"
                proc = self.run_backup(["-d", str(src), "-o", str(out)])
                self.assert_rejected(proc, "数据目录未通过严格校验", first, second)
                self.assertEqual(list(out.iterdir()), [])
                self.assertEqual([p.name for p in out.glob(".np-backup-*")], [])
        # A structurally valid schema with zero business rows is not a usable backup.
        src = self.root / "empty-rows-src"
        src.mkdir()
        create_valid_db(src / DB_NAME, with_rows=False)
        out = self.root / "out-empty-rows"
        proc = self.run_backup(["-d", str(src), "-o", str(out)])
        self.assert_rejected(proc, "数据目录未通过严格校验", "业务表合计行数为 0")
        self.assertEqual(list(out.iterdir()), [])

    def test_backup_validates_database_identity(self):
        out = self.root / "out-identity"
        # Comparing the mounted path with the actual data directory catches mount mistakes.
        proc = self.run_backup(
            [
                "-d",
                str(self.src),
                "-o",
                str(out),
                "--database-url",
                "file:/srv/other-data/nectarpush.db",
            ]
        )
        self.assert_rejected(proc, "数据目录未通过严格校验", "挂载错位", "不匹配")
        # Remote DB URLs are rejected up front, not guessed.
        proc = self.run_backup(
            [
                "-d",
                str(self.src),
                "-o",
                str(out),
                "--database-url",
                "mysql://user:pass@db:3306/app",
            ]
        )
        self.assert_rejected(proc, "DATABASE_URL", "远端 MySQL/PostgreSQL")
        self.assertEqual(list(out.glob("*.tar.gz")), [])
        # Options that contradict each other are configuration errors.
        proc = self.run_backup(
            [
                "-d",
                str(self.src),
                "-o",
                str(out),
                "--database-url",
                "file:/srv/data/nectarpush.db",
                "--expect-name",
                "other.db",
            ]
        )
        self.assert_rejected(proc, "数据库身份配置无效", "冲突")
        # Expected name is checked against the real file on disk.
        proc = self.run_backup(
            [
                "-d",
                str(self.src),
                "-o",
                str(out),
                "--database-url",
                "file:/srv/data/other.db",
                "--expect-name",
                "other.db",
            ]
        )
        self.assert_rejected(proc, "数据目录未通过严格校验", "other.db")
        # Invalid file names / remote file hosts are configuration errors.
        proc = self.run_backup(
            ["-d", str(self.src), "-o", str(out), "--expect-name", "../evil.db"]
        )
        self.assert_rejected(proc, "数据库身份配置无效")
        proc = self.run_backup(
            [
                "-d",
                str(self.src),
                "-o",
                str(out),
                "--database-url",
                "file://remotehost/tmp/nectarpush.db",
            ]
        )
        self.assert_rejected(proc, "数据库身份配置无效", "拒绝远端或非本地 file: 主机")
        self.assertEqual(list(out.glob("*.tar.gz")), [])

    def test_backup_rejects_unsafe_output_roots_and_relative_paths(self):
        # Relative output root.
        proc = self.run_backup(["-d", str(self.src), "-o", "relative-out"])
        self.assert_rejected(proc, "备份输出根目录必须是绝对路径")
        # Output equal to / nested inside the data directory: never create it.
        for out in (self.src, self.src / "backups"):
            with self.subTest(out=str(out)):
                proc = self.run_backup(["-d", str(self.src), "-o", str(out)])
                self.assert_rejected(proc, "不能等于或位于数据目录内")
                self.assertFalse((self.src / "backups").exists())
                self.assertEqual([p.name for p in self.src.iterdir()], [DB_NAME])
        # Relative data directory.
        proc = self.run_backup(["-d", "relative-src", "-o", str(self.root / "rel-out")])
        self.assert_rejected(proc, "数据目录必须是绝对路径")
        # Output root that is a file.
        out_file = self.root / "out-file"
        out_file.write_text("keep-me")
        proc = self.run_backup(["-d", str(self.src), "-o", str(out_file)])
        self.assert_rejected(proc, "备份输出根目录必须是真实目录")
        self.assertEqual(out_file.read_text(), "keep-me")
        # Output root that is a symlink to a directory.
        real_out = self.root / "real-out"
        real_out.mkdir()
        link_out = self.root / "out-link"
        link_out.symlink_to(real_out)
        proc = self.run_backup(["-d", str(self.src), "-o", str(link_out)])
        self.assert_rejected(proc, "备份输出根目录必须是真实目录")
        self.assertEqual(list(real_out.iterdir()), [])
    def test_backup_help_and_usage_errors(self):
        help_proc = self.run_backup(["--help"])
        self.assertEqual(help_proc.returncode, 0, help_proc.stderr)
        self.assertIn("用法:", help_proc.stdout)
        self.assertIn("NP_DATA_DIR", help_proc.stdout)
        cases = (
            (["-d", str(self.src)], "必须通过 -o/--out"),
            (["-d", str(self.src), "-v", "vol", "-o", str(self.root / "o")], "不能同时指定数据目录"),
            (["-o", str(self.root / "o")], "必须指定数据来源"),
            (["-d", str(self.src), "-o", str(self.root / "o"), "--nope"], "未知选项"),
            (["-d", str(self.src), "-o", str(self.root / "o"), "extra"], "不接受位置参数"),
            (["-d"], "需要参数"),
        )
        for args, fragment in cases:
            with self.subTest(args=args):
                proc = self.run_backup(args)
                self.assertEqual(proc.returncode, 2, proc.stderr)
                self.assertIn(fragment, proc.stderr)
                self.assertNotIn("Traceback", proc.stderr)
        out = self.root / "o"
        self.assertFalse(out.exists())

    def test_backup_stops_and_restarts_running_container(self):
        out = self.root / "out-container"
        proc = self.run_backup(
            [
                "-d",
                str(self.src),
                "-o",
                str(out),
                "--container",
                "nectarpush-test",
            ],
            env=self.docker_env(),
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("已停止容器 nectarpush-test 以保证备份一致性", proc.stderr)
        self.assertIn("容器 nectarpush-test 已恢复运行", proc.stderr)
        calls = self.docker_calls()
        self.assertIn(["stop", "-t", "-1", "nectarpush-test"], calls)
        names = self.docker_call_names()
        self.assertLess(names.index("stop"), names.index("start"))
        self.assertGreaterEqual(names.count("inspect"), 3)
        self.assertTrue(self.container_running())
        archives = sorted(out.glob("*.tar.gz"))
        self.assertEqual(len(archives), 1)
        check = self.run_check("archive", str(archives[0]))
        self.assertEqual(check.returncode, 0, check.stderr)
        self.assertEqual(json.loads(check.stdout)["migrations"], list(EXPECTED_MIGRATIONS))

    def test_backup_invalid_data_never_stops_container(self):
        (self.src / "unexpected").write_text("x")
        out = self.root / "out-invalid-container"
        proc = self.run_backup(
            [
                "-d",
                str(self.src),
                "-o",
                str(out),
                "--container",
                "nectarpush-test",
            ],
            env=self.docker_env(),
        )
        self.assert_rejected(proc, "数据目录未通过严格校验", "未停止任何服务")
        self.assertEqual(self.docker_calls(), [])
        self.assertTrue(self.container_running())
        self.assertEqual(list(out.iterdir()), [])

    def test_backup_already_stopped_container_is_left_stopped(self):
        self.set_container_running(False)
        out = self.root / "out-stopped"
        proc = self.run_backup(
            [
                "-d",
                str(self.src),
                "-o",
                str(out),
                "--container",
                "nectarpush-test",
            ],
            env=self.docker_env(),
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("原本已停止，保持停止状态", proc.stderr)
        names = self.docker_call_names()
        self.assertNotIn("stop", names)
        self.assertNotIn("start", names)
        self.assertFalse(self.container_running())
        self.assertEqual(len(list(out.glob("*.tar.gz"))), 1)

    def test_backup_restart_failure_does_not_publish_archive(self):
        out = self.root / "out-restart-fail"
        proc = self.run_backup(
            [
                "-d",
                str(self.src),
                "-o",
                str(out),
                "--container",
                "nectarpush-test",
            ],
            env=self.docker_env(FAKE_DOCKER_START_RC="1"),
        )
        self.assert_rejected(proc, "未能重新启动")
        self.assertEqual(list(out.iterdir()), [])
        self.assertFalse(self.container_running())
        names = self.docker_call_names()
        self.assertIn("stop", names)
        self.assertIn("start", names)

    def test_backup_volume_exports_and_validates_via_docker(self):
        volume = self.volume_data("npdata")
        volume.mkdir(parents=True)
        shutil.copyfile(self.db_path, volume / DB_NAME)
        (volume / LOCK_NAME).write_bytes(b"")
        out = self.root / "out-volume"
        proc = self.run_backup(
            [
                "-v",
                "npdata",
                "-o",
                str(out),
                "--image",
                "ghcr.io/leunghope/nectarpush:v1",
            ],
            env=self.docker_env(),
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        archive = sorted(out.glob("*.tar.gz"))[0]
        calls = self.docker_calls()
        export = [call for call in calls if call[0] == "run"][0]
        self.assertIn("--entrypoint", export)
        self.assertIn("tar", export)
        user_index = export.index("--user")
        self.assertEqual(export[user_index + 1], "0:0")
        network_index = export.index("--network")
        self.assertEqual(export[network_index + 1], "none")
        self.assertIn("npdata:/data:ro", export)
        self.assertIn("ghcr.io/leunghope/nectarpush:v1", export)
        self.assertIn(["volume", "inspect", "npdata"], calls)
        check = self.run_check("archive", str(archive))
        self.assertEqual(check.returncode, 0, check.stderr)
        info = json.loads(check.stdout)
        self.assertEqual(info["files"][LOCK_NAME]["size"], 0)
        target = self.make_target("volume-backup-restore")
        restore = self.run_restore(["-d", str(target), str(archive)])
        self.assertEqual(restore.returncode, 0, restore.stderr)
        self.assertEqual(dump_business_rows(target / DB_NAME), self.rows)
        self.assertEqual(dump_ledger(target / DB_NAME), self.ledger)
        self.assertEqual(sorted(p.name for p in target.iterdir()), sorted([DB_NAME, LOCK_NAME]))
        self.assertEqual((target / LOCK_NAME).read_bytes(), b"")

    def test_backup_volume_can_infer_image_from_container(self):
        volume = self.volume_data("npdata_infer")
        volume.mkdir(parents=True)
        shutil.copyfile(self.db_path, volume / DB_NAME)
        out = self.root / "out-volume-infer"
        proc = self.run_backup(
            ["-v", "npdata_infer", "-o", str(out), "--container", "nectarpush-test"],
            env=self.docker_env(FAKE_DOCKER_IMAGE="ghcr.io/leunghope/nectarpush:v9"),
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        calls = self.docker_calls()
        self.assertTrue(
            any(call[:2] == ["image", "inspect"] and "ghcr.io/leunghope/nectarpush:v9" in call for call in calls)
        )
        export = [call for call in calls if call[0] == "run"][0]
        self.assertIn("ghcr.io/leunghope/nectarpush:v9", export)
        names = self.docker_call_names()
        self.assertLess(names.index("stop"), names.index("start"))
        self.assertTrue(self.container_running())
        self.assertEqual(len(list(out.glob("*.tar.gz"))), 1)

    def test_backup_volume_errors_are_explicit(self):
        volume = self.volume_data("volok")
        volume.mkdir(parents=True)
        shutil.copyfile(self.db_path, volume / DB_NAME)
        # Even /usr/bin can contain Docker on CI. Expose only the tools needed
        # before the missing-Docker check and by the backup cleanup trap.
        no_docker = self.root / "bin-without-docker"
        no_docker.mkdir()
        for tool in ("bash", "dirname", "mkdir", "tr", "date", "mktemp", "chmod", "rm"):
            executable = shutil.which(tool)
            self.assertIsNotNone(executable, f"missing backup prerequisite: {tool}")
            (no_docker / tool).symlink_to(Path(executable).absolute())
        out_no_docker = self.root / "out-no-docker"
        proc = self.run_backup(
            ["-v", "volok", "-o", str(out_no_docker), "--image", "img"],
            env=clean_env({"PATH": str(no_docker)}),
        )
        self.assert_rejected(proc, "数据卷备份需要 Docker")
        self.assertEqual(list(out_no_docker.iterdir()), [])
        # Volume does not exist.
        proc = self.run_backup(
            ["-v", "missingvol", "-o", str(self.root / "out-missingvol"), "--image", "img"],
            env=self.docker_env(),
        )
        self.assert_rejected(proc, "数据卷不存在", "missingvol")
        # Helper image does not exist.
        proc = self.run_backup(
            [
                "-v",
                "volok",
                "-o",
                str(self.root / "out-noimg"),
                "--image",
                "ghcr.io/leunghope/nectarpush:v1",
            ],
            env=self.docker_env(FAKE_DOCKER_IMAGE_MISSING="1"),
        )
        self.assert_rejected(proc, "辅助镜像不存在")
        # Neither --image nor --container.
        proc = self.run_backup(
            ["-v", "volok", "-o", str(self.root / "out-noimage")],
            env=self.docker_env(),
        )
        self.assertEqual(proc.returncode, 2, proc.stderr)
        self.assertIn("数据卷备份需要 --image", proc.stderr)
        # Invalid volume name and invalid image reference.
        proc = self.run_backup(
            ["-v", "bad/vol", "-o", str(self.root / "out-badvol"), "--image", "img"],
            env=self.docker_env(),
        )
        self.assertEqual(proc.returncode, 2, proc.stderr)
        self.assertIn("数据卷名不合法", proc.stderr)
        proc = self.run_backup(
            ["-v", "volok", "-o", str(self.root / "out-badimg"), "--image", "-bad"],
            env=self.docker_env(),
        )
        self.assertEqual(proc.returncode, 2, proc.stderr)
        self.assertIn("镜像名不合法", proc.stderr)
        # Invalid container name supplied for inference.
        proc = self.run_backup(
            [
                "-v",
                "volok",
                "-o",
                str(self.root / "out-badcontainer"),
                "--container",
                "bad name",
            ],
            env=self.docker_env(),
        )
        self.assert_rejected(proc, "容器名不合法")

    def test_backup_volume_rejects_forged_volume_data(self):
        volume = self.volume_data("badvol")
        volume.mkdir(parents=True)
        (volume / DB_NAME).write_bytes(b"SQLite format 3\x00" + b"garbage" * 50)
        out = self.root / "out-forged-volume"
        proc = self.run_backup(
            ["-v", "badvol", "-o", str(out), "--image", "img"],
            env=self.docker_env(),
        )
        self.assert_rejected(proc, "导出的数据卷归档未通过严格校验")
        self.assertEqual(list(out.iterdir()), [])
        self.assertIn("run", self.docker_call_names())

    def test_backup_volume_rejects_invalid_migrate_lock(self):
        volume = self.volume_data("badlockvol")
        volume.mkdir(parents=True)
        shutil.copyfile(self.db_path, volume / DB_NAME)
        (volume / LOCK_NAME).write_bytes(b"x")
        out = self.root / "out-badlock-volume"
        proc = self.run_backup(
            ["-v", "badlockvol", "-o", str(out), "--image", "img"],
            env=self.docker_env(),
        )
        self.assert_rejected(
            proc,
            "导出的数据卷归档未通过严格校验",
            "Go 迁移锁侧车文件必须为 0 字节",
            LOCK_NAME,
        )
        self.assertEqual(list(out.glob("*.tar.gz")), [])
        self.assertIn("run", self.docker_call_names())

    def test_backup_env_conflicts_and_missing_python(self):
        proc = self.run_backup(
            [],
            env=clean_env(
                {
                    "NP_DATA_DIR": str(self.src),
                    "NP_DATA": str(self.root / "other-src"),
                    "NP_BACKUP_ROOT": str(self.root / "out-conflict"),
                }
            ),
        )
        self.assertEqual(proc.returncode, 2, proc.stderr)
        self.assertIn("NP_DATA_DIR 与旧变量 NP_DATA", proc.stderr)
        proc = self.run_backup(
            [],
            env=clean_env(
                {
                    "NP_DATA_DIR": str(self.src),
                    "NP_BACKUP_ROOT": str(self.root / "out-a"),
                    "NP_BACKUP_DIR": str(self.root / "out-b"),
                }
            ),
        )
        self.assertEqual(proc.returncode, 2, proc.stderr)
        self.assertIn("NP_BACKUP_ROOT 与旧变量 NP_BACKUP_DIR", proc.stderr)
        proc = self.run_backup(
            ["-d", str(self.src), "-o", str(self.root / "out-nopy")],
            env=clean_env({"PYTHON": str(self.root / "no-python")}),
        )
        self.assert_rejected(proc, "未找到 Python 解释器")
        # NP_VOLUME + NP_IMAGE environment variables work for volume backups.
        volume = self.volume_data("envvol")
        volume.mkdir(parents=True)
        shutil.copyfile(self.db_path, volume / DB_NAME)
        out_envvol = self.root / "out-envvol"
        proc = self.run_backup(
            [],
            env=self.docker_env(
                NP_VOLUME="envvol",
                NP_IMAGE="fake-image:test",
                NP_BACKUP_ROOT=str(out_envvol),
            ),
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(len(list(out_envvol.glob("*.tar.gz"))), 1)


class RestoreScriptTests(DeployTestCase):
    # -- directory / bundle roundtrips ------------------------------------

    def test_restore_archive_to_empty_directory_roundtrip(self):
        archive, _, _ = self.make_backup()
        target = self.make_target("restore-target")
        mode_before = stat.S_IMODE(target.stat().st_mode)
        archive_hash = file_sha256(archive)
        proc = self.run_restore(["-d", str(target), str(archive)])
        self.assertEqual(proc.returncode, 0, proc.stderr)
        result = json.loads(proc.stdout)
        self.assertEqual(result["mode"], "directory")
        self.assertEqual(result["restored_to"], str(target.resolve()))
        self.assertEqual(result["database"], DB_NAME)
        self.assertEqual(result["backup"], str(archive.resolve()))
        self.assertEqual(result["backup_kind"], "archive")
        self.assertEqual(result["business_rows"], sum(len(rows) for rows in self.rows.values()))
        self.assertEqual(
            result["table_counts"], {name: len(rows) for name, rows in self.rows.items()}
        )
        self.assertEqual(result["migrations"], list(EXPECTED_MIGRATIONS))
        self.assertEqual(result["schema_version"], "current")
        self.assertEqual(result["database_sha256"], file_sha256(target / DB_NAME))
        self.assertEqual(result["database_size"], (target / DB_NAME).stat().st_size)
        self.assertEqual(list(result["files"]), [DB_NAME])
        workspace = Path(result["workspace"])
        previous = Path(result["previous_data"])
        self.assertTrue(workspace.is_dir())
        self.assertTrue(workspace.name.startswith(".np-restore-"))
        self.assertEqual(workspace.parent, target.resolve().parent)
        self.assertEqual(previous, workspace / "previous")
        self.assertEqual(list(previous.iterdir()), [])
        self.assertEqual(stat.S_IMODE(target.stat().st_mode), mode_before)
        self.assertEqual(stat.S_IMODE((target / DB_NAME).stat().st_mode), 0o600)
        self.assertEqual([path.name for path in target.iterdir()], [DB_NAME])
        self.assertEqual(dump_business_rows(target / DB_NAME), self.rows)
        self.assertEqual(dump_ledger(target / DB_NAME), self.ledger)
        self.assertEqual(file_sha256(archive), archive_hash)

    def test_restore_preserves_zero_byte_migrate_lock_for_archive_and_bundle(self):
        lock_sha = hashlib.sha256(b"").hexdigest()
        archive = make_archive(self, {DB_NAME: self.db_bytes(), LOCK_NAME: b""})
        bundle = self.root / "lock-bundle"
        bundle.mkdir(mode=0o700)
        create_valid_db(bundle / DB_NAME)
        (bundle / LOCK_NAME).write_bytes(b"")
        for label, source, kind in (
            ("archive", archive, "archive"),
            ("bundle", bundle, "bundle"),
        ):
            with self.subTest(case=label):
                target = self.make_target(f"lock-target-{label}")
                restore = self.run_restore(["-d", str(target), str(source)])
                self.assertEqual(restore.returncode, 0, restore.stderr)
                result = json.loads(restore.stdout)
                self.assertEqual(result["backup_kind"], kind)
                self.assertEqual(result["database"], DB_NAME)
                self.assertEqual(
                    result["files"][LOCK_NAME],
                    {"size": 0, "sha256": lock_sha},
                )
                self.assertEqual(
                    sorted(p.name for p in target.iterdir()),
                    sorted([DB_NAME, LOCK_NAME]),
                )
                self.assertEqual((target / LOCK_NAME).read_bytes(), b"")
                self.assertEqual(stat.S_IMODE((target / LOCK_NAME).stat().st_mode), 0o600)
                self.assertEqual(dump_business_rows(target / DB_NAME), self.rows)
                self.assertEqual(dump_ledger(target / DB_NAME), self.ledger)

    def test_restore_bundle_directory_legacy_and_current(self):
        for migration_count, expected_schema, expected_rows in (
            (1, "historical-init", 11),
            (2, "current", 13),
            (3, "current", 13),
        ):
            with self.subTest(migration_count=migration_count):
                src = self.root / f"bundle-{migration_count}"
                src.mkdir()
                create_valid_db(src / DB_NAME, migration_count=migration_count)
                target = self.make_target(f"target-bundle-{migration_count}")
                proc = self.run_restore(["-d", str(target), str(src)])
                self.assertEqual(proc.returncode, 0, proc.stderr)
                result = json.loads(proc.stdout)
                self.assertEqual(result["mode"], "directory")
                self.assertEqual(result["backup_kind"], "bundle")
                self.assertEqual(result["backup"], str(src.resolve()))
                self.assertEqual(result["schema_version"], expected_schema)
                self.assertEqual(result["business_rows"], expected_rows)
                self.assertEqual(
                    result["migrations"], list(EXPECTED_MIGRATIONS[:migration_count])
                )
                self.assertEqual(
                    dump_business_rows(target / DB_NAME), dump_business_rows(src / DB_NAME)
                )
                self.assertEqual(dump_ledger(target / DB_NAME), dump_ledger(src / DB_NAME))
                self.assertEqual(stat.S_IMODE((target / DB_NAME).stat().st_mode), 0o600)
                self.assertEqual([path.name for path in target.iterdir()], [DB_NAME])
                self.assertEqual([path.name for path in src.iterdir()], [DB_NAME])

    def test_restore_selects_latest_archive_and_never_falls_back(self):
        src_old = self.root / "src-old"
        src_old.mkdir()
        create_valid_db(src_old / DB_NAME)
        old_rows = dump_business_rows(src_old / DB_NAME)
        old_archive, _, _ = self.make_backup(src=src_old, out=self.root / "out-old")
        src_new = self.root / "src-new"
        src_new.mkdir()
        create_valid_db(
            src_new / DB_NAME,
            mutate=lambda conn: conn.execute(
                'UPDATE "Option" SET value=? WHERE key=?', ("新数据-最新备份", "siteName")
            ),
        )
        new_rows = dump_business_rows(src_new / DB_NAME)
        new_archive, _, _ = self.make_backup(src=src_new, out=self.root / "out-new")
        backup_root = self.root / "backup-root"
        backup_root.mkdir()
        old_name = "nectarpush-20260101-000000-1.tar.gz"
        new_name = "nectarpush-20261231-235959-2.tar.gz"
        shutil.copyfile(old_archive, backup_root / old_name)
        shutil.copyfile(new_archive, backup_root / new_name)
        old_hash = file_sha256(backup_root / old_name)
        target = self.make_target("latest-target")
        proc = self.run_restore(["-d", str(target), str(backup_root)])
        self.assertEqual(proc.returncode, 0, proc.stderr)
        result = json.loads(proc.stdout)
        self.assertEqual(result["backup_kind"], "archive")
        self.assertEqual(result["backup"], str((backup_root / new_name).resolve()))
        self.assertEqual(dump_business_rows(target / DB_NAME), new_rows)
        self.assertEqual(file_sha256(backup_root / old_name), old_hash)
        # A corrupt newest archive must fail loudly instead of silently using the older one.
        (backup_root / new_name).write_bytes(b"this is not a gzip archive")
        target2 = self.make_target("latest-corrupt-target")
        proc = self.run_restore(["-d", str(target2), str(backup_root)])
        workspaces_before = sorted(self.root.glob(".np-restore-*"))
        self.assert_rejected(proc, "归档不是 gzip 格式", new_name)
        self.assertEqual(list(target2.iterdir()), [])
        self.assertEqual(sorted(self.root.glob(".np-restore-*")), workspaces_before)
        self.assertEqual(file_sha256(backup_root / old_name), old_hash)
        # Removing the corrupt newest file makes the older archive selectable again.
        (backup_root / new_name).unlink()
        target3 = self.make_target("latest-old-target")
        proc = self.run_restore(["-d", str(target3), str(backup_root)])
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(json.loads(proc.stdout)["backup"], str((backup_root / old_name).resolve()))
        self.assertEqual(dump_business_rows(target3 / DB_NAME), old_rows)
        # Extra entries in a backup root make it a directory bundle, which is then rejected.
        mixed = self.root / "mixed-root"
        mixed.mkdir()
        shutil.copyfile(old_archive, mixed / old_name)
        (mixed / "notes.txt").write_text("unexpected")
        target4 = self.make_target("mixed-target")
        proc = self.run_restore(["-d", str(target4), str(mixed)])
        self.assert_rejected(proc, "数据目录包含意外文件", "notes.txt")
        self.assertEqual(list(target4.iterdir()), [])
        empty = self.root / "empty-backup-dir"
        empty.mkdir()
        target5 = self.make_target("empty-backup-target")
        proc = self.run_restore(["-d", str(target5), str(empty)])
        self.assert_rejected(proc, "备份目录为空")
        self.assertEqual(list(target5.iterdir()), [])

    # -- malformed archives ------------------------------------------------

    def test_restore_rejects_malformed_archives_matrix(self):
        valid = self.db_bytes()
        gzip_valid = gzip.compress(tar_bytes({DB_NAME: valid}), mtime=0)
        bad_crc = bytearray(gzip_valid)
        bad_crc[-8] ^= 0xFF
        fixtures = []

        def add_raw(label, data):
            path = self.root / f"raw-{label}-{uuid.uuid4().hex[:6]}.tar.gz"
            path.write_bytes(data)
            fixtures.append((label, path))

        def add_tar(label, entries, **kwargs):
            fixtures.append((label, make_archive(self, entries, **kwargs)))

        add_raw("empty_file", b"")
        add_raw("not_gzip", b"this is not gzip")
        add_raw("truncated_gzip", gzip_valid[:-8])
        add_raw("bad_crc", bytes(bad_crc))
        add_tar("forged_header", {DB_NAME: b"SQLite format 3\x00" + b"junk" * 100})
        add_tar("zero_db", {DB_NAME: b""})
        add_tar("truncated_db", {DB_NAME: valid[:-77]})
        add_tar("corrupt_page", {DB_NAME: corrupt_page(valid)})
        add_tar("missing_db", {"nectarpush.db-wal": b"sidecar"})
        add_tar("wrong_name", {"other.db": valid})
        add_tar("extra_member", {DB_NAME: valid, "notes.txt": b"x"})
        add_tar("non_zero_lock", {DB_NAME: valid, LOCK_NAME: b"x"})
        add_tar("wrong_lock_name", {DB_NAME: valid, "other.db.migrate.lock": b""})
        add_tar("symlink_lock", {DB_NAME: valid}, symlinks={LOCK_NAME: "/etc/passwd"})
        add_tar("directory_lock", {DB_NAME: valid}, directories=[LOCK_NAME])
        add_tar("subdir", {DB_NAME: valid}, directories=["sub"])
        add_tar("traversal", {"../evil": b"x"})
        add_tar("absolute", {"/etc/passwd": b"x"})
        add_tar("symlink", {DB_NAME: valid}, symlinks={"link": "/etc/passwd"})
        add_tar("duplicate_member", {DB_NAME: valid}, duplicates=[(DB_NAME, valid)])
        add_tar(
            "missing_table",
            {DB_NAME: self.db_bytes(mutate=lambda conn: conn.execute('DROP TABLE "Option"'))},
        )
        add_tar(
            "missing_column",
            {
                DB_NAME: self.db_bytes(
                    mutate=lambda conn: conn.execute(
                        'ALTER TABLE "Webhook" DROP COLUMN "constructRule"'
                    )
                )
            },
        )
        add_tar(
            "extra_column",
            {
                DB_NAME: self.db_bytes(
                    mutate=lambda conn: conn.execute(
                        'ALTER TABLE "Option" ADD COLUMN "extraCol" TEXT'
                    )
                )
            },
        )
        add_tar(
            "extra_table",
            {
                DB_NAME: self.db_bytes(
                    mutate=lambda conn: conn.execute(
                        'CREATE TABLE "ExtraTable" ("id" INTEGER PRIMARY KEY, "value" TEXT)'
                    )
                )
            },
        )
        add_tar(
            "unknown_migration",
            {
                DB_NAME: self.db_bytes(
                    mutate=lambda conn: conn.execute(
                        'UPDATE "_prisma_migrations" SET "migration_name"=?',
                        ("20990101000000_future_unknown",),
                    )
                )
            },
        )

        def duplicate_ledger(conn):
            conn.execute(
                'INSERT INTO "_prisma_migrations" '
                '("id","checksum","finished_at","migration_name","logs","rolled_back_at",'
                '"started_at","applied_steps_count") VALUES (?,?,?,?,?,?,?,?)',
                (
                    "44444444-4444-4444-8444-444444444444",
                    conn.execute(
                        'SELECT "checksum" FROM "_prisma_migrations" WHERE "migration_name"=?',
                        (EXPECTED_MIGRATIONS[1],),
                    ).fetchone()[0],
                    1767000001999,
                    EXPECTED_MIGRATIONS[1],
                    None,
                    None,
                    1767000000999,
                    1,
                ),
            )

        add_tar("duplicate_migration", {DB_NAME: self.db_bytes(mutate=duplicate_ledger)})
        add_tar(
            "gap_migration",
            {
                DB_NAME: self.db_bytes(
                    mutate=lambda conn: conn.execute(
                        'DELETE FROM "_prisma_migrations" WHERE "migration_name"=?',
                        (EXPECTED_MIGRATIONS[1],),
                    )
                )
            },
        )
        add_tar(
            "bad_checksum",
            {
                DB_NAME: self.db_bytes(
                    mutate=lambda conn: conn.execute(
                        'UPDATE "_prisma_migrations" SET "checksum"=? WHERE "migration_name"=?',
                        ("0" * 64, EXPECTED_MIGRATIONS[0]),
                    )
                )
            },
        )
        add_tar(
            "missing_ledger",
            {
                DB_NAME: self.db_bytes(
                    mutate=lambda conn: conn.execute('DROP TABLE "_prisma_migrations"')
                )
            },
        )
        add_tar("empty_business_rows", {DB_NAME: self.db_bytes(with_rows=False)})

        expected = {
            "empty_file": ("归档文件为空",),
            "not_gzip": ("归档不是 gzip 格式",),
            "truncated_gzip": ("归档损坏、截断或校验失败",),
            "bad_crc": ("归档损坏、截断或校验失败",),
            "forged_header": ("SQLite 页大小无效",),
            "zero_db": ("数据库文件为空",),
            "truncated_db": ("截断",),
            "corrupt_page": ("完整性检查失败",),
            "missing_db": ("归档缺少数据库文件", DB_NAME),
            "wrong_name": ("归档包含意外文件", "other.db"),
            "extra_member": ("归档包含意外文件", "notes.txt"),
            "non_zero_lock": ("Go 迁移锁侧车文件必须为 0 字节", LOCK_NAME),
            "wrong_lock_name": ("归档包含意外文件", "other.db.migrate.lock"),
            "symlink_lock": ("不允许的成员类型", LOCK_NAME),
            "directory_lock": ("归档不允许子目录", LOCK_NAME),
            "subdir": ("归档不允许子目录", "sub"),
            "traversal": ("归档成员不能包含 '..'",),
            "absolute": ("归档成员不能使用绝对路径",),
            "symlink": ("不允许的成员类型", "link"),
            "duplicate_member": ("归档包含重复成员", DB_NAME),
            "missing_table": ("缺少 NectarPush 必需表", "Option"),
            "missing_column": ("缺少列", "constructRule"),
            "extra_column": ("额外列", "extraCol"),
            "extra_table": ("额外表", "ExtraTable"),
            "unknown_migration": ("未知迁移版本", "20990101000000_future_unknown"),
            "duplicate_migration": ("超过已知",),
            "gap_migration": ("未知迁移版本",),
            "bad_checksum": ("checksum 与已知迁移文件不符",),
            "missing_ledger": ("缺少迁移账本 _prisma_migrations",),
            "empty_business_rows": ("业务表合计行数为 0",),
        }
        self.assertEqual({label for label, _ in fixtures}, set(expected))
        for index, (label, fixture) in enumerate(fixtures):
            with self.subTest(case=label):
                target = self.make_target(f"malformed-target-{index}")
                proc = self.run_restore(["-d", str(target), str(fixture)])
                self.assert_rejected(proc, "错误：", *expected[label])
                self.assertEqual(list(target.iterdir()), [], f"{label}: target modified")
        self.assertEqual(list(self.root.glob(".np-restore-*")), [])

    # -- overwrite protection and failure atomicity ------------------------

    def test_restore_invalid_backup_with_replace_keeps_original_data(self):
        valid = self.db_bytes()
        gzip_valid = bytearray(gzip.compress(tar_bytes({DB_NAME: valid}), mtime=0))
        gzip_valid[-8] ^= 0xFF
        raw = self.root / "invalid-replace-badcrc.tar.gz"
        raw.write_bytes(bytes(gzip_valid))
        cases = (
            ("corrupt_page", make_archive(self, {DB_NAME: corrupt_page(valid)}), ("完整性检查失败",)),
            (
                "unknown_migration",
                make_archive(
                    self,
                    {
                        DB_NAME: self.db_bytes(
                            mutate=lambda conn: conn.execute(
                                'UPDATE "_prisma_migrations" SET "migration_name"=?',
                                ("20990101000000_future_unknown",),
                            )
                        )
                    },
                ),
                ("未知迁移版本",),
            ),
            ("bad_crc", raw, ("归档损坏、截断或校验失败",)),
        )
        for index, (label, fixture, fragments) in enumerate(cases):
            with self.subTest(case=label):
                target = self.make_existing_data_target(f"replace-invalid-{index}")
                before = target.stat()
                before_hash = file_sha256(target / DB_NAME)
                before_rows = dump_business_rows(target / DB_NAME)
                proc = self.run_restore(["--replace-existing", "-d", str(target), str(fixture)])
                self.assert_rejected(
                    proc, "错误：", *fragments, "恢复失败，原数据目录未改动"
                )
                after = target.stat()
                self.assertEqual((after.st_dev, after.st_ino), (before.st_dev, before.st_ino))
                self.assertEqual(stat.S_IMODE(after.st_mode), stat.S_IMODE(before.st_mode))
                self.assertEqual(file_sha256(target / DB_NAME), before_hash)
                self.assertEqual(dump_business_rows(target / DB_NAME), before_rows)
                self.assertEqual([path.name for path in target.iterdir()], [DB_NAME])
        self.assertEqual(list(self.root.glob(".np-restore-*")), [])

    def test_restore_refuses_nonempty_targets_without_explicit_replace(self):
        archive, _, _ = self.make_backup()
        # Existing valid data target.
        target = self.make_existing_data_target("nonempty-data")
        before_hash = file_sha256(target / DB_NAME)
        before_rows = dump_business_rows(target / DB_NAME)
        proc = self.run_restore(["-d", str(target), str(archive)])
        self.assert_rejected(
            proc, "恢复目标非空，拒绝覆盖已有数据", "--replace-existing"
        )
        self.assertEqual(file_sha256(target / DB_NAME), before_hash)
        self.assertEqual(dump_business_rows(target / DB_NAME), before_rows)
        self.assertEqual([path.name for path in target.iterdir()], [DB_NAME])
        # Non-data directory with arbitrary contents.
        plain = self.make_target("nonempty-plain", nonempty_file=True)
        proc = self.run_restore(["-d", str(plain), str(archive)])
        self.assert_rejected(proc, "恢复目标非空，拒绝覆盖已有数据")
        self.assertEqual((plain / "keep.txt").read_text(), "keep-me\n")
        self.assertEqual([path.name for path in plain.iterdir()], ["keep.txt"])
        # --replace-existing must still refuse a non-data directory.
        proc = self.run_restore(["--replace-existing", "-d", str(plain), str(archive)])
        self.assert_rejected(
            proc,
            "目标非空且不是可替换的合法 NectarPush 数据目录",
            "拒绝覆盖",
        )
        self.assertEqual((plain / "keep.txt").read_text(), "keep-me\n")
        # --force alias has the same safety checks.
        proc = self.run_restore(["--force", "-d", str(plain), str(archive)])
        self.assert_rejected(
            proc, "目标非空且不是可替换的合法 NectarPush 数据目录", "拒绝覆盖"
        )
        self.assertEqual((plain / "keep.txt").read_text(), "keep-me\n")
        # A data directory with an extra unexpected file is not replaceable either.
        extra = self.make_existing_data_target("nonempty-extra")
        (extra / "notes.txt").write_text("unexpected")
        before_hash = file_sha256(extra / DB_NAME)
        proc = self.run_restore(
            ["--replace-existing", "-d", str(extra), str(archive)]
        )
        self.assert_rejected(
            proc,
            "目标非空且不是可替换的合法 NectarPush 数据目录",
            "拒绝覆盖",
            "额外",
        )
        self.assertEqual(file_sha256(extra / DB_NAME), before_hash)
        self.assertEqual((extra / "notes.txt").read_text(), "unexpected")
        self.assertEqual(list(self.root.glob(".np-restore-*")), [])

    def test_restore_replace_existing_swaps_and_preserves_previous(self):
        archive, _, _ = self.make_backup()
        target = self.make_existing_data_target("replace-success")
        mode_before = stat.S_IMODE(target.stat().st_mode)
        old_hash = file_sha256(target / DB_NAME)
        old_rows = dump_business_rows(target / DB_NAME)
        proc = self.run_restore(["--replace-existing", "-d", str(target), str(archive)])
        self.assertEqual(proc.returncode, 0, proc.stderr)
        result = json.loads(proc.stdout)
        workspace = Path(result["workspace"])
        previous = Path(result["previous_data"])
        self.assertEqual(previous, workspace / "previous")
        self.assertEqual(previous.name, "previous")
        self.assertTrue(previous.is_dir())
        self.assertEqual(previous.parent, workspace)
        self.assertEqual(workspace.name[: len(".np-restore-")], ".np-restore-")
        self.assertEqual(workspace.parent, target.resolve().parent)
        self.assertEqual(
            [path for path in workspace.parent.iterdir() if path.name.startswith(".np-restore-")],
            [workspace],
        )
        self.assertEqual([path.name for path in previous.iterdir()], [DB_NAME])
        self.assertEqual(file_sha256(previous / DB_NAME), old_hash)
        self.assertEqual(dump_business_rows(previous / DB_NAME), old_rows)
        self.assertEqual(stat.S_IMODE(target.stat().st_mode), mode_before)
        self.assertEqual(stat.S_IMODE((target / DB_NAME).stat().st_mode), 0o600)
        self.assertEqual([path.name for path in target.iterdir()], [DB_NAME])
        self.assertEqual(dump_business_rows(target / DB_NAME), self.rows)
        self.assertEqual(dump_ledger(target / DB_NAME), self.ledger)

    def test_restore_force_alias_swaps_and_preserves_previous(self):
        archive, _, _ = self.make_backup()
        target = self.make_existing_data_target("force-success")
        old_hash = file_sha256(target / DB_NAME)
        proc = self.run_restore(["--force", "-d", str(target), str(archive)])
        self.assertEqual(proc.returncode, 0, proc.stderr)
        result = json.loads(proc.stdout)
        previous = Path(result["previous_data"])
        self.assertEqual(file_sha256(previous / DB_NAME), old_hash)
        self.assertEqual(dump_business_rows(target / DB_NAME), self.rows)
        self.assertEqual([path.name for path in target.iterdir()], [DB_NAME])

    def test_restore_replace_existing_with_go_migrate_lock_preserves_both_sides(self):
        (self.src / LOCK_NAME).write_bytes(b"")
        archive, _, _ = self.make_backup(name="backups-lock-replace")
        target = self.make_existing_data_target("replace-lock")
        (target / LOCK_NAME).write_bytes(b"")
        old_hash = file_sha256(target / DB_NAME)
        old_rows = dump_business_rows(target / DB_NAME)
        proc = self.run_restore(["--replace-existing", "-d", str(target), str(archive)])
        self.assertEqual(proc.returncode, 0, proc.stderr)
        result = json.loads(proc.stdout)
        previous = Path(result["previous_data"])
        self.assertEqual(sorted(p.name for p in previous.iterdir()), sorted([DB_NAME, LOCK_NAME]))
        self.assertEqual(file_sha256(previous / DB_NAME), old_hash)
        self.assertEqual(dump_business_rows(previous / DB_NAME), old_rows)
        self.assertEqual((previous / LOCK_NAME).read_bytes(), b"")
        self.assertEqual(sorted(p.name for p in target.iterdir()), sorted([DB_NAME, LOCK_NAME]))
        self.assertEqual((target / LOCK_NAME).read_bytes(), b"")
        self.assertEqual(dump_business_rows(target / DB_NAME), self.rows)
        self.assertEqual(dump_ledger(target / DB_NAME), self.ledger)

    def test_restore_replace_existing_rejects_invalid_migrate_lock_and_keeps_data(self):
        archive, _, _ = self.make_backup(name="backups-lock-replace-invalid")
        target = self.make_existing_data_target("replace-lock-invalid")
        (target / LOCK_NAME).write_bytes(b"x")
        old_hash = file_sha256(target / DB_NAME)
        old_rows = dump_business_rows(target / DB_NAME)
        proc = self.run_restore(["--replace-existing", "-d", str(target), str(archive)])
        self.assert_rejected(
            proc,
            "Go 迁移锁侧车文件必须为 0 字节",
            LOCK_NAME,
        )
        self.assertEqual(file_sha256(target / DB_NAME), old_hash)
        self.assertEqual(dump_business_rows(target / DB_NAME), old_rows)
        self.assertEqual((target / LOCK_NAME).read_bytes(), b"x")

    # -- target / backup path validation -----------------------------------

    def test_restore_target_validation_errors(self):
        archive, _, _ = self.make_backup()
        # Missing target is never created implicitly.
        missing = self.root / "missing-target"
        proc = self.run_restore(["-d", str(missing), str(archive)])
        self.assert_rejected(proc, "恢复目标目录不存在")
        self.assertFalse(missing.exists())
        # Regular file target.
        file_target = self.root / "target-file"
        file_target.write_text("keep-file")
        proc = self.run_restore(["-d", str(file_target), str(archive)])
        self.assert_rejected(proc, "恢复目标必须是目录")
        self.assertEqual(file_target.read_text(), "keep-file")
        # Symlink target is refused, real directory untouched.
        real_target = self.make_target("real-target")
        link_target = self.root / "target-link"
        link_target.symlink_to(real_target)
        proc = self.run_restore(["-d", str(link_target), str(archive)])
        self.assert_rejected(proc, "拒绝符号链接作为恢复目标")
        self.assertEqual(list(real_target.iterdir()), [])
        # Relative target.
        proc = self.run_restore(["-d", "relative-target", str(archive)])
        self.assertEqual(proc.returncode, 2, proc.stderr)
        self.assertIn("恢复目标目录必须是绝对路径", proc.stderr)
        # System root and the deploy directory are protected.
        proc = self.run_restore(["-d", "/", str(archive)])
        self.assert_rejected(proc, "拒绝使用系统路径或挂载根作为恢复目标")
        proc = self.run_restore(["-d", str(DEPLOY), str(archive)])
        self.assert_rejected(
            proc, "拒绝使用用户主目录、当前目录或 deploy 目录及其父目录作为恢复目标"
        )
        # Unwritable parent directory (skip when running as root).
        if os.geteuid() != 0:
            parent = self.root / "ro-parent"
            parent.mkdir(mode=0o700)
            target = parent / "target"
            target.mkdir(mode=0o700)
            self.addCleanup(parent.chmod, 0o700)
            parent.chmod(0o500)
            proc = self.run_restore(["-d", str(target), str(archive)])
            self.assert_rejected(proc, "恢复目标的父目录不可写")
            self.assertEqual(list(target.iterdir()), [])
            self.assertEqual(list(self.root.glob(".np-restore-*")), [])
        # Backup source inside target (or equal to it) is refused.
        outer = self.make_target("outer-source")
        inner_archive = outer / "inside.tar.gz"
        shutil.copyfile(archive, inner_archive)
        proc = self.run_restore(["-d", str(outer), str(inner_archive)])
        self.assert_rejected(proc, "备份来源不能位于恢复目标内部")
        self.assertTrue(inner_archive.is_file())
        self.assertEqual([path.name for path in outer.iterdir()], ["inside.tar.gz"])

    def test_restore_backup_path_validation_errors(self):
        archive, _, _ = self.make_backup()
        # Non-existent path.
        proc = self.run_restore(
            ["-d", str(self.make_target("bp-missing")), str(self.root / "no-such-backup.tar.gz")]
        )
        self.assert_rejected(proc, "备份路径不存在")
        # Symlink backup path.
        link = self.root / "backup-link.tar.gz"
        link.symlink_to(archive)
        proc = self.run_restore(["-d", str(self.make_target("bp-link")), str(link)])
        self.assert_rejected(proc, "备份路径是符号链接")
        # Wrong suffix and degenerate suffix-only filename.
        wrong = self.root / "backup.db"
        wrong.write_bytes(archive.read_bytes())
        proc = self.run_restore(["-d", str(self.make_target("bp-suffix")), str(wrong)])
        self.assert_rejected(proc, "归档文件名必须以 .tar.gz 结尾")
        dot = self.root / ".tar.gz"
        dot.write_bytes(archive.read_bytes())
        proc = self.run_restore(["-d", str(self.make_target("bp-dot")), str(dot)])
        self.assert_rejected(proc, "归档文件名必须以 .tar.gz 结尾")
        # Empty directory.
        empty = self.root / "bp-empty-dir"
        empty.mkdir()
        proc = self.run_restore(["-d", str(self.make_target("bp-empty")), str(empty)])
        self.assert_rejected(proc, "备份目录为空")
        # Bundle directory with an extra unexpected file.
        extra_bundle = self.root / "bp-extra-bundle"
        extra_bundle.mkdir()
        shutil.copyfile(self.db_path, extra_bundle / DB_NAME)
        (extra_bundle / "notes.txt").write_text("x")
        proc = self.run_restore(["-d", str(self.make_target("bp-extra")), str(extra_bundle)])
        self.assert_rejected(proc, "额外条目", "notes.txt")
        # Bundle directory with a differently named SQLite file.
        wrong_bundle = self.root / "bp-wrong-bundle"
        wrong_bundle.mkdir()
        shutil.copyfile(self.db_path, wrong_bundle / "other.db")
        proc = self.run_restore(
            ["-d", str(self.make_target("bp-wrongbundle")), str(wrong_bundle)]
        )
        self.assert_rejected(proc, "未找到配置期望的数据库文件", "other.db")
        # Forged database inside a directory "backup".
        forged_bundle = self.root / "bp-forged-bundle"
        forged_bundle.mkdir()
        (forged_bundle / DB_NAME).write_bytes(b"SQLite format 3\x00" + b"junk" * 100)
        proc = self.run_restore(
            ["-d", str(self.make_target("bp-forgedbundle")), str(forged_bundle)]
        )
        self.assert_rejected(proc, "SQLite")
        # Empty database file.
        empty_db_bundle = self.root / "bp-empty-db"
        empty_db_bundle.mkdir()
        (empty_db_bundle / DB_NAME).write_bytes(b"")
        proc = self.run_restore(
            ["-d", str(self.make_target("bp-emptydb")), str(empty_db_bundle)]
        )
        self.assert_rejected(proc, "数据库文件为空")
        # Symlinked database file inside a bundle.
        symlink_bundle = self.root / "bp-symlink-bundle"
        symlink_bundle.mkdir()
        (symlink_bundle / DB_NAME).symlink_to(self.db_path)
        proc = self.run_restore(
            ["-d", str(self.make_target("bp-symlinkdb")), str(symlink_bundle)]
        )
        self.assert_rejected(proc, "符号链接")
        self.assertEqual(list(self.root.glob(".np-restore-*")), [])

    # -- usage / env -------------------------------------------------------

    def test_restore_usage_errors_and_option_conflicts(self):
        archive, _, _ = self.make_backup()
        target = self.make_target("usage-target")
        help_proc = self.run_restore(["--help"])
        self.assertEqual(help_proc.returncode, 0, help_proc.stderr)
        self.assertIn("用法:", help_proc.stdout)
        self.assertIn("NP_DATA_DIR", help_proc.stdout)
        cases = (
            (["-d", str(target)], 2, "必须指定备份路径"),
            ([str(archive)], 2, "必须指定恢复目标"),
            (["-d", str(target), "-v", "vol", str(archive)], 2, "不能同时指定恢复目录"),
            (
                ["-d", str(target), "-b", str(archive), str(archive)],
                2,
                "备份路径只能通过位置参数或 -b/--backup 指定一次",
            ),
            (["-d", str(target), "--nope", str(archive)], 2, "未知选项"),
            (["-d", str(target), str(archive), "extra"], 2, "只接受一个备份路径位置参数"),
            (
                ["-v", "vol", "--replace-existing", str(archive)],
                2,
                "命名卷模式拒绝 --replace-existing/--force",
            ),
            (
                ["-v", "vol", "--force", str(archive)],
                2,
                "命名卷模式拒绝 --replace-existing/--force",
            ),
            (["-v", "vol", "--container", "c", str(archive)], 2, "命名卷模式不接受 --container"),
            (["-d", str(target), "--image", "img", str(archive)], 1, "目录恢复不接受 --image"),
            (["-d", str(target), "--container", "bad name", str(archive)], 1, "容器名不合法"),
            (["-d"], 2, "需要参数"),
        )
        for args, code, fragment in cases:
            with self.subTest(args=args):
                proc = self.run_restore(args)
                self.assertEqual(proc.returncode, code, proc.stderr)
                self.assertIn(fragment, proc.stderr)
                self.assertNotIn("Traceback", proc.stderr)
        self.assertEqual(list(target.iterdir()), [])
        # -b/--backup option and `--` separator both accept one backup path.
        target2 = self.make_target("usage-target-b")
        proc = self.run_restore(["-d", str(target2), "-b", str(archive)])
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(dump_business_rows(target2 / DB_NAME), self.rows)
        target3 = self.make_target("usage-target-dashdash")
        proc = self.run_restore(["-d", str(target3), "--", str(archive)])
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(dump_business_rows(target3 / DB_NAME), self.rows)

    def test_restore_env_variables_and_legacy_aliases(self):
        archive, _, _ = self.make_backup()
        target = self.make_target("env-target")
        proc = self.run_restore([str(archive)], env=clean_env({"NP_DATA_DIR": str(target)}))
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(dump_business_rows(target / DB_NAME), self.rows)
        target2 = self.make_target("legacy-target")
        proc = self.run_restore([str(archive)], env=clean_env({"NP_DATA": str(target2)}))
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(dump_business_rows(target2 / DB_NAME), self.rows)
        # Conflicting aliases are configuration errors.
        target_conflict = self.make_target("conflict-target")
        proc = self.run_restore(
            [str(archive)],
            env=clean_env(
                {"NP_DATA_DIR": str(target_conflict), "NP_DATA": str(target2)}
            ),
        )
        self.assertEqual(proc.returncode, 2, proc.stderr)
        self.assertIn("NP_DATA_DIR 与旧变量 NP_DATA", proc.stderr)
        self.assertEqual(list(target_conflict.iterdir()), [])
        # NP_BACKUP_SOURCE supplies the backup path.
        target3 = self.make_target("source-env-target")
        proc = self.run_restore(
            ["-d", str(target3)], env=clean_env({"NP_BACKUP_SOURCE": str(archive)})
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(dump_business_rows(target3 / DB_NAME), self.rows)
        # Missing Python interpreter.
        target4 = self.make_target("nopy-target")
        proc = self.run_restore(
            ["-d", str(target4), str(archive)],
            env=clean_env({"PYTHON": str(self.root / "no-python")}),
        )
        self.assert_rejected(proc, "未找到 Python 解释器")
        self.assertEqual(list(target4.iterdir()), [])
        # NP_CONTAINER / NP_DATA_DIR env variables drive the container flow.
        target5 = self.make_target("container-env-target")
        env = self.docker_env(
            NP_DATA_DIR=str(target5), NP_CONTAINER="nectarpush-test"
        )
        proc = self.run_restore([str(archive)], env=env)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        names = self.docker_call_names()
        self.assertIn("stop", names)
        self.assertIn("start", names)
        self.assertTrue(self.container_running())
        self.assertEqual(dump_business_rows(target5 / DB_NAME), self.rows)

    def test_backup_and_restore_support_unicode_paths_and_values(self):
        src = self.root / "数据 源 #1"
        src.mkdir()
        special = "特殊值 'quote' \"double\" 中文 🚀 / # ?\n第二行"
        create_valid_db(
            src / DB_NAME,
            mutate=lambda conn: conn.execute(
                'UPDATE "Option" SET value=? WHERE key=?', (special, "siteName")
            ),
        )
        rows = dump_business_rows(src / DB_NAME)
        self.assertIn(special, [row[1] for row in rows["Option"]])
        out = self.root / "备份 根 目录"
        proc = self.run_backup(["-d", str(src), "-o", str(out)])
        self.assertEqual(proc.returncode, 0, proc.stderr)
        archive = sorted(out.glob("*.tar.gz"))[0]
        target = self.root / "恢复 目标 #2"
        target.mkdir(mode=0o700)
        proc = self.run_restore(["-d", str(target), str(archive)])
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(dump_business_rows(target / DB_NAME), rows)
        self.assertIn(special, [row[1] for row in dump_business_rows(target / DB_NAME)["Option"]])
        self.assertEqual([path.name for path in target.iterdir()], [DB_NAME])
        # Mixed-case volume names and non-ASCII paths also roundtrip.
        volume = self.volume_data("NPData_Vol-1")
        volume.mkdir(parents=True)
        shutil.copyfile(src / DB_NAME, volume / DB_NAME)
        vol_out = self.root / "卷 备份 根"
        proc = self.run_backup(
            ["-v", "NPData_Vol-1", "-o", str(vol_out), "--image", "fake-image:test"],
            env=self.docker_env(),
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        vol_archive = sorted(vol_out.glob("*.tar.gz"))[0]
        proc = self.run_restore(
            [
                "-v",
                "Restored_Vol.1",
                str(vol_archive),
                "--image",
                "fake-image:test",
            ],
            env=self.docker_env(),
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        result = json.loads(proc.stdout)
        self.assertEqual(result["mode"], "volume")
        self.assertEqual(result["volume"], "Restored_Vol.1")
        self.assertEqual(
            dump_business_rows(self.volume_data("Restored_Vol.1") / DB_NAME), rows
        )


if __name__ == "__main__":
    unittest.main()
