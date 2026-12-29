"""Directory and volume drills with synthetic SQLite data and a simulated Docker CLI."""
import io
import os
from pathlib import Path
import sqlite3
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

import restore_directory as restore


DEPLOY = Path(__file__).resolve().parent
MIGRATIONS = DEPLOY.parent / "apps/api-go/internal/db/migrations"


def seed(directory, marker):
    directory.mkdir()
    db = sqlite3.connect(directory / "nectarpush.db")
    try:
        # Use the same ordered SQL files that the standalone Go image embeds.
        # The nodeinterop tests compare these files byte-for-byte with Prisma.
        migrations = sorted(MIGRATIONS.glob("*.sql"))
        if not migrations:
            raise FileNotFoundError(f"No embedded migrations in {MIGRATIONS}")
        for migration in migrations:
            db.executescript(migration.read_text(encoding="utf-8"))
        db.execute("CREATE TABLE _prisma_migrations(id TEXT)")
        db.execute("INSERT INTO User(username, displayName) VALUES (?, ?)", (marker, marker))
        db.commit()
    finally:
        db.close()


def marker(directory):
    db = sqlite3.connect((directory / "nectarpush.db").as_uri() + "?mode=ro", uri=True)
    try:
        return db.execute("SELECT username FROM User").fetchone()[0]
    finally:
        db.close()


