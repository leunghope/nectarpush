-- Option queries. Option is a key/value settings table.

-- name: ListOptions :many
SELECT `key`, `value` FROM `Option` ORDER BY `key` ASC;

-- name: UpsertOption :exec
INSERT INTO `Option` (`key`, `value`)
VALUES (sqlc.arg(option_key), sqlc.arg(option_value))
ON DUPLICATE KEY UPDATE `value` = VALUES(`value`);