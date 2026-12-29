// Service-level tests for the branches the HTTP stack cannot reach without a
// real SMTP server: the mailbox-change verification code flow (send, require,
// consume, expire) and the option-driven flags behind it.
//
// The package is me_test for the same reason as http_test.go: it needs the
// scrypt/AES helpers from internal/http and a fake auth.Mailer.
package me_test

import (
	"context"
	"database/sql"
	"regexp"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	apihttp "github.com/leunghope/nectarpush/apps/api-go/internal/http"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/auth"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/me"
)

// fakeMailer records the messages the module hands to SMTP.
type fakeMailer struct {
	sent []auth.Mail
	err  error
}

// Send implements auth.Mailer.
func (m *fakeMailer) Send(_ context.Context, _ auth.SMTPConfig, msg auth.Mail) error {
	m.sent = append(m.sent, msg)
	return m.err
}

// lastCode extracts the six-digit code from the last captured message.
func (m *fakeMailer) lastCode(t *testing.T, pattern string) string {
	t.Helper()
	if len(m.sent) == 0 {
		t.Fatalf("no mail sent")
	}
	matches := regexp.MustCompile(pattern).FindStringSubmatch(m.sent[len(m.sent)-1].Text)
	if len(matches) < 2 {
		t.Fatalf("no code in %q", m.sent[len(m.sent)-1].Text)
	}
	return matches[1]
}

// newService builds the me service with the shared helpers injected, the way
// handlers_me.go does it.
func newService(t *testing.T, handle *sql.DB, mailer auth.Mailer) *me.Service {
	t.Helper()
	return me.New(handle, me.Config{
		HashPassword:   apihttp.HashPassword,
		VerifyPassword: apihttp.VerifyPassword,
		Encrypt:        apihttp.Encrypt,
		Decrypt:        apihttp.Decrypt,
		Mailer:         mailer,
	})
}

// enableSMTP writes the two options OptionsService.smtpReady requires.
func enableSMTP(t *testing.T, handle *sql.DB) {
	t.Helper()
	queries := db.New(handle)
	for key, value := range map[string]string{
		"SMTPServer":  "smtp.example.com",
		"SMTPPort":    "465",
		"SMTPAccount": "push@example.com",
		"SMTPToken":   "token",
	} {
		if err := queries.UpsertOption(context.Background(), db.UpsertOptionParams{Key: key, Value: value}); err != nil {
			t.Fatalf("seed option %s: %v", key, err)
		}
	}
}

// TestEmailChangeRequiresCodeWhenSMTPReady [go] mirrors me.service.ts update:
// with SMTP configured the address may not change without a mailbox code, and
// the code is then consumed.
func TestEmailChangeRequiresCodeWhenSMTPReady(t *testing.T) {
	handle := newTestDB(t)
	enableSMTP(t, handle)
	user := seedUser(t, handle, userSpec{username: "changer", password: "changer-pass", email: "old@example.com"})
	mailer := &fakeMailer{}
	service := newService(t, handle, mailer)
	ctx := context.Background()

	// requestEmailChange sends the code and answers sent=true/required=true.
	result, err := service.RequestEmailChange(ctx, user.ID, " New@Example.com ")
	if err != nil {
		t.Fatalf("request email change: %v", err)
	}
	if !result.Sent || !result.Required || result.Message != "验证码已发送" {
		t.Fatalf("result = %+v, want sent+required with 验证码已发送", result)
	}
	if len(mailer.sent) != 1 {
		t.Fatalf("mails sent = %d, want 1", len(mailer.sent))
	}
	if mailer.sent[0].To != "new@example.com" {
		t.Errorf("mail to = %q, want the normalised address", mailer.sent[0].To)
	}
	if mailer.sent[0].Subject != "蜂鸟推送邮箱变更验证码" {
		t.Errorf("subject = %q", mailer.sent[0].Subject)
	}
	code := mailer.lastCode(t, `你的验证码是 (\d{6})，10 分钟内有效。`)

	// Without a code the change is refused.
	next := "new@example.com"
	if _, err := service.Update(ctx, user.ID, me.UpdateInput{Email: &next}); err == nil {
		t.Fatalf("update without code succeeded")
	} else if business, ok := me.AsError(err); !ok || business.Message != "请填写邮箱验证码" {
		t.Fatalf("update without code = %v, want 请填写邮箱验证码", err)
	}

	// A wrong code is refused and does not consume the real one.
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	if _, err := service.Update(ctx, user.ID, me.UpdateInput{Email: &next, EmailCode: &wrong}); err == nil {
		t.Fatalf("update with wrong code succeeded")
	} else if business, ok := me.AsError(err); !ok || business.Message != "验证码无效或已过期" {
		t.Fatalf("wrong code = %v", err)
	}

	// The right code applies the change and is marked used.
	view, err := service.Update(ctx, user.ID, me.UpdateInput{Email: &next, EmailCode: &code})
	if err != nil {
		t.Fatalf("update with correct code: %v", err)
	}
	if view.Email == nil || *view.Email != "new@example.com" {
		t.Fatalf("email = %v, want new@example.com", view.Email)
	}

	// Replaying the same code for a *different* address fails: the used row is no
	// longer the latest unused code, and the fresh one carries another code.
	// (Repeating the change to the same address is a no-op — emailChanged is
	// false, so Node skips the code check too.)
	third := "third@example.com"
	if _, err := service.RequestEmailChange(ctx, user.ID, third); err != nil {
		t.Fatalf("send second code: %v", err)
	}
	if _, err := service.Update(ctx, user.ID, me.UpdateInput{Email: &third, EmailCode: &code}); err == nil {
		t.Errorf("replayed code accepted for another address")
	}
}

