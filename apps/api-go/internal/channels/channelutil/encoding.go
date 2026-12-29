package channelutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"strconv"
	"strings"
)

// EncodeJSON matches JSON.stringify for HTML characters and the trailing newline.
func EncodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// IsTimeout also recognizes errors wrapped by the HTTP client.
func IsTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// NumberStringValue implements the adapters’ JavaScript numeric coercion.
func NumberStringValue(value string) float64 {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0
	}
	switch trimmed {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	sign := 1.0
	unsigned := trimmed
	if unsigned[0] == '+' || unsigned[0] == '-' {
		if unsigned[0] == '-' {
			sign = -1
		}
		unsigned = unsigned[1:]
		if unsigned == "" {
			return math.NaN()
		}
	}
	// Radix prefixes are accepted by Number(): "0x1f"->31, "0b101"->5, "0o17"->15.
	if len(unsigned) > 2 && (strings.HasPrefix(unsigned, "0x") || strings.HasPrefix(unsigned, "0X")) {
		parsed, err := strconv.ParseUint(unsigned[2:], 16, 64)
		if err != nil {
			return math.NaN()
		}
		return sign * float64(parsed)
	}
	if len(unsigned) > 2 && (strings.HasPrefix(unsigned, "0b") || strings.HasPrefix(unsigned, "0B")) {
		parsed, err := strconv.ParseUint(unsigned[2:], 2, 64)
		if err != nil {
			return math.NaN()
		}
		return sign * float64(parsed)
	}
	if len(unsigned) > 2 && (strings.HasPrefix(unsigned, "0o") || strings.HasPrefix(unsigned, "0O")) {
		parsed, err := strconv.ParseUint(unsigned[2:], 8, 64)
		if err != nil {
			return math.NaN()
		}
		return sign * float64(parsed)
	}
	// Numeric separators are only valid in source literals, not in Number(string).
	if strings.ContainsRune(trimmed, '_') {
		return math.NaN()
	}
	parsed, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return math.NaN()
	}
	return parsed
}

const upperHex = "0123456789ABCDEF"

// EncodeURIComponent escapes UTF-8 bytes as JavaScript does.
func EncodeURIComponent(value string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()"
	var builder strings.Builder
	builder.Grow(len(value))
	for index := 0; index < len(value); index++ {
		byteValue := value[index]
		if strings.IndexByte(unreserved, byteValue) >= 0 {
			builder.WriteByte(byteValue)
			continue
		}
		builder.WriteByte('%')
		builder.WriteByte(upperHex[byteValue>>4])
		builder.WriteByte(upperHex[byteValue&0xf])
	}
	return builder.String()
}
