package users

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

// TestRemove mirrors the soft-delete contract: anonymised username and display
// name, cleared credentials, disabled status, and cascaded cleanup of the
// user's own OAuth bindings / channels / webhooks.
func TestRemove(t *testing.T) {
	t.Run("anonymises the user and clears credentials [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{
			Username:     "victim",
			DisplayName:  "Victim",
			PasswordHash: strPtr("hash"),
		})
		if _, err := handle.ExecContext(context.Background(),
			`UPDATE "User" SET "email"='v@example.com', "accessToken"='tok' WHERE "id"=?`, targetID); err != nil {
			t.Fatalf("seed credentials: %v", err)
		}

		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}

		row := loadUser(t, handle, targetID)
		if row.Username != deletedUsername(targetID) {
			t.Fatalf("username: got %q want %q", row.Username, deletedUsername(targetID))
		}
		if row.DisplayName != deletedDisplayName(targetID) {
			t.Fatalf("displayName: got %q want %q", row.DisplayName, deletedDisplayName(targetID))
		}
		if row.Status != "disabled" || !row.DeletedAt.Valid || row.DeletedAt.Int64 != testNow {
			t.Fatalf("unexpected lifecycle fields %#v", row)
		}
		if row.PasswordHash.Valid || row.Email.Valid || row.AccessToken.Valid {
			t.Fatalf("credentials must be nulled: %#v", row)
		}
	})

	t.Run("cascades oauth bindings, channels and webhooks [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{Username: "victim"})
		insertOAuthBinding(t, handle, targetID, "github", "octocat")
		if _, err := handle.ExecContext(context.Background(),
			`INSERT INTO "Channel" ("ownerId","name","type","createdAt") VALUES (?,?,?,?)`,
			targetID, "mail", "email", testNow); err != nil {
			t.Fatalf("seed channel: %v", err)
		}
		if _, err := handle.ExecContext(context.Background(),
			`INSERT INTO "Webhook" ("ownerId","name","link","targetChannel","createdAt") VALUES (?,?,?,?,?)`,
			targetID, "hook", "https://example.com/hook", "mail", testNow); err != nil {
			t.Fatalf("seed webhook: %v", err)
		}

		if _, err := handle.ExecContext(t.Context(),
			`INSERT INTO Message(ownerId,uuid,channelId,channelName,channelType)
			 SELECT ownerId,'retained',id,name,type FROM Channel WHERE ownerId=?`, targetID); err != nil {
			t.Fatal(err)
		}

		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}
		checkResources := func() {
			t.Helper()
			assertCount(t, handle, `SELECT COUNT(*) FROM "OAuthBinding" WHERE "userId"=?`, targetID)
			assertCount(t, handle, `SELECT COUNT(*) FROM "Channel" WHERE "ownerId"=?`, targetID)
			assertCount(t, handle, `SELECT COUNT(*) FROM "Webhook" WHERE "ownerId"=?`, targetID)
			var count int
			if err := handle.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM Message WHERE ownerId=? AND channelId IS NULL`, targetID).Scan(&count); err != nil || count != 1 {
				t.Fatalf("retained messages=%d, err=%v", count, err)
			}
		}
		checkResources()
		if _, err := service.Restore(t.Context(), "admin", targetID, RestoreInput{}); err != nil {
			t.Fatal(err)
		}
		checkResources()
	})

	t.Run("root can never be deleted [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		rootID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})

		err := service.Remove(context.Background(), "root", rootID)
		_ = expectedError(t, err, CodeForbidden, msgRootDelete)

		row := loadUser(t, handle, rootID)
		if row.DeletedAt.Valid || row.Username != "root" || row.Status != "active" {
			t.Fatalf("root row must be untouched: %#v", row)
		}
	})

	t.Run("root protection fires before the rank ladder [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		rootID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})

		// Node checks `row.role === 'root'` before assertLowerRole; the message
		// must therefore be the root one, not the generic ladder message.
		err := service.Remove(context.Background(), "root", rootID)
		_ = expectedError(t, err, CodeForbidden, msgRootDelete)

		peerRootID := insertUser(t, handle, userSeed{Username: "root2", Role: "root"})
		err = service.Remove(context.Background(), "root", peerRootID)
		_ = expectedError(t, err, CodeForbidden, msgRootDelete)
	})

	t.Run("admin cannot delete a peer or a root [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		peerID := insertUser(t, handle, userSeed{Username: "peer", Role: "admin"})
		rootID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})

		_ = expectedError(t, service.Remove(context.Background(), "admin", peerID), CodeForbidden, msgForbidden)
		_ = expectedError(t, service.Remove(context.Background(), "admin", rootID), CodeForbidden, msgRootDelete)
	})

	t.Run("missing id is USER_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		_ = expectedError(t, service.Remove(context.Background(), "admin", 12345), CodeUserNotFound, msgUserNotFound)
	})

	t.Run("already deleted id is USER_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "once"})
		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}
		_ = expectedError(t, service.Remove(context.Background(), "admin", targetID), CodeUserNotFound, msgUserNotFound)
	})
}

// TestRestore mirrors restoreUser: the stored anonymised name is kept unless it
// is taken (then restored_<id>_<n> is generated), explicit names are honoured
// and collisions rejected, and live/missing ids are 404.
func TestRestore(t *testing.T) {
	t.Run("restores keeping the anonymised username [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{Username: "victim"})
		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}

		view, err := service.Restore(context.Background(), "admin", targetID, RestoreInput{})
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
		if view.Username != deletedUsername(targetID) {
			t.Fatalf("username: got %q want %q", view.Username, deletedUsername(targetID))
		}
		if view.Status != "active" || view.DeletedAt != nil {
			t.Fatalf("unexpected view %#v", view)
		}
		row := loadUser(t, handle, targetID)
		if !row.SessionsRevokedAt.Valid || row.SessionsRevokedAt.Int64 != testNow {
			t.Fatalf("restore must revoke sessions: %#v", row.SessionsRevokedAt)
		}
		if row.PasswordHash.Valid {
			t.Fatal("restore must not resurrect the cleared password hash")
		}
	})

	t.Run("explicit free username is applied [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "victim"})
		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}

		view, err := service.Restore(context.Background(), "admin", targetID, RestoreInput{Username: strPtr("reborn")})
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
		if view.Username != "reborn" {
			t.Fatalf("username: got %q want reborn", view.Username)
		}
	})

	t.Run("explicit taken username is 422 [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "occupied"})
		targetID := insertUser(t, handle, userSeed{Username: "victim"})
		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}

		_, err := service.Restore(context.Background(), "admin", targetID, RestoreInput{Username: strPtr("occupied")})
		_ = expectedError(t, err, CodeDuplicateName, msgDuplicateName)
	})

	t.Run("taken stored name falls back to restored_<id>_<n> [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "victim"})
		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}
		// The unconditional unique index on username means no second row can hold
		// the anonymised name in a real database, so this defensive branch is only
		// reachable on corrupted data. Drop the index to exercise it anyway.
		if _, err := handle.ExecContext(context.Background(), `DROP INDEX "User_username_key"`); err != nil {
			t.Fatalf("drop unique index: %v", err)
		}
		insertUser(t, handle, userSeed{Username: deletedUsername(targetID)})

		view, err := service.Restore(context.Background(), "admin", targetID, RestoreInput{})
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
		want := fmt.Sprintf("restored_%d_1", targetID)
		if view.Username != want {
			t.Fatalf("username: got %q want %q", view.Username, want)
		}
	})

	t.Run("live user cannot be restored [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "alive"})
		_, err := service.Restore(context.Background(), "admin", targetID, RestoreInput{})
		_ = expectedError(t, err, CodeUserNotFound, msgUserNotFound)
	})

	t.Run("second restore is 404 [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "victim"})
		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}
		if _, err := service.Restore(context.Background(), "admin", targetID, RestoreInput{}); err != nil {
			t.Fatalf("first restore: %v", err)
		}
		_, err := service.Restore(context.Background(), "admin", targetID, RestoreInput{})
		_ = expectedError(t, err, CodeUserNotFound, msgUserNotFound)
	})

	t.Run("rank ladder applies to restore [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		rootID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		peerID := insertUser(t, handle, userSeed{Username: "peer", Role: "admin"})
		if err := service.Remove(context.Background(), "root", peerID); err != nil {
			t.Fatalf("remove peer: %v", err)
		}

		_ = expectedError(t, service.Remove(context.Background(), "admin", rootID), CodeForbidden, msgRootDelete)
		_, err := service.Restore(context.Background(), "admin", peerID, RestoreInput{})
		_ = expectedError(t, err, CodeForbidden, msgForbidden)
	})

	t.Run("blank explicit username keeps the stored name [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "victim"})
		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}

		// Zod rejects "" (min 1), but whitespace passes and Node trims it before
		// deciding whether a username was supplied, so the service must too.
		view, err := service.Restore(context.Background(), "admin", targetID, RestoreInput{Username: strPtr("   ")})
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
		if view.Username != deletedUsername(targetID) {
			t.Fatalf("username: got %q want stored %q", view.Username, deletedUsername(targetID))
		}
	})
}

// assertCount asserts the scalar count query returns zero.
func assertCount(t *testing.T, handle *sql.DB, query string, args ...any) {
	t.Helper()
	var count int
	if err := handle.QueryRowContext(context.Background(), query, args...).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected zero rows from %q, got %d", query, count)
	}
}

func TestRemoveRollsBack(t *testing.T) {
	h := testDB(t)
	id := insertUser(t, h, userSeed{Username: "keep"})
	insertOAuthBinding(t, h, id, "github", "keep")
	_, err := h.ExecContext(t.Context(), `INSERT INTO Webhook(ownerId,name,link,targetChannel) VALUES(?,'w','test','test')`, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.ExecContext(t.Context(), `CREATE TRIGGER interrupt BEFORE DELETE ON Webhook BEGIN SELECT RAISE(ABORT,'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if err := newService(t, h).Remove(t.Context(), "admin", id); err == nil {
		t.Fatal("expected resource cleanup failure")
	}
	var n int
	if err := h.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM OAuthBinding WHERE userId=?`, id).Scan(&n); err != nil || n != 1 || loadUser(t, h, id).Username != "keep" {
		t.Fatalf("incomplete rollback: bindings=%d, err=%v", n, err)
	}
}
