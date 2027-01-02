#!/usr/bin/env python3
"""NectarPush 临时资源。状态与证据独立于可回收目录，只接受本机、本用户的精确 Run ID。"""
from __future__ import annotations

import argparse
import contextlib
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tempfile
import time
from typing import Iterator

if __name__ == "__main__":
    # lifecycle_docker 只按模块名 lifecycle 解析 require 抛出的异常；命令行入口
    # 必须与模块导入入口指向同一模块对象，避免 __main__.Unsafe 与 lifecycle.Unsafe 分叉。
    sys.modules.setdefault("lifecycle", sys.modules[__name__])

UID = os.getuid()
ROOT = Path(__file__).resolve().parents[1]
STATE = Path(os.environ.get("NP_LIFECYCLE_HOME", Path.home() / ".local/state/nectarpush")).absolute()
SCRATCH = Path("/tmp").resolve() / f"np-{UID}"
ENV = os.getenv("NP_ENVIRONMENT", "local")
ENVIRONMENTS = {"local", "test", "ci", "staging"}
ID = re.compile("[0-9a-f]{24}")
KINDS = {"postgres": {"postgres"}, "mysql": {"mysqld"}, "api": {"np", "np-go"},
         "fixture": {"python", "python3", "Python", "node"}}
ERROR = 73


class Unsafe(Exception):
    """仅使用固定的错误码，不记录命令行、环境、服务输出或文件内容。"""


def require(ok: object, reason: str) -> None:
    if not ok:
        raise Unsafe(reason)


def writable() -> None:
    require(ENV in ENVIRONMENTS and all(
        os.getenv(key, "").strip().lower() not in {"production", "prod", "live"}
        for key in ("APP_ENV", "DEPLOY_ENV", "NP_ENV", "ENVIRONMENT", "NODE_ENV")
    ), "production-or-unknown-environment")


def private(path: Path, create: bool = False) -> os.stat_result:
    require(path.resolve() == path, "path-alias")
    if create:
        path.mkdir(mode=0o700, parents=True, exist_ok=True)
    info = path.lstat()
    require(stat.S_ISDIR(info.st_mode) and info.st_uid == UID and
            info.st_mode & 0o077 == 0 and not path.is_mount(), "unsafe-directory")
    return info


def check_tree(path: Path) -> None:
    """拒绝跨设备、挂载（含 Linux bind）和链接。目录必须由当前用户独占。"""
    dev = path.lstat().st_dev
    require(path.resolve() == path and not path.is_mount(), "link-or-mount")
    mounts = Path("/proc/self/mountinfo")
    if mounts.exists():
        for line in mounts.read_text().splitlines():
            target = Path(line.split()[4].replace(r"\040", " "))
            require(target != path and path not in target.parents, "nested-mount")

    def check(item: Path) -> None:
        info = item.lstat()
        require(info.st_uid == UID and info.st_dev == dev and not stat.S_ISLNK(info.st_mode),
                "foreign-file-link-or-mount")
        if stat.S_ISDIR(info.st_mode):
            require(not item.is_mount(), "nested-mount")
            for child in item.iterdir():
                check(child)
    check(path)


def busy(*options: str) -> bool:
    result = subprocess.run(["lsof", "-nP", "-w", "-Fp", *options],
                            capture_output=True, timeout=25)
    require(result.returncode in (0, 1) and not result.stderr, "occupancy-check-failed")
    return bool(result.stdout)


def unused(path: Path) -> None:
    check_tree(path)
    args = ["+D", str(path)] if path.is_dir() else [str(path)]
    require(not busy(*args), "open-files")


def port_listening(port: int) -> bool:
    return busy(f"-iTCP:{port}", "-sTCP:LISTEN")


def run_processes(run: dict) -> list[int]:
    """列出同用户、环境中带本 Run ID 的进程；只读扫描，不据此发信号。"""
    # 扫描进程自身不属于受管工作，避免 ps 的继承环境成为虚假的残留。
    scan_env = dict(os.environ)
    scan_env.pop("NP_RUN_ID", None)
    result = subprocess.run(
        ["ps", "eww", "-ww", "-A", "-o", "pid=,stat=,uid=,command="],
        capture_output=True, text=True, timeout=10, env=scan_env,
    )
    require(result.returncode == 0, "process-scan-failed")
    token = "NP_RUN_ID=" + run["id"]
    found: list[int] = []
    for line in result.stdout.splitlines():
        parts = line.split(None, 3)
        if len(parts) < 4:
            continue
        pid, flags, user, command = parts
        if not pid.isdigit() or int(pid) == os.getpid() or flags.startswith("Z"):
            continue
        if int(user) == UID and token in command:
            found.append(int(pid))
    return sorted(found)


