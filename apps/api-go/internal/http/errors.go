package http

import (
	"errors"
	"fmt"
	"log/slog"
	stdhttp "net/http"
)

// ErrorCode mirrors the ErrorCode union of apps/api/src/common/errors.ts:4-30
// and the ErrorCode enum in docs/openapi.yaml. The string values are part of
// the wire contract: the frontend and the Playwright suite switch on them, so
// they must never be renamed.
type ErrorCode string

// The 26 contract error codes (apps/api/src/common/errors.ts:4-30).
const (
	CodeUnauthorized           ErrorCode = "UNAUTHORIZED"
	CodeTokenRequired          ErrorCode = "TOKEN_REQUIRED"
	CodeInvalidToken           ErrorCode = "INVALID_TOKEN"
	CodeForbidden              ErrorCode = "FORBIDDEN"
	CodeNotFound               ErrorCode = "NOT_FOUND"
	CodeUserNotFound           ErrorCode = "USER_NOT_FOUND"
	CodeUserDisabled           ErrorCode = "USER_DISABLED"
	CodePasswordChangeRequired ErrorCode = "PASSWORD_CHANGE_REQUIRED"
	CodeChannelNotFound        ErrorCode = "CHANNEL_NOT_FOUND"
	CodeChannelDisabled        ErrorCode = "CHANNEL_DISABLED"
	CodeChannelNameReserved    ErrorCode = "CHANNEL_NAME_RESERVED"
	CodeDuplicateName          ErrorCode = "DUPLICATE_NAME"
	CodeWebhookNotFound        ErrorCode = "WEBHOOK_NOT_FOUND"
	CodeWebhookDisabled        ErrorCode = "WEBHOOK_DISABLED"
	CodeValidationFailed       ErrorCode = "VALIDATION_FAILED"
	CodeAsyncNotAllowed        ErrorCode = "ASYNC_NOT_ALLOWED"
	CodeSMTPNotConfigured      ErrorCode = "SMTP_NOT_CONFIGURED"
	CodeClientNotConnected     ErrorCode = "CLIENT_NOT_CONNECTED"
	CodeOAuthProviderNotConfig ErrorCode = "OAUTH_PROVIDER_NOT_CONFIGURED"
	CodeOAuthAlreadyBound      ErrorCode = "OAUTH_ALREADY_BOUND"
	CodeOAuthDiscoveryFailed   ErrorCode = "OAUTH_DISCOVERY_FAILED"
	CodeOAuthBindingNotFound   ErrorCode = "OAUTH_BINDING_NOT_FOUND"
	CodeUpdateCheckFailed      ErrorCode = "UPDATE_CHECK_FAILED"
	CodeDependencyMissing      ErrorCode = "DEPENDENCY_MISSING"
	CodeRateLimited            ErrorCode = "RATE_LIMITED"
	CodeInternalError          ErrorCode = "INTERNAL_ERROR"
)

// statusByCode is the Go transcription of STATUS_BY_CODE
// (apps/api/src/common/errors.ts:32-59). It is table-driven on purpose: the
// table-driven test in errors_test.go asserts all 26 entries against a literal
// copy of the Node table, so a typo here fails the suite instead of shipping.
var statusByCode = map[ErrorCode]int{
	CodeUnauthorized:           stdhttp.StatusUnauthorized,        // 401
	CodeTokenRequired:          stdhttp.StatusUnauthorized,        // 401
	CodeInvalidToken:           stdhttp.StatusUnauthorized,        // 401
	CodeForbidden:              stdhttp.StatusForbidden,           // 403
	CodeNotFound:               stdhttp.StatusNotFound,            // 404
	CodeUserNotFound:           stdhttp.StatusNotFound,            // 404
	CodeUserDisabled:           stdhttp.StatusForbidden,           // 403
	CodePasswordChangeRequired: stdhttp.StatusForbidden,           // 403
	CodeChannelNotFound:        stdhttp.StatusNotFound,            // 404
	CodeChannelDisabled:        stdhttp.StatusForbidden,           // 403
	CodeChannelNameReserved:    stdhttp.StatusUnprocessableEntity, // 422
	CodeDuplicateName:          stdhttp.StatusUnprocessableEntity, // 422
	CodeWebhookNotFound:        stdhttp.StatusNotFound,            // 404
	CodeWebhookDisabled:        stdhttp.StatusForbidden,           // 403
	CodeValidationFailed:       stdhttp.StatusUnprocessableEntity, // 422
	CodeAsyncNotAllowed:        stdhttp.StatusUnprocessableEntity, // 422
	CodeSMTPNotConfigured:      stdhttp.StatusUnprocessableEntity, // 422
	CodeClientNotConnected:     stdhttp.StatusUnprocessableEntity, // 422
	CodeOAuthProviderNotConfig: stdhttp.StatusForbidden,           // 403
	CodeOAuthAlreadyBound:      stdhttp.StatusConflict,            // 409
	CodeOAuthDiscoveryFailed:   stdhttp.StatusBadGateway,          // 502
	CodeOAuthBindingNotFound:   stdhttp.StatusNotFound,            // 404
	CodeUpdateCheckFailed:      stdhttp.StatusBadGateway,          // 502
	CodeDependencyMissing:      stdhttp.StatusUnprocessableEntity, // 422
	CodeRateLimited:            stdhttp.StatusTooManyRequests,     // 429
	CodeInternalError:          stdhttp.StatusInternalServerError, // 500
}

