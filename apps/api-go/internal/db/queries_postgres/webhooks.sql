-- Webhook queries. Timestamps are Unix milliseconds stored as INTEGER.

-- name: ListWebhooksByOwner :many
SELECT * FROM "Webhook"
WHERE "ownerId" = sqlc.arg(owner_id)
  AND (CAST(sqlc.arg(keyword) AS TEXT) = '' OR LOWER("name") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%')
ORDER BY "id" ASC;

-- name: GetWebhookByIDAndOwner :one
SELECT * FROM "Webhook"
WHERE "id" = sqlc.arg(id) AND "ownerId" = sqlc.arg(owner_id)
LIMIT 1;

-- name: GetWebhookByOwnerAndName :one
SELECT * FROM "Webhook"
WHERE "ownerId" = sqlc.arg(owner_id) AND "name" = sqlc.arg(name)
LIMIT 1;

-- name: GetWebhookByLink :one
SELECT * FROM "Webhook" WHERE "link" = sqlc.arg(link) LIMIT 1;

-- name: CreateWebhook :one
INSERT INTO "Webhook" (
  "ownerId", "name", "link", "targetChannel", "enabled", "extractRule", "constructRule", "createdAt"
) VALUES (
  sqlc.arg(owner_id),
  sqlc.arg(name),
  sqlc.arg(link),
  sqlc.arg(target_channel),
  CAST(sqlc.arg(enabled) AS BOOLEAN),
  sqlc.arg(extract_rule),
  sqlc.arg(construct_rule),
  sqlc.arg(created_at)
)
RETURNING *;

-- name: UpdateWebhook :one
UPDATE "Webhook" SET
  "name" = CASE WHEN CAST(sqlc.arg(set_name) AS BOOLEAN) THEN sqlc.arg(name) ELSE "name" END,
  "targetChannel" = CASE WHEN CAST(sqlc.arg(set_target_channel) AS BOOLEAN) THEN sqlc.arg(target_channel) ELSE "targetChannel" END,
  "enabled" = CASE WHEN CAST(sqlc.arg(set_enabled) AS BOOLEAN) THEN CAST(sqlc.arg(enabled) AS BOOLEAN) ELSE "enabled" END,
  "extractRule" = CASE WHEN CAST(sqlc.arg(set_extract_rule) AS BOOLEAN) THEN sqlc.arg(extract_rule) ELSE "extractRule" END,
  "constructRule" = CASE WHEN CAST(sqlc.arg(set_construct_rule) AS BOOLEAN) THEN sqlc.arg(construct_rule) ELSE "constructRule" END
WHERE "id" = sqlc.arg(id)
RETURNING *;

-- name: DeleteWebhook :exec
DELETE FROM "Webhook" WHERE "id" = sqlc.arg(id);

-- name: DeleteWebhooksByOwner :exec
DELETE FROM "Webhook" WHERE "ownerId" = sqlc.arg(owner_id);