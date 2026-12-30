package dbbackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// importTestHooks are nil in production; round-2 real-database tests use them
// to observe/inject failures at the non-atomic boundaries (before commit,
// commit outcome, post-commit MySQL ALTER, rollback failure). They are package
// private so no production caller can enable them.
var importTestHooks struct {
	beforeCommit     func(ctx context.Context, tx *sql.Tx, engine db.Engine) error
	commitTx         func(ctx context.Context, tx *sql.Tx) error
	rollbackTx       func(tx *sql.Tx) error
	beforeMySQLAlter func(ctx context.Context, handle *sql.DB, table string) error
}

// Import parses a backup stream and imports it into the target. It is the
// Parse + ImportBackup combination kept for existing callers.
func Import(ctx context.Context, handle *sql.DB, engine db.Engine, r io.Reader, opts Options) error {
	if r == nil {
		return &ImportError{State: ImportNotCommitted, Stage: "parse", Err: errors.New("backup reader is nil")}
	}
	backup, err := Parse(r)
	if err != nil {
		return &ImportError{State: ImportNotCommitted, Stage: "parse", Err: err}
	}
	return ImportBackup(ctx, handle, engine, backup, opts)
}

// ImportBackup imports an already parsed and validated backup. The caller MUST
// have run ApplyMigrations; ImportBackup verifies the eight-table target schema
// but never creates or migrates it.
//
// Version 1 archives are accepted only when opts.AllowLegacy is true, a
// trusted external opts.LegacyManifest matches the archive's exact raw-byte
// SHA-256 and every table's row count, opts.Reset is false, and the target is
// empty. All of those checks happen before the import transaction begins.
func ImportBackup(ctx context.Context, handle *sql.DB, engine db.Engine, backup *Backup, opts Options) error {
	if ctx == nil {
		return &ImportError{State: ImportNotCommitted, Stage: "input", Err: errors.New("nil context")}
	}
	if handle == nil {
		return &ImportError{State: ImportNotCommitted, Stage: "input", Err: errors.New("nil database handle")}
	}
	if backup == nil {
		return &ImportError{State: ImportNotCommitted, Stage: "validation", Err: errors.New("nil backup")}
	}
	if err := validateEngine(engine); err != nil {
		return &ImportError{State: ImportNotCommitted, Stage: "input", Err: err}
	}
	if err := validateBackup(backup); err != nil {
		return &ImportError{State: ImportNotCommitted, Stage: "validation", Err: err}
	}
	if backup.Legacy {
		if !opts.AllowLegacy {
			return &ImportError{
				State: ImportNotCommitted,
				Stage: "legacy",
				Err:   errors.New("legacy version 1 backups are incomplete by design and require the explicit allow-legacy option"),
			}
		}
		if opts.LegacyManifest == nil {
			return &ImportError{
				State: ImportNotCommitted,
				Stage: "legacy",
				Err:   errors.New("legacy version 1 backups require a trusted external legacy manifest; allow-legacy alone is not sufficient"),
			}
		}
		if opts.Reset {
			return &ImportError{
				State: ImportNotCommitted,
				Stage: "legacy",
				Err:   errors.New("legacy version 1 backups cannot be combined with reset; only an empty target without reset is accepted"),
			}
		}
		if err := ValidateLegacyManifest(backup, opts.LegacyManifest); err != nil {
			return &ImportError{
				State: ImportNotCommitted,
				Stage: "legacy_manifest",
				Err:   err,
			}
		}
	}
	return importValidated(ctx, handle, engine, backup, opts)
}

func importValidated(ctx context.Context, handle *sql.DB, engine db.Engine, backup *Backup, opts Options) error {
	tx, err := handle.BeginTx(ctx, nil)
	if err != nil {
		return &ImportError{
			State: ImportNotCommitted,
			Stage: "begin",
			Err:   withSafeCause("could not begin the import transaction", err),
		}
	}

	// MySQL InnoDB AUTO_INCREMENT is not transactional: a rolled-back insert
	// can still advance the counter. Capture the pre-import counters so a
	// successful rollback can restore them as well.
	var mysqlCounters map[string]uint64
	if engine == db.EngineMySQL {
		mysqlCounters = captureMySQLAutoIncrement(ctx, tx)
	}

	fail := func(stage string, cause error) error {
		rbErr := rollbackTx(tx)
		if rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			// We cannot claim the target rolled back. Keep the original error
			// reachable but report commit_unknown conservatively.
			return &ImportError{
				State: ImportCommitUnknown,
				Stage: stage,
				Err:   &rollbackFailure{cause: cause, rollback: rbErr},
			}
		}
		if engine == db.EngineMySQL && len(mysqlCounters) > 0 {
			if restoreErr := restoreMySQLAutoIncrement(handle, mysqlCounters); restoreErr != nil {
				return &ImportError{
					State: ImportNotCommitted,
					Stage: stage,
					Err:   &rollbackRestoreFailure{cause: cause, restore: restoreErr},
				}
			}
		}
		return &ImportError{State: ImportNotCommitted, Stage: stage, Err: cause}
	}

	// Target structure must exactly match the contract BEFORE any write.
	if err := validateSchema(ctx, tx, engine, true); err != nil {
		return fail("target_schema", err)
	}

	if backup.Legacy {
		inventory, invErr := inventoryOn(ctx, tx, engine)
		if invErr != nil {
			return fail("target_inventory", invErr)
		}
		if nonEmpty := nonEmptyTables(inventory); len(nonEmpty) > 0 {
			return fail("legacy_target_nonempty", fmt.Errorf(
				"legacy version 1 backup requires an empty target; existing rows were found in table(s) %s",
				strings.Join(nonEmpty, ", ")))
		}
	} else if opts.Reset {
		if err := deleteAllTables(ctx, tx, engine); err != nil {
			return fail("reset", err)
		}
	} else {
		inventory, invErr := inventoryOn(ctx, tx, engine)
		if invErr != nil {
			return fail("target_inventory", invErr)
		}
		if nonEmpty := nonEmptyTables(inventory); len(nonEmpty) > 0 {
			return fail("target_not_empty", fmt.Errorf(
				"target tables are not empty (table(s) %s); rerun with reset to replace existing data",
				strings.Join(nonEmpty, ", ")))
		}
	}

	if err := insertRows(ctx, tx, engine, backup); err != nil {
		return fail("insert", err)
	}
	if err := verifyRowCounts(ctx, tx, engine, backup); err != nil {
		return fail("verify", err)
	}
	// Equivalent of PRAGMA foreign_key_check for every engine: the insert
	// path already validated referential closure in Go, this re-checks the
	// persisted rows through the database inside the transaction.
	if err := verifyImportedForeignKeys(ctx, tx, engine); err != nil {
		return fail("verify", err)
	}

	// SQLite sequence updates and PostgreSQL ALTER SEQUENCE RESTART are
	// transactional, so no sequence is ever advanced before commit without
	// being undone on rollback. PostgreSQL setval/nextval are NOT
	// transaction-safe (they survive ROLLBACK), which is why this path uses
	// ALTER SEQUENCE exclusively.
	switch engine {
	case db.EngineSQLite:
		if err := syncSequencesSQLiteTx(ctx, tx); err != nil {
			return fail("sqlite_sequence", err)
		}
	case db.EnginePostgres:
		if err := syncSequencesPostgresTx(ctx, tx); err != nil {
			return fail("postgres_sequence", err)
		}
	}

	if importTestHooks.beforeCommit != nil {
		if err := importTestHooks.beforeCommit(ctx, tx, engine); err != nil {
			return fail("before_commit", withSafeCause("import was interrupted before commit", err))
		}
	}

	commit := tx.Commit
	if importTestHooks.commitTx != nil {
		commit = func() error { return importTestHooks.commitTx(ctx, tx) }
	}
	if err := commit(); err != nil {
		// Never assume success or rollback here: the commit outcome is unknown.
		return &ImportError{
			State: ImportCommitUnknown,
			Stage: "commit",
			Err:   withSafeCause("commit did not complete; the transaction outcome is unknown", err),
		}
	}

	if engine == db.EngineMySQL {
		for _, table := range autoIncrementTables {
			if importTestHooks.beforeMySQLAlter != nil {
				if hookErr := importTestHooks.beforeMySQLAlter(ctx, handle, table); hookErr != nil {
					return committedIncompleteError(table, withSafeCause("MySQL AUTO_INCREMENT synchronization was interrupted", hookErr))
				}
			}
			if err := syncMySQLTableAutoIncrement(ctx, handle, table); err != nil {
				return committedIncompleteError(table, err)
			}
		}
	}
	return nil
}

func committedIncompleteError(table string, cause error) *ImportError {
	return &ImportError{
		State: ImportCommittedIncomplete,
		Stage: "mysql_auto_increment:" + table,
		Err: withSafeCause(fmt.Sprintf(
			"backup data was committed and old data was replaced, but MySQL AUTO_INCREMENT synchronization failed for table %s; rerun sequence synchronization (SyncSequences) before creating new rows",
			table), cause),
	}
}

func rollbackTx(tx *sql.Tx) error {
	if importTestHooks.rollbackTx != nil {
		return importTestHooks.rollbackTx(tx)
	}
	return tx.Rollback()
}

// rollbackRestoreFailure preserves the original cause and reports that a
// post-rollback AUTO_INCREMENT restoration did not complete.
type rollbackRestoreFailure struct {
	cause   error
	restore error
}

func (e *rollbackRestoreFailure) Error() string {
	return e.cause.Error() + "; data was rolled back but restoring MySQL AUTO_INCREMENT counters failed: " + e.restore.Error()
}

func (e *rollbackRestoreFailure) Unwrap() error { return e.cause }

func nonEmptyTables(inventory map[string]int64) []string {
	var tables []string
	for _, table := range appTables {
		if inventory[table] > 0 {
			tables = append(tables, table)
		}
	}
	return tables
}

func deleteAllTables(ctx context.Context, tx *sql.Tx, engine db.Engine) error {
	// Reverse dependency order: children before parents.
	for i := len(appTables) - 1; i >= 0; i-- {
		table := appTables[i]
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+quoteIdent(engine, table)); err != nil {
			return withSafeCause(fmt.Sprintf("could not clear table %s before import", table), err)
		}
	}
	return nil
}

func insertRows(ctx context.Context, tx *sql.Tx, engine db.Engine, backup *Backup) error {
	for _, table := range appTables {
		rows := backup.Rows[table]
		columns := tableColumns[table]
		var query strings.Builder
		query.WriteString("INSERT INTO ")
		query.WriteString(quoteIdent(engine, table))
		query.WriteString(" (")
		for i, column := range columns {
			if i > 0 {
				query.WriteString(", ")
			}
			query.WriteString(quoteIdent(engine, column))
		}
		query.WriteString(") VALUES (")
		for i := range columns {
			if i > 0 {
				query.WriteString(", ")
			}
			query.WriteString(placeholder(engine, i+1))
		}
		query.WriteString(")")

		stmt, err := tx.PrepareContext(ctx, query.String())
		if err != nil {
			summary := fmt.Sprintf("could not prepare insert for table %s", table)
			if classified, ok := classifyConstraintError(engine, table, err); ok {
				summary = classified
			}
			return withSafeCause(summary, err)
		}
		for i := range rows {
			values := rows[i].Values
			if len(values) != len(columns) {
				_ = stmt.Close()
				return fmt.Errorf("table %s row %d does not have the expected number of values", table, i+1)
			}
			for columnIndex, value := range values {
				if err := validateCanonicalValue(table, columnContract[table+"."+columns[columnIndex]], value); err != nil {
					_ = stmt.Close()
					return fmt.Errorf("table %s row %d column %s: %w", table, i+1, columns[columnIndex], err)
				}
			}
			if _, err := stmt.ExecContext(ctx, values...); err != nil {
				_ = stmt.Close()
				summary := fmt.Sprintf("database error while inserting table %s row %d", table, i+1)
				if classified, ok := classifyConstraintError(engine, table, err); ok {
					summary = fmt.Sprintf("table %s row %d: %s", table, i+1, classified)
				}
				return withSafeCause(summary, err)
			}
		}
		if err := stmt.Close(); err != nil {
			return withSafeCause(fmt.Sprintf("could not finalize inserts for table %s", table), err)
		}
	}
	return nil
}

func verifyRowCounts(ctx context.Context, tx *sql.Tx, engine db.Engine, backup *Backup) error {
	for _, table := range appTables {
		var count int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quoteIdent(engine, table)).Scan(&count); err != nil {
			return dbFailure(engine, "verify:"+table, err)
		}
		if want := int64(len(backup.Rows[table])); count != want {
			return fmt.Errorf("table %s holds %d rows after insert, but the backup contains %d", table, count, want)
		}
	}
	return nil
}

// verifyImportedForeignKeys is the engine-neutral equivalent of
// PRAGMA foreign_key_check: every non-null foreign key reference in each child
// table must resolve to a parent row.
func verifyImportedForeignKeys(ctx context.Context, tx *sql.Tx, engine db.Engine) error {
	for _, child := range appTables {
		for _, fk := range foreignKeys[child] {
			notNull := make([]string, 0, len(fk.Columns))
			join := make([]string, 0, len(fk.Columns))
			for i := range fk.Columns {
				childColumn := "c." + quoteIdent(engine, fk.Columns[i])
				notNull = append(notNull, childColumn+" IS NOT NULL")
				join = append(join, "p."+quoteIdent(engine, fk.RefColumns[i])+" = "+childColumn)
			}
			query := "SELECT COUNT(*) FROM " + quoteIdent(engine, child) + " c WHERE " +
				strings.Join(notNull, " AND ") +
				" AND NOT EXISTS (SELECT 1 FROM " + quoteIdent(engine, fk.RefTable) + " p WHERE " +
				strings.Join(join, " AND ") + ")"
			var count int64
			if err := tx.QueryRowContext(ctx, query).Scan(&count); err != nil {
				return withSafeCause(fmt.Sprintf("could not verify foreign keys for table %s", child), err)
			}
			if count > 0 {
				return fmt.Errorf("table %s has %d rows that violate its foreign key to table %s", child, count, fk.RefTable)
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Sequence / auto-increment synchronization
// ---------------------------------------------------------------------------

// SyncSequences recomputes and applies auto-increment / identity values for
// all eight tables from the committed row contents. It is idempotent and is
// the recovery path for an ImportCommittedIncomplete result (MySQL
// AUTO_INCREMENT failed after the data commit). Data rows are never modified.
func SyncSequences(ctx context.Context, handle *sql.DB, engine db.Engine) error {
	if ctx == nil {
		return errors.New("sequence synchronization: nil context")
	}
	if handle == nil {
		return errors.New("sequence synchronization: nil database handle")
	}
	if err := validateEngine(engine); err != nil {
		return err
	}
	if engine == db.EngineMySQL {
		for _, table := range autoIncrementTables {
			if err := syncMySQLTableAutoIncrement(ctx, handle, table); err != nil {
				return err
			}
		}
		return nil
	}
	tx, err := handle.BeginTx(ctx, nil)
	if err != nil {
		return withSafeCause("could not begin the sequence synchronization transaction", err)
	}
	if engine == db.EngineSQLite {
		err = syncSequencesSQLiteTx(ctx, tx)
	} else {
		err = syncSequencesPostgresTx(ctx, tx)
	}
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return withSafeCause("sequence synchronization commit failed; values were not changed", err)
	}
	return nil
}

func syncSequencesSQLiteTx(ctx context.Context, tx *sql.Tx) error {
	for _, table := range autoIncrementTables {
		var maxID int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM "+quoteIdent(db.EngineSQLite, table)).Scan(&maxID); err != nil {
			return withSafeCause(fmt.Sprintf("could not compute the next SQLite rowid for table %s", table), err)
		}
		if maxID > 0 {
			result, err := tx.ExecContext(ctx, "UPDATE sqlite_sequence SET seq = ? WHERE name = ?", maxID, table)
			if err != nil {
				return withSafeCause(fmt.Sprintf("could not update sqlite_sequence for table %s", table), err)
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return withSafeCause(fmt.Sprintf("could not update sqlite_sequence for table %s", table), err)
			}
			if affected == 0 {
				if _, err := tx.ExecContext(ctx, "INSERT INTO sqlite_sequence (name, seq) VALUES (?, ?)", table, maxID); err != nil {
					return withSafeCause(fmt.Sprintf("could not initialize sqlite_sequence for table %s", table), err)
				}
			}
		} else {
			if _, err := tx.ExecContext(ctx, "DELETE FROM sqlite_sequence WHERE name = ?", table); err != nil {
				return withSafeCause(fmt.Sprintf("could not reset sqlite_sequence for table %s", table), err)
			}
		}
	}
	return nil
}

func syncSequencesPostgresTx(ctx context.Context, tx *sql.Tx) error {
	for _, table := range autoIncrementTables {
		var maxID int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM "+quoteIdent(db.EnginePostgres, table)).Scan(&maxID); err != nil {
			return withSafeCause(fmt.Sprintf("could not compute the next PostgreSQL identity value for table %s", table), err)
		}
		var sequence sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT pg_get_serial_sequence($1, 'id')", quoteIdent(db.EnginePostgres, table)).Scan(&sequence); err != nil {
			return withSafeCause(fmt.Sprintf("could not locate the PostgreSQL identity sequence for table %s", table), err)
		}
		if !sequence.Valid || sequence.String == "" {
			return fmt.Errorf("could not locate the PostgreSQL identity sequence for table %s", table)
		}
		// ALTER SEQUENCE ... RESTART WITH is transactional (unlike setval,
		// which survives ROLLBACK). RESTART WITH next=1 yields last_value=1,
		// is_called=false; RESTART WITH maxID+1 yields last_value=maxID+1,
		// is_called=false, and the next generated id is maxID+1.
		next := int64(1)
		if maxID > 0 {
			if maxID == math.MaxInt64 {
				return fmt.Errorf("PostgreSQL identity sequence for table %s cannot advance beyond the signed 64-bit range", table)
			}
			next = maxID + 1
		}
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf("ALTER SEQUENCE %s RESTART WITH %d", sequence.String, next)); err != nil {
			return withSafeCause(fmt.Sprintf("could not set the PostgreSQL identity sequence for table %s", table), err)
		}
	}
	return nil
}

func syncMySQLTableAutoIncrement(ctx context.Context, handle *sql.DB, table string) error {
	var maxID int64
	if err := handle.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM "+quoteIdent(db.EngineMySQL, table)).Scan(&maxID); err != nil {
		return withSafeCause(fmt.Sprintf("could not compute the next MySQL AUTO_INCREMENT value for table %s", table), err)
	}
	next := uint64(1)
	if maxID > 0 {
		if maxID == math.MaxInt64 {
			return fmt.Errorf("MySQL AUTO_INCREMENT for table %s cannot advance beyond the signed 64-bit range", table)
		}
		next = uint64(maxID) + 1
	}
	if _, err := handle.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s AUTO_INCREMENT = %d", quoteIdent(db.EngineMySQL, table), next)); err != nil {
		return withSafeCause(fmt.Sprintf("could not set MySQL AUTO_INCREMENT for table %s", table), err)
	}
	return nil
}

func captureMySQLAutoIncrement(ctx context.Context, tx *sql.Tx) map[string]uint64 {
	counters := make(map[string]uint64, len(autoIncrementTables))
	// MySQL 8 caches information_schema table statistics for up to
	// information_schema_stats_expiry seconds (86400 by default). A stale
	// cache would make the captured pre-import counter wrong, so ask this
	// transaction's connection for fresh values. SET SESSION is not DDL and
	// does not implicitly commit the transaction.
	_, _ = tx.ExecContext(ctx, "SET SESSION information_schema_stats_expiry = 0")
	for _, table := range autoIncrementTables {
		var value sql.NullInt64
		err := tx.QueryRowContext(ctx,
			"SELECT AUTO_INCREMENT FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?", table).Scan(&value)
		if err == nil && value.Valid && value.Int64 > 0 {
			counters[table] = uint64(value.Int64)
		}
	}
	return counters
}

func restoreMySQLAutoIncrement(handle *sql.DB, counters map[string]uint64) error {
	restoreCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, table := range autoIncrementTables {
		value, ok := counters[table]
		if !ok {
			continue
		}
		if _, err := handle.ExecContext(restoreCtx,
			fmt.Sprintf("ALTER TABLE %s AUTO_INCREMENT = %d", quoteIdent(db.EngineMySQL, table), value)); err != nil {
			return withSafeCause(fmt.Sprintf("could not restore MySQL AUTO_INCREMENT for table %s", table), err)
		}
	}
	return nil
}
