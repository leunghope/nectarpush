-- MessageDelivery queries. Timestamps are Unix milliseconds stored as INTEGER.

-- name: ListDeliveriesByMessageID :many
SELECT * FROM `MessageDelivery`
WHERE `messageId` = sqlc.arg(message_id)
ORDER BY `id` ASC;

-- name: CreateDelivery :execlastid
INSERT INTO `MessageDelivery` (
  `messageId`, `channelId`, `channelName`, `status`, `latencyMs`, `error`, `createdAt`
) VALUES (
  sqlc.arg(message_id),
  sqlc.narg(channel_id),
  sqlc.arg(channel_name),
  sqlc.arg(status),
  sqlc.narg(latency_ms),
  sqlc.narg(error),
  sqlc.arg(created_at)
);

-- name: ResetDeliveryPending :execrows
UPDATE `MessageDelivery`
SET `status` = 'pending', `error` = NULL
WHERE `id` = sqlc.arg(id) AND `status` = 'failed';

-- name: GetDeliveryByID :one
SELECT * FROM `MessageDelivery` WHERE `id` = sqlc.arg(id) LIMIT 1;

-- name: FinishDelivery :exec
UPDATE `MessageDelivery` SET
  `status` = sqlc.arg(status),
  `latencyMs` = sqlc.narg(latency_ms),
  `error` = sqlc.narg(error)
WHERE `id` = sqlc.arg(id);
