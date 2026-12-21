package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"

	"opsagi/pkg/database"
	"opsagi/pkg/providers"
	"opsagi/pkg/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubtaskStatusAfterChainError_CallsACancellationAPauseAndEverythingElseAFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want database.SubtaskStatus
	}{
		{"a cancelled run is a pause", context.Canceled, database.SubtaskStatusWaiting},
		{"a timed-out run is a pause", context.DeadlineExceeded, database.SubtaskStatusWaiting},
		{"a wrapped cancellation is a pause", fmt.Errorf("perform: %w", context.Canceled), database.SubtaskStatusWaiting},
		{"a model error is a failure", errors.New("API returned unexpected status code: 401"), database.SubtaskStatusFailed},
		{"a consistency error is a failure", errors.New("chain is inconsistent"), database.SubtaskStatusFailed},
		// The consistency repair runs against the same chain, so a cancellation
		// joined with it stays resumable.
		{"a cancellation joined with a consistency error is a pause", errors.Join(context.Canceled, errors.New("chain is inconsistent")), database.SubtaskStatusWaiting},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := subtaskStatusAfterChainError(tc.err); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

type terminalSubtaskProvider struct {
	providers.FlowProvider
	result       providers.PerformResult
	err          error
	beforeReturn func()
}

func (p terminalSubtaskProvider) EnsureChainConsistency(context.Context, int64) error { return nil }

func (p terminalSubtaskProvider) PerformAgentChain(context.Context, int64, int64, int64) (providers.PerformResult, error) {
	if p.beforeReturn != nil {
		p.beforeReturn()
	}

	return p.result, p.err
}

type terminalSubtaskQuerier struct {
	database.Querier

	status    database.SubtaskStatus
	result    string
	writes    []subtaskWriteEvent
	getErr    error
	resultErr error
	statusErr error
}

func (q *terminalSubtaskQuerier) UpdateSubtaskStatus(
	ctx context.Context, arg database.UpdateSubtaskStatusParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	q.writes = append(q.writes, subtaskWriteEvent{kind: "status", id: arg.ID})
	if q.statusErr != nil {
		return database.Subtask{}, q.statusErr
	}
	q.status = arg.Status

	return database.Subtask{ID: arg.ID, Status: arg.Status, Result: q.result}, nil
}

func (q *terminalSubtaskQuerier) UpdateSubtaskResult(
	ctx context.Context, arg database.UpdateSubtaskResultParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	q.writes = append(q.writes, subtaskWriteEvent{kind: "result", id: arg.ID})
	if q.resultErr != nil {
		return database.Subtask{}, q.resultErr
	}
	q.result = arg.Result

	return database.Subtask{ID: arg.ID, Status: q.status, Result: arg.Result}, nil
}

func (q *terminalSubtaskQuerier) GetSubtask(ctx context.Context, _ int64) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	if q.getErr != nil {
		return database.Subtask{}, q.getErr
	}

	return database.Subtask{ID: 1, Status: q.status, Result: q.result}, nil
}

type terminalSubtaskUpdater struct {
	statuses []database.TaskStatus
}

type rolePrepareProvider struct {
	providers.FlowProvider
	prepared int64
}

func (p *rolePrepareProvider) PrepareAgentChain(ctx context.Context, taskID, subtaskID int64) (int64, error) {
	p.prepared = subtaskID

	return 77, nil
}

func TestNewSubtaskWorker_CarriesTheAssignedRoleIntoItsContext(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		role string
		want string
	}{
		{"an analyst role is kept", tools.LogAnalystToolName, tools.LogAnalystToolName},
		{"commander is kept", tools.CommanderRoleName, tools.CommanderRoleName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			provider := &rolePrepareProvider{}
			worker, err := NewSubtaskWorker(
				context.Background(),
				&TaskContext{TaskID: 5, FlowContext: FlowContext{Provider: provider}},
				database.Subtask{ID: 9, Title: "Inspect logs", Description: "Find the first error", AssignedRole: tc.role},
				&terminalSubtaskUpdater{},
			)

			require.NoError(t, err)
			assert.Equal(t, tc.want, worker.(*subtaskWorker).subtaskCtx.AssignedRole)
			assert.Equal(t, int64(9), provider.prepared)
		})
	}
}

func TestNewSubtaskWorker_RejectsMissingAndUnknownAssignedRole(t *testing.T) {
	t.Parallel()

	for _, role := range []string{"", "   ", "wizard"} {
		t.Run("role="+role, func(t *testing.T) {
			t.Parallel()

			provider := &rolePrepareProvider{}
			worker, err := NewSubtaskWorker(
				context.Background(),
				&TaskContext{TaskID: 5, FlowContext: FlowContext{Provider: provider}},
				database.Subtask{ID: 9, Title: "Inspect logs", Description: "Find the first error", AssignedRole: role},
				&terminalSubtaskUpdater{},
			)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "assigned_role")
			assert.Nil(t, worker)
			assert.Zero(t, provider.prepared, "an invalid role must be rejected before preparing an agent chain")
		})
	}
}

type roleChainQuerier struct {
	database.Querier
	gotType database.MsgchainType
}

func (q *roleChainQuerier) GetSubtaskTypeMsgChains(
	ctx context.Context,
	arg database.GetSubtaskTypeMsgChainsParams,
) ([]database.Msgchain, error) {
	q.gotType = arg.Type

	return []database.Msgchain{{ID: 88}}, nil
}

func TestLoadSubtaskWorker_LoadsTheChainForTheAssignedRole(t *testing.T) {
	t.Parallel()

	q := &roleChainQuerier{}
	worker, err := LoadSubtaskWorker(
		context.Background(),
		database.Subtask{
			ID:           9,
			Status:       database.SubtaskStatusFinished,
			Title:        "Read the metric inflection",
			Description:  "Find the first sustained latency jump",
			AssignedRole: tools.MetricsAnalystToolName,
		},
		&TaskContext{TaskID: 5, FlowContext: FlowContext{DB: q}},
		&terminalSubtaskUpdater{},
	)

	require.NoError(t, err)
	assert.Equal(t, database.MsgchainTypeMetricsAnalyst, q.gotType)
	assert.Equal(t, int64(88), worker.GetMsgChainID())
	assert.Equal(t, tools.MetricsAnalystToolName, worker.(*subtaskWorker).subtaskCtx.AssignedRole)
}

func TestLoadSubtaskWorker_RejectsMissingAndUnknownAssignedRole(t *testing.T) {
	t.Parallel()

	for _, role := range []string{"", "   ", "wizard"} {
		t.Run("role="+role, func(t *testing.T) {
			t.Parallel()

			q := &roleChainQuerier{}
			worker, err := LoadSubtaskWorker(
				context.Background(),
				database.Subtask{
					ID:           9,
					Status:       database.SubtaskStatusFinished,
					Title:        "Inspect logs",
					Description:  "Find the first error",
					AssignedRole: role,
				},
				&TaskContext{TaskID: 5, FlowContext: FlowContext{DB: q}},
				&terminalSubtaskUpdater{},
			)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "assigned_role")
			assert.Nil(t, worker)
			assert.Empty(t, q.gotType, "an invalid persisted role must not load a chain")
		})
	}
}

func (u *terminalSubtaskUpdater) SetStatus(ctx context.Context, status database.TaskStatus) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	u.statuses = append(u.statuses, status)

	return nil
}

func TestSubtaskWorker_Run_TurnsAnExitToolResultIntoATerminalSignal(t *testing.T) {
	q := &terminalSubtaskQuerier{status: database.SubtaskStatusRunning, result: "diagnosis: root cause found"}
	updater := &terminalSubtaskUpdater{}
	worker := &subtaskWorker{
		mx: &sync.RWMutex{},
		subtaskCtx: &SubtaskContext{
			MsgChainID:   3,
			SubtaskID:    1,
			AssignedRole: tools.CommanderRoleName,
			TaskContext: TaskContext{
				TaskID: 5,
				FlowContext: FlowContext{
					Provider: terminalSubtaskProvider{result: providers.PerformResultDone},
					DB:       q,
				},
			},
		},
		updater: updater,
	}

	require.NoError(t, worker.Run(context.Background()))

	result, ok := worker.terminalResult()
	require.True(t, ok, "an exit tool conclusion must be visible to the task")
	assert.Equal(t, "diagnosis: root cause found", result)
	assert.Equal(t, database.SubtaskStatusFinished, q.status)
	assert.True(t, worker.IsCompleted())
}

func TestSubtaskWorker_TerminalResult_OnlyCommanderConcludesTheTask(t *testing.T) {
	t.Parallel()

	for _, role := range []string{
		tools.TriageToolName, tools.LogAnalystToolName,
		tools.MetricsAnalystToolName, tools.ChangeAnalystToolName,
	} {
		worker := &subtaskWorker{
			mx:             &sync.RWMutex{},
			subtaskCtx:     &SubtaskContext{AssignedRole: role},
			terminalDone:   true,
			terminalReport: "finding: evidence collected",
		}

		result, ok := worker.terminalResult()
		assert.False(t, ok, "%s must not conclude its task", role)
		assert.Empty(t, result)
	}

	commander := &subtaskWorker{
		mx:             &sync.RWMutex{},
		subtaskCtx:     &SubtaskContext{AssignedRole: tools.CommanderRoleName},
		terminalDone:   true,
		terminalReport: "diagnosis: root cause found",
	}

	result, ok := commander.terminalResult()
	require.True(t, ok)
	assert.Equal(t, "diagnosis: root cause found", result)
}

func TestSubtaskWorker_Run_WritesAFallbackResultWhenTheExitToolLeftNone(t *testing.T) {
	q := &terminalSubtaskQuerier{status: database.SubtaskStatusRunning}
	worker := &subtaskWorker{
		mx: &sync.RWMutex{},
		subtaskCtx: &SubtaskContext{
			MsgChainID:   3,
			SubtaskID:    1,
			AssignedRole: tools.CommanderRoleName,
			TaskContext: TaskContext{
				TaskID: 5,
				FlowContext: FlowContext{
					Provider: terminalSubtaskProvider{result: providers.PerformResultDone},
					DB:       q,
				},
			},
		},
		updater: &terminalSubtaskUpdater{},
	}

	require.NoError(t, worker.Run(context.Background()))

	result, ok := worker.terminalResult()
	require.True(t, ok)
	assert.NotEmpty(t, result, "the task must never inherit an empty result from an exit tool")
	assert.NotEmpty(t, q.result)
}

func TestSubtaskWorker_Run_KeepsTheCommittedExitWhenTheChainFailsAfterward(t *testing.T) {
	q := &terminalSubtaskQuerier{status: database.SubtaskStatusRunning}
	provider := terminalSubtaskProvider{
		result: providers.PerformResultError,
		err:    errors.New("failed to persist the final chain update"),
		beforeReturn: func() {
			q.status = database.SubtaskStatusFinished
			q.result = "diagnosis: accepted"
		},
	}
	worker := &subtaskWorker{
		mx: &sync.RWMutex{},
		subtaskCtx: &SubtaskContext{
			MsgChainID:   3,
			SubtaskID:    1,
			AssignedRole: tools.CommanderRoleName,
			TaskContext: TaskContext{
				TaskID: 5,
				FlowContext: FlowContext{
					Provider: provider,
					DB:       q,
				},
			},
		},
		updater: &terminalSubtaskUpdater{},
	}

	require.NoError(t, worker.Run(context.Background()))

	result, ok := worker.terminalResult()
	require.True(t, ok, "the committed exit must remain terminal despite the later chain error")
	assert.Equal(t, "diagnosis: accepted", result)
	assert.Equal(t, database.SubtaskStatusFinished, q.status,
		"a later chain error must not overwrite the exit tool's finished status")
	assert.True(t, worker.IsCompleted())
}

func newTerminalTestWorker(
	q *terminalSubtaskQuerier,
	performResult providers.PerformResult,
	err error,
) *subtaskWorker {
	return &subtaskWorker{
		mx: &sync.RWMutex{},
		subtaskCtx: &SubtaskContext{
			MsgChainID:   3,
			SubtaskID:    1,
			AssignedRole: tools.CommanderRoleName,
			TaskContext: TaskContext{
				TaskID: 5,
				FlowContext: FlowContext{
					Provider: terminalSubtaskProvider{result: performResult, err: err},
					DB:       q,
				},
			},
		},
		updater: &terminalSubtaskUpdater{},
	}
}

func TestSubtaskWorker_SetStatus_WritesAResultBeforeATerminalStatus(t *testing.T) {
	t.Parallel()

	for _, status := range []database.SubtaskStatus{
		database.SubtaskStatusFinished,
		database.SubtaskStatusFailed,
	} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()

			q := &terminalSubtaskQuerier{status: database.SubtaskStatusRunning}
			worker := newTerminalTestWorker(q, providers.PerformResultError, nil)

			require.NoError(t, worker.SetStatus(context.Background(), status))

			assert.Equal(t, status, q.status)
			assert.NotEmpty(t, q.result)
			assert.Equal(t, []subtaskWriteEvent{
				{kind: "result", id: 1},
				{kind: "status", id: 1},
			}, q.writes, "the result must be persisted before the terminal status")
		})
	}
}

func TestSubtaskWorker_SetStatus_PreservesAnExistingResult(t *testing.T) {
	t.Parallel()

	q := &terminalSubtaskQuerier{
		status: database.SubtaskStatusRunning,
		result: "partial findings from the tool calls",
	}
	worker := newTerminalTestWorker(q, providers.PerformResultError, nil)

	require.NoError(t, worker.SetStatus(context.Background(), database.SubtaskStatusFailed))

	assert.Equal(t, "partial findings from the tool calls", q.result)
	assert.Equal(t, []subtaskWriteEvent{{kind: "status", id: 1}}, q.writes,
		"an existing result must not be rewritten before the status changes")
}

func TestSubtaskWorker_SetStatus_TreatsAWhitespaceOnlyResultAsEmpty(t *testing.T) {
	t.Parallel()

	q := &terminalSubtaskQuerier{
		status: database.SubtaskStatusRunning,
		result: " \t\n ",
	}
	worker := newTerminalTestWorker(q, providers.PerformResultError, nil)

	require.NoError(t, worker.SetStatus(context.Background(), database.SubtaskStatusFinished))

	assert.NotEmpty(t, q.result)
	assert.NotEqual(t, " \t\n ", q.result)
	assert.Equal(t, []subtaskWriteEvent{
		{kind: "result", id: 1},
		{kind: "status", id: 1},
	}, q.writes, "whitespace is not a usable conclusion")
}

func TestSubtaskWorker_SetStatus_StopsWhenTheExistingResultCannotBeRead(t *testing.T) {
	t.Parallel()

	readErr := errors.New("subtask row unavailable")
	q := &terminalSubtaskQuerier{
		status: database.SubtaskStatusRunning,
		getErr: readErr,
	}
	worker := newTerminalTestWorker(q, providers.PerformResultError, nil)

	err := worker.SetStatus(context.Background(), database.SubtaskStatusFailed)

	require.ErrorIs(t, err, readErr)
	assert.Equal(t, database.SubtaskStatusRunning, q.status,
		"closing without being able to inspect the existing result risks overwriting it")
	assert.Empty(t, q.writes)
}

func TestSubtaskWorker_Finish_RecordsAReasonBeforeFinishing(t *testing.T) {
	t.Parallel()

	q := &terminalSubtaskQuerier{status: database.SubtaskStatusRunning}
	worker := newTerminalTestWorker(q, providers.PerformResultError, nil)

	require.NoError(t, worker.Finish(context.Background()))

	assert.Equal(t, database.SubtaskStatusFinished, q.status)
	assert.Contains(t, q.result, "closed without a result")
	assert.Equal(t, []subtaskWriteEvent{
		{kind: "result", id: 1},
		{kind: "status", id: 1},
	}, q.writes)
}

func TestSubtaskWorker_Run_RecordsWhyAPerformErrorFailed(t *testing.T) {
	t.Parallel()

	q := &terminalSubtaskQuerier{status: database.SubtaskStatusRunning}
	worker := newTerminalTestWorker(q, providers.PerformResultError, nil)

	require.NoError(t, worker.Run(context.Background()))

	assert.Equal(t, database.SubtaskStatusFailed, q.status)
	assert.Contains(t, q.result, "without producing a result")
	require.GreaterOrEqual(t, len(q.writes), 2)
	assert.Equal(t, []subtaskWriteEvent{
		{kind: "result", id: 1},
		{kind: "status", id: 1},
	}, q.writes[len(q.writes)-2:], "the failure reason must be recorded before the failed status")
}

func TestSubtaskWorker_Run_PreservesAnExistingResultWhenTheChainFails(t *testing.T) {
	t.Parallel()

	q := &terminalSubtaskQuerier{
		status: database.SubtaskStatusRunning,
		result: "partial evidence gathered before the model failed",
	}
	worker := newTerminalTestWorker(q, providers.PerformResultError, errors.New("model endpoint reset"))

	err := worker.Run(context.Background())

	require.ErrorContains(t, err, "model endpoint reset")
	assert.Equal(t, database.SubtaskStatusFailed, q.status)
	assert.Equal(t, "partial evidence gathered before the model failed", q.result)
	for _, event := range q.writes {
		assert.NotEqual(t, "result", event.kind, "a chain failure must not overwrite an existing result")
	}
}

func TestSubtaskWorker_Run_DoesNotFinishWhenTheFallbackResultCannotBeWritten(t *testing.T) {
	t.Parallel()

	writeErr := errors.New("subtask result write failed")
	q := &terminalSubtaskQuerier{
		status:    database.SubtaskStatusRunning,
		resultErr: writeErr,
	}
	worker := newTerminalTestWorker(q, providers.PerformResultDone, nil)

	err := worker.Run(context.Background())

	require.ErrorIs(t, err, writeErr)
	assert.Equal(t, database.SubtaskStatusRunning, q.status,
		"a subtask must not become terminal when its required fallback result cannot be stored")
	assert.False(t, worker.IsCompleted())
}

func TestCloseStoredSubtask_ReadsTheLatestResultInsteadOfTheSnapshot(t *testing.T) {
	t.Parallel()

	q := &terminalSubtaskQuerier{
		status: database.SubtaskStatusRunning,
		result: "conclusion written after the caller listed subtasks",
	}

	updated, err := closeStoredSubtask(
		context.Background(),
		q,
		database.Subtask{ID: 1, Status: database.SubtaskStatusRunning, Result: ""},
		database.SubtaskStatusFinished,
		"fallback that must not replace the conclusion",
	)

	require.NoError(t, err)
	assert.Equal(t, "conclusion written after the caller listed subtasks", updated.Result)
	assert.Equal(t, database.SubtaskStatusFinished, updated.Status)
	assert.Equal(t, []subtaskWriteEvent{{kind: "status", id: 1}}, q.writes,
		"only the status may change when the current row already has a result")
}

func TestCloseStoredSubtask_BackfillsALegacyTerminalResultWithoutRewritingStatus(t *testing.T) {
	t.Parallel()

	q := &terminalSubtaskQuerier{
		status: database.SubtaskStatusFinished,
		result: "",
	}

	updated, err := closeStoredSubtask(
		context.Background(),
		q,
		database.Subtask{ID: 1, Status: database.SubtaskStatusRunning, Result: ""},
		database.SubtaskStatusFinished,
		"",
	)

	require.NoError(t, err)
	assert.Equal(t, database.SubtaskStatusFinished, updated.Status)
	assert.NotEmpty(t, updated.Result)
	assert.Equal(t, []subtaskWriteEvent{{kind: "result", id: 1}}, q.writes,
		"a row that already reached a terminal state only needs the result backfill")
}

func TestCloseStoredSubtask_TreatsADeletedRowAsAlreadyClosed(t *testing.T) {
	t.Parallel()

	q := &terminalSubtaskQuerier{
		status: database.SubtaskStatusRunning,
		getErr: sql.ErrNoRows,
	}

	_, err := closeStoredSubtask(
		context.Background(),
		q,
		database.Subtask{ID: 1, Status: database.SubtaskStatusRunning},
		database.SubtaskStatusFinished,
		"",
	)

	require.NoError(t, err)
	assert.Empty(t, q.writes, "a deleted subtask needs neither a result nor a status write")
}
