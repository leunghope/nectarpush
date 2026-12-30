package dbbackup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// legacyV1Archive is a complete eight-table version 1 archive without a
// footer, the only old-format shape the controlled legacy policy allows.
func legacyV1Archive(t *testing.T) []byte {
	t.Helper()
	objects := archiveObjectsNoFooter(t)
	objects[0]["version"] = json.Number("1")
	return marshalArchiveObjects(t, objects)
}

// truncatedLegacyV1Archive is a v1 archive cut before the final table. It
// must be rejected by Parse even when legacy import and reset are requested:
// no v1 archive may be used to reset a non-empty target.
func truncatedLegacyV1Archive(t *testing.T) []byte {
	t.Helper()
	objects := archiveObjectsNoFooter(t)
	objects[0]["version"] = json.Number("1")
	cut := tableObjectIndexIn(t, objects, "MessageDelivery")
	return marshalArchiveObjects(t, objects[:cut])
}

// truncatedLegacyV1LastRowArchive removes the final complete row record from
// a valid v1 archive. The result is still syntactically valid v1 (all eight
// tables are present and the remaining references close), so only the
// trusted external manifest can detect the missing row.
func truncatedLegacyV1LastRowArchive(t *testing.T) []byte {
	t.Helper()
	full := legacyV1Archive(t)
	lines := bytes.Split(full, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	if len(lines) < 2 {
		t.Fatal("legacy v1 archive has too few lines to truncate the last row")
	}
	return append(bytes.Join(lines[:len(lines)-1], []byte("\n")), '\n')
}

func legacyTableRowCounts() map[string]int {
	counts := make(map[string]int, len(appTables))
	for _, table := range appTables {
		counts[table] = len(fixtureRowsByTable()[table])
	}
	return counts
}

func legacyManifestForArchive(t *testing.T, archive []byte, tableRows map[string]int) *LegacyManifest {
	t.Helper()
	sum := sha256.Sum256(archive)
	rows := make(map[string]int, len(tableRows))
	for table, count := range tableRows {
		rows[table] = count
	}
	return &LegacyManifest{
		Format:    LegacyManifestFormat,
		SHA256:    hex.EncodeToString(sum[:]),
		TableRows: rows,
	}
}

// runLegacyV1ImportGateScenario exercises the legacy policy on an empty fresh
// target and then on the populated target after the one accepted legacy
// import. Every rejected path must leave the target observably unchanged.
func runLegacyV1ImportGateScenario(t *testing.T, ctx context.Context, target *backupDBTarget) {
	t.Helper()
	handle := target.Handle
	engine := target.Engine
	fullV1 := legacyV1Archive(t)
	truncated := truncatedLegacyV1Archive(t)
	truncatedLastRow := truncatedLegacyV1LastRowArchive(t)
	fullManifest := legacyManifestForArchive(t, fullV1, legacyTableRowCounts())
	truncatedLastRowOldCounts := legacyTableRowCounts()
	truncatedLastRowOldCounts["MessageDelivery"]--
	truncatedWithFullManifest := fullManifest
	truncatedWithRecomputedSHAOldCounts := legacyManifestForArchive(t, truncatedLastRow, legacyTableRowCounts())
	before := snapshotTarget(t, ctx, handle, engine)

	// 1. Truncated v1, even with AllowLegacy+Reset, must fail in Parse before
	// the target is touched (and never behave like a reset source).
	err := Import(ctx, handle, engine, bytes.NewReader(truncated), Options{AllowLegacy: true, Reset: true})
	importErr := assertBackupImportState(t, err, ImportNotCommitted, "parse")
	if !strings.Contains(importErr.Error(), "truncated version 1 backup") {
		t.Fatalf("truncated v1 error = %v, want truncation diagnostic", err)
	}
	assertSafeErrorText(t, err.Error())
	assertSnapshotUnchanged(t, "truncated v1 with allow-legacy+reset", before, snapshotTarget(t, ctx, handle, engine))
	t.Logf("DB-01 evidence test=%s engine=%s scenario=truncated_v1_reset state=%s stage=%s exit_rejected=true target_unchanged=true",
		t.Name(), engine, ImportNotCommitted, importErr.Stage)

	// 1b. A v1 archive truncated at a complete record boundary (its final row
	// removed) is still parseable v1, so the trusted manifest must reject it.
	parsedTruncated, parseErr := Parse(bytes.NewReader(truncatedLastRow))
	if parseErr != nil {
		t.Fatalf("complete-record-boundary truncated v1 should parse but fail the manifest gate: %v", parseErr)
	}
	if parsedTruncated.LegacySHA256 == fullManifest.SHA256 {
		t.Fatal("truncated v1 archive unexpectedly has the full archive sha256")
	}
	if len(parsedTruncated.Rows["MessageDelivery"]) != truncatedLastRowOldCounts["MessageDelivery"] {
		t.Fatalf("truncated v1 MessageDelivery rows = %d, want %d", len(parsedTruncated.Rows["MessageDelivery"]), truncatedLastRowOldCounts["MessageDelivery"])
	}
	err = Import(ctx, handle, engine, bytes.NewReader(truncatedLastRow), Options{AllowLegacy: true, LegacyManifest: truncatedWithFullManifest})
	importErr = assertBackupImportState(t, err, ImportNotCommitted, "legacy_manifest")
	if !strings.Contains(err.Error(), "sha256 does not match") {
		t.Fatalf("truncated v1 with original manifest error = %v, want sha256 mismatch", err)
	}
	assertSafeErrorText(t, err.Error())
	assertSnapshotUnchanged(t, "complete-record-boundary truncated v1 with original manifest", before, snapshotTarget(t, ctx, handle, engine))
	t.Logf("DB-01 evidence test=%s engine=%s scenario=truncated_last_row_full_manifest_rejected state=%s stage=%s exit_rejected=true target_unchanged=true",
		t.Name(), engine, ImportNotCommitted, importErr.Stage)

	// 1c. Recomputing the file sha256 for the truncated file while keeping the
	// trusted original row counts still must fail the manifest gate.
	err = Import(ctx, handle, engine, bytes.NewReader(truncatedLastRow), Options{AllowLegacy: true, LegacyManifest: truncatedWithRecomputedSHAOldCounts})
	importErr = assertBackupImportState(t, err, ImportNotCommitted, "legacy_manifest")
	if !strings.Contains(err.Error(), "row count mismatch") {
		t.Fatalf("truncated v1 with recomputed sha and original counts error = %v, want row count mismatch", err)
	}
	assertSafeErrorText(t, err.Error())
	assertSnapshotUnchanged(t, "truncated v1 with recomputed sha and original row counts", before, snapshotTarget(t, ctx, handle, engine))
	t.Logf("DB-01 evidence test=%s engine=%s scenario=truncated_last_row_recomputed_sha_old_counts_rejected state=%s stage=%s exit_rejected=true target_unchanged=true",
		t.Name(), engine, ImportNotCommitted, importErr.Stage)

	// 2. Full v1 without explicit legacy permission must be refused.
	err = Import(ctx, handle, engine, bytes.NewReader(fullV1), Options{LegacyManifest: fullManifest})
	importErr = assertBackupImportState(t, err, ImportNotCommitted, "legacy")
	if !strings.Contains(err.Error(), "allow-legacy") {
		t.Fatalf("default legacy rejection = %v, want allow-legacy guidance", err)
	}
	assertSafeErrorText(t, err.Error())
	assertSnapshotUnchanged(t, "v1 without allow-legacy", before, snapshotTarget(t, ctx, handle, engine))
	t.Logf("DB-01 evidence test=%s engine=%s scenario=v1_default_rejected state=%s stage=%s exit_rejected=true target_unchanged=true",
		t.Name(), engine, ImportNotCommitted, importErr.Stage)

	// 2b. AllowLegacy without the trusted external manifest is insufficient.
	err = Import(ctx, handle, engine, bytes.NewReader(fullV1), Options{AllowLegacy: true})
	importErr = assertBackupImportState(t, err, ImportNotCommitted, "legacy")
	if !strings.Contains(err.Error(), "trusted external legacy manifest") {
		t.Fatalf("legacy without manifest rejection = %v, want trusted manifest guidance", err)
	}
	assertSafeErrorText(t, err.Error())
	assertSnapshotUnchanged(t, "v1 with allow-legacy but no manifest", before, snapshotTarget(t, ctx, handle, engine))
	t.Logf("DB-01 evidence test=%s engine=%s scenario=v1_missing_manifest_rejected state=%s stage=%s exit_rejected=true target_unchanged=true",
		t.Name(), engine, ImportNotCommitted, importErr.Stage)

	// 3. Full v1 combined with reset must be refused even when legacy import
	// is explicitly allowed and a matching manifest is provided.
	err = Import(ctx, handle, engine, bytes.NewReader(fullV1), Options{AllowLegacy: true, Reset: true, LegacyManifest: fullManifest})
	importErr = assertBackupImportState(t, err, ImportNotCommitted, "legacy")
	if !strings.Contains(err.Error(), "cannot be combined with reset") {
		t.Fatalf("legacy+reset rejection = %v, want reset refusal", err)
	}
	assertSafeErrorText(t, err.Error())
	assertSnapshotUnchanged(t, "v1 with allow-legacy+reset", before, snapshotTarget(t, ctx, handle, engine))
	t.Logf("DB-01 evidence test=%s engine=%s scenario=v1_reset_rejected state=%s stage=%s exit_rejected=true target_unchanged=true",
		t.Name(), engine, ImportNotCommitted, importErr.Stage)

	// 4. The explicit controlled path: AllowLegacy on a completely empty
	// target with a matching trusted manifest (and without reset) succeeds and
	// reproduces the fixture exactly.
	if err := Import(ctx, handle, engine, bytes.NewReader(fullV1), Options{AllowLegacy: true, LegacyManifest: legacyManifestForArchive(t, fullV1, legacyTableRowCounts())}); err != nil {
		t.Fatalf("controlled legacy v1 import into empty target: %v", err)
	}
	assertRound2FixtureComplete(t, ctx, handle, engine)
	afterFixture := snapshotTarget(t, ctx, handle, engine)
	t.Logf("DB-01 evidence test=%s engine=%s scenario=v1_controlled_import state=nil exit_rejected=false target_fixture_ok=true", t.Name(), engine)

	// 5. Once non-empty, the legacy path refuses staging on top of data.
	err = Import(ctx, handle, engine, bytes.NewReader(fullV1), Options{AllowLegacy: true, LegacyManifest: legacyManifestForArchive(t, fullV1, legacyTableRowCounts())})
	importErr = assertBackupImportState(t, err, ImportNotCommitted, "legacy_target_nonempty")
	if !strings.Contains(err.Error(), "requires an empty target") {
		t.Fatalf("non-empty legacy rejection = %v, want empty-target requirement", err)
	}
	assertSafeErrorText(t, err.Error())
	assertSnapshotUnchanged(t, "v1 into non-empty target", afterFixture, snapshotTarget(t, ctx, handle, engine))
	t.Logf("DB-01 evidence test=%s engine=%s scenario=v1_nonempty_rejected state=%s stage=%s exit_rejected=true target_unchanged=true",
		t.Name(), engine, ImportNotCommitted, importErr.Stage)
}

// TestLegacyV1ImportGate covers the v1 controlled-import gate on a real
// SQLite file without requiring external database environment variables.
func TestLegacyV1ImportGate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	handle := openMigratedSQLiteForStrictTest(t)
	target := &backupDBTarget{
		Engine:     db.EngineSQLite,
		Expected:   "sqlite",
		Product:    "sqlite",
		DatabaseID: "strict-sqlite",
		Kind:       "strict_sqlite_file",
		Handle:     handle,
	}
	runLegacyV1ImportGateScenario(t, ctx, target)
}

// TestLegacyV1ImportGateAcrossEngines runs the same gate on SQLite, MySQL
// and PostgreSQL fresh targets when the DB-01 environment is configured.
func TestLegacyV1ImportGateAcrossEngines(t *testing.T) {
	engines, runtimes := round2IntegrationSetup(t)
	for _, engine := range engines {
		engine := engine
		t.Run(string(engine), func(t *testing.T) {
			target := round2FreshTarget(t, engine, runtimes)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			runLegacyV1ImportGateScenario(t, ctx, target)
		})
	}
}
