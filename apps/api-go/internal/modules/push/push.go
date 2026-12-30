package push

// Push service: the three delivery endpoints (GET /push/{username},
// POST /push/{username}, POST /api/v1/push/{username}).
//
// This is the Go counterpart of apps/api/src/modules/push/push.service.ts and
// the order of the checks below is load-bearing — Node validates in this
// sequence and each step short-circuits:
//
//  1. user exists (404 USER_NOT_FOUND) and is not disabled (403 USER_DISABLED)
//  2. async without persistence permission -> 422 ASYNC_NOT_ALLOWED
//  3. field aliases: description ?? short, content ?? desp, to ?? openid
//  4. channel name: explicit channel -> user default -> "email"
//  5. the channel must exist when no `to` selector was supplied (404)
//  6. token scheme: required when the user or the channel has a token
//     (401 TOKEN_REQUIRED / 401 INVALID_TOKEN)
//  7. render mode normalization
//  8. D-08 recipient mode for the email channel: permission gate (403) and the
//     emailToOthers bucket (429), both BEFORE handing anything to an adapter
//  9. delivery core (delivery.go)
//
// Everything HTTP-shaped (envelope, status code, query/body merging) lives in
// internal/http/handlers_push.go; this package returns *Error values that
// carry exactly the code/message/status Node produces.

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"log/slog"
	"regexp"
	"strings"
	"sync"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// emailRecipientPattern is the D-08 test Node applies to `to`:
// /^[^@\s]+@[^@\s]+\.[^@\s]+$/ (push.service.ts:56). A match turns `to` into a
// recipient override instead of a channel selector.
var emailRecipientPattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// defaultChannelName is the fallback when neither the request nor the user
// profile names a channel.
const defaultChannelName = "email"

// disabledUserStatus is User.status for a banned account.
const disabledUserStatus = "disabled"

// Params is the coerced push input, mirroring `coerce()` in push.controller.ts.
//
// Every field is a pointer because Node distinguishes "absent" from "empty":
// `description ?? short` falls back on null/undefined only, while `title ? ...`
// and `channel?.trim() || ...` use truthiness. A plain string would collapse
// those two cases and change the stored Message row.
type Params struct {
	Title       *string
	Description *string
	Short       *string
	Content     *string
	Desp        *string
	URL         *string
	Channel     *string
	Token       *string
	To          *string
	Openid      *string
	Async       *string
	RenderMode  *string

	// Bearer is the raw Authorization header value (scheme + credentials), used
	// only when no token field was supplied. Node: `token: raw.token || bearer`.
	Bearer string
}

// Result is the endpoint outcome; the HTTP layer turns it into
// {success, message, data:{uuid}}.
type Result struct {
	UUID    string
	Success bool
	Message string
}

// Config wires the collaborators that must not be imported directly.
//
// Decrypt is internal/http's Decrypt (T2.3 AES-256-GCM). ConsumeEmailOthers is
// internal/http's ConsumeRateLimit bound to RateLimitClassEmailToOthers and the
// "user:<id>" key; it is injected as a closure because internal/http imports
// this package for its handlers, so importing it back would be a cycle.
//
// Registry and Hub are optional: production leaves them nil to get the default
// adapter set (all 16 channel types, builtin senders plus stage-4 stubs) and the
// process-wide realtime hub, while tests inject their own.
type Config struct {
	Async              *sync.WaitGroup
	Decrypt            Decrypter
	ConsumeEmailOthers func(userID int64) (retryAfterSeconds int, limited bool)
	Registry           channels.Registry
	Hub                *realtime.Hub
}

// Service implements the push endpoints.
type Service struct {
	queries  db.Querier
	delivery *DeliveryService
	decrypt  Decrypter
	consume  func(userID int64) (int, bool)
}

// New builds the push service with the default adapter registry (all 16 channel
// types) and the process-wide realtime hub, unless Config overrides them.
func New(database *sql.DB, cfg Config) *Service {
	queries := db.ForDB(database)
	registry := cfg.Registry
	if registry == nil {
		registry = DefaultRegistry(queries)
	}
	delivery := NewDelivery(database, registry, cfg.Decrypt)
	delivery.WithHub(cfg.Hub)
	if cfg.Async != nil {
		delivery.async = cfg.Async
	}
	return &Service{
		queries:  queries,
		delivery: delivery,
		decrypt:  cfg.Decrypt,
		consume:  cfg.ConsumeEmailOthers,
	}
}

