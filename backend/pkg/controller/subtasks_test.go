package controller

import (
	"context"
	"errors"
	"testing"

	"opsagi/pkg/database"
	"opsagi/pkg/providers"
	"opsagi/pkg/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type roleCaptureQuerier struct {
	database.Querier
	created  []database.CreateSubtaskParams
	subtasks []database.Subtask
	deleted  [][]int64
}

func (q *roleCaptureQuerier) CreateSubtask(
	ctx context.Context,
	arg database.CreateSubtaskParams,
) (database.Subtask, error) {
	q.created = append(q.created, arg)

	return database.Subtask{
		ID:           int64(len(q.created)),
		Status:       arg.Status,
		Title:        arg.Title,
		Description:  arg.Description,
		TaskID:       arg.TaskID,
		PlanMode:     arg.PlanMode,
		AssignedRole: arg.AssignedRole,
	}, nil
}

func (q *roleCaptureQuerier) GetTaskSubtasks(context.Context, int64) ([]database.Subtask, error) {
	return q.subtasks, nil
}

func (q *roleCaptureQuerier) DeleteSubtasks(_ context.Context, ids []int64) error {
	q.deleted = append(q.deleted, ids)

	return nil
}

func TestCreatePlannedSubtask_PersistsTheAssignedRole(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		assigned string
		want     string
	}{
		{"an analyst owner is persisted", tools.LogAnalystToolName, tools.LogAnalystToolName},
		{"a commander owner is persisted", tools.CommanderRoleName, tools.CommanderRoleName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &roleCaptureQuerier{}
			stc := &subtaskController{taskCtx: &TaskContext{
				TaskID: 5,
				FlowContext: FlowContext{
					DB:       q,
					Provider: generatorFakeProvider{},
				},
			}}

			err := stc.createPlannedSubtask(context.Background(), tools.SubtaskInfo{
				Title:       "Inspect the checkout service",
				Description: "Find the first error after the alert window opens",
				Mode:        tools.PlanModeDiagnosis,
				AssignedTo:  tc.assigned,
			})

			require.NoError(t, err)
			require.Len(t, q.created, 1)
			assert.Equal(t, tc.want, q.created[0].AssignedRole)
		})
	}
}

func TestCreatePlannedSubtask_RejectsMissingAndUnknownOwner(t *testing.T) {
	t.Parallel()

	for _, assigned := range []string{"", "   ", "wizard"} {
		t.Run("owner="+assigned, func(t *testing.T) {
			t.Parallel()

			q := &roleCaptureQuerier{}
			stc := &subtaskController{taskCtx: &TaskContext{
				TaskID: 5,
				FlowContext: FlowContext{
					DB:       q,
					Provider: generatorFakeProvider{},
				},
			}}

			err := stc.createPlannedSubtask(context.Background(), tools.SubtaskInfo{
				Title:       "Inspect the checkout service",
				Description: "Find the first error after the alert window opens",
				Mode:        tools.PlanModeDiagnosis,
				AssignedTo:  assigned,
			})

			require.Error(t, err)
			assert.Contains(t, err.Error(), "assigned_to")
			assert.Empty(t, q.created, "an invalid owner must not be silently persisted as commander")
		})
	}
}

func TestGenerateSubtasks_ExplicitEmptyPlanFallsBackToCommanderClosure(t *testing.T) {
	t.Parallel()

	q := &roleCaptureQuerier{}
	stc := &subtaskController{taskCtx: &TaskContext{
		TaskID:    5,
		TaskTitle: "checkout outage",
		TaskInput: "Check the checkout service and report what you find",
		FlowContext: FlowContext{
			DB:       q,
			Provider: generatorFakeProvider{plan: []tools.SubtaskInfo{}},
		},
	}}

	require.NoError(t, stc.GenerateSubtasks(context.Background()))
	require.Len(t, q.created, 1)
	assert.Equal(t, tools.CommanderRoleName, q.created[0].AssignedRole)
	assert.Equal(t, tools.PlanModeDiagnosis, q.created[0].PlanMode)
	assert.Contains(t, q.created[0].Description, "Check the checkout service and report what you find")
	assert.Contains(t, q.created[0].Description, "Suggested owner: commander")
}

