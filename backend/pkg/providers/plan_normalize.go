package providers

import (
	"context"
	"strings"

	"opsagi/pkg/database"
	"opsagi/pkg/tools"
)

const (
	closingCommanderTitle   = "汇总已有子任务证据并按 flow 模式收口"
	emptyPlanCommanderTitle = "执行原始任务并按 flow 模式收口"
)

// explicitFlowMode returns the flow type when it names a concrete chain. Auto
// flows keep the plan's own modes, which is the pre-flow-type behaviour.
func explicitFlowMode(flowType string) string {
	switch strings.ToLower(strings.TrimSpace(flowType)) {
	case tools.PlanModeDiagnosis:
		return tools.PlanModeDiagnosis
	case tools.PlanModeOptimization:
		return tools.PlanModeOptimization
	default:
		return ""
	}
}

// planDefaultMode chooses the mode for a synthetic closing subtask. A concrete
// flow type wins; otherwise the plan's own first valid mode is inherited, and a
// plan with no usable mode falls back to diagnosis.
func planDefaultMode(plan []tools.SubtaskInfo, flowType string) string {
	if mode := explicitFlowMode(flowType); mode != "" {
		return mode
	}

	for _, subtask := range plan {
		if subtask.Mode == tools.PlanModeDiagnosis || subtask.Mode == tools.PlanModeOptimization {
			return subtask.Mode
		}
	}

	return tools.PlanModeDiagnosis
}

func isCommanderSubtask(subtask tools.SubtaskInfo) bool {
	return strings.EqualFold(strings.TrimSpace(subtask.AssignedTo), tools.CommanderRoleName)
}

func commanderClosingSubtask(mode string, emptyPlan bool, lang string) tools.SubtaskInfo {
	if mode != tools.PlanModeOptimization {
		mode = tools.PlanModeDiagnosis
	}

	title := closingCommanderTitle
	description := "汇总已有子任务证据，按 flow 模式调用 diagnosis（故障诊断）或 optimization_result（性能优化）完成收口，不要重复取证。"
	if emptyPlan {
		title = emptyPlanCommanderTitle
		description = "执行原始任务，按 flow 模式调用 diagnosis（故障诊断）或 optimization_result（性能优化）完成收口。"
	}

	switch mode {
	case tools.PlanModeDiagnosis:
		if emptyPlan {
			description = "执行原始任务，按故障诊断模式调用 diagnosis 完成收口，不要引入计划外的新假设。"
		} else {
			description = "汇总已有子任务证据，按故障诊断模式调用 diagnosis 完成收口，不要重复取证，也不要引入计划外的新假设。"
		}
	case tools.PlanModeOptimization:
		if emptyPlan {
			description = "执行原始任务，按性能优化模式调用 optimization_result 完成收口，不要引入计划外的新假设。"
		} else {
			description = "汇总已有子任务证据，按性能优化模式调用 optimization_result 完成收口，不要重复取证，也不要引入计划外的新假设。"
		}
	}

	return tools.SubtaskInfo{
		Title:          title,
		Description:    description,
		Mode:           mode,
		AssignedTo:     tools.CommanderRoleName,
		ExpectedSignal: tools.ClosingExpectedSignalHint(mode, lang),
	}
}

func mergeCommanderRequirements(closing tools.SubtaskInfo, earlier []tools.SubtaskInfo) tools.SubtaskInfo {
	rawClosingDescription := strings.TrimSpace(closing.Description)
	closing.Title = strings.TrimSpace(closing.Title)
	closing.Description = strings.TrimSpace(stripTrailingPlanHints(rawClosingDescription))
	closing.ExpectedSignal = tools.RecoverExpectedSignal(closing.ExpectedSignal, rawClosingDescription)

	if closing.Title == "" {
		for _, subtask := range earlier {
			if title := strings.TrimSpace(subtask.Title); title != "" {
				closing.Title = title
				break
			}
		}
	}

	descriptions := make([]string, 0, len(earlier)+1)
	seenDescriptions := make(map[string]struct{}, len(earlier)+1)
	addDescription := func(text string) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		if _, ok := seenDescriptions[text]; ok {
			return
		}
		seenDescriptions[text] = struct{}{}
		descriptions = append(descriptions, text)
	}

	signals := make([]string, 0, len(earlier)+1)
	seenSignals := make(map[string]struct{}, len(earlier)+1)
	addSignal := func(text string) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		if _, ok := seenSignals[text]; ok {
			return
		}
		seenSignals[text] = struct{}{}
		signals = append(signals, text)
	}

	addDescription(closing.Description)
	addSignal(closing.ExpectedSignal)

	for _, subtask := range earlier {
		title := strings.TrimSpace(subtask.Title)
		rawDescription := strings.TrimSpace(subtask.Description)
		description := strings.TrimSpace(stripTrailingPlanHints(rawDescription))
		signal := tools.RecoverExpectedSignal(subtask.ExpectedSignal, rawDescription)
		if description == "" {
			if title != "" && title != closing.Title {
				addDescription("早期 commander 子任务「" + title + "」的取证要求")
			}
		} else if _, duplicate := seenDescriptions[description]; !duplicate {
			requirement := description
			if title != "" {
				requirement = "早期 commander 子任务「" + title + "」的取证要求：\n" + description
			}
			seenDescriptions[description] = struct{}{}
			descriptions = append(descriptions, requirement)
		}
		addSignal(signal)
	}

	closing.Description = strings.Join(descriptions, "\n\n")
	closing.ExpectedSignal = strings.Join(signals, "\n")
	return closing
}

func stripTrailingPlanHints(description string) string {
	body := strings.TrimRight(description, " \t\r\n")
	for {
		idx := strings.LastIndex(body, "\n\n")
		block := body
		if idx >= 0 {
			block = strings.TrimSpace(body[idx+2:])
		}
		if !isPlanHintBlock(block) {
			return body
		}
		if idx < 0 {
			return ""
		}
		body = strings.TrimRight(body[:idx], " \t\r\n")
	}
}

func isPlanHintBlock(block string) bool {
	for _, lang := range []string{"Chinese", "English"} {
		labels := tools.PlanLabelsFor(lang)
		if strings.HasPrefix(block, labels.ExpectedSignal+labels.Sep) ||
			strings.HasPrefix(block, labels.AssignedTo+labels.Sep) {
			return true
		}
	}

	return false
}

// hasFinishedCommander reports whether this task already has a commander that
// finished a real closing subtask. In that case a refinement round must not
// append a second closing subtask. A specialist task auto-reassigned to the
// commander toolset also has assigned_role=commander, but its reassignment note
// marks it as evidence collection rather than the conclusion.
func hasFinishedCommander(completed []database.Subtask) bool {
	for _, subtask := range completed {
		if subtask.Status == database.SubtaskStatusFinished &&
			strings.EqualFold(strings.TrimSpace(subtask.AssignedRole), tools.CommanderRoleName) &&
			!strings.Contains(subtask.Description, tools.AutoReassignNotePrefix) {
			return true
		}
	}

	return false
}

// normalizeSubtaskPlan makes the planner output deterministic before the
// controller persists it:
//   - an explicit flow type overrides every plan entry's mode;
//   - duplicate commander subtasks are folded into the last commander so early
//     forensic requirements survive without producing a second closure;
//   - the plan always ends with exactly one commander closing subtask;
//   - at most TasksNumberLimit-1 analyst subtasks are kept before that closer;
//   - an empty plan becomes one commander subtask that closes the task itself.
//
// A finished commander already in the task suppresses the extra closer: the
// remaining refinement plan may add analysts, but the conclusion was recorded.
func normalizeSubtaskPlan(plan []tools.SubtaskInfo, flowType string, completed []database.Subtask) []tools.SubtaskInfo {
	return normalizeSubtaskPlanForLanguage(plan, flowType, completed, "")
}

