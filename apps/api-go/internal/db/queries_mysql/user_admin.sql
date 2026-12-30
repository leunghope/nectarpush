-- Admin user-management writes (T3.6). All timestamps are Unix milliseconds.

-- name: UpdateUserManage :exec
UPDATE `User` SET
  `status` = CASE WHEN sqlc.arg(set_status) THEN sqlc.arg(status) ELSE `status` END,
  `role` = CASE WHEN sqlc.arg(set_role) THEN sqlc.arg(role) ELSE `role` END,
  `allowSendEmailToOthers` = CASE WHEN sqlc.arg(set_allow_send_email_to_others) THEN sqlc.arg(allow_send_email_to_others) ELSE `allowSendEmailToOthers` END,
  `allowSaveMessage` = CASE WHEN sqlc.arg(set_allow_save_message) THEN sqlc.arg(allow_save_message) ELSE `allowSaveMessage` END
WHERE `id` = sqlc.arg(id);
