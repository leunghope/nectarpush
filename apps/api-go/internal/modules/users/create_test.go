package users

import (
	"context"
	"testing"
	"time"
)

// TestCreate mirrors createUser: role ceiling, duplicate detection and the
// defaults Node applies to omitted fields.
func TestCreate(t *testing.T) {
	t.Run("creates a user with defaults [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})

		view, err := service.Create(context.Background(), "admin", CreateInput{
			Username: "newbie",
			Password: "12345678",
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if view.Username != "newbie" || view.DisplayName != "newbie" || view.Role != "user" || view.Status != "active" {
			t.Fatalf("unexpected view %#v", view)
		}
		if !view.Permissions.SaveMessage || view.Permissions.SendEmailToOthers {
			t.Fatalf("unexpected permissions %#v", view.Permissions)
		}
		if view.MustChangePassword || view.DeletedAt != nil || view.CreatedAt != isoMillis(testNow) {
			t.Fatalf("unexpected timestamps %#v", view)
		}
		row := loadUser(t, handle, view.ID)
		if row.PasswordHash.String != "hash:12345678" || !row.PasswordHash.Valid {
			t.Fatalf("password hash not stored: %#v", row.PasswordHash)
		}
		if row.ID == actorID {
			t.Fatal("created row must be distinct from the actor")
		}
	})

	t.Run("honours display_name and role overrides [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "root", Role: "root"})

		view, err := service.Create(context.Background(), "root", CreateInput{
			Username:    "ops",
			Password:    "12345678",
			DisplayName: strPtr("Ops Team"),
			Role:        strPtr("admin"),
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if view.DisplayName != "Ops Team" || view.Role != "admin" {
			t.Fatalf("unexpected view %#v", view)
		}
	})

	t.Run("admin cannot create an admin (equal rank) [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})

		_, err := service.Create(context.Background(), "admin", CreateInput{
			Username: "peer",
			Password: "12345678",
			Role:     strPtr("admin"),
		})
		_ = expectedError(t, err, CodeForbidden, msgCannotCreateHigher)
	})

	t.Run("admin cannot create a root user [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})

		_, err := service.Create(context.Background(), "admin", CreateInput{
			Username: "sneaky",
			Password: "12345678",
			Role:     strPtr("root"),
		})
		_ = expectedError(t, err, CodeForbidden, msgCannotCreateHigher)
	})

	t.Run("root can create an admin [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "root", Role: "root"})

		if _, err := service.Create(context.Background(), "root", CreateInput{
			Username: "admin2",
			Password: "12345678",
			Role:     strPtr("admin"),
		}); err != nil {
			t.Fatalf("create: %v", err)
		}
	})

	t.Run("duplicate live username is rejected [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		insertUser(t, handle, userSeed{Username: "taken"})

		_, err := service.Create(context.Background(), "admin", CreateInput{Username: "taken", Password: "12345678"})
		_ = expectedError(t, err, CodeDuplicateName, msgDuplicateName)
	})

	t.Run("soft-deleted name is rejected with the widened message [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		// The anonymised row keeps `deleted_<id>`; the original username is free
		// again, but the unique index still holds the old row only if it kept the
		// name, which it did not — so a *live* duplicate is what the pre-check sees.
		removedID := insertUser(t, handle, userSeed{Username: "ghost"})
		if err := service.Remove(context.Background(), "admin", removedID); err != nil {
			t.Fatalf("remove: %v", err)
		}
		if _, err := service.Create(context.Background(), "admin", CreateInput{Username: "ghost", Password: "12345678"}); err != nil {
			t.Fatalf("a freed username must be reusable, got %v", err)
		}
		_, err := service.Create(context.Background(), "admin", CreateInput{
			Username: deletedUsername(removedID),
			Password: "12345678",
		})
		// GetUserByUsername filters deletedAt IS NULL, so the anonymised row is
		// invisible to the pre-check and the unique index raises instead: Node
		// maps that P2002 to the widened message.
		_ = expectedError(t, err, CodeDuplicateName, msgDuplicateNameDeleted)
	})

	t.Run("hasher failure is surfaced as an internal error [go]", func(t *testing.T) {
		handle := testDB(t)
		service := New(handle, Config{
			HashPassword: func(string) (string, error) { return "", context.DeadlineExceeded },
			Now:          func() time.Time { return time.UnixMilli(testNow) },
		})
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		if _, err := service.Create(context.Background(), "admin", CreateInput{Username: "x", Password: "12345678"}); err == nil {
			t.Fatal("expected hash error")
		} else if _, ok := AsError(err); ok {
			t.Fatalf("hash failures must not masquerade as business errors: %v", err)
		}
	})
}
