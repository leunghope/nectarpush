-- User queries. All timestamps are Unix milliseconds stored as INTEGER.

-- name: GetRootUser :one
SELECT * FROM "User" WHERE "role" = 'root' LIMIT 1;

-- name: GetUserByUsername :one
SELECT * FROM "User" WHERE "username" = sqlc.arg(username) AND "deletedAt" IS NULL LIMIT 1;

-- name: GetActiveUserByUsername :one
SELECT * FROM "User"
WHERE "username" = sqlc.arg(username) AND "deletedAt" IS NULL AND "status" = 'active'
LIMIT 1;

-- name: GetUserByID :one
SELECT * FROM "User" WHERE "id" = sqlc.arg(id) LIMIT 1;

-- name: GetActiveUserByID :one
SELECT * FROM "User" WHERE "id" = sqlc.arg(id) AND "deletedAt" IS NULL LIMIT 1;

-- name: GetDeletedUserByID :one
SELECT * FROM "User" WHERE "id" = sqlc.arg(id) AND "deletedAt" IS NOT NULL LIMIT 1;

-- name: GetUserForSession :one
SELECT * FROM "User"
WHERE "id" = sqlc.arg(id) AND "deletedAt" IS NULL AND "status" = 'active'
LIMIT 1;

-- name: GetUserByUsernameExcludingID :one
SELECT * FROM "User"
WHERE "username" = sqlc.arg(username) AND "deletedAt" IS NULL AND "id" <> sqlc.arg(id)
LIMIT 1;

-- name: GetUserByEmail :one
SELECT * FROM "User" WHERE "email" = CAST(sqlc.arg(email) AS TEXT) AND "deletedAt" IS NULL LIMIT 1;

-- name: GetUserByEmailAny :one
SELECT * FROM "User" WHERE "email" = CAST(sqlc.arg(email) AS TEXT) LIMIT 1;

-- name: GetUserByEmailExcludingID :one
SELECT * FROM "User" WHERE "email" = CAST(sqlc.arg(email) AS TEXT) AND "id" <> sqlc.arg(id) LIMIT 1;

-- name: ListUsers :many
SELECT * FROM "User"
WHERE (CAST(sqlc.arg(include_deleted) AS BOOLEAN) OR "deletedAt" IS NULL)
  AND (
    CAST(sqlc.arg(keyword) AS TEXT) = ''
    OR LOWER("username") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%'
    OR LOWER("displayName") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%'
  )
ORDER BY "id" ASC
LIMIT CAST(sqlc.arg(page_limit) AS BIGINT) OFFSET CAST(sqlc.arg(page_offset) AS BIGINT);

-- name: CountUsers :one
SELECT COUNT(*) FROM "User"
WHERE (CAST(sqlc.arg(include_deleted) AS BOOLEAN) OR "deletedAt" IS NULL)
  AND (
    CAST(sqlc.arg(keyword) AS TEXT) = ''
    OR LOWER("username") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%'
    OR LOWER("displayName") LIKE '%' || LOWER(CAST(sqlc.arg(keyword) AS TEXT)) || '%'
  );

-- name: ListUsersWithAccessToken :many
SELECT "id", "accessToken" FROM "User"
WHERE "deletedAt" IS NULL AND "accessToken" IS NOT NULL;

-- name: CreateUser :one
INSERT INTO "User" (
  "username", "displayName", "passwordHash", "role", "email",
  "mustChangePassword", "allowSendEmailToOthers", "allowSaveMessage", "createdAt"
) VALUES (
  sqlc.arg(username),
  sqlc.arg(display_name),
  sqlc.narg(password_hash),
  sqlc.arg(role),
  sqlc.narg(email),
  CAST(sqlc.arg(must_change_password) AS BOOLEAN),
  CAST(sqlc.arg(allow_send_email_to_others) AS BOOLEAN),
  CAST(sqlc.arg(allow_save_message) AS BOOLEAN),
  sqlc.arg(created_at)
)
RETURNING *;

