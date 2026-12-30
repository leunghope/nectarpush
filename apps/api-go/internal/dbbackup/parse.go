package dbbackup

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Parse reads and strictly validates a JSON-Lines logical backup. It accepts
// only the documented version 2 format (with a cryptographic footer) and,
// marked Legacy, the footer-less version 1 format. Every record, field,
// column, value, row count, key and reference is validated before returning;
// any error means the input must not be imported. Error messages never echo
// row values or raw lines.
func Parse(r io.Reader) (*Backup, error) {
	if r == nil {
		return nil, errors.New("invalid backup: nil reader")
	}

	reader := bufio.NewReader(r)
	digest := sha256.New()

	var (
		headerSeen     bool
		footerSeen     bool
		header         record
		version        int
		columns        = make(map[string][]string, len(appTables))
		rows           = make(map[string][]record, len(appTables))
		tablesStarted  = make(map[string]bool, len(appTables))
		expectedTable  = 0
		currentTable   string
		currentColumns []string
		totalRows      int
		lineNumber     int
	)

	for {
		rawLine, readErr := reader.ReadBytes('\n')
		if len(rawLine) == 0 && readErr == io.EOF {
			break
		}
		lineNumber++
		if readErr != nil && readErr != io.EOF {
			return nil, fmt.Errorf("invalid backup: read failed at line %d", lineNumber)
		}
		if !utf8.Valid(rawLine) {
			return nil, fmt.Errorf("invalid backup line %d: not valid UTF-8", lineNumber)
		}
		if footerSeen {
			return nil, fmt.Errorf("invalid backup line %d: unexpected data after footer", lineNumber)
		}
		trimmed := bytes.TrimSpace(rawLine)
		if len(trimmed) == 0 {
			return nil, fmt.Errorf("invalid backup line %d: empty line", lineNumber)
		}
		if trimmed[0] != '{' {
			return nil, fmt.Errorf("invalid backup line %d: record must be a JSON object", lineNumber)
		}

		fields, err := decodeStrictRecord(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
		}
		recordType, err := stringField("record", fields, "type", true)
		if err != nil {
			return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
		}

		switch recordType {
		case "header":
			if headerSeen {
				return nil, fmt.Errorf("invalid backup line %d: duplicate header record", lineNumber)
			}
			if err := validateAllowedFields("header", fields, "type", "format", "version", "engine", "createdAt"); err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			format, err := stringField("header", fields, "format", true)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			if format != backupFormat {
				return nil, fmt.Errorf("invalid backup line %d: unsupported backup format", lineNumber)
			}
			versionValue, _, err := intField("header", fields, "version", true)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			if versionValue != backupVersion && versionValue != legacyBackupVersion {
				return nil, fmt.Errorf("invalid backup line %d: unsupported backup version", lineNumber)
			}
			version = int(versionValue)
			engine, err := stringField("header", fields, "engine", true)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			if err := validateEngineHeader(engine); err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			createdAt, _, err := intField("header", fields, "createdAt", false)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			header = record{
				Type: "header", Format: format, Version: version, Engine: engine, CreatedAt: createdAt,
			}
			headerSeen = true
			digest.Write(rawLine)

		case "table":
			if !headerSeen {
				return nil, fmt.Errorf("invalid backup line %d: backup must start with a header record", lineNumber)
			}
			if err := validateAllowedFields("table", fields, "type", "name", "columns"); err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			name, err := stringField("table", fields, "name", true)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			if !appTableSet[name] {
				return nil, fmt.Errorf("invalid backup line %d: unknown table %q", lineNumber, name)
			}
			if tablesStarted[name] {
				return nil, fmt.Errorf("invalid backup line %d: duplicate table %q", lineNumber, name)
			}
			if expectedTable >= len(appTables) {
				return nil, fmt.Errorf("invalid backup line %d: duplicate table %q", lineNumber, name)
			}
			if appTables[expectedTable] != name {
				return nil, fmt.Errorf("invalid backup line %d: table %q is out of order", lineNumber, name)
			}
			rawColumns, ok := fields["columns"]
			if !ok {
				return nil, fmt.Errorf("invalid backup line %d: table record is missing field %q", lineNumber, "columns")
			}
			columnItems, ok := rawColumns.([]any)
			if !ok {
				return nil, fmt.Errorf("invalid backup line %d: table record field %q must be an array of strings", lineNumber, "columns")
			}
			tableCols := make([]string, len(columnItems))
			for i, item := range columnItems {
				columnName, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("invalid backup line %d: table record field %q must be an array of strings", lineNumber, "columns")
				}
				tableCols[i] = columnName
			}
			if !sameColumnSet(tableColumns[name], tableCols) {
				return nil, fmt.Errorf("invalid backup line %d: table %q column set does not match the backup contract", lineNumber, name)
			}
			columns[name] = append([]string(nil), tableCols...)
			rows[name] = make([]record, 0)
			tablesStarted[name] = true
			expectedTable++
			currentTable = name
			currentColumns = tableCols
			digest.Write(rawLine)

		case "row":
			if !headerSeen {
				return nil, fmt.Errorf("invalid backup line %d: backup must start with a header record", lineNumber)
			}
			if currentTable == "" {
				return nil, fmt.Errorf("invalid backup line %d: row record appears before any table header", lineNumber)
			}
			if err := validateAllowedFields("row", fields, "type", "table", "values"); err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			rowTable, err := stringField("row", fields, "table", true)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			if rowTable != currentTable {
				return nil, fmt.Errorf("invalid backup line %d: row table does not match the active table header", lineNumber)
			}
			rawValueItems, ok := fields["values"]
			if !ok {
				return nil, fmt.Errorf("invalid backup line %d: row record is missing field %q", lineNumber, "values")
			}
			valueItems, ok := rawValueItems.([]any)
			if !ok {
				return nil, fmt.Errorf("invalid backup line %d: row record field %q must be an array", lineNumber, "values")
			}
			if len(valueItems) != len(currentColumns) {
				return nil, fmt.Errorf("invalid backup line %d: row value count does not match table %q column count", lineNumber, currentTable)
			}
			values := make([]any, len(valueItems))
			for i, rawValue := range valueItems {
				spec := columnContract[currentTable+"."+currentColumns[i]]
				value, valueErr := parseWireValue(currentTable, spec, rawValue)
				if valueErr != nil {
					return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, valueErr)
				}
				values[i] = value
			}
			rows[currentTable] = append(rows[currentTable], record{Type: "row", Table: currentTable, Values: values})
			totalRows++
			digest.Write(rawLine)

		case "footer":
			if !headerSeen {
				return nil, fmt.Errorf("invalid backup line %d: backup must start with a header record", lineNumber)
			}
			if version != backupVersion {
				return nil, fmt.Errorf("invalid backup line %d: version 1 backups must not contain a footer", lineNumber)
			}
			if err := validateAllowedFields("footer", fields, "type", "format", "version", "tables", "rows", "sha256"); err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			format, err := stringField("footer", fields, "format", true)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			if format != backupFormat {
				return nil, fmt.Errorf("invalid backup line %d: footer has an unsupported backup format", lineNumber)
			}
			footerVersion, _, err := intField("footer", fields, "version", true)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			if footerVersion != int64(version) {
				return nil, fmt.Errorf("invalid backup line %d: footer version does not match header version", lineNumber)
			}
			if expectedTable != len(appTables) {
				return nil, fmt.Errorf("invalid backup line %d: footer appears before all %d tables are present", lineNumber, len(appTables))
			}
			footerTables, _, err := intField("footer", fields, "tables", true)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			if footerTables != int64(len(appTables)) {
				return nil, fmt.Errorf("invalid backup line %d: footer table count mismatch", lineNumber)
			}
			footerRows, _, err := intField("footer", fields, "rows", true)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			if footerRows != int64(totalRows) {
				return nil, fmt.Errorf("invalid backup line %d: footer row count mismatch", lineNumber)
			}
			footerSHA, err := stringField("footer", fields, "sha256", true)
			if err != nil {
				return nil, fmt.Errorf("invalid backup line %d: %w", lineNumber, err)
			}
			expectedSHA := hex.EncodeToString(digest.Sum(nil))
			if footerSHA != expectedSHA {
				return nil, fmt.Errorf("invalid backup line %d: footer sha256 mismatch", lineNumber)
			}
			footerSeen = true
			currentTable = ""
			currentColumns = nil

		default:
			return nil, fmt.Errorf("invalid backup line %d: unsupported record type", lineNumber)
		}

		if readErr == io.EOF {
			break
		}
	}

	if !headerSeen {
		return nil, errors.New("invalid backup: empty backup (missing header record)")
	}
	if version == backupVersion {
		if !footerSeen {
			return nil, errors.New("invalid backup: truncated backup (missing footer record)")
		}
	} else {
		if expectedTable != len(appTables) {
			return nil, fmt.Errorf("invalid backup: truncated version 1 backup (missing table %q)", appTables[expectedTable])
		}
	}

	backup := &Backup{
		Header:  header,
		Columns: columns,
		Rows:    rows,
		Legacy:  version == legacyBackupVersion,
	}
	if backup.Legacy {
		// A version 1 archive has no footer, so the only verifiable digest is
		// the SHA-256 of the exact raw (uncompressed) byte stream parsed here.
		// The caller-provided manifest is what makes this digest useful; it
		// must come from a trusted external record.
		backup.LegacySHA256 = hex.EncodeToString(digest.Sum(nil))
	}
	if err := validateBackup(backup); err != nil {
		return nil, fmt.Errorf("invalid backup: %w", err)
	}
	return backup, nil
}

