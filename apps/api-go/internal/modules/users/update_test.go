package users

import (
	"context"
	"testing"
)

// TestUpdate mirrors updateUser: partial writes, duplicate detection, and the
// password branch that revokes sessions and forces a change on next login.
func TestUpdate(t *testing.T) {
	t.Run("updates display_name only [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{Username: "target", DisplayName: "Old"})

		view, err := service.Update(context.Background(), "admin", targetID, UpdateInput{DisplayName: strPtr("New")})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if view.DisplayName != "New" || view.Username != "target" {
			t.Fatalf("unexpected view %#v", view)
		}
		row := loadUser(t, handle, targetID)
		if row.MustChangePassword || row.SessionsRevokedAt.Valid {
			t.Fatalf("display_name change must not touch credentials: %#v", row)
		}
	})

	t.Run("updates username [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{Username: "old-name"})

		view, err := service.Update(context.Background(), "admin", targetID, UpdateInput{Username: strPtr("new-name")})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if view.Username != "new-name" {
			t.Fatalf("unexpected view %#v", view)
		}
	})

	t.Run("same username is a no-op [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "same"})

		if _, err := service.Update(context.Background(), "admin", targetID, UpdateInput{Username: strPtr("same")}); err != nil {
			t.Fatalf("update: %v", err)
		}
	})

	t.Run("duplicate username is rejected [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "taken"})
		targetID := insertUser(t, handle, userSeed{Username: "mine"})

		// Node throws ApiError('DUPLICATE_NAME', '用户名已存在') with no details.
		_, err := service.Update(context.Background(), "admin", targetID, UpdateInput{Username: strPtr("taken")})
		_ = expectedError(t, err, CodeDuplicateName, msgDuplicateName)
	})

	t.Run("password change revokes sessions and forces a change [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "target"})

		view, err := service.Update(context.Background(), "admin", targetID, UpdateInput{Password: strPtr("newpassword")})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if !view.MustChangePassword {
			t.Fatal("must_change_password must flip on a password reset")
		}
		row := loadUser(t, handle, targetID)
		if row.PasswordHash.String != "hash:newpassword" {
			t.Fatalf("password hash not replaced: %q", row.PasswordHash.String)
		}
		if !row.SessionsRevokedAt.Valid || row.SessionsRevokedAt.Int64 != testNow {
			t.Fatalf("sessions_revoked_at: got %#v want %d", row.SessionsRevokedAt, testNow)
		}
	})

	t.Run("empty password is ignored [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "target", PasswordHash: strPtr("existing")})

		if _, err := service.Update(context.Background(), "admin", targetID, UpdateInput{Password: strPtr("")}); err != nil {
			t.Fatalf("update: %v", err)
		}
		row := loadUser(t, handle, targetID)
		if row.PasswordHash.String != "existing" || row.MustChangePassword || row.SessionsRevokedAt.Valid {
			t.Fatalf("empty password must not touch credentials: %#v", row)
		}
	})

	t.Run("missing id is USER_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		_, err := service.Update(context.Background(), "admin", 4242, UpdateInput{DisplayName: strPtr("x")})
		_ = expectedError(t, err, CodeUserNotFound, msgUserNotFound)
	})

	t.Run("soft-deleted id is USER_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "gone"})
		if err := service.Remove(context.Background(), "admin", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}
		_, err := service.Update(context.Background(), "admin", targetID, UpdateInput{DisplayName: strPtr("x")})
		_ = expectedError(t, err, CodeUserNotFound, msgUserNotFound)
	})

	t.Run("same rank is forbidden [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		peerID := insertUser(t, handle, userSeed{Username: "peer", Role: "admin"})
		_, err := service.Update(context.Background(), "admin", peerID, UpdateInput{DisplayName: strPtr("x")})
		_ = expectedError(t, err, CodeForbidden, msgForbidden)
	})

	t.Run("root target is forbidden for an admin [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		rootID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		_, err := service.Update(context.Background(), "admin", rootID, UpdateInput{DisplayName: strPtr("x")})
		_ = expectedError(t, err, CodeForbidden, msgForbidden)
	})

	t.Run("root may update an admin [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		adminID := insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		if _, err := service.Update(context.Background(), "root", adminID, UpdateInput{DisplayName: strPtr("x")}); err != nil {
			t.Fatalf("update: %v", err)
		}
	})
}
