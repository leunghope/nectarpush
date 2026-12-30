package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

type round2RealBackupFooter struct {
	Format  string `json:"format"`
	Version int    `json:"version"`
	Engine  string `json:"engine"`
	Tables  int    `json:"tables"`
	Rows    int    `json:"rows"`
	SHA256  string `json:"sha256"`
}

// round2RealReadBackupFooter decodes the archive stream without trusting the
// product parser for the footer counts. The authoritative v2 footer record is
// the last JSONL object and carries format/version/engine/tables/rows/sha256.
func round2RealReadBackupFooter(t *testing.T, path string) round2RealBackupFooter {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open backup %s: %v", filepath.Base(path), err)
	}
	var reader io.Reader = file
	var gz *gzip.Reader
	if strings.HasSuffix(path, ".gz") {
		gz, err = gzip.NewReader(file)
		if err != nil {
			_ = file.Close()
			t.Fatalf("open gzip backup %s: %v", filepath.Base(path), err)
		}
		reader = gz
	}
	defer func() {
		if gz != nil {
			_ = gz.Close()
		}
		_ = file.Close()
	}()
	decoder := json.NewDecoder(reader)
	found := false
	var footer round2RealBackupFooter
	for {
		var object struct {
			Type    string `json:"type"`
			Format  string `json:"format"`
			Version int    `json:"version"`
			Engine  string `json:"engine"`
			Tables  int    `json:"tables"`
			Rows    int    `json:"rows"`
			SHA256  string `json:"sha256"`
		}
		if err := decoder.Decode(&object); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("decode backup %s: %v", filepath.Base(path), err)
		}
		if object.Type == "footer" {
			found = true
			footer = round2RealBackupFooter{
				Format:  object.Format,
				Version: object.Version,
				Engine:  object.Engine,
				Tables:  object.Tables,
				Rows:    object.Rows,
				SHA256:  object.SHA256,
			}
		}
	}
	if !found {
		t.Fatalf("backup %s has no footer record", filepath.Base(path))
	}
	return footer
}

// round2RealAssertExpectedCounts independently checks the CLI fixture shape.
// This is not derived from the source dump; the 931-row distribution is pinned
// here so a fixture regression cannot silently shrink the migration workload.
func round2RealAssertExpectedCounts(t *testing.T, label string, dump *round2DBDump, want map[string]int64, wantTotal int64) {
	t.Helper()
	var sum int64
	for _, table := range round2AllTableNames {
		expected, ok := want[table]
		if !ok {
			t.Fatalf("%s: expected count missing for table %s", label, table)
		}
		if got := dump.Counts[table]; got != expected {
			t.Fatalf("%s: table %s rows=%d want=%d", label, table, got, expected)
		}
		sum += dump.Counts[table]
	}
	if sum != wantTotal {
		t.Fatalf("%s: fixture sum=%d want=%d", label, sum, wantTotal)
	}
	if dump.TotalRows != wantTotal {
		t.Fatalf("%s: total rows=%d want=%d", label, dump.TotalRows, wantTotal)
	}
}

func round2RealForbidden(runtimes map[db.Engine]*round2RealRemote) []string {
	var forms []string
	for _, engine := range []db.Engine{db.EngineMySQL, db.EnginePostgres} {
		if remote := runtimes[engine]; remote != nil {
			forms = append(forms, round2RealForbiddenForms(remote.RawURL)...)
		}
	}
	return forms
}

func round2RealCheckNoSecrets(t *testing.T, label, text string, forbidden []string) {
	t.Helper()
	for _, form := range forbidden {
		if form != "" && strings.Contains(text, form) {
			t.Fatalf("%s: output leaked a connection URL/credential; output withheld", label)
		}
	}
}

