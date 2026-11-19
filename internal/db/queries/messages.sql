-- name: InsertInbound :one
-- Returns no rows when the message was already stored, so callers can skip
-- retried webhooks.
INSERT INTO messages (user_id, direction, body, provider_id, status, parts, cost_usd)
VALUES ($1, 'inbound', $2, $3, 'received', $4, $5)
ON CONFLICT (provider_id) DO NOTHING
RETURNING *;

-- name: InsertOutbound :one
-- reply_to is the inbound text this answers, or NULL for a text Fitbot
-- starts.
INSERT INTO messages (user_id, direction, body, status, reply_to)
VALUES (@user_id, 'outbound', @body, 'sending', sqlc.narg(reply_to))
RETURNING *;

-- name: MarkOutboundSent :exec
UPDATE messages SET provider_id = $2, status = 'queued', updated_at = now()
WHERE id = $1;

-- name: MarkOutboundFailed :exec
UPDATE messages SET status = 'failed', updated_at = now()
WHERE id = $1;

-- name: UpdateDelivery :execrows
UPDATE messages
SET status = $2,
    parts = COALESCE(sqlc.narg(parts), parts),
    cost_usd = COALESCE(sqlc.narg(cost_usd), cost_usd),
    updated_at = now()
WHERE provider_id = $1;

-- name: RecentMessages :many
-- The user's last messages up to the one with id through, oldest first, so
-- a reply never sees a text sent after the one it answers. A reply sits
-- right after the text it answers, wherever its id falls, and a reply to
-- through itself (an earlier run of the same text) is left out.
SELECT * FROM (
    SELECT * FROM messages
    WHERE user_id = $1 AND COALESCE(reply_to, id) <= sqlc.arg(through)::bigint
        AND (reply_to IS NULL OR reply_to < sqlc.arg(through)::bigint)
    ORDER BY COALESCE(reply_to, id) DESC, id DESC
    LIMIT $2
) recent
ORDER BY COALESCE(reply_to, id), id;

-- name: MarkInbound :exec
-- Sets an inbound text's status: answered once its reply is sent, or
-- missed.
UPDATE messages SET status = $2, updated_at = now()
WHERE id = $1 AND direction = 'inbound';

-- name: UnansweredTexts :many
-- Inbound texts from the given phones still waiting for a reply, oldest
-- first.
SELECT m.* FROM messages m JOIN users u ON u.id = m.user_id
WHERE m.direction = 'inbound' AND m.status = 'received' AND u.phone = ANY(sqlc.arg(phones)::text[])
ORDER BY m.id;

-- name: InsertLLMCall :exec
INSERT INTO llm_calls (message_id, model, input_tokens, output_tokens, latency_ms, cost_usd, error)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: CountMessages :one
SELECT count(*) FROM messages WHERE user_id = $1;
