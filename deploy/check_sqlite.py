#!/usr/bin/env python3
"""Strict NectarPush SQLite backup identity, structure and archive validator.

This module is shared by ``backup.sh``, ``restore.sh`` and
``restore_directory.py``.  It deliberately refuses to guess: the expected
database filename comes from ``DATABASE_URL`` (or ``--expect-name``), the data
directory must contain exactly that database plus optional SQLite sidecars and
the persistent zero-byte Go migration lock sidecar (``<database>.migrate.lock``),
and the database itself must match the supported NectarPush schema, indexes,
foreign keys and migration ledger.

Only Python's standard library is used.  Nothing here modifies the source
database: validation always copies the SQLite bundle to a private temporary
directory first.
"""

from __future__ import annotations

import argparse
import gzip
import hashlib
import json
import os
import posixpath
import re
import shutil
import sqlite3
import stat
import sys
import tarfile
import tempfile
import urllib.parse
import uuid
import zlib
from decimal import Decimal, InvalidOperation
from pathlib import Path

DEFAULT_DATABASE_NAME = "nectarpush.db"
SIDECAR_SUFFIXES = ("-wal", "-shm", "-journal")
MIGRATE_LOCK_SUFFIX = ".migrate.lock"
BUSINESS_TABLES = (
    "User",
    "Channel",
    "Message",
    "MessageDelivery",
    "Webhook",
    "Option",
    "EmailCode",
    "OAuthBinding",
)
LEDGER_TABLE = "_prisma_migrations"
SEQUENCE_TABLE = "sqlite_sequence"
ALL_TABLES = set(BUSINESS_TABLES) | {LEDGER_TABLE, SEQUENCE_TABLE}
AUTOINCREMENT_TABLES = {
    "User",
    "Channel",
    "Message",
    "MessageDelivery",
    "Webhook",
    "EmailCode",
    "OAuthBinding",
}

# (migration name without .sql, sha256 of the verbatim embedded migration file)
MIGRATIONS = (
    (
        "20261108152739_init",
        "4d117ebf4066025bf8975c28e5f073259949b1aad6a2b35fa637470847a3fd2f",
    ),
    (
        "20261113035000_oauth_bindings",
        "0007fd909dbd22ba42861ec7d5897cc6e7af81c950b811fd59ceee17444717d9",
    ),
    (
        "20261114160000_rename_custom_to_webhook",
        "8e1d5b14c811fb13e54af8f5da7724155798b40d66b586fbd7d130c2f04f0721",
    ),
)
MIGRATION_CHECKSUMS = dict(MIGRATIONS)

MAX_DATABASE_NAME_BYTES = 255
UUID_RE = re.compile(
    r"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$"
)
URL_SCHEME_RE = re.compile(r"^([A-Za-z][A-Za-z0-9+.-]*):")


class CheckError(ValueError):
    """A validation failure with an operator-readable Chinese message."""


# Expected column shape: name -> (type, notnull, default, pk).  Column order is
# intentionally ignored (SQLite/Go rebuilds can reorder it); every supported
# column name, type, nullability and default is checked exactly.
EXPECTED_COLUMNS = {
    "User": {
        "id": ("INTEGER", 1, None, 1),
        "username": ("TEXT", 1, None, 0),
        "displayName": ("TEXT", 1, None, 0),
        "passwordHash": ("TEXT", 0, None, 0),
        "role": ("TEXT", 1, "'user'", 0),
        "status": ("TEXT", 1, "'active'", 0),
        "email": ("TEXT", 0, None, 0),
        "defaultChannel": ("TEXT", 0, None, 0),
        "accessToken": ("TEXT", 0, None, 0),
        "mustChangePassword": ("BOOLEAN", 1, "false", 0),
        "allowSendEmailToOthers": ("BOOLEAN", 1, "false", 0),
        "allowSaveMessage": ("BOOLEAN", 1, "true", 0),
        "sessionsRevokedAt": ("DATETIME", 0, None, 0),
        "deletedAt": ("DATETIME", 0, None, 0),
        "createdAt": ("DATETIME", 1, "CURRENT_TIMESTAMP", 0),
    },
    "Channel": {
        "id": ("INTEGER", 1, None, 1),
        "ownerId": ("INTEGER", 1, None, 0),
        "name": ("TEXT", 1, None, 0),
        "type": ("TEXT", 1, None, 0),
        "description": ("TEXT", 0, None, 0),
        "enabled": ("BOOLEAN", 1, "true", 0),
        "config": ("TEXT", 1, "'{}'", 0),
        "accessToken": ("TEXT", 0, None, 0),
        "createdAt": ("DATETIME", 1, "CURRENT_TIMESTAMP", 0),
    },
    "Message": {
        "id": ("INTEGER", 1, None, 1),
        "ownerId": ("INTEGER", 1, None, 0),
        "uuid": ("TEXT", 1, None, 0),
        "title": ("TEXT", 0, None, 0),
        "description": ("TEXT", 0, None, 0),
        "content": ("TEXT", 0, None, 0),
        "url": ("TEXT", 0, None, 0),
        "channelName": ("TEXT", 1, None, 0),
        "channelType": ("TEXT", 1, None, 0),
        "to": ("TEXT", 0, None, 0),
        "renderMode": ("TEXT", 1, "'markdown'", 0),
        "status": ("TEXT", 1, "'pending'", 0),
        "channelId": ("INTEGER", 0, None, 0),
        "createdAt": ("DATETIME", 1, "CURRENT_TIMESTAMP", 0),
    },
    "MessageDelivery": {
        "id": ("INTEGER", 1, None, 1),
        "messageId": ("INTEGER", 1, None, 0),
        "channelId": ("INTEGER", 0, None, 0),
        "channelName": ("TEXT", 1, None, 0),
        "status": ("TEXT", 1, "'pending'", 0),
        "latencyMs": ("INTEGER", 0, None, 0),
        "error": ("TEXT", 0, None, 0),
        "createdAt": ("DATETIME", 1, "CURRENT_TIMESTAMP", 0),
    },
    "Webhook": {
        "id": ("INTEGER", 1, None, 1),
        "ownerId": ("INTEGER", 1, None, 0),
        "name": ("TEXT", 1, None, 0),
        "link": ("TEXT", 1, None, 0),
        "targetChannel": ("TEXT", 1, None, 0),
        "enabled": ("BOOLEAN", 1, "true", 0),
        "extractRule": ("TEXT", 1, "'{}'", 0),
        "constructRule": ("TEXT", 1, "'{}'", 0),
        "createdAt": ("DATETIME", 1, "CURRENT_TIMESTAMP", 0),
    },
    "Option": {
        "key": ("TEXT", 1, None, 1),
        "value": ("TEXT", 1, None, 0),
    },
    "EmailCode": {
        "id": ("INTEGER", 1, None, 1),
        "email": ("TEXT", 1, None, 0),
        "code": ("TEXT", 1, None, 0),
        "purpose": ("TEXT", 1, None, 0),
        "token": ("TEXT", 0, None, 0),
        "used": ("BOOLEAN", 1, "false", 0),
        "expiresAt": ("DATETIME", 1, None, 0),
        "createdAt": ("DATETIME", 1, "CURRENT_TIMESTAMP", 0),
    },
    "OAuthBinding": {
        "id": ("INTEGER", 1, None, 1),
        "userId": ("INTEGER", 1, None, 0),
        "provider": ("TEXT", 1, None, 0),
        "oauthId": ("TEXT", 1, None, 0),
        "createdAt": ("DATETIME", 1, "CURRENT_TIMESTAMP", 0),
    },
    LEDGER_TABLE: {
        "id": ("TEXT", 1, None, 1),
        "checksum": ("TEXT", 1, None, 0),
        "finished_at": ("DATETIME", 0, None, 0),
        "migration_name": ("TEXT", 1, None, 0),
        "logs": ("TEXT", 0, None, 0),
        "rolled_back_at": ("DATETIME", 0, None, 0),
        "started_at": ("DATETIME", 1, "current_timestamp", 0),
        "applied_steps_count": ("INTEGER UNSIGNED", 1, "0", 0),
    },
}

