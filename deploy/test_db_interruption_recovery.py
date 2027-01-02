#!/usr/bin/env python3
"""真实数据库控制端中断与单 Run ID 恢复回归。

只在隔离的私有任务目录中运行，使用本机 MySQL 8.4 / PostgreSQL 17 临时实例：
  * 子进程建立受管 tls Run，启动六个数据库实例并以 KEEP 移交；
  * 模拟控制端用 os._exit(86) 跳过钩子，不杀任何数据库或其它任务；
  * 新进程确认 audit 检出非零，dry-run 不写账本，apply 回收且二次 apply 幂等；
  * 无论断言失败与否都尝试按原 Run ID 回收；回收失败时保留账本与现场。

要求：NP_LIFECYCLE_HOME 指向干净的状态目录；NP_MYSQL_BASE/NP_PG_BASE 指向
可用引擎；NP_DB_INTERRUPT_EVIDENCE_DIR 指向本轮独占的 0700 私有目录（省略
时在系统临时目录创建）。日志脱敏后只写在该任务目录与 Run 证据目录。
"""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))
import lifecycle as lc  # noqa: E402


def run_cli(env: dict[str, str], *args: str, timeout: float = 120) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, "-B", str(ROOT / "scripts/lifecycle.py"), *args],
        cwd=ROOT, env=env, text=True, capture_output=True, timeout=timeout, check=False,
    )


def write_private(path: Path, data: str) -> None:
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as stream:
        stream.write(data)


def tree_snapshot(path: Path) -> list[tuple[str, int, int]]:
    if not path.exists():
        return []
    result = []
    for item in sorted(path.rglob("*")):
        info = item.lstat()
        result.append((str(item.relative_to(path)), info.st_size, info.st_mtime_ns))
    return result


def abandoned_child(task: Path) -> int:
    """模拟被强行终止的控制端：启动真实夹具后跳过所有退出钩子。"""
    os.umask(0o077)
    run, values = lc.create("tls", False)
    marker = task / "abandoned.json"
    write_private(marker, json.dumps({
        "id": run["id"], "work": run["work"], "evidence": run["evidence"],
        "state": str(lc.STATE), "controller_pid": os.getpid(), "created": run["created"],
    }, sort_keys=True) + "\n")
    env = {**os.environ, **values, "NP_TLS_KEEP": "1"}
    result = subprocess.run(
        ["bash", str(ROOT / "scripts/test-db-tls.sh"), "--runtime",
         "--env-out", str(Path(run["work"]) / "handoff.env")],
        cwd=ROOT, env=env, check=False,
    )
    if result.returncode != 0:
        lc.cleanup(lc.load(run["id"]))
        return result.returncode
    # 不执行任何 atexit / finally / 信号清理，保留服务与账本现场。
    os._exit(86)


class RealDatabaseInterruptionRecovery(unittest.TestCase):
    maxDiff = None

    def setUp(self) -> None:
        os.umask(0o077)
        missing = [name for name in ("NP_MYSQL_BASE", "NP_PG_BASE")
                   if not (Path(os.environ.get(name, "")).is_dir())]
        if missing:
            self.skipTest("缺少真实库环境变量 " + ", ".join(missing))
        for tool in ("go", "openssl", "lsof"):
            if shutil.which(tool) is None:
                self.skipTest(f"缺少依赖工具 {tool}")
        self.env = dict(os.environ)
        baseline = run_cli(self.env, "audit")
        self.assertEqual(baseline.returncode, 0,
                         "执行前 audit 非零；先处理既有未收尾资源，不能借用本测试清理")
        self.task = Path(tempfile.mkdtemp(
            prefix="db-interrupt-",
            dir=os.environ.get("NP_DB_INTERRUPT_EVIDENCE_DIR") or None,
        ))
        os.chmod(self.task, 0o700)
        self.run_id: str | None = None
        self.baseline_state = self.state_hashes()
        self.baseline_git = subprocess.run(
            ["git", "status", "--porcelain=v1"], cwd=ROOT, capture_output=True, text=True,
            check=True,
        ).stdout

    def tearDown(self) -> None:
        if self.run_id is None:
            return
        try:
            current = lc.load(self.run_id, inventory=True)
            if current["status"] != "clean":
                result = run_cli(self.env, "recover", "--id", self.run_id, "--apply")
                if result.returncode != 0:
                    print(f"::error::drill cleanup requires review for run {self.run_id}",
                          file=sys.stderr)
        except Exception as error:  # 不删除唯一账本；错误类型足以定位
            print(f"::error::drill cleanup check failed: {type(error).__name__}", file=sys.stderr)

    def state_hashes(self) -> dict[str, str]:
        if not lc.STATE.exists():
            return {}
        result = {}
        for folder in sorted(lc.STATE.iterdir()):
            if lc.ID.fullmatch(folder.name) and (folder / "run.json").is_file():
                result[folder.name] = hashlib.sha256(
                    (folder / "run.json").read_bytes()).hexdigest()
        return result

    def assert_running(self, run: dict) -> None:
        self.assertEqual(run["purpose"], "tls")
        self.assertEqual(run["status"], "running")
        services = run["services"]
        self.assertEqual(len(services), 6)
        self.assertEqual({kind: sum(1 for s in services if s["kind"] == kind)
                          for kind in ("mysql", "postgres")}, {"mysql": 3, "postgres": 3})
        for service in services:
            self.assertEqual(service["status"], "started")
            self.assertIsNotNone(lc.identity(service["pid"]))
            self.assertEqual(lc.fingerprint(run, service["pid"], service["kind"]),
                             service["identity"])
            self.assertTrue(lc.port_listening(service["port"]))
            launcher = socket.create_connection(("127.0.0.1", service["port"]), timeout=3)
            launcher.close()

    def test_controller_abandonment_and_single_run_recovery(self) -> None:
        log_path = self.task / "controller.log"
        descriptor = os.open(log_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        with os.fdopen(descriptor, "wb") as log:
            child = subprocess.Popen(
                [sys.executable, "-B", str(Path(__file__).resolve()), "--abandoned-child", str(self.task)],
                cwd=ROOT, env=self.env, stdout=log, stderr=subprocess.STDOUT,
            )
            try:
                controller_rc = child.wait(timeout=1200)
            finally:
                if child.poll() is None:
                    raise AssertionError("模拟控制端超时；不得强杀，请人工核查")
        self.assertEqual(controller_rc, 86, "模拟控制端没有按预期以 86 退出")
        marker = json.loads((self.task / "abandoned.json").read_text(encoding="utf-8"))
        self.run_id = marker["id"]
        self.assertRegex(self.run_id, r"[0-9a-f]{24}")

        run = lc.load(self.run_id)
        self.assertEqual(run["environment"], lc.ENV)
        self.assertFalse(run["ci"])
        self.assertEqual(Path(run["work"]), Path(marker["work"]))
        self.assertNotEqual(lc.identity(run["owner"]), run["owner_identity"])
        self.assertNotIn("worker", run)
        self.assert_running(run)

        # 新进程审计：无存活 owner，应得到 pending 与非零退出码。
        audit = run_cli(self.env, "audit")
        write_private(self.task / "audit-before.log", audit.stdout + audit.stderr)
        self.assertEqual(audit.returncode, lc.ERROR)
        self.assertIn(self.run_id, audit.stdout + audit.stderr)
        self.assertIn("pending", audit.stdout + audit.stderr)

        # dry-run 只读：账本与工作树均不得变化，也不得停机。
        ledger_before = (lc.STATE / self.run_id / "run.json").read_bytes()
        tree_before = tree_snapshot(Path(run["work"]))
        dry = run_cli(self.env, "recover", "--id", self.run_id, "--dry-run")
        write_private(self.task / "recover-dry-run.log", dry.stdout + dry.stderr)
        self.assertEqual(dry.returncode, 0)
        self.assertEqual((lc.STATE / self.run_id / "run.json").read_bytes(), ledger_before)
        self.assertEqual(tree_snapshot(Path(run["work"])), tree_before)
        self.assert_running(lc.load(self.run_id))
        self.assertIn("started", dry.stdout)
        self.assertEqual(dry.stdout.count("started"), 6)

        # 回收前确认归属、空闲与无已连接客户端；apply 后二次 apply 幂等。
        for service in run["services"]:
            self.assertFalse(lc.busy(f"-iTCP:{service['port']}", "-sTCP:ESTABLISHED"))
        apply1 = run_cli(self.env, "recover", "--id", self.run_id, "--apply")
        write_private(self.task / "recover-apply-1.log", apply1.stdout + apply1.stderr)
        self.assertEqual(apply1.returncode, 0, "首次恢复失败；账本已保留，请人工复核")
        clean = lc.load(self.run_id)
        self.assertEqual(clean["status"], "clean")
        self.assertEqual(clean["errors"], [])
        self.assertTrue(clean["cleanup_history"])
        self.assertEqual(clean["cleanup_history"][-1]["status"], "clean")
        self.assertFalse(Path(clean["work"]).exists())
        self.assertEqual(lc.run_processes(clean), [])
        for service in run["services"]:
            self.assertFalse(lc.port_listening(service["port"]))
            self.assertNotEqual(lc.identity(service["pid"]), service["identity"])

        clean_bytes = (lc.STATE / self.run_id / "run.json").read_bytes()
        apply2 = run_cli(self.env, "recover", "--id", self.run_id, "--apply")
        write_private(self.task / "recover-apply-2.log", apply2.stdout + apply2.stderr)
        self.assertEqual(apply2.returncode, 0)
        self.assertEqual((lc.STATE / self.run_id / "run.json").read_bytes(), clean_bytes)

        after = run_cli(self.env, "audit")
        write_private(self.task / "audit-after.log", after.stdout + after.stderr)
        self.assertEqual(after.returncode, 0)
        self.assertEqual(self.state_hashes().keys() - {self.run_id}, self.baseline_state.keys())
        for key, digest in self.baseline_state.items():
            self.assertEqual(self.state_hashes().get(key), digest, f"其它 Run 账本被改动: {key}")
        git_after = subprocess.run(
            ["git", "status", "--porcelain=v1"], cwd=ROOT, capture_output=True, text=True,
            check=True,
        ).stdout
        self.assertEqual(git_after, self.baseline_git, "测试改动了工作树")

        summary = {
            "controller_exit": controller_rc,
            "run_id": self.run_id,
            "services_running": len(run["services"]),
            "audit_before": audit.returncode,
            "dry_run": dry.returncode,
            "apply_first": apply1.returncode,
            "apply_repeat": apply2.returncode,
            "audit_after": after.returncode,
            "status": clean["status"],
            "work_removed": not Path(clean["work"]).exists(),
            "cleanup_history_length": len(clean["cleanup_history"]),
            "evidence_dir": str(self.task),
        }
        write_private(self.task / "summary.json", json.dumps(summary, indent=2, sort_keys=True) + "\n")
        print(json.dumps(summary, indent=2, sort_keys=True))


if __name__ == "__main__":
    if len(sys.argv) >= 3 and sys.argv[1] == "--abandoned-child":
        sys.exit(abandoned_child(Path(sys.argv[2])))
    unittest.main(verbosity=2)
