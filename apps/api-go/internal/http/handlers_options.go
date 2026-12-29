// Handlers for the options module.
//
// Covers /api/options/** incl. oauth2 discover/callback.
//
// Split out of the former stub file by T2.10 so stage-3 module agents edit
// one file each. T3.9 replaced the four 501 stubs with the port of
// apps/api/src/modules/options. Do not edit api/openapi.gen.go by hand.
package http

import (
	"context"
	stdhttp "net/http"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	optionsmod "github.com/leunghope/nectarpush/apps/api-go/internal/modules/options"
)

// optionsService builds the options module for one request, mirroring the
// NestJS dependency injection of OptionsService.
func (s *Server) optionsService() *optionsmod.Service {
	return optionsmod.New(s.deps.DB, optionsmod.Config{PublicBaseURL: s.cfg.PublicBaseURL})
}

// optionsRootGuard mirrors the controller's `@UseGuards(SessionGuard)
// @Roles('root')`: no actor → 401 envelope, any non-root role → 403 envelope.
// The middleware normally answers anonymous requests first; keeping the check
// here makes each handler self-describing.
func optionsRootGuard(ctx context.Context) (optionsResponse, bool) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return optionsUnauthorized(), true
	}
	if forbidden := optionsmod.RequireRoot(actor.Role); forbidden != nil {
		return optionsFailure(forbidden), true
	}
	return optionsResponse{}, false
}

// optionsResponse renders any of this module's four operations. The generated
// response objects only expose Visit<Op>Response; one local struct implements
// all four so the envelope writer stays the single serialization path (the
// generated writers would drop `message` and reorder members).
type optionsResponse struct {
	status int
	body   any
}

func (r optionsResponse) VisitGetOptionsResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

func (r optionsResponse) VisitUpdateOptionResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

func (r optionsResponse) VisitGetOAuth2CallbackBaseResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

func (r optionsResponse) VisitDiscoverOAuth2Response(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// write emits status + body through the shared envelope writer.
func (r optionsResponse) write(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, r.status, r.body)
}

// optionsOK renders a 200 success envelope carrying a data block
// (`{success:true,message:"",data}`).
func optionsOK(data any) optionsResponse {
	return optionsResponse{status: stdhttp.StatusOK, body: successEnvelope{Success: true, Message: "", Data: data}}
}

// optionsMessageBody is the message-only success envelope: Node's
// EnvelopeInterceptor answers a `{message}` result with `{success,message}` and
// no data key at all (measured: PATCH → {"success":true,"message":"设置已保存"}).
type optionsMessageBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// optionsMessage renders a 200 success envelope that only carries a message.
func optionsMessage(message string) optionsResponse {
	return optionsResponse{status: stdhttp.StatusOK, body: optionsMessageBody{Success: true, Message: message}}
}

// optionsErrorBody is the failure envelope with the optional details payload
// (Zod issues array). details is omitted when empty.
type optionsErrorBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Code    string `json:"code"`
	Details any    `json:"details,omitempty"`
}

// optionsFailure renders a module business error with its code-derived status.
func optionsFailure(err *optionsmod.Error) optionsResponse {
	status := StatusFor(ErrorCode(err.Code))
	message := err.Message
	if message == "" {
		message = DefaultMessage(ErrorCode(err.Code))
	}
	return optionsResponse{status: status, body: optionsErrorBody{
		Success: false,
		Message: message,
		Code:    err.Code,
		Details: err.Details,
	}}
}

// optionsUnauthorized renders the 401 session guard answer.
func optionsUnauthorized() optionsResponse {
	return optionsResponse{status: stdhttp.StatusUnauthorized, body: errorEnvelope{
		Success: false,
		Message: DefaultMessage(CodeUnauthorized),
		Code:    string(CodeUnauthorized),
	}}
}

// optionsFailureOrError maps a module error to its envelope. A non-business
// error is returned unchanged so the router renders the standard 500
// INTERNAL_ERROR, exactly like Node's catch-all filter.
func optionsFailureOrError(err error) (optionsResponse, error) {
	if business, ok := optionsmod.AsError(err); ok {
		return optionsFailure(business), nil
	}
	return optionsResponse{}, err
}

// GetOptions is GET /api/options: the 21-entry default list merged with the
// stored rows, sorted by key, sensitive values masked.
func (s *Server) GetOptions(ctx context.Context, _ api.GetOptionsRequestObject) (api.GetOptionsResponseObject, error) {
	if failure, blocked := optionsRootGuard(ctx); blocked {
		return failure, nil
	}
	list, err := s.optionsService().All(ctx)
	if err != nil {
		return optionsFailureOrError(err)
	}
	return optionsOK(list), nil
}

// UpdateOption is PATCH /api/options: the dependency gate runs before the
// upsert, and the success answer is the bare message envelope.
func (s *Server) UpdateOption(ctx context.Context, request api.UpdateOptionRequestObject) (api.UpdateOptionResponseObject, error) {
	if failure, blocked := optionsRootGuard(ctx); blocked {
		return failure, nil
	}
	if request.Body == nil {
		return optionsFailure(optionsmod.BodyRequired()), nil
	}
	if issues := optionsmod.ValidateUpdateBody(request.Body.Key, request.Body.Value); len(issues) > 0 {
		return optionsFailure(optionsmod.ValidationError(issues...)), nil
	}
	if err := s.optionsService().Set(ctx, request.Body.Key, request.Body.Value); err != nil {
		return optionsFailureOrError(err)
	}
	return optionsMessage("设置已保存"), nil
}

// GetOAuth2CallbackBase is GET /api/options/oauth2/callback: the OAuth2 redirect
// base URL plus which precedence level produced it.
func (s *Server) GetOAuth2CallbackBase(ctx context.Context, _ api.GetOAuth2CallbackBaseRequestObject) (api.GetOAuth2CallbackBaseResponseObject, error) {
	if failure, blocked := optionsRootGuard(ctx); blocked {
		return failure, nil
	}
	base, err := s.optionsService().PublicBase(ctx)
	if err != nil {
		return optionsFailureOrError(err)
	}
	return optionsOK(base), nil
}

// DiscoverOAuth2 is POST /api/options/oauth2/discover: fetch an OIDC discovery
// document and report the mapped provider fields.
func (s *Server) DiscoverOAuth2(ctx context.Context, request api.DiscoverOAuth2RequestObject) (api.DiscoverOAuth2ResponseObject, error) {
	if failure, blocked := optionsRootGuard(ctx); blocked {
		return failure, nil
	}
	if request.Body == nil {
		return optionsFailure(optionsmod.BodyRequired()), nil
	}
	if issues := optionsmod.ValidateDiscoverURL(request.Body.Url); len(issues) > 0 {
		return optionsFailure(optionsmod.ValidationError(issues...)), nil
	}
	result, err := s.optionsService().Discover(ctx, request.Body.Url)
	if err != nil {
		return optionsFailureOrError(err)
	}
	return optionsOK(result), nil
}
