-- Message queries. Timestamps are Unix milliseconds stored as INTEGER.
-- Since/until use 0 as the "not provided" sentinel; real millisecond values are > 0.

-- name: CountMessages :one
SELECT COUNT(*) FROM `Message`
WHERE `ownerId` = sqlc.arg(owner_id)
  AND (sqlc.arg(channel_name) = '' OR `channelName` = sqlc.arg(channel_name))
  AND (sqlc.arg(status) = '' OR `status` = sqlc.arg(status))
  AND (CAST(sqlc.arg(since) AS SIGNED) = 0 OR `createdAt` >= CAST(sqlc.arg(since) AS SIGNED))
  AND (CAST(sqlc.arg(until_ms) AS SIGNED) = 0 OR `createdAt` <= CAST(sqlc.arg(until_ms) AS SIGNED))
  AND (
    sqlc.arg(keyword) = ''
    OR LOWER(`title`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%')
    OR LOWER(`description`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%')
    OR LOWER(`content`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%')
  );

-- name: ListMessages :many
SELECT * FROM `Message`
WHERE `ownerId` = sqlc.arg(owner_id)
  AND (sqlc.arg(channel_name) = '' OR `channelName` = sqlc.arg(channel_name))
  AND (sqlc.arg(status) = '' OR `status` = sqlc.arg(status))
  AND (CAST(sqlc.arg(since) AS SIGNED) = 0 OR `createdAt` >= CAST(sqlc.arg(since) AS SIGNED))
  AND (CAST(sqlc.arg(until_ms) AS SIGNED) = 0 OR `createdAt` <= CAST(sqlc.arg(until_ms) AS SIGNED))
  AND (
    sqlc.arg(keyword) = ''
    OR LOWER(`title`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%')
    OR LOWER(`description`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%')
    OR LOWER(`content`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%')
  )
ORDER BY `id` DESC
LIMIT ? OFFSET ?;

-- name: GetMessageByIDAndOwner :one
SELECT * FROM `Message`
WHERE `id` = sqlc.arg(id) AND `ownerId` = sqlc.arg(owner_id)
LIMIT 1;

-- name: GetMessageByUUID :one
SELECT * FROM `Message` WHERE `uuid` = sqlc.arg(uuid) LIMIT 1;

-- name: CreateMessage :execlastid
INSERT INTO `Message` (
  `ownerId`, `uuid`, `title`, `description`, `content`, `url`,
  `channelName`, `channelType`, `to`, `renderMode`, `status`, `channelId`, `createdAt`
) VALUES (
  sqlc.arg(owner_id),
  sqlc.arg(uuid),
  sqlc.narg(title),
  sqlc.narg(description),
  sqlc.narg(content),
  sqlc.narg(url),
  sqlc.arg(channel_name),
  sqlc.arg(channel_type),
  sqlc.narg(recipient),
  sqlc.arg(render_mode),
  sqlc.arg(status),
  sqlc.narg(channel_id),
  sqlc.arg(created_at)
);

-- name: GetMessageByID :one
SELECT * FROM `Message` WHERE `id` = sqlc.arg(id) LIMIT 1;

-- name: UpdateMessage :exec
UPDATE `Message` SET
  `title` = CASE WHEN sqlc.arg(set_title) THEN sqlc.narg(title) ELSE `title` END,
  `description` = CASE WHEN sqlc.arg(set_description) THEN sqlc.narg(description) ELSE `description` END,
  `content` = CASE WHEN sqlc.arg(set_content) THEN sqlc.narg(content) ELSE `content` END,
  `url` = CASE WHEN sqlc.arg(set_url) THEN sqlc.narg(url) ELSE `url` END,
  `renderMode` = CASE WHEN sqlc.arg(set_render_mode) THEN sqlc.arg(render_mode) ELSE `renderMode` END
WHERE `id` = sqlc.arg(id);

-- name: SetMessageStatus :exec
UPDATE `Message` SET `status` = sqlc.arg(status) WHERE `id` = sqlc.arg(id);

-- name: DeleteMessage :exec
DELETE FROM `Message` WHERE `id` = sqlc.arg(id);

-- name: DeleteMessagesByOwner :execrows
DELETE FROM `Message` WHERE `ownerId` = sqlc.arg(owner_id);

-- name: DeleteAllMessages :execrows
DELETE FROM `Message`;

-- name: CountUnfinishedMessages :one
SELECT COUNT(*) FROM `Message` WHERE `status` IN ('pending', 'async_pending')
  OR `id` IN (SELECT `messageId` FROM `MessageDelivery` WHERE `status` = 'pending');
