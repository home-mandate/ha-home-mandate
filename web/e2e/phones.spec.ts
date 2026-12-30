// SPDX-License-Identifier: AGPL-3.0-or-later

// The phones of approvers against the mock build (issue #297): a phone renamed in the
// Companion App says so without a reload and is used again with the keyboard, another phone
// takes the place of one that is gone, the test notification tells of a part, and nothing
// can be chosen while Home Assistant does not answer.
import type { Page } from '@playwright/test';
import { expect, mockReady, pageScroll, test } from './support.ts';

const text = {
  de: {
    changed: 'Dieses Telefon meldet sich jetzt unter einem anderen Namen. Bis du es hier neu auswählst, gehen keine Rückfragen daran.',
    again: 'Wieder verwenden', other: 'Anderes Telefon wählen', apply: 'Übernehmen', cancel: 'Abbrechen', test: 'Test senden', device: 'Gerät', person: 'Person aus Home Assistant', add: 'Person hinzufügen',
    unknown: 'Home Assistant antwortet nicht oder startet noch. So lange gehen keine Rückfragen an dieses Telefon.',
    part: /Testnachricht an 1 von 3 Geräten von .*Alex.* gesendet\./,
  },
  en: {
    changed: 'This phone now reports a different name. Requests are not sent to it until you choose it here again.',
    again: 'Use again', other: 'Choose another phone', apply: 'Apply', cancel: 'Cancel', test: 'Send test', device: 'Device', person: 'Person from Home Assistant', add: 'Add person',
    unknown: 'Home Assistant is not answering or is still starting. Until then, requests are not sent to this phone.',
    part: /Test notification sent to 1 of 3 devices of .*Alex.*\./,
  },
} as const;

type Lang = keyof typeof text;

async function open(page: Page): Promise<void> {
  await page.addInitScript(() => {
    (window as unknown as { hmMockOptions: unknown }).hmMockOptions = { phoneStates: true };
  });
  await page.goto('./#/settings/approvers');
  await mockReady(page);
  await expect(page.getByRole('article', { name: 'Alex' })).toBeVisible();
}

test('a phone renamed in the app says so without a reload, and is used again with the keyboard', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await open(page);
  const alex = page.getByRole('article', { name: 'Alex' });
  await page.evaluate(() => (window as unknown as { hmMock: { renamePhone(b: string, s: string, n: string): void } }).hmMock.renamePhone('dev-iphone', 'mobile_app_alex_neu', 'Alex neu'));
  const renamed = alex.getByRole('group', { name: 'Alex neu', exact: true });
  await expect(renamed).toHaveAccessibleDescription(t.changed);
  await renamed.getByRole('button', { name: t.again }).focus();
  await page.keyboard.press('Enter');
  await expect(renamed.getByRole('button', { name: t.cancel })).toBeFocused();
  await expect(renamed).toContainText('mobile_app_alex_neu');
  await page.keyboard.press('Tab');
  await page.keyboard.press('Enter');
  const phone = alex.locator('[data-service="mobile_app_alex_neu"]');
  await expect(phone.getByRole('switch')).toBeFocused();
  await expect(phone.getByRole('switch')).toHaveAttribute('aria-checked', 'true');
  await expect(phone.locator('.state')).toHaveCount(0);
  await expect(alex.locator('[data-service="mobile_app_iphone"]')).toHaveCount(0);
});

test('mobile: another phone takes the place of one that is gone', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.setViewportSize({ width: 375, height: 800 });
  await open(page);
  const gone = page.getByRole('article', { name: 'Markus' }).locator('[data-service="mobile_app_pixel_7"]');
  await gone.getByRole('button', { name: t.other }).click();
  await expect(gone.getByLabel(t.device, { exact: true })).toBeFocused();
  await expect(gone.getByLabel(t.device, { exact: true })).toHaveValue('dev-pixel_7-2');
  expect(await pageScroll(page)).toBe(0);
  await gone.getByRole('button', { name: t.apply }).click();
  await expect(gone.locator('.state')).toHaveCount(0);
  await expect(gone.getByRole('switch')).toBeFocused();
});

test('the test notification says how many devices got it', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await open(page);
  await page.getByRole('article', { name: 'Alex' }).getByRole('button', { name: t.test }).click();
  await expect(page.getByText(t.part)).toBeVisible();
});

test('no phone can be chosen while Home Assistant does not answer, and an open question waits', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  const connected = (on: boolean) => page.evaluate((c) => (window as unknown as { hmMock: { setHaConnected(c: boolean): void } }).hmMock.setHaConnected(c), on);
  await open(page);
  const markus = page.getByRole('article', { name: 'Markus' });
  const gone = markus.locator('[data-service="mobile_app_pixel_7"]');
  await gone.getByRole('button', { name: t.other }).click();
  const changed = markus.locator('[data-service="mobile_app_pixel_9"]');
  await changed.getByRole('button', { name: t.again }).focus();
  await connected(false);
  await expect(changed).toHaveAccessibleDescription(t.unknown);
  await expect(page.locator('[data-service="mobile_app_iphone"]')).toHaveAccessibleDescription(t.unknown);
  await expect(changed.getByRole('switch')).toBeFocused(); // its button is gone
  await expect(changed.getByRole('button', { name: t.again })).toHaveCount(0);
  await expect(gone.getByRole('button', { name: t.apply })).toHaveAttribute('aria-disabled', 'true');
  await connected(true);
  await expect(changed.getByRole('button', { name: t.again })).toBeVisible();
  await expect(gone.getByRole('button', { name: t.apply })).toHaveAccessibleDescription(/mobile_app_pixel_7/);
  await gone.getByRole('button', { name: t.apply }).click();
  await expect(gone.locator('.state')).toHaveCount(0);
});

test('the focus stays near a choice that ends while Home Assistant does not answer', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  const connected = (on: boolean) => page.evaluate((c) => (window as unknown as { hmMock: { setHaConnected(c: boolean): void } }).hmMock.setHaConnected(c), on);
  await open(page);
  const alex = page.getByRole('article', { name: 'Alex' });
  const add = page.getByRole('group', { name: t.add });
  for (const [select, place] of [[alex.getByLabel(t.device, { exact: true }), alex], [add.getByLabel(t.person), add]] as const) {
    await select.focus();
    await connected(false);
    await expect(select).toBeDisabled();
    await expect(place).toBeFocused();
    await connected(true);
    await expect(select).toBeEnabled();
  }
});
