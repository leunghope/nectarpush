#!/usr/bin/env python3
"""Regression tests for scripts/test-db-tls.sh credential-log hygiene (R-01.1).

The static tests never start a database. The integration tests start ephemeral
loopback MySQL/PostgreSQL fixtures from NP_MYSQL_BASE / NP_PG_BASE with fresh
random credentials or synthetic markers, then scan stdout, stderr, run logs,
SQL templates and the run directory for fixture passwords, complete connection
strings, legacy hard-coded passwords and credential SQL statements. Normal,
failure and retry paths are covered; NP_TLS_KEEP=0 makes the script clean up
its own servers. Tests never print credential values.

Run with:
    python3 -B -m unittest -v deploy/test_tls_fixture_logs.py
    python3 -B deploy/test_tls_fixture_logs.py
"""

import os
import re
import secrets
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import time
import unittest
import urllib.parse
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts" / "test-db-tls.sh"
MYSQL_BASE = Path(os.environ.get("NP_MYSQL_BASE", "/private/tmp/np-mysql"))
PG_BASE = Path(os.environ.get("NP_PG_BASE", "/private/tmp/np-pg"))

# Build the legacy hard-coded values from parts so this test file itself does
# not carry the retired literals.
LEGACY_FIXED_PASSWORDS = tuple(
    "np_" + role + "_test_pw" for role in ("tls", "admin", "runtime")
)
URL_WITH_USERINFO_RE = re.compile(
    r"(?:mysql|postgres(?:ql)?)://[^/\s@:]+:[^/\s@]+@"
)
SQL_CREDENTIAL_STATEMENT_RE = re.compile(r"(?:IDENTIFIED\s+BY|PASSWORD)\s+'")
GENERATED_PASSWORD_RE = re.compile(r"\b[0-9a-f]{48}\b")

ENV_OUT_TLS_VARIABLES = (
    "NP_TLS_MYSQL_GOOD_URL",
    "NP_TLS_MYSQL_BAD_CA_URL",
    "NP_TLS_MYSQL_BAD_HOST_URL",
    "NP_TLS_MYSQL_PLAIN_URL",
    "NP_TLS_POSTGRES_GOOD_URL",
    "NP_TLS_POSTGRES_BAD_CA_URL",
    "NP_TLS_POSTGRES_BAD_HOST_URL",
    "NP_TLS_POSTGRES_PLAIN_URL",
)
ENV_OUT_RUNTIME_VARIABLES = (
    "NP_RUNTIME_MYSQL_URL",
    "NP_RUNTIME_MYSQL_EMPTY_URL",
    "NP_RUNTIME_POSTGRES_URL",
    "NP_RUNTIME_POSTGRES_EMPTY_URL",
)
ENV_OUT_EXPECTED_VARIABLES = ENV_OUT_TLS_VARIABLES + ENV_OUT_RUNTIME_VARIABLES

_GO_CACHE = None


def _go_cache():
    global _GO_CACHE
    if _GO_CACHE is None:
        override = os.environ.get("NP_TLS_TEST_GOCACHE", "").strip()
        cache = override or "/tmp/nptls-gocache"
        os.makedirs(cache, exist_ok=True)
        _GO_CACHE = cache
    return _GO_CACHE


def _fixture_available():
    if not (shutil.which("go") and shutil.which("openssl")):
        return False
    required = [
        MYSQL_BASE / "bin" / "mysqld",
        MYSQL_BASE / "bin" / "mysql",
        MYSQL_BASE / "bin" / "mysqladmin",
        PG_BASE / "bin" / "pg_ctl",
        PG_BASE / "bin" / "initdb",
        PG_BASE / "bin" / "psql",
        PG_BASE / "bin" / "pg_isready",
    ]
    return all(os.access(path, os.X_OK) for path in required)


def _clean_env():
    env = {}
    for key, value in os.environ.items():
        if key.startswith(("NP_TLS_", "NP_RUNTIME_", "NP_REQUIRE_")):
            continue
        if key in (
            "NP_DB_TLS_LOG_DIR",
            "NP_DB_ADMIN_MYSQL_URL",
            "NP_DB_ADMIN_POSTGRES_URL",
            "DATABASE_URL",
            "GOCACHE",
        ):
            continue
        env[key] = value
    cache = _go_cache()
    if cache:
        env["GOCACHE"] = cache
    return env