# Migration 20261108152739_init is the supported historical SQLite schema:
# seven business tables, with the legacy OAuth columns on User and no
# OAuthBinding table yet.  It is accepted only when the migration ledger
# contains exactly that initial migration (the application finishes pending
# migrations on startup after a restore).  Any mixed or half-migrated shape
# is rejected because the ledger and schema version must agree exactly.
LEGACY_INIT_COLUMNS = dict(EXPECTED_COLUMNS["User"])
LEGACY_INIT_COLUMNS.update(
    {
        "oauthProvider": ("TEXT", 0, None, 0),
        "oauthId": ("TEXT", 0, None, 0),
    }
)

# table -> index name -> (unique, origin, partial, key columns [(name, desc, coll)])
EXPECTED_INDEXES = {
    "User": {
        "User_email_key": (1, "c", 0, (("email", 0, "BINARY"),)),
        "User_username_key": (1, "c", 0, (("username", 0, "BINARY"),)),
    },
    "Channel": {
        "Channel_ownerId_name_key": (
            1,
            "c",
            0,
            (("ownerId", 0, "BINARY"), ("name", 0, "BINARY")),
        ),
        "Channel_ownerId_type_idx": (
            0,
            "c",
            0,
            (("ownerId", 0, "BINARY"), ("type", 0, "BINARY")),
        ),
    },
    "Message": {
        "Message_status_idx": (0, "c", 0, (("status", 0, "BINARY"),)),
        "Message_ownerId_createdAt_idx": (
            0,
            "c",
            0,
            (("ownerId", 0, "BINARY"), ("createdAt", 0, "BINARY")),
        ),
        "Message_uuid_key": (1, "c", 0, (("uuid", 0, "BINARY"),)),
    },
    "MessageDelivery": {
        "MessageDelivery_messageId_idx": (
            0,
            "c",
            0,
            (("messageId", 0, "BINARY"),),
        ),
    },
    "Webhook": {
        "Webhook_ownerId_name_key": (
            1,
            "c",
            0,
            (("ownerId", 0, "BINARY"), ("name", 0, "BINARY")),
        ),
        "Webhook_link_key": (1, "c", 0, (("link", 0, "BINARY"),)),
    },
    "Option": {
        "sqlite_autoindex_Option_1": (1, "pk", 0, (("key", 0, "BINARY"),)),
    },
    "EmailCode": {
        "EmailCode_email_purpose_idx": (
            0,
            "c",
            0,
            (("email", 0, "BINARY"), ("purpose", 0, "BINARY")),
        ),
    },
    "OAuthBinding": {
        "OAuthBinding_provider_oauthId_key": (
            1,
            "c",
            0,
            (("provider", 0, "BINARY"), ("oauthId", 0, "BINARY")),
        ),
        "OAuthBinding_userId_idx": (
            0,
            "c",
            0,
            (("userId", 0, "BINARY"),),
        ),
    },
    LEDGER_TABLE: {
        "sqlite_autoindex__prisma_migrations_1": (
            1,
            "pk",
            0,
            (("id", 0, "BINARY"),),
        ),
    },
    SEQUENCE_TABLE: {},
}

LEGACY_INIT_INDEXES = {
    **EXPECTED_INDEXES,
    "User": {
        **EXPECTED_INDEXES["User"],
        "User_oauthProvider_oauthId_idx": (
            0,
            "c",
            0,
            (("oauthProvider", 0, "BINARY"), ("oauthId", 0, "BINARY")),
        ),
    },
}

# table -> [(referenced table, ((from, to), ...), on_update, on_delete, match)]
EXPECTED_FOREIGN_KEYS = {
    "User": [],
    "Channel": [
        ("User", (("ownerId", "id"),), "CASCADE", "RESTRICT", "NONE"),
    ],
    "Message": [
        ("Channel", (("channelId", "id"),), "CASCADE", "SET NULL", "NONE"),
        ("User", (("ownerId", "id"),), "CASCADE", "RESTRICT", "NONE"),
    ],
    "MessageDelivery": [
        ("Channel", (("channelId", "id"),), "CASCADE", "SET NULL", "NONE"),
        ("Message", (("messageId", "id"),), "CASCADE", "CASCADE", "NONE"),
    ],
    "Webhook": [
        ("User", (("ownerId", "id"),), "CASCADE", "RESTRICT", "NONE"),
    ],
    "Option": [],
    "EmailCode": [],
    "OAuthBinding": [
        ("User", (("userId", "id"),), "CASCADE", "CASCADE", "NONE"),
    ],
    LEDGER_TABLE: [],
    SEQUENCE_TABLE: [],
}


# ---------------------------------------------------------------------------
# Database identity, filenames and URL handling
# ---------------------------------------------------------------------------


def _has_control_chars(value: str) -> bool:
    return any(ord(ch) < 32 or ord(ch) == 127 for ch in value)


def validate_database_name(name: str) -> str:
    """Validate a database filename that is safe to use across shell/tar/SQLite."""
    if not isinstance(name, str) or not name:
        raise CheckError("数据库文件名不能为空")
    if len(name.encode("utf-8")) > MAX_DATABASE_NAME_BYTES:
        raise CheckError("数据库文件名过长")
    if "/" in name or "\\" in name:
        raise CheckError(f"数据库文件名不能包含路径分隔符: {name!r}")
    if name.startswith(".") or name.startswith("-"):
        raise CheckError(f"数据库文件名不能以 '.' 或 '-' 开头: {name!r}")
    if _has_control_chars(name):
        raise CheckError(f"数据库文件名包含控制字符: {name!r}")
    if not name.lower().endswith((".db", ".sqlite", ".sqlite3")):
        raise CheckError(
            f"数据库文件名必须以 .db/.sqlite/.sqlite3 结尾: {name!r}"
        )
    base = name.rsplit(".", 1)[0]
    if not base:
        raise CheckError(f"数据库文件名无效: {name!r}")
    return name


def _validate_url_path(path: str) -> None:
    if not path.startswith("/"):
        raise CheckError("DATABASE_URL 必须指向绝对 SQLite 路径")
    if _has_control_chars(path):
        raise CheckError("DATABASE_URL 路径包含控制字符")
    for segment in path.split("/"):
        if segment == "..":
            raise CheckError("DATABASE_URL 路径不能包含 '..' 段")


def parse_database_url(database_url: str | None) -> tuple[str, str | None, str]:
    """Return (expected filename, URL path if explicit, source).

    ``None`` or an empty value means the Go default ``file:/data/nectarpush.db``.
    Remote/non-SQLite schemes, UNC/remote file hosts, relative paths and unsafe
    filenames are rejected rather than silently ignored.
    """
    if database_url is None or database_url == "":
        return DEFAULT_DATABASE_NAME, None, "default"
    raw = database_url
    if _has_control_chars(raw) or raw != raw.strip():
        raise CheckError("DATABASE_URL 包含空白或控制字符")
    lower = raw.lower()
    if lower.startswith("file:"):
        rest = raw[5:]
        if rest.startswith("//"):
            after = rest[2:]
            slash = after.find("/")
            if slash < 0:
                raise CheckError("file: URL 缺少绝对路径或主机名")
            host = after[:slash]
            path = after[slash:]
            if host not in ("", "localhost"):
                raise CheckError(
                    f"拒绝远端或非本地 file: 主机 {host!r}；仅支持本机 SQLite 文件"
                )
        else:
            path = rest
        for sep in ("?", "#"):
            index = path.find(sep)
            if index >= 0:
                path = path[:index]
        try:
            path = urllib.parse.unquote(path, errors="strict")
        except UnicodeDecodeError as exc:
            raise CheckError(f"DATABASE_URL 路径不是有效 UTF-8: {exc}") from exc
        if not path.startswith("/"):
            raise CheckError("DATABASE_URL 的 file: 路径必须是绝对路径（拒绝相对路径）")
        _validate_url_path(path)
        name = path.rsplit("/", 1)[-1]
        validate_database_name(name)
        return name, path, "url"
    match = URL_SCHEME_RE.match(raw)
    if match:
        scheme = match.group(1).lower()
        if scheme != "file":
            raise CheckError(
                f"拒绝远端或非 SQLite 数据库配置（scheme={scheme}）；"
                "备份/恢复工具只支持本机 SQLite 文件或数据卷"
            )
    if not raw.startswith("/"):
        raise CheckError(
            "DATABASE_URL 必须是绝对 SQLite 路径或 file: 绝对 URL（拒绝相对路径）"
        )
    _validate_url_path(raw)
    name = raw.rsplit("/", 1)[-1]
    validate_database_name(name)
    return name, raw, "path"


