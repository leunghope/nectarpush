package me

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
)

// Security implements GET /api/me/security (me.service.ts security).
func (s *Service) Security(ctx context.Context, userID int64) (SecurityView, error) {
	row, err := s.activeUser(ctx, userID)
	if err != nil {
		return SecurityView{}, err
	}
	settings, err := s.settings(ctx)
	if err != nil {
		return SecurityView{}, err
	}
	providers := s.allProviders(settings)
	bindings, err := s.q.ListOAuthBindingsByUser(ctx, userID)
	if err != nil {
		return SecurityView{}, err
	}
	return SecurityView{
		// Boolean(row.passwordHash): an empty hash counts as "no password".
		HasPassword:              row.PasswordHash.Valid && row.PasswordHash.String != "",
		EmailVerificationEnabled: settings.Bool("EmailVerificationEnabled"),
		EmailChangeRequiresCode:  smtpReady(settings),
		Oauth: OAuthSecurityView{
			Bindings:  bindingViews(bindings, providers),
			Providers: providerSummaries(providers),
		},
	}, nil
}

// allProviders mirrors auth.service.ts listAllProviders: parse the option,
// normalize it, and treat any failure as "no providers configured".
func (s *Service) allProviders(settings oauth.Settings) []oauth.Provider {
	providers, err := oauth.NormalizeProviders(oauth.ParseProvidersJSON(settings.Get("OAuth2Providers")))
	if err != nil {
		s.warn("me: normalize OAuth2Providers: " + err.Error())
		return nil
	}
	return providers
}
