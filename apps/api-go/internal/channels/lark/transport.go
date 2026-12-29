package lark

// Wire helpers for the Lark adapter. They intentionally duplicate
// ../../ding/transport.go instead of moving to a shared package: this wave's
// write scope is the two adapter directories, and a shared
// internal/channels helper would be edited by three concurrent waves at once.
// The rationale for each constant (the literal Node `e.message` strings, the
// 10 s AbortController timeout, the BOM trim, the UTF-16 slice) is documented
// there.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	httpTimeout     = 10 * time.Second
	fetchFailedText = "fetch failed"
	abortedText     = "This operation was aborted"
	parseURLPrefix  = "Failed to parse URL from "
)

// postJSON POSTs the payload and returns (status, body, failureText). A non-2xx
// status is not a failure; an empty failureText means the exchange completed.
func postJSON(ctx context.Context, rawURL string, payload []byte) (int, string, string) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" {
		return 0, "", parseURLPrefix + rawURL
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return 0, "", fetchFailedText
	}
	if parsed.Host == "" {
		return 0, "", fetchFailedText
	}

	requestContext, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(requestContext, http.MethodPost, parsed.String(), bytes.NewReader(payload))
	if err != nil {
		return 0, "", fetchFailedText
	}
	request.Header.Set("content-type", "application/json")

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, "", transportFailure(err)
	}
	defer func() { _ = response.Body.Close() }()

	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, "", transportFailure(err)
	}
	return response.StatusCode, strings.TrimPrefix(string(responseBody), "\uFEFF"), ""
}

func transportFailure(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return abortedText
	}
	return fetchFailedText
}

// marshalJSON encodes without HTML escaping so the bytes match JSON.stringify.
func marshalJSON(payload any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// decodeObject parses a JSON object body; non-objects yield nil.
func decodeObject(body string) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		return nil
	}
	return fields
}

// resolvedCode implements `json?.code ?? json?.StatusCode`
// (lark.adapter.ts:45): the first of the two members that is present and not
// null wins, otherwise the result is undefined.
func resolvedCode(body string) (json.RawMessage, bool) {
	fields := decodeObject(body)
	for _, key := range []string{"code", "StatusCode"} {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		trimmed := bytes.TrimSpace(raw)
		if bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		return trimmed, true
	}
	return nil, false
}

// larkSucceeded implements
//
//	const code = (r.json as ...)?.code ?? (r.json as ...)?.StatusCode;
//	if (code === 0 || (code === undefined && r.status === 200)) success
//
// so a body with no code at all falls back to the HTTP status, an explicit 0
// wins regardless of status, and the string "0" is a failure because
// `"0" === 0` is false in JavaScript.
func larkSucceeded(status int, body string) bool {
	raw, resolved := resolvedCode(body)
	if !resolved {
		return status == http.StatusOK
	}
	var number float64
	if err := json.Unmarshal(raw, &number); err != nil {
		return false
	}
	return number == 0
}

// truncateUTF16 mirrors `body.slice(0, n)` on UTF-16 code units.
func truncateUTF16(value string, limit int) string {
	units := utf16.Encode([]rune(value))
	if len(units) <= limit {
		return value
	}
	if limit > 0 && units[limit-1] >= 0xD800 && units[limit-1] <= 0xDBFF {
		limit--
	}
	return string(utf16.Decode(units[:limit]))
}

func elapsedMS(started time.Time) *int64 {
	milliseconds := time.Since(started).Milliseconds()
	return &milliseconds
}
