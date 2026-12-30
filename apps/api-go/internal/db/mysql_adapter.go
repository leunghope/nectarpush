package db

import (
	"context"
	"database/sql"
	"strings"

	pkg "github.com/leunghope/nectarpush/apps/api-go/internal/db/mysql"
)

type mysqlQuerier struct {
	q        *pkg.Queries
	executor SQLExecutor
}

var _ Querier = (*mysqlQuerier)(nil)

func newMySQLQuerier(executor SQLExecutor) Querier {
	return &mysqlQuerier{q: pkg.New(executor), executor: executor}
}

func (a *mysqlQuerier) ChannelReferences(ctx context.Context, arg ChannelReferencesParams) (int64, error) {
	v, err := a.q.ChannelReferences(ctx, pkg.ChannelReferencesParams{
		OwnerID:     arg.OwnerID,
		DefaultName: arg.DefaultName,
		TargetName:  arg.TargetName,
	})
	return int64(v), err
}

func (a *mysqlQuerier) CountMessages(ctx context.Context, arg CountMessagesParams) (int64, error) {
	return a.q.CountMessages(ctx, pkg.CountMessagesParams{
		OwnerID:     arg.OwnerID,
		ChannelName: arg.ChannelName,
		Status:      arg.Status,
		Since:       arg.Since,
		UntilMs:     arg.Until,
		Keyword:     arg.Keyword,
	})
}

func (a *mysqlQuerier) CountUnfinishedMessages(ctx context.Context) (int64, error) {
	return a.q.CountUnfinishedMessages(ctx)
}

func (a *mysqlQuerier) CountUsers(ctx context.Context, arg CountUsersParams) (int64, error) {
	return a.q.CountUsers(ctx, pkg.CountUsersParams{
		IncludeDeleted: arg.IncludeDeleted,
		Keyword:        arg.Keyword,
	})
}

func (a *mysqlQuerier) CreateChannel(ctx context.Context, arg CreateChannelParams) (Channel, error) {
	id, err := a.q.CreateChannel(ctx, pkg.CreateChannelParams{
		OwnerID:     arg.OwnerID,
		Name:        arg.Name,
		Type:        arg.Type,
		Description: arg.Description,
		Enabled:     arg.Enabled,
		Config:      arg.Config,
		AccessToken: arg.AccessToken,
		CreatedAt:   arg.CreatedAt,
	})
	if err != nil {
		return Channel{}, err
	}
	v, err := a.q.GetChannelByID(ctx, id)
	if err != nil {
		return Channel{}, err
	}
	return convertMySQLChannel(v), nil
}

func (a *mysqlQuerier) CreateDelivery(ctx context.Context, arg CreateDeliveryParams) (MessageDelivery, error) {
	id, err := a.q.CreateDelivery(ctx, pkg.CreateDeliveryParams{
		MessageID:   arg.MessageID,
		ChannelID:   arg.ChannelID,
		ChannelName: arg.ChannelName,
		Status:      arg.Status,
		LatencyMs:   arg.LatencyMs,
		Error:       arg.Error,
		CreatedAt:   arg.CreatedAt,
	})
	if err != nil {
		return MessageDelivery{}, err
	}
	v, err := a.q.GetDeliveryByID(ctx, id)
	if err != nil {
		return MessageDelivery{}, err
	}
	return convertMySQLMessageDelivery(v), nil
}

func (a *mysqlQuerier) CreateEmailCode(ctx context.Context, arg CreateEmailCodeParams) (EmailCode, error) {
	id, err := a.q.CreateEmailCode(ctx, pkg.CreateEmailCodeParams{
		Email:     arg.Email,
		Code:      arg.Code,
		Purpose:   arg.Purpose,
		Token:     arg.Token,
		ExpiresAt: arg.ExpiresAt,
		CreatedAt: arg.CreatedAt,
	})
	if err != nil {
		return EmailCode{}, err
	}
	return a.fetchEmailCode(ctx, id)
}

func (a *mysqlQuerier) CreateMessage(ctx context.Context, arg CreateMessageParams) (Message, error) {
	id, err := a.q.CreateMessage(ctx, pkg.CreateMessageParams{
		OwnerID:     arg.OwnerID,
		Uuid:        arg.Uuid,
		Title:       arg.Title,
		Description: arg.Description,
		Content:     arg.Content,
		Url:         arg.Url,
		ChannelName: arg.ChannelName,
		ChannelType: arg.ChannelType,
		Recipient:   arg.To,
		RenderMode:  arg.RenderMode,
		Status:      arg.Status,
		ChannelID:   arg.ChannelID,
		CreatedAt:   arg.CreatedAt,
	})
	if err != nil {
		return Message{}, err
	}
	v, err := a.q.GetMessageByID(ctx, id)
	if err != nil {
		return Message{}, err
	}
	return convertMySQLMessage(v), nil
}

func (a *mysqlQuerier) CreateOAuthBinding(ctx context.Context, arg CreateOAuthBindingParams) (OAuthBinding, error) {
	id, err := a.q.CreateOAuthBinding(ctx, pkg.CreateOAuthBindingParams{
		UserID:    arg.UserID,
		Provider:  arg.Provider,
		OauthID:   arg.OauthID,
		CreatedAt: arg.CreatedAt,
	})
	if err != nil {
		return OAuthBinding{}, err
	}
	return a.fetchOAuthBinding(ctx, id)
}

func (a *mysqlQuerier) CreateUser(ctx context.Context, arg CreateUserParams) (User, error) {
	id, err := a.q.CreateUser(ctx, pkg.CreateUserParams{
		Username:               arg.Username,
		DisplayName:            arg.DisplayName,
		PasswordHash:           arg.PasswordHash,
		Role:                   arg.Role,
		Email:                  arg.Email,
		MustChangePassword:     arg.MustChangePassword,
		AllowSendEmailToOthers: arg.AllowSendEmailToOthers,
		AllowSaveMessage:       arg.AllowSaveMessage,
		CreatedAt:              arg.CreatedAt,
	})
	if err != nil {
		return User{}, err
	}
	v, err := a.q.GetUserByID(ctx, id)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) CreateWebhook(ctx context.Context, arg CreateWebhookParams) (Webhook, error) {
	id, err := a.q.CreateWebhook(ctx, pkg.CreateWebhookParams{
		OwnerID:       arg.OwnerID,
		Name:          arg.Name,
		Link:          arg.Link,
		TargetChannel: arg.TargetChannel,
		Enabled:       arg.Enabled,
		ExtractRule:   arg.ExtractRule,
		ConstructRule: arg.ConstructRule,
		CreatedAt:     arg.CreatedAt,
	})
	if err != nil {
		return Webhook{}, err
	}
	v, err := a.q.GetWebhookByID(ctx, id)
	if err != nil {
		return Webhook{}, err
	}
	return convertMySQLWebhook(v), nil
}

func (a *mysqlQuerier) DeleteAllMessages(ctx context.Context) (int64, error) {
	return a.q.DeleteAllMessages(ctx)
}

func (a *mysqlQuerier) DeleteChannel(ctx context.Context, id int64) error {
	return a.q.DeleteChannel(ctx, id)
}

func (a *mysqlQuerier) DeleteChannelsByOwner(ctx context.Context, ownerID int64) error {
	return a.q.DeleteChannelsByOwner(ctx, ownerID)
}

func (a *mysqlQuerier) DeleteMessage(ctx context.Context, id int64) error {
	return a.q.DeleteMessage(ctx, id)
}

func (a *mysqlQuerier) DeleteMessagesByOwner(ctx context.Context, ownerID int64) (int64, error) {
	return a.q.DeleteMessagesByOwner(ctx, ownerID)
}

func (a *mysqlQuerier) DeleteOAuthBinding(ctx context.Context, id int64) error {
	return a.q.DeleteOAuthBinding(ctx, id)
}

