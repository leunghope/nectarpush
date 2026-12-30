// Handlers for the channels module.
//
// Covers /api/channels/** incl. types, test, token.
//
// Split out of the former stub file by T2.10 so stage-3 module agents edit
// one file each; bodies and comments are unchanged. T3.0 implemented
// ListChannelTypes (static metadata from internal/channels); the other seven
// methods were wired to the channels module in later stages.
// Do not edit api/openapi.gen.go by hand.
package http

import (
	"context"

	stdhttp "net/http"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	channelmod "github.com/leunghope/nectarpush/apps/api-go/internal/modules/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// ListChannels is GET /api/channels: keyword search plus the optional brief
// projection. The list is never paginated (page_size mirrors items.length).
func (s *Server) ListChannels(ctx context.Context, request api.ListChannelsRequestObject) (api.ListChannelsResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return channelsUnauthorized(), nil
	}
	keyword := ""
	if request.Params.Keyword != nil {
		keyword = *request.Params.Keyword
	}
	brief := request.Params.Brief != nil && *request.Params.Brief
	data, err := s.channelsService().List(ctx, actor.ID, keyword, brief)
	if err != nil {
		return channelsFailureOrError(err)
	}
	return channelsOK(data), nil
}

// CreateChannel is POST /api/channels.
func (s *Server) CreateChannel(ctx context.Context, request api.CreateChannelRequestObject) (api.CreateChannelResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return channelsUnauthorized(), nil
	}
	if request.Body == nil {
		// Node's Zod pipe receives `undefined` and reports one body-level issue.
		return channelsFailure(channelmod.ZodBodyRequired()), nil
	}
	if issues := channelmod.ValidateCreateBody(channelmod.CreateBody{
		Type:        string(request.Body.Type),
		Name:        request.Body.Name,
		Description: request.Body.Description,
	}); len(issues) > 0 {
		return channelsFailure(channelmod.ZodValidationError(issues)), nil
	}
	created, err := s.channelsService().Create(ctx, actor.ID, channelmod.CreateInput{
		Type:        string(request.Body.Type),
		Name:        request.Body.Name,
		Description: request.Body.Description,
		Enabled:     request.Body.Enabled,
		Config:      configInput(request.Body.Config),
		Token:       request.Body.Token,
	})
	if err != nil {
		return channelsFailureOrError(err)
	}
	return channelsOK(created), nil
}

// channelTypesResponse renders GET /api/channels/types.
//
// It exists because the generated api.ListChannelTypes200JSONResponse wraps
// api.ChannelTypeListEnvelope, whose api.ConfigField optional members are plain
// pointers tagged without `omitempty`: encoding them with nil would emit
// "placeholder":null / "help":null / "default":null / "options":null, keys that
// Node's ChannelsService.types() never sends (it spreads each optional member
// only when it is not null). internal/channels.ConfigField models the same
// fields with omitempty, so the payload is serialized from there through
// writeEnvelopeJSON — the writer WriteOK delegates to. WriteOK takes an
// *http.Request that the strict-server Visit method does not receive.
type channelTypesResponse struct {
	data channels.TypeList
}

// VisitListChannelTypesResponse renders the runtime success envelope
// {success:true,message:"",data} with the charset-bearing Content-Type Node
// sends. message is the empty string, exactly like EnvelopeInterceptor.
func (r channelTypesResponse) VisitListChannelTypesResponse(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, stdhttp.StatusOK, successEnvelope{Success: true, Message: "", Data: r.data})
}

// ListChannelTypes returns the 16 static channel-type descriptors
// (T3.0). The metadata is a compile-time constant in internal/channels and does
// not touch the database; the session guard 401/403 gate already ran in the
// session middleware, so the handler only assembles the payload.
func (s *Server) ListChannelTypes(_ context.Context, _ api.ListChannelTypesRequestObject) (api.ListChannelTypesResponseObject, error) {
	return channelTypesResponse{data: channels.ListTypes()}, nil
}

// DeleteChannel is DELETE /api/channels/{id}. Node answers a bare
// `{message}` object, which EnvelopeInterceptor renders without a data key.
func (s *Server) DeleteChannel(ctx context.Context, request api.DeleteChannelRequestObject) (api.DeleteChannelResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return channelsUnauthorized(), nil
	}
	id := channelID(request.Id)
	if id == 0 {
		return channelsFailure(channelmod.ChannelNotFound()), nil
	}
	if err := s.channelsService().Delete(ctx, actor.ID, id); err != nil {
		return channelsFailureOrError(err)
	}
	return channelsMessage("通道已删除"), nil
}

