-- OAuthBinding queries. Timestamps are Unix milliseconds stored as INTEGER.

-- name: GetOAuthBindingByProviderAndOauthID :one
SELECT * FROM "OAuthBinding"
WHERE "provider" = sqlc.arg(provider) AND "oauthId" = sqlc.arg(oauth_id)
LIMIT 1;

-- name: GetOAuthBindingByUserAndProvider :one
SELECT * FROM "OAuthBinding"
WHERE "userId" = sqlc.arg(user_id) AND "provider" = sqlc.arg(provider)
LIMIT 1;

-- name: ListOAuthBindingsByUser :many
SELECT * FROM "OAuthBinding"
WHERE "userId" = sqlc.arg(user_id)
ORDER BY "id" ASC;

-- name: CreateOAuthBinding :one
INSERT INTO "OAuthBinding" ("userId", "provider", "oauthId", "createdAt")
VALUES (
  sqlc.arg(user_id),
  sqlc.arg(provider),
  sqlc.arg(oauth_id),
  sqlc.arg(created_at)
)
RETURNING *;

-- name: DeleteOAuthBinding :exec
DELETE FROM "OAuthBinding" WHERE "id" = sqlc.arg(id);

-- name: DeleteOAuthBindingsByUser :exec
DELETE FROM "OAuthBinding" WHERE "userId" = sqlc.arg(user_id);