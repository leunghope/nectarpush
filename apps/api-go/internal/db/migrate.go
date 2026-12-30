package db

// Migration bookkeeping compatible with Prisma's `_prisma_migrations` table.
//
// NectarPush is migrating its runtime from Node/Prisma to Go, but the database
// file stays shared between both implementations during the transition. The
// migrator below therefore has to be *byte-compatible* with Prisma Migrate:
//
//   - the three migration files are embedded verbatim (same bytes as Prisma's
//     migration.sql, so sha256(checksum) matches what Prisma recorded);
//   - `_prisma_migrations` is created with the exact DDL Prisma used;
//   - rows use INTEGER millisecond timestamps (not the textual values the DDL's
//     `DEFAULT current_timestamp` would produce), uuid v4 ids, and
//     `applied_steps_count = 1`.
//
// Transaction / PRAGMA strategy (measured, see docs/qa-evidence/go-migration/t1.3-run.txt):
// each migration runs in its own SQL transaction. Migration 0002 rebuilds the
// `User` table (DROP + RENAME) while `Channel` holds a foreign key to it. SQLite
// ignores `PRAGMA foreign_keys` *inside* a transaction (measured), so the
// migrator toggles it on the dedicated connection **before** BEGIN and restores
// `PRAGMA foreign_keys=ON` after COMMIT (also after a failed/rolled-back
// attempt). The migration file's own PRAGMA statements are still executed
// verbatim; inside the transaction they are no-ops, which is exactly why the
// connection-level toggle is required. Additionally `PRAGMA foreign_key_check`
// runs inside the transaction just before COMMIT, so a migration that would
// leave dangling references is rolled back instead of being recorded as
// applied. The statement-by-statement autocommit fallback from the task card is
// not used because the transactional path passes with data seeded.
//
// Bookkeeping lifecycle for one migration:
//
//	INSERT (started_at=now ms, finished_at=NULL, rolled_back_at=NULL, applied_steps_count=0)
//	BEGIN; execute migration SQL; PRAGMA foreign_key_check; COMMIT
//	success -> UPDATE finished_at=now ms, applied_steps_count=1
//	failure -> ROLLBACK; UPDATE rolled_back_at=now ms, logs=<error text> (finished_at stays NULL)
//
// A row with finished_at NULL and rolled_back_at NULL (crash window) makes the
// next run refuse to proceed, matching Prisma's "failed migration" behaviour. A
// row with rolled_back_at set is treated as not applied, so the migration can
// be retried; the historical rolled-back row is kept for audit.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

const (
	// DefaultDatabaseURL is used by the CLI when neither --db nor DATABASE_URL
	// is provided. It matches the production compose volume path.
	DefaultDatabaseURL = "file:/data/nectarpush.db"

	migrationsDir      = "migrations"
	migrationsTable    = "_prisma_migrations"
	migrationsFileGlob = migrationsDir + "/*.sql"
)

// prismaMigrationsDDL is the authoritative `_prisma_migrations` DDL, copied
// verbatim from stage-1.md §0 item 4 (measured from the live baseline DB's
// sqlite_master). Do not reformat: Prisma's status reader depends on the table
// shape, and T1.1's schema comparison excludes this table by name.
const prismaMigrationsDDL = `CREATE TABLE "_prisma_migrations" (
    "id" TEXT PRIMARY KEY NOT NULL,
    "checksum" TEXT NOT NULL,
    "finished_at" DATETIME,
    "migration_name" TEXT NOT NULL,
    "logs" TEXT,
    "rolled_back_at" DATETIME,
    "started_at" DATETIME NOT NULL DEFAULT current_timestamp,
    "applied_steps_count" INTEGER UNSIGNED NOT NULL DEFAULT 0
)`

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migration is one embedded migration file. Name is the Prisma bookkeeping
// name (filename without the .sql suffix); Checksum is sha256 of the raw bytes.
type Migration struct {
	Name     string
	SQL      string
	Checksum string
}

