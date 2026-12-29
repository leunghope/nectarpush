package me

import (
	"context"
	"encoding/json"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// UpdateInput mirrors MeUpdateInput in me.service.ts. Every field is optional.
// The generated request struct decodes an absent key and an explicit null to the
// same nil. The HTTP layer separately flags explicit default_channel resets.
type UpdateInput struct {
	ClearDefaultChannel bool
	Username            *string
	DisplayName         *string
	OldPassword         *string
	Password            *string
	DefaultChannel      *string
	Email               *string
	EmailCode           *string
}

// Update implements PATCH /api/me (me.service.ts update).
//
// Unlike the password-reset flow this never touches sessionsRevokedAt and never
// re-issues the session cookie: the session cookie only carries the user id and
// its expiry, the actor is re-read from the database on every request, so the
// existing cookie keeps working and the mustChangePassword gate lifts by itself
// once mustChangePassword is cleared. apps/api/test/contract.e2e.spec.ts logs in
// again after the change out of caution, not because the old cookie is dead;
// docs/qa-evidence/go-migration/t3.7-run.txt records the measured behaviour.
func (s *Service) Update(ctx context.Context, userID int64, input UpdateInput) (UserView, error) {
	if err := ValidateUpdate(input); err != nil {
		return UserView{}, err
	}
	row, err := s.activeUser(ctx, userID)
	if err != nil {
		return UserView{}, err
	}

	params := db.UpdateMeProfileParams{ID: userID}

	// `if (input.username && input.username !== row.username)`: an empty
	// username is falsy in Node and never reaches the uniqueness check (Zod
	// rejects it one layer earlier anyway).
	if input.Username != nil && *input.Username != "" && *input.Username != row.Username {
		_, err := s.q.GetUserByUsernameExcludingID(ctx, db.GetUserByUsernameExcludingIDParams{
			Username: *input.Username,
			ID:       userID,
		})
		if err == nil {
			return UserView{}, newError(CodeDuplicateName, msgDuplicateName)
		}
		if !isNoRows(err) {
			return UserView{}, err
		}
		params.SetUsername = true
		params.Username = *input.Username
	}

	if input.DisplayName != nil {
		params.SetDisplayName = true
		params.DisplayName = *input.DisplayName
	}

	if input.DefaultChannel != nil || input.ClearDefaultChannel {
		params.SetDefaultChannel = true
		params.DefaultChannel = nullString(input.DefaultChannel)
	}

	// Email change (FR-007): normalize, enforce uniqueness, and require a
	// mailbox code whenever SMTP is configured. Decoupled from
	// EmailVerificationEnabled, which only governs registration mail.
	nextEmail := normalizeEmail(input.Email)
	emailChanged := input.Email != nil && !emailMatches(nextEmail, row.Email)
	if emailChanged {
		if nextEmail != nil {
			// Node checks `findFirst({email, id: {not: user.id}})` with no
			// deletedAt filter: a soft-deleted account keeps its address
			// reserved, and GetUserByEmailExcludingID mirrors that.
			_, err := s.q.GetUserByEmailExcludingID(ctx, db.GetUserByEmailExcludingIDParams{
				Email: *nextEmail,
				ID:    userID,
			})
			if err == nil {
				return UserView{}, newError(CodeDuplicateName, msgEmailTaken)
			}
			if !isNoRows(err) {
				return UserView{}, err
			}
			settings, err := s.settings(ctx)
			if err != nil {
				return UserView{}, err
			}
			if smtpReady(settings) {
				if input.EmailCode == nil || *input.EmailCode == "" {
					return UserView{}, newError(CodeValidationFailed, msgEmailCodeRequired)
				}
				if err := s.consumeEmailCode(ctx, *nextEmail, *input.EmailCode, purposeChangeEmail); err != nil {
					return UserView{}, err
				}
			}
		}
		params.SetEmail = true
		params.Email = nullString(nextEmail)
	}

	// `if (input.password)`: an empty password is falsy and leaves the password
	// alone. OAuth-only accounts have no hash yet and may set one without an old
	// password; every later change requires it.
	if input.Password != nil && *input.Password != "" {
		if row.PasswordHash.Valid && row.PasswordHash.String != "" {
			wrong := input.OldPassword == nil || *input.OldPassword == ""
			if !wrong {
				matches, verifyErr := s.cfg.VerifyPassword(*input.OldPassword, row.PasswordHash.String)
				wrong = verifyErr != nil || !matches
			}
			if wrong {
				return UserView{}, newError(CodeValidationFailed, msgOldPasswordWrong)
			}
		}
		hash, err := s.cfg.HashPassword(*input.Password)
		if err != nil {
			return UserView{}, err
		}
		params.SetPasswordHash = true
		params.PasswordHash = hash
		params.SetMustChangePassword = true
		params.MustChangePassword = false
	}

	updated, err := s.q.UpdateMeProfile(ctx, params)
	if err != nil {
		return UserView{}, err
	}
	if emailChanged {
		if err := s.syncEmailChannel(ctx, userID, nextEmail); err != nil {
			return UserView{}, err
		}
	}
	return toUserView(updated), nil
}

// syncEmailChannel mirrors ChannelsService.syncEmailChannel: keep the owner's
// single `email` channel in step with the account address — create it on first
// use, re-point account_id afterwards and disable it when the address is cleared
// (the account then has no mailbox to deliver to).
//
// The stored config is JSON and the channel module owns its schema, but the two
// modules must agree on the shape, so the write lives here as the Node service
// does it: `{...config, account_id}`. Go marshals map keys in sorted order, so
// the produced string can differ from JSON.stringify in key order only.
func (s *Service) syncEmailChannel(ctx context.Context, ownerID int64, email *string) error {
	existing, err := s.q.GetChannelByOwnerAndType(ctx, db.GetChannelByOwnerAndTypeParams{
		OwnerID: ownerID,
		Type:    "email",
	})
	if err != nil && !isNoRows(err) {
		return err
	}
	if isNoRows(err) {
		if email == nil {
			return nil
		}
		config, err := json.Marshal(map[string]any{"account_id": *email})
		if err != nil {
			return err
		}
		_, err = s.q.CreateChannel(ctx, db.CreateChannelParams{
			OwnerID:   ownerID,
			Name:      "email",
			Type:      "email",
			Enabled:   true,
			Config:    string(config),
			CreatedAt: s.nowMillis(),
		})
		return err
	}

	config := map[string]any{}
	if err := json.Unmarshal([]byte(existing.Config), &config); err != nil || config == nil {
		config = map[string]any{}
	}
	if email == nil {
		config["account_id"] = ""
	} else {
		config["account_id"] = *email
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return s.q.UpdateChannelEmailSync(ctx, db.UpdateChannelEmailSyncParams{
		Config:  string(encoded),
		Enabled: email != nil,
		ID:      existing.ID,
	})
}
