package auth

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Registration literals from prisma/schema.prisma (User.role/status defaults) and
// from the phone-number-free account model Node creates.
const (
	userRole   = "user"
	userStatus = "active"
)

// Register implements POST /api/auth/register (auth.service.ts register). It
// returns the created user's view; the controller discards it and answers with
// the message-only envelope `注册成功`.
func (s *Service) Register(ctx context.Context, input RegisterInput) (UserView, error) {
	if err := validateRegister(input); err != nil {
		return UserView{}, err
	}
	settings, err := s.settings(ctx)
	if err != nil {
		return UserView{}, err
	}
	if !settings.Bool("RegisterEnabled") {
		return UserView{}, newError(CodeForbidden, msgRegisterDisabled)
	}
	if err := s.checkTurnstile(ctx, settings, input.TurnstileToken); err != nil {
		return UserView{}, err
	}

	// Duplicate username is reported before any email work, matching the Node
	// order: a taken username answers 422 even when the verification code is
	// missing.
	if _, err := s.q.GetUserByUsername(ctx, input.Username); err == nil {
		return UserView{}, newError(CodeDuplicateName, msgDuplicateUsername)
	} else if !isNoRows(err) {
		return UserView{}, err
	}

	email := ""
	if input.Email != nil {
		email = *input.Email
	}
	if settings.Bool("EmailVerificationEnabled") {
		if email == "" {
			return UserView{}, newError(CodeValidationFailed, msgEmailRequired)
		}
		code := ""
		if input.VerificationCode != nil {
			code = *input.VerificationCode
		}
		if code == "" {
			return UserView{}, newError(CodeValidationFailed, msgVerificationRequired)
		}
		claimed, err := ClaimEmailCode(ctx, s.q, email, code, purposeRegister, s.nowMillis)
		if err != nil {
			return UserView{}, err
		}
		if !claimed {
			return UserView{}, newError(CodeValidationFailed, msgInvalidCode)
		}
	} else if email != "" {
		// Email verification is off, so the address is stored as-is — but it
		// still has to be free, otherwise the unique index would fail later
		// with a less helpful message.
		if _, err := s.q.GetUserByEmail(ctx, email); err == nil {
			return UserView{}, newError(CodeDuplicateName, msgDuplicateEmail)
		} else if !isNoRows(err) {
			return UserView{}, err
		}
	}

	passwordHash, err := s.cfg.HashPassword(input.Password)
	if err != nil {
		return UserView{}, err
	}
	// `displayName: input.display_name ?? input.username`: an explicit empty
	// string is kept as-is (nullish, not falsy).
	displayName := input.Username
	if input.DisplayName != nil {
		displayName = *input.DisplayName
	}
	createdAt := s.nowMillis()
	user, err := s.q.CreateUser(ctx, db.CreateUserParams{
		Username:               input.Username,
		DisplayName:            displayName,
		PasswordHash:           sql.NullString{String: passwordHash, Valid: true},
		Role:                   userRole,
		Email:                  nullableString(email),
		MustChangePassword:     false,
		AllowSendEmailToOthers: false,
		// Prisma defaults allowSaveMessage to true and the API relies on it for
		// message persistence, so the column is written explicitly.
		AllowSaveMessage: true,
		CreatedAt:        createdAt,
	})
	if err != nil {
		if isUniqueViolation(err) {
			// A soft-deleted account still owns its username/email in the
			// unique index (Q-06), so this is the branch that answers the
			// second registration attempt instead of a 500.
			return UserView{}, newError(CodeDuplicateName, msgDuplicateAny)
		}
		return UserView{}, err
	}

	if email != "" {
		if err := s.ensureEmailChannel(ctx, user.ID, email); err != nil {
			return UserView{}, err
		}
	}
	return toView(user), nil
}

// ensureEmailChannel is the register-time email-channel bootstrap
// (channels.service.ts syncEmailChannel, reached through ensureEmailChannel):
//
//	const channel = await prisma.channel.findFirst({ where: { ownerId, type: 'email' } });
//	if (!channel) create({ ownerId, name: 'email', type: 'email', enabled: true,
//	  config: JSON.stringify({ account_id: email }) });
//	else update({ config: JSON.stringify({ ...parsed, account_id: email ?? '' }),
//	  enabled: Boolean(email) });
//
// Register always passes a non-empty email here, so `enabled` is true on this
// path. One deliberate divergence: JavaScript preserves the parsed object's key
// order, Go's encoding/json sorts keys. The bytes only matter to the channels
// module, which decodes the object, and auth endpoints never expose them.
// docs/qa-evidence/go-migration/t3.2-run.txt records the note.
func (s *Service) ensureEmailChannel(ctx context.Context, ownerID int64, email string) error {
	channel, err := s.q.GetChannelByOwnerAndType(ctx, db.GetChannelByOwnerAndTypeParams{OwnerID: ownerID, Type: "email"})
	if err == nil {
		return s.q.UpdateChannelEmailSync(ctx, db.UpdateChannelEmailSyncParams{
			Config:  mergeChannelAccountID(channel.Config, email),
			Enabled: email != "",
			ID:      channel.ID,
		})
	}
	if !isNoRows(err) {
		return err
	}
	_, err = s.q.CreateChannel(ctx, db.CreateChannelParams{
		OwnerID:   ownerID,
		Name:      "email",
		Type:      "email",
		Enabled:   true,
		Config:    emailChannelConfig(email),
		CreatedAt: s.nowMillis(),
	})
	return err
}

// emailChannelConfig renders {"account_id": email} the way JSON.stringify does
// for a single-key object: no spaces, no HTML escaping.
func emailChannelConfig(email string) string {
	return `{"account_id":` + quoteJSON(email) + `}`
}

// mergeChannelAccountID parses the stored config, sets account_id and
// re-encodes it. A malformed document falls back to {}, the same recovery
// Node's try/catch performs around JSON.parse.
func mergeChannelAccountID(config, email string) string {
	parsed := map[string]any{}
	if err := json.Unmarshal([]byte(config), &parsed); err != nil || parsed == nil {
		parsed = map[string]any{}
	}
	parsed["account_id"] = email
	encoded, err := json.Marshal(parsed)
	if err != nil {
		return emailChannelConfig(email)
	}
	return string(encoded)
}

// quoteJSON encodes value as a JSON string literal (JSON.stringify for strings).
func quoteJSON(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return `""`
	}
	return string(encoded)
}
