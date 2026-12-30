package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var (
	round2ExpectedSmallCounts = map[string]int64{
		"User": 1, "Channel": 0, "Message": 0, "MessageDelivery": 0,
		"Webhook": 0, "Option": 0, "EmailCode": 0, "OAuthBinding": 0,
	}
	round2ExpectedLargeCounts = map[string]int64{
		"User": 6, "Channel": 6, "Message": 600, "MessageDelivery": 300,
		"Webhook": 5, "Option": 4, "EmailCode": 5, "OAuthBinding": 5,
	}
	round2AllTableNames = []string{
		"User", "Channel", "Message", "MessageDelivery",
		"Webhook", "Option", "EmailCode", "OAuthBinding",
	}
)

type round2Fixture struct {
	ws   *round2Workspace
	path string
	dump *round2DBDump
}

func round2NewFixture(t *testing.T, large bool) *round2Fixture {
	t.Helper()
	ctx := context.Background()
	ws := round2NewWorkspace(t)
	path := filepath.Join(ws.Root, "source.db")
	if large {
		round2BuildLargeFixture(t, ctx, path)
	} else {
		round2BuildSmallFixture(t, ctx, path)
	}
	return &round2Fixture{ws: ws, path: path, dump: round2DumpSQLitePath(t, ctx, path)}
}

func round2RequireMode(t *testing.T, label, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("%s: stat %s: %v", label, path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s: mode=%04o want=%04o for %s", label, got, want, path)
	}
}

func round2RequireGzipMagic(t *testing.T, label, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: read %s: %v", label, path, err)
	}
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		t.Fatalf("%s: %s does not start with gzip magic (len=%d)", label, path, len(data))
	}
}

func round2DecompressGzip(t *testing.T, gzPath, plainPath string) int {
	t.Helper()
	file, err := os.Open(gzPath)
	if err != nil {
		t.Fatalf("open gzip backup: %v", err)
	}
	zr, err := gzip.NewReader(file)
	if err != nil {
		_ = file.Close()
		t.Fatalf("gzip reader: %v", err)
	}
	data, readErr := io.ReadAll(zr)
	closeErr := zr.Close()
	fileCloseErr := file.Close()
	if readErr != nil {
		t.Fatalf("decompress backup: %v", readErr)
	}
	if closeErr != nil {
		t.Fatalf("gzip close: %v", closeErr)
	}
	if fileCloseErr != nil {
		t.Fatalf("gzip file close: %v", fileCloseErr)
	}
	if err := os.WriteFile(plainPath, data, 0o600); err != nil {
		t.Fatalf("write plain backup: %v", err)
	}
	return len(data)
}

// round2ParseBackupStdout checks the credential-free backup output contract and
// returns the reported sha256.
func round2ParseBackupStdout(t *testing.T, res round2CLIResult) string {
	t.Helper()
	if res.Code != 0 {
		t.Fatalf("backup %v: exit=%d want=0 stderr=%s", res.Args, res.Code, res.Stderr)
	}
	if res.Stderr != "" {
		t.Fatalf("backup %v: stderr=%q want empty", res.Args, res.Stderr)
	}
	const prefix = "backup written\nsha256: "
	if !strings.HasPrefix(res.Stdout, prefix) || !strings.HasSuffix(res.Stdout, "\n") {
		t.Fatalf("backup stdout=%q want prefix %q and trailing newline", res.Stdout, prefix)
	}
	sum := strings.TrimSuffix(strings.TrimPrefix(res.Stdout, prefix), "\n")
	if len(sum) != sha256.Size*2 {
		t.Fatalf("backup stdout sha256 length=%d want=%d", len(sum), sha256.Size*2)
	}
	if _, err := hex.DecodeString(sum); err != nil {
		t.Fatalf("backup stdout sha256 is not hex: %v", err)
	}
	return sum
}

