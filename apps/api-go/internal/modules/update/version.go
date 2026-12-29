// Version comparison for the update check.
//
// Mirrors apps/api/src/modules/update/update.service.ts:28-57 exactly. This is
// deliberately *not* semver: Node splits on "." after stripping a leading
// "v", drops pre-release/build metadata at the first "-" or "+", parses each
// segment with Number.parseInt, pops trailing unparsable segments, and compares
// numerically segment by segment with 0 filling the shorter side. That makes
// 1.2.3 < 1.2.10 (numeric, not lexicographic) while "1.2.x" collapses to
// [1 2] and "1.x.3" collapses to [] (never newer).
package update

import (
	"strconv"
	"strings"
)

// versionParts mirrors versionParts(raw: string): number[].
func versionParts(raw string) []int {
	base := strings.TrimSpace(raw)
	if len(base) > 0 && (base[0] == 'v' || base[0] == 'V') {
		base = base[1:]
	}
	if index := strings.IndexAny(base, "-+"); index >= 0 {
		base = base[:index]
	}
	segments := strings.Split(base, ".")
	values := make([]int, 0, len(segments))
	parsed := make([]bool, 0, len(segments))
	for _, segment := range segments {
		value, ok := parseIntPrefix(segment)
		values = append(values, value)
		parsed = append(parsed, ok)
	}
	// while (parts.length && Number.isNaN(last)) parts.pop()
	for len(values) > 0 && !parsed[len(parsed)-1] {
		values = values[:len(values)-1]
		parsed = parsed[:len(parsed)-1]
	}
	// return parts.every(isFinite) ? parts : []
	for _, ok := range parsed {
		if !ok {
			return nil
		}
	}
	return values
}

// isNewerVersion mirrors isNewerVersion(latest, current).
func isNewerVersion(latest, current string) bool {
	newer := versionParts(latest)
	older := versionParts(current)
	if len(newer) == 0 || len(older) == 0 {
		return false
	}
	size := len(newer)
	if len(older) > size {
		size = len(older)
	}
	for index := 0; index < size; index++ {
		left := 0
		if index < len(newer) {
			left = newer[index]
		}
		right := 0
		if index < len(older) {
			right = older[index]
		}
		if left != right {
			return left > right
		}
	}
	return false
}

// parseIntPrefix mirrors Number.parseInt(segment, 10): skip leading
// whitespace, accept one sign, consume leading digits and stop at the first
// non-digit. A segment without digits is NaN (ok=false).
func parseIntPrefix(segment string) (int, bool) {
	text := strings.TrimLeft(segment, " \t\n\v\f\r")
	index := 0
	if index < len(text) && (text[index] == '+' || text[index] == '-') {
		index++
	}
	digits := 0
	for index < len(text) && text[index] >= '0' && text[index] <= '9' {
		index++
		digits++
	}
	if digits == 0 {
		return 0, false
	}
	value, err := strconv.Atoi(text[:index])
	if err != nil {
		// A digit run too long for int64: JS would keep it as a float. Treat it
		// as unparsable, which only ever makes a version "not newer".
		return 0, false
	}
	return value, true
}

// stripVersionPrefix mirrors `.trim().replace(/^v/i, "")`.
func stripVersionPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > 0 && (trimmed[0] == 'v' || trimmed[0] == 'V') {
		return trimmed[1:]
	}
	return trimmed
}
