package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	pkg "github.com/leunghope/nectarpush/apps/api-go/internal/db/postgres"
)

type postgresQuerier struct {
	q        *pkg.Queries
	executor SQLExecutor
}

var _ Querier = (*postgresQuerier)(nil)

func newPostgresQuerier(executor SQLExecutor) Querier {
	return &postgresQuerier{q: pkg.New(executor), executor: executor}
}

func (a *postgresQuerier) ChannelReferences(ctx context.Context, arg ChannelReferencesParams) (int64, error) {
	v, err := a.q.ChannelReferences(ctx, pkg.ChannelReferencesParams{
		OwnerID:     arg.OwnerID,
		DefaultName: arg.DefaultName,
		TargetName:  arg.TargetName,
	})
	return int64(v), err
}

func (a *postgresQuerier) CountMessages(ctx context.Context, arg CountMessagesParams) (int64, error) {
	return a.q.CountMessages(ctx, pkg.CountMessagesParams{
		OwnerID:     arg.OwnerID,
		ChannelName: arg.ChannelName,
		Status:      arg.Status,
		Since:       arg.Since,
		Until:       arg.Until,
		Keyword:     arg.Keyword,
	})
}

func (a *postgresQuerier) CountUnfinishedMessages(ctx context.Context) (int64, error) {
	return a.q.CountUnfinishedMessages(ctx)
}

func (a *postgresQuerier) CountUsers(ctx context.Context, arg CountUsersParams) (int64, error) {
	return a.q.CountUsers(ctx, pkg.CountUsersParams{
		IncludeDeleted: arg.IncludeDeleted,
		Keyword:        arg.Keyword,
	})
}

func (a *postgresQuerier) CreateChannel(ctx context.Context, arg CreateChannelParams) (Channel, error) {
	v, err := a.q.CreateChannel(ctx, pkg.CreateChannelParams{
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
	return convertPGChannel(v), nil
}

func (a *postgresQuerier) CreateDelivery(ctx context.Context, arg CreateDeliveryParams) (MessageDelivery, error) {
	v, err := a.q.CreateDelivery(ctx, pkg.CreateDeliveryParams{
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
	return convertPGDelivery(v), nil
}

func (a *postgresQuerier) CreateEmailCode(ctx context.Context, arg CreateEmailCodeParams) (EmailCode, error) {
	v, err := a.q.CreateEmailCode(ctx, pkg.CreateEmailCodeParams{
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
	return convertPGEmailCode(v), nil
}

func (a *postgresQuerier) CreateMessage(ctx context.Context, arg CreateMessageParams) (Message, error) {
	v, err := a.q.CreateMessage(ctx, pkg.CreateMessageParams{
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
	return convertPGMessage(v), nil
}

func (a *postgresQuerier) CreateOAuthBinding(ctx context.Context, arg CreateOAuthBindingParams) (OAuthBinding, error) {
	v, err := a.q.CreateOAuthBinding(ctx, pkg.CreateOAuthBindingParams{
		UserID:    arg.UserID,
		Provider:  arg.Provider,
		OauthID:   arg.OauthID,
		CreatedAt: arg.CreatedAt,
	})
	if err != nil {
		return OAuthBinding{}, err
	}
	return convertPGOAuthBinding(v), nil
}

func (a *postgresQuerier) CreateUser(ctx context.Context, arg CreateUserParams) (User, error) {
	v, err := a.q.CreateUser(ctx, pkg.CreateUserParams{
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
	return convertPGUser(v), nil
}

func (a *postgresQuerier) CreateWebhook(ctx context.Context, arg CreateWebhookParams) (Webhook, error) {
	v, err := a.q.CreateWebhook(ctx, pkg.CreateWebhookParams{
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
	return convertPGWebhook(v), nil
}

func (a *postgresQuerier) DeleteAllMessages(ctx context.Context) (int64, error) {
	return a.q.DeleteAllMessages(ctx)
}

func (a *postgresQuerier) DeleteChannel(ctx context.Context, id int64) error {
	return a.q.DeleteChannel(ctx, id)
}

func (a *postgresQuerier) DeleteChannelsByOwner(ctx context.Context, ownerID int64) error {
	return a.q.DeleteChannelsByOwner(ctx, ownerID)
}

func (a *postgresQuerier) DeleteMessage(ctx context.Context, id int64) error {
	return a.q.DeleteMessage(ctx, id)
}

func (a *postgresQuerier) DeleteMessagesByOwner(ctx context.Context, ownerID int64) (int64, error) {
	return a.q.DeleteMessagesByOwner(ctx, ownerID)
}

func (a *postgresQuerier) DeleteOAuthBinding(ctx context.Context, id int64) error {
	return a.q.DeleteOAuthBinding(ctx, id)
}

func (a *postgresQuerier) DeleteOAuthBindingsByUser(ctx context.Context, userID int64) error {
	return a.q.DeleteOAuthBindingsByUser(ctx, userID)
}

func (a *postgresQuerier) DeleteWebhook(ctx context.Context, id int64) error {
	return a.q.DeleteWebhook(ctx, id)
}

func (a *postgresQuerier) DeleteWebhooksByOwner(ctx context.Context, ownerID int64) error {
	return a.q.DeleteWebhooksByOwner(ctx, ownerID)
}

func (a *postgresQuerier) DetachMessageDeliveriesFromChannel(ctx context.Context, channelID sql.NullInt64) error {
	return a.q.DetachMessageDeliveriesFromChannel(ctx, channelID)
}

func (a *postgresQuerier) DetachMessagesFromChannel(ctx context.Context, channelID sql.NullInt64) error {
	return a.q.DetachMessagesFromChannel(ctx, channelID)
}

func (a *postgresQuerier) FinishDelivery(ctx context.Context, arg FinishDeliveryParams) (MessageDelivery, error) {
	v, err := a.q.FinishDelivery(ctx, pkg.FinishDeliveryParams{
		Status:    arg.Status,
		LatencyMs: arg.LatencyMs,
		Error:     arg.Error,
		ID:        arg.ID,
	})
	if err != nil {
		return MessageDelivery{}, err
	}
	return convertPGDelivery(v), nil
}

func (a *postgresQuerier) GetActiveUserByID(ctx context.Context, id int64) (User, error) {
	v, err := a.q.GetActiveUserByID(ctx, id)
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetActiveUserByUsername(ctx context.Context, username string) (User, error) {
	v, err := a.q.GetActiveUserByUsername(ctx, username)
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetChannelByIDAndOwner(ctx context.Context, arg GetChannelByIDAndOwnerParams) (Channel, error) {
	v, err := a.q.GetChannelByIDAndOwner(ctx, pkg.GetChannelByIDAndOwnerParams{
		ID:      arg.ID,
		OwnerID: arg.OwnerID,
	})
	if err != nil {
		return Channel{}, err
	}
	return convertPGChannel(v), nil
}

func (a *postgresQuerier) GetChannelByOwnerAndName(ctx context.Context, arg GetChannelByOwnerAndNameParams) (Channel, error) {
	v, err := a.q.GetChannelByOwnerAndName(ctx, pkg.GetChannelByOwnerAndNameParams{
		OwnerID: arg.OwnerID,
		Name:    arg.Name,
	})
	if err != nil {
		return Channel{}, err
	}
	return convertPGChannel(v), nil
}

func (a *postgresQuerier) GetChannelByOwnerAndType(ctx context.Context, arg GetChannelByOwnerAndTypeParams) (Channel, error) {
	v, err := a.q.GetChannelByOwnerAndType(ctx, pkg.GetChannelByOwnerAndTypeParams{
		OwnerID: arg.OwnerID,
		Type:    arg.Type,
	})
	if err != nil {
		return Channel{}, err
	}
	return convertPGChannel(v), nil
}

func (a *postgresQuerier) GetDeletedUserByID(ctx context.Context, id int64) (User, error) {
	v, err := a.q.GetDeletedUserByID(ctx, id)
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetLatestEmailCode(ctx context.Context, arg GetLatestEmailCodeParams) (EmailCode, error) {
	v, err := a.q.GetLatestEmailCode(ctx, pkg.GetLatestEmailCodeParams{
		Email:   arg.Email,
		Purpose: arg.Purpose,
	})
	if err != nil {
		return EmailCode{}, err
	}
	return convertPGEmailCode(v), nil
}

func (a *postgresQuerier) GetLatestEmailCodeByToken(ctx context.Context, arg GetLatestEmailCodeByTokenParams) (EmailCode, error) {
	v, err := a.q.GetLatestEmailCodeByToken(ctx, pkg.GetLatestEmailCodeByTokenParams{
		Email:   arg.Email,
		Purpose: arg.Purpose,
		Token:   arg.Token,
	})
	if err != nil {
		return EmailCode{}, err
	}
	return convertPGEmailCode(v), nil
}

func (a *postgresQuerier) GetMessageByIDAndOwner(ctx context.Context, arg GetMessageByIDAndOwnerParams) (Message, error) {
	v, err := a.q.GetMessageByIDAndOwner(ctx, pkg.GetMessageByIDAndOwnerParams{
		ID:      arg.ID,
		OwnerID: arg.OwnerID,
	})
	if err != nil {
		return Message{}, err
	}
	return convertPGMessage(v), nil
}

func (a *postgresQuerier) GetMessageByUUID(ctx context.Context, uuid string) (Message, error) {
	v, err := a.q.GetMessageByUUID(ctx, uuid)
	if err != nil {
		return Message{}, err
	}
	return convertPGMessage(v), nil
}

func (a *postgresQuerier) GetOAuthBindingByProviderAndOauthID(ctx context.Context, arg GetOAuthBindingByProviderAndOauthIDParams) (OAuthBinding, error) {
	v, err := a.q.GetOAuthBindingByProviderAndOauthID(ctx, pkg.GetOAuthBindingByProviderAndOauthIDParams{
		Provider: arg.Provider,
		OauthID:  arg.OauthID,
	})
	if err != nil {
		return OAuthBinding{}, err
	}
	return convertPGOAuthBinding(v), nil
}

func (a *postgresQuerier) GetOAuthBindingByUserAndProvider(ctx context.Context, arg GetOAuthBindingByUserAndProviderParams) (OAuthBinding, error) {
	v, err := a.q.GetOAuthBindingByUserAndProvider(ctx, pkg.GetOAuthBindingByUserAndProviderParams{
		UserID:   arg.UserID,
		Provider: arg.Provider,
	})
	if err != nil {
		return OAuthBinding{}, err
	}
	return convertPGOAuthBinding(v), nil
}

func (a *postgresQuerier) GetRootUser(ctx context.Context) (User, error) {
	v, err := a.q.GetRootUser(ctx)
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetUserByEmail(ctx context.Context, email string) (User, error) {
	v, err := a.q.GetUserByEmail(ctx, email)
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetUserByEmailAny(ctx context.Context, email string) (User, error) {
	v, err := a.q.GetUserByEmailAny(ctx, email)
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetUserByEmailExcludingID(ctx context.Context, arg GetUserByEmailExcludingIDParams) (User, error) {
	v, err := a.q.GetUserByEmailExcludingID(ctx, pkg.GetUserByEmailExcludingIDParams{
		Email: arg.Email,
		ID:    arg.ID,
	})
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetUserByID(ctx context.Context, id int64) (User, error) {
	v, err := a.q.GetUserByID(ctx, id)
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetUserByUsername(ctx context.Context, username string) (User, error) {
	v, err := a.q.GetUserByUsername(ctx, username)
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetUserByUsernameExcludingID(ctx context.Context, arg GetUserByUsernameExcludingIDParams) (User, error) {
	v, err := a.q.GetUserByUsernameExcludingID(ctx, pkg.GetUserByUsernameExcludingIDParams{
		Username: arg.Username,
		ID:       arg.ID,
	})
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetUserForSession(ctx context.Context, id int64) (User, error) {
	v, err := a.q.GetUserForSession(ctx, id)
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) GetWebhookByIDAndOwner(ctx context.Context, arg GetWebhookByIDAndOwnerParams) (Webhook, error) {
	v, err := a.q.GetWebhookByIDAndOwner(ctx, pkg.GetWebhookByIDAndOwnerParams{
		ID:      arg.ID,
		OwnerID: arg.OwnerID,
	})
	if err != nil {
		return Webhook{}, err
	}
	return convertPGWebhook(v), nil
}

func (a *postgresQuerier) GetWebhookByLink(ctx context.Context, link string) (Webhook, error) {
	v, err := a.q.GetWebhookByLink(ctx, link)
	if err != nil {
		return Webhook{}, err
	}
	return convertPGWebhook(v), nil
}

func (a *postgresQuerier) GetWebhookByOwnerAndName(ctx context.Context, arg GetWebhookByOwnerAndNameParams) (Webhook, error) {
	v, err := a.q.GetWebhookByOwnerAndName(ctx, pkg.GetWebhookByOwnerAndNameParams{
		OwnerID: arg.OwnerID,
		Name:    arg.Name,
	})
	if err != nil {
		return Webhook{}, err
	}
	return convertPGWebhook(v), nil
}

// ListChannelsByIDsAndOwner is hand-built because sqlc emits the slice as a
// single $2 placeholder for PostgreSQL, while database/sql cannot encode a
// []int64 into one bigint parameter. Build a parameterized IN list instead.
func (a *postgresQuerier) ListChannelsByIDsAndOwner(ctx context.Context, arg ListChannelsByIDsAndOwnerParams) ([]Channel, error) {
	if len(arg.Ids) == 0 {
		return []Channel{}, nil
	}
	placeholders := make([]string, len(arg.Ids))
	args := make([]interface{}, 0, len(arg.Ids)+1)
	args = append(args, arg.OwnerID)
	for i, id := range arg.Ids {
		placeholders[i] = fmt.Sprintf("$%d", i+2)
		args = append(args, id)
	}
	query := `SELECT id, "ownerId", name, type, description, enabled, config, "accessToken", "createdAt" FROM "Channel" WHERE "ownerId" = $1 AND "id" IN (` + strings.Join(placeholders, ", ") + `) ORDER BY "id" ASC`
	rows, err := a.executor.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]Channel, 0)
	for rows.Next() {
		var v pkg.Channel
		if err := rows.Scan(&v.ID, &v.OwnerId, &v.Name, &v.Type, &v.Description, &v.Enabled, &v.Config, &v.AccessToken, &v.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, convertPGChannel(v))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (a *postgresQuerier) ListChannelsByOwner(ctx context.Context, arg ListChannelsByOwnerParams) ([]Channel, error) {
	v, err := a.q.ListChannelsByOwner(ctx, pkg.ListChannelsByOwnerParams{
		OwnerID: arg.OwnerID,
		Keyword: arg.Keyword,
	})
	if err != nil {
		return nil, err
	}
	return convertPGChannels(v), nil
}

func (a *postgresQuerier) ListDeliveriesByMessageID(ctx context.Context, messageID int64) ([]MessageDelivery, error) {
	v, err := a.q.ListDeliveriesByMessageID(ctx, messageID)
	if err != nil {
		return nil, err
	}
	return convertPGDeliveries(v), nil
}

func (a *postgresQuerier) ListMessages(ctx context.Context, arg ListMessagesParams) ([]Message, error) {
	v, err := a.q.ListMessages(ctx, pkg.ListMessagesParams{
		OwnerID:     arg.OwnerID,
		ChannelName: arg.ChannelName,
		Status:      arg.Status,
		Since:       arg.Since,
		Until:       arg.Until,
		Keyword:     arg.Keyword,
		PageOffset:  arg.Offset,
		PageLimit:   arg.Limit,
	})
	if err != nil {
		return nil, err
	}
	return convertPGMessages(v), nil
}

func (a *postgresQuerier) ListOAuthBindingsByUser(ctx context.Context, userID int64) ([]OAuthBinding, error) {
	v, err := a.q.ListOAuthBindingsByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	return convertPGOAuthBindings(v), nil
}

func (a *postgresQuerier) ListOptions(ctx context.Context) ([]Option, error) {
	v, err := a.q.ListOptions(ctx)
	if err != nil {
		return nil, err
	}
	return convertPGOptions(v), nil
}

func (a *postgresQuerier) ListUsers(ctx context.Context, arg ListUsersParams) ([]User, error) {
	v, err := a.q.ListUsers(ctx, pkg.ListUsersParams{
		IncludeDeleted: arg.IncludeDeleted,
		Keyword:        arg.Keyword,
		PageOffset:     arg.Offset,
		PageLimit:      arg.Limit,
	})
	if err != nil {
		return nil, err
	}
	return convertPGUsers(v), nil
}

func (a *postgresQuerier) ListUsersWithAccessToken(ctx context.Context) ([]ListUsersWithAccessTokenRow, error) {
	v, err := a.q.ListUsersWithAccessToken(ctx)
	if err != nil {
		return nil, err
	}
	return convertPGAccessTokenRows(v), nil
}

func (a *postgresQuerier) ListWebhooksByOwner(ctx context.Context, arg ListWebhooksByOwnerParams) ([]Webhook, error) {
	v, err := a.q.ListWebhooksByOwner(ctx, pkg.ListWebhooksByOwnerParams{
		OwnerID: arg.OwnerID,
		Keyword: arg.Keyword,
	})
	if err != nil {
		return nil, err
	}
	return convertPGWebhooks(v), nil
}

func (a *postgresQuerier) MarkEmailCodeUsed(ctx context.Context, arg MarkEmailCodeUsedParams) (int64, error) {
	return a.q.MarkEmailCodeUsed(ctx, pkg.MarkEmailCodeUsedParams{
		ID:    arg.ID,
		NowMs: arg.NowMs,
	})
}

func (a *postgresQuerier) RenameUserDefaultChannel(ctx context.Context, arg RenameUserDefaultChannelParams) error {
	return a.q.RenameUserDefaultChannel(ctx, pkg.RenameUserDefaultChannelParams{
		NewName: arg.NewName,
		OwnerID: arg.OwnerID,
		OldName: arg.OldName,
	})
}

func (a *postgresQuerier) RenameWebhookTargetChannel(ctx context.Context, arg RenameWebhookTargetChannelParams) error {
	return a.q.RenameWebhookTargetChannel(ctx, pkg.RenameWebhookTargetChannelParams{
		NewName: arg.NewName,
		OwnerID: arg.OwnerID,
		OldName: arg.OldName,
	})
}

func (a *postgresQuerier) ResetDeliveryPending(ctx context.Context, id int64) (int64, error) {
	return a.q.ResetDeliveryPending(ctx, id)
}

func (a *postgresQuerier) RestoreUser(ctx context.Context, arg RestoreUserParams) error {
	return a.q.RestoreUser(ctx, pkg.RestoreUserParams{
		Username:          arg.Username,
		SessionsRevokedAt: arg.SessionsRevokedAt,
		ID:                arg.ID,
	})
}

func (a *postgresQuerier) SetChannelAccessToken(ctx context.Context, arg SetChannelAccessTokenParams) error {
	return a.q.SetChannelAccessToken(ctx, pkg.SetChannelAccessTokenParams{
		AccessToken: arg.AccessToken,
		ID:          arg.ID,
	})
}

func (a *postgresQuerier) SetMessageStatus(ctx context.Context, arg SetMessageStatusParams) error {
	return a.q.SetMessageStatus(ctx, pkg.SetMessageStatusParams{
		Status: arg.Status,
		ID:     arg.ID,
	})
}

func (a *postgresQuerier) SetUserAccessToken(ctx context.Context, arg SetUserAccessTokenParams) error {
	return a.q.SetUserAccessToken(ctx, pkg.SetUserAccessTokenParams{
		AccessToken: arg.AccessToken,
		ID:          arg.ID,
	})
}

func (a *postgresQuerier) SetUserDefaultChannel(ctx context.Context, arg SetUserDefaultChannelParams) error {
	return a.q.SetUserDefaultChannel(ctx, pkg.SetUserDefaultChannelParams{
		DefaultChannel: arg.DefaultChannel,
		ID:             arg.ID,
	})
}

func (a *postgresQuerier) SetUserPassword(ctx context.Context, arg SetUserPasswordParams) error {
	return a.q.SetUserPassword(ctx, pkg.SetUserPasswordParams{
		PasswordHash:       arg.PasswordHash,
		MustChangePassword: arg.MustChangePassword,
		SessionsRevokedAt:  arg.SessionsRevokedAt,
		ID:                 arg.ID,
	})
}

func (a *postgresQuerier) SoftDeleteUser(ctx context.Context, arg SoftDeleteUserParams) error {
	return a.q.SoftDeleteUser(ctx, pkg.SoftDeleteUserParams{
		Username:    arg.Username,
		DisplayName: arg.DisplayName,
		DeletedAt:   arg.DeletedAt,
		ID:          arg.ID,
	})
}

func (a *postgresQuerier) UpdateChannel(ctx context.Context, arg UpdateChannelParams) (Channel, error) {
	v, err := a.q.UpdateChannel(ctx, pkg.UpdateChannelParams{
		SetName:        arg.SetName,
		Name:           arg.Name,
		SetDescription: arg.SetDescription,
		Description:    arg.Description,
		SetEnabled:     arg.SetEnabled,
		Enabled:        arg.Enabled,
		SetConfig:      arg.SetConfig,
		Config:         arg.Config,
		SetAccessToken: arg.SetAccessToken,
		AccessToken:    arg.AccessToken,
		ID:             arg.ID,
	})
	if err != nil {
		return Channel{}, err
	}
	return convertPGChannel(v), nil
}

func (a *postgresQuerier) UpdateChannelEmailSync(ctx context.Context, arg UpdateChannelEmailSyncParams) error {
	return a.q.UpdateChannelEmailSync(ctx, pkg.UpdateChannelEmailSyncParams{
		Config:  arg.Config,
		Enabled: arg.Enabled,
		ID:      arg.ID,
	})
}

func (a *postgresQuerier) UpdateMeProfile(ctx context.Context, arg UpdateMeProfileParams) (User, error) {
	v, err := a.q.UpdateMeProfile(ctx, pkg.UpdateMeProfileParams{
		SetUsername:           arg.SetUsername,
		Username:              arg.Username,
		SetDisplayName:        arg.SetDisplayName,
		DisplayName:           arg.DisplayName,
		SetDefaultChannel:     arg.SetDefaultChannel,
		DefaultChannel:        arg.DefaultChannel,
		SetEmail:              arg.SetEmail,
		Email:                 arg.Email,
		SetPasswordHash:       arg.SetPasswordHash,
		PasswordHash:          arg.PasswordHash,
		SetMustChangePassword: arg.SetMustChangePassword,
		MustChangePassword:    arg.MustChangePassword,
		ID:                    arg.ID,
	})
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) UpdateMessage(ctx context.Context, arg UpdateMessageParams) (Message, error) {
	v, err := a.q.UpdateMessage(ctx, pkg.UpdateMessageParams{
		SetTitle:       arg.SetTitle,
		Title:          arg.Title,
		SetDescription: arg.SetDescription,
		Description:    arg.Description,
		SetContent:     arg.SetContent,
		Content:        arg.Content,
		SetUrl:         arg.SetUrl,
		Url:            arg.Url,
		SetRenderMode:  arg.SetRenderMode,
		RenderMode:     arg.RenderMode,
		ID:             arg.ID,
	})
	if err != nil {
		return Message{}, err
	}
	return convertPGMessage(v), nil
}

func (a *postgresQuerier) UpdateUserAdmin(ctx context.Context, arg UpdateUserAdminParams) (User, error) {
	v, err := a.q.UpdateUserAdmin(ctx, pkg.UpdateUserAdminParams{
		SetUsername:           arg.SetUsername,
		Username:              arg.Username,
		SetDisplayName:        arg.SetDisplayName,
		DisplayName:           arg.DisplayName,
		SetPasswordHash:       arg.SetPasswordHash,
		PasswordHash:          arg.PasswordHash,
		SetMustChangePassword: arg.SetMustChangePassword,
		MustChangePassword:    arg.MustChangePassword,
		SetSessionsRevokedAt:  arg.SetSessionsRevokedAt,
		SessionsRevokedAt:     arg.SessionsRevokedAt,
		ID:                    arg.ID,
	})
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) UpdateUserManage(ctx context.Context, arg UpdateUserManageParams) (User, error) {
	v, err := a.q.UpdateUserManage(ctx, pkg.UpdateUserManageParams{
		SetStatus:                 arg.SetStatus,
		Status:                    arg.Status,
		SetRole:                   arg.SetRole,
		Role:                      arg.Role,
		SetAllowSendEmailToOthers: arg.SetAllowSendEmailToOthers,
		AllowSendEmailToOthers:    arg.AllowSendEmailToOthers,
		SetAllowSaveMessage:       arg.SetAllowSaveMessage,
		AllowSaveMessage:          arg.AllowSaveMessage,
		ID:                        arg.ID,
	})
	if err != nil {
		return User{}, err
	}
	return convertPGUser(v), nil
}

func (a *postgresQuerier) UpdateWebhook(ctx context.Context, arg UpdateWebhookParams) (Webhook, error) {
	v, err := a.q.UpdateWebhook(ctx, pkg.UpdateWebhookParams{
		SetName:          arg.SetName,
		Name:             arg.Name,
		SetTargetChannel: arg.SetTargetChannel,
		TargetChannel:    arg.TargetChannel,
		SetEnabled:       arg.SetEnabled,
		Enabled:          arg.Enabled,
		SetExtractRule:   arg.SetExtractRule,
		ExtractRule:      arg.ExtractRule,
		SetConstructRule: arg.SetConstructRule,
		ConstructRule:    arg.ConstructRule,
		ID:               arg.ID,
	})
	if err != nil {
		return Webhook{}, err
	}
	return convertPGWebhook(v), nil
}

func (a *postgresQuerier) UpsertOption(ctx context.Context, arg UpsertOptionParams) error {
	return a.q.UpsertOption(ctx, pkg.UpsertOptionParams{
		Key:   arg.Key,
		Value: arg.Value,
	})
}
