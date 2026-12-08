import { CombinedGraphQLErrors } from '@apollo/client/errors';

const AUTHORIZATION_CODES = new Set(['FORBIDDEN', 'UNAUTHENTICATED']);

const permissionWords = /\b(permission|privilege|unauthori[sz]ed|not authori[sz]ed|forbidden|access denied)\b/i;

const errorCodes = (error: unknown): string[] =>
    CombinedGraphQLErrors.is(error)
        ? error.errors.flatMap(({ extensions }) => (typeof extensions?.code === 'string' ? [extensions.code] : []))
        : [];

/**
 * A backend "no rows in result set" / "not found" GraphQL error, as opposed to a real load
 * failure (network, 5xx, cold-cache backend error). Detail pages redirect to the list on the
 * former and render an in-page ErrorState + Retry on the latter — collapsing the two silently
 * bounces the user off a page that a retry would have loaded.
 *
 * The presenter's code decides it, not its sentence: the sentence is rendered in the reader's
 * language (api-errors.ts), so an English keyword in it only ever matched an English reader.
 */
export const isNotFoundError = (error: { message: string }) => {
    const codes = errorCodes(error);

    if (codes.includes('NOT_FOUND')) {
        return true;
    }

    // A refusal is not a missing row even when its copy mentions one, and the code is the only
    // part of it that survives translation.
    if (codes.some((code) => AUTHORIZATION_CODES.has(code))) {
        return false;
    }

    if (permissionWords.test(error.message)) {
        return false;
    }

    return /no rows in result set|not found/i.test(error.message);
};
