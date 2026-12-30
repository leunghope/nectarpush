package dbbackup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

type failingManifestReader struct{}

func (failingManifestReader) Read([]byte) (int, error) {
	return 0, errors.New("read failure")
}

func TestParseLegacyManifest(t *testing.T) {
	rows := legacyTableRowCounts()
	rowsJSON, err := json.Marshal(rows)
	if err != nil {
		t.Fatalf("marshal tableRows: %v", err)
	}
	validSHA := strings.Repeat("a", 64)
	validJSON := fmt.Sprintf(`{"format":%q,"sha256":%q,"tableRows":%s}`, LegacyManifestFormat, validSHA, rowsJSON)

	parsed, err := ParseLegacyManifest(strings.NewReader(validJSON))
	if err != nil {
		t.Fatalf("ParseLegacyManifest(valid): %v", err)
	}
	want := &LegacyManifest{Format: LegacyManifestFormat, SHA256: validSHA, TableRows: rows}
	if !reflect.DeepEqual(parsed, want) {
		t.Fatalf("parsed manifest = %+v, want %+v", parsed, want)
	}

	withWhitespace := " \n\t" + validJSON + "\r\n "
	parsed, err = ParseLegacyManifest(strings.NewReader(withWhitespace))
	if err != nil {
		t.Fatalf("ParseLegacyManifest(valid with surrounding whitespace): %v", err)
	}
	if !reflect.DeepEqual(parsed, want) {
		t.Fatalf("parsed manifest with whitespace = %+v, want %+v", parsed, want)
	}

	if _, err := ParseLegacyManifest(nil); err == nil {
		t.Fatal("ParseLegacyManifest(nil) unexpectedly succeeded")
	}
	if _, err := ParseLegacyManifest(failingManifestReader{}); err == nil {
		t.Fatal("ParseLegacyManifest(reader error) unexpectedly succeeded")
	}

	rowsWithout := func(table string) string {
		copied := legacyTableRowCounts()
		delete(copied, table)
		encoded, marshalErr := json.Marshal(copied)
		if marshalErr != nil {
			t.Fatalf("marshal rows without %s: %v", table, marshalErr)
		}
		return string(encoded)
	}
	rowsWithExtra := legacyTableRowCounts()
	rowsWithExtra["Extra"] = 0
	rowsWithExtraJSON, err := json.Marshal(rowsWithExtra)
	if err != nil {
		t.Fatalf("marshal rows with extra: %v", err)
	}

	build := func(format, sha, tableRows string) string {
		return fmt.Sprintf(`{"format":%s,"sha256":%s,"tableRows":%s}`, format, sha, tableRows)
	}
	quoted := func(v string) string { return fmt.Sprintf("%q", v) }
	validTableRowsJSON := string(rowsJSON)

	cases := []struct {
		name string
		raw  string
	}{
		{name: "empty input", raw: ""},
		{name: "whitespace only", raw: " \n\t\r\n"},
		{name: "non-object array", raw: "[]"},
		{name: "non-object string", raw: `"manifest"`},
		{name: "non-object number", raw: "123"},
		{name: "non-object null", raw: "null"},
		{name: "unknown top-level field", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), validTableRowsJSON[:len(validTableRowsJSON)-1]+`,"extra":true}`)},
		{name: "duplicate top-level format key", raw: fmt.Sprintf(`{"format":%q,"format":%q,"sha256":%q,"tableRows":%s}`, LegacyManifestFormat, LegacyManifestFormat, validSHA, validTableRowsJSON)},
		{name: "duplicate tableRows key", raw: fmt.Sprintf(`{"format":%q,"sha256":%q,"tableRows":%s,"tableRows":%s}`, LegacyManifestFormat, validSHA, validTableRowsJSON, validTableRowsJSON)},
		{name: "duplicate table key", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), strings.Replace(validTableRowsJSON, `"User":2`, `"User":2,"User":2`, 1))},
		{name: "missing format", raw: fmt.Sprintf(`{"sha256":%q,"tableRows":%s}`, validSHA, validTableRowsJSON)},
		{name: "empty format", raw: build(quoted(""), quoted(validSHA), validTableRowsJSON)},
		{name: "non-string format", raw: build("123", quoted(validSHA), validTableRowsJSON)},
		{name: "unsupported format", raw: build(quoted("nectarpush-legacy-manifest-v2"), quoted(validSHA), validTableRowsJSON)},
		{name: "missing sha256", raw: fmt.Sprintf(`{"format":%q,"tableRows":%s}`, LegacyManifestFormat, validTableRowsJSON)},
		{name: "empty sha256", raw: build(quoted(LegacyManifestFormat), quoted(""), validTableRowsJSON)},
		{name: "non-string sha256", raw: build(quoted(LegacyManifestFormat), "123", validTableRowsJSON)},
		{name: "uppercase sha256", raw: build(quoted(LegacyManifestFormat), quoted(strings.ToUpper(validSHA)), validTableRowsJSON)},
		{name: "short sha256", raw: build(quoted(LegacyManifestFormat), quoted(validSHA[:63]), validTableRowsJSON)},
		{name: "long sha256", raw: build(quoted(LegacyManifestFormat), quoted(validSHA+"0"), validTableRowsJSON)},
		{name: "non-hex sha256", raw: build(quoted(LegacyManifestFormat), quoted(strings.Repeat("g", 64)), validTableRowsJSON)},
		{name: "missing tableRows", raw: fmt.Sprintf(`{"format":%q,"sha256":%q}`, LegacyManifestFormat, validSHA)},
		{name: "null tableRows", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), "null")},
		{name: "array tableRows", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), "[]")},
		{name: "string tableRows", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), `"rows"`)},
		{name: "missing table", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), rowsWithout("Option"))},
		{name: "unknown extra table", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), string(rowsWithExtraJSON))},
		{name: "negative row count", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), strings.Replace(validTableRowsJSON, `"User":2`, `"User":-1`, 1))},
		{name: "float row count", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), strings.Replace(validTableRowsJSON, `"User":2`, `"User":1.0`, 1))},
		{name: "exponent row count", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), strings.Replace(validTableRowsJSON, `"User":2`, `"User":1e2`, 1))},
		{name: "string row count", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), strings.Replace(validTableRowsJSON, `"User":2`, `"User":"2"`, 1))},
		{name: "bool row count", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), strings.Replace(validTableRowsJSON, `"User":2`, `"User":true`, 1))},
		{name: "null row count", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), strings.Replace(validTableRowsJSON, `"User":2`, `"User":null`, 1))},
		{name: "overflow row count", raw: build(quoted(LegacyManifestFormat), quoted(validSHA), strings.Replace(validTableRowsJSON, `"User":2`, `"User":9223372036854775808`, 1))},
		{name: "truncated JSON", raw: validJSON[:len(validJSON)-1]},
		{name: "trailing JSON object", raw: validJSON + ` {}`},
		{name: "trailing garbage", raw: validJSON + " x"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, parseErr := ParseLegacyManifest(strings.NewReader(tc.raw))
			if parseErr == nil {
				t.Fatalf("ParseLegacyManifest unexpectedly accepted %s", tc.name)
			}
			message := parseErr.Error()
			if !strings.HasPrefix(message, "invalid legacy manifest") {
				t.Fatalf("error = %q, want safe invalid legacy manifest prefix", message)
			}
			if strings.Contains(message, validSHA) {
				t.Fatalf("error echoed manifest sha256: %q", message)
			}
			assertSafeErrorText(t, message)
		})
	}

	if _, err := ParseLegacyManifest(bytes.NewReader([]byte{0xff, 0xfe})); err == nil {
		t.Fatal("ParseLegacyManifest accepted invalid UTF-8")
	} else if !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("invalid UTF-8 error = %v, want UTF-8 diagnostic", err)
	}
}

