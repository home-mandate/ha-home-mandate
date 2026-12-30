// SPDX-License-Identifier: AGPL-3.0-or-later

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { NOW, sessionFixture, usHouseholdFixture } from '../api/fixtures.ts';
import { ApiError } from '../api/client.ts';
import { createMockClient, type MockClient, type MockOptions, MOCK_APPROVERS_VERSION } from '../api/mock.ts';
import { BrowserNotifier, type NotifyEnv } from '../app/notifier.svelte.ts';
import { AppState } from '../app/state.svelte.ts';
import type { SettingsSection } from '../router.ts';
import { setLocale } from '../paraglide/runtime.js';
import Settings from './Settings.svelte';
import { toasts } from '../ui/toasts.ts';

beforeEach(() => setLocale('en', { reload: false }));
afterEach(() => {
  cleanup();
  document.body.replaceChildren();
  vi.useRealTimers();
});

interface Options {
  section?: SettingsSection | null;
  prepare?: (api: MockClient) => Promise<void> | void;
  notify?: NotifyEnv;
  options?: MockOptions;
}

async function start({ section = null, prepare, notify = { hidden: () => true }, options = {} }: Options = {}) {
  const api = createMockClient({ now: () => new Date(NOW), ...options });
  await prepare?.(api);
  const app = new AppState(api, () => Date.parse(NOW));
  await app.start();
  const onestop = vi.fn();
  const reload = vi.fn();
  const memory = new Map<string, string>();
  const storage = { getItem: (k: string) => memory.get(k) ?? null, setItem: (k: string, v: string) => void memory.set(k, v), removeItem: (k: string) => void memory.delete(k) };
  const notifier = new BrowserNotifier(notify);
  const view = render(Settings, { app, notifier, section, onestop, storage, reload });
  return { api, app, onestop, reload, notifier, view };
}

const region = (name: string) => screen.getByRole('region', { name });
/** The accessible description of an element: the texts its aria-describedby points to, in order. */
const description = (el: Element) =>
  (el.getAttribute('aria-describedby') ?? '')
    .split(/\s+/)
    .filter(Boolean)
    .map((id) => document.getElementById(id)?.textContent?.trim() ?? '')
    .join(' ');
const card = async (name: string) => within(await screen.findByRole('region', { name: 'Approvers' })).findByRole('article', { name });

describe('Settings: frame', () => {
  it('lists the sections and moves the focus to the one in the URL', async () => {
    await start({ section: 'mcp' });
    const nav = screen.getByRole('navigation', { name: 'Settings sections' });
    expect(within(nav).getAllByRole('link').map((a) => a.getAttribute('href'))).toEqual([
      '#/settings/approvers',
      '#/settings/critical',
      '#/settings/defaults',
      '#/settings/ha',
      '#/settings/mcp',
      '#/settings/ct',
      '#/settings/retention',
      '#/settings/estop',
      '#/settings/about',
    ]);
    expect(within(nav).getByRole('link', { name: 'MCP endpoint' }).getAttribute('aria-current')).toBe('location');
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('heading', { level: 2, name: 'MCP endpoint' })));
  });

  it('marks in the index the section that is scrolled into view (review 5e)', async () => {
    let report: ((entries: { target: Element; isIntersecting: boolean }[]) => void) | null = null;
    vi.stubGlobal(
      'IntersectionObserver',
      class {
        constructor(cb: typeof report) {
          report = cb;
        }
        observe() {}
        disconnect() {}
      },
    );
    await start({ section: 'approvers' });
    const nav = screen.getByRole('navigation', { name: 'Settings sections' });
    const current = () => within(nav).getAllByRole('link').filter((l) => l.getAttribute('aria-current') === 'location').map((l) => l.textContent);
    expect(current()).toEqual(['Approvers']);
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('heading', { level: 2, name: 'Approvers' })));
    await fireEvent.wheel(window); // the person scrolls
    const ha = screen.getByRole('heading', { level: 2, name: 'Home Assistant connection' }).parentElement as Element;
    report!([{ target: ha, isIntersecting: true }]);
    await waitFor(() => expect(current()).toEqual(['Home Assistant connection']));
    vi.unstubAllGlobals();
  });

  it('keeps the chosen section marked until the person scrolls (review M1)', async () => {
    let report: ((entries: { target: Element; isIntersecting: boolean }[]) => void) | null = null;
    vi.stubGlobal(
      'IntersectionObserver',
      class {
        constructor(cb: typeof report) {
          report = cb;
        }
        observe() {}
        disconnect() {}
      },
    );
    await start({ section: 'about' });
    const nav = screen.getByRole('navigation', { name: 'Settings sections' });
    const current = () => within(nav).getAllByRole('link').filter((l) => l.getAttribute('aria-current') === 'location').map((l) => l.textContent);
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('heading', { level: 2, name: 'About' })));
    const ha = screen.getByRole('heading', { level: 2, name: 'Home Assistant connection' }).parentElement as Element;
    report!([{ target: ha, isIntersecting: true }]);
    await new Promise((r) => setTimeout(r, 20));
    expect(current()).toEqual(['About']);
    await fireEvent.wheel(window);
    await waitFor(() => expect(current()).toEqual(['Home Assistant connection']));
    vi.unstubAllGlobals();
  });
});

