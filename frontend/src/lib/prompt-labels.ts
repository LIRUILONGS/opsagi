import i18n from '@/lib/i18n';
import { formatPromptId } from '@/lib/route-titles/format-prompt-id';

const PROMPT_LABEL_KEYS: Record<string, string> = {
    assistant: 'misc.promptLabel.assistant',
    changeAnalyst: 'misc.promptLabel.changeAnalyst',
    chooseDockerImage: 'misc.promptLabel.chooseDockerImage',
    chooseUserLanguage: 'misc.promptLabel.chooseUserLanguage',
    collectToolCallId: 'misc.promptLabel.collectToolCallId',
    commander: 'misc.promptLabel.commander',
    detectToolCallIdPattern: 'misc.promptLabel.detectToolCallIdPattern',
    generator: 'misc.promptLabel.generator',
    getExecutionLogs: 'misc.promptLabel.getExecutionLogs',
    getFlowDescription: 'misc.promptLabel.getFlowDescription',
    getFullExecutionContext: 'misc.promptLabel.getFullExecutionContext',
    getShortExecutionContext: 'misc.promptLabel.getShortExecutionContext',
    getTaskDescription: 'misc.promptLabel.getTaskDescription',
    logAnalyst: 'misc.promptLabel.logAnalyst',
    metricsAnalyst: 'misc.promptLabel.metricsAnalyst',
    refiner: 'misc.promptLabel.refiner',
    reflector: 'misc.promptLabel.reflector',
    reporter: 'misc.promptLabel.reporter',
    summarizer: 'misc.promptLabel.summarizer',
    toolCallFixer: 'misc.promptLabel.toolCallFixer',
    triage: 'misc.promptLabel.triage',
};

export const formatPromptLabel = (key: string): string => {
    const labelKey = PROMPT_LABEL_KEYS[key];

    return labelKey ? i18n.t(labelKey) : formatPromptId(key);
};
