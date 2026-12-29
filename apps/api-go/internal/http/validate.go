package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	stdhttp "net/http"
)

// Wire-level limits and texts measured on the Node service (Fastify 5.11.3 via
// Nest's FastifyAdapter, apps/api/src/main.ts:58 registers application/json with
// bodyLimit 1024*1024; text/plain keeps Fastify's 1MB default too).
const (
	maxBodyBytes = 1 << 20 // 1 MiB, main.ts:58 bodyLimit
	// maxSafeInteger mirrors Number.MAX_SAFE_INTEGER, the bound used by
	// safeId()/parsePageParam in apps/api/src/common/params.ts.
	maxSafeInteger = 1<<53 - 1

	defaultPageSize = 20
	maxPageSize     = 100

	mediaTypeJSON = "application/json"
	mediaTypeForm = "application/x-www-form-urlencoded"
	mediaTypeText = "text/plain"

	// Fastify's own messages, surfaced verbatim by Nest because
	// exception.filter.ts keeps the payload text of an HttpException.
	msgEmptyJSONBody       = "Body cannot be empty when content-type is set to 'application/json'"
	msgInvalidJSONBody     = "Body is not valid JSON but content-type is set to 'application/json'"
	msgBodyTooLarge        = "Request body is too large"
	msgUnsupportedMediaTyp = "Unsupported Media Type"
)

// FieldIssue is one entry of the Zod pipe's details array
// (apps/api/src/common/zod.pipe.ts:13-16).
type FieldIssue struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// NewValidationError renders the Zod pipe's error exactly:
// message "参数校验失败：<field> <message>；<field> <message>" with the same
// issue list in details (apps/api/src/common/zod.pipe.ts:19-22). Stage-3
// handlers should use it for per-field schema checks so the frontend keeps
// seeing the same text.
func NewValidationError(issues ...FieldIssue) *APIError {
	if len(issues) == 0 {
		return NewAPIError(CodeValidationFailed, "")
	}
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		parts = append(parts, issue.Field+" "+issue.Message)
	}
	return NewAPIErrorWithDetails(
		CodeValidationFailed,
		"参数校验失败："+strings.Join(parts, "；"),
		issues,
	)
}

// bodyShapeError is the Zod "expected object" failure: for a JSON body whose
// top level is not an object, or for a text/plain body (Zod sees a string).
// Measured: 422 VALIDATION_FAILED, details [{field:"(body)", message:"Expected
// object, received <type>"}].
func bodyShapeError(received string) *APIError {
	message := "Expected object, received " + received
	return NewValidationError(FieldIssue{Field: "(body)", Message: message})
}

// requiredBodyError is Zod's `Required` issue: no body at all.
// Measured: 422 VALIDATION_FAILED, message "参数校验失败：(body) Required".
func requiredBodyError() *APIError {
	return NewValidationError(FieldIssue{Field: "(body)", Message: "Required"})
}

// emptyJSONBodyError / invalidJSONBodyError reproduce the two Fastify body
// parser failures. Both are answered with 400/VALIDATION_FAILED and the English
// Fastify text — not the Chinese 参数校验失败 prefix, because Fastify throws a
// BadRequestException with a string payload and the exception filter passes it
// through (apps/api/src/common/exception.filter.ts:33-40).
func emptyJSONBodyError() *APIError {
	return NewAPIErrorWithStatus(CodeValidationFailed, msgEmptyJSONBody, stdhttp.StatusBadRequest)
}

func invalidJSONBodyError() *APIError {
	return NewAPIErrorWithStatus(CodeValidationFailed, msgInvalidJSONBody, stdhttp.StatusBadRequest)
}

// bodyTooLargeError and unsupportedMediaTypeError keep Node's measured triples:
// 413/INTERNAL_ERROR and 415/INTERNAL_ERROR. Only 400 gets VALIDATION_FAILED;
// the filter sets that code solely when status===400, so 413/415 fall back to
// the INTERNAL_ERROR default body while keeping Fastify's message.
func bodyTooLargeError() *APIError {
	return NewAPIErrorWithStatus(CodeInternalError, msgBodyTooLarge, stdhttp.StatusRequestEntityTooLarge)
}

