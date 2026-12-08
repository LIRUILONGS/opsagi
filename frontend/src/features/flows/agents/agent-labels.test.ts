import { describe, expect, it } from 'vitest';

import { AgentType } from '@/graphql/types';
import i18n from '@/lib/i18n';

import { formatAgentType } from './agent-labels';

const ROLE_COPY: Record<AgentType, string> = {
    [AgentType.Assistant]: i18n.t('flows.messages.agentLabels.assistant'),
    [AgentType.ChangeAnalyst]: i18n.t('flows.messages.agentLabels.changeAnalyst'),
    [AgentType.Commander]: i18n.t('flows.messages.agentLabels.commander'),
    [AgentType.Generator]: i18n.t('flows.messages.agentLabels.generator'),
    [AgentType.LogAnalyst]: i18n.t('flows.messages.agentLabels.logAnalyst'),
    [AgentType.MetricsAnalyst]: i18n.t('flows.messages.agentLabels.metricsAnalyst'),
    [AgentType.Refiner]: i18n.t('flows.messages.agentLabels.refiner'),
    [AgentType.Reflector]: i18n.t('flows.messages.agentLabels.reflector'),
    [AgentType.Reporter]: i18n.t('flows.messages.agentLabels.reporter'),
    [AgentType.Summarizer]: i18n.t('flows.messages.agentLabels.summarizer'),
    [AgentType.ToolCallFixer]: i18n.t('flows.messages.agentLabels.toolCallFixer'),
    [AgentType.Triage]: i18n.t('flows.messages.agentLabels.triage'),
};

describe('formatAgentType', () => {
    it('names every shipped role in Chinese', () => {
        for (const [type, label] of Object.entries(ROLE_COPY)) {
            expect(formatAgentType(type)).toBe(label);
        }
    });

    it('falls back to the enum spelling for a role the build does not know', () => {
        expect(formatAgentType('future_agent')).toBe('Future Agent');
        expect(formatAgentType('')).toBe('');
        expect(formatAgentType(null)).toBe('');
        expect(formatAgentType(undefined)).toBe('');
    });
});
