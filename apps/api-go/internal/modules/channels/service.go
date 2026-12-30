package channels

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// reservedChannelNames is the set form of the registry's ReservedNames(): the
// name "email" belongs to the built-in mailbox channel, so other channel types
// may not claim it. Single source of truth lives in internal/channels
// (TD-05: this used to be a second, hand-maintained copy).
var reservedChannelNames = func() map[string]bool {
	names := make(map[string]bool)
	for _, name := range channels.ReservedNames() {
		names[name] = true
	}
	return names
}()

func validateChannelName(name, channelType string) error {
	if name == "@all" || strings.Contains(name, "|") {
		return newError(CodeChannelNameReserved, "通道名不能为 @all 或包含 |")
	}
	if reservedChannelNames[name] && channelType != "email" {
		return newError(CodeChannelNameReserved, "通道名 email 为保留名")
	}
	return nil
}

// CreateInput is create()'s argument object (ChannelsService.create).
type CreateInput struct {
	Type        string
	Name        string
	Description *string
	Enabled     *bool
	Config      map[string]string
	Token       *string
}

// UpdateInput is update()'s argument object (ChannelsService.update).
type UpdateInput struct {
	StatusOnly  bool
	Name        *string
	Description *string
	Enabled     *bool
	Config      map[string]string
	Token       *string
}

// List mirrors ChannelsService.list + the controller's page envelope.
func (s *Service) List(ctx context.Context, ownerID int64, keyword string, brief bool) (*ListData, error) {
	// The stored query treats an empty keyword as "no filter"; Node passes the
	// query string through untouched (`keyword ? { name: { contains } } : {}`).
	rows, err := s.q.ListChannelsByOwner(ctx, db.ListChannelsByOwnerParams{OwnerID: ownerID, Keyword: keyword})
	if err != nil {
		return nil, err
	}
	if brief {
		items := make([]BriefView, 0, len(rows))
		for _, row := range rows {
			items = append(items, briefView(row))
		}
		return &ListData{Items: items, Page: pageMeta(len(items))}, nil
	}
	items := make([]View, 0, len(rows))
	for _, row := range rows {
		items = append(items, s.toView(row))
	}
	return &ListData{Items: items, Page: pageMeta(len(items))}, nil
}

// Get mirrors ChannelsService.get.
func (s *Service) Get(ctx context.Context, ownerID, id int64) (View, error) {
	row, err := s.q.GetChannelByIDAndOwner(ctx, db.GetChannelByIDAndOwnerParams{ID: id, OwnerID: ownerID})
	if err != nil {
		if isNoRows(err) {
			return View{}, newError(CodeChannelNotFound, "渠道不存在")
		}
		return View{}, err
	}
	return s.toView(row), nil
}