func unsupportedMediaTypeError() *APIError {
	return NewAPIErrorWithStatus(CodeInternalError, msgUnsupportedMediaTyp, stdhttp.StatusUnsupportedMediaType)
}

// DecodeJSON decodes an HTTP request body into dst while reproducing the Node
// body pipeline (Fastify content-type parsers + the Zod pipe). Measured
// behaviour, all verified against the running Node service:
//
//	content-type                     body                     result
//	application/json                 empty                    400 VALIDATION_FAILED, Fastify empty-body text
//	application/json                 invalid / trailing junk  400 VALIDATION_FAILED, Fastify invalid-JSON text
//	application/json                 JSON null/array/scalar   422 VALIDATION_FAILED, "参数校验失败：(body) Expected object, received <type>"
//	application/json                 JSON object              decoded; unknown fields are ignored (Zod strips them)
//	application/x-www-form-urlencoded  form fields            decoded as strings (best effort, see below)
//	application/x-www-form-urlencoded  empty                   decodes to an empty object; the schema reports the fields
//	text/plain                        anything                422 "... Expected object, received string"
//	any other media type              anything                415 INTERNAL_ERROR "Unsupported Media Type" (text/html and text/csv measured too)
//	no content-type                   no body                 422 "(body) Required"
//	no content-type                   body                    415 INTERNAL_ERROR
//	any supported type                > 1 MiB                 413 INTERNAL_ERROR "Request body is too large"
//
// Known differences from Node, all deliberate and recorded in
// docs/qa-evidence/go-migration/t2.5-run.txt:
//   - Zod reports every missing required field ("username Required"); Go cannot
//     see missing fields while unmarshalling a struct, so DecodeJSON returns nil
//     for "{}" and per-schema required checks stay with stage-3 handlers, which
//     should raise NewValidationError themselves.
//   - A field type mismatch is reported as one issue (Go stops at the first
//     error) while Zod reports all of them.
//   - Form bodies arrive as strings (Fastify's fast-querystring behaviour), so a
//     numeric destination field fails; stage-3 handlers for form endpoints must
//     decode into string fields first.
func DecodeJSON(r *stdhttp.Request, dst any) error {
	if r == nil {
		return requiredBodyError()
	}

	mediaType := requestMediaType(r)
	// A hand-built request may have a nil Body; treat it like an empty stream so
	// the content-type rules below still decide the outcome (json → 400 empty
	// body, form → 422 Required, text/plain → 422 Expected object).
	body := r.Body
	if body == nil {
		body = stdhttp.NoBody
	}

	// Fastify resolves the content-type parser before reading the body, so an
	// unregistered media type wins over any body problem (415 rather than 413).
	if mediaType == "" {
		if r.ContentLength == 0 {
			return requiredBodyError()
		}
		return unsupportedMediaTypeError()
	}
	if !supportedMediaType(mediaType) {
		return unsupportedMediaTypeError()
	}

	raw, err := readBodyLimited(body)
	if err != nil {
		return err
	}

	switch mediaType {
	case mediaTypeJSON:
		if len(raw) == 0 {
			return emptyJSONBodyError()
		}
		if !json.Valid(raw) {
			return invalidJSONBodyError()
		}
		return decodeObjectBody(raw, dst)
	case mediaTypeForm:
		// An empty form body parses to {} in Node (fast-querystring), so the
		// schema — not the parser — reports the missing fields. Decode it as an
		// empty object for the same reason; stage-3 handlers must run their
		// required-field checks to produce the 422.
		return decodeFormBody(raw, dst)
	default: // text/plain: Fastify hands Zod a string
		return bodyShapeError("string")
	}
}

// requestMediaType returns the lowercased media type without parameters, or ""
// when the header is absent. "application/json; charset=utf-8" → "application/json".
func requestMediaType(r *stdhttp.Request) string {
	raw := strings.TrimSpace(r.Header.Get("Content-Type"))
	if raw == "" {
		return ""
	}
	if idx := strings.IndexByte(raw, ';'); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.ToLower(strings.TrimSpace(raw))
}

// supportedMediaType lists exactly the parsers the Node service accepts:
// application/json and application/x-www-form-urlencoded (registered in
// apps/api/src/main.ts) plus Fastify's built-in text/plain. Measured: text/html
// and text/csv are 415, so there is no text/* catch-all.
func supportedMediaType(mediaType string) bool {
	switch mediaType {
	case mediaTypeJSON, mediaTypeForm, mediaTypeText:
		return true
	}
	return false
}

