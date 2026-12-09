package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"opsagi/pkg/database"
	"opsagi/pkg/providers"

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

	status database.SubtaskStatus
	result string
}

func (q *terminalSubtaskQuerier) UpdateSubtaskStatus(
	ctx context.Context, arg database.UpdateSubtaskStatusParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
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
	q.result = arg.Result

	return database.Subtask{ID: arg.ID, Status: q.status, Result: arg.Result}, nil
}

func (q *terminalSubtaskQuerier) GetSubtask(context.Context, int64) (database.Subtask, error) {
	return database.Subtask{ID: 1, Status: q.status, Result: q.result}, nil
}

type terminalSubtaskUpdater struct {
	statuses []database.TaskStatus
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
			MsgChainID: 3,
			SubtaskID:  1,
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

func TestSubtaskWorker_Run_WritesAFallbackResultWhenTheExitToolLeftNone(t *testing.T) {
	q := &terminalSubtaskQuerier{status: database.SubtaskStatusRunning}
	worker := &subtaskWorker{
		mx: &sync.RWMutex{},
		subtaskCtx: &SubtaskContext{
			MsgChainID: 3,
			SubtaskID:  1,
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
			MsgChainID: 3,
			SubtaskID:  1,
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
