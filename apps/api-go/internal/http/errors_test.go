package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// nodeStatusTable is a literal transcription of STATUS_BY_CODE in
// apps/api/src/common/errors.ts:32-59. It is duplicated here on purpose: the
// Go table must be checked against the Node source, not against itself, so a
// commit that edits both sides cannot silently pass.
var nodeStatusTable = []struct {
	code   ErrorCode
	status int
	node   string
}{
	{CodeUnauthorized, 401, "UNAUTHORIZED"},
	{CodeTokenRequired, 401, "TOKEN_REQUIRED"},
	{CodeInvalidToken, 401, "INVALID_TOKEN"},
	{CodeForbidden, 403, "FORBIDDEN"},
	{CodeUserDisabled, 403, "USER_DISABLED"},
	{CodePasswordChangeRequired, 403, "PASSWORD_CHANGE_REQUIRED"},
	{CodeChannelDisabled, 403, "CHANNEL_DISABLED"},
	{CodeWebhookDisabled, 403, "WEBHOOK_DISABLED"},
	{CodeOAuthProviderNotConfig, 403, "OAUTH_PROVIDER_NOT_CONFIGURED"},
	{CodeNotFound, 404, "NOT_FOUND"},
	{CodeUserNotFound, 404, "USER_NOT_FOUND"},
	{CodeChannelNotFound, 404, "CHANNEL_NOT_FOUND"},
	{CodeWebhookNotFound, 404, "WEBHOOK_NOT_FOUND"},
	{CodeOAuthBindingNotFound, 404, "OAUTH_BINDING_NOT_FOUND"},
	{CodeChannelNameReserved, 422, "CHANNEL_NAME_RESERVED"},
	{CodeDuplicateName, 422, "DUPLICATE_NAME"},
	{CodeValidationFailed, 422, "VALIDATION_FAILED"},
	{CodeAsyncNotAllowed, 422, "ASYNC_NOT_ALLOWED"},
	{CodeSMTPNotConfigured, 422, "SMTP_NOT_CONFIGURED"},
	{CodeClientNotConnected, 422, "CLIENT_NOT_CONNECTED"},
	{CodeDependencyMissing, 422, "DEPENDENCY_MISSING"},
	{CodeOAuthAlreadyBound, 409, "OAUTH_ALREADY_BOUND"},
	{CodeOAuthDiscoveryFailed, 502, "OAUTH_DISCOVERY_FAILED"},
	{CodeUpdateCheckFailed, 502, "UPDATE_CHECK_FAILED"},
	{CodeRateLimited, 429, "RATE_LIMITED"},
	{CodeInternalError, 500, "INTERNAL_ERROR"},
}

