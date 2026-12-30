package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// round2RequireNoSecrets is the fatal variant used by the dynamic-marker
// tests: it never includes captured output in a failure message, so a real
// leak can never be copied into test logs or CI reports.
func round2RequireNoSecrets(t *testing.T, label string, fields map[string]string, secrets ...string) {
	t.Helper()
	if hits := round2SensitiveHitCount(fields, secrets...); hits > 0 {
		t.Fatalf("%s: sensitive marker leak detected (form hits=%d; output withheld)", label, hits)
	}
}

func round2RegularFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk workspace files: %v", err)
	}
	return files
}

type round2LockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *round2LockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *round2LockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func round2FreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("release free port: %v", err)
	}
	return port
}

// round2Server runs the freshly built np binary as an API server and captures
// its stdout/stderr with thread-safe buffers.
type round2Server struct {
	cmd      *exec.Cmd
	port     int
	stdout   *round2LockedBuffer
	stderr   *round2LockedBuffer
	done     chan struct{}
	waitErr  error
	stopOnce sync.Once
	stopCode int
}

func round2StartServer(t *testing.T, ws *round2Workspace, env map[string]string) *round2Server {
	t.Helper()
	port := round2FreePort(t)
	childEnv := map[string]string{"PORT": fmt.Sprintf("%d", port)}
	for k, v := range env {
		childEnv[k] = v
	}
	s := &round2Server{
		port:   port,
		stdout: &round2LockedBuffer{},
		stderr: &round2LockedBuffer{},
		done:   make(chan struct{}),
	}
	cmd := exec.Command(round2BinaryPath)
	cmd.Dir = ws.Root
	cmd.Env = round2Environ(ws, childEnv)
	cmd.Stdout = s.stdout
	cmd.Stderr = s.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start np server: %v", err)
	}
	s.cmd = cmd
	go func() {
		s.waitErr = cmd.Wait()
		close(s.done)
	}()
	t.Cleanup(func() { s.stop(t) })
	return s
}

