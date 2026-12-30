package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/dbbackup"
)

const (
	round2TargetMarkerKey   = "round2_marker"
	round2TargetMarkerValue = "target-before-restore"
)

func round2BuildSmallTargetWithMarker(t *testing.T, ctx context.Context, path string) *round2DBDump {
	t.Helper()
	round2BuildSmallFixture(t, ctx, path)
	handle, _, err := db.OpenDatabaseWithEngine(path)
	if err != nil {
		t.Fatalf("open target for marker: %v", err)
	}
	defer func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close marked target: %v", err)
		}
	}()
	if _, err := handle.ExecContext(ctx, `INSERT INTO "Option" ("key","value") VALUES (?,?)`, round2TargetMarkerKey, round2TargetMarkerValue); err != nil {
		t.Fatalf("insert target marker: %v", err)
	}
	return round2DumpSQLitePath(t, ctx, path)
}

func round2SnapshotRetainedPath(t *testing.T, command, stderr string) string {
	t.Helper()
	prefix := command + ": pre-restore safety snapshot retained: "
	var found string
	for _, line := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(line, prefix) {
			found = strings.TrimPrefix(line, prefix)
			break
		}
	}
	if found == "" {
		t.Fatalf("stderr lacks retained snapshot report %q: %s", prefix, stderr)
	}
	if !filepath.IsAbs(found) {
		t.Fatalf("snapshot path %q is not absolute", found)
	}
	return found
}

func round2AssertRecoveryLine(t *testing.T, command, stderr, snapshotPath string) {
	t.Helper()
	want := fmt.Sprintf("%s: to recover, run: np restore --in %q --db \"$DATABASE_URL\" --reset", command, snapshotPath)
	if !strings.Contains(stderr, want) {
		t.Fatalf("stderr lacks recovery command:\nwant substring: %s\nstderr: %s", want, stderr)
	}
}

func round2AssertSnapshotArchive(t *testing.T, label, snapshotPath string, wantCounts map[string]int64, wantDir string) {
	t.Helper()
	if !round2Exists(snapshotPath) {
		t.Fatalf("%s: snapshot %s does not exist", label, snapshotPath)
	}
	if wantDir != "" && filepath.Dir(snapshotPath) != wantDir {
		t.Fatalf("%s: snapshot dir=%s want=%s", label, filepath.Dir(snapshotPath), wantDir)
	}
	base := filepath.Base(snapshotPath)
	if !strings.HasPrefix(base, ".pre-restore-") || !strings.HasSuffix(base, ".bak") {
		t.Fatalf("%s: snapshot name=%q does not match .pre-restore-*.bak", label, base)
	}
	round2RequireMode(t, label+" snapshot", snapshotPath, 0o600)
	round2RequireGzipMagic(t, label+" snapshot", snapshotPath)
	parsed, err := parseBackupFile(snapshotPath)
	if err != nil {
		t.Fatalf("%s: snapshot does not parse: %v", label, err)
	}
	if parsed.Legacy {
		t.Fatalf("%s: safety snapshot unexpectedly marked legacy", label)
	}
	for _, table := range round2AllTableNames {
		if got := int64(len(parsed.Rows[table])); got != wantCounts[table] {
			t.Fatalf("%s: snapshot table %s rows=%d want=%d", label, table, got, wantCounts[table])
		}
	}
}

func round2RequireDirContents(t *testing.T, label, dir string, want ...string) {
	t.Helper()
	sort.Strings(want)
	raw := round2ListDir(t, dir)
	// SQLite migrations keep a persistent zero-byte flock sidecar
	// `<database>.migrate.lock` by design; it is not a temporary or partial
	// artifact, so ignore it here while still rejecting snapshots, partials,
	// journals and unexpected files.
	got := make([]string, 0, len(raw))
	for _, name := range raw {
		if strings.HasSuffix(name, ".migrate.lock") {
			continue
		}
		got = append(got, name)
	}
	if len(got) != len(want) {
		t.Fatalf("%s: dir %s entries=%v want=%v", label, dir, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: dir %s entries=%v want=%v", label, dir, got, want)
		}
	}
}

