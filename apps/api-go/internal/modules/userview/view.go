// Package userview defines the shared public account fields. OAuth and security details stay module-specific.
package userview

import (
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// isoMillisLayout renders a timestamp exactly like JavaScript's
// Date#toISOString(): always UTC, always three fractional digits, always a
// trailing Z. The parity normaliser masks camelCase createdAt keys only, so
// created_at must be byte-identical to Node's output.
const isoMillisLayout = "2006-01-02T15:04:05.000Z"

// Millis formats a Unix-millisecond timestamp the way toISOString does.
func Millis(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(isoMillisLayout)
}

// Permissions mirrors the `permissions` block of the user view.
type Permissions struct {
	SendEmailToOthers bool `json:"send_email_to_others"`
	SaveMessage       bool `json:"save_message"`
}

// UserView is the public user shape produced by users.service.ts toView.
//
// Field order matches the Node object literal on purpose: the parity harness
// compares response bodies, so keeping the same key order removes one class of
// noise from the diff. created_at/deleted_at are ISO strings (never millis) and
// email/default_channel are nullable.
type UserView struct {
	ID                 int64       `json:"id"`
	Username           string      `json:"username"`
	DisplayName        string      `json:"display_name"`
	Role               string      `json:"role"`
	Status             string      `json:"status"`
	Email              *string     `json:"email"`
	DefaultChannel     *string     `json:"default_channel"`
	Permissions        Permissions `json:"permissions"`
	MustChangePassword bool        `json:"must_change_password"`
	DeletedAt          *string     `json:"deleted_at"`
	CreatedAt          string      `json:"created_at"`
}

// FromUser converts a User row the way users.service.ts toView does.
func FromUser(user db.User) UserView {
	view := UserView{
		ID:          user.ID,
		Username:    user.Username,
		DisplayName: user.DisplayName,
		Role:        user.Role,
		Status:      user.Status,
		Permissions: Permissions{
			SendEmailToOthers: user.AllowSendEmailToOthers,
			SaveMessage:       user.AllowSaveMessage,
		},
		MustChangePassword: user.MustChangePassword,
		CreatedAt:          Millis(user.CreatedAt),
	}
	if user.Email.Valid {
		email := user.Email.String
		view.Email = &email
	}
	if user.DefaultChannel.Valid {
		channel := user.DefaultChannel.String
		view.DefaultChannel = &channel
	}
	if user.DeletedAt.Valid {
		deleted := Millis(user.DeletedAt.Int64)
		view.DeletedAt = &deleted
	}
	return view
}