func (s *round2Server) waitHealthy(t *testing.T, timeout time.Duration) (int, []byte, string, bool) {
	t.Helper()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(timeout)
	for {
		select {
		case <-s.done:
			return 0, nil, "", false
		default:
		}
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/health", s.port))
		if err == nil {
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if readErr == nil {
				return resp.StatusCode, data, resp.Header.Get("X-NectarPush-Database-Engine"), true
			}
		}
		if time.Now().After(deadline) {
			return 0, nil, "", false
		}
		select {
		case <-s.done:
			return 0, nil, "", false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *round2Server) stop(t *testing.T) (int, string, string) {
	t.Helper()
	s.stopOnce.Do(func() {
		select {
		case <-s.done:
		default:
			_ = s.cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-s.done:
			case <-time.After(10 * time.Second):
				_ = s.cmd.Process.Kill()
				<-s.done
			}
		}
		if s.waitErr == nil {
			s.stopCode = 0
			return
		}
		var exitErr *exec.ExitError
		if errors.As(s.waitErr, &exitErr) {
			s.stopCode = exitErr.ExitCode()
		} else {
			s.stopCode = -1
		}
	})
	return s.stopCode, s.stdout.String(), s.stderr.String()
}

type round2HealthEnvelope struct {
	Success bool `json:"success"`
	Data    struct {
		Status   string `json:"status"`
		Database string `json:"database"`
	} `json:"data"`
}

// TestRound2CLIDoesNotLeakDynamicCredentials drives real subprocesses with a
// freshly generated marker in every credential position (positional arguments,
// --db, --from, --to, file URLs, backup payloads, paths and flags) and scans
// stdout, stderr and every file the run leaves behind for raw and encoded
// forms. Failure messages never echo captured output.
func TestRound2CLIDoesNotLeakDynamicCredentials(t *testing.T) {
	marker := round2RandomMarker("SYNTH_SECRET_CLI_")
	inputDir := t.TempDir()

	// A minimal corrupt backup whose payload embeds the marker: Parse errors
	// from untrusted backups must be collapsed to a fixed message.
	corruptBackup := filepath.Join(inputDir, "corrupt.jsonl")
	if err := os.WriteFile(corruptBackup, []byte("{\"type\":\"header\",\"secret\":\""+marker+"\"}\n"), 0o600); err != nil {
		t.Fatalf("write corrupt backup: %v", err)
	}
	missingSource := filepath.Join(inputDir, "missing-"+marker+".db")
	missingBackup := filepath.Join(inputDir, "missing-"+marker+".jsonl")

	cases := []struct {
		name     string
		env      map[string]string
		args     func(ws *round2Workspace) []string
		wantCode int
	}{
		{"migrate positional URL", nil, func(*round2Workspace) []string {
			return []string{"migrate", "--apply", "postgres://user:" + marker + "@127.0.0.1:1/app?sslmode=disable"}
		}, exitConfig},
		{"migrate positional URL with db flag", nil, func(*round2Workspace) []string {
			return []string{"migrate", "--check", "--db", "mysql://user:" + marker + "@127.0.0.1:1/app?tls=false", "postgres://user:" + marker + "@127.0.0.1:1/app"}
		}, exitConfig},
		{"migrate remote open failure", nil, func(*round2Workspace) []string {
			return []string{"migrate", "--apply", "--db", "postgres://user:" + marker + "@127.0.0.1:1/app?sslmode=disable"}
		}, exitFailure},
		{"migrate file URL bad escape", nil, func(*round2Workspace) []string {
			return []string{"migrate", "--check", "--db", "file:/tmp/" + marker + "%zz.db"}
		}, exitConfig},
		{"migrate unknown flag value", nil, func(*round2Workspace) []string {
			return []string{"migrate", "--unknown-flag=postgres://user:" + marker + "@127.0.0.1:1/app"}
		}, exitConfig},
		{"migrate missing flag value", nil, func(*round2Workspace) []string { return []string{"migrate", "--db"} }, exitConfig},
		{"backup bad db URL", nil, func(ws *round2Workspace) []string {
			return []string{"backup", "--db", "mysql://user:" + marker + "@%zz:3306/app", "--out", filepath.Join(ws.Root, "out-"+marker+".jsonl")}
		}, exitConfig},
		{"backup missing source path", nil, func(ws *round2Workspace) []string {
			return []string{"backup", "--db", missingSource, "--out", filepath.Join(ws.Root, "out-"+marker+".jsonl")}
		}, exitConfig},
		{"backup positional URL", nil, func(ws *round2Workspace) []string {
			return []string{"backup", "mysql://user:" + marker + "@127.0.0.1:1/app", "--out", filepath.Join(ws.Root, "out-"+marker+".jsonl")}
		}, exitConfig},
		{"restore missing input path", nil, func(ws *round2Workspace) []string {
			return []string{"restore", "--in", missingBackup, "--db", filepath.Join(ws.Root, "target-"+marker+".db")}
		}, exitFailure},
		{"restore corrupt payload", nil, func(ws *round2Workspace) []string {
			return []string{"restore", "--in", corruptBackup, "--db", filepath.Join(ws.Root, "target-"+marker+".db")}
		}, exitFailure},
		{"restore bad target URL", nil, func(*round2Workspace) []string {
			return []string{"restore", "--in", corruptBackup, "--db", "mysql://user:" + marker + "@%zz:3306/app"}
		}, exitConfig},
		{"restore positional URL", nil, func(*round2Workspace) []string {
			return []string{"restore", "--in", corruptBackup, "postgres://user:" + marker + "@127.0.0.1:1/app"}
		}, exitConfig},
		{"migrate-data missing source", nil, func(*round2Workspace) []string {
			return []string{"migrate-data", "--from", missingSource, "--to", "mysql://user:" + marker + "@127.0.0.1:1/app?tls=false"}
		}, exitConfig},
		{"migrate-data bad file URL", nil, func(*round2Workspace) []string {
			return []string{"migrate-data", "--from", "file:/tmp/" + marker + "%zz.db", "--to", "mysql://user:" + marker + "@127.0.0.1:1/app?tls=false"}
		}, exitConfig},
		{"migrate-data positional URL", nil, func(*round2Workspace) []string {
			return []string{"migrate-data", "mysql://user:" + marker + "@127.0.0.1:1/app", "--to", "postgres://user:" + marker + "@127.0.0.1:1/app"}
		}, exitConfig},
		{"migrate-data missing flags", nil, func(*round2Workspace) []string {
			return []string{"migrate-data", "--from", "mysql://user:" + marker + "@127.0.0.1:1/app"}
		}, exitConfig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runWS := round2NewWorkspace(t)
			outPath := filepath.Join(runWS.Root, "out-"+marker+".jsonl")
			targetPath := filepath.Join(runWS.Root, "target-"+marker+".db")
			res := round2RunCLI(t, runWS, tc.env, tc.args(runWS)...)
			round2RequireNoSecrets(t, tc.name, map[string]string{"stdout": res.Stdout, "stderr": res.Stderr}, marker)
			if res.Code != tc.wantCode {
				t.Fatalf("%s: exit=%d want=%d (output withheld)", tc.name, res.Code, tc.wantCode)
			}
			combined := res.Stdout + res.Stderr
			if strings.Contains(combined, "://") {
				t.Fatalf("%s: connection URL scheme leaked (details withheld)", tc.name)
			}
			if round2Exists(outPath) {
				t.Fatalf("%s: failed backup created output file", tc.name)
			}
			if round2Exists(targetPath) {
				t.Fatalf("%s: failed restore created target file", tc.name)
			}
			if files := round2RegularFiles(t, runWS.Root); len(files) != 0 {
				t.Fatalf("%s: unexpected files created: %v", tc.name, files)
			}
			if leaked := round2ScanFilesForSecrets(t, runWS.Root, marker); len(leaked) > 0 {
				t.Fatalf("%s: sensitive marker found in files: %v", tc.name, leaked)
			}
		})
	}

	// A successful backup whose output path itself contains the marker must not
	// echo that path or marker on stdout/stderr. Put the DB inside a fresh
	// workspace under a marker-bearing filename to also prove source path
	// redaction on success.
	t.Run("successful backup does not echo marker path", func(t *testing.T) {
		runWS := round2NewWorkspace(t)
		sourceDB := filepath.Join(runWS.Root, "source-"+marker+".db")
		round2BuildSmallFixture(t, context.Background(), sourceDB)
		out := filepath.Join(runWS.Root, "out-"+marker+".jsonl")
		res := round2RunCLI(t, runWS, nil, "backup", "--db", sourceDB, "--out", out)
		round2RequireNoSecrets(t, "successful backup", map[string]string{"stdout": res.Stdout, "stderr": res.Stderr}, marker)
		if res.Code != 0 {
			t.Fatalf("backup with marker path failed: exit=%d (output withheld)", res.Code)
		}
		if !strings.Contains(res.Stdout, "sha256:") {
			t.Fatalf("backup missing sha256 output: %s", res.Stdout)
		}
		if !round2Exists(out) {
			t.Fatal("backup did not create output file")
		}
		// The output file contains application data only, never the path or URL.
		if leaked := round2ScanFilesForSecrets(t, runWS.Root, marker); len(leaked) > 0 {
			t.Fatalf("sensitive path marker found in files: %v", leaked)
		}
	})

	// Same-database refusal for a marker-bearing SQLite path must not echo it.
	t.Run("migrate-data same source does not echo marker path", func(t *testing.T) {
		runWS := round2NewWorkspace(t)
		sourceDB := filepath.Join(runWS.Root, "same-"+marker+".db")
		round2BuildSmallFixture(t, context.Background(), sourceDB)
		res := round2RunCLI(t, runWS, nil, "migrate-data", "--from", sourceDB, "--to", sourceDB)
		round2RequireNoSecrets(t, "same source", map[string]string{"stdout": res.Stdout, "stderr": res.Stderr}, marker)
		if res.Code != exitConfig {
			t.Fatalf("same source exit=%d want=%d (output withheld)", res.Code, exitConfig)
		}
		if !strings.Contains(res.Stderr, "same database") {
			t.Fatalf("same source message lacks safe category (details withheld): %s", res.Stderr)
		}
		if leaked := round2ScanFilesForSecrets(t, runWS.Root, marker); len(leaked) > 0 {
			t.Fatalf("sensitive marker found in files: %v", leaked)
		}
	})
}

