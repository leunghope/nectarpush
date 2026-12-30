package dbbackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// columnInfo is the engine-neutral description of one physical column.
type columnInfo struct {
	Name          string
	Type          string
	NotNull       bool
	AutoIncrement bool
}

// tableSchema is the physical schema of one application table as reported by
// the engine catalog. Types are normalized per engine and compared against the
// frozen backup contract.
type tableSchema struct {
	columns     []columnInfo
	primaryKey  []string
	uniques     [][]string
	foreignKeys []foreignKeySpec
}

// validateSchema verifies that all eight business tables exist and that their
// columns, declared types, nullability, primary keys, unique constraints and
// foreign keys exactly match the backup contract. Extra non-unique indexes are
// tolerated; migration ledger tables are ignored. When requireAutoIncrement
// is true (target restores), the generated-primary-key configuration and the
// SQLite sqlite_sequence table are required as well.
func validateSchema(ctx context.Context, q Queryer, engine db.Engine, requireAutoIncrement bool) error {
	if q == nil {
		return errors.New("schema validation: nil queryer")
	}
	if err := validateEngine(engine); err != nil {
		return err
	}
	if engine == db.EngineSQLite && requireAutoIncrement {
		rows, err := q.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence'")
		if err != nil {
			return dbFailure(engine, "schema:sqlite_sequence", err)
		}
		found := false
		for rows.Next() {
			found = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return dbFailure(engine, "schema:sqlite_sequence", err)
		}
		_ = rows.Close()
		if !found {
			return errors.New("target schema is missing sqlite_sequence (AUTOINCREMENT initialization)")
		}
	}
	for _, table := range appTables {
		actual, err := introspectTable(ctx, q, engine, table)
		if err != nil {
			return err
		}
		if err := compareTableSchema(engine, table, actual, requireAutoIncrement); err != nil {
			return err
		}
	}
	return nil
}

func introspectTable(ctx context.Context, q Queryer, engine db.Engine, table string) (*tableSchema, error) {
	switch engine {
	case db.EngineSQLite:
		return introspectSQLite(ctx, q, table)
	case db.EngineMySQL:
		return introspectMySQL(ctx, q, table)
	case db.EnginePostgres:
		return introspectPostgres(ctx, q, table)
	default:
		return nil, fmt.Errorf("unsupported database engine %q", engine)
	}
}

func compareTableSchema(engine db.Engine, table string, actual *tableSchema, requireAutoIncrement bool) error {
	spec := contractByTable[table]

	actualColumns := make(map[string]columnInfo, len(actual.columns))
	for _, column := range actual.columns {
		if _, duplicate := actualColumns[column.Name]; duplicate {
			return fmt.Errorf("table %s schema contains duplicate column %s", table, column.Name)
		}
		actualColumns[column.Name] = column
	}
	expectedColumns := make(map[string]bool, len(spec.Columns))
	for _, column := range spec.Columns {
		expectedColumns[column.Name] = true
	}
	for _, column := range actual.columns {
		if !expectedColumns[column.Name] {
			return fmt.Errorf("table %s schema has unexpected column %s", table, column.Name)
		}
	}
	for _, column := range spec.Columns {
		info, ok := actualColumns[column.Name]
		if !ok {
			return fmt.Errorf("table %s schema is missing column %s", table, column.Name)
		}
		wantType, err := expectedColumnType(engine, table, column)
		if err != nil {
			return err
		}
		if info.Type != wantType {
			return fmt.Errorf("table %s column %s has a database type that does not match the backup contract", table, column.Name)
		}
		if info.NotNull != column.Required {
			return fmt.Errorf("table %s column %s has nullability that does not match the backup contract", table, column.Name)
		}
		if requireAutoIncrement {
			wantAuto := column.Name == "id" && table != "Option"
			if info.AutoIncrement != wantAuto {
				return fmt.Errorf("table %s column %s has auto-increment/identity configuration that does not match the backup contract", table, column.Name)
			}
		}
	}

	if !sameOrderedStrings(actual.primaryKey, primaryKeys[table]) {
		return fmt.Errorf("table %s primary key does not match the backup contract", table)
	}

	actualUniques := canonicalConstraintSet(actual.uniques, true)
	expectedUniques := canonicalConstraintSet(uniqueConstraints[table], true)
	if !sameStringSet(actualUniques, expectedUniques) {
		return fmt.Errorf("table %s unique constraints do not match the backup contract", table)
	}

	actualFKs := canonicalForeignKeySet(actual.foreignKeys)
	expectedFKs := canonicalForeignKeySet(foreignKeys[table])
	if !sameStringSet(actualFKs, expectedFKs) {
		return fmt.Errorf("table %s foreign keys do not match the backup contract", table)
	}
	return nil
}

