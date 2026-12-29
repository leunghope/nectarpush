package users

import (
	"context"
	"testing"
)

// TestList mirrors the listUsers contract cases: soft-deleted rows are hidden
// unless include_deleted, keyword matches username or display name, and the
// page block reports the Node field names.
func TestList(t *testing.T) {
	t.Run("hides soft-deleted users by default [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "alice"})
		removedID := insertUser(t, handle, userSeed{Username: "bob"})
		if err := service.Remove(context.Background(), "admin", removedID); err != nil {
			t.Fatalf("remove: %v", err)
		}

		page, err := service.List(context.Background(), "", 1, 10, false)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if page.Page.Total != 1 || len(page.Items) != 1 || page.Items[0].Username != "alice" {
			t.Fatalf("expected only alice, got %#v", page)
		}
		if page.Page.TotalPages != 1 || page.Page.Page != 1 || page.Page.PageSize != 10 {
			t.Fatalf("unexpected page block %#v", page.Page)
		}
	})

	t.Run("include_deleted surfaces anonymised rows [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "alice"})
		removedID := insertUser(t, handle, userSeed{Username: "bob"})
		if err := service.Remove(context.Background(), "admin", removedID); err != nil {
			t.Fatalf("remove: %v", err)
		}

		page, err := service.List(context.Background(), "", 1, 10, true)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if page.Page.Total != 2 || len(page.Items) != 2 {
			t.Fatalf("expected two rows, got %#v", page.Items)
		}
		deleted := page.Items[1]
		if deleted.Status != "disabled" || deleted.DeletedAt == nil {
			t.Fatalf("deleted view must be disabled with a timestamp, got %#v", deleted)
		}
		if deleted.Username != deletedUsername(removedID) {
			t.Fatalf("username: got %q want %q", deleted.Username, deletedUsername(removedID))
		}
	})

	t.Run("keyword matches username or display name [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "alice", DisplayName: "Alice Wonder"})
		insertUser(t, handle, userSeed{Username: "bob", DisplayName: "Bob"})
		insertUser(t, handle, userSeed{Username: "carol", DisplayName: "Wonder Woman"})

		page, err := service.List(context.Background(), "Wonder", 1, 10, false)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if page.Page.Total != 2 || len(page.Items) != 2 {
			t.Fatalf("expected alice and carol, got %#v", page.Items)
		}

		byUsername, err := service.List(context.Background(), "bo", 1, 10, false)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if byUsername.Page.Total != 1 || byUsername.Items[0].Username != "bob" {
			t.Fatalf("expected bob, got %#v", byUsername.Items)
		}
	})

	t.Run("paginates in id order and reports total_pages [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		for _, name := range []string{"u1", "u2", "u3", "u4", "u5"} {
			insertUser(t, handle, userSeed{Username: name})
		}

		page, err := service.List(context.Background(), "", 2, 2, false)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if page.Page.Total != 5 || page.Page.TotalPages != 3 || page.Page.Page != 2 || page.Page.PageSize != 2 {
			t.Fatalf("unexpected page block %#v", page.Page)
		}
		if len(page.Items) != 2 || page.Items[0].Username != "u3" || page.Items[1].Username != "u4" {
			t.Fatalf("unexpected page items %#v", page.Items)
		}
	})

	t.Run("empty result keeps items as an empty array [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		page, err := service.List(context.Background(), "nothing", 1, 10, false)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if page.Items == nil {
			t.Fatal("items must serialise as [] rather than null")
		}
		if page.Page.Total != 0 || page.Page.TotalPages != 0 {
			t.Fatalf("unexpected page block %#v", page.Page)
		}
	})
}

// TestRequireAdmin pins @Roles('admin'): the session guard answers 403
// FORBIDDEN 无权执行该操作 for user-role and unknown-role actors.
func TestRequireAdmin(t *testing.T) {
	for _, role := range []string{"user", "unknown", ""} {
		if err := RequireAdmin(role); err == nil {
			t.Fatalf("role %q must be rejected", role)
		} else if err.Code != CodeForbidden || err.Message != msgAdminRequired {
			t.Fatalf("role %q: got %#v", role, err)
		}
	}
	for _, role := range []string{"admin", "root"} {
		if err := RequireAdmin(role); err != nil {
			t.Fatalf("role %q must be allowed, got %v", role, err)
		}
	}
}
