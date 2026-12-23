package providers

import (
	"fmt"
	"io"
	"strings"
	"testing"

	"opsagi/pkg/database"
	"opsagi/pkg/tools"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func subtaskPatchLogger() *logrus.Entry {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	return logrus.NewEntry(logger)
}

func subtaskPatchID(v int64) *int64 {
	return &v
}

func subtaskPatchPlan(ids ...int64) []database.Subtask {
	planned := make([]database.Subtask, 0, len(ids))
	for _, id := range ids {
		planned = append(planned, database.Subtask{
			ID: id, Title: fmt.Sprintf("Task %d", id), Description: fmt.Sprintf("Description %d", id),
			PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName,
		})
	}

	return planned
}

// subtaskPatchKept is planned subtask N as it comes out untouched.
func subtaskPatchKept(id int64) tools.SubtaskInfoPatch {
	return tools.SubtaskInfoPatch{ID: id, SubtaskInfo: tools.SubtaskInfo{
		Title: fmt.Sprintf("Task %d", id), Description: fmt.Sprintf("Description %d", id),
		Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
		ExpectedSignal: tools.GenericExpectedSignalHint(""),
	}}
}

func subtaskPatchInfo(id int64, title, description string) tools.SubtaskInfoPatch {
	return tools.SubtaskInfoPatch{ID: id, SubtaskInfo: tools.SubtaskInfo{
		Title: title, Description: description,
		Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
		ExpectedSignal: tools.GenericExpectedSignalHint(""),
	}}
}

// Removals and modifies apply before adds and reorders; a new subtask has no ID yet.
func TestSubtaskPatch_ApplySubtaskOperations_ProducesThePlanThePatchDescribes(t *testing.T) {
	tests := []struct {
		name    string
		planned []database.Subtask
		ops     []tools.SubtaskOperation
		want    []tools.SubtaskInfoPatch
		wantErr string
	}{
		{
			name:    "an empty patch keeps the plan",
			planned: subtaskPatchPlan(1, 2, 3),
			ops:     []tools.SubtaskOperation{},
			want:    []tools.SubtaskInfoPatch{subtaskPatchKept(1), subtaskPatchKept(2), subtaskPatchKept(3)},
		},
		{
			name: "an untouched subtask recovers its persisted expected signal",
			planned: []database.Subtask{{
				ID: 1, Title: "Task 1",
				Description: "Description 1\n\nExpected signal: connection refused\n\nSuggested owner: log_analyst",
				PlanMode:    tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName,
			}},
			ops: []tools.SubtaskOperation{},
			want: []tools.SubtaskInfoPatch{{ID: 1, SubtaskInfo: tools.SubtaskInfo{
				Title: "Task 1", Description: "Description 1",
				Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				ExpectedSignal: "connection refused",
			}}},
		},
		{
			name:    "a removal drops the subtask",
			planned: subtaskPatchPlan(1, 2, 3),
			ops:     []tools.SubtaskOperation{{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(2)}},
			want:    []tools.SubtaskInfoPatch{subtaskPatchKept(1), subtaskPatchKept(3)},
		},
		{
			name:    "several removals drop each subtask",
			planned: subtaskPatchPlan(1, 2, 3, 4),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(1)},
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(3)},
			},
			want: []tools.SubtaskInfoPatch{subtaskPatchKept(2), subtaskPatchKept(4)},
		},
		{
			name:    "removing every subtask leaves an empty plan",
			planned: subtaskPatchPlan(1, 2),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(1)},
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(2)},
			},
			want: []tools.SubtaskInfoPatch{},
		},
		{
			name:    "a modify with a title keeps the description and the position",
			planned: subtaskPatchPlan(1, 2, 3),
			ops:     []tools.SubtaskOperation{{Op: tools.SubtaskOpModify, ID: subtaskPatchID(2), Title: "Modified Task 2"}},
			want: []tools.SubtaskInfoPatch{
				subtaskPatchKept(1), subtaskPatchInfo(2, "Modified Task 2", "Description 2"), subtaskPatchKept(3),
			},
		},
		{
			name:    "a modify with a description keeps the title",
			planned: subtaskPatchPlan(1),
			ops:     []tools.SubtaskOperation{{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1), Description: "New Description"}},
			want:    []tools.SubtaskInfoPatch{subtaskPatchInfo(1, "Task 1", "New Description")},
		},
		{
			name: "a modify that rewrites the description keeps the expected signal",
			planned: []database.Subtask{{
				ID: 1, Title: "Task 1",
				Description: "Description 1\n\n期望信号：连接被拒绝",
				PlanMode:    tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName,
			}},
			ops: []tools.SubtaskOperation{{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1), Description: "New Description"}},
			want: []tools.SubtaskInfoPatch{{ID: 1, SubtaskInfo: tools.SubtaskInfo{
				Title: "Task 1", Description: "New Description", Mode: tools.PlanModeDiagnosis,
				AssignedTo: tools.LogAnalystToolName, ExpectedSignal: "连接被拒绝",
			}}},
		},
		{
			name: "a modify that carries a new signal hint in the description uses it",
			planned: []database.Subtask{{
				ID: 1, Title: "Task 1",
				Description: "Description 1\n\n期望信号：旧信号",
				PlanMode:    tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName,
			}},
			ops: []tools.SubtaskOperation{{
				Op: tools.SubtaskOpModify, ID: subtaskPatchID(1),
				Description: "New Description\n\n期望信号：CPU 使用率回落",
			}},
			want: []tools.SubtaskInfoPatch{{ID: 1, SubtaskInfo: tools.SubtaskInfo{
				Title: "Task 1", Description: "New Description\n\n期望信号：CPU 使用率回落",
				Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				ExpectedSignal: "CPU 使用率回落",
			}}},
		},
		{
			name: "an explicit expected signal wins over the old description hint",
			planned: []database.Subtask{{
				ID: 1, Title: "Task 1",
				Description: "Description 1\n\nExpected signal: old signal",
				PlanMode:    tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName,
			}},
			ops: []tools.SubtaskOperation{{
				Op: tools.SubtaskOpModify, ID: subtaskPatchID(1),
				Description: "New Description", ExpectedSignal: "new signal",
			}},
			want: []tools.SubtaskInfoPatch{{ID: 1, SubtaskInfo: tools.SubtaskInfo{
				Title: "Task 1", Description: "New Description", Mode: tools.PlanModeDiagnosis,
				AssignedTo: tools.LogAnalystToolName, ExpectedSignal: "new signal",
			}}},
		},
		{
			name:    "a modify with both replaces both",
			planned: subtaskPatchPlan(1),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1), Title: "New Title", Description: "New Description"},
			},
			want: []tools.SubtaskInfoPatch{subtaskPatchInfo(1, "New Title", "New Description")},
		},
		{
			name:    "an add without an anchor goes first",
			planned: subtaskPatchPlan(1, 2),
			ops: []tools.SubtaskOperation{{
				Op: tools.SubtaskOpAdd, Title: "New Task", Description: "New Description",
				Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
			}},
			want: []tools.SubtaskInfoPatch{
				subtaskPatchInfo(0, "New Task", "New Description"), subtaskPatchKept(1), subtaskPatchKept(2),
			},
		},
		{
			name:    "an add after a subtask goes right after it",
			planned: subtaskPatchPlan(1, 2, 3),
			ops: []tools.SubtaskOperation{
				{
					Op: tools.SubtaskOpAdd, AfterID: subtaskPatchID(1), Title: "New Task", Description: "New Description",
					Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				},
			},
			want: []tools.SubtaskInfoPatch{
				subtaskPatchKept(1), subtaskPatchInfo(0, "New Task", "New Description"), subtaskPatchKept(2), subtaskPatchKept(3),
			},
		},
		{
			name:    "an add to an empty plan is the whole plan",
			planned: subtaskPatchPlan(),
			ops: []tools.SubtaskOperation{{
				Op: tools.SubtaskOpAdd, Title: "New Task", Description: "Description",
				Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
			}},
			want: []tools.SubtaskInfoPatch{subtaskPatchInfo(0, "New Task", "Description")},
		},
		{
			name:    "adds are placed in the order they come",
			planned: subtaskPatchPlan(1),
			ops: []tools.SubtaskOperation{
				{
					Op: tools.SubtaskOpAdd, Title: "Task A", Description: "Desc A",
					Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				},
				{
					Op: tools.SubtaskOpAdd, AfterID: subtaskPatchID(1), Title: "Task B", Description: "Desc B",
					Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				},
			},
			want: []tools.SubtaskInfoPatch{
				subtaskPatchInfo(0, "Task A", "Desc A"), subtaskPatchKept(1), subtaskPatchInfo(0, "Task B", "Desc B"),
			},
		},
		{
			name:    "an add anchored to a subtask removed in the same patch goes last",
			planned: subtaskPatchPlan(1, 2, 3),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(2)},
				{
					Op: tools.SubtaskOpAdd, AfterID: subtaskPatchID(2), Title: "New", Description: "D",
					Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				},
			},
			want: []tools.SubtaskInfoPatch{subtaskPatchKept(1), subtaskPatchKept(3), subtaskPatchInfo(0, "New", "D")},
		},
		{
			name:    "a reorder without an anchor moves the subtask first",
			planned: subtaskPatchPlan(1, 2, 3),
			ops:     []tools.SubtaskOperation{{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(3)}},
			want:    []tools.SubtaskInfoPatch{subtaskPatchKept(3), subtaskPatchKept(1), subtaskPatchKept(2)},
		},
		{
			name:    "a reorder after itself keeps the subtask in place",
			planned: subtaskPatchPlan(1, 2, 3),
			ops:     []tools.SubtaskOperation{{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(2), AfterID: subtaskPatchID(2)}},
			want:    []tools.SubtaskInfoPatch{subtaskPatchKept(1), subtaskPatchKept(2), subtaskPatchKept(3)},
		},
		{
			name:    "a reorder whose anchor was removed keeps its position",
			planned: subtaskPatchPlan(1, 2, 3),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(2)},
				{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(3), AfterID: subtaskPatchID(2)},
			},
			want: []tools.SubtaskInfoPatch{subtaskPatchKept(1), subtaskPatchKept(3)},
		},
		{
			name:    "a reorder after a subtask moves it right after that one",
			planned: subtaskPatchPlan(1, 2, 3),
			ops:     []tools.SubtaskOperation{{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(1), AfterID: subtaskPatchID(2)}},
			want:    []tools.SubtaskInfoPatch{subtaskPatchKept(2), subtaskPatchKept(1), subtaskPatchKept(3)},
		},
		{
			name:    "the last of several reorders of one subtask wins",
			planned: subtaskPatchPlan(1, 2, 3),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(1), AfterID: subtaskPatchID(2)},
				{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(1), AfterID: subtaskPatchID(3)},
			},
			want: []tools.SubtaskInfoPatch{subtaskPatchKept(2), subtaskPatchKept(3), subtaskPatchKept(1)},
		},
		{
			name:    "a reorder to where the subtask already is changes nothing",
			planned: subtaskPatchPlan(1, 2, 3),
			ops:     []tools.SubtaskOperation{{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(2), AfterID: subtaskPatchID(1)}},
			want:    []tools.SubtaskInfoPatch{subtaskPatchKept(1), subtaskPatchKept(2), subtaskPatchKept(3)},
		},
		{
			name:    "a removal wins over an earlier modify of the same subtask",
			planned: subtaskPatchPlan(1, 2),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1), Title: "Modified Title"},
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(1)},
			},
			want: []tools.SubtaskInfoPatch{subtaskPatchKept(2)},
		},
		{
			name:    "a removal wins over a later modify of the same subtask",
			planned: subtaskPatchPlan(1, 2),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(1)},
				{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1), Title: "Modified Title"},
			},
			want: []tools.SubtaskInfoPatch{subtaskPatchKept(2)},
		},
		{
			name:    "removals and modifies apply before adds and reorders",
			planned: subtaskPatchPlan(1, 2, 3, 4),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(1)},
				{Op: tools.SubtaskOpModify, ID: subtaskPatchID(3), Title: "Modified Task 3"},
				{
					Op: tools.SubtaskOpAdd, AfterID: subtaskPatchID(3), Title: "New", Description: "D",
					Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				},
				{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(2), AfterID: subtaskPatchID(3)},
			},
			want: []tools.SubtaskInfoPatch{
				subtaskPatchInfo(3, "Modified Task 3", "Description 3"),
				subtaskPatchKept(2),
				subtaskPatchInfo(0, "New", "D"),
				subtaskPatchKept(4),
			},
		},
		{
			// fixSubtaskPatch's own table pins each of these operations one by one.
			name:    "a patch the model got wrong is repaired before it is applied",
			planned: subtaskPatchPlan(1, 2),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(99)},
				{Op: tools.SubtaskOpRemove},
				{Op: tools.SubtaskOpAdd, Description: "Some description"},
				{Op: tools.SubtaskOpAdd, Title: "New Task"},
				{Op: tools.SubtaskOpReorder},
				{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(99)},
				{
					Op: tools.SubtaskOpModify, ID: subtaskPatchID(99), Title: "From Unknown", Description: "D1",
					Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				},
				{
					Op: tools.SubtaskOpModify, Title: "From Missing", Description: "D2",
					Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				},
				{
					Op: tools.SubtaskOpAdd, AfterID: subtaskPatchID(999), Title: "After Unknown", Description: "D3",
					Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				},
			},
			want: []tools.SubtaskInfoPatch{
				subtaskPatchInfo(0, "After Unknown", "D3"),
				subtaskPatchInfo(0, "From Missing", "D2"),
				subtaskPatchInfo(0, "From Unknown", "D1"),
				subtaskPatchKept(1),
				subtaskPatchKept(2),
			},
		},
		{
			name:    "a modify with neither title nor description is refused",
			planned: subtaskPatchPlan(1),
			ops:     []tools.SubtaskOperation{{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1)}},
			wantErr: "operation 0: modify operation needs at least one field to change",
		},
		{
			name:    "a reorder of a subtask removed in the same patch is refused",
			planned: subtaskPatchPlan(1, 2),
			ops: []tools.SubtaskOperation{
				{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(1)},
				{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(1), AfterID: subtaskPatchID(2)},
			},
			wantErr: "operation 1: subtask with id 1 not found for reorder",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := applySubtaskOperations(tt.planned, tools.SubtaskPatch{Operations: tt.ops}, subtaskPatchLogger())

			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSubtaskPatch_DescriptionOnlyModifyKeepsSignalWithoutDuplicatingHint(t *testing.T) {
	planned := []database.Subtask{{
		ID: 1, Title: "Task 1",
		Description: "Old body\n\nExpected signal: connection refused\n\nSuggested owner: log_analyst",
		PlanMode:    tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName,
	}}
	got, err := applySubtaskOperations(planned, tools.SubtaskPatch{
		Operations: []tools.SubtaskOperation{{
			Op: tools.SubtaskOpModify, ID: subtaskPatchID(1), Description: "New body",
		}},
		Message: "narrow the check",
	}, subtaskPatchLogger())

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "New body", got[0].Description)
	assert.Equal(t, "connection refused", got[0].ExpectedSignal)

	persisted := got[0].PlanDescription("English")
	assert.Equal(t, 1, strings.Count(persisted, "Expected signal:"))
	assert.Equal(t, 1, strings.Count(persisted, "Suggested owner:"))
	assert.Contains(t, persisted, "New body")
	assert.Contains(t, persisted, "connection refused")
}

