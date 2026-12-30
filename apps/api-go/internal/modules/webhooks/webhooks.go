// Package webhooks implements the webhook surface of the Go API (T3.8): the
// session-scoped CRUD under /api/webhooks and the public trigger
// POST /webhook/{name}.
//
// The reference implementation is the NestJS module
// apps/api/src/modules/webhooks/ (controller, service, rules). The trigger is
// deliberately thin: it resolves the webhook, applies the extract/construct
// rules and then hands the message to internal/modules/push's DeliveryService,
// so authorization, fan-out, message persistence and SSE stay defined in a
// single place. Chinese copy is copied from the Node source rather than
// paraphrased, because the contract publishes it byte for byte.
//
// Two behaviours of the Node module are easy to get wrong and are pinned by
// tests here:
//
//   - The trigger looks the webhook up by its 32 hex character `link`, not by
//     its user-facing `name`.
//   - The trigger performs no token check. The user/channel access-token gate
//     lives in push.Service.Push; webhooks.service.trigger calls
//     DeliveryService.send directly and therefore inherits delivery semantics
//     (target resolution, disabled channels, persistence) but not the gate.
package webhooks

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// Business error codes this module can produce (apps/api/src/common/errors.ts).
// Codes owned by the push module (CHANNEL_NOT_FOUND, CHANNEL_DISABLED,
// USER_NOT_FOUND, ...) arrive through push.Error and are re-wrapped unchanged.
const (
	// CodeWebhookNotFound: 404, "Webhook 不存在".
	CodeWebhookNotFound = "WEBHOOK_NOT_FOUND"
	// CodeWebhookDisabled: 403, "Webhook 已被禁用".
	CodeWebhookDisabled = "WEBHOOK_DISABLED"
	// CodeChannelNotFound: 404, "无效的渠道名称：<name>".
	CodeChannelNotFound = "CHANNEL_NOT_FOUND"
	// CodeDuplicateName: 422, "名称已存在".
	CodeDuplicateName = "DUPLICATE_NAME"
	// CodeUserNotFound: 404, "用户不存在" (owner soft-deleted).
	CodeUserNotFound = "USER_NOT_FOUND"
	// CodeValidationFailed: 422, the Zod pipe envelope.
	CodeValidationFailed = "VALIDATION_FAILED"
)

// Error is the module's business error: a contract code plus the exact Chinese
// text Node throws. The HTTP layer renders {success:false,message,code} and
// derives the status from the code, so the module never imports internal/http
// (which would be an import cycle: handlers_webhooks.go imports this
// package).
type Error struct {
	// Code is the contract error code, e.g. "WEBHOOK_NOT_FOUND".
	Code string
	// Message is the user-facing text, byte-identical to Node's ApiError.
	Message string
	// Details carries the Zod issues array when Code is VALIDATION_FAILED.
	Details any
}

// Error implements the error interface.
func (e *Error) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

// newError builds a business error without a details payload.
func newError(code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// newErrorWithDetails builds a business error that carries a details payload.
func newErrorWithDetails(code, message string, details any) *Error {
	return &Error{Code: code, Message: message, Details: details}
}

// AsError extracts a *Error from err, reporting whether err is a business error.
func AsError(err error) (*Error, bool) {
	var target *Error
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

// WebhookNotFound exposes the not-found error to the HTTP layer, which needs it
// for the ParseIdPipe-equivalent rejection (id below 1 or above
// Number.MAX_SAFE_INTEGER) before any query runs.
func WebhookNotFound() *Error {
	return webhookNotFound()
}

// webhookNotFound mirrors `new ApiError('WEBHOOK_NOT_FOUND','Webhook 不存在')`.
func webhookNotFound() *Error {
	return newError(CodeWebhookNotFound, "Webhook 不存在")
}

// webhookDisabled mirrors `new ApiError('WEBHOOK_DISABLED','Webhook 已被禁用')`.
func webhookDisabled() *Error {
	return newError(CodeWebhookDisabled, "Webhook 已被禁用")
}

// duplicateName mirrors `new ApiError('DUPLICATE_NAME','名称已存在')`.
func duplicateName() *Error {
	return newError(CodeDuplicateName, "名称已存在")
}

// userNotFound mirrors `new ApiError('USER_NOT_FOUND','用户不存在')`.
func userNotFound() *Error {
	return newError(CodeUserNotFound, "用户不存在")
}

// channelNotFound mirrors the webhook module's own assertTargetChannel throw:
// `new ApiError('CHANNEL_NOT_FOUND', '无效的渠道名称：' + name)`.
func channelNotFound(name string) *Error {
	return newError(CodeChannelNotFound, "无效的渠道名称："+name)
}

// isNoRows reports whether err is sql.ErrNoRows — the module's "not found".
func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

// Delivery is the slice of push.DeliveryService the trigger needs. Keeping the
// interface narrow makes the trigger testable without a database-backed
// delivery and documents exactly which push entry point is reused.
//
// *push.DeliveryService satisfies it; the webhook module never re-implements
// target resolution, persistence or the SSE broadcasts.
type Delivery interface {
	Send(ctx context.Context, params push.SendParams) (push.SendOutcome, error)
}

// Config is the module's dependency set. Every field is optional except
// Delivery, which the trigger needs; a nil Delivery yields a 500 rather than a
// panic so a mis-wired server still answers in the contract envelope.
type Config struct {
	// Delivery is the push delivery service the trigger reuses.
	Delivery Delivery
	// Options pins the Option snapshot. When nil the service loads it per
	// request, which is what the HTTP layer does.
	Options *push.Options
	// PublicBaseURL is the configured public base (env PUBLIC_BASE_URL).
	PublicBaseURL string
	// Port is the process port used by the trigger_url fallback.
	Port string
}

// Service implements the webhooks module.
type Service struct {
	db            *sql.DB
	q             db.Querier
	delivery      Delivery
	options       *push.Options
	publicBaseURL string
	port          string
	now           func() int64
}

// New builds the service. Port falls back to 3000 like
// `process.env.PORT || '3000'` in the Node view mapper.
func New(database *sql.DB, cfg Config) *Service {
	port := cfg.Port
	if port == "" {
		port = "3000"
	}
	return &Service{
		db:            database,
		q:             db.ForDB(database),
		delivery:      cfg.Delivery,
		options:       cfg.Options,
		publicBaseURL: cfg.PublicBaseURL,
		port:          port,
		now:           func() int64 { return time.Now().UnixMilli() },
	}
}

// optionsFor returns the Option snapshot the view needs (ServerAddress lived
// behind the options module in Node). Tests inject Config.Options.
func (s *Service) optionsFor(ctx context.Context) (push.Options, error) {
	if s.options != nil {
		return *s.options, nil
	}
	return push.LoadOptions(ctx, s.q)
}

// randomToken mirrors `randomToken(16)` from apps/api/src/common/crypto.ts: 16
// random bytes rendered as 32 lowercase hex characters. It is the webhook link.
func randomToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
