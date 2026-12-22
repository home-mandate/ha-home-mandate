// SPDX-License-Identifier: AGPL-3.0-or-later

// Approval requests against the mock build: pending and history, answering in the UI
// (decision F2) with the inline confirmation, the keyboard path and the mobile switch.
import type { Page } from '@playwright/test';
import { expect, mockReady, pageScroll, test } from './support.ts';

const text = {
  de: { open: /^Offen/, history: 'Verlauf', decline: 'Ablehnen', approve: 'Freigeben', yes: 'Ja, freigeben', confirm: 'Freigabe bestätigen',
    declined: /^Abgelehnt von \u2068?Markus\u2069? · in Home-Mandate/, declinedPage: 'Abgelehnt', notExecuted: 'Freigegeben, aber nicht ausgeführt', stale: /^Nicht ausgeführt: Das Gerät hat sich nach der Anfrage geändert/, allApprovals: /Alle Rückfragen/, approvedPage: 'Freigegeben', approved: /^Freigegeben von \u2068?Markus\u2069? · in Home-Mandate/ },
  en: { open: /^Pending/, history: 'History', decline: 'Decline', approve: 'Approve', yes: 'Yes, approve', confirm: 'Confirm approval',
    declined: /^Declined by \u2068?Markus\u2069? · in Home-Mandate/, declinedPage: 'Declined', notExecuted: 'Approved, but not carried out', stale: /^Not executed: the device changed after the request/, allApprovals: /All approvals/, approvedPage: 'Approved', approved: /^Approved by \u2068?Markus\u2069? · in Home-Mandate/ },
} as const;

type Lang = keyof typeof text;

/** answerable opens a request the signed-in person may answer here. */
async function answerable(page: Page, id: string) {
  await mockReady(page);
  await page.evaluate((requestId) => {
    const mock = (window as unknown as { hmMock: { openApproval(r: unknown): void } }).hmMock;
    const now = Date.now();
    mock.openApproval({
      id: requestId,
      agent: { client_id: 'https://claude.ai/oauth/claude-code-client-metadata', display_name: 'Claude Code' },
      entity_id: 'lock.front_door',
      device_name: 'Haustür',
      area: 'hallway',
      action: 'unlock',
      critical: true,
      reason: 'Der Paketbote ist da',
      params: [],
      recipients: ['Markus'],
      created_at: new Date(now).toISOString(),
      expires_at: new Date(now + 120_000).toISOString(),
      can_answer: true,
    });
  }, id);
}

test('declines in the UI: the card leaves, the history grows', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.goto('./#/audit/requests');
  const pending = page.getByRole('region', { name: t.open });
  const history = page.getByRole('region', { name: t.history });
  await expect(history.getByRole('listitem')).toHaveCount(5);
  await answerable(page, 'apr-e2e');
  await expect(pending.getByRole('article')).toHaveCount(2);
  await pending.getByRole('button', { name: t.decline }).click();
  await expect(pending.getByRole('article')).toHaveCount(1);
  await expect(history.getByRole('listitem')).toHaveCount(6);
  await expect(history.getByText(t.declined)).toBeVisible();
});

test('approves with the keyboard only, after the inline confirmation', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.goto('./#/audit/requests');
  await answerable(page, 'apr-keys');
  const pending = page.getByRole('region', { name: t.open });
  const approve = pending.getByRole('button', { name: t.approve, exact: true });
  await approve.focus();
  await page.keyboard.press('Enter');
  const group = pending.getByRole('group', { name: t.confirm });
  await expect(group.getByRole('button', { name: t.yes })).toBeFocused();
  // The confirmation counts only after a short pause.
  await page.waitForTimeout(700);
  await page.keyboard.press('Enter');
  await expect(page.getByRole('region', { name: t.history }).getByText(t.approved)).toBeVisible();
});

test('a quick second Enter (held key, double press) does not approve', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.goto('./#/audit/requests');
  await answerable(page, 'apr-held');
  const pending = page.getByRole('region', { name: t.open });
  const history = page.getByRole('region', { name: t.history });
  await expect(history.getByRole('listitem')).toHaveCount(5);
  await pending.getByRole('button', { name: t.approve, exact: true }).focus();
  await page.keyboard.press('Enter');
  await page.keyboard.press('Enter');
  await page.keyboard.down('Enter');
  await page.keyboard.up('Enter');
  await page.waitForTimeout(300);
  await expect(history.getByRole('listitem')).toHaveCount(5);
  await expect(pending.getByRole('group', { name: t.confirm })).toBeVisible();
});

test('mobile: a switch between pending and history, nothing scrolls sideways', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.setViewportSize({ width: 375, height: 800 });
  await page.goto('./#/audit/requests');
  const tabs = page.getByRole('tablist');
  await expect(tabs.getByRole('tab')).toHaveCount(2);
  expect(await pageScroll(page)).toBe(0);
  await tabs.getByRole('tab', { name: t.history }).click();
  await expect(page.getByRole('tabpanel', { name: t.history }).getByRole('listitem')).toHaveCount(5);
  expect(await pageScroll(page)).toBe(0);
});

// A request's own page (issue #53), the target of every notification: on a small phone
// both buttons are on the first screen, and the page ends with the outcome alone.
const PAGE_ID = 'e2e00000000000000000000000000001';

test('request page on a phone: both buttons without scrolling, then only the outcome', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.setViewportSize({ width: 375, height: 667 });
  await page.goto('./#/audit/requests');
  await answerable(page, PAGE_ID);
  await page.goto(`./#/audit/requests/${PAGE_ID}`);
  const decline = page.getByRole('button', { name: t.decline });
  const approve = page.getByRole('button', { name: t.approve, exact: true });
  for (const button of [decline, approve]) {
    const box = await button.boundingBox();
    expect(box).not.toBeNull();
    expect((box?.y ?? 0) + (box?.height ?? 0)).toBeLessThanOrEqual(667);
    expect(box?.height ?? 0).toBeGreaterThanOrEqual(44);
  }
  expect(await pageScroll(page)).toBe(0);
  await approve.click();
  const yes = page.getByRole('button', { name: t.yes });
  await expect(yes).toBeEnabled();
  await yes.click();
  await expect(page.getByRole('heading', { name: t.approvedPage, exact: true })).toBeVisible();
  await expect(page.getByRole('article')).toHaveCount(0);
  await expect(page.getByRole('main').getByText('Markus')).toHaveCount(0);
});

test('request page: declining ends it, the list no longer has it', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  await page.goto('./#/audit/requests');
  await answerable(page, PAGE_ID);
  await page.goto(`./#/audit/requests/${PAGE_ID}`);
  await page.getByRole('button', { name: t.decline }).click();
  await expect(page.getByRole('heading', { name: t.declinedPage, exact: true })).toBeVisible();
  await page.goto('./#/audit/requests');
  await expect(page.getByRole('region', { name: t.open }).getByRole('article')).toHaveCount(1);
});

// The app's panel (issue #53): Home Assistant loads the UI at the Ingress address alone
// and hands it the rest of its route when the UI subscribes. A stand-in for the panel on
// the same origin answers the subscription with a request's route.
test('in the app panel, the route the panel hands over opens the request page', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  const id = 'a1000000000000000000000000000001'; // open in the mock
  await page.route('**/panel-stand-in.html', (route) =>
    route.fulfill({
      contentType: 'text/html',
      body: `<!doctype html><title>panel</title><iframe id="app" src="./" style="width:100%;height:90vh"></iframe>
<script>
  const frame = document.getElementById('app');
  addEventListener('message', (e) => {
    if (e.source !== frame.contentWindow || e.data?.type !== 'home-assistant/subscribe-properties') return;
    frame.contentWindow.postMessage({ type: 'home-assistant/properties', narrow: false,
      route: { prefix: '/app/local_home_mandate', path: '/requests/${id}' } }, location.origin);
  });
</script>`,
    }),
  );
  await page.goto('./panel-stand-in.html');
  const app = page.frameLocator('#app');
  await expect(app.getByRole('link', { name: t.allApprovals })).toBeVisible();
  await expect(app.getByRole('article')).toHaveCount(1);
});

// Approved, then refused before the call (issue #263): the history and the request's page
// say that nothing was carried out, and why; neither shows it as a plain approval.
test('an approved request that was not carried out says so', async ({ page }, info) => {
  const t = text[info.project.name as Lang];
  const id = 'e2e00000000000000000000000000263';
  await page.setViewportSize({ width: 375, height: 667 });
  await page.goto('./#/audit/requests');
  await answerable(page, id);
  await page.evaluate((requestId) => {
    const mock = (window as unknown as { hmMock: { closeApproval(...args: unknown[]): void } }).hmMock;
    mock.closeApproval(requestId, 'approved', 'Markus', 'push', undefined, 'approval_stale');
  }, id);
  await page.getByRole('tab', { name: t.history }).click();
  const entry = page.getByRole('tabpanel', { name: t.history }).getByRole('listitem').first();
  await expect(entry.getByText(t.stale)).toBeVisible();
  await expect(entry.locator('.icon')).toHaveClass(/warning/);
  expect(await pageScroll(page)).toBe(0);
  await page.goto(`./#/audit/requests/${id}`);
  await expect(page.getByRole('heading', { name: t.notExecuted })).toBeVisible();
  await expect(page.getByText(t.stale)).toBeVisible();
  expect(await pageScroll(page)).toBe(0);
});
