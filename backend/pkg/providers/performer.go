package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"opsagi/pkg/cast"
	"opsagi/pkg/csum"
	"opsagi/pkg/database"
	"opsagi/pkg/graphiti"
	obs "opsagi/pkg/observability"
	"opsagi/pkg/observability/langfuse"
	"opsagi/pkg/providers/pconfig"
	"opsagi/pkg/templates"
	"opsagi/pkg/tools"

	"github.com/sirupsen/logrus"
	"github.com/vxcontrol/langchaingo/llms"
	"github.com/vxcontrol/langchaingo/llms/reasoning"
	"github.com/vxcontrol/langchaingo/llms/streaming"
)

const (
	// Both counters are model attempts, including the first call. Five attempts
	// give a short gateway outage time to clear instead of ending the flow after
	// a fixed ~15-second retry window.
	maxRetriesToCallSimpleChain = 5
	maxRetriesToCallAgentChain  = 5
	// maxRetriesToCallFunction bounds the fix-args loop. A structured-exit schema
	// rejection is deterministic and fixable from the quoted correction, so it is
	// given more room than a transport failure; real flows exhausted three rounds
	// on one field and died before they could correct it.
	maxRetriesToCallFunction = 5
	// maxToolCallFixerBudget bounds every argument-repair attempt made for one
	// tool call. Each attempt can retry its simple chain up to five times, and
	// the fix loop allows five rounds, so without one shared deadline a broken
	// gateway can turn one refused call into twenty-five model calls.
	maxToolCallFixerBudget = 2 * time.Minute
	// repeatEchoLimit caps the previous tool answer quoted back on a repeat, so
	// echoing it cannot re-inflate a chain that is already being summarized.
	repeatEchoLimit                = 4096
	maxReflectorCallsPerChain      = 3
	maxGeneralAgentChainIterations = 100
	maxLimitedAgentChainIterations = 20
	maxAgentShutdownIterations     = 3
	exitToolAdviceIteration        = 15
	maxGeneralAgentChainDuration   = 20 * time.Minute
	maxLimitedAgentChainDuration   = 10 * time.Minute
	// maxAgentExitOnlyGrace is the final window an agent gets to call its exit
	// tool after its chain budget is spent. It is not another investigation
	// window: the executor only exposes barrier tools during it.
	maxAgentExitOnlyGrace = 4 * time.Minute
	// maxAgentExitOnlyFinalizeBudget is one bounded final wrap-up window for a
	// commander whose last exit-only call timed out at the grace boundary. A
	// normal call to the configured model routinely takes 50-80 seconds, so a
	// one-minute window expired mid-call and failed flows that were about to
	// conclude. Two minutes gives the single retry a realistic chance while
	// remaining a hard bound.
	maxAgentExitOnlyFinalizeBudget = 2 * time.Minute
	maxSoftDetectionsBeforeAbort   = 4
	delayBetweenRetries            = 5 * time.Second
)

// ErrAgentModelCall marks failures while obtaining a usable model response.
// Persistence and tool execution errors deliberately do not carry this marker:
// callers may fall back from an optional model step only when the saved plan is
// still trustworthy.
var ErrAgentModelCall = errors.New("agent model call failed")

// ErrToolCallFixerBudget marks a tool call whose argument repair ran out of
// wall-clock budget before producing corrected arguments.
var ErrToolCallFixerBudget = errors.New("tool call argument repair budget exhausted")

// ErrAgentModelCallBudget marks a model call cut by the agent's own wall-clock
// budget. It deliberately does not wrap context.DeadlineExceeded: the
// controller treats a context deadline as an operator pause, while this budget
// is a terminal chain failure that must not leave an unattended task waiting.
var ErrAgentModelCallBudget = errors.New("agent model call budget exhausted")

// ErrRepeatingToolCall marks a tool call that crossed the repetition abort
// threshold. performAgentChain can recover from it by narrowing the agent to
// its exit tool instead of ending the whole chain.
var ErrRepeatingToolCall = errors.New("tool call repetition limit reached")

type callResult struct {
	streamID    int64
	funcCalls   []llms.ToolCall
	invalidArgs map[int]string
	info        map[string]any
	thinking    *reasoning.ContentReasoning
	content     string
}

// toolCallFixBudget carries the one wall-clock deadline shared by every
// argument-repair round of a single tool call.
type toolCallFixBudget struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// context opens the budget on first use, so ordinary tool calls that never
// need a repair pay neither a timer nor a shortened execution path.
func (b *toolCallFixBudget) context(parent context.Context) context.Context {
	if b.ctx == nil {
		b.ctx, b.cancel = context.WithTimeout(parent, maxToolCallFixerBudget)
	}

	return b.ctx
}

func (b *toolCallFixBudget) close() {
	if b.cancel != nil {
		b.cancel()
	}
}

func (fp *flowProvider) performAgentChain(
	ctx context.Context,
	optAgentType pconfig.ProviderOptionsType,
	chainID int64,
	taskID, subtaskID *int64,
	chain []llms.MessageContent,
	executor tools.ContextToolsExecutor,
	summarizer csum.Summarizer,
) error {
	ctx, span := obs.Observer.NewSpan(ctx, obs.SpanKindInternal, "providers.flowProvider.performAgentChain")
	defer span.End()

	var (
		wantToStop        bool
		nudged            bool
		timeNudged        bool
		detector          = &repeatingDetector{}
		summarizerHandler = fp.GetSummarizeResultHandler(taskID, subtaskID)
	)

	logger := logrus.WithContext(ctx).WithFields(enrichLogrusFields(fp.flowID, taskID, subtaskID, logrus.Fields{
		"provider":     fp.Type(),
		"agent":        optAgentType,
		"msg_chain_id": chainID,
	}))

	lastUpdateTime := time.Now()
	rollLastUpdateTime := func() float64 {
		durationDelta := time.Since(lastUpdateTime).Seconds()
		lastUpdateTime = time.Now()
		return durationDelta
	}

	executionContext, err := fp.getExecutionContext(ctx, taskID, subtaskID)
	if err != nil {
		logger.WithError(err).Error("failed to get execution context")
		return fmt.Errorf("failed to get execution context: %w", err)
	}

	groupID := fp.cfg.GroupID(fp.flowID)

	var maxCallsLimit int
	switch optAgentType {
	case pconfig.OptionsTypeAssistant, pconfig.OptionsTypeCommander:
		if fp.maxGACallsLimit <= 0 {
			maxCallsLimit = maxGeneralAgentChainIterations
		} else {
			maxCallsLimit = max(fp.maxGACallsLimit, maxAgentShutdownIterations*2)
		}
	default:
		if fp.maxLACallsLimit <= 0 {
			maxCallsLimit = maxLimitedAgentChainIterations
		} else {
			maxCallsLimit = max(fp.maxLACallsLimit, maxAgentShutdownIterations*2)
		}
	}

	canForceConclude := chainsToAnExit(executor)
	canFinalizeExitOnly := optAgentType == pconfig.OptionsTypeCommander && canForceConclude
	adviceAfter := budgetAdviceIteration(maxCallsLimit, canForceConclude)
	chainStarted := time.Now()
	chainBudget := agentChainDuration(optAgentType)
	forcedConclusion := false
	exitOnlyFinalizeUsed := false
	var (
		exitOnlyStarted         time.Time
		exitOnlyFinalizeStarted time.Time
	)
	activeExecutor := executor

	timeBudgetExitNotice := func() string {
		return fmt.Sprintf(
			"本次任务已用掉 %d 秒时间预算。停止继续扩大取证范围：现在只能调用收尾工具 %s 给出结论；证据不足时按现有证据给出结论。",
			int(chainBudget.Seconds()), strings.Join(executor.GetBarrierToolNames(), "、"),
		)
	}

	exitOnlyFinalizeNotice := func() string {
		return fmt.Sprintf(
			"收尾窗口已到达 %d 秒边界，现仅追加一次 %d 秒的最终快速收口机会：停止继续取证和解释，必须立即调用收尾工具 %s 提交现有证据支持的结论；证据不足时明确标注不确定性。",
			int(maxAgentExitOnlyGrace.Seconds()),
			int(maxAgentExitOnlyFinalizeBudget.Seconds()),
			strings.Join(executor.GetBarrierToolNames(), "、"),
		)
	}

	enterExitOnly := func(iteration int, reason string) error {
		forcedConclusion = true
		exitOnlyStarted = time.Now()
		activeExecutor = tools.NewExitOnlyExecutor(executor)

		if err := fp.updateMsgChain(ctx, optAgentType, chainID, chain, rollLastUpdateTime()); err != nil {
			obs.LogErrorOrCancel(logger, err, "failed to record exit-only chain state")
			return err
		}

		logger.WithFields(logrus.Fields{
			"iteration":   iteration,
			"reason":      reason,
			"budget_sec":  int(chainBudget.Seconds()),
			"elapsed_sec": int(time.Since(chainStarted).Seconds()),
			"grace_sec":   int(maxAgentExitOnlyGrace.Seconds()),
		}).Warn("agent chain narrowed to exit tools")

		return nil
	}

	beginExitOnlyFinalize := func(iteration int, reason string, causeErr error) error {
		exitOnlyFinalizeUsed = true
		exitOnlyFinalizeStarted = time.Now()
		chain = append(chain, llms.TextParts(llms.ChatMessageTypeHuman, exitOnlyFinalizeNotice()))
		if err := fp.updateMsgChain(ctx, optAgentType, chainID, chain, rollLastUpdateTime()); err != nil {
			obs.LogErrorOrCancel(logger, err, "failed to record exit-only finalization state")
			return err
		}

		metadata := langfuse.Metadata{
			"iteration":           iteration,
			"reason":              reason,
			"agent":               string(optAgentType),
			"grace_sec":           int(maxAgentExitOnlyGrace.Seconds()),
			"finalize_budget_sec": int(maxAgentExitOnlyFinalizeBudget.Seconds()),
			"finalize_attempt":    1,
			"elapsed_sec":         int(time.Since(chainStarted).Seconds()),
		}
		if causeErr != nil {
			metadata["cause"] = truncateRunes(causeErr.Error(), 500)
		}
		_, observation := obs.Observer.NewObservation(ctx)
		observation.Event(
			langfuse.WithEventName("commander exit-only finalization retry"),
			langfuse.WithEventInput(reason),
			langfuse.WithEventStatus("bounded_finalize"),
			langfuse.WithEventLevel(langfuse.ObservationLevelWarning),
			langfuse.WithEventMetadata(metadata),
		)

		entry := logger.WithFields(logrus.Fields(metadata))
		if causeErr != nil {
			entry = entry.WithError(causeErr)
		}
		entry.Warn("commander exit-only boundary reached; granting one bounded finalization attempt")

		return nil
	}

	budgetRemaining := func() time.Duration {
		if forcedConclusion {
			if !exitOnlyFinalizeStarted.IsZero() {
				return maxAgentExitOnlyFinalizeBudget - time.Since(exitOnlyFinalizeStarted)
			}
			return maxAgentExitOnlyGrace - time.Since(exitOnlyStarted)
		}

		return chainBudget - time.Since(chainStarted)
	}

	for iteration := 0; ; iteration++ {
		if iteration >= maxCallsLimit {
			msg := fmt.Sprintf("agent chain exceeded maximum iterations (%d)", maxCallsLimit)
			logger.WithField("iteration", iteration).Error(msg)
			return fmt.Errorf("%w: %s", ErrAgentModelCall, msg)
		}

		remainingBudget := budgetRemaining()
		if remainingBudget <= 0 {
			if forcedConclusion && canFinalizeExitOnly && !exitOnlyFinalizeUsed {
				if err := beginExitOnlyFinalize(iteration, "exit_only_grace_elapsed", nil); err != nil {
					return err
				}
				remainingBudget = budgetRemaining()
			} else if !canForceConclude || forcedConclusion {
				msg := fmt.Sprintf("agent chain time budget exhausted for %s", optAgentType)
				logger.WithFields(logrus.Fields{
					"iteration":   iteration,
					"elapsed_sec": int(time.Since(chainStarted).Seconds()),
				}).Error(msg)
				return fmt.Errorf("%w: %s", ErrAgentModelCallBudget, msg)
			}
			chain = append(chain, llms.TextParts(llms.ChatMessageTypeHuman, timeBudgetExitNotice()))
			if err := enterExitOnly(iteration, "time_budget"); err != nil {
				return err
			}
			remainingBudget = budgetRemaining()
		}

		var result *callResult
		if iteration >= maxCallsLimit-maxAgentShutdownIterations {
			logger.WithFields(logrus.Fields{
				"iteration": iteration,
				"limit":     maxCallsLimit,
			}).Warn("max tool calls limit will be reached soon, invoking reflector for graceful termination")

			// Format reflector message for graceful termination
			result = &callResult{
				content: fmt.Sprintf(
					"I can’t continue this multi-turn chain because I’m too close to the AI agent iteration limit (%d).",
					maxCallsLimit,
				),
			}
		} else {
			if summarizer != nil {
				if compacted, done := compactChainForWindow(
					ctx, fp, optAgentType, chain, executor.Tools(), summarizerHandler, fp.tcIDTemplate,
				); done {
					chain = compacted
					if err := fp.updateMsgChain(ctx, optAgentType, chainID, chain, rollLastUpdateTime()); err != nil {
						obs.LogErrorOrCancel(logger, err, "failed to update msg chain")
						return err
					}
				}
			}

			result, err = fp.callWithRetriesWithBudget(
				ctx, optAgentType, chainID, taskID, subtaskID, chain, activeExecutor, executionContext, remainingBudget,
			)
			if err != nil {
				if errors.Is(err, ErrAgentModelCallBudget) {
					if canForceConclude && !forcedConclusion {
						logger.WithError(err).WithField("iteration", iteration).
							Warn("agent model call budget spent; only exit tools remain")
						chain = append(chain, llms.TextParts(llms.ChatMessageTypeHuman, timeBudgetExitNotice()))
						if enterErr := enterExitOnly(iteration, "time_budget"); enterErr != nil {
							return enterErr
						}
						continue
					}
					if forcedConclusion && canFinalizeExitOnly && !exitOnlyFinalizeUsed {
						if finalizeErr := beginExitOnlyFinalize(iteration, "exit_only_model_call_timeout", err); finalizeErr != nil {
							return finalizeErr
						}
						continue
					}
				}
				obs.LogErrorOrCancel(logger, err, "failed to call agent chain")
				return err
			}

			if err := fp.updateMsgChainUsage(ctx, chainID, optAgentType, result.info, rollLastUpdateTime()); err != nil {
				obs.LogErrorOrCancel(logger, err, "failed to update msg chain usage")
				return err
			}
		}

		if len(result.funcCalls) == 0 {
			if optAgentType == pconfig.OptionsTypeAssistant {
				fp.storeAgentResponseToGraphiti(ctx, groupID, optAgentType, result, taskID, subtaskID, chainID)
				return fp.processAssistantResult(ctx, logger, chainID, chain, result, summarizer, summarizerHandler, rollLastUpdateTime())
			} else {
				// Build AI message with reasoning for reflector (universal pattern)
				reflectorMsg := llms.MessageContent{Role: llms.ChatMessageTypeAI}
				if part, ok := aiResponsePart(result.content, result.thinking); ok {
					reflectorMsg.Parts = append(reflectorMsg.Parts, part)
				}
				remainingBudget := budgetRemaining()
				if remainingBudget <= 0 {
					if canForceConclude && !forcedConclusion {
						chain = append(chain, reflectorMsg)
						chain = append(chain, llms.TextParts(llms.ChatMessageTypeHuman, timeBudgetExitNotice()))
						if err := enterExitOnly(iteration, "time_budget"); err != nil {
							return err
						}
						continue
					}
					if forcedConclusion && canFinalizeExitOnly && !exitOnlyFinalizeUsed {
						chain = append(chain, reflectorMsg)
						if err := beginExitOnlyFinalize(iteration, "exit_only_grace_elapsed", nil); err != nil {
							return err
						}
						continue
					}
				}
				result, err = fp.performReflector(
					ctx, optAgentType, chainID, taskID, subtaskID,
					append(chain, reflectorMsg), activeExecutor,
					fp.getLastHumanMessage(chain), result.content, executionContext, remainingBudget, 1)
				if err != nil {
					if errors.Is(err, ErrAgentModelCallBudget) {
						if canForceConclude && !forcedConclusion {
							chain = append(chain, reflectorMsg)
							chain = append(chain, llms.TextParts(llms.ChatMessageTypeHuman, timeBudgetExitNotice()))
							if enterErr := enterExitOnly(iteration, "time_budget"); enterErr != nil {
								return enterErr
							}
							continue
						}
						if forcedConclusion && canFinalizeExitOnly && !exitOnlyFinalizeUsed {
							chain = append(chain, reflectorMsg)
							if finalizeErr := beginExitOnlyFinalize(iteration, "exit_only_reflector_timeout", err); finalizeErr != nil {
								return finalizeErr
							}
							continue
						}
					}
					fields := logrus.Fields{}
					if result != nil {
						fields["content"] = result.content[:min(1000, len(result.content))]
						if !result.thinking.IsEmpty() {
							fields["thinking"] = result.thinking.Content[:min(1000, len(result.thinking.Content))]
						}
						fields["execution"] = executionContext[:min(1000, len(executionContext))]
					}
					obs.LogErrorOrCancel(logger.WithFields(fields), err, "failed to perform reflector")
					return err
				}
			}
		}

		fp.storeAgentResponseToGraphiti(ctx, groupID, optAgentType, result, taskID, subtaskID, chainID)

		msg := llms.MessageContent{Role: llms.ChatMessageTypeAI}
		// Universal pattern: preserve content with or without reasoning (works for all providers thanks to deduplication)
		if part, ok := aiResponsePart(result.content, result.thinking); ok {
			msg.Parts = append(msg.Parts, part)
		}
		for _, toolCall := range result.funcCalls {
			msg.Parts = append(msg.Parts, toolCall)
		}
		chain = append(chain, msg)

		if err := fp.updateMsgChain(ctx, optAgentType, chainID, chain, rollLastUpdateTime()); err != nil {
			obs.LogErrorOrCancel(logger, err, "failed to update msg chain")
			return err
		}

		for idx, toolCall := range result.funcCalls {
			if toolCall.FunctionCall == nil {
				continue
			}

			funcName := toolCall.FunctionCall.Name
			response, accepted, err := fp.execToolCallWithOutcome(
				ctx, optAgentType, chainID, idx, result, detector, activeExecutor, taskID, subtaskID, chain,
			)

			if errors.Is(err, ErrRepeatingToolCall) && canForceConclude && !forcedConclusion {
				exitTools := executor.GetBarrierToolNames()
				repeatCount := len(detector.funcCalls)

				response = repeatingToolExitResponse(funcName, repeatCount, exitTools)
				fp.storeToolExecutionToGraphiti(
					ctx, groupID, optAgentType, toolCall, response, nil, activeExecutor, taskID, subtaskID, chainID,
				)
				chain = append(chain, llms.MessageContent{
					Role: llms.ChatMessageTypeTool,
					Parts: []llms.ContentPart{
						llms.ToolCallResponse{
							ToolCallID: toolCall.ID,
							Name:       funcName,
							Content:    response,
						},
					},
				})

				// One assistant message may carry several tool calls. Close the
				// remaining calls without executing them so the next model turn
				// sees a response for every call it made.
				for _, pending := range result.funcCalls[idx+1:] {
					if pending.FunctionCall == nil {
						continue
					}
					pendingResponse := repeatingToolSkippedResponse(pending.FunctionCall.Name, exitTools)
					fp.storeToolExecutionToGraphiti(
						ctx, groupID, optAgentType, pending, pendingResponse, nil, activeExecutor, taskID, subtaskID, chainID,
					)
					chain = append(chain, llms.MessageContent{
						Role: llms.ChatMessageTypeTool,
						Parts: []llms.ContentPart{
							llms.ToolCallResponse{
								ToolCallID: pending.ID,
								Name:       pending.FunctionCall.Name,
								Content:    pendingResponse,
							},
						},
					})
				}

				chain = append(chain, llms.TextParts(
					llms.ChatMessageTypeHuman,
					repeatingToolExitHint(funcName, repeatCount, exitTools),
				))
				if err := enterExitOnly(iteration, "repeated_tool_call"); err != nil {
					return err
				}

				logger.WithFields(logrus.Fields{
					"iteration":    iteration,
					"func_name":    funcName,
					"repeat_count": repeatCount,
				}).Warn("repeated tool call stopped; only exit tools remain")

				continue
			}

			fp.storeToolExecutionToGraphiti(
				ctx, groupID, optAgentType, toolCall, response, err, activeExecutor, taskID, subtaskID, chainID,
			)

			if err != nil {
				obs.LogErrorOrCancel(logger.WithFields(logrus.Fields{
					"func_name": funcName,
					"func_args": toolCall.FunctionCall.Arguments,
				}), err, "failed to exec tool call")
				return err
			}

			chain = append(chain, llms.MessageContent{
				Role: llms.ChatMessageTypeTool,
				Parts: []llms.ContentPart{
					llms.ToolCallResponse{
						ToolCallID: toolCall.ID,
						Name:       funcName,
						Content:    response,
					},
				},
			})
			if err := fp.updateMsgChain(ctx, optAgentType, chainID, chain, rollLastUpdateTime()); err != nil {
				obs.LogErrorOrCancel(logger, err, "failed to update msg chain")
				return err
			}

			// Only an exit the handler actually accepted ends the chain. A
			// refusal, breaker hint, repair fallback, timeout or repeated-call
			// answer is still a response the model needs to act on.
			if executor.IsBarrierFunction(funcName) && accepted {
				wantToStop = true
			}
		}

		if wantToStop {
			return nil
		}

		if advice, ok := budgetNudge(iteration, adviceAfter, maxCallsLimit); ok && !nudged {
			nudged = true

			chain = append(chain, llms.TextParts(llms.ChatMessageTypeHuman, advice))
			if err := fp.updateMsgChain(ctx, optAgentType, chainID, chain, rollLastUpdateTime()); err != nil {
				obs.LogErrorOrCancel(logger, err, "failed to update msg chain")
				return err
			}

			logger.WithFields(logrus.Fields{
				"iteration": iteration,
				"limit":     maxCallsLimit,
			}).Info("tool budget spent, asking the agent to conclude")
		}

		if !forcedConclusion && !timeNudged {
			elapsed := time.Since(chainStarted)
			if advice, ok := timeBudgetNudge(elapsed, chainBudget, executor.GetBarrierToolNames()); ok {
				timeNudged = true

				chain = append(chain, llms.TextParts(llms.ChatMessageTypeHuman, advice))
				if err := fp.updateMsgChain(ctx, optAgentType, chainID, chain, rollLastUpdateTime()); err != nil {
					obs.LogErrorOrCancel(logger, err, "failed to update msg chain")
					return err
				}

				logger.WithFields(logrus.Fields{
					"elapsed_sec": int(elapsed.Seconds()),
					"budget_sec":  int(chainBudget.Seconds()),
				}).Info("time budget mostly spent, asking the agent to conclude")
			}
		}

		if summarizer != nil {
			// it returns the same chain state if error occurs
			chain, err = summarizer.SummarizeChain(ctx, summarizerHandler, chain, fp.tcIDTemplate)
			if err != nil {
				// log swallowed error
				_, observation := obs.Observer.NewObservation(ctx)
				observation.Event(
					langfuse.WithEventName("chain summarization error swallowed"),
					langfuse.WithEventInput(chain),
					langfuse.WithEventStatus(err.Error()),
					langfuse.WithEventLevel(langfuse.ObservationLevelWarning),
					langfuse.WithEventMetadata(langfuse.Metadata{
						"tc_id_template": fp.tcIDTemplate,
						"msg_chain_id":   chainID,
						"error":          err.Error(),
					}),
				)
				logger.WithError(err).Warn("failed to summarize chain")
			} else if err := fp.updateMsgChain(ctx, optAgentType, chainID, chain, rollLastUpdateTime()); err != nil {
				obs.LogErrorOrCancel(logger, err, "failed to update msg chain")
				return err
			}
		}
	}
}

// chainsToAnExit reports whether the agent's own tool list contains a tool its
// executor treats as an exit. The executor's barrier set is authoritative:
// analyst finding tools end a chain there even though the global tool mapping
// classifies them as store-result tools. An agent that was handed an exit is on
// a bounded job, whatever limit its role nominally carries.
func chainsToAnExit(executor tools.ContextToolsExecutor) bool {
	if executor == nil {
		return false
	}

	for _, tool := range executor.Tools() {
		if tool.Function == nil || tool.Function.Name == "" {
			continue
		}
		if executor.IsBarrierFunction(tool.Function.Name) {
			return true
		}
	}

	return false
}

// agentChainDuration bounds the wall-clock time an agent may spend before it is
// narrowed to its exit tool. The harness that drives a flow gives up at 30
// minutes; a commander that is still probing at 15 has enough evidence for a
// conclusion, and a specialist gets a shorter leash.
func agentChainDuration(optAgentType pconfig.ProviderOptionsType) time.Duration {
	switch optAgentType {
	case pconfig.OptionsTypeAssistant, pconfig.OptionsTypeCommander:
		return maxGeneralAgentChainDuration
	default:
		return maxLimitedAgentChainDuration
	}
}

// budgetAdviceIteration is the turn at which the budget message arrives. A general
// agent without an exit tool is exploring and gets the whole three fifths; one
// that already has its exit tool is spending turns it could have spent
// concluding, so the advice comes early and the hard limit stays where it is.
func budgetAdviceIteration(maxCallsLimit int, hasExit bool) int {
	advice := maxCallsLimit * 3 / 5
	if hasExit {
		advice = min(advice, exitToolAdviceIteration)
	}

	return min(advice, maxCallsLimit-maxAgentShutdownIterations-1)
}

// budgetNudge asks for a conclusion while there are still turns left to write
// one. A chain that only stops at the hard limit spends its final turns being
// told to give up, which is the one thing an agent that already has its evidence
// should not be doing.
func budgetNudge(iteration, adviceAfter, maxCallsLimit int) (string, bool) {
	if maxCallsLimit < 2*maxAgentShutdownIterations+4 || adviceAfter < 1 {
		return "", false
	}
	if iteration < adviceAfter || iteration >= maxCallsLimit-maxAgentShutdownIterations {
		return "", false
	}

	return fmt.Sprintf(
		"本次任务已用掉 %d/%d 次工具调用预算。停止扩大取证范围：用已有证据给出结论并调用你的收尾工具。确实缺最关键的一条证据时，只补那一条。",
		iteration, maxCallsLimit,
	), true
}

// timeBudgetNudge asks for a conclusion once most of the wall-clock budget is
// gone. A commander whose model calls are slow can spend its whole budget in a
// dozen iterations, long before the turn-count advice fires; without this it is
// narrowed to exit tools with no prior warning and no room left to conclude.
func timeBudgetNudge(elapsed, budget time.Duration, exitTools []string) (string, bool) {
	if budget <= 0 || elapsed <= 0 || elapsed*5 < budget*3 {
		return "", false
	}
	action := "用已有证据给出结论"
	if len(exitTools) > 0 {
		action = fmt.Sprintf("用已有证据给出结论并调用收尾工具 %s", strings.Join(exitTools, "、"))
	}

	return fmt.Sprintf(
		"本次任务已用掉 %d/%d 秒时间预算。停止扩大取证范围：%s；确实缺最关键的一条证据时，只补那一条。",
		int(elapsed.Seconds()), int(budget.Seconds()), action,
	), true
}

func (fp *flowProvider) execToolCall(
	ctx context.Context,
	optAgentType pconfig.ProviderOptionsType,
	chainID int64,
	toolCallIDx int,
	result *callResult,
	detector *repeatingDetector,
	executor tools.ContextToolsExecutor,
	taskID, subtaskID *int64,
	chain []llms.MessageContent,
) (string, error) {
	response, _, err := fp.execToolCallWithOutcome(
		ctx, optAgentType, chainID, toolCallIDx, result, detector, executor, taskID, subtaskID, chain,
	)
	return response, err
}

func (fp *flowProvider) execToolCallWithOutcome(
	ctx context.Context,
	optAgentType pconfig.ProviderOptionsType,
	chainID int64,
	toolCallIDx int,
	result *callResult,
	detector *repeatingDetector,
	executor tools.ContextToolsExecutor,
	taskID, subtaskID *int64,
	chain []llms.MessageContent,
) (string, bool, error) {
	var (
		streamID int64
		thinking string
	)

	// use streamID and thinking only for first tool call to minimize content
	if toolCallIDx == 0 {
		streamID = result.streamID
		if !result.thinking.IsEmpty() {
			thinking = result.thinking.Content
		}
	}

	toolCall := result.funcCalls[toolCallIDx]
	if toolCall.FunctionCall == nil {
		return "", false, fmt.Errorf("tool call function call is nil")
	}

	funcName := toolCall.FunctionCall.Name
	funcArgs := json.RawMessage(toolCall.FunctionCall.Arguments)
	rawInvalidArgs, hasInvalidArgs := result.invalidArgs[toolCallIDx]
	if hasInvalidArgs {
		funcArgs = json.RawMessage(rawInvalidArgs)
	}

	logger := logrus.WithContext(ctx).WithFields(enrichLogrusFields(fp.flowID, taskID, subtaskID, logrus.Fields{
		"agent":        fp.Type(),
		"func_name":    funcName,
		"func_args":    truncateRunes(string(funcArgs), 1000),
		"tool_call_id": toolCall.ID,
		"msg_chain_id": chainID,
	}))

	detectorCall := toolCall
	if hasInvalidArgs {
		functionCall := *toolCall.FunctionCall
		functionCall.Arguments = rawInvalidArgs
		detectorCall.FunctionCall = &functionCall
	}
	if detector.detect(detectorCall) {
		if len(detector.funcCalls) >= RepeatingToolCallThreshold+maxSoftDetectionsBeforeAbort {
			errMsg := fmt.Sprintf("tool '%s' repeated %d times consecutively, aborting chain", funcName, len(detector.funcCalls))
			logger.WithField("repeat_count", len(detector.funcCalls)).Error(errMsg)
			return "", false, fmt.Errorf("%w: %s", ErrRepeatingToolCall, errMsg)
		}

		response := repeatingToolResponse(funcName, len(detector.funcCalls), detector.lastResponse)

		_, observation := obs.Observer.NewObservation(ctx)
		observation.Event(
			langfuse.WithEventName("repeating tool call detected"),
			langfuse.WithEventInput(funcArgs),
			langfuse.WithEventMetadata(map[string]any{
				"tool_call_id": toolCall.ID,
				"tool_name":    funcName,
				"msg_chain_id": chainID,
			}),
			langfuse.WithEventStatus("failed"),
			langfuse.WithEventLevel(langfuse.ObservationLevelError),
			langfuse.WithEventOutput(response),
		)
		logger.Warn("failed to exec function: tool call is repeating")

		return response, false, nil
	}

	var (
		err      error
		response string
		accepted bool
	)
	budget := &toolCallFixBudget{}
	defer budget.close()
	argsNeedRepair := hasInvalidArgs

	for idx := 0; idx <= maxRetriesToCallFunction; idx++ {
		if idx == maxRetriesToCallFunction {
			err = fmt.Errorf("reached max retries to call function: %w", err)
			obs.LogErrorOrCancel(logger, err, "failed to exec function")
			return "", false, fmt.Errorf("failed to exec function '%s': %w", funcName, err)
		}

		if argsNeedRepair {
			argsNeedRepair = false
			err = invalidToolCallArgsError(funcArgs)
		} else {
			response, err = executor.Execute(ctx, streamID, toolCall.ID, funcName, funcName, thinking, funcArgs)
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return "", false, err
			}

			if toolExecutionTimedOut(err) {
				// A tool that ran out of its own time budget did not fail because
				// its arguments were malformed. Sending it to the argument fixer
				// burns the fixer's whole wall-clock budget and kills the chain,
				// which is what turned a single slow ops_sandbox collection into
				// a terminal task failure. Hand the timeout back to the model as
				// a usable tool answer and let it choose a lighter probe.
				if ctxErr := ctx.Err(); ctxErr != nil {
					return "", false, ctxErr
				}
				logger.WithError(err).Warn("tool execution timed out; returning a recoverable answer")

				return toolExecutionTimeoutResponse(funcName, err), false, nil
			}

			if errors.Is(err, tools.ErrFlowStateGuard) {
				// Not an argument-format problem: the flow/task/subtask is in a state
				// that makes this call impossible right now (task running, no plan
				// yet, stale subtask, ...). Retrying fixToolCallArgs can't change
				// that, so surface it to the agent immediately instead of burning
				// retries on "corrected" arguments that won't help.
				return "", false, err
			}

			logger.WithError(err).Warn("failed to exec function")

			funcExecErr := err
			funcSchema, err := executor.GetToolSchema(funcName)
			if err != nil {
				logger.WithError(err).Error("failed to get tool schema")
				return "", false, fmt.Errorf("failed to get tool schema: %w", err)
			}

			// The budget starts with the first repair attempt and spans every
			// round that follows, so retries inside fixToolCallArgs cannot
			// multiply the fix loop into fifteen model calls on a dead door.
			fixCtx := budget.context(ctx)
			if fixErr := fixCtx.Err(); fixErr != nil {
				if errors.Is(fixErr, context.Canceled) {
					return "", false, fixErr
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return "", false, ctxErr
				}
				logger.WithError(fixErr).Warn("tool call argument repair budget exhausted; returning a recoverable answer")

				return toolFixerBudgetResponse(funcName, fixErr), false, nil
			}

			funcArgs, err = fp.fixToolCallArgs(
				fixCtx, chainID, optAgentType, funcName, funcArgs, funcSchema, funcExecErr,
				toolEvidenceFromChain(chain),
			)
			if err != nil {
				obs.LogErrorOrCancel(logger, err, "failed to fix tool call args")
				if fixErr := fixCtx.Err(); fixErr != nil {
					if errors.Is(fixErr, context.Canceled) {
						return "", false, fixErr
					}
					if ctxErr := ctx.Err(); ctxErr != nil {
						return "", false, ctxErr
					}
					logger.WithError(fixErr).Warn("tool call argument repair budget exhausted; returning a recoverable answer")

					return toolFixerBudgetResponse(funcName, fixErr), false, nil
				}
				return "", false, correctorFailure(ctx, err, funcName, funcExecErr)
			}
			if fixErr := fixCtx.Err(); fixErr != nil {
				// A call that ignores cancellation must not buy another tool
				// attempt after the shared budget has already expired.
				if errors.Is(fixErr, context.Canceled) {
					return "", false, fixErr
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return "", false, ctxErr
				}
				logger.WithError(fixErr).Warn("tool call argument repair budget exhausted; returning a recoverable answer")

				return toolFixerBudgetResponse(funcName, fixErr), false, nil
			}
		} else {
			accepted = toolCallAccepted(executor, toolCall.ID, funcName)
			detector.lastResponse = response
			break
		}
	}

	return response, accepted, nil
}

// toolCallAccepted reports whether the executor accepted the call. Executors
// without the optional outcome capability keep the legacy nil-error contract.
func toolCallAccepted(executor tools.ContextToolsExecutor, callID, name string) bool {
	reporter, ok := executor.(tools.ToolCallOutcomeReporter)
	if !ok {
		return true
	}

	accepted, known := reporter.ToolCallAccepted(callID, name)
	if !known {
		return true
	}

	return accepted
}

func invalidToolCallArgsError(args json.RawMessage) error {
	var value any
	if err := json.Unmarshal(args, &value); err != nil {
		return fmt.Errorf("tool call arguments are not valid JSON: %w", err)
	}

	return errors.New("tool call arguments are not valid JSON")
}

// toolExecutionTimedOut separates a tool that genuinely exhausted its own
// time budget from an argument validation error that merely mentions a field
// such as timeout_seconds. The first is recoverable by choosing another probe;
// the second is exactly what the argument fixer exists for.
func toolExecutionTimedOut(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	text := strings.ToLower(err.Error())
	hasTimeout := false
	for _, marker := range []string{"context deadline", "deadline exceeded", "timed out", "timeout", "超时"} {
		if strings.Contains(text, marker) {
			hasTimeout = true
			break
		}
	}
	if !hasTimeout {
		return false
	}

	for _, marker := range []string{"invalid", "validation", "argument", "must be", "参数非法", "参数错误", "非法", "不能为空", "必须是"} {
		if strings.Contains(text, marker) {
			return false
		}
	}

	return true
}

func toolExecutionTimeoutResponse(funcName string, err error) string {
	return fmt.Sprintf(
		"工具 '%s' 执行超时，未在本次调用时限内完成。不要重复同样的调用：改用更轻量的工具、缩小查询范围，或基于已有证据继续。底层错误：%v",
		funcName, err,
	)
}

func toolFixerBudgetResponse(funcName string, err error) string {
	return fmt.Sprintf(
		"工具 '%s' 的参数修复预算已用完，本次调用没有执行。不要重复同一组参数：改用更简单的参数或换一个工具，并基于已有证据继续。底层错误：%v",
		funcName, err,
	)
}

func (fp *flowProvider) callWithRetries(
	ctx context.Context,
	optAgentType pconfig.ProviderOptionsType,
	chainID int64,
	taskID, subtaskID *int64,
	chain []llms.MessageContent,
	executor tools.ContextToolsExecutor,
	executionContext string,
) (*callResult, error) {
	return fp.callWithRetriesWithBudget(
		ctx, optAgentType, chainID, taskID, subtaskID, chain, executor, executionContext,
		agentChainDuration(optAgentType),
	)
}

func (fp *flowProvider) callWithRetriesWithBudget(
	ctx context.Context,
	optAgentType pconfig.ProviderOptionsType,
	chainID int64,
	taskID, subtaskID *int64,
	chain []llms.MessageContent,
	executor tools.ContextToolsExecutor,
	executionContext string,
	budget time.Duration,
) (*callResult, error) {
	var (
		err     error
		errs    []error
		msgType = database.MsglogTypeAnswer
		resp    *llms.ContentResponse
		result  callResult
	)

	logger := logrus.WithContext(ctx).WithFields(enrichLogrusFields(fp.flowID, taskID, subtaskID, logrus.Fields{
		"agent":        fp.Type(),
		"msg_chain_id": chainID,
		"agent_type":   optAgentType,
	}))

	budgetDeadline := time.Now().Add(budget)
	parentOwnsDeadline := false
	if deadline, ok := ctx.Deadline(); ok && !budgetDeadline.Before(deadline) {
		budgetDeadline = deadline
		parentOwnsDeadline = true
	}
	budgetError := func() error {
		return fmt.Errorf("%w: agent model call deadline exceeded after %s", ErrAgentModelCallBudget, budget)
	}
	if budget <= 0 {
		return nil, budgetError()
	}
	budgetTimer := time.NewTimer(time.Until(budgetDeadline))
	defer budgetTimer.Stop()

	fillResult := func(resp *llms.ContentResponse) error {
		var stopReason string
		var parts []string

		if resp == nil || len(resp.Choices) == 0 {
			return fmt.Errorf("no choices in response")
		}

		for _, choice := range resp.Choices {
			if stopReason == "" {
				stopReason = choice.StopReason
			}

			if choice.GenerationInfo != nil {
				result.info = choice.GenerationInfo
			}

			// Extract reasoning for logging/analytics (provider-aware)
			if result.thinking.IsEmpty() {
				if !choice.Reasoning.IsEmpty() {
					result.thinking = choice.Reasoning
				} else if len(choice.ToolCalls) > 0 && !choice.ToolCalls[0].Reasoning.IsEmpty() {
					// Gemini puts reasoning in first tool call when tools are used
					result.thinking = choice.ToolCalls[0].Reasoning
				}
			}

			if strings.TrimSpace(choice.Content) != "" {
				parts = append(parts, choice.Content)
			}

			for _, toolCall := range choice.ToolCalls {
				if toolCall.FunctionCall == nil {
					continue
				}
				prepared, rawInvalidArgs, invalid := prepareToolCall(toolCall)
				if invalid {
					logger.WithFields(logrus.Fields{
						"tool_call_id": prepared.ID,
						"tool_name":    prepared.FunctionCall.Name,
						"raw_args":     truncateRunes(rawInvalidArgs, 200),
					}).Warn("tool call has invalid JSON arguments, preserving the original arguments for repair and replacing the transcript copy with an empty object")
					if result.invalidArgs == nil {
						result.invalidArgs = make(map[int]string)
					}
					result.invalidArgs[len(result.funcCalls)] = rawInvalidArgs
				}
				result.funcCalls = append(result.funcCalls, prepared)
			}
		}

		result.content = strings.Join(parts, "\n")
		if strings.Trim(result.content, "' \"\n\r\t") == "" && len(result.funcCalls) == 0 {
			return fmt.Errorf("no content and tool calls in response: stop reason '%s'", stopReason)
		}

		return nil
	}

	for idx := 0; idx <= maxRetriesToCallAgentChain; idx++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("context canceled before calling agent chain: %w", ctxErr)
		}
		if !time.Now().Before(budgetDeadline) {
			if parentOwnsDeadline {
				return nil, fmt.Errorf("context canceled before calling agent chain: %w", context.DeadlineExceeded)
			}
			return nil, budgetError()
		}

		if idx == maxRetriesToCallAgentChain {
			reflectorResult, err := fp.performCallerReflector(
				ctx, optAgentType, chainID, taskID, subtaskID, chain, executor, executionContext,
				time.Until(budgetDeadline), errs,
			)
			if err != nil {
				msg := fmt.Sprintf("failed to call agent chain: max retries reached, %d", idx)
				// The final reflector failure determines whether fallback is safe.
				// Earlier model errors are context, not causes: joining them here
				// would make a later database failure look like a model refusal.
				return nil, fmt.Errorf("%s; prior attempts: %v: %w", msg, errors.Join(errs...), err)
			}

			return reflectorResult, nil
		}

		var streamCb streaming.Callback
		if fp.streamCb != nil {
			result.streamID = fp.callCounter.Add(1)
			streamCb = func(ctx context.Context, chunk streaming.Chunk) error {
				switch chunk.Type {
				case streaming.ChunkTypeReasoning:
					if chunk.Reasoning.IsEmpty() {
						return nil
					}
					return fp.streamCb(ctx, &StreamMessageChunk{
						Type:     StreamMessageChunkTypeThinking,
						MsgType:  msgType,
						Thinking: chunk.Reasoning,
						StreamID: result.streamID,
					})
				case streaming.ChunkTypeText:
					return fp.streamCb(ctx, &StreamMessageChunk{
						Type:     StreamMessageChunkTypeContent,
						MsgType:  msgType,
						Content:  chunk.Content,
						StreamID: result.streamID,
					})
				case streaming.ChunkTypeToolCall:
					// skip tool call chunks (we don't need them for now)
				case streaming.ChunkTypeDone:
					return fp.streamCb(ctx, &StreamMessageChunk{
						Type:     StreamMessageChunkTypeFlush,
						MsgType:  msgType,
						StreamID: result.streamID,
					})
				}
				return nil
			}
		}

		callCtx, cancelCall := context.WithDeadline(ctx, budgetDeadline)
		resp, err = fp.CallWithTools(callCtx, optAgentType, chain, executor.Tools(), streamCb)
		callCtxErr := callCtx.Err()
		cancelCall()

		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("context canceled while calling agent chain: %w", ctxErr)
		}
		if callCtxErr != nil && (err != nil || resp == nil) {
			if parentOwnsDeadline {
				return nil, fmt.Errorf("context canceled while calling agent chain: %w", context.DeadlineExceeded)
			}
			return nil, budgetError()
		}

		if err != nil {
			err = fmt.Errorf("%w: %w", ErrAgentModelCall, err)
		}
		if isDeterministicError(err) {
			return nil, fmt.Errorf("failed to call agent chain: %w", errors.Join(append(errs, err)...))
		}
		if err == nil {
			err = fillResult(resp)
			if err != nil {
				err = fmt.Errorf("%w: %w", ErrAgentModelCall, err)
			}
		}
		if err == nil {
			break
		} else {
			errs = append(errs, err)

			// Saying "will retry" for a call the loop is about to abandon is
			// what makes this line unreadable in a log. The wrapped ctx.Err() is
			// the same error the select below would return one statement later,
			// which matters: the provider replaces a cancellation with a bare
			// message of its own, and the controllers that unwind a stopped flow
			// test for context.Canceled with errors.Is.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("context canceled while waiting for retry: %w", ctxErr)
			}

			logger.WithFields(logrus.Fields{
				"retry_iteration": idx,
				"error":           err.Error()[:min(200, len(err.Error()))],
			}).Warn("agent chain call failed, will retry")
		}

		// The fifth failed attempt goes straight to the caller reflector: it is
		// the fallback model call, not another retry of this chain, so waiting
		// the 150s slot here would only spend the agent budget.
		if idx+1 < maxRetriesToCallAgentChain {
			retryTimer := time.NewTimer(retryBackoffDelay(delayBetweenRetries, idx+1))
			select {
			case <-retryTimer.C:
			case <-ctx.Done():
				retryTimer.Stop()
				return nil, fmt.Errorf("context canceled while waiting for retry: %w", ctx.Err())
			case <-budgetTimer.C:
				retryTimer.Stop()
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, fmt.Errorf("context canceled while waiting for retry: %w", ctxErr)
				}
				if parentOwnsDeadline {
					return nil, fmt.Errorf("context canceled while waiting for retry: %w", context.DeadlineExceeded)
				}
				return nil, budgetError()
			}
		}
	}

	if fp.streamCb != nil && result.streamID != 0 {
		_ = fp.streamCb(ctx, &StreamMessageChunk{
			Type:     StreamMessageChunkTypeUpdate,
			MsgType:  msgType,
			Content:  result.content,
			Thinking: result.thinking,
			StreamID: result.streamID,
		})
		// don't update stream by ID if we got content separately from tool calls
		// because we stored thinking and content into standalone messages
		if len(result.funcCalls) > 0 && result.content != "" {
			result.streamID = 0
		}
	}

	return &result, nil
}

// prepareToolCall repairs control characters and keeps the transcript copy
// valid JSON for the model API. When the arguments are still malformed, the
// original text is returned separately so execToolCall can hand it to the
// fixer instead of losing the model's partial intent behind an empty object.
func prepareToolCall(toolCall llms.ToolCall) (llms.ToolCall, string, bool) {
	if toolCall.FunctionCall == nil {
		return toolCall, "", false
	}

	functionCall := *toolCall.FunctionCall
	sanitizedArgs := cast.SanitizeJSONControlChars(functionCall.Arguments)
	toolCall.FunctionCall = &functionCall
	if !json.Valid([]byte(sanitizedArgs)) {
		functionCall.Arguments = "{}"

		return toolCall, sanitizedArgs, true
	}

	functionCall.Arguments = sanitizedArgs

	return toolCall, "", false
}

func (fp *flowProvider) performReflector(
	ctx context.Context,
	optOriginType pconfig.ProviderOptionsType,
	chainID int64,
	taskID, subtaskID *int64,
	chain []llms.MessageContent,
	executor tools.ContextToolsExecutor,
	humanMessage, content, executionContext string,
	budget time.Duration,
	iteration int,
) (*callResult, error) {
	ctx, span := obs.Observer.NewSpan(ctx, obs.SpanKindInternal, "providers.flowProvider.performReflector")
	defer span.End()

	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("context canceled before invoking reflector: %w", ctxErr)
	}
	if budget <= 0 {
		return nil, fmt.Errorf("%w: reflector has no time budget left", ErrAgentModelCallBudget)
	}

	budgetDeadline := time.Now().Add(budget)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(budgetDeadline) {
		budgetDeadline = deadline
	}
	budgetError := func() error {
		return fmt.Errorf("%w: reflector deadline exceeded after %s", ErrAgentModelCallBudget, budget)
	}

	var (
		msgChainType = database.MsgchainTypeReflector
		optAgentType = agentByChain[msgChainType]
	)

	logger := logrus.WithContext(ctx).WithFields(enrichLogrusFields(fp.flowID, taskID, subtaskID, logrus.Fields{
		"provider":     fp.Type(),
		"agent":        optAgentType,
		"origin":       optOriginType,
		"msg_chain_id": chainID,
		"iteration":    iteration,
	}))

	if iteration > maxReflectorCallsPerChain {
		msg := "reflector called too many times"
		_, observation := obs.Observer.NewObservation(ctx)
		observation.Event(
			langfuse.WithEventName("reflector limit calls reached"),
			langfuse.WithEventInput(content),
			langfuse.WithEventStatus("failed"),
			langfuse.WithEventLevel(langfuse.ObservationLevelError),
			langfuse.WithEventOutput(msg),
			langfuse.WithEventMetadata(map[string]any{
				"iteration": iteration,
			}),
		)
		logger.WithField("content", content[:min(1000, len(content))]).Warn(msg)
		return nil, fmt.Errorf("%w: %s", ErrAgentModelCall, msg)
	}

	logger.WithField("content", content[:min(1000, len(content))]).Warn("got message instead of tool call")

	reflectorContext := map[string]map[string]any{
		"user": {
			"Message":          content,
			"BarrierToolNames": executor.GetBarrierToolNames(),
		},
		"system": {
			"BarrierTools":     executor.GetBarrierTools(),
			"CurrentTime":      getCurrentTime(),
			"ExecutionContext": executionContext,
		},
	}

	if humanMessage != "" {
		reflectorContext["system"]["Request"] = humanMessage
	}

	ctx, observation := obs.Observer.NewObservation(ctx)
	reflectorAgent := observation.Agent(
		langfuse.WithAgentName("reflector"),
		langfuse.WithAgentInput(content),
		langfuse.WithAgentMetadata(langfuse.Metadata{
			"user_context":   reflectorContext["user"],
			"system_context": reflectorContext["system"],
		}),
	)
	ctx, observation = reflectorAgent.Observation(ctx)

	reflectorEvaluator := observation.Evaluator(
		langfuse.WithEvaluatorName("render reflector agent prompts"),
		langfuse.WithEvaluatorInput(reflectorContext),
		langfuse.WithEvaluatorMetadata(langfuse.Metadata{
			"user_context":   reflectorContext["user"],
			"system_context": reflectorContext["system"],
			"lang":           fp.language,
		}),
	)

	userReflectorTmpl, err := fp.prompter.RenderTemplate(templates.PromptTypeQuestionReflector, reflectorContext["user"])
	if err != nil {
		msg := "failed to get user reflector template"
		return nil, wrapErrorEndEvaluatorSpan(ctx, reflectorEvaluator, msg, err)
	}

	systemReflectorTmpl, err := fp.prompter.RenderTemplate(templates.PromptTypeReflector, reflectorContext["system"])
	if err != nil {
		msg := "failed to get system reflector template"
		return nil, wrapErrorEndEvaluatorSpan(ctx, reflectorEvaluator, msg, err)
	}

	reflectorEvaluator.End(
		langfuse.WithEvaluatorOutput(map[string]any{
			"user_template":   userReflectorTmpl,
			"system_template": systemReflectorTmpl,
		}),
		langfuse.WithEvaluatorStatus("success"),
		langfuse.WithEvaluatorLevel(langfuse.ObservationLevelDebug),
	)

	adviceCtx, cancelAdvice := context.WithDeadline(ctx, budgetDeadline)
	advice, err := fp.performSimpleChain(adviceCtx, taskID, subtaskID, optAgentType,
		msgChainType, systemReflectorTmpl, userReflectorTmpl)
	cancelAdvice()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("context canceled while preparing reflector advice: %w", ctxErr)
		}
		if !time.Now().Before(budgetDeadline) {
			return nil, budgetError()
		}
		advice = ToolPlaceholder
	}

	opts := []langfuse.AgentOption{
		langfuse.WithAgentStatus("failed"),
		langfuse.WithAgentOutput(advice),
		langfuse.WithAgentLevel(langfuse.ObservationLevelWarning),
	}
	defer func() {
		reflectorAgent.End(opts...)
	}()

	chain = append(chain, llms.TextParts(llms.ChatMessageTypeHuman, advice))
	remainingBudget := time.Until(budgetDeadline)
	if remainingBudget <= 0 {
		return nil, budgetError()
	}
	result, err := fp.callWithRetriesWithBudget(
		ctx, optOriginType, chainID, taskID, subtaskID, chain, executor, executionContext,
		remainingBudget,
	)
	if err != nil {
		obs.LogErrorOrCancel(logger, err, "failed to call agent chain by reflector")
		level := langfuse.ObservationLevelError
		if errors.Is(err, context.Canceled) {
			level = langfuse.ObservationLevelWarning
		}
		opts = append(opts,
			langfuse.WithAgentStatus(err.Error()),
			langfuse.WithAgentLevel(level),
		)
		return nil, err
	}

	// don't update duration delta for reflector because it's already included in the performAgentChain
	if err := fp.updateMsgChainUsage(ctx, chainID, optOriginType, result.info, 0); err != nil {
		logger.WithError(err).Error("failed to update msg chain usage")
		opts = append(opts,
			langfuse.WithAgentStatus(err.Error()),
			langfuse.WithAgentLevel(langfuse.ObservationLevelError),
		)
		return nil, err
	}

	// preserve reasoning in reflector response using universal pattern
	reflectorMsg := llms.MessageContent{Role: llms.ChatMessageTypeAI}
	if part, ok := aiResponsePart(result.content, result.thinking); ok {
		reflectorMsg.Parts = append(reflectorMsg.Parts, part)
	}
	chain = append(chain, reflectorMsg)
	if len(result.funcCalls) == 0 {
		// Check if we are already in a reflector retry cycle to prevent infinite recursion.
		// This blocks recursive performReflector calls after caller reflector was invoked.
		if isReflectorRetry(ctx) {
			logger.Error("reflector recursion detected: cannot recursively call reflector after caller reflector")
			return nil, fmt.Errorf("%w: reflector recursion detected: LLM returned no tool calls after reflector advice", ErrAgentModelCall)
		}

		remainingBudget = time.Until(budgetDeadline)
		if remainingBudget <= 0 {
			return nil, budgetError()
		}

		return fp.performReflector(ctx, optOriginType, chainID, taskID, subtaskID, chain, executor,
			humanMessage, result.content, executionContext, remainingBudget, iteration+1)
	}

	opts = append(opts, langfuse.WithAgentStatus("success"))
	return result, nil
}

func (fp *flowProvider) performCallerReflector(
	ctx context.Context,
	optAgentType pconfig.ProviderOptionsType,
	chainID int64,
	taskID, subtaskID *int64,
	chain []llms.MessageContent,
	executor tools.ContextToolsExecutor,
	executionContext string,
	budget time.Duration,
	errs []error,
) (*callResult, error) {
	ctx, span := obs.Observer.NewSpan(ctx, obs.SpanKindInternal, "providers.flowProvider.performCallerReflector")
	defer span.End()

	logger := logrus.WithContext(ctx).WithFields(enrichLogrusFields(fp.flowID, taskID, subtaskID, logrus.Fields{
		"provider":     fp.Type(),
		"agent":        optAgentType,
		"msg_chain_id": chainID,
		"errors_count": len(errs),
	})).WithError(errors.Join(errs...))

	// Check if we are already in a reflector retry cycle to prevent infinite recursion.
	// This blocks repeated calls to performCallerReflector after reflector advice failed.
	if isReflectorRetry(ctx) {
		logger.Error("reflector recursion detected: caller reflector already invoked in this chain")
		return nil, fmt.Errorf("%w: reflector recursion detected: cannot invoke caller reflector again after reflector advice failed", ErrAgentModelCall)
	}

	// Mark context to prevent any further reflector recursion.
	// This flag will be checked in:
	// 1. performCallerReflector (here) - if reflector advice fails again
	// 2. performReflector - before recursive call when no tool calls returned
	ctx = markReflectorRetry(ctx)
	logger = logger.WithContext(ctx)

	logger.Warn("max retries reached, invoking caller reflector for guidance")

	reflectorContent := fmt.Sprintf(
		"I'm having trouble generating a proper tool call response. "+
			"I've attempted %d times but each attempt failed with errors:\n\n%s\n\n"+
			"I'm not sure how to proceed correctly. Should I try a different approach, "+
			"or should I use one of the barrier tools to report this issue?",
		len(errs), errors.Join(errs...).Error(),
	)

	reflectorResult, err := fp.performReflector(
		ctx, optAgentType, chainID, taskID, subtaskID, chain, executor,
		fp.getLastHumanMessage(chain), reflectorContent, executionContext, budget, 1,
	)
	if err == nil {
		return reflectorResult, nil
	}

	return nil, fmt.Errorf("failed to perform caller reflector: %w", err)
}

func (fp *flowProvider) getLastHumanMessage(chain []llms.MessageContent) string {
	ast, err := cast.NewChainAST(chain, true)
	if err != nil {
		return ""
	}

	slices.Reverse(ast.Sections)
	for _, section := range ast.Sections {
		if section.Header.HumanMessage != nil {
			var hparts []string
			for _, part := range section.Header.HumanMessage.Parts {
				if text, ok := part.(llms.TextContent); ok {
					hparts = append(hparts, text.Text)
				}
			}
			return strings.Join(hparts, "\n")
		}
	}

	return ""
}

func (fp *flowProvider) processAssistantResult(
	ctx context.Context,
	logger *logrus.Entry,
	chainID int64,
	chain []llms.MessageContent,
	result *callResult,
	summarizer csum.Summarizer,
	summarizerHandler tools.SummarizeHandler,
	durationDelta float64,
) error {
	var err error

	processAssistantResultStartTime := time.Now()

	if fp.streamCb != nil {
		if result.streamID == 0 {
			result.streamID = fp.callCounter.Add(1)
		}
		err := fp.streamCb(ctx, &StreamMessageChunk{
			Type:     StreamMessageChunkTypeUpdate,
			MsgType:  database.MsglogTypeAnswer,
			Content:  result.content,
			Thinking: result.thinking,
			StreamID: result.streamID,
		})
		if err != nil {
			return fmt.Errorf("failed to stream assistant result: %w", err)
		}
	}

	if summarizer != nil {
		// it returns the same chain state if error occurs
		chain, err = summarizer.SummarizeChain(ctx, summarizerHandler, chain, fp.tcIDTemplate)
		if err != nil {
			// log swallowed error
			_, observation := obs.Observer.NewObservation(ctx)
			observation.Event(
				langfuse.WithEventName("chain summarization error swallowed"),
				langfuse.WithEventInput(chain),
				langfuse.WithEventStatus(err.Error()),
				langfuse.WithEventLevel(langfuse.ObservationLevelWarning),
				langfuse.WithEventMetadata(langfuse.Metadata{
					"tc_id_template": fp.tcIDTemplate,
					"msg_chain_id":   chainID,
					"error":          err.Error(),
				}),
			)
			logger.WithError(err).Warn("failed to summarize chain")
		}
	}

	// Preserve reasoning for assistant responses using universal pattern
	msg := llms.MessageContent{Role: llms.ChatMessageTypeAI}
	if part, ok := aiResponsePart(result.content, result.thinking); ok {
		msg.Parts = append(msg.Parts, part)
	}
	chain = append(chain, msg)
	durationDelta += time.Since(processAssistantResultStartTime).Seconds()
	if err := fp.updateMsgChain(ctx, pconfig.OptionsTypeAssistant, chainID, chain, durationDelta); err != nil {
		return fmt.Errorf("failed to update msg chain: %w", err)
	}

	return nil
}

func (fp *flowProvider) updateMsgChain(
	ctx context.Context,
	optAgentType pconfig.ProviderOptionsType,
	chainID int64,
	chain []llms.MessageContent,
	durationDelta float64,
) error {
	chainBlob, err := json.Marshal(chain)
	if err != nil {
		return fmt.Errorf("failed to marshal msg chain: %w", err)
	}

	_, err = fp.db.UpdateMsgChain(ctx, database.UpdateMsgChainParams{
		Chain:           chainBlob,
		DurationSeconds: durationDelta,
		Model:           fp.Model(optAgentType),
		ModelProvider:   string(fp.Type()),
		ID:              chainID,
	})
	if err != nil {
		return fmt.Errorf("failed to update msg chain in DB: %w", err)
	}

	return nil
}

func (fp *flowProvider) updateMsgChainUsage(
	ctx context.Context,
	chainID int64,
	optAgentType pconfig.ProviderOptionsType,
	info map[string]any,
	durationDelta float64,
) error {
	usage := fp.GetUsage(info)
	if usage.IsZero() {
		return nil
	}

	price := fp.GetPriceInfo(optAgentType)
	if price != nil {
		usage.UpdateCost(price)
	}

	_, err := fp.db.UpdateMsgChainUsage(ctx, database.UpdateMsgChainUsageParams{
		UsageIn:         usage.Input,
		UsageOut:        usage.Output,
		UsageCacheIn:    usage.CacheRead,
		UsageCacheOut:   usage.CacheWrite,
		UsageCostIn:     usage.CostInput,
		UsageCostOut:    usage.CostOutput,
		DurationSeconds: durationDelta,
		ID:              chainID,
	})
	if err != nil {
		return fmt.Errorf("failed to update msg chain usage in DB: %w", err)
	}

	return nil
}

// storeToGraphiti stores messages to Graphiti with timeout
func (fp *flowProvider) storeToGraphiti(
	ctx context.Context,
	observation langfuse.Observation,
	groupID string,
	messages []graphiti.Message,
) error {
	if fp.graphitiClient == nil || !fp.graphitiClient.IsEnabled() {
		return nil
	}

	storeCtx, cancel := context.WithTimeout(ctx, fp.graphitiClient.GetTimeout())
	defer cancel()

	err := fp.graphitiClient.AddMessages(storeCtx, graphiti.AddMessagesRequest{
		GroupID:  groupID,
		Messages: messages,
		Observation: &graphiti.Observation{
			ID:      observation.ID(),
			TraceID: observation.TraceID(),
			Time:    time.Now().UTC(),
		},
	})
	if err != nil {
		logrus.WithError(err).
			WithField("group_id", groupID).
			Warn("failed to store messages to graphiti")
	}

	return err
}

// storeAgentResponseToGraphiti stores agent response to Graphiti
func (fp *flowProvider) storeAgentResponseToGraphiti(
	ctx context.Context,
	groupID string,
	agentType pconfig.ProviderOptionsType,
	result *callResult,
	taskID, subtaskID *int64,
	chainID int64,
) {
	if fp.graphitiClient == nil || !fp.graphitiClient.IsEnabled() {
		return
	}

	if result.content == "" {
		return
	}

	tmpl, err := templates.ReadGraphitiTemplate("agent_response.tmpl")
	if err != nil {
		logrus.WithError(err).Warn("failed to read agent response template for graphiti")
		return
	}

	content, err := templates.RenderPrompt("agent_response", tmpl, map[string]any{
		"AgentType": string(agentType),
		"Response":  result.content,
		"TaskID":    templateScopeID(taskID),
		"SubtaskID": templateScopeID(subtaskID),
	})
	if err != nil {
		logrus.WithError(err).Warn("failed to render agent response template for graphiti")
		return
	}

	parts := []string{fmt.Sprintf("OpsAGI %s agent execution in flow %d", agentType, fp.flowID)}
	if taskID != nil {
		parts = append(parts, fmt.Sprintf("task %d", *taskID))
	}
	if subtaskID != nil {
		parts = append(parts, fmt.Sprintf("subtask %d", *subtaskID))
	}
	sourceDescription := strings.Join(parts, ", ")

	messages := []graphiti.Message{
		{
			Content:           content,
			Author:            fmt.Sprintf("%s Agent", string(agentType)),
			Timestamp:         time.Now(),
			Name:              "agent_response",
			SourceDescription: sourceDescription,
		},
	}
	logrus.WithField("messages", messages).Debug("storing agent response to graphiti")

	ctx, observation := obs.Observer.NewObservation(ctx)
	storeEvaluator := observation.Evaluator(
		langfuse.WithEvaluatorName("store messages to graphiti"),
		langfuse.WithEvaluatorInput(messages),
		langfuse.WithEvaluatorMetadata(langfuse.Metadata{
			"group_id":     groupID,
			"agent_type":   agentType,
			"task_id":      taskID,
			"subtask_id":   subtaskID,
			"msg_chain_id": chainID,
		}),
	)

	ctx, observation = storeEvaluator.Observation(ctx)
	if err := fp.storeToGraphiti(ctx, observation, groupID, messages); err != nil {
		storeEvaluator.End(
			langfuse.WithEvaluatorStatus(err.Error()),
			langfuse.WithEvaluatorLevel(langfuse.ObservationLevelError),
		)
		return
	}

	storeEvaluator.End(
		langfuse.WithEvaluatorStatus("success"),
	)
}

// storeToolExecutionToGraphiti stores tool execution to Graphiti
func (fp *flowProvider) storeToolExecutionToGraphiti(
	ctx context.Context,
	groupID string,
	agentType pconfig.ProviderOptionsType,
	toolCall llms.ToolCall,
	response string,
	execErr error,
	executor tools.ContextToolsExecutor,
	taskID, subtaskID *int64,
	chainID int64,
) {
	if fp.graphitiClient == nil || !fp.graphitiClient.IsEnabled() {
		return
	}

	if toolCall.FunctionCall == nil {
		return
	}

	funcName := toolCall.FunctionCall.Name
	funcArgs := toolCall.FunctionCall.Arguments

	registryDefs := tools.GetRegistryDefinitions()
	toolDef, ok := registryDefs[funcName]
	description := ""
	if ok {
		description = toolDef.Description
	}

	isBarrier := executor.IsBarrierFunction(funcName)

	status := "success"
	if execErr != nil {
		status = "failure"
		response = fmt.Sprintf("Error: %s", execErr.Error())
	}

	toolExecTmpl, err := templates.ReadGraphitiTemplate("tool_execution.tmpl")
	if err != nil {
		logrus.WithError(err).Warn("failed to read tool execution template for graphiti")
		return
	}

	toolExecContent, err := templates.RenderPrompt("tool_execution", toolExecTmpl, map[string]any{
		"ToolName":    funcName,
		"Description": description,
		"IsBarrier":   isBarrier,
		"Arguments":   funcArgs,
		"AgentType":   string(agentType),
		"Status":      status,
		"Result":      response,
		"TaskID":      templateScopeID(taskID),
		"SubtaskID":   templateScopeID(subtaskID),
	})
	if err != nil {
		logrus.WithError(err).Warn("failed to render tool execution template for graphiti")
		return
	}

	parts := []string{fmt.Sprintf("OpsAGI tool execution in flow %d", fp.flowID)}
	if taskID != nil {
		parts = append(parts, fmt.Sprintf("task %d", *taskID))
	}
	if subtaskID != nil {
		parts = append(parts, fmt.Sprintf("subtask %d", *subtaskID))
	}
	sourceDescription := strings.Join(parts, ", ")

	messages := []graphiti.Message{
		{
			Content:           toolExecContent,
			Author:            fmt.Sprintf("%s Agent", string(agentType)),
			Timestamp:         time.Now(),
			Name:              fmt.Sprintf("tool_execution_%s", funcName),
			SourceDescription: sourceDescription,
		},
	}

	ctx, observation := obs.Observer.NewObservation(ctx)
	storeEvaluator := observation.Evaluator(
		langfuse.WithEvaluatorName("store tool execution to graphiti"),
		langfuse.WithEvaluatorInput(messages),
		langfuse.WithEvaluatorMetadata(langfuse.Metadata{
			"group_id":     groupID,
			"agent_type":   agentType,
			"tool_name":    funcName,
			"tool_args":    funcArgs,
			"task_id":      taskID,
			"subtask_id":   subtaskID,
			"msg_chain_id": chainID,
		}),
	)

	ctx, observation = storeEvaluator.Observation(ctx)
	if err := fp.storeToGraphiti(ctx, observation, groupID, messages); err != nil {
		storeEvaluator.End(
			langfuse.WithEvaluatorStatus(err.Error()),
			langfuse.WithEvaluatorLevel(langfuse.ObservationLevelError),
		)
		return
	}

	storeEvaluator.End(
		langfuse.WithEvaluatorStatus("success"),
	)
}

// templateScopeID keeps a missing id out of the graphiti templates: text/template prints a nil
// pointer as "<nil>", and an assistant turn has no task, a generator or refiner run no subtask.
func templateScopeID(id *int64) string {
	if id == nil {
		return "-"
	}
	return strconv.FormatInt(*id, 10)
}

func aiResponsePart(content string, thinking *reasoning.ContentReasoning) (llms.ContentPart, bool) {
	if !thinking.IsEmpty() {
		return llms.TextPartWithReasoning(content, thinking), true
	}

	if content != "" {
		return llms.TextPart(content), true
	}

	return nil, false
}

func correctorFailure(ctx context.Context, correctorErr error, funcName string, funcExecErr error) error {
	if errors.Is(correctorErr, context.Canceled) || errors.Is(correctorErr, context.DeadlineExceeded) || ctx.Err() != nil {
		return correctorErr
	}
	return fmt.Errorf("failed to exec function '%s' and could not correct its arguments: %w", funcName, funcExecErr)
}
