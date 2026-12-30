//go:build unix

package db

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestConcurrentSQLiteApplyIsSerialized(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.db")
	dsn := "file:" + path

	first, err := OpenDatabase(dsn)
	if err != nil {
		t.Fatalf("open first handle: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := OpenDatabase(dsn)
	if err != nil {
		t.Fatalf("open second handle: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	expected, err := LoadMigrations()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := make(chan struct{})
	results := make(chan error, 2)
	for _, handle := range []*sql.DB{first, second} {
		go func(handle *sql.DB) {
			<-start
			status, err := ApplyMigrations(ctx, handle)
			if err != nil {
				results <- err
				return
			}
			if status.Applied != len(expected) || status.Pending != 0 {
				results <- fmt.Errorf("status after concurrent apply = %s, want applied %d, pending 0", status, len(expected))
				return
			}
			results <- nil
		}(handle)
	}
	close(start)

	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatalf("concurrent SQLite apply: %v", err)
		}
	}

	final, err := InspectMigrations(context.Background(), first)
	if err != nil {
		t.Fatalf("inspect after concurrent apply: %v", err)
	}
	if final.Applied != len(expected) || final.Pending != 0 {
		t.Fatalf("final status = %s, want applied %d, pending 0", final, len(expected))
	}
}
