package providers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"opsagi/pkg/database"
	"opsagi/pkg/templates"
	"opsagi/pkg/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeTaskResult_RequiresARealReport(t *testing.T) {
	tests := []struct {
		name        string
		args        string
		wantErr     string
		wantSuccess string
	}{
		{"a complete success report", `{"success":true,"result":"root cause: nginx upstream timeout","message":"diagnosis complete"}`, "", "true"},
		{"an unverified complete report keeps success=false for the controller audit", `{"success":false,"result":"verdict=unverified: could not reach the host","message":"report delivered, diagnosis unverified"}`, "", "false"},
		{"a blank result", `{"success":true,"result":"   ","message":"done"}`, "result 为空", ""},
		{"a failed flag cannot excuse an empty report", `{"success":false,"result":"\n\t","message":"failed"}`, "result 为空", ""},
		{"a missing success flag", `{"result":"done","message":"done"}`, "success is required", ""},
		{"malformed arguments", `{`, "failed to unmarshal task result", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := decodeTaskResult(json.RawMessage(tc.args))
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}

			require.NoError(t, err)
			assert.NotEmpty(t, result.Result)
			require.NotNil(t, result.Success)
			assert.Equal(t, tc.wantSuccess, result.Success.String())
		})
	}
}

func TestReporterPrompt_SeparatesReportDeliveryFromDiagnosticConfidence(t *testing.T) {
	prompts, err := templates.GetDefaultPrompts()
	require.NoError(t, err)

	rendered, err := templates.RenderPrompt(
		string(templates.PromptTypeReporter),
		prompts.AgentsPrompts.Reporter.System.Template,
		map[string]any{
			"ReportResultToolName":    tools.ReportResultToolName,
			"SummarizationToolName":   "summarize",
			"SummarizedContentPrefix": "summary:",
			"Cwd":                     "/work",
			"Lang":                    "zh-CN",
			"N":                       4000,
			"ToolPlaceholder":         "",
			"UserFiles":               "",
		},
	)
	require.NoError(t, err)

	for _, want := range []string{
		"只表示报告是否交付",
		"不表示诊断置信度",
		"完整可用的收尾报告",
		"禁止把 unverified",
		"success=false",
		"必须写 `true`",
	} {
		assert.Contains(t, rendered, want)
	}
}

func TestDecodeGeneratorSubtaskList_RequiresExplicitAssignee(t *testing.T) {
	t.Run("an explicit specialist is accepted", func(t *testing.T) {
		_, err := decodeGeneratorSubtaskList(json.RawMessage(`{
			"subtasks":[{"title":"inspect application logs","description":"compare the nginx error templates around the alert window","mode":"diagnosis","assigned_to":"log_analyst","expected_signal":"upstream timeout"}],
			"message":"start from the log evidence"
		}`))
		require.NoError(t, err)
	})

	t.Run("an explicit commander is accepted", func(t *testing.T) {
		_, err := decodeGeneratorSubtaskList(json.RawMessage(`{
			"subtasks":[{"title":"combine the evidence","description":"correlate the findings from all sources","mode":"diagnosis","assigned_to":"commander"}],
			"message":"the remaining question spans several evidence surfaces"
		}`))
		require.NoError(t, err)
	})

	t.Run("an omitted owner is refused", func(t *testing.T) {
		_, err := decodeGeneratorSubtaskList(json.RawMessage(`{
			"subtasks":[{"title":"inspect application logs","description":"compare the nginx error templates around the alert window","mode":"diagnosis"}],
			"message":"start from the log evidence"
		}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "assigned_to")
	})

	t.Run("an explicit empty plan is still accepted", func(t *testing.T) {
		list, err := decodeGeneratorSubtaskList(json.RawMessage(`{"subtasks":[],"message":"no decomposition needed"}`))
		require.NoError(t, err)
		assert.Empty(t, list.Subtasks)
	})
}

func TestDecodeSubtaskPatch_RequiresExplicitContract(t *testing.T) {
	t.Run("no changes are explicit", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{"operations":[],"message":"the current plan is still valid"}`))
		require.NoError(t, err)
	})

	t.Run("missing operations is refused", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{"message":"the current plan is still valid"}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "operations 缺失")
	})

	t.Run("missing operations with an explicit English no-change message is an empty patch", func(t *testing.T) {
		patch, err := decodeSubtaskPatch(json.RawMessage(`{"message":"No changes were required, so an empty operations list is provided."}`))
		require.NoError(t, err)
		require.NotNil(t, patch.Operations)
		assert.Empty(t, patch.Operations)
	})

	t.Run("missing operations with the short English no-change message is an empty patch", func(t *testing.T) {
		patch, err := decodeSubtaskPatch(json.RawMessage(`{"message":"No changes needed."}`))
		require.NoError(t, err)
		require.NotNil(t, patch.Operations)
		assert.Empty(t, patch.Operations)
	})

	t.Run("missing operations with an explicit Chinese no-change message is an empty patch", func(t *testing.T) {
		patch, err := decodeSubtaskPatch(json.RawMessage(`{"message":"无需改动。"}`))
		require.NoError(t, err)
		require.NotNil(t, patch.Operations)
		assert.Empty(t, patch.Operations)
	})

	t.Run("missing operations that also announces a change is refused", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{"message":"No changes needed, but add a log check."}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "operations 缺失")
	})

	t.Run("missing operations with a Chinese no-change phrase followed by a change is refused", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{"message":"无需改动，但增加一条日志检查。"}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "operations 缺失")
	})

	t.Run("null operations is refused even with a no-change message", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{"operations":null,"message":"No changes needed."}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid operations value")
	})

	t.Run("a blank message is refused", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{"operations":[],"message":"   "}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "message 为空")
	})

	t.Run("an added subtask without an owner is refused", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{
			"operations":[{"op":"add","title":"inspect application logs","description":"compare the error templates","mode":"diagnosis"}],
			"message":"add a log check"
		}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "assigned_to")
	})

	t.Run("an added subtask with an unknown owner is refused", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{
			"operations":[{"op":"add","title":"inspect application logs","description":"compare the error templates","mode":"diagnosis","assigned_to":"wizard"}],
			"message":"add a log check"
		}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "assigned_to")
		assert.Contains(t, err.Error(), "不是可用的执行者")
	})

	t.Run("an added subtask with an owner is accepted", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{
			"operations":[{"op":"add","title":"inspect application logs","description":"compare the error templates","mode":"diagnosis","assigned_to":"commander"}],
			"message":"add a log check"
		}`))
		require.NoError(t, err)
	})

	t.Run("a modify without an owner still means keep the existing one", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{
			"operations":[{"op":"modify","id":7,"title":"narrow the log window"}],
			"message":"narrow the existing step"
		}`))
		require.NoError(t, err)
	})
}

func TestDecodeSubtaskPatch_DropsEmptyModifiesAndAcceptsQuotedIDs(t *testing.T) {
	t.Run("an empty modify is dropped while valid operations survive", func(t *testing.T) {
		patch, err := decodeSubtaskPatch(json.RawMessage(`{
			"operations":[
				{"op":"modify","id":922265,"note":"already finished"},
				{"op":"modify","id":7,"title":"narrow the log window"}
			],
			"message":"narrow the remaining check"
		}`))
		require.NoError(t, err)
		require.Len(t, patch.Operations, 1)
		require.NotNil(t, patch.Operations[0].ID)
		assert.Equal(t, tools.SubtaskOpModify, patch.Operations[0].Op)
		assert.Equal(t, int64(7), *patch.Operations[0].ID)
		assert.Equal(t, "narrow the log window", patch.Operations[0].Title)
	})

	t.Run("a patch containing only an empty modify is an empty patch", func(t *testing.T) {
		patch, err := decodeSubtaskPatch(json.RawMessage(`{
			"operations":[{"op":"modify","id":922265,"note":"already finished"}],
			"message":"already finished"
		}`))
		require.NoError(t, err)
		require.NotNil(t, patch.Operations)
		assert.Empty(t, patch.Operations)
	})

	t.Run("an empty modify without an id is still refused", func(t *testing.T) {
		_, err := decodeSubtaskPatch(json.RawMessage(`{
			"operations":[{"op":"modify","note":"already finished"}],
			"message":"already finished"
		}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "modify requires id")
	})

	t.Run("quoted id and after_id are decoded before validation", func(t *testing.T) {
		patch, err := decodeSubtaskPatch(json.RawMessage(`{
			"operations":[
				{"op":"modify","id":"7","title":"tighten the check"},
				{"op":"reorder","id":"8","after_id":"7"}
			],
			"message":"tighten and reorder"
		}`))
		require.NoError(t, err)
		require.Len(t, patch.Operations, 2)
		require.NotNil(t, patch.Operations[0].ID)
		assert.Equal(t, int64(7), *patch.Operations[0].ID)
		require.NotNil(t, patch.Operations[1].ID)
		assert.Equal(t, int64(8), *patch.Operations[1].ID)
		require.NotNil(t, patch.Operations[1].AfterID)
		assert.Equal(t, int64(7), *patch.Operations[1].AfterID)
	})

	t.Run("a quoted id list fans out into one operation per id", func(t *testing.T) {
		patch, err := decodeSubtaskPatch(json.RawMessage(`{
			"operations":[{"op":"remove","id":"8,7"}],
			"message":"drop both stale checks"
		}`))
		require.NoError(t, err)
		require.Len(t, patch.Operations, 2)
		require.NotNil(t, patch.Operations[0].ID)
		assert.Equal(t, int64(8), *patch.Operations[0].ID)
		require.NotNil(t, patch.Operations[1].ID)
		assert.Equal(t, int64(7), *patch.Operations[1].ID)
	})
}

// A refiner patch rewrites the remaining plan in the controller. If the
// conversion drops AssignedRole, every untouched subtask is recreated as a
// commander subtask and the analysts disappear after the first refinement.
func TestApplySubtaskOperations_PreservesAssignedRoles(t *testing.T) {
	planned := []database.Subtask{
		{ID: 1, Title: "inspect logs", Description: "log evidence", AssignedRole: tools.LogAnalystToolName},
		{ID: 2, Title: "inspect metrics", Description: "metric evidence", AssignedRole: tools.MetricsAnalystToolName},
	}
	patch := tools.SubtaskPatch{
		Operations: []tools.SubtaskOperation{
			{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1), Title: "inspect logs around the onset"},
		},
		Message: "narrow the log window",
	}

	got, err := applySubtaskOperations(planned, patch, subtaskPatchLogger())
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, tools.LogAnalystToolName, got[0].AssignedTo)
	assert.Equal(t, tools.MetricsAnalystToolName, got[1].AssignedTo,
		"an untouched subtask must keep its analyst owner across a refiner pass")
}

type analystHandlerQuerier struct {
	database.Querier

	err error
}

func (q analystHandlerQuerier) GetSubtask(context.Context, int64) (database.Subtask, error) {
	return database.Subtask{}, q.err
}

func (q analystHandlerQuerier) GetFlowTasks(context.Context, int64) ([]database.Task, error) {
	return nil, q.err
}

// Building the commander's toolset must not read the database: a transient read
// error at that point used to drop the analyst tool from the chain silently.
func TestGetAnalystHandler_BuildDoesNotReadTheDatabase(t *testing.T) {
	dbErr := errors.New("database temporarily unavailable")
	fp := newFlowProvider()
	fp.db = analystHandlerQuerier{err: dbErr}
	fp.prompter = templates.NewDefaultPrompter()

	taskID, subtaskID := int64(7), int64(11)
	for _, role := range []string{
		tools.TriageToolName,
		tools.LogAnalystToolName,
		tools.MetricsAnalystToolName,
		tools.ChangeAnalystToolName,
	} {
		t.Run(role, func(t *testing.T) {
			handler, err := fp.getAnalystHandler(context.Background(), role, &taskID, &subtaskID)
			require.NoError(t, err, "the handler must build even when the database is unavailable")
			require.NotNil(t, handler)
		})
	}

	handler, err := fp.getAnalystHandler(context.Background(), tools.TriageToolName, &taskID, &subtaskID)
	require.NoError(t, err)

	_, err = handler(context.Background(), tools.TriageToolName, json.RawMessage(`{"question":"verify the alert"}`))
	require.Error(t, err, "the deferred database read must surface when the analyst is actually called")
	assert.ErrorIs(t, err, dbErr)
	assert.Contains(t, err.Error(), "failed to get triage execution context")
}

func TestGetAnalystHandler_UnknownRoleIsRefused(t *testing.T) {
	fp := newFlowProvider()
	_, err := fp.getAnalystHandler(context.Background(), "not_a_role", nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown analyst role")
}
