// OAuth handlers (T3.5).
//
// Covers /api/auth/oauth/*: providers, start, callback. The domain logic lives
// in internal/modules/oauth; this file only maps it onto the generated contract
// types from api/openapi.gen.go (never edit that file by hand).
//
// T3.5 owns this file. Business failures are rendered here as the documented
// JSON error envelope instead of being returned as errors, because router.go
// maps every returned error onto a generic 500.
package http

import (
	"context"
	stdhttp "net/http"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
)

// oauthProvidersEnvelope is the success envelope for the provider list. The
// generated OAuthProviderListEnvelope has no `message` field, but the runtime
// envelope always carries one (apps/api/src/common/envelope.interceptor.ts:32).
type oauthProvidersEnvelope struct {
	Success bool                      `json:"success"`
	Message string                    `json:"message"`
	Data    api.OAuthProviderListData `json:"data"`
}

// oauthProvidersResponse renders the provider list with the runtime envelope.
type oauthProvidersResponse struct{ envelope oauthProvidersEnvelope }

func (response oauthProvidersResponse) VisitListOAuthProvidersResponse(w stdhttp.ResponseWriter) error {
	return writeEnvelopeJSON(w, stdhttp.StatusOK, response.envelope)
}

// oauthRedirect renders the 302 the way the Node controller does
// (auth.controller.ts:186 `res.code(302).header('location', location)` returns
// undefined): the Location header plus the standard success envelope in the
// body, because Fastify still serializes the interceptor's envelope. The
// generated 302 response type only knows about the header, so the envelope is
// written here instead.
type oauthRedirect struct {
	location string
	actor    *Actor
	now      time.Time
}

func (redirect oauthRedirect) write(w stdhttp.ResponseWriter) error {
	if redirect.actor != nil {
		SetSessionCookie(w, *redirect.actor, redirect.now)
	}
	w.Header().Set("location", redirect.location)
	return writeEnvelopeJSON(w, stdhttp.StatusFound, successEnvelope{Success: true, Message: "", Data: nil})
}

// oauthStartRedirect is the 302 response of /api/auth/oauth/{provider}/start.
type oauthStartRedirect struct{ redirect oauthRedirect }

func (response oauthStartRedirect) VisitOauthStartResponse(w stdhttp.ResponseWriter) error {
	return response.redirect.write(w)
}

// oauthCallbackRedirect is the 302 response of the provider callback; on a
// successful login it also attaches the session cookie.
type oauthCallbackRedirect struct{ redirect oauthRedirect }

func (response oauthCallbackRedirect) VisitOauthCallbackResponse(w stdhttp.ResponseWriter) error {
	return response.redirect.write(w)
}

// ListOAuthProviders mirrors auth.controller.ts:126: public, configured
// providers only, id + display name + optional icon (no client_id/secret).
func (s *Server) ListOAuthProviders(ctx context.Context, _ api.ListOAuthProvidersRequestObject) (api.ListOAuthProvidersResponseObject, error) {
	providers, err := oauth.New(s.deps.DB).ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]api.OAuthProviderSummary, 0, len(providers))
	for _, provider := range providers {
		displayName := provider.DisplayName
		if displayName == "" {
			displayName = provider.ID
		}
		summary := api.OAuthProviderSummary{Id: provider.ID, DisplayName: displayName}
		if provider.Icon != "" {
			icon := provider.Icon
			summary.Icon = &icon
		}
		items = append(items, summary)
	}
	return oauthProvidersResponse{envelope: oauthProvidersEnvelope{
		Success: true,
		Message: "",
		Data:    api.OAuthProviderListData{Items: items},
	}}, nil
}

// OauthStart mirrors auth.controller.ts:137: a configured provider answers 302
// with Location, anything else is the 403 OAUTH_PROVIDER_NOT_CONFIGURED JSON.
func (s *Server) OauthStart(ctx context.Context, request api.OauthStartRequestObject) (api.OauthStartResponseObject, error) {
	location, err := oauth.New(s.deps.DB).BuildAuthorizeURL(ctx, request.Provider, "login", 0)
	if err != nil {
		code, message, ok := oauthFailure(err)
		if !ok {
			return nil, err
		}
		return api.OauthStart403JSONResponse{ForbiddenJSONResponse: api.ForbiddenJSONResponse{
			Success: false,
			Message: message,
			Code:    &code,
		}}, nil
	}
	return oauthStartRedirect{redirect: oauthRedirect{location: location, now: time.Now()}}, nil
}

// OauthCallback mirrors auth.controller.ts:148: the callback never returns a
// JSON error — it redirects back to the SPA with `?oauth_error=<slug>`.
func (s *Server) OauthCallback(ctx context.Context, request api.OauthCallbackRequestObject) (api.OauthCallbackResponseObject, error) {
	result, err := oauth.New(s.deps.DB).Callback(ctx, request.Provider, request.Params.Code, request.Params.State)
	if err != nil {
		return nil, err
	}
	redirect := oauthRedirect{location: result.Location, now: time.Now()}
	if result.SetSession && result.User != nil {
		redirect.actor = actorFromUser(result.User)
	}
	return oauthCallbackRedirect{redirect: redirect}, nil
}

// oauthFailure converts a domain error into the contract code + status for the
// endpoints whose contract only documents JSON failures.
func oauthFailure(err error) (api.ErrorCode, string, bool) {
	code, ok := oauth.CodeOf(err)
	if !ok {
		return "", "", false
	}
	message := err.Error()
	switch code {
	case oauth.CodeOAuthProviderNotConfig:
		return api.OAUTHPROVIDERNOTCONFIGURED, message, true
	case oauth.CodeValidationFailed:
		return api.VALIDATIONFAILED, message, true
	default:
		return "", "", false
	}
}

// actorFromUser builds the session actor for the freshly authenticated account.
func actorFromUser(user *db.User) *Actor {
	return &Actor{
		ID:                     user.ID,
		Username:               user.Username,
		DisplayName:            user.DisplayName,
		Role:                   user.Role,
		Status:                 user.Status,
		Email:                  user.Email,
		DefaultChannel:         user.DefaultChannel,
		AllowSendEmailToOthers: user.AllowSendEmailToOthers,
		AllowSaveMessage:       user.AllowSaveMessage,
		MustChangePassword:     user.MustChangePassword,
		AccessToken:            user.AccessToken,
	}
}
