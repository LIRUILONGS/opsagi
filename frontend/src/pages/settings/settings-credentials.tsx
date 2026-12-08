import type { ColumnDef } from '@tanstack/react-table';

import { useMutation, useQuery, useSubscription } from '@apollo/client/react';
import { Ellipsis, KeyRound, Pencil, Plus, RotateCcw, ShieldCheck, Trash } from 'lucide-react';
import { useCallback, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';

import type { CredentialFragmentFragment } from '@/graphql/types';

import {
    AppHeader,
    AppHeaderAction,
    AppHeaderActions,
    AppHeaderContent,
    AppHeaderTitle,
} from '@/components/layouts/app/app-header';
import ConfirmationDialog from '@/components/shared/confirmation-dialog';
import { ErrorState } from '@/components/shared/error-state';
import { LoadingState } from '@/components/shared/loading-state';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { DataTable, DataTableColumnHeader } from '@/components/ui/data-table';
import {
    Dialog,
    DialogContent,
    DialogDescription,
    DialogFooter,
    DialogHeader,
    DialogTitle,
} from '@/components/ui/dialog';
import {
    DropdownMenu,
    DropdownMenuContent,
    DropdownMenuItem,
    DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { Empty, EmptyContent, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from '@/components/ui/empty';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Spinner } from '@/components/ui/spinner';
import { Textarea } from '@/components/ui/textarea';
import {
    CreateCredentialDocument,
    CredentialAddedDocument,
    CredentialDeletedDocument,
    CredentialKind,
    CredentialsDocument,
    CredentialUpdatedDocument,
    DeleteCredentialDocument,
    RotateCredentialDocument,
} from '@/graphql/types';
import { useTableState } from '@/hooks/use-table-state';
import { formatTableDate } from '@/lib/utils/format';

type Credential = CredentialFragmentFragment;

const KIND_LABEL_KEY: Record<CredentialKind, string> = {
    [CredentialKind.DbPassword]: 'settings.credentials.kind.dbPassword',
    [CredentialKind.K8sToken]: 'settings.credentials.kind.k8sToken',
    [CredentialKind.SshKey]: 'settings.credentials.kind.sshKey',
    [CredentialKind.SshPassword]: 'settings.credentials.kind.sshPassword',
};

// The SSH forms are the two the remote tools dial with; the other two are stored
// so a deployment keeps one inventory, and the label says so rather than
// pretending `ops_exec` can use them.
const KIND_NOTE_KEY: Partial<Record<CredentialKind, string>> = {
    [CredentialKind.DbPassword]: 'settings.credentials.kind.storedOnly',
    [CredentialKind.K8sToken]: 'settings.credentials.kind.storedOnly',
};

interface CreateFormState {
    host: string;
    hostKeyFingerprint: string;
    kind: CredentialKind;
    name: string;
    port: string;
    secret: string;
    username: string;
}

const EMPTY_CREATE_FORM: CreateFormState = {
    host: '',
    hostKeyFingerprint: '',
    kind: CredentialKind.SshPassword,
    name: '',
    port: '',
    secret: '',
    username: '',
};

const PASSWORD_SUBMITTED = '••••••••';

const optional = (value: string): null | string => {
    const trimmed = value.trim();

    return trimmed === '' ? null : trimmed;
};

function SettingsCredentials() {
    const { t } = useTranslation();
    const { data, error, loading: isLoading, refetch } = useQuery(CredentialsDocument);
    const [createCredential, { loading: isCreating }] = useMutation(CreateCredentialDocument);
    const [rotateCredential, { loading: isRotating }] = useMutation(RotateCredentialDocument);
    const [deleteCredential] = useMutation(DeleteCredentialDocument);

    const [createOpen, setCreateOpen] = useState(false);
    const [createForm, setCreateForm] = useState<CreateFormState>(EMPTY_CREATE_FORM);
    const [rotatingCredential, setRotatingCredential] = useState<Credential | null>(null);
    const [newSecret, setNewSecret] = useState('');
    const [deletingCredential, setDeletingCredential] = useState<Credential | null>(null);

    const { filter, pageIndex, setFilter, setPage } = useTableState();

    useSubscription(CredentialAddedDocument, {
        onData: ({ client }) => client.refetchQueries({ include: ['credentials'] }),
    });
    useSubscription(CredentialUpdatedDocument, {
        onData: ({ client }) => client.refetchQueries({ include: ['credentials'] }),
    });
    useSubscription(CredentialDeletedDocument, {
        onData: ({ client }) => client.refetchQueries({ include: ['credentials'] }),
    });

    const openCreate = useCallback(() => {
        setCreateForm(EMPTY_CREATE_FORM);
        setCreateOpen(true);
    }, []);

    const submitCreate = useCallback(async () => {
        const name = createForm.name.trim();
        const secret = createForm.secret.trim();

        if (name === '' || secret === '') {
            toast.error(t('settings.credentials.nameAndSecretRequired'));

            return;
        }

        const port = createForm.port.trim() === '' ? null : Number(createForm.port.trim());

        if (port !== null && (!Number.isInteger(port) || port < 0 || port > 65535)) {
            toast.error(t('settings.credentials.portInvalid'));

            return;
        }

        try {
            await createCredential({
                refetchQueries: ['credentials'],
                variables: {
                    input: {
                        host: optional(createForm.host),
                        hostKeyFingerprint: optional(createForm.hostKeyFingerprint),
                        kind: createForm.kind,
                        name,
                        port,
                        secret,
                        username: optional(createForm.username),
                    },
                },
            });

            toast.success(t('settings.credentials.saved'));
            setCreateOpen(false);
            setCreateForm(EMPTY_CREATE_FORM);
        } catch (error) {
            toast.error(t('settings.credentials.saveFailed'), {
                description: error instanceof Error ? error.message : undefined,
            });
        }
    }, [createCredential, createForm, t]);

    const submitRotate = useCallback(async () => {
        if (!rotatingCredential) {
            return;
        }

        const secret = newSecret.trim();

        if (secret === '') {
            toast.error(t('settings.credentials.newSecretRequired'));

            return;
        }

        try {
            await rotateCredential({
                refetchQueries: ['credentials'],
                variables: {
                    credentialId: rotatingCredential.id,
                    input: { secret },
                },
            });

            toast.success(t('settings.credentials.rotated'));
            setRotatingCredential(null);
            setNewSecret('');
        } catch (error) {
            toast.error(t('settings.credentials.rotateFailed'), {
                description: error instanceof Error ? error.message : undefined,
            });
        }
    }, [newSecret, rotatingCredential, rotateCredential, t]);

    const submitDelete = useCallback(async () => {
        if (!deletingCredential) {
            return;
        }

        try {
            await deleteCredential({
                refetchQueries: ['credentials'],
                variables: { credentialId: deletingCredential.id },
            });

            toast.success(t('settings.credentials.deleted'));
            setDeletingCredential(null);
        } catch (error) {
            toast.error(t('settings.credentials.deleteFailed'), {
                description: error instanceof Error ? error.message : undefined,
            });
        }
    }, [deleteCredential, deletingCredential, t]);

    const columns: ColumnDef<Credential>[] = useMemo(
        () => [
            {
                accessorKey: 'name',
                cell: ({ row }) => <div className="truncate font-medium">{row.original.name}</div>,
                enableHiding: false,
                header: ({ column }) => (
                    <DataTableColumnHeader
                        column={column}
                        title={t('settings.credentials.name')}
                    />
                ),
                meta: { searchable: true },
                size: 220,
            },
            {
                accessorKey: 'kind',
                cell: ({ row }) => {
                    const noteKey = KIND_NOTE_KEY[row.original.kind];

                    return (
                        <div className="flex items-center gap-2">
                            <Badge variant="secondary">
                                {t(KIND_LABEL_KEY[row.original.kind] ?? row.original.kind)}
                            </Badge>
                            {noteKey ? <span className="text-muted-foreground text-xs">{t(noteKey)}</span> : null}
                        </div>
                    );
                },
                header: ({ column }) => (
                    <DataTableColumnHeader
                        column={column}
                        title={t('settings.credentials.type')}
                    />
                ),
                meta: { searchable: true },
                size: 200,
            },
            {
                accessorKey: 'host',
                cell: ({ row }) => {
                    const { host, port } = row.original;

                    if (!host) {
                        return <span className="text-muted-foreground text-sm">—</span>;
                    }

                    return (
                        <code className="text-sm">
                            {host}
                            {port ? `:${port}` : ''}
                        </code>
                    );
                },
                header: ({ column }) => (
                    <DataTableColumnHeader
                        column={column}
                        title={t('settings.credentials.host')}
                    />
                ),
                meta: { searchable: true },
                size: 180,
            },
            {
                accessorKey: 'username',
                cell: ({ row }) =>
                    row.original.username ? (
                        <span className="text-sm">{row.original.username}</span>
                    ) : (
                        <span className="text-muted-foreground text-sm">—</span>
                    ),
                header: ({ column }) => (
                    <DataTableColumnHeader
                        column={column}
                        title={t('settings.credentials.username')}
                    />
                ),
                meta: { searchable: true },
                size: 140,
            },
            {
                accessorKey: 'rotatedAt',
                cell: ({ row }) => (
                    <div className="text-sm whitespace-nowrap">{formatTableDate(new Date(row.original.rotatedAt))}</div>
                ),
                header: ({ column }) => (
                    <DataTableColumnHeader
                        column={column}
                        title={t('settings.credentials.rotatedAt')}
                    />
                ),
                size: 150,
                sortingFn: (rowA, rowB) =>
                    new Date(rowA.original.rotatedAt).getTime() - new Date(rowB.original.rotatedAt).getTime(),
            },
            {
                accessorKey: 'lastUsedAt',
                cell: ({ row }) =>
                    row.original.lastUsedAt ? (
                        <div className="text-sm whitespace-nowrap">
                            {formatTableDate(new Date(row.original.lastUsedAt))}
                        </div>
                    ) : (
                        <span className="text-muted-foreground text-sm">{t('settings.credentials.neverUsed')}</span>
                    ),
                header: ({ column }) => (
                    <DataTableColumnHeader
                        column={column}
                        title={t('settings.credentials.lastUsedAt')}
                    />
                ),
                size: 150,
                sortingFn: (rowA, rowB) => {
                    const left = rowA.original.lastUsedAt ? new Date(rowA.original.lastUsedAt).getTime() : 0;
                    const right = rowB.original.lastUsedAt ? new Date(rowB.original.lastUsedAt).getTime() : 0;

                    return left - right;
                },
            },
            {
                cell: ({ row }) => (
                    <div className="flex justify-end opacity-0 transition-opacity group-hover:opacity-100">
                        <DropdownMenu>
                            <DropdownMenuTrigger asChild>
                                <Button
                                    aria-label={t('settings.credentials.openMenu')}
                                    size="icon-sm"
                                    variant="ghost"
                                >
                                    <Ellipsis />
                                </Button>
                            </DropdownMenuTrigger>
                            <DropdownMenuContent
                                align="end"
                                className="min-w-28"
                            >
                                <DropdownMenuItem onClick={() => setRotatingCredential(row.original)}>
                                    <RotateCcw />
                                    {t('settings.credentials.rotateSecret')}
                                </DropdownMenuItem>
                                <DropdownMenuItem onClick={() => setDeletingCredential(row.original)}>
                                    <Trash />
                                    {t('settings.credentials.delete')}
                                </DropdownMenuItem>
                            </DropdownMenuContent>
                        </DropdownMenu>
                    </div>
                ),
                enableHiding: false,
                header: () => null,
                id: 'actions',
                meta: { preventRowClick: true },
                size: 48,
            },
        ],
        [t],
    );

    const pageHeader = (
        <AppHeader>
            <AppHeaderContent>
                <AppHeaderTitle icon={<KeyRound className="size-4 shrink-0" />}>
                    {t('settings.credentials.title')}
                </AppHeaderTitle>
            </AppHeaderContent>
            <AppHeaderActions>
                <AppHeaderAction
                    icon={<Plus />}
                    label={t('settings.credentials.create')}
                    onClick={openCreate}
                    variant="secondary"
                />
            </AppHeaderActions>
        </AppHeader>
    );

    const renderBody = () => {
        if (isLoading && !data) {
            return (
                <div className="flex flex-1 flex-col gap-4 p-4">
                    <LoadingState
                        description={t('settings.credentials.loadingDescription')}
                        title={t('settings.credentials.loadingTitle')}
                    />
                </div>
            );
        }

        if (error && !data) {
            return (
                <div className="flex flex-1 flex-col gap-4 p-4">
                    <ErrorState
                        message={error.message}
                        onRetry={refetch}
                        title={t('settings.credentials.loadFailed')}
                    />
                </div>
            );
        }

        const credentials = data?.credentials ?? [];

        if (credentials.length === 0) {
            return (
                <div className="flex flex-1 flex-col gap-4 p-4">
                    <Empty>
                        <EmptyHeader>
                            <EmptyMedia variant="icon">
                                <ShieldCheck />
                            </EmptyMedia>
                            <EmptyTitle>{t('settings.credentials.emptyTitle')}</EmptyTitle>
                            <EmptyDescription>{t('settings.credentials.emptyDescription')}</EmptyDescription>
                        </EmptyHeader>
                        <EmptyContent>
                            <Button
                                onClick={openCreate}
                                variant="secondary"
                            >
                                <Plus />
                                {t('settings.credentials.create')}
                            </Button>
                        </EmptyContent>
                    </Empty>
                </div>
            );
        }

        return (
            <div className="flex flex-1 flex-col gap-4 p-4">
                <DataTable<Credential>
                    columns={columns}
                    data={credentials}
                    empty={{ entityName: t('settings.credentials.entityName') }}
                    filterPlaceholder={t('settings.credentials.searchPlaceholder')}
                    filterValue={filter}
                    label={t('settings.credentials.title')}
                    onFilterChange={setFilter}
                    onPageChange={setPage}
                    pageIndex={pageIndex}
                />
            </div>
        );
    };

    return (
        <>
            {pageHeader}
            {renderBody()}

            <Dialog
                onOpenChange={setCreateOpen}
                open={createOpen}
            >
                <DialogContent className="sm:max-w-lg">
                    <DialogHeader>
                        <DialogTitle>{t('settings.credentials.create')}</DialogTitle>
                        <DialogDescription>{t('settings.credentials.newCredentialDescription')}</DialogDescription>
                    </DialogHeader>
                    <div className="grid gap-3">
                        <div className="grid gap-1.5">
                            <Label htmlFor="credential-name">{t('settings.credentials.name')}</Label>
                            <Input
                                autoComplete="off"
                                id="credential-name"
                                onChange={(event) => setCreateForm((prev) => ({ ...prev, name: event.target.value }))}
                                placeholder={t('settings.credentials.namePlaceholder')}
                                value={createForm.name}
                            />
                        </div>
                        <div className="grid gap-1.5">
                            <Label htmlFor="credential-kind">{t('settings.credentials.type')}</Label>
                            <Select
                                onValueChange={(value) =>
                                    setCreateForm((prev) => ({ ...prev, kind: value as CredentialKind }))
                                }
                                value={createForm.kind}
                            >
                                <SelectTrigger
                                    aria-label={t('settings.credentials.kindAriaLabel')}
                                    id="credential-kind"
                                >
                                    <SelectValue />
                                </SelectTrigger>
                                <SelectContent>
                                    <SelectGroup>
                                        {Object.values(CredentialKind).map((kind) => (
                                            <SelectItem
                                                key={kind}
                                                value={kind}
                                            >
                                                {t(KIND_LABEL_KEY[kind])}
                                            </SelectItem>
                                        ))}
                                    </SelectGroup>
                                </SelectContent>
                            </Select>
                        </div>
                        <div className="grid gap-1.5">
                            <Label htmlFor="credential-secret">{t('settings.credentials.secret')}</Label>
                            <Textarea
                                autoComplete="off"
                                className="min-h-24 font-mono text-xs"
                                id="credential-secret"
                                onChange={(event) => setCreateForm((prev) => ({ ...prev, secret: event.target.value }))}
                                placeholder={PASSWORD_SUBMITTED}
                                value={createForm.secret}
                            />
                        </div>
                        <div className="grid grid-cols-2 gap-3">
                            <div className="grid gap-1.5">
                                <Label htmlFor="credential-host">{t('settings.credentials.hostOptional')}</Label>
                                <Input
                                    autoComplete="off"
                                    id="credential-host"
                                    onChange={(event) =>
                                        setCreateForm((prev) => ({ ...prev, host: event.target.value }))
                                    }
                                    placeholder="10.0.0.5"
                                    value={createForm.host}
                                />
                            </div>
                            <div className="grid gap-1.5">
                                <Label htmlFor="credential-port">{t('settings.credentials.portOptional')}</Label>
                                <Input
                                    autoComplete="off"
                                    id="credential-port"
                                    inputMode="numeric"
                                    onChange={(event) =>
                                        setCreateForm((prev) => ({ ...prev, port: event.target.value }))
                                    }
                                    placeholder="22"
                                    value={createForm.port}
                                />
                            </div>
                        </div>
                        <div className="grid gap-1.5">
                            <Label htmlFor="credential-username">{t('settings.credentials.usernameOptional')}</Label>
                            <Input
                                autoComplete="off"
                                id="credential-username"
                                onChange={(event) =>
                                    setCreateForm((prev) => ({ ...prev, username: event.target.value }))
                                }
                                placeholder="root"
                                value={createForm.username}
                            />
                        </div>
                        <div className="grid gap-1.5">
                            <Label htmlFor="credential-fingerprint">
                                {t('settings.credentials.fingerprintOptional')}
                            </Label>
                            <Input
                                autoComplete="off"
                                className="font-mono text-xs"
                                id="credential-fingerprint"
                                onChange={(event) =>
                                    setCreateForm((prev) => ({ ...prev, hostKeyFingerprint: event.target.value }))
                                }
                                placeholder="SHA256:…"
                                value={createForm.hostKeyFingerprint}
                            />
                        </div>
                    </div>
                    <DialogFooter>
                        <Button
                            onClick={() => setCreateOpen(false)}
                            variant="outline"
                        >
                            {t('settings.credentials.cancel')}
                        </Button>
                        <Button
                            disabled={isCreating}
                            onClick={submitCreate}
                            variant="secondary"
                        >
                            {isCreating ? <Spinner variant="circle" /> : <Plus />}
                            {t('settings.credentials.save')}
                        </Button>
                    </DialogFooter>
                </DialogContent>
            </Dialog>

            <Dialog
                onOpenChange={(open) => {
                    if (!open) {
                        setRotatingCredential(null);
                        setNewSecret('');
                    }
                }}
                open={rotatingCredential !== null}
            >
                <DialogContent>
                    <DialogHeader>
                        <DialogTitle>{t('settings.credentials.rotateSecret')}</DialogTitle>
                        <DialogDescription>
                            {t('settings.credentials.rotateDescription', { name: rotatingCredential?.name ?? '' })}
                        </DialogDescription>
                    </DialogHeader>
                    <div className="grid gap-1.5">
                        <Label htmlFor="credential-new-secret">{t('settings.credentials.newSecret')}</Label>
                        <Textarea
                            autoComplete="off"
                            className="min-h-24 font-mono text-xs"
                            id="credential-new-secret"
                            onChange={(event) => setNewSecret(event.target.value)}
                            value={newSecret}
                        />
                    </div>
                    <DialogFooter>
                        <Button
                            onClick={() => {
                                setRotatingCredential(null);
                                setNewSecret('');
                            }}
                            variant="outline"
                        >
                            {t('settings.credentials.cancel')}
                        </Button>
                        <Button
                            disabled={isRotating}
                            onClick={submitRotate}
                            variant="secondary"
                        >
                            {isRotating ? <Spinner variant="circle" /> : <Pencil />}
                            {t('settings.credentials.rotate')}
                        </Button>
                    </DialogFooter>
                </DialogContent>
            </Dialog>

            <ConfirmationDialog
                cancelText={t('settings.credentials.cancel')}
                confirmText={t('settings.credentials.delete')}
                handleConfirm={submitDelete}
                handleOpenChange={(open) => {
                    if (!open) {
                        setDeletingCredential(null);
                    }
                }}
                isOpen={deletingCredential !== null}
                itemName={deletingCredential?.name}
                itemType={t('settings.credentials.entityName')}
            />
        </>
    );
}

export default SettingsCredentials;
