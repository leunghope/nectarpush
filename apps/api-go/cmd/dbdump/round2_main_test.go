package main

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

var (
	buildOnce sync.Once
	buildPath string
	buildErr  error
	buildDir  string
)

// TestMain builds the real dbdump binary once so tests can assert on actual
// stdout/stderr and exit codes rather than only calling run() in-process.
func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		_ = os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

func dbdumpBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "np-dbdump-test-*")
		if err != nil {
			buildErr = err
			return
		}
		buildDir = dir
		buildPath = filepath.Join(dir, "dbdump")
		cmd := exec.Command("go", "build", "-o", buildPath, ".")
		out, err := cmd.CombinedOutput()
		if err != nil {
			buildErr = &buildFailure{msg: string(out), err: err}
		}
	})
	if buildErr != nil {
		t.Fatalf("build dbdump: %v", buildErr)
	}
	return buildPath
}

type buildFailure struct {
	msg string
	err error
}

func (e *buildFailure) Error() string { return e.msg + ": " + e.err.Error() }

// dynamicMarker returns a fresh random token for every test run. Tests scan for
// this exact value in stdout/stderr; a hard-coded marker could pass by accident.
func dynamicMarker(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("random marker: %v", err)
	}
	return "SYNTH_SECRET_" + hex.EncodeToString(buf)
}

type procResult struct {
	code   int
	stdout string
	stderr string
}

func runDBDump(bin string, dir string, args ...string) procResult {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := procResult{stdout: stdout.String(), stderr: stderr.String()}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			res.code = ee.ExitCode()
		} else {
			res.code = -1
			res.stderr += "\n[exec error: " + err.Error() + "]"
		}
	}
	return res
}

func assertNoLeak(t *testing.T, label, marker string, outputs ...string) {
	t.Helper()
	for i, out := range outputs {
		if strings.Contains(out, marker) {
			t.Fatalf("%s: output[%d] leaked dynamic marker:\n%s", label, i, out)
		}
		if strings.Contains(out, "://") {
			t.Fatalf("%s: output[%d] leaked a URL:\n%s", label, i, out)
		}
	}
}

func makeFixtureDB(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "fixture.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer func() { _ = db.Close() }()
	stmts := []string{
		`CREATE TABLE Zeta (id INTEGER PRIMARY KEY, big INTEGER, real_val REAL, txt TEXT, blob_val BLOB, nullable TEXT)`,
		`CREATE TABLE Alpha (code TEXT PRIMARY KEY, note TEXT)`,
		`INSERT INTO Zeta (id, big, real_val, txt, blob_val, nullable) VALUES (1, 9007199254740993, 1.5, '中文😀 <tag> & "quote"', X'00FF10', NULL)`,
		`INSERT INTO Alpha (code, note) VALUES ('a', 'first')`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("fixture exec: %v", err)
		}
	}
	return path
}

func TestSuccessOutputIsPreserved(t *testing.T) {
	dir := t.TempDir()
	dbPath := makeFixtureDB(t, dir)
	bin := dbdumpBinary(t)

	res := runDBDump(bin, dir, "--db", dbPath)
	if res.code != 0 {
		t.Fatalf("exit=%d stderr=%q", res.code, res.stderr)
	}
	if res.stderr != "" {
		t.Fatalf("expected empty stderr, got %q", res.stderr)
	}

	// Verify deterministic ordering and exact type preservation without relying
	// on map iteration order in the test itself.
	if !strings.HasPrefix(res.stdout, `{"tables":{"Alpha":[`) {
		t.Fatalf("unexpected table ordering/prefix: %s", res.stdout)
	}
	if strings.Index(res.stdout, `"Alpha"`) > strings.Index(res.stdout, `"Zeta"`) {
		t.Fatalf("tables not sorted: %s", res.stdout)
	}
	for _, want := range []string{
		`"id":1`,
		`"big":9007199254740993`,
		`"real_val":1.5`,
		`"txt":"中文😀 <tag> & \"quote\""`,
		`"blob_val":{"$blob":"AP8Q"}`,
		`"nullable":null`,
		`"code":"a"`,
	} {
		if !strings.Contains(res.stdout, want) {
			t.Fatalf("stdout missing %s:\n%s", want, res.stdout)
		}
	}
	// Must be exactly one JSON document ending in a newline.
	var decoded map[string]any
	if err := json.Unmarshal([]byte(res.stdout), &decoded); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\n%s", err, res.stdout)
	}
}

func TestExcludeTableStillWorks(t *testing.T) {
	dir := t.TempDir()
	dbPath := makeFixtureDB(t, dir)
	bin := dbdumpBinary(t)
	res := runDBDump(bin, dir, "--db", dbPath, "--exclude-table", "Zeta")
	if res.code != 0 {
		t.Fatalf("exit=%d stderr=%q", res.code, res.stderr)
	}
	if strings.Contains(res.stdout, `"Zeta"`) || !strings.Contains(res.stdout, `"Alpha"`) {
		t.Fatalf("exclude-table failed: %s", res.stdout)
	}
}

// TestRemoteURLAndCredentialsNeverLeak covers the R-01.1 dbdump case with a
// dynamic marker in every shape a caller might mistakenly pass as --db.
func TestRemoteURLAndCredentialsNeverLeak(t *testing.T) {
	bin := dbdumpBinary(t)
	marker := dynamicMarker(t)

	cases := []struct {
		name string
		db   string
		args []string
	}{
		{name: "mysql-url", db: "mysql://user:" + marker + "@db.example:3306/app?tls=false"},
		{name: "postgres-url", db: "postgresql://user:" + marker + "@db.example:5432/app?sslmode=disable"},
		{name: "postgres-short-url", db: "postgres://user:" + marker + "@db.example/app"},
		{name: "pg-key-value", db: "host=db.example port=5432 user=app password=" + marker + " dbname=app"},
		{name: "missing-file-with-marker", db: filepath.Join(t.TempDir(), marker+".db")},
		{name: "file-uri-with-marker", db: "file:" + marker + ".db?mode=ro"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--db", tc.db}, tc.args...)
			res := runDBDump(bin, t.TempDir(), args...)
			if res.code != 2 {
				t.Fatalf("exit=%d, want 2 (stderr=%q)", res.code, res.stderr)
			}
			if res.stdout != "" {
				t.Fatalf("stdout should be empty on error, got %q", res.stdout)
			}
			assertNoLeak(t, tc.name, marker, res.stdout, res.stderr)
			if res.stderr == "" || !strings.Contains(res.stderr, "dbdump:") {
				t.Fatalf("expected credential-safe dbdump diagnostic, got %q", res.stderr)
			}
		})
	}
}

// TestPositionalArgumentNeverLeaks ensures positional args containing a URL or
// marker are rejected without being echoed.
func TestPositionalArgumentNeverLeaks(t *testing.T) {
	dir := t.TempDir()
	dbPath := makeFixtureDB(t, dir)
	bin := dbdumpBinary(t)
	marker := dynamicMarker(t)
	urlArg := "mysql://user:" + marker + "@db.example:3306/app"
	res := runDBDump(bin, dir, "--db", dbPath, urlArg)
	if res.code != 2 {
		t.Fatalf("exit=%d want 2 (stderr=%q)", res.code, res.stderr)
	}
	if res.stdout != "" {
		t.Fatalf("stdout should be empty on error: %q", res.stdout)
	}
	assertNoLeak(t, "positional-arg", marker, res.stdout, res.stderr)
}

// TestCorruptDatabaseDoesNotLeakPathOrContent uses a file whose bytes contain
// the marker; driver errors must not be echoed back.
func TestCorruptDatabaseDoesNotLeakPathOrContent(t *testing.T) {
	dir := t.TempDir()
	marker := dynamicMarker(t)
	corrupt := filepath.Join(dir, marker+"-corrupt.db")
	if err := os.WriteFile(corrupt, []byte("not a sqlite database "+marker), 0o600); err != nil {
		t.Fatalf("write corrupt db: %v", err)
	}
	bin := dbdumpBinary(t)
	res := runDBDump(bin, dir, "--db", corrupt)
	if res.code != 2 {
		t.Fatalf("exit=%d want 2 (stderr=%q)", res.code, res.stderr)
	}
	if res.stdout != "" {
		t.Fatalf("stdout should be empty on error: %q", res.stdout)
	}
	assertNoLeak(t, "corrupt-db", marker, res.stdout, res.stderr)

	// A read-only open must not create sidecar files next to the input.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("unexpected files created next to corrupt db: %v", names)
	}
}

func TestBadFlagsAndDirectoryNeverLeak(t *testing.T) {
	bin := dbdumpBinary(t)
	marker := dynamicMarker(t)
	dir := t.TempDir()
	dirWithMarker := filepath.Join(dir, marker+"-dir")
	if err := os.Mkdir(dirWithMarker, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cases := []struct {
		name string
		args []string
	}{
		{name: "directory", args: []string{"--db", dirWithMarker}},
		{name: "missing-flag-value", args: []string{"--db"}},
		{name: "unknown-flag", args: []string{"--" + marker}},
		{name: "bad-bool-like", args: []string{"--db=" + marker, "--" + marker + "=x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runDBDump(bin, dir, tc.args...)
			if res.code != 2 {
				t.Fatalf("exit=%d want 2 (stderr=%q)", res.code, res.stderr)
			}
			if res.stdout != "" {
				t.Fatalf("stdout should be empty on error: %q", res.stdout)
			}
			assertNoLeak(t, tc.name, marker, res.stdout, res.stderr)
		})
	}

	// Missing --db is a usage error, never a dump.
	res := runDBDump(bin, dir)
	if res.code != 2 || res.stdout != "" || !strings.Contains(res.stderr, "--db is required") {
		t.Fatalf("missing --db: code=%d stdout=%q stderr=%q", res.code, res.stdout, res.stderr)
	}

	// The rejected URLs/positional args must not have created any file in the
	// working directory.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(dirWithMarker) {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("rejected invocations created files: %v", names)
	}
}
