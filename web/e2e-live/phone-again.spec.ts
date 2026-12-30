// SPDX-License-Identifier: AGPL-3.0-or-later

// A phone renamed in the Companion App while the settings are open (issue #297), against the
// real gateway and Home Assistant (docs/TESTING.md section 3): the settings say so without a
// reload, and "Use again" stores it under its new service. e2e/phones_test.go sets up the
// person HM_LIVE_PERSON with the phone behind the webhook HM_LIVE_WEBHOOK, and checks that an
// approval request arrives on it afterwards. The phone is called "E2E Again <language>" then.
import { expect, test } from '../e2e/support.ts';

function env(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is not set; run through e2e/phones_test.go (make e2e-ui)`);
  return value;
}

const text = {
  de: { changed: /^Dieses Telefon meldet sich jetzt unter einem anderen Namen\./, again: 'Wieder verwenden', cancel: 'Abbrechen' },
  en: { changed: /^This phone now reports a different name\./, again: 'Use again', cancel: 'Cancel' },
};

test('a phone renamed in the app is used again', async ({ page }, info) => {
  const lang = info.project.name as keyof typeof text;
  const t = text[lang];
  const res = await page.request.post(`${env('HM_LIVE_URL')}/login`, { form: { username: env('HM_LIVE_USER'), password: env('HM_LIVE_PASSWORD') } });
  expect(res.status()).toBe(200);
  await page.goto(`${env('HM_LIVE_URL')}${env('HM_LIVE_PATH')}#/settings/approvers`);
  const person = page.getByRole('article', { name: env('HM_LIVE_PERSON') });
  const device = person.locator('.device');
  await expect(device).toHaveCount(1);
  await expect(device.locator('.state')).toHaveCount(0);
  let reloads = 0;
  page.on('load', () => reloads++);

  // What the app sends when its device name changes; the page is not touched.
  const renamed = await fetch(env('HM_LIVE_WEBHOOK'), {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      type: 'update_registration',
      data: { app_version: '2026.9.0', device_name: `E2E Again ${lang}`, manufacturer: 'E2E', model: 'Test Phone', os_version: '16' },
    }),
  });
  expect(renamed.status).toBe(200);
  await expect(device).toHaveAccessibleDescription(t.changed, { timeout: 30_000 });
  await expect(device).toHaveAccessibleName(new RegExp(`^E2E Again ${lang}\\b`)); // and its owner
  await device.getByRole('button', { name: t.again }).click({ timeout: 30_000 });
  await expect(device.getByRole('button', { name: t.cancel })).toBeFocused();
  await expect(device).toContainText(`mobile_app_e2e_again_${lang}`);

  const answer = page.waitForResponse((r) => r.request().method() === 'PUT' && r.url().includes('/api/approvers/'));
  await device.getByRole('button', { name: t.again }).click();
  expect((await answer).status()).toBe(200);
  await expect(device).toHaveAttribute('data-service', `mobile_app_e2e_again_${lang}`);
  await expect(device.locator('.state')).toHaveCount(0);
  await expect(device).toHaveCount(1);
  expect(reloads).toBe(0);
});
