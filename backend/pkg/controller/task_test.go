package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"opsagi/pkg/database"
	"opsagi/pkg/mode"
	obs "opsagi/pkg/observability"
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
		Title: arg.Title, Description: arg.Description, PlanMode: arg.PlanMode, AssignedRole: arg.AssignedRole,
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
	titleErr  error
	flowTitle string
}

func (p generatorFakeProvider) GetTaskTitle(context.Context, string) (string, error) {
	if p.titleErr != nil {
		return "", p.titleErr
	}

	return "generated title", nil
}

func (p generatorFakeProvider) Title() string {
	return p.flowTitle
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
	assert.Contains(t, q.subtasks[0].Description, request)
	assert.Contains(t, q.subtasks[0].Description, "Suggested owner: commander",
		"the explicit fallback must name its commander owner instead of relying on an omitted default")
	assert.Equal(t, tools.PlanModeDiagnosis, q.subtasks[0].PlanMode)
	assert.Equal(t, tools.CommanderRoleName, q.subtasks[0].AssignedRole)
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

func TestTask_TitleGenerationFailureFallsBackToFlowTitle(t *testing.T) {
	q := &generatorFakeQuerier{}
	flowCtx := &FlowContext{
		DB: q, UserID: 3, FlowID: 7,
		Provider: generatorFakeProvider{
			plan:      []tools.SubtaskInfo{},
			titleErr:  errors.New("API returned unexpected status code: 429"),
			flowTitle: "支付监控面板无数据排查",
		},
		Publisher: &cascadeFakePublisher{}, MsgLog: generatorFakeMsgLog{},
	}

	worker, err := NewTaskWorker(context.Background(), flowCtx, "target-203 支付服务监控面板无数据", nil)

	require.NoError(t, err)
	require.NotNil(t, worker)
	require.Len(t, q.subtasks, 1)
	assert.Equal(t, "支付监控面板无数据排查", worker.GetTitle())
	assert.Equal(t, tools.CommanderRoleName, q.subtasks[0].AssignedRole)
}

func TestTask_TitleGenerationFailureWithoutFlowTitleUsesInputPreview(t *testing.T) {
	q := &generatorFakeQuerier{}
	flowCtx := &FlowContext{
		DB: q, UserID: 3, FlowID: 7,
		Provider: generatorFakeProvider{
			plan:     []tools.SubtaskInfo{},
			titleErr: errors.New("model returned an empty response"),
		},
		Publisher: &cascadeFakePublisher{}, MsgLog: generatorFakeMsgLog{},
	}
	input := strings.Repeat("容量水位评估 ", 40)

	worker, err := NewTaskWorker(context.Background(), flowCtx, input, nil)

	require.NoError(t, err)
	require.NotNil(t, worker)
	require.Len(t, q.subtasks, 1)
	assert.Equal(t, 150, len([]rune(worker.GetTitle())))
	assert.True(t, strings.HasPrefix(worker.GetTitle(), "容量水位评估 容量水位评估"))
	assert.False(t, strings.HasSuffix(worker.GetTitle(), " "))
}

func TestTask_CancelledTitleGenerationStillFailsTaskCreation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	q := &generatorFakeQuerier{}
	flowCtx := &FlowContext{
		DB: q, UserID: 3, FlowID: 7,
		Provider: generatorFakeProvider{
			plan:      []tools.SubtaskInfo{},
			titleErr:  context.Canceled,
			flowTitle: "must not be used",
		},
		Publisher: &cascadeFakePublisher{}, MsgLog: generatorFakeMsgLog{},
	}

	_, err := NewTaskWorker(ctx, flowCtx, "check the service", nil)

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, q.subtasks)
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
		flowCtx, pub := newContext(q, generatorFakeProvider{plan: []tools.SubtaskInfo{{
			Title: "scan", Description: "scan the service", Mode: tools.PlanModeDiagnosis,
			AssignedTo: tools.LogAnalystToolName,
		}}})

		_, err := NewTaskWorker(context.Background(), flowCtx, "input", nil)

		require.ErrorIs(t, err, unreadable)
		assert.Equal(t, failed, q.taskStatus)
		assert.Len(t, pub.taskUpdated, 1)
	})

	t.Run("a generator that stops part way publishes the subtasks it committed", func(t *testing.T) {
		q := &generatorFakeQuerier{subtaskLimit: 2}
		flowCtx, pub := newContext(q, generatorFakeProvider{plan: []tools.SubtaskInfo{
			{Title: "a", Description: "check a", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName},
			{Title: "b", Description: "check b", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName},
			{Title: "c", Description: "check c", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.TriageToolName},
		}})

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
		{"an empty write-up is left open", ErrEmptyWriteUp, database.TaskStatusWaiting, false},
		{"a missing write-up is left open", ErrWriteUpMissing, database.TaskStatusWaiting, false},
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
	result     string
	taskState  database.TaskStatus
	flow       database.Flow
	flowErr    error
}

func (q *settleFakeQuerier) GetTask(ctx context.Context, id int64) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}

	return database.Task{ID: id, Status: q.taskState, Result: q.result}, nil
}

func (q *settleFakeQuerier) UpdateTaskResult(
	ctx context.Context, arg database.UpdateTaskResultParams,
) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}
	q.result = arg.Result

	return database.Task{ID: arg.ID, Result: arg.Result}, nil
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

func (*settleFakeQuerier) GetTaskPlannedSubtasks(context.Context, int64) ([]database.Subtask, error) {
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

func (q *writeUpFakeQuerier) GetTask(ctx context.Context, id int64) (database.Task, error) {
	if err := ctx.Err(); err != nil {
		return database.Task{}, err
	}

	return database.Task{ID: id, Result: q.result}, nil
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

// An autonomous flow has no operator to resume a task that never got a plan.
// Leaving it waiting would strand the flow forever with automatic replay off,
// so the task and the flow must be recorded as failed instead.
func TestTaskWorker_Run_AutonomousClosesATaskWithoutSubtasksAsFailed(t *testing.T) {
	t.Parallel()

	q := &settleFakeQuerier{flow: database.Flow{
		ID: 9, FlowType: tools.PlanModeDiagnosis, EffectiveMode: string(mode.Autonomous),
	}}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, Publisher: &cascadeFakePublisher{}, EffectiveMode: string(mode.Autonomous)}, TaskID: 107},
		updater: updater,
		stc:     waitingQuestions{},
	}

	err := worker.Run(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "task 107 was given no subtasks to run")
	require.NotEmpty(t, q.taskStatus)
	assert.Equal(t, database.TaskStatusFailed, q.taskStatus[len(q.taskStatus)-1].Status,
		"an autonomous task with no plan must be failed, not parked as waiting")
	assert.True(t, worker.IsCompleted())
	assert.False(t, worker.IsWaiting())
	require.Contains(t, updater.status, database.FlowStatusFailed,
		"the failed task must fail its autonomous flow")
	assert.Contains(t, q.result, "autonomous flow was closed as failed")
}

// A write-up that comes back empty must not close the task. The audit note in
// the result records why it has no write-up yet, and the task stays waiting so
// a later report can replace the note.
func TestTaskWorker_writeResult_ParksAnEmptyWriteUpAsRetryable(t *testing.T) {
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
	assert.True(t, strings.HasPrefix(q.result, writeUpMissingPrefix),
		"the result must record that the write-up is missing")
	assert.True(t, worker.IsWaiting(), "the task must stay resumable after an empty write-up")
	assert.False(t, worker.IsCompleted(), "an empty write-up must not close the task")
	require.Len(t, q.taskStatus, 1, "the task was left open after its write-up was refused")
	assert.Equal(t, database.TaskStatusWaiting, q.taskStatus[0].Status)
	assert.Equal(t, TaskWaitingRetryableStop, q.taskStatus[0].WaitingReason)
	assert.Len(t, logs.reports, 1, "the operator is told why the result is empty")
	assert.Contains(t, logs.reports[0], "no usable write-up")
}

// The same empty write-up in an autonomous flow cannot stay resumable: nobody
// will retry the report, so the task and flow must close as failed.
func TestTaskWorker_writeResult_AutonomousClosesAnEmptyWriteUpAsFailed(t *testing.T) {
	t.Parallel()

	q := &writeUpFakeQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis, EffectiveMode: string(mode.Autonomous)}
	logs := &writeUpFakeMsgLog{}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx: &sync.RWMutex{},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}, MsgLog: logs,
				EffectiveMode: string(mode.Autonomous),
				Provider:      writeUpFakeProvider{result: &tools.TaskResult{Result: "   "}},
			},
			TaskID: 107, TaskTitle: "Reply OK without calling tools",
		},
		updater: updater,
		stc:     waitingQuestions{},
	}

	err := worker.writeResult(context.Background())

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyWriteUp)
	require.NotEmpty(t, q.taskStatus)
	assert.Equal(t, database.TaskStatusFailed, q.taskStatus[len(q.taskStatus)-1].Status,
		"an autonomous task with no write-up must be failed, not waiting")
	assert.True(t, worker.IsCompleted())
	assert.False(t, worker.IsWaiting())
	require.Contains(t, updater.status, database.FlowStatusFailed)
	assert.Contains(t, q.result, "autonomous flow was closed as failed")
	assert.Len(t, logs.reports, 1)
}

// A reporter that calls a blank write-up successful is still returning no
// write-up; it must not turn the task into a finished row with placeholder text.
func TestTaskWorker_writeResult_DoesNotFinishASuccessfulBlankWriteUp(t *testing.T) {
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

	err := worker.writeResult(context.Background())

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyWriteUp)
	require.True(t, q.wrote)
	assert.True(t, strings.HasPrefix(q.result, writeUpMissingPrefix),
		"a successful but blank write-up still needs an audit note")
	assert.True(t, worker.IsWaiting())
	assert.False(t, worker.IsCompleted())
	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, database.TaskStatusWaiting, q.taskStatus[0].Status)
	assert.Equal(t, TaskWaitingRetryableStop, q.taskStatus[0].WaitingReason)
}

// A complete report is the task's deliverable. success=false means the
// diagnosis/remediation is unverified, not that no report was produced; the
// task still closes finished and the unverified semantics remain auditable.
func TestTaskWorker_writeResult_CompleteFailureReportClosesFinished(t *testing.T) {
	t.Parallel()

	reportedFailure := tools.Bool(false)
	const report = "## 一句话结论\n\n部分成功（诊断未收口）：verdict=unverified，根因还缺一条证据。"
	q := &writeUpFakeQuerier{}
	logs := &writeUpFakeMsgLog{}
	worker := &taskWorker{
		mx: &sync.RWMutex{},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, Publisher: &cascadeFakePublisher{}, MsgLog: logs,
				Provider: writeUpFakeProvider{result: &tools.TaskResult{
					Success: &reportedFailure,
					Result:  report,
					Message: "报告已交付，诊断仍未验证",
				}},
			},
			TaskID: 71, TaskTitle: "确认订单服务影响面",
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     waitingQuestions{},
	}

	require.NoError(t, worker.writeResult(context.Background()))

	assert.True(t, worker.IsCompleted(), "a complete report closes the task")
	assert.False(t, worker.IsWaiting())
	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, database.TaskStatusFinished, q.taskStatus[0].Status,
		"reporter success=false describes an unverified diagnosis, not a failed task")
	assert.Contains(t, q.result, report, "the complete report must be preserved")
	assert.Contains(t, q.result, reporterUnverifiedAuditNote,
		"the unverified/failure semantics must remain in the task audit")
	assert.Contains(t, q.result, "success=false")
	assert.Contains(t, q.result, "unverified")
	require.Len(t, logs.reports, 1, "the report is published once")
	assert.Contains(t, logs.reports[0], report)
	assert.Contains(t, logs.reports[0], reporterUnverifiedAuditNote)
}

// The ordinary success=true case must keep storing the delivered report
// verbatim and closing the task as finished.
func TestTaskWorker_writeResult_CompleteSuccessReportClosesFinished(t *testing.T) {
	t.Parallel()

	reportedSuccess := tools.Bool(true)
	const report = "## 一句话结论\n\n成功：根因已确认，证据完整。"
	q := &writeUpFakeQuerier{}
	logs := &writeUpFakeMsgLog{}
	worker := &taskWorker{
		mx: &sync.RWMutex{},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, Publisher: &cascadeFakePublisher{}, MsgLog: logs,
				Provider: writeUpFakeProvider{result: &tools.TaskResult{
					Success: &reportedSuccess,
					Result:  report,
					Message: "诊断完成，根因已确认",
				}},
			},
			TaskID: 72, TaskTitle: "定位连接池瓶颈",
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     waitingQuestions{},
	}

	require.NoError(t, worker.writeResult(context.Background()))

	assert.True(t, worker.IsCompleted())
	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, database.TaskStatusFinished, q.taskStatus[0].Status)
	assert.Equal(t, report, q.result, "a normal success report is stored verbatim")
	assert.NotContains(t, q.result, reporterUnverifiedAuditNote)
	require.Len(t, logs.reports, 1)
	assert.Contains(t, logs.reports[0], report)
}

// success=false cannot excuse an empty report: without usable text the
// existing retryable-park path still applies instead of closing the task.
func TestTaskWorker_writeResult_FailedFlagWithEmptyReportStillParks(t *testing.T) {
	t.Parallel()

	reportedFailure := tools.Bool(false)
	q := &writeUpFakeQuerier{}
	logs := &writeUpFakeMsgLog{}
	worker := &taskWorker{
		mx: &sync.RWMutex{},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, Publisher: &cascadeFakePublisher{}, MsgLog: logs,
				Provider: writeUpFakeProvider{result: &tools.TaskResult{Success: &reportedFailure, Result: "  \n\t"}},
			},
			TaskID: 73, TaskTitle: "无报告的失败",
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     waitingQuestions{},
	}

	err := worker.writeResult(context.Background())

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyWriteUp)
	require.True(t, q.wrote)
	assert.True(t, strings.HasPrefix(q.result, writeUpMissingPrefix))
	assert.True(t, worker.IsWaiting(), "an empty report remains retryable")
	assert.False(t, worker.IsCompleted())
	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, database.TaskStatusWaiting, q.taskStatus[0].Status)
	assert.Equal(t, TaskWaitingRetryableStop, q.taskStatus[0].WaitingReason)
}

// A previous attempt may have committed its result just before the process
// stopped. A later blank report must use that text instead of replacing it.
func TestTaskWorker_writeResult_PreservesAnExistingResult(t *testing.T) {
	t.Parallel()

	q := &taskLifecycleQuerier{settleFakeQuerier: settleFakeQuerier{result: "diagnosis already committed"}}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	worker := &taskWorker{
		mx: &sync.RWMutex{},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}, MsgLog: &writeUpFakeMsgLog{},
				Provider: writeUpFakeProvider{result: &tools.TaskResult{Result: "   "}},
			},
			TaskID: 57,
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     waitingQuestions{},
	}

	require.NoError(t, worker.writeResult(context.Background()))

	require.Len(t, q.finished, 1)
	assert.Equal(t, "diagnosis already committed", q.finished[0].Result)
}

// A completed subtask's conclusion is a usable fallback when the reporter
// cannot produce one; it closes the task with real evidence, not a placeholder.
func TestTaskWorker_writeResult_UsesACompletedSubtaskResult(t *testing.T) {
	t.Parallel()

	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	subtask := &lifecycleSubtask{id: 2, result: "subtask found the slow query", terminal: true}
	worker := &taskWorker{
		mx: &sync.RWMutex{},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}, MsgLog: &writeUpFakeMsgLog{},
				Provider: writeUpFakeProvider{result: &tools.TaskResult{Result: ""}},
			},
			TaskID: 57,
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     &taskBatchController{batches: [][]SubtaskWorker{{subtask}}},
	}

	require.NoError(t, worker.writeResult(context.Background()))

	require.Len(t, q.finished, 1)
	assert.Equal(t, "subtask found the slow query", q.finished[0].Result)
}

// A reporter that cannot be reached still falls back to a completed subtask
// conclusion, closing the task as finished instead of stranding it.
func TestTaskWorker_writeResult_ReporterUnavailableFallsBackToCompletedSubtask(t *testing.T) {
	t.Parallel()

	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	subtask := &lifecycleSubtask{id: 2, result: "subtask found the slow query", terminal: true}
	worker := &taskWorker{
		mx: &sync.RWMutex{},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}, MsgLog: &writeUpFakeMsgLog{},
				Provider: writeUpFakeProvider{err: errors.New("reporter gateway unavailable")},
			},
			TaskID: 57,
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     &taskBatchController{batches: [][]SubtaskWorker{{subtask}}},
	}

	require.NoError(t, worker.writeResult(context.Background()))

	require.Len(t, q.finished, 1)
	assert.Equal(t, "subtask found the slow query", q.finished[0].Result)
	assert.True(t, worker.IsCompleted())
	assert.False(t, worker.IsWaiting())
}

type lifecycleSubtask struct {
	SubtaskWorker

	mx       sync.Mutex
	id       int64
	result   string
	terminal bool
	status   database.SubtaskStatus
	open     bool
	block    bool
	runErr   error
	delay    time.Duration
	onRun    func()
	started  chan struct{}
	release  chan struct{}
	canceled chan struct{}
}

func (s *lifecycleSubtask) GetSubtaskID() int64 { return s.id }

func (s *lifecycleSubtask) Run(ctx context.Context) error {
	if s.started != nil {
		close(s.started)
	}

	if s.block {
		<-ctx.Done()
		if s.canceled != nil {
			close(s.canceled)
		}

		return ctx.Err()
	}

	if s.release != nil {
		select {
		case <-s.release:
		case <-ctx.Done():
			if s.canceled != nil {
				close(s.canceled)
			}

			return ctx.Err()
		}
	}

	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			if s.canceled != nil {
				close(s.canceled)
			}

			return ctx.Err()
		}
	}

	if s.runErr != nil {
		return s.runErr
	}

	if s.onRun != nil {
		s.onRun()
	}

	s.mx.Lock()
	defer s.mx.Unlock()
	s.terminal = !s.open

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
	s.mx.Lock()
	defer s.mx.Unlock()

	return s.result, nil
}

func (s *lifecycleSubtask) SetResult(_ context.Context, result string) error {
	s.mx.Lock()
	defer s.mx.Unlock()

	s.result = result

	return nil
}

func (s *lifecycleSubtask) Finish(context.Context) error {
	s.mx.Lock()
	defer s.mx.Unlock()
	s.terminal = true
	s.status = database.SubtaskStatusFinished

	return nil
}

func (s *lifecycleSubtask) SetStatus(_ context.Context, status database.SubtaskStatus) error {
	s.mx.Lock()
	defer s.mx.Unlock()
	s.status = status
	if terminalSubtaskStatus(status) {
		s.terminal = true
	}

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

	finished      []database.UpdateTaskFinishedResultParams
	failed        []database.UpdateTaskFailedResultParams
	planned       []database.Subtask
	subtasks      []database.Subtask
	subtaskStatus []database.UpdateSubtaskStatusParams
}

func (q *taskLifecycleQuerier) GetTaskPlannedSubtasks(
	ctx context.Context, taskID int64,
) ([]database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	planned := make([]database.Subtask, 0, len(q.planned))
	for _, subtask := range q.subtasks {
		if subtask.TaskID != 0 && subtask.TaskID != taskID {
			continue
		}
		if subtask.Status == database.SubtaskStatusCreated || subtask.Status == database.SubtaskStatusWaiting {
			planned = append(planned, subtask)
		}
	}

	return append(planned, q.planned...), nil
}

func (q *taskLifecycleQuerier) GetTaskSubtasks(
	ctx context.Context, taskID int64,
) ([]database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	subtasks := make([]database.Subtask, 0, len(q.subtasks))
	for _, subtask := range q.subtasks {
		if subtask.TaskID == 0 || subtask.TaskID == taskID {
			subtasks = append(subtasks, subtask)
		}
	}

	return subtasks, nil
}

func (q *taskLifecycleQuerier) GetSubtask(
	ctx context.Context, subtaskID int64,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	for _, subtask := range q.subtasks {
		if subtask.ID == subtaskID {
			return subtask, nil
		}
	}

	return database.Subtask{}, sql.ErrNoRows
}

func (q *taskLifecycleQuerier) UpdateSubtaskResultIfEmpty(
	ctx context.Context, arg database.UpdateSubtaskResultIfEmptyParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	for i := range q.subtasks {
		if q.subtasks[i].ID != arg.ID {
			continue
		}
		if strings.TrimSpace(q.subtasks[i].Result) != "" {
			return database.Subtask{}, sql.ErrNoRows
		}
		q.subtasks[i].Result = arg.Result

		return q.subtasks[i], nil
	}

	return database.Subtask{}, sql.ErrNoRows
}

func (q *taskLifecycleQuerier) UpdateSubtaskStatus(
	ctx context.Context, arg database.UpdateSubtaskStatusParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	q.subtaskStatus = append(q.subtaskStatus, arg)
	for i := range q.subtasks {
		if q.subtasks[i].ID != arg.ID {
			continue
		}
		q.subtasks[i].Status = arg.Status

		return q.subtasks[i], nil
	}

	return database.Subtask{ID: arg.ID, Status: arg.Status}, nil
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

// taskPlanController models production ListSubtasks semantics: it returns
// every worker this run has ever claimed, including completed ones, instead of
// only the batches still waiting to be popped.
type taskPlanController struct {
	SubtaskController

	q       *taskLifecycleQuerier
	loaded  []SubtaskWorker
	workers []SubtaskWorker
}

func (c *taskPlanController) PopSubtasks(
	ctx context.Context, _ TaskUpdater, limit int,
) ([]SubtaskWorker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit < 1 {
		limit = 1
	}

	workers := make([]SubtaskWorker, 0, limit)
	for i := range c.q.subtasks {
		if len(workers) == limit {
			break
		}
		subtask := &c.q.subtasks[i]
		if subtask.Status != database.SubtaskStatusCreated {
			continue
		}

		// Real PopSubtasks leaves the status to the worker; marking it here
		// keeps this fake's remaining-plan query moving without running a
		// full subtaskWorker chain.
		subtask.Status = database.SubtaskStatusRunning
		worker := &lifecycleSubtask{
			id:      subtask.ID,
			result:  fmt.Sprintf("evidence from subtask %d", subtask.ID),
			started: make(chan struct{}),
		}
		c.workers = append(c.workers, worker)
		workers = append(workers, worker)
	}

	return workers, nil
}

func (c *taskPlanController) ListSubtasks(context.Context) []SubtaskWorker {
	all := make([]SubtaskWorker, 0, len(c.loaded)+len(c.workers))
	all = append(all, c.loaded...)

	return append(all, c.workers...)
}

func (c *taskPlanController) RefineSubtasks(context.Context) error {
	return nil
}

// staticSubtaskController reports a fixed set of loaded workers, as a task
// reloaded after a restart sees its completed subtasks.
type staticSubtaskController struct {
	SubtaskController

	workers []SubtaskWorker
}

func (c *staticSubtaskController) ListSubtasks(context.Context) []SubtaskWorker {
	return c.workers
}

func runLifecycleTask(t *testing.T, worker *taskWorker) error {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- worker.Run(context.Background()) }()

	return controllerReceive(t, done, "the task to converge")
}

func TestTaskWorker_Run_ReportsAfterOneShotDiagnosisExit(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	terminal := &lifecycleSubtask{id: 1, result: "diagnosis: root cause found"}
	logs := &writeUpFakeMsgLog{}
	success := tools.Bool(true)
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: [][]SubtaskWorker{{terminal}}},
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB:        q,
			FlowID:    9,
			Publisher: &cascadeFakePublisher{},
			MsgLog:    logs,
			Provider: writeUpFakeProvider{result: &tools.TaskResult{
				Success: &success,
				Result:  "reporter: incident report",
			}},
		}, TaskID: 5},
		updater: updater,
	}

	require.NoError(t, runLifecycleTask(t, worker))

	assert.Equal(t, "reporter: incident report", q.result,
		"the final reporter write-up must replace the exit fallback in the task result")
	require.NotEmpty(t, q.taskStatus)
	assert.Equal(t, database.TaskStatusFinished, q.taskStatus[len(q.taskStatus)-1].Status)
	require.Len(t, logs.reports, 1, "the reporter write-up must be published as the task report")
	assert.Contains(t, logs.reports[0], "reporter: incident report")
	assert.True(t, worker.IsCompleted())
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFinished}, updater.status)
}

// A diagnosis exit is not the task's answer until every sibling it was planned
// with has finished: their evidence is what makes the conclusion defensible.
func TestTaskWorker_Run_WaitsForEverySiblingAfterDiagnosisExit(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	terminal := &lifecycleSubtask{id: 1, result: "diagnosis: slow query located"}
	sibling := &lifecycleSubtask{
		id: 2, open: true, result: "sibling evidence: lock wait 12s",
		started: make(chan struct{}), release: make(chan struct{}), canceled: make(chan struct{}),
	}
	reporterCalled := make(chan struct{})
	controller := &taskBatchController{batches: [][]SubtaskWorker{{terminal, sibling}}}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: controller,
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB:        q,
			FlowID:    9,
			Publisher: &cascadeFakePublisher{},
			Provider: writeUpFakeProvider{
				result: &tools.TaskResult{Result: ""},
				onCall: func() { close(reporterCalled) },
			},
		}, TaskID: 5},
		updater: updater,
	}

	done := make(chan error, 1)
	go func() { done <- worker.Run(context.Background()) }()

	select {
	case <-sibling.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the sibling never started")
	}

	select {
	case err := <-done:
		t.Fatalf("the task returned before its sibling finished: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	select {
	case <-sibling.canceled:
		t.Fatal("the sibling was cancelled after the terminal diagnosis")
	default:
	}
	select {
	case <-reporterCalled:
		t.Fatal("the reporter ran before its sibling finished")
	default:
	}

	close(sibling.release)

	require.NoError(t, controllerReceive(t, done, "the task to converge after its sibling finished"))
	assert.Equal(t, "sibling evidence: lock wait 12s", sibling.result,
		"evidence from the sibling must survive the batch")
	select {
	case <-reporterCalled:
	default:
		t.Fatal("the reporter was not called after the exit conclusion")
	}
	assert.Zero(t, controller.refineCalls, "a concluded diagnosis must not be re-planned")
	require.Len(t, q.finished, 1)
	assert.Equal(t, "diagnosis: slow query located", q.finished[0].Result)
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFinished}, updater.status)
}

// The reporter is the final layer, not a replacement for the exit conclusion.
// When it fails, the task still finishes with the exit result and the flow
// closes instead of losing an otherwise complete diagnosis.
func TestTaskWorker_Run_FallsBackToExitResultWhenReporterFails(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis, EffectiveMode: string(mode.Autonomous)}
	terminal := &lifecycleSubtask{id: 1, result: "diagnosis: root cause found"}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: [][]SubtaskWorker{{terminal}}},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB:            q,
				FlowID:        9,
				Publisher:     &cascadeFakePublisher{},
				EffectiveMode: string(mode.Autonomous),
				Provider:      writeUpFakeProvider{err: errors.New("reporter gateway unavailable")},
			},
			TaskID: 5,
		},
		updater: updater,
	}

	require.NoError(t, runLifecycleTask(t, worker))

	require.Len(t, q.finished, 1, "a reporter failure must close the task with the exit conclusion")
	assert.Equal(t, "diagnosis: root cause found", q.finished[0].Result)
	assert.True(t, worker.IsCompleted())
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFinished}, updater.status,
		"the flow must still finish because the exit conclusion is a valid fallback")
}

// An analyst finding ends one investigation step, not the task. With
// concurrency 1 the finding is the only subtask of its batch, and the rest of
// the plan must still run instead of being left in created.
func TestTaskWorker_Run_KeepsPlannedSubtasksAfterAnAnalystFinding(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	finding := &lifecycleSubtask{id: 1, result: "finding: disk pressure on /var"}
	remaining := &lifecycleSubtask{
		id: 2, open: true, result: "evidence: inode usage 98%",
		started: make(chan struct{}),
	}
	controller := &taskBatchController{batches: [][]SubtaskWorker{{finding}, {remaining}}}
	q.planned = []database.Subtask{{ID: 2, TaskID: 5, Status: database.SubtaskStatusCreated}}
	remaining.onRun = func() { q.planned = nil }
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: controller,
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB:        q,
			FlowID:    9,
			Publisher: &cascadeFakePublisher{},
			Provider:  writeUpFakeProvider{result: &tools.TaskResult{Result: ""}},
		}, TaskID: 5},
		updater: updater,
	}

	require.NoError(t, runLifecycleTask(t, worker))

	select {
	case <-remaining.started:
	default:
		t.Fatal("the remaining planned subtask never ran")
	}
	require.Len(t, q.finished, 1, "the task closes once, after the whole plan runs")
	assert.Equal(t, "finding: disk pressure on /var", q.finished[0].Result,
		"the analyst finding is kept as the fallback conclusion")
	assert.Equal(t, 1, controller.refineCalls)
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFinished}, updater.status)
}

// ListSubtasks returns every worker a run ever claimed, including completed
// ones from an earlier attempt. That count must never be the plan's limit: a
// ninth planned subtask still has to run after eight workers have finished.
func TestTaskWorker_Run_ContinuesCreatedRowsAfterEightCompletedWorkers(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}

	loaded := make([]SubtaskWorker, 0, 8)
	for i := 1; i <= 8; i++ {
		q.subtasks = append(q.subtasks, database.Subtask{
			ID: int64(i), TaskID: 5, Status: database.SubtaskStatusFinished,
			Result: fmt.Sprintf("finished evidence %d", i),
		})
		loaded = append(loaded, &lifecycleSubtask{
			id: int64(i), terminal: true, result: fmt.Sprintf("finished evidence %d", i),
		})
	}
	q.subtasks = append(q.subtasks,
		database.Subtask{ID: 9, TaskID: 5, Status: database.SubtaskStatusCreated},
		database.Subtask{ID: 10, TaskID: 5, Status: database.SubtaskStatusCreated},
	)

	controller := &taskPlanController{q: q, loaded: loaded}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: controller,
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB:        q,
			FlowID:    9,
			Publisher: &cascadeFakePublisher{},
			MsgLog:    &writeUpFakeMsgLog{},
			Provider:  writeUpFakeProvider{result: &tools.TaskResult{Result: "task report"}},
		}, TaskID: 5},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
	}

	require.NoError(t, runLifecycleTask(t, worker))

	require.Len(t, controller.workers, 2, "the two rows created after the restart must be claimed")
	for _, claimed := range controller.workers {
		select {
		case <-claimed.(*lifecycleSubtask).started:
		default:
			t.Fatalf("created subtask %d never ran", claimed.GetSubtaskID())
		}
	}
	for _, subtask := range q.subtasks {
		assert.Equal(t, database.SubtaskStatusFinished, subtask.Status,
			"subtask %d must not remain an orphan under the terminal task", subtask.ID)
		assert.NotEmpty(t, subtask.Result)
	}
}

func TestTaskWorker_Run_ExecutesPlannedSubtasksBeyondTheWorkerCap(t *testing.T) {
	const plannedCount = providers.TasksNumberLimit + 4

	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	for i := 1; i <= plannedCount; i++ {
		q.subtasks = append(q.subtasks, database.Subtask{
			ID:     int64(i),
			TaskID: 5,
			Status: database.SubtaskStatusCreated,
		})
	}

	controller := &taskPlanController{q: q}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	success := tools.Bool(true)
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: controller,
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB:        q,
			FlowID:    9,
			Publisher: &cascadeFakePublisher{},
			MsgLog:    &writeUpFakeMsgLog{},
			Provider:  writeUpFakeProvider{result: &tools.TaskResult{Success: &success, Result: "task report"}},
		}, TaskID: 5},
		updater: updater,
	}

	require.NoError(t, runLifecycleTask(t, worker))

	require.Len(t, controller.workers, plannedCount,
		"the run stopped at the old cumulative-worker cap instead of draining the plan")
	for _, claimed := range controller.workers {
		select {
		case <-claimed.(*lifecycleSubtask).started:
		default:
			t.Fatalf("subtask %d was claimed but never ran", claimed.GetSubtaskID())
		}
	}

	assert.Equal(t, "task report", q.result)
	require.NotEmpty(t, q.taskStatus)
	assert.Equal(t, database.TaskStatusFinished, q.taskStatus[len(q.taskStatus)-1].Status)
	for _, subtask := range q.subtasks {
		assert.Equal(t, database.SubtaskStatusFinished, subtask.Status)
		assert.NotEmpty(t, subtask.Result, "a terminal subtask must keep a readable result")
	}
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFinished}, updater.status)
}

// A task reloaded after a restart carries its completed workers in memory but
// not the created rows a new plan added. Closing the task must reconcile the
// stored rows too, or those rows stay created under a terminal task forever.
func TestTaskWorker_closeTaskWithResult_ClosesCreatedRowsWithNoWorker(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}

	workers := make([]SubtaskWorker, 0, 8)
	for i := 1; i <= 8; i++ {
		q.subtasks = append(q.subtasks, database.Subtask{
			ID: int64(i), TaskID: 5, Status: database.SubtaskStatusFinished,
			Result: fmt.Sprintf("finished evidence %d", i),
		})
		workers = append(workers, &lifecycleSubtask{
			id: int64(i), terminal: true, result: fmt.Sprintf("finished evidence %d", i),
		})
	}
	q.subtasks = append(q.subtasks,
		database.Subtask{
			ID: 9, TaskID: 5, Status: database.SubtaskStatusCreated,
			Result: "conclusion written before the worker was lost",
		},
		database.Subtask{ID: 10, TaskID: 5, Status: database.SubtaskStatusCreated},
	)

	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &staticSubtaskController{workers: workers},
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{},
		}, TaskID: 5},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
	}

	require.NoError(t, worker.closeTaskWithResult(context.Background(), database.TaskStatusFinished, "task conclusion"))

	require.Len(t, q.finished, 1)
	assert.Equal(t, "task conclusion", q.finished[0].Result)
	for i := 0; i < 8; i++ {
		assert.Equal(t, database.SubtaskStatusFinished, q.subtasks[i].Status)
		assert.Equal(t, fmt.Sprintf("finished evidence %d", i+1), q.subtasks[i].Result)
	}
	assert.Equal(t, database.SubtaskStatusFinished, q.subtasks[8].Status)
	assert.Equal(t, "conclusion written before the worker was lost", q.subtasks[8].Result,
		"an existing result must not be replaced by the fallback")
	assert.Equal(t, database.SubtaskStatusFinished, q.subtasks[9].Status)
	assert.Contains(t, q.subtasks[9].Result, "task 5 finished before this subtask completed",
		"a created row with no worker and no result must be closed with a readable fallback")

	statusWrites := len(q.subtaskStatus)
	require.NoError(t, worker.finishOutstandingSubtasksWithReason(context.Background(), nil))
	assert.Len(t, q.subtaskStatus, statusWrites, "a second sweep must not rewrite terminal rows")
}

// The database fallback runs even when there are no in-memory workers at all.
func TestTaskWorker_finishOutstandingSubtasks_BackfillsAStoredCreatedRow(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.subtasks = []database.Subtask{{ID: 11, TaskID: 5, Status: database.SubtaskStatusCreated}}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &staticSubtaskController{},
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB: q, Publisher: &cascadeFakePublisher{},
		}, TaskID: 5},
	}

	require.NoError(t, worker.finishOutstandingSubtasks(context.Background()))

	require.Len(t, q.subtasks, 1)
	assert.Equal(t, database.SubtaskStatusFinished, q.subtasks[0].Status)
	assert.NotEmpty(t, q.subtasks[0].Result, "a non-terminal subtask must never be left with an empty result")
}

// A task closed as failed must close its unrun steps as failed too. Marking
// them finished hides the failure and reports work that never ran as done.
func TestTaskWorker_closeTaskWithResult_ClosesOutstandingSubtasksAsFailed(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	q.subtasks = []database.Subtask{
		{ID: 2, TaskID: 5, Status: database.SubtaskStatusCreated},
		{ID: 3, TaskID: 5, Status: database.SubtaskStatusRunning},
	}
	open := &lifecycleSubtask{id: 4}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: [][]SubtaskWorker{{open}}},
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{},
		}, TaskID: 5},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
	}

	require.NoError(t, worker.closeTaskWithResult(context.Background(), database.TaskStatusFailed, "a subtask stopped on an error"))

	for _, subtask := range q.subtasks {
		assert.Equal(t, database.SubtaskStatusFailed, subtask.Status,
			"subtask %d must fail with its task", subtask.ID)
		assert.NotEmpty(t, subtask.Result)
	}
	assert.Equal(t, database.SubtaskStatusFailed, open.status,
		"an in-memory sibling must not be marked finished under a failed task")
	assert.True(t, open.IsCompleted())
}

// Historical terminal rows can predate the non-empty-result invariant. The
// task close sweep must backfill them without changing their terminal status.
func TestTaskWorker_finishOutstandingSubtasks_BackfillsTerminalEmptyResult(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.subtasks = []database.Subtask{{ID: 12, TaskID: 5, Status: database.SubtaskStatusFailed}}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &staticSubtaskController{},
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB: q, Publisher: &cascadeFakePublisher{},
		}, TaskID: 5},
	}

	require.NoError(t, worker.finishOutstandingSubtasks(context.Background()))

	require.Len(t, q.subtasks, 1)
	assert.Equal(t, database.SubtaskStatusFailed, q.subtasks[0].Status,
		"the backfill must preserve the existing terminal status")
	assert.NotEmpty(t, q.subtasks[0].Result)
}

// An autonomous task closed by its own deadline or refinement error must not
// leave open subtasks behind: no operator will answer them and the flow is
// already failed.
func TestTaskWorker_failAutonomousTask_ClosesOpenSubtasksAsFailed(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis, EffectiveMode: string(mode.Autonomous)}
	q.subtasks = []database.Subtask{{ID: 12, TaskID: 5, Status: database.SubtaskStatusCreated}}
	open := &lifecycleSubtask{id: 13}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: [][]SubtaskWorker{{open}}},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}, EffectiveMode: string(mode.Autonomous)},
			TaskID:      5,
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
	}

	err := worker.failAutonomousTask(context.Background(), errors.New("deadline exceeded"), "task stopped")

	require.ErrorContains(t, err, "deadline exceeded")
	require.NotEmpty(t, q.taskStatus)
	assert.Equal(t, database.TaskStatusFailed, q.taskStatus[len(q.taskStatus)-1].Status)
	require.Len(t, q.subtasks, 1)
	assert.Equal(t, database.SubtaskStatusFailed, q.subtasks[0].Status)
	assert.NotEmpty(t, q.subtasks[0].Result)
	assert.Equal(t, database.SubtaskStatusFailed, open.status)
}

// A failure is not softened by a terminal sibling: the batch still fails, so a
// task cannot close as a success while one of its steps broke.
func TestTaskWorker_Run_PrefersAFailureOverATerminalSibling(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	terminal := &lifecycleSubtask{id: 1, result: "diagnosis: slow query located"}
	broken := &lifecycleSubtask{id: 3, runErr: errors.New("model endpoint refused the chain"), delay: 50 * time.Millisecond}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		stc:     &taskBatchController{batches: [][]SubtaskWorker{{terminal, broken}}},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}}, TaskID: 5},
		updater: updater,
	}

	err := runLifecycleTask(t, worker)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "model endpoint refused the chain")
	require.Len(t, q.failed, 1, "a failed batch must close the task as failed")
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFailed}, updater.status)
}

func TestTaskWorker_Run_KeepsAnAutoFlowWaitingForTheNextTurn(t *testing.T) {
	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.FlowTypeAuto}
	terminal := &lifecycleSubtask{id: 1, result: "diagnosis: root cause found"}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: [][]SubtaskWorker{{terminal}}},
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{},
			Provider: writeUpFakeProvider{result: &tools.TaskResult{Result: ""}},
		}, TaskID: 5},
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
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: [][]SubtaskWorker{{terminal}}},
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{},
			EffectiveMode: string(mode.Autonomous),
			Provider:      writeUpFakeProvider{result: &tools.TaskResult{Result: ""}},
		}, TaskID: 5},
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

func TestTaskWorker_closeTaskWithResult_RecordsReasonsBeforeClosingSiblings(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		status       database.TaskStatus
		result       string
		wantFragment string
	}{
		{
			name:         "a task concluded by an exit tool",
			status:       database.TaskStatusFinished,
			result:       "diagnosis: root cause found",
			wantFragment: "task 5 finished before this subtask completed",
		},
		{
			name:         "a task failed by a broken batch",
			status:       database.TaskStatusFailed,
			result:       "a subtask stopped on an error",
			wantFragment: "task 5 failed before this subtask completed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &taskLifecycleQuerier{}
			q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
			sibling := &lifecycleSubtask{id: 2}
			worker := &taskWorker{
				mx:  &sync.RWMutex{},
				stc: &taskBatchController{batches: [][]SubtaskWorker{{sibling}}},
				taskCtx: &TaskContext{
					FlowContext: FlowContext{DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}},
					TaskID:      5,
				},
				updater: &settleFakeUpdater{mx: &sync.Mutex{}},
			}

			require.NoError(t, worker.closeTaskWithResult(context.Background(), tc.status, tc.result))

			assert.True(t, sibling.IsCompleted())
			assert.Contains(t, sibling.result, tc.wantFragment)
		})
	}
}

func TestTaskWorker_Report_RecordsAReasonBeforeClosingOutstandingSubtasks(t *testing.T) {
	t.Parallel()

	success := tools.Bool(true)
	q := &writeUpFakeQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	sibling := &lifecycleSubtask{id: 2}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: [][]SubtaskWorker{{sibling}}},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB:        q,
				FlowID:    9,
				Publisher: &cascadeFakePublisher{},
				MsgLog:    &writeUpFakeMsgLog{},
				Provider:  writeUpFakeProvider{result: &tools.TaskResult{Success: &success, Result: "final report"}},
			},
			TaskID: 5,
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
	}

	require.NoError(t, worker.Report(context.Background()))

	assert.True(t, q.wrote)
	assert.Equal(t, "final report", q.result)
	assert.True(t, sibling.IsCompleted())
	assert.Contains(t, sibling.result, "task 5 was reported and closed")
}

func TestTaskWorker_Finish_RecordsAReasonBeforeClosingSubtasks(t *testing.T) {
	t.Parallel()

	q := &writeUpFakeQuerier{}
	q.result = "task diagnosis already stored"
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	open := &lifecycleSubtask{id: 2}
	existing := &lifecycleSubtask{id: 3, result: "subtask evidence already stored"}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: [][]SubtaskWorker{{open, existing}}},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}},
			TaskID:      5,
		},
		updater: updater,
	}

	require.NoError(t, worker.Finish(context.Background()))

	assert.True(t, q.wrote)
	assert.Equal(t, "task diagnosis already stored", q.result,
		"Finish must preserve the task result already committed")
	assert.Equal(t, []database.FlowStatus{database.FlowStatusFinished}, updater.status)
	assert.True(t, open.IsCompleted())
	assert.Contains(t, open.result, "flow 9 finished before this subtask completed")
	assert.True(t, existing.IsCompleted())
	assert.Equal(t, "subtask evidence already stored", existing.result,
		"closing the flow must preserve a result the subtask already produced")
}

// Run must leave the task waiting/retryable when the reporter comes back empty,
// and must not route that reporter error through taskStatusAfterBatchError,
// which would close the task as failed.
func TestTaskWorker_Run_ParksAnEmptyWriteUpAsRetryableNotFailed(t *testing.T) {
	t.Parallel()

	q := &writeUpFakeQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	subtask := &lifecycleSubtask{id: 1, open: true}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: [][]SubtaskWorker{{subtask}}},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}, MsgLog: &writeUpFakeMsgLog{},
				Provider: writeUpFakeProvider{result: &tools.TaskResult{Result: ""}},
			},
			TaskID: 5,
		},
		updater: updater,
	}

	err := worker.Run(context.Background())

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyWriteUp)
	assert.True(t, worker.IsWaiting(), "the task must remain resumable")
	assert.False(t, worker.IsCompleted(), "a missing write-up must not close the task")
	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, database.TaskStatusWaiting, q.taskStatus[0].Status)
	assert.Equal(t, TaskWaitingRetryableStop, q.taskStatus[0].WaitingReason)
	assert.Equal(t, []database.FlowStatus{database.FlowStatusWaiting}, updater.status)
	assert.NotContains(t, q.taskStatus, database.UpdateTaskStatusParams{Status: database.TaskStatusFailed, ID: 5})
}

// execTask sits between the flow worker and Run. When Run parks a task after
// an empty write-up and still returns the reporter error, execTask must pass
// that error through without closing the task or the flow as failed.
func TestFlowWorker_execTask_LeavesAParkedTaskWaiting(t *testing.T) {
	obs.InitObserver(context.Background(), nil, nil, nil)

	q := &writeUpFakeQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	subtask := &lifecycleSubtask{id: 1, open: true}
	updater := &settleFakeUpdater{mx: &sync.Mutex{}}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: [][]SubtaskWorker{{subtask}}},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}, MsgLog: &writeUpFakeMsgLog{},
				Provider: writeUpFakeProvider{result: &tools.TaskResult{Result: ""}},
			},
			TaskID: 5,
		},
		updater: updater,
	}

	fw := &flowWorker{ctx: context.Background()}
	err := fw.execTask(context.Background(), "test task", "run the task", worker)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyWriteUp)
	assert.True(t, worker.IsWaiting(), "execTask must leave the parked task resumable")
	assert.False(t, worker.IsCompleted(), "execTask must not close a task whose write-up is missing")
	require.Len(t, q.taskStatus, 1, "execTask must not add another status write")
	assert.Equal(t, database.TaskStatusWaiting, q.taskStatus[0].Status)
	assert.Equal(t, TaskWaitingRetryableStop, q.taskStatus[0].WaitingReason)
	assert.Equal(t, []database.FlowStatus{database.FlowStatusWaiting}, updater.status)
}

// Report must not relabel a reporter failure as user_input after
// parkWithoutWriteUp already parked the task as retryable_stop.
func TestTaskWorker_Report_KeepsTheRetryableWaitingReason(t *testing.T) {
	t.Parallel()

	q := &writeUpFakeQuerier{}
	worker := &taskWorker{
		mx: &sync.RWMutex{},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, Publisher: &cascadeFakePublisher{}, MsgLog: &writeUpFakeMsgLog{},
				Provider: writeUpFakeProvider{result: &tools.TaskResult{Result: ""}},
			},
			TaskID: 5,
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
		stc:     waitingQuestions{},
	}

	err := worker.Report(context.Background())

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyWriteUp)
	require.NotEmpty(t, q.taskStatus)
	assert.Equal(t, database.TaskStatusWaiting, q.taskStatus[len(q.taskStatus)-1].Status)
	assert.Equal(t, TaskWaitingRetryableStop, q.taskStatus[len(q.taskStatus)-1].WaitingReason,
		"a reporter failure must not be relabelled as a user question")
	assert.True(t, worker.IsWaiting())
	assert.False(t, worker.IsCompleted())
}

// Finish is a terminal path. Without a write-up it must leave the task open
// with an audit note rather than finishing a row a reader cannot use.
func TestTaskWorker_Finish_ParksWhenThereIsNoWriteUp(t *testing.T) {
	t.Parallel()

	q := &writeUpFakeQuerier{}
	worker := &taskWorker{
		mx:      &sync.RWMutex{},
		stc:     waitingQuestions{},
		taskCtx: &TaskContext{FlowContext: FlowContext{DB: q, Publisher: &cascadeFakePublisher{}}, TaskID: 5},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
	}

	err := worker.Finish(context.Background())

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrWriteUpMissing)
	require.True(t, q.wrote)
	assert.True(t, strings.HasPrefix(q.result, writeUpMissingPrefix))
	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, database.TaskStatusWaiting, q.taskStatus[0].Status)
	assert.Equal(t, TaskWaitingRetryableStop, q.taskStatus[0].WaitingReason)
	assert.True(t, worker.IsWaiting())
	assert.False(t, worker.IsCompleted())
}

// Direct database close paths (flow finalization and watchdog reconciliation)
// must write a result before the status, and must never finish a task whose
// only result is the missing-write-up audit note.
func TestCloseStoredTask_BackfillsBeforeClosing(t *testing.T) {
	t.Parallel()

	t.Run("a running task without a write-up is closed as failed", func(t *testing.T) {
		t.Parallel()

		q := &taskLifecycleQuerier{settleFakeQuerier: settleFakeQuerier{taskState: database.TaskStatusRunning}}
		closed, err := closeStoredTask(
			context.Background(), q, database.Task{ID: 5, Status: database.TaskStatusRunning},
			database.TaskStatusFinished, "",
		)

		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(q.result, writeUpMissingPrefix))
		assert.Contains(t, q.result, "failed without a usable write-up",
			"the audit note must describe the status the task is actually left in")
		require.Len(t, q.taskStatus, 1)
		assert.Equal(t, database.TaskStatusFailed, q.taskStatus[0].Status)
		assert.Equal(t, database.TaskStatusFailed, closed.Status)
	})

	t.Run("a created task without a write-up is closed as failed", func(t *testing.T) {
		t.Parallel()

		q := &taskLifecycleQuerier{settleFakeQuerier: settleFakeQuerier{taskState: database.TaskStatusCreated}}
		closed, err := closeStoredTask(
			context.Background(), q, database.Task{ID: 5, Status: database.TaskStatusCreated},
			database.TaskStatusFinished, "",
		)

		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(q.result, writeUpMissingPrefix))
		assert.Contains(t, q.result, "failed without a usable write-up",
			"a created task must not be finished with only the audit note")
		require.Len(t, q.taskStatus, 1)
		assert.Equal(t, database.TaskStatusFailed, q.taskStatus[0].Status)
		assert.Equal(t, database.TaskStatusFailed, closed.Status)
	})

	t.Run("a terminal failed task keeps its status and gets a matching audit note", func(t *testing.T) {
		t.Parallel()

		q := &taskLifecycleQuerier{settleFakeQuerier: settleFakeQuerier{taskState: database.TaskStatusFailed}}
		closed, err := closeStoredTask(
			context.Background(), q, database.Task{ID: 5, Status: database.TaskStatusFailed},
			database.TaskStatusFinished, "",
		)

		require.NoError(t, err)
		assert.Contains(t, q.result, "failed without a usable write-up",
			"the audit note must match the status the historical row already has")
		assert.Empty(t, q.taskStatus, "an already terminal task must not have its status rewritten")
		assert.Equal(t, database.TaskStatusFailed, closed.Status)
	})

	t.Run("an existing result is preserved", func(t *testing.T) {
		t.Parallel()

		q := &taskLifecycleQuerier{settleFakeQuerier: settleFakeQuerier{
			taskState: database.TaskStatusRunning,
			result:    "existing diagnosis",
		}}
		closed, err := closeStoredTask(
			context.Background(), q, database.Task{ID: 5, Status: database.TaskStatusRunning},
			database.TaskStatusFinished, "fallback that must not replace the diagnosis",
		)

		require.NoError(t, err)
		assert.Equal(t, "existing diagnosis", q.result)
		require.Len(t, q.taskStatus, 1)
		assert.Equal(t, database.TaskStatusFinished, q.taskStatus[0].Status)
		assert.Equal(t, database.TaskStatusFinished, closed.Status)
	})
}

// A plan that never drains is a retryable stop in HITL: the task must be
// waiting so the operator's next input resumes it. Returning the error while
// leaving the row running makes the next input create a second task.
func TestTaskWorker_Run_ParksATaskWhosePlanNeverDrains(t *testing.T) {
	const rounds = providers.TasksNumberLimit * 4

	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	q.subtasks = []database.Subtask{{ID: 999, TaskID: 5, Status: database.SubtaskStatusCreated}}

	batches := make([][]SubtaskWorker, 0, rounds)
	for i := 0; i < rounds; i++ {
		batches = append(batches, []SubtaskWorker{&lifecycleSubtask{id: int64(i + 1), open: true}})
	}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: batches},
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{},
		}, TaskID: 5},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
	}

	err := runLifecycleTask(t, worker)

	require.ErrorContains(t, err, "still has planned subtasks")
	require.NotEmpty(t, q.taskStatus)
	last := q.taskStatus[len(q.taskStatus)-1]
	assert.Equal(t, database.TaskStatusWaiting, last.Status)
	assert.Equal(t, TaskWaitingRetryableStop, last.WaitingReason,
		"the next operator input must resume this task rather than create another")
}

// The same non-draining plan under an autonomous flow must terminate instead
// of waiting for an operator who does not exist.
func TestTaskWorker_Run_FailsAnAutonomousTaskWhosePlanNeverDrains(t *testing.T) {
	const rounds = providers.TasksNumberLimit * 4

	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis, EffectiveMode: string(mode.Autonomous)}
	q.subtasks = []database.Subtask{{ID: 999, TaskID: 5, Status: database.SubtaskStatusCreated}}

	batches := make([][]SubtaskWorker, 0, rounds)
	for i := 0; i < rounds; i++ {
		batches = append(batches, []SubtaskWorker{&lifecycleSubtask{id: int64(i + 1), open: true}})
	}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: batches},
		taskCtx: &TaskContext{
			FlowContext: FlowContext{
				DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{},
				EffectiveMode: string(mode.Autonomous),
			},
			TaskID: 5,
		},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
	}

	err := runLifecycleTask(t, worker)

	require.ErrorContains(t, err, "still has planned subtasks")
	require.NotEmpty(t, q.taskStatus)
	assert.Equal(t, database.TaskStatusFailed, q.taskStatus[len(q.taskStatus)-1].Status,
		"an autonomous plan that cannot drain must fail, not wait")
	require.Len(t, q.subtasks, 1)
	assert.Equal(t, database.SubtaskStatusFailed, q.subtasks[0].Status,
		"the queued subtask must not stay created under the failed task")
	assert.NotEmpty(t, q.subtasks[0].Result)
}

// A plan whose last batch lands exactly on the round cap is complete, not a
// runaway: the final plan read must see the drained table and let the task
// publish its result instead of parking or failing it.
func TestTaskWorker_Run_CompletesAPlanThatEndsOnTheLastRound(t *testing.T) {
	const rounds = providers.TasksNumberLimit * 4

	q := &taskLifecycleQuerier{}
	q.flow = database.Flow{ID: 9, FlowType: tools.PlanModeDiagnosis}
	success := tools.Bool(true)

	batches := make([][]SubtaskWorker, 0, rounds)
	for i := 0; i < rounds; i++ {
		batches = append(batches, []SubtaskWorker{&lifecycleSubtask{id: int64(i + 1), open: true}})
	}
	worker := &taskWorker{
		mx:  &sync.RWMutex{},
		stc: &taskBatchController{batches: batches},
		taskCtx: &TaskContext{FlowContext: FlowContext{
			DB: q, FlowID: 9, Publisher: &cascadeFakePublisher{}, MsgLog: &writeUpFakeMsgLog{},
			Provider: writeUpFakeProvider{result: &tools.TaskResult{Success: &success, Result: "task report"}},
		}, TaskID: 5},
		updater: &settleFakeUpdater{mx: &sync.Mutex{}},
	}

	require.NoError(t, runLifecycleTask(t, worker))

	assert.Equal(t, "task report", q.result, "the task must publish its write-up, not be parked as a runaway plan")
	require.NotEmpty(t, q.taskStatus)
	assert.Equal(t, database.TaskStatusFinished, q.taskStatus[len(q.taskStatus)-1].Status)
}
