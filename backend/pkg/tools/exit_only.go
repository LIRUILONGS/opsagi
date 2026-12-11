package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"opsagi/pkg/schema"

	"github.com/vxcontrol/langchaingo/llms"
)

// ExitOnlyExecutor narrows an agent to the tools that end its work. It is used
// after an agent spends its wall-clock budget: the agent keeps its exit tool and
// loses every way to keep investigating, so a slow gateway cannot turn a bounded
// diagnosis into an unbounded probe loop.
type ExitOnlyExecutor struct {
	inner   ContextToolsExecutor
	allowed map[string]struct{}
	names   []string
}

// NewExitOnlyExecutor wraps inner so only its barrier tools remain callable.
func NewExitOnlyExecutor(inner ContextToolsExecutor) ContextToolsExecutor {
	names := inner.GetBarrierToolNames()
	allowed := make(map[string]struct{}, len(names))
	for _, name := range names {
		allowed[name] = struct{}{}
	}

	return &ExitOnlyExecutor{inner: inner, allowed: allowed, names: names}
}

func (e *ExitOnlyExecutor) Tools() []llms.Tool {
	all := e.inner.Tools()
	out := make([]llms.Tool, 0, len(e.allowed))

	for _, tool := range all {
		if tool.Function == nil {
			continue
		}
		if _, ok := e.allowed[tool.Function.Name]; ok {
			out = append(out, tool)
		}
	}

	return out
}

// Execute answers a hidden tool with guidance instead of running it. A tool
// result is the one channel the model always reads; returning an error here
// would send the call through the argument fixer and spend the budget the
// wrapper exists to protect.
func (e *ExitOnlyExecutor) Execute(
	ctx context.Context, streamID int64, id, name, obsName, thinking string, args json.RawMessage,
) (string, error) {
	if _, ok := e.allowed[name]; !ok {
		return fmt.Sprintf(
			"时间预算已到：工具 %s 已不可用，请立即调用收尾工具 %s 给出结论。",
			name, strings.Join(e.names, "、"),
		), nil
	}

	return e.inner.Execute(ctx, streamID, id, name, obsName, thinking, args)
}

func (e *ExitOnlyExecutor) IsBarrierFunction(name string) bool {
	return e.inner.IsBarrierFunction(name)
}

func (e *ExitOnlyExecutor) IsFunctionExists(name string) bool {
	_, ok := e.allowed[name]
	return ok
}

func (e *ExitOnlyExecutor) GetBarrierToolNames() []string {
	return e.inner.GetBarrierToolNames()
}

func (e *ExitOnlyExecutor) GetBarrierTools() []FunctionInfo {
	return e.inner.GetBarrierTools()
}

func (e *ExitOnlyExecutor) GetToolSchema(name string) (*schema.Schema, error) {
	return e.inner.GetToolSchema(name)
}
