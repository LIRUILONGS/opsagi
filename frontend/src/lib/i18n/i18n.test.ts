import { afterAll, describe, expect, it } from 'vitest';

import i18n, { currentLocale, LOCALE_CODES, normalizeLocale, setLocale } from '@/lib/i18n';

describe('locale resolution', () => {
    it('maps every browser variant of a shipped language onto the bundle that carries it', () => {
        expect(normalizeLocale('zh')).toBe('zh-CN');
        expect(normalizeLocale('zh-Hans-CN')).toBe('zh-CN');
        expect(normalizeLocale('en-GB')).toBe('en');
        expect(normalizeLocale('ja-JP')).toBe('ja');
        expect(normalizeLocale('ko-KR')).toBe('ko');
        expect(normalizeLocale('es-419')).toBe('es');
    });

    it('falls back to the source language for anything it does not ship', () => {
        expect(normalizeLocale('fr-FR')).toBe('zh-CN');
        expect(normalizeLocale('')).toBe('zh-CN');
    });

    it('ships exactly the five languages the switcher offers', () => {
        expect([...LOCALE_CODES]).toEqual(['zh-CN', 'en', 'ja', 'ko', 'es']);
    });
});

describe('switching language', () => {
    afterAll(async () => {
        await setLocale('zh-CN');
    });

    it('replaces the copy and moves <html lang> with it', async () => {
        const sessionLabel = 'sidebar.language';

        expect(i18n.t(sessionLabel)).toBe('语言');

        await setLocale('ja');

        expect(currentLocale()).toBe('ja');
        expect(document.documentElement.lang).toBe('ja');
        expect(i18n.t(sessionLabel)).not.toBe('语言');
        expect(i18n.t(sessionLabel)).toBe('言語');

        await setLocale('es');
        expect(i18n.t(sessionLabel)).toBe('Idioma');

        await setLocale('en');
        expect(i18n.t(sessionLabel)).toBe('Language');
    });

    it('keeps a translated string interpolable in every language', async () => {
        for (const code of LOCALE_CODES) {
            await setLocale(code);

            const rendered = i18n.t('flows.roles.roleNoLogs', { name: 'lab-root' });

            expect(rendered).toContain('lab-root');
            expect(rendered).not.toContain('{{');
        }
    });
});
