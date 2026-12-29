package webhooks

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	corechannels "github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// ConstructRule is the message template set of a webhook. It mirrors the
// `construct_rule` object of the contract (WebhookConstructRule); a nil field
// means "not configured" and stays absent from the produced message, which is
// how Node's `tpl === undefined ? undefined : ...` behaves.
type ConstructRule struct {
	Title       *string
	Description *string
	Content     *string
	URL         *string
}

// templatePattern is the construct_rule placeholder grammar from
// apps/api/src/modules/webhooks/rules.ts:
//
//	tpl.replace(/\$(\w+)|\{\{\s*(\w+)\s*\}\}/g, (_m, dollar, braces) => vars[dollar ?? braces ?? ''] ?? '')
//
// Go's `\w` and JS's `\w` are the same ASCII class, and the alternative order
// matters: `$name` wins over `{{ name }}` only because it comes first.
var templatePattern = regexp.MustCompile(`\$(\w+)|\{\{\s*(\w+)\s*\}\}`)

// arrayIndexPattern rewrites `[123]` into `.123`, mirroring
// `path.replace(/\[(\d+)\]/g, '.$1')`.
var arrayIndexPattern = regexp.MustCompile(`\[(\d+)\]`)

// ReadJSONPath extracts one value out of the trigger payload, reproducing
// rules.ts readJsonPath:
//
//   - a blank path or `$` returns the whole payload;
//   - a leading `$` and then a leading `.` are dropped;
//   - `[n]` and `.n` are equivalent array indexes;
//   - a missing key, a null leaf, an out-of-range index or a type mismatch all
//     yield the empty string (never an error).
//
// Node throws away empty segments (`split('.').filter(Boolean)`), so `a..b`
// reads `a.b`; that is preserved here.
func ReadJSONPath(payload any, path string) string {
	raw := strings.TrimSpace(path)
	if raw == "" || raw == "$" {
		return stringifyLeaf(payload)
	}
	trimmed := strings.TrimPrefix(raw, "$")
	trimmed = strings.TrimPrefix(trimmed, ".")
	trimmed = arrayIndexPattern.ReplaceAllString(trimmed, ".$1")

	segments := make([]string, 0, 8)
	for _, segment := range strings.Split(trimmed, ".") {
		if segment == "" {
			continue
		}
		segments = append(segments, segment)
	}

	current := payload
	for _, segment := range segments {
		switch node := current.(type) {
		case []any:
			index, ok := parseIndex(segment)
			if !ok || index < 0 || index >= len(node) {
				return ""
			}
			current = node[index]
		case map[string]any:
			value, ok := node[segment]
			if !ok {
				return ""
			}
			current = value
		default:
			return ""
		}
	}
	return stringifyLeaf(current)
}

// parseIndex mirrors `Number(segment)` plus `Number.isInteger`: only plain
// decimal digits are accepted, so "1.5", "1e2", "abc" and "" all miss.
func parseIndex(segment string) (int, bool) {
	if segment == "" {
		return 0, false
	}
	index, err := strconv.Atoi(segment)
	if err != nil {
		return 0, false
	}
	return index, true
}

// stringifyLeaf mirrors rules.ts stringifyLeaf: null/undefined become ”,
// objects and arrays become their JSON encoding (and ” if that fails), and
// anything else becomes String(value).
func stringifyLeaf(value any) string {
	switch leaf := value.(type) {
	case nil:
		return ""
	case string:
		return leaf
	case bool:
		if leaf {
			return "true"
		}
		return "false"
	case map[string]any, []any:
		encoded, err := json.Marshal(leaf)
		if err != nil {
			return ""
		}
		return string(encoded)
	case float64:
		return formatJSNumber(leaf)
	case float32:
		return formatJSNumber(float64(leaf))
	case int:
		return strconv.Itoa(leaf)
	case int64:
		return strconv.FormatInt(leaf, 10)
	case int32:
		return strconv.FormatInt(int64(leaf), 10)
	case json.Number:
		return leaf.String()
	default:
		return fmt.Sprint(leaf)
	}
}

// formatJSNumber renders a JSON number the way JavaScript's String(number)
// does: integral values have no fractional part, and a small exponent loses
// its zero padding ("1e-7", not Go's "1e-07").
func formatJSNumber(value float64) string {
	switch {
	case value == 0:
		return "0" // String(-0) === "0"
	case value == math.Trunc(value) && math.Abs(value) < 1e21:
		return strconv.FormatInt(int64(value), 10)
	default:
		return normalizeExponent(strconv.FormatFloat(value, 'g', -1, 64))
	}
}

// normalizeExponent strips leading zeros from the exponent of a formatted
// float so "1e-07" becomes "1e-7" like String(1e-7).
func normalizeExponent(text string) string {
	position := strings.IndexAny(text, "eE")
	if position < 0 {
		return text
	}
	mantissa, exponent := text[:position], text[position+1:]
	sign := ""
	if strings.HasPrefix(exponent, "+") || strings.HasPrefix(exponent, "-") {
		sign, exponent = exponent[:1], exponent[1:]
	}
	exponent = strings.TrimLeft(exponent, "0")
	if exponent == "" {
		exponent = "0"
	}
	return mantissa + "e" + sign + exponent
}

// ExtractVars mirrors rules.ts extractVars: every configured key is resolved
// against the payload, and unresolvable keys become the empty string.
func ExtractVars(payload any, extract map[string]string) map[string]string {
	vars := make(map[string]string, len(extract))
	for key, path := range extract {
		vars[key] = ReadJSONPath(payload, path)
	}
	return vars
}

// ConstructMessage mirrors rules.ts constructMessage: each configured template
// is filled from vars, placeholders without a matching variable collapse to ”,
// and the render mode is always markdown.
func ConstructMessage(rule ConstructRule, vars map[string]string) corechannels.Message {
	return corechannels.Message{
		Title:       fillTemplate(rule.Title, vars),
		Description: fillTemplate(rule.Description, vars),
		Content:     fillTemplate(rule.Content, vars),
		URL:         fillTemplate(rule.URL, vars),
		RenderMode:  corechannels.RenderMarkdown,
	}
}

// fillTemplate substitutes `$key` and `{{ key }}` placeholders. A nil template
// stays nil (JSON-absent field); a template without placeholders is returned
// unchanged.
func fillTemplate(template *string, vars map[string]string) *string {
	if template == nil {
		return nil
	}
	text := *template
	matches := templatePattern.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		filled := text
		return &filled
	}
	var builder strings.Builder
	last := 0
	for _, match := range matches {
		builder.WriteString(text[last:match[0]])
		name := ""
		switch {
		case match[2] >= 0:
			name = text[match[2]:match[3]]
		case match[4] >= 0:
			name = text[match[4]:match[5]]
		}
		builder.WriteString(vars[name])
		last = match[1]
	}
	builder.WriteString(text[last:])
	filled := builder.String()
	return &filled
}

// jsStringLength counts UTF-16 code units, matching Zod's .min()/.max() checks
// which operate on JavaScript string length.
func jsStringLength(value string) int {
	return len(utf16.Encode([]rune(value)))
}
