package users

import (
	"context"
	"fmt"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// The eight manage actions accepted by POST /api/users/{id}/manage.
const (
	ActionEnable                    = "enable"
	ActionDisable                   = "disable"
	ActionPromote                   = "promote"
	ActionDemote                    = "demote"
	ActionAllowSendEmailToOthers    = "allow_send_email_to_others"
	ActionDisallowSendEmailToOthers = "disallow_send_email_to_others"
	ActionAllowSaveMessage          = "allow_save_message"
	ActionDisallowSaveMessage       = "disallow_save_message"
)

// Actions is the ordered action list used to build the Zod enum message.
var Actions = []string{
	ActionEnable,
	ActionDisable,
	ActionPromote,
	ActionDemote,
	ActionAllowSendEmailToOthers,
	ActionDisallowSendEmailToOthers,
	ActionAllowSaveMessage,
	ActionDisallowSaveMessage,
}

// Manage applies one of the eight administrative actions and returns the
// updated user view. It mirrors users.service.ts manage() line for line:
//
//	rank check: (rank(target) >= rank(actor)) && target != actor → 403
//	            不能操作权限不低于自己的用户   (self-service is allowed here)
//	enable      → status 'active'
//	disable     → root → 403 不能禁用 root 用户, else status 'disabled'
//	promote     → target must be 'user' (422 仅普通用户可提升为管理员), then
//	              rank('admin') >= rank(actor) → 403 无权提升用户, role 'admin'
//	demote      → target must be 'admin' (422 仅管理员可降级为普通用户), role 'user'
//	allow_send_email_to_others / disallow_send_email_to_others → flag
//	allow_save_message / disallow_save_message → flag
//	anything else → 422 未知操作：<action> (unreachable through HTTP: Zod
//	             rejects unknown actions first)
func (s *Service) Manage(ctx context.Context, actorRole string, actorID, id int64, action string) (UserView, error) {
	row, err := s.activeUser(ctx, id)
	if err != nil {
		return UserView{}, err
	}
	if rank(row.Role) >= rank(actorRole) && row.ID != actorID {
		return UserView{}, newError(CodeForbidden, msgForbidden)
	}

	params := db.UpdateUserManageParams{ID: row.ID}
	switch action {
	case ActionEnable:
		params.SetStatus = true
		params.Status = "active"
	case ActionDisable:
		if row.Role == "root" {
			return UserView{}, newError(CodeForbidden, msgRootDisable)
		}
		params.SetStatus = true
		params.Status = "disabled"
	case ActionPromote:
		if row.Role != "user" {
			return UserView{}, newError(CodeValidationFailed, msgPromoteNonUser)
		}
		if rank("admin") >= rank(actorRole) {
			return UserView{}, newError(CodeForbidden, msgPromoteForbidden)
		}
		params.SetRole = true
		params.Role = "admin"
	case ActionDemote:
		if row.Role != "admin" {
			return UserView{}, newError(CodeValidationFailed, msgDemoteNonAdmin)
		}
		params.SetRole = true
		params.Role = "user"
	case ActionAllowSendEmailToOthers:
		params.SetAllowSendEmailToOthers = true
		params.AllowSendEmailToOthers = true
	case ActionDisallowSendEmailToOthers:
		params.SetAllowSendEmailToOthers = true
		params.AllowSendEmailToOthers = false
	case ActionAllowSaveMessage:
		params.SetAllowSaveMessage = true
		params.AllowSaveMessage = true
	case ActionDisallowSaveMessage:
		params.SetAllowSaveMessage = true
		params.AllowSaveMessage = false
	default:
		return UserView{}, newError(CodeValidationFailed, fmt.Sprintf(msgUnknownAction, action))
	}

	updated, err := s.q.UpdateUserManage(ctx, params)
	if err != nil {
		return UserView{}, err
	}
	return toView(updated), nil
}
