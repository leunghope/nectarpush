package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/dbbackup"
	apihttp "github.com/leunghope/nectarpush/apps/api-go/internal/http"
)

func captureStderr(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	oldReader, oldWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = oldWriter
	code := fn()
	_ = oldWriter.Close()
	os.Stderr = old
	data, err := io.ReadAll(oldReader)
	_ = oldReader.Close()
	if err != nil {
		t.Fatal(err)
	}
	return code, string(data)
}

func writeBackupFixture(t *testing.T, compressed bool) (string, string) {
	t.Helper()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source, engine, err := db.OpenDatabaseWithEngine(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ApplyMigrations(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedRoot(context.Background(), source, apihttp.HashPassword); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := dbbackup.Export(context.Background(), source, engine, &buf); err != nil {
		t.Fatal(err)
	}
	_ = source.Close()
	name := "backup.jsonl"
	if compressed {
		name = "backup.jsonl.gz"
	}
	var out bytes.Buffer
	if compressed {
		out.Write(gzipBytes(t, buf.Bytes()))
	} else {
		out = buf
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return sourcePath, path
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := newGzipWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCommandDatabaseErrorsDoNotLeakSyntheticCredentials(t *testing.T) {
	const marker = "SYNTH_SECRET_DB_7f3a9c2e"
	source, backup := writeBackupFixture(t, false)
	dir := t.TempDir()
	out := filepath.Join(dir, "should-not-exist.jsonl.gz")
	badTarget := filepath.Join(dir, "must-not-exist.db")

	cases := []struct {
		name string
		run  func() int
	}{
		{"migrate", func() int {
			return runMigrate([]string{"--apply", "--db", "postgresql://user:" + marker + "@127.0.0.1:1/app?sslmode=disable"})
		}},
		{"backup", func() int {
			return runBackup([]string{"--db", "mysql://user:" + marker + "@127.0.0.1:1/app?tls=false", "--out", out})
		}},
		{"restore", func() int {
			return runRestore([]string{"--in", backup, "--db", "postgresql://user:" + marker + "@127.0.0.1:1/app?sslmode=disable"})
		}},
		{"migrate-data", func() int {
			return runMigrateData([]string{"--from", source, "--to", "mysql://user:" + marker + "@127.0.0.1:1/app?tls=false"})
		}},
		{"parse", func() int { return runBackup([]string{"--db", "mysql://user:" + marker + "@%zz/app", "--out", out}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr := captureStderr(t, tc.run)
			if code == 0 {
				t.Fatalf("expected failure, stderr=%q", stderr)
			}
			if strings.Contains(stderr, marker) || strings.Contains(stderr, "SYNTH_SECRET") {
				t.Fatalf("credential marker leaked: %q", stderr)
			}
			if !strings.Contains(stderr, "mysql") && !strings.Contains(stderr, "postgres") && !strings.Contains(stderr, "database") {
				t.Fatalf("error lacks safe database category: %q", stderr)
			}
			if strings.Contains(stderr, "://") {
				t.Fatalf("raw connection URL leaked: %q", stderr)
			}
		})
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("failed backup created output: %v", err)
	}

	// Invalid backup input must fail before opening or creating the target DB.
	badBackup := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(badBackup, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stderr := captureStderr(t, func() int { return runRestore([]string{"--in", badBackup, "--db", badTarget}) })
	if code == 0 || strings.Contains(stderr, "completed") {
		t.Fatalf("invalid backup accepted: code=%d stderr=%q", code, stderr)
	}
	if _, err := os.Stat(badTarget); !os.IsNotExist(err) {
		t.Fatalf("invalid backup created target database: %v", err)
	}

	// Same source/target identity must be refused before any reset/write.
	code, stderr = captureStderr(t, func() int {
		return runMigrateData([]string{"--from", source, "--to", filepath.Join(filepath.Dir(source), ".", filepath.Base(source))})
	})
	if code == 0 || !strings.Contains(stderr, "same database") {
		t.Fatalf("same database not refused: code=%d stderr=%q", code, stderr)
	}

	// Plain JSONL restore must succeed and be observable in the target DB.
	code, stderr = captureStderr(t, func() int { return runRestore([]string{"--in", backup, "--db", badTarget}) })
	if code != 0 {
		t.Fatalf("plain JSONL restore failed: code=%d stderr=%q", code, stderr)
	}
	handle, _, err := db.OpenDatabaseWithEngine(badTarget)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close restored database: %v", err)
		}
	}()
	var users int
	if err := handle.QueryRow("SELECT COUNT(*) FROM User").Scan(&users); err != nil || users == 0 {
		t.Fatalf("restored target users=%d err=%v", users, err)
	}
	fmt.Println("plain restore verified")
}
