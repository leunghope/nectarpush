package db_test

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// TestRuntimeLeastPrivilege proves the production runtime account boundary
// against real MySQL/PostgreSQL servers:
//
//   - NP_RUNTIME_<ENGINE>_URL points at an admin-migrated database and must let
//     the runtime account connect, read/write business tables, read the
//     migration ledger and run startup migrations as a no-op.
//   - NP_RUNTIME_<ENGINE>_EMPTY_URL points at an empty database where the same
//     low-privilege account must fail migration explicitly and must not be
//     able to create objects.
//   - Direct CREATE/ALTER/DROP (and CREATE DATABASE / CREATE SCHEMA) attempts
//     must be rejected by the server with a permission-denied classification,
//     and the target schema must remain unchanged.
//   - OpenSourceReadOnly on the ready URL must return a usable read-only
//     connection where SELECT succeeds and writes are rejected.
//
// Fixture owner (scripts/test-db-tls.sh --runtime or CI) creates both
// databases, the low-privilege accounts, grants DML on ready, connect/read-only
// access to the empty database (MySQL does not persist database-level USAGE),
// and applies migrations as an admin account before the test runs. Missing variables are a
// visible Skip unless NP_REQUIRE_DB_INTEGRATION=1, in which case they are fatal.
func TestRuntimeLeastPrivilege(t *testing.T) {
	cases := []struct {
		name     string
		engine   db.Engine
		readyEnv string
		emptyEnv string
	}{
		{name: "mysql", engine: db.EngineMySQL, readyEnv: "NP_RUNTIME_MYSQL_URL", emptyEnv: "NP_RUNTIME_MYSQL_EMPTY_URL"},
		{name: "postgres", engine: db.EnginePostgres, readyEnv: "NP_RUNTIME_POSTGRES_URL", emptyEnv: "NP_RUNTIME_POSTGRES_EMPTY_URL"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			readyURL := strings.TrimSpace(os.Getenv(tc.readyEnv))
			emptyURL := strings.TrimSpace(os.Getenv(tc.emptyEnv))
			if readyURL == "" || emptyURL == "" {
				if os.Getenv("NP_REQUIRE_DB_INTEGRATION") == "1" {
					t.Fatalf("NP_REQUIRE_DB_INTEGRATION=1 requires %s and %s", tc.readyEnv, tc.emptyEnv)
				}
				t.Skipf("runtime integration fixtures not configured (visible skip; set %s and %s)", tc.readyEnv, tc.emptyEnv)
			}
			runRuntimeLeastPrivilege(t, tc.engine, readyURL, emptyURL)
		})
	}
}

func runRuntimeLeastPrivilege(t *testing.T, engine db.Engine, readyURL, emptyURL string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	handle, gotEngine, err := db.OpenDatabaseWithEngine(readyURL)
	if err != nil || gotEngine != engine {
		t.Fatalf("open ready runtime database: engine=%q err=%v", gotEngine, runtimeSafe(engine, "open", err))
	}
	defer func() {
		if closeErr := handle.Close(); closeErr != nil {
			t.Errorf("close ready runtime database: %v", closeErr)
		}
	}()
	if err := handle.PingContext(ctx); err != nil {
		t.Fatalf("connect ready runtime database: %v", runtimeSafe(engine, "connect", err))
	}
	verifyDialectEngineIdentity(t, ctx, handle, engine)
	runtimeUser := inspectRuntimePrivileges(t, ctx, handle, engine)
	t.Logf("%s runtime account %q connected to ready database", engine, runtimeUser)

	// The migration ledger is readable and startup migration is a read-only
	// no-op on an already-migrated schema.
	status, err := db.InspectMigrations(ctx, handle)
	if err != nil || status.Pending != 0 {
		t.Fatalf("runtime InspectMigrations status=%+v err=%v", status, runtimeSafe(engine, "migrations", err))
	}
	if _, err := db.ApplyMigrations(ctx, handle); err != nil {
		t.Fatalf("runtime startup migration on ready schema: %v", runtimeSafe(engine, "migrations", err))
	}

	tableBefore := runtimeTableCount(t, ctx, handle, engine)
	columnBefore := runtimeTableColumnCount(t, ctx, handle, engine)

	// DML succeeds for the runtime account, and transaction rollback removes it.
	tx, err := handle.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin runtime DML: %v", runtimeSafe(engine, "dml", err))
	}
	table := "Option"
	keyCol, valueCol := "key", "value"
	q := runtimeQuote(engine)
	placeholder := func(n int) string {
		if engine == db.EnginePostgres {
			return "$" + strconv.Itoa(n)
		}
		return "?"
	}
	insert := "INSERT INTO " + q(table) + " (" + q(keyCol) + ", " + q(valueCol) + ") VALUES (" + placeholder(1) + ", " + placeholder(2) + ")"
	if _, err := tx.ExecContext(ctx, insert, "runtime.limit.probe", "value"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("runtime DML insert: %v", runtimeSafe(engine, "dml", err))
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback runtime DML: %v", runtimeSafe(engine, "dml", err))
	}
	selectSQL := "SELECT " + q(valueCol) + " FROM " + q(table) + " WHERE " + q(keyCol) + " = " + placeholder(1)
	var value string
	if err := handle.QueryRowContext(ctx, selectSQL, "runtime.limit.probe").Scan(&value); err != sql.ErrNoRows {
		t.Fatalf("rolled-back runtime row lookup err=%v value=%q, want sql.ErrNoRows", runtimeSafe(engine, "dml", err), value)
	}

	// Direct DDL must be rejected by the server with a permission classification.
	ddlCases := []struct {
		name      string
		statement string
	}{
		{"create-table", "CREATE TABLE " + q("np_runtime_ddl_probe") + " (" + q("id") + " INT PRIMARY KEY)"},
		{"alter-table", "ALTER TABLE " + q(table) + " ADD COLUMN " + q("np_runtime_probe") + " INT"},
		{"drop-table", "DROP TABLE " + q(table)},
	}
	if engine == db.EngineMySQL {
		ddlCases = append(ddlCases, struct {
			name      string
			statement string
		}{"create-database", "CREATE DATABASE `np_runtime_probe_db`"})
	} else {
		ddlCases = append(ddlCases, struct {
			name      string
			statement string
		}{"create-schema", "CREATE SCHEMA np_runtime_probe_schema"})
	}
	for _, ddl := range ddlCases {
		_, ddlErr := handle.ExecContext(ctx, ddl.statement)
		if ddlErr == nil {
			t.Errorf("runtime account unexpectedly executed DDL %s on %s", ddl.name, engine)
			continue
		}
		safe := runtimeSafe(engine, "ddl", ddlErr).Error()
		if !strings.Contains(safe, "permission denied") {
			t.Errorf("runtime DDL %s safe classification=%q, want permission denied", ddl.name, safe)
		}
		t.Logf("runtime %s DDL %s rejected: %s", engine, ddl.name, safe)
	}

	// The rejected DDL attempts must not have changed the migrated structure.
	if after := runtimeTableCount(t, ctx, handle, engine); after != tableBefore {
		t.Fatalf("runtime ready table count changed after DDL attempts: %d -> %d", tableBefore, after)
	}
	if after := runtimeTableColumnCount(t, ctx, handle, engine); after != columnBefore {
		t.Fatalf("runtime ready Option column count changed after DDL attempts: %d -> %d", columnBefore, after)
	}
	runtimeAssertNoProbeObjects(t, ctx, handle, engine)

	// A runtime read-only source connection works for SELECT and rejects writes.
	readOnly, roEngine, err := db.OpenSourceReadOnly(readyURL)
	if err != nil || roEngine != engine {
		t.Fatalf("open runtime read-only source: engine=%q err=%v", roEngine, runtimeSafe(engine, "source", err))
	}
	defer func() {
		if closeErr := readOnly.Close(); closeErr != nil {
			t.Errorf("close runtime read-only source: %v", closeErr)
		}
	}()
	if err := readOnly.PingContext(ctx); err != nil {
		t.Fatalf("connect runtime read-only source: %v", runtimeSafe(engine, "source", err))
	}
	var optionCount int
	if err := readOnly.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+q(table)).Scan(&optionCount); err != nil {
		t.Fatalf("read-only source SELECT: %v", runtimeSafe(engine, "source", err))
	}
	_, writeErr := readOnly.ExecContext(ctx, insert, "runtime.readonly.probe", "value")
	if writeErr == nil {
		t.Fatalf("read-only source unexpectedly allowed INSERT on %s", engine)
	}
	rawWrite := strings.ToLower(writeErr.Error())
	if !strings.Contains(rawWrite, "read") || !strings.Contains(rawWrite, "only") {
		t.Fatalf("read-only source write failed without a read-only indication (safe classification=%q)", runtimeSafe(engine, "source", writeErr))
	}
	var afterCount int
	if err := readOnly.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+q(table)).Scan(&afterCount); err != nil {
		t.Fatalf("read-only source SELECT after rejected write: %v", runtimeSafe(engine, "source", err))
	}
	if afterCount != optionCount {
		t.Fatalf("read-only source row count changed from %d to %d after rejected write", optionCount, afterCount)
	}
	t.Logf("runtime %s read-only source SELECT rows=%d, write rejected as read-only", engine, afterCount)

	// On an empty database the same runtime account lacks DDL and must fail
	// migration explicitly instead of silently running with no schema.
	empty, gotEngine, err := db.OpenDatabaseWithEngine(emptyURL)
	if err != nil || gotEngine != engine {
		t.Fatalf("open empty runtime database: engine=%q err=%v", gotEngine, runtimeSafe(engine, "open", err))
	}
	defer func() {
		if closeErr := empty.Close(); closeErr != nil {
			t.Errorf("close empty runtime database: %v", closeErr)
		}
	}()
	if err := empty.PingContext(ctx); err != nil {
		t.Fatalf("connect empty runtime database: %v", runtimeSafe(engine, "connect", err))
	}
	emptyTablesBefore := runtimeTableCount(t, ctx, empty, engine)
	if emptyTablesBefore != 0 {
		t.Fatalf("empty runtime database is not empty: %d tables before migration attempt", emptyTablesBefore)
	}
	if _, err := db.ApplyMigrations(ctx, empty); err == nil {
		t.Fatalf("runtime account without DDL migrated an empty %s database", engine)
	} else if safe := runtimeSafe(engine, "migrations", err).Error(); !strings.Contains(safe, "permission denied") {
		t.Fatalf("empty-database migration rejection classification=%q, want permission denied", safe)
	} else {
		t.Logf("runtime %s empty-database migration rejected: %s", engine, safe)
	}
	var count int
	if err := empty.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+q("User")).Scan(&count); err == nil {
		t.Fatalf("runtime account unexpectedly created or read User table on empty database, count=%d", count)
	}
	if after := runtimeTableCount(t, ctx, empty, engine); after != 0 {
		t.Fatalf("empty runtime database gained %d tables after failed migration", after)
	}
}

