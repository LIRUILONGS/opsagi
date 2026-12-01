package providers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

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

		systemSummarizerTmpl, err := fp.prompter.RenderTemplate(templates.PromptTypeSummarizer, map[string]any{
			"TaskID":                  taskID,
			"SubtaskID":               subtaskID,
			"CurrentTime":             getCurrentTime(),
			"SummarizedContentPrefix": strings.ReplaceAll(csum.SummarizedContentPrefix, "\n", "\\n"),
		})
		if err != nil {
			return "", wrapErrorEndAgentSpan(ctx, summarizerAgent, "failed to get summarizer template", err)
		}

		// TODO: here need to summarize result by chunks in iterations
		if len(result) > 2*msgSummarizerLimit {
			result = database.SanitizeUTF8(
				result[:msgSummarizerLimit] +
					"\n\n{TRUNCATED}...\n\n" +
					result[len(result)-msgSummarizerLimit:],
			)
		}

		msgChainType := database.MsgchainTypeSummarizer
		opt := agentByChain[msgChainType]
		summary, err := fp.performSimpleChain(ctx, taskID, subtaskID, opt, msgChainType, systemSummarizerTmpl, result)
		if err != nil {
			return "", wrapErrorEndAgentSpan(ctx, summarizerAgent, "failed to get summary", err)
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

func (fp *flowProvider) fixToolCallArgs(
	ctx context.Context,
	chainID int64,
	optAgentType pconfig.ProviderOptionsType,
	funcName string,
	funcArgs json.RawMessage,
	funcSchema *schema.Schema,
	funcExecErr error,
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
		}),
	)
	ctx, _ = toolCallFixerAgent.Observation(ctx)

	userToolCallFixerTmpl, err := fp.prompter.RenderTemplate(templates.PromptTypeInputToolCallFixer, map[string]any{
		"ToolCallName":   funcName,
		"ToolCallArgs":   string(funcArgs),
		"ToolCallSchema": string(funcJsonSchema),
		"ToolCallError":  funcExecErr.Error(),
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