// MigrationStatus is the Prisma-compatible applied/pending accounting. Unknown
// and Interrupted are safety diagnostics: any non-empty value means the ledger
// cannot be continued and InspectMigrations/ApplyMigrations return an error.
type MigrationStatus struct {
	Applied      int
	Pending      int
	PendingNames []string
	// Unknown lists recorded migration names that are not part of the embedded
	// migration set. Unknown rows are rejected regardless of their state so an
	// older binary or a different application cannot silently share a ledger.
	Unknown []string
	// Interrupted lists recorded migrations that started but were neither
	// finished nor rolled back (crash window or partially applied MySQL DDL).
	Interrupted []string
}

// String renders the fixed CLI status line: "applied N, pending M". The
// applied/pending prefix is a stable contract with the CLI and scripts; safety
// diagnostics are appended only when present.
func (s MigrationStatus) String() string {
	line := fmt.Sprintf("applied %d, pending %d", s.Applied, s.Pending)
	if len(s.Interrupted) > 0 {
		line += fmt.Sprintf(", interrupted %d", len(s.Interrupted))
	}
	if len(s.Unknown) > 0 {
		line += fmt.Sprintf(", unknown %d", len(s.Unknown))
	}
	return line
}

// migrationTestHook is a test-only observation point invoked around migration
// statements so subprocess tests can pause a real migration and SIGKILL it at
// a deterministic point. Production builds never assign it (it stays nil) and
// no environment variable is consulted in production code. Only tests in this
// package set it.
var migrationTestHook func(stage, engine, migrationName string, step, total int)

func notifyMigrationTestHook(stage, engine, migrationName string, step, total int) {
	if migrationTestHook != nil {
		migrationTestHook(stage, engine, migrationName, step, total)
	}
}

var (
	migrationURLPattern        = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://[^\s"'<>]+`)
	migrationCredentialPattern = regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|dsn|sslrootcert|ssl-ca)\s*[=:]\s*[^\s,;)]+`)
	mysqlAccountPattern        = regexp.MustCompile(`'[^']*'@'[^']*'`)
	pgAccountPattern           = regexp.MustCompile(`(?i)(for user\s+)"[^"]*"`)
)

// sanitizeMigrationDiagnosticText removes credentials and URL userinfo from a
// driver/SQL error before it is written to a migration ledger or returned to a
// caller. Diagnostics such as "no such table: Name" stay intact.
func sanitizeMigrationDiagnosticText(text string) string {
	text = strings.TrimSpace(text)
	text = migrationURLPattern.ReplaceAllString(text, "[redacted-url]")
	text = migrationCredentialPattern.ReplaceAllString(text, "$1=[redacted]")
	text = mysqlAccountPattern.ReplaceAllString(text, "'[redacted]'@'[redacted]'")
	text = pgAccountPattern.ReplaceAllString(text, `$1"[redacted]"`)
	runes := []rune(text)
	if len(runes) > 600 {
		text = string(runes[:600]) + "…"
	}
	return text
}

func sanitizeMigrationError(err error) string {
	if err == nil {
		return ""
	}
	return sanitizeMigrationDiagnosticText(err.Error())
}

// recordedMigration is one normalized ledger row used by the shared history
// validation for SQLite and the remote engines.
type recordedMigration struct {
	Name       string
	Checksum   string
	Finished   bool
	RolledBack bool
}

