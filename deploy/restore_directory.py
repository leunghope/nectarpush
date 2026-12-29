"""Validate an archive offline, then swap directories or populate a fresh Docker volume."""

import argparse
import gzip
import os
from pathlib import Path
import re
import shutil
import sqlite3
import subprocess
import sys
import tarfile
import tempfile
import time
from contextlib import closing


def docker(*args):
    return subprocess.run(["docker", *args], check=True, stdout=subprocess.PIPE,
                          text=True, timeout=60).stdout.strip()


def running(name):
    value = docker("inspect", "-f", "{{.State.Running}}", name)
    if value not in ("true", "false"):
        raise RuntimeError("容器状态未知")
    return value == "true"


def start(name):
    docker("start", name)
    for _ in range(60):
        state = docker("inspect", "-f",
                       "{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}", name)
        if state in ("healthy", "running"):
            return
        if state != "starting":
            break
        time.sleep(1)
    raise RuntimeError("容器未通过启动检查")


def inspect_target(path, archive, force):
    target = path.resolve(strict=True)
    protected = (Path.home(), Path.cwd(), Path(__file__).resolve().parent)
    if (not target.is_dir() or path.is_symlink() or target.is_mount()
            or len(target.parts) < 3 or target in archive.parents
            or any(target == p or target in p.parents for p in protected)):
        raise ValueError("拒绝使用系统路径、挂载根、符号链接、项目根或归档所在目录")
    if any(target.iterdir()):
        if not force:
            raise ValueError("目标非空，需确认后使用 --force")
        if not any(is_database(p) for p in target.iterdir()):
            raise ValueError("目标非空且未识别到数据库，请改用独立空目录")
    return target


def is_database(path):
    return path.suffix in (".db", ".sqlite", ".sqlite3") and not path.is_symlink() and path.is_file()


def check_database(stage):
    databases = [p for p in stage.iterdir() if is_database(p)]
    if len(databases) != 1:
        raise ValueError("需要在归档根目录提供一个 SQLite 数据库")
    with closing(sqlite3.connect(databases[0].as_uri() + "?mode=ro", uri=True)) as db:
        tables = {r[0] for r in db.execute("SELECT name FROM sqlite_master WHERE type='table'")}
        required = {"User", "Message", "MessageDelivery", "Channel", "Webhook", "_prisma_migrations"}
        if not required <= tables:
            raise ValueError("缺少 NectarPush 数据表或迁移记录表")
        if db.execute("PRAGMA integrity_check").fetchall() != [("ok",)]:
            raise ValueError("SQLite 完整性检查失败")
        if db.execute("PRAGMA foreign_key_check").fetchone():
            raise ValueError("数据库存在外键异常，请先离线核对")
    return databases[0].name


def unpack(archive, stage):
    # Read through the gzip trailer, even when tar stops at the first end marker.
    with gzip.open(archive, "rb") as stream:
        while stream.read(1024 * 1024):
            pass
    with tarfile.open(archive, "r:gz") as tar:
        budget = shutil.disk_usage(stage).free
        for item in tar:
            name = Path(item.name)
            if name.is_absolute() or ".." in name.parts or not (item.isfile() or item.isdir()):
                raise ValueError("归档含非法路径、链接或特殊文件")
            budget -= item.size
            if budget < 0:
                raise ValueError("可用空间不足")
            output = stage / name
            if item.isdir():
                output.mkdir(parents=True, exist_ok=True)
            else:
                output.parent.mkdir(parents=True, exist_ok=True)
                with tar.extractfile(item) as src, output.open("xb") as dst:
                    shutil.copyfileobj(src, dst)
    return check_database(stage)


def restore_volume(args):
    if args.force or args.container or not args.image or args.image.startswith("-"):
        raise ValueError("命名卷模式需要辅助镜像，不允许覆盖或操作容器")
    if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]+", args.volume):
        raise ValueError("请用 -v 或 NP_VOLUME 指定新的 Docker 卷名")
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="np-volume-") as work:
        stage = Path(work).resolve()
        if "," in str(stage):
            raise ValueError("临时目录路径不能包含逗号")
        database = unpack(args.archive.resolve(strict=True), stage)
        docker("image", "inspect", args.image)
        # Docker may silently reuse an existing volume. Only a fresh volume gets our label.
        docker("volume", "create", "--label", f"nectarpush.restore={stage.name}", args.volume)
        label = docker("volume", "inspect", "--format",
                       '{{index .Labels "nectarpush.restore"}}', args.volume)
        if label != stage.name:
            raise ValueError("拒绝复用已有卷，请指定其他新卷名")
        print("已创建新卷，失败时请保留排查，切勿挂载未验证的卷", args.volume, flush=True)
        subprocess.run([
            "docker", "run", "--rm", "--entrypoint", "sh",
            "--mount", f"type=bind,source={stage},target=/restore,readonly",
            "--mount", f"type=volume,source={args.volume},target=/data,volume-nocopy",
            args.image, "-ec", """
                test -f "/restore/$1"
                contents=$(ls -A /data)
                test -z "$contents"
                cp -R /restore/. /data/
                diff -r /restore /data >/dev/null
            """, "restore", database,
        ], check=True)
    print("新卷写入和比对完成，尚未切换挂载。请独立验收并保留原卷", args.volume)


def restore(args):
    os.umask(0o077)
    archive = args.archive.resolve(strict=True)
    target = inspect_target(args.directory, archive, args.force)
    workspace = Path(tempfile.mkdtemp(dir=target.parent, prefix=".np-restore-"))
    stage, previous = workspace / "staged", workspace / "previous"
    print("恢复工作目录", workspace, flush=True)
    stage.mkdir()
    unpack(archive, stage)
    original = target.stat()
    restart = args.container and running(args.container)
    if restart:
        docker("stop", args.container)
    switched = False
    try:
        inspect_target(args.directory, archive, args.force)
        if not os.path.samestat(original, target.stat()):
            raise RuntimeError("恢复期间目标目录已被替换")
        target.rename(previous)
        stage.rename(target)
        switched = True
        if restart:
            start(args.container)
    except BaseException:
        # Never swap under a live writer. Preserve both copies for manual recovery.
        if switched:
            if restart and running(args.container):
                docker("stop", args.container)
            target.rename(workspace / "failed")
        if previous.exists():
            previous.rename(target)
            print("已回滚到原目录", target, file=sys.stderr)
        if restart:
            start(args.container)
        raise
    print("目录恢复成功，原目录保留于", previous)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("archive", type=Path)
    target = parser.add_mutually_exclusive_group(required=True)
    target.add_argument("directory", type=Path, nargs="?")
    target.add_argument("--volume")
    parser.add_argument("--image")
    parser.add_argument("--container")
    parser.add_argument("--force", action="store_true")
    try:
        args = parser.parse_args()
        if args.volume is not None:
            restore_volume(args)
        else:
            restore(args)
    except (OSError, EOFError, ValueError, RuntimeError, tarfile.TarError,
            sqlite3.Error, subprocess.SubprocessError) as exc:
        print("恢复失败", exc, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
