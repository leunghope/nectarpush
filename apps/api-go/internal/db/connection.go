package db

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// Engine identifies the SQL dialect used behind a *sql.DB.
type Engine string

const (
	EngineSQLite   Engine = "sqlite"
	EngineMySQL    Engine = "mysql"
	EnginePostgres Engine = "postgres"
)

// SQLExecutor is the common method set of *sql.DB, *sql.Conn and *sql.Tx.
// Generated sqlc packages use an identical interface, so values can be passed
// to the dialect-specific constructors without reflection.
type SQLExecutor interface {
	ExecContext(context.Context, string, ...interface{}) (sql.Result, error)
	PrepareContext(context.Context, string) (*sql.Stmt, error)
	QueryContext(context.Context, string, ...interface{}) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
}

// engines binds pools opened through OpenDatabase/OpenSQLite to their dialect.
// The historical business constructors accept *sql.DB directly, so keeping the
// binding beside the pool lets them use db.Queries(database) without changing
// their public signatures or the SQLite-only test helpers that call db.New.
var engines sync.Map // map[*sql.DB]Engine

func registerEngine(handle *sql.DB, engine Engine) {
	if handle != nil {
		engines.Store(handle, engine)
	}
}

// EngineOf returns the registered engine, defaulting to SQLite for pools
// opened directly by legacy tests with sql.Open("sqlite", ...).
func EngineOf(handle *sql.DB) Engine {
	if handle == nil {
		return EngineSQLite
	}
	if value, ok := engines.Load(handle); ok {
		return value.(Engine)
	}
	return EngineSQLite
}

// ForDB returns an engine-aware view of the database's generated queries.
func ForDB(handle *sql.DB) Querier {
	return NewQuerier(EngineOf(handle), handle)
}

// TxQueries returns an engine-aware query view bound to a transaction.
func TxQueries(handle *sql.DB, tx *sql.Tx) Querier {
	engine := EngineOf(handle)
	return NewQuerier(engine, tx)
}

// NewQuerier builds a query adapter for an explicit engine and executor.
func NewQuerier(engine Engine, executor SQLExecutor) Querier {
	switch engine {
	case EngineMySQL:
		return newMySQLQuerier(executor)
	case EnginePostgres:
		return newPostgresQuerier(executor)
	default:
		return New(executor)
	}
}

// BeginTx starts a transaction and returns the matching query adapter. Dialect
// modules that need both the *sql.Tx and the typed queries use this helper.
func BeginTx(ctx context.Context, handle *sql.DB, opts *sql.TxOptions) (*sql.Tx, Querier, error) {
	tx, err := handle.BeginTx(ctx, opts)
	if err != nil {
		return nil, nil, err
	}
	return tx, NewQuerier(EngineOf(handle), tx), nil
}

// ParseDatabaseURL classifies the database URL and returns the dialect and the
// driver-specific DSN. SQLite keeps accepting plain paths and file: URLs.
//
// An empty URL is rejected instead of falling back to SQLite: a missing or
// accidentally empty DATABASE_URL must never create a local database file.
// MySQL and PostgreSQL URLs are normalized to a canonical DSN, then read back
// through the real driver parser (mysql.ParseDSN / pgx.ParseConfig) so the
// effective host, port, database, identity and TLS settings are verified
// before any connection is attempted. Conflicting query overrides, duplicate
// parameters, implicit plaintext and non-verifying TLS modes are rejected.
func ParseDatabaseURL(databaseURL string) (Engine, string, error) {
	raw := strings.TrimSpace(databaseURL)
	if raw == "" {
		return "", "", errors.New("database URL is empty")
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "mysql://"):
		cfg, dsn, err := parseMySQLURL(raw)
		if err != nil {
			return "", "", err
		}
		_ = cfg
		return EngineMySQL, dsn, nil
	case strings.HasPrefix(lower, "postgres://"), strings.HasPrefix(lower, "postgresql://"):
		cfg, dsn, err := parsePostgresURL(raw)
		if err != nil {
			return "", "", err
		}
		_ = cfg
		return EnginePostgres, dsn, nil
	case strings.HasPrefix(lower, "file:"):
		path, err := DatabasePath(raw)
		if err != nil {
			return "", "", err
		}
		return EngineSQLite, path, nil
	default:
		if hasURLScheme(raw) || looksLikeScheme(raw) {
			return "", "", errors.New("unsupported database scheme (expected sqlite/file, mysql://, postgres:// or postgresql://)")
		}
		if looksLikePostgresKeyValue(raw) {
			return "", "", errors.New("postgres keyword/value connection strings are not supported; use a postgres:// URL")
		}
		path, err := DatabasePath(raw)
		if err != nil {
			return "", "", err
		}
		return EngineSQLite, path, nil
	}
}

func hasURLScheme(raw string) bool {
	return strings.Contains(raw, "://")
}

