"""Compare both Compose entry points without starting containers or reading .env."""

import json
import os
from pathlib import Path
import secrets
import subprocess
import unittest


DEPLOY = Path(__file__).resolve().parent
IMAGE = "ghcr.io/leunghope/nectarpush:"
VERSION = json.loads((DEPLOY.parent / "package.json").read_text())["version"]


class ComposeTest(unittest.TestCase):
    def render(self, filename: str, variables: dict[str, str]) -> dict:
        result = subprocess.run(
            ["docker", "compose", "--env-file", os.devnull, "-p", "np-check",
             "-f", filename, "config", "--format", "json"],
            cwd=DEPLOY,
            env={key: os.environ[key] for key in ("PATH", "HOME")} | variables,
            capture_output=True,
            check=False,
        )
        # Never include resolved environment values in assertion diagnostics.
        if "SESSION_SECRET" not in variables:
            self.assertNotEqual(result.returncode, 0, filename)
            self.assertIn(b"SESSION_SECRET", result.stderr)
            return {}
        self.assertEqual(result.returncode, 0, filename)
        services = json.loads(result.stdout)["services"]
        self.assertEqual(list(services), ["nectarpush"])
        return services["nectarpush"]

    def test_secret_required(self) -> None:
        for filename in ("docker-compose.yml", "docker-compose.node.yml"):
            with self.subTest(filename=filename):
                self.render(filename, {})

    def test_runtime_parity(self) -> None:
        for custom in (False, True):
            with self.subTest(custom=custom):
                env = {"SESSION_SECRET": secrets.token_hex(32)}
                if custom:
                    env.update(
                        PORT="3100", DATABASE_URL="file:/data/example.db",
                        ENCRYPTION_KEY=secrets.token_hex(32), COOKIE_SECURE="true",
                        TRUST_PROXY="true", TZ="UTC", APP_VERSION="1.2.3",
                        GIT_COMMIT="example", NECTARPUSH_VERSION="1.2.3", NECTARPUSH_NODE_VERSION="0.2.0",
                        PUBLIC_BASE_URL="https://example.com", CORS_ORIGINS="https://example.com",
                    )
                go = self.render("docker-compose.yml", env)
                node = self.render("docker-compose.node.yml", env)
                self.assertEqual(go.pop("image"), IMAGE + env.get("NECTARPUSH_VERSION", VERSION))
                self.assertEqual(node.pop("image"), IMAGE + env.get("NECTARPUSH_NODE_VERSION", "0.2.1"))
                self.assertNotIn("build", node.keys())
                build = go.pop("build")
                self.assertEqual(build["dockerfile"], "deploy/Dockerfile.go")
                self.assertEqual(Path(build["context"]), DEPLOY.parent)
                for key in ("APP_VERSION", "GIT_COMMIT"):
                    self.assertEqual(build["args"][key], env.get(key, ""))
                self.assertTrue(go == node, "Go and Node runtime settings differ")
                self.assertTrue(go["environment"]["SESSION_SECRET"] == env["SESSION_SECRET"])
                self.assertEqual(go["ports"][0]["published"], env.get("PORT", "3000"))
                self.assertEqual(go["volumes"][0]["target"], "/data")

    def test_node_rollback_ignores_latest(self) -> None:
        env = {"SESSION_SECRET": secrets.token_hex(32), "NECTARPUSH_VERSION": "latest"}
        self.assertEqual(self.render("docker-compose.node.yml", env)["image"], IMAGE + "0.2.1")


if __name__ == "__main__":
    unittest.main()
