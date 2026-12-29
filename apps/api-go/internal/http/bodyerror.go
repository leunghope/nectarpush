package http

// bodyerror.go reproduces Fastify's body-parse phase and Nest's
// ZodValidationPipe object-shape rule, so request-body failures answer with the
// same status, code, message and details as the Node service.
//
// Measured Node behaviour (2026-11-25, POST /api/auth/login,
// POST /api/v1/push/{username}, POST /api/channels; seed database):
//
//	state                                     status  code              details
//	JSON syntax error / empty JSON body       400     VALIDATION_FAILED none
//	unsupported Content-Type                  415     INTERNAL_ERROR    none
//	body larger than 1 MiB                    413     INTERNAL_ERROR    none
//	no body at all on a required body         422     VALIDATION_FAILED (body) Required
//	JSON null on a Zod object schema          422     VALIDATION_FAILED (body) Expected object, received null
//	top-level array/string/number/bool        422     VALIDATION_FAILED (body) Expected object, received <type>
//
// The ordering is Fastify's, not Nest's: the body is parsed before the route's
// guards and pipes run, so 400/415/413 preempt the session 401, the
// must-change-password 403 and the Zod 422. Nest then runs guards, the D-02
// password gate and only then the pipe, which is why an anonymous request with
// JSON null still answers 401 rather than 422.
//
// Two paths are deliberately lenient in Node and are reproduced here:
//   - the pipe-less controllers (push, webhook trigger, channel test/token) run
//     their handler on a null/absent body treating it as {};
//   - POST /api/users/{id}/restore wraps the body in z.preprocess(raw => raw ?? {}).
//
// For those the parse phase substitutes {} so the generated binder sees the
// object Node's handler sees.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdhttp "net/http"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/api"
)

// bodyShape names the top-level JSON type of a request body the way Zod does in
// its "Expected object, received <type>" message.
type bodyShape string

const (
	shapeObject  bodyShape = "object"
	shapeArray   bodyShape = "array"
	shapeString  bodyShape = "string"
	shapeNumber  bodyShape = "number"
	shapeBoolean bodyShape = "boolean"
	shapeNull    bodyShape = "null"
)

// msgUnclassifiedBodyError is the pre-T3.12 blanket text. It survives only for
// binding failures this file cannot classify (generated parameter errors such
// as a missing required query parameter), so those keep their historical status
// instead of silently changing shape.
const msgUnclassifiedBodyError = "请求参数校验失败"

// bodyState is the parse phase's verdict, carried in the request context.
type bodyState struct {
	clearDefaultChannel bool
	shape               bodyShape
	body                *trackedBody
}

type bodyStateKey struct{}

// bodyStateFrom returns the parse verdict, if the parse phase ran for this
// request.
func bodyStateFrom(ctx context.Context) (*bodyState, bool) {
	state, ok := ctx.Value(bodyStateKey{}).(*bodyState)
	return state, ok
}

// trackedBody counts the bytes the generated strict handler consumed from the
// body. The count distinguishes an operation that actually bound a JSON body
// from one that takes no body at all (POST /api/auth/logout, POST
// /api/update/check, ...): both can carry a body on the wire, but only the first
// one reaches Zod on Node.
type trackedBody struct {
	io.Reader
	read int64
}

func (b *trackedBody) Read(p []byte) (int, error) {
	read, err := b.Reader.Read(p)
	b.read += int64(read)
	return read, err
}

// parsedBodyMethod reports whether Fastify parses a body for this method.
// Measured: GET and HEAD never parse (a malformed JSON body on GET /api/health
// still answers 200), while POST/PUT/PATCH/DELETE parse before routing, so even
// an unmatched POST with malformed JSON answers 400 rather than 404.
func parsedBodyMethod(method string) bool {
	switch method {
	case stdhttp.MethodPost, stdhttp.MethodPut, stdhttp.MethodPatch, stdhttp.MethodDelete:
		return true
	}
	return false
}

