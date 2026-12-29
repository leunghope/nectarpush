package auth

import (
	"database/sql"
	"strconv"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/userview"
)

func isoMillis(ms int64) string { return userview.Millis(ms) }

type Permissions = userview.Permissions
type UserView = userview.UserView

func toView(user db.User) UserView { return userview.FromUser(user) }

// nullableString is the sql.NullString for an optional text column.
func nullableString(value string) sql.NullString {
	if value == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: value, Valid: true}
}

// parsePort parses a SMTPPort option value (Node: Number(value)).
func parsePort(raw string) (int, error) {
	return strconv.Atoi(raw)
}
