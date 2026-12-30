// Command npe2eprobe is the independent database preflight and reconciliation
// helper for the browser end-to-end suite (DB-02).
//
// It deliberately lives outside cmd/np: the E2E launcher must verify the
// target database without booting the application under test, and it must
// determine the real engine from the connected server rather than trusting the
// URL scheme. "preflight" validates the dedicated E2E environment, connects to
// the target, confirms an empty disposable database, probes the server's own
// version/signature, and writes a per-round marker row. "reconcile" re-reads
// that marker after the browser tests and counts the business tables that the
// suite actually wrote, so a run cannot pass by only checking the seeded User
// row.
//
// The command writes JSON to stdout (no credentials ever) and diagnostics to
// stderr. Errors are mapped through db.SafeDatabaseError so driver messages
// containing connection strings or secrets cannot leak.
package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	apidb "github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

const markerTable = "_np_e2e_marker"

var businessTables = []string{
	"User",
	"OAuthBinding",
	"Channel",
	"Message",
	"MessageDelivery",
	"Webhook",
	"Option",
	"EmailCode",
}

// minimumRows is the business write proof for a full browser run: User alone
// is insufficient because startup seeds root automatically. Thresholds are
// deliberately well above 1 where the existing suite writes many rows (a
// 2026-12-29 full 45-test run wrote User=15, Channel=12, Message=18,
// MessageDelivery=20, Option=9, EmailCode=5, Webhook=1), so a regression that
// silently redirected most writes (e.g. to a different database) cannot pass.
var minimumRows = map[string]int64{
	"User":            8,
	"Channel":         6,
	"Message":         10,
	"MessageDelivery": 10,
	"Webhook":         1,
	"Option":          5,
	"EmailCode":       2,
}

type engineInfo struct {
	Expected        string `json:"expectedEngine"`
	Actual          string `json:"actualEngine"`
	URLSchemeEngine string `json:"urlSchemeEngine"`
	Driver          string `json:"driver"`
	ServerVersion   string `json:"serverVersion"`
	VersionFull     string `json:"versionFull"`
	DatabaseName    string `json:"databaseName"`
	ServerComment   string `json:"serverComment,omitempty"`
}

type preflightResult struct {
	Status           string     `json:"status"`
	Engine           engineInfo `json:"engine"`
	DatabaseIdentity string     `json:"databaseIdentity"`
	IdentityHash     string     `json:"identityHash"`
	ExistingTables   []string   `json:"existingTables"`
	MarkerToken      string     `json:"markerToken"`
	MarkerRowCount   int        `json:"markerRowCount"`
	MarkerCreatedAt  int64      `json:"markerCreatedAtMs"`
}

type tableCount struct {
	Count   int64 `json:"count"`
	Minimum int64 `json:"minimum,omitempty"`
	OK      bool  `json:"ok"`
}

type reconcileResult struct {
	Status           string                `json:"status"`
	Engine           engineInfo            `json:"engine"`
	DatabaseIdentity string                `json:"databaseIdentity"`
	IdentityHash     string                `json:"identityHash"`
	MarkerToken      string                `json:"markerToken"`
	MarkerRowCount   int                   `json:"markerRowCount"`
	MarkerRecordedAt int64                 `json:"markerRecordedAtMs"`
	TableCounts      map[string]tableCount `json:"tableCounts"`
	FailedChecks     []string              `json:"failedChecks"`
}

type config struct {
	databaseURL string
	expect      string
	confirm     string
	token       string
}

func loadConfig() (config, error) {
	cfg := config{
		databaseURL: strings.TrimSpace(os.Getenv("NP_E2E_DATABASE_URL")),
		expect:      strings.ToLower(strings.TrimSpace(os.Getenv("NP_E2E_EXPECT_ENGINE"))),
		confirm:     os.Getenv("NP_E2E_CONFIRM_TEST_DATABASE"),
		token:       strings.TrimSpace(os.Getenv("NP_E2E_ROUND_TOKEN")),
	}
	if cfg.expect == "" {
		return cfg, errors.New("NP_E2E_EXPECT_ENGINE is required (sqlite, mysql or postgres); it is never derived from NP_E2E_DATABASE_URL")
	}
	switch cfg.expect {
	case "sqlite", "mysql", "postgres":
	default:
		return cfg, fmt.Errorf("NP_E2E_EXPECT_ENGINE must be sqlite, mysql or postgres (got %q)", cfg.expect)
	}
	if cfg.databaseURL == "" {
		return cfg, errors.New("NP_E2E_DATABASE_URL is required; DATABASE_URL is never used as a fallback")
	}
	if cfg.confirm != "1" {
		return cfg, errors.New("NP_E2E_CONFIRM_TEST_DATABASE=1 is required to confirm the target is an isolated disposable test database")
	}
	if cfg.token == "" {
		return cfg, errors.New("NP_E2E_ROUND_TOKEN is required")
	}
	return cfg, nil
}

