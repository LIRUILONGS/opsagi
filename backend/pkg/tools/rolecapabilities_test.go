package tools

import (
	"reflect"
	"strings"
	"testing"

	"github.com/invopop/jsonschema"
)

func TestRoleCapabilities_AnalystToolsetsComeFromTheMatrix(t *testing.T) {
	for role, toolset := range analystToolset {
		if !reflect.DeepEqual(toolset, RoleToolset(role)) {
			t.Errorf("%s toolset = %v, want %v", role, toolset, RoleToolset(role))
		}
		if len(toolset) == 0 {
			t.Errorf("%s has no tools", role)
		}
	}

	for _, role := range []string{TriageToolName, LogAnalystToolName, MetricsAnalystToolName, ChangeAnalystToolName} {
		if _, ok := roleCapabilities[role]; !ok {
			t.Errorf("role %q is missing from the matrix", role)
		}
	}
}

func TestRoleCapabilities_PlannerSchemaUsesTheMatrixRoles(t *testing.T) {
	definition, ok := registryDefinitions[SubtaskListToolName]
	if !ok {
		t.Fatal("subtask_list definition is missing")
	}
	schema, ok := definition.Parameters.(*jsonschema.Schema)
	if !ok || schema.Properties == nil {
		t.Fatal("subtask_list has no object schema")
	}
	subtasks, ok := schema.Properties.Get("subtasks")
	if !ok || subtasks.Items == nil || subtasks.Items.Properties == nil {
		t.Fatal("subtasks schema is missing")
	}
	assigned, ok := subtasks.Items.Properties.Get("assigned_to")
	if !ok {
		t.Fatal("assigned_to schema is missing")
	}

	got := make([]string, 0, len(assigned.Enum))
	for _, value := range assigned.Enum {
		got = append(got, value.(string))
	}
	if !reflect.DeepEqual(got, RoleNames()) {
		t.Fatalf("assigned_to enum = %v, want %v", got, RoleNames())
	}
	foundRequired := false
	for _, field := range subtasks.Items.Required {
		if field == "assigned_to" {
			foundRequired = true
			break
		}
	}
	if !foundRequired {
		t.Fatal("assigned_to must be required so the planner cannot silently plan an all-commander chain")
	}
	if !strings.Contains(assigned.Description, "必填") || strings.Contains(assigned.Description, "留空表示交给主 agent") {
		t.Errorf("assigned_to description still suggests that an omitted owner is acceptable: %q", assigned.Description)
	}
	if !strings.Contains(definition.Description, "RoleCapabilities") {
		t.Error("the planner tool description does not mention its source")
	}
	if !strings.Contains(definition.Description, "commander-only") ||
		!strings.Contains(definition.Description, OpsSandboxToolName) {
		t.Errorf("the planner tool description does not surface commander-only capabilities: %q", definition.Description)
	}
}

func TestRoleCapabilities_SubtaskPatchUsesTheMatrixRoles(t *testing.T) {
	for _, toolName := range []string{SubtaskPatchToolName, PatchFlowSubtasksToolName} {
		definition, ok := registryDefinitions[toolName]
		if !ok {
			t.Fatalf("%s definition is missing", toolName)
		}
		schema, ok := definition.Parameters.(*jsonschema.Schema)
		if !ok || schema.Properties == nil {
			t.Fatalf("%s has no object schema", toolName)
		}
		operations, ok := schema.Properties.Get("operations")
		if !ok || operations.Items == nil || operations.Items.Properties == nil {
			t.Fatalf("%s operations schema is missing", toolName)
		}
		assigned, ok := operations.Items.Properties.Get("assigned_to")
		if !ok {
			t.Fatalf("%s assigned_to schema is missing", toolName)
		}

		got := make([]string, 0, len(assigned.Enum))
		for _, value := range assigned.Enum {
			got = append(got, value.(string))
		}
		if !reflect.DeepEqual(got, RoleNames()) {
			t.Fatalf("%s assigned_to enum = %v, want %v", toolName, got, RoleNames())
		}
		if !strings.Contains(assigned.Description, "add") || !strings.Contains(assigned.Description, "modify") {
			t.Errorf("%s assigned_to description does not explain add/modify semantics: %q", toolName, assigned.Description)
		}
		if !strings.Contains(definition.Description, "角色能力矩阵（RoleCapabilities 生成）") ||
			!strings.Contains(definition.Description, "commander-only evidence tools") {
			t.Errorf("%s description does not include the role capability matrix: %q", toolName, definition.Description)
		}
	}
}

func TestRoleCapabilities_RequireRoleRejectsMissingAndUnknownOwners(t *testing.T) {
	got, err := RequireRole("  log_analyst  ")
	if err != nil || got != LogAnalystToolName {
		t.Fatalf("RequireRole(log_analyst) = %q, %v", got, err)
	}

	for _, role := range []string{"", "   ", "wizard"} {
		if _, err := RequireRole(role); err == nil || !strings.Contains(err.Error(), "assigned_role") {
			t.Errorf("RequireRole(%q) = %v, want an assigned_role refusal", role, err)
		}
	}
}

func TestRoleCapabilities_CommanderOnlyToolsStayCommanderOnly(t *testing.T) {
	commanderOnly := CommanderOnlyTools()
	for _, tool := range []string{
		OpsBaselineToolName, OpsDiffToolName, OpsWatchToolName,
		OpsSandboxToolName, OpsTraceToolName, OpsApplyToolName,
	} {
		if !containsString(commanderOnly, tool) {
			t.Errorf("commander-only tools = %v, missing %s", commanderOnly, tool)
		}
	}
	for _, role := range []string{TriageToolName, LogAnalystToolName, MetricsAnalystToolName, ChangeAnalystToolName} {
		for _, tool := range RoleToolset(role) {
			if containsString(commanderOnly, tool) {
				t.Errorf("%s was granted commander-only tool %s", role, tool)
			}
		}
	}

	evidenceOnly := CommanderOnlyEvidenceTools()
	for _, tool := range []string{
		OpsBaselineToolName, OpsDiffToolName, OpsWatchToolName, OpsSandboxToolName, OpsTraceToolName,
	} {
		if !containsString(evidenceOnly, tool) {
			t.Errorf("commander-only evidence tools = %v, missing %s", evidenceOnly, tool)
		}
	}
	if containsString(evidenceOnly, OpsApplyToolName) || containsString(evidenceOnly, TriageToolName) {
		t.Errorf("commander-only evidence tools include a non-evidence tool: %v", evidenceOnly)
	}

	prompt := RoleMatrixPrompt()
	for _, want := range []string{"commander-only", "assigned_to=commander", OpsSandboxToolName, OpsTraceToolName} {
		if !strings.Contains(prompt, want) {
			t.Errorf("RoleMatrixPrompt() does not contain %q:\n%s", want, prompt)
		}
	}
}

func TestRoleCapabilities_AutoReassignMovesToAFallbackThatHasTheTool(t *testing.T) {
	info := SubtaskInfo{
		Mode:        PlanModeDiagnosis,
		Title:       "lock contention",
		Description: "use ops_exec to query pg_locks and pg_stat_activity for a waiting session",
		AssignedTo:  LogAnalystToolName,
	}

	if !autoReassignSubtask(&info) {
		t.Fatal("a role missing ops_exec was not reassigned")
	}
	if info.AssignedTo != TriageToolName {
		t.Fatalf("assigned_to = %q, want %q", info.AssignedTo, TriageToolName)
	}
	if !strings.Contains(info.Description, AutoReassignNotePrefix) || !strings.Contains(info.Description, OpsExecToolName) {
		t.Fatalf("the reassignment reason is not recorded: %q", info.Description)
	}
}

func TestRoleCapabilities_AutoReassignCoversEveryNamedTool(t *testing.T) {
	info := SubtaskInfo{
		Mode:        PlanModeDiagnosis,
		Title:       "cross-face check",
		Description: "use prom_query for the metric and call ops_logs for the matching error",
		AssignedTo:  MetricsAnalystToolName,
	}

	if !autoReassignSubtask(&info) {
		t.Fatal("a role missing one of two named tools was not reassigned")
	}
	if info.AssignedTo != CommanderRoleName {
		t.Fatalf("assigned_to = %q, want %q so both tools are covered", info.AssignedTo, CommanderRoleName)
	}
}

func TestRoleCapabilities_AutoReassignIgnoresBackgroundExclusionAndOtherRoleAdvice(t *testing.T) {
	tests := []struct {
		name        string
		assignedTo  string
		description string
		signal      string
	}{
		{
			name:       "908666-like background evidence is not a required tool",
			assignedTo: LogAnalystToolName,
			description: "背景证据：pg_stat_activity 显示数据库存在活跃会话，可佐证连接池是否耗尽。" +
				"排除条件：不要使用 ops_exec 直接查询，也不要因为 pg_locks 出现在背景里就升级成值班指挥。",
			signal: "pg_stat_activity 中 state='active' 的会话数持续高于阈值",
		},
		{
			name:       "908619-like exclusion hands off to another role",
			assignedTo: MetricsAnalystToolName,
			description: "背景：pg_stat_activity 与 pg_locks 只是已有线索，不应在本子任务重复取证。" +
				"排除条件：若未命中，转由 change_analyst 用 ops_exec 复核；也可让 triage 使用 ops_exec 检查活跃会话。",
			signal: "若日志中出现 lock timeout 则转由 log_analyst 用 ops_logs 复查",
		},
		{
			name:       "English background and negation do not trigger reassignment",
			assignedTo: LogAnalystToolName,
			description: "Background: pg_stat_activity and pg_locks are cited only as evidence. " +
				"Do not use ops_exec here. Otherwise change_analyst should run ops_exec.",
			signal: "Expected signal: ops_exec would show a waiting session",
		},
		{
			name:        "an execution verb inside expected_signal is still observation only",
			assignedTo:  LogAnalystToolName,
			description: "验证连接池是否耗尽。",
			signal:      "使用 ops_exec 查询 pg_stat_activity，应看到 active 会话数升高",
		},
		{
			name:        "a bare pg_stat_activity mention has no execution instruction",
			assignedTo:  LogAnalystToolName,
			description: "pg_stat_activity 的活跃会话数升高可以佐证连接池耗尽。",
			signal:      "pg_stat_activity 活跃会话数 > 100",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info := SubtaskInfo{
				Mode:           PlanModeDiagnosis,
				Title:          tc.name,
				Description:    tc.description,
				ExpectedSignal: tc.signal,
				AssignedTo:     tc.assignedTo,
			}

			if autoReassignSubtask(&info) {
				t.Fatalf("background or exclusion text reassigned the subtask to %q: %q", info.AssignedTo, info.Description)
			}
			if info.AssignedTo != tc.assignedTo {
				t.Fatalf("assigned_to = %q, want %q", info.AssignedTo, tc.assignedTo)
			}
			if strings.Contains(info.Description, AutoReassignNotePrefix) {
				t.Fatalf("unchanged subtask received a reassignment note: %q", info.Description)
			}
		})
	}
}

func TestRoleCapabilities_AutoReassignIgnoresCitedToolMentionsAndNonRequirements(t *testing.T) {
	for _, tc := range []struct {
		name        string
		assignedTo  string
		description string
	}{
		{
			name:        "a commander-only tool in background evidence stays with the analyst",
			assignedTo:  LogAnalystToolName,
			description: "背景证据：ops_sandbox 的历史结果只作参考，不要重新执行。",
		},
		{
			name:        "a tool name inside a noun phrase is not an instruction verb",
			assignedTo:  LogAnalystToolName,
			description: "检查 ops_exec 调用记录中的错误，应与日志中的超时对应。",
		},
		{
			name:        "a structured field explicitly marked as background is not a requirement",
			assignedTo:  LogAnalystToolName,
			description: "验证连接池。\ntools: ops_exec（仅作背景参考）",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := SubtaskInfo{
				Mode:        PlanModeDiagnosis,
				Title:       tc.name,
				Description: tc.description,
				AssignedTo:  tc.assignedTo,
			}

			if autoReassignSubtask(&info) {
				t.Fatalf("a cited or non-required tool reassigned the subtask to %q: %q", info.AssignedTo, info.Description)
			}
			if info.AssignedTo != tc.assignedTo {
				t.Fatalf("assigned_to = %q, want %q", info.AssignedTo, tc.assignedTo)
			}
		})
	}
}

func TestRoleCapabilities_AutoReassignEscalatesAnExplicitCommanderOnlyRequirement(t *testing.T) {
	info := SubtaskInfo{
		Mode:        PlanModeDiagnosis,
		Title:       "kernel evidence",
		Description: "使用 ops_sandbox 检查内核版本、PSI 压力与 perf_event_paranoid。",
		AssignedTo:  LogAnalystToolName,
	}

	if !autoReassignSubtask(&info) {
		t.Fatal("an analyst explicitly required to run ops_sandbox was not reassigned")
	}
	if info.AssignedTo != CommanderRoleName {
		t.Fatalf("assigned_to = %q, want commander because ops_sandbox is commander-only", info.AssignedTo)
	}
	if !strings.Contains(info.Description, AutoReassignNotePrefix) || !strings.Contains(info.Description, OpsSandboxToolName) {
		t.Fatalf("the reassignment reason is not recorded: %q", info.Description)
	}
}

func TestRoleCapabilities_AutoReassignRecognizesExplicitInstructionsAndStructuredFields(t *testing.T) {
	tests := []struct {
		name        string
		assignedTo  string
		description string
		want        string
	}{
		{
			name:        "Chinese explicit instruction",
			assignedTo:  LogAnalystToolName,
			description: "使用 ops_exec 查询 pg_locks 是否出现等待会话。",
			want:        TriageToolName,
		},
		{
			name:        "English explicit instruction",
			assignedTo:  LogAnalystToolName,
			description: "Use ops_exec to query pg_locks for a waiting session.",
			want:        TriageToolName,
		},
		{
			name:        "an instruction that references prior evidence is still an instruction",
			assignedTo:  LogAnalystToolName,
			description: "根据已有证据使用 ops_exec 查询 pg_locks 是否仍有等待会话。",
			want:        TriageToolName,
		},
		{
			name:        "explicit query of a tool marker maps to its executor",
			assignedTo:  LogAnalystToolName,
			description: "查询 pg_stat_activity 中持续活跃的会话。",
			want:        TriageToolName,
		},
		{
			name:        "structured required_tools field",
			assignedTo:  LogAnalystToolName,
			description: "验证锁竞争。\nrequired_tools: ops_exec",
			want:        TriageToolName,
		},
		{
			name:        "structured Chinese field with multiple tools",
			assignedTo:  MetricsAnalystToolName,
			description: "验证指标与日志是否对应。\n所需工具：prom_query、ops_logs",
			want:        CommanderRoleName,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info := SubtaskInfo{
				Mode:        PlanModeDiagnosis,
				Title:       tc.name,
				Description: tc.description,
				AssignedTo:  tc.assignedTo,
			}

			if !autoReassignSubtask(&info) {
				t.Fatalf("explicit tool requirement was not reassigned: %q", tc.description)
			}
			if info.AssignedTo != tc.want {
				t.Fatalf("assigned_to = %q, want %q", info.AssignedTo, tc.want)
			}
		})
	}
}

func TestRoleCapabilities_AutoReassignPrefersSpecialistsBeforeCommander(t *testing.T) {
	info := SubtaskInfo{
		Mode:        PlanModeDiagnosis,
		Title:       "prometheus metric",
		Description: "使用 prom_query 查询连接池指标。",
		AssignedTo:  LogAnalystToolName,
	}

	if !autoReassignSubtask(&info) {
		t.Fatal("a log analyst explicitly asked for prom_query was not reassigned")
	}
	if info.AssignedTo != MetricsAnalystToolName {
		t.Fatalf("assigned_to = %q, want the specialist %q rather than commander", info.AssignedTo, MetricsAnalystToolName)
	}
}

func TestRoleCapabilities_AutoReassignEscalatesOnlyWhenNoAnalystCoversAllTools(t *testing.T) {
	info := SubtaskInfo{
		Mode:        PlanModeDiagnosis,
		Title:       "lock plus metric",
		Description: "使用 ops_exec 查询 pg_locks，并用 prom_query 查询锁等待指标。",
		AssignedTo:  LogAnalystToolName,
	}

	if !autoReassignSubtask(&info) {
		t.Fatal("a task requiring two specialist tools was not reassigned")
	}
	if info.AssignedTo != CommanderRoleName {
		t.Fatalf("assigned_to = %q, want commander because no analyst covers both tools", info.AssignedTo)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}

	return false
}

func TestRoleGuard_RefusesToolsOutsideTheRoleMatrix(t *testing.T) {
	guard, err := NewRoleGuard(LogAnalystToolName)
	if err != nil {
		t.Fatalf("NewRoleGuard: %v", err)
	}
	if guard.Allows(OpsExecToolName) {
		t.Error("log_analyst was allowed ops_exec")
	}
	if err := guard.Check(OpsExecToolName); err == nil || !strings.Contains(err.Error(), "工具表里没有") {
		t.Fatalf("Check(ops_exec) = %v, want a role refusal", err)
	}
	if !guard.Allows(OpsLogsToolName) {
		t.Error("log_analyst lost ops_logs")
	}
	if !guard.Allows(LogFindingToolName) {
		t.Error("log_analyst lost its own exit")
	}
	if guard.AllowsEvidenceSource("metrics") {
		t.Error("log_analyst was allowed metrics evidence")
	}
}

func TestRoleGuard_AllowsEitherCommanderExit(t *testing.T) {
	guard, err := NewRoleGuard(CommanderRoleName)
	if err != nil {
		t.Fatalf("NewRoleGuard: %v", err)
	}
	if !guard.Allows(DiagnosisToolName) || !guard.Allows(OptimizationResultToolName) {
		t.Fatal("commander cannot reach one of its exits")
	}
}

func TestRoleMatrixHash_IsStable(t *testing.T) {
	first := RoleMatrixHash()
	second := RoleMatrixHash()
	if first == "" || first != second {
		t.Fatalf("RoleMatrixHash = %q then %q, want the same non-empty value", first, second)
	}
	if !strings.Contains(RoleMatrixPrompt(), LogAnalystToolName) {
		t.Error("RoleMatrixPrompt does not mention log_analyst")
	}
}
