package oauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Messages raised by AuthService.fetchIdentity / oauthLogin / oauthBind.
const (
	msgAccessTokenMissing = "OAuth 授权失败：未获取到 access_token"
	msgRegisterDisabled   = "管理员已关闭注册"
	msgEmailTaken         = "该邮箱已被其他账号使用，请先用该邮箱登录后在个人设置中绑定此第三方账号"
	msgAlreadyBoundLogin  = "该第三方账号已被绑定，请直接登录"
	msgAlreadyBoundOther  = "该第三方账号已绑定其他用户"
	msgUserDisabled       = "用户已被封禁"
	msgUserNotFound       = "用户不存在"
)

// identity is the mapped third-party identity (fetchIdentity's return value).
type identity struct {
	oauthID string
	email   string
}

// FetchIdentity exchanges the authorization code for an access token and reads
// the mapped identity fields — AuthService.fetchIdentity in Go.
//
// Note there is no status-code check on either response, matching Node: a 401
// token endpoint only fails because its body carries no access_token.
func (s *Service) FetchIdentity(ctx context.Context, provider Provider, code, redirectURI string) (identity, error) {
	client := s.client
	if client == nil {
		client = defaultHTTPClient
	}
	tokenCtx, cancel := context.WithTimeout(ctx, IdentityTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(tokenCtx, http.MethodPost, provider.TokenURL,
		strings.NewReader(BuildTokenRequestBody(provider, code, redirectURI)))
	if err != nil {
		return identity{}, err
	}
	request.Header.Set("content-type", TokenRequestContentType)
	request.Header.Set("accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return identity{}, err
	}
	// `await tokenRes.text().catch(() => '')`: a read failure becomes an empty
	// body, which then fails the access_token check below.
	tokenText, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil {
		tokenText = nil
	}
	token := ParseTokenResponse(string(tokenText))
	tokenValue, ok := token["access_token"]
	if !ok || !truthy(tokenValue) {
		return identity{}, NewError(CodeUnauthorized, msgAccessTokenMissing)
	}
	accessToken := jsString(tokenValue)

	infoCtx, infoCancel := context.WithTimeout(ctx, IdentityTimeout)
	defer infoCancel()
	infoRequest, err := http.NewRequestWithContext(infoCtx, http.MethodGet, provider.UserinfoURL, nil)
	if err != nil {
		return identity{}, err
	}
	infoRequest.Header.Set("authorization", "Bearer "+accessToken)
	infoRequest.Header.Set("accept", "application/json")
	infoResponse, err := client.Do(infoRequest)
	if err != nil {
		return identity{}, err
	}
	infoBody, infoErr := io.ReadAll(infoResponse.Body)
	_ = infoResponse.Body.Close()
	info := map[string]any{}
	if infoErr == nil {
		// `await infoRes.json().catch(() => ({}))`: unparsable bodies yield {}.
		var parsed any
		if err := json.Unmarshal(infoBody, &parsed); err == nil {
			if object, ok := parsed.(map[string]any); ok && object != nil {
				info = object
			}
		}
	}
	// `String(info[provider.map_username] ?? '')`
	oauthID := ""
	if value, ok := info[provider.MapUsername]; ok && value != nil {
		oauthID = jsString(value)
	}
	if oauthID == "" {
		return identity{}, NewError(CodeUnauthorized, "OAuth 用户信息缺少字段 "+provider.MapUsername)
	}
	email := ""
	if provider.MapEmail != "" {
		if value, ok := info[provider.MapEmail]; ok && truthy(value) {
			email = jsString(value)
		}
	}
	return identity{oauthID: oauthID, email: email}, nil
}

// OAuthLogin mirrors AuthService.oauthLogin: identity → existing binding →
// auto-provisioned account, with the registration switch and the unique
// constraints mapped onto the documented error codes.
func (s *Service) OAuthLogin(ctx context.Context, provider Provider, code, redirectURI string) (*db.User, error) {
	if s.database == nil {
		return nil, ErrNoDatabase
	}
	who, err := s.FetchIdentity(ctx, provider, code, redirectURI)
	if err != nil {
		return nil, err
	}
	queries := db.ForDB(s.database)
	binding, err := queries.GetOAuthBindingByProviderAndOauthID(ctx, db.GetOAuthBindingByProviderAndOauthIDParams{
		Provider: provider.ID,
		OauthID:  who.oauthID,
	})
	hasBinding := true
	if errors.Is(err, sql.ErrNoRows) {
		hasBinding, binding = false, db.OAuthBinding{}
	} else if err != nil {
		return nil, err
	}
	var user *db.User
	if hasBinding {
		// The binding's user is loaded regardless of deletion: a soft-deleted
		// owner means the binding is an orphan to be cleaned up.
		owner, err := queries.GetUserByID(ctx, binding.UserId)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && !owner.DeletedAt.Valid {
			user = &owner
		}
	}
	if user == nil {
		// Third-party sign-in must not bypass the registration switch. Existing
		// accounts can still log in while registration is closed.
		settings, err := s.LoadSettings(ctx)
		if err != nil {
			return nil, err
		}
		if !settings.Bool("RegisterEnabled") {
			return nil, NewError(CodeForbidden, msgRegisterDisabled)
		}
		if hasBinding {
			if err := queries.DeleteOAuthBinding(ctx, binding.ID); err != nil {
				return nil, err
			}
		}
		if who.email != "" {
			if _, err := queries.GetUserByEmailAny(ctx, who.email); err == nil {
				return nil, NewError(CodeDuplicateName, msgEmailTaken)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		created, err := s.createUserWithBinding(ctx, queries, provider, who, nowMillis(s.now))
		if err != nil {
			return nil, err
		}
		user = created
		if who.email != "" {
			if err := ensureEmailChannel(ctx, queries, user.ID, who.email, s.now().UnixMilli()); err != nil {
				return nil, err
			}
		}
	}
	if user.Status == "disabled" {
		return nil, NewError(CodeUserDisabled, msgUserDisabled)
	}
	return user, nil
}

// createUserWithBinding runs the Node $transaction: the account and its
// binding are created atomically so a lost unique race never leaves an orphan
// user behind.
func (s *Service) createUserWithBinding(ctx context.Context, queries db.Querier, provider Provider, who identity, now int64) (*db.User, error) {
	base := usernameBase(provider.ID + "_" + who.oauthID)
	username := base
	for attempt := 0; ; attempt++ {
		_, err := queries.GetUserByUsername(ctx, username)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		// `${base.slice(0, 10)}${n++}` — bounded so a pathological database
		// cannot spin forever; the numeric suffix makes a collision vanishingly
		// unlikely well before this.
		if attempt > 10_000 {
			return nil, fmt.Errorf("oauth: cannot allocate a username for %s", provider.ID)
		}
		username = fmt.Sprintf("%s%d", truncate(base, 10), attempt)
	}
	email := sql.NullString{}
	if who.email != "" {
		email = sql.NullString{String: who.email, Valid: true}
	}
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	txQueries := db.TxQueries(s.database, tx)
	created, err := txQueries.CreateUser(ctx, db.CreateUserParams{
		Username:               username,
		DisplayName:            username,
		Role:                   "user",
		Email:                  email,
		MustChangePassword:     false,
		AllowSendEmailToOthers: false,
		AllowSaveMessage:       true,
		CreatedAt:              now,
	})
	if err == nil {
		_, err = txQueries.CreateOAuthBinding(ctx, db.CreateOAuthBindingParams{
			UserID:    created.ID,
			Provider:  provider.ID,
			OauthID:   who.oauthID,
			CreatedAt: now,
		})
	}
	if err != nil {
		_ = tx.Rollback()
		if !isUniqueViolation(err) {
			return nil, err
		}
		// Losing the race is only possible when another request created either
		// the same binding or the same email in the meantime.
		if who.email != "" {
			if _, lookupErr := queries.GetUserByEmailAny(ctx, who.email); lookupErr == nil {
				return nil, NewError(CodeDuplicateName, msgEmailTaken)
			} else if !errors.Is(lookupErr, sql.ErrNoRows) {
				return nil, lookupErr
			}
		}
		return nil, NewError(CodeOAuthAlreadyBound, msgAlreadyBoundLogin)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &created, nil
}

// OAuthBind mirrors AuthService.oauthBind: bind an identity to a signed-in
// account. Already bound to that account is idempotent; bound to someone else
// is refused.
func (s *Service) OAuthBind(ctx context.Context, userID int64, provider Provider, code, redirectURI string) (*db.User, error) {
	if s.database == nil {
		return nil, ErrNoDatabase
	}
	who, err := s.FetchIdentity(ctx, provider, code, redirectURI)
	if err != nil {
		return nil, err
	}
	queries := db.ForDB(s.database)
	target, err := queries.GetActiveUserByID(ctx, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, NewError(CodeUserNotFound, msgUserNotFound)
	}
	if err != nil {
		return nil, err
	}
	existing, err := queries.GetOAuthBindingByProviderAndOauthID(ctx, db.GetOAuthBindingByProviderAndOauthIDParams{
		Provider: provider.ID,
		OauthID:  who.oauthID,
	})
	if err == nil {
		if existing.UserId == userID {
			return &target, nil
		}
		owner, ownerErr := queries.GetUserByID(ctx, existing.UserId)
		if ownerErr != nil && !errors.Is(ownerErr, sql.ErrNoRows) {
			return nil, ownerErr
		}
		if ownerErr == nil && !owner.DeletedAt.Valid {
			return nil, NewError(CodeOAuthAlreadyBound, msgAlreadyBoundOther)
		}
		// Orphan binding (owner soft-deleted) → clean up and rebind.
		if err := queries.DeleteOAuthBinding(ctx, existing.ID); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if _, err := queries.CreateOAuthBinding(ctx, db.CreateOAuthBindingParams{
		UserID:    userID,
		Provider:  provider.ID,
		OauthID:   who.oauthID,
		CreatedAt: s.now().UnixMilli(),
	}); err != nil {
		if isUniqueViolation(err) {
			return nil, NewError(CodeOAuthAlreadyBound, msgAlreadyBoundOther)
		}
		return nil, err
	}
	return &target, nil
}

// ensureEmailChannel mirrors ChannelsService.ensureEmailChannel for the
// auto-provisioned account: create the email channel, or sync its account_id.
func ensureEmailChannel(ctx context.Context, queries db.Querier, ownerID int64, email string, now int64) error {
	channel, err := queries.GetChannelByOwnerAndType(ctx, db.GetChannelByOwnerAndTypeParams{
		OwnerID: ownerID,
		Type:    "email",
	})
	if errors.Is(err, sql.ErrNoRows) {
		if email == "" {
			return nil
		}
		config, err := json.Marshal(map[string]string{"account_id": email})
		if err != nil {
			return err
		}
		_, err = queries.CreateChannel(ctx, db.CreateChannelParams{
			OwnerID:   ownerID,
			Name:      "email",
			Type:      "email",
			Enabled:   true,
			Config:    string(config),
			CreatedAt: now,
		})
		return err
	}
	if err != nil {
		return err
	}
	config := mergeAccountID(channel.Config, email)
	return queries.UpdateChannelEmailSync(ctx, db.UpdateChannelEmailSyncParams{
		Config:  config,
		Enabled: email != "",
		ID:      channel.ID,
	})
}

// mergeAccountID mirrors `JSON.stringify({...JSON.parse(config), account_id})`
// for the string fields the email channel stores: existing keys keep their
// order, account_id is appended when absent and replaced in place when present.
func mergeAccountID(config, email string) string {
	value, _ := json.Marshal(email)
	entry := string(value)
	pairs := parseOrderedObject(config)
	for index, pair := range pairs {
		if pair.key == "account_id" {
			pairs[index].value = entry
			return buildOrderedObject(pairs)
		}
	}
	return buildOrderedObject(append(pairs, orderedPair{key: "account_id", value: entry}))
}

type orderedPair struct{ key, value string }

// parseOrderedObject decodes a JSON object into its ordered raw members.
// Malformed or non-object input yields nothing, like `JSON.parse(...) catch {}`
// followed by a spread of an empty object.
func parseOrderedObject(raw string) []orderedPair {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return nil
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return nil
	}
	pairs := make([]orderedPair, 0, 4)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil
		}
		pairs = append(pairs, orderedPair{key: key, value: string(value)})
	}
	if _, err := decoder.Token(); err != nil {
		return nil
	}
	return pairs
}

func buildOrderedObject(pairs []orderedPair) string {
	var builder strings.Builder
	builder.WriteByte('{')
	for index, pair := range pairs {
		if index > 0 {
			builder.WriteByte(',')
		}
		key, _ := json.Marshal(pair.key)
		builder.Write(key)
		builder.WriteByte(':')
		builder.WriteString(pair.value)
	}
	builder.WriteByte('}')
	return builder.String()
}

// usernameBase mirrors `${provider.id}_${oauthId}`.replace(/[^a-zA-Z0-9_]/g,”)
// .slice(0, 12).
func usernameBase(value string) string {
	var builder strings.Builder
	for index := 0; index < len(value) && builder.Len() < 12; index++ {
		ch := value[index]
		if 'a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z' || '0' <= ch && ch <= '9' || ch == '_' {
			builder.WriteByte(ch)
		}
	}
	return builder.String()
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

// isUniqueViolation recognises both the Prisma P2002 equivalent and the
// SQLite text modernc.org/sqlite produces ("constraint failed: UNIQUE
// constraint failed: OAuthBinding.provider, OAuthBinding.oauthId (2067)").
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique constraint failed") || strings.Contains(message, "constraint failed: unique")
}

// jsString mirrors String(value) for the JSON scalars an identity claim can
// hold. Objects and arrays are not a realistic claim value and map to "" — a
// documented deviation in docs/qa-evidence/go-migration/t3.5-run.txt.
func jsString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case float64:
		return jsNumber(typed)
	case json.Number:
		return typed.String()
	default:
		return ""
	}
}

// jsNumber formats a float64 the way JS template literals do for the integer
// ranges identity claims use.
func jsNumber(value float64) string {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return ""
	}
	if value == math.Trunc(value) && math.Abs(value) < 1e21 {
		return strconv.FormatFloat(value, 'f', -1, 64)
	}
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// nowMillis is a small helper so the call sites read like Node's Date.now().
func nowMillis(now func() time.Time) int64 {
	if now == nil {
		return time.Now().UnixMilli()
	}
	return now().UnixMilli()
}
