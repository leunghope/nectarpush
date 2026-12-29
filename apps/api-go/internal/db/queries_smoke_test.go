package db_test

// Smoke coverage for every sqlc-generated query in package db.
//
// Each run migrates a private database and inserts the initial rows with SQL,
// independently of the generated queries under test. The transaction checks
// cover visibility, commit and rollback across User and OAuthBinding.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

func TestQueriesSmoke(t *testing.T) {
	ctx := context.Background()
	sqlDB, q := newSeedEmptyDB(t)
	for _, pragma := range []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
	} {
		_, err := sqlDB.ExecContext(ctx, pragma)
		check(t, pragma, err)
	}
	check(t, "Ping", sqlDB.PingContext(ctx))

	bindingID, channelID := seedQuerySmoke(t, sqlDB)
	now := time.Now().UnixMilli()

	// ---------------------------------------------------------------- users
	root, err := q.GetRootUser(ctx)
	check(t, "GetRootUser", err)
	eq(t, "root.Username", root.Username, "root")

	users, err := q.ListUsers(ctx, db.ListUsersParams{
		IncludeDeleted: true, Keyword: "", Offset: 0, Limit: 100,
	})
	check(t, "ListUsers", err)
	eq(t, "baseline user count", len(users), 2)

	activeOnly, err := q.ListUsers(ctx, db.ListUsersParams{
		IncludeDeleted: false, Keyword: "", Offset: 0, Limit: 100,
	})
	check(t, "ListUsers active only", err)
	eq(t, "baseline active users", len(activeOnly), 2)

	n, err := q.CountUsers(ctx, db.CountUsersParams{IncludeDeleted: true, Keyword: ""})
	check(t, "CountUsers", err)
	eq(t, "baseline CountUsers", n, int64(2))
	n, err = q.CountUsers(ctx, db.CountUsersParams{IncludeDeleted: false, Keyword: "root"})
	check(t, "CountUsers keyword", err)
	eq(t, "CountUsers keyword root", n, int64(1))

	a, err := q.CreateUser(ctx, db.CreateUserParams{
		Username:               "smoke_a",
		DisplayName:            "Smoke A",
		PasswordHash:           sql.NullString{String: "hash-a", Valid: true},
		Role:                   "user",
		Email:                  sql.NullString{String: "smoke_a@example.com", Valid: true},
		MustChangePassword:     false,
		AllowSendEmailToOthers: false,
		AllowSaveMessage:       true,
		CreatedAt:              now,
	})
	check(t, "CreateUser A", err)
	if a.ID == 0 {
		t.Fatalf("CreateUser A returned zero id")
	}

	got, err := q.GetUserByID(ctx, a.ID)
	check(t, "GetUserByID", err)
	eq(t, "GetUserByID username", got.Username, "smoke_a")

	got, err = q.GetActiveUserByID(ctx, a.ID)
	check(t, "GetActiveUserByID", err)
	eq(t, "GetActiveUserByID username", got.Username, "smoke_a")

	got, err = q.GetUserByUsername(ctx, "smoke_a")
	check(t, "GetUserByUsername", err)
	eq(t, "GetUserByUsername id", got.ID, a.ID)

	got, err = q.GetActiveUserByUsername(ctx, "smoke_a")
	check(t, "GetActiveUserByUsername", err)
	eq(t, "GetActiveUserByUsername id", got.ID, a.ID)

	got, err = q.GetUserForSession(ctx, a.ID)
	check(t, "GetUserForSession", err)
	eq(t, "GetUserForSession id", got.ID, a.ID)

	got, err = q.GetUserByEmail(ctx, "smoke_a@example.com")
	check(t, "GetUserByEmail", err)
	eq(t, "GetUserByEmail id", got.ID, a.ID)

	got, err = q.GetUserByEmailAny(ctx, "smoke_a@example.com")
	check(t, "GetUserByEmailAny", err)
	eq(t, "GetUserByEmailAny id", got.ID, a.ID)

	got, err = q.GetUserByEmailExcludingID(ctx, db.GetUserByEmailExcludingIDParams{
		Email: "smoke_a@example.com", ID: -1,
	})
	check(t, "GetUserByEmailExcludingID", err)
	eq(t, "GetUserByEmailExcludingID id", got.ID, a.ID)

	got, err = q.GetUserByUsernameExcludingID(ctx, db.GetUserByUsernameExcludingIDParams{
		Username: "smoke_a", ID: -1,
	})
	check(t, "GetUserByUsernameExcludingID", err)
	eq(t, "GetUserByUsernameExcludingID id", got.ID, a.ID)

	b, err := q.CreateUser(ctx, db.CreateUserParams{
		Username:               "smoke_b",
		DisplayName:            "Smoke B",
		PasswordHash:           sql.NullString{String: "hash-b", Valid: true},
		Role:                   "user",
		Email:                  sql.NullString{String: "smoke_b@example.com", Valid: true},
		MustChangePassword:     false,
		AllowSendEmailToOthers: false,
		AllowSaveMessage:       true,
		CreatedAt:              now,
	})
	check(t, "CreateUser B", err)

	err = q.SoftDeleteUser(ctx, db.SoftDeleteUserParams{
		Username:    fmt.Sprintf("deleted_%d", b.ID),
		DisplayName: fmt.Sprintf("已注销用户%d", b.ID),
		DeletedAt:   now,
		ID:          b.ID,
	})
	check(t, "SoftDeleteUser", err)

	got, err = q.GetDeletedUserByID(ctx, b.ID)
	check(t, "GetDeletedUserByID", err)
	if !got.DeletedAt.Valid {
		t.Fatalf("GetDeletedUserByID: DeletedAt is NULL after soft delete")
	}
	eq(t, "soft-deleted username", got.Username, fmt.Sprintf("deleted_%d", b.ID))

	activeOnly, err = q.ListUsers(ctx, db.ListUsersParams{
		IncludeDeleted: false, Keyword: "", Offset: 0, Limit: 100,
	})
	check(t, "ListUsers after soft delete", err)
	eq(t, "active users after soft delete", len(activeOnly), 3)
	n, err = q.CountUsers(ctx, db.CountUsersParams{IncludeDeleted: true, Keyword: ""})
	check(t, "CountUsers after soft delete", err)
	eq(t, "CountUsers including deleted", n, int64(4))

	err = q.RestoreUser(ctx, db.RestoreUserParams{
		Username:          "smoke_b_restored",
		SessionsRevokedAt: now,
		ID:                b.ID,
	})
	check(t, "RestoreUser", err)

	_, err = q.GetDeletedUserByID(ctx, b.ID)
	wantNoRows(t, "GetDeletedUserByID after restore", err)

	got, err = q.GetUserByUsername(ctx, "smoke_b_restored")
	check(t, "GetUserByUsername restored", err)
	eq(t, "restored username", got.Username, "smoke_b_restored")
	if got.Status != "active" || got.DeletedAt.Valid {
		t.Fatalf("restored user status=%q deletedAt=%v", got.Status, got.DeletedAt)
	}

	got, err = q.GetUserByUsernameExcludingID(ctx, db.GetUserByUsernameExcludingIDParams{
		Username: "smoke_b_restored", ID: -1,
	})
	check(t, "GetUserByUsernameExcludingID restored", err)
	eq(t, "restored id", got.ID, b.ID)

	// Dynamic admin update: every optional column is exercised here.
	updated, err := q.UpdateUserAdmin(ctx, db.UpdateUserAdminParams{
		SetUsername:           true,
		Username:              "smoke_a2",
		SetDisplayName:        true,
		DisplayName:           "Smoke A2",
		SetPasswordHash:       true,
		PasswordHash:          "hash-a2",
		SetMustChangePassword: true,
		MustChangePassword:    true,
		SetSessionsRevokedAt:  true,
		SessionsRevokedAt:     sql.NullInt64{Int64: now, Valid: true},
		ID:                    a.ID,
	})
	check(t, "UpdateUserAdmin", err)
	eq(t, "UpdateUserAdmin username", updated.Username, "smoke_a2")
	eq(t, "UpdateUserAdmin display name", updated.DisplayName, "Smoke A2")
	eq(t, "UpdateUserAdmin password hash", updated.PasswordHash.String, "hash-a2")
	eq(t, "UpdateUserAdmin must change", updated.MustChangePassword, true)
	if !updated.SessionsRevokedAt.Valid {
		t.Fatalf("UpdateUserAdmin: sessionsRevokedAt not set")
	}

	updated, err = q.UpdateMeProfile(ctx, db.UpdateMeProfileParams{
		SetDisplayName: true,
		DisplayName:    "Smoke A3",
		ID:             a.ID,
	})
	check(t, "UpdateMeProfile", err)
	eq(t, "UpdateMeProfile display name", updated.DisplayName, "Smoke A3")

	_, err = q.UpdateUserManage(ctx, db.UpdateUserManageParams{SetStatus: true, Status: "disabled", ID: a.ID})
	check(t, "UpdateUserManage Status disabled", err)
	// GetActiveUserByID is the Prisma `findFirst {id, deletedAt: null}`
	// equivalent (status is not part of that filter), so it still returns the
	// disabled row. GetUserForSession is the query that requires status active.
	got, err = q.GetActiveUserByID(ctx, a.ID)
	check(t, "GetActiveUserByID while disabled", err)
	eq(t, "disabled user status", got.Status, "disabled")
	_, err = q.GetUserForSession(ctx, a.ID)
	wantNoRows(t, "GetUserForSession while disabled", err)
	_, err = q.UpdateUserManage(ctx, db.UpdateUserManageParams{SetStatus: true, Status: "active", ID: a.ID})
	check(t, "UpdateUserManage Status active", err)
	_, err = q.GetUserForSession(ctx, a.ID)
	check(t, "GetUserForSession after reactivate", err)

	_, err = q.UpdateUserManage(ctx, db.UpdateUserManageParams{SetRole: true, Role: "admin", ID: a.ID})
	check(t, "UpdateUserManage Role", err)
	_, err = q.UpdateUserManage(ctx, db.UpdateUserManageParams{SetAllowSendEmailToOthers: true,
		AllowSendEmailToOthers: true, ID: a.ID,
	})
	check(t, "UpdateUserManage AllowSendEmailToOthers", err)
	_, err = q.UpdateUserManage(ctx, db.UpdateUserManageParams{SetAllowSaveMessage: true,
		AllowSaveMessage: false, ID: a.ID,
	})
	check(t, "UpdateUserManage AllowSaveMessage", err)
	err = q.SetUserPassword(ctx, db.SetUserPasswordParams{
		PasswordHash: "hash-final", MustChangePassword: false, SessionsRevokedAt: now, ID: a.ID,
	})
	check(t, "SetUserPassword", err)
	err = q.SetUserAccessToken(ctx, db.SetUserAccessTokenParams{
		AccessToken: "enc-token-a", ID: a.ID,
	})
	check(t, "SetUserAccessToken", err)
	err = q.SetUserDefaultChannel(ctx, db.SetUserDefaultChannelParams{
		DefaultChannel: sql.NullString{String: "邮箱", Valid: true}, ID: a.ID,
	})
	check(t, "SetUserDefaultChannel", err)

	got, err = q.GetUserByID(ctx, a.ID)
	check(t, "GetUserByID after updates", err)
	eq(t, "updated role", got.Role, "admin")
	eq(t, "updated password", got.PasswordHash.String, "hash-final")
	eq(t, "updated must change", got.MustChangePassword, false)
	eq(t, "updated access token", got.AccessToken.String, "enc-token-a")
	eq(t, "updated default channel", got.DefaultChannel.String, "邮箱")

	withTokens, err := q.ListUsersWithAccessToken(ctx)
	check(t, "ListUsersWithAccessToken", err)
	if len(withTokens) == 0 {
		t.Fatalf("ListUsersWithAccessToken returned no rows after SetUserAccessToken")
	}
	foundToken := false
	for _, row := range withTokens {
		if row.ID == a.ID && row.AccessToken.Valid {
			foundToken = true
		}
	}
	if !foundToken {
		t.Fatalf("ListUsersWithAccessToken did not return user %d", a.ID)
	}

	// --------------------------------------------------------- $transaction
	// auth.service.ts:326 creates a user and an OAuth binding in one Prisma
	// $transaction. Both writes must be visible to queries bound to the same
	// tx, and only become visible to the pool after Commit.
	tx, err := sqlDB.BeginTx(ctx, nil)
	check(t, "BeginTx", err)
	defer func() { _ = tx.Rollback() }()
	qtx := q.WithTx(tx)

	txUser, err := qtx.CreateUser(ctx, db.CreateUserParams{
		Username:               "smoke_tx",
		DisplayName:            "Smoke TX",
		PasswordHash:           sql.NullString{String: "hash-tx", Valid: true},
		Role:                   "user",
		Email:                  sql.NullString{String: "smoke_tx@example.com", Valid: true},
		MustChangePassword:     false,
		AllowSendEmailToOthers: false,
		AllowSaveMessage:       true,
		CreatedAt:              now,
	})
	check(t, "tx CreateUser", err)

	txBinding, err := qtx.CreateOAuthBinding(ctx, db.CreateOAuthBindingParams{
		UserID:    txUser.ID,
		Provider:  "smoke-tx",
		OauthID:   "tx-1",
		CreatedAt: now,
	})
	check(t, "tx CreateOAuthBinding", err)

	got, err = qtx.GetUserByID(ctx, txUser.ID)
	check(t, "tx GetUserByID visibility", err)
	eq(t, "tx user id", got.ID, txUser.ID)
	gotBinding, err := qtx.GetOAuthBindingByProviderAndOauthID(ctx,
		db.GetOAuthBindingByProviderAndOauthIDParams{Provider: "smoke-tx", OauthID: "tx-1"})
	check(t, "tx binding visibility", err)
	eq(t, "tx binding id", gotBinding.ID, txBinding.ID)
	gotBinding, err = qtx.GetOAuthBindingByUserAndProvider(ctx,
		db.GetOAuthBindingByUserAndProviderParams{UserID: txUser.ID, Provider: "smoke-tx"})
	check(t, "tx binding by user visibility", err)
	eq(t, "tx binding by user id", gotBinding.ID, txBinding.ID)

	check(t, "Commit", tx.Commit())

	got, err = q.GetUserByID(ctx, txUser.ID)
	check(t, "post-commit GetUserByID", err)
	eq(t, "post-commit user", got.Username, "smoke_tx")
	gotBinding, err = q.GetOAuthBindingByProviderAndOauthID(ctx,
		db.GetOAuthBindingByProviderAndOauthIDParams{Provider: "smoke-tx", OauthID: "tx-1"})
	check(t, "post-commit binding", err)
	eq(t, "post-commit binding id", gotBinding.ID, txBinding.ID)

	// Rollback path: a user created inside a rolled-back tx must disappear.
	rbTx, err := sqlDB.BeginTx(ctx, nil)
	check(t, "BeginTx rollback", err)
	qrbtx := q.WithTx(rbTx)
	_, err = qrbtx.CreateUser(ctx, db.CreateUserParams{
		Username:               "smoke_rb",
		DisplayName:            "Smoke RB",
		PasswordHash:           sql.NullString{String: "hash-rb", Valid: true},
		Role:                   "user",
		MustChangePassword:     false,
		AllowSendEmailToOthers: false,
		AllowSaveMessage:       true,
		CreatedAt:              now,
	})
	check(t, "rollback CreateUser", err)
	check(t, "Rollback", rbTx.Rollback())
	_, err = q.GetUserByUsername(ctx, "smoke_rb")
	wantNoRows(t, "GetUserByUsername after rollback", err)

	// ------------------------------------------------------------- oauth
	baselineBinding, err := q.GetOAuthBindingByProviderAndOauthID(ctx,
		db.GetOAuthBindingByProviderAndOauthIDParams{
			Provider: "test-provider", OauthID: "test-account",
		})
	check(t, "GetOAuthBindingByProviderAndOauthID", err)
	eq(t, "baseline binding user", baselineBinding.UserId, root.ID)

	baselineBinding, err = q.GetOAuthBindingByUserAndProvider(ctx,
		db.GetOAuthBindingByUserAndProviderParams{UserID: root.ID, Provider: "test-provider"})
	check(t, "GetOAuthBindingByUserAndProvider", err)
	eq(t, "baseline binding id", baselineBinding.ID, bindingID)

	bindings, err := q.ListOAuthBindingsByUser(ctx, root.ID)
	check(t, "ListOAuthBindingsByUser", err)
	if len(bindings) == 0 {
		t.Fatalf("ListOAuthBindingsByUser(root) returned no rows")
	}

	newBinding, err := q.CreateOAuthBinding(ctx, db.CreateOAuthBindingParams{
		UserID: a.ID, Provider: "smoke", OauthID: "a-1", CreatedAt: now,
	})
	check(t, "CreateOAuthBinding", err)
	gotBinding, err = q.GetOAuthBindingByUserAndProvider(ctx,
		db.GetOAuthBindingByUserAndProviderParams{UserID: a.ID, Provider: "smoke"})
	check(t, "GetOAuthBindingByUserAndProvider created", err)
	eq(t, "created binding id", gotBinding.ID, newBinding.ID)

	err = q.DeleteOAuthBinding(ctx, newBinding.ID)
	check(t, "DeleteOAuthBinding", err)
	err = q.DeleteOAuthBindingsByUser(ctx, a.ID)
	check(t, "DeleteOAuthBindingsByUser", err)

	// ----------------------------------------------------------- channels
	channels, err := q.ListChannelsByOwner(ctx, db.ListChannelsByOwnerParams{
		OwnerID: root.ID, Keyword: "",
	})
	check(t, "ListChannelsByOwner", err)
	eq(t, "baseline channel count", len(channels), 1)

	channel, err := q.GetChannelByIDAndOwner(ctx, db.GetChannelByIDAndOwnerParams{ID: channelID, OwnerID: root.ID})
	check(t, "GetChannelByIDAndOwner", err)
	eq(t, "baseline channel name", channel.Name, "邮箱")

	channel, err = q.GetChannelByOwnerAndName(ctx, db.GetChannelByOwnerAndNameParams{
		OwnerID: root.ID, Name: "邮箱",
	})
	check(t, "GetChannelByOwnerAndName", err)
	eq(t, "channel by name id", channel.ID, channelID)

	channel, err = q.GetChannelByOwnerAndType(ctx, db.GetChannelByOwnerAndTypeParams{
		OwnerID: root.ID, Type: "email",
	})
	check(t, "GetChannelByOwnerAndType", err)
	eq(t, "channel by type", channel.Type, "email")

	ch, err := q.CreateChannel(ctx, db.CreateChannelParams{
		OwnerID:     a.ID,
		Name:        "smoke-channel",
		Type:        "webhook",
		Description: sql.NullString{String: "desc", Valid: true},
		Enabled:     true,
		Config:      "{}",
		AccessToken: sql.NullString{String: "tok", Valid: true},
		CreatedAt:   now,
	})
	check(t, "CreateChannel", err)

	ch, err = q.UpdateChannel(ctx, db.UpdateChannelParams{
		SetName:        true,
		Name:           "smoke-channel-2",
		SetDescription: true,
		Description:    sql.NullString{String: "desc2", Valid: true},
		SetEnabled:     true,
		Enabled:        false,
		SetConfig:      true,
		Config:         `{"x":1}`,
		SetAccessToken: true,
		AccessToken:    sql.NullString{String: "tok2", Valid: true},
		ID:             ch.ID,
	})
	check(t, "UpdateChannel", err)
	eq(t, "UpdateChannel name", ch.Name, "smoke-channel-2")
	eq(t, "UpdateChannel enabled", ch.Enabled, false)
	eq(t, "UpdateChannel config", ch.Config, `{"x":1}`)
	eq(t, "UpdateChannel token", ch.AccessToken.String, "tok2")

	_, err = q.UpdateChannel(ctx, db.UpdateChannelParams{SetEnabled: true, Enabled: false, ID: ch.ID})
	check(t, "UpdateChannel Enabled false", err)
	_, err = q.UpdateChannel(ctx, db.UpdateChannelParams{SetEnabled: true, Enabled: true, ID: ch.ID})
	check(t, "UpdateChannel Enabled true", err)
	err = q.SetChannelAccessToken(ctx, db.SetChannelAccessTokenParams{
		AccessToken: "tok3", ID: ch.ID,
	})
	check(t, "SetChannelAccessToken", err)
	err = q.UpdateChannelEmailSync(ctx, db.UpdateChannelEmailSyncParams{
		Config: `{"account_id":"smoke@example.com"}`, Enabled: false, ID: ch.ID,
	})
	check(t, "UpdateChannelEmailSync", err)

	byIDs, err := q.ListChannelsByIDsAndOwner(ctx, db.ListChannelsByIDsAndOwnerParams{
		OwnerID: a.ID, Ids: []int64{ch.ID, 999999},
	})
	check(t, "ListChannelsByIDsAndOwner", err)
	eq(t, "ListChannelsByIDsAndOwner count", len(byIDs), 1)
	eq(t, "ListChannelsByIDsAndOwner id", byIDs[0].ID, ch.ID)

	byKeyword, err := q.ListChannelsByOwner(ctx, db.ListChannelsByOwnerParams{
		OwnerID: a.ID, Keyword: "smoke",
	})
	check(t, "ListChannelsByOwner keyword", err)
	eq(t, "channel keyword count", len(byKeyword), 1)

	err = q.DeleteChannel(ctx, ch.ID)
	check(t, "DeleteChannel", err)
	_, err = q.GetChannelByIDAndOwner(ctx, db.GetChannelByIDAndOwnerParams{ID: ch.ID, OwnerID: a.ID})
	wantNoRows(t, "GetChannelByIDAndOwner after delete", err)

	chB, err := q.CreateChannel(ctx, db.CreateChannelParams{
		OwnerID: b.ID, Name: "smoke-b-channel", Type: "webhook", Enabled: true,
		Config: "{}", CreatedAt: now,
	})
	check(t, "CreateChannel B", err)
	err = q.DeleteChannelsByOwner(ctx, b.ID)
	check(t, "DeleteChannelsByOwner", err)
	chBLeft, err := q.ListChannelsByOwner(ctx, db.ListChannelsByOwnerParams{
		OwnerID: b.ID, Keyword: "",
	})
	check(t, "ListChannelsByOwner after owner delete", err)
	eq(t, "channels left for B", len(chBLeft), 0)
	if chB.ID == 0 {
		t.Fatalf("CreateChannel B returned zero id")
	}

	// ----------------------------------------------------------- messages
	n, err = q.CountMessages(ctx, db.CountMessagesParams{OwnerID: root.ID})
	check(t, "CountMessages empty", err)
	eq(t, "baseline message count", n, int64(0))

	msgs, err := q.ListMessages(ctx, db.ListMessagesParams{
		OwnerID: root.ID, Offset: 0, Limit: 10,
	})
	check(t, "ListMessages empty", err)
	eq(t, "baseline message list", len(msgs), 0)

	msg, err := q.CreateMessage(ctx, db.CreateMessageParams{
		OwnerID:     root.ID,
		Uuid:        "smoke-uuid-1",
		Title:       sql.NullString{String: "title", Valid: true},
		Description: sql.NullString{String: "desc", Valid: true},
		Content:     sql.NullString{String: "content", Valid: true},
		Url:         sql.NullString{String: "http://example.com", Valid: true},
		ChannelName: "邮箱",
		ChannelType: "email",
		To:          sql.NullString{String: "to@example.com", Valid: true},
		RenderMode:  "markdown",
		Status:      "pending",
		ChannelID:   sql.NullInt64{Int64: channelID, Valid: true},
		CreatedAt:   now,
	})
	check(t, "CreateMessage", err)

	msgByID, err := q.GetMessageByIDAndOwner(ctx, db.GetMessageByIDAndOwnerParams{
		ID: msg.ID, OwnerID: root.ID,
	})
	check(t, "GetMessageByIDAndOwner", err)
	eq(t, "message by id uuid", msgByID.Uuid, "smoke-uuid-1")

	msgByUUID, err := q.GetMessageByUUID(ctx, "smoke-uuid-1")
	check(t, "GetMessageByUUID", err)
	eq(t, "message by uuid id", msgByUUID.ID, msg.ID)

	msg, err = q.UpdateMessage(ctx, db.UpdateMessageParams{
		SetTitle:      true,
		Title:         sql.NullString{String: "title2", Valid: true},
		SetContent:    true,
		Content:       sql.NullString{String: "content2", Valid: true},
		SetRenderMode: true,
		RenderMode:    "html",
		ID:            msg.ID,
	})
	check(t, "UpdateMessage", err)
	eq(t, "UpdateMessage title", msg.Title.String, "title2")
	eq(t, "UpdateMessage content", msg.Content.String, "content2")
	eq(t, "UpdateMessage render mode", msg.RenderMode, "html")

	err = q.SetMessageStatus(ctx, db.SetMessageStatusParams{Status: "failed", ID: msg.ID})
	check(t, "SetMessageStatus", err)

	n, err = q.CountMessages(ctx, db.CountMessagesParams{
		OwnerID: root.ID, Status: "failed",
	})
	check(t, "CountMessages status filter", err)
	eq(t, "failed message count", n, int64(1))
	n, err = q.CountMessages(ctx, db.CountMessagesParams{
		OwnerID: root.ID, Keyword: "title2",
	})
	check(t, "CountMessages keyword", err)
	eq(t, "keyword message count", n, int64(1))

	msgs, err = q.ListMessages(ctx, db.ListMessagesParams{
		OwnerID: root.ID, Status: "failed", Since: now - 1000, Until: now + 1000,
		Keyword: "title2", Offset: 0, Limit: 10,
	})
	check(t, "ListMessages filters", err)
	eq(t, "filtered message list", len(msgs), 1)
	eq(t, "filtered message id", msgs[0].ID, msg.ID)

	deliveries, err := q.ListDeliveriesByMessageID(ctx, msg.ID)
	check(t, "ListDeliveriesByMessageID empty", err)
	eq(t, "baseline deliveries", len(deliveries), 0)

	d1, err := q.CreateDelivery(ctx, db.CreateDeliveryParams{
		MessageID:   msg.ID,
		ChannelID:   sql.NullInt64{Int64: channelID, Valid: true},
		ChannelName: "邮箱",
		Status:      "pending",
		CreatedAt:   now,
	})
	check(t, "CreateDelivery pending", err)

	claimed, err := q.ResetDeliveryPending(ctx, d1.ID)
	check(t, "ResetDeliveryPending", err)
	eq(t, "pending cannot be claimed", claimed, int64(0))
	_, err = q.FinishDelivery(ctx, db.FinishDeliveryParams{
		Status:    "success",
		LatencyMs: sql.NullInt64{Int64: 123, Valid: true},
		ID:        d1.ID,
	})
	check(t, "FinishDelivery", err)

	_, err = q.CreateDelivery(ctx, db.CreateDeliveryParams{
		MessageID:   msg.ID,
		ChannelID:   sql.NullInt64{Int64: channelID, Valid: true},
		ChannelName: "邮箱",
		Status:      "failed",
		LatencyMs:   sql.NullInt64{Int64: 0, Valid: true},
		Error:       sql.NullString{String: "boom", Valid: true},
		CreatedAt:   now,
	})
	check(t, "CreateDelivery failed", err)

	deliveries, err = q.ListDeliveriesByMessageID(ctx, msg.ID)
	check(t, "ListDeliveriesByMessageID", err)
	eq(t, "delivery count", len(deliveries), 2)

	err = q.DeleteMessage(ctx, msg.ID)
	check(t, "DeleteMessage", err)
	deliveries, err = q.ListDeliveriesByMessageID(ctx, msg.ID)
	check(t, "ListDeliveriesByMessageID after delete", err)
	eq(t, "deliveries after message delete", len(deliveries), 0)

	_, err = q.CreateMessage(ctx, db.CreateMessageParams{
		OwnerID: root.ID, Uuid: "smoke-uuid-2", ChannelName: "邮箱", ChannelType: "email",
		RenderMode: "markdown", Status: "pending", CreatedAt: now,
	})
	check(t, "CreateMessage owner delete", err)
	deletedRows, err := q.DeleteMessagesByOwner(ctx, root.ID)
	check(t, "DeleteMessagesByOwner", err)
	eq(t, "rows deleted by owner", deletedRows, int64(1))
	n, err = q.CountMessages(ctx, db.CountMessagesParams{OwnerID: root.ID})
	check(t, "CountMessages after owner delete", err)
	eq(t, "messages after owner delete", n, int64(0))

	_, err = q.CreateMessage(ctx, db.CreateMessageParams{
		OwnerID: a.ID, Uuid: "smoke-uuid-3", ChannelName: "邮箱", ChannelType: "email",
		RenderMode: "markdown", Status: "pending", CreatedAt: now,
	})
	check(t, "CreateMessage delete all", err)
	deletedRows, err = q.DeleteAllMessages(ctx)
	check(t, "DeleteAllMessages", err)
	eq(t, "rows deleted all", deletedRows, int64(1))
	n, err = q.CountMessages(ctx, db.CountMessagesParams{OwnerID: a.ID})
	check(t, "CountMessages after delete all", err)
	eq(t, "messages after delete all", n, int64(0))

	// ----------------------------------------------------------- webhooks
	hooks, err := q.ListWebhooksByOwner(ctx, db.ListWebhooksByOwnerParams{
		OwnerID: root.ID, Keyword: "",
	})
	check(t, "ListWebhooksByOwner empty", err)
	eq(t, "baseline webhooks", len(hooks), 0)

	hook, err := q.CreateWebhook(ctx, db.CreateWebhookParams{
		OwnerID:       root.ID,
		Name:          "smoke-hook",
		Link:          "smoke-link-1",
		TargetChannel: "邮箱",
		Enabled:       true,
		ExtractRule:   "{}",
		ConstructRule: "{}",
		CreatedAt:     now,
	})
	check(t, "CreateWebhook", err)

	hookByID, err := q.GetWebhookByIDAndOwner(ctx, db.GetWebhookByIDAndOwnerParams{
		ID: hook.ID, OwnerID: root.ID,
	})
	check(t, "GetWebhookByIDAndOwner", err)
	eq(t, "webhook by id link", hookByID.Link, "smoke-link-1")

	hookByName, err := q.GetWebhookByOwnerAndName(ctx, db.GetWebhookByOwnerAndNameParams{
		OwnerID: root.ID, Name: "smoke-hook",
	})
	check(t, "GetWebhookByOwnerAndName", err)
	eq(t, "webhook by name id", hookByName.ID, hook.ID)

	hookByLink, err := q.GetWebhookByLink(ctx, "smoke-link-1")
	check(t, "GetWebhookByLink", err)
	eq(t, "webhook by link id", hookByLink.ID, hook.ID)

	hook, err = q.UpdateWebhook(ctx, db.UpdateWebhookParams{
		SetName:          true,
		Name:             "smoke-hook-2",
		SetTargetChannel: true,
		TargetChannel:    "邮箱",
		SetEnabled:       true,
		Enabled:          false,
		SetExtractRule:   true,
		ExtractRule:      `{"a":1}`,
		SetConstructRule: true,
		ConstructRule:    `{"b":2}`,
		ID:               hook.ID,
	})
	check(t, "UpdateWebhook", err)
	eq(t, "UpdateWebhook name", hook.Name, "smoke-hook-2")
	eq(t, "UpdateWebhook enabled", hook.Enabled, false)
	eq(t, "UpdateWebhook extract", hook.ExtractRule, `{"a":1}`)

	_, err = q.UpdateWebhook(ctx, db.UpdateWebhookParams{SetEnabled: true, Enabled: true, ID: hook.ID})
	check(t, "UpdateWebhook Enabled", err)

	hooks, err = q.ListWebhooksByOwner(ctx, db.ListWebhooksByOwnerParams{
		OwnerID: root.ID, Keyword: "smoke",
	})
	check(t, "ListWebhooksByOwner keyword", err)
	eq(t, "webhook keyword count", len(hooks), 1)

	err = q.DeleteWebhook(ctx, hook.ID)
	check(t, "DeleteWebhook", err)

	_, err = q.CreateWebhook(ctx, db.CreateWebhookParams{
		OwnerID: root.ID, Name: "smoke-hook-3", Link: "smoke-link-2", TargetChannel: "邮箱",
		Enabled: true, ExtractRule: "{}", ConstructRule: "{}", CreatedAt: now,
	})
	check(t, "CreateWebhook owner delete", err)
	err = q.DeleteWebhooksByOwner(ctx, root.ID)
	check(t, "DeleteWebhooksByOwner", err)
	hooks, err = q.ListWebhooksByOwner(ctx, db.ListWebhooksByOwnerParams{
		OwnerID: root.ID, Keyword: "",
	})
	check(t, "ListWebhooksByOwner after owner delete", err)
	eq(t, "webhooks after owner delete", len(hooks), 0)

	// ------------------------------------------------------------ options
	opts, err := q.ListOptions(ctx)
	check(t, "ListOptions", err)
	eq(t, "baseline option count", len(opts), 8)

	err = q.UpsertOption(ctx, db.UpsertOptionParams{Key: "SmokeKey", Value: "v1"})
	check(t, "UpsertOption insert", err)
	err = q.UpsertOption(ctx, db.UpsertOptionParams{Key: "SmokeKey", Value: "v2"})
	check(t, "UpsertOption update", err)
	opts, err = q.ListOptions(ctx)
	check(t, "ListOptions after upsert", err)
	eq(t, "option count after upsert", len(opts), 9)
	foundOption := false
	for _, opt := range opts {
		if opt.Key == "SmokeKey" {
			foundOption = true
			eq(t, "upserted option value", opt.Value, "v2")
		}
	}
	if !foundOption {
		t.Fatalf("UpsertOption did not persist SmokeKey")
	}

	// --------------------------------------------------------- email codes
	code, err := q.CreateEmailCode(ctx, db.CreateEmailCodeParams{
		Email:     "smoke-code@example.com",
		Code:      "123456",
		Purpose:   "register",
		Token:     sql.NullString{String: "tok-1", Valid: true},
		ExpiresAt: now + 600000,
		CreatedAt: now,
	})
	check(t, "CreateEmailCode", err)

	codeByToken, err := q.GetLatestEmailCodeByToken(ctx, db.GetLatestEmailCodeByTokenParams{
		Email: "smoke-code@example.com", Purpose: "register", Token: "tok-1",
	})
	check(t, "GetLatestEmailCodeByToken", err)
	eq(t, "code by token id", codeByToken.ID, code.ID)

	codeLatest, err := q.GetLatestEmailCode(ctx, db.GetLatestEmailCodeParams{
		Email: "smoke-code@example.com", Purpose: "register",
	})
	check(t, "GetLatestEmailCode", err)
	eq(t, "latest code id", codeLatest.ID, code.ID)

	claim := db.MarkEmailCodeUsedParams{ID: code.ID, NowMs: code.ExpiresAt + 1}
	claimed, err = q.MarkEmailCodeUsed(ctx, claim)
	check(t, "expired code", err)
	eq(t, "expired code", claimed, int64(0))
	claim.NowMs = code.ExpiresAt
	claimed, err = q.MarkEmailCodeUsed(ctx, claim)
	check(t, "MarkEmailCodeUsed", err)
	eq(t, "claim at expiry", claimed, int64(1))
	claimed, err = q.MarkEmailCodeUsed(ctx, claim)
	check(t, "duplicate claim", err)
	eq(t, "duplicate claim", claimed, int64(0))
	_, err = q.GetLatestEmailCode(ctx, db.GetLatestEmailCodeParams{
		Email: "smoke-code@example.com", Purpose: "register",
	})
	wantNoRows(t, "GetLatestEmailCode after use", err)

	resetCode, err := q.CreateEmailCode(ctx, db.CreateEmailCodeParams{
		Email:     "smoke-reset@example.com",
		Code:      "",
		Purpose:   "reset",
		Token:     sql.NullString{},
		ExpiresAt: now + 600000,
		CreatedAt: now,
	})
	check(t, "CreateEmailCode reset", err)
	resetLatest, err := q.GetLatestEmailCode(ctx, db.GetLatestEmailCodeParams{
		Email: "smoke-reset@example.com", Purpose: "reset",
	})
	check(t, "GetLatestEmailCode reset", err)
	eq(t, "reset code id", resetLatest.ID, resetCode.ID)
	if resetLatest.Token.Valid {
		t.Fatalf("reset code token should be NULL, got %q", resetLatest.Token.String)
	}

	// ------------------------------------------------------- final counts
	n, err = q.CountUsers(ctx, db.CountUsersParams{IncludeDeleted: true, Keyword: ""})
	check(t, "final CountUsers", err)
	eq(t, "final user count", n, int64(5))
}

