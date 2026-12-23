package providers

import (
	"strings"
	"testing"

	"opsagi/pkg/database"
	"opsagi/pkg/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func countCommanderSubtasks(plan []tools.SubtaskInfo) int {
	count := 0
	for _, subtask := range plan {
		if subtask.AssignedTo == tools.CommanderRoleName {
			count++
		}
	}

	return count
}

func TestNormalizeSubtaskPlan_ForcesOptimizationModeAndAppendsCommander(t *testing.T) {
	plan := []tools.SubtaskInfo{
		{Title: "查日志", Description: "检查日志证据", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName},
		{Title: "查指标", Description: "检查指标证据", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName},
		{Title: "查变更", Description: "检查变更证据", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.ChangeAnalystToolName},
	}

	got := normalizeSubtaskPlan(plan, tools.PlanModeOptimization, nil)

	require.Len(t, got, 4)
	for _, subtask := range got[:3] {
		assert.Equal(t, tools.PlanModeOptimization, subtask.Mode)
	}

	closing := got[len(got)-1]
	assert.Equal(t, tools.CommanderRoleName, closing.AssignedTo)
	assert.Equal(t, tools.PlanModeOptimization, closing.Mode)
	assert.Contains(t, closing.Title, "汇总")
	assert.Contains(t, closing.Title, "收口")
	assert.Contains(t, closing.Description, "optimization_result")
	assert.Equal(t, 1, countCommanderSubtasks(got))
}

func TestNormalizeSubtaskPlan_MovesAnExistingCommanderToTheEnd(t *testing.T) {
	plan := []tools.SubtaskInfo{
		{Title: "查日志", Description: "检查日志证据", Mode: tools.PlanModeOptimization, AssignedTo: tools.LogAnalystToolName},
		{Title: "已有收口", Description: "汇总已有证据", Mode: tools.PlanModeOptimization, AssignedTo: tools.CommanderRoleName},
		{Title: "查指标", Description: "检查指标证据", Mode: tools.PlanModeOptimization, AssignedTo: tools.MetricsAnalystToolName},
	}

	got := normalizeSubtaskPlan(plan, tools.PlanModeOptimization, nil)

	require.Len(t, got, 3)
	assert.Equal(t, "查日志", got[0].Title)
	assert.Equal(t, "查指标", got[1].Title)
	assert.Equal(t, "已有收口", got[2].Title)
	assert.Equal(t, tools.CommanderRoleName, got[2].AssignedTo)
	assert.Equal(t, 1, countCommanderSubtasks(got))
}

func TestNormalizeSubtaskPlan_CollapsesDuplicateCommanders(t *testing.T) {
	plan := []tools.SubtaskInfo{
		{Title: "查日志", Description: "检查日志证据", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName},
		{
			Title: "较早收口", Description: "旧收口：核对配置加载与监听状态",
			ExpectedSignal: "确认 443 未监听原因",
			Mode:           tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName,
		},
		{Title: "查指标", Description: "检查指标证据", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName},
		{
			Title: "最终收口", Description: "新收口：汇总证据并调用 diagnosis",
			ExpectedSignal: "形成唯一诊断结论",
			Mode:           tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName,
		},
	}

	got := normalizeSubtaskPlan(plan, tools.PlanModeDiagnosis, nil)

	require.Len(t, got, 3)
	assert.Equal(t, []string{"查日志", "查指标", "最终收口"},
		[]string{got[0].Title, got[1].Title, got[2].Title})
	assert.Equal(t, 1, countCommanderSubtasks(got))
	assert.Equal(t, tools.CommanderRoleName, got[len(got)-1].AssignedTo)
	closing := got[len(got)-1]
	assert.Contains(t, closing.Description, "新收口")
	assert.Contains(t, closing.Description, "较早收口")
	assert.Contains(t, closing.Description, "旧收口")
	assert.Contains(t, closing.ExpectedSignal, "形成唯一诊断结论")
	assert.Contains(t, closing.ExpectedSignal, "确认 443 未监听原因")
}