// TestRound2ServerRejectsBadDatabaseConfiguration ensures main() rejects
// malformed or unsupported database configuration before any local SQLite
// fallback, reports only a safe category, and leaves no files behind.
func TestRound2ServerRejectsBadDatabaseConfiguration(t *testing.T) {
	marker := round2RandomMarker("SYNTH_SECRET_MAIN_")
	remoteDB := "synth_" + marker
	cases := []struct {
		name          string
		url           string
		wantCode      int
		wantSubstring string
		forbidSQLite  bool
	}{
		{"postgres key-value style", "host=127.0.0.1 port=5432 user=" + marker + " password=" + marker + " dbname=" + remoteDB, exitConfig, "database configuration rejected", true},
		{"postgres key-value leading spaces", "   host=127.0.0.1 user=" + marker + " dbname=" + remoteDB, exitConfig, "database configuration rejected", true},
		{"postgres empty host", "postgres://user:" + marker + "@" + "/" + remoteDB, exitConfig, "database configuration rejected", true},
		{"postgresql empty host", "postgresql://user:" + marker + "@/" + remoteDB + "?sslmode=require", exitConfig, "database configuration rejected", true},
		{"postgres bad escape", "postgres://user:" + marker + "@%zz:5432/" + remoteDB, exitConfig, "database configuration rejected", true},
		{"mysql bad escape", "mysql://user:" + marker + "@%zz:3306/" + remoteDB, exitConfig, "database configuration rejected", true},
		{"file URL bad escape", "file:/tmp/" + marker + "%zz.db", exitConfig, "database configuration rejected", true},
		{"mysql unsupported scheme", "mysqlx://user:" + marker + "@127.0.0.1/" + remoteDB, exitConfig, "database configuration rejected", true},
		{"redis unknown scheme", "redis://user:" + marker + "@127.0.0.1:6379/" + remoteDB, exitConfig, "database configuration rejected", true},
		{"whitespace only", " \t \n ", exitConfig, "database configuration rejected", true},
		{"unwritable sqlite parent", filepath.Join("/nonexistent-"+marker, "data.db"), exitFailure, "local SQLite data directory is not writable", false},
		{"postgres unreachable", "postgres://user:" + marker + "@127.0.0.1:1/" + remoteDB + "?sslmode=disable", exitFailure, "postgres", false},
		{"mysql unreachable", "mysql://user:" + marker + "@127.0.0.1:1/" + remoteDB + "?tls=false", exitFailure, "mysql", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := round2NewWorkspace(t)
			res := round2RunCLI(t, ws, map[string]string{"DATABASE_URL": tc.url})
			round2RequireNoSecrets(t, tc.name, map[string]string{"stdout": res.Stdout, "stderr": res.Stderr}, marker)
			if res.Code != tc.wantCode {
				t.Fatalf("%s: exit=%d want=%d (output withheld)", tc.name, res.Code, tc.wantCode)
			}
			combined := res.Stdout + res.Stderr
			if strings.Contains(combined, "://") {
				t.Fatalf("%s: raw URL leaked", tc.name)
			}
			if !strings.Contains(res.Stderr, tc.wantSubstring) {
				t.Fatalf("%s: missing expected safe diagnostic %q (details withheld)", tc.name, tc.wantSubstring)
			}
			if tc.forbidSQLite && strings.Contains(combined, "local SQLite") {
				t.Fatalf("%s: configuration error misreported as local SQLite error", tc.name)
			}
			if files := round2RegularFiles(t, ws.Root); len(files) != 0 {
				t.Fatalf("%s: unexpected files created (including possible local SQLite fallback): %v", tc.name, files)
			}
			if leaked := round2ScanFilesForSecrets(t, ws.Root, marker); len(leaked) > 0 {
				t.Fatalf("%s: sensitive marker found in files: %v", tc.name, leaked)
			}
		})
	}
}

// TestRound2ServerNoDatabaseModeIsExplicitlyDegraded verifies the documented
// no-database mode: unset or explicitly empty DATABASE_URL keeps the server
// available but reports database=degraded and never creates a local SQLite
// file. This is explicitly NOT a database success state.
func TestRound2ServerNoDatabaseModeIsExplicitlyDegraded(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"unset", nil},
		{"explicit empty", map[string]string{"DATABASE_URL": ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := round2NewWorkspace(t)
			s := round2StartServer(t, ws, tc.env)
			status, body, engine, ok := s.waitHealthy(t, 20*time.Second)
			if !ok {
				code, _, _ := s.stop(t)
				t.Fatalf("%s: server did not become healthy (exit=%d)", tc.name, code)
			}
			if status != http.StatusOK {
				t.Fatalf("%s: health status=%d want=200", tc.name, status)
			}
			var health round2HealthEnvelope
			if err := json.Unmarshal(body, &health); err != nil {
				t.Fatalf("%s: decode health: %v", tc.name, err)
			}
			if !health.Success || health.Data.Database != "degraded" {
				t.Fatalf("%s: health=%+v want database=degraded", tc.name, health)
			}
			if engine != "none" {
				t.Fatalf("%s: engine header=%q want none", tc.name, engine)
			}
			if files := round2RegularFiles(t, ws.Root); len(files) != 0 {
				t.Fatalf("%s: no-database mode created files: %v", tc.name, files)
			}
			code, stdout, stderr := s.stop(t)
			if code != 0 {
				t.Fatalf("%s: graceful shutdown exit=%d", tc.name, code)
			}
			combined := stdout + stderr
			if !strings.Contains(combined, "without a database") || !strings.Contains(combined, "degraded") {
				t.Fatalf("%s: startup log does not clearly declare degraded no-database mode", tc.name)
			}
		})
	}
}

// TestRound2ServerSeedDoesNotLogInitialPassword verifies through the real
// server process that the seeded root account still requires a password change
// and that startup logs never contain the documented initial password.
func TestRound2ServerSeedDoesNotLogInitialPassword(t *testing.T) {
	ws := round2NewWorkspace(t)
	dbPath := filepath.Join(ws.Root, "data", "np.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir data dir: %v", err)
	}
	sessionSecret := round2RandomMarker("SYNTH_SESSION_")
	s := round2StartServer(t, ws, map[string]string{
		"DATABASE_URL":   dbPath,
		"SESSION_SECRET": sessionSecret,
	})
	status, body, engine, ok := s.waitHealthy(t, 30*time.Second)
	if !ok {
		code, _, _ := s.stop(t)
		t.Fatalf("server did not become healthy (exit=%d)", code)
	}
	if status != http.StatusOK || engine != "sqlite" {
		t.Fatalf("health status=%d engine=%q want 200/sqlite", status, engine)
	}
	var health round2HealthEnvelope
	if err := json.Unmarshal(body, &health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if health.Data.Database != "ok" {
		t.Fatalf("health database=%q want ok", health.Data.Database)
	}

	// Inspect the seeded root row directly: bcrypt hash, mustChangePassword=1.
	handle, opened, err := db.OpenSourceReadOnly(dbPath)
	if err != nil {
		t.Fatalf("open seeded database read-only: %v", err)
	}
	var username, passwordHash string
	var mustChange int
	if err := handle.QueryRow(`SELECT username, passwordHash, mustChangePassword FROM "User" WHERE username = 'root'`).Scan(&username, &passwordHash, &mustChange); err != nil {
		_ = handle.Close()
		t.Fatalf("query seeded root: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("close seeded database handle: %v", err)
	}
	if opened != db.EngineSQLite {
		t.Fatalf("seeded database engine=%q want sqlite", opened)
	}
	if username != "root" || mustChange != 1 {
		t.Fatalf("seeded root username=%q mustChangePassword=%d", username, mustChange)
	}
	// Stored format is "<salt_hex>.<hash_hex>" (scrypt N=16384 r=8 p=1,
	// 16-byte salt, 64-byte key); it must never be the plaintext password.
	saltHex, hashHex, hasDot := strings.Cut(passwordHash, ".")
	if !hasDot || len(saltHex) != 32 || len(hashHex) != 128 {
		t.Fatalf("seeded root password is not in <salt_hex>.<hash_hex> scrypt format (len=%d)", len(passwordHash))
	}
	if _, err := hex.DecodeString(saltHex); err != nil {
		t.Fatalf("seeded root password salt is not hex: %v", err)
	}
	if _, err := hex.DecodeString(hashHex); err != nil {
		t.Fatalf("seeded root password hash is not hex: %v", err)
	}
	if strings.Contains(passwordHash, "123456") {
		t.Fatal("seeded root password contains the plaintext initial password")
	}

	// The documented initial password still works for first login, and the
	// response requires a password change.
	loginURL := fmt.Sprintf("http://127.0.0.1:%d/api/auth/login", s.port)
	loginReq := []byte(`{"username":"root","password":"123456"}`)
	resp, err := http.Post(loginURL, "application/json", bytes.NewReader(loginReq))
	if err != nil {
		t.Fatalf("login request failed: %v", err)
	}
	loginBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read login response: %v", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status=%d want=200", resp.StatusCode)
	}
	var login struct {
		Success bool `json:"success"`
		Data    struct {
			MustChangePassword bool `json:"must_change_password"`
		} `json:"data"`
	}
	if err := json.Unmarshal(loginBody, &login); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	if !login.Success || !login.Data.MustChangePassword {
		t.Fatalf("login success=%v must_change_password=%v want true/true", login.Success, login.Data.MustChangePassword)
	}

	code, stdout, stderr := s.stop(t)
	if code != 0 {
		t.Fatalf("graceful shutdown exit=%d", code)
	}
	for _, text := range []string{stdout, stderr} {
		if strings.Contains(text, "123456") {
			t.Fatalf("startup output contains the initial password (output withheld)")
		}
		if strings.Contains(text, sessionSecret) {
			t.Fatalf("startup output contains SESSION_SECRET (output withheld)")
		}
	}
	combined := stdout + stderr
	if !strings.Contains(combined, "database ready") {
		t.Fatalf("startup log missing database ready line: %s", combined)
	}
	if !strings.Contains(combined, "首次启动") {
		t.Fatalf("startup log missing seed notice")
	}
	// The raw initial password must not appear in any log file either. The
	// database file itself contains only the bcrypt hash.
	for _, rel := range round2RegularFiles(t, ws.Root) {
		if strings.HasSuffix(rel, ".db") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(ws.Root, rel))
		if err != nil {
			t.Fatalf("read workspace file for password scan: %v", err)
		}
		if bytes.Contains(data, []byte("123456")) {
			t.Fatalf("workspace file %s contains the initial password", rel)
		}
	}
	if leaked := round2ScanFilesForSecrets(t, ws.Root, sessionSecret); len(leaked) > 0 {
		t.Fatalf("session secret found in files: %v", leaked)
	}
}

// TestRound2OperationalCommandsRejectEmptyAndPGKeyValue ensures every DB
// subcommand refuses unset/empty/whitespace DATABASE_URL (no default SQLite
// fallback) and PostgreSQL keyword/value configuration, while an explicit
// --db remains authoritative.
func TestRound2OperationalCommandsRejectEmptyAndPGKeyValue(t *testing.T) {
	marker := round2RandomMarker("SYNTH_SECRET_OPS_")
	inputDir := t.TempDir()
	fixturePath := filepath.Join(inputDir, "fixture.db")
	round2BuildSmallFixture(t, context.Background(), fixturePath)
	backupPath := filepath.Join(inputDir, "valid.jsonl")
	round2BackupCLI(t, round2NewWorkspace(t), fixturePath, backupPath)

	pgKeyValue := "host=127.0.0.1 port=5432 user=" + marker + " password=" + marker + " dbname=synth_" + marker
	envCases := []struct {
		name string
		env  map[string]string
	}{
		{"unset", nil},
		{"explicit empty", map[string]string{"DATABASE_URL": ""}},
		{"whitespace", map[string]string{"DATABASE_URL": "  \t  "}},
		{"postgres key-value", map[string]string{"DATABASE_URL": pgKeyValue}},
	}
	for _, ec := range envCases {
		for _, cmdName := range []string{"migrate-check", "migrate-apply", "backup", "restore"} {
			t.Run(ec.name+"/"+cmdName, func(t *testing.T) {
				ws := round2NewWorkspace(t)
				outPath := filepath.Join(ws.Root, "out.jsonl")
				targetPath := filepath.Join(ws.Root, "target.db")
				var args []string
				switch cmdName {
				case "migrate-check":
					args = []string{"migrate", "--check"}
				case "migrate-apply":
					args = []string{"migrate", "--apply"}
				case "backup":
					args = []string{"backup", "--out", outPath}
				case "restore":
					args = []string{"restore", "--in", backupPath, "--db", ""}
				}
				if cmdName == "restore" {
					// Explicit empty --db must also be rejected and never fall
					// back to DATABASE_URL or a default path.
					wsRes := round2RunCLI(t, ws, map[string]string{"DATABASE_URL": fixturePath}, "restore", "--in", backupPath, "--db", "")
					round2RequireNoSecrets(t, ec.name+"/"+cmdName, map[string]string{"stdout": wsRes.Stdout, "stderr": wsRes.Stderr}, marker)
					if wsRes.Code != exitConfig {
						t.Fatalf("explicit empty --db exit=%d want=%d (output withheld)", wsRes.Code, exitConfig)
					}
					if files := round2RegularFiles(t, ws.Root); len(files) != 0 {
						t.Fatalf("unexpected files created: %v", files)
					}
					return
				}
				_ = targetPath
				res := round2RunCLI(t, ws, ec.env, args...)
				round2RequireNoSecrets(t, ec.name+"/"+cmdName, map[string]string{"stdout": res.Stdout, "stderr": res.Stderr}, marker, pgKeyValue)
				if res.Code != exitConfig {
					t.Fatalf("%s/%s exit=%d want=%d (output withheld)", ec.name, cmdName, res.Code, exitConfig)
				}
				if strings.Contains(res.Stdout+res.Stderr, "://") {
					t.Fatalf("%s/%s: URL scheme leaked", ec.name, cmdName)
				}
				if files := round2RegularFiles(t, ws.Root); len(files) != 0 {
					t.Fatalf("%s/%s: unexpected files created (possible default SQLite fallback): %v", ec.name, cmdName, files)
				}
			})
		}
	}

	// Explicit --db overrides a rejected DATABASE_URL, and only that explicit
	// SQLite path is created.
	t.Run("explicit db overrides rejected DATABASE_URL", func(t *testing.T) {
		ws := round2NewWorkspace(t)
		explicit := filepath.Join(ws.Root, "chosen.db")
		res := round2RunCLI(t, ws, map[string]string{"DATABASE_URL": pgKeyValue}, "migrate", "--apply", "--db", explicit)
		round2RequireNoSecrets(t, "explicit db", map[string]string{"stdout": res.Stdout, "stderr": res.Stderr}, marker)
		if res.Code != 0 {
			t.Fatalf("explicit --db migrate failed: exit=%d (output withheld)", res.Code)
		}
		if !round2Exists(explicit) {
			t.Fatal("explicit SQLite database was not created")
		}
		files := round2RegularFiles(t, ws.Root)
		for _, rel := range files {
			if rel != "chosen.db" && rel != "chosen.db.migrate.lock" {
				t.Fatalf("unexpected file created besides explicit --db path: %s", rel)
			}
		}
	})
}