func TestGenerateSubtasks_RejectsInvalidOrDuplicateCommanderPlans(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		plan    []tools.SubtaskInfo
		wantErr string
	}{
		{
			name: "an empty owner",
			plan: []tools.SubtaskInfo{{
				Title: "logs", Description: "inspect logs", Mode: tools.PlanModeDiagnosis,
			}},
			wantErr: "assigned_to",
		},
		{
			name: "an unknown owner",
			plan: []tools.SubtaskInfo{{
				Title: "logs", Description: "inspect logs", Mode: tools.PlanModeDiagnosis,
				AssignedTo: "wizard",
			}},
			wantErr: "不是可用的执行者",
		},
		{
			name: "duplicate commander closures",
			plan: []tools.SubtaskInfo{
				{Title: "closer 1", Description: "first", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName},
				{Title: "closer 2", Description: "second", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName},
			},
			wantErr: "只允许一条 commander",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &roleCaptureQuerier{}
			stc := &subtaskController{taskCtx: &TaskContext{
				TaskID: 5,
				FlowContext: FlowContext{
					DB:       q,
					Provider: generatorFakeProvider{plan: tc.plan},
				},
			}}

			err := stc.GenerateSubtasks(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Empty(t, q.created, "a rejected plan must not write any subtask")
		})
	}
}

func TestRefineSubtasks_RejectsInvalidPlanBeforeDeletingExistingRows(t *testing.T) {
	q := &roleCaptureQuerier{subtasks: []database.Subtask{{
		ID: 7, TaskID: 5, Status: database.SubtaskStatusCreated, AssignedRole: tools.LogAnalystToolName,
	}}}
	stc := NewSubtaskController(&TaskContext{
		TaskID: 5,
		FlowContext: FlowContext{
			DB: q,
			Provider: generatorFakeProvider{refined: []tools.SubtaskInfo{
				{Title: "closer 1", Description: "first", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName},
				{Title: "closer 2", Description: "second", Mode: tools.PlanModeDiagnosis, AssignedTo: tools.CommanderRoleName},
			}},
		},
	})

	err := stc.RefineSubtasks(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "只允许一条 commander")
	assert.Empty(t, q.deleted, "an invalid refined plan must not delete the existing plan")
	assert.Empty(t, q.created)
}

func TestRefineSubtasks_LeavesAnUnchangedPlanUntouched(t *testing.T) {
	info := tools.SubtaskInfo{
		Title:          "Inspect the dependency call",
		Description:    "Read the first upstream error after the alert window opens.",
		Mode:           tools.PlanModeDiagnosis,
		AssignedTo:     tools.LogAnalystToolName,
		ExpectedSignal: "connection refused",
	}
	subtasks := []database.Subtask{{
		ID: 7, TaskID: 5, Status: database.SubtaskStatusCreated,
		Title:        info.Title,
		Description:  info.PlanDescription("English"),
		PlanMode:     info.Mode,
		AssignedRole: info.AssignedTo,
	}}
	q := &roleCaptureQuerier{subtasks: subtasks}
	stc := NewSubtaskController(&TaskContext{
		TaskID: 5,
		FlowContext: FlowContext{
			DB:       q,
			Provider: generatorFakeProvider{refined: []tools.SubtaskInfo{info}},
		},
	})

	require.NoError(t, stc.RefineSubtasks(context.Background()))

	assert.Empty(t, q.deleted, "an unchanged refinement must not delete and recreate rows")
	assert.Empty(t, q.created, "an unchanged refinement must not churn subtask ids")
}

func TestRefineSubtasks_RewritesThePlanWhenItsOrderChanges(t *testing.T) {
	first := tools.SubtaskInfo{
		Title: "Check logs", Description: "Look for upstream failures.",
		Mode: tools.PlanModeDiagnosis, AssignedTo: tools.LogAnalystToolName,
	}
	second := tools.SubtaskInfo{
		Title: "Check impact scope", Description: "Confirm the affected traffic path.",
		Mode: tools.PlanModeDiagnosis, AssignedTo: tools.TriageToolName,
	}
	existing := []database.Subtask{
		{
			ID: 7, TaskID: 5, Status: database.SubtaskStatusCreated,
			Title: first.Title, Description: first.PlanDescription("English"),
			PlanMode: first.Mode, AssignedRole: first.AssignedTo,
		},
		{
			ID: 8, TaskID: 5, Status: database.SubtaskStatusCreated,
			Title: second.Title, Description: second.PlanDescription("English"),
			PlanMode: second.Mode, AssignedRole: second.AssignedTo,
		},
	}
	q := &roleCaptureQuerier{subtasks: existing}
	stc := NewSubtaskController(&TaskContext{
		TaskID: 5,
		FlowContext: FlowContext{
			DB:       q,
			Provider: generatorFakeProvider{refined: []tools.SubtaskInfo{second, first}},
		},
	})

	require.NoError(t, stc.RefineSubtasks(context.Background()))

	require.Len(t, q.deleted, 1)
	assert.Equal(t, []int64{7, 8}, q.deleted[0], "a reordered plan has to rewrite the rows whose ids encode order")
	require.Len(t, q.created, 2)
	assert.Equal(t, second.Title, q.created[0].Title)
	assert.Equal(t, first.Title, q.created[1].Title)
}