// toleratesNonObjectBody lists the operations whose Nest controller either
// takes a bare @Body() without a ZodValidationPipe or preprocesses null away.
// Measured on Node: POST /api/v1/push/root with JSON null (or no body) runs the
// push handler, which then answers CHANNEL_NOT_FOUND rather than a Zod 422.
func toleratesNonObjectBody(method, path string) bool {
	if method != stdhttp.MethodPost {
		return false
	}
	segments := splitRequestPath(path)
	switch {
	case len(segments) == 2 && segments[0] == "push": // POST /push/{username}
		return true
	case len(segments) == 4 && segments[0] == "api" && segments[1] == "v1" && segments[2] == "push": // POST /api/v1/push/{username}
		return true
	case len(segments) == 2 && segments[0] == "webhook": // POST /webhook/{name}
		return true
	case len(segments) == 4 && segments[0] == "api" && segments[1] == "channels" && segments[3] == "test": // POST /api/channels/{id}/test
		return true
	case len(segments) == 4 && segments[0] == "api" && segments[1] == "channels" && segments[3] == "token": // POST /api/channels/{id}/token
		return true
	case len(segments) == 4 && segments[0] == "api" && segments[1] == "users" && segments[3] == "restore": // POST /api/users/{id}/restore
		return true
	}
	return false
}

// requiresBodyPlaceholder reports the operations whose generated Go binder
// rejects an absent body with io.EOF although Node's controller runs with an
// empty object. Three route families qualify: the two push routes (the body
// carries an optional token) and POST /webhook/{name} (the handler dereferences
// an absent body only after its own lookups, so Node still answers 404/200).
// Every other required-body operation is Zod-validated on Node and therefore
// answers 422 "(body) Required" for an absent body — which is what the
// generated binder's io.EOF becomes.
func requiresBodyPlaceholder(method, path string) bool {
	if method != stdhttp.MethodPost {
		return false
	}
	segments := splitRequestPath(path)
	switch {
	case len(segments) == 2 && segments[0] == "push":
		return true
	case len(segments) == 4 && segments[0] == "api" && segments[1] == "v1" && segments[2] == "push":
		return true
	case len(segments) == 2 && segments[0] == "webhook":
		return true
	}
	return false
}

// splitRequestPath splits a URL path into its non-empty segments.
func splitRequestPath(path string) []string {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

// withBodyParse is Fastify's body-parse phase. It sits between the rate limiter
// and the session middleware: Node parses the body in a preValidation hook, i.e.
// after onRequest (CORS, rate limit) and before Nest's guards, so 400/415/413
// preempt the 401/403 answers while the session cookie is still unresolved.
func withBodyParse(next stdhttp.Handler) stdhttp.Handler {
	return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if !parsedBodyMethod(r.Method) {
			next.ServeHTTP(w, r)
			return
		}

		mediaType := requestMediaType(r)
		if mediaType == "" {
			// No content-type: Fastify installs no parser, so the handler runs
			// with an undefined body. A body on the wire without a content-type
			// is a parse failure (measured 415).
			if r.ContentLength > 0 {
				WriteError(w, r, unsupportedMediaTypeError())
				return
			}
			if !requiresBodyPlaceholder(r.Method, r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, withParsedBody(r, shapeObject, []byte("{}")))
			return
		}
		if !supportedMediaType(mediaType) {
			// Measured: the content-type decides, even with an empty body.
			WriteError(w, r, unsupportedMediaTypeError())
			return
		}

		if r.Body == nil {
			r.Body = stdhttp.NoBody
		}
		raw, err := readBodyLimited(r.Body)
		if err != nil {
			WriteError(w, r, err)
			return
		}

		var shape bodyShape
		payload := raw
		switch mediaType {
		case mediaTypeJSON:
			// Measured: an empty body with a JSON content-type is Fastify's
			// FST_ERR_CTP_EMPTY_JSON_BODY, not a Zod issue.
			if len(bytes.TrimSpace(raw)) == 0 {
				WriteError(w, r, emptyJSONBodyError())
				return
			}
			if !json.Valid(raw) {
				WriteError(w, r, invalidJSONBodyError())
				return
			}
			shape = jsonBodyShape(raw)
			if shape != shapeObject && toleratesNonObjectBody(r.Method, r.URL.Path) {
				shape, payload = shapeObject, []byte("{}")
			}
		case mediaTypeForm:
			// Fastify's form parser hands Nest a plain object of strings; feed
			// the same object to the generated binder as JSON.
			var formBody json.RawMessage
			if err := decodeFormBody(raw, &formBody); err != nil {
				WriteError(w, r, err)
				return
			}
			shape, payload = shapeObject, []byte(formBody)
		default: // mediaTypeText
			// Fastify's text/plain parser hands Nest a string; Zod's object
			// schema then reports "Expected object, received string".
			encoded, encodeErr := json.Marshal(string(raw))
			if encodeErr != nil {
				WriteError(w, r, NewAPIError(CodeInternalError, ""))
				return
			}
			shape, payload = shapeString, encoded
			if toleratesNonObjectBody(r.Method, r.URL.Path) {
				shape, payload = shapeObject, []byte("{}")
			}
		}

		next.ServeHTTP(w, withParsedBody(r, shape, payload))
	})
}

