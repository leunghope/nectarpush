package db

// Tests for the Prisma-compatible migrator (stage 1 / T1.3).
//
// The failure-path tests use the internal applyMigrations/inspectMigrations
// entry points with an injected migration definition. Real migration files are
// never modified or copied, so the embedded checksums remain the Prisma ones.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// Authoritative checksums from stage-1.md §0 item 3 (measured on the baseline).
const (
	checksumInit     = "4d117ebf4066025bf8975c28e5f073259949b1aad6a2b35fa637470847a3fd2f"
	checksumOAuth    = "0007fd909dbd22ba42861ec7d5897cc6e7af81c950b811fd59ceee17444717d9"
	checksumWebhook  = "8e1d5b14c811fb13e54af8f5da7724155798b40d66b586fbd7d130c2f04f0721"
	initMigration    = "20261108152739_init"
	oauthMigration   = "20261113035000_oauth_bindings"
	webhookMigration = "20261114160000_rename_custom_to_webhook"
)

func openMigrateTestDB(t *testing.T) *sql.DB {
	t.Helper()
	handle, err := sql.Open("sqlite", t.TempDir()+"/migrate.db")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	handle.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = handle.Close() })
	return handle
}

func mustMigrations(t *testing.T) []Migration {
	t.Helper()
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	return migrations
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func mustInspect(t *testing.T, handle *sql.DB) MigrationStatus {
	t.Helper()
	status, err := InspectMigrations(context.Background(), handle)
	if err != nil {
		t.Fatalf("InspectMigrations: %v", err)
	}
	return status
}

func mustApply(t *testing.T, handle *sql.DB) MigrationStatus {
	t.Helper()
	status, err := ApplyMigrations(context.Background(), handle)
	if err != nil {
		t.Fatalf("ApplyMigrations: %v", err)
	}
	return status
}

func tableExists(t *testing.T, handle *sql.DB, table string) bool {
	t.Helper()
	var count int
	if err := handle.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
		t.Fatalf("query sqlite_master for %s: %v", table, err)
	}
	return count > 0
}

