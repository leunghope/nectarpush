package db

import (
	"context"
	"database/sql"
)

// SoftDeleteAccount keeps history, but releases credentials and owned resources atomically.
func SoftDeleteAccount(ctx context.Context, database *sql.DB, data SoftDeleteUserParams) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := TxQueries(database, tx)
	if err := q.SoftDeleteUser(ctx, data); err != nil {
		return err
	}
	if err := q.DeleteOAuthBindingsByUser(ctx, data.ID); err != nil {
		return err
	}
	if err := q.DeleteChannelsByOwner(ctx, data.ID); err != nil {
		return err
	}
	if err := q.DeleteWebhooksByOwner(ctx, data.ID); err != nil {
		return err
	}
	return tx.Commit()
}
