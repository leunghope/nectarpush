package db_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// verifyDialectEngineIdentity is shared by package db_test integration tests
// (runtime_privileges_integration_test.go) after dialect_integration_test.go
// moved into package db to reuse the round-two fresh-database helpers.
func verifyDialectEngineIdentity(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) {
	t.Helper()
	var version string
	switch engine {
	case db.EngineMySQL:
		if err := handle.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
			t.Fatalf("mysql version identity: %v", err)
		}
		lower := strings.ToLower(version)
		if strings.Contains(lower, "postgresql") || strings.Contains(lower, "mariadb") {
			t.Fatalf("mysql endpoint reported %q", version)
		}
	case db.EnginePostgres:
		if err := handle.QueryRowContext(ctx, "SELECT version()").Scan(&version); err != nil {
			t.Fatalf("postgres version identity: %v", err)
		}
		if !strings.Contains(strings.ToLower(version), "postgresql") {
			t.Fatalf("postgres endpoint reported %q", version)
		}
	default:
		return
	}
	if t.Failed() {
		t.FailNow()
	}
	t.Logf("verified %s server identity: %s", engine, dialectVersionSummary(engine, version))
}

func dialectVersionSummary(engine db.Engine, version string) string {
	fields := strings.Fields(version)
	if len(fields) == 0 {
		return strings.TrimSpace(version)
	}
	if engine == db.EnginePostgres && len(fields) >= 2 {
		return fields[0] + " " + fields[1]
	}
	return fields[0]
}
