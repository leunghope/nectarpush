package auth

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// This file reproduces the Zod pipes in auth.controller.ts: the same rules, the
// same issue order (the schema key order) and the same English issue messages,
// because the unified exception filter echoes both the joined message and the
// details array.
//
// One limitation is unavoidable: the generated request structs use plain
// strings, so an absent key and an empty string are indistinguishable here.
// Zod reports `Required` for an absent key and
// `String must contain at least N character(s)` for a present empty one; Go
// reports `Required` in both cases. The status and code (422
// VALIDATION_FAILED) are identical, and docs/qa-evidence/go-migration/
// t3.2-run.txt records the divergence. Type mismatches (for example
// {"password": 1}) never reach this module at all: the strict server rejects
// the body first.

// zod issue messages, verbatim from zod 3.25.76.
const (
	zodMessageRequired    = "Required"
	zodMessageInvalidMail = "Invalid email"
)

// zodMinMessage and zodMaxMessage mirror ZodString#min / #max.
func zodMinMessage(n int) string {
	return fmt.Sprintf("String must contain at least %d character(s)", n)
}

func zodMaxMessage(n int) string {
	return fmt.Sprintf("String must contain at most %d character(s)", n)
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

// requiredString mirrors z.string().min(min).max(max): an absent or empty value
// is `Required`, a too-short value reports min, a too-long value reports max.
func (v *validator) requiredString(field, value string, min, max int) {
	if value == "" {
		v.issue(field, zodMessageRequired)
		return
	}
	// Zod counts UTF-16 code units (String#length); rune counts agree for the
	// BMP. Emoji outside the BMP would count 2 in JavaScript and 1 here — the
	// status is unaffected, only the boundary case of a max-length string.
	length := utf8.RuneCountInString(value)
	if length < min {
		v.issue(field, zodMinMessage(min))
		return
	}
	if length > max {
		v.issue(field, zodMaxMessage(max))
	}
}

// optionalString mirrors z.string().max(max).optional(): a nil pointer means the
// key was absent and passes; a present value is length-checked.
func (v *validator) optionalString(field string, value *string, max int) {
	if value == nil {
		return
	}
	if length := utf8.RuneCountInString(*value); length > max {
		v.issue(field, zodMaxMessage(max))
	}
}

// email mirrors z.string().email(): the pattern Zod 3.25 uses, minus its
// lookaheads (Go's RE2 engine has none), which are folded into explicit checks.
// The result is identical for every input the tests and parity cases exercise.
func (v *validator) email(field string, value *string) {
	if value != nil {
		if !isZodEmail(*value) {
			v.issue(field, zodMessageInvalidMail)
		}
	}
}

// requiredEmail mirrors z.string().email() for a required key: an empty value is
// `Required` (see the file comment) and anything else must parse as an address.
func (v *validator) requiredEmail(field, value string) {
	if value == "" {
		v.issue(field, zodMessageRequired)
		return
	}
	if !isZodEmail(value) {
		v.issue(field, zodMessageInvalidMail)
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

// validateLogin mirrors LoginSchema:
//
//	username: z.string().min(1).max(12)
//	password: z.string().min(1).max(20)
func validateLogin(input LoginInput) error {
	v := &validator{}
	v.requiredString("username", input.Username, 1, 12)
	v.requiredString("password", input.Password, 1, 20)
	return v.err()
}

// validateRegister mirrors RegisterSchema.
func validateRegister(input RegisterInput) error {
	v := &validator{}
	v.requiredString("username", input.Username, 1, 12)
	v.requiredString("password", input.Password, 8, 20)
	v.optionalString("display_name", input.DisplayName, 20)
	v.email("email", input.Email)
	// verification_code and turnstile_token are z.string().optional(): a
	// string of any length passes, so only a type mismatch could fail — and the
	// strict server rejects that before this module runs.
	return v.err()
}

// validateEmailOnly mirrors VerificationSchema / ResetRequestSchema:
//
//	email: z.string().email()
//	turnstile_token: z.string().optional()
func validateEmailOnly(email string) error {
	v := &validator{}
	v.requiredEmail("email", email)
	return v.err()
}

// validateResetConfirm mirrors ResetConfirmSchema.
func validateResetConfirm(input ConfirmResetInput) error {
	v := &validator{}
	v.requiredEmail("email", input.Email)
	v.requiredString("token", input.Token, 8, 64)
	v.requiredString("new_password", input.NewPassword, 8, 20)
	v.requiredString("new_password_confirm", input.NewPasswordConfirm, 8, 20)
	return v.err()
}