-- name: UpdateUserAdmin :one
UPDATE "User" SET
  "username" = CASE WHEN CAST(sqlc.arg(set_username) AS BOOLEAN) THEN sqlc.arg(username) ELSE "username" END,
  "displayName" = CASE WHEN CAST(sqlc.arg(set_display_name) AS BOOLEAN) THEN sqlc.arg(display_name) ELSE "displayName" END,
  "passwordHash" = CASE WHEN CAST(sqlc.arg(set_password_hash) AS BOOLEAN) THEN CAST(sqlc.arg(password_hash) AS TEXT) ELSE "passwordHash" END,
  "mustChangePassword" = CASE WHEN CAST(sqlc.arg(set_must_change_password) AS BOOLEAN) THEN CAST(sqlc.arg(must_change_password) AS BOOLEAN) ELSE "mustChangePassword" END,
  "sessionsRevokedAt" = CASE WHEN CAST(sqlc.arg(set_sessions_revoked_at) AS BOOLEAN) THEN sqlc.narg(sessions_revoked_at) ELSE "sessionsRevokedAt" END
WHERE "id" = sqlc.arg(id)
RETURNING *;

-- name: UpdateMeProfile :one
UPDATE "User" SET
  "username" = CASE WHEN CAST(sqlc.arg(set_username) AS BOOLEAN) THEN sqlc.arg(username) ELSE "username" END,
  "displayName" = CASE WHEN CAST(sqlc.arg(set_display_name) AS BOOLEAN) THEN sqlc.arg(display_name) ELSE "displayName" END,
  "defaultChannel" = CASE WHEN CAST(sqlc.arg(set_default_channel) AS BOOLEAN) THEN sqlc.narg(default_channel) ELSE "defaultChannel" END,
  "email" = CASE WHEN CAST(sqlc.arg(set_email) AS BOOLEAN) THEN sqlc.narg(email) ELSE "email" END,
  "passwordHash" = CASE WHEN CAST(sqlc.arg(set_password_hash) AS BOOLEAN) THEN CAST(sqlc.arg(password_hash) AS TEXT) ELSE "passwordHash" END,
  "mustChangePassword" = CASE WHEN CAST(sqlc.arg(set_must_change_password) AS BOOLEAN) THEN CAST(sqlc.arg(must_change_password) AS BOOLEAN) ELSE "mustChangePassword" END
WHERE "id" = sqlc.arg(id)
RETURNING *;

-- name: SoftDeleteUser :exec
UPDATE "User" SET
  "username" = sqlc.arg(username),
  "email" = NULL,
  "passwordHash" = NULL,
  "accessToken" = NULL,
  "displayName" = sqlc.arg(display_name),
  "status" = 'disabled',
  "deletedAt" = CAST(sqlc.arg(deleted_at) AS BIGINT)
WHERE "id" = sqlc.arg(id);

-- name: RestoreUser :exec
UPDATE "User" SET
  "username" = sqlc.arg(username),
  "status" = 'active',
  "deletedAt" = NULL,
  "sessionsRevokedAt" = CAST(sqlc.arg(sessions_revoked_at) AS BIGINT)
WHERE "id" = sqlc.arg(id);

-- name: SetUserPassword :exec
UPDATE "User" SET
  "passwordHash" = CAST(sqlc.arg(password_hash) AS TEXT),
  "mustChangePassword" = CAST(sqlc.arg(must_change_password) AS BOOLEAN),
  "sessionsRevokedAt" = CAST(sqlc.arg(sessions_revoked_at) AS BIGINT)
WHERE "id" = sqlc.arg(id);

-- name: SetUserAccessToken :exec
UPDATE "User" SET "accessToken" = CAST(sqlc.arg(access_token) AS TEXT) WHERE "id" = sqlc.arg(id);

-- name: SetUserDefaultChannel :exec
UPDATE "User" SET "defaultChannel" = sqlc.narg(default_channel) WHERE "id" = sqlc.arg(id);