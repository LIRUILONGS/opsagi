package providers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"opsagi/pkg/database"
	"opsagi/pkg/providers/pconfig"
	"opsagi/pkg/providers/provider"
	"opsagi/pkg/providers/tester/mock"
	"opsagi/pkg/templates"
	"opsagi/pkg/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vxcontrol/langchaingo/llms"
	"github.com/vxcontrol/langchaingo/llms/streaming"
)

func TestMarkRefinerBudgetFailure_ClassifiesOnlyInternalBudgetExhaustion(t *testing.T) {
	deadlineRace := fmt.Errorf("context canceled while calling agent chain: %w", context.DeadlineExceeded)

	t.Run("a child deadline winning the race with the private refiner timer", func(t *testing.T) {
		got := markRefinerBudgetFailure(context.Background(), nil, deadlineRace)

		require.ErrorIs(t, got, ErrAgentModelCall)
		assert.Contains(t, got.Error(), "refiner exceeded its")
		assert.NotErrorIs(t, got, context.DeadlineExceeded,
			"an internal refiner budget must not look like an operator pause")
	})

	t.Run("the private refiner deadline is visible even when the error is generic", func(t *testing.T) {
		got := markRefinerBudgetFailure(context.Background(), context.DeadlineExceeded, errors.New("refiner stopped"))

		require.ErrorIs(t, got, ErrAgentModelCall)
		assert.Contains(t, got.Error(), "refiner exceeded its")
	})

	t.Run("the refiner model-call budget is an optional model failure", func(t *testing.T) {
		got := markRefinerBudgetFailure(context.Background(), nil,
			fmt.Errorf("%w: reflector ran out of time", ErrAgentModelCallBudget))

		require.ErrorIs(t, got, ErrAgentModelCall)
		assert.Contains(t, got.Error(), "refiner exceeded its")
	})

	t.Run("an already classified model failure keeps its original error", func(t *testing.T) {
		orig := fmt.Errorf("%w: refiner chain ended without submitting subtask_patch", ErrAgentModelCall)

		assert.Equal(t, orig, markRefinerBudgetFailure(context.Background(), context.DeadlineExceeded, orig))
	})

	t.Run("cancellation of the caller context stays a hard cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		got := markRefinerBudgetFailure(ctx, context.DeadlineExceeded, deadlineRace)

		assert.Equal(t, deadlineRace, got)
		assert.NotErrorIs(t, got, ErrAgentModelCall)
	})

	t.Run("a non-model failure stays a hard failure", func(t *testing.T) {
		orig := errors.New("failed to create msg chain: database unavailable")

		got := markRefinerBudgetFailure(context.Background(), nil, orig)

		assert.Equal(t, orig, got)
		assert.NotErrorIs(t, got, ErrAgentModelCall)
	})
}

type refinerPatchQuerier struct {
	performerChainQuerier
}

func (q *refinerPatchQuerier) GetFlowTaskTypeLastMsgChain(
	ctx context.Context, _ database.GetFlowTaskTypeLastMsgChainParams,
) (database.Msgchain, error) {
	if err := ctx.Err(); err != nil {
		return database.Msgchain{}, err
	}

	return database.Msgchain{}, sql.ErrNoRows
}

func (q *refinerPatchQuerier) GetFlowTasks(ctx context.Context, _ int64) ([]database.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return []database.Task{{ID: 902411, Input: "diagnose the session failures"}}, nil
}

func (q *refinerPatchQuerier) GetFlowSubtasks(ctx context.Context, _ int64) ([]database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return nil, nil
}

type refinerPatchProvider struct {
	*mock.Provider

	args string
}

func (p *refinerPatchProvider) CallWithTools(
	_ context.Context,
	_ pconfig.ProviderOptionsType,
	_ []llms.MessageContent,
	_ []llms.Tool,
	_ streaming.Callback,
) (*llms.ContentResponse, error) {
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{
		StopReason: "tool_calls",
		ToolCalls: []llms.ToolCall{{
			ID:   "call_refiner_patch",
			Type: "function",
			FunctionCall: &llms.FunctionCall{
				Name:      tools.SubtaskPatchToolName,
				Arguments: p.args,
			},
		}},
	}}}, nil
}

type refinerPatchContextExecutor struct {
	tools.ContextToolsExecutor

	handler tools.ExecutorHandler
}

func (e *refinerPatchContextExecutor) Tools() []llms.Tool {
	return []llms.Tool{{Function: &llms.FunctionDefinition{Name: tools.SubtaskPatchToolName}}}
}

func (e *refinerPatchContextExecutor) Execute(
	ctx context.Context, _ int64, _, name, _, _ string, args json.RawMessage,
) (string, error) {
	return e.handler(ctx, name, args)
}

func (e *refinerPatchContextExecutor) IsBarrierFunction(name string) bool {
	return name == tools.SubtaskPatchToolName
}

func (e *refinerPatchContextExecutor) IsFunctionExists(name string) bool {
	return name == tools.SubtaskPatchToolName
}

func (e *refinerPatchContextExecutor) GetBarrierToolNames() []string {
	return []string{tools.SubtaskPatchToolName}
}

func (e *refinerPatchContextExecutor) GetBarrierTools() []tools.FunctionInfo { return nil }

type refinerPatchFlowExecutor struct {
	tools.FlowToolsExecutor

	refiner *refinerPatchContextExecutor
}

func (e refinerPatchFlowExecutor) GetRefinerExecutor(cfg tools.RefinerExecutorConfig) (tools.ContextToolsExecutor, error) {
	e.refiner.handler = cfg.SubtaskPatch
	return e.refiner, nil
}

func TestPerformSubtasksRefiner_InvalidPatchApplicationIsAnOptionalModelFailure(t *testing.T) {
	const taskID int64 = 902411
	planned := []database.Subtask{{
		ID:           920159,
		TaskID:       taskID,
		Status:       database.SubtaskStatusCreated,
		Title:        "check the latest change",
		Description:  "verify whether the change caused the incident",
		AssignedRole: tools.ChangeAnalystToolName,
	}}
	args := `{"operations":[{"op":"modify","id":920134,"title":"recheck","description":"stale id patch","mode":"diagnosis"}],"message":"replan after the latest finding"}`
	prv := &refinerPatchProvider{
		Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "refiner-test-model"),
		args:     args,
	}
	fp := newFlowProvider()
	fp.db = &refinerPatchQuerier{}
	fp.Provider = prv
	fp.prompter = templates.NewDefaultPrompter()
	fp.executor = refinerPatchFlowExecutor{refiner: &refinerPatchContextExecutor{}}

	got, err := fp.performSubtasksRefiner(
		context.Background(), taskID, planned,
		"system refiner template", "user refiner template", "diagnose the session failures",
	)

	require.Error(t, err)
	assert.Nil(t, got)
	assert.ErrorIs(t, err, ErrAgentModelCall,
		"an invalid model-generated patch must let the controller keep the existing plan")
	assert.Contains(t, err.Error(), "failed to apply subtask operations")
	assert.Contains(t, err.Error(), "assigned_to")
}
