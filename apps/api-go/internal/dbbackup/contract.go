package dbbackup

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// columnKind is the portable value domain of a logical backup column. The
// export (database -> JSONL) and import (JSONL -> database) paths share this
// single contract so a value accepted in one direction is accepted in the
// other, and nothing else.
type columnKind int

const (
	kindText columnKind = iota
	kindInteger
	kindBoolean
	kindTimestamp
)

func (k columnKind) String() string {
	switch k {
	case kindText:
		return "text"
	case kindInteger:
		return "integer"
	case kindBoolean:
		return "boolean"
	case kindTimestamp:
		return "timestamp"
	default:
		return "unknown"
	}
}

type columnSpec struct {
	Name     string
	Kind     columnKind
	Required bool
}

type tableSpec struct {
	Name    string
	Columns []columnSpec
}

func col(name string, kind columnKind, required bool) columnSpec {
	return columnSpec{Name: name, Kind: kind, Required: required}
}

// tableContracts is the frozen shape of the eight business tables, in the
// only order accepted by the logical backup format. The order is also the
// foreign-key-safe insertion order; Option has no dependencies.
var tableContracts = []tableSpec{
	{Name: "User", Columns: []columnSpec{
		col("id", kindInteger, true),
		col("username", kindText, true),
		col("displayName", kindText, true),
		col("passwordHash", kindText, false),
		col("role", kindText, true),
		col("status", kindText, true),
		col("email", kindText, false),
		col("defaultChannel", kindText, false),
		col("accessToken", kindText, false),
		col("mustChangePassword", kindBoolean, true),
		col("allowSendEmailToOthers", kindBoolean, true),
		col("allowSaveMessage", kindBoolean, true),
		col("sessionsRevokedAt", kindTimestamp, false),
		col("deletedAt", kindTimestamp, false),
		col("createdAt", kindTimestamp, true),
	}},
	{Name: "Channel", Columns: []columnSpec{
		col("id", kindInteger, true),
		col("ownerId", kindInteger, true),
		col("name", kindText, true),
		col("type", kindText, true),
		col("description", kindText, false),
		col("enabled", kindBoolean, true),
		col("config", kindText, true),
		col("accessToken", kindText, false),
		col("createdAt", kindTimestamp, true),
	}},
	{Name: "Option", Columns: []columnSpec{
		col("key", kindText, true),
		col("value", kindText, true),
	}},
	{Name: "Webhook", Columns: []columnSpec{
		col("id", kindInteger, true),
		col("ownerId", kindInteger, true),
		col("name", kindText, true),
		col("link", kindText, true),
		col("targetChannel", kindText, true),
		col("enabled", kindBoolean, true),
		col("extractRule", kindText, true),
		col("constructRule", kindText, true),
		col("createdAt", kindTimestamp, true),
	}},
	{Name: "EmailCode", Columns: []columnSpec{
		col("id", kindInteger, true),
		col("email", kindText, true),
		col("code", kindText, true),
		col("purpose", kindText, true),
		col("token", kindText, false),
		col("used", kindBoolean, true),
		col("expiresAt", kindTimestamp, true),
		col("createdAt", kindTimestamp, true),
	}},
	{Name: "OAuthBinding", Columns: []columnSpec{
		col("id", kindInteger, true),
		col("userId", kindInteger, true),
		col("provider", kindText, true),
		col("oauthId", kindText, true),
		col("createdAt", kindTimestamp, true),
	}},
	{Name: "Message", Columns: []columnSpec{
		col("id", kindInteger, true),
		col("ownerId", kindInteger, true),
		col("uuid", kindText, true),
		col("title", kindText, false),
		col("description", kindText, false),
		col("content", kindText, false),
		col("url", kindText, false),
		col("channelName", kindText, true),
		col("channelType", kindText, true),
		col("to", kindText, false),
		col("renderMode", kindText, true),
		col("status", kindText, true),
		col("channelId", kindInteger, false),
		col("createdAt", kindTimestamp, true),
	}},
	{Name: "MessageDelivery", Columns: []columnSpec{
		col("id", kindInteger, true),
		col("messageId", kindInteger, true),
		col("channelId", kindInteger, false),
		col("channelName", kindText, true),
		col("status", kindText, true),
		col("latencyMs", kindInteger, false),
		col("error", kindText, false),
		col("createdAt", kindTimestamp, true),
	}},
}

