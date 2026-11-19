-- +goose Up
-- A review on maintain can note the weight has drifted from the target it
-- began at, at most once every few weeks.
ALTER TABLE target_reviews ADD COLUMN drifted BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE target_reviews DROP COLUMN drifted;
