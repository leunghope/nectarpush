// Handlers for the me module.
//
// Covers /api/me/** incl. token, push, security, email verification, oauth bind/unbind.
//
// Split out of the former stub file by T2.10 so stage-3 module agents edit one file
// each; bodies and comments were unchanged until T3.7 implemented the ten
// methods below. Business rules live in internal/modules/me; this file only
// translates the contract types, injects the scrypt/AES helpers (the module
// cannot import internal/http back without an import cycle) and writes the
// response envelopes.
//
// Responses never use the generated *200JSONResponse types: those emit
// `Content-Type: application/json` without the charset Fastify sends and drop
// the `message` key the EnvelopeInterceptor always adds. Do not edit
// api/openapi.gen.go by hand.
package http

import (
	"context"
	"log/slog"
	stdhttp "net/http"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	memod "github.com/leunghope/nectarpush/apps/api-go/internal/modules/me"
)

// meLogger adapts slog to me.Logger.
type meLogger struct{}

// Warn implements me.Logger.
func (meLogger) Warn(message string) { slog.Warn(message, "module", "me") }

// meService builds the me service for one request, injecting the helpers that
// live in this package (T2.3 owns the scrypt and AES implementations).
func (s *Server) meService() *memod.Service {
	return memod.New(s.deps.DB, memod.Config{
		HashPassword:   HashPassword,
		VerifyPassword: VerifyPassword,
		Encrypt:        Encrypt,
		Decrypt:        Decrypt,
		Logger:         meLogger{},
	})
}

// DeleteMe is DELETE /api/me: soft-delete and anonymise the account, drop its
// channels/webhooks/bindings, and clear the session cookie in the same answer.
func (s *Server) DeleteMe(ctx context.Context, _ api.DeleteMeRequestObject) (api.DeleteMeResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return meUnauthorized(), nil
	}
	if err := s.meService().DeleteAccount(ctx, actor.ID); err != nil {
		return meFailureOrError(err)
	}
	return meDeleteAccountResponse{}, nil
}

// GetMe is GET /api/me: the signed-in user's own view.
func (s *Server) GetMe(ctx context.Context, _ api.GetMeRequestObject) (api.GetMeResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return meUnauthorized(), nil
	}
	view, err := s.meService().Profile(ctx, actor.ID)
	if err != nil {
		return meFailureOrError(err)
	}
	return meOK(view), nil
}

// UpdateMe is PATCH /api/me: profile, email and password self-service. It is
// one of the two routes the mustChangePassword gate lets through, which is how
// a freshly seeded root escapes the forced password change.
func (s *Server) UpdateMe(ctx context.Context, request api.UpdateMeRequestObject) (api.UpdateMeResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return meUnauthorized(), nil
	}
	if request.Body == nil {
		return meFailure(memod.BodyRequired()), nil
	}
	state, parsed := bodyStateFrom(ctx)
	view, err := s.meService().Update(ctx, actor.ID, memod.UpdateInput{
		ClearDefaultChannel: parsed && state.clearDefaultChannel,
		Username:            request.Body.Username,
		DisplayName:         request.Body.DisplayName,
		OldPassword:         request.Body.OldPassword,
		Password:            request.Body.Password,
		DefaultChannel:      request.Body.DefaultChannel,
		Email:               request.Body.Email,
		EmailCode:           request.Body.EmailCode,
	})
	if err != nil {
		return meFailureOrError(err)
	}
	return meOK(view), nil
}

// SendEmailChangeCode is POST /api/me/email/verification: send a mailbox-change
// code. With SMTP unconfigured it still answers 200 with sent=false.
func (s *Server) SendEmailChangeCode(ctx context.Context, request api.SendEmailChangeCodeRequestObject) (api.SendEmailChangeCodeResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return meUnauthorized(), nil
	}
	if request.Body == nil {
		return meFailure(memod.BodyRequired()), nil
	}
	result, err := s.meService().RequestEmailChange(ctx, actor.ID, request.Body.Email)
	if err != nil {
		return meFailureOrError(err)
	}
	return meOK(result), nil
}