// TestEmailChangeRejectsExpiredCode [go] mirrors consumeEmailCode's
// `row.expiresAt < new Date()` branch: an expired code is refused.
func TestEmailChangeRejectsExpiredCode(t *testing.T) {
	handle := newTestDB(t)
	enableSMTP(t, handle)
	user := seedUser(t, handle, userSpec{username: "expired", password: "expired-pass"})
	service := newService(t, handle, &fakeMailer{})
	ctx := context.Background()

	if _, err := db.New(handle).CreateEmailCode(ctx, db.CreateEmailCodeParams{
		Email:     "late@example.com",
		Code:      "123456",
		Purpose:   "change_email",
		ExpiresAt: time.Now().Add(-time.Minute).UnixMilli(),
		CreatedAt: time.Now().Add(-11 * time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatalf("seed expired code: %v", err)
	}
	next := "late@example.com"
	code := "123456"
	if _, err := service.Update(ctx, user.ID, me.UpdateInput{Email: &next, EmailCode: &code}); err == nil {
		t.Fatalf("expired code accepted")
	} else if business, ok := me.AsError(err); !ok || business.Message != "验证码无效或已过期" {
		t.Fatalf("expired code = %v", err)
	}
}

// TestEmailChangeWithoutSMTPNeedsNoCode [go] mirrors the other half: with SMTP
// unconfigured the address changes without a code (and no mail is attempted).
func TestEmailChangeWithoutSMTPNeedsNoCode(t *testing.T) {
	handle := newTestDB(t)
	user := seedUser(t, handle, userSpec{username: "nosmtp", password: "nosmtp-pass"})
	mailer := &fakeMailer{}
	service := newService(t, handle, mailer)
	ctx := context.Background()

	result, err := service.RequestEmailChange(ctx, user.ID, "plain@example.com")
	if err != nil {
		t.Fatalf("request email change: %v", err)
	}
	if result.Sent || result.Required {
		t.Fatalf("result = %+v, want sent=false required=false", result)
	}
	if result.Message != "SMTP 未配置，暂时无法发送验证码；邮箱可保存，但无法用于找回密码" {
		t.Errorf("message = %q", result.Message)
	}
	if len(mailer.sent) != 0 {
		t.Errorf("mails sent = %d, want none", len(mailer.sent))
	}

	next := "plain@example.com"
	view, err := service.Update(ctx, user.ID, me.UpdateInput{Email: &next})
	if err != nil {
		t.Fatalf("update without code: %v", err)
	}
	if view.Email == nil || *view.Email != "plain@example.com" {
		t.Errorf("email = %v", view.Email)
	}

	// Same address again is the no-op branch.
	same, err := service.RequestEmailChange(ctx, user.ID, "PLAIN@example.com")
	if err != nil {
		t.Fatalf("request unchanged email: %v", err)
	}
	if same.Sent || same.Message != "邮箱未变化，无需验证" {
		t.Errorf("unchanged result = %+v", same)
	}
}

// TestEmailChangeSendFailureIsSurfaced [go] mirrors auth.service.ts sendEmail's
// `SMTP_NOT_CONFIGURED` carrier for transport failures.
func TestEmailChangeSendFailureIsSurfaced(t *testing.T) {
	handle := newTestDB(t)
	enableSMTP(t, handle)
	user := seedUser(t, handle, userSpec{username: "broken", password: "broken-pass"})
	service := newService(t, handle, &fakeMailer{err: errTestTransport})
	ctx := context.Background()

	_, err := service.RequestEmailChange(ctx, user.ID, "broken@example.com")
	if err == nil {
		t.Fatalf("request email change succeeded despite transport failure")
	}
	business, ok := me.AsError(err)
	if !ok {
		t.Fatalf("error = %v, want a business error", err)
	}
	if business.Code != "SMTP_NOT_CONFIGURED" || business.Message != "邮件发送失败：请稍后重试或联系管理员" {
		t.Errorf("error = %+v", business)
	}
}

// errTestTransport stands in for an SMTP transport failure.
var errTestTransport = &testError{"smtp dial failed"}

// testError is a minimal error implementation.
type testError struct{ message string }

// Error implements error.
func (e *testError) Error() string { return e.message }
