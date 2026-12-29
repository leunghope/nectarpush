package channels

import (
	"strconv"
	"strings"
)

// formatInt renders an int64 without importing strconv at every call site.
func formatInt(value int64) string {
	return strconv.FormatInt(value, 10)
}

// parseFiniteInt mirrors `Number(text)` followed by `Number.isFinite`: only a
// plain base-10 integer is accepted, so "", "12abc", "1.5" and "NaN" are
// dropped instead of silently becoming 0 or a float.
func parseFiniteInt(text string) (int64, bool) {
	if text == "" {
		return 0, false
	}
	for _, char := range text {
		if char < '0' || char > '9' {
			return 0, false
		}
	}
	value, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}
