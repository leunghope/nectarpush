package channels

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf16"
)

// Issue is one entry of the `details` payload the Zod pipe reports
// (apps/api/src/common/zod.pipe.ts: { field, message }).
type Issue struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// FieldError is one entry of the adapter-level config errors object
// (ValidationResult.errors in apps/api/src/channels/adapter.interface.ts).
type FieldError struct {
	Key     string
	Message string
}

// zodValidationError reproduces the Zod pipe envelope:
//
//	message = `参数校验失败：${details.map(d => `${d.field} ${d.message}`).join('；')}`
//	details = [{ field, message }]
func zodValidationError(issues []Issue) *Error {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		parts = append(parts, issue.Field+" "+issue.Message)
	}
	return newErrorWithDetails(CodeValidationFailed, "参数校验失败："+strings.Join(parts, "；"), issues)
}

// configValidationError reproduces the adapter error path of create/update:
//
//	ApiError('VALIDATION_FAILED', Object.values(v.errors).join('；'), v.errors)
func configValidationError(errors []FieldError) *Error {
	messages := make([]string, 0, len(errors))
	details := make(map[string]string, len(errors))
	for _, item := range errors {
		messages = append(messages, item.Message)
		details[item.Key] = item.Message
	}
	return newErrorWithDetails(CodeValidationFailed, strings.Join(messages, "；"), details)
}

// jsStringLength counts UTF-16 code units, matching JavaScript's String#length
// used by Zod's .min()/.max() checks.
func jsStringLength(value string) int {
	return len(utf16.Encode([]rune(value)))
}

// Zod default messages for the checks this layer can still perform after the
// generated binder decoded the body. Type mismatches are rejected earlier by
// the binder with a 400 envelope (documented deviation).
const (
	zodRequired       = "Required"
	zodStringTooShort = "String must contain at least 1 character(s)"
	zodStringTooLong  = "String must contain at most %d character(s)"
)

// CreateBody is the subset of the create request the Zod layer validates.
type CreateBody struct {
	Type        string
	Name        string
	Description *string
}

// UpdateBody is the subset of the PATCH request the Zod layer validates.
type UpdateBody struct {
	Name        *string
	Description *string
}

// ValidateCreateBody mirrors CreateSchema in channels.controller.ts:
//
//	type: z.string().min(1)
//	name: z.string().min(1).max(20)
//	description: z.string().max(100).optional()
//	enabled: z.boolean().optional()
//	config: z.record(z.string()).optional()
//	token: z.string().nullable().optional()
//
// The generated request struct uses a plain string for name/type, so "absent"
// and "empty" are indistinguishable; empty is reported as Required, which is
// the message Node emits for the far more common absent-field case.
func ValidateCreateBody(body CreateBody) []Issue {
	var issues []Issue
	issues = append(issues, validateTypeField(body.Type)...)
	issues = append(issues, validateNameField(body.Name)...)
	issues = append(issues, validateDescriptionField(body.Description)...)
	return issues
}

// ValidateUpdateBody mirrors UpdateSchema in channels.controller.ts.
func ValidateUpdateBody(body UpdateBody) []Issue {
	var issues []Issue
	if body.Name != nil {
		issues = append(issues, validateNameField(*body.Name)...)
	}
	issues = append(issues, validateDescriptionField(body.Description)...)
	return issues
}

// ZodBodyRequired renders the single issue Node's Zod pipe reports when the
// whole body is undefined (`path.join('.') || '(body)'` becomes `(body)`).
func ZodBodyRequired() *Error {
	return zodValidationError([]Issue{{Field: "(body)", Message: zodRequired}})
}

// ZodValidationError exposes the Zod-pipe error for the HTTP layer.
func ZodValidationError(issues []Issue) *Error {
	return zodValidationError(issues)
}

func validateTypeField(value string) []Issue {
	if value == "" {
		return []Issue{{Field: "type", Message: zodRequired}}
	}
	return nil
}

func validateNameField(value string) []Issue {
	if jsStringLength(value) == 0 {
		return []Issue{{Field: "name", Message: zodRequired}}
	}
	if jsStringLength(value) > 20 {
		return []Issue{{Field: "name", Message: fmt.Sprintf(zodStringTooLong, 20)}}
	}
	return nil
}

func validateDescriptionField(value *string) []Issue {
	if value == nil {
		return nil
	}
	if jsStringLength(*value) > 100 {
		return []Issue{{Field: "description", Message: fmt.Sprintf(zodStringTooLong, 100)}}
	}
	return nil
}

