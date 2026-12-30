package db_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// clearDatabaseTestEnv removes environment values that would otherwise change
// effective connection settings or crypto policy between subtests.
func clearDatabaseTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("NP_ALLOW_INSECURE_DB", "")
	for _, name := range []string{
		"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE",
		"PGAPPNAME", "PGCONNECT_TIMEOUT", "PGSSLMODE", "PGSSLKEY", "PGSSLCERT",
		"PGSSLSNI", "PGSSLROOTCERT", "PGSSLPASSWORD", "PGSSLNEGOTIATION",
		"PGTARGETSESSIONATTRS", "PGSERVICE", "PGSERVICEFILE", "PGTZ", "PGOPTIONS",
	} {
		t.Setenv(name, "")
	}
}

func parseMySQLConfig(t *testing.T, raw string) *mysql.Config {
	t.Helper()
	engine, dsn, err := db.ParseDatabaseURL(raw)
	if err != nil {
		t.Fatalf("ParseDatabaseURL(%q): %v", raw, err)
	}
	if engine != db.EngineMySQL {
		t.Fatalf("ParseDatabaseURL(%q) engine = %q, want mysql", raw, engine)
	}
	if strings.Contains(dsn, raw) || strings.Contains(dsn, "://") {
		t.Fatalf("canonical DSN should be driver form, not the input URL: %q", dsn)
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("mysql.ParseDSN(%q): %v", dsn, err)
	}
	return cfg
}

func parsePostgresConfig(t *testing.T, raw string) *pgx.ConnConfig {
	t.Helper()
	engine, dsn, err := db.ParseDatabaseURL(raw)
	if err != nil {
		t.Fatalf("ParseDatabaseURL(%q): %v", raw, err)
	}
	if engine != db.EnginePostgres {
		t.Fatalf("ParseDatabaseURL(%q) engine = %q, want postgres", raw, engine)
	}
	if !strings.HasPrefix(dsn, "postgres://") {
		t.Fatalf("canonical postgres DSN must be a normalized URL: %q", dsn)
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("pgx.ParseConfig(%q): %v", dsn, err)
	}
	return cfg
}

func writeTestCA(t *testing.T, path, commonName string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		t.Fatalf("generate serial: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	encoded := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("write CA certificate: %v", err)
	}
	return encoded
}

