package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	stdhttp "net/http"
	"net/http/httptest"
)

// These tests pin the T3.12 request-body contract: the status/code/message
// table measured on the Node service (see bodyerror.go's header) and the
// Fastify-before-Nest ordering that withBodyParse implements. The end-to-end
// version of the same table lives in scripts/go-parity/cases/bodyerr.txt; these
// tests exist so a classifier change fails fast without two servers.

func decodeBodyErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder) errorBody {
	t.Helper()
	var envelope errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope %q: %v", rec.Body.String(), err)
	}
	return envelope
}

// detailsOf renders the APIError's details as the JSON the wire carries.
func detailsOf(t *testing.T, err error) string {
	t.Helper()
	apiErr, ok := AsAPIError(err)
	if !ok {
		t.Fatalf("error %v is not an APIError", err)
	}
	if apiErr.Details == nil {
		return "<none>"
	}
	encoded, marshalErr := json.Marshal(apiErr.Details)
	if marshalErr != nil {
		t.Fatalf("marshal details: %v", marshalErr)
	}
	return string(encoded)
}

func TestBodyBindingErrorMatchesNodeTable(t *testing.T) {
	required := FieldIssue{Field: "(body)", Message: "Required"}
	nullShape := FieldIssue{Field: "(body)", Message: "Expected object, received null"}

	cases := []struct {
		name    string
		err     error
		status  int
		code    ErrorCode
		message string
		details string
	}{
		{
			// No body, no content-type: the generated binder reports io.EOF and
			// Nest's object schema answers "(body) Required".
			name:    "io.EOF is a Zod Required issue",
			err:     fmt.Errorf("can't decode JSON body: %w", io.EOF),
			status:  stdhttp.StatusUnprocessableEntity,
			code:    CodeValidationFailed,
			message: "参数校验失败：(body) Required",
			details: mustJSON([]FieldIssue{required}),
		},
		{
			name:    "io.ErrUnexpectedEOF is the same Required issue",
			err:     fmt.Errorf("can't decode JSON body: %w", io.ErrUnexpectedEOF),
			status:  stdhttp.StatusUnprocessableEntity,
			code:    CodeValidationFailed,
			message: "参数校验失败：(body) Required",
			details: mustJSON([]FieldIssue{required}),
		},
		{
			// Top-level array on a Zod object schema.
			name:    "top-level array is a body shape issue",
			err:     &json.UnmarshalTypeError{Value: "array", Type: reflectTypeOfBody()},
			status:  stdhttp.StatusUnprocessableEntity,
			code:    CodeValidationFailed,
			message: "参数校验失败：(body) Expected object, received array",
			details: mustJSON([]FieldIssue{{Field: "(body)", Message: "Expected object, received array"}}),
		},
		{
			// Zod spells Go's "bool" as "boolean".
			name:    "top-level bool is a boolean shape issue",
			err:     &json.UnmarshalTypeError{Value: "bool", Type: reflectTypeOfBody()},
			status:  stdhttp.StatusUnprocessableEntity,
			code:    CodeValidationFailed,
			message: "参数校验失败：(body) Expected object, received boolean",
			details: mustJSON([]FieldIssue{{Field: "(body)", Message: "Expected object, received boolean"}}),
		},
		{
			// A field-level type mismatch keeps the field path.
			name:    "field type mismatch keeps the field name",
			err:     &json.UnmarshalTypeError{Field: "username", Value: "number", Type: reflectTypeOfString()},
			status:  stdhttp.StatusUnprocessableEntity,
			code:    CodeValidationFailed,
			message: "参数校验失败：username Expected string, received number",
			details: mustJSON([]FieldIssue{{Field: "username", Message: "Expected string, received number"}}),
		},
		{
			name:    "syntax error is Fastify's 400",
			err:     fmt.Errorf("can't decode JSON body: %w", &json.SyntaxError{Offset: 1}),
			status:  stdhttp.StatusBadRequest,
			code:    CodeValidationFailed,
			message: msgInvalidJSONBody,
			details: "<none>",
		},
		{
			name:    "oversized body is Fastify's 413",
			err:     fmt.Errorf("can't decode JSON body: %w", &stdhttp.MaxBytesError{Limit: maxBodyBytes}),
			status:  stdhttp.StatusRequestEntityTooLarge,
			code:    CodeInternalError,
			message: msgBodyTooLarge,
			details: "<none>",
		},
		{
			// Anything else (e.g. a generated parameter error) keeps the
			// pre-T3.12 answer instead of changing shape silently.
			name:    "unclassified binding failure keeps the legacy 400",
			err:     errors.New("query parameter 'page' is required"),
			status:  stdhttp.StatusBadRequest,
			code:    CodeValidationFailed,
			message: msgUnclassifiedBodyError,
			details: "<none>",
		},
		{
			// The shape check builds this error directly; it must also classify
			// cleanly when it reaches the hook.
			name:    "null shape error is 422 with details",
			err:     bodyShapeError("null"),
			status:  stdhttp.StatusUnprocessableEntity,
			code:    CodeValidationFailed,
			message: "参数校验失败：(body) Expected object, received null",
			details: mustJSON([]FieldIssue{nullShape}),
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			classified := bodyBindingError(testCase.err)
			rec := httptest.NewRecorder()
			request := httptest.NewRequest(stdhttp.MethodPost, "/ignored", nil)
			WriteError(rec, request, classified)

			if rec.Code != testCase.status {
				t.Errorf("status = %d, want %d (body %s)", rec.Code, testCase.status, rec.Body.String())
			}
			envelope := decodeBodyErrorEnvelope(t, rec)
			if string(envelope.Code) != string(testCase.code) {
				t.Errorf("code = %q, want %q", envelope.Code, testCase.code)
			}
			if envelope.Message != testCase.message {
				t.Errorf("message = %q, want %q", envelope.Message, testCase.message)
			}
			if got := detailsOf(t, classified); got != testCase.details {
				t.Errorf("details = %s, want %s", got, testCase.details)
			}
		})
	}
}

