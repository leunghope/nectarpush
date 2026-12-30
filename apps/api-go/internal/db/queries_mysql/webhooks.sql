-- Webhook queries. Timestamps are Unix milliseconds stored as INTEGER.

-- name: ListWebhooksByOwner :many
SELECT * FROM `Webhook`
WHERE `ownerId` = sqlc.arg(owner_id)
  AND (sqlc.arg(keyword) = '' OR LOWER(`name`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%'))
ORDER BY `id` ASC;

-- name: GetWebhookByIDAndOwner :one
SELECT * FROM `Webhook`
WHERE `id` = sqlc.arg(id) AND `ownerId` = sqlc.arg(owner_id)
LIMIT 1;

-- name: GetWebhookByOwnerAndName :one
SELECT * FROM `Webhook`
WHERE `ownerId` = sqlc.arg(owner_id) AND `name` = sqlc.arg(name)
LIMIT 1;

-- name: GetWebhookByLink :one
SELECT * FROM `Webhook` WHERE `link` = sqlc.arg(link) LIMIT 1;

-- name: CreateWebhook :execlastid
INSERT INTO `Webhook` (
  `ownerId`, `name`, `link`, `targetChannel`, `enabled`, `extractRule`, `constructRule`, `createdAt`
) VALUES (
  sqlc.arg(owner_id),
  sqlc.arg(name),
  sqlc.arg(link),
  sqlc.arg(target_channel),
  sqlc.arg(enabled),
  sqlc.arg(extract_rule),
  sqlc.arg(construct_rule),
  sqlc.arg(created_at)
);

-- name: GetWebhookByID :one
SELECT * FROM `Webhook` WHERE `id` = sqlc.arg(id) LIMIT 1;

-- name: UpdateWebhook :exec
UPDATE `Webhook` SET
  `name` = CASE WHEN sqlc.arg(set_name) THEN sqlc.arg(name) ELSE `name` END,
  `targetChannel` = CASE WHEN sqlc.arg(set_target_channel) THEN sqlc.arg(target_channel) ELSE `targetChannel` END,
  `enabled` = CASE WHEN sqlc.arg(set_enabled) THEN sqlc.arg(enabled) ELSE `enabled` END,
  `extractRule` = CASE WHEN sqlc.arg(set_extract_rule) THEN sqlc.arg(extract_rule) ELSE `extractRule` END,
  `constructRule` = CASE WHEN sqlc.arg(set_construct_rule) THEN sqlc.arg(construct_rule) ELSE `constructRule` END
WHERE `id` = sqlc.arg(id);

-- name: DeleteWebhook :exec
DELETE FROM `Webhook` WHERE `id` = sqlc.arg(id);

-- name: DeleteWebhooksByOwner :exec
DELETE FROM `Webhook` WHERE `ownerId` = sqlc.arg(owner_id);