// validateMigrationHistory enforces the migration-history contract shared by
// all engines: recorded names must belong to the embedded set (finished or
// not), no row may be unfinished (started without finish/rollback), applied
// checksums must match the embedded bytes, and conflicting applied rows are
// rejected. It is pure: callers load the ledger rows first.
func validateMigrationHistory(migrations []Migration, rows []recordedMigration, ledgerTable string) (MigrationStatus, error) {
	var status MigrationStatus
	migrations = sortMigrations(migrations)
	known := make(map[string]struct{}, len(migrations))
	for _, migration := range migrations {
		known[migration.Name] = struct{}{}
	}

	var unknown []string
	unknownSeen := make(map[string]bool)
	var interrupted []string
	interruptedSeen := make(map[string]bool)
	applied := make(map[string]string)
	var conflicts []string

	for _, row := range rows {
		if _, ok := known[row.Name]; !ok {
			if !unknownSeen[row.Name] {
				unknownSeen[row.Name] = true
				unknown = append(unknown, row.Name)
			}
		}
		if !row.Finished && !row.RolledBack {
			if !interruptedSeen[row.Name] {
				interruptedSeen[row.Name] = true
				interrupted = append(interrupted, row.Name)
			}
		}
		if row.Finished && !row.RolledBack {
			if previous, ok := applied[row.Name]; ok && previous != row.Checksum {
				conflicts = append(conflicts, fmt.Sprintf("%s (recorded %s and %s)", row.Name, previous, row.Checksum))
			}
			applied[row.Name] = row.Checksum
		}
	}

	var drifted []string
	for _, migration := range migrations {
		checksum, ok := applied[migration.Name]
		if !ok {
			status.Pending++
			status.PendingNames = append(status.PendingNames, migration.Name)
			continue
		}
		if checksum != migration.Checksum {
			drifted = append(drifted, fmt.Sprintf(
				"%s (recorded %s, embedded %s)", migration.Name, checksum, migration.Checksum))
			continue
		}
		status.Applied++
	}
	status.Unknown = unknown
	status.Interrupted = interrupted

	if len(unknown) > 0 {
		return status, fmt.Errorf(
			"unknown migration version(s) recorded in %s: %s (not part of the embedded migration set; refusing to continue)",
			ledgerTable, strings.Join(unknown, ", "))
	}
	if len(interrupted) > 0 {
		return status, fmt.Errorf(
			"unfinished migration(s) in %s: %s (finished_at and rolled_back_at are both NULL; resolve manually before migrating)",
			ledgerTable, strings.Join(interrupted, ", "))
	}
	if len(conflicts) > 0 {
		return status, fmt.Errorf(
			"conflicting applied migration rows for %s; refusing to continue on a database whose migration history is ambiguous",
			strings.Join(conflicts, "; "))
	}
	if len(drifted) > 0 {
		return status, fmt.Errorf(
			"migration checksum mismatch for %s; refusing to continue on a database whose applied migration history differs from the embedded files",
			strings.Join(drifted, "; "))
	}
	return status, nil
}

// LoadMigrations returns the embedded migrations in filename order (which is
// also timestamp order) with their sha256 checksums.
func LoadMigrations() ([]Migration, error) {
	entries, err := fs.ReadDir(migrationFiles, migrationsDir)
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	// fs.ReadDir already sorts by filename, but keep the sort explicit: the
	// apply order is part of the compatibility guarantee.
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	result := make([]Migration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		raw, err := migrationFiles.ReadFile(migrationsDir + "/" + entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read embedded migration %s: %w", entry.Name(), err)
		}
		sum := sha256.Sum256(raw)
		result = append(result, Migration{
			Name:     strings.TrimSuffix(entry.Name(), ".sql"),
			SQL:      string(raw),
			Checksum: hex.EncodeToString(sum[:]),
		})
	}
	if len(result) == 0 {
		return nil, errors.New("no embedded migrations found")
	}
	return result, nil
}

// DatabasePath resolves a DATABASE_URL-style value to a SQLite file path.
// Prisma URLs come as "file:/data/nectarpush.db" (a URL), while the CLI's
// --db flag takes a plain path; both are accepted. Query/fragment parts are
// dropped because only the file path is used by this migrator.
func DatabasePath(databaseURL string) (string, error) {
	raw := strings.TrimSpace(databaseURL)
	if raw == "" {
		raw = DefaultDatabaseURL
	}
	if !strings.HasPrefix(raw, "file:") {
		if raw == "" {
			return "", errors.New("empty database path")
		}
		return raw, nil
	}

	rest := strings.TrimPrefix(raw, "file:")
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	// "file:///data/x.db" -> "///data/x.db" -> "/data/x.db"; "file:/data/x.db"
	// keeps its single leading slash; "file:./dev.db" stays relative.
	rest = strings.TrimPrefix(rest, "//")
	path, err := url.PathUnescape(rest)
	if err != nil {
		return "", fmt.Errorf("decode database path %q: %w", raw, err)
	}
	if path == "" {
		return "", fmt.Errorf("database URL %q has an empty file path", raw)
	}
	return path, nil
}

// OpenDatabase resolves the configured URL and opens the matching engine.
// SQLite accepts the historical plain path and file: URL forms unchanged.
func OpenDatabase(databaseURL string) (*sql.DB, error) {
	handle, _, err := OpenDatabaseWithEngine(databaseURL)
	return handle, err
}

// OpenSQLite is the shared pool configuration for the CLI and the HTTP server.
func OpenSQLite(dsn string) (*sql.DB, error) {
	// Migrations restore foreign keys only on their own connection. Apply the
	// schema's CASCADE and SET NULL rules on restarts and pool replacements too.
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	db, err := sql.Open("sqlite", dsn+separator+"_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	// SQLite allows a single writer.
	db.SetMaxOpenConns(1)
	registerEngine(db, EngineSQLite)
	return db, nil
}

// ensureMigrationsTable creates `_prisma_migrations` with Prisma's exact DDL
// when it does not exist yet. This runs for --check too so the status can be
// reported on a brand-new database.
func ensureMigrationsTable(ctx context.Context, handle *sql.DB) error {
	var count int
	if err := handle.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
		migrationsTable,
	).Scan(&count); err != nil {
		return fmt.Errorf("inspect sqlite_master: %w", err)
	}
	if count > 0 {
		return nil
	}
	if _, err := handle.ExecContext(ctx, prismaMigrationsDDL); err != nil {
		return fmt.Errorf("create %s: %w", migrationsTable, err)
	}
	return nil
}

// loadSQLiteLedger reads every Prisma ledger row (including rolled-back audit
// rows) so validateMigrationHistory can rejected unknown versions and
// unfinished rows consistently across all three engines.
func loadSQLiteLedger(ctx context.Context, handle *sql.DB) ([]recordedMigration, error) {
	rows, err := handle.QueryContext(ctx,
		`SELECT "migration_name", "checksum",
		        CASE WHEN "finished_at" IS NOT NULL THEN 1 ELSE 0 END,
		        CASE WHEN "rolled_back_at" IS NOT NULL THEN 1 ELSE 0 END
		 FROM "_prisma_migrations"
		 ORDER BY "started_at" ASC, "id" ASC`)
	if err != nil {
		return nil, fmt.Errorf("query migration ledger: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ledger []recordedMigration
	for rows.Next() {
		var row recordedMigration
		var finished, rolledBack int
		if err := rows.Scan(&row.Name, &row.Checksum, &finished, &rolledBack); err != nil {
			return nil, fmt.Errorf("scan migration ledger: %w", err)
		}
		row.Finished = finished != 0
		row.RolledBack = rolledBack != 0
		ledger = append(ledger, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate migration ledger: %w", err)
	}
	return ledger, nil
}

// sortMigrations returns a copy ordered by filename (== timestamp order). The
// embedded loader already sorts; the explicit copy also protects the test
// injection boundary and makes apply order a property of the function rather
// than of the caller's slice.
func sortMigrations(migrations []Migration) []Migration {
	ordered := make([]Migration, len(migrations))
	copy(ordered, migrations)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })
	return ordered
}

// InspectMigrations creates the bookkeeping table if needed and reports how
// many embedded migrations are applied vs pending. It fails (without applying
// anything) when an applied checksum no longer matches the embedded bytes, or
// when a migration was left unfinished.
func InspectMigrations(ctx context.Context, handle *sql.DB) (MigrationStatus, error) {
	engine := EngineOf(handle)
	migrations, err := LoadMigrationsFor(engine)
	if err != nil {
		return MigrationStatus{}, err
	}
	if engine != EngineSQLite {
		return inspectRemoteMigrations(ctx, handle, engine, migrations)
	}
	return inspectMigrations(ctx, handle, migrations)
}

// inspectMigrations is InspectMigrations with an explicit migration list so
// tests can inject failure/rollback scenarios without touching real files.
func inspectMigrations(ctx context.Context, handle *sql.DB, migrations []Migration) (MigrationStatus, error) {
	migrations = sortMigrations(migrations)

	if err := ensureMigrationsTable(ctx, handle); err != nil {
		return MigrationStatus{}, err
	}
	ledger, err := loadSQLiteLedger(ctx, handle)
	if err != nil {
		return MigrationStatus{}, err
	}
	return validateMigrationHistory(migrations, ledger, migrationsTable)
}

// applyMigration records and executes exactly one migration.
//
// The connection-level PRAGMA toggles are load-bearing: SQLite ignores
// `PRAGMA foreign_keys` issued inside a transaction (measured), and migration
// 0002 rebuilds `User` while `Channel` holds a FK to it. The toggle therefore
// happens on the pinned connection before BEGIN and is restored to ON after
// COMMIT / after failure bookkeeping.
func applyMigration(ctx context.Context, handle *sql.DB, migration Migration) error {
	conn, err := handle.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// Must be outside any transaction; a no-op inside one.
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return fmt.Errorf("disable foreign_keys before migration %s: %w", migration.Name, err)
	}

	id := uuid.NewString()
	startedAt := time.Now().UnixMilli()
	if _, err := conn.ExecContext(ctx,
		`INSERT INTO "_prisma_migrations"
         ("id", "checksum", "migration_name", "started_at", "finished_at", "rolled_back_at", "logs", "applied_steps_count")
         VALUES (?, ?, ?, ?, NULL, NULL, NULL, 0)`,
		id, migration.Checksum, migration.Name, startedAt,
	); err != nil {
		restoreErr := restoreForeignKeys(ctx, conn)
		return combineRestoreErr(fmt.Errorf("record start of migration %s: %w", migration.Name, err), restoreErr, migration.Name)
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		restoreErr := restoreForeignKeys(ctx, conn)
		// No transaction was opened, so no migration SQL ran: marking the row
		// rolled back is truthful even in a partial-DDL engine.
		if recordErr := recordFailedMigration(ctx, conn, id, sanitizeMigrationError(err)); recordErr != nil {
			return fmt.Errorf("begin transaction for migration %s: %w; additionally failed to record the failure: %v",
				migration.Name, err, recordErr)
		}
		return combineRestoreErr(fmt.Errorf("begin transaction for migration %s: %w", migration.Name, err), restoreErr, migration.Name)
	}

	if _, err := tx.ExecContext(ctx, migration.SQL); err != nil {
		return failSQLiteMigration(ctx, conn, tx, id, migration,
			fmt.Errorf("execute migration %s: %w", migration.Name, err))
	}
	// Deterministic test observation point after the migration SQL has executed
	// in the open transaction and before commit. No-op in production.
	notifyMigrationTestHook("sqlite_after_sql", string(EngineSQLite), migration.Name, 0, 0)

	// Guard against a migration that commits dangling references. This is a
	// read-only pragma that scans the whole database, so it works with
	// foreign_keys temporarily OFF. Violations roll the transaction back.
	if err := checkForeignKeysTx(ctx, tx); err != nil {
		return failSQLiteMigration(ctx, conn, tx, id, migration, err)
	}

	// Finish bookkeeping inside the same transaction so schema and ledger
	// commit atomically: a crash or commit error can never leave applied DDL
	// with finished_at NULL (or a finished row without its schema).
	finishedAt := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		`UPDATE "_prisma_migrations" SET "finished_at" = ?, "applied_steps_count" = 1
		 WHERE "id" = ? AND "finished_at" IS NULL AND "rolled_back_at" IS NULL`,
		finishedAt, id,
	); err != nil {
		return failSQLiteMigration(ctx, conn, tx, id, migration,
			fmt.Errorf("record finish of migration %s: %w", migration.Name, err))
	}

	if err := tx.Commit(); err != nil {
		return handleSQLiteCommitFailure(ctx, conn, id, migration, err)
	}

	if restoreErr := restoreForeignKeys(ctx, conn); restoreErr != nil {
		return fmt.Errorf("migration %s applied and recorded, but restoring PRAGMA foreign_keys=ON failed: %w", migration.Name, restoreErr)
	}
	return nil
}

