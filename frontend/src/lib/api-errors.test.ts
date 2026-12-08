import { afterAll, describe, expect, it } from 'vitest';

import { localizedApiMessage, localizedGraphqlMessage, localizedHttpMessage } from '@/lib/api-errors';
import i18n, { setLocale } from '@/lib/i18n';

describe('error code mapping', () => {
    afterAll(async () => {
        await setLocale('zh-CN');
    });

    it('renders a GraphQL code as copy in the active language', async () => {
        await setLocale('zh-CN');
        expect(localizedGraphqlMessage('FORBIDDEN')).toBe('没有执行该操作的权限');

        await setLocale('en');
        expect(localizedGraphqlMessage('FORBIDDEN')).toBe('You do not have permission to do that');

        await setLocale('ja');
        expect(localizedGraphqlMessage('NOT_FOUND')).toBe('対象が見つかりません');

        await setLocale('ko');
        expect(localizedGraphqlMessage('ALREADY_EXISTS')).toBe('같은 이름의 레코드가 이미 있습니다');

        await setLocale('es');
        expect(localizedGraphqlMessage('UNAUTHENTICATED')).toBe('Tu sesión ha caducado. Inicia sesión de nuevo.');
    });

    it('leaves an unknown code alone rather than inventing a cause', () => {
        expect(localizedGraphqlMessage('SOMETHING_NEW')).toBeNull();
        expect(localizedGraphqlMessage(undefined)).toBeNull();
    });

    it('maps a bare HTTP status, including the 5xx class', async () => {
        await setLocale('zh-CN');
        expect(localizedHttpMessage(403)).toBe('没有执行该操作的权限');
        expect(localizedHttpMessage(404)).toBe('请求的资源不存在');
        expect(localizedHttpMessage(502)).toBe('服务器出错，请稍后重试');
        expect(localizedHttpMessage(302)).toBeNull();
    });

    it('prefers the code, then the status, then the server sentence', async () => {
        await setLocale('zh-CN');

        expect(localizedApiMessage({ extensions: { code: 'FORBIDDEN' }, message: 'not permitted' })).toBe(
            '没有执行该操作的权限',
        );
        expect(localizedApiMessage({ statusCode: 404, message: 'Request failed with status code 404' })).toBe(
            '请求的资源不存在',
        );
        expect(localizedApiMessage({ message: 'a sentence nobody mapped' })).toBe('a sentence nobody mapped');
        expect(localizedApiMessage({})).toBe(i18n.t('errors.unknown'));
    });
});
