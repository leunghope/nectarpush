package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// round2ForEachRemote runs fn against real MySQL and PostgreSQL using the
// NP_INTEGRATION_* URLs. Missing variables skip visibly, while
// NP_REQUIRE_DB_INTEGRATION=1 turns an absent variable into a hard failure.
func round2ForEachRemote(t *testing.T, fn func(t *testing.T, engine Engine, baseURL string)) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		engine Engine
		env    string
	}{
		{name: "mysql", engine: EngineMySQL, env: "NP_INTEGRATION_MYSQL_URL"},
		{name: "postgres", engine: EnginePostgres, env: "NP_INTEGRATION_POSTGRES_URL"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			baseURL := round2IntegrationURL(t, tc.env)
			fn(t, tc.engine, baseURL)
		})
	}
}

func round2FreshRemote(t *testing.T, engine Engine, baseURL string) (*round2RemoteDB, *sql.DB) {
	t.Helper()
	fresh := newRound2RemoteDB(t, engine, baseURL)
	t.Logf("fresh %s database: name=%s created=%v", engine, fresh.Name, fresh.Created)
	handle := round2OpenRemote(t, fresh.URL, engine)
	return fresh, handle
}

func round2QuoteIdent(engine Engine, ident string) string {
	if engine == EnginePostgres {
		return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
	}
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
}

func round2SeedUser(t *testing.T, handle *sql.DB, engine Engine, username string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	query := fmt.Sprintf(
		"INSERT INTO %s (%s, %s, %s, %s) VALUES (%s, %s, %s, %s)",
		round2QuoteIdent(engine, "User"),
		round2QuoteIdent(engine, "username"),
		round2QuoteIdent(engine, "displayName"),
		round2QuoteIdent(engine, "role"),
		round2QuoteIdent(engine, "createdAt"),
		round2Placeholder(engine, 1),
		round2Placeholder(engine, 2),
		round2Placeholder(engine, 3),
		round2Placeholder(engine, 4),
	)
	if _, err := handle.ExecContext(ctx, query, username, "Round Two User", "user", time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed User row %q: %v", username, err)
	}
}

func round2CountSeedUsers(t *testing.T, handle *sql.DB, engine Engine, username string) int {
	t.Helper()
	return round2CountRows(t, handle,
		fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE %s = %s",
			round2QuoteIdent(engine, "User"), round2QuoteIdent(engine, "username"), round2Placeholder(engine, 1)),
		username)
}

func round2ParseRemoteLog(t *testing.T, raw string) remoteMigrationLog {
	t.Helper()
	var parsed remoteMigrationLog
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &parsed); err != nil {
		t.Fatalf("parse remote migration log %q: %v", raw, err)
	}
	return parsed
}

func round2ParseRemoteLogLines(t *testing.T, raw string) []remoteMigrationLog {
	t.Helper()
	var result []remoteMigrationLog
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var parsed remoteMigrationLog
		if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &parsed); err != nil {
			t.Fatalf("parse remote migration log line %q: %v", line, err)
		}
		result = append(result, parsed)
	}
	return result
}

func round2RequireContains(t *testing.T, label, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Fatalf("%s = %q, want substring %q", label, got, want)
		}
	}
}

func round2RequireNotContains(t *testing.T, label, got string, unwanted ...string) {
	t.Helper()
	for _, bad := range unwanted {
		if strings.Contains(got, bad) {
			t.Fatalf("%s = %q, must not contain %q", label, got, bad)
		}
	}
}

func round2FindLedgerRowByName(t *testing.T, rows []round2LedgerRow, name string) round2LedgerRow {
	t.Helper()
	for _, row := range rows {
		if row.MigrationName == name {
			return row
		}
	}
	t.Fatalf("no ledger row for migration %q in %+v", name, rows)
	return round2LedgerRow{}
}