def identity(pid: int) -> str | None:
    require(pid > 1, "invalid-pid")
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return None
    p = subprocess.run(["ps", "-p", str(pid), "-o", "uid=,stat=,lstart=,comm="],
                       text=True, capture_output=True, timeout=5, env={**os.environ, "LC_ALL": "C"})
    if p.returncode == 1 and not p.stderr:
        return None
    require(p.returncode == 0, "process-inspection-failed")
    user, flags, fingerprint = p.stdout.strip().split(None, 2)
    require(int(user) == UID, "foreign-pid")
    return None if flags.startswith("Z") else fingerprint


def fingerprint(run: dict, pid: int, kind: str) -> str | None:
    value = identity(pid)
    if value is None:
        return None
    binary = Path(value.split()[-1]).name
    require(binary in KINDS[kind] or (kind == "fixture" and re.fullmatch(r"python3\.\d+", binary)),
            "wrong-process-kind")
    # 所有受管服务均将标准输出、日志或工作目录绑定到本轮私有目录。
    files = subprocess.run(["lsof", "-w", "-nP", "-p", str(pid), "-Fn"],
                           capture_output=True, text=True, timeout=10)
    require(files.returncode == 0 and any(line.startswith("n" + run["work"] + "/")
            for line in files.stdout.splitlines()), "missing-process-anchor")
    return hashlib.sha256(value.encode()).hexdigest()


def worker_fingerprint(pid: int) -> str | None:
    """跨 exec 稳定的 worker 身份：pid+uid+lstart，不含会随 exec 变化的 comm。"""
    require(pid > 1, "invalid-pid")
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return None
    p = subprocess.run(["ps", "-p", str(pid), "-o", "uid=,stat=,lstart="],
                       text=True, capture_output=True, timeout=5,
                       env={**os.environ, "LC_ALL": "C"})
    if p.returncode == 1 and not p.stderr:
        return None
    require(p.returncode == 0, "process-inspection-failed")
    user, flags, started = p.stdout.strip().split(None, 2)
    require(int(user) == UID, "foreign-pid")
    return None if flags.startswith("Z") else f"{pid}:{UID}:{started}"


def location(key: str) -> Path:
    require(bool(ID.fullmatch(key)), "invalid-run-id")
    return STATE / key


def save(run: dict) -> None:
    folder = location(run["id"])
    with tempfile.NamedTemporaryFile("w", dir=folder, delete=False) as out:
        json.dump(run, out, sort_keys=True, indent=2)
        out.flush()
        os.fsync(out.fileno())
    os.replace(out.name, folder / "run.json")


def load(key: str, *, inventory: bool = False) -> dict:
    private(STATE)
    folder = location(key)
    private(folder)
    path = folder / "run.json"
    require(stat.S_ISREG(path.lstat().st_mode) and path.stat().st_uid == UID, "invalid-record")
    run = json.loads(path.read_text())
    require(run["id"] == key and run["uid"] == UID and run["host"] == socket.gethostname()
            and run["work"] == str(SCRATCH / key) and (inventory or run["environment"] == ENV),
            "foreign-run")
    return run