// withParsedBody restores the (possibly rewritten) body and attaches the parse
// verdict to the request context.
func withParsedBody(r *stdhttp.Request, shape bodyShape, payload []byte) *stdhttp.Request {
	tracked := &trackedBody{Reader: bytes.NewReader(payload)}
	state := &bodyState{shape: shape, body: tracked}
	// The generated pointer alone cannot distinguish omitted from explicit null.
	if r.Method == stdhttp.MethodPatch && r.URL.Path == "/api/me" && shape == shapeObject {
		var input struct {
			DefaultChannel json.RawMessage `json:"default_channel"`
		}
		if json.Unmarshal(payload, &input) == nil {
			state.clearDefaultChannel = string(input.DefaultChannel) == "null"
		}
	}
	clone := r.WithContext(context.WithValue(r.Context(), bodyStateKey{}, state))
	clone.Body = io.NopCloser(tracked)
	clone.ContentLength = int64(len(payload))
	return clone
}

// jsonBodyShape classifies an already-valid JSON document by its first byte.
func jsonBodyShape(raw []byte) bodyShape {
	switch bytes.TrimSpace(raw)[0] {
	case '{':
		return shapeObject
	case '[':
		return shapeArray
	case '"':
		return shapeString
	case 'n':
		return shapeNull
	case 't', 'f':
		return shapeBoolean
	default:
		return shapeNumber
	}
}

// withBodyShapeCheck applies the Zod pipe's "the body must be an object" rule to
// the one shape the generated binder accepts silently: encoding/json decodes
// null into a struct without an error, while Nest's object schema answers 422
// "参数校验失败：(body) Expected object, received null".
//
// It is a per-operation middleware, i.e. it runs after the session guard and
// after binding, which is exactly where Nest's pipe sits. Operations that take
// no body never consume the tracked reader, so their byte count stays zero and
// a stray null body keeps the old no-body behaviour instead of turning into a
// validation error.
func withBodyShapeCheck(next api.StrictHandlerFunc, _ string) api.StrictHandlerFunc {
	return func(ctx context.Context, w stdhttp.ResponseWriter, r *stdhttp.Request, request any) (any, error) {
		state, ok := bodyStateFrom(r.Context())
		if !ok || state.body == nil || state.body.read == 0 || state.shape != shapeNull {
			return next(ctx, w, r, request)
		}
		WriteError(w, r, bodyShapeError(string(shapeNull)))
		return nil, nil
	}
}

