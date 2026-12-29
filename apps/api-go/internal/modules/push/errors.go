package push

import (
	"errors"
	"strconv"
)

// Error is the module's business error: an error code plus the exact Chinese
// text the contract publishes, so the HTTP layer can render
// {success:false,message,code} without the module importing internal/http
// (handlers_push.go imports this package, so the reverse would be an
// import cycle).
//
// Codes and texts come from apps/api/src/common/errors.ts; the status follows
// STATUS_BY_CODE in that file. Keep both canonical here so push never invents
// a code the contract does not publish.
type Error struct {
	// Code is the contract error code, e.g. "USER_NOT_FOUND".
	Code string
	// Message is the user-facing text, byte-identical to Node's ApiError.
	Message string
	// Status is the HTTP status Node assigns to Code (STATUS_BY_CODE).
	Status int
}

// Error implements the error interface.
func (e *Error) Error() string { return e.Message }

// Business error codes this module can produce. Declared as constants so tests
// and the HTTP layer can compare against them instead of literals.
const (
	// CodeUserNotFound: 404, "用户不存在".
	CodeUserNotFound = "USER_NOT_FOUND"
	// CodeUserDisabled: 403, "用户已被封禁".
	CodeUserDisabled = "USER_DISABLED"
	// CodeChannelNotFound: 404, "无效的渠道名称：<name>" / "没有启用的渠道".
	CodeChannelNotFound = "CHANNEL_NOT_FOUND"
	// CodeChannelDisabled: 403, "渠道 <name> 已被禁用".
	CodeChannelDisabled = "CHANNEL_DISABLED"
	// CodeTokenRequired: 401, "通道维度或用户维度设置了鉴权令牌，需要提供鉴权令牌".
	CodeTokenRequired = "TOKEN_REQUIRED"
	// CodeInvalidToken: 401, "无效的 token".
	CodeInvalidToken = "INVALID_TOKEN"
	// CodeForbidden: 403, email-to-others refused by the administrator.
	CodeForbidden = "FORBIDDEN"
	// CodeAsyncNotAllowed: 422, async needs message persistence.
	CodeAsyncNotAllowed = "ASYNC_NOT_ALLOWED"
	// CodeRateLimited: 429, email-to-others bucket exhausted.
	CodeRateLimited = "RATE_LIMITED"
	// CodeInternalError: 500, an unexpected database failure.
	CodeInternalError = "INTERNAL_ERROR"
)

// newUserNotFound mirrors `new ApiError('USER_NOT_FOUND','用户不存在')`.
func newUserNotFound() *Error {
	return &Error{Code: CodeUserNotFound, Message: "用户不存在", Status: 404}
}

// newUserDisabled mirrors `new ApiError('USER_DISABLED','用户已被封禁')`.
func newUserDisabled() *Error {
	return &Error{Code: CodeUserDisabled, Message: "用户已被封禁", Status: 403}
}

// newChannelNotFound mirrors `new ApiError('CHANNEL_NOT_FOUND', '无效的渠道名称：'+name)`.
func newChannelNotFound(name string) *Error {
	return &Error{Code: CodeChannelNotFound, Message: "无效的渠道名称：" + name, Status: 404}
}

// newNoEnabledChannels mirrors resolveTargets' `没有启用的渠道` (also
// CHANNEL_NOT_FOUND, 404 — Node does not use a 422 here).
func newNoEnabledChannels() *Error {
	return &Error{Code: CodeChannelNotFound, Message: "没有启用的渠道", Status: 404}
}

// newChannelDisabled mirrors `new ApiError('CHANNEL_DISABLED', '渠道 '+name+' 已被禁用')`.
func newChannelDisabled(name string) *Error {
	return &Error{Code: CodeChannelDisabled, Message: "渠道 " + name + " 已被禁用", Status: 403}
}

// newTokenRequired mirrors the push service's TOKEN_REQUIRED throw.
func newTokenRequired() *Error {
	return &Error{
		Code:    CodeTokenRequired,
		Message: "通道维度或用户维度设置了鉴权令牌，需要提供鉴权令牌",
		Status:  401,
	}
}

// newInvalidToken mirrors the push service's INVALID_TOKEN throw.
func newInvalidToken() *Error {
	return &Error{Code: CodeInvalidToken, Message: "无效的 token", Status: 401}
}

// newForbidden mirrors the D-08 refusal.
func newForbidden() *Error {
	return &Error{
		Code:    CodeForbidden,
		Message: "管理员未允许向他人邮箱发送邮件",
		Status:  403,
	}
}

// newAsyncNotAllowed mirrors the async persistence guard.
func newAsyncNotAllowed() *Error {
	return &Error{
		Code:    CodeAsyncNotAllowed,
		Message: "异步发送消息需要用户具备消息持久化的权限",
		Status:  422,
	}
}

// newRateLimited mirrors the email-to-others bucket rejection. Node formats the
// Retry-After seconds into the text.
func newRateLimited(retryAfterSeconds int) *Error {
	return &Error{
		Code:    CodeRateLimited,
		Message: "向他人邮箱发信过于频繁，请 " + strconv.Itoa(retryAfterSeconds) + " 秒后再试",
		Status:  429,
	}
}

// newInternal wraps an unexpected failure. Node's filter would answer 500
// INTERNAL_ERROR with the generic text; the underlying error is kept for logs.
func newInternal() *Error {
	return &Error{Code: CodeInternalError, Message: "服务器内部错误", Status: 500}
}

// AsError reports whether err is a *Error and returns it. The HTTP layer uses
// this to preserve code and status instead of flattening to 500.
func AsError(err error) (*Error, bool) {
	var target *Error
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}
