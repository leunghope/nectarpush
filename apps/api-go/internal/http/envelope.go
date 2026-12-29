package http

import (
	"bytes"
	"encoding/json"
	stdhttp "net/http"
)

// contentTypeEnvelope is the Content-Type Node actually emits:
// Fastify's JSON serializer sends "application/json; charset=utf-8". The parity
// script normalizes the header, but browsers and Playwright assertions do not,
// so the charset is part of the contract we reproduce.
const contentTypeEnvelope = "application/json; charset=utf-8"

// Envelope is the success/error envelope described in contract-inventory
// appendix A. Keys are exactly success / message / data.
//
// Success is always present, even when false. Data is omitted when empty, which
// makes a struct literal without data marshal to {"success":..,"message":..};
// the success writer (WriteOK) deliberately writes data unconditionally
// (including null) because Node's EnvelopeInterceptor emits {success:true,
// message:"", data:data??null} (apps/api/src/common/envelope.interceptor.ts:14),
// and the failure writer (WriteError) emits success/message/code only.
type Envelope struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// PageMeta is the pagination block of a list response:
// {"page","page_size","total","total_pages"} — the same shape as
// api.PageMeta in apps/api-go/api/openapi.gen.go and as the object built in
// apps/api/src/modules/messages/messages.service.ts:55-62.
type PageMeta struct {
	Page       int `json:"page"`
	PageSize   int `json:"page_size"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

// Page is the paginated payload shape used inside a success envelope:
// {"items":[...],"page":{"page","page_size","total","total_pages"}}.
//
// Stage 2 only defines the shape; whether a given endpoint uses it is stage 3's
// decision. Items is initialized to an empty slice by NewPage so JSON renders
// [] rather than null — the Node services always return arrays, and the
// frontend calls .map on them.
type Page[T any] struct {
	Items []T      `json:"items"`
	Page  PageMeta `json:"page"`
}

// NewPage builds a Page with the total_pages derivation used by Node:
// Math.ceil(total/page_size), with total=0 producing 0 pages. page and pageSize
// are passed through untouched — clamping is the caller's business (the Zod
// pipe validates page>=1 and 1<=page_size<=100 in
// apps/api/src/common/params.ts, which validate.go reproduces).
func NewPage[T any](items []T, page, pageSize, total int) Page[T] {
	if items == nil {
		items = []T{}
	}
	return Page[T]{
		Items: items,
		Page: PageMeta{
			Page:       page,
			PageSize:   pageSize,
			Total:      total,
			TotalPages: totalPages(total, pageSize),
		},
	}
}

func totalPages(total, pageSize int) int {
	if total <= 0 || pageSize <= 0 {
		return 0
	}
	return (total + pageSize - 1) / pageSize
}

// WriteOK renders the success envelope: {success:true, message, data}.
//
// data is always emitted, including when nil (rendered as null), matching
// apps/api/src/common/envelope.interceptor.ts:14. Do not switch this to an
// omitempty struct without re-measuring Node: clients distinguish "data is
// null" from "data missing" in a few flows (empty lists, 204-style mutations).
func WriteOK(w stdhttp.ResponseWriter, r *stdhttp.Request, message string, data any) {
	body := successEnvelope{
		Success: true,
		Message: message,
		Data:    data,
	}
	if err := writeEnvelopeJSON(w, stdhttp.StatusOK, body); err != nil {
		logHTTPError("write success envelope", r, err, stdhttp.StatusOK)
	}
}

// WriteEnvelopeOK is WriteOK for handlers that want to pick the status code
// (e.g. 201 on create). Node's interceptor always answers 200 unless the
// controller sets a status, so only use a non-200 status where the OpenAPI
// contract already declares one.
func WriteEnvelopeOK(w stdhttp.ResponseWriter, r *stdhttp.Request, status int, message string, data any) {
	if status == 0 {
		status = stdhttp.StatusOK
	}
	body := successEnvelope{
		Success: true,
		Message: message,
		Data:    data,
	}
	if err := writeEnvelopeJSON(w, status, body); err != nil {
		logHTTPError("write success envelope", r, err, status)
	}
}

// writeEnvelopeJSON serializes v the way Node's JSON.stringify does and writes
// status with the charset-bearing Content-Type. It is the single place that sets
// the header for both envelopes; server.go's writeJSON (used by existing code)
// keeps its own header and is intentionally left untouched.
//
// Two byte-level details matter for parity with Node:
//
//   - No trailing newline. json.Encoder.Encode always appends "\n", while
//     res.send(JSON.stringify(body)) writes the exact bytes. Measured on Node:
//     the 404 envelope is 64 bytes, the 415 envelope 76 bytes, the 413 envelope
//     79 bytes and the 400 empty-JSON-body envelope 124 bytes — none end with
//     "\n". T2.7 acceptance caught Go emitting one extra byte on every response.
//   - No HTML escaping. JSON.stringify leaves "<", ">" and "&" alone, so
//     SetEscapeHTML(false) must survive the switch away from writing directly
//     to the ResponseWriter (hence the intermediate buffer).
//
// The header is set only after a successful marshal so a marshal failure cannot
// leave a half-written response with a 2xx status line.
func writeEnvelopeJSON(w stdhttp.ResponseWriter, status int, v any) error {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return err
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", contentTypeEnvelope)
	w.WriteHeader(status)
	_, err := w.Write(body)
	return err
}