func TestParseDatabaseURL(t *testing.T) {
	clearDatabaseTestEnv(t)

	// MySQL: explicit port, encoded credentials, timeout, charset and verified TLS.
	rawMySQL := "mysql://user:p%40ss@db.example:3307/app?charset=utf8mb4&timeout=9s"
	engine, dsn, err := db.ParseDatabaseURL(rawMySQL)
	if err != nil || engine != db.EngineMySQL {
		t.Fatalf("mysql parse engine=%q err=%v", engine, err)
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse returned mysql DSN: %v", err)
	}
	if cfg.User != "user" || cfg.Passwd != "p@ss" || cfg.Addr != "db.example:3307" || cfg.DBName != "app" {
		t.Fatalf("mysql DSN lost credentials/address/database: user=%q addr=%q db=%q", cfg.User, cfg.Addr, cfg.DBName)
	}
	if cfg.Timeout != 9*time.Second || cfg.MultiStatements || cfg.ParseTime || cfg.AllowFallbackToPlaintext || cfg.AllowCleartextPasswords {
		t.Fatalf("mysql options timeout=%v multi=%v parseTime=%v fallback=%v cleartext=%v",
			cfg.Timeout, cfg.MultiStatements, cfg.ParseTime, cfg.AllowFallbackToPlaintext, cfg.AllowCleartextPasswords)
	}
	if cfg.TLS == nil || cfg.TLS.InsecureSkipVerify || cfg.TLS.ServerName != "db.example" || cfg.TLSConfig != "true" {
		t.Fatalf("mysql URL did not enforce TLS verification: tls=%#v tlsConfig=%q", cfg.TLS, cfg.TLSConfig)
	}
	if !strings.Contains(dsn, "charset=utf8mb4") {
		t.Fatalf("mysql canonical DSN lost charset: %q", dsn)
	}
	if !strings.Contains(dsn, "allowFallbackToPlaintext=false") {
		t.Fatalf("mysql canonical DSN must explicitly disable plaintext fallback: %q", dsn)
	}
	if _, leaked := cfg.Params["tls"]; leaked {
		t.Fatalf("tls must be consumed by the driver, not kept as a session parameter: %#v", cfg.Params)
	}

	// MySQL: default port, default timeout, TLS enforced by default for remote hosts.
	cfg = parseMySQLConfig(t, "mysql://root@db.example/app")
	if cfg.Addr != "db.example:3306" || cfg.Timeout != 5*time.Second || cfg.DBName != "app" {
		t.Fatalf("mysql defaults: addr=%q timeout=%v db=%q", cfg.Addr, cfg.Timeout, cfg.DBName)
	}
	if cfg.TLS == nil || cfg.TLS.InsecureSkipVerify || cfg.TLS.ServerName != "db.example" {
		t.Fatalf("mysql remote default must verify TLS: %#v", cfg.TLS)
	}

	// MySQL: loopback explicit plaintext for isolated local tests, with an alias host.
	for _, raw := range []string{
		"mysql://root@127.0.0.1:3306/app?tls=false",
		"mysql://root@localhost/app?tls=false",
		"mysql://root@[::1]:3306/app?tls=false",
	} {
		cfg := parseMySQLConfig(t, raw)
		if cfg.TLS != nil || cfg.TLSConfig != "false" {
			t.Fatalf("mysql tls=false not in effect for %q: tls=%#v tlsConfig=%q", raw, cfg.TLS, cfg.TLSConfig)
		}
		if cfg.Addr != "127.0.0.1:3306" && cfg.Addr != "localhost:3306" && cfg.Addr != "[::1]:3306" {
			t.Fatalf("mysql tls=false addr = %q", cfg.Addr)
		}
		if cfg.Timeout != 5*time.Second || cfg.AllowFallbackToPlaintext || cfg.AllowCleartextPasswords {
			t.Fatalf("mysql tls=false defaults wrong for %q", raw)
		}
	}
	// Loopback TLS with system roots is accepted (explicit tls=true).
	cfg = parseMySQLConfig(t, "mysql://root@127.0.0.1:3306/app?tls=true")
	if cfg.TLS == nil || cfg.TLS.InsecureSkipVerify || cfg.TLS.ServerName != "127.0.0.1" {
		t.Fatalf("mysql loopback tls=true not verified: %#v", cfg.TLS)
	}
	// Loopback without an explicit TLS choice is rejected: never silently plaintext.
	if _, _, err := db.ParseDatabaseURL("mysql://root@127.0.0.1:3306/app"); err == nil {
		t.Fatal("mysql loopback URL without explicit tls mode unexpectedly accepted")
	}

	// PostgreSQL: encoded credentials, sslmode, default timeout, verified TLS.
	rawPG := "postgresql://u%40ser:p%40ss@pg.example:5432/app?sslmode=verify-full"
	engine, pgDSN, err := db.ParseDatabaseURL(rawPG)
	if err != nil || engine != db.EnginePostgres {
		t.Fatalf("postgres parse engine=%q err=%v", engine, err)
	}
	if !strings.Contains(pgDSN, "connect_timeout=5") || !strings.Contains(pgDSN, "sslmode=verify-full") {
		t.Fatalf("postgres DSN lost query/default: %s", pgDSN)
	}
	pgCfg, err := pgx.ParseConfig(pgDSN)
	if err != nil {
		t.Fatalf("pgx.ParseConfig(%q): %v", pgDSN, err)
	}
	if pgCfg.User != "u@ser" || pgCfg.Password != "p@ss" || pgCfg.Host != "pg.example" || pgCfg.Port != 5432 || pgCfg.Database != "app" {
		t.Fatalf("postgres effective config mismatch: user=%q host=%q port=%d db=%q", pgCfg.User, pgCfg.Host, pgCfg.Port, pgCfg.Database)
	}
	if pgCfg.TLSConfig == nil || pgCfg.TLSConfig.InsecureSkipVerify || pgCfg.TLSConfig.ServerName != "pg.example" {
		t.Fatalf("postgres TLS verification not enforced: %#v", pgCfg.TLSConfig)
	}
	if len(pgCfg.Fallbacks) != 0 {
		t.Fatalf("postgres verify-full must not carry plaintext fallbacks: %#v", pgCfg.Fallbacks)
	}
	if pgCfg.ConnectTimeout != 5*time.Second {
		t.Fatalf("postgres default connect timeout = %v, want 5s", pgCfg.ConnectTimeout)
	}

	// PostgreSQL: explicit timeout preserved.
	pgCfg = parsePostgresConfig(t, "postgres://user@pg.example:5432/app?connect_timeout=12&sslmode=verify-full")
	if pgCfg.ConnectTimeout != 12*time.Second || pgCfg.Port != 5432 {
		t.Fatalf("postgres explicit timeout/port wrong: timeout=%v port=%d", pgCfg.ConnectTimeout, pgCfg.Port)
	}
	// PostgreSQL: remote default is verify-full, default port 5432.
	pgCfg = parsePostgresConfig(t, "postgres://user@pg.example/app")
	if pgCfg.Port != 5432 || pgCfg.TLSConfig == nil || pgCfg.TLSConfig.ServerName != "pg.example" || len(pgCfg.Fallbacks) != 0 {
		t.Fatalf("postgres default TLS/port wrong: port=%d tls=%#v fallbacks=%d", pgCfg.Port, pgCfg.TLSConfig, len(pgCfg.Fallbacks))
	}
	// PostgreSQL: loopback explicit plaintext for isolated local tests.
	pgCfg = parsePostgresConfig(t, "postgres://np_admin@127.0.0.1:5432/app?sslmode=disable")
	if pgCfg.TLSConfig != nil || len(pgCfg.Fallbacks) != 0 || pgCfg.Port != 5432 || pgCfg.ConnectTimeout != 5*time.Second {
		t.Fatalf("postgres sslmode=disable not in effect: tls=%#v fallbacks=%d timeout=%v", pgCfg.TLSConfig, len(pgCfg.Fallbacks), pgCfg.ConnectTimeout)
	}
	// Loopback without explicit sslmode is rejected.
	if _, _, err := db.ParseDatabaseURL("postgres://user@127.0.0.1:5432/app"); err == nil {
		t.Fatal("postgres loopback URL without explicit sslmode unexpectedly accepted")
	}

	// SQLite forms keep working.
	for _, sqliteURL := range []string{"/tmp/nectarpush.db", "file:/tmp/nectarpush.db", ":memory:", "file::memory:?cache=shared"} {
		engine, resolved, err := db.ParseDatabaseURL(sqliteURL)
		if err != nil || engine != db.EngineSQLite || resolved == "" {
			t.Errorf("ParseDatabaseURL(%q) = %q, %q, %v; want sqlite path", sqliteURL, engine, resolved, err)
		}
	}

	// Empty/whitespace URLs must be rejected: no default SQLite fallback.
	for _, empty := range []string{"", "   ", "\t\n"} {
		if engine, dsn, err := db.ParseDatabaseURL(empty); err == nil {
			t.Errorf("ParseDatabaseURL(%q) = (%q, %q) succeeded, want error", empty, engine, dsn)
		}
	}

	// Unknown schemes, malformed remote schemes and PostgreSQL keyword/value
	// strings must never be treated as SQLite paths.
	for _, bad := range []string{
		"postgres://pg.example", "postgres:///app", "mysql://root@localhost",
		"mongodb://localhost/app", "http://localhost/app", "sqlite:///tmp/x.db",
		"mysql:/bad", "postgres:/bad",
		"host=127.0.0.1 dbname=app user=u sslmode=verify-full",
		"host=pg.example port=5432 dbname=app user=u",
		"password=secret dbname=app",
		"mysql://root:pw@db.example:3306/app?tls=false",
		"mysql://root:pw@127.0.0.1:3306/app?tls=skip-verify",
		"mysql://root:pw@127.0.0.1:3306/app?tls=preferred",
		"mysql://root:pw@127.0.0.1:3306/app?tls=",
		"postgres://user:pw@pg.example:5432/app?sslmode=require",
		"postgres://user:pw@pg.example:5432/app?sslmode=prefer",
		"postgres://user:pw@pg.example:5432/app?sslmode=verify-ca",
		// Loopback sslmode=disable is only for isolated local fixtures and is
		// asserted accepted above; remote plaintext must stay rejected.
		"postgres://user:pw@pg.example:5432/app?sslmode=disable",
		"mysql://root:pw@db.example:3306/app?tls=false",
	} {
		if engine, dsn, err := db.ParseDatabaseURL(bad); err == nil {
			t.Errorf("ParseDatabaseURL(%q) = (%q, %q) succeeded, want error", bad, engine, dsn)
		}
	}

	// An empty/whitespace DATABASE_URL must not create nectarpush.db in cwd.
	workingDirectory := t.TempDir()
	t.Chdir(workingDirectory)
	_, _, _ = db.ParseDatabaseURL("")
	entries, readErr := os.ReadDir(workingDirectory)
	if readErr != nil {
		t.Fatalf("read working directory: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("rejecting an empty URL created files in cwd: %v", entries)
	}
}

func TestParseDatabaseURLRejectsConflictingMySQLParameters(t *testing.T) {
	clearDatabaseTestEnv(t)
	for _, raw := range []string{
		"mysql://root@db.example/app?allowFallbackToPlaintext=true",
		"mysql://root@db.example/app?allowCleartextPasswords=true",
		"mysql://root@db.example/app?parseTime=true",
		"mysql://root@db.example/app?multiStatements=true",
		"mysql://root@db.example/app?allowAllFiles=true",
		"mysql://root@db.example/app?host=evil.example",
		"mysql://root@db.example/app?addr=evil.example:3306",
		"mysql://root@db.example/app?dbname=other",
		"mysql://root@db.example/app?user=other",
		"mysql://root@db.example/app?password=other",
		"mysql://root@db.example/app?net=unix",
		"mysql://root@db.example/app?tls=true&tls=true",
		"mysql://root@db.example/app?charset=utf8mb4&charset=utf8",
		"mysql://root@db.example/app?tls=false&ssl-ca=/tmp/ca.pem",
		"mysql://root@db.example/app?ssl-ca=/tmp/a.pem&sslrootcert=/tmp/b.pem",
		"mysql://root:pw@db.example:3306/app?tls=false",
	} {
		if _, _, err := db.ParseDatabaseURL(raw); err == nil {
			t.Errorf("ParseDatabaseURL(%q) accepted, want rejection", raw)
		} else if strings.Contains(err.Error(), "pw") || strings.Contains(err.Error(), "://") {
			t.Errorf("ParseDatabaseURL(%q) error leaked credentials/URL: %v", raw, err)
		}
	}

	// Non-loopback plaintext is allowed only behind the explicit isolated-test switch.
	if _, _, err := db.ParseDatabaseURL("mysql://root:pw@db.example:3306/app?tls=false"); err == nil {
		t.Fatal("remote plaintext mysql accepted without the explicit test switch")
	}
	t.Setenv("NP_ALLOW_INSECURE_DB", "1")
	cfg := parseMySQLConfig(t, "mysql://root:pw@db.example:3306/app?tls=false")
	if cfg.TLS != nil || cfg.TLSConfig != "false" || cfg.Addr != "db.example:3306" {
		t.Fatalf("remote plaintext with explicit test switch: tls=%#v tlsConfig=%q addr=%q", cfg.TLS, cfg.TLSConfig, cfg.Addr)
	}
	if cfg.AllowFallbackToPlaintext {
		t.Fatal("plaintext test switch must not enable TLS fallback")
	}
}

func TestParseDatabaseURLRejectsUnsafePostgresOverrides(t *testing.T) {
	clearDatabaseTestEnv(t)
	queries := []string{
		"host=evil.example", "hostaddr=192.0.2.1", "port=6543", "dbname=other",
		"database=other", "user=other", "password=other", "passfile=/tmp/pgpass",
		"service=other", "servicefile=/tmp/pg_service.conf", "sslcert=/tmp/c.pem",
		"sslkey=/tmp/k.pem", "sslnegotiation=direct", "target_session_attrs=read-write",
		"options=-c%20search_path=evil", "sslmode=verify-full&sslmode=disable",
		"connect_timeout=5&connect_timeout=6", "application_name=other",
	}
	for _, query := range queries {
		raw := "postgres://u:pw@pg.example:5432/app?" + query
		if _, _, err := db.ParseDatabaseURL(raw); err == nil {
			t.Errorf("ParseDatabaseURL(%q) accepted, want rejection", raw)
		} else if strings.Contains(err.Error(), "pw") || strings.Contains(err.Error(), "://") {
			t.Errorf("ParseDatabaseURL(%q) error leaked credentials/URL: %v", raw, err)
		}
	}

	// sslmode=disable is only for loopback or the explicit isolated-test switch.
	t.Setenv("NP_ALLOW_INSECURE_DB", "1")
	cfg := parsePostgresConfig(t, "postgres://u:pw@pg.example:5432/app?sslmode=disable")
	if cfg.TLSConfig != nil || len(cfg.Fallbacks) != 0 {
		t.Fatalf("remote plaintext with explicit test switch: tls=%#v fallbacks=%d", cfg.TLSConfig, len(cfg.Fallbacks))
	}
}

func TestParseDatabaseURLRejectsPostgresEnvironmentInheritance(t *testing.T) {
	clearDatabaseTestEnv(t)
	for _, env := range []string{"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE", "PGSSLMODE", "PGSSLROOTCERT", "PGSERVICE"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "from-environment")
			if _, _, err := db.ParseDatabaseURL("postgres://user:url-password@pg.example:5432/app?sslmode=verify-full"); err == nil {
				t.Fatalf("%s in the environment was silently accepted", env)
			} else if strings.Contains(err.Error(), "url-password") || strings.Contains(err.Error(), "from-environment") {
				t.Fatalf("%s error leaked credentials: %v", env, err)
			}
		})
	}
}

