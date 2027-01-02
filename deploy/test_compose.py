"""Validate the Go-only Compose configuration without starting containers or reading .env.

Static contract tests always run.  Tests that ask Docker Compose to render the interpolated model
are skipped with an explicit reason when Docker/Compose is unavailable (this workspace has no
Docker); they must pass to claim the render checks.
"""
from __future__ import annotations

import importlib.util
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import subprocess
import sys
import tempfile
import unittest

DEPLOY = Path(__file__).resolve().parent
REPO = DEPLOY.parent
IMAGE = "ghcr.io/leunghope/nectarpush:"
VERSION = json.loads((REPO / "package.json").read_text(encoding="utf-8"))["version"]
COMPOSE = DEPLOY / "docker-compose.yml"
DOCKERFILE = DEPLOY / "Dockerfile.go"
DOCKERIGNORE = DEPLOY / "Dockerfile.go.dockerignore"
VOLUME_SCRIPT = DEPLOY / "test_go_volume.sh"
IMAGE_SCRIPT = DEPLOY / "test_go_image.sh"
ENTRYPOINT_SCRIPT = DEPLOY / "test_go_entrypoint.sh"
PUBLISH_WORKFLOW = REPO / ".github" / "workflows" / "docker-publish.yml"


def _docker_compose_available() -> bool:
    if shutil.which("docker") is None:
        return False
    try:
        probe = subprocess.run(
            ["docker", "compose", "version"], capture_output=True, timeout=15, check=False
        )
    except (OSError, subprocess.SubprocessError):
        return False
    return probe.returncode == 0


DOCKER_COMPOSE_AVAILABLE = _docker_compose_available()
requires_docker_compose = unittest.skipUnless(
    DOCKER_COMPOSE_AVAILABLE,
    "Docker Compose 不可用（本机无 Docker 或缺少 compose 插件）：跳过实际渲染测试；静态契约测试仍已执行。",
)


def _strip_hash_comments(text: str) -> str:
    return "\n".join(line for line in text.splitlines() if not line.lstrip().startswith("#"))


def _load_go_message_tests() -> None:
    """Register test_go_messages.py test cases in this module too.

    The manual audit and the acceptance command execute ``deploy/test_compose.py`` directly; loading the phase
    tests here means the single command covers ENV-02 phase parsing/read-only restart behavior.
    """
    if str(DEPLOY) not in sys.path:
        sys.path.insert(0, str(DEPLOY))
    import test_go_messages  # noqa: PLC0415

    for name, value in vars(test_go_messages).items():
        if (
            isinstance(value, type)
            and issubclass(value, unittest.TestCase)
            and value is not unittest.TestCase
        ):
            globals().setdefault(name, value)


_load_go_message_tests()


