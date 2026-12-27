package providers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"opsagi/pkg/cast"
	"opsagi/pkg/csum"
	"opsagi/pkg/database"
	obs "opsagi/pkg/observability"
	"opsagi/pkg/observability/langfuse"
	"opsagi/pkg/providers/pconfig"
	"opsagi/pkg/schema"
	"opsagi/pkg/templates"
	"opsagi/pkg/tools"

	"github.com/sirupsen/logrus"
	"github.com/vxcontrol/langchaingo/llms"
)

const (
	maxSummarizerModelCallBudget = 3 * time.Minute
	maxSummarizerFallbackRunes   = 6000
)

// ErrSummarizerBudget marks a summarizer model call cut by its own wall-clock
// budget. Like ErrAgentModelCallBudget, it deliberately does not wrap
// context.DeadlineExceeded: the controller reads a deadline as an operator
// pause, while this budget is an internal failure that must not leave an
// unattended flow waiting.
var ErrSummarizerBudget = errors.New("summarizer model call budget exhausted")

func degradedSummarizerFallback(result string, err error) string {
	reason := "unknown summarizer failure"
	if err != nil {
		if text := strings.Join(strings.Fields(err.Error()), " "); text != "" {
			reason = truncateRunes(text, 240)
		}
	}

	return fmt.Sprintf(
		"[summarizer degraded: model summary unavailable (%s); continuing with a bounded excerpt of the original content]\n%s",
		reason,
		boundedSummaryExcerpt(result, maxSummarizerFallbackRunes),
	)
}

func boundedSummaryExcerpt(result string, limit int) string {
	text := strings.TrimSpace(database.SanitizeUTF8(result))
	if limit <= 0 || text == "" {
		return ""
	}

	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}

	const marker = "\n... [middle omitted] ...\n"
	markerRunes := len([]rune(marker))
	if limit <= markerRunes+2 {
		return truncateRunes(text, limit)
	}

	remaining := limit - markerRunes
	head := remaining * 3 / 5
	tail := remaining - head
	return string(runes[:head]) + marker + string(runes[len(runes)-tail:])
}

func wrapErrorEndAgentSpan(ctx context.Context, span langfuse.Agent, msg string, err error) error {
	obs.LogErrorOrCancel(logrus.WithContext(ctx), err, msg)
	err = fmt.Errorf("%s: %w", msg, err)

	level := langfuse.ObservationLevelError
	if errors.Is(err, context.Canceled) {
		level = langfuse.ObservationLevelWarning
	}
	span.End(
		langfuse.WithAgentStatus(err.Error()),
		langfuse.WithAgentLevel(level),
	)
	return err
}

func wrapErrorEndEvaluatorSpan(ctx context.Context, span langfuse.Evaluator, msg string, err error) error {
	obs.LogErrorOrCancel(logrus.WithContext(ctx), err, msg)
	err = fmt.Errorf("%s: %w", msg, err)

	level := langfuse.ObservationLevelError
	if errors.Is(err, context.Canceled) {
		level = langfuse.ObservationLevelWarning
	}
	span.End(
		langfuse.WithEvaluatorStatus(err.Error()),
		langfuse.WithEvaluatorLevel(level),
	)
	return err
}

func (fp *flowProvider) GetSummarizeResultHandler(taskID, subtaskID *int64) tools.SummarizeHandler {
	return func(ctx context.Context, result string) (string, error) {
		ctx, span := obs.Observer.NewSpan(ctx, obs.SpanKindInternal, "providers.flowProvider.getSummarizeResultHandler")
		defer span.End()

		// Return cached summary for identical input without calling the LLM.
		cacheKey := sha256.Sum256([]byte(result))
		if fp.summarizerCache != nil {
			if cached, ok := fp.summarizerCache.Get(cacheKey); ok {
				return cached, nil
			}
		}

		// TODO: here need to summarize result by chunks in iterations
		if len(result) > 2*msgSummarizerLimit {
			result = database.SanitizeUTF8(
				result[:msgSummarizerLimit] +
					"\n\n{TRUNCATED}...\n\n" +
					result[len(result)-msgSummarizerLimit:],
			)
		}

		ctx, observation := obs.Observer.NewObservation(ctx)
		summarizerAgent := observation.Agent(
			langfuse.WithAgentName("chain summarizer"),
			langfuse.WithAgentInput(result),
			langfuse.WithAgentMetadata(langfuse.Metadata{
				"task_id":    taskID,
				"subtask_id": subtaskID,
				"lang":       fp.language,
			}),
		)
		ctx, _ = summarizerAgent.Observation(ctx)

		degrade := func(cause error) string {
			fallback := database.SanitizeUTF8(degradedSummarizerFallback(result, cause))
			fallbackRunes := len([]rune(fallback))
			logrus.WithContext(ctx).WithError(cause).WithField("fallback_runes", fallbackRunes).
				Warn("summarizer failed; continuing with a degraded summary")

			_, observation := obs.Observer.NewObservation(ctx)
			observation.Event(
				langfuse.WithEventName("summarizer degraded fallback"),
				langfuse.WithEventInput(map[string]any{
					"task_id":    taskID,
					"subtask_id": subtaskID,
					"budget_sec": int(maxSummarizerModelCallBudget.Seconds()),
				}),
				langfuse.WithEventStatus(cause.Error()),
				langfuse.WithEventLevel(langfuse.ObservationLevelWarning),
				langfuse.WithEventOutput(fallback),
				langfuse.WithEventMetadata(langfuse.Metadata{
					"reason":   "summarizer_failed",
					"error":    truncateRunes(cause.Error(), 500),
					"fallback": true,
					"runes":    fallbackRunes,
				}),
			)
			summarizerAgent.End(
				langfuse.WithAgentStatus("degraded: "+cause.Error()),
				langfuse.WithAgentOutput(fallback),
				langfuse.WithAgentLevel(langfuse.ObservationLevelWarning),
			)

			return fallback
		}

		systemSummarizerTmpl, err := fp.prompter.RenderTemplate(templates.PromptTypeSummarizer, map[string]any{
			"TaskID":                  taskID,
			"SubtaskID":               subtaskID,
			"CurrentTime":             getCurrentTime(),
			"SummarizedContentPrefix": strings.ReplaceAll(csum.SummarizedContentPrefix, "\n", "\\n"),
		})
		if err != nil {
			if ctx.Err() != nil {
				return "", wrapErrorEndAgentSpan(ctx, summarizerAgent, "failed to get summarizer template", err)
			}

			return degrade(fmt.Errorf("failed to get summarizer template: %w", err)), nil
		}

		msgChainType := database.MsgchainTypeSummarizer
		opt := agentByChain[msgChainType]
		summary, err := fp.performSummarizerChain(
			ctx, taskID, subtaskID, opt, msgChainType, systemSummarizerTmpl, result, maxSummarizerModelCallBudget,
		)
		if err != nil {
			if ctx.Err() != nil {
				return "", wrapErrorEndAgentSpan(ctx, summarizerAgent, "failed to get summary", err)
			}

			return degrade(err), nil
		}

		summary = database.SanitizeUTF8(summary)
		summarizerAgent.End(
			langfuse.WithAgentStatus("success"),
			langfuse.WithAgentOutput(summary),
			langfuse.WithAgentLevel(langfuse.ObservationLevelDebug),
		)

		if fp.summarizerCache != nil {
			fp.summarizerCache.Add(cacheKey, summary)
		}

		return summary, nil
	}
}

// performSummarizerChain bounds one summarizer model call, including all of
// its retries, with an independent wall-clock budget. A caller context that is
// shorter than the budget still wins, so operator pauses and flow cancellation
// keep their original error semantics.
func (fp *flowProvider) performSummarizerChain(
	ctx context.Context,
	taskID, subtaskID *int64,
	opt pconfig.ProviderOptionsType,
	msgChainType database.MsgchainType,
	systemTmpl, userTmpl string,
	budget time.Duration,
) (string, error) {
	budgetCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	summary, err := fp.performSimpleChain(budgetCtx, taskID, subtaskID, opt, msgChainType, systemTmpl, userTmpl)
	if err == nil {
		return summary, nil
	}

	if ctx.Err() != nil {
		return "", err
	}
	if budgetCtx.Err() != nil {
		return "", fmt.Errorf("%w: summarizer model call deadline exceeded after %s", ErrSummarizerBudget, budget)
	}

	return "", err
}

func (fp *flowProvider) fixToolCallArgs(
	ctx context.Context,
	chainID int64,
	optAgentType pconfig.ProviderOptionsType,
	funcName string,
	funcArgs json.RawMessage,
	funcSchema *schema.Schema,
	funcExecErr error,
	funcEvidence string,
) (json.RawMessage, error) {
	ctx, span := obs.Observer.NewSpan(ctx, obs.SpanKindInternal, "providers.flowProvider.fixToolCallArgsHandler")
	defer span.End()

	funcJsonSchema, err := json.Marshal(funcSchema)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal tool call schema: %w", err)
	}

	ctx, observation := obs.Observer.NewObservation(ctx)
	toolCallFixerAgent := observation.Agent(
		langfuse.WithAgentName("tool call fixer"),
		langfuse.WithAgentInput(string(funcArgs)),
		langfuse.WithAgentMetadata(langfuse.Metadata{
			"func_name":     funcName,
			"func_schema":   string(funcJsonSchema),
			"func_exec_err": funcExecErr.Error(),
			"evidence_len":  len(funcEvidence),
		}),
	)
	ctx, _ = toolCallFixerAgent.Observation(ctx)

	userToolCallFixerTmpl, err := fp.prompter.RenderTemplate(templates.PromptTypeInputToolCallFixer, map[string]any{
		"ToolCallName":     funcName,
		"ToolCallArgs":     string(funcArgs),
		"ToolCallSchema":   string(funcJsonSchema),
		"ToolCallError":    funcExecErr.Error(),
		"ToolCallEvidence": funcEvidence,
	})
	if err != nil {
		return nil, wrapErrorEndAgentSpan(ctx, toolCallFixerAgent, "failed to get user tool call fixer template", err)
	}

	systemToolCallFixerTmpl, err := fp.prompter.RenderTemplate(templates.PromptTypeToolCallFixer, map[string]any{})
	if err != nil {
		return nil, wrapErrorEndAgentSpan(ctx, toolCallFixerAgent, "failed to get system tool call fixer template", err)
	}

	msgChainType := database.MsgchainTypeToolCallFixer
	opt := agentByChain[msgChainType]
	toolCallFixerResult, err := fp.performSimpleChain(ctx, nil, nil, opt, msgChainType, systemToolCallFixerTmpl, userToolCallFixerTmpl)
	if err != nil {
		return nil, wrapErrorEndAgentSpan(ctx, toolCallFixerAgent, "failed to get tool call fixer result", err)
	}

	toolCallFixerAgent.End(
		langfuse.WithAgentStatus("success"),
		langfuse.WithAgentOutput(toolCallFixerResult),
		langfuse.WithAgentLevel(langfuse.ObservationLevelDebug),
	)

	fp.recordCallRepair(ctx, chainID, optAgentType, funcName, funcExecErr, toolCallFixerResult)

	return json.RawMessage(toolCallFixerResult), nil
}

const (
	toolEvidenceMaxEntries    = 6
	toolEvidenceMaxArgsRunes  = 400
	toolEvidenceMaxOutRunes   = 1200
	toolEvidenceMaxTotalRunes = 6000
)

// toolEvidenceFromChain returns the most recent tool calls and their outputs so
// the argument fixer can recover a truncated or malformed conclusion from what
// the flow actually observed. It deliberately carries only recent output and
// never invents missing facts.
func toolEvidenceFromChain(chain []llms.MessageContent) string {
	type evidenceEntry struct {
		id      string
		name    string
		args    string
		content string
	}

	callsByID := make(map[string]llms.FunctionCall)
	for _, message := range chain {
		for _, part := range message.Parts {
			call, ok := part.(llms.ToolCall)
			if !ok || call.FunctionCall == nil {
				continue
			}
			callsByID[call.ID] = *call.FunctionCall
		}
	}

	var entries []evidenceEntry
	for _, message := range chain {
		for _, part := range message.Parts {
			response, ok := part.(llms.ToolCallResponse)
			if !ok {
				continue
			}
			content := strings.TrimSpace(response.Content)
			if content == "" {
				continue
			}

			entry := evidenceEntry{
				id:      response.ToolCallID,
				name:    response.Name,
				content: content,
			}
			if call, ok := callsByID[response.ToolCallID]; ok {
				if entry.name == "" {
					entry.name = call.Name
				}
				entry.args = strings.TrimSpace(call.Arguments)
			}
			entries = append(entries, entry)
		}
	}
	if len(entries) == 0 {
		return ""
	}
	if len(entries) > toolEvidenceMaxEntries {
		entries = entries[len(entries)-toolEvidenceMaxEntries:]
	}

	chunks := make([]string, 0, len(entries))
	remaining := toolEvidenceMaxTotalRunes
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		var chunk strings.Builder
		chunk.WriteString("### tool ")
		chunk.WriteString(entry.name)
		if entry.id != "" {
			chunk.WriteString(" (call ")
			chunk.WriteString(entry.id)
			chunk.WriteString(")")
		}
		chunk.WriteString("\n")
		if entry.args != "" {
			chunk.WriteString("arguments: ")
			chunk.WriteString(truncateRunes(entry.args, toolEvidenceMaxArgsRunes))
			chunk.WriteString("\n")
		}
		chunk.WriteString("output:\n")
		chunk.WriteString(truncateRunes(entry.content, toolEvidenceMaxOutRunes))
		chunk.WriteString("\n")

		text := chunk.String()
		runes := len([]rune(text))
		if runes > remaining {
			if remaining <= 0 {
				break
			}
			text = truncateRunes(text, remaining)
			runes = len([]rune(text))
		}
		chunks = append(chunks, text)
		remaining -= runes
	}
	for left, right := 0, len(chunks)-1; left < right; left, right = left+1, right-1 {
		chunks[left], chunks[right] = chunks[right], chunks[left]
	}

	return strings.Join(chunks, "\n")
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	if limit == 1 {
		return "…"
	}

	return string(runes[:limit-1]) + "…"
}

func (fp *flowProvider) validateEvidenceAgainstFlowToolUsage(ctx context.Context, evidence []tools.EvidenceItem) error {
	if len(evidence) == 0 || fp.db == nil {
		return nil
	}

	calls, err := fp.db.GetFlowToolcalls(ctx, fp.flowID)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		logrus.WithContext(ctx).WithError(err).WithField("flow_id", fp.flowID).
			Warn("failed to load flow toolcalls for evidence validation; skipping flow-level check")
		return nil
	}

	executed := make(map[string]bool, len(calls))
	flowCalls := make([]tools.EvidenceFlowCall, 0, len(calls))
	for _, call := range calls {
		name := strings.TrimSpace(call.Name)
		if name != "" {
			executed[name] = true
		}
		if name == "" || call.Status != "" && call.Status != database.ToolcallStatusFinished {
			continue
		}
		var subtaskID int64
		if call.SubtaskID.Valid {
			subtaskID = call.SubtaskID.Int64
		}
		flowCalls = append(flowCalls, tools.EvidenceFlowCall{
			Name:      name,
			Args:      string(call.Args),
			Result:    call.Result,
			SubtaskID: subtaskID,
		})
	}

	needFacts := tools.EvidenceNeedsFactIDs(evidence)
	needRoles := tools.EvidenceNeedsRoleAttribution(evidence)

	var taskIDs map[int64]struct{}
	if needFacts {
		tasks, taskErr := fp.db.GetFlowTasks(ctx, fp.flowID)
		if taskErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			logrus.WithContext(ctx).WithError(taskErr).WithField("flow_id", fp.flowID).
				Warn("failed to load flow tasks for evidence validation; skipping fact-id check")
			needFacts = false
		} else {
			taskIDs = make(map[int64]struct{}, len(tasks))
			for _, task := range tasks {
				taskIDs[task.ID] = struct{}{}
			}
		}
	}

	var (
		subtaskRoles       map[int64]string
		subtaskRolesLoaded bool
	)
	if needFacts || needRoles {
		subtasks, subtaskErr := fp.db.GetFlowSubtasks(ctx, fp.flowID)
		if subtaskErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			logrus.WithContext(ctx).WithError(subtaskErr).WithField("flow_id", fp.flowID).
				Warn("failed to load flow subtasks for evidence validation; skipping checks that depend on subtask records")
			needFacts = false
			needRoles = false
		} else {
			if needFacts {
				if taskIDs == nil {
					taskIDs = make(map[int64]struct{}, len(subtasks))
				}
				for _, subtask := range subtasks {
					taskIDs[subtask.ID] = struct{}{}
				}
			}
			if needRoles {
				subtaskRoles = make(map[int64]string, len(subtasks))
				for _, subtask := range subtasks {
					subtaskRoles[subtask.ID] = strings.TrimSpace(subtask.AssignedRole)
				}
				subtaskRolesLoaded = true
			}
		}
	}

	var factIDs map[int64]struct{}
	if needFacts {
		factIDs = taskIDs
	}
	if subtaskRolesLoaded {
		for i := range flowCalls {
			if flowCalls[i].SubtaskID > 0 {
				flowCalls[i].Role = subtaskRoles[flowCalls[i].SubtaskID]
			}
		}
	}

	return tools.ValidateEvidenceAgainstFlow(evidence, tools.EvidenceFlowContext{
		ExecutedTools:      executed,
		Calls:              flowCalls,
		FactIDs:            factIDs,
		SubtaskRoles:       subtaskRoles,
		SubtaskRolesLoaded: subtaskRolesLoaded,
	})
}

// recordCallRepair appends the refusal and the corrected arguments to the agent's
// own chain, where the tool-call row cannot hold them: the row of a refused call
// ends `failed`, its result is not served to any agent, and the conclusion that
// finally passes carries only the arguments that passed. This is the one place
// the chain learns what the validator rejected, so a model that keeps making the
// same mistake sees its own mistake quoted instead of re-deriving the schema.
func (fp *flowProvider) recordCallRepair(
	ctx context.Context,
	chainID int64,
	optAgentType pconfig.ProviderOptionsType,
	funcName string,
	funcExecErr error,
	fixedArgs string,
) {
	chainRow, err := fp.db.GetMsgChain(ctx, chainID)
	if err != nil {
		logrus.WithContext(ctx).WithError(err).Debug("failed to load the chain whose call was repaired")
		return
	}

	var stored []llms.MessageContent
	if err := json.Unmarshal(chainRow.Chain, &stored); err != nil {
		logrus.WithContext(ctx).WithError(err).Debug("failed to parse the chain whose call was repaired")
		return
	}
	ast, err := cast.NewChainAST(stored, true)
	if err != nil {
		logrus.WithContext(ctx).WithError(err).Debug("failed to parse the chain whose call was repaired")
		return
	}

	text := fmt.Sprintf(
		"你调用 %s 时参数被代码拒绝，原因如下。已按它改写成下一次调用，之后的调用照这个改写来。\n%s",
		funcName, funcExecErr.Error(),
	)
	if len(fixedArgs) > repeatEchoLimit {
		fixedArgs = fixedArgs[:repeatEchoLimit]
	}
	text += "\n改写后的参数：\n" + fixedArgs

	updated := append(ast.Messages(), llms.TextParts(llms.ChatMessageTypeHuman, text))
	if err := fp.updateMsgChain(ctx, optAgentType, chainID, updated, 0); err != nil {
		logrus.WithContext(ctx).WithError(err).Debug("failed to record a repaired call on the chain")
	}
}
