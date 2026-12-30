package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	remoteMigrationsTable = "_nectarpush_migrations"
	mysqlMigrationsDir    = "migrations_mysql"
	postgresMigrationsDir = "migrations_postgres"
	migrationLockName     = "nectarpush_migrations"
	postgresMigrationLock = int64(7217442011469847)
)

//go:embed migrations_mysql/*.sql migrations_postgres/*.sql
var remoteMigrationFiles embed.FS

// migrationExecutor is implemented by *sql.DB, *sql.Conn and *sql.Tx. Using a
// narrow interface lets inspection/apply run on the pinned connection that
// holds the engine advisory lock without opening another pool connection.
type migrationExecutor interface {
	ExecContext(context.Context, string, ...interface{}) (sql.Result, error)
	QueryContext(context.Context, string, ...interface{}) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
}

// mysqlRemoteMigrationsDDL is intentionally separate from Prisma's SQLite
// ledger. MySQL/PostgreSQL deployments have an independent history, so their
// table shape and checksums cannot interfere with the rollback-compatible
// SQLite database.
const mysqlRemoteMigrationsDDL = `CREATE TABLE IF NOT EXISTS ` + "`" + `_nectarpush_migrations` + "`" + ` (
  ` + "`" + `id` + "`" + ` VARCHAR(36) NOT NULL,
  ` + "`" + `engine` + "`" + ` VARCHAR(16) NOT NULL,
  ` + "`" + `migration_name` + "`" + ` VARCHAR(255) NOT NULL,
  ` + "`" + `checksum` + "`" + ` VARCHAR(64) NOT NULL,
  ` + "`" + `started_at` + "`" + ` BIGINT NOT NULL,
  ` + "`" + `finished_at` + "`" + ` BIGINT NULL,
  ` + "`" + `rolled_back_at` + "`" + ` BIGINT NULL,
  ` + "`" + `logs` + "`" + ` TEXT NULL,
  ` + "`" + `applied_steps_count` + "`" + ` INT NOT NULL DEFAULT 0,
  PRIMARY KEY (` + "`" + `id` + "`" + `),
  KEY ` + "`" + `_nectarpush_migrations_name_idx` + "`" + ` (` + "`" + `engine` + "`" + `, ` + "`" + `migration_name` + "`" + `)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin`

const postgresRemoteMigrationsDDL = `CREATE TABLE IF NOT EXISTS "_nectarpush_migrations" (
  "id" VARCHAR(36) PRIMARY KEY,
  "engine" VARCHAR(16) NOT NULL,
  "migration_name" VARCHAR(255) NOT NULL,
  "checksum" VARCHAR(64) NOT NULL,
  "started_at" BIGINT NOT NULL,
  "finished_at" BIGINT NULL,
  "rolled_back_at" BIGINT NULL,
  "logs" TEXT NULL,
  "applied_steps_count" INTEGER NOT NULL DEFAULT 0
)`

const postgresRemoteMigrationsIndexDDL = `CREATE INDEX IF NOT EXISTS "_nectarpush_migrations_name_idx"
ON "_nectarpush_migrations" ("engine", "migration_name")`

