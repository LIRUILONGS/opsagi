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
	if !strings.Contains(definition.Description, "RoleCapabilities") {
		t.Error("the planner tool description does not mention its source")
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
	}
}

func TestRoleCapabilities_AutoReassignMovesToAFallbackThatHasTheTool(t *testing.T) {
	info := SubtaskInfo{
		Mode:        PlanModeDiagnosis,
		Title:       "lock contention",
		Description: "pg_locks and pg_stat_activity should show a waiting session",
		AssignedTo:  LogAnalystToolName,
	}

	if !autoReassignSubtask(&info) {
		t.Fatal("a role missing ops_exec was not reassigned")
	}
	if info.AssignedTo != TriageToolName {
		t.Fatalf("assigned_to = %q, want %q", info.AssignedTo, TriageToolName)
	}
	if !strings.Contains(info.Description, "已自动改派") || !strings.Contains(info.Description, OpsExecToolName) {
		t.Fatalf("the reassignment reason is not recorded: %q", info.Description)
	}
}

func TestRoleCapabilities_AutoReassignCoversEveryNamedTool(t *testing.T) {
	info := SubtaskInfo{
		Mode:        PlanModeDiagnosis,
		Title:       "cross-face check",
		Description: "use prom_query for the metric and ops_logs for the matching error",
		AssignedTo:  MetricsAnalystToolName,
	}

	if !autoReassignSubtask(&info) {
		t.Fatal("a role missing one of two named tools was not reassigned")
	}
	if info.AssignedTo != CommanderRoleName {
		t.Fatalf("assigned_to = %q, want %q so both tools are covered", info.AssignedTo, CommanderRoleName)
	}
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
