package dbbackup

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// TestRound2CrossEngine931StrictV2Reset proves the full 931-row, 8-table
// migration for the product backup/restore path: a real SQLite source is
// exported as a strict version 2 archive and imported (with Reset) into fresh
// real SQLite, MySQL and PostgreSQL targets. Before the successful retry, it
// also proves two safety properties on each target: a non-empty target is
// refused without touching old data, and a real database-side insert failure
// after earlier tables were written rolls back every prior write.
func TestRound2CrossEngine931StrictV2Reset(t *testing.T) {
	engines, runtimes := round2IntegrationSetup(t)

	buildCtx, buildCancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer buildCancel()
	sourcePath := cross931BuildSQLiteSource(t, buildCtx)
	sourceDigestBefore := cross931SourceDigest(t, sourcePath)

	sourceHandle, sourceEngine, err := db.OpenDatabaseWithEngine(sourcePath)
	if err != nil {
		t.Fatalf("open cross931 SQLite source for export: %v", err)
	}
	sourceDump := cross931DumpFromHandle(t, buildCtx, sourceHandle, sourceEngine)
	cross931AssertExpected(t, "source", sourceDump)
	cross931LogDump(t, "source", string(sourceEngine), sourceDump)
	var archive bytes.Buffer
	if err := Export(buildCtx, sourceHandle, sourceEngine, &archive); err != nil {
		_ = sourceHandle.Close()
		t.Fatalf("export 931-row SQLite source: %v", err)
	}
	if err := sourceHandle.Close(); err != nil {
		t.Fatalf("close cross931 SQLite source: %v", err)
	}
	if after := cross931SourceDigest(t, sourcePath); after != sourceDigestBefore {
		t.Fatalf("SQLite source changed during export: before=%s after=%s", sourceDigestBefore, after)
	}

	parsed, err := Parse(bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatalf("parse exported 931-row strict archive: %v", err)
	}
	if parsed.Legacy || parsed.Header.Version != backupVersion {
		t.Fatalf("exported 931-row archive legacy=%t version=%d, want strict version %d", parsed.Legacy, parsed.Header.Version, backupVersion)
	}
	archiveBytes := archive.Bytes()
	t.Logf("CROSS931 evidence test=%s stage=strict_export source_engine=%s source_digest=%s archive_bytes=%d header_version=%d legacy=false rows=%d total_digest=%s",
		t.Name(), sourceEngine, sourceDigestBefore, len(archiveBytes), parsed.Header.Version, sourceDump.TotalRows, sourceDump.TotalDigest)

	maxIDs := cross931MaxIDs(sourceDump)

	for _, engine := range engines {
		engine := engine
		t.Run(string(engine), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
			defer cancel()

			target := round2FreshTarget(t, engine, runtimes)
			t.Logf("CROSS931 evidence test=%s engine=%s target_kind=%s product=%s server_version=%q target_id=%s created_db=%s",
				t.Name(), engine, target.Kind, target.Product, target.Version, target.DatabaseID, target.FreshName)

			insertOldTargetRows(t, target.Handle, engine)
			oldDump := cross931DumpFromHandle(t, ctx, target.Handle, engine)
			before := snapshotTarget(t, ctx, target.Handle, engine)
			t.Logf("CROSS931 evidence test=%s engine=%s scenario=old_target_seeded old_rows=%d", t.Name(), engine, oldDump.TotalRows)

			// 1. A non-empty target is refused without Reset and keeps its old data.
			err := Import(ctx, target.Handle, engine, bytes.NewReader(archiveBytes), Options{})
			importErr := assertBackupImportState(t, err, ImportNotCommitted, "target_not_empty")
			assertSnapshotUnchanged(t, "strict v2 non-empty target without reset", before, snapshotTarget(t, ctx, target.Handle, engine))
			t.Logf("CROSS931 evidence test=%s engine=%s scenario=v2_nonempty_refused state=%s stage=%s old_rows=%d target_unchanged=true",
				t.Name(), engine, importErr.State, importErr.Stage, oldDump.TotalRows)

			// 2. A real insert failure on Message (after User/Channel/Option were
			// already written inside the transaction) rolls back all prior writes.
			dropTrigger := round2InstallFailingMessageTrigger(t, target.Handle, engine)
			err = Import(ctx, target.Handle, engine, bytes.NewReader(archiveBytes), Options{Reset: true})
			importErr = assertBackupImportState(t, err, ImportNotCommitted, "insert")
			dropTrigger()
			assertSnapshotUnchanged(t, "strict v2 failed insert after reset", before, snapshotTarget(t, ctx, target.Handle, engine))
			t.Logf("CROSS931 evidence test=%s engine=%s scenario=v2_reset_insert_failure state=%s stage=%s old_rows=%d target_unchanged=true",
				t.Name(), engine, importErr.State, importErr.Stage, oldDump.TotalRows)

			// 3. Retrying with Reset succeeds and reproduces all 931 rows exactly.
			if err := Import(ctx, target.Handle, engine, bytes.NewReader(archiveBytes), Options{Reset: true}); err != nil {
				t.Fatalf("931-row strict v2 import with reset into fresh %s target: %v", engine, err)
			}
			targetDump := cross931DumpFromHandle(t, ctx, target.Handle, engine)
			cross931AssertExpected(t, "target/"+string(engine), targetDump)
			cross931AssertDumpsEqual(t, "931-row strict v2 migration target="+string(engine), sourceDump, targetDump)
			cross931LogDump(t, "target", string(engine), targetDump)
			cross931AssertSequences(t, ctx, target.Handle, engine, maxIDs)
			t.Logf("CROSS931 evidence test=%s engine=%s scenario=v2_reset_retry_success rows=%d total_digest=%s row_and_digest_match=true sequence_match=true",
				t.Name(), engine, targetDump.TotalRows, targetDump.TotalDigest)

			cross931AssertGeneratedIDs(t, ctx, target.Handle, engine, maxIDs)
			assertForeignKeyEnforcement(t, ctx, target.Handle, engine)
			t.Logf("CROSS931 evidence test=%s engine=%s scenario=v2_generated_ids_and_fk generated_id_checks=7 fk_checks=7 status=ok",
				t.Name(), engine)
		})
	}

	if after := cross931SourceDigest(t, sourcePath); after != sourceDigestBefore {
		t.Fatalf("SQLite source changed during cross-engine imports: before=%s after=%s", sourceDigestBefore, after)
	}
	t.Logf("CROSS931 evidence test=%s stage=source_unchanged source_digest=%s", t.Name(), sourceDigestBefore)
}