// inspectRuntimePrivileges verifies from the server's own catalog that the
// connected account is not a privileged admin/owner and logs its identity.
func inspectRuntimePrivileges(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) string {
	t.Helper()
	switch engine {
	case db.EngineMySQL:
		var current string
		if err := handle.QueryRowContext(ctx, "SELECT CURRENT_USER()").Scan(&current); err != nil {
			t.Fatalf("read mysql current user: %v", runtimeSafe(engine, "privileges", err))
		}
		rows, err := handle.QueryContext(ctx, "SHOW GRANTS")
		if err != nil {
			t.Fatalf("read mysql runtime grants: %v", runtimeSafe(engine, "privileges", err))
		}
		defer func() { _ = rows.Close() }()
		grants := make([]string, 0, 4)
		for rows.Next() {
			var grant string
			if err := rows.Scan(&grant); err != nil {
				t.Fatalf("scan mysql runtime grant: %v", runtimeSafe(engine, "privileges", err))
			}
			// SHOW GRANTS appends the authentication hash (IDENTIFIED WITH ...
			// AS '...') for the account. It is not an authorization clause and
			// must not be logged or confused with grant names.
			if idx := strings.Index(strings.ToUpper(grant), " IDENTIFIED "); idx >= 0 {
				grant = strings.TrimSpace(grant[:idx])
			}
			grants = append(grants, grant)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate mysql runtime grants: %v", runtimeSafe(engine, "privileges", err))
		}
		joined := strings.ToLower(strings.Join(grants, "\n"))
		if strings.Contains(joined, "all privileges") {
			t.Fatalf("mysql runtime account must not have ALL PRIVILEGES; grants=%s", strings.Join(grants, " | "))
		}
		for _, forbidden := range []string{" create", " alter", " drop", "grant option", "super"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("mysql runtime account must not have DDL/admin grant %q; grants=%s", strings.TrimSpace(forbidden), strings.Join(grants, " | "))
			}
		}
		for _, required := range []string{"select", "insert", "update", "delete"} {
			if !strings.Contains(joined, required) {
				t.Fatalf("mysql runtime account lacks DML grant %q; grants=%s", required, strings.Join(grants, " | "))
			}
		}
		t.Logf("mysql runtime grants (low privilege): %s", strings.Join(grants, " | "))
		return current
	case db.EnginePostgres:
		var current string
		var dbCreate, schemaCreate, schemaUsage, tableOwner, tableSelect, tableInsert, tableUpdate, tableDelete, tableTruncate bool
		err := handle.QueryRowContext(ctx, `
			SELECT current_user,
			       has_database_privilege(current_user, current_database(), 'CREATE'),
			       has_schema_privilege(current_user, 'public', 'CREATE'),
			       has_schema_privilege(current_user, 'public', 'USAGE'),
			       pg_get_userbyid(c.relowner) = current_user,
			       has_table_privilege(current_user, c.oid, 'SELECT'),
			       has_table_privilege(current_user, c.oid, 'INSERT'),
			       has_table_privilege(current_user, c.oid, 'UPDATE'),
			       has_table_privilege(current_user, c.oid, 'DELETE'),
			       has_table_privilege(current_user, c.oid, 'TRUNCATE')
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = 'Option'`).Scan(
			&current, &dbCreate, &schemaCreate, &schemaUsage, &tableOwner,
			&tableSelect, &tableInsert, &tableUpdate, &tableDelete, &tableTruncate)
		if err != nil {
			t.Fatalf("read postgres runtime privileges: %v", runtimeSafe(engine, "privileges", err))
		}
		if dbCreate || schemaCreate || tableOwner || tableTruncate {
			t.Fatalf("postgres runtime account has excessive privilege: dbCreate=%v schemaCreate=%v tableOwner=%v tableTruncate=%v",
				dbCreate, schemaCreate, tableOwner, tableTruncate)
		}
		if !schemaUsage || !tableSelect || !tableInsert || !tableUpdate || !tableDelete {
			t.Fatalf("postgres runtime account missing expected grants: schemaUsage=%v select=%v insert=%v update=%v delete=%v",
				schemaUsage, tableSelect, tableInsert, tableUpdate, tableDelete)
		}
		t.Logf("postgres runtime account %q: dbCreate=%v schemaCreate=%v schemaUsage=%v owner=%v select=%v insert=%v update=%v delete=%v truncate=%v",
			current, dbCreate, schemaCreate, schemaUsage, tableOwner, tableSelect, tableInsert, tableUpdate, tableDelete, tableTruncate)
		return current
	default:
		t.Fatalf("unexpected engine %q for runtime privilege test", engine)
		return ""
	}
}

