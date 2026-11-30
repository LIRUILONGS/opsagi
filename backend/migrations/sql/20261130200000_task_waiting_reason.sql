-- +goose Up
-- A task parked as waiting says one thing and means two: a run the operator
-- stopped, and a run that asked a question nobody has answered. The watchdog
-- replays a waiting flow whose newest task failed, which is the second
-- meaning; a stop that walked over a failed task therefore looked replayable
-- and lost its pause on the next scan.
ALTER TABLE tasks ADD COLUMN waiting_reason TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE tasks DROP COLUMN waiting_reason;