@contextlib.contextmanager
def lock(path: Path) -> Iterator[None]:
    fd = os.open(path, os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Unsafe("active-run-or-workspace") from None
        yield
    finally:
        os.close(fd)


def owned(run: dict) -> Path:
    private(SCRATCH)
    path = Path(run["work"])
    info = private(path)
    expected = run.get("inode")
    if expected is None and run.get("status") == "preparing" and path.parent == SCRATCH:
        # create 在 mkdir work 与写回 inode 之间崩溃：仅接受本用户私有、位于本 Run 路径的目录。
        expected = [info.st_dev, info.st_ino]
        run["inode"] = expected
        save(run)
    require([info.st_dev, info.st_ino] == expected, "directory-replaced")
    return path


def worker_state(run: dict) -> str | None:
    """返回 None 表示已登记 worker 不再存活，否则返回活跃类别。"""
    if "worker" not in run:
        return None
    current = worker_fingerprint(run["worker"])
    if current is None:
        return None
    return "worker-active" if current == run.get("worker_identity") else "worker-identity-changed"


def worker_check(pid: int, expected: object) -> str:
    """核对 worker 当前身份，返回 same/exited/changed/failed；检查异常不改判为可信号。"""
    try:
        current = worker_fingerprint(pid)
    except (Unsafe, OSError, subprocess.SubprocessError):
        return "failed"
    if current is None:
        return "exited"
    return "same" if current == expected else "changed"


def report_worker_check(state: str) -> None:
    if state == "changed":
        print("[lifecycle] worker-identity-changed", file=sys.stderr)
    elif state == "failed":
        print("[lifecycle] worker-identity-check-failed", file=sys.stderr)


def job() -> str:
    return ":".join(os.getenv("GITHUB_" + k, "") for k in ("RUN_ID", "RUN_ATTEMPT", "JOB"))


def audit() -> int:
    if not os.path.lexists(STATE):
        return 0
    private(STATE)
    pending = 0
    for directory in STATE.iterdir():
        if not ID.fullmatch(directory.name):
            continue
        try:
            run = load(directory.name, inventory=True)
            if run["environment"] != ENV or run["status"] == "clean":
                continue
            live = run["status"] in {"preparing", "running", "closing"} and (
                time.time() < run["until"] if run["ci"] else
                identity(run["owner"]) == run["owner_identity"])
            print(f'[lifecycle] {directory.name} {"active" if live else "pending"}', file=sys.stderr)
            pending += int(not live)
        except (Unsafe, OSError, ValueError, KeyError, TypeError):
            print(f"[lifecycle] {directory.name} invalid-or-other-environment", file=sys.stderr)
            pending += 1
    return ERROR if pending else 0


def create(purpose: str, ci: bool) -> tuple[dict, dict]:
    writable()
    private(STATE, True)
    private(SCRATCH, True)
    require(audit() == 0, "pending-resources-review-required")
    key = secrets.token_hex(12)
    folder = location(key)
    folder.mkdir(mode=0o700)
    evidence = folder / "evidence"
    evidence.mkdir(mode=0o700)
    work = SCRATCH / key
    run = dict(id=key, uid=UID, host=socket.gethostname(), environment=ENV, purpose=purpose,
               created=time.time(), status="preparing", work=str(work), evidence=str(evidence),
               owner=os.getpid(), owner_identity=identity(os.getpid()), services=[], docker=[],
               intents=[], cleanup_history=[], phase="created",
               ci=ci, job=job() if ci else "", until=time.time() + 10800, result=None)
    save(run)
    work.mkdir(mode=0o700)
    info = private(work)
    run.update(inode=[info.st_dev, info.st_ino], status="running")
    save(run)
    values = dict(NP_RUN_ID=key, NP_RUN_PURPOSE=purpose, NP_RUN_RECORD=str(folder / "run.json"), NP_RUN_WORK=str(work), NP_RUN_EVIDENCE=str(evidence),
                  TMPDIR=str(work), TMP=str(work), TEMP=str(work), COMPOSE_PROJECT_NAME="np-" + key)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        values["NP_E2E_PORT"] = os.getenv("NP_E2E_PORT", str(sock.getsockname()[1]))
    print(f"[lifecycle] run={key} evidence={evidence}", file=sys.stderr, flush=True)
    return run, values


def stop(run: dict, item: dict) -> None:
    pid, port = item["pid"], item["port"]
    if item["status"] == "stopped":
        return
    current = fingerprint(run, pid, item["kind"])
    if current is not None:
        require(current == item["identity"], "pid-reused")
        require(not busy(f"-iTCP:{port}", "-sTCP:ESTABLISHED"), "connected-client")
        require(fingerprint(run, pid, item["kind"]) == current, "process-changed")
        # postgres smart shutdown、mysqld 正常停机和 Go graceful shutdown 均接收 TERM。
        os.kill(pid, signal.SIGTERM)
        deadline = time.monotonic() + 30
        while identity(pid) is not None:
            require(time.monotonic() < deadline, "shutdown-timeout")
            time.sleep(.15)
    # 即使登记进程已退出，也要确认端口没有被复用的其他监听者占着；不复用它者发信号。
    require(not port_listening(port), "port-still-bound")
    item.update(status="stopped", stopped=time.time())
    save(run)


OUTPUTS = ("apps/web/dist", "apps/api-go/bin/np", "apps/api-go/internal/web/dist")


def build_lock() -> Path:
    info = ROOT.stat()
    return SCRATCH / f"build-{info.st_dev}-{info.st_ino}.lock"


def isolate_outputs(run: dict) -> None:
    # 不递归清空旧构建。先在项目同卷私有目录托管旧产物，结束后按原路径交还。
    holder = build_lock().with_suffix(".owner")
    require(not holder.exists(), "workspace-needs-recovery")
    prior = location(run["id"]) / "prior"
    entries = []
    for name in OUTPUTS:
        path = ROOT / name
        require(path.resolve() == path, "build-path-alias")
        existed = path.exists()
        if existed:
            unused(path)
        entries.append(dict(index=len(entries), existed=existed, status="preparing"))
    prior.mkdir(mode=0o700)
    require(prior.stat().st_dev == ROOT.stat().st_dev, "different-workspace-device")
    run.update(build_root=str(ROOT), outputs=entries)
    save(run)
    try:
        fd = os.open(holder, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        with os.fdopen(fd, "w") as out:
            out.write(run["id"])
            out.flush()
            os.fsync(out.fileno())
    except FileExistsError:
        run.update(build_root=None, outputs=[])
        save(run)
        raise Unsafe("workspace-needs-recovery") from None
    for entry in run["outputs"]:
        i = entry["index"]
        path, saved = ROOT / OUTPUTS[i], prior / str(i)
        entry["status"] = "moving"
        save(run)
        if entry["existed"]:
            path.rename(saved)
        entry["status"] = "isolated"
        save(run)
        if i == 2:
            path.mkdir()
            (path / ".gitkeep").touch()


def _next_path(work: Path, prefix: str) -> Path:
    candidate = work / prefix
    n = 0
    while os.path.lexists(candidate):
        n += 1
        candidate = work / f"{prefix}-{n}"
    return candidate


def _quarantine_generated(run: dict, entry: dict, path: Path) -> None:
    """无法证明属于本轮的新产物不删除：移入隐私状态目录隔离并记录。"""
    folder = location(run["id"])
    require(folder.stat().st_dev == path.lstat().st_dev, "different-workspace-device")
    box = folder / "quarantine"
    box.mkdir(mode=0o700, exist_ok=True)
    private(box)
    stamp = time.strftime("%Y%m%dT%H%M%S", time.gmtime())
    target = box / f"output-{entry['index']}-{stamp}"
    n = 0
    while os.path.lexists(target):
        n += 1
        target = box / f"output-{entry['index']}-{stamp}-{n}"
    path.rename(target)
    entry["quarantined"] = str(target)


def _synthetic_output(entry: dict, path: Path) -> bool:
    """隔离阶段为内嵌 Web 占位创建的仅含 .gitkeep 的目录。"""
    return (entry["index"] == 2 and path.is_dir() and not path.is_symlink()
            and sorted(child.name for child in path.iterdir()) == [".gitkeep"])


def restore_outputs(run: dict, *, continuous_owner: bool,
                    preserve_generated: bool = False) -> None:
    if not run.get("build_root"):
        return
    holder = build_lock().with_suffix(".owner")
    require(run["build_root"] == str(ROOT), "wrong-workspace")
    prior = location(run["id"]) / "prior"
    private(prior)
    entries = run.get("outputs", [])
    if not holder.exists():
        # 保存托管意图后、创建 holder 前中断：此时尚未移动任何原产物。
        require(entries and all(entry["status"] == "preparing" for entry in entries)
                and not any(prior.iterdir()), "missing-build-holder")
        for entry in entries:
            entry["status"] = "restored"
        prior.rmdir()
        run.update(build_root=None, outputs=[], build_recovered=time.time())
        save(run)
        return
    info = holder.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid == UID and info.st_mode & 0o077 == 0
            and info.st_size == len(run["id"]) and holder.read_text() == run["id"], "wrong-workspace")
    worker_ran = bool(run.get("worker"))
    for entry in reversed(run["outputs"]):
        if entry["status"] == "restored":
            continue
        i = entry["index"]
        path, saved = ROOT / OUTPUTS[i], prior / str(i)
        require(path.resolve() == path and not saved.is_symlink(), "build-path-alias")
        if entry["status"] == "preparing":
            # 尚未进入移动步骤，原路径保持原样。
            entry["status"] = "restored"
            save(run)
            continue
        if entry["existed"] and not saved.exists():
            require(entry["status"] == "moving" and path.exists(), "missing-baseline")
        else:
            if path.exists():
                unused(path)
                if continuous_owner:
                    path.rename(_next_path(owned(run), f"generated-{i}"))
                elif not worker_ran and _synthetic_output(entry, path):
                    path.rename(_next_path(owned(run), f"generated-{i}"))
                elif preserve_generated:
                    _quarantine_generated(run, entry, path)
                else:
                    require(False, "unverified-generated-output:" + OUTPUTS[i])
            if entry["existed"]:
                require(saved.exists(), "missing-baseline")
                saved.rename(path)
        entry["status"] = "restored"
        save(run)
    prior.rmdir()
    holder.unlink()
    run["build_root"] = None
    save(run)
    if any(entry.get("quarantined") for entry in entries):
        raise Unsafe("quarantined-generated-output")


def cleanup(run: dict, *, continuous_build_owner: bool = False,
            preserve_generated: bool = False, trigger: str = "run") -> int:
    if run["status"] == "clean":
        return 0
    history = run.setdefault("cleanup_history", [])
    errors: list[str] = []
    run.update(status="closing", archived=time.time())
    save(run)
    work = Path(run["work"])
    work_ok = False
    try:
        if os.path.lexists(work):
            try:
                owned(run)
                work_ok = True
            except (Unsafe, OSError, KeyError, TypeError, ValueError) as error:
                errors.append(str(error) if isinstance(error, Unsafe) else type(error).__name__)
        if run.get("phase") == "launching" and "worker" not in run:
            # 启动器尚未登记自身：扫描同用户、环境中带本 Run ID 的进程。
            try:
                strays = run_processes(run)
                if strays:
                    errors.append(f"worker-unregistered:{strays[0]}")
            except (Unsafe, OSError, subprocess.SubprocessError) as error:
                errors.append(str(error) if isinstance(error, Unsafe) else type(error).__name__)
        for item in reversed(run["services"]):
            try:
                stop(run, item)
            except (Unsafe, OSError, subprocess.SubprocessError) as error:
                errors.append(str(error) if isinstance(error, Unsafe) else type(error).__name__)
        if run["docker"]:
            try:
                from lifecycle_docker import release
                release(run, save, busy, require)
            except (Unsafe, OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
                errors.append(str(error) if isinstance(error, Unsafe) else type(error).__name__)
        try:
            worker = worker_state(run)
            if worker:
                errors.append(worker)
        except (Unsafe, OSError, subprocess.SubprocessError) as error:
            errors.append(str(error) if isinstance(error, Unsafe) else type(error).__name__)
        try:
            remaining = run_processes(run)
            if remaining:
                errors.append(f"processes-remain:{remaining[0]}")
        except (Unsafe, OSError, subprocess.SubprocessError) as error:
            errors.append(str(error) if isinstance(error, Unsafe) else type(error).__name__)
        # 启动意图不得永久 pending：首次清理记为需复核的 blocked；审计后无监听且无残留进程时收尾为 abandoned。
        for item in run.get("intents", []):
            if item["status"] == "pending":
                item.update(status="blocked", reason="unresolved-at-cleanup", closed=time.time())
                errors.append(f"unresolved-intent:{item['id']}:{item['kind']}:{item['port']}")
            elif item["status"] == "blocked" and item.get("reason") == "unresolved-at-cleanup":
                if port_listening(item["port"]):
                    errors.append(f"intent-port-listening:{item['id']}:{item['port']}")
                else:
                    item.update(status="abandoned", reason="port-free-after-audit", closed=time.time())
        if not errors:
            restore_outputs(run, continuous_owner=continuous_build_owner,
                            preserve_generated=preserve_generated)
        if not errors and work_ok:
            unused(work)
            require(shutil.rmtree.avoids_symlink_attacks, "unsafe-rmtree")
            shutil.rmtree(owned(run))
        if not errors:
            require(not os.path.lexists(work), "directory-remains")
    except (Unsafe, OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        errors.append(str(error) if isinstance(error, Unsafe) else type(error).__name__)
    outcome = "blocked" if errors else "clean"
    # 失败历史只追加不覆盖：二次恢复不得抹掉首次失败与原始返回值证据。
    history.append(dict(at=time.time(), trigger=trigger, status=outcome,
                        errors=list(errors), result=run.get("result"),
                        work_present=os.path.lexists(work)))
    run.update(status=outcome, errors=errors, checked=time.time())
    save(run)
    print(f'[lifecycle] {run["id"]} {run["status"]} {" ".join(errors)}', file=sys.stderr)
    if errors:
        print("::error::NectarPush cleanup requires review " + run["id"], file=sys.stderr)
    return ERROR if errors else 0


def worker_main(argv: list[str]) -> int:
    """由 execute 启动的受管 worker 入口：先登记自身，再 exec 目标命令。"""
    writable()
    require(len(argv) >= 2 and argv[0] == "--", "missing-command")
    key = os.environ.get("NP_RUN_ID", "")
    folder = location(key)
    with lock(folder / "edit"):
        run = load(key)
        require(run["status"] == "running" and run.get("phase") == "launching"
                and "worker" not in run, "worker-launch-rejected")
        require(str(owned(run)) == os.getenv("NP_RUN_WORK")
                and os.getenv("TMPDIR") == run["work"], "inactive-or-wrong-run")
        run.update(worker=os.getpid(), worker_identity=worker_fingerprint(os.getpid()),
                   phase="running")
        save(run)
    os.execvp(argv[1], argv[1:])
    return ERROR


def execute(args: argparse.Namespace) -> int:
    cmd = args.command
    require(len(cmd) >= 2 and cmd[0] == "--", "missing-command")
    run, values = create(args.purpose, False)
    folder = location(run["id"])
    rc = ERROR
    cancelled = []
    child: subprocess.Popen | None = None

    def cancel(number: int, _frame: object) -> None:
        if not cancelled:
            cancelled.append(128 + number)

    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, cancel)
    with lock(folder / "lease"), contextlib.ExitStack() as stack:
        try:
            if args.purpose in ("verify", "e2e"):
                stack.enter_context(lock(build_lock()))
                isolate_outputs(run)
            with lock(folder / "edit"):
                current = load(run["id"])
                current.update(phase="launching")
                save(current)
            wrapper = [sys.executable, "-B", str(Path(__file__).resolve()),
                       "__worker", "--", *cmd[1:]]
            child = subprocess.Popen(wrapper, start_new_session=True, env={**os.environ, **values})
            deadline = time.monotonic() + 10
            while True:
                # save 使用原子替换；轮询不加锁，避免与 worker 短暂持有的 edit 锁冲突。
                current = load(run["id"])
                if current.get("worker") == child.pid or child.poll() is not None:
                    break
                require(time.monotonic() < deadline, "worker-registration-timeout")
                time.sleep(.02)
            start = time.monotonic()
            while child.poll() is None:
                if args.timeout and time.monotonic() - start >= args.timeout and not cancelled:
                    cancelled.append(124)
                if cancelled:
                    with lock(folder / "edit"):
                        run = load(run["id"])
                        run.update(result=cancelled[0], archived=time.time())
                        save(run)
                    if child.poll() is None:
                        state = worker_check(child.pid, run.get("worker_identity"))
                        if state != "same":
                            report_worker_check(state)
                        else:
                            # 注册过的服务必须逐个核验连接，不能随进程组一起停。
                            grouped = not any(x["status"] == "started" for x in run["services"])
                            same_group = False
                            if grouped:
                                try:
                                    same_group = os.getpgid(child.pid) == child.pid
                                except ProcessLookupError:
                                    same_group = False
                            state = worker_check(child.pid, run.get("worker_identity"))
                            if state != "same":
                                # 二次核验失败、身份变化或进程已退出时禁止发送任何终止信号。
                                report_worker_check(state)
                            elif grouped and same_group:
                                os.killpg(child.pid, signal.SIGTERM)
                            else:
                                child.terminate()
                    try:
                        child.wait(timeout=30)
                    except subprocess.TimeoutExpired:
                        print("[lifecycle] worker-still-active", file=sys.stderr)
                    break
                time.sleep(.1)
            rc = cancelled[0] if cancelled else child.returncode
            if rc < 0:
                rc = 128 - rc
        finally:
            run = load(run["id"])
            run["result"] = rc
            if child is not None and child.returncode is not None and "worker_returncode" not in run:
                raw = child.returncode
                run["worker_returncode"] = raw if raw >= 0 else 128 - raw
            try:
                worker = worker_state(run)
            except (Unsafe, OSError, subprocess.SubprocessError):
                worker = "worker-check-failed"
            if worker:
                run.update(status="blocked", errors=[worker])
                run.setdefault("cleanup_history", []).append(dict(
                    at=time.time(), trigger="worker-active", status="blocked",
                    errors=[worker], result=run.get("result"),
                    work_present=os.path.lexists(run["work"])))
                save(run)
                failed = ERROR
            else:
                failed = cleanup(run, continuous_build_owner=args.purpose in ("verify", "e2e"),
                                 trigger="run")
    return rc or failed


def main() -> int:
    os.umask(0o077)
    if len(sys.argv) >= 2 and sys.argv[1] == "__worker":
        return worker_main(sys.argv[2:])
    parser = argparse.ArgumentParser()
    sub = parser.add_subparsers(dest="action", required=True)
    sub.add_parser("audit")
    sub.add_parser("ci-begin")
    sub.add_parser("ci-finish")
    sub.add_parser("check")
    recover = sub.add_parser("recover")
    recover.add_argument("--id", required=True)
    mode = recover.add_mutually_exclusive_group()
    mode.add_argument("--apply", action="store_true")
    mode.add_argument("--dry-run", action="store_true")
    recover.add_argument("--preserve-generated", action="store_true")
    run_cmd = sub.add_parser("run")
    run_cmd.add_argument("--timeout", type=float, default=0)
    run_cmd.add_argument("--purpose", choices=["verify", "e2e", "tls", "parity", "test", "drill"], default="test")
    run_cmd.add_argument("command", nargs=argparse.REMAINDER)
    track = sub.add_parser("track")
    track.add_argument("kind", choices=KINDS)
    track.add_argument("pid", type=int)
    track.add_argument("port", type=int)
    track.add_argument("--intent")
    intent = sub.add_parser("intent")
    intent.add_argument("kind", choices=KINDS)
    intent.add_argument("port", type=int)
    close_intent = sub.add_parser("intent-close")
    close_intent.add_argument("id")
    close_intent.add_argument("--reason", choices=["start-failed"], required=True)
    sub.add_parser("stop").add_argument("pid", type=int)
    sub.add_parser("docker-plan").add_argument("role", choices=["mysql", "postgres", "network", "volume", "entrypoint", "image"])
    args = parser.parse_args()
    if args.action == "audit":
        return audit()
    writable()
    if args.action == "run":
        return execute(args)
    if args.action == "ci-begin":
        require(ENV == "ci" and os.getenv("GITHUB_RUN_ID") and os.getenv("GITHUB_ENV"), "not-ci")
        run, values = create("ci", True)
        with open(os.environ["GITHUB_ENV"], "a") as out:
            for name, val in values.items():
                require("\n" not in val and "\r" not in val, "invalid-env-value")
                print(f"{name}={val}", file=out)
        return 0
    key = getattr(args, "id", os.getenv("NP_RUN_ID", ""))
    folder = location(key)
    run = load(key)
    if args.action == "recover" and not args.apply:
        print(key, run["status"], run["purpose"], run["work"])
        require(not args.preserve_generated, "preserve-requires-apply")
        if os.path.lexists(run["work"]):
            check_tree(owned(run))
        for item in run["services"]:
            print(item["kind"], item["pid"], item["port"], item["status"])
        for item in run.get("intents", []):
            print("intent", item["id"], item["kind"], item["port"], item["status"])
        if run.get("build_root"):
            for entry in run.get("outputs", []):
                path = ROOT / OUTPUTS[entry["index"]]
                print("build-output", OUTPUTS[entry["index"]], entry["status"],
                      "present" if os.path.lexists(path) else "absent")
        for item in run["docker"]:
            print("docker", item["role"], item["status"])
        return 0
    if args.action in ("recover", "ci-finish"):
        with lock(folder / "lease"), lock(folder / "edit"):
            run = load(key)
            if args.action == "ci-finish":
                require(run["ci"] and job() == run["job"] and ENV == "ci", "wrong-job")
                result = os.getenv("NP_JOB_RESULT", "unknown")
                run["job_result"] = result if result in {"success", "failure", "cancelled", "skipped"} else "unknown"
                if run.get("result") is None:
                    run["result"] = run["job_result"]
            else:
                require(not run["ci"] or time.time() >= run["until"] or run["status"] != "running", "job-active")
                if "worker" in run and run["status"] != "clean":
                    require(identity(run["worker"]) is None, "worker-active")
            preserve = bool(getattr(args, "preserve_generated", False))
            if run.get("build_root"):
                with lock(build_lock()):
                    return cleanup(run, preserve_generated=preserve, trigger=args.action)
            return cleanup(run, preserve_generated=preserve, trigger=args.action)
    with lock(folder / "edit"):
        run = load(key)
        require(run["purpose"] == os.getenv("NP_RUN_PURPOSE") and run["status"] == "running" and str(owned(run)) == os.getenv("NP_RUN_WORK")
                and os.getenv("TMPDIR") == run["work"], "inactive-or-wrong-run")
        if run["ci"]:
            require(run["job"] == job() and time.time() < run["until"], "wrong-or-expired-job")
        else:
            require(identity(run["owner"]) == run["owner_identity"], "inactive-owner")
        if args.action == "track":
            require(0 < args.port <= 65535, "invalid-port")
            # 同端口可在旧服务正常停止并核实释放后按轮次复用；活跃登记和同 PID 始终拒绝。
            require(not any(s["pid"] == args.pid or
                            (s["port"] == args.port and s.get("status") != "stopped")
                            for s in run["services"]), "service-already-tracked")
            value = fingerprint(run, args.pid, args.kind)
            if value is None and args.intent:
                matches = [item for item in run.get("intents", []) if item["id"] == args.intent]
                require(matches, "unknown-intent")
                item = matches[-1]
                require(item["status"] == "pending" and item["kind"] == args.kind
                        and item["port"] == args.port, "intent-mismatch")
                item.update(status="abandoned", reason="service-exited", closed=time.time())
                save(run)
            require(value, "service-exited")
            service = dict(kind=args.kind, pid=args.pid, port=args.port,
                           identity=value, created=time.time(), status="started")
            if args.intent:
                matches = [item for item in run.get("intents", []) if item["id"] == args.intent]
                require(matches, "unknown-intent")
                item = matches[-1]
                require(item["status"] == "pending" and item["kind"] == args.kind
                        and item["port"] == args.port, "intent-mismatch")
                item.update(status="tracked", pid=args.pid, identity=value, tracked=time.time())
                service["intent"] = args.intent
            run["services"].append(service)
        elif args.action == "intent":
            require(0 < args.port <= 65535, "invalid-port")
            ident = secrets.token_hex(8)
            run.setdefault("intents", []).append(dict(id=ident, kind=args.kind, port=args.port,
                                                       created=time.time(), status="pending"))
            save(run)
            print(ident)
            return 0
        elif args.action == "intent-close":
            matches = [item for item in run.get("intents", []) if item["id"] == args.id]
            require(matches, "unknown-intent")
            item = matches[-1]
            require(item["status"] == "pending", "intent-not-pending")
            require(not port_listening(item["port"]), "port-listening")
            item.update(status="abandoned", reason=args.reason, closed=time.time())
        elif args.action == "stop":
            match = [s for s in run["services"] if s["pid"] == args.pid]
            require(match, "unregistered-service")
            stop(run, match[-1])
        elif args.action == "docker-plan":
            from lifecycle_docker import daemon
            target = daemon()
            require(target and run.setdefault("daemon", target) == target, "different-docker-daemon")
            require(not any(item["role"] == args.role for item in run["docker"]), "duplicate-role")
            run["docker"].append(dict(role=args.role, created=time.time(), status="planned"))
        else:
            return 0
        save(run)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (Unsafe, OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError) as exc:
        print("[lifecycle] blocked:", str(exc) if isinstance(exc, Unsafe) else type(exc).__name__, file=sys.stderr)
        sys.exit(ERROR)
