import { useMutation, useQuery } from '@apollo/client/react';
import { ChevronDown, ChevronRight, ShieldCheck } from 'lucide-react';
import { useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';

import type {
    CapabilityDecisionFragmentFragment,
    CapabilityLeaseFragmentFragment,
    CapabilityRequestFragmentFragment,
} from '@/graphql/types';

import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Empty, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from '@/components/ui/empty';
import { ScrollArea } from '@/components/ui/scroll-area';
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from '@/components/ui/sheet';
import { Spinner } from '@/components/ui/spinner';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import {
    CapabilityMode,
    CapabilityRequestStatus,
    CapabilityVerdict,
    DecideCapabilityRequestDocument,
    FlowCapabilityDecisionsDocument,
    FlowCapabilityLeasesDocument,
    FlowCapabilityRequestsDocument,
    StatusType,
} from '@/graphql/types';
import i18n from '@/lib/i18n';
import { cn } from '@/lib/utils';
import { useFlow } from '@/providers/flow-provider';

import { formatAgentType } from '../agents/agent-labels';

const modeHintKeys: Record<CapabilityMode, string> = {
    [CapabilityMode.Enforce]: 'flows.ops.modeHint.enforce',
    [CapabilityMode.Off]: 'flows.ops.modeHint.off',
    [CapabilityMode.Shadow]: 'flows.ops.modeHint.shadow',
};

const verdictKeys: Record<CapabilityVerdict, string> = {
    [CapabilityVerdict.Allow]: 'flows.ops.verdict.allow',
    [CapabilityVerdict.Deny]: 'flows.ops.verdict.deny',
    [CapabilityVerdict.WouldDeny]: 'flows.ops.verdict.wouldDeny',
};

const verdictStyles: Record<CapabilityVerdict, string> = {
    [CapabilityVerdict.Allow]: 'border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400',
    [CapabilityVerdict.Deny]: 'border-rose-500/30 bg-rose-500/10 text-rose-600 dark:text-rose-400',
    [CapabilityVerdict.WouldDeny]: 'border-amber-500/30 bg-amber-500/10 text-amber-600 dark:text-amber-400',
};

const filters: { key: string; value?: CapabilityVerdict }[] = [
    { key: 'flows.ops.filter.all' },
    { key: 'flows.ops.verdict.deny', value: CapabilityVerdict.Deny },
    { key: 'flows.ops.verdict.wouldDeny', value: CapabilityVerdict.WouldDeny },
    { key: 'flows.ops.verdict.allow', value: CapabilityVerdict.Allow },
];

interface FlowCapabilitySheetProps {
    mode: CapabilityMode;
    onOpenChange: (open: boolean) => void;
    open: boolean;
}

const formatTime = (value: string): string => {
    const parsed = new Date(value);

    return Number.isNaN(parsed.getTime()) ? value : parsed.toLocaleString();
};

const decisionTitle = (decision: CapabilityDecisionFragmentFragment): string =>
    decision.command ? `${decision.tool} · ${decision.command}` : decision.tool;

const requestTitle = (request: CapabilityRequestFragmentFragment): string =>
    request.command ? `${request.tool} · ${request.command}` : request.tool;

const scopeSummary = (lease: CapabilityLeaseFragmentFragment): string => {
    const parts = [
        i18n.t('flows.ops.scope.hosts', {
            hosts: lease.targets.join('、') || i18n.t('flows.ops.scope.none'),
        }),
        i18n.t('flows.ops.scope.tools', { count: lease.tools.length }),
    ];

    if (lease.actions.length > 0) {
        parts.push(i18n.t('flows.ops.scope.actions', { actions: lease.actions.join('、') }));
    }

    if (lease.shapes.length > 0) {
        parts.push(i18n.t('flows.ops.scope.shapes', { shapes: lease.shapes.join('、') }));
    }

    return parts.join(' · ');
};

const expiresIn = (value: string): string => {
    const parsed = new Date(value).getTime();

    if (Number.isNaN(parsed)) {
        return value;
    }

    const minutes = Math.round((parsed - Date.now()) / 60_000);

    if (minutes <= 0) {
        return i18n.t('flows.ops.expires.expired');
    }

    if (minutes < 60) {
        return i18n.t('flows.ops.expires.minutes', { count: minutes });
    }

    return i18n.t('flows.ops.expires.hours', { count: Math.round(minutes / 60) });
};

function FlowCapabilitySheet({ mode, onOpenChange, open }: FlowCapabilitySheetProps) {
    const { t } = useTranslation();
    const { flowId, flowStatus } = useFlow();
    const [verdict, setVerdict] = useState<CapabilityVerdict | undefined>();
    const [deciding, setDeciding] = useState<string | undefined>();
    const [decideError, setDecideError] = useState<string | undefined>();

    const isLive = !!flowStatus && [StatusType.Created, StatusType.Running, StatusType.Waiting].includes(flowStatus);

    const pollInterval = isLive ? 5_000 : 0;

    const { data, loading } = useQuery(FlowCapabilityDecisionsDocument, {
        pollInterval,
        skip: !open || !flowId,
        variables: { flowId: flowId ?? '', verdict },
    });

    const { data: requestData } = useQuery(FlowCapabilityRequestsDocument, {
        pollInterval,
        skip: !open || !flowId,
        variables: { flowId: flowId ?? '', status: CapabilityRequestStatus.Pending },
    });

    const { data: leaseData } = useQuery(FlowCapabilityLeasesDocument, {
        pollInterval,
        skip: !open || !flowId,
        variables: { flowId: flowId ?? '', limit: 20 },
    });

    const [decide] = useMutation(DecideCapabilityRequestDocument);

    const decisions = useMemo(
        () => (data?.capabilityDecisions ?? []) as CapabilityDecisionFragmentFragment[],
        [data?.capabilityDecisions],
    );

    const pending = useMemo(
        () => (requestData?.capabilityRequests ?? []) as CapabilityRequestFragmentFragment[],
        [requestData?.capabilityRequests],
    );

    const leases = useMemo(
        () => (leaseData?.capabilityLeases ?? []) as CapabilityLeaseFragmentFragment[],
        [leaseData?.capabilityLeases],
    );

    const decideRequest = async (request: CapabilityRequestFragmentFragment, approve: boolean): Promise<void> => {
        setDeciding(request.id);
        setDecideError(undefined);

        try {
            await decide({
                refetchQueries: [FlowCapabilityDecisionsDocument, FlowCapabilityRequestsDocument],
                variables: { approve, requestId: request.id },
            });
        } catch (error) {
            setDecideError(error instanceof Error ? error.message : String(error));
        } finally {
            setDeciding(undefined);
        }
    };

    return (
        <Sheet
            onOpenChange={onOpenChange}
            open={open}
        >
            <SheetContent
                className="flex w-full flex-col gap-3 sm:max-w-xl"
                side="right"
            >
                <SheetHeader>
                    <SheetTitle className="flex items-center gap-2">
                        <ShieldCheck className="size-4" />
                        {t('flows.ops.title')}
                    </SheetTitle>
                    <SheetDescription>{t(modeHintKeys[mode])}</SheetDescription>
                </SheetHeader>

                {pending.length > 0 && (
                    <section className="flex flex-col gap-2 rounded-md border border-amber-500/30 bg-amber-500/5 p-2.5">
                        <div className="flex items-center justify-between">
                            <span className="text-xs font-medium">
                                {t('flows.ops.pending.title', { count: pending.length })}
                            </span>
                        </div>
                        <ul className="flex flex-col gap-2">
                            {pending.map((request) => (
                                <li
                                    className="bg-background rounded-md border p-2 text-xs"
                                    key={request.id}
                                >
                                    <div className="flex items-center gap-2">
                                        <span className="min-w-0 flex-1 truncate font-mono">
                                            {requestTitle(request)}
                                        </span>
                                    </div>
                                    <div className="text-muted-foreground mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5">
                                        <span>{formatAgentType(request.role)}</span>
                                        {request.target && <span className="font-mono">{request.target}</span>}
                                        {request.subtaskId && (
                                            <span>{t('flows.ops.subtask', { id: request.subtaskId })}</span>
                                        )}
                                    </div>
                                    {request.reason && (
                                        <p className="mt-1 leading-relaxed break-words">{request.reason}</p>
                                    )}
                                    <div className="mt-2 flex items-center justify-end gap-2">
                                        <Button
                                            disabled={!!deciding}
                                            onClick={() => decideRequest(request, false)}
                                            size="sm"
                                            variant="ghost"
                                        >
                                            {t('flows.ops.action.reject')}
                                        </Button>
                                        <Button
                                            disabled={!!deciding}
                                            onClick={() => decideRequest(request, true)}
                                            size="sm"
                                        >
                                            {deciding === request.id
                                                ? t('flows.ops.action.submitting')
                                                : t('flows.ops.action.approve')}
                                        </Button>
                                    </div>
                                </li>
                            ))}
                        </ul>
                        {decideError && <p className="text-destructive text-xs">{decideError}</p>}
                    </section>
                )}

                <Tabs
                    className="flex min-h-0 flex-1 flex-col"
                    defaultValue="decisions"
                >
                    <TabsList className="self-start">
                        <TabsTrigger value="decisions">
                            {t('flows.ops.tab.decisions', { count: decisions.length })}
                        </TabsTrigger>
                        <TabsTrigger value="leases">{t('flows.ops.tab.leases', { count: leases.length })}</TabsTrigger>
                    </TabsList>

                    <TabsContent
                        className="mt-2 flex min-h-0 flex-1 flex-col gap-2"
                        value="decisions"
                    >
                        <div className="flex flex-wrap items-center gap-1.5">
                            {filters.map((filter) => (
                                <button
                                    className={cn(
                                        'rounded-full border px-2.5 py-1 text-xs transition-colors',
                                        verdict === filter.value
                                            ? 'border-primary bg-primary/10 text-primary'
                                            : 'text-muted-foreground hover:bg-muted',
                                    )}
                                    key={filter.key}
                                    onClick={() => setVerdict(filter.value)}
                                    type="button"
                                >
                                    {t(filter.key)}
                                </button>
                            ))}
                        </div>

                        {loading && !data ? (
                            <div className="flex flex-1 items-center justify-center">
                                <Spinner />
                            </div>
                        ) : decisions.length === 0 ? (
                            <Empty className="flex-1">
                                <EmptyHeader>
                                    <EmptyMedia variant="icon">
                                        <ShieldCheck />
                                    </EmptyMedia>
                                    <EmptyTitle>{t('flows.ops.empty.decisionsTitle')}</EmptyTitle>
                                    <EmptyDescription>
                                        {mode === CapabilityMode.Off
                                            ? t('flows.ops.empty.decisionsOff')
                                            : t('flows.ops.empty.decisionsPending')}
                                    </EmptyDescription>
                                </EmptyHeader>
                            </Empty>
                        ) : (
                            <ScrollArea className="min-h-0 flex-1 pr-3">
                                <ul className="flex flex-col gap-2">
                                    {decisions.map((decision) => (
                                        <li
                                            className="rounded-md border p-2.5 text-xs"
                                            key={decision.id}
                                        >
                                            <div className="flex items-center gap-2">
                                                <Badge
                                                    className={cn(
                                                        'shrink-0 border text-[10px]',
                                                        verdictStyles[decision.verdict],
                                                    )}
                                                    variant="outline"
                                                >
                                                    {t(verdictKeys[decision.verdict])}
                                                </Badge>
                                                <span className="min-w-0 flex-1 truncate font-mono">
                                                    {decisionTitle(decision)}
                                                </span>
                                                <span className="text-muted-foreground shrink-0">
                                                    {formatTime(decision.createdAt)}
                                                </span>
                                            </div>
                                            <div className="text-muted-foreground mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5">
                                                <span>{formatAgentType(decision.role)}</span>
                                                {decision.target && (
                                                    <span className="font-mono">{decision.target}</span>
                                                )}
                                                {decision.subtaskId && (
                                                    <span>{t('flows.ops.subtask', { id: decision.subtaskId })}</span>
                                                )}
                                            </div>
                                            {decision.reason && (
                                                <p className="mt-1 leading-relaxed break-words">{decision.reason}</p>
                                            )}
                                        </li>
                                    ))}
                                </ul>
                            </ScrollArea>
                        )}
                    </TabsContent>

                    <TabsContent
                        className="mt-2 flex min-h-0 flex-1 flex-col"
                        value="leases"
                    >
                        {leases.length === 0 ? (
                            <Empty className="flex-1">
                                <EmptyHeader>
                                    <EmptyMedia variant="icon">
                                        <ShieldCheck />
                                    </EmptyMedia>
                                    <EmptyTitle>{t('flows.ops.empty.leasesTitle')}</EmptyTitle>
                                    <EmptyDescription>{t('flows.ops.empty.leasesDescription')}</EmptyDescription>
                                </EmptyHeader>
                            </Empty>
                        ) : (
                            <ScrollArea className="min-h-0 flex-1 pr-3">
                                <ul className="flex flex-col gap-2">
                                    {leases.map((lease) => (
                                        <LeaseRow
                                            key={lease.id}
                                            lease={lease}
                                        />
                                    ))}
                                </ul>
                            </ScrollArea>
                        )}
                    </TabsContent>
                </Tabs>
            </SheetContent>
        </Sheet>
    );
}

function LeaseRow({ lease }: { lease: CapabilityLeaseFragmentFragment }) {
    const { t } = useTranslation();
    const [expanded, setExpanded] = useState(false);

    const limits = useMemo(() => new Map(lease.budgets.map((budget) => [budget.tool, budget.limit])), [lease.budgets]);

    const remaining = expiresIn(lease.expiresAt);
    const used = lease.used.filter((use) => use.used > 0);
    const lines = used.length > 0 ? used : lease.budgets.map((budget) => ({ tool: budget.tool, used: 0 }));

    return (
        <li className="rounded-md border p-2.5 text-xs">
            <button
                className="flex w-full items-center gap-2 text-left"
                onClick={() => setExpanded((value) => !value)}
                type="button"
            >
                {expanded ? (
                    <ChevronDown className="size-3.5 shrink-0" />
                ) : (
                    <ChevronRight className="size-3.5 shrink-0" />
                )}
                <span className="min-w-0 flex-1 truncate">
                    <span className="font-mono">{t('flows.ops.subtask', { id: lease.subtaskId })}</span>
                    <span className="text-muted-foreground"> · {formatAgentType(lease.role)}</span>
                </span>
                <span className="text-muted-foreground shrink-0">{formatTime(lease.createdAt)}</span>
            </button>
            <div className="text-muted-foreground mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5">
                <Badge
                    className="shrink-0 border text-[10px]"
                    variant="outline"
                >
                    {lease.planMode}
                </Badge>
                <span>{remaining}</span>
            </div>
            {expanded && (
                <div className="mt-2 flex flex-col gap-1.5">
                    <p className="leading-relaxed break-words">{scopeSummary(lease)}</p>
                    <p className="font-mono leading-relaxed break-words">
                        {lease.commands.join('、') || t('flows.ops.commands.none')}
                    </p>
                    {lines.length > 0 && (
                        <div className="flex flex-col gap-0.5">
                            {lines.map((line) => {
                                const limit = limits.get(line.tool);

                                return (
                                    <div
                                        className="flex items-center gap-2"
                                        key={line.tool}
                                    >
                                        <span className="font-mono">{line.tool}</span>
                                        <span
                                            className={cn(
                                                limit !== undefined &&
                                                    line.used >= limit &&
                                                    'text-rose-600 dark:text-rose-400',
                                            )}
                                        >
                                            {line.used}
                                            {limit !== undefined ? ` / ${limit}` : ''}
                                        </span>
                                    </div>
                                );
                            })}
                        </div>
                    )}
                </div>
            )}
        </li>
    );
}

export default FlowCapabilitySheet;
