-- Channel queries. Timestamps are Unix milliseconds stored as INTEGER.

-- name: ListChannelsByOwner :many
SELECT * FROM `Channel`
WHERE `ownerId` = sqlc.arg(owner_id)
  AND (sqlc.arg(keyword) = '' OR LOWER(`name`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%'))
ORDER BY `id` ASC;

-- name: GetChannelByIDAndOwner :one
SELECT * FROM `Channel`
WHERE `id` = sqlc.arg(id) AND `ownerId` = sqlc.arg(owner_id)
LIMIT 1;

-- name: GetChannelByOwnerAndName :one
SELECT * FROM `Channel`
WHERE `ownerId` = sqlc.arg(owner_id) AND `name` = sqlc.arg(name)
LIMIT 1;

-- name: GetChannelByOwnerAndType :one
SELECT * FROM `Channel`
WHERE `ownerId` = sqlc.arg(owner_id) AND `type` = sqlc.arg(type)
LIMIT 1;

-- name: CreateChannel :execlastid
INSERT INTO `Channel` (
  `ownerId`, `name`, `type`, `description`, `enabled`, `config`, `accessToken`, `createdAt`
) VALUES (
  sqlc.arg(owner_id),
  sqlc.arg(name),
  sqlc.arg(type),
  sqlc.narg(description),
  sqlc.arg(enabled),
  sqlc.arg(config),
  sqlc.narg(access_token),
  sqlc.arg(created_at)
);

-- name: GetChannelByID :one
SELECT * FROM `Channel` WHERE `id` = sqlc.arg(id) LIMIT 1;

-- name: UpdateChannel :exec
UPDATE `Channel` SET
  `name` = CASE WHEN sqlc.arg(set_name) THEN sqlc.arg(name) ELSE `name` END,
  `description` = CASE WHEN sqlc.arg(set_description) THEN sqlc.narg(description) ELSE `description` END,
  `enabled` = CASE WHEN sqlc.arg(set_enabled) THEN sqlc.arg(enabled) ELSE `enabled` END,
  `config` = CASE WHEN sqlc.arg(set_config) THEN sqlc.arg(config) ELSE `config` END,
  `accessToken` = CASE WHEN sqlc.arg(set_access_token) THEN sqlc.narg(access_token) ELSE `accessToken` END
WHERE `id` = sqlc.arg(id);

-- name: SetChannelAccessToken :exec
UPDATE `Channel` SET `accessToken` = sqlc.arg(access_token) WHERE `id` = sqlc.arg(id);

-- name: UpdateChannelEmailSync :exec
UPDATE `Channel` SET
  `config` = sqlc.arg(config),
  `enabled` = sqlc.arg(enabled)
WHERE `id` = sqlc.arg(id);


-- name: DeleteChannel :exec
DELETE FROM `Channel` WHERE `id` = sqlc.arg(id);

-- name: DeleteChannelsByOwner :exec
DELETE FROM `Channel` WHERE `ownerId` = sqlc.arg(owner_id);

-- name: DetachMessagesFromChannel :exec
UPDATE `Message` SET `channelId` = NULL WHERE `channelId` = sqlc.arg(channel_id);

-- name: DetachMessageDeliveriesFromChannel :exec
UPDATE `MessageDelivery` SET `channelId` = NULL WHERE `channelId` = sqlc.arg(channel_id);

-- name: RenameUserDefaultChannel :exec
UPDATE `User` SET `defaultChannel` = sqlc.arg(new_name)
WHERE `id` = sqlc.arg(owner_id) AND `defaultChannel` = sqlc.arg(old_name);

-- name: RenameWebhookTargetChannel :exec
UPDATE `Webhook` SET `targetChannel` = sqlc.arg(new_name)
WHERE `ownerId` = sqlc.arg(owner_id) AND `targetChannel` = sqlc.arg(old_name);

-- name: ChannelReferences :one
SELECT
  (SELECT COUNT(*) FROM `User` WHERE `User`.`id` = sqlc.arg(owner_id) AND `User`.`defaultChannel` = sqlc.arg(default_name))
  + (SELECT COUNT(*) FROM `Webhook` WHERE `Webhook`.`ownerId` = sqlc.arg(owner_id) AND `Webhook`.`targetChannel` = sqlc.arg(target_name));
