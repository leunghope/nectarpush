package main

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	apidb "github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

func TestRuntimeForeignKeys(t *testing.T) {
	for _, suffix := range []string{"", "?mode=rwc"} {
		t.Run("file"+suffix, func(t *testing.T) {
			dsn := "file:" + filepath.Join(t.TempDir(), "runtime.db") + suffix
			for _, stage := range []string{"initial", "restart", "reconnect"} {
				db, err := apidb.OpenSQLite(dsn)
				if err != nil {
					t.Fatal(err)
				}
				if err := migrateOnStartup(db); err != nil {
					t.Fatal(err)
				}
				if stage == "reconnect" {
					db.SetMaxIdleConns(0) // Force every query onto a new connection.
				}
				var enabled int
				if err := db.QueryRow("PRAGMA foreign_keys").Scan(&enabled); err != nil || enabled != 1 {
					t.Errorf("%s: foreign_keys=%d, err=%v", stage, enabled, err)
				}
				switch stage {
				case "initial":
					_, err = db.Exec(`INSERT INTO User(id,username,displayName) VALUES(1,'u','U');
						INSERT INTO Channel(id,ownerId,name,type) VALUES(1,1,'c','none');
						INSERT INTO Message(id,ownerId,uuid,channelId,channelName,channelType) VALUES(1,1,'m',1,'c','none');
						INSERT INTO MessageDelivery(messageId,channelId,channelName) VALUES(1,1,'c');`)
				case "restart":
					_, err = db.Exec("DELETE FROM Channel WHERE id=1")
				case "reconnect":
					var detached int
					if err := db.QueryRow(`SELECT COUNT(*) FROM Message m JOIN MessageDelivery d ON m.id=d.messageId
						WHERE m.channelId IS NULL AND d.channelId IS NULL`).Scan(&detached); err != nil || detached != 1 {
						t.Errorf("SET NULL: detached=%d, err=%v", detached, err)
					}
					if _, err := db.Exec("DELETE FROM Message WHERE id=1"); err != nil {
						t.Fatal(err)
					}
					var left int
					if err := db.QueryRow("SELECT COUNT(*) FROM MessageDelivery").Scan(&left); err != nil || left != 0 {
						t.Errorf("CASCADE: deliveries=%d, err=%v", left, err)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestWaitForTasks(t *testing.T) {
	var tasks sync.WaitGroup
	tasks.Add(1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if waitForTasks(ctx, &tasks) {
		t.Fatal("must respect timeout")
	}
	tasks.Done()
	if !waitForTasks(t.Context(), &tasks) {
		t.Fatal("completed tasks not drained")
	}
}

func TestUnfinishedIsReadOnly(t *testing.T) {
	handle, err := apidb.OpenSQLite(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = handle.Close() }()
	if err := migrateOnStartup(handle); err != nil {
		t.Fatal(err)
	}
	_, err = handle.ExecContext(t.Context(), `INSERT INTO User(id,username,displayName) VALUES(1,'u','u');
	INSERT INTO Message(id,ownerId,uuid,channelName,channelType,status) VALUES(1,1,'a','c','none','async_pending'),(2,1,'b','c','none','success');
	INSERT INTO MessageDelivery(messageId,channelName,status) VALUES(1,'c','pending'),(2,'c','pending');`)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if n, err := unfinished(handle); n != 2 || err != nil {
			t.Fatalf("pending=%d,err=%v", n, err)
		}
	}
}
