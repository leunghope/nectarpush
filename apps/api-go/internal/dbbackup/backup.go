// Package dbbackup provides a portable logical backup format for the eight
// NectarPush application tables. It intentionally excludes both migration
// ledgers: a restore always rebuilds the target schema from the embedded,
// dialect-specific migrations and then imports the recorded rows.
package dbbackup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

const (
	backupFormat        = "nectarpush-logical-backup"
	backupVersion       = 2
	legacyBackupVersion = 1
)

// Queryer is the read-only method set shared by *sql.DB and *sql.Tx.
type Queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type record struct {
	Type      string   `json:"type"`
	Format    string   `json:"format,omitempty"`
	Version   int      `json:"version,omitempty"`
	Engine    string   `json:"engine,omitempty"`
	CreatedAt int64    `json:"createdAt,omitempty"`
	Name      string   `json:"name,omitempty"`
	Columns   []string `json:"columns,omitempty"`
	Table     string   `json:"table,omitempty"`
	Values    []any    `json:"values,omitempty"`
	Rows      int      `json:"rows,omitempty"`
	Tables    int      `json:"tables,omitempty"`
	SHA256    string   `json:"sha256,omitempty"`
}

// Options controls restore behavior. Reset is false by default: importing
// into a database with any application rows is refused.
//
// AllowLegacy alone never authorizes a legacy version 1 import: the caller
// must also supply LegacyManifest, obtained from a trusted external source
// (for example an operator-provided sidecar manifest or an independently
// recorded hash/count record). A manifest recomputed from the same archive
// being imported provides no integrity guarantee. Legacy imports are accepted
// only into a completely empty target and never together with Reset.
type Options struct {
	Reset          bool
	AllowLegacy    bool
	LegacyManifest *LegacyManifest
}

// Backup is a fully validated, in-memory logical backup. Parsing happens
// before a target connection is opened by the CLI, so invalid input cannot
// create or migrate a database.
type Backup struct {
	Header  record
	Columns map[string][]string
	Rows    map[string][]record
	Legacy  bool
	// LegacySHA256 is the SHA-256 of the exact uncompressed input bytes for a
	// version 1 archive (which has no footer). It is empty for version 2,
	// whose footer already authenticates the preceding bytes.
	LegacySHA256 string
}

// Export writes a version 2 JSON-Lines logical backup. Before writing any
// byte it validates the source schema against the frozen eight-table contract
// and every row value against the shared import contract. A malformed source
// schema or bad row data therefore fails without publishing an archive.
// Callers that need a consistent point-in-time snapshot should pass a
// read-only transaction as q.
func Export(ctx context.Context, q Queryer, engine db.Engine, w io.Writer) error {
	if q == nil {
		return errors.New("export: nil queryer")
	}
	if w == nil {
		return errors.New("export: nil writer")
	}
	if err := validateEngine(engine); err != nil {
		return fmt.Errorf("export: %w", err)
	}
	if err := validateSchema(ctx, q, engine, false); err != nil {
		return fmt.Errorf("export: %w", err)
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)

	header := record{
		Type:      "header",
		Format:    backupFormat,
		Version:   backupVersion,
		Engine:    string(engine),
		CreatedAt: time.Now().UnixMilli(),
	}
	if err := enc.Encode(header); err != nil {
		return fmt.Errorf("export: encode header: %w", err)
	}

	exported := &Backup{
		Header:  header,
		Columns: make(map[string][]string, len(appTables)),
		Rows:    make(map[string][]record, len(appTables)),
	}
	totalRows := 0

	for _, table := range appTables {
		spec := contractByTable[table]
		columns := tableColumns[table]
		rows, err := q.QueryContext(ctx, exportSelect(engine, table, columns, primaryKeys[table]))
		if err != nil {
			return fmt.Errorf("export %s: %w", table, dbFailure(engine, "export:"+table, err))
		}

		tableRecord := record{Type: "table", Name: table, Columns: append([]string(nil), columns...)}
		if err := enc.Encode(tableRecord); err != nil {
			_ = rows.Close()
			return fmt.Errorf("export %s: encode table header: %w", table, err)
		}
		exported.Columns[table] = append([]string(nil), columns...)

		rawValues := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range rawValues {
			targets[i] = &rawValues[i]
		}
		tableRows := make([]record, 0)
		rowIndex := 0
		for rows.Next() {
			rowIndex++
			if err := rows.Scan(targets...); err != nil {
				_ = rows.Close()
				return fmt.Errorf("export %s: row %d: database scan failed", table, rowIndex)
			}
			values := make([]any, len(spec.Columns))
			for i, column := range spec.Columns {
				value, convErr := normalizeDatabaseValue(engine, table, column, rawValues[i])
				if convErr != nil {
					_ = rows.Close()
					return fmt.Errorf("export %s: row %d: %w", table, rowIndex, convErr)
				}
				values[i] = value
			}
			rowRecord := record{Type: "row", Table: table, Values: values}
			if err := enc.Encode(rowRecord); err != nil {
				_ = rows.Close()
				return fmt.Errorf("export %s: row %d: encode row: %w", table, rowIndex, err)
			}
			tableRows = append(tableRows, rowRecord)
			totalRows++
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			return fmt.Errorf("export %s: %w", table, dbFailure(engine, "export:"+table, rowsErr))
		}
		_ = rows.Close()
		exported.Rows[table] = tableRows
	}

	if err := validateBackup(exported); err != nil {
		return fmt.Errorf("export: source data violates the backup contract: %w", err)
	}

	sum := sha256.Sum256(buf.Bytes())
	footer := record{
		Type:    "footer",
		Format:  backupFormat,
		Version: backupVersion,
		Tables:  len(appTables),
		Rows:    totalRows,
		SHA256:  hex.EncodeToString(sum[:]),
	}
	if err := enc.Encode(footer); err != nil {
		return fmt.Errorf("export: encode footer: %w", err)
	}

	if _, err := w.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("export: write backup: %w", err)
	}
	return nil
}

func exportSelect(engine db.Engine, table string, columns, primaryKey []string) string {
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = quoteIdent(engine, column)
	}
	order := make([]string, len(primaryKey))
	for i, column := range primaryKey {
		order[i] = quoteIdent(engine, column)
	}
	return "SELECT " + strings.Join(quoted, ", ") + " FROM " + quoteIdent(engine, table) +
		" ORDER BY " + strings.Join(order, ", ")
}

func validateEngine(engine db.Engine) error {
	switch engine {
	case db.EngineSQLite, db.EngineMySQL, db.EnginePostgres:
		return nil
	default:
		return fmt.Errorf("unsupported database engine %q", engine)
	}
}
