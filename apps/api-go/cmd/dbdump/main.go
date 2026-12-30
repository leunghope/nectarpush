// Command dbdump prints a deterministic, type-preserving JSON dump of every
// user table in a SQLite database. It is the Go half of the Node↔Go data-layer
// parity harness (Stage 1 / T1.5); the Node half is the inline node:sqlite
// script inside scripts/go-db-parity.sh. Both sides emit the same shape and
// the shell script diffs them after `jq -S` normalization.
//
// Usage:
//
//	dbdump --db <path> [--exclude-table _prisma_migrations]
//
// Output shape:
//
//	{"tables":{"<Table>":[{"<column>":<value>,...},...],...}}
//
// Determinism and type rules (must stay in sync with the Node script):
//   - Tables come from sqlite_master (`type='table' AND name NOT LIKE 'sqlite_%'`),
//     never hard-coded, so a table missing on the Go side shows up as a diff.
//   - Tables are keyed in byte order of their name.
//   - Columns follow PRAGMA table_info order (the DDL definition order).
//   - Rows are ordered by every primary-key column ascending (composite keys in
//     key position order); tables without an explicit primary key are ordered
//     by rowid. Both sides use the same ORDER BY, so ties/duplicates can only
//     come from the database itself.
//   - INTEGER values stay JSON numbers: int64 digits exactly as stored, never
//     quoted strings and never formatted dates. This is the whole point on
//     Prisma SQLite, where DateTime columns are INTEGER milliseconds.
//   - REAL → JSON number, NULL → null, TEXT → UTF-8 string (Chinese/emoji are
//     not escaped beyond what JSON requires).
//   - BLOB → {"$blob":"<standard base64>"}; JSON has no byte type, and this
//     marker keeps blobs comparable without pretending they are text.
//   - Columns declared DATE/DATETIME/TIMESTAMP are wrapped in
//     `CASE WHEN typeof(col)='text' THEN CAST(col AS TEXT) ELSE col END`
//     because modernc.org/sqlite coerces parseable TEXT in those declared
//     types into time.Time (conn.go parseTime), while node:sqlite returns the
//     raw string. The CASE keeps the storage class native: integer stays
//     int64, text stays the original string, NULL stays NULL.
//
// The database is opened read-only via `file:<path>?mode=ro`, so a missing or
// unwritable file fails instead of being created. Any error (bad flag, missing
// file, SQL failure, unexpected driver type) is written to stderr and exits 2.
//
// Safety: dbdump only reads local SQLite files. Database URLs (and any other
// --db value that is not a local file path) are rejected, and diagnostics never
// echo the --db value, positional arguments, or raw driver errors, so a
// mistyped URL cannot leak credentials into logs or CI output.
package main

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

func main() {
	fs := flag.NewFlagSet("dbdump", flag.ContinueOnError)
	// Parse errors can echo user-supplied values; suppress them and print only
	// the fixed usage text.
	fs.SetOutput(io.Discard)
	dbPath := fs.String("db", "", "SQLite database file (opened read-only)")
	excludeTables := fs.String("exclude-table", "", "comma-separated table names to omit, e.g. _prisma_migrations")
	usage := func() {
		_, _ = fmt.Fprintln(os.Stderr, "usage: dbdump --db <path> [--exclude-table _prisma_migrations]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "dbdump: invalid arguments")
		usage()
		os.Exit(2)
	}

	if *dbPath == "" {
		fmt.Fprintln(os.Stderr, "dbdump: --db is required")
		usage()
		os.Exit(2)
	}
	if err := validateLocalSQLitePath(*dbPath); err != nil {
		fmt.Fprintf(os.Stderr, "dbdump: %v\n", err)
		os.Exit(2)
	}
	if fs.NArg() != 0 {
		// Never echo positional arguments: they may contain credentials.
		fmt.Fprintln(os.Stderr, "dbdump: unexpected arguments")
		usage()
		os.Exit(2)
	}

	if err := run(*dbPath, *excludeTables, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "dbdump: %v\n", err)
		os.Exit(2)
	}
}

// validateLocalSQLitePath rejects anything that looks like a database URL or
// SQLite URI. dbdump only accepts a local file path; accepting a URL here would
// send credentials through filesystem APIs and into error messages.
func validateLocalSQLitePath(dbPath string) error {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == "" {
		return errors.New("database path is empty")
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "://") ||
		strings.HasPrefix(lower, "mysql:") ||
		strings.HasPrefix(lower, "postgres:") ||
		strings.HasPrefix(lower, "postgresql:") ||
		strings.HasPrefix(lower, "file:") {
		return errors.New("--db must be a local SQLite file path, not a database URL")
	}
	return nil
}

// run opens dbPath read-only and writes the dump JSON to w.
// Every returned error is a credential-free classification: raw filesystem and
// driver errors can contain the path (or a URL the path was derived from) and
// are deliberately not echoed.
func run(dbPath, excludeTables string, w io.Writer) error {
	if err := validateLocalSQLitePath(dbPath); err != nil {
		return err
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return errors.New("resolve database path failed")
	}
	fi, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("database file not found")
		}
		return errors.New("database file is not accessible")
	}
	if fi.IsDir() {
		return errors.New("database path is a directory")
	}

	db, err := sql.Open("sqlite", sqliteFileURI(abs))
	if err != nil {
		return errors.New("failed to open database read-only")
	}
	defer func() { _ = db.Close() }()
	// One connection keeps the snapshot (and PRAGMA state) stable; the dump is
	// sequential anyway.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		return errors.New("failed to open database read-only")
	}

	excluded := parseExcludeList(excludeTables)

	tables, err := listTables(db)
	if err != nil {
		return err
	}

	doc := dumpDoc{Tables: make(map[string][]row, len(tables))}
	for _, table := range tables {
		if _, skip := excluded[table]; skip {
			continue
		}
		cols, err := tableColumns(db, table)
		if err != nil {
			return err
		}
		rows, err := dumpTable(db, table, cols)
		if err != nil {
			return err
		}
		doc.Tables[table] = rows
	}

	return writeJSON(w, doc)
}

// sqliteFileURI builds a read-only SQLite URI. The characters SQLite treats as
// URI syntax inside a filename are percent-escaped so ordinary paths (including
// ones with spaces or non-ASCII characters) keep working.
func sqliteFileURI(absPath string) string {
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(absPath)
	return "file:" + escaped + "?mode=ro"
}

func parseExcludeList(list string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, name := range strings.Split(list, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			out[name] = struct{}{}
		}
	}
	return out
}

// listTables returns every non-internal table, sorted by name. Reading the
// list from sqlite_master (instead of a hard-coded list) is what makes a table
// that the Go migration forgot to create visible as a parity diff.
func listTables(db *sql.DB) ([]string, error) {
	const q = `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`
	rows, err := db.Query(q)
	if err != nil {
		return nil, errors.New("list tables failed")
	}
	defer func() { _ = rows.Close() }()

	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, errors.New("list tables failed")
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.New("list tables failed")
	}
	// ORDER BY name is already byte order, but sorting here documents the
	// contract and keeps the output independent of the query plan.
	sort.Strings(tables)
	return tables, nil
}

type column struct {
	name     string
	declType string
	pkPos    int // 0 = not part of the primary key; 1..n = key position
}

type cell struct {
	name  string
	value any
}

// row marshals as an object whose keys follow the DDL column order. encoding/json
// sorts map keys, which would lose that order, so rows are marshaled by hand.
type row []cell

func (r row) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, c := range r {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := marshalJSON(c.name)
		if err != nil {
			return nil, err
		}
		val, err := marshalJSON(c.value)
		if err != nil {
			return nil, fmt.Errorf("column %s: %w", c.name, err)
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(val)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

type dumpDoc struct {
	Tables map[string][]row `json:"tables"`
}

type blobValue struct {
	Blob string `json:"$blob"`
}

// tableColumns reads the column list in cid (DDL definition) order.
func tableColumns(db *sql.DB, table string) ([]column, error) {
	const q = `SELECT name, type, pk FROM pragma_table_info(?) ORDER BY cid`
	rows, err := db.Query(q, table)
	if err != nil {
		return nil, errors.New("read table schema failed")
	}
	defer func() { _ = rows.Close() }()

	var cols []column
	for rows.Next() {
		var c column
		if err := rows.Scan(&c.name, &c.declType, &c.pkPos); err != nil {
			return nil, errors.New("read table schema failed")
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.New("read table schema failed")
	}
	if len(cols) == 0 {
		return nil, errors.New("read table schema failed: table reported no columns")
	}
	return cols, nil
}

// dumpTable selects every column in DDL order and every row in primary-key
// order, then converts each cell to its JSON-native representation.
func dumpTable(db *sql.DB, table string, cols []column) ([]row, error) {
	exprs := make([]string, len(cols))
	pkNames := make([]string, 0, len(cols))
	for i, c := range cols {
		exprs[i] = selectExpr(c)
		if c.pkPos > 0 {
			pkNames = append(pkNames, c.name)
		}
	}
	sort.SliceStable(pkNames, func(i, j int) bool {
		return pkPosOf(cols, pkNames[i]) < pkPosOf(cols, pkNames[j])
	})

	query := "SELECT " + strings.Join(exprs, ", ") + " FROM " + quoteIdent(table)
	if len(pkNames) > 0 {
		quoted := make([]string, len(pkNames))
		for i, name := range pkNames {
			quoted[i] = quoteIdent(name)
		}
		query += " ORDER BY " + strings.Join(quoted, ", ")
	} else {
		// A rowid table without an explicit PK still has a stable physical
		// order. WITHOUT ROWID tables always have a PK, so this fallback is safe.
		query += " ORDER BY rowid"
	}

	rows, err := db.Query(query)
	if err != nil {
		return nil, errors.New("dump table failed")
	}
	defer func() { _ = rows.Close() }()

	raw := make([]any, len(cols))
	dest := make([]any, len(cols))
	for i := range raw {
		dest[i] = &raw[i]
	}

	out := make([]row, 0)
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, errors.New("dump table failed")
		}
		r := make(row, len(cols))
		for i, c := range cols {
			v, err := normalizeValue(c.name, raw[i])
			if err != nil {
				return nil, fmt.Errorf("dump table failed: %v", err)
			}
			r[i] = cell{name: c.name, value: v}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.New("dump table failed")
	}
	return out, nil
}

func pkPosOf(cols []column, name string) int {
	for _, c := range cols {
		if c.name == name {
			return c.pkPos
		}
	}
	panic("pkPosOf: unknown column " + name)
}

// selectExpr keeps the stored value's native type. The CASE wrapper only
// affects DATE/DATETIME/TIMESTAMP declared columns and only exists to stop
// modernc.org/sqlite from turning parseable TEXT timestamps into time.Time
// (which would be serialized as RFC3339 and lose the original text).
func selectExpr(c column) string {
	q := quoteIdent(c.name)
	if isDateTimeDecl(c.declType) {
		return "CASE WHEN typeof(" + q + ") = 'text' THEN CAST(" + q + " AS TEXT) ELSE " + q + " END AS " + q
	}
	return q
}

func isDateTimeDecl(declType string) bool {
	switch strings.ToUpper(strings.TrimSpace(declType)) {
	case "DATE", "DATETIME", "TIMESTAMP":
		return true
	default:
		return false
	}
}

// normalizeValue maps a database/sql driver value to a JSON-safe value without
// changing its type. Only BLOB needs a marker because JSON has no byte type.
func normalizeValue(columnName string, v any) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case int64:
		return x, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, fmt.Errorf("column %s: REAL value %v cannot be represented in JSON", columnName, x)
		}
		return x, nil
	case string:
		return x, nil
	case []byte:
		return blobValue{Blob: base64.StdEncoding.EncodeToString(x)}, nil
	case bool:
		// modernc returns int64 for BOOLEAN-affinity columns; keep this branch
		// only so a driver change fails loudly instead of silently emitting
		// true/false where the Node side emits 1/0.
		return nil, fmt.Errorf("column %s: unexpected bool from driver", columnName)
	case time.Time:
		return nil, fmt.Errorf("column %s: driver coerced a value to time.Time despite the typeof() guard", columnName)
	default:
		return nil, fmt.Errorf("column %s: unsupported driver value type %T", columnName, x)
	}
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// marshalJSON encodes one value without HTML escaping, so TEXT containing
// <, > or & stays readable instead of becoming \u003c etc.
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

func writeJSON(w io.Writer, doc dumpDoc) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return errors.New("write json failed")
	}
	return nil
}
