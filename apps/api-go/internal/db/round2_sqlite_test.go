package db

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func round2OpenSQLitePath(t *testing.T, path string) *sql.DB {
	t.Helper()
	handle, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", path, err)
	}
	handle.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = handle.Close() })
	return handle
}

func round2SQLiteColumns(t *testing.T, handle *sql.DB, table string) string {
	t.Helper()
	rows, err := handle.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		t.Fatalf("read columns of %s: %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan column of %s: %v", table, err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate columns of %s: %v", table, err)
	}
	return strings.Join(names, ",")
}

func round2SQLiteTableNames(t *testing.T, handle *sql.DB) string {
	t.Helper()
	rows, err := handle.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatalf("list sqlite tables: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan sqlite table: %v", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate sqlite tables: %v", err)
	}
	return strings.Join(names, ",")
}

func round2SQLiteIntegrityOK(t *testing.T, handle *sql.DB) bool {
	t.Helper()
	var integrity string
	if err := handle.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
		t.Fatalf("PRAGMA integrity_check: %v", err)
	}
	if !strings.EqualFold(strings.TrimSpace(integrity), "ok") {
		t.Errorf("PRAGMA integrity_check = %q, want ok", integrity)
		return false
	}
	rows, err := handle.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		t.Error("PRAGMA foreign_key_check reported violations")
		return false
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	return true
}

func round2AssertSQLiteLockFree(t *testing.T, handle *sql.DB, when string) {
	t.Helper()
	unlock, err := lockSQLiteMigrationDatabase(context.Background(), handle)
	if err != nil {
		t.Fatalf("%s: migration lock is still held or broken: %v", when, err)
	}
	if err := unlock(); err != nil {
		t.Fatalf("%s: release migration lock: %v", when, err)
	}
}

// Unknown recorded versions are rejected by both --check (InspectMigrations)
// and --apply (ApplyMigrations) regardless of whether the unknown row is
// finished, unfinished or rolled back, and neither call mutates the ledger,
// schema or data.
func TestRound2SQLiteUnknownVersionRejected(t *testing.T) {
	ctx := context.Background()
	handle := openMigrateTestDB(t)
	applied := mustApply(t, handle)
	if applied.Applied != 3 || applied.Pending != 0 {
		t.Fatalf("setup status = %s, want applied 3, pending 0", applied)
	}
	if _, err := handle.ExecContext(ctx,
		`INSERT INTO "User" ("username", "displayName", "email") VALUES ('keep', 'Keep Me', 'keep@example.invalid')`); err != nil {
		t.Fatalf("insert marker user: %v", err)
	}
	baselineRows := loadBookkeeping(t, handle)
	baselineTables := round2SQLiteTableNames(t, handle)
	baselineUserCols := round2SQLiteColumns(t, handle, "User")

	unknownName := "20991231235959_future_migration"
	now := time.Now().UnixMilli()
	cases := []struct {
		label      string
		finishedAt sql.NullInt64
		rolledBack sql.NullInt64
		logs       sql.NullString
	}{
		{"finished", sql.NullInt64{Int64: now, Valid: true}, sql.NullInt64{}, sql.NullString{}},
		{"unfinished", sql.NullInt64{}, sql.NullInt64{}, sql.NullString{}},
		{"rolled_back", sql.NullInt64{}, sql.NullInt64{Int64: now, Valid: true}, sql.NullString{String: "previous attempt failed", Valid: true}},
	}
	for index, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			id := fmt.Sprintf("33333333-3333-4333-8333-%012d", index+1)
			if _, err := handle.ExecContext(ctx,
				`INSERT INTO "_prisma_migrations"
				   ("id", "checksum", "migration_name", "started_at", "finished_at", "rolled_back_at", "logs", "applied_steps_count")
				 VALUES (?, ?, ?, ?, ?, ?, ?, 1)`,
				id, strings.Repeat("a", 64), unknownName, now, tc.finishedAt, tc.rolledBack, tc.logs); err != nil {
				t.Fatalf("insert unknown ledger row: %v", err)
			}
			t.Cleanup(func() {
				_, _ = handle.ExecContext(context.Background(), `DELETE FROM "_prisma_migrations" WHERE "migration_name" = ?`, unknownName)
			})

			inspectStatus, inspectErr := InspectMigrations(ctx, handle)
			if inspectErr == nil || !strings.Contains(inspectErr.Error(), "unknown migration version") || !strings.Contains(inspectErr.Error(), unknownName) {
				t.Fatalf("InspectMigrations error = %v, want unknown migration version naming %s", inspectErr, unknownName)
			}
			if inspectStatus.Applied != 3 || inspectStatus.Pending != 0 {
				t.Errorf("inspect status counts = applied %d pending %d, want 3/0", inspectStatus.Applied, inspectStatus.Pending)
			}
			if len(inspectStatus.Unknown) != 1 || inspectStatus.Unknown[0] != unknownName {
				t.Errorf("inspect Unknown = %v, want [%s]", inspectStatus.Unknown, unknownName)
			}
			wantString := "applied 3, pending 0, unknown 1"
			if tc.label == "unfinished" {
				// An unknown unfinished row is also an interrupted migration, so
				// both diagnostics appear while the applied/pending prefix stays
				// stable.
				wantString = "applied 3, pending 0, interrupted 1, unknown 1"
			}
			if got := inspectStatus.String(); got != wantString {
				t.Errorf("inspect status String() = %q, want %q (applied/pending prefix contract)", got, wantString)
			}

			applyStatus, applyErr := ApplyMigrations(ctx, handle)
			if applyErr == nil || !strings.Contains(applyErr.Error(), "unknown migration version") || !strings.Contains(applyErr.Error(), unknownName) {
				t.Fatalf("ApplyMigrations error = %v, want unknown migration version naming %s", applyErr, unknownName)
			}
			if applyStatus.Applied != 3 || applyStatus.Pending != 0 || len(applyStatus.Unknown) != 1 {
				t.Errorf("apply status = %+v, want applied 3 pending 0 unknown [%s]", applyStatus, unknownName)
			}
			if got := applyStatus.String(); got != wantString {
				t.Errorf("apply status String() = %q, want %q", got, wantString)
			}

			rows := loadBookkeeping(t, handle)
			if len(rows) != len(baselineRows)+1 {
				t.Fatalf("ledger rows = %d, want %d (unknown row untouched, no migration run)", len(rows), len(baselineRows)+1)
			}
			var unknownRow *bookkeepingRow
			for i := range rows {
				if rows[i].MigrationName == unknownName {
					unknownRow = &rows[i]
					break
				}
			}
			if unknownRow == nil {
				t.Fatal("unknown ledger row disappeared")
			}
			if unknownRow.FinishedAt != tc.finishedAt || unknownRow.RolledBackAt != tc.rolledBack || unknownRow.Logs != tc.logs {
				t.Errorf("unknown row mutated: %+v", unknownRow)
			}
			if got := round2SQLiteTableNames(t, handle); got != baselineTables {
				t.Errorf("schema changed after rejected unknown version: tables=%q want %q", got, baselineTables)
			}
			if got := round2SQLiteColumns(t, handle, "User"); got != baselineUserCols {
				t.Errorf("User columns changed after rejected unknown version: %q want %q", got, baselineUserCols)
			}
			if got := queryCount(t, handle, `SELECT count(*) FROM "User" WHERE "displayName" = 'Keep Me'`); got != 1 {
				t.Errorf("marker user count = %d, want 1", got)
			}
		})
	}
}