// LoadMigrationsFor loads the embedded migrations for one dialect. SQLite and
// the remote engines keep separate directories so the historical Prisma files
// and checksums are never rewritten.
func LoadMigrationsFor(engine Engine) ([]Migration, error) {
	if engine == EngineSQLite {
		return LoadMigrations()
	}
	var dir string
	switch engine {
	case EngineMySQL:
		dir = mysqlMigrationsDir
	case EnginePostgres:
		dir = postgresMigrationsDir
	default:
		return nil, fmt.Errorf("unsupported migration engine %q", engine)
	}
	entries, err := fs.ReadDir(remoteMigrationFiles, dir)
	if err != nil {
		return nil, fmt.Errorf("read embedded %s migrations: %w", engine, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	result := make([]Migration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		raw, err := remoteMigrationFiles.ReadFile(dir + "/" + entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read embedded %s migration %s: %w", engine, entry.Name(), err)
		}
		result = append(result, Migration{
			Name:     strings.TrimSuffix(entry.Name(), ".sql"),
			SQL:      string(raw),
			Checksum: remoteChecksum(raw),
		})
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("no embedded %s migrations found", engine)
	}
	return result, nil
}

func remoteChecksum(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func placeholder(engine Engine, n int) string {
	if engine == EnginePostgres {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

func ensureRemoteMigrationsTable(ctx context.Context, exec migrationExecutor, engine Engine) error {
	switch engine {
	case EngineMySQL:
		if _, err := exec.ExecContext(ctx, mysqlRemoteMigrationsDDL); err != nil {
			return fmt.Errorf("create %s: %w", remoteMigrationsTable, err)
		}
	case EnginePostgres:
		if _, err := exec.ExecContext(ctx, postgresRemoteMigrationsDDL); err != nil {
			return fmt.Errorf("create %s: %w", remoteMigrationsTable, err)
		}
		if _, err := exec.ExecContext(ctx, postgresRemoteMigrationsIndexDDL); err != nil {
			return fmt.Errorf("create %s index: %w", remoteMigrationsTable, err)
		}
	default:
		return fmt.Errorf("remote migration ledger unsupported for engine %q", engine)
	}
	return nil
}

func remoteLedgerName(engine Engine) string {
	if engine == EngineMySQL {
		return "`" + remoteMigrationsTable + "`"
	}
	return `"` + remoteMigrationsTable + `"`
}

// remoteMigrationsTableExists is read-only: inspection must not require DDL
// rights, so a runtime account can verify that the schema is current before
// serving traffic. Only apply creates the ledger, after taking its lock.
func remoteMigrationsTableExists(ctx context.Context, exec migrationExecutor, engine Engine) (bool, error) {
	switch engine {
	case EngineMySQL:
		var count int
		if err := exec.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?",
			remoteMigrationsTable).Scan(&count); err != nil {
			return false, fmt.Errorf("check %s table: %w", remoteMigrationsTable, err)
		}
		return count > 0, nil
	case EnginePostgres:
		var exists bool
		if err := exec.QueryRowContext(ctx,
			"SELECT to_regclass($1) IS NOT NULL", remoteMigrationsTable).Scan(&exists); err != nil {
			return false, fmt.Errorf("check %s table: %w", remoteMigrationsTable, err)
		}
		return exists, nil
	default:
		return false, fmt.Errorf("remote migration ledger unsupported for engine %q", engine)
	}
}

// inspectRemoteMigrations uses the same applied/pending and checksum rules as
// the SQLite migrator, scoped by engine so a shared server cannot cross-read
// another product's history.
func inspectRemoteMigrations(ctx context.Context, exec migrationExecutor, engine Engine, migrations []Migration) (MigrationStatus, error) {
	migrations = sortMigrations(migrations)
	exists, err := remoteMigrationsTableExists(ctx, exec, engine)
	if err != nil {
		return MigrationStatus{}, err
	}
	if !exists {
		// A fresh database has no ledger yet. Report every migration as pending
		// without creating the table; apply will create it once it holds the lock.
		var status MigrationStatus
		for _, migration := range migrations {
			status.Pending++
			status.PendingNames = append(status.PendingNames, migration.Name)
		}
		return status, nil
	}
	table := remoteLedgerName(engine)
	ph := func(n int) string { return placeholder(engine, n) }
	rows, err := exec.QueryContext(ctx,
		"SELECT migration_name, checksum, "+
			"CASE WHEN finished_at IS NOT NULL THEN 1 ELSE 0 END, "+
			"CASE WHEN rolled_back_at IS NOT NULL THEN 1 ELSE 0 END FROM "+table+
			" WHERE engine = "+ph(1)+" ORDER BY started_at ASC, id ASC",
		string(engine))
	if err != nil {
		return MigrationStatus{}, fmt.Errorf("read remote migration ledger: %w", err)
	}
	var ledger []recordedMigration
	for rows.Next() {
		var row recordedMigration
		var finished, rolledBack int
		if err := rows.Scan(&row.Name, &row.Checksum, &finished, &rolledBack); err != nil {
			_ = rows.Close()
			return MigrationStatus{}, fmt.Errorf("scan remote migration ledger: %w", err)
		}
		row.Finished = finished != 0
		row.RolledBack = rolledBack != 0
		ledger = append(ledger, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return MigrationStatus{}, fmt.Errorf("iterate remote migration ledger: %w", err)
	}
	_ = rows.Close()
	return validateMigrationHistory(migrations, ledger, remoteMigrationsTable)
}

func acquireRemoteMigrationLock(ctx context.Context, conn *sql.Conn, engine Engine) error {
	switch engine {
	case EngineMySQL:
		var got sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 60)", migrationLockName).Scan(&got); err != nil {
			return fmt.Errorf("acquire MySQL migration lock: %w", err)
		}
		if !got.Valid || got.Int64 != 1 {
			return errors.New("could not acquire MySQL migration lock within 60 seconds")
		}
	case EnginePostgres:
		if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", postgresMigrationLock); err != nil {
			return fmt.Errorf("acquire PostgreSQL migration lock: %w", err)
		}
	}
	return nil
}

func releaseRemoteMigrationLock(conn *sql.Conn, engine Engine) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	switch engine {
	case EngineMySQL:
		_, err := conn.ExecContext(ctx, "SELECT RELEASE_LOCK(?)", migrationLockName)
		return err
	case EnginePostgres:
		_, err := conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", postgresMigrationLock)
		return err
	}
	return nil
}

// applyRemoteMigrations holds a session advisory lock for the whole run. MySQL
// DDL auto-commits, so migrations are retry-safe at the statement level via
// IF NOT EXISTS; PostgreSQL wraps each migration in a real transaction.
func applyRemoteMigrations(ctx context.Context, handle *sql.DB, engine Engine, migrations []Migration) (MigrationStatus, error) {
	migrations = sortMigrations(migrations)
	conn, err := handle.Conn(ctx)
	if err != nil {
		return MigrationStatus{}, fmt.Errorf("acquire remote migration connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if err := acquireRemoteMigrationLock(ctx, conn, engine); err != nil {
		return MigrationStatus{}, err
	}
	defer func() { _ = releaseRemoteMigrationLock(conn, engine) }()

	status, err := inspectRemoteMigrations(ctx, conn, engine, migrations)
	if err != nil {
		return status, err
	}
	if status.Pending == 0 {
		return status, nil
	}
	if err := ensureRemoteMigrationsTable(ctx, conn, engine); err != nil {
		return status, err
	}
	pending := map[string]bool{}
	for _, name := range status.PendingNames {
		pending[name] = true
	}
	for _, migration := range migrations {
		if !pending[migration.Name] {
			continue
		}
		if err := applyRemoteMigration(ctx, conn, engine, migration); err != nil {
			if refreshed, inspectErr := inspectRemoteMigrations(ctx, conn, engine, migrations); inspectErr == nil {
				return refreshed, err
			}
			return status, err
		}
	}
	return inspectRemoteMigrations(ctx, conn, engine, migrations)
}

func applyRemoteMigration(ctx context.Context, conn *sql.Conn, engine Engine, migration Migration) error {
	statements := splitSQLStatements(migration.SQL)
	if len(statements) == 0 {
		return fmt.Errorf("migration %s contains no executable statements", migration.Name)
	}
	id := uuid.NewString()
	startedAt := time.Now().UnixMilli()
	if engine == EnginePostgres {
		return applyPostgresMigration(ctx, conn, migration, id, startedAt, statements)
	}
	return applyMySQLMigration(ctx, conn, migration, id, startedAt, statements)
}

// remoteMigrationLog is the structured JSON stored in the remote ledger's logs
// column. For MySQL it doubles as the recovery contract: applied_steps and
// total_steps let an operator prove that the ledger matches the auto-committed
// objects before RecoverInterruptedMySQLMigration marks the attempt rolled
// back. Secrets are never written here (see sanitizeMigrationDiagnosticText).
type remoteMigrationLog struct {
	State         string `json:"state"`
	Engine        string `json:"engine"`
	AppliedSteps  int    `json:"applied_steps"`
	TotalSteps    int    `json:"total_steps"`
	ErrorCategory string `json:"error_category,omitempty"`
	Error         string `json:"error,omitempty"`
	RollbackError string `json:"rollback_error,omitempty"`
}

func remoteLogJSON(log remoteMigrationLog) string {
	encoded, err := json.Marshal(log)
	if err != nil {
		return fmt.Sprintf(`{"state":"log_encode_failed","engine":%q}`, log.Engine)
	}
	return string(encoded)
}

// classifyRemoteStatementError classifies the driver error that ended a
// migration so errors and structured logs expose an accurate category (for
// example permission denied from a mid-migration REVOKE versus a syntax error).
func classifyRemoteStatementError(engine Engine, err error) string {
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1044, 1045, 1142, 1227, 1228:
			return "permission denied"
		case 1064:
			return "sql syntax"
		case 1146:
			return "missing object"
		case 1824:
			// ER_FK_CANNOT_OPEN_PARENT: a foreign key references a missing table.
			return "missing object"
		case 1050, 1060, 1061:
			return "object conflict"
		case 1205, 1213:
			return "lock conflict"
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "42501":
			return "permission denied"
		case strings.HasPrefix(pgErr.Code, "42P"):
			return "schema or object error"
		case strings.HasPrefix(pgErr.Code, "23"):
			return "constraint violation"
		case strings.HasPrefix(pgErr.Code, "40"):
			return "transaction conflict"
		}
	}
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "context canceled") || strings.Contains(text, "context deadline exceeded"):
		return "canceled or timed out"
	case strings.Contains(text, "access denied") || strings.Contains(text, "permission denied") ||
		strings.Contains(text, "command denied"):
		return "permission denied"
	case strings.Contains(text, "no such table") || strings.Contains(text, "doesn't exist") ||
		strings.Contains(text, "does not exist"):
		return "missing object"
	case strings.Contains(text, "syntax"):
		return "sql syntax"
	}
	return "statement failed"
}