class StaticContractTest(unittest.TestCase):
    def test_compose_static_isolation_required_env_and_hardening(self) -> None:
        text = COMPOSE.read_text(encoding="utf-8")
        body = _strip_hash_comments(text)
        self.assertIn("name: ${COMPOSE_PROJECT_NAME:-nectarpush}", body)
        # Required secrets/data dir fail fast: no empty/fallback values for secret or data dir.
        self.assertRegex(body, r"SESSION_SECRET:\s*\$\{SESSION_SECRET:\?[^}]*\}")
        self.assertIn("source: ${NP_DATA_DIR:?", body)
        self.assertNotIn("${SESSION_SECRET:-", body)
        self.assertNotIn("${NP_DATA_DIR:-", body)
        self.assertIn("ENCRYPTION_KEY: ${ENCRYPTION_KEY:-}", body)
        self.assertIn("DATABASE_URL: ${DATABASE_URL:-file:/data/nectarpush.db}", body)
        # Bind mount must target /data and never create a missing host directory.
        self.assertIn("create_host_path: false", body)
        self.assertNotIn("create_host_path: true", body)
        self.assertIn("target: /data", body)
        # Legacy PORT is only a host-side fallback. Never pass it to the service.
        mapping = '127.0.0.1:${NP_PORT:-${PORT:-3000}}:3000'
        self.assertRegex(body, rf'(?m)^ +-[ ]+"{re.escape(mapping)}" *$')
        self.assertEqual(body.count("${PORT"), 1)
        self.assertNotRegex(body, r"(?m)^ +(?:- +)?PORT(?:[:=]|\s*$)")
        self.assertNotIn("0.0.0.0:", body)
        # Non-root, read-only root filesystem, dropped capabilities and writable /tmp tmpfs.
        self.assertIn('user: "10001:10001"', body)
        self.assertIn("read_only: true", body)
        self.assertNotIn("read_only: false", body)
        self.assertIn("cap_drop:", body)
        self.assertRegex(body, r"(?m)^\s*-\s*ALL\s*$")
        self.assertIn("no-new-privileges:true", body)
        self.assertIn('"/tmp:rw,noexec,nosuid,size=64m"', body)
        # Image/build defaults remain present so `up --no-build` and source builds are explicit.
        self.assertIn(f"image: ghcr.io/leunghope/nectarpush:${{NECTARPUSH_VERSION:-{VERSION}}}", body)
        self.assertIn("context: ..", body)
        self.assertIn("dockerfile: deploy/Dockerfile.go", body)
        # Environment isolation: no fixed container name, host networking, shared external network,
        # env_file pointing at shared secrets, privileged mode, or hard-coded private paths/IPs.
        for forbidden in ("container_name:", "network_mode:", "privileged:", "env_file:", "external:"):
            self.assertNotIn(forbidden, body, forbidden)
        self.assertNotIn("deploy/data", body)
        self.assertNotRegex(body, r"(?:/Users/|/home/|/srv/|/var/|/opt/)")
        ips = set(re.findall(r"(?<![\w.])(?:\d{1,3}\.){3}\d{1,3}(?![\w.])", body))
        self.assertEqual(ips, {"127.0.0.1"}, f"unexpected hard-coded IPs in compose: {ips}")

    def test_dockerfile_static_nonroot_readonly_single_binary_multiarch(self) -> None:
        text = DOCKERFILE.read_text(encoding="utf-8")
        self.assertIn("FROM alpine:3.21 AS runtime", text)
        runtime_body = _strip_hash_comments(text.split("FROM alpine:3.21 AS runtime", 1)[1])
        for required in (
            "USER 10001:10001",
            'ENTRYPOINT ["/app/np"]',
            "COPY --from=build --chown=0:0 /out/np /app/np",
            "chown 10001:10001 /data",
            "chmod 0750 /data",
            "TMPDIR=/tmp",
            "EXPOSE 3000",
            "HEALTHCHECK",
        ):
            self.assertIn(required, runtime_body)
        self.assertRegex(runtime_body, r"(?m)^USER 10001:10001\s*$")
        self.assertNotRegex(runtime_body, r"(?m)^USER\s+(?:root|0)(?::0)?\s*$")
        self.assertNotIn("chmod 777", text)
        self.assertNotIn("chmod -R 777", text)
        self.assertNotIn("chown -R", text)
        self.assertEqual(
            re.findall(r"\bchown\s+10001:10001\s+(/\S+)", runtime_body),
            ["/data"],
            "only /data may be assigned to the runtime user",
        )
        self.assertNotIn("chown 10001:10001 /app", runtime_body)
        # Final user in the image is always the fixed unprivileged account.
        users = re.findall(r"(?m)^USER\s+(\S+)\s*$", text)
        self.assertEqual(users[-1], "10001:10001")
        # No Node/Prisma runtime tools may reappear in the final stage.
        for forbidden in (r"\bnode\b", r"\bnpm\b", r"\bpnpm\b", r"\bprisma\b"):
            self.assertNotRegex(runtime_body, forbidden)
        # Multi-architecture build inputs/comments are explicit, no rollback wording remains.
        for required in ("TARGETOS", "TARGETARCH", "BUILDPLATFORM", "CGO_ENABLED=0", "buildx"):
            self.assertIn(required, text)
        self.assertIn("linux/amd64", text)
        self.assertIn("linux/arm64", text)
        self.assertNotIn("保留用于历史回滚", text)

    def test_dockerfile_genmeta_uses_current_verify_and_record_cli(self) -> None:
        text = DOCKERFILE.read_text(encoding="utf-8")
        # A fresh image build must validate the web manifest with the current
        # genmeta CLI and record metadata from a manifest-bearing source into a
        # clean destination (without the manifest). The old positional invocation
        # failed every real `docker build` with "unknown command".
        self.assertIn("genmeta verify --source /tmp/web-dist", text)
        self.assertIn(
            "genmeta record --source /tmp/web-dist --dest internal/web/dist", text
        )
        self.assertNotIn("genmeta internal/web/dist", text)
        self.assertIn("rm -f internal/web/dist/.np-build-manifest.json", text)

    def test_dockerignore_excludes_local_data_and_secrets(self) -> None:
        text = DOCKERIGNORE.read_text(encoding="utf-8")
        for pattern in ("**/.env*", "**/*.db*", "**/data", "**/backups", "**/node_modules", "**/dist"):
            self.assertIn(pattern, text)
        # Build-time scripts are required by the web build stage; keep them in the
        # dockerignore whitelist so a fresh image build cannot lose build-web.mjs.
        for required in (
            "!apps/web/index.html",
            "!apps/web/public/**",
            "!apps/web/scripts/**",
            "!apps/web/src/**",
        ):
            self.assertIn(required, text, required)
        for line in text.splitlines():
            if line.startswith("!"):
                self.assertFalse(
                    any(token in line for token in (".env", ".db", ".sqlite", "data", "backups", "secret", ".key", ".pem")),
                    f"dockerignore must not re-include local data/secret path: {line}",
                )

    def test_go_volume_drill_phase_contract(self) -> None:
        text = VOLUME_SCRIPT.read_text(encoding="utf-8")
        code = _strip_hash_comments(text)
        self.assertIn("NP_EXPECTED_VERSION", code)
        self.assertIn('check_startup "$source_volume" seed', code)
        self.assertIn('check_startup "$restored_volume" restore', code)
        self.assertIn('check_startup "$source_volume" restart', code)
        self.assertNotIn("rollback", code.lower(), "rollback phase was removed from the contract")
        self.assertIn('python3 -B check_go_messages.py "$container" "$2"', code)
        self.assertIn('bash restore.sh "$out"/*.tar.gz -v "$restored_volume" --image "$NP_IMAGE"', code)
        self.assertIn('bash backup.sh -v "$source_volume" -o "$out"', code)
        self.assertIn("unset NP_DATA_DIR", code)
        self.assertIn("docker volume inspect", code)
        self.assertNotIn("--privileged", code)
        self.assertNotIn("chmod 777", code)
        self.assertNotIn("chmod -R", code)

    def test_go_image_script_has_explicit_skip_and_static_mode(self) -> None:
        text = IMAGE_SCRIPT.read_text(encoding="utf-8")
        self.assertTrue(text.startswith("#!/bin/sh\n"))
        self.assertIn("SKIP:", text)
        self.assertIn("STATIC-ONLY:", text)
        self.assertIn("NP_REQUIRE_CONTAINER", text)
        self.assertIn("USER 10001:10001", text)
        self.assertIn('ENTRYPOINT ["/app/np"]', text)
        self.assertIn("127.0.0.1:${NP_PORT:-${PORT:-3000}}:3000", text)
        self.assertIn("EXPECTED_VERSION", text)
        # Docker --tmpfs inherits /data's root:root 0750 mode; the documented
        # read-only smoke command must request the runtime owner explicitly.
        self.assertIn(
            "--tmpfs /data:rw,size=64m,uid=10001,gid=10001,mode=0750", text
        )

    def test_default_entrypoint_pid1_script_contract(self) -> None:
        text = ENTRYPOINT_SCRIPT.read_text(encoding="utf-8")
        self.assertTrue(text.startswith("#!/usr/bin/env bash\n"))
        for needle in (
            "docker run -d",
            "--read-only",
            "--tmpfs /tmp:rw,noexec,nosuid,size=64m",
            "--tmpfs /data:rw,size=64m,uid=10001,gid=10001,mode=0750",
            "/proc/1/comm",
            "readlink /proc/1/exe",
            "/proc/1/status",
            "State.ExitCode",
            "np_lifecycle docker-plan entrypoint",
            'docker run -d --label "np.run=$NP_RUN_ID"',
            "docker stop -t -1",
        ):
            self.assertIn(needle, text)
        self.assertNotIn("docker rm -f", text)
        self.assertNotRegex(text, r"(?m)^\s*--entrypoint\b")
        self.assertNotIn("--privileged", text)
        self.assertNotIn("chmod 777", text)
        self.assertNotIn("chmod -R", text)
        self.assertNotIn("docker volume", text)

    def test_publish_image_smoke_tests_match_container_contract(self) -> None:
        if __package__:
            from .test_ci_workflow import load_workflow
        else:
            from test_ci_workflow import load_workflow

        workflow, _ = load_workflow(PUBLISH_WORKFLOW)
        for job in ("validate", "build"):
            with self.subTest(job=job):
                steps = workflow["jobs"][job]["steps"]
                smoke = [s for s in steps if "deploy/test_go_image.sh" in s.get("run", "")]
                self.assertEqual(len(smoke), 1)
                self.assertNotIn("if", smoke[0])
                self.assertNotIn("continue-on-error", smoke[0])
                self.assertEqual(smoke[0]["env"]["ARCH"], "${{ matrix.arch }}")
                section = smoke[0]["run"]
                self.assertIn("--network none --read-only", section)
                self.assertIn("--tmpfs /tmp:rw,noexec,nosuid,size=64m", section)
                self.assertIn("--tmpfs /data:rw,size=64m,uid=10001,gid=10001,mode=0750", section)
                self.assertNotRegex(section, r"--tmpfs /data(?:\s|\\|$)")
                self.assertIn("--entrypoint /bin/sh", section)
                self.assertIn("EXPECT_READONLY_ROOT=1", section)
                self.assertIn('EXPECTED_VERSION="$version"', section)
                self.assertIn('EXPECTED_COMMIT="$GITHUB_SHA"', section)
                if job == "build":
                    self.assertIn("docker image inspect -f '{{.Os}}/{{.Architecture}}'", section)
                    self.assertIn('"linux/$ARCH"', section)

    @unittest.skipIf(Path("/app/np").exists(), "已在候选镜像容器内，不运行宿主机静态模式测试")
    def test_go_image_host_mode_is_explicit_static_only(self) -> None:
        env = {k: v for k, v in os.environ.items() if k != "NP_REQUIRE_CONTAINER"}
        result = subprocess.run(
            ["sh", str(IMAGE_SCRIPT)],
            cwd=REPO,
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("SKIP:", result.stdout)
        self.assertIn("STATIC-ONLY:", result.stdout)
        self.assertNotIn("shutdown passed", result.stdout)

    def test_node_backend_assets_removed(self) -> None:
        for name in ("docker-compose.node.yml", "Dockerfile", "docker-entrypoint.sh",
                     "check_legacy_rollback.py"):
            self.assertFalse((DEPLOY / name).exists(), name)


class ComposePreflightTest(unittest.TestCase):
    """ENV-03: relative/missing NP_DATA_DIR and required variables fail before docker runs."""

    @staticmethod
    def _clean_env(overrides: dict[str, str] | None = None, path: str | None = None) -> dict[str, str]:
        env = {
            key: value
            for key, value in os.environ.items()
            if key not in ("NP_DATA_DIR", "SESSION_SECRET", "NP_PORT", "PORT", "COMPOSE_PROJECT_NAME")
        }
        if path is not None:
            env["PATH"] = path
        env.update(overrides or {})
        return env

    def _preflight(
        self, args: list[str] | None = None, env: dict[str, str] | None = None, cwd: Path | None = None
    ) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            [sys.executable, "-B", str(DEPLOY / "compose_preflight.py"), *(args or [])],
            cwd=str(cwd or DEPLOY),
            env=self._clean_env(env),
            capture_output=True,
            text=True,
            check=False,
        )

    def test_absolute_existing_directory_passes(self) -> None:
        with tempfile.TemporaryDirectory() as data:
            result = self._preflight(env={"NP_DATA_DIR": str(Path(data).resolve()),
                                          "SESSION_SECRET": "preflight-test-secret"})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "")
        self.assertEqual(result.stderr, "")

    def test_missing_and_empty_required_variables_fail(self) -> None:
        with tempfile.TemporaryDirectory() as data:
            absolute = str(Path(data).resolve())
            cases = [
                ({"SESSION_SECRET": "preflight-test-secret"}, "NP_DATA_DIR"),
                ({"NP_DATA_DIR": absolute}, "SESSION_SECRET"),
                ({"NP_DATA_DIR": "", "SESSION_SECRET": "preflight-test-secret"}, "NP_DATA_DIR"),
                ({"NP_DATA_DIR": absolute, "SESSION_SECRET": ""}, "SESSION_SECRET"),
                ({"NP_DATA_DIR": absolute, "SESSION_SECRET": "   "}, "SESSION_SECRET"),
            ]
            for env, expected in cases:
                with self.subTest(expected=expected, env_keys=sorted(env)):
                    result = self._preflight(env=env)
                    self.assertEqual(result.returncode, 2, result.stderr)
                    self.assertIn(expected, result.stderr)

    def test_relative_path_rejected_even_when_directory_exists(self) -> None:
        with tempfile.TemporaryDirectory() as root:
            (Path(root) / "relative-data").mkdir()
            result = self._preflight(
                env={"NP_DATA_DIR": "relative-data", "SESSION_SECRET": "preflight-test-secret"},
                cwd=Path(root),
            )
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("绝对路径", result.stderr)
        self.assertIn("拒绝相对路径", result.stderr)

    def test_missing_or_non_directory_absolute_path_fails(self) -> None:
        with tempfile.TemporaryDirectory() as root:
            missing = str((Path(root) / "not-created").resolve())
            file_path = Path(root) / "not-a-dir"
            file_path.write_text("x", encoding="utf-8")
            for value, expected in ((missing, "不存在"), (str(file_path.resolve()), "目录")):
                with self.subTest(value=value):
                    result = self._preflight(
                        env={"NP_DATA_DIR": value, "SESSION_SECRET": "preflight-test-secret"}
                    )
                    self.assertEqual(result.returncode, 2, result.stderr)
                    self.assertIn(expected, result.stderr)
                    self.assertFalse(Path(missing).exists(), "preflight must never create the host directory")

    def test_dotenv_and_export_quotes_are_loaded_and_shell_env_wins(self) -> None:
        with tempfile.TemporaryDirectory() as root:
            data = Path(root) / "data dir"
            data.mkdir()
            env_file = Path(root) / "test.env"
            env_file.write_text(
                f"# synthetic preflight test\nexport NP_DATA_DIR='{data}'\n"
                'SESSION_SECRET="preflight-test-secret"\n',
                encoding="utf-8",
            )
            result = self._preflight(args=["--env-file", str(env_file)])
            self.assertEqual(result.returncode, 0, result.stderr)
            # Shell environment overrides a valid .env value with an invalid relative path.
            result = self._preflight(
                args=["--env-file", str(env_file)],
                env={"NP_DATA_DIR": "relative-data"},
            )
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("拒绝相对路径", result.stderr)

    def test_default_dotenv_in_script_dir_is_validated(self) -> None:
        with tempfile.TemporaryDirectory() as root:
            script_dir = Path(root) / "deploy"
            script_dir.mkdir()
            data = script_dir / "data"
            data.mkdir()
            (script_dir / ".env").write_text(
                f"NP_DATA_DIR={data}\nSESSION_SECRET=preflight-test-secret\n", encoding="utf-8"
            )
            result = self._preflight(args=["--script-dir", str(script_dir)])
        self.assertEqual(result.returncode, 0, result.stderr)

    def _wrapper(
        self, args: list[str], env: dict[str, str], fake_bin: Path, log: Path
    ) -> subprocess.CompletedProcess[str]:
        fake_docker = fake_bin / "docker"
        if not fake_docker.exists():
            fake_docker.write_text(
                '#!/bin/sh\nprintf "%s\\n" "$*" >> "$NP_FAKE_DOCKER_LOG"\n',
                encoding="utf-8",
            )
            fake_docker.chmod(0o755)
        wrapper_env = self._clean_env(
            env | {"NP_FAKE_DOCKER_LOG": str(log)}, path=f"{fake_bin}:{os.environ.get('PATH', '')}"
        )
        return subprocess.run(
            ["bash", str(DEPLOY / "compose.sh"), *args],
            cwd=REPO,
            env=wrapper_env,
            capture_output=True,
            text=True,
            check=False,
        )

    def test_wrapper_rejects_relative_path_before_calling_docker(self) -> None:
        with tempfile.TemporaryDirectory() as root:
            fake_bin = Path(root) / "bin"
            fake_bin.mkdir()
            log = Path(root) / "docker.log"
            result = self._wrapper(
                ["config", "--quiet"],
                {"NP_DATA_DIR": "relative-data", "SESSION_SECRET": "preflight-test-secret"},
                fake_bin,
                log,
            )
            self.assertEqual(result.returncode, 2, result.stderr)
            self.assertIn("拒绝相对路径", result.stderr)
            self.assertFalse(log.exists(), "docker must not be invoked after preflight failure")

    def test_wrapper_passes_valid_environment_and_args_to_docker_compose(self) -> None:
        with tempfile.TemporaryDirectory() as root:
            fake_bin = Path(root) / "bin"
            fake_bin.mkdir()
            log = Path(root) / "docker.log"
            data = Path(root) / "data"
            data.mkdir()
            result = self._wrapper(
                ["config", "--quiet"],
                {"NP_DATA_DIR": str(data.resolve()), "SESSION_SECRET": "preflight-test-secret"},
                fake_bin,
                log,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(log.read_text(encoding="utf-8").strip(), "compose config --quiet")
            self.assertNotIn("preflight-test-secret", result.stdout + result.stderr)

    def test_wrapper_uses_explicit_env_file(self) -> None:
        with tempfile.TemporaryDirectory() as root:
            fake_bin = Path(root) / "bin"
            fake_bin.mkdir()
            log = Path(root) / "docker.log"
            data = Path(root) / "data"
            data.mkdir()
            env_file = Path(root) / "candidate.env"
            env_file.write_text(
                f"NP_DATA_DIR={data.resolve()}\nSESSION_SECRET=preflight-test-secret\n",
                encoding="utf-8",
            )
            result = self._wrapper(
                ["--env-file", str(env_file), "config", "--images"], {}, fake_bin, log
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(
                log.read_text(encoding="utf-8").strip(),
                f"compose --env-file {env_file} config --images",
            )


class ComposeRenderTest(unittest.TestCase):
    @requires_docker_compose
    def render(self, variables: dict[str, str], project: str = "np-check", expect_error: str = "") -> dict:
        result = subprocess.run(
            ["docker", "compose", "--env-file", os.devnull, "-p", project,
             "-f", "docker-compose.yml", "config", "--format", "json"],
            cwd=DEPLOY,
            env={key: os.environ[key] for key in ("PATH", "HOME") if key in os.environ} | variables,
            capture_output=True,
            check=False,
        )
        if expect_error:
            self.assertNotEqual(result.returncode, 0, f"{expect_error} must be required")
            self.assertIn(expect_error.encode(), result.stderr)
            return {}
        self.assertEqual(result.returncode, 0, result.stderr.decode(errors="replace"))
        return json.loads(result.stdout)

    @requires_docker_compose
    def test_secret_and_data_dir_required(self) -> None:
        with tempfile.TemporaryDirectory() as data:
            self.assertEqual(self.render({"NP_DATA_DIR": data}, expect_error="SESSION_SECRET"), {})
            self.assertEqual(self.render({"SESSION_SECRET": secrets.token_hex(32)}, expect_error="NP_DATA_DIR"), {})
            self.assertEqual(
                self.render({"SESSION_SECRET": "", "NP_DATA_DIR": data}, expect_error="SESSION_SECRET"), {}
            )
            self.assertEqual(
                self.render({"SESSION_SECRET": secrets.token_hex(32), "NP_DATA_DIR": ""}, expect_error="NP_DATA_DIR"), {}
            )

    @requires_docker_compose
    def test_host_port_compatibility(self) -> None:
        cases = [
            ({}, "3000"),
            ({"PORT": "13301"}, "13301"),
            ({"NP_PORT": "13302"}, "13302"),
            ({"NP_PORT": "13302", "PORT": "13301"}, "13302"),
            ({"NP_PORT": "", "PORT": "13301"}, "13301"),
            ({"NP_PORT": "", "PORT": ""}, "3000"),
        ]
        with tempfile.TemporaryDirectory() as data:
            base = {"SESSION_SECRET": secrets.token_hex(32), "NP_DATA_DIR": str(Path(data).resolve())}
            for variables, expected in cases:
                with self.subTest(variables=variables):
                    service = self.render(base | variables)["services"]["nectarpush"]
                    self.assertNotIn("PORT", service["environment"])
                    self.assertNotIn("NP_PORT", service["environment"])
                    port, = service["ports"]
                    self.assertEqual(port["host_ip"], "127.0.0.1")
                    self.assertEqual(port["published"], expected)
                    self.assertEqual(port["target"], 3000)

    @requires_docker_compose
    def test_go_runtime_loopback_readonly_and_isolated_mount(self) -> None:
        for custom in (False, True):
            with self.subTest(custom=custom), tempfile.TemporaryDirectory() as data:
                data = str(Path(data).resolve())
                env = {
                    "SESSION_SECRET": secrets.token_hex(32),
                    "NP_DATA_DIR": data,
                    "COMPOSE_PROJECT_NAME": "nectarpush-test",
                }
                if custom:
                    env.update(
                        NP_PORT="13300", DATABASE_URL="file:/data/example.db",
                        ENCRYPTION_KEY=secrets.token_hex(32), COOKIE_SECURE="true",
                        TRUST_PROXY="true", TZ="UTC", APP_VERSION="1.2.3",
                        GIT_COMMIT="example", NECTARPUSH_VERSION="candidate-test",
                        PUBLIC_BASE_URL="https://example.com", CORS_ORIGINS="https://example.com",
                    )
                config = self.render(env, project="nectarpush-test")
                self.assertEqual(config.get("name"), "nectarpush-test")
                go = config["services"]["nectarpush"]
                self.assertNotIn("container_name", go, "fixed container names collide across environments")
                self.assertNotIn("network_mode", go, "host/shared networking would break isolation")
                self.assertEqual(go.pop("image"), IMAGE + env.get("NECTARPUSH_VERSION", VERSION))
                build = go.pop("build")
                self.assertEqual(build["dockerfile"], "deploy/Dockerfile.go")
                self.assertEqual(Path(build["context"]), DEPLOY.parent)
                for key in ("APP_VERSION", "GIT_COMMIT"):
                    self.assertEqual(build["args"][key], env.get(key, ""))
                self.assertEqual(go.pop("user"), "10001:10001")
                self.assertEqual(go.get("read_only"), True)
                self.assertEqual(go.get("cap_drop"), ["ALL"])
                self.assertIn("no-new-privileges:true", go.get("security_opt", []))
                tmpfs = go.get("tmpfs", [])
                tmpfs_paths = tmpfs.keys() if isinstance(tmpfs, dict) else tmpfs
                self.assertTrue(any(str(item).startswith("/tmp") for item in tmpfs_paths), tmpfs)
                self.assertEqual(go["environment"]["SESSION_SECRET"], env["SESSION_SECRET"])
                port = go["ports"][0]
                self.assertEqual(port["published"], env.get("NP_PORT", "3000"))
                self.assertEqual(port["host_ip"], "127.0.0.1")
                self.assertEqual(port["target"], 3000)
                mount = go["volumes"][0]
                self.assertEqual(mount["type"], "bind")
                self.assertEqual(mount["target"], "/data")
                self.assertEqual(Path(mount["source"]), Path(data))
                self.assertFalse(mount["bind"]["create_host_path"])
                for network in config.get("networks", {}).values():
                    self.assertFalse(network.get("external"), "networks must stay project-scoped")


if __name__ == "__main__":
    unittest.main()
