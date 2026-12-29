package webhooks

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// TriggerResult is the trigger's own response object, which the Node controller
// returns unwrapped (the envelope interceptor passes any object carrying
// `success` through untouched):
//
//	{ success: outcome.status !== 'failed', message: outcome.message,
//	  data: { uuid: outcome.uuid } }
type TriggerResult struct {
	Success bool        `json:"success"`
	Message string      `json:"message"`
	Data    TriggerData `json:"data"`
}

// TriggerData carries the message uuid (or the literal "unsaved" when the owner
// is not allowed to persist messages).
type TriggerData struct {
	UUID string `json:"uuid"`
}

// Trigger mirrors webhooks.service.ts trigger(link, payload). The lookup is by
// the 32 hex character link, not by the user-facing name.
//
// Order (each step is a distinct contract answer):
//
//	webhook missing            -> 404 WEBHOOK_NOT_FOUND  "Webhook 不存在"
//	webhook disabled           -> 403 WEBHOOK_DISABLED   "Webhook 已被禁用"
//	target channel missing     -> 404 CHANNEL_NOT_FOUND  "无效的渠道名称：<name>"
//	owner soft-deleted         -> 404 USER_NOT_FOUND     "用户不存在"
//	delivery failure per target-> 200 with success:false and the first error
//
// There is deliberately no access-token check: the user/channel token gate is
// part of push.Service.Push, and the Node trigger calls DeliveryService.send
// directly. It is therefore possible to trigger a webhook whose target channel
// has an access token set; the token still protects the /push routes.
func (s *Service) Trigger(ctx context.Context, link string, payload any) (TriggerResult, error) {
	row, err := s.q.GetWebhookByLink(ctx, link)
	if isNoRows(err) {
		return TriggerResult{}, webhookNotFound()
	}
	if err != nil {
		return TriggerResult{}, err
	}
	if !row.Enabled {
		return TriggerResult{}, webhookDisabled()
	}

	// assertTargetChannel only proves the channel still exists for this owner;
	// disabled channels are rejected later by resolveTargets inside delivery.
	if _, err := s.assertTargetChannel(ctx, row.OwnerId, row.TargetChannel); err != nil {
		return TriggerResult{}, err
	}

	vars := ExtractVars(payload, parseExtractRule(row.ExtractRule))
	message := ConstructMessage(parseConstructRule(row.ConstructRule), vars)

	owner, err := s.q.GetActiveUserByID(ctx, row.OwnerId)
	if isNoRows(err) {
		return TriggerResult{}, userNotFound()
	}
	if err != nil {
		return TriggerResult{}, err
	}
	if s.delivery == nil {
		return TriggerResult{}, newError("INTERNAL_ERROR", "服务器内部错误")
	}

	outcome, err := s.delivery.Send(ctx, push.SendParams{
		OwnerID:                owner.ID,
		Username:               owner.Username,
		AllowSendEmailToOthers: owner.AllowSendEmailToOthers,
		AllowSaveMessage:       owner.AllowSaveMessage,
		Message:                message,
		To:                     row.TargetChannel,
		Async:                  false,
	})
	if err != nil {
		return TriggerResult{}, triggerError(err)
	}
	return TriggerResult{
		Success: outcome.Status != push.StatusFailed,
		Message: outcome.Message,
		Data:    TriggerData{UUID: outcome.UUID},
	}, nil
}

// triggerError keeps push's contract codes (CHANNEL_NOT_FOUND, CHANNEL_DISABLED,
// ASYNC_NOT_ALLOWED, ...) while converting them into this module's error type,
// so the HTTP layer's code->status mapping applies unchanged. A non-business
// error is returned as-is and becomes the router's 500.
func triggerError(err error) error {
	if pushErr, ok := push.AsError(err); ok {
		return newError(pushErr.Code, pushErr.Message)
	}
	return err
}

// parseConstructRule decodes the stored construct rule into the four template
// fields. Unknown keys and non-string values are ignored, mirroring the Zod
// object schema that stripped them at write time.
func parseConstructRule(raw string) ConstructRule {
	decoded := parseRuleObject(raw)
	var rule ConstructRule
	for key, value := range decoded {
		text, ok := value.(string)
		if !ok {
			continue
		}
		filled := text
		switch key {
		case "title":
			rule.Title = &filled
		case "description":
			rule.Description = &filled
		case "content":
			rule.Content = &filled
		case "url":
			rule.URL = &filled
		}
	}
	return rule
}

// WebhookRow is the database row shape the trigger works with. It exists only to
// document the column the module reads; the queries return db.Webhook.
type WebhookRow = db.Webhook
