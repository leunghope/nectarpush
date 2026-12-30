package dbbackup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// round2IntegrationSetup uses the same DB-01 preflight gate as the existing
// real-database tests: missing variables are a visible skip, NP_REQUIRE_DB_
// INTEGRATION=1 turns them into a hard failure, and every remote target is
// independently identified before any target database is created.
func round2IntegrationSetup(t *testing.T) ([]db.Engine, map[db.Engine]*backupRemoteRuntime) {
	t.Helper()
	plan, err := buildBackupTestPlan(osBackupEnv)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if plan.Skip {
		t.Skipf("%s", plan.SkipReason)
	}
	runtimes := preflightBackupPlan(t, plan)
	return []db.Engine{db.EngineSQLite, db.EngineMySQL, db.EnginePostgres}, runtimes
}

func round2FreshTarget(t *testing.T, engine db.Engine, runtimes map[db.Engine]*backupRemoteRuntime) *backupDBTarget {
	t.Helper()
	if engine == db.EngineSQLite {
		return newBackupSQLiteTarget(t)
	}
	runtime := runtimes[engine]
	if runtime == nil {
		t.Fatalf("expected engine %q was not preflighted", engine)
	}
	return newBackupRemoteTarget(t, runtime)
}

// assertRound2FixtureComplete proves that a successful import reproduced the
// independent fixture rows, sequences and foreign-key enforcement.
func assertRound2FixtureComplete(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) {
	t.Helper()
	assertFixtureRows(t, ctx, handle, engine)
	assertSequencesMatchFixture(t, ctx, handle, engine)
	assertForeignKeyEnforcement(t, ctx, handle, engine)
}

func round2ExtraOptionColumnSQL(engine db.Engine) (add, drop string) {
	switch engine {
	case db.EngineSQLite:
		return `ALTER TABLE "Option" ADD COLUMN "np2_extra" TEXT`,
			`ALTER TABLE "Option" DROP COLUMN "np2_extra"`
	case db.EngineMySQL:
		return "ALTER TABLE `Option` ADD COLUMN `np2_extra` TEXT",
			"ALTER TABLE `Option` DROP COLUMN `np2_extra`"
	default:
		return `ALTER TABLE "Option" ADD COLUMN "np2_extra" TEXT`,
			`ALTER TABLE "Option" DROP COLUMN "np2_extra"`
	}
}

// round2InstallFailingMessageTrigger installs a real database-side failure
// after earlier tables have already been inserted. It proves that a failed
// insert rolls back every prior write, not only the failing row.
func round2InstallFailingMessageTrigger(t *testing.T, handle *sql.DB, engine db.Engine) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var create, drop []string
	switch engine {
	case db.EngineSQLite:
		create = []string{`CREATE TRIGGER np2_fail_message BEFORE INSERT ON "Message" BEGIN SELECT RAISE(ABORT, 'np2 injected insert failure'); END`}
		drop = []string{`DROP TRIGGER IF EXISTS np2_fail_message`}
	case db.EngineMySQL:
		create = []string{"CREATE TRIGGER np2_fail_message BEFORE INSERT ON `Message` FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'np2 injected insert failure'"}
		drop = []string{"DROP TRIGGER IF EXISTS np2_fail_message"}
	case db.EnginePostgres:
		create = []string{
			`CREATE FUNCTION np2_fail_message_fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'np2 injected insert failure' USING ERRCODE = 'P0001'; END; $$`,
			`CREATE TRIGGER np2_fail_message BEFORE INSERT ON "Message" FOR EACH ROW EXECUTE FUNCTION np2_fail_message_fn()`,
		}
		drop = []string{
			`DROP TRIGGER IF EXISTS np2_fail_message ON "Message"`,
			`DROP FUNCTION IF EXISTS np2_fail_message_fn()`,
		}
	default:
		t.Fatalf("unsupported engine %q for failing trigger", engine)
	}
	for _, stmt := range create {
		if _, err := handle.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("install failing %s trigger: %v", engine, err)
		}
	}
	dropped := false
	return func() {
		if dropped {
			return
		}
		dropped = true
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		for _, stmt := range drop {
			if _, err := handle.ExecContext(cleanupCtx, stmt); err != nil {
				t.Logf("drop failing %s trigger: %v", engine, err)
			}
		}
	}
}

