import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import i18n from '@/lib/i18n';

const submitLabel = i18n.t('flows.form.submit');
const enforceLabel = i18n.t('flows.capabilityMode.enforce.label');
const autonomousLabel = i18n.t('flows.mode.autonomous.label');
const humanLabel = i18n.t('flows.mode.hitl.label');

const { setSelectedProvider, uploadParams } = vi.hoisted(() => ({
    setSelectedProvider: vi.fn(),
    uploadParams: { current: null } as { current: null | { onSuccess: (uploaded: { items: unknown[] }) => void } },
}));

vi.mock('@/providers/providers-provider', () => ({
    useProviders: () => ({
        providers: [{ name: 'openai', type: 'openai' }],
        setSelectedProvider,
    }),
}));

vi.mock('@/providers/templates-provider', () => ({
    useTemplates: () => ({ templates: [] }),
}));

vi.mock('@/providers/resources-provider', () => ({
    useResources: () => ({
        resources: [
            {
                createdAt: '',
                id: '7',
                isDir: false,
                name: 'scope.txt',
                path: 'scope.txt',
                size: 12,
                updatedAt: '',
                userId: '1',
            },
        ],
    }),
}));

vi.mock('@/features/resources/use-resources-upload', () => ({
    useResourcesUpload: (params: { onSuccess: (uploaded: { items: unknown[] }) => void }) => {
        uploadParams.current = params;

        return { isUploading: false, uploadFiles: vi.fn() };
    },
}));

const { FlowForm } = await import('./flow-form');

const attachResource = async () => {
    await waitFor(() => expect(uploadParams.current).not.toBeNull());
    uploadParams.current!.onSuccess({ items: [{ id: 7 }] });
    await screen.findByRole('button', { name: 'Remove scope.txt' });
};

beforeEach(() => {
    uploadParams.current = null;
    setSelectedProvider.mockClear();
});