// round2RealPrepareSources builds both SQLite fixtures in the same isolated
// workspace used by every CLI subprocess, and records the binding evidence
// (built binary sha256, fixture sha256/size, counts and canonical digests).
func round2RealPrepareSources(t *testing.T, ws *round2Workspace) (largePath, smallPath string, largeDump, smallDump *round2DBDump) {
	t.Helper()
	ctx := context.Background()
	largePath = filepath.Join(ws.Root, "source-931.db")
	smallPath = filepath.Join(ws.Root, "source-small.db")
	round2BuildLargeFixture(t, ctx, largePath)
	round2BuildSmallFixture(t, ctx, smallPath)

	largeDump = round2DumpSQLitePath(t, ctx, largePath)
	smallDump = round2DumpSQLitePath(t, ctx, smallPath)
	round2RealAssertExpectedCounts(t, "large source fixture", largeDump, round2ExpectedLargeCounts, 931)
	round2RealAssertExpectedCounts(t, "small source fixture", smallDump, round2ExpectedSmallCounts, 1)

	largeSHA, largeBytes := round2FileDigest(t, largePath)
	smallSHA, smallBytes := round2FileDigest(t, smallPath)
	binarySHA, binaryBytes := round2FileDigest(t, round2BinaryPath)
	t.Logf("CROSS_CLI evidence test=%s stage=fixture_binding cli_binary_sha256=%s cli_binary_bytes=%d large_fixture_sha256=%s large_fixture_bytes=%d large_rows=%d large_total_digest=%s small_fixture_sha256=%s small_fixture_bytes=%d small_rows=%d small_total_digest=%s",
		t.Name(), binarySHA, binaryBytes, largeSHA, largeBytes, largeDump.TotalRows, largeDump.TotalDigest,
		smallSHA, smallBytes, smallDump.TotalRows, smallDump.TotalDigest)
	return largePath, smallPath, largeDump, smallDump
}

// round2RealCheckBackupArchive proves the produced CLI backup is a strict v2
// archive carrying the complete 931-row, 8-table fixture.
func round2RealCheckBackupArchive(t *testing.T, label, path string, wantCounts map[string]int64, wantTotal int64) round2RealBackupFooter {
	t.Helper()
	parsed, err := parseBackupFile(path)
	if err != nil {
		t.Fatalf("%s: parse backup %s: %v", label, filepath.Base(path), err)
	}
	if parsed.Legacy || parsed.Header.Version != 2 {
		t.Fatalf("%s: legacy=%t header_version=%d, want strict version 2", label, parsed.Legacy, parsed.Header.Version)
	}
	if parsed.Header.Format != "nectarpush-logical-backup" {
		t.Fatalf("%s: header format=%q", label, parsed.Header.Format)
	}
	if parsed.Header.Engine != "sqlite" {
		t.Fatalf("%s: header engine=%q want=sqlite", label, parsed.Header.Engine)
	}
	var sum int64
	for _, table := range round2AllTableNames {
		got := int64(len(parsed.Rows[table]))
		if got != wantCounts[table] {
			t.Fatalf("%s: archive table %s rows=%d want=%d", label, table, got, wantCounts[table])
		}
		sum += got
	}
	if sum != wantTotal {
		t.Fatalf("%s: archive row sum=%d want=%d", label, sum, wantTotal)
	}
	footer := round2RealReadBackupFooter(t, path)
	if footer.Format != "nectarpush-logical-backup" {
		t.Fatalf("%s: footer format=%q", label, footer.Format)
	}
	if footer.Version != 2 {
		t.Fatalf("%s: footer version=%d want=2", label, footer.Version)
	}
	if footer.Tables != len(round2AllTableNames) {
		t.Fatalf("%s: footer tables=%d want=%d", label, footer.Tables, len(round2AllTableNames))
	}
	if int64(footer.Rows) != wantTotal {
		t.Fatalf("%s: footer rows=%d want=%d", label, footer.Rows, wantTotal)
	}
	if len(footer.SHA256) != 64 {
		t.Fatalf("%s: footer sha256 length=%d want=64", label, len(footer.SHA256))
	}
	return footer
}

func round2RealRequireSuccess(t *testing.T, label string, res round2CLIResult, wantStdout string, forbidden []string) {
	t.Helper()
	round2RealCheckNoSecrets(t, label, res.Stdout+res.Stderr, forbidden)
	round2RealRequireCLI(t, label, res, exitOK, wantStdout, forbidden)
	if res.Stderr != "" {
		t.Fatalf("%s: stderr=%q want empty", label, res.Stderr)
	}
}

