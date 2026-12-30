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
	"math"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// ---------------------------------------------------------------------------
// Shared strict/archive test helpers
// ---------------------------------------------------------------------------

func archiveObjectsNoFooter(t *testing.T) []map[string]any {
	t.Helper()
	objects := decodeArchiveObjects(t, fixtureArchive(t))
	if len(objects) == 0 || objects[len(objects)-1]["type"] != "footer" {
		t.Fatal("fixture archive does not end with a footer")
	}
	return objects[:len(objects)-1]
}

func tableObjectIndexIn(t *testing.T, objects []map[string]any, table string) int {
	t.Helper()
	for i, object := range objects {
		if object["type"] == "table" && object["name"] == table {
			return i
		}
	}
	t.Fatalf("table %s not found in archive objects", table)
	return -1
}

func rowObjectIndexesIn(t *testing.T, objects []map[string]any, table string) []int {
	t.Helper()
	start := tableObjectIndexIn(t, objects, table)
	var indexes []int
	for i := start + 1; i < len(objects); i++ {
		if objects[i]["type"] == "table" || objects[i]["type"] == "footer" {
			break
		}
		if objects[i]["type"] == "row" {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

func columnIndexForTest(t *testing.T, table, column string) int {
	t.Helper()
	for i, name := range tableColumns[table] {
		if name == column {
			return i
		}
	}
	t.Fatalf("column %s.%s not in contract", table, column)
	return -1
}

func setRowValue(t *testing.T, objects []map[string]any, table string, rowOrdinal int, column string, value any) {
	t.Helper()
	indexes := rowObjectIndexesIn(t, objects, table)
	if rowOrdinal < 0 || rowOrdinal >= len(indexes) {
		t.Fatalf("row ordinal %d out of range for %s (%d rows)", rowOrdinal, table, len(indexes))
	}
	values, ok := objects[indexes[rowOrdinal]]["values"].([]any)
	if !ok {
		t.Fatal("row values is not []any")
	}
	values[columnIndexForTest(t, table, column)] = value
}

func cloneRowObject(t *testing.T, objects []map[string]any, table string, rowOrdinal int) map[string]any {
	t.Helper()
	indexes := rowObjectIndexesIn(t, objects, table)
	if rowOrdinal < 0 || rowOrdinal >= len(indexes) {
		t.Fatalf("row ordinal %d out of range for %s", rowOrdinal, table)
	}
	raw := marshalArchiveObjects(t, []map[string]any{objects[indexes[rowOrdinal]]})
	return decodeArchiveObjects(t, raw)[0]
}

func appendRowToTable(t *testing.T, objects []map[string]any, table string, row map[string]any) []map[string]any {
	t.Helper()
	start := tableObjectIndexIn(t, objects, table)
	end := start + 1
	for end < len(objects) && objects[end]["type"] != "table" {
		end++
	}
	row["type"] = "row"
	row["table"] = table
	out := make([]map[string]any, 0, len(objects)+1)
	out = append(out, objects[:end]...)
	out = append(out, row)
	out = append(out, objects[end:]...)
	return out
}

func removeTableBlock(t *testing.T, objects []map[string]any, table string) []map[string]any {
	t.Helper()
	start := tableObjectIndexIn(t, objects, table)
	end := start + 1
	for end < len(objects) && objects[end]["type"] != "table" {
		end++
	}
	out := make([]map[string]any, 0, len(objects)-(end-start))
	out = append(out, objects[:start]...)
	out = append(out, objects[end:]...)
	return out
}

func swapAdjacentTableBlocks(t *testing.T, objects []map[string]any, first, second string) []map[string]any {
	t.Helper()
	firstStart := tableObjectIndexIn(t, objects, first)
	secondStart := tableObjectIndexIn(t, objects, second)
	if secondStart <= firstStart {
		t.Fatalf("table %s does not follow %s", second, first)
	}
	for i := firstStart + 1; i < secondStart; i++ {
		if objects[i]["type"] == "table" {
			t.Fatalf("table block %s and %s are not adjacent", first, second)
		}
	}
	end := secondStart + 1
	for end < len(objects) && objects[end]["type"] != "table" {
		end++
	}
	out := make([]map[string]any, 0, len(objects))
	out = append(out, objects[:firstStart]...)
	out = append(out, objects[secondStart:end]...)
	out = append(out, objects[firstStart:secondStart]...)
	out = append(out, objects[end:]...)
	return out
}

func appendFooterWithMutation(t *testing.T, objects []map[string]any, mutate func(map[string]any)) []byte {
	t.Helper()
	raw := marshalArchiveObjects(t, objects)
	sum := sha256.Sum256(raw)
	rows := 0
	for _, object := range objects {
		if object["type"] == "row" {
			rows++
		}
	}
	footer := map[string]any{
		"type":    "footer",
		"format":  backupFormat,
		"version": json.Number(strconv.Itoa(backupVersion)),
		"tables":  json.Number(strconv.Itoa(len(appTables))),
		"rows":    json.Number(strconv.Itoa(rows)),
		"sha256":  hex.EncodeToString(sum[:]),
	}
	if mutate != nil {
		mutate(footer)
	}
	all := make([]map[string]any, 0, len(objects)+1)
	all = append(all, objects...)
	all = append(all, footer)
	return marshalArchiveObjects(t, all)
}

func mutateFooterObject(t *testing.T, data []byte, mutate func(map[string]any)) []byte {
	t.Helper()
	objects := decodeArchiveObjects(t, data)
	if len(objects) == 0 || objects[len(objects)-1]["type"] != "footer" {
		t.Fatal("archive does not end with a footer")
	}
	mutate(objects[len(objects)-1])
	return marshalArchiveObjects(t, objects)
}

func mutateArchiveLine(t *testing.T, data []byte, lineIndex int, fn func(string) string) []byte {
	t.Helper()
	text := string(data)
	trailing := strings.HasSuffix(text, "\n")
	if trailing {
		text = strings.TrimSuffix(text, "\n")
	}
	lines := strings.Split(text, "\n")
	if lineIndex < 0 || lineIndex >= len(lines) {
		t.Fatalf("line index %d out of range (%d lines)", lineIndex, len(lines))
	}
	lines[lineIndex] = fn(lines[lineIndex])
	out := strings.Join(lines, "\n")
	if trailing {
		out += "\n"
	}
	return []byte(out)
}

func archiveLines(t *testing.T, data []byte) []string {
	t.Helper()
	text := strings.TrimSuffix(string(data), "\n")
	lines := strings.Split(text, "\n")
	if len(lines) == 0 {
		t.Fatal("archive has no lines")
	}
	return lines
}

func lineWithRecordType(t *testing.T, lines []string, recordType string) int {
	t.Helper()
	for i, line := range lines {
		var object map[string]any
		dec := json.NewDecoder(strings.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&object); err != nil {
			continue
		}
		if object["type"] == recordType {
			return i
		}
	}
	t.Fatalf("no %s record in archive", recordType)
	return -1
}

func assertSafeErrorText(t *testing.T, message string) {
	t.Helper()
	forbidden := []string{
		secretTextValue,
		secretErrorText,
		"np2-sensitive",
		"alice@example.com",
		"tok_alice_",
		"NectarPush 蜂鸟推送",
		"smtp.example.com",
		"feature.flags",
		"gh-ümlaut",
		"msg-uuid-big",
	}
	for _, marker := range forbidden {
		if strings.Contains(message, marker) {
			t.Fatalf("error message leaks sensitive row data %q: %s", marker, message)
		}
	}
}

func assertParseRejects(t *testing.T, data []byte, want string) {
	t.Helper()
	backup, err := Parse(bytes.NewReader(data))
	if err == nil {
		t.Fatalf("Parse unexpectedly succeeded; rows=%d", totalRows(backup))
	}
	message := err.Error()
	if want != "" && !strings.Contains(message, want) {
		t.Fatalf("Parse error = %q, want substring %q", message, want)
	}
	assertSafeErrorText(t, message)
}

func assertParseAccepts(t *testing.T, data []byte) *Backup {
	t.Helper()
	backup, err := Parse(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Parse unexpectedly failed: %v", err)
	}
	return backup
}

func totalRows(backup *Backup) int {
	if backup == nil {
		return 0
	}
	total := 0
	for _, rows := range backup.Rows {
		total += len(rows)
	}
	return total
}

func backupTableRows(t *testing.T, backup *Backup, table string) [][]any {
	t.Helper()
	rows := backup.Rows[table]
	out := make([][]any, len(rows))
	for i, row := range rows {
		out[i] = row.Values
	}
	return out
}

func assertBackupMatchesFixture(t *testing.T, backup *Backup) {
	t.Helper()
	expected := fixtureRowsByTable()
	for _, table := range appTables {
		rows := backupTableRows(t, backup, table)
		actualByPK := rowsByPKForTest(t, table, rows)
		expectedByPK := rowsByPKForTest(t, table, expected[table])
		if !reflect.DeepEqual(actualByPK, expectedByPK) {
			t.Fatalf("table %s parsed rows = %#v, want independent fixture %#v", table, actualByPK, expectedByPK)
		}
	}
}

func openMigratedSQLiteForStrictTest(t *testing.T) *sql.DB {
	t.Helper()
	handle, engine, err := db.OpenDatabaseWithEngine(filepath.Join(t.TempDir(), "strict.db"))
	if err != nil {
		t.Fatalf("open SQLite: %v", err)
	}
	if engine != db.EngineSQLite {
		_ = handle.Close()
		t.Fatalf("engine = %q, want sqlite", engine)
	}
	t.Cleanup(func() { _ = handle.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := db.ApplyMigrations(ctx, handle); err != nil {
		t.Fatalf("migrate SQLite: %v", err)
	}
	return handle
}

// ---------------------------------------------------------------------------
// Strict parse acceptance / canonicalization
// ---------------------------------------------------------------------------

func TestParseAcceptsStrictV2AndCanonicalizes(t *testing.T) {
	data := fixtureArchive(t)
	backup := assertParseAccepts(t, data)
	if backup.Legacy {
		t.Fatal("version 2 archive marked Legacy")
	}
	if backup.LegacySHA256 != "" {
		t.Fatalf("version 2 archive carried legacy sha256 %q", backup.LegacySHA256)
	}
	if backup.Header.Version != backupVersion || backup.Header.Engine != "sqlite" || backup.Header.Format != backupFormat {
		t.Fatalf("unexpected parsed header: %+v", backup.Header)
	}
	if backup.Header.CreatedAt != fixtureCreatedAt {
		t.Fatalf("createdAt = %d, want %d", backup.Header.CreatedAt, fixtureCreatedAt)
	}
	if got := totalRows(backup); got != 12 {
		t.Fatalf("parsed total rows = %d, want 12", got)
	}
	if len(backup.Rows["EmailCode"]) != 0 {
		t.Fatalf("EmailCode parsed rows = %d, want 0", len(backup.Rows["EmailCode"]))
	}
	assertBackupMatchesFixture(t, backup)

	// A trailing newline after the footer is optional, not data.
	withoutFinalNewline := bytes.TrimSuffix(data, []byte("\n"))
	assertParseAccepts(t, withoutFinalNewline)

	// Column order in a table record is not significant; output is canonical.
	objects := archiveObjectsNoFooter(t)
	userTable := objects[tableObjectIndexIn(t, objects, "User")]
	columns := userTable["columns"].([]any)
	for i, j := 0, len(columns)-1; i < j; i, j = i+1, j-1 {
		columns[i], columns[j] = columns[j], columns[i]
	}
	for _, index := range rowObjectIndexesIn(t, objects, "User") {
		values := objects[index]["values"].([]any)
		for i, j := 0, len(values)-1; i < j; i, j = i+1, j-1 {
			values[i], values[j] = values[j], values[i]
		}
	}
	reordered := assertParseAccepts(t, sealArchiveObjects(t, objects))
	if !reflect.DeepEqual(reordered.Columns["User"], tableColumns["User"]) {
		t.Fatalf("parse did not canonicalize reordered columns: %v", reordered.Columns["User"])
	}
	assertBackupMatchesFixture(t, reordered)
}

func TestParseAcceptsLegacyV1(t *testing.T) {
	objects := archiveObjectsNoFooter(t)
	objects[0]["version"] = json.Number("1")
	raw := marshalArchiveObjects(t, objects)
	backup := assertParseAccepts(t, raw)
	if !backup.Legacy {
		t.Fatal("version 1 archive was not marked Legacy")
	}
	sum := sha256.Sum256(raw)
	if backup.LegacySHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("legacy sha256 = %q, want sha256 of the exact uncompressed input bytes", backup.LegacySHA256)
	}
	if backup.Header.Version != 1 {
		t.Fatalf("header version = %d, want 1", backup.Header.Version)
	}
	assertBackupMatchesFixture(t, backup)

	// ImportBackup must gate legacy archives: default, reset+allow, and
	// non-empty targets are covered with a real SQLite database below.
}

func TestParseRejectsMalformedArchives(t *testing.T) {
	cases := []struct {
		name  string
		want  string
		build func(t *testing.T) []byte
	}{
		{
			name:  "empty input",
			want:  "empty backup",
			build: func(t *testing.T) []byte { return nil },
		},
		{
			name: "header only without footer",
			want: "truncated backup (missing footer record)",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				return marshalArchiveObjects(t, objects[:1])
			},
		},
		{
			name: "footer missing",
			want: "truncated backup (missing footer record)",
			build: func(t *testing.T) []byte {
				return marshalArchiveObjects(t, archiveObjectsNoFooter(t))
			},
		},
		{
			name: "blank line before footer",
			want: "empty line",
			build: func(t *testing.T) []byte {
				data := fixtureArchive(t)
				lines := archiveLines(t, data)
				footerIndex := len(lines) - 1
				lines = append(lines[:footerIndex], append([]string{""}, lines[footerIndex:]...)...)
				return []byte(strings.Join(lines, "\n") + "\n")
			},
		},
		{
			name: "blank line after footer",
			want: "unexpected data after footer",
			build: func(t *testing.T) []byte {
				return append(fixtureArchive(t), '\n')
			},
		},
		{
			name: "whitespace line after footer",
			want: "unexpected data after footer",
			build: func(t *testing.T) []byte {
				return append(fixtureArchive(t), []byte("   \n")...)
			},
		},
		{
			name: "json data after footer",
			want: "unexpected data after footer",
			build: func(t *testing.T) []byte {
				return append(fixtureArchive(t), []byte(`{"type":"row","table":"User","values":[]}`+"\n")...)
			},
		},
		{
			name: "duplicate footer after footer",
			want: "unexpected data after footer",
			build: func(t *testing.T) []byte {
				lines := archiveLines(t, fixtureArchive(t))
				footer := lines[len(lines)-1]
				return append(fixtureArchive(t), []byte(footer+"\n")...)
			},
		},
		{
			name: "v1 with footer",
			want: "version 1 backups must not contain a footer",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[0]["version"] = json.Number("1")
				return appendFooterWithMutation(t, objects, func(footer map[string]any) {
					footer["version"] = json.Number("1")
				})
			},
		},
		{
			name: "v1 truncated missing last table",
			want: `truncated version 1 backup (missing table "MessageDelivery")`,
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[0]["version"] = json.Number("1")
				objects = removeTableBlock(t, objects, "MessageDelivery")
				return marshalArchiveObjects(t, objects)
			},
		},
		{
			name: "footer before all tables",
			want: "footer appears before all 8 tables are present",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects = removeTableBlock(t, objects, "MessageDelivery")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "missing header table first",
			want: "backup must start with a header record",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				return marshalArchiveObjects(t, objects[1:])
			},
		},
		{
			name: "duplicate header record",
			want: "duplicate header record",
			build: func(t *testing.T) []byte {
				data := fixtureArchive(t)
				lines := archiveLines(t, data)
				out := []string{lines[0], lines[0]}
				out = append(out, lines[1:]...)
				return []byte(strings.Join(out, "\n") + "\n")
			},
		},
		{
			name: "unknown header field",
			want: "unknown field",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[0]["extra"] = json.Number("1")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "unknown table field",
			want: "unknown field",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[tableObjectIndexIn(t, objects, "User")]["extra"] = "value"
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "unknown row field",
			want: "unknown field",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[rowObjectIndexesIn(t, objects, "User")[0]]["extra"] = "value"
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "unknown footer field",
			want: "unknown field",
			build: func(t *testing.T) []byte {
				return mutateFooterObject(t, fixtureArchive(t), func(footer map[string]any) {
					footer["extra"] = json.Number("1")
				})
			},
		},
		{
			name: "duplicate JSON key in header",
			want: "duplicate JSON key",
			build: func(t *testing.T) []byte {
				return mutateArchiveLine(t, fixtureArchive(t), 0, func(line string) string {
					if !strings.Contains(line, `"type":"header"`) {
						t.Fatalf("header line missing type field: %s", line)
					}
					return strings.Replace(line, `"type":"header"`, `"type":"header","type":"header"`, 1)
				})
			},
		},
		{
			name: "duplicate JSON key in table",
			want: "duplicate JSON key",
			build: func(t *testing.T) []byte {
				lines := archiveLines(t, fixtureArchive(t))
				index := lineWithRecordType(t, lines, "table")
				return mutateArchiveLine(t, fixtureArchive(t), index, func(line string) string {
					return strings.Replace(line, `"type":"table"`, `"type":"table","type":"table"`, 1)
				})
			},
		},
		{
			name: "duplicate JSON key in footer",
			want: "duplicate JSON key",
			build: func(t *testing.T) []byte {
				lines := archiveLines(t, fixtureArchive(t))
				index := len(lines) - 1
				return mutateArchiveLine(t, fixtureArchive(t), index, func(line string) string {
					return strings.Replace(line, `"type":"footer"`, `"type":"footer","type":"footer"`, 1)
				})
			},
		},
		{
			name: "duplicate nested JSON key in row value",
			want: "duplicate JSON key",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				index := rowObjectIndexesIn(t, objects, "User")[0]
				objects[index]["values"].([]any)[columnIndexForTest(t, "User", "username")] = json.RawMessage(`{"a":1,"a":2}`)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "unknown table name",
			want: "unknown table",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				rowIndexes := rowObjectIndexesIn(t, objects, "User")
				objects[tableObjectIndexIn(t, objects, "User")]["name"] = "Users"
				for _, index := range rowIndexes {
					objects[index]["table"] = "Users"
				}
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate table header",
			want: "duplicate table",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				start := tableObjectIndexIn(t, objects, "Channel")
				duplicate := map[string]any{
					"type": "table", "name": "Channel",
					"columns": append([]any(nil), objects[start]["columns"].([]any)...),
				}
				out := make([]map[string]any, 0, len(objects)+1)
				out = append(out, objects[:start+1]...)
				out = append(out, duplicate)
				out = append(out, objects[start+1:]...)
				return sealArchiveObjects(t, out)
			},
		},
		{
			name: "table out of order",
			want: `table "Option" is out of order`,
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects = swapAdjacentTableBlocks(t, objects, "Channel", "Option")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "row before any table",
			want: "row record appears before any table header",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				row := map[string]any{
					"type": "row", "table": "User",
					"values": []any{int64(1)},
				}
				out := make([]map[string]any, 0, len(objects)+1)
				out = append(out, objects[:1]...)
				out = append(out, row)
				out = append(out, objects[1:]...)
				return sealArchiveObjects(t, out)
			},
		},
		{
			name: "row table mismatch",
			want: "row table does not match the active table header",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[rowObjectIndexesIn(t, objects, "User")[0]]["table"] = "Channel"
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "row value count mismatch",
			want: "row value count does not match",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				index := rowObjectIndexesIn(t, objects, "User")[0]
				values := objects[index]["values"].([]any)
				objects[index]["values"] = values[:len(values)-1]
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "row values not array",
			want: `field "values" must be an array`,
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[rowObjectIndexesIn(t, objects, "User")[0]]["values"] = "not-an-array"
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "row values missing",
			want: `missing field "values"`,
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				delete(objects[rowObjectIndexesIn(t, objects, "User")[0]], "values")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "row is null",
			want: "record must be a JSON object",
			build: func(t *testing.T) []byte {
				lines := archiveLines(t, fixtureArchive(t))
				index := lineWithRecordType(t, lines, "row")
				lines[index] = "null"
				return []byte(strings.Join(lines, "\n") + "\n")
			},
		},
		{
			name: "invalid JSON row",
			want: "invalid JSON",
			build: func(t *testing.T) []byte {
				lines := archiveLines(t, fixtureArchive(t))
				index := lineWithRecordType(t, lines, "row")
				lines[index] = `{"type":"row","table":"User","values":[`
				return []byte(strings.Join(lines, "\n") + "\n")
			},
		},
		{
			name: "invalid UTF-8",
			want: "not valid UTF-8",
			build: func(t *testing.T) []byte {
				data := fixtureArchive(t)
				needle := []byte("NectarPush")
				if !bytes.Contains(data, needle) {
					t.Fatal("fixture archive lacks marker for UTF-8 replacement")
				}
				replacement := []byte{'N', 'e', 'c', 0xff, 'P', 'u', 's', 'h'}
				return bytes.Replace(data, needle, replacement, 1)
			},
		},
		{
			name: "table columns not strings",
			want: "must be an array of strings",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[tableObjectIndexIn(t, objects, "User")]["columns"] = []any{"id", json.Number("2")}
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "table columns missing",
			want: `missing field "columns"`,
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				delete(objects[tableObjectIndexIn(t, objects, "User")], "columns")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "table column set mismatch",
			want: "column set does not match",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				table := objects[tableObjectIndexIn(t, objects, "User")]
				table["columns"] = append(table["columns"].([]any), "extra")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate column in table header",
			want: "column set does not match",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				table := objects[tableObjectIndexIn(t, objects, "User")]
				columns := table["columns"].([]any)
				columns[0] = columns[1]
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "header format unsupported",
			want: "unsupported backup format",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[0]["format"] = "other-format"
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "header version unsupported",
			want: "unsupported backup version",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[0]["version"] = json.Number("3")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "header engine unsupported",
			want: "unsupported database engine",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				objects[0]["engine"] = "oracle"
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "header missing format",
			want: `missing field "format"`,
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				delete(objects[0], "format")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "footer version mismatch",
			want: "footer version does not match header version",
			build: func(t *testing.T) []byte {
				return mutateFooterObject(t, fixtureArchive(t), func(footer map[string]any) {
					footer["version"] = json.Number("3")
				})
			},
		},
		{
			name: "footer table count mismatch",
			want: "footer table count mismatch",
			build: func(t *testing.T) []byte {
				return mutateFooterObject(t, fixtureArchive(t), func(footer map[string]any) {
					footer["tables"] = json.Number("7")
				})
			},
		},
		{
			name: "footer row count mismatch",
			want: "footer row count mismatch",
			build: func(t *testing.T) []byte {
				return mutateFooterObject(t, fixtureArchive(t), func(footer map[string]any) {
					footer["rows"] = json.Number("999")
				})
			},
		},
		{
			name: "footer sha256 mismatch",
			want: "footer sha256 mismatch",
			build: func(t *testing.T) []byte {
				return mutateFooterObject(t, fixtureArchive(t), func(footer map[string]any) {
					footer["sha256"] = strings.Repeat("0", 64)
				})
			},
		},
		{
			name: "footer format mismatch",
			want: "footer has an unsupported backup format",
			build: func(t *testing.T) []byte {
				return mutateFooterObject(t, fixtureArchive(t), func(footer map[string]any) {
					footer["format"] = "other-format"
				})
			},
		},
		{
			name: "footer missing",
			want: "truncated backup (missing footer record)",
			build: func(t *testing.T) []byte {
				return marshalArchiveObjects(t, archiveObjectsNoFooter(t))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertParseRejects(t, tc.build(t), tc.want)
		})
	}
}

func TestParseRejectsEmptyBackup(t *testing.T) {
	objects := archiveObjectsNoFooter(t)
	kept := make([]map[string]any, 0, len(appTables)+1)
	kept = append(kept, objects[0])
	for _, object := range objects[1:] {
		if object["type"] == "table" {
			kept = append(kept, object)
		}
	}
	assertParseRejects(t, appendFooterWithMutation(t, kept, nil), "backup contains no rows")
}

func TestParseTruncatedPrefixes(t *testing.T) {
	data := fixtureArchive(t)
	cuts := []int{0, 1, len(data) / 8, len(data) / 4, len(data) / 2, len(data) * 3 / 4, len(data) - 2}
	for _, cut := range cuts {
		cut := cut
		if cut < 0 || cut >= len(data) {
			continue
		}
		t.Run(fmt.Sprintf("prefix_bytes_%d", cut), func(t *testing.T) {
			backup, err := Parse(bytes.NewReader(data[:cut]))
			if err == nil {
				t.Fatalf("Parse accepted truncated prefix of %d/%d bytes (rows=%d)", cut, len(data), totalRows(backup))
			}
			assertSafeErrorText(t, err.Error())
		})
	}
	// Slicing exactly after the footer but dropping the optional trailing LF
	// remains a valid archive (covered in the acceptance test).
}

