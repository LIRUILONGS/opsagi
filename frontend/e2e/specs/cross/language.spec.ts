import { expect, test } from '../../fixtures/test.ts';
import { expectCleanPage } from '../../helpers/errors.ts';
import { ROUTE_MANIFEST } from '../../routes.ts';

// The switcher is the one control that has to be proven in a real browser: the bundle for a
// chosen language is fetched at runtime, and only a browser shows whether that fetch, the
// <html lang> update and the persistence across a reload all happen.
const flowsRoute = ROUTE_MANIFEST.find((entry) => entry.path === '/flows');

if (!flowsRoute) {
    throw new Error('the route manifest no longer carries /flows, which this spec drives');
}

test.describe('language', { tag: '@smoke' }, () => {
    test.use({ cassette: flowsRoute.cassette() });

    test('switches the interface into the chosen language and keeps it across a reload', async ({
        page,
        pageErrorLog,
    }) => {
        await page.goto('/flows');
        await expect(flowsRoute.ready(page)).toBeVisible();

        // The account menu lives at the foot of the sidebar; its language row opens a submenu.
        await page.getByRole('button', { name: /@/ }).first().click();
        await page.getByRole('menuitem', { name: '语言' }).hover();
        await expect(page.getByRole('menuitem', { name: 'Español' })).toBeVisible();
        await expect(page.getByRole('menuitem', { name: '日本語' })).toBeVisible();
        await page.getByRole('menuitem', { name: 'English' }).click();

        await expect(page.locator('html')).toHaveAttribute('lang', 'en');
        await expect(page.getByRole('link', { name: 'Sessions' }).first()).toBeVisible();

        // A reload must keep the choice: it is stored, not just applied to this render.
        await page.reload();

        await expect(page.locator('html')).toHaveAttribute('lang', 'en');
        await expect(page.getByRole('link', { name: 'Sessions' }).first()).toBeVisible();

        expectCleanPage(pageErrorLog);
    });

    test('a fresh browser with a Chinese locale lands on the Chinese interface', async ({ page }) => {
        await page.goto('/flows');
        await expect(flowsRoute.ready(page)).toBeVisible();

        await expect(page.locator('html')).toHaveAttribute('lang', 'zh-CN');
        await expect(page.getByRole('link', { name: '会话' }).first()).toBeVisible();
    });
});