func runtimeTableCount(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) int {
	t.Helper()
	var count int
	var query string
	if engine == db.EngineMySQL {
		query = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE()"
	} else {
		query = "SELECT COUNT(*) FROM pg_tables WHERE schemaname = 'public'"
	}
	if err := handle.QueryRowContext(ctx, query).Scan(&count); err != nil {
		t.Fatalf("count runtime tables: %v", runtimeSafe(engine, "schema", err))
	}
	return count
}

func runtimeTableColumnCount(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) int {
	t.Helper()
	var count int
	var query string
	if engine == db.EngineMySQL {
		query = "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'Option'"
	} else {
		query = "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'Option'"
	}
	if err := handle.QueryRowContext(ctx, query).Scan(&count); err != nil {
		t.Fatalf("count runtime Option columns: %v", runtimeSafe(engine, "schema", err))
	}
	return count
}

func runtimeAssertNoProbeObjects(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) {
	t.Helper()
	if engine == db.EngineMySQL {
		var tables, databases int
		if err := handle.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'np_runtime_ddl_probe'").Scan(&tables); err != nil {
			t.Fatalf("check mysql probe table: %v", runtimeSafe(engine, "schema", err))
		}
		if err := handle.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = 'np_runtime_probe_db'").Scan(&databases); err != nil {
			t.Fatalf("check mysql probe database: %v", runtimeSafe(engine, "schema", err))
		}
		var probeColumn int
		if err := handle.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'Option' AND column_name = 'np_runtime_probe'").Scan(&probeColumn); err != nil {
			t.Fatalf("check mysql probe column: %v", runtimeSafe(engine, "schema", err))
		}
		if tables != 0 || databases != 0 || probeColumn != 0 {
			t.Fatalf("mysql runtime DDL probes left objects behind: tables=%d databases=%d columns=%d", tables, databases, probeColumn)
		}
		return
	}
	var tables, schemas, probeColumn int
	if err := handle.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = 'np_runtime_ddl_probe'").Scan(&tables); err != nil {
		t.Fatalf("check postgres probe table: %v", runtimeSafe(engine, "schema", err))
	}
	if err := handle.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pg_namespace WHERE nspname = 'np_runtime_probe_schema'").Scan(&schemas); err != nil {
		t.Fatalf("check postgres probe schema: %v", runtimeSafe(engine, "schema", err))
	}
	if err := handle.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'Option' AND column_name = 'np_runtime_probe'").Scan(&probeColumn); err != nil {
		t.Fatalf("check postgres probe column: %v", runtimeSafe(engine, "schema", err))
	}
	if tables != 0 || schemas != 0 || probeColumn != 0 {
		t.Fatalf("postgres runtime DDL probes left objects behind: tables=%d schemas=%d columns=%d", tables, schemas, probeColumn)
	}
}

func runtimeQuote(engine db.Engine) func(string) string {
	if engine == db.EngineMySQL {
		return func(identifier string) string { return "`" + identifier + "`" }
	}
	return func(identifier string) string { return `"` + identifier + `"` }
}

func runtimeSafe(engine db.Engine, stage string, err error) error {
	if err == nil {
		return nil
	}
	return db.SafeDatabaseError(engine, stage, err)
}
