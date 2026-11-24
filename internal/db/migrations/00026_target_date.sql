-- +goose Up
ALTER TABLE body_states ADD COLUMN target_date DATE;
COMMENT ON COLUMN body_states.target_date IS
    'The day the user wants to reach their target weight by, when set_state worked the rate out from it; NULL otherwise.';

-- +goose Down
ALTER TABLE body_states DROP COLUMN target_date;