func TestValidateLegacyManifest(t *testing.T) {
	raw := legacyV1Archive(t)
	legacyBackup, err := Parse(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Parse(legacy v1): %v", err)
	}
	if !legacyBackup.Legacy || legacyBackup.LegacySHA256 == "" {
		t.Fatalf("legacy backup missing Legacy/LegacySHA256: %+v", legacyBackup)
	}
	valid := legacyManifestForArchive(t, raw, legacyTableRowCounts())
	clone := func(m *LegacyManifest) *LegacyManifest {
		if m == nil {
			return nil
		}
		copied := *m
		copied.TableRows = make(map[string]int, len(m.TableRows))
		for key, value := range m.TableRows {
			copied.TableRows[key] = value
		}
		return &copied
	}
	cloneBackup := func(b *Backup) *Backup {
		if b == nil {
			return nil
		}
		copied := *b
		return &copied
	}

	if err := ValidateLegacyManifest(legacyBackup, valid); err != nil {
		t.Fatalf("ValidateLegacyManifest(valid): %v", err)
	}

	v2Backup, err := Parse(bytes.NewReader(fixtureArchive(t)))
	if err != nil {
		t.Fatalf("Parse(v2): %v", err)
	}
	if v2Backup.Legacy {
		t.Fatal("fixture v2 backup marked Legacy")
	}

	cases := []struct {
		name     string
		backup   *Backup
		manifest *LegacyManifest
	}{
		{name: "nil backup", backup: nil, manifest: valid},
		{name: "non-legacy backup", backup: v2Backup, manifest: valid},
		{name: "nil manifest", backup: legacyBackup, manifest: nil},
		{name: "empty legacy sha", backup: func() *Backup { b := cloneBackup(legacyBackup); b.LegacySHA256 = ""; return b }(), manifest: valid},
		{name: "wrong format", backup: legacyBackup, manifest: func() *LegacyManifest { m := clone(valid); m.Format = "other"; return m }()},
		{name: "uppercase manifest sha", backup: legacyBackup, manifest: func() *LegacyManifest { m := clone(valid); m.SHA256 = strings.ToUpper(m.SHA256); return m }()},
		{name: "short manifest sha", backup: legacyBackup, manifest: func() *LegacyManifest { m := clone(valid); m.SHA256 = m.SHA256[:63]; return m }()},
		{name: "sha mismatch", backup: legacyBackup, manifest: func() *LegacyManifest { m := clone(valid); m.SHA256 = strings.Repeat("0", 64); return m }()},
		{name: "nil tableRows", backup: legacyBackup, manifest: func() *LegacyManifest { m := clone(valid); m.TableRows = nil; return m }()},
		{name: "missing table entry", backup: legacyBackup, manifest: func() *LegacyManifest { m := clone(valid); delete(m.TableRows, "Option"); return m }()},
		{name: "extra unknown table", backup: legacyBackup, manifest: func() *LegacyManifest { m := clone(valid); m.TableRows["Extra"] = 0; return m }()},
		{name: "negative row count", backup: legacyBackup, manifest: func() *LegacyManifest { m := clone(valid); m.TableRows["Option"] = -1; return m }()},
		{name: "row count mismatch", backup: legacyBackup, manifest: func() *LegacyManifest { m := clone(valid); m.TableRows["Option"]++; return m }()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			validateErr := ValidateLegacyManifest(tc.backup, tc.manifest)
			if validateErr == nil {
				t.Fatalf("ValidateLegacyManifest accepted %s", tc.name)
			}
			message := validateErr.Error()
			if !strings.HasPrefix(message, "invalid legacy manifest") {
				t.Fatalf("error = %q, want safe invalid legacy manifest prefix", message)
			}
			assertSafeErrorText(t, message)
		})
	}
}

