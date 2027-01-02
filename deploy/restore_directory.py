#!/usr/bin/env python3
"""Strictly validate a NectarPush backup and restore it to a directory or fresh Docker volume.

The restore flow never guesses the target.  Directory restores extract and validate
the backup into a private workspace next to the target, stop the named container
only when it was running, re-check the target, atomically swap directories, and
roll back to the original directory if anything fails.  A non-empty target is
rejected unless --replace-existing is explicit, and even then the target must be
a valid NectarPush SQLite data directory.  Named-volume restores only write into
a freshly created, labeled volume and never touch an existing volume or container.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import sqlite3
import stat
import subprocess
import sys
import tarfile
import tempfile
import time
from pathlib import Path

import check_sqlite
from check_sqlite import (
    CheckError,
    extract_archive,
    snapshot_data_dir,
    validate_archive,
    validate_data_dir,
)


VOLUME_NAME_RE = re.compile(r"[a-zA-Z0-9][a-zA-Z0-9_.-]+")
CONTAINER_NAME_RE = re.compile(r"[a-zA-Z0-9][a-zA-Z0-9_.-]*")


class RestoreError(RuntimeError):
    """A restore operation could not be completed safely."""


# ---------------------------------------------------------------------------
# Docker helpers (directory/volume restores only use these when requested)
# ---------------------------------------------------------------------------


def _docker(*args: str) -> str:
    try:
        completed = subprocess.run(
            ["docker", *args],
            check=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=60,
        )
    except FileNotFoundError as exc:
        raise RestoreError("未找到 docker 命令；容器/命名卷恢复需要 Docker，请安装或改用目录恢复") from exc
    except subprocess.TimeoutExpired as exc:
        raise RestoreError(f"docker {' '.join(args[:2])} 超时") from exc
    except subprocess.CalledProcessError as exc:
        detail = (exc.stderr or exc.stdout or "").strip()
        if len(detail) > 1500:
            detail = detail[:1500] + "…"
        raise RestoreError(
            f"docker {' '.join(args[:2])} 失败（退出码 {exc.returncode}）: {detail}"
        ) from exc
    return completed.stdout.strip()


def _validate_container_name(name: str) -> str:
    if not name or not CONTAINER_NAME_RE.fullmatch(name):
        raise RestoreError("容器名不合法；只接受字母、数字、点、下划线和连字符")
    return name


def _container_running(name: str) -> bool:
    value = _docker("inspect", "-f", "{{.State.Running}}", name)
    if value not in ("true", "false"):
        raise RestoreError(f"无法确认容器 {name!r} 的运行状态")
    return value == "true"


def _start_container(name: str) -> None:
    _docker("start", name)
    for _ in range(60):
        state = _docker(
            "inspect",
            "-f",
            "{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}",
            name,
        )
        if state in ("healthy", "running"):
            return
        if state in ("unhealthy", "exited", "dead", "created", "removing"):
            break
        if state not in ("starting", "health_status: starting"):
            break
        time.sleep(1)
    raise RestoreError(f"容器 {name!r} 未通过启动/健康检查（最后状态：{state}）")


def _validate_image_reference(image: str | None) -> str:
    if not image:
        raise RestoreError("命名卷恢复需要 --image（镜像必须声明非 root 运行身份）")
    if image.startswith("-") or any(ch.isspace() or ch in ",\x00" for ch in image):
        raise RestoreError("镜像名不合法")
    return image


def _validate_volume_name(name: str) -> str:
    if not name or not VOLUME_NAME_RE.fullmatch(name):
        raise RestoreError("卷名不合法；只接受字母、数字、点、下划线和连字符")
    return name


# ---------------------------------------------------------------------------
# Backup source resolution
# ---------------------------------------------------------------------------


def resolve_backup(path: str | os.PathLike[str]) -> tuple[str, Path]:
    """Resolve a backup argument to ('archive', file) or ('bundle', directory).

    A backup argument may be one .tar.gz archive, an unpacked backup/data
    directory containing the database, or a backup root directory containing
    one or more .tar.gz archives (the newest by filename is selected).
    """
    raw = Path(path)
    if not raw.is_absolute():
        raw = Path.cwd() / raw
    try:
        st = raw.lstat()
    except FileNotFoundError as exc:
        raise CheckError(f"备份路径不存在: {path}") from exc
    except OSError as exc:
        raise CheckError(f"无法访问备份路径 {path}: {exc}") from exc
    if stat.S_ISLNK(st.st_mode):
        raise CheckError("备份路径是符号链接，拒绝读取")
    if stat.S_ISREG(st.st_mode):
        if not raw.name.endswith(".tar.gz") or len(raw.name) <= len(".tar.gz"):
            raise CheckError("归档文件名必须以 .tar.gz 结尾")
        try:
            resolved = raw.resolve(strict=True)
        except OSError as exc:
            raise CheckError(f"无法解析归档路径: {exc}") from exc
        return "archive", resolved
    if not stat.S_ISDIR(st.st_mode):
        raise CheckError("备份路径必须是普通归档文件或目录")
    try:
        entries = list(raw.iterdir())
    except OSError as exc:
        raise CheckError(f"无法读取备份目录 {path}: {exc}") from exc
    if not entries:
        raise CheckError("备份目录为空，拒绝恢复")
    archives: list[Path] = []
    bundle_candidate = False
    for entry in entries:
        try:
            est = entry.lstat()
        except OSError:
            bundle_candidate = True
            continue
        if stat.S_ISDIR(est.st_mode) and not stat.S_ISLNK(est.st_mode):
            continue
        if stat.S_ISREG(est.st_mode) and entry.name.endswith(".tar.gz") and len(entry.name) > len(".tar.gz"):
            archives.append(entry)
        else:
            bundle_candidate = True
    if bundle_candidate or not archives:
        # Let the strict directory validator report the exact layout/problem.
        return "bundle", raw.resolve(strict=True)
    latest = sorted(archives, key=lambda item: item.name)[-1]
    return "archive", latest.resolve(strict=True)


def validate_backup_path(
    backup: str | os.PathLike[str], expected_name: str
) -> tuple[str, Path, dict[str, object]]:
    kind, source = resolve_backup(backup)
    if kind == "archive":
        return kind, source, validate_archive(source, expected_name)
    return kind, source, validate_data_dir(source, expected_name)


# ---------------------------------------------------------------------------
# Directory restore
# ---------------------------------------------------------------------------


def _validate_target_directory(
    raw_target: str | os.PathLike[str], source: Path, expected_name: str
) -> Path:
    target_path = Path(raw_target)
    if not target_path.is_absolute():
        raise RestoreError("恢复目标必须是绝对路径")
    try:
        st = target_path.lstat()
    except FileNotFoundError as exc:
        raise RestoreError("恢复目标目录不存在；请先创建空目录，工具不会自动创建") from exc
    except OSError as exc:
        raise RestoreError(f"无法访问恢复目标: {exc}") from exc
    if stat.S_ISLNK(st.st_mode):
        raise RestoreError("拒绝符号链接作为恢复目标")
    if not stat.S_ISDIR(st.st_mode):
        raise RestoreError("恢复目标必须是目录")
    try:
        target = target_path.resolve(strict=True)
    except OSError as exc:
        raise RestoreError(f"无法解析恢复目标: {exc}") from exc
    if len(target.parts) < 3 or target == Path("/") or target.is_mount():
        raise RestoreError("拒绝使用系统路径或挂载根作为恢复目标")
    protected = (
        Path.home().resolve(),
        Path.cwd().resolve(),
        Path(__file__).resolve().parent,
    )
    if any(target == p or target in p.parents for p in protected):
        raise RestoreError("拒绝使用用户主目录、当前目录或 deploy 目录及其父目录作为恢复目标")
    if target == source or target in source.parents:
        raise RestoreError("备份来源不能位于恢复目标内部（或等于恢复目标）")
    if not os.access(target.parent, os.W_OK):
        raise RestoreError("恢复目标的父目录不可写，无法创建原子交换工作区")
    return target


def _apply_identity(root: Path, uid: int, gid: int, mode: int) -> None:
    try:
        for path in (root, *root.rglob("*")):
            st = path.lstat()
            if stat.S_ISLNK(st.st_mode):
                raise RestoreError("恢复副本中出现符号链接")
            if st.st_uid != uid or st.st_gid != gid:
                os.chown(path, uid, gid, follow_symlinks=False)
        os.chmod(root, mode)
    except RestoreError:
        raise
    except OSError as exc:
        raise RestoreError(
            f"无法把恢复副本设置为目标身份 {uid}:{gid}（目录权限 {mode:o}）：{exc}；"
            "需要以目标用户或获授权的宿主机 root 执行，原目录不会被替换"
        ) from exc


def _restore_directory(
    args: argparse.Namespace, kind: str, source: Path, expected_name: str
) -> dict[str, object]:
    os.umask(0o077)
    target = _validate_target_directory(args.data_dir, source, expected_name)
    entries = list(target.iterdir())
    was_empty = not entries
    if not was_empty:
        if not args.replace_existing:
            raise RestoreError(
                "恢复目标非空，拒绝覆盖已有数据；请改用独立空目录，"
                "或确认后显式使用 --replace-existing（原目录会完整保留为 previous）"
            )
        # Replacement is only allowed when the existing target is itself a valid,
        # strictly-shaped NectarPush data directory.
        try:
            validate_data_dir(target, expected_name)
        except CheckError as exc:
            raise RestoreError(
                f"目标非空且不是可替换的合法 NectarPush 数据目录，拒绝覆盖：{exc}"
            ) from exc
    original_stat = target.stat()
    container = args.container
    if container is not None:
        _validate_container_name(container)
    workspace: Path | None = None
    previous: Path | None = None
    switched = False
    restart = False
    stage_info: dict[str, object] = {}
    try:
        workspace = Path(tempfile.mkdtemp(prefix=".np-restore-", dir=str(target.parent)))
        os.chmod(workspace, 0o700)
        stage = workspace / "stage"
        if kind == "archive":
            stage.mkdir(mode=0o700)
            stage_info = extract_archive(source, stage, expected_name)
        else:
            stage_info = snapshot_data_dir(source, stage, expected_name)
        _apply_identity(
            stage,
            original_stat.st_uid,
            original_stat.st_gid,
            stat.S_IMODE(original_stat.st_mode),
        )
        if container is not None:
            restart = _container_running(container)
            if restart:
                _docker("stop", "-t", "-1", container)
                if _container_running(container):
                    raise RestoreError("未确认容器已停止，拒绝替换数据目录")
        # Re-check the target after extraction and (if any) container stop.
        if not target.exists() or not os.path.samestat(original_stat, target.stat()):
            raise RestoreError("恢复期间目标目录已被替换")
        if was_empty and list(target.iterdir()):
            raise RestoreError("恢复期间原本空的目标目录出现新内容，拒绝替换")
        if not was_empty:
            try:
                validate_data_dir(target, expected_name)
            except CheckError as exc:
                raise RestoreError(f"恢复期间目标目录内容发生变化，拒绝覆盖：{exc}") from exc
        previous = workspace / "previous"
        target.rename(previous)
        stage.rename(target)
        switched = True
        if restart:
            _start_container(container)
    except BaseException as exc:
        rollback_ok = True
        try:
            if switched:
                if restart and _container_running(container):
                    # 停机未确认时保留现场，禁止移动仍在写入的数据目录。
                    _docker("stop", "-t", "-1", container)
                    if _container_running(container):
                        raise RestoreError("回滚前容器仍在运行，已保留恢复工作区")
                failed = workspace / "failed"  # type: ignore[operator]
                target.rename(failed)
                previous.rename(target)  # type: ignore[union-attr]
                print(f"恢复失败，已回滚到原数据目录：{target}", file=sys.stderr)
                if restart:
                    try:
                        _start_container(container)  # type: ignore[arg-type]
                    except Exception as restart_exc:
                        rollback_ok = False
                        print(
                            f"警告：目标目录已回滚，但旧容器未能重新启动：{restart_exc}",
                            file=sys.stderr,
                        )
            elif previous is not None and previous.exists() and not target.exists():
                previous.rename(target)
                print(f"恢复失败，已还原原数据目录：{target}", file=sys.stderr)
                if restart:
                    try:
                        if not _container_running(container):  # type: ignore[arg-type]
                            _start_container(container)  # type: ignore[arg-type]
                    except Exception as restart_exc:
                        rollback_ok = False
                        print(
                            f"警告：目标目录未变，但旧容器未能重新启动：{restart_exc}",
                            file=sys.stderr,
                        )
            elif restart and target.exists():
                # Stopped only to make the swap; no swap happened, so start it again.
                try:
                    if not _container_running(container):  # type: ignore[arg-type]
                        _start_container(container)  # type: ignore[arg-type]
                except Exception as restart_exc:
                    rollback_ok = False
                    print(
                        f"警告：恢复未交换数据，但旧容器未能重新启动：{restart_exc}",
                        file=sys.stderr,
                    )
            else:
                print(f"恢复失败，原数据目录未改动：{target}", file=sys.stderr)
        except Exception as rollback_exc:
            rollback_ok = False
            preserved = workspace / "previous" if workspace is not None else None
            print(
                f"严重：恢复失败且自动回滚未完成：{rollback_exc}；"
                f"原目录可能保留在 {preserved}，请人工核对",
                file=sys.stderr,
            )
        if workspace is not None and rollback_ok:
            has_previous = (workspace / "previous").exists()
            has_failed = (workspace / "failed").exists()
            if not has_previous and not has_failed:
                shutil.rmtree(workspace, ignore_errors=True)
        raise
    result: dict[str, object] = {
        "mode": "directory",
        "restored_to": str(target),
        "previous_data": str(previous),
        "workspace": str(workspace),
        "database": expected_name,
        "backup": str(source),
        "backup_kind": kind,
    }
    result.update(stage_info)
    return result


# ---------------------------------------------------------------------------
# Named-volume restore
# ---------------------------------------------------------------------------


def _restore_volume(
    args: argparse.Namespace, kind: str, source: Path, expected_name: str
) -> dict[str, object]:
    if args.replace_existing:
        raise RestoreError("命名卷模式拒绝 --replace-existing/--force；请只恢复到新卷")
    if args.container is not None:
        raise RestoreError("命名卷模式不接受 --container；请使用新的独立卷并另行切换")
    image = _validate_image_reference(args.image)
    volume = _validate_volume_name(args.volume)
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="np-volume-") as work:
        work_path = Path(work).resolve()
        stage = work_path / "data"
        if "," in str(stage):
            raise RestoreError("临时目录路径不能包含逗号")
        if kind == "archive":
            stage.mkdir(mode=0o700)
            stage_info = extract_archive(source, stage, expected_name)
        else:
            stage_info = snapshot_data_dir(source, stage, expected_name)
        raw_identity = _docker("image", "inspect", "--format", "{{.Config.User}}", image)
        if not raw_identity:
            raise RestoreError(
                "辅助镜像未声明运行身份（Config.User 为空），拒绝按 root 写入数据卷；"
                "请使用固定非 root 用户的 Go 镜像"
            )
        match = re.fullmatch(r"(\d+)(?::(\d+))?", raw_identity)
        if not match:
            raise RestoreError(
                f"辅助镜像必须以数字 UID[:GID] 运行，当前 Config.User={raw_identity!r}；"
                "请使用固定非 root 用户的 Go 镜像"
            )
        uid = int(match.group(1))
        gid = int(match.group(2) or 0)
        if uid == 0:
            raise RestoreError("辅助镜像运行身份不能是 root（UID 0）")
        label_value = work_path.name
        # Docker silently reuses an existing volume when the name exists.  Only a
        # newly created volume gets our unique label; a stale label means reuse.
        labels = ["--label", f"nectarpush.restore={label_value}"]
        run_id = os.environ.get("NP_RUN_ID", "")
        if re.fullmatch(r"[0-9a-f]{24}", run_id) and volume == f"np-{run_id}-restored":
            labels += ["--label", f"np.run={run_id}"]
        _docker("volume", "create", *labels, volume)
        label = _docker(
            "volume", "inspect", "--format", '{{index .Labels "nectarpush.restore"}}', volume
        )
        if label != label_value:
            raise RestoreError("拒绝复用已有卷，请指定其他新的卷名")
        print(
            f"已创建新卷 {volume}，失败时请保留排查，切勿挂载未验证的卷",
            file=sys.stderr,
        )
        try:
            _docker(
                "run",
                "--rm",
                "--user",
                "0:0",
                "--network",
                "none",
                "--entrypoint",
                "sh",
                "--mount",
                f"type=bind,source={stage},target=/restore,readonly",
                "--mount",
                f"type=volume,source={volume},target=/data,volume-nocopy",
                image,
                "-ec",
                """
                    test -f "/restore/$1"
                    contents=$(ls -A /data)
                    test -z "$contents"
                    cp -R /restore/. /data/
                    diff -r /restore /data >/dev/null
                    chown -R "$2:$3" /data
                    chmod 0750 /data
                """,
                "restore",
                expected_name,
                str(uid),
                str(gid),
            )
            # Verify access as the image's runtime identity before declaring usable.
            _docker(
                "run",
                "--rm",
                "--user",
                f"{uid}:{gid}",
                "--network",
                "none",
                "--entrypoint",
                "sh",
                "--mount",
                f"type=volume,source={volume},target=/data",
                image,
                "-ec",
                """
                    test -r "/data/$1"
                    test -w "/data/$1"
                    test -w /data
                    test -f "/data/$1"
                    probe="/data/.np-write-check-$$"
                    : > "$probe"
                    rm -f "$probe"
                """,
                "verify",
                expected_name,
            )
        except Exception:
            print(
                f"新卷 {volume} 写入/校验失败，卷已保留供排查；请勿挂载未验证的卷",
                file=sys.stderr,
            )
            raise
    result: dict[str, object] = {
        "mode": "volume",
        "volume": volume,
        "database": expected_name,
        "backup": str(source),
        "backup_kind": kind,
        "runtime_uid": uid,
        "runtime_gid": gid,
        "image": image,
    }
    result.update(stage_info)
    return result


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------


def _add_common(parser: argparse.ArgumentParser) -> None:
    parser.add_argument(
        "--database-url",
        default=None,
        help="用于推导预期数据库文件名/路径的 DATABASE_URL；拒绝远端地址",
    )
    parser.add_argument(
        "--expect-name",
        default=None,
        help="显式指定预期数据库文件名（须与 DATABASE_URL 一致）",
    )


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="校验并恢复 NectarPush SQLite 备份（严格校验、失败保护、不覆盖已有数据）"
    )
    sub = parser.add_subparsers(dest="command", required=True)
    validate = sub.add_parser("validate", help="仅校验备份，不写入任何数据目录")
    _add_common(validate)
    validate.add_argument("--backup", required=True, help="归档文件、备份目录或备份根目录")
    restore = sub.add_parser("restore", help="校验并恢复到目录或全新命名卷")
    _add_common(restore)
    restore.add_argument("--backup", required=True, help="归档文件、备份目录或备份根目录")
    target = restore.add_mutually_exclusive_group(required=True)
    target.add_argument("--data-dir", help="已存在的目标目录（绝对路径）")
    target.add_argument("--volume", help="要新建的 Docker 卷名")
    restore.add_argument("--image", default=None, help="命名卷恢复所用辅助镜像")
    restore.add_argument("--container", default=None, help="目录恢复时需停止/重启的容器名")
    restore.add_argument(
        "--replace-existing",
        "--force",
        dest="replace_existing",
        action="store_true",
        help="显式允许替换非空且校验合法的数据目录（原目录保留在 workspace/previous）",
    )
    return parser


def _dispatch(args: argparse.Namespace) -> dict[str, object]:
    expected_name = check_sqlite.resolve_expected_database_name(
        args.database_url, expect_name=args.expect_name
    )
    if args.command == "validate":
        kind, source, info = validate_backup_path(args.backup, expected_name)
        result: dict[str, object] = {
            "mode": "validate",
            "backup": str(source),
            "backup_kind": kind,
            "database": expected_name,
        }
        result.update(info)
        return result
    if args.command == "restore":
        kind, source = resolve_backup(args.backup)
        if args.volume is not None:
            if args.image is None and os.environ.get("NP_IMAGE"):
                args.image = os.environ["NP_IMAGE"]
            return _restore_volume(args, kind, source, expected_name)
        if args.image is not None:
            raise RestoreError("目录恢复不接受 --image")
        return _restore_directory(args, kind, source, expected_name)
    raise RestoreError(f"未知命令: {args.command}")


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        result = _dispatch(args)
    except (CheckError, RestoreError, OSError, sqlite3.Error, tarfile.TarError, EOFError, ValueError) as exc:
        print(f"错误：{exc}", file=sys.stderr)
        return 1
    print(json.dumps(result, ensure_ascii=False, indent=2, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
