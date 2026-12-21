package controller

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"opsagi/pkg/database"
	"opsagi/pkg/docker"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFlowFinish_FinishUnloadedFlow_ClosesTheFlowAndWhatItLeftOpen(t *testing.T) {
	t.Parallel()

	const flowID = int64(7)

	newQuerier := func() *finishFakeQuerier {
		return &finishFakeQuerier{
			flow: database.Flow{ID: flowID, UserID: 3, Status: database.FlowStatusRunning},
			tasks: []database.Task{
				{ID: 11, Status: database.TaskStatusRunning},
				{ID: 12, Status: database.TaskStatusFinished},
				{ID: 13, Status: database.TaskStatusFinished},
			},
			subtasks: map[int64][]database.Subtask{
				11: {{ID: 21, Status: database.SubtaskStatusRunning}},
				13: {{ID: 23, Status: database.SubtaskStatusRunning}},
			},
			assistants: []database.Assistant{
				{ID: 31, Status: database.AssistantStatusRunning},
				{ID: 32, Status: database.AssistantStatusFinished},
			},
			containers: []database.Container{
				{ID: 41, Status: database.ContainerStatusRunning, LocalID: sql.NullString{String: "cid-41", Valid: true}},
				{ID: 42, Status: database.ContainerStatusDeleted, LocalID: sql.NullString{String: "cid-42", Valid: true}},
			},
		}
	}
	finish := func(q *finishFakeQuerier, dockerErr error) (*cascadeFakePublisher, *finishFakeDocker, error) {
		fc, pub, dkr := newFinishController(q)
		dkr.err = dockerErr

		return pub, dkr, fc.FinishFlow(context.Background(), flowID)
	}
	finished := []database.UpdateFlowStatusParams{{Status: database.FlowStatusFinished, ID: flowID}}

	t.Run("a running flow is closed with every task, subtask and assistant it left open", func(t *testing.T) {
		t.Parallel()

		q := newQuerier()
		pub, dkr, err := finish(q, nil)

		require.NoError(t, err, "a flow whose provider stopped resolving is still closable")
		assert.Equal(t, finished, q.flowStatus)
		assert.Equal(t, []database.UpdateTaskStatusParams{{Status: database.TaskStatusFailed, ID: 11}}, q.taskStatus,
			"a task with no write-up is failed, not finished")
		assert.Equal(t, []database.UpdateSubtaskStatusParams{
			{Status: database.SubtaskStatusFinished, ID: 21},
			{Status: database.SubtaskStatusFinished, ID: 23},
		}, q.subtaskStatus)
		require.Len(t, q.subtaskResult, 2, "every open subtask must receive a result before its status is written")
		assert.Contains(t, q.subtaskResult[0].Result, "flow 7")
		assert.Contains(t, q.subtaskResult[1].Result, "flow 7")
		assert.Equal(t, []subtaskWriteEvent{
			{kind: "result", id: 21},
			{kind: "status", id: 21},
			{kind: "result", id: 23},
			{kind: "status", id: 23},
		}, q.subtaskWrites, "a terminal status must never be written before the subtask result")
		require.Len(t, q.taskResult, 3, "every task, including already terminal ones, gets a result before publication")
		require.Len(t, pub.taskUpdated, 3)
		for i, wantID := range []int64{11, 12, 13} {
			assert.Equal(t, wantID, pub.taskUpdated[i].ID)
			if wantID == 11 {
				assert.Equal(t, database.TaskStatusFailed, pub.taskUpdated[i].Status)
			} else {
				assert.Equal(t, database.TaskStatusFinished, pub.taskUpdated[i].Status)
			}
			assert.NotEmpty(t, pub.taskUpdated[i].Result, "a published terminal task must always have a readable result")
		}
		require.Len(t, pub.taskSubtasks[2], 1)
		assert.Equal(t, int64(23), pub.taskSubtasks[2][0].ID)
		assert.Equal(t, database.SubtaskStatusFinished, pub.taskSubtasks[2][0].Status)
		assert.NotEmpty(t, pub.taskSubtasks[2][0].Result)
		assert.Equal(t, []database.UpdateAssistantStatusParams{{Status: database.AssistantStatusFinished, ID: 31}},
			q.assistantStatus, "only the unfinished assistant is closed")
		require.Len(t, pub.assistantUpdated, 1)
		assert.Equal(t, int64(31), pub.assistantUpdated[0].ID)
		assert.Equal(t, []string{"cid-41"}, dkr.removed, "an already deleted container is not purged again")
		require.Len(t, pub.flowUpdated, 1, "the client learns the flow is finished")
		assert.Equal(t, database.FlowStatusFinished, pub.flowUpdated[0].Status)
	})

	t.Run("a container query that fails once is read again for the event", func(t *testing.T) {
		t.Parallel()

		q := newQuerier()
		q.containersErr = errors.New("containers are unreadable")
		q.containersErrOnce = true
		pub, dkr, err := finish(q, nil)

		require.NoError(t, err)
		require.Len(t, pub.flowUpdated, 1, "the subscriber learns the flow is finished")
		assert.Equal(t, database.FlowStatusFinished, pub.flowUpdated[0].Status)
		assert.Len(t, pub.flowTerms[0], 2, "the event carries the terminals the flow still has")
		assert.Empty(t, dkr.removed, "the failed read left nothing to release")
	})

	t.Run("a container query that keeps failing publishes no event", func(t *testing.T) {
		t.Parallel()

		q := newQuerier()
		q.containersErr = errors.New("containers are unreadable")
		pub, _, err := finish(q, nil)

		require.NoError(t, err)
		assert.Equal(t, finished, q.flowStatus, "the row is still closed")
		assert.Empty(t, pub.flowUpdated, "an event with no terminals would wipe the terminals an open tab shows")
	})

	t.Run("a failed assistant close does not keep the flow open", func(t *testing.T) {
		t.Parallel()

		q := newQuerier()
		q.assistantStatusErr = errors.New("assistant row is locked")
		pub, _, err := finish(q, nil)

		require.NoError(t, err)
		assert.Equal(t, finished, q.flowStatus)
		assert.Len(t, pub.flowUpdated, 1)
		assert.Empty(t, pub.assistantUpdated)
	})

	t.Run("a failed purge does not keep the flow open", func(t *testing.T) {
		t.Parallel()

		q := newQuerier()
		pub, _, err := finish(q, errors.New("docker is down"))

		require.NoError(t, err)
		assert.Equal(t, finished, q.flowStatus)
		assert.Len(t, pub.flowUpdated, 1)
	})

	t.Run("a missing row is reported as not found", func(t *testing.T) {
		t.Parallel()

		q := newQuerier()
		q.flowErr = sql.ErrNoRows
		pub, _, err := finish(q, nil)

		assert.ErrorIs(t, err, ErrFlowNotFound)
		assert.Empty(t, q.flowStatus, "a flow that does not exist is not written to")
		assert.Empty(t, pub.flowUpdated)
	})

	t.Run("an already closed flow has its leftovers closed but is not written again", func(t *testing.T) {
		t.Parallel()

		q := newQuerier()
		q.flow.Status = database.FlowStatusFinished
		pub, dkr, err := finish(q, nil)

		require.NoError(t, err)
		assert.Empty(t, q.flowStatus)
		assert.Empty(t, pub.flowUpdated)
		assert.Equal(t, []database.UpdateTaskStatusParams{{Status: database.TaskStatusFailed, ID: 11}}, q.taskStatus,
			"a repeat closes a live task without a write-up as failed")
		assert.Equal(t, []database.UpdateAssistantStatusParams{{Status: database.AssistantStatusFinished, ID: 31}},
			q.assistantStatus, "and the assistant")
		assert.Equal(t, []string{"cid-41"}, dkr.removed, "and release the sandbox")
	})
}

