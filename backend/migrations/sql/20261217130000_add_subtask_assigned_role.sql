-- +goose Up
-- Historical rows predate per-subtask owners and were run by the commander
-- chain, so this migration backfills them to commander. New subtasks always
-- pass assigned_role explicitly; runtime code must not rely on this default.
ALTER TABLE subtasks ADD COLUMN assigned_role TEXT NOT NULL DEFAULT 'commander';

-- +goose Down
ALTER TABLE subtasks DROP COLUMN assigned_role;
