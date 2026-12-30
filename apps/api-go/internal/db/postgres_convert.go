package db

import pg "github.com/leunghope/nectarpush/apps/api-go/internal/db/postgres"

func convertPGUser(v pg.User) User {
	return User{
		ID: v.ID, Username: v.Username, DisplayName: v.DisplayName,
		PasswordHash: v.PasswordHash, Role: v.Role, Status: v.Status,
		Email: v.Email, DefaultChannel: v.DefaultChannel, AccessToken: v.AccessToken,
		MustChangePassword: v.MustChangePassword, AllowSendEmailToOthers: v.AllowSendEmailToOthers,
		AllowSaveMessage: v.AllowSaveMessage, SessionsRevokedAt: v.SessionsRevokedAt,
		DeletedAt: v.DeletedAt, CreatedAt: v.CreatedAt,
	}
}

func convertPGChannel(v pg.Channel) Channel {
	return Channel{
		ID: v.ID, OwnerId: v.OwnerId, Name: v.Name, Type: v.Type,
		Description: v.Description, Enabled: v.Enabled, Config: v.Config,
		AccessToken: v.AccessToken, CreatedAt: v.CreatedAt,
	}
}

func convertPGEmailCode(v pg.EmailCode) EmailCode {
	return EmailCode{
		ID: v.ID, Email: v.Email, Code: v.Code, Purpose: v.Purpose,
		Token: v.Token, Used: v.Used, ExpiresAt: v.ExpiresAt, CreatedAt: v.CreatedAt,
	}
}

func convertPGMessage(v pg.Message) Message {
	return Message{
		ID: v.ID, OwnerId: v.OwnerId, Uuid: v.Uuid, Title: v.Title,
		Description: v.Description, Content: v.Content, Url: v.Url,
		ChannelName: v.ChannelName, ChannelType: v.ChannelType, To: v.To,
		RenderMode: v.RenderMode, Status: v.Status, ChannelId: v.ChannelId,
		CreatedAt: v.CreatedAt,
	}
}

func convertPGDelivery(v pg.MessageDelivery) MessageDelivery {
	return MessageDelivery{
		ID: v.ID, MessageId: v.MessageId, ChannelId: v.ChannelId,
		ChannelName: v.ChannelName, Status: v.Status, LatencyMs: v.LatencyMs,
		Error: v.Error, CreatedAt: v.CreatedAt,
	}
}

func convertPGOAuthBinding(v pg.OAuthBinding) OAuthBinding {
	return OAuthBinding{
		ID: v.ID, UserId: v.UserId, Provider: v.Provider,
		OauthId: v.OauthId, CreatedAt: v.CreatedAt,
	}
}

func convertPGOption(v pg.Option) Option {
	return Option{Key: v.Key, Value: v.Value}
}

func convertPGWebhook(v pg.Webhook) Webhook {
	return Webhook{
		ID: v.ID, OwnerId: v.OwnerId, Name: v.Name, Link: v.Link,
		TargetChannel: v.TargetChannel, Enabled: v.Enabled, ExtractRule: v.ExtractRule,
		ConstructRule: v.ConstructRule, CreatedAt: v.CreatedAt,
	}
}

func convertPGAccessTokenRow(v pg.ListUsersWithAccessTokenRow) ListUsersWithAccessTokenRow {
	return ListUsersWithAccessTokenRow{ID: v.ID, AccessToken: v.AccessToken}
}

func convertPGUsers(v []pg.User) []User {
	out := make([]User, len(v))
	for i := range v {
		out[i] = convertPGUser(v[i])
	}
	return out
}

func convertPGChannels(v []pg.Channel) []Channel {
	out := make([]Channel, len(v))
	for i := range v {
		out[i] = convertPGChannel(v[i])
	}
	return out
}

func convertPGMessages(v []pg.Message) []Message {
	out := make([]Message, len(v))
	for i := range v {
		out[i] = convertPGMessage(v[i])
	}
	return out
}

func convertPGDeliveries(v []pg.MessageDelivery) []MessageDelivery {
	out := make([]MessageDelivery, len(v))
	for i := range v {
		out[i] = convertPGDelivery(v[i])
	}
	return out
}

func convertPGOAuthBindings(v []pg.OAuthBinding) []OAuthBinding {
	out := make([]OAuthBinding, len(v))
	for i := range v {
		out[i] = convertPGOAuthBinding(v[i])
	}
	return out
}

func convertPGOptions(v []pg.Option) []Option {
	out := make([]Option, len(v))
	for i := range v {
		out[i] = convertPGOption(v[i])
	}
	return out
}

func convertPGWebhooks(v []pg.Webhook) []Webhook {
	out := make([]Webhook, len(v))
	for i := range v {
		out[i] = convertPGWebhook(v[i])
	}
	return out
}

func convertPGAccessTokenRows(v []pg.ListUsersWithAccessTokenRow) []ListUsersWithAccessTokenRow {
	out := make([]ListUsersWithAccessTokenRow, len(v))
	for i := range v {
		out[i] = convertPGAccessTokenRow(v[i])
	}
	return out
}
