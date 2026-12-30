package db

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func round2WaitFor(t *testing.T, timeout time.Duration, description string, condition func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	deadline := start.Add(timeout)
	for {
		if condition() {
			return time.Since(start)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, description)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestRound2RemotePostgresKillRecovery kills a real child process with SIGKILL
// while it is paused just before statement 4 inside the PostgreSQL migration
// transaction. The server must roll back statements 1..3, leaving an
// unfinished ledger row; --check/--apply must refuse until explicit recovery
// verifies the absent relations and marks the attempt rolled back; a retry
// then applies the complete migration.
func TestRound2RemotePostgresKillRecovery(t *testing.T) {
	baseURL := strings.TrimSpace(os.Getenv("NP_INTEGRATION_POSTGRES_URL"))
	if baseURL == "" {
		if os.Getenv("NP_REQUIRE_DB_INTEGRATION") == "1" {
			t.Fatalf("NP_INTEGRATION_POSTGRES_URL is not set while NP_REQUIRE_DB_INTEGRATION=1")
		}
		t.Skipf("NP_INTEGRATION_POSTGRES_URL not set; skipping real PostgreSQL interruption integration")
	}
	fresh, handle := round2FreshRemote(t, EnginePostgres, baseURL)
	migrations, err := LoadMigrationsFor(EnginePostgres)
	if err != nil {
		t.Fatalf("LoadMigrationsFor(postgres): %v", err)
	}
	only := migrations[0]
	statements := splitSQLStatements(only.SQL)
	relations := round2PostgresExpectedRelations(t, migrations)
	const pauseStep = 4

	outcome := round2SpawnKillAtPause(t, round2KillPause{
		URL:       fresh.URL,
		Stage:     "remote_statement_before",
		Migration: only.Name,
		Step:      pauseStep,
	}, 90*time.Second)
	t.Logf("real SIGKILL interruption: %s", outcome.String())
	if outcome.Pause.Engine != "postgres" || outcome.Pause.Migration != only.Name || outcome.Pause.Step != pauseStep || outcome.Pause.Total != len(statements) {
		t.Fatalf("unexpected pause payload: %+v", outcome.Pause)
	}

	// The killed client's backend rolls back its open transaction when the
	// server processes the closed socket. Wait for that observable state.
	waited := round2WaitFor(t, 15*time.Second, "PostgreSQL rollback after SIGKILL", func() bool {
		for _, relation := range relations {
			if round2TableExists(t, handle, EnginePostgres, relation) {
				return false
			}
		}
		// Confirm the ledger row is visible too.
		var count int
		if err := handle.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM "_nectarpush_migrations" WHERE engine = $1 AND migration_name = $2`,
			string(EnginePostgres), only.Name).Scan(&count); err != nil {
			return false
		}
		return count == 1
	})
	t.Logf("server rolled back killed PostgreSQL transaction after %s", waited.Round(time.Millisecond))

	status, err := InspectMigrations(context.Background(), handle)
	if err == nil {
		t.Fatalf("InspectMigrations accepted killed PostgreSQL migration")
	}
	round2RequireContains(t, "PostgreSQL kill inspect error", err.Error(), "unfinished migration", only.Name)
	if status.Applied != 0 || status.Pending != 1 || len(status.Interrupted) != 1 || status.Interrupted[0] != only.Name || len(status.Unknown) != 0 {
		t.Fatalf("PostgreSQL kill status = %+v", status)
	}
	if got := status.String(); got != "applied 0, pending 1, interrupted 1" {
		t.Fatalf("PostgreSQL kill status string = %q", got)
	}

	rows := round2LoadLedgerRows(t, handle, EnginePostgres)
	if len(rows) != 1 {
		t.Fatalf("ledger rows after PostgreSQL kill = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.FinishedAt.Valid || row.RolledBackAt.Valid || row.AppliedStepsCount != 0 ||
		row.Checksum != only.Checksum || row.MigrationName != only.Name {
		t.Fatalf("unfinished PostgreSQL ledger row after kill = %+v", row)
	}
	if row.Logs.Valid && strings.TrimSpace(row.Logs.String) != "" {
		t.Fatalf("PostgreSQL crash row unexpectedly has logs: %q", row.Logs.String)
	}

	// --apply must refuse and not create tables or start another attempt.
	_, applyErr := ApplyMigrations(context.Background(), handle)
	if applyErr == nil {
		t.Fatalf("ApplyMigrations accepted killed PostgreSQL migration")
	}
	round2RequireContains(t, "PostgreSQL kill apply error", applyErr.Error(), "unfinished migration", only.Name)
	if got := len(round2LoadLedgerRows(t, handle, EnginePostgres)); got != 1 {
		t.Fatalf("ledger rows after rejected PostgreSQL apply = %d, want 1", got)
	}
	for _, relation := range relations {
		if round2TableExists(t, handle, EnginePostgres, relation) {
			t.Fatalf("relation %q appeared after rejected PostgreSQL apply", relation)
		}
	}

	// Explicit recovery verifies the absent relations and records the
	// rolled_back state + audit log without executing DDL.
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err != nil {
		t.Fatalf("recover killed PostgreSQL migration: %v", err)
	}
	recoveredRows := round2LoadLedgerRows(t, handle, EnginePostgres)
	if len(recoveredRows) != 1 {
		t.Fatalf("ledger rows after PostgreSQL recovery = %d, want 1", len(recoveredRows))
	}
	recovered := recoveredRows[0]
	if recovered.ID != row.ID || recovered.FinishedAt.Valid || !recovered.RolledBackAt.Valid || recovered.RolledBackAt.Int64 <= 0 ||
		recovered.AppliedStepsCount != 0 || !recovered.Logs.Valid {
		t.Fatalf("recovered PostgreSQL ledger row = %+v", recovered)
	}
	auditLogs := round2ParseRemoteLogLines(t, recovered.Logs.String)
	if len(auditLogs) != 1 {
		t.Fatalf("PostgreSQL recovery audit lines = %d, want 1: %q", len(auditLogs), recovered.Logs.String)
	}
	audit := auditLogs[0]
	if audit.State != "recovered_rolled_back" || audit.Engine != "postgres" ||
		audit.AppliedSteps != 0 || audit.TotalSteps != len(statements) ||
		audit.ErrorCategory != "manual recovery verified" ||
		!strings.Contains(audit.Error, fmt.Sprintf("all %d created relation(s) absent", len(relations))) {
		t.Fatalf("PostgreSQL recovery audit log = %+v", audit)
	}
	for _, relation := range relations {
		if round2TableExists(t, handle, EnginePostgres, relation) {
			t.Fatalf("relation %q created by recovery (recovery must not run DDL)", relation)
		}
	}
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "already rolled back") {
		t.Fatalf("repeated PostgreSQL recovery error = %v", err)
	}
	pendingStatus, err := InspectMigrations(context.Background(), handle)
	if err != nil || pendingStatus.Applied != 0 || pendingStatus.Pending != 1 || len(pendingStatus.Interrupted) != 0 {
		t.Fatalf("PostgreSQL status after recovery = %+v, err=%v", pendingStatus, err)
	}

	// Retry applies the complete migration and keeps the audit row.
	retryStatus, err := ApplyMigrations(context.Background(), handle)
	if err != nil {
		t.Fatalf("retry PostgreSQL migration after recovery: %v", err)
	}
	if retryStatus.Applied != 1 || retryStatus.Pending != 0 {
		t.Fatalf("PostgreSQL retry status = %+v", retryStatus)
	}
	for _, relation := range relations {
		if !round2TableExists(t, handle, EnginePostgres, relation) {
			t.Fatalf("relation %q missing after PostgreSQL retry", relation)
		}
	}
	afterRetry := round2LoadLedgerRows(t, handle, EnginePostgres)
	if len(afterRetry) != 2 {
		t.Fatalf("ledger rows after PostgreSQL retry = %d, want 2", len(afterRetry))
	}
	var auditRow, finishedRow *round2LedgerRow
	for i := range afterRetry {
		item := &afterRetry[i]
		switch {
		case item.ID == recovered.ID:
			auditRow = item
		case item.FinishedAt.Valid && !item.RolledBackAt.Valid:
			finishedRow = item
		default:
			t.Fatalf("unexpected PostgreSQL ledger row after retry: %+v", *item)
		}
	}
	if auditRow == nil || finishedRow == nil {
		t.Fatalf("audit row=%v finished row=%v", auditRow, finishedRow)
	}
	if !auditRow.RolledBackAt.Valid || auditRow.FinishedAt.Valid || auditRow.Logs.String != recovered.Logs.String {
		t.Fatalf("PostgreSQL audit row mutated after retry: %+v", *auditRow)
	}
	if finishedRow.Checksum != only.Checksum || finishedRow.MigrationName != only.Name {
		t.Fatalf("PostgreSQL finished retry row = %+v", *finishedRow)
	}
	if err := RecoverInterruptedMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "already applied") {
		t.Fatalf("PostgreSQL recovery after successful retry error = %v", err)
	}
	finalStatus, err := ApplyMigrations(context.Background(), handle)
	if err != nil || finalStatus.Applied != 1 || finalStatus.Pending != 0 || len(round2LoadLedgerRows(t, handle, EnginePostgres)) != 2 {
		t.Fatalf("PostgreSQL final idempotent apply: status=%+v err=%v", finalStatus, err)
	}
}

// TestRound2RemoteMySQLKillRecovery kills a real child process with SIGKILL
// just after MySQL statement 3 (and after its progress commit), verifying that
// the auto-committed tables and ledger progress agree, both --check/--apply
// refuse, the exported RecoverInterruptedMySQLMigration verifies the live
// schema and marks the attempt rolled back with audit, and the retry completes.
func TestRound2RemoteMySQLKillRecovery(t *testing.T) {
	baseURL := strings.TrimSpace(os.Getenv("NP_INTEGRATION_MYSQL_URL"))
	if baseURL == "" {
		if os.Getenv("NP_REQUIRE_DB_INTEGRATION") == "1" {
			t.Fatalf("NP_INTEGRATION_MYSQL_URL is not set while NP_REQUIRE_DB_INTEGRATION=1")
		}
		t.Skipf("NP_INTEGRATION_MYSQL_URL not set; skipping real MySQL interruption integration")
	}
	fresh, handle := round2FreshRemote(t, EngineMySQL, baseURL)
	migrations, err := LoadMigrationsFor(EngineMySQL)
	if err != nil {
		t.Fatalf("LoadMigrationsFor(mysql): %v", err)
	}
	only := migrations[0]
	statements := splitSQLStatements(only.SQL)
	objects := round2CoreTables
	const pauseStep = 3
	const appliedBefore = int64(pauseStep)

	outcome := round2SpawnKillAtPause(t, round2KillPause{
		URL:       fresh.URL,
		Stage:     "remote_statement_after",
		Migration: only.Name,
		Step:      pauseStep,
	}, 90*time.Second)
	t.Logf("real SIGKILL interruption: %s", outcome.String())
	if outcome.Pause.Engine != "mysql" || outcome.Pause.Migration != only.Name || outcome.Pause.Step != pauseStep || outcome.Pause.Total != len(statements) {
		t.Fatalf("unexpected pause payload: %+v", outcome.Pause)
	}

	// Committed DDL from statements 1..3 must exist, later objects must not.
	for index, table := range objects {
		exists, want := round2TableExists(t, handle, EngineMySQL, table), int64(index) < appliedBefore
		if exists != want {
			t.Fatalf("after MySQL SIGKILL table %q exists=%t, want %t", table, exists, want)
		}
	}
	rows := round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(rows) != 1 {
		t.Fatalf("ledger rows after MySQL SIGKILL = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.FinishedAt.Valid || row.RolledBackAt.Valid || row.AppliedStepsCount != appliedBefore ||
		row.Checksum != only.Checksum || row.MigrationName != only.Name || !row.Logs.Valid {
		t.Fatalf("unfinished MySQL ledger row after SIGKILL = %+v", row)
	}
	originalLogs := row.Logs.String
	progressLog := round2ParseRemoteLog(t, originalLogs)
	if progressLog.State != "in_progress" || progressLog.Engine != "mysql" ||
		int64(progressLog.AppliedSteps) != appliedBefore || progressLog.TotalSteps != len(statements) {
		t.Fatalf("MySQL SIGKILL progress log = %+v", progressLog)
	}

	status, err := InspectMigrations(context.Background(), handle)
	if err == nil {
		t.Fatalf("InspectMigrations accepted killed MySQL migration")
	}
	round2RequireContains(t, "MySQL kill inspect error", err.Error(), "unfinished migration", only.Name)
	if status.Applied != 0 || status.Pending != 1 || len(status.Interrupted) != 1 || status.Interrupted[0] != only.Name || len(status.Unknown) != 0 {
		t.Fatalf("MySQL kill status = %+v", status)
	}
	if got := status.String(); got != "applied 0, pending 1, interrupted 1" {
		t.Fatalf("MySQL kill status string = %q", got)
	}
	_, applyErr := ApplyMigrations(context.Background(), handle)
	if applyErr == nil {
		t.Fatalf("ApplyMigrations accepted killed MySQL migration")
	}
	round2RequireContains(t, "MySQL kill apply error", applyErr.Error(), "unfinished migration", only.Name)
	unchanged := round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(unchanged) != 1 || unchanged[0].AppliedStepsCount != appliedBefore || unchanged[0].RolledBackAt.Valid || unchanged[0].Logs.String != originalLogs {
		t.Fatalf("rejected MySQL apply mutated ledger: %+v", unchanged)
	}
	for index, table := range objects {
		if exists, want := round2TableExists(t, handle, EngineMySQL, table), int64(index) < appliedBefore; exists != want {
			t.Fatalf("rejected MySQL apply changed table %q existence to %t, want %t", table, exists, want)
		}
	}

	// Seed data in a committed partial table; it must survive recovery/retry.
	const markerUser = "mysql_kill_marker"
	round2SeedUser(t, handle, EngineMySQL, markerUser)
	if got := round2CountSeedUsers(t, handle, EngineMySQL, markerUser); got != 1 {
		t.Fatalf("marker rows after MySQL SIGKILL = %d, want 1", got)
	}

	// Exported recovery entry (what `np migrate --recover <name>` calls).
	if err := RecoverInterruptedMySQLMigration(context.Background(), handle, only.Name); err != nil {
		t.Fatalf("RecoverInterruptedMySQLMigration: %v", err)
	}
	recoveredRows := round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(recoveredRows) != 1 {
		t.Fatalf("ledger rows after MySQL recovery = %d, want 1", len(recoveredRows))
	}
	recovered := recoveredRows[0]
	if recovered.ID != row.ID || recovered.FinishedAt.Valid || !recovered.RolledBackAt.Valid || recovered.RolledBackAt.Int64 <= 0 ||
		recovered.AppliedStepsCount != appliedBefore || recovered.Checksum != only.Checksum {
		t.Fatalf("recovered MySQL ledger row = %+v", recovered)
	}
	if !strings.HasPrefix(recovered.Logs.String, originalLogs+"\n") {
		t.Fatalf("MySQL recovery did not preserve progress log: %q", recovered.Logs.String)
	}
	auditLogs := round2ParseRemoteLogLines(t, recovered.Logs.String)
	if len(auditLogs) != 2 {
		t.Fatalf("MySQL recovery log lines = %d, want 2: %q", len(auditLogs), recovered.Logs.String)
	}
	audit := auditLogs[1]
	if audit.State != "recovered_rolled_back" || audit.Engine != "mysql" ||
		int64(audit.AppliedSteps) != appliedBefore || audit.TotalSteps != len(statements) ||
		audit.ErrorCategory != "manual recovery verified" ||
		!strings.Contains(audit.Error, fmt.Sprintf("verified %d/%d applied DDL objects exist exactly as recorded", appliedBefore, len(statements))) {
		t.Fatalf("MySQL recovery audit log = %+v", audit)
	}
	for index, table := range objects {
		if exists, want := round2TableExists(t, handle, EngineMySQL, table), int64(index) < appliedBefore; exists != want {
			t.Fatalf("after MySQL recovery table %q exists=%t, want %t", table, exists, want)
		}
	}
	if got := round2CountSeedUsers(t, handle, EngineMySQL, markerUser); got != 1 {
		t.Fatalf("marker rows after MySQL recovery = %d, want 1", got)
	}
	if err := RecoverInterruptedMySQLMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "already rolled back") {
		t.Fatalf("repeated MySQL recovery error = %v", err)
	}
	pendingStatus, err := InspectMigrations(context.Background(), handle)
	if err != nil || pendingStatus.Applied != 0 || pendingStatus.Pending != 1 || len(pendingStatus.Interrupted) != 0 {
		t.Fatalf("MySQL status after recovery = %+v, err=%v", pendingStatus, err)
	}

	retryStatus, err := ApplyMigrations(context.Background(), handle)
	if err != nil {
		t.Fatalf("retry MySQL migration after recovery: %v", err)
	}
	if retryStatus.Applied != 1 || retryStatus.Pending != 0 {
		t.Fatalf("MySQL retry status = %+v", retryStatus)
	}
	for _, table := range objects {
		if !round2TableExists(t, handle, EngineMySQL, table) {
			t.Fatalf("table %q missing after MySQL retry", table)
		}
	}
	if got := round2CountSeedUsers(t, handle, EngineMySQL, markerUser); got != 1 {
		t.Fatalf("marker rows after MySQL retry = %d, want 1", got)
	}
	afterRetry := round2LoadLedgerRows(t, handle, EngineMySQL)
	if len(afterRetry) != 2 {
		t.Fatalf("ledger rows after MySQL retry = %d, want 2", len(afterRetry))
	}
	var auditRow, finishedRow *round2LedgerRow
	for i := range afterRetry {
		item := &afterRetry[i]
		switch {
		case item.ID == recovered.ID:
			auditRow = item
		case item.FinishedAt.Valid && !item.RolledBackAt.Valid:
			finishedRow = item
		default:
			t.Fatalf("unexpected MySQL ledger row after retry: %+v", *item)
		}
	}
	if auditRow == nil || finishedRow == nil {
		t.Fatalf("audit row=%v finished row=%v", auditRow, finishedRow)
	}
	if auditRow.AppliedStepsCount != appliedBefore || !auditRow.RolledBackAt.Valid || auditRow.Logs.String != recovered.Logs.String {
		t.Fatalf("MySQL audit row mutated after retry: %+v", *auditRow)
	}
	if finishedRow.Checksum != only.Checksum || finishedRow.MigrationName != only.Name {
		t.Fatalf("MySQL finished retry row = %+v", *finishedRow)
	}
	if err := RecoverInterruptedMySQLMigration(context.Background(), handle, only.Name); err == nil ||
		!strings.Contains(err.Error(), "already applied") {
		t.Fatalf("MySQL recovery after successful retry error = %v", err)
	}
	finalStatus, err := ApplyMigrations(context.Background(), handle)
	if err != nil || finalStatus.Applied != 1 || finalStatus.Pending != 0 || len(round2LoadLedgerRows(t, handle, EngineMySQL)) != 2 {
		t.Fatalf("MySQL final idempotent apply: status=%+v err=%v", finalStatus, err)
	}
}
