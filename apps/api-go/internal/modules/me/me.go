// Package me implements the "me" module of the Go API: the self-service
// surface of the signed-in user — profile, password, global push token, push
// settings, the security overview, the mailbox-change verification code and
// the OAuth bindings.
//
// It is a port of apps/api/src/modules/me/me.service.ts and of the ten
// handlers in me.controller.ts (GET/PATCH/DELETE /api/me, security, email
// verification, oauth start/unbind, token, GET/PATCH push). Where the task card
// and the TypeScript source disagree, the source wins.
//
// The module owns business rules only. Session cookies, the mustChangePassword
// gate, rate limiting and the response envelope stay in internal/http (T2.2/
// T2.4/T2.5) and are reused unchanged; the handler layer injects the scrypt and
// AES helpers from that package because the module cannot import it back
// (import cycle). Option reads go through internal/modules/oauth, whose
// LoadSettings reproduces OptionsService.get/getBool exactly, so SMTP and OAuth
// behaviour cannot drift between the two modules.
//
// Two Node behaviours are deliberately not reproduced because the generated
// request structs cannot express them (documented in
// docs/qa-evidence/go-migration/t3.7-run.txt):
//
//   - MeUpdateRequest.email and .default_channel are plain *string in
//     api/openapi.gen.go, so an absent key and an explicit null both decode to
//     nil. Node treats absent as "leave unchanged" and null as "clear"; Go
//     treats nil as "leave unchanged". An empty string still clears the
//     email, which is what the web app sends (MePage.tsx).
//   - PATCH /api/me/push is unaffected: Node's `body.default_channel ?? null`
//     maps absent and null to the same value, i.e. nil clears here too.
package me

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/auth"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
)

// Error codes this module emits. They are the values of the shared enum in
// internal/http/errors.go; StatusForCode reproduces its status table so the
// module does not depend on package http.
const (
	CodeValidationFailed      = "VALIDATION_FAILED"
	CodeUnauthorized          = "UNAUTHORIZED"
	CodeForbidden             = "FORBIDDEN"
	CodeUserNotFound          = "USER_NOT_FOUND"
	CodeDuplicateName         = "DUPLICATE_NAME"
	CodeChannelNotFound       = "CHANNEL_NOT_FOUND"
	CodeSMTPNotConfigured     = "SMTP_NOT_CONFIGURED"
	CodeInternalError         = "INTERNAL_ERROR"
	CodeOAuthProviderNotReady = "OAUTH_PROVIDER_NOT_CONFIGURED"
)

// statusByCode mirrors STATUS_BY_CODE (apps/api/src/common/errors.ts) for the
// codes this module can emit.
var statusByCode = map[string]int{
	CodeValidationFailed:      422,
	CodeUnauthorized:          401,
	CodeForbidden:             403,
	CodeUserNotFound:          404,
	CodeDuplicateName:         422,
	CodeChannelNotFound:       404,
	CodeSMTPNotConfigured:     422,
	CodeInternalError:         500,
	CodeOAuthProviderNotReady: 403,
}

// StatusForCode returns the HTTP status Node's ApiError would carry for code.
func StatusForCode(code string) int {
	if status, ok := statusByCode[code]; ok {
		return status
	}
	return 500
}

// Detail is one Zod issue, rendered as {"field","message"} by the
// UnifiedExceptionFilter (apps/api/src/common/zod.pipe.ts).
type Detail struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Error is a business failure. The HTTP layer renders it as
// {success:false, message, code[, details]} with Status.
type Error struct {
	Code    string
	Message string
	Status  int
	Details []Detail
}

// Error implements error.
func (e *Error) Error() string {
	return e.Code + ": " + e.Message
}

