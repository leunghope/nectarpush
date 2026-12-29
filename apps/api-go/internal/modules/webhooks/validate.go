package webhooks

import (
	"fmt"
	"sort"
	"strings"
)

// Issue is one entry of the `details` payload the Zod pipe reports
// (apps/api/src/common/zod.pipe.ts: { field, message }).
type Issue struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Zod default message texts, copied verbatim from the Zod 3 English locale so
// the envelope stays byte-identical to Node's.
const (
	zodRequired       = "Required"
	zodStringTooShort = "String must contain at least 1 character(s)"
	zodStringTooLong  = "String must contain at most %d character(s)"
	// zodRecordKey is the record rule's value bound: ruleValue =
	// z.string().max(500) in webhooks.controller.ts.
	zodRuleValueMax = 500
	// zodNameMax is the name/target_channel bound (z.string().min(1).max(20)).
	zodNameMax = 20
)

// UpsertBody is the subset of POST /api/webhooks the Zod layer validates.
type UpsertBody struct {
	Name          string
	TargetChannel string
	ExtractRule   map[string]string
}

// UpdateBody is the subset of PATCH /api/webhooks/{id} the Zod layer validates.
// Pointer fields distinguish "absent" (skip) from "present" (validate), which
// the generated *string request fields preserve.
type UpdateBody struct {
	Name          *string
	TargetChannel *string
	ExtractRule   *map[string]string
}

// ValidateUpsert mirrors UpsertSchema in webhooks.controller.ts:
//
//	name:           z.string().min(1).max(20)
//	target_channel: z.string().min(1).max(20)
//	enabled:        z.boolean().optional()
//	extract_rule:   z.record(z.string().max(500))            (required)
//	construct_rule: z.object({title?,description?,content?,url?})  (required)
//
// The generated request struct cannot tell an absent string from an empty one,
// so an empty name/target_channel is reported as Required — the message Node
// emits for the far more common absent-field case (same convention as the
// channels module). extract_rule is distinguishable: a missing key decodes to a
// nil map and is Required, while `{}` decodes to a non-nil empty map and is a
// valid record.
func ValidateUpsert(body UpsertBody) []Issue {
	var issues []Issue
	issues = append(issues, validateRequiredString("name", body.Name)...)
	issues = append(issues, validateRequiredString("target_channel", body.TargetChannel)...)
	if body.ExtractRule == nil {
		issues = append(issues, Issue{Field: "extract_rule", Message: zodRequired})
	} else {
		issues = append(issues, validateExtractRule("extract_rule", body.ExtractRule)...)
	}
	return issues
}

// ValidateUpdate mirrors UpdateSchema: every field optional, but a present
// name/target_channel still carries the min(1)/max(20) bounds and a present
// extract_rule still validates its values.
func ValidateUpdate(body UpdateBody) []Issue {
	var issues []Issue
	if body.Name != nil {
		issues = append(issues, validateOptionalString("name", *body.Name)...)
	}
	if body.TargetChannel != nil {
		issues = append(issues, validateOptionalString("target_channel", *body.TargetChannel)...)
	}
	if body.ExtractRule != nil {
		issues = append(issues, validateExtractRule("extract_rule", *body.ExtractRule)...)
	}
	return issues
}

// validateRequiredString applies min(1)/max(20) to a required field whose
// absence and emptiness are indistinguishable.
func validateRequiredString(field, value string) []Issue {
	if jsStringLength(value) == 0 {
		return []Issue{{Field: field, Message: zodRequired}}
	}
	if jsStringLength(value) > zodNameMax {
		return []Issue{{Field: field, Message: fmt.Sprintf(zodStringTooLong, zodNameMax)}}
	}
	return nil
}

// validateOptionalString applies min(1)/max(20) to a present optional field.
func validateOptionalString(field, value string) []Issue {
	if jsStringLength(value) == 0 {
		return []Issue{{Field: field, Message: zodStringTooShort}}
	}
	if jsStringLength(value) > zodNameMax {
		return []Issue{{Field: field, Message: fmt.Sprintf(zodStringTooLong, zodNameMax)}}
	}
	return nil
}

// validateExtractRule reproduces z.record(z.string().max(500)): every value must
// fit in 500 UTF-16 code units, and the issue path is `extract_rule.<key>`.
// Keys are visited in sorted order because Zod iterates the object's insertion
// order, which the decoded Go map cannot recover; sorting keeps the message
// deterministic at the cost of a different order when several values are too
// long.
func validateExtractRule(prefix string, rule map[string]string) []Issue {
	keys := make([]string, 0, len(rule))
	for key := range rule {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var issues []Issue
	for _, key := range keys {
		if jsStringLength(rule[key]) <= zodRuleValueMax {
			continue
		}
		issues = append(issues, Issue{
			Field:   prefix + "." + key,
			Message: fmt.Sprintf(zodStringTooLong, zodRuleValueMax),
		})
	}
	return issues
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

// ZodBodyRequired renders the single issue the Zod pipe reports when the whole
// body is missing (`path.join('.') || '(body)'` becomes `(body)`).
func ZodBodyRequired() *Error {
	return zodValidationError([]Issue{{Field: "(body)", Message: zodRequired}})
}

// ZodValidationError exposes the Zod pipe error to the HTTP layer.
func ZodValidationError(issues []Issue) *Error {
	return zodValidationError(issues)
}