// textColumnTypes mirrors the MySQL/PostgreSQL schema declarations. SQLite
// stores every text column as TEXT, but MySQL and PostgreSQL distinguish
// varchar(n) from text, so the contract must know the exact declared type.
var textColumnTypes = map[string]string{
	"User.username":       "varchar(255)",
	"User.displayName":    "varchar(255)",
	"User.passwordHash":   "text",
	"User.role":           "varchar(64)",
	"User.status":         "varchar(64)",
	"User.email":          "varchar(255)",
	"User.defaultChannel": "varchar(255)",
	"User.accessToken":    "text",

	"Channel.name":        "varchar(255)",
	"Channel.type":        "varchar(64)",
	"Channel.description": "text",
	"Channel.config":      "text",
	"Channel.accessToken": "text",

	"Option.key":   "varchar(255)",
	"Option.value": "text",

	"Webhook.name":          "varchar(255)",
	"Webhook.link":          "varchar(768)",
	"Webhook.targetChannel": "varchar(255)",
	"Webhook.extractRule":   "text",
	"Webhook.constructRule": "text",

	"EmailCode.email":   "varchar(255)",
	"EmailCode.code":    "varchar(255)",
	"EmailCode.purpose": "varchar(64)",
	"EmailCode.token":   "varchar(255)",

	"OAuthBinding.provider": "varchar(64)",
	"OAuthBinding.oauthId":  "varchar(255)",

	"Message.uuid":        "varchar(128)",
	"Message.title":       "text",
	"Message.description": "text",
	"Message.content":     "text",
	"Message.url":         "text",
	"Message.channelName": "varchar(255)",
	"Message.channelType": "varchar(64)",
	"Message.to":          "text",
	"Message.renderMode":  "varchar(64)",
	"Message.status":      "varchar(64)",

	"MessageDelivery.channelName": "varchar(255)",
	"MessageDelivery.status":      "varchar(64)",
	"MessageDelivery.error":       "text",
}

var (
	appTables = func() []string {
		tables := make([]string, len(tableContracts))
		for i, spec := range tableContracts {
			tables[i] = spec.Name
		}
		return tables
	}()

	appTableSet = func() map[string]bool {
		set := make(map[string]bool, len(appTables))
		for _, table := range appTables {
			set[table] = true
		}
		return set
	}()

	contractByTable = func() map[string]tableSpec {
		m := make(map[string]tableSpec, len(tableContracts))
		for _, spec := range tableContracts {
			m[spec.Name] = spec
		}
		return m
	}()

	tableColumns = func() map[string][]string {
		m := make(map[string][]string, len(tableContracts))
		for _, spec := range tableContracts {
			names := make([]string, len(spec.Columns))
			for i, c := range spec.Columns {
				names[i] = c.Name
			}
			m[spec.Name] = names
		}
		return m
	}()

	columnContract = func() map[string]columnSpec {
		m := make(map[string]columnSpec)
		for _, spec := range tableContracts {
			for _, c := range spec.Columns {
				m[spec.Name+"."+c.Name] = c
			}
		}
		return m
	}()

	primaryKeys = map[string][]string{
		"User":            {"id"},
		"Channel":         {"id"},
		"Option":          {"key"},
		"Webhook":         {"id"},
		"EmailCode":       {"id"},
		"OAuthBinding":    {"id"},
		"Message":         {"id"},
		"MessageDelivery": {"id"},
	}

	// uniqueConstraints lists every UNIQUE constraint or unique index declared
	// by the migrations, excluding primary keys. Composite constraints have
	// one entry per column in declaration order.
	uniqueConstraints = map[string][][]string{
		"User": {
			{"username"},
			{"email"},
		},
		"Channel": {
			{"ownerId", "name"},
		},
		"Webhook": {
			{"link"},
			{"ownerId", "name"},
		},
		"OAuthBinding": {
			{"provider", "oauthId"},
		},
		"Message": {
			{"uuid"},
		},
	}

	foreignKeys = map[string][]foreignKeySpec{
		"Channel": {
			{Columns: []string{"ownerId"}, RefTable: "User", RefColumns: []string{"id"}},
		},
		"Webhook": {
			{Columns: []string{"ownerId"}, RefTable: "User", RefColumns: []string{"id"}},
		},
		"OAuthBinding": {
			{Columns: []string{"userId"}, RefTable: "User", RefColumns: []string{"id"}},
		},
		"Message": {
			{Columns: []string{"ownerId"}, RefTable: "User", RefColumns: []string{"id"}},
			{Columns: []string{"channelId"}, RefTable: "Channel", RefColumns: []string{"id"}},
		},
		"MessageDelivery": {
			{Columns: []string{"messageId"}, RefTable: "Message", RefColumns: []string{"id"}},
			{Columns: []string{"channelId"}, RefTable: "Channel", RefColumns: []string{"id"}},
		},
	}
)

