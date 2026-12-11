package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"opsagi/pkg/schema"

	"github.com/vxcontrol/langchaingo/llms"
)

type exitOnlyFakeExecutor struct {
	tools    []llms.Tool
	barriers []string
	executed []string
}

func (f *exitOnlyFakeExecutor) Tools() []llms.Tool { return f.tools }

func (f *exitOnlyFakeExecutor) Execute(
	_ context.Context, _ int64, _, name, _, _ string, _ json.RawMessage,
) (string, error) {
	f.executed = append(f.executed, name)
	return "inner:" + name, nil
}

func (f *exitOnlyFakeExecutor) IsBarrierFunction(name string) bool {
	return slices.Contains(f.barriers, name)
}

func (f *exitOnlyFakeExecutor) IsFunctionExists(name string) bool {
	for _, tool := range f.tools {
		if tool.Function != nil && tool.Function.Name == name {
			return true
		}
	}

	return false
}

func (f *exitOnlyFakeExecutor) GetBarrierToolNames() []string { return f.barriers }

func (f *exitOnlyFakeExecutor) GetBarrierTools() []FunctionInfo { return nil }

func (f *exitOnlyFakeExecutor) GetToolSchema(string) (*schema.Schema, error) {
	return &schema.Schema{}, nil
}

func toolNames(tools []llms.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Function != nil {
			names = append(names, tool.Function.Name)
		}
	}

	return names
}

func TestExitOnlyExecutor_KeepsOnlyBarrierTools(t *testing.T) {
	inner := &exitOnlyFakeExecutor{
		tools: []llms.Tool{
			{Function: &llms.FunctionDefinition{Name: "ops_exec"}},
			{Function: &llms.FunctionDefinition{Name: "diagnosis_result"}},
		},
		barriers: []string{"diagnosis_result"},
	}
	wrapped := NewExitOnlyExecutor(inner)

	if got, want := toolNames(wrapped.Tools()), []string{"diagnosis_result"}; !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	if wrapped.IsFunctionExists("ops_exec") {
		t.Fatal("a hidden tool still reports as existing")
	}
	if !wrapped.IsFunctionExists("diagnosis_result") {
		t.Fatal("the exit tool was filtered out")
	}
}

func TestExitOnlyExecutor_AnswersAHiddenCallWithoutRunningIt(t *testing.T) {
	inner := &exitOnlyFakeExecutor{barriers: []string{"diagnosis_result"}}
	wrapped := NewExitOnlyExecutor(inner)

	got, err := wrapped.Execute(context.Background(), 1, "call-1", "ops_exec", "ops_exec", "", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("a hidden call must be answered, not failed: %v", err)
	}
	if !strings.Contains(got, "ops_exec") || !strings.Contains(got, "diagnosis_result") {
		t.Fatalf("guidance = %q, want it to name the hidden tool and the exit", got)
	}
	if len(inner.executed) != 0 {
		t.Fatalf("the hidden tool ran anyway: %v", inner.executed)
	}

	got, err = wrapped.Execute(context.Background(), 1, "call-2", "diagnosis_result", "diagnosis_result", "", json.RawMessage(`{}`))
	if err != nil || got != "inner:diagnosis_result" {
		t.Fatalf("the exit tool did not reach the inner executor: %q, %v", got, err)
	}
}