// round2MakeBackup runs np backup and validates the published file: gzip,
// 0600, no .partial residue, stdout sha256 matches the file, and the source
// digest is unchanged by the read-only export.
func round2MakeBackup(t *testing.T, ws *round2Workspace, sourceDB, outPath string) (sum string, size int64) {
	t.Helper()
	sourceBefore, _ := round2FileDigest(t, sourceDB)
	res := round2RunCLI(t, ws, nil, "backup", "--db", sourceDB, "--out", outPath)
	sum = round2ParseBackupStdout(t, res)
	digest, size := round2FileDigest(t, outPath)
	if digest != sum {
		t.Fatalf("backup stdout sha256=%s does not match file sha256=%s", sum, digest)
	}
	if size <= 0 {
		t.Fatalf("backup %s is empty", outPath)
	}
	round2RequireMode(t, "backup output", outPath, 0o600)
	round2RequireGzipMagic(t, "backup output", outPath)
	if round2Exists(outPath + ".partial") {
		t.Fatalf("backup left .partial file behind: %s", outPath+".partial")
	}
	sourceAfter, _ := round2FileDigest(t, sourceDB)
	if sourceAfter != sourceBefore {
		t.Fatalf("backup modified source database: before=%s after=%s", sourceBefore, sourceAfter)
	}
	return sum, size
}

func round2RequireCLI(t *testing.T, label string, res round2CLIResult, wantCode int, wantStdout string) {
	t.Helper()
	if res.Code != wantCode {
		t.Fatalf("%s: exit=%d want=%d stdout=%q stderr=%q", label, res.Code, wantCode, res.Stdout, res.Stderr)
	}
	if res.Stdout != wantStdout {
		t.Fatalf("%s: stdout=%q want=%q stderr=%q", label, res.Stdout, wantStdout, res.Stderr)
	}
}

// round2TestBackupAndRestoreFourGroups covers R-02: the same eight-table data
// set is restored from ordinary and gzip JSONL, each below and above the 4096
// byte default reader buffer, and compared table-by-table, row-by-row and
// value-by-value against the source.
func TestRound2BackupAndRestoreFourGroups(t *testing.T) {
	ctx := context.Background()
	for _, large := range []bool{false, true} {
		for _, compressed := range []bool{false, true} {
			sizeLabel := "small"
			if large {
				sizeLabel = "large"
			}
			formatLabel := "plain"
			if compressed {
				formatLabel = "gzip"
			}
			name := sizeLabel + "/" + formatLabel
			t.Run(name, func(t *testing.T) {
				fx := round2NewFixture(t, large)
				wantCounts := round2ExpectedSmallCounts
				if large {
					wantCounts = round2ExpectedLargeCounts
				}
				for _, table := range round2AllTableNames {
					if got := fx.dump.Counts[table]; got != wantCounts[table] {
						t.Fatalf("fixture %s count=%d want=%d", table, got, wantCounts[table])
					}
				}
				gzPath := filepath.Join(fx.ws.Root, sizeLabel+".json.gz")
				sum, gzSize := round2MakeBackup(t, fx.ws, fx.path, gzPath)

				plainPath := filepath.Join(fx.ws.Root, sizeLabel+".json")
				plainSize := round2DecompressGzip(t, gzPath, plainPath)
				if !large && plainSize >= 4096 {
					t.Fatalf("plain backup size=%d; small group should fit inside the 4096-byte reader buffer", plainSize)
				}
				if large && plainSize <= 4096 {
					t.Fatalf("plain backup size=%d; large group should exceed the 4096-byte reader buffer", plainSize)
				}
				if large && plainSize < 1_000_000 {
					t.Fatalf("large plain backup size=%d; expected roughly 1,050,442 bytes", plainSize)
				}
				restoreInput := plainPath
				if compressed {
					restoreInput = gzPath
				}
				targetPath := filepath.Join(fx.ws.Root, "restored.db")
				res := round2RunCLI(t, fx.ws, nil, "restore", "--in", restoreInput, "--db", targetPath)
				round2RequireCLI(t, "restore "+name, res, exitOK, "restore completed\n")
				if res.Stderr != "" {
					t.Fatalf("restore %s stderr=%q want empty", name, res.Stderr)
				}
				got := round2DumpSQLitePath(t, ctx, targetPath)
				round2AssertDumpsEqual(t, "restore "+name, fx.dump, got)
				if got.TotalRows != fx.dump.TotalRows {
					t.Fatalf("restored total rows=%d want=%d", got.TotalRows, fx.dump.TotalRows)
				}
				for _, pattern := range []string{".pre-restore-*", "*.partial"} {
					if leftovers := round2Glob(t, fx.ws.Root, pattern); len(leftovers) != 0 {
						t.Fatalf("successful restore left %s files behind: %v", pattern, leftovers)
					}
				}
				t.Logf("R-02 %s: gzipBytes=%d plainBytes=%d sha256=%s rows=%d tables=%v",
					name, gzSize, plainSize, sum, fx.dump.TotalRows, fx.dump.Counts)
			})
		}
	}
}

