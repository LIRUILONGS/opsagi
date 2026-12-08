import type { ColumnDef } from '@tanstack/react-table';

import { Ellipsis, LibraryBig, Pencil, PencilLine, Plus, Trash } from 'lucide-react';
import { useCallback, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useLocation, useNavigate, useSearchParams } from 'react-router-dom';
import { toast } from 'sonner';

import type { BadgeVariant } from '@/components/ui/badge';

import {
    AppHeader,
    AppHeaderAction,
    AppHeaderActions,
    AppHeaderContent,
    AppHeaderTitle,
} from '@/components/layouts/app/app-header';
import ConfirmationDialog from '@/components/shared/confirmation-dialog';
import { ErrorState } from '@/components/shared/error-state';
import { InlineEditInput } from '@/components/shared/inline-edit';
import { LoadingState } from '@/components/shared/loading-state';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { ContextMenuItem, ContextMenuSeparator } from '@/components/ui/context-menu';
import { DataTable, DataTableColumnHeader } from '@/components/ui/data-table';
import {
    DropdownMenu,
    DropdownMenuContent,
    DropdownMenuItem,
    DropdownMenuSeparator,
    DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { Empty, EmptyContent, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from '@/components/ui/empty';
import { InputSearch } from '@/components/ui/input-search';
import { Spinner } from '@/components/ui/spinner';
import { KnowledgeDocType } from '@/graphql/types';
import { useTableState } from '@/hooks/use-table-state';
import { routes } from '@/lib/routes';
import { mergeHrefWithSearchParams, URL_PARAMS } from '@/lib/url-params';
import { type Knowledge, useKnowledges } from '@/providers/knowledges-provider';

const docTypeBadgeVariant: Record<KnowledgeDocType, BadgeVariant> = {
    [KnowledgeDocType.Answer]: 'blue',
    [KnowledgeDocType.Code]: 'purple',
    [KnowledgeDocType.Guide]: 'green',
};

const docTypeSubtype = (k: Knowledge): null | string => {
    if (k.docType === KnowledgeDocType.Guide) {
        return k.guideType ?? null;
    }

    if (k.docType === KnowledgeDocType.Answer) {
        return k.answerType ?? null;
    }

    if (k.docType === KnowledgeDocType.Code) {
        return k.codeLang ?? null;
    }

    return null;
};

function Knowledges() {
    const navigate = useNavigate();
    const { t } = useTranslation();
    const location = useLocation();
    const { deleteKnowledge, error, isLoading, knowledges, refetch, renameKnowledge } = useKnowledges();
    const [isDeleteDialogOpen, setIsDeleteDialogOpen] = useState(false);
    const [deletingKnowledge, setDeletingKnowledge] = useState<Knowledge | null>(null);
    const [deletingIds, setDeletingIds] = useState<Set<string>>(new Set());
    const [editingKnowledgeId, setEditingKnowledgeId] = useState<null | string>(null);
    const [isRenameLoading, setIsRenameLoading] = useState(false);
    const editingInputRef = useRef<HTMLInputElement>(null);

    const [searchParams, setSearchParams] = useSearchParams();
    const { filter, setFilter } = useTableState();

    // Source-of-truth for the semantic-search input is the URL. The
    // `KnowledgesProvider` reads the same `?qs=` and debounces it before
    // hitting `searchKnowledge`, so we keep the input's `value` un-debounced
    // here — the user gets instant feedback in the box, the network only
    // fires after 400 ms of inactivity.
    const semanticQuery = searchParams.get(URL_PARAMS.SEARCH) ?? '';
    const handleSemanticQueryChange = useCallback(
        (value: string) => {
            setSearchParams(
                (prev) => {
                    const next = new URLSearchParams(prev);

                    if (value.trim().length === 0) {
                        // Drop the param entirely so the URL stays canonical
                        // (`/knowledges`, not `/knowledges?qs=`) — list-mode
                        // and the cache key both prefer the absent form.
                        next.delete(URL_PARAMS.SEARCH);
                    } else {
                        next.set(URL_PARAMS.SEARCH, value);
                    }

                    return next;
                },
                // Replace so typing keystrokes don't pile up in the history
                // stack — each char would otherwise be its own back-button
                // stop. Same convention as `useTableState` uses for `?q=`.
                { replace: true },
            );
        },
        [setSearchParams],
    );

    const handleOpen = useCallback(
        (id: string) => {
            navigate(mergeHrefWithSearchParams(routes.knowledge(id), new URLSearchParams(location.search)));
        },
        [navigate, location.search],
    );

    const handleDeleteDialogOpen = useCallback((knowledge: Knowledge) => {
        setDeletingKnowledge(knowledge);
        setIsDeleteDialogOpen(true);
    }, []);

    const handleKnowledgeRenameStart = useCallback((knowledge: Knowledge) => {
        setEditingKnowledgeId(knowledge.id);
    }, []);

    const handleKnowledgeRenameCancel = useCallback(() => {
        setEditingKnowledgeId(null);
    }, []);

    const handleKnowledgeRenameSave = useCallback(async () => {
        const newQuestion = editingInputRef.current?.value.trim();

        if (!editingKnowledgeId || !newQuestion) {
            return;
        }

        const knowledge = knowledges.find((k) => k.id === editingKnowledgeId);

        if (!knowledge) {
            return;
        }

        if (newQuestion === knowledge.question) {
            setEditingKnowledgeId(null);

            return;
        }

        setIsRenameLoading(true);

        try {
            await renameKnowledge(editingKnowledgeId, newQuestion);
            toast.success(t('knowledges.action.renamed'));
            setEditingKnowledgeId(null);
        } catch {
            // Error already handled in provider with toast
        } finally {
            setIsRenameLoading(false);
        }
    }, [editingKnowledgeId, knowledges, renameKnowledge, t]);

    const handleDelete = async () => {
        if (!deletingKnowledge) {
            return;
        }

        setDeletingIds((prev) => new Set(prev).add(deletingKnowledge.id));

        try {
            await deleteKnowledge(deletingKnowledge.id);
            setDeletingKnowledge(null);
        } catch {
            // Error already handled in provider with toast
        } finally {
            setDeletingIds((prev) => {
                const next = new Set(prev);
                next.delete(deletingKnowledge.id);

                return next;
            });
        }
    };

    const columns: ColumnDef<Knowledge>[] = [
        {
            accessorKey: 'docType',
            cell: ({ row }) => {
                const docType = row.getValue('docType') as KnowledgeDocType;
                const subtype = docTypeSubtype(row.original);

                return (
                    <div className="flex min-w-0 items-center gap-1.5 overflow-hidden">
                        <Badge
                            className="shrink-0 whitespace-nowrap"
                            variant={docTypeBadgeVariant[docType]}
                        >
                            {docType}
                        </Badge>
                        {subtype ? (
                            <span
                                className="text-muted-foreground truncate text-xs"
                                title={subtype}
                            >
                                {subtype}
                            </span>
                        ) : null}
                    </div>
                );
            },
            header: ({ column }) => (
                <DataTableColumnHeader
                    column={column}
                    title={t('knowledges.column.docType')}
                />
            ),
            maxSize: 180,
            meta: { columnMenuLabel: t('knowledges.column.docType'), searchable: true },
            minSize: 110,
            size: 130,
        },
        {
            accessorKey: 'question',
            cell: ({ row }) => {
                const knowledge = row.original;
                const isEditing = editingKnowledgeId === knowledge.id;
                const question = row.getValue('question') as string;

                if (isEditing) {
                    return (
                        <div onClick={(e) => e.stopPropagation()}>
                            <InlineEditInput
                                autoFocus
                                busy={isRenameLoading}
                                defaultValue={question}
                                inputRef={editingInputRef}
                                onCancel={handleKnowledgeRenameCancel}
                                onSave={handleKnowledgeRenameSave}
                                placeholder={t('knowledges.field.knowledgeQuestion')}
                            />
                        </div>
                    );
                }

                return (
                    <div
                        className="truncate font-medium"
                        title={question}
                    >
                        {question}
                    </div>
                );
            },
            header: ({ column }) => (
                <DataTableColumnHeader
                    column={column}
                    title={t('knowledges.field.question')}
                />
            ),
            meta: { columnMenuLabel: t('knowledges.field.question'), searchable: true },
            minSize: 180,
            size: 280,
        },
        {
            cell: ({ row }) => {
                const k = row.original;

                return (
                    <div className="flex items-center justify-end gap-1 overflow-hidden">
                        {k.flowId ? (
                            <Badge
                                className="shrink-0 whitespace-nowrap"
                                variant="outline"
                            >
                                flow #{k.flowId}
                            </Badge>
                        ) : null}
                        <Badge
                            className="shrink-0 whitespace-nowrap"
                            variant={k.manual ? 'secondary' : 'outline'}
                        >
                            {k.manual ? 'manual' : 'agent'}
                        </Badge>
                    </div>
                );
            },
            enableSorting: false,
            header: () => (
                <span className="text-muted-foreground inline-flex w-full items-center justify-end text-sm font-medium">
                    {t('knowledges.column.flags')}
                </span>
            ),
            id: 'flags',
            maxSize: 200,
            meta: { columnMenuLabel: t('knowledges.column.flags') },
            minSize: 110,
            size: 150,
        },
        {
            cell: ({ row }) => {
                const k = row.original;

                return (
                    <div className="flex items-center justify-end gap-1 opacity-0 transition-opacity group-hover:opacity-100">
                        <DropdownMenu>
                            <DropdownMenuTrigger asChild>
                                <Button
                                    aria-label={t('knowledges.action.openMenu')}
                                    className="size-8 p-0"
                                    onClick={(event) => event.stopPropagation()}
                                    variant="ghost"
                                >
                                    <Ellipsis />
                                </Button>
                            </DropdownMenuTrigger>
                            <DropdownMenuContent
                                align="end"
                                className="min-w-24"
                                onClick={(event) => event.stopPropagation()}
                            >
                                <DropdownMenuItem onClick={() => handleOpen(k.id)}>
                                    <Pencil />
                                    {t('knowledges.action.edit')}
                                </DropdownMenuItem>
                                <DropdownMenuItem onClick={() => handleKnowledgeRenameStart(k)}>
                                    <PencilLine />
                                    {t('knowledges.action.rename')}
                                </DropdownMenuItem>
                                <DropdownMenuSeparator />
                                <DropdownMenuItem
                                    disabled={deletingIds.has(k.id)}
                                    onClick={() => handleDeleteDialogOpen(k)}
                                >
                                    {deletingIds.has(k.id) ? (
                                        <>
                                            <Spinner variant="circle" />
                                            Deleting...
                                        </>
                                    ) : (
                                        <>
                                            <Trash />
                                            {t('knowledges.action.delete')}
                                        </>
                                    )}
                                </DropdownMenuItem>
                            </DropdownMenuContent>
                        </DropdownMenu>
                    </div>
                );
            },
            enableHiding: false,
            header: () => null,
            id: 'actions',
            maxSize: 70,
            meta: { preventRowClick: true },
            minSize: 50,
            size: 60,
        },
    ];

    const renderRowContextMenu = (k: Knowledge) => (
        <>
            <ContextMenuItem onClick={() => handleOpen(k.id)}>
                <Pencil />
                {t('knowledges.action.edit')}
            </ContextMenuItem>
            <ContextMenuItem onClick={() => handleKnowledgeRenameStart(k)}>
                <PencilLine />
                {t('knowledges.action.rename')}
            </ContextMenuItem>
            <ContextMenuSeparator />
            <ContextMenuItem
                disabled={deletingIds.has(k.id)}
                onClick={() => handleDeleteDialogOpen(k)}
            >
                <Trash />
                {deletingIds.has(k.id) ? t('knowledges.action.deleting') : t('knowledges.action.delete')}
            </ContextMenuItem>
        </>
    );

    const pageHeader = (
        <AppHeader>
            <AppHeaderContent>
                <AppHeaderTitle icon={<LibraryBig className="size-4 shrink-0" />}>
                    {t('knowledges.title')}
                </AppHeaderTitle>
            </AppHeaderContent>
            <AppHeaderActions>
                <InputSearch
                    ariaLabel={t('knowledges.action.search')}
                    // Mod+K, not Mod+F — Mod+F collides with the browser's native find-in-page.
                    hotkey="k"
                    maxWidth={220}
                    onSearchChange={handleSemanticQueryChange}
                    placeholder={t('knowledges.action.semanticSearch')}
                    searchQuery={semanticQuery}
                />
                <AppHeaderAction
                    icon={<Plus />}
                    label={t('knowledges.action.new')}
                    onClick={() => navigate(routes.newKnowledge)}
                    variant="secondary"
                />
            </AppHeaderActions>
        </AppHeader>
    );

    if (isLoading && !knowledges.length) {
        return (
            <>
                {pageHeader}
                <div className="flex flex-1 flex-col gap-4 p-4">
                    <LoadingState
                        description={t('knowledges.loading.description')}
                        title={t('knowledges.loading.title')}
                    />
                </div>
            </>
        );
    }

    // Error surface only when there's no data — a failed background refetch must not blank a working list.
    if (error && !knowledges.length) {
        return (
            <>
                {pageHeader}
                <div className="flex flex-1 flex-col gap-4 p-4">
                    <ErrorState
                        message={error.message}
                        onRetry={refetch}
                        title={t('knowledges.error.listLoadFailed')}
                    />
                </div>
            </>
        );
    }

    if (!knowledges.length) {
        return (
            <>
                {pageHeader}
                <div className="flex flex-1 flex-col gap-4 p-4">
                    <Empty>
                        <EmptyHeader>
                            <EmptyMedia variant="icon">
                                <LibraryBig />
                            </EmptyMedia>
                            <EmptyTitle>{t('knowledges.empty.title')}</EmptyTitle>
                            <EmptyDescription>{t('knowledges.empty.description')}</EmptyDescription>
                        </EmptyHeader>
                        <EmptyContent>
                            <Button
                                onClick={() => navigate(routes.newKnowledge)}
                                variant="secondary"
                            >
                                <Plus />
                                {t('knowledges.action.new')}
                            </Button>
                        </EmptyContent>
                    </Empty>
                </div>
            </>
        );
    }

    return (
        <>
            {pageHeader}
            <div className="flex flex-col gap-4 p-4 pt-0">
                <DataTable
                    columns={columns}
                    data={knowledges}
                    empty={{ entityName: t('knowledges.entity') }}
                    filterPlaceholder={t('knowledges.filter.placeholder')}
                    filterValue={filter}
                    label={t('knowledges.entity')}
                    onFilterChange={setFilter}
                    onRowClick={(k) => {
                        if (editingKnowledgeId !== k.id) {
                            handleOpen(k.id);
                        }
                    }}
                    renderRowContextMenu={renderRowContextMenu}
                />

                <ConfirmationDialog
                    cancelText={t('knowledges.action.cancel')}
                    confirmText={t('knowledges.action.delete')}
                    handleConfirm={handleDelete}
                    handleOpenChange={setIsDeleteDialogOpen}
                    isOpen={isDeleteDialogOpen}
                    itemName={deletingKnowledge?.question}
                    itemType={t('knowledges.entity')}
                />
            </div>
        </>
    );
}

export default Knowledges;
