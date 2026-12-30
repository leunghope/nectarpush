package main

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// CROSS-CLI real-database test environment. These tests exercise the actual
// `np backup`, `np restore` and `np migrate-data` commands against fresh
// isolated MySQL/PostgreSQL target databases. They never touch the configured
// integration/test base database except to create and drop exclusive
// `np2_cli_*` child databases.
const (
	round2RealEnvRequire  = "NP_REQUIRE_DB_INTEGRATION"
	round2RealEnvMySQL    = "NP_TEST_MYSQL_URL"
	round2RealEnvPostgres = "NP_TEST_POSTGRES_URL"
	round2RealEnvConfirm  = "NP_TEST_DB_CONFIRM"
)

type round2RealEnvDef struct {
	envName        string
	engine         db.Engine
	expectedName   string
	acceptedScheme []string
	defaultPort    string
}

type round2RealRemote struct {
	EnvName  string
	Engine   db.Engine
	Expected string
	RawURL   string
	Database string
	HostPort string
	Identity string
	Control  *sql.DB
	Product  string
	Version  string
}

type round2RealPlan struct {
	Skip       bool
	SkipReason string
	Require    bool
	Remotes    map[db.Engine]*round2RealRemote
}

type round2RealTarget struct {
	Engine   db.Engine
	Expected string
	Name     string
	URL      string
	Identity string
	Product  string
	Version  string
}

func round2RealEnvDefs() []round2RealEnvDef {
	return []round2RealEnvDef{
		{
			envName:        round2RealEnvMySQL,
			engine:         db.EngineMySQL,
			expectedName:   "mysql",
			acceptedScheme: []string{"mysql"},
			defaultPort:    "3306",
		},
		{
			envName:        round2RealEnvPostgres,
			engine:         db.EnginePostgres,
			expectedName:   "postgres",
			acceptedScheme: []string{"postgres", "postgresql"},
			defaultPort:    "5432",
		},
	}
}

func round2RealContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func round2RealBuildPlan(getenv func(string) string) (*round2RealPlan, error) {
	require := strings.TrimSpace(getenv(round2RealEnvRequire)) == "1"
	defs := round2RealEnvDefs()
	values := make(map[db.Engine]string, len(defs))
	var missing []string
	for _, def := range defs {
		value := strings.TrimSpace(getenv(def.envName))
		values[def.engine] = value
		if value == "" {
			missing = append(missing, def.envName)
		}
	}
	if len(missing) > 0 {
		if require {
			return nil, fmt.Errorf("CROSS-CLI preflight failed: required real-database test variable(s) missing while %s=1: %s; no database was touched",
				round2RealEnvRequire, strings.Join(missing, ", "))
		}
		return &round2RealPlan{
			Skip:    true,
			Require: false,
			SkipReason: fmt.Sprintf("real-database test variable(s) missing: %s; skipping CLI SQLite/MySQL/PostgreSQL cross-engine tests (no database was touched; set %s=1 to require these tests)",
				strings.Join(missing, ", "), round2RealEnvRequire),
		}, nil
	}

	plan := &round2RealPlan{Require: require, Remotes: make(map[db.Engine]*round2RealRemote, len(defs))}
	seen := make(map[string]string, len(defs))
	for _, def := range defs {
		remote, err := round2RealValidateRemote(def, values[def.engine], getenv)
		if err != nil {
			return nil, err
		}
		if previous, exists := seen[remote.Identity]; exists {
			return nil, fmt.Errorf("CROSS-CLI preflight failed: %s and %s resolve to the same target identity (%s); each target must be an independent isolated database",
				previous, remote.EnvName, remote.Identity)
		}
		seen[remote.Identity] = remote.EnvName
		plan.Remotes[def.engine] = remote
	}
	mysqlRemote := plan.Remotes[db.EngineMySQL]
	postgresRemote := plan.Remotes[db.EnginePostgres]
	if mysqlRemote.HostPort == postgresRemote.HostPort {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s and %s point to the same server endpoint; MySQL and PostgreSQL must be independent targets (refusing to continue before touching either)",
			mysqlRemote.EnvName, postgresRemote.EnvName)
	}
	return plan, nil
}

func round2RealValidateRemote(def round2RealEnvDef, raw string, getenv func(string) string) (*round2RealRemote, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s is empty", def.envName)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s is not a valid URL (details withheld)", def.envName)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if !round2RealContains(def.acceptedScheme, scheme) {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s must use the expected %s URL scheme (%s), got scheme %q; wrong engine targets are rejected before any connection is opened",
			def.envName, def.expectedName, strings.Join(def.acceptedScheme, " or "), parsed.Scheme)
	}
	if parsed.Opaque != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s must be a normal %s URL without opaque/fragment parts", def.envName, def.expectedName)
	}
	if parsed.User == nil || parsed.User.Username() == "" {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s must include an explicit username", def.envName)
	}
	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s must include an explicit host", def.envName)
	}
	if !round2RealLoopbackHost(host) {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s targets non-loopback host %q; these destructive integration tests only allow loopback test servers", def.envName, host)
	}
	port := parsed.Port()
	if port == "" {
		port = def.defaultPort
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s has an invalid port %q", def.envName, port)
	}
	database := strings.TrimPrefix(parsed.Path, "/")
	if database == "" || strings.Contains(database, "/") {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s must name an explicit database in the URL path", def.envName)
	}
	if !round2RealDatabaseNamePattern.MatchString(database) {
		return nil, fmt.Errorf("CROSS-CLI preflight failed: %s has an unsafe database name %q", def.envName, database)
	}
	if err := round2RealValidateDatabaseName(def.envName, def.expectedName, database, getenv); err != nil {
		return nil, err
	}
	hostPort := net.JoinHostPort("loopback", strconv.Itoa(portNumber))
	identity := def.expectedName + "@" + hostPort + "/" + database
	if databaseURL := strings.TrimSpace(getenv("DATABASE_URL")); databaseURL != "" {
		if databaseURL == raw {
			return nil, fmt.Errorf("CROSS-CLI preflight failed: %s is identical to DATABASE_URL; refusing to run destructive tests against the configured application database", def.envName)
		}
		if appIdentity, ok := round2RealOfflineIdentity(databaseURL); ok && appIdentity == identity {
			return nil, fmt.Errorf("CROSS-CLI preflight failed: %s resolves to the same database as DATABASE_URL; refusing to run destructive tests against the configured application database", def.envName)
		}
	}
	return &round2RealRemote{
		EnvName:  def.envName,
		Engine:   def.engine,
		Expected: def.expectedName,
		RawURL:   raw,
		Database: database,
		HostPort: hostPort,
		Identity: identity,
	}, nil
}

var round2RealDatabaseNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func round2RealLoopbackHost(host string) bool {
	switch strings.ToLower(strings.Trim(host, "[]")) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func round2RealValidateDatabaseName(envName, expectedEngine, database string, getenv func(string) string) error {
	lower := strings.ToLower(database)
	switch lower {
	case "mysql", "information_schema", "performance_schema", "sys", "postgres", "template0", "template1":
		return fmt.Errorf("CROSS-CLI preflight failed: %s targets system database %q; refusing", envName, database)
	}
	for _, token := range []string{"test", "backup", "remediation", "sandbox", "scratch", "ci", "tmp"} {
		if strings.Contains(lower, token) {
			return nil
		}
	}
	genericConfirm := strings.TrimSpace(getenv(round2RealEnvConfirm))
	perEngineConfirm := strings.TrimSpace(getenv("NP_TEST_" + strings.ToUpper(expectedEngine) + "_DB_CONFIRM"))
	if genericConfirm == database || perEngineConfirm == database {
		return nil
	}
	return fmt.Errorf("CROSS-CLI preflight failed: %s targets database %q, which is not an explicit test database name and is not confirmed by %s; refusing to use it",
		envName, database, round2RealEnvConfirm)
}

func round2RealOfflineIdentity(raw string) (string, bool) {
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
	if !round2RealContains(accepted, strings.ToLower(parsed.Scheme)) {
		return "", false
	}
	host := parsed.Hostname()
	if host == "" || !round2RealLoopbackHost(host) {
		return "", false
	}
	port := parsed.Port()
	if port == "" {
		port = defaultPort
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return "", false
	}
	database := strings.TrimPrefix(parsed.Path, "/")
	if database == "" || strings.Contains(database, "/") {
		return "", false
	}
	return expected + "@" + net.JoinHostPort("loopback", strconv.Itoa(portNumber)) + "/" + database, true
}

func round2RealReplaceDB(rawURL, database string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", errors.New("database URL cannot be parsed")
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("database URL must include scheme and host")
	}
	parsed.Path = "/" + database
	parsed.RawPath = ""
	return parsed.String(), nil
}

func round2RealRandomHex(byteCount int) string {
	buf := make([]byte, byteCount)
	if _, err := crand.Read(buf); err != nil {
		panic(fmt.Sprintf("read random bytes: %v", err))
	}
	return hex.EncodeToString(buf)
}

// round2RealShortHash fingerprints a connection identity for evidence binding
// without printing the identity or the configured connection URL.
func round2RealShortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:16]
}

// round2RealPreflight validates the complete real-database plan without
// connecting to any server, then opens and verifies both loopback control
// connections. No database, schema, table or row is created here.
func round2RealPreflight(t *testing.T) map[db.Engine]*round2RealRemote {
	t.Helper()
	plan, err := round2RealBuildPlan(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Skip {
		t.Skipf("%s", plan.SkipReason)
	}
	runtimes := make(map[db.Engine]*round2RealRemote, len(plan.Remotes))
	for _, engine := range []db.Engine{db.EngineMySQL, db.EnginePostgres} {
		remote := plan.Remotes[engine]
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		handle, actualEngine, err := db.OpenDatabaseWithEngine(remote.RawURL)
		if err != nil {
			cancel()
			t.Fatalf("CROSS-CLI preflight failed for %s (expected %s): cannot connect to the configured test database: %v; no database was touched",
				remote.EnvName, remote.Expected, err)
		}
		t.Cleanup(func() { _ = handle.Close() })
		if actualEngine != engine {
			cancel()
			t.Fatalf("CROSS-CLI preflight failed for %s: OpenDatabaseWithEngine returned engine %q, independent expectation is %q; no database was touched",
				remote.EnvName, actualEngine, remote.Expected)
		}
		if err := handle.PingContext(ctx); err != nil {
			cancel()
			t.Fatalf("CROSS-CLI preflight failed for %s (expected %s): ping failed: %v; no database was touched",
				remote.EnvName, remote.Expected, db.SafeDatabaseError(engine, "preflight", err))
		}
		product, version, err := round2RealVerifyIdentity(ctx, handle, engine, remote.Database)
		if err != nil {
			cancel()
			t.Fatalf("CROSS-CLI preflight failed for %s: %v; no database was touched", remote.EnvName, err)
		}
		cancel()
		if product != remote.Expected {
			t.Fatalf("CROSS-CLI preflight failed for %s: actual server product %q does not match independent expectation %q (version %q); no database was touched",
				remote.EnvName, product, remote.Expected, version)
		}
		identity, err := db.DatabaseIdentity(remote.RawURL)
		if err != nil {
			t.Fatalf("CROSS-CLI preflight failed for %s: database identity could not be resolved safely: %v", remote.EnvName, err)
		}
		remote.Identity = identity
		remote.Control = handle
		remote.Product = product
		remote.Version = version
		runtimes[engine] = remote
		t.Logf("CROSS_CLI evidence test=%s stage=preflight env=%s engine=%s product=%s server_version=%q identity_sha256=%s status=ok",
			t.Name(), remote.EnvName, remote.Expected, product, version, round2RealShortHash(identity))
	}
	return runtimes
}

func round2RealVerifyIdentity(ctx context.Context, handle *sql.DB, engine db.Engine, wantDatabase string) (product, version string, err error) {
	switch engine {
	case db.EngineMySQL:
		var rawVersion, comment, innodb, current string
		if err := handle.QueryRowContext(ctx,
			"SELECT VERSION(), @@version_comment, @@innodb_version, DATABASE()").Scan(&rawVersion, &comment, &innodb, &current); err != nil {
			return "", "", fmt.Errorf("expected a MySQL-compatible server but the identity query failed: %v", db.SafeDatabaseError(engine, "identity", err))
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
			return product, "", fmt.Errorf("current database %q does not match the configured database (expected %q)", current, wantDatabase)
		}
		if innodb == "" {
			return product, "", errors.New("expected a MySQL InnoDB server but @@innodb_version is empty")
		}
		return product, strings.TrimSpace(rawVersion + " (" + comment + "; innodb " + innodb + ")"), nil
	case db.EnginePostgres:
		var rawVersion, current string
		if err := handle.QueryRowContext(ctx, "SELECT version(), current_database()").Scan(&rawVersion, &current); err != nil {
			return "", "", fmt.Errorf("expected a PostgreSQL server but the identity query failed: %v", db.SafeDatabaseError(engine, "identity", err))
		}
		if !strings.Contains(rawVersion, "PostgreSQL") {
			return "unexpected", "", fmt.Errorf("server version does not identify PostgreSQL")
		}
		if current != wantDatabase {
			return "postgres", "", fmt.Errorf("current database %q does not match the configured database (expected %q)", current, wantDatabase)
		}
		return "postgres", strings.TrimSpace(rawVersion), nil
	default:
		return "", "", fmt.Errorf("unsupported remote engine %q", engine)
	}
}

func round2RealCurrentDatabase(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) string {
	t.Helper()
	var current string
	query := "SELECT current_database()"
	if engine == db.EngineMySQL {
		query = "SELECT DATABASE()"
	}
	if err := handle.QueryRowContext(ctx, query).Scan(&current); err != nil {
		t.Fatalf("read current database for %s target: %v", engine, db.SafeDatabaseError(engine, "identity", err))
	}
	return current
}

func round2RealCountUserTables(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine, database string) int {
	t.Helper()
	var count int
	if engine == db.EngineMySQL {
		if err := handle.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?", database).Scan(&count); err != nil {
			t.Fatalf("count tables in fresh %s target: %v", engine, db.SafeDatabaseError(engine, "preflight", err))
		}
		return count
	}
	if err := handle.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'").Scan(&count); err != nil {
		t.Fatalf("count tables in fresh %s target: %v", engine, db.SafeDatabaseError(engine, "preflight", err))
	}
	return count
}

// round2RealFreshTarget creates a dedicated, uniquely named `np2_cli_*`
// database for one test scenario. The database is dropped in t.Cleanup (same
// lifecycle as the existing dbbackup ephemeral targets); pre-existing
// np_final_v7_* databases are never modified or dropped.
func round2RealFreshTarget(t *testing.T, remote *round2RealRemote, label string) *round2RealTarget {
	t.Helper()
	if remote == nil || remote.Control == nil {
		t.Fatalf("remote runtime for %s is not initialized", label)
	}
	engineName := string(remote.Engine)
	name := fmt.Sprintf("np2_cli_%s_%s_%s", label, engineName, round2RealRandomHex(6))
	if len(name) > 64 || !round2RealDatabaseNamePattern.MatchString(name) {
		t.Fatalf("generated ephemeral target database name is invalid or too long (len=%d)", len(name))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var createSQL string
	if remote.Engine == db.EngineMySQL {
		createSQL = fmt.Sprintf("CREATE DATABASE `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin", name)
	} else {
		createSQL = fmt.Sprintf(`CREATE DATABASE "%s"`, name)
	}
	if _, err := remote.Control.ExecContext(ctx, createSQL); err != nil {
		t.Fatalf("create fresh isolated %s database for %s: %v; refusing to fall back to resetting the shared base database",
			remote.Expected, remote.EnvName, db.SafeDatabaseError(remote.Engine, "create database", err))
	}
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	t.Logf("CROSS_CLI evidence test=%s stage=target_create engine=%s created_db=%s created_at=%s lifecycle=ephemeral_t_cleanup status=ok",
		t.Name(), engineName, name, createdAt)
	t.Cleanup(func() {
		// Guardrail: only the uniquely generated ephemeral target may be dropped.
		if !strings.HasPrefix(name, "np2_cli_") {
			t.Logf("CROSS_CLI evidence test=%s stage=target_cleanup created_db=%s cleanup=refused_non_ephemeral_name", t.Name(), name)
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cleanupCancel()
		dropAt := time.Now().UTC().Format(time.RFC3339Nano)
		var dropSQL string
		if remote.Engine == db.EngineMySQL {
			dropSQL = fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", name)
		} else {
			dropSQL = fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, name)
		}
		if _, err := remote.Control.ExecContext(cleanupCtx, dropSQL); err != nil {
			t.Logf("CROSS_CLI evidence test=%s stage=target_cleanup created_db=%s dropped_at=%s cleanup=ephemeral_t_cleanup_drop_failed error=%s",
				t.Name(), name, dropAt, db.SafeDatabaseError(remote.Engine, "drop database", err))
			return
		}
		t.Logf("CROSS_CLI evidence test=%s stage=target_cleanup created_db=%s dropped_at=%s cleanup=ephemeral_t_cleanup_dropped status=ok",
			t.Name(), name, dropAt)
	})
	freshURL, err := round2RealReplaceDB(remote.RawURL, name)
	if err != nil {
		t.Fatalf("derive fresh target URL for %s: %v", remote.Expected, err)
	}
	handle, actualEngine, err := db.OpenDatabaseWithEngine(freshURL)
	if err != nil {
		t.Fatalf("open fresh %s target: %v", remote.Expected, err)
	}
	if actualEngine != remote.Engine {
		_ = handle.Close()
		t.Fatalf("fresh %s target open returned engine %q", remote.Expected, actualEngine)
	}
	if err := handle.PingContext(ctx); err != nil {
		_ = handle.Close()
		t.Fatalf("ping fresh %s target: %v", remote.Expected, db.SafeDatabaseError(remote.Engine, "preflight", err))
	}
	if current := round2RealCurrentDatabase(t, ctx, handle, remote.Engine); current != name {
		_ = handle.Close()
		t.Fatalf("fresh %s target selected database %q, expected freshly created %q", remote.Expected, current, name)
	}
	if emptyTables := round2RealCountUserTables(t, ctx, handle, remote.Engine, name); emptyTables != 0 {
		_ = handle.Close()
		t.Fatalf("fresh %s target is not empty: %d user tables exist before migration", remote.Expected, emptyTables)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("close fresh %s target: %v", remote.Expected, err)
	}
	identity, err := db.DatabaseIdentity(freshURL)
	if err != nil {
		t.Fatalf("resolve fresh %s target identity: %v", remote.Expected, err)
	}
	target := &round2RealTarget{
		Engine:   remote.Engine,
		Expected: remote.Expected,
		Name:     name,
		URL:      freshURL,
		Identity: identity,
		Product:  remote.Product,
		Version:  remote.Version,
	}
	t.Logf("CROSS_CLI evidence test=%s stage=target_setup engine=%s target_db=%s target_identity_sha256=%s product=%s server_version=%q preflight_empty=true status=ok",
		t.Name(), engineName, name, round2RealShortHash(identity), remote.Product, remote.Version)
	return target
}

func round2RealDumpTarget(t *testing.T, ctx context.Context, target *round2RealTarget) *round2DBDump {
	t.Helper()
	handle, engine, err := db.OpenDatabaseWithEngine(target.URL)
	if err != nil {
		t.Fatalf("open %s target for dump: %v", target.Name, err)
	}
	defer func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close target dump handle for %s: %v", target.Name, err)
		}
	}()
	if engine != target.Engine {
		t.Fatalf("dump target %s open returned engine %q, want %q", target.Name, engine, target.Engine)
	}
	dump, err := round2Dump(ctx, handle, engine)
	if err != nil {
		t.Fatalf("dump %s target: %v", target.Name, err)
	}
	return dump
}

func round2RealInstallFailingMessageTrigger(t *testing.T, target *round2RealTarget) func() {
	t.Helper()
	handle, engine, err := db.OpenDatabaseWithEngine(target.URL)
	if err != nil {
		t.Fatalf("open %s target for failing trigger: %v", target.Name, err)
	}
	var create, drop []string
	switch engine {
	case db.EngineMySQL:
		create = []string{"CREATE TRIGGER np2_fail_message BEFORE INSERT ON `Message` FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'np2 injected insert failure'"}
		drop = []string{"DROP TRIGGER IF EXISTS np2_fail_message"}
	case db.EnginePostgres:
		create = []string{
			`CREATE FUNCTION np2_fail_message_fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'np2 injected insert failure' USING ERRCODE = 'P0001'; END; $$`,
			`CREATE TRIGGER np2_fail_message BEFORE INSERT ON "Message" FOR EACH ROW EXECUTE FUNCTION np2_fail_message_fn()`,
		}
		drop = []string{
			`DROP TRIGGER IF EXISTS np2_fail_message ON "Message"`,
			`DROP FUNCTION IF EXISTS np2_fail_message_fn()`,
		}
	default:
		_ = handle.Close()
		t.Fatalf("failing trigger helper requires a remote engine, got %q", engine)
	}
	dropped := false
	dropFn := func() {
		if dropped {
			return
		}
		dropped = true
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		for _, statement := range drop {
			if _, err := handle.ExecContext(cleanupCtx, statement); err != nil {
				t.Logf("CROSS_CLI evidence test=%s stage=trigger_drop target_db=%s status=error error=%s",
					t.Name(), target.Name, db.SafeDatabaseError(engine, "trigger drop", err))
			}
		}
		if err := handle.Close(); err != nil {
			t.Logf("close failing-trigger handle for %s: %v", target.Name, err)
		}
	}
	t.Cleanup(dropFn)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, statement := range create {
		if _, err := handle.ExecContext(ctx, statement); err != nil {
			dropFn()
			t.Fatalf("install failing Message trigger on %s: %v", target.Name, db.SafeDatabaseError(engine, "trigger install", err))
		}
	}
	t.Logf("CROSS_CLI evidence test=%s stage=trigger_install target_db=%s trigger=np2_fail_message status=ok", t.Name(), target.Name)
	return dropFn
}

func round2RealRunCLI(t *testing.T, ws *round2Workspace, label string, timeout time.Duration, args ...string) round2CLIResult {
	t.Helper()
	if ws == nil {
		t.Fatal("round2RealRunCLI: nil workspace")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, round2BinaryPath, args...)
	cmd.Dir = ws.Root
	cmd.Env = round2Environ(ws, nil)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("CROSS-CLI %s timed out after %s (command arguments redacted)", label, timeout)
	}
	res := round2CLIResult{Label: label, Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		res.Code = 0
		return res
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.Code = exitErr.ExitCode()
		return res
	}
	t.Fatalf("CROSS-CLI %s failed to start (command arguments redacted): %v", label, err)
	return res
}

func round2RealForbiddenForms(rawURL string) []string {
	forms := []string{rawURL}
	if parsed, err := url.Parse(rawURL); err == nil && parsed.User != nil {
		if password, ok := parsed.User.Password(); ok && password != "" {
			forms = append(forms, password, url.QueryEscape(password), url.PathEscape(password))
		}
	}
	return forms
}

func round2RealRequireCLI(t *testing.T, label string, res round2CLIResult, wantCode int, wantStdout string, forbidden []string) {
	t.Helper()
	for _, output := range []string{res.Stdout, res.Stderr} {
		for _, form := range forbidden {
			if form != "" && strings.Contains(output, form) {
				t.Fatalf("%s: CLI output leaked a connection URL/credential; output withheld", label)
			}
		}
	}
	if res.Code != wantCode {
		t.Fatalf("%s: exit=%d want=%d stdout=%q stderr=%q", label, res.Code, wantCode, res.Stdout, res.Stderr)
	}
	if res.Stdout != wantStdout {
		t.Fatalf("%s: stdout=%q want=%q stderr=%q", label, res.Stdout, wantStdout, res.Stderr)
	}
}

func round2RealLogRun(t *testing.T, stage, command, targetDB string, res round2CLIResult) {
	t.Helper()
	t.Logf("CROSS_CLI evidence test=%s stage=%s command=%q target_db=%s exit_code=%d stdout_bytes=%d stderr_bytes=%d",
		t.Name(), stage, command, targetDB, res.Code, len(res.Stdout), len(res.Stderr))
}

func round2RealLogDump(t *testing.T, stage, engine, targetDB string, dump *round2DBDump) {
	t.Helper()
	for _, table := range round2AllTableNames {
		t.Logf("CROSS_CLI evidence test=%s stage=%s engine=%s target_db=%s table=%s rows=%d table_digest=%s",
			t.Name(), stage, engine, targetDB, table, dump.Counts[table], dump.TableDigest[table])
	}
	t.Logf("CROSS_CLI evidence test=%s stage=%s engine=%s target_db=%s total_rows=%d total_digest=%s",
		t.Name(), stage, engine, targetDB, dump.TotalRows, dump.TotalDigest)
}

func round2RealRequireSnapshotSet(t *testing.T, label, dir string, want ...string) {
	t.Helper()
	for i := range want {
		want[i] = filepath.Clean(want[i])
	}
	sort.Strings(want)
	got := make([]string, 0, len(want))
	for _, path := range round2Glob(t, dir, ".pre-restore-*") {
		got = append(got, filepath.Clean(path))
	}
	if !reflect.DeepEqual(got, want) && (len(got) != 0 || len(want) != 0) {
		t.Fatalf("%s: pre-restore files in %s = %v, want %v", label, dir, got, want)
	}
	partials := round2Glob(t, dir, ".pre-restore-*.partial")
	if len(partials) != 0 {
		t.Fatalf("%s: leftover partial snapshot files: %v", label, partials)
	}
}