// TestRound2CrossEngine931LegacyV1 proves the controlled version 1 path on
// the same 931-row, 8-table fixture across real SQLite, MySQL and PostgreSQL
// targets. It verifies default/missing-manifest refusal, the explicit
// allow-legacy+trusted-manifest import into an empty target, full row/digest
// equality, sequence and generated-ID restoration, and refusal to layer a
// legacy import on top of the already populated target.
func TestRound2CrossEngine931LegacyV1(t *testing.T) {
	engines, runtimes := round2IntegrationSetup(t)

	buildCtx, buildCancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer buildCancel()
	sourcePath := cross931BuildSQLiteSource(t, buildCtx)
	sourceDigestBefore := cross931SourceDigest(t, sourcePath)

	sourceHandle, sourceEngine, err := db.OpenDatabaseWithEngine(sourcePath)
	if err != nil {
		t.Fatalf("open cross931 SQLite source for export: %v", err)
	}
	sourceDump := cross931DumpFromHandle(t, buildCtx, sourceHandle, sourceEngine)
	cross931AssertExpected(t, "source", sourceDump)
	cross931LogDump(t, "source", string(sourceEngine), sourceDump)
	var strictArchive bytes.Buffer
	if err := Export(buildCtx, sourceHandle, sourceEngine, &strictArchive); err != nil {
		_ = sourceHandle.Close()
		t.Fatalf("export 931-row SQLite source: %v", err)
	}
	if err := sourceHandle.Close(); err != nil {
		t.Fatalf("close cross931 SQLite source: %v", err)
	}
	if after := cross931SourceDigest(t, sourcePath); after != sourceDigestBefore {
		t.Fatalf("SQLite source changed during export: before=%s after=%s", sourceDigestBefore, after)
	}

	legacyV1 := cross931LegacyV1Archive(t, strictArchive.Bytes())
	manifest := cross931LegacyManifest(t, legacyV1, sourceDump)
	t.Logf("CROSS931 evidence test=%s stage=legacy_v1_prepared source_engine=%s legacy_archive_bytes=%d header_version=1 rows=%d manifest_sha256=%s manifest_tables=8 total_digest=%s",
		t.Name(), sourceEngine, len(legacyV1), sourceDump.TotalRows, manifest.SHA256, sourceDump.TotalDigest)

	maxIDs := cross931MaxIDs(sourceDump)

	for _, engine := range engines {
		engine := engine
		t.Run(string(engine), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
			defer cancel()

			target := round2FreshTarget(t, engine, runtimes)
			t.Logf("CROSS931 evidence test=%s engine=%s target_kind=%s product=%s server_version=%q target_id=%s created_db=%s",
				t.Name(), engine, target.Kind, target.Product, target.Version, target.DatabaseID, target.FreshName)

			emptyBefore := snapshotTarget(t, ctx, target.Handle, engine)

			// 1. Default denial: v1 is refused without explicit permission.
			err := Import(ctx, target.Handle, engine, bytes.NewReader(legacyV1), Options{})
			importErr := assertBackupImportState(t, err, ImportNotCommitted, "legacy")
			assertSnapshotUnchanged(t, "931 v1 without allow-legacy", emptyBefore, snapshotTarget(t, ctx, target.Handle, engine))
			t.Logf("CROSS931 evidence test=%s engine=%s scenario=v1_default_refused state=%s stage=%s target_unchanged=true",
				t.Name(), engine, importErr.State, importErr.Stage)

			// 2. AllowLegacy without the trusted external manifest is insufficient.
			err = Import(ctx, target.Handle, engine, bytes.NewReader(legacyV1), Options{AllowLegacy: true})
			importErr = assertBackupImportState(t, err, ImportNotCommitted, "legacy")
			assertSnapshotUnchanged(t, "931 v1 without trusted manifest", emptyBefore, snapshotTarget(t, ctx, target.Handle, engine))
			t.Logf("CROSS931 evidence test=%s engine=%s scenario=v1_missing_manifest_refused state=%s stage=%s target_unchanged=true",
				t.Name(), engine, importErr.State, importErr.Stage)

			// 3. Controlled v1 import into the empty target reproduces all 931 rows.
			if err := Import(ctx, target.Handle, engine, bytes.NewReader(legacyV1), Options{AllowLegacy: true, LegacyManifest: manifest}); err != nil {
				t.Fatalf("931-row controlled legacy v1 import into empty %s target: %v", engine, err)
			}
			targetDump := cross931DumpFromHandle(t, ctx, target.Handle, engine)
			cross931AssertExpected(t, "target/"+string(engine), targetDump)
			cross931AssertDumpsEqual(t, "931-row legacy v1 migration target="+string(engine), sourceDump, targetDump)
			cross931LogDump(t, "target", string(engine), targetDump)
			cross931AssertSequences(t, ctx, target.Handle, engine, maxIDs)
			t.Logf("CROSS931 evidence test=%s engine=%s scenario=v1_controlled_import_success rows=%d total_digest=%s row_and_digest_match=true sequence_match=true",
				t.Name(), engine, targetDump.TotalRows, targetDump.TotalDigest)

			cross931AssertGeneratedIDs(t, ctx, target.Handle, engine, maxIDs)
			assertForeignKeyEnforcement(t, ctx, target.Handle, engine)
			t.Logf("CROSS931 evidence test=%s engine=%s scenario=v1_generated_ids_and_fk generated_id_checks=7 fk_checks=7 status=ok",
				t.Name(), engine)

			// 4. Once populated, the legacy path refuses to layer on top of data.
			populated := snapshotTarget(t, ctx, target.Handle, engine)
			err = Import(ctx, target.Handle, engine, bytes.NewReader(legacyV1), Options{AllowLegacy: true, LegacyManifest: manifest})
			importErr = assertBackupImportState(t, err, ImportNotCommitted, "legacy_target_nonempty")
			assertSnapshotUnchanged(t, "931 v1 into populated target", populated, snapshotTarget(t, ctx, target.Handle, engine))
			t.Logf("CROSS931 evidence test=%s engine=%s scenario=v1_nonempty_refused state=%s stage=%s rows_before=%d target_unchanged=true",
				t.Name(), engine, importErr.State, importErr.Stage, populated.Inventory["MessageDelivery"])
		})
	}

	if after := cross931SourceDigest(t, sourcePath); after != sourceDigestBefore {
		t.Fatalf("SQLite source changed during cross-engine legacy imports: before=%s after=%s", sourceDigestBefore, after)
	}
	t.Logf("CROSS931 evidence test=%s stage=source_unchanged source_digest=%s", t.Name(), sourceDigestBefore)
}