// looksLikeScheme catches malformed remote URLs such as "mysql:/db" that have
// a URI scheme but no authority. Treating those as relative SQLite paths is
// unsafe: a typo would silently create a local database.
func looksLikeScheme(raw string) bool {
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 {
		return false
	}
	for i, r := range raw[:colon] {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '+' && r != '-' && r != '.' {
			return false
		}
		if i == 0 && (r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// looksLikePostgresKeyValue recognizes libpq keyword/value connection strings
// ("host=... dbname=... user=...") so they are rejected as PostgreSQL config
// instead of being mistaken for a relative SQLite filename.
func looksLikePostgresKeyValue(raw string) bool {
	lower := strings.ToLower(raw)
	for _, key := range []string{
		"host", "hostaddr", "port", "dbname", "database", "user", "password",
		"sslmode", "sslrootcert", "service", "passfile",
	} {
		needle := key + "="
		for offset := 0; offset < len(lower); {
			idx := strings.Index(lower[offset:], needle)
			if idx < 0 {
				break
			}
			pos := offset + idx
			if pos == 0 || lower[pos-1] == ' ' || lower[pos-1] == '\t' || lower[pos-1] == '\n' {
				return true
			}
			offset = pos + len(needle)
		}
	}
	return false
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.Trim(host, "[]")
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// canonicalIdentityHost normalizes host spellings that refer to the same
// endpoint for DatabaseIdentity comparisons. Only the well-known loopback
// aliases are merged; distinct loopback addresses (for example 127.0.0.2 used
// by TLS hostname-mismatch tests) stay distinct.
func canonicalIdentityHost(host string) string {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" {
		return "127.0.0.1"
	}
	if ip := net.ParseIP(h); ip != nil {
		// localhost, 127.0.0.1 and ::1 are the same loopback identity token.
		if ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback) {
			return "127.0.0.1"
		}
		return ip.String()
	}
	return h
}

// allowInsecureDatabase is an explicit, test-only opt-in for plaintext
// database connections across a non-loopback isolated test network. Production
// deployments must leave it unset and use verified TLS.
func allowInsecureDatabase() bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv("NP_ALLOW_INSECURE_DB")))
	return value == "1" || value == "true" || value == "yes"
}

// postgresEnvVars are the libpq/pgx environment variables that could silently
// change the effective connection identity, host, credentials or TLS mode.
// The app requires the URL to be the single source of truth, so inheriting any
// of these from the process environment is rejected.
var postgresEnvVars = []string{
	"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE",
	"PGAPPNAME", "PGCONNECT_TIMEOUT", "PGSSLMODE", "PGSSLKEY", "PGSSLCERT",
	"PGSSLSNI", "PGSSLROOTCERT", "PGSSLPASSWORD", "PGSSLNEGOTIATION",
	"PGTARGETSESSIONATTRS", "PGSERVICE", "PGSERVICEFILE", "PGTZ", "PGOPTIONS",
}

func rejectPostgresEnvInheritance() error {
	for _, name := range postgresEnvVars {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			return fmt.Errorf("invalid postgres database configuration: environment variable %s must not override the connection URL", name)
		}
	}
	return nil
}

func validatePort(port string) int {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return 0
	}
	return n
}

func validateDatabaseName(name string) bool {
	return name != "" && !strings.ContainsAny(name, "/\x00\r\n")
}

func validateQueryValues(query url.Values, allowed map[string]bool) error {
	for key, values := range query {
		if !allowed[key] {
			return fmt.Errorf("unsupported or conflicting query parameter %q", key)
		}
		if len(values) != 1 {
			return fmt.Errorf("duplicate query parameter %q", key)
		}
		if strings.ContainsAny(values[0], "\x00\r\n") {
			return fmt.Errorf("invalid query parameter %q", key)
		}
	}
	return nil
}

// mysqlCACertificates caches CA registrations by content-derived key. The key
// is derived only from the parsed certificate DER bytes, so re-registering the
// same CA is idempotent and two different CA bundles can never collide on the
// same key. The digest check below remains as a defensive invariant in case a
// future key scheme is introduced.
var (
	mysqlCAsMu sync.Mutex
	mysqlCAs   = map[string]string{} // registration key -> canonical certificate digest
)

func canonicalCertificateDigest(pemBytes []byte) ([]*x509.Certificate, string, error) {
	var certs []*x509.Certificate
	rest := pemBytes
	for {
		block, remaining := pem.Decode(rest)
		if block == nil {
			break
		}
		rest = remaining
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, "", errors.New("CA certificate file contains an invalid certificate")
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, "", errors.New("CA certificate file contains no valid certificate")
	}
	seen := make(map[string]struct{}, len(certs))
	encoded := make([]string, 0, len(certs))
	for _, cert := range certs {
		der := hex.EncodeToString(cert.Raw)
		if _, ok := seen[der]; ok {
			continue
		}
		seen[der] = struct{}{}
		encoded = append(encoded, der)
	}
	sort.Strings(encoded)
	hasher := sha256.New()
	for _, der := range encoded {
		_, _ = hasher.Write([]byte(der))
		_, _ = hasher.Write([]byte{'\n'})
	}
	return certs, hex.EncodeToString(hasher.Sum(nil)), nil
}