func TestLegacyManifestImportGate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	handle := openMigratedSQLiteForStrictTest(t)
	t.Cleanup(func() { _ = handle.Close() })

	raw := legacyV1Archive(t)
	valid := legacyManifestForArchive(t, raw, legacyTableRowCounts())
	clone := func(m *LegacyManifest) *LegacyManifest {
		copied := *m
		copied.TableRows = make(map[string]int, len(m.TableRows))
		for key, value := range m.TableRows {
			copied.TableRows[key] = value
		}
		return &copied
	}
	before := snapshotTarget(t, ctx, handle, db.EngineSQLite)

	badFormat := clone(valid)
	badFormat.Format = "other"
	badSHA := clone(valid)
	badSHA.SHA256 = strings.Repeat("0", 64)
	missingTable := clone(valid)
	delete(missingTable.TableRows, "Option")
	extraTable := clone(valid)
	extraTable.TableRows["Extra"] = 0
	negativeCount := clone(valid)
	negativeCount.TableRows["Option"] = -1
	mismatchCount := clone(valid)
	mismatchCount.TableRows["Option"]++

	cases := []struct {
		name      string
		opts      Options
		wantStage string
		wantError string
	}{
		{name: "missing manifest", opts: Options{AllowLegacy: true}, wantStage: "legacy", wantError: "trusted external legacy manifest"},
		{name: "wrong format", opts: Options{AllowLegacy: true, LegacyManifest: badFormat}, wantStage: "legacy_manifest", wantError: "unsupported format"},
		{name: "bad sha", opts: Options{AllowLegacy: true, LegacyManifest: badSHA}, wantStage: "legacy_manifest", wantError: "sha256 does not match"},
		{name: "missing table", opts: Options{AllowLegacy: true, LegacyManifest: missingTable}, wantStage: "legacy_manifest", wantError: "exactly the eight application tables"},
		{name: "extra table", opts: Options{AllowLegacy: true, LegacyManifest: extraTable}, wantStage: "legacy_manifest", wantError: "exactly the eight application tables"},
		{name: "negative count", opts: Options{AllowLegacy: true, LegacyManifest: negativeCount}, wantStage: "legacy_manifest", wantError: "must be non-negative"},
		{name: "count mismatch", opts: Options{AllowLegacy: true, LegacyManifest: mismatchCount}, wantStage: "legacy_manifest", wantError: "row count mismatch"},
		{name: "reset with legacy manifest", opts: Options{AllowLegacy: true, Reset: true, LegacyManifest: valid}, wantStage: "legacy", wantError: "cannot be combined with reset"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			importErr := Import(ctx, handle, db.EngineSQLite, bytes.NewReader(raw), tc.opts)
			parsedErr := assertBackupImportState(t, importErr, ImportNotCommitted, tc.wantStage)
			if !strings.Contains(importErr.Error(), tc.wantError) {
				t.Fatalf("error = %v, want substring %q", importErr, tc.wantError)
			}
			assertSafeErrorText(t, importErr.Error())
			assertSnapshotUnchanged(t, "manifest gate "+tc.name, before, snapshotTarget(t, ctx, handle, db.EngineSQLite))
			t.Logf("DB-01 evidence test=%s engine=sqlite scenario=manifest_gate_%s state=%s stage=%s exit_rejected=true target_unchanged=true",
				t.Name(), strings.ReplaceAll(tc.name, " ", "_"), parsedErr.State, parsedErr.Stage)
		})
	}

	if err := Import(ctx, handle, db.EngineSQLite, bytes.NewReader(raw), Options{AllowLegacy: true, LegacyManifest: valid}); err != nil {
		t.Fatalf("valid legacy manifest import failed: %v", err)
	}
	assertRound2FixtureComplete(t, ctx, handle, db.EngineSQLite)
	t.Logf("DB-01 evidence test=%s engine=sqlite scenario=manifest_gate_valid_import state=nil exit_rejected=false target_fixture_ok=true", t.Name())
}