class RestoreDrill(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.original = self.root / "original"
        self.target = self.root / "target"
        self.out = self.root / "archives"
        seed(self.original, "new")
        seed(self.target, "old")
        self.state = self.root / "state"
        self.state.write_text("true")
        docker = self.root / "docker"
        docker.write_text(r"""#!/usr/bin/env bash
set -eu
echo "$1" >> "$DRILL/calls"
case "$1" in
  image) [[ "$2" = inspect ]] ;;
  volume)
    case "$2" in
      create)
        [[ "$3" = --label ]]
        if mkdir "$DRILL/$5" 2>/dev/null; then
          echo "${4#nectarpush.restore=}" > "$DRILL/$5.label"
        fi
        echo "$5" ;;
      inspect)
        [[ "$3" = --format ]]
        if [[ -f "$DRILL/$5.label" ]]; then cat "$DRILL/$5.label"; else echo old; fi ;;
      *) exit 2 ;;
    esac ;;
  run)
    [[ "$2 $3 $4 $5" = "--rm --entrypoint sh --mount" ]]
    [[ "$6" = type=bind,source=*,target=/restore,readonly && "$7" = --mount ]]
    [[ "$8" = type=volume,source=*,target=/data,volume-nocopy && "${10}" = -ec ]]
    src=${6#type=bind,source=}
    dst=${8#type=volume,source=}
    src=${src%%,*}
    dst=$DRILL/${dst%%,*}
    [[ "$src" = */np-volume-* && "$dst" = "$DRILL/candidate" ]]
    if [[ -f "$DRILL/race" ]]; then echo keep > "$dst/.busy"; fi
    if [[ -f "$DRILL/fail-copy" ]]; then exit 1; fi
    # Run the actual copy and compare commands against isolated fixture paths.
    script=${11//\/restore/$src}
    script=${script//\/data/$dst}
    sh -ec "$script" "${12}" "${13}" ;;
  inspect)
    if [[ "$3" == *Running* ]]; then cat "$DRILL/state"
    elif [[ -f "$DRILL/fail-health" ]]; then mv "$DRILL/fail-health" "$DRILL/failed"; echo unhealthy
    else echo healthy; fi ;;
  stop) echo false > "$DRILL/state" ;;
  start)
    if [[ -f "$DRILL/fail-start" ]]; then mv "$DRILL/fail-start" "$DRILL/failed"; exit 1; fi
    echo true > "$DRILL/state" ;;
  *) exit 2 ;;
esac
""")
        docker.chmod(0o700)
        self.run_cli("backup", "-d", self.original, "-o", self.out)
        self.archive, = self.out.glob("*.tar.gz")

    def run_cli(self, script, *args, ok=True):
        env = dict(os.environ, PATH=str(self.root) + os.pathsep + os.environ["PATH"],
                   DRILL=str(self.root), NP_CONTAINER="", NP_IMAGE="fixture", NP_VOLUME="")
        result = subprocess.run(["bash", DEPLOY / (script + ".sh"), *args], env=env,
                                text=True, capture_output=True, timeout=15)
        self.assertEqual(result.returncode == 0, ok, result.stderr + result.stdout)
        return result

    def test_empty_and_nonempty(self):
        empty = self.root / "empty"
        empty.mkdir()
        self.run_cli("restore", self.archive, "-d", empty)
        self.assertEqual(marker(empty), "new")
        self.run_cli("restore", self.archive, "-d", self.target, ok=False)
        self.assertEqual(marker(self.target), "old")
        self.run_cli("restore", self.archive, "-d", self.target, "--force", "-c", "test")
        self.assertEqual(marker(self.target), "new")
        previous, = self.root.glob(".np-restore-*/previous/nectarpush.db")
        self.assertEqual(marker(previous.parent), "old")

    def test_rejects_malformed_archives_before_stopping(self):
        corrupt = self.root / "broken.tar.gz"
        corrupt.write_bytes(self.archive.read_bytes()[:-12])
        self.run_cli("restore", corrupt, "-d", self.target, "--force", "-c", "test", ok=False)
        for index, name in enumerate(["../escape", "nectarpush.db", "link"]):
            invalid = self.root / ("invalid-%d.tar.gz" % index)
            with tarfile.open(invalid, "w:gz") as tar:
                entry = tarfile.TarInfo(name)
                if name == "link":
                    entry.type, entry.linkname = tarfile.SYMTYPE, "../target"
                else:
                    entry.size = 3
                tar.addfile(entry, io.BytesIO(b"bad"))
            self.run_cli("restore", invalid, "-d", self.target, "--force", "-c", "test", ok=False)
        self.assertEqual(marker(self.target), "old")
        self.assertFalse((self.root / "calls").exists())

    def test_low_space_and_protected_path(self):
        with patch.object(restore.shutil, "disk_usage") as disk:
            disk.return_value.free = 0
            with self.assertRaisesRegex(ValueError, "空间不足"):
                restore.unpack(self.archive, self.root)
        with self.assertRaises(ValueError):
            restore.inspect_target(Path("/"), self.archive, True)
        self.run_cli("backup", "-d", self.original, "-o", self.original, ok=False)
        self.assertEqual(marker(self.target), "old")

    def test_restore_rolls_back_failed_start_and_unhealthy_container(self):
        for fault in ["fail-start", "fail-health"]:
            (self.root / fault).touch()
            result = self.run_cli("restore", self.archive, "-d", self.target, "--force", "-c", "test", ok=False)
            self.assertIn("已回滚", result.stderr)
            self.assertEqual(marker(self.target), "old")
            self.assertEqual(self.state.read_text().strip(), "true")

    def test_stopped_container_stays_stopped(self):
        self.state.write_text("false")
        self.run_cli("backup", "-d", self.original, "-o", self.out, "-c", "test")
        self.run_cli("restore", self.archive, "-d", self.target, "--force", "-c", "test")
        self.assertEqual((self.root / "calls").read_text().splitlines(), ["inspect", "inspect"])

    def test_backup_reports_restart_failure(self):
        (self.root / "fail-start").touch()
        result = self.run_cli("backup", "-d", self.original, "-o", self.out, "-c", "test", ok=False)
        self.assertNotIn("容器已启动", result.stdout)
        self.assertIn("启动容器失败", result.stderr)

    def test_fresh_volume_only_and_no_container_switch(self):
        self.run_cli("restore", self.archive, "-v", "candidate")
        self.assertEqual(marker(self.root / "candidate"), "new")
        self.assertEqual(marker(self.target), "old")
        self.assertEqual((self.root / "calls").read_text().splitlines(),
                         ["image", "volume", "volume", "run"])
        self.run_cli("restore", self.archive, "-v", "candidate", ok=False)
        self.assertEqual((self.root / "calls").read_text().splitlines().count("run"), 1)

    def test_rejects_existing_volumes_even_when_empty(self):
        (self.root / "empty").mkdir()
        for name in ("empty", "target"):
            result = self.run_cli("restore", self.archive, "-v", name, ok=False)
            self.assertIn("拒绝复用", result.stderr)
        self.assertFalse(any((self.root / "empty").iterdir()))
        self.assertEqual(marker(self.target), "old")
        self.assertNotIn("run", (self.root / "calls").read_text())

    def test_volume_rejects_unsafe_arguments_and_bad_archive_before_docker(self):
        for args in [("--force",), ("-c", "test"), ("-d", self.target), ("-v", "other")]:
            self.run_cli("restore", self.archive, "-v", "target", *args, ok=False)
        for name in ("/tmp/dir", "target:/data", "target,readonly", "../target"):
            self.run_cli("restore", self.archive, "-v", name, ok=False)
        broken = self.root / "broken.tar.gz"
        broken.write_bytes(self.archive.read_bytes()[:-12])
        self.run_cli("restore", broken, "-v", "candidate", ok=False)
        self.assertFalse((self.root / "calls").exists())

    def test_volume_race_preserves_unexpected_file(self):
        (self.root / "race").touch()
        self.run_cli("restore", self.archive, "-v", "candidate", ok=False)
        self.assertEqual((self.root / "candidate" / ".busy").read_text(), "keep\n")
        self.assertFalse((self.root / "candidate" / "nectarpush.db").exists())

    def test_failed_volume_copy_leaves_original_untouched(self):
        (self.root / "fail-copy").touch()
        result = self.run_cli("restore", self.archive, "-v", "candidate", ok=False)
        self.assertNotIn("比对完成", result.stdout)
        self.assertTrue((self.root / "candidate").is_dir())
        self.assertEqual(marker(self.target), "old")
        self.assertEqual(self.state.read_text(), "true")

    def test_volume_mismatch_fails_verification(self):
        wrapper = self.root / "cp"
        wrapper.write_text('#!/bin/sh\n/bin/cp "$@" && echo bad > "$DRILL/candidate/extra"\n')
        wrapper.chmod(0o700)
        result = self.run_cli("restore", self.archive, "-v", "candidate", ok=False)
        self.assertNotIn("比对完成", result.stdout)
        self.assertTrue((self.root / "candidate" / "extra").is_file())


if __name__ == "__main__":
    unittest.main()
