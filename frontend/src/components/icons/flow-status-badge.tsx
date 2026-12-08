import { useTranslation } from 'react-i18next';

import { FlowStatusIcon } from '@/components/icons/flow-status-icon';
import { Badge } from '@/components/ui/badge';
import { StatusType } from '@/graphql/types';

const STATUS_LABEL_KEYS: Record<StatusType, string> = {
    [StatusType.Created]: 'lib.flowStatus.created',
    [StatusType.Failed]: 'lib.flowStatus.failed',
    [StatusType.Finished]: 'lib.flowStatus.finished',
    [StatusType.Running]: 'lib.flowStatus.running',
    [StatusType.Waiting]: 'lib.flowStatus.waiting',
};

export function FlowStatusBadge({ className, status }: { className?: string; status: StatusType }) {
    const { t } = useTranslation();

    return (
        <Badge
            className={className}
            variant="outline"
        >
            <FlowStatusIcon
                className="size-3"
                status={status}
            />
            {t(STATUS_LABEL_KEYS[status])}
        </Badge>
    );
}
