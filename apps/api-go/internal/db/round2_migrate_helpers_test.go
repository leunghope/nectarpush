package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// round2IntegrationURL returns the integration URL for name or skips visibly.
// NP_REQUIRE_DB_INTEGRATION=1 turns a missing variable into a hard failure so
// a CI job that intends to run real database tests cannot silently pass on
// skips.
func round2IntegrationURL(t *testing.T, name string) string {
	t.Helper()
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		if os.Getenv("NP_REQUIRE_DB_INTEGRATION") == "1" {
			t.Fatalf("%s is not set while NP_REQUIRE_DB_INTEGRATION=1", name)
		}
		t.Skipf("%s not set; skipping real database integration", name)
	}
	return value
}

// round2WithDatabasePath rewrites only the path component of a database URL,
// preserving credentials, host, port and query parameters (tls/sslmode).
func round2WithDatabasePath(rawURL, database string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("parse database URL: %w", err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("database URL must include scheme and host")
	}
	parsed.Path = "/" + database
	parsed.RawPath = ""
	return parsed.String(), nil
}

func round2RandomSuffix() string {
	buf := make([]byte, 5)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// round2RemoteDB owns a fresh, empty database for one real-database test and
// removes it afterwards. When the integration account cannot create databases,
// it falls back to emptying the dedicated NP_INTEGRATION_* database so CI jobs
// that pre-provision a dedicated disposable database keep working.
type round2RemoteDB struct {
	Engine  Engine
	URL     string
	Name    string
	Created bool
	Admin   *sql.DB
}

func round2AdminDatabase(engine Engine) string {
	if engine == EngineMySQL {
		return "mysql"
	}
	return "postgres"
}

func newRound2RemoteDB(t *testing.T, engine Engine, baseURL string) *round2RemoteDB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	base, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse integration URL: %v", err)
	}
	prefix := "np_r2_mysql_"
	if engine == EnginePostgres {
		prefix = "np_r2_pg_"
	}
	name := prefix + round2RandomSuffix()

	adminURL, err := round2WithDatabasePath(baseURL, round2AdminDatabase(engine))
	if err != nil {
		t.Fatalf("derive admin URL: %v", err)
	}
	admin, adminEngine, err := OpenDatabaseWithEngine(adminURL)
	if err != nil {
		t.Fatalf("open admin handle: %v", err)
	}
	if adminEngine != engine {
		_ = admin.Close()
		t.Fatalf("admin handle engine = %q, want %q", adminEngine, engine)
	}
	if err := admin.PingContext(ctx); err != nil {
		_ = admin.Close()
		t.Fatalf("ping admin handle: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	var createErr error
	if engine == EngineMySQL {
		_, createErr = admin.ExecContext(ctx,
			fmt.Sprintf("CREATE DATABASE `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin", name))
	} else {
		_, createErr = admin.ExecContext(ctx, fmt.Sprintf(`CREATE DATABASE "%s"`, name))
	}
	if createErr == nil {
		freshURL, err := round2WithDatabasePath(baseURL, name)
		if err != nil {
			t.Fatalf("derive fresh URL: %v", err)
		}
		result := &round2RemoteDB{Engine: engine, URL: freshURL, Name: name, Created: true, Admin: admin}
		t.Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cleanupCancel()
			var dropErr error
			if engine == EngineMySQL {
				_, dropErr = admin.ExecContext(cleanupCtx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", name))
			} else {
				_, dropErr = admin.ExecContext(cleanupCtx, fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, name))
			}
			if dropErr != nil {
				t.Logf("cleanup: drop fresh database %s: %v", name, dropErr)
			}
		})
		return result
	}

	// Admin CREATE DATABASE was rejected: fall back to the configured database
	// and reset it to an empty schema instead of assuming it is pre-migrated.
	dedicated := strings.TrimPrefix(base.Path, "/")
	if dedicated == "" {
		t.Fatalf("create fresh database %s: %v; integration URL %q has no database name to reset", name, createErr, baseURL)
	}
	t.Logf("admin CREATE DATABASE was rejected (%v); falling back to resetting the dedicated integration database %q", createErr, dedicated)
	baseHandle, baseEngine, err := OpenDatabaseWithEngine(baseURL)
	if err != nil {
		t.Fatalf("open dedicated integration database: %v", err)
	}
	if baseEngine != engine {
		_ = baseHandle.Close()
		t.Fatalf("dedicated database engine = %q, want %q", baseEngine, engine)
	}
	if err := round2ResetDatabase(ctx, baseHandle, engine); err != nil {
		_ = baseHandle.Close()
		t.Fatalf("reset dedicated integration database %q: %v", dedicated, err)
	}
	_ = baseHandle.Close()
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		cleanupHandle, _, err := OpenDatabaseWithEngine(baseURL)
		if err != nil {
			t.Logf("cleanup: open dedicated database for reset: %v", err)
			return
		}
		defer func() { _ = cleanupHandle.Close() }()
		if err := round2ResetDatabase(cleanupCtx, cleanupHandle, engine); err != nil {
			t.Logf("cleanup: reset dedicated database: %v", err)
		}
	})
	return &round2RemoteDB{Engine: engine, URL: baseURL, Name: dedicated, Admin: admin}
}

func round2ResetDatabase(ctx context.Context, handle *sql.DB, engine Engine) error {
	if engine == EnginePostgres {
		if _, err := handle.ExecContext(ctx, `DROP SCHEMA IF EXISTS public CASCADE`); err != nil {
			return fmt.Errorf("drop public schema: %w", err)
		}
		if _, err := handle.ExecContext(ctx, `CREATE SCHEMA public`); err != nil {
			return fmt.Errorf("create public schema: %w", err)
		}
		return nil
	}
	if _, err := handle.ExecContext(ctx, `SET FOREIGN_KEY_CHECKS = 0`); err != nil {
		return fmt.Errorf("disable foreign key checks: %w", err)
	}
	defer func() { _, _ = handle.ExecContext(ctx, `SET FOREIGN_KEY_CHECKS = 1`) }()
	rows, err := handle.QueryContext(ctx, `SELECT TABLE_NAME, TABLE_TYPE FROM information_schema.tables WHERE table_schema = DATABASE()`)
	if err != nil {
		return fmt.Errorf("list tables: %w", err)
	}
	type object struct{ name, kind string }
	var objects []object
	for rows.Next() {
		var item object
		if err := rows.Scan(&item.name, &item.kind); err != nil {
			_ = rows.Close()
			return err
		}
		objects = append(objects, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range objects {
		kind := "TABLE"
		if strings.Contains(item.kind, "VIEW") {
			kind = "VIEW"
		}
		if _, err := handle.ExecContext(ctx, fmt.Sprintf("DROP %s IF EXISTS `%s`", kind, strings.ReplaceAll(item.name, "`", "``"))); err != nil {
			return fmt.Errorf("drop %s %s: %w", kind, item.name, err)
		}
	}
	return nil
}

func round2OpenRemote(t *testing.T, rawURL string, wantEngine Engine) *sql.DB {
	t.Helper()
	handle, engine, err := OpenDatabaseWithEngine(rawURL)
	if err != nil {
		t.Fatalf("open %s database: %v", wantEngine, err)
	}
	if engine != wantEngine {
		_ = handle.Close()
		t.Fatalf("opened engine = %q, want %q", engine, wantEngine)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := handle.PingContext(ctx); err != nil {
		_ = handle.Close()
		t.Fatalf("ping %s database: %v", wantEngine, err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	return handle
}

// round2LedgerRow is one remote migration ledger row. Timestamps are Unix
// milliseconds in both MySQL and PostgreSQL; NULL stays invalid.
type round2LedgerRow struct {
	ID                string
	Checksum          string
	MigrationName     string
	StartedAt         int64
	FinishedAt        sql.NullInt64
	RolledBackAt      sql.NullInt64
	Logs              sql.NullString
	AppliedStepsCount int64
}

func round2LedgerTable(engine Engine) string {
	return "_nectarpush_migrations"
}

func round2Placeholder(engine Engine, index int) string {
	if engine == EnginePostgres {
		return fmt.Sprintf("$%d", index)
	}
	return "?"
}

func round2LoadLedgerRows(t *testing.T, handle *sql.DB, engine Engine) []round2LedgerRow {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rows, err := handle.QueryContext(ctx, fmt.Sprintf(
		`SELECT id, checksum, migration_name, started_at, finished_at, rolled_back_at, logs, applied_steps_count FROM %s ORDER BY id`,
		round2LedgerTable(engine)))
	if err != nil {
		t.Fatalf("read ledger rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var result []round2LedgerRow
	for rows.Next() {
		var row round2LedgerRow
		if err := rows.Scan(&row.ID, &row.Checksum, &row.MigrationName, &row.StartedAt, &row.FinishedAt, &row.RolledBackAt, &row.Logs, &row.AppliedStepsCount); err != nil {
			t.Fatalf("scan ledger row: %v", err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate ledger rows: %v", err)
	}
	return result
}

func round2LedgerExists(t *testing.T, handle *sql.DB, engine Engine) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if engine == EnginePostgres {
		var exists sql.NullString
		if err := handle.QueryRowContext(ctx, `SELECT to_regclass('public._nectarpush_migrations')::text`).Scan(&exists); err != nil {
			t.Fatalf("check ledger relation: %v", err)
		}
		return exists.Valid && exists.String != ""
	}
	var count int
	if err := handle.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`,
		round2LedgerTable(engine)).Scan(&count); err != nil {
		t.Fatalf("check ledger table: %v", err)
	}
	return count > 0
}

func round2InsertLedgerRow(t *testing.T, handle *sql.DB, engine Engine, row round2LedgerRow) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	query := fmt.Sprintf(
		`INSERT INTO %s (id, engine, checksum, migration_name, started_at, finished_at, rolled_back_at, logs, applied_steps_count) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s)`,
		round2LedgerTable(engine),
		round2Placeholder(engine, 1), round2Placeholder(engine, 2), round2Placeholder(engine, 3),
		round2Placeholder(engine, 4), round2Placeholder(engine, 5), round2Placeholder(engine, 6),
		round2Placeholder(engine, 7), round2Placeholder(engine, 8), round2Placeholder(engine, 9))
	if _, err := handle.ExecContext(ctx, query,
		row.ID, string(engine), row.Checksum, row.MigrationName, row.StartedAt, row.FinishedAt, row.RolledBackAt, row.Logs, row.AppliedStepsCount); err != nil {
		t.Fatalf("insert ledger row %s: %v", row.MigrationName, err)
	}
}

func round2TableExists(t *testing.T, handle *sql.DB, engine Engine, table string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if engine == EnginePostgres {
		var count int
		if err := handle.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relname = $1`, table).Scan(&count); err != nil {
			t.Fatalf("check relation %q: %v", table, err)
		}
		return count > 0
	}
	var count int
	if err := handle.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, table).Scan(&count); err != nil {
		t.Fatalf("check table %q: %v", table, err)
	}
	return count > 0
}

func round2CountRows(t *testing.T, handle *sql.DB, query string, args ...any) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var count int
	if err := handle.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return count
}

func round2Exec(t *testing.T, handle *sql.DB, query string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := handle.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}
