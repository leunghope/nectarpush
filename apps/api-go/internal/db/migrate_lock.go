package db

import (
	"context"
	"database/sql"
	"fmt"
)

// lockSQLiteMigrationDatabase serializes migration runs against the same
// SQLite database across processes. SQLite's own locks protect individual
// statements, but the migrator's initial "is the ledger table present?" check
// and CREATE TABLE are separate operations: two fresh installs starting at
// once can both reach CREATE TABLE and one fails with SQLITE_BUSY. The lock
// is taken on a persistent zero-byte sidecar file (`<database>.migrate.lock`):
// locking the database file itself conflicts with SQLite's own record locks on
// macOS and makes the migrator fail its first query. Keeping the sidecar file
// in place also avoids the classic unlink-while-locked race. In-memory/temporary
// databases have no file and are not shared across processes, so they need no
// lock.
func lockSQLiteMigrationDatabase(ctx context.Context, handle *sql.DB) (func() error, error) {
	rows, err := handle.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return nil, fmt.Errorf("read SQLite database path before migration: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var path string
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return nil, fmt.Errorf("scan SQLite database path before migration: %w", err)
		}
		if name == "main" {
			path = file
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate SQLite database path before migration: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close SQLite database path query before migration: %w", err)
	}
	if path == "" {
		return func() error { return nil }, nil
	}

	lockPath := path + ".migrate.lock"
	lock, err := lockSQLiteDatabaseFile(ctx, lockPath)
	if err != nil {
		return nil, fmt.Errorf("acquire SQLite migration lock %s: %w", lockPath, err)
	}
	return lock.Unlock, nil
}