def resolve_expected_database_name(
    database_url: str | None = None, *, expect_name: str | None = None
) -> str:
    """Resolve the expected database filename, rejecting conflicting hints."""
    name, _path, source = parse_database_url(database_url)
    if expect_name is not None:
        validate_database_name(expect_name)
        if source != "default" and name != expect_name:
            raise CheckError(
                f"--expect-name {expect_name!r} 与 DATABASE_URL 推导的文件名 {name!r} 冲突"
            )
        name = expect_name
    return name


def _effective_name_and_path(
    database_url: str | None, expect_name: str | None
) -> tuple[str, str | None]:
    name, path, source = parse_database_url(database_url)
    if expect_name is not None:
        validate_database_name(expect_name)
        if source != "default" and name != expect_name:
            raise CheckError(
                f"--expect-name {expect_name!r} 与 DATABASE_URL 推导的文件名 {name!r} 冲突"
            )
        name = expect_name
    return name, path


def verify_mount_location(
    name: str,
    url_path: str | None,
    *,
    mode: str,
    data_dir: str | os.PathLike[str] | None = None,
    strict_mount: bool = False,
) -> None:
    """For backups, verify DATABASE_URL points at the selected directory/volume."""
    if not strict_mount or url_path is None:
        return
    # Container mount convention: the volume is always mounted at /data and the
    # repository's default DATABASE_URL uses /data/<name>.  A host directory is
    # mapped to that logical path by the operator.
    if url_path == f"/data/{name}":
        return
    if mode == "dir" and data_dir is not None:
        directory = Path(data_dir)
        try:
            resolved_dir = directory.resolve(strict=True)
        except OSError as exc:
            raise CheckError(f"数据目录不存在或无法访问: {directory}") from exc
        candidates = {
            os.path.normpath(str(directory / name)),
            os.path.normpath(str(resolved_dir / name)),
        }
        if os.path.normpath(url_path) in candidates:
            return
        try:
            real_url = os.path.realpath(url_path)
        except OSError:
            real_url = url_path
        if real_url in {os.path.realpath(item) for item in candidates}:
            return
    location = f"数据目录 {data_dir}" if data_dir is not None else "数据卷（容器内 /data）"
    raise CheckError(
        f"DATABASE_URL 路径 {url_path!r} 与指定{location}不匹配；"
        f"只接受 /data/{name} 或与所选目录一致的绝对路径，拒绝挂载错位/远端配置"
    )


# ---------------------------------------------------------------------------
# Directory layout and safe file copying
# ---------------------------------------------------------------------------


def _validate_dir_path(path: str | os.PathLike[str], label: str = "数据目录") -> Path:
    raw = str(path)
    if not raw:
        raise CheckError(f"{label}不能为空")
    p = Path(path)
    if not p.is_absolute():
        raise CheckError(f"{label}必须是绝对路径: {raw!r}")
    try:
        if p.is_symlink():
            raise CheckError(f"{label}是符号链接，拒绝使用: {raw!r}")
        st = p.lstat()
    except FileNotFoundError as exc:
        raise CheckError(f"{label}不存在: {raw}") from exc
    except OSError as exc:
        raise CheckError(f"无法访问{label} {raw}: {exc}") from exc
    if not stat.S_ISDIR(st.st_mode):
        raise CheckError(f"{label}不是目录: {raw}")
    try:
        return p.resolve(strict=True)
    except OSError as exc:
        raise CheckError(f"无法解析{label} {raw}: {exc}") from exc


def _migrate_lock_name(expected_name: str) -> str:
    return expected_name + MIGRATE_LOCK_SUFFIX


def _allowed_names(expected_name: str) -> set[str]:
    return (
        {expected_name}
        | {expected_name + suffix for suffix in SIDECAR_SUFFIXES}
        | {_migrate_lock_name(expected_name)}
    )


def _scan_bundle(data_dir: Path, expected_name: str) -> dict[str, os.stat_result]:
    """Return the exact allowed file layout or raise with a specific reason."""
    try:
        entries = list(os.scandir(data_dir))
    except OSError as exc:
        raise CheckError(f"无法读取数据目录 {data_dir}: {exc}") from exc
    allowed = _allowed_names(expected_name)
    seen: dict[str, os.stat_result] = {}
    unexpected: list[str] = []
    symlinks: list[str] = []
    non_regular: list[str] = []
    dirs: list[str] = []
    for entry in sorted(entries, key=lambda item: item.name):
        name = entry.name
        if _has_control_chars(name):
            raise CheckError(f"数据目录包含控制字符文件名: {name!r}")
        try:
            if entry.is_symlink():
                symlinks.append(name)
                continue
            st = entry.stat(follow_symlinks=False)
        except OSError as exc:
            raise CheckError(f"无法检查数据目录条目 {name!r}: {exc}") from exc
        if stat.S_ISDIR(st.st_mode):
            dirs.append(name)
        elif not stat.S_ISREG(st.st_mode):
            non_regular.append(name)
        elif name not in allowed:
            unexpected.append(name)
        else:
            if name == _migrate_lock_name(expected_name) and st.st_size != 0:
                raise CheckError(
                    f"Go 迁移锁侧车文件必须为 0 字节普通文件: {name!r}"
                    f"（实际 {st.st_size} 字节）"
                )
            seen[name] = st
    if symlinks:
        raise CheckError(f"数据目录不允许符号链接: {', '.join(repr(n) for n in symlinks)}")
    if dirs:
        raise CheckError(f"数据目录根下不允许子目录: {', '.join(repr(n) for n in dirs)}")
    if non_regular:
        raise CheckError(
            f"数据目录包含非常规文件（设备/FIFO/套接字等）: "
            f"{', '.join(repr(n) for n in non_regular)}"
        )
    if unexpected:
        database_like = [
            name
            for name in unexpected
            if name.lower().endswith((".db", ".sqlite", ".sqlite3"))
        ]
        if expected_name not in seen:
            if database_like:
                raise CheckError(
                    f"未找到配置期望的数据库文件 {expected_name!r}；"
                    f"发现其他数据库文件 {', '.join(repr(n) for n in database_like)}"
                    "（配置文件名与实际库名不一致）"
                )
            raise CheckError(
                f"未找到配置期望的数据库文件 {expected_name!r}；"
                f"数据目录包含意外文件 {', '.join(repr(n) for n in unexpected)}"
            )
        raise CheckError(
            f"数据目录包含意外的额外条目 {', '.join(repr(n) for n in unexpected)}；"
            f"仅允许 {expected_name!r}、其 -wal/-shm/-journal 侧车文件及 0 字节 "
            f"{_migrate_lock_name(expected_name)!r} Go 迁移锁文件"
        )
    if expected_name not in seen:
        existing = sorted(seen)
        detail = f"；现有文件: {', '.join(repr(n) for n in existing)}" if existing else ""
        raise CheckError(
            f"未找到配置期望的数据库文件 {expected_name!r}（缺库或文件名不一致）{detail}"
        )
    if seen[expected_name].st_size <= 0:
        raise CheckError(f"数据库文件为空: {expected_name!r}")
    return seen


def _copy_regular_file(
    src: Path, dst: Path, *, expected_size: int | None = None
) -> tuple[int, str]:
    """Copy one regular file without following symlinks; return (size, sha256)."""
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
    try:
        src_fd = os.open(src, flags)
    except OSError as exc:
        raise CheckError(f"无法读取文件 {src}: {exc}") from exc
    try:
        st = os.fstat(src_fd)
        if not stat.S_ISREG(st.st_mode):
            raise CheckError(f"拒绝打开非常规文件: {src}")
        if expected_size is not None and st.st_size != expected_size:
            raise CheckError(f"文件在读取前发生变化: {src}")
        out_fd = os.open(
            dst,
            os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0),
            0o600,
        )
        digest = hashlib.sha256()
        written = 0
        try:
            with os.fdopen(out_fd, "wb", closefd=True) as out:
                while True:
                    chunk = os.read(src_fd, 1024 * 1024)
                    if not chunk:
                        break
                    digest.update(chunk)
                    out.write(chunk)
                    written += len(chunk)
        except BaseException:
            try:
                os.unlink(dst)
            except OSError:
                pass
            raise
    finally:
        os.close(src_fd)
    if expected_size is not None and written != expected_size:
        raise CheckError(f"读取期间文件大小发生变化: {src}")
    os.chmod(dst, 0o600)
    return written, digest.hexdigest()


# ---------------------------------------------------------------------------
# SQLite header, PRAGMA structure and row validation
# ---------------------------------------------------------------------------


def _validate_sqlite_header(header: bytes, file_size: int, name: str) -> int:
    """Validate the 100-byte SQLite header and return the page size."""
    magic = b"SQLite format 3\x00"
    if len(header) < 100 or header[:16] != magic:
        raise CheckError(f"数据库文件头无效，不是合法 SQLite 3 数据库: {name!r}")
    page_size = int.from_bytes(header[16:18], "big")
    if page_size == 1:
        page_size = 65536
    if page_size < 512 or page_size > 65536 or page_size & (page_size - 1):
        raise CheckError(f"SQLite 页大小无效({page_size}): {name!r}")
    if file_size < page_size or file_size % page_size != 0:
        raise CheckError(
            f"数据库文件大小 {file_size} 与页大小 {page_size} 不匹配，"
            f"疑似截断或伪结构: {name!r}"
        )
    write_version, read_version = header[18], header[19]
    if write_version not in (1, 2) or read_version not in (1, 2):
        raise CheckError(f"SQLite 文件格式版本无效: {name!r}")
    return page_size


def _normalize_type(value: str | None) -> str:
    return " ".join(str(value or "").upper().split())


def _normalize_default(value: str | None):
    if value is None:
        return None
    text = str(value).strip()
    if len(text) >= 2 and text[0] == text[-1] and text[0] in ("'", '"'):
        quote = text[0]
        inner = text[1:-1].replace(quote * 2, quote)
        return ("str", inner)
    low = text.lower()
    if low in ("true", "false"):
        return ("kw", low)
    if low in ("current_timestamp", "current_date", "current_time"):
        return ("kw", low)
    try:
        number = Decimal(text)
    except InvalidOperation:
        return ("raw", low)
    if number == number.to_integral_value():
        return ("num", str(int(number)))
    return ("num", format(number.normalize(), "f"))


def _strip_sql_noise(sql: str) -> str:
    """Return lower-cased SQL with comments and quoted literals/identifiers removed."""
    out: list[str] = []
    i = 0
    n = len(sql)
    while i < n:
        if sql.startswith("--", i):
            newline = sql.find("\n", i)
            i = n if newline < 0 else newline + 1
            out.append(" ")
            continue
        if sql.startswith("/*", i):
            end = sql.find("*/", i + 2)
            i = n if end < 0 else end + 2
            out.append(" ")
            continue
        ch = sql[i]
        if ch in ("'", '"', "`"):
            i += 1
            while i < n:
                if sql[i] == ch:
                    if i + 1 < n and sql[i + 1] == ch:
                        i += 2
                        continue
                    i += 1
                    break
                i += 1
            out.append(" ")
            continue
        if ch == "[":
            end = sql.find("]", i + 1)
            i = n if end < 0 else end + 1
            out.append(" ")
            continue
        out.append(ch.lower())
        i += 1
    return "".join(out)


def _quote_identifier(name: str) -> str:
    return '"' + name.replace('"', '""') + '"'


def _validate_table_schema(
    cur: sqlite3.Cursor,
    table: str,
    sql: str | None,
    expected_columns: dict[str, tuple[str, int, object, int]] | None = None,
) -> None:
    if expected_columns is None:
        expected_columns = EXPECTED_COLUMNS[table]
    if sql is None or not sql.strip():
        raise CheckError(f"表 {table} 缺少有效 CREATE TABLE 结构")
    code = _strip_sql_noise(sql)
    if re.search(r"\bvirtual\b", code):
        raise CheckError(f"表 {table} 是虚拟表，不在支持的业务结构内")
    if re.search(r"\bwithout\s+rowid\b", code):
        raise CheckError(f"表 {table} 不允许 WITHOUT ROWID")
    if re.search(r"\bstrict\b", code):
        raise CheckError(f"表 {table} 不允许 STRICT 表选项")
    has_auto = bool(re.search(r"\bautoincrement\b", code))
    if table in AUTOINCREMENT_TABLES and not has_auto:
        raise CheckError(f"表 {table} 的整数主键缺少 AUTOINCREMENT 约束")
    if table not in AUTOINCREMENT_TABLES and has_auto:
        raise CheckError(f"表 {table} 不应包含 AUTOINCREMENT")

    try:
        info = cur.execute(f"PRAGMA table_xinfo({_quote_identifier(table)})").fetchall()
    except sqlite3.Error as exc:
        raise CheckError(f"无法读取表 {table} 的列结构: {exc}") from exc
    actual: dict[str, tuple[str, int, object, int]] = {}
    for row in info:
        if len(row) < 7:
            raise CheckError(f"表 {table} 的列结构无法识别")
        _cid, name, col_type, notnull, default, pk, hidden = row[:7]
        if hidden != 0:
            raise CheckError(f"表 {table} 包含隐藏/生成列，不在支持结构内: {name!r}")
        if name in actual:
            raise CheckError(f"表 {table} 包含重复列定义: {name!r}")
        actual[str(name)] = (
            _normalize_type(col_type),
            int(notnull),
            _normalize_default(default),
            int(pk),
        )
    expected = {
        name: (
            _normalize_type(col_type),
            int(notnull),
            _normalize_default(default),
            int(pk),
        )
        for name, (col_type, notnull, default, pk) in expected_columns.items()
    }
    missing = sorted(set(expected) - set(actual))
    extra = sorted(set(actual) - set(expected))
    if missing or extra:
        parts = []
        if missing:
            parts.append(f"缺少列 {', '.join(missing)}")
        if extra:
            parts.append(f"额外列 {', '.join(extra)}")
        raise CheckError(f"表 {table} 列不符合业务契约: {'；'.join(parts)}")
    differences = []
    for name in sorted(expected):
        if actual[name] != expected[name]:
            differences.append(
                f"{name} 期望 {expected[name]!r} 实际 {actual[name]!r}"
            )
    if differences:
        raise CheckError(
            f"表 {table} 的列类型/非空/默认值/主键不符合业务契约: "
            + "；".join(differences)
        )