// Use a disabled second user to exercise the distinction between disabled
// and soft-deleted accounts. All fixture timestamps are Unix milliseconds.
func seedQuerySmoke(t *testing.T, conn *sql.DB) (bindingID, channelID int64) {
	t.Helper()
	ctx := t.Context()
	_, err := conn.ExecContext(ctx, `INSERT INTO "User"
		(username, displayName, role, status, createdAt) VALUES
		('root', 'Test Root', 'root', 'active', 1700000000000),
		('demo', 'Test Demo', 'user', 'disabled', 1700000000000);
		INSERT INTO "EmailCode" (email, code, purpose, used, expiresAt, createdAt)
		VALUES ('used@example.com', 'unused', 'register', 1, 1700000000001, 1700000000000);`)
	check(t, "seed users and expired email code", err)
	for i := 0; i < 8; i++ {
		_, err = conn.ExecContext(ctx, `INSERT INTO "Option" (key, value) VALUES (?, 'example')`, fmt.Sprintf("fixture_%d", i))
		check(t, "seed option", err)
	}
	err = conn.QueryRowContext(ctx, `INSERT INTO "OAuthBinding" (userId, provider, oauthId, createdAt)
		SELECT id, 'test-provider', 'test-account', 1700000000000 FROM "User" WHERE role = 'root'
		RETURNING id`).Scan(&bindingID)
	check(t, "seed binding", err)
	err = conn.QueryRowContext(ctx, `INSERT INTO "Channel" (ownerId, name, type, createdAt)
		SELECT id, '邮箱', 'email', 1700000000000 FROM "User" WHERE role = 'root'
		RETURNING id`).Scan(&channelID)
	check(t, "seed channel", err)
	return bindingID, channelID
}

func check(t *testing.T, label string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
}

func wantNoRows(t *testing.T, label string, err error) {
	t.Helper()
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("%s: got %v, want sql.ErrNoRows", label, err)
	}
}

func eq[T comparable](t *testing.T, label string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", label, got, want)
	}
}