func TestSubtaskPatch_AddWithoutExpectedSignalGetsDeterministicFallback(t *testing.T) {
	t.Run("generic evidence signal when neither field nor prose carries one", func(t *testing.T) {
		got, err := applySubtaskOperationsForLanguage(
			subtaskPatchPlan(),
			tools.SubtaskPatch{Operations: []tools.SubtaskOperation{{
				Op: tools.SubtaskOpAdd, Title: "Check logs", Description: "Collect evidence around the alert window",
				Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
			}}},
			subtaskPatchLogger(),
			"Chinese",
		)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, tools.GenericExpectedSignalHint("Chinese"), got[0].ExpectedSignal)

		persisted := got[0].PlanDescription("Chinese")
		assert.Equal(t, 1, strings.Count(persisted, "期望信号："))
		assert.Equal(t, 1, strings.Count(persisted, "建议执行者："))
	})

	t.Run("inline signal in new description is recovered", func(t *testing.T) {
		got, err := applySubtaskOperations(
			subtaskPatchPlan(),
			tools.SubtaskPatch{Operations: []tools.SubtaskOperation{{
				Op: tools.SubtaskOpAdd, Title: "Check logs",
				Description: "Collect evidence.\n\n**期望信号**：出现 timeout 模板",
				Mode:        tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
			}}},
			subtaskPatchLogger(),
		)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "出现 timeout 模板", got[0].ExpectedSignal)
	})

	t.Run("model-provided custom signal is preserved", func(t *testing.T) {
		got, err := applySubtaskOperations(
			subtaskPatchPlan(),
			tools.SubtaskPatch{Operations: []tools.SubtaskOperation{{
				Op: tools.SubtaskOpAdd, Title: "Check logs", Description: "Collect evidence",
				Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
				ExpectedSignal: "custom signal",
			}}},
			subtaskPatchLogger(),
		)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "custom signal", got[0].ExpectedSignal)
	})
}

func TestSubtaskPatch_RepeatedDescriptionOnlyRefinementKeepsOneSignalAndOwnerHint(t *testing.T) {
	persisted := "Old body\n\n期望信号：连接被拒绝\n\n建议执行者：log_analyst"

	for round := 0; round < 3; round++ {
		planned := []database.Subtask{{
			ID: 1, Title: "Task 1", Description: persisted,
			PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName,
		}}
		got, err := applySubtaskOperations(planned, tools.SubtaskPatch{
			Operations: []tools.SubtaskOperation{{
				Op: tools.SubtaskOpModify, ID: subtaskPatchID(1),
				Description: fmt.Sprintf("New body round %d", round+1),
			}},
			Message: "narrow the check",
		}, subtaskPatchLogger())
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "连接被拒绝", got[0].ExpectedSignal)

		persisted = got[0].PlanDescription("Chinese")
		assert.Equal(t, 1, strings.Count(persisted, "期望信号："), "round %d: %q", round+1, persisted)
		assert.Equal(t, 1, strings.Count(persisted, "建议执行者："), "round %d: %q", round+1, persisted)
		assert.Contains(t, persisted, "连接被拒绝")
	}
}

func TestSubtaskPatch_ModifyWithoutDescriptionOrSignalPreservesCustomSignal(t *testing.T) {
	planned := []database.Subtask{{
		ID: 1, Title: "Task 1",
		Description: "Old body\n\n期望信号：缺失字段 impact\n\n建议执行者：log_analyst",
		PlanMode:    tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName,
	}}
	got, err := applySubtaskOperations(planned, tools.SubtaskPatch{
		Operations: []tools.SubtaskOperation{{
			Op: tools.SubtaskOpModify, ID: subtaskPatchID(1), Title: "Renamed Task 1",
		}},
		Message: "rename only",
	}, subtaskPatchLogger())
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "缺失字段 impact", got[0].ExpectedSignal)

	persisted := got[0].PlanDescription("Chinese")
	assert.Equal(t, 1, strings.Count(persisted, "期望信号："))
	assert.Equal(t, 1, strings.Count(persisted, "建议执行者："))
}

// One bad operation must not throw away a whole refinement.
func TestSubtaskPatch_FixSubtaskPatch_RepairsWhatTheModelGotWrong(t *testing.T) {
	tests := []struct {
		name     string
		planned  []database.Subtask
		patch    tools.SubtaskPatch
		expected tools.SubtaskPatch
	}{
		{
			name: "a modify of an unknown subtask becomes an add",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
				{ID: 1847, Title: "Task 2", Description: "Desc 2"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op:          tools.SubtaskOpModify,
						ID:          subtaskPatchID(1855),
						Title:       "New Task",
						Description: "New Description",
						Mode:        tools.PlanModeDiagnosis,
						AssignedTo:  tools.TriageToolName,
					},
				},
				Message: "Trying to modify non-existent task",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op:          tools.SubtaskOpAdd,
						ID:          nil,
						Title:       "New Task",
						Description: "New Description",
						Mode:        tools.PlanModeDiagnosis,
						AssignedTo:  tools.TriageToolName,
					},
				},
				Message: "Trying to modify non-existent task",
			},
		},
		{
			name: "a modify of an unknown subtask without a title is dropped",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op:          tools.SubtaskOpModify,
						ID:          subtaskPatchID(9999),
						Description: "Only description",
					},
				},
				Message: "Invalid modify",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{},
				Message:    "Invalid modify",
			},
		},
		{
			name: "a modify of an unknown subtask without a description is dropped",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op:    tools.SubtaskOpModify,
						ID:    subtaskPatchID(9999),
						Title: "Only title",
					},
				},
				Message: "Invalid modify",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{},
				Message:    "Invalid modify",
			},
		},
		{
			name: "a removal of an unknown subtask is dropped",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(9999)},
				},
				Message: "Remove non-existent",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{},
				Message:    "Remove non-existent",
			},
		},
		{
			name: "a reorder of an unknown subtask is dropped",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(9999)},
				},
				Message: "Reorder non-existent",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{},
				Message:    "Reorder non-existent",
			},
		},
		{
			name: "a reorder to an unknown anchor is dropped",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
				{ID: 1847, Title: "Task 2", Description: "Desc 2"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(1846), AfterID: subtaskPatchID(9999)},
				},
				Message: "Reorder to unknown anchor",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{},
				Message:    "Reorder to unknown anchor",
			},
		},
		{
			name: "an add without a title is dropped",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{Op: tools.SubtaskOpAdd, Description: "Desc only"},
				},
				Message: "Add without title",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{},
				Message:    "Add without title",
			},
		},
		{
			name: "an add without a description is dropped",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{Op: tools.SubtaskOpAdd, Title: "Title only"},
				},
				Message: "Add without description",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{},
				Message:    "Add without description",
			},
		},
		{
			name: "a modify of a planned subtask is kept",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op:          tools.SubtaskOpModify,
						ID:          subtaskPatchID(1846),
						Title:       "Updated Title",
						Description: "Updated Desc",
					},
				},
				Message: "Valid modify",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op:          tools.SubtaskOpModify,
						ID:          subtaskPatchID(1846),
						Title:       "Updated Title",
						Description: "Updated Desc",
					},
				},
				Message: "Valid modify",
			},
		},
		{
			name: "an anchor to an unknown subtask is cleared",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op:          tools.SubtaskOpAdd,
						AfterID:     subtaskPatchID(9999),
						Title:       "New Task",
						Description: "New Desc",
						Mode:        tools.PlanModeDiagnosis,
						AssignedTo:  tools.ChangeAnalystToolName,
					},
				},
				Message: "Add with invalid afterID",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op:          tools.SubtaskOpAdd,
						AfterID:     nil,
						Title:       "New Task",
						Description: "New Desc",
						Mode:        tools.PlanModeDiagnosis,
						AssignedTo:  tools.ChangeAnalystToolName,
					},
				},
				Message: "Add with invalid afterID",
			},
		},
		{
			name: "valid operations survive among invalid ones",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
				{ID: 1847, Title: "Task 2", Description: "Desc 2"},
				{ID: 1848, Title: "Task 3", Description: "Desc 3"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(1846)},
					{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(9999)},
					{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1847), Title: "Updated"},
					{
						Op: tools.SubtaskOpModify, ID: subtaskPatchID(1855), Title: "New Task", Description: "New Desc",
						Mode: tools.PlanModeDiagnosis, AssignedTo: tools.TriageToolName,
					},
					{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1856), Title: "No Desc"},
					{
						Op: tools.SubtaskOpAdd, Title: "Added Task", Description: "Added Desc",
						Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName,
					},
					{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(9998)},
				},
				Message: "Complex scenario",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(1846)},
					{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1847), Title: "Updated"},
					{
						Op: tools.SubtaskOpAdd, ID: nil, Title: "New Task", Description: "New Desc",
						Mode: tools.PlanModeDiagnosis, AssignedTo: tools.TriageToolName,
					},
					{
						Op: tools.SubtaskOpAdd, ID: nil, Title: "Added Task", Description: "Added Desc",
						Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName,
					},
				},
				Message: "Complex scenario",
			},
		},
		{
			name: "a modify without an ID becomes an add and a removal or reorder without one is dropped",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op: tools.SubtaskOpModify, ID: nil, Title: "Title", Description: "Desc",
						Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
					},
					{Op: tools.SubtaskOpRemove, ID: nil},
					{Op: tools.SubtaskOpReorder, ID: nil},
				},
				Message: "Nil IDs",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op: tools.SubtaskOpAdd, ID: nil, Title: "Title", Description: "Desc",
						Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
					},
				},
				Message: "Nil IDs",
			},
		},
		{
			name: "a zero ID counts as no ID",
			planned: []database.Subtask{
				{ID: 1846, Title: "Task 1", Description: "Desc 1"},
			},
			patch: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op: tools.SubtaskOpModify, ID: subtaskPatchID(0), Title: "Title", Description: "Desc",
						Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
					},
					{Op: tools.SubtaskOpRemove, ID: subtaskPatchID(0)},
					{Op: tools.SubtaskOpReorder, ID: subtaskPatchID(0)},
				},
				Message: "Zero IDs",
			},
			expected: tools.SubtaskPatch{
				Operations: []tools.SubtaskOperation{
					{
						Op: tools.SubtaskOpAdd, ID: nil, Title: "Title", Description: "Desc",
						Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
					},
				},
				Message: "Zero IDs",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := fixSubtaskPatch(tt.planned, tt.patch)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestSubtaskPatch_RejectsEveryFinalAddWithoutValidAssignedTo(t *testing.T) {
	tests := []struct {
		name    string
		planned []database.Subtask
		op      tools.SubtaskOperation
		wantErr []string
	}{
		{
			name:    "a modify of an unknown id cannot become an add without an owner",
			planned: subtaskPatchPlan(1),
			op: tools.SubtaskOperation{
				Op: tools.SubtaskOpModify, ID: subtaskPatchID(99),
				Title: "New", Description: "Desc",
			},
			wantErr: []string{"operation 0", "转换为 add", "assigned_to"},
		},
		{
			name:    "a modify without an id cannot become an add without an owner",
			planned: subtaskPatchPlan(1),
			op: tools.SubtaskOperation{
				Op:    tools.SubtaskOpModify,
				Title: "New", Description: "Desc",
			},
			wantErr: []string{"operation 0", "转换为 add", "assigned_to"},
		},
		{
			name:    "a modify converted to add rejects an unknown owner",
			planned: subtaskPatchPlan(1),
			op: tools.SubtaskOperation{
				Op: tools.SubtaskOpModify, ID: subtaskPatchID(99),
				Title: "New", Description: "Desc", AssignedTo: "wizard",
			},
			wantErr: []string{"operation 0", "assigned_to", "不是可用的执行者"},
		},
		{
			name:    "a direct add without an owner is refused",
			planned: subtaskPatchPlan(1),
			op: tools.SubtaskOperation{
				Op:    tools.SubtaskOpAdd,
				Title: "New", Description: "Desc",
			},
			wantErr: []string{"operation 0", "add", "assigned_to"},
		},
		{
			name:    "a direct add with an unknown owner is refused",
			planned: subtaskPatchPlan(1),
			op: tools.SubtaskOperation{
				Op:    tools.SubtaskOpAdd,
				Title: "New", Description: "Desc", AssignedTo: "wizard",
			},
			wantErr: []string{"operation 0", "assigned_to", "不是可用的执行者"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := applySubtaskOperations(
				tt.planned,
				tools.SubtaskPatch{Operations: []tools.SubtaskOperation{tt.op}},
				subtaskPatchLogger(),
			)
			require.Error(t, err)
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
			assert.Nil(t, got, "an invalid patch must not return a partial plan")
		})
	}
}

func TestSubtaskPatch_ModifyKeepsOrExplicitlyChangesTheOwner(t *testing.T) {
	planned := []database.Subtask{
		{ID: 1, Title: "logs", Description: "log evidence", PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName},
		{ID: 2, Title: "metrics", Description: "metric evidence", PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.MetricsAnalystToolName},
	}
	patch := tools.SubtaskPatch{
		Operations: []tools.SubtaskOperation{
			{Op: tools.SubtaskOpModify, ID: subtaskPatchID(1), Title: "narrow logs"},
			{Op: tools.SubtaskOpModify, ID: subtaskPatchID(2), AssignedTo: tools.ChangeAnalystToolName},
		},
		Message: "keep one owner and change another",
	}

	got, err := applySubtaskOperations(planned, patch, subtaskPatchLogger())
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, tools.LogAnalystToolName, got[0].AssignedTo, "omitting assigned_to on modify keeps the existing owner")
	assert.Equal(t, tools.ChangeAnalystToolName, got[1].AssignedTo, "an explicit valid assigned_to changes the owner")
}

