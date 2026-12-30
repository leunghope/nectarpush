-- Channel queries. Timestamps are Unix milliseconds stored as INTEGER.

-- name: ListChannelsByOwner :many
SELECT * FROM "Channel"
WHERE "ownerId" = sqlc.arg(owner_id)
  AND (CAST(sqlc.arg(keyword) AS TEXT) = '' OR "name" LIKE '%' || CAST(sqlc.arg(keyword) AS TEXT) || '%')
ORDER BY "id" ASC;

-- name: GetChannelByIDAndOwner :one
SELECT * FROM "Channel"
WHERE "id" = sqlc.arg(id) AND "ownerId" = sqlc.arg(owner_id)
LIMIT 1;

-- name: GetChannelByOwnerAndName :one
SELECT * FROM "Channel"
WHERE "ownerId" = sqlc.arg(owner_id) AND "name" = sqlc.arg(name)
LIMIT 1;

-- name: GetChannelByOwnerAndType :one
SELECT * FROM "Channel"
WHERE "ownerId" = sqlc.arg(owner_id) AND "type" = sqlc.arg(type)
LIMIT 1;

-- name: CreateChannel :one
INSERT INTO "Channel" (
  "ownerId", "name", "type", "description", "enabled", "config", "accessToken", "createdAt"
) VALUES (
  sqlc.arg(owner_id),
  sqlc.arg(name),
  sqlc.arg(type),
  sqlc.narg(description),
  CAST(sqlc.arg(enabled) AS BOOLEAN),
  sqlc.arg(config),
  sqlc.narg(access_token),
  sqlc.arg(created_at)
)
RETURNING *;

-- name: UpdateChannel :one
UPDATE "Channel" SET
  "name" = CASE WHEN CAST(sqlc.arg(set_name) AS BOOLEAN) THEN sqlc.arg(name) ELSE "name" END,
  "description" = CASE WHEN CAST(sqlc.arg(set_description) AS BOOLEAN) THEN sqlc.narg(description) ELSE "description" END,
  "enabled" = CASE WHEN CAST(sqlc.arg(set_enabled) AS BOOLEAN) THEN CAST(sqlc.arg(enabled) AS BOOLEAN) ELSE "enabled" END,
  "config" = CASE WHEN CAST(sqlc.arg(set_config) AS BOOLEAN) THEN sqlc.arg(config) ELSE "config" END,
  "accessToken" = CASE WHEN CAST(sqlc.arg(set_access_token) AS BOOLEAN) THEN sqlc.narg(access_token) ELSE "accessToken" END
WHERE "id" = sqlc.arg(id)
RETURNING *;

-- name: SetChannelAccessToken :exec
UPDATE "Channel" SET "accessToken" = CAST(sqlc.arg(access_token) AS TEXT) WHERE "id" = sqlc.arg(id);

-- name: UpdateChannelEmailSync :exec
UPDATE "Channel" SET
  "config" = sqlc.arg(config),
  "enabled" = CAST(sqlc.arg(enabled) AS BOOLEAN)
WHERE "id" = sqlc.arg(id);

-- name: ListChannelsByIDsAndOwner :many
SELECT * FROM "Channel"
WHERE "ownerId" = sqlc.arg(owner_id) AND "id" IN (sqlc.slice('ids'))
ORDER BY "id" ASC;

-- name: DeleteChannel :exec
DELETE FROM "Channel" WHERE "id" = sqlc.arg(id);

-- name: DeleteChannelsByOwner :exec
DELETE FROM "Channel" WHERE "ownerId" = sqlc.arg(owner_id);

-- name: DetachMessagesFromChannel :exec
UPDATE "Message" SET "channelId" = NULL WHERE "channelId" = sqlc.arg(channel_id);

-- name: DetachMessageDeliveriesFromChannel :exec
UPDATE "MessageDelivery" SET "channelId" = NULL WHERE "channelId" = sqlc.arg(channel_id);

-- name: RenameUserDefaultChannel :exec
UPDATE "User" SET "defaultChannel" = sqlc.arg(new_name)
WHERE "id" = sqlc.arg(owner_id) AND "defaultChannel" = sqlc.arg(old_name);

-- name: RenameWebhookTargetChannel :exec
UPDATE "Webhook" SET "targetChannel" = sqlc.arg(new_name)
WHERE "ownerId" = sqlc.arg(owner_id) AND "targetChannel" = sqlc.arg(old_name);

-- name: ChannelReferences :one
SELECT
  (SELECT COUNT(*) FROM "User" WHERE "User"."id" = sqlc.arg(owner_id) AND "User"."defaultChannel" = sqlc.arg(default_name))
  + (SELECT COUNT(*) FROM "Webhook" WHERE "Webhook"."ownerId" = sqlc.arg(owner_id) AND "Webhook"."targetChannel" = sqlc.arg(target_name));