func (a *mysqlQuerier) DeleteOAuthBindingsByUser(ctx context.Context, userID int64) error {
	return a.q.DeleteOAuthBindingsByUser(ctx, userID)
}

func (a *mysqlQuerier) DeleteWebhook(ctx context.Context, id int64) error {
	return a.q.DeleteWebhook(ctx, id)
}

func (a *mysqlQuerier) DeleteWebhooksByOwner(ctx context.Context, ownerID int64) error {
	return a.q.DeleteWebhooksByOwner(ctx, ownerID)
}

func (a *mysqlQuerier) DetachMessageDeliveriesFromChannel(ctx context.Context, channelID sql.NullInt64) error {
	return a.q.DetachMessageDeliveriesFromChannel(ctx, channelID)
}

func (a *mysqlQuerier) DetachMessagesFromChannel(ctx context.Context, channelID sql.NullInt64) error {
	return a.q.DetachMessagesFromChannel(ctx, channelID)
}

func (a *mysqlQuerier) FinishDelivery(ctx context.Context, arg FinishDeliveryParams) (MessageDelivery, error) {
	if err := a.q.FinishDelivery(ctx, pkg.FinishDeliveryParams{
		Status:    arg.Status,
		LatencyMs: arg.LatencyMs,
		Error:     arg.Error,
		ID:        arg.ID,
	}); err != nil {
		return MessageDelivery{}, err
	}
	v, err := a.q.GetDeliveryByID(ctx, arg.ID)
	if err != nil {
		return MessageDelivery{}, err
	}
	return convertMySQLMessageDelivery(v), nil
}

