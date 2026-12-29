// SPDX-License-Identifier: AGPL-3.0-or-later

// Saving an approver in the settings against the real gateway, which refuses every field a
// change does not have (docs/TESTING.md section 3). e2e/phones_test.go sets up the person
// HM_LIVE_PERSON with one phone that gets critical requests, and checks what is stored.
import type { Page } from '@playwright/test';
import { expect, test } from '../e2e/support.ts';

function env(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is not set; run through e2e/phones_test.go (make e2e-ui)`);
  return value;
}

const text = {
  de: { language: 'Sprache der Benachrichtigung', critical: 'Auch kritische Rückfragen', enable: 'Einschalten' },
  en: { language: 'Notification language', critical: 'Critical requests too', enable: 'Switch on' },
};

/** saved waits for the gateway's answer to the next change, which must take it. */
async function saved(page: Page, change: () => Promise<unknown>): Promise<void> {
  const answer = page.waitForResponse((r) => r.request().method() === 'PUT' && r.url().includes('/api/approvers/'));
  await change();
  expect((await answer).status()).toBe(200);
}

test('changes the language and critical requests of an approver', async ({ page }, info) => {
  const lang = info.project.name as keyof typeof text;
  const t = text[lang];
  const res = await page.request.post(`${env('HM_LIVE_URL')}/login`, { form: { username: env('HM_LIVE_USER'), password: env('HM_LIVE_PASSWORD') } });
  expect(res.status()).toBe(200);
  await page.goto(`${env('HM_LIVE_URL')}${env('HM_LIVE_PATH')}#/settings/approvers`);
  const person = page.getByRole('article', { name: env('HM_LIVE_PERSON') });
  const critical = person.getByRole('switch', { name: t.critical, exact: true });
  await expect(critical).toHaveAttribute('aria-checked', 'true');

  await saved(page, () => person.getByLabel(t.language).selectOption(lang));
  await saved(page, () => critical.click());
  await expect(critical).toHaveAttribute('aria-checked', 'false');
  await page.reload();
  await expect(critical).toHaveAttribute('aria-checked', 'false');
  await expect(person.getByLabel(t.language)).toHaveValue(lang);

  // Not suggested for this phone: switching critical requests on asks first.
  await critical.click();
  await saved(page, () => person.getByRole('button', { name: t.enable }).click());
  await expect(critical).toHaveAttribute('aria-checked', 'true');
});