// GetChannel is GET /api/channels/{id}.
func (s *Server) GetChannel(ctx context.Context, request api.GetChannelRequestObject) (api.GetChannelResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return channelsUnauthorized(), nil
	}
	id := channelID(request.Id)
	if id == 0 {
		return channelsFailure(channelmod.ChannelNotFound()), nil
	}
	view, err := s.channelsService().Get(ctx, actor.ID, id)
	if err != nil {
		return channelsFailureOrError(err)
	}
	return channelsOK(view), nil
}

// UpdateChannel is PATCH /api/channels/{id}. `status_only=true` (query or body)
// only toggles enabled; otherwise omitted fields keep their stored value.
func (s *Server) UpdateChannel(ctx context.Context, request api.UpdateChannelRequestObject) (api.UpdateChannelResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return channelsUnauthorized(), nil
	}
	id := channelID(request.Id)
	if id == 0 {
		return channelsFailure(channelmod.ChannelNotFound()), nil
	}
	if request.Body == nil {
		return channelsFailure(channelmod.ZodBodyRequired()), nil
	}
	if issues := channelmod.ValidateUpdateBody(channelmod.UpdateBody{
		Name:        request.Body.Name,
		Description: request.Body.Description,
	}); len(issues) > 0 {
		return channelsFailure(channelmod.ZodValidationError(issues)), nil
	}
	// The contract exposes status_only in the body only; Node additionally reads
	// the `?status_only=true` query string, which the generated request object
	// does not carry (documented deviation, the body form is contract-covered).
	statusOnly := boolValue(request.Body.StatusOnly)
	view, err := s.channelsService().Update(ctx, actor.ID, id, channelmod.UpdateInput{
		StatusOnly:  statusOnly,
		Name:        request.Body.Name,
		Description: request.Body.Description,
		Enabled:     request.Body.Enabled,
		Config:      configInput(request.Body.Config),
		Token:       request.Body.Token,
	})
	if err != nil {
		return channelsFailureOrError(err)
	}
	return channelsOK(view), nil
}

// TestChannel is POST /api/channels/{id}/test. The handler always answers with
// the hand-built {success:true,message:"",data} envelope: the inner `success`
// describes the send, the outer one only says the request was processed.
func (s *Server) TestChannel(ctx context.Context, request api.TestChannelRequestObject) (api.TestChannelResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return channelsUnauthorized(), nil
	}
	id := channelID(request.Id)
	if id == 0 {
		// ParseIdPipe('CHANNEL_NOT_FOUND') runs before the ownership query.
		return channelsFailure(channelmod.ChannelNotFound()), nil
	}
	var overrideTo *string
	if request.Body != nil {
		overrideTo = request.Body.To
	}
	result, err := s.channelsService().Test(ctx, actor.ID, id, overrideTo)
	if err != nil {
		return channelsFailureOrError(err)
	}
	return channelsOK(result), nil
}

// RotateChannelToken is POST /api/channels/{id}/token: the plaintext token is
// returned once and the previous token stops working immediately.
func (s *Server) RotateChannelToken(ctx context.Context, request api.RotateChannelTokenRequestObject) (api.RotateChannelTokenResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return channelsUnauthorized(), nil
	}
	id := channelID(request.Id)
	if id == 0 {
		return channelsFailure(channelmod.ChannelNotFound()), nil
	}
	var token *string
	if request.Body != nil {
		token = request.Body.Token
	}
	plain, err := s.channelsService().RotateToken(ctx, actor.ID, id, token)
	if err != nil {
		return channelsFailureOrError(err)
	}
	return channelsOK(channelmod.TokenData{AccessToken: plain}), nil
}

// channelsService builds the module service for one request. Registry,
// Decrypt and Encrypt come from this package because internal/http owns the
// T3.1 adapter registry wiring and the T2.3 crypto helpers, which the module
// cannot import back without an import cycle.
func (s *Server) channelsService() *channelmod.Service {
	return channelmod.New(s.deps.DB, channelmod.Config{
		Registry:      push.DefaultRegistry(db.ForDB(s.deps.DB)),
		Decrypt:       Decrypt,
		Encrypt:       Encrypt,
		PublicBaseURL: s.cfg.PublicBaseURL,
	})
}

