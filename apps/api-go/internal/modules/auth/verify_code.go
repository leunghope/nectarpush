package auth

import (
	"context"
	"database/sql"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Email code lifetimes from auth.service.ts.
const (
	// verificationCodeTTL is `Date.now() + 10 * 60 * 1000` in sendEmailCode.
	verificationCodeTTL = 10 * time.Minute
	// resetTokenTTL is `Date.now() + 30 * 60 * 1000` in requestPasswordReset.
	resetTokenTTL = 30 * time.Minute
)

// EmailCode purposes (EmailCode.purpose in prisma/schema.prisma).
const (
	purposeRegister    = "register"
	purposeReset       = "reset"
	purposeChangeEmail = "change_email"
)

// SendVerificationCode implements POST /api/auth/verification
// (auth.service.ts sendVerificationCode).
func (s *Service) SendVerificationCode(ctx context.Context, email string, turnstileToken *string) error {
	if err := validateEmailOnly(email); err != nil {
		return err
	}
	settings, err := s.settings(ctx)
	if err != nil {
		return err
	}
	if err := s.checkTurnstile(ctx, settings, turnstileToken); err != nil {
		return err
	}
	// The feature flag is checked after the captcha, matching the Node order;
	// a disabled feature therefore still costs a captcha verification.
	if !settings.Bool("EmailVerificationEnabled") {
		return newError(CodeForbidden, msgEmailVerifyDisabled)
	}
	return s.sendEmailCode(ctx, settings, email, purposeRegister)
}

// The row is written before the mail is sent, so a failing transport leaves a
// usable code behind (the reset flow depends on the same ordering, see
// requestPasswordReset).
func (s *Service) sendEmailCode(ctx context.Context, settings Settings, email, purpose string) error {
	code, err := s.verificationCode()
	if err != nil {
		return err
	}
	now := s.now()
	if _, err := s.q.CreateEmailCode(ctx, db.CreateEmailCodeParams{
		Email:     email,
		Code:      code,
		Purpose:   purpose,
		Token:     sql.NullString{},
		ExpiresAt: now.Add(verificationCodeTTL).UnixMilli(),
		CreatedAt: now.UnixMilli(),
	}); err != nil {
		return err
	}
	subject := "蜂鸟推送验证码"
	if purpose == purposeChangeEmail {
		subject = "蜂鸟推送邮箱变更验证码"
	}
	return s.sendEmail(ctx, settings, email, subject, "你的验证码是 "+code+"，10 分钟内有效。")
}

// ClaimEmailCode lets only one caller consume the latest unused code for this purpose.
func ClaimEmailCode(ctx context.Context, q *db.Queries, email, code, purpose string, nowMillis func() int64) (bool, error) {
	row, err := q.GetLatestEmailCode(ctx, db.GetLatestEmailCodeParams{Email: email, Purpose: purpose})
	if isNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if row.Code != code {
		return false, nil
	}
	claimed, err := q.MarkEmailCodeUsed(ctx, db.MarkEmailCodeUsedParams{ID: row.ID, NowMs: nowMillis()})
	return claimed == 1, err
}
