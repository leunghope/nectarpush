package me

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/auth"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
)

// purposeChangeEmail tags the EmailCode rows issued by this module
// (auth.service.ts `purpose: 'change_email'`).
const purposeChangeEmail = "change_email"

// emailCodeTTL matches `Date.now() + 10 * 60 * 1000` in auth.service.ts.
const emailCodeTTL = 10 * time.Minute

// RequestEmailChange implements POST /api/me/email/verification
// (me.service.ts requestEmailChange).
//
// The endpoint never fails because SMTP is missing: it answers 200 with
// sent=false and a hint, so the web app can still save an address it cannot
// verify. Only a duplicate or unusable address is an error.
func (s *Service) RequestEmailChange(ctx context.Context, userID int64, email string) (EmailChangeResult, error) {
	if err := ValidateEmailChange(email); err != nil {
		return EmailChangeResult{}, err
	}
	row, err := s.activeUser(ctx, userID)
	if err != nil {
		return EmailChangeResult{}, err
	}
	nextEmail := normalizeEmail(&email)
	if nextEmail == nil {
		return EmailChangeResult{}, newError(CodeValidationFailed, msgEmailRequired)
	}
	if row.Email.Valid && *nextEmail == row.Email.String {
		return EmailChangeResult{Sent: false, Required: false, Message: msgEmailUnchanged}, nil
	}
	_, err = s.q.GetUserByEmailExcludingID(ctx, db.GetUserByEmailExcludingIDParams{
		Email: *nextEmail,
		ID:    userID,
	})
	if err == nil {
		return EmailChangeResult{}, newError(CodeDuplicateName, msgEmailTaken)
	}
	if !isNoRows(err) {
		return EmailChangeResult{}, err
	}
	settings, err := s.settings(ctx)
	if err != nil {
		return EmailChangeResult{}, err
	}
	if !smtpReady(settings) {
		return EmailChangeResult{Sent: false, Required: false, Message: msgSMTPNotReadyForChange}, nil
	}
	if err := s.sendEmailChangeCode(ctx, settings, *nextEmail); err != nil {
		return EmailChangeResult{}, err
	}
	return EmailChangeResult{Sent: true, Required: true, Message: msgVerificationCodeSent}, nil
}

// sendEmailChangeCode mirrors AuthService.sendEmailChangeCode: write the code
// row, then mail it. The row is written before the send, exactly like Node, so
// a transport failure leaves a usable code behind.
func (s *Service) sendEmailChangeCode(ctx context.Context, settings oauth.Settings, email string) error {
	code, err := s.verificationCode()
	if err != nil {
		return err
	}
	now := s.now()
	if _, err := s.q.CreateEmailCode(ctx, db.CreateEmailCodeParams{
		Email:     email,
		Code:      code,
		Purpose:   purposeChangeEmail,
		ExpiresAt: now.Add(emailCodeTTL).UnixMilli(),
		CreatedAt: now.UnixMilli(),
	}); err != nil {
		return err
	}
	return s.sendEmail(ctx, settings, email, mailSubjectChangeEmail, fmt.Sprintf(mailBodyChangeEmailFormat, code))
}

// consumeEmailCode mirrors AuthService.consumeEmailCode: the newest unused row
// for (email, purpose) must exist, carry the same code and still be valid.
func (s *Service) consumeEmailCode(ctx context.Context, email, code, purpose string) error {
	claimed, err := auth.ClaimEmailCode(ctx, s.q, email, code, purpose, s.nowMillis)
	if err != nil {
		return err
	}
	if !claimed {
		return newError(CodeValidationFailed, msgInvalidCode)
	}
	return nil
}

// sendEmail mirrors auth.service.ts sendEmail for this module's only message.
func (s *Service) sendEmail(ctx context.Context, settings oauth.Settings, to, subject, text string) error {
	smtp := smtpConfig(settings)
	if smtp.Host == "" {
		return newError(CodeSMTPNotConfigured, msgSMTPNotConfigured)
	}
	mailer := s.cfg.Mailer
	if mailer == nil {
		mailer = auth.SMTPSender{}
	}
	if err := mailer.Send(ctx, smtp, auth.Mail{To: to, Subject: subject, Text: text}); err != nil {
		return newError(CodeSMTPNotConfigured, auth.EmailSendFailed)
	}
	return nil
}

// verificationCode returns six digits without a leading zero.
func (s *Service) verificationCode() (string, error) {
	var buf [8]byte
	if _, err := io.ReadFull(s.cfg.Rand, buf[:]); err != nil {
		return "", err
	}
	value := 100000 + binary.BigEndian.Uint64(buf[:])%900000
	return fmt.Sprintf("%06d", value), nil
}
