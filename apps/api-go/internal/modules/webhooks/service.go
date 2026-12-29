package webhooks

import (
	"context"
	"encoding/json"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// CreateInput is the validated POST /api/webhooks body. The Zod-required fields
// arrive as values; enabled keeps its pointer so `enabled: false` survives.
type CreateInput struct {
	Name          string
	TargetChannel string
	Enabled       *bool
	ExtractRule   map[string]string
	ConstructRule ConstructRule
}

// UpdateInput is the validated PATCH /api/webhooks/{id} body. Nil pointers mean
// "field absent", which the service turns into "leave the column alone";
// status_only short-circuits to the enabled-only branch Node implements.
type UpdateInput struct {
	StatusOnly    bool
	Name          *string
	TargetChannel *string
	Enabled       *bool
	ExtractRule   *map[string]string
	ConstructRule *ConstructRule
}

// List mirrors webhooks.service.ts list(): keyword is a substring match on the
// name, ordered by id ascending, with the synthetic single-page meta object.
func (s *Service) List(ctx context.Context, ownerID int64, keyword string) (ListData, error) {
	rows, err := s.q.ListWebhooksByOwner(ctx, db.ListWebhooksByOwnerParams{OwnerID: ownerID, Keyword: keyword})
	if err != nil {
		return ListData{}, err
	}
	options, err := s.optionsFor(ctx)
	if err != nil {
		return ListData{}, err
	}
	base := s.triggerBase(options)
	items := make([]View, 0, len(rows))
	for _, row := range rows {
		items = append(items, s.toViewWithBase(row, base))
	}
	return ListData{Items: items, Page: pageMeta(len(items))}, nil
}

// Create mirrors webhooks.service.ts create(). The order is load-bearing: the
// target channel is asserted BEFORE the duplicate-name check, so a body with
// both problems reports the channel error.
func (s *Service) Create(ctx context.Context, ownerID int64, input CreateInput) (View, error) {
	if _, err := s.assertTargetChannel(ctx, ownerID, input.TargetChannel); err != nil {
		return View{}, err
	}
	if _, err := s.q.GetWebhookByOwnerAndName(ctx, db.GetWebhookByOwnerAndNameParams{OwnerID: ownerID, Name: input.Name}); err == nil {
		return View{}, duplicateName()
	} else if !isNoRows(err) {
		return View{}, err
	}

	link, err := randomToken()
	if err != nil {
		return View{}, err
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	extractRule, err := marshalExtractRule(input.ExtractRule)
	if err != nil {
		return View{}, err
	}
	constructRule, err := marshalConstructRule(input.ConstructRule)
	if err != nil {
		return View{}, err
	}

	row, err := s.q.CreateWebhook(ctx, db.CreateWebhookParams{
		OwnerID:       ownerID,
		Name:          input.Name,
		Link:          link,
		TargetChannel: input.TargetChannel,
		Enabled:       enabled,
		ExtractRule:   extractRule,
		ConstructRule: constructRule,
		CreatedAt:     s.now(),
	})
	if err != nil {
		return View{}, err
	}
	return s.toView(ctx, row)
}

// Get mirrors webhooks.service.ts get(): a row owned by somebody else is a 404,
// not a 403, because the query is scoped by owner.
func (s *Service) Get(ctx context.Context, ownerID, id int64) (View, error) {
	row, err := s.q.GetWebhookByIDAndOwner(ctx, db.GetWebhookByIDAndOwnerParams{ID: id, OwnerID: ownerID})
	if isNoRows(err) {
		return View{}, webhookNotFound()
	}
	if err != nil {
		return View{}, err
	}
	return s.toView(ctx, row)
}

// Update mirrors webhooks.service.ts update():
//
//   - status_only writes the enabled flag and nothing else;
//   - otherwise each present, changed field becomes a column update, with the
//     duplicate-name check running before the target-channel assertion
//     (the reverse of create).
func (s *Service) Update(ctx context.Context, ownerID, id int64, input UpdateInput) (View, error) {
	row, err := s.q.GetWebhookByIDAndOwner(ctx, db.GetWebhookByIDAndOwnerParams{ID: id, OwnerID: ownerID})
	if isNoRows(err) {
		return View{}, webhookNotFound()
	}
	if err != nil {
		return View{}, err
	}

	if input.StatusOnly {
		enabled := row.Enabled
		if input.Enabled != nil {
			enabled = *input.Enabled
		}
		updated, err := s.q.UpdateWebhook(ctx, db.UpdateWebhookParams{
			SetEnabled:    true,
			Enabled:       enabled,
			Name:          row.Name,
			TargetChannel: row.TargetChannel,
			ExtractRule:   row.ExtractRule,
			ConstructRule: row.ConstructRule,
			ID:            id,
		})
		if err != nil {
			return View{}, err
		}
		return s.toView(ctx, updated)
	}

	params := db.UpdateWebhookParams{
		Name:          row.Name,
		TargetChannel: row.TargetChannel,
		Enabled:       row.Enabled,
		ExtractRule:   row.ExtractRule,
		ConstructRule: row.ConstructRule,
		ID:            id,
	}
	if input.Name != nil && *input.Name != row.Name {
		if _, err := s.q.GetWebhookByOwnerAndName(ctx, db.GetWebhookByOwnerAndNameParams{OwnerID: ownerID, Name: *input.Name}); err == nil {
			return View{}, duplicateName()
		} else if !isNoRows(err) {
			return View{}, err
		}
		params.SetName = true
		params.Name = *input.Name
	}
	if input.TargetChannel != nil {
		if _, err := s.assertTargetChannel(ctx, ownerID, *input.TargetChannel); err != nil {
			return View{}, err
		}
		params.SetTargetChannel = true
		params.TargetChannel = *input.TargetChannel
	}
	if input.Enabled != nil {
		params.SetEnabled = true
		params.Enabled = *input.Enabled
	}
	if input.ExtractRule != nil {
		params.SetExtractRule = true
		if params.ExtractRule, err = marshalExtractRule(*input.ExtractRule); err != nil {
			return View{}, err
		}
	}
	if input.ConstructRule != nil {
		params.SetConstructRule = true
		if params.ConstructRule, err = marshalConstructRule(*input.ConstructRule); err != nil {
			return View{}, err
		}
	}

	updated, err := s.q.UpdateWebhook(ctx, params)
	if err != nil {
		return View{}, err
	}
	return s.toView(ctx, updated)
}

// Remove mirrors webhooks.service.ts remove(). The controller answers
// `{message:'Webhook 已删除'}` itself, so this method returns no payload.
func (s *Service) Remove(ctx context.Context, ownerID, id int64) error {
	if _, err := s.q.GetWebhookByIDAndOwner(ctx, db.GetWebhookByIDAndOwnerParams{ID: id, OwnerID: ownerID}); isNoRows(err) {
		return webhookNotFound()
	} else if err != nil {
		return err
	}
	return s.q.DeleteWebhook(ctx, id)
}

// assertTargetChannel mirrors webhooks.service.ts assertTargetChannel: the name
// must resolve to a channel of the same owner. It deliberately does NOT check
// `enabled` — a disabled channel is reported by the delivery layer as
// CHANNEL_DISABLED 403 "渠道 <name> 已被禁用", which is what Node produces.
func (s *Service) assertTargetChannel(ctx context.Context, ownerID int64, name string) (db.Channel, error) {
	channel, err := s.q.GetChannelByOwnerAndName(ctx, db.GetChannelByOwnerAndNameParams{OwnerID: ownerID, Name: name})
	if isNoRows(err) {
		return db.Channel{}, channelNotFound(name)
	}
	if err != nil {
		return db.Channel{}, err
	}
	return channel, nil
}

// marshalExtractRule mirrors JSON.stringify(extract_rule). A nil map stores the
// empty object, which is what an absent record would have been rejected for
// earlier; keeping it explicit avoids storing the string "null".
func marshalExtractRule(rule map[string]string) (string, error) {
	if rule == nil {
		return "{}", nil
	}
	encoded, err := json.Marshal(rule)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// marshalConstructRule mirrors JSON.stringify(construct_rule) after Zod has
// stripped unknown keys: only the four known fields are stored, each only when
// the caller configured it, so the web UI sending `{}` stores `{}`.
func marshalConstructRule(rule ConstructRule) (string, error) {
	stored := map[string]string{}
	if rule.Title != nil {
		stored["title"] = *rule.Title
	}
	if rule.Description != nil {
		stored["description"] = *rule.Description
	}
	if rule.Content != nil {
		stored["content"] = *rule.Content
	}
	if rule.URL != nil {
		stored["url"] = *rule.URL
	}
	encoded, err := json.Marshal(stored)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