def _free_ports(start, count):
    ports = []
    port = start
    while len(ports) < count and port < start + 500:
        probe = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        try:
            probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            probe.bind(("127.0.0.1", port))
        except OSError:
            probe.close()
            port += 1
            continue
        probe.close()
        ports.append(port)
        port += 1
    if len(ports) < count:
        raise unittest.SkipTest(
            f"could not find {count} free loopback ports from {start}"
        )
    return ports


def _pick_ports(mysql_start, pg_start):
    mysql_ports = _free_ports(mysql_start, 3)
    pg_ports = _free_ports(pg_start, 3)
    return {
        "mysql_tls": mysql_ports[0],
        "mysql_plain": mysql_ports[1],
        "mysql_runtime": mysql_ports[2],
        "pg_tls": pg_ports[0],
        "pg_plain": pg_ports[1],
        "pg_runtime": pg_ports[2],
    }


def _marker():
    # 48 lowercase hex chars: matches the script's generated-credential shape
    # and its [A-Za-z0-9._-]{16,} override validation.
    return secrets.token_hex(24)


def _run_fixture(cli_args, log_root, env_out, ports, markers=None,
                 fail_stage=None, selftest=False):
    log_root.mkdir(parents=True, exist_ok=True)
    env = _clean_env()
    env["NP_DB_TLS_LOG_DIR"] = str(log_root)
    env["NP_TLS_KEEP"] = "0"
    env["NP_TLS_MYSQL_PORT"] = str(ports["mysql_tls"])
    env["NP_TLS_MYSQL_PLAIN_PORT"] = str(ports["mysql_plain"])
    env["NP_RUNTIME_MYSQL_PORT"] = str(ports["mysql_runtime"])
    env["NP_TLS_PG_PORT"] = str(ports["pg_tls"])
    env["NP_TLS_PG_PLAIN_PORT"] = str(ports["pg_plain"])
    env["NP_RUNTIME_POSTGRES_PORT"] = str(ports["pg_runtime"])
    if markers:
        env["NP_TLS_FIXTURE_TLS_PASSWORD"] = markers["tls"]
        env["NP_TLS_FIXTURE_ADMIN_PASSWORD"] = markers["admin"]
        env["NP_TLS_FIXTURE_RUNTIME_PASSWORD"] = markers["runtime"]
    if fail_stage:
        env["NP_TLS_TEST_FAIL_STAGE"] = fail_stage
    if selftest:
        env["NP_TLS_TEST_REDACTION_SELFTEST"] = "1"
    cmd = ["bash", str(SCRIPT)] + list(cli_args)
    if env_out is not None:
        cmd += ["--env-out", str(env_out)]
    return subprocess.run(
        cmd,
        cwd=str(ROOT),
        env=env,
        capture_output=True,
        text=True,
        timeout=300,
    )


def _find_single_run_dir(log_root):
    run_dirs = sorted(
        path
        for path in log_root.iterdir()
        if path.is_dir() and path.name.startswith("tls-")
    )
    if len(run_dirs) != 1:
        raise AssertionError(
            f"expected exactly one run directory under the test log root, found {len(run_dirs)}"
        )
    return run_dirs[0]


def _collect_text_files(root, exclude_paths=()):
    root = Path(root)
    excluded = {Path(p).resolve() for p in exclude_paths}
    files = {}
    skipped = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(name for name in dirnames if name != "data")
        for name in sorted(filenames):
            path = Path(dirpath) / name
            rel = str(path.relative_to(root))
            if path.is_symlink() or not path.is_file():
                skipped.append({"path": rel, "reason": "not a regular file"})
                continue
            if path.resolve() in excluded:
                skipped.append({"path": rel, "reason": "excluded secret handoff"})
                continue
            try:
                data = path.read_bytes()
            except OSError:
                skipped.append({"path": rel, "reason": "unreadable"})
                continue
            if b"\x00" in data[:8192]:
                skipped.append({"path": rel, "reason": "binary"})
                continue
            kind = "sql_template" if path.suffix == ".sql" else "log"
            files[rel] = (kind, data.decode("utf-8", errors="replace"))
    return files, skipped


def scan_artifacts(extra_blobs=None, roots=(), secrets_pairs=(),
                   exclude_paths=(), detect_generated=False):
    """Scan text artifacts and return hit counts. Never returns/prints values."""
    blobs = {}
    skipped = []
    for label, text in (extra_blobs or {}).items():
        blobs[label] = ("log", text)
    for prefix, root in roots:
        files, file_skips = _collect_text_files(root, exclude_paths=exclude_paths)
        for rel, (kind, text) in files.items():
            label = f"{prefix}/{rel}" if prefix else rel
            blobs[label] = (kind, text)
        skipped.extend(
            {"path": f"{prefix}/{item['path']}" if prefix else item["path"],
             "reason": item["reason"]}
            for item in file_skips
        )

    counts = {}
    hits = []
    redacted = {}
    sql_stats = {
        "count": 0,
        "with_credential_statements": 0,
        "placeholder_only": True,
    }
    secret_entries = [(name, value) for name, value in secrets_pairs if value]

    def record(label, pattern_label, line_no):
        counts[pattern_label] = counts.get(pattern_label, 0) + 1
        if len(hits) < 50:
            hits.append({"file": label, "pattern": pattern_label, "line": line_no})

    for label, (kind, text) in blobs.items():
        redacted[label] = text.count("[REDACTED]")
        for name, secret in secret_entries:
            for pattern_label, needle in (
                ("raw fixture password", secret),
                ("URL-encoded fixture password", urllib.parse.quote(secret, safe="")),
            ):
                start = 0
                while True:
                    index = text.find(needle, start)
                    if index < 0:
                        break
                    record(
                        label,
                        f"{pattern_label} ({name})",
                        text.count("\n", 0, index) + 1,
                    )
                    start = index + len(needle)
        for match in URL_WITH_USERINFO_RE.finditer(text):
            record(
                label,
                "complete connection string (URL userinfo)",
                text.count("\n", 0, match.start()) + 1,
            )
        if detect_generated:
            for match in GENERATED_PASSWORD_RE.finditer(text):
                record(
                    label,
                    "generated credential form (48 hex)",
                    text.count("\n", 0, match.start()) + 1,
                )
        for legacy in LEGACY_FIXED_PASSWORDS:
            start = 0
            while True:
                index = text.find(legacy, start)
                if index < 0:
                    break
                record(
                    label,
                    "legacy fixed fixture password",
                    text.count("\n", 0, index) + 1,
                )
                start = index + len(legacy)
        if kind == "sql_template":
            sql_stats["count"] += 1
            cred_lines = [
                line
                for line in text.splitlines()
                if SQL_CREDENTIAL_STATEMENT_RE.search(line)
            ]
            if cred_lines:
                sql_stats["with_credential_statements"] += 1
                for line in cred_lines:
                    if "__NP_" not in line:
                        sql_stats["placeholder_only"] = False
                        record(label, "credential statement without placeholder", 0)
        else:
            for match in SQL_CREDENTIAL_STATEMENT_RE.finditer(text):
                record(
                    label,
                    "SQL credential statement in non-template output",
                    text.count("\n", 0, match.start()) + 1,
                )

    return {
        "artifacts_scanned": len(blobs),
        "artifact_paths": sorted(blobs),
        "skipped": skipped,
        "total_hits": len(hits),
        "counts": counts,
        "hits": hits,
        "secrets_checked": len(secret_entries),
        "redacted_marker_counts": {k: v for k, v in redacted.items() if v},
        "sql_templates": sql_stats,
    }


def _safe_display(text, limit=3000):
    """Last-resort diagnostic that masks password shapes before display."""
    cleaned = URL_WITH_USERINFO_RE.sub(
        lambda match: match.group(0).split("://")[0] + "://[REDACTED]@", text
    )
    for legacy in LEGACY_FIXED_PASSWORDS:
        cleaned = cleaned.replace(legacy, "[REDACTED-LEGACY]")
    cleaned = re.sub(r"[0-9a-f]{16,}", "[REDACTED-HEX]", cleaned)
    return cleaned[-limit:]


def _assert_contains(testcase, haystack, needle, message=None):
    """Assert membership without ever echoing the (possibly secret) haystack."""
    testcase.assertTrue(needle in haystack, message or "expected text is missing")


def _assert_omits(testcase, haystack, needle, message=None):
    testcase.assertFalse(needle in haystack, message or "unexpected text is present")


def _secrets_from_env_out(env_file):
    text = env_file.read_text()
    pairs = []
    for variable, role in (
        ("NP_TLS_MYSQL_GOOD_URL", "tls"),
        ("NP_RUNTIME_MYSQL_URL", "runtime"),
    ):
        match = re.search(
            rf"^export {variable}=(.*)$", text, flags=re.MULTILINE
        )
        if not match:
            raise AssertionError(f"env-out is missing {variable}")
        value = match.group(1)
        password = re.search(r"://[^:/@]+:([^@]+)@", value)
        if not password:
            raise AssertionError(f"env-out {variable} has no URL password")
        secret = password.group(1)
        if not re.fullmatch(r"[0-9a-f]{48}", secret):
            raise AssertionError(
                f"env-out {variable} password is not a generated 48-hex value"
            )
        pairs.append((role, secret))
    return pairs


def _assert_env_out(testcase, env_file, expected_markers=()):
    testcase.assertTrue(env_file.is_file(), "env-out file was not written")
    mode = stat.S_IMODE(env_file.stat().st_mode)
    testcase.assertEqual(mode, 0o600, f"env-out mode must be 0600, got {oct(mode)}")
    text = env_file.read_text()
    _assert_contains(
        testcase,
        text,
        "export NP_REQUIRE_TLS_INTEGRATION=1",
        "env-out is missing NP_REQUIRE_TLS_INTEGRATION=1",
    )
    for variable in ENV_OUT_EXPECTED_VARIABLES:
        testcase.assertTrue(
            re.search(rf"(?m)^export {variable}=", text) is not None,
            f"env-out is missing {variable}",
        )
    for marker in expected_markers:
        testcase.assertTrue(
            marker in text, "env-out must carry the fixture credentials"
        )
    for legacy in LEGACY_FIXED_PASSWORDS:
        testcase.assertFalse(
            legacy in text, "env-out must not contain legacy fixed passwords"
        )
    return text


def _assert_ports_closed(ports, timeout=5.0):
    deadline = time.time() + timeout
    pending = list(ports.values())
    while pending and time.time() < deadline:
        still_open = []
        for port in pending:
            sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            sock.settimeout(0.3)
            try:
                if sock.connect_ex(("127.0.0.1", port)) == 0:
                    still_open.append(port)
            finally:
                sock.close()
        pending = still_open
        if pending:
            time.sleep(0.1)
    return pending


class StaticHygieneTest(unittest.TestCase):
    """Checks that need no database servers."""

    def test_script_has_no_fixed_passwords_or_sql_dumps(self):
        text = SCRIPT.read_text()
        for role in ("tls", "admin", "runtime"):
            legacy = "np_" + role + "_test_pw"
            self.assertNotIn(
                legacy,
                text,
                f"legacy fixed fixture password for {role} must not remain in the script",
            )
        self.assertNotIn('cat "$sqlfile"', text)
        self.assertNotIn('cat "$dir/setup', text)
        self.assertNotIn('--db "$', text, "admin DSNs must not be passed in argv")
        self.assertNotIn("set -x", text)
        for token in (
            "redact_stream",
            "umask 077",
            "openssl rand -hex 24",
            "chmod 600",
            "__NP_TLS_PASSWORD__",
            "__NP_ADMIN_PASSWORD__",
            "__NP_RUNTIME_PASSWORD__",
        ):
            self.assertIn(token, text)

    def test_help_documents_redaction_and_omits_legacy_passwords(self):
        proc = subprocess.run(
            ["bash", str(SCRIPT), "--help"],
            cwd=str(ROOT),
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 0, _safe_display(proc.stderr))
        self.assertIn("redact", proc.stdout.lower())
        self.assertIn("openssl rand -hex 24", proc.stdout)
        for role in ("tls", "admin", "runtime"):
            self.assertNotIn("np_" + role + "_test_pw", proc.stdout)

    def test_script_passes_bash_syntax_check(self):
        proc = subprocess.run(
            ["bash", "-n", str(SCRIPT)],
            cwd=str(ROOT),
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 0, _safe_display(proc.stderr))

    @unittest.skipUnless(
        shutil.which("go") and shutil.which("openssl"),
        "go/openssl are required to reach the credential validation step",
    )
    def test_invalid_synthetic_override_is_rejected_without_echoing_value(self):
        invalid = "Short_" + secrets.token_hex(3)
        with tempfile.TemporaryDirectory(prefix="nptls-invalid-") as tmp:
            env = _clean_env()
            env["NP_DB_TLS_LOG_DIR"] = str(Path(tmp) / "logs")
            env["NP_TLS_FIXTURE_TLS_PASSWORD"] = invalid
            proc = subprocess.run(
                ["bash", str(SCRIPT)],
                cwd=str(ROOT),
                env=env,
                capture_output=True,
                text=True,
                timeout=30,
            )
            combined = proc.stdout + proc.stderr
            self.assertEqual(proc.returncode, 2)
            self.assertIn("NP_TLS_FIXTURE_TLS_PASSWORD", combined)
            self.assertNotIn(invalid, combined)


@unittest.skipUnless(
    _fixture_available(),
    "local MySQL 8.4 / PostgreSQL 17 bases are required for TLS fixture tests",
)
class TlsFixtureLogHygieneTest(unittest.TestCase):
    """End-to-end fixture runs with real local MySQL/PostgreSQL instances."""

    def test_normal_run_generates_credentials_and_redacts_all_artifacts(self):
        # Short /tmp root: the fixture's MySQL Unix socket must stay under the
        # platform's ~103-byte socket path limit.
        with tempfile.TemporaryDirectory(prefix="nptls-normal-", dir="/tmp") as tmp:
            base = Path(tmp)
            root = base / "run"
            env_out = base / "tls.env"
            ports = _pick_ports(33901, 55901)
            proc = _run_fixture(
                ["--runtime"],
                root,
                env_out,
                ports,
                selftest=True,
            )
            self.assertEqual(
                proc.returncode,
                0,
                f"fixture failed; safe tail:\n{_safe_display(proc.stdout + proc.stderr)}",
            )
            run_dir = _find_single_run_dir(root)
            env_text = _assert_env_out(self, env_out)
            secrets_pairs = _secrets_from_env_out(env_out)
            self.assertEqual(len({value for _, value in secrets_pairs}), 2)
            report = scan_artifacts(
                extra_blobs={"stdout": proc.stdout, "stderr": proc.stderr},
                roots=[("run", run_dir)],
                secrets_pairs=secrets_pairs,
                detect_generated=True,
            )
            self.assertEqual(
                report["total_hits"],
                0,
                "credential/SQL leakage: "
                + repr(report["hits"][:10]),
            )
            allowed_skips = {
                "run/np": "binary",
                "run/run.pipe": "not a regular file",
            }
            unexpected_skips = [
                entry
                for entry in report["skipped"]
                if allowed_skips.get(entry["path"]) != entry["reason"]
            ]
            self.assertEqual(
                unexpected_skips,
                [],
                f"unexpected unscanned artifacts: {unexpected_skips}",
            )
            self.assertGreaterEqual(report["sql_templates"]["count"], 9)
            self.assertEqual(
                report["sql_templates"]["with_credential_statements"], 6
            )
            self.assertTrue(report["sql_templates"]["placeholder_only"])
            run_log = (run_dir / "run.log").read_text()
            selftest_log = (run_dir / "redaction-selftest.log").read_text()
            expected_probe_lines = (
                "[selftest] raw stdout password=[REDACTED]",
                "[selftest] raw stdout url=mysql://[REDACTED]@127.0.0.1:",
                "[selftest] raw stderr url=postgres://[REDACTED]@127.0.0.1:",
                "[selftest] log-file password=[REDACTED]",
                "[selftest] log-file url=mysql://[REDACTED]@127.0.0.1:",
            )
            for line in expected_probe_lines:
                _assert_contains(
                    self, run_log, line, f"missing redacted selftest probe: {line}"
                )
            _assert_contains(
                self,
                selftest_log,
                "[selftest] log-file password=[REDACTED]",
                "selftest log missing redacted password probe",
            )
            _assert_contains(
                self,
                selftest_log,
                "[selftest] log-file url=mysql://[REDACTED]@127.0.0.1:",
                "selftest log missing redacted URL probe",
            )
            self.assertGreaterEqual(run_log.count("[REDACTED]"), 5)
            self.assertGreaterEqual(selftest_log.count("[REDACTED]"), 2)
            mode = stat.S_IMODE((run_dir / "run.log").stat().st_mode)
            self.assertEqual(mode, 0o600, f"run.log mode must be 0600, got {oct(mode)}")
            _assert_contains(
                self, proc.stdout, "--- PASS: TestTLSVerificationIntegration"
            )
            _assert_contains(self, proc.stdout, "--- PASS: TestRuntimeLeastPrivilege")
            _assert_contains(self, proc.stdout, "PASS: TLS integration tests passed")
            _assert_contains(
                self,
                proc.stdout,
                "PASS: runtime least-privilege integration tests passed",
            )
            _assert_contains(
                self,
                proc.stdout,
                "[cleanup] instances stopped",
                "NP_TLS_KEEP=0 must stop the fixture servers",
            )
            _assert_omits(self, proc.stdout, "[cleanup] NP_TLS_KEEP=1")
            self.assertEqual(
                _assert_ports_closed(ports),
                [],
                "fixture ports must be released after NP_TLS_KEEP=0 cleanup",
            )
            self.assertGreater(len(env_text), 0)
            print(
                "[tls-fixture-test] normal: artifacts="
                f"{report['artifacts_scanned']} hits={report['total_hits']} "
                f"templates={report['sql_templates']['count']} "
                f"redacted_markers={sum(report['redacted_marker_counts'].values())}"
            )

    def test_failure_and_retry_paths_redact_and_release_resources(self):
        with tempfile.TemporaryDirectory(prefix="nptls-retry-", dir="/tmp") as tmp:
            base = Path(tmp)
            ports = _pick_ports(33931, 55931)
            summaries = []

            # 1) failure while applying account setup SQL (MySQL).
            markers1 = {"tls": _marker(), "admin": _marker(), "runtime": _marker()}
            root1 = base / "fail-mysql-setup"
            env_out1 = base / "fail1.env"
            proc1 = _run_fixture(
                ["--runtime"],
                root1,
                env_out1,
                ports,
                markers=markers1,
                fail_stage="mysql-setup",
            )
            self.assertEqual(
                proc1.returncode,
                1,
                f"injected setup failure should exit 1; safe tail:\n{_safe_display(proc1.stdout + proc1.stderr)}",
            )
            self.assertFalse(env_out1.exists(), "env-out must not exist after a failed run")
            run1 = _find_single_run_dir(root1)
            report1 = scan_artifacts(
                extra_blobs={"stdout": proc1.stdout, "stderr": proc1.stderr},
                roots=[("run", run1)],
                secrets_pairs=[(role, markers1[role]) for role in ("tls", "admin", "runtime")],
            )
            self.assertEqual(report1["total_hits"], 0, f"failure-path leakage: {report1['hits'][:10]}")
            setup_log1 = (run1 / "mysql-tls" / "setup.log").read_text()
            _assert_contains(self, setup_log1, "simulated setup failure")
            _assert_contains(self, setup_log1, "mysql://[REDACTED]@127.0.0.1:")
            _assert_contains(self, setup_log1, "MYSQL_PWD=[REDACTED]")
            _assert_contains(self, proc1.stdout, "[REDACTED]")
            _assert_contains(
                self, proc1.stdout, "ERROR: [mysql-tls] setup SQL failed"
            )
            _assert_contains(self, proc1.stdout, "[cleanup] instances stopped")
            self.assertEqual(_assert_ports_closed(ports), [], "failed run must release its ports")
            summaries.append(
                f"mysql-setup failure: artifacts={report1['artifacts_scanned']} hits={report1['total_hits']}"
            )

            # 2) failure while applying runtime migrations (MySQL).
            markers2 = {"tls": _marker(), "admin": _marker(), "runtime": _marker()}
            root2 = base / "fail-migrate"
            env_out2 = base / "fail2.env"
            proc2 = _run_fixture(
                ["--runtime"],
                root2,
                env_out2,
                ports,
                markers=markers2,
                fail_stage="migrate-mysql",
            )
            self.assertEqual(
                proc2.returncode,
                1,
                f"injected migration failure should exit 1; safe tail:\n{_safe_display(proc2.stdout + proc2.stderr)}",
            )
            self.assertFalse(env_out2.exists(), "env-out must not exist after migration failure")
            run2 = _find_single_run_dir(root2)
            report2 = scan_artifacts(
                extra_blobs={"stdout": proc2.stdout, "stderr": proc2.stderr},
                roots=[("run", run2)],
                secrets_pairs=[(role, markers2[role]) for role in ("tls", "admin", "runtime")],
            )
            self.assertEqual(report2["total_hits"], 0, f"migration-failure leakage: {report2['hits'][:10]}")
            migrate_log2 = (run2 / "migrate-mysql.log").read_text()
            _assert_contains(self, migrate_log2, "simulated migration failure")
            _assert_contains(self, migrate_log2, "mysql://[REDACTED]@127.0.0.1:")
            _assert_contains(self, migrate_log2, "password=[REDACTED]")
            _assert_contains(
                self,
                proc2.stdout,
                "ERROR: np migrate --apply failed for MySQL runtime database",
            )
            _assert_contains(self, proc2.stdout, "[cleanup] instances stopped")
            self.assertEqual(_assert_ports_closed(ports), [], "failed migration run must release its ports")
            summaries.append(
                f"migrate failure: artifacts={report2['artifacts_scanned']} hits={report2['total_hits']}"
            )

            # 3) retry on the same ports with fresh markers must succeed and stay clean.
            markers3 = {"tls": _marker(), "admin": _marker(), "runtime": _marker()}
            root3 = base / "retry-success"
            env_out3 = base / "retry.env"
            proc3 = _run_fixture(
                ["--runtime"],
                root3,
                env_out3,
                ports,
                markers=markers3,
            )
            self.assertEqual(
                proc3.returncode,
                0,
                f"retry after failures should succeed; safe tail:\n{_safe_display(proc3.stdout + proc3.stderr)}",
            )
            run3 = _find_single_run_dir(root3)
            # Only the TLS and runtime roles are handed off in env-out URLs; the
            # admin credential is used solely inside the fixture migrations.
            env_text3 = _assert_env_out(
                self,
                env_out3,
                expected_markers=(markers3["tls"], markers3["runtime"]),
            )
            all_markers = [markers1, markers2, markers3]
            report3 = scan_artifacts(
                extra_blobs={"stdout": proc3.stdout, "stderr": proc3.stderr},
                roots=[("run", run3)],
                secrets_pairs=[
                    (f"run{index}:{role}", markers[role])
                    for index, markers in enumerate(all_markers, start=1)
                    for role in ("tls", "admin", "runtime")
                ],
                detect_generated=True,
            )
            self.assertEqual(report3["total_hits"], 0, f"retry-path leakage: {report3['hits'][:10]}")
            self.assertFalse(
                markers3["admin"] in env_text3,
                "env-out must not hand off the internal admin credential",
            )
            for role in ("tls", "runtime"):
                self.assertTrue(markers3[role] in env_text3, "retry env-out missing its marker")
                self.assertFalse(markers1[role] in env_text3, "retry env-out kept run-1 marker")
                self.assertFalse(markers2[role] in env_text3, "retry env-out kept run-2 marker")
            _assert_contains(
                self, proc3.stdout, "--- PASS: TestTLSVerificationIntegration"
            )
            _assert_contains(self, proc3.stdout, "--- PASS: TestRuntimeLeastPrivilege")
            _assert_contains(self, proc3.stdout, "[cleanup] instances stopped")
            self.assertEqual(_assert_ports_closed(ports), [], "retry run must release its ports")
            summaries.append(
                f"retry success: artifacts={report3['artifacts_scanned']} hits={report3['total_hits']}"
            )
            print("[tls-fixture-test] " + "; ".join(summaries))


if __name__ == "__main__":
    unittest.main(verbosity=2)
