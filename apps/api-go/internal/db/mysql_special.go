package db

import (
	"context"

	pkg "github.com/leunghope/nectarpush/apps/api-go/internal/db/mysql"
)

// sqlc cannot emit INSERT/UPDATE ... RETURNING for MySQL, so create/update
// wrappers read the row back by primary key. The generated MySQL query layer
// has no getters for these two tables; keep the two SELECTs beside the adapter
// rather than widening the generated interface.
func (a *mysqlQuerier) fetchEmailCode(ctx context.Context, id int64) (EmailCode, error) {
	var v pkg.Emailcode
	err := a.executor.QueryRowContext(ctx,
		"SELECT id, email, code, purpose, token, used, expiresat, createdat FROM `EmailCode` WHERE id = ?", id,
	).Scan(&v.ID, &v.Email, &v.Code, &v.Purpose, &v.Token, &v.Used, &v.Expiresat, &v.Createdat)
	if err != nil {
		return EmailCode{}, err
	}
	return convertMySQLEmailCode(v), nil
}

func (a *mysqlQuerier) fetchOAuthBinding(ctx context.Context, id int64) (OAuthBinding, error) {
	var v pkg.Oauthbinding
	err := a.executor.QueryRowContext(ctx,
		"SELECT id, userid, provider, oauthid, createdat FROM `OAuthBinding` WHERE id = ?", id,
	).Scan(&v.ID, &v.Userid, &v.Provider, &v.Oauthid, &v.Createdat)
	if err != nil {
		return OAuthBinding{}, err
	}
	return convertMySQLOAuthBinding(v), nil
}