// TestRound2RemoteMigrationHistorySafety verifies that both remote engines
// reject unknown versions (finished or not), checksum drift and unfinished
// ledger rows in --check and --apply without modifying schema or data, and
// that rolled-back rows remain retryable.
func TestRound2RemoteMigrationHistorySafety(t *testing.T) {
	round2ForEachRemote(t, func(t *testing.T, engine Engine, baseURL string) {
		_, handle := round2FreshRemote(t, engine, baseURL)
		migrations, err := LoadMigrationsFor(engine)
		if err != nil {
			t.Fatalf("LoadMigrationsFor(%s): %v", engine, err)
		}
		if len(migrations) != 1 {
			t.Fatalf("embedded %s migrations = %d, want 1", engine, len(migrations))
		}
		only := migrations[0]

		// Inspection on an empty database is read-only: all migrations pending
		// and no ledger table created.
		pre, err := InspectMigrations(context.Background(), handle)
		if err != nil {
			t.Fatalf("InspectMigrations before apply: %v", err)
		}
		if pre.Applied != 0 || pre.Pending != len(migrations) || len(pre.PendingNames) != len(migrations) || pre.PendingNames[0] != only.Name {
			t.Fatalf("pre-apply status = %+v", pre)
		}
		if len(pre.Unknown) != 0 || len(pre.Interrupted) != 0 {
			t.Fatalf("pre-apply status has unexpected diagnostics: %+v", pre)
		}
		if got, want := pre.String(), fmt.Sprintf("applied 0, pending %d", len(migrations)); got != want {
			t.Fatalf("pre-apply status string = %q, want %q", got, want)
		}
		if round2LedgerExists(t, handle, engine) {
			t.Fatalf("InspectMigrations created the ledger table on a fresh database")
		}

		applied, err := ApplyMigrations(context.Background(), handle)
		if err != nil {
			t.Fatalf("ApplyMigrations: %v", err)
		}
		if applied.Applied != len(migrations) || applied.Pending != 0 {
			t.Fatalf("ApplyMigrations status = %+v", applied)
		}
		if got, want := applied.String(), fmt.Sprintf("applied %d, pending 0", len(migrations)); got != want {
			t.Fatalf("ApplyMigrations status string = %q, want %q", got, want)
		}
		rows := round2LoadLedgerRows(t, handle, engine)
		if len(rows) != len(migrations) {
			t.Fatalf("ledger rows after apply = %d, want %d", len(rows), len(migrations))
		}
		for _, row := range rows {
			if !row.FinishedAt.Valid || row.RolledBackAt.Valid || row.Checksum != only.Checksum || row.MigrationName != only.Name {
				t.Fatalf("applied ledger row = %+v", row)
			}
		}
		for _, table := range round2CoreTables {
			if !round2TableExists(t, handle, engine, table) {
				t.Fatalf("table %q missing after apply", table)
			}
		}
		if engine == EnginePostgres {
			for _, relation := range round2PostgresExpectedRelations(t, migrations) {
				if !round2TableExists(t, handle, engine, relation) {
					t.Fatalf("relation %q missing after apply", relation)
				}
			}
		}

		// Idempotent re-apply must not add rows.
		again, err := ApplyMigrations(context.Background(), handle)
		if err != nil {
			t.Fatalf("idempotent ApplyMigrations: %v", err)
		}
		if again.Applied != applied.Applied || again.Pending != 0 {
			t.Fatalf("idempotent ApplyMigrations status = %+v, first = %+v", again, applied)
		}
		if got := len(round2LoadLedgerRows(t, handle, engine)); got != len(migrations) {
			t.Fatalf("ledger rows after idempotent apply = %d, want %d", got, len(migrations))
		}

		// Seed application data that must survive rejected check/apply runs.
		const markerUser = "round2_safety_marker"
		round2SeedUser(t, handle, engine, markerUser)
		if got := round2CountSeedUsers(t, handle, engine, markerUser); got != 1 {
			t.Fatalf("seeded marker rows = %d, want 1", got)
		}

		// Unknown migration versions are rejected whatever their state, in both
		// InspectMigrations (--check) and ApplyMigrations (--apply).
		for _, variant := range []struct {
			name       string
			finished   sql.NullInt64
			rolledBack sql.NullInt64
		}{
			{name: "finished", finished: sql.NullInt64{Int64: time.Now().UnixMilli(), Valid: true}},
			{name: "unfinished"},
			{name: "rolled_back", rolledBack: sql.NullInt64{Int64: time.Now().UnixMilli(), Valid: true}},
		} {
			unknownName := "20991231235959_future_remote_migration"
			unknownID := "unknown-" + variant.name
			round2InsertLedgerRow(t, handle, engine, round2LedgerRow{
				ID:            unknownID,
				Checksum:      strings.Repeat("a", 64),
				MigrationName: unknownName,
				StartedAt:     time.Now().UnixMilli(),
				FinishedAt:    variant.finished,
				RolledBackAt:  variant.rolledBack,
			})

			status, err := InspectMigrations(context.Background(), handle)
			if err == nil {
				t.Fatalf("InspectMigrations accepted unknown %s migration %q", variant.name, unknownName)
			}
			round2RequireContains(t, "unknown inspect error", err.Error(), "unknown migration version", unknownName)
			if len(status.Unknown) != 1 || status.Unknown[0] != unknownName {
				t.Fatalf("unknown inspect status = %+v", status)
			}
			if status.Applied != len(migrations) || status.Pending != 0 {
				t.Fatalf("unknown inspect counts = applied %d, pending %d; want %d, 0", status.Applied, status.Pending, len(migrations))
			}
			if got := status.String(); !strings.HasPrefix(got, fmt.Sprintf("applied %d, pending 0", len(migrations))) || !strings.Contains(got, "unknown 1") {
				t.Fatalf("unknown inspect status string = %q", got)
			}

			_, applyErr := ApplyMigrations(context.Background(), handle)
			if applyErr == nil {
				t.Fatalf("ApplyMigrations accepted unknown %s migration %q", variant.name, unknownName)
			}
			round2RequireContains(t, "unknown apply error", applyErr.Error(), "unknown migration version", unknownName)
			if got := len(round2LoadLedgerRows(t, handle, engine)); got != len(migrations)+1 {
				t.Fatalf("ledger rows after rejected unknown %s apply = %d, want %d", variant.name, got, len(migrations)+1)
			}
			for _, table := range round2CoreTables {
				if !round2TableExists(t, handle, engine, table) {
					t.Fatalf("table %q missing after rejected unknown %s apply", table, variant.name)
				}
			}
			if got := round2CountSeedUsers(t, handle, engine, markerUser); got != 1 {
				t.Fatalf("marker rows after rejected unknown %s apply = %d, want 1", variant.name, got)
			}

			round2Exec(t, handle, fmt.Sprintf("DELETE FROM %s WHERE id = %s", round2LedgerTable(engine), round2Placeholder(engine, 1)), unknownID)
		}

		// Checksum drift is rejected without changing the schema or data.
		originalChecksum := rows[0].Checksum
		round2Exec(t, handle, fmt.Sprintf("UPDATE %s SET checksum = %s WHERE id = %s",
			round2LedgerTable(engine), round2Placeholder(engine, 1), round2Placeholder(engine, 2)),
			strings.Repeat("0", 64), rows[0].ID)
		driftStatus, driftErr := InspectMigrations(context.Background(), handle)
		if driftErr == nil {
			t.Fatalf("InspectMigrations accepted checksum drift")
		}
		round2RequireContains(t, "checksum drift inspect error", driftErr.Error(), "checksum mismatch", only.Name)
		if driftStatus.Applied != len(migrations)-1 || driftStatus.Pending != 0 || len(driftStatus.Unknown) != 0 || len(driftStatus.Interrupted) != 0 {
			t.Fatalf("checksum drift inspect status = %+v", driftStatus)
		}
		if got := driftStatus.String(); !strings.HasPrefix(got, fmt.Sprintf("applied %d, pending 0", len(migrations)-1)) {
			t.Fatalf("checksum drift status string = %q", got)
		}
		_, driftApplyErr := ApplyMigrations(context.Background(), handle)
		if driftApplyErr == nil {
			t.Fatalf("ApplyMigrations accepted checksum drift")
		}
		round2RequireContains(t, "checksum drift apply error", driftApplyErr.Error(), "checksum mismatch", only.Name)
		if got := len(round2LoadLedgerRows(t, handle, engine)); got != len(migrations) {
			t.Fatalf("ledger rows after rejected drift apply = %d, want %d", got, len(migrations))
		}
		if got := round2CountSeedUsers(t, handle, engine, markerUser); got != 1 {
			t.Fatalf("marker rows after rejected drift apply = %d, want 1", got)
		}
		round2Exec(t, handle, fmt.Sprintf("UPDATE %s SET checksum = %s WHERE id = %s",
			round2LedgerTable(engine), round2Placeholder(engine, 1), round2Placeholder(engine, 2)),
			originalChecksum, rows[0].ID)

		// An unfinished known migration blocks both check and apply.
		unfinishedID := "unfinished-known"
		round2InsertLedgerRow(t, handle, engine, round2LedgerRow{
			ID:            unfinishedID,
			Checksum:      only.Checksum,
			MigrationName: only.Name,
			StartedAt:     time.Now().UnixMilli(),
		})
		unfinishedStatus, unfinishedErr := InspectMigrations(context.Background(), handle)
		if unfinishedErr == nil {
			t.Fatalf("InspectMigrations accepted unfinished migration")
		}
		round2RequireContains(t, "unfinished inspect error", unfinishedErr.Error(), "unfinished migration", only.Name)
		if len(unfinishedStatus.Interrupted) != 1 || unfinishedStatus.Interrupted[0] != only.Name {
			t.Fatalf("unfinished inspect status = %+v", unfinishedStatus)
		}
		if unfinishedStatus.Applied != len(migrations) || unfinishedStatus.Pending != 0 || len(unfinishedStatus.Unknown) != 0 {
			t.Fatalf("unfinished inspect counts = %+v", unfinishedStatus)
		}
		if got := unfinishedStatus.String(); !strings.HasPrefix(got, fmt.Sprintf("applied %d, pending 0", len(migrations))) || !strings.Contains(got, "interrupted 1") {
			t.Fatalf("unfinished inspect status string = %q", got)
		}
		_, unfinishedApplyErr := ApplyMigrations(context.Background(), handle)
		if unfinishedApplyErr == nil {
			t.Fatalf("ApplyMigrations accepted unfinished migration")
		}
		round2RequireContains(t, "unfinished apply error", unfinishedApplyErr.Error(), "unfinished migration", only.Name)
		if got := len(round2LoadLedgerRows(t, handle, engine)); got != len(migrations)+1 {
			t.Fatalf("ledger rows after rejected unfinished apply = %d, want %d", got, len(migrations)+1)
		}
		if got := round2CountSeedUsers(t, handle, engine, markerUser); got != 1 {
			t.Fatalf("marker rows after rejected unfinished apply = %d, want 1", got)
		}
		round2Exec(t, handle, fmt.Sprintf("DELETE FROM %s WHERE id = %s", round2LedgerTable(engine), round2Placeholder(engine, 1)), unfinishedID)

		// Restored ledger is clean again.
		clean, err := InspectMigrations(context.Background(), handle)
		if err != nil {
			t.Fatalf("InspectMigrations after restoring ledger: %v", err)
		}
		if got, want := clean.String(), fmt.Sprintf("applied %d, pending 0", len(migrations)); got != want {
			t.Fatalf("restored status string = %q, want %q", got, want)
		}
	})
}

var round2CoreTables = []string{"User", "OAuthBinding", "Channel", "Message", "MessageDelivery", "Webhook", "Option", "EmailCode"}

func round2PostgresExpectedRelations(t *testing.T, migrations []Migration) []string {
	t.Helper()
	var relations []string
	for _, migration := range migrations {
		extracted, err := postgresCreatedRelations(splitSQLStatements(migration.SQL))
		if err != nil {
			t.Fatalf("extract PostgreSQL relations for %s: %v", migration.Name, err)
		}
		relations = append(relations, extracted...)
	}
	return relations
}

// TestRound2RemoteRolledBackRetrySemantics verifies that an audited
// rolled_back row is ignored by --check, reported as pending, and lets
// --apply retry while preserving the old audit row.
func TestRound2RemoteRolledBackRetrySemantics(t *testing.T) {
	round2ForEachRemote(t, func(t *testing.T, engine Engine, baseURL string) {
		_, handle := round2FreshRemote(t, engine, baseURL)
		migrations, err := LoadMigrationsFor(engine)
		if err != nil {
			t.Fatalf("LoadMigrationsFor(%s): %v", engine, err)
		}
		only := migrations[0]
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := ensureRemoteMigrationsTable(ctx, handle, engine); err != nil {
			t.Fatalf("ensureRemoteMigrationsTable: %v", err)
		}
		rolledBackID := "rolled-back-retry"
		rolledBackAt := time.Now().UnixMilli() - 1000
		round2InsertLedgerRow(t, handle, engine, round2LedgerRow{
			ID:            rolledBackID,
			Checksum:      only.Checksum,
			MigrationName: only.Name,
			StartedAt:     rolledBackAt - 500,
			RolledBackAt:  sql.NullInt64{Int64: rolledBackAt, Valid: true},
			Logs:          sql.NullString{String: "previous attempt rolled back by test", Valid: true},
		})

		status, err := InspectMigrations(context.Background(), handle)
		if err != nil {
			t.Fatalf("InspectMigrations with rolled_back row: %v", err)
		}
		if status.Applied != 0 || status.Pending != len(migrations) || len(status.Interrupted) != 0 || len(status.Unknown) != 0 {
			t.Fatalf("status with rolled_back row = %+v", status)
		}
		if got, want := status.String(), fmt.Sprintf("applied 0, pending %d", len(migrations)); got != want {
			t.Fatalf("status string with rolled_back row = %q, want %q", got, want)
		}

		applied, err := ApplyMigrations(context.Background(), handle)
		if err != nil {
			t.Fatalf("ApplyMigrations after rolled_back row: %v", err)
		}
		if applied.Applied != len(migrations) || applied.Pending != 0 {
			t.Fatalf("ApplyMigrations after rolled_back row status = %+v", applied)
		}
		rows := round2LoadLedgerRows(t, handle, engine)
		if len(rows) != 2 {
			t.Fatalf("ledger rows after retry = %d, want 2 (audit + new attempt)", len(rows))
		}
		var audit, finished int
		for _, row := range rows {
			switch {
			case row.ID == rolledBackID:
				audit++
				if row.FinishedAt.Valid || !row.RolledBackAt.Valid || row.RolledBackAt.Int64 != rolledBackAt || row.Logs.String != "previous attempt rolled back by test" {
					t.Fatalf("rolled_back audit row was mutated: %+v", row)
				}
			case row.FinishedAt.Valid && !row.RolledBackAt.Valid:
				finished++
				if row.Checksum != only.Checksum || row.MigrationName != only.Name {
					t.Fatalf("retry finished row = %+v", row)
				}
			default:
				t.Fatalf("unexpected ledger row after retry: %+v", row)
			}
		}
		if audit != 1 || finished != 1 {
			t.Fatalf("audit rows = %d, finished rows = %d; want 1 and 1", audit, finished)
		}
		for _, table := range round2CoreTables {
			if !round2TableExists(t, handle, engine, table) {
				t.Fatalf("table %q missing after rolled_back retry", table)
			}
		}
		again, err := ApplyMigrations(context.Background(), handle)
		if err != nil || again.Applied != len(migrations) || again.Pending != 0 || len(round2LoadLedgerRows(t, handle, engine)) != 2 {
			t.Fatalf("idempotent apply after retry: status=%+v err=%v rows=%d", again, err, len(round2LoadLedgerRows(t, handle, engine)))
		}
	})
}

