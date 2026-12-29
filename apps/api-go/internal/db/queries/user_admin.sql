-- Admin user-management writes (T3.6). All timestamps are Unix milliseconds.

-- name: UpdateUserManage :one
UPDATE "User" SET
  "status" = CASE WHEN CAST(sqlc.arg(set_status) AS BOOLEAN) THEN sqlc.arg(status) ELSE "status" END,
  "role" = CASE WHEN CAST(sqlc.arg(set_role) AS BOOLEAN) THEN sqlc.arg(role) ELSE "role" END,
  "allowSendEmailToOthers" = CASE WHEN CAST(sqlc.arg(set_allow_send_email_to_others) AS BOOLEAN) THEN CAST(sqlc.arg(allow_send_email_to_others) AS BOOLEAN) ELSE "allowSendEmailToOthers" END,
  "allowSaveMessage" = CASE WHEN CAST(sqlc.arg(set_allow_save_message) AS BOOLEAN) THEN CAST(sqlc.arg(allow_save_message) AS BOOLEAN) ELSE "allowSaveMessage" END
WHERE "id" = sqlc.arg(id)
RETURNING *;