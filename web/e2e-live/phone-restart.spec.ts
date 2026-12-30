// SPDX-License-Identifier: AGPL-3.0-or-later

// Home Assistant restarts while the settings are open (gateway step 6c-2), against the real
// gateway and Home Assistant (docs/TESTING.md section 3): every device says that it cannot be
// checked and nothing can be chosen, and all comes back without a reload. e2e/phones_test.go
// sets up the person HM_LIVE_PERSON with a phone, and stops and starts Home Assistant when
// the test asks HM_LIVE_CONTROL to.
import { expect, test } from '../e2e/support.ts';

function env(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is not set; run through e2e/phones_test.go (make e2e-ui)`);
  return value;
}

const text = {
  de: { unknown: /^Home Assistant antwortet nicht oder startet noch\./, reach: 'Bekommt gerade keine Rückfragen: Geräte nicht prüfbar', device: 'Gerät', test: 'Test senden', sent: /^Testnachricht an .* gesendet\.$/ },
  en: { unknown: /^Home Assistant is not answering or is still starting\./, reach: 'Gets no requests right now: devices cannot be checked', device: 'Device', test: 'Send test', sent: /^Test notification sent to .*\.$/ },
};

async function homeAssistant(action: 'stop' | 'start') {
  const res = await fetch(`${env('HM_LIVE_CONTROL')}/${action}`, { method: 'POST' });
  expect(res.status, await res.text()).toBe(200);
}

test('the settings recover from a restart of Home Assistant', async ({ page, problems }, info) => {
  test.setTimeout(300_000); // Home Assistant starts in between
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

  // Once only: the gateway sends one test notification per person and minute.
  if (lang === 'de') {
    await person.getByRole('button', { name: t.test }).click();
    await expect(page.getByText(t.sent)).toBeVisible();
  }

  await homeAssistant('stop');
  await expect(device).toHaveAccessibleDescription(t.unknown, { timeout: 60_000 });
  await expect(person.getByText(t.reach)).toBeVisible();
  await expect(person.getByLabel(t.device, { exact: true })).toBeDisabled();

  await homeAssistant('start');
  await expect(device.locator('.state')).toHaveCount(0, { timeout: 120_000 });
  await expect(person.getByText(t.reach)).toHaveCount(0);
  await expect(person.getByLabel(t.device, { exact: true })).toBeEnabled();
  expect(reloads).toBe(0);
  // The browser logs each list the gateway could not give meanwhile; nothing else.
  expect(problems.splice(0).filter((p) => !p.includes('status of 503'))).toEqual([]);
});