// failSQLiteMigration rolls back the migration transaction (when one is still
// open) and records the failure truthfully on the started row. A confirmed
// rollback writes rolled_back_at + sanitized logs; a failed rollback leaves
// rolled_back_at NULL and records only logs so --check/--apply keep rejecting
// until an operator resolves it. FK enforcement is restored in every path.
func failSQLiteMigration(ctx context.Context, conn *sql.Conn, tx *sql.Tx, id string, migration Migration, cause error) error {
	bookkeepingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	rollbackErr := error(nil)
	if tx != nil {
		rollbackErr = tx.Rollback()
		if errors.Is(rollbackErr, sql.ErrTxDone) {
			rollbackErr = nil
		}
	}
	rolledBack := rollbackErr == nil
	safeCause := sanitizeMigrationError(cause)

	var recordErr error
	if rolledBack {
		recordErr = recordFailedMigration(bookkeepingCtx, conn, id, safeCause)
	} else {
		recordErr = recordMigrationLogs(bookkeepingCtx, conn, id, fmt.Sprintf(
			"migration %s failed and rollback failed; transaction outcome unknown (not marked rolled back): %s; rollback error: %s",
			migration.Name, safeCause, sanitizeMigrationError(rollbackErr)))
	}
	restoreErr := restoreForeignKeys(bookkeepingCtx, conn)

	var errs []string
	if rolledBack {
		errs = append(errs, fmt.Sprintf("migration %s failed and was rolled back: %s", migration.Name, safeCause))
	} else {
		errs = append(errs, fmt.Sprintf(
			"migration %s failed and rollback failed; transaction outcome unknown (not marked rolled back): %s; rollback error: %s",
			migration.Name, safeCause, sanitizeMigrationError(rollbackErr)))
	}
	if recordErr != nil {
		if rolledBack {
			errs = append(errs, fmt.Sprintf("recording rolled_back_at/logs failed: %v", recordErr))
		} else {
			errs = append(errs, fmt.Sprintf("recording failure logs failed: %v", recordErr))
		}
	}
	if restoreErr != nil {
		errs = append(errs, restoreErr.Error())
	}
	return errors.New(strings.Join(errs, "; "))
}