// Checksum drift on an applied migration and a known unfinished record are
// both rejected by --check and --apply without touching anything.
func TestRound2SQLiteChecksumDriftAndUnfinishedRejected(t *testing.T) {
	ctx := context.Background()
	handle := openMigrateTestDB(t)
	mustApply(t, handle)
	if _, err := handle.ExecContext(ctx,
		`INSERT INTO "User" ("username", "displayName") VALUES ('keep', 'Keep Me')`); err != nil {
		t.Fatalf("insert marker user: %v", err)
	}
	baselineRows := loadBookkeeping(t, handle)
	baselineTables := round2SQLiteTableNames(t, handle)
	baselineUserCols := round2SQLiteColumns(t, handle, "User")
	baselineLogs := func(name string) sql.NullString {
		for _, row := range baselineRows {
			if row.MigrationName == name {
				return row.Logs
			}
		}
		return sql.NullString{}
	}(oauthMigration)

	t.Run("checksum_drift", func(t *testing.T) {
		if _, err := handle.ExecContext(ctx,
			`UPDATE "_prisma_migrations" SET "checksum" = ? WHERE "migration_name" = ? AND "rolled_back_at" IS NULL`,
			strings.Repeat("0", 64), oauthMigration); err != nil {
			t.Fatalf("tamper checksum: %v", err)
		}
		t.Cleanup(func() {
			_, _ = handle.ExecContext(context.Background(),
				`UPDATE "_prisma_migrations" SET "checksum" = ? WHERE "migration_name" = ? AND "rolled_back_at" IS NULL`,
				checksumOAuth, oauthMigration)
		})

		inspectStatus, inspectErr := InspectMigrations(ctx, handle)
		if inspectErr == nil || !strings.Contains(inspectErr.Error(), "checksum mismatch") || !strings.Contains(inspectErr.Error(), oauthMigration) {
			t.Fatalf("InspectMigrations drift error = %v, want checksum mismatch for %s", inspectErr, oauthMigration)
		}
		// A drifted applied row is reported as a checksum error, not silently
		// counted as pending or applied; the applied/pending prefix stays stable.
		if inspectStatus.Applied != 2 || inspectStatus.Pending != 0 || len(inspectStatus.PendingNames) != 0 {
			t.Errorf("drift inspect status = %+v, want applied 2 pending 0 no pending names", inspectStatus)
		}
		if got := inspectStatus.String(); !strings.HasPrefix(got, "applied 2, pending 0") {
			t.Errorf("drift inspect String() = %q, want applied 2, pending 0 prefix", got)
		}

		applyStatus, applyErr := ApplyMigrations(ctx, handle)
		if applyErr == nil || !strings.Contains(applyErr.Error(), "checksum mismatch") || !strings.Contains(applyErr.Error(), oauthMigration) {
			t.Fatalf("ApplyMigrations drift error = %v, want checksum mismatch for %s", applyErr, oauthMigration)
		}
		if applyStatus.Applied != 2 || applyStatus.Pending != 0 || len(applyStatus.PendingNames) != 0 {
			t.Errorf("drift apply status = %+v, want applied 2 pending 0 no pending names", applyStatus)
		}
		rows := loadBookkeeping(t, handle)
		if len(rows) != len(baselineRows) {
			t.Fatalf("ledger rows after drift rejection = %d, want %d", len(rows), len(baselineRows))
		}
		for _, row := range rows {
			if row.MigrationName == oauthMigration && row.Checksum != strings.Repeat("0", 64) {
				t.Errorf("drift rejection rewrote the recorded checksum to %s", row.Checksum)
			}
		}
		if got := round2SQLiteTableNames(t, handle); got != baselineTables {
			t.Errorf("schema changed after drift rejection: %q want %q", got, baselineTables)
		}
		if got := round2SQLiteColumns(t, handle, "User"); got != baselineUserCols {
			t.Errorf("User columns changed after drift rejection: %q want %q", got, baselineUserCols)
		}
		if got := queryCount(t, handle, `SELECT count(*) FROM "User" WHERE "displayName" = 'Keep Me'`); got != 1 {
			t.Errorf("marker user count = %d, want 1", got)
		}
	})

	t.Run("unfinished_known_row", func(t *testing.T) {
		now := time.Now().UnixMilli()
		if _, err := handle.ExecContext(ctx,
			`INSERT INTO "_prisma_migrations"
			   ("id", "checksum", "migration_name", "started_at", "finished_at", "rolled_back_at", "logs", "applied_steps_count")
			 VALUES (?, ?, ?, ?, NULL, NULL, NULL, 0)`,
			"44444444-4444-4444-8444-444444444444", checksumOAuth, oauthMigration, now); err != nil {
			t.Fatalf("insert unfinished oauth row: %v", err)
		}
		t.Cleanup(func() {
			_, _ = handle.ExecContext(context.Background(),
				`DELETE FROM "_prisma_migrations" WHERE "id" = ?`, "44444444-4444-4444-8444-444444444444")
		})

		inspectStatus, inspectErr := InspectMigrations(ctx, handle)
		if inspectErr == nil || !strings.Contains(inspectErr.Error(), "unfinished") || !strings.Contains(inspectErr.Error(), oauthMigration) {
			t.Fatalf("InspectMigrations unfinished error = %v, want unfinished naming %s", inspectErr, oauthMigration)
		}
		if len(inspectStatus.Interrupted) != 1 || inspectStatus.Interrupted[0] != oauthMigration {
			t.Errorf("Interrupted = %v, want [%s]", inspectStatus.Interrupted, oauthMigration)
		}
		if got := inspectStatus.String(); !strings.HasPrefix(got, "applied ") || !strings.Contains(got, "interrupted 1") {
			t.Errorf("unfinished String() = %q, want applied/pending prefix + interrupted 1", got)
		}

		applyStatus, applyErr := ApplyMigrations(ctx, handle)
		if applyErr == nil || !strings.Contains(applyErr.Error(), "unfinished") || !strings.Contains(applyErr.Error(), oauthMigration) {
			t.Fatalf("ApplyMigrations unfinished error = %v, want unfinished naming %s", applyErr, oauthMigration)
		}
		if len(applyStatus.Interrupted) != 1 || applyStatus.Interrupted[0] != oauthMigration {
			t.Errorf("apply Interrupted = %v, want [%s]", applyStatus.Interrupted, oauthMigration)
		}
		if got := applyStatus.String(); !strings.HasPrefix(got, "applied ") || !strings.Contains(got, "interrupted 1") {
			t.Errorf("apply unfinished String() = %q, want applied/pending prefix + interrupted 1", got)
		}

		rows := loadBookkeeping(t, handle)
		if len(rows) != len(baselineRows)+1 {
			t.Fatalf("ledger rows = %d, want %d", len(rows), len(baselineRows)+1)
		}
		var unfinished *bookkeepingRow
		for i := range rows {
			if rows[i].MigrationName == oauthMigration && !rows[i].FinishedAt.Valid && !rows[i].RolledBackAt.Valid {
				unfinished = &rows[i]
				break
			}
		}
		if unfinished == nil {
			t.Fatal("unfinished row disappeared after rejected apply")
		}
		if unfinished.Logs.Valid {
			t.Errorf("unfinished row logs mutated to %q", unfinished.Logs.String)
		}
		if got := round2SQLiteTableNames(t, handle); got != baselineTables {
			t.Errorf("schema changed after unfinished rejection: %q want %q", got, baselineTables)
		}
		if got := round2SQLiteColumns(t, handle, "User"); got != baselineUserCols {
			t.Errorf("User columns changed after unfinished rejection: %q want %q", got, baselineUserCols)
		}
		if got := queryCount(t, handle, `SELECT count(*) FROM "User" WHERE "displayName" = 'Keep Me'`); got != 1 {
			t.Errorf("marker user count = %d, want 1", got)
		}
		// Cleanup the unfinished row so later cleanup does not race; rollback-only
		// rows remain retryable as before.
		if _, err := handle.ExecContext(ctx, `DELETE FROM "_prisma_migrations" WHERE "id" = ?`, "44444444-4444-4444-8444-444444444444"); err != nil {
			t.Fatalf("remove unfinished row: %v", err)
		}
	})
	_ = baselineLogs
}

