package providers

import (
	"fmt"
	"strings"
	"testing"

	"opsagi/pkg/database"
	"opsagi/pkg/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBoundRefinerCompleted_ClipsResultsAndKeepsCommanderWithinQuota(t *testing.T) {
	completed := make([]database.Subtask, 0, 12)
	for i := 1; i <= 11; i++ {
		completed = append(completed, database.Subtask{
			ID:           int64(i),
			Status:       database.SubtaskStatusFinished,
			AssignedRole: tools.LogAnalystToolName,
			Title:        fmt.Sprintf("finding %d", i),
			Result:       strings.Repeat("证", refinerCompletedResultRuneLimit+50),
		})
	}
	completed = append(completed, database.Subtask{
		ID:           12,
		Status:       database.SubtaskStatusFinished,
		AssignedRole: tools.CommanderRoleName,
		Title:        "closing conclusion",
		Result:       "root cause is x",
	})

	got := boundRefinerCompleted(completed)

	require.Len(t, got, refinerCompletedMaxEntries)
	assert.Equal(t, "closing conclusion", got[len(got)-1].Title,
		"the finished commander conclusion must survive trimming")
	assert.Equal(t, int64(12), got[len(got)-1].ID)
	for _, subtask := range got {
		assert.LessOrEqual(t, len([]rune(subtask.Result)), refinerCompletedResultRuneLimit)
	}
	assert.Equal(t, "finding 3", got[0].Title, "older non-commander entries are dropped first")
}

func TestBoundRefinerCompleted_KeepsAllWhenUnderQuota(t *testing.T) {
	completed := []database.Subtask{
		{ID: 1, Title: "a", Result: "short"},
		{ID: 2, Title: "b", Result: strings.Repeat("x", refinerCompletedResultRuneLimit+10)},
	}

	got := boundRefinerCompleted(completed)

	require.Len(t, got, 2)
	assert.Equal(t, "short", got[0].Result)
	assert.LessOrEqual(t, len([]rune(got[1].Result)), refinerCompletedResultRuneLimit)
	assert.Empty(t, boundRefinerCompleted(nil))
}

func TestBoundRefinerTasks_ClipsAndKeepsNewest(t *testing.T) {
	tasks := make([]database.Task, 0, 8)
	for i := 1; i <= 8; i++ {
		tasks = append(tasks, database.Task{
			ID:     int64(i),
			Title:  fmt.Sprintf("task %d", i),
			Result: strings.Repeat("y", refinerPreviousTaskResultLimit+20),
		})
	}

	got := boundRefinerTasks(tasks)

	require.Len(t, got, refinerPreviousTaskMaxEntries)
	assert.Equal(t, int64(3), got[0].ID)
	assert.Equal(t, int64(8), got[len(got)-1].ID)
	for _, task := range got {
		assert.LessOrEqual(t, len([]rune(task.Result)), refinerPreviousTaskResultLimit)
	}
	assert.Empty(t, boundRefinerTasks(nil))
}