// round2RealRequireRefusal proves a non-empty target without --reset is refused
// with exit 2, no stdout, the exact credential-free diagnostic, and no
// pre-restore snapshot or partial file.
func round2RealRequireRefusal(t *testing.T, label, command string, res round2CLIResult, ws *round2Workspace, forbidden []string) {
	t.Helper()
	round2RealCheckNoSecrets(t, label, res.Stdout+res.Stderr, forbidden)
	if res.Code != exitConfig {
		t.Fatalf("%s: exit=%d want=%d stdout=%q stderr=%q", label, res.Code, exitConfig, res.Stdout, res.Stderr)
	}
	if res.Stdout != "" {
		t.Fatalf("%s: stdout=%q want empty", label, res.Stdout)
	}
	wantStderr := command + ": target is not empty; pass --reset to replace application data\n"
	if res.Stderr != wantStderr {
		t.Fatalf("%s: stderr=%q want=%q", label, res.Stderr, wantStderr)
	}
	round2RealRequireSnapshotSet(t, label+" snapshot residues", ws.Tmp)
}

// round2RealRequireImportFailure proves the injected database-side Message
// insert failure reports state=not_committed stage=insert, retains a verified
// strict-v2 snapshot of the old target in TMPDIR, and emits a recovery command.
func round2RealRequireImportFailure(t *testing.T, label, command string, res round2CLIResult, oldDump *round2DBDump, ws *round2Workspace, forbidden []string) string {
	t.Helper()
	round2RealCheckNoSecrets(t, label, res.Stdout+res.Stderr, forbidden)
	if res.Code != exitFailure {
		t.Fatalf("%s: exit=%d want=%d stdout=%q stderr=%q", label, res.Code, exitFailure, res.Stdout, res.Stderr)
	}
	if res.Stdout != "" {
		t.Fatalf("%s: stdout=%q want empty", label, res.Stdout)
	}
	wantState := fmt.Sprintf("%s: import failed: state=not_committed stage=insert; category=", command)
	if !strings.Contains(res.Stderr, wantState) {
		t.Fatalf("%s: stderr lacks %q:\n%s", label, wantState, res.Stderr)
	}
	wantNotCommitted := command + ": import did not commit; the transaction was rolled back and old target data was not replaced by the import"
	if !strings.Contains(res.Stderr, wantNotCommitted) {
		t.Fatalf("%s: stderr lacks did-not-commit line %q:\n%s", label, wantNotCommitted, res.Stderr)
	}
	snapshotPath := round2SnapshotRetainedPath(t, command, res.Stderr)
	round2AssertRecoveryLine(t, command, res.Stderr, snapshotPath)
	round2AssertSnapshotArchive(t, label, snapshotPath, oldDump.Counts, ws.Tmp)
	return snapshotPath
}