func expectedColumnType(engine db.Engine, table string, spec columnSpec) (string, error) {
	switch engine {
	case db.EngineSQLite:
		switch spec.Kind {
		case kindText:
			return "TEXT", nil
		case kindInteger:
			return "INTEGER", nil
		case kindBoolean:
			return "BOOLEAN", nil
		case kindTimestamp:
			return "DATETIME", nil
		}
	case db.EngineMySQL:
		switch spec.Kind {
		case kindText:
			textType, ok := textColumnTypes[table+"."+spec.Name]
			if !ok {
				return "", fmt.Errorf("internal backup contract: missing text type for %s.%s", table, spec.Name)
			}
			return textType, nil
		case kindInteger, kindTimestamp:
			return "bigint", nil
		case kindBoolean:
			return "tinyint(1)", nil
		}
	case db.EnginePostgres:
		switch spec.Kind {
		case kindText:
			textType, ok := textColumnTypes[table+"."+spec.Name]
			if !ok {
				return "", fmt.Errorf("internal backup contract: missing text type for %s.%s", table, spec.Name)
			}
			return textType, nil
		case kindInteger, kindTimestamp:
			return "bigint", nil
		case kindBoolean:
			return "boolean", nil
		}
	default:
		return "", fmt.Errorf("unsupported database engine %q", engine)
	}
	return "", fmt.Errorf("internal backup contract: unsupported column kind for %s.%s", table, spec.Name)
}

func normalizeActualType(engine db.Engine, raw string) string {
	switch engine {
	case db.EngineSQLite:
		return strings.ToUpper(strings.TrimSpace(raw))
	case db.EngineMySQL:
		return strings.ToLower(strings.TrimSpace(raw))
	case db.EnginePostgres:
		normalized := strings.ToLower(strings.TrimSpace(raw))
		normalized = strings.ReplaceAll(normalized, "character varying", "varchar")
		normalized = strings.ReplaceAll(normalized, " ", "")
		return normalized
	default:
		return strings.TrimSpace(raw)
	}
}

func sameOrderedStrings(expected, actual []string) bool {
	if len(expected) != len(actual) {
		return false
	}
	for i := range expected {
		if expected[i] != actual[i] {
			return false
		}
	}
	return true
}

// canonicalConstraintSet converts column tuples into an order-independent set
// of canonical strings. Column order inside a UNIQUE constraint does not
// change its meaning, so tuples are sorted; the set itself is compared
// exactly.
func canonicalConstraintSet(constraints [][]string, sortColumns bool) []string {
	set := make([]string, 0, len(constraints))
	for _, constraint := range constraints {
		columns := append([]string(nil), constraint...)
		if sortColumns {
			sort.Strings(columns)
		}
		set = append(set, strings.Join(columns, "\x00"))
	}
	return set
}

