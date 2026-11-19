-- +goose Up
-- The inbound text an outbound reply answers, so a history shows each reply
-- right after its text even when a newer text came in while it was written.
-- Older replies keep their place by id.
ALTER TABLE messages ADD COLUMN reply_to BIGINT REFERENCES messages (id);
CREATE INDEX messages_user_thread ON messages (user_id, (COALESCE(reply_to, id)) DESC, id DESC);

-- +goose Down
DROP INDEX messages_user_thread;
ALTER TABLE messages DROP COLUMN reply_to;
