package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckLocalSQLiteWritableAllowsNewFilePath(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "new.db")
	if err := CheckLocalSQLiteWritable("file:" + path); err != nil {
		t.Fatalf("writable directory rejected: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("preflight must not create the database file, stat err=%v", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("preflight left probe files: %v", entries)
	}
}

func TestCheckLocalSQLiteWritableAllowsExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.db")
	if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckLocalSQLiteWritable("file:" + path); err != nil {
		t.Fatalf("writable existing database rejected: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "keep" {
		t.Fatalf("preflight changed existing file: %q", raw)
	}
}

func TestCheckLocalSQLiteWritableAllowsInMemory(t *testing.T) {
	for _, url := range []string{"file::memory:", ":memory:", "file:/tmp/ignored.db?mode=memory"} {
		if err := CheckLocalSQLiteWritable(url); err != nil {
			t.Errorf("%q rejected: %v", url, err)
		}
	}
}

func TestCheckLocalSQLiteWritableSkipsRemoteEngines(t *testing.T) {
	for _, url := range []string{"mysql://user:pass@127.0.0.1:3306/nectarpush?tls=false", "postgres://user:pass@127.0.0.1:5432/nectarpush?sslmode=disable"} {
		if err := CheckLocalSQLiteWritable(url); err != nil {
			t.Errorf("remote engine %q rejected: %v", url, err)
		}
	}
}

func TestCheckLocalSQLiteWritableRejectsDirectoryAndNonDirectoryParent(t *testing.T) {
	directory := t.TempDir()
	if err := CheckLocalSQLiteWritable("file:" + directory); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("database directory not rejected clearly: %v", err)
	}
	parentFile := filepath.Join(directory, "parent")
	if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckLocalSQLiteWritable(parentFile + "/db.sqlite"); err == nil {
		t.Fatal("database under a regular file unexpectedly accepted")
	}
}

func TestCheckLocalSQLiteWritableRejectsUnwritableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory mode bits; container coverage runs as the runtime user")
	}
	directory := t.TempDir()
	path := filepath.Join(directory, "locked.db")
	if err := os.Chmod(directory, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(directory, 0o700) }()
	err := CheckLocalSQLiteWritable("file:" + path)
	if err == nil {
		t.Fatal("unwritable directory unexpectedly accepted")
	}
	if !strings.Contains(err.Error(), "not writable") || !strings.Contains(err.Error(), "uid=") || !strings.Contains(err.Error(), "refusing to start") {
		t.Fatalf("error is not actionable: %v", err)
	}
}

func TestCheckLocalSQLiteWritableRejectsReadOnlyExistingFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file mode bits; container coverage runs as the runtime user")
	}
	path := filepath.Join(t.TempDir(), "readonly.db")
	if err := os.WriteFile(path, []byte("keep"), 0o400); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(path, 0o600) }()
	if err := CheckLocalSQLiteWritable("file:" + path); err == nil {
		t.Fatal("read-only database file unexpectedly accepted")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "keep" {
		t.Fatalf("preflight changed read-only file: %q", raw)
	}
}