func TestFlowFinish_FinishFlowWork_PreservesResultsAndRequiresOneBeforeTerminalStatus(t *testing.T) {
	t.Parallel()

	const flowID = int64(7)

	t.Run("an existing subtask result is not overwritten", func(t *testing.T) {
		t.Parallel()

		q := &finishFakeQuerier{
			flow:  database.Flow{ID: flowID, UserID: 3, Status: database.FlowStatusRunning},
			tasks: []database.Task{{ID: 11, Status: database.TaskStatusRunning}},
			subtasks: map[int64][]database.Subtask{
				11: {{ID: 21, Status: database.SubtaskStatusRunning, Result: "existing diagnosis"}},
			},
		}
		fc, _, _ := newFinishController(q)

		require.NoError(t, fc.FinishFlow(context.Background(), flowID))

		assert.Empty(t, q.subtaskResult, "a subtask that already has a result must not be written again")
		assert.Equal(t, []database.UpdateSubtaskStatusParams{
			{Status: database.SubtaskStatusFinished, ID: 21},
		}, q.subtaskStatus)
		require.Len(t, q.subtasks[11], 1)
		assert.Equal(t, "existing diagnosis", q.subtasks[11][0].Result)
	})

	t.Run("a failed result write leaves the subtask open", func(t *testing.T) {
		t.Parallel()

		writeErr := errors.New("subtask result write failed")
		q := &finishFakeQuerier{
			flow:  database.Flow{ID: flowID, UserID: 3, Status: database.FlowStatusRunning},
			tasks: []database.Task{{ID: 11, Status: database.TaskStatusRunning}},
			subtasks: map[int64][]database.Subtask{
				11: {{ID: 21, Status: database.SubtaskStatusRunning}},
			},
			subtaskResultErr: writeErr,
		}
		fc, _, _ := newFinishController(q)

		err := fc.FinishFlow(context.Background(), flowID)

		require.ErrorIs(t, err, writeErr)
		assert.Empty(t, q.subtaskStatus, "status must not advance when its required result was not recorded")
		assert.Equal(t, database.SubtaskStatusRunning, q.subtasks[11][0].Status)
		assert.Empty(t, q.flowStatus, "the flow must not be marked finished over an open subtask")
	})

	t.Run("one broken subtask does not stop the rest of the flow from being cleaned", func(t *testing.T) {
		t.Parallel()

		writeErr := errors.New("subtask 21 result write failed")
		q := &finishFakeQuerier{
			flow:  database.Flow{ID: flowID, UserID: 3, Status: database.FlowStatusRunning},
			tasks: []database.Task{{ID: 11, Status: database.TaskStatusRunning}, {ID: 12, Status: database.TaskStatusRunning}},
			subtasks: map[int64][]database.Subtask{
				11: {{ID: 21, Status: database.SubtaskStatusRunning}},
				12: {{ID: 22, Status: database.SubtaskStatusRunning}},
			},
			subtaskResultErr:   writeErr,
			subtaskResultErrID: 21,
		}
		fc, _, _ := newFinishController(q)

		err := fc.FinishFlow(context.Background(), flowID)

		require.ErrorIs(t, err, writeErr)
		assert.Equal(t, database.SubtaskStatusRunning, q.subtasks[11][0].Status,
			"the broken subtask stays open for a retry")
		assert.Equal(t, database.SubtaskStatusFinished, q.subtasks[12][0].Status,
			"a failure on one task must not leave every later subtask live")
		assert.NotEmpty(t, q.subtasks[12][0].Result)
	})

	t.Run("a failed flow closes open subtasks as failed with a reason", func(t *testing.T) {
		t.Parallel()

		q := &finishFakeQuerier{
			flow:  database.Flow{ID: flowID, UserID: 3, Status: database.FlowStatusFailed},
			tasks: []database.Task{{ID: 11, Status: database.TaskStatusRunning}},
			subtasks: map[int64][]database.Subtask{
				11: {{ID: 21, Status: database.SubtaskStatusRunning}},
			},
		}
		fc, _, _ := newFinishController(q)

		require.NoError(t, fc.FinishFlow(context.Background(), flowID))

		assert.Equal(t, []database.UpdateSubtaskStatusParams{
			{Status: database.SubtaskStatusFailed, ID: 21},
		}, q.subtaskStatus)
		require.Len(t, q.subtaskResult, 1)
		assert.Contains(t, q.subtaskResult[0].Result, "flow 7 failed")
		assert.Equal(t, []subtaskWriteEvent{
			{kind: "result", id: 21},
			{kind: "status", id: 21},
		}, q.subtaskWrites)
	})

	t.Run("an already terminal task with an empty result gets a fallback without a status rewrite", func(t *testing.T) {
		t.Parallel()

		q := &finishFakeQuerier{
			flow:  database.Flow{ID: flowID, UserID: 3, Status: database.FlowStatusFinished},
			tasks: []database.Task{{ID: 11, Status: database.TaskStatusFinished, Result: ""}},
		}
		fc, pub, _ := newFinishController(q)

		require.NoError(t, fc.FinishFlow(context.Background(), flowID))

		assert.Empty(t, q.taskStatus, "an already terminal task must not be rewritten just to backfill its result")
		require.Len(t, q.taskResult, 1)
		assert.Contains(t, q.taskResult[0].Result, "Task 11")
		assert.Contains(t, q.taskResult[0].Result, "without a usable write-up")
		require.Len(t, pub.taskUpdated, 1, "the backfilled result must be published")
		assert.NotEmpty(t, pub.taskUpdated[0].Result)
	})

	t.Run("an existing terminal task result is not overwritten", func(t *testing.T) {
		t.Parallel()

		q := &finishFakeQuerier{
			flow:  database.Flow{ID: flowID, UserID: 3, Status: database.FlowStatusFinished},
			tasks: []database.Task{{ID: 11, Status: database.TaskStatusFinished, Result: "real write-up captured before finalization"}},
		}
		fc, pub, _ := newFinishController(q)

		require.NoError(t, fc.FinishFlow(context.Background(), flowID))

		assert.Empty(t, q.taskResult)
		assert.Empty(t, q.taskStatus)
		assert.Empty(t, pub.taskUpdated)
		require.Len(t, q.tasks, 1)
		assert.Equal(t, "real write-up captured before finalization", q.tasks[0].Result)
	})

	t.Run("an already terminal subtask with an empty result is backfilled without a status rewrite", func(t *testing.T) {
		t.Parallel()

		q := &finishFakeQuerier{
			flow:  database.Flow{ID: flowID, UserID: 3, Status: database.FlowStatusFinished},
			tasks: []database.Task{{ID: 11, Status: database.TaskStatusFinished, Result: "real task write-up"}},
			subtasks: map[int64][]database.Subtask{
				11: {{ID: 21, Status: database.SubtaskStatusFinished, Result: ""}},
			},
		}
		fc, pub, _ := newFinishController(q)

		require.NoError(t, fc.FinishFlow(context.Background(), flowID))

		require.Len(t, q.subtaskResult, 1)
		assert.Contains(t, q.subtaskResult[0].Result, "Subtask 21")
		assert.Empty(t, q.subtaskStatus, "a terminal subtask status must not be rewritten")
		require.Len(t, pub.taskUpdated, 1, "the subtask backfill must be published")
		require.Len(t, pub.taskSubtasks[0], 1)
		assert.NotEmpty(t, pub.taskSubtasks[0][0].Result)
	})

	t.Run("an existing running task result is preserved while its status closes", func(t *testing.T) {
		t.Parallel()

		q := &finishFakeQuerier{
			flow:  database.Flow{ID: flowID, UserID: 3, Status: database.FlowStatusRunning},
			tasks: []database.Task{{ID: 11, Status: database.TaskStatusRunning, Result: "reporter finished before the flow did"}},
		}
		fc, pub, _ := newFinishController(q)

		require.NoError(t, fc.FinishFlow(context.Background(), flowID))

		assert.Empty(t, q.taskResult, "a real result must not be replaced by a fallback")
		require.Len(t, q.taskStatus, 1)
		require.Len(t, pub.taskUpdated, 1)
		assert.Equal(t, "reporter finished before the flow did", pub.taskUpdated[0].Result)
	})

	t.Run("a task result read failure prevents a blind task status write", func(t *testing.T) {
		t.Parallel()

		readErr := errors.New("task row is unreadable")
		q := &finishFakeQuerier{
			flow:    database.Flow{ID: flowID, UserID: 3, Status: database.FlowStatusRunning},
			tasks:   []database.Task{{ID: 11, Status: database.TaskStatusRunning}},
			taskErr: readErr,
		}
		fc, _, _ := newFinishController(q)

		err := fc.FinishFlow(context.Background(), flowID)

		require.ErrorIs(t, err, readErr)
		assert.Empty(t, q.taskStatus, "without reading the current result the task must not be closed")
		assert.Empty(t, q.flowStatus)
	})
}