// registerMySQLCA loads a private CA and registers a hostname-verifying TLS
// configuration with go-sql-driver. The registration key is derived from the
// canonical CA certificate bytes, so it is deterministic, idempotent for the
// same certificate set, and never contains credentials. The TLS config keeps
// the default (system-roots) behavior replaced by this CA pool and enables
// full chain + hostname verification.
func registerMySQLCA(caPath string) (string, error) {
	pemBytes, err := os.ReadFile(caPath)
	if err != nil {
		return "", errors.New("mysql CA certificate file could not be read")
	}
	certs, digest, err := canonicalCertificateDigest(pemBytes)
	if err != nil {
		return "", fmt.Errorf("invalid mysql CA certificate: %w", err)
	}
	key := "nectarpush-ca-" + digest[:32]

	mysqlCAsMu.Lock()
	defer mysqlCAsMu.Unlock()
	if existing, ok := mysqlCAs[key]; ok {
		if existing != digest {
			return "", errors.New("invalid mysql CA certificate: registration key conflict")
		}
		// Already registered with the same certificates: idempotent no-op.
		return key, nil
	}
	pool := x509.NewCertPool()
	for _, cert := range certs {
		pool.AddCert(cert)
	}
	cfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if err := mysql.RegisterTLSConfig(key, cfg); err != nil {
		return "", errors.New("invalid mysql CA certificate configuration")
	}
	mysqlCAs[key] = digest
	return key, nil
}

// mysqlAllowedQueryParams is the complete allowlist of MySQL URL query
// parameters. Everything else (including driver security toggles such as
// allowFallbackToPlaintext, parseTime, multiStatements, allowCleartextPasswords
// or allowAllFiles) is rejected instead of being passed through.
var mysqlAllowedQueryParams = map[string]bool{
	"tls": true, "ssl-ca": true, "sslrootcert": true,
	"charset": true, "collation": true, "loc": true,
	"timeout": true, "readTimeout": true, "writeTimeout": true,
}