// defaultMessages holds a Chinese fallback per code, used only when a caller
// constructs an APIError without a message. The Node ApiError constructor
// always requires a message (apps/api/src/common/errors.ts:66), so this table
// is a Go-side convenience, not a Node parity surface: the texts below are the
// ones Node actually ships for each code (contract-inventory appendix A plus
// the call sites in apps/api/src), so an omitted message still matches Node.
var defaultMessages = map[ErrorCode]string{
	CodeUnauthorized:           "未登录或会话已过期",
	CodeTokenRequired:          "通道维度或用户维度设置了鉴权令牌，需要提供鉴权令牌",
	CodeInvalidToken:           "无效的 token",
	CodeForbidden:              "无权执行该操作",
	CodeNotFound:               "资源不存在",
	CodeUserNotFound:           "用户不存在",
	CodeUserDisabled:           "用户已被封禁",
	CodePasswordChangeRequired: "请先修改密码",
	CodeChannelNotFound:        "渠道不存在",
	CodeChannelDisabled:        "渠道已被禁用",
	CodeChannelNameReserved:    "通道名 email 为保留名",
	CodeDuplicateName:          "名称已存在",
	CodeWebhookNotFound:        "Webhook 不存在",
	CodeWebhookDisabled:        "Webhook 已被禁用",
	CodeValidationFailed:       "参数校验失败",
	CodeAsyncNotAllowed:        "异步发送消息需要用户具备消息持久化的权限",
	CodeSMTPNotConfigured:      "邮件服务未配置",
	CodeClientNotConnected:     "客户端未连接",
	CodeOAuthProviderNotConfig: "OAuth 提供方未配置",
	CodeOAuthAlreadyBound:      "该第三方账号已绑定其他用户",
	CodeOAuthDiscoveryFailed:   "获取 OAuth 发现文档失败",
	CodeOAuthBindingNotFound:   "该用户未绑定此第三方登录",
	CodeUpdateCheckFailed:      "无法获取最新版本信息，请稍后重试",
	CodeDependencyMissing:      "缺少依赖配置",
	CodeRateLimited:            "请求过于频繁，请稍后再试",
	CodeInternalError:          "服务器内部错误",
}

// StatusFor returns the HTTP status for code, transcribing STATUS_BY_CODE.
//
// Unknown codes fall back to 500: Node's STATUS_BY_CODE lookup would yield
// undefined, and the exception filter then keeps its 500 default, so 500 is the
// closest faithful answer for a code that escaped the union.
func StatusFor(code ErrorCode) int {
	if status, ok := statusByCode[code]; ok {
		return status
	}
	return stdhttp.StatusInternalServerError
}

// DefaultMessage returns the Chinese fallback text for code. Unknown codes
// return "未知错误" (Go-only safety net; Node has no default table).
func DefaultMessage(code ErrorCode) string {
	if message, ok := defaultMessages[code]; ok {
		return message
	}
	return "未知错误"
}

// Known reports whether code belongs to the 26-value contract union.
func Known(code ErrorCode) bool {
	_, ok := statusByCode[code]
	return ok
}

