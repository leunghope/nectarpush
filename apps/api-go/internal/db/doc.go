// Package db owns the SQLite connection, the sqlc-generated models and
// queries, and the migration bookkeeping that must stay compatible with the
// Prisma-managed database.
//
// The generated files (db.go, models.go, querier.go) live in this package;
// do not edit them by hand. Regenerate with `make gen` from apps/api-go.
package db