// mustJSON is a test-local helper for the expected details payload.
func mustJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// reflectTypeOfBody / reflectTypeOfString give the UnmarshalTypeError a
// destination type without importing reflect in every test case.
func reflectTypeOfBody() reflect.Type   { return typeOf[struct{}]() }
func reflectTypeOfString() reflect.Type { return typeOf[string]() }

func typeOf[T any]() reflect.Type {
	var zero T
	return reflect.TypeOf(zero)
}

func TestWithBodyParseSixStates(t *testing.T) {
	cases := []struct {
		name        string
		path        string
		contentType string
		body        string
		status      int // 0 = the middleware must call next
		code        ErrorCode
		nextBody    string // body the next handler observes, when status==0
	}{
		{
			name:   "empty body without content-type reaches the binder",
			path:   "/api/auth/login",
			status: 0,
		},
		{
			name:        "empty body with a JSON content-type is 400",
			path:        "/api/auth/login",
			contentType: "application/json",
			status:      stdhttp.StatusBadRequest,
			code:        CodeValidationFailed,
		},
		{
			name:        "malformed JSON is 400 before any guard",
			path:        "/api/channels",
			contentType: "application/json",
			body:        "{",
			status:      stdhttp.StatusBadRequest,
			code:        CodeValidationFailed,
		},
		{
			name:        "unsupported content-type is 415 even with an empty body",
			path:        "/api/auth/login",
			contentType: "application/xml",
			status:      stdhttp.StatusUnsupportedMediaType,
			code:        CodeInternalError,
		},
		{
			name:        "text/plain becomes the JSON string Zod sees",
			path:        "/api/auth/login",
			contentType: "text/plain",
			body:        "hi",
			status:      0,
			nextBody:    `"hi"`,
		},
		{
			name:        "form body becomes a JSON object",
			path:        "/api/auth/login",
			contentType: "application/x-www-form-urlencoded",
			body:        "username=root&password=123456",
			status:      0,
			nextBody:    `{"password":"123456","username":"root"}`,
		},
		{
			name:     "absent body on a push route is coerced to an object",
			path:     "/api/v1/push/root",
			status:   0,
			nextBody: "{}",
		},
		{
			name:        "JSON null on a push route is coerced to an object",
			path:        "/api/v1/push/root",
			contentType: "application/json",
			body:        "null",
			status:      0,
			nextBody:    "{}",
		},
		{
			name:        "JSON null on a Zod route keeps its null shape",
			path:        "/api/auth/login",
			contentType: "application/json",
			body:        "null",
			status:      0,
			nextBody:    "null",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var called bool
			var seen string
			next := stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				called = true
				if r.Body != nil {
					read, _ := io.ReadAll(r.Body)
					seen = string(read)
				}
			})

			request := httptest.NewRequest(stdhttp.MethodPost, testCase.path, strings.NewReader(testCase.body))
			if testCase.contentType != "" {
				request.Header.Set("Content-Type", testCase.contentType)
			}
			request.ContentLength = int64(len(testCase.body))
			rec := httptest.NewRecorder()

			withBodyParse(next).ServeHTTP(rec, request)

			if testCase.status != 0 {
				if called {
					t.Fatal("next handler ran, want a parse-phase rejection")
				}
				if rec.Code != testCase.status {
					t.Fatalf("status = %d, want %d", rec.Code, testCase.status)
				}
				if envelope := decodeBodyErrorEnvelope(t, rec); envelope.Code != testCase.code {
					t.Fatalf("code = %q, want %q", envelope.Code, testCase.code)
				}
				if strings.Contains(rec.Body.String(), "details") {
					t.Fatalf("parse-phase errors carry no details, got %s", rec.Body.String())
				}
				return
			}
			if !called {
				t.Fatalf("next handler did not run, body %s", rec.Body.String())
			}
			if seen != testCase.nextBody {
				t.Fatalf("next saw body %q, want %q", seen, testCase.nextBody)
			}
		})
	}
}

