package messages

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// Retry-only copy, all byte-identical to Node:
//   - delivery.service.ts:214 `原通道已删除，无法重试`
//   - delivery.service.ts:447 `发送失败` is the adapter-failure fallback
//   - channels/group/group.adapter.ts:9 answers retry with the fan-out warning
const (
	retryOriginalChannelMissing = "原通道已删除，无法重试"
	retryGroupChannelMessage    = "群组通道由发送管道直接扇出，不应调用 adapter.send"
	deliveryFailedMessage       = "发送失败"
)

// Retry implements POST /api/messages/{id}/retry: re-run the FAILED
// MessageDelivery rows of one message IN PLACE — no new Message row, the uuid
// never changes, and successful/pending rows are untouched
// (delivery.service.ts:196-232, messages.service.ts:236-282).
//
// Row lifecycle per failed delivery:
//
//	reset to pending (status=pending, error=NULL)
//	adapter call through the shared delivery core (DeliverAll with a single
//	already-resolved target, so the disabled/unregistered/decrypt/panic
//	semantics are T3.1's, not a copy)
//	finish with status/latency_ms/error, then broadcast delivery.updated
//
// The final message status is recomputed over ALL delivery rows:
// 0 successes -> failed, all success -> success, otherwise partial.
func (s *Service) Retry(ctx context.Context, ownerID, id int64) (Detail, error) {
	row, err := s.queries.GetMessageByIDAndOwner(ctx, db.GetMessageByIDAndOwnerParams{ID: id, OwnerID: ownerID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Detail{}, newMessageNotFound()
		}
		return Detail{}, err
	}
	deliveries, err := s.queries.ListDeliveriesByMessageID(ctx, id)
	if err != nil {
		return Detail{}, err
	}

	// An email message addressed to a specific recipient cannot be retried in
	// place: the original `to` was a mailbox, not a channel selector.
	if row.ChannelType == channels.TypeEmail && row.To.Valid && row.To.String != "" && row.To.String != row.ChannelName {
		return Detail{}, newValidation("该消息发往指定邮箱，暂不支持原位重试，请使用重新发送")
	}

	failed := make([]db.MessageDelivery, 0, len(deliveries))
	for _, delivery := range deliveries {
		if delivery.Status == "failed" {
			failed = append(failed, delivery)
		}
	}
	if len(failed) == 0 {
		return Detail{}, newValidation("没有可重试的失败投递项")
	}

	user, err := s.queries.GetUserByID(ctx, ownerID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Detail{}, newUserNotFound()
		}
		return Detail{}, err
	}

	renderMode := row.RenderMode
	params := push.SendParams{
		OwnerID:                row.OwnerId,
		Username:               user.Username,
		AllowSendEmailToOthers: user.AllowSendEmailToOthers,
		AllowSaveMessage:       user.AllowSaveMessage,
		Message: channels.Message{
			Title:       truthyPointer(row.Title),
			Description: stringPointer(row.Description),
			Content:     stringPointer(row.Content),
			URL:         truthyPointer(row.Url),
			RenderMode:  normalizeRenderMode(&renderMode),
		},
		To: row.ChannelName,
	}

	contested := make(map[int64]bool)
	for _, delivery := range failed {
		channel, err := s.retryChannel(ctx, ownerID, delivery)
		if err != nil {
			return Detail{}, err
		}
		if channel == nil {
			// Node pushes a failed outcome with latency 0 and leaves the row
			// untouched, so the stored error (or its absence) survives.
			continue
		}
		claimed, err := s.queries.ResetDeliveryPending(ctx, delivery.ID)
		if err != nil {
			return Detail{}, err
		}
		if claimed == 0 {
			contested[delivery.ID] = true
			continue
		}
		status, latencyMS, failure := s.retryDelivery(ctx, *channel, params)
		if _, err := s.queries.FinishDelivery(ctx, db.FinishDeliveryParams{
			Status:    status,
			LatencyMs: sql.NullInt64{Int64: latencyMS, Valid: true},
			Error:     sql.NullString{String: stringOf(failure), Valid: failure != nil},
			ID:        delivery.ID,
		}); err != nil {
			return Detail{}, err
		}
		s.broadcastDeliveryUpdated(ownerID, delivery, status, latencyMS, failure)
	}

	all, err := s.queries.ListDeliveriesByMessageID(ctx, id)
	if err != nil {
		return Detail{}, err
	}
	succeeded := 0
	for _, delivery := range all {
		if contested[delivery.ID] && delivery.Status == "pending" {
			return s.Detail(ctx, ownerID, id)
		}
		if delivery.Status == "success" {
			succeeded++
		}
	}
	var status string
	switch {
	case succeeded == 0:
		status = "failed"
	case succeeded == len(all):
		status = "success"
	default:
		status = "partial"
	}
	if err := s.queries.SetMessageStatus(ctx, db.SetMessageStatusParams{Status: status, ID: id}); err != nil {
		return Detail{}, err
	}
	row.Status = status
	return detailViewOf(row, all), nil
}

// retryChannel resolves the channel row a failed delivery points at, scoped to
// the owner. A missing/deleted channel returns (nil, nil): Node then reports the
// row as failed without touching it.
func (s *Service) retryChannel(ctx context.Context, ownerID int64, delivery db.MessageDelivery) (*db.Channel, error) {
	if !delivery.ChannelId.Valid {
		return nil, nil
	}
	channel, err := s.queries.GetChannelByIDAndOwner(ctx, db.GetChannelByIDAndOwnerParams{
		ID:      delivery.ChannelId.Int64,
		OwnerID: ownerID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &channel, nil
}

// retryDelivery performs the single adapter call for one delivery row and
// returns the finish values. The adapter layer is the shared delivery core:
// DeliverAll over a single pre-resolved channel keeps the exact
// disabled/unregistered/decrypt/panic/latency semantics of a normal send.
//
// Group channels are the one case the core cannot express: Node's registry has a
// group adapter whose send() always returns the "fan out in the pipeline"
// warning, and its delivery core only fans out for the SEND path, never for a
// retry. Go's default registry has no group adapter (its delivery core fans the
// group out at pipeline level), so the warning is reproduced literally here.
func (s *Service) retryDelivery(ctx context.Context, channel db.Channel, params push.SendParams) (string, int64, *string) {
	if channel.Type == channels.TypeGroup {
		started := time.Now()
		latencyMS := time.Since(started).Milliseconds()
		message := retryGroupChannelMessage
		return "failed", latencyMS, &message
	}
	outcomes, _ := s.delivery.DeliverAll(ctx, []db.Channel{channel}, params)
	if len(outcomes) == 0 {
		message := deliveryFailedMessage
		return "failed", 0, &message
	}
	return outcomes[0].Status, outcomes[0].LatencyMS, outcomes[0].Error
}

// broadcastDeliveryUpdated mirrors delivery.service.ts:305/405/426 after a retry
// row change. The payload shape is realtime.DeliveryView, the same one the
// delivery core emits, so the console sees no difference between a retry and a
// first send.
func (s *Service) broadcastDeliveryUpdated(ownerID int64, row db.MessageDelivery, status string, latencyMS int64, failure *string) {
	messageID := row.MessageId
	view := realtime.DeliveryView{
		ID:          row.ID,
		MessageID:   &messageID,
		ChannelID:   int64Pointer(row.ChannelId),
		ChannelName: row.ChannelName,
		Status:      status,
		LatencyMS:   &latencyMS,
		Error:       failure,
		CreatedAt:   isoTimestamp(row.CreatedAt),
	}
	if s.broadcaster != nil {
		s.broadcaster.BroadcastTo(ownerID, realtime.EventDeliveryUpdated, view)
	}
}

// stringOf dereferences an optional string for the sql.NullString pair above.
func stringOf(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