func columnExists(t *testing.T, handle *sql.DB, table, column string) bool {
	t.Helper()
	var count int
	if err := handle.QueryRow(
		`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&count); err != nil {
		t.Fatalf("query pragma_table_info(%s) for %s: %v", table, column, err)
	}
	return count > 0
}

func queryCount(t *testing.T, handle *sql.DB, query string, args ...any) int {
	t.Helper()
	var count int
	if err := handle.QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return count
}

// bookkeepingRow mirrors one `_prisma_migrations` row with nullable columns.
type bookkeepingRow struct {
	ID                string
	Checksum          string
	FinishedAt        sql.NullInt64
	MigrationName     string
	Logs              sql.NullString
	RolledBackAt      sql.NullInt64
	StartedAt         sql.NullInt64
	AppliedStepsCount sql.NullInt64
}

func loadBookkeeping(t *testing.T, handle *sql.DB) []bookkeepingRow {
	t.Helper()
	rows, err := handle.Query(
		`SELECT "id", "checksum", "finished_at", "migration_name", "logs", "rolled_back_at",
		        "started_at", "applied_steps_count"
		   FROM "_prisma_migrations" ORDER BY "started_at", "id"`)
	if err != nil {
		t.Fatalf("query bookkeeping: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var result []bookkeepingRow
	for rows.Next() {
		var row bookkeepingRow
		if err := rows.Scan(
			&row.ID, &row.Checksum, &row.FinishedAt, &row.MigrationName, &row.Logs,
			&row.RolledBackAt, &row.StartedAt, &row.AppliedStepsCount,
		); err != nil {
			t.Fatalf("scan bookkeeping: %v", err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate bookkeeping: %v", err)
	}
	return result
}

func TestMigrateEmbeddedFileChecksums(t *testing.T) {
	migrations := mustMigrations(t)
	if len(migrations) != 3 {
		t.Fatalf("got %d embedded migrations, want 3", len(migrations))
	}

	want := []struct {
		name     string
		checksum string
	}{
		{initMigration, checksumInit},
		{oauthMigration, checksumOAuth},
		{webhookMigration, checksumWebhook},
	}
	for i, expected := range want {
		migration := migrations[i]
		if migration.Name != expected.name {
			t.Errorf("migration[%d].Name = %q, want %q (filename order)", i, migration.Name, expected.name)
		}
		if migration.Checksum != expected.checksum {
			t.Errorf("migration %s checksum = %s, want %s", migration.Name, migration.Checksum, expected.checksum)
		}
		if !strings.Contains(migration.SQL, "CREATE TABLE") && !strings.Contains(migration.SQL, "UPDATE") {
			t.Errorf("migration %s does not look like migration SQL", migration.Name)
		}
	}
}

// (a) An empty database reports 0/3, applies all three, and ends at 3/0 with
// the final schema shape (User rebuilt, OAuthBinding added).
func TestMigrateEmptyDatabase(t *testing.T) {
	handle := openMigrateTestDB(t)

	status := mustInspect(t, handle)
	if status.Applied != 0 || status.Pending != 3 {
		t.Fatalf("empty db status = %s, want applied 0, pending 3", status)
	}
	if len(status.PendingNames) != 3 {
		t.Fatalf("PendingNames = %v, want 3 names", status.PendingNames)
	}

	applied := mustApply(t, handle)
	if applied.Applied != 3 || applied.Pending != 0 || len(applied.PendingNames) != 0 {
		t.Fatalf("after apply = %s (pending names %v), want applied 3, pending 0", applied, applied.PendingNames)
	}

	final := mustInspect(t, handle)
	if final.Applied != 3 || final.Pending != 0 {
		t.Fatalf("re-inspect = %s, want applied 3, pending 0", final)
	}

	for _, table := range []string{
		"User", "OAuthBinding", "Channel", "Message", "MessageDelivery",
		"Webhook", "Option", "EmailCode",
	} {
		if !tableExists(t, handle, table) {
			t.Errorf("final schema is missing table %q", table)
		}
	}
	if columnExists(t, handle, "User", "oauthProvider") || columnExists(t, handle, "User", "oauthId") {
		t.Errorf("User still has the legacy oauthProvider/oauthId columns after migration 0002")
	}
	if !columnExists(t, handle, "OAuthBinding", "userId") {
		t.Errorf("OAuthBinding is missing userId")
	}
	if got := queryCount(t, handle, `SELECT count(*) FROM "_prisma_migrations"`); got != 3 {
		t.Errorf("bookkeeping rows = %d, want 3", got)
	}
}

// (b) Applying again is a no-op: same rows, same ids, same timestamps.
func TestMigrateIdempotent(t *testing.T) {
	handle := openMigrateTestDB(t)
	mustApply(t, handle)

	first := loadBookkeeping(t, handle)
	if len(first) != 3 {
		t.Fatalf("bookkeeping rows = %d, want 3", len(first))
	}

	status := mustApply(t, handle)
	if status.Applied != 3 || status.Pending != 0 {
		t.Fatalf("second apply = %s, want applied 3, pending 0", status)
	}

	second := loadBookkeeping(t, handle)
	if len(second) != 3 {
		t.Fatalf("bookkeeping rows after re-apply = %d, want 3 (no duplicate rows)", len(second))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Errorf("bookkeeping row %d changed on idempotent re-apply:\n before=%+v\n after =%+v", i, first[i], second[i])
		}
	}
}

// (c) An applied migration whose recorded checksum differs from the embedded
// bytes is reported as an error and nothing is applied.
func TestMigrateChecksumMismatch(t *testing.T) {
	ctx := context.Background()
	handle := openMigrateTestDB(t)
	mustApply(t, handle)

	if _, err := handle.ExecContext(ctx,
		`UPDATE "_prisma_migrations" SET "checksum" = ? WHERE "migration_name" = ?`,
		strings.Repeat("0", 64), oauthMigration,
	); err != nil {
		t.Fatalf("tamper checksum: %v", err)
	}

	if _, err := InspectMigrations(ctx, handle); err == nil {
		t.Fatal("InspectMigrations accepted a checksum mismatch")
	} else if !strings.Contains(err.Error(), "checksum mismatch") || !strings.Contains(err.Error(), oauthMigration) {
		t.Fatalf("InspectMigrations error = %v, want it to name the checksum mismatch and %s", err, oauthMigration)
	}

	status, err := ApplyMigrations(ctx, handle)
	if err == nil {
		t.Fatal("ApplyMigrations accepted a checksum mismatch")
	}
	if !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("ApplyMigrations error = %v, want checksum mismatch", err)
	}
	if len(status.PendingNames) != 0 || status.Applied != 2 {
		t.Fatalf("ApplyMigrations status = %+v, want the 2 matching migrations and no pending list on a mismatch", status)
	}

	if got := queryCount(t, handle, `SELECT count(*) FROM "_prisma_migrations"`); got != 3 {
		t.Errorf("bookkeeping rows = %d after rejected apply, want 3 (nothing new applied)", got)
	}
}

// (d) A migration that fails mid-file must not leave half-applied schema, must
// record rolled_back_at + logs, and must leave finished_at NULL. The bad
// migration is injected through the internal entry point, never written to the
// embedded migrations directory.
func TestMigrateInjectedFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	handle := openMigrateTestDB(t)
	embedded := mustMigrations(t)

	badName := "20990101000000_injected_failure"
	badSQL := `CREATE TABLE "HalfApplied" ("id" INTEGER NOT NULL PRIMARY KEY);
INSERT INTO "TableThatDoesNotExist" ("value") VALUES (1);
`
	bad := Migration{
		Name:     badName,
		SQL:      badSQL,
		Checksum: sha256Hex([]byte(badSQL)),
	}
	injected := []Migration{embedded[0], bad}

	status, err := applyMigrations(ctx, handle, injected)
	if err == nil {
		t.Fatal("applyMigrations accepted a failing migration")
	}
	if !strings.Contains(err.Error(), badName) || !strings.Contains(err.Error(), "TableThatDoesNotExist") {
		t.Fatalf("apply error = %v, want it to name %s and the failing statement", err, badName)
	}
	// The good migration applied; the injected one is still pending.
	if status.Applied != 1 || status.Pending != 1 {
		t.Fatalf("status after failure = %+v, want applied 1, pending 1", status)
	}

	if tableExists(t, handle, "HalfApplied") {
		t.Error("HalfApplied survived the failed migration: transaction rollback did not cover the whole file")
	}
	if got := queryCount(t, handle,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'User'`); got != 1 {
		t.Errorf("initial migration should still be applied (User table), got count %d", got)
	}

	rows := loadBookkeeping(t, handle)
	if len(rows) != 2 {
		t.Fatalf("bookkeeping rows = %d, want 2 (one applied, one rolled back)", len(rows))
	}
	var failed *bookkeepingRow
	for i := range rows {
		if rows[i].MigrationName == badName {
			failed = &rows[i]
			break
		}
	}
	if failed == nil {
		t.Fatalf("no bookkeeping row for %s", badName)
	}
	if failed.FinishedAt.Valid {
		t.Errorf("failed migration has finished_at = %v, want NULL", failed.FinishedAt.Int64)
	}
	if !failed.RolledBackAt.Valid {
		t.Error("failed migration has NULL rolled_back_at")
	}
	if failed.RolledBackAt.Int64 <= 0 {
		t.Errorf("rolled_back_at = %d, want a positive int64 millisecond timestamp", failed.RolledBackAt.Int64)
	}
	if !failed.Logs.Valid || !strings.Contains(failed.Logs.String, "TableThatDoesNotExist") {
		t.Errorf("logs = %+v, want the SQLite error text", failed.Logs)
	}
	if failed.AppliedStepsCount.Valid && failed.AppliedStepsCount.Int64 != 0 {
		t.Errorf("failed migration applied_steps_count = %d, want 0", failed.AppliedStepsCount.Int64)
	}
}

