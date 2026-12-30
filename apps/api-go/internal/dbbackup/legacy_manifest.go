package dbbackup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// LegacyManifestFormat is the only supported format identifier of a legacy
// version 1 manifest.
const LegacyManifestFormat = "nectarpush-legacy-manifest-v1"

// LegacyManifest is a trusted external inventory for a footer-less version 1
// archive. It records the SHA-256 of the exact uncompressed archive bytes and
// the expected row count of every application table.
//
// The manifest must come from a trusted external source (an operator sidecar
// or an independently recorded inventory). Recomputing it from the archive
// being imported does not provide integrity and defeats the purpose of the
// legacy gate. All fields are required and strictly validated by
// ParseLegacyManifest.
type LegacyManifest struct {
	Format    string         `json:"format"`
	SHA256    string         `json:"sha256"`
	TableRows map[string]int `json:"tableRows"`
}

// ParseLegacyManifest strictly parses a legacy v1 manifest: unknown fields,
// duplicate JSON keys, missing or empty fields, malformed SHA-256 values,
// unknown/missing tables, non-integer or negative row counts, empty input,
// invalid UTF-8 and trailing data are all rejected. It validates the manifest
// itself only; comparing it with a parsed Backup is done by
// ValidateLegacyManifest (and by ImportBackup/Import before opening a
// transaction). Error messages never echo supplied values.
func ParseLegacyManifest(r io.Reader) (*LegacyManifest, error) {
	if r == nil {
		return nil, errors.New("invalid legacy manifest: nil reader")
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, errors.New("invalid legacy manifest: read failed")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("invalid legacy manifest: empty input")
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("invalid legacy manifest: not valid UTF-8")
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	value, err := decodeStrictValue(dec)
	if err != nil {
		return nil, fmt.Errorf("invalid legacy manifest: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("invalid legacy manifest: trailing data after JSON object")
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("invalid legacy manifest: must be a JSON object")
	}
	for key := range fields {
		switch key {
		case "format", "sha256", "tableRows":
		default:
			return nil, errors.New("invalid legacy manifest: unknown field")
		}
	}

	format, err := manifestStringField(fields, "format")
	if err != nil {
		return nil, err
	}
	if format != LegacyManifestFormat {
		return nil, errors.New("invalid legacy manifest: unsupported format")
	}

	sha, err := manifestStringField(fields, "sha256")
	if err != nil {
		return nil, err
	}
	if !isLowerHex64(sha) {
		return nil, errors.New(`invalid legacy manifest: field "sha256" must be 64 lowercase hexadecimal characters`)
	}

	rawRows, ok := fields["tableRows"]
	if !ok {
		return nil, errors.New(`invalid legacy manifest: missing field "tableRows"`)
	}
	rowsObject, ok := rawRows.(map[string]any)
	if !ok {
		return nil, errors.New(`invalid legacy manifest: field "tableRows" must be an object`)
	}
	for key := range rowsObject {
		if !appTableSet[key] {
			return nil, errors.New("invalid legacy manifest: tableRows contains an unknown table")
		}
	}
	tableRows := make(map[string]int, len(appTables))
	for _, table := range appTables {
		rawCount, ok := rowsObject[table]
		if !ok {
			return nil, fmt.Errorf("invalid legacy manifest: missing tableRows entry for table %q", table)
		}
		number, ok := rawCount.(json.Number)
		if !ok {
			return nil, fmt.Errorf("invalid legacy manifest: row count for table %q must be a non-negative integer", table)
		}
		text := string(number)
		if strings.ContainsAny(text, ".eE") {
			return nil, fmt.Errorf("invalid legacy manifest: row count for table %q must be a non-negative integer", table)
		}
		count, parseErr := strconv.ParseInt(text, 10, 64)
		if parseErr != nil || count < 0 || count > int64(^uint(0)>>1) {
			return nil, fmt.Errorf("invalid legacy manifest: row count for table %q must be a non-negative integer", table)
		}
		tableRows[table] = int(count)
	}
	if len(rowsObject) != len(appTables) {
		return nil, errors.New("invalid legacy manifest: tableRows must contain exactly the eight application tables")
	}

	return &LegacyManifest{
		Format:    format,
		SHA256:    sha,
		TableRows: tableRows,
	}, nil
}

// ValidateLegacyManifest checks a trusted manifest against a parsed legacy v1
// backup: both must be legacy, the format must match, the manifest SHA-256
// must equal the backup's raw-byte SHA-256, the table set must be exactly the
// eight application tables and every expected row count must equal the parsed
// row count. It is also safe to call before opening a target database so an
// invalid combination never creates/migrates an empty target. The comparison
// is only meaningful when the manifest came from a trusted external source.
func ValidateLegacyManifest(backup *Backup, manifest *LegacyManifest) error {
	if backup == nil {
		return errors.New("invalid legacy manifest: backup is nil")
	}
	if !backup.Legacy {
		return errors.New("invalid legacy manifest: backup is not a legacy version 1 archive")
	}
	if manifest == nil {
		return errors.New("invalid legacy manifest: trusted external manifest is missing")
	}
	if manifest.Format != LegacyManifestFormat {
		return errors.New("invalid legacy manifest: unsupported format")
	}
	if !isLowerHex64(manifest.SHA256) || !isLowerHex64(backup.LegacySHA256) || manifest.SHA256 != backup.LegacySHA256 {
		return errors.New("invalid legacy manifest: sha256 does not match the exact uncompressed backup bytes")
	}
	if len(manifest.TableRows) != len(appTables) {
		return errors.New("invalid legacy manifest: tableRows must contain exactly the eight application tables")
	}
	for key := range manifest.TableRows {
		if !appTableSet[key] {
			return errors.New("invalid legacy manifest: tableRows contains an unknown table")
		}
	}
	for _, table := range appTables {
		expected, ok := manifest.TableRows[table]
		if !ok {
			return fmt.Errorf("invalid legacy manifest: missing row count for table %q", table)
		}
		if expected < 0 {
			return fmt.Errorf("invalid legacy manifest: row count for table %q must be non-negative", table)
		}
		rows, ok := backup.Rows[table]
		if !ok {
			return fmt.Errorf("invalid legacy manifest: backup is missing rows for table %q", table)
		}
		if len(rows) != expected {
			return fmt.Errorf("invalid legacy manifest: row count mismatch for table %q: manifest expects %d, backup has %d", table, expected, len(rows))
		}
	}
	return nil
}

func manifestStringField(fields map[string]any, name string) (string, error) {
	raw, ok := fields[name]
	if !ok {
		return "", fmt.Errorf("invalid legacy manifest: missing field %q", name)
	}
	value, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("invalid legacy manifest: field %q must be a string", name)
	}
	if value == "" {
		return "", fmt.Errorf("invalid legacy manifest: field %q is empty", name)
	}
	return value, nil
}

func isLowerHex64(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