def _validate_indexes(
    cur: sqlite3.Cursor,
    table: str,
    expected: dict[str, tuple[int, str, int, tuple[tuple[str, int, str], ...]]] | None = None,
) -> None:
    if expected is None:
        expected = EXPECTED_INDEXES[table]
    try:
        listed = cur.execute(f"PRAGMA index_list({_quote_identifier(table)})").fetchall()
    except sqlite3.Error as exc:
        raise CheckError(f"无法读取表 {table} 的索引: {exc}") from exc
    actual: dict[str, tuple[int, str, int, tuple[tuple[str, int, str], ...]]] = {}
    for row in listed:
        if len(row) < 5:
            raise CheckError(f"表 {table} 的索引列表无法识别")
        _seq, index_name, unique, origin, partial = row[:5]
        try:
            xinfo = cur.execute(
                f"PRAGMA index_xinfo({_quote_identifier(index_name)})"
            ).fetchall()
        except sqlite3.Error as exc:
            raise CheckError(f"无法读取索引 {index_name} 的列信息: {exc}") from exc
        keys: list[tuple[str, int, str]] = []
        for xrow in xinfo:
            if len(xrow) < 6:
                raise CheckError(f"索引 {index_name} 的列信息无法识别")
            _seqno, cid, col_name, desc, coll, key = xrow[:6]
            if not key:
                continue
            if col_name is None or cid is None or int(cid) < 0:
                raise CheckError(f"索引 {index_name} 使用表达式或无效列，不在支持结构内")
            keys.append((str(col_name), int(desc), str(coll).upper()))
        actual[str(index_name)] = (int(unique), str(origin), int(partial), tuple(keys))
    missing = sorted(set(expected) - set(actual))
    extra = sorted(set(actual) - set(expected))
    if missing or extra:
        parts = []
        if missing:
            parts.append(f"缺少索引 {', '.join(missing)}")
        if extra:
            parts.append(f"额外索引 {', '.join(extra)}")
        raise CheckError(f"表 {table} 的索引不符合业务契约: {'；'.join(parts)}")
    for index_name in sorted(expected):
        if actual[index_name] != expected[index_name]:
            raise CheckError(
                f"表 {table} 的索引 {index_name} 定义不符合业务契约: "
                f"期望 {expected[index_name]!r} 实际 {actual[index_name]!r}"
            )


def _validate_foreign_keys(
    cur: sqlite3.Cursor,
    table: str,
    expected: list[tuple[str, tuple[tuple[str, str], ...], str, str, str]] | None = None,
) -> None:
    try:
        rows = cur.execute(
            f"PRAGMA foreign_key_list({_quote_identifier(table)})"
        ).fetchall()
    except sqlite3.Error as exc:
        raise CheckError(f"无法读取表 {table} 的外键: {exc}") from exc
    grouped: dict[int, dict[str, object]] = {}
    for row in rows:
        if len(row) < 8:
            raise CheckError(f"表 {table} 的外键信息无法识别")
        fk_id, seq, ref_table, from_col, to_col, on_update, on_delete, match = row[:8]
        fk_id = int(fk_id)
        entry = grouped.setdefault(
            fk_id,
            {
                "table": str(ref_table),
                "cols": [],
                "seq": [],
                "on_update": str(on_update).upper(),
                "on_delete": str(on_delete).upper(),
                "match": str(match).upper(),
            },
        )
        entry["cols"].append((str(from_col), str(to_col)))
        entry["seq"].append((int(seq), from_col, to_col))
        # Foreign key clauses should have consistent table/actions; use first.
        if (
            entry["table"] != str(ref_table)
            or entry["on_update"] != str(on_update).upper()
            or entry["on_delete"] != str(on_delete).upper()
            or entry["match"] != str(match).upper()
        ):
            raise CheckError(f"表 {table} 的外键定义不一致")
    actual = []
    for entry in grouped.values():
        ordered = [(str(a), str(b)) for _seq, a, b in sorted(
            entry["seq"], key=lambda item: item[0]
        )]
        actual.append(
            (
                str(entry["table"]),
                tuple(ordered),
                str(entry["on_update"]),
                str(entry["on_delete"]),
                str(entry["match"]),
            )
        )
    if expected is None:
        expected = list(EXPECTED_FOREIGN_KEYS[table])
    if sorted(actual) != sorted(expected):
        missing = [item for item in expected if item not in actual]
        extra = [item for item in actual if item not in expected]
        parts = []
        if missing:
            parts.append(f"缺少外键 {missing!r}")
        if extra:
            parts.append(f"额外外键 {extra!r}")
        if not parts:
            parts.append("外键定义不符合业务契约")
        raise CheckError(f"表 {table} 的外键不符合业务契约: {'；'.join(parts)}")


def _validate_ledger(cur: sqlite3.Cursor) -> list[str]:
    try:
        rows = cur.execute(
            f'SELECT "id", "checksum", "finished_at", "migration_name", "logs", '
            f'"rolled_back_at", "started_at", "applied_steps_count" '
            f'FROM {_quote_identifier(LEDGER_TABLE)}'
        ).fetchall()
    except sqlite3.Error as exc:
        raise CheckError(f"无法读取迁移账本: {exc}") from exc
    if not rows:
        raise CheckError("迁移账本为空，缺少有效迁移记录")
    if len(rows) > len(MIGRATIONS):
        raise CheckError(
            f"迁移账本包含 {len(rows)} 行，超过已知 {len(MIGRATIONS)} 个迁移版本"
        )
    # One row (initial migration only) is the oldest supported historical
    # schema; two rows (init + oauth_bindings) already has all eight tables.
    # Schema-vs-ledger agreement is enforced in _validate_schema().
    names: list[str] = []
    seen_ids: set[str] = set()
    for row in rows:
        (
            migration_id,
            checksum,
            finished_at,
            migration_name,
            logs,
            rolled_back_at,
            started_at,
            applied_steps_count,
        ) = row
        if not isinstance(migration_name, str) or migration_name not in MIGRATION_CHECKSUMS:
            raise CheckError(f"迁移账本包含未知迁移版本: {migration_name!r}")
        if migration_name in names:
            raise CheckError(f"迁移账本包含重复迁移记录: {migration_name!r}")
        names.append(migration_name)
        if not isinstance(migration_id, str) or not UUID_RE.fullmatch(migration_id):
            raise CheckError(f"迁移账本 id 不是有效 UUID: {migration_id!r}")
        normalized_id = migration_id.lower()
        if normalized_id in seen_ids:
            raise CheckError(f"迁移账本包含重复 id: {migration_id!r}")
        seen_ids.add(normalized_id)
        expected_checksum = MIGRATION_CHECKSUMS[migration_name]
        if (
            not isinstance(checksum, str)
            or len(checksum) != 64
            or checksum.lower() != expected_checksum
        ):
            raise CheckError(f"迁移账本 checksum 与已知迁移文件不符: {migration_name!r}")
        if type(started_at) is not int or type(finished_at) is not int:
            raise CheckError(
                f"迁移账本时间戳必须为整数毫秒值（可疑文本或空值）: {migration_name!r}"
            )
        if started_at < 0 or finished_at < started_at:
            raise CheckError(f"迁移账本时间戳异常（finished_at < started_at）: {migration_name!r}")
        if rolled_back_at is not None:
            raise CheckError(f"迁移账本包含已回滚迁移，拒绝作为有效备份: {migration_name!r}")
        if logs not in (None, ""):
            raise CheckError(f"迁移账本包含非空 logs，迁移未干净完成: {migration_name!r}")
        if type(applied_steps_count) is not int or applied_steps_count != 1:
            raise CheckError(
                f"迁移账本 applied_steps_count 必须为 1: {migration_name!r}"
            )
    expected_names = [name for name, _checksum in MIGRATIONS[: len(rows)]]
    unknown = [name for name in names if name not in expected_names]
    if unknown:
        raise CheckError(f"迁移账本包含未知迁移版本: {', '.join(unknown)}")
    missing = [name for name in expected_names if name not in names]
    if missing:
        raise CheckError(f"迁移账本缺失或不连续，缺少: {', '.join(missing)}")
    return expected_names


