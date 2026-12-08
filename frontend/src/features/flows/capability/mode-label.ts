import { CapabilityMode } from '@/graphql/types';
import i18n from '@/lib/i18n';

const labelKeys: Record<CapabilityMode, string> = {
    [CapabilityMode.Enforce]: 'flows.ops.modeLabel.enforce',
    [CapabilityMode.Off]: 'flows.ops.modeLabel.off',
    [CapabilityMode.Shadow]: 'flows.ops.modeLabel.shadow',
};

export const capabilityModeLabel = (mode: CapabilityMode): string => i18n.t(labelKeys[mode]);