func TestSubtaskPatch_AllowsASecondCommanderForFinalNormalization(t *testing.T) {
	planned := []database.Subtask{
		{ID: 1, Title: "logs", Description: "log evidence", PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName},
		{ID: 2, Title: "closer", Description: "summarize", PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.CommanderRoleName},
	}

	for _, tc := range []struct {
		name            string
		op              tools.SubtaskOperation
		wantTitle       string
		wantDescription string
	}{
		{
			name: "refiner add creates a second commander",
			op: tools.SubtaskOperation{
				Op: tools.SubtaskOpAdd, Title: "another closer", Description: "duplicate closure",
				Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName,
			},
			wantTitle:       "another closer",
			wantDescription: "duplicate closure",
		},
		{
			name: "refiner unknown modify converted to add creates a second commander",
			op: tools.SubtaskOperation{
				Op: tools.SubtaskOpModify, ID: subtaskPatchID(99),
				Title: "another closer", Description: "duplicate closure",
				Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName,
			},
			wantTitle:       "another closer",
			wantDescription: "duplicate closure",
		},
		{
			name: "refiner modify promotes an analyst to a second commander",
			op: tools.SubtaskOperation{
				Op: tools.SubtaskOpModify, ID: subtaskPatchID(1),
				AssignedTo: tools.CommanderRoleName,
			},
			wantTitle:       "logs",
			wantDescription: "log evidence",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := applySubtaskOperations(
				planned,
				tools.SubtaskPatch{Operations: []tools.SubtaskOperation{tc.op}},
				subtaskPatchLogger(),
			)
			require.NoError(t, err)

			commanders := 0
			foundCreatedCommander := false
			for _, subtask := range got {
				if subtask.AssignedTo == tools.CommanderRoleName {
					commanders++
				}
				if subtask.Title == tc.wantTitle && subtask.Description == tc.wantDescription {
					foundCreatedCommander = true
				}
			}
			assert.Equal(t, 2, commanders,
				"duplicate commanders must survive patching so final normalization can merge them")
			assert.True(t, foundCreatedCommander,
				"the refiner-created commander content must be preserved")
		})
	}
}

