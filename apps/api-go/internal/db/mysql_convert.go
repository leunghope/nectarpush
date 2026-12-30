package db

import (
	"database/sql"

	mysqlgen "github.com/leunghope/nectarpush/apps/api-go/internal/db/mysql"
)

func convertMySQLUser(v mysqlgen.User) User {
	return User{
		ID: v.ID, Username: v.Username, DisplayName: v.Displayname,
		PasswordHash: v.Passwordhash, Role: v.Role, Status: v.Status,
		Email: v.Email, DefaultChannel: v.Defaultchannel, AccessToken: v.Accesstoken,
		MustChangePassword: v.Mustchangepassword, AllowSendEmailToOthers: v.Allowsendemailtoothers,
		AllowSaveMessage: v.Allowsavemessage, SessionsRevokedAt: v.Sessionsrevokedat,
		DeletedAt: v.Deletedat, CreatedAt: v.Createdat,
	}
}

func convertMySQLChannel(v mysqlgen.Channel) Channel {
	return Channel{
		ID: v.ID, OwnerId: v.Ownerid, Name: v.Name, Type: v.Type,
		Description: v.Description, Enabled: v.Enabled, Config: v.Config,
		AccessToken: v.Accesstoken, CreatedAt: v.Createdat,
	}
}

func convertMySQLEmailCode(v mysqlgen.Emailcode) EmailCode {
	return EmailCode{
		ID: v.ID, Email: v.Email, Code: v.Code, Purpose: v.Purpose,
		Token: v.Token, Used: v.Used, ExpiresAt: v.Expiresat, CreatedAt: v.Createdat,
	}
}

func convertMySQLMessage(v mysqlgen.Message) Message {
	return Message{
		ID: v.ID, OwnerId: v.Ownerid, Uuid: v.Uuid, Title: v.Title,
		Description: v.Description, Content: v.Content, Url: v.Url,
		ChannelName: v.Channelname, ChannelType: v.Channeltype, To: v.To,
		RenderMode: v.Rendermode, Status: v.Status, ChannelId: v.Channelid,
		CreatedAt: v.Createdat,
	}
}

func convertMySQLMessageDelivery(v mysqlgen.Messagedelivery) MessageDelivery {
	return MessageDelivery{
		ID: v.ID, MessageId: v.Messageid, ChannelId: v.Channelid,
		ChannelName: v.Channelname, Status: v.Status, LatencyMs: v.Latencyms,
		Error: v.Error, CreatedAt: v.Createdat,
	}
}

func convertMySQLOAuthBinding(v mysqlgen.Oauthbinding) OAuthBinding {
	return OAuthBinding{
		ID: v.ID, UserId: v.Userid, Provider: v.Provider,
		OauthId: v.Oauthid, CreatedAt: v.Createdat,
	}
}

func convertMySQLOption(v mysqlgen.Option) Option {
	return Option{Key: v.Key, Value: v.Value}
}

func convertMySQLWebhook(v mysqlgen.Webhook) Webhook {
	return Webhook{
		ID: v.ID, OwnerId: v.Ownerid, Name: v.Name, Link: v.Link,
		TargetChannel: v.Targetchannel, Enabled: v.Enabled, ExtractRule: v.Extractrule,
		ConstructRule: v.Constructrule, CreatedAt: v.Createdat,
	}
}

func convertMySQLAccessTokenRow(v mysqlgen.ListUsersWithAccessTokenRow) ListUsersWithAccessTokenRow {
	return ListUsersWithAccessTokenRow{ID: v.ID, AccessToken: v.Accesstoken}
}

func convertMySQLUsers(v []mysqlgen.User) []User {
	out := make([]User, len(v))
	for i := range v {
		out[i] = convertMySQLUser(v[i])
	}
	return out
}

func convertMySQLChannels(v []mysqlgen.Channel) []Channel {
	out := make([]Channel, len(v))
	for i := range v {
		out[i] = convertMySQLChannel(v[i])
	}
	return out
}

func convertMySQLMessages(v []mysqlgen.Message) []Message {
	out := make([]Message, len(v))
	for i := range v {
		out[i] = convertMySQLMessage(v[i])
	}
	return out
}

func convertMySQLDeliveries(v []mysqlgen.Messagedelivery) []MessageDelivery {
	out := make([]MessageDelivery, len(v))
	for i := range v {
		out[i] = convertMySQLMessageDelivery(v[i])
	}
	return out
}

func convertMySQLOAuthBindings(v []mysqlgen.Oauthbinding) []OAuthBinding {
	out := make([]OAuthBinding, len(v))
	for i := range v {
		out[i] = convertMySQLOAuthBinding(v[i])
	}
	return out
}

func convertMySQLOptions(v []mysqlgen.Option) []Option {
	out := make([]Option, len(v))
	for i := range v {
		out[i] = convertMySQLOption(v[i])
	}
	return out
}

func convertMySQLWebhooks(v []mysqlgen.Webhook) []Webhook {
	out := make([]Webhook, len(v))
	for i := range v {
		out[i] = convertMySQLWebhook(v[i])
	}
	return out
}

func convertMySQLAccessTokenRows(v []mysqlgen.ListUsersWithAccessTokenRow) []ListUsersWithAccessTokenRow {
	out := make([]ListUsersWithAccessTokenRow, len(v))
	for i := range v {
		out[i] = convertMySQLAccessTokenRow(v[i])
	}
	return out
}

// boolFlag / boolNullFlag render the CASE WHEN flags used by generated MySQL
// queries. sqlc infers some CASE parameters as strings/nullable strings.
func boolFlag(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

func boolNullFlag(v bool) sql.NullString {
	return sql.NullString{String: boolFlag(v), Valid: true}
}

func boolNullInt64(v bool) sql.NullInt64 {
	if v {
		return sql.NullInt64{Int64: 1, Valid: true}
	}
	return sql.NullInt64{Int64: 0, Valid: true}
}