def _validate_schema(
    cur: sqlite3.Cursor, expected_name: str, require_business_rows: bool
) -> dict[str, object]:
    try:
        objects = cur.execute(
            "SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY type, name"
        ).fetchall()
    except sqlite3.Error as exc:
        raise CheckError(f"无法读取 sqlite_master: {exc}") from exc
    table_sql: dict[str, str | None] = {}
    for type_, name, tbl_name, sql in objects:
        if type_ == "table":
            if name not in ALL_TABLES:
                raise CheckError(f"数据库包含额外表，不在 NectarPush 业务契约内: {name!r}")
            table_sql[name] = sql
        elif type_ == "index":
            if tbl_name not in ALL_TABLES:
                raise CheckError(f"数据库包含属于未知表的索引: {name!r} (table={tbl_name!r})")
        else:
            raise CheckError(
                f"数据库包含不允许的对象类型 {type_!r}: {name!r}（视图/触发器不在支持结构内）"
            )
    if LEDGER_TABLE not in table_sql:
        raise CheckError("数据库缺少迁移账本 _prisma_migrations，无法确认结构版本")
    migration_names = _validate_ledger(cur)
    legacy_init = migration_names == [MIGRATIONS[0][0]]
    if legacy_init:
        expected_tables = ALL_TABLES - {"OAuthBinding"}
        expected_columns_map = {**EXPECTED_COLUMNS, "User": LEGACY_INIT_COLUMNS}
        expected_indexes_map = LEGACY_INIT_INDEXES
        schema_version = "historical-init"
    else:
        expected_tables = ALL_TABLES
        expected_columns_map = EXPECTED_COLUMNS
        expected_indexes_map = EXPECTED_INDEXES
        schema_version = "current"
    missing_tables = sorted(expected_tables - set(table_sql))
    extra_tables = sorted(set(table_sql) - expected_tables)
    if extra_tables:
        raise CheckError(
            f"数据库包含额外表（与迁移账本 {migration_names} 不符）: {', '.join(extra_tables)}"
        )
    if missing_tables:
        raise CheckError(
            f"数据库缺少 NectarPush 必需表（与迁移账本 {migration_names} 不符）: "
            f"{', '.join(missing_tables)}"
        )
    if SEQUENCE_TABLE not in table_sql:
        raise CheckError("数据库缺少 sqlite_sequence 内部表（AUTOINCREMENT 结构异常）")
    if table_sql[SEQUENCE_TABLE] is None:
        # sqlite_sequence is created internally; defensive only.
        raise CheckError("sqlite_sequence 内部表结构异常")

    for table in BUSINESS_TABLES + (LEDGER_TABLE,):
        if table not in expected_tables:
            continue
        _validate_table_schema(
            cur,
            table,
            table_sql.get(table),
            expected_columns=expected_columns_map[table],
        )
        _validate_indexes(cur, table, expected=expected_indexes_map[table])
        _validate_foreign_keys(
            cur, table, expected=list(EXPECTED_FOREIGN_KEYS[table])
        )
    # sqlite_sequence has no indexes/foreign keys; make sure that is true.
    _validate_indexes(cur, SEQUENCE_TABLE)
    _validate_foreign_keys(cur, SEQUENCE_TABLE)
    # Objects loop above rejects CREATE TRIGGER / CREATE VIEW masquerading as
    # tables.  Validate the internal sequence table shape as well.
    try:
        seq_info = cur.execute(f"PRAGMA table_xinfo({_quote_identifier(SEQUENCE_TABLE)})").fetchall()
    except sqlite3.Error as exc:
        raise CheckError(f"无法读取 sqlite_sequence 结构: {exc}") from exc
    seq_cols = [(str(r[1]), _normalize_type(r[2]), int(r[3]), int(r[5]), int(r[6])) for r in seq_info if len(r) >= 7]
    if seq_cols != [("name", "", 0, 0, 0), ("seq", "", 0, 0, 0)]:
        # sqlite_sequence columns have empty declared types; tolerate whitespace.
        if [(c[0], c[2], c[3], c[4]) for c in seq_cols] != [
            ("name", 0, 0, 0),
            ("seq", 0, 0, 0),
        ]:
            raise CheckError("sqlite_sequence 内部表结构异常")

    table_counts: dict[str, int] = {}
    for table in BUSINESS_TABLES:
        if table not in expected_tables:
            continue
        try:
            row = cur.execute(
                f"SELECT COUNT(*) FROM {_quote_identifier(table)}"
            ).fetchone()
        except sqlite3.Error as exc:
            raise CheckError(f"无法统计表 {table} 行数: {exc}") from exc
        table_counts[table] = int(row[0]) if row else 0
    business_rows = sum(table_counts.values())
    if require_business_rows and business_rows <= 0:
        raise CheckError(
            "业务表合计行数为 0（未包含任何业务记录；不把仅含账本/空结构的库当作有效备份）"
        )
    return {
        "database": expected_name,
        "schema_version": schema_version,
        "table_counts": table_counts,
        "business_rows": business_rows,
        "migrations": migration_names,
    }


def _inspect_sqlite_copy(
    db_copy: Path,
    expected_name: str,
    files_info: dict[str, dict[str, object]],
    require_business_rows: bool,
) -> dict[str, object]:
    try:
        file_size = db_copy.stat().st_size
        with open(db_copy, "rb") as handle:
            header = handle.read(100)
    except OSError as exc:
        raise CheckError(f"无法读取数据库文件 {expected_name!r}: {exc}") from exc
    _validate_sqlite_header(header, file_size, expected_name)
    try:
        conn = sqlite3.connect(str(db_copy))
    except sqlite3.Error as exc:
        raise CheckError(f"无法打开 SQLite 数据库: {exc}") from exc
    try:
        try:
            integrity = conn.execute("PRAGMA integrity_check").fetchall()
        except sqlite3.Error as exc:
            raise CheckError(f"SQLite 完整性检查失败或数据库损坏: {exc}") from exc
        if integrity != [("ok",)]:
            detail = "; ".join(":".join(str(x) for x in row) for row in integrity[:3])
            raise CheckError(f"SQLite 完整性检查失败: {detail}")
        try:
            fk_errors = conn.execute("PRAGMA foreign_key_check").fetchall()
        except sqlite3.Error as exc:
            raise CheckError(f"SQLite 外键检查失败: {exc}") from exc
        if fk_errors:
            detail = "; ".join(str(tuple(row)) for row in fk_errors[:3])
            raise CheckError(f"数据库存在外键异常，请先离线核对: {detail}")
        try:
            schema = _validate_schema(
                conn.cursor(), expected_name, require_business_rows
            )
        except sqlite3.Error as exc:
            raise CheckError(f"SQLite 结构校验失败，数据库可能损坏: {exc}") from exc
    finally:
        conn.close()
    main_info = files_info[expected_name]
    result: dict[str, object] = {
        **schema,
        "database_size": main_info["size"],
        "database_sha256": main_info["sha256"],
        "files": files_info,
    }
    return result


def validate_data_dir(
    data_dir: str | os.PathLike[str],
    expected_name: str,
    *,
    require_business_rows: bool = True,
) -> dict[str, object]:
    """Validate an exact SQLite data-directory layout without touching it."""
    validate_database_name(expected_name)
    directory = _validate_dir_path(data_dir)
    entries = _scan_bundle(directory, expected_name)
    ordered = [expected_name] + [
        name for name in sorted(entries) if name != expected_name
    ]
    needed = sum(entries[name].st_size for name in ordered)
    try:
        with tempfile.TemporaryDirectory(prefix="np-sqlite-check-") as tmp:
            tmp_path = Path(tmp)
            free = shutil.disk_usage(tmp_path).free
            if needed > free:
                raise CheckError(
                    f"校验临时目录可用空间不足：需要 {needed} 字节，可用 {free} 字节"
                )
            files_info: dict[str, dict[str, object]] = {}
            for name in ordered:
                size, digest = _copy_regular_file(
                    directory / name,
                    tmp_path / name,
                    expected_size=entries[name].st_size,
                )
                files_info[name] = {"size": size, "sha256": digest}
            return _inspect_sqlite_copy(
                tmp_path / expected_name,
                expected_name,
                files_info,
                require_business_rows,
            )
    except OSError as exc:
        raise CheckError(f"校验数据目录时发生 I/O 错误: {exc}") from exc