// UnbindOAuth is DELETE /api/me/oauth/{provider}: drop one binding.
func (s *Server) UnbindOAuth(ctx context.Context, request api.UnbindOAuthRequestObject) (api.UnbindOAuthResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return meUnauthorized(), nil
	}
	if err := s.meService().UnbindOAuth(ctx, actor.ID, request.Provider); err != nil {
		return meFailureOrError(err)
	}
	return meMessage(memod.MessageOAuthUnbound), nil
}

// StartOAuthBind is GET /api/me/oauth/{provider}/start: a 302 to the provider
// carrying a single-use state bound to this user in "bind" mode.
func (s *Server) StartOAuthBind(ctx context.Context, request api.StartOAuthBindRequestObject) (api.StartOAuthBindResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return meUnauthorized(), nil
	}
	location, err := s.meService().StartOAuthBind(ctx, actor.ID, request.Provider)
	if err != nil {
		return meFailureOrError(err)
	}
	return meStartOAuthBindResponse{location: location}, nil
}

// GetPushSettings is GET /api/me/push: endpoint, masked token and examples.
func (s *Server) GetPushSettings(ctx context.Context, _ api.GetPushSettingsRequestObject) (api.GetPushSettingsResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return meUnauthorized(), nil
	}
	view, err := s.meService().PushSettings(ctx, actor.ID)
	if err != nil {
		return meFailureOrError(err)
	}
	return meOK(view), nil
}

// UpdatePushSettings is PATCH /api/me/push: the default channel. Node passes
// `body.default_channel ?? null`, so an absent key clears it.
func (s *Server) UpdatePushSettings(ctx context.Context, request api.UpdatePushSettingsRequestObject) (api.UpdatePushSettingsResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return meUnauthorized(), nil
	}
	if request.Body == nil {
		return meFailure(memod.BodyRequired()), nil
	}
	view, err := s.meService().UpdatePushSettings(ctx, actor.ID, request.Body.DefaultChannel)
	if err != nil {
		return meFailureOrError(err)
	}
	return meOK(view), nil
}

// GetMeSecurity is GET /api/me/security: password presence, mail verification
// flags, OAuth bindings and the configured providers.
func (s *Server) GetMeSecurity(ctx context.Context, _ api.GetMeSecurityRequestObject) (api.GetMeSecurityResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return meUnauthorized(), nil
	}
	view, err := s.meService().Security(ctx, actor.ID)
	if err != nil {
		return meFailureOrError(err)
	}
	return meOK(view), nil
}

// RegenerateToken is POST /api/me/token: issue a new global push token and
// return the plaintext, which is the only time it is readable.
func (s *Server) RegenerateToken(ctx context.Context, _ api.RegenerateTokenRequestObject) (api.RegenerateTokenResponseObject, error) {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return meUnauthorized(), nil
	}
	result, err := s.meService().IssueToken(ctx, actor.ID)
	if err != nil {
		return meFailureOrError(err)
	}
	return meOK(result), nil
}

// meResponse renders one me-module answer. A single type implements all ten
// Visit methods so every handler shares the same envelope writers.
type meResponse struct {
	status int
	body   any
}

// VisitDeleteMeResponse implements api.DeleteMeResponseObject.
func (r meResponse) VisitDeleteMeResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitGetMeResponse implements api.GetMeResponseObject.
func (r meResponse) VisitGetMeResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitUpdateMeResponse implements api.UpdateMeResponseObject.
func (r meResponse) VisitUpdateMeResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitSendEmailChangeCodeResponse implements api.SendEmailChangeCodeResponseObject.
func (r meResponse) VisitSendEmailChangeCodeResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitUnbindOAuthResponse implements api.UnbindOAuthResponseObject.
func (r meResponse) VisitUnbindOAuthResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitStartOAuthBindResponse implements api.StartOAuthBindResponseObject for
// the non-redirect answers (401 session guard, 403 provider not configured).
func (r meResponse) VisitStartOAuthBindResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitGetPushSettingsResponse implements api.GetPushSettingsResponseObject.
func (r meResponse) VisitGetPushSettingsResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitUpdatePushSettingsResponse implements api.UpdatePushSettingsResponseObject.
func (r meResponse) VisitUpdatePushSettingsResponse(w stdhttp.ResponseWriter) error {
	return r.write(w)
}

