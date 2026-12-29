package messages

import (
	"fmt"
	"net/url"
	"strings"
	"unicode/utf16"
)

// This file reproduces the two Zod schemas in
// apps/api/src/modules/messages/messages.controller.ts:24-39 with the same
// error texts the ZodValidationPipe publishes
// (apps/api/src/common/zod.pipe.ts:18-30): `参数校验失败：` followed by
// `"<field> <zod message>"` joined with `；`.
//
// Two deviations are structural and documented in
// docs/qa-evidence/go-migration/t3.3-run.txt:
//
//   - A body that is not a JSON object (null, array, plain text) and a missing
//     required `channel` are rejected by the generated request binder before
//     this code runs; Node answers 422 `参数校验失败：(body) Expected object...`
//     or `参数校验失败：channel Required` instead.
//   - A non-string field (e.g. `"channel": 5`) is also a binding error, where
//     Node answers 422 `channel Expected string, received number`.
//
// Length limits count UTF-16 code units, matching JavaScript's String.length
// (Zod's .min()/.max() use it): an astral character counts twice.

// zod enum message format for z.enum([...]) failures.
const zodEnumMessageTemplate = "Invalid enum value. Expected 'markdown' | 'code' | 'raw', received '%s'"

// SendInput is the validated send body, mirroring z.infer<typeof SendSchema>.
// Async is a pointer because the JSON binder distinguishes absent from false.
type SendInput struct {
	Channel     string
	Title       *string
	Description *string
	Content     *string
	URL         *string
	To          *string
	RenderMode  *string
	Async       *bool
}

// UpdateInput is the validated update body, mirroring z.infer<typeof
// UpdateSchema>. Every field is optional; a non-nil field is written even when
// it is an empty string (Node: `data.title !== undefined ? ... : {}`).
type UpdateInput struct {
	Title       *string
	Description *string
	Content     *string
	URL         *string
	RenderMode  *string
}

// ValidateSend mirrors ZodValidationPipe(SendSchema). It collects every issue in
// schema order, like Zod does, and joins them into one 422 message.
func ValidateSend(input SendInput) error {
	issues := make([]FieldIssue, 0, 4)
	if length := jsLength(input.Channel); length < 1 {
		issues = append(issues, FieldIssue{Field: "channel", Message: "String must contain at least 1 character(s)"})
	} else if length > 20 {
		issues = append(issues, FieldIssue{Field: "channel", Message: "String must contain at most 20 character(s)"})
	}
	if input.Title != nil && jsLength(*input.Title) > 512 {
		issues = append(issues, FieldIssue{Field: "title", Message: "String must contain at most 512 character(s)"})
	}
	if input.URL != nil && !isURL(*input.URL) {
		issues = append(issues, FieldIssue{Field: "url", Message: "Invalid url"})
	}
	if input.To != nil && jsLength(*input.To) > 256 {
		issues = append(issues, FieldIssue{Field: "to", Message: "String must contain at most 256 character(s)"})
	}
	if input.RenderMode != nil && !validRenderMode(*input.RenderMode) {
		issues = append(issues, FieldIssue{
			Field:   "render_mode",
			Message: fmt.Sprintf(zodEnumMessageTemplate, *input.RenderMode),
		})
	}
	return zodError(issues)
}

// ValidateUpdate mirrors ZodValidationPipe(UpdateSchema).
func ValidateUpdate(input UpdateInput) error {
	issues := make([]FieldIssue, 0, 3)
	if input.Title != nil && jsLength(*input.Title) > 512 {
		issues = append(issues, FieldIssue{Field: "title", Message: "String must contain at most 512 character(s)"})
	}
	if input.URL != nil && !isURL(*input.URL) {
		issues = append(issues, FieldIssue{Field: "url", Message: "Invalid url"})
	}
	if input.RenderMode != nil && !validRenderMode(*input.RenderMode) {
		issues = append(issues, FieldIssue{
			Field:   "render_mode",
			Message: fmt.Sprintf(zodEnumMessageTemplate, *input.RenderMode),
		})
	}
	return zodError(issues)
}

// zodError renders the joined issue list plus the details array, or nil when
// everything passed.
func zodError(issues []FieldIssue) error {
	if len(issues) == 0 {
		return nil
	}
	parts := make([]string, len(issues))
	for index, issue := range issues {
		parts[index] = issue.Field + " " + issue.Message
	}
	return newValidationWithDetails("参数校验失败："+strings.Join(parts, "；"), issues)
}

// validRenderMode reports whether value is one of the enum members.
func validRenderMode(value string) bool {
	switch value {
	case "markdown", "code", "raw":
		return true
	default:
		return false
	}
}

// jsLength counts UTF-16 code units, matching JavaScript's String.length.
func jsLength(value string) int {
	if isASCII(value) {
		return len(value)
	}
	return len(utf16.Encode([]rune(value)))
}

// isASCII is a fast path for the overwhelmingly common case.
func isASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] >= 0x80 {
			return false
		}
	}
	return true
}

// isURL mirrors Zod's z.string().url() (which defers to `new URL(value)`):
// a scheme is mandatory and the WHATWG "special" schemes additionally need a
// host, so "https://" and "//host/x" fail while "mailto:a@b.c" passes.
//
// net/url is more permissive than the WHATWG parser in corners this endpoint
// never publishes; the cases the contract exercises (absolute http(s) URLs,
// "not-a-url", "") all agree.
func isURL(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "ftp", "ws", "wss", "file":
		return parsed.Host != ""
	default:
		return true
	}
}