func TestNormalizeSubtaskPlan_MergesRefinerDuplicateCommanders(t *testing.T) {
	tests := []struct {
		name             string
		planned          []database.Subtask
		operations       []tools.SubtaskOperation
		wantClosingTitle string
		wantDescriptions []string
		wantSignals      []string
	}{
		{
			name: "refiner add creates a second commander",
			planned: []database.Subtask{
				{ID: 1, Title: "查日志", Description: "检查日志证据", PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName},
				{ID: 2, Title: "汇总收口", Description: "汇总已有证据并调用 diagnosis", PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.CommanderRoleName},
			},
			operations: []tools.SubtaskOperation{
				{
					Op: tools.SubtaskOpModify, ID: subtaskPatchID(2),
					Title: "最终收口", Description: "汇总全部取证结果并调用 diagnosis", ExpectedSignal: "形成最终结论",
				},
				{
					Op: tools.SubtaskOpAdd, Title: "补充 443 取证",
					Description: "容器内执行 nginx -T 并核对 443 监听端口", ExpectedSignal: "确认 443 未监听原因",
					Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName,
				},
			},
			wantClosingTitle: "最终收口",
			wantDescriptions: []string{
				"汇总全部取证结果并调用 diagnosis",
				"补充 443 取证",
				"容器内执行 nginx -T 并核对 443 监听端口",
			},
			wantSignals: []string{"形成最终结论", "确认 443 未监听原因"},
		},
		{
			name: "refiner modify promotes another subtask to commander",
			planned: []database.Subtask{
				{ID: 1, Title: "查日志", Description: "检查日志证据", PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.LogAnalystToolName},
				{
					ID: 2, Title: "数据库 CPU 取证", Description: "拉取数据库容器 CPU、QPS 与连接数时序",
					PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.MetricsAnalystToolName,
				},
				{
					ID: 3, Title: "最终收口", Description: "汇总已有证据并调用 diagnosis",
					PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.CommanderRoleName,
				},
			},
			operations: []tools.SubtaskOperation{
				{
					Op: tools.SubtaskOpModify, ID: subtaskPatchID(2),
					AssignedTo: tools.CommanderRoleName, ExpectedSignal: "CPU 与 QPS 同步变化",
				},
				{
					Op: tools.SubtaskOpModify, ID: subtaskPatchID(3),
					Description: "汇总数据库与应用侧证据并调用 diagnosis", ExpectedSignal: "定位慢查询根因",
				},
			},
			wantClosingTitle: "最终收口",
			wantDescriptions: []string{
				"拉取数据库容器 CPU、QPS 与连接数时序",
				"数据库 CPU 取证",
				"汇总数据库与应用侧证据并调用 diagnosis",
			},
			wantSignals: []string{"CPU 与 QPS 同步变化", "定位慢查询根因"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			patched, err := applySubtaskOperations(
				tc.planned,
				tools.SubtaskPatch{Operations: tc.operations},
				subtaskPatchLogger(),
			)
			require.NoError(t, err)

			got := normalizeSubtaskPlan(convertSubtaskInfoPatch(patched), tools.PlanModeDiagnosis, nil)

			require.Len(t, got, 2)
			assert.Equal(t, "查日志", got[0].Title)
			assert.Equal(t, 1, countCommanderSubtasks(got))
			closing := got[len(got)-1]
			assert.Equal(t, tools.CommanderRoleName, closing.AssignedTo)
			assert.Equal(t, tc.wantClosingTitle, closing.Title)
			for _, part := range tc.wantDescriptions {
				assert.Contains(t, closing.Description, part)
			}
			for _, part := range tc.wantSignals {
				assert.Contains(t, closing.ExpectedSignal, part)
			}
		})
	}
}

func TestNormalizeSubtaskPlan_MergedCommandersDoNotDuplicatePersistedHints(t *testing.T) {
	planned := []database.Subtask{
		{
			ID: 1, Title: "Earlier closure",
			Description: "Earlier evidence\n\nExpected signal: early signal\n\nSuggested owner: commander",
			PlanMode:    tools.PlanModeDiagnosis, AssignedRole: tools.CommanderRoleName,
		},
		{
			ID: 2, Title: "Final closure",
			Description: "Final evidence\n\nExpected signal: final signal\n\nSuggested owner: commander",
			PlanMode:    tools.PlanModeDiagnosis, AssignedRole: tools.CommanderRoleName,
		},
		{
			ID: 3, Title: "Check metrics", Description: "Read metrics",
			PlanMode: tools.PlanModeDiagnosis, AssignedRole: tools.MetricsAnalystToolName,
		},
	}

	patched, err := applySubtaskOperations(planned, tools.SubtaskPatch{}, subtaskPatchLogger())
	require.NoError(t, err)
	got := normalizeSubtaskPlan(convertSubtaskInfoPatch(patched), tools.PlanModeDiagnosis, nil)

	require.Len(t, got, 2)
	closing := got[len(got)-1]
	assert.Equal(t, tools.CommanderRoleName, closing.AssignedTo)
	assert.Contains(t, closing.ExpectedSignal, "final signal")
	assert.Contains(t, closing.ExpectedSignal, "early signal")
	assert.NotContains(t, closing.Description, "Expected signal:")
	assert.NotContains(t, closing.Description, "Suggested owner:")

	persisted := closing.PlanDescription("English")
	assert.Equal(t, 1, strings.Count(persisted, "Expected signal:"))
	assert.Equal(t, 1, strings.Count(persisted, "Suggested owner:"))
}