describe('Settings: approvers', () => {
  it('shows each person with devices, reach and the UI channel', async () => {
    await start();
    const markus = await card('Markus');
    expect(within(markus).getByText('Gets normal and critical requests')).toBeTruthy();
    expect(within(markus).getByRole('group', { name: 'Pixel 9' })).toBeTruthy();
    expect(within(markus).getByText('mobile_app_pixel_9')).toBeTruthy();
    expect(within(markus).getByRole('switch', { name: 'Critical requests too' }).getAttribute('aria-checked')).toBe('true');
    expect(within(markus).getByRole('switch', { name: 'Answer in Home-Mandate' }).getAttribute('aria-checked')).toBe('true');
    expect(screen.getByText('Normal and critical requests reach someone.')).toBeTruthy();
  });

  it('explains critical requests per device once, under the heading, and describes each device switch with it (issue #39)', async () => {
    await start();
    const markus = await card('Markus');
    const sentence =
      'Only iPhone and iPad ask for Face ID or the passcode before Allow takes effect. On Android and computers, anyone holding the device can approve – for example unlocking the front door. Leave this off there.';
    await fireEvent.change(within(markus).getByLabelText('Device'), { target: { value: 'mobile_app_macbook' } });
    await fireEvent.click(within(markus).getByRole('button', { name: 'Add device' }));
    const mac = await within(markus).findByRole('group', { name: 'MacBook Pro' });
    const pixel = within(markus).getByRole('group', { name: 'Pixel 9' });
    expect(description(within(pixel).getByRole('switch', { name: 'Critical requests too' }))).toBe(sentence);
    expect(description(within(mac).getByRole('switch', { name: 'Critical requests too' }))).toBe(sentence);
    // Shown once, before the list of devices; the old note at the end of the section is gone.
    const shown = within(markus).getByText(sentence);
    expect(shown.compareDocumentPosition(within(markus).getAllByRole('list')[0]!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(within(markus).queryByText(/Leave this off for computers and Android/)).toBeNull();
    // The other switches keep their own description only.
    expect(description(within(markus).getByRole('switch', { name: 'Answer in Home-Mandate' }))).not.toContain('Face ID');
  });

  it('asks before critical requests would reach nobody, then saves and shows the new reach', async () => {
    const { api } = await start();
    const markus = await card('Markus');
    const put = vi.spyOn(api, 'putApprover');
    const toggle = within(markus).getByRole('switch', { name: 'Critical requests too' });
    await fireEvent.click(toggle);
    const confirm = within(markus).getByRole('group', { name: /critical requests reach nobody/ });
    expect(document.activeElement).toBe(within(confirm).getByRole('button', { name: 'Cancel' }));
    expect(put).not.toHaveBeenCalled();
    await fireEvent.click(within(confirm).getByRole('button', { name: 'Change anyway' }));
    await waitFor(() => expect(put).toHaveBeenCalledWith('u-admin', expect.objectContaining({ devices: [{ service: 'mobile_app_pixel_9', critical: false }] }), MOCK_APPROVERS_VERSION));
    await waitFor(() => expect(within(markus).getByText('Gets normal requests only')).toBeTruthy());
    expect(screen.getByText('Critical requests reach nobody and are declined.')).toBeTruthy();
    expect(screen.getByText(/^.?Markus.?: saved\.$/)).toBeTruthy();
  });

  it('returns the focus to the switch when the confirmation is cancelled', async () => {
    await start();
    const markus = await card('Markus');
    const toggle = within(markus).getByRole('switch', { name: 'Critical requests too' });
    toggle.focus();
    await fireEvent.click(toggle);
    await fireEvent.click(within(markus).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(document.activeElement).toBe(toggle));
    expect(toggle.getAttribute('aria-checked')).toBe('true');
  });

  it('asks before critical requests go to the UI or to a device without the suggestion', async () => {
    const { api } = await start();
    const markus = await card('Markus');
    await fireEvent.click(within(markus).getByRole('switch', { name: 'Critical requests in Home-Mandate too' }));
    expect(within(markus).getByRole('group', { name: /A computer doesn’t ask for unlocking/ })).toBeTruthy();
    await fireEvent.click(within(markus).getByRole('button', { name: 'Switch on' }));
    await waitFor(async () => expect((await api.approvers()).approvers[0]?.ui_critical).toBe(true));

    await fireEvent.change(within(markus).getByLabelText('Device'), { target: { value: 'mobile_app_macbook' } });
    await fireEvent.click(within(markus).getByRole('button', { name: 'Add device' }));
    const mac = await within(markus).findByRole('group', { name: 'MacBook Pro' });
    // Decision S11: the Mac starts without critical requests.
    expect(within(mac).getByRole('switch').getAttribute('aria-checked')).toBe('false');
    await fireEvent.click(within(mac).getByRole('switch'));
    expect(within(markus).getByRole('group', { name: /^.?MacBook Pro.? doesn’t ask for unlocking before Allow takes effect\. Whoever holds it can approve critical requests\. Switch on anyway\?$/ })).toBeTruthy();
  });

  it('keeps a switch as the server has it when a save fails', async () => {
    const { api } = await start();
    const markus = await card('Markus');
    api.putApprover = async () => Promise.reject(new ApiError('unavailable', 0));
    const ui = within(markus).getByRole('switch', { name: 'Answer in Home-Mandate' });
    await fireEvent.click(ui);
    await waitFor(() => expect(within(markus).getByRole('alert').textContent).toContain('wasn’t saved'));
    expect(ui.getAttribute('aria-checked')).toBe('true');
  });

  it('says when another administrator changed the approvers first and shows their state', async () => {
    const { api } = await start();
    const markus = await card('Markus');
    // Another administrator saves just before this page's change arrives.
    const put = api.putApprover.bind(api);
    api.putApprover = async (userId, update, baseVersion) => {
      await put('u-admin', { devices: [{ service: 'mobile_app_pixel_9', critical: true }], ui: true, ui_critical: true, language: 'de' }, baseVersion);
      api.putApprover = put;
      return put(userId, update, baseVersion);
    };
    await fireEvent.click(within(markus).getByRole('switch', { name: 'Answer in Home-Mandate' }));
    await waitFor(() => expect(within(markus).getByRole('alert').textContent).toContain('changed'));
    await waitFor(() => expect((within(markus).getByLabelText('Notification language') as HTMLSelectElement).value).toBe('de'));
    expect((await api.approvers()).approvers[0]).toMatchObject({ ui: true, language: 'de' });
  });

  it('runs quick changes one after another, each on the latest state', async () => {
    const { api } = await start();
    const markus = await card('Markus');
    await fireEvent.change(within(markus).getByLabelText('Notification language'), { target: { value: 'de' } });
    await fireEvent.click(within(markus).getByRole('switch', { name: 'Answer in Home-Mandate' }));
    await waitFor(async () => expect((await api.approvers()).approvers[0]).toMatchObject({ language: 'de', ui: false }));
  });

  it('adds a person with their own device preselected, critical as suggested', async () => {
    const { api } = await start();
    await card('Markus');
    await fireEvent.change(screen.getByLabelText('Person from Home Assistant'), { target: { value: 'u-partner' } });
    const device = screen.getAllByLabelText('Device').at(-1) as HTMLSelectElement;
    expect(device.value).toBe('mobile_app_iphone'); // Alex's own phone, not Markus's
    expect([...device.options].find((o) => o.value === 'mobile_app_pixel_9')?.textContent).toContain('Device of');
    await fireEvent.click(screen.getByRole('button', { name: 'Add person' }));
    const alex = await card('Alex');
    expect((await api.approvers()).approvers.find((a) => a.user_id === 'u-partner')?.devices).toMatchObject([{ service: 'mobile_app_iphone', critical: true }]);
    expect(within(alex).getByRole('switch', { name: 'Answer in Home-Mandate' }).getAttribute('aria-disabled')).toBe('true');
    expect(alex.textContent).toContain('Only for people with admin rights in Home Assistant.');
    expect(screen.getByText('Everyone from Home Assistant is already listed.')).toBeTruthy();
  });

  it('preselects nobody, so that the row to add a person cannot pass for an approver (#38)', async () => {
    await start();
    await card('Markus');
    const person = screen.getByLabelText('Person from Home Assistant') as HTMLSelectElement;
    expect(person.value).toBe('');
    expect(person.options[0]?.textContent).toBe('Choose a person …');
    expect(screen.getByRole('button', { name: 'Add person' }).getAttribute('aria-disabled')).toBe('true');
    expect(within(region('Approvers')).getAllByLabelText('Device')).toHaveLength(1); // Markus's card only
  });

  it('says that a person without an administrator role cannot be added when no phone exists', async () => {
    await start({ options: { noDevices: true } });
    await card('Markus');
    await fireEvent.change(screen.getByLabelText('Person from Home Assistant'), { target: { value: 'u-partner' } });
    expect(await screen.findByText('No phone with the Home Assistant app. Can’t receive approvals.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Add person' })).toBeNull();
  });

  it('says that there are no approvers yet and offers the signed-in administrator first (#38)', async () => {
    await start({
      prepare: async (api) => {
        const list = await api.approvers();
        await api.deleteApprover('u-admin', list.version);
      },
    });
    await waitFor(() => expect(screen.getByText('No approvers yet.')).toBeTruthy());
    const person = screen.getByLabelText('Person from Home Assistant') as HTMLSelectElement;
    expect(person.value).toBe('');
    expect(person.options[1]?.value).toBe('u-admin');
  });

  it('says when adding a person fails and keeps the choice', async () => {
    await start({ prepare: (api) => void (api.putApprover = async () => Promise.reject(new ApiError('invalid_input', 400, '/devices'))) });
    await card('Markus');
    await fireEvent.change(screen.getByLabelText('Person from Home Assistant'), { target: { value: 'u-partner' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Add person' }));
    await waitFor(() => expect(within(region('Approvers')).getAllByRole('alert').some((a) => a.textContent?.includes('Check the devices'))).toBe(true));
    expect((screen.getByLabelText('Person from Home Assistant') as HTMLSelectElement).value).toBe('u-partner');
  });

  it('says why a save was refused and shows the server state again', async () => {
    await start({ prepare: (api) => void api.putApprover('u-admin', { devices: [{ service: 'mobile_app_pixel_9', critical: true }], ui: false, ui_critical: false, language: null }, MOCK_APPROVERS_VERSION) });
    const markus = await card('Markus');
    await fireEvent.click(within(markus).getByRole('button', { name: /Remove .Pixel 9./ }));
    // Markus is the only one for critical requests: removing the device asks first (decision S10).
    await fireEvent.click(within(markus).getByRole('button', { name: 'Change anyway' }));
    await waitFor(() => expect(within(markus).getByRole('alert').textContent).toContain('Check the devices'));
    expect(within(markus).getByRole('group', { name: 'Pixel 9' })).toBeTruthy();
  });

  it('shows reach only in an open Home-Mandate as such', async () => {
    await start({ prepare: (api) => void api.putApprover('u-admin', { devices: [], ui: true, ui_critical: true, language: null }, MOCK_APPROVERS_VERSION) });
    const markus = await card('Markus');
    expect(within(markus).getByText('Gets requests only while Home-Mandate is open')).toBeTruthy();
    expect(screen.getByText(/Requests reach nobody by push/)).toBeTruthy();
  });

  // Every combination the gateway gives (TestReachByOfCriticalNeverExceedsNormal); unknown: a
  // device could not be checked, so nothing is sent to it now.
  it.each([
    ['push', 'push', 'Gets normal and critical requests', 'Normal and critical requests reach someone.'],
    ['push', 'ui', 'Gets requests on a device, critical ones only while Home-Mandate is open', /^Critical requests reach nobody by push/],
    ['push', 'none', 'Gets normal requests only', 'Critical requests reach nobody and are declined.'],
    ['push', 'unknown', 'Gets normal requests only', 'Critical requests reach nobody and are declined.'],
    ['ui', 'ui', 'Gets requests only while Home-Mandate is open', /^Requests reach nobody by push/],
    ['ui', 'none', 'Gets normal requests only, and only while Home-Mandate is open', /^Requests reach nobody by push/],
    ['ui', 'unknown', 'Gets normal requests only, and only while Home-Mandate is open', /^Requests reach nobody by push/],
    ['none', 'none', 'Gets no requests', 'At least one person must receive approvals.'],
    ['unknown', 'none', 'Gets no requests right now: devices cannot be checked', 'At least one person must receive approvals.'],
    ['unknown', 'unknown', 'Gets no requests right now: devices cannot be checked', 'At least one person must receive approvals.'],
  ] as const)('says how requests reach a person: normal %s, critical %s', async (normal, critical, pill, overall) => {
    await start({
      prepare: (api) => {
        const approvers = api.approvers.bind(api);
        api.approvers = async () => {
          const list = await approvers();
          return { ...list, approvers: list.approvers.filter((a) => a.user_id === 'u-admin').map((a) => ({ ...a, reach: { normal, critical } })) };
        };
      },
    });
    expect(within(await card('Markus')).getByText(pill)).toBeTruthy();
    expect(screen.getByText(overall)).toBeTruthy();
  });

  it('keeps the focus in the card after removing a device (review a11y L5)', async () => {
    await start();
    const markus = await card('Markus');
    await fireEvent.click(within(markus).getByRole('button', { name: /^Remove .?Pixel 9.?$/ }));
    // Without the phone, critical requests would reach nobody: the card asks first.
    await fireEvent.click(await within(markus).findByRole('button', { name: 'Change anyway' }));
    await waitFor(() => expect(within(markus).queryByText('mobile_app_pixel_9')).toBeNull());
    await waitFor(() => expect(markus.contains(document.activeElement)).toBe(true));
    expect(document.activeElement?.matches('button, select')).toBe(true);
  });

  it('asks inline before removing the last person who gets requests', async () => {
    const { api } = await start();
    const markus = await card('Markus');
    await fireEvent.click(within(markus).getByRole('button', { name: /Remove .Markus./ }));
    const group = within(markus).getByRole('group', { name: /only person for approvals/ });
    expect(document.activeElement).toBe(within(group).getByRole('button', { name: 'Cancel' }));
    const remove = vi.spyOn(api, 'deleteApprover');
    await fireEvent.click(within(group).getByRole('button', { name: 'Remove anyway' }));
    await waitFor(() => expect(remove).toHaveBeenCalledWith('u-admin', MOCK_APPROVERS_VERSION));
    expect(await screen.findByText('At least one person must receive approvals.')).toBeTruthy();
    await waitFor(() => expect(document.activeElement).toBe(screen.getByLabelText('Person from Home Assistant')));
  });

  it('sends a test notification once while one is on its way', async () => {
    let done: () => void = () => {};
    const { api } = await start({ prepare: (api) => void (api.testApprover = () => new Promise((resolve) => (done = () => resolve({ devices: [] })))) });
    const test = vi.spyOn(api, 'testApprover');
    const button = within(await card('Markus')).getByRole('button', { name: 'Send test' });
    await fireEvent.click(button);
    await fireEvent.click(button);
    expect(test).toHaveBeenCalledTimes(1);
    expect(test).toHaveBeenCalledWith('u-admin');
    done();
  });

  it('switches the neutral note in the bell', async () => {
    const { api } = await start();
    const bell = await screen.findByRole('switch', { name: 'Also in Home Assistant’s notification bell' });
    await waitFor(() => expect(bell.getAttribute('aria-disabled')).toBeNull());
    await fireEvent.click(bell);
    await waitFor(async () => expect((await api.settings()).bell).toBe(true));
    await waitFor(() => expect(bell.getAttribute('aria-checked')).toBe('true'));
  });

  it('offers browser notifications to the signed-in approver who answers in the UI', async () => {
    const requestPermission = vi.fn(async () => 'granted' as NotificationPermission);
    const Notification = Object.assign(function () {}, { permission: 'default', requestPermission }) as unknown as typeof globalThis.Notification;
    const { notifier } = await start({ notify: { Notification, hidden: () => true } });
    await card('Markus');
    await fireEvent.click(screen.getByRole('button', { name: 'Allow notifications' }));
    await waitFor(() => expect(notifier.state).toBe('on'));
    expect(requestPermission).toHaveBeenCalled();
    expect(screen.getByText('Switched on in this browser.')).toBeTruthy();
  });
});

describe('Settings: critical devices', () => {
  const critical = () => region('Critical devices');
  const toggle = (name: string) => within(critical()).getByRole('switch', { name });

  it('lists the marked devices and the suggestions; marking one keeps the focus on its switch', async () => {
    const { api } = await start({ section: 'critical' });
    await waitFor(() => expect(toggle('Kellertür-Summer').getAttribute('aria-checked')).toBe('true'));
    expect(within(critical()).getByText('switch.cellar_door · Flur')).toBeTruthy();
    const gate = toggle('Gartentor-Öffner');
    expect(gate.getAttribute('aria-checked')).toBe('false');
    const put = vi.spyOn(api, 'putDeviceCritical');
    gate.focus();
    await fireEvent.click(gate);
    expect(put).toHaveBeenCalledWith('switch.garden_gate', true);
    await waitFor(() => expect(toggle('Gartentor-Öffner').getAttribute('aria-checked')).toBe('true'));
    // Now in the marked list, no longer a suggestion; the focus moved with it.
    expect(within(critical()).queryByRole('heading', { name: 'Suggestions' })).toBeNull();
    await waitFor(() => expect(document.activeElement).toBe(toggle('Gartentor-Öffner')));
    expect(within(critical()).getByRole('status').textContent).toMatch(/Gartentor-Öffner.? is now critical\./);
  });

  it('asks before removing a mark; cancelling keeps it and returns the focus', async () => {
    const { api } = await start({ section: 'critical' });
    const put = vi.spyOn(api, 'putDeviceCritical');
    await waitFor(() => expect(toggle('Kellertür-Summer').getAttribute('aria-checked')).toBe('true'));
    const cellar = toggle('Kellertür-Summer');
    cellar.focus();
    await fireEvent.click(cellar);
    const confirm = within(critical()).getByRole('group', { name: /Remove the mark from .?Kellertür-Summer/ });
    expect(document.activeElement).toBe(within(confirm).getByRole('button', { name: 'Cancel' }));
    await fireEvent.click(within(confirm).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(document.activeElement).toBe(cellar));
    expect(put).not.toHaveBeenCalled();
    await fireEvent.click(cellar);
    await fireEvent.click(within(critical()).getByRole('button', { name: 'Remove mark' }));
    await waitFor(() => expect(put).toHaveBeenCalledWith('switch.cellar_door', false));
    await waitFor(() => expect(within(critical()).getByText('No device marked yet.')).toBeTruthy());
    // The device left every list: the focus goes to the heading of the marked devices.
    await waitFor(() => expect(document.activeElement).toBe(within(critical()).getByRole('heading', { name: 'Marked' })));
  });

  it('drops the confirmation when the mark is removed elsewhere meanwhile', async () => {
    const { api } = await start({ section: 'critical' });
    await waitFor(() => expect(toggle('Kellertür-Summer')).toBeTruthy());
    await fireEvent.click(toggle('Kellertür-Summer'));
    expect(within(critical()).getByRole('button', { name: 'Remove mark' })).toBeTruthy();
    await api.putDeviceCritical('switch.cellar_door', false);
    await waitFor(() => expect(within(critical()).queryByRole('button', { name: 'Remove mark' })).toBeNull());
  });

  it('finds any other device that can do more than read, by name, entity ID or area', async () => {
    await start({ section: 'critical' });
    const search = await within(critical()).findByRole('searchbox', { name: 'Find another device' });
    await fireEvent.input(search, { target: { value: 'wohnzimmer' } });
    expect(within(critical()).getAllByRole('switch')).toHaveLength(5); // marked, suggested, three in the living room
    for (const name of ['Heizung', 'Lautsprecher', 'Wohnzimmerlicht']) expect(toggle(name).getAttribute('aria-checked')).toBe('false');
    await fireEvent.input(search, { target: { value: 'außentemperatur' } });
    expect(within(critical()).getByText('No matching device that can be marked.')).toBeTruthy();
  });

  it('says when the device no longer exists and shows the server state', async () => {
    const { api } = await start({ section: 'critical' });
    vi.spyOn(api, 'putDeviceCritical').mockRejectedValueOnce(new ApiError('not_found', 404));
    await waitFor(() => expect(toggle('Gartentor-Öffner')).toBeTruthy());
    await fireEvent.click(toggle('Gartentor-Öffner'));
    await waitFor(() => expect(within(critical()).getByRole('alert').textContent).toMatch(/Gartentor-Öffner.? no longer exists in Home Assistant\./));
    expect(toggle('Gartentor-Öffner').getAttribute('aria-checked')).toBe('false');
  });

  it('shows a default approval timeout above the installation limit as capped', async () => {
    const { api } = await start();
    await screen.findByLabelText('Default rate limit');
    await api.putSettings({ approval_timeout: 'PT10M', max_actions_per_hour: 60, bell: false });
    const defaults = region('Defaults');
    expect(await within(defaults).findByText('Capped: this installation waits at most 2 minutes. After that, the request counts as declined.')).toBeTruthy();
    expect(within(defaults).getByRole('spinbutton', { name: 'Approval timeout' }).getAttribute('max')).toBe('2');
  });

  it('follows a change made elsewhere', async () => {
    const { api } = await start({ section: 'critical' });
    await waitFor(() => expect(toggle('Gartentor-Öffner').getAttribute('aria-checked')).toBe('false'));
    await api.putDeviceCritical('switch.garden_gate', true);
    await waitFor(() => expect(toggle('Gartentor-Öffner').getAttribute('aria-checked')).toBe('true'));
  });

  it('offers a retry when the devices cannot be loaded', async () => {
    await start({ section: 'critical', prepare: (api) => void vi.spyOn(api, 'devices').mockRejectedValueOnce(new ApiError('unavailable', 0)) });
    expect(await within(critical()).findByText('Devices not loaded')).toBeTruthy();
    await fireEvent.click(within(critical()).getByRole('button', { name: /retry|try again/i }));
    await waitFor(() => expect(toggle('Kellertür-Summer')).toBeTruthy());
  });
});

describe('Settings: defaults', () => {
  it('saves valid changes after a pause and refuses invalid ones', async () => {
    const { api } = await start();
    const rate = (await screen.findByLabelText('Default rate limit')) as HTMLInputElement;
    const put = vi.spyOn(api, 'putSettings');
    await fireEvent.input(rate, { target: { value: '0' } });
    expect(await screen.findByText('Between 1 and 1000 actions per hour.')).toBeTruthy();
    await new Promise((r) => setTimeout(r, 450));
    expect(put).not.toHaveBeenCalled();
    await fireEvent.input(rate, { target: { value: '30' } });
    await waitFor(() => expect(put).toHaveBeenCalledWith(expect.objectContaining({ max_actions_per_hour: 30 })));
    expect(await within(region('Defaults')).findByText('Saved')).toBeTruthy();
  });

  it('says so when the save on leaving the page fails (review M2)', async () => {
    const { api, view } = await start();
    const rate = (await screen.findByLabelText('Default rate limit')) as HTMLInputElement;
    const show = vi.spyOn(toasts, 'show');
    api.putSettings = async () => {
      throw new ApiError('internal', 500);
    };
    await fireEvent.input(rate, { target: { value: '30' } });
    view.unmount();
    await waitFor(() => expect(show).toHaveBeenCalledWith({ kind: 'error', text: 'Not saved. Please try again.' }));
  });

  it('keeps both a bell switch and a rate change made at the same time', async () => {
    const { api } = await start();
    const rate = (await screen.findByLabelText('Default rate limit')) as HTMLInputElement;
    const bell = screen.getByRole('switch', { name: 'Also in Home Assistant’s notification bell' });
    await waitFor(() => expect(bell.getAttribute('aria-disabled')).toBeNull());
    await fireEvent.input(rate, { target: { value: '25' } });
    await fireEvent.click(bell);
    await waitFor(async () => expect(await api.settings()).toMatchObject({ bell: true, max_actions_per_hour: 25 }));
  });

  it('follows a change made elsewhere', async () => {
    const { api } = await start();
    const rate = (await screen.findByLabelText('Default rate limit')) as HTMLInputElement;
    await api.putSettings({ approval_timeout: 'PT2M', max_actions_per_hour: 99, bell: false });
    await waitFor(() => expect(rate.value).toBe('99'));
  });

  it('applies the interface language with its own button and reloads to show it', async () => {
    const { api, reload } = await start();
    const select = (await screen.findByLabelText('Interface language')) as HTMLSelectElement;
    const set = vi.spyOn(api, 'setLanguage');
    await fireEvent.change(select, { target: { value: 'de' } });
    expect(set).not.toHaveBeenCalled();
    expect([...select.options].find((o) => o.value === 'de')?.getAttribute('lang')).toBe('de');
    await fireEvent.click(screen.getByRole('button', { name: 'Apply' }));
    await waitFor(() => expect(set).toHaveBeenCalledWith('de'));
    expect(reload).toHaveBeenCalled();
  });
});

describe('Settings: system sections', () => {
  it('shows the Home Assistant connection with its user and fixed command list', async () => {
    await start();
    const ha = region('Home Assistant connection');
    expect(ha.textContent).toContain('2026.9.4');
    expect(ha.textContent).toContain('Home-Mandate');
    expect(within(ha).getByText('call_service')).toBeTruthy();
    expect(within(ha).queryByLabelText(/token/i)).toBeNull();
    expect(ha.textContent).toContain('runs as a Home Assistant app');
  });

  it("shows the household's time zone, units and country from Home Assistant", async () => {
    await start();
    const ha = region('Home Assistant connection');
    const value = (term: string) => within(ha).getByText(term).nextElementSibling?.textContent?.trim();
    expect(value('Time zone')).toBe('Europe/Berlin');
    expect(value('Units')).toBe('°C, km, g, L, Pa, m/s');
    expect(value('Country')).toMatch(/^Germany\s*\(DE\)$/);
  });

  it('names the country in the UI language and says when Home Assistant has none', async () => {
    setLocale('de', { reload: false });
    await start({ prepare: (api) => void (api.session = async () => ({ ...sessionFixture, household: usHouseholdFixture })) });
    const ha = region('Home-Assistant-Verbindung');
    expect(within(ha).getByText('Land').nextElementSibling?.textContent).toMatch(/^Vereinigte Staaten\s*\(US\)$/);
    cleanup();
    setLocale('en', { reload: false });
    await start({ prepare: (api) => void (api.session = async () => ({ ...sessionFixture, household: { ...sessionFixture.household, country: null } })) });
    expect(within(region('Home Assistant connection')).getByText('Country').nextElementSibling?.textContent?.trim()).toBe('Not set in Home Assistant');
  });

  it('says in container mode that Home-Mandate connects with the token of its own user', async () => {
    await start({
      prepare: (api) => {
        const system = api.system.bind(api);
        api.system = async () => ({ ...(await system()), mode: 'container' });
      },
    });
    const ha = region('Home Assistant connection');
    expect(ha.textContent).not.toContain('Home Assistant app');
    expect(ha.textContent).toContain('runs as a container');
    expect(ha.textContent).toContain('access token of its own Home Assistant user');
  });

  it('shows the MCP address and the certificate, amber when it is missing', async () => {
    await start({
      prepare: (api) => {
        const system = api.system.bind(api);
        api.system = async () => ({ ...(await system()), tls: { present: false, valid_until: null, renewal_failed: false, proxy: false } });
      },
    });
    const mcp = region('MCP endpoint');
    expect((within(mcp).getByLabelText('MCP endpoint address') as HTMLInputElement).value).toBe('https://home.example:8765/mcp');
    expect(within(mcp).getByText(/No certificate found/)).toBeTruthy();
    expect(within(mcp).getByText(/in \/ssl/)).toBeTruthy();
  });

  it('names the container settings for a missing certificate in container mode, not /ssl', async () => {
    await start({
      prepare: (api) => {
        const system = api.system.bind(api);
        api.system = async () => ({ ...(await system()), mode: 'container', tls: { present: false, valid_until: null, renewal_failed: false, proxy: false } });
      },
    });
    const mcp = region('MCP endpoint');
    const warning = within(mcp).getByText(/No certificate found/);
    expect(warning.textContent).toContain('HM_TLS_CERT');
    expect(warning.textContent).toContain('HM_TLS_KEY');
    expect(warning.textContent).toContain('HM_PROXY');
    expect(warning.textContent).not.toContain('/ssl');
  });

  it('names where the certificate comes from in each mode', async () => {
    await start();
    expect(within(region('MCP endpoint')).getByText(/from \/ssl\/fullchain\.pem/)).toBeTruthy();
    cleanup();
    await start({
      prepare: (api) => {
        const system = api.system.bind(api);
        api.system = async () => ({ ...(await system()), mode: 'container' });
      },
    });
    const mcp = region('MCP endpoint');
    expect(within(mcp).getByText(/from HM_TLS_CERT/)).toBeTruthy();
    expect(mcp.textContent).not.toContain('/ssl');
  });

  it('says that the reverse proxy holds the certificate, without a warning', async () => {
    await start({
      prepare: (api) => {
        const system = api.system.bind(api);
        api.system = async () => ({ ...(await system()), tls: { present: false, valid_until: null, renewal_failed: false, proxy: true } });
      },
    });
    const mcp = region('MCP endpoint');
    expect(within(mcp).getByText(/At your reverse proxy/)).toBeTruthy();
    expect(within(mcp).queryByText(/No certificate found/)).toBeNull();
  });

  it('triggers the emergency stop through the frame and lifts it after an inline confirmation', async () => {
    const { onestop, app } = await start();
    const estop = region('Emergency stop');
    await fireEvent.click(within(estop).getByRole('button', { name: 'Trigger emergency stop …' }));
    expect(onestop).toHaveBeenCalled();
    await app.setEmergencyStop(true);
    const lift = await within(estop).findByRole('button', { name: 'Lift emergency stop …' });
    await fireEvent.click(lift);
    const group = within(estop).getByRole('group', { name: 'Lift emergency stop?' });
    expect(document.activeElement).toBe(within(group).getByRole('button', { name: 'Cancel' }));
    await fireEvent.click(within(group).getByRole('button', { name: 'Lift' }));
    await waitFor(() => expect(app.system?.emergency_stop.active).toBe(false));
    await waitFor(() => expect(document.activeElement).toBe(within(estop).getByRole('button', { name: 'Trigger emergency stop …' })));
  });

  it('names version, commit, license with the source code and the package licenses', async () => {
    await start();
    const about = region('About');
    expect(within(about).getByRole('link', { name: /^Source code/ }).getAttribute('href')).toBe('https://github.com/home-mandate/ha-home-mandate');
    expect(within(about).getByRole('link', { name: /^Licenses of the included packages/ }).getAttribute('href')).toBe('./licenses.txt');
    expect(about.textContent).toContain('AGPL-3.0-or-later');
  });
});

describe('Settings: certificates (issue #66)', () => {
  it('shows the monitoring without findings', async () => {
    await start({ section: 'ct' });
    const ct = region('Certificates');
    expect(within(ct).getByText(/Watching home\.example, last checked/)).toBeTruthy();
    expect(within(ct).getByText('No certificate found that Home-Mandate did not obtain itself.')).toBeTruthy();
    expect(within(ct).getByText(/Cert Spotter: last success/)).toBeTruthy();
    expect(within(ct).getByText(/crt\.sh: last success/)).toBeTruthy();
  });

  it('asks the approvers to confirm "This is mine" and takes the answer of an approver here', async () => {
    const { api } = await start({ section: 'ct', options: { ctAlarm: true } });
    const ct = region('Certificates');
    expect(within(ct).getByText('Not obtained by Home-Mandate')).toBeTruthy();
    expect(within(ct).getByText('CN=R11, O=Let\'s Encrypt, C=US')).toBeTruthy();
    await fireEvent.click(within(ct).getByRole('button', { name: 'This is mine' }));
    expect(await within(ct).findByText(/Waiting for an approver to confirm/)).toBeTruthy();
    expect(toasts.list().some((t) => t.text === 'The approvers were asked to confirm.')).toBe(true);
    await fireEvent.click(within(ct).getByRole('button', { name: 'It is ours' }));
    expect(await within(ct).findByText(/Confirmed as yours by .* in Home-Mandate/)).toBeTruthy();
    expect(within(ct).queryByRole('button', { name: 'This is mine' })).toBeNull();
    expect((await api.system()).ct.certificates[0]?.acknowledged?.via).toBe('ui');
  });

  it('keeps the alarm when the approver does not confirm', async () => {
    await start({ section: 'ct', options: { ctAlarm: true } });
    const ct = region('Certificates');
    await fireEvent.click(within(ct).getByRole('button', { name: 'This is mine' }));
    await fireEvent.click(await within(ct).findByRole('button', { name: 'Do not confirm' }));
    expect(await within(ct).findByRole('button', { name: 'This is mine' })).toBeTruthy();
    expect(within(ct).getByText('Not obtained by Home-Mandate')).toBeTruthy();
  });

  it('says when nobody can confirm', async () => {
    await start({ section: 'ct', options: { ctAlarm: true, noApprovers: true } });
    await fireEvent.click(within(region('Certificates')).getByRole('button', { name: 'This is mine' }));
    await waitFor(() => expect(toasts.list().some((t) => t.text.startsWith('Nobody can confirm'))).toBe(true));
  });

  it('says why the monitoring does not run', async () => {
    for (const [ct, text] of [
      [{ state: 'off', reason: null }, 'Switched off (option ct_watch).'],
      [{ state: 'not_applicable', reason: 'no_public_url' }, /there is no public URL/],
      [{ state: 'not_applicable', reason: 'no_tls' }, /does not use https/],
      [{ state: 'not_applicable', reason: 'ip_address' }, /is an IP address/],
      [{ state: 'not_applicable', reason: 'not_public_name' }, /is not a public one/],
      [{ state: 'unreadable', reason: null }, /cannot be read right now/],
    ] as const) {
      await start({
        section: 'ct',
        prepare: (api) => api.control.setCT((c) => ({ ...c, ...ct })),
      });
      expect(within(region('Certificates')).getByText(text)).toBeTruthy();
      cleanup();
    }
  });

  it('shows a monitoring that is not possible, an unknown own key and past exposures', async () => {
    await start({
      section: 'ct',
      options: { ctAlarm: true },
      prepare: (api) =>
        api.control.setCT((c) => ({
          ...c,
          unavailable: true,
          own_key_known: false,
          sources: [{ name: 'crtsh', last_success: null, last_failure: NOW, failure: 'crt.sh answered 502' }],
          certificates: c.certificates.map((cert) => ({ ...cert, result: 'past-exposure' as const })),
        })),
    });
    const ct = region('Certificates');
    expect(within(ct).getByText(/no query of the logs has succeeded for 24 hours/)).toBeTruthy();
    expect(within(ct).getByText(/cannot see its own certificate/)).toBeTruthy();
    expect(within(ct).getByText('Expired, possibly used before')).toBeTruthy();
    expect(within(ct).getByText(/crt\.sh: no success yet/)).toBeTruthy();
    expect(within(ct).getByText(/failed/)).toBeTruthy();
  });
});