// TestRound2CrossEngine931CLIBackupRestore exercises the real `np` binary for
// the backup/restore path on the 931-row, 8-table SQLite fixture: `np backup`
// produces a strict v2 gzip archive; plain JSONL restore targets a fresh MySQL
// and a fresh PostgreSQL database; then a non-empty reset target proves
// refusal, a real database-side insert failure rolls back the reset and keeps a
// recoverable target unchanged, snapshot recovery restores the old rows, and a
// final --reset restore succeeds and reproduces all 931 rows table-by-table.
func TestRound2CrossEngine931CLIBackupRestore(t *testing.T) {
	runtimes := round2RealPreflight(t)
	forbidden := round2RealForbidden(runtimes)
	ctx := context.Background()
	ws := round2NewWorkspace(t)

	largePath, smallPath, largeDump, smallDump := round2RealPrepareSources(t, ws)
	round2RealLogDump(t, "source_large", "sqlite", "source-931.db", largeDump)
	round2RealLogDump(t, "source_small", "sqlite", "source-small.db", smallDump)
	largeSourceBefore, _ := round2FileDigest(t, largePath)
	smallSourceBefore, _ := round2FileDigest(t, smallPath)

	gzPath := filepath.Join(ws.Root, "backup-931.jsonl.gz")
	plainPath := filepath.Join(ws.Root, "backup-931.jsonl")
	smallGzPath := filepath.Join(ws.Root, "backup-small.jsonl.gz")
	backupSHA, backupBytes := round2MakeBackup(t, ws, largePath, gzPath)
	plainBytes := round2DecompressGzip(t, gzPath, plainPath)
	smallBackupSHA, smallBackupBytes := round2MakeBackup(t, ws, smallPath, smallGzPath)
	largeFooter := round2RealCheckBackupArchive(t, "gzip 931 backup", gzPath, round2ExpectedLargeCounts, 931)
	round2RealCheckBackupArchive(t, "plain 931 backup", plainPath, round2ExpectedLargeCounts, 931)
	smallFooter := round2RealCheckBackupArchive(t, "gzip small backup", smallGzPath, round2ExpectedSmallCounts, 1)
	plainSHA, _ := round2FileDigest(t, plainPath)
	t.Logf("CROSS_CLI evidence test=%s stage=backup_ready backup_gzip_bytes=%d backup_gzip_sha256=%s plain_bytes=%d plain_sha256=%s header_version=2 legacy=false footer_version=%d footer_tables=%d footer_rows=%d footer_sha256=%s small_backup_bytes=%d small_backup_sha256=%s small_footer_rows=%d",
		t.Name(), backupBytes, backupSHA, plainBytes, plainSHA, largeFooter.Version, largeFooter.Tables, largeFooter.Rows, largeFooter.SHA256, smallBackupBytes, smallBackupSHA, smallFooter.Rows)

	for _, engine := range []db.Engine{db.EngineMySQL, db.EnginePostgres} {
		remote := runtimes[engine]
		t.Run(string(engine), func(t *testing.T) {
			engineName := string(engine)
			ws := round2NewWorkspace(t)

			// 1. Restore a plain (.jsonl) 931-row archive into a fresh target.
			plainTarget := round2RealFreshTarget(t, remote, "restore_plain")
			plainCmd := fmt.Sprintf("np restore --in backup-931.jsonl --db <fresh %s target>", engineName)
			plainRes := round2RealRunCLI(t, ws, "restore plain 931", 6*time.Minute,
				"restore", "--in", plainPath, "--db", plainTarget.URL)
			round2RealRequireSuccess(t, "restore plain 931", plainRes, "restore completed\n", forbidden)
			round2RealLogRun(t, "restore_plain", plainCmd, plainTarget.Name, plainRes)
			plainDump := round2RealDumpTarget(t, ctx, plainTarget)
			round2RealAssertExpectedCounts(t, "restore plain "+engineName, plainDump, round2ExpectedLargeCounts, 931)
			round2AssertDumpsEqual(t, "restore plain 931 "+engineName, largeDump, plainDump)
			round2RealLogDump(t, "restore_plain_result", engineName, plainTarget.Name, plainDump)
			t.Logf("CROSS_CLI evidence test=%s engine=%s scenario=restore_plain_931_success target_db=%s rows=%d total_digest=%s row_and_digest_match=true",
				t.Name(), engineName, plainTarget.Name, plainDump.TotalRows, plainDump.TotalDigest)

			// 2. Seed a separate --reset target with the small fixture via CLI.
			resetTarget := round2RealFreshTarget(t, remote, "restore_reset")
			seedCmd := fmt.Sprintf("np restore --in backup-small.jsonl.gz --db <fresh %s target>", engineName)
			seedRes := round2RealRunCLI(t, ws, "seed small restore target", 2*time.Minute,
				"restore", "--in", smallGzPath, "--db", resetTarget.URL)
			round2RealRequireSuccess(t, "seed small restore target", seedRes, "restore completed\n", forbidden)
			round2RealLogRun(t, "seed_small", seedCmd, resetTarget.Name, seedRes)
			oldDump := round2RealDumpTarget(t, ctx, resetTarget)
			round2RealAssertExpectedCounts(t, "seeded small target "+engineName, oldDump, round2ExpectedSmallCounts, 1)
			round2AssertDumpsEqual(t, "seeded small target "+engineName, smallDump, oldDump)
			round2RealRequireSnapshotSet(t, "after seeding reset target", ws.Tmp)

			// 3. A non-empty target without --reset is refused with exit 2 and
			// must remain byte-for-byte/data-equivalent with no snapshot.
			refusalCmd := fmt.Sprintf("np restore --in backup-931.jsonl.gz --db <non-empty %s target>", engineName)
			refusalRes := round2RealRunCLI(t, ws, "restore non-empty refusal", 2*time.Minute,
				"restore", "--in", gzPath, "--db", resetTarget.URL)
			round2RealRequireRefusal(t, "restore non-empty refusal "+engineName, "restore", refusalRes, ws, forbidden)
			round2RealLogRun(t, "nonempty_refusal", refusalCmd, resetTarget.Name, refusalRes)
			afterRefusal := round2RealDumpTarget(t, ctx, resetTarget)
			round2AssertDumpsEqual(t, "restore non-empty refusal target unchanged "+engineName, oldDump, afterRefusal)
			round2RealLogDump(t, "nonempty_refusal_target_unchanged", engineName, resetTarget.Name, afterRefusal)
			t.Logf("CROSS_CLI evidence test=%s engine=%s scenario=restore_nonempty_refused target_db=%s exit_code=%d old_rows=%d target_unchanged=true snapshot_count=0",
				t.Name(), engineName, resetTarget.Name, refusalRes.Code, oldDump.TotalRows)

			// 4. A real database-side insert failure on Message during --reset
			// rolls back every prior write, keeps old data, and retains a
			// verified recoverable snapshot in the isolated TMPDIR.
			dropTrigger := round2RealInstallFailingMessageTrigger(t, resetTarget)
			failCmd := fmt.Sprintf("np restore --in backup-931.jsonl.gz --db <seeded %s target> --reset", engineName)
			failRes := round2RealRunCLI(t, ws, "restore reset insert failure", 6*time.Minute,
				"restore", "--in", gzPath, "--db", resetTarget.URL, "--reset")
			snapshotPath := round2RealRequireImportFailure(t, "restore reset insert failure "+engineName, "restore", failRes, oldDump, ws, forbidden)
			dropTrigger()
			round2RealLogRun(t, "reset_insert_failure", failCmd, resetTarget.Name, failRes)
			afterFailure := round2RealDumpTarget(t, ctx, resetTarget)
			round2AssertDumpsEqual(t, "restore reset failure target unchanged "+engineName, oldDump, afterFailure)
			round2RealRequireSnapshotSet(t, "after restore reset failure", ws.Tmp, snapshotPath)
			round2RealLogDump(t, "reset_insert_failure_target_unchanged", engineName, resetTarget.Name, afterFailure)
			t.Logf("CROSS_CLI evidence test=%s engine=%s scenario=restore_reset_insert_failure target_db=%s exit_code=%d state=not_committed stage=insert old_rows=%d target_unchanged=true retained_snapshot=%s snapshot_rows=%d snapshot_sha256=%s recovery_hint=true",
				t.Name(), engineName, resetTarget.Name, failRes.Code, oldDump.TotalRows, filepath.Base(snapshotPath), oldDump.TotalRows, func() string { sum, _ := round2FileDigest(t, snapshotPath); return sum }())

			// 5. Restore the retained safety snapshot to recover the old target
			// contents through the real CLI; the input snapshot is retained.
			recoverCmd := fmt.Sprintf("np restore --in <retained snapshot> --db <seeded %s target> --reset", engineName)
			recoverRes := round2RealRunCLI(t, ws, "restore retained snapshot recovery", 6*time.Minute,
				"restore", "--in", snapshotPath, "--db", resetTarget.URL, "--reset")
			round2RealRequireSuccess(t, "restore retained snapshot recovery", recoverRes, "restore completed\n", forbidden)
			round2RealLogRun(t, "snapshot_recovery", recoverCmd, resetTarget.Name, recoverRes)
			recoveredDump := round2RealDumpTarget(t, ctx, resetTarget)
			round2AssertDumpsEqual(t, "restore snapshot recovery "+engineName, smallDump, recoveredDump)
			round2RealRequireSnapshotSet(t, "after restore snapshot recovery", ws.Tmp, snapshotPath)
			round2RealLogDump(t, "snapshot_recovery_result", engineName, resetTarget.Name, recoveredDump)
			t.Logf("CROSS_CLI evidence test=%s engine=%s scenario=restore_snapshot_recovery_success target_db=%s exit_code=%d recovered_rows=%d total_digest=%s retained_input_snapshot=%s",
				t.Name(), engineName, resetTarget.Name, recoverRes.Code, recoveredDump.TotalRows, recoveredDump.TotalDigest, filepath.Base(snapshotPath))

			// 6. Final --reset restore of the 931-row gzip archive succeeds,
			// removes its own new snapshot, and leaves only the retained input.
			finalCmd := fmt.Sprintf("np restore --in backup-931.jsonl.gz --db <seeded %s target> --reset", engineName)
			finalRes := round2RealRunCLI(t, ws, "restore final 931 reset", 6*time.Minute,
				"restore", "--in", gzPath, "--db", resetTarget.URL, "--reset")
			round2RealRequireSuccess(t, "restore final 931 reset", finalRes, "restore completed\n", forbidden)
			round2RealLogRun(t, "restore_reset_final", finalCmd, resetTarget.Name, finalRes)
			finalDump := round2RealDumpTarget(t, ctx, resetTarget)
			round2RealAssertExpectedCounts(t, "final restore reset "+engineName, finalDump, round2ExpectedLargeCounts, 931)
			round2AssertDumpsEqual(t, "final restore reset 931 "+engineName, largeDump, finalDump)
			round2RealRequireSnapshotSet(t, "after final restore reset", ws.Tmp, snapshotPath)
			round2RealLogDump(t, "restore_reset_result", engineName, resetTarget.Name, finalDump)
			t.Logf("CROSS_CLI evidence test=%s engine=%s scenario=restore_reset_final_success target_db=%s exit_code=%d rows=%d total_digest=%s row_and_digest_match=true retained_input_snapshot=%s",
				t.Name(), engineName, resetTarget.Name, finalRes.Code, finalDump.TotalRows, finalDump.TotalDigest, filepath.Base(snapshotPath))
		})
	}

	largeSourceAfter, _ := round2FileDigest(t, largePath)
	smallSourceAfter, _ := round2FileDigest(t, smallPath)
	if largeSourceAfter != largeSourceBefore {
		t.Fatalf("large SQLite source changed during CLI backup/restore tests: before=%s after=%s", largeSourceBefore, largeSourceAfter)
	}
	if smallSourceAfter != smallSourceBefore {
		t.Fatalf("small SQLite source changed during CLI backup/restore tests: before=%s after=%s", smallSourceBefore, smallSourceAfter)
	}
	t.Logf("CROSS_CLI evidence test=%s stage=sources_unchanged large_fixture_sha256=%s small_fixture_sha256=%s", t.Name(), largeSourceAfter, smallSourceAfter)
}

