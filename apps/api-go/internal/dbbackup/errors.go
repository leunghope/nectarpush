package dbbackup

import (
	"errors"
	"fmt"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// ImportState is the externally observable outcome of an import. It is the
// only state contract callers may rely on when deciding whether data can be
// treated as present.
type ImportState string

const (
	// ImportNotCommitted means the import was rejected or its transaction was
	// rolled back; the target database holds none of the imported rows (and,
	// when Reset was requested, the target still holds its original rows).
	ImportNotCommitted ImportState = "not_committed"
	// ImportCommitted means every row, constraint and auto-increment/sequence
	// value is in place.
	ImportCommitted ImportState = "committed"
	// ImportCommittedIncomplete means the data transaction committed but a
	// post-commit alignment step (MySQL AUTO_INCREMENT) failed. Rows are
	// present and complete; generated IDs are not aligned yet. SyncSequences
	// can be retried safely.
	ImportCommittedIncomplete ImportState = "committed_incomplete"
	// ImportCommitUnknown means the commit outcome cannot be determined (the
	// commit call failed, or a rollback failed). Neither "data present" nor
	// "data absent" is claimed.
	ImportCommitUnknown ImportState = "commit_unknown"
)

// ImportError reports the outcome of Import / ImportBackup. Error and Stage
// are safe to show to users (they never contain row values, credentials or raw
// driver text). Err keeps the underlying cause reachable through errors.Is and
// errors.As; raw database messages are wrapped in a safe-cause envelope.
type ImportError struct {
	State ImportState
	Stage string
	Err   error
}

func (e *ImportError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var reason string
	switch e.State {
	case ImportNotCommitted:
		reason = "backup was not imported"
	case ImportCommitted:
		reason = "backup was imported"
	case ImportCommittedIncomplete:
		reason = "backup data was committed, but sequence/auto-increment synchronization did not complete; rerun the sequence sync before creating new rows"
	case ImportCommitUnknown:
		reason = "commit outcome is unknown; the database may or may not contain the imported data"
	default:
		reason = "import outcome is unknown"
	}
	stage := e.Stage
	if stage == "" {
		stage = "import"
	}
	if e.Err == nil {
		return fmt.Sprintf("dbbackup: %s (stage %s)", reason, stage)
	}
	return fmt.Sprintf("dbbackup: %s (stage %s): %v", reason, stage, e.Err)
}

// Unwrap exposes the original/classified error for errors.Is and errors.As.
func (e *ImportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// rollbackFailure preserves the original failure through Unwrap while making
// the failed rollback visible in the safe error text.
type rollbackFailure struct {
	cause    error
	rollback error
}

func (e *rollbackFailure) Error() string {
	reason := "rollback also failed"
	if e.cause == nil {
		return reason
	}
	return e.cause.Error() + "; " + reason
}

func (e *rollbackFailure) Unwrap() error { return e.cause }

// isRejectedByDatabase reports whether the database rejected a row/constraint
// (duplicate key, foreign key, null, check, out-of-range, encoding, ...), as
// opposed to connection/privilege/DDL problems.
func isRejectedByDatabase(engine db.Engine, err error) bool {
	if err == nil {
		return false
	}
	switch engine {
	case db.EngineSQLite:
		var sqliteErr *sqlite.Error
		if errors.As(err, &sqliteErr) {
			code := sqliteErr.Code()
			base := code & 0xff
			return base == 19 || base == 20 // SQLITE_CONSTRAINT, SQLITE_MISMATCH
		}
	case db.EngineMySQL:
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) {
			switch mysqlErr.Number {
			case 1048, // ER_BAD_NULL_ERROR
				1062, // ER_DUP_ENTRY
				1169, // ER_DUP_UNIQUE
				1264, // ER_WARN_DATA_OUT_OF_RANGE
				1265, // WARN_DATA_TRUNCATED
				1292, // ER_TRUNCATED_WRONG_VALUE
				1364, // ER_NO_DEFAULT_FOR_FIELD
				1366, // ER_TRUNCATED_WRONG_VALUE_FOR_FIELD
				1406, // ER_DATA_TOO_LONG
				1451, // ER_ROW_IS_REFERENCED_2
				1452, // ER_NO_REFERENCED_ROW_2
				1586, // ER_DUP_ENTRY_WITH_KEY_NAME
				3140, // ER_INVALID_JSON_TEXT
				3819, // ER_CHECK_CONSTRAINT_VIOLATED
				4025: // MariaDB CHECK constraint
				return true
			}
		}
	case db.EnginePostgres:
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			if len(pgErr.Code) >= 2 {
				return pgErr.Code[:2] == "23" || pgErr.Code[:2] == "22"
			}
		}
	}
	return false
}

// classifyConstraintError produces a safe summary for a failure caused by the
// database enforcing a constraint; no driver message is included.
func classifyConstraintError(engine db.Engine, table string, err error) (string, bool) {
	if !isRejectedByDatabase(engine, err) {
		return "", false
	}
	return fmt.Sprintf("the database rejected imported data for table %s (constraint, type or range violation)", table), true
}