// handleSQLiteCommitFailure classifies a Commit error without claiming a
// rollback that did not happen. Because finished_at is updated in the same
// transaction, a committed transaction always has finished_at set and an
// uncommitted one never does; when the ledger can be read we use that to
// distinguish "commit actually succeeded" from "transaction rolled back".
func handleSQLiteCommitFailure(ctx context.Context, conn *sql.Conn, id string, migration Migration, commitErr error) error {
	bookkeepingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	safeCause := sanitizeMigrationError(commitErr)

	var finished sql.NullInt64
	queryErr := conn.QueryRowContext(bookkeepingCtx,
		`SELECT "finished_at" FROM "_prisma_migrations" WHERE "id" = ?`, id).Scan(&finished)
	restoreErr := restoreForeignKeys(bookkeepingCtx, conn)

	if queryErr == nil && finished.Valid {
		// The transaction (schema + finished_at) is confirmed committed.
		if restoreErr != nil {
			return fmt.Errorf("migration %s committed and is recorded, but restoring PRAGMA foreign_keys=ON failed: %w", migration.Name, restoreErr)
		}
		return nil
	}
	if queryErr != nil {
		_ = recordMigrationLogs(bookkeepingCtx, conn, id, fmt.Sprintf(
			"migration %s commit state unknown; ledger row left unfinished: %s", migration.Name, safeCause))
		msg := fmt.Sprintf("migration %s commit state unknown; ledger row left unfinished and requires manual verification: %s", migration.Name, safeCause)
		if restoreErr != nil {
			msg += "; " + restoreErr.Error()
		}
		return errors.New(msg)
	}

	// finished_at is NULL, so the transaction did not commit: the schema
	// changes were rolled back with it. Record the rolled-back audit row.
	recordErr := recordFailedMigration(bookkeepingCtx, conn, id, fmt.Sprintf("commit migration %s: %s", migration.Name, safeCause))
	msg := fmt.Sprintf("migration %s failed and was rolled back (commit error: %s)", migration.Name, safeCause)
	if recordErr != nil {
		msg += fmt.Sprintf("; recording rolled_back_at/logs failed: %v", recordErr)
	}
	if restoreErr != nil {
		msg += "; " + restoreErr.Error()
	}
	return errors.New(msg)
}

// recordMigrationLogs records sanitized diagnostic text without claiming a
// rollback; the row remains unfinished so the next run refuses to continue.
func recordMigrationLogs(ctx context.Context, conn *sql.Conn, id, logs string) error {
	_, err := conn.ExecContext(ctx,
		`UPDATE "_prisma_migrations" SET "logs" = ? WHERE "id" = ? AND "finished_at" IS NULL AND "rolled_back_at" IS NULL`,
		logs, id)
	if err != nil {
		return fmt.Errorf("record migration failure logs: %w", err)
	}
	return nil
}

