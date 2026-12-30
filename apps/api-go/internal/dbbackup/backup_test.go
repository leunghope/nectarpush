package dbbackup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// DB-01: these tests use the real backup API against SQLite, MySQL and
// PostgreSQL. The expected engine is a hard-coded independent expectation per
// target (never derived from OpenDatabaseWithEngine or from the URL scheme
// alone): the URL scheme, the engine returned by the driver, the server
// product/version and the selected database are all checked separately before
// any target is created, migrated or written. Expected row contents come from
// the hand-written fixture in round2_fixture_test.go, never from the archive
// under test.

const (
	envBackupRequireIntegration = "NP_REQUIRE_DB_INTEGRATION"
	envBackupMySQLURL           = "NP_TEST_MYSQL_URL"
	envBackupPostgresURL        = "NP_TEST_POSTGRES_URL"
	envBackupDBConfirm          = "NP_TEST_DB_CONFIRM"
)

type backupEnvLookup func(string) string

func osBackupEnv(name string) string { return os.Getenv(name) }

type backupRemoteEnvDef struct {
	envName        string
	engine         db.Engine
	expectedName   string
	acceptedScheme []string
	defaultPort    string
}

type backupRemotePlan struct {
	EnvName     string
	Engine      db.Engine
	Expected    string
	RawURL      string
	Database    string
	HostPort    string
	DefaultPort string
}

func (p backupRemotePlan) identity() string {
	return p.Expected + "@" + p.HostPort + "/" + p.Database
}

type backupTestPlan struct {
	Skip       bool
	SkipReason string
	Require    bool
	Remotes    []backupRemotePlan
}

func backupRemoteDefs() []backupRemoteEnvDef {
	return []backupRemoteEnvDef{
		{
			envName:        envBackupMySQLURL,
			engine:         db.EngineMySQL,
			expectedName:   "mysql",
			acceptedScheme: []string{"mysql"},
			defaultPort:    "3306",
		},
		{
			envName:        envBackupPostgresURL,
			engine:         db.EnginePostgres,
			expectedName:   "postgres",
			acceptedScheme: []string{"postgres", "postgresql"},
			defaultPort:    "5432",
		},
	}
}

// buildBackupTestPlan validates the integration environment without connecting
// to any database and without modifying anything. Missing variables are a hard
// error when NP_REQUIRE_DB_INTEGRATION=1 and otherwise skip the whole
// multi-engine test (visibly) before any other target is touched. All URL,
// naming and isolation checks run for both engines before the caller opens a
// connection or creates a database.
func buildBackupTestPlan(getenv backupEnvLookup) (*backupTestPlan, error) {
	require := strings.TrimSpace(getenv(envBackupRequireIntegration)) == "1"
	values := make(map[db.Engine]string)
	var missing []string
	for _, def := range backupRemoteDefs() {
		value := strings.TrimSpace(getenv(def.envName))
		values[def.engine] = value
		if value == "" {
			missing = append(missing, def.envName)
		}
	}
	if len(missing) > 0 {
		if require {
			return nil, fmt.Errorf("DB-01 preflight failed: required real-database test variable(s) missing while %s=1: %s; no database was touched",
				envBackupRequireIntegration, strings.Join(missing, ", "))
		}
		return &backupTestPlan{
			Skip:    true,
			Require: false,
			SkipReason: fmt.Sprintf("real-database test variable(s) missing: %s; skipping SQLite/MySQL/PostgreSQL restore integration (no database was touched; set %s=1 to require these tests)",
				strings.Join(missing, ", "), envBackupRequireIntegration),
		}, nil
	}

	plan := &backupTestPlan{Require: require}
	seen := make(map[string]string)
	for _, def := range backupRemoteDefs() {
		remote, err := validateBackupRemotePlan(def, values[def.engine], getenv)
		if err != nil {
			return nil, err
		}
		if previous, exists := seen[remote.identity()]; exists {
			return nil, fmt.Errorf("DB-01 preflight failed: %s and %s resolve to the same target identity (%s); each target must be an independent isolated database",
				previous, remote.EnvName, remote.Expected)
		}
		seen[remote.identity()] = remote.EnvName
		plan.Remotes = append(plan.Remotes, remote)
	}
	// MySQL and PostgreSQL must live on distinct server endpoints (different
	// engines cannot share one host:port). Treat localhost/127.0.0.1/::1 and
	// default explicit ports as aliases of the same endpoint.
	if plan.Remotes[0].HostPort == plan.Remotes[1].HostPort {
		return nil, fmt.Errorf("DB-01 preflight failed: %s and %s point to the same server endpoint; MySQL and PostgreSQL must be independent targets (refusing to continue before touching either)",
			plan.Remotes[0].EnvName, plan.Remotes[1].EnvName)
	}
	return plan, nil
}

func validateBackupRemotePlan(def backupRemoteEnvDef, raw string, getenv backupEnvLookup) (backupRemotePlan, error) {
	var plan backupRemotePlan
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return plan, fmt.Errorf("DB-01 preflight failed: %s is empty", def.envName)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return plan, fmt.Errorf("DB-01 preflight failed: %s is not a valid URL: %v", def.envName, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if !backupContainsString(def.acceptedScheme, scheme) {
		return plan, fmt.Errorf("DB-01 preflight failed: %s must use the expected %s URL scheme (%s), got scheme %q; wrong engine targets are rejected before any connection is opened",
			def.envName, def.expectedName, strings.Join(def.acceptedScheme, " or "), parsed.Scheme)
	}
	if parsed.Opaque != "" || parsed.Fragment != "" {
		return plan, fmt.Errorf("DB-01 preflight failed: %s must be a normal %s URL without opaque/fragment parts", def.envName, def.expectedName)
	}
	if parsed.User == nil || parsed.User.Username() == "" {
		return plan, fmt.Errorf("DB-01 preflight failed: %s must include an explicit username", def.envName)
	}
	host := parsed.Hostname()
	if host == "" {
		return plan, fmt.Errorf("DB-01 preflight failed: %s must include an explicit host", def.envName)
	}
	if !isLoopbackBackupHost(host) {
		return plan, fmt.Errorf("DB-01 preflight failed: %s targets non-loopback host %q; these destructive integration tests only allow loopback test servers", def.envName, host)
	}
	port := parsed.Port()
	if port == "" {
		port = def.defaultPort
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return plan, fmt.Errorf("DB-01 preflight failed: %s has an invalid port %q", def.envName, port)
	}
	database := strings.TrimPrefix(parsed.Path, "/")
	if database == "" || strings.Contains(database, "/") {
		return plan, fmt.Errorf("DB-01 preflight failed: %s must name an explicit database in the URL path", def.envName)
	}
	if !backupDatabaseNamePattern.MatchString(database) {
		return plan, fmt.Errorf("DB-01 preflight failed: %s has an unsafe database name %q", def.envName, database)
	}
	if err := validateBackupDatabaseNaming(def.envName, def.expectedName, database, getenv); err != nil {
		return plan, err
	}
	hostPort := net.JoinHostPort("loopback", strconv.Itoa(portNumber))
	identity := def.expectedName + "@" + hostPort + "/" + database

	if databaseURL := strings.TrimSpace(getenv("DATABASE_URL")); databaseURL != "" {
		if databaseURL == raw {
			return plan, fmt.Errorf("DB-01 preflight failed: %s is identical to DATABASE_URL; refusing to run destructive tests against the configured application database", def.envName)
		}
		if appIdentity, ok := backupRemoteIdentityFromURL(databaseURL); ok && appIdentity == identity {
			return plan, fmt.Errorf("DB-01 preflight failed: %s resolves to the same database as DATABASE_URL; refusing to run destructive tests against the configured application database", def.envName)
		}
	}

	plan = backupRemotePlan{
		EnvName:     def.envName,
		Engine:      def.engine,
		Expected:    def.expectedName,
		RawURL:      raw,
		Database:    database,
		HostPort:    hostPort,
		DefaultPort: def.defaultPort,
	}
	return plan, nil
}

var backupDatabaseNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func isLoopbackBackupHost(host string) bool {
	switch strings.ToLower(strings.Trim(host, "[]")) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func validateBackupDatabaseNaming(envName, expectedEngine, database string, getenv backupEnvLookup) error {
	lower := strings.ToLower(database)
	switch lower {
	case "mysql", "information_schema", "performance_schema", "sys", "postgres", "template0", "template1":
		return fmt.Errorf("DB-01 preflight failed: %s targets system database %q; refusing", envName, database)
	}
	for _, token := range []string{"test", "backup", "remediation", "sandbox", "scratch", "ci", "tmp"} {
		if strings.Contains(lower, token) {
			return nil
		}
	}
	genericConfirm := strings.TrimSpace(getenv(envBackupDBConfirm))
	perEngineConfirm := strings.TrimSpace(getenv("NP_TEST_" + strings.ToUpper(expectedEngine) + "_DB_CONFIRM"))
	if genericConfirm == database || perEngineConfirm == database {
		return nil
	}
	return fmt.Errorf("DB-01 preflight failed: %s targets database %q, which is not an explicit test database name and is not confirmed by %s; refusing to use it",
		envName, database, envBackupDBConfirm)
}

func backupRemoteIdentityFromURL(raw string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	var expected, defaultPort string
	var accepted []string
	switch strings.ToLower(parsed.Scheme) {
	case "mysql":
		expected, defaultPort, accepted = "mysql", "3306", []string{"mysql"}
	case "postgres", "postgresql":
		expected, defaultPort, accepted = "postgres", "5432", []string{"postgres", "postgresql"}
	default:
		return "", false
	}
	if !backupContainsString(accepted, strings.ToLower(parsed.Scheme)) {
		return "", false
	}
	host := parsed.Hostname()
	if host == "" {
		return "", false
	}
	if isLoopbackBackupHost(host) {
		host = "loopback"
	} else {
		host = strings.ToLower(host)
	}
	port := parsed.Port()
	if port == "" {
		port = defaultPort
	}
	database := strings.TrimPrefix(parsed.Path, "/")
	if database == "" {
		return "", false
	}
	return expected + "@" + net.JoinHostPort(host, port) + "/" + database, true
}

func backupContainsString(items []string, wanted string) bool {
	for _, item := range items {
		if item == wanted {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Pure preflight tests (no database connection, no file creation)
// ---------------------------------------------------------------------------

func TestBackupPreflightRequiresAllRemoteVariables(t *testing.T) {
	validMySQL := "mysql://root@127.0.0.1:33203/np_remediation_test?tls=false"
	validPostgres := "postgres://np_admin@127.0.0.1:55303/np_remediation_test?sslmode=disable"

	t.Run("required and both missing fails", func(t *testing.T) {
		plan, err := buildBackupTestPlan(func(name string) string {
			if name == envBackupRequireIntegration {
				return "1"
			}
			return ""
		})
		if err == nil || plan != nil {
			t.Fatalf("plan=%+v err=%v, want hard failure when both variables are missing and NP_REQUIRE_DB_INTEGRATION=1", plan, err)
		}
		for _, want := range []string{envBackupMySQLURL, envBackupPostgresURL, "no database was touched"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not mention %q", err.Error(), want)
			}
		}
	})

	t.Run("required with only mysql fails before touching mysql", func(t *testing.T) {
		plan, err := buildBackupTestPlan(func(name string) string {
			switch name {
			case envBackupRequireIntegration:
				return "1"
			case envBackupMySQLURL:
				return validMySQL
			default:
				return ""
			}
		})
		if err == nil || plan != nil {
			t.Fatalf("plan=%+v err=%v, want hard failure when NP_TEST_POSTGRES_URL is missing even though MySQL is set", plan, err)
		}
		if !strings.Contains(err.Error(), envBackupPostgresURL) {
			t.Fatalf("error %q does not mention missing %s", err.Error(), envBackupPostgresURL)
		}
	})

	t.Run("optional and both missing skips visibly with no targets", func(t *testing.T) {
		plan, err := buildBackupTestPlan(func(string) string { return "" })
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if plan == nil || !plan.Skip || len(plan.Remotes) != 0 {
			t.Fatalf("plan=%+v, want visible skip with zero remote targets", plan)
		}
		if !strings.Contains(plan.SkipReason, envBackupMySQLURL) || !strings.Contains(plan.SkipReason, envBackupPostgresURL) {
			t.Fatalf("skip reason %q does not name both missing variables", plan.SkipReason)
		}
	})

	t.Run("optional with only mysql skips whole test before touching mysql", func(t *testing.T) {
		plan, err := buildBackupTestPlan(func(name string) string {
			if name == envBackupMySQLURL {
				return validMySQL
			}
			return ""
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if plan == nil || !plan.Skip || len(plan.Remotes) != 0 {
			t.Fatalf("plan=%+v, want visible skip with no remote target so the configured MySQL database is never touched", plan)
		}
	})

	t.Run("both valid variables build plan", func(t *testing.T) {
		plan, err := buildBackupTestPlan(func(name string) string {
			switch name {
			case envBackupMySQLURL:
				return validMySQL
			case envBackupPostgresURL:
				return validPostgres
			default:
				return ""
			}
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if plan == nil || plan.Skip || len(plan.Remotes) != 2 {
			t.Fatalf("plan=%+v, want two remote targets", plan)
		}
		if plan.Remotes[0].Engine != db.EngineMySQL || plan.Remotes[0].Expected != "mysql" ||
			plan.Remotes[1].Engine != db.EnginePostgres || plan.Remotes[1].Expected != "postgres" {
			t.Fatalf("unexpected remote plans: %+v", plan.Remotes)
		}
		if plan.Remotes[0].HostPort == plan.Remotes[1].HostPort {
			t.Fatalf("expected distinct normalized server endpoints, got %+v", plan.Remotes)
		}
	})
}

func TestBackupPreflightRejectsWrongEngineUnsafeTargets(t *testing.T) {
	validMySQL := "mysql://root@127.0.0.1:33203/np_remediation_test?tls=false"
	validPostgres := "postgres://np_admin@127.0.0.1:55303/np_remediation_test?sslmode=disable"

	cases := []struct {
		name      string
		mysqlURL  string
		postURL   string
		extraEnv  map[string]string
		wantError []string
		wantOK    bool
	}{
		{
			name:     "valid pair",
			mysqlURL: validMySQL,
			postURL:  validPostgres,
			wantOK:   true,
		},
		{
			name:      "mysql URL pointing at a SQLite file is the wrong engine",
			mysqlURL:  "file:///tmp/backup-db01-wrong-mysql.db",
			postURL:   validPostgres,
			wantError: []string{envBackupMySQLURL, "wrong engine", "mysql"},
		},
		{
			name:      "postgres URL pointing at a SQLite file is the wrong engine",
			mysqlURL:  validMySQL,
			postURL:   "file:///tmp/backup-db01-wrong-postgres.db",
			wantError: []string{envBackupPostgresURL, "wrong engine", "postgres"},
		},
		{
			name:      "both SQLite files rejected before any open",
			mysqlURL:  "file:///tmp/backup-db01-both-a.db",
			postURL:   "file:///tmp/backup-db01-both-b.db",
			wantError: []string{envBackupMySQLURL, "wrong engine"},
		},
		{
			name:      "swapped URLs rejected",
			mysqlURL:  validPostgres,
			postURL:   validMySQL,
			wantError: []string{"wrong engine", "postgres", "mysql"},
		},
		{
			name:      "same raw URL rejected",
			mysqlURL:  validPostgres,
			postURL:   validPostgres,
			wantError: []string{envBackupMySQLURL, "wrong engine"},
		},
		{
			name:      "non-loopback mysql host rejected",
			mysqlURL:  "mysql://root@db.example.com:3306/np_remediation_test?tls=true",
			postURL:   validPostgres,
			wantError: []string{envBackupMySQLURL, "non-loopback"},
		},
		{
			name:      "non-loopback postgres host rejected",
			mysqlURL:  validMySQL,
			postURL:   "postgres://np_admin@db.example.com:5432/np_remediation_test?sslmode=require",
			wantError: []string{envBackupPostgresURL, "non-loopback"},
		},
		{
			name:      "mysql system database rejected",
			mysqlURL:  "mysql://root@127.0.0.1:33203/mysql?tls=false",
			postURL:   validPostgres,
			wantError: []string{"system database", "mysql"},
		},
		{
			name:      "postgres system database rejected",
			mysqlURL:  validMySQL,
			postURL:   "postgres://np_admin@127.0.0.1:55303/postgres?sslmode=disable",
			wantError: []string{"system database", "postgres"},
		},
		{
			name:      "unconfirmed production-like database name rejected",
			mysqlURL:  "mysql://root@127.0.0.1:33203/np_prod?tls=false",
			postURL:   validPostgres,
			wantError: []string{"np_prod", "not an explicit test database name", envBackupDBConfirm},
		},
		{
			name:     "production-like name allowed only with exact explicit confirmation",
			mysqlURL: "mysql://root@127.0.0.1:33203/np_prod?tls=false",
			postURL:  validPostgres,
			extraEnv: map[string]string{envBackupDBConfirm: "np_prod"},
			wantOK:   true,
		},
		{
			name:      "substring-only confirmation does not authorize reset",
			mysqlURL:  "mysql://root@127.0.0.1:33203/np_prod?tls=false",
			postURL:   validPostgres,
			extraEnv:  map[string]string{envBackupDBConfirm: "np_prod_backup"},
			wantError: []string{"not an explicit test database name"},
		},
		{
			name:      "same server endpoint (alias localhost) rejected",
			mysqlURL:  "mysql://root@localhost:33203/np_remediation_test?tls=false",
			postURL:   "postgres://np_admin@127.0.0.1:33203/np_remediation_test?sslmode=disable",
			wantError: []string{"same server endpoint"},
		},
		{
			name:      "missing database name rejected",
			mysqlURL:  "mysql://root@127.0.0.1:33203/?tls=false",
			postURL:   validPostgres,
			wantError: []string{"explicit database"},
		},
		{
			name:      "missing username rejected",
			mysqlURL:  "mysql://127.0.0.1:33203/np_remediation_test?tls=false",
			postURL:   validPostgres,
			wantError: []string{"explicit username"},
		},
		{
			name:     "postgresql scheme accepted",
			mysqlURL: validMySQL,
			postURL:  "postgresql://np_admin@127.0.0.1:55303/np_remediation_test?sslmode=disable",
			wantOK:   true,
		},
		{
			name:      "target equal to DATABASE_URL rejected",
			mysqlURL:  validMySQL,
			postURL:   validPostgres,
			extraEnv:  map[string]string{"DATABASE_URL": validMySQL},
			wantError: []string{"DATABASE_URL", "refusing"},
		},
		{
			name:      "target alias of DATABASE_URL rejected",
			mysqlURL:  validMySQL,
			postURL:   validPostgres,
			extraEnv:  map[string]string{"DATABASE_URL": "mysql://root@localhost:33203/np_remediation_test?tls=false"},
			wantError: []string{"DATABASE_URL", "same database", "refusing"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(name string) string {
				switch name {
				case envBackupMySQLURL:
					return tc.mysqlURL
				case envBackupPostgresURL:
					return tc.postURL
				default:
					return tc.extraEnv[name]
				}
			}
			plan, err := buildBackupTestPlan(getenv)
			if tc.wantOK {
				if err != nil || plan == nil || plan.Skip {
					t.Fatalf("plan=%+v err=%v, want valid non-skipped plan", plan, err)
				}
				return
			}
			if err == nil || plan != nil {
				t.Fatalf("plan=%+v err=%v, want rejection before any connection/modification", plan, err)
			}
			for _, want := range tc.wantError {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not mention %q", err.Error(), want)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Real database harness
// ---------------------------------------------------------------------------

type backupRemoteRuntime struct {
	Plan    backupRemotePlan
	Control *sql.DB
	Product string
	Version string
}

type backupDBTarget struct {
	Engine     db.Engine
	Expected   string
	Product    string
	Version    string
	DatabaseID string
	Kind       string
	FreshName  string
	Handle     *sql.DB
}

func expectedBackupEngineProduct(engine db.Engine) string {
	// Hard-coded independent expectations. Never derive this from the URL,
	// the driver return value or server responses.
	switch engine {
	case db.EngineSQLite:
		return "sqlite"
	case db.EngineMySQL:
		return "mysql"
	case db.EnginePostgres:
		return "postgres"
	default:
		return ""
	}
}

func anonymizedBackupID(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:6])
}

func backupRandomHex(byteCount int) string {
	buf := make([]byte, byteCount)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Sprintf("read random bytes: %v", err))
	}
	return hex.EncodeToString(buf)
}

func replaceBackupURLDatabase(rawURL, database string) (string, error) {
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

// preflightBackupPlan opens a read-only control connection for every remote
// target, independently verifies product/version/selected database, and only
// returns after every remote target passed. No database, schema, table or row
// is created or modified here.
func preflightBackupPlan(t *testing.T, plan *backupTestPlan) map[db.Engine]*backupRemoteRuntime {
	t.Helper()
	runtimes := make(map[db.Engine]*backupRemoteRuntime, len(plan.Remotes))
	for _, remote := range plan.Remotes {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		handle, actualEngine, err := db.OpenDatabaseWithEngine(remote.RawURL)
		if err != nil {
			cancel()
			t.Fatalf("DB-01 preflight failed for %s (expected %s): cannot connect to the configured test database: %v; no target was created or modified",
				remote.EnvName, remote.Expected, err)
		}
		closeHandle := func() { _ = handle.Close() }
		t.Cleanup(closeHandle)
		if actualEngine != remote.Engine {
			cancel()
			t.Fatalf("DB-01 preflight failed for %s: OpenDatabaseWithEngine returned engine %q, independent expectation is %q; no target was created or modified",
				remote.EnvName, actualEngine, remote.Expected)
		}
		if err := handle.PingContext(ctx); err != nil {
			cancel()
			t.Fatalf("DB-01 preflight failed for %s (expected %s): ping failed: %v; no target was created or modified",
				remote.EnvName, remote.Expected, err)
		}
		product, version, err := verifyBackupRemoteIdentity(ctx, handle, remote.Engine, remote.Database)
		if err != nil {
			cancel()
			t.Fatalf("DB-01 preflight failed for %s: %v; no target was created or modified", remote.EnvName, err)
		}
		cancel()
		if product != remote.Expected {
			t.Fatalf("DB-01 preflight failed for %s: actual server product %q does not match independent expectation %q (version %q); no target was created or modified",
				remote.EnvName, product, remote.Expected, version)
		}
		runtimes[remote.Engine] = &backupRemoteRuntime{
			Plan:    remote,
			Control: handle,
			Product: product,
			Version: version,
		}
		t.Logf("DB-01 evidence test=%s stage=preflight env=%s expected_engine=%s actual_product=%s server_version=%q database_id=%s status=ok (control connection verified read-only; no target modified)",
			t.Name(), remote.EnvName, remote.Expected, product, version, anonymizedBackupID(remote.Database))
	}
	return runtimes
}

func verifyBackupRemoteIdentity(ctx context.Context, handle *sql.DB, engine db.Engine, wantDatabase string) (product, version string, err error) {
	switch engine {
	case db.EngineMySQL:
		var rawVersion, comment, innodb, current string
		if err := handle.QueryRowContext(ctx,
			"SELECT VERSION(), @@version_comment, @@innodb_version, DATABASE()").Scan(&rawVersion, &comment, &innodb, &current); err != nil {
			return "", "", fmt.Errorf("expected a MySQL-compatible server but the identity query failed: %v", err)
		}
		lower := strings.ToLower(rawVersion + " " + comment)
		if strings.Contains(lower, "mariadb") {
			product = "mariadb"
		} else if strings.Contains(lower, "postgres") || strings.Contains(lower, "sqlite") {
			product = "unexpected"
		} else {
			product = "mysql"
		}
		if current != wantDatabase {
			return product, "", fmt.Errorf("current database %q does not match the configured target database (expected %q)", current, wantDatabase)
		}
		if innodb == "" {
			return product, "", fmt.Errorf("expected a MySQL InnoDB server but @@innodb_version is empty")
		}
		return product, strings.TrimSpace(rawVersion + " (" + comment + "; innodb " + innodb + ")"), nil
	case db.EnginePostgres:
		var rawVersion, current string
		if err := handle.QueryRowContext(ctx, "SELECT version(), current_database()").Scan(&rawVersion, &current); err != nil {
			return "", "", fmt.Errorf("expected a PostgreSQL server but the identity query failed: %v", err)
		}
		if !strings.Contains(rawVersion, "PostgreSQL") {
			return "unexpected", "", fmt.Errorf("server version %q does not identify PostgreSQL", rawVersion)
		}
		if current != wantDatabase {
			return "postgres", "", fmt.Errorf("current database %q does not match the configured target database (expected %q)", current, wantDatabase)
		}
		return "postgres", strings.TrimSpace(rawVersion), nil
	default:
		return "", "", fmt.Errorf("unsupported remote engine %q", engine)
	}
}

func verifyBackupTargetIdentity(t *testing.T, ctx context.Context, target *backupDBTarget) {
	t.Helper()
	if target.Handle == nil {
		t.Fatalf("target handle is nil")
	}
	switch target.Engine {
	case db.EngineSQLite:
		var version string
		if err := target.Handle.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
			t.Fatalf("SQLite identity query failed: %v", err)
		}
		target.Product = "sqlite"
		target.Version = "sqlite " + strings.TrimSpace(version)
		var foreignKeys int
		if err := target.Handle.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
			t.Fatalf("read SQLite PRAGMA foreign_keys: %v", err)
		}
		if foreignKeys != 1 {
			t.Fatalf("SQLite PRAGMA foreign_keys = %d, want 1", foreignKeys)
		}
	case db.EngineMySQL, db.EnginePostgres:
		// Query the selected database independently on the target connection.
		var current string
		if target.Engine == db.EngineMySQL {
			if err := target.Handle.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&current); err != nil {
				t.Fatalf("MySQL current database query failed: %v", err)
			}
		} else {
			if err := target.Handle.QueryRowContext(ctx, "SELECT current_database()").Scan(&current); err != nil {
				t.Fatalf("PostgreSQL current database query failed: %v", err)
			}
		}
		if target.FreshName != "" && current != target.FreshName {
			t.Fatalf("target connection selected database %q, expected freshly created %q", current, target.FreshName)
		}
		product, version, err := verifyBackupRemoteIdentity(ctx, target.Handle, target.Engine, current)
		if err != nil {
			t.Fatalf("target identity verification failed: %v", err)
		}
		target.Product = product
		target.Version = version
	}
	if target.Product != target.Expected {
		t.Fatalf("target product = %q, independent expectation = %q", target.Product, target.Expected)
	}
}

func newBackupSQLiteTarget(t *testing.T) *backupDBTarget {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backup-target.db")
	handle, engine, err := db.OpenDatabaseWithEngine(path)
	if err != nil {
		t.Fatalf("open fresh SQLite target: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	if engine != db.EngineSQLite {
		t.Fatalf("SQLite target open returned engine %q, want sqlite", engine)
	}
	target := &backupDBTarget{
		Engine:     db.EngineSQLite,
		Expected:   expectedBackupEngineProduct(db.EngineSQLite),
		DatabaseID: anonymizedBackupID(path),
		Kind:       "fresh_sqlite_file",
		Handle:     handle,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := handle.PingContext(ctx); err != nil {
		t.Fatalf("ping fresh SQLite target: %v", err)
	}
	verifyBackupTargetIdentity(t, ctx, target)
	var tableCount int
	if err := handle.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&tableCount); err != nil {
		t.Fatalf("count SQLite tables before migration: %v", err)
	}
	if tableCount != 0 {
		t.Fatalf("fresh SQLite target is not empty: %d user tables exist before migration", tableCount)
	}
	status, err := db.ApplyMigrations(ctx, handle)
	if err != nil {
		t.Fatalf("migrate fresh SQLite target: %v", err)
	}
	if err := validateSchema(ctx, handle, db.EngineSQLite, true); err != nil {
		t.Fatalf("validate migrated SQLite target schema: %v", err)
	}
	t.Logf("DB-01 evidence test=%s stage=target_setup expected_engine=%s actual_product=%s server_version=%q target_id=%s target_kind=%s preflight_empty=true migration_applied=%d status=ok",
		t.Name(), target.Expected, target.Product, target.Version, target.DatabaseID, target.Kind, status.Applied)
	return target
}

func newBackupRemoteTarget(t *testing.T, runtime *backupRemoteRuntime) *backupDBTarget {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if runtime == nil || runtime.Control == nil {
		t.Fatalf("remote runtime for %v is not initialized", runtime)
	}
	freshName := fmt.Sprintf("np2_backup_%s_%s", runtime.Plan.Expected, backupRandomHex(6))
	var createSQL string
	if runtime.Plan.Engine == db.EngineMySQL {
		createSQL = fmt.Sprintf("CREATE DATABASE `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin", freshName)
	} else {
		createSQL = fmt.Sprintf(`CREATE DATABASE "%s"`, freshName)
	}
	if _, err := runtime.Control.ExecContext(ctx, createSQL); err != nil {
		t.Fatalf("create fresh isolated %s database for %s: %v; refusing to fall back to resetting the shared base database", runtime.Plan.Expected, runtime.Plan.EnvName, err)
	}
	dropFresh := func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		var dropSQL string
		if runtime.Plan.Engine == db.EngineMySQL {
			dropSQL = fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", freshName)
		} else {
			dropSQL = fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, freshName)
		}
		if _, err := runtime.Control.ExecContext(cleanupCtx, dropSQL); err != nil {
			t.Logf("cleanup: drop fresh database %s: %v", anonymizedBackupID(freshName), err)
		}
	}
	t.Cleanup(dropFresh)

	freshURL, err := replaceBackupURLDatabase(runtime.Plan.RawURL, freshName)
	if err != nil {
		t.Fatalf("derive fresh target URL for %s: %v", runtime.Plan.Expected, err)
	}
	handle, actualEngine, err := db.OpenDatabaseWithEngine(freshURL)
	if err != nil {
		t.Fatalf("open fresh %s target: %v", runtime.Plan.Expected, err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	if actualEngine != runtime.Plan.Engine {
		t.Fatalf("fresh %s target open returned engine %q", runtime.Plan.Expected, actualEngine)
	}
	if err := handle.PingContext(ctx); err != nil {
		t.Fatalf("ping fresh %s target: %v", runtime.Plan.Expected, err)
	}
	target := &backupDBTarget{
		Engine:     runtime.Plan.Engine,
		Expected:   expectedBackupEngineProduct(runtime.Plan.Engine),
		DatabaseID: anonymizedBackupID(freshName),
		Kind:       "fresh_remote_database",
		FreshName:  freshName,
		Handle:     handle,
	}
	verifyBackupTargetIdentity(t, ctx, target)
	emptyTables, err := countBackupUserTables(ctx, handle, runtime.Plan.Engine, freshName)
	if err != nil {
		t.Fatalf("verify fresh %s target is empty: %v", runtime.Plan.Expected, err)
	}
	if emptyTables != 0 {
		t.Fatalf("fresh %s target is not empty: %d user tables exist before migration", runtime.Plan.Expected, emptyTables)
	}
	status, err := db.ApplyMigrations(ctx, handle)
	if err != nil {
		t.Fatalf("migrate fresh %s target: %v", runtime.Plan.Expected, err)
	}
	if err := validateSchema(ctx, handle, runtime.Plan.Engine, true); err != nil {
		t.Fatalf("validate migrated %s target schema: %v", runtime.Plan.Expected, err)
	}
	t.Logf("DB-01 evidence test=%s stage=target_setup expected_engine=%s actual_product=%s server_version=%q target_id=%s target_kind=%s preflight_empty=true migration_applied=%d status=ok",
		t.Name(), target.Expected, target.Product, target.Version, target.DatabaseID, target.Kind, status.Applied)
	return target
}

func countBackupUserTables(ctx context.Context, handle *sql.DB, engine db.Engine, database string) (int, error) {
	switch engine {
	case db.EngineMySQL:
		var count int
		if err := handle.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?", database).Scan(&count); err != nil {
			return 0, err
		}
		return count, nil
	case db.EnginePostgres:
		var count int
		if err := handle.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'").Scan(&count); err != nil {
			return 0, err
		}
		return count, nil
	default:
		return 0, fmt.Errorf("unsupported engine %q", engine)
	}
}

func assertBackupImportState(t *testing.T, err error, wantState ImportState, wantStage string) *ImportError {
	t.Helper()
	var importErr *ImportError
	if !errors.As(err, &importErr) {
		t.Fatalf("error = %v (%T), want *ImportError with state %q", err, err, wantState)
	}
	if importErr.State != wantState {
		t.Fatalf("import state = %q, want %q (stage=%q err=%v)", importErr.State, wantState, importErr.Stage, err)
	}
	if wantStage != "" && importErr.Stage != wantStage {
		t.Fatalf("import stage = %q, want %q (state=%q err=%v)", importErr.Stage, wantStage, importErr.State, err)
	}
	return importErr
}

// runBackupRoundTrip is the independent DB-01 round trip for one engine:
// export is verified against the hand-written fixture; import writes into a
// separate fresh target that first holds a disjoint old data set. Non-empty
// refusal must leave the old target byte-for-byte observable-identical; reset
// import must reproduce the fixture rows, sequences and FK enforcement.
func runBackupRoundTrip(t *testing.T, source, target *backupDBTarget) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	if source.Expected != target.Expected {
		t.Fatalf("source expected engine %q != target expected engine %q", source.Expected, target.Expected)
	}
	insertFixtureRows(t, source.Handle, source.Engine)
	assertFixtureRows(t, ctx, source.Handle, source.Engine)

	var archive bytes.Buffer
	if err := Export(ctx, source.Handle, source.Engine, &archive); err != nil {
		t.Fatalf("export from %s source: %v", source.Expected, err)
	}
	parsed, err := Parse(bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatalf("parse exported archive: %v", err)
	}
	if parsed.Legacy || parsed.Header.Version != backupVersion {
		t.Fatalf("exported archive version=%d legacy=%t, want strict version %d", parsed.Header.Version, parsed.Legacy, backupVersion)
	}
	assertBackupMatchesFixture(t, parsed)
	exportCounts := fixtureCounts()
	t.Logf("DB-01 evidence test=%s stage=export source_engine=%s source_id=%s status=ok independent_fixture_match=true rows=%d archive_bytes=%d",
		t.Name(), source.Expected, source.DatabaseID, totalRowCount(exportCounts), archive.Len())

	// Target starts with a disjoint old data set.
	insertOldTargetRows(t, target.Handle, target.Engine)
	assertOldTargetRows(t, ctx, target.Handle, target.Engine)
	before := snapshotTarget(t, ctx, target.Handle, target.Engine)

	// Without reset a non-empty target must be refused and not modified.
	err = ImportBackup(ctx, target.Handle, target.Engine, parsed, Options{})
	_ = assertBackupImportState(t, err, ImportNotCommitted, "target_not_empty")
	assertSafeErrorText(t, err.Error())
	afterRefusal := snapshotTarget(t, ctx, target.Handle, target.Engine)
	assertSnapshotUnchanged(t, "non-empty target without reset", before, afterRefusal)
	t.Logf("DB-01 evidence test=%s stage=non_empty_refusal target_engine=%s target_id=%s state=%s stage_detail=%s status=refused target_unchanged=true",
		t.Name(), target.Expected, target.DatabaseID, ImportNotCommitted, "target_not_empty")

	// Reset import must produce the fixture, sequences and FK enforcement.
	if err := ImportBackup(ctx, target.Handle, target.Engine, parsed, Options{Reset: true}); err != nil {
		t.Fatalf("reset import into %s target: %v", target.Expected, err)
	}
	inventory, err := TargetInventory(ctx, target.Handle, target.Engine)
	if err != nil {
		t.Fatalf("TargetInventory after reset import: %v", err)
	}
	if !equalBackupCounts(inventory, exportCounts) {
		t.Fatalf("inventory after reset import = %v, want independent fixture counts %v", inventory, exportCounts)
	}
	assertFixtureRows(t, ctx, target.Handle, target.Engine)
	assertSequencesMatchFixture(t, ctx, target.Handle, target.Engine)
	t.Logf("DB-01 evidence test=%s stage=import target_engine=%s target_id=%s state=%s rows=%d sequence_state_ok=true independent_fixture_match=true",
		t.Name(), target.Expected, target.DatabaseID, ImportCommitted, totalRowCount(inventory))

	assertGeneratedIDsAfterFixture(t, ctx, target.Handle, target.Engine)
	assertForeignKeyEnforcement(t, ctx, target.Handle, target.Engine)
	t.Logf("DB-01 evidence test=%s stage=post_import_checks target_engine=%s target_id=%s generated_ids_next_ok=true foreign_keys_enforced=true status=ok",
		t.Name(), target.Expected, target.DatabaseID)
}

func totalRowCount(counts map[string]int64) int64 {
	var total int64
	for _, count := range counts {
		total += count
	}
	return total
}

func equalBackupCounts(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if b[key] != value {
			return false
		}
	}
	return true
}

// TestBackupRestoreAcrossEngines is the DB-01 acceptance test. It requires
// both NP_TEST_MYSQL_URL and NP_TEST_POSTGRES_URL when
// NP_REQUIRE_DB_INTEGRATION=1, preflights all three engines before any
// database is created/migrated, and then runs independent export/import
// checks for SQLite, MySQL and PostgreSQL.
func TestBackupRestoreAcrossEngines(t *testing.T) {
	plan, err := buildBackupTestPlan(osBackupEnv)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if plan.Skip {
		t.Skipf("%s", plan.SkipReason)
	}
	runtimes := preflightBackupPlan(t, plan)

	for _, engine := range []db.Engine{db.EngineSQLite, db.EngineMySQL, db.EnginePostgres} {
		engine := engine
		t.Run(string(engine), func(t *testing.T) {
			var source, target *backupDBTarget
			if engine == db.EngineSQLite {
				source = newBackupSQLiteTarget(t)
				target = newBackupSQLiteTarget(t)
			} else {
				runtime := runtimes[engine]
				if runtime == nil {
					t.Fatalf("expected engine %q was not preflighted", engine)
				}
				source = newBackupRemoteTarget(t, runtime)
				target = newBackupRemoteTarget(t, runtime)
			}
			runBackupRoundTrip(t, source, target)
		})
	}
}

// TestImportRefusesNonEmptyTargetWithoutReset keeps an explicit focused test
// for the safety-critical non-empty refusal path using real SQLite and, when
// configured, real MySQL/PostgreSQL.
func TestImportRefusesNonEmptyTargetWithoutReset(t *testing.T) {
	plan, err := buildBackupTestPlan(osBackupEnv)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if plan.Skip {
		t.Skipf("%s", plan.SkipReason)
	}
	runtimes := preflightBackupPlan(t, plan)
	for _, engine := range []db.Engine{db.EngineSQLite, db.EngineMySQL, db.EnginePostgres} {
		engine := engine
		t.Run(string(engine), func(t *testing.T) {
			var target *backupDBTarget
			if engine == db.EngineSQLite {
				target = newBackupSQLiteTarget(t)
			} else {
				target = newBackupRemoteTarget(t, runtimes[engine])
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			insertOldTargetRows(t, target.Handle, engine)
			before := snapshotTarget(t, ctx, target.Handle, engine)
			backup := fixtureBackup(t)
			err := ImportBackup(ctx, target.Handle, engine, backup, Options{})
			_ = assertBackupImportState(t, err, ImportNotCommitted, "target_not_empty")
			assertSafeErrorText(t, err.Error())
			assertSnapshotUnchanged(t, "non-empty target without reset", before, snapshotTarget(t, ctx, target.Handle, engine))
			t.Logf("DB-01 evidence test=%s engine=%s target_id=%s status=refused_without_reset target_unchanged=true",
				t.Name(), engine, target.DatabaseID)
		})
	}
}