func applyPostgresMigration(ctx context.Context, conn *sql.Conn, migration Migration, id string, startedAt int64, statements []string) error {
	table := remoteLedgerName(EnginePostgres)
	insert := "INSERT INTO " + table + " (id, engine, migration_name, checksum, started_at, finished_at, rolled_back_at, logs, applied_steps_count) VALUES (" +
		"$1, $2, $3, $4, $5, NULL, NULL, NULL, 0)"
	if _, err := conn.ExecContext(ctx, insert, id, string(EnginePostgres), migration.Name, migration.Checksum, startedAt); err != nil {
		return fmt.Errorf("record start of migration %s: %w", migration.Name, err)
	}

	// The transaction lifetime is managed explicitly below. Starting it with
	// the caller's cancelable context would make database/sql auto-rollback
	// and close the pinned connection (the one holding the session advisory
	// lock) when the caller cancels mid-migration, so the failure path could
	// not record rolled_back_at/logs truthfully. Statement and commit calls
	// still receive ctx and honor cancellation; every failure below rolls the
	// transaction back explicitly and records the outcome on this connection.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return failPostgresBeforeStart(ctx, conn, id, migration, len(statements),
			fmt.Errorf("begin transaction for migration %s: %w", migration.Name, err))
	}
	for i, statement := range statements {
		step := i + 1
		notifyMigrationTestHook("remote_statement_before", string(EnginePostgres), migration.Name, step, len(statements))
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return failPostgresMigration(ctx, conn, tx, id, migration, i, len(statements),
				fmt.Errorf("execute migration %s (statement %d/%d): %w", migration.Name, step, len(statements), err))
		}
		notifyMigrationTestHook("remote_statement_after", string(EnginePostgres), migration.Name, step, len(statements))
	}

	// Ledger finish updates inside the migration transaction so schema and
	// applied state commit atomically. A failure rolls back both.
	finishedAt := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		"UPDATE "+table+" SET finished_at = $1, applied_steps_count = 1 WHERE id = $2 AND finished_at IS NULL AND rolled_back_at IS NULL",
		finishedAt, id); err != nil {
		return failPostgresMigration(ctx, conn, tx, id, migration, len(statements), len(statements),
			fmt.Errorf("record finish of migration %s: %w", migration.Name, err))
	}
	if err := tx.Commit(); err != nil {
		return handlePostgresCommitFailure(ctx, conn, id, migration, err)
	}
	return nil
}

// failPostgresBeforeStart handles a BeginTx error: the started row exists but
// no transaction was opened, so no migration statement ran and rolled_back_at
// is truthful.
func failPostgresBeforeStart(ctx context.Context, conn *sql.Conn, id string, migration Migration, total int, cause error) error {
	bookkeepingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	safeCause := sanitizeMigrationError(cause)
	logs := remoteMigrationLog{
		State:         "rolled_back",
		Engine:        string(EnginePostgres),
		AppliedSteps:  0,
		TotalSteps:    total,
		ErrorCategory: "begin transaction failed",
		Error:         safeCause,
	}
	recordErr := recordRemoteRolledBack(bookkeepingCtx, conn, EnginePostgres, id, logs)
	msg := fmt.Sprintf("migration %s failed before any statement was executed and was rolled back: %s", migration.Name, safeCause)
	if recordErr != nil {
		msg += fmt.Sprintf("; additionally failed to record rolled_back_at/logs: %v", recordErr)
	}
	return errors.New(msg)
}

// failPostgresMigration rolls back the transaction and records a truthful
// outcome. A successful rollback writes rolled_back_at; a failed rollback
// leaves the row unfinished (rolled_back_at NULL) with a rollback_failed log.
// It is never called after Commit was attempted.
func failPostgresMigration(ctx context.Context, conn *sql.Conn, tx *sql.Tx, id string, migration Migration, applied, total int, cause error) error {
	bookkeepingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	safeCause := sanitizeMigrationError(cause)
	category := classifyRemoteStatementError(EnginePostgres, cause)

	rollbackErr := tx.Rollback()
	if rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
		logs := remoteMigrationLog{
			State:         "rollback_failed",
			Engine:        string(EnginePostgres),
			AppliedSteps:  applied,
			TotalSteps:    total,
			ErrorCategory: category,
			Error:         safeCause,
			RollbackError: sanitizeMigrationError(rollbackErr),
		}
		recordErr := recordRemoteLogs(bookkeepingCtx, conn, EnginePostgres, id, logs)
		msg := fmt.Sprintf(
			"migration %s failed and rollback failed; transaction outcome unknown (not marked rolled back; category: %s): %s; rollback error: %s",
			migration.Name, category, safeCause, sanitizeMigrationError(rollbackErr))
		if recordErr != nil {
			msg += fmt.Sprintf("; additionally failed to record failure logs: %v", recordErr)
		}
		return errors.New(msg)
	}
	// nil means the rollback ran; ErrTxDone before Commit was attempted means
	// database/sql already rolled the transaction back (e.g. canceled context).
	logs := remoteMigrationLog{
		State:         "rolled_back",
		Engine:        string(EnginePostgres),
		AppliedSteps:  0,
		TotalSteps:    total,
		ErrorCategory: category,
		Error:         safeCause,
	}
	recordErr := recordRemoteRolledBack(bookkeepingCtx, conn, EnginePostgres, id, logs)
	msg := fmt.Sprintf("migration %s failed and was rolled back (category: %s): %s", migration.Name, category, safeCause)
	if recordErr != nil {
		msg += fmt.Sprintf("; additionally failed to record rolled_back_at/logs: %v", recordErr)
	}
	return errors.New(msg)
}

// handlePostgresCommitFailure never claims a rollback: the commit outcome is
// unknown. Because finished_at is updated inside the transaction, the row is
// either committed+finished or uncommitted+unfinished. Logs are attached only
// if the row is still unfinished.
func handlePostgresCommitFailure(ctx context.Context, conn *sql.Conn, id string, migration Migration, commitErr error) error {
	bookkeepingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	safeCause := sanitizeMigrationError(commitErr)
	logs := remoteMigrationLog{
		State:         "commit_unknown",
		Engine:        string(EnginePostgres),
		ErrorCategory: "commit outcome unknown",
		Error:         safeCause,
	}
	recordErr := recordRemoteLogs(bookkeepingCtx, conn, EnginePostgres, id, logs)
	msg := fmt.Sprintf(
		"migration %s commit state unknown; the transaction may or may not have committed and the ledger row was not marked rolled back: %s",
		migration.Name, safeCause)
	if recordErr != nil {
		msg += fmt.Sprintf("; additionally failed to record logs: %v", recordErr)
	}
	return errors.New(msg)
}

// applyMySQLMigration executes each statement on the pinned connection. MySQL
// DDL implicitly commits, so progress (applied_steps_count + structured logs)
// is persisted immediately after every successful statement. A crash or
// failure therefore leaves an unfinished row whose recorded applied step count
// matches the objects that actually exist; RecoverInterruptedMySQLMigration
// verifies that match before marking the attempt rolled back.
func applyMySQLMigration(ctx context.Context, conn *sql.Conn, migration Migration, id string, startedAt int64, statements []string) error {
	table := remoteLedgerName(EngineMySQL)
	total := len(statements)
	insert := "INSERT INTO " + table + " (id, engine, migration_name, checksum, started_at, finished_at, rolled_back_at, logs, applied_steps_count) VALUES (" +
		"?, ?, ?, ?, ?, NULL, NULL, ?, 0)"
	startLog := remoteMigrationLog{State: "in_progress", Engine: string(EngineMySQL), AppliedSteps: 0, TotalSteps: total}
	if _, err := conn.ExecContext(ctx, insert, id, string(EngineMySQL), migration.Name, migration.Checksum, startedAt, remoteLogJSON(startLog)); err != nil {
		return fmt.Errorf("record start of migration %s: %w", migration.Name, err)
	}

	for i, statement := range statements {
		step := i + 1
		notifyMigrationTestHook("remote_statement_before", string(EngineMySQL), migration.Name, step, total)
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return failMySQLMigration(ctx, conn, id, migration, i, total,
				fmt.Errorf("execute migration %s (statement %d/%d): %w", migration.Name, step, total, err))
		}
		progress := remoteMigrationLog{State: "in_progress", Engine: string(EngineMySQL), AppliedSteps: step, TotalSteps: total}
		if _, err := conn.ExecContext(ctx,
			"UPDATE "+table+" SET applied_steps_count = ?, logs = ? WHERE id = ? AND finished_at IS NULL AND rolled_back_at IS NULL",
			step, remoteLogJSON(progress), id); err != nil {
			return failMySQLProgressRecord(ctx, conn, id, migration, step, total, err)
		}
		notifyMigrationTestHook("remote_statement_after", string(EngineMySQL), migration.Name, step, total)
	}

	finishedAt := time.Now().UnixMilli()
	result, err := conn.ExecContext(ctx,
		"UPDATE "+table+" SET finished_at = ?, applied_steps_count = 1, logs = NULL WHERE id = ? AND finished_at IS NULL AND rolled_back_at IS NULL",
		finishedAt, id)
	if err != nil {
		return failMySQLFinishedRecord(ctx, conn, id, migration, total, err)
	}
	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		return fmt.Errorf(
			"migration %s applied all %d statements but recording finished_at updated %d ledger rows (want 1); resolve manually before migrating",
			migration.Name, total, affected)
	}
	return nil
}

// failMySQLMigration handles a statement failure after the DDL auto-committed.
// With zero applied statements the migration is truthfully rolled back; with
// one or more applied statements it is only partially applied and must stay
// unfinished (rolled_back_at NULL) for RecoverInterruptedMySQLMigration.
func failMySQLMigration(ctx context.Context, conn *sql.Conn, id string, migration Migration, applied, total int, cause error) error {
	bookkeepingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	safeCause := sanitizeMigrationError(cause)
	category := classifyRemoteStatementError(EngineMySQL, cause)
	table := remoteLedgerName(EngineMySQL)

	if applied == 0 {
		logs := remoteMigrationLog{
			State:         "rolled_back",
			Engine:        string(EngineMySQL),
			AppliedSteps:  0,
			TotalSteps:    total,
			ErrorCategory: category,
			Error:         safeCause,
		}
		recordErr := recordRemoteRolledBack(bookkeepingCtx, conn, EngineMySQL, id, logs)
		msg := fmt.Sprintf("migration %s failed before any DDL was applied and was rolled back (category: %s): %s", migration.Name, category, safeCause)
		if recordErr != nil {
			msg += fmt.Sprintf("; additionally failed to record rolled_back_at/logs: %v", recordErr)
		}
		return errors.New(msg)
	}

	logs := remoteMigrationLog{
		State:         "partial_ddl_applied",
		Engine:        string(EngineMySQL),
		AppliedSteps:  applied,
		TotalSteps:    total,
		ErrorCategory: category,
		Error:         safeCause,
	}
	_, recordErr := conn.ExecContext(bookkeepingCtx,
		"UPDATE "+table+" SET applied_steps_count = ?, logs = ? WHERE id = ? AND finished_at IS NULL AND rolled_back_at IS NULL",
		applied, remoteLogJSON(logs), id)
	msg := fmt.Sprintf(
		"migration %s partially applied (%d/%d statements committed; MySQL DDL auto-commits and cannot be rolled back; unfinished ledger row kept for explicit recovery; category: %s): %s",
		migration.Name, applied, total, category, safeCause)
	if recordErr != nil {
		msg += fmt.Sprintf("; additionally failed to record partial state: %v", recordErr)
	}
	return errors.New(msg)
}

// failMySQLProgressRecord handles the rare case where a statement executed but
// persisting its progress failed. It retries that ledger update with a fresh
// context and leaves the row unfinished; recovery verifies the recorded step
// against the real schema before allowing a retry.
func failMySQLProgressRecord(ctx context.Context, conn *sql.Conn, id string, migration Migration, step, total int, cause error) error {
	bookkeepingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	safeCause := sanitizeMigrationError(cause)
	table := remoteLedgerName(EngineMySQL)
	logs := remoteMigrationLog{
		State:         "progress_record_failed",
		Engine:        string(EngineMySQL),
		AppliedSteps:  step,
		TotalSteps:    total,
		ErrorCategory: "ledger progress update failed",
		Error:         safeCause,
	}
	_, recordErr := conn.ExecContext(bookkeepingCtx,
		"UPDATE "+table+" SET applied_steps_count = ?, logs = ? WHERE id = ? AND finished_at IS NULL AND rolled_back_at IS NULL",
		step, remoteLogJSON(logs), id)
	msg := fmt.Sprintf(
		"migration %s partially applied: statement %d/%d executed but recording progress failed; unfinished ledger row left for explicit recovery: %s",
		migration.Name, step, total, safeCause)
	if recordErr != nil {
		msg += fmt.Sprintf("; additionally failed to record progress: %v", recordErr)
	}
	return errors.New(msg)
}

// failMySQLFinishedRecord handles all DDL applied but finished_at not recorded.
// The row remains unfinished; the retried progress log marks every statement
// as applied so recovery can verify all objects and let the retry finalize.
func failMySQLFinishedRecord(ctx context.Context, conn *sql.Conn, id string, migration Migration, total int, cause error) error {
	bookkeepingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	safeCause := sanitizeMigrationError(cause)
	table := remoteLedgerName(EngineMySQL)
	logs := remoteMigrationLog{
		State:         "ddl_applied_ledger_failed",
		Engine:        string(EngineMySQL),
		AppliedSteps:  total,
		TotalSteps:    total,
		ErrorCategory: "ledger finish update failed",
		Error:         safeCause,
	}
	_, recordErr := conn.ExecContext(bookkeepingCtx,
		"UPDATE "+table+" SET applied_steps_count = ?, logs = ? WHERE id = ? AND finished_at IS NULL AND rolled_back_at IS NULL",
		total, remoteLogJSON(logs), id)
	msg := fmt.Sprintf(
		"migration %s applied all %d DDL statements but recording finished_at failed; unfinished ledger row kept for explicit recovery: %s",
		migration.Name, total, safeCause)
	if recordErr != nil {
		msg += fmt.Sprintf("; additionally failed to record failure state: %v", recordErr)
	}
	return errors.New(msg)
}

func recordRemoteLogs(ctx context.Context, conn *sql.Conn, engine Engine, id string, log remoteMigrationLog) error {
	table := remoteLedgerName(engine)
	ph := func(n int) string { return placeholder(engine, n) }
	_, err := conn.ExecContext(ctx,
		"UPDATE "+table+" SET logs = "+ph(1)+" WHERE id = "+ph(2)+" AND finished_at IS NULL AND rolled_back_at IS NULL",
		remoteLogJSON(log), id)
	if err != nil {
		return fmt.Errorf("record migration logs: %w", err)
	}
	return nil
}

func recordRemoteRolledBack(ctx context.Context, conn *sql.Conn, engine Engine, id string, log remoteMigrationLog) error {
	table := remoteLedgerName(engine)
	ph := func(n int) string { return placeholder(engine, n) }
	result, err := conn.ExecContext(ctx,
		"UPDATE "+table+" SET rolled_back_at = "+ph(1)+", logs = "+ph(2)+" WHERE id = "+ph(3)+" AND finished_at IS NULL AND rolled_back_at IS NULL",
		time.Now().UnixMilli(), remoteLogJSON(log), id)
	if err != nil {
		return fmt.Errorf("record rolled_back_at/logs: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("record rolled_back_at/logs: %w", err)
	}
	if affected != 1 {
		return fmt.Errorf("record rolled_back_at/logs: updated %d rows, want 1", affected)
	}
	return nil
}

var mysqlCreateTablePattern = regexp.MustCompile(`(?is)^\s*CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?[` + "`" + `"]?([A-Za-z0-9_]+)[` + "`" + `"]?\s*\(`)

// stripLeadingSQLComments removes leading whitespace, `-- ...` line comments
// and `/* ... */` block comments from one statement produced by
// splitSQLStatements. The splitter keeps comments attached to the statement
// they precede, so object-extraction patterns must look past them; otherwise
// every commented migration would look unclassifiable and recovery would
// either fail or verify zero objects.
func stripLeadingSQLComments(statement string) string {
	remaining := statement
	for {
		trimmed := strings.TrimSpace(remaining)
		switch {
		case strings.HasPrefix(trimmed, "--"):
			newline := strings.IndexByte(trimmed, '\n')
			if newline < 0 {
				return ""
			}
			remaining = trimmed[newline+1:]
		case strings.HasPrefix(trimmed, "/*"):
			end := strings.Index(trimmed[2:], "*/")
			if end < 0 {
				return ""
			}
			remaining = trimmed[2+end+2:]
		default:
			return trimmed
		}
	}
}

// mysqlCreatedTableNames maps each MySQL migration statement to the table it
// creates. Recovery only accepts migrations whose applied state can be proven
// from CREATE TABLE object existence; ALTER/DROP-style migrations are rejected
// rather than guessed.
func mysqlCreatedTableNames(statements []string) ([]string, error) {
	names := make([]string, 0, len(statements))
	for index, statement := range statements {
		match := mysqlCreateTablePattern.FindStringSubmatch(stripLeadingSQLComments(statement))
		if len(match) != 2 {
			return nil, fmt.Errorf(
				"statement %d is not a CREATE TABLE statement; only CREATE TABLE migrations can have applied state verified non-destructively",
				index+1)
		}
		names = append(names, match[1])
	}
	return names, nil
}

func mysqlTableExists(ctx context.Context, exec migrationExecutor, table string) (bool, error) {
	var count int
	if err := exec.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?",
		table).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// RecoverInterruptedMySQLMigration is the explicit operator path behind
// `np migrate --recover <name>` for a MySQL migration record left unfinished
// after some DDL auto-committed. It never executes migration DDL and never
// deletes audit history:
//
//   - it accepts only an unfinished MySQL row whose name and checksum match
//     the embedded MySQL migration set (unknown/non-MySQL/already applied or
//     already rolled-back states are rejected);
//   - it requires the structured failure log (state, applied_steps,
//     total_steps) to agree with applied_steps_count and the embedded
//     statement count;
//   - it verifies every CREATE TABLE object exists in the current database
//     exactly when its 1-based statement index is <= applied_steps_count, and
//     refuses recovery on any mismatch (manual intervention required);
//   - only after all checks pass does it set rolled_back_at and append a
//     recovery audit entry to logs, leaving finished_at NULL and objects
//     intact for the idempotent (IF NOT EXISTS) retry;
//   - a second call, an applied migration, or a row without verifiable
//     structured logs fails with an error.
func RecoverInterruptedMySQLMigration(ctx context.Context, handle *sql.DB, name string) error {
	if handle == nil {
		return errors.New("recover interrupted migration: nil database handle")
	}
	if EngineOf(handle) != EngineMySQL {
		if _, ok := handle.Driver().(*mysql.MySQLDriver); !ok {
			return fmt.Errorf("recover interrupted migration: only MySQL is supported (engine is %s)", EngineOf(handle))
		}
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("recover interrupted migration: migration name is required")
	}

	migrations, err := LoadMigrationsFor(EngineMySQL)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: %w", err)
	}
	var target *Migration
	for i := range migrations {
		if migrations[i].Name == name {
			target = &migrations[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("recover interrupted migration: unknown migration %q (not in the embedded MySQL set)", name)
	}
	statements := splitSQLStatements(target.SQL)
	if len(statements) == 0 {
		return fmt.Errorf("recover interrupted migration: migration %s has no executable statements", name)
	}
	objects, err := mysqlCreatedTableNames(statements)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: cannot verify migration %s against the live schema: %w", name, err)
	}

	conn, err := handle.Conn(ctx)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: acquire connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if err := acquireRemoteMigrationLock(ctx, conn, EngineMySQL); err != nil {
		return fmt.Errorf("recover interrupted migration: %w", err)
	}
	defer func() { _ = releaseRemoteMigrationLock(conn, EngineMySQL) }()

	exists, err := remoteMigrationsTableExists(ctx, conn, EngineMySQL)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: %w", err)
	}
	if !exists {
		return fmt.Errorf("recover interrupted migration: ledger table %s does not exist; no unfinished %q record", remoteMigrationsTable, name)
	}
	table := remoteLedgerName(EngineMySQL)

	type unfinishedRow struct {
		id          string
		checksum    string
		appliedStep int
		logs        string
	}
	var rows []unfinishedRow
	rawRows, err := conn.QueryContext(ctx,
		"SELECT id, checksum, applied_steps_count, COALESCE(logs, '') FROM "+table+
			" WHERE engine = ? AND migration_name = ? AND finished_at IS NULL AND rolled_back_at IS NULL ORDER BY started_at ASC, id ASC",
		string(EngineMySQL), name)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: read ledger: %w", err)
	}
	for rawRows.Next() {
		var row unfinishedRow
		if err := rawRows.Scan(&row.id, &row.checksum, &row.appliedStep, &row.logs); err != nil {
			_ = rawRows.Close()
			return fmt.Errorf("recover interrupted migration: scan ledger: %w", err)
		}
		rows = append(rows, row)
	}
	if err := rawRows.Err(); err != nil {
		_ = rawRows.Close()
		return fmt.Errorf("recover interrupted migration: iterate ledger: %w", err)
	}
	_ = rawRows.Close()

	if len(rows) == 0 {
		var finishedRows, rolledBackRows int
		if err := conn.QueryRowContext(ctx,
			"SELECT COALESCE(SUM(CASE WHEN finished_at IS NOT NULL AND rolled_back_at IS NULL THEN 1 ELSE 0 END), 0), "+
				"COALESCE(SUM(CASE WHEN rolled_back_at IS NOT NULL THEN 1 ELSE 0 END), 0) FROM "+table+
				" WHERE engine = ? AND migration_name = ?",
			string(EngineMySQL), name).Scan(&finishedRows, &rolledBackRows); err != nil {
			return fmt.Errorf("recover interrupted migration: inspect existing records: %w", err)
		}
		switch {
		case finishedRows > 0:
			return fmt.Errorf("recover interrupted migration: migration %s is already applied; nothing to recover", name)
		case rolledBackRows > 0:
			return fmt.Errorf("recover interrupted migration: migration %s is already rolled back; repeated recovery is not allowed", name)
		default:
			return fmt.Errorf("recover interrupted migration: no unfinished %s record for migration %q", remoteMigrationsTable, name)
		}
	}
	if len(rows) > 1 {
		return fmt.Errorf("recover interrupted migration: multiple unfinished records (%d) exist for %q; resolve manually", len(rows), name)
	}
	row := rows[0]
	if row.checksum != target.Checksum {
		return fmt.Errorf("recover interrupted migration: migration %s checksum mismatch (recorded %s, embedded %s); refusing recovery",
			name, row.checksum, target.Checksum)
	}

	var logState remoteMigrationLog
	if strings.TrimSpace(row.logs) == "" {
		return fmt.Errorf("recover interrupted migration: migration %s has no structured failure log; cannot verify what was applied; refusing recovery", name)
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(row.logs)), &logState); err != nil {
		return fmt.Errorf("recover interrupted migration: migration %s failure log is not machine-verifiable; refusing recovery", name)
	}
	if logState.Engine != string(EngineMySQL) {
		return fmt.Errorf("recover interrupted migration: migration %s failure log is for engine %q, want mysql; refusing recovery", name, logState.Engine)
	}
	if logState.TotalSteps != len(statements) || logState.AppliedSteps != row.appliedStep {
		return fmt.Errorf(
			"recover interrupted migration: migration %s ledger/log disagree (applied_steps_count=%d, log applied=%d, log total=%d, embedded total=%d); refusing recovery",
			name, row.appliedStep, logState.AppliedSteps, logState.TotalSteps, len(statements))
	}
	if row.appliedStep < 0 || row.appliedStep > len(statements) {
		return fmt.Errorf("recover interrupted migration: migration %s applied_steps_count=%d is out of range 0..%d; refusing recovery",
			name, row.appliedStep, len(statements))
	}
	switch logState.State {
	case "in_progress":
		// 0..total applied is consistent with an interrupted process.
	case "partial_ddl_applied":
		if row.appliedStep <= 0 || row.appliedStep >= len(statements) {
			return fmt.Errorf("recover interrupted migration: migration %s partial state has applied_steps_count=%d of %d; refusing recovery",
				name, row.appliedStep, len(statements))
		}
	case "progress_record_failed":
		if row.appliedStep <= 0 || row.appliedStep > len(statements) {
			return fmt.Errorf("recover interrupted migration: migration %s progress-failure state has applied_steps_count=%d of %d; refusing recovery",
				name, row.appliedStep, len(statements))
		}
	case "ddl_applied_ledger_failed":
		if row.appliedStep != len(statements) {
			return fmt.Errorf("recover interrupted migration: migration %s finish-failure state requires applied_steps_count=%d, got %d; refusing recovery",
				name, len(statements), row.appliedStep)
		}
	default:
		return fmt.Errorf("recover interrupted migration: migration %s failure log state %q is not a verifiable interrupted MySQL state; refusing recovery",
			name, logState.State)
	}

	for index, object := range objects {
		exists, err := mysqlTableExists(ctx, conn, object)
		if err != nil {
			return fmt.Errorf("recover interrupted migration: verify table %s: %w", object, err)
		}
		want := index < row.appliedStep
		if exists != want {
			return fmt.Errorf(
				"recover interrupted migration: migration %s live state does not match ledger: table %q exists=%t, expected %t (%d/%d statements recorded as applied); refusing recovery",
				name, object, exists, want, row.appliedStep, len(statements))
		}
	}

	audit := remoteMigrationLog{
		State:         "recovered_rolled_back",
		Engine:        string(EngineMySQL),
		AppliedSteps:  row.appliedStep,
		TotalSteps:    len(statements),
		ErrorCategory: "manual recovery verified",
		Error: fmt.Sprintf(
			"verified %d/%d applied DDL objects exist exactly as recorded; marking attempt rolled back for retry",
			row.appliedStep, len(statements)),
	}
	newLogs := strings.TrimSpace(row.logs) + "\n" + remoteLogJSON(audit)
	result, err := conn.ExecContext(ctx,
		"UPDATE "+table+" SET rolled_back_at = ?, logs = ? WHERE id = ? AND finished_at IS NULL AND rolled_back_at IS NULL",
		time.Now().UnixMilli(), newLogs, row.id)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: mark migration %s rolled back: %w", name, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("recover interrupted migration: mark migration %s rolled back: %w", name, err)
	}
	if affected != 1 {
		return fmt.Errorf("recover interrupted migration: migration %s ledger row changed concurrently (updated %d rows, want 1)", name, affected)
	}
	return nil
}

// RecoverInterruptedMigration is the engine-neutral explicit recovery entry
// point behind `np migrate --recover <name>`. It never executes DDL. It only
// accepts an unfinished ledger row whose embedded migration name and checksum
// match and whose recorded state agrees with the live database, then marks the
// attempt rolled back (rolled_back_at + audit logs) so a retry can run:
//
//   - MySQL: delegates to RecoverInterruptedMySQLMigration, which verifies
//     every CREATE TABLE object against applied_steps_count;
//   - PostgreSQL: verifies that none of the relations created by the
//     migration exist and that the database is consistent before marking the
//     attempt rolled back;
//   - SQLite: verifies applied_steps_count=0, integrity_check=ok,
//     foreign_key_check is empty and the tables created by the migration do
//     not exist (SQLite schema changes and finished_at share one transaction,
//     so an unfinished row means that transaction rolled back).
//
// An unknown name, missing record, already applied/rolled-back migration,
// inconsistent state or unverifiable log is rejected with an error; every
// failure leaves the ledger and schema untouched.
func RecoverInterruptedMigration(ctx context.Context, handle *sql.DB, name string) error {
	if handle == nil {
		return errors.New("recover interrupted migration: nil database handle")
	}
	engine := EngineOf(handle)
	if engine == EngineSQLite {
		if _, ok := handle.Driver().(*mysql.MySQLDriver); ok {
			engine = EngineMySQL
		}
	}
	switch engine {
	case EngineMySQL:
		return RecoverInterruptedMySQLMigration(ctx, handle, name)
	case EnginePostgres:
		return recoverInterruptedPostgresMigration(ctx, handle, name)
	case EngineSQLite:
		return recoverInterruptedSQLiteMigration(ctx, handle, name)
	default:
		return fmt.Errorf("recover interrupted migration: unsupported database engine %q", engine)
	}
}

var sqliteCreateTablePattern = regexp.MustCompile(`(?is)^\s*CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?[` + "`" + `"\[]?([A-Za-z0-9_]+)[` + "`" + `"\]]?\s*\(`)

func sqliteCreatedTableNames(statements []string) []string {
	var names []string
	for _, statement := range statements {
		if match := sqliteCreateTablePattern.FindStringSubmatch(stripLeadingSQLComments(statement)); len(match) == 2 {
			names = append(names, match[1])
		}
	}
	return names
}