// TestRound2RemoteMySQLPartialDDLAndRecovery forces a deterministic failure
// between MySQL DDL statements (statement 4 of 8) by canceling the apply
// context from the test-only hook. MySQL DDL auto-commits, so three tables are
// already live; the ledger must remain unfinished with truthful partial state,
// --check/--apply must refuse until explicit verified recovery, and the retry
// after recovery must complete without losing existing data.
func TestRound2RemoteMySQLPartialDDLAndRecovery(t *testing.T) {
	baseURL := strings.TrimSpace(os.Getenv("NP_INTEGRATION_MYSQL_URL"))
	if baseURL == "" {
		if os.Getenv("NP_REQUIRE_DB_INTEGRATION") == "1" {
			t.Fatalf("NP_INTEGRATION_MYSQL_URL is not set while NP_REQUIRE_DB_INTEGRATION=1")
		}
		t.Skipf("NP_INTEGRATION_MYSQL_URL not set; skipping real MySQL partial DDL integration")
	}
	_, handle := round2FreshRemote(t, EngineMySQL, baseURL)
	migrations, err := LoadMigrationsFor(EngineMySQL)
	if err != nil {
		t.Fatalf("LoadMigrationsFor(mysql): %v", err)
	}
	only := migrations[0]
	statements := splitSQLStatements(only.SQL)
	const failStep = 4
	if len(statements) < failStep {
		t.Fatalf("mysql migration has %d statements, need at least %d", len(statements), failStep)
	}
	objects := round2CoreTables

	failCtx, cancelFail := context.WithCancel(context.Background())
	defer cancelFail()
	var once sync.Once
	previousHook := migrationTestHook
	migrationTestHook = func(stage, hookEngine, hookMigration string, step, total int) {
		if stage == "remote_statement_before" && hookEngine == string(EngineMySQL) &&
			hookMigration == only.Name && step == failStep {
			once.Do(cancelFail)
		}
	}
	_, applyErr := ApplyMigrations(failCtx, handle)
	migrationTestHook = previousHook
	if applyErr == nil {
		t.Fatalf("ApplyMigrations unexpectedly succeeded when context was canceled at statement %d", failStep)
	}
	round2RequireContains(t, "MySQL partial failure error", applyErr.Error(),
		"partially applied",
		"3/8 statements committed",
		"MySQL DDL auto-commits",
		"category: canceled or timed out",
		"statement 4/8",
	)
	round2RequireNotContains(t, "MySQL partial failure error", applyErr.Error(), "was rolled back")

	appliedBefore := int64(3)
	for index, table := range objects {
		exists := round2TableExists(t, handle, EngineMySQL, table)
		want := int64(index) < appliedBefore
		if exists != want {
			t.Fatalf("after partial failure table %q exists=%t, want %t (%d/%d recorded)", table, exists, want, appliedBefore, len(objects))
		}
	}

	rows := round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(rows) != 1 {
		t.Fatalf("ledger rows after partial failure = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.FinishedAt.Valid || row.RolledBackAt.Valid || row.AppliedStepsCount != appliedBefore ||
		row.Checksum != only.Checksum || row.MigrationName != only.Name || !row.Logs.Valid {
		t.Fatalf("partial failure ledger row = %+v", row)
	}
	originalLogs := row.Logs.String
	partialLog := round2ParseRemoteLog(t, originalLogs)
	if partialLog.State != "partial_ddl_applied" || partialLog.Engine != "mysql" ||
		int64(partialLog.AppliedSteps) != appliedBefore || partialLog.TotalSteps != len(statements) ||
		partialLog.ErrorCategory != "canceled or timed out" ||
		!strings.Contains(partialLog.Error, "statement 4/8") {
		t.Fatalf("partial failure log = %+v", partialLog)
	}

	// --check and --apply must both reject until explicit recovery.
	checkStatus, checkErr := InspectMigrations(context.Background(), handle)
	if checkErr == nil {
		t.Fatalf("InspectMigrations accepted partially applied MySQL migration")
	}
	round2RequireContains(t, "partial inspect error", checkErr.Error(), "unfinished migration", only.Name)
	if checkStatus.Applied != 0 || checkStatus.Pending != 1 || len(checkStatus.Interrupted) != 1 || checkStatus.Interrupted[0] != only.Name {
		t.Fatalf("partial inspect status = %+v", checkStatus)
	}
	if got := checkStatus.String(); got != "applied 0, pending 1, interrupted 1" {
		t.Fatalf("partial inspect status string = %q", got)
	}
	_, secondApplyErr := ApplyMigrations(context.Background(), handle)
	if secondApplyErr == nil {
		t.Fatalf("second ApplyMigrations accepted partially applied MySQL migration without recovery")
	}
	round2RequireContains(t, "second apply error", secondApplyErr.Error(), "unfinished migration", only.Name)
	rows = round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(rows) != 1 || rows[0].AppliedStepsCount != appliedBefore || rows[0].RolledBackAt.Valid {
		t.Fatalf("unexpected ledger after rejected second apply: %+v", rows)
	}

	// Data written into already-applied partial schema must survive recovery
	// and the retry (CREATE TABLE IF NOT EXISTS keeps existing tables).
	const markerUser = "partial_ddl_marker"
	round2SeedUser(t, handle, EngineMySQL, markerUser)
	if got := round2CountSeedUsers(t, handle, EngineMySQL, markerUser); got != 1 {
		t.Fatalf("marker rows after seeding partial schema = %d, want 1", got)
	}

	// Recovery must reject empty/unknown names, wrong engine handles and any
	// live/ledger disagreement without modifying the ledger.
	if err := RecoverInterruptedMigration(context.Background(), handle, ""); err == nil || !strings.Contains(err.Error(), "migration name is required") {
		t.Fatalf("recover with empty name error = %v", err)
	}
	if err := RecoverInterruptedMigration(context.Background(), handle, "20991231235959_missing"); err == nil || !strings.Contains(err.Error(), "unknown migration") {
		t.Fatalf("recover unknown name error = %v", err)
	}
	sqlitePath := t.TempDir() + "/recover-only-mysql.db"
	sqliteHandle, _, err := OpenDatabaseWithEngine("file:" + sqlitePath)
	if err != nil {
		t.Fatalf("open sqlite handle for wrong-engine recovery check: %v", err)
	}
	defer func() { _ = sqliteHandle.Close() }()
	if err := RecoverInterruptedMySQLMigration(context.Background(), sqliteHandle, only.Name); err == nil || !strings.Contains(err.Error(), "only MySQL is supported") {
		t.Fatalf("recover with SQLite handle error = %v", err)
	}

	// Live state that does not match the ledger must be rejected.
	round2Exec(t, handle, "CREATE TABLE `EmailCode` (`id` INT PRIMARY KEY)")
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "live state does not match ledger") || !strings.Contains(err.Error(), "EmailCode") {
		t.Fatalf("recover with extra EmailCode error = %v", err)
	}
	round2Exec(t, handle, "DROP TABLE `EmailCode`")
	round2Exec(t, handle, "DROP TABLE `Channel`")
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "live state does not match ledger") || !strings.Contains(err.Error(), "Channel") {
		t.Fatalf("recover with missing Channel error = %v", err)
	}
	if _, err := handle.ExecContext(context.Background(), statements[2]); err != nil {
		t.Fatalf("restore Channel table using embedded statement: %v", err)
	}
	// Ledger/log disagreement must also be rejected.
	round2Exec(t, handle, "UPDATE `_nectarpush_migrations` SET `applied_steps_count` = ? WHERE `id` = ?", 4, row.ID)
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "ledger/log disagree") {
		t.Fatalf("recover with applied_steps_count/log disagreement error = %v", err)
	}
	round2Exec(t, handle, "UPDATE `_nectarpush_migrations` SET `applied_steps_count` = ? WHERE `id` = ?", appliedBefore, row.ID)

	// Every rejected recovery attempt left the unfinished row untouched.
	rejectedRows := round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(rejectedRows) != 1 || rejectedRows[0].RolledBackAt.Valid || rejectedRows[0].FinishedAt.Valid ||
		rejectedRows[0].AppliedStepsCount != appliedBefore || rejectedRows[0].Logs.String != originalLogs {
		t.Fatalf("ledger mutated by rejected recovery attempts: %+v", rejectedRows)
	}

	// Verified recovery marks the attempt rolled back with an audit log and
	// never executes DDL or removes existing data.
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err != nil {
		t.Fatalf("RecoverInterruptedMigration: %v", err)
	}
	recoveredRows := round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(recoveredRows) != 1 {
		t.Fatalf("ledger rows after recovery = %d, want 1", len(recoveredRows))
	}
	recovered := recoveredRows[0]
	if recovered.FinishedAt.Valid || !recovered.RolledBackAt.Valid || recovered.RolledBackAt.Int64 <= 0 ||
		recovered.AppliedStepsCount != appliedBefore || recovered.Checksum != only.Checksum {
		t.Fatalf("recovered ledger row = %+v", recovered)
	}
	if !strings.HasPrefix(recovered.Logs.String, originalLogs+"\n") {
		t.Fatalf("recovery did not preserve original partial log: %q", recovered.Logs.String)
	}
	auditLogs := round2ParseRemoteLogLines(t, recovered.Logs.String)
	if len(auditLogs) != 2 {
		t.Fatalf("recovered logs lines = %d, want 2: %q", len(auditLogs), recovered.Logs.String)
	}
	audit := auditLogs[1]
	if audit.State != "recovered_rolled_back" || audit.Engine != "mysql" ||
		int64(audit.AppliedSteps) != appliedBefore || audit.TotalSteps != len(statements) ||
		audit.ErrorCategory != "manual recovery verified" ||
		!strings.Contains(audit.Error, "verified 3/8 applied DDL objects exist exactly as recorded") {
		t.Fatalf("recovery audit log = %+v", audit)
	}
	for index, table := range objects {
		if exists, want := round2TableExists(t, handle, EngineMySQL, table), int64(index) < appliedBefore; exists != want {
			t.Fatalf("after recovery table %q exists=%t, want %t", table, exists, want)
		}
	}
	if got := round2CountSeedUsers(t, handle, EngineMySQL, markerUser); got != 1 {
		t.Fatalf("marker rows after recovery = %d, want 1", got)
	}

	// Recovered attempt is no longer interrupted: check reports pending.
	pendingStatus, err := InspectMigrations(context.Background(), handle)
	if err != nil {
		t.Fatalf("InspectMigrations after recovery: %v", err)
	}
	if pendingStatus.Applied != 0 || pendingStatus.Pending != 1 || len(pendingStatus.Interrupted) != 0 || len(pendingStatus.Unknown) != 0 {
		t.Fatalf("status after recovery = %+v", pendingStatus)
	}
	if got := pendingStatus.String(); got != "applied 0, pending 1" {
		t.Fatalf("status string after recovery = %q", got)
	}
	// Repeated recovery must fail and must not append another audit entry.
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "already rolled back") {
		t.Fatalf("repeated recovery error = %v", err)
	}
	if againRows := round2LoadLedgerRows(t, handle, EngineMySQL); len(againRows) != 1 || againRows[0].Logs.String != recovered.Logs.String {
		t.Fatalf("repeated recovery mutated ledger: %+v", againRows)
	}

	// Retry after recovery completes all DDL, preserves data and keeps audit.
	retryStatus, err := ApplyMigrations(context.Background(), handle)
	if err != nil {
		t.Fatalf("ApplyMigrations after recovery: %v", err)
	}
	if retryStatus.Applied != 1 || retryStatus.Pending != 0 {
		t.Fatalf("retry status after recovery = %+v", retryStatus)
	}
	for _, table := range objects {
		if !round2TableExists(t, handle, EngineMySQL, table) {
			t.Fatalf("table %q missing after retry", table)
		}
	}
	if got := round2CountSeedUsers(t, handle, EngineMySQL, markerUser); got != 1 {
		t.Fatalf("marker rows after retry = %d, want 1", got)
	}
	afterRetry := round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(afterRetry) != 2 {
		t.Fatalf("ledger rows after retry = %d, want 2", len(afterRetry))
	}
	var auditRow, finishedRow *round2LedgerRow
	for i := range afterRetry {
		row := &afterRetry[i]
		switch {
		case row.ID == recovered.ID:
			auditRow = row
		case row.FinishedAt.Valid && !row.RolledBackAt.Valid:
			finishedRow = row
		default:
			t.Fatalf("unexpected ledger row after retry: %+v", *row)
		}
	}
	if auditRow == nil || finishedRow == nil {
		t.Fatalf("audit row=%v finished row=%v", auditRow, finishedRow)
	}
	if auditRow.AppliedStepsCount != appliedBefore || !auditRow.RolledBackAt.Valid || auditRow.Logs.String != recovered.Logs.String {
		t.Fatalf("audit row changed after retry: %+v", *auditRow)
	}
	if finishedRow.Checksum != only.Checksum || finishedRow.MigrationName != only.Name {
		t.Fatalf("finished retry row = %+v", *finishedRow)
	}
	// Recovery after a successful retry must refuse.
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "already applied") {
		t.Fatalf("recovery after successful retry error = %v", err)
	}
	// Idempotent final apply.
	finalAgain, err := ApplyMigrations(context.Background(), handle)
	if err != nil || finalAgain.Applied != 1 || finalAgain.Pending != 0 || len(round2LoadLedgerRows(t, handle, EngineMySQL)) != 2 {
		t.Fatalf("final idempotent apply: status=%+v err=%v rows=%d", finalAgain, err, len(round2LoadLedgerRows(t, handle, EngineMySQL)))
	}
}

// TestRound2RemotePostgresFailureRollsBackAndRetries forces a failure at
// statement 4 of the PostgreSQL migration. The transaction must roll back all
// earlier DDL and record the attempt as rolled back (not partially applied),
// after which a normal retry applies the whole migration.
func TestRound2RemotePostgresFailureRollsBackAndRetries(t *testing.T) {
	baseURL := strings.TrimSpace(os.Getenv("NP_INTEGRATION_POSTGRES_URL"))
	if baseURL == "" {
		if os.Getenv("NP_REQUIRE_DB_INTEGRATION") == "1" {
			t.Fatalf("NP_INTEGRATION_POSTGRES_URL is not set while NP_REQUIRE_DB_INTEGRATION=1")
		}
		t.Skipf("NP_INTEGRATION_POSTGRES_URL not set; skipping real PostgreSQL rollback integration")
	}
	_, handle := round2FreshRemote(t, EnginePostgres, baseURL)
	migrations, err := LoadMigrationsFor(EnginePostgres)
	if err != nil {
		t.Fatalf("LoadMigrationsFor(postgres): %v", err)
	}
	only := migrations[0]
	statements := splitSQLStatements(only.SQL)
	relations := round2PostgresExpectedRelations(t, migrations)
	const failStep = 4

	failCtx, cancelFail := context.WithCancel(context.Background())
	defer cancelFail()
	var once sync.Once
	previousHook := migrationTestHook
	migrationTestHook = func(stage, hookEngine, hookMigration string, step, total int) {
		if stage == "remote_statement_before" && hookEngine == string(EnginePostgres) &&
			hookMigration == only.Name && step == failStep {
			once.Do(cancelFail)
		}
	}
	_, applyErr := ApplyMigrations(failCtx, handle)
	migrationTestHook = previousHook
	if applyErr == nil {
		t.Fatalf("ApplyMigrations unexpectedly succeeded when context was canceled at statement %d", failStep)
	}
	round2RequireContains(t, "PostgreSQL failure error", applyErr.Error(),
		"failed and was rolled back",
		"category: canceled or timed out",
		fmt.Sprintf("statement %d/%d", failStep, len(statements)),
	)
	round2RequireNotContains(t, "PostgreSQL failure error", applyErr.Error(), "partially applied")
	t.Logf("PostgreSQL cancellation failure error: %v", applyErr)

	for _, relation := range relations {
		if round2TableExists(t, handle, EnginePostgres, relation) {
			t.Fatalf("PostgreSQL relation %q survived rolled-back transaction", relation)
		}
	}
	rows := round2LoadLedgerRows(t, handle, EnginePostgres)
	if len(rows) != 1 {
		t.Fatalf("ledger rows after PostgreSQL failure = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.FinishedAt.Valid || !row.RolledBackAt.Valid || row.RolledBackAt.Int64 <= 0 ||
		row.AppliedStepsCount != 0 || row.Checksum != only.Checksum || row.MigrationName != only.Name || !row.Logs.Valid {
		t.Fatalf("PostgreSQL rolled-back ledger row = %+v", row)
	}
	failLog := round2ParseRemoteLog(t, row.Logs.String)
	if failLog.State != "rolled_back" || failLog.Engine != "postgres" ||
		failLog.AppliedSteps != 0 || failLog.TotalSteps != len(statements) ||
		failLog.ErrorCategory != "canceled or timed out" ||
		!strings.Contains(failLog.Error, fmt.Sprintf("statement %d/%d", failStep, len(statements))) {
		t.Fatalf("PostgreSQL failure log = %+v", failLog)
	}

	// Rolled-back attempt leaves check clean and pending; recovery rejects it.
	status, err := InspectMigrations(context.Background(), handle)
	if err != nil {
		t.Fatalf("InspectMigrations after PostgreSQL rollback: %v", err)
	}
	if status.Applied != 0 || status.Pending != 1 || len(status.Interrupted) != 0 || len(status.Unknown) != 0 {
		t.Fatalf("status after PostgreSQL rollback = %+v", status)
	}
	if got := status.String(); got != "applied 0, pending 1" {
		t.Fatalf("status string after PostgreSQL rollback = %q", got)
	}
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "already rolled back") {
		t.Fatalf("recovery on rolled_back PostgreSQL row error = %v", err)
	}

	retryStatus, err := ApplyMigrations(context.Background(), handle)
	if err != nil {
		t.Fatalf("retry ApplyMigrations after PostgreSQL rollback: %v", err)
	}
	if retryStatus.Applied != 1 || retryStatus.Pending != 0 {
		t.Fatalf("retry status = %+v", retryStatus)
	}
	for _, relation := range relations {
		if !round2TableExists(t, handle, EnginePostgres, relation) {
			t.Fatalf("PostgreSQL relation %q missing after retry", relation)
		}
	}
	finalRows := round2LoadLedgerRows(t, handle, EnginePostgres)
	if len(finalRows) != 2 {
		t.Fatalf("ledger rows after retry = %d, want 2", len(finalRows))
	}
	var audit, finished int
	for _, item := range finalRows {
		switch {
		case item.ID == row.ID:
			audit++
			if !item.RolledBackAt.Valid || item.FinishedAt.Valid || item.Logs.String != row.Logs.String {
				t.Fatalf("rolled-back audit row changed after retry: %+v", item)
			}
		case item.FinishedAt.Valid && !item.RolledBackAt.Valid:
			finished++
		default:
			t.Fatalf("unexpected ledger row after retry: %+v", item)
		}
	}
	if audit != 1 || finished != 1 {
		t.Fatalf("audit rows=%d finished rows=%d, want 1/1", audit, finished)
	}
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "already applied") {
		t.Fatalf("recovery after successful PostgreSQL retry error = %v", err)
	}
	again, err := ApplyMigrations(context.Background(), handle)
	if err != nil || again.Applied != 1 || again.Pending != 0 || len(round2LoadLedgerRows(t, handle, EnginePostgres)) != 2 {
		t.Fatalf("idempotent apply after retry: status=%+v err=%v", again, err)
	}
}

