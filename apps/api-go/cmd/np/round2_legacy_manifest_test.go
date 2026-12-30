package main

// R-03.1 controlled legacy import: a footer-less v1 backup is only accepted
// when the operator supplies a trusted external manifest attesting the exact
// uncompressed JSONL bytes and the row count of all eight tables. Without that
// evidence a v1 backup truncated at a complete-record boundary is
// indistinguishable from a complete shorter backup, so it must be refused.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const round2LegacyManifestFormat = "nectarpush-legacy-manifest-v1"

func round2LegacyManifestBytes(t *testing.T, format, sha string, tableRows map[string]int) []byte {
	t.Helper()
	body, err := json.Marshal(struct {
		Format    string         `json:"format"`
		SHA256    string         `json:"sha256"`
		TableRows map[string]int `json:"tableRows"`
	}{Format: format, SHA256: sha, TableRows: tableRows})
	if err != nil {
		t.Fatalf("encode legacy manifest: %v", err)
	}
	return body
}

func round2FullTableRows(fx *round2Fixture) map[string]int {
	rows := make(map[string]int, len(fx.dump.Counts))
	for table, count := range fx.dump.Counts {
		rows[table] = int(count)
	}
	return rows
}

func round2WriteManifestForFile(t *testing.T, manifestPath, dataPath string, tableRows map[string]int) {
	t.Helper()
	sha, _ := round2FileDigest(t, dataPath)
	round2WriteRaw(t, manifestPath, round2LegacyManifestBytes(t, round2LegacyManifestFormat, sha, tableRows))
}

func TestRound2CLILegacyV1Policy(t *testing.T) {
	ctx := context.Background()
	fx := round2NewFixture(t, true)
	plain := filepath.Join(fx.ws.Root, "large.json")
	gzPath := filepath.Join(fx.ws.Root, "large.json.gz")
	round2MakeBackup(t, fx.ws, fx.path, gzPath)
	round2DecompressGzip(t, gzPath, plain)

	v1Full := filepath.Join(fx.ws.Root, "v1-full.jsonl")
	originalRows, keptRows, droppedNone := round2WriteV1FromV2(t, plain, v1Full, false)
	if originalRows != 931 || keptRows != 931 || droppedNone != nil {
		t.Fatalf("v1 full: original=%d kept=%d dropped=%d", originalRows, keptRows, len(droppedNone))
	}
	v1Truncated := filepath.Join(fx.ws.Root, "v1-truncated-record-boundary.jsonl")
	truncOriginal, truncKept, droppedLine := round2WriteV1FromV2(t, plain, v1Truncated, true)
	if truncOriginal != 931 || truncKept != 930 || len(droppedLine) == 0 {
		t.Fatalf("v1 truncated: original=%d kept=%d droppedLen=%d", truncOriginal, truncKept, len(droppedLine))
	}
	var droppedObj map[string]any
	if err := json.Unmarshal(droppedLine, &droppedObj); err != nil {
		t.Fatalf("dropped line is not valid JSON: %v", err)
	}
	if droppedObj["type"] != "row" {
		t.Fatalf("dropped line type=%v want row", droppedObj["type"])
	}
	v1NoLastTable := filepath.Join(fx.ws.Root, "v1-no-last-table.jsonl")
	round2WriteV1WithoutLastTable(t, plain, v1NoLastTable)
	v1HeaderOnly := filepath.Join(fx.ws.Root, "v1-header-only.jsonl")
	round2WriteV1HeaderOnly(t, plain, v1HeaderOnly)
	v1MidRecord := filepath.Join(fx.ws.Root, "v1-mid-record.jsonl")
	fullBytes, err := os.ReadFile(v1Full)
	if err != nil {
		t.Fatalf("read v1 full: %v", err)
	}
	fullBytes = []byte(strings.TrimSuffix(string(fullBytes), "\n"))
	if len(fullBytes) < 30 {
		t.Fatal("v1 full unexpectedly short")
	}
	round2WriteRaw(t, v1MidRecord, fullBytes[:len(fullBytes)-17])
	v1FullGz := filepath.Join(fx.ws.Root, "v1-full.jsonl.gz")
	round2GzipFile(t, v1Full, v1FullGz)
	v1TruncatedGz := filepath.Join(fx.ws.Root, "v1-truncated.jsonl.gz")
	round2GzipFile(t, v1Truncated, v1TruncatedGz)

	fullRows := round2FullTableRows(fx)
	fullSHA, _ := round2FileDigest(t, v1Full)
	truncSHA, _ := round2FileDigest(t, v1Truncated)
	manifestFull := filepath.Join(fx.ws.Root, "legacy-full.manifest.json")
	round2WriteManifestForFile(t, manifestFull, v1Full, fullRows)
	manifestOriginalForTruncated := filepath.Join(fx.ws.Root, "legacy-truncated-original.manifest.json")
	round2WriteRaw(t, manifestOriginalForTruncated, round2LegacyManifestBytes(t, round2LegacyManifestFormat, fullSHA, fullRows))
	manifestSelfSHAForTruncated := filepath.Join(fx.ws.Root, "legacy-truncated-selfsha.manifest.json")
	round2WriteRaw(t, manifestSelfSHAForTruncated, round2LegacyManifestBytes(t, round2LegacyManifestFormat, truncSHA, fullRows))
	t.Logf("R-03.1 v1 construction: v2PlainBytes=%d originalRows=%d truncatedKeptRows=%d droppedLineBytes=%d droppedTable=%v v1FullSHA256=%s v1TruncatedSHA256=%s",
		func() int { data, _ := os.ReadFile(plain); return len(data) }(), truncOriginal, truncKept, len(droppedLine), droppedObj["table"], fullSHA, truncSHA)

	const (
		legacyRefused       = "restore: legacy (v1) backup refused; pass --allow-legacy with a matching --legacy-manifest <file> to import it only into an empty target without --reset\n"
		legacyNeedsEmpty    = "restore: --allow-legacy requires an empty target; target already contains application data\n"
		legacyWithReset     = "restore: --allow-legacy cannot be combined with --reset\n"
		legacyNeedsManifest = "restore: --allow-legacy requires --legacy-manifest <file>\n"
		manifestNeedsAllow  = "restore: --legacy-manifest requires --allow-legacy\n"
		manifestMismatch    = "restore: legacy manifest does not match the legacy backup; refusing to import\n"
		manifestUnreadable  = "restore: legacy manifest file is not readable\n"
		manifestInvalid     = "restore: legacy manifest validation failed\n"
	)

	t.Run("legacy policy flags and non-empty target", func(t *testing.T) {
		dir := filepath.Join(fx.ws.Root, "legacy-nonempty")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		target := filepath.Join(dir, "target.db")
		beforeDump := round2BuildSmallTargetWithMarker(t, ctx, target)
		before, beforeSize := round2FileDigest(t, target)

		cases := []struct {
			name string
			args []string
			code int
			want string
		}{
			{
				name: "v1 without allow",
				args: []string{"restore", "--in", v1Full, "--db", target},
				code: exitConfig, want: legacyRefused,
			},
			{
				name: "v1 allow without manifest",
				args: []string{"restore", "--in", v1Full, "--db", target, "--allow-legacy"},
				code: exitConfig, want: legacyNeedsManifest,
			},
			{
				name: "v1 allow with matching manifest but non-empty target",
				args: []string{"restore", "--in", v1Full, "--db", target, "--allow-legacy", "--legacy-manifest", manifestFull},
				code: exitConfig, want: legacyNeedsEmpty,
			},
			{
				name: "v1 allow and reset without manifest",
				args: []string{"restore", "--in", v1Full, "--db", target, "--allow-legacy", "--reset"},
				code: exitConfig, want: legacyWithReset,
			},
			{
				name: "v1 allow reset and manifest",
				args: []string{"restore", "--in", v1Full, "--db", target, "--allow-legacy", "--legacy-manifest", manifestFull, "--reset"},
				code: exitConfig, want: legacyWithReset,
			},
			{
				name: "v1 manifest without allow",
				args: []string{"restore", "--in", v1Full, "--db", target, "--legacy-manifest", manifestFull},
				code: exitConfig, want: manifestNeedsAllow,
			},
			{
				name: "v2 allow without manifest",
				args: []string{"restore", "--in", gzPath, "--db", target, "--allow-legacy"},
				code: exitConfig, want: legacyNeedsManifest,
			},
			{
				name: "v2 manifest without allow",
				args: []string{"restore", "--in", gzPath, "--db", target, "--legacy-manifest", manifestFull},
				code: exitConfig, want: manifestNeedsAllow,
			},
			{
				name: "v2 reset with allow",
				args: []string{"restore", "--in", gzPath, "--db", target, "--allow-legacy", "--reset"},
				code: exitConfig, want: legacyWithReset,
			},
			{
				name: "v2 reset with allow and manifest",
				args: []string{"restore", "--in", gzPath, "--db", target, "--allow-legacy", "--legacy-manifest", manifestFull, "--reset"},
				code: exitConfig, want: legacyWithReset,
			},
			{
				name: "manifest and reset without allow",
				args: []string{"restore", "--in", v1Full, "--db", target, "--legacy-manifest", manifestFull, "--reset"},
				code: exitConfig, want: manifestNeedsAllow,
			},
		}
		for _, tc := range cases {
			res := round2RunCLI(t, fx.ws, nil, tc.args...)
			round2RequireCLI(t, tc.name, res, tc.code, "")
			if res.Stderr != tc.want {
				t.Fatalf("%s: stderr=%q want=%q", tc.name, res.Stderr, tc.want)
			}
		}
		after, afterSize := round2FileDigest(t, target)
		if after != before || afterSize != beforeSize {
			t.Fatalf("legacy refusals modified target: before=%s/%d after=%s/%d", before, beforeSize, after, afterSize)
		}
		round2AssertDumpsEqual(t, "legacy refusals target unchanged", beforeDump, round2DumpSQLitePath(t, ctx, target))
		round2RequireDirContents(t, "legacy refusals", dir, "target.db")
		round2RequireNoSnapshotsOrPartials(t, "legacy refusals", dir)
	})

	t.Run("legacy refusal never creates target", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"v1-full without allow", []string{"restore", "--in", v1Full}, legacyRefused},
			{"v1-truncated without allow", []string{"restore", "--in", v1Truncated}, legacyRefused},
			{"v1-gzip without allow", []string{"restore", "--in", v1FullGz}, legacyRefused},
			{"v1 allow without manifest", []string{"restore", "--in", v1Full, "--allow-legacy"}, legacyNeedsManifest},
			{"v1 manifest without allow", []string{"restore", "--in", v1Full, "--legacy-manifest", manifestFull}, manifestNeedsAllow},
		} {
			target := filepath.Join(fx.ws.Root, "legacy-missing-"+strings.ReplaceAll(tc.name, " ", "-")+".db")
			res := round2RunCLI(t, fx.ws, nil, append(tc.args, "--db", target)...)
			round2RequireCLI(t, tc.name, res, exitConfig, "")
			if res.Stderr != tc.want {
				t.Fatalf("%s: stderr=%q want=%q", tc.name, res.Stderr, tc.want)
			}
			if round2Exists(target) {
				t.Fatalf("%s created target %s", tc.name, target)
			}
		}
	})

	t.Run("truncated v1 with original full manifest is refused", func(t *testing.T) {
		target := filepath.Join(fx.ws.Root, "legacy-truncated-original-manifest.db")
		res := round2RunCLI(t, fx.ws, nil, "restore", "--in", v1Truncated, "--db", target, "--allow-legacy", "--legacy-manifest", manifestOriginalForTruncated)
		round2RequireCLI(t, "truncated v1 + full manifest", res, exitConfig, "")
		if res.Stderr != manifestMismatch {
			t.Fatalf("truncated v1 + full manifest stderr=%q want=%q", res.Stderr, manifestMismatch)
		}
		if round2Exists(target) {
			t.Fatalf("truncated v1 + full manifest created target %s", target)
		}
	})

	t.Run("truncated v1 with rewritten sha but original row counts is refused", func(t *testing.T) {
		target := filepath.Join(fx.ws.Root, "legacy-truncated-selfsha-manifest.db")
		res := round2RunCLI(t, fx.ws, nil, "restore", "--in", v1Truncated, "--db", target, "--allow-legacy", "--legacy-manifest", manifestSelfSHAForTruncated)
		round2RequireCLI(t, "truncated v1 + self-sha manifest", res, exitConfig, "")
		if res.Stderr != manifestMismatch {
			t.Fatalf("truncated v1 + self-sha manifest stderr=%q want=%q", res.Stderr, manifestMismatch)
		}
		if round2Exists(target) {
			t.Fatalf("truncated v1 + self-sha manifest created target %s", target)
		}
	})

	t.Run("truncated v1 gzip with full manifest is refused", func(t *testing.T) {
		target := filepath.Join(fx.ws.Root, "legacy-truncated-gzip.db")
		res := round2RunCLI(t, fx.ws, nil, "restore", "--in", v1TruncatedGz, "--db", target, "--allow-legacy", "--legacy-manifest", manifestFull)
		round2RequireCLI(t, "truncated v1 gzip + full manifest", res, exitConfig, "")
		if res.Stderr != manifestMismatch {
			t.Fatalf("truncated v1 gzip + full manifest stderr=%q want=%q", res.Stderr, manifestMismatch)
		}
		if round2Exists(target) {
			t.Fatalf("truncated v1 gzip + full manifest created target %s", target)
		}
	})

	t.Run("complete v1 imports into empty targets only with matching manifest", func(t *testing.T) {
		// Missing SQLite target: empty target, created on success.
		missingDir := filepath.Join(fx.ws.Root, "legacy-full-missing")
		if err := os.MkdirAll(missingDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		missingTarget := filepath.Join(missingDir, "target.db")
		res := round2RunCLI(t, fx.ws, nil, "restore", "--in", v1Full, "--db", missingTarget, "--allow-legacy", "--legacy-manifest", manifestFull)
		round2RequireCLI(t, "v1 full to missing target", res, exitOK, "restore completed\n")
		if res.Stderr != "" {
			t.Fatalf("v1 full stderr=%q want empty", res.Stderr)
		}
		round2AssertDumpsEqual(t, "v1 full to missing target", fx.dump, round2DumpSQLitePath(t, ctx, missingTarget))
		round2RequireDirContents(t, "v1 full missing dir", missingDir, "target.db")

		// Existing migrated but empty target.
		emptyDir := filepath.Join(fx.ws.Root, "legacy-full-empty")
		if err := os.MkdirAll(emptyDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		emptyTarget := filepath.Join(emptyDir, "target.db")
		handle := round2OpenWriteSQLite(t, ctx, emptyTarget)
		if err := handle.Close(); err != nil {
			t.Fatalf("close empty target: %v", err)
		}
		res = round2RunCLI(t, fx.ws, nil, "restore", "--in", v1Full, "--db", emptyTarget, "--allow-legacy", "--legacy-manifest", manifestFull)
		round2RequireCLI(t, "v1 full to empty migrated target", res, exitOK, "restore completed\n")
		if res.Stderr != "" {
			t.Fatalf("v1 full empty target stderr=%q want empty", res.Stderr)
		}
		round2AssertDumpsEqual(t, "v1 full to empty migrated target", fx.dump, round2DumpSQLitePath(t, ctx, emptyTarget))
		round2RequireDirContents(t, "v1 full empty dir", emptyDir, "target.db")
	})

	t.Run("v1 gzip uses the uncompressed JSONL digest", func(t *testing.T) {
		dir := filepath.Join(fx.ws.Root, "legacy-full-gzip")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		target := filepath.Join(dir, "target.db")
		res := round2RunCLI(t, fx.ws, nil, "restore", "--in", v1FullGz, "--db", target, "--allow-legacy", "--legacy-manifest", manifestFull)
		round2RequireCLI(t, "v1 gzip with plain JSONL manifest", res, exitOK, "restore completed\n")
		if res.Stderr != "" {
			t.Fatalf("v1 gzip stderr=%q want empty", res.Stderr)
		}
		round2AssertDumpsEqual(t, "v1 gzip with plain JSONL manifest", fx.dump, round2DumpSQLitePath(t, ctx, target))
		round2RequireDirContents(t, "v1 gzip dir", dir, "target.db")

		// A manifest attesting the compressed bytes instead of the JSONL bytes
		// must be refused.
		gzSHA, _ := round2FileDigest(t, v1FullGz)
		manifestCompressed := filepath.Join(fx.ws.Root, "legacy-compressed-sha.manifest.json")
		round2WriteRaw(t, manifestCompressed, round2LegacyManifestBytes(t, round2LegacyManifestFormat, gzSHA, fullRows))
		badTarget := filepath.Join(fx.ws.Root, "legacy-full-gzip-wrongsha.db")
		res = round2RunCLI(t, fx.ws, nil, "restore", "--in", v1FullGz, "--db", badTarget, "--allow-legacy", "--legacy-manifest", manifestCompressed)
		round2RequireCLI(t, "v1 gzip with compressed-bytes sha", res, exitConfig, "")
		if res.Stderr != manifestMismatch {
			t.Fatalf("v1 gzip compressed sha stderr=%q want=%q", res.Stderr, manifestMismatch)
		}
		if round2Exists(badTarget) {
			t.Fatalf("v1 gzip compressed sha created target %s", badTarget)
		}
	})

	t.Run("v2 with legacy flags follows policy and path", func(t *testing.T) {
		dir := filepath.Join(fx.ws.Root, "v2-allow-legacy-manifest")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		target := filepath.Join(dir, "target.db")
		res := round2RunCLI(t, fx.ws, nil, "restore", "--in", gzPath, "--db", target, "--allow-legacy", "--legacy-manifest", manifestFull)
		round2RequireCLI(t, "v2 with allow-legacy and manifest", res, exitOK, "restore completed\n")
		if res.Stderr != "" {
			t.Fatalf("v2 with legacy flags stderr=%q want empty", res.Stderr)
		}
		round2AssertDumpsEqual(t, "v2 with allow-legacy and manifest", fx.dump, round2DumpSQLitePath(t, ctx, target))
		round2RequireDirContents(t, "v2 legacy flags dir", dir, "target.db")
	})

	t.Run("malformed v1 variants are rejected even with manifest", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			path string
		}{
			{"missing-last-table", v1NoLastTable},
			{"header-only", v1HeaderOnly},
			{"mid-record-cut", v1MidRecord},
		} {
			target := filepath.Join(fx.ws.Root, "legacy-malformed-"+tc.name+".db")
			res := round2RunCLI(t, fx.ws, nil, "restore", "--in", tc.path, "--db", target, "--allow-legacy", "--legacy-manifest", manifestFull)
			round2RequireCLI(t, "malformed v1 "+tc.name, res, exitFailure, "")
			if !strings.HasPrefix(res.Stderr, "restore: invalid backup: ") {
				t.Fatalf("%s stderr=%q want invalid backup prefix", tc.name, res.Stderr)
			}
			if round2Exists(target) {
				t.Fatalf("%s created target %s", tc.name, target)
			}
		}
	})

	t.Run("missing unreadable or malformed manifest is refused before target", func(t *testing.T) {
		secret := round2RandomMarker("legacy-manifest-secret")
		base := round2LegacyManifestBytes(t, round2LegacyManifestFormat, fullSHA, fullRows)
		rowsNoTable := round2FullTableRows(fx)
		delete(rowsNoTable, "Message")
		rowsExtraTable := round2FullTableRows(fx)
		rowsExtraTable["Unknown"] = 1
		rowsNegative := round2FullTableRows(fx)
		rowsNegative["Option"] = -1
		rowsWrongType := map[string]any{}
		for table, count := range fullRows {
			rowsWrongType[table] = count
		}
		rowsWrongType["Option"] = "4"
		badFormat := round2LegacyManifestBytes(t, "wrong-legacy-manifest", fullSHA, fullRows)
		badSHA := round2LegacyManifestBytes(t, round2LegacyManifestFormat, strings.Repeat("0", 64), fullRows)
		badSHAChars := round2LegacyManifestBytes(t, round2LegacyManifestFormat, strings.Repeat("g", 64), fullRows)
		upperSHA := round2LegacyManifestBytes(t, round2LegacyManifestFormat, strings.ToUpper(fullSHA), fullRows)
		missingFormat, _ := json.Marshal(map[string]any{"sha256": fullSHA, "tableRows": fullRows})
		missingSHA, _ := json.Marshal(map[string]any{"format": round2LegacyManifestFormat, "tableRows": fullRows})
		missingRows, _ := json.Marshal(map[string]any{"format": round2LegacyManifestFormat, "sha256": fullSHA})
		unknownField, _ := json.Marshal(map[string]any{"format": round2LegacyManifestFormat, "sha256": fullSHA, "tableRows": fullRows, "extra": secret})
		nullRows, _ := json.Marshal(map[string]any{"format": round2LegacyManifestFormat, "sha256": fullSHA, "tableRows": nil})
		missingTable, _ := json.Marshal(map[string]any{"format": round2LegacyManifestFormat, "sha256": fullSHA, "tableRows": rowsNoTable})
		extraTable, _ := json.Marshal(map[string]any{"format": round2LegacyManifestFormat, "sha256": fullSHA, "tableRows": rowsExtraTable})
		negativeRows, _ := json.Marshal(map[string]any{"format": round2LegacyManifestFormat, "sha256": fullSHA, "tableRows": rowsNegative})
		wrongType, _ := json.Marshal(map[string]any{"format": round2LegacyManifestFormat, "sha256": fullSHA, "tableRows": rowsWrongType})
		dupKey := []byte(`{"format":"` + round2LegacyManifestFormat + `","sha256":"` + fullSHA + `","sha256":"` + fullSHA + `","tableRows":` + string(mustMarshalJSON(t, fullRows)) + `}`)
		cases := []struct {
			name     string
			path     string
			content  []byte
			wantCode int
			wantErr  string
		}{
			{"missing file", filepath.Join(fx.ws.Root, "no-such-manifest.json"), nil, exitConfig, manifestUnreadable},
			{"directory", filepath.Join(fx.ws.Root, "manifest-directory"), nil, exitConfig, manifestUnreadable},
			{"empty file", filepath.Join(fx.ws.Root, "manifest-empty.json"), []byte{}, exitConfig, manifestInvalid},
			{"whitespace only", filepath.Join(fx.ws.Root, "manifest-whitespace.json"), []byte(" \n\t"), exitConfig, manifestInvalid},
			{"invalid json", filepath.Join(fx.ws.Root, "manifest-badjson.json"), []byte("{not-json " + secret), exitConfig, manifestInvalid},
			{"trailing garbage", filepath.Join(fx.ws.Root, "manifest-trailing.json"), append(append([]byte(nil), base...), []byte(" trailing "+secret)...), exitConfig, manifestInvalid},
			{"unknown field", filepath.Join(fx.ws.Root, "manifest-unknown-field.json"), unknownField, exitConfig, manifestInvalid},
			{"missing format", filepath.Join(fx.ws.Root, "manifest-missing-format.json"), missingFormat, exitConfig, manifestInvalid},
			{"wrong format", filepath.Join(fx.ws.Root, "manifest-wrong-format.json"), badFormat, exitConfig, manifestInvalid},
			{"missing sha", filepath.Join(fx.ws.Root, "manifest-missing-sha.json"), missingSHA, exitConfig, manifestInvalid},
			{"sha wrong value", filepath.Join(fx.ws.Root, "manifest-badsha.json"), badSHA, exitConfig, manifestMismatch},
			{"sha not hex", filepath.Join(fx.ws.Root, "manifest-badsha-chars.json"), badSHAChars, exitConfig, manifestInvalid},
			{"sha uppercase", filepath.Join(fx.ws.Root, "manifest-upper-sha.json"), upperSHA, exitConfig, manifestInvalid},
			{"missing tableRows", filepath.Join(fx.ws.Root, "manifest-missing-rows.json"), missingRows, exitConfig, manifestInvalid},
			{"null tableRows", filepath.Join(fx.ws.Root, "manifest-null-rows.json"), nullRows, exitConfig, manifestInvalid},
			{"missing table", filepath.Join(fx.ws.Root, "manifest-missing-table.json"), missingTable, exitConfig, manifestInvalid},
			{"extra table", filepath.Join(fx.ws.Root, "manifest-extra-table.json"), extraTable, exitConfig, manifestInvalid},
			{"negative count", filepath.Join(fx.ws.Root, "manifest-negative.json"), negativeRows, exitConfig, manifestInvalid},
			{"wrong count type", filepath.Join(fx.ws.Root, "manifest-wrong-type.json"), wrongType, exitConfig, manifestInvalid},
			{"duplicate key", filepath.Join(fx.ws.Root, "manifest-duplicate-key.json"), dupKey, exitConfig, manifestInvalid},
		}
		dir := filepath.Join(fx.ws.Root, "manifest-directory")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir manifest dir: %v", err)
		}
		// Keep an existing non-empty target for one invalid-manifest check as
		// well, so the refusal is proven not to touch existing data.
		existingDir := filepath.Join(fx.ws.Root, "manifest-existing")
		if err := os.MkdirAll(existingDir, 0o700); err != nil {
			t.Fatalf("mkdir existing: %v", err)
		}
		existingTarget := filepath.Join(existingDir, "target.db")
		round2BuildSmallTargetWithMarker(t, ctx, existingTarget)
		existingBefore, existingSize := round2FileDigest(t, existingTarget)

		for _, tc := range cases {
			if tc.content != nil {
				round2WriteRaw(t, tc.path, tc.content)
			}
			target := filepath.Join(fx.ws.Root, "manifest-refused-"+strings.ReplaceAll(tc.name, " ", "-")+".db")
			res := round2RunCLI(t, fx.ws, nil, "restore", "--in", v1Full, "--db", target, "--allow-legacy", "--legacy-manifest", tc.path)
			round2RequireCLI(t, tc.name, res, tc.wantCode, "")
			if res.Stderr != tc.wantErr {
				t.Fatalf("%s: stderr=%q want=%q", tc.name, res.Stderr, tc.wantErr)
			}
			if round2Exists(target) {
				t.Fatalf("%s created target %s", tc.name, target)
			}
			round2AssertNoSecrets(t, tc.name, res.Stdout+res.Stderr, secret)
		}

		existingRes := round2RunCLI(t, fx.ws, nil, "restore", "--in", v1Full, "--db", existingTarget, "--allow-legacy", "--legacy-manifest", cases[4].path)
		round2RequireCLI(t, "invalid manifest with existing target", existingRes, exitConfig, "")
		if existingRes.Stderr != manifestInvalid {
			t.Fatalf("invalid manifest existing target stderr=%q want=%q", existingRes.Stderr, manifestInvalid)
		}
		existingAfter, existingAfterSize := round2FileDigest(t, existingTarget)
		if existingAfter != existingBefore || existingAfterSize != existingSize {
			t.Fatalf("invalid manifest modified existing target: before=%s/%d after=%s/%d", existingBefore, existingSize, existingAfter, existingAfterSize)
		}
		round2RequireDirContents(t, "invalid manifest existing dir", existingDir, "target.db")
		round2AssertNoSecrets(t, "invalid manifest existing target", existingRes.Stdout+existingRes.Stderr, secret)
	})
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return data
}