// parseMySQLURL parses and normalizes a mysql:// URL into a canonical DSN and
// verifies the effective result through mysql.ParseDSN before returning.
func parseMySQLURL(raw string) (*mysql.Config, string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || !strings.EqualFold(u.Scheme, "mysql") {
		return nil, "", errors.New("invalid mysql database URL")
	}
	if u.User == nil || u.User.Username() == "" {
		return nil, "", errors.New("invalid mysql database URL: an explicit username is required")
	}
	if u.Host == "" {
		return nil, "", errors.New("invalid mysql database URL: host is required")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || strings.ContainsAny(host, " /\\,;\t\r\n\x00") {
		return nil, "", errors.New("invalid mysql database URL: host is invalid")
	}
	port := u.Port()
	if port == "" {
		port = "3306"
	}
	portNumber := validatePort(port)
	if portNumber == 0 {
		return nil, "", errors.New("invalid mysql database URL: port is invalid")
	}
	port = strconv.Itoa(portNumber)
	dbName := strings.TrimPrefix(u.Path, "/")
	if !validateDatabaseName(dbName) {
		return nil, "", errors.New("invalid mysql database URL: database name is invalid")
	}
	username := u.User.Username()
	password, _ := u.User.Password()

	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, "", errors.New("invalid mysql database URL query")
	}
	if err := validateQueryValues(query, mysqlAllowedQueryParams); err != nil {
		return nil, "", fmt.Errorf("invalid mysql database URL: %w", err)
	}

	caA := strings.TrimSpace(query.Get("ssl-ca"))
	caB := strings.TrimSpace(query.Get("sslrootcert"))
	caPath := ""
	switch {
	case caA != "" && caB != "":
		if filepath.Clean(caA) != filepath.Clean(caB) {
			return nil, "", errors.New("invalid mysql database URL: conflicting ssl-ca and sslrootcert values")
		}
		caPath = caA
	case caA != "":
		caPath = caA
	case caB != "":
		caPath = caB
	}

	loopback := isLoopbackHost(net.JoinHostPort(host, port))
	tlsMode := ""
	if values, ok := query["tls"]; ok {
		tlsMode = strings.ToLower(strings.TrimSpace(values[0]))
		if tlsMode == "" {
			return nil, "", errors.New("invalid mysql database URL: tls must be true or false")
		}
	}
	if tlsMode == "" {
		if caPath != "" {
			tlsMode = "true"
		} else if loopback {
			return nil, "", errors.New("mysql loopback connections require explicit tls=false (isolated tests) or tls=true")
		} else {
			tlsMode = "true"
		}
	}
	switch tlsMode {
	case "true":
		// System roots (or the explicit CA below) plus full hostname verification.
	case "false":
		if caPath != "" {
			return nil, "", errors.New("invalid mysql database URL: a CA certificate cannot be combined with tls=false")
		}
		if !loopback && !allowInsecureDatabase() {
			return nil, "", errors.New("mysql plaintext connections are only allowed on loopback or with an explicit isolated-test switch")
		}
	default:
		return nil, "", errors.New("mysql connections require tls=true or an explicit isolated-test tls=false")
	}

	tlsValue := tlsMode
	if tlsMode == "true" && caPath != "" {
		key, err := registerMySQLCA(caPath)
		if err != nil {
			return nil, "", err
		}
		tlsValue = key
	}

	params := url.Values{}
	params.Set("tls", tlsValue)
	// go-sql-driver v1.9.3 only knows AllowFallbackToPlaintext (DSN parameter
	// "allowFallbackToPlaintext"; there is no "fallbackToPlaintext" option).
	// Write it explicitly as false so the final driver config and DSN cannot
	// silently fall back to plaintext; "tls=preferred" (which sets it true)
	// and any user-supplied fallback parameter are rejected above.
	params.Set("allowFallbackToPlaintext", "false")
	timeoutValue := "5s"
	if values, ok := query["timeout"]; ok && strings.TrimSpace(values[0]) != "" {
		timeoutValue = strings.TrimSpace(values[0])
	}
	wantTimeout, err := time.ParseDuration(timeoutValue)
	if err != nil || wantTimeout <= 0 {
		return nil, "", errors.New("invalid mysql database URL: timeout must be a positive duration")
	}
	params.Set("timeout", wantTimeout.String())
	for _, key := range []string{"charset", "collation", "loc", "readTimeout", "writeTimeout"} {
		if values, ok := query[key]; ok {
			params.Set(key, values[0])
		}
	}

	cfg := mysql.NewConfig()
	cfg.User = username
	cfg.Passwd = password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(host, port)
	cfg.DBName = dbName
	cfg.MultiStatements = false
	cfg.ParseTime = false
	cfg.AllowFallbackToPlaintext = false
	cfg.AllowCleartextPasswords = false
	dsn := cfg.FormatDSN() + "?" + params.Encode()

	parsed, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, "", errors.New("invalid mysql connection options")
	}
	if parsed.Net != "tcp" || parsed.Addr != net.JoinHostPort(host, port) || parsed.DBName != dbName ||
		parsed.User != username || parsed.Passwd != password {
		return nil, "", errors.New("invalid mysql database configuration: resolved connection identity mismatch")
	}
	if parsed.MultiStatements || parsed.ParseTime || parsed.AllowFallbackToPlaintext || parsed.AllowCleartextPasswords || parsed.AllowAllFiles {
		return nil, "", errors.New("invalid mysql database configuration: unsafe connection options were enabled")
	}
	if parsed.Timeout != wantTimeout {
		return nil, "", errors.New("invalid mysql database configuration: resolved timeout mismatch")
	}
	switch tlsMode {
	case "true":
		if parsed.TLS == nil || parsed.TLS.InsecureSkipVerify || parsed.TLSConfig != tlsValue || parsed.TLS.ServerName != host {
			return nil, "", errors.New("invalid mysql database configuration: TLS verification is not enforced")
		}
		if caPath != "" && parsed.TLS.RootCAs == nil {
			return nil, "", errors.New("invalid mysql database configuration: CA pool is missing")
		}
	case "false":
		if parsed.TLS != nil || parsed.TLSConfig != "false" {
			return nil, "", errors.New("invalid mysql database configuration: tls=false is not in effect")
		}
	}
	// Return the canonical constructed DSN (not parsed.FormatDSN()):
	// go-sql-driver keeps charset in an unexported field that FormatDSN does
	// not serialize, so re-formatting would silently drop the charset option.
	// The driver parser above has already validated every field of this DSN.
	return parsed, dsn, nil
}

// postgresAllowedQueryParams is the complete allowlist of PostgreSQL URL query
// parameters. Overrides such as host, port, dbname, user, password, passfile,
// service, sslcert, sslkey, sslnegotiation or options are rejected.
var postgresAllowedQueryParams = map[string]bool{
	"sslmode": true, "sslrootcert": true, "connect_timeout": true,
}

