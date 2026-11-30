-- +goose Up
-- A tool call whose handler never returned kept its row `running` after the
-- subtask finished, so the transcript shows a tool still working under work
-- that is over. The executor now closes the row on the way out; these rows were
-- opened before it did, and nothing will ever visit them again.
UPDATE toolcalls tc
SET status = 'failed',
    result = 'The call did not finish: the run it belonged to ended while the tool was still working.',
    duration_seconds = GREATEST(0, EXTRACT(EPOCH FROM (s.updated_at - tc.created_at))),
    updated_at = s.updated_at
FROM subtasks s
WHERE s.id = tc.subtask_id
  AND tc.status = 'running'
  AND s.status IN ('finished', 'failed');

-- +goose Down
-- The rows were stranded, and nothing recorded how they ended. The status the
-- rewrite replaced is the only part that can be restored.
UPDATE toolcalls
SET status = 'running',
    result = '',
    duration_seconds = 0
WHERE result = 'The call did not finish: the run it belonged to ended while the tool was still working.';