// TestErrorsStatusTable asserts all 26 codes map to the Node HTTP statuses and
// prints the comparison table that ends up in the t2.5 evidence file.
func TestErrorsStatusTable(t *testing.T) {
	t.Log("Node (apps/api/src/common/errors.ts:32-59) vs Go (apps/api-go/internal/http/errors.go)")
	t.Logf("%-32s %-8s %-8s %s", "CODE", "NODE", "GO", "RESULT")

	for _, tc := range nodeStatusTable {
		got := StatusFor(tc.code)
		result := "EQUAL"
		if got != tc.status {
			result = "DIFF"
		}
		t.Logf("%-32s %-8d %-8d %s", string(tc.code), tc.status, got, result)
		if got != tc.status {
			t.Errorf("StatusFor(%s) = %d, want %d (Node STATUS_BY_CODE)", tc.code, got, tc.status)
		}
		if !Known(tc.code) {
			t.Errorf("Known(%s) = false, want true", tc.code)
		}
	}

	if len(nodeStatusTable) != 26 {
		t.Fatalf("test table has %d codes, want 26 (apps/api/src/common/errors.ts:4-30)", len(nodeStatusTable))
	}
	if len(statusByCode) != len(nodeStatusTable) {
		t.Fatalf("statusByCode has %d entries, want %d", len(statusByCode), len(nodeStatusTable))
	}
	for code := range statusByCode {
		found := false
		for _, tc := range nodeStatusTable {
			if tc.code == code {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("statusByCode contains %s which is not in the Node table", code)
		}
	}
}

// TestErrorsDefaultMessages pins the fallback text per code: every code must
// have a non-empty Chinese message so a NewAPIError(code, "") never renders an
// empty message, and the four messages Node really serves are compared exactly.
func TestErrorsDefaultMessages(t *testing.T) {
	want := map[ErrorCode]string{
		CodeValidationFailed: "参数校验失败",
		CodeNotFound:         "资源不存在",
		CodeRateLimited:      "请求过于频繁，请稍后再试",
		CodeInternalError:    "服务器内部错误",
		CodeUserNotFound:     "用户不存在",
		CodeChannelNotFound:  "渠道不存在",
		CodeWebhookNotFound:  "Webhook 不存在",
	}
	for _, tc := range nodeStatusTable {
		message := DefaultMessage(tc.code)
		if message == "" {
			t.Errorf("DefaultMessage(%s) is empty", tc.code)
		}
		if expected, ok := want[tc.code]; ok && message != expected {
			t.Errorf("DefaultMessage(%s) = %q, want %q", tc.code, message, expected)
		}
	}
	if got, wantMessage := DefaultMessage(ErrorCode("NOT_A_REAL_CODE")), "未知错误"; got != wantMessage {
		t.Errorf("DefaultMessage(unknown) = %q, want %q", got, wantMessage)
	}
}

func TestErrorsNewAPIError(t *testing.T) {
	withDefault := NewAPIError(CodeValidationFailed, "")
	if withDefault.Message != "参数校验失败" {
		t.Errorf("empty message got %q, want default 参数校验失败", withDefault.Message)
	}
	if withDefault.Status != 422 {
		t.Errorf("status = %d, want 422", withDefault.Status)
	}

	explicit := NewAPIError(CodeChannelNotFound, "渠道不存在")
	if explicit.Message != "渠道不存在" {
		t.Errorf("explicit message = %q, want 渠道不存在", explicit.Message)
	}
	if explicit.HTTPStatus() != 404 {
		t.Errorf("HTTPStatus = %d, want 404", explicit.HTTPStatus())
	}
	if explicit.Error() == "" {
		t.Error("Error() must not be empty")
	}

	notFound := NewAPIError(CodeValidationFailed, "参数校验失败：page 必须是大于 0 的整数")
	if got, want := notFound.HTTPStatus(), 422; got != want {
		t.Errorf("HTTPStatus = %d, want %d", got, want)
	}

	framework := NewAPIErrorWithStatus(CodeValidationFailed, msgEmptyJSONBody, 400)
	if got, want := framework.HTTPStatus(), 400; got != want {
		t.Errorf("framework status = %d, want %d", got, want)
	}
	if got, want := framework.Code, CodeValidationFailed; got != want {
		t.Errorf("framework code = %s, want %s", got, want)
	}

	mega := NewAPIErrorWithStatus(CodeInternalError, msgBodyTooLarge, 413)
	if got, want := mega.HTTPStatus(), 413; got != want {
		t.Errorf("413 status = %d, want %d", got, want)
	}

	var nilError *APIError
	if nilError.Error() != "" {
		t.Errorf("nil APIError Error() = %q, want empty", nilError.Error())
	}
	if nilError.HTTPStatus() != 500 {
		t.Errorf("nil APIError HTTPStatus() = %d, want 500", nilError.HTTPStatus())
	}
}

func TestErrorsAsAPIError(t *testing.T) {
	base := NewAPIError(CodeForbidden, "无权执行该操作")
	wrapped := fmt.Errorf("repository layer: %w", base)

	got, ok := AsAPIError(wrapped)
	if !ok {
		t.Fatal("AsAPIError must unwrap a wrapped *APIError")
	}
	if got.Code != CodeForbidden {
		t.Errorf("code = %s, want FORBIDDEN", got.Code)
	}

	if _, ok := AsAPIError(errors.New("plain")); ok {
		t.Error("AsAPIError must not accept a plain error")
	}
	if _, ok := AsAPIError(nil); ok {
		t.Error("AsAPIError(nil) must return false")
	}
}

// TestErrorsWriteError checks the failure envelope: exact key set
// {success,message,code}, the Node values, the charset Content-Type, and that
// details only appears when the error carries it.
func TestErrorsWriteError(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantStatus  int
		wantCode    ErrorCode
		wantMessage string
		wantKeys    []string
	}{
		{
			name:        "validation failed",
			err:         NewAPIError(CodeValidationFailed, "参数校验失败：page 必须是大于 0 的整数"),
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：page 必须是大于 0 的整数",
			wantKeys:    []string{"code", "message", "success"},
		},
		{
			name:        "default message when empty",
			err:         NewAPIError(CodeNotFound, ""),
			wantStatus:  404,
			wantCode:    CodeNotFound,
			wantMessage: "资源不存在",
			wantKeys:    []string{"code", "message", "success"},
		},
		{
			name:        "details present",
			err:         NewValidationError(FieldIssue{Field: "page", Message: "Expected number, received string"}),
			wantStatus:  422,
			wantCode:    CodeValidationFailed,
			wantMessage: "参数校验失败：page Expected number, received string",
			wantKeys:    []string{"code", "details", "message", "success"},
		},
		{
			name:        "framework 415 stays INTERNAL_ERROR",
			err:         unsupportedMediaTypeError(),
			wantStatus:  415,
			wantCode:    CodeInternalError,
			wantMessage: "Unsupported Media Type",
			wantKeys:    []string{"code", "message", "success"},
		},
		{
			name:        "plain error becomes internal error",
			err:         errors.New("database is on fire"),
			wantStatus:  500,
			wantCode:    CodeInternalError,
			wantMessage: "服务器内部错误",
			wantKeys:    []string{"code", "message", "success"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			WriteError(recorder, httptest.NewRequest("GET", "/api/messages", nil), tc.err)

			if recorder.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", recorder.Code, tc.wantStatus)
			}
			if got, want := recorder.Header().Get("Content-Type"), "application/json; charset=utf-8"; got != want {
				t.Errorf("Content-Type = %q, want %q", got, want)
			}

			body := recorder.Body.Bytes()
			t.Logf("WriteError(%s) → %d %s", tc.name, recorder.Code, string(body))

			var decoded map[string]any
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatalf("response is not valid JSON: %v (%s)", err, body)
			}
			if got, want := sortedKeys(decoded), tc.wantKeys; !equalStrings(got, want) {
				t.Errorf("keys = %v, want %v", got, want)
			}
			if got, want := decoded["success"], any(false); got != want {
				t.Errorf("success = %v, want false", got)
			}
			if got, want := decoded["code"], any(string(tc.wantCode)); got != want {
				t.Errorf("code = %v, want %s", got, tc.wantCode)
			}
			if got, want := decoded["message"], any(tc.wantMessage); got != want {
				t.Errorf("message = %v, want %q", got, tc.wantMessage)
			}
		})
	}
}

// TestErrorsWriteErrorDetailsShape asserts the Zod details array shape:
// [{"field","message"}].
func TestErrorsWriteErrorDetailsShape(t *testing.T) {
	err := NewValidationError(
		FieldIssue{Field: "username", Message: "Required"},
		FieldIssue{Field: "(body)", Message: "Required"},
	)

	recorder := httptest.NewRecorder()
	WriteError(recorder, nil, err)

	var decoded struct {
		Details []FieldIssue `json:"details"`
	}
	if decodeErr := json.Unmarshal(recorder.Body.Bytes(), &decoded); decodeErr != nil {
		t.Fatalf("decode: %v (%s)", decodeErr, recorder.Body.String())
	}
	if len(decoded.Details) != 2 {
		t.Fatalf("details length = %d, want 2", len(decoded.Details))
	}
	if decoded.Details[0].Field != "username" || decoded.Details[0].Message != "Required" {
		t.Errorf("details[0] = %+v, want {username Required}", decoded.Details[0])
	}
	if decoded.Details[1].Field != "(body)" {
		t.Errorf("details[1].field = %q, want (body)", decoded.Details[1].Field)
	}
	if got, want := recorder.Code, 422; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
}

// TestErrorsWriteErrorNil checks the nil-error safety branch.
func TestErrorsWriteErrorNil(t *testing.T) {
	recorder := httptest.NewRecorder()
	WriteError(recorder, httptest.NewRequest("GET", "/", nil), nil)
	if recorder.Code != 500 {
		t.Errorf("status = %d, want 500", recorder.Code)
	}
	if got := recorder.Body.String(); !containsAll(got, `"code":"INTERNAL_ERROR"`, `"message":"服务器内部错误"`) {
		t.Errorf("body = %s, want INTERNAL_ERROR with default message", got)
	}
}

// sortedKeys returns the map keys in sorted order for stable comparison.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	return keys
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func containsAll(haystack string, needles ...string) bool {
	for _, needle := range needles {
		found := false
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func TestUnexpectedErrorLogsExcludePathAndDetails(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(previous)
	r := httptest.NewRequest("POST", "/webhook/private-marker?test=private-marker", nil)
	for _, write := range []func(http.ResponseWriter, *http.Request, error){WriteError, responseError} {
		buf.Reset()
		rec := httptest.NewRecorder()
		write(rec, r, errors.New("internal-marker"))
		if rec.Code != 500 || !strings.Contains(buf.String(), "status=500") || !strings.Contains(buf.String(), "error_type=") {
			t.Fatal("missing internal error diagnostics")
		}
		if strings.Contains(buf.String(), "-marker") || strings.Contains(rec.Body.String(), "-marker") {
			t.Fatal("private information in log or response")
		}
	}
}
