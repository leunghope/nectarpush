package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/dbbackup"
)

func round2MigrateDataTarget(t *testing.T, ws *round2Workspace, name string) (string, string) {
	t.Helper()
	dir := filepath.Join(ws.Root, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir target dir: %v", err)
	}
	return dir, filepath.Join(dir, "target.db")
}

func round2AssertNoSpoolResidue(t *testing.T, label, tempDir string) {
	t.Helper()
	if leftovers := round2Glob(t, tempDir, "np-migrate-data-*"); len(leftovers) != 0 {
		t.Fatalf("%s: spool residue left in %s: %v", label, tempDir, leftovers)
	}
}

// TestRound2CLIMigrateDataSpoolPermissionsAndCleanup uses an in-process
// importBackupSpool seam to observe the real spool file while it is being
// imported: private 0700 directory, 0600 file, and complete removal afterwards.
func TestRound2CLIMigrateDataSpoolPermissionsAndCleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("spool is 0700 dir and 0600 file and is removed", func(t *testing.T) {
		fx := round2NewFixture(t, false)
		targetDir, target := round2MigrateDataTarget(t, fx.ws, "target-out")
		spoolBase := filepath.Join(fx.ws.Root, "spool-base")
		if err := os.MkdirAll(spoolBase, 0o700); err != nil {
			t.Fatalf("mkdir spool base: %v", err)
		}
		t.Setenv("TMPDIR", spoolBase)
		sourceBefore, sourceSizeBefore := round2FileDigest(t, fx.path)

		var observedPath string
		original := importBackupSpool
		t.Cleanup(func() { importBackupSpool = original })
		importBackupSpool = func(ctx context.Context, handle *sql.DB, engine db.Engine, reader io.Reader, opts dbbackup.Options) error {
			file, ok := reader.(*os.File)
			if !ok {
				t.Errorf("spool reader type=%T want *os.File", reader)
				return original(ctx, handle, engine, reader, opts)
			}
			observedPath = file.Name()
			info, err := file.Stat()
			if err != nil {
				t.Errorf("stat spool file: %v", err)
			} else {
				if perm := info.Mode().Perm(); perm != 0o600 {
					t.Errorf("spool file mode=%04o want=0600", perm)
				}
				if !info.Mode().IsRegular() {
					t.Errorf("spool file mode=%v want regular file", info.Mode())
				}
			}
			dir := filepath.Dir(observedPath)
			if base := filepath.Base(dir); !strings.HasPrefix(base, "np-migrate-data-") {
				t.Errorf("spool dir base=%q want np-migrate-data-*", base)
			}
			if base := filepath.Base(observedPath); base != "source.jsonl" {
				t.Errorf("spool file base=%q want source.jsonl", base)
			}
			dirInfo, err := os.Stat(dir)
			if err != nil {
				t.Errorf("stat spool dir: %v", err)
			} else if perm := dirInfo.Mode().Perm(); perm != 0o700 {
				t.Errorf("spool dir mode=%04o want=0700", perm)
			}
			return original(ctx, handle, engine, reader, opts)
		}
		code, stdout, stderr := round2CaptureProcessOutput(t, func() int {
			return runMigrateData([]string{"--from", fx.path, "--to", target})
		})
		importBackupSpool = original
		if code != exitOK || stdout != "data migration completed\n" || stderr != "" {
			t.Fatalf("spool run exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		if observedPath == "" {
			t.Fatal("importBackupSpool seam was not called")
		}
		if round2Exists(observedPath) {
			t.Fatalf("spool file %s was not removed after import", observedPath)
		}
		round2AssertNoSpoolResidue(t, "successful migrate-data", spoolBase)
		round2AssertDumpsEqual(t, "spool migrate target", fx.dump, round2DumpSQLitePath(t, ctx, target))
		round2RequireDirContents(t, "spool target dir", targetDir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "spool target dir", targetDir)
		sourceAfter, sourceSizeAfter := round2FileDigest(t, fx.path)
		if sourceAfter != sourceBefore || sourceSizeAfter != sourceSizeBefore {
			t.Fatalf("migrate-data modified source: before=%s/%d after=%s/%d", sourceBefore, sourceSizeBefore, sourceAfter, sourceSizeAfter)
		}
		t.Logf("migrate-data spool: file=%s mode=0600 dirMode=0700 removed=true", filepath.Base(observedPath))
	})

	t.Run("spool is removed after export failure", func(t *testing.T) {
		ws := round2NewWorkspace(t)
		source := filepath.Join(ws.Root, "empty-source.db")
		handle := round2OpenWriteSQLite(t, ctx, source)
		if err := handle.Close(); err != nil {
			t.Fatalf("close empty source: %v", err)
		}
		sourceBefore, sourceSizeBefore := round2FileDigest(t, source)
		targetDir, target := round2MigrateDataTarget(t, ws, "target-out")
		spoolBase := filepath.Join(ws.Root, "spool-base")
		if err := os.MkdirAll(spoolBase, 0o700); err != nil {
			t.Fatalf("mkdir spool base: %v", err)
		}
		t.Setenv("TMPDIR", spoolBase)
		code, stdout, stderr := round2CaptureProcessOutput(t, func() int {
			return runMigrateData([]string{"--from", source, "--to", target})
		})
		if code != exitFailure || stdout != "" || !strings.HasPrefix(stderr, "migrate-data: source export failed: ") {
			t.Fatalf("export failure exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		round2AssertNoSpoolResidue(t, "failed export", spoolBase)
		if round2Exists(target) {
			t.Fatalf("failed export created target %s", target)
		}
		round2RequireDirContents(t, "failed export target dir", targetDir)
		sourceAfter, sourceSizeAfter := round2FileDigest(t, source)
		if sourceAfter != sourceBefore || sourceSizeAfter != sourceSizeBefore {
			t.Fatalf("failed export modified source: before=%s/%d after=%s/%d", sourceBefore, sourceSizeBefore, sourceAfter, sourceSizeAfter)
		}
	})
}

// TestRound2CLIMigrateDataPreflightAndSameSource verifies R-03.2: source and
// target preflight failures terminate before any target change or creation, and
// same-database detection covers relative/file URLs, symlinks and hardlinks.
func TestRound2CLIMigrateDataPreflightAndSameSource(t *testing.T) {
	ctx := context.Background()

	t.Run("missing source creates nothing", func(t *testing.T) {
		ws := round2NewWorkspace(t)
		sourceParent := filepath.Join(ws.Root, "missing-source-parent")
		source := filepath.Join(sourceParent, "source.db")
		targetParent := filepath.Join(ws.Root, "missing-target-parent")
		target := filepath.Join(targetParent, "target.db")
		res := round2RunCLI(t, ws, nil, "migrate-data", "--from", source, "--to", target)
		round2RequireCLI(t, "missing source", res, exitConfig, "")
		if res.Stderr != "migrate-data: source SQLite database file does not exist; refusing to run\n" {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		for _, path := range []string{sourceParent, source, targetParent, target} {
			if round2Exists(path) {
				t.Fatalf("missing-source migrate-data created %s", path)
			}
		}
		round2AssertNoSpoolResidue(t, "missing source", ws.Tmp)
	})

	t.Run("source is a directory", func(t *testing.T) {
		ws := round2NewWorkspace(t)
		sourceDir := filepath.Join(ws.Root, "source-dir")
		if err := os.MkdirAll(sourceDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		target := filepath.Join(ws.Root, "target.db")
		res := round2RunCLI(t, ws, nil, "migrate-data", "--from", sourceDir, "--to", target)
		round2RequireCLI(t, "source directory", res, exitConfig, "")
		if res.Stderr != "migrate-data: source SQLite database path is not a regular file\n" {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		if round2Exists(target) {
			t.Fatalf("source directory case created target %s", target)
		}
		round2AssertNoSpoolResidue(t, "source directory", ws.Tmp)
	})

	t.Run("garbage source is safe and does not leak marker", func(t *testing.T) {
		ws := round2NewWorkspace(t)
		source := filepath.Join(ws.Root, "garbage-source.db")
		marker := round2RandomMarker("SRCMARK")
		round2WriteRaw(t, source, []byte("this is not a sqlite database "+marker+"\n"))
		before, beforeSize := round2FileDigest(t, source)
		targetDir, target := round2MigrateDataTarget(t, ws, "target-out")
		res := round2RunCLI(t, ws, nil, "migrate-data", "--from", source, "--to", target)
		round2RequireCLI(t, "garbage source", res, exitFailure, "")
		if !strings.HasPrefix(res.Stderr, "migrate-data: ") {
			t.Fatalf("garbage source stderr=%q want migrate-data prefix", res.Stderr)
		}
		round2AssertNoSecrets(t, "garbage source", res.Stdout+res.Stderr, marker)
		after, afterSize := round2FileDigest(t, source)
		if after != before || afterSize != beforeSize {
			t.Fatalf("garbage source modified: before=%s/%d after=%s/%d", before, beforeSize, after, afterSize)
		}
		if round2Exists(target) {
			t.Fatalf("garbage source created target %s", target)
		}
		round2RequireDirContents(t, "garbage source target dir", targetDir)
		round2AssertNoSpoolResidue(t, "garbage source", ws.Tmp)
	})

	t.Run("empty source is rejected before target", func(t *testing.T) {
		ws := round2NewWorkspace(t)
		source := filepath.Join(ws.Root, "empty-source.db")
		handle := round2OpenWriteSQLite(t, ctx, source)
		if err := handle.Close(); err != nil {
			t.Fatalf("close empty source: %v", err)
		}
		before, beforeSize := round2FileDigest(t, source)
		targetDir, target := round2MigrateDataTarget(t, ws, "target-out")
		res := round2RunCLI(t, ws, nil, "migrate-data", "--from", source, "--to", target)
		round2RequireCLI(t, "empty source", res, exitFailure, "")
		if !strings.HasPrefix(res.Stderr, "migrate-data: source export failed: ") {
			t.Fatalf("empty source stderr=%q", res.Stderr)
		}
		after, afterSize := round2FileDigest(t, source)
		if after != before || afterSize != beforeSize {
			t.Fatalf("empty source modified: before=%s/%d after=%s/%d", before, beforeSize, after, afterSize)
		}
		if round2Exists(target) {
			t.Fatalf("empty source created target %s", target)
		}
		round2RequireDirContents(t, "empty source target dir", targetDir)
		round2AssertNoSpoolResidue(t, "empty source", ws.Tmp)
	})

	t.Run("source with wrong schema is rejected", func(t *testing.T) {
		ws := round2NewWorkspace(t)
		source := filepath.Join(ws.Root, "wrong-schema.db")
		handle, _, err := db.OpenDatabaseWithEngine(source)
		if err != nil {
			t.Fatalf("open wrong-schema source: %v", err)
		}
		if _, err := handle.ExecContext(ctx, `CREATE TABLE "Extra" ("id" INTEGER PRIMARY KEY)`); err != nil {
			t.Fatalf("create Extra table: %v", err)
		}
		if err := handle.Close(); err != nil {
			t.Fatalf("close wrong-schema source: %v", err)
		}
		before, beforeSize := round2FileDigest(t, source)
		targetDir, target := round2MigrateDataTarget(t, ws, "target-out")
		res := round2RunCLI(t, ws, nil, "migrate-data", "--from", source, "--to", target)
		round2RequireCLI(t, "wrong schema source", res, exitFailure, "")
		if !strings.HasPrefix(res.Stderr, "migrate-data: ") || !strings.Contains(res.Stderr, "source preflight") {
			t.Fatalf("wrong schema stderr=%q", res.Stderr)
		}
		after, afterSize := round2FileDigest(t, source)
		if after != before || afterSize != beforeSize {
			t.Fatalf("wrong schema source modified: before=%s/%d after=%s/%d", before, beforeSize, after, afterSize)
		}
		if round2Exists(target) {
			t.Fatalf("wrong schema source created target %s", target)
		}
		round2RequireDirContents(t, "wrong schema target dir", targetDir)
		round2AssertNoSpoolResidue(t, "wrong schema source", ws.Tmp)
	})

	t.Run("source violating backup contract is rejected before target", func(t *testing.T) {
		cases := []struct {
			name    string
			corrupt func(t *testing.T, source string)
		}{
			{
				name: "missing unique index",
				corrupt: func(t *testing.T, source string) {
					round2ExecSQL(t, ctx, source, `DROP INDEX "User_username_key"`)
				},
			},
			{
				name: "unexpected column",
				corrupt: func(t *testing.T, source string) {
					round2ExecSQL(t, ctx, source, `ALTER TABLE "User" ADD COLUMN "unexpected" TEXT`)
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fx := round2NewFixture(t, false)
				tc.corrupt(t, fx.path)
				before, beforeSize := round2FileDigest(t, fx.path)
				targetDir, target := round2MigrateDataTarget(t, fx.ws, "target-out")
				res := round2RunCLI(t, fx.ws, nil, "migrate-data", "--from", fx.path, "--to", target)
				round2RequireCLI(t, tc.name, res, exitFailure, "")
				if !strings.HasPrefix(res.Stderr, "migrate-data: source export failed: ") {
					t.Fatalf("%s stderr=%q", tc.name, res.Stderr)
				}
				after, afterSize := round2FileDigest(t, fx.path)
				if after != before || afterSize != beforeSize {
					t.Fatalf("%s modified source: before=%s/%d after=%s/%d", tc.name, before, beforeSize, after, afterSize)
				}
				if round2Exists(target) {
					t.Fatalf("%s created target %s", tc.name, target)
				}
				round2RequireDirContents(t, tc.name+" target dir", targetDir)
				round2AssertNoSpoolResidue(t, tc.name, fx.ws.Tmp)
			})
		}
	})

	t.Run("non-empty target without reset is refused", func(t *testing.T) {
		fx := round2NewFixture(t, true)
		targetDir, target := round2MigrateDataTarget(t, fx.ws, "target-existing")
		beforeDump := round2BuildSmallTargetWithMarker(t, ctx, target)
		sourceBefore, sourceSizeBefore := round2FileDigest(t, fx.path)
		targetBefore, targetSizeBefore := round2FileDigest(t, target)
		res := round2RunCLI(t, fx.ws, nil, "migrate-data", "--from", fx.path, "--to", target)
		round2RequireCLI(t, "non-empty target", res, exitConfig, "")
		if res.Stderr != "migrate-data: target is not empty; pass --reset to replace application data\n" {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		sourceAfter, sourceSizeAfter := round2FileDigest(t, fx.path)
		targetAfter, targetSizeAfter := round2FileDigest(t, target)
		if sourceAfter != sourceBefore || sourceSizeAfter != sourceSizeBefore {
			t.Fatalf("refused migrate-data modified source: before=%s/%d after=%s/%d", sourceBefore, sourceSizeBefore, sourceAfter, sourceSizeAfter)
		}
		if targetAfter != targetBefore || targetSizeAfter != targetSizeBefore {
			t.Fatalf("refused migrate-data modified target: before=%s/%d after=%s/%d", targetBefore, targetSizeBefore, targetAfter, targetSizeAfter)
		}
		round2AssertDumpsEqual(t, "refused target", beforeDump, round2DumpSQLitePath(t, ctx, target))
		round2RequireDirContents(t, "refused target dir", targetDir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "refused target dir", targetDir)
		round2AssertNoSpoolResidue(t, "non-empty target", fx.ws.Tmp)
	})

	t.Run("target is a directory", func(t *testing.T) {
		fx := round2NewFixture(t, false)
		targetDir := filepath.Join(fx.ws.Root, "target-is-dir")
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		sourceBefore, sourceSizeBefore := round2FileDigest(t, fx.path)
		res := round2RunCLI(t, fx.ws, nil, "migrate-data", "--from", fx.path, "--to", targetDir)
		round2RequireCLI(t, "directory target", res, exitConfig, "")
		// DatabaseIdentity rejects an existing directory target as invalid
		// configuration before any target open, so this is a safe exit-2
		// rejection rather than a later preflight/open error.
		if !strings.HasPrefix(res.Stderr, "migrate-data: target configuration: ") {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		sourceAfter, sourceSizeAfter := round2FileDigest(t, fx.path)
		if sourceAfter != sourceBefore || sourceSizeAfter != sourceSizeBefore {
			t.Fatalf("directory target modified source: before=%s/%d after=%s/%d", sourceBefore, sourceSizeBefore, sourceAfter, sourceSizeAfter)
		}
		round2RequireDirContents(t, "directory target", targetDir)
		round2AssertNoSpoolResidue(t, "directory target", fx.ws.Tmp)
	})

	t.Run("garbage target is safe and untouched", func(t *testing.T) {
		fx := round2NewFixture(t, false)
		targetDir, target := round2MigrateDataTarget(t, fx.ws, "target-garbage")
		marker := round2RandomMarker("TGTMARK")
		round2WriteRaw(t, target, []byte("not a sqlite database "+marker+"\n"))
		before, beforeSize := round2FileDigest(t, target)
		sourceBefore, sourceSizeBefore := round2FileDigest(t, fx.path)
		res := round2RunCLI(t, fx.ws, nil, "migrate-data", "--from", fx.path, "--to", target, "--reset")
		round2RequireCLI(t, "garbage target", res, exitFailure, "")
		if !strings.HasPrefix(res.Stderr, "migrate-data: ") {
			t.Fatalf("garbage target stderr=%q", res.Stderr)
		}
		round2AssertNoSecrets(t, "garbage target", res.Stdout+res.Stderr, marker)
		after, afterSize := round2FileDigest(t, target)
		if after != before || afterSize != beforeSize {
			t.Fatalf("garbage target modified: before=%s/%d after=%s/%d", before, beforeSize, after, afterSize)
		}
		sourceAfter, sourceSizeAfter := round2FileDigest(t, fx.path)
		if sourceAfter != sourceBefore || sourceSizeAfter != sourceSizeBefore {
			t.Fatalf("garbage target modified source: before=%s/%d after=%s/%d", sourceBefore, sourceSizeBefore, sourceAfter, sourceSizeAfter)
		}
		round2RequireDirContents(t, "garbage target dir", targetDir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "garbage target dir", targetDir)
		round2AssertNoSpoolResidue(t, "garbage target", fx.ws.Tmp)
	})

	t.Run("same database variants are refused without touching either side", func(t *testing.T) {
		type setupResult struct {
			source, target, realSource string
		}
		build := func(t *testing.T, name string) (*round2Workspace, setupResult) {
			t.Helper()
			ws := round2NewWorkspace(t)
			source := filepath.Join(ws.Root, name+"-source.db")
			round2BuildSmallFixture(t, ctx, source)
			return ws, setupResult{source: source, realSource: source}
		}
		cases := []struct {
			name  string
			setup func(t *testing.T) (*round2Workspace, setupResult)
		}{
			{
				name: "identical paths",
				setup: func(t *testing.T) (*round2Workspace, setupResult) {
					ws, s := build(t, "identical")
					s.target = s.source
					return ws, s
				},
			},
			{
				name: "relative and absolute paths",
				setup: func(t *testing.T) (*round2Workspace, setupResult) {
					ws, s := build(t, "relative")
					s.target = s.realSource
					s.source = filepath.Base(s.source)
					return ws, s
				},
			},
			{
				name: "file URL and plain path",
				setup: func(t *testing.T) (*round2Workspace, setupResult) {
					ws, s := build(t, "fileurl")
					s.target = s.realSource
					s.source = "file:" + s.source
					return ws, s
				},
			},
			{
				name: "symlink and plain path",
				setup: func(t *testing.T) (*round2Workspace, setupResult) {
					ws, s := build(t, "symlink")
					link := filepath.Join(ws.Root, "symlink-target.db")
					if err := os.Symlink(s.source, link); err != nil {
						t.Fatalf("create symlink: %v", err)
					}
					s.target = link
					return ws, s
				},
			},
			{
				name: "hardlink and plain path",
				setup: func(t *testing.T) (*round2Workspace, setupResult) {
					ws, s := build(t, "hardlink")
					link := filepath.Join(ws.Root, "hardlink-target.db")
					if err := os.Link(s.source, link); err != nil {
						t.Fatalf("create hardlink: %v", err)
					}
					s.target = link
					return ws, s
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ws, s := tc.setup(t)
				if s.target == "" {
					s.target = s.source
				}
				if s.realSource == "" {
					s.realSource = s.source
				}
				sourceBefore, sourceSizeBefore := round2FileDigest(t, s.realSource)
				targetBefore, targetSizeBefore := round2FileDigest(t, s.target)
				res := round2RunCLI(t, ws, nil, "migrate-data", "--from", s.source, "--to", s.target)
				round2RequireCLI(t, tc.name, res, exitConfig, "")
				if res.Stderr != "migrate-data: source and target refer to the same database; refusing to run\n" {
					t.Fatalf("unexpected stderr: %q", res.Stderr)
				}
				sourceAfter, sourceSizeAfter := round2FileDigest(t, s.realSource)
				targetAfter, targetSizeAfter := round2FileDigest(t, s.target)
				if sourceAfter != sourceBefore || sourceSizeAfter != sourceSizeBefore {
					t.Fatalf("refused same-source modified source: before=%s/%d after=%s/%d", sourceBefore, sourceSizeBefore, sourceAfter, sourceSizeAfter)
				}
				if targetAfter != targetBefore || targetSizeAfter != targetSizeBefore {
					t.Fatalf("refused same-source modified target: before=%s/%d after=%s/%d", targetBefore, targetSizeBefore, targetAfter, targetSizeAfter)
				}
				round2AssertNoSpoolResidue(t, tc.name, ws.Tmp)
			})
		}
	})

	t.Run("argument and configuration validation", func(t *testing.T) {
		ws := round2NewWorkspace(t)
		source := filepath.Join(ws.Root, "source.db")
		round2BuildSmallFixture(t, ctx, source)
		targetDir, target := round2MigrateDataTarget(t, ws, "target-out")
		marker := round2RandomMarker("MIGRATEARGS")

		cases := []struct {
			name      string
			args      []string
			wantCode  int
			wantExact string
			wantSub   string
		}{
			{"no flags", []string{"migrate-data"}, exitConfig, "migrate-data: --from and --to are required and must be non-empty\n", ""},
			{"missing to", []string{"migrate-data", "--from", source}, exitConfig, "migrate-data: --from and --to are required and must be non-empty\n", ""},
			{"whitespace to", []string{"migrate-data", "--from", source, "--to", "  \t "}, exitConfig, "migrate-data: --from and --to are required and must be non-empty\n", ""},
			{"whitespace from", []string{"migrate-data", "--from", " ", "--to", target}, exitConfig, "migrate-data: --from and --to are required and must be non-empty\n", ""},
			{"positional extra", []string{"migrate-data", "--from", source, "--to", target, "extra"}, exitConfig, "migrate-data: unexpected positional arguments\n", ""},
			{"bad source URL", []string{"migrate-data", "--from", "mysql://user:" + marker + "@%zz:3306/app", "--to", target}, exitConfig, "", "migrate-data: source configuration: "},
			{"bad target URL", []string{"migrate-data", "--from", source, "--to", "postgres://user:" + marker + "@%zz:5432/app"}, exitConfig, "", "migrate-data: target configuration: "},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := round2RunCLI(t, ws, nil, tc.args...)
				round2RequireCLI(t, tc.name, res, tc.wantCode, "")
				if tc.wantExact != "" && res.Stderr != tc.wantExact {
					t.Fatalf("%s stderr=%q want=%q", tc.name, res.Stderr, tc.wantExact)
				}
				if tc.wantSub != "" && !strings.Contains(res.Stderr, tc.wantSub) {
					t.Fatalf("%s stderr=%q want substring %q", tc.name, res.Stderr, tc.wantSub)
				}
				round2AssertNoSecrets(t, tc.name, res.Stdout+res.Stderr, marker)
				if round2Exists(target) {
					t.Fatalf("%s created target %s", tc.name, target)
				}
				round2RequireDirContents(t, tc.name+" target dir", targetDir)
				round2AssertNoSpoolResidue(t, tc.name, ws.Tmp)
			})
		}
	})
}

// TestRound2CLIMigrateDataSuccess verifies complete eight-table migration into
// a missing target, an existing empty migrated target, and a non-empty target
// with --reset (including cleanup of the safety snapshot on success).
func TestRound2CLIMigrateDataSuccess(t *testing.T) {
	ctx := context.Background()

	t.Run("missing target is created with complete source data", func(t *testing.T) {
		fx := round2NewFixture(t, true)
		targetDir, target := round2MigrateDataTarget(t, fx.ws, "target-new")
		sourceBefore, sourceSizeBefore := round2FileDigest(t, fx.path)
		res := round2RunCLI(t, fx.ws, nil, "migrate-data", "--from", fx.path, "--to", target)
		round2RequireCLI(t, "new target", res, exitOK, "data migration completed\n")
		if res.Stderr != "" {
			t.Fatalf("new target stderr=%q want empty", res.Stderr)
		}
		got := round2DumpSQLitePath(t, ctx, target)
		round2AssertDumpsEqual(t, "new target", fx.dump, got)
		if got.TotalRows != 931 {
			t.Fatalf("new target rows=%d want=931", got.TotalRows)
		}
		round2RequireDirContents(t, "new target dir", targetDir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "new target dir", targetDir)
		round2AssertNoSpoolResidue(t, "new target", fx.ws.Tmp)
		sourceAfter, sourceSizeAfter := round2FileDigest(t, fx.path)
		if sourceAfter != sourceBefore || sourceSizeAfter != sourceSizeBefore {
			t.Fatalf("migrate-data modified source: before=%s/%d after=%s/%d", sourceBefore, sourceSizeBefore, sourceAfter, sourceSizeAfter)
		}
		t.Logf("migrate-data success: source rows=%d target rows=%d tables=%v", fx.dump.TotalRows, got.TotalRows, got.Counts)
	})

	t.Run("existing empty migrated target imports without reset", func(t *testing.T) {
		fx := round2NewFixture(t, true)
		targetDir, target := round2MigrateDataTarget(t, fx.ws, "target-empty-migrated")
		handle := round2OpenWriteSQLite(t, ctx, target)
		if err := handle.Close(); err != nil {
			t.Fatalf("close empty target: %v", err)
		}
		res := round2RunCLI(t, fx.ws, nil, "migrate-data", "--from", fx.path, "--to", target)
		round2RequireCLI(t, "empty migrated target", res, exitOK, "data migration completed\n")
		if res.Stderr != "" {
			t.Fatalf("empty migrated target stderr=%q want empty", res.Stderr)
		}
		round2AssertDumpsEqual(t, "empty migrated target", fx.dump, round2DumpSQLitePath(t, ctx, target))
		round2RequireDirContents(t, "empty migrated target dir", targetDir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "empty migrated target dir", targetDir)
		round2AssertNoSpoolResidue(t, "empty migrated target", fx.ws.Tmp)
	})

	t.Run("non-empty target with reset replaces data and removes snapshot", func(t *testing.T) {
		fx := round2NewFixture(t, true)
		targetDir, target := round2MigrateDataTarget(t, fx.ws, "target-reset")
		beforeDump := round2BuildSmallTargetWithMarker(t, ctx, target)
		if beforeDump.Counts["Option"] != 1 {
			t.Fatalf("marker setup counts=%v", beforeDump.Counts)
		}
		sourceBefore, sourceSizeBefore := round2FileDigest(t, fx.path)
		res := round2RunCLI(t, fx.ws, nil, "migrate-data", "--from", fx.path, "--to", target, "--reset")
		round2RequireCLI(t, "reset target", res, exitOK, "data migration completed\n")
		if res.Stderr != "" {
			t.Fatalf("reset target stderr=%q want empty", res.Stderr)
		}
		got := round2DumpSQLitePath(t, ctx, target)
		round2AssertDumpsEqual(t, "reset target", fx.dump, got)
		if got.Counts["Option"] != fx.dump.Counts["Option"] {
			t.Fatalf("reset target Option count=%d want=%d (marker must be replaced)", got.Counts["Option"], fx.dump.Counts["Option"])
		}
		round2RequireDirContents(t, "reset target dir", targetDir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "reset target dir", targetDir)
		round2AssertNoSpoolResidue(t, "reset target", fx.ws.Tmp)
		sourceAfter, sourceSizeAfter := round2FileDigest(t, fx.path)
		if sourceAfter != sourceBefore || sourceSizeAfter != sourceSizeBefore {
			t.Fatalf("reset migrate-data modified source: before=%s/%d after=%s/%d", sourceBefore, sourceSizeBefore, sourceAfter, sourceSizeAfter)
		}
	})
}

// TestRound2CLIMigrateDataImportStatesAndSnapshotRecovery verifies R-03.5 for
// migrate-data: state/exit-code mapping, retained safety snapshot of the old
// target, preserved original data, and CLI snapshot recovery.
func TestRound2CLIMigrateDataImportStatesAndSnapshotRecovery(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		state    dbbackup.ImportState
		stage    string
		wantCode int
	}{
		{"not-committed", dbbackup.ImportNotCommitted, "test:insert", exitFailure},
		{"committed-incomplete", dbbackup.ImportCommittedIncomplete, "mysql_auto_increment:User", exitUncertain},
		{"commit-unknown", dbbackup.ImportCommitUnknown, "commit", exitUncertain},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := round2NewWorkspace(t)
			source := filepath.Join(ws.Root, "source-large.db")
			round2BuildLargeFixture(t, ctx, source)
			sourceBefore, sourceSizeBefore := round2FileDigest(t, source)
			targetDir, target := round2MigrateDataTarget(t, ws, "target")
			beforeDump := round2BuildSmallTargetWithMarker(t, ctx, target)
			targetBefore, targetSizeBefore := round2FileDigest(t, target)
			marker := round2RandomMarker("MDDRIVERERR")
			injected := &dbbackup.ImportError{
				State: tc.state,
				Stage: tc.stage,
				Err:   errors.New("injected driver failure " + marker),
			}
			spoolBase := filepath.Join(ws.Root, "spool-base")
			if err := os.MkdirAll(spoolBase, 0o700); err != nil {
				t.Fatalf("mkdir spool base: %v", err)
			}
			t.Setenv("TMPDIR", spoolBase)
			var spoolPath string
			original := importBackupSpool
			t.Cleanup(func() { importBackupSpool = original })
			importBackupSpool = func(ctx context.Context, handle *sql.DB, engine db.Engine, reader io.Reader, opts dbbackup.Options) error {
				if file, ok := reader.(*os.File); ok {
					spoolPath = file.Name()
					if info, err := file.Stat(); err == nil && info.Mode().Perm() != 0o600 {
						t.Errorf("spool mode=%04o want=0600", info.Mode().Perm())
					}
				}
				return injected
			}
			code, stdout, stderr := round2CaptureProcessOutput(t, func() int {
				return runMigrateData([]string{"--from", source, "--to", target, "--reset"})
			})
			importBackupSpool = original
			round2RequireCLI(t, tc.name+" injected failure", round2CLIResult{Code: code, Stdout: stdout, Stderr: stderr}, tc.wantCode, "")
			round2AssertNoSecrets(t, tc.name+" injected failure", stdout+stderr, marker)
			wantStateLine := fmt.Sprintf("migrate-data: import failed: state=%s stage=%s; category=", tc.state, tc.stage)
			if !strings.Contains(stderr, wantStateLine) {
				t.Fatalf("stderr lacks %q:\n%s", wantStateLine, stderr)
			}
			hint := round2ImportFailureHint(tc.state)
			if hint == "" || !strings.Contains(stderr, "migrate-data: "+hint) {
				t.Fatalf("stderr lacks state hint %q:\n%s", hint, stderr)
			}
			snapshotPath := round2SnapshotRetainedPath(t, "migrate-data", stderr)
			round2AssertRecoveryLine(t, "migrate-data", stderr, snapshotPath)
			round2AssertSnapshotArchive(t, tc.name, snapshotPath, beforeDump.Counts, targetDir)
			if spoolPath == "" {
				t.Fatal("importBackupSpool seam was not called")
			}
			if round2Exists(spoolPath) {
				t.Fatalf("spool file %s was not removed after import failure", spoolPath)
			}
			round2AssertNoSpoolResidue(t, tc.name+" failure", spoolBase)

			targetAfter, targetSizeAfter := round2FileDigest(t, target)
			if targetAfter != targetBefore || targetSizeAfter != targetSizeBefore {
				t.Fatalf("failed migrate-data modified target: before=%s/%d after=%s/%d", targetBefore, targetSizeBefore, targetAfter, targetSizeAfter)
			}
			round2AssertDumpsEqual(t, tc.name+" target unchanged", beforeDump, round2DumpSQLitePath(t, ctx, target))
			round2RequireDirContents(t, tc.name+" failure dir", targetDir, "target.db", filepath.Base(snapshotPath))
			round2RequireNoPartials(t, tc.name+" failure dir", targetDir)
			sourceAfter, sourceSizeAfter := round2FileDigest(t, source)
			if sourceAfter != sourceBefore || sourceSizeAfter != sourceSizeBefore {
				t.Fatalf("failed migrate-data modified source: before=%s/%d after=%s/%d", sourceBefore, sourceSizeBefore, sourceAfter, sourceSizeAfter)
			}

			// Simulate target data loss and recover the old target data from the
			// retained safety snapshot with the real restore CLI.
			round2ResetTargetRowsKeepingMarker(t, ctx, target, round2TargetMarkerKey, round2TargetMarkerValue)
			res := round2RunCLI(t, ws, nil, "restore", "--in", snapshotPath, "--db", target, "--reset")
			round2RequireCLI(t, tc.name+" snapshot recovery", res, exitOK, "restore completed\n")
			if res.Stderr != "" {
				t.Fatalf("snapshot recovery stderr=%q want empty", res.Stderr)
			}
			round2AssertDumpsEqual(t, tc.name+" snapshot recovery", beforeDump, round2DumpSQLitePath(t, ctx, target))
			round2RequireDirContents(t, tc.name+" recovery dir", targetDir, "target.db", filepath.Base(snapshotPath))
			t.Logf("R-03.5 migrate-data %s: exit=%d snapshot=%s recoveredRows=%d", tc.name, code, filepath.Base(snapshotPath), beforeDump.TotalRows)
		})
	}
}

// TestRound2CLIMigrateDataApplyMigrationFailureKeepsSnapshot verifies that a
// migration failure after the safety snapshot leaves the target untouched and
// retains a valid recoverable snapshot.
func TestRound2CLIMigrateDataApplyMigrationFailureKeepsSnapshot(t *testing.T) {
	ctx := context.Background()
	fx := round2NewFixture(t, true)
	ws := round2NewWorkspace(t)
	source := filepath.Join(ws.Root, "source-large.db")
	round2BuildLargeFixture(t, ctx, source)
	_ = fx // fixture built separately so source/target directories stay distinct
	targetDir, target := round2MigrateDataTarget(t, ws, "target")
	beforeDump := round2BuildSmallTargetWithMarker(t, ctx, target)
	ledgerInitial := round2QueryInt(t, ctx, target, `SELECT COUNT(*) FROM "_prisma_migrations"`)
	round2InsertMigrationRecord(t, ctx, target,
		"round2-unknown-migration-id", "20990101000000_round2_unknown_migration",
		strings.Repeat("c", 64), "", true, false, 1)
	ledgerBefore := round2QueryInt(t, ctx, target, `SELECT COUNT(*) FROM "_prisma_migrations"`)
	if ledgerBefore != ledgerInitial+1 {
		t.Fatalf("ledger rows before=%d want=%d", ledgerBefore, ledgerInitial+1)
	}
	targetBefore, targetSizeBefore := round2FileDigest(t, target)
	sourceBefore, sourceSizeBefore := round2FileDigest(t, source)
	res := round2RunCLI(t, ws, nil, "migrate-data", "--from", source, "--to", target, "--reset")
	round2RequireCLI(t, "migration failure migrate-data", res, exitFailure, "")
	if !strings.HasPrefix(res.Stderr, "migrate-data: ") {
		t.Fatalf("migration failure stderr=%q want migrate-data prefix", res.Stderr)
	}
	if !strings.Contains(res.Stderr, "migrate target: ") || !strings.Contains(res.Stderr, "migration history rejected") {
		t.Fatalf("migration failure stderr lacks safe category: %q", res.Stderr)
	}
	snapshotPath := round2SnapshotRetainedPath(t, "migrate-data", res.Stderr)
	round2AssertRecoveryLine(t, "migrate-data", res.Stderr, snapshotPath)
	round2AssertSnapshotArchive(t, "migration failure", snapshotPath, beforeDump.Counts, targetDir)
	round2AssertNoSpoolResidue(t, "migration failure", ws.Tmp)

	targetAfter, targetSizeAfter := round2FileDigest(t, target)
	if targetAfter != targetBefore || targetSizeAfter != targetSizeBefore {
		t.Fatalf("migration failure modified target: before=%s/%d after=%s/%d", targetBefore, targetSizeBefore, targetAfter, targetSizeAfter)
	}
	sourceAfter, sourceSizeAfter := round2FileDigest(t, source)
	if sourceAfter != sourceBefore || sourceSizeAfter != sourceSizeBefore {
		t.Fatalf("migration failure modified source: before=%s/%d after=%s/%d", sourceBefore, sourceSizeBefore, sourceAfter, sourceSizeAfter)
	}
	if got := round2QueryInt(t, ctx, target, `SELECT COUNT(*) FROM "_prisma_migrations"`); got != ledgerBefore {
		t.Fatalf("ledger rows after=%d want=%d", got, ledgerBefore)
	}
	round2AssertDumpsEqual(t, "migration failure target unchanged", beforeDump, round2DumpSQLitePath(t, ctx, target))
	round2RequireDirContents(t, "migration failure dir", targetDir, "target.db", filepath.Base(snapshotPath))
	round2RequireNoPartials(t, "migration failure dir", targetDir)

	recoveryTarget := filepath.Join(ws.Root, "recovery.db")
	recoverRes := round2RunCLI(t, ws, nil, "restore", "--in", snapshotPath, "--db", recoveryTarget)
	round2RequireCLI(t, "migration failure snapshot recovery", recoverRes, exitOK, "restore completed\n")
	round2AssertDumpsEqual(t, "migration failure snapshot recovery", beforeDump, round2DumpSQLitePath(t, ctx, recoveryTarget))
	t.Logf("R-03.5 migrate-data migration failure: exit=%d snapshot=%s ledgerRows=%d recoveredRows=%d", res.Code, filepath.Base(snapshotPath), ledgerBefore, beforeDump.TotalRows)
}