func normalizeSubtaskPlanForLanguage(plan []tools.SubtaskInfo, flowType string, completed []database.Subtask, lang string) []tools.SubtaskInfo {
	flowMode := explicitFlowMode(flowType)
	if flowMode != "" {
		for i := range plan {
			plan[i].Mode = flowMode
		}
	}

	if hasFinishedCommander(completed) {
		// A finished commander already recorded the conclusion. Anything the
		// refiner adds after that point is follow-up analysis, never a second
		// closing subtask; dropping it here keeps the plan's commander unique
		// even when the model ignores the prompt and appends one anyway.
		followUps := make([]tools.SubtaskInfo, 0, len(plan))
		for _, subtask := range plan {
			if isCommanderSubtask(subtask) {
				continue
			}
			followUps = append(followUps, subtask)
		}

		maxFollowUps := max(TasksNumberLimit-len(completed), 0)
		if len(followUps) > maxFollowUps {
			followUps = followUps[:maxFollowUps]
		}
		ensurePlanExpectedSignals(followUps, lang)

		return followUps
	}

	lastCommander := -1
	for i := range plan {
		if isCommanderSubtask(plan[i]) {
			lastCommander = i
		}
	}

	analyses := make([]tools.SubtaskInfo, 0, len(plan)+1)
	var closing tools.SubtaskInfo

	if lastCommander >= 0 {
		closing = plan[lastCommander]
		earlierCommanders := make([]tools.SubtaskInfo, 0, lastCommander)
		for i := range plan {
			if i == lastCommander {
				continue
			}
			if isCommanderSubtask(plan[i]) {
				earlierCommanders = append(earlierCommanders, plan[i])
				continue
			}
			analyses = append(analyses, plan[i])
		}
		closing = mergeCommanderRequirements(closing, earlierCommanders)
		closing.AssignedTo = tools.CommanderRoleName
	} else {
		analyses = append(analyses, plan...)
		closing = commanderClosingSubtask(planDefaultMode(plan, flowType), len(plan) == 0, lang)
	}

	if flowMode != "" {
		closing.Mode = flowMode
	} else if closing.Mode != tools.PlanModeDiagnosis && closing.Mode != tools.PlanModeOptimization {
		closing.Mode = planDefaultMode(plan, flowType)
	}

	maxPlanned := TasksNumberLimit - len(completed)
	if maxPlanned < 1 {
		maxPlanned = 1
	}
	maxAnalyses := maxPlanned - 1
	if len(analyses) > maxAnalyses {
		analyses = analyses[:maxAnalyses]
	}

	result := make([]tools.SubtaskInfo, 0, len(analyses)+1)
	result = append(result, analyses...)
	result = append(result, closing)
	ensurePlanExpectedSignals(result, lang)

	return result
}

// ensurePlanExpectedSignals gives every persisted plan entry a trailing
// expected-signal hint without overwriting a model-provided signal. It strips
// any echoed trailing hint blocks first so a refiner round cannot stack a
// second copy when PlanDescription renders the row again.
func ensurePlanExpectedSignals(plan []tools.SubtaskInfo, lang string) {
	for i := range plan {
		rawDescription := plan[i].Description
		plan[i].Description = strings.TrimSpace(stripTrailingPlanHints(rawDescription))
		plan[i].ExpectedSignal = tools.ResolveExpectedSignal(
			plan[i].ExpectedSignal,
			rawDescription,
			plan[i].AssignedTo,
			plan[i].Mode,
			lang,
		)
	}
}

// normalizePlan reads the flow type and applies the deterministic plan
// contract. A database read failure leaves the plan's own modes untouched, but
// still guarantees the commander closer.
func (fp *flowProvider) normalizePlan(ctx context.Context, plan []tools.SubtaskInfo, completed []database.Subtask) []tools.SubtaskInfo {
	flowType := ""
	lang := ""
	if fp != nil {
		lang = fp.language
		if fp.db != nil {
			if flow, err := fp.db.GetFlow(ctx, fp.flowID); err == nil {
				flowType = flow.FlowType
			}
		}
	}

	return normalizeSubtaskPlanForLanguage(plan, flowType, completed, lang)
}
