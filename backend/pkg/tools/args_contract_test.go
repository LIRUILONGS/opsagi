package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestArgs_SubtaskInfos_AcceptsDoubleEncodedChineseJSON(t *testing.T) {
	plan := `[{"mode":"diagnosis","title":"检查中文日志","description":"在容器日志里查找中文报错模板"}]`
	payload, err := json.Marshal(map[string]any{
		"subtasks": plan,
		"message":  "计划",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var parsed SubtaskList
	if err := json.Unmarshal(payload, &parsed); err != nil {
		t.Fatalf("double-encoded plan was refused: %v", err)
	}
	if len(parsed.Subtasks) != 1 || parsed.Subtasks[0].Title != "检查中文日志" {
		t.Fatalf("parsed plan = %+v", parsed.Subtasks)
	}
}

func TestArgs_SubtaskInfos_AcceptsTripleEncodedJSON(t *testing.T) {
	plan := `[{"mode":"diagnosis","title":"triple","description":"three layers"}]`
	once, _ := json.Marshal(plan)
	payload, err := json.Marshal(map[string]any{
		"subtasks": string(once),
		"message":  "plan",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var parsed SubtaskList
	if err := json.Unmarshal(payload, &parsed); err != nil {
		t.Fatalf("triple-encoded plan was refused: %v", err)
	}
	if len(parsed.Subtasks) != 1 || parsed.Subtasks[0].Title != "triple" {
		t.Fatalf("parsed plan = %+v", parsed.Subtasks)
	}
}

func TestArgs_SubtaskInfos_AcceptsAnObjectEnvelopeAroundTheArray(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"subtasks": `{"subtasks":[{"mode":"diagnosis","title":"wrapped","description":"inside an object"}]}`,
		"message":  "plan",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var parsed SubtaskList
	if err := json.Unmarshal(payload, &parsed); err != nil {
		t.Fatalf("object-envelope plan was refused: %v", err)
	}
	if len(parsed.Subtasks) != 1 || parsed.Subtasks[0].Title != "wrapped" {
		t.Fatalf("parsed plan = %+v", parsed.Subtasks)
	}
}

func TestArgs_SubtaskInfos_AcceptsADirectObjectEnvelope(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"subtasks": map[string]any{
			"subtasks": []map[string]any{{"mode": "diagnosis", "title": "direct", "description": "object envelope"}},
		},
		"message": "plan",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var parsed SubtaskList
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		t.Fatalf("direct object envelope was refused: %v", err)
	}
	if len(parsed.Subtasks) != 1 || parsed.Subtasks[0].Title != "direct" {
		t.Fatalf("parsed plan = %+v", parsed.Subtasks)
	}
}

func TestArgs_SubtaskInfos_AcceptsSurroundingProseAroundTheArray(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"subtasks": "Here is the plan: [{\"mode\":\"diagnosis\",\"title\":\"prose\",\"description\":\"surrounded\"}] as requested",
		"message":  "plan",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var parsed SubtaskList
	if err := json.Unmarshal(payload, &parsed); err != nil {
		t.Fatalf("surrounded plan was refused: %v", err)
	}
	if len(parsed.Subtasks) != 1 || parsed.Subtasks[0].Title != "prose" {
		t.Fatalf("parsed plan = %+v", parsed.Subtasks)
	}
}

func TestArgs_SubtaskInfos_RecordsAutomaticReassignment(t *testing.T) {
	payload := `{
		"subtasks": [{"mode":"diagnosis","title":"lock","description":"use ops_exec to query pg_locks for a waiting session","assigned_to":"log_analyst"}],
		"message": "plan"
	}`

	var parsed SubtaskList
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed.Subtasks[0].AssignedTo != TriageToolName {
		t.Fatalf("assigned_to = %q, want %q", parsed.Subtasks[0].AssignedTo, TriageToolName)
	}
	if !strings.Contains(parsed.Subtasks[0].Description, AutoReassignNotePrefix) {
		t.Fatalf("reassignment reason missing: %q", parsed.Subtasks[0].Description)
	}
}