// TestWithBodyShapeCheck pins where the null-shape rule applies: only after the
// binder consumed a body, so no-body operations keep their old behaviour.
func TestWithBodyShapeCheck(t *testing.T) {
	writeState := func(r *stdhttp.Request, shape bodyShape, consumed string) *stdhttp.Request {
		tracked := &trackedBody{Reader: strings.NewReader(consumed)}
		_, _ = io.ReadAll(tracked)
		state := &bodyState{shape: shape, body: tracked}
		return r.WithContext(context.WithValue(r.Context(), bodyStateKey{}, state))
	}

	t.Run("consumed null body is 422", func(t *testing.T) {
		request := httptest.NewRequest(stdhttp.MethodPost, "/api/auth/login", nil)
		request = writeState(request, shapeNull, "null")
		called := false
		next := func(context.Context, stdhttp.ResponseWriter, *stdhttp.Request, any) (any, error) {
			called = true
			return nil, nil
		}
		rec := httptest.NewRecorder()
		_, _ = withBodyShapeCheck(next, "Login")(context.Background(), rec, request, nil)

		if called {
			t.Fatal("handler ran, want the pipe's 422")
		}
		if rec.Code != stdhttp.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422", rec.Code)
		}
		envelope := decodeBodyErrorEnvelope(t, rec)
		if envelope.Message != "参数校验失败：(body) Expected object, received null" {
			t.Fatalf("message = %q", envelope.Message)
		}
	})

	t.Run("unconsumed null body is not a validation error", func(t *testing.T) {
		// POST /api/auth/logout has no body in the contract: a client-sent null
		// body is never read, so it must not turn into a 422.
		request := httptest.NewRequest(stdhttp.MethodPost, "/api/auth/logout", nil)
		request = writeState(request, shapeNull, "")
		called := false
		next := func(context.Context, stdhttp.ResponseWriter, *stdhttp.Request, any) (any, error) {
			called = true
			return nil, nil
		}
		_, _ = withBodyShapeCheck(next, "Logout")(context.Background(), httptest.NewRecorder(), request, nil)
		if !called {
			t.Fatal("handler did not run for a no-body operation")
		}
	})

	t.Run("object body passes through", func(t *testing.T) {
		request := httptest.NewRequest(stdhttp.MethodPost, "/api/auth/login", nil)
		request = writeState(request, shapeObject, `{"username":"root"}`)
		called := false
		next := func(context.Context, stdhttp.ResponseWriter, *stdhttp.Request, any) (any, error) {
			called = true
			return nil, nil
		}
		_, _ = withBodyShapeCheck(next, "Login")(context.Background(), httptest.NewRecorder(), request, nil)
		if !called {
			t.Fatal("handler did not run for an object body")
		}
	})
}

// TestBodyRoutePolicy pins the two route tables: which operations tolerate a
// non-object body (Node runs the handler) and which need the {} placeholder
// because the generated binder rejects an absent body.
func TestBodyRoutePolicy(t *testing.T) {
	tolerant := map[string]bool{
		"/push/root":            true,
		"/api/v1/push/root":     true,
		"/webhook/ci":           true,
		"/api/channels/1/test":  true,
		"/api/channels/1/token": true,
		"/api/users/1/restore":  true,
		"/api/auth/login":       false,
		"/api/channels":         false,
		"/api/messages":         false,
		"/api/users/1/password": false,
	}
	for path, want := range tolerant {
		if got := toleratesNonObjectBody(stdhttp.MethodPost, path); got != want {
			t.Errorf("toleratesNonObjectBody(%s) = %v, want %v", path, got, want)
		}
		if got := toleratesNonObjectBody(stdhttp.MethodGet, path); got {
			t.Errorf("toleratesNonObjectBody(GET %s) = true, want false", path)
		}
	}

	placeholders := map[string]bool{
		"/push/root":        true,
		"/api/v1/push/root": true,
		"/api/auth/login":   false,
		"/webhook/ci":       true,
	}
	for path, want := range placeholders {
		if got := requiresBodyPlaceholder(stdhttp.MethodPost, path); got != want {
			t.Errorf("requiresBodyPlaceholder(%s) = %v, want %v", path, got, want)
		}
	}
}

// TestParsedBodyMethod pins Fastify's method gate: GET/HEAD bodies are never
// parsed, POST/PUT/PATCH/DELETE always are.
func TestParsedBodyMethod(t *testing.T) {
	for _, method := range []string{stdhttp.MethodGet, stdhttp.MethodHead, stdhttp.MethodOptions} {
		if parsedBodyMethod(method) {
			t.Errorf("parsedBodyMethod(%s) = true, want false", method)
		}
	}
	for _, method := range []string{stdhttp.MethodPost, stdhttp.MethodPut, stdhttp.MethodPatch, stdhttp.MethodDelete} {
		if !parsedBodyMethod(method) {
			t.Errorf("parsedBodyMethod(%s) = false, want true", method)
		}
	}
}
