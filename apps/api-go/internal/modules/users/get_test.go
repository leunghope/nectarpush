package users

import (
	"context"
	"testing"
)

// TestGet mirrors getUser: 404 for missing/soft-deleted ids and the rank ladder
// for equal-or-higher targets.
func TestGet(t *testing.T) {
	t.Run("returns a lower-ranked user [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{Username: "target", DisplayName: "Target"})

		view, err := service.Get(context.Background(), "admin", targetID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if view.ID != targetID || view.Username != "target" || view.DisplayName != "Target" {
			t.Fatalf("unexpected view %#v", view)
		}
	})

	t.Run("missing id is USER_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})

		_, err := service.Get(context.Background(), "admin", 9999)
		_ = expectedError(t, err, CodeUserNotFound, msgUserNotFound)
	})

	t.Run("soft-deleted id is USER_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{Username: "gone"})
		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}

		_, err := service.Get(context.Background(), "admin", targetID)
		_ = expectedError(t, err, CodeUserNotFound, msgUserNotFound)
	})

	t.Run("same rank is forbidden [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		peerID := insertUser(t, handle, userSeed{Username: "peer", Role: "admin"})

		_, err := service.Get(context.Background(), "admin", peerID)
		_ = expectedError(t, err, CodeForbidden, msgForbidden)
	})

	t.Run("higher rank is forbidden [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		rootID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})

		_, err := service.Get(context.Background(), "admin", rootID)
		_ = expectedError(t, err, CodeForbidden, msgForbidden)
	})

	t.Run("root may read admins [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		adminID := insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})

		if _, err := service.Get(context.Background(), "root", adminID); err != nil {
			t.Fatalf("get: %v", err)
		}
	})

	t.Run("admin reads a user-role row [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "plain"})
		if _, err := service.Get(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("get: %v", err)
		}
	})
}