// parsePostgresURL parses and normalizes a postgres:// URL into a canonical
// DSN and verifies the effective result through pgx.ParseConfig. It never
// returns an error that embeds raw URLs, query values or credentials.
func parsePostgresURL(raw string) (*pgx.ConnConfig, string, error) {
	if err := rejectPostgresEnvInheritance(); err != nil {
		return nil, "", err
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || (!strings.EqualFold(u.Scheme, "postgres") && !strings.EqualFold(u.Scheme, "postgresql")) {
		return nil, "", errors.New("invalid postgres database URL")
	}
	if strings.Contains(u.Host, ",") {
		return nil, "", errors.New("invalid postgres database URL: multiple hosts are not supported")
	}
	if u.Host == "" {
		return nil, "", errors.New("invalid postgres database URL: host is required")
	}
	if u.User == nil || u.User.Username() == "" {
		return nil, "", errors.New("invalid postgres database URL: an explicit username is required")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || strings.ContainsAny(host, " /\\,;\t\r\n\x00") {
		return nil, "", errors.New("invalid postgres database URL: host is invalid")
	}
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	portNumber := validatePort(port)
	if portNumber == 0 {
		return nil, "", errors.New("invalid postgres database URL: port is invalid")
	}
	port = strconv.Itoa(portNumber)
	dbName := strings.TrimPrefix(u.Path, "/")
	if !validateDatabaseName(dbName) {
		return nil, "", errors.New("invalid postgres database URL: database name is invalid")
	}
	username := u.User.Username()
	password, hasPassword := u.User.Password()

	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, "", errors.New("invalid postgres database URL query")
	}
	if err := validateQueryValues(query, postgresAllowedQueryParams); err != nil {
		return nil, "", fmt.Errorf("invalid postgres database URL: %w", err)
	}

	loopback := isLoopbackHost(net.JoinHostPort(host, port))
	mode := strings.ToLower(strings.TrimSpace(query.Get("sslmode")))
	caPath := strings.TrimSpace(query.Get("sslrootcert"))
	if mode == "" {
		switch {
		case caPath != "":
			mode = "verify-full"
		case loopback:
			return nil, "", errors.New("postgres loopback connections require an explicit sslmode=disable (isolated tests) or sslmode=verify-full")
		default:
			mode = "verify-full"
		}
	}
	switch mode {
	case "verify-full":
		// Certificate chain and hostname are both verified.
	case "disable":
		if caPath != "" {
			return nil, "", errors.New("invalid postgres database URL: sslrootcert cannot be combined with sslmode=disable")
		}
		if !loopback && !allowInsecureDatabase() {
			return nil, "", errors.New("postgres plaintext connections are only allowed on loopback or with an explicit isolated-test switch")
		}
	default:
		return nil, "", errors.New("postgres connections require sslmode=verify-full or an explicit isolated-test sslmode=disable")
	}

	timeoutSeconds := 5
	if values, ok := query["connect_timeout"]; ok && strings.TrimSpace(values[0]) != "" {
		parsedSeconds, convErr := strconv.Atoi(strings.TrimSpace(values[0]))
		if convErr != nil || parsedSeconds < 1 || parsedSeconds > 3600 {
			return nil, "", errors.New("invalid postgres database URL: connect_timeout must be between 1 and 3600 seconds")
		}
		timeoutSeconds = parsedSeconds
	}
	if caPath != "" && caPath != "system" {
		info, statErr := os.Stat(caPath)
		if statErr != nil || !info.Mode().IsRegular() {
			return nil, "", errors.New("invalid postgres database URL: sslrootcert file could not be read")
		}
	}

	sanitized := &url.URL{
		Scheme: "postgres",
		Host:   net.JoinHostPort(host, port),
		Path:   "/" + dbName,
	}
	if hasPassword {
		sanitized.User = url.UserPassword(username, password)
	} else {
		sanitized.User = url.User(username)
	}
	params := url.Values{}
	params.Set("sslmode", mode)
	params.Set("connect_timeout", strconv.Itoa(timeoutSeconds))
	if caPath != "" {
		params.Set("sslrootcert", caPath)
	}
	sanitized.RawQuery = params.Encode()
	dsn := sanitized.String()

	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, "", errors.New("invalid postgres database configuration")
	}
	if cfg.Host != host || int(cfg.Port) != portNumber || cfg.Database != dbName || cfg.User != username {
		return nil, "", errors.New("invalid postgres database configuration: resolved connection identity mismatch")
	}
	if hasPassword {
		if cfg.Password != password {
			return nil, "", errors.New("invalid postgres database configuration: resolved credentials mismatch")
		}
	} else if cfg.Password != "" {
		return nil, "", errors.New("invalid postgres database configuration: unexpected password inherited from the environment")
	}
	if cfg.ConnectTimeout != time.Duration(timeoutSeconds)*time.Second {
		return nil, "", errors.New("invalid postgres database configuration: resolved timeout mismatch")
	}
	switch mode {
	case "verify-full":
		if cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != host {
			return nil, "", errors.New("invalid postgres database configuration: TLS verification is not enforced")
		}
		if len(cfg.Fallbacks) != 0 {
			return nil, "", errors.New("invalid postgres database configuration: plaintext fallback is not allowed")
		}
	case "disable":
		if cfg.TLSConfig != nil || len(cfg.Fallbacks) != 0 {
			return nil, "", errors.New("invalid postgres database configuration: sslmode=disable is not in effect")
		}
	}
	for _, key := range []string{
		"host", "hostaddr", "port", "dbname", "database", "user", "password", "passfile",
		"service", "servicefile", "sslmode", "sslrootcert", "sslcert", "sslkey",
		"sslnegotiation", "target_session_attrs", "options",
	} {
		if _, ok := cfg.RuntimeParams[key]; ok {
			return nil, "", errors.New("invalid postgres database configuration: connection parameters were overridden")
		}
	}
	return cfg, dsn, nil
}

