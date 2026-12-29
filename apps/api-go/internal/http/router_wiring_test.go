package http

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	stdhttp "net/http"
	"net/http/httptest"
)

// These tests pin the T3.1 wiring contract: the three gaps closed in router.go
// and the 501 behaviour that must survive the removal of the operation
// allowlist. They intentionally exercise only the wiring helpers, not the push
// module.

func decodeErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder) errorEnvelope {
	t.Helper()
	var envelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope %q: %v", rec.Body.String(), err)
	}
	return envelope
}

// requestError is the generated strict handler's binding-failure hook. G2
// removed the implementedOperations allowlist so the hook fires for every
// operation; T3.12 replaced the blanket 400 with the Fastify/Zod classification
// table (pinned in bodyerror_test.go). Only failures the classifier cannot name
// — generated parameter errors such as a missing required query parameter —
// keep the pre-T3.12 400 "请求参数校验失败" answer, and that is what this test
// guards, on a stub, an implemented and a body-less operation alike.
func TestRequestErrorKeepsLegacy400ForUnclassifiedFailure(t *testing.T) {
	for _, pattern := range []string{
		"POST /api/v1/push/{username}", // implemented in T3.1
		"POST /api/auth/login",         // implemented in T3.4
		"POST /webhook/{name}",         // implemented, no body required
	} {
		rec := httptest.NewRecorder()
		request := httptest.NewRequest(stdhttp.MethodPost, "/ignored", nil)
		request.Pattern = pattern

		requestError(rec, request, errors.New("query parameter 'page' is required"))

		if rec.Code != stdhttp.StatusBadRequest {
			t.Errorf("%s: status = %d, want %d", pattern, rec.Code, stdhttp.StatusBadRequest)
		}
		envelope := decodeErrorEnvelope(t, rec)
		if envelope.Code != string(CodeValidationFailed) {
			t.Errorf("%s: code = %q, want %q", pattern, envelope.Code, CodeValidationFailed)
		}
		if envelope.Message != msgUnclassifiedBodyError {
			t.Errorf("%s: message = %q, want %q", pattern, envelope.Message, msgUnclassifiedBodyError)
		}
	}
}

// Stubs still answer 501 through the response hook; deleting the allowlist must
// not change that. This is the half of the old allowlist behaviour that stays.
func TestResponseErrorKeeps501ForNotImplemented(t *testing.T) {
	rec := httptest.NewRecorder()
	responseError(rec, httptest.NewRequest(stdhttp.MethodGet, "/api/channels", nil), errNotImplemented)

	if rec.Code != stdhttp.StatusNotImplemented {
		t.Fatalf("status = %d, want %d", rec.Code, stdhttp.StatusNotImplemented)
	}
	if envelope := decodeErrorEnvelope(t, rec); envelope.Code != string(CodeInternalError) || envelope.Message != "未实现" {
		t.Fatalf("envelope = %+v, want 未实现/INTERNAL_ERROR", envelope)
	}
}

// withPushAuthorization is the G1 fix: the header reaches the push module
// through the context because the generated request objects carry no headers.
// The value is copied verbatim (scheme casing and token), so the module keeps
// owning the parsing rules.
func TestWithPushAuthorizationCopiesRawHeader(t *testing.T) {
	var got string
	var gotPresent bool
	next := stdhttp.HandlerFunc(func(_ stdhttp.ResponseWriter, r *stdhttp.Request) {
		got = pushAuthorization(r.Context())
		_, gotPresent = r.Context().Value(pushAuthorizationKey{}).(string)
	})

	request := httptest.NewRequest(stdhttp.MethodGet, "/push/root", nil)
	request.Header.Set("Authorization", "Bearer tok-abc-123")
	withPushAuthorization(next).ServeHTTP(httptest.NewRecorder(), request)

	if !gotPresent {
		t.Fatal("context value missing: pushAuthorizationKey not installed")
	}
	if got != "Bearer tok-abc-123" {
		t.Fatalf("authorization = %q, want the raw header value", got)
	}
}

func TestWithPushAuthorizationWithoutHeaderYieldsEmpty(t *testing.T) {
	var got string
	next := stdhttp.HandlerFunc(func(_ stdhttp.ResponseWriter, r *stdhttp.Request) {
		got = pushAuthorization(r.Context())
	})
	withPushAuthorization(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(stdhttp.MethodGet, "/push/root", nil))
	if got != "" {
		t.Fatalf("authorization = %q, want empty", got)
	}
}

// withPushParamLimit answers Fastify's 414 before the strict handler binds the
// body, matching Node's routing-before-parsing order for POST push routes.
func TestWithPushParamLimitRejectsOverLongUsername(t *testing.T) {
	long := strings.Repeat("x", maxParamLength+1)
	reached := false
	next := stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) { reached = true })

	for _, path := range []string{"/push/" + long, "/api/v1/push/" + long} {
		reached = false
		rec := httptest.NewRecorder()
		withPushParamLimit(next).ServeHTTP(rec, httptest.NewRequest(stdhttp.MethodPost, path, nil))

		if reached {
			t.Fatalf("%s: next handler ran, want the router-level 414", path)
		}
		if rec.Code != pushURIErrorStatus {
			t.Fatalf("%s: status = %d, want %d", path, rec.Code, pushURIErrorStatus)
		}
		var body struct {
			Error      string `json:"error"`
			Code       string `json:"code"`
			Message    string `json:"message"`
			StatusCode int    `json:"statusCode"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode %q: %v", path, rec.Body.String(), err)
		}
		if body.Code != pushURIErrorCode || body.StatusCode != pushURIErrorStatus || body.Error != pushURIErrorText {
			t.Fatalf("%s: body = %+v, want Fastify's raw 414 payload", path, body)
		}
		if body.Message != "'"+path+"'"+pushURIErrorMessage {
			t.Fatalf("%s: message = %q, want Fastify's quoted path", path, body.Message)
		}
	}
}

// A username at the limit, a GET (which Node serves through the SPA catch-all),
// and a nested path must all fall through unchanged.
func TestWithPushParamLimitPassesThroughOtherRequests(t *testing.T) {
	atLimit := strings.Repeat("x", maxParamLength)
	cases := []struct {
		method string
		path   string
	}{
		{stdhttp.MethodPost, "/push/" + atLimit},
		{stdhttp.MethodPost, "/api/v1/push/" + atLimit},
		{stdhttp.MethodGet, "/push/" + strings.Repeat("x", maxParamLength+1)},
		{stdhttp.MethodPost, "/push/a/b"},
		{stdhttp.MethodPost, "/api/other/" + strings.Repeat("x", maxParamLength+1)},
	}
	for _, c := range cases {
		reached := false
		next := stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) { reached = true })
		withPushParamLimit(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(c.method, c.path, nil))
		if !reached {
			t.Errorf("%s %s: middleware short-circuited, want pass-through", c.method, c.path)
		}
	}
}
