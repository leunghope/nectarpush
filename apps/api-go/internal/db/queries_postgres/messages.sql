-- Message queries. Timestamps are Unix milliseconds stored as INTEGER.
-- Since/until use 0 as the "not provided" sentinel; real millisecond values are > 0.

-- name: CountMessages :one
SELECT COUNT(*) FROM "Message"
WHERE "ownerId" = sqlc.arg(owner_id)
  AND (CAST(sqlc.arg(channel_name) AS TEXT) = '' OR "channelName" = CAST(sqlc.arg(channel_name) AS TEXT))
  AND (CAST(sqlc.arg(status) AS TEXT) = '' OR "status" = CAST(sqlc.arg(status) AS TEXT))
  AND (CAST(sqlc.arg(since) AS BIGINT) = 0 OR "createdAt" >= CAST(sqlc.arg(since) AS BIGINT))
  AND (CAST(sqlc.arg(until) AS BIGINT) = 0 OR "createdAt" <= CAST(sqlc.arg(until) AS BIGINT))
  AND (
    CAST(sqlc.arg(keyword) AS TEXT) = ''
    OR LOWER("title") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%'
    OR LOWER("description") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%'
    OR LOWER("content") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%'
  );

-- name: ListMessages :many
SELECT * FROM "Message"
WHERE "ownerId" = sqlc.arg(owner_id)
  AND (CAST(sqlc.arg(channel_name) AS TEXT) = '' OR "channelName" = CAST(sqlc.arg(channel_name) AS TEXT))
  AND (CAST(sqlc.arg(status) AS TEXT) = '' OR "status" = CAST(sqlc.arg(status) AS TEXT))
  AND (CAST(sqlc.arg(since) AS BIGINT) = 0 OR "createdAt" >= CAST(sqlc.arg(since) AS BIGINT))
  AND (CAST(sqlc.arg(until) AS BIGINT) = 0 OR "createdAt" <= CAST(sqlc.arg(until) AS BIGINT))
  AND (
    CAST(sqlc.arg(keyword) AS TEXT) = ''
    OR LOWER("title") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%'
    OR LOWER("description") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%'
    OR LOWER("content") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%'
  )
ORDER BY "id" DESC
LIMIT CAST(sqlc.arg(page_limit) AS BIGINT) OFFSET CAST(sqlc.arg(page_offset) AS BIGINT);

-- name: GetMessageByIDAndOwner :one
SELECT * FROM "Message"
WHERE "id" = sqlc.arg(id) AND "ownerId" = sqlc.arg(owner_id)
LIMIT 1;

-- name: GetMessageByUUID :one
SELECT * FROM "Message" WHERE "uuid" = sqlc.arg(uuid) LIMIT 1;

-- name: CreateMessage :one
INSERT INTO "Message" (
  "ownerId", "uuid", "title", "description", "content", "url",
  "channelName", "channelType", "to", "renderMode", "status", "channelId", "createdAt"
) VALUES (
  sqlc.arg(owner_id),
  sqlc.arg(uuid),
  sqlc.narg(title),
  sqlc.narg(description),
  sqlc.narg(content),
  sqlc.narg(url),
  CAST(sqlc.arg(channel_name) AS TEXT),
  sqlc.arg(channel_type),
  sqlc.narg(recipient),
  sqlc.arg(render_mode),
  CAST(sqlc.arg(status) AS TEXT),
  sqlc.narg(channel_id),
  sqlc.arg(created_at)
)
RETURNING *;

-- name: UpdateMessage :one
UPDATE "Message" SET
  "title" = CASE WHEN CAST(sqlc.arg(set_title) AS BOOLEAN) THEN sqlc.narg(title) ELSE "title" END,
  "description" = CASE WHEN CAST(sqlc.arg(set_description) AS BOOLEAN) THEN sqlc.narg(description) ELSE "description" END,
  "content" = CASE WHEN CAST(sqlc.arg(set_content) AS BOOLEAN) THEN sqlc.narg(content) ELSE "content" END,
  "url" = CASE WHEN CAST(sqlc.arg(set_url) AS BOOLEAN) THEN sqlc.narg(url) ELSE "url" END,
  "renderMode" = CASE WHEN CAST(sqlc.arg(set_render_mode) AS BOOLEAN) THEN sqlc.arg(render_mode) ELSE "renderMode" END
WHERE "id" = sqlc.arg(id)
RETURNING *;

-- name: SetMessageStatus :exec
UPDATE "Message" SET "status" = CAST(sqlc.arg(status) AS TEXT) WHERE "id" = sqlc.arg(id);

-- name: DeleteMessage :exec
DELETE FROM "Message" WHERE "id" = sqlc.arg(id);

-- name: DeleteMessagesByOwner :execrows
DELETE FROM "Message" WHERE "ownerId" = sqlc.arg(owner_id);

-- name: DeleteAllMessages :execrows
DELETE FROM "Message";

-- name: CountUnfinishedMessages :one
SELECT COUNT(*) FROM "Message" WHERE "status" IN ('pending', 'async_pending')
  OR "id" IN (SELECT "messageId" FROM "MessageDelivery" WHERE "status" = 'pending');