// Create mirrors ChannelsService.create. Ordering of the checks is observable
// (an unsupported type wins over a reserved name, which wins over a duplicate
// name, which wins over config validation), so it is preserved verbatim.
func (s *Service) Create(ctx context.Context, ownerID int64, input CreateInput) (CreatedView, error) {
	if _, ok := lookupDescriptor(input.Type); !ok {
		return CreatedView{}, newError(CodeValidationFailed, "不支持的通道类型："+input.Type)
	}
	if err := validateChannelName(input.Name, input.Type); err != nil {
		return CreatedView{}, err
	}
	if _, err := s.q.GetChannelByOwnerAndName(ctx, db.GetChannelByOwnerAndNameParams{OwnerID: ownerID, Name: input.Name}); err == nil {
		return CreatedView{}, newError(CodeDuplicateName, "名称已存在")
	} else if !isNoRows(err) {
		return CreatedView{}, err
	}

	config := input.Config
	if config == nil {
		config = map[string]string{}
	}
	if valid, errs := s.validateConfig(input.Type, config); !valid {
		return CreatedView{}, configValidationError(errs)
	}
	if err := s.validateGroupChildren(ctx, ownerID, input.Type, config, 0); err != nil {
		return CreatedView{}, err
	}

	stored, err := s.encryptConfig(input.Type, config, nil)
	if err != nil {
		return CreatedView{}, err
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	var accessToken sql.NullString
	if input.Token != nil && *input.Token != "" {
		sealed, err := s.encrypt(*input.Token)
		if err != nil {
			return CreatedView{}, err
		}
		accessToken = sql.NullString{String: sealed, Valid: true}
	}

	row, err := s.q.CreateChannel(ctx, db.CreateChannelParams{
		OwnerID:     ownerID,
		Name:        input.Name,
		Type:        input.Type,
		Description: nullStringValue(input.Description),
		Enabled:     enabled,
		Config:      stored,
		AccessToken: accessToken,
		CreatedAt:   s.now().UnixMilli(),
	})
	if err != nil {
		return CreatedView{}, err
	}

	// access_token is echoed once in plaintext: `input.token ?? null`.
	view := CreatedView{View: s.toView(row), AccessToken: nil}
	if input.Token != nil {
		token := *input.Token
		view.AccessToken = &token
	}
	return view, nil
}

// RotateToken mirrors ChannelsService.rotateToken: a blank or absent token
// generates a fresh 32-character hex token, and the plaintext is returned once.
func (s *Service) RotateToken(ctx context.Context, ownerID, id int64, token *string) (string, error) {
	if _, err := s.q.GetChannelByIDAndOwner(ctx, db.GetChannelByIDAndOwnerParams{ID: id, OwnerID: ownerID}); err != nil {
		if isNoRows(err) {
			return "", newError(CodeChannelNotFound, "渠道不存在")
		}
		return "", err
	}
	plain := ""
	if token != nil {
		plain = strings.TrimSpace(*token)
	}
	if plain == "" {
		generated, err := newChannelToken()
		if err != nil {
			return "", err
		}
		plain = generated
	}
	sealed, err := s.encrypt(plain)
	if err != nil {
		return "", err
	}
	if err := s.q.SetChannelAccessToken(ctx, db.SetChannelAccessTokenParams{
		AccessToken: sealed,
		ID:          id,
	}); err != nil {
		return "", err
	}
	return plain, nil
}

// Update mirrors ChannelsService.update, including the status_only shortcut and
// the partial-update semantics (omitted fields keep their stored value).
func (s *Service) Update(ctx context.Context, ownerID, id int64, input UpdateInput) (View, error) {
	row, err := s.q.GetChannelByIDAndOwner(ctx, db.GetChannelByIDAndOwnerParams{ID: id, OwnerID: ownerID})
	if err != nil {
		if isNoRows(err) {
			return View{}, newError(CodeChannelNotFound, "渠道不存在")
		}
		return View{}, err
	}

	params := db.UpdateChannelParams{ID: id}

	if input.StatusOnly {
		// `enabled: input.enabled ?? row.enabled`
		enabled := row.Enabled
		if input.Enabled != nil {
			enabled = *input.Enabled
		}
		params.SetEnabled = true
		params.Enabled = enabled
		updated, err := s.q.UpdateChannel(ctx, params)
		if err != nil {
			return View{}, err
		}
		return s.toView(updated), nil
	}

	if input.Name != nil && *input.Name != row.Name {
		if err := validateChannelName(*input.Name, row.Type); err != nil {
			return View{}, err
		}
		if _, err := s.q.GetChannelByOwnerAndName(ctx, db.GetChannelByOwnerAndNameParams{OwnerID: ownerID, Name: *input.Name}); err == nil {
			return View{}, newError(CodeDuplicateName, "名称已存在")
		} else if !isNoRows(err) {
			return View{}, err
		}
		params.SetName = true
		params.Name = *input.Name
	}

	if input.Description != nil {
		params.SetDescription = true
		params.Description = nullStringValue(input.Description)
	}

	if input.Enabled != nil {
		params.SetEnabled = true
		params.Enabled = *input.Enabled
	}

	if input.Config != nil {
		merged := s.mergeConfig(row, input.Config)
		if valid, errs := s.validateConfig(row.Type, merged); !valid {
			return View{}, configValidationError(errs)
		}
		if err := s.validateGroupChildren(ctx, ownerID, row.Type, merged, row.ID); err != nil {
			return View{}, err
		}
		stored, err := s.encryptConfig(row.Type, input.Config, s.decryptConfig(row.Config))
		if err != nil {
			return View{}, err
		}
		params.SetConfig = true
		params.Config = stored
	}

	if input.Token != nil {
		params.SetAccessToken = true
		if *input.Token == "" {
			params.AccessToken = sql.NullString{}
		} else {
			sealed, err := s.encrypt(*input.Token)
			if err != nil {
				return View{}, err
			}
			params.AccessToken = sql.NullString{String: sealed, Valid: true}
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return View{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := db.TxQueries(s.db, tx)
	before, err := q.GetChannelByIDAndOwner(ctx, db.GetChannelByIDAndOwnerParams{ID: id, OwnerID: ownerID})
	if err != nil {
		return View{}, err
	}
	updated, err := q.UpdateChannel(ctx, params)
	if err != nil {
		if isNoRows(err) {
			return View{}, newError(CodeChannelNotFound, "渠道不存在")
		}
		return View{}, err
	}
	if before.Name != updated.Name {
		if err := q.RenameUserDefaultChannel(ctx, db.RenameUserDefaultChannelParams{NewName: sql.NullString{String: updated.Name, Valid: true}, OwnerID: ownerID, OldName: sql.NullString{String: before.Name, Valid: true}}); err != nil {
			return View{}, err
		}
		if err := q.RenameWebhookTargetChannel(ctx, db.RenameWebhookTargetChannelParams{NewName: updated.Name, OwnerID: ownerID, OldName: before.Name}); err != nil {
			return View{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return View{}, err
	}
	return s.toView(updated), nil
}

// Delete checks references and detaches history in one transaction.
func (s *Service) Delete(ctx context.Context, ownerID, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	queries := db.TxQueries(s.db, tx)
	row, err := queries.GetChannelByIDAndOwner(ctx, db.GetChannelByIDAndOwnerParams{ID: id, OwnerID: ownerID})
	if isNoRows(err) {
		return newError(CodeChannelNotFound, "渠道不存在")
	}
	if err != nil {
		return err
	}
	referenceCount, err := queries.ChannelReferences(ctx, db.ChannelReferencesParams{
		OwnerID:     ownerID,
		DefaultName: sql.NullString{String: row.Name, Valid: true},
		TargetName:  row.Name,
	})
	if err != nil {
		return err
	}
	referenced := referenceCount > 0
	all, err := queries.ListChannelsByOwner(ctx, db.ListChannelsByOwnerParams{OwnerID: ownerID})
	if err != nil {
		return err
	}
	for _, group := range all {
		if group.Type == "group" && slices.Contains(parseGroupChildIDs(s.decryptConfig(group.Config)["other"]), id) {
			referenced = true
			break
		}
	}
	if referenced {
		return newError(CodeValidationFailed, "请先解除默认通道、Webhook 或群组引用")
	}
	channelID := sql.NullInt64{Int64: id, Valid: true}
	if err := queries.DetachMessagesFromChannel(ctx, channelID); err != nil {
		return err
	}
	if err := queries.DetachMessageDeliveriesFromChannel(ctx, channelID); err != nil {
		return err
	}
	if err := queries.DeleteChannel(ctx, id); err != nil {
		return err
	}
	return tx.Commit()
}

// validateGroupChildren mirrors ChannelsService.validateGroupChildren: group
// channels must reference existing, non-group channels owned by the caller, and
// must not reference themselves.
func (s *Service) validateGroupChildren(ctx context.Context, ownerID int64, channelType string, cfg map[string]string, selfID int64) error {
	if channelType != "group" {
		return nil
	}
	ids := parseGroupChildIDs(valueOf(cfg, "other"))
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.q.ListChannelsByIDsAndOwner(ctx, db.ListChannelsByIDsAndOwnerParams{OwnerID: ownerID, Ids: ids})
	if err != nil {
		return err
	}
	found := make(map[int64]db.Channel, len(rows))
	for _, row := range rows {
		found[row.ID] = row
	}

	var missing []string
	for _, childID := range ids {
		if _, ok := found[childID]; !ok {
			missing = append(missing, formatInt(childID))
		}
	}
	if len(missing) > 0 {
		message := "子通道不存在或不属于当前用户：" + strings.Join(missing, ",")
		return newErrorWithDetails(CodeValidationFailed, message, map[string]string{"other": message})
	}

	if selfID != 0 {
		for _, childID := range ids {
			if childID == selfID {
				message := "子通道不能包含群组自身"
				return newErrorWithDetails(CodeValidationFailed, message, map[string]string{"other": message})
			}
		}
	}

	var nested []string
	for _, childID := range ids {
		if found[childID].Type == "group" {
			nested = append(nested, found[childID].Name)
		}
	}
	if len(nested) > 0 {
		message := "子通道不能是群组通道：" + strings.Join(nested, "、")
		return newErrorWithDetails(CodeValidationFailed, message, map[string]string{"other": message})
	}
	return nil
}

// parseGroupChildIDs mirrors DeliveryService.groupChildIds: split on commas,
// trim, drop blanks, keep finite numbers and de-duplicate in config order.
func parseGroupChildIDs(raw string) []int64 {
	seen := make(map[int64]bool)
	var ids []int64
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		value, ok := parseFiniteInt(trimmed)
		if !ok {
			continue
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		ids = append(ids, value)
	}
	return ids
}