// WithDelivery replaces the delivery core (tests inject a private hub or a fake
// registry).
func (s *Service) WithDelivery(delivery *DeliveryService) *Service {
	if delivery != nil {
		s.delivery = delivery
	}
	return s
}

// Delivery exposes the core so other modules (messages, webhooks) can reuse it
// through the same configured instance.
func (s *Service) Delivery() *DeliveryService { return s.delivery }

// Push runs one push request for the given username.
func (s *Service) Push(ctx context.Context, username string, params Params) (Result, error) {
	user, err := s.queries.GetUserByUsername(ctx, username)
	if err != nil {
		if IsNoRows(err) {
			return Result{}, newUserNotFound()
		}
		return Result{}, newInternal()
	}
	if user.Status == disabledUserStatus {
		return Result{}, newUserDisabled()
	}

	// 2. async is only allowed for users who may persist messages.
	isAsync := params.Async != nil && *params.Async == "true"
	if isAsync {
		persist, err := s.delivery.CanPersist(ctx, user.AllowSaveMessage)
		if err != nil {
			return Result{}, err
		}
		if !persist {
			return Result{}, newAsyncNotAllowed()
		}
	}

	// 3. aliases, nullish (not truthiness) fallbacks.
	description := pick(params.Description, params.Short)
	content := pick(params.Content, params.Desp)
	to := ""
	switch {
	case params.To != nil:
		to = *params.To
	case params.Openid != nil:
		to = *params.Openid
	}

	// 4. channel name resolution.
	channelName := ""
	if params.Channel != nil {
		channelName = strings.TrimSpace(*params.Channel)
	}
	if channelName == "" && user.DefaultChannel.Valid {
		channelName = user.DefaultChannel.String
	}
	if channelName == "" {
		channelName = defaultChannelName
	}

	// 5. the named channel must exist unless `to` selects targets itself.
	channelRow, err := s.lookupChannel(ctx, user.ID, channelName)
	if err != nil {
		return Result{}, err
	}
	if channelRow == nil && to == "" {
		return Result{}, newChannelNotFound(channelName)
	}

	// 6. token scheme: required when either dimension has a token set.
	if err := s.checkToken(user, channelRow, params); err != nil {
		return Result{}, err
	}

	// 7. render mode.
	renderMode := channels.RenderMarkdown
	if params.RenderMode != nil {
		switch *params.RenderMode {
		case channels.RenderCode, channels.RenderRaw:
			renderMode = *params.RenderMode
		}
	}

	outcome, err := s.SendSelected(ctx, SendParams{
		OwnerID:                user.ID,
		Username:               user.Username,
		AllowSendEmailToOthers: user.AllowSendEmailToOthers,
		AllowSaveMessage:       user.AllowSaveMessage,
		Message: channels.Message{
			Title:       truthy(params.Title),
			Description: description,
			Content:     content,
			URL:         truthy(params.URL),
			RenderMode:  renderMode,
		},
		To:    channelName,
		Async: isAsync,
	}, channelRow, to, false)
	if err != nil {
		return Result{}, err
	}
	return Result{UUID: outcome.UUID, Success: outcome.Status != StatusFailed, Message: outcome.Message}, nil
}

// IsRecipient distinguishes a mailbox override from a channel selector.
func IsRecipient(to string) bool {
	return emailRecipientPattern.MatchString(strings.TrimSpace(to))
}

// SendSelected applies the same permission and sender quota to push, console and resend.
func (s *Service) SendSelected(ctx context.Context, params SendParams, channel *db.Channel, to string, pinned bool) (SendOutcome, error) {
	if IsRecipient(to) {
		if channel == nil {
			var err error
			channel, err = s.lookupChannel(ctx, params.OwnerID, params.To)
			if err != nil {
				return SendOutcome{}, err
			}
		}
		if channel != nil && channel.Type == channels.TypeEmail {
			address := strings.TrimSpace(to)
			bound := strings.TrimSpace(DecryptConfig(s.decrypt, channel.Config)["account_id"])
			audit := slog.With("sender_id", params.OwnerID, "channel_id", channel.ID, "to_others", address != bound)
			if address != bound {
				if !params.AllowSendEmailToOthers {
					audit.Warn("email denied by permission")
					return SendOutcome{}, newForbidden()
				}
				if s.consume != nil {
					if retry, limited := s.consume(params.OwnerID); limited {
						audit.Warn("email rate limited")
						return SendOutcome{}, newRateLimited(retry)
					}
				}
			}
			params.OverrideTo = &address
			params.pinned = channel
			result, err := s.delivery.Send(ctx, params)
			audit.Info("email delivery", "status", result.Status, "error", err != nil)
			return result, err
		}
	}
	if pinned {
		params.pinned = channel
	} else if to != "" {
		params.To = to
	}
	return s.delivery.Send(ctx, params)
}

// lookupChannel finds the owner's channel by name, returning (nil, nil) when it
// does not exist (Node's findFirst) and an internal error only for real
// database failures.
func (s *Service) lookupChannel(ctx context.Context, ownerID int64, name string) (*db.Channel, error) {
	channel, err := s.queries.GetChannelByOwnerAndName(ctx, db.GetChannelByOwnerAndNameParams{
		OwnerID: ownerID,
		Name:    name,
	})
	if err != nil {
		if IsNoRows(err) {
			return nil, nil
		}
		return nil, newInternal()
	}
	return &channel, nil
}

// checkToken implements the two-level token scheme.
//
// Node (push.service.ts:19-22):
//
//	required = Boolean(userToken || channelToken)
//	provided = input.token?.trim() || ''
//	required && !provided            -> TOKEN_REQUIRED
//	provided != userToken && != channelToken -> INVALID_TOKEN
//
// Tokens are stored encrypted and decrypted per request; a token that fails to
// decrypt is treated as absent, exactly like Node's `decrypt() ?? null`.
func (s *Service) checkToken(user db.User, channelRow *db.Channel, params Params) error {
	userToken := s.decryptToken(user.AccessToken)
	var channelToken *string
	if channelRow != nil {
		channelToken = s.decryptToken(channelRow.AccessToken)
	}
	if userToken == nil && channelToken == nil {
		return nil
	}

	provided := ""
	if params.Token != nil && *params.Token != "" {
		provided = strings.TrimSpace(*params.Token)
	} else if params.Bearer != "" {
		provided = strings.TrimSpace(bearerCredentials(params.Bearer))
	}
	if provided == "" {
		return newTokenRequired()
	}
	if matchesToken(provided, userToken) || matchesToken(provided, channelToken) {
		return nil
	}
	return newInvalidToken()
}

// decryptToken decrypts an AccessToken column value, returning nil when the
// column is NULL or the ciphertext cannot be decrypted.
func (s *Service) decryptToken(value sql.NullString) *string {
	if !value.Valid || value.String == "" || s.decrypt == nil {
		return nil
	}
	plain, err := s.decrypt(value.String)
	if err != nil {
		return nil
	}
	return &plain
}

// matchesToken compares in constant time; nil never matches.
func matchesToken(provided string, candidate *string) bool {
	if candidate == nil {
		return false
	}
	if len(provided) != len(*candidate) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(*candidate)) == 1
}

// bearerCredentials extracts the credentials from an Authorization header,
// mirroring Node's /^Bearer\s+(.+)$/i (RFC 7235 makes the scheme
// case-insensitive, and Node accepts `bearer <token>`). Returns "" when the
// header does not use the Bearer scheme.
func bearerCredentials(header string) string {
	trimmed := strings.TrimSpace(header)
	space := strings.IndexAny(trimmed, " \t")
	if space < 0 {
		return ""
	}
	if !strings.EqualFold(trimmed[:space], "Bearer") {
		return ""
	}
	return strings.TrimSpace(trimmed[space+1:])
}

// pick returns the first non-nil value (Node's `??`).
func pick(primary, fallback *string) *string {
	if primary != nil {
		return primary
	}
	return fallback
}

// truthy keeps a value only when it is non-empty, matching Node's
// `input.title ? ... : undefined` (and the same test for url).
func truthy(value *string) *string {
	if value == nil || *value == "" {
		return nil
	}
	return value
}
