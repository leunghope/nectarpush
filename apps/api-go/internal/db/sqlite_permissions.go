package db

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CheckLocalSQLiteWritable rejects an unusable local data mount before the
// server opens the database or runs migrations. A non-root container must fail
// loudly on an old root-owned volume instead of letting the SQLite driver
// create an empty database somewhere else or serving errors later. Remote
// MySQL/PostgreSQL URLs are not checked here: they need no local SQLite write
// access and their connectivity is validated by the pool.
//
// The check is deliberately side-effect free for existing data: it opens an
// existing database file read-write (without writing) and creates/removes a
// private probe file in its parent directory. It never recursively chmods or
// recreates a database.
func CheckLocalSQLiteWritable(databaseURL string) error {
	engine, path, err := ParseDatabaseURL(databaseURL)
	if err != nil {
		return err
	}
	if engine != EngineSQLite {
		return nil
	}
	lowerURL := strings.ToLower(strings.TrimSpace(databaseURL))
	if path == ":memory:" || strings.HasPrefix(path, ":memory:") || strings.Contains(lowerURL, "mode=memory") {
		return nil
	}

	checkedPath := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		checkedPath = resolved
	}
	info, statErr := os.Stat(checkedPath)
	if statErr == nil {
		if info.IsDir() {
			return localSQLiteError(path, errors.New("database path is a directory"))
		}
		file, openErr := os.OpenFile(checkedPath, os.O_RDWR, 0)
		if openErr != nil {
			return localSQLiteError(path, openErr)
		}
		if closeErr := file.Close(); closeErr != nil {
			return localSQLiteError(path, closeErr)
		}
	} else if !os.IsNotExist(statErr) {
		return localSQLiteError(path, statErr)
	}

	directory := filepath.Dir(checkedPath)
	dirInfo, err := os.Stat(directory)
	if err != nil {
		return localSQLiteError(path, err)
	}
	if !dirInfo.IsDir() {
		return localSQLiteError(path, fmt.Errorf("parent path %q is not a directory", directory))
	}
	probe, err := os.CreateTemp(directory, ".nectarpush-write-check-*")
	if err != nil {
		return localSQLiteError(path, err)
	}
	probeName := probe.Name()
	if closeErr := probe.Close(); closeErr != nil {
		_ = os.Remove(probeName)
		return localSQLiteError(path, closeErr)
	}
	if removeErr := os.Remove(probeName); removeErr != nil {
		return localSQLiteError(path, removeErr)
	}
	return nil
}

func localSQLiteError(path string, cause error) error {
	return fmt.Errorf(
		"SQLite data path %q is not writable by uid=%d gid=%d: %w; "+
			"grant the runtime user write access to the database file and its parent directory "+
			"(see docs/DEPLOYMENT.md) or use a writable volume; refusing to start without modifying existing data",
		path, os.Geteuid(), os.Getegid(), cause,
	)
}
