// Package auth implements the authentication module of the Go API: password
// login, registration, logout, email verification codes and password reset.
//
// It is a line-by-line port of apps/api/src/modules/auth/auth.service.ts and of
// the six handlers in auth.controller.ts (register/login/logout/verification/
// reset-request/reset-confirm). The OAuth endpoints of the same controller are
// out of scope here — they are the oauth handlers' business.
//
// Where docs/go-migration-exec/stage-3.md disagrees with the TypeScript source,
// the source wins (both cases are recorded in
// docs/qa-evidence/go-migration/t3.2-run.txt):
//
//   - the task card expects 401 INVALID_CREDENTIALS for a failed login; the
//     source throws ApiError('UNAUTHORIZED', '用户名或密码错误'), i.e. 401
//     UNAUTHORIZED, and deliberately does not distinguish an unknown user from
//     a wrong password (an unknown username never leaks a different code).
//   - the OpenAPI LoginRequest schema declares password minLength 8; the Zod
//     schema in auth.controller.ts is z.string().min(1).max(20), so a
//     three-character password passes validation and the service answers 401.
//
// The module owns business rules only. Cookie serialisation, the
// mustChangePassword gate, rate limiting and the response envelope stay in
// internal/http (T2.2/T2.4/T2.5) and are reused unchanged; the handler layer
// injects the scrypt password helpers from that package because the module
// cannot import it back (import cycle).
package auth

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Error codes this module emits. They are the values of the shared enum in
// internal/http/errors.go; StatusForCode reproduces its status table so the
// module does not depend on package http.
const (
	CodeValidationFailed   = "VALIDATION_FAILED"
	CodeUnauthorized       = "UNAUTHORIZED"
	CodeForbidden          = "FORBIDDEN"
	CodeUserDisabled       = "USER_DISABLED"
	CodeUserNotFound       = "USER_NOT_FOUND"
	CodeDuplicateName      = "DUPLICATE_NAME"
	CodeSMTPNotConfigured  = "SMTP_NOT_CONFIGURED"
	CodeInternalError      = "INTERNAL_ERROR"
	CodePasswordChangeReqr = "PASSWORD_CHANGE_REQUIRED"
)

