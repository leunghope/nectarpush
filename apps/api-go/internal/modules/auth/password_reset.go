package auth

import (
	"context"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// RequestPasswordReset implements POST /api/auth/reset-request
// (auth.service.ts requestPasswordReset).
//
// The endpoint answers success whether or not the address is registered — the
// account-enumeration defence. Everything that could leak that fact is confined
// to the `if (user)` block: the email code row is only written for a known
// address, and a transport failure is logged and swallowed. Q-04 in
// apps/api/test/contract.e2e.spec.ts asserts both responses are byte-identical.
func (s *Service) RequestPasswordReset(ctx context.Context, email string, turnstileToken *string) error {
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

	if _, err := s.q.GetUserByEmail(ctx, email); err != nil {
		if isNoRows(err) {
			return nil // unknown address: same success response
		}
		return err
	}

	token, err := s.randomHex(8)
	if err != nil {
		return err
	}
	now := s.now()
	if _, err := s.q.CreateEmailCode(ctx, db.CreateEmailCodeParams{
		Email: email,
		// The reset rows carry no numeric code at all — the token is the
		// credential (`code: ''` in Node).
		Code:      "",
		Purpose:   purposeReset,
		Token:     nullableString(token),
		ExpiresAt: now.Add(resetTokenTTL).UnixMilli(),
		CreatedAt: now.UnixMilli(),
	}); err != nil {
		return err
	}

	base := settings.Get("ServerAddress")
	link := strings.TrimRight(base, "/") + "/reset-password?token=" + token + "&email=" + encodeURIComponent(email)
	text := "请点击链接重置密码（30 分钟内有效）：\n" + link + "\n如非本人操作请忽略本邮件。"
	// Failure is deliberately swallowed (only logged): a broken SMTP service
	// must not make a registered address distinguishable from an unknown one.
	if err := s.sendEmail(ctx, settings, email, "蜂鸟推送密码重置", text); err != nil {
		s.warn("password reset email dispatch failed")
	}
	return nil
}

// ConfirmPasswordReset implements POST /api/auth/reset-confirm
// (auth.service.ts confirmPasswordReset).
func (s *Service) ConfirmPasswordReset(ctx context.Context, input ConfirmResetInput) error {
	if err := validateResetConfirm(input); err != nil {
		return err
	}
	if input.NewPassword != input.NewPasswordConfirm {
		return newError(CodeValidationFailed, msgPasswordMismatch)
	}

	row, err := s.q.GetLatestEmailCodeByToken(ctx, db.GetLatestEmailCodeByTokenParams{
		Email:   input.Email,
		Purpose: purposeReset,
		Token:   input.Token,
	})
	if err != nil {
		if isNoRows(err) {
			return newError(CodeValidationFailed, msgInvalidResetToken)
		}
		return err
	}
	if row.ExpiresAt < s.nowMillis() {
		return newError(CodeValidationFailed, msgInvalidResetToken)
	}
	// Hash outside the SQLite write transaction, then recheck expiry at claim time.
	passwordHash, err := s.cfg.HashPassword(input.NewPassword)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := db.TxQueries(s.db, tx)
	claimed, err := q.MarkEmailCodeUsed(ctx, db.MarkEmailCodeUsedParams{ID: row.ID, NowMs: s.nowMillis()})
	if err != nil {
		return err
	}
	if claimed != 1 {
		return newError(CodeValidationFailed, msgInvalidResetToken)
	}
	user, err := q.GetUserByEmail(ctx, input.Email)
	if err != nil {
		if isNoRows(err) {
			// Preserve single use even if the account was deleted since issuance.
			if err := tx.Commit(); err != nil {
				return err
			}
			return newError(CodeUserNotFound, msgUserNotFound)
		}
		return err
	}
	// mustChangePassword clears (the operator-forced first-login change is
	// satisfied by the user picking this password) and sessionsRevokedAt
	// invalidates every cookie issued before now — including the one that may
	// still be in the browser (D-06 asserts the old cookie 401s).
	if err := q.SetUserPassword(ctx, db.SetUserPasswordParams{
		PasswordHash:       passwordHash,
		MustChangePassword: false,
		SessionsRevokedAt:  s.nowMillis(),
		ID:                 user.ID,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// encodeURIComponent reproduces JavaScript's encodeURIComponent: unlike Go's
// url.QueryEscape it leaves !'()* unescaped and encodes a space as %20 rather
// than +. The address only reaches the mail body, but keeping the link
// byte-identical to Node's makes a reset mail diff-friendly.
func encodeURIComponent(value string) string {
	var builder strings.Builder
	for _, b := range []byte(value) {
		switch {
		case b >= 'A' && b <= 'Z', b >= 'a' && b <= 'z', b >= '0' && b <= '9':
			builder.WriteByte(b)
		case b == '-', b == '_', b == '.', b == '!', b == '~', b == '*', b == '\'', b == '(', b == ')':
			builder.WriteByte(b)
		default:
			const hexDigits = "0123456789ABCDEF"
			builder.WriteByte('%')
			builder.WriteByte(hexDigits[b>>4])
			builder.WriteByte(hexDigits[b&0x0f])
		}
	}
	return builder.String()
}