// validateConfig reproduces adapter.validateConfig for every channel type in
// the static registry. Ordering follows insertion order of the errors object so
// `Object.values(errors).join('；')` stays byte-identical.
func (s *Service) validateConfig(channelType string, cfg map[string]string) (bool, []FieldError) {
	switch channelType {
	case "none":
		// NoneAdapter.validateConfig always succeeds.
		return true, nil
	case "group":
		// GroupAdapter.validateConfig: comma separated numeric ids.
		if strings.TrimSpace(valueOf(cfg, "other")) != "" && allNumericIDs(valueOf(cfg, "other")) {
			return true, nil
		}
		return false, []FieldError{{Key: "other", Message: "子通道 ID 列表必须为逗号分隔的数字 id"}}
	case "email":
		// EmailAdapter.validateConfig: required fields plus the address regex.
		errs := s.validateFields(channelType, cfg)
		if accountID := valueOf(cfg, "account_id"); accountID != "" && !emailPattern.MatchString(accountID) {
			errs = setFieldError(errs, "account_id", "邮箱格式不正确")
		}
		return len(errs) == 0, errs
	case "webhook":
		// WebhookAdapter.validateConfig: required url, HTTPS-only, self check
		// and an optional JSON template.
		errs := s.validateFields(channelType, cfg)
		if rawURL := valueOf(cfg, "url"); rawURL != "" {
			parsed, ok := parseWebhookURL(rawURL)
			if !ok {
				errs = setFieldError(errs, "url", "请求地址格式不正确")
				// Node keeps validating against a placeholder URL, so no other
				// url error can be produced for an unparsable value.
			} else {
				if parsed.Scheme != "https" {
					errs = setFieldError(errs, "url", "请求地址必须为 HTTPS")
				}
				if s.pointsToSelf(parsed) {
					errs = setFieldError(errs, "url", "请求地址不能指向本服务")
				}
			}
		}
		if template := valueOf(cfg, "other"); template != "" {
			var probe any
			if err := json.Unmarshal([]byte(template), &probe); err != nil {
				errs = setFieldError(errs, "other", "请求模板必须为合法 JSON")
			}
		}
		return len(errs) == 0, errs
	default:
		// Every other adapter delegates to validateFields.
		errs := s.validateFields(channelType, cfg)
		return len(errs) == 0, errs
	}
}

// validateFields mirrors adapter.base.ts validateFields: a required field whose
// trimmed value is empty produces `${label} 不能为空`.
func (s *Service) validateFields(channelType string, cfg map[string]string) []FieldError {
	descriptor, ok := lookupDescriptor(channelType)
	if !ok {
		return nil
	}
	var errs []FieldError
	for _, field := range descriptor.ConfigSchema.Fields {
		if !field.Required {
			continue
		}
		if strings.TrimSpace(valueOf(cfg, field.Key)) != "" {
			continue
		}
		errs = append(errs, FieldError{Key: field.Key, Message: field.Label + " 不能为空"})
	}
	return errs
}

// setFieldError mirrors assignment into the JS errors record: an existing key
// keeps its original position and gets the new message, a new key is appended.
func setFieldError(errs []FieldError, key, message string) []FieldError {
	for i := range errs {
		if errs[i].Key == key {
			errs[i].Message = message
			return errs
		}
	}
	return append(errs, FieldError{Key: key, Message: message})
}

func valueOf(cfg map[string]string, key string) string {
	if cfg == nil {
		return ""
	}
	return cfg[key]
}

var (
	emailPattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
	numericID    = regexp.MustCompile(`^\d+$`)
)

// allNumericIDs reports whether every comma separated part is all digits.
func allNumericIDs(raw string) bool {
	for _, part := range strings.Split(raw, ",") {
		if !numericID.MatchString(strings.TrimSpace(part)) {
			return false
		}
	}
	return true
}

// parseWebhookURL mirrors `new URL(raw)`: a relative reference or an explicit
// non-authority URL is a format error.
func parseWebhookURL(raw string) (*url.URL, bool) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, false
	}
	if parsed.Scheme == "" {
		return nil, false
	}
	if parsed.Scheme == "http" || parsed.Scheme == "https" {
		if parsed.Host == "" {
			return nil, false
		}
	}
	return parsed, true
}

// pointsToSelf mirrors WebhookAdapter.pointsToSelf: the configured public base
// host, or a loopback host on the process port.
func (s *Service) pointsToSelf(target *url.URL) bool {
	if s.publicBaseURL != "" {
		if base, err := url.Parse(s.publicBaseURL); err == nil && base.Host == target.Host {
			return true
		}
	}
	port := target.Port()
	hostname := target.Hostname()
	if port != s.port {
		return false
	}
	switch hostname {
	case "localhost", "127.0.0.1", "::1", "[::1]":
		return true
	}
	return false
}