// DatabaseIdentity returns a canonical identity for a database URL so callers
// can reject migrating a database onto itself even when the URLs use different
// spellings, default ports, loopback aliases, PostgreSQL query overrides or
// SQLite symlink/hardlink paths.
//
// Remote identities reflect the driver-verified effective config, contain no
// credentials, normalize default ports (3306/5432) and map localhost to
// 127.0.0.1. SQLite identities use the canonical path for a file that does not
// exist yet, and device+inode for an existing file so symlinks and hardlinks
// to the same database compare equal.
func DatabaseIdentity(databaseURL string) (string, error) {
	engine, _, err := ParseDatabaseURL(databaseURL)
	if err != nil {
		return "", err
	}
	raw := strings.TrimSpace(databaseURL)
	switch engine {
	case EngineSQLite:
		path, err := DatabasePath(raw)
		if err != nil {
			return "", err
		}
		if path == ":memory:" {
			return "sqlite::memory:", nil
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", errors.New("sqlite database path could not be resolved")
		}
		abs = filepath.Clean(abs)
		info, statErr := os.Stat(abs)
		if statErr == nil {
			if info.IsDir() {
				return "", errors.New("sqlite database path is a directory")
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				return fmt.Sprintf("sqlite:dev=%d:ino=%d", uint64(st.Dev), uint64(st.Ino)), nil
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", errors.New("sqlite database path could not be inspected")
		}
		if resolved, resolveErr := filepath.EvalSymlinks(abs); resolveErr == nil {
			abs = resolved
		} else if dirReal, dirErr := filepath.EvalSymlinks(filepath.Dir(abs)); dirErr == nil {
			abs = filepath.Join(dirReal, filepath.Base(abs))
		}
		return "sqlite:" + abs, nil
	case EngineMySQL:
		cfg, _, err := parseMySQLURL(raw)
		if err != nil {
			return "", err
		}
		host, port, err := net.SplitHostPort(cfg.Addr)
		if err != nil {
			return "", errors.New("invalid mysql database configuration: resolved address mismatch")
		}
		return "mysql://" + net.JoinHostPort(canonicalIdentityHost(host), port) + "/" + cfg.DBName, nil
	case EnginePostgres:
		cfg, _, err := parsePostgresURL(raw)
		if err != nil {
			return "", err
		}
		host := canonicalIdentityHost(cfg.Host)
		return "postgres://" + net.JoinHostPort(host, strconv.Itoa(int(cfg.Port))) + "/" + cfg.Database, nil
	default:
		return "", errors.New("unsupported database scheme (expected sqlite/file, mysql://, postgres:// or postgresql://)")
	}
}

func remoteDriverName(engine Engine) string {
	if engine == EngineMySQL {
		return "mysql"
	}
	return "pgx"
}

func configureRemotePool(handle *sql.DB) {
	// Remote database pools are bounded so a slow dependency cannot exhaust the
	// server's file descriptors or the database's connection allowance.
	handle.SetMaxOpenConns(25)
	handle.SetMaxIdleConns(5)
	handle.SetConnMaxLifetime(30 * time.Minute)
	handle.SetConnMaxIdleTime(5 * time.Minute)
}

// OpenDatabaseWithEngine opens the pool selected by the URL and records its
// dialect for the legacy *sql.DB-based module constructors.
func OpenDatabaseWithEngine(databaseURL string) (*sql.DB, Engine, error) {
	engine, dsn, err := ParseDatabaseURL(databaseURL)
	if err != nil {
		return nil, "", SafeDatabaseError("", "configuration", err)
	}
	var handle *sql.DB
	switch engine {
	case EngineMySQL, EnginePostgres:
		handle, err = sql.Open(remoteDriverName(engine), dsn)
		if err != nil {
			return nil, "", SafeDatabaseError(engine, "open", err)
		}
		configureRemotePool(handle)
	default:
		handle, err = OpenSQLite(dsn)
		if err != nil {
			return nil, "", SafeDatabaseError(engine, "open", err)
		}
	}
	registerEngine(handle, engine)
	return handle, engine, nil
}

// OpenSourceReadOnly opens an existing database as a read-only source for
// exports/backups. It never creates a missing SQLite file: the path is
// inspected first and opened with mode=ro (plus query_only/foreign_keys),
// then verified by pinging. Remote engines return a connection whose session
// enforces read-only transactions (MySQL transaction_read_only=1, PostgreSQL
// default_transaction_read_only=on), verified before returning. The caller is
// responsible for closing the returned handle.
func OpenSourceReadOnly(databaseURL string) (*sql.DB, Engine, error) {
	engine, dsn, err := ParseDatabaseURL(databaseURL)
	if err != nil {
		return nil, "", SafeDatabaseError("", "configuration", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if engine == EngineSQLite {
		handle, err := openSQLiteSourceReadOnly(dsn)
		if err != nil {
			return nil, "", err
		}
		if err := handle.PingContext(ctx); err != nil {
			_ = handle.Close()
			return nil, "", SafeDatabaseError(engine, "source", err)
		}
		return handle, engine, nil
	}

	if engine == EngineMySQL {
		dsn += "&transaction_read_only=1"
	} else {
		dsn += "&options=" + url.QueryEscape("-c default_transaction_read_only=on")
	}
	handle, err := sql.Open(remoteDriverName(engine), dsn)
	if err != nil {
		return nil, "", SafeDatabaseError(engine, "source", err)
	}
	configureRemotePool(handle)
	registerEngine(handle, engine)
	if err := handle.PingContext(ctx); err != nil {
		_ = handle.Close()
		return nil, "", SafeDatabaseError(engine, "source", err)
	}
	if err := verifyReadOnlySession(ctx, handle, engine); err != nil {
		_ = handle.Close()
		return nil, "", err
	}
	return handle, engine, nil
}

// openSQLiteSourceReadOnly opens an existing SQLite file without ever
// creating it. os.Stat runs before the driver sees the path, and the driver
// DSN uses mode=ro plus query_only as defense in depth.
func openSQLiteSourceReadOnly(path string) (*sql.DB, error) {
	if path == ":memory:" {
		return nil, SafeDatabaseError(EngineSQLite, "source", errors.New("invalid sqlite source database: in-memory databases are not supported"))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, SafeDatabaseError(EngineSQLite, "source", errors.New("invalid sqlite source database path"))
	}
	abs = filepath.Clean(abs)
	info, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, SafeDatabaseError(EngineSQLite, "source", errors.New("source database not found"))
		}
		return nil, SafeDatabaseError(EngineSQLite, "source", err)
	}
	if !info.Mode().IsRegular() {
		return nil, SafeDatabaseError(EngineSQLite, "source", errors.New("invalid sqlite source database: not a regular file"))
	}
	escaped := (&url.URL{Path: abs}).EscapedPath()
	dsn := "file:" + escaped + "?mode=ro&_pragma=foreign_keys(1)&_pragma=query_only(1)"
	handle, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, SafeDatabaseError(EngineSQLite, "source", err)
	}
	handle.SetMaxOpenConns(1)
	handle.SetMaxIdleConns(1)
	registerEngine(handle, EngineSQLite)
	return handle, nil
}

func verifyReadOnlySession(ctx context.Context, handle *sql.DB, engine Engine) error {
	readOnly := false
	switch engine {
	case EngineMySQL:
		var value int
		if err := handle.QueryRowContext(ctx, "SELECT @@session.transaction_read_only").Scan(&value); err != nil {
			return SafeDatabaseError(engine, "source", err)
		}
		readOnly = value == 1
	case EnginePostgres:
		var value string
		if err := handle.QueryRowContext(ctx, "SHOW transaction_read_only").Scan(&value); err != nil {
			return SafeDatabaseError(engine, "source", err)
		}
		readOnly = strings.EqualFold(strings.TrimSpace(value), "on")
	default:
		readOnly = true
	}
	if !readOnly {
		return SafeDatabaseError(engine, "source", errors.New("invalid source database configuration: read-only session is not active"))
	}
	return nil
}

// SafeDatabaseError converts driver, parser or connection errors into a
// small, stable description for logs and CLI output. The original error is
// deliberately not wrapped: driver messages have historically included DSNs,
// passwords, URLs and TLS file paths. Callers should pass the result (or this
// function's output) to logs instead of the raw error.
//
// The category names are part of the CLI/operations contract: TLS verification
// failures, TLS negotiation failures, invalid configuration, authentication
// failures, permission denials, source-not-found and the migration outcome
// categories are intentionally distinct so tests and operators can tell root
// causes apart.
func SafeDatabaseError(engine Engine, stage string, err error) error {
	category := classifyDatabaseError(err)
	label := strings.TrimSpace(string(engine) + " " + stage)
	if label == "" {
		label = "database"
	}
	return fmt.Errorf("%s: %s", label, category)
}