// decodeStrictRecord decodes one JSON object line using token-level parsing so
// duplicate keys (at any nesting level), trailing data and malformed tokens
// are rejected. Numbers remain json.Number and are validated later for exact
// integer semantics.
func decodeStrictRecord(line []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	value, err := decodeStrictValue(dec)
	if err != nil {
		return nil, err
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("record must be a JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after JSON record")
	}
	return fields, nil
}

func decodeStrictValue(dec *json.Decoder) (any, error) {
	token, err := dec.Token()
	if err != nil {
		if err == io.EOF {
			return nil, errors.New("unexpected end of JSON")
		}
		return nil, errors.New("invalid JSON")
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		switch token.(type) {
		case json.Number, string, bool, nil:
			return token, nil
		default:
			return nil, errors.New("invalid JSON value")
		}
	}
	switch delim {
	case '{':
		object := make(map[string]any)
		for dec.More() {
			keyToken, keyErr := dec.Token()
			if keyErr != nil {
				return nil, errors.New("invalid JSON object")
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, errors.New("invalid JSON object key")
			}
			if _, duplicate := object[key]; duplicate {
				return nil, errors.New("duplicate JSON key")
			}
			value, valueErr := decodeStrictValue(dec)
			if valueErr != nil {
				return nil, valueErr
			}
			object[key] = value
		}
		endToken, endErr := dec.Token()
		if endErr != nil {
			return nil, errors.New("invalid JSON object")
		}
		if endDelim, ok := endToken.(json.Delim); !ok || endDelim != '}' {
			return nil, errors.New("invalid JSON object")
		}
		return object, nil
	case '[':
		array := make([]any, 0)
		for dec.More() {
			value, valueErr := decodeStrictValue(dec)
			if valueErr != nil {
				return nil, valueErr
			}
			array = append(array, value)
		}
		endToken, endErr := dec.Token()
		if endErr != nil {
			return nil, errors.New("invalid JSON array")
		}
		if endDelim, ok := endToken.(json.Delim); !ok || endDelim != ']' {
			return nil, errors.New("invalid JSON array")
		}
		return array, nil
	default:
		return nil, errors.New("invalid JSON value")
	}
}

