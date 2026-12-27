package providers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

func TestPerformer_PrepareToolCall_PreservesMalformedArguments(t *testing.T) {
	t.Parallel()

	raw := `{"root_cause":"broken`
	original := llms.ToolCall{
		ID:   "call_1",
		Type: "function",
		FunctionCall: &llms.FunctionCall{
			Name:      tools.DiagnosisToolName,
			Arguments: raw,
		},
	}

	prepared, invalidRaw, invalid := prepareToolCall(original)
	require.True(t, invalid)
	assert.Equal(t, raw, invalidRaw)
	assert.Equal(t, "{}", prepared.FunctionCall.Arguments)
	assert.Equal(t, raw, original.FunctionCall.Arguments,
		"preparing the transcript copy must not mutate the caller's tool call")

	valid := llms.ToolCall{
		ID:   "call_2",
		Type: "function",
		FunctionCall: &llms.FunctionCall{
			Name:      tools.DiagnosisToolName,
			Arguments: `{"root_cause":"ok"}`,
		},
	}
	preparedValid, invalidRaw, invalid := prepareToolCall(valid)
	assert.False(t, invalid)
	assert.Empty(t, invalidRaw)
	assert.JSONEq(t, `{"root_cause":"ok"}`, preparedValid.FunctionCall.Arguments)
}

func TestPerformer_CallWithRetries_RetainsRawInvalidArguments(t *testing.T) {
	t.Parallel()

	const raw = `{"root_cause":"opslab-broken 配置损坏`
	prv := mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol")
	prv.SetSequentialResponses(&llms.ContentResponse{Choices: []*llms.ContentChoice{{
		StopReason: "tool_calls",
		ToolCalls: []llms.ToolCall{{
			ID:   "call_bad",
			Type: "function",
			FunctionCall: &llms.FunctionCall{
				Name:      tools.DiagnosisToolName,
				Arguments: raw,
			},
		}},
	}}})

	fp := newFlowProvider()
	fp.Provider = prv
	fp.prompter = templates.NewDefaultPrompter()

	result, err := fp.callWithRetriesWithBudget(
		context.Background(),
		pconfig.OptionsTypeCommander,
		1,
		nil,
		nil,
		[]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "diagnose")},
		&performerBudgetExecutor{},
		"",
		time.Minute,
	)
	require.NoError(t, err)
	require.Len(t, result.funcCalls, 1)
	assert.Equal(t, "{}", result.funcCalls[0].FunctionCall.Arguments,
		"the transcript copy sent to the model API must remain valid JSON")
	assert.Equal(t, raw, result.invalidArgs[0],
		"the original malformed arguments must survive for the fixer")
}

type performerCapturingFixerProvider struct {
	*mock.Provider

	fixed   string
	calls   int
	prompts []string
}

func (p *performerCapturingFixerProvider) CallEx(
	_ context.Context,
	_ pconfig.ProviderOptionsType,
	chain []llms.MessageContent,
	_ streaming.Callback,
) (*llms.ContentResponse, error) {
	p.calls++
	var prompt strings.Builder
	for _, message := range chain {
		for _, part := range message.Parts {
			if text, ok := part.(llms.TextContent); ok {
				prompt.WriteString(text.Text)
				prompt.WriteString("\n")
			}
		}
	}
	p.prompts = append(p.prompts, prompt.String())

	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: p.fixed}}}, nil
}

func TestPerformer_ExecToolCall_RepairsMalformedArgsWithEvidence(t *testing.T) {
	t.Parallel()

	const fixed = `{"root_cause":"opslab-broken 配置非法指令导致重启循环","evidence":[{"source":"logs","query":"ops_logs source=opslab-broken lines=200","timestamp":"2026-12-18T09:00:00Z","excerpt":"nginx: unknown directive"},{"source":"containers","query":"ops_containers","timestamp":"2026-12-18T09:00:02Z","excerpt":"restarting 10"}]}`
	const rawInvalid = `{"root_cause":"opslab-broken 配置非法指令","evidence":[{"source":"logs","query":"ops_logs source=opslab-broken`

	prv := &performerCapturingFixerProvider{
		Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
		fixed:    fixed,
	}
	fp := newFlowProvider()
	fp.db = &performerRepairQuerier{}
	fp.Provider = prv
	fp.prompter = templates.NewDefaultPrompter()

	chain := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, "opslab-broken 持续重启"),
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{
			llms.ToolCall{ID: "call_ev1", Type: "function", FunctionCall: &llms.FunctionCall{Name: tools.OpsContainersToolName, Arguments: `{"filter":"opslab-broken"}`}},
			llms.ToolCall{ID: "call_ev2", Type: "function", FunctionCall: &llms.FunctionCall{Name: tools.OpsLogsToolName, Arguments: `{"source":"opslab-broken","lines":200}`}},
		}},
		{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{
			llms.ToolCallResponse{ToolCallID: "call_ev1", Name: tools.OpsContainersToolName, Content: "opslab-broken restarting 10 nginx:latest"},
			llms.ToolCallResponse{ToolCallID: "call_ev2", Name: tools.OpsLogsToolName, Content: `nginx: [emerg] unknown directive "unknown_directive_from_opslab"`},
		}},
	}

	result := &callResult{
		funcCalls: []llms.ToolCall{{
			ID:   "call_bad",
			Type: "function",
			FunctionCall: &llms.FunctionCall{
				Name:      tools.DiagnosisToolName,
				Arguments: "{}",
			},
		}},
		invalidArgs: map[int]string{0: rawInvalid},
	}
	executor := &performerFixBudgetExecutor{}

	answer, err := fp.execToolCall(
		context.Background(),
		pconfig.OptionsTypeCommander,
		7,
		0,
		result,
		&repeatingDetector{},
		executor,
		nil,
		nil,
		chain,
	)
	require.NoError(t, err)
	assert.Equal(t, "ok", answer)
	require.Equal(t, 1, executor.calls, "the malformed call must go to the fixer before the tool runs")
	require.Len(t, executor.args, 1)
	assert.JSONEq(t, fixed, string(executor.args[0]))
	assert.NotEqual(t, "{}", string(executor.args[0]), "the executor must never receive the empty-object placeholder")
	require.Equal(t, 1, prv.calls)

	prompt := prv.prompts[0]
	assert.Contains(t, prompt, `"root_cause":"opslab-broken 配置非法指令"`, "the fixer must receive the original malformed arguments")
	assert.Contains(t, prompt, "ops_logs")
	assert.Contains(t, prompt, `"source":"opslab-broken"`)
	assert.Contains(t, prompt, "unknown_directive_from_opslab", "the fixer must receive recent tool outputs")
	assert.Contains(t, prompt, "ops_containers")
}

func TestToolEvidenceFromChain_ReturnsRecentCallsWithinBudget(t *testing.T) {
	t.Parallel()

	var chain []llms.MessageContent
	for i := 1; i <= 8; i++ {
		callID := fmt.Sprintf("call_%d", i)
		chain = append(chain,
			llms.MessageContent{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{
				llms.ToolCall{ID: callID, Type: "function", FunctionCall: &llms.FunctionCall{
					Name:      tools.OpsLogsToolName,
					Arguments: fmt.Sprintf(`{"source":"svc-%d"}`, i),
				}},
			}},
			llms.MessageContent{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{
				llms.ToolCallResponse{ToolCallID: callID, Name: tools.OpsLogsToolName, Content: fmt.Sprintf("output-%d", i)},
			}},
		)
	}

	evidence := toolEvidenceFromChain(chain)
	assert.NotContains(t, evidence, "svc-1", "evidence must stay bounded to the most recent calls")
	assert.NotContains(t, evidence, "svc-2")
	assert.Contains(t, evidence, "svc-3")
	assert.Contains(t, evidence, "svc-8")
	assert.Contains(t, evidence, "output-8")
	assert.Contains(t, evidence, "arguments: {\"source\":\"svc-8\"}")
	assert.Less(t, strings.Index(evidence, "svc-3"), strings.Index(evidence, "svc-8"),
		"recent evidence must stay in chronological order")
	assert.LessOrEqual(t, utf8.RuneCountInString(evidence), toolEvidenceMaxTotalRunes)

	assert.Empty(t, toolEvidenceFromChain(nil))
}

func TestToolEvidenceFromChain_TruncatesWithoutBreakingUTF8(t *testing.T) {
	t.Parallel()

	got := truncateRunes("中文测试", 3)
	assert.Equal(t, "中文…", got)
	assert.True(t, utf8.ValidString(got))
	assert.Empty(t, truncateRunes("anything", 0))
}

type performerFlowToolcallQuerier struct {
	database.Querier

	calls       []database.Toolcall
	tasks       []database.Task
	subtasks    []database.Subtask
	err         error
	tasksErr    error
	subtasksErr error
}

func (q *performerFlowToolcallQuerier) GetFlowToolcalls(context.Context, int64) ([]database.Toolcall, error) {
	return q.calls, q.err
}

func (q *performerFlowToolcallQuerier) GetFlowTasks(context.Context, int64) ([]database.Task, error) {
	if q.tasksErr != nil {
		return nil, q.tasksErr
	}

	return q.tasks, q.err
}

func (q *performerFlowToolcallQuerier) GetFlowSubtasks(context.Context, int64) ([]database.Subtask, error) {
	if q.subtasksErr != nil {
		return nil, q.subtasksErr
	}

	return q.subtasks, q.err
}

func TestPerformer_ValidateEvidenceAgainstFlowToolUsage(t *testing.T) {
	t.Parallel()

	ev := func(query string) []tools.EvidenceItem {
		return []tools.EvidenceItem{{
			Source:    "logs",
			Query:     query,
			Timestamp: "2026-12-18T09:00:00Z",
			Excerpt:   "real output",
		}}
	}

	fp := newFlowProvider()
	fp.flowID = 42
	fp.db = &performerFlowToolcallQuerier{
		calls: []database.Toolcall{
			{Name: tools.OpsLogsToolName},
			{Name: tools.OpsExecToolName},
		},
		tasks: []database.Task{{ID: 42}},
	}

	require.NoError(t, fp.validateEvidenceAgainstFlowToolUsage(context.Background(), ev("ops_logs source=opslab-broken lines=200")))
	require.NoError(t, fp.validateEvidenceAgainstFlowToolUsage(context.Background(), ev("ops_exec command=file_read path=/tmp/diagnosis.json")))
	require.NoError(t, fp.validateEvidenceAgainstFlowToolUsage(context.Background(), ev("ops_logs source=opslab-broken（子任务 log_analyst 检索，ops_system 未启用）")))
	require.NoError(t, fp.validateEvidenceAgainstFlowToolUsage(context.Background(), ev("prom_query 不可用：本 flow 未提供该工具")))
	require.NoError(t, fp.validateEvidenceAgainstFlowToolUsage(context.Background(), ev("fact:42")))

	err := fp.validateEvidenceAgainstFlowToolUsage(context.Background(), ev("prom_query query=up"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "prom_query")
	assert.Contains(t, err.Error(), "从未调用过")

	fp.db = &performerFlowToolcallQuerier{err: errors.New("database temporarily unavailable")}
	require.NoError(t, fp.validateEvidenceAgainstFlowToolUsage(context.Background(), ev("prom_query query=up")),
		"a transient toolcall read failure must not block an otherwise valid conclusion")

	fp.db = &performerFlowToolcallQuerier{
		calls: []database.Toolcall{{Name: tools.OpsLogsToolName}},
		tasks: []database.Task{{ID: 42}},
	}
	err = fp.validateEvidenceAgainstFlowToolUsage(context.Background(), ev("fact:0"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "不存在的事实编号")
	assert.Contains(t, err.Error(), "subtask_list")

	fp.db = &performerFlowToolcallQuerier{
		calls: []database.Toolcall{{
			Name:      tools.OpsLogsToolName,
			Status:    database.ToolcallStatusFinished,
			Args:      json.RawMessage(`{"source":"sre-lab-t039-edge-a-l804"}`),
			Result:    "target-203 sre-lab-t039-edge-a-l804 logs",
			SubtaskID: sql.NullInt64{Int64: 934441, Valid: true},
		}},
		subtasks: []database.Subtask{{ID: 934441, AssignedRole: tools.TriageToolName}},
	}
	err = fp.validateEvidenceAgainstFlowToolUsage(context.Background(),
		ev("log_analyst（前序 934441 委派）读取 sre-lab-t039-{edge-a,edge-b,upstream}-l804 容器日志"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "triage")
	assert.Contains(t, err.Error(), "log_analyst")
	require.NoError(t, fp.validateEvidenceAgainstFlowToolUsage(context.Background(),
		ev("triage: ops_logs source=sre-lab-t039-edge-a-l804 lines=100")))

	fp.db = &performerFlowToolcallQuerier{
		calls:       []database.Toolcall{{Name: tools.OpsLogsToolName}},
		subtasksErr: errors.New("subtask read temporarily unavailable"),
	}
	require.NoError(t, fp.validateEvidenceAgainstFlowToolUsage(context.Background(),
		ev("log_analyst（前序 934441 委派）读取 sre-lab-t039-edge-a-l804 容器日志")),
		"a transient subtask read failure must not block an otherwise valid conclusion")

	fp.db = &performerFlowToolcallQuerier{
		calls: []database.Toolcall{{
			Name:   tools.OpsBaselineToolName,
			Status: database.ToolcallStatusFinished,
			Args:   json.RawMessage(`{"label":"incident-window-snapshot"}`),
			Result: `已采集基线 "incident-window-snapshot"（采样编号 base-1，目标 target-203，主机 debian）`,
		}},
	}
	err = fp.validateEvidenceAgainstFlowToolUsage(context.Background(), ev("ops_baseline label=before-change（base-1）"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "incident-window-snapshot")
	assert.Contains(t, err.Error(), "before-change")
	require.NoError(t, fp.validateEvidenceAgainstFlowToolUsage(context.Background(),
		ev("ops_baseline label=incident-window-snapshot（base-1）")))
}
