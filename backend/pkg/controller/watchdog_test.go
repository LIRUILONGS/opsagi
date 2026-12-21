package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"opsagi/pkg/config"
	"opsagi/pkg/database"
	"opsagi/pkg/graph/subscriptions"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mu() *sync.Mutex { return &sync.Mutex{} }

func nullTime(t time.Time) sql.NullTime { return sql.NullTime{Time: t, Valid: true} }

// watchdogFakeQuerier answers only what the watchdog asks for.
type watchdogFakeQuerier struct {
	database.Querier

	flows            []database.Flow
	tasks            []database.Task
	subtasks         map[int64][]database.Subtask
	msglogs          []database.Msglog
	taskStatus       []database.UpdateTaskStatusParams
	taskResult       []database.UpdateTaskResultParams
	flowStatus       []database.UpdateFlowStatusParams
	subtaskResult    []database.UpdateSubtaskResultParams
	subtaskStatus    []database.UpdateSubtaskStatusParams
	subtaskWrites    []subtaskWriteEvent
	subtaskResultErr error
	flowStatusErr    error
	active           int64

	flowStatusWrites atomic.Int64
	taskStatusWrites atomic.Int64
}

func (f *watchdogFakeQuerier) GetFlows(ctx context.Context) ([]database.Flow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return f.flows, nil
}

func (f *watchdogFakeQuerier) GetFlow(ctx context.Context, id int64) (database.Flow, error) {
	if err := ctx.Err(); err != nil {
		return database.Flow{}, err
	}
	for _, flow := range f.flows {
		if flow.ID == id {
			return flow, nil
		}
	}

	return database.Flow{}, sql.ErrNoRows
}

func (f *watchdogFakeQuerier) GetFlowTasks(ctx context.Context, _ int64) ([]database.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return f.tasks, nil
}

func (f *watchdogFakeQuerier) GetTaskSubtasks(ctx context.Context, taskID int64) ([]database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return f.subtasks[taskID], nil
}

func (f *watchdogFakeQuerier) GetFlowMsgLogs(ctx context.Context, _ int64) ([]database.Msglog, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return f.msglogs, nil
}

func (f *watchdogFakeQuerier) GetTask(ctx context.Context, id int64) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	for _, task := range f.tasks {
		if task.ID == id {
			return task, nil
		}
	}

	return database.Task{}, sql.ErrNoRows
}

func (f *watchdogFakeQuerier) UpdateTaskResult(
	ctx context.Context, arg database.UpdateTaskResultParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	f.taskResult = append(f.taskResult, arg)
	for i := range f.tasks {
		if f.tasks[i].ID == arg.ID {
			f.tasks[i].Result = arg.Result

			return f.tasks[i], nil
		}
	}

	return database.Task{ID: arg.ID, Result: arg.Result}, nil
}

func (f *watchdogFakeQuerier) UpdateFlowStatus(
	ctx context.Context, arg database.UpdateFlowStatusParams,
) (database.Flow, error) {
	if err := ctx.Err(); err != nil {
		return database.Flow{}, err
	}
	if f.flowStatusErr != nil {
		return database.Flow{}, f.flowStatusErr
	}
	f.flowStatusWrites.Add(1)
	f.flowStatus = append(f.flowStatus, arg)
	for i := range f.flows {
		if f.flows[i].ID != arg.ID {
			continue
		}
		if f.flows[i].Status == database.FlowStatusCreated && arg.Status != database.FlowStatusCreated {
			f.active--
		}
		f.flows[i].Status = arg.Status

		return f.flows[i], nil
	}

	return database.Flow{ID: arg.ID, Status: arg.Status}, nil
}

func (f *watchdogFakeQuerier) CountActiveFlows(context.Context) (int64, error) {
	return f.active, nil
}

func (f *watchdogFakeQuerier) GetFlowContainers(context.Context, int64) ([]database.Container, error) {
	return nil, nil
}

func (f *watchdogFakeQuerier) GetFlowAssistants(context.Context, int64) ([]database.Assistant, error) {
	return nil, nil
}

func (f *watchdogFakeQuerier) UpdateTaskStatus(
	ctx context.Context, arg database.UpdateTaskStatusParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	f.taskStatusWrites.Add(1)
	f.taskStatus = append(f.taskStatus, arg)
	for i := range f.tasks {
		if f.tasks[i].ID == arg.ID {
			f.tasks[i].Status = arg.Status

			return f.tasks[i], nil
		}
	}

	return database.Task{ID: arg.ID, Status: arg.Status}, nil
}

func (f *watchdogFakeQuerier) UpdateSubtaskResult(
	ctx context.Context, arg database.UpdateSubtaskResultParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	f.subtaskResult = append(f.subtaskResult, arg)
	f.subtaskWrites = append(f.subtaskWrites, subtaskWriteEvent{kind: "result", id: arg.ID})
	if f.subtaskResultErr != nil {
		return database.Subtask{}, f.subtaskResultErr
	}
	for taskID, subtasks := range f.subtasks {
		for i := range subtasks {
			if subtasks[i].ID == arg.ID {
				subtasks[i].Result = arg.Result
				f.subtasks[taskID] = subtasks

				return subtasks[i], nil
			}
		}
	}

	return database.Subtask{ID: arg.ID, Result: arg.Result}, nil
}

func (f *watchdogFakeQuerier) UpdateSubtaskStatus(
	ctx context.Context, arg database.UpdateSubtaskStatusParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	f.subtaskStatus = append(f.subtaskStatus, arg)
	f.subtaskWrites = append(f.subtaskWrites, subtaskWriteEvent{kind: "status", id: arg.ID})
	for taskID, subtasks := range f.subtasks {
		for i := range subtasks {
			if subtasks[i].ID == arg.ID {
				subtasks[i].Status = arg.Status
				f.subtasks[taskID] = subtasks

				return subtasks[i], nil
			}
		}
	}

	return database.Subtask{ID: arg.ID, Status: arg.Status}, nil
}

func TestWatchdog_shouldExpireStaleRunning(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	stale := nullTime(now.Add(-30 * time.Minute))
	fresh := nullTime(now.Add(-2 * time.Minute))

	tests := []struct {
		name     string
		flow     database.Flow
		tasks    []database.Task
		subtasks map[int64][]database.Subtask
		msglogs  []database.Msglog
		want     bool
	}{
		{
			name: "a done transcript over an old running row is stale",
			flow: database.Flow{ID: 1, Status: database.FlowStatusRunning, EffectiveMode: "autonomous", UpdatedAt: stale},
			tasks: []database.Task{
				{ID: 10, Status: database.TaskStatusRunning, UpdatedAt: stale},
			},
			msglogs: []database.Msglog{{Type: database.MsglogTypeDone, CreatedAt: stale}},
			want:    true,
		},
		{
			name: "a fresh task update keeps the flow alive",
			flow: database.Flow{ID: 2, Status: database.FlowStatusRunning, EffectiveMode: "autonomous", UpdatedAt: stale},
			tasks: []database.Task{
				{ID: 20, Status: database.TaskStatusRunning, UpdatedAt: fresh},
			},
			msglogs: []database.Msglog{{Type: database.MsglogTypeDone, CreatedAt: stale}},
			want:    false,
		},
		{
			name: "a fresh subtask update keeps the flow alive",
			flow: database.Flow{ID: 3, Status: database.FlowStatusRunning, EffectiveMode: "autonomous", UpdatedAt: stale},
			tasks: []database.Task{
				{ID: 30, Status: database.TaskStatusRunning, UpdatedAt: stale},
			},
			subtasks: map[int64][]database.Subtask{
				30: {{ID: 300, Status: database.SubtaskStatusRunning, UpdatedAt: fresh}},
			},
			msglogs: []database.Msglog{{Type: database.MsglogTypeDone, CreatedAt: stale}},
			want:    false,
		},
		{
			name: "a thought transcript is still work",
			flow: database.Flow{ID: 4, Status: database.FlowStatusRunning, EffectiveMode: "autonomous", UpdatedAt: stale},
			tasks: []database.Task{
				{ID: 40, Status: database.TaskStatusRunning, UpdatedAt: stale},
			},
			msglogs: []database.Msglog{{Type: database.MsglogTypeThoughts, CreatedAt: stale}},
			want:    false,
		},
		{
			name: "a recent completion message keeps the flow alive",
			flow: database.Flow{ID: 5, Status: database.FlowStatusRunning, EffectiveMode: "autonomous", UpdatedAt: stale},
			tasks: []database.Task{
				{ID: 50, Status: database.TaskStatusRunning, UpdatedAt: stale},
			},
			msglogs: []database.Msglog{{Type: database.MsglogTypeDone, CreatedAt: fresh}},
			want:    false,
		},
		{
			name: "human-in-the-loop flows are left alone",
			flow: database.Flow{ID: 6, Status: database.FlowStatusRunning, EffectiveMode: "interactive", UpdatedAt: stale},
			tasks: []database.Task{
				{ID: 60, Status: database.TaskStatusRunning, UpdatedAt: stale},
			},
			msglogs: []database.Msglog{{Type: database.MsglogTypeDone, CreatedAt: stale}},
			want:    false,
		},
		{
			name: "a recently updated flow is left alone",
			flow: database.Flow{ID: 7, Status: database.FlowStatusRunning, EffectiveMode: "autonomous", UpdatedAt: fresh},
			tasks: []database.Task{
				{ID: 70, Status: database.TaskStatusRunning, UpdatedAt: stale},
			},
			msglogs: []database.Msglog{{Type: database.MsglogTypeDone, CreatedAt: stale}},
			want:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &watchdogFakeQuerier{tasks: tc.tasks, subtasks: tc.subtasks, msglogs: tc.msglogs}
			fc := newWatchdogController()
			fc.db = q
			w := newFlowWatchdog(fc)
			w.now = func() time.Time { return now }

			assert.Equal(t, tc.want, w.shouldExpireStaleRunning(t.Context(), tc.flow))
		})
	}
}

func TestWatchdog_reconcileTerminal_RecordsResultsBeforeClosingLiveSubtasks(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name               string
		flowStatus         database.FlowStatus
		targetTask         database.TaskStatus
		targetSubtask      database.SubtaskStatus
		wantResultFragment string
		existingResult     string
		existingTaskResult string
		wantResultWrites   int
	}{
		{
			name:               "a finished flow",
			flowStatus:         database.FlowStatusFinished,
			targetTask:         database.TaskStatusFailed,
			targetSubtask:      database.SubtaskStatusFinished,
			wantResultFragment: "already finished",
			wantResultWrites:   1,
		},
		{
			name:               "a failed flow",
			flowStatus:         database.FlowStatusFailed,
			targetTask:         database.TaskStatusFailed,
			targetSubtask:      database.SubtaskStatusFailed,
			wantResultFragment: "already failed",
			wantResultWrites:   1,
		},
		{
			name:               "an existing result is preserved",
			flowStatus:         database.FlowStatusFinished,
			targetTask:         database.TaskStatusFinished,
			targetSubtask:      database.SubtaskStatusFinished,
			wantResultFragment: "already finished",
			existingResult:     "evidence already captured",
			existingTaskResult: "task conclusion already captured",
			wantResultWrites:   0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &watchdogFakeQuerier{
				tasks: []database.Task{{
					ID: 50, FlowID: 5, Status: database.TaskStatusRunning, Result: tc.existingTaskResult,
				}},
				subtasks: map[int64][]database.Subtask{
					50: {{ID: 500, TaskID: 50, Status: database.SubtaskStatusRunning, Result: tc.existingResult}},
				},
			}
			fc := newWatchdogController()
			fc.db = q
			fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{onPut: func(string) {}}}
			w := newFlowWatchdog(fc)

			w.reconcileTerminal(context.Background(), database.Flow{ID: 5, UserID: 9, Status: tc.flowStatus})

			require.Len(t, q.subtaskStatus, 1)
			assert.Equal(t, database.UpdateSubtaskStatusParams{
				Status: tc.targetSubtask,
				ID:     500,
			}, q.subtaskStatus[0])
			assert.Len(t, q.subtaskResult, tc.wantResultWrites)
			require.Len(t, q.subtasks[50], 1)
			assert.NotEmpty(t, q.subtasks[50][0].Result)
			if tc.existingResult != "" {
				assert.Equal(t, tc.existingResult, q.subtasks[50][0].Result)
				assert.Equal(t, []subtaskWriteEvent{{kind: "status", id: 500}}, q.subtaskWrites)
			} else {
				assert.Contains(t, q.subtasks[50][0].Result, tc.wantResultFragment)
				assert.Equal(t, []subtaskWriteEvent{
					{kind: "result", id: 500},
					{kind: "status", id: 500},
				}, q.subtaskWrites)
			}
			require.Len(t, q.taskStatus, 1)
			assert.Equal(t, database.UpdateTaskStatusParams{Status: tc.targetTask, ID: 50}, q.taskStatus[0])
		})
	}
}

func TestWatchdog_reconcileTerminal_ClosesTerminalTaskLeftoversAndFillsMissingResult(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	q := &watchdogFakeQuerier{
		tasks: []database.Task{{ID: 60, FlowID: 6, Status: database.TaskStatusFinished}},
		subtasks: map[int64][]database.Subtask{
			60: {{ID: 600, TaskID: 60, Status: database.SubtaskStatusRunning}},
		},
	}
	fc := newWatchdogController()
	fc.db = q
	var recorded []string
	fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{
		onPut: func(msg string) { recorded = append(recorded, msg) },
	}}
	w := newFlowWatchdog(fc)
	w.now = func() time.Time { return now }

	w.reconcileTerminal(context.Background(), database.Flow{ID: 6, UserID: 9, Status: database.FlowStatusFinished})

	require.Len(t, q.subtaskStatus, 1, "a live subtask under a terminal task was left open")
	assert.Equal(t, database.SubtaskStatusFinished, q.subtaskStatus[0].Status)
	assert.Empty(t, q.taskStatus, "a terminal task must not be written again just because it has a live subtask")
	require.Len(t, q.taskResult, 1, "a terminal task with an empty result must be given one")
	assert.Contains(t, q.taskResult[0].Result, "writeup_missing:")
	require.Len(t, recorded, 1)

	w.reconcileTerminal(context.Background(), database.Flow{ID: 6, UserID: 9, Status: database.FlowStatusFinished})

	assert.Len(t, q.subtaskStatus, 1, "the second reconciliation rewrote an already closed subtask")
	assert.Len(t, q.taskResult, 1, "the second reconciliation rewrote an already filled task result")
	assert.Len(t, recorded, 1, "the second reconciliation recorded another note")
}

func TestWatchdog_reconcileTerminal_PreservesAnExistingTerminalTaskResult(t *testing.T) {
	t.Parallel()

	q := &watchdogFakeQuerier{
		tasks: []database.Task{{ID: 61, FlowID: 6, Status: database.TaskStatusFinished, Result: "the captured conclusion"}},
	}
	fc := newWatchdogController()
	fc.db = q
	fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{onPut: func(string) {}}}
	w := newFlowWatchdog(fc)

	w.reconcileTerminal(context.Background(), database.Flow{ID: 6, UserID: 9, Status: database.FlowStatusFinished})

	assert.Empty(t, q.taskResult, "an existing terminal task result was overwritten")
	assert.Empty(t, q.taskStatus)
}

func TestWatchdog_reconcileTerminal_BackfillsEmptyResultOnTerminalSubtasks(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status database.SubtaskStatus
	}{
		{name: "finished", status: database.SubtaskStatusFinished},
		{name: "failed", status: database.SubtaskStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &watchdogFakeQuerier{
				tasks: []database.Task{{
					ID: 62, FlowID: 6, Status: database.TaskStatusFinished, Result: "the task conclusion",
				}},
				subtasks: map[int64][]database.Subtask{
					62: {{ID: 620, TaskID: 62, Status: tc.status}},
				},
			}
			fc := newWatchdogController()
			fc.db = q
			var recorded []string
			fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{
				onPut: func(msg string) { recorded = append(recorded, msg) },
			}}
			w := newFlowWatchdog(fc)
			flow := database.Flow{ID: 6, UserID: 9, Status: database.FlowStatusFinished}

			w.reconcileTerminal(context.Background(), flow)

			require.Len(t, q.subtaskResult, 1, "a terminal subtask with an empty result was not backfilled")
			assert.Contains(t, q.subtaskResult[0].Result, string(tc.status))
			assert.Empty(t, q.subtaskStatus, "a terminal subtask's status must not be rewritten")
			assert.Equal(t, []subtaskWriteEvent{{kind: "result", id: 620}}, q.subtaskWrites)
			require.Len(t, q.subtasks[62], 1)
			assert.Equal(t, tc.status, q.subtasks[62][0].Status, "a terminal subtask's status changed")
			assert.NotEmpty(t, q.subtasks[62][0].Result)
			assert.Empty(t, q.taskStatus)
			assert.Empty(t, q.taskResult, "an existing terminal task result was overwritten")
			require.Len(t, recorded, 1)

			w.reconcileTerminal(context.Background(), flow)

			assert.Len(t, q.subtaskResult, 1, "the second reconciliation rewrote the filled subtask result")
			assert.Empty(t, q.subtaskStatus)
			assert.Equal(t, []subtaskWriteEvent{{kind: "result", id: 620}}, q.subtaskWrites)
			assert.Len(t, recorded, 1, "the second reconciliation recorded another note")
		})
	}
}

func TestWatchdog_shouldReclaimCreated(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		age      time.Duration
		resident bool
		tasks    []database.Task
		msglogs  []database.Msglog
		want     bool
	}{
		{
			name: "a sixteen minute normal build is inside the observed startup window",
			age:  16 * time.Minute,
		},
		{
			name: "the lease itself is not a death sentence",
			age:  20 * time.Minute,
		},
		{
			name: "a twenty minute old orphan with no activity is reclaimed",
			age:  20*time.Minute + time.Second,
			want: true,
		},
		{
			name:     "a live preparation is skipped even after the lease",
			age:      30 * time.Minute,
			resident: true,
		},
		{
			name:  "a created flow with a task is not an orphan",
			age:   30 * time.Minute,
			tasks: []database.Task{{ID: 1, Status: database.TaskStatusCreated}},
		},
		{
			name:    "a created flow with a message log is not an orphan",
			age:     30 * time.Minute,
			msglogs: []database.Msglog{{ID: 1, Type: database.MsglogTypeThoughts}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			flow := database.Flow{
				ID:        70,
				Status:    database.FlowStatusCreated,
				CreatedAt: nullTime(now.Add(-tc.age)),
				UpdatedAt: nullTime(now.Add(-tc.age)),
			}
			q := &watchdogFakeQuerier{tasks: tc.tasks, msglogs: tc.msglogs}
			fc := newWatchdogController()
			fc.db = q
			if tc.resident {
				fc.flows[flow.ID] = newFlowEntry()
			}
			w := newFlowWatchdog(fc)
			w.now = func() time.Time { return now }
			w.createdLease = 20 * time.Minute

			assert.Equal(t, tc.want, w.shouldReclaimCreated(context.Background(), flow))
		})
	}
}

func TestWatchdog_scan_ReclaimsOrphanCreatedFlowAndFreesCapacity(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	q := &watchdogFakeQuerier{
		flows: []database.Flow{{
			ID:        80,
			UserID:    1,
			Status:    database.FlowStatusCreated,
			CreatedAt: nullTime(now.Add(-25 * time.Minute)),
			UpdatedAt: nullTime(now.Add(-25 * time.Minute)),
		}},
		active: 1,
	}
	fc := newWatchdogController()
	fc.db = q
	var recorded []string
	fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{
		onPut: func(msg string) { recorded = append(recorded, msg) },
	}}
	w := newFlowWatchdog(fc)
	w.now = func() time.Time { return now }
	w.createdLease = 20 * time.Minute

	w.scan(context.Background())

	require.Len(t, q.flowStatus, 1)
	assert.Equal(t, database.UpdateFlowStatusParams{ID: 80, Status: database.FlowStatusFailed}, q.flowStatus[0])
	assert.Zero(t, q.active, "the reclaimed flow must stop occupying the active-flow budget")
	assert.Equal(t, int64(1), fc.createdReclaims.Load())
	stats, statsErr := fc.CapacityStats(context.Background())
	require.NoError(t, statsErr)
	assert.Zero(t, stats.Active)
	assert.Equal(t, int64(1), stats.CreatedReclaims)
	require.Len(t, recorded, 1)
	assert.Contains(t, recorded[0], "created")
	assert.Empty(t, q.taskStatus)

	w.scan(context.Background())

	assert.Len(t, q.flowStatus, 1, "the second scan rewrote the reclaimed flow")
	assert.Equal(t, int64(1), fc.createdReclaims.Load(), "the second scan reclaimed the same flow twice")
	assert.Len(t, recorded, 1)
}

func TestWatchdog_scan_RetriesAnOrphanWhenTheFirstStatusWriteFails(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	q := &watchdogFakeQuerier{
		flows: []database.Flow{{
			ID:        82,
			UserID:    1,
			Status:    database.FlowStatusCreated,
			CreatedAt: nullTime(now.Add(-25 * time.Minute)),
			UpdatedAt: nullTime(now.Add(-25 * time.Minute)),
		}},
		active:        1,
		flowStatusErr: errors.New("database is unavailable"),
	}
	fc := newWatchdogController()
	fc.db = q
	var recorded []string
	fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{
		onPut: func(msg string) { recorded = append(recorded, msg) },
	}}
	w := newFlowWatchdog(fc)
	w.now = func() time.Time { return now }
	w.createdLease = 20 * time.Minute

	w.scan(context.Background())

	assert.Empty(t, q.flowStatus, "a failed status write must not count as a reclaim")
	assert.Equal(t, int64(1), q.active, "the orphan must keep occupying capacity until it is really failed")
	assert.Zero(t, fc.createdReclaims.Load())
	assert.Empty(t, recorded,
		"writing the audit message before the failed status would make the orphan unreclaimable")

	q.flowStatusErr = nil
	w.scan(context.Background())

	require.Len(t, q.flowStatus, 1)
	assert.Equal(t, database.UpdateFlowStatusParams{ID: 82, Status: database.FlowStatusFailed}, q.flowStatus[0])
	assert.Zero(t, q.active)
	assert.Equal(t, int64(1), fc.createdReclaims.Load())
	require.Len(t, recorded, 1)
}

func TestWatchdog_scan_LeavesASixteenMinuteBuildAlone(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	q := &watchdogFakeQuerier{
		flows: []database.Flow{{
			ID:        81,
			UserID:    1,
			Status:    database.FlowStatusCreated,
			CreatedAt: nullTime(now.Add(-16 * time.Minute)),
			UpdatedAt: nullTime(now.Add(-16 * time.Minute)),
		}},
		active: 1,
	}
	fc := newWatchdogController()
	fc.db = q
	w := newFlowWatchdog(fc)
	w.now = func() time.Time { return now }
	w.createdLease = 20 * time.Minute

	w.scan(context.Background())

	assert.Empty(t, q.flowStatus, "a normal sixteen-minute build was reaped")
	assert.Equal(t, int64(1), q.active)
	assert.Zero(t, fc.createdReclaims.Load())
}

// loadFakeQuerier answers what LoadFlows reads before it decides to give a
// failed flow a worker.
type loadFakeQuerier struct {
	database.Querier

	tasks []database.Task
}

func (f *loadFakeQuerier) GetFlowTasks(ctx context.Context, _ int64) ([]database.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return f.tasks, nil
}

// A failed flow is loaded so the watchdog has a worker to feed. Without this the
// flow a gateway killed is unreachable for the life of the process, whatever the
// gateway does afterwards.
//
// The context carries no database, so a flow that passes the gate panics on the
// way to its first read and one that is refused returns ErrNothingToLoad first.
// The two outcomes are what distinguish the gate from the flow.
func TestLoadFlowWorker_LoadsAFailedFlow(t *testing.T) {
	t.Parallel()

	err := loadingPanics(t, database.FlowStatusFailed)

	assert.True(t, err, "the status gate refused a failed flow before it reached the load")
}

func TestLoadFlowWorker_StillRefusesAFinishedFlow(t *testing.T) {
	t.Parallel()

	err := loadingPanics(t, database.FlowStatusFinished)

	assert.False(t, err, "a finished flow was allowed past the status gate")
}

// loadingPanics reports whether LoadFlowWorker got far enough to dereference a
// worker context a refused flow never reaches.
func loadingPanics(t *testing.T, status database.FlowStatus) (panicked bool) {
	t.Helper()

	defer func() {
		if r := recover(); r != nil {
			panicked = true
		}
	}()

	_, _ = LoadFlowWorker(t.Context(), database.Flow{ID: 9, Status: status}, flowWorkerCtx{})

	return false
}

func TestLoadFlows_DoesNotLoadARefusedFlow(t *testing.T) {
	t.Parallel()

	q := &loadFakeQuerier{tasks: []database.Task{{
		ID:     30,
		Status: database.TaskStatusFailed,
		Result: "invalid subtask patch: operation 3: 缺少 title",
	}}}
	fc := &flowController{db: q, mx: mu(), flows: map[int64]*flowEntry{}}

	assert.False(t, fc.failedFlowIsWorthLoading(t.Context(), database.Flow{ID: 5, Status: database.FlowStatusFailed}),
		"a flow that stopped on a refusal was loaded, so a worker and a sandbox are held for a flow nothing replays")
}

func TestLoadFlows_LoadsAFlowThatStoppedTransiently(t *testing.T) {
	t.Parallel()

	q := &loadFakeQuerier{tasks: []database.Task{{
		ID:     31,
		Status: database.TaskStatusFailed,
		Result: "API returned unexpected status code: 502: <html><head><title>502 Bad Gateway</title>",
	}}}
	fc := &flowController{db: q, mx: mu(), flows: map[int64]*flowEntry{}}

	assert.True(t, fc.failedFlowIsWorthLoading(t.Context(), database.Flow{ID: 6, Status: database.FlowStatusFailed}))
}

func TestLoadFlows_DoesNotPreloadFailedFlowsWhenAutoResumeIsDisabled(t *testing.T) {
	t.Parallel()

	q := &loadFakeQuerier{tasks: []database.Task{{
		ID:     32,
		Status: database.TaskStatusFailed,
		Result: "API returned unexpected status code: 502: <html><head><title>502 Bad Gateway</title>",
	}}}
	flow := database.Flow{ID: 7, Status: database.FlowStatusFailed}

	for _, tc := range []struct {
		name string
		cfg  *config.Config
		want bool
	}{
		{name: "default configuration", cfg: &config.Config{}, want: false},
		{name: "nil configuration", cfg: nil, want: false},
		{name: "auto-resume enabled", cfg: &config.Config{FlowAutoResumeEnabled: true}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := &flowController{db: q, cfg: tc.cfg, flows: map[int64]*flowEntry{}}
			assert.Equal(t, tc.want, fc.shouldLoadFlow(t.Context(), flow))
		})
	}

	fc := &flowController{db: q, cfg: &config.Config{FlowAutoResumeEnabled: false}, flows: map[int64]*flowEntry{}}
	assert.True(t, fc.shouldLoadFlow(t.Context(), database.Flow{ID: 8, Status: database.FlowStatusRunning}),
		"an unfinished flow must still be restored")
}

func TestClassifyStop(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		result string
		want   resumeVerdict
	}{
		{
			name:   "a gateway 502 is retryable",
			result: "failed to generate subtasks: agent model call failed: API returned unexpected status code: 502: <html><head><title>502 Bad Gateway</title>",
			want:   resumeRetry,
		},
		{
			name:   "a liteLLM 500 with no fallback is retryable",
			result: "litellm.InternalServerError: OpenAIException - Connection error. LiteLLM: model group 'deepseek-v4-flash' failed with the error above and no fallback model group was found",
			want:   resumeRetry,
		},
		{
			name:   "an exhausted retry budget is retryable",
			result: "failed to call agent chain: max retries reached, 3; prior attempts: API returned unexpected status code: 500",
			want:   resumeRetry,
		},
		{
			name:   "a role allow-list refusal is not retryable",
			result: `invalid subtask patch: operation 3: assigned_to="metrics_analyst" 的工具白名单没有 ops_logs`,
			want:   resumeAbandon,
		},
		{
			name:   "a diagnosis that never named its tool is not retryable",
			result: "failed to execute handler: 调" + "查" + "不完整" + ": evidence[0].query",
			want:   resumeAbandon,
		},
		{
			name:   "a plan the validator refuses is not retryable",
			result: "failed to execute handler: 预" + "案" + "不完整" + ": 第 4 条子任务",
			want:   resumeAbandon,
		},
		{
			name:   "a target name that does not resolve is not retryable",
			result: "failed to execute handler: 缺" + "席" + `的主机 "lab"`,
			want:   resumeAbandon,
		},
		{
			name:   "an evidence source outside the allowed set is not retryable",
			result: "failed to execute handler: 证据来源不在可选项里",
			want:   resumeAbandon,
		},
		{
			name:   "an event index the validator cannot address is not retryable",
			result: `failed to execute handler: evidence[3] 的事件下标超出范围`,
			want:   resumeAbandon,
		},
		{
			name:   "a diagnosis template that will not render is not retryable",
			result: "failed to execute handler: 输" + "出" + "模板失败",
			want:   resumeAbandon,
		},
		{
			name:   "an unknown stop is not retried",
			result: "something nobody classified happened",
			want:   resumeAbandon,
		},
		{
			name:   "a flow that failed to create its task is retryable",
			result: "failed to create task for flow 14: context deadline exceeded",
			want:   resumeRetry,
		},
		{
			name:   "a task stop timeout is retryable",
			result: "failed to stop flow 13: task stop timeout",
			want:   resumeRetry,
		},
		{
			name:   "an empty result is not a candidate",
			result: "   ",
			want:   resumeNever,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.want, classifyStop(tc.result))
		})
	}
}

// A refusal the upstream retry budget exhausted must not be replayed: the
// budget in the chain is the only hint the stop looks transient.
func TestClassifyStop_ReadsARefusalThroughTheRetryWrapper(t *testing.T) {
	t.Parallel()

	result := "failed to exec function 'subtask_patch' and could not correct its arguments: " +
		"max retries reached, 3; invalid subtask patch: operation 3: 缺少 title"

	assert.Equal(t, resumeAbandon, classifyStop(result))
}

// The budget is the only thing between a broken flow and a model bill: four
// attempts at two minute gaps is a loop nobody intended.
func TestWatchdog_admit_SpendsTheBudgetAndStops(t *testing.T) {
	t.Parallel()

	w := newFlowWatchdog(newWatchdogController())
	clock := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return clock }

	attempt, ok := w.admit(7)
	require.True(t, ok, "the first attempt is always admitted")
	assert.Equal(t, 1, attempt)

	// Still inside the first backoff: nothing is admitted and nothing is spent.
	clock = clock.Add(30 * time.Second)
	_, ok = w.admit(7)
	assert.False(t, ok, "an attempt inside its backoff is not admitted")

	for i := 2; i <= watchdogMaxAttempts; i++ {
		clock = clock.Add(backoffFor(i))
		attempt, ok := w.admit(7)
		require.Truef(t, ok, "attempt %d should be admitted once its backoff elapsed", i)
		assert.Equal(t, i, attempt)
	}

	clock = clock.Add(24 * time.Hour)
	_, ok = w.admit(7)
	assert.False(t, ok, "the budget is spent; the flow stays parked for a human")
}

func TestWatchdog_admit_EachFlowHasItsOwnBudget(t *testing.T) {
	t.Parallel()

	w := newFlowWatchdog(newWatchdogController())
	clock := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return clock }

	_, ok := w.admit(1)
	require.True(t, ok)

	attempt, ok := w.admit(2)
	require.True(t, ok, "one flow's spent attempt must not spend another flow's")
	assert.Equal(t, 1, attempt)
}

func TestWatchdog_admit_RemembersTheFlowItReplayed(t *testing.T) {
	t.Parallel()

	fc := newWatchdogController()
	w := newFlowWatchdog(fc)

	if _, ok := w.admit(13); !ok {
		t.Fatal("the first attempt was refused")
	}

	assert.Equal(t, []int64{13}, fc.watchedFlows(),
		"a flow the watchdog took over is not stopped at the next boot, so restore runs it again")
}

func TestWatchdog_backoffFor_GrowsAndCaps(t *testing.T) {
	t.Parallel()

	assert.Equal(t, resumeBackoff[0], backoffFor(1))
	assert.Equal(t, resumeBackoff[1], backoffFor(2))
	assert.Equal(t, resumeBackoff[2], backoffFor(3))
	assert.Equal(t, resumeBackoff[len(resumeBackoff)-1], backoffFor(99),
		"past the last step the delay repeats rather than indexing out of range")
}

// A waiting flow whose task is still running is waiting for a human. Replaying it
// would answer a question nobody asked and overwrite the task the human is
// answering.
func TestWatchdog_consider_LeavesAFlowWaitingOnARunningTask(t *testing.T) {
	t.Parallel()

	flow := database.Flow{ID: 5, Status: database.FlowStatusWaiting}
	q := &watchdogFakeQuerier{
		tasks: []database.Task{{ID: 50, FlowID: 5, Status: database.TaskStatusRunning}},
	}
	fc := newWatchdogController()
	fc.db = q
	w := newFlowWatchdog(fc)

	_, verdict := w.judge(flow, q.tasks)

	assert.Equal(t, resumeNever, verdict.result, "a flow with no failed task was replayed")
}

func TestWatchdog_judge_RetriesAFlowWhoseTaskWasNeverCreated(t *testing.T) {
	t.Parallel()

	created := time.Date(2026, 11, 29, 14, 12, 0, 0, time.UTC)
	flow := database.Flow{ID: 14, Status: database.FlowStatusFailed, UpdatedAt: nullTime(created)}
	q := &watchdogFakeQuerier{tasks: []database.Task{
		{ID: 7, FlowID: 14, Status: database.TaskStatusFinished, UpdatedAt: nullTime(created.Add(-2 * time.Hour))},
	}}
	fc := newWatchdogController()
	fc.db = q
	w := newFlowWatchdog(fc)
	w.now = func() time.Time { return created.Add(time.Hour) }

	stopped, verdict := w.judge(flow, q.tasks)

	require.NotNil(t, stopped, "a flow that failed after its last task was read as nothing to replay")
	assert.Equal(t, resumeRetry, verdict.result,
		"a flow that failed after its last task finished was never replayed")
	assert.Equal(t, flowFailedToCreateTask, verdict.stop,
		"a flow-level failure was classified by the text of an older task's stop")
}

// A flow waiting for an answer is not an outage, even when its newest task
// failed earlier: whatever failed is not what the flow is doing now.
func TestWatchdog_judge_LeavesAWaitingFlowWithAnOlderFailedTask(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 29, 14, 12, 0, 0, time.UTC)
	flow := database.Flow{ID: 15, Status: database.FlowStatusWaiting, UpdatedAt: nullTime(now)}
	tasks := []database.Task{
		{ID: 42, FlowID: 15, Status: database.TaskStatusFailed, Result: "API returned unexpected status code: 502",
			UpdatedAt: nullTime(now.Add(-2 * time.Hour))},
		{ID: 43, FlowID: 15, Status: database.TaskStatusRunning, UpdatedAt: nullTime(now)},
	}
	fc := newWatchdogController()
	fc.db = &watchdogFakeQuerier{tasks: tasks}
	w := newFlowWatchdog(fc)
	w.now = func() time.Time { return now.Add(time.Hour) }

	_, verdict := w.judge(flow, tasks)

	assert.Equal(t, resumeNever, verdict.result, "a flow waiting on a running task was replayed")
}

// A flow the operator stopped is paused, and a pause is not a stop to replay:
// whatever failed before it, the flow stays where the operator put it until
// their next input. Reading the newest task alone would find the failure under
// the pause and put the flow back on.
func TestWatchdog_stoppedKind_LeavesAPausedRunAlone(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 11, 29, 14, 12, 0, 0, time.UTC)
	tasks := []database.Task{
		{ID: 42, Status: database.TaskStatusWaiting, WaitingReason: TaskWaitingOperatorStop, UpdatedAt: nullTime(at)},
		{ID: 41, Status: database.TaskStatusFailed, Result: "API returned unexpected status code: 502",
			UpdatedAt: nullTime(at.Add(-time.Hour))},
	}

	for _, flow := range []database.Flow{
		{ID: 15, Status: database.FlowStatusFailed, UpdatedAt: nullTime(at.Add(time.Minute))},
		{ID: 15, Status: database.FlowStatusWaiting, UpdatedAt: nullTime(at)},
	} {
		task, result := stoppedKind(flow, tasks)

		assert.Nil(t, task, "a paused flow was read as a stop to replay: %s", flow.Status)
		assert.Empty(t, result, "a paused flow was classified on the failure it walked over: %s", flow.Status)
	}
}

func TestWatchdog_stoppedKind_ReadsTheFailureTheFlowHitAfterItsLastTask(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 11, 29, 14, 12, 0, 0, time.UTC)
	tasks := []database.Task{
		{ID: 41, Status: database.TaskStatusFinished, UpdatedAt: nullTime(at.Add(-time.Hour))},
	}

	task, result := stoppedKind(database.Flow{Status: database.FlowStatusFailed, UpdatedAt: nullTime(at)}, tasks)
	require.NotNil(t, task, "a stop with no task row was read as a step inside the task")
	assert.Equal(t, int64(41), task.ID)
	assert.Equal(t, flowFailedToCreateTask, result)
}

func TestWatchdog_stoppedKind_IgnoresAFlowThatHasNotFailed(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 11, 29, 14, 12, 0, 0, time.UTC)
	tasks := []database.Task{
		{ID: 41, Status: database.TaskStatusFinished, UpdatedAt: nullTime(at.Add(-time.Hour))},
	}

	for _, status := range []database.FlowStatus{database.FlowStatusWaiting, database.FlowStatusRunning} {
		task, result := stoppedKind(database.Flow{Status: status, UpdatedAt: nullTime(at)}, tasks)
		assert.Nilf(t, task, "a %s flow was read as a failed creation the watchdog could replay", status)
		assert.Empty(t, result)
	}

	// A waiting flow parked by a failed creation keeps a flow row older than its
	// newest task, so only the status separates it from the flow that failed.
	before := at.Add(-time.Hour)
	task, _ := stoppedKind(database.Flow{Status: database.FlowStatusWaiting, UpdatedAt: nullTime(before)}, tasks)
	assert.Nil(t, task, "a waiting flow was judged on the failure that parked it")
}

// watchdogFakeMsgLog records every message the watchdog writes, refusing it
// while the context is done.
type watchdogFakeMsgLog struct {
	FlowMsgLogWorker

	onPut func(msg string)
}

func (l *watchdogFakeMsgLog) PutFlowMsg(
	ctx context.Context, _ database.MsglogType, _, msg string,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	l.onPut(msg)

	return 1, nil
}

func (l *watchdogFakeMsgLog) PutFlowMsgResult(
	ctx context.Context, _ database.MsglogType, _, msg, _ string, _ database.MsglogResultFormat,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	l.onPut(msg)

	return 1, nil
}

type watchdogFakeMsgLogController struct {
	MsgLogController

	log *watchdogFakeMsgLog
}

func (c *watchdogFakeMsgLogController) NewFlowMsgLog(
	context.Context, int64, subscriptions.FlowPublisher,
) (FlowMsgLogWorker, error) {
	return c.log, nil
}

// resumeOutcome is what retry leaves on the flow's message log after resume
// returns err. The log row says whether the flow was replayed, and a resume the
// worker accepted but had not finished inside the caller's deadline is a replay.
func resumeOutcome(t *testing.T, err error) string {
	t.Helper()

	var recorded []string

	fc := newWatchdogController()
	fc.db = &watchdogFakeQuerier{}
	fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{
		onPut: func(msg string) { recorded = append(recorded, msg) },
	}}

	w := newFlowWatchdog(fc)
	w.now = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	w.resumeTo = func(context.Context, database.Flow, *database.Task) error { return err }

	flow := database.Flow{ID: 13, Status: database.FlowStatusWaiting}
	w.retry(context.Background(), flow, &database.Task{ID: 9, Status: database.TaskStatusFailed})
	require.Len(t, recorded, 1, "every admitted attempt explains itself exactly once")

	return recorded[0]
}

func TestWatchdog_retry_ReportsAnAcceptedResumeAsOne(t *testing.T) {
	msg := resumeOutcome(t, fmt.Errorf("flow 13 input processing timeout: %w: %w", ErrInputAccepted, context.DeadlineExceeded))

	assert.Contains(t, msg, "attempt 1 of 3 resumed flow 13 after task 9",
		"an input the worker took and is still working on was reported as a flow that could not be resumed")
}

func TestWatchdog_retry_ReportsARefusedResumeAsOne(t *testing.T) {
	msg := resumeOutcome(t, fmt.Errorf("flow 13 input processing timeout: %w: %w", ErrInputNotAccepted, context.DeadlineExceeded))

	assert.Contains(t, msg, "could not resume flow 13",
		"an input the worker never took was reported as a resume, so nothing later explains the flow that never moved")
}

// A flow that stopped before it had a task has no task to name, and the replay
// still has to reach the worker.
func TestWatchdog_retry_ReplaysAFlowThatNeverHadATask(t *testing.T) {
	t.Parallel()

	var replayed []database.Flow

	fc := newWatchdogController()
	fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{onPut: func(string) {}}}
	w := newFlowWatchdog(fc)
	w.resumeTo = func(_ context.Context, flow database.Flow, _ *database.Task) error {
		replayed = append(replayed, flow)

		return nil
	}

	w.retry(context.Background(), database.Flow{ID: 14, Status: database.FlowStatusFailed}, nil)

	require.Len(t, replayed, 1, "a flow stopped before its first task was never replayed")
	assert.Equal(t, int64(14), replayed[0].ID)
}

func TestFlowController_StopWatched_ClosesTheFlowsTheWatchdogTook(t *testing.T) {
	t.Parallel()

	q := &finishFakeQuerier{flow: database.Flow{ID: 13, Status: database.FlowStatusWaiting}}
	fc, _, _ := newFinishController(q)
	fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{onPut: func(string) {}}}
	fc.watched = map[int64]struct{}{13: {}, 14: {}}

	fc.StopWatched(context.Background())

	require.Len(t, q.flowStatus, 2, "a flow the watchdog replayed was left for restore to run again")
	for _, update := range q.flowStatus {
		assert.Equal(t, database.FlowStatusFinished, update.Status)
	}
	assert.Empty(t, fc.watchedFlows(), "a second boot would stop the same flows for no reason")
}