// round2InvalidBackupCases builds malformed variants of a valid v2 backup.
type round2InvalidBackupCase struct {
	name    string
	path    string
	marker  string
	hasMark bool
}

func round2WriteRaw(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func round2JoinLines(lines [][]byte) []byte {
	var buf bytes.Buffer
	for _, line := range lines {
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func round2MutateJSONLine(t *testing.T, line []byte, mutate func(map[string]any)) []byte {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(line, &obj); err != nil {
		t.Fatalf("decode JSON line: %v", err)
	}
	mutate(obj)
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("encode JSON line: %v", err)
	}
	return out
}

func round2BuildInvalidBackupCases(t *testing.T, ws *round2Workspace, gzPath, plainPath string) []round2InvalidBackupCase {
	t.Helper()
	rawLines, _ := round2SplitV2Lines(t, plainPath)
	if len(rawLines) < 10 {
		t.Fatalf("valid v2 backup has too few lines: %d", len(rawLines))
	}
	dir := filepath.Join(ws.Root, "invalid-cases")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create invalid case dir: %v", err)
	}
	marker := round2RandomMarker("BADBACKUP")
	write := func(name string, data []byte, withMarker bool) round2InvalidBackupCase {
		path := filepath.Join(dir, name+".jsonl")
		round2WriteRaw(t, path, data)
		return round2InvalidBackupCase{name: name, path: path, marker: marker, hasMark: withMarker}
	}
	gzBytes, err := os.ReadFile(gzPath)
	if err != nil {
		t.Fatalf("read gzip backup: %v", err)
	}
	cases := []round2InvalidBackupCase{
		write("empty", nil, false),
		write("whitespace", []byte("   \n\t\n\n"), false),
		write("short-garbage", []byte("{"+marker+"}\n"), true),
		write("truncated-header", rawLines[0][:len(rawLines[0])/2], false),
		write("missing-footer", round2JoinLines(rawLines[:len(rawLines)-1]), false),
		write("complete-record-boundary-cut", round2JoinLines(rawLines[:len(rawLines)-2]), false),
	}

	// Truncate the final row line in the middle of a value.
	var midRecord bytes.Buffer
	midRecord.Write(round2JoinLines(rawLines[:len(rawLines)-2]))
	lastRow := rawLines[len(rawLines)-2]
	midRecord.Write(lastRow[:len(lastRow)/2])
	midRecord.WriteByte('\n')
	cases = append(cases, write("mid-record-cut", midRecord.Bytes(), false))

	// Corrupt a row value while leaving the footer intact: checksum mismatch.
	var tampered []byte
	tamperedRow := false
	for _, line := range rawLines[:len(rawLines)-1] {
		if !tamperedRow && bytes.Contains(line, []byte(`"type":"row"`)) && bytes.Contains(line, []byte(`"root"`)) {
			line = bytes.Replace(line, []byte(`"root"`), []byte(`"rooT"`), 1)
			tamperedRow = true
		}
		tampered = append(tampered, line...)
		tampered = append(tampered, '\n')
	}
	if !tamperedRow {
		t.Fatal("could not find root row to tamper")
	}
	tampered = append(tampered, rawLines[len(rawLines)-1]...)
	tampered = append(tampered, '\n')
	cases = append(cases, write("row-value-tamper", tampered, false))

	// Corrupt the recorded footer checksum.
	footerLine := round2MutateJSONLine(t, rawLines[len(rawLines)-1], func(obj map[string]any) {
		sum, _ := obj["sha256"].(string)
		if len(sum) == 0 {
			t.Fatal("footer has no sha256")
		}
		last := byte('0')
		if sum[len(sum)-1] == '0' {
			last = '1'
		}
		obj["sha256"] = sum[:len(sum)-1] + string(last)
	})
	footerTampered := append(round2JoinLines(rawLines[:len(rawLines)-1]), footerLine...)
	footerTampered = append(footerTampered, '\n')
	cases = append(cases, write("footer-checksum-tamper", footerTampered, false))

	// Trailing content after a valid footer.
	trailing := append(round2JoinLines(rawLines), []byte(marker+"\n")...)
	cases = append(cases, write("trailing-content", trailing, true))

	// Unknown format version in an otherwise valid backup.
	unknownVersion := append([][]byte{}, rawLines...)
	unknownVersion[0] = round2MutateJSONLine(t, rawLines[0], func(obj map[string]any) {
		obj["version"] = 9
	})
	cases = append(cases, write("unknown-version", round2JoinLines(unknownVersion), false))

	// Duplicate JSON key in a row object (must be rejected, not silently merged).
	dupKey := append([][]byte{}, rawLines...)
	for i, line := range dupKey {
		if bytes.Contains(line, []byte(`"type":"row"`)) {
			dupKey[i] = bytes.Replace(line, []byte(`{"type":"row"`), []byte(`{"type":"row","type":"row"`), 1)
			break
		}
	}
	cases = append(cases, write("duplicate-json-key", round2JoinLines(dupKey), false))

	// Gzip container damage.
	cases = append(cases, write("gzip-truncated", gzBytes[:len(gzBytes)/2], false))
	corrupted := append([]byte{}, gzBytes...)
	mid := len(corrupted) / 2
	for i := 0; i < 8 && mid+i < len(corrupted); i++ {
		corrupted[mid+i] ^= 0xff
	}
	cases = append(cases, write("gzip-corrupted", corrupted, false))
	cases = append(cases, write("gzip-fake-header", []byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02, 0x03, 0x04}, false))
	return cases
}

