// SPDX-License-Identifier: AGPL-3.0-or-later

// Audit log against the mock build: filters and search in the URL, details next to the
// list, the keyboard path, a broken chain, and the mobile view with entries on their own page.
import { expect, mockReady, pageScroll, test } from './support.ts';

const text = {
  de: { search: 'Gerät, Bereich oder Agent', doors: '4 Einträge', events: 'Ereignisse', ask: 'Nachfragen', all: '15 Einträge', asks: '5 Einträge', detail: 'Eintrag Nr. 8', technical: 'Technische Details',
    filters: 'Filter', today: 'Heute', broken: 'Dieser Eintrag passt nicht zur Kette. Sein Inhalt könnte verändert sein.' },
  en: { search: 'Device, area or agent', doors: '4 entries', events: 'Events', ask: 'Ask first', all: '15 entries', asks: '5 entries', detail: 'Entry no. 8', technical: 'Technical details',
    filters: 'Filters', today: 'Today', broken: 'This entry doesn’t fit the chain. Its content may have been altered.' },
} as const;

type Lang = keyof typeof text;

test('filters by decision and keeps the filter in the URL across a reload', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.goto('./#/audit');
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.all);
  await page.getByRole('button', { name: t.ask, exact: true }).click();
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.asks);
  await expect(page).toHaveURL(/#\/audit\?decision=ask$/);
  await page.reload();
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.asks);
  await expect(page.getByRole('button', { name: t.ask, exact: true })).toHaveAttribute('aria-pressed', 'true');
});

test('searches by device name and keeps the search in the URL across a reload', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.goto('./#/audit');
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.all);
  await page.getByRole('searchbox', { name: t.search }).pressSequentially('haustür');
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.doors);
  await expect(page).toHaveURL(/#\/audit\?q=haust%C3%BCr$/);
  await page.reload();
  await expect(page.getByRole('searchbox', { name: t.search })).toHaveValue('haustür');
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.doors);
});

test('shows details next to the list, reachable with the keyboard only', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.goto('./#/audit');
  const entries = page.getByRole('region', { name: t.events });
  await expect(entries.getByRole('heading', { name: t.today })).toBeVisible();
  const row = entries.getByRole('link').filter({ hasText: /Nr\. 8|No\. 8/ });
  await row.focus();
  await page.keyboard.press('Enter');
  const detail = page.getByRole('complementary', { name: t.detail });
  await expect(detail).toBeVisible();
  await detail.getByText(t.technical).click();
  await expect(detail.getByText(/^sha256:/).first()).toBeVisible();
  await expect(page).toHaveURL(/#\/audit\?seq=8$/);
});

test('marks entries from a broken chain on', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.goto('./#/audit');
  await mockReady(page);
  await page.evaluate(() => (window as unknown as { hmMock: { breakChain(n: number): void } }).hmMock.breakChain(10));
  const entries = page.getByRole('region', { name: t.events });
  await expect(entries.getByRole('img', { name: t.broken })).toHaveCount(6);
});

test('mobile: filters fold away, an entry opens on its own page, nothing scrolls sideways', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.setViewportSize({ width: 375, height: 800 });
  await page.goto('./#/audit');
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.all);
  const toggle = page.getByRole('button', { name: t.filters, exact: true });
  await expect(toggle).toHaveAttribute('aria-expanded', 'false');
  await expect(page.getByRole('searchbox', { name: t.search })).toBeVisible();
  expect(await pageScroll(page)).toBe(0);
  await page.getByRole('region', { name: t.events }).getByRole('link').filter({ hasText: /Nr\. 8|No\. 8/ }).click();
  await expect(page).toHaveURL(/#\/audit\/8$/);
  await expect(page.getByRole('heading', { level: 1, name: t.detail })).toBeVisible();
  expect(await pageScroll(page)).toBe(0);
});

test('on a phone, back from an entry returns to the filtered list with the focus on that entry', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.setViewportSize({ width: 375, height: 700 });
  await page.goto('./#/audit?decision=ask');
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.asks);
  await page.locator('a.row[data-seq="8"]').click();
  await expect(page.getByRole('heading', { level: 1, name: t.detail })).toBeVisible();
  await page.locator('a.back').click();
  await expect(page).toHaveURL(/#\/audit\?decision=ask$/);
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.asks);
  await expect(page.locator('a.row[data-seq="8"]')).toBeFocused();
});

test('on a short window the end of the selected entry stays reachable (review a11y M7)', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.setViewportSize({ width: 1280, height: 420 });
  await page.goto('./#/audit');
  await page.locator('a.row[data-seq="8"]').click();
  const technical = page.getByRole('complementary').getByText(t.technical);
  await technical.scrollIntoViewIfNeeded();
  await expect(technical).toBeInViewport();
});

// #11: template and approver changes are in the audit log, with their own labels and
// filters, in both languages. go navigates without a reload, so the mock keeps its state.
const changes = {
  de: { hide: 'Ausblenden', type: 'Ereignistyp', templateEvent: 'Vorlage geändert', approverEvent: 'Freigebende geändert', events: 'Ereignisse',
    hidden: /Vorlage .hm-light-climate. beim Zulassen ausgeblendet/, remove: /Markus.* entfernen/, removeAnyway: 'Trotzdem entfernen',
    removed: /Markus. beantwortet keine Rückfragen mehr/, one: '1 Eintrag' },
  en: { hide: 'Hide', type: 'Event type', templateEvent: 'Template changed', approverEvent: 'Approvers changed', events: 'Events',
    hidden: /Template .hm-light-climate. hidden when admitting agents/, remove: /Remove .*Markus/, removeAnyway: 'Remove anyway',
    removed: /Markus. no longer answers approval requests/, one: '1 entry' },
} as const;

async function go(page: import('@playwright/test').Page, hash: string) {
  await page.evaluate((h) => (window.location.hash = h), hash);
}

test('a hidden base template is in the audit log, found by its event type (#11)', async ({ page }, info) => {
  const t = changes[info.project.name as Lang];
  await page.goto('./#/templates/hm-light-climate');
  await page.getByRole('button', { name: t.hide }).click();
  await go(page, '#/audit');
  await page.getByLabel(t.type).selectOption({ label: t.templateEvent });
  await expect(page).toHaveURL(/#\/audit\?type=template\.changed$/);
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.one);
  const row = page.getByRole('region', { name: t.events }).getByRole('link').filter({ hasText: t.hidden });
  await expect(row).toBeVisible();
  await expect(row).toContainText(t.templateEvent);
});

test('a removed approver is in the audit log, found by its event type (#11)', async ({ page }, info) => {
  const t = changes[info.project.name as Lang];
  await page.goto('./#/settings/approvers');
  await page.getByRole('button', { name: t.remove }).click();
  await page.getByRole('button', { name: t.removeAnyway }).click();
  await go(page, '#/audit?type=approver.changed');
  await expect(page.getByRole('search').getByRole('status')).toHaveText(t.one);
  const row = page.getByRole('region', { name: t.events }).getByRole('link').filter({ hasText: t.removed });
  await expect(row).toContainText(t.approverEvent);
  await row.click();
  await expect(page.getByText('u-admin', { exact: true })).toBeVisible();
});