// A rolled-back row is audit history, not an applied migration: the status
// counts it as pending and a later apply can re-run it, appending a new row.
func TestMigrateRolledBackRowRetried(t *testing.T) {
	ctx := context.Background()
	handle := openMigrateTestDB(t)
	migrations := mustMigrations(t)

	if err := ensureMigrationsTable(ctx, handle); err != nil {
		t.Fatalf("ensureMigrationsTable: %v", err)
	}
	now := time.Now().UnixMilli()
	if _, err := handle.ExecContext(ctx,
		`INSERT INTO "_prisma_migrations"
         ("id", "checksum", "migration_name", "started_at", "finished_at", "rolled_back_at", "logs", "applied_steps_count")
         VALUES (?, ?, ?, ?, NULL, ?, ?, 0)`,
		"11111111-1111-4111-8111-111111111111", migrations[0].Checksum, migrations[0].Name, now-10, now-5, "previous attempt failed",
	); err != nil {
		t.Fatalf("insert rolled-back row: %v", err)
	}

	status := mustInspect(t, handle)
	if status.Applied != 0 || status.Pending != 3 {
		t.Fatalf("status with a rolled-back row = %s, want applied 0, pending 3", status)
	}

	applied := mustApply(t, handle)
	if applied.Applied != 3 || applied.Pending != 0 {
		t.Fatalf("status after retry = %s, want applied 3, pending 0", applied)
	}

	rows := loadBookkeeping(t, handle)
	if len(rows) != 4 {
		t.Fatalf("bookkeeping rows = %d, want 4 (1 rolled-back audit row + 3 applied)", len(rows))
	}
	var auditRows, appliedRows int
	for _, row := range rows {
		if row.RolledBackAt.Valid {
			auditRows++
		} else if row.FinishedAt.Valid {
			appliedRows++
		}
	}
	if auditRows != 1 || appliedRows != 3 {
		t.Errorf("rolling back row accounting: audit=%d applied=%d, want 1/3", auditRows, appliedRows)
	}
}

