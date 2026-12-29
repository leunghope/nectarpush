package me

import (
	"context"
	"os"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// PushSettings implements GET /api/me/push (me.service.ts pushSettings).
func (s *Service) PushSettings(ctx context.Context, userID int64) (PushSettingsView, error) {
	row, err := s.activeUser(ctx, userID)
	if err != nil {
		return PushSettingsView{}, err
	}
	return s.settingsView(ctx, row)
}

// UpdatePushSettings implements PATCH /api/me/push (me.service.ts
// updatePushSettings). The handler passes `body.default_channel ?? null`, so a
// nil pointer means "clear" here — unlike PATCH /api/me.
func (s *Service) UpdatePushSettings(ctx context.Context, userID int64, defaultChannel *string) (PushSettingsView, error) {
	if err := ValidatePushSettings(defaultChannel); err != nil {
		return PushSettingsView{}, err
	}
	// `if (defaultChannel)`: only a non-empty name is validated; an empty string
	// is falsy and simply stored.
	if defaultChannel != nil && *defaultChannel != "" {
		_, err := s.q.GetChannelByOwnerAndName(ctx, db.GetChannelByOwnerAndNameParams{
			OwnerID: userID,
			Name:    *defaultChannel,
		})
		if err != nil {
			if isNoRows(err) {
				return PushSettingsView{}, newError(CodeChannelNotFound, msgInvalidChannelPrefix+*defaultChannel)
			}
			return PushSettingsView{}, err
		}
	}
	if err := s.q.SetUserDefaultChannel(ctx, db.SetUserDefaultChannelParams{
		DefaultChannel: nullString(defaultChannel),
		ID:             userID,
	}); err != nil {
		return PushSettingsView{}, err
	}
	// Prisma's update returns the new row; re-reading it is the same thing for a
	// request-scoped write and keeps settingsView's input type uniform.
	row, err := s.activeUser(ctx, userID)
	if err != nil {
		return PushSettingsView{}, err
	}
	return s.settingsView(ctx, row)
}

// settingsView mirrors me.service.ts settingsView: the endpoint, the masked
// token and the copy-paste curl example.
func (s *Service) settingsView(ctx context.Context, row db.User) (PushSettingsView, error) {
	settings, err := s.settings(ctx)
	if err != nil {
		return PushSettingsView{}, err
	}
	// `options.get('ServerAddress') || http://127.0.0.1:${PORT || '3000'}`.
	// Deliberately not oauth.PublicBase: Node falls back to the local address
	// even when PUBLIC_BASE_URL is set, and never validates the stored value.
	server := settings.Get("ServerAddress")
	if server == "" {
		port := os.Getenv("PORT")
		if port == "" {
			port = "3000"
		}
		server = "http://127.0.0.1:" + port
	}
	endpoint := strings.TrimRight(server, "/") + "/push/" + row.Username
	curl := "curl -X POST '" + endpoint + "' -H 'Content-Type: application/json'" +
		` -d '{"title":"Hi","description":"来自 curl","token":"<你的令牌>"}'`
	return PushSettingsView{
		Username:       row.Username,
		DefaultChannel: nullableString(row.DefaultChannel),
		TokenMasked:    s.maskToken(row.AccessToken),
		PushEndpoint:   endpoint,
		Examples:       map[string]string{"curl": curl},
	}, nil
}
