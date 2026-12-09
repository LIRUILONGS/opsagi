import i18n from '@/lib/i18n';

// The server answers with a stable code and a short English sentence; the sentence is not what
// this reader should see. Every code the GraphQL presenter can emit is mapped here, and the
// HTTP side falls back to the status class. An unmapped failure keeps the server's words, which
// is better than inventing a message about a failure nobody described.
const GRAPHQL_CODE_KEYS: Record<string, string> = {
    ALREADY_EXISTS: 'errors.code.alreadyExists',
    BAD_USER_INPUT: 'errors.code.badUserInput',
    FORBIDDEN: 'errors.code.forbidden',
    INTERNAL: 'errors.code.internal',
    INVALID_REFERENCE: 'errors.code.invalidReference',
    NOT_FOUND: 'errors.code.notFound',
    UNAUTHENTICATED: 'errors.code.unauthenticated',
};

const STATUS_KEYS: Record<number, string> = {
    400: 'errors.code.badUserInput',
    401: 'errors.code.unauthenticated',
    403: 'errors.code.forbidden',
    404: 'errors.code.notFound',
    409: 'errors.code.alreadyExists',
    422: 'errors.code.badUserInput',
    503: 'errors.code.unavailable',
    504: 'errors.code.timeout',
};

// A message for a thrown API error, whatever door it came through: a GraphQL code first, then
// the HTTP status, then the server's own words, then the generic failure copy.
export function localizedApiMessage(error: unknown): string {
    const candidate = error as
        | undefined
        | {
              extensions?: { code?: unknown };
              graphQLErrors?: { extensions?: { code?: unknown } }[];
              statusCode?: number;
          };

    const code = candidate?.extensions?.code ?? candidate?.graphQLErrors?.[0]?.extensions?.code;
    const fromCode = localizedGraphqlMessage(code);

    if (fromCode) {
        return fromCode;
    }

    const fromStatus = localizedHttpMessage(candidate?.statusCode);

    if (fromStatus) {
        return fromStatus;
    }

    const message = (error as undefined | { message?: unknown })?.message;

    return typeof message === 'string' && message !== '' ? message : i18n.t('errors.unknown');
}

export function localizedGraphqlMessage(code: unknown): null | string {
    if (typeof code !== 'string') {
        return null;
    }

    const key = GRAPHQL_CODE_KEYS[code];

    return key ? i18n.t(key) : null;
}

export function localizedHttpMessage(status: unknown): null | string {
    if (typeof status !== 'number') {
        return null;
    }

    const key = STATUS_KEYS[status] ?? (status >= 500 ? 'errors.code.internal' : null);

    return key ? i18n.t(key) : null;
}
