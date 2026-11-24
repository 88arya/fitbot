-- +goose Up
-- The Monday review works out targets again when the average weight has
-- moved far enough since they were last worked out.
ALTER TABLE target_changes DROP CONSTRAINT target_changes_reason_check;
ALTER TABLE target_changes ADD CONSTRAINT target_changes_reason_check
    CHECK (reason IN ('plan', 'profile', 'goal', 'review', 'undo', 'weight'));

-- +goose Down
DELETE FROM target_changes WHERE reason = 'weight';
ALTER TABLE target_changes DROP CONSTRAINT target_changes_reason_check;
ALTER TABLE target_changes ADD CONSTRAINT target_changes_reason_check
    CHECK (reason IN ('plan', 'profile', 'goal', 'review', 'undo'));