func canonicalForeignKeySet(fks []foreignKeySpec) []string {
	set := make([]string, 0, len(fks))
	for _, fk := range fks {
		set = append(set, strings.Join(fk.Columns, ",")+"->"+fk.RefTable+"("+strings.Join(fk.RefColumns, ",")+")")
	}
	return set
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sortedA := append([]string(nil), a...)
	sortedB := append([]string(nil), b...)
	sort.Strings(sortedA)
	sort.Strings(sortedB)
	for i := range sortedA {
		if sortedA[i] != sortedB[i] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// SQLite introspection
// ---------------------------------------------------------------------------

func introspectSQLite(ctx context.Context, q Queryer, table string) (*tableSchema, error) {
	schema := &tableSchema{}

	infoRows, err := q.QueryContext(ctx, "SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?", table)
	if err != nil {
		return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
	}
	var createSQL sql.NullString
	foundTable := false
	for infoRows.Next() {
		if err := infoRows.Scan(&createSQL); err != nil {
			_ = infoRows.Close()
			return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
		}
		foundTable = true
	}
	if err := infoRows.Err(); err != nil {
		_ = infoRows.Close()
		return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
	}
	_ = infoRows.Close()
	if !foundTable {
		return nil, fmt.Errorf("table %s is missing", table)
	}
	autoIncrement := strings.Contains(strings.ToLower(createSQL.String), "autoincrement")

	colRows, err := q.QueryContext(ctx, "PRAGMA table_info("+quoteIdent(db.EngineSQLite, table)+")")
	if err != nil {
		return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
	}
	pkOrder := make(map[string]int)
	pkCount := 0
	for colRows.Next() {
		var (
			cid      int
			name     string
			declType string
			notNull  int
			dflt     any
			pk       int
		)
		if err := colRows.Scan(&cid, &name, &declType, &notNull, &dflt, &pk); err != nil {
			_ = colRows.Close()
			return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
		}
		schema.columns = append(schema.columns, columnInfo{
			Name:          name,
			Type:          normalizeActualType(db.EngineSQLite, declType),
			NotNull:       notNull != 0,
			AutoIncrement: autoIncrement && pk > 0,
		})
		if pk > 0 {
			pkOrder[name] = pk
			if pk > pkCount {
				pkCount = pk
			}
		}
	}
	if err := colRows.Err(); err != nil {
		_ = colRows.Close()
		return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
	}
	_ = colRows.Close()
	for order := 1; order <= pkCount; order++ {
		for name, pk := range pkOrder {
			if pk == order {
				schema.primaryKey = append(schema.primaryKey, name)
			}
		}
	}

	indexRows, err := q.QueryContext(ctx, "PRAGMA index_list("+quoteIdent(db.EngineSQLite, table)+")")
	if err != nil {
		return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
	}
	type sqliteIndex struct {
		name    string
		unique  bool
		origin  string
		partial bool
	}
	var indexes []sqliteIndex
	for indexRows.Next() {
		var (
			seq     int
			name    string
			unique  int
			origin  string
			partial int
		)
		if err := indexRows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			_ = indexRows.Close()
			return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
		}
		indexes = append(indexes, sqliteIndex{name: name, unique: unique != 0, origin: origin, partial: partial != 0})
	}
	if err := indexRows.Err(); err != nil {
		_ = indexRows.Close()
		return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
	}
	_ = indexRows.Close()
	for _, index := range indexes {
		if !index.unique || index.origin == "pk" {
			continue
		}
		cols, err := sqliteIndexColumns(ctx, q, index.name, index.partial)
		if err != nil {
			return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
		}
		schema.uniques = append(schema.uniques, cols)
	}

	fkRows, err := q.QueryContext(ctx, "PRAGMA foreign_key_list("+quoteIdent(db.EngineSQLite, table)+")")
	if err != nil {
		return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
	}
	type fkPart struct {
		id       int
		seq      int
		refTable string
		from     string
		to       string
	}
	var fkParts []fkPart
	for fkRows.Next() {
		var (
			id        int
			seq       int
			refTable  string
			from      string
			to        sql.NullString
			onUpdate  sql.NullString
			onDelete  sql.NullString
			matchType sql.NullString
		)
		if err := fkRows.Scan(&id, &seq, &refTable, &from, &to, &onUpdate, &onDelete, &matchType); err != nil {
			_ = fkRows.Close()
			return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
		}
		refColumn := to.String
		if !to.Valid || refColumn == "" {
			// SQLite omits "to" when the FK references the parent's primary
			// key implicitly. All contract foreign keys reference a
			// single-column primary key, so resolve it here.
			refPK, ok := primaryKeys[refTable]
			if !ok || len(refPK) != 1 {
				_ = fkRows.Close()
				return nil, fmt.Errorf("table %s foreign key references an unrecognized target", table)
			}
			refColumn = refPK[0]
		}
		fkParts = append(fkParts, fkPart{id: id, seq: seq, refTable: refTable, from: from, to: refColumn})
	}
	if err := fkRows.Err(); err != nil {
		_ = fkRows.Close()
		return nil, dbFailure(db.EngineSQLite, "inspect:"+table, err)
	}
	_ = fkRows.Close()
	sort.Slice(fkParts, func(i, j int) bool {
		if fkParts[i].id != fkParts[j].id {
			return fkParts[i].id < fkParts[j].id
		}
		return fkParts[i].seq < fkParts[j].seq
	})
	for i := 0; i < len(fkParts); {
		j := i
		fk := foreignKeySpec{RefTable: fkParts[i].refTable}
		for j < len(fkParts) && fkParts[j].id == fkParts[i].id {
			fk.Columns = append(fk.Columns, fkParts[j].from)
			fk.RefColumns = append(fk.RefColumns, fkParts[j].to)
			j++
		}
		schema.foreignKeys = append(schema.foreignKeys, fk)
		i = j
	}

	return schema, nil
}

func sqliteIndexColumns(ctx context.Context, q Queryer, indexName string, partial bool) ([]string, error) {
	rows, err := q.QueryContext(ctx, "PRAGMA index_info("+quoteIdent(db.EngineSQLite, indexName)+")")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var columns []string
	for rows.Next() {
		var (
			seqno   int
			cid     int
			colName sql.NullString
		)
		if err := rows.Scan(&seqno, &cid, &colName); err != nil {
			return nil, err
		}
		if !colName.Valid || colName.String == "" {
			columns = append(columns, "#expression")
		} else {
			columns = append(columns, colName.String)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if partial {
		if len(columns) == 0 {
			columns = append(columns, "#partial")
		} else {
			columns[0] += "#partial"
		}
	}
	return columns, nil
}

// ---------------------------------------------------------------------------
// MySQL introspection
// ---------------------------------------------------------------------------

func introspectMySQL(ctx context.Context, q Queryer, table string) (*tableSchema, error) {
	schema := &tableSchema{}

	colRows, err := q.QueryContext(ctx,
		"SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, EXTRA FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION",
		table)
	if err != nil {
		return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
	}
	for colRows.Next() {
		var name, columnType, nullable, extra string
		if err := colRows.Scan(&name, &columnType, &nullable, &extra); err != nil {
			_ = colRows.Close()
			return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
		}
		schema.columns = append(schema.columns, columnInfo{
			Name:          name,
			Type:          normalizeActualType(db.EngineMySQL, columnType),
			NotNull:       strings.EqualFold(nullable, "NO"),
			AutoIncrement: strings.Contains(strings.ToLower(extra), "auto_increment"),
		})
	}
	if err := colRows.Err(); err != nil {
		_ = colRows.Close()
		return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
	}
	_ = colRows.Close()
	if len(schema.columns) == 0 {
		return nil, fmt.Errorf("table %s is missing", table)
	}

	pkRows, err := q.QueryContext(ctx,
		"SELECT COLUMN_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = 'PRIMARY' ORDER BY SEQ_IN_INDEX",
		table)
	if err != nil {
		return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
	}
	for pkRows.Next() {
		var name string
		if err := pkRows.Scan(&name); err != nil {
			_ = pkRows.Close()
			return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
		}
		schema.primaryKey = append(schema.primaryKey, name)
	}
	if err := pkRows.Err(); err != nil {
		_ = pkRows.Close()
		return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
	}
	_ = pkRows.Close()

	uniqueRows, err := q.QueryContext(ctx,
		"SELECT INDEX_NAME, COLUMN_NAME, SUB_PART FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND NON_UNIQUE = 0 AND INDEX_NAME <> 'PRIMARY' ORDER BY INDEX_NAME, SEQ_IN_INDEX",
		table)
	if err != nil {
		return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
	}
	uniqueMap := make(map[string][]string)
	for uniqueRows.Next() {
		var (
			indexName string
			column    sql.NullString
			subPart   sql.NullInt64
		)
		if err := uniqueRows.Scan(&indexName, &column, &subPart); err != nil {
			_ = uniqueRows.Close()
			return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
		}
		token := column.String
		if !column.Valid || token == "" {
			token = "#expression"
		}
		if subPart.Valid {
			token += "#prefix"
		}
		uniqueMap[indexName] = append(uniqueMap[indexName], token)
	}
	if err := uniqueRows.Err(); err != nil {
		_ = uniqueRows.Close()
		return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
	}
	_ = uniqueRows.Close()
	indexNames := make([]string, 0, len(uniqueMap))
	for name := range uniqueMap {
		indexNames = append(indexNames, name)
	}
	sort.Strings(indexNames)
	for _, name := range indexNames {
		schema.uniques = append(schema.uniques, uniqueMap[name])
	}

	fkRows, err := q.QueryContext(ctx,
		`SELECT CONSTRAINT_NAME, COLUMN_NAME,
		        CASE WHEN REFERENCED_TABLE_SCHEMA = DATABASE() THEN REFERENCED_TABLE_NAME ELSE CONCAT(REFERENCED_TABLE_SCHEMA, '.', REFERENCED_TABLE_NAME) END,
		        REFERENCED_COLUMN_NAME
		 FROM information_schema.KEY_COLUMN_USAGE
		 WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND REFERENCED_TABLE_NAME IS NOT NULL
		 ORDER BY CONSTRAINT_NAME, ORDINAL_POSITION`,
		table)
	if err != nil {
		return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
	}
	type fkGroup struct {
		refTable string
		columns  []string
		refs     []string
	}
	fkGroups := make(map[string]*fkGroup)
	var fkOrder []string
	for fkRows.Next() {
		var constraint, column, refTable, refColumn string
		if err := fkRows.Scan(&constraint, &column, &refTable, &refColumn); err != nil {
			_ = fkRows.Close()
			return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
		}
		group, ok := fkGroups[constraint]
		if !ok {
			group = &fkGroup{refTable: refTable}
			fkGroups[constraint] = group
			fkOrder = append(fkOrder, constraint)
		}
		group.columns = append(group.columns, column)
		group.refs = append(group.refs, refColumn)
	}
	if err := fkRows.Err(); err != nil {
		_ = fkRows.Close()
		return nil, dbFailure(db.EngineMySQL, "inspect:"+table, err)
	}
	_ = fkRows.Close()
	sort.Strings(fkOrder)
	for _, name := range fkOrder {
		group := fkGroups[name]
		schema.foreignKeys = append(schema.foreignKeys, foreignKeySpec{
			Columns: group.columns, RefTable: group.refTable, RefColumns: group.refs,
		})
	}

	return schema, nil
}

// ---------------------------------------------------------------------------
// PostgreSQL introspection
// ---------------------------------------------------------------------------

func introspectPostgres(ctx context.Context, q Queryer, table string) (*tableSchema, error) {
	schema := &tableSchema{}

	colRows, err := q.QueryContext(ctx,
		`SELECT a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull, COALESCE(a.attidentity::text, '')
		 FROM pg_attribute a
		 JOIN pg_class c ON c.oid = a.attrelid
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = current_schema() AND c.relname = $1 AND a.attnum > 0 AND NOT a.attisdropped
		 ORDER BY a.attnum`,
		table)
	if err != nil {
		return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
	}
	for colRows.Next() {
		var name, columnType string
		var notNull bool
		var identity string
		if err := colRows.Scan(&name, &columnType, &notNull, &identity); err != nil {
			_ = colRows.Close()
			return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
		}
		schema.columns = append(schema.columns, columnInfo{
			Name:          name,
			Type:          normalizeActualType(db.EnginePostgres, columnType),
			NotNull:       notNull,
			AutoIncrement: identity != "",
		})
	}
	if err := colRows.Err(); err != nil {
		_ = colRows.Close()
		return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
	}
	_ = colRows.Close()
	if len(schema.columns) == 0 {
		return nil, fmt.Errorf("table %s is missing", table)
	}

	pkRows, err := q.QueryContext(ctx,
		`SELECT a.attname
		 FROM pg_index i
		 JOIN pg_class c ON c.oid = i.indrelid
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 JOIN LATERAL unnest(i.indkey::smallint[]) WITH ORDINALITY AS k(attnum, ord) ON true
		 JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
		 WHERE n.nspname = current_schema() AND c.relname = $1 AND i.indisprimary
		 ORDER BY k.ord`,
		table)
	if err != nil {
		return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
	}
	for pkRows.Next() {
		var name string
		if err := pkRows.Scan(&name); err != nil {
			_ = pkRows.Close()
			return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
		}
		schema.primaryKey = append(schema.primaryKey, name)
	}
	if err := pkRows.Err(); err != nil {
		_ = pkRows.Close()
		return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
	}
	_ = pkRows.Close()

	uniqueRows, err := q.QueryContext(ctx,
		`SELECT idx.relname,
		        COALESCE(a.attname, '#expression') || CASE WHEN i.indpred IS NOT NULL THEN '#partial' ELSE '' END,
		        k.ord
		 FROM pg_index i
		 JOIN pg_class c ON c.oid = i.indrelid
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 JOIN pg_class idx ON idx.oid = i.indexrelid
		 JOIN LATERAL unnest(i.indkey::smallint[]) WITH ORDINALITY AS k(attnum, ord) ON true
		 LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
		 WHERE n.nspname = current_schema() AND c.relname = $1 AND i.indisunique AND NOT i.indisprimary AND i.indisvalid
		 ORDER BY idx.relname, k.ord`,
		table)
	if err != nil {
		return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
	}
	uniqueMap := make(map[string][]string)
	for uniqueRows.Next() {
		var indexName, column string
		var ord int
		if err := uniqueRows.Scan(&indexName, &column, &ord); err != nil {
			_ = uniqueRows.Close()
			return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
		}
		uniqueMap[indexName] = append(uniqueMap[indexName], column)
	}
	if err := uniqueRows.Err(); err != nil {
		_ = uniqueRows.Close()
		return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
	}
	_ = uniqueRows.Close()
	indexNames := make([]string, 0, len(uniqueMap))
	for name := range uniqueMap {
		indexNames = append(indexNames, name)
	}
	sort.Strings(indexNames)
	for _, name := range indexNames {
		schema.uniques = append(schema.uniques, uniqueMap[name])
	}

	fkRows, err := q.QueryContext(ctx,
		`SELECT con.conname, a.attname, ra.attname,
		        CASE WHEN rn.nspname = current_schema() THEN r.relname ELSE rn.nspname || '.' || r.relname END,
		        k.ord
		 FROM pg_constraint con
		 JOIN pg_class c ON c.oid = con.conrelid
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 JOIN pg_class r ON r.oid = con.confrelid
		 JOIN pg_namespace rn ON rn.oid = r.relnamespace
		 JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord) ON true
		 JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum
		 JOIN pg_attribute ra ON ra.attrelid = con.confrelid AND ra.attnum = con.confkey[k.ord::int]
		 WHERE con.contype = 'f' AND n.nspname = current_schema() AND c.relname = $1
		 ORDER BY con.conname, k.ord`,
		table)
	if err != nil {
		return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
	}
	type fkGroup struct {
		refTable string
		columns  []string
		refs     []string
	}
	fkGroups := make(map[string]*fkGroup)
	var fkOrder []string
	for fkRows.Next() {
		var constraint, column, refColumn, refTable string
		var ord int
		if err := fkRows.Scan(&constraint, &column, &refColumn, &refTable, &ord); err != nil {
			_ = fkRows.Close()
			return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
		}
		group, ok := fkGroups[constraint]
		if !ok {
			group = &fkGroup{refTable: refTable}
			fkGroups[constraint] = group
			fkOrder = append(fkOrder, constraint)
		}
		group.columns = append(group.columns, column)
		group.refs = append(group.refs, refColumn)
	}
	if err := fkRows.Err(); err != nil {
		_ = fkRows.Close()
		return nil, dbFailure(db.EnginePostgres, "inspect:"+table, err)
	}
	_ = fkRows.Close()
	sort.Strings(fkOrder)
	for _, name := range fkOrder {
		group := fkGroups[name]
		schema.foreignKeys = append(schema.foreignKeys, foreignKeySpec{
			Columns: group.columns, RefTable: group.refTable, RefColumns: group.refs,
		})
	}

	return schema, nil
}

// TargetInventory reports how many rows each of the eight business tables
// currently holds. Missing tables count as zero; the function never creates
// tables or applies migrations.
func TargetInventory(ctx context.Context, handle *sql.DB, engine db.Engine) (map[string]int64, error) {
	if handle == nil {
		return nil, errors.New("target inventory: nil database handle")
	}
	if err := validateEngine(engine); err != nil {
		return nil, err
	}
	return inventoryOn(ctx, handle, engine)
}

// inventoryOn is the shared implementation used by TargetInventory and by the
// in-transaction legacy/empty-target check.
func inventoryOn(ctx context.Context, q Queryer, engine db.Engine) (map[string]int64, error) {
	inventory := make(map[string]int64, len(appTables))
	for _, table := range appTables {
		inventory[table] = 0
	}
	if q == nil {
		return nil, errors.New("target inventory: nil queryer")
	}
	existing := make(map[string]bool, len(appTables))
	var query string
	switch engine {
	case db.EngineSQLite:
		query = "SELECT name FROM sqlite_master WHERE type = 'table'"
	case db.EngineMySQL:
		query = "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE()"
	case db.EnginePostgres:
		query = "SELECT tablename FROM pg_tables WHERE schemaname = current_schema()"
	default:
		return nil, fmt.Errorf("unsupported database engine %q", engine)
	}
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, dbFailure(engine, "inventory:list", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return nil, dbFailure(engine, "inventory:list", err)
		}
		if appTableSet[name] {
			existing[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, dbFailure(engine, "inventory:list", err)
	}
	_ = rows.Close()

	for _, table := range appTables {
		if !existing[table] {
			continue
		}
		rows, err := q.QueryContext(ctx, "SELECT COUNT(*) FROM "+quoteIdent(engine, table))
		if err != nil {
			return nil, dbFailure(engine, "inventory:"+table, err)
		}
		var count int64
		if rows.Next() {
			if scanErr := rows.Scan(&count); scanErr != nil {
				_ = rows.Close()
				return nil, dbFailure(engine, "inventory:"+table, scanErr)
			}
		} else if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			return nil, dbFailure(engine, "inventory:"+table, rowsErr)
		}
		_ = rows.Close()
		inventory[table] = count
	}
	return inventory, nil
}