// readBodyLimited reads at most 1 MiB and maps the overflow to Fastify's 413.
func readBodyLimited(body io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxBodyBytes+1))
	if err != nil {
		// A broken stream is a client/socket problem, not a validation issue.
		return nil, NewAPIError(CodeInternalError, "")
	}
	if len(raw) > maxBodyBytes {
		return nil, bodyTooLargeError()
	}
	return raw, nil
}

// decodeObjectBody enforces Zod's "object at the top level" rule and then
// unmarshals into dst, ignoring unknown fields the way Zod's default strip
// behaviour does.
func decodeObjectBody(raw []byte, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return invalidJSONBodyError()
	}
	switch trimmed[0] {
	case '{':
		return unmarshalObject(trimmed, dst)
	case '[':
		return bodyShapeError("array")
	case '"':
		return bodyShapeError("string")
	case 'n':
		return bodyShapeError("null")
	case 't', 'f':
		return bodyShapeError("boolean")
	default:
		return bodyShapeError("number")
	}
}

// decodeFormBody mirrors Nest's fast-querystring parser: values are strings,
// repeated keys become arrays, then the result is fed through the same object
// decoder as JSON so dst sees ordinary JSON types.
func decodeFormBody(raw []byte, dst any) error {
	values, err := url.ParseQuery(string(raw))
	if err != nil {
		return NewValidationError(FieldIssue{Field: "(body)", Message: "请求体格式错误"})
	}
	object := make(map[string]any, len(values))
	for key, list := range values {
		switch len(list) {
		case 0:
			object[key] = ""
		case 1:
			object[key] = list[0]
		default:
			object[key] = list
		}
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return NewAPIError(CodeInternalError, "")
	}
	return unmarshalObject(encoded, dst)
}

// unmarshalObject decodes an object into dst, translating Go's first error into
// Zod-shaped details. A missing required field is NOT detected here (see
// DecodeJSON's documented differences).
func unmarshalObject(raw []byte, dst any) error {
	if dst == nil {
		return NewAPIError(CodeInternalError, "")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		var invalidUnmarshal *json.InvalidUnmarshalError
		if errors.As(err, &invalidUnmarshal) {
			// Programmer error (dst is not a pointer), never a user error.
			return NewAPIError(CodeInternalError, "")
		}
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			field := typeErr.Field
			if field == "" {
				field = "(body)"
			}
			return NewValidationError(FieldIssue{
				Field:   field,
				Message: fmt.Sprintf("Expected %s, received %s", zodTypeName(typeErr.Type), typeErr.Value),
			})
		}
		return NewValidationError(FieldIssue{Field: "(body)", Message: "请求体格式错误"})
	}
	return nil
}

// zodTypeName maps a Go destination type onto Zod's English type names so the
// generated message reads like "Expected string, received number".
func zodTypeName(t reflect.Type) string {
	if t == nil {
		return "object"
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Slice, reflect.Array:
		return "array"
	default:
		return "object"
	}
}

// PathID reads the numeric route parameter called name and returns it as an
// int64, reproducing ParseIdPipe (apps/api/src/common/params.ts:36-58):
// /^\d+$/, at least 1, and at most Number.MAX_SAFE_INTEGER. A malformed id is a
// 404 with code NOT_FOUND and message 资源不存在 — NOT a 422: Node maps bad ids
// to 404 so a wrong id cannot be distinguished from a missing row, and the
// Playwright suite asserts that pair.
//
// The task brief said "错误统一 VALIDATION_FAILED"; the measured Node service
// answers 404/NOT_FOUND for /api/messages/abc, so Node wins. PathIDAs covers the
// per-resource variants (USER_NOT_FOUND → 用户不存在, …).
func PathID(r *stdhttp.Request, name string) (int64, error) {
	return PathIDAs(r, name, CodeNotFound, "")
}

