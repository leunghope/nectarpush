-- EmailCode queries. Timestamps are Unix milliseconds stored as INTEGER.

-- name: CreateEmailCode :one
INSERT INTO "EmailCode" ("email", "code", "purpose", "token", "expiresAt", "createdAt")
VALUES (
  sqlc.arg(email),
  sqlc.arg(code),
  sqlc.arg(purpose),
  sqlc.narg(token),
  sqlc.arg(expires_at),
  sqlc.arg(created_at)
)
RETURNING *;

-- name: GetLatestEmailCodeByToken :one
SELECT * FROM "EmailCode"
WHERE "email" = sqlc.arg(email)
  AND "purpose" = sqlc.arg(purpose)
  AND "token" = CAST(sqlc.arg(token) AS TEXT)
  AND "used" = FALSE
ORDER BY "id" DESC
LIMIT 1;

-- name: GetLatestEmailCode :one
SELECT * FROM "EmailCode"
WHERE "email" = sqlc.arg(email)
  AND "purpose" = sqlc.arg(purpose)
  AND "used" = FALSE
ORDER BY "id" DESC
LIMIT 1;

-- name: MarkEmailCodeUsed :execrows
UPDATE "EmailCode" SET "used" = TRUE
WHERE "id" = sqlc.arg(id) AND "used" = FALSE AND "expiresAt" >= sqlc.arg(now_ms);