func TestParseRejectsValueViolations(t *testing.T) {
	cases := []struct {
		name  string
		want  string
		build func(t *testing.T) []byte
	}{
		{
			name: "required text null",
			want: "required column is null",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "username", nil)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "text bool bypass",
			want: "text column requires a JSON string",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "username", true)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "text number bypass",
			want: "text column requires a JSON string",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "username", json.Number("42"))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "text object bypass",
			want: "text column requires a JSON string",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "username", map[string]any{"x": 1})
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "integer bool",
			want: "integer column requires an exact JSON integer",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "id", true)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "integer string",
			want: "integer column requires an exact JSON integer",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "id", "2")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "integer decimal point",
			want: "integer column requires an exact JSON integer",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "id", json.Number("2.0"))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "integer exponent",
			want: "integer column requires an exact JSON integer",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "id", json.Number("1e3"))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "integer overflow positive",
			want: "outside the signed 64-bit range",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "id", json.Number("9223372036854775808"))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "integer overflow negative",
			want: "outside the signed 64-bit range",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "id", json.Number("-9223372036854775809"))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "boolean yes string",
			want: "boolean column requires true, false, 0 or 1",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "mustChangePassword", "yes")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "boolean true string",
			want: "boolean column requires true, false, 0 or 1",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "mustChangePassword", "true")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "boolean two",
			want: "boolean column requires true, false, 0 or 1",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "mustChangePassword", json.Number("2"))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "boolean negative one",
			want: "boolean column requires true, false, 0 or 1",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "mustChangePassword", json.Number("-1"))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "boolean one point zero",
			want: "boolean column requires true, false, 0 or 1",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "mustChangePassword", json.Number("1.0"))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "timestamp numeric string",
			want: "timestamp column requires epoch milliseconds",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "createdAt", "1720000000000")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "timestamp invalid ISO",
			want: "timestamp column requires epoch milliseconds",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "createdAt", "2024-13-01")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "timestamp fractional number",
			want: "timestamp column requires epoch milliseconds",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "createdAt", json.Number("1710000000000.5"))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "timestamp bool",
			want: "timestamp column requires epoch milliseconds",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "createdAt", true)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate primary key User",
			want: "duplicate primary key",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				row := cloneRowObject(t, objects, "User", 0)
				values := row["values"].([]any)
				values[columnIndexForTest(t, "User", "username")] = "carol"
				values[columnIndexForTest(t, "User", "email")] = nil
				objects = appendRowToTable(t, objects, "User", row)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate primary key Option",
			want: "duplicate primary key",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				row := map[string]any{"values": []any{"feature.flags", "duplicate"}}
				objects = appendRowToTable(t, objects, "Option", row)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate username unique",
			want: "duplicate value for unique constraint (username)",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 1, "username", "bob")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate email unique",
			want: "duplicate value for unique constraint (email)",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "User", 0, "email", "alice@example.com")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate channel owner name unique",
			want: "duplicate value for unique constraint (ownerId, name)",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "Channel", 1, "ownerId", fixtureBigUserID)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate webhook link unique",
			want: "duplicate value for unique constraint (link)",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				row := cloneRowObject(t, objects, "Webhook", 0)
				values := row["values"].([]any)
				values[columnIndexForTest(t, "Webhook", "id")] = int64(21)
				values[columnIndexForTest(t, "Webhook", "name")] = "hook-2"
				objects = appendRowToTable(t, objects, "Webhook", row)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate webhook owner name unique",
			want: "duplicate value for unique constraint (ownerId, name)",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				row := cloneRowObject(t, objects, "Webhook", 0)
				values := row["values"].([]any)
				values[columnIndexForTest(t, "Webhook", "id")] = int64(21)
				values[columnIndexForTest(t, "Webhook", "link")] = "https://example.com/hook/other"
				objects = appendRowToTable(t, objects, "Webhook", row)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate oauth binding provider unique",
			want: "duplicate value for unique constraint (provider, oauthId)",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				row := cloneRowObject(t, objects, "OAuthBinding", 0)
				values := row["values"].([]any)
				values[columnIndexForTest(t, "OAuthBinding", "id")] = int64(31)
				objects = appendRowToTable(t, objects, "OAuthBinding", row)
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "duplicate message uuid unique",
			want: "duplicate value for unique constraint (uuid)",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "Message", 1, "uuid", "msg-uuid-3")
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "dangling channel owner foreign key",
			want: "foreign key (ownerId) references a missing User row",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "Channel", 0, "ownerId", int64(999999999999))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "dangling webhook owner foreign key",
			want: "foreign key (ownerId) references a missing User row",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "Webhook", 0, "ownerId", int64(999))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "dangling oauth user foreign key",
			want: "foreign key (userId) references a missing User row",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "OAuthBinding", 0, "userId", int64(999))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "dangling message owner foreign key",
			want: "foreign key (ownerId) references a missing User row",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "Message", 0, "ownerId", int64(999))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "dangling message channel foreign key",
			want: "foreign key (channelId) references a missing Channel row",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "Message", 1, "channelId", int64(999))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "dangling delivery message foreign key",
			want: "foreign key (messageId) references a missing Message row",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "MessageDelivery", 0, "messageId", int64(999))
				return sealArchiveObjects(t, objects)
			},
		},
		{
			name: "dangling delivery channel foreign key",
			want: "foreign key (channelId) references a missing Channel row",
			build: func(t *testing.T) []byte {
				objects := archiveObjectsNoFooter(t)
				setRowValue(t, objects, "MessageDelivery", 1, "channelId", int64(999))
				return sealArchiveObjects(t, objects)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertParseRejects(t, tc.build(t), tc.want)
		})
	}
}

func TestParseAcceptsBoundaryIntegersAndTypes(t *testing.T) {
	objects := archiveObjectsNoFooter(t)
	setRowValue(t, objects, "User", 0, "createdAt", "2024-01-02T03:04:05.678Z")
	setRowValue(t, objects, "User", 0, "mustChangePassword", json.Number("1"))
	setRowValue(t, objects, "User", 0, "allowSendEmailToOthers", json.Number("0"))
	setRowValue(t, objects, "User", 1, "createdAt", json.Number("9223372036854775807"))
	setRowValue(t, objects, "MessageDelivery", 0, "latencyMs", json.Number("9223372036854775807"))
	setRowValue(t, objects, "MessageDelivery", 1, "latencyMs", json.Number("-9223372036854775808"))
	backup := assertParseAccepts(t, sealArchiveObjects(t, objects))

	user0 := backupTableRows(t, backup, "User")[0]
	wantISO := time.Date(2024, time.January, 2, 3, 4, 5, 678000000, time.UTC).UnixMilli()
	if user0[columnIndexForTest(t, "User", "createdAt")] != wantISO {
		t.Fatalf("ISO timestamp normalized to %#v, want %d", user0[columnIndexForTest(t, "User", "createdAt")], wantISO)
	}
	if user0[columnIndexForTest(t, "User", "mustChangePassword")] != true {
		t.Fatalf("boolean 1 = %#v, want true", user0[columnIndexForTest(t, "User", "mustChangePassword")])
	}
	if user0[columnIndexForTest(t, "User", "allowSendEmailToOthers")] != false {
		t.Fatalf("boolean 0 = %#v, want false", user0[columnIndexForTest(t, "User", "allowSendEmailToOthers")])
	}
	user1 := backupTableRows(t, backup, "User")[1]
	if user1[columnIndexForTest(t, "User", "createdAt")] != int64(math.MaxInt64) {
		t.Fatalf("max int64 timestamp = %#v, want MaxInt64", user1[columnIndexForTest(t, "User", "createdAt")])
	}
	deliveries := backupTableRows(t, backup, "MessageDelivery")
	if deliveries[0][columnIndexForTest(t, "MessageDelivery", "latencyMs")] != int64(math.MaxInt64) {
		t.Fatalf("max int64 latency = %#v", deliveries[0][columnIndexForTest(t, "MessageDelivery", "latencyMs")])
	}
	if deliveries[1][columnIndexForTest(t, "MessageDelivery", "latencyMs")] != int64(math.MinInt64) {
		t.Fatalf("min int64 latency = %#v", deliveries[1][columnIndexForTest(t, "MessageDelivery", "latencyMs")])
	}
}

// ---------------------------------------------------------------------------
// Direct validateBackup / canonicalize contract tests
// ---------------------------------------------------------------------------

func reversedUserBackup(t *testing.T) *Backup {
	t.Helper()
	backup := fixtureBackup(t)
	columns := append([]string(nil), tableColumns["User"]...)
	for i, j := 0, len(columns)-1; i < j; i, j = i+1, j-1 {
		columns[i], columns[j] = columns[j], columns[i]
	}
	backup.Columns["User"] = columns
	for i := range backup.Rows["User"] {
		values := append([]any(nil), backup.Rows["User"][i].Values...)
		for a, b := 0, len(values)-1; a < b; a, b = a+1, b-1 {
			values[a], values[b] = values[b], values[a]
		}
		backup.Rows["User"][i].Values = values
	}
	return backup
}

func TestValidateBackupDirect(t *testing.T) {
	if err := validateBackup(fixtureBackup(t)); err != nil {
		t.Fatalf("baseline fixture Backup rejected: %v", err)
	}

	t.Run("reorders columns canonically", func(t *testing.T) {
		backup := reversedUserBackup(t)
		if err := validateBackup(backup); err != nil {
			t.Fatalf("reordered backup rejected: %v", err)
		}
		if !reflect.DeepEqual(backup.Columns["User"], tableColumns["User"]) {
			t.Fatalf("canonical columns = %v", backup.Columns["User"])
		}
		assertBackupMatchesFixture(t, backup)
	})

	t.Run("nil backup", func(t *testing.T) {
		if err := validateBackup(nil); err == nil || !strings.Contains(err.Error(), "nil") {
			t.Fatalf("validateBackup(nil) = %v", err)
		}
	})

	t.Run("v2 marked legacy", func(t *testing.T) {
		backup := fixtureBackup(t)
		backup.Legacy = true
		if err := validateBackup(backup); err == nil || !strings.Contains(err.Error(), "cannot be marked as legacy") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("v1 auto marked legacy", func(t *testing.T) {
		backup := fixtureBackup(t)
		backup.Header.Version = 1
		if err := validateBackup(backup); err != nil {
			t.Fatalf("v1 backup rejected: %v", err)
		}
		if !backup.Legacy {
			t.Fatal("v1 backup was not marked Legacy")
		}
	})

	badCases := []struct {
		name   string
		want   string
		mutate func(*Backup)
	}{
		{
			"missing table columns", "exactly 8",
			func(b *Backup) { delete(b.Columns, "Option") },
		},
		{
			"extra table columns", "exactly 8",
			func(b *Backup) { b.Columns["Extra"] = []string{"id"} },
		},
		{
			"missing table rows", "exactly 8",
			func(b *Backup) { delete(b.Rows, "Option") },
		},
		{
			"column set mismatch", "column set does not match",
			func(b *Backup) { b.Columns["User"] = append(b.Columns["User"], "extra") },
		},
		{
			"value count mismatch", "value count does not match",
			func(b *Backup) { b.Rows["User"][0].Values = append(b.Rows["User"][0].Values, "extra") },
		},
		{
			"invalid row type", "invalid row type",
			func(b *Backup) { b.Rows["User"][0].Type = "table" },
		},
		{
			"row belongs to another table", "row belongs to another table",
			func(b *Backup) { b.Rows["User"][0].Table = "Channel" },
		},
		{
			"text column bool", "text column requires a string or null",
			func(b *Backup) { b.Rows["User"][0].Values[columnIndexForTest(t, "User", "username")] = true },
		},
		{
			"integer column float64", "integer column requires",
			func(b *Backup) { b.Rows["User"][0].Values[columnIndexForTest(t, "User", "id")] = float64(2) },
		},
		{
			"integer column float json number", "exact JSON integer",
			func(b *Backup) {
				b.Rows["MessageDelivery"][0].Values[columnIndexForTest(t, "MessageDelivery", "latencyMs")] = json.Number("1.0")
			},
		},
		{
			"boolean column yes string", "boolean column requires",
			func(b *Backup) {
				b.Rows["User"][0].Values[columnIndexForTest(t, "User", "mustChangePassword")] = "yes"
			},
		},
		{
			"boolean column two json number", "boolean column requires",
			func(b *Backup) {
				b.Rows["User"][0].Values[columnIndexForTest(t, "User", "mustChangePassword")] = json.Number("2")
			},
		},
		{
			"timestamp column string iso", "timestamp column requires int64 milliseconds",
			func(b *Backup) {
				b.Rows["User"][0].Values[columnIndexForTest(t, "User", "createdAt")] = "2024-01-02T03:04:05Z"
			},
		},
		{
			"required column null", "required column is null",
			func(b *Backup) { b.Rows["User"][0].Values[columnIndexForTest(t, "User", "username")] = nil },
		},
		{
			"duplicate primary key", "duplicate primary key",
			func(b *Backup) {
				row := b.Rows["User"][0]
				row.Values = append([]any(nil), row.Values...)
				row.Values[columnIndexForTest(t, "User", "username")] = "carol"
				row.Values[columnIndexForTest(t, "User", "email")] = nil
				b.Rows["User"] = append(b.Rows["User"], row)
			},
		},
		{
			"duplicate unique username", "duplicate value for unique constraint (username)",
			func(b *Backup) { b.Rows["User"][1].Values[columnIndexForTest(t, "User", "username")] = "bob" },
		},
		{
			"dangling foreign key", "foreign key",
			func(b *Backup) { b.Rows["Channel"][0].Values[columnIndexForTest(t, "Channel", "ownerId")] = int64(999) },
		},
		{
			"no rows at all", "backup contains no rows",
			func(b *Backup) {
				for _, table := range appTables {
					b.Rows[table] = nil
				}
			},
		},
		{
			"header type wrong", "header is missing or has an invalid type",
			func(b *Backup) { b.Header.Type = "table" },
		},
		{
			"header format wrong", "unsupported format",
			func(b *Backup) { b.Header.Format = "other" },
		},
		{
			"header version wrong", "unsupported version",
			func(b *Backup) { b.Header.Version = 99 },
		},
		{
			"header engine wrong", "unsupported database engine",
			func(b *Backup) { b.Header.Engine = "oracle" },
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			backup := fixtureBackup(t)
			tc.mutate(backup)
			err := validateBackup(backup)
			if err == nil {
				t.Fatalf("validateBackup unexpectedly succeeded")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
			assertSafeErrorText(t, err.Error())
		})
	}

	t.Run("exact json number above 2^53 accepted", func(t *testing.T) {
		backup := fixtureBackup(t)
		backup.Rows["MessageDelivery"][0].Values[columnIndexForTest(t, "MessageDelivery", "latencyMs")] = json.Number("9007199254740993")
		if err := validateBackup(backup); err != nil {
			t.Fatalf("exact json.Number rejected: %v", err)
		}
		if got := backup.Rows["MessageDelivery"][0].Values[columnIndexForTest(t, "MessageDelivery", "latencyMs")]; got != int64(9007199254740993) {
			t.Fatalf("value = %#v, want int64(9007199254740993)", got)
		}
	})
}

// ---------------------------------------------------------------------------
// Timestamp / database value normalization
// ---------------------------------------------------------------------------

func TestParseISOTimestampMillis(t *testing.T) {
	base := time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC).UnixMilli()
	valid := []struct {
		input string
		want  int64
	}{
		{"2024-01-02T03:04:05Z", base},
		{"2024-01-02T03:04:05.678Z", base + 678},
		{"2024-01-02T03:04:05.123456789Z", base + 123},
		{"2024-01-02T11:04:05+08:00", base},
		{"2024-01-02 03:04:05", base},
		{"2024-01-02 03:04:05.999", base + 999},
		{"2024-01-02 03:04:05Z", base},
		{"2024-01-02T03:04:05", base},
		{"2024-01-02", time.Date(2024, time.January, 2, 0, 0, 0, 0, time.UTC).UnixMilli()},
		{"1970-01-01", 0},
		{"1970-01-01T00:00:00.001Z", 1},
		{" 2024-01-02T03:04:05Z ", base},
	}
	for _, tc := range valid {
		got, err := parseISOTimestampMillis(tc.input)
		if err != nil {
			t.Fatalf("parseISOTimestampMillis(%q) error: %v", tc.input, err)
		}
		if got != tc.want {
			t.Fatalf("parseISOTimestampMillis(%q) = %d, want %d", tc.input, got, tc.want)
		}
	}
	invalid := []string{
		"",
		"not-a-date",
		"2024-13-01",
		"2024-02-30",
		"2024-01-02T24:00:00Z",
		"2024-01-02T03:04:05+25:00",
		"1720000000000",
		"-1720000000000",
		"1720000000000.5",
		"2024/01/02",
		"2024-01-02T03:04",
		"2024-01-02 03:04:05 +08:00",
		"2024-01-02T03:04:05Zjunk",
		"0000-00-00",
	}
	for _, input := range invalid {
		if got, err := parseISOTimestampMillis(input); err == nil {
			t.Fatalf("parseISOTimestampMillis(%q) = %d, want error", input, got)
		}
	}
}

func TestNormalizeDatabaseValueContract(t *testing.T) {
	textSpec := columnContract["User.username"]
	optionalTextSpec := columnContract["User.email"]
	intSpec := columnContract["User.id"]
	optionalIntSpec := columnContract["MessageDelivery.latencyMs"]
	boolSpec := columnContract["User.mustChangePassword"]
	tsSpec := columnContract["User.createdAt"]
	optionalTSSpec := columnContract["User.deletedAt"]

	checkOK := func(label string, engine db.Engine, table string, spec columnSpec, raw any, want any) {
		t.Helper()
		got, err := normalizeDatabaseValue(engine, table, spec, raw)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", label, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s = %#v (%T), want %#v (%T)", label, got, got, want, want)
		}
	}
	checkErr := func(label string, engine db.Engine, table string, spec columnSpec, raw any, want string) {
		t.Helper()
		_, err := normalizeDatabaseValue(engine, table, spec, raw)
		if err == nil {
			t.Fatalf("%s: unexpectedly accepted %#v", label, raw)
		}
		if want != "" && !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: error = %q, want substring %q", label, err, want)
		}
		if strings.Contains(err.Error(), secretErrorText) {
			t.Fatalf("%s: error leaked input value: %v", label, err)
		}
	}

	checkOK("text string", db.EngineSQLite, "User", textSpec, "hello 🌟", "hello 🌟")
	checkOK("text bytes", db.EngineSQLite, "User", textSpec, []byte("bytes"), "bytes")
	checkOK("text optional nil", db.EngineSQLite, "User", optionalTextSpec, nil, nil)
	checkErr("text required nil", db.EngineMySQL, "User", textSpec, nil, "required column is NULL")
	checkErr("text bool", db.EngineSQLite, "User", textSpec, true, "text column holds a non-text")
	checkErr("text int", db.EngineSQLite, "User", textSpec, int64(7), "text column holds a non-text")
	checkErr("text float", db.EngineSQLite, "User", textSpec, float64(7), "text column holds a non-text")
	checkErr("text json number", db.EngineSQLite, "User", textSpec, json.Number("7"), "text column holds a non-text")
	checkErr("text invalid bytes", db.EngineSQLite, "User", textSpec, []byte{0xff}, "not valid UTF-8")
	checkErr("text invalid string", db.EngineSQLite, "User", textSpec, string([]byte{0xff}), "not valid UTF-8")

	checkOK("integer int64", db.EngineMySQL, "User", intSpec, int64(math.MaxInt64), int64(math.MaxInt64))
	checkOK("integer int", db.EnginePostgres, "User", intSpec, int(3), int64(3))
	checkOK("integer int32", db.EngineSQLite, "User", intSpec, int32(4), int64(4))
	checkOK("integer optional nil", db.EngineSQLite, "MessageDelivery", optionalIntSpec, nil, nil)
	checkErr("integer required nil", db.EngineSQLite, "User", intSpec, nil, "required column is NULL")
	checkErr("integer float", db.EngineMySQL, "User", intSpec, float64(1), "non-integer")
	checkErr("integer string", db.EngineMySQL, "User", intSpec, "1", "non-integer")
	checkErr("integer bytes", db.EngineSQLite, "User", intSpec, []byte("1"), "non-integer")
	checkErr("integer bool", db.EngineSQLite, "User", intSpec, true, "non-integer")
	checkErr("integer json number", db.EngineSQLite, "User", intSpec, json.Number("1"), "non-integer")

	checkOK("bool true", db.EngineSQLite, "User", boolSpec, true, true)
	checkOK("bool int64 0", db.EngineMySQL, "User", boolSpec, int64(0), false)
	checkOK("bool int 1", db.EngineSQLite, "User", boolSpec, 1, true)
	checkOK("bool string 0", db.EngineMySQL, "User", boolSpec, "0", false)
	checkOK("bool bytes 1", db.EngineSQLite, "User", boolSpec, []byte("1"), true)
	checkErr("bool two", db.EngineSQLite, "User", boolSpec, int64(2), "boolean column holds a value other than")
	checkErr("bool yes", db.EngineMySQL, "User", boolSpec, "yes", "boolean column holds a value other than")
	checkErr("bool true string", db.EngineMySQL, "User", boolSpec, "true", "boolean column holds a value other than")
	checkErr("bool float", db.EngineSQLite, "User", boolSpec, float64(1), "boolean column holds a value other than")
	checkErr("bool json number", db.EngineSQLite, "User", boolSpec, json.Number("1"), "boolean column holds a value other than")
	checkErr("bool required nil", db.EngineSQLite, "User", boolSpec, nil, "required column is NULL")

	checkOK("timestamp int64", db.EngineMySQL, "User", tsSpec, int64(1735689600123), int64(1735689600123))
	checkOK("timestamp int", db.EnginePostgres, "User", tsSpec, int(5), int64(5))
	checkOK("timestamp int32", db.EngineSQLite, "User", tsSpec, int32(6), int64(6))
	checkOK("timestamp time.Time", db.EngineMySQL, "User", tsSpec,
		time.UnixMilli(1735689600123), int64(1735689600123))
	checkOK("timestamp SQLite ISO string", db.EngineSQLite, "User", tsSpec, "2024-01-02T03:04:05Z",
		time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC).UnixMilli())
	checkOK("timestamp SQLite ISO bytes", db.EngineSQLite, "User", tsSpec, []byte("2024-01-02 03:04:05"),
		time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC).UnixMilli())
	checkOK("timestamp optional nil", db.EnginePostgres, "User", optionalTSSpec, nil, nil)
	checkErr("timestamp MySQL string", db.EngineMySQL, "User", tsSpec, "2024-01-02T03:04:05Z", "non-integer")
	checkErr("timestamp PG bytes", db.EnginePostgres, "User", tsSpec, []byte("2024-01-02 03:04:05"), "non-integer")
	checkErr("timestamp SQLite bad ISO", db.EngineSQLite, "User", tsSpec, "not-a-date", "invalid ISO-8601")
	checkErr("timestamp float", db.EngineSQLite, "User", tsSpec, float64(1), "unsupported database value")
	checkErr("timestamp bool", db.EngineSQLite, "User", tsSpec, true, "unsupported database value")
	checkErr("timestamp required nil", db.EngineSQLite, "User", tsSpec, nil, "required column is NULL")
}

