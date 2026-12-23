package providers

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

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

type performerBarrierScriptStep struct {
	response string
	accepted bool
	err      error
}

type performerBarrierRecordedOutcome struct {
	name     string
	accepted bool
	known    bool
}

// performerBarrierOutcomeExecutor mirrors customExecutor's optional outcome
// capability so a chain test can make an exit tool rejected and then accepted.
type performerBarrierOutcomeExecutor struct {
	tools.ContextToolsExecutor

	toolNames    []string
	barrierNames []string
	steps        []performerBarrierScriptStep

	mu       sync.Mutex
	executed []string
	outcomes map[string]performerBarrierRecordedOutcome
}

func (e *performerBarrierOutcomeExecutor) Tools() []llms.Tool {
	out := make([]llms.Tool, 0, len(e.toolNames))
	for _, name := range e.toolNames {
		out = append(out, llms.Tool{Type: "function", Function: &llms.FunctionDefinition{Name: name}})
	}
	return out
}

func (e *performerBarrierOutcomeExecutor) Execute(
	_ context.Context, _ int64, id, name, _, _ string, _ json.RawMessage,
) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	call := len(e.executed)
	e.executed = append(e.executed, name)

	step := performerBarrierScriptStep{}
	if call < len(e.steps) {
		step = e.steps[call]
	} else if len(e.steps) > 0 {
		step = e.steps[len(e.steps)-1]
	}
	if e.outcomes == nil {
		e.outcomes = make(map[string]performerBarrierRecordedOutcome)
	}
	e.outcomes[id] = performerBarrierRecordedOutcome{
		name:     name,
		accepted: step.err == nil && step.accepted,
		known:    true,
	}
	if step.err != nil {
		return "", step.err
	}

	return step.response, nil
}

func (e *performerBarrierOutcomeExecutor) ToolCallAccepted(callID, name string) (bool, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	outcome, ok := e.outcomes[callID]
	if !ok || outcome.name != name || !outcome.known {
		return false, false
	}
	return outcome.accepted, true
}

func (e *performerBarrierOutcomeExecutor) IsBarrierFunction(name string) bool {
	for _, barrier := range e.barrierNames {
		if name == barrier {
			return true
		}
	}
	return false
}

func (e *performerBarrierOutcomeExecutor) IsFunctionExists(name string) bool {
	for _, toolName := range e.toolNames {
		if name == toolName {
			return true
		}
	}
	return false
}

func (e *performerBarrierOutcomeExecutor) GetBarrierToolNames() []string {
	return append([]string(nil), e.barrierNames...)
}

func (e *performerBarrierOutcomeExecutor) GetBarrierTools() []tools.FunctionInfo { return nil }

func (e *performerBarrierOutcomeExecutor) GetToolSchema(string) (*schema.Schema, error) {
	return &schema.Schema{Type: schema.Type{}, ID: "exit"}, nil
}

// performerNoOutcomeBarrierExecutor keeps the older ContextToolsExecutor
// contract and must still end the chain on a successful exit.
type performerNoOutcomeBarrierExecutor struct {
	toolNames []string
	barriers  []string
	executed  []string
}

func (e *performerNoOutcomeBarrierExecutor) Tools() []llms.Tool {
	out := make([]llms.Tool, 0, len(e.toolNames))
	for _, name := range e.toolNames {
		out = append(out, llms.Tool{Type: "function", Function: &llms.FunctionDefinition{Name: name}})
	}
	return out
}

func (e *performerNoOutcomeBarrierExecutor) Execute(
	_ context.Context, _ int64, _, name, _, _ string, _ json.RawMessage,
) (string, error) {
	e.executed = append(e.executed, name)
	return "function " + name + " successfully processed arguments", nil
}

func (e *performerNoOutcomeBarrierExecutor) IsBarrierFunction(name string) bool {
	for _, barrier := range e.barriers {
		if name == barrier {
			return true
		}
	}
	return false
}

func (e *performerNoOutcomeBarrierExecutor) IsFunctionExists(name string) bool {
	for _, toolName := range e.toolNames {
		if name == toolName {
			return true
		}
	}
	return false
}

func (e *performerNoOutcomeBarrierExecutor) GetBarrierToolNames() []string {
	return append([]string(nil), e.barriers...)
}

func (e *performerNoOutcomeBarrierExecutor) GetBarrierTools() []tools.FunctionInfo { return nil }

func (e *performerNoOutcomeBarrierExecutor) GetToolSchema(string) (*schema.Schema, error) {
	return &schema.Schema{Type: schema.Type{}, ID: "exit"}, nil
}

type performerBarrierScriptedProvider struct {
	*mock.Provider

	responses []*llms.ContentResponse
	calls     int
	chains    [][]llms.MessageContent
}

func (p *performerBarrierScriptedProvider) CallWithTools(
	_ context.Context, _ pconfig.ProviderOptionsType, chain []llms.MessageContent, _ []llms.Tool, _ streaming.Callback,
) (*llms.ContentResponse, error) {
	p.calls++
	p.chains = append(p.chains, append([]llms.MessageContent(nil), chain...))

	idx := p.calls - 1
	if idx >= len(p.responses) {
		idx = len(p.responses) - 1
	}
	return p.responses[idx], nil
}

// performerBarrierFixerBudgetProvider stalls the argument fixer until its
// shared time budget expires, then serves the next agent turn.
type performerBarrierFixerBudgetProvider struct {
	*performerBarrierScriptedProvider

	fixerCalls int
}

func (p *performerBarrierFixerBudgetProvider) CallEx(
	ctx context.Context, _ pconfig.ProviderOptionsType, _ []llms.MessageContent, _ streaming.Callback,
) (*llms.ContentResponse, error) {
	p.fixerCalls++
	<-ctx.Done()
	return nil, ctx.Err()
}

func performerBarrierCall(toolName, callID, args string) *llms.ContentResponse {
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{
		StopReason: "tool_calls",
		ToolCalls: []llms.ToolCall{{
			ID:           callID,
			Type:         "function",
			FunctionCall: &llms.FunctionCall{Name: toolName, Arguments: args},
		}},
	}}}
}

func performerBarrierChainHasToolResponse(chain []llms.MessageContent, want string) bool {
	for _, message := range chain {
		for _, part := range message.Parts {
			response, ok := part.(llms.ToolCallResponse)
			if ok && strings.Contains(response.Content, want) {
				return true
			}
		}
	}
	return false
}

func TestPerformer_PerformAgentChain_RetriesRejectedExitUntilAccepted(t *testing.T) {
	tests := []struct {
		name      string
		agentType pconfig.ProviderOptionsType
		exitTool  string
		rejected  string
		accepted  string
	}{
		{
			name:      "commander diagnosis refusal",
			agentType: pconfig.OptionsTypeCommander,
			exitTool:  tools.DiagnosisToolName,
			rejected:  "evidence[0].query 没有点名工具",
			accepted:  "function diagnosis successfully processed arguments",
		},
		{
			name:      "commander optimization validation rejection",
			agentType: pconfig.OptionsTypeCommander,
			exitTool:  tools.OptimizationResultToolName,
			rejected:  "优化结论不完整：verdict 非法",
			accepted:  "function optimization_result successfully processed arguments",
		},
		{
			name:      "analyst change finding refusal",
			agentType: pconfig.OptionsTypeAnalyst,
			exitTool:  tools.ChangeFindingToolName,
			rejected:  "变更结论证据不可复现：evidence[0].source 不在允许值里",
			accepted:  "finding accepted",
		},
		{
			name:      "analyst change finding field breaker",
			agentType: pconfig.OptionsTypeAnalyst,
			exitTool:  tools.ChangeFindingToolName,
			rejected:  "字段 evidence 连续失败 2 次，已熔断，不再重试该字段。",
			accepted:  "finding accepted",
		},
		{
			name:      "analyst change finding argument repair budget exhausted",
			agentType: pconfig.OptionsTypeAnalyst,
			exitTool:  tools.ChangeFindingToolName,
			rejected:  "工具 'change_finding' 的参数修复预算已用完，本次调用没有执行。",
			accepted:  "finding accepted",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prv := &performerBarrierScriptedProvider{
				Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
				responses: []*llms.ContentResponse{
					performerBarrierCall(tt.exitTool, "call_1", `{"attempt":1}`),
					performerBarrierCall(tt.exitTool, "call_2", `{"attempt":2}`),
				},
			}
			executor := &performerBarrierOutcomeExecutor{
				toolNames:    []string{tools.OpsLogsToolName, tt.exitTool},
				barrierNames: []string{tt.exitTool},
				steps: []performerBarrierScriptStep{
					{response: tt.rejected, accepted: false},
					{response: tt.accepted, accepted: true},
				},
			}

			fp := newFlowProvider()
			fp.db = &performerChainQuerier{}
			fp.Provider = prv

			err := fp.performAgentChain(
				context.Background(), tt.agentType, 42, nil, nil,
				[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "conclude the incident")},
				executor, nil,
			)
			require.NoError(t, err)
			require.Equal(t, 2, prv.calls, "a rejected exit must return its answer to the model for another turn")
			assert.Equal(t, []string{tt.exitTool, tt.exitTool}, executor.executed)
			assert.True(t, performerBarrierChainHasToolResponse(prv.chains[1], tt.rejected),
				"the model must see the rejected exit answer before retrying")
		})
	}
}

func TestPerformer_PerformAgentChain_AcceptedExitStillEndsChain(t *testing.T) {
	tests := []struct {
		name     string
		executor tools.ContextToolsExecutor
	}{
		{
			name: "an executor reporting the exit as accepted",
			executor: &performerBarrierOutcomeExecutor{
				toolNames:    []string{tools.DiagnosisToolName},
				barrierNames: []string{tools.DiagnosisToolName},
				steps: []performerBarrierScriptStep{{
					response: "function diagnosis successfully processed arguments",
					accepted: true,
				}},
			},
		},
		{
			name: "a legacy executor with no outcome capability",
			executor: &performerNoOutcomeBarrierExecutor{
				toolNames: []string{tools.DiagnosisToolName},
				barriers:  []string{tools.DiagnosisToolName},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prv := &performerBarrierScriptedProvider{
				Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
				responses: []*llms.ContentResponse{
					performerBarrierCall(tools.DiagnosisToolName, "call_1", `{"attempt":1}`),
					performerBarrierCall(tools.DiagnosisToolName, "call_2", `{"attempt":2}`),
				},
			}
			fp := newFlowProvider()
			fp.db = &performerChainQuerier{}
			fp.Provider = prv

			err := fp.performAgentChain(
				context.Background(), pconfig.OptionsTypeCommander, 42, nil, nil,
				[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "conclude the incident")},
				tt.executor, nil,
			)
			require.NoError(t, err)
			assert.Equal(t, 1, prv.calls, "a committed exit must end the chain immediately")
		})
	}
}

func TestPerformer_PerformAgentChain_ContinuesAfterExitToolTimeout(t *testing.T) {
	prv := &performerBarrierScriptedProvider{
		Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
		responses: []*llms.ContentResponse{
			performerBarrierCall(tools.DiagnosisToolName, "call_1", `{"attempt":1}`),
			performerBarrierCall(tools.DiagnosisToolName, "call_2", `{"attempt":2}`),
		},
	}
	executor := &performerBarrierOutcomeExecutor{
		toolNames:    []string{tools.DiagnosisToolName},
		barrierNames: []string{tools.DiagnosisToolName},
		steps: []performerBarrierScriptStep{
			{err: errors.New("tool timed out: context deadline exceeded")},
			{response: "function diagnosis successfully processed arguments", accepted: true},
		},
	}

	fp := newFlowProvider()
	fp.db = &performerChainQuerier{}
	fp.Provider = prv
	err := fp.performAgentChain(
		context.Background(), pconfig.OptionsTypeCommander, 42, nil, nil,
		[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "conclude the incident")},
		executor, nil,
	)
	require.NoError(t, err)
	require.Equal(t, 2, prv.calls)
	assert.Equal(t, []string{tools.DiagnosisToolName, tools.DiagnosisToolName}, executor.executed)
	assert.True(t, performerBarrierChainHasToolResponse(prv.chains[1], "执行超时"),
		"the timeout fallback is a response the model has to see, not a committed exit")
}

func TestPerformer_PerformAgentChain_ContinuesAfterRepeatedExitFallback(t *testing.T) {
	const repeatedArgs = `{"attempt":"same"}`
	prv := &performerBarrierScriptedProvider{
		Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
		responses: []*llms.ContentResponse{
			performerBarrierCall(tools.ChangeFindingToolName, "call_1", repeatedArgs),
			performerBarrierCall(tools.ChangeFindingToolName, "call_2", repeatedArgs),
			performerBarrierCall(tools.ChangeFindingToolName, "call_3", repeatedArgs),
			performerBarrierCall(tools.ChangeFindingToolName, "call_4", `{"attempt":"fixed"}`),
		},
	}
	executor := &performerBarrierOutcomeExecutor{
		toolNames:    []string{tools.ChangeFindingToolName},
		barrierNames: []string{tools.ChangeFindingToolName},
		steps: []performerBarrierScriptStep{
			{response: "变更结论缺少 evidence", accepted: false},
			{response: "变更结论缺少 evidence", accepted: false},
			{response: "finding accepted", accepted: true},
		},
	}

	fp := newFlowProvider()
	fp.db = &performerChainQuerier{}
	fp.Provider = prv
	err := fp.performAgentChain(
		context.Background(), pconfig.OptionsTypeAnalyst, 42, nil, nil,
		[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "conclude the change")},
		executor, nil,
	)
	require.NoError(t, err)
	require.Equal(t, 4, prv.calls, "the soft repeat answer must not end the chain")
	assert.Equal(t, []string{tools.ChangeFindingToolName, tools.ChangeFindingToolName, tools.ChangeFindingToolName}, executor.executed)
	assert.True(t, performerBarrierChainHasToolResponse(prv.chains[3], "identical arguments"),
		"the model must receive the repeat guidance and be allowed to change its call")
}

func TestPerformer_PerformAgentChain_ContinuesAfterExitFixerBudgetExhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &performerBarrierFixerBudgetProvider{
			performerBarrierScriptedProvider: &performerBarrierScriptedProvider{
				Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
				responses: []*llms.ContentResponse{
					performerBarrierCall(tools.DiagnosisToolName, "call_1", `{"root_cause":""}`),
					performerBarrierCall(tools.DiagnosisToolName, "call_2", `{"root_cause":"disk full"}`),
				},
			},
		}
		executor := &performerBarrierOutcomeExecutor{
			toolNames:    []string{tools.DiagnosisToolName},
			barrierNames: []string{tools.DiagnosisToolName},
			steps: []performerBarrierScriptStep{
				{err: errors.New("诊断不完整: root_cause 为空")},
				{response: "function diagnosis successfully processed arguments", accepted: true},
			},
		}

		fp := newFlowProvider()
		fp.db = &performerChainQuerier{}
		fp.Provider = prv
		fp.prompter = templates.NewDefaultPrompter()
		err := fp.performAgentChain(
			context.Background(), pconfig.OptionsTypeCommander, 42, nil, nil,
			[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "conclude the incident")},
			executor, nil,
		)
		require.NoError(t, err)
		require.Equal(t, 2, prv.calls, "the fixer-budget fallback must return to the model for another turn")
		assert.Equal(t, 1, prv.fixerCalls)
		assert.Equal(t, []string{tools.DiagnosisToolName, tools.DiagnosisToolName}, executor.executed)
		assert.True(t, performerBarrierChainHasToolResponse(prv.chains[1], "参数修复预算已用完"),
			"the model must see the exhausted repair budget before retrying the exit")
	})
}
