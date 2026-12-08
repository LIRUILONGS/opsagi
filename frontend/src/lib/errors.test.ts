import { CombinedGraphQLErrors } from '@apollo/client/errors';
import { describe, expect, it } from 'vitest';

import { isNotFoundError } from './errors';

const fromCode = (code: string, message: string) =>
    new CombinedGraphQLErrors({ errors: [{ extensions: { code }, message }] });

describe('isNotFoundError', () => {
    it.each(['no rows in result set', 'flow not found', 'template not found: sql: no rows', 'Record Not Found'])(
        'treats %j as not-found',
        (message) => {
            expect(isNotFoundError(new Error(message))).toBe(true);
        },
    );

    // The authz strings are real backend messages that also contain "not found" (see errors.ts) —
    // they must stay classified as real failures, so do not drop them as odd-looking fixtures.
    it.each([
        'network error',
        'Failed to fetch',
        'connection refused',
        'internal server error',
        "requested permission 'flows.read' not found",
        'requested permission "knowledge.view" not found',
        'not authorized to access this token',
        'no permissions granted',
        'privileges are not set',
    ])('treats %j as a real failure', (message) => {
        expect(isNotFoundError(new Error(message))).toBe(false);
    });

    // The presenter's code is the part that survives translation, so it decides even when the
    // sentence is the reader's language and no English keyword is left in it.
    it('reads the code of a GraphQL error rather than its translated sentence', () => {
        expect(isNotFoundError(fromCode('NOT_FOUND', '请求的资源不存在'))).toBe(true);
        expect(isNotFoundError(fromCode('FORBIDDEN', '没有执行该操作的权限'))).toBe(false);
        expect(isNotFoundError(fromCode('INTERNAL', '服务器出错，请稍后重试'))).toBe(false);
    });
});