// recordFailedMigration marks the started row as rolled back with the error
// text. finished_at is deliberately not touched: it must stay NULL for a
// migration that never completed.
func recordFailedMigration(ctx context.Context, conn *sql.Conn, id, cause string) error {
	rolledBackAt := time.Now().UnixMilli()
	result, err := conn.ExecContext(ctx,
		`UPDATE "_prisma_migrations" SET "rolled_back_at" = ?, "logs" = ?
		 WHERE "id" = ? AND "finished_at" IS NULL AND "rolled_back_at" IS NULL`,
		rolledBackAt, cause, id,
	)
	if err != nil {
		return fmt.Errorf("record rolled_back_at/logs: %w", err)
	}
	if affected, err := result.RowsAffected(); err == nil && affected != 1 {
		return fmt.Errorf("record rolled_back_at/logs: updated %d rows, want 1", affected)
	}
	return nil
}

// restoreForeignKeys re-enables foreign key enforcement on the pinned
// connection. It runs outside the migration transaction on both success and
// failure so a later connection user never inherits enforcement silently OFF.
func restoreForeignKeys(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return fmt.Errorf("restore PRAGMA foreign_keys=ON: %w", err)
	}
	return nil
}

func combineRestoreErr(err, restoreErr error, migrationName string) error {
	if restoreErr == nil {
		return err
	}
	return fmt.Errorf("%v; migration %s: %w", err, migrationName, restoreErr)
}

// checkForeignKeysTx runs `PRAGMA foreign_key_check` inside the migration
// transaction and turns any violation into an error (causing a rollback).
func checkForeignKeysTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("foreign_key_check: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var violations []string
	for rows.Next() {
		var table string
		var rowid sql.NullInt64
		var parent string
		var fkid int
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("scan foreign_key_check: %w", err)
		}
		violations = append(violations, fmt.Sprintf("table %q rowid %v references %q (fk %d)", table, rowid, parent, fkid))
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate foreign_key_check: %w", err)
	}
	if len(violations) > 0 {
		return fmt.Errorf("migration would leave foreign key violations: %s", strings.Join(violations, "; "))
	}
	return nil
}

// ApplyMigrations applies every pending embedded migration in filename order,
// skipping migrations already recorded in `_prisma_migrations`. Applied
// checksums are validated first; a mismatch aborts before anything is applied.
func ApplyMigrations(ctx context.Context, handle *sql.DB) (MigrationStatus, error) {
	engine := EngineOf(handle)
	migrations, err := LoadMigrationsFor(engine)
	if err != nil {
		return MigrationStatus{}, err
	}
	if engine != EngineSQLite {
		return applyRemoteMigrations(ctx, handle, engine, migrations)
	}
	return applyMigrations(ctx, handle, migrations)
}

// applyMigrations is ApplyMigrations with an explicit migration list so tests
// can inject a deliberately failing migration without touching the embedded
// files.
func applyMigrations(ctx context.Context, handle *sql.DB, migrations []Migration) (MigrationStatus, error) {
	migrations = sortMigrations(migrations)
	unlock, err := lockSQLiteMigrationDatabase(ctx, handle)
	if err != nil {
		return MigrationStatus{}, err
	}
	defer func() { _ = unlock() }()

	status, err := inspectMigrations(ctx, handle, migrations)
	if err != nil {
		return status, err
	}

	pending := make(map[string]bool, len(status.PendingNames))
	for _, name := range status.PendingNames {
		pending[name] = true
	}

	for _, migration := range migrations {
		if !pending[migration.Name] {
			continue
		}
		if err := applyMigration(ctx, handle, migration); err != nil {
			// The bookkeeping row now describes the failure; report the
			// authoritative state if it can be read, but keep the apply error.
			if refreshed, inspectErr := inspectMigrations(ctx, handle, migrations); inspectErr == nil {
				return refreshed, err
			}
			return status, err
		}
		delete(pending, migration.Name)
	}

	// Re-read instead of incrementing counters: the returned status is the
	// authoritative applied/pending accounting after all writes.
	return inspectMigrations(ctx, handle, migrations)
}