func TestNormalizeSubtaskPlan_FinishedCommanderAtQuotaStopsWithoutAppending(t *testing.T) {
	completed := []database.Subtask{
		{ID: 1, Status: database.SubtaskStatusFinished, AssignedRole: tools.CommanderRoleName},
		{ID: 2, Status: database.SubtaskStatusFinished, AssignedRole: tools.LogAnalystToolName},
		{ID: 3, Status: database.SubtaskStatusFinished, AssignedRole: tools.MetricsAnalystToolName},
		{ID: 4, Status: database.SubtaskStatusFinished, AssignedRole: tools.ChangeAnalystToolName},
		{ID: 5, Status: database.SubtaskStatusFinished, AssignedRole: tools.TriageToolName},
	}
	plan := []tools.SubtaskInfo{{
		Title: "late check", Description: "too late",
		Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
	}}

	got := normalizeSubtaskPlan(plan, tools.PlanModeDiagnosis, completed)

	assert.Empty(t, got)
}

func TestNormalizeSubtaskPlan_EmptyPlanAfterFinishedCommanderStaysEmpty(t *testing.T) {
	completed := []database.Subtask{{
		Status: database.SubtaskStatusFinished, AssignedRole: tools.CommanderRoleName,
	}}

	got := normalizeSubtaskPlan([]tools.SubtaskInfo{}, tools.PlanModeOptimization, completed)

	assert.Empty(t, got)
}

func TestNormalizeSubtaskPlan_FailedCommanderRetryStillHasOneClosure(t *testing.T) {
	plan := []tools.SubtaskInfo{
		{Title: "模型追加的重复收口", Description: "不应产生第二条", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName},
		{Title: "补充指标证据", Description: "检查指标证据", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName},
		{Title: "重试收口", Description: "汇总现有证据后重试", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName},
	}
	completed := []database.Subtask{
		{ID: 1, Status: database.SubtaskStatusFailed, AssignedRole: tools.CommanderRoleName},
		{
			ID: 2, Status: database.SubtaskStatusFinished, AssignedRole: tools.CommanderRoleName,
			Description: "分类并分析监控证据。\n\n" + tools.AutoReassignNotePrefix +
				"log_analyst 的工具表里没有 ops_sandbox，改由 commander 执行（角色能力矩阵）。",
		},
	}

	got := normalizeSubtaskPlan(plan, tools.PlanModeDiagnosis, completed)

	require.Len(t, got, 2)
	assert.Equal(t, []string{"补充指标证据", "重试收口"},
		[]string{got[0].Title, got[1].Title})
	assert.Equal(t, 1, countCommanderSubtasks(got))
	assert.Equal(t, tools.CommanderRoleName, got[len(got)-1].AssignedTo)
}

func TestNormalizeSubtaskPlan_TrimsFiveAnalystsToFourPlusCommander(t *testing.T) {
	plan := []tools.SubtaskInfo{
		{Title: "a1", Description: "d1", Mode: tools.PlanModeOptimization, AssignedTo: tools.LogAnalystToolName},
		{Title: "a2", Description: "d2", Mode: tools.PlanModeOptimization, AssignedTo: tools.MetricsAnalystToolName},
		{Title: "a3", Description: "d3", Mode: tools.PlanModeOptimization, AssignedTo: tools.ChangeAnalystToolName},
		{Title: "a4", Description: "d4", Mode: tools.PlanModeOptimization, AssignedTo: tools.TriageToolName},
		{Title: "a5", Description: "d5", Mode: tools.PlanModeOptimization, AssignedTo: tools.LogAnalystToolName},
	}

	got := normalizeSubtaskPlan(plan, tools.PlanModeOptimization, nil)

	require.Len(t, got, TasksNumberLimit)
	assert.Equal(t, []string{"a1", "a2", "a3", "a4", closingCommanderTitle},
		[]string{got[0].Title, got[1].Title, got[2].Title, got[3].Title, got[4].Title})
	assert.Equal(t, tools.CommanderRoleName, got[4].AssignedTo)
	assert.Equal(t, 1, countCommanderSubtasks(got))
}