type budgetEatingDocker struct {
	docker.DockerClient

	removed atomic.Int64
}

func (d *budgetEatingDocker) RemoveContainer(ctx context.Context, _ string, _ int64) error {
	d.removed.Add(1)
	<-ctx.Done()

	return ctx.Err()
}

func TestFlowFinish_FinishUnloadedFlow_RecordsTheFlowBeforeTheSandboxSpendsTheBudget(t *testing.T) {
	t.Parallel()

	const flowID = int64(7)

	q := &finishFakeQuerier{
		flow: database.Flow{ID: flowID, Status: database.FlowStatusWaiting},
		containers: []database.Container{{
			ID:      1,
			FlowID:  flowID,
			Status:  database.ContainerStatusRunning,
			LocalID: sql.NullString{String: "abc", Valid: true},
		}},
	}
	dkr := &budgetEatingDocker{}
	fc, _, _ := newFinishController(q)
	fc.docker = dkr

	require.NoError(t, fc.finishFlowWithin(context.Background(), flowID, 50*time.Millisecond))

	require.Equal(t, int64(1), dkr.removed.Load(), "the sandbox teardown is still attempted")
	assert.Equal(t, []database.UpdateFlowStatusParams{{Status: database.FlowStatusFinished, ID: flowID}}, q.flowStatus,
		"a sandbox that outlives the budget does not keep the flow open")
}