func round2RequireNoSnapshotsOrPartials(t *testing.T, label, dir string) {
	t.Helper()
	for _, pattern := range []string{".pre-restore-*", "*.partial"} {
		if leftovers := round2Glob(t, dir, pattern); len(leftovers) != 0 {
			t.Fatalf("%s: left %s residue in %s: %v", label, pattern, dir, leftovers)
		}
	}
}

func round2RequireNoPartials(t *testing.T, label, dir string) {
	t.Helper()
	if leftovers := round2Glob(t, dir, "*.partial"); len(leftovers) != 0 {
		t.Fatalf("%s: left *.partial residue in %s: %v", label, dir, leftovers)
	}
}

// round2ResetTargetRowsKeepingMarker deletes every application row except one
// Option marker, simulating a target whose data was lost after a failed import
// so the retained safety snapshot can be proven recoverable through the CLI.
func round2ResetTargetRowsKeepingMarker(t *testing.T, ctx context.Context, path, key, value string) {
	t.Helper()
	handle, _, err := db.OpenDatabaseWithEngine(path)
	if err != nil {
		t.Fatalf("open target for corruption simulation: %v", err)
	}
	defer func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close corrupted target: %v", err)
		}
	}()
	tx, err := handle.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin corruption tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range []string{"MessageDelivery", "Message", "Channel", "Webhook", "EmailCode", "OAuthBinding", "User", "Option"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+round2QuoteIdent(db.EngineSQLite, table)); err != nil {
			t.Fatalf("delete %s: %v", table, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO "Option" ("key","value") VALUES (?,?)`, key, value); err != nil {
		t.Fatalf("insert marker after reset: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit corruption simulation: %v", err)
	}
}

func round2ImportFailureHint(state dbbackup.ImportState) string {
	switch state {
	case dbbackup.ImportNotCommitted:
		return "import did not commit; the transaction was rolled back and old target data was not replaced by the import"
	case dbbackup.ImportCommittedIncomplete:
		return "import committed but a post-commit step failed; the old target data was replaced; reconcile the reported stage before retrying"
	case dbbackup.ImportCommitUnknown:
		return "commit outcome is unknown; do not assume rollback or success; verify the target data before retrying"
	default:
		return ""
	}
}

// TestRound2CLIRestorePreflightAndSafetySnapshots verifies the safety
// preflight ordering (before target creation/snapshot), exact refusal messages,
// snapshot creation failure safety, and successful --reset cleanup.
func TestRound2CLIRestorePreflightAndSafetySnapshots(t *testing.T) {
	ctx := context.Background()
	large := round2NewFixture(t, true)
	largeGz := filepath.Join(large.ws.Root, "large.json.gz")
	sourceSum, _ := round2MakeBackup(t, large.ws, large.path, largeGz)
	t.Logf("large backup sha256=%s bytes=%d", sourceSum, func() int64 { _, n := round2FileDigest(t, largeGz); return n }())

	t.Run("non-empty target without reset is refused", func(t *testing.T) {
		dir := filepath.Join(large.ws.Root, "refuse-nonempty")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		target := filepath.Join(dir, "target.db")
		round2BuildSmallTargetWithMarker(t, ctx, target)
		before, beforeSize := round2FileDigest(t, target)
		res := round2RunCLI(t, large.ws, nil, "restore", "--in", largeGz, "--db", target)
		round2RequireCLI(t, "non-empty target", res, exitConfig, "")
		if res.Stderr != "restore: target is not empty; pass --reset to replace application data\n" {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		after, afterSize := round2FileDigest(t, target)
		if after != before || afterSize != beforeSize {
			t.Fatalf("refused restore modified target: before=%s/%d after=%s/%d", before, beforeSize, after, afterSize)
		}
		round2RequireDirContents(t, "non-empty refusal", dir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "non-empty refusal", dir)
	})

	t.Run("directory target is refused", func(t *testing.T) {
		targetDir := filepath.Join(large.ws.Root, "target-is-dir")
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		res := round2RunCLI(t, large.ws, nil, "restore", "--in", largeGz, "--db", targetDir, "--reset")
		round2RequireCLI(t, "directory target", res, exitConfig, "")
		if res.Stderr != "restore: target SQLite database path is not a regular file\n" {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		round2RequireDirContents(t, "directory target", targetDir)
	})

	t.Run("garbage target is credential-safe and untouched", func(t *testing.T) {
		dir := filepath.Join(large.ws.Root, "target-garbage")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		target := filepath.Join(dir, "target.db")
		marker := round2RandomMarker("TARGETMARK")
		round2WriteRaw(t, target, []byte("this is not a sqlite database "+marker+"\n"))
		before, beforeSize := round2FileDigest(t, target)
		res := round2RunCLI(t, large.ws, nil, "restore", "--in", largeGz, "--db", target, "--reset")
		round2RequireCLI(t, "garbage target", res, exitFailure, "")
		if !strings.HasPrefix(res.Stderr, "restore: ") {
			t.Fatalf("garbage target stderr=%q want restore: prefix", res.Stderr)
		}
		round2AssertNoSecrets(t, "garbage target restore", res.Stdout+res.Stderr, marker)
		after, afterSize := round2FileDigest(t, target)
		if after != before || afterSize != beforeSize {
			t.Fatalf("garbage target was modified: before=%s/%d after=%s/%d", before, beforeSize, after, afterSize)
		}
		round2RequireDirContents(t, "garbage target", dir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "garbage target", dir)
	})

	t.Run("reset on non-empty target succeeds and removes snapshot", func(t *testing.T) {
		dir := filepath.Join(large.ws.Root, "reset-success")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		target := filepath.Join(dir, "target.db")
		round2BuildSmallTargetWithMarker(t, ctx, target)
		res := round2RunCLI(t, large.ws, nil, "restore", "--in", largeGz, "--db", target, "--reset")
		round2RequireCLI(t, "reset success", res, exitOK, "restore completed\n")
		if res.Stderr != "" {
			t.Fatalf("reset success stderr=%q want empty", res.Stderr)
		}
		round2AssertDumpsEqual(t, "reset success target", large.dump, round2DumpSQLitePath(t, ctx, target))
		round2RequireDirContents(t, "reset success", dir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "reset success", dir)
	})

	t.Run("snapshot creation failure leaves target untouched", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root: read-only directory does not block snapshot creation")
		}
		dir := filepath.Join(large.ws.Root, "snapshot-fail")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		target := filepath.Join(dir, "target.db")
		round2BuildSmallTargetWithMarker(t, ctx, target)
		before, beforeSize := round2FileDigest(t, target)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatalf("chmod target dir read-only: %v", err)
		}
		defer func() { _ = os.Chmod(dir, 0o700) }()
		res := round2RunCLI(t, large.ws, nil, "restore", "--in", largeGz, "--db", target, "--reset")
		round2RequireCLI(t, "snapshot creation failure", res, exitFailure, "")
		if !strings.HasPrefix(res.Stderr, "restore: failed to create pre-restore safety snapshot: ") {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		after, afterSize := round2FileDigest(t, target)
		if after != before || afterSize != beforeSize {
			t.Fatalf("snapshot failure modified target: before=%s/%d after=%s/%d", before, beforeSize, after, afterSize)
		}
		round2RequireDirContents(t, "snapshot failure", dir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "snapshot failure", dir)
	})
}

// TestRound2CLIRestoreImportStatesAndSnapshotRecovery verifies R-03.5: each
// ImportError state maps to the documented exit code and hint, the retained
// safety snapshot is complete, the old target survives the failed import, and
// the snapshot restores the complete eight-table target through the CLI.
func TestRound2CLIRestoreImportStatesAndSnapshotRecovery(t *testing.T) {
	ctx := context.Background()
	large := round2NewFixture(t, true)
	largeGz := filepath.Join(large.ws.Root, "large.json.gz")
	round2MakeBackup(t, large.ws, large.path, largeGz)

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
			dir := filepath.Join(ws.Root, "target")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir target dir: %v", err)
			}
			target := filepath.Join(dir, "target.db")
			beforeDump := round2BuildSmallTargetWithMarker(t, ctx, target)
			beforeDigest, beforeSize := round2FileDigest(t, target)
			marker := round2RandomMarker("DRIVERERR")
			injected := &dbbackup.ImportError{
				State: tc.state,
				Stage: tc.stage,
				Err:   errors.New("injected driver failure " + marker),
			}
			original := importBackupArchive
			importBackupArchive = func(context.Context, *sql.DB, db.Engine, *dbbackup.Backup, dbbackup.Options) error {
				return injected
			}
			code, stdout, stderr := round2CaptureProcessOutput(t, func() int {
				return runRestore([]string{"--in", largeGz, "--db", target, "--reset"})
			})
			importBackupArchive = original
			round2RequireCLI(t, tc.name+" injected failure", round2CLIResult{Code: code, Stdout: stdout, Stderr: stderr}, tc.wantCode, "")
			round2AssertNoSecrets(t, tc.name+" injected failure", stdout+stderr, marker)

			wantStateLine := fmt.Sprintf("restore: import failed: state=%s stage=%s; category=", tc.state, tc.stage)
			if !strings.Contains(stderr, wantStateLine) {
				t.Fatalf("stderr lacks %q:\n%s", wantStateLine, stderr)
			}
			hint := round2ImportFailureHint(tc.state)
			if hint == "" || !strings.Contains(stderr, "restore: "+hint) {
				t.Fatalf("stderr lacks state hint %q:\n%s", hint, stderr)
			}
			snapshotPath := round2SnapshotRetainedPath(t, "restore", stderr)
			round2AssertRecoveryLine(t, "restore", stderr, snapshotPath)
			round2AssertSnapshotArchive(t, tc.name, snapshotPath, beforeDump.Counts, dir)

			afterDigest, afterSize := round2FileDigest(t, target)
			if afterDigest != beforeDigest || afterSize != beforeSize {
				t.Fatalf("failed import modified target: before=%s/%d after=%s/%d", beforeDigest, beforeSize, afterDigest, afterSize)
			}
			round2AssertDumpsEqual(t, tc.name+" target unchanged", beforeDump, round2DumpSQLitePath(t, ctx, target))
			round2RequireDirContents(t, tc.name+" failure dir", dir, "target.db", filepath.Base(snapshotPath))
			round2RequireNoPartials(t, tc.name+" failure partial", dir)
			// The retained snapshot itself must not be half-written.
			if partial := snapshotPath + ".partial"; round2Exists(partial) {
				t.Fatalf("snapshot partial left behind: %s", partial)
			}

			// Simulate target data loss, then recover it from the retained safety
			// snapshot using the real CLI.
			round2ResetTargetRowsKeepingMarker(t, ctx, target, round2TargetMarkerKey, round2TargetMarkerValue)
			corrupted := round2DumpSQLitePath(t, ctx, target)
			if corrupted.Counts["User"] == beforeDump.Counts["User"] && corrupted.TotalRows == beforeDump.TotalRows {
				t.Fatalf("corruption simulation did not change rows: %v", corrupted.Counts)
			}
			res := round2RunCLI(t, ws, nil, "restore", "--in", snapshotPath, "--db", target, "--reset")
			round2RequireCLI(t, tc.name+" snapshot recovery", res, exitOK, "restore completed\n")
			if res.Stderr != "" {
				t.Fatalf("snapshot recovery stderr=%q want empty", res.Stderr)
			}
			round2AssertDumpsEqual(t, tc.name+" snapshot recovery", beforeDump, round2DumpSQLitePath(t, ctx, target))
			round2RequireDirContents(t, tc.name+" recovery dir", dir, "target.db", filepath.Base(snapshotPath))
			t.Logf("R-03.5 %s: exit=%d snapshot=%s recoveredRows=%d", tc.name, code, filepath.Base(snapshotPath), beforeDump.TotalRows)
		})
	}
}

// TestRound2CLIRestoreApplyMigrationFailureKeepsSnapshot verifies that a
// migration failure after snapshot creation leaves the original target and its
// ledger intact and retains a recoverable snapshot.
func TestRound2CLIRestoreApplyMigrationFailureKeepsSnapshot(t *testing.T) {
	ctx := context.Background()
	large := round2NewFixture(t, true)
	largeGz := filepath.Join(large.ws.Root, "large.json.gz")
	round2MakeBackup(t, large.ws, large.path, largeGz)

	ws := round2NewWorkspace(t)
	dir := filepath.Join(ws.Root, "target")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir target dir: %v", err)
	}
	target := filepath.Join(dir, "target.db")
	beforeDump := round2BuildSmallTargetWithMarker(t, ctx, target)
	ledgerInitial := round2QueryInt(t, ctx, target, `SELECT COUNT(*) FROM "_prisma_migrations"`)
	round2InsertMigrationRecord(t, ctx, target,
		"round2-unknown-migration-id", "20990101000000_round2_unknown_migration",
		strings.Repeat("b", 64), "", true, false, 1)
	beforeDigest, beforeSize := round2FileDigest(t, target)
	ledgerBefore := round2QueryInt(t, ctx, target, `SELECT COUNT(*) FROM "_prisma_migrations"`)
	if ledgerBefore != ledgerInitial+1 {
		t.Fatalf("ledger rows before=%d want=%d after inserting unknown migration", ledgerBefore, ledgerInitial+1)
	}

	res := round2RunCLI(t, ws, nil, "restore", "--in", largeGz, "--db", target, "--reset")
	round2RequireCLI(t, "migration failure restore", res, exitFailure, "")
	if !strings.HasPrefix(res.Stderr, "restore: ") {
		t.Fatalf("migration failure stderr=%q want restore: prefix", res.Stderr)
	}
	if !strings.Contains(res.Stderr, "migrate target: ") || !strings.Contains(res.Stderr, "migration history rejected") {
		t.Fatalf("migration failure stderr lacks safe category: %q", res.Stderr)
	}
	snapshotPath := round2SnapshotRetainedPath(t, "restore", res.Stderr)
	round2AssertRecoveryLine(t, "restore", res.Stderr, snapshotPath)
	round2AssertSnapshotArchive(t, "migration failure", snapshotPath, beforeDump.Counts, dir)

	afterDigest, afterSize := round2FileDigest(t, target)
	if afterDigest != beforeDigest || afterSize != beforeSize {
		t.Fatalf("migration failure modified target: before=%s/%d after=%s/%d", beforeDigest, beforeSize, afterDigest, afterSize)
	}
	if got := round2QueryInt(t, ctx, target, `SELECT COUNT(*) FROM "_prisma_migrations"`); got != ledgerBefore {
		t.Fatalf("ledger rows after=%d want=%d", got, ledgerBefore)
	}
	round2AssertDumpsEqual(t, "migration failure target unchanged", beforeDump, round2DumpSQLitePath(t, ctx, target))
	round2RequireDirContents(t, "migration failure dir", dir, "target.db", filepath.Base(snapshotPath))

	// The snapshot can be imported into a clean target to recover application
	// data even while the original target's migration ledger remains rejected.
	recoveryTarget := filepath.Join(ws.Root, "recovery.db")
	recoverRes := round2RunCLI(t, ws, nil, "restore", "--in", snapshotPath, "--db", recoveryTarget)
	round2RequireCLI(t, "migration failure snapshot recovery", recoverRes, exitOK, "restore completed\n")
	round2AssertDumpsEqual(t, "migration failure snapshot recovery", beforeDump, round2DumpSQLitePath(t, ctx, recoveryTarget))
	t.Logf("R-03.5 migration failure: exit=%d snapshot=%s ledgerRows=%d recoveredRows=%d", res.Code, filepath.Base(snapshotPath), ledgerBefore, beforeDump.TotalRows)
}
