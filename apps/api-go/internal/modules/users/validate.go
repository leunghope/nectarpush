package users

import (
	"fmt"
	"strings"
	"unicode/utf16"
)

// Issue is one entry of the `details` payload the Zod pipe reports
// (apps/api/src/common/zod.pipe.ts: { field, message }).
type Issue struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Zod default messages for the checks this layer can still perform after the
// generated binder decoded the body. Type mismatches (and explicit nulls) are
// rejected earlier by the binder with a 400 envelope — documented deviation.
const (
	zodRequired       = "Required"
	zodStringTooShort = "String must contain at least %d character(s)"
	zodStringTooLong  = "String must contain at most %d character(s)"
)

// zodValidationError reproduces the Zod pipe envelope:
//
//	message = `参数校验失败：${details.map(d => `${d.field} ${d.message}`).join('；')}`
//	details = [{ field, message }]
func zodValidationError(issues []Issue) *Error {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		parts = append(parts, issue.Field+" "+issue.Message)
	}
	err := newError(CodeValidationFailed, "参数校验失败："+strings.Join(parts, "；"))
	err.Details = issues
	return err
}

// ZodValidationError exposes the Zod-pipe error for the HTTP layer.
func ZodValidationError(issues []Issue) *Error { return zodValidationError(issues) }

// ZodBodyRequired renders the single issue Node's Zod pipe reports when the
// whole body is undefined (`path.join('.') || '(body)'` becomes `(body)`).
func ZodBodyRequired() *Error {
	return zodValidationError([]Issue{{Field: "(body)", Message: zodRequired}})
}

// jsStringLength counts UTF-16 code units, matching JavaScript's String#length
// used by Zod's .min()/.max() checks.
func jsStringLength(value string) int {
	return len(utf16.Encode([]rune(value)))
}

// enumMessage renders Zod's enum failure text, e.g.
//
//	Invalid enum value. Expected 'user' | 'admin' | 'root', received 'boss'
func enumMessage(allowed []string, received string) string {
	quoted := make([]string, 0, len(allowed))
	for _, value := range allowed {
		quoted = append(quoted, "'"+value+"'")
	}
	return fmt.Sprintf("Invalid enum value. Expected %s, received '%s'", strings.Join(quoted, " | "), received)
}

// Roles is the ordered role enum of CreateSchema.
var Roles = []string{"user", "admin", "root"}

// ValidateCreate mirrors CreateSchema in users.controller.ts:
//
//	username: z.string().min(1).max(12)
//	password: z.string().min(8).max(20)
//	display_name: z.string().max(20).optional()
//	role: z.enum(['user', 'admin', 'root']).optional()
//
// The generated request struct uses a plain string for username/password, so
// "absent" and "empty" are indistinguishable; empty is reported as Required,
// which is the message Node emits for the far more common absent-field case.
func ValidateCreate(input CreateInput) []Issue {
	var issues []Issue
	issues = append(issues, validateRequiredString("username", input.Username, 1, 12)...)
	issues = append(issues, validateRequiredString("password", input.Password, 8, 20)...)
	if input.DisplayName != nil {
		issues = append(issues, validateMaxLength("display_name", *input.DisplayName, 20)...)
	}
	if input.Role != nil {
		issues = append(issues, validateEnum("role", *input.Role, Roles)...)
	}
	return issues
}

// ValidateUpdate mirrors UpdateSchema in users.controller.ts:
//
//	username: z.string().min(1).max(12).optional()
//	display_name: z.string().max(20).optional()
//	password: z.string().min(8).max(20).optional()
func ValidateUpdate(input UpdateInput) []Issue {
	var issues []Issue
	if input.Username != nil {
		issues = append(issues, validateOptionalString("username", *input.Username, 1, 12)...)
	}
	if input.DisplayName != nil {
		issues = append(issues, validateMaxLength("display_name", *input.DisplayName, 20)...)
	}
	if input.Password != nil {
		issues = append(issues, validateOptionalString("password", *input.Password, 8, 20)...)
	}
	return issues
}

// ValidateManage mirrors ManageSchema in users.controller.ts:
//
//	action: z.enum([...the eight actions...])
func ValidateManage(action string) []Issue {
	return validateEnum("action", action, Actions)
}

// ValidateRestore mirrors RestoreSchema in users.controller.ts:
//
//	username: z.string().min(1).max(12).optional()
func ValidateRestore(input RestoreInput) []Issue {
	if input.Username == nil {
		return nil
	}
	return validateOptionalString("username", *input.Username, 1, 12)
}

// validateRequiredString applies Zod's .min()/.max() to a required field whose
// zero value cannot be told apart from an absent field: an empty value is
// reported as Required (the message Node emits for absent fields, the dominant
// case), a non-empty but too-short value gets the usual .min() text.
func validateRequiredString(field, value string, min, max int) []Issue {
	length := jsStringLength(value)
	if length == 0 {
		return []Issue{{Field: field, Message: zodRequired}}
	}
	if length < min {
		return []Issue{{Field: field, Message: fmt.Sprintf(zodStringTooShort, min)}}
	}
	return validateMaxLength(field, value, max)
}

// validateOptionalString applies .min(min).max(max) to a present field.
func validateOptionalString(field, value string, min, max int) []Issue {
	if jsStringLength(value) < min {
		return []Issue{{Field: field, Message: fmt.Sprintf(zodStringTooShort, min)}}
	}
	return validateMaxLength(field, value, max)
}

// validateMaxLength applies .max(max) to a present field.
func validateMaxLength(field, value string, max int) []Issue {
	if jsStringLength(value) > max {
		return []Issue{{Field: field, Message: fmt.Sprintf(zodStringTooLong, max)}}
	}
	return nil
}

// validateEnum applies z.enum(allowed) to a required field. An empty value is
// reported as Required (Node only says Required when the key is absent; an
// explicit "" would be an enum failure).
func validateEnum(field, value string, allowed []string) []Issue {
	if value == "" {
		return []Issue{{Field: field, Message: zodRequired}}
	}
	for _, candidate := range allowed {
		if candidate == value {
			return nil
		}
	}
	return []Issue{{Field: field, Message: enumMessage(allowed, value)}}
}
