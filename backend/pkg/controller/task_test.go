package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"opsagi/pkg/database"
	"opsagi/pkg/mode"
	"opsagi/pkg/providers"
	"opsagi/pkg/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// generatorFakeQuerier fails its writes once the context is done, the way pgx does.
type generatorFakeQuerier struct {
	database.Querier

	taskStatus    []database.UpdateTaskStatusParams
	failedResults []string
	subtasks      []database.Subtask
	subtasksErr   error
	subtaskLimit  int
	deleted       [][]int64
}

func (q *generatorFakeQuerier) CreateTask(ctx context.Context, arg database.CreateTaskParams) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}

	return database.Task{ID: 5, Status: arg.Status, Title: arg.Title}, nil
}

func (q *generatorFakeQuerier) UpdateTaskStatus(
	ctx context.Context, arg database.UpdateTaskStatusParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	q.taskStatus = append(q.taskStatus, arg)

	return database.Task{ID: arg.ID, Status: arg.Status}, nil
}

func (q *generatorFakeQuerier) UpdateTaskFailedResult(
	ctx context.Context, arg database.UpdateTaskFailedResultParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	q.taskStatus = append(q.taskStatus, database.UpdateTaskStatusParams{Status: database.TaskStatusFailed, ID: arg.ID})
	q.failedResults = append(q.failedResults, arg.Result)

	return database.Task{ID: arg.ID, Status: database.TaskStatusFailed, Result: arg.Result}, nil
}

func (q *generatorFakeQuerier) CreateSubtask(
	ctx context.Context, arg database.CreateSubtaskParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	if q.subtaskLimit > 0 && len(q.subtasks) == q.subtaskLimit {
		return database.Subtask{}, errors.New("subtask row rejected")
	}
	subtask := database.Subtask{
		ID: int64(len(q.subtasks) + 1), TaskID: arg.TaskID, Status: arg.Status,
		Title: arg.Title, Description: arg.Description,
	}
	q.subtasks = append(q.subtasks, subtask)

	return subtask, nil
}

func (q *generatorFakeQuerier) DeleteSubtasks(ctx context.Context, ids []int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	q.deleted = append(q.deleted, ids)

	return nil
}

func (q *generatorFakeQuerier) GetTaskSubtasks(context.Context, int64) ([]database.Subtask, error) {
	if q.subtasksErr != nil {
		return nil, q.subtasksErr
	}

	return q.subtasks, nil
}

type generatorFakeMsgLog struct {
	FlowMsgLogWorker

	err error
}

func (m generatorFakeMsgLog) PutTaskMsg(ctx context.Context, _ database.MsglogType, _ int64, _, _ string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	return 1, m.err
}

// generatorFakeProvider plans task 5's subtasks; with cancel set its user stops it mid-generation.
type generatorFakeProvider struct {
	providers.FlowProvider

	plan      []tools.SubtaskInfo
	err       error
	cancel    context.CancelFunc
	refineErr error
	refined   []tools.SubtaskInfo
}

func (generatorFakeProvider) GetTaskTitle(context.Context, string) (string, error) {
	return "generated title", nil
}

// The plan text carries language-dependent hint labels, so a fake without a
// language would panic rather than exercise the controller.
func (generatorFakeProvider) Language() string {
	return "English"
}

func (p generatorFakeProvider) GenerateSubtasks(ctx context.Context, _ int64) ([]tools.SubtaskInfo, error) {
	if p.cancel != nil {
		p.cancel()

		return nil, ctx.Err()
	}

	return p.plan, p.err
}

func (p generatorFakeProvider) RefineSubtasks(context.Context, int64) ([]tools.SubtaskInfo, error) {
	return p.refined, p.refineErr
}

func TestTask_AnExplicitlyEmptyGeneratorPlanRunsTheOriginalRequest(t *testing.T) {
	q := &generatorFakeQuerier{}
	pub := &cascadeFakePublisher{}
	flowCtx := &FlowContext{
		DB: q, UserID: 3, FlowID: 7,
		Provider:  generatorFakeProvider{plan: []tools.SubtaskInfo{}},
		Publisher: pub, MsgLog: generatorFakeMsgLog{},
	}
	const request = "Check the service and report what you find"

	worker, err := NewTaskWorker(context.Background(), flowCtx, request, nil)

	require.NoError(t, err)
	require.NotNil(t, worker)
	require.Len(t, q.subtasks, 1)
	assert.Equal(t, database.SubtaskStatusCreated, q.subtasks[0].Status)
	assert.Equal(t, "generated title", q.subtasks[0].Title)
	assert.Equal(t, request, q.subtasks[0].Description,
		"the fallback entry is labelled as an incident, so its subtask gets the diagnosis exit")
	assert.Empty(t, q.failedResults)
	require.Len(t, pub.taskSubtasks, 1)
	assert.Equal(t, q.subtasks, pub.taskSubtasks[0], "the executable fallback is published as the task plan")
}

func TestTask_AnAbsentGeneratorPlanIsNotAnExplicitEmptyPlan(t *testing.T) {
	q := &generatorFakeQuerier{}
	flowCtx := &FlowContext{
		DB: q, UserID: 3, FlowID: 7,
		Provider:  generatorFakeProvider{plan: nil},
		Publisher: &cascadeFakePublisher{}, MsgLog: generatorFakeMsgLog{},
	}

	_, err := NewTaskWorker(context.Background(), flowCtx, "check the service", nil)

	require.ErrorContains(t, err, "no subtasks generated")
	assert.Empty(t, q.subtasks, "a missing tool result must not turn into an executable request")
}

func TestTask_RefinerFailureKeepsTheExistingPlanOnlyForModelFailures(t *testing.T) {
	modelFailure := fmt.Errorf("Moonshot refused the refinement: %w", providers.ErrAgentModelCall)
	storageFailure := errors.New("subtask read failed")
	for _, tc := range []struct {
		name        string
		plan        []database.Subtask
		providerErr error
		dbErr       error
		cancelled   bool
		wantErr     error
	}{
		{
			name: "model refusal keeps the next planned subtask",
			plan: []database.Subtask{{ID: 1, Status: database.SubtaskStatusFinished},
				{ID: 2, Status: database.SubtaskStatusCreated}},
			providerErr: modelFailure,
		},
		{
			name:        "model refusal without a remaining subtask still stops",
			plan:        []database.Subtask{{ID: 1, Status: database.SubtaskStatusFinished}},
			providerErr: modelFailure, wantErr: providers.ErrAgentModelCall,
		},
		{
			name:  "database failure still stops",
			dbErr: storageFailure, wantErr: storageFailure,
		},
		{
			name:        "cancelled model run still stops",
			plan:        []database.Subtask{{ID: 2, Status: database.SubtaskStatusCreated}},
			providerErr: modelFailure, cancelled: true, wantErr: providers.ErrAgentModelCall,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			q := &generatorFakeQuerier{subtasks: tc.plan, subtasksErr: tc.dbErr}
			stc := NewSubtaskController(&TaskContext{
				TaskID:      5,
				FlowContext: FlowContext{DB: q, Provider: generatorFakeProvider{refineErr: tc.providerErr}},
			})

			err := stc.RefineSubtasks(ctx)
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.plan, q.subtasks, "refiner failure must not mutate the original plan")
		})
	}
}

func TestTask_RefineSubtasks_AppliesAnEmptyPlanAsADecisionToStop(t *testing.T) {
	newController := func(q *generatorFakeQuerier, provider generatorFakeProvider) SubtaskController {
		return NewSubtaskController(&TaskContext{
			TaskID: 5,
			FlowContext: FlowContext{
				DB:        q,
				Provider:  provider,
				Publisher: &cascadeFakePublisher{},
				MsgLog:    generatorFakeMsgLog{},
			},
		})
	}

	t.Run("an empty plan deletes the hypotheses that were left", func(t *testing.T) {
		q := &generatorFakeQuerier{subtasks: []database.Subtask{
			{ID: 1, Status: database.SubtaskStatusFinished},
			{ID: 7, Status: database.SubtaskStatusCreated},
		}}
		stc := newController(q, generatorFakeProvider{refined: []tools.SubtaskInfo{}})

		require.NoError(t, stc.RefineSubtasks(context.Background()))

		require.Len(t, q.deleted, 1, "the empty plan has to reach the rows it makes obsolete")
		assert.Equal(t, []int64{7}, q.deleted[0], "only a subtask still waiting to run is deleted")
		assert.Len(t, q.subtasks, 2, "nothing is planned in its place")
	})

	t.Run("a nil plan leaves the remaining hypotheses alone", func(t *testing.T) {
		q := &generatorFakeQuerier{subtasks: []database.Subtask{
			{ID: 7, Status: database.SubtaskStatusCreated},
		}}
		stc := newController(q, generatorFakeProvider{refined: nil})

		require.NoError(t, stc.RefineSubtasks(context.Background()))

		assert.Empty(t, q.deleted, "a refiner that said nothing cannot cancel the plan")
	})
}

func TestTask_NewTaskWorker_ClosesATaskThatCannotStart(t *testing.T) {
	newContext := func(q *generatorFakeQuerier, provider generatorFakeProvider) (*FlowContext, *cascadeFakePublisher) {
		pub := &cascadeFakePublisher{}

		return &FlowContext{
			DB:        q,
			UserID:    3,
			FlowID:    7,
			Provider:  provider,
			Publisher: pub,
			MsgLog:    generatorFakeMsgLog{},
		}, pub
	}
	failed := []database.UpdateTaskStatusParams{{Status: database.TaskStatusFailed, ID: 5}}

	t.Run("a refused generator marks the task failed and records why", func(t *testing.T) {
		refused := errors.New("vendor refused the prompt")
		q := &generatorFakeQuerier{}
		flowCtx, pub := newContext(q, generatorFakeProvider{err: refused})

		_, err := NewTaskWorker(context.Background(), flowCtx, "input", nil)

		require.ErrorIs(t, err, refused)
		assert.Equal(t, failed, q.taskStatus, "the task is not left in the created status")
		require.Len(t, q.failedResults, 1)
		assert.Contains(t, q.failedResults[0], "vendor refused the prompt")
		require.Len(t, pub.taskUpdated, 1)
		assert.Equal(t, database.TaskStatusFailed, pub.taskUpdated[0].Status)
		assert.Contains(t, pub.taskUpdated[0].Result, "vendor refused the prompt")
	})

	t.Run("a refused input log marks the task failed", func(t *testing.T) {
		unwritable := errors.New("msglog is unwritable")
		q := &generatorFakeQuerier{}
		flowCtx, pub := newContext(q, generatorFakeProvider{})
		flowCtx.MsgLog = generatorFakeMsgLog{err: unwritable}

		_, err := NewTaskWorker(context.Background(), flowCtx, "input", nil)

		require.ErrorIs(t, err, unwritable)
		assert.Equal(t, failed, q.taskStatus)
		assert.Len(t, pub.taskUpdated, 1)
	})

	t.Run("an unreadable subtask list marks the task failed", func(t *testing.T) {
		unreadable := errors.New("subtasks are unreadable")
		q := &generatorFakeQuerier{subtasksErr: unreadable}
		flowCtx, pub := newContext(q, generatorFakeProvider{plan: []tools.SubtaskInfo{{Title: "scan"}}})

		_, err := NewTaskWorker(context.Background(), flowCtx, "input", nil)

		require.ErrorIs(t, err, unreadable)
		assert.Equal(t, failed, q.taskStatus)
		assert.Len(t, pub.taskUpdated, 1)
	})

	t.Run("a generator that stops part way publishes the subtasks it committed", func(t *testing.T) {
		q := &generatorFakeQuerier{subtaskLimit: 2}
		flowCtx, pub := newContext(q, generatorFakeProvider{plan: []tools.SubtaskInfo{{Title: "a"}, {Title: "b"}, {Title: "c"}}})

		_, err := NewTaskWorker(context.Background(), flowCtx, "input", nil)

		require.ErrorContains(t, err, "subtask row rejected")
		require.Len(t, pub.taskSubtasks, 1)
		assert.Len(t, pub.taskSubtasks[0], 2, "the client sees the subtasks the database holds")
	})

	t.Run("a generator stopped by its user parks the task as waiting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		q := &generatorFakeQuerier{}
		flowCtx, pub := newContext(q, generatorFakeProvider{cancel: cancel})

		_, err := NewTaskWorker(ctx, flowCtx, "input", nil)

		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, []database.UpdateTaskStatusParams{
			{Status: database.TaskStatusWaiting, WaitingReason: TaskWaitingOperatorStop, ID: 5},
		}, q.taskStatus,
			"a stopped flow whose task closed as finished cannot be resumed: waiting is the status the next input picks up")
		assert.Len(t, pub.taskUpdated, 1)
	})
}

func TestTask_Report_RefusesACompletedTaskWithASentinel(t *testing.T) {
	t.Parallel()

	tw := &taskWorker{
		mx:        &sync.RWMutex{},
		completed: true,
		taskCtx:   &TaskContext{TaskID: 42},
	}

	// Every other field is nil, so a guard that fired after touching one would panic.
	assert.ErrorIs(t, tw.Report(context.Background()), ErrTaskAlreadyCompleted)
}

func TestTaskWorker_subtaskConcurrency_KeepsTheLoopSerialUnlessAsked(t *testing.T) {
	tests := []struct {
		name  string
		want  int
		given int
	}{
		{name: "unset", given: 0, want: 1},
		{name: "one is the serial default", given: 1, want: 1},
		{name: "two", given: 2, want: 2},
		{name: "the cap", given: maxSubtasksInFlight, want: maxSubtasksInFlight},
		{name: "above the cap", given: maxSubtasksInFlight + 5, want: maxSubtasksInFlight},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			worker := &taskWorker{taskCtx: &TaskContext{}}
			worker.taskCtx.SubtaskConcurrency = test.given

			if got := worker.subtaskConcurrency(); got != test.want {
				t.Errorf("subtaskConcurrency() = %d, want %d", got, test.want)
			}
		})
	}
}

// The batch handler leaves an interrupted run open: handleInterrupting has
// already parked it as waiting, and the flow's Run does not write a result over
// that (see TestTaskWorker_Run_DoesNotFinishARunCutOffByStop).
func TestTaskStatusAfterBatchError_ClosesOnABreakAndNotOnACancellation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		err       error
		want      database.TaskStatus
		wantClose bool
	}{
		{"a break closes the task as failed", errors.New("failed to perform agent chain"), database.TaskStatusFailed, true},
		{"an interrupted run is left open", context.Canceled, database.TaskStatusWaiting, false},
		{"a timed-out run is left open", context.DeadlineExceeded, database.TaskStatusWaiting, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			status, close := taskStatusAfterBatchError(tc.err)
			if status != tc.want || close != tc.wantClose {
				t.Errorf("got (%q, %v), want (%q, %v)", status, close, tc.want, tc.wantClose)
			}
		})
	}
}

// waitingQuestion stands in for a subtask worker: the routing reads four methods, and
// the embedded interface covers the rest of the contract.
type waitingQuestion struct {
	SubtaskWorker

	id    int64
	since time.Time
	open  bool
	got   []string
}

func (w *waitingQuestion) GetSubtaskID() int64 { return w.id }

func (w *waitingQuestion) IsCompleted() bool { return false }

func (w *waitingQuestion) IsWaiting() bool { return w.open }

func (w *waitingQuestion) WaitingSince() time.Time { return w.since }

func (w *waitingQuestion) PutInput(_ context.Context, input string) error {
	w.got = append(w.got, input)
	w.open = false

	return nil
}

type waitingQuestions []*waitingQuestion

func (q waitingQuestions) LoadSubtasks(context.Context, int64, TaskUpdater) error { return nil }

func (q waitingQuestions) GenerateSubtasks(context.Context) error { return nil }

func (q waitingQuestions) RefineSubtasks(context.Context) error { return nil }

func (q waitingQuestions) PopSubtasks(context.Context, TaskUpdater, int) ([]SubtaskWorker, error) {
	return nil, nil
}

func (q waitingQuestions) ListSubtasks(context.Context) []SubtaskWorker {
	list := make([]SubtaskWorker, 0, len(q))
	for _, question := range q {
		list = append(list, question)
	}

	return list
}

func (q waitingQuestions) GetSubtask(_ context.Context, id int64) (SubtaskWorker, error) {
	for _, question := range q {
		if question.id == id {
			return question, nil
		}
	}

	return nil, nil
}

func (q waitingQuestions) InvalidateSubtasks([]int64) {}

// TestTask_PutInput_AnswersTheOldestQuestionFirst pins what happens when two subtasks of
// one batch wait at once: the question asked first takes the answer sent first.
func TestTask_PutInput_AnswersTheOldestQuestionFirst(t *testing.T) {
	asked := time.Date(2026, 11, 23, 9, 7, 30, 0, time.UTC)

	early := &waitingQuestion{id: 149, since: asked, open: true}
	late := &waitingQuestion{id: 148, since: asked.Add(13 * time.Second), open: true}

	worker := &taskWorker{mx: &sync.RWMutex{}, stc: waitingQuestions{late, early}, waiting: true}

	require.NoError(t, worker.PutInput(context.Background(), "the first answer"))
	require.NoError(t, worker.PutInput(context.Background(), "the second answer"))

	assert.Equal(t, []string{"the first answer"}, early.got)
	assert.Equal(t, []string{"the second answer"}, late.got)
}

// TestTask_PutInput_LeavesAnAnsweredQuestionAlone covers the same routing with the other
// outcome: a subtask that already took an answer must not take the next one as well.
func TestTask_PutInput_LeavesAnAnsweredQuestionAlone(t *testing.T) {
	answered := &waitingQuestion{id: 150, since: time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC), open: true}
	silent := &waitingQuestion{id: 151, since: time.Date(2026, 11, 23, 9, 5, 0, 0, time.UTC), open: false}

	worker := &taskWorker{mx: &sync.RWMutex{}, stc: waitingQuestions{answered, silent}, waiting: true}

	require.NoError(t, worker.PutInput(context.Background(), "only answer"))
	require.NoError(t, worker.PutInput(context.Background(), "the spare answer"))

	assert.Equal(t, []string{"only answer"}, answered.got)
	assert.Empty(t, silent.got)
}

// TestTask_PutInput_RefusesWhenTheTaskIsNotWaiting keeps the gate in front of the routing.
func TestTask_PutInput_RefusesWhenTheTaskIsNotWaiting(t *testing.T) {
	question := &waitingQuestion{id: 152, since: time.Now(), open: true}
	worker := &taskWorker{mx: &sync.RWMutex{}, stc: waitingQuestions{question}, waiting: false}

	err := worker.PutInput(context.Background(), "an answer nobody asked for")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "task is not waiting")
	assert.Empty(t, question.got)
}

// settleFakeQuerier records the task status writes and answers the subtask read
// a status write makes.
type settleFakeQuerier struct {
	database.Querier

	taskStatus []database.UpdateTaskStatusParams
	flow       database.Flow
	flowErr    error
}

func (q *settleFakeQuerier) UpdateTaskStatus(
	ctx context.Context, arg database.UpdateTaskStatusParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	q.taskStatus = append(q.taskStatus, arg)

	return database.Task{ID: arg.ID, Status: arg.Status}, nil
}

func (*settleFakeQuerier) GetTaskSubtasks(context.Context, int64) ([]database.Subtask, error) {
	return nil, nil
}

func (q *settleFakeQuerier) GetFlow(context.Context, int64) (database.Flow, error) {
	return q.flow, q.flowErr
}

// writeUpFakeQuerier records the result and status writes a closing task makes,
// so a write-up can be read back as the operator would see it.
type writeUpFakeQuerier struct {
	settleFakeQuerier

	result string
	wrote  bool
}

func (q *writeUpFakeQuerier) UpdateTaskResult(
	ctx context.Context, arg database.UpdateTaskResultParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	q.result = arg.Result
	q.wrote = true

	return database.Task{ID: arg.ID, Result: arg.Result}, nil
}

// writeUpFakeMsgLog records the report rows a closing task writes.
type writeUpFakeMsgLog struct {
	FlowMsgLogWorker

	reports []string
}

func (m *writeUpFakeMsgLog) PutTaskMsg(
	ctx context.Context, _ database.MsglogType, _ int64, _, msg string,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	m.reports = append(m.reports, msg)

	return int64(len(m.reports)), nil
}

func (m *writeUpFakeMsgLog) PutTaskMsgResult(
	ctx context.Context, _ database.MsglogType, _ int64, _, msg, result string,
	_ database.MsglogResultFormat,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	m.reports = append(m.reports, msg+result)

	return int64(len(m.reports)), nil
}

type settleFakeUpdater struct {
	mx     *sync.Mutex
	status []database.FlowStatus
}

func (u *settleFakeUpdater) SetStatus(ctx context.Context, status database.FlowStatus) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	u.mx.Lock()
	defer u.mx.Unlock()
	u.status = append(u.status, status)

	return nil
}

// settleStatus writes status to a task worker that has already closed if closed
// is set, and returns the flow statuses the write back-propagated.
func settleStatus(t *testing.T, closed bool, status database.TaskStatus) []database.FlowStatus {
	t.Helper()

	q := &settleFakeQuerier{}
	u := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:        &sync.RWMutex{},
		taskCtx:   &TaskContext{FlowContext: FlowContext{DB: q, Publisher: &cascadeFakePublisher{}}, TaskID: 41},
		updater:   u,
		stc:       waitingQuestions{},
		completed: closed,
	}

	require.NoError(t, worker.SetStatus(context.Background(), status))

	return u.status
}

func TestTaskWorker_SetStatus_DoesNotReopenAFlowOverAClosedTask(t *testing.T) {
	t.Parallel()

	for _, status := range []database.TaskStatus{database.TaskStatusRunning, database.TaskStatusWaiting} {
		got := settleStatus(t, true, status)

		assert.Empty(t, got, "a subtask of a closed task moved the flow to %v, which re-runs the task that is already done", status)
	}
}

func TestTaskWorker_SetStatus_DoesNotWriteAClosedTaskBackToRunning(t *testing.T) {
	t.Parallel()

	q := &settleFakeQuerier{}
	worker := &taskWorker{
		mx:        &sync.RWMutex{},
		taskCtx:   &TaskContext{FlowContext: FlowContext{DB: q, Publisher: &cascadeFakePublisher{}}, TaskID: 41},
		updater:   &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:       waitingQuestions{},
		completed: true,
	}

	require.NoError(t, worker.SetStatus(context.Background(), database.TaskStatusRunning))
	assert.Empty(t, q.taskStatus,
		"a late sibling must not write the closed task row back to a non-terminal status")
}

func TestTaskWorker_SetStatus_StillBackPropagatesForAnOpenTask(t *testing.T) {
	t.Parallel()

	got := settleStatus(t, false, database.TaskStatusRunning)

	assert.Equal(t, []database.FlowStatus{database.FlowStatusRunning}, got,
		"an open task's own status must still move the flow")
}

// `waiting` alone cannot tell a run the operator stopped from one that asked a
// question, and the two want opposite things: the first is done until the
// operator says so, the second cannot go on without them. The reason travels
// with the status, and a task that leaves waiting no longer carries one.
func TestTaskWorker_SetStatus_RecordsWhyTheTaskWaitsAndClearsItOnTheWayOut(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status database.TaskStatus
		reason string
		want   string
	}{
		{"a run the operator stopped", database.TaskStatusWaiting, TaskWaitingOperatorStop, TaskWaitingOperatorStop},
		{"a run whose own step asked a question", database.TaskStatusWaiting, TaskWaitingUserInput, TaskWaitingUserInput},
		{"a run that is going again", database.TaskStatusRunning, TaskWaitingOperatorStop, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &settleFakeQuerier{}
			worker := &taskWorker{
				mx:      &sync.RWMutex{},
				taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, Publisher: &cascadeFakePublisher{}}, TaskID: 41},
				updater: &settleFakeUpdater{mx: &sync.Mutex{}},
				stc:     waitingQuestions{},
			}

			require.NoError(t, worker.setStatus(context.Background(), tc.status, tc.reason))

			require.Len(t, q.taskStatus, 1)
			assert.Equal(t, tc.status, q.taskStatus[0].Status)
			assert.Equal(t, tc.want, q.taskStatus[0].WaitingReason,
				"the reason a task waits must be recorded with the status and cleared when it stops waiting")
		})
	}
}

// A run the operator stopped is a pause, and a pause is not a stop to replay:
// the watchdog ran over the failure under it and put the flow back on, so the
// operator's stop lasted one scan.
func TestTaskWorker_handleInterrupting_MarksTheStopAsTheOperatorsNotARetry(t *testing.T) {
	t.Parallel()

	q := &settleFakeQuerier{}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, Publisher: &cascadeFakePublisher{}}, TaskID: 41},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     waitingQuestions{},
	}

	worker.handleInterrupting(context.Canceled)

	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, database.TaskStatusWaiting, q.taskStatus[0].Status)
	assert.Equal(t, TaskWaitingOperatorStop, q.taskStatus[0].WaitingReason,
		"an interrupted run was parked with a reason that invites the watchdog to replay it")
}

// A run that Stop cut off has an empty queue, exactly like a run whose subtasks
// all finished. Writing the up from it produced a task that was finished with no
// result -- the reporter was cancelled at its first model call and returned an
// empty success -- and finished is a status neither the operator's next input nor
// a watchdog replay can resume.
func TestTaskWorker_Run_DoesNotFinishARunCutOffByStop(t *testing.T) {
	t.Parallel()

	q := &settleFakeQuerier{}
	u := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, Publisher: &cascadeFakePublisher{}}, TaskID: 41},
		updater: u,
		stc:     waitingQuestions{},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.NoError(t, worker.Run(ctx))

	require.Len(t, q.taskStatus, 1, "a stopped run closed its task instead of parking it")
	assert.Equal(t, database.TaskStatusWaiting, q.taskStatus[0].Status,
		"a stopped run was written up, so the task reads as closed and nothing resumes it")
}

// A task whose generator never gave it a subtask reaches Run with an empty
// queue too, and there is nothing to write up: the reporter is asked to report
// on no work, fails the same way, and the task lands failed with an empty
// result. Waiting is the status a restart and an operator input both resume
// from, so the next attempt re-runs the generator.
func TestTaskWorker_Run_ParksATaskWhoseGeneratorGaveItNoSubtasks(t *testing.T) {
	t.Parallel()

	q := &settleFakeQuerier{}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, Publisher: &cascadeFakePublisher{}}, TaskID: 107},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     waitingQuestions{},
	}

	err := worker.Run(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "task 107 was given no subtasks to run")
	require.Len(t, q.taskStatus, 1, "a task with nothing to run went to the reporter and came back closed")
	assert.Equal(t, database.TaskStatusWaiting, q.taskStatus[0].Status,
		"the task must stay resumable, or the generator is never run again")
}

// A write-up that comes back empty used to be stored as-is, leaving the task
// failed with a blank result: the row then says the work failed without saying
// at what. The failure of the write-up is what gets recorded instead.
func TestTaskWorker_writeResult_RecordsWhyTheWriteUpIsEmpty(t *testing.T) {
	t.Parallel()

	q := &writeUpFakeQuerier{}
	logs := &writeUpFakeMsgLog{}
	worker := &taskWorker{
		mx: &sync.RWMutex{},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, Publisher: &cascadeFakePublisher{}, MsgLog: logs,
				Provider: writeUpFakeProvider{result: &tools.TaskResult{Result: "   "}},
			},
			TaskID: 107, TaskTitle: "Reply OK without calling tools",
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     waitingQuestions{},
	}

	err := worker.writeResult(context.Background())

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyWriteUp)
	require.True(t, q.wrote, "the task closed with no result written at all")
	assert.Contains(t, q.result, "closed without a write-up",
		"a blank result is indistinguishable from a flow that did nothing")
	require.Len(t, q.taskStatus, 1, "the task was left open after its write-up was refused")
	assert.Equal(t, database.TaskStatusFailed, q.taskStatus[0].Status)
	assert.Len(t, logs.reports, 1, "the operator is told why the result is empty")
	assert.Contains(t, logs.reports[0], "no text to write up")
}

// The reporter's own verdict decides nothing here: a write-up it calls
// successful but leaves blank is still a blank result, and pointing the reader
// at the subtasks is the one thing that text can honestly say.
func TestTaskWorker_writeResult_PointsAtTheSubtasksWhenASuccessfulWriteUpIsBlank(t *testing.T) {
	t.Parallel()

	success := tools.Bool(true)
	q := &writeUpFakeQuerier{}
	worker := &taskWorker{
		mx: &sync.RWMutex{},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, Publisher: &cascadeFakePublisher{}, MsgLog: &writeUpFakeMsgLog{},
				Provider: writeUpFakeProvider{result: &tools.TaskResult{Success: &success, Result: ""}},
			},
			TaskID: 57, TaskTitle: "Resume previous attempt",
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     waitingQuestions{},
	}

	require.NoError(t, worker.writeResult(context.Background()))

	require.True(t, q.wrote)
	assert.Contains(t, q.result, "returned no text for task 57",
		"a successful but blank write-up still cannot leave the column empty")
	assert.NotContains(t, q.result, "closed without a write-up",
		"the work finished; only its description is missing")
	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, database.TaskStatusFinished, q.taskStatus[0].Status)
}

type lifecycleSubtask struct {
	SubtaskWorker

	mx       sync.Mutex
	id       int64
	result   string
	terminal bool
	block    bool
	runErr   error
	canceled chan struct{}
}

func (s *lifecycleSubtask) GetSubtaskID() int64 { return s.id }

func (s *lifecycleSubtask) Run(ctx context.Context) error {
	if s.block {
		<-ctx.Done()
		if s.canceled != nil {
			close(s.canceled)
		}

		return ctx.Err()
	}
	if s.runErr != nil {
		return s.runErr
	}

	s.mx.Lock()
	defer s.mx.Unlock()
	s.terminal = true

	return nil
}

func (s *lifecycleSubtask) terminalResult() (string, bool) {
	s.mx.Lock()
	defer s.mx.Unlock()

	return s.result, s.terminal
}

func (s *lifecycleSubtask) IsCompleted() bool {
	s.mx.Lock()
	defer s.mx.Unlock()

	return s.terminal
}

func (s *lifecycleSubtask) GetResult(context.Context) (string, error) {
	return s.result, nil
}

func (s *lifecycleSubtask) Finish(context.Context) error {
	s.mx.Lock()
	defer s.mx.Unlock()
	s.terminal = true

	return nil
}

type taskBatchController struct {
	SubtaskController

	batches     [][]SubtaskWorker
	refineCalls int
}

func (c *taskBatchController) PopSubtasks(context.Context, TaskUpdater, int) ([]SubtaskWorker, error) {
	if len(c.batches) == 0 {
		return nil, nil
	}

	batch := c.batches[0]
	c.batches = c.batches[1:]

	return batch, nil
}

func (c *taskBatchController) ListSubtasks(context.Context) []SubtaskWorker {
	var subtasks []SubtaskWorker
	for _, batch := range c.batches {
		subtasks = append(subtasks, batch...)
	}

	return subtasks
}

func (c *taskBatchController) RefineSubtasks(context.Context) error {
	c.refineCalls++

	return nil
}

type taskLifecycleQuerier struct {
	settleFakeQuerier

	finished []database.UpdateTaskFinishedResultParams
	failed   []database.UpdateTaskFailedResultParams
}

func (q *taskLifecycleQuerier) UpdateTaskFinishedResult(
	ctx context.Context, arg database.UpdateTaskFinishedResultParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	q.finished = append(q.finished, arg)

	return database.Task{ID: arg.ID, Status: database.TaskStatusFinished, Result: arg.Result}, nil
}

func (q *taskLifecycleQuerier) UpdateTaskFailedResult(
	ctx context.Context, arg database.UpdateTaskFailedResultParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	q.failed = append(q.failed, arg)

	return database.Task{ID: arg.ID, Status: database.TaskStatusFailed, Result: arg.Result}, nil
}

func runLifecycleTask(t *testing.T, worker *taskWorker) error {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- worker.Run(context.Background()) }()

	return controllerReceive(t, done, "the task to converge")
}

func TestTaskWorker_Run_FinishesAOneShotFlowFromDiagnosisExit(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	terminal := &lifecycleSubtask{id: 1, result: "diagnosis: root cause found"}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		stc:     &taskBatchController{batches: [][]SubtaskWorker{{terminal}}},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}}, TaskID: 5},
		updater: updater,
	}

	require.NoError(t, runLifecycleTask(t, worker))

	require.Len(t, q.finished, 1, "the task must close from the exit tool result without asking the reporter")
	assert.Equal(t, "diagnosis: root cause found", q.finished[0].Result)
	assert.True(t, worker.IsCompleted())
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFinished}, updater.status)
}

func TestTaskWorker_Run_DoesNotWaitForABlockedSiblingAfterDiagnosisExit(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	terminal := &lifecycleSubtask{id: 1, result: "diagnosis: slow query located"}
	blocked := &lifecycleSubtask{id: 2, block: true, canceled: make(chan struct{})}
	controller := &taskBatchController{batches: [][]SubtaskWorker{{terminal, blocked}}}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		stc:     controller,
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}}, TaskID: 5},
		updater: updater,
	}

	require.NoError(t, runLifecycleTask(t, worker))

	select {
	case <-blocked.canceled:
	default:
		t.Fatal("the blocked sibling was not cancelled after the terminal diagnosis")
	}
	assert.Zero(t, controller.refineCalls, "a concluded diagnosis must not be re-planned")
	require.Len(t, q.finished, 1)
	assert.Equal(t, "diagnosis: slow query located", q.finished[0].Result)
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFinished}, updater.status)
}

func TestTaskWorker_Run_KeepsAnAutoFlowWaitingForTheNextTurn(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.FlowTypeAuto}
	terminal := &lifecycleSubtask{id: 1, result: "diagnosis: root cause found"}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		stc:     &taskBatchController{batches: [][]SubtaskWorker{{terminal}}},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}}, TaskID: 5},
		updater: updater,
	}

	require.NoError(t, runLifecycleTask(t, worker))

	require.Len(t, q.finished, 1)
	assert.Equal(t, []database.FlowStatus{database.FlowStatusWaiting}, updater.status)
}

func TestTaskWorker_Run_FinishesAnAutonomousAutoFlowFromItsExit(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.FlowTypeAuto, EffectiveMode: string(mode.Autonomous)}
	terminal := &lifecycleSubtask{id: 1, result: "diagnosis: root cause found"}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		stc:     &taskBatchController{batches: [][]SubtaskWorker{{terminal}}},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}}, TaskID: 5},
		updater: updater,
	}

	require.NoError(t, runLifecycleTask(t, worker))

	require.Len(t, q.finished, 1)
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFinished}, updater.status,
		"an autonomous auto flow must converge instead of waiting for a next turn nobody will send")
}

func TestTaskWorker_Run_ClosesABrokenBatchWithAFailureResult(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	broken := &lifecycleSubtask{id: 3, runErr: errors.New("model endpoint refused the chain")}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		stc:     &taskBatchController{batches: [][]SubtaskWorker{{broken}}},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}}, TaskID: 5},
		updater: updater,
	}

	err := runLifecycleTask(t, worker)

	require.Error(t, err)
	require.Len(t, q.failed, 1, "a broken batch must not leave the task running with an empty result")
	assert.Contains(t, q.failed[0].Result, "model endpoint refused the chain")
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFailed}, updater.status)
}

func TestTaskWorker_Run_DoesNotWaitForABlockedSiblingAfterABrokenSubtask(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	broken := &lifecycleSubtask{id: 3, runErr: errors.New("model endpoint refused the chain")}
	blocked := &lifecycleSubtask{id: 4, block: true, canceled: make(chan struct{})}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		stc:     &taskBatchController{batches: [][]SubtaskWorker{{broken, blocked}}},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}}, TaskID: 5},
		updater: updater,
	}

	err := runLifecycleTask(t, worker)

	require.Error(t, err)
	select {
	case <-blocked.canceled:
	default:
		t.Fatal("the blocked sibling was not cancelled after the broken subtask")
	}
	require.Len(t, q.failed, 1, "a broken batch must close the task")
	assert.Contains(t, q.failed[0].Result, "model endpoint refused the chain")
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFailed}, updater.status)
}
