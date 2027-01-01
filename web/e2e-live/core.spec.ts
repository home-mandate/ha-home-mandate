// SPDX-License-Identifier: AGPL-3.0-or-later

// The UI in direct mode and the pairing page against the real gateway without Home Assistant
// (docs/TESTING.md section 3): a person signs in on the page of the house for tests, pairs an
// agent, approves what it asks for and stops all agents, and signs out. The spec plays the agent too: it asks
// for a pairing code and calls the MCP endpoint. Started by e2e/core/browser_test.go (make
// e2e-core with E2E_PLAYWRIGHT=1), which checks afterwards what the house was told to do.
// Every test fails on CSP violations, console errors and page errors (../e2e/support.ts).
import { readFileSync } from 'node:fs';
import type { Page } from '@playwright/test';
import { expect, test } from '../e2e/support.ts';

function env(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is not set; run through e2e/core (make e2e-core)`);
  return value;
}

const gateway = env('HM_LIVE_PUBLIC');
const device = env('HM_LIVE_DEVICE');
const template = env('HM_LIVE_TEMPLATE');
const client = 'browser-agent';

// Chromium accepts exactly the gateway's key of the test CA; Node's fetch trusts the CA through
// NODE_EXTRA_CA_CERTS.
test.use({ launchOptions: { args: [`--ignore-certificate-errors-spki-list=${env('HM_LIVE_SPKI')}`] } });
// The whole way of a person in one test: a sign-in counts against the gateway's limits.
test.setTimeout(90_000);

/** The texts of the UI and of the gateway's own pages, as a person reads them. */
function catalog(path: string): Record<string, string> {
  return JSON.parse(readFileSync(new URL(path, import.meta.url), 'utf8'));
}

function texts(lang: string) {
  const ui = catalog(`../messages/${lang}.json`);
  const pages = catalog(`../../internal/i18n/messages/${lang}.json`);
  const of = (from: Record<string, string>) => (key: string): string => {
    const text = from[key];
    if (text === undefined) throw new Error(`no message ${key}`);
    return text;
  };
  return { ui: of(ui), page: of(pages) };
}

/** signInAtTheHouse signs in on the page the gateway sent the browser to. */
async function signInAtTheHouse(page: Page): Promise<void> {
  await expect(page.getByRole('heading', { name: 'Sign in to the house' })).toBeVisible();
  await page.getByLabel('User name').fill(env('HM_LIVE_USER'));
  await page.getByLabel('Password').fill(env('HM_LIVE_PASSWORD'));
  await page.getByRole('button', { name: 'Sign in' }).click();
}

async function post(path: string, form: Record<string, string>): Promise<Record<string, string>> {
  const res = await fetch(`${gateway}${path}`, { method: 'POST', body: new URLSearchParams(form) });
  return { ...((await res.json()) as Record<string, string>), status: String(res.status) };
}

/** An agent that waits to be paired. */
async function requestPairing(): Promise<{ deviceCode: string; userCode: string }> {
  const started = await post('/oauth/device_authorization', { client_id: client });
  expect(started['status'], `device authorization: ${started['error']}`).toBe('200');
  return { deviceCode: started['device_code'] ?? '', userCode: started['user_code'] ?? '' };
}

/** tokenOf is the access token of an agent that was admitted. */
async function tokenOf(deviceCode: string): Promise<string> {
  const answer = await post('/oauth/token', {
    grant_type: 'urn:ietf:params:oauth:grant-type:device_code',
    device_code: deviceCode,
    client_id: client,
  });
  expect(answer['status'], `token request: ${answer['error']}`).toBe('200');
  return answer['access_token'] ?? '';
}

type Result = { isError?: boolean; content?: { text?: string }[]; structuredContent?: Record<string, unknown> };

/** call calls a tool as the agent with the token. */
async function call(token: string, name: string, args: Record<string, unknown>): Promise<{ error: string; out: Record<string, unknown> }> {
  const res = await fetch(`${gateway}/mcp`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream', Authorization: `Bearer ${token}` },
    body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name, arguments: args } }),
  });
  expect(res.status).toBe(200);
  const result = ((await res.json()) as { result: Result }).result;
  return { error: result.isError ? (result.content?.[0]?.text ?? 'error') : '', out: result.structuredContent ?? {} };
}

test('a person signs in, pairs an agent, approves its request, stops all agents and signs out', async ({ page, problems }, info) => {
  const t = texts(info.project.name).ui;
  const name = `Browser agent ${info.project.name}`;
  let token = '';

  await test.step('sign-in', async () => {
    await page.goto(`${gateway}/ui/`);
    await expect(page.locator('html')).toHaveAttribute('lang', info.project.name);
    await page.getByRole('link', { name: t('signin_action') }).click();
    await signInAtTheHouse(page);
    await expect(page).toHaveURL(`${gateway}/ui/`);
    await expect(page.getByRole('button', { name: t('estop_button'), exact: true })).toBeVisible();
    // Before the sign-in the UI asks who is signed in: nobody, which Chromium reports.
    const expected = problems.filter((p) => p.startsWith('Failed to load resource: the server responded with a status of 401 '));
    expect(problems).toEqual(expected);
    problems.length = 0;
  });

  await test.step('pairing', async () => {
    const pairing = await requestPairing();
    await page.goto(`${gateway}/ui/#/agents/pair`);
    await page.getByLabel(t('pair_code_label')).fill(pairing.userCode.toLowerCase());
    await page.getByRole('button', { name: t('pair_code_submit') }).click();
    await page.getByRole('button', { name: t('common_continue') }).click();
    await page.getByLabel(t('agents_col_name')).fill(name);
    await page.getByRole('radio', { name: new RegExp(template) }).check();
    await page.getByRole('button', { name: t('pair_confirm') }).click();
    await expect(page.getByRole('heading', { name: new RegExp(name) })).toBeVisible();
    token = await tokenOf(pairing.deviceCode);
  });

  const state = async () => String((await call(token, 'get_state', { entity_id: device })).out['state']);
  const toggle = async () => ({ entity_id: device, action: (await state()) === 'on' ? 'turn_off' : 'turn_on' });

  await test.step('approving', async () => {
    await page.goto(`${gateway}/ui/#/audit/requests`);
    const pending = page.getByRole('region', { name: new RegExp(`^${t('requests_tab_open')}`) });
    await expect(pending).toBeVisible();
    const before = await state();
    // The page is open already: the request comes over the event stream.
    const asked = call(token, 'perform_action', await toggle());
    const card = pending.getByRole('article').filter({ hasText: name });
    await card.getByRole('button', { name: t('request_approve'), exact: true }).click();
    expect(await state()).toBe(before);
    await card.getByRole('button', { name: t('request_approve_confirm_btn') }).click();
    let answer = await asked;
    // Slower than HM_APPROVAL_WAIT: the agent asks for the end of the request, which waits.
    if (answer.out['status'] === 'pending') answer = await call(token, 'approval_status', { approval_id: answer.out['approval_id'] });
    expect(answer).toMatchObject({ error: '', out: { status: 'executed' } });
    await expect.poll(state).not.toBe(before);
    await expect(card).toHaveCount(0);
  });

  await test.step('emergency stop', async () => {
    await page.getByRole('button', { name: t('estop_button'), exact: true }).click();
    await page.getByRole('alertdialog', { name: t('estop_sheet_title') }).getByRole('button', { name: t('estop_confirm') }).click();
    await expect(page.getByRole('button', { name: t('estop_button_active') })).toBeVisible();
    expect((await call(token, 'perform_action', { entity_id: device, action: 'turn_on' })).error).toBe('denied: emergency_stop');

    await page.goto(`${gateway}/ui/#/settings/estop`);
    const estop = page.getByRole('region', { name: t('set_estop') });
    await estop.getByRole('button', { name: t('set_estop_lift') }).click();
    await estop.getByRole('button', { name: t('set_estop_lift_confirm'), exact: true }).click();
    await expect(estop.getByRole('button', { name: t('set_estop_trigger') })).toBeVisible();
    expect((await call(token, 'get_state', { entity_id: device })).error).toBe('');
  });

  await test.step('sign-out', async () => {
    await page.getByRole('button', { name: t('signout_button'), exact: true }).click();
    await expect(page.getByRole('link', { name: t('signin_action') })).toBeVisible();
    await page.goto(`${gateway}/ui/`);
    await expect(page.getByRole('link', { name: t('signin_action') })).toBeVisible();
    // Nobody is signed in any more, which Chromium reports as at the start.
    expect((await page.request.get(`${gateway}/ui/api/session`)).status()).toBe(401);
    const expected = problems.filter((p) => p.startsWith('Failed to load resource: the server responded with a status of 401 '));
    expect(problems).toEqual(expected);
    problems.length = 0;
  });
});

test('an agent is paired on the page of the authorization server', async ({ page }, info) => {
  const t = texts(info.project.name).page;
  const name = `Page agent ${info.project.name}`;
  const pairing = await requestPairing();
  await page.goto(`${gateway}/pair`);
  await signInAtTheHouse(page);
  await expect(page.getByRole('heading', { level: 1, name: t('page_pair_title') })).toBeVisible();
  await page.getByLabel(t('page_pair_code')).fill(pairing.userCode.replace('-', '').toLowerCase());
  await page.getByRole('button', { name: t('page_pair_submit') }).click();
  await expect(page.getByRole('heading', { level: 1, name: t('page_consent_title') })).toBeVisible();
  await page.locator('label', { hasText: template }).click();
  await page.getByLabel(t('page_consent_name')).fill(name);
  await page.getByRole('button', { name: t('page_consent_approve') }).click();
  await expect(page.getByText(t('page_admitted'))).toBeVisible();
  const token = await tokenOf(pairing.deviceCode);
  expect((await call(token, 'get_state', { entity_id: device })).error).toBe('');
});