// TestRound2NonAtomicImportStates exercises the non-atomic boundaries on
// real SQLite files, MySQL InnoDB databases and PostgreSQL databases. The
// hooks are package-private test hooks; the insert failure and the commit
// outcome changes are real database operations.
func TestRound2NonAtomicImportStates(t *testing.T) {
	engines, runtimes := round2IntegrationSetup(t)
	for _, engine := range engines {
		engine := engine
		t.Run(string(engine), func(t *testing.T) {
			t.Run("invalid_target_schema_rejected_before_writes", func(t *testing.T) {
				target := round2FreshTarget(t, engine, runtimes)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				insertOldTargetRows(t, target.Handle, engine)
				before := snapshotTarget(t, ctx, target.Handle, engine)
				addColumn, dropColumn := round2ExtraOptionColumnSQL(engine)
				if _, err := target.Handle.ExecContext(ctx, addColumn); err != nil {
					t.Fatalf("add unexpected target column: %v", err)
				}
				err := ImportBackup(ctx, target.Handle, engine, fixtureBackup(t), Options{Reset: true})
				importErr := assertBackupImportState(t, err, ImportNotCommitted, "target_schema")
				assertSafeErrorText(t, err.Error())
				if _, err := target.Handle.ExecContext(ctx, dropColumn); err != nil {
					t.Fatalf("remove unexpected target column: %v", err)
				}
				assertSnapshotUnchanged(t, "invalid target schema", before, snapshotTarget(t, ctx, target.Handle, engine))
				t.Logf("DB-01 evidence test=%s engine=%s scenario=invalid_target_schema state=%s stage=%s target_unchanged=true",
					t.Name(), engine, importErr.State, importErr.Stage)
			})

			t.Run("before_commit_failure_preserves_target", func(t *testing.T) {
				target := round2FreshTarget(t, engine, runtimes)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				insertOldTargetRows(t, target.Handle, engine)
				before := snapshotTarget(t, ctx, target.Handle, engine)
				sentinel := errors.New("np2-injected-before-commit-failure")
				saved := importTestHooks
				importTestHooks.beforeCommit = func(context.Context, *sql.Tx, db.Engine) error { return sentinel }
				err := ImportBackup(ctx, target.Handle, engine, fixtureBackup(t), Options{Reset: true})
				importTestHooks = saved
				importErr := assertBackupImportState(t, err, ImportNotCommitted, "before_commit")
				if !errors.Is(err, sentinel) {
					t.Fatalf("before-commit error does not preserve injected cause: %v", err)
				}
				assertSafeErrorText(t, err.Error())
				assertSnapshotUnchanged(t, "before-commit failure", before, snapshotTarget(t, ctx, target.Handle, engine))
				t.Logf("DB-01 evidence test=%s engine=%s scenario=before_commit_failure state=%s stage=%s injected=test_hook target_unchanged=true",
					t.Name(), engine, importErr.State, importErr.Stage)

				if err := ImportBackup(ctx, target.Handle, engine, fixtureBackup(t), Options{Reset: true}); err != nil {
					t.Fatalf("clean retry after before-commit failure: %v", err)
				}
				assertRound2FixtureComplete(t, ctx, target.Handle, engine)
				t.Logf("DB-01 evidence test=%s engine=%s scenario=before_commit_failure_retry state=nil target_fixture_ok=true",
					t.Name(), engine)
			})

			t.Run("insert_failure_after_partial_writes_preserves_target", func(t *testing.T) {
				target := round2FreshTarget(t, engine, runtimes)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				insertOldTargetRows(t, target.Handle, engine)
				before := snapshotTarget(t, ctx, target.Handle, engine)
				dropTrigger := round2InstallFailingMessageTrigger(t, target.Handle, engine)
				defer dropTrigger()

				err := ImportBackup(ctx, target.Handle, engine, fixtureBackup(t), Options{Reset: true})
				importErr := assertBackupImportState(t, err, ImportNotCommitted, "insert")
				assertSafeErrorText(t, err.Error())
				assertSnapshotUnchanged(t, "partial insert failure", before, snapshotTarget(t, ctx, target.Handle, engine))
				t.Logf("DB-01 evidence test=%s engine=%s scenario=insert_failure state=%s stage=%s injected=real_db_trigger target_unchanged=true",
					t.Name(), engine, importErr.State, importErr.Stage)
				dropTrigger()

				if err := ImportBackup(ctx, target.Handle, engine, fixtureBackup(t), Options{Reset: true}); err != nil {
					t.Fatalf("clean retry after partial insert failure: %v", err)
				}
				assertRound2FixtureComplete(t, ctx, target.Handle, engine)
				t.Logf("DB-01 evidence test=%s engine=%s scenario=insert_failure_retry state=nil target_fixture_ok=true",
					t.Name(), engine)
			})

			t.Run("commit_error_after_real_commit_reports_commit_unknown_and_recovers", func(t *testing.T) {
				target := round2FreshTarget(t, engine, runtimes)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				insertOldTargetRows(t, target.Handle, engine)
				sentinel := errors.New("np2-injected-commit-outcome-unknown")
				saved := importTestHooks
				importTestHooks.commitTx = func(ctx context.Context, tx *sql.Tx) error {
					if err := tx.Commit(); err != nil {
						return err
					}
					return sentinel
				}
				err := ImportBackup(ctx, target.Handle, engine, fixtureBackup(t), Options{Reset: true})
				importTestHooks = saved
				importErr := assertBackupImportState(t, err, ImportCommitUnknown, "commit")
				if !errors.Is(err, sentinel) {
					t.Fatalf("commit-unknown error does not preserve injected cause: %v", err)
				}
				assertSafeErrorText(t, err.Error())
				if !strings.Contains(err.Error(), "outcome is unknown") {
					t.Fatalf("commit-unknown error does not state unknown outcome: %v", err)
				}
				if strings.Contains(err.Error(), "was not imported") {
					t.Fatalf("commit-unknown error falsely claims no import: %v", err)
				}

				// The transaction actually committed before the injected error:
				// the new fixture rows must be present even though the caller was
				// told the outcome is unknown.
				assertFixtureRows(t, ctx, target.Handle, engine)
				if engine == db.EngineMySQL {
					preSync := readSequenceSnapshot(t, ctx, target.Handle, engine)
					if preSync["EmailCode"].NextID != 401 || preSync["OAuthBinding"].NextID != 501 {
						t.Fatalf("expected skipped post-commit MySQL AUTO_INCREMENT sync to leave old counters 401/501, got EmailCode=%+v OAuthBinding=%+v",
							preSync["EmailCode"], preSync["OAuthBinding"])
					}
					t.Logf("DB-01 evidence test=%s engine=%s scenario=commit_unknown_after_real_commit state=%s stage=%s data_committed=true pre_sync_emailcode_next=401 pre_sync_oauthbinding_next=501",
						t.Name(), engine, importErr.State, importErr.Stage)
				} else {
					assertSequencesMatchFixture(t, ctx, target.Handle, engine)
					t.Logf("DB-01 evidence test=%s engine=%s scenario=commit_unknown_after_real_commit state=%s stage=%s data_committed=true transactional_sequences_aligned=true",
						t.Name(), engine, importErr.State, importErr.Stage)
				}

				if err := SyncSequences(ctx, target.Handle, engine); err != nil {
					t.Fatalf("SyncSequences recovery after commit_unknown: %v", err)
				}
				assertSequencesMatchFixture(t, ctx, target.Handle, engine)
				assertGeneratedIDsAfterFixture(t, ctx, target.Handle, engine)
				assertForeignKeyEnforcement(t, ctx, target.Handle, engine)
				t.Logf("DB-01 evidence test=%s engine=%s scenario=commit_unknown_recovery state=recovered sync_idempotent=true next_ids_ok=true fk_enforced=true",
					t.Name(), engine)
			})

			t.Run("commit_error_after_rollback_reports_commit_unknown", func(t *testing.T) {
				target := round2FreshTarget(t, engine, runtimes)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				insertOldTargetRows(t, target.Handle, engine)
				before := snapshotTarget(t, ctx, target.Handle, engine)
				sentinel := errors.New("np2-injected-commit-outcome-unknown-after-rollback")
				saved := importTestHooks
				importTestHooks.commitTx = func(ctx context.Context, tx *sql.Tx) error {
					if err := tx.Rollback(); err != nil {
						return err
					}
					return sentinel
				}
				err := ImportBackup(ctx, target.Handle, engine, fixtureBackup(t), Options{Reset: true})
				importTestHooks = saved
				importErr := assertBackupImportState(t, err, ImportCommitUnknown, "commit")
				if !errors.Is(err, sentinel) {
					t.Fatalf("commit-unknown error does not preserve injected cause: %v", err)
				}
				assertSafeErrorText(t, err.Error())
				if !strings.Contains(err.Error(), "outcome is unknown") {
					t.Fatalf("commit-unknown error does not state unknown outcome: %v", err)
				}
				assertOldTargetRows(t, ctx, target.Handle, engine)

				if engine == db.EngineMySQL {
					drifted := readSequenceSnapshot(t, ctx, target.Handle, engine)
					t.Logf("DB-01 evidence test=%s engine=%s scenario=commit_unknown_after_rollback mysql_auto_increment_after_rollback_user=%d emailcode=%d data_rolled_back=true",
						t.Name(), engine, drifted["User"].NextID, drifted["EmailCode"].NextID)
					if err := SyncSequences(ctx, target.Handle, engine); err != nil {
						t.Fatalf("SyncSequences recovery after rolled-back MySQL transaction: %v", err)
					}
				}
				assertSnapshotUnchanged(t, "commit error after rollback", before, snapshotTarget(t, ctx, target.Handle, engine))
				t.Logf("DB-01 evidence test=%s engine=%s scenario=commit_unknown_after_rollback state=%s stage=%s old_data_preserved=true sequence_state_restored=true",
					t.Name(), engine, importErr.State, importErr.Stage)
			})

			t.Run("rollback_failure_reports_unknown_and_preserves_cause", func(t *testing.T) {
				target := round2FreshTarget(t, engine, runtimes)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				insertOldTargetRows(t, target.Handle, engine)
				before := snapshotTarget(t, ctx, target.Handle, engine)
				beforeSentinel := errors.New("np2-injected-before-commit-failure")
				rollbackSentinel := errors.New("np2-injected-rollback-failure")
				saved := importTestHooks
				importTestHooks.beforeCommit = func(context.Context, *sql.Tx, db.Engine) error { return beforeSentinel }
				importTestHooks.rollbackTx = func(tx *sql.Tx) error {
					if err := tx.Rollback(); err != nil {
						return err
					}
					return rollbackSentinel
				}
				err := ImportBackup(ctx, target.Handle, engine, fixtureBackup(t), Options{Reset: true})
				importTestHooks = saved
				importErr := assertBackupImportState(t, err, ImportCommitUnknown, "before_commit")
				if !errors.Is(err, beforeSentinel) {
					t.Fatalf("rollback-failure path lost original cause: %v", err)
				}
				assertSafeErrorText(t, err.Error())
				if !strings.Contains(err.Error(), "rollback also failed") || !strings.Contains(err.Error(), "unknown") {
					t.Fatalf("rollback-failure message does not disclose rollback failure/unknown state: %v", err)
				}
				if strings.Contains(err.Error(), "was not imported") {
					t.Fatalf("rollback-failure message falsely claims clean rollback: %v", err)
				}
				assertOldTargetRows(t, ctx, target.Handle, engine)
				if engine == db.EngineMySQL {
					if err := SyncSequences(ctx, target.Handle, engine); err != nil {
						t.Fatalf("SyncSequences recovery after rollback failure: %v", err)
					}
				}
				assertSnapshotUnchanged(t, "rollback failure", before, snapshotTarget(t, ctx, target.Handle, engine))
				t.Logf("DB-01 evidence test=%s engine=%s scenario=rollback_failure state=%s stage=%s original_cause_preserved=true conservative_unknown=true old_data_preserved=true",
					t.Name(), engine, importErr.State, importErr.Stage)
			})

			if engine == db.EngineMySQL {
				t.Run("mysql_post_commit_alter_failure_reports_committed_incomplete", func(t *testing.T) {
					target := round2FreshTarget(t, engine, runtimes)
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
					defer cancel()
					insertOldTargetRows(t, target.Handle, engine)
					sentinel := errors.New("np2-injected-mysql-auto-increment-failure")
					saved := importTestHooks
					importTestHooks.beforeMySQLAlter = func(ctx context.Context, handle *sql.DB, table string) error {
						if table == "EmailCode" {
							return sentinel
						}
						return nil
					}
					err := ImportBackup(ctx, target.Handle, engine, fixtureBackup(t), Options{Reset: true})
					importTestHooks = saved
					importErr := assertBackupImportState(t, err, ImportCommittedIncomplete, "mysql_auto_increment:EmailCode")
					if !errors.Is(err, sentinel) {
						t.Fatalf("committed-incomplete error does not preserve injected cause: %v", err)
					}
					assertSafeErrorText(t, err.Error())
					if !strings.Contains(err.Error(), "committed") || strings.Contains(err.Error(), "was not imported") {
						t.Fatalf("committed-incomplete error text misreports commit state: %v", err)
					}

					// Data is fully committed while the remaining tables still
					// have stale old AUTO_INCREMENT counters.
					assertFixtureRows(t, ctx, target.Handle, engine)
					preSync := readSequenceSnapshot(t, ctx, target.Handle, engine)
					if preSync["EmailCode"].NextID != 401 || preSync["OAuthBinding"].NextID != 501 {
						t.Fatalf("expected unsynchronized MySQL counters EmailCode=401 OAuthBinding=501, got %+v / %+v",
							preSync["EmailCode"], preSync["OAuthBinding"])
					}
					t.Logf("DB-01 evidence test=%s engine=%s scenario=mysql_post_commit_alter_failure state=%s stage=%s data_committed=true stale_emailcode_next=401 stale_oauthbinding_next=501",
						t.Name(), engine, importErr.State, importErr.Stage)

					if err := SyncSequences(ctx, target.Handle, engine); err != nil {
						t.Fatalf("SyncSequences recovery after committed_incomplete: %v", err)
					}
					assertSequencesMatchFixture(t, ctx, target.Handle, engine)
					assertGeneratedIDsAfterFixture(t, ctx, target.Handle, engine)
					assertForeignKeyEnforcement(t, ctx, target.Handle, engine)
					t.Logf("DB-01 evidence test=%s engine=%s scenario=mysql_committed_incomplete_recovery state=recovered sync_repeatable=true next_ids_ok=true fk_enforced=true",
						t.Name(), engine)
				})
			}
		})
	}
}

