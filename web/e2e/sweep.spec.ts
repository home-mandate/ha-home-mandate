// SPDX-License-Identifier: AGPL-3.0-or-later

// Screen sweep (docs/TESTING.md section 3, "UI screen sweep"): every screen and state in light and dark,
// left-to-right and right-to-left, at 375 and 1280 px – in de, en and the pseudo-localized
// build. Each variant must show no clipped text and no WCAG 2.2 AA violation (axe); two
// variants are also walked through with the keyboard only.
import type { Page } from '@playwright/test';
import { expect, test } from './support.ts';
import { a11yProblems, applyVariant, focusProblems, label, overflowProblems, VARIANTS, type Variant } from './sweep.ts';

interface Screen {
  name: string;
  path: string;
  /** Options for the mock client (src/lib/api/mock.ts MockOptions), set before the page loads. */
  mock?: Record<string, unknown>;
  /** Runs after the page has loaded, e.g. to open a dialog or change the live state. */
  setup?: (page: Page) => Promise<void>;
}

const CLAUDE = encodeURIComponent('https://claude.ai/oauth/claude-code-client-metadata');

/** The US household of the mock (src/lib/api/fixtures.ts usHouseholdFixture): its week starts on Sunday. */
const US_HOUSEHOLD = {
  time_zone: 'America/New_York',
  language: 'en',
  unit_system: { temperature: '°F', length: 'mi', mass: 'lb', volume: 'gal', pressure: 'psi', wind_speed: 'mph' },
  country: 'US',
};

type Mock = { hmMock: { setEmergencyStop(a: boolean): Promise<void>; breakChain(n: number): void; setHaConnected(c: boolean): void } };

