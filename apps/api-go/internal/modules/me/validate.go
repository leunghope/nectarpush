package me

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// This file reproduces the Zod schemas in me.controller.ts: the same rules, the
// same issue order (schema key order) and the same English issue messages,
// because the unified exception filter echoes both the joined message and the
// details array.
//
// One structural limit comes with the generated request struct: MeUpdateRequest
// uses plain *string for the nullable keys, so absent and null both arrive as
// nil and both pass validation (Node would too: `.optional()` accepts an absent
// key and `.nullable()` accepts null).
//
// The email union in MeUpdateSchema is `z.union([trimmed email, '', null])`.
// Measured on Node: a string that is not a usable address still reports the
// string branch's own issue ("Invalid email", or the max-length text past 254
// characters), because the other two options only ever accept '' and null.
// Only a non-string value falls through to the union's generic "Invalid input",
// and that value never reaches these validators (the generated binder rejects
// it first), so a present string is validated exactly like the plain
// `z.string().trim().email().max(254)` used by POST /api/me/email/verification.

// zod issue messages, verbatim from zod 3.25.76.
const (
	zodMessageRequired    = "Required"
	zodMessageInvalidMail = "Invalid email"
)

// zodMinMessage mirrors ZodString#min.
func zodMinMessage(n int) string {
	return fmt.Sprintf("String must contain at least %d character(s)", n)
}

// zodMaxMessage mirrors ZodString#max.
func zodMaxMessage(n int) string {
	return fmt.Sprintf("String must contain at most %d character(s)", n)
}

// zodLengthMessage mirrors ZodString#length.
func zodLengthMessage(n int) string {
	return fmt.Sprintf("String must contain exactly %d character(s)", n)
}

// validator collects issues in schema key order.
type validator struct {
	issues []Detail
}

// issue appends one issue, mirroring ZodIssue.path.join('.') || '(body)'.
func (v *validator) issue(field, message string) {
	if field == "" {
		field = "(body)"
	}
	v.issues = append(v.issues, Detail{Field: field, Message: message})
}

// optionalString mirrors z.string().max(max).optional(): nil means the key was
// absent and passes; a present value is length-checked.
func (v *validator) optionalString(field string, value *string, max int) {
	if value == nil {
		return
	}
	if utf8.RuneCountInString(*value) > max {
		v.issue(field, zodMaxMessage(max))
	}
}

// optionalBounded mirrors z.string().min(min).max(max).optional().
func (v *validator) optionalBounded(field string, value *string, min, max int) {
	if value == nil {
		return
	}
	length := utf8.RuneCountInString(*value)
	if length < min {
		v.issue(field, zodMinMessage(min))
		return
	}
	if length > max {
		v.issue(field, zodMaxMessage(max))
	}
}

// optionalExact mirrors z.string().length(n).optional().
func (v *validator) optionalExact(field string, value *string, length int) {
	if value == nil {
		return
	}
	if utf8.RuneCountInString(*value) != length {
		v.issue(field, zodLengthMessage(length))
	}
}

// optionalEmailUnion mirrors
// `z.union([z.string().trim().email().max(254), z.literal(”), z.null()]).optional()`.
// A nil pointer is an absent (or null) key and passes; a present empty string is
// the literal(”) option and passes; anything else is judged by the string
// branch, whose issue text is what Node reports.
func (v *validator) optionalEmailUnion(field string, value *string) {
	if value == nil || *value == "" {
		return
	}
	trimmed := strings.TrimSpace(*value)
	if !isZodEmail(trimmed) {
		v.issue(field, zodMessageInvalidMail)
		return
	}
	if utf8.RuneCountInString(trimmed) > 254 {
		v.issue(field, zodMaxMessage(254))
	}
}

// requiredEmail mirrors `z.string().trim().email().max(254)` for a required key.
// The generated request struct cannot tell a missing `email` key from an empty
// one, so the empty value is validated rather than reported as Required: Zod's
// own answer for a present empty string is "Invalid email", and that is the
// reachable case (the missing-key answer is a binder-level artefact shared by
// every module, see the file comment).
func (v *validator) requiredEmail(field, value string) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		v.issue(field, zodMessageInvalidMail)
		return
	}
	if !isZodEmail(trimmed) {
		v.issue(field, zodMessageInvalidMail)
	}
	if utf8.RuneCountInString(trimmed) > 254 {
		v.issue(field, zodMaxMessage(254))
	}
}

// err returns the 422 failure, or nil when nothing failed.
func (v *validator) err() error {
	if len(v.issues) == 0 {
		return nil
	}
	return newValidationError(v.issues)
}

// Zod's email regex (zod 3.25.76, packages/zod/src/v3/types.ts):
//
//	/^(?!\.)(?!.*\.\.)([A-Z0-9_'+\-\.]*)[A-Z0-9_+-]@([A-Z0-9][A-Z0-9\-]*\.)+[A-Z]{2,}$/i
//
// isZodEmail reproduces it with the two lookaheads hoisted into string checks.
var (
	zodEmailLocal  = regexp.MustCompile(`^[A-Za-z0-9_'+.-]*[A-Za-z0-9_+-]$`)
	zodEmailDomain = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]*\.)+[A-Za-z]{2,}$`)
)

// isZodEmail reports whether value satisfies Zod's email pattern.
func isZodEmail(value string) bool {
	// (?!\.) — no leading dot; (?!.*\.\.) — no consecutive dots anywhere.
	if strings.HasPrefix(value, ".") || strings.Contains(value, "..") {
		return false
	}
	// The pattern allows exactly one @: the local class excludes it and the
	// domain part is dot-separated labels.
	at := strings.IndexByte(value, '@')
	if at < 0 || at != strings.LastIndexByte(value, '@') {
		return false
	}
	local, domain := value[:at], value[at+1:]
	return zodEmailLocal.MatchString(local) && zodEmailDomain.MatchString(domain)
}

// ValidateUpdate mirrors MeUpdateSchema, in schema key order:
//
//	username        z.string().min(1).max(12).optional()
//	display_name    z.string().max(20).optional()
//	old_password    z.string().optional()
//	password        z.string().min(8).max(20).optional()
//	default_channel z.string().max(20).nullable().optional()
//	email           z.union([z.string().trim().email().max(254), z.literal(''), z.null()]).optional()
//	email_code      z.string().length(6).optional()
func ValidateUpdate(input UpdateInput) error {
	v := &validator{}
	v.optionalBounded("username", input.Username, 1, 12)
	v.optionalString("display_name", input.DisplayName, 20)
	v.optionalBounded("password", input.Password, 8, 20)
	v.optionalString("default_channel", input.DefaultChannel, 20)
	v.optionalEmailUnion("email", input.Email)
	v.optionalExact("email_code", input.EmailCode, 6)
	return v.err()
}

// ValidateEmailChange mirrors EmailChangeSchema:
//
//	email: z.string().trim().email().max(254)
func ValidateEmailChange(email string) error {
	v := &validator{}
	v.requiredEmail("email", email)
	return v.err()
}

// ValidatePushSettings mirrors PushSettingsSchema:
//
//	default_channel: z.string().max(20).nullable().optional()
func ValidatePushSettings(defaultChannel *string) error {
	v := &validator{}
	v.optionalString("default_channel", defaultChannel, 20)
	return v.err()
}

// BodyRequired is the 422 Node's ZodValidationPipe emits when the whole body is
// missing ("参数校验失败：(body) Required"). The handler calls it defensively
// when the binder handed it no body at all.
func BodyRequired() *Error {
	return newValidationError([]Detail{{Field: "(body)", Message: zodMessageRequired}})
}