// ---------------------------------------------------------------------------
// Export source-validation tests (SQLite real file)
// ---------------------------------------------------------------------------

func TestExportRejectsInvalidSource(t *testing.T) {
	ctx := context.Background()

	assertExportFails := func(t *testing.T, handle *sql.DB, queryer Queryer, want string) {
		t.Helper()
		if queryer == nil {
			queryer = handle
		}
		var buf bytes.Buffer
		err := Export(ctx, queryer, db.EngineSQLite, &buf)
		if err == nil {
			t.Fatalf("Export unexpectedly succeeded (%d bytes published)", buf.Len())
		}
		if want != "" && !strings.Contains(err.Error(), want) {
			t.Fatalf("Export error = %q, want substring %q", err, want)
		}
		if buf.Len() != 0 {
			t.Fatalf("Export published %d bytes on failure; want 0", buf.Len())
		}
		assertSafeErrorText(t, err.Error())
	}

	t.Run("valid source exports and parses", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		insertFixtureRows(t, handle, db.EngineSQLite)
		var buf bytes.Buffer
		if err := Export(ctx, handle, db.EngineSQLite, &buf); err != nil {
			t.Fatalf("Export: %v", err)
		}
		backup := assertParseAccepts(t, buf.Bytes())
		assertBackupMatchesFixture(t, backup)
	})

	t.Run("empty source", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		assertExportFails(t, handle, nil, "backup contains no rows")
	})

	t.Run("missing table", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		if _, err := handle.ExecContext(ctx, `DROP TABLE "EmailCode"`); err != nil {
			t.Fatalf("drop table: %v", err)
		}
		assertExportFails(t, handle, nil, "")
	})

	t.Run("extra column", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		if _, err := handle.ExecContext(ctx, `ALTER TABLE "User" ADD COLUMN "unexpected" TEXT`); err != nil {
			t.Fatalf("alter table: %v", err)
		}
		assertExportFails(t, handle, nil, "unexpected column")
	})

	t.Run("missing unique index", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		if _, err := handle.ExecContext(ctx, `DROP INDEX "User_username_key"`); err != nil {
			t.Fatalf("drop index: %v", err)
		}
		assertExportFails(t, handle, nil, "unique constraints do not match the backup contract")
	})

	t.Run("timestamp column holds float", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		insertFixtureRows(t, handle, db.EngineSQLite)
		if _, err := handle.ExecContext(ctx, `UPDATE "User" SET "sessionsRevokedAt" = 1.5 WHERE "id" = 2`); err != nil {
			t.Fatalf("corrupt timestamp column: %v", err)
		}
		assertExportFails(t, handle, nil, "unsupported database value")
	})

	t.Run("integer column holds float", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		insertFixtureRows(t, handle, db.EngineSQLite)
		if _, err := handle.ExecContext(ctx, `UPDATE "MessageDelivery" SET "latencyMs" = 1.5 WHERE "id" = 40`); err != nil {
			t.Fatalf("corrupt integer column: %v", err)
		}
		assertExportFails(t, handle, nil, "non-integer")
	})

	t.Run("boolean column holds two", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		insertFixtureRows(t, handle, db.EngineSQLite)
		if _, err := handle.ExecContext(ctx, `UPDATE "User" SET "mustChangePassword" = 2 WHERE "id" = 2`); err != nil {
			t.Fatalf("corrupt boolean column: %v", err)
		}
		assertExportFails(t, handle, nil, "boolean column holds a value other than")
	})

	t.Run("invalid utf8 text", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		insertFixtureRows(t, handle, db.EngineSQLite)
		if _, err := handle.ExecContext(ctx, `UPDATE "Option" SET "value" = CAST(X'FF' AS TEXT) WHERE "key" = 'feature.flags'`); err != nil {
			t.Fatalf("corrupt utf8: %v", err)
		}
		assertExportFails(t, handle, nil, "UTF-8")
	})

	t.Run("dangling foreign key", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		insertFixtureRows(t, handle, db.EngineSQLite)
		conn, err := handle.Conn(ctx)
		if err != nil {
			t.Fatalf("acquire connection: %v", err)
		}
		defer func() { _ = conn.Close() }()
		if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
			t.Fatalf("disable foreign keys: %v", err)
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO "Channel" ("id","ownerId","name","type","description","enabled","config","accessToken","createdAt") VALUES (?,?,?,?,?,?,?,?,?)`,
			999, 999, "dangling", "email", nil, true, "{}", nil, int64(1)); err != nil {
			t.Fatalf("insert dangling row: %v", err)
		}
		assertExportFails(t, handle, conn, "foreign key")
	})

	t.Run("writer failure is reported", func(t *testing.T) {
		handle := openMigratedSQLiteForStrictTest(t)
		insertFixtureRows(t, handle, db.EngineSQLite)
		err := Export(ctx, handle, db.EngineSQLite, failingWriter{})
		if err == nil || !strings.Contains(err.Error(), "write backup") {
			t.Fatalf("writer failure error = %v", err)
		}
	})
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("np2-writer-failure")
}

func TestLargeTableRoundTripSQLite(t *testing.T) {
	const bulkRows = 300
	ctx := context.Background()
	source := openMigratedSQLiteForStrictTest(t)
	insertFixtureRows(t, source, db.EngineSQLite)
	for i := 0; i < bulkRows; i++ {
		key := fmt.Sprintf("bulk.key.%03d", i)
		value := fmt.Sprintf("bulk value %03d 🌍 \"quoted\"\nline2", i)
		if _, err := source.ExecContext(ctx, `INSERT INTO "Option" ("key","value") VALUES (?, ?)`, key, value); err != nil {
			t.Fatalf("insert large Option row %d: %v", i, err)
		}
	}

	var archive bytes.Buffer
	if err := Export(ctx, source, db.EngineSQLite, &archive); err != nil {
		t.Fatalf("Export large source: %v", err)
	}
	backup := assertParseAccepts(t, archive.Bytes())
	expectedCounts := fixtureCounts()
	expectedCounts["Option"] += bulkRows
	if got := len(backup.Rows["Option"]); got != int(expectedCounts["Option"]) {
		t.Fatalf("parsed Option rows = %d, want %d", got, expectedCounts["Option"])
	}
	if got := totalRows(backup); got != fixtureTotalRows()+bulkRows {
		t.Fatalf("parsed total rows = %d, want %d", got, fixtureTotalRows()+bulkRows)
	}
	const spotKey = "bulk.key.150"
	const spotValue = "bulk value 150 🌍 \"quoted\"\nline2"
	found := false
	for _, row := range backup.Rows["Option"] {
		if row.Values[0] == spotKey && row.Values[1] == spotValue {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("parsed large Option table does not contain the expected spot row")
	}

	target := openMigratedSQLiteForStrictTest(t)
	if err := Import(ctx, target, db.EngineSQLite, bytes.NewReader(archive.Bytes()), Options{}); err != nil {
		t.Fatalf("Import large archive into empty target: %v", err)
	}
	inventory, err := TargetInventory(ctx, target, db.EngineSQLite)
	if err != nil {
		t.Fatalf("TargetInventory after large import: %v", err)
	}
	if !reflect.DeepEqual(inventory, expectedCounts) {
		t.Fatalf("target inventory = %v, want %v", inventory, expectedCounts)
	}
	var gotValue string
	if err := target.QueryRowContext(ctx, `SELECT "value" FROM "Option" WHERE "key" = ?`, spotKey).Scan(&gotValue); err != nil {
		t.Fatalf("query imported large Option spot row: %v", err)
	}
	if gotValue != spotValue {
		t.Fatalf("imported Option spot value = %q, want %q", gotValue, spotValue)
	}
}

func fixtureTotalRows() int {
	total := 0
	for _, rows := range fixtureRowsByTable() {
		total += len(rows)
	}
	return total
}

func TestExportAndImportAPIBasics(t *testing.T) {
	ctx := context.Background()
	handle := openMigratedSQLiteForStrictTest(t)

	if _, err := Parse(nil); err == nil || !strings.Contains(err.Error(), "nil reader") {
		t.Fatalf("Parse(nil) = %v", err)
	}

	var buf bytes.Buffer
	if err := Export(ctx, nil, db.EngineSQLite, &buf); err == nil || !strings.Contains(err.Error(), "nil queryer") {
		t.Fatalf("Export nil queryer = %v", err)
	}
	if err := Export(ctx, handle, db.EngineSQLite, nil); err == nil || !strings.Contains(err.Error(), "nil writer") {
		t.Fatalf("Export nil writer = %v", err)
	}
	if err := Export(ctx, handle, db.Engine("oracle"), &buf); err == nil || !strings.Contains(err.Error(), "unsupported database engine") {
		t.Fatalf("Export bad engine = %v", err)
	}

	var importErr *ImportError
	err := Import(ctx, handle, db.EngineSQLite, nil, Options{})
	if !errors.As(err, &importErr) {
		t.Fatalf("Import nil reader error is not *ImportError: %v", err)
	}
	if importErr.State != ImportNotCommitted || importErr.Stage != "parse" {
		t.Fatalf("Import nil reader state/stage = %s/%s", importErr.State, importErr.Stage)
	}
	if importErr.Unwrap() == nil {
		t.Fatal("ImportError.Unwrap() is nil")
	}

	bad := strings.NewReader("not a backup\n")
	err = Import(ctx, handle, db.EngineSQLite, bad, Options{})
	if !errors.As(err, &importErr) {
		t.Fatalf("Import bad parse error is not *ImportError: %v", err)
	}
	if importErr.State != ImportNotCommitted || importErr.Stage != "parse" {
		t.Fatalf("Import bad parse state/stage = %s/%s", importErr.State, importErr.Stage)
	}
	if importErr.Unwrap() == nil {
		t.Fatal("parse ImportError has nil Unwrap")
	}
	if !errors.Is(err, importErr.Err) {
		t.Fatal("errors.Is could not reach the wrapped parse error")
	}
	if !strings.Contains(err.Error(), "not imported") {
		t.Fatalf("ImportError text = %q", err.Error())
	}
	assertSafeErrorText(t, err.Error())

	backup := fixtureBackup(t)
	checkImportInputError := func(label string, got error, state ImportState, stage string) {
		t.Helper()
		var ie *ImportError
		if !errors.As(got, &ie) {
			t.Fatalf("%s: error is not *ImportError: %v", label, got)
		}
		if ie.State != state || ie.Stage != stage {
			t.Fatalf("%s: state/stage = %s/%s, want %s/%s", label, ie.State, ie.Stage, state, stage)
		}
	}
	backupCopy := *backup
	var nilContext context.Context
	checkImportInputError("nil context", ImportBackup(nilContext, handle, db.EngineSQLite, &backupCopy, Options{}), ImportNotCommitted, "input")
	checkImportInputError("nil handle", ImportBackup(ctx, nil, db.EngineSQLite, &backupCopy, Options{}), ImportNotCommitted, "input")
	checkImportInputError("nil backup", ImportBackup(ctx, handle, db.EngineSQLite, nil, Options{}), ImportNotCommitted, "validation")
	checkImportInputError("bad engine", ImportBackup(ctx, handle, db.Engine("oracle"), &backupCopy, Options{}), ImportNotCommitted, "input")

	var nilImportError *ImportError
	if nilImportError.Error() != "<nil>" {
		t.Fatalf("nil ImportError.Error() = %q", nilImportError.Error())
	}
	if nilImportError.Unwrap() != nil {
		t.Fatal("nil ImportError.Unwrap() is non-nil")
	}
	if got := (&ImportError{State: ImportCommittedIncomplete, Stage: "mysql_auto_increment:User", Err: errors.New("x")}).Error(); !strings.Contains(got, "committed") {
		t.Fatalf("committed_incomplete error text = %q", got)
	}
	if got := (&ImportError{State: ImportCommitUnknown, Stage: "commit", Err: errors.New("x")}).Error(); !strings.Contains(got, "unknown") {
		t.Fatalf("commit_unknown error text = %q", got)
	}
}
