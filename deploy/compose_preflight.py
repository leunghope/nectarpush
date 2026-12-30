#!/usr/bin/env python3
"""Preflight validation before invoking ``docker compose``.

Compose's ``${NP_DATA_DIR:?}`` interpolation only checks that the variable is set and
non-empty; it does not reject a relative host path.  This script is called by
``deploy/compose.sh`` before any Compose subcommand runs, and rejects:

* missing or empty ``SESSION_SECRET`` / ``NP_DATA_DIR``;
* a relative ``NP_DATA_DIR``;
* a missing or non-directory ``NP_DATA_DIR`` (Compose must never create a host
  directory implicitly; the Compose file also sets ``create_host_path: false``).

It reads the same default ``.env`` as Compose (in the deploy directory) or an explicit
``--env-file`` passed through from the Compose arguments.  Shell environment variables
override values from the file.  Secret values are never printed.
"""
from __future__ import annotations

import os
from pathlib import Path
import re
import sys

USAGE = (
    "用法: python3 -B deploy/compose_preflight.py [--script-dir DIR] "
    "[--env-file PATH] [--] [compose-args...]"
)

_ENV_KEY = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")
_INLINE_COMMENT = re.compile(r"[ \t]+#.*$")


class PreflightError(Exception):
    """Invalid or unsafe Compose environment."""


def _decode_double_quoted(value: str) -> str:
    """Decode the small escape subset Compose documents for double-quoted values."""
    out: list[str] = []
    index = 0
    escapes = {"n": "\n", "r": "\r", "t": "\t", '"': '"', "\\": "\\"}
    while index < len(value):
        char = value[index]
        if char == "\\" and index + 1 < len(value):
            nxt = value[index + 1]
            if nxt in escapes:
                out.append(escapes[nxt])
                index += 2
                continue
        out.append(char)
        index += 1
    return "".join(out)


def parse_env_file(path: Path) -> dict[str, str]:
    """Parse the subset of Compose .env syntax needed for preflight validation.

    Supports comments, blank lines, optional ``export`` prefix, single/double quoted
    values and unquoted inline comments.  Unsupported lines are ignored rather than
    guessed; the two required keys are validated strictly afterwards.
    """
    try:
        text = path.read_text(encoding="utf-8")
    except OSError as exc:
        raise PreflightError(f"无法读取环境文件 {path}: {exc}") from exc
    except UnicodeDecodeError as exc:
        raise PreflightError(f"环境文件不是有效 UTF-8：{path}") from exc
    values: dict[str, str] = {}
    for lineno, raw in enumerate(text.splitlines(), 1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("export ") or line.startswith("export\t"):
            line = line[7:].lstrip()
        if "=" not in line:
            continue
        key, value = line.split("=", 1)
        key = key.strip()
        if not _ENV_KEY.fullmatch(key):
            continue
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
            quote = value[0]
            value = value[1:-1]
            if quote == '"':
                value = _decode_double_quoted(value)
        else:
            value = _INLINE_COMMENT.sub("", value).rstrip()
        values[key] = value
    return values


def _scan_args(argv: list[str]) -> tuple[Path | None, list[str]]:
    script_dir: Path | None = None
    env_files: list[str] = []
    index = 0
    while index < len(argv):
        arg = argv[index]
        if arg == "--":
            index += 1
            continue
        if arg == "--script-dir" and index + 1 < len(argv):
            script_dir = Path(argv[index + 1])
            index += 2
            continue
        if arg.startswith("--script-dir="):
            script_dir = Path(arg.split("=", 1)[1])
            index += 1
            continue
        if arg == "--env-file" and index + 1 < len(argv):
            env_files.append(argv[index + 1])
            index += 2
            continue
        if arg.startswith("--env-file="):
            env_files.append(arg.split("=", 1)[1])
            index += 1
            continue
        index += 1
    return script_dir, env_files


def resolve_inputs(script_dir: Path, env_files: list[str]) -> tuple[str | None, str | None]:
    file_values: dict[str, str] = {}
    if env_files:
        for name in env_files:
            file_values.update(parse_env_file(Path(name)))
    else:
        default_env = script_dir / ".env"
        if default_env.is_file():
            file_values.update(parse_env_file(default_env))

    def value_of(key: str) -> str | None:
        # Compose precedence: shell environment wins even when set to an empty string.
        if key in os.environ:
            return os.environ[key]
        return file_values.get(key)

    return value_of("NP_DATA_DIR"), value_of("SESSION_SECRET")


def validate(data_dir: str | None, session_secret: str | None) -> None:
    problems: list[str] = []
    if session_secret is None or not session_secret.strip():
        problems.append("SESSION_SECRET 未设置或为空（Compose 必填，请设置为 >=32 字符随机串）")
    if data_dir is None or data_dir == "":
        problems.append("NP_DATA_DIR 未设置或为空（Compose 必填，必须是已存在的绝对路径目录）")
    else:
        if any(char in data_dir for char in ("\x00", "\n", "\r")):
            problems.append("NP_DATA_DIR 含非法控制字符")
        elif not os.path.isabs(data_dir):
            problems.append(f"NP_DATA_DIR 必须是绝对路径，拒绝相对路径：{data_dir}")
        elif not os.path.isdir(data_dir):
            problems.append(
                f"NP_DATA_DIR 不存在或不是目录：{data_dir}（必须预先创建并赋给 10001:10001；"
                "不会自动创建宿主目录，Compose 已设置 create_host_path: false）"
            )
    if problems:
        raise PreflightError("\n".join(problems))


def main(argv: list[str]) -> int:
    script_dir, env_files = _scan_args(argv)
    if script_dir is None:
        script_dir = Path(__file__).resolve().parent
    try:
        data_dir, session_secret = resolve_inputs(script_dir, env_files)
        validate(data_dir, session_secret)
    except PreflightError as exc:
        print(f"错误：Compose 启动前校验失败：{exc}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
