package messages

import (
	"context"
	"database/sql"
	"errors"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// SendOutcome is the endpoint result: the envelope renders
// {success: status !== "failed", message, data:{uuid,status}} — exactly
// messages.controller.ts:44-52 and :92-100.
type SendOutcome struct {
	UUID    string
	Status  string
	Message string
}

// Send implements POST /api/messages: validate like ZodValidationPipe then hand
// the payload to the shared delivery core.
//
// The delivery core (not this package) decides persistence (user permission ×
// MessagePersistenceEnabled), resolves the channel selector, fans out serially,
// writes the Message/MessageDelivery rows, aggregates the status and broadcasts
// message.created / delivery.updated. Reimplementing any of that here would drift
// from T3.1.
func (s *Service) Send(ctx context.Context, actor Actor, input SendInput) (SendOutcome, error) {
	if err := ValidateSend(input); err != nil {
		return SendOutcome{}, err
	}
	return s.send(ctx, actor, input, nil)
}

// send is the shared body of Send and Resend. Resend deliberately skips Zod:
// Node's resend() calls the service directly, so a stored message whose fields
// would fail today's schema is re-sendable.
func (s *Service) send(ctx context.Context, actor Actor, input SendInput, pinned *db.Channel) (SendOutcome, error) {
	outcome, err := s.push.SendSelected(ctx, push.SendParams{
		OwnerID:                actor.ID,
		Username:               actor.Username,
		AllowSendEmailToOthers: actor.AllowSendEmailToOthers,
		AllowSaveMessage:       actor.AllowSaveMessage,
		Message: channels.Message{
			Title:       truthyPointer(nullString(input.Title)),
			Description: input.Description,
			Content:     input.Content,
			URL:         truthyPointer(nullString(input.URL)),
			RenderMode:  normalizeRenderMode(input.RenderMode),
		},
		To:    input.Channel,
		Async: input.Async != nil && *input.Async,
	}, pinned, trimOr(input.To, ""), pinned != nil)
	if err != nil {
		return SendOutcome{}, convertPushError(err)
	}
	return SendOutcome{UUID: outcome.UUID, Status: outcome.Status, Message: outcome.Message}, nil
}

// Resend implements POST /api/messages/{id}/resend: it re-sends a stored
// message as a NEW Message row (new uuid), unlike Retry which re-runs the
// existing delivery rows in place.
//
// Field mapping is Node's (messages.service.ts:150-173): title/url only when
// truthy, description/content when the column is non-NULL (an empty string is
// preserved), and `to` only when it differs from the channel name.
func (s *Service) Resend(ctx context.Context, ownerID, id int64) (SendOutcome, error) {
	row, err := s.queries.GetMessageByIDAndOwner(ctx, db.GetMessageByIDAndOwnerParams{ID: id, OwnerID: ownerID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SendOutcome{}, newMessageNotFound()
		}
		return SendOutcome{}, err
	}
	user, err := s.queries.GetUserByID(ctx, ownerID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SendOutcome{}, newUserNotFound()
		}
		return SendOutcome{}, err
	}

	input := SendInput{
		Channel:     row.ChannelName,
		Title:       truthyPointer(row.Title),
		Description: stringPointer(row.Description),
		Content:     stringPointer(row.Content),
		URL:         truthyPointer(row.Url),
		RenderMode:  &row.RenderMode,
	}
	if row.To.Valid && row.To.String != "" && row.To.String != row.ChannelName {
		override := row.To.String
		input.To = &override
	}
	var pinned *db.Channel
	if input.To == nil || (row.ChannelType == channels.TypeEmail && push.IsRecipient(*input.To)) {
		channel, err := s.queries.GetChannelByIDAndOwner(ctx, db.GetChannelByIDAndOwnerParams{ID: row.ChannelId.Int64, OwnerID: ownerID})
		if !row.ChannelId.Valid || errors.Is(err, sql.ErrNoRows) {
			return SendOutcome{}, &Error{Code: push.CodeChannelNotFound, Message: "原通道已删除，无法重新发送", Status: 404}
		}
		if err != nil {
			return SendOutcome{}, err
		}
		input.Channel = channel.Name
		pinned = &channel
	}
	return s.send(ctx, Actor{
		ID:                     user.ID,
		Username:               user.Username,
		Role:                   user.Role,
		AllowSendEmailToOthers: user.AllowSendEmailToOthers,
		AllowSaveMessage:       user.AllowSaveMessage,
	}, input, pinned)
}

// nullString lifts an optional input string into the sql.NullString shape the
// view helpers use, so truthiness rules stay in one place.
func nullString(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *value, Valid: true}
}