const SCREENS: Screen[] = [
  { name: 'overview', path: './' },
  { name: 'overview, empty household', path: './', mock: { empty: true } },
  {
    name: 'overview, every banner',
    path: './',
    mock: { eventsState: 'closed', ctAlarm: true },
    setup: async (page) => {
      await page.evaluate(async () => {
        const mock = (window as unknown as Mock).hmMock;
        await mock.setEmergencyStop(true);
        mock.breakChain(18342);
        mock.setHaConnected(false);
      });
      // Measure only once all five banners are there: emergency stop, broken chain, a
      // certificate not obtained by Home-Mandate, Home Assistant and the lost connection
      // (shown after 5 s).
      await expect(page.locator('.stack .banner')).toHaveCount(5, { timeout: 10_000 });
    },
  },
  {
    name: 'emergency stop sheet',
    path: './',
    setup: async (page) => {
      await page.locator('header button.estop').click();
      await expect(page.getByRole('alertdialog')).toBeVisible();
    },
  },
  { name: 'mandates', path: './#/mandates' },
  { name: 'mandate editor', path: './#/mandates/mandate-voice' },
  { name: 'mandate editor, long names', path: './#/mandates/mandate-long' },
  {
    name: 'mandate editor, a rule changed and not saved (issue #20)',
    path: './#/mandates/mandate-voice',
    setup: async (page) => {
      // No texts here: the pseudo build translates them. Rule 1 to "ask", then "Done".
      await page.locator('main ol > li .head .btn.text').first().click();
      await page.locator('main li.editing [role="radiogroup"]').first().getByRole('radio').nth(1).click();
      await page.locator('main li.editing .btn.primary').click();
      await expect(page.locator('main li p.unsaved')).toBeVisible();
      await expect(page.locator('section.savebar')).toBeVisible();
    },
  },
  {
    name: 'mandate editor, unsaved changes from earlier (issue #20)',
    path: './#/mandates/mandate-voice',
    setup: async (page) => {
      await page.locator('main .rate input[type="number"]').fill('20');
      await page.locator('main a[href="#/mandates"]').first().click();
      await page.locator('main a[href="#/mandates/mandate-voice"]').first().click();
      await expect(page.locator('main .banner.warning')).toBeVisible();
    },
  },
  { name: 'mandate versions', path: './#/mandates/mandate-voice/versions' },
  { name: 'templates', path: './#/templates' },
  { name: 'template editor, base template', path: './#/templates/hm-voice-cautious' },
  { name: 'template editor, own template', path: './#/templates/voice-assistant' },
  { name: 'template editor, new template', path: './#/templates/_new' },
  {
    name: 'template editor, unsaved changes (issue #20)',
    path: './#/templates/hm-voice-cautious',
    setup: async (page) => {
      await page.locator('main .rate input[type="number"]').fill('20');
      await expect(page.locator('section.savebar')).toBeVisible();
    },
  },
  {
    name: 'template saved, take the change over into mandates',
    path: './#/templates/voice-assistant',
    setup: async (page) => {
      // No texts here: the pseudo build translates them. The rate limit, Save, then the summary's confirmation.
      await page.locator('main .rate input[type="number"]').fill('20');
      await page.locator('main button.btn.primary').first().click();
      await page.getByRole('dialog').locator('button.btn.primary').click();
      await expect(page.getByRole('dialog').getByRole('checkbox').first()).toBeVisible();
    },
  },
  { name: 'audit log', path: './#/audit' },
  { name: 'audit entry', path: './#/audit/8' },
  { name: 'requests', path: './#/audit/requests' },
  { name: 'request page', path: './#/audit/requests/a1000000000000000000000000000001' },
  { name: 'request page, unavailable', path: './#/audit/requests/00000000000000000000000000000000' },
  { name: 'agents', path: './#/agents' },
  { name: 'agents, adding', path: './#/agents?add' },
  { name: 'agents, adding to an empty household', path: './#/agents?add', mock: { empty: true } },
  { name: 'agent detail', path: `./#/agents/id/${CLAUDE}` },
  { name: 'agent detail, revoked', path: './#/agents/id/pair%3Aold-bot' },
  {
    name: 'agent detail, revoked, removing (#21)',
    path: './#/agents/id/pair%3Aold-bot',
    setup: async (page) => {
      await page.locator('main .end button').click();
      await expect(page.getByRole('alertdialog').getByRole('checkbox')).toBeVisible();
    },
  },
  { name: 'agent detail, not signed in after an emergency stop (#22)', path: `./#/agents/id/${CLAUDE}`, mock: { afterStop: true } },
  {
    name: 'agent detail, revoke and remove (#21)',
    path: `./#/agents/id/${CLAUDE}`,
    setup: async (page) => {
      await page.locator('main .end button').click();
      await page.getByRole('alertdialog').getByRole('checkbox').check();
    },
  },
  {
    name: 'agents, removed shown (#21)',
    path: './#/agents',
    setup: async (page) => {
      await page.locator('main .tools button.btn').click();
      await page.getByRole('alertdialog').locator('button.btn.danger').click();
      await page.getByRole('switch').click();
      await expect(page.getByRole('switch')).toHaveAttribute('aria-checked', 'true');
    },
  },
  { name: 'agent detail, long name', path: './#/agents/id/pair%3Along' },
  { name: 'agent detail, bidi name', path: './#/agents/id/pair%3Abidi' },
  { name: 'pairing', path: './#/agents/pair' },
  {
    name: 'pairing, choosing the template',
    path: './#/agents/pair',
    setup: async (page) => {
      await page.getByRole('textbox').first().fill('bcdf ghjk');
      await page.keyboard.press('Enter');
      await expect(page.getByRole('heading', { level: 2 })).toBeFocused();
      await page.keyboard.press('Tab'); // "This isn't my agent"
      await page.keyboard.press('Tab'); // Continue
      await page.keyboard.press('Enter');
      await expect(page.getByRole('radio').first()).toBeVisible();
    },
  },
  {
    name: 'pairing, nobody can approve',
    path: './#/agents/pair',
    mock: { noApprovers: true },
    setup: async (page) => {
      await page.getByRole('textbox').first().fill('bcdf ghjk');
      await page.keyboard.press('Enter');
      await expect(page.getByRole('heading', { level: 2 })).toBeFocused();
      await page.keyboard.press('Tab'); // "This isn't my agent"
      await page.keyboard.press('Tab'); // Continue
      await page.keyboard.press('Enter');
      await page.locator('input[type="radio"][value="hm-voice-cautious"]').check();
      await expect(page.locator('a[href="#/settings/approvers"]')).toBeVisible();
    },
  },
  {
    name: 'pairing, reconnect after an emergency stop (#22)',
    path: './#/agents/pair',
    mock: { afterStop: true },
    setup: async (page) => {
      await page.getByRole('textbox').first().fill('bcdf ghjk');
      await page.keyboard.press('Enter');
      await expect(page.getByRole('heading', { level: 2 })).toBeFocused();
      await page.keyboard.press('Tab'); // "This isn't my agent"
      await page.keyboard.press('Tab'); // Continue
      await page.keyboard.press('Enter');
      await page.locator('.reconnect input[type="radio"]').first().check();
    },
  },
  { name: 'browser sign-in', path: './#/agents/browser' },
  { name: 'settings', path: './#/settings' },
  { name: 'settings, a certificate not obtained by Home-Mandate (#66)', path: './#/settings/ct', mock: { ctAlarm: true } },
  {
    name: 'settings, a certificate waiting for confirmation (#66)',
    path: './#/settings/ct',
    mock: { ctAlarm: true },
    setup: async (page) => {
      await page.locator('.cert button').first().click();
      await expect(page.locator('.cert .actions button')).toHaveCount(2);
    },
  },
  { name: 'settings, Home Assistant connection of a household in the US (#43)', path: './#/settings/ha', mock: { household: US_HOUSEHOLD } },
  { name: 'settings, phones in every state (#297)', path: './#/settings/approvers', mock: { phoneStates: true } },
  {
    name: 'settings, using a phone again and choosing another one (#297)',
    path: './#/settings/approvers',
    mock: { phoneStates: true },
    setup: async (page) => {
      await page.locator('[data-service="mobile_app_pixel_9"] .again').click();
      await page.locator('[data-service="mobile_app_pixel_7"] .other').click();
      await page.locator('[data-service="mobile_app_pixel_7"] select').selectOption('dev-iphone');
      await expect(page.locator('.device .choice .actions')).toHaveCount(2);
    },
  },
  {
    name: 'settings, phones while Home Assistant does not answer (#297)',
    path: './#/settings/approvers',
    mock: { phoneStates: true },
    setup: async (page) => {
      await page.locator('[data-service="mobile_app_pixel_7"] .other').click();
      await page.evaluate(() => (window as unknown as Mock).hmMock.setHaConnected(false));
      await expect(page.locator('.device .state')).toHaveCount(8);
    },
  },
  {
    name: 'mandate editor, a rule open in a household in the US (#43)',
    path: './#/mandates/mandate-voice',
    mock: { household: US_HOUSEHOLD },
    setup: async (page) => {
      await page.locator('main ol > li .head .btn.text').first().click();
      await expect(page.locator('main li.editing [role="group"][aria-describedby$="-days"]')).toBeVisible();
    },
  },
  { name: 'not found', path: './#/does-not-exist' },
  { name: 'no access', path: './', mock: { failures: { session: 'forbidden' } } },
  { name: 'start-up error', path: './', mock: { failures: { session: 'internal' } } },
];

