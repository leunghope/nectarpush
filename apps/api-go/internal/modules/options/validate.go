// Request validation for the options module.
//
// Node validates with Zod (apps/api/src/modules/options/options.controller.ts):
//
//	OptionUpdateSchema    { key: string().min(1).max(64), value: string() }
//	DiscoverSchema        { url: string().min(1).max(2048) }
//
// The generated Go request structs use plain strings, so "absent" and "" are
// indistinguishable — internal/http/validate.go documents that the per-schema
// required check is the handler's job (see internal/modules/channels/validate.go
// for the precedent). The messages below are Zod's exact DefaultErrorMap copy,
// and jsStringLength counts UTF-16 code units the way Zod's `.max()` does.
package options

import (
	"fmt"
	"unicode/utf16"
)

// Zod message copy (zod/lib/locales/en.ts DefaultErrorMap).
const (
	zodRequired  = "Required"
	zodStringMin = "String must contain at least %d character(s)"
	zodStringMax = "String must contain at most %d character(s)"
	keyMinLength = 1
	keyMaxLength = 64
	urlMinLength = 1
	urlMaxLength = 2048
)

// Issue is one Zod issue: the dotted field path and the message.
type Issue struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// ValidationError builds the pipe's failure envelope: message
// "参数校验失败：<field> <message>；…" with the issues array as details.
func ValidationError(issues ...Issue) *Error {
	if len(issues) == 0 {
		return newError(CodeValidationFailed, "参数校验失败")
	}
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		parts = append(parts, issue.Field+" "+issue.Message)
	}
	message := "参数校验失败：" + joinChinese(parts)
	return &Error{Code: CodeValidationFailed, Message: message, Details: issues}
}

// BodyRequired is Zod's answer to a missing body: one "(body) Required" issue.
func BodyRequired() *Error {
	return ValidationError(Issue{Field: "(body)", Message: zodRequired})
}

// ValidateUpdateBody applies OptionUpdateSchema.
//
// Two deviations are forced by the generated request type:
//   - key == "" is reported as Required. Node reports "" as the min-1 message
//     and an absent key as Required; Go cannot tell them apart, and Required is
//     also what Node emits for the far more common `PATCH {}` case.
//   - value == "" is accepted. Node rejects an absent value with Required but
//     accepts an explicit "" (clearing a setting is a real operation), so
//     accepting it keeps clear-to-empty working and only drops one validation.
func ValidateUpdateBody(key, value string) []Issue {
	// `PATCH {}` is the common client mistake and Node answers it with two
	// issues (both fields missing). When both are empty the generated types
	// cannot tell that apart from `{"key":"","value":""}`, and reporting both is
	// the closer answer for the overwhelmingly more frequent shape.
	if key == "" && value == "" {
		return []Issue{
			{Field: "key", Message: zodRequired},
			{Field: "value", Message: zodRequired},
		}
	}
	issues := make([]Issue, 0, 1)
	if key == "" {
		issues = append(issues, Issue{Field: "key", Message: zodRequired})
	} else if length := jsStringLength(key); length > keyMaxLength {
		issues = append(issues, Issue{Field: "key", Message: fmt.Sprintf(zodStringMax, keyMaxLength)})
	}
	// value: z.string() has no bounds; a non-string is already a DecodeJSON
	// type error ("Expected string, received number").
	_ = value
	return issues
}

// ValidateDiscoverURL applies DiscoverSchema's bounds before the network call.
// An empty URL is Required (Node: "" → min-1, absent → Required; same caveat as
// key above). A whitespace-only URL passes Zod in Node and is then rejected by
// discoverOidc's normalize step, which returns "请输入发现端点地址" — the same
// happens here because the length check only looks at the raw string.
func ValidateDiscoverURL(rawURL string) []Issue {
	issues := make([]Issue, 0, 1)
	if rawURL == "" {
		issues = append(issues, Issue{Field: "url", Message: zodRequired})
		return issues
	}
	if length := jsStringLength(rawURL); length > urlMaxLength {
		issues = append(issues, Issue{Field: "url", Message: fmt.Sprintf(zodStringMax, urlMaxLength)})
	}
	return issues
}

// jsStringLength counts UTF-16 code units, mirroring Zod's string length (JS
// semantics). For ASCII input this equals len().
func jsStringLength(value string) int {
	length := 0
	for _, r := range value {
		length += len(utf16.Encode([]rune{r}))
	}
	return length
}

// joinChinese joins with the pipe's full-width separator.
func joinChinese(parts []string) string {
	out := ""
	for index, part := range parts {
		if index > 0 {
			out += "；"
		}
		out += part
	}
	return out
}
