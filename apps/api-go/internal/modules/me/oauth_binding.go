package me

import (
	"context"
	"errors"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
)

// StartOAuthBind implements GET /api/me/oauth/:provider/start
// (me.service.ts startBind). It returns the provider authorize URL for a
// `502`-free redirect; the handler turns it into a 302 with an empty body.
//
// BuildAuthorizeURL already resolves the provider through the same rules as
// AuthService.getProvider (unknown id, missing client id, disabled, or
// incomplete endpoints all raise OAUTH_PROVIDER_NOT_CONFIGURED) and mints the
// single-use state carrying mode="bind" plus the signed-in user, so the module
// does not duplicate either step.
func (s *Service) StartOAuthBind(ctx context.Context, userID int64, providerID string) (string, error) {
	url, err := s.oauth.BuildAuthorizeURL(ctx, providerID, "bind", userID)
	if err != nil {
		return "", translateOAuthError(err)
	}
	return url, nil
}

// UnbindOAuth implements DELETE /api/me/oauth/:provider
// (me.service.ts unbindOAuth).
//
// The password requirement is a lockout guard: an OAuth-only account that
// unbinds its last provider would have no way back in.
func (s *Service) UnbindOAuth(ctx context.Context, userID int64, providerID string) error {
	row, err := s.activeUser(ctx, userID)
	if err != nil {
		return err
	}
	binding, err := s.q.GetOAuthBindingByUserAndProvider(ctx, db.GetOAuthBindingByUserAndProviderParams{
		UserID:   userID,
		Provider: providerID,
	})
	if err != nil {
		if isNoRows(err) {
			return newError(CodeValidationFailed, msgOAuthNotBound)
		}
		return err
	}
	if !row.PasswordHash.Valid || row.PasswordHash.String == "" {
		return newError(CodeValidationFailed, msgSetPasswordFirst)
	}
	return s.q.DeleteOAuthBinding(ctx, binding.ID)
}

// translateOAuthError preserves an oauth module failure's code and message in
// this module's error type so the HTTP layer's status table applies unchanged;
// anything else is a genuine server error and is returned as is.
func translateOAuthError(err error) error {
	var business *oauth.Error
	if !errors.As(err, &business) {
		return err
	}
	return &Error{
		Code:    business.Code,
		Message: business.Message,
		Status:  StatusForCode(business.Code),
	}
}
