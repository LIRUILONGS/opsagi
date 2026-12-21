package tools

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// FieldFailureThreshold is the number of consecutive failures on one field
// after which the executor stops feeding the same mistake to the arg fixer.
const FieldFailureThreshold = 2

type fieldFailure struct {
	field string
	count int
}

// FieldFailureBreaker remembers the last field that failed for each tool. A
// retry loop that keeps asking the model to repair the same field spends turns
// without new information; after the threshold the executor answers with the
// minimal legal shape instead of another fixer round.
type FieldFailureBreaker struct {
	mu     sync.Mutex
	byTool map[string]fieldFailure
}

// NewFieldFailureBreaker builds an empty breaker.
func NewFieldFailureBreaker() *FieldFailureBreaker {
	return &FieldFailureBreaker{byTool: make(map[string]fieldFailure)}
}

// Record notes one tool error and reports the field it names. The count is
// consecutive: a different field for the same tool starts again at one.
func (b *FieldFailureBreaker) Record(tool string, err error) (field string, count int, tripped bool) {
	if b == nil {
		return "", 0, false
	}
	if !repairableToolError(err) {
		return "", 0, false
	}

	field = fieldFromError(err)
	if field == "" {
		field = "arguments"
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.byTool == nil {
		b.byTool = make(map[string]fieldFailure)
	}

	previous := b.byTool[tool]
	if previous.field == field {
		count = previous.count + 1
	} else {
		count = 1
	}
	b.byTool[tool] = fieldFailure{field: field, count: count}

	return field, count, count >= FieldFailureThreshold
}

// repairableToolError separates an argument or schema mistake the model can fix
// from a transport, database, policy or environment failure that will repeat no
// matter how it rewrites the call. Only the former belongs in the field breaker:
// tripping on a dead SSH host or a refused database connection answers with a
// fabricated minimal conclusion and hides the real failure from the operator.
func repairableToolError(err error) bool {
	if err == nil {
		return false
	}

	var doubleEncoded *DoubleEncodedListError
	if errors.As(err, &doubleEncoded) {
		return true
	}

	text := strings.ToLower(err.Error())
	if (strings.Contains(text, "执行 ") || strings.Contains(text, "采集") || strings.Contains(text, "拉取")) &&
		strings.Contains(text, "失败") {
		return false
	}
	if strings.Contains(text, "读取 ") && strings.Contains(text, "的日志失败") {
		return false
	}
	for _, marker := range []string{
		"连接目标主机", "采集主机", "采集容器", "读取系统错误日志", "读取 %s 的日志",
		"执行锁等待摘要失败", "执行语句列表失败", "拉取镜像",
		"采集基线", "序列化基线", "内核追踪执行失败", "采样执行失败",
		"connection", "ssh", "timed out", "timeout", "context canceled",
		"context deadline", "database", "sql:", "no rows", "permission denied",
		"broken pipe", "connection refused", "docker",
	} {
		if strings.Contains(text, marker) {
			return false
		}
	}

	for _, marker := range []string{
		"解析参数", "缺少", "缺失", "非法", "不在允许", "必须是", "只能是", "未知的",
		"required", "requires", "invalid", "schema", "validation", "argument",
		"字段", "为空", "不能包含", "不能引用", "至少", "同时给出", "同一条",
		"不同主机", "没有点名工具", "不完整", "cannot unmarshal", "does not parse",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}

	return false
}

// Tripped reports whether the tool's current field has reached the threshold.
func (b *FieldFailureBreaker) Tripped(tool string) bool {
	if b == nil {
		return false
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	return b.byTool[tool].count >= FieldFailureThreshold
}

// Reset clears a tool's counter after a successful call or after the caller
// has emitted a minimal legal result.
func (b *FieldFailureBreaker) Reset(tool string) {
	if b == nil {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.byTool, tool)
}

var indexedEvidenceField = regexp.MustCompile(`evidence\[\d+\]`)

// fieldFromError finds the field a validation error names. Validation messages
// start with the field before explaining it; subtask errors prefix the entry
// number or operation number, so the known-name scan is more reliable than a
// single prefix rule.
func fieldFromError(err error) string {
	if err == nil {
		return ""
	}

	text := indexedEvidenceField.ReplaceAllString(strings.ToLower(err.Error()), "evidence")
	bestIndex := -1
	best := ""
	for _, field := range knownToolFields() {
		index := strings.Index(text, field)
		if index < 0 {
			continue
		}
		if bestIndex < 0 || index < bestIndex || index == bestIndex && len(field) > len(best) {
			bestIndex = index
			best = field
		}
	}
	if best != "" {
		return best
	}

	trimmed := strings.TrimSpace(text)
	if index := strings.IndexAny(trimmed, " ：:=,"); index > 0 {
		return trimmed[:index]
	}

	return trimmed
}

func knownToolFields() []string {
	return []string{
		"recommendation.action", "recommendation.risk", "recommendation.rollback",
		"root_cause", "blast_radius", "needs_human", "confidence",
		"evidence.source", "evidence.query", "evidence.timestamp", "evidence.excerpt", "evidence",
		"subtasks", "operations", "expected_signal", "assigned_to",
		"bottleneck", "baseline", "proposal", "expected_gain", "observed_gain",
		"known_pattern", "target_met", "measured_value", "measured_against",
		"severity", "pattern", "onset", "metric", "change", "verdict",
		"title", "description", "mode", "result", "rollback", "message", "arguments",
	}
}

// fieldFailureAnswer is the minimal legal shape for a tool whose field has
// already failed twice. It deliberately names the field so logs and the model
// agree about what was abandoned.
func fieldFailureAnswer(tool, field string, count int, err error) string {
	prefix := fmt.Sprintf("字段 %s 连续失败 %d 次，已熔断，不再重试该字段。最后错误：%s。", field, count, err)

	switch tool {
	case SubtaskListToolName:
		return prefix + "提交最小合法计划：只保留一条 mode=diagnosis 的子任务，title=收集现有证据，description=基于已提供的信息确认现状与影响面；不要再展开其他步骤。"
	case DiagnosisToolName:
		return prefix + "提交最小合法诊断：root_cause=无法定位，confidence=0，blast_radius=未知，recommendation.action=无需动作，recommendation.risk=unknown，recommendation.rollback=无需撤销，needs_human=true；evidence 至少两条，引用本 subtask 已成功执行的工具调用及返回原文（例如 ops_containers、ops_logs source=<容器名> lines=200）；没有真实取证就不要编造 fact。"
	case OptimizationResultToolName:
		return prefix + "提交最小合法优化结论：bottleneck=无法定位，baseline=无可用基线，proposal=无，expected_gain=无，verdict=unverified，rollback=无需回滚，confidence=0；evidence 至少两条，引用本 subtask 已成功执行的工具调用及返回原文；没有真实取证就不要编造 fact。"
	case TriageResultToolName, LogFindingToolName, MetricFindingToolName, ChangeFindingToolName:
		return prefix + "提交当前能支撑的最小结论，缺失字段写「无法定位」，confidence 写 0，evidence 引用本 subtask 已成功执行的工具调用及返回原文；没有真实取证就不要编造 fact。"
	default:
		return prefix + "停止修改这个字段，基于已有信息继续或收尾。"
	}
}