// channelID converts the generated id path (a plain int) to the module's
// positive int64. Node's safeId rejects anything below 1 with the endpoint's
// not-found answer, which the handlers render before touching the service.
func channelID(value api.IdPath) int64 {
	if value < 1 {
		return 0
	}
	return int64(value)
}

// configInput narrows the generated config map to the module's input type.
func configInput(config *api.ChannelConfigInput) map[string]string {
	if config == nil {
		return nil
	}
	return map[string]string(*config)
}

// boolValue safely dereferences an optional boolean.
func boolValue(value *bool) bool {
	return value != nil && *value
}

// channelsResponse renders one channels-module answer. A single type implements
// all seven Visit methods so every handler shares the same envelope writers; the
// generated typed responses drop the `message` key Node always emits.
type channelsResponse struct {
	status int
	body   any
}

// VisitListChannelsResponse implements api.ListChannelsResponseObject.
func (r channelsResponse) VisitListChannelsResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitCreateChannelResponse implements api.CreateChannelResponseObject.
func (r channelsResponse) VisitCreateChannelResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitGetChannelResponse implements api.GetChannelResponseObject.
func (r channelsResponse) VisitGetChannelResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitUpdateChannelResponse implements api.UpdateChannelResponseObject.
func (r channelsResponse) VisitUpdateChannelResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitDeleteChannelResponse implements api.DeleteChannelResponseObject.
func (r channelsResponse) VisitDeleteChannelResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitTestChannelResponse implements api.TestChannelResponseObject.
func (r channelsResponse) VisitTestChannelResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitRotateChannelTokenResponse implements api.RotateChannelTokenResponseObject.
func (r channelsResponse) VisitRotateChannelTokenResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// write emits status + body through the shared envelope writer (charset-bearing
// Content-Type, no trailing newline, HTML characters unescaped).
func (r channelsResponse) write(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, r.status, r.body)
}

// channelsOK renders a 200 success envelope carrying a data block.
func channelsOK(data any) channelsResponse {
	return channelsResponse{status: stdhttp.StatusOK, body: successEnvelope{Success: true, Message: "", Data: data}}
}

// channelsMessageBody is the message-only success envelope: Node's
// EnvelopeInterceptor answers a `{message}` result with `{success,message}` and
// no data key at all.
type channelsMessageBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// channelsMessage renders a 200 success envelope that only carries a message.
func channelsMessage(message string) channelsResponse {
	return channelsResponse{status: stdhttp.StatusOK, body: channelsMessageBody{Success: true, Message: message}}
}

// channelsErrorBody is the failure envelope with the optional details payload
// (Zod issues array or the adapter's per-field errors object). details is
// omitted when empty, so plain business errors render like errorEnvelope.
type channelsErrorBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Code    string `json:"code"`
	Details any    `json:"details,omitempty"`
}

// channelsFailure renders a business error with its code-derived status.
func channelsFailure(err *channelmod.Error) channelsResponse {
	status := StatusFor(ErrorCode(err.Code))
	message := err.Message
	if message == "" {
		message = DefaultMessage(ErrorCode(err.Code))
	}
	return channelsResponse{status: status, body: channelsErrorBody{
		Success: false,
		Message: message,
		Code:    err.Code,
		Details: err.Details,
	}}
}

// channelsUnauthorized renders the 401 session guard answer. The middleware
// normally emits it before the handler; this keeps the guard explicit.
func channelsUnauthorized() channelsResponse {
	return channelsResponse{status: stdhttp.StatusUnauthorized, body: errorEnvelope{
		Success: false,
		Message: DefaultMessage(CodeUnauthorized),
		Code:    string(CodeUnauthorized),
	}}
}

// channelsFailureOrError maps a module error to its envelope. A non-business
// error is returned unchanged so the router turns it into the standard
// 500 INTERNAL_ERROR, exactly like Node's catch-all filter.
func channelsFailureOrError(err error) (channelsResponse, error) {
	if business, ok := channelmod.AsError(err); ok {
		return channelsFailure(business), nil
	}
	return channelsResponse{}, err
}