// AsError reports whether err is a business failure and returns it.
func AsError(err error) (*Error, bool) {
	var target *Error
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

// newError builds a business failure with the status from the shared table.
func newError(code, message string) *Error {
	return &Error{Code: code, Message: message, Status: StatusForCode(code)}
}

// newValidationError mirrors ZodValidationPipe: the message joins every issue as
// "参数校验失败：<field> <message>；..." and the issues are echoed in details.
func newValidationError(details []Detail) *Error {
	parts := make([]string, 0, len(details))
	for _, detail := range details {
		parts = append(parts, detail.Field+" "+detail.Message)
	}
	return &Error{
		Code:    CodeValidationFailed,
		Message: "参数校验失败：" + strings.Join(parts, "；"),
		Status:  StatusForCode(CodeValidationFailed),
		Details: details,
	}
}

// Logger is the minimal logging surface the module needs (auth.Logger shape).
type Logger interface {
	Warn(msg string)
}

// Config injects everything the module cannot own: the scrypt password helpers
// and the AES token cipher live in internal/http, the mailer is swapped in tests.
type Config struct {
	HashPassword   func(password string) (string, error)
	VerifyPassword func(password, stored string) (bool, error)
	Encrypt        func(plaintext string) (string, error)
	Decrypt        func(ciphertext string) (string, error)
	Now            func() time.Time
	Rand           io.Reader
	Mailer         auth.Mailer
	Logger         Logger
}

// Service implements the me endpoints.
type Service struct {
	database *sql.DB
	q        db.Querier
	oauth    *oauth.Service
	cfg      Config
}

// New builds a Service. database may be nil only for handlers that fail before
// touching it (the HTTP layer answers 500 through the driver in that case).
func New(database *sql.DB, cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Rand == nil {
		cfg.Rand = rand.Reader
	}
	return &Service{
		database: database,
		q:        db.ForDB(database),
		oauth:    oauth.New(database),
		cfg:      cfg,
	}
}

// now returns the configured clock's current time.
func (s *Service) now() time.Time {
	return s.cfg.Now()
}

// nowMillis returns Unix milliseconds, the storage unit of every timestamp.
func (s *Service) nowMillis() int64 {
	return s.cfg.Now().UnixMilli()
}

// randomHex mirrors crypto.ts randomToken: n random bytes, hex encoded.
func (s *Service) randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(s.cfg.Rand, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// warn logs a non-fatal problem when a logger is configured.
func (s *Service) warn(message string) {
	if s.cfg.Logger != nil {
		s.cfg.Logger.Warn(message)
	}
}

// normalizeEmail mirrors me.service.ts normalizeEmail: trim, lower-case, and
// map the empty result to nil (Node's `null`).
func normalizeEmail(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.ToLower(strings.TrimSpace(*value))
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// emailMatches reports `nextEmail === (row.email ?? null)`: both nil, or both
// non-nil and equal. A stored empty string is a value, not null, matching Prisma.
func emailMatches(nextEmail *string, column sql.NullString) bool {
	if !column.Valid {
		return nextEmail == nil
	}
	return nextEmail != nil && *nextEmail == column.String
}

// nullString converts an optional string into the sql.NullString the queries take.
func nullString(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *value, Valid: true}
}

// isNoRows reports whether err is sql.ErrNoRows.
func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

// settings loads the Option table the way OptionsService.get resolves it.
func (s *Service) settings(ctx context.Context) (oauth.Settings, error) {
	settings, err := s.oauth.LoadSettings(ctx)
	if err != nil {
		return oauth.Settings{}, err
	}
	return settings, nil
}

// smtpReady mirrors OptionsService.smtpReady: host and account both configured.
func smtpReady(settings oauth.Settings) bool {
	return settings.Get("SMTPServer") != "" && settings.Get("SMTPAccount") != ""
}

// smtpConfig mirrors OptionsService.applySmtp: the port falls back to 465.
func smtpConfig(settings oauth.Settings) auth.SMTPConfig {
	return auth.SMTPConfig{
		Host:    settings.Get("SMTPServer"),
		Port:    parseSMTPPort(settings.Get("SMTPPort")),
		Account: settings.Get("SMTPAccount"),
		Token:   settings.Get("SMTPToken"),
	}
}

// smtpDefaultPort is Nodemailer's implicit-TLS port used when SMTPPort is unset.
const smtpDefaultPort = 465

// parseSMTPPort mirrors `Number(value) || 465`: a blank, non-numeric or
// non-positive value falls back to the default.
func parseSMTPPort(value string) int {
	number, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || number <= 0 {
		return smtpDefaultPort
	}
	return number
}

// compile-time assertion that Error is an error.
var _ error = (*Error)(nil)
