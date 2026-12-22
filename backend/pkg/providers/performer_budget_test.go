package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"opsagi/pkg/providers/pconfig"
	"opsagi/pkg/providers/provider"
	"opsagi/pkg/providers/tester/mock"
	"opsagi/pkg/schema"
	"opsagi/pkg/templates"
	"opsagi/pkg/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vxcontrol/langchaingo/llms"
	"github.com/vxcontrol/langchaingo/llms/streaming"
)

func TestAgentChainDuration_CommanderGetsLongerThanASpecialist(t *testing.T) {
	if got := agentChainDuration(pconfig.OptionsTypeCommander); got != 20*time.Minute {
		t.Fatalf("commander budget = %s, want 20m", got)
	}
	if got := agentChainDuration(pconfig.OptionsTypeAnalyst); got != 10*time.Minute {
		t.Fatalf("analyst budget = %s, want 10m", got)
	}
}

type performerBudgetExecutor struct {
	toolNames    []string
	barrierNames []string
	executed     []string
}

func (e *performerBudgetExecutor) Tools() []llms.Tool {
	result := make([]llms.Tool, 0, len(e.toolNames))
	for _, name := range e.toolNames {
		result = append(result, llms.Tool{Function: &llms.FunctionDefinition{Name: name}})
	}

	return result
}

func (e *performerBudgetExecutor) Execute(
	_ context.Context, _ int64, _, name, _, _ string, _ json.RawMessage,
) (string, error) {
	e.executed = append(e.executed, name)

	return "ok", nil
}

func (e *performerBudgetExecutor) IsBarrierFunction(name string) bool {
	for _, barrier := range e.barrierNames {
		if name == barrier {
			return true
		}
	}

	return false
}

func (e *performerBudgetExecutor) IsFunctionExists(name string) bool {
	for _, toolName := range e.toolNames {
		if name == toolName {
			return true
		}
	}

	return false
}

func (e *performerBudgetExecutor) GetBarrierToolNames() []string {
	return append([]string(nil), e.barrierNames...)
}

func (e *performerBudgetExecutor) GetBarrierTools() []tools.FunctionInfo { return nil }

func (e *performerBudgetExecutor) GetToolSchema(string) (*schema.Schema, error) {
	return nil, errors.New("tool schema is not expected in this test")
}

type performerTimedProvider struct {
	*mock.Provider

	delay         time.Duration
	calls         int
	offeredTools  [][]string
	offeredChains [][]llms.MessageContent
}

func (p *performerTimedProvider) CallWithTools(
	_ context.Context,
	_ pconfig.ProviderOptionsType,
	chain []llms.MessageContent,
	toolDefs []llms.Tool,
	_ streaming.Callback,
) (*llms.ContentResponse, error) {
	p.calls++
	p.offeredChains = append(p.offeredChains, chain)

	names := make([]string, 0, len(toolDefs))
	for _, tool := range toolDefs {
		if tool.Function != nil {
			names = append(names, tool.Function.Name)
		}
	}
	p.offeredTools = append(p.offeredTools, names)

	toolName := tools.OpsExecToolName
	if p.calls > 1 {
		toolName = tools.ChangeFindingToolName
	} else {
		time.Sleep(p.delay)
	}

	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{
		StopReason: "tool_calls",
		ToolCalls: []llms.ToolCall{{
			ID:           fmt.Sprintf("call_%d", p.calls),
			Type:         "function",
			FunctionCall: &llms.FunctionCall{Name: toolName, Arguments: `{}`},
		}},
	}}}, nil
}

func TestPerformer_AnalystFindingBarrierForcesConclusionAfterWallClockBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerTimedProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			delay:    maxLimitedAgentChainDuration,
		}
		fp := newFlowProvider()
		fp.db = &performerChainQuerier{}
		fp.Provider = prv

		executor := &performerBudgetExecutor{
			toolNames:    []string{tools.OpsExecToolName, tools.ChangeFindingToolName},
			barrierNames: []string{tools.ChangeFindingToolName},
		}
		require.True(t, chainsToAnExit(executor))

		err := fp.performAgentChain(
			context.Background(),
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)
		require.NoError(t, err)

		require.Equal(t, 2, prv.calls)
		assert.ElementsMatch(t, []string{tools.OpsExecToolName, tools.ChangeFindingToolName}, prv.offeredTools[0])
		assert.Equal(t, []string{tools.ChangeFindingToolName}, prv.offeredTools[1])
		assert.True(t, performerChainContainsText(
			prv.offeredChains[1],
			fmt.Sprintf("%d 秒时间预算", int(maxLimitedAgentChainDuration.Seconds())),
		))
		assert.Equal(t, []string{tools.OpsExecToolName, tools.ChangeFindingToolName}, executor.executed)
	})
}

func TestPerformer_SlowChainIsNudgedToConcludeBeforeTheWallClockBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerTimedProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			delay:    maxLimitedAgentChainDuration * 3 / 5,
		}
		fp := newFlowProvider()
		fp.db = &performerChainQuerier{}
		fp.Provider = prv

		executor := &performerBudgetExecutor{
			toolNames:    []string{tools.OpsExecToolName, tools.ChangeFindingToolName},
			barrierNames: []string{tools.ChangeFindingToolName},
		}

		err := fp.performAgentChain(
			context.Background(),
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)
		require.NoError(t, err)

		require.Equal(t, 2, prv.calls)
		assert.Equal(t, []string{tools.OpsExecToolName, tools.ChangeFindingToolName}, prv.offeredTools[1],
			"the nudge must land before the chain is narrowed to exit tools")
		assert.True(t, performerChainContainsText(
			prv.offeredChains[1],
			fmt.Sprintf("%d/%d 秒时间预算",
				int((maxLimitedAgentChainDuration*3/5).Seconds()),
				int(maxLimitedAgentChainDuration.Seconds())),
		))
		assert.True(t, performerChainContainsText(prv.offeredChains[1], "停止扩大取证范围"))
		assert.Equal(t, []string{tools.OpsExecToolName, tools.ChangeFindingToolName}, executor.executed)
	})
}

func performerChainContainsText(chain []llms.MessageContent, want string) bool {
	for _, message := range chain {
		for _, part := range message.Parts {
			if text, ok := part.(llms.TextContent); ok && strings.Contains(text.Text, want) {
				return true
			}
		}
	}

	return false
}

// performerModelBudgetProvider blocks its first call until the context ends,
// the shape of a model door that accepts a connection and then says nothing.
// Later calls answer a tool call immediately so the exit-only path can finish.
type performerModelBudgetProvider struct {
	*mock.Provider

	calls          int
	firstCallDelay time.Duration
	offeredTools   [][]string
	offeredChains  [][]llms.MessageContent
}

func (p *performerModelBudgetProvider) CallWithTools(
	ctx context.Context,
	_ pconfig.ProviderOptionsType,
	chain []llms.MessageContent,
	toolDefs []llms.Tool,
	_ streaming.Callback,
) (*llms.ContentResponse, error) {
	p.calls++
	p.offeredChains = append(p.offeredChains, chain)

	names := make([]string, 0, len(toolDefs))
	for _, tool := range toolDefs {
		if tool.Function != nil {
			names = append(names, tool.Function.Name)
		}
	}
	p.offeredTools = append(p.offeredTools, names)

	toolName := tools.ChangeFindingToolName
	if p.calls == 1 {
		toolName = tools.OpsExecToolName
		if p.firstCallDelay > 0 {
			timer := time.NewTimer(p.firstCallDelay)
			defer timer.Stop()

			select {
			case <-timer.C:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}

	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{
		StopReason: "tool_calls",
		ToolCalls: []llms.ToolCall{{
			ID:           fmt.Sprintf("call_%d", p.calls),
			Type:         "function",
			FunctionCall: &llms.FunctionCall{Name: toolName, Arguments: `{}`},
		}},
	}}}, nil
}

func TestPerformer_AgentModelCallBudget_CutsOneBlockedCallWithoutOperatorDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerModelBudgetProvider{
			Provider:       mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			firstCallDelay: maxLimitedAgentChainDuration + time.Minute,
		}
		fp := newFlowProvider()
		fp.db = &performerChainQuerier{}
		fp.Provider = prv

		executor := &performerBudgetExecutor{toolNames: []string{tools.OpsExecToolName}}

		started := time.Now()
		err := fp.performAgentChain(
			context.Background(),
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)
		elapsed := time.Since(started)

		require.Error(t, err)
		assert.ErrorIs(t, err, ErrAgentModelCallBudget)
		assert.NotErrorIs(t, err, context.DeadlineExceeded,
			"an internal model budget must fail the subtask, not look like an operator pause")
		assert.Equal(t, maxLimitedAgentChainDuration, elapsed,
			"the blocked call must be cut exactly at the agent budget")
		assert.Equal(t, 1, prv.calls, "a budget failure must not be retried")
	})
}

func TestPerformer_AgentModelCallBudget_KeepsAParentDeadlineDistinguishable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerModelBudgetProvider{
			Provider:       mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			firstCallDelay: 2 * time.Minute,
		}
		fp := newFlowProvider()
		fp.db = &performerChainQuerier{}
		fp.Provider = prv

		executor := &performerBudgetExecutor{toolNames: []string{tools.OpsExecToolName}}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		err := fp.performAgentChain(
			ctx,
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded,
			"a deadline owned by the caller must keep its context semantics")
		assert.NotErrorIs(t, err, ErrAgentModelCallBudget,
			"an operator/flow deadline is not an internal model budget")
		assert.Equal(t, 1, prv.calls)
	})
}

func TestPerformer_AgentModelCallBudget_SpendsExitOnlyGraceAfterTheBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerModelBudgetProvider{
			Provider:       mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			firstCallDelay: maxLimitedAgentChainDuration + time.Minute,
		}
		fp := newFlowProvider()
		fp.db = &performerChainQuerier{}
		fp.Provider = prv

		executor := &performerBudgetExecutor{
			toolNames:    []string{tools.OpsExecToolName, tools.ChangeFindingToolName},
			barrierNames: []string{tools.ChangeFindingToolName},
		}

		started := time.Now()
		err := fp.performAgentChain(
			context.Background(),
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)
		elapsed := time.Since(started)

		require.NoError(t, err)
		require.Equal(t, 2, prv.calls)
		assert.Equal(t, maxLimitedAgentChainDuration, elapsed,
			"the exit-only grace must start after, not before, the chain budget")
		assert.ElementsMatch(t, []string{tools.OpsExecToolName, tools.ChangeFindingToolName}, prv.offeredTools[0])
		assert.Equal(t, []string{tools.ChangeFindingToolName}, prv.offeredTools[1],
			"the second call must see only the exit tool")
		assert.True(t, performerChainContainsText(
			prv.offeredChains[1],
			fmt.Sprintf("%d 秒时间预算", int(maxLimitedAgentChainDuration.Seconds())),
		))
		assert.Equal(t, []string{tools.ChangeFindingToolName}, executor.executed)
	})
}

func TestPerformer_AgentModelCallBudget_KeepsFastChainsOnTheNormalPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerTimedProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
		}
		fp := newFlowProvider()
		fp.db = &performerChainQuerier{}
		fp.Provider = prv

		executor := &performerBudgetExecutor{
			toolNames:    []string{tools.OpsExecToolName, tools.ChangeFindingToolName},
			barrierNames: []string{tools.ChangeFindingToolName},
		}

		started := time.Now()
		err := fp.performAgentChain(
			context.Background(),
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)
		elapsed := time.Since(started)

		require.NoError(t, err)
		assert.Zero(t, elapsed, "a quick call must not pay any budget delay")
		assert.Equal(t, 2, prv.calls)
		assert.Equal(t, []string{tools.OpsExecToolName, tools.ChangeFindingToolName}, prv.offeredTools[0])
		assert.Equal(t, []string{tools.OpsExecToolName, tools.ChangeFindingToolName}, prv.offeredTools[1],
			"without a spent budget the agent keeps its full tool set")
	})
}

// performerBlockUntilDone models a model door that accepts a connection and
// never answers: only the caller's deadline can end the call.
func performerBlockUntilDone(ctx context.Context) (*llms.ContentResponse, error) {
	<-ctx.Done()

	return nil, ctx.Err()
}

// performerReflectorBudgetProvider lets each regression choose the shape of a
// model call while recording how often the reflector's simple and tool chains
// were reached.
type performerReflectorBudgetProvider struct {
	*mock.Provider

	callWithTools      func(context.Context, int, []llms.Tool) (*llms.ContentResponse, error)
	callEx             func(context.Context, int) (*llms.ContentResponse, error)
	callWithToolsCalls int
	callExCalls        int
	offeredTools       [][]string
	offeredChains      [][]llms.MessageContent
}

func (p *performerReflectorBudgetProvider) CallWithTools(
	ctx context.Context,
	_ pconfig.ProviderOptionsType,
	chain []llms.MessageContent,
	toolDefs []llms.Tool,
	streamCb streaming.Callback,
) (*llms.ContentResponse, error) {
	p.callWithToolsCalls++
	names := make([]string, 0, len(toolDefs))
	for _, tool := range toolDefs {
		if tool.Function != nil {
			names = append(names, tool.Function.Name)
		}
	}
	p.offeredTools = append(p.offeredTools, names)
	p.offeredChains = append(p.offeredChains, chain)

	if p.callWithTools != nil {
		return p.callWithTools(ctx, p.callWithToolsCalls, toolDefs)
	}

	return p.Provider.CallWithTools(ctx, pconfig.OptionsTypeSimple, chain, toolDefs, streamCb)
}

func (p *performerReflectorBudgetProvider) CallEx(
	ctx context.Context,
	opt pconfig.ProviderOptionsType,
	chain []llms.MessageContent,
	streamCb streaming.Callback,
) (*llms.ContentResponse, error) {
	p.callExCalls++
	if p.callEx != nil {
		return p.callEx(ctx, p.callExCalls)
	}

	return p.Provider.CallEx(ctx, opt, chain, streamCb)
}

func newPerformerReflectorBudgetFlow(prv *performerReflectorBudgetProvider) *flowProvider {
	fp := newFlowProvider()
	fp.db = &performerChainQuerier{}
	fp.Provider = prv
	fp.prompter = templates.NewDefaultPrompter()
	fp.tcIDTemplate = "toolu_{r:24:b}"

	return fp
}

func performerReflectorContent(content string) *llms.ContentResponse {
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{
		StopReason: "stop",
		Content:    content,
	}}}
}

func performerReflectorToolCall(name, id string) *llms.ContentResponse {
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{
		StopReason: "tool_calls",
		ToolCalls: []llms.ToolCall{{
			ID:           id,
			Type:         "function",
			FunctionCall: &llms.FunctionCall{Name: name, Arguments: `{}`},
		}},
	}}}
}

func TestPerformer_AgentModelCallBudget_ReflectorPathKeepsExitOnlyGrace(t *testing.T) {
	t.Run("budget already spent before the reflector", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			prv := &performerReflectorBudgetProvider{
				Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
				callWithTools: func(_ context.Context, call int, _ []llms.Tool) (*llms.ContentResponse, error) {
					if call == 1 {
						time.Sleep(maxLimitedAgentChainDuration + time.Second)
						return performerReflectorContent("The investigation is complete."), nil
					}

					return performerReflectorToolCall(tools.ChangeFindingToolName, "exit_1"), nil
				},
			}
			fp := newPerformerReflectorBudgetFlow(prv)
			executor := &performerBudgetExecutor{
				toolNames:    []string{tools.OpsExecToolName, tools.ChangeFindingToolName},
				barrierNames: []string{tools.ChangeFindingToolName},
			}

			started := time.Now()
			err := fp.performAgentChain(
				context.Background(),
				pconfig.OptionsTypeAnalyst,
				42,
				nil, nil,
				[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
				executor,
				nil,
			)
			elapsed := time.Since(started)

			require.NoError(t, err)
			assert.Equal(t, maxLimitedAgentChainDuration+time.Second, elapsed,
				"the chain must get its exit-only grace after the responding call overruns the budget")
			assert.Equal(t, 2, prv.callWithToolsCalls)
			assert.Zero(t, prv.callExCalls)
			require.Len(t, prv.offeredTools, 2)
			assert.Equal(t, []string{tools.ChangeFindingToolName}, prv.offeredTools[1])
			assert.Equal(t, []string{tools.ChangeFindingToolName}, executor.executed)
		})
	})

	t.Run("reflector exhausts the remaining budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			prv := &performerReflectorBudgetProvider{
				Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
				callWithTools: func(_ context.Context, call int, _ []llms.Tool) (*llms.ContentResponse, error) {
					if call == 1 {
						return performerReflectorContent("I cannot choose a tool."), nil
					}

					return performerReflectorToolCall(tools.ChangeFindingToolName, "exit_2"), nil
				},
				callEx: func(ctx context.Context, _ int) (*llms.ContentResponse, error) {
					return performerBlockUntilDone(ctx)
				},
			}
			fp := newPerformerReflectorBudgetFlow(prv)
			executor := &performerBudgetExecutor{
				toolNames:    []string{tools.OpsExecToolName, tools.ChangeFindingToolName},
				barrierNames: []string{tools.ChangeFindingToolName},
			}

			started := time.Now()
			err := fp.performAgentChain(
				context.Background(),
				pconfig.OptionsTypeAnalyst,
				42,
				nil, nil,
				[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
				executor,
				nil,
			)
			elapsed := time.Since(started)

			require.NoError(t, err)
			assert.Equal(t, maxLimitedAgentChainDuration, elapsed,
				"a reflector budget failure must hand control to the exit-only window, not end the chain")
			assert.Equal(t, 2, prv.callWithToolsCalls)
			assert.Equal(t, 1, prv.callExCalls)
			require.Len(t, prv.offeredTools, 2)
			assert.Equal(t, []string{tools.ChangeFindingToolName}, prv.offeredTools[1])
			assert.Equal(t, []string{tools.ChangeFindingToolName}, executor.executed)
		})
	})
}

func TestPerformer_ReflectorBudget_DoesNotResetExitOnlyGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerReflectorBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			callWithTools: func(ctx context.Context, call int, _ []llms.Tool) (*llms.ContentResponse, error) {
				switch call {
				case 1:
					return performerBlockUntilDone(ctx)
				case 2:
					return performerReflectorContent("I cannot use a tool."), nil
				default:
					return performerBlockUntilDone(ctx)
				}
			},
			callEx: func(context.Context, int) (*llms.ContentResponse, error) {
				return performerReflectorContent("Use the exit tool."), nil
			},
		}
		fp := newPerformerReflectorBudgetFlow(prv)
		executor := &performerBudgetExecutor{
			toolNames:    []string{tools.OpsExecToolName, tools.ChangeFindingToolName},
			barrierNames: []string{tools.ChangeFindingToolName},
		}

		started := time.Now()
		err := fp.performAgentChain(
			context.Background(),
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)
		elapsed := time.Since(started)

		require.Error(t, err)
		assert.ErrorIs(t, err, ErrAgentModelCallBudget)
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, maxLimitedAgentChainDuration+maxAgentExitOnlyGrace, elapsed,
			"the reflector must spend the exit-only grace, not open a fresh six-minute window")
		assert.Equal(t, 3, prv.callWithToolsCalls)
		assert.Equal(t, 1, prv.callExCalls)
		require.Len(t, prv.offeredTools, 3)
		assert.ElementsMatch(t, []string{tools.OpsExecToolName, tools.ChangeFindingToolName}, prv.offeredTools[0])
		assert.Equal(t, []string{tools.ChangeFindingToolName}, prv.offeredTools[1])
		assert.Equal(t, []string{tools.ChangeFindingToolName}, prv.offeredTools[2])
	})
}

func TestPerformer_CommanderExitOnlyGrace_AllowsOneBoundedFinalization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerReflectorBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			callWithTools: func(ctx context.Context, call int, _ []llms.Tool) (*llms.ContentResponse, error) {
				if call <= 2 {
					return performerBlockUntilDone(ctx)
				}

				return performerReflectorToolCall(tools.DiagnosisToolName, "final_exit"), nil
			},
		}
		fp := newPerformerReflectorBudgetFlow(prv)
		executor := &performerBudgetExecutor{
			toolNames:    []string{tools.OpsExecToolName, tools.DiagnosisToolName},
			barrierNames: []string{tools.DiagnosisToolName},
		}

		started := time.Now()
		err := fp.performAgentChain(
			context.Background(),
			pconfig.OptionsTypeCommander,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)
		elapsed := time.Since(started)

		require.NoError(t, err)
		assert.Equal(t, maxGeneralAgentChainDuration+maxAgentExitOnlyGrace, elapsed,
			"the finalization call must run immediately inside one bounded window after the grace boundary")
		assert.Equal(t, 3, prv.callWithToolsCalls)
		require.Len(t, prv.offeredTools, 3)
		assert.ElementsMatch(t, []string{tools.OpsExecToolName, tools.DiagnosisToolName}, prv.offeredTools[0])
		assert.Equal(t, []string{tools.DiagnosisToolName}, prv.offeredTools[1])
		assert.Equal(t, []string{tools.DiagnosisToolName}, prv.offeredTools[2],
			"the finalization retry must remain in exit-only mode")
		require.Len(t, prv.offeredChains, 3)
		assert.True(t, performerChainContainsText(prv.offeredChains[2], "最终快速收口机会"),
			"the finalization retry must tell the commander to conclude immediately")
		assert.Equal(t, []string{tools.DiagnosisToolName}, executor.executed)
	})
}

func TestPerformer_CommanderExitOnlyGrace_ReflectorTimeoutGetsFinalization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerReflectorBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			callWithTools: func(ctx context.Context, call int, _ []llms.Tool) (*llms.ContentResponse, error) {
				switch call {
				case 1:
					return performerBlockUntilDone(ctx)
				case 2:
					return performerReflectorContent("I cannot choose a tool."), nil
				default:
					return performerReflectorToolCall(tools.DiagnosisToolName, "final_exit"), nil
				}
			},
			callEx: func(ctx context.Context, _ int) (*llms.ContentResponse, error) {
				return performerBlockUntilDone(ctx)
			},
		}
		fp := newPerformerReflectorBudgetFlow(prv)
		executor := &performerBudgetExecutor{
			toolNames:    []string{tools.OpsExecToolName, tools.DiagnosisToolName},
			barrierNames: []string{tools.DiagnosisToolName},
		}

		started := time.Now()
		err := fp.performAgentChain(
			context.Background(),
			pconfig.OptionsTypeCommander,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)
		elapsed := time.Since(started)

		require.NoError(t, err)
		assert.Equal(t, maxGeneralAgentChainDuration+maxAgentExitOnlyGrace, elapsed,
			"a reflector timeout at the exit-only boundary must still get the bounded finalization window")
		assert.Equal(t, 3, prv.callWithToolsCalls)
		assert.Equal(t, 1, prv.callExCalls)
		require.Len(t, prv.offeredTools, 3)
		assert.Equal(t, []string{tools.DiagnosisToolName}, prv.offeredTools[1])
		assert.Equal(t, []string{tools.DiagnosisToolName}, prv.offeredTools[2])
		require.Len(t, prv.offeredChains, 3)
		assert.True(t, performerChainContainsText(prv.offeredChains[2], "最终快速收口机会"))
		assert.Equal(t, []string{tools.DiagnosisToolName}, executor.executed)
	})
}

func TestPerformer_CommanderExitOnlyGrace_FinalizationRemainsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerReflectorBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			callWithTools: func(ctx context.Context, _ int, _ []llms.Tool) (*llms.ContentResponse, error) {
				return performerBlockUntilDone(ctx)
			},
		}
		fp := newPerformerReflectorBudgetFlow(prv)
		executor := &performerBudgetExecutor{
			toolNames:    []string{tools.OpsExecToolName, tools.DiagnosisToolName},
			barrierNames: []string{tools.DiagnosisToolName},
		}

		started := time.Now()
		err := fp.performAgentChain(
			context.Background(),
			pconfig.OptionsTypeCommander,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)
		elapsed := time.Since(started)

		require.Error(t, err)
		assert.ErrorIs(t, err, ErrAgentModelCallBudget)
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, maxGeneralAgentChainDuration+maxAgentExitOnlyGrace+maxAgentExitOnlyFinalizeBudget, elapsed,
			"the one finalization retry must still end at its own hard wall-clock limit")
		assert.Equal(t, 3, prv.callWithToolsCalls,
			"only one finalization attempt is allowed after the commander grace boundary")
		require.Len(t, prv.offeredTools, 3)
		assert.Equal(t, []string{tools.DiagnosisToolName}, prv.offeredTools[1])
		assert.Equal(t, []string{tools.DiagnosisToolName}, prv.offeredTools[2])
	})
}

func TestPerformer_CommanderExitOnlyGrace_RecoversWhenGraceElapsesBetweenCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerReflectorBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			callWithTools: func(ctx context.Context, call int, _ []llms.Tool) (*llms.ContentResponse, error) {
				switch call {
				case 1:
					return performerBlockUntilDone(ctx)
				case 2:
					time.Sleep(maxAgentExitOnlyGrace + time.Second)
					return performerReflectorToolCall(tools.OpsExecToolName, "late_probe"), nil
				default:
					return performerReflectorToolCall(tools.DiagnosisToolName, "final_exit"), nil
				}
			},
		}
		fp := newPerformerReflectorBudgetFlow(prv)
		executor := &performerBudgetExecutor{
			toolNames:    []string{tools.OpsExecToolName, tools.DiagnosisToolName},
			barrierNames: []string{tools.DiagnosisToolName},
		}

		started := time.Now()
		err := fp.performAgentChain(
			context.Background(),
			pconfig.OptionsTypeCommander,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			nil,
		)
		elapsed := time.Since(started)

		require.NoError(t, err)
		assert.Equal(t, maxGeneralAgentChainDuration+maxAgentExitOnlyGrace+time.Second, elapsed)
		assert.Equal(t, 3, prv.callWithToolsCalls)
		assert.Equal(t, []string{tools.DiagnosisToolName}, executor.executed,
			"the late probe must be intercepted by exit-only and only the final barrier tool may execute")
		require.Len(t, prv.offeredChains, 3)
		assert.True(t, performerChainContainsText(prv.offeredChains[2], "最终快速收口机会"))
	})
}

func TestPerformer_CallerReflectorBudget_UsesTheAgentRemainingBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 10 * time.Minute

		prv := &performerReflectorBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			callWithTools: func(ctx context.Context, call int, _ []llms.Tool) (*llms.ContentResponse, error) {
				if call <= maxRetriesToCallAgentChain {
					return nil, errors.New("temporary transport failure")
				}

				return performerBlockUntilDone(ctx)
			},
			callEx: func(context.Context, int) (*llms.ContentResponse, error) {
				return performerReflectorContent("Use the report tool."), nil
			},
		}
		fp := newPerformerReflectorBudgetFlow(prv)
		executor := &performerBudgetExecutor{toolNames: []string{tools.OpsExecToolName}}

		started := time.Now()
		_, err := fp.callWithRetriesWithBudget(
			context.Background(),
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			"",
			budget,
		)
		elapsed := time.Since(started)

		require.Error(t, err)
		assert.ErrorIs(t, err, ErrAgentModelCallBudget)
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, budget, elapsed,
			"the caller reflector must inherit the budget left by the failed agent retries")
		assert.Equal(t, maxRetriesToCallAgentChain+1, prv.callWithToolsCalls)
		assert.Equal(t, 1, prv.callExCalls)
	})
}

func TestPerformer_AgentRetry_LastFailureGoesStraightToCallerReflector(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Five attempts consume 5+15+45+90 seconds. The remaining budget is
		// small enough that an extra 150s wait before the reflector would turn
		// the fallback into a budget exhaustion instead of a model call.
		const budget = 3 * time.Minute

		prv := &performerReflectorBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			callWithTools: func(ctx context.Context, call int, _ []llms.Tool) (*llms.ContentResponse, error) {
				if call <= maxRetriesToCallAgentChain {
					return nil, errors.New("temporary transport failure")
				}

				return performerBlockUntilDone(ctx)
			},
			callEx: func(context.Context, int) (*llms.ContentResponse, error) {
				return performerReflectorContent("Use the report tool."), nil
			},
		}
		fp := newPerformerReflectorBudgetFlow(prv)
		executor := &performerBudgetExecutor{toolNames: []string{tools.OpsExecToolName}}

		started := time.Now()
		_, err := fp.callWithRetriesWithBudget(
			context.Background(),
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			executor,
			"",
			budget,
		)
		elapsed := time.Since(started)

		require.Error(t, err)
		assert.ErrorIs(t, err, ErrAgentModelCallBudget)
		assert.Equal(t, budget, elapsed)
		assert.Equal(t, maxRetriesToCallAgentChain+1, prv.callWithToolsCalls,
			"the reflector must run after exactly five failed model attempts")
		assert.Equal(t, 1, prv.callExCalls, "the reflector advice chain must be reached")
	})
}

func TestPerformer_ReflectorBudget_BoundsTheAdviceSimpleChain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 90 * time.Second

		prv := &performerReflectorBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			callEx: func(ctx context.Context, _ int) (*llms.ContentResponse, error) {
				return performerBlockUntilDone(ctx)
			},
		}
		fp := newPerformerReflectorBudgetFlow(prv)

		started := time.Now()
		_, err := fp.performReflector(
			context.Background(),
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			&performerBudgetExecutor{toolNames: []string{tools.OpsExecToolName}},
			"diagnose the failing workload",
			"I cannot choose a tool.",
			"",
			budget,
			1,
		)
		elapsed := time.Since(started)

		require.Error(t, err)
		assert.ErrorIs(t, err, ErrAgentModelCallBudget)
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, budget, elapsed, "the advice chain must stop at the reflector budget")
		assert.Equal(t, 1, prv.callExCalls)
		assert.Zero(t, prv.callWithToolsCalls, "the answering call must not start after the advice budget is spent")
	})
}

func TestPerformer_ReflectorBudget_NoExitToolReturnsBudgetError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = time.Minute

		prv := &performerReflectorBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			callWithTools: func(ctx context.Context, _ int, _ []llms.Tool) (*llms.ContentResponse, error) {
				return performerBlockUntilDone(ctx)
			},
			callEx: func(context.Context, int) (*llms.ContentResponse, error) {
				return performerReflectorContent("Try again."), nil
			},
		}
		fp := newPerformerReflectorBudgetFlow(prv)

		started := time.Now()
		_, err := fp.performReflector(
			context.Background(),
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			&performerBudgetExecutor{toolNames: []string{tools.OpsExecToolName}},
			"diagnose the failing workload",
			"I cannot choose a tool.",
			"",
			budget,
			1,
		)
		elapsed := time.Since(started)

		require.Error(t, err)
		assert.ErrorIs(t, err, ErrAgentModelCallBudget)
		assert.NotErrorIs(t, err, context.DeadlineExceeded,
			"an internal reflector budget is a hard failure, even without an exit tool")
		assert.Equal(t, budget, elapsed)
		assert.Equal(t, 1, prv.callWithToolsCalls)
	})
}

func TestPerformer_ReflectorBudget_KeepsParentContextSemantics(t *testing.T) {
	t.Run("parent deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const parentTimeout = 30 * time.Second

			prv := &performerReflectorBudgetProvider{
				Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
				callWithTools: func(ctx context.Context, _ int, _ []llms.Tool) (*llms.ContentResponse, error) {
					return performerBlockUntilDone(ctx)
				},
				callEx: func(context.Context, int) (*llms.ContentResponse, error) {
					return performerReflectorContent("Try again."), nil
				},
			}
			fp := newPerformerReflectorBudgetFlow(prv)
			ctx, cancel := context.WithTimeout(context.Background(), parentTimeout)
			defer cancel()

			started := time.Now()
			_, err := fp.performReflector(
				ctx,
				pconfig.OptionsTypeAnalyst,
				42,
				nil, nil,
				[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
				&performerBudgetExecutor{toolNames: []string{tools.OpsExecToolName}},
				"diagnose the failing workload",
				"I cannot choose a tool.",
				"",
				time.Minute,
				1,
			)

			require.Error(t, err)
			assert.ErrorIs(t, err, context.DeadlineExceeded)
			assert.NotErrorIs(t, err, ErrAgentModelCallBudget,
				"a parent deadline is an operator-owned pause, not an internal model budget")
			assert.Equal(t, parentTimeout, time.Since(started))
			assert.Equal(t, 1, prv.callWithToolsCalls)
		})
	})

	t.Run("parent cancellation", func(t *testing.T) {
		prv := &performerReflectorBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
		}
		fp := newPerformerReflectorBudgetFlow(prv)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := fp.performReflector(
			ctx,
			pconfig.OptionsTypeAnalyst,
			42,
			nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
			&performerBudgetExecutor{toolNames: []string{tools.OpsExecToolName}},
			"diagnose the failing workload",
			"I cannot choose a tool.",
			"",
			time.Minute,
			1,
		)

		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, ErrAgentModelCallBudget)
		assert.Zero(t, prv.callWithToolsCalls)
		assert.Zero(t, prv.callExCalls)
	})
}

// performerFixBudgetProvider stalls a simple chain until its context is done,
// the shape of a tool-call fixer waiting on a dead model door.
type performerFixBudgetProvider struct {
	*mock.Provider

	delay time.Duration
	calls int
}

func (p *performerFixBudgetProvider) CallEx(
	ctx context.Context, _ pconfig.ProviderOptionsType, _ []llms.MessageContent, _ streaming.Callback,
) (*llms.ContentResponse, error) {
	p.calls++
	if p.delay <= 0 {
		return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: `{"fixed":true}`}}}, nil
	}

	timer := time.NewTimer(p.delay)
	defer timer.Stop()

	select {
	case <-timer.C:
		return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: `{"fixed":true}`}}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// performerFixBudgetExecutor rejects the first calls with an argument error,
// then accepts the repaired arguments and records every set it was handed.
type performerFixBudgetExecutor struct {
	tools.ContextToolsExecutor

	failures int
	calls    int
	args     []json.RawMessage
}

func (e *performerFixBudgetExecutor) Execute(
	_ context.Context, _ int64, _, _, _, _ string, args json.RawMessage,
) (string, error) {
	e.calls++
	e.args = append(e.args, append(json.RawMessage(nil), args...))
	if e.calls <= e.failures {
		return "", errors.New("tool rejected the arguments")
	}

	return "ok", nil
}

func (e *performerFixBudgetExecutor) GetToolSchema(string) (*schema.Schema, error) {
	return &schema.Schema{Type: schema.Type{}, ID: "ops_exec"}, nil
}

func newPerformerFixBudgetProvider() *performerFixBudgetProvider {
	return &performerFixBudgetProvider{
		Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
	}
}

func newPerformerFixBudgetFlow(prv *performerFixBudgetProvider) *flowProvider {
	fp := newFlowProvider()
	fp.db = &performerRepairQuerier{}
	fp.Provider = prv
	fp.prompter = templates.NewDefaultPrompter()

	return fp
}

func TestPerformer_ExecToolCall_FixerBudgetStopsAStalledRepair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := newPerformerFixBudgetProvider()
		prv.delay = maxToolCallFixerBudget + time.Minute
		fp := newPerformerFixBudgetFlow(prv)
		executor := &performerFixBudgetExecutor{failures: maxRetriesToCallFunction}

		started := time.Now()
		answer, err := fp.execToolCall(
			context.Background(), pconfig.OptionsTypeRefiner, 7, 0, performerToolCallResult(),
			&repeatingDetector{}, executor, nil, nil, nil,
		)
		elapsed := time.Since(started)

		require.NoError(t, err)
		assert.Contains(t, answer, "参数修复预算已用完")
		assert.Equal(t, maxToolCallFixerBudget, elapsed,
			"the repair must stop exactly at its shared wall-clock budget")
		assert.Equal(t, 1, prv.calls, "a stalled door must not be retried inside the repair budget")
		assert.Equal(t, 1, executor.calls, "the tool must not be retried while the fixer stalls")
	})
}

func TestPerformer_ExecToolCall_FixerBudgetSpansAllRepairRounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := newPerformerFixBudgetProvider()
		prv.delay = maxToolCallFixerBudget/2 + time.Second
		fp := newPerformerFixBudgetFlow(prv)
		executor := &performerFixBudgetExecutor{failures: maxRetriesToCallFunction}

		started := time.Now()
		answer, err := fp.execToolCall(
			context.Background(), pconfig.OptionsTypeRefiner, 7, 0, performerToolCallResult(),
			&repeatingDetector{}, executor, nil, nil, nil,
		)
		elapsed := time.Since(started)

		require.NoError(t, err)
		assert.Contains(t, answer, "参数修复预算已用完")
		assert.Equal(t, maxToolCallFixerBudget, elapsed,
			"the second round must be cut by the deadline opened by the first")
		assert.Equal(t, 2, prv.calls, "only the repair rounds that fit the shared budget may run")
		assert.Equal(t, 2, executor.calls)
	})
}

func TestPerformer_ExecToolCall_FixerBudgetKeepsTheNormalRepairPath(t *testing.T) {
	prv := newPerformerFixBudgetProvider()
	fp := newPerformerFixBudgetFlow(prv)
	executor := &performerFixBudgetExecutor{failures: 1}

	answer, err := fp.execToolCall(
		context.Background(), pconfig.OptionsTypeRefiner, 7, 0, performerToolCallResult(),
		&repeatingDetector{}, executor, nil, nil, nil,
	)

	require.NoError(t, err)
	assert.Equal(t, "ok", answer)
	assert.Equal(t, 1, prv.calls, "a normal repair asks the fixer exactly once")
	require.Equal(t, 2, executor.calls)
	assert.JSONEq(t, `{"question":"scan"}`, string(executor.args[0]))
	assert.JSONEq(t, `{"fixed":true}`, string(executor.args[1]))
}

type performerTimeoutExecutor struct {
	tools.ContextToolsExecutor

	calls int
	err   error
}

func (e *performerTimeoutExecutor) Execute(
	context.Context, int64, string, string, string, string, json.RawMessage,
) (string, error) {
	e.calls++

	return "", e.err
}

func (e *performerTimeoutExecutor) GetToolSchema(string) (*schema.Schema, error) {
	return &schema.Schema{Type: schema.Type{}, ID: "ops_sandbox"}, nil
}

func TestPerformer_ExecToolCall_ToolTimeoutBecomesARecoverableAnswer(t *testing.T) {
	prv := newPerformerFixBudgetProvider()
	fp := newPerformerFixBudgetFlow(prv)
	executor := &performerTimeoutExecutor{
		err: errors.New("采集任务执行失败：采集任务执行超时（debian:latest，状态 还原）: command timed out: context deadline exceeded"),
	}

	answer, err := fp.execToolCall(
		context.Background(), pconfig.OptionsTypeRefiner, 7, 0, performerToolCallResult(),
		&repeatingDetector{}, executor, nil, nil, nil,
	)

	require.NoError(t, err)
	assert.Contains(t, answer, "执行超时")
	assert.Equal(t, 1, executor.calls, "a timed-out tool must not be retried")
	assert.Equal(t, 0, prv.calls, "a timeout is not an argument error and must not reach the fixer")
}

// performerRepeatProvider returns identical tool calls until switchAtCall,
// then calls exitTool, while recording the tools offered on each model turn.
type performerRepeatProvider struct {
	*mock.Provider

	calls         int
	repeatTool    string
	exitTool      string
	switchAtCall  int
	offeredTools  [][]string
	offeredChains [][]llms.MessageContent
}

func (p *performerRepeatProvider) CallWithTools(
	_ context.Context,
	_ pconfig.ProviderOptionsType,
	chain []llms.MessageContent,
	toolDefs []llms.Tool,
	_ streaming.Callback,
) (*llms.ContentResponse, error) {
	p.calls++
	p.offeredChains = append(p.offeredChains, chain)

	names := make([]string, 0, len(toolDefs))
	for _, tool := range toolDefs {
		if tool.Function != nil {
			names = append(names, tool.Function.Name)
		}
	}
	p.offeredTools = append(p.offeredTools, names)

	toolName := p.repeatTool
	if p.switchAtCall > 0 && p.calls >= p.switchAtCall {
		toolName = p.exitTool
	}

	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{
		StopReason: "tool_calls",
		ToolCalls: []llms.ToolCall{{
			ID:           fmt.Sprintf("call_%d", p.calls),
			Type:         "function",
			FunctionCall: &llms.FunctionCall{Name: toolName, Arguments: `{"namespace":"prod","name":"api-0"}`},
		}},
	}}}, nil
}

func performerToolPairingErrors(chain []llms.MessageContent) []string {
	pending := map[string]string{}
	var problems []string
	flush := func(label string) {
		if len(pending) == 0 {
			return
		}
		problems = append(problems, fmt.Sprintf("%s before tool responses %v", label, pending))
		pending = map[string]string{}
	}

	for i, message := range chain {
		switch message.Role {
		case llms.ChatMessageTypeAI:
			flush(fmt.Sprintf("AI message %d", i))
			for _, part := range message.Parts {
				toolCall, ok := part.(llms.ToolCall)
				if !ok || toolCall.FunctionCall == nil {
					continue
				}
				if _, exists := pending[toolCall.ID]; exists {
					problems = append(problems, fmt.Sprintf("duplicate tool call id %s", toolCall.ID))
				}
				pending[toolCall.ID] = toolCall.FunctionCall.Name
			}
		case llms.ChatMessageTypeTool:
			for _, part := range message.Parts {
				response, ok := part.(llms.ToolCallResponse)
				if !ok {
					continue
				}
				name, exists := pending[response.ToolCallID]
				if !exists {
					problems = append(problems, fmt.Sprintf("tool response %s has no pending call", response.ToolCallID))
					continue
				}
				if name != response.Name {
					problems = append(problems, fmt.Sprintf(
						"tool response %s answers %s, want %s", response.ToolCallID, response.Name, name))
				}
				delete(pending, response.ToolCallID)
			}
		default:
			flush(fmt.Sprintf("message %d (%s)", i, message.Role))
		}
	}
	flush("end of chain")

	return problems
}

func performerChainContainsToolResponse(chain []llms.MessageContent, want string) bool {
	for _, message := range chain {
		for _, part := range message.Parts {
			if response, ok := part.(llms.ToolCallResponse); ok && strings.Contains(response.Content, want) {
				return true
			}
		}
	}

	return false
}

func TestPerformer_RepeatedToolCall_EntersExitOnlyAndFinishesWithExitTool(t *testing.T) {
	prv := &performerRepeatProvider{
		Provider:     mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
		repeatTool:   tools.OpsExecToolName,
		exitTool:     tools.ChangeFindingToolName,
		switchAtCall: RepeatingToolCallThreshold + maxSoftDetectionsBeforeAbort + 1,
	}
	fp := newFlowProvider()
	fp.db = &performerChainQuerier{}
	fp.Provider = prv

	executor := &performerBudgetExecutor{
		toolNames:    []string{tools.OpsExecToolName, tools.ChangeFindingToolName},
		barrierNames: []string{tools.ChangeFindingToolName},
	}

	err := fp.performAgentChain(
		context.Background(),
		pconfig.OptionsTypeAnalyst,
		42,
		nil, nil,
		[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
		executor,
		nil,
	)
	require.NoError(t, err)

	repeatLimit := RepeatingToolCallThreshold + maxSoftDetectionsBeforeAbort
	require.Equal(t, repeatLimit+1, prv.calls)
	require.Len(t, prv.offeredTools, repeatLimit+1)
	for i := 0; i < repeatLimit; i++ {
		assert.ElementsMatch(t, []string{tools.OpsExecToolName, tools.ChangeFindingToolName}, prv.offeredTools[i],
			"call %d must keep the full tool set", i+1)
	}
	assert.Equal(t, []string{tools.ChangeFindingToolName}, prv.offeredTools[repeatLimit],
		"the call after the repeat threshold must see only the exit tool")
	assert.Equal(t, []string{tools.OpsExecToolName, tools.OpsExecToolName, tools.ChangeFindingToolName}, executor.executed)

	lastChain := prv.offeredChains[len(prv.offeredChains)-1]
	assert.Empty(t, performerToolPairingErrors(lastChain),
		"every tool call in the chain must have a matching tool response")
	assert.True(t, performerChainContainsToolResponse(lastChain, "repeated 7 times consecutively"),
		"the synthetic tool response must explain why repeated calls stopped")
	assert.True(t, performerChainContainsToolResponse(lastChain, tools.ChangeFindingToolName),
		"the synthetic tool response must name the exit tool")
	assert.True(t, performerChainContainsText(lastChain, "收尾模式"),
		"a human hint must tell the model it is in exit-only mode")
}

func TestPerformer_RepeatedToolCall_WithoutExitToolStillReturnsError(t *testing.T) {
	prv := &performerRepeatProvider{
		Provider:   mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
		repeatTool: tools.OpsExecToolName,
		exitTool:   tools.ChangeFindingToolName,
	}
	fp := newFlowProvider()
	fp.db = &performerChainQuerier{}
	fp.Provider = prv

	executor := &performerBudgetExecutor{toolNames: []string{tools.OpsExecToolName}}

	err := fp.performAgentChain(
		context.Background(),
		pconfig.OptionsTypeAnalyst,
		42,
		nil, nil,
		[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
		executor,
		nil,
	)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRepeatingToolCall)
	assert.Contains(t, err.Error(), "tool '"+tools.OpsExecToolName+"' repeated 7 times consecutively")

	repeatLimit := RepeatingToolCallThreshold + maxSoftDetectionsBeforeAbort
	assert.Equal(t, repeatLimit, prv.calls)
	assert.Equal(t, []string{tools.OpsExecToolName, tools.OpsExecToolName}, executor.executed)
	for i, offered := range prv.offeredTools {
		assert.Equal(t, []string{tools.OpsExecToolName}, offered,
			"call %d must not be narrowed without an exit tool", i+1)
	}
}

func TestPerformer_RepeatedToolCall_AfterForcedConclusionStillReturnsError(t *testing.T) {
	prv := &performerRepeatProvider{
		Provider:   mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
		repeatTool: tools.OpsExecToolName,
		exitTool:   tools.ChangeFindingToolName,
	}
	fp := newFlowProvider()
	fp.db = &performerChainQuerier{}
	fp.Provider = prv

	executor := &performerBudgetExecutor{
		toolNames:    []string{tools.OpsExecToolName, tools.ChangeFindingToolName},
		barrierNames: []string{tools.ChangeFindingToolName},
	}

	err := fp.performAgentChain(
		context.Background(),
		pconfig.OptionsTypeAnalyst,
		42,
		nil, nil,
		[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose the failing workload")},
		executor,
		nil,
	)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRepeatingToolCall)
	assert.Contains(t, err.Error(), "repeated 8 times consecutively")

	repeatLimit := RepeatingToolCallThreshold + maxSoftDetectionsBeforeAbort
	require.Equal(t, repeatLimit+1, prv.calls)
	require.Len(t, prv.offeredTools, repeatLimit+1)
	assert.Equal(t, []string{tools.ChangeFindingToolName}, prv.offeredTools[repeatLimit],
		"the second repeat must happen after the chain was already forced into exit-only")
	assert.Equal(t, []string{tools.OpsExecToolName, tools.OpsExecToolName}, executor.executed)
}
