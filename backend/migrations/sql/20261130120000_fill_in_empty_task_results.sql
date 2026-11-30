-- +goose Up
-- A task closed with an empty result reads as a flow that did nothing. Every
-- one of these rows already has the reason on its own report row -- the run
-- stopped on an error, and the error names the step that gave up -- so the
-- result is filled from that row rather than invented here.
UPDATE tasks t
SET result = concat(
        'This task closed without a write-up: ',
        (SELECT m.message
         FROM msglogs m
         WHERE m.task_id = t.id AND m.type = 'report' AND m.message LIKE 'The task stopped on an error:%'
         ORDER BY m.id DESC
         LIMIT 1),
        '. The work it did is recorded on its subtasks and in its message log.'
    )
WHERE t.result = ''
  AND t.status IN ('finished', 'failed')
  AND EXISTS (
      SELECT 1 FROM msglogs m
      WHERE m.task_id = t.id AND m.type = 'report' AND m.message LIKE 'The task stopped on an error:%'
  );

-- The rest have no report row to borrow from, so the row says what is known
-- about it and where the evidence still sits.
UPDATE tasks t
SET result = concat(
        'This task closed without a write-up: the run ended before anything '
        'could be written up, and no error was recorded for it on this task. '
        'Its subtasks (',
        (SELECT count(*) FROM subtasks s WHERE s.task_id = t.id),
        ') and its message log hold what it did.'
    )
WHERE t.result = ''
  AND t.status IN ('finished', 'failed');

-- +goose Down
-- The text above replaced a blank, and there is no earlier value to restore.
-- Removing it is the only faithful way back.
UPDATE tasks
SET result = ''
WHERE result LIKE 'This task closed without a write-up:%';