// APIError is the Go counterpart of the Node ApiError
// (apps/api/src/common/errors.ts:62-71): a business error that carries the
// contract code, the Chinese message shown to the user, and the HTTP status.
//
// Status is normally derived from Code via StatusFor. It is stored explicitly
// because the Node pipeline has three framework-level cases whose status does
// not follow the code table (see validate.go): 400 for an unparseable JSON
// body, 413 for an oversized body, and 415 for an unsupported media type — all
// three are rendered as VALIDATION_FAILED (400) or INTERNAL_ERROR (413/415).
type APIError struct {
	Code    ErrorCode
	Message string
	Status  int
	// Details mirrors the optional `details` array of the error envelope; the
	// Zod pipe fills it with per-field issues (apps/api/src/common/zod.pipe.ts).
	Details any
}

// Error implements error. The text is for logs only; the wire message is
// Message, already Chinese and user-facing.
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Message
}

// HTTPStatus returns the status to write, defaulting to the code table when
// Status was left unset.
func (e *APIError) HTTPStatus() int {
	if e == nil {
		return stdhttp.StatusInternalServerError
	}
	if e.Status != 0 {
		return e.Status
	}
	return StatusFor(e.Code)
}

// NewAPIError builds an APIError whose status comes from the code table. An
// empty message is replaced by the code's default Chinese text.
func NewAPIError(code ErrorCode, message string) *APIError {
	return NewAPIErrorWithStatus(code, message, 0)
}

// NewAPIErrorWithStatus is NewAPIError with an explicit HTTP status, used for
// the framework-level 400/413/415 cases measured on the Node service. A zero
// status falls back to StatusFor(code), so the struct is always usable without
// calling HTTPStatus.
func NewAPIErrorWithStatus(code ErrorCode, message string, status int) *APIError {
	if status == 0 {
		status = StatusFor(code)
	}
	return &APIError{
		Code:    code,
		Message: normalizeMessage(code, message),
		Status:  status,
	}
}

// NewAPIErrorWithDetails is NewAPIError plus the per-field details array that
// the Zod pipe attaches. An empty message is replaced by the default text.
func NewAPIErrorWithDetails(code ErrorCode, message string, details any) *APIError {
	return &APIError{
		Code:    code,
		Message: normalizeMessage(code, message),
		Status:  StatusFor(code),
		Details: details,
	}
}

func normalizeMessage(code ErrorCode, message string) string {
	if message != "" {
		return message
	}
	return DefaultMessage(code)
}

// AsAPIError unwraps err to an *APIError, following wrapped errors.
func AsAPIError(err error) (*APIError, bool) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr, true
	}
	return nil, false
}

// errorBody is the failure envelope measured on the Node service
// (apps/api/src/common/exception.filter.ts:11-16): {success:false, message,
// code} plus optional details. It is NOT {error:{...}}.
type errorBody struct {
	Success bool      `json:"success"`
	Message string    `json:"message"`
	Code    ErrorCode `json:"code"`
	Details any       `json:"details,omitempty"`
}

// WriteError renders err as the unified failure envelope.
//
// Node behaviour reproduced here (apps/api/src/common/exception.filter.ts):
//   - an ApiError keeps its own code/message/status (and details when set);
//   - anything else is logged and answered with 500 / INTERNAL_ERROR /
//     服务器内部错误, exactly like the filter's default body.
//
// r is only used for logging context and may be nil. The Content-Type carries
// the charset because Fastify emits "application/json; charset=utf-8".
func WriteError(w stdhttp.ResponseWriter, r *stdhttp.Request, err error) {
	apiErr, ok := AsAPIError(err)
	if !ok {
		if err != nil {
			logHTTPError("unhandled error", r, err, stdhttp.StatusInternalServerError)
		}
		apiErr = NewAPIError(CodeInternalError, "")
	}

	body := errorBody{
		Success: false,
		Message: normalizeMessage(apiErr.Code, apiErr.Message),
		Code:    apiErr.Code,
		Details: apiErr.Details,
	}
	if writeErr := writeEnvelopeJSON(w, apiErr.HTTPStatus(), body); writeErr != nil {
		logHTTPError("write error envelope", r, writeErr, apiErr.HTTPStatus())
	}
}

// A request path may contain a webhook key, and a driver error may include
// arguments. Only record the operation, request method, status and error type.
func logHTTPError(operation string, r *stdhttp.Request, err error, status int) {
	method := ""
	if r != nil {
		method = r.Method
	}
	slog.Error(operation, "method", method, "status", status, "error_type", fmt.Sprintf("%T", err))
}