type foreignKeySpec struct {
	Columns    []string
	RefTable   string
	RefColumns []string
}

// autoIncrementTables are the tables whose primary key is generated by the
// database. Option has a caller-supplied text primary key.
var autoIncrementTables = []string{
	"User", "Channel", "Webhook", "EmailCode", "OAuthBinding", "Message", "MessageDelivery",
}

// ---------------------------------------------------------------------------
// Wire value parsing (JSONL -> canonical Go value)
// ---------------------------------------------------------------------------

// parseWireValue validates and normalizes one JSON-decoded value against the
// column contract. The returned value is always one of:
// string (text), int64 (integer/timestamp), bool (boolean), or nil.
// Error messages name only the table and column; values are never echoed.
func parseWireValue(table string, spec columnSpec, raw any) (any, error) {
	if raw == nil {
		if spec.Required {
			return nil, fmt.Errorf("table %s column %s: required column is null", table, spec.Name)
		}
		return nil, nil
	}
	switch spec.Kind {
	case kindText:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("table %s column %s: text column requires a JSON string or null", table, spec.Name)
		}
		if !utf8.ValidString(s) {
			return nil, fmt.Errorf("table %s column %s: text is not valid UTF-8", table, spec.Name)
		}
		return s, nil
	case kindInteger:
		n, ok := raw.(json.Number)
		if !ok {
			return nil, fmt.Errorf("table %s column %s: integer column requires an exact JSON integer", table, spec.Name)
		}
		s := string(n)
		if strings.ContainsAny(s, ".eE") {
			return nil, fmt.Errorf("table %s column %s: integer column requires an exact JSON integer", table, spec.Name)
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("table %s column %s: integer value is outside the signed 64-bit range", table, spec.Name)
		}
		return v, nil
	case kindBoolean:
		switch v := raw.(type) {
		case bool:
			return v, nil
		case json.Number:
			switch string(v) {
			case "0":
				return false, nil
			case "1":
				return true, nil
			}
			return nil, fmt.Errorf("table %s column %s: boolean column requires true, false, 0 or 1", table, spec.Name)
		default:
			return nil, fmt.Errorf("table %s column %s: boolean column requires true, false, 0 or 1", table, spec.Name)
		}
	case kindTimestamp:
		switch v := raw.(type) {
		case json.Number:
			s := string(v)
			if strings.ContainsAny(s, ".eE") {
				return nil, fmt.Errorf("table %s column %s: timestamp column requires epoch milliseconds as an exact JSON integer or an ISO-8601 string", table, spec.Name)
			}
			ms, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("table %s column %s: timestamp milliseconds are outside the signed 64-bit range", table, spec.Name)
			}
			return ms, nil
		case string:
			ms, err := parseISOTimestampMillis(v)
			if err != nil {
				return nil, fmt.Errorf("table %s column %s: timestamp column requires epoch milliseconds as an exact JSON integer or an ISO-8601 string", table, spec.Name)
			}
			return ms, nil
		default:
			return nil, fmt.Errorf("table %s column %s: timestamp column requires epoch milliseconds as an exact JSON integer or an ISO-8601 string", table, spec.Name)
		}
	default:
		return nil, fmt.Errorf("table %s column %s: unsupported column contract", table, spec.Name)
	}
}

// parseISOTimestampMillis accepts the ISO-8601 forms documented in the backup
// contract. Numeric strings are deliberately rejected: epoch milliseconds must
// travel as a JSON number so large values never lose precision.
func parseISOTimestampMillis(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty timestamp")
	}
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return 0, errors.New("numeric timestamp string")
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, errors.New("invalid ISO-8601 timestamp")
}

// coerceCanonicalValue accepts values produced by parseWireValue and, for
// callers that construct a Backup in Go or Export a database row, the
// equivalent canonical Go types. Raw floats, strings for numeric columns and
// other loose shapes are rejected; there is no implicit numeric conversion.
func coerceCanonicalValue(table string, spec columnSpec, raw any) (any, error) {
	if raw == nil {
		if spec.Required {
			return nil, fmt.Errorf("table %s column %s: required column is null", table, spec.Name)
		}
		return nil, nil
	}
	switch spec.Kind {
	case kindText:
		switch v := raw.(type) {
		case string:
			if !utf8.ValidString(v) {
				return nil, fmt.Errorf("table %s column %s: text is not valid UTF-8", table, spec.Name)
			}
			return v, nil
		case []byte:
			if !utf8.Valid(v) {
				return nil, fmt.Errorf("table %s column %s: text is not valid UTF-8", table, spec.Name)
			}
			return string(v), nil
		default:
			return nil, fmt.Errorf("table %s column %s: text column requires a string or null", table, spec.Name)
		}
	case kindInteger, kindTimestamp:
		switch v := raw.(type) {
		case json.Number:
			return parseWireValue(table, spec, v)
		case int64:
			return v, nil
		case int:
			return int64(v), nil
		case int32:
			return int64(v), nil
		default:
			if spec.Kind == kindTimestamp {
				return nil, fmt.Errorf("table %s column %s: timestamp column requires int64 milliseconds", table, spec.Name)
			}
			return nil, fmt.Errorf("table %s column %s: integer column requires an int64", table, spec.Name)
		}
	case kindBoolean:
		switch v := raw.(type) {
		case bool:
			return v, nil
		case json.Number:
			return parseWireValue(table, spec, v)
		default:
			return nil, fmt.Errorf("table %s column %s: boolean column requires a bool", table, spec.Name)
		}
	default:
		return nil, fmt.Errorf("table %s column %s: unsupported column contract", table, spec.Name)
	}
}

// normalizeDatabaseValue converts a database driver value into the canonical
// backup value for the column contract. It is deliberately strict: a bad
// source column type must fail the export instead of being silently coerced
// into a lossy archive.
func normalizeDatabaseValue(engine db.Engine, table string, spec columnSpec, raw any) (any, error) {
	if raw == nil {
		if spec.Required {
			return nil, fmt.Errorf("table %s column %s: required column is NULL", table, spec.Name)
		}
		return nil, nil
	}
	switch spec.Kind {
	case kindText:
		switch v := raw.(type) {
		case string:
			if !utf8.ValidString(v) {
				return nil, fmt.Errorf("table %s column %s: text value is not valid UTF-8", table, spec.Name)
			}
			return v, nil
		case []byte:
			if !utf8.Valid(v) {
				return nil, fmt.Errorf("table %s column %s: text value is not valid UTF-8", table, spec.Name)
			}
			return string(v), nil
		default:
			return nil, fmt.Errorf("table %s column %s: text column holds a non-text database value", table, spec.Name)
		}
	case kindInteger:
		switch v := raw.(type) {
		case int64:
			return v, nil
		case int:
			return int64(v), nil
		case int32:
			return int64(v), nil
		default:
			return nil, fmt.Errorf("table %s column %s: integer column holds a non-integer database value", table, spec.Name)
		}
	case kindBoolean:
		switch v := raw.(type) {
		case bool:
			return v, nil
		case int64:
			switch v {
			case 0:
				return false, nil
			case 1:
				return true, nil
			}
		case int:
			switch v {
			case 0:
				return false, nil
			case 1:
				return true, nil
			}
		case string:
			switch v {
			case "0":
				return false, nil
			case "1":
				return true, nil
			}
		case []byte:
			switch string(v) {
			case "0":
				return false, nil
			case "1":
				return true, nil
			}
		}
		return nil, fmt.Errorf("table %s column %s: boolean column holds a value other than 0/1 or a boolean", table, spec.Name)
	case kindTimestamp:
		switch v := raw.(type) {
		case int64:
			return v, nil
		case int:
			return int64(v), nil
		case int32:
			return int64(v), nil
		case time.Time:
			return v.UnixMilli(), nil
		case string:
			if engine != db.EngineSQLite {
				return nil, fmt.Errorf("table %s column %s: timestamp column holds a non-integer database value", table, spec.Name)
			}
			ms, err := parseISOTimestampMillis(v)
			if err != nil {
				return nil, fmt.Errorf("table %s column %s: timestamp column holds an invalid ISO-8601 value", table, spec.Name)
			}
			return ms, nil
		case []byte:
			if engine != db.EngineSQLite {
				return nil, fmt.Errorf("table %s column %s: timestamp column holds a non-integer database value", table, spec.Name)
			}
			ms, err := parseISOTimestampMillis(string(v))
			if err != nil {
				return nil, fmt.Errorf("table %s column %s: timestamp column holds an invalid ISO-8601 value", table, spec.Name)
			}
			return ms, nil
		default:
			return nil, fmt.Errorf("table %s column %s: timestamp column holds an unsupported database value", table, spec.Name)
		}
	default:
		return nil, fmt.Errorf("table %s column %s: unsupported column contract", table, spec.Name)
	}
}

// validateCanonicalValue asserts that a value already went through canonical
// normalization and still matches the column's required/type rules.
func validateCanonicalValue(table string, spec columnSpec, value any) error {
	if value == nil {
		if spec.Required {
			return fmt.Errorf("table %s column %s: required column is null", table, spec.Name)
		}
		return nil
	}
	switch spec.Kind {
	case kindText:
		s, ok := value.(string)
		if !ok {
			return fmt.Errorf("table %s column %s: text column requires a string", table, spec.Name)
		}
		if !utf8.ValidString(s) {
			return fmt.Errorf("table %s column %s: text is not valid UTF-8", table, spec.Name)
		}
	case kindInteger, kindTimestamp:
		if _, ok := value.(int64); !ok {
			return fmt.Errorf("table %s column %s: %s column requires an int64", table, spec.Name, spec.Kind)
		}
	case kindBoolean:
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("table %s column %s: boolean column requires a bool", table, spec.Name)
		}
	default:
		return fmt.Errorf("table %s column %s: unsupported column contract", table, spec.Name)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Error-safety helpers (R-02: never echo row data or driver detail)
// ---------------------------------------------------------------------------

// safeCause wraps an operation error with a safe, stable summary while keeping
// the original error available to errors.Is/errors.As. Its Error() never
// includes driver output or row values.
type safeCause struct {
	summary string
	cause   error
}

func (e *safeCause) Error() string { return e.summary }

func (e *safeCause) Unwrap() error { return e.cause }

// withSafeCause attaches a safe summary to an underlying error. A nil cause
// returns nil.
func withSafeCause(summary string, cause error) error {
	if cause == nil {
		return nil
	}
	return &safeCause{summary: summary, cause: cause}
}

// dbFailure wraps a database error in a safe summary, optionally enriched by
// classifyDatabaseError. The summary never includes the driver message.
func dbFailure(engine db.Engine, stage string, err error) error {
	if err == nil {
		return nil
	}
	summary := "database operation failed at " + stage
	if isRejectedByDatabase(engine, err) {
		summary += " (rejected by database)"
	}
	return withSafeCause(summary, err)
}

// quoteIdent quotes a SQL identifier for the given engine. Only internal
// constant table/column names are passed to it.
func quoteIdent(engine db.Engine, name string) string {
	switch engine {
	case db.EngineMySQL:
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	default:
		return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	}
}

// placeholder returns the engine-specific bind placeholder for 1-based index.
func placeholder(engine db.Engine, index int) string {
	if engine == db.EnginePostgres {
		return "$" + strconv.Itoa(index)
	}
	return "?"
}

// tupleKey renders canonical row values into an unambiguous, collision-free
// string key for uniqueness and foreign-key checks.
func tupleKey(values []any) string {
	var b strings.Builder
	for i, v := range values {
		if i > 0 {
			b.WriteByte('\x1f')
		}
		switch t := v.(type) {
		case nil:
			b.WriteByte('N')
		case string:
			b.WriteString("s")
			b.WriteString(strconv.Itoa(len(t)))
			b.WriteByte(':')
			b.WriteString(t)
		case int64:
			b.WriteString("i")
			b.WriteString(strconv.FormatInt(t, 10))
		case bool:
			if t {
				b.WriteString("b1")
			} else {
				b.WriteString("b0")
			}
		default:
			fmt.Fprintf(&b, "?%T", t)
		}
	}
	return b.String()
}