// A crash window row (finished_at NULL, rolled_back_at NULL) blocks both
// inspection and apply instead of being silently skipped.
func TestMigrateUnfinishedRowBlocksApply(t *testing.T) {
	ctx := context.Background()
	handle := openMigrateTestDB(t)
	migrations := mustMigrations(t)

	if err := ensureMigrationsTable(ctx, handle); err != nil {
		t.Fatalf("ensureMigrationsTable: %v", err)
	}
	if _, err := handle.ExecContext(ctx,
		`INSERT INTO "_prisma_migrations"
         ("id", "checksum", "migration_name", "started_at", "finished_at", "rolled_back_at", "logs", "applied_steps_count")
         VALUES (?, ?, ?, ?, NULL, NULL, NULL, 0)`,
		"22222222-2222-4222-8222-222222222222", migrations[0].Checksum, migrations[0].Name, time.Now().UnixMilli(),
	); err != nil {
		t.Fatalf("insert unfinished row: %v", err)
	}

	if _, err := InspectMigrations(ctx, handle); err == nil || !strings.Contains(err.Error(), "unfinished") {
		t.Fatalf("InspectMigrations with unfinished row error = %v, want an unfinished-migration error", err)
	}
	if _, err := ApplyMigrations(ctx, handle); err == nil || !strings.Contains(err.Error(), "unfinished") {
		t.Fatalf("ApplyMigrations with unfinished row error = %v, want it to refuse", err)
	}
	if got := queryCount(t, handle, `SELECT count(*) FROM "_prisma_migrations"`); got != 1 {
		t.Errorf("bookkeeping rows = %d, want 1 (apply must not have run)", got)
	}
	if tableExists(t, handle, "User") {
		t.Error("User table exists although the unfinished row should have blocked apply")
	}
}

// (e) Bookkeeping row types/values exactly match what Prisma wrote in the
// baseline: INTEGER millisecond timestamps, uuidv4 ids, steps=1.
func TestMigrateBookkeepingFormat(t *testing.T) {
	ctx := context.Background()
	handle := openMigrateTestDB(t)

	before := time.Now().UnixMilli()
	mustApply(t, handle)
	after := time.Now().UnixMilli()

	rows := loadBookkeeping(t, handle)
	if len(rows) != 3 {
		t.Fatalf("bookkeeping rows = %d, want 3", len(rows))
	}
	wantNames := []string{initMigration, oauthMigration, webhookMigration}
	wantChecksums := []string{checksumInit, checksumOAuth, checksumWebhook}

	wantByName := make(map[string]string, len(wantNames))
	for i, name := range wantNames {
		wantByName[name] = wantChecksums[i]
	}
	if len(wantByName) != len(wantNames) {
		t.Fatalf("expected migration names are not unique")
	}
	rowsByName := make(map[string]bookkeepingRow, len(rows))
	for _, row := range rows {
		if _, ok := wantByName[row.MigrationName]; !ok {
			t.Errorf("unexpected bookkeeping migration_name = %q", row.MigrationName)
		}
		if _, duplicate := rowsByName[row.MigrationName]; duplicate {
			t.Errorf("duplicate bookkeeping migration_name = %q", row.MigrationName)
		}
		rowsByName[row.MigrationName] = row
	}

	// loadBookkeeping orders by (started_at, id). Migrations that complete within
	// the same millisecond tie on started_at, so the random UUIDv4 id is not a
	// stable application-order tie-breaker. Validate each migration by name and
	// check application order through non-decreasing start timestamps instead.
	ids := make(map[string]bool, len(rows))
	var prevStarted int64
	for i, wantName := range wantNames {
		row, ok := rowsByName[wantName]
		if !ok {
			t.Errorf("missing bookkeeping row for migration %q", wantName)
			continue
		}
		if wantChecksum := wantByName[wantName]; row.Checksum != wantChecksum {
			t.Errorf("migration %q checksum = %s, want %s", wantName, row.Checksum, wantChecksum)
		}
		if strings.HasSuffix(row.MigrationName, ".sql") {
			t.Errorf("migration_name %q keeps the .sql suffix", row.MigrationName)
		}
		if !row.StartedAt.Valid {
			t.Errorf("migration %q started_at is NULL", wantName)
		}
		if !row.FinishedAt.Valid {
			t.Errorf("migration %q finished_at is NULL", wantName)
		}
		if row.StartedAt.Int64 < before || row.StartedAt.Int64 > after {
			t.Errorf("migration %q started_at = %d, outside test window [%d, %d]", wantName, row.StartedAt.Int64, before, after)
		}
		if row.FinishedAt.Int64 < row.StartedAt.Int64 || row.FinishedAt.Int64 > after {
			t.Errorf("migration %q finished_at = %d, started_at = %d, want started <= finished <= %d",
				wantName, row.FinishedAt.Int64, row.StartedAt.Int64, after)
		}
		if i > 0 && row.StartedAt.Int64 < prevStarted {
			t.Errorf("migration %q started_at = %d precedes previous migration start %d", wantName, row.StartedAt.Int64, prevStarted)
		}
		prevStarted = row.StartedAt.Int64
		if !row.AppliedStepsCount.Valid || row.AppliedStepsCount.Int64 != 1 {
			t.Errorf("migration %q applied_steps_count = %+v, want 1", wantName, row.AppliedStepsCount)
		}
		if row.RolledBackAt.Valid {
			t.Errorf("migration %q rolled_back_at = %d, want NULL for an applied migration", wantName, row.RolledBackAt.Int64)
		}
		if row.Logs.Valid {
			t.Errorf("migration %q logs = %q, want NULL for an applied migration", wantName, row.Logs.String)
		}
		if len(row.ID) != 36 || row.ID[14] != '4' || !strings.ContainsRune("89ab", rune(row.ID[19])) {
			t.Errorf("migration %q id = %q, want a uuidv4 (version nibble 4, variant 8/9/a/b)", wantName, row.ID)
		}
		if ids[row.ID] {
			t.Errorf("duplicate migration id %q", row.ID)
		}
		ids[row.ID] = true

		var startedType, finishedType, stepsType string
		if err := handle.QueryRowContext(ctx,
			`SELECT typeof("started_at"), typeof("finished_at"), typeof("applied_steps_count")
			   FROM "_prisma_migrations" WHERE "id" = ?`, row.ID,
		).Scan(&startedType, &finishedType, &stepsType); err != nil {
			t.Fatalf("query typeof for %s: %v", row.MigrationName, err)
		}
		if startedType != "integer" || finishedType != "integer" || stepsType != "integer" {
			t.Errorf("migration %q storage types = (%s, %s, %s), want all integer", wantName, startedType, finishedType, stepsType)
		}
	}

	// Baseline rows are also integer, so compare storage of the timestamp
	// columns explicitly: text timestamps would break Prisma DateTime reads.
	if got := queryCount(t, handle,
		`SELECT count(*) FROM "_prisma_migrations" WHERE typeof("started_at") <> 'integer' OR typeof("finished_at") <> 'integer'`); got != 0 {
		t.Errorf("%d bookkeeping rows store timestamps as non-integer", got)
	}
}

// 0002 rebuilds User while Channel holds a FK to it. This test seeds realistic
// pre-migration data, runs the real embedded migrations on a connection where
// foreign_keys is explicitly ON, and verifies data preservation, the 0002
// backfill, the 0003 rename, and that FK enforcement is restored afterwards.
func TestMigrateRebuildPreservesDataAndForeignKeyState(t *testing.T) {
	ctx := context.Background()
	handle := openMigrateTestDB(t)
	migrations := mustMigrations(t)

	if _, err := handle.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		t.Fatalf("enable foreign_keys: %v", err)
	}
	var fkEnabled int
	if err := handle.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fkEnabled); err != nil {
		t.Fatalf("read foreign_keys: %v", err)
	}
	if fkEnabled != 1 {
		t.Fatalf("precondition: foreign_keys = %d, want 1", fkEnabled)
	}

	// Apply only 0001, then seed a database that predates 0002.
	if status, err := applyMigrations(ctx, handle, migrations[:1]); err != nil {
		t.Fatalf("apply init migration: %v", err)
	} else if status.Applied != 1 || status.Pending != 0 {
		t.Fatalf("subset status = %s, want applied 1, pending 0", status)
	}

	seed := []string{
		`INSERT INTO "User" ("id","username","displayName","role","status","email","oauthProvider","oauthId","createdAt")
		 VALUES (1,'alice','Alice','user','active','alice@example.com','github','gh-1',1794706399341)`,
		`INSERT INTO "User" ("id","username","displayName","role","status","createdAt")
		 VALUES (2,'bob','Bob','user','active',1794706399500)`,
		`INSERT INTO "Channel" ("id","ownerId","name","type","enabled","config","createdAt")
		 VALUES (1,1,'hook-one','custom',1,'{"url":"https://example.com"}',1794706399342)`,
		`INSERT INTO "Channel" ("id","ownerId","name","type","enabled","config","createdAt")
		 VALUES (2,2,'hook-two','webhook',1,'{"url":"https://example.org"}',1794706399343)`,
		`INSERT INTO "Message" ("id","ownerId","uuid","channelName","channelType","channelId","createdAt")
		 VALUES (1,1,'uuid-1','hook-one','custom',1,1794706399344)`,
		`INSERT INTO "Option" ("key","value") VALUES ('siteName','NectarPush')`,
		`INSERT INTO "EmailCode" ("id","email","code","purpose","used","expiresAt","createdAt")
		 VALUES (1,'alice@example.com','123456','login',0,1794706499341,1794706399345)`,
		`INSERT INTO "Webhook" ("id","ownerId","name","link","targetChannel","createdAt")
		 VALUES (1,1,'hook','https://example.com/hook','hook-one',1794706399346)`,
	}
	for _, statement := range seed {
		if _, err := handle.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed data: %v\nstatement: %s", err, statement)
		}
	}

	// Apply 0002 + 0003 through the same public path the CLI uses.
	status, err := applyMigrations(ctx, handle, migrations)
	if err != nil {
		t.Fatalf("apply remaining migrations: %v", err)
	}
	if status.Applied != 3 || status.Pending != 0 {
		t.Fatalf("status after rebuild = %s, want applied 3, pending 0", status)
	}

	// User rows survive the table rebuild with their original ids/values.
	if got := queryCount(t, handle, `SELECT count(*) FROM "User"`); got != 2 {
		t.Fatalf("User rows = %d, want 2", got)
	}
	var displayName, username string
	var createdAt int64
	if err := handle.QueryRowContext(ctx,
		`SELECT "displayName","username","createdAt" FROM "User" WHERE "id" = 1`).Scan(&displayName, &username, &createdAt); err != nil {
		t.Fatalf("read rebuilt user: %v", err)
	}
	if displayName != "Alice" || username != "alice" || createdAt != 1794706399341 {
		t.Errorf("rebuilt user = (%q,%q,%d), want (Alice, alice, 1794706399341)", displayName, username, createdAt)
	}
	if columnExists(t, handle, "User", "oauthProvider") {
		t.Error("rebuilt User still has oauthProvider")
	}

	// 0002 backfills the old single OAuth binding into OAuthBinding.
	if got := queryCount(t, handle, `SELECT count(*) FROM "OAuthBinding"`); got != 1 {
		t.Fatalf("OAuthBinding rows = %d, want 1 backfilled", got)
	}
	var userID int64
	var provider, oauthID string
	var bindingCreatedAt int64
	if err := handle.QueryRowContext(ctx,
		`SELECT "userId","provider","oauthId","createdAt" FROM "OAuthBinding"`).Scan(&userID, &provider, &oauthID, &bindingCreatedAt); err != nil {
		t.Fatalf("read OAuthBinding: %v", err)
	}
	if userID != 1 || provider != "github" || oauthID != "gh-1" || bindingCreatedAt != 1794706399341 {
		t.Errorf("OAuthBinding = (%d,%q,%q,%d), want (1,github,gh-1,1794706399341)", userID, provider, oauthID, bindingCreatedAt)
	}

	// 0003 renames custom -> webhook for Channel rows only.
	var webhookTypes int
	if err := handle.QueryRowContext(ctx,
		`SELECT count(*) FROM "Channel" WHERE "type" = 'webhook'`).Scan(&webhookTypes); err != nil {
		t.Fatalf("count webhook channels: %v", err)
	}
	if webhookTypes != 2 {
		t.Errorf("Channel rows with type webhook = %d, want 2 (custom renamed, webhook unchanged)", webhookTypes)
	}
	if got := queryCount(t, handle, `SELECT count(*) FROM "Channel"`); got != 2 {
		t.Errorf("Channel rows = %d, want 2 preserved", got)
	}
	if got := queryCount(t, handle, `SELECT count(*) FROM "Channel" WHERE "type" = 'custom'`); got != 0 {
		t.Errorf("Channel rows still typed custom = %d, want 0", got)
	}

	// Historical message rows deliberately keep the old channelType value.
	if got := queryCount(t, handle, `SELECT count(*) FROM "Message" WHERE "channelType" = 'custom'`); got != 1 {
		t.Errorf("Message rows with channelType custom = %d, want 1 (audit trail preserved)", got)
	}
	if got := queryCount(t, handle,
		`SELECT count(*) FROM "Message" WHERE "id" = 1 AND "ownerId" = 1 AND "channelId" = 1`); got != 1 {
		t.Errorf("Message row was not preserved across migration 0002/0003")
	}
	for table, want := range map[string]int{"Option": 1, "EmailCode": 1, "Webhook": 1} {
		if got := queryCount(t, handle, fmt.Sprintf(`SELECT count(*) FROM "%s"`, table)); got != want {
			t.Errorf("%s rows = %d, want %d", table, got, want)
		}
	}

	// FK integrity after the rebuild.
	if got := queryCount(t, handle, `SELECT count(*) FROM pragma_foreign_key_check`); got != 0 {
		t.Fatalf("foreign_key_check returned %d violations after rebuild", got)
	}

	// FK enforcement must be restored to ON after the migration connection is
	// released: an invalid Channel.ownerId must be rejected.
	if _, err := handle.ExecContext(ctx,
		`INSERT INTO "Channel" ("ownerId","name","type","config") VALUES (999,'bad','webhook','{}')`); err == nil {
		t.Error("insert with nonexistent ownerId succeeded: PRAGMA foreign_keys was not restored to ON")
	}

	// The migrated database must still be recognised by Prisma's own reader;
	// this test only asserts the table shape/rows, the CLI evidence file covers
	// `prisma migrate status`.
	if got := queryCount(t, handle, `SELECT count(*) FROM "_prisma_migrations"`); got != 3 {
		t.Errorf("bookkeeping rows = %d, want 3", got)
	}
}

// Sanity check that migrations are applied strictly in filename order even
// when the caller passes a differently ordered slice.
func TestMigrateFilenameOrder(t *testing.T) {
	handle := openMigrateTestDB(t)
	migrations := mustMigrations(t)

	shuffled := make([]Migration, len(migrations))
	copy(shuffled, migrations)
	sort.Slice(shuffled, func(i, j int) bool { return shuffled[i].Name > shuffled[j].Name })

	status, err := applyMigrations(context.Background(), handle, shuffled)
	if err != nil {
		t.Fatalf("applyMigrations with shuffled input: %v", err)
	}
	if status.Applied != 3 {
		t.Fatalf("status = %s, want applied 3", status)
	}
}

// Compare the actual SQLite catalog with sqlc's input without using Prisma.
// Both databases are created here. Ignore only the ledger and SQLite internals.
func TestEmbeddedMigrationsMatchSQLCSchema(t *testing.T) {
	migrated := openMigrateTestDB(t)
	mustApply(t, migrated)
	reference := openMigrateTestDB(t)
	ddl, err := os.ReadFile("schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reference.ExecContext(t.Context(), string(ddl)); err != nil {
		t.Fatal(err)
	}
	catalog := func(handle *sql.DB) map[string]string {
		rows, err := handle.QueryContext(t.Context(), `SELECT type, name, sql FROM sqlite_master
   WHERE name NOT GLOB 'sqlite_*' AND tbl_name <> '_prisma_migrations' ORDER BY type,name`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := rows.Close(); err != nil {
				t.Error(err)
			}
		}()
		objects := make(map[string]string)
		for rows.Next() {
			var kind, name, definition string
			if err := rows.Scan(&kind, &name, &definition); err != nil {
				t.Fatal(err)
			}
			objects[kind+" "+name] = definition
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return objects
	}
	got := catalog(migrated)
	for name, want := range catalog(reference) {
		if got[name] != want {
			t.Errorf("migration and sqlc definitions differ for %s", name)
		}
		delete(got, name)
	}
	for name := range got {
		t.Errorf("missing from sqlc schema: %s", name)
	}
}

// Start with a Prisma-format ledger, without using the Go migration writer
// to construct the historical row that the reader must recognize.
func TestResumePrismaLedger(t *testing.T) {
	handle := openMigrateTestDB(t)
	ctx := t.Context()
	if _, err := handle.ExecContext(ctx, prismaMigrationsDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.ExecContext(ctx, mustMigrations(t)[0].SQL); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.ExecContext(ctx, `INSERT INTO "_prisma_migrations"
		(id, checksum, migration_name, started_at, finished_at, applied_steps_count)
		VALUES ('00000000-0000-4000-8000-000000000001', ?, ?, 1700000000000, 1700000000010, 1)`,
		checksumInit, initMigration); err != nil {
		t.Fatal(err)
	}
	initial := loadBookkeeping(t, handle)[0]
	if s := mustInspect(t, handle); s.Applied != 1 || strings.Join(s.PendingNames, ",") != oauthMigration+","+webhookMigration {
		t.Fatalf("unexpected upgrade plan: %v", s)
	}
	for range 2 {
		if s := mustApply(t, handle); s.Applied != 3 || s.Pending != 0 {
			t.Fatalf("unexpected upgrade result: %v", s)
		}
		rows := loadBookkeeping(t, handle)
		if len(rows) != 3 || rows[0] != initial {
			t.Fatal("historical ledger changed or migration applied twice")
		}
	}
}

// Legacy OAuth rows can include multiple owners for one identity. The oldest
// active account wins, even when the lowest ID belongs to a deleted user.
func TestLegacyOAuthBindingOwnership(t *testing.T) {
	ctx := t.Context()
	handle := openMigrateTestDB(t)
	if _, err := applyMigrations(ctx, handle, mustMigrations(t)[:1]); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.ExecContext(ctx, `INSERT INTO User(id,username,displayName,oauthProvider,oauthId,deletedAt) VALUES
	    (1,'removed','D','github','same',1),
	    (2,'first','A','github','same',NULL),
	    (3,'second','B','github','same',NULL),
	    (4,'other','C','authentik','same',NULL),
	    (5,'inactive','E','github','deleted-only',1),
	    (6,'local','F',NULL,NULL,NULL)`); err != nil {
		t.Fatal(err)
	}
	mustApply(t, handle)
	if queryCount(t, handle, "SELECT count(*) FROM OAuthBinding") != 2 ||
		queryCount(t, handle, `SELECT count(*) FROM OAuthBinding WHERE (userId=2 AND provider='github' AND oauthId='same') OR (userId=4 AND provider='authentik' AND oauthId='same')`) != 2 {
		t.Fatal("unexpected binding owner, provider or deleted identity")
	}
	if queryCount(t, handle, "SELECT count(*) FROM User") != 6 || columnExists(t, handle, "User", "oauthId") || columnExists(t, handle, "User", "oauthProvider") {
		t.Fatal("user rebuild lost accounts or retained legacy identity columns")
	}
	_, err := handle.ExecContext(ctx, `INSERT INTO OAuthBinding(userId,provider,oauthId) VALUES(3,'github','same')`)
	if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed: OAuthBinding.provider, OAuthBinding.oauthId") {
		t.Fatalf("duplicate identity did not hit provider/identity constraint: %v", err)
	}
}