/** The keyboard walk runs in two opposite variants to keep the sweep fast. */
const KEYBOARD: readonly Variant[] = [
  { theme: 'light', dir: 'ltr', width: 1280 },
  { theme: 'dark', dir: 'rtl', width: 375 },
];
const sameVariant = (a: Variant, b: Variant) => a.theme === b.theme && a.dir === b.dir && a.width === b.width;

async function open(page: Page, screen: Screen): Promise<void> {
  if (screen.mock) {
    await page.addInitScript((options) => {
      (window as unknown as { hmMockOptions: unknown }).hmMockOptions = options;
    }, screen.mock);
  }
  await page.goto(screen.path);
  await expect(page.locator('h1, h2').first()).toBeVisible();
  await expect(page.locator('[aria-busy="true"]')).toHaveCount(0);
  await screen.setup?.(page);
}

for (const screen of SCREENS) {
  test(`sweep: ${screen.name}`, async ({ page }) => {
    test.setTimeout(120_000);
    await open(page, screen);
    const problems: string[] = [];
    for (const variant of VARIANTS) {
      await applyVariant(page, variant);
      const found = [...(await overflowProblems(page)), ...(await a11yProblems(page))];
      if (KEYBOARD.some((k) => sameVariant(k, variant))) found.push(...(await focusProblems(page)));
      problems.push(...found.map((p) => `[${label(variant)}] ${p}`));
    }
    expect(problems).toEqual([]);
  });
}
