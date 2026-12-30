-- Option queries. Option is a key/value settings table.

-- name: ListOptions :many
SELECT "key", "value" FROM "Option" ORDER BY "key" ASC;

-- name: UpsertOption :exec
INSERT INTO "Option" ("key", "value")
VALUES (sqlc.arg(key), sqlc.arg(value))
ON CONFLICT("key") DO UPDATE SET "value" = excluded."value";