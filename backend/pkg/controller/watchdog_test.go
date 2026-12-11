package controller

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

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

	tasks    []database.Task
	subtasks map[int64][]database.Subtask
	msglogs  []database.Msglog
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
