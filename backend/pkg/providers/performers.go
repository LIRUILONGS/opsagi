package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"opsagi/pkg/cast"
	"opsagi/pkg/database"
	obs "opsagi/pkg/observability"
	"opsagi/pkg/providers/pconfig"
	"opsagi/pkg/tools"

	"github.com/sirupsen/logrus"
	"github.com/vxcontrol/langchaingo/llms"
	"github.com/vxcontrol/langchaingo/llms/reasoning"
)

func (fp *flowProvider) performTaskResultReporter(
	ctx context.Context,
	taskID, subtaskID *int64,
	systemReporterTmpl, userReporterTmpl, input string,
) (*tools.TaskResult, error) {
	var (
		taskResult   tools.TaskResult
		reported     bool
		msgChainType = database.MsgchainTypeReporter
		optAgentType = agentByChain[msgChainType]
	)

	chain := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, systemReporterTmpl),
		llms.TextParts(llms.ChatMessageTypeHuman, userReporterTmpl),
	}

	ctx = tools.PutAgentContext(ctx, msgChainType)
	cfg := tools.ReporterExecutorConfig{
		TaskID:    taskID,
		SubtaskID: subtaskID,
		ReportResult: func(ctx context.Context, name string, args json.RawMessage) (string, error) {
			decoded, err := decodeTaskResult(args)
			if err != nil {
				return "", err
			}
			taskResult = decoded
			reported = true
			return "report result successfully processed", nil
		},
	}
	executor, err := fp.executor.GetReporterExecutor(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to get reporter executor: %w", err)
	}

	chainBlob, err := json.Marshal(chain)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal msg chain: %w", err)
	}

	msgChain, err := fp.db.CreateMsgChain(ctx, database.CreateMsgChainParams{
		Type:          msgChainType,
		Model:         fp.Model(optAgentType),
		ModelProvider: string(fp.Type()),
		Chain:         chainBlob,
		FlowID:        fp.flowID,
		TaskID:        database.Int64ToNullInt64(taskID),
		SubtaskID:     database.Int64ToNullInt64(subtaskID),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create msg chain: %w", err)
	}

	err = fp.performAgentChain(ctx, optAgentType, msgChain.ID, taskID, subtaskID, chain, executor, fp.summarizer)
	if err != nil {
		return nil, fmt.Errorf("failed to get task reporter result: %w", err)
	}
	if !reported {
		return nil, fmt.Errorf("reporter chain ended without submitting report_result")
	}

	if agentCtx, ok := tools.GetAgentContext(ctx); ok {
		_, _ = fp.putAgentLog(
			ctx,
			agentCtx.ParentAgentType,
			agentCtx.CurrentAgentType,
			input,
			taskResult.Result,
			taskID,
			subtaskID,
		)
	}

	return &taskResult, nil
}

// decodeTaskResult validates the reporter's only exit. The schema marks result
// as required, but that only means the field is present: an empty string still
// decodes and would publish a blank write-up as a successful report. A complete
// report is accepted with either success flag so the controller can close it as
// finished while preserving the reporter's unverified/failure semantics in the
// task audit.
func decodeTaskResult(args json.RawMessage) (tools.TaskResult, error) {
	var result tools.TaskResult

	if err := json.Unmarshal(args, &result); err != nil {
		return result, fmt.Errorf("failed to unmarshal task result: %w", err)
	}
	if err := result.Validate(); err != nil {
		return result, fmt.Errorf("failed to unmarshal task result: %w", err)
	}
	if strings.TrimSpace(result.Result) == "" {
		return result, fmt.Errorf("result 为空：report_result 必须写清任务结论、证据与影响，空报告不被接受")
	}

	return result, nil
}

func (fp *flowProvider) performSubtasksGenerator(
	ctx context.Context,
	taskID int64,
	systemGeneratorTmpl, userGeneratorTmpl, input string,
) ([]tools.SubtaskInfo, error) {
	var (
		subtaskList  tools.SubtaskList
		msgChainType = database.MsgchainTypeGenerator
		optAgentType = agentByChain[msgChainType]
	)

	chain := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, systemGeneratorTmpl),
		llms.TextParts(llms.ChatMessageTypeHuman, userGeneratorTmpl),
	}

	ctx = tools.PutAgentContext(ctx, msgChainType)
	cfg := tools.GeneratorExecutorConfig{
		TaskID: taskID,
		SubtaskList: func(ctx context.Context, name string, args json.RawMessage) (string, error) {
			defaultMode := fp.flowModeForGenerator(ctx, taskID)
			decoded, err := decodeGeneratorSubtaskList(args, defaultMode)
			if err != nil {
				return "", err
			}
			subtaskList = decoded
			return "subtask list successfully processed", nil
		},
	}
	executor, err := fp.executor.GetGeneratorExecutor(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to get generator executor: %w", err)
	}

	chainBlob, err := json.Marshal(chain)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal msg chain: %w", err)
	}

	msgChain, err := fp.db.CreateMsgChain(ctx, database.CreateMsgChainParams{
		Type:          msgChainType,
		Model:         fp.Model(optAgentType),
		ModelProvider: string(fp.Type()),
		Chain:         chainBlob,
		FlowID:        fp.flowID,
		TaskID:        database.Int64ToNullInt64(&taskID),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create msg chain: %w", err)
	}

	err = fp.performAgentChain(ctx, optAgentType, msgChain.ID, &taskID, nil, chain, executor, fp.summarizer)
	if err != nil {
		return nil, fmt.Errorf("failed to get subtasks generator result: %w", err)
	}

	if agentCtx, ok := tools.GetAgentContext(ctx); ok {
		_, _ = fp.putAgentLog(
			ctx,
			agentCtx.ParentAgentType,
			agentCtx.CurrentAgentType,
			input,
			fp.subtasksToMarkdown(subtaskList.Subtasks),
			&taskID,
			nil,
		)
	}

	return subtaskList.Subtasks, nil
}

func decodeGeneratorSubtaskList(args json.RawMessage, defaultMode ...string) (tools.SubtaskList, error) {
	// Decode the envelope first so an omitted or null subtasks field stays
	// distinguishable from a value of the wrong type. The generator is allowed
	// to conclude that a task needs no decomposition: normalizePlan later turns
	// an empty plan into one commander subtask that executes the original task.
	var envelope struct {
		Subtasks json.RawMessage `json:"subtasks"`
		Message  string          `json:"message"`
	}
	if err := json.Unmarshal(args, &envelope); err != nil {
		if lenientErr := tools.DecodeLenientJSON(args, &envelope); lenientErr != nil {
			return tools.SubtaskList{}, fmt.Errorf("failed to unmarshal subtask list: %w", err)
		}
	}

	list := tools.SubtaskList{Message: envelope.Message}
	if rawSubtasks := strings.TrimSpace(string(envelope.Subtasks)); rawSubtasks != "" && rawSubtasks != "null" {
		if err := json.Unmarshal(envelope.Subtasks, &list.Subtasks); err != nil {
			if lenientErr := tools.DecodeLenientJSON(envelope.Subtasks, &list.Subtasks); lenientErr != nil {
				return tools.SubtaskList{}, fmt.Errorf("failed to unmarshal subtask list: %w", err)
			}
		}
	}
	if list.Subtasks == nil {
		list.Subtasks = tools.SubtaskInfos{}
	}
	mode := tools.PlanModeDiagnosis
	if len(defaultMode) > 0 {
		mode = defaultMode[0]
	}
	list.FillMissingModes(mode)
	if err := list.Validate(); err != nil {
		return list, fmt.Errorf("计划不完整: %w", err)
	}
	for i := range list.Subtasks {
		if strings.TrimSpace(list.Subtasks[i].AssignedTo) == "" {
			return list, fmt.Errorf(
				"第 %d 条子任务: 缺少 assigned_to：必须显式指定执行者（commander / triage / log_analyst / metrics_analyst / change_analyst），不能依赖默认 commander",
				i+1)
		}
	}
	return list, nil
}

// flowModeForGenerator prefers the flow's explicit type over the planner's own
// guess. Auto flows keep the diagnosis default, which is the conservative exit:
// it can waste a probe but cannot accept an unmeasured optimisation.
func (fp *flowProvider) flowModeForGenerator(ctx context.Context, taskID int64) string {
	task, err := fp.db.GetTask(ctx, taskID)
	if err != nil {
		return tools.PlanModeDiagnosis
	}
	flow, err := fp.db.GetFlow(ctx, task.FlowID)
	if err != nil || (flow.FlowType != tools.PlanModeDiagnosis && flow.FlowType != tools.PlanModeOptimization) {
		return tools.PlanModeDiagnosis
	}
	return flow.FlowType
}

func (fp *flowProvider) performSubtasksRefiner(
	ctx context.Context,
	taskID int64,
	plannedSubtasks []database.Subtask,
	systemRefinerTmpl, userRefinerTmpl, input string,
) ([]tools.SubtaskInfo, error) {
	var (
		subtaskPatch tools.SubtaskPatch
		refined      bool
		chain        []llms.MessageContent
		msgChainType = database.MsgchainTypeRefiner
		optAgentType = agentByChain[msgChainType]
	)

	logger := logrus.WithContext(ctx).WithFields(logrus.Fields{
		"task_id":        taskID,
		"planned_count":  len(plannedSubtasks),
		"msg_chain_type": msgChainType,
		"opt_agent_type": optAgentType,
	})

	logger.Debug("starting subtasks refiner")

	startTime := time.Now()

	restoreChain := func(msgChain json.RawMessage) ([]llms.MessageContent, error) {
		var msgList []llms.MessageContent
		err := json.Unmarshal(msgChain, &msgList)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal msg chain: %w", err)
		}

		ast, err := cast.NewChainAST(msgList, true)
		if err != nil {
			return nil, fmt.Errorf("failed to create refiner chain ast: %w", err)
		}

		if len(ast.Sections) == 0 {
			return nil, fmt.Errorf("failed to get sections from refiner chain ast")
		}

		systemSection := ast.Sections[0] // there may be multiple sections due to reflector agent
		systemMessage := llms.TextParts(llms.ChatMessageTypeSystem, systemRefinerTmpl)
		systemSection.Header.SystemMessage = &systemMessage

		// remove the last report with subtasks list/patch
		for idx := len(systemSection.Body) - 1; idx >= 0; idx-- {
			if systemSection.Body[idx].Type == cast.RequestResponse {
				systemSection.Body = systemSection.Body[:idx]
				break
			}
		}

		// build human message with tool calls history
		// we combine the history into single part for better LLMs compatibility
		toolCalls := extractToolCallsFromChain(systemSection.Messages())
		toolCallsHistory := extractHistoryFromHumanMessage(systemSection.Header.HumanMessage)
		combinedToolCallsHistory := appendNewToolCallsToHistory(toolCallsHistory, toolCalls)
		combinedUserRefinerTmpl := combineHistoryToolCallsToHumanMessage(combinedToolCallsHistory, userRefinerTmpl)
		humanMessage := llms.TextParts(llms.ChatMessageTypeHuman, combinedUserRefinerTmpl)
		systemSection.Header.HumanMessage = &humanMessage

		// reset messages in the chain, it's already saved in the header
		systemSection.Body = []*cast.BodyPair{}

		// restore the chain
		return systemSection.Messages(), nil
	}

	msgChain, err := fp.db.GetFlowTaskTypeLastMsgChain(ctx, database.GetFlowTaskTypeLastMsgChainParams{
		FlowID: fp.flowID,
		TaskID: database.Int64ToNullInt64(&taskID),
		Type:   msgChainType,
	})
	if err != nil || isEmptyChain(msgChain.Chain) {
		// fallback to generator chain if refiner chain is not found or empty
		msgChain, err = fp.db.GetFlowTaskTypeLastMsgChain(ctx, database.GetFlowTaskTypeLastMsgChainParams{
			FlowID: fp.flowID,
			TaskID: database.Int64ToNullInt64(&taskID),
			Type:   database.MsgchainTypeGenerator,
		})
		if err != nil || isEmptyChain(msgChain.Chain) {
			// is unexpected, but we should fallback to empty chain
			chain = []llms.MessageContent{
				llms.TextParts(llms.ChatMessageTypeSystem, systemRefinerTmpl),
				llms.TextParts(llms.ChatMessageTypeHuman, userRefinerTmpl),
			}
		} else {
			if chain, err = restoreChain(msgChain.Chain); err != nil {
				return nil, fmt.Errorf("failed to restore chain from generator state: %w", err)
			}
		}
	} else {
		if chain, err = restoreChain(msgChain.Chain); err != nil {
			return nil, fmt.Errorf("failed to restore chain from refiner state: %w", err)
		}
	}

	ctx = tools.PutAgentContext(ctx, msgChainType)
	cfg := tools.RefinerExecutorConfig{
		TaskID: taskID,
		SubtaskPatch: func(ctx context.Context, name string, args json.RawMessage) (string, error) {
			logger.WithField("args_len", len(args)).Debug("received subtask patch")
			decoded, err := decodeSubtaskPatch(args)
			if err != nil {
				logger.WithError(err).Error("invalid subtask patch")
				return "", err
			}
			subtaskPatch = decoded
			refined = true
			logger.WithField("operations_count", len(subtaskPatch.Operations)).Debug("subtask patch validated")
			return "subtask patch successfully processed", nil
		},
	}
	executor, err := fp.executor.GetRefinerExecutor(cfg)
	if err != nil {
		logger.WithError(err).Error("failed to get refiner executor")
		return nil, fmt.Errorf("failed to get refiner executor: %w", err)
	}

	chainBlob, err := json.Marshal(chain)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal msg chain: %w", err)
	}

	msgChain, err = fp.db.CreateMsgChain(ctx, database.CreateMsgChainParams{
		Type:            msgChainType,
		Model:           fp.Model(optAgentType),
		ModelProvider:   string(fp.Type()),
		Chain:           chainBlob,
		FlowID:          fp.flowID,
		TaskID:          database.Int64ToNullInt64(&taskID),
		DurationSeconds: time.Since(startTime).Seconds(),
	})
	if err != nil {
		obs.LogErrorOrCancel(logger, err, "failed to create msg chain")
		return nil, fmt.Errorf("failed to create msg chain: %w", err)
	}

	logger.WithField("msg_chain_id", msgChain.ID).Debug("created msg chain for refiner")

	err = fp.performAgentChain(ctx, optAgentType, msgChain.ID, &taskID, nil, chain, executor, fp.summarizer)
	if err != nil {
		obs.LogErrorOrCancel(logger, err, "failed to perform subtasks refiner agent chain")
		return nil, fmt.Errorf("failed to get subtasks refiner result: %w", err)
	}
	if !refined {
		// A model that never calls its exit is a model failure, not an empty
		// patch: the controller can keep the existing plan when it still has
		// created subtasks instead of failing an autonomous task outright.
		return nil, fmt.Errorf("%w: refiner chain ended without submitting subtask_patch", ErrAgentModelCall)
	}

	// Apply the patch operations to the planned subtasks
	result, err := applySubtaskOperationsForLanguage(plannedSubtasks, subtaskPatch, logger, fp.language)
	if err != nil {
		logger.WithError(err).Error("failed to apply subtask operations")
		return nil, fmt.Errorf("%w: failed to apply subtask operations: %w", ErrAgentModelCall, err)
	}

	logger.WithFields(logrus.Fields{
		"input_count":  len(plannedSubtasks),
		"output_count": len(result),
		"operations":   len(subtaskPatch.Operations),
	}).Debug("successfully applied subtask patch")

	subtasks := convertSubtaskInfoPatch(result)
	if agentCtx, ok := tools.GetAgentContext(ctx); ok {
		_, _ = fp.putAgentLog(
			ctx,
			agentCtx.ParentAgentType,
			agentCtx.CurrentAgentType,
			input,
			fp.subtasksToMarkdown(subtasks),
			&taskID,
			nil,
		)
	}

	return subtasks, nil
}

// decodeSubtaskPatch validates the refiner's only exit. A missing operations
// list is accepted only when the message explicitly says the plan needs no
// change; otherwise it is an omitted edit, not an empty patch.
func decodeSubtaskPatch(args json.RawMessage) (tools.SubtaskPatch, error) {
	var patch tools.SubtaskPatch

	if err := json.Unmarshal(args, &patch); err != nil {
		return patch, fmt.Errorf("failed to unmarshal subtask patch: %w", err)
	}
	dropEmptyModifyOperations(&patch)
	if err := patch.Validate(); err != nil {
		return patch, fmt.Errorf("invalid subtask patch: %w", err)
	}
	if patch.Operations == nil {
		if !subtaskPatchMessageMeansNoChanges(patch.Message) {
			return patch, fmt.Errorf("operations 缺失：subtask_patch 必须显式给出操作列表，无改动也要传空数组")
		}
		patch.Operations = tools.SubtaskOperations{}
	}
	if strings.TrimSpace(patch.Message) == "" {
		return patch, fmt.Errorf("message 为空：subtask_patch 必须说明这次修订依据哪条结论")
	}
	for i := range patch.Operations {
		op := patch.Operations[i]
		if op.Op == tools.SubtaskOpAdd && strings.TrimSpace(op.AssignedTo) == "" {
			return patch, fmt.Errorf(
				"operation %d: 缺少 assigned_to：add 必须显式指定执行者（commander / triage / log_analyst / metrics_analyst / change_analyst），不能依赖默认 commander",
				i)
		}
	}

	return patch, nil
}

func dropEmptyModifyOperations(patch *tools.SubtaskPatch) {
	if patch.Operations == nil {
		return
	}

	kept := make(tools.SubtaskOperations, 0, len(patch.Operations))
	for _, op := range patch.Operations {
		if op.Op == tools.SubtaskOpModify &&
			op.ID != nil &&
			op.Title == "" &&
			op.Description == "" &&
			op.Mode == "" &&
			strings.TrimSpace(op.AssignedTo) == "" &&
			op.ExpectedSignal == "" {
			continue
		}
		kept = append(kept, op)
	}
	patch.Operations = kept
}

var subtaskPatchNoChangePhrases = []string{
	"no changes", "no change",
	"无需改动", "无需修改", "无需变更", "无需调整",
	"不需要改动", "不需要修改", "不需要变更", "不需要调整",
	"无改动", "计划不变", "保持不变", "unchanged",
}

var subtaskPatchChangeTerms = []string{
	"add", "remove", "delete", "drop", "modify", "update", "change",
	"reorder", "re-order", "insert", "append", "prepend", "replace",
	"rewrite", "revise", "merge", "split", "create", "prune", "move",
	"amend", "edit", "trim", "extend", "expand", "shorten", "rename",
	"relabel", "renumber", "consolidate", "eliminate", "introduce",
	"swap", "shift", "promote", "demote", "attach", "detach", "subtract",
	"adjust", "tweak", "reorganize", "restructure", "streamline", "simplify",
	"clarify", "correct", "but", "however", "except",
	"新增", "添加", "增加", "删除", "删掉", "移除", "去掉", "修改",
	"变更", "更改", "改写", "调整", "重排", "排序", "更新", "替换",
	"补充", "合并", "拆分", "重命名", "改动",
}

func subtaskPatchMessageMeansNoChanges(message string) bool {
	text := strings.ToLower(strings.TrimSpace(message))
	if text == "" {
		return false
	}

	found := false
	for _, phrase := range subtaskPatchNoChangePhrases {
		if strings.Contains(text, phrase) {
			found = true
			text = strings.ReplaceAll(text, phrase, " ")
		}
	}
	if !found {
		return false
	}

	for _, term := range subtaskPatchChangeTerms {
		if strings.Contains(text, term) {
			return false
		}
	}

	return true
}

// performPlanner invokes adviser to create an execution plan for agent tasks

func (fp *flowProvider) performSimpleChain(
	ctx context.Context,
	taskID, subtaskID *int64,
	opt pconfig.ProviderOptionsType,
	msgChainType database.MsgchainType,
	systemTmpl, userTmpl string,
) (string, error) {
	startTime := time.Now()

	chain := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, systemTmpl),
		llms.TextParts(llms.ChatMessageTypeHuman, userTmpl),
	}

	resp, err := retryTransient(ctx, delayBetweenRetries, func() (*llms.ContentResponse, error) {
		return fp.CallEx(ctx, opt, chain, nil)
	})
	if err != nil {
		return "", fmt.Errorf("failed to call simple chain: %w", err)
	}

	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("no choices in response")
	}

	var parts []string
	var usage pconfig.CallUsage
	var reasoning *reasoning.ContentReasoning
	for _, choice := range resp.Choices {
		parts = append(parts, choice.Content)
		usage.Merge(fp.GetUsage(choice.GenerationInfo))
		// Preserve reasoning from first choice for simple chains (safe for all providers)
		if reasoning == nil && !choice.Reasoning.IsEmpty() {
			reasoning = choice.Reasoning
		}
	}

	// Update cost based on price info
	usage.UpdateCost(fp.GetPriceInfo(opt))

	// Universal pattern for simple chains - preserve reasoning if present
	msg := llms.MessageContent{Role: llms.ChatMessageTypeAI}
	content := strings.Join(parts, "\n")
	if part, ok := aiResponsePart(content, reasoning); ok {
		msg.Parts = append(msg.Parts, part)
	}
	chain = append(chain, msg)

	chainBlob, err := json.Marshal(chain)
	if err != nil {
		return "", fmt.Errorf("failed to marshal summarizer msg chain: %w", err)
	}

	if _, err = fp.db.CreateMsgChain(ctx, database.CreateMsgChainParams{
		Type:            msgChainType,
		Model:           fp.Model(opt),
		ModelProvider:   string(fp.Type()),
		UsageIn:         usage.Input,
		UsageOut:        usage.Output,
		UsageCacheIn:    usage.CacheRead,
		UsageCacheOut:   usage.CacheWrite,
		UsageCostIn:     usage.CostInput,
		UsageCostOut:    usage.CostOutput,
		DurationSeconds: time.Since(startTime).Seconds(),
		Chain:           chainBlob,
		FlowID:          fp.flowID,
		TaskID:          database.Int64ToNullInt64(taskID),
		SubtaskID:       database.Int64ToNullInt64(subtaskID),
	}); err != nil {
		return "", fmt.Errorf("failed to create simple msg chain: %w", err)
	}

	return strings.Join(parts, "\n\n"), nil
}
