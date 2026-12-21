package controller

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"opsagi/pkg/database"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The shared controller test fakes embed database.Querier for interface
// compatibility. These adapters implement the conditional result writes used by
// the closeStored* paths, so the tests exercise the same contract as the
// generated SQL.

func (q *settleFakeQuerier) UpdateTaskResultIfEmpty(
	ctx context.Context, arg database.UpdateTaskResultIfEmptyParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	if strings.TrimSpace(q.result) != "" {
		return database.Task{}, sql.ErrNoRows
	}
	q.result = arg.Result

	return database.Task{ID: arg.ID, Status: q.taskState, Result: arg.Result}, nil
}

func (f *finishFakeQuerier) UpdateTaskResultIfEmpty(
	ctx context.Context, arg database.UpdateTaskResultIfEmptyParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	for i := range f.tasks {
		if f.tasks[i].ID != arg.ID {
			continue
		}
		if strings.TrimSpace(f.tasks[i].Result) != "" {
			return database.Task{}, sql.ErrNoRows
		}
		f.taskResult = append(f.taskResult, database.UpdateTaskResultParams{Result: arg.Result, ID: arg.ID})
		if f.taskResultErr != nil {
			return database.Task{}, f.taskResultErr
		}
		f.tasks[i].Result = arg.Result

		return f.tasks[i], nil
	}

	return database.Task{}, sql.ErrNoRows
}

func (f *finishFakeQuerier) UpdateSubtaskResultIfEmpty(
	ctx context.Context, arg database.UpdateSubtaskResultIfEmptyParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	for taskID, subtasks := range f.subtasks {
		for i := range subtasks {
			if subtasks[i].ID != arg.ID {
				continue
			}
			if strings.TrimSpace(subtasks[i].Result) != "" {
				return database.Subtask{}, sql.ErrNoRows
			}
			f.subtaskResult = append(f.subtaskResult, database.UpdateSubtaskResultParams{Result: arg.Result, ID: arg.ID})
			f.subtaskWrites = append(f.subtaskWrites, subtaskWriteEvent{kind: "result", id: arg.ID})
			if f.subtaskResultErr != nil && (f.subtaskResultErrID == 0 || f.subtaskResultErrID == arg.ID) {
				return database.Subtask{}, f.subtaskResultErr
			}
			subtasks[i].Result = arg.Result
			f.subtasks[taskID] = subtasks

			return subtasks[i], nil
		}
	}

	return database.Subtask{}, sql.ErrNoRows
}

func (f *watchdogFakeQuerier) UpdateTaskResultIfEmpty(
	ctx context.Context, arg database.UpdateTaskResultIfEmptyParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	for i := range f.tasks {
		if f.tasks[i].ID != arg.ID {
			continue
		}
		if strings.TrimSpace(f.tasks[i].Result) != "" {
			return database.Task{}, sql.ErrNoRows
		}
		f.taskResult = append(f.taskResult, database.UpdateTaskResultParams{Result: arg.Result, ID: arg.ID})
		f.tasks[i].Result = arg.Result

		return f.tasks[i], nil
	}

	return database.Task{}, sql.ErrNoRows
}

func (f *watchdogFakeQuerier) UpdateSubtaskResultIfEmpty(
	ctx context.Context, arg database.UpdateSubtaskResultIfEmptyParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	for taskID, subtasks := range f.subtasks {
		for i := range subtasks {
			if subtasks[i].ID != arg.ID {
				continue
			}
			if strings.TrimSpace(subtasks[i].Result) != "" {
				return database.Subtask{}, sql.ErrNoRows
			}
			f.subtaskResult = append(f.subtaskResult, database.UpdateSubtaskResultParams{Result: arg.Result, ID: arg.ID})
			f.subtaskWrites = append(f.subtaskWrites, subtaskWriteEvent{kind: "result", id: arg.ID})
			if f.subtaskResultErr != nil {
				return database.Subtask{}, f.subtaskResultErr
			}
			subtasks[i].Result = arg.Result
			f.subtasks[taskID] = subtasks

			return subtasks[i], nil
		}
	}

	return database.Subtask{}, sql.ErrNoRows
}

func (q *terminalSubtaskQuerier) UpdateSubtaskResultIfEmpty(
	ctx context.Context, arg database.UpdateSubtaskResultIfEmptyParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	if strings.TrimSpace(q.result) != "" {
		return database.Subtask{}, sql.ErrNoRows
	}
	q.writes = append(q.writes, subtaskWriteEvent{kind: "result", id: arg.ID})
	if q.resultErr != nil {
		return database.Subtask{}, q.resultErr
	}
	q.result = arg.Result

	return database.Subtask{ID: 1, Status: q.status, Result: arg.Result}, nil
}

type racingTaskResultQuerier struct {
	settleFakeQuerier

	raced bool
}

func (q *racingTaskResultQuerier) UpdateTaskResultIfEmpty(
	ctx context.Context, arg database.UpdateTaskResultIfEmptyParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	if !q.raced {
		q.raced = true
		q.result = "real diagnosis written concurrently"

		return database.Task{}, sql.ErrNoRows
	}

	return q.settleFakeQuerier.UpdateTaskResultIfEmpty(ctx, arg)
}

type racingSubtaskResultQuerier struct {
	terminalSubtaskQuerier

	raced bool
}

func (q *racingSubtaskResultQuerier) UpdateSubtaskResultIfEmpty(
	ctx context.Context, arg database.UpdateSubtaskResultIfEmptyParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	if !q.raced {
		q.raced = true
		q.result = "real diagnosis written concurrently"

		return database.Subtask{}, sql.ErrNoRows
	}

	return q.terminalSubtaskQuerier.UpdateSubtaskResultIfEmpty(ctx, arg)
}

func TestCloseStoredTask_DoesNotOverwriteAResultWrittenAfterTheEmptyRead(t *testing.T) {
	t.Parallel()

	q := &racingTaskResultQuerier{
		settleFakeQuerier: settleFakeQuerier{taskState: database.TaskStatusRunning},
	}

	closed, err := closeStoredTask(
		context.Background(), q,
		database.Task{ID: 5, Status: database.TaskStatusRunning},
		database.TaskStatusFinished,
		"fallback that must not replace the concurrent result",
	)

	require.NoError(t, err)
	assert.Equal(t, "real diagnosis written concurrently", q.result)
	assert.Equal(t, database.TaskStatusFinished, closed.Status)
	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, database.TaskStatusFinished, q.taskStatus[0].Status,
		"a real result written concurrently must still allow the requested terminal status")
}

func TestCloseStoredSubtask_DoesNotOverwriteAResultWrittenAfterTheEmptyRead(t *testing.T) {
	t.Parallel()

	q := &racingSubtaskResultQuerier{
		terminalSubtaskQuerier: terminalSubtaskQuerier{status: database.SubtaskStatusRunning},
	}

	closed, err := closeStoredSubtask(
		context.Background(), q,
		database.Subtask{ID: 1, Status: database.SubtaskStatusRunning},
		database.SubtaskStatusFinished,
		"fallback that must not replace the concurrent result",
	)

	require.NoError(t, err)
	assert.Equal(t, "real diagnosis written concurrently", q.result)
	assert.Equal(t, "real diagnosis written concurrently", closed.Result)
	assert.Equal(t, []subtaskWriteEvent{{kind: "status", id: 1}}, q.writes,
		"the fallback must not be written once the concurrent result wins")
}