func classifyDatabaseError(err error) string {
	category := "operation failed"
	if err == nil {
		return category
	}
	text := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		strings.Contains(text, "deadline exceeded") || strings.Contains(text, "i/o timeout") ||
		strings.Contains(text, "timeout") || strings.Contains(text, "context canceled"):
		return "connection timed out"
	case strings.Contains(text, "recover interrupted migration"):
		return "migration recovery rejected"
	case strings.Contains(text, "partially applied"):
		return "migration partially applied"
	case strings.Contains(text, "commit state unknown"):
		return "migration commit state unknown"
	case strings.Contains(text, "rollback failed"):
		return "migration rollback failed"
	case strings.Contains(text, "unknown migration version"), strings.Contains(text, "checksum mismatch"),
		strings.Contains(text, "unfinished migration"), strings.Contains(text, "drift"):
		return "migration history rejected"
	case strings.Contains(text, "failed and was rolled back"), strings.Contains(text, "failed before any statement"),
		strings.Contains(text, "migration failed"):
		// A failed/rolled-back migration is usually "migration failed", but
		// when the wrapped cause is a permission denial (for example a runtime
		// account without DDL starting against an empty database) keeping the
		// root cause is more useful and is required by the least-privilege
		// boundary checks.
		if isPermissionDeniedText(text) {
			return "permission denied"
		}
		if isAuthenticationFailureText(text) {
			return "authentication failed"
		}
		return "migration failed"
	case strings.Contains(text, "x509"), strings.Contains(text, "certificate"), strings.Contains(text, "tls verification"):
		return "TLS verification failed"
	case isTLSNegotiationFailure(text):
		return "TLS negotiation failed"
	case isInvalidConfigText(text):
		return "invalid database configuration"
	case isAuthenticationFailureText(text):
		return "authentication failed"
	case isPermissionDeniedText(text):
		return "permission denied"
	case strings.Contains(text, "source database not found"):
		return "source database not found"
	case strings.Contains(text, "connection refused") || strings.Contains(text, "no such host") ||
		strings.Contains(text, "dial") || strings.Contains(text, "connect") ||
		strings.Contains(text, "broken pipe") || strings.Contains(text, "unexpected eof") ||
		strings.Contains(text, "server closed"):
		return "connection failed"
	case strings.Contains(text, "checksum mismatch"), strings.Contains(text, "unfinished migration"),
		strings.Contains(text, "drift"):
		return "migration history rejected"
	case strings.Contains(text, "unique"), strings.Contains(text, "duplicate"), strings.Contains(text, "constraint"):
		return "constraint violation"
	}
	return category
}

func isTLSNegotiationFailure(text string) bool {
	for _, pattern := range []string{
		"tls requested but server does not support tls",
		"server does not support tls",
		"does not support tls",
		"server refused tls",
		"ssl is not enabled",
		"first record does not look like a tls handshake",
		"tls handshake",
		"does not support ssl",
		"ssl connection error",
	} {
		if strings.Contains(text, pattern) {
			return true
		}
	}
	return false
}

func isInvalidConfigText(text string) bool {
	for _, pattern := range []string{
		"unsupported database scheme", "unsupported query parameter", "duplicate query parameter",
		"conflicting query parameter", "conflicting ssl-ca", "requires", "sslmode", "invalid", "plaintext",
		"explicit isolated-test", "tls must be", "tls=true", "tls=false", "cannot be combined",
		"not supported", "explicit username is required", "multiple hosts", "must be between",
		"keyword/value connection strings", "database url is empty",
	} {
		if strings.Contains(text, pattern) {
			return true
		}
	}
	return false
}

func isPermissionDeniedText(text string) bool {
	return strings.Contains(text, "permission denied") ||
		strings.Contains(text, "command denied") ||
		strings.Contains(text, "insufficient privilege") ||
		strings.Contains(text, "must be owner") ||
		strings.Contains(text, "not owner") ||
		(strings.Contains(text, "access denied for user") && strings.Contains(text, " to database")) ||
		strings.Contains(text, "unable to open database file") ||
		strings.Contains(text, "readonly database") ||
		strings.Contains(text, "read-only file system") ||
		strings.Contains(text, "operation not permitted") ||
		strings.Contains(text, "read-only transaction") ||
		strings.Contains(text, "read only transaction") ||
		strings.Contains(text, "category: permission denied")
}

func isAuthenticationFailureText(text string) bool {
	if isPermissionDeniedText(text) {
		return false
	}
	for _, pattern := range []string{
		"access denied", "authentication failed", "failed sasl", "password authentication",
		"no pg_hba.conf entry", "28p01", "28000", "1045", "using password",
	} {
		if strings.Contains(text, pattern) {
			return true
		}
	}
	return false
}

// IsUniqueViolation reports whether err is a unique/primary-key conflict from
// any supported engine. SQLite errors are strings; MySQL and PostgreSQL expose
// structured codes that survive errors.As wrapping.
func IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) && myErr.Number == 1062 {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "unique constraint failed") ||
		strings.Contains(text, "duplicate entry") ||
		strings.Contains(text, "duplicate key value") ||
		strings.Contains(text, "constraint failed: unique")
}