// Generic recovery refuses non-interrupted and inconsistent states.
func TestRound2SQLiteRecoveryRejectsNonInterruptedStates(t *testing.T) {
	ctx := context.Background()

	t.Run("nil_handle", func(t *testing.T) {
		if err := RecoverInterruptedMigration(ctx, nil, oauthMigration); err == nil || !strings.Contains(err.Error(), "nil database handle") {
			t.Fatalf("nil handle error = %v", err)
		}
	})

	t.Run("empty_name", func(t *testing.T) {
		handle := openMigrateTestDB(t)
		if err := RecoverInterruptedMigration(ctx, handle, "  "); err == nil || !strings.Contains(err.Error(), "required") {
			t.Fatalf("empty name error = %v", err)
		}
	})

	t.Run("no_ledger", func(t *testing.T) {
		handle := openMigrateTestDB(t)
		err := RecoverInterruptedMigration(ctx, handle, oauthMigration)
		if err == nil || !strings.Contains(err.Error(), "ledger table _prisma_migrations does not exist") {
			t.Fatalf("no-ledger error = %v", err)
		}
	})

	t.Run("already_applied", func(t *testing.T) {
		handle := openMigrateTestDB(t)
		mustApply(t, handle)
		before := loadBookkeeping(t, handle)
		for _, name := range []string{initMigration, oauthMigration, webhookMigration} {
			err := RecoverInterruptedMigration(ctx, handle, name)
			if err == nil || !strings.Contains(err.Error(), "already applied") {
				t.Fatalf("already-applied %s error = %v", name, err)
			}
		}
		after := loadBookkeeping(t, handle)
		if fmt.Sprint(before) != fmt.Sprint(after) {
			t.Fatalf("rejected recovery changed ledger:\nbefore=%+v\nafter=%+v", before, after)
		}
	})

	t.Run("unknown_name", func(t *testing.T) {
		handle := openMigrateTestDB(t)
		mustApply(t, handle)
		err := RecoverInterruptedMigration(ctx, handle, "20990101000000_missing")
		if err == nil || !strings.Contains(err.Error(), "unknown migration") {
			t.Fatalf("unknown-name error = %v", err)
		}
	})

	t.Run("only_rolled_back_row", func(t *testing.T) {
		handle := openMigrateTestDB(t)
		if err := ensureMigrationsTable(ctx, handle); err != nil {
			t.Fatalf("ensureMigrationsTable: %v", err)
		}
		now := time.Now().UnixMilli()
		if _, err := handle.ExecContext(ctx,
			`INSERT INTO "_prisma_migrations"
			   ("id", "checksum", "migration_name", "started_at", "finished_at", "rolled_back_at", "logs", "applied_steps_count")
			 VALUES (?, ?, ?, ?, NULL, ?, ?, 0)`,
			"55555555-5555-4555-8555-555555555555", checksumOAuth, oauthMigration, now-10, now-5, "previous attempt failed"); err != nil {
			t.Fatalf("insert rolled-back row: %v", err)
		}
		before := loadBookkeeping(t, handle)
		err := RecoverInterruptedMigration(ctx, handle, oauthMigration)
		if err == nil || !strings.Contains(err.Error(), "already rolled back") {
			t.Fatalf("rolled-back-only error = %v, want already rolled back", err)
		}
		after := loadBookkeeping(t, handle)
		if fmt.Sprint(before) != fmt.Sprint(after) {
			t.Fatalf("rejected repeated recovery changed ledger:\nbefore=%+v\nafter=%+v", before, after)
		}
	})
}

