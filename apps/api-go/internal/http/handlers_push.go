// Handlers for the push module: GET /push/{username}, POST /push/{username} and
// POST /api/v1/push/{username}.
//
// Business rules live in internal/modules/push (push.go, delivery.go); this file
// only does the HTTP translation Node performs in push.controller.ts:
//
//   - merge query and body (body wins), including the `Bearer` fallback for the
//     `token` field
//   - emulate Fastify's routing limits (maxParamLength = 100) and the SPA
//     catch-all that shadows GET requests with an over-long username
//   - render {success,message,data:{uuid}} on success and
//     {success:false,message,code} on failure with the status Node uses
//
// Error rendering cannot go through the generated typed responses: the strict
// server's responseError turns every returned error into 500 INTERNAL_ERROR
// (router.go). The response objects below therefore implement the Visit methods
// themselves and write the envelope directly, like handlers_public.go.
//
// Bearer wiring (closed by T3.1-wiring): the generated strict-server request
// objects carry path/query/body only — never the request headers — so
// `Authorization: Bearer <push token>` cannot be read from the request object.
// router.go installs withPushAuthorization as a generated-operation middleware,
// which copies the raw header into the context before the strict handler binds
// the request; pushAuthorization(ctx) below is the only reader.
package http

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	stdhttp "net/http"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// maxParamLength mirrors Fastify's router default (find-my-way maxParamLength =
// 100). A path parameter longer than this never reaches a handler in Node.
const maxParamLength = 100

// Bodies Node produces for the two routing edge cases.
const (
	// pushNotFoundMessage is the SPA catch-all body for an unknown /push/* GET
	// when apps/web/dist exists (main.ts:38-44). An over-long username never
	// reaches the pushed handler in Node, so GET answers this instead.
	pushNotFoundMessage = "资源不存在"
	pushNotFoundCode    = "NOT_FOUND"

	// pushURIErrorCode is Fastify's routing error for a too-long path param
	// (fastify/lib/errors.js:374, 414). Node renders it with the FRAMEWORK
	// body — {error,code,message,statusCode} — not the unified envelope.
	pushURIErrorCode    = "FST_ERR_MAX_PARAM_LENGTH"
	pushURIErrorText    = "Bad Request"
	pushURIErrorStatus  = 414
	pushURIErrorMessage = " is exceeding the max param length"
)

// pushAuthorizationKey carries the raw Authorization header for /push routes.
//
// router.go installs withPushAuthorization, which stores the header here before
// the strict handler binds the request (see the file comment). When no value is
// present the handlers simply behave like Node without the header.
type pushAuthorizationKey struct{}

// WithPushAuthorization records the raw Authorization header of a push request.
// A middleware in router.go only has to call
// `next.ServeHTTP(w, r.WithContext(WithPushAuthorization(r.Context(), r.Header.Get("Authorization"))))`
// for /push and /api/v1/push to enable the Bearer scheme.
func WithPushAuthorization(ctx context.Context, header string) context.Context {
	return context.WithValue(ctx, pushAuthorizationKey{}, header)
}

// pushAuthorization returns the recorded Authorization header ("" when absent).
func pushAuthorization(ctx context.Context) string {
	header, _ := ctx.Value(pushAuthorizationKey{}).(string)
	return header
}

// pushQueryKey carries the raw query values for the two POST push routes.
//
// Both POST routes merge raw query values with the request body, as Node does.
type pushQueryKey struct{}

// WithPushQuery records the raw query values of a push request.
func WithPushQuery(ctx context.Context, query url.Values) context.Context {
	return context.WithValue(ctx, pushQueryKey{}, query)
}

// pushQuery returns the raw query values recorded for this request. A nil result
// means withPushQuery did not run (direct handler calls in tests): the handlers
// then fall back to the contract-bound fields.
func pushQuery(ctx context.Context) url.Values {
	query, _ := ctx.Value(pushQueryKey{}).(url.Values)
	return query
}

// withPushQuery is the query counterpart of withPushAuthorization. It is
// installed as a generated-operation middleware in router.go and only touches
// the two POST push paths, where Node's mergedBody makes query defaults
// meaningful.
//
// r.URL.Query() returns a fresh map per call, so the handler can read it without
// racing the request.
func withPushQuery(next stdhttp.Handler) stdhttp.Handler {
	return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if r.Method == stdhttp.MethodPost && (strings.HasPrefix(r.URL.Path, "/push/") || strings.HasPrefix(r.URL.Path, "/api/v1/push/")) {
			next.ServeHTTP(w, r.WithContext(WithPushQuery(r.Context(), r.URL.Query())))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// pushService builds the module service for one request. It is cheap (it owns no
// connections) and keeps the handler free of state, matching publicService.
//
// Decrypt and ConsumeEmailOthers are taken from this package: internal/http owns
// the T2.3 crypto helpers and the T2.4 rate limiter, and the module cannot
// import them back without an import cycle.
func consumeEmailOthers(userID int64) (int, bool) {
	return ConsumeRateLimit(RateLimitClassEmailToOthers, "user:"+strconv.FormatInt(userID, 10))
}

func (s *Server) pushService() *push.Service {
	return push.New(s.deps.DB, push.Config{Async: s.deps.Async,
		Decrypt:            Decrypt,
		ConsumeEmailOthers: consumeEmailOthers,
	})
}

// PushGet is GET /push/{username}.
func (s *Server) PushGet(ctx context.Context, request api.PushGetRequestObject) (api.PushGetResponseObject, error) {
	username := string(request.Username)
	if overParamLimit(username) {
		// Node never routes this: the request falls through to the SPA catch-all.
		return pushNotFoundResponse{}, nil
	}
	params := pushParamsFromQuery(request.Params, pushAuthorization(ctx))
	return runPush(s, username, params, pushGetResponses{})
}

// PushPost is POST /push/{username} (JSON or form-urlencoded body).
func (s *Server) PushPost(ctx context.Context, request api.PushPostRequestObject) (api.PushPostResponseObject, error) {
	username := string(request.Username)
	if overParamLimit(username) {
		return pushURIErrorResponse{path: "/push/" + username}, nil
	}
	params := pushParamsFromPostQuery(pushQuery(ctx), request.Params.Token, stringFromPostQueryAsync(request.Params.Async), pushAuthorization(ctx))
	// Node merges {...query, ...body}: a body field wins over the query field.
	// The generated types cannot distinguish JSON null from an absent key, so
	// null and absent are both "leave the query value alone".
	if body := request.JSONBody; body != nil {
		params = pushParamsWithBody(params, body)
	} else if body := request.FormdataBody; body != nil {
		params = pushParamsWithBody(params, body)
	}
	return runPush(s, username, params, pushPostResponses{})
}

// PushPostV1 is POST /api/v1/push/{username}, an alias of PushPost.
func (s *Server) PushPostV1(ctx context.Context, request api.PushPostV1RequestObject) (api.PushPostV1ResponseObject, error) {
	username := string(request.Username)
	if overParamLimit(username) {
		return pushURIErrorResponse{path: "/api/v1/push/" + username}, nil
	}
	params := pushParamsFromPostQuery(pushQuery(ctx), request.Params.Token, nil, pushAuthorization(ctx))
	if body := request.Body; body != nil {
		params = pushParamsWithBody(params, body)
	}
	return runPush(s, username, params, pushV1Responses{})
}

// pushRunner is the shape shared by the three handlers: run the service and map
// the outcome to one of the endpoint's response objects. The generic parameter
// is the response interface the caller must return.
type pushRunner[T any] interface {
	success(push.Result) T
	failure(*push.Error) T
}

// push runs the service and converts the outcome through the endpoint's mapper.
func runPush[T any](s *Server, username string, params push.Params, responses pushRunner[T]) (T, error) {
	result, err := s.pushService().Push(context.Background(), username, params)
	if err != nil {
		var zero T
		business, ok := push.AsError(err)
		if !ok {
			return zero, err
		}
		return responses.failure(business), nil
	}
	return responses.success(result), nil
}

// pushGetResponses maps outcomes for GET /push/{username}.
type pushGetResponses struct{}

func (pushGetResponses) success(result push.Result) api.PushGetResponseObject {
	return pushResultResponse{result: result}
}

func (pushGetResponses) failure(err *push.Error) api.PushGetResponseObject {
	return pushErrorResponse{err: err}
}

// pushPostResponses maps outcomes for POST /push/{username}.
type pushPostResponses struct{}

func (pushPostResponses) success(result push.Result) api.PushPostResponseObject {
	return pushResultResponse{result: result}
}

func (pushPostResponses) failure(err *push.Error) api.PushPostResponseObject {
	return pushErrorResponse{err: err}
}

// pushV1Responses maps outcomes for POST /api/v1/push/{username}.
type pushV1Responses struct{}

func (pushV1Responses) success(result push.Result) api.PushPostV1ResponseObject {
	return pushResultResponse{result: result}
}

func (pushV1Responses) failure(err *push.Error) api.PushPostV1ResponseObject {
	return pushErrorResponse{err: err}
}

// pushResultResponse renders the 200 body:
// {success, message, data:{uuid}}. `success` reflects the aggregate delivery
// status — a delivery failure is still HTTP 200 (measured on Node).
type pushResultResponse struct {
	result push.Result
}

// VisitPushGetResponse implements api.PushGetResponseObject.
func (r pushResultResponse) VisitPushGetResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitPushPostResponse implements api.PushPostResponseObject.
func (r pushResultResponse) VisitPushPostResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitPushPostV1Response implements api.PushPostV1ResponseObject.
func (r pushResultResponse) VisitPushPostV1Response(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// write renders the success envelope shared by the three endpoints.
func (r pushResultResponse) write(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, stdhttp.StatusOK, successEnvelope{
		Success: r.result.Success,
		Message: r.result.Message,
		Data:    api.PushResultData{Uuid: r.result.UUID},
	})
}

// pushErrorResponse renders a business failure:
// {success:false, message, code} with the status from the code table.
type pushErrorResponse struct {
	err *push.Error
}

// VisitPushGetResponse implements api.PushGetResponseObject.
func (r pushErrorResponse) VisitPushGetResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitPushPostResponse implements api.PushPostResponseObject.
func (r pushErrorResponse) VisitPushPostResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitPushPostV1Response implements api.PushPostV1ResponseObject.
func (r pushErrorResponse) VisitPushPostV1Response(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// write renders the unified error envelope.
func (r pushErrorResponse) write(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, r.err.Status, errorEnvelope{
		Success: false,
		Message: r.err.Message,
		Code:    r.err.Code,
	})
}

// pushNotFoundResponse renders the SPA catch-all 404 for a GET /push/{username}
// whose username exceeds Fastify's maxParamLength.
type pushNotFoundResponse struct{}

// VisitPushGetResponse implements api.PushGetResponseObject.
func (pushNotFoundResponse) VisitPushGetResponse(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, stdhttp.StatusNotFound, errorEnvelope{
		Success: false,
		Message: pushNotFoundMessage,
		Code:    pushNotFoundCode,
	})
}

// pushURIErrorResponse renders Fastify's raw 414 body for an over-long username
// on the POST routes. Node does not wrap this in the unified envelope: the
// router rejects the request before Nest's exception filter sees it.
type pushURIErrorResponse struct {
	// path is the request path, which Fastify quotes in the message.
	path string
}

// VisitPushPostResponse implements api.PushPostResponseObject.
func (r pushURIErrorResponse) VisitPushPostResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitPushPostV1Response implements api.PushPostV1ResponseObject.
func (r pushURIErrorResponse) VisitPushPostV1Response(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// write renders {error,code,message,statusCode}.
func (r pushURIErrorResponse) write(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, pushURIErrorStatus, struct {
		Error      string `json:"error"`
		Code       string `json:"code"`
		Message    string `json:"message"`
		StatusCode int    `json:"statusCode"`
	}{
		Error:      pushURIErrorText,
		Code:       pushURIErrorCode,
		Message:    "'" + r.path + "'" + pushURIErrorMessage,
		StatusCode: pushURIErrorStatus,
	})
}

// overParamLimit reports whether a path parameter exceeds Fastify's limit.
// JavaScript measures UTF-16 code units; every rune in the BMP counts as one, so
// rune count matches for all but astral-plane characters (emoji), which Node
// counts twice.
func overParamLimit(value string) bool {
	return utf8.RuneCountInString(value) > maxParamLength
}

// pushParamsFromQuery converts the generated query params plus the Authorization
// header into module params.
func pushParamsFromQuery(query api.PushGetParams, authorization string) push.Params {
	return push.Params{
		Title:       query.Title,
		Description: query.Description,
		Short:       query.Short,
		Content:     query.Content,
		Desp:        query.Desp,
		URL:         query.Url,
		Channel:     query.Channel,
		Token:       query.Token,
		To:          query.To,
		Openid:      query.Openid,
		Async:       stringFromPushQueryAsync(query.Async),
		RenderMode:  stringFromRenderMode(query.RenderMode),
		Bearer:      authorization,
	}
}

// pushParamsWithBody overlays a decoded request body onto the query params. Only
// the fields present in the body replace the query value, which is what Node's
// object spread does for every key it can see.
func pushParamsWithBody(p push.Params, body *api.PushRequestBody) push.Params {
	if body == nil {
		return p
	}
	if body.Title != nil {
		p.Title = body.Title
	}
	if body.Description != nil {
		p.Description = body.Description
	}
	if body.Short != nil {
		p.Short = body.Short
	}
	if body.Content != nil {
		p.Content = body.Content
	}
	if body.Desp != nil {
		p.Desp = body.Desp
	}
	if body.Url != nil {
		p.URL = body.Url
	}
	if body.Channel != nil {
		p.Channel = body.Channel
	}
	if body.Token != nil {
		p.Token = body.Token
	}
	if body.To != nil {
		p.To = body.To
	}
	if body.Openid != nil {
		p.Openid = body.Openid
	}
	if body.Async != nil {
		async := string(*body.Async)
		p.Async = &async
	}
	if body.RenderMode != nil {
		mode := string(*body.RenderMode)
		p.RenderMode = &mode
	}
	return p
}

// pushParamsFromPostQuery converts POST /push/{username} query params.
//
// Direct calls without middleware can supply token and async as fallbacks.
// Body precedence is pushParamsWithBody's job: like Node's object spread it
// replaces only the keys the body actually contains.
func pushParamsFromPostQuery(query url.Values, boundToken, boundAsync *string, authorization string) push.Params {
	params := push.Params{Token: boundToken, Async: boundAsync, Bearer: authorization}
	if query == nil {
		return params
	}
	params.Title = pushQueryValue(query, "title")
	params.Description = pushQueryValue(query, "description")
	params.Short = pushQueryValue(query, "short")
	params.Content = pushQueryValue(query, "content")
	params.Desp = pushQueryValue(query, "desp")
	params.URL = pushQueryValue(query, "url")
	params.Channel = pushQueryValue(query, "channel")
	params.Token = pushQueryValue(query, "token")
	params.To = pushQueryValue(query, "to")
	params.Openid = pushQueryValue(query, "openid")
	params.Async = pushQueryValue(query, "async")
	params.RenderMode = pushQueryValue(query, "render_mode")
	return params
}

// pushQueryValue returns the first value for key, or nil when the key is absent.
// Node's @Query() would hand the controller a string[] for a repeated key (the
// service then fails on `.trim()`/comparison); taking the first value is a
// deterministic choice for an input Node does not really support.
func pushQueryValue(query url.Values, key string) *string {
	values := query[key]
	if len(values) == 0 {
		return nil
	}
	value := values[0]
	return &value
}

// stringFromPushQueryAsync widens the GET `async` enum to a plain string.
func stringFromPushQueryAsync(value *api.PushGetParamsAsync) *string {
	if value == nil {
		return nil
	}
	text := string(*value)
	return &text
}

// stringFromPostQueryAsync widens the POST query `async` enum to a plain string.
func stringFromPostQueryAsync(value *api.PushPostParamsAsync) *string {
	if value == nil {
		return nil
	}
	text := string(*value)
	return &text
}

// stringFromRenderMode widens the query `render_mode` enum to a plain string.
func stringFromRenderMode(value *api.RenderMode) *string {
	if value == nil {
		return nil
	}
	text := string(*value)
	return &text
}
