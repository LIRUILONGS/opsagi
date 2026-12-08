import { AgentType } from '@/graphql/types';
import i18n from '@/lib/i18n';
import { formatName } from '@/lib/utils/format';

// Values are keys in flows.messages.agentLabels, resolved on every call so the label follows the active locale.
export const AGENT_LABELS: Record<AgentType, string> = {
    [AgentType.Assistant]: 'flows.messages.agentLabels.assistant',
    [AgentType.ChangeAnalyst]: 'flows.messages.agentLabels.changeAnalyst',
    [AgentType.Commander]: 'flows.messages.agentLabels.commander',
    [AgentType.Generator]: 'flows.messages.agentLabels.generator',
    [AgentType.LogAnalyst]: 'flows.messages.agentLabels.logAnalyst',
    [AgentType.MetricsAnalyst]: 'flows.messages.agentLabels.metricsAnalyst',
    [AgentType.Refiner]: 'flows.messages.agentLabels.refiner',
    [AgentType.Reflector]: 'flows.messages.agentLabels.reflector',
    [AgentType.Reporter]: 'flows.messages.agentLabels.reporter',
    [AgentType.Summarizer]: 'flows.messages.agentLabels.summarizer',
    [AgentType.ToolCallFixer]: 'flows.messages.agentLabels.toolCallFixer',
    [AgentType.Triage]: 'flows.messages.agentLabels.triage',
};

export const formatAgentType = (type?: null | string): string => {
    if (!type) {
        return '';
    }

    const key = AGENT_LABELS[type as AgentType];

    return key ? i18n.t(key) : formatName(type);
};