# ---------------------------------------------------------------------------
# Stable snapshots, archive packing/extraction
# ---------------------------------------------------------------------------


def _bundle_stat_snapshot(
    directory: Path, expected_name: str
) -> tuple[tuple[str, ...], tuple[int, int, int], tuple[tuple[object, ...], ...]]:
    entries = _scan_bundle(directory, expected_name)
    names = tuple(sorted(entries))
    dir_st = directory.lstat()
    dir_sig = (dir_st.st_dev, dir_st.st_ino, dir_st.st_mtime_ns)
    file_sig = tuple(
        (
            name,
            entries[name].st_dev,
            entries[name].st_ino,
            entries[name].st_size,
            entries[name].st_mtime_ns,
            entries[name].st_ctime_ns,
        )
        for name in names
    )
    return names, dir_sig, file_sig


def snapshot_data_dir(
    source_dir: str | os.PathLike[str],
    dest_dir: str | os.PathLike[str],
    expected_name: str,
) -> dict[str, object]:
    """Take a stable, validated copy of a data directory into a new dest dir."""
    validate_database_name(expected_name)
    source = _validate_dir_path(source_dir, "备份源数据目录")
    dest = Path(dest_dir)
    if not dest.is_absolute():
        raise CheckError(f"快照目标必须是绝对路径: {dest}")
    if dest.exists() or dest.is_symlink():
        raise CheckError(f"快照目标必须不存在（拒绝覆盖）: {dest}")
    try:
        dest.parent.stat()
    except OSError as exc:
        raise CheckError(f"快照父目录不存在: {dest.parent}") from exc

    before = _bundle_stat_snapshot(source, expected_name)
    source_validation = validate_data_dir(source, expected_name)
    mid = _bundle_stat_snapshot(source, expected_name)
    if mid != before:
        raise CheckError("校验期间源数据库文件发生变化，请先停止写入（容器/服务）再备份")
    names = before[0]
    try:
        dest.mkdir(mode=0o700, parents=False, exist_ok=False)
        os.chmod(dest, 0o700)
        copied: dict[str, dict[str, object]] = {}
        for name in names:
            expected_size = next(
                item[3] for item in before[2] if item[0] == name
            )
            size, digest = _copy_regular_file(
                source / name, dest / name, expected_size=expected_size
            )
            copied[name] = {"size": size, "sha256": digest}
        after = _bundle_stat_snapshot(source, expected_name)
        if after != before:
            raise CheckError(
                "备份复制期间源数据库文件发生变化，请先停止写入（容器/服务）再备份"
            )
        expected_files = source_validation["files"]
        if copied != expected_files:
            raise CheckError("备份复制期间源数据库文件内容发生变化，快照与源校验不一致")
        snapshot_validation = validate_data_dir(dest, expected_name)
        if snapshot_validation["files"] != expected_files:
            raise CheckError("快照校验结果与源数据库不一致，拒绝继续")
        return snapshot_validation
    except BaseException:
        shutil.rmtree(dest, ignore_errors=True)
        raise


def _validate_archive_path(archive: str | os.PathLike[str]) -> Path:
    raw = str(archive)
    if not raw:
        raise CheckError("归档路径不能为空")
    p = Path(archive)
    try:
        if p.is_symlink():
            raise CheckError(f"归档路径是符号链接，拒绝读取: {raw!r}")
        st = p.stat()
    except FileNotFoundError as exc:
        raise CheckError(f"归档文件不存在: {raw}") from exc
    except OSError as exc:
        raise CheckError(f"无法访问归档文件 {raw}: {exc}") from exc
    if not stat.S_ISREG(st.st_mode):
        raise CheckError(f"归档不是普通文件: {raw}")
    if st.st_size <= 0:
        raise CheckError(f"归档文件为空: {raw}")
    try:
        with open(p, "rb") as handle:
            magic = handle.read(2)
    except OSError as exc:
        raise CheckError(f"无法读取归档文件 {raw}: {exc}") from exc
    if magic != b"\x1f\x8b":
        raise CheckError(f"归档不是 gzip 格式（缺少 1f8b 魔数）: {raw}")
    return p


def extract_archive(
    archive: str | os.PathLike[str],
    stage: str | os.PathLike[str],
    expected_name: str,
) -> dict[str, object]:
    """Strictly extract a NectarPush backup archive into an empty stage and validate."""
    validate_database_name(expected_name)
    archive_path = _validate_archive_path(archive)
    stage_path = Path(stage)
    if not stage_path.is_absolute():
        raise CheckError(f"暂存目录必须是绝对路径: {stage_path}")
    if stage_path.is_symlink() or not stage_path.is_dir():
        raise CheckError(f"暂存目录无效: {stage_path}")
    try:
        if any(stage_path.iterdir()):
            raise CheckError(f"暂存目录必须为空: {stage_path}")
    except OSError as exc:
        raise CheckError(f"无法读取暂存目录 {stage_path}: {exc}") from exc
    os.chmod(stage_path, 0o700)

    allowed = _allowed_names(expected_name)
    seen: set[str] = set()
    root_dir_seen = False
    member_count = 0
    declared_total = 0
    try:
        initial_free = shutil.disk_usage(stage_path).free
    except OSError as exc:
        raise CheckError(f"无法读取暂存目录可用空间: {exc}") from exc

    try:
        with open(archive_path, "rb") as raw:
            with gzip.GzipFile(fileobj=raw, mode="rb") as gz:
                with tarfile.open(fileobj=gz, mode="r|") as tar:
                    for member in tar:
                        member_count += 1
                        if member_count > len(allowed) + 1:
                            raise CheckError(
                                "归档成员数量超出允许范围（仅允许根目录、单个数据库、SQLite 侧车及 0 字节 <db>.migrate.lock）"
                            )
                        raw_name = member.name
                        if not isinstance(raw_name, str) or not raw_name:
                            raise CheckError("归档包含空成员名或非法名称")
                        if "\x00" in raw_name or "\\" in raw_name:
                            raise CheckError(f"归档成员路径包含非法字符: {raw_name!r}")
                        if raw_name.startswith("/"):
                            raise CheckError(f"归档成员不能使用绝对路径: {raw_name!r}")
                        parts = [
                            part
                            for part in raw_name.split("/")
                            if part not in ("", ".")
                        ]
                        if any(part == ".." for part in parts):
                            raise CheckError(f"归档成员不能包含 '..': {raw_name!r}")
                        if member.isdir():
                            if parts:
                                raise CheckError(f"归档不允许子目录: {raw_name!r}")
                            if raw_name not in (".", "./"):
                                raise CheckError(f"归档根目录条目名称非法: {raw_name!r}")
                            if root_dir_seen:
                                raise CheckError("归档包含重复的根目录/重复成员")
                            root_dir_seen = True
                            continue
                        if not member.isreg():
                            raise CheckError(
                                f"归档包含不允许的成员类型（链接/设备/特殊文件）: {raw_name!r}"
                            )
                        if len(parts) != 1:
                            raise CheckError(f"归档包含非法路径布局: {raw_name!r}")
                        filename = parts[0]
                        if filename not in allowed:
                            raise CheckError(
                                f"归档包含意外文件 {filename!r}；"
                                f"仅允许 {expected_name!r}、其 -wal/-shm/-journal 侧车文件"
                                f"及 0 字节 {_migrate_lock_name(expected_name)!r} Go 迁移锁文件"
                            )
                        if filename == _migrate_lock_name(expected_name) and member.size != 0:
                            raise CheckError(
                                f"Go 迁移锁侧车文件必须为 0 字节: {filename!r}"
                                f"（实际 {member.size} 字节）"
                            )
                        if filename in seen:
                            raise CheckError(f"归档包含重复成员: {filename!r}")
                        if member.size < 0:
                            raise CheckError(f"归档成员大小无效: {filename!r}")
                        declared_total += member.size
                        if declared_total > initial_free:
                            raise CheckError(
                                f"归档解压空间不足：需要至少 {declared_total} 字节，"
                                f"暂存目录可用 {initial_free} 字节"
                            )
                        current_free = shutil.disk_usage(stage_path).free
                        if member.size > current_free:
                            raise CheckError("归档解压空间不足")
                        seen.add(filename)
                        dest = stage_path / filename
                        source = tar.extractfile(member)
                        if source is None:
                            raise CheckError(f"归档成员无法读取: {filename!r}")
                        written = 0
                        out_fd = os.open(
                            dest,
                            os.O_WRONLY
                            | os.O_CREAT
                            | os.O_EXCL
                            | getattr(os, "O_NOFOLLOW", 0),
                            0o600,
                        )
                        try:
                            with os.fdopen(out_fd, "wb", closefd=True) as out, source:
                                while True:
                                    chunk = source.read(1024 * 1024)
                                    if not chunk:
                                        break
                                    out.write(chunk)
                                    written += len(chunk)
                        except BaseException:
                            try:
                                os.unlink(dest)
                            except OSError:
                                pass
                            raise
                        if written != member.size:
                            raise CheckError(
                                f"归档成员长度不符（可能截断）: {filename!r}"
                            )
                        os.chmod(dest, 0o600)
                # tarfile stops at end-of-archive markers; drain gzip to EOF so
                # CRC32/ISIZE, truncation and corruption are always verified.
                while gz.read(1024 * 1024):
                    pass
    except CheckError:
        raise
    except (tarfile.TarError, EOFError, gzip.BadGzipFile, zlib.error) as exc:
        raise CheckError(f"归档损坏、截断或校验失败: {exc}") from exc
    if expected_name not in seen:
        raise CheckError(f"归档缺少数据库文件 {expected_name!r}")
    return validate_data_dir(stage_path, expected_name)