func redactIdentity(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return "sha256:" + hex.EncodeToString(sum[:])[:16]
}

func quoteIdent(engine string, name string) string {
	if engine == string(apidb.EngineMySQL) {
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func placeholder(engine string, n int) string {
	if engine == string(apidb.EnginePostgres) {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

func urlDatabaseName(raw string, expected string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("NP_E2E_DATABASE_URL is not a valid URL")
	}
	if expected == string(apidb.EngineSQLite) {
		if parsed.Scheme != "file" {
			return "", errors.New("sqlite E2E requires a file: NP_E2E_DATABASE_URL")
		}
		return filepath.Base(parsed.Path), nil
	}
	name := strings.TrimPrefix(parsed.Path, "/")
	if name == "" || strings.Contains(name, "/") {
		return "", errors.New("NP_E2E_DATABASE_URL must name exactly one disposable database")
	}
	decoded, err := url.PathUnescape(name)
	if err != nil {
		return "", errors.New("NP_E2E_DATABASE_URL contains an invalid database name")
	}
	return decoded, nil
}

func validateDisposableName(name string, engine string) error {
	if name == "" {
		return errors.New("target database name is empty")
	}
	lower := strings.ToLower(name)
	switch lower {
	case "mysql", "information_schema", "performance_schema", "sys", "postgres", "template0", "template1":
		return fmt.Errorf("target database %q is a system database and is refused", name)
	}
	if !strings.Contains(lower, "e2e") && !strings.Contains(lower, "test") {
		return fmt.Errorf("target database %q must identify a disposable e2e/test database (name must contain e2e or test)", name)
	}
	if engine != string(apidb.EngineSQLite) && strings.ContainsAny(name, "/\\") {
		return errors.New("target database name contains path separators")
	}
	return nil
}

// probeEngine determines the engine from the live connection, not from the
// configured URL. Driver selection comes from the expected engine only after
// the URL scheme has been checked to agree with it.
func probeEngine(ctx context.Context, handle *sql.DB, expect string, rawURL string) (engineInfo, error) {
	info := engineInfo{
		Expected:        expect,
		URLSchemeEngine: expect,
	}
	urlDBName, err := urlDatabaseName(rawURL, expect)
	if err != nil {
		return info, err
	}
	if err := validateDisposableName(urlDBName, expect); err != nil {
		return info, err
	}
	switch expect {
	case string(apidb.EngineMySQL):
		info.Driver = "mysql"
		var version, comment, currentDB string
		if err := handle.QueryRowContext(ctx, "SELECT VERSION(), @@version_comment, DATABASE()").Scan(&version, &comment, &currentDB); err != nil {
			return info, apidb.SafeDatabaseError(apidb.EngineMySQL, "engine probe", err)
		}
		if err := validateMySQLSignature(version, comment); err != nil {
			return info, err
		}
		if currentDB != urlDBName {
			return info, fmt.Errorf("connected database %q does not match NP_E2E_DATABASE_URL database %q", currentDB, urlDBName)
		}
		info.Actual = string(apidb.EngineMySQL)
		info.ServerVersion = version
		info.VersionFull = version + " (" + comment + ")"
		info.ServerComment = comment
		info.DatabaseName = currentDB
		return info, nil
	case string(apidb.EnginePostgres):
		info.Driver = "pgx"
		var fullVersion, currentDB, shortVersion string
		if err := handle.QueryRowContext(ctx, "SELECT version(), current_database(), current_setting('server_version')").Scan(&fullVersion, &currentDB, &shortVersion); err != nil {
			return info, apidb.SafeDatabaseError(apidb.EnginePostgres, "engine probe", err)
		}
		if !strings.Contains(strings.ToLower(fullVersion), "postgresql") {
			return info, errors.New("independent engine probe: PostgreSQL server signature not confirmed by version()")
		}
		if currentDB != urlDBName {
			return info, fmt.Errorf("connected database %q does not match NP_E2E_DATABASE_URL database %q", currentDB, urlDBName)
		}
		info.Actual = string(apidb.EnginePostgres)
		info.ServerVersion = shortVersion
		info.VersionFull = fullVersion
		info.DatabaseName = currentDB
		return info, nil
	case string(apidb.EngineSQLite):
		info.Driver = "sqlite"
		var version string
		if err := handle.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
			return info, apidb.SafeDatabaseError(apidb.EngineSQLite, "engine probe", err)
		}
		if strings.TrimSpace(version) == "" {
			return info, errors.New("independent engine probe: SQLite version() returned empty")
		}
		info.Actual = string(apidb.EngineSQLite)
		info.ServerVersion = version
		info.VersionFull = "SQLite " + version
		info.DatabaseName = urlDBName
		return info, nil
	default:
		return info, fmt.Errorf("unsupported expected engine %q", expect)
	}
}

var mysqlVersionPrefix = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?`)

// validateMySQLSignature independently confirms the server behind a mysql://
// URL really speaks MySQL. Distributions such as conda-forge report a plain
// numeric VERSION() ("8.4.2") and a vendor @@version_comment ("conda-forge")
// that does not contain the word MySQL, so a verified numeric server version
// from the MySQL driver plus a non-empty MySQL-only @@version_comment counts
// as MySQL — while documented MySQL-compatible forks/impostors are rejected.
func validateMySQLSignature(version, comment string) error {
	combined := strings.ToLower(strings.TrimSpace(version) + " " + strings.TrimSpace(comment))
	for _, impostor := range []string{"mariadb", "tidb", "oceanbase", "postgres", "sqlite", "duckdb"} {
		if strings.Contains(combined, impostor) {
			return fmt.Errorf("independent engine probe: server reports %s behind a mysql:// URL", impostor)
		}
	}
	if strings.Contains(combined, "mysql") {
		return nil
	}
	if mysqlVersionPrefix.MatchString(strings.TrimSpace(version)) && strings.TrimSpace(comment) != "" {
		return nil
	}
	return errors.New("independent engine probe: MySQL server signature not confirmed by VERSION()/@@version_comment")
}

func openTarget(cfg config, requireFreshSQLite bool) (*sql.DB, engineInfo, error) {
	parsedEngine, _, err := apidb.ParseDatabaseURL(cfg.databaseURL)
	if err != nil {
		return nil, engineInfo{}, apidb.SafeDatabaseError(apidb.Engine(cfg.expect), "configuration", err)
	}
	if string(parsedEngine) != cfg.expect {
		return nil, engineInfo{}, fmt.Errorf("NP_E2E_EXPECT_ENGINE=%s does not match the protocol/engine of NP_E2E_DATABASE_URL (%s)", cfg.expect, parsedEngine)
	}
	if cfg.expect != string(apidb.EngineSQLite) {
		// Reject non-disposable target names before any connection attempt.
		name, nameErr := urlDatabaseName(cfg.databaseURL, cfg.expect)
		if nameErr != nil {
			return nil, engineInfo{}, nameErr
		}
		if disposableErr := validateDisposableName(name, cfg.expect); disposableErr != nil {
			return nil, engineInfo{}, disposableErr
		}
	}
	if requireFreshSQLite && cfg.expect == string(apidb.EngineSQLite) {
		// Never silently reuse a populated file for the SQLite e2e path.
		path, pathErr := apidb.DatabasePath(cfg.databaseURL)
		if pathErr != nil {
			return nil, engineInfo{}, apidb.SafeDatabaseError(apidb.EngineSQLite, "configuration", pathErr)
		}
		if info, statErr := os.Stat(path); statErr == nil {
			if info.IsDir() {
				return nil, engineInfo{}, errors.New("sqlite E2E database path is a directory")
			}
			if info.Size() > 0 {
				return nil, engineInfo{}, errors.New("sqlite E2E database file already exists and is not empty; a fresh temporary file is required")
			}
		}
	}
	handle, engine, err := apidb.OpenDatabaseWithEngine(cfg.databaseURL)
	if err != nil {
		return nil, engineInfo{}, apidb.SafeDatabaseError(apidb.Engine(cfg.expect), "open", err)
	}
	if string(engine) != cfg.expect {
		_ = handle.Close()
		return nil, engineInfo{}, fmt.Errorf("opened engine %q does not match NP_E2E_EXPECT_ENGINE=%s", engine, cfg.expect)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := handle.PingContext(ctx); err != nil {
		_ = handle.Close()
		return nil, engineInfo{}, apidb.SafeDatabaseError(engine, "connect", err)
	}
	if got := string(apidb.EngineOf(handle)); got != cfg.expect {
		_ = handle.Close()
		return nil, engineInfo{}, fmt.Errorf("driver registration reports %q, expected %q", got, cfg.expect)
	}
	info, err := probeEngine(ctx, handle, cfg.expect, cfg.databaseURL)
	if err != nil {
		_ = handle.Close()
		return nil, engineInfo{}, err
	}
	if info.Actual != cfg.expect {
		_ = handle.Close()
		return nil, engineInfo{}, fmt.Errorf("independent engine probe reported %s, expected %s", info.Actual, cfg.expect)
	}
	return handle, info, nil
}

func listTables(ctx context.Context, handle *sql.DB, engine string) ([]string, error) {
	var query string
	switch engine {
	case string(apidb.EngineMySQL):
		query = "SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE()"
	case string(apidb.EnginePostgres):
		query = "SELECT table_name FROM information_schema.tables WHERE table_catalog = current_database() AND table_schema NOT IN ('pg_catalog', 'information_schema')"
	default:
		query = "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'"
	}
	rows, err := handle.QueryContext(ctx, query)
	if err != nil {
		return nil, apidb.SafeDatabaseError(apidb.Engine(engine), "list tables", err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, apidb.SafeDatabaseError(apidb.Engine(engine), "list tables", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		return nil, apidb.SafeDatabaseError(apidb.Engine(engine), "list tables", err)
	}
	return tables, nil
}

func createMarker(ctx context.Context, handle *sql.DB, engine string, info engineInfo, identity, token string, nowMS int64) error {
	create := "CREATE TABLE " + quoteIdent(engine, markerTable) + ` (
		token VARCHAR(64) NOT NULL PRIMARY KEY,
		engine VARCHAR(16) NOT NULL,
		server_version VARCHAR(255) NOT NULL,
		database_identity VARCHAR(512) NOT NULL,
		created_at_ms BIGINT NOT NULL
	)`
	if _, err := handle.ExecContext(ctx, create); err != nil {
		return apidb.SafeDatabaseError(apidb.Engine(engine), "create marker", err)
	}
	insert := "INSERT INTO " + quoteIdent(engine, markerTable) + " (token, engine, server_version, database_identity, created_at_ms) VALUES (" +
		placeholder(engine, 1) + "," + placeholder(engine, 2) + "," + placeholder(engine, 3) + "," + placeholder(engine, 4) + "," + placeholder(engine, 5) + ")"
	if _, err := handle.ExecContext(ctx, insert, token, info.Actual, info.ServerVersion, identity, nowMS); err != nil {
		return apidb.SafeDatabaseError(apidb.Engine(engine), "write marker", err)
	}
	return nil
}

func runPreflight(ctx context.Context, cfg config) (preflightResult, error) {
	result := preflightResult{Status: "failed"}
	if err := validateE2eDatabaseIsolation(cfg, os.Environ()); err != nil {
		return result, err
	}
	handle, info, err := openTarget(cfg, true)
	if err != nil {
		return result, err
	}
	defer func() { _ = handle.Close() }()

	tables, err := listTables(ctx, handle, cfg.expect)
	if err != nil {
		return result, err
	}
	if len(tables) > 0 {
		return result, fmt.Errorf("target database is not empty: found %d existing table(s) (%s); use a fresh disposable database", len(tables), strings.Join(tables, ", "))
	}
	identity, err := apidb.DatabaseIdentity(cfg.databaseURL)
	if err != nil {
		return result, apidb.SafeDatabaseError(apidb.Engine(cfg.expect), "identity", err)
	}
	nowMS := time.Now().UnixMilli()
	if err := createMarker(ctx, handle, cfg.expect, info, identity, cfg.token, nowMS); err != nil {
		return result, err
	}
	// Verify the marker row is really readable and uniquely keyed by this round.
	var rowToken, rowEngine string
	var rowCount int
	countQuery := "SELECT COUNT(*) FROM " + quoteIdent(cfg.expect, markerTable) + " WHERE token = " + placeholder(cfg.expect, 1)
	if err := handle.QueryRowContext(ctx, countQuery, cfg.token).Scan(&rowCount); err != nil {
		return result, apidb.SafeDatabaseError(apidb.Engine(cfg.expect), "read marker", err)
	}
	if rowCount != 1 {
		return result, fmt.Errorf("marker table verification failed: expected 1 row for this round token, found %d", rowCount)
	}
	readQuery := "SELECT token, engine FROM " + quoteIdent(cfg.expect, markerTable) + " WHERE token = " + placeholder(cfg.expect, 1)
	if err := handle.QueryRowContext(ctx, readQuery, cfg.token).Scan(&rowToken, &rowEngine); err != nil {
		return result, apidb.SafeDatabaseError(apidb.Engine(cfg.expect), "read marker", err)
	}
	if rowToken != cfg.token || rowEngine != cfg.expect {
		return result, errors.New("marker table verification failed: stored token/engine mismatch")
	}
	result = preflightResult{
		Status:           "ready",
		Engine:           info,
		DatabaseIdentity: identity,
		IdentityHash:     redactIdentity(identity),
		ExistingTables:   []string{},
		MarkerToken:      cfg.token,
		MarkerRowCount:   rowCount,
		MarkerCreatedAt:  nowMS,
	}
	return result, nil
}

func runReconcile(ctx context.Context, cfg config) (reconcileResult, error) {
	result := reconcileResult{Status: "failed", TableCounts: map[string]tableCount{}}
	if err := validateE2eDatabaseIsolation(cfg, os.Environ()); err != nil {
		return result, err
	}
	handle, info, err := openTarget(cfg, false)
	if err != nil {
		return result, err
	}
	defer func() { _ = handle.Close() }()

	identity, err := apidb.DatabaseIdentity(cfg.databaseURL)
	if err != nil {
		return result, apidb.SafeDatabaseError(apidb.Engine(cfg.expect), "identity", err)
	}
	result.Engine = info
	result.DatabaseIdentity = identity
	result.IdentityHash = redactIdentity(identity)
	result.MarkerToken = cfg.token
	result.FailedChecks = []string{}

	markerExists := false
	for _, table := range []string{markerTable} {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}
		_ = table
	}
	tables, err := listTables(ctx, handle, cfg.expect)
	if err != nil {
		return result, err
	}
	for _, table := range tables {
		if table == markerTable {
			markerExists = true
		}
	}
	if !markerExists {
		return result, errors.New("marker table is missing: preflight did not run against this database")
	}
	var rowToken, rowEngine, rowVersion, rowIdentity string
	var recordedAt int64
	selectMarker := "SELECT token, engine, server_version, database_identity, created_at_ms FROM " + quoteIdent(cfg.expect, markerTable) + " WHERE token = " + placeholder(cfg.expect, 1)
	if err := handle.QueryRowContext(ctx, selectMarker, cfg.token).Scan(&rowToken, &rowEngine, &rowVersion, &rowIdentity, &recordedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return result, errors.New("marker token not found: this database does not belong to this E2E round")
		}
		return result, apidb.SafeDatabaseError(apidb.Engine(cfg.expect), "read marker", err)
	}
	if rowToken != cfg.token || rowEngine != cfg.expect {
		return result, errors.New("marker row does not match this E2E round/engine")
	}
	if rowIdentity != identity {
		return result, errors.New("database identity changed between preflight and reconciliation")
	}
	if rowVersion != info.ServerVersion {
		result.FailedChecks = append(result.FailedChecks, fmt.Sprintf("server version changed from %q to %q", rowVersion, info.ServerVersion))
	}
	result.MarkerRowCount = 1
	result.MarkerRecordedAt = recordedAt

	for _, table := range businessTables {
		query := "SELECT COUNT(*) FROM " + quoteIdent(cfg.expect, table)
		var count int64
		if err := handle.QueryRowContext(ctx, query).Scan(&count); err != nil {
			return result, apidb.SafeDatabaseError(apidb.Engine(cfg.expect), "count "+table, err)
		}
		entry := tableCount{Count: count, Minimum: minimumRows[table]}
		entry.OK = count >= entry.Minimum
		result.TableCounts[table] = entry
		if !entry.OK {
			result.FailedChecks = append(result.FailedChecks, fmt.Sprintf("%s has %d row(s), expected at least %d", table, count, entry.Minimum))
		}
	}
	if len(result.FailedChecks) > 0 {
		return result, fmt.Errorf("reconciliation failed: %s", strings.Join(result.FailedChecks, "; "))
	}
	result.Status = "verified"
	return result, nil
}

func writeJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: npe2eprobe preflight|reconcile")
		os.Exit(2)
	}
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "npe2eprobe: %v\n", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	switch os.Args[1] {
	case "preflight":
		result, err := runPreflight(ctx, cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "npe2eprobe preflight: %v\n", err)
			os.Exit(1)
		}
		writeJSON(result)
	case "reconcile":
		result, err := runReconcile(ctx, cfg)
		if err != nil {
			writeJSON(result)
			fmt.Fprintf(os.Stderr, "npe2eprobe reconcile: %v\n", err)
			os.Exit(1)
		}
		writeJSON(result)
	default:
		fmt.Fprintf(os.Stderr, "npe2eprobe: unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}
