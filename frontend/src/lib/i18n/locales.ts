/* eslint-disable local/no-hardcoded-cjk -- a language is named in itself; translating
   "日本語" or "简体中文" into the current language is exactly what the switcher must not do. */

// The five languages the interface ships in. The source of truth is zh-CN: every key is
// authored there first and translated into the other four, so a missing key surfaces as a
// visible Chinese sentence rather than an identifier.

export const LOCALE_CODES = ['zh-CN', 'en', 'ja', 'ko', 'es'] as const;

export type Locale = (typeof LOCALE_CODES)[number];

export const DEFAULT_LOCALE: Locale = 'zh-CN';

export const FALLBACK_LOCALE: Locale = 'zh-CN';

// The name each language is called in that language: a switcher that renders "Japanese" to a
// Japanese reader is the one control they cannot read.
export const LOCALE_LABELS: Record<Locale, string> = {
    en: 'English',
    es: 'Español',
    ja: '日本語',
    ko: '한국어',
    'zh-CN': '简体中文',
};

export const STORAGE_KEY = 'opsagi.locale';

export function isLocale(value: string): value is Locale {
    return (LOCALE_CODES as readonly string[]).includes(value);
}

// Browsers report zh, zh-Hans, zh-Hans-CN, en-GB, es-419 and so on; only the five shipped
// bundles have a name, and everything else falls back to the source language.
export function normalizeLocale(value: string): Locale {
    const lower = value.toLowerCase();

    if (lower.startsWith('zh')) {
        return 'zh-CN';
    }

    for (const code of LOCALE_CODES) {
        if (lower === code.toLowerCase() || lower.startsWith(`${code.toLowerCase()}-`)) {
            return code;
        }
    }

    const base = lower.split('-')[0] ?? '';

    if (isLocale(base)) {
        return base;
    }

    return DEFAULT_LOCALE;
}
