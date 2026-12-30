//go:build !unix

package db

import "context"

type sqliteDatabaseLock struct{}

// SQLite deployments target Linux (containers) and macOS. On other platforms
// keep the historic single-process migration behavior instead of inventing a
// platform-specific lock in this change.
func lockSQLiteDatabaseFile(context.Context, string) (*sqliteDatabaseLock, error) {
	return &sqliteDatabaseLock{}, nil
}

func (*sqliteDatabaseLock) Unlock() error {
	return nil
}