// TestRound2CrossEngine931CLIMigrateData exercises the real `np` binary for the
// migrate-data path on the same 931-row, 8-table SQLite fixture into fresh
// MySQL and PostgreSQL targets: fresh migration, non-empty refusal, a real
// database-side insert failure after snapshot retains a recoverable snapshot
// and leaves old target data unchanged, snapshot recovery through `np restore`,
// and a final --reset migration that reproduces all rows and digests.
func TestRound2CrossEngine931CLIMigrateData(t *testing.T) {
	runtimes := round2RealPreflight(t)
	forbidden := round2RealForbidden(runtimes)
	ctx := context.Background()
	ws := round2NewWorkspace(t)

	largePath, smallPath, largeDump, smallDump := round2RealPrepareSources(t, ws)
	round2RealLogDump(t, "source_large", "sqlite", "source-931.db", largeDump)
	round2RealLogDump(t, "source_small", "sqlite", "source-small.db", smallDump)
	largeSourceBefore, _ := round2FileDigest(t, largePath)
	smallSourceBefore, _ := round2FileDigest(t, smallPath)

	for _, engine := range []db.Engine{db.EngineMySQL, db.EnginePostgres} {
		remote := runtimes[engine]
		t.Run(string(engine), func(t *testing.T) {
			engineName := string(engine)
			ws := round2NewWorkspace(t)

			// 1. Migrate 931 rows into a fresh target (no reset needed).
			plainTarget := round2RealFreshTarget(t, remote, "migrate_plain")
			plainCmd := fmt.Sprintf("np migrate-data --from source-931.db --to <fresh %s target>", engineName)
			plainRes := round2RealRunCLI(t, ws, "migrate-data fresh 931", 6*time.Minute,
				"migrate-data", "--from", largePath, "--to", plainTarget.URL)
			round2RealRequireSuccess(t, "migrate-data fresh 931", plainRes, "data migration completed\n", forbidden)
			round2RealLogRun(t, "migrate_plain", plainCmd, plainTarget.Name, plainRes)
			plainDump := round2RealDumpTarget(t, ctx, plainTarget)
			round2RealAssertExpectedCounts(t, "migrate-data fresh "+engineName, plainDump, round2ExpectedLargeCounts, 931)
			round2AssertDumpsEqual(t, "migrate-data fresh 931 "+engineName, largeDump, plainDump)
			round2RealLogDump(t, "migrate_plain_result", engineName, plainTarget.Name, plainDump)
			t.Logf("CROSS_CLI evidence test=%s engine=%s scenario=migrate_plain_931_success target_db=%s exit_code=%d rows=%d total_digest=%s row_and_digest_match=true",
				t.Name(), engineName, plainTarget.Name, plainRes.Code, plainDump.TotalRows, plainDump.TotalDigest)

			// 2. Seed a separate --reset target with the small SQLite fixture.
			resetTarget := round2RealFreshTarget(t, remote, "migrate_reset")
			seedCmd := fmt.Sprintf("np migrate-data --from source-small.db --to <fresh %s target>", engineName)
			seedRes := round2RealRunCLI(t, ws, "seed small migrate target", 2*time.Minute,
				"migrate-data", "--from", smallPath, "--to", resetTarget.URL)
			round2RealRequireSuccess(t, "seed small migrate target", seedRes, "data migration completed\n", forbidden)
			round2RealLogRun(t, "seed_small", seedCmd, resetTarget.Name, seedRes)
			oldDump := round2RealDumpTarget(t, ctx, resetTarget)
			round2RealAssertExpectedCounts(t, "seeded small migrate target "+engineName, oldDump, round2ExpectedSmallCounts, 1)
			round2AssertDumpsEqual(t, "seeded small migrate target "+engineName, smallDump, oldDump)
			round2RealRequireSnapshotSet(t, "after seeding migrate reset target", ws.Tmp)

			// 3. A non-empty target without --reset is refused with exit 2 and
			// must remain unchanged with no snapshot.
			refusalCmd := fmt.Sprintf("np migrate-data --from source-931.db --to <non-empty %s target>", engineName)
			refusalRes := round2RealRunCLI(t, ws, "migrate-data non-empty refusal", 2*time.Minute,
				"migrate-data", "--from", largePath, "--to", resetTarget.URL)
			round2RealRequireRefusal(t, "migrate-data non-empty refusal "+engineName, "migrate-data", refusalRes, ws, forbidden)
			round2RealLogRun(t, "nonempty_refusal", refusalCmd, resetTarget.Name, refusalRes)
			afterRefusal := round2RealDumpTarget(t, ctx, resetTarget)
			round2AssertDumpsEqual(t, "migrate-data non-empty refusal target unchanged "+engineName, oldDump, afterRefusal)
			round2RealLogDump(t, "nonempty_refusal_target_unchanged", engineName, resetTarget.Name, afterRefusal)
			t.Logf("CROSS_CLI evidence test=%s engine=%s scenario=migrate_nonempty_refused target_db=%s exit_code=%d old_rows=%d target_unchanged=true snapshot_count=0",
				t.Name(), engineName, resetTarget.Name, refusalRes.Code, oldDump.TotalRows)

			// 4. A real database-side insert failure on Message during --reset
			// rolls back every prior write, keeps old data, and retains a
			// verified recoverable snapshot in the isolated TMPDIR.
			dropTrigger := round2RealInstallFailingMessageTrigger(t, resetTarget)
			failCmd := fmt.Sprintf("np migrate-data --from source-931.db --to <seeded %s target> --reset", engineName)
			failRes := round2RealRunCLI(t, ws, "migrate-data reset insert failure", 6*time.Minute,
				"migrate-data", "--from", largePath, "--to", resetTarget.URL, "--reset")
			snapshotPath := round2RealRequireImportFailure(t, "migrate-data reset insert failure "+engineName, "migrate-data", failRes, oldDump, ws, forbidden)
			dropTrigger()
			round2RealLogRun(t, "reset_insert_failure", failCmd, resetTarget.Name, failRes)
			afterFailure := round2RealDumpTarget(t, ctx, resetTarget)
			round2AssertDumpsEqual(t, "migrate-data reset failure target unchanged "+engineName, oldDump, afterFailure)
			round2RealRequireSnapshotSet(t, "after migrate-data reset failure", ws.Tmp, snapshotPath)
			round2RealLogDump(t, "reset_insert_failure_target_unchanged", engineName, resetTarget.Name, afterFailure)
			t.Logf("CROSS_CLI evidence test=%s engine=%s scenario=migrate_reset_insert_failure target_db=%s exit_code=%d state=not_committed stage=insert old_rows=%d target_unchanged=true retained_snapshot=%s snapshot_rows=%d snapshot_sha256=%s recovery_hint=true",
				t.Name(), engineName, resetTarget.Name, failRes.Code, oldDump.TotalRows, filepath.Base(snapshotPath), oldDump.TotalRows, func() string { sum, _ := round2FileDigest(t, snapshotPath); return sum }())

			// 5. Recover the old target rows from the retained safety snapshot
			// with the real restore CLI; the input snapshot remains.
			recoverCmd := fmt.Sprintf("np restore --in <retained snapshot> --db <seeded %s target> --reset", engineName)
			recoverRes := round2RealRunCLI(t, ws, "restore retained snapshot recovery", 6*time.Minute,
				"restore", "--in", snapshotPath, "--db", resetTarget.URL, "--reset")
			round2RealRequireSuccess(t, "restore retained snapshot recovery", recoverRes, "restore completed\n", forbidden)
			round2RealLogRun(t, "snapshot_recovery", recoverCmd, resetTarget.Name, recoverRes)
			recoveredDump := round2RealDumpTarget(t, ctx, resetTarget)
			round2AssertDumpsEqual(t, "migrate-data snapshot recovery "+engineName, smallDump, recoveredDump)
			round2RealRequireSnapshotSet(t, "after migrate-data snapshot recovery", ws.Tmp, snapshotPath)
			round2RealLogDump(t, "snapshot_recovery_result", engineName, resetTarget.Name, recoveredDump)
			t.Logf("CROSS_CLI evidence test=%s engine=%s scenario=migrate_snapshot_recovery_success target_db=%s exit_code=%d recovered_rows=%d total_digest=%s retained_input_snapshot=%s",
				t.Name(), engineName, resetTarget.Name, recoverRes.Code, recoveredDump.TotalRows, recoveredDump.TotalDigest, filepath.Base(snapshotPath))

			// 6. Final --reset migrate-data succeeds, removes its own snapshot,
			// and reproduces all 931 rows and table digests.
			finalCmd := fmt.Sprintf("np migrate-data --from source-931.db --to <seeded %s target> --reset", engineName)
			finalRes := round2RealRunCLI(t, ws, "migrate-data final 931 reset", 6*time.Minute,
				"migrate-data", "--from", largePath, "--to", resetTarget.URL, "--reset")
			round2RealRequireSuccess(t, "migrate-data final 931 reset", finalRes, "data migration completed\n", forbidden)
			round2RealLogRun(t, "migrate_reset_final", finalCmd, resetTarget.Name, finalRes)
			finalDump := round2RealDumpTarget(t, ctx, resetTarget)
			round2RealAssertExpectedCounts(t, "final migrate reset "+engineName, finalDump, round2ExpectedLargeCounts, 931)
			round2AssertDumpsEqual(t, "final migrate reset 931 "+engineName, largeDump, finalDump)
			round2RealRequireSnapshotSet(t, "after final migrate reset", ws.Tmp, snapshotPath)
			round2RealLogDump(t, "migrate_reset_result", engineName, resetTarget.Name, finalDump)
			t.Logf("CROSS_CLI evidence test=%s engine=%s scenario=migrate_reset_final_success target_db=%s exit_code=%d rows=%d total_digest=%s row_and_digest_match=true retained_input_snapshot=%s",
				t.Name(), engineName, resetTarget.Name, finalRes.Code, finalDump.TotalRows, finalDump.TotalDigest, filepath.Base(snapshotPath))
		})
	}

	largeSourceAfter, _ := round2FileDigest(t, largePath)
	smallSourceAfter, _ := round2FileDigest(t, smallPath)
	if largeSourceAfter != largeSourceBefore {
		t.Fatalf("large SQLite source changed during CLI migrate-data tests: before=%s after=%s", largeSourceBefore, largeSourceAfter)
	}
	if smallSourceAfter != smallSourceBefore {
		t.Fatalf("small SQLite source changed during CLI migrate-data tests: before=%s after=%s", smallSourceBefore, smallSourceAfter)
	}
	t.Logf("CROSS_CLI evidence test=%s stage=sources_unchanged large_fixture_sha256=%s small_fixture_sha256=%s", t.Name(), largeSourceAfter, smallSourceAfter)
}