func TestClaimPlanned_TakesEachSubtasksOnceAndNoMoreThanTheLimit(t *testing.T) {
	planned := []database.Subtask{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
	claimed := map[int64]struct{}{2: {}}

	first := claimPlanned(planned, claimed, 2)
	if len(first) != 2 || first[0].ID != 1 || first[1].ID != 3 {
		t.Fatalf("first batch = %v, want the first two unclaimed entries in plan order", first)
	}

	for _, subtask := range first {
		claimed[subtask.ID] = struct{}{}
	}

	second := claimPlanned(planned, claimed, 2)
	if len(second) != 1 || second[0].ID != 4 {
		t.Fatalf("second batch = %v, want what is left", second)
	}

	claimed[4] = struct{}{}

	if third := claimPlanned(planned, claimed, 2); len(third) != 0 {
		t.Fatalf("a fully claimed plan must hand out nothing, got %v", third)
	}
}

func TestClaimPlanned_AsksForNothingWhenTheBatchSizeIsNotPositive(t *testing.T) {
	planned := []database.Subtask{{ID: 1}}

	for _, limit := range []int{0, -1} {
		if got := claimPlanned(planned, map[int64]struct{}{}, limit); len(got) != 0 {
			t.Errorf("limit %d returned %v", limit, got)
		}
	}
}

type popFakeQuerier struct {
	database.Querier

	planned []database.Subtask
}

func (q *popFakeQuerier) GetTaskPlannedSubtasks(context.Context, int64) ([]database.Subtask, error) {
	return q.planned, nil
}

type popFakeProvider struct {
	providers.FlowProvider

	err    error
	failID int64
}

func (p *popFakeProvider) PrepareAgentChain(
	ctx context.Context, _, subtaskID int64,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if p.err != nil && (p.failID == 0 || p.failID == subtaskID) {
		return 0, p.err
	}

	return subtaskID + 1000, nil
}

func TestPopSubtasks_ReleasesAClaimWhenWorkerCreationFails(t *testing.T) {
	q := &popFakeQuerier{planned: []database.Subtask{{
		ID: 7, TaskID: 5, Status: database.SubtaskStatusCreated, AssignedRole: tools.LogAnalystToolName,
	}}}
	provider := &popFakeProvider{err: errors.New("agent chain setup failed")}
	stc := NewSubtaskController(&TaskContext{
		TaskID:      5,
		FlowContext: FlowContext{DB: q, Provider: provider},
	}).(*subtaskController)

	_, err := stc.PopSubtasks(context.Background(), nil, 1)

	require.ErrorContains(t, err, "agent chain setup failed")
	assert.NotContains(t, stc.claimed, int64(7),
		"the failed subtask must stay claimable for the next round")

	provider.err = nil
	workers, err := stc.PopSubtasks(context.Background(), nil, 1)

	require.NoError(t, err)
	require.Len(t, workers, 1)
	assert.Equal(t, int64(7), workers[0].GetSubtaskID())
	assert.Contains(t, stc.claimed, int64(7))
}

// A batch that fails while creating one worker must release every claim it
// took, not just the failing one. Workers created earlier in the loop were
// never returned to Run; retaining their claims hides their still-created rows
// from the next Pop and the plan can never drain.
func TestPopSubtasks_ReleasesEarlierClaimsWhenALaterWorkerFails(t *testing.T) {
	q := &popFakeQuerier{planned: []database.Subtask{
		{ID: 7, TaskID: 5, Status: database.SubtaskStatusCreated, AssignedRole: tools.LogAnalystToolName},
		{ID: 8, TaskID: 5, Status: database.SubtaskStatusCreated, AssignedRole: tools.LogAnalystToolName},
		{ID: 9, TaskID: 5, Status: database.SubtaskStatusCreated, AssignedRole: tools.LogAnalystToolName},
	}}
	provider := &popFakeProvider{
		err:    errors.New("agent chain setup failed"),
		failID: 8,
	}
	stc := NewSubtaskController(&TaskContext{
		TaskID:      5,
		FlowContext: FlowContext{DB: q, Provider: provider},
	}).(*subtaskController)

	_, err := stc.PopSubtasks(context.Background(), nil, 3)

	require.ErrorContains(t, err, "agent chain setup failed")
	assert.Empty(t, stc.claimed,
		"every claim taken by the failed batch must be released for the retry")

	provider.err = nil
	provider.failID = 0
	workers, err := stc.PopSubtasks(context.Background(), nil, 3)

	require.NoError(t, err)
	require.Len(t, workers, 3, "the retry must return the earlier worker too")
	assert.Equal(t, []int64{7, 8, 9}, []int64{
		workers[0].GetSubtaskID(),
		workers[1].GetSubtaskID(),
		workers[2].GetSubtaskID(),
	})
}
