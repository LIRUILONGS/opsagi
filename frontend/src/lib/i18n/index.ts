import i18n from 'i18next';
import LanguageDetector from 'i18next-browser-languagedetector';
import { initReactI18next } from 'react-i18next';

import en from '@/locales/en';
import zhCN from '@/locales/zh-CN';

import {
    DEFAULT_LOCALE,
    FALLBACK_LOCALE,
    isLocale,
    type Locale,
    LOCALE_CODES,
    normalizeLocale,
    STORAGE_KEY,
} from './locales';

export { isLocale, type Locale, LOCALE_CODES, LOCALE_LABELS, normalizeLocale } from './locales';

// One namespace: the locale index merges every fragment into a flat, dotted bundle, so a key
// carries its own area and no call site has to know which namespace it lives in.
export const NAMESPACES = ['common'] as const;

// Only the source language and English travel in the entry bundle. The other three are
// fetched the first time a reader selects them, so a Chinese deployment does not pay for
// three translations it will never show.
const loaded = new Set<string>(['en', 'zh-CN']);

const bundles = import.meta.glob<{ default: Record<string, object> }>('../../locales/*/index.ts');

async function loadBundle(code: Locale): Promise<void> {
    if (loaded.has(code)) {
        return;
    }

    const loader = bundles[`../../locales/${code}/index.ts`];

    if (!loader) {
        return;
    }

    const module = await loader();

    for (const [namespace, resource] of Object.entries(module.default)) {
        i18n.addResourceBundle(code, namespace, resource, true, true);
    }

    loaded.add(code);
}

i18n.use(LanguageDetector)
    .use(initReactI18next)
    .init({
        defaultNS: 'common',
        detection: {
            // A chosen language outlives the tab; a detected one is only the first guess.
            caches: ['localStorage'],
            convertDetectedLanguage: (value) => normalizeLocale(value),
            lookupLocalStorage: STORAGE_KEY,
            order: ['localStorage', 'navigator', 'htmlTag'],
        },
        fallbackLng: FALLBACK_LOCALE,
        interpolation: { escapeValue: false },
        load: 'currentOnly',
        ns: [...NAMESPACES],
        resources: {
            en,
            'zh-CN': zhCN,
        },
        returnEmptyString: false,
        returnNull: false,
        // Every shipped language is selectable even though only two bundles are in the entry
        // chunk: setLocale loads the other three before it switches.
        supportedLngs: [...LOCALE_CODES],
    });

export function currentLocale(): Locale {
    const language = i18n.resolvedLanguage ?? i18n.language ?? DEFAULT_LOCALE;

    return isLocale(language) ? language : normalizeLocale(language);
}

// The synchronous part of setLocale, for the first paint: the bundle for the detected
// language is already in the entry chunk, so waiting on a promise would flash the fallback.
export function initLocaleFromStorage(): Locale {
    const code = normalizeLocale(i18n.language ?? DEFAULT_LOCALE);

    applyDocumentLanguage(code);

    return code;
}

export async function setLocale(code: Locale): Promise<void> {
    await loadBundle(code);
    await i18n.changeLanguage(code);
    applyDocumentLanguage(code);

    try {
        window.localStorage.setItem(STORAGE_KEY, code);
    } catch {
        // Private browsing and a full quota both throw here; the in-memory language still
        // applies for this tab, which is the part the reader asked for.
    }
}

function applyDocumentLanguage(code: Locale): void {
    if (typeof document !== 'undefined') {
        document.documentElement.lang = code;
        document.documentElement.dir = 'ltr';
    }
}

// A handle for the e2e suite and for support: the bundles a deployment actually loaded are
// otherwise invisible from outside the app.
if (typeof window !== 'undefined') {
    (window as unknown as { __opsagiI18n?: typeof i18n }).__opsagiI18n = i18n;
}

export default i18n;