// requestError is the generated strict handler's binding-failure hook, and the
// mux's routing-error hook. It classifies the binding failure the way Node's
// Fastify parsers plus the Zod pipe do.
func requestError(w stdhttp.ResponseWriter, r *stdhttp.Request, err error) {
	var invalid *api.InvalidParamFormatError
	if errors.As(err, &invalid) {
		if mapped := parameterError(r, invalid.ParamName); mapped != nil {
			WriteError(w, r, mapped)
			return
		}
	}
	WriteError(w, r, bodyBindingError(err))
}

// The generated binder runs after the session guard but before handlers.
// Reuse their validation rules only for known path and list parameters.
func parameterError(r *stdhttp.Request, name string) error {
	if name == "id" && numericMessageKey.MatchString(r.PathValue(name)) {
		var code ErrorCode
		var message string
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/channels/"):
			code = CodeChannelNotFound
		case strings.HasPrefix(r.URL.Path, "/api/messages/"):
			code, message = CodeNotFound, "消息不存在"
		case strings.HasPrefix(r.URL.Path, "/api/users/"):
			code = CodeUserNotFound
		case strings.HasPrefix(r.URL.Path, "/api/webhooks/"):
			code = CodeWebhookNotFound
		default:
			return nil
		}
		_, err := PathIDAs(r, name, code, message)
		return err
	}
	if r.URL.Path != "/api/messages" && r.URL.Path != "/api/users" {
		return nil
	}
	switch name {
	case "page", "page_size":
		_, _, err := PageParams(r)
		return err
	case "since", "until":
		if r.URL.Path == "/api/messages" {
			_, _, err := ParseDateParam(r.URL.Query().Get(name), name)
			return err
		}
	}
	return nil
}

// bodyBindingError maps a generated-binder failure onto the Node envelope.
//
//	*http.MaxBytesError      413 INTERNAL_ERROR       Request body is too large
//	io.EOF                   422 VALIDATION_FAILED   (body) Required
//	*json.UnmarshalTypeError 422 VALIDATION_FAILED   (body) Expected object, received <type>
//	j.UnmarshalTypeError with a field path
//	                         422 VALIDATION_FAILED   <field> Expected <type>, received <value>
//	*json.SyntaxError        400 VALIDATION_FAILED   Body is not valid JSON but ...
//	*APIError already         passed through unchanged
//	anything else            400 VALIDATION_FAILED   请求参数校验失败 (pre-T3.12 text)
func bodyBindingError(err error) error {
	if err == nil {
		return NewAPIErrorWithStatus(CodeValidationFailed, msgUnclassifiedBodyError, stdhttp.StatusBadRequest)
	}

	// An error that is already an APIError (the shape check hands its result
	// straight to WriteError, and a future caller may route it through here) is
	// already classified: pass it through rather than flattening it to the
	// legacy 400.
	if _, ok := AsAPIError(err); ok {
		return err
	}

	var tooLarge *stdhttp.MaxBytesError
	if errors.As(err, &tooLarge) {
		return bodyTooLargeError()
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return requiredBodyError()
	}

	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		received := nodeTypeName(typeErr.Value)
		if typeErr.Field == "" {
			return bodyShapeError(received)
		}
		return NewValidationError(FieldIssue{
			Field:   typeErr.Field,
			Message: fmt.Sprintf("Expected %s, received %s", zodTypeName(typeErr.Type), received),
		})
	}

	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return invalidJSONBodyError()
	}

	return NewAPIErrorWithStatus(CodeValidationFailed, msgUnclassifiedBodyError, stdhttp.StatusBadRequest)
}

// nodeTypeName maps encoding/json's type names onto Zod's: Go says "bool" where
// Zod says "boolean".
func nodeTypeName(value string) string {
	switch value {
	case "bool":
		return string(shapeBoolean)
	case "":
		return string(shapeObject)
	default:
		return value
	}
}
