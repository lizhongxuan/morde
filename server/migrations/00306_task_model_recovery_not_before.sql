-- +goose Up
ALTER TABLE task_model_recovery_schedules ADD COLUMN not_before timestamptz;

-- +goose Down
ALTER TABLE task_model_recovery_schedules DROP COLUMN not_before;
