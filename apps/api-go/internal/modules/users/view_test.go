package users

import (
	"encoding/json"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// TestUserViewMatchesNodeShape pins the exact JSON contract of toView: Node's
// snake_case keys, ISO-8601 millisecond timestamps and null for absent values.
func TestUserViewMatchesNodeShape(t *testing.T) {
	t.Run("full row renders Node keys and ISO timestamps [go]", func(t *testing.T) {
		user := db.User{
			ID:                     7,
			Username:               "alice",
			DisplayName:            "Alice",
			Role:                   "admin",
			Status:                 "active",
			Email:                  strNull("a@example.com"),
			DefaultChannel:         strNull("mail"),
			MustChangePassword:     true,
			AllowSendEmailToOthers: true,
			AllowSaveMessage:       false,
			DeletedAt:              nullInt(testNow),
			CreatedAt:              testNow,
		}
		encoded, err := json.Marshal(toView(user))
		if err != nil {
			t.Fatalf("marshal view: %v", err)
		}
		want := `{"id":7,"username":"alice","display_name":"Alice","role":"admin","status":"active",` +
			`"email":"a@example.com","default_channel":"mail",` +
			`"permissions":{"send_email_to_others":true,"save_message":false},` +
			`"must_change_password":true,` +
			`"deleted_at":"2025-11-24T16:00:00.000Z","created_at":"2025-11-24T16:00:00.000Z"}`
		if string(encoded) != want {
			t.Fatalf("view json:\n got %s\nwant %s", encoded, want)
		}
	})

	t.Run("absent email and default channel are null, not omitted [go]", func(t *testing.T) {
		user := db.User{ID: 1, Username: "bob", DisplayName: "bob", Role: "user", Status: "disabled", CreatedAt: testNow}
		view := toView(user)
		if view.Email != nil || view.DefaultChannel != nil || view.DeletedAt != nil {
			t.Fatalf("expected nil optional fields, got %#v", view)
		}
		encoded, err := json.Marshal(view)
		if err != nil {
			t.Fatalf("marshal view: %v", err)
		}
		var generic map[string]any
		if err := json.Unmarshal(encoded, &generic); err != nil {
			t.Fatalf("unmarshal view: %v", err)
		}
		for _, key := range []string{"email", "default_channel", "deleted_at"} {
			value, present := generic[key]
			if !present {
				t.Fatalf("%s must be present even when null, body %s", key, encoded)
			}
			if value != nil {
				t.Fatalf("%s: got %v want null", key, value)
			}
		}
	})

	t.Run("isoMillis always keeps three fractional digits [go]", func(t *testing.T) {
		if got, want := isoMillis(0), "1970-01-01T00:00:00.000Z"; got != want {
			t.Fatalf("got %s want %s", got, want)
		}
		if got, want := isoMillis(1_764_000_001_234), "2025-11-24T16:00:01.234Z"; got != want {
			t.Fatalf("got %s want %s", got, want)
		}
	})

	t.Run("oauth binding view uses display_name and oauth_id [go]", func(t *testing.T) {
		view := toOAuthBindingView(db.OAuthBinding{
			ID:        3,
			UserId:    7,
			Provider:  "github",
			OauthId:   "octocat",
			CreatedAt: testNow,
		}, "GitHub")
		encoded, err := json.Marshal(view)
		if err != nil {
			t.Fatalf("marshal binding: %v", err)
		}
		want := `{"provider":"github","display_name":"GitHub","oauth_id":"octocat","created_at":"2025-11-24T16:00:00.000Z"}`
		if string(encoded) != want {
			t.Fatalf("binding json:\n got %s\nwant %s", encoded, want)
		}
	})
}
