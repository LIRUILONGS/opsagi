import type { ComponentType } from 'react';

import {
    FlowDocument,
    FlowTemplateDocument,
    KnowledgeDocumentDocument,
    SettingsProvidersDocument,
} from '@/graphql/types';
import i18n from '@/lib/i18n';
import { formatPromptLabel } from '@/lib/prompt-labels';

import { apolloTitle } from './apollo-title';
import { type RouteParams } from './render-title';

export interface RouteTitleHandle {
    title: TitleResolver;
}

/**
 * A `handle.title` value can be one of three forms:
 *   - `string` — fully static, known at build time.
 *   - `(params) => string` — derived synchronously from URL params.
 *   - `ComponentType<{ params }>` — reactive (e.g. subscribes to Apollo
 *     cache for resource-driven titles). Must be produced by `apolloTitle()`
 *     so the marker it attaches lets `DocumentTitle` distinguish a component
 *     from a `(params) => string` resolver at runtime. A hand-rolled component
 *     function will be misdetected as a resolver and called with raw params —
 *     always route reactive titles through `apolloTitle()`.
 */
export type TitleResolver = ((params: RouteParams) => string) | ComponentType<{ params: RouteParams }> | string;

/**
 * Single source of truth for every route's document `<title>`. `app.tsx`
 * imports nothing from Apollo for title purposes — it only spreads handles
 * from this registry onto the matching <Route>.
 */
export const routeTitles = {
    account: { title: i18n.t('misc.nav.account') },
    apiTokens: { title: i18n.t('misc.nav.apiTokens') },
    credentials: { title: i18n.t('misc.nav.credentials') },
    dashboard: { title: i18n.t('misc.nav.overview') },
    flow: {
        title: apolloTitle({
            document: FlowDocument,
            select: (data, { flowId }) =>
                data?.flow?.title && flowId
                    ? i18n.t('misc.title.sessionWithId', { id: flowId, title: data.flow.title })
                    : i18n.t('misc.title.session'),
            variables: ({ flowId }) => (flowId ? { id: flowId } : null),
        }),
    },
    flowReport: { title: i18n.t('misc.title.sessionReport') },
    flows: { title: i18n.t('misc.title.session') },
    knowledge: {
        title: apolloTitle({
            document: KnowledgeDocumentDocument,
            select: (data, { knowledgeId }) =>
                knowledgeId === 'new'
                    ? i18n.t('misc.title.newKnowledge')
                    : data?.knowledgeDocument?.question || i18n.t('misc.title.knowledge'),
            variables: ({ knowledgeId }) => (!knowledgeId || knowledgeId === 'new' ? null : { id: knowledgeId }),
        }),
    },
    knowledges: { title: i18n.t('misc.title.knowledges') },
    login: { title: i18n.t('misc.title.login') },
    newFlow: { title: i18n.t('misc.title.newSession') },
    oauth: { title: 'OAuth' },
    prompt: {
        title: (params: RouteParams) =>
            params.promptId ? formatPromptLabel(params.promptId) : i18n.t('misc.title.prompt'),
    },
    prompts: { title: i18n.t('misc.nav.prompts') },

    provider: {
        title: apolloTitle({
            document: SettingsProvidersDocument,
            select: (data, { providerId }) => {
                if (providerId === 'new') {
                    return i18n.t('misc.title.newProvider');
                }

                const provider = data?.settingsProviders.userDefined?.find(
                    (candidate) => String(candidate.id) === providerId,
                );

                return provider?.name || i18n.t('misc.title.provider');
            },
            variables: ({ providerId }) => (providerId === 'new' ? null : {}),
        }),
    },

    providers: { title: i18n.t('misc.nav.providers') },

    resources: { title: i18n.t('misc.title.resources') },

    template: {
        title: apolloTitle({
            document: FlowTemplateDocument,
            select: (data, { templateId }) =>
                templateId === 'new'
                    ? i18n.t('misc.title.newTemplate')
                    : data?.flowTemplate?.title || i18n.t('misc.title.template'),
            variables: ({ templateId }) => (!templateId || templateId === 'new' ? null : { templateId }),
        }),
    },

    templates: { title: i18n.t('misc.title.template') },
} as const satisfies Record<string, RouteTitleHandle>;