def validate_archive(
    archive: str | os.PathLike[str], expected_name: str
) -> dict[str, object]:
    """Validate an archive in a throw-away stage, returning the full summary."""
    archive_path = _validate_archive_path(archive)
    with tempfile.TemporaryDirectory(prefix="np-archive-check-") as tmp:
        stage = Path(tmp) / "stage"
        stage.mkdir(mode=0o700)
        return extract_archive(archive_path, stage, expected_name)


def pack_snapshot(
    snapshot_dir: str | os.PathLike[str],
    archive_path: str | os.PathLike[str],
    expected_name: str,
) -> dict[str, object]:
    """Pack a validated, stable snapshot into a deterministic tar.gz archive."""
    validate_database_name(expected_name)
    source = _validate_dir_path(snapshot_dir, "快照目录")
    validation = validate_data_dir(source, expected_name)
    entries = _scan_bundle(source, expected_name)
    names = [expected_name] + [name for name in sorted(entries) if name != expected_name]

    archive = Path(archive_path)
    if not archive.is_absolute():
        raise CheckError(f"归档输出路径必须是绝对路径: {archive}")
    if archive.exists() or archive.is_symlink():
        raise CheckError(f"归档输出文件已存在（拒绝覆盖）: {archive}")
    if not archive.parent.is_dir():
        raise CheckError(f"归档输出父目录不存在: {archive.parent}")
    out_fd = -1
    try:
        out_fd = os.open(
            archive,
            os.O_WRONLY
            | os.O_CREAT
            | os.O_EXCL
            | getattr(os, "O_NOFOLLOW", 0),
            0o600,
        )
        with os.fdopen(out_fd, "wb", closefd=True) as raw:
            out_fd = -1
            with gzip.GzipFile(
                filename="", mode="wb", fileobj=raw, mtime=0
            ) as gz:
                with tarfile.open(fileobj=gz, mode="w") as tar:
                    root = tarfile.TarInfo(".")
                    root.type = tarfile.DIRTYPE
                    root.mode = 0o700
                    root.mtime = 0
                    root.uid = 0
                    root.gid = 0
                    root.uname = ""
                    root.gname = ""
                    tar.addfile(root)
                    for name in names:
                        src_path = source / name
                        st = entries[name]
                        info = tarfile.TarInfo(name)
                        info.type = tarfile.REGTYPE
                        info.size = st.st_size
                        info.mode = 0o600
                        info.mtime = 0
                        info.uid = 0
                        info.gid = 0
                        info.uname = ""
                        info.gname = ""
                        flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
                        file_fd = os.open(src_path, flags)
                        try:
                            fst = os.fstat(file_fd)
                            if not stat.S_ISREG(fst.st_mode):
                                raise CheckError(f"快照条目不是普通文件: {src_path}")
                            if fst.st_size != st.st_size:
                                raise CheckError(f"快照文件在打包前发生变化: {src_path}")
                            with os.fdopen(file_fd, "rb", closefd=True) as handle:
                                file_fd = -1
                                tar.addfile(info, handle)
                        finally:
                            if file_fd >= 0:
                                os.close(file_fd)
        os.chmod(archive, 0o600)
    except BaseException:
        if out_fd >= 0:
            try:
                os.close(out_fd)
            except OSError:
                pass
        try:
            archive.unlink()
        except OSError:
            pass
        raise
    return validation


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------


def _add_db_args(parser: argparse.ArgumentParser) -> None:
    parser.add_argument(
        "--database-url",
        default=None,
        help="SQLite DATABASE_URL（缺省按 file:/data/nectarpush.db）",
    )
    parser.add_argument(
        "--expect-name",
        default=None,
        help="显式预期数据库文件名（与 DATABASE_URL 冲突则拒绝）",
    )


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="check_sqlite.py",
        description="严格校验 NectarPush SQLite 数据目录、归档、快照或打包",
    )
    sub = parser.add_subparsers(dest="command", required=True)

    p_dir = sub.add_parser("dir", help="校验数据目录布局与 SQLite 结构")
    p_dir.add_argument("data_dir")
    _add_db_args(p_dir)
    p_dir.add_argument("--mode", choices=("dir", "volume"), default="dir")
    p_dir.add_argument(
        "--strict-mount",
        action="store_true",
        help="核对 DATABASE_URL 路径与所选目录/卷一致",
    )

    p_archive = sub.add_parser("archive", help="严格解包并校验备份归档")
    p_archive.add_argument("archive")
    _add_db_args(p_archive)

    p_snapshot = sub.add_parser("snapshot", help="生成稳定且已校验的快照目录")
    p_snapshot.add_argument("source_dir")
    p_snapshot.add_argument("dest_dir")
    _add_db_args(p_snapshot)
    p_snapshot.add_argument("--mode", choices=("dir", "volume"), default="dir")
    p_snapshot.add_argument("--strict-mount", action="store_true")

    p_pack = sub.add_parser("pack", help="把快照打包为 tar.gz 归档")
    p_pack.add_argument("snapshot_dir")
    p_pack.add_argument("archive")
    _add_db_args(p_pack)

    return parser


def _dispatch(args: argparse.Namespace) -> dict[str, object]:
    if args.command == "archive":
        name, _path = _effective_name_and_path(args.database_url, args.expect_name)
        return validate_archive(args.archive, name)
    if args.command == "pack":
        name, _path = _effective_name_and_path(args.database_url, args.expect_name)
        return pack_snapshot(args.snapshot_dir, args.archive, name)
    # dir / snapshot share strict mount handling
    name, path = _effective_name_and_path(args.database_url, args.expect_name)
    data_dir = args.data_dir if args.command == "dir" else args.source_dir
    verify_mount_location(
        name,
        path,
        mode=args.mode,
        data_dir=data_dir if args.mode == "dir" else None,
        strict_mount=args.strict_mount,
    )
    if args.command == "dir":
        return validate_data_dir(args.data_dir, name)
    return snapshot_data_dir(args.source_dir, args.dest_dir, name)


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        result = _dispatch(args)
    except CheckError as exc:
        print(f"错误：{exc}", file=sys.stderr)
        return 1
    except (OSError, sqlite3.Error) as exc:
        print(f"错误：{exc}", file=sys.stderr)
        return 1
    print(json.dumps(result, ensure_ascii=False, indent=2, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
