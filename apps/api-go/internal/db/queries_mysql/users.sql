-- User queries. All timestamps are Unix milliseconds stored as INTEGER.

-- name: GetRootUser :one
SELECT * FROM `User` WHERE `role` = 'root' LIMIT 1;

-- name: GetUserByUsername :one
SELECT * FROM `User` WHERE `username` = sqlc.arg(username) AND `deletedAt` IS NULL LIMIT 1;

-- name: GetActiveUserByUsername :one
SELECT * FROM `User`
WHERE `username` = sqlc.arg(username) AND `deletedAt` IS NULL AND `status` = 'active'
LIMIT 1;

-- name: GetUserByID :one
SELECT * FROM `User` WHERE `id` = sqlc.arg(id) LIMIT 1;

-- name: GetActiveUserByID :one
SELECT * FROM `User` WHERE `id` = sqlc.arg(id) AND `deletedAt` IS NULL LIMIT 1;

-- name: GetDeletedUserByID :one
SELECT * FROM `User` WHERE `id` = sqlc.arg(id) AND `deletedAt` IS NOT NULL LIMIT 1;

-- name: GetUserForSession :one
SELECT * FROM `User`
WHERE `id` = sqlc.arg(id) AND `deletedAt` IS NULL AND `status` = 'active'
LIMIT 1;

-- name: GetUserByUsernameExcludingID :one
SELECT * FROM `User`
WHERE `username` = sqlc.arg(username) AND `deletedAt` IS NULL AND `id` <> sqlc.arg(id)
LIMIT 1;

-- name: GetUserByEmail :one
SELECT * FROM `User` WHERE `email` = sqlc.arg(email) AND `deletedAt` IS NULL LIMIT 1;

-- name: GetUserByEmailAny :one
SELECT * FROM `User` WHERE `email` = sqlc.arg(email) LIMIT 1;

-- name: GetUserByEmailExcludingID :one
SELECT * FROM `User` WHERE `email` = sqlc.arg(email) AND `id` <> sqlc.arg(id) LIMIT 1;

-- name: ListUsers :many
SELECT * FROM `User`
WHERE (sqlc.arg(include_deleted) OR `deletedAt` IS NULL)
  AND (
    sqlc.arg(keyword) = ''
    OR LOWER(`username`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%')
    OR LOWER(`displayName`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%')
  )
ORDER BY `id` ASC
LIMIT ? OFFSET ?;

-- name: CountUsers :one
SELECT COUNT(*) FROM `User`
WHERE (sqlc.arg(include_deleted) OR `deletedAt` IS NULL)
  AND (
    sqlc.arg(keyword) = ''
    OR LOWER(`username`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%')
    OR LOWER(`displayName`) LIKE CONCAT('%', LOWER(sqlc.arg(keyword)), '%')
  );

-- name: ListUsersWithAccessToken :many
SELECT `id`, `accessToken` FROM `User`
WHERE `deletedAt` IS NULL AND `accessToken` IS NOT NULL;

-- name: CreateUser :execlastid
INSERT INTO `User` (
  `username`, `displayName`, `passwordHash`, `role`, `email`,
  `mustChangePassword`, `allowSendEmailToOthers`, `allowSaveMessage`, `createdAt`
) VALUES (
  sqlc.arg(username),
  sqlc.arg(display_name),
  sqlc.narg(password_hash),
  sqlc.arg(role),
  sqlc.narg(email),
  sqlc.arg(must_change_password),
  sqlc.arg(allow_send_email_to_others),
  sqlc.arg(allow_save_message),
  sqlc.arg(created_at)
);

-- name: UpdateUserAdmin :exec
UPDATE `User` SET
  `username` = CASE WHEN sqlc.arg(set_username) THEN sqlc.arg(username) ELSE `username` END,
  `displayName` = CASE WHEN sqlc.arg(set_display_name) THEN sqlc.arg(display_name) ELSE `displayName` END,
  `passwordHash` = CASE WHEN sqlc.arg(set_password_hash) THEN sqlc.arg(password_hash) ELSE `passwordHash` END,
  `mustChangePassword` = CASE WHEN sqlc.arg(set_must_change_password) THEN sqlc.arg(must_change_password) ELSE `mustChangePassword` END,
  `sessionsRevokedAt` = CASE WHEN sqlc.arg(set_sessions_revoked_at) THEN sqlc.narg(sessions_revoked_at) ELSE `sessionsRevokedAt` END
WHERE `id` = sqlc.arg(id);

-- name: UpdateMeProfile :exec
UPDATE `User` SET
  `username` = CASE WHEN sqlc.arg(set_username) THEN sqlc.arg(username) ELSE `username` END,
  `displayName` = CASE WHEN sqlc.arg(set_display_name) THEN sqlc.arg(display_name) ELSE `displayName` END,
  `defaultChannel` = CASE WHEN sqlc.arg(set_default_channel) THEN sqlc.narg(default_channel) ELSE `defaultChannel` END,
  `email` = CASE WHEN sqlc.arg(set_email) THEN sqlc.narg(email) ELSE `email` END,
  `passwordHash` = CASE WHEN sqlc.arg(set_password_hash) THEN sqlc.arg(password_hash) ELSE `passwordHash` END,
  `mustChangePassword` = CASE WHEN sqlc.arg(set_must_change_password) THEN sqlc.arg(must_change_password) ELSE `mustChangePassword` END
WHERE `id` = sqlc.arg(id);

-- name: SoftDeleteUser :exec
UPDATE `User` SET
  `username` = sqlc.arg(username),
  `email` = NULL,
  `passwordHash` = NULL,
  `accessToken` = NULL,
  `displayName` = sqlc.arg(display_name),
  `status` = 'disabled',
  `deletedAt` = CAST(sqlc.arg(deleted_at) AS SIGNED)
WHERE `id` = sqlc.arg(id);

-- name: RestoreUser :exec
UPDATE `User` SET
  `username` = sqlc.arg(username),
  `status` = 'active',
  `deletedAt` = NULL,
  `sessionsRevokedAt` = CAST(sqlc.arg(sessions_revoked_at) AS SIGNED)
WHERE `id` = sqlc.arg(id);

-- name: SetUserPassword :exec
UPDATE `User` SET
  `passwordHash` = sqlc.arg(password_hash),
  `mustChangePassword` = sqlc.arg(must_change_password),
  `sessionsRevokedAt` = CAST(sqlc.arg(sessions_revoked_at) AS SIGNED)
WHERE `id` = sqlc.arg(id);

-- name: SetUserAccessToken :exec
UPDATE `User` SET `accessToken` = sqlc.arg(access_token) WHERE `id` = sqlc.arg(id);

-- name: SetUserDefaultChannel :exec
UPDATE `User` SET `defaultChannel` = sqlc.narg(default_channel) WHERE `id` = sqlc.arg(id);