func TestNormalizeSubtaskPlan_RefinerDoesNotAppendAfterFinishedCommander(t *testing.T) {
	plan := []tools.SubtaskInfo{
		{Title: "补充指标证据", Description: "检查指标证据", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName},
	}
	completed := []database.Subtask{
		{ID: 1, Status: database.SubtaskStatusFinished, AssignedRole: tools.CommanderRoleName},
	}

	got := normalizeSubtaskPlan(plan, tools.PlanModeOptimization, completed)

	require.Len(t, got, 1)
	assert.Equal(t, "补充指标证据", got[0].Title)
	assert.Equal(t, tools.PlanModeOptimization, got[0].Mode)
	assert.Equal(t, 0, countCommanderSubtasks(got))
}

func TestNormalizeSubtaskPlan_RefinerCapsFollowUpsAfterFinishedCommander(t *testing.T) {
	plan := []tools.SubtaskInfo{
		{Title: "a1", Description: "d1", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName},
		{Title: "a2", Description: "d2", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName},
		{Title: "a3", Description: "d3", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.ChangeAnalystToolName},
		{Title: "a4", Description: "d4", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.TriageToolName},
		{Title: "a5", Description: "d5", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName},
	}
	completed := []database.Subtask{
		{ID: 1, Status: database.SubtaskStatusFinished, AssignedRole: tools.CommanderRoleName},
		{ID: 2, Status: database.SubtaskStatusFinished, AssignedRole: tools.LogAnalystToolName},
		{ID: 3, Status: database.SubtaskStatusFailed, AssignedRole: tools.MetricsAnalystToolName},
	}

	got := normalizeSubtaskPlan(plan, tools.PlanModeDiagnosis, completed)

	require.Len(t, got, TasksNumberLimit-len(completed))
	assert.Equal(t, []string{"a1", "a2"}, []string{got[0].Title, got[1].Title})
}

func TestNormalizeSubtaskPlan_AutoReassignedCommanderIsNotAFinishedClosure(t *testing.T) {
	plan := []tools.SubtaskInfo{
		{Title: "补充指标证据", Description: "检查指标证据", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName},
	}
	completed := []database.Subtask{{
		ID: 1, Status: database.SubtaskStatusFinished, AssignedRole: tools.CommanderRoleName,
		Description: "分析服务监控证据。\n\n" + tools.AutoReassignNotePrefix +
			"log_analyst 的工具表里没有 ops_sandbox，改由 commander 执行（角色能力矩阵）。",
	}}

	got := normalizeSubtaskPlan(plan, tools.PlanModeDiagnosis, completed)

	require.Len(t, got, 2)
	assert.Equal(t, "补充指标证据", got[0].Title)
	assert.Equal(t, closingCommanderTitle, got[1].Title)
	assert.Equal(t, 1, countCommanderSubtasks(got),
		"an auto-reassigned commander subtask must not suppress the real closing commander")
}

func TestNormalizeSubtaskPlan_RefinerDropsCommanderWhenOneAlreadyFinished(t *testing.T) {
	plan := []tools.SubtaskInfo{
		{Title: "补充指标证据", Description: "检查指标证据", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName},
		{Title: "重复收口", Description: "模型仍追加了一个收口", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName},
	}
	completed := []database.Subtask{
		{ID: 1, Status: database.SubtaskStatusFinished, AssignedRole: tools.CommanderRoleName},
	}

	got := normalizeSubtaskPlan(plan, tools.PlanModeOptimization, completed)

	require.Len(t, got, 1)
	assert.Equal(t, "补充指标证据", got[0].Title)
	assert.Equal(t, tools.PlanModeOptimization, got[0].Mode)
	assert.Equal(t, 0, countCommanderSubtasks(got))
}