func TestFlowFinish_MissingFlowError_AnswersNotFoundOnlyForAFlowTheDatabaseLacks(t *testing.T) {
	t.Parallel()

	stored := database.Flow{ID: 7, Status: database.FlowStatusRunning}
	unreadable := errors.New("connection reset")
	hungUp, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Unix(0, 0))
	cancelExpired()

	for _, tc := range []struct {
		name    string
		q       *finishFakeQuerier
		ctx     context.Context
		wantErr error
	}{
		{name: "a flow the database holds is not loaded", q: &finishFakeQuerier{flow: stored}, ctx: context.Background(), wantErr: ErrFlowNotLoaded},
		{name: "a flow the database lacks is not found", q: &finishFakeQuerier{flowErr: sql.ErrNoRows}, ctx: context.Background(), wantErr: ErrFlowNotFound},
		{name: "a flow that cannot be read is reported as it failed", q: &finishFakeQuerier{flowErr: unreadable}, ctx: context.Background(), wantErr: unreadable},
		{name: "a caller that hung up gets its own cancellation", q: &finishFakeQuerier{flow: stored}, ctx: hungUp, wantErr: context.Canceled},
		{name: "a caller whose deadline ran out gets its own deadline", q: &finishFakeQuerier{flow: stored}, ctx: expired, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fc, _, _ := newFinishController(tc.q)
			for call, err := range map[string]error{
				"stop":   fc.StopFlow(tc.ctx, 7),
				"rename": fc.RenameFlow(tc.ctx, 7, "title"),
				"report": fc.ReportFlow(tc.ctx, 7, 0),
			} {
				assert.ErrorIs(t, err, tc.wantErr, call)
				if !errors.Is(tc.wantErr, ErrFlowNotFound) {
					assert.NotErrorIs(t, err, ErrFlowNotFound, "%s answered a flow the database may hold as missing", call)
				}
				if !errors.Is(tc.wantErr, ErrFlowNotFound) && !errors.Is(tc.wantErr, ErrFlowNotLoaded) {
					assert.NotErrorIs(t, err, ErrFlowNotLoaded, "%s answered a failed read as an unloaded flow", call)
				}
			}
		})
	}
}

