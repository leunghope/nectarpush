#!/usr/bin/env python3
"""隔离回归。真实操作仅限本机临时目录和回环进程，Docker 使用离线替身。"""
from __future__ import annotations

import argparse
import contextlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import types
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))
import lifecycle as life
import lifecycle_docker as engine

PYTHON = [sys.executable, "-B"]
MANAGER = PYTHON + [str(ROOT / "scripts/lifecycle.py")]
BASH = shutil.which("bash") or "/bin/bash"
NODE = shutil.which("node")


class FakeDocker:
    """离线 Docker CLI 替身：只模拟 release() 使用的只读核验与删除命令。"""

    def __init__(self, key):
        self.key = key
        self.prefix = "np-" + key
        self.daemon = "daemon-" + key
        self.containers, self.volumes, self.networks = {}, {}, {}
        self.fail_stop, self.stopped, self.removed = set(), [], []

    def add_container(self, role, *, auto_remove=False, mounts=()):
        name = self.prefix + "-" + role
        cid = (role + "0" * 64)[:64]
        self.containers[name] = {
            "Id": cid, "Name": "/" + name,
            "Config": {"Labels": {"np.run": self.key}},
            "HostConfig": {"NetworkMode": "none", "AutoRemove": auto_remove},
            "NetworkSettings": {"Networks": {}, "Ports": {}},
            "State": {"Running": True}, "Mounts": [dict(m) for m in mounts],
        }
        return cid

    def add_volume(self, role):
        name = self.prefix + "-" + role
        self.volumes[name] = {
            "Name": name, "Driver": "local", "Options": None,
            "Labels": {"np.run": self.key},
        }
        return name

    def add_network(self):
        name = self.prefix
        self.networks[name] = {
            "Id": "n" * 64, "Name": name,
            "Labels": {"np.run": self.key}, "Containers": {},
        }
        return name

    def _by_id(self, cid):
        return next((c for c in self.containers.values() if c["Id"] == cid), None)

    def _ls(self, kind, filt, field):
        if filt.startswith("label="):
            name, sep, wanted = filt[len("label="):].partition("=")
            assert sep and name == "np.run", filt
            if kind == "container":
                return [n for n, c in self.containers.items()
                        if c["Config"]["Labels"].get(name) == wanted]
            if kind == "volume":
                return [n for n, v in self.volumes.items() if v["Labels"].get(name) == wanted]
            return [n for n, v in self.networks.items() if v["Labels"].get(name) == wanted]
        if filt.startswith("name=^/"):
            name = filt[len("name=^/"):-1]
            if name.startswith("?"):
                name = name[1:]
            table = {"container": self.containers, "volume": self.volumes,
                     "network": self.networks}[kind]
            return [name] if name in table else []
        raise AssertionError((kind, filt, field))

    def docker(self, *args):
        self.assert_args = args
        if args == ("info", "--format", "{{.ID}}"):
            return self.daemon
        kind = args[0]
        if kind in ("container", "volume", "network") and args[1] == "ls":
            idx = 2
            if args[idx] == "-a":
                idx += 1
            assert args[idx] == "--filter" and args[idx + 2] == "--format", args
            names = self._ls(kind, args[idx + 1], args[idx + 3])
            return "\n".join(sorted(names))
        if kind == "container" and args[1] == "inspect":
            name = args[2]
            info = self.containers.get(name)
            if info is None:
                raise subprocess.CalledProcessError(1, "docker")
            return json.dumps([info])
        if kind == "stop":
            cid = args[-1]
            info = self._by_id(cid)
            if info is None:
                raise AssertionError(cid)
            self.stopped.append(cid)
            if cid in self.fail_stop:
                raise subprocess.TimeoutExpired(["docker", "stop"], 60)
            name = info["Name"].lstrip("/")
            if info["HostConfig"]["AutoRemove"]:
                del self.containers[name]
            else:
                info["State"]["Running"] = False
            return cid
        if kind == "rm":
            self.removed.append(list(args))
            cid = args[-1]
            info = self._by_id(cid)
            if info is None:
                raise subprocess.CalledProcessError(1, "docker")
            del self.containers[info["Name"].lstrip("/")]
            return cid
        if kind == "ps":
            volume = args[-1].split("=", 1)[1]
            return "\n".join(
                c["Name"].lstrip("/") for c in self.containers.values()
                if any(m.get("Name") == volume for m in c["Mounts"]))
        if kind == "volume" and args[1] == "inspect":
            info = self.volumes.get(args[2])
            if info is None:
                raise subprocess.CalledProcessError(1, "docker")
            return json.dumps([info])
        if kind == "volume" and args[1] == "rm":
            self.volumes.pop(args[2], None)
            return args[2]
        if kind == "network" and args[1] == "inspect":
            info = self.networks.get(args[2])
            if info is None:
                raise subprocess.CalledProcessError(1, "docker")
            return json.dumps([info])
        if kind == "network" and args[1] == "rm":
            for name, info in list(self.networks.items()):
                if info["Id"] == args[2] or name == args[2]:
                    del self.networks[name]
            return args[2]
        raise AssertionError(args)

    def run(self, args, **kwargs):
        assert args[0] == "docker", args
        cmd = args[1:]
        if cmd[:3] == ["container", "inspect", "-f"]:
            info = self._by_id(cmd[4])
            if info is None:
                return subprocess.CompletedProcess(args, 1, "", "No such container")
            status = "exited" if not info["State"]["Running"] else "running"
            return subprocess.CompletedProcess(args, 0, f"{status}/0\n", "")
        return subprocess.CompletedProcess(args, 0, self.docker(*cmd), "")

    def namespace(self):
        return types.SimpleNamespace(
            run=self.run, SubprocessError=subprocess.SubprocessError,
            TimeoutExpired=subprocess.TimeoutExpired,
            CalledProcessError=subprocess.CalledProcessError)


class Lifecycle(unittest.TestCase):
    def test_process_scan_does_not_mark_its_own_ps_as_worker(self):
        from types import SimpleNamespace
        run = {"id": "a" * 24}
        process = SimpleNamespace(returncode=0, stdout="")
        with patch.dict(os.environ, {"NP_RUN_ID": run["id"]}), \
                patch.object(life.subprocess, "run", return_value=process) as execute:
            self.assertEqual(life.run_processes(run), [])
        self.assertNotIn("NP_RUN_ID", execute.call_args.kwargs["env"])

    def test_process_scan_still_detects_other_workers(self):
        from types import SimpleNamespace
        run = {"id": "b" * 24}
        output = f"999999 S {os.getuid()} worker NP_RUN_ID={run['id']}\n"
        process = SimpleNamespace(returncode=0, stdout=output)
        with patch.object(life.subprocess, "run", return_value=process):
            self.assertEqual(life.run_processes(run), [999999])
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.base = Path(temp.name).resolve()
        self.state = self.base / "state"
        self.env = {k: os.environ[k] for k in ("PATH", "HOME")}
        self.env.update(NP_LIFECYCLE_HOME=str(self.state), NP_ENVIRONMENT="test")
        self.env["PYTHONPATH"] = str(ROOT / "scripts")

    def call(self, *args, code=0, env=None):
        result = subprocess.run([*MANAGER, *args], capture_output=True, text=True,
                                env=env or self.env, timeout=50)
        self.assertEqual(result.returncode, code, result.stderr)
        return result.stdout.strip()

    def records(self):
        return [json.loads(f.read_text()) for f in self.state.glob("*/run.json")]

    def verify(self, run, expected):
        self.assertEqual(run["result"], expected)
        self.assertEqual(run["status"], "clean", run.get("errors"))
        self.assertFalse(os.path.lexists(run["work"]))
        self.assertTrue(Path(run["evidence"]).is_dir())

    def worker_cli(self, *args, timeout=25):
        return subprocess.run([*MANAGER, *args], capture_output=True, text=True,
                              env=self.env, timeout=timeout)

    def worker_run_id(self, result):
        match = re.search(r"run=([0-9a-f]{24})", result.stderr)
        self.assertIsNotNone(match, result.stderr)
        return match.group(1)

    def worker_record(self, key):
        return json.loads((self.state / key / "run.json").read_text())

    @staticmethod
    def stop_process(proc):
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)

    def recover_worker_run(self, run):
        """仅清理本测试留下的未完成运行，避免失败用例在默认 scratch 遗留 work。"""
        if run.get("status") == "clean" and not os.path.lexists(run.get("work", "")):
            return
        pid, identity = run.get("worker"), run.get("worker_identity")
        if isinstance(pid, int) and pid > 1:
            try:
                if life.worker_fingerprint(pid) == identity:
                    os.killpg(pid, signal.SIGTERM)
                    deadline = time.monotonic() + 3
                    while (time.monotonic() < deadline
                           and life.worker_fingerprint(pid) is not None):
                        time.sleep(.05)
            except (life.Unsafe, OSError, subprocess.SubprocessError):
                pass
        try:
            subprocess.run([*MANAGER, "recover", "--id", run["id"], "--apply"],
                           env=self.env, capture_output=True, timeout=10)
        except (OSError, subprocess.SubprocessError):
            pass

    def recover_worker_leftovers(self):
        for run in self.records():
            self.recover_worker_run(run)

    def worker_reaped(self, run):
        self.assertEqual(life.run_processes(run), [],
                         "residual process carries NP_RUN_ID")

    def wait_worker_text(self, path, marker, timeout=8):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if path.exists() and marker in path.read_text(errors="replace"):
                return
            time.sleep(.02)
        self.fail(f"timeout waiting for {marker!r} in {path}")

    def wait_worker_dead(self, pid, timeout=5):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if life.identity(pid) is None:
                return True
            time.sleep(.05)
        return life.identity(pid) is None

    def skip_node(self, name):
        if name == "node" and NODE is None:
            with self.subTest(runtime=name):
                self.skipTest("node executable is required for node worker case")
            return True
        return False

    def test_worker_normal_exit_preserves_original_codes(self):
        self.addCleanup(self.recover_worker_leftovers)
        bash = [BASH, "-c",
                'printf "normal-bash %s %s\\n" "$NP_RUN_ID" "$NP_E2E_PORT"; exit 7']
        node = None if NODE is None else [
            NODE, "-e",
            'console.log("normal-node", process.env.NP_RUN_ID, '
            'process.env.NP_E2E_PORT); process.exit(13)']
        python = [*PYTHON, "-c",
                  'import os, sys; print("normal-python", os.environ["NP_RUN_ID"], '
                  'os.environ["NP_E2E_PORT"]); sys.exit(17)']
        for name, expected, cmd in (("bash", 7, bash), ("node", 13, node),
                                    ("python", 17, python)):
            if self.skip_node(name):
                continue
            with self.subTest(runtime=name):
                result = self.worker_cli("run", "--", *cmd)
                self.assertEqual(result.returncode, expected, result.stderr)
                key = self.worker_run_id(result)
                self.assertIn(f"normal-{name}", result.stdout)
                self.assertIn(key, result.stdout)
                run = self.worker_record(key)
                self.verify(run, expected)
                self.assertEqual(run.get("worker_returncode"), expected)
                self.assertNotEqual(run["worker"], run["owner"])
                self.assertRegex(run["worker_identity"],
                                 rf"^{run['worker']}:{os.getuid()}:")
                self.assertEqual([h["status"] for h in run["cleanup_history"]], ["clean"])
                self.worker_reaped(run)

    def test_worker_timeout_cleans_children_and_ports(self):
        self.addCleanup(self.recover_worker_leftovers)
        external = subprocess.Popen(
            [*PYTHON, "-c", "import time; time.sleep(60)"],
            env={k: os.environ[k] for k in ("PATH", "HOME")},
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.addCleanup(self.stop_process, external)
        bash = [BASH, "-c", 'sleep 60 & echo "CHILD $!"; wait']
        node = None if NODE is None else [
            NODE, "-e",
            'const http = require("http");'
            'const server = http.createServer((q, r) => r.end("ok"));'
            'server.listen(Number(process.env.NP_E2E_PORT), "127.0.0.1", () => {'
            'console.log("PORT " + process.env.NP_E2E_PORT); });']
        python = [*PYTHON, "-c",
                  'import socket, subprocess, sys, time\n'
                  's = socket.socket()\n'
                  's.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)\n'
                  's.bind(("127.0.0.1", 0))\n'
                  's.listen()\n'
                  'child = subprocess.Popen([sys.executable, "-B", "-c", '
                  '"import time; time.sleep(60)"])\n'
                  'print("PORT", s.getsockname()[1], flush=True)\n'
                  'print("CHILD", child.pid, flush=True)\n'
                  'time.sleep(60)\n']
        for name, cmd in (("bash", bash), ("node", node), ("python", python)):
            if self.skip_node(name):
                continue
            with self.subTest(runtime=name):
                started = time.monotonic()
                result = self.worker_cli("run", "--timeout", "1", "--", *cmd)
                elapsed = time.monotonic() - started
                self.assertEqual(result.returncode, 124, result.stderr)
                self.assertLess(elapsed, 10, f"{name} timeout cleanup took {elapsed:.1f}s")
                key = self.worker_run_id(result)
                run = self.worker_record(key)
                self.verify(run, 124)
                self.assertEqual(run.get("worker_returncode"), 143)
                self.assertEqual([h["status"] for h in run["cleanup_history"]], ["clean"])
                self.assertNotIn("worker-identity-changed", result.stderr)
                self.assertNotIn("worker-still-active", result.stderr)
                self.assertIsNone(external.poll(), "unrelated process was terminated")
                child = re.search(r"CHILD (\d+)", result.stdout)
                if child:
                    self.assertTrue(self.wait_worker_dead(int(child.group(1))),
                                    f"{name} child {child.group(1)} survived")
                port = re.search(r"PORT (\d+)", result.stdout)
                if port:
                    self.assertFalse(life.port_listening(int(port.group(1))),
                                     f"{name} port {port.group(1)} still listening")
                self.worker_reaped(run)

    def test_worker_cancel_terminates_children_and_ports(self):
        self.addCleanup(self.recover_worker_leftovers)
        bash = [BASH, "-c", 'sleep 60 & echo "CHILD $!"; echo READY; wait']
        node = None if NODE is None else [
            NODE, "-e",
            'const http = require("http");'
            'const {spawn} = require("child_process");'
            'const child = spawn(process.execPath, ["-e", "setInterval(() => {}, 1000)"]);'
            'const server = http.createServer((q, r) => r.end("ok"));'
            'server.listen(Number(process.env.NP_E2E_PORT), "127.0.0.1", () => {'
            'console.log("CHILD " + child.pid);'
            'console.log("PORT " + process.env.NP_E2E_PORT);'
            'console.log("READY"); });']
        python = [*PYTHON, "-c",
                  'import socket, subprocess, sys, time\n'
                  's = socket.socket()\n'
                  's.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)\n'
                  's.bind(("127.0.0.1", 0))\n'
                  's.listen()\n'
                  'child = subprocess.Popen([sys.executable, "-B", "-c", '
                  '"import time; time.sleep(60)"])\n'
                  'print("CHILD", child.pid, flush=True)\n'
                  'print("PORT", s.getsockname()[1], flush=True)\n'
                  'print("READY", flush=True)\n'
                  'time.sleep(60)\n']
        for name, cmd in (("bash", bash), ("node", node), ("python", python)):
            if self.skip_node(name):
                continue
            with self.subTest(runtime=name):
                out_path = self.base / f"cancel-{name}.out"
                err_path = self.base / f"cancel-{name}.err"
                with open(out_path, "w") as out, open(err_path, "w") as err:
                    owner = subprocess.Popen([*MANAGER, "run", "--", *cmd],
                                             stdout=out, stderr=err, env=self.env)
                    try:
                        self.wait_worker_text(out_path, "READY")
                        owner.send_signal(signal.SIGTERM)
                        code = owner.wait(timeout=10)
                    finally:
                        if owner.poll() is None:
                            owner.terminate()
                            try:
                                owner.wait(timeout=5)
                            except subprocess.TimeoutExpired:
                                owner.kill()
                                owner.wait(timeout=5)
                output, stderr = out_path.read_text(), err_path.read_text()
                self.assertEqual(code, 143, f"{name}: {stderr}")
                key = re.search(r"run=([0-9a-f]{24})", stderr).group(1)
                run = self.worker_record(key)
                self.verify(run, 143)
                self.assertEqual(run.get("worker_returncode"), 143)
                self.assertEqual([h["status"] for h in run["cleanup_history"]], ["clean"])
                self.assertNotIn("worker-identity-changed", stderr)
                self.assertNotIn("worker-still-active", stderr)
                child = re.search(r"CHILD (\d+)", output)
                self.assertIsNotNone(child, output)
                self.assertTrue(self.wait_worker_dead(int(child.group(1))),
                                f"{name} child {child.group(1)} survived")
                port = re.search(r"PORT (\d+)", output)
                if port:
                    self.assertFalse(life.port_listening(int(port.group(1))),
                                     f"{name} port {port.group(1)} still listening")
                self.worker_reaped(run)

    def test_worker_identity_stable_across_exec(self):
        proc = subprocess.Popen([BASH, "-c", "echo READY; sleep 0.3; exec sleep 30"],
                                stdout=subprocess.PIPE, text=True)
        self.addCleanup(self.stop_process, proc)
        try:
            self.assertEqual(proc.stdout.readline().strip(), "READY")
            before = life.worker_fingerprint(proc.pid)
            self.assertIsNotNone(before)
            self.assertRegex(before, rf"^{proc.pid}:{os.getuid()}:")
            # bash 已 exec 成 sleep，comm 改变但 pid+uid+lstart 不变。
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline:
                value = life.identity(proc.pid)
                if value and value.endswith("sleep"):
                    break
                time.sleep(.02)
            else:
                self.fail("bash did not exec sleep in time")
            self.assertEqual(life.worker_fingerprint(proc.pid), before)
            self.assertEqual(life.worker_state({"worker": proc.pid, "worker_identity": before}),
                             "worker-active")
            self.assertEqual(
                life.worker_state({"worker": proc.pid,
                                   "worker_identity": "forged:0:Thu Jan 1 00:00:00 1970"}),
                "worker-identity-changed")
            other = subprocess.Popen([BASH, "-c", "exec sleep 30"])
            self.addCleanup(self.stop_process, other)
            self.assertEqual(
                life.worker_state({"worker": other.pid, "worker_identity": before}),
                "worker-identity-changed")
            dead = subprocess.Popen([*PYTHON, "-c", "pass"])
            dead.wait()
            self.assertIsNone(
                life.worker_state({"worker": dead.pid, "worker_identity": before}))
        finally:
            proc.stdout.close()

    def test_worker_identity_mismatch_does_not_signal(self):
        self.addCleanup(self.recover_worker_leftovers)
        trap_file = self.base / "trap-fired"
        script = (f'trap \'echo TRAPPED > "{trap_file}"; exit 99\' TERM\n'
                  'sleep 1.5\n'
                  'exit 0\n')
        args = argparse.Namespace(command=["--", BASH, "-c", script],
                                  purpose="test", timeout=1)
        real_fingerprint = life.worker_fingerprint
        calls = []

        def staged(pid):
            calls.append(pid)
            return "forged-worker-identity" if len(calls) == 1 else real_fingerprint(pid)

        saved = {sig: signal.getsignal(sig)
                 for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)}
        captured = io.StringIO()
        # __worker 子进程从固定 SCRATCH 推导 work 路径；状态目录仍用临时目录隔离。
        real_scratch = Path("/tmp").resolve() / f"np-{os.getuid()}"
        try:
            with patch.multiple(life, STATE=self.state, SCRATCH=real_scratch, ENV="test"), \
                    patch.dict(os.environ, {"NP_LIFECYCLE_HOME": str(self.state),
                                            "NP_ENVIRONMENT": "test"}), \
                    patch.object(life, "worker_fingerprint", side_effect=staged), \
                    contextlib.redirect_stderr(captured):
                code = life.execute(args)
        finally:
            for sig, handler in saved.items():
                signal.signal(sig, handler)
        self.assertEqual(code, 124)
        self.assertIn("worker-identity-changed", captured.getvalue())
        self.assertFalse(trap_file.exists(), "mismatched identity must not signal worker")
        runs = self.records()
        self.assertEqual(len(runs), 1, runs)
        run = runs[0]
        # 控制端超时记录 124，worker 未被发信号而自然退出 0，两者语义不混淆。
        self.assertEqual(run["result"], 124)
        self.assertEqual(run["status"], "clean", run.get("errors"))
        self.assertEqual(run["worker_returncode"], 0)
        self.assertEqual([h["status"] for h in run["cleanup_history"]], ["clean"])
        self.assertFalse(os.path.lexists(run["work"]))
        self.assertGreaterEqual(len(calls), 2)

    def run_cancelled_worker(self, name, behavior, exit_code):
        trap_file = self.base / f"{name}-trap"
        script = (f'trap \'echo TRAPPED > "{trap_file}"; exit 99\' TERM\n'
                  'sleep 0.8 &\n'
                  'wait $!\n'
                  f'exit {exit_code}\n')
        args = argparse.Namespace(command=["--", BASH, "-c", script],
                                  purpose="test", timeout=0.25)
        real = life.worker_fingerprint
        calls = []

        def staged(pid):
            calls.append(pid)
            return behavior(len(calls), lambda: real(pid))

        saved = {sig: signal.getsignal(sig)
                 for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)}
        captured = io.StringIO()
        real_scratch = Path("/tmp").resolve() / f"np-{os.getuid()}"
        try:
            with patch.multiple(life, STATE=self.state, SCRATCH=real_scratch, ENV="test"), \
                    patch.dict(os.environ, {"NP_LIFECYCLE_HOME": str(self.state),
                                            "NP_ENVIRONMENT": "test"}), \
                    patch.object(life, "worker_fingerprint", side_effect=staged), \
                    contextlib.redirect_stderr(captured):
                code = life.execute(args)
        finally:
            for sig, handler in saved.items():
                signal.signal(sig, handler)
        match = re.search(r"run=([0-9a-f]{24})", captured.getvalue())
        self.assertIsNotNone(match, captured.getvalue())
        return code, trap_file, calls, captured.getvalue(), self.worker_record(match.group(1))

    def test_worker_cancel_identity_check_matrix(self):
        self.addCleanup(self.recover_worker_leftovers)

        def raising(call, real):
            if call == 1:
                raise life.Unsafe("process-inspection-failed")
            return real()

        def second_raising(call, real):
            if call == 2:
                raise OSError("inspection-failed")
            return real()

        cases = [
            ("both-match", lambda call, real: real(), 45, True, None, None),
            ("first-mismatch", lambda call, real: "forged" if call == 1 else real(),
             41, False, "worker-identity-changed", 41),
            ("second-changed", lambda call, real: "forged" if call == 2 else real(),
             42, False, "worker-identity-changed", 42),
            ("second-exited", lambda call, real: None if call == 2 else real(),
             43, False, None, 43),
            ("first-check-failed", raising, 44, False, "worker-identity-check-failed", 44),
            ("second-check-failed", second_raising, 46, False, "worker-identity-check-failed", 46),
        ]
        for name, behavior, exit_code, trapped, message, worker_code in cases:
            with self.subTest(name=name):
                code, trap_file, calls, stderr, run = self.run_cancelled_worker(
                    name, behavior, exit_code)
                self.assertEqual(code, 124, stderr)
                self.assertGreaterEqual(len(calls), 2)
                self.assertEqual(trap_file.exists(), trapped)
                if message:
                    self.assertIn(message, stderr)
                self.assertEqual(run["result"], 124)
                self.assertEqual(run["status"], "clean", run.get("errors"))
                if worker_code is not None:
                    self.assertEqual(run["worker_returncode"], worker_code)
                self.assertFalse(os.path.lexists(run["work"]))

    def test_residual_worker_blocks_cleanup_and_preserves_evidence(self):
        scratch = self.base / "scratch"
        with patch.multiple(life, STATE=self.state, SCRATCH=scratch, ENV="test"):
            with contextlib.redirect_stderr(io.StringIO()):
                run, _ = life.create("test", False)
            proc = subprocess.Popen(
                [*PYTHON, "-c", "import time; time.sleep(60)"],
                env={**self.env, "NP_RUN_ID": run["id"], "NP_RUN_WORK": run["work"],
                     "TMPDIR": run["work"]},
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            self.addCleanup(self.stop_process, proc)
            try:
                identity = life.worker_fingerprint(proc.pid)
                self.assertIsNotNone(identity)
                run.update(worker=proc.pid, worker_identity=identity,
                           phase="running", result=47)
                life.save(run)
                with contextlib.redirect_stderr(io.StringIO()):
                    code = life.cleanup(run, trigger="recover")
                self.assertEqual(code, 73)
                self.assertEqual(run["status"], "blocked")
                self.assertIn("worker-active", run["errors"])
                self.assertTrue(any(e.startswith("processes-remain:")
                                    for e in run["errors"]), run["errors"])
                self.assertEqual(run["result"], 47)
                self.assertTrue(Path(run["work"]).is_dir())
                self.assertIsNone(proc.poll(), "cleanup must not signal a live worker")
                self.assertEqual(
                    [(h["status"], h["trigger"], h["result"], h["work_present"])
                     for h in run["cleanup_history"]],
                    [("blocked", "recover", 47, True)])

                # 错误身份必须被识别为身份变化而不是匹配；它同样不得收到信号。
                run["worker_identity"] = "forged:0:Thu Jan 1 00:00:00 1970"
                life.save(run)
                with contextlib.redirect_stderr(io.StringIO()):
                    code = life.cleanup(run, trigger="recover")
                self.assertEqual(code, 73)
                self.assertEqual(run["status"], "blocked")
                self.assertIn("worker-identity-changed", run["errors"])
                self.assertIsNone(proc.poll(), "wrong identity must not signal worker")
                self.assertEqual(run["result"], 47)
                self.assertEqual([h["status"] for h in run["cleanup_history"]],
                                 ["blocked", "blocked"])

                # worker 真正退出后才允许恢复，历史仍保留两次失败与原始结果。
                self.stop_process(proc)
                with contextlib.redirect_stderr(io.StringIO()):
                    code = life.cleanup(run, trigger="recover")
                self.assertEqual(code, 0)
                self.assertEqual(run["status"], "clean")
                self.assertEqual(run["result"], 47)
                self.assertFalse(os.path.lexists(run["work"]))
                self.assertEqual([h["status"] for h in run["cleanup_history"]],
                                 ["blocked", "blocked", "clean"])
                self.assertEqual(run["cleanup_history"][0]["result"], 47)
            finally:
                self.stop_process(proc)

    def test_success_failure_timeout_and_redaction(self):
        for command, rc in (("pass", 0), ("raise SystemExit(41)", 41),
                            ("import time; time.sleep(60)", 124)):
            result = self.call("run", "--timeout", "1", "--", *PYTHON, "-c",
                               'import os; print(os.environ["NP_RUN_ID"], flush=True); ' + command, code=rc)
            run = json.loads((self.state / result / "run.json").read_text())
            self.verify(run, rc)
            self.assertNotIn(command, json.dumps(run))

    def test_cancel_and_concurrent_lease(self):
        cmd = [*MANAGER, "run", "--", *PYTHON, "-u", "-c",
               'import os,time; print(os.environ["NP_RUN_ID"]); time.sleep(60)']
        with subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              env=self.env, text=True) as owner:
            try:
                key = owner.stdout.readline().strip()
                self.assertTrue(life.ID.fullmatch(key))
                self.call("recover", "--id", key, "--apply", code=73)
                self.call("run", "--", *PYTHON, "-c", "pass")
                one, two = sorted(self.records(), key=lambda r: r["created"])
                self.assertNotEqual(one["work"], two["work"])
                self.assertTrue(Path(one["work"]).is_dir())
                self.verify(two, 0)
            finally:
                owner.send_signal(signal.SIGTERM)
                owner.wait(timeout=35)
            self.assertEqual(owner.returncode, 143)
        self.verify(next(r for r in self.records() if r["id"] == key), 143)

    def orphan(self):
        # 在独占测试进程中绕过所有退出钩子，模拟控制端丢失。
        subprocess.run([*PYTHON, "-c", 'import lifecycle as m,os; m.create("test",False); os._exit(0)'],
                       cwd=ROOT, env=self.env, check=True, stderr=subprocess.PIPE)
        return self.records()[0]

    def test_interruption_dry_run_recovery_and_idempotency(self):
        run = self.orphan()
        work = Path(run["work"])
        (work / "fixture").touch()
        self.call("audit", code=73)
        args = ["recover", "--id", run["id"]]
        self.call(*args, "--dry-run")
        self.assertEqual(run, self.records()[0])
        self.assertTrue((work / "fixture").exists())
        self.call(*args, "--apply")
        self.call(*args, "--apply")
        self.verify(self.records()[0], None)
        self.call("audit")

    def test_open_file_and_symlink_fail_closed(self):
        run = self.orphan()
        work = Path(run["work"])
        args = ["recover", "--id", run["id"], "--apply"]
        with (work / "fixture").open("w") as opened:
            self.call(*args, code=73)
            self.assertTrue(Path(opened.name).exists())
        target = self.base / "shared"
        target.write_text("untouched")
        link = work / "alias"
        link.symlink_to(target)
        self.call(*args, code=73)
        self.assertEqual(target.read_text(), "untouched")
        link.unlink()
        self.call(*args)
        self.verify(self.records()[0], None)

    def test_occupied_port_is_not_released_by_force(self):
        run = self.orphan()
        work = Path(run["work"])
        # 独立服务持有本轮日志；先用真实客户端占用，再断开后恢复。
        with (work / "service.log").open("w") as log:
            server = subprocess.Popen([*PYTHON, "-u", "-c",
                'import socket,time; s=socket.socket(); s.bind(("127.0.0.1",0)); '
                's.listen(); print(s.getsockname()[1]); time.sleep(60)'],
                stdout=subprocess.PIPE, stderr=log, text=True)
        try:
            port = int(server.stdout.readline())
            proof = life.fingerprint(run, server.pid, "fixture")
            record = self.state / run["id"] / "run.json"
            item = dict(kind="fixture", status="started", pid=server.pid, port=port, identity="wrong")
            run["services"].append(item)
            record.write_text(json.dumps(run))
            args = ["recover", "--id", run["id"], "--apply"]
            self.call(*args, code=73)
            self.assertIsNone(server.poll())
            item["identity"] = proof
            record.write_text(json.dumps(run))
            with socket.create_connection(("127.0.0.1", port)):
                self.call(*args, code=73)
                self.assertIsNone(server.poll())
                self.assertIn("connected-client", self.records()[0]["errors"])
            self.call(*args)
            server.wait(timeout=5)
            self.verify(self.records()[0], None)
        finally:
            if server.poll() is None:
                server.terminate()
                server.wait(timeout=5)
            server.stdout.close()

    def test_sequential_service_reuses_port_after_stop(self):
        code = '''
import os, subprocess, sys
from pathlib import Path
work = os.environ["NP_RUN_WORK"]
mgr = [sys.executable, "-B", "scripts/lifecycle.py"]
listener_code = (
    "import socket,sys,time\\n"
    "s=socket.socket(); s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)\\n"
    "s.bind(('127.0.0.1', int(sys.argv[1]))); s.listen()\\n"
    "print(s.getsockname()[1], flush=True); time.sleep(60)"
)
def start(port, tag):
    log = open(Path(work) / f"listener-{tag}.log", "w")
    try:
        proc = subprocess.Popen([sys.executable, "-u", "-c", listener_code, str(port)],
                                stdout=subprocess.PIPE, stderr=log, text=True)
    finally:
        log.close()
    return proc, int(proc.stdout.readline())
def call(*args):
    return subprocess.run([*mgr, *map(str, args)], capture_output=True, text=True)
first, port = start(0, "first")
try:
    result = call("track", "fixture", first.pid, port)
    assert result.returncode == 0, result.stderr
    duplicate = call("track", "fixture", first.pid, port)
    assert duplicate.returncode != 0 and "service-already-tracked" in duplicate.stderr, duplicate.stderr
    result = call("stop", first.pid)
    assert result.returncode == 0, result.stderr
    first.wait(timeout=5)
finally:
    if first.poll() is None:
        first.terminate(); first.wait(timeout=5)
    first.stdout.close()
second, same_port = start(port, "second")
try:
    assert same_port == port, (port, same_port)
    result = call("track", "fixture", second.pid, port)
    assert result.returncode == 0, result.stderr
    result = call("stop", second.pid)
    assert result.returncode == 0, result.stderr
    second.wait(timeout=5)
finally:
    if second.poll() is None:
        second.terminate(); second.wait(timeout=5)
    second.stdout.close()
print("sequential-port-reuse-ok")
'''
        output = self.call("run", "--", *PYTHON, "-u", "-c", code)
        self.assertIn("sequential-port-reuse-ok", output)
        run = self.records()[0]
        self.verify(run, 0)
        ports = [service["port"] for service in run["services"]]
        self.assertEqual(len(ports), 2)
        self.assertEqual(ports[0], ports[1])

    def test_blocked_cleanup_keeps_original_failure(self):
        code = 'import os,pathlib; pathlib.Path(os.environ["TMPDIR"],"link").symlink_to("."); raise SystemExit(47)'
        self.call("run", "--", *PYTHON, "-c", code, code=47)
        run = self.records()[0]
        self.assertEqual((run["result"], run["status"]), (47, "blocked"))
        (Path(run["work"]) / "link").unlink()
        self.call("recover", "--id", run["id"], "--apply")
        self.verify(self.records()[0], 47)

    def test_production_and_foreign_ownership(self):
        for name in ("prod", "production", "unknown"):
            self.call("run", "--", *PYTHON, "-c", "pass", code=73,
                      env={**self.env, "NP_ENVIRONMENT": name})
        self.assertFalse(self.state.exists())
        run = self.orphan()
        args = ["recover", "--id", run["id"], "--apply"]
        for change in (dict(APP_ENV="production"), dict(NP_ENVIRONMENT="staging")):
            self.call(*args, code=73, env={**self.env, **change})
        self.assertTrue(Path(run["work"]).exists())
        self.call("recover", "--id", "../shared", "--apply", code=73)
        self.call(*args)

    def test_ci_lease_and_cancel_compensation(self):
        file = self.base / "job"
        env = dict(self.env, NP_ENVIRONMENT="ci", GITHUB_RUN_ID="1",
                   GITHUB_JOB="check", GITHUB_ENV=str(file))
        self.call("ci-begin", env=env)
        env.update(dict(line.split("=", 1) for line in file.read_text().splitlines()))
        self.call("recover", "--id", env["NP_RUN_ID"], "--apply", env=env, code=73)
        self.call("ci-finish", env=dict(env, GITHUB_JOB="other"), code=73)
        self.call("ci-finish", env=dict(env, NP_JOB_RESULT="cancelled"))
        self.verify(self.records()[0], "cancelled")

    def test_ci_finalizer_exec_replaces_shell(self):
        file = self.base / "job-exec"
        env = dict(self.env, NP_ENVIRONMENT="ci", GITHUB_RUN_ID="2",
                   GITHUB_JOB="check", GITHUB_ENV=str(file))
        self.call("ci-begin", env=env)
        env.update(dict(line.split("=", 1) for line in file.read_text().splitlines()))
        env["NP_JOB_RESULT"] = "success"
        result = subprocess.run(
            ["bash", "-c", 'exec python3 -B "$1" ci-finish', "ci-finalizer", str(ROOT / "scripts/lifecycle.py")],
            capture_output=True, text=True, env=env, timeout=30,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.verify(self.records()[0], "success")

    def test_mount_and_docker_identity_guards(self):
        with patch.object(Path, "is_mount", return_value=True):
            with self.assertRaises(life.Unsafe):
                life.check_tree(self.base)
        run = dict(id="a"*24, daemon="own", docker=[dict(role="volume")])
        # 未登记容器只记录并跳过，修复后的 release 会继续只读探测其余资源；
        # 这些后续查询返回空，仍然不得出现任何 stop/rm 且必须报错。
        for answers in (["other"], ["own", "unrelated"] + [""] * 10):
            with patch.object(engine, "docker", side_effect=answers) as cli:
                with self.assertRaises(life.Unsafe):
                    engine.release(run, lambda r: None, life.busy, life.require)
                self.assertFalse(any("rm" in c.args or "stop" in c.args for c in cli.call_args_list))

    def test_workflows_have_finalizers(self):
        for file in [".github/workflows/ci.yml", ".github/workflows/docker-publish.yml",
                     ".gitea/workflows/lifecycle.yml"]:
            text = (ROOT / file).read_text()
            jobs = text.split("    steps:\n")[1:]
            self.assertTrue(jobs)
            for job in jobs:
                self.assertEqual(job.count("scripts/lifecycle.py ci-begin"), 1)
                self.assertEqual(job.count("scripts/lifecycle.py ci-finish"), 1)
                self.assertIn("if: always()", job.split("scripts/lifecycle.py ci-finish")[0].split("      - name: ")[-1])
                self.assertNotIn("docker rm -f", job)
                self.assertNotIn("docker system prune", job)

    def free_port(self):
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            return sock.getsockname()[1]

    def test_pending_intent_blocks_then_abandons_after_audit(self):
        port = self.free_port()
        manager = str(ROOT / "scripts/lifecycle.py")
        code = ('import subprocess,sys; '
                f'subprocess.run([sys.executable,"-B",{manager!r},"intent","api","{port}"],check=True); '
                'raise SystemExit(47)')
        self.call("run", "--", *PYTHON, "-c", code, code=47)
        run = self.records()[0]
        self.assertEqual((run["status"], run["result"]), ("blocked", 47))
        self.assertTrue(any(e.startswith("unresolved-intent:") for e in run["errors"]))
        self.assertEqual(run["intents"][0]["status"], "blocked")
        self.call("recover", "--id", run["id"], "--apply")
        run = self.records()[0]
        self.verify(run, 47)
        self.assertEqual(run["intents"][0]["status"], "abandoned")
        self.assertEqual([h["status"] for h in run["cleanup_history"]], ["blocked", "clean"])
        self.assertEqual(run["cleanup_history"][0]["result"], 47)

    def test_unregistered_process_blocks_cleanup(self):
        run = self.orphan()
        run["phase"] = "launching"
        record = self.state / run["id"] / "run.json"
        record.write_text(json.dumps(run))
        proc = subprocess.Popen([*PYTHON, "-c", "import time; time.sleep(60)"],
                                env={**self.env, "NP_RUN_ID": run["id"]},
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            args = ["recover", "--id", run["id"], "--apply"]
            self.call(*args, code=73)
            current = self.records()[0]
            self.assertEqual(current["status"], "blocked")
            self.assertTrue(any(e.startswith("worker-unregistered:") for e in current["errors"]),
                            current["errors"])
            self.assertIsNone(proc.poll())
            proc.terminate()
            proc.wait(timeout=5)
            self.call(*args)
            self.verify(self.records()[0], None)
        finally:
            if proc.poll() is None:
                proc.terminate()
                proc.wait(timeout=5)

    def test_single_service_failure_continues_and_preserves_history(self):
        run = self.orphan()
        work = Path(run["work"])
        code = ('import socket,time; s=socket.socket(); s.bind(("127.0.0.1",0)); '
                's.listen(); print(s.getsockname()[1], flush=True); time.sleep(60)')
        procs = []
        try:
            services = []
            for name in ("bad", "good"):
                log = (work / f"{name}.log").open("w")
                proc = subprocess.Popen([*PYTHON, "-u", "-c", code],
                                        stdout=subprocess.PIPE, stderr=log, text=True)
                log.close()
                procs.append(proc)
                port = int(proc.stdout.readline())
                ident = life.fingerprint(run, proc.pid, "fixture")
                services.append(dict(kind="fixture", status="started", pid=proc.pid,
                                     port=port, identity=ident))
            services[0]["identity"] = "wrong"
            run["services"] = services
            (self.state / run["id"] / "run.json").write_text(json.dumps(run))
            args = ["recover", "--id", run["id"], "--apply"]
            self.call(*args, code=73)
            current = self.records()[0]
            self.assertEqual(current["status"], "blocked")
            self.assertIn("pid-reused", current["errors"])
            self.assertIsNone(procs[0].poll())
            self.assertIsNotNone(procs[1].poll())
            self.assertTrue(Path(current["work"]).exists())
            procs[0].terminate()
            procs[0].wait(timeout=5)
            self.call(*args)
            current = self.records()[0]
            self.verify(current, None)
            self.assertEqual([h["status"] for h in current["cleanup_history"]],
                             ["blocked", "clean"])
            self.assertTrue(any("pid-reused" in e
                                for e in current["cleanup_history"][0]["errors"]))
        finally:
            for proc in procs:
                if proc.poll() is None:
                    proc.terminate()
                    proc.wait(timeout=5)
                proc.stdout.close()

    def fake_build_repo(self):
        base = self.base / "build"
        repo = base / "repo"
        for path, text in (("apps/web/dist/old.txt", "old-web"),
                           ("apps/api-go/bin/np", "old-bin"),
                           ("apps/api-go/internal/web/dist/old.txt", "old-internal")):
            file = repo / path
            file.parent.mkdir(parents=True, exist_ok=True)
            file.write_text(text)
        return repo, base / "state", base / "scratch"

    def dead_pid(self):
        proc = subprocess.Popen(PYTHON + ["-c", "pass"])
        proc.wait()
        return proc.pid

    def test_build_isolation_quarantines_unverified_generated_output(self):
        repo, state, scratch = self.fake_build_repo()
        with patch.multiple(life, ROOT=repo, STATE=state, SCRATCH=scratch, ENV="test"):
            run, _ = life.create("verify", False)
            life.isolate_outputs(run)
            self.assertFalse((repo / "apps/web/dist/old.txt").exists())
            self.assertTrue((repo / "apps/api-go/internal/web/dist/.gitkeep").exists())
            (repo / "apps/web/dist").mkdir(exist_ok=True)
            (repo / "apps/api-go/bin").mkdir(exist_ok=True)
            for path, text in (("apps/web/dist/new.txt", "new-web"),
                               ("apps/api-go/bin/np", "new-bin"),
                               ("apps/api-go/internal/web/dist/new.txt", "new-internal")):
                (repo / path).write_text(text)
            run.update(worker=self.dead_pid(), worker_identity="dead-worker")
            life.save(run)
            with self.assertRaises(life.Unsafe) as caught:
                life.restore_outputs(run, continuous_owner=False, preserve_generated=False)
            self.assertIn("unverified-generated-output", str(caught.exception))
            self.assertTrue((repo / "apps/web/dist/new.txt").exists())
            self.assertEqual(life.cleanup(run, preserve_generated=True, trigger="recover"), 73)
            self.assertEqual(run["status"], "blocked")
            self.assertIn("quarantined-generated-output", run["errors"])
            for path, text in (("apps/web/dist/old.txt", "old-web"),
                               ("apps/api-go/bin/np", "old-bin"),
                               ("apps/api-go/internal/web/dist/old.txt", "old-internal")):
                self.assertEqual((repo / path).read_text(), text)
            self.assertFalse((repo / "apps/web/dist/new.txt").exists())
            quarantine = list((state / run["id"] / "quarantine").iterdir())
            self.assertEqual(len(quarantine), 3)
            self.assertEqual(life.cleanup(run, trigger="recover"), 0)
            self.assertEqual(run["status"], "clean")
            self.assertFalse(Path(run["work"]).exists())
            self.assertEqual([h["status"] for h in run["cleanup_history"]], ["blocked", "clean"])

    def test_build_isolation_continuous_owner_restores_baseline(self):
        repo, state, scratch = self.fake_build_repo()
        with patch.multiple(life, ROOT=repo, STATE=state, SCRATCH=scratch, ENV="test"):
            run, _ = life.create("verify", False)
            life.isolate_outputs(run)
            (repo / "apps/web/dist").mkdir(exist_ok=True)
            (repo / "apps/api-go/bin").mkdir(exist_ok=True)
            (repo / "apps/web/dist/new.txt").write_text("new-web")
            (repo / "apps/api-go/bin/np").write_text("new-bin")
            (repo / "apps/api-go/internal/web/dist/new.txt").write_text("new-internal")
            run.update(worker=self.dead_pid(), worker_identity="dead-worker")
            life.save(run)
            self.assertEqual(life.cleanup(run, continuous_build_owner=True, trigger="run"), 0)
            self.assertEqual(run["status"], "clean")
            self.assertFalse(Path(run["work"]).exists())
            self.assertFalse((repo / "apps/web/dist/new.txt").exists())
            self.assertEqual((repo / "apps/web/dist/old.txt").read_text(), "old-web")
            self.assertEqual((repo / "apps/api-go/bin/np").read_text(), "old-bin")
            self.assertEqual((repo / "apps/api-go/internal/web/dist/old.txt").read_text(),
                             "old-internal")
            self.assertFalse((state / run["id"] / "quarantine").exists())

    def test_docker_release_autoremove_anonymous_volume_and_partial_failure(self):
        key = "b" * 24
        fake = FakeDocker(key)
        mysql = fake.add_container("mysql", mounts=[dict(
            Type="volume", Name="a" * 64, Destination="/var/lib/mysql")])
        fake.add_container("entrypoint", auto_remove=True,
                           mounts=[dict(Type="tmpfs", Destination="/tmp")])
        run = dict(id=key, daemon=fake.daemon,
                   docker=[dict(role="mysql"), dict(role="entrypoint")])
        with patch.object(engine, "subprocess", fake.namespace()):
            engine.release(run, lambda r: None, lambda *o: False, life.require)
        self.assertIn(["rm", "-v", mysql], fake.removed)
        self.assertEqual(fake.containers, {})
        self.assertNotIn("docker_errors", run)
        self.assertTrue(all(item["status"] == "released" for item in run["docker"]))

        failing = FakeDocker(key)
        bad = failing.add_container("mysql", mounts=[dict(
            Type="volume", Name="a" * 64, Destination="/var/lib/mysql")])
        good = failing.add_container("entrypoint", auto_remove=True,
                                     mounts=[dict(Type="tmpfs", Destination="/tmp")])
        failing.fail_stop.add(bad)
        run = dict(id=key, daemon=failing.daemon,
                   docker=[dict(role="mysql"), dict(role="entrypoint")])
        with patch.object(engine, "subprocess", failing.namespace()):
            with self.assertRaises(life.Unsafe) as caught:
                engine.release(run, lambda r: None, lambda *o: False, life.require)
        self.assertEqual(str(caught.exception), "TimeoutExpired")
        self.assertNotIn(good, [c["Id"] for c in failing.containers.values()])
        self.assertIn("np-" + key + "-mysql", failing.containers)
        self.assertEqual(run["docker_errors"][0], "TimeoutExpired")
        self.assertTrue(all(item["status"] == "partial" for item in run["docker"]))

        foreign = FakeDocker(key)
        mounted = foreign.add_container(
            "mysql", mounts=[dict(Type="volume", Name="host-data", Destination="/var/lib/mysql")])
        run = dict(id=key, daemon=foreign.daemon, docker=[dict(role="mysql")])
        with patch.object(engine, "subprocess", foreign.namespace()):
            with self.assertRaises(life.Unsafe) as caught:
                engine.release(run, lambda r: None, lambda *o: False, life.require)
        self.assertEqual(str(caught.exception), "foreign-mount")
        self.assertIn("np-" + key + "-mysql", foreign.containers)
        self.assertEqual(foreign.removed, [])

    def test_cli_docker_partial_cleanup_keeps_invalid_and_releases_valid(self):
        key = "1" * 24
        prefix = "np-" + key
        fake_dir = self.base / "docker-bin"
        fake_dir.mkdir()
        state_file = self.base / "docker-state.json"
        mysql_id = ("mysql" + "0" * 64)[:64]
        entry_id = ("entry" + "0" * 64)[:64]
        state = {
            "daemon": "daemon-" + key,
            "containers": {
                prefix + "-mysql": {
                    "Id": mysql_id, "Name": "/" + prefix + "-mysql",
                    "Config": {"Labels": {"np.run": key}},
                    "HostConfig": {"NetworkMode": "none", "AutoRemove": False},
                    "NetworkSettings": {"Networks": {}, "Ports": {}},
                    "State": {"Running": True}, "Mounts": [],
                },
                prefix + "-entrypoint": {
                    "Id": entry_id, "Name": "/" + prefix + "-entrypoint",
                    "Config": {"Labels": {"np.run": key}},
                    "HostConfig": {"NetworkMode": "none", "AutoRemove": False},
                    "NetworkSettings": {"Networks": {}, "Ports": {}},
                    "State": {"Running": True},
                    "Mounts": [{"Type": "bind", "Source": "/etc", "Destination": "/etc"}],
                },
            },
            "volumes": {}, "networks": {}, "stopped": [], "removed": [],
        }
        state_file.write_text(json.dumps(state))
        script = r'''#!__PYTHON__
import json, sys
from pathlib import Path
path = Path("__STATE__")
s = json.loads(path.read_text())
def save(): path.write_text(json.dumps(s))
def label(item):
    if "Config" in item:
        return item["Config"].get("Labels") or {}
    return item.get("Labels") or {}
args = sys.argv[1:]
if args[:3] == ["info", "--format", "{{.ID}}"]:
    print(s["daemon"]); sys.exit(0)
kind = args[0]
if kind in ("container", "volume", "network") and args[1] == "ls":
    idx = 2
    if args[idx] == "-a": idx += 1
    filt, field = args[idx + 1], args[idx + 3]
    table = {"container": s["containers"], "volume": s["volumes"], "network": s["networks"]}[kind]
    if filt.startswith("label="):
        name, _, wanted = filt[6:].partition("=")
        names = [n for n, item in table.items() if label(item).get(name) == wanted]
    else:
        raw = filt[5:]
        if raw.startswith("^/?"):
            raw = raw[3:]
        elif raw.startswith("^/"):
            raw = raw[2:]
        if raw.endswith("$"):
            raw = raw[:-1]
        names = [raw] if raw in table else []
    print("\n".join(sorted(names)))
    sys.exit(0)
if kind == "container" and args[1] == "inspect" and args[2] == "-f":
    cid = args[4]
    item = next((c for c in s["containers"].values() if c["Id"] == cid), None)
    if item is None:
        print("No such container", file=sys.stderr); sys.exit(1)
    print(("running" if item["State"]["Running"] else "exited") + "/0")
    sys.exit(0)
if kind == "container" and args[1] == "inspect":
    item = s["containers"].get(args[2])
    if item is None:
        print("No such container", file=sys.stderr); sys.exit(1)
    print(json.dumps([item])); sys.exit(0)
if kind == "stop":
    cid = args[-1]
    item = next((c for c in s["containers"].values() if c["Id"] == cid), None)
    if item is None: sys.exit(1)
    s["stopped"].append(cid); item["State"]["Running"] = False; save(); print(cid); sys.exit(0)
if kind == "rm":
    cid = args[-1]
    name = next((n for n, c in s["containers"].items() if c["Id"] == cid), None)
    if name is None: sys.exit(1)
    s["removed"].append(list(args)); del s["containers"][name]; save(); print(cid); sys.exit(0)
print("unsupported " + " ".join(args), file=sys.stderr)
sys.exit(2)
'''
        docker = fake_dir / "docker"
        docker.write_text(script.replace("__PYTHON__", sys.executable)
                          .replace("__STATE__", str(state_file)))
        docker.chmod(0o755)
        self.state.mkdir(mode=0o700)
        folder = self.state / key
        folder.mkdir(mode=0o700)
        work = Path("/tmp").resolve() / f"np-{os.getuid()}" / key
        run = dict(id=key, uid=os.getuid(), host=socket.gethostname(),
                   environment="test", purpose="test", created=time.time(),
                   status="running", work=str(work), evidence=str(folder / "evidence"),
                   owner=os.getpid(), owner_identity=None, services=[],
                   docker=[dict(role="mysql", created=0, status="planned"),
                           dict(role="entrypoint", created=0, status="planned")],
                   intents=[], cleanup_history=[], phase="running", ci=False, job="",
                   until=0, result=None, daemon=state["daemon"])
        (folder / "run.json").write_text(json.dumps(run))
        env = {**self.env, "PATH": f"{fake_dir}:{self.env['PATH']}"}
        result = subprocess.run([*MANAGER, "recover", "--id", key, "--apply"],
                                capture_output=True, text=True, env=env, timeout=30)
        self.assertEqual(result.returncode, 73, result.stderr)
        self.assertIn("foreign-mount", result.stderr)
        final = json.loads(state_file.read_text())
        self.assertNotIn(prefix + "-mysql", final["containers"])
        self.assertIn(prefix + "-entrypoint", final["containers"])
        self.assertTrue(final["containers"][prefix + "-entrypoint"]["State"]["Running"])
        self.assertEqual(final["stopped"], [mysql_id])
        self.assertIn(mysql_id, [command[-1] for command in final["removed"]])
        self.assertNotIn(entry_id, [command[-1] for command in final["removed"]])
        stored = self.worker_record(key)
        self.assertEqual(stored["status"], "blocked")
        self.assertIsNone(stored["result"])
        self.assertIn("foreign-mount", stored["errors"])
        self.assertEqual(stored["docker_errors"][0], "foreign-mount")
        self.assertTrue(all(item["status"] == "partial" for item in stored["docker"]))
        self.assertEqual(stored["cleanup_history"][-1]["status"], "blocked")
        self.assertIn("foreign-mount", stored["cleanup_history"][-1]["errors"])

    def test_docker_release_volume_fixture_containers_and_volumes(self):
        key = "c" * 24
        fake = FakeDocker(key)
        for role in ("seed", "restore", "restart"):
            fake.add_container(role)
        for role in ("source", "restored"):
            fake.add_volume(role)
        run = dict(id=key, daemon=fake.daemon, docker=[dict(role="volume")])
        with patch.object(engine, "subprocess", fake.namespace()):
            engine.release(run, lambda r: None, lambda *o: False, life.require)
        self.assertEqual(fake.containers, {})
        self.assertEqual(fake.volumes, {})
        self.assertNotIn("docker_errors", run)
        self.assertTrue(all(item["status"] == "released" for item in run["docker"]))

    def test_docker_release_volume_role_does_not_touch_unregistered_containers(self):
        key = "d" * 24
        fake = FakeDocker(key)
        fixtures = {role: fake.add_container(role) for role in ("seed", "restore", "restart")}
        unregistered = {role: fake.add_container(role)
                        for role in ("mysql", "postgres", "entrypoint")}
        for role in ("source", "restored"):
            fake.add_volume(role)
        run = dict(id=key, daemon=fake.daemon, docker=[dict(role="volume")])
        with patch.object(engine, "subprocess", fake.namespace()):
            with self.assertRaises(life.Unsafe) as caught:
                engine.release(run, lambda r: None, lambda *o: False, life.require)
        self.assertEqual(str(caught.exception), "unexpected-container")
        self.assertIn("unexpected-container", run["docker_errors"])
        self.assertTrue(all(item["status"] == "partial" for item in run["docker"]))
        # 已登记的 volume 夹具与专用卷正常回收。
        self.assertEqual(fake.volumes, {})
        for role, cid in fixtures.items():
            self.assertIn(cid, fake.stopped)
            self.assertNotIn("np-" + key + "-" + role, fake.containers)
        # 未登记角色的容器保持运行，从未收到 stop/rm。
        self.assertEqual(set(fake.containers),
                         {"np-" + key + "-" + role for role in unregistered})
        for role, cid in unregistered.items():
            name = "np-" + key + "-" + role
            self.assertTrue(fake.containers[name]["State"]["Running"])
            self.assertNotIn(cid, fake.stopped)
        removed_cids = {command[-1] for command in fake.removed}
        self.assertTrue(removed_cids.isdisjoint(unregistered.values()))
        self.assertTrue(set(fixtures.values()) <= removed_cids)

    def test_docker_release_mysql_role_does_not_touch_unregistered_containers(self):
        key = "e" * 24
        fake = FakeDocker(key)
        mysql = fake.add_container("mysql")
        unregistered = {role: fake.add_container(role) for role in ("postgres", "entrypoint")}
        run = dict(id=key, daemon=fake.daemon, docker=[dict(role="mysql")])
        with patch.object(engine, "subprocess", fake.namespace()):
            with self.assertRaises(life.Unsafe) as caught:
                engine.release(run, lambda r: None, lambda *o: False, life.require)
        # 只登记 mysql：mysql 正常回收；其余未登记角色容器保持运行且未被 stop/rm。
        self.assertIn(mysql, fake.stopped)
        self.assertEqual(set(fake.containers),
                         {"np-" + key + "-postgres", "np-" + key + "-entrypoint"})
        for role, cid in unregistered.items():
            self.assertTrue(fake.containers["np-" + key + "-" + role]["State"]["Running"])
            self.assertNotIn(cid, fake.stopped)
        removed_cids = {command[-1] for command in fake.removed}
        self.assertIn(mysql, removed_cids)
        self.assertTrue(removed_cids.isdisjoint(unregistered.values()))
        self.assertEqual(str(caught.exception), "unexpected-container")
        self.assertIn("unexpected-container", run["docker_errors"])
        self.assertTrue(all(item["status"] == "partial" for item in run["docker"]))

    def test_docker_release_network_role_does_not_touch_containers_or_volumes(self):
        key = "f" * 24
        fake = FakeDocker(key)
        roles = ("mysql", "postgres", "entrypoint", "seed", "restore", "restart")
        for role in roles:
            fake.add_container(role)
        for role in ("source", "restored"):
            fake.add_volume(role)
        fake.add_network()
        run = dict(id=key, daemon=fake.daemon, docker=[dict(role="network")])
        with patch.object(engine, "subprocess", fake.namespace()):
            with self.assertRaises(life.Unsafe) as caught:
                engine.release(run, lambda r: None, lambda *o: False, life.require)
        # 仅登记 network：专用网络正常回收，同 Run ID 的容器和卷一律不动。
        self.assertEqual(fake.networks, {})
        self.assertEqual(set(fake.containers),
                         {"np-" + key + "-" + role for role in roles})
        self.assertEqual(fake.stopped, [])
        self.assertEqual(fake.removed, [])
        self.assertTrue(all(c["State"]["Running"] for c in fake.containers.values()))
        self.assertEqual(set(fake.volumes),
                         {"np-" + key + "-source", "np-" + key + "-restored"})
        self.assertEqual(str(caught.exception), "unexpected-container")
        self.assertIn("unexpected-container", run["docker_errors"])
        self.assertIn("unexpected-volume", run["docker_errors"])
        self.assertTrue(all(item["status"] == "partial" for item in run["docker"]))

    def _assert_single_role_docker_release(self, role, key, extra_roles=()):
        self.assertRegex(key, r"^[0-9a-f]{24}$")
        fake = FakeDocker(key)
        target = fake.add_container(role)
        protected = {name: fake.add_container(name) for name in extra_roles}
        for info in fake.containers.values():
            self.assertEqual(info["Mounts"], [])
            self.assertFalse(info["HostConfig"]["AutoRemove"])
            self.assertTrue(info["State"]["Running"])

        run = dict(id=key, daemon=fake.daemon, docker=[dict(role=role)])
        calls = []
        namespace = fake.namespace()
        forward = namespace.run

        def spy(args, **kwargs):
            calls.append(list(args[1:]))
            return forward(args, **kwargs)

        namespace.run = spy
        with patch.object(engine, "subprocess", namespace):
            if extra_roles:
                with self.assertRaises(life.Unsafe) as caught:
                    engine.release(run, lambda r: None, lambda *o: False, life.require)
            else:
                engine.release(run, lambda r: None, lambda *o: False, life.require)

        target_name = fake.prefix + "-" + role
        self.assertEqual(len(run["docker"]), 1)
        self.assertEqual(run["docker"][0]["role"], role)
        self.assertEqual(run["inventory"], dict(
            containers=[target_name], volumes=[], networks=[]))
        self.assertEqual(fake.volumes, {})
        self.assertEqual(fake.networks, {})
        self.assertEqual(fake.stopped, [target])
        self.assertEqual(fake.removed, [["rm", target]])
        self.assertNotIn(target_name, fake.containers)

        stop_call = ["stop", "-t", "-1", target]
        rm_call = ["rm", target]
        self.assertEqual([call for call in calls if call and call[0] in {"stop", "rm"}],
                         [stop_call, rm_call])

        if extra_roles:
            self.assertEqual(str(caught.exception), "unexpected-container")
            self.assertEqual(run["docker_errors"][0], "unexpected-container")
            self.assertTrue(all(item["status"] == "partial" for item in run["docker"]))
            self.assertEqual(set(fake.containers),
                             {fake.prefix + "-" + name for name in extra_roles})
            for name, cid in protected.items():
                container = fake.containers[fake.prefix + "-" + name]
                self.assertEqual(container["Id"], cid)
                self.assertTrue(container["State"]["Running"])
                self.assertNotIn(cid, fake.stopped)
                self.assertNotIn(cid, [command[-1] for command in fake.removed])
        else:
            self.assertNotIn("docker_errors", run)
            self.assertTrue(all(item["status"] == "released" for item in run["docker"]))
            self.assertEqual(fake.containers, {})

    def test_docker_release_postgres_only(self):
        scenarios = (
            ("only", (), "1" * 24),
            ("known-extra", ("mysql", "entrypoint"), "2" * 24),
            ("unknown-extra", ("rogue",), "3" * 24),
        )
        for label, extra_roles, key in scenarios:
            with self.subTest(scenario=label):
                self._assert_single_role_docker_release("postgres", key, extra_roles)

    def test_docker_release_entrypoint_only(self):
        scenarios = (
            ("only", (), "4" * 24),
            ("known-extra", ("mysql", "postgres"), "5" * 24),
            ("unknown-extra", ("rogue",), "6" * 24),
        )
        for label, extra_roles, key in scenarios:
            with self.subTest(scenario=label):
                self._assert_single_role_docker_release("entrypoint", key, extra_roles)


if __name__ == "__main__":
    unittest.main(verbosity=2)