describe('FlowForm attachments', () => {
    it('clears the attached resources after a submit', async () => {
        const user = userEvent.setup({ delay: null });
        const onSubmit = vi.fn().mockResolvedValue(true);

        render(
            <FlowForm
                defaultValues={{ providerName: 'openai' }}
                onSubmit={onSubmit}
            />,
        );

        await attachResource();

        await user.type(screen.getByRole('textbox'), 'scan it');
        await user.click(screen.getByRole('button', { name: submitLabel }));

        await waitFor(() => expect(onSubmit).toHaveBeenCalledOnce());
        expect(onSubmit.mock.calls[0]?.[0]).toMatchObject({ message: 'scan it', resourceIds: ['7'] });

        await waitFor(() => expect(screen.queryByRole('button', { name: 'Remove scope.txt' })).not.toBeInTheDocument());
    });

    it('does not resend the previous attachments on the next submit', async () => {
        const user = userEvent.setup({ delay: null });
        const onSubmit = vi.fn().mockResolvedValue(true);

        render(
            <FlowForm
                defaultValues={{ providerName: 'openai' }}
                onSubmit={onSubmit}
            />,
        );

        await attachResource();

        await user.type(screen.getByRole('textbox'), 'first');
        await user.click(screen.getByRole('button', { name: submitLabel }));
        await waitFor(() => expect(onSubmit).toHaveBeenCalledOnce());

        await user.type(screen.getByRole('textbox'), 'second');
        await user.click(screen.getByRole('button', { name: submitLabel }));

        await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(2));
        expect(onSubmit.mock.calls[1]?.[0]).toMatchObject({ message: 'second', resourceIds: [] });
    });

    it('keeps the message and the attachments when the submit is not accepted', async () => {
        const user = userEvent.setup({ delay: null });
        const onSubmit = vi.fn().mockResolvedValue(false);

        render(
            <FlowForm
                defaultValues={{ providerName: 'openai' }}
                onSubmit={onSubmit}
            />,
        );

        await attachResource();

        await user.type(screen.getByRole('textbox'), 'scan it');
        await user.click(screen.getByRole('button', { name: submitLabel }));

        await waitFor(() => expect(onSubmit).toHaveBeenCalledOnce());
        expect(screen.getByRole('textbox')).toHaveValue('scan it');
        expect(screen.getByRole('button', { name: 'Remove scope.txt' })).toBeInTheDocument();
    });

    it('adopts resourceIds that arrive through defaultValues after mount', async () => {
        const { rerender } = render(
            <FlowForm
                defaultValues={{ providerName: 'openai' }}
                onSubmit={vi.fn()}
            />,
        );

        rerender(
            <FlowForm
                defaultValues={{ providerName: 'openai', resourceIds: ['7'] }}
                onSubmit={vi.fn()}
            />,
        );

        expect(await screen.findByRole('button', { name: 'Remove scope.txt' })).toBeInTheDocument();
    });

    it('asks for no lease unless the operator turns the switch on', async () => {
        const user = userEvent.setup({ delay: null });
        const onSubmit = vi.fn().mockResolvedValue(true);

        render(
            <FlowForm
                defaultValues={{ providerName: 'openai' }}
                onSubmit={onSubmit}
            />,
        );

        await user.type(screen.getByRole('textbox'), 'scan it');
        await user.click(screen.getByRole('button', { name: submitLabel }));

        await waitFor(() => expect(onSubmit).toHaveBeenCalledOnce());
        expect(onSubmit.mock.calls[0]?.[0]).toMatchObject({ capabilityMode: 'off' });
    });

    it('submits the lease mode the operator picked over the default', async () => {
        const user = userEvent.setup({ delay: null });
        const onSubmit = vi.fn().mockResolvedValue(true);

        render(
            <FlowForm
                defaultValues={{ providerName: 'openai' }}
                onSubmit={onSubmit}
            />,
        );

        await user.type(screen.getByRole('textbox'), 'scan it');
        await user.click(screen.getByRole('button', { name: enforceLabel }));
        await user.click(screen.getByRole('button', { name: submitLabel }));

        await waitFor(() => expect(onSubmit).toHaveBeenCalledOnce());
        expect(onSubmit.mock.calls[0]?.[0]).toMatchObject({ capabilityMode: 'enforce' });
    });

    it('defaults to the autonomous operating mode', async () => {
        const user = userEvent.setup({ delay: null });
        const onSubmit = vi.fn().mockResolvedValue(true);

        render(
            <FlowForm
                defaultValues={{ providerName: 'openai' }}
                onSubmit={onSubmit}
            />,
        );

        await user.type(screen.getByRole('textbox'), 'scan it');
        await user.click(screen.getByRole('button', { name: submitLabel }));

        await waitFor(() => expect(onSubmit).toHaveBeenCalledOnce());
        expect(onSubmit.mock.calls[0]?.[0]).toMatchObject({ mode: 'autonomous' });
    });

    it('submits the human operating mode the operator picked', async () => {
        const user = userEvent.setup({ delay: null });
        const onSubmit = vi.fn().mockResolvedValue(true);

        render(
            <FlowForm
                defaultValues={{ providerName: 'openai' }}
                onSubmit={onSubmit}
            />,
        );

        await user.type(screen.getByRole('textbox'), 'scan it');
        await user.click(screen.getByRole('button', { name: humanLabel }));
        await user.click(screen.getByRole('button', { name: submitLabel }));

        await waitFor(() => expect(onSubmit).toHaveBeenCalledOnce());
        expect(onSubmit.mock.calls[0]?.[0]).toMatchObject({ mode: 'hitl' });
    });

    it('hides the operating mode where the surface is always human-in-the-loop', () => {
        render(
            <FlowForm
                defaultValues={{ providerName: 'openai' }}
                onSubmit={vi.fn()}
                showMode={false}
            />,
        );

        expect(screen.queryByRole('button', { name: autonomousLabel })).not.toBeInTheDocument();
        expect(screen.queryByRole('button', { name: humanLabel })).not.toBeInTheDocument();
    });
});