// Real SIGKILL during the second migration: SQLite's rollback journal must
// leave the database consistent, the unfinished ledger row must block
// --check/--apply, generic recovery must verify the rolled-back live state
// before writing rolled_back_at (keeping audit logs), and a later apply must
// succeed without losing data.
func TestRound2SQLiteKillRecoveryAndRetry(t *testing.T) {
	ctx := context.Background()
	for run := 1; run <= 2; run++ {
		t.Run(fmt.Sprintf("run%d", run), func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "kill-recovery.db")
			migrations := mustMigrations(t)
			setup := round2OpenSQLitePath(t, dbPath)
			partial, err := applyMigrations(ctx, setup, migrations[:1])
			if err != nil {
				t.Fatalf("apply init migration before child: %v", err)
			}
			if partial.Applied != 1 || partial.Pending != 0 {
				t.Fatalf("setup status = %s, want applied 1, pending 0", partial)
			}
			result, err := setup.ExecContext(ctx,
				`INSERT INTO "User" ("username", "displayName", "email", "oauthProvider", "oauthId")
				 VALUES ('alice', 'Alice Keep', 'alice@example.invalid', 'github', 'gh-1001')`)
			if err != nil {
				t.Fatalf("insert marker user: %v", err)
			}
			userID, _ := result.LastInsertId()
			if _, err := setup.ExecContext(ctx,
				`INSERT INTO "Channel" ("ownerId", "name", "type", "config") VALUES (?, 'alerts', 'webhook', '{"url":"https://example.invalid"}')`,
				userID); err != nil {
				t.Fatalf("insert marker channel: %v", err)
			}
			if _, err := setup.ExecContext(ctx,
				`INSERT INTO "Message" ("ownerId", "uuid", "channelName", "channelType", "title")
				 VALUES (?, 'msg-keep-1', 'alerts', 'webhook', 'Keep me')`, userID); err != nil {
				t.Fatalf("insert marker message: %v", err)
			}
			beforeCols := round2SQLiteColumns(t, setup, "User")
			beforeTables := round2SQLiteTableNames(t, setup)
			if err := setup.Close(); err != nil {
				t.Fatalf("close setup handle before child: %v", err)
			}

			outcome := round2SpawnKillAtPause(t, round2KillPause{
				URL:       dbPath,
				Stage:     "sqlite_after_sql",
				Migration: oauthMigration,
				Step:      0,
				ReadyFile: filepath.Join(t.TempDir(), "sqlite-kill-ready.json"),
			}, 90*time.Second)
			if outcome.Pause.Engine != string(EngineSQLite) || outcome.Pause.Migration != oauthMigration || outcome.Pause.Step != 0 || outcome.Pause.Total != 0 {
				t.Fatalf("unexpected pause payload: %+v", outcome.Pause)
			}
			t.Logf("child %s", outcome.String())

			handle := round2OpenSQLitePath(t, dbPath)
			round2SQLiteIntegrityOK(t, handle)
			round2AssertSQLiteLockFree(t, handle, "immediately after SIGKILL")

			// The killed transaction must have rolled back completely: no
			// schema created by 0002, and the pre-existing data is intact.
			if tableExists(t, handle, "OAuthBinding") {
				t.Error("OAuthBinding exists after SIGKILL: 0002 transaction was not rolled back")
			}
			if tableExists(t, handle, "new_User") {
				t.Error("new_User exists after SIGKILL: 0002 transaction was not rolled back")
			}
			if got := round2SQLiteColumns(t, handle, "User"); got != beforeCols {
				t.Errorf("User columns after SIGKILL = %q, want unchanged %q", got, beforeCols)
			}
			if got := round2SQLiteTableNames(t, handle); got != beforeTables {
				t.Errorf("tables after SIGKILL = %q, want unchanged %q", got, beforeTables)
			}
			if got := queryCount(t, handle, `SELECT count(*) FROM "User"`); got != 1 {
				t.Errorf("User rows after SIGKILL = %d, want 1", got)
			}
			if got := round2CountRows(t, handle, `SELECT count(*) FROM "User" WHERE "displayName" = 'Alice Keep' AND "oauthProvider" = 'github' AND "oauthId" = 'gh-1001'`); got != 1 {
				t.Errorf("marker user after SIGKILL count = %d, want 1", got)
			}
			if got := round2CountRows(t, handle, `SELECT count(*) FROM "Channel" WHERE "name" = 'alerts' AND "ownerId" = ?`, userID); got != 1 {
				t.Errorf("marker channel after SIGKILL count = %d, want 1", got)
			}
			if got := round2CountRows(t, handle, `SELECT count(*) FROM "Message" WHERE "uuid" = 'msg-keep-1'`); got != 1 {
				t.Errorf("marker message after SIGKILL count = %d, want 1", got)
			}

			// Bookkeeping truth after the real interruption: init finished,
			// oauth unfinished (crash window), webhook never started.
			rowsAfterKill := loadBookkeeping(t, handle)
			if len(rowsAfterKill) != 2 {
				t.Fatalf("ledger rows after SIGKILL = %d (%+v), want 2", len(rowsAfterKill), rowsAfterKill)
			}
			var initRow, oauthRow bookkeepingRow
			for _, row := range rowsAfterKill {
				switch row.MigrationName {
				case initMigration:
					initRow = row
				case oauthMigration:
					oauthRow = row
				}
			}
			if !initRow.FinishedAt.Valid || initRow.RolledBackAt.Valid {
				t.Errorf("init row after kill = %+v, want finished, not rolled back", initRow)
			}
			if oauthRow.ID == "" {
				t.Fatal("missing unfinished oauth ledger row after SIGKILL")
			}
			if oauthRow.FinishedAt.Valid || oauthRow.RolledBackAt.Valid {
				t.Errorf("oauth row after kill = %+v, want finished_at and rolled_back_at NULL", oauthRow)
			}
			if oauthRow.AppliedStepsCount.Int64 != 0 {
				t.Errorf("oauth applied_steps_count after kill = %d, want 0", oauthRow.AppliedStepsCount.Int64)
			}
			if oauthRow.Logs.Valid {
				t.Errorf("oauth logs after kill = %q, want NULL (SQLite keeps unfinished crash row unlogged)", oauthRow.Logs.String)
			}
			if oauthRow.Checksum != checksumOAuth {
				t.Errorf("oauth checksum after kill = %s, want %s", oauthRow.Checksum, checksumOAuth)
			}

			// Both diagnostics paths must reject and leave everything untouched.
			inspectStatus, inspectErr := InspectMigrations(ctx, handle)
			if inspectErr == nil || !strings.Contains(inspectErr.Error(), "unfinished") || !strings.Contains(inspectErr.Error(), oauthMigration) {
				t.Fatalf("InspectMigrations after kill error = %v, want unfinished naming %s", inspectErr, oauthMigration)
			}
			if inspectStatus.Applied != 1 || inspectStatus.Pending != 2 || len(inspectStatus.Interrupted) != 1 || inspectStatus.Interrupted[0] != oauthMigration || len(inspectStatus.Unknown) != 0 {
				t.Errorf("inspect status after kill = %+v, want applied 1 pending 2 interrupted [%s]", inspectStatus, oauthMigration)
			}
			if got := inspectStatus.String(); got != "applied 1, pending 2, interrupted 1" {
				t.Errorf("inspect String() after kill = %q, want %q", got, "applied 1, pending 2, interrupted 1")
			}
			applyStatus, applyErr := ApplyMigrations(ctx, handle)
			if applyErr == nil || !strings.Contains(applyErr.Error(), "unfinished") || !strings.Contains(applyErr.Error(), oauthMigration) {
				t.Fatalf("ApplyMigrations after kill error = %v, want unfinished naming %s", applyErr, oauthMigration)
			}
			if applyStatus.Applied != 1 || applyStatus.Pending != 2 || len(applyStatus.Interrupted) != 1 || applyStatus.Interrupted[0] != oauthMigration {
				t.Errorf("apply status after kill = %+v, want applied 1 pending 2 interrupted [%s]", applyStatus, oauthMigration)
			}
			if got := fmt.Sprint(loadBookkeeping(t, handle)); got != fmt.Sprint(rowsAfterKill) {
				t.Errorf("rejected apply modified ledger:\nbefore=%s\nafter=%s", fmt.Sprint(rowsAfterKill), got)
			}
			if got := round2SQLiteTableNames(t, handle); got != beforeTables {
				t.Errorf("rejected apply modified schema: %q want %q", got, beforeTables)
			}
			if got := round2SQLiteColumns(t, handle, "User"); got != beforeCols {
				t.Errorf("rejected apply modified User columns: %q want %q", got, beforeCols)
			}
			if got := queryCount(t, handle, `SELECT count(*) FROM "User"`); got != 1 {
				t.Errorf("rejected apply changed User rows: %d", got)
			}

			// Recovery must reject every inconsistent or non-interrupted target
			// without changing the ledger or schema.
			assertRecoveryRejected := func(t *testing.T, targetName, wantSubstring string) {
				t.Helper()
				before := loadBookkeeping(t, handle)
				beforeTables := round2SQLiteTableNames(t, handle)
				err := RecoverInterruptedMigration(ctx, handle, targetName)
				if err == nil || !strings.Contains(err.Error(), wantSubstring) {
					t.Fatalf("RecoverInterruptedMigration(%q) error = %v, want substring %q", targetName, err, wantSubstring)
				}
				if got := fmt.Sprint(loadBookkeeping(t, handle)); got != fmt.Sprint(before) {
					t.Fatalf("failed recovery(%q) changed ledger:\nbefore=%s\nafter=%s", targetName, fmt.Sprint(before), got)
				}
				if got := round2SQLiteTableNames(t, handle); got != beforeTables {
					t.Fatalf("failed recovery(%q) changed schema: %q want %q", targetName, got, beforeTables)
				}
			}
			assertRecoveryRejected(t, "", "required")
			assertRecoveryRejected(t, initMigration, "already applied")
			assertRecoveryRejected(t, webhookMigration, "no unfinished")
			assertRecoveryRejected(t, "20990101000000_missing", "unknown migration")

			// Tampered unfinished row checksum.
			if _, err := handle.ExecContext(ctx, `UPDATE "_prisma_migrations" SET "checksum" = 'deadbeef' WHERE "id" = ?`, oauthRow.ID); err != nil {
				t.Fatalf("tamper unfinished checksum: %v", err)
			}
			assertRecoveryRejected(t, oauthMigration, "checksum mismatch")
			if _, err := handle.ExecContext(ctx, `UPDATE "_prisma_migrations" SET "checksum" = ? WHERE "id" = ?`, checksumOAuth, oauthRow.ID); err != nil {
				t.Fatalf("restore unfinished checksum: %v", err)
			}

			// Unexpected applied_steps_count on SQLite is inconsistent.
			if _, err := handle.ExecContext(ctx, `UPDATE "_prisma_migrations" SET "applied_steps_count" = 1 WHERE "id" = ?`, oauthRow.ID); err != nil {
				t.Fatalf("tamper applied_steps_count: %v", err)
			}
			assertRecoveryRejected(t, oauthMigration, "applied_steps_count=1")
			if _, err := handle.ExecContext(ctx, `UPDATE "_prisma_migrations" SET "applied_steps_count" = 0 WHERE "id" = ?`, oauthRow.ID); err != nil {
				t.Fatalf("restore applied_steps_count: %v", err)
			}

			// Non-structured logs cannot prove the interrupted state.
			if _, err := handle.ExecContext(ctx, `UPDATE "_prisma_migrations" SET "logs" = 'not-json' WHERE "id" = ?`, oauthRow.ID); err != nil {
				t.Fatalf("tamper unfinished logs: %v", err)
			}
			assertRecoveryRejected(t, oauthMigration, "non-structured")
			if _, err := handle.ExecContext(ctx, `UPDATE "_prisma_migrations" SET "logs" = NULL WHERE "id" = ?`, oauthRow.ID); err != nil {
				t.Fatalf("restore unfinished logs: %v", err)
			}

			// Live schema that does not match the rolled-back transaction must
			// also be rejected: a table the migration would create already
			// exists, so blindly marking rolled back would hide a partial state.
			if _, err := handle.ExecContext(ctx, `CREATE TABLE "OAuthBinding" ("id" INTEGER NOT NULL PRIMARY KEY)`); err != nil {
				t.Fatalf("create conflicting OAuthBinding table: %v", err)
			}
			assertRecoveryRejected(t, oauthMigration, "live state does not match ledger")
			if _, err := handle.ExecContext(ctx, `DROP TABLE "OAuthBinding"`); err != nil {
				t.Fatalf("drop conflicting OAuthBinding table: %v", err)
			}

			// Everything matches: recovers by writing rolled_back_at plus an
			// audit log, preserving the original started_at/id and never
			// deleting the attempt row.
			beforeRecovery := loadBookkeeping(t, handle)
			if err := RecoverInterruptedMigration(ctx, handle, oauthMigration); err != nil {
				t.Fatalf("RecoverInterruptedMigration: %v", err)
			}
			rowsAfterRecovery := loadBookkeeping(t, handle)
			if len(rowsAfterRecovery) != 2 {
				t.Fatalf("ledger rows after recovery = %d, want 2 (audit preserved)", len(rowsAfterRecovery))
			}
			var recovered bookkeepingRow
			for _, row := range rowsAfterRecovery {
				if row.ID == oauthRow.ID {
					recovered = row
				}
			}
			if recovered.ID == "" {
				t.Fatal("recovered ledger row lost its original id")
			}
			if recovered.FinishedAt.Valid {
				t.Errorf("recovered row finished_at = %v, want NULL", recovered.FinishedAt.Int64)
			}
			if !recovered.RolledBackAt.Valid || recovered.RolledBackAt.Int64 <= 0 {
				t.Errorf("recovered row rolled_back_at = %+v, want positive ms timestamp", recovered.RolledBackAt)
			}
			if recovered.StartedAt != oauthRow.StartedAt || recovered.Checksum != checksumOAuth || recovered.AppliedStepsCount.Int64 != 0 {
				t.Errorf("recovered row changed immutable fields: %+v (before %+v)", recovered, oauthRow)
			}
			if !recovered.Logs.Valid {
				t.Fatal("recovered row has no audit logs")
			}
			for _, want := range []string{
				`"state":"recovered_rolled_back"`,
				`"engine":"sqlite"`,
				`"applied_steps":0`,
				`"total_steps":1`,
				`"error_category":"manual recovery verified"`,
			} {
				if !strings.Contains(recovered.Logs.String, want) {
					t.Errorf("recovered logs missing %s: %s", want, recovered.Logs.String)
				}
			}
			if strings.Count(strings.TrimSpace(recovered.Logs.String), "\n") != 0 {
				t.Errorf("recovered logs should be one JSON audit line when the original logs were NULL: %q", recovered.Logs.String)
			}
			if got := fmt.Sprint(rowsAfterRecovery[0]); got != fmt.Sprint(beforeRecovery[0]) {
				t.Errorf("recovery modified the finished init row: %s", got)
			}

			// After recovery --check succeeds, the migration is pending again,
			// and repeated recovery is rejected without further writes.
			statusAfterRecovery, err := InspectMigrations(ctx, handle)
			if err != nil {
				t.Fatalf("InspectMigrations after recovery: %v", err)
			}
			if statusAfterRecovery.Applied != 1 || statusAfterRecovery.Pending != 2 || len(statusAfterRecovery.Interrupted) != 0 || len(statusAfterRecovery.Unknown) != 0 {
				t.Errorf("status after recovery = %+v, want applied 1 pending 2 no diagnostics", statusAfterRecovery)
			}
			if len(statusAfterRecovery.PendingNames) != 2 || statusAfterRecovery.PendingNames[0] != oauthMigration || statusAfterRecovery.PendingNames[1] != webhookMigration {
				t.Errorf("PendingNames after recovery = %v, want [%s %s]", statusAfterRecovery.PendingNames, oauthMigration, webhookMigration)
			}
			if got := statusAfterRecovery.String(); got != "applied 1, pending 2" {
				t.Errorf("status String() after recovery = %q, want applied 1, pending 2", got)
			}
			if err := RecoverInterruptedMigration(ctx, handle, oauthMigration); err == nil || !strings.Contains(err.Error(), "already rolled back") {
				t.Fatalf("repeated recovery error = %v, want already rolled back", err)
			}
			if got := fmt.Sprint(loadBookkeeping(t, handle)); got != fmt.Sprint(rowsAfterRecovery) {
				t.Errorf("repeated recovery changed ledger:\nbefore=%s\nafter=%s", fmt.Sprint(rowsAfterRecovery), got)
			}
			round2AssertSQLiteLockFree(t, handle, "after recovery")

			// Retry applies oauth then webhook, appends a new finished oauth
			// row and keeps the rolled-back audit row untouched.
			retried, retryErr := ApplyMigrations(ctx, handle)
			if retryErr != nil {
				t.Fatalf("ApplyMigrations retry after recovery: %v", retryErr)
			}
			if retried.Applied != 3 || retried.Pending != 0 || len(retried.PendingNames) != 0 || len(retried.Interrupted) != 0 || len(retried.Unknown) != 0 {
				t.Errorf("status after retry = %+v, want applied 3 pending 0", retried)
			}
			if got := retried.String(); got != "applied 3, pending 0" {
				t.Errorf("status String() after retry = %q, want applied 3, pending 0", got)
			}
			rowsAfterRetry := loadBookkeeping(t, handle)
			if len(rowsAfterRetry) != 4 {
				t.Fatalf("ledger rows after retry = %d (%+v), want 4 (init, oauth audit, oauth retry, webhook)", len(rowsAfterRetry), rowsAfterRetry)
			}
			var auditRow, finishedOAuth *bookkeepingRow
			for i := range rowsAfterRetry {
				row := &rowsAfterRetry[i]
				if row.ID == oauthRow.ID {
					auditRow = row
				}
				if row.MigrationName == oauthMigration && row.ID != oauthRow.ID && row.FinishedAt.Valid && !row.RolledBackAt.Valid {
					finishedOAuth = row
				}
			}
			if auditRow == nil || !auditRow.RolledBackAt.Valid || auditRow.Logs != recovered.Logs {
				t.Errorf("rolled-back audit row changed after retry: %+v", auditRow)
			}
			if finishedOAuth == nil {
				t.Fatal("no new finished oauth ledger row after retry")
			}
			if finishedOAuth.AppliedStepsCount.Valid && finishedOAuth.AppliedStepsCount.Int64 != 1 {
				t.Errorf("retried oauth applied_steps_count = %d, want 1", finishedOAuth.AppliedStepsCount.Int64)
			}

			// Schema now has the full target shape, data survived, foreign keys
			// are intact and the backfilled OAuthBinding row was created.
			if got := round2SQLiteColumns(t, handle, "User"); got == beforeCols || strings.Contains(got, "oauthProvider") || strings.Contains(got, "oauthId") {
				t.Errorf("User columns after retry = %q, want rebuilt schema without oauthProvider/oauthId", got)
			}
			if !tableExists(t, handle, "OAuthBinding") || !tableExists(t, handle, "Webhook") {
				t.Error("full schema missing after retry")
			}
			round2SQLiteIntegrityOK(t, handle)
			if got := round2CountRows(t, handle, `SELECT count(*) FROM "User" WHERE "id" = ? AND "username" = 'alice' AND "displayName" = 'Alice Keep' AND "email" = 'alice@example.invalid' AND "role" = 'user'`, userID); got != 1 {
				t.Errorf("marker user after retry count = %d, want 1", got)
			}
			if got := round2CountRows(t, handle, `SELECT count(*) FROM "Channel" WHERE "name" = 'alerts' AND "ownerId" = ?`, userID); got != 1 {
				t.Errorf("marker channel after retry count = %d, want 1", got)
			}
			if got := round2CountRows(t, handle, `SELECT count(*) FROM "Message" WHERE "uuid" = 'msg-keep-1' AND "ownerId" = ?`, userID); got != 1 {
				t.Errorf("marker message after retry count = %d, want 1", got)
			}
			if got := round2CountRows(t, handle, `SELECT count(*) FROM "OAuthBinding" WHERE "userId" = ? AND "provider" = 'github' AND "oauthId" = 'gh-1001'`, userID); got != 1 {
				t.Errorf("backfilled OAuthBinding rows = %d, want 1", got)
			}
			if _, err := handle.ExecContext(ctx, `INSERT INTO "Webhook" ("ownerId", "name", "link", "targetChannel") VALUES (?, 'hook', 'https://example.invalid/hook', 'alerts')`, userID); err != nil {
				t.Errorf("insert Webhook after retry: %v", err)
			}

			// Idempotent re-apply adds no rows and keeps the audit history.
			idempotent, err := ApplyMigrations(ctx, handle)
			if err != nil {
				t.Fatalf("idempotent ApplyMigrations: %v", err)
			}
			if idempotent.Applied != 3 || idempotent.Pending != 0 {
				t.Errorf("idempotent status = %s, want applied 3, pending 0", idempotent.String())
			}
			if got := fmt.Sprint(loadBookkeeping(t, handle)); got != fmt.Sprint(rowsAfterRetry) {
				t.Errorf("idempotent re-apply changed ledger:\nbefore=%s\nafter=%s", fmt.Sprint(rowsAfterRetry), got)
			}
			round2AssertSQLiteLockFree(t, handle, "after retry")
		})
	}
}

// A failing SQLite migration rolls back every statement in its transaction,
// including DDL and backfill inserts that ran before the failing statement.
// The ledger records rolled_back_at (retryable), no partial schema survives,
// and dropping the obstruction allows a clean retry that preserves data.
func TestRound2SQLiteFailureRollsBackWholeTransactionAndRetries(t *testing.T) {
	ctx := context.Background()
	handle := openMigrateTestDB(t)
	migrations := mustMigrations(t)
	if _, err := applyMigrations(ctx, handle, migrations[:1]); err != nil {
		t.Fatalf("apply init before failure scenario: %v", err)
	}
	result, err := handle.ExecContext(ctx,
		`INSERT INTO "User" ("username", "displayName", "oauthProvider", "oauthId")
		 VALUES ('bob', 'Bob Keep', 'github', 'gh-2002')`)
	if err != nil {
		t.Fatalf("insert marker user: %v", err)
	}
	userID, _ := result.LastInsertId()
	beforeCols := round2SQLiteColumns(t, handle, "User")

	// 0002 runs CREATE TABLE OAuthBinding and its backfill INSERT before it
	// tries CREATE TABLE new_User. Pre-creating new_User makes that later
	// statement fail, so the test proves the earlier DDL/backfill are rolled
	// back with the transaction rather than left behind.
	if _, err := handle.ExecContext(ctx, `CREATE TABLE "new_User" ("obstruction" INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create obstructing new_User table: %v", err)
	}
	_, applyErr := ApplyMigrations(ctx, handle)
	if applyErr == nil {
		t.Fatal("ApplyMigrations succeeded despite obstructing new_User table")
	}
	for _, want := range []string{oauthMigration, "already exists", "rolled back"} {
		if !strings.Contains(applyErr.Error(), want) {
			t.Errorf("apply error %q missing %q", applyErr.Error(), want)
		}
	}
	if tableExists(t, handle, "OAuthBinding") {
		t.Error("OAuthBinding survived the failed migration: SQLite transaction rollback did not cover earlier DDL")
	}
	if got := round2SQLiteColumns(t, handle, "User"); got != beforeCols {
		t.Errorf("User columns after failed migration = %q, want unchanged %q", got, beforeCols)
	}
	if got := round2CountRows(t, handle, `SELECT count(*) FROM "User" WHERE "id" = ? AND "displayName" = 'Bob Keep' AND "oauthProvider" = 'github'`, userID); got != 1 {
		t.Errorf("marker user after failed migration count = %d, want 1", got)
	}
	if !tableExists(t, handle, "new_User") {
		t.Error("pre-existing obstructing new_User table disappeared")
	}

	rows := loadBookkeeping(t, handle)
	if len(rows) != 2 {
		t.Fatalf("ledger rows after failure = %d (%+v), want 2 (init applied + oauth rolled back)", len(rows), rows)
	}
	var failed *bookkeepingRow
	for i := range rows {
		if rows[i].MigrationName == oauthMigration {
			failed = &rows[i]
		}
	}
	if failed == nil {
		t.Fatal("no ledger row for failed oauth migration")
	}
	if failed.FinishedAt.Valid || !failed.RolledBackAt.Valid || failed.RolledBackAt.Int64 <= 0 {
		t.Errorf("failed row finished/rolled_back = %+v / %+v, want finished NULL and rolled_back set", failed.FinishedAt, failed.RolledBackAt)
	}
	if failed.AppliedStepsCount.Valid && failed.AppliedStepsCount.Int64 != 0 {
		t.Errorf("failed row applied_steps_count = %d, want 0", failed.AppliedStepsCount.Int64)
	}
	if !failed.Logs.Valid || !strings.Contains(failed.Logs.String, "new_User") || !strings.Contains(failed.Logs.String, "already exists") {
		t.Errorf("failed row logs = %+v, want SQLite error text", failed.Logs)
	}

	// --check reports the rolled-back attempt as pending again (retryable).
	status, err := InspectMigrations(ctx, handle)
	if err != nil {
		t.Fatalf("InspectMigrations after transaction rollback: %v", err)
	}
	if status.Applied != 1 || status.Pending != 2 || len(status.Interrupted) != 0 || len(status.Unknown) != 0 {
		t.Errorf("status after failure = %+v, want applied 1 pending 2 no diagnostics", status)
	}
	if len(status.PendingNames) != 2 || status.PendingNames[0] != oauthMigration || status.PendingNames[1] != webhookMigration {
		t.Errorf("PendingNames after failure = %v", status.PendingNames)
	}

	// Remove the obstruction and retry: success preserves the audit row and data.
	if _, err := handle.ExecContext(ctx, `DROP TABLE "new_User"`); err != nil {
		t.Fatalf("drop obstructing new_User: %v", err)
	}
	retried, retryErr := ApplyMigrations(ctx, handle)
	if retryErr != nil {
		t.Fatalf("ApplyMigrations retry: %v", retryErr)
	}
	if retried.Applied != 3 || retried.Pending != 0 {
		t.Errorf("status after retry = %s, want applied 3, pending 0", retried.String())
	}
	rowsAfter := loadBookkeeping(t, handle)
	if len(rowsAfter) != 4 {
		t.Fatalf("ledger rows after retry = %d, want 4 (audit + 3 applied)", len(rowsAfter))
	}
	auditKept := false
	for _, row := range rowsAfter {
		if row.ID == failed.ID {
			auditKept = row.RolledBackAt.Valid && !row.FinishedAt.Valid && row.Logs == failed.Logs
		}
	}
	if !auditKept {
		t.Error("failed attempt audit row was not preserved unchanged after retry")
	}
	if got := round2CountRows(t, handle, `SELECT count(*) FROM "OAuthBinding" WHERE "userId" = ? AND "provider" = 'github' AND "oauthId" = 'gh-2002'`, userID); got != 1 {
		t.Errorf("backfilled OAuthBinding after retry = %d, want 1", got)
	}
	round2SQLiteIntegrityOK(t, handle)
}

var _ = sql.ErrNoRows

// Recovery only trusts migration statements whose created objects can be
// verified. Every embedded migration statement is preceded by SQL comments,
// so extraction must look past leading comments instead of treating the
// migration as unclassifiable or verifying zero objects.
func TestRound2RecoveryObjectExtraction(t *testing.T) {
	sqliteMigrations := mustMigrations(t)
	sqliteTables := sqliteCreatedTableNames(splitSQLStatements(sqliteMigrations[1].SQL))
	if len(sqliteTables) != 2 || sqliteTables[0] != "OAuthBinding" || sqliteTables[1] != "new_User" {
		t.Fatalf("SQLite oauth created tables = %v, want [OAuthBinding new_User]", sqliteTables)
	}
	if got := sqliteCreatedTableNames(splitSQLStatements(sqliteMigrations[0].SQL)); len(got) != 7 {
		t.Fatalf("SQLite init created tables = %v (count %d), want 7 tables (OAuthBinding is added by 0002)", got, len(got))
	}

	mysqlMigrations, err := LoadMigrationsFor(EngineMySQL)
	if err != nil {
		t.Fatalf("LoadMigrationsFor(mysql): %v", err)
	}
	mysqlStatements := splitSQLStatements(mysqlMigrations[0].SQL)
	mysqlTables, err := mysqlCreatedTableNames(mysqlStatements)
	if err != nil {
		t.Fatalf("mysqlCreatedTableNames: %v", err)
	}
	if len(mysqlStatements) != 8 || len(mysqlTables) != 8 {
		t.Fatalf("MySQL init statements/tables = %d/%d, want 8/8", len(mysqlStatements), len(mysqlTables))
	}
	wantMySQL := []string{"User", "OAuthBinding", "Channel", "Message", "MessageDelivery", "Webhook", "Option", "EmailCode"}
	if fmt.Sprint(mysqlTables) != fmt.Sprint(wantMySQL) {
		t.Errorf("MySQL init tables = %v, want %v", mysqlTables, wantMySQL)
	}

	postgresMigrations, err := LoadMigrationsFor(EnginePostgres)
	if err != nil {
		t.Fatalf("LoadMigrationsFor(postgres): %v", err)
	}
	postgresStatements := splitSQLStatements(postgresMigrations[0].SQL)
	postgresRelations, err := postgresCreatedRelations(postgresStatements)
	if err != nil {
		t.Fatalf("postgresCreatedRelations: %v", err)
	}
	if len(postgresRelations) != len(postgresStatements) || len(postgresStatements) == 0 {
		t.Fatalf("PostgreSQL relation extraction = %d of %d statements, want all classified", len(postgresRelations), len(postgresStatements))
	}
	relationSet := make(map[string]bool, len(postgresRelations))
	for _, relation := range postgresRelations {
		relationSet[relation] = true
	}
	for _, want := range []string{
		"User", "OAuthBinding", "OAuthBinding_userId_idx", "Channel", "Channel_ownerId_type_idx",
		"Message", "Message_ownerId_createdAt_idx", "Message_status_idx", "MessageDelivery",
		"MessageDelivery_messageId_idx", "Webhook", "Option", "EmailCode", "EmailCode_email_purpose_idx",
	} {
		if !relationSet[want] {
			t.Errorf("PostgreSQL relation extraction missing %q (got %v)", want, postgresRelations)
		}
	}
}