func (a *mysqlQuerier) GetActiveUserByID(ctx context.Context, id int64) (User, error) {
	v, err := a.q.GetActiveUserByID(ctx, id)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetActiveUserByUsername(ctx context.Context, username string) (User, error) {
	v, err := a.q.GetActiveUserByUsername(ctx, username)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetChannelByIDAndOwner(ctx context.Context, arg GetChannelByIDAndOwnerParams) (Channel, error) {
	v, err := a.q.GetChannelByIDAndOwner(ctx, pkg.GetChannelByIDAndOwnerParams{
		ID:      arg.ID,
		OwnerID: arg.OwnerID,
	})
	if err != nil {
		return Channel{}, err
	}
	return convertMySQLChannel(v), nil
}

func (a *mysqlQuerier) GetChannelByOwnerAndName(ctx context.Context, arg GetChannelByOwnerAndNameParams) (Channel, error) {
	v, err := a.q.GetChannelByOwnerAndName(ctx, pkg.GetChannelByOwnerAndNameParams{
		OwnerID: arg.OwnerID,
		Name:    arg.Name,
	})
	if err != nil {
		return Channel{}, err
	}
	return convertMySQLChannel(v), nil
}

func (a *mysqlQuerier) GetChannelByOwnerAndType(ctx context.Context, arg GetChannelByOwnerAndTypeParams) (Channel, error) {
	v, err := a.q.GetChannelByOwnerAndType(ctx, pkg.GetChannelByOwnerAndTypeParams{
		OwnerID: arg.OwnerID,
		Type:    arg.Type,
	})
	if err != nil {
		return Channel{}, err
	}
	return convertMySQLChannel(v), nil
}

func (a *mysqlQuerier) GetDeletedUserByID(ctx context.Context, id int64) (User, error) {
	v, err := a.q.GetDeletedUserByID(ctx, id)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetLatestEmailCode(ctx context.Context, arg GetLatestEmailCodeParams) (EmailCode, error) {
	v, err := a.q.GetLatestEmailCode(ctx, pkg.GetLatestEmailCodeParams{
		Email:   arg.Email,
		Purpose: arg.Purpose,
	})
	if err != nil {
		return EmailCode{}, err
	}
	return convertMySQLEmailCode(v), nil
}

func (a *mysqlQuerier) GetLatestEmailCodeByToken(ctx context.Context, arg GetLatestEmailCodeByTokenParams) (EmailCode, error) {
	v, err := a.q.GetLatestEmailCodeByToken(ctx, pkg.GetLatestEmailCodeByTokenParams{
		Email:   arg.Email,
		Purpose: arg.Purpose,
		Token:   sql.NullString{String: arg.Token, Valid: true},
	})
	if err != nil {
		return EmailCode{}, err
	}
	return convertMySQLEmailCode(v), nil
}

func (a *mysqlQuerier) GetMessageByIDAndOwner(ctx context.Context, arg GetMessageByIDAndOwnerParams) (Message, error) {
	v, err := a.q.GetMessageByIDAndOwner(ctx, pkg.GetMessageByIDAndOwnerParams{
		ID:      arg.ID,
		OwnerID: arg.OwnerID,
	})
	if err != nil {
		return Message{}, err
	}
	return convertMySQLMessage(v), nil
}

func (a *mysqlQuerier) GetMessageByUUID(ctx context.Context, uuid string) (Message, error) {
	v, err := a.q.GetMessageByUUID(ctx, uuid)
	if err != nil {
		return Message{}, err
	}
	return convertMySQLMessage(v), nil
}

func (a *mysqlQuerier) GetOAuthBindingByProviderAndOauthID(ctx context.Context, arg GetOAuthBindingByProviderAndOauthIDParams) (OAuthBinding, error) {
	v, err := a.q.GetOAuthBindingByProviderAndOauthID(ctx, pkg.GetOAuthBindingByProviderAndOauthIDParams{
		Provider: arg.Provider,
		OauthID:  arg.OauthID,
	})
	if err != nil {
		return OAuthBinding{}, err
	}
	return convertMySQLOAuthBinding(v), nil
}

func (a *mysqlQuerier) GetOAuthBindingByUserAndProvider(ctx context.Context, arg GetOAuthBindingByUserAndProviderParams) (OAuthBinding, error) {
	v, err := a.q.GetOAuthBindingByUserAndProvider(ctx, pkg.GetOAuthBindingByUserAndProviderParams{
		UserID:   arg.UserID,
		Provider: arg.Provider,
	})
	if err != nil {
		return OAuthBinding{}, err
	}
	return convertMySQLOAuthBinding(v), nil
}

func (a *mysqlQuerier) GetRootUser(ctx context.Context) (User, error) {
	v, err := a.q.GetRootUser(ctx)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetUserByEmail(ctx context.Context, email string) (User, error) {
	v, err := a.q.GetUserByEmail(ctx, sql.NullString{String: email, Valid: true})
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetUserByEmailAny(ctx context.Context, email string) (User, error) {
	v, err := a.q.GetUserByEmailAny(ctx, sql.NullString{String: email, Valid: true})
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetUserByEmailExcludingID(ctx context.Context, arg GetUserByEmailExcludingIDParams) (User, error) {
	v, err := a.q.GetUserByEmailExcludingID(ctx, pkg.GetUserByEmailExcludingIDParams{
		Email: sql.NullString{String: arg.Email, Valid: true},
		ID:    arg.ID,
	})
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetUserByID(ctx context.Context, id int64) (User, error) {
	v, err := a.q.GetUserByID(ctx, id)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetUserByUsername(ctx context.Context, username string) (User, error) {
	v, err := a.q.GetUserByUsername(ctx, username)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetUserByUsernameExcludingID(ctx context.Context, arg GetUserByUsernameExcludingIDParams) (User, error) {
	v, err := a.q.GetUserByUsernameExcludingID(ctx, pkg.GetUserByUsernameExcludingIDParams{
		Username: arg.Username,
		ID:       arg.ID,
	})
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetUserForSession(ctx context.Context, id int64) (User, error) {
	v, err := a.q.GetUserForSession(ctx, id)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) GetWebhookByIDAndOwner(ctx context.Context, arg GetWebhookByIDAndOwnerParams) (Webhook, error) {
	v, err := a.q.GetWebhookByIDAndOwner(ctx, pkg.GetWebhookByIDAndOwnerParams{
		ID:      arg.ID,
		OwnerID: arg.OwnerID,
	})
	if err != nil {
		return Webhook{}, err
	}
	return convertMySQLWebhook(v), nil
}

func (a *mysqlQuerier) GetWebhookByLink(ctx context.Context, link string) (Webhook, error) {
	v, err := a.q.GetWebhookByLink(ctx, link)
	if err != nil {
		return Webhook{}, err
	}
	return convertMySQLWebhook(v), nil
}

func (a *mysqlQuerier) GetWebhookByOwnerAndName(ctx context.Context, arg GetWebhookByOwnerAndNameParams) (Webhook, error) {
	v, err := a.q.GetWebhookByOwnerAndName(ctx, pkg.GetWebhookByOwnerAndNameParams{
		OwnerID: arg.OwnerID,
		Name:    arg.Name,
	})
	if err != nil {
		return Webhook{}, err
	}
	return convertMySQLWebhook(v), nil
}

func (a *mysqlQuerier) ListChannelsByOwner(ctx context.Context, arg ListChannelsByOwnerParams) ([]Channel, error) {
	v, err := a.q.ListChannelsByOwner(ctx, pkg.ListChannelsByOwnerParams{
		OwnerID: arg.OwnerID,
		Keyword: arg.Keyword,
	})
	if err != nil {
		return nil, err
	}
	return convertMySQLChannels(v), nil
}

func (a *mysqlQuerier) ListDeliveriesByMessageID(ctx context.Context, messageID int64) ([]MessageDelivery, error) {
	v, err := a.q.ListDeliveriesByMessageID(ctx, messageID)
	if err != nil {
		return nil, err
	}
	return convertMySQLDeliveries(v), nil
}

func (a *mysqlQuerier) ListMessages(ctx context.Context, arg ListMessagesParams) ([]Message, error) {
	v, err := a.q.ListMessages(ctx, pkg.ListMessagesParams{
		OwnerID:     arg.OwnerID,
		ChannelName: arg.ChannelName,
		Status:      arg.Status,
		Since:       arg.Since,
		UntilMs:     arg.Until,
		Keyword:     arg.Keyword,
		Limit:       int32(arg.Limit),
		Offset:      int32(arg.Offset),
	})
	if err != nil {
		return nil, err
	}
	return convertMySQLMessages(v), nil
}

func (a *mysqlQuerier) ListOAuthBindingsByUser(ctx context.Context, userID int64) ([]OAuthBinding, error) {
	v, err := a.q.ListOAuthBindingsByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	return convertMySQLOAuthBindings(v), nil
}

func (a *mysqlQuerier) ListOptions(ctx context.Context) ([]Option, error) {
	v, err := a.q.ListOptions(ctx)
	if err != nil {
		return nil, err
	}
	return convertMySQLOptions(v), nil
}

func (a *mysqlQuerier) ListUsers(ctx context.Context, arg ListUsersParams) ([]User, error) {
	v, err := a.q.ListUsers(ctx, pkg.ListUsersParams{
		IncludeDeleted: arg.IncludeDeleted,
		Keyword:        arg.Keyword,
		Limit:          int32(arg.Limit),
		Offset:         int32(arg.Offset),
	})
	if err != nil {
		return nil, err
	}
	return convertMySQLUsers(v), nil
}

func (a *mysqlQuerier) ListUsersWithAccessToken(ctx context.Context) ([]ListUsersWithAccessTokenRow, error) {
	v, err := a.q.ListUsersWithAccessToken(ctx)
	if err != nil {
		return nil, err
	}
	return convertMySQLAccessTokenRows(v), nil
}

func (a *mysqlQuerier) ListWebhooksByOwner(ctx context.Context, arg ListWebhooksByOwnerParams) ([]Webhook, error) {
	v, err := a.q.ListWebhooksByOwner(ctx, pkg.ListWebhooksByOwnerParams{
		OwnerID: arg.OwnerID,
		Keyword: arg.Keyword,
	})
	if err != nil {
		return nil, err
	}
	return convertMySQLWebhooks(v), nil
}

func (a *mysqlQuerier) MarkEmailCodeUsed(ctx context.Context, arg MarkEmailCodeUsedParams) (int64, error) {
	return a.q.MarkEmailCodeUsed(ctx, pkg.MarkEmailCodeUsedParams{
		ID:    arg.ID,
		NowMs: arg.NowMs,
	})
}

func (a *mysqlQuerier) RenameUserDefaultChannel(ctx context.Context, arg RenameUserDefaultChannelParams) error {
	return a.q.RenameUserDefaultChannel(ctx, pkg.RenameUserDefaultChannelParams{
		NewName: arg.NewName,
		OwnerID: arg.OwnerID,
		OldName: arg.OldName,
	})
}

func (a *mysqlQuerier) RenameWebhookTargetChannel(ctx context.Context, arg RenameWebhookTargetChannelParams) error {
	return a.q.RenameWebhookTargetChannel(ctx, pkg.RenameWebhookTargetChannelParams{
		NewName: arg.NewName,
		OwnerID: arg.OwnerID,
		OldName: arg.OldName,
	})
}

func (a *mysqlQuerier) ResetDeliveryPending(ctx context.Context, id int64) (int64, error) {
	return a.q.ResetDeliveryPending(ctx, id)
}

func (a *mysqlQuerier) RestoreUser(ctx context.Context, arg RestoreUserParams) error {
	return a.q.RestoreUser(ctx, pkg.RestoreUserParams{
		Username:          arg.Username,
		SessionsRevokedAt: arg.SessionsRevokedAt,
		ID:                arg.ID,
	})
}

func (a *mysqlQuerier) SetChannelAccessToken(ctx context.Context, arg SetChannelAccessTokenParams) error {
	return a.q.SetChannelAccessToken(ctx, pkg.SetChannelAccessTokenParams{
		AccessToken: sql.NullString{String: arg.AccessToken, Valid: true},
		ID:          arg.ID,
	})
}

func (a *mysqlQuerier) SetMessageStatus(ctx context.Context, arg SetMessageStatusParams) error {
	return a.q.SetMessageStatus(ctx, pkg.SetMessageStatusParams{
		Status: arg.Status,
		ID:     arg.ID,
	})
}

func (a *mysqlQuerier) SetUserAccessToken(ctx context.Context, arg SetUserAccessTokenParams) error {
	return a.q.SetUserAccessToken(ctx, pkg.SetUserAccessTokenParams{
		AccessToken: sql.NullString{String: arg.AccessToken, Valid: true},
		ID:          arg.ID,
	})
}

func (a *mysqlQuerier) SetUserDefaultChannel(ctx context.Context, arg SetUserDefaultChannelParams) error {
	return a.q.SetUserDefaultChannel(ctx, pkg.SetUserDefaultChannelParams{
		DefaultChannel: arg.DefaultChannel,
		ID:             arg.ID,
	})
}

func (a *mysqlQuerier) SetUserPassword(ctx context.Context, arg SetUserPasswordParams) error {
	return a.q.SetUserPassword(ctx, pkg.SetUserPasswordParams{
		PasswordHash:       sql.NullString{String: arg.PasswordHash, Valid: true},
		MustChangePassword: arg.MustChangePassword,
		SessionsRevokedAt:  arg.SessionsRevokedAt,
		ID:                 arg.ID,
	})
}

func (a *mysqlQuerier) SoftDeleteUser(ctx context.Context, arg SoftDeleteUserParams) error {
	return a.q.SoftDeleteUser(ctx, pkg.SoftDeleteUserParams{
		Username:    arg.Username,
		DisplayName: arg.DisplayName,
		DeletedAt:   arg.DeletedAt,
		ID:          arg.ID,
	})
}

func (a *mysqlQuerier) UpdateChannel(ctx context.Context, arg UpdateChannelParams) (Channel, error) {
	if err := a.q.UpdateChannel(ctx, pkg.UpdateChannelParams{
		SetName:        boolFlag(arg.SetName),
		Name:           arg.Name,
		SetDescription: boolNullFlag(arg.SetDescription),
		Description:    arg.Description,
		SetEnabled:     arg.SetEnabled,
		Enabled:        arg.Enabled,
		SetConfig:      boolFlag(arg.SetConfig),
		Config:         arg.Config,
		SetAccessToken: boolNullFlag(arg.SetAccessToken),
		AccessToken:    arg.AccessToken,
		ID:             arg.ID,
	}); err != nil {
		return Channel{}, err
	}
	v, err := a.q.GetChannelByID(ctx, arg.ID)
	if err != nil {
		return Channel{}, err
	}
	return convertMySQLChannel(v), nil
}

func (a *mysqlQuerier) UpdateChannelEmailSync(ctx context.Context, arg UpdateChannelEmailSyncParams) error {
	return a.q.UpdateChannelEmailSync(ctx, pkg.UpdateChannelEmailSyncParams{
		Config:  arg.Config,
		Enabled: arg.Enabled,
		ID:      arg.ID,
	})
}

func (a *mysqlQuerier) UpdateMeProfile(ctx context.Context, arg UpdateMeProfileParams) (User, error) {
	if err := a.q.UpdateMeProfile(ctx, pkg.UpdateMeProfileParams{
		SetUsername:           boolFlag(arg.SetUsername),
		Username:              arg.Username,
		SetDisplayName:        boolFlag(arg.SetDisplayName),
		DisplayName:           arg.DisplayName,
		SetDefaultChannel:     boolNullFlag(arg.SetDefaultChannel),
		DefaultChannel:        arg.DefaultChannel,
		SetEmail:              boolNullFlag(arg.SetEmail),
		Email:                 arg.Email,
		SetPasswordHash:       boolNullFlag(arg.SetPasswordHash),
		PasswordHash:          sql.NullString{String: arg.PasswordHash, Valid: true},
		SetMustChangePassword: arg.SetMustChangePassword,
		MustChangePassword:    arg.MustChangePassword,
		ID:                    arg.ID,
	}); err != nil {
		return User{}, err
	}
	v, err := a.q.GetUserByID(ctx, arg.ID)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) UpdateMessage(ctx context.Context, arg UpdateMessageParams) (Message, error) {
	if err := a.q.UpdateMessage(ctx, pkg.UpdateMessageParams{
		SetTitle:       boolNullFlag(arg.SetTitle),
		Title:          arg.Title,
		SetDescription: boolNullFlag(arg.SetDescription),
		Description:    arg.Description,
		SetContent:     boolNullFlag(arg.SetContent),
		Content:        arg.Content,
		SetUrl:         boolNullFlag(arg.SetUrl),
		Url:            arg.Url,
		SetRenderMode:  boolFlag(arg.SetRenderMode),
		RenderMode:     arg.RenderMode,
		ID:             arg.ID,
	}); err != nil {
		return Message{}, err
	}
	v, err := a.q.GetMessageByID(ctx, arg.ID)
	if err != nil {
		return Message{}, err
	}
	return convertMySQLMessage(v), nil
}

func (a *mysqlQuerier) UpdateUserAdmin(ctx context.Context, arg UpdateUserAdminParams) (User, error) {
	if err := a.q.UpdateUserAdmin(ctx, pkg.UpdateUserAdminParams{
		SetUsername:           boolFlag(arg.SetUsername),
		Username:              arg.Username,
		SetDisplayName:        boolFlag(arg.SetDisplayName),
		DisplayName:           arg.DisplayName,
		SetPasswordHash:       boolNullFlag(arg.SetPasswordHash),
		PasswordHash:          sql.NullString{String: arg.PasswordHash, Valid: true},
		SetMustChangePassword: arg.SetMustChangePassword,
		MustChangePassword:    arg.MustChangePassword,
		SetSessionsRevokedAt:  boolNullInt64(arg.SetSessionsRevokedAt),
		SessionsRevokedAt:     arg.SessionsRevokedAt,
		ID:                    arg.ID,
	}); err != nil {
		return User{}, err
	}
	v, err := a.q.GetUserByID(ctx, arg.ID)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) UpdateUserManage(ctx context.Context, arg UpdateUserManageParams) (User, error) {
	if err := a.q.UpdateUserManage(ctx, pkg.UpdateUserManageParams{
		SetStatus:                 boolFlag(arg.SetStatus),
		Status:                    arg.Status,
		SetRole:                   boolFlag(arg.SetRole),
		Role:                      arg.Role,
		SetAllowSendEmailToOthers: arg.SetAllowSendEmailToOthers,
		AllowSendEmailToOthers:    arg.AllowSendEmailToOthers,
		SetAllowSaveMessage:       arg.SetAllowSaveMessage,
		AllowSaveMessage:          arg.AllowSaveMessage,
		ID:                        arg.ID,
	}); err != nil {
		return User{}, err
	}
	v, err := a.q.GetUserByID(ctx, arg.ID)
	if err != nil {
		return User{}, err
	}
	return convertMySQLUser(v), nil
}

func (a *mysqlQuerier) UpdateWebhook(ctx context.Context, arg UpdateWebhookParams) (Webhook, error) {
	if err := a.q.UpdateWebhook(ctx, pkg.UpdateWebhookParams{
		SetName:          boolFlag(arg.SetName),
		Name:             arg.Name,
		SetTargetChannel: boolFlag(arg.SetTargetChannel),
		TargetChannel:    arg.TargetChannel,
		SetEnabled:       arg.SetEnabled,
		Enabled:          arg.Enabled,
		SetExtractRule:   boolFlag(arg.SetExtractRule),
		ExtractRule:      arg.ExtractRule,
		SetConstructRule: boolFlag(arg.SetConstructRule),
		ConstructRule:    arg.ConstructRule,
		ID:               arg.ID,
	}); err != nil {
		return Webhook{}, err
	}
	v, err := a.q.GetWebhookByID(ctx, arg.ID)
	if err != nil {
		return Webhook{}, err
	}
	return convertMySQLWebhook(v), nil
}

func (a *mysqlQuerier) UpsertOption(ctx context.Context, arg UpsertOptionParams) error {
	return a.q.UpsertOption(ctx, pkg.UpsertOptionParams{
		OptionKey:   arg.Key,
		OptionValue: arg.Value,
	})
}

// ListChannelsByIDsAndOwner is not emitted by sqlc for MySQL because
// sqlc.slice is not expandable there. Build a parameterized IN list instead.
func (a *mysqlQuerier) ListChannelsByIDsAndOwner(ctx context.Context, arg ListChannelsByIDsAndOwnerParams) ([]Channel, error) {
	if len(arg.Ids) == 0 {
		return []Channel{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(arg.Ids)), ",")
	query := "SELECT id, ownerid, name, type, description, enabled, config, accesstoken, createdat FROM `Channel` WHERE `ownerId` = ? AND `id` IN (" + placeholders + ") ORDER BY `id` ASC"
	args := make([]interface{}, 0, len(arg.Ids)+1)
	args = append(args, arg.OwnerID)
	for _, id := range arg.Ids {
		args = append(args, id)
	}
	rows, err := a.executor.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]Channel, 0)
	for rows.Next() {
		var v pkg.Channel
		if err := rows.Scan(&v.ID, &v.Ownerid, &v.Name, &v.Type, &v.Description, &v.Enabled, &v.Config, &v.Accesstoken, &v.Createdat); err != nil {
			return nil, err
		}
		items = append(items, convertMySQLChannel(v))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
