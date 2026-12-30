//go:build unix

package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

type sqliteDatabaseLock struct {
	file *os.File
}

// lockSQLiteDatabaseFile takes an advisory flock on the migrator's sidecar lock
// file. Waiting is polled so a canceled context can abort a queued migration
// run.
func lockSQLiteDatabaseFile(ctx context.Context, path string) (*sqliteDatabaseLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &sqliteDatabaseLock{file: file}, nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.EWOULDBLOCK) {
			select {
			case <-ctx.Done():
				_ = file.Close()
				return nil, ctx.Err()
			case <-time.After(25 * time.Millisecond):
				continue
			}
		}
		_ = file.Close()
		return nil, fmt.Errorf("flock: %w", err)
	}
}

func (l *sqliteDatabaseLock) Unlock() error {
	if l == nil || l.file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	l.file = nil
	if unlockErr != nil {
		return fmt.Errorf("flock unlock: %w", unlockErr)
	}
	return closeErr
}
