package dbbackup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strconv"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Independent fixture constants. These deliberately include values above
// float64's exact integer range, emoji, quotes, newlines, HTML, empty strings,
// NULLs and mixed-case identifiers. Every database test asserts against these
// hand-written expectations rather than against an exported backup file.
const (
	fixtureBigUserID     int64 = 9007199254740993 // 2^53 + 1
	fixtureBigMessageID  int64 = 9007199254740995
	fixtureBigDeliveryID int64 = 9007199254740996
	fixtureCreatedAt     int64 = 1735689600123
)

const (
	secretTextValue = "NP2-SECRET-行值-9f3a7c"
	secretErrorText = "np2-injected-sensitive-token-7d1e"
)

// fixtureRowsByTable returns the independent expected rows in canonical column
// order (see contract.go tableContracts). It returns fresh slices on every call.
func fixtureRowsByTable() map[string][][]any {
	return map[string][][]any{
		"User": {
			{
				int64(2), "bob", "Bob", nil, "user", "active", nil, "email", nil,
				false, true, false, int64(1735690000000), int64(1735690001000), fixtureCreatedAt + 1,
			},
			{
				fixtureBigUserID, "alice", "Alice 🌟 \"quoted\"\nline2 <script>", "$2a$10$fixturehash", "admin", "active",
				"alice@example.com", nil, "tok_alice_🌟", true, false, true, nil, nil, fixtureCreatedAt,
			},
		},
		"Channel": {
			{
				int64(10), fixtureBigUserID, "primary", "email", "", true,
				`{"host":"smtp.example.com","port":587,"emoji":"📡"}`, nil, fixtureCreatedAt,
			},
			{
				int64(11), int64(2), "primary", "telegram", "Telegram channel \"main\"\nsecond line", false,
				"{}", "cfg-token-🔐", fixtureCreatedAt + 1000,
			},
		},
		"Option": {
			{"feature.flags", "0"},
			{"site.name", "NectarPush 蜂鸟推送 🐦"},
		},
		"Webhook": {
			{
				int64(20), fixtureBigUserID, "hook", "https://example.com/hook/a?q=1&x=2", "primary", true,
				`{"title":"$.title"}`, "{\"text\":\"{{title}}\\n{{content}}\"}", fixtureCreatedAt,
			},
		},
		"EmailCode": {},
		"OAuthBinding": {
			{
				int64(30), int64(2), "github", "gh-ümlaut-🚀", fixtureCreatedAt,
			},
		},
		"Message": {
			{
				int64(3), int64(2), "msg-uuid-3", "", nil, nil, nil, "primary", "telegram", nil, "text", "pending", nil, fixtureCreatedAt + 2000,
			},
			{
				fixtureBigMessageID, fixtureBigUserID, "msg-uuid-big-🌟", "Hello 🌍", "desc \"quoted\"\nline",
				"<b>bold</b> & emoji 🚀\nBye", "https://example.com/path?x=1&y=2", "primary", "email",
				"user@example.com", "markdown", "sent", int64(10), fixtureCreatedAt,
			},
		},
		"MessageDelivery": {
			{
				int64(40), int64(3), nil, "primary", "failed", nil, "boom \"quoted\"\nline2 🚀", fixtureCreatedAt + 3000,
			},
			{
				fixtureBigDeliveryID, fixtureBigMessageID, int64(10), "primary", "sent", int64(1234), nil, fixtureCreatedAt,
			},
		},
	}
}

func fixtureCounts() map[string]int64 {
	counts := make(map[string]int64, len(appTables))
	for _, table := range appTables {
		counts[table] = int64(len(fixtureRowsByTable()[table]))
	}
	return counts
}