// TestRound2RemoteMySQLServerErrorClassification forces a genuine MySQL
// server error mid-migration: while the migration is paused after statement 3,
// an external administrator renames the parent table User, so statement 4
// (CREATE TABLE Message with a foreign key to User) fails with MySQL error 1824
// ("Failed to open the referenced table 'User'"). The externally renamed table
// is restored immediately afterwards; the ledger must still truthfully record
// partial DDL (3/8 statements committed, partial_ddl_applied) and classify the
// server error as a missing object, refuse --check/--apply until explicit
// recovery verifies the three committed objects, then retry to completion.
func TestRound2RemoteMySQLServerErrorClassification(t *testing.T) {
	baseURL := round2IntegrationURL(t, "NP_INTEGRATION_MYSQL_URL")
	fresh, handle := round2FreshRemote(t, EngineMySQL, baseURL)
	if fresh.Admin == nil {
		t.Fatalf("fresh MySQL database is missing the admin handle")
	}
	admin := fresh.Admin
	migrations, err := LoadMigrationsFor(EngineMySQL)
	if err != nil || len(migrations) == 0 {
		t.Fatalf("LoadMigrationsFor(mysql): %v", err)
	}
	only := migrations[0]
	statements := splitSQLStatements(only.SQL)
	const pauseStep = 4
	const appliedBefore = int64(pauseStep - 1)
	hidden := "User_r2_hidden_" + round2RandomSuffix()
	renameSQL := fmt.Sprintf("RENAME TABLE `%s`.`User` TO `%s`.`%s`", fresh.Name, fresh.Name, hidden)
	restoreSQL := fmt.Sprintf("RENAME TABLE `%s`.`%s` TO `%s`.`User`", fresh.Name, hidden, fresh.Name)

	oldHook := migrationTestHook
	defer func() { migrationTestHook = oldHook }()
	var once sync.Once
	var renameErr error
	renamed := false
	restoreUser := func() {
		if !renamed {
			return
		}
		restoreCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(restoreCtx, restoreSQL); err != nil {
			t.Fatalf("restore renamed User table: %v", err)
		}
		renamed = false
	}
	defer restoreUser()
	migrationTestHook = func(stage, hookEngine, hookMigration string, step, total int) {
		if stage != "remote_statement_before" || hookEngine != string(EngineMySQL) || hookMigration != only.Name || step != pauseStep {
			return
		}
		once.Do(func() {
			_, renameErr = admin.ExecContext(context.Background(), renameSQL)
			if renameErr == nil {
				renamed = true
			}
		})
	}
	_, applyErr := ApplyMigrations(context.Background(), handle)
	migrationTestHook = oldHook
	if renameErr != nil {
		t.Fatalf("rename User in hook: %v", renameErr)
	}
	restoreUser()
	if applyErr == nil {
		t.Fatalf("ApplyMigrations succeeded although statement %d/%d had a missing FK parent", pauseStep, len(statements))
	}
	errText := applyErr.Error()
	t.Logf("real MySQL server failure error: %s", errText)
	round2RequireContains(t, "server error", errText,
		"partially applied", fmt.Sprintf("%d/%d statements committed", appliedBefore, len(statements)),
		"MySQL DDL auto-commits", "category: missing object", "statement 4/8",
		"Failed to open the referenced table 'User'")
	round2RequireNotContains(t, "server error", errText, "was rolled back")
	for index, table := range round2CoreTables {
		if exists, want := round2TableExists(t, handle, EngineMySQL, table), int64(index) < appliedBefore; exists != want {
			t.Fatalf("after MySQL server failure table %q exists=%t, want %t", table, exists, want)
		}
	}
	rows := round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(rows) != 1 {
		t.Fatalf("ledger rows after MySQL server failure = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.FinishedAt.Valid || row.RolledBackAt.Valid || row.AppliedStepsCount != appliedBefore || !row.Logs.Valid {
		t.Fatalf("ledger row after MySQL server failure = %+v", row)
	}
	failureLog := round2ParseRemoteLog(t, row.Logs.String)
	if failureLog.State != "partial_ddl_applied" || failureLog.Engine != "mysql" ||
		int64(failureLog.AppliedSteps) != appliedBefore || failureLog.TotalSteps != len(statements) ||
		failureLog.ErrorCategory != "missing object" ||
		!strings.Contains(failureLog.Error, "Failed to open the referenced table 'User'") {
		t.Fatalf("MySQL server failure log = %+v", failureLog)
	}
	status, inspectErr := InspectMigrations(context.Background(), handle)
	if inspectErr == nil || !strings.Contains(inspectErr.Error(), "unfinished migration") {
		t.Fatalf("InspectMigrations after MySQL server failure = %v", inspectErr)
	}
	if status.String() != "applied 0, pending 1, interrupted 1" || len(status.Interrupted) != 1 || status.Interrupted[0] != only.Name {
		t.Fatalf("status after MySQL server failure = %+v", status)
	}
	if _, err := ApplyMigrations(context.Background(), handle); err == nil {
		t.Fatalf("ApplyMigrations accepted unfinished MySQL server-failure state")
	}
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err != nil {
		t.Fatalf("recover MySQL server-failure migration: %v", err)
	}
	recoveredRows := round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(recoveredRows) != 1 || recoveredRows[0].RolledBackAt.Int64 <= 0 || recoveredRows[0].AppliedStepsCount != appliedBefore {
		t.Fatalf("recovered MySQL server-failure row = %+v", recoveredRows)
	}
	auditLines := round2ParseRemoteLogLines(t, recoveredRows[0].Logs.String)
	if len(auditLines) != 2 || auditLines[1].State != "recovered_rolled_back" {
		t.Fatalf("MySQL server-failure recovery logs = %q", recoveredRows[0].Logs.String)
	}
	retryStatus, err := ApplyMigrations(context.Background(), handle)
	if err != nil || retryStatus.Applied != 1 || retryStatus.Pending != 0 {
		t.Fatalf("retry after MySQL server failure = %+v, err=%v", retryStatus, err)
	}
	for _, table := range round2CoreTables {
		if !round2TableExists(t, handle, EngineMySQL, table) {
			t.Fatalf("table %q missing after MySQL server failure retry", table)
		}
	}
	if got := len(round2LoadLedgerRows(t, handle, EngineMySQL)); got != 2 {
		t.Fatalf("ledger rows after MySQL server failure retry = %d, want 2", got)
	}
	if err := RecoverInterruptedMySQLMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "already applied") {
		t.Fatalf("recovery after successful MySQL server-failure retry error = %v", err)
	}
}