// PathIDAs is PathID with an explicit code (and optional message). An empty
// message falls back to the code's default, matching ParseIdPipe's
// DEFAULT_ID_MESSAGES table.
func PathIDAs(r *stdhttp.Request, name string, code ErrorCode, message string) (int64, error) {
	raw := ""
	if r != nil {
		raw = r.PathValue(name)
	}
	id, ok := parseSafeID(raw)
	if !ok {
		return 0, NewAPIError(code, idMessage(code, message))
	}
	return id, nil
}

// idMessage reproduces DEFAULT_ID_MESSAGES plus the explicit messages the
// controllers pass to ParseIdPipe (messages: 消息不存在).
func idMessage(code ErrorCode, message string) string {
	if message != "" {
		return message
	}
	switch code {
	case CodeUserNotFound:
		return "用户不存在"
	case CodeChannelNotFound:
		return "渠道不存在"
	case CodeWebhookNotFound:
		return "Webhook 不存在"
	default:
		return "资源不存在"
	}
}

// parseSafeID mirrors safeId(): digits only, >= 1, <= Number.MAX_SAFE_INTEGER.
// Leading zeros are accepted because /^\d+$/ accepts them in Node.
func parseSafeID(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 || id > maxSafeInteger {
		return 0, false
	}
	return id, true
}

// ParsePage reproduces parsePageParam (apps/api/src/common/params.ts:60-72):
// absent/empty → 1, otherwise a decimal integer >= 1, at most MAX_SAFE_INTEGER.
// Invalid input is 422/VALIDATION_FAILED with the Node text.
func ParsePage(raw string) (int, error) {
	return parsePageField(raw, "page")
}

// ParsePageSize reproduces parsePageSizeParam: absent/empty → fallback
// (Node default 20), otherwise 1..100. It does not clamp: an out-of-range value
// is an error, because Node throws instead of silently correcting it.
func ParsePageSize(raw string, fallback int) (int, error) {
	if raw == "" {
		if fallback <= 0 {
			return defaultPageSize, nil
		}
		return fallback, nil
	}
	value, ok := parseSafeID(raw)
	if !ok || value > maxPageSize {
		return 0, NewAPIError(CodeValidationFailed,
			"参数校验失败：page_size 必须是 1 到 100 之间的整数")
	}
	return int(value), nil
}

func parsePageField(raw, field string) (int, error) {
	if raw == "" {
		return 1, nil
	}
	value, ok := parseSafeID(raw)
	if !ok {
		return 0, NewAPIError(CodeValidationFailed,
			fmt.Sprintf("参数校验失败：%s 必须是大于 0 的整数", field))
	}
	return int(value), nil
}

// PageParams is the convenience wrapper over ParsePage/ParsePageSize for list
// endpoints. It returns Node's defaults (1, 20) when the parameters are absent
// and never clamps business values.
func PageParams(r *stdhttp.Request) (page, pageSize int, err error) {
	var query url.Values
	if r != nil {
		query = r.URL.Query()
	}
	page, err = ParsePage(query.Get("page"))
	if err != nil {
		return 0, 0, err
	}
	pageSize, err = ParsePageSize(query.Get("page_size"), defaultPageSize)
	if err != nil {
		return 0, 0, err
	}
	return page, pageSize, nil
}

// ParseDateParam reproduces parseDateParam (apps/api/src/common/params.ts:87-93):
// absent/empty → (value "", present false), otherwise the raw string when it
// parses as a date, filtered through the given field name in the error message.
//
// Content difference from Node: JS `new Date(raw)` accepts many non-ISO formats
// ("Jan 1 2024", "2024/01/02"); the Go helper accepts RFC3339 and the common ISO
// and space-separated layouts listed in dateLayouts. Any format Node accepts but
// Go does not becomes a 422 here; that is the conservative direction (no silent
// mis-parse) and is listed as an unverified item in the evidence file.
func ParseDateParam(raw, field string) (string, bool, error) {
	if raw == "" {
		return "", false, nil
	}
	if !validDateString(raw) {
		return "", false, NewAPIError(CodeValidationFailed,
			fmt.Sprintf("参数校验失败：%s 不是有效的时间", field))
	}
	return raw, true, nil
}

var dateLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
	"2006-01-02",
	"2006/01/02",
	"2006/01/02 15:04:05",
	"01/02/2006",
}

func validDateString(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	for _, layout := range dateLayouts {
		if _, err := time.Parse(layout, raw); err == nil {
			return true
		}
	}
	return false
}