// oldTargetRowsByTable is a second, disjoint independent data set used to
// prove non-empty refusal and reset rollback preserve the previous target.
func oldTargetRowsByTable() map[string][][]any {
	return map[string][][]any{
		"User": {
			{int64(100), "old-user", "Old User", "old-hash", "admin", "active", "old@example.com", nil, "old-token",
				false, true, false, nil, nil, int64(1700000000000)},
		},
		"Channel": {
			{int64(200), int64(100), "old-channel", "email", "old description", true, `{"old":true}`, nil, int64(1700000000100)},
		},
		"Option": {
			{"old.key", "old-value"},
		},
		"Webhook": {
			{int64(300), int64(100), "old-hook", "https://old.example/hook", "old-channel", true, "{}", "{}", int64(1700000000200)},
		},
		"EmailCode": {
			{int64(400), "old@example.com", "oldcode", "login", nil, false, int64(1700003600000), int64(1700000000300)},
		},
		"OAuthBinding": {
			{int64(500), int64(100), "old-provider", "old-oauth", int64(1700000000400)},
		},
		"Message": {
			{int64(600), int64(100), "old-uuid", "old title", nil, "old content", nil, "old-channel", "email", nil,
				"markdown", "sent", int64(200), int64(1700000000500)},
		},
		"MessageDelivery": {
			{int64(700), int64(600), int64(200), "old-channel", "sent", int64(50), nil, int64(1700000000600)},
		},
	}
}

// fixtureBackup builds an in-memory Backup from the independent fixture.
func fixtureBackup(t *testing.T) *Backup {
	t.Helper()
	rowsByTable := fixtureRowsByTable()
	backup := &Backup{
		Header: record{
			Type: "header", Format: backupFormat, Version: backupVersion,
			Engine: string(db.EngineSQLite), CreatedAt: fixtureCreatedAt,
		},
		Columns: make(map[string][]string, len(appTables)),
		Rows:    make(map[string][]record, len(appTables)),
	}
	for _, table := range appTables {
		backup.Columns[table] = append([]string(nil), tableColumns[table]...)
		backup.Rows[table] = make([]record, 0, len(rowsByTable[table]))
		for _, values := range rowsByTable[table] {
			backup.Rows[table] = append(backup.Rows[table], record{
				Type: "row", Table: table, Values: append([]any(nil), values...),
			})
		}
	}
	return backup
}

func marshalArchiveObjects(t *testing.T, objects []map[string]any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, object := range objects {
		if err := enc.Encode(object); err != nil {
			t.Fatalf("encode archive object: %v", err)
		}
	}
	return buf.Bytes()
}

// sealArchiveObjects appends a correct v2 footer to header/table/row objects.
func sealArchiveObjects(t *testing.T, objects []map[string]any) []byte {
	t.Helper()
	raw := marshalArchiveObjects(t, objects)
	sum := sha256.Sum256(raw)
	rows := 0
	for _, object := range objects {
		if object["type"] == "row" {
			rows++
		}
	}
	all := make([]map[string]any, 0, len(objects)+1)
	all = append(all, objects...)
	all = append(all, map[string]any{
		"type":    "footer",
		"format":  backupFormat,
		"version": json.Number(strconv.Itoa(backupVersion)),
		"tables":  json.Number(strconv.Itoa(len(appTables))),
		"rows":    json.Number(strconv.Itoa(rows)),
		"sha256":  hex.EncodeToString(sum[:]),
	})
	return marshalArchiveObjects(t, all)
}

// fixtureArchiveObjects returns header/table/row objects without the footer.
func fixtureArchiveObjects(t *testing.T) []map[string]any {
	t.Helper()
	backup := fixtureBackup(t)
	objects := []map[string]any{{
		"type":      "header",
		"format":    backupFormat,
		"version":   json.Number(strconv.Itoa(backupVersion)),
		"engine":    string(db.EngineSQLite),
		"createdAt": json.Number(strconv.FormatInt(fixtureCreatedAt, 10)),
	}}
	for _, table := range appTables {
		columns := make([]any, len(backup.Columns[table]))
		for i, column := range backup.Columns[table] {
			columns[i] = column
		}
		objects = append(objects, map[string]any{
			"type": "table", "name": table, "columns": columns,
		})
		for _, row := range backup.Rows[table] {
			values := make([]any, len(row.Values))
			copy(values, row.Values)
			objects = append(objects, map[string]any{
				"type": "row", "table": table, "values": values,
			})
		}
	}
	return objects
}

func fixtureArchive(t *testing.T) []byte {
	t.Helper()
	return sealArchiveObjects(t, fixtureArchiveObjects(t))
}

// decodeArchiveObjects decodes JSONL archive bytes into JSON objects, keeping
// numbers as json.Number so large integers survive re-encoding.
func decodeArchiveObjects(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var objects []map[string]any
	for {
		var object map[string]any
		err := dec.Decode(&object)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode archive: %v", err)
		}
		objects = append(objects, object)
	}
	return objects
}

// ---------------------------------------------------------------------------
// Database fixture helpers
// ---------------------------------------------------------------------------

func execInsertRows(t *testing.T, handle *sql.DB, engine db.Engine, rowsByTable map[string][][]any) {
	t.Helper()
	ctx := context.Background()
	tx, err := handle.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin fixture insert: %v", err)
	}
	for _, table := range appTables {
		columns := tableColumns[table]
		quoted := make([]string, len(columns))
		marks := make([]string, len(columns))
		for i, column := range columns {
			quoted[i] = quoteIdent(engine, column)
			marks[i] = placeholder(engine, i+1)
		}
		query := "INSERT INTO " + quoteIdent(engine, table) + " (" + joinStrings(quoted, ", ") +
			") VALUES (" + joinStrings(marks, ", ") + ")"
		for _, values := range rowsByTable[table] {
			if _, err := tx.ExecContext(ctx, query, values...); err != nil {
				_ = tx.Rollback()
				t.Fatalf("insert fixture row into %s: %v", table, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit fixture insert: %v", err)
	}
}

func insertFixtureRows(t *testing.T, handle *sql.DB, engine db.Engine) {
	t.Helper()
	execInsertRows(t, handle, engine, fixtureRowsByTable())
}

func insertOldTargetRows(t *testing.T, handle *sql.DB, engine db.Engine) {
	t.Helper()
	execInsertRows(t, handle, engine, oldTargetRowsByTable())
}

func joinStrings(items []string, sep string) string {
	var out string
	for i, item := range items {
		if i > 0 {
			out += sep
		}
		out += item
	}
	return out
}

// queryRowsNormalized reads all rows in primary-key order and normalizes each
// driver value through the shared contract normalizer.
func queryRowsNormalized(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine, table string) [][]any {
	t.Helper()
	columns := tableColumns[table]
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = quoteIdent(engine, column)
	}
	order := make([]string, len(primaryKeys[table]))
	for i, column := range primaryKeys[table] {
		order[i] = quoteIdent(engine, column)
	}
	query := "SELECT " + joinStrings(quoted, ", ") + " FROM " + quoteIdent(engine, table) +
		" ORDER BY " + joinStrings(order, ", ")
	rows, err := handle.QueryContext(ctx, query)
	if err != nil {
		t.Fatalf("query %s: %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	spec := contractByTable[table]
	var result [][]any
	for rows.Next() {
		raw := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range raw {
			targets[i] = &raw[i]
		}
		if err := rows.Scan(targets...); err != nil {
			t.Fatalf("scan %s: %v", table, err)
		}
		values := make([]any, len(spec.Columns))
		for i, column := range spec.Columns {
			value, err := normalizeDatabaseValue(engine, table, column, raw[i])
			if err != nil {
				t.Fatalf("normalize %s.%s after reading database: %v", table, column.Name, err)
			}
			values[i] = value
		}
		result = append(result, values)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %s: %v", table, err)
	}
	return result
}

func tupleKeyForTest(t *testing.T, values []any) string {
	t.Helper()
	raw, err := json.Marshal(values)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return string(raw)
}

func rowsByPKForTest(t *testing.T, table string, rows [][]any) map[string][]any {
	t.Helper()
	columns := tableColumns[table]
	index := make(map[string]int, len(columns))
	for i, column := range columns {
		index[column] = i
	}
	pkColumns := primaryKeys[table]
	result := make(map[string][]any, len(rows))
	for _, row := range rows {
		keyValues := make([]any, len(pkColumns))
		for i, column := range pkColumns {
			keyValues[i] = row[index[column]]
		}
		result[tupleKeyForTest(t, keyValues)] = row
	}
	return result
}

func assertFixtureRows(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) {
	t.Helper()
	expectedRows := fixtureRowsByTable()
	expectedCounts := fixtureCounts()
	inventory, err := TargetInventory(ctx, handle, engine)
	if err != nil {
		t.Fatalf("TargetInventory: %v", err)
	}
	if !reflect.DeepEqual(inventory, expectedCounts) {
		t.Fatalf("inventory = %v, want independent fixture counts %v", inventory, expectedCounts)
	}
	for _, table := range appTables {
		rows := queryRowsNormalized(t, ctx, handle, engine, table)
		if len(rows) != len(expectedRows[table]) {
			t.Fatalf("%s has %d rows, want %d", table, len(rows), len(expectedRows[table]))
		}
		actualByPK := rowsByPKForTest(t, table, rows)
		expectedByPK := rowsByPKForTest(t, table, expectedRows[table])
		if !reflect.DeepEqual(actualByPK, expectedByPK) {
			for key, expected := range expectedByPK {
				actual, ok := actualByPK[key]
				if !ok {
					t.Fatalf("%s is missing expected primary key %s", table, key)
				}
				if !reflect.DeepEqual(actual, expected) {
					t.Fatalf("%s row %s = %#v, want independent fixture row %#v", table, key, actual, expected)
				}
			}
			t.Fatalf("%s has unexpected extra rows: %#v", table, actualByPK)
		}
	}
}

func assertOldTargetRows(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) {
	t.Helper()
	expectedRows := oldTargetRowsByTable()
	expectedCounts := make(map[string]int64, len(appTables))
	for _, table := range appTables {
		expectedCounts[table] = int64(len(expectedRows[table]))
	}
	inventory, err := TargetInventory(ctx, handle, engine)
	if err != nil {
		t.Fatalf("TargetInventory: %v", err)
	}
	if !reflect.DeepEqual(inventory, expectedCounts) {
		t.Fatalf("old-target inventory = %v, want %v", inventory, expectedCounts)
	}
	for _, table := range appTables {
		rows := queryRowsNormalized(t, ctx, handle, engine, table)
		actualByPK := rowsByPKForTest(t, table, rows)
		expectedByPK := rowsByPKForTest(t, table, expectedRows[table])
		if !reflect.DeepEqual(actualByPK, expectedByPK) {
			t.Fatalf("old-target %s rows = %#v, want %#v", table, actualByPK, expectedByPK)
		}
	}
}

// ---------------------------------------------------------------------------
// Sequence / snapshot helpers
// ---------------------------------------------------------------------------

type sequenceSnapshot struct {
	Exists  bool
	Value   int64
	Called  bool
	NextID  int64
	Primary int64
}

func readSequenceSnapshot(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) map[string]sequenceSnapshot {
	t.Helper()
	result := make(map[string]sequenceSnapshot, len(autoIncrementTables))
	for _, table := range autoIncrementTables {
		switch engine {
		case db.EngineSQLite:
			var seq int64
			err := handle.QueryRowContext(ctx, "SELECT seq FROM sqlite_sequence WHERE name = ?", table).Scan(&seq)
			if errors.Is(err, sql.ErrNoRows) {
				result[table] = sequenceSnapshot{}
				continue
			}
			if err != nil {
				t.Fatalf("read sqlite_sequence for %s: %v", table, err)
			}
			result[table] = sequenceSnapshot{Exists: true, Value: seq}
		case db.EngineMySQL:
			// Force fresh information_schema stats; otherwise MySQL 8 serves
			// AUTO_INCREMENT from a cache that can be a day old.
			conn, err := handle.Conn(ctx)
			if err != nil {
				t.Fatalf("acquire MySQL sequence connection: %v", err)
			}
			if _, err := conn.ExecContext(ctx, "SET SESSION information_schema_stats_expiry = 0"); err != nil {
				_ = conn.Close()
				t.Fatalf("refresh MySQL information_schema stats: %v", err)
			}
			var next sql.NullInt64
			if err := conn.QueryRowContext(ctx,
				"SELECT AUTO_INCREMENT FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?", table).Scan(&next); err != nil {
				_ = conn.Close()
				t.Fatalf("read MySQL AUTO_INCREMENT for %s: %v", table, err)
			}
			_ = conn.Close()
			result[table] = sequenceSnapshot{Exists: next.Valid, NextID: next.Int64}
		case db.EnginePostgres:
			var seqName sql.NullString
			if err := handle.QueryRowContext(ctx, "SELECT pg_get_serial_sequence($1, 'id')", quoteIdent(engine, table)).Scan(&seqName); err != nil {
				t.Fatalf("read PG sequence name for %s: %v", table, err)
			}
			if !seqName.Valid || seqName.String == "" {
				t.Fatalf("PG table %s has no identity sequence", table)
			}
			var last int64
			var called bool
			if err := handle.QueryRowContext(ctx, "SELECT last_value, is_called FROM "+seqName.String).Scan(&last, &called); err != nil {
				t.Fatalf("read PG sequence state for %s: %v", table, err)
			}
			result[table] = sequenceSnapshot{Exists: true, Value: last, Called: called}
		}
	}
	return result
}

func assertSequencesMatchFixture(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) {
	t.Helper()
	actual := readSequenceSnapshot(t, ctx, handle, engine)
	rowsByTable := fixtureRowsByTable()
	for _, table := range autoIncrementTables {
		var maxID int64
		for _, row := range rowsByTable[table] {
			if id, ok := row[0].(int64); ok && id > maxID {
				maxID = id
			}
		}
		got := actual[table]
		switch engine {
		case db.EngineSQLite:
			if maxID == 0 {
				if got.Exists {
					t.Fatalf("sqlite_sequence %s = %d, want absent for empty table", table, got.Value)
				}
			} else if !got.Exists || got.Value != maxID {
				t.Fatalf("sqlite_sequence %s = %+v, want seq %d", table, got, maxID)
			}
		case db.EngineMySQL:
			wantNext := maxID + 1
			if maxID == 0 {
				wantNext = 1
			}
			if !got.Exists || got.NextID != wantNext {
				t.Fatalf("MySQL AUTO_INCREMENT %s = %+v, want next %d", table, got, wantNext)
			}
		case db.EnginePostgres:
			if maxID == 0 {
				if !got.Exists || got.Value != 1 || got.Called {
					t.Fatalf("PG sequence %s = %+v, want last_value=1 is_called=false for empty table", table, got)
				}
			} else {
				exact := got.Exists && got.Value == maxID && got.Called
				restarted := got.Exists && got.Value == maxID+1 && !got.Called
				if !exact && !restarted {
					t.Fatalf("PG sequence %s = %+v, want last_value=%d is_called=true or last_value=%d is_called=false", table, got, maxID, maxID+1)
				}
			}
		}
	}
}

func assertGeneratedIDsAfterFixture(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) {
	t.Helper()
	rowsByTable := fixtureRowsByTable()
	maxID := func(table string) int64 {
		var max int64
		for _, row := range rowsByTable[table] {
			if id, ok := row[0].(int64); ok && id > max {
				max = id
			}
		}
		return max
	}
	probes := []struct {
		table   string
		columns []string
		values  []any
	}{
		{
			"User",
			[]string{"username", "displayName", "role", "status", "mustChangePassword", "allowSendEmailToOthers", "allowSaveMessage", "createdAt"},
			[]any{"probe-next-user", "Probe", "user", "active", false, false, true, fixtureCreatedAt},
		},
		{
			"Channel",
			[]string{"ownerId", "name", "type", "enabled", "config", "createdAt"},
			[]any{fixtureBigUserID, "probe-next-channel", "email", true, "{}", fixtureCreatedAt},
		},
		{
			"Webhook",
			[]string{"ownerId", "name", "link", "targetChannel", "enabled", "extractRule", "constructRule", "createdAt"},
			[]any{fixtureBigUserID, "probe-next-hook", "https://example.com/probe-next-hook", "primary", true, "{}", "{}", fixtureCreatedAt},
		},
		{
			"EmailCode",
			[]string{"email", "code", "purpose", "used", "expiresAt", "createdAt"},
			[]any{"probe@example.com", "654321", "login", false, fixtureCreatedAt + 3600000, fixtureCreatedAt},
		},
		{
			"OAuthBinding",
			[]string{"userId", "provider", "oauthId", "createdAt"},
			[]any{int64(2), "probe", "probe-oauth", fixtureCreatedAt},
		},
		{
			"Message",
			[]string{"ownerId", "uuid", "channelName", "channelType", "renderMode", "status", "createdAt"},
			[]any{fixtureBigUserID, "probe-next-message", "primary", "email", "markdown", "pending", fixtureCreatedAt},
		},
		{
			"MessageDelivery",
			[]string{"messageId", "channelName", "status", "createdAt"},
			[]any{fixtureBigMessageID, "primary", "pending", fixtureCreatedAt},
		},
	}
	for _, probe := range probes {
		quoted := make([]string, len(probe.columns))
		marks := make([]string, len(probe.columns))
		for i, column := range probe.columns {
			quoted[i] = quoteIdent(engine, column)
			marks[i] = placeholder(engine, i+1)
		}
		insert := "INSERT INTO " + quoteIdent(engine, probe.table) + " (" + joinStrings(quoted, ", ") +
			") VALUES (" + joinStrings(marks, ", ") + ")"
		want := maxID(probe.table) + 1
		var got int64
		switch engine {
		case db.EnginePostgres:
			if err := handle.QueryRowContext(ctx, insert+" RETURNING "+quoteIdent(engine, "id"), probe.values...).Scan(&got); err != nil {
				t.Fatalf("insert probe into %s: %v", probe.table, err)
			}
		default:
			result, err := handle.ExecContext(ctx, insert, probe.values...)
			if err != nil {
				t.Fatalf("insert probe into %s: %v", probe.table, err)
			}
			got, err = result.LastInsertId()
			if err != nil {
				t.Fatalf("last insert id for %s: %v", probe.table, err)
			}
		}
		if got != want {
			t.Fatalf("next generated id for %s = %d, want %d (sequence/auto-increment not aligned)", probe.table, got, want)
		}
	}
}

func assertForeignKeyEnforcement(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) {
	t.Helper()
	if engine == db.EngineSQLite {
		var enabled int
		if err := handle.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enabled); err != nil {
			t.Fatalf("read SQLite PRAGMA foreign_keys: %v", err)
		}
		if enabled != 1 {
			t.Fatalf("SQLite PRAGMA foreign_keys = %d, want 1", enabled)
		}
	}
	cases := []struct {
		name    string
		table   string
		columns []string
		values  []any
	}{
		{
			"Channel.ownerId", "Channel",
			[]string{"id", "ownerId", "name", "type", "enabled", "config", "createdAt"},
			[]any{int64(9901), int64(999999999999), "fk-probe-channel", "email", true, "{}", fixtureCreatedAt},
		},
		{
			"Webhook.ownerId", "Webhook",
			[]string{"id", "ownerId", "name", "link", "targetChannel", "enabled", "extractRule", "constructRule", "createdAt"},
			[]any{int64(9902), int64(999999999999), "fk-probe-hook", "https://example.com/fk-probe-hook", "primary", true, "{}", "{}", fixtureCreatedAt},
		},
		{
			"OAuthBinding.userId", "OAuthBinding",
			[]string{"id", "userId", "provider", "oauthId", "createdAt"},
			[]any{int64(9903), int64(999999999999), "fk-probe", "fk-probe-oauth", fixtureCreatedAt},
		},
		{
			"Message.ownerId", "Message",
			[]string{"id", "ownerId", "uuid", "channelName", "channelType", "renderMode", "status", "createdAt"},
			[]any{int64(9904), int64(999999999999), "fk-probe-message-owner", "primary", "email", "markdown", "pending", fixtureCreatedAt},
		},
		{
			"Message.channelId", "Message",
			[]string{"id", "ownerId", "uuid", "channelName", "channelType", "renderMode", "status", "channelId", "createdAt"},
			[]any{int64(9905), fixtureBigUserID, "fk-probe-message-channel", "primary", "email", "markdown", "pending", int64(999999999999), fixtureCreatedAt},
		},
		{
			"MessageDelivery.messageId", "MessageDelivery",
			[]string{"id", "messageId", "channelName", "status", "createdAt"},
			[]any{int64(9906), int64(999999999999), "primary", "pending", fixtureCreatedAt},
		},
		{
			"MessageDelivery.channelId", "MessageDelivery",
			[]string{"id", "messageId", "channelId", "channelName", "status", "createdAt"},
			[]any{int64(9907), fixtureBigMessageID, int64(999999999999), "primary", "pending", fixtureCreatedAt},
		},
	}
	for _, tc := range cases {
		quoted := make([]string, len(tc.columns))
		marks := make([]string, len(tc.columns))
		for i, column := range tc.columns {
			quoted[i] = quoteIdent(engine, column)
			marks[i] = placeholder(engine, i+1)
		}
		insert := "INSERT INTO " + quoteIdent(engine, tc.table) + " (" + joinStrings(quoted, ", ") +
			") VALUES (" + joinStrings(marks, ", ") + ")"
		if _, err := handle.ExecContext(ctx, insert, tc.values...); err == nil {
			t.Fatalf("%s: inserting dangling foreign key unexpectedly succeeded", tc.name)
		} else if !isRejectedByDatabase(engine, err) {
			t.Fatalf("%s: dangling foreign key error was not a constraint rejection: %v", tc.name, err)
		}
	}
}

// targetSnapshot is a complete observable target state used to prove that a
// rejected/failed import leaves the old target untouched.
type targetSnapshot struct {
	Inventory map[string]int64
	Rows      map[string]map[string][]any
	Sequences map[string]sequenceSnapshot
}

func snapshotTarget(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) targetSnapshot {
	t.Helper()
	inventory, err := TargetInventory(ctx, handle, engine)
	if err != nil {
		t.Fatalf("TargetInventory: %v", err)
	}
	snapshot := targetSnapshot{
		Inventory: inventory,
		Rows:      make(map[string]map[string][]any, len(appTables)),
		Sequences: readSequenceSnapshot(t, ctx, handle, engine),
	}
	for _, table := range appTables {
		snapshot.Rows[table] = rowsByPKForTest(t, table, queryRowsNormalized(t, ctx, handle, engine, table))
	}
	return snapshot
}

func snapshotsEqual(a, b targetSnapshot) bool {
	return reflect.DeepEqual(a, b)
}

func describeSnapshotDifference(t *testing.T, before, after targetSnapshot) {
	t.Helper()
	if !reflect.DeepEqual(before.Inventory, after.Inventory) {
		t.Logf("inventory before=%v after=%v", before.Inventory, after.Inventory)
	}
	if !reflect.DeepEqual(before.Sequences, after.Sequences) {
		t.Logf("sequences before=%#v after=%#v", before.Sequences, after.Sequences)
	}
	for _, table := range appTables {
		if !reflect.DeepEqual(before.Rows[table], after.Rows[table]) {
			t.Logf("%s rows before=%#v after=%#v", table, before.Rows[table], after.Rows[table])
		}
	}
}

func assertSnapshotUnchanged(t *testing.T, label string, before, after targetSnapshot) {
	t.Helper()
	if !snapshotsEqual(before, after) {
		describeSnapshotDifference(t, before, after)
		t.Fatalf("%s: target changed after failed/rejected import", label)
	}
}
