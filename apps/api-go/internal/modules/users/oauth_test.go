package users

import (
	"context"
	"testing"
)

// TestListOAuth mirrors listOAuth: bindings are listed in id order with the
// configured display name falling back to the provider id.
func TestListOAuth(t *testing.T) {
	t.Run("lists bindings with configured display names [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{Username: "target"})
		insertOAuthBinding(t, handle, targetID, "github", "octocat")
		insertOAuthBinding(t, handle, targetID, "custom-oidc", "subject-1")
		if _, err := handle.ExecContext(context.Background(),
			`INSERT INTO "Option" ("key","value") VALUES ('OAuth2Providers', ?)`,
			`[{"id":"custom-oidc","display_name":"公司 SSO"}]`); err != nil {
			t.Fatalf("seed option: %v", err)
		}

		list, err := service.ListOAuth(context.Background(), "admin", targetID)
		if err != nil {
			t.Fatalf("list oauth: %v", err)
		}
		if len(list.Items) != 2 {
			t.Fatalf("expected 2 bindings, got %#v", list.Items)
		}
		if list.Items[0].Provider != "github" || list.Items[0].OAuthID != "octocat" {
			t.Fatalf("unexpected first binding %#v", list.Items[0])
		}
		// github has no configured entry, so the display name falls back to its id.
		if list.Items[0].DisplayName != "github" {
			t.Fatalf("fallback display name: got %q want github", list.Items[0].DisplayName)
		}
		if list.Items[1].DisplayName != "公司 SSO" {
			t.Fatalf("configured display name: got %q", list.Items[1].DisplayName)
		}
		if list.Items[0].CreatedAt != isoMillis(testNow) {
			t.Fatalf("created_at: got %q", list.Items[0].CreatedAt)
		}
	})

	t.Run("no bindings yields an empty array [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{Username: "target"})

		list, err := service.ListOAuth(context.Background(), "admin", targetID)
		if err != nil {
			t.Fatalf("list oauth: %v", err)
		}
		if list.Items == nil {
			t.Fatal("items must serialise as [] rather than null")
		}
		if len(list.Items) != 0 {
			t.Fatalf("expected no bindings, got %#v", list.Items)
		}
	})

	t.Run("corrupt provider config falls back to provider ids [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "target"})
		insertOAuthBinding(t, handle, targetID, "github", "octocat")
		if _, err := handle.ExecContext(context.Background(),
			`INSERT INTO "Option" ("key","value") VALUES ('OAuth2Providers','{not json')`); err != nil {
			t.Fatalf("seed option: %v", err)
		}

		list, err := service.ListOAuth(context.Background(), "admin", targetID)
		if err != nil {
			t.Fatalf("list oauth: %v", err)
		}
		if list.Items[0].DisplayName != "github" {
			t.Fatalf("display name: got %q want github", list.Items[0].DisplayName)
		}
	})

	t.Run("missing user is USER_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		_, err := service.ListOAuth(context.Background(), "admin", 777)
		_ = expectedError(t, err, CodeUserNotFound, msgUserNotFound)
	})

	t.Run("same rank is forbidden [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		peerID := insertUser(t, handle, userSeed{Username: "peer", Role: "admin"})
		_, err := service.ListOAuth(context.Background(), "admin", peerID)
		_ = expectedError(t, err, CodeForbidden, msgForbidden)
	})
}

// TestRemoveOAuth mirrors removeOAuth: a missing binding is 404, a user without
// a password cannot unbind (422), and success reports 已解绑 <name>.
func TestRemoveOAuth(t *testing.T) {
	t.Run("unbinds and reports the display name [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "target", PasswordHash: strPtr("hash")})
		insertOAuthBinding(t, handle, targetID, "github", "octocat")

		message, err := service.RemoveOAuth(context.Background(), "admin", targetID, "github")
		if err != nil {
			t.Fatalf("remove oauth: %v", err)
		}
		if message != "已解绑 github" {
			t.Fatalf("message: got %q want 已解绑 github", message)
		}
		assertCount(t, handle, `SELECT COUNT(*) FROM "OAuthBinding" WHERE "userId"=?`, targetID)
	})

	t.Run("uses the configured provider display name [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "target", PasswordHash: strPtr("hash")})
		insertOAuthBinding(t, handle, targetID, "custom-oidc", "subject")
		if _, err := handle.ExecContext(context.Background(),
			`INSERT INTO "Option" ("key","value") VALUES ('OAuth2Providers', ?)`,
			`[{"id":"custom-oidc","display_name":"公司 SSO"}]`); err != nil {
			t.Fatalf("seed option: %v", err)
		}

		message, err := service.RemoveOAuth(context.Background(), "admin", targetID, "custom-oidc")
		if err != nil {
			t.Fatalf("remove oauth: %v", err)
		}
		if message != "已解绑 公司 SSO" {
			t.Fatalf("message: got %q", message)
		}
	})

	t.Run("missing binding is 404 OAUTH_BINDING_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "target", PasswordHash: strPtr("hash")})

		_, err := service.RemoveOAuth(context.Background(), "admin", targetID, "github")
		_ = expectedError(t, err, CodeOAuthBindingNotFound, msgOAuthNotFound)
	})

	t.Run("a user without a password cannot unbind [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		targetID := insertUser(t, handle, userSeed{Username: "target"})
		insertOAuthBinding(t, handle, targetID, "github", "octocat")

		_, err := service.RemoveOAuth(context.Background(), "admin", targetID, "github")
		_ = expectedError(t, err, CodeValidationFailed, msgOAuthNoPassword)
		// The binding must survive the rejected request.
		var count int
		if err := handle.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM "OAuthBinding" WHERE "userId"=?`, targetID).Scan(&count); err != nil {
			t.Fatalf("count: %v", err)
		}
		if count != 1 {
			t.Fatalf("binding must not be deleted, count=%d", count)
		}
	})

	t.Run("missing user is USER_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		_, err := service.RemoveOAuth(context.Background(), "admin", 999, "github")
		_ = expectedError(t, err, CodeUserNotFound, msgUserNotFound)
	})

	t.Run("same rank is forbidden [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		peerID := insertUser(t, handle, userSeed{Username: "peer", Role: "admin", PasswordHash: strPtr("hash")})
		insertOAuthBinding(t, handle, peerID, "github", "peer")
		_, err := service.RemoveOAuth(context.Background(), "admin", peerID, "github")
		_ = expectedError(t, err, CodeForbidden, msgForbidden)
	})
}

// TestValidateProvider pins the controller's path-segment rule.
func TestValidateProvider(t *testing.T) {
	t.Run("empty provider is rejected [go]", func(t *testing.T) {
		err := ValidateProvider("")
		_ = expectedError(t, err, CodeValidationFailed, msgInvalidProvider)
	})

	t.Run("32 characters are allowed [go]", func(t *testing.T) {
		if err := ValidateProvider("12345678901234567890123456789012"); err != nil {
			t.Fatalf("32 chars must pass, got %v", err)
		}
	})

	t.Run("33 characters are rejected [go]", func(t *testing.T) {
		err := ValidateProvider("123456789012345678901234567890123")
		_ = expectedError(t, err, CodeValidationFailed, msgInvalidProvider)
	})
}