func TestNormalizeSubtaskPlan_AFailedCommanderDoesNotCountAsFinished(t *testing.T) {
	plan := []tools.SubtaskInfo{
		{Title: "补充指标证据", Description: "检查指标证据", Mode: tools.PlanModeOptimization, AssignedTo: tools.MetricsAnalystToolName},
	}
	completed := []database.Subtask{
		{ID: 1, Status: database.SubtaskStatusFailed, AssignedRole: tools.CommanderRoleName},
	}

	got := normalizeSubtaskPlan(plan, tools.PlanModeOptimization, completed)

	require.Len(t, got, 2)
	assert.Equal(t, tools.CommanderRoleName, got[1].AssignedTo)
	assert.Equal(t, tools.PlanModeOptimization, got[1].Mode)
}

func TestNormalizeSubtaskPlan_EmptyPlanBecomesOneCommander(t *testing.T) {
	for _, plan := range [][]tools.SubtaskInfo{nil, {}} {
		got := normalizeSubtaskPlan(plan, tools.PlanModeOptimization, nil)

		require.Len(t, got, 1)
		assert.Equal(t, tools.CommanderRoleName, got[0].AssignedTo)
		assert.Equal(t, tools.PlanModeOptimization, got[0].Mode)
		assert.Contains(t, got[0].Title, "原始任务")
		assert.Contains(t, got[0].Title, "收口")
		assert.Contains(t, got[0].Description, "optimization_result")
	}
}

func TestNormalizeSubtaskPlan_ExplicitFlowTypeOverridesMixedPlanModes(t *testing.T) {
	tests := []struct {
		name     string
		flowType string
		want     []string
	}{
		{
			name:     "optimization wins over a diagnosis plan",
			flowType: tools.PlanModeOptimization,
			want:     []string{tools.PlanModeOptimization, tools.PlanModeOptimization, tools.PlanModeOptimization},
		},
		{
			name:     "diagnosis wins over an optimization plan",
			flowType: tools.PlanModeDiagnosis,
			want:     []string{tools.PlanModeDiagnosis, tools.PlanModeDiagnosis, tools.PlanModeDiagnosis},
		},
		{
			name:     "auto keeps the plan modes",
			flowType: tools.FlowTypeAuto,
			want:     []string{tools.PlanModeOptimization, tools.PlanModeDiagnosis, tools.PlanModeOptimization},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan := []tools.SubtaskInfo{
				{Title: "a1", Description: "d1", Mode: tools.PlanModeOptimization, AssignedTo: tools.LogAnalystToolName},
				{Title: "a2", Description: "d2", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.MetricsAnalystToolName},
			}

			got := normalizeSubtaskPlan(plan, tc.flowType, nil)

			require.Len(t, got, 3)
			assert.Equal(t, tc.want[0], got[0].Mode)
			assert.Equal(t, tc.want[1], got[1].Mode)
			assert.Equal(t, tc.want[2], got[2].Mode)
		})
	}
}

func TestHasFinishedCommander(t *testing.T) {
	tests := []struct {
		name      string
		completed []database.Subtask
		want      bool
	}{
		{
			name:      "a finished commander counts",
			completed: []database.Subtask{{Status: database.SubtaskStatusFinished, AssignedRole: tools.CommanderRoleName}},
			want:      true,
		},
		{
			name:      "a failed commander does not count",
			completed: []database.Subtask{{Status: database.SubtaskStatusFailed, AssignedRole: tools.CommanderRoleName}},
			want:      false,
		},
		{
			name: "a finished auto-reassigned commander is not a real closure",
			completed: []database.Subtask{{
				Status:       database.SubtaskStatusFinished,
				AssignedRole: tools.CommanderRoleName,
				Description: "检查内核证据。\n\n" + tools.AutoReassignNotePrefix +
					"log_analyst 的工具表里没有 ops_sandbox，改由 commander 执行（角色能力矩阵）。",
			}},
			want: false,
		},
		{
			name:      "a finished analyst does not count",
			completed: []database.Subtask{{Status: database.SubtaskStatusFinished, AssignedRole: tools.LogAnalystToolName}},
			want:      false,
		},
		{
			name:      "no completed subtasks",
			completed: nil,
			want:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, hasFinishedCommander(tc.completed))
		})
	}
}