// Automatic replay is opt-in, but watchdog housekeeping is not: with the
// default configuration (FlowAutoResumeEnabled=false) the real StartWatchdog
// loop must still reclaim orphaned created flows, expire autonomous waiting
// flows, expire stale running flows, and reconcile terminal flows with live
// work. Only the resumeRetry branch in consider may be gated by the opt-in.
func TestFlowController_StartWatchdog_RunsHousekeepingWithDefaultConfig(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		seed  func(*watchdogFakeQuerier)
		acted func(*flowController, *watchdogFakeQuerier) bool
		check func(*testing.T, *watchdogFakeQuerier)
	}{
		{
			name: "reclaims a created orphan",
			seed: func(q *watchdogFakeQuerier) {
				q.flows = []database.Flow{{
					ID:        80,
					UserID:    1,
					Status:    database.FlowStatusCreated,
					CreatedAt: nullTime(now.Add(-25 * time.Minute)),
					UpdatedAt: nullTime(now.Add(-25 * time.Minute)),
				}}
				q.active = 1
			},
			acted: func(fc *flowController, _ *watchdogFakeQuerier) bool {
				return fc.createdReclaims.Load() == 1
			},
			check: func(t *testing.T, q *watchdogFakeQuerier) {
				require.Len(t, q.flowStatus, 1)
				assert.Equal(t, database.FlowStatusFailed, q.flowStatus[0].Status)
				assert.Zero(t, q.active)
			},
		},
		{
			name: "expires an autonomous waiting flow",
			seed: func(q *watchdogFakeQuerier) {
				q.flows = []database.Flow{{
					ID:            81,
					UserID:        1,
					Status:        database.FlowStatusWaiting,
					EffectiveMode: "autonomous",
					CreatedAt:     nullTime(now.Add(-time.Hour)),
					UpdatedAt:     nullTime(now.Add(-31 * time.Minute)),
				}}
			},
			acted: func(_ *flowController, q *watchdogFakeQuerier) bool {
				return q.flowStatusWrites.Load() > 0
			},
			check: func(t *testing.T, q *watchdogFakeQuerier) {
				require.NotEmpty(t, q.flowStatus)
				assert.Equal(t, database.FlowStatusFinished, q.flowStatus[0].Status)
			},
		},
		{
			name: "expires a stale autonomous running flow",
			seed: func(q *watchdogFakeQuerier) {
				q.flows = []database.Flow{{
					ID:            82,
					UserID:        1,
					Status:        database.FlowStatusRunning,
					EffectiveMode: "autonomous",
					CreatedAt:     nullTime(now.Add(-time.Hour)),
					UpdatedAt:     nullTime(now.Add(-16 * time.Minute)),
				}}
				q.tasks = []database.Task{{
					ID:        820,
					FlowID:    82,
					Status:    database.TaskStatusRunning,
					UpdatedAt: nullTime(now.Add(-16 * time.Minute)),
				}}
				q.msglogs = []database.Msglog{{
					Type:      database.MsglogTypeDone,
					CreatedAt: nullTime(now.Add(-16 * time.Minute)),
				}}
			},
			acted: func(_ *flowController, q *watchdogFakeQuerier) bool {
				return q.flowStatusWrites.Load() > 0
			},
			check: func(t *testing.T, q *watchdogFakeQuerier) {
				require.NotEmpty(t, q.flowStatus)
				assert.Equal(t, database.FlowStatusFinished, q.flowStatus[0].Status)
			},
		},
		{
			name: "reconciles live work under a terminal flow",
			seed: func(q *watchdogFakeQuerier) {
				q.flows = []database.Flow{{
					ID:        83,
					UserID:    1,
					Status:    database.FlowStatusFinished,
					CreatedAt: nullTime(now.Add(-time.Hour)),
					UpdatedAt: nullTime(now),
				}}
				q.tasks = []database.Task{{
					ID:        830,
					FlowID:    83,
					Status:    database.TaskStatusRunning,
					UpdatedAt: nullTime(now),
				}}
			},
			acted: func(_ *flowController, q *watchdogFakeQuerier) bool {
				return q.taskStatusWrites.Load() > 0
			},
			check: func(t *testing.T, q *watchdogFakeQuerier) {
				require.NotEmpty(t, q.taskStatus)
				assert.Equal(t, int64(830), q.taskStatus[0].ID)
				assert.Equal(t, database.TaskStatusFailed, q.taskStatus[0].Status)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := &watchdogFakeQuerier{}
			tc.seed(q)

			fc := newWatchdogController()
			fc.db = q
			fc.cfg = &config.Config{} // default: FlowAutoResumeEnabled=false
			fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{onPut: func(string) {}}}
			fc.watchdog = newFlowWatchdog(fc)
			fc.watchdog.now = func() time.Time { return now }
			fc.watchdog.createdLease = 20 * time.Minute
			fc.watchdog.scanInterval = 10 * time.Millisecond

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				fc.StartWatchdog(ctx)
				close(done)
			}()

			require.Eventually(t, func() bool { return tc.acted(fc, q) }, 3*time.Second, 10*time.Millisecond,
				"watchdog housekeeping did not run with default auto-resume configuration")

			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("the watchdog did not stop when its context was cancelled")
			}

			tc.check(t, q)
		})
	}
}

func TestFlowController_StartWatchdog_RunsWhenAutoResumeIsEnabled(t *testing.T) {
	t.Parallel()

	fc := newWatchdogController()
	fc.cfg = &config.Config{FlowAutoResumeEnabled: true}
	fc.watchdog = newFlowWatchdog(fc)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		fc.StartWatchdog(ctx)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the watchdog did not stop when its context was cancelled")
	}
}

func TestWatchdog_consider_DoesNotReplayWhenAutoResumeIsDisabled(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	flow := database.Flow{ID: 21, Status: database.FlowStatusFailed, UpdatedAt: nullTime(now)}
	q := &watchdogFakeQuerier{tasks: []database.Task{
		{ID: 210, FlowID: 21, Status: database.TaskStatusFailed, Result: "API returned unexpected status code: 502", UpdatedAt: nullTime(now)},
	}}
	fc := newWatchdogController()
	fc.db = q
	fc.cfg = &config.Config{FlowAutoResumeEnabled: false}
	w := newFlowWatchdog(fc)
	w.now = func() time.Time { return now.Add(time.Hour) }
	replayed := false
	w.resumeTo = func(context.Context, database.Flow, *database.Task) error {
		replayed = true

		return nil
	}

	w.consider(context.Background(), flow)

	assert.False(t, replayed, "a failed flow was replayed although automatic replay was disabled")
}

func TestWatchdog_consider_ReplaysWhenAutoResumeIsEnabled(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	flow := database.Flow{ID: 22, Status: database.FlowStatusFailed, UpdatedAt: nullTime(now)}
	q := &watchdogFakeQuerier{tasks: []database.Task{
		{ID: 220, FlowID: 22, Status: database.TaskStatusFailed, Result: "API returned unexpected status code: 502", UpdatedAt: nullTime(now)},
	}}
	fc := newWatchdogController()
	fc.db = q
	fc.cfg = &config.Config{FlowAutoResumeEnabled: true}
	fc.mlc = &watchdogFakeMsgLogController{log: &watchdogFakeMsgLog{onPut: func(string) {}}}
	w := newFlowWatchdog(fc)
	w.now = func() time.Time { return now.Add(time.Hour) }
	replayed := false
	w.resumeTo = func(context.Context, database.Flow, *database.Task) error {
		replayed = true

		return nil
	}

	w.consider(context.Background(), flow)

	assert.True(t, replayed, "an opted-in watchdog did not replay a transiently failed flow")
}