func sqliteTableExists(ctx context.Context, exec migrationExecutor, table string) (bool, error) {
	var count int
	if err := exec.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

var (
	postgresCreateTablePattern = regexp.MustCompile(`(?is)^\s*CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:"?[A-Za-z0-9_]+"?\.)?"?([A-Za-z0-9_]+)"?\s*\(`)
	postgresCreateIndexPattern = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:"?[A-Za-z0-9_]+"?\.)?"?([A-Za-z0-9_]+)"?\s+ON\b`)
)

// postgresCreatedRelations lists every relation a PostgreSQL migration creates.
// Recovery refuses migrations containing other statement kinds because it can
// only prove absence of created objects (the transaction's atomicity proves
// the rest, but an unclassifiable statement cannot be cross-checked).
func postgresCreatedRelations(statements []string) ([]string, error) {
	names := make([]string, 0, len(statements))
	for index, statement := range statements {
		cleaned := stripLeadingSQLComments(statement)
		if match := postgresCreateTablePattern.FindStringSubmatch(cleaned); len(match) == 2 {
			names = append(names, match[1])
			continue
		}
		if match := postgresCreateIndexPattern.FindStringSubmatch(cleaned); len(match) == 2 {
			names = append(names, match[1])
			continue
		}
		return nil, fmt.Errorf("statement %d is not a CREATE TABLE or CREATE INDEX statement; its applied state cannot be verified non-destructively", index+1)
	}
	return names, nil
}

func postgresRelationExists(ctx context.Context, exec migrationExecutor, name string) (bool, error) {
	var count int
	if err := exec.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relname = $1",
		name).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func recoverInterruptedSQLiteMigration(ctx context.Context, handle *sql.DB, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("recover interrupted migration: migration name is required")
	}
	migrations, err := LoadMigrationsFor(EngineSQLite)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: %w", err)
	}
	var target *Migration
	for i := range migrations {
		if migrations[i].Name == name {
			target = &migrations[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("recover interrupted migration: unknown migration %q (not in the embedded SQLite set)", name)
	}
	unlock, err := lockSQLiteMigrationDatabase(ctx, handle)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: %w", err)
	}
	defer func() { _ = unlock() }()

	ledgerExists, err := sqliteTableExists(ctx, handle, "_prisma_migrations")
	if err != nil {
		return fmt.Errorf("recover interrupted migration: inspect ledger: %w", err)
	}
	if !ledgerExists {
		return fmt.Errorf("recover interrupted migration: ledger table _prisma_migrations does not exist; no unfinished %q record", name)
	}
	type ledgerRow struct {
		id          string
		checksum    string
		appliedStep int
		logs        string
		finished    bool
		rolledBack  bool
	}
	rows, err := handle.QueryContext(ctx,
		`SELECT "id", "checksum", COALESCE("applied_steps_count", 0), COALESCE("logs", ''),
		        "finished_at" IS NOT NULL, "rolled_back_at" IS NOT NULL
		   FROM "_prisma_migrations" WHERE "migration_name" = ? ORDER BY "started_at", "id"`, name)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: read ledger: %w", err)
	}
	var all []ledgerRow
	for rows.Next() {
		var row ledgerRow
		if err := rows.Scan(&row.id, &row.checksum, &row.appliedStep, &row.logs, &row.finished, &row.rolledBack); err != nil {
			_ = rows.Close()
			return fmt.Errorf("recover interrupted migration: scan ledger: %w", err)
		}
		all = append(all, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("recover interrupted migration: iterate ledger: %w", err)
	}
	_ = rows.Close()

	var unfinished []ledgerRow
	finishedCount, rolledBackCount := 0, 0
	for _, row := range all {
		switch {
		case row.finished:
			finishedCount++
		case row.rolledBack:
			rolledBackCount++
		default:
			unfinished = append(unfinished, row)
		}
	}
	if len(unfinished) == 0 {
		switch {
		case finishedCount > 0:
			return fmt.Errorf("recover interrupted migration: migration %s is already applied; nothing to recover", name)
		case rolledBackCount > 0:
			return fmt.Errorf("recover interrupted migration: migration %s is already rolled back; repeated recovery is not allowed", name)
		default:
			return fmt.Errorf("recover interrupted migration: no unfinished _prisma_migrations record for migration %q", name)
		}
	}
	if len(unfinished) > 1 {
		return fmt.Errorf("recover interrupted migration: multiple unfinished records (%d) exist for %q; resolve manually", len(unfinished), name)
	}
	row := unfinished[0]
	if finishedCount > 0 {
		return fmt.Errorf("recover interrupted migration: migration %s has both finished and unfinished ledger records; refusing recovery", name)
	}
	if row.checksum != target.Checksum {
		return fmt.Errorf("recover interrupted migration: migration %s checksum mismatch (recorded %s, embedded %s); refusing recovery",
			name, row.checksum, target.Checksum)
	}
	if row.appliedStep != 0 {
		return fmt.Errorf("recover interrupted migration: SQLite migration %s has applied_steps_count=%d; expected 0 for a rolled-back transaction; refusing recovery",
			name, row.appliedStep)
	}
	if trimmed := strings.TrimSpace(row.logs); trimmed != "" {
		var logState remoteMigrationLog
		if err := json.Unmarshal([]byte(trimmed), &logState); err != nil {
			return fmt.Errorf("recover interrupted migration: SQLite migration %s has non-structured failure logs; cannot verify interruption state; refusing recovery", name)
		}
		if logState.Engine != string(EngineSQLite) || logState.State != "in_progress" ||
			logState.AppliedSteps != 0 || logState.TotalSteps != 1 {
			return fmt.Errorf("recover interrupted migration: SQLite migration %s failure log state %q/%q is not a verifiable interrupted state; refusing recovery",
				name, logState.Engine, logState.State)
		}
	}

	// SQLite records finished_at inside the same transaction as the schema
	// change, so an unfinished row means that transaction rolled back. Verify
	// database consistency and the absence of tables the migration creates as
	// defense in depth.
	var integrity string
	if err := handle.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil {
		return fmt.Errorf("recover interrupted migration: SQLite integrity_check: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(integrity), "ok") {
		return fmt.Errorf("recover interrupted migration: SQLite integrity_check returned %q; refusing recovery", integrity)
	}
	fkViolations, err := handle.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("recover interrupted migration: SQLite foreign_key_check: %w", err)
	}
	hasFKViolation := fkViolations.Next()
	if err := fkViolations.Err(); err != nil {
		_ = fkViolations.Close()
		return fmt.Errorf("recover interrupted migration: SQLite foreign_key_check: %w", err)
	}
	_ = fkViolations.Close()
	if hasFKViolation {
		return fmt.Errorf("recover interrupted migration: SQLite foreign_key_check reported violations; refusing recovery")
	}
	createdTables := sqliteCreatedTableNames(splitSQLStatements(target.SQL))
	for _, table := range createdTables {
		exists, err := sqliteTableExists(ctx, handle, table)
		if err != nil {
			return fmt.Errorf("recover interrupted migration: verify SQLite table %s: %w", table, err)
		}
		if exists {
			return fmt.Errorf("recover interrupted migration: migration %s live state does not match ledger: SQLite table %q exists although the transaction is recorded unfinished; refusing recovery", name, table)
		}
	}

	audit := remoteMigrationLog{
		State:         "recovered_rolled_back",
		Engine:        string(EngineSQLite),
		AppliedSteps:  0,
		TotalSteps:    1,
		ErrorCategory: "manual recovery verified",
		Error: fmt.Sprintf(
			"verified SQLite integrity_check=ok, foreign_key_check clean, applied_steps_count=0 and %d created table(s) absent; marking interrupted attempt rolled back for retry",
			len(createdTables)),
	}
	newLogs := strings.TrimSpace(row.logs)
	if newLogs != "" {
		newLogs += "\n"
	}
	newLogs += remoteLogJSON(audit)
	result, err := handle.ExecContext(ctx,
		`UPDATE "_prisma_migrations" SET "rolled_back_at" = ?, "logs" = ?
		  WHERE "id" = ? AND "finished_at" IS NULL AND "rolled_back_at" IS NULL`,
		time.Now().UnixMilli(), newLogs, row.id)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: mark migration %s rolled back: %w", name, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("recover interrupted migration: mark migration %s rolled back: %w", name, err)
	}
	if affected != 1 {
		return fmt.Errorf("recover interrupted migration: migration %s ledger row changed concurrently (updated %d rows, want 1)", name, affected)
	}
	return nil
}

func recoverInterruptedPostgresMigration(ctx context.Context, handle *sql.DB, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("recover interrupted migration: migration name is required")
	}
	migrations, err := LoadMigrationsFor(EnginePostgres)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: %w", err)
	}
	var target *Migration
	for i := range migrations {
		if migrations[i].Name == name {
			target = &migrations[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("recover interrupted migration: unknown migration %q (not in the embedded PostgreSQL set)", name)
	}
	statements := splitSQLStatements(target.SQL)
	if len(statements) == 0 {
		return fmt.Errorf("recover interrupted migration: migration %s has no executable statements", name)
	}
	relations, err := postgresCreatedRelations(statements)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: cannot verify migration %s against the live schema: %w", name, err)
	}

	conn, err := handle.Conn(ctx)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: acquire connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if err := acquireRemoteMigrationLock(ctx, conn, EnginePostgres); err != nil {
		return fmt.Errorf("recover interrupted migration: %w", err)
	}
	defer func() { _ = releaseRemoteMigrationLock(conn, EnginePostgres) }()

	exists, err := remoteMigrationsTableExists(ctx, conn, EnginePostgres)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: %w", err)
	}
	if !exists {
		return fmt.Errorf("recover interrupted migration: ledger table %s does not exist; no unfinished %q record", remoteMigrationsTable, name)
	}
	table := remoteLedgerName(EnginePostgres)
	type unfinishedRow struct {
		id          string
		checksum    string
		appliedStep int
		logs        string
	}
	rawRows, err := conn.QueryContext(ctx,
		"SELECT id, checksum, applied_steps_count, COALESCE(logs, '') FROM "+table+
			" WHERE engine = $1 AND migration_name = $2 AND finished_at IS NULL AND rolled_back_at IS NULL ORDER BY started_at ASC, id ASC",
		string(EnginePostgres), name)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: read ledger: %w", err)
	}
	var unfinished []unfinishedRow
	for rawRows.Next() {
		var row unfinishedRow
		if err := rawRows.Scan(&row.id, &row.checksum, &row.appliedStep, &row.logs); err != nil {
			_ = rawRows.Close()
			return fmt.Errorf("recover interrupted migration: scan ledger: %w", err)
		}
		unfinished = append(unfinished, row)
	}
	if err := rawRows.Err(); err != nil {
		_ = rawRows.Close()
		return fmt.Errorf("recover interrupted migration: iterate ledger: %w", err)
	}
	_ = rawRows.Close()

	if len(unfinished) == 0 {
		var finishedRows, rolledBackRows int
		if err := conn.QueryRowContext(ctx,
			"SELECT COALESCE(SUM(CASE WHEN finished_at IS NOT NULL AND rolled_back_at IS NULL THEN 1 ELSE 0 END), 0), "+
				"COALESCE(SUM(CASE WHEN rolled_back_at IS NOT NULL THEN 1 ELSE 0 END), 0) FROM "+table+
				" WHERE engine = $1 AND migration_name = $2",
			string(EnginePostgres), name).Scan(&finishedRows, &rolledBackRows); err != nil {
			return fmt.Errorf("recover interrupted migration: inspect existing records: %w", err)
		}
		switch {
		case finishedRows > 0:
			return fmt.Errorf("recover interrupted migration: migration %s is already applied; nothing to recover", name)
		case rolledBackRows > 0:
			return fmt.Errorf("recover interrupted migration: migration %s is already rolled back; repeated recovery is not allowed", name)
		default:
			return fmt.Errorf("recover interrupted migration: no unfinished %s record for migration %q", table, name)
		}
	}
	if len(unfinished) > 1 {
		return fmt.Errorf("recover interrupted migration: multiple unfinished records (%d) exist for %q; resolve manually", len(unfinished), name)
	}
	row := unfinished[0]
	var finishedRows int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+table+" WHERE engine = $1 AND migration_name = $2 AND finished_at IS NOT NULL",
		string(EnginePostgres), name).Scan(&finishedRows); err != nil {
		return fmt.Errorf("recover interrupted migration: inspect completed records: %w", err)
	}
	if finishedRows > 0 {
		return fmt.Errorf("recover interrupted migration: migration %s has both finished and unfinished ledger records; refusing recovery", name)
	}
	if row.checksum != target.Checksum {
		return fmt.Errorf("recover interrupted migration: migration %s checksum mismatch (recorded %s, embedded %s); refusing recovery",
			name, row.checksum, target.Checksum)
	}
	if row.appliedStep != 0 {
		return fmt.Errorf("recover interrupted migration: PostgreSQL migration %s has applied_steps_count=%d; expected 0 for a rolled-back transaction; refusing recovery",
			name, row.appliedStep)
	}
	if trimmed := strings.TrimSpace(row.logs); trimmed != "" {
		var logState remoteMigrationLog
		if err := json.Unmarshal([]byte(trimmed), &logState); err != nil {
			return fmt.Errorf("recover interrupted migration: PostgreSQL migration %s has non-structured failure logs; cannot verify interruption state; refusing recovery", name)
		}
		if logState.Engine != string(EnginePostgres) || logState.State != "in_progress" ||
			logState.AppliedSteps != 0 || logState.TotalSteps != len(statements) {
			return fmt.Errorf("recover interrupted migration: PostgreSQL migration %s failure log state %q/%q is not a verifiable interrupted state; refusing recovery",
				name, logState.Engine, logState.State)
		}
	}

	// PostgreSQL schema changes and finished_at commit atomically. An
	// unfinished row means the transaction rolled back; verify every relation
	// the migration creates is absent (and nothing pre-existing makes that
	// ambiguous) before allowing a retry.
	for _, relation := range relations {
		exists, err := postgresRelationExists(ctx, conn, relation)
		if err != nil {
			return fmt.Errorf("recover interrupted migration: verify PostgreSQL relation %s: %w", relation, err)
		}
		if exists {
			return fmt.Errorf("recover interrupted migration: migration %s live state does not match ledger: PostgreSQL relation %q exists although the transaction is recorded unfinished; refusing recovery", name, relation)
		}
	}

	audit := remoteMigrationLog{
		State:         "recovered_rolled_back",
		Engine:        string(EnginePostgres),
		AppliedSteps:  0,
		TotalSteps:    len(statements),
		ErrorCategory: "manual recovery verified",
		Error: fmt.Sprintf(
			"verified applied_steps_count=0 and all %d created relation(s) absent; marking interrupted attempt rolled back for retry",
			len(relations)),
	}
	newLogs := strings.TrimSpace(row.logs)
	if newLogs != "" {
		newLogs += "\n"
	}
	newLogs += remoteLogJSON(audit)
	result, err := conn.ExecContext(ctx,
		"UPDATE "+table+" SET rolled_back_at = $1, logs = $2 WHERE id = $3 AND finished_at IS NULL AND rolled_back_at IS NULL",
		time.Now().UnixMilli(), newLogs, row.id)
	if err != nil {
		return fmt.Errorf("recover interrupted migration: mark migration %s rolled back: %w", name, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("recover interrupted migration: mark migration %s rolled back: %w", name, err)
	}
	if affected != 1 {
		return fmt.Errorf("recover interrupted migration: migration %s ledger row changed concurrently (updated %d rows, want 1)", name, affected)
	}
	return nil
}

// splitSQLStatements splits the generated DDL by semicolons while respecting
// SQL comments and quoted strings/identifiers. The shipped migrations contain
// no procedural dollar-quoted blocks.
func splitSQLStatements(text string) []string {
	var out []string
	start := 0
	for i := 0; i < len(text); {
		switch {
		case text[i] == '-' && i+1 < len(text) && text[i+1] == '-':
			i += 2
			for i < len(text) && text[i] != '\n' {
				i++
			}
		case text[i] == '/' && i+1 < len(text) && text[i+1] == '*':
			i += 2
			for i+1 < len(text) && (text[i] != '*' || text[i+1] != '/') {
				i++
			}
			if i+1 < len(text) {
				i += 2
			} else {
				i = len(text)
			}
		case text[i] == '\'' || text[i] == '"' || text[i] == '`':
			quote := text[i]
			i++
			for i < len(text) {
				if quote != '`' && text[i] == '\\' {
					i += 2
					continue
				}
				if text[i] == quote {
					if i+1 < len(text) && text[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case text[i] == ';':
			if statement := strings.TrimSpace(text[start:i]); statement != "" {
				out = append(out, statement)
			}
			i++
			start = i
		default:
			i++
		}
	}
	if statement := strings.TrimSpace(text[start:]); statement != "" {
		out = append(out, statement)
	}
	return out
}
