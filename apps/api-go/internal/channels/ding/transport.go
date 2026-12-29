package ding

// Wire helpers: the HTTP POST and the JSON/string handling both adapters need.
//
// They mirror apps/api/src/channels/adapter.base.ts:50-76 (httpPostJson) plus
// the `Buffer`/`String.slice` semantics the adapters rely on:
//
//   - a 10 s AbortController timeout,
//   - fetch never throws on a non-2xx status (the adapter inspects the body),
//   - fetch DOES throw on transport failures and the adapter surfaces
//     `e.message` verbatim, which is why transport errors are normalized to the
//     literal strings Node produces ("fetch failed", "This operation was
//     aborted", "Failed to parse URL from <url>") instead of Go's own error
//     text — that text lands in MessageDelivery.error and in the push response.
//
// The helper is duplicated in ../lark/transport.go rather than shared: this
// wave's write scope is the two adapter directories only, and a shared
// internal/channels utility would have to be edited by every concurrent wave.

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
	// httpTimeout mirrors httpPostJson's default timeoutMs = 10_000.
	httpTimeout = 10 * time.Second

	// fetchFailedText is what undici puts in `e.message` for connection
	// refused, DNS failures, unsupported schemes and other transport errors
	// (verified with Node v26 against a closed port / .invalid host).
	fetchFailedText = "fetch failed"
	// abortedText is what Node throws when the 10 s AbortController fires
	// (verified: `This operation was aborted`).
	abortedText = "This operation was aborted"
	// parseURLPrefix prefixes TypeError#message for a URL the WHATWG parser
	// rejects; Node's text is `Failed to parse URL from <input>`.
	parseURLPrefix = "Failed to parse URL from "
)

// postJSON performs the POST and returns the status, the response body and —
// when the call fails the way fetch would reject — the message Node's
// `e.message` would carry. A non-2xx status is NOT a failure here, matching
// fetch and the Node adapters.
func postJSON(ctx context.Context, rawURL string, payload []byte) (int, string, string) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" {
		// Relative URLs, bad ports and control characters: the WHATWG parser
		// rejects these before any network I/O.
		return 0, "", parseURLPrefix + rawURL
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		// WHATWG accepts ftp:// etc. but fetch rejects them as unsupported.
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

	body, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, "", transportFailure(err)
	}
	// Response.text() performs UTF-8 decode with BOM removal; Go keeps the BOM,
	// which would make json.Unmarshal and JSON.parse disagree the same way.
	return response.StatusCode, strings.TrimPrefix(string(body), "\uFEFF"), ""
}

// transportFailure maps a Go transport error to the message fetch would throw.
func transportFailure(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return abortedText
	}
	return fetchFailedText
}

// marshalJSON serializes without HTML escaping. encoding/json writes `<`, `>`
// and `&` as \u003c/\u003e/\u0026 by default; JSON.stringify does not, so the
// bodies would differ byte-wise for URLs and markdown containing them. The
// trailing newline the encoder appends is trimmed.
func marshalJSON(payload any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// decodeObject parses a JSON object into its raw fields. A body that is not a
// JSON object (including `null`, arrays and scalars) yields nil, mirroring
// `(r.json as {...})?.field` yielding undefined for non-objects.
func decodeObject(body string) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		return nil
	}
	return fields
}

// errcodeIsZero implements Node's `errcode === 0`: the member must be present,
// non-null and the JSON number 0. The string "0" is deliberately a failure,
// because `"0" === 0` is false in JavaScript.
func errcodeIsZero(body string) bool {
	raw, ok := decodeObject(body)["errcode"]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var number float64
	if err := json.Unmarshal(trimmed, &number); err != nil {
		return false
	}
	return number == 0
}

// truncateUTF16 mirrors `text.slice(0, n)`: JavaScript slices by UTF-16 code
// units, not bytes or runes. A slice that would end inside a surrogate pair is
// pulled back to the last whole rune instead of emitting a lone surrogate,
// which Go strings cannot represent; the difference only shows up when an
// astral character straddles the boundary.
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

// elapsedMS mirrors the latencyMs value withLatency attaches to the result.
func elapsedMS(started time.Time) *int64 {
	milliseconds := time.Since(started).Milliseconds()
	return &milliseconds
}
