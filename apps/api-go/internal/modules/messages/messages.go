// Package messages implements the ten console/public message endpoints
// (T3.3): list, send, clear-all, get, update, delete, resend, retry, public
// detail and public status.
//
// Authority is the NestJS pair
// apps/api/src/modules/messages/messages.controller.ts (HTTP shape, Zod
// validation, ownership) and apps/api/src/modules/messages/messages.service.ts
// (Prisma queries and view objects), together with the delivery core
// apps/api/src/modules/push/delivery.service.ts.
//
// Delivery is deliberately NOT reimplemented here: Send/Resend delegate to
// push.DeliveryService.Send (which persists the Message row, fans out serially,
// aggregates the status and emits the realtime events), and Retry reuses
// push.DeliveryService.DeliverAll for the adapter call while this package owns
// the MessageDelivery row lifecycle, exactly like Node's retryDeliveries.
//
// Everything HTTP-shaped (envelope, status code, query/body binding) lives in
// internal/http/handlers_messages.go; this package returns *Error values
// carrying the exact code/message/status Node produces.
package messages

import (
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// maxSafeID is Number.MAX_SAFE_INTEGER, the upper bound safeId enforces
// (apps/api/src/common/params.ts:12-16). Anything larger is a 404, never a 500.
const maxSafeID = 1<<53 - 1

// Error is the module's business error, mirroring push.Error so the HTTP layer
// can render {success:false,message,code} without this package importing
// internal/http (which imports it back).
type Error struct {
	// Code is the contract error code, e.g. "NOT_FOUND".
	Code string
	// Message is the user-facing text, byte-identical to Node's ApiError.
	Message string
	// Status is the HTTP status Node assigns to Code.
	Status int
	// Details is the optional per-field list Node's ZodValidationPipe passes as
	// the third ApiError argument; the JSON error envelope renders it as
	// "details":[{"field":…,"message":…}]. Only schema validation fills it.
	Details []FieldIssue
}

// Error implements the error interface.
func (e *Error) Error() string { return e.Message }

// FieldIssue is one entry of the error envelope's details array. The JSON tags
// match apps/api/src/common/zod.pipe.ts, which publishes
// `{field: issue.path.join('.') || '(body)', message: issue.message}`.
type FieldIssue struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Business error codes this module can produce.
const (
	// CodeNotFound: 404, "消息不存在".
	CodeNotFound = "NOT_FOUND"
	// CodeValidationFailed: 422, every Zod / param-pipe failure.
	CodeValidationFailed = "VALIDATION_FAILED"
	// CodeForbidden: 403, clear-all by a non-root actor.
	CodeForbidden = "FORBIDDEN"
	// CodeUserNotFound: 404, "用户不存在" (resend/retry of an orphaned owner).
	CodeUserNotFound = "USER_NOT_FOUND"
)

// newMessageNotFound mirrors `new ApiError('NOT_FOUND','消息不存在')`.
func newMessageNotFound() *Error {
	return &Error{Code: CodeNotFound, Message: "消息不存在", Status: 404}
}

// NotFound returns the 404 "消息不存在" business error. The HTTP layer needs it
// before reaching the service because a malformed {id} path param answers 404
// (Node's ParseIdPipe), not 400.
func NotFound() *Error {
	return newMessageNotFound()
}

// newValidation mirrors `new ApiError('VALIDATION_FAILED', text)`.
func newValidation(text string) *Error {
	return &Error{Code: CodeValidationFailed, Message: text, Status: 422}
}

// newValidationWithDetails mirrors the three-argument form the Zod pipe uses:
// the joined message plus the per-field details array.
func newValidationWithDetails(text string, details []FieldIssue) *Error {
	return &Error{Code: CodeValidationFailed, Message: text, Status: 422, Details: details}
}

// newForbidden mirrors `new ApiError('FORBIDDEN', text)`.
func newForbidden(text string) *Error {
	return &Error{Code: CodeForbidden, Message: text, Status: 403}
}

// newUserNotFound mirrors `new ApiError('USER_NOT_FOUND','用户不存在')`.
func newUserNotFound() *Error {
	return &Error{Code: CodeUserNotFound, Message: "用户不存在", Status: 404}
}

// AsError extracts a business error from err. The HTTP layer mirrors this with
// the same two-step (messages, then push) check via convertPushError below.
func AsError(err error) (*Error, bool) {
	var target *Error
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

// convertPushError re-wraps a push.Error as a messages.Error so callers only
// ever have one business-error type to render. Non-push errors pass through
// unchanged and become a 500 INTERNAL_ERROR at the HTTP boundary, which is what
// Node's exception filter does for an unexpected Prisma failure.
func convertPushError(err error) error {
	if pushErr, ok := push.AsError(err); ok {
		return &Error{Code: pushErr.Code, Message: pushErr.Message, Status: pushErr.Status}
	}
	return err
}

// Actor is the subset of the session user these endpoints need. internal/http's
// Actor is converted at the boundary (this package must not import it).
type Actor struct {
	ID                     int64
	Username               string
	Role                   string
	AllowSendEmailToOthers bool
	AllowSaveMessage       bool
}

// Config wires the collaborators that must not be imported directly.
//
// Decrypt is internal/http's Decrypt (AES-256-GCM). Registry and Hub are
// optional test seams: production leaves them nil to get the default adapter
// set (email + none) and the process-wide realtime hub.
type Config struct {
	Async              *sync.WaitGroup
	ConsumeEmailOthers func(int64) (int, bool)
	Decrypt            push.Decrypter
	Registry           channels.Registry
	Hub                *realtime.Hub
}

// Broadcaster receives the realtime events this module emits itself (the
// delivery.updated broadcast after an in-place retry). *realtime.Hub is the
// production implementation; tests inject a recorder, mirroring
// push.DeliveryService.WithBroadcaster.
type Broadcaster interface {
	BroadcastTo(userID int64, event string, data any)
}

// Service implements the messages endpoints.
type Service struct {
	push        *push.Service
	queries     db.Querier
	delivery    *push.DeliveryService
	broadcaster Broadcaster
}

// New builds the messages service on top of the shared push delivery core.
func New(database *sql.DB, cfg Config) *Service {
	pushService := push.New(database, push.Config{
		Async:              cfg.Async,
		ConsumeEmailOthers: cfg.ConsumeEmailOthers,
		Decrypt:            cfg.Decrypt,
		Registry:           cfg.Registry,
		Hub:                cfg.Hub,
	})
	hub := cfg.Hub
	if hub == nil {
		hub = realtime.Default()
	}
	return &Service{
		queries:     db.ForDB(database),
		delivery:    pushService.Delivery(),
		push:        pushService,
		broadcaster: hub,
	}
}

// WithBroadcaster swaps the realtime sink. Tests use it to assert the
// delivery.updated event Retry emits; production keeps the hub.
func (s *Service) WithBroadcaster(broadcaster Broadcaster) *Service {
	if broadcaster != nil {
		s.broadcaster = broadcaster
	}
	return s
}

// Queries exposes the sqlc handle for tests and for the HTTP layer when it
// needs a cheap existence check.
func (s *Service) Queries() db.Querier { return s.queries }

// Summary is the list item shape (messages.service.ts summary()).
type Summary struct {
	ID          int64   `json:"id"`
	UUID        string  `json:"uuid"`
	Title       *string `json:"title"`
	ChannelName string  `json:"channel_name"`
	ChannelType string  `json:"channel_type"`
	To          *string `json:"to"`
	Status      string  `json:"status"`
	CreatedAt   string  `json:"created_at"`
}

// Delivery is one MessageDelivery row (messages.service.ts detailView()).
type Delivery struct {
	ID          int64   `json:"id"`
	ChannelID   *int64  `json:"channel_id"`
	ChannelName string  `json:"channel_name"`
	Status      string  `json:"status"`
	LatencyMS   *int64  `json:"latency_ms"`
	Error       *string `json:"error"`
	CreatedAt   string  `json:"created_at"`
}

// Detail is the full message view (messages.service.ts detailView()). It is
// also what POST /api/messages/{id}/retry returns.
type Detail struct {
	ID          int64      `json:"id"`
	UUID        string     `json:"uuid"`
	Title       *string    `json:"title"`
	Description *string    `json:"description"`
	Content     *string    `json:"content"`
	URL         *string    `json:"url"`
	ChannelName string     `json:"channel_name"`
	ChannelType string     `json:"channel_type"`
	To          *string    `json:"to"`
	RenderMode  string     `json:"render_mode"`
	Status      string     `json:"status"`
	CreatedAt   string     `json:"created_at"`
	Deliveries  []Delivery `json:"deliveries"`
}

// Public is the trimmed public view (messages.service.ts publicByUuid()): it
// deliberately carries no id, owner, channel, to or deliveries field.
type Public struct {
	UUID        string  `json:"uuid"`
	Title       *string `json:"title"`
	Description *string `json:"description"`
	Content     *string `json:"content"`
	URL         *string `json:"url"`
	RenderMode  string  `json:"render_mode"`
	Status      string  `json:"status"`
	CreatedAt   string  `json:"created_at"`
}

// StatusResult is the body of GET /api/messages/{uuid}/status.
type StatusResult struct {
	UUID   string `json:"uuid"`
	Status string `json:"status"`
}

// SendResult is the data block of the send/resend envelopes.
type SendResult struct {
	UUID   string `json:"uuid"`
	Status string `json:"status"`
}

// PageInfo is the pagination block; total_pages is Math.ceil(total/page_size)
// with total=0 producing 0 (messages.service.ts:62).
type PageInfo struct {
	Page       int `json:"page"`
	PageSize   int `json:"page_size"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

// ListResult is the body of GET /api/messages.
type ListResult struct {
	Items []Summary `json:"items"`
	Page  PageInfo  `json:"page"`
}

// isoTimestamp formats Unix milliseconds exactly like Node's
// Date.prototype.toISOString(): UTC, three fractional digits, trailing Z.
// api.MessageCreatedAt would marshal as RFC3339Nano instead, which drops the
// ".000" for whole seconds and would diff against Node on every row.
func isoTimestamp(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// stringPointer returns nil for a NULL column.
func stringPointer(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	out := value.String
	return &out
}

// truthyPointer mirrors Node's truthiness check on an optional string column
// (`row.title ? {title: row.title} : {}`): NULL and "" both drop the field.
func truthyPointer(value sql.NullString) *string {
	if !value.Valid || value.String == "" {
		return nil
	}
	out := value.String
	return &out
}

// int64Pointer returns nil for a NULL integer column.
func int64Pointer(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	out := value.Int64
	return &out
}

// normalizeRenderMode mirrors apps/api/src/common/render.ts: only code and raw
// survive, everything else (including absent) becomes markdown.
func normalizeRenderMode(mode *string) string {
	if mode != nil {
		switch *mode {
		case channels.RenderCode:
			return channels.RenderCode
		case channels.RenderRaw:
			return channels.RenderRaw
		}
	}
	return channels.RenderMarkdown
}

// SafeIDFromInt mirrors safeId for the already-parsed {id} path segment: the
// generated IdPath is an int, so the digit check happened during binding and
// only the range check (positive safe integer) is left. A failure answers 404
// "消息不存在" (ParseIdPipe('NOT_FOUND','消息不存在')), never a 500.
func SafeIDFromInt(value int) (int64, bool) {
	if value < 1 {
		return 0, false
	}
	parsed := int64(value)
	if parsed > maxSafeID {
		return 0, false
	}
	return parsed, true
}

// summaryOf mirrors messages.service.ts summary().
func summaryOf(row db.Message) Summary {
	return Summary{
		ID:          row.ID,
		UUID:        row.Uuid,
		Title:       stringPointer(row.Title),
		ChannelName: row.ChannelName,
		ChannelType: row.ChannelType,
		To:          stringPointer(row.To),
		Status:      row.Status,
		CreatedAt:   isoTimestamp(row.CreatedAt),
	}
}

// deliveryOf mirrors the delivery objects in messages.service.ts detailView().
func deliveryOf(row db.MessageDelivery) Delivery {
	return Delivery{
		ID:          row.ID,
		ChannelID:   int64Pointer(row.ChannelId),
		ChannelName: row.ChannelName,
		Status:      row.Status,
		LatencyMS:   int64Pointer(row.LatencyMs),
		Error:       stringPointer(row.Error),
		CreatedAt:   isoTimestamp(row.CreatedAt),
	}
}

// detailViewOf mirrors messages.service.ts detailView().
func detailViewOf(row db.Message, rows []db.MessageDelivery) Detail {
	deliveries := make([]Delivery, 0, len(rows))
	for _, delivery := range rows {
		deliveries = append(deliveries, deliveryOf(delivery))
	}
	return Detail{
		ID:          row.ID,
		UUID:        row.Uuid,
		Title:       stringPointer(row.Title),
		Description: stringPointer(row.Description),
		Content:     stringPointer(row.Content),
		URL:         stringPointer(row.Url),
		ChannelName: row.ChannelName,
		ChannelType: row.ChannelType,
		To:          stringPointer(row.To),
		RenderMode:  row.RenderMode,
		Status:      row.Status,
		CreatedAt:   isoTimestamp(row.CreatedAt),
		Deliveries:  deliveries,
	}
}

// publicViewOf mirrors messages.service.ts publicByUuid().
func publicViewOf(row db.Message) Public {
	return Public{
		UUID:        row.Uuid,
		Title:       stringPointer(row.Title),
		Description: stringPointer(row.Description),
		Content:     stringPointer(row.Content),
		URL:         stringPointer(row.Url),
		RenderMode:  row.RenderMode,
		Status:      row.Status,
		CreatedAt:   isoTimestamp(row.CreatedAt),
	}
}

// trimOr returns the trimmed value when it is non-empty, otherwise fallback
// (Node: `body.to?.trim() || body.channel`).
func trimOr(value *string, fallback string) string {
	if value == nil {
		return fallback
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return fallback
	}
	return trimmed
}