func TestParseDatabaseURLMySQLCAIsIdempotentAndContentAddressed(t *testing.T) {
	clearDatabaseTestEnv(t)
	dir := t.TempDir()
	caOne := filepath.Join(dir, "ca-one.pem")
	caTwo := filepath.Join(dir, "ca-two.pem")
	caCopy := filepath.Join(dir, "ca-copy.pem")
	caOneBytes := writeTestCA(t, caOne, "NectarPush Test CA One")
	writeTestCA(t, caTwo, "NectarPush Test CA Two")
	if err := os.WriteFile(caCopy, caOneBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	first := parseMySQLConfig(t, "mysql://root@db.example:3306/app?tls=true&ssl-ca="+caOne)
	if first.TLS == nil || first.TLS.RootCAs == nil || first.TLS.InsecureSkipVerify || first.TLS.ServerName != "db.example" {
		t.Fatalf("ssl-ca did not install a verifying CA pool: %#v", first.TLS)
	}
	if first.AllowFallbackToPlaintext {
		t.Fatal("custom CA TLS config must not allow plaintext fallback")
	}
	if !strings.HasPrefix(first.TLSConfig, "nectarpush-ca-") {
		t.Fatalf("custom CA registration key = %q", first.TLSConfig)
	}
	// Repeating the same CA must be idempotent and produce the same registration.
	again := parseMySQLConfig(t, "mysql://root@db.example:3306/app?tls=true&ssl-ca="+caOne)
	if again.TLSConfig != first.TLSConfig || again.TLS == nil || again.TLS.RootCAs == nil {
		t.Fatalf("re-registering the same CA changed the registration: %q vs %q", first.TLSConfig, again.TLSConfig)
	}
	// The sslrootcert alias is accepted and content-addressed: same bytes at a
	// different path map to the same registration key.
	alias := parseMySQLConfig(t, "mysql://root@db.example:3306/app?tls=true&sslrootcert="+caCopy)
	if alias.TLSConfig != first.TLSConfig {
		t.Fatalf("content-identical CA at another path got key %q, want %q", alias.TLSConfig, first.TLSConfig)
	}
	// Both aliases pointing at the same file are accepted when they agree.
	if _, _, err := db.ParseDatabaseURL("mysql://root@db.example:3306/app?tls=true&ssl-ca=" + caOne + "&sslrootcert=" + caOne); err != nil {
		t.Fatalf("same CA through both aliases rejected: %v", err)
	}
	// A different certificate (even at the same path) gets a different key.
	writeTestCA(t, caOne, "NectarPush Test CA One Rotated")
	rotated := parseMySQLConfig(t, "mysql://root@db.example:3306/app?tls=true&ssl-ca="+caOne)
	if rotated.TLSConfig == first.TLSConfig {
		t.Fatalf("different CA reused registration key %q", rotated.TLSConfig)
	}
	if rotated.TLS == nil || rotated.TLS.RootCAs == nil || rotated.TLS.ServerName != "db.example" {
		t.Fatalf("rotated CA did not yield verifying TLS config: %#v", rotated.TLS)
	}
	// The earlier registration (key one) still exists and remains usable.
	reparseFirst, err := mysql.ParseDSN(first.FormatDSN())
	if err != nil || reparseFirst.TLS == nil || reparseFirst.TLSConfig != first.TLSConfig {
		t.Fatalf("old CA registration was overwritten by the rotated certificate: %v", err)
	}

	// Missing / invalid CA files fail without disclosing the file path.
	for _, raw := range []string{
		"mysql://root@db.example/app?tls=true&ssl-ca=" + filepath.Join(dir, "missing.pem"),
		"mysql://root@db.example/app?tls=true&ssl-ca=" + filepath.Join(dir, "not-a-cert.pem"),
	} {
		if raw == "mysql://root@db.example/app?tls=true&ssl-ca="+filepath.Join(dir, "not-a-cert.pem") {
			if err := os.WriteFile(filepath.Join(dir, "not-a-cert.pem"), []byte("not a certificate"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := db.ParseDatabaseURL(raw); err == nil {
			t.Errorf("ParseDatabaseURL(%q) accepted, want rejection", raw)
		} else if strings.Contains(err.Error(), dir) {
			t.Errorf("CA error leaked file path: %v", err)
		}
	}
}

func TestParseDatabaseURLPostgresCA(t *testing.T) {
	clearDatabaseTestEnv(t)
	dir := t.TempDir()
	caPath := filepath.Join(dir, "pg-ca.pem")
	writeTestCA(t, caPath, "NectarPush PG Test CA")
	raw := "postgres://u:pw@pg.example:5432/app?sslmode=verify-full&sslrootcert=" + caPath
	cfg := parsePostgresConfig(t, raw)
	if cfg.TLSConfig == nil || cfg.TLSConfig.RootCAs == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "pg.example" {
		t.Fatalf("sslrootcert did not install a verifying CA pool: %#v", cfg.TLSConfig)
	}
	if len(cfg.Fallbacks) != 0 {
		t.Fatalf("sslrootcert verify-full must not allow fallback: %#v", cfg.Fallbacks)
	}
	// Repairing/tightening: sslrootcert cannot be combined with plaintext.
	if _, _, err := db.ParseDatabaseURL("postgres://u:pw@127.0.0.1:5432/app?sslmode=disable&sslrootcert=" + caPath); err == nil {
		t.Fatal("sslrootcert combined with sslmode=disable accepted")
	}
	// Missing CA errors must not disclose the file path.
	missing := filepath.Join(dir, "missing-ca.pem")
	if _, _, err := db.ParseDatabaseURL("postgres://u:pw@pg.example/app?sslmode=verify-full&sslrootcert=" + missing); err == nil {
		t.Fatal("missing sslrootcert accepted")
	} else if strings.Contains(err.Error(), dir) {
		t.Fatalf("CA error leaked file path: %v", err)
	}
	// Explicit system roots remain allowed in verify-full.
	system := parsePostgresConfig(t, "postgres://u:pw@pg.example/app?sslmode=verify-full&sslrootcert=system")
	if system.TLSConfig == nil || system.TLSConfig.InsecureSkipVerify || system.TLSConfig.ServerName != "pg.example" {
		t.Fatalf("system roots config not verified: %#v", system.TLSConfig)
	}
}

func TestDatabaseIdentity(t *testing.T) {
	clearDatabaseTestEnv(t)

	// Remote identities: canonical engine/host/port/db, default port and
	// loopback aliases normalized, credentials never included.
	pairs := []struct {
		name string
		a, b string
	}{
		{"mysql default port + case + credentials", "mysql://user:pw@db.example/app?tls=true", "mysql://other:different@DB.EXAMPLE.:3306/app?tls=true"},
		{"mysql loopback alias", "mysql://root@localhost/app?tls=false", "mysql://root@127.0.0.1:3306/app?tls=false"},
		{"mysql ipv6 loopback alias", "mysql://root@[::1]:3306/app?tls=false", "mysql://root@127.0.0.1:3306/app?tls=false"},
		{"mysql same endpoint across tls modes", "mysql://root@localhost/app?tls=false", "mysql://root@127.0.0.1:3306/app?tls=true"},
		{"mysql query params that do not change identity", "mysql://root@db.example/app?charset=utf8mb4", "mysql://root@db.example:3306/app?timeout=9s&charset=utf8mb4"},
		{"postgres default port + credentials", "postgres://a:p1@pg.example/db?sslmode=verify-full", "postgresql://b:p2@PG.EXAMPLE.:5432/db?sslmode=verify-full&connect_timeout=9"},
		{"postgres loopback alias", "postgres://u@localhost:5432/db?sslmode=disable", "postgres://u@127.0.0.1/db?sslmode=disable"},
		{"postgres ipv6 loopback alias", "postgres://u@[::1]:5432/db?sslmode=disable", "postgres://u@127.0.0.1/db?sslmode=disable"},
		{"postgres tls and plaintext same endpoint", "postgres://u@pg.example/db?sslmode=verify-full", "postgres://u@pg.example:5432/db?sslmode=verify-full&connect_timeout=12"},
	}
	for _, pair := range pairs {
		t.Run(pair.name, func(t *testing.T) {
			idA, err := db.DatabaseIdentity(pair.a)
			if err != nil {
				t.Fatalf("DatabaseIdentity(%q): %v", pair.a, err)
			}
			idB, err := db.DatabaseIdentity(pair.b)
			if err != nil {
				t.Fatalf("DatabaseIdentity(%q): %v", pair.b, err)
			}
			if idA != idB {
				t.Fatalf("identities differ:\n  %q -> %q\n  %q -> %q", pair.a, idA, pair.b, idB)
			}
			for _, secret := range []string{"user", "pw", "p1", "p2", "different"} {
				if strings.Contains(idA, secret) {
					t.Fatalf("identity leaked credential fragment %q: %q", secret, idA)
				}
			}
			if strings.Contains(idA, "://") && strings.Contains(idA, "@") {
				t.Fatalf("identity contains userinfo: %q", idA)
			}
		})
	}

	distinct := []string{
		"mysql://root@db.example/app?tls=true",
		"mysql://root@db.example/other?tls=true",
		"mysql://root@db.example:3307/app?tls=true",
		"mysql://root@other.example/app?tls=true",
		"mysql://root@127.0.0.1/app?tls=false",
		"mysql://root@127.0.0.2/app?tls=false",
		"postgres://u@pg.example/app?sslmode=verify-full",
		"postgres://u@pg.example/other?sslmode=verify-full",
		"postgres://u@pg.example:5433/app?sslmode=verify-full",
		"postgres://u@other.example/app?sslmode=verify-full",
		"postgres://u@127.0.0.1/app?sslmode=disable",
		"postgres://u@127.0.0.2/app?sslmode=disable",
	}
	seen := map[string]string{}
	for _, raw := range distinct {
		id, err := db.DatabaseIdentity(raw)
		if err != nil {
			t.Fatalf("DatabaseIdentity(%q): %v", raw, err)
		}
		if previous, ok := seen[id]; ok {
			t.Fatalf("distinct databases collided on identity %q: %q and %q", id, previous, raw)
		}
		seen[id] = raw
	}

	// Rejections propagate for empty URL, PG keyword/value strings and unsafe modes.
	for _, bad := range []string{"", "   ", "host=h dbname=d", "mysql://root@127.0.0.1/app", "postgres://u@127.0.0.1/app"} {
		if id, err := db.DatabaseIdentity(bad); err == nil {
			t.Errorf("DatabaseIdentity(%q) = %q, want error", bad, id)
		}
	}

	// SQLite: existing files use device+inode, so symlinks and hardlinks to
	// the same file share one identity; a missing path uses its canonical path
	// with parent symlinks resolved.
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	missingReal := filepath.Join(realDir, "future.db")
	missingLink := filepath.Join(linkDir, "future.db")
	idReal, err := db.DatabaseIdentity(missingReal)
	if err != nil {
		t.Fatalf("identity missing real: %v", err)
	}
	idLink, err := db.DatabaseIdentity(missingLink)
	if err != nil {
		t.Fatalf("identity missing via symlink parent: %v", err)
	}
	idDot, err := db.DatabaseIdentity(filepath.Join(realDir, ".", "future.db"))
	if err != nil {
		t.Fatalf("identity missing dotted: %v", err)
	}
	if idReal != idLink || idReal != idDot {
		t.Fatalf("missing SQLite identities differ: real=%q link=%q dot=%q", idReal, idLink, idDot)
	}
	if strings.HasPrefix(idReal, "sqlite:dev=") {
		t.Fatalf("missing file must not use dev/inode identity: %q", idReal)
	}

	existing := filepath.Join(realDir, "existing.db")
	if err := os.WriteFile(existing, []byte("seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(realDir, "symlink.db")
	if err := os.Symlink(existing, symlink); err != nil {
		t.Fatal(err)
	}
	hardlink := filepath.Join(realDir, "hardlink.db")
	if err := os.Link(existing, hardlink); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(realDir, "other.db")
	if err := os.WriteFile(other, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	idExisting, err := db.DatabaseIdentity(existing)
	if err != nil {
		t.Fatalf("identity existing: %v", err)
	}
	if !strings.HasPrefix(idExisting, "sqlite:dev=") || !strings.Contains(idExisting, ":ino=") {
		t.Fatalf("existing SQLite identity = %q, want dev/inode", idExisting)
	}
	for _, alias := range []string{symlink, hardlink, "file:" + existing, "file:" + symlink} {
		idAlias, err := db.DatabaseIdentity(alias)
		if err != nil {
			t.Fatalf("identity alias %q: %v", alias, err)
		}
		if idAlias != idExisting {
			t.Fatalf("SQLite alias %q identity %q != %q", alias, idAlias, idExisting)
		}
	}
	idOther, err := db.DatabaseIdentity(other)
	if err != nil {
		t.Fatalf("identity other: %v", err)
	}
	if idOther == idExisting {
		t.Fatalf("distinct SQLite files share identity %q", idOther)
	}
	if idMemory, err := db.DatabaseIdentity(":memory:"); err != nil || idMemory != "sqlite::memory:" {
		t.Fatalf(":memory: identity = %q, err=%v", idMemory, err)
	}
	if _, err := db.DatabaseIdentity(realDir); err == nil {
		t.Fatal("directory accepted as SQLite database identity")
	}
}

func directoryEntryNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

func TestOpenSourceReadOnlySQLiteNeverCreatesMissingFile(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")
	handle, _, err := db.OpenSourceReadOnly("file:" + missing)
	if err == nil || handle != nil {
		t.Fatalf("OpenSourceReadOnly(missing) = (%v, err=%v), want error and nil handle", handle, err)
	}
	if !strings.Contains(err.Error(), "source database not found") {
		t.Fatalf("missing SQLite source error = %v, want source database not found", err)
	}
	if entries := directoryEntryNames(t, dir); len(entries) != 0 {
		t.Fatalf("missing source created files: %v", entries)
	}
	// A missing nested directory must not be created either.
	nested := filepath.Join(dir, "nested", "missing.db")
	if handle, _, err := db.OpenSourceReadOnly(nested); err == nil || handle != nil {
		t.Fatalf("OpenSourceReadOnly(nested missing) = (%v, %v), want error", handle, err)
	}
	if entries := directoryEntryNames(t, dir); !reflect.DeepEqual(entries, []string{}) {
		t.Fatalf("nested missing source created files: %v", entries)
	}
	// Empty URL and :memory: are rejected as read-only sources.
	for _, bad := range []string{"", "   ", ":memory:", "file::memory:"} {
		if handle, _, err := db.OpenSourceReadOnly(bad); err == nil || handle != nil {
			t.Errorf("OpenSourceReadOnly(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestOpenSourceReadOnlySQLiteReadsWithoutWriting(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// A path containing a space exercises URI escaping inside OpenSourceReadOnly.
	path := filepath.Join(dir, "source copy.db")
	creator, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open creator sqlite: %v", err)
	}
	if _, err := creator.ExecContext(ctx, `CREATE TABLE probe (id INTEGER PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := creator.ExecContext(ctx, `INSERT INTO probe (id, value) VALUES (1, 'read-only-ok')`); err != nil {
		t.Fatalf("insert row: %v", err)
	}
	if err := creator.Close(); err != nil {
		t.Fatalf("close creator: %v", err)
	}
	before := directoryEntryNames(t, dir)

	for _, raw := range []string{path, "file:" + path} {
		handle, engine, err := db.OpenSourceReadOnly(raw)
		if err != nil {
			t.Fatalf("OpenSourceReadOnly(%q): %v", raw, err)
		}
		if engine != db.EngineSQLite || handle == nil {
			t.Fatalf("OpenSourceReadOnly(%q) engine=%q handle=%v", raw, engine, handle)
		}
		var value string
		if err := handle.QueryRowContext(ctx, `SELECT value FROM probe WHERE id = 1`).Scan(&value); err != nil {
			_ = handle.Close()
			t.Fatalf("read-only select: %v", err)
		}
		if value != "read-only-ok" {
			_ = handle.Close()
			t.Fatalf("read-only select value = %q", value)
		}
		if _, err := handle.ExecContext(ctx, `INSERT INTO probe (id, value) VALUES (2, 'mutated')`); err == nil {
			_ = handle.Close()
			t.Fatal("write through OpenSourceReadOnly unexpectedly succeeded")
		}
		if _, err := handle.ExecContext(ctx, `CREATE TABLE injected (id INTEGER)`); err == nil {
			_ = handle.Close()
			t.Fatal("DDL through OpenSourceReadOnly unexpectedly succeeded")
		}
		if err := handle.Close(); err != nil {
			t.Fatalf("close read-only handle: %v", err)
		}
	}
	after := directoryEntryNames(t, dir)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("read-only source changed directory contents: before=%v after=%v", before, after)
	}
}

func TestOpenDatabaseConfiguresRemotePool(t *testing.T) {
	clearDatabaseTestEnv(t)
	for _, tc := range []struct {
		url    string
		engine db.Engine
	}{
		{"mysql://root@127.0.0.1:3306/app?tls=false", db.EngineMySQL},
		{"postgres://np_admin@127.0.0.1:5432/app?sslmode=disable", db.EnginePostgres},
	} {
		handle, engine, err := db.OpenDatabaseWithEngine(tc.url)
		if err != nil {
			t.Fatalf("OpenDatabaseWithEngine(%s): %v", tc.url, err)
		}
		if engine != tc.engine {
			_ = handle.Close()
			t.Fatalf("engine = %q, want %q", engine, tc.engine)
		}
		if got := handle.Stats().MaxOpenConnections; got != 25 {
			_ = handle.Close()
			t.Fatalf("MaxOpenConnections = %d, want 25", got)
		}
		if got := db.EngineOf(handle); got != tc.engine {
			_ = handle.Close()
			t.Fatalf("EngineOf(handle) = %q, want %q", got, tc.engine)
		}
		if err := handle.Close(); err != nil {
			t.Fatalf("close pool: %v", err)
		}
	}
}

func TestOpenDatabaseRejectsEmptyURLAndDoesNotCreateSQLiteFile(t *testing.T) {
	clearDatabaseTestEnv(t)
	workingDirectory := t.TempDir()
	t.Chdir(workingDirectory)
	if handle, engine, err := db.OpenDatabaseWithEngine(""); err == nil || handle != nil || engine != "" {
		t.Fatalf("OpenDatabaseWithEngine(\"\") = (%v, %q, %v), want refusal", handle, engine, err)
	}
	if handle, engine, err := db.OpenDatabaseWithEngine("   "); err == nil || handle != nil || engine != "" {
		t.Fatalf("OpenDatabaseWithEngine(blank) = (%v, %q, %v), want refusal", handle, engine, err)
	}
	if entries := directoryEntryNames(t, workingDirectory); len(entries) != 0 {
		t.Fatalf("empty URL created files in cwd: %v", entries)
	}
}

func TestSafeDatabaseErrorClassifiesAndRedacts(t *testing.T) {
	clearDatabaseTestEnv(t)
	cases := []struct {
		name     string
		engine   db.Engine
		err      error
		contains string
	}{
		{"tls unknown ca", db.EnginePostgres, errors.New("x509: certificate signed by unknown authority"), "TLS verification failed"},
		{"tls hostname mismatch", db.EngineMySQL, errors.New("x509: certificate is valid for example.com, not db.example"), "TLS verification failed"},
		{"tls handshake against plaintext", db.EngineMySQL, errors.New("tls: first record does not look like a TLS handshake"), "TLS negotiation failed"},
		{"server refuses tls", db.EnginePostgres, errors.New("server refused TLS connection"), "TLS negotiation failed"},
		{"mysql server without tls", db.EngineMySQL, errors.New("TLS requested but server does not support TLS"), "TLS negotiation failed"},
		{"invalid configuration", db.EngineMySQL, errors.New("invalid mysql database URL: unsupported query parameter \"allowFallbackToPlaintext\""), "invalid database configuration"},
		{"empty url", "", errors.New("database URL is empty"), "invalid database configuration"},
		{"mysql authentication", db.EngineMySQL, errors.New("Error 1045 (28000): Access denied for user 'u'@'h' (using password: YES)"), "authentication failed"},
		{"postgres authentication", db.EnginePostgres, errors.New("FATAL: password authentication failed for user \"u\" (SQLSTATE 28P01)"), "authentication failed"},
		{"mysql create table denied", db.EngineMySQL, errors.New("Error 1142 (42000): CREATE command denied to user 'u'@'h' for table 'x'"), "permission denied"},
		{"mysql create database denied", db.EngineMySQL, errors.New("Error 1044 (42000): Access denied for user 'u'@'h' to database 'x'"), "permission denied"},
		{"postgres permission denied", db.EnginePostgres, errors.New("ERROR: permission denied for schema public (SQLSTATE 42501)"), "permission denied"},
		{"postgres must be owner", db.EnginePostgres, errors.New("ERROR: must be owner of table User (SQLSTATE 42501)"), "permission denied"},
		{"sqlite read-only parent directory", db.EngineSQLite, errors.New("read SQLite database path before migration: unable to open database file (14)"), "permission denied"},
		{"sqlite read-only database file", db.EngineSQLite, errors.New("attempt to write a readonly database"), "permission denied"},
		{"connection refused", db.EngineMySQL, errors.New("dial tcp 127.0.0.1:3306: connect: connection refused"), "connection failed"},
		{"missing sqlite source", db.EngineSQLite, errors.New("source database not found"), "source database not found"},
		{"migration failed", db.EngineMySQL, errors.New("migration 12 failed and was rolled back"), "migration failed"},
		{"migration permission", db.EngineMySQL, errors.New("migration 1 failed and was rolled back (category: permission denied): Error 1142"), "permission denied"},
		{"migration partially applied", db.EnginePostgres, errors.New("migration 2 partially applied (statement 3 of 5, category: permission denied)"), "migration partially applied"},
		{"migration recovery", db.EngineMySQL, errors.New("recover interrupted migration: migration 2"), "migration recovery rejected"},
		{"migration history", db.EnginePostgres, errors.New("unknown migration version(s) recorded in _nectarpush_migrations: 99"), "migration history rejected"},
		{"migration checksum", db.EngineMySQL, errors.New("checksum mismatch for migration 3"), "migration history rejected"},
		{"migration commit unknown", db.EngineMySQL, errors.New("migration 4 commit state unknown"), "migration commit state unknown"},
		{"migration rollback failed", db.EnginePostgres, errors.New("migration 4 rollback failed"), "migration rollback failed"},
		{"unique violation", db.EngineSQLite, errors.New("UNIQUE constraint failed: User.username"), "constraint violation"},
		{"deadline", db.EnginePostgres, context.DeadlineExceeded, "connection timed out"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := db.SafeDatabaseError(tc.engine, "open", tc.err)
			if err == nil || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("SafeDatabaseError(%v) = %v, want category containing %q", tc.err, err, tc.contains)
			}
			if strings.Contains(err.Error(), "://") {
				t.Fatalf("safe error leaked a URL: %v", err)
			}
		})
	}

	// Raw driver errors may embed the full URL/credentials; SafeDatabaseError
	// must not wrap or echo them.
	for _, secretErr := range []error{
		fmt.Errorf("error connecting to postgres://admin:super-secret-pw@pg.example:5432/app?sslmode=verify-full: dial tcp: connection refused"),
		fmt.Errorf("Error 1045 (28000): Access denied for user 'root'@'localhost' (using password: YES) password=another-secret"),
	} {
		safe := db.SafeDatabaseError(db.EnginePostgres, "connect", secretErr).Error()
		for _, secret := range []string{"super-secret-pw", "another-secret", "postgres://", "password="} {
			if strings.Contains(safe, secret) {
				t.Fatalf("safe error leaked %q: %q", secret, safe)
			}
		}
	}
	// Empty engine/stage must still produce a readable, credential-free label.
	if got := db.SafeDatabaseError("", "", errors.New("database URL is empty")).Error(); got != "database: invalid database configuration" {
		t.Fatalf("minimal safe error = %q", got)
	}
}

func TestIsUniqueViolation(t *testing.T) {
	if db.IsUniqueViolation(nil) {
		t.Fatal("nil error reported as unique violation")
	}
	if !db.IsUniqueViolation(errors.New("UNIQUE constraint failed: User.username")) {
		t.Fatal("sqlite unique error not recognized")
	}
	if !db.IsUniqueViolation(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"}) {
		t.Fatal("mysql 1062 not recognized")
	}
	if db.IsUniqueViolation(&mysql.MySQLError{Number: 1146, Message: "Table doesn't exist"}) {
		t.Fatal("mysql non-unique error misclassified")
	}
	if !db.IsUniqueViolation(&pgconn.PgError{Code: "23505", Message: "duplicate key value violates unique constraint"}) {
		t.Fatal("postgres 23505 not recognized")
	}
	if db.IsUniqueViolation(&pgconn.PgError{Code: "23503", Message: "foreign key violation"}) {
		t.Fatal("postgres non-unique error misclassified")
	}
	wrapped := fmt.Errorf("insert: %w", &mysql.MySQLError{Number: 1062})
	if !db.IsUniqueViolation(wrapped) {
		t.Fatal("wrapped unique violation not recognized")
	}
}