func TestFlowFinish_FinishFlowLeftovers_ClosesWhatTheWorkerDidNotHold(t *testing.T) {
	t.Parallel()

	const flowID = int64(35)
	unreadable := errors.New("connection reset")

	for _, tc := range []struct {
		name    string
		q       *finishFakeQuerier
		wantErr error
	}{
		{
			name: "a task and an assistant the worker never held are closed",
			q: &finishFakeQuerier{
				flow:       database.Flow{ID: flowID, UserID: 5, Status: database.FlowStatusWaiting},
				tasks:      []database.Task{{ID: 59, Status: database.TaskStatusCreated}},
				assistants: []database.Assistant{{ID: 31, Status: database.AssistantStatusWaiting}},
			},
		},
		{name: "a row gone under the worker is reported as not found", q: &finishFakeQuerier{flowErr: sql.ErrNoRows}, wantErr: ErrFlowNotFound},
		{name: "a row that cannot be read is reported as it failed", q: &finishFakeQuerier{flowErr: unreadable}, wantErr: unreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fc, pub, _ := newFinishController(tc.q)
			worker := &finishRecordingWorker{noopFlowWorker: noopFlowWorker{flowID: flowID}}
			fc.register(flowID, worker)

			err := fc.FinishFlow(context.Background(), flowID)

			assert.True(t, worker.finished.Load(), "the loaded path still goes through the worker")
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, []database.UpdateTaskStatusParams{{Status: database.TaskStatusFailed, ID: 59}}, tc.q.taskStatus,
				"a created task without a write-up cannot be finished; it is failed with the audit note")
			require.Len(t, tc.q.taskResult, 1, "the failed task still gets an auditable result")
			assert.Contains(t, tc.q.taskResult[0].Result, writeUpMissingPrefix,
				"the result must say the write-up was missing")
			assert.Len(t, pub.taskUpdated, 1, "the client learns the task is closed")
			assert.Equal(t, []database.UpdateAssistantStatusParams{{Status: database.AssistantStatusFinished, ID: 31}},
				tc.q.assistantStatus, "an assistant whose provider stopped resolving never reaches the worker")
			assert.Len(t, pub.assistantUpdated, 1, "an open tab keeps showing it active until it hears otherwise")
		})
	}
}
