package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newOutcomeTestExecutor(handler ExecutorHandler) *customExecutor {
	return &customExecutor{
		flowID:   1,
		mlp:      &executorMsgLog{},
		tclp:     &executorToolCallLog{},
		replacer: identityReplacer{},
		handlers: map[string]ExecutorHandler{DiagnosisToolName: handler},
		barriers: map[string]struct{}{DiagnosisToolName: {}},
	}
}

func TestCustomExecutor_ToolCallAccepted_ReportsWhetherHandlerCommitted(t *testing.T) {
	tests := []struct {
		name         string
		handler      ExecutorHandler
		wantAnswer   string
		wantAccepted bool
	}{
		{
			name: "a committed handler is accepted",
			handler: func(context.Context, string, json.RawMessage) (string, error) {
				return "function diagnosis successfully processed arguments", nil
			},
			wantAnswer:   "function diagnosis successfully processed arguments",
			wantAccepted: true,
		},
		{
			name: "a refusal is not accepted",
			handler: func(context.Context, string, json.RawMessage) (string, error) {
				return "", Refuse("evidence[0].query 没有点名工具")
			},
			wantAnswer:   "evidence[0].query 没有点名工具",
			wantAccepted: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ce := newOutcomeTestExecutor(tt.handler)

			answer, err := ce.Execute(
				context.Background(), 1, "call-1", DiagnosisToolName, DiagnosisToolName, "", json.RawMessage(`{}`),
			)
			require.NoError(t, err)
			assert.Equal(t, tt.wantAnswer, answer)

			accepted, known := ce.ToolCallAccepted("call-1", DiagnosisToolName)
			require.True(t, known)
			assert.Equal(t, tt.wantAccepted, accepted)
		})
	}
}

func TestCustomExecutor_ToolCallAccepted_FieldBreakerIsNotAcceptedUntilARetryCommits(t *testing.T) {
	accept := false
	calls := 0
	ce := newOutcomeTestExecutor(func(context.Context, string, json.RawMessage) (string, error) {
		calls++
		if accept {
			return "function diagnosis successfully processed arguments", nil
		}
		return "", errors.New("root_cause 为空")
	})

	_, err := ce.Execute(
		context.Background(), 1, "call-1", DiagnosisToolName, DiagnosisToolName, "", json.RawMessage(`{}`),
	)
	require.Error(t, err)
	accepted, known := ce.ToolCallAccepted("call-1", DiagnosisToolName)
	require.True(t, known)
	assert.False(t, accepted, "a handler error is not a committed exit")

	answer, err := ce.Execute(
		context.Background(), 1, "call-2", DiagnosisToolName, DiagnosisToolName, "", json.RawMessage(`{}`),
	)
	require.NoError(t, err)
	assert.Contains(t, answer, "已熔断")
	accepted, known = ce.ToolCallAccepted("call-2", DiagnosisToolName)
	require.True(t, known)
	assert.False(t, accepted, "a field-breaker answer is a recoverable hint, not a submitted exit")

	accept = true
	answer, err = ce.Execute(
		context.Background(), 1, "call-3", DiagnosisToolName, DiagnosisToolName, "", json.RawMessage(`{}`),
	)
	require.NoError(t, err)
	assert.Equal(t, "function diagnosis successfully processed arguments", answer)
	accepted, known = ce.ToolCallAccepted("call-3", DiagnosisToolName)
	require.True(t, known)
	assert.True(t, accepted, "the retry that finally commits must be accepted")

	_, known = ce.ToolCallAccepted("call-3", OptimizationResultToolName)
	assert.False(t, known, "an outcome belongs to the tool that was actually called")
	assert.Equal(t, 3, calls)
}

func TestCustomExecutor_ToolCallAccepted_UnknownToolIsNotAccepted(t *testing.T) {
	ce := &customExecutor{
		handlers: map[string]ExecutorHandler{},
		barriers: map[string]struct{}{DiagnosisToolName: {}},
	}

	answer, err := ce.Execute(
		context.Background(), 1, "call-1", DiagnosisToolName, DiagnosisToolName, "", json.RawMessage(`{}`),
	)
	require.NoError(t, err)
	assert.Contains(t, answer, "not found")

	accepted, known := ce.ToolCallAccepted("call-1", DiagnosisToolName)
	require.True(t, known)
	assert.False(t, accepted, "an unregistered tool did not commit an exit")
}