func validateAllowedFields(scope string, fields map[string]any, allowed ...string) error {
	allowedSet := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		allowedSet[name] = true
	}
	for key := range fields {
		if !allowedSet[key] {
			return fmt.Errorf("%s record has unknown field %q", scope, key)
		}
	}
	return nil
}

func stringField(scope string, fields map[string]any, name string, required bool) (string, error) {
	raw, ok := fields[name]
	if !ok {
		if required {
			return "", fmt.Errorf("%s record is missing field %q", scope, name)
		}
		return "", nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s record field %q must be a string", scope, name)
	}
	return value, nil
}

func intField(scope string, fields map[string]any, name string, required bool) (int64, bool, error) {
	raw, ok := fields[name]
	if !ok {
		if required {
			return 0, false, fmt.Errorf("%s record is missing field %q", scope, name)
		}
		return 0, false, nil
	}
	number, ok := raw.(json.Number)
	if !ok {
		return 0, true, fmt.Errorf("%s record field %q must be an integer", scope, name)
	}
	text := string(number)
	if strings.ContainsAny(text, ".eE") {
		return 0, true, fmt.Errorf("%s record field %q must be an exact integer", scope, name)
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, true, fmt.Errorf("%s record field %q is outside the signed 64-bit range", scope, name)
	}
	return value, true, nil
}
