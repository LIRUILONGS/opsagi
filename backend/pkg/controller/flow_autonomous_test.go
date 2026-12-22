package controller

import (
	"context"
	"testing"

	"opsagi/pkg/database"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFlowWorker_failAutonomousFlow_ClosesTaskAndOpenSubtasks(t *testing.T) {
	q := &finishFakeQuerier{
		flow: database.Flow{ID: 9, Status: database.FlowStatusRunning},
		tasks: []database.Task{{
			ID:     5,
			Status: database.TaskStatusRunning,
		}},
		subtasks: map[int64][]database.Subtask{
			5: {{ID: 11, Status: database.SubtaskStatusRunning}},
		},
	}
	executor := &callerFakeExecutor{}
	fw := &flowWorker{
		flowCtx: &FlowContext{DB: q, FlowID: 9, EffectiveMode: "autonomous", Publisher: &cascadeFakePublisher{}, Executor: executor},
		logger:  logrus.WithField("flow_id", 9),
	}

	require.True(t, fw.failAutonomousFlow(context.Background(), 5, "gateway connection error"))

	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, database.TaskStatusFailed, q.taskStatus[0].Status)
	require.NotEmpty(t, q.taskResult)
	assert.Contains(t, q.taskResult[0].Result, "gateway connection error")
	require.Len(t, q.subtaskStatus, 1)
	assert.Equal(t, database.SubtaskStatusFailed, q.subtaskStatus[0].Status)
	require.NotEmpty(t, q.flowStatus)
	assert.Equal(t, database.FlowStatusFailed, q.flowStatus[len(q.flowStatus)-1].Status)
	assert.True(t, executor.released, "a failed autonomous flow must release its terminal container")
}

func TestFlowWorker_failAutonomousFlow_LeavesHITLWaiting(t *testing.T) {
	q := &finishFakeQuerier{
		flow: database.Flow{ID: 9, Status: database.FlowStatusRunning},
		tasks: []database.Task{{
			ID:     5,
			Status: database.TaskStatusRunning,
		}},
	}
	fw := &flowWorker{
		flowCtx: &FlowContext{DB: q, FlowID: 9, EffectiveMode: "hitl", Publisher: &cascadeFakePublisher{}},
		logger:  logrus.WithField("flow_id", 9),
	}

	require.False(t, fw.failAutonomousFlow(context.Background(), 5, "model refused the call"))
	assert.Empty(t, q.taskStatus)
	assert.Empty(t, q.flowStatus)
}

func TestFlowWorker_finalizeAutonomousStop_ClosesEveryOpenTask(t *testing.T) {
	q := &finishFakeQuerier{
		flow: database.Flow{ID: 9, Status: database.FlowStatusRunning},
		tasks: []database.Task{
			{ID: 5, Status: database.TaskStatusRunning},
			{ID: 6, Status: database.TaskStatusFinished, Result: "already concluded"},
		},
		subtasks: map[int64][]database.Subtask{
			5: {{ID: 11, Status: database.SubtaskStatusRunning}},
		},
	}
	executor := &callerFakeExecutor{}
	fw := &flowWorker{
		flowCtx: &FlowContext{DB: q, FlowID: 9, EffectiveMode: "autonomous", Publisher: &cascadeFakePublisher{}, Executor: executor},
		logger:  logrus.WithField("flow_id", 9),
	}

	fw.finalizeAutonomousStop(context.Background())

	require.Len(t, q.taskStatus, 1)
	assert.Equal(t, int64(5), q.taskStatus[0].ID)
	assert.Equal(t, database.TaskStatusFailed, q.taskStatus[0].Status)
	assert.NotContains(t, q.taskStatus, database.UpdateTaskStatusParams{Status: database.TaskStatusFailed, ID: 6})
	require.Len(t, q.subtaskStatus, 1)
	assert.Equal(t, database.SubtaskStatusFailed, q.subtaskStatus[0].Status)
	require.NotEmpty(t, q.flowStatus)
	assert.Equal(t, database.FlowStatusFailed, q.flowStatus[len(q.flowStatus)-1].Status)
	assert.True(t, executor.released, "a stopped autonomous flow must release its terminal container")
}
