package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func sqliteConfig(t *testing.T) config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "np_e2e_test.db")
	return config{
		databaseURL: "file:" + path,
		expect:      "sqlite",
		confirm:     "1",
		token:       "round-test-token",
	}
}

func TestLoadConfigRejectsMissingConfirmAndExpectation(t *testing.T) {
	t.Setenv("NP_E2E_DATABASE_URL", "file:/tmp/np_e2e_test.db")
	t.Setenv("NP_E2E_EXPECT_ENGINE", "")
	t.Setenv("NP_E2E_CONFIRM_TEST_DATABASE", "1")
	t.Setenv("NP_E2E_ROUND_TOKEN", "token")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "NP_E2E_EXPECT_ENGINE is required") {
		t.Fatalf("expected missing expectation error, got %v", err)
	}

	t.Setenv("NP_E2E_EXPECT_ENGINE", "sqlite")
	t.Setenv("NP_E2E_CONFIRM_TEST_DATABASE", "")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "NP_E2E_CONFIRM_TEST_DATABASE=1") {
		t.Fatalf("expected confirmation error, got %v", err)
	}
}

func TestRejectsNonDisposableDatabaseNames(t *testing.T) {
	for _, name := range []string{"mysql", "postgres", "information_schema", "production"} {
		if err := validateDisposableName(name, "mysql"); err == nil {
			t.Errorf("expected %q to be refused", name)
		}
	}
	for _, name := range []string{"np_e2e_test", "nectarpush_test", "np_runtime_e2e"} {
		if err := validateDisposableName(name, "postgres"); err != nil {
			t.Errorf("expected %q to be accepted: %v", name, err)
		}
	}
}

func TestURLDatabaseNameRejectsExtraPath(t *testing.T) {
	if _, err := urlDatabaseName("postgres://user:pass@host/np_e2e_test/extra", "postgres"); err == nil {
		t.Fatal("expected extra path segment to be refused")
	}
	name, err := urlDatabaseName("mysql://user:pass@host/np_e2e_test?tls=true", "mysql")
	if err != nil || name != "np_e2e_test" {
		t.Fatalf("unexpected database name %q, %v", name, err)
	}
}

func TestPreflightRejectsMismatchedExpectationBeforeConnect(t *testing.T) {
	cfg := sqliteConfig(t)
	cfg.expect = "mysql"
	_, _, err := openTarget(cfg, true)
	if err == nil || !strings.Contains(err.Error(), "does not match the protocol/engine") {
		t.Fatalf("expected protocol mismatch, got %v", err)
	}
}

func TestPreflightReconcileSQLiteRoundTrip(t *testing.T) {
	cfg := sqliteConfig(t)
	ctx := context.Background()
	pre, err := runPreflight(ctx, cfg)
	if err != nil {
		t.Fatalf("preflight failed: %v", err)
	}
	if pre.Status != "ready" || pre.Engine.Actual != "sqlite" || pre.Engine.Driver != "sqlite" || pre.Engine.ServerVersion == "" {
		t.Fatalf("unexpected preflight result: %+v", pre)
	}
	if pre.MarkerRowCount != 1 || pre.MarkerToken != cfg.token {
		t.Fatalf("marker not verified: %+v", pre)
	}

	handle, _, err := openTarget(config{
		databaseURL: cfg.databaseURL,
		expect:      "sqlite",
		confirm:     "1",
		token:       cfg.token,
	}, false)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = handle.Close() }()
	tables := []string{"User", "OAuthBinding", "Channel", "Message", "MessageDelivery", "Webhook", "Option", "EmailCode"}
	for _, table := range tables {
		if _, err := handle.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %q (id TEXT)`, table)); err != nil {
			t.Fatalf("fixture create %s: %v", table, err)
		}
	}
	// Every table meets the minimumRows thresholds used by a full browser run;
	// otherwise the reconcile below legitimately fails closed.
	minimums := map[string]int{"User": 8, "Channel": 6, "Message": 10, "MessageDelivery": 10, "Webhook": 1, "Option": 5, "EmailCode": 2}
	for table, count := range minimums {
		for i := 0; i < count; i++ {
			if _, err := handle.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %q VALUES (?)`, table), fmt.Sprintf("%s-%d", table, i)); err != nil {
				t.Fatalf("fixture insert %s: %v", table, err)
			}
		}
	}

	rec, err := runReconcile(ctx, cfg)
	if err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	if rec.Status != "verified" || rec.MarkerRowCount != 1 {
		t.Fatalf("unexpected reconcile: %+v", rec)
	}
	if rec.TableCounts["Message"].Count != 10 || !rec.TableCounts["Message"].OK {
		t.Fatalf("message counts not verified: %+v", rec.TableCounts["Message"])
	}
}

func TestPreflightRejectsNonEmptyDatabase(t *testing.T) {
	cfg := sqliteConfig(t)
	handle, _, err := openTarget(cfg, true)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := handle.Exec(`CREATE TABLE leftover (id TEXT)`); err != nil {
		t.Fatalf("create leftover: %v", err)
	}
	_ = handle.Close()
	if _, err := runPreflight(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "is not empty") {
		t.Fatalf("expected non-empty rejection, got %v", err)
	}
}

func TestPreflightRejectsPopulatedSQLiteFileBeforeOpen(t *testing.T) {
	cfg := sqliteConfig(t)
	handle, _, err := openTarget(cfg, true)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := handle.Exec(`CREATE TABLE leftover (id TEXT)`); err != nil {
		t.Fatalf("create leftover: %v", err)
	}
	_ = handle.Close()
	// Second preflight sees a populated file and refuses it outright.
	if _, err := runPreflight(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("expected populated file rejection, got %v", err)
	}
}

func TestReconcileRequiresMarkerFromSameRound(t *testing.T) {
	cfg := sqliteConfig(t)
	if _, err := runPreflight(context.Background(), cfg); err != nil {
		t.Fatalf("preflight failed: %v", err)
	}
	other := cfg
	other.token = "different-round-token"
	if _, err := runReconcile(context.Background(), other); err == nil || !strings.Contains(err.Error(), "marker token not found") {
		t.Fatalf("expected marker mismatch, got %v", err)
	}
}

func TestValidateMySQLSignature(t *testing.T) {
	accept := [][2]string{
		{"8.4.2", "MySQL Community Server - GPL"},
		{"8.4.2", "conda-forge"},
		{"8.0.36-0ubuntu0.22.04.1", "Ubuntu"},
		{"8.4.2-commercial", "MySQL Enterprise Server - Commercial"},
	}
	for _, tc := range accept {
		if err := validateMySQLSignature(tc[0], tc[1]); err != nil {
			t.Errorf("expected MySQL accepted for version=%q comment=%q: %v", tc[0], tc[1], err)
		}
	}
	reject := [][2]string{
		{"10.11.6-MariaDB", "mariadb.org binary distribution"},
		{"5.7.44-TiDB-v7.5.0", "TiDB Server"},
		{"17.12", "PostgreSQL"},
		{"3.45.0", "SQLite"},
		{"", "conda-forge"},
		{"", ""},
	}
	for _, tc := range reject {
		if err := validateMySQLSignature(tc[0], tc[1]); err == nil {
			t.Errorf("expected signature rejected for version=%q comment=%q", tc[0], tc[1])
		}
	}
}
