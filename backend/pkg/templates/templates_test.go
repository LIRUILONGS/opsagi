package templates

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every row also proves ValidatePattern accepts what the pattern generated.
func TestTemplates_GenerateFromPattern_ProducesWhatItsPatternDescribes(t *testing.T) {
	randomPart := regexp.MustCompile(`\{r:\d+:`)

	tests := []struct {
		name         string
		pattern      string
		functionName string
		wantRegex    string
		wantLen      int
	}{
		{"an anthropic tool id", "toolu_{r:24:b}", "", `^toolu_[0-9A-Za-z]{24}$`, 30},
		{"an anthropic tooluse id", "tooluse_{r:22:b}", "", `^tooluse_[0-9A-Za-z]{22}$`, 30},
		{"an anthropic bedrock id", "toolu_bdrk_{r:24:b}", "", `^toolu_bdrk_[0-9A-Za-z]{24}$`, 35},
		{"an openai call id", "call_{r:24:x}", "", `^call_[a-zA-Z0-9]{24}$`, 29},
		{"an openai call id with a numeric prefix", "call_{r:2:d}_{r:24:x}", "", `^call_\d{2}_[a-zA-Z0-9]{24}$`, 32},
		{"a chatgpt tool id", "chatcmpl-tool-{r:32:h}", "", `^chatcmpl-tool-[0-9a-f]{32}$`, 46},
		{"a gemini tool id", "tool_{r:20:l}_{r:15:x}", "", `^tool_[a-z]{20}_[a-zA-Z0-9]{15}$`, 41},
		{"a short random id", "{r:9:b}", "", `^[0-9A-Za-z]{9}$`, 9},
		{"only digits", "id-{r:10:d}", "", `^id-\d{10}$`, 13},
		{"only lowercase", "key_{r:16:l}", "", `^key_[a-z]{16}$`, 20},
		{"only uppercase", "KEY_{r:8:u}", "", `^KEY_[A-Z]{8}$`, 12},
		{"uppercase hex", "0x{r:16:H}", "", `^0x[0-9A-F]{16}$`, 18},
		{"an empty pattern", "", "", `^$`, 0},
		{"only a literal", "fixed_string", "", `^fixed_string$`, 12},
		{"several random parts", "{r:4:u}-{r:4:u}-{r:4:u}-{r:12:h}", "", `^[A-Z]{4}-[A-Z]{4}-[A-Z]{4}-[0-9a-f]{12}$`, 27},
		{"adjacent random parts", "{r:4:d}{r:4:l}{r:4:u}", "", `^\d{4}[a-z]{4}[A-Z]{4}$`, 12},
		{"a malformed placeholder stays literal", "{r:invalid}", "", `^\{r:invalid\}$`, 11},
		{"a function name and a digit", "{f}:{r:1:d}", "get_number", `^get_number:\d$`, 12},
		{"an empty function name falls back to function", "{f}:{r:1:d}", "", `^function:\d$`, 10},
		{"a function name and random hex", "{f}_{r:8:h}", "call_tool", `^call_tool_[0-9a-f]{8}$`, 18},
		{"only a function name", "{f}", "test_func", `^test_func$`, 9},
		{"a function name between literals", "prefix_{f}_suffix", "my_tool", `^prefix_my_tool_suffix$`, 21},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			re := regexp.MustCompile(tt.wantRegex)
			seen := map[string]bool{}
			samples := make([]PatternSample, 0, 10)
			for range 10 {
				got := GenerateFromPattern(tt.pattern, tt.functionName)
				assert.Len(t, got, tt.wantLen, "result %q", got)
				assert.Regexp(t, re, got)
				seen[got] = true
				samples = append(samples, PatternSample{Value: got, FunctionName: tt.functionName})
			}

			if randomPart.MatchString(tt.pattern) && tt.wantLen > 1 {
				assert.Greater(t, len(seen), 1, "every generated value is identical; the random parts are not random")
			}
			assert.NoError(t, ValidatePattern(tt.pattern, samples), "a generated value must satisfy its own pattern")
		})
	}
}

func TestTemplates_ValidatePattern_NamesWhereASampleDiverges(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		samples []PatternSample
		wantErr []string
	}{
		{
			name:    "valid anthropic ids",
			pattern: "toolu_{r:24:b}",
			samples: []PatternSample{{Value: "toolu_013wc5CxNCjWGN2rsAR82rJK"}, {Value: "toolu_9ZxY8WvU7tS6rQ5pO4nM3lK2"}},
		},
		{
			name:    "valid openai ids",
			pattern: "call_{r:24:x}",
			samples: []PatternSample{{Value: "call_Z8ofZnYOCeOnpu0h2auwOgeR"}, {Value: "call_aBc123XyZ456MnO789PqR012"}},
		},
		{
			name:    "a valid hex id",
			pattern: "chatcmpl-tool-{r:32:h}",
			samples: []PatternSample{{Value: "chatcmpl-tool-23c5c0da71854f9bbd8774f7d0113a69"}},
		},
		{
			name:    "valid mixed parts",
			pattern: "prefix_{r:4:d}_{r:8:l}_suffix",
			samples: []PatternSample{{Value: "prefix_1234_abcdefgh_suffix"}, {Value: "prefix_9876_zyxwvuts_suffix"}},
		},
		{name: "no samples", pattern: "toolu_{r:24:b}", samples: []PatternSample{}},
		{
			name:    "a sample too short",
			pattern: "toolu_{r:24:b}",
			samples: []PatternSample{{Value: "toolu_123"}},
			wantErr: []string{"incorrect length: expected 30, got 9"},
		},
		{
			name:    "a sample too long",
			pattern: "call_{r:24:x}",
			samples: []PatternSample{{Value: "call_Z8ofZnYOCeOnpu0h2auwOgeRXXXXX"}},
			wantErr: []string{"incorrect length"},
		},
		{
			name:    "a wrong prefix",
			pattern: "toolu_{r:24:b}",
			samples: []PatternSample{{Value: "wrong_013wc5CxNCjWGN2rsAR82rJK"}},
			wantErr: []string{"position 0", "expected 'toolu_'", "pattern mismatch"},
		},
		{
			name:    "a letter among digits",
			pattern: "id_{r:10:d}",
			samples: []PatternSample{{Value: "id_123abc7890"}},
			wantErr: []string{"position 6", "[0-9]", "got 'a'"},
		},
		{
			name:    "uppercase in lowercase hex",
			pattern: "hex_{r:8:h}",
			samples: []PatternSample{{Value: "hex_ABCD1234"}},
			wantErr: []string{"pattern mismatch"},
		},
		{
			name:    "lowercase among uppercase",
			pattern: "KEY_{r:8:u}",
			samples: []PatternSample{{Value: "KEY_ABCDefgh"}},
			wantErr: []string{"pattern mismatch"},
		},
		{
			name:    "one bad sample among good ones",
			pattern: "toolu_{r:24:b}",
			samples: []PatternSample{{Value: "toolu_013wc5CxNCjWGN2rsAR82rJK"}, {Value: "invalid_string"}},
			wantErr: []string{"incorrect length"},
		},
		{
			name:    "a literal-only pattern matched",
			pattern: "fixed_string",
			samples: []PatternSample{{Value: "fixed_string"}, {Value: "fixed_string"}},
		},
		{
			name:    "a literal-only pattern missed",
			pattern: "fixed_string",
			samples: []PatternSample{{Value: "wrong_string"}},
			wantErr: []string{"pattern mismatch"},
		},
		{name: "a zero-length random part", pattern: "prefix_{r:0:b}_suffix", samples: []PatternSample{{Value: "prefix__suffix"}}},
		{
			name:    "a valid multi-part id",
			pattern: "{r:4:u}-{r:4:u}-{r:4:u}-{r:12:h}",
			samples: []PatternSample{{Value: "ABCD-EFGH-IJKL-0123456789ab"}},
		},
		{
			name:    "a bad section in a multi-part id",
			pattern: "{r:4:u}-{r:4:u}-{r:4:u}-{r:12:h}",
			samples: []PatternSample{{Value: "ABCD-EfGH-IJKL-0123456789ab"}},
			wantErr: []string{"pattern mismatch"},
		},
		{
			name:    "each sample brings its own function name",
			pattern: "{f}:{r:1:d}",
			samples: []PatternSample{
				{Value: "get_number:0", FunctionName: "get_number"},
				{Value: "submit_pattern:5", FunctionName: "submit_pattern"},
			},
		},
		{
			name:    "a function name and hex",
			pattern: "{f}_{r:8:h}",
			samples: []PatternSample{{Value: "call_tool_abc12345", FunctionName: "call_tool"}},
		},
		{
			name:    "a sample carrying another function name",
			pattern: "{f}:{r:1:d}",
			samples: []PatternSample{{Value: "wrong_name:0", FunctionName: "get_number"}},
			wantErr: []string{"pattern mismatch"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePattern(tt.pattern, tt.samples)
			if len(tt.wantErr) == 0 {
				assert.NoError(t, err)
				return
			}
			for _, part := range tt.wantErr {
				assert.ErrorContains(t, err, part)
			}
		})
	}
}

// The assistant hands these names to the model, so a probe the deployment does
// not have must not show up in its tool list, and the sandbox must never be
// presented as a way to reach the target host.
func TestTemplates_RenderPrompt_AssistantDescribesTheProbesOnlyWhenATargetIsConfigured(t *testing.T) {
	prompts, err := GetDefaultPrompts()
	require.NoError(t, err)

	assistant := prompts.AgentsPrompts.Assistant.System.Template
	if !strings.Contains(assistant, "{{.OpsSystemToolName}}") {
		t.Fatal("the shipped assistant prompt no longer names the probes this test pins")
	}

	params := func(enabled bool, targets string) map[string]any {
		values := make(map[string]any, len(PromptVariables[PromptTypeAssistant]))
		for _, variable := range PromptVariables[PromptTypeAssistant] {
			values[variable] = "x"
		}
		values["OpsProbesEnabled"] = enabled
		values["OpsTargets"] = targets
		values["OpsSystemToolName"] = "<system>"
		values["OpsContainersToolName"] = "<containers>"
		values["OpsLogsToolName"] = "<logs>"
		values["OpsBaselineToolName"] = "<baseline>"
		values["OpsDiffToolName"] = "<diff>"
		values["OpsExecToolName"] = "<exec>"
		values["PromQueryToolName"] = "<prom>"
		values["PromQueryEnabled"] = false
		values["K8sGetToolName"] = "<k8s>"
		values["K8sGetEnabled"] = false
		values["RecordFindingToolName"] = "<finding>"

		return values
	}

	t.Run("a deployment with a target", func(t *testing.T) {
		rendered, err := RenderPrompt(string(PromptTypeAssistant), assistant, params(true, "`lab-host`"))
		require.NoError(t, err)

		for _, want := range []string{"<ops_probes>", "<system>", "<containers>", "<logs>", "<baseline>", "<diff>", "<exec>", "`lab-host`", "<finding>"} {
			assert.Contains(t, rendered, want)
		}
		assert.NotContains(t, rendered, "<prom>", "a metrics backend the deployment does not have")
		assert.NotContains(t, rendered, "<k8s>", "a cluster the deployment does not have")
		assert.NotContains(t, rendered, "out of reach")
	})

	t.Run("a deployment with a metrics backend and a cluster", func(t *testing.T) {
		values := params(true, "`lab-host`")
		values["PromQueryEnabled"] = true
		values["K8sGetEnabled"] = true

		rendered, err := RenderPrompt(string(PromptTypeAssistant), assistant, values)
		require.NoError(t, err)

		assert.Contains(t, rendered, "<prom>")
		assert.Contains(t, rendered, "<k8s>")
	})

	t.Run("a deployment without a target", func(t *testing.T) {
		rendered, err := RenderPrompt(string(PromptTypeAssistant), assistant, params(false, ""))
		require.NoError(t, err)

		assert.NotContains(t, rendered, "<ops_probes>")
		assert.NotContains(t, rendered, "<system>")
		assert.NotContains(t, rendered, "<exec>")
		assert.NotContains(t, rendered, "out of reach")
		assert.Contains(t, rendered, "<finding>", "the finding tool needs no probe and is offered on its own")
	})
}

// Rule 1 is the one line that says what the commander may change. It read
// "repairs are never yours to run" long after the write tool existed, and the
// model obeyed the sentence rather than the tool list.
func TestTemplates_RenderPrompt_CommanderStatesWhatItMayChangePerMode(t *testing.T) {
	prompts, err := GetDefaultPrompts()
	require.NoError(t, err)

	commander := prompts.AgentsPrompts.Commander.System.Template
	if !strings.Contains(commander, ".WritesEnabled") {
		t.Fatal("the shipped commander prompt no longer branches on WritesEnabled")
	}

	params := func(writes, ask, unattended bool) map[string]any {
		values := make(map[string]any, len(PromptVariables[PromptTypeCommander]))
		for _, variable := range PromptVariables[PromptTypeCommander] {
			values[variable] = "x"
		}
		values["WritesEnabled"] = writes
		values["OpsProbesEnabled"] = true
		values["PromQueryEnabled"] = false
		values["K8sGetEnabled"] = false
		values["TraceEnabled"] = false
		values["ApplyToolName"] = "<apply>"
		values["AskUserEnabled"] = ask
		values["Unattended"] = unattended
		values["AskToolName"] = "<ask>"
		values["OptimizationMode"] = false

		return values
	}

	noWrites := "修复动作永远不由你执行"

	t.Run("a flow without a lease may not repair", func(t *testing.T) {
		rendered, err := RenderPrompt(string(PromptTypeCommander), commander, params(false, true, false))
		require.NoError(t, err)

		assert.Contains(t, rendered, noWrites)
		assert.NotContains(t, rendered, "<apply>", "a write tool the flow does not have")
	})

	t.Run("an enforcing flow with an operator is told to check before retrying", func(t *testing.T) {
		rendered, err := RenderPrompt(string(PromptTypeCommander), commander, params(true, true, false))
		require.NoError(t, err)

		assert.NotContains(t, rendered, noWrites)
		assert.Contains(t, rendered, "<apply>")
		assert.Contains(t, rendered, "<ask>")
		assert.Contains(t, rendered, "审批编号")
	})

	t.Run("an unattended enforcing flow reports the request instead of retrying", func(t *testing.T) {
		rendered, err := RenderPrompt(string(PromptTypeCommander), commander, params(true, true, true))
		require.NoError(t, err)

		assert.NotContains(t, rendered, noWrites)
		assert.Contains(t, rendered, "没人会批准")
		assert.NotContains(t, rendered, "同一个问题不要问两遍")
	})
}

// The refiner decides what gets verified next, so a rule that forbids planning
// a write is what keeps an approved repair from ever being revisited.
func TestTemplates_RenderPrompt_RefinerPlansAWriteOnlyWhenOneIsWaiting(t *testing.T) {
	prompts, err := GetDefaultPrompts()
	require.NoError(t, err)

	refiner := prompts.AgentsPrompts.Refiner.System.Template

	params := func(writes bool) map[string]any {
		values := make(map[string]any, len(PromptVariables[PromptTypeRefiner]))
		for _, variable := range PromptVariables[PromptTypeRefiner] {
			values[variable] = "x"
		}
		values["WritesEnabled"] = writes
		values["OpsProbesEnabled"] = true
		values["PromQueryEnabled"] = false
		values["K8sGetEnabled"] = false
		values["TraceEnabled"] = false
		values["ApplyToolName"] = "<apply>"
		values["N"] = 3

		return values
	}

	t.Run("a flow without a lease may not plan a write", func(t *testing.T) {
		rendered, err := RenderPrompt(string(PromptTypeRefiner), refiner, params(false))
		require.NoError(t, err)

		assert.Contains(t, rendered, "禁止规划写操作")
		assert.NotContains(t, rendered, "<apply>")
	})

	t.Run("an enforcing flow plans an approved repair", func(t *testing.T) {
		rendered, err := RenderPrompt(string(PromptTypeRefiner), refiner, params(true))
		require.NoError(t, err)

		assert.NotContains(t, rendered, "禁止规划写操作")
		assert.Contains(t, rendered, "<apply>")
		assert.Contains(t, rendered, "审批编号")
		assert.Contains(t, rendered, "变更结论")
	})
}

// A plan without a commander closure ends in a pile of evidence and no
// diagnosis or optimization result. The generator and refiner are the only
// places that can keep that step in the plan.
func TestTemplates_RenderPrompt_PlansKeepACommanderClosure(t *testing.T) {
	prompts, err := GetDefaultPrompts()
	require.NoError(t, err)

	values := func(promptType PromptType) map[string]any {
		params := make(map[string]any, len(PromptVariables[promptType]))
		for _, variable := range PromptVariables[promptType] {
			params[variable] = "x"
		}
		params["N"] = 5
		params["OpsProbesEnabled"] = true
		params["PromQueryEnabled"] = true
		params["K8sGetEnabled"] = true
		params["TraceEnabled"] = true
		params["WritesEnabled"] = false

		return params
	}

	t.Run("the generator ends every non-empty plan with a commander closure", func(t *testing.T) {
		rendered, err := RenderPrompt(string(PromptTypeGenerator), prompts.AgentsPrompts.Generator.System.Template, values(PromptTypeGenerator))
		require.NoError(t, err)

		for _, want := range []string{
			"非空计划的最后一条必须是 `assigned_to=commander` 的收口子任务",
			"`optimization_result`",
			"每一条的 `mode` 必须全部写成 `optimization`",
		} {
			assert.Contains(t, rendered, want)
		}
	})

	t.Run("the refiner keeps or restores the commander closure", func(t *testing.T) {
		rendered, err := RenderPrompt(string(PromptTypeRefiner), prompts.AgentsPrompts.Refiner.System.Template, values(PromptTypeRefiner))
		require.NoError(t, err)

		for _, want := range []string{
			"commander 收口必须保留在计划最后",
			"不得 `remove`",
			"必须 `add` 一条 `assigned_to=commander` 的收口子任务",
			"`optimization_result`",
			"`reorder`",
			"`after_id`",
		} {
			assert.Contains(t, rendered, want)
		}
	})
}

// Commander-only tools such as ops_sandbox were described in the planner
// prompts as if analysts could run them. That forced auto-reassignment or
// dropped evidence steps. The prompts must keep them with commander.
func TestTemplates_RenderPrompt_CommanderOnlyToolsStayWithCommander(t *testing.T) {
	prompts, err := GetDefaultPrompts()
	require.NoError(t, err)

	commanderTools := []string{
		"ops_sandbox", "ops_trace", "ops_baseline", "ops_diff", "ops_watch",
	}
	planValues := map[string]any{
		"Task":              map[string]any{"Input": "主机 CPU 抖动"},
		"Tasks":             []any{},
		"Subtasks":          []any{},
		"PlannedSubtasks":   []any{},
		"CompletedSubtasks": []any{},
		"ExecutionState":    "",
		"ExecutionLogs":     "",
		"OpsProbesEnabled":  true,
		"PromQueryEnabled":  false,
		"K8sGetEnabled":     false,
		"TraceEnabled":      true,
		"WritesEnabled":     false,
	}
	systemValues := func(promptType PromptType) map[string]any {
		values := make(map[string]any, len(PromptVariables[promptType]))
		for _, variable := range PromptVariables[promptType] {
			values[variable] = "x"
		}
		values["WritesEnabled"] = false
		values["OpsProbesEnabled"] = true
		values["PromQueryEnabled"] = false
		values["K8sGetEnabled"] = false
		values["TraceEnabled"] = true
		values["N"] = 5

		return values
	}

	tests := []struct {
		name        string
		promptName  string
		template    string
		values      map[string]any
		wantPhrases []string
	}{
		{
			name:       "generator human prompt",
			promptName: string(PromptTypeSubtasksGenerator),
			template:   prompts.AgentsPrompts.Generator.Human.Template,
			values:     planValues,
			wantPhrases: []string{
				"commander-only", "不得派给任何分析师", "assigned_to=commander", "合并进",
			},
		},
		{
			name:       "refiner human prompt",
			promptName: string(PromptTypeSubtasksRefiner),
			template:   prompts.AgentsPrompts.Refiner.Human.Template,
			values:     planValues,
			wantPhrases: []string{
				"commander-only", "不得派给任何分析师", "assigned_to=commander", "合并进",
			},
		},
		{
			name:       "generator system prompt",
			promptName: string(PromptTypeGenerator),
			template:   prompts.AgentsPrompts.Generator.System.Template,
			values:     systemValues(PromptTypeGenerator),
			wantPhrases: []string{
				"commander-only", "不能派给分析师", "assigned_to=commander", "ops_sandbox",
			},
		},
		{
			name:       "refiner system prompt",
			promptName: string(PromptTypeRefiner),
			template:   prompts.AgentsPrompts.Refiner.System.Template,
			values:     systemValues(PromptTypeRefiner),
			wantPhrases: []string{
				"commander-only", "只能由 `assigned_to=commander` 使用", "不要新增第二条 commander",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := RenderPrompt(tc.promptName, tc.template, tc.values)
			require.NoError(t, err)

			for _, toolName := range commanderTools {
				assert.Contains(t, rendered, toolName, "the prompt must name %s as commander-only", toolName)
			}
			for _, phrase := range tc.wantPhrases {
				assert.Contains(t, rendered, phrase)
			}
		})
	}
}

// The commander fabricated base-1/base-2 when the task had no baseline sample.
// The prompt must make "missing baseline" a valid answer and forbid invented ids.
func TestTemplates_RenderPrompt_CommanderAnchorsOpsDiffToRealSamples(t *testing.T) {
	prompts, err := GetDefaultPrompts()
	require.NoError(t, err)

	values := make(map[string]any, len(PromptVariables[PromptTypeCommander]))
	for _, variable := range PromptVariables[PromptTypeCommander] {
		values[variable] = "x"
	}
	values["WritesEnabled"] = false
	values["OpsProbesEnabled"] = true
	values["PromQueryEnabled"] = false
	values["K8sGetEnabled"] = false
	values["TraceEnabled"] = false
	values["AskUserEnabled"] = false
	values["Unattended"] = false
	values["OptimizationMode"] = false

	rendered, err := RenderPrompt(string(PromptTypeCommander), prompts.AgentsPrompts.Commander.System.Template, values)
	require.NoError(t, err)

	for _, want := range []string{
		"ops_diff 的 before / after 只能使用本 flow 的 ops_baseline 实际返回的采样编号",
		"没有采样就写「缺基线」",
		"不得编造 base-1 / base-2 这类编号",
	} {
		assert.Contains(t, rendered, want)
	}
}

func commanderAvailabilityValues(ops, prom, k8s, trace, writes bool) map[string]any {
	values := make(map[string]any, len(PromptVariables[PromptTypeCommander]))
	for _, variable := range PromptVariables[PromptTypeCommander] {
		values[variable] = "x"
	}
	values["OpsProbesEnabled"] = ops
	values["PromQueryEnabled"] = prom
	values["K8sGetEnabled"] = k8s
	values["TraceEnabled"] = trace
	values["WritesEnabled"] = writes
	values["AskUserEnabled"] = false
	values["Unattended"] = false
	values["OptimizationMode"] = false
	values["ApplyToolName"] = "ops_apply"
	values["TraceToolName"] = "ops_trace"
	values["WatchToolName"] = "ops_watch"
	values["SandboxToolName"] = "ops_sandbox"
	values["AskToolName"] = "ask_user"
	values["ExecutionContext"] = ""
	values["Lang"] = "zh"

	return values
}

// The executor trims absent probes before the model sees the tool list. The
// commander prompt must not advertise the trimmed names and spend turns on
// calls that can only fail.
func TestTemplates_RenderPrompt_CommanderShowsOnlyConfiguredProbes(t *testing.T) {
	prompts, err := GetDefaultPrompts()
	require.NoError(t, err)
	commander := prompts.AgentsPrompts.Commander.System.Template

	render := func(t *testing.T, ops, prom, k8s, trace, writes bool) string {
		t.Helper()

		rendered, err := RenderPrompt(
			string(PromptTypeCommander), commander,
			commanderAvailabilityValues(ops, prom, k8s, trace, writes),
		)
		require.NoError(t, err)

		return rendered
	}

	allProbes := []string{
		"ops_containers", "ops_logs", "ops_system", "ops_baseline", "ops_diff",
		"ops_exec", "ops_sandbox", "ops_watch", "ops_trace", "ops_apply",
		"prom_query", "k8s_get",
	}

	t.Run("an unconfigured flow lists no unavailable probe", func(t *testing.T) {
		rendered := render(t, false, false, false, false, false)

		for _, hidden := range allProbes {
			assert.NotContains(t, rendered, hidden)
		}
		assert.Contains(t, rendered, "缺口")
	})

	t.Run("a fully configured flow lists every probe", func(t *testing.T) {
		rendered := render(t, true, true, true, true, true)

		for _, shown := range allProbes {
			assert.Contains(t, rendered, shown)
		}
	})

	t.Run("bypass probes do not depend on host probes", func(t *testing.T) {
		promOnly := render(t, false, true, false, false, false)
		assert.Contains(t, promOnly, "prom_query")
		assert.NotContains(t, promOnly, "k8s_get")
		assert.NotContains(t, promOnly, "ops_containers")
		assert.NotContains(t, promOnly, "ops_sandbox")
		assert.NotContains(t, promOnly, "ops_trace")
		assert.NotContains(t, promOnly, "ops_apply")

		k8sOnly := render(t, false, false, true, false, false)
		assert.Contains(t, k8sOnly, "k8s_get")
		assert.NotContains(t, k8sOnly, "prom_query")
		assert.NotContains(t, k8sOnly, "ops_logs")
	})

	t.Run("trace is listed only when kernel tracing is enabled", func(t *testing.T) {
		withoutTrace := render(t, true, false, false, false, false)
		assert.Contains(t, withoutTrace, "ops_containers")
		assert.Contains(t, withoutTrace, "ops_sandbox")
		assert.NotContains(t, withoutTrace, "ops_trace")
		assert.Contains(t, withoutTrace, "没开内核追踪")
		assert.NotContains(t, withoutTrace, "ops_apply")

		withTrace := render(t, true, false, false, true, false)
		assert.Contains(t, withTrace, "ops_trace")
	})
}

func plannerTemplateValues(promptType PromptType) map[string]any {
	values := make(map[string]any, len(PromptVariables[promptType]))
	for _, variable := range PromptVariables[promptType] {
		values[variable] = "x"
	}
	values["Task"] = map[string]any{"Input": "主机 CPU 抖动"}
	values["Tasks"] = []any{}
	values["Subtasks"] = []any{}
	values["PlannedSubtasks"] = []any{}
	values["CompletedSubtasks"] = []any{}
	values["ExecutionState"] = ""
	values["ExecutionLogs"] = ""
	values["N"] = 5
	values["Lang"] = "zh"
	values["SubtaskListToolName"] = "subtask_list"
	values["SubtaskPatchToolName"] = "subtask_patch"
	values["ApplyToolName"] = "ops_apply"
	values["ToolPlaceholder"] = ""

	return values
}

// Planners choose which roles and commander-only tools to use. Their prompts
// must branch on the same availability the executor uses, not invite work that
// can never run.
func TestTemplates_RenderPrompt_PlannerGuidesOnlyConfiguredTools(t *testing.T) {
	prompts, err := GetDefaultPrompts()
	require.NoError(t, err)

	planPrompts := []struct {
		name       string
		promptType PromptType
		promptName string
		template   string
	}{
		{"generator system", PromptTypeGenerator, string(PromptTypeGenerator), prompts.AgentsPrompts.Generator.System.Template},
		{"generator human", PromptTypeSubtasksGenerator, string(PromptTypeSubtasksGenerator), prompts.AgentsPrompts.Generator.Human.Template},
		{"refiner system", PromptTypeRefiner, string(PromptTypeRefiner), prompts.AgentsPrompts.Refiner.System.Template},
		{"refiner human", PromptTypeSubtasksRefiner, string(PromptTypeSubtasksRefiner), prompts.AgentsPrompts.Refiner.Human.Template},
	}
	optionalTools := []string{
		"prom_query", "k8s_get", "ops_trace", "ops_apply",
		"ops_sandbox", "ops_baseline", "ops_diff", "ops_watch",
	}

	for _, tc := range planPrompts {
		t.Run(tc.name, func(t *testing.T) {
			disabled := plannerTemplateValues(tc.promptType)
			for _, key := range []string{"OpsProbesEnabled", "PromQueryEnabled", "K8sGetEnabled", "TraceEnabled", "WritesEnabled"} {
				disabled[key] = false
			}
			rendered, err := RenderPrompt(tc.promptName, tc.template, disabled)
			require.NoError(t, err)
			for _, hidden := range optionalTools {
				assert.NotContains(t, rendered, hidden)
			}
			assert.Contains(t, rendered, "未配置")
			assert.Contains(t, rendered, "缺口")

			enabled := plannerTemplateValues(tc.promptType)
			for _, key := range []string{"OpsProbesEnabled", "PromQueryEnabled", "K8sGetEnabled", "TraceEnabled", "WritesEnabled"} {
				enabled[key] = true
			}
			rendered, err = RenderPrompt(tc.promptName, tc.template, enabled)
			require.NoError(t, err)
			for _, shown := range []string{"prom_query", "k8s_get", "ops_trace", "ops_apply", "ops_sandbox", "ops_baseline"} {
				assert.Contains(t, rendered, shown)
			}
		})
	}
}

func TestTemplates_RenderPrompt_AnalystsDeferToTheirActualToolList(t *testing.T) {
	prompts, err := GetDefaultPrompts()
	require.NoError(t, err)

	tests := []struct {
		name     string
		template string
		guarded  []string
	}{
		{"triage", prompts.AgentsPrompts.Triage.System.Template, []string{"k8s_get"}},
		{"log_analyst", prompts.AgentsPrompts.LogAnalyst.System.Template, []string{"ops_logs", "k8s_get"}},
		{"metrics_analyst", prompts.AgentsPrompts.MetricsAnalyst.System.Template, []string{"prom_query", "k8s_get"}},
		{"change_analyst", prompts.AgentsPrompts.ChangeAnalyst.System.Template, []string{"k8s_get"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := RenderPrompt(tc.name, tc.template, map[string]any{"Lang": "zh"})
			require.NoError(t, err)
			assert.Contains(t, rendered, "只调用你工具表中实际存在的工具")
			assert.Contains(t, rendered, "一律不要调用")

			for _, line := range strings.Split(rendered, "\n") {
				for _, probe := range tc.guarded {
					if !strings.Contains(line, probe) {
						continue
					}
					assert.Contains(t, line, "工具表", "line naming %s must defer to the registered tool list", probe)
					assert.True(t,
						strings.Contains(line, "不要调用") || strings.Contains(line, "不要写进"),
						"line naming %s must explicitly disable an absent tool: %s", probe, line)
				}
			}
		})
	}
}