// statusByCode mirrors STATUS_BY_CODE (apps/api/src/common/errors.ts) for the
// codes this module can emit; internal/modules/auth/status_test.go asserts the
// table stays identical to internal/http's.
var statusByCode = map[string]int{
	CodeValidationFailed:   422,
	CodeUnauthorized:       401,
	CodeForbidden:          403,
	CodeUserDisabled:       403,
	CodeUserNotFound:       404,
	CodeDuplicateName:      422,
	CodeSMTPNotConfigured:  422,
	CodeInternalError:      500,
	CodePasswordChangeReqr: 403,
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

// Chinese texts the Node service returns verbatim. They are part of the
// contract (apps/api/test/contract.e2e.spec.ts asserts them), so they live in
// one place instead of being inlined at each call site.
const (
	msgInvalidCredentials    = "用户名或密码错误"
	msgRegisterDisabled      = "管理员已关闭注册"
	msgPasswordLoginDisabled = "管理员已关闭密码登录"
	msgUserDisabled          = "用户已被封禁"
	msgDuplicateUsername     = "用户名已存在"
	msgDuplicateEmail        = "邮箱已被绑定"
	msgDuplicateAny          = "用户名或邮箱已被占用（含已删除账号）"
	msgEmailRequired         = "开启邮箱验证后必须填写邮箱"
	msgVerificationRequired  = "请填写邮箱验证码"
	msgInvalidCode           = "验证码无效或已过期"
	msgInvalidResetToken     = "重置链接无效或已过期"
	msgPasswordMismatch      = "两次输入的新密码不一致"
	msgUserNotFound          = "用户不存在"
	msgEmailVerifyDisabled   = "管理员未开启邮箱验证"
	msgSMTPNotConfigured     = "邮件服务未配置"
	msgTurnstileRequired     = "请完成人机验证"
	msgTurnstileFailed       = "人机验证失败，请重试"
)

// LoginResult is what POST /api/auth/login puts in `data`:
// {user: <view>, must_change_password: bool} (auth.service.ts login return).
type LoginResult struct {
	User               UserView `json:"user"`
	MustChangePassword bool     `json:"must_change_password"`
}

// LoginInput is the validated POST /api/auth/login body.
type LoginInput struct {
	Username string
	Password string
}

// RegisterInput is the validated POST /api/auth/register body. Optional fields
// stay pointers so an absent key is distinguishable from an empty one.
type RegisterInput struct {
	Username         string
	Password         string
	DisplayName      *string
	Email            *string
	VerificationCode *string
	TurnstileToken   *string
}

// ConfirmResetInput is the validated POST /api/auth/reset-confirm body.
type ConfirmResetInput struct {
	Email              string
	Token              string
	NewPassword        string
	NewPasswordConfirm string
}

// Config carries the collaborators the HTTP layer injects. Every field has a
// production default except the two scrypt helpers, which internal/http owns
// (T2.3) and the module cannot import back without an import cycle — the same
// wiring push.Config uses for Decrypt.
type Config struct {
	// HashPassword stores a password as "saltHex.hashHex" (scrypt N=16384,
	// r=8, p=1, keyLen=64). Required.
	HashPassword func(password string) (string, error)
	// VerifyPassword checks a password against a stored hash. Required.
	VerifyPassword func(password, stored string) (bool, error)
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Rand is the entropy source for verification codes and reset tokens; nil
	// means crypto/rand.Reader.
	Rand io.Reader
	// Mailer sends the verification and reset emails; nil means SMTPSender.
	Mailer Mailer
	// Turnstile verifies Cloudflare captcha tokens; nil means HTTPTurnstile.
	Turnstile TurnstileVerifier
	// Logger receives the warnings Node logs (reset-mail failures, turnstile
	// failures). nil discards them.
	Logger Logger
}

// Logger is the small logging surface the module needs (slog.Logger satisfies
// it structurally).
type Logger interface {
	// Warn reports a recoverable problem; Node uses console warnings here.
	Warn(msg string)
}

// Service implements the auth module for one request. It holds no state worth
// caching, so the HTTP layer builds one per request (see handlers_push.go
// for the same pattern).
type Service struct {
	db  *sql.DB
	q   db.Querier
	cfg Config
}

// New returns a Service bound to database. A nil database keeps the service
// constructible for tests that only exercise validation.
func New(database *sql.DB, cfg Config) *Service {
	service := &Service{db: database, cfg: cfg}
	if database != nil {
		service.q = db.ForDB(database)
	}
	if service.cfg.Now == nil {
		service.cfg.Now = time.Now
	}
	if service.cfg.Rand == nil {
		service.cfg.Rand = rand.Reader
	}
	if service.cfg.Mailer == nil {
		service.cfg.Mailer = SMTPSender{}
	}
	if service.cfg.Turnstile == nil {
		service.cfg.Turnstile = HTTPTurnstile{}
	}
	return service
}

// now is the injected clock.
func (s *Service) now() time.Time {
	return s.cfg.Now()
}

// nowMillis is the clock in the unit the database stores (Unix milliseconds).
func (s *Service) nowMillis() int64 {
	return s.now().UnixMilli()
}

// randomHex is randomToken(bytes): hex of n random bytes (Node's
// crypto.randomBytes(n).toString('hex')).
func (s *Service) randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(s.cfg.Rand, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// verificationCode returns six digits without a leading zero.
func (s *Service) verificationCode() (string, error) {
	var buf [4]byte
	if _, err := io.ReadFull(s.cfg.Rand, buf[:]); err != nil {
		return "", err
	}
	value := uint32(buf[0])<<24 | uint32(buf[1])<<16 | uint32(buf[2])<<8 | uint32(buf[3])
	return fmt.Sprintf("%06d", 100000+int(value%900000)), nil
}

// warn logs a warning through the injected logger, if any.
func (s *Service) warn(message string) {
	if s.cfg.Logger != nil {
		s.cfg.Logger.Warn(message)
	}
}

// isUniqueViolation mirrors isUniqueViolation() (Prisma P2002) for SQLite:
// modernc.org/sqlite reports "constraint failed: UNIQUE constraint failed:
// User.username (2067)". Node collapses every unique hit on User to
// DUPLICATE_NAME, including soft-deleted rows that still occupy the index
// (Q-06).
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// isNoRows reports sql.ErrNoRows so callers can branch without importing
// database/sql twice.
func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

// Response messages the controllers return for the message-only envelope
// (auth.controller.ts). They live in the module so the HTTP layer never
// hard-codes a string the port is supposed to own.
const (
	// MessageRegistered is POST /api/auth/register.
	MessageRegistered = "注册成功"
	// MessageVerificationSent is POST /api/auth/verification.
	MessageVerificationSent = "验证码已发送"
	// MessageResetRequested is POST /api/auth/reset-request; it is worded so a
	// registered and an unregistered address answer identically (Q-04).
	MessageResetRequested = "若邮箱已注册，重置邮件已发送"
	// MessagePasswordReset is POST /api/auth/reset-confirm.
	MessagePasswordReset = "密码已重置"
)