// VisitGetMeSecurityResponse implements api.GetMeSecurityResponseObject.
func (r meResponse) VisitGetMeSecurityResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// VisitRegenerateTokenResponse implements api.RegenerateTokenResponseObject.
func (r meResponse) VisitRegenerateTokenResponse(w stdhttp.ResponseWriter) error { return r.write(w) }

// write emits status + body through the shared envelope writer.
func (r meResponse) write(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, r.status, r.body)
}

// meDeleteAccountResponse is the DELETE /api/me success answer: the cookie is
// cleared first (me.controller.ts `res.clearCookie(SESSION_COOKIE, {path:'/'})`)
// and the body carries only a message, so no data key is emitted.
type meDeleteAccountResponse struct{}

// VisitDeleteMeResponse implements api.DeleteMeResponseObject.
func (meDeleteAccountResponse) VisitDeleteMeResponse(w stdhttp.ResponseWriter) error {
	ClearSessionCookie(w)
	return writeEnvelopeJSON(w, stdhttp.StatusOK, meMessageBody{
		Success: true,
		Message: memod.MessageAccountDeleted,
	})
}

// meStartOAuthBindResponse is the 302 of GET /api/me/oauth/{provider}/start.
// Fastify still serializes the interceptor envelope for a 302 whose handler
// returned undefined, which oauthRedirect already models byte for byte; reusing
// it keeps one description of that shape in the package.
type meStartOAuthBindResponse struct{ location string }

// VisitStartOAuthBindResponse implements api.StartOAuthBindResponseObject.
func (r meStartOAuthBindResponse) VisitStartOAuthBindResponse(w stdhttp.ResponseWriter) error {
	return oauthRedirect{location: r.location}.write(w)
}

// meOK renders a 200 success envelope carrying a data block.
func meOK(data any) meResponse {
	return meResponse{status: stdhttp.StatusOK, body: successEnvelope{Success: true, Message: "", Data: data}}
}

// meMessageBody is the message-only success envelope (no data key).
type meMessageBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// meMessage renders a 200 success envelope that only carries a message.
func meMessage(message string) meResponse {
	return meResponse{status: stdhttp.StatusOK, body: meMessageBody{Success: true, Message: message}}
}

// meErrorBody is the failure envelope with the optional Zod issues payload.
type meErrorBody struct {
	Success bool           `json:"success"`
	Message string         `json:"message"`
	Code    string         `json:"code"`
	Details []memod.Detail `json:"details,omitempty"`
}

// meFailure renders a business error with its code-derived status.
func meFailure(err *memod.Error) meResponse {
	message := err.Message
	if message == "" {
		message = DefaultMessage(ErrorCode(err.Code))
	}
	return meResponse{status: err.Status, body: meErrorBody{
		Success: false,
		Message: message,
		Code:    err.Code,
		Details: err.Details,
	}}
}

// meUnauthorized renders the 401 session-guard answer. The middleware normally
// emits it before the handler; this keeps the guard explicit.
func meUnauthorized() meResponse {
	return meResponse{status: stdhttp.StatusUnauthorized, body: errorEnvelope{
		Success: false,
		Message: DefaultMessage(CodeUnauthorized),
		Code:    string(CodeUnauthorized),
	}}
}

// meFailureOrError maps a module error to its envelope. A non-business error is
// returned unchanged so the router turns it into the standard 500
// INTERNAL_ERROR, exactly like Node's catch-all filter.
func meFailureOrError(err error) (meResponse, error) {
	if business, ok := memod.AsError(err); ok {
		return meFailure(business), nil
	}
	return meResponse{}, err
}
