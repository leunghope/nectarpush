package users

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestZodValidation mirrors the messages zod.pipe.ts emits for the users
// schemas, verified against node + zod in apps/api.
func TestZodValidation(t *testing.T) {
	t.Run("missing required create fields [go]", func(t *testing.T) {
		issues := ValidateCreate(CreateInput{})
		if len(issues) != 2 {
			t.Fatalf("expected 2 issues, got %#v", issues)
		}
		if issues[0].Field != "username" || issues[0].Message != "Required" {
			t.Fatalf("unexpected issue %#v", issues[0])
		}
		if issues[1].Field != "password" || issues[1].Message != "Required" {
			t.Fatalf("unexpected issue %#v", issues[1])
		}
	})

	t.Run("length boundaries use zod wording [go]", func(t *testing.T) {
		issues := ValidateCreate(CreateInput{Username: strings.Repeat("a", 13), Password: "short"})
		if len(issues) != 2 {
			t.Fatalf("expected 2 issues, got %#v", issues)
		}
		if issues[0].Field != "username" || issues[0].Message != "String must contain at most 12 character(s)" {
			t.Fatalf("unexpected username issue %#v", issues[0])
		}
		if issues[1].Field != "password" || issues[1].Message != "String must contain at least 8 character(s)" {
			t.Fatalf("unexpected password issue %#v", issues[1])
		}
	})

	t.Run("display_name max length [go]", func(t *testing.T) {
		issues := ValidateCreate(CreateInput{
			Username:    "ok",
			Password:    "12345678",
			DisplayName: strPtr(strings.Repeat("名", 21)),
		})
		if len(issues) != 1 || issues[0].Field != "display_name" {
			t.Fatalf("expected one display_name issue, got %#v", issues)
		}
		if issues[0].Message != "String must contain at most 20 character(s)" {
			t.Fatalf("message: got %q", issues[0].Message)
		}
	})

	t.Run("invalid role lists the enum [go]", func(t *testing.T) {
		issues := ValidateCreate(CreateInput{Username: "ok", Password: "12345678", Role: strPtr("boss")})
		if len(issues) != 1 || issues[0].Field != "role" {
			t.Fatalf("expected one role issue, got %#v", issues)
		}
		want := "Invalid enum value. Expected 'user' | 'admin' | 'root', received 'boss'"
		if issues[0].Message != want {
			t.Fatalf("message:\n got %q\nwant %q", issues[0].Message, want)
		}
	})

	t.Run("invalid manage action lists all eight [go]", func(t *testing.T) {
		issues := ValidateManage("bogus")
		if len(issues) != 1 || issues[0].Field != "action" {
			t.Fatalf("expected one action issue, got %#v", issues)
		}
		want := "Invalid enum value. Expected 'enable' | 'disable' | 'promote' | 'demote' | " +
			"'allow_send_email_to_others' | 'disallow_send_email_to_others' | " +
			"'allow_save_message' | 'disallow_save_message', received 'bogus'"
		if issues[0].Message != want {
			t.Fatalf("message:\n got %q\nwant %q", issues[0].Message, want)
		}
	})

	t.Run("missing manage action is Required [go]", func(t *testing.T) {
		issues := ValidateManage("")
		if len(issues) != 1 || issues[0].Field != "action" || issues[0].Message != "Required" {
			t.Fatalf("unexpected issues %#v", issues)
		}
	})

	t.Run("restore username is optional but length-checked [go]", func(t *testing.T) {
		if issues := ValidateRestore(RestoreInput{}); len(issues) != 0 {
			t.Fatalf("absent username must pass, got %#v", issues)
		}
		if issues := ValidateRestore(RestoreInput{Username: strPtr("")}); len(issues) != 1 ||
			issues[0].Message != "String must contain at least 1 character(s)" {
			t.Fatalf("empty username must fail with zod wording, got %#v", issues)
		}
		if issues := ValidateRestore(RestoreInput{Username: strPtr(strings.Repeat("a", 13))}); len(issues) != 1 ||
			issues[0].Message != "String must contain at most 12 character(s)" {
			t.Fatalf("long username must fail, got %#v", issues)
		}
	})

	t.Run("update validates each present field [go]", func(t *testing.T) {
		if issues := ValidateUpdate(UpdateInput{}); len(issues) != 0 {
			t.Fatalf("empty update must pass, got %#v", issues)
		}
		issues := ValidateUpdate(UpdateInput{Username: strPtr(""), Password: strPtr("short")})
		if len(issues) != 2 {
			t.Fatalf("expected 2 issues, got %#v", issues)
		}
	})

	t.Run("message and details match the Zod pipe [go]", func(t *testing.T) {
		err := ZodValidationError(ValidateCreate(CreateInput{}))
		want := "参数校验失败：username Required；password Required"
		if err.Message != want {
			t.Fatalf("message:\n got %q\nwant %q", err.Message, want)
		}
		if err.Code != CodeValidationFailed || err.StatusFor() != 422 {
			t.Fatalf("unexpected error meta %#v", err)
		}
		encoded, encodeErr := json.Marshal(err.Details)
		if encodeErr != nil {
			t.Fatalf("marshal details: %v", encodeErr)
		}
		if string(encoded) != `[{"field":"username","message":"Required"},{"field":"password","message":"Required"}]` {
			t.Fatalf("details json: %s", encoded)
		}
	})

	t.Run("missing body reports the (body) pseudo-field [go]", func(t *testing.T) {
		err := ZodBodyRequired()
		if err.Message != "参数校验失败：(body) Required" {
			t.Fatalf("message: got %q", err.Message)
		}
	})

	t.Run("jsStringLength counts UTF-16 units [go]", func(t *testing.T) {
		if got := jsStringLength("abc"); got != 3 {
			t.Fatalf("ascii: got %d want 3", got)
		}
		if got := jsStringLength("中文"); got != 2 {
			t.Fatalf("bmp wide chars: got %d want 2", got)
		}
		if got := jsStringLength("😀"); got != 2 {
			t.Fatalf("astral char: got %d want 2", got)
		}
	})
}