func TestSubtaskPatch_DuplicateCommanderStillValidatesAssignedTo(t *testing.T) {
	planned := subtaskPatchPlan(1)
	patch := tools.SubtaskPatch{Operations: []tools.SubtaskOperation{
		{
			Op: tools.SubtaskOpAdd, Title: "closer", Description: "summarize",
			Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName,
		},
		{
			Op: tools.SubtaskOpModify, ID: subtaskPatchID(1), AssignedTo: "wizard",
		},
	}}

	got, err := applySubtaskOperations(planned, patch, subtaskPatchLogger())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "assigned_to")
	assert.Contains(t, err.Error(), "不是可用的执行者")
	assert.Nil(t, got)
}

func TestSubtaskPatch_RejectsAPlanContainingAnInvalidOwner(t *testing.T) {
	for _, role := range []string{"", "wizard"} {
		t.Run("role="+role, func(t *testing.T) {
			planned := []database.Subtask{{
				ID: 1, Title: "bad owner", Description: "desc",
				PlanMode: tools.PlanModeDiagnosis, AssignedRole: role,
			}}

			got, err := applySubtaskOperations(planned, tools.SubtaskPatch{Operations: tools.SubtaskOperations{}}, subtaskPatchLogger())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "assigned_to")
			assert.Nil(t, got)
		})
	}
}

func TestSubtaskPatch_ConvertSubtaskInfoPatch_DropsOnlyTheIDs(t *testing.T) {
	got := convertSubtaskInfoPatch([]tools.SubtaskInfoPatch{
		subtaskPatchInfo(7, "Scan ports", "Scan target ports"),
		subtaskPatchInfo(0, "Check for SQL injection", "Test web forms for SQL injection"),
	})

	assert.Equal(t, []tools.SubtaskInfo{
		{
			Title: "Scan ports", Description: "Scan target ports",
			Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
			ExpectedSignal: tools.GenericExpectedSignalHint(""),
		},
		{
			Title: "Check for SQL injection", Description: "Test web forms for SQL injection",
			Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
			ExpectedSignal: tools.GenericExpectedSignalHint(""),
		},
	}, got)
}
