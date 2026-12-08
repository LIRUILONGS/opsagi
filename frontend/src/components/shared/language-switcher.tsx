import { Check, Languages } from 'lucide-react';
import { useCallback } from 'react';
import { useTranslation } from 'react-i18next';

import { Button } from '@/components/ui/button';
import {
    DropdownMenu,
    DropdownMenuContent,
    DropdownMenuItem,
    DropdownMenuLabel,
    DropdownMenuSeparator,
    DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { currentLocale, type Locale, LOCALE_CODES, LOCALE_LABELS, setLocale } from '@/lib/i18n';
import { cn } from '@/lib/utils';

interface LanguageMenuItemsProps {
    active: Locale;
    onSelect: (code: Locale) => void;
}

// The settings-page control: the same five languages as a flat list, where a page has room
// to show every option without a second click.
export function LanguageList({ className }: { className?: string }) {
    const { active, change } = useLocaleSwitch();

    return (
        <div className={cn('flex flex-wrap gap-2', className)}>
            {LOCALE_CODES.map((code) => (
                <Button
                    key={code}
                    onClick={() => void change(code)}
                    size="sm"
                    type="button"
                    variant={code === active ? 'default' : 'outline'}
                >
                    {LOCALE_LABELS[code]}
                </Button>
            ))}
        </div>
    );
}

// The sidebar control: one row in the account menu, opening the five languages beside it.
export function LanguageMenuItem() {
    const { t } = useTranslation();
    const { active, change } = useLocaleSwitch();

    return (
        <DropdownMenu>
            <DropdownMenuTrigger asChild>
                <DropdownMenuItem onSelect={(event) => event.preventDefault()}>
                    <Languages className="mr-2 size-4" />
                    {t('sidebar.language')}
                    <span className="text-muted-foreground ml-auto text-xs">{LOCALE_LABELS[active]}</span>
                </DropdownMenuItem>
            </DropdownMenuTrigger>
            <DropdownMenuContent
                align="end"
                side="right"
                sideOffset={8}
            >
                <DropdownMenuLabel>{t('sidebar.language')}</DropdownMenuLabel>
                <DropdownMenuSeparator />
                <LanguageMenuItems
                    active={active}
                    onSelect={(code) => void change(code)}
                />
            </DropdownMenuContent>
        </DropdownMenu>
    );
}

function LanguageMenuItems({ active, onSelect }: LanguageMenuItemsProps) {
    return (
        <>
            {LOCALE_CODES.map((code) => (
                <DropdownMenuItem
                    key={code}
                    onSelect={() => onSelect(code)}
                >
                    <span className="flex-1">{LOCALE_LABELS[code]}</span>
                    {code === active && <Check className="size-4" />}
                </DropdownMenuItem>
            ))}
        </>
    );
}

function useLocaleSwitch() {
    const { i18n } = useTranslation();
    const active = currentLocale();

    const change = useCallback(async (code: Locale) => {
        if (code === currentLocale()) {
            return;
        }

        await setLocale(code);
    }, []);

    // i18n.language is the re-render trigger: react-i18next subscribes to it, so reading it
    // here keeps the checkmark in step with the bundle that is actually loaded.
    void i18n.language;

    return { active, change };
}