// TestRound2ExportRejectsInvalidSourceOnRealEngines proves that Export
// validates both schema and data before writing a single archive byte on real
// SQLite, MySQL and PostgreSQL databases.
func TestRound2ExportRejectsInvalidSourceOnRealEngines(t *testing.T) {
	engines, runtimes := round2IntegrationSetup(t)
	for _, engine := range engines {
		engine := engine
		t.Run(string(engine), func(t *testing.T) {
			target := round2FreshTarget(t, engine, runtimes)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			insertOldTargetRows(t, target.Handle, engine)
			var corruptSQL string
			switch engine {
			case db.EngineSQLite:
				// SQLite dynamic typing accepts a non-numeric text value in an
				// INTEGER timestamp column; Export must reject it.
				corruptSQL = `UPDATE "User" SET "createdAt" = 'not-an-integer' WHERE "id" = 100`
			case db.EngineMySQL:
				// TINYINT(1) accepts 2; the contract only allows 0/1 or bool.
				corruptSQL = "UPDATE `User` SET `mustChangePassword` = 2 WHERE `id` = 100"
			case db.EnginePostgres:
				// Structurally invalid source schema: missing contract column.
				corruptSQL = `ALTER TABLE "Option" DROP COLUMN "value"`
			}
			if _, err := target.Handle.ExecContext(ctx, corruptSQL); err != nil {
				t.Fatalf("inject invalid source for %s: %v", engine, err)
			}
			var buf bytes.Buffer
			err := Export(ctx, target.Handle, engine, &buf)
			if err == nil {
				t.Fatalf("Export accepted invalid %s source and wrote %d archive bytes", engine, buf.Len())
			}
			if buf.Len() != 0 {
				t.Fatalf("Export wrote %d bytes before rejecting invalid %s source", buf.Len(), engine)
			}
			assertSafeErrorText(t, err.Error())
			t.Logf("DB-01 evidence test=%s engine=%s scenario=export_invalid_source rejected=true archive_bytes=0 error=%q",
				t.Name(), engine, err.Error())
		})
	}
}