// TestRound2CLIRestoreRejectsInvalidBackupsBeforeTarget verifies R-03.1/R-03.3:
// every malformed input fails with a credential-free diagnostic before a
// missing target is created or an existing target is modified, even with
// --reset.
func TestRound2CLIRestoreRejectsInvalidBackupsBeforeTarget(t *testing.T) {
	ctx := context.Background()
	fx := round2NewFixture(t, true)
	gzPath := filepath.Join(fx.ws.Root, "large.json.gz")
	round2MakeBackup(t, fx.ws, fx.path, gzPath)
	plainPath := filepath.Join(fx.ws.Root, "large.json")
	round2DecompressGzip(t, gzPath, plainPath)
	cases := round2BuildInvalidBackupCases(t, fx.ws, gzPath, plainPath)

	smallBase := filepath.Join(fx.ws.Root, "small-base.db")
	round2BuildSmallFixture(t, ctx, smallBase)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Missing target: must not be created.
			newTarget := filepath.Join(fx.ws.Root, "missing-"+tc.name+".db")
			res := round2RunCLI(t, fx.ws, nil, "restore", "--in", tc.path, "--db", newTarget)
			if res.Code != exitFailure {
				t.Fatalf("missing-target restore exit=%d want=%d stderr=%q", res.Code, exitFailure, res.Stderr)
			}
			if res.Stdout != "" {
				t.Fatalf("missing-target restore stdout=%q want empty", res.Stdout)
			}
			if !strings.HasPrefix(res.Stderr, "restore: invalid backup: ") {
				t.Fatalf("missing-target stderr=%q want prefix %q", res.Stderr, "restore: invalid backup: ")
			}
			if round2Exists(newTarget) {
				t.Fatalf("invalid backup created target %s", newTarget)
			}
			if tc.hasMark {
				round2AssertNoSecrets(t, "invalid backup missing-target", res.Stdout+res.Stderr, tc.marker)
			}

			// Existing non-empty target with --reset: must stay byte-identical,
			// with no snapshot or partial files.
			caseDir := filepath.Join(fx.ws.Root, "case-"+tc.name)
			if err := os.MkdirAll(caseDir, 0o700); err != nil {
				t.Fatalf("mkdir case dir: %v", err)
			}
			existingTarget := filepath.Join(caseDir, "target.db")
			round2CopyFile(t, smallBase, existingTarget)
			before, beforeSize := round2FileDigest(t, existingTarget)
			res = round2RunCLI(t, fx.ws, nil, "restore", "--in", tc.path, "--db", existingTarget, "--reset")
			if res.Code != exitFailure {
				t.Fatalf("existing-target --reset restore exit=%d want=%d stderr=%q", res.Code, exitFailure, res.Stderr)
			}
			if res.Stdout != "" {
				t.Fatalf("existing-target restore stdout=%q want empty", res.Stdout)
			}
			if !strings.HasPrefix(res.Stderr, "restore: invalid backup: ") {
				t.Fatalf("existing-target stderr=%q want prefix %q", res.Stderr, "restore: invalid backup: ")
			}
			after, afterSize := round2FileDigest(t, existingTarget)
			if after != before || afterSize != beforeSize {
				t.Fatalf("invalid backup modified existing target: before=%s/%d after=%s/%d", before, beforeSize, after, afterSize)
			}
			if got := round2ListDir(t, caseDir); len(got) != 1 || got[0] != "target.db" {
				t.Fatalf("invalid backup left extra files in target dir: %v", got)
			}
			if tc.hasMark {
				round2AssertNoSecrets(t, "invalid backup existing-target", res.Stdout+res.Stderr, tc.marker)
			}
		})
	}
}

// round2StreamReader is an io.ReadCloser with injectable read/close failures.
type round2StreamReader struct {
	reader   *bytes.Reader
	readErr  error
	closeErr error
	closed   int
}

func (r *round2StreamReader) Read(p []byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	return r.reader.Read(p)
}

func (r *round2StreamReader) Close() error {
	r.closed++
	return r.closeErr
}

func round2CountOpenFDs(t *testing.T) (int, bool) {
	t.Helper()
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		entries, err := os.ReadDir(dir)
		if err == nil {
			return len(entries), true
		}
	}
	return 0, false
}

// TestRound2BackupFileReaderErrorsAndResourceRelease covers R-02 stream close
// errors, gzip/plain classification errors, and that repeated validation never
// leaks file descriptors.
func TestRound2BackupFileReaderErrorsAndResourceRelease(t *testing.T) {
	fx := round2NewFixture(t, false)
	gzPath := filepath.Join(fx.ws.Root, "small.json.gz")
	round2MakeBackup(t, fx.ws, fx.path, gzPath)
	plainPath := filepath.Join(fx.ws.Root, "small.json")
	round2DecompressGzip(t, gzPath, plainPath)
	plainBytes, err := os.ReadFile(plainPath)
	if err != nil {
		t.Fatalf("read plain backup: %v", err)
	}
	gzBytes, err := os.ReadFile(gzPath)
	if err != nil {
		t.Fatalf("read gzip backup: %v", err)
	}
	fakeGzip := filepath.Join(fx.ws.Root, "fake.json.gz")
	round2WriteRaw(t, fakeGzip, []byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02})

	t.Run("parseBackupStream always closes and maps errors", func(t *testing.T) {
		valid := &round2StreamReader{reader: bytes.NewReader(plainBytes)}
		backup, err := parseBackupStream(valid)
		if err != nil || backup == nil || backup.Legacy {
			t.Fatalf("valid stream: backup=%v err=%v legacy=%v", backup, err, backup != nil && backup.Legacy)
		}
		if valid.closed != 1 {
			t.Fatalf("valid stream close calls=%d want=1", valid.closed)
		}

		closeErr := errors.New("synthetic close failure")
		withCloseErr := &round2StreamReader{reader: bytes.NewReader(plainBytes), closeErr: closeErr}
		backup, err = parseBackupStream(withCloseErr)
		if !errors.Is(err, errBackupClose) || backup != nil {
			t.Fatalf("close error: backup=%v err=%v want errBackupClose", backup, err)
		}
		if withCloseErr.closed != 1 {
			t.Fatalf("close-error stream close calls=%d want=1", withCloseErr.closed)
		}

		readErr := errors.New("synthetic read failure")
		withReadErr := &round2StreamReader{reader: bytes.NewReader(plainBytes), readErr: readErr, closeErr: closeErr}
		backup, err = parseBackupStream(withReadErr)
		if !errors.Is(err, errBackupFormat) || backup != nil {
			t.Fatalf("read error: backup=%v err=%v want errBackupFormat", backup, err)
		}
		if withReadErr.closed != 1 {
			t.Fatalf("read-error stream close calls=%d want=1", withReadErr.closed)
		}
	})

	t.Run("parseBackupFile classification", func(t *testing.T) {
		backup, err := parseBackupFile(plainPath)
		if err != nil || backup == nil || backup.Legacy {
			t.Fatalf("plain backup: backup=%v err=%v", backup, err)
		}
		backup, err = parseBackupFile(gzPath)
		if err != nil || backup == nil || backup.Legacy {
			t.Fatalf("gzip backup: backup=%v err=%v", backup, err)
		}
		if _, err := parseBackupFile(filepath.Join(fx.ws.Root, "does-not-exist.json")); !errors.Is(err, errBackupUnreadable) {
			t.Fatalf("missing file err=%v want errBackupUnreadable", err)
		}
		if _, err := parseBackupFile(fx.ws.Root); !errors.Is(err, errBackupUnreadable) {
			t.Fatalf("directory err=%v want errBackupUnreadable", err)
		}
		if _, err := parseBackupFile(fakeGzip); !errors.Is(err, errBackupGzipInvalid) {
			t.Fatalf("fake gzip err=%v want errBackupGzipInvalid", err)
		}
		truncatedGZ := filepath.Join(fx.ws.Root, "truncated.json.gz")
		round2WriteRaw(t, truncatedGZ, gzBytes[:len(gzBytes)/2])
		if _, err := parseBackupFile(truncatedGZ); !errors.Is(err, errBackupFormat) {
			t.Fatalf("truncated gzip err=%v want errBackupFormat", err)
		}
	})

	t.Run("repeated validation releases descriptors", func(t *testing.T) {
		if _, ok := round2CountOpenFDs(t); !ok {
			t.Skip("no /proc/self/fd or /dev/fd on this platform")
		}
		// Warm up any lazily opened runtime descriptors before measuring.
		for i := 0; i < 8; i++ {
			_, _ = parseBackupFile(plainPath)
			_, _ = parseBackupFile(gzPath)
		}
		before, _ := round2CountOpenFDs(t)
		corrupt := filepath.Join(fx.ws.Root, "corrupt-for-fd.json.gz")
		bad := append([]byte{}, gzBytes...)
		bad[len(bad)/2] ^= 0xff
		round2WriteRaw(t, corrupt, bad)
		for i := 0; i < 40; i++ {
			if _, err := parseBackupFile(plainPath); err != nil {
				t.Fatalf("iteration %d plain: %v", i, err)
			}
			if _, err := parseBackupFile(gzPath); err != nil {
				t.Fatalf("iteration %d gzip: %v", i, err)
			}
			if _, err := parseBackupFile(corrupt); err == nil {
				t.Fatalf("iteration %d corrupt unexpectedly parsed", i)
			}
			if _, err := parseBackupFile(filepath.Join(fx.ws.Root, "missing-"+strconv.Itoa(i)+".json")); err == nil {
				t.Fatalf("iteration %d missing unexpectedly parsed", i)
			}
			if _, err := parseBackupFile(fakeGzip); !errors.Is(err, errBackupGzipInvalid) {
				t.Fatalf("iteration %d fake gzip err=%v", i, err)
			}
		}
		after, _ := round2CountOpenFDs(t)
		if after > before+2 {
			t.Fatalf("file descriptors grew during repeated validation: before=%d after=%d", before, after)
		}
	})
}

func round2CaptureProcessOutput(t *testing.T, fn func() int) (code int, stdout, stderr string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	dir := t.TempDir()
	outPath := filepath.Join(dir, "stdout")
	errPath := filepath.Join(dir, "stderr")
	outFile, err := os.Create(outPath)
	if err != nil {
		t.Fatalf("create stdout capture: %v", err)
	}
	errFile, err := os.Create(errPath)
	if err != nil {
		_ = outFile.Close()
		t.Fatalf("create stderr capture: %v", err)
	}
	os.Stdout, os.Stderr = outFile, errFile
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	code = fn()
	os.Stdout, os.Stderr = oldOut, oldErr
	if err := outFile.Close(); err != nil {
		t.Fatalf("close stdout capture: %v", err)
	}
	if err := errFile.Close(); err != nil {
		t.Fatalf("close stderr capture: %v", err)
	}
	outBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read stdout capture: %v", err)
	}
	errBytes, err := os.ReadFile(errPath)
	if err != nil {
		t.Fatalf("read stderr capture: %v", err)
	}
	return code, string(outBytes), string(errBytes)
}

// TestRound2CLIBackupRefusalsAndVerification covers R-03.3 backup publishing:
// missing/empty/broken sources never create output, existing outputs are never
// overwritten, and a read-back verification failure never publishes.
func TestRound2CLIBackupRefusalsAndVerification(t *testing.T) {
	ctx := context.Background()
	fx := round2NewFixture(t, false)

	t.Run("missing sqlite source creates nothing", func(t *testing.T) {
		missingSource := filepath.Join(fx.ws.Root, "source-parent", "missing.db")
		outDir := filepath.Join(fx.ws.Root, "out-parent")
		outPath := filepath.Join(outDir, "missing.json.gz")
		res := round2RunCLI(t, fx.ws, nil, "backup", "--db", missingSource, "--out", outPath)
		round2RequireCLI(t, "backup missing source", res, exitConfig, "")
		if res.Stderr != "backup: source SQLite database file does not exist; refusing to create it\n" {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		for _, path := range []string{missingSource, filepath.Dir(missingSource), outDir, outPath, outPath + ".partial"} {
			if round2Exists(path) {
				t.Fatalf("missing-source backup created %s", path)
			}
		}
	})

	t.Run("existing output is never overwritten", func(t *testing.T) {
		outPath := filepath.Join(fx.ws.Root, "existing.json.gz")
		round2WriteRaw(t, outPath, []byte("KEEP-EXISTING-OUTPUT\n"))
		res := round2RunCLI(t, fx.ws, nil, "backup", "--db", fx.path, "--out", outPath)
		round2RequireCLI(t, "backup existing output", res, exitFailure, "")
		if res.Stderr != "backup: output already exists; refusing to overwrite\n" {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		data, err := os.ReadFile(outPath)
		if err != nil || string(data) != "KEEP-EXISTING-OUTPUT\n" {
			t.Fatalf("existing output changed: data=%q err=%v", data, err)
		}
		if round2Exists(outPath + ".partial") {
			t.Fatalf("existing-output refusal left a .partial file")
		}
	})

	t.Run("stale partial file is never overwritten", func(t *testing.T) {
		outPath := filepath.Join(fx.ws.Root, "stale.json.gz")
		partial := outPath + ".partial"
		round2WriteRaw(t, partial, []byte("STALE-PARTIAL\n"))
		res := round2RunCLI(t, fx.ws, nil, "backup", "--db", fx.path, "--out", outPath)
		round2RequireCLI(t, "backup stale partial", res, exitFailure, "")
		if res.Stderr != "backup: cannot create output file (unwritable directory or stale .partial file)\n" {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		data, err := os.ReadFile(partial)
		if err != nil || string(data) != "STALE-PARTIAL\n" {
			t.Fatalf("stale partial changed: data=%q err=%v", data, err)
		}
		if round2Exists(outPath) {
			t.Fatalf("stale-partial refusal published %s", outPath)
		}
	})

	t.Run("output path that is a directory is refused", func(t *testing.T) {
		outDir := filepath.Join(fx.ws.Root, "out-is-dir")
		if err := os.MkdirAll(outDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		res := round2RunCLI(t, fx.ws, nil, "backup", "--db", fx.path, "--out", outDir)
		round2RequireCLI(t, "backup output dir", res, exitFailure, "")
		if res.Stderr != "backup: output already exists; refusing to overwrite\n" {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		if round2Exists(outDir + ".partial") {
			t.Fatalf("output-dir refusal left .partial")
		}
	})

	t.Run("empty migrated source fails without output", func(t *testing.T) {
		emptyDB := filepath.Join(fx.ws.Root, "empty.db")
		handle := round2OpenWriteSQLite(t, ctx, emptyDB)
		if err := handle.Close(); err != nil {
			t.Fatalf("close empty db: %v", err)
		}
		before, _ := round2FileDigest(t, emptyDB)
		outPath := filepath.Join(fx.ws.Root, "empty.json.gz")
		res := round2RunCLI(t, fx.ws, nil, "backup", "--db", emptyDB, "--out", outPath)
		round2RequireCLI(t, "backup empty source", res, exitFailure, "")
		if !strings.HasPrefix(res.Stderr, "backup: ") {
			t.Fatalf("empty-source stderr=%q want backup: prefix", res.Stderr)
		}
		if round2Exists(outPath) || round2Exists(outPath+".partial") {
			t.Fatalf("empty-source backup left output or partial")
		}
		after, _ := round2FileDigest(t, emptyDB)
		if after != before {
			t.Fatalf("empty-source backup modified source: before=%s after=%s", before, after)
		}
	})

	t.Run("broken sqlite source is credential-safe", func(t *testing.T) {
		marker := round2RandomMarker("SRCMARK")
		source := filepath.Join(fx.ws.Root, marker+".db")
		round2WriteRaw(t, source, []byte("not a sqlite database "+marker+"\n"))
		before, _ := round2FileDigest(t, source)
		outPath := filepath.Join(fx.ws.Root, "broken.json.gz")
		res := round2RunCLI(t, fx.ws, nil, "backup", "--db", source, "--out", outPath)
		round2RequireCLI(t, "backup broken sqlite", res, exitFailure, "")
		if !strings.HasPrefix(res.Stderr, "backup: ") {
			t.Fatalf("broken-source stderr=%q want backup: prefix", res.Stderr)
		}
		round2AssertNoSecrets(t, "broken sqlite backup", res.Stdout+res.Stderr, marker)
		after, _ := round2FileDigest(t, source)
		if after != before {
			t.Fatalf("broken-source backup modified source")
		}
		if round2Exists(outPath) || round2Exists(outPath+".partial") {
			t.Fatalf("broken-source backup left output or partial")
		}
	})

	t.Run("source path that is a directory is refused", func(t *testing.T) {
		dirSource := filepath.Join(fx.ws.Root, "source-dir")
		if err := os.MkdirAll(dirSource, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		outPath := filepath.Join(fx.ws.Root, "dir-source.json.gz")
		res := round2RunCLI(t, fx.ws, nil, "backup", "--db", dirSource, "--out", outPath)
		round2RequireCLI(t, "backup directory source", res, exitConfig, "")
		if res.Stderr != "backup: source SQLite database path is not a regular file\n" {
			t.Fatalf("unexpected stderr: %q", res.Stderr)
		}
		if round2Exists(outPath) || round2Exists(outPath+".partial") {
			t.Fatalf("directory-source backup created output")
		}
	})

	t.Run("read-back verification failure never publishes", func(t *testing.T) {
		outPath := filepath.Join(fx.ws.Root, "verify-fail.json.gz")
		original := verifyBackupArchive
		verifyBackupArchive = func(path string) error {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("temporary backup missing during verification: %v", err)
			}
			return errBackupFormat
		}
		defer func() { verifyBackupArchive = original }()
		code, stdout, stderr := round2CaptureProcessOutput(t, func() int {
			return runBackup([]string{"--db", fx.path, "--out", outPath})
		})
		if code != exitFailure {
			t.Fatalf("verification-failure exit=%d want=%d stderr=%q", code, exitFailure, stderr)
		}
		if stdout != "" {
			t.Fatalf("verification-failure stdout=%q want empty", stdout)
		}
		if !strings.Contains(stderr, "backup: written backup failed verification: backup format, integrity, or checksum validation failed") {
			t.Fatalf("verification-failure stderr=%q", stderr)
		}
		if round2Exists(outPath) {
			t.Fatalf("verification-failure published output %s", outPath)
		}
		if round2Exists(outPath + ".partial") {
			t.Fatalf("verification-failure left .partial")
		}
	})
}
