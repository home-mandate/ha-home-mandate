// SPDX-License-Identifier: AGPL-3.0-or-later

// The approvers settings while the phones or Home Assistant change underneath (issue #297):
// an open question, a choice being made and the focus, against the mock client.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, screen, waitFor, within } from '@testing-library/svelte';
import { ApiError } from '../../api/client.ts';
import type { MockClient } from '../../api/mock.ts';
import type { ApproverDevice, ApproverList, CandidateDevice } from '../../api/types.ts';
import { setLocale } from '../../paraglide/runtime.js';
import { toasts } from '../../ui/toasts.ts';
import { button, card, description, device, optionsOf, plain, start, withList } from './approvers-testkit.ts';

beforeEach(() => setLocale('en', { reload: false }));
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  toasts.list().forEach((t) => toasts.dismiss(t.id));
});

const PIXEL = 'mobile_app_pixel_9';
const GONE = 'mobile_app_pixel_7';
const CONFLICT = 'Someone else changed the approvers meanwhile';
const UNKNOWN = 'Home Assistant is not answering or is still starting. Until then, requests are not sent to this phone.';

type Edit = (list: ApproverList) => ApproverList;
type Changed = Omit<Partial<ApproverDevice>, 'binding'> & { binding?: string | undefined };

/** changed edits a device of a person as someone else's change or the phone itself would; null removes it. */
const changed =
  (service: string, to: Changed | null): Edit =>
  (list) => ({
    ...list,
    approvers: list.approvers.map((a) => ({
      ...a,
      devices: a.devices.flatMap((d) => (d.service !== service ? [d] : to ? [{ ...d, ...to } as ApproverDevice] : [])),
    })),
  });

const offered =
  (edit: (d: CandidateDevice) => CandidateDevice[]): Edit =>
  (list) => ({ ...list, candidates: { ...list.candidates, devices: list.candidates.devices.flatMap(edit) } });

const newPhone = (service: string, binding: string, name = service): CandidateDevice => ({
  service, name, suggest_critical: false, owner_user_id: null, state: 'ok', ambiguous: false, binding,
});

/** live starts the section; become changes what the server lists and tells the page, which has read it then. */
async function live(prepare?: (api: MockClient) => void) {
  let edit: Edit = (list) => list;
  let read = 0;
  const api = await start((a) => {
    prepare?.(a);
    withList(a, (list) => {
      read++;
      return edit(list);
    });
  });
  const reread = async () => {
    const before = read;
    api.control.emit({ type: 'approvers.changed' });
    await waitFor(() => expect(read).toBeGreaterThan(before));
    await settled();
  };
  const become = (next: Edit) => {
    edit = next;
    return reread();
  };
  return { api, become, put: vi.spyOn(api, 'putApprover'), reads: () => read };
}

const settled = () => new Promise((r) => setTimeout(r, 20));
const alerts = (person: string) => plain(within(card(person)).getByRole('alert').textContent);
const question = (person: string, service: string) => within(device(person, service)).getByRole('group');
const ask = async (person: string, service: string, name: string) => {
  await fireEvent.click(button(device(person, service), name));
  return question(person, service);
};

describe('a question about a device that changes while it is open', () => {
  it.each([
    ['has another phone now', { binding: 'dev-new', state: 'ok', name: 'New phone' }],
    ['has another phone now that gets nothing either', { binding: 'dev-new', state: 'missing' }],
    ['works again', { state: 'ok', name: 'Pixel 7' }],
  ] as const)('changes nothing and says so if the device %s', async (_, to) => {
    const { become, put } = await live();
    const choice = await ask('Markus', GONE, 'Choose another phone');
    await become(changed(GONE, to));
    expect(question('Markus', GONE)).toBe(choice);
    await fireEvent.click(button(choice, 'Apply'));
    await waitFor(() => expect(alerts('Markus')).toContain(CONFLICT));
    expect(put).not.toHaveBeenCalled();
  });

  it('is the same for a phone to be used again', async () => {
    const { become, put } = await live();
    await ask('Markus', PIXEL, 'Use again');
    await become(changed(PIXEL, { state: 'ok', name: 'Pixel 9' }));
    await fireEvent.click(button(question('Markus', PIXEL), 'Use again'));
    await waitFor(() => expect(alerts('Markus')).toContain(CONFLICT));
    expect(put).not.toHaveBeenCalled();
  });

  it('stays when the phone cannot be checked for a while', async () => {
    const { become, put } = await live();
    const choice = await ask('Markus', GONE, 'Choose another phone');
    await become(changed(GONE, { state: 'unknown' }));
    expect(question('Markus', GONE)).toBe(choice);
    await become((list) => list);
    await fireEvent.click(button(choice, 'Apply'));
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(put.mock.calls[0]?.[1].devices[3]).toEqual({ service: GONE, critical: false, binding: 'dev-pixel_7-2' });
  });

  it('does not switch critical requests on for another phone than the one asked about', async () => {
    const { become, put } = await live();
    await fireEvent.click(within(device('Markus', GONE)).getByRole('switch'));
    const confirm = button(card('Markus'), 'Switch on');
    await become(changed(GONE, { binding: 'dev-new', state: 'ok', name: 'New phone' }));
    await fireEvent.click(confirm);
    await waitFor(() => expect(alerts('Markus')).toContain(CONFLICT));
    expect(put).not.toHaveBeenCalled();
  });

  it('does not remove another phone than the one asked about', async () => {
    const { become, put } = await live();
    await fireEvent.click(button(device('Alex', 'mobile_app_iphone'), /^Remove .iPhone von Alex.$/));
    const confirm = button(card('Alex'), 'Change anyway');
    await become(changed('mobile_app_iphone', { binding: 'dev-new', name: 'New phone' }));
    await fireEvent.click(confirm);
    await waitFor(() => expect(alerts('Alex')).toContain(CONFLICT));
    expect(put).not.toHaveBeenCalled();
  });
});

describe('the picked phone', () => {
  it('stays as it was picked in the choice, the question and the change', async () => {
    const { api, put } = await live();
    const choice = await ask('Markus', GONE, 'Choose another phone');
    const select = within(choice).getByLabelText('Device') as HTMLSelectElement;
    await fireEvent.change(select, { target: { value: 'dev-tablet' } });
    api.control.renamePhone('dev-tablet', 'mobile_app_new_tab', 'New tab');
    await waitFor(() => expect(optionsOf(within(card('Alex')).getByLabelText('Device'))[0]).toContain('New tab'));
    expect(plain(select.selectedOptions[0]?.textContent)).toBe('Galaxy Tab · Owner unknown (mobile_app_galaxy_tab)');
    expect(plain(choice.textContent)).toContain('“Galaxy Tab” (mobile_app_galaxy_tab)');
    await fireEvent.click(button(choice, 'Apply'));
    await waitFor(() => expect(alerts('Markus')).toContain(CONFLICT));
    expect(put.mock.calls[0]?.[1].devices[3]).toMatchObject({ service: 'mobile_app_galaxy_tab', binding: 'dev-tablet' });
  });

  it('is not replaced by another one when adding a device', async () => {
    const { become, put } = await live();
    const alex = card('Alex');
    const select = within(alex).getByLabelText('Device') as HTMLSelectElement;
    expect(select.value).toBe('dev-tablet'); // the first one, before anyone picks
    await fireEvent.change(select, { target: { value: 'dev-pixel_7-2' } });
    // Another phone has the service of the picked one now.
    await become(offered((d) => [d.binding === 'dev-pixel_7-2' ? newPhone(GONE, 'dev-new') : d]));
    expect(select.value).toBe('');
    expect(plain(select.selectedOptions[0]?.textContent)).toBe('Device …');
    const add = button(alex, 'Add device');
    expect(add.getAttribute('aria-disabled')).toBe('true');
    await fireEvent.click(add);
    expect(put).not.toHaveBeenCalled();
    await fireEvent.change(select, { target: { value: 'dev-new' } });
    await fireEvent.click(add);
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(put.mock.calls[0]?.[1].devices.at(-1)).toMatchObject({ service: GONE, binding: 'dev-new' });
  });

  it.each([
    ['Kim', 'u-guest', {}],
    ['an administrator', 'u-second', { is_admin: true }],
  ])('is not replaced by another one when adding %s', async (_, userId, more) => {
    const person: Edit = (list) => ({
      ...list,
      candidates: { ...list.candidates, people: [...list.candidates.people.filter((p) => p.user_id !== userId), { user_id: userId, name: 'Kim', is_admin: false, ...more }] },
    });
    const { become, put } = await live((api) => withList(api, person));
    const row = screen.getByRole('group', { name: 'Add person' });
    await fireEvent.change(within(row).getByLabelText('Person from Home Assistant'), { target: { value: userId } });
    const select = within(row).getByLabelText('Device') as HTMLSelectElement;
    await fireEvent.change(select, { target: { value: 'dev-pixel_7-2' } });
    await become(offered((d) => [d.binding === 'dev-pixel_7-2' ? newPhone(GONE, 'dev-new') : d]));
    expect(select.value).toBe('');
    const add = button(row, 'Add person');
    expect(add.getAttribute('aria-disabled')).toBe('true');
    await fireEvent.click(add);
    expect(put).not.toHaveBeenCalled();
    await fireEvent.change(select, { target: { value: 'dev-new' } });
    await fireEvent.click(add);
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(put.mock.calls[0]?.[1].devices).toEqual([{ service: GONE, critical: false, binding: 'dev-new' }]);
  });
});

describe('what a screen reader hears', () => {
  it('describes the question and its confirmation with all it says when it opens', async () => {
    await live((api) => withList(api, (list) => ({ ...list, approvers: list.approvers.filter((a) => a.user_id === 'u-admin') })));
    const choice = await ask('Markus', PIXEL, 'Choose another phone');
    await fireEvent.change(within(choice).getByLabelText('Device'), { target: { value: 'dev-tablet' } });
    const all =
      "Send requests for Markus to “Galaxy Tab” (mobile_app_galaxy_tab)? Check that it is this person's phone. Owner unknown Afterwards critical requests reach nobody and are declined.";
    expect(description(choice)).toContain(all.split('?')[0]);
    expect(description(choice)).toMatch(/Owner unknown .*reach nobody/);
    expect(description(button(choice, 'Apply'))).toBe(description(choice));
    expect(choice.querySelector('[aria-live="polite"]')?.textContent).toContain('Galaxy Tab');
  });

  it('describes using a phone again too, and nothing before a phone is chosen', async () => {
    await live();
    const again = await ask('Markus', PIXEL, 'Use again');
    expect(description(button(again, 'Use again'))).toContain('Send requests for Markus to “Pixel von Markus”');
    const other = await ask('Alex', 'mobile_app_command_line', 'Choose another phone');
    expect(other.hasAttribute('aria-describedby')).toBe(false);
    expect(button(other, 'Apply').hasAttribute('aria-describedby')).toBe(false);
  });

  it('names the device at the buttons that choose a phone', async () => {
    await live();
    const state = 'This phone now reports a different name. Requests are not sent to it until you choose it here again.';
    for (const name of ['Use again', 'Choose another phone']) {
      expect(description(button(device('Markus', PIXEL), name))).toBe(`Pixel von Markus ${state}`);
    }
  });
});

describe('the focus', () => {
  it('goes from a button that is gone to the switch of its device', async () => {
    const { become } = await live();
    button(device('Markus', PIXEL), 'Use again').focus();
    await become(changed(PIXEL, { state: 'ok' }));
    expect(document.activeElement).toBe(within(device('Markus', PIXEL)).getByRole('switch'));
  });

  it('goes to the card when the device with an open question is gone', async () => {
    const { become } = await live();
    const choice = await ask('Markus', GONE, 'Choose another phone');
    await waitFor(() => expect(choice.contains(document.activeElement)).toBe(true));
    await become(changed(GONE, null));
    expect(document.activeElement).toBe(card('Markus'));
  });

  it('stays where it is otherwise', async () => {
    const { become } = await live();
    const language = within(card('Markus')).getByLabelText('Notification language');
    language.focus();
    await become(changed(GONE, null));
    expect(document.activeElement).toBe(language);
  });

  it('is not moved later by a phone that took the place of one with the same service', async () => {
    const { become } = await live();
    await fireEvent.click(button(await ask('Markus', GONE, 'Choose another phone'), 'Apply'));
    await waitFor(() => expect(device('Markus', GONE).querySelector('.state')).toBeNull());
    await settled();
    const language = within(card('Alex')).getByLabelText('Notification language');
    language.focus();
    await become(changed(GONE, null));
    expect(document.activeElement).toBe(language);
  });

  it('is not moved later by a removal that failed', async () => {
    const { api, become } = await live();
    api.putApprover = async () => Promise.reject(new ApiError('internal', 500));
    await fireEvent.click(button(device('Markus', PIXEL), /^Remove .Pixel von Markus.$/));
    await waitFor(() => expect(alerts('Markus')).toContain('wasn’t saved'));
    await settled();
    const language = within(card('Alex')).getByLabelText('Notification language');
    language.focus();
    await become(changed(PIXEL, null));
    expect(document.activeElement).toBe(language);
  });

  it('goes back to the button that removes the person when that is cancelled', async () => {
    await live();
    const remove = () => button(card('Alex'), /^Remove .Alex.$/);
    remove().focus();
    await fireEvent.click(remove());
    await fireEvent.click(button(card('Alex'), 'Cancel'));
    await waitFor(() => expect(document.activeElement).toBe(remove()));
  });
});

describe('while Home Assistant does not answer', () => {
  /** withUi gives Markus the channel in Home-Mandate, with the reach that comes from it. */
  const withUi: Edit = (list) => ({
    ...list,
    approvers: list.approvers.map((a) => (a.user_id === 'u-admin' ? { ...a, ui: true, reach: { normal: 'ui', critical: 'none' } } : a)),
  });

  it('shows every device as not checkable, offers no choice, and restores all afterwards', async () => {
    const { api, put } = await live((a) => withList(a, withUi));
    const before = () => [card('Markus'), card('Alex'), screen.getByRole('group', { name: 'Add person' })].map((el) => plain(el.textContent));
    const was = before();
    api.control.setHaConnected(false);
    await waitFor(() => expect(description(device('Alex', 'mobile_app_iphone'))).toBe(UNKNOWN));
    for (const el of document.querySelectorAll('[data-service]')) expect(description(el)).toBe(UNKNOWN);
    expect(within(card('Alex')).getByText('Gets no requests right now: devices cannot be checked')).toBeTruthy();
    expect(within(card('Markus')).getByText(/only while Home-Mandate is open/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Use again|Choose another/ })).toBeNull();
    expect((within(card('Alex')).getByLabelText('Device') as HTMLSelectElement).disabled).toBe(true);
    expect(button(card('Alex'), 'Add device').getAttribute('aria-disabled')).toBe('true');
    expect((screen.getByLabelText('Person from Home Assistant') as HTMLSelectElement).disabled).toBe(true);
    await fireEvent.click(button(card('Alex'), 'Add device'));
    expect(put).not.toHaveBeenCalled();
    api.control.setHaConnected(true);
    await waitFor(() => expect(before()).toEqual(was));
  });

  it('keeps an open question, but applies it only afterwards', async () => {
    const { api, put } = await live();
    const choice = await ask('Markus', GONE, 'Choose another phone');
    api.control.setHaConnected(false);
    await waitFor(() => expect(button(choice, 'Apply').getAttribute('aria-disabled')).toBe('true'));
    await fireEvent.click(button(choice, 'Apply'));
    expect(put).not.toHaveBeenCalled();
    api.control.setHaConnected(true);
    await waitFor(() => expect(button(choice, 'Apply').hasAttribute('aria-disabled')).toBe(false));
    await fireEvent.click(button(choice, 'Apply'));
    await waitFor(() => expect(device('Markus', GONE).querySelector('.state')).toBeNull());
  });

  it('reads the list when the connection is back, also without word of a phone', async () => {
    const { api } = await live();
    let down = true;
    const approvers = api.approvers.bind(api);
    api.approvers = async () => (down ? Promise.reject(new ApiError('unavailable', 503)) : approvers());
    const system = await api.system();
    api.control.emit({ type: 'system', system: { ...system, ha: { ...system.ha, connected: false } } });
    await waitFor(() => expect(description(device('Alex', 'mobile_app_iphone'))).toBe(UNKNOWN));
    down = false;
    api.control.emit({ type: 'system', system });
    await waitFor(() => expect(description(device('Alex', 'mobile_app_iphone'))).toBe(''));
  });
});

describe('a reload that fails', () => {
  /** failing makes the list fail with err from now on, on a clock the test moves. */
  async function failing(err: ApiError) {
    const { api } = await live();
    vi.useFakeTimers();
    const approvers = api.approvers.bind(api);
    let fail: ApiError | null = err;
    const load = vi.fn(async () => (fail ? Promise.reject(fail) : approvers()));
    api.approvers = load;
    api.control.emit({ type: 'approvers.changed' });
    await vi.advanceTimersByTimeAsync(0);
    return { api, load, set: (next: ApiError | null) => (fail = next) };
  }

  it('is repeated, ever less often, until it works', async () => {
    const { load, set } = await failing(new ApiError('internal', 500));
    expect(load).toHaveBeenCalledTimes(1);
    // What is known stays: this says nothing about the phones.
    expect(device('Alex', 'mobile_app_iphone').querySelector('.state')).toBeNull();
    await vi.advanceTimersByTimeAsync(1900);
    expect(load).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(200);
    expect(load).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(300_000);
    const calls = load.mock.calls.length;
    expect(calls).toBeGreaterThanOrEqual(10);
    expect(calls).toBeLessThanOrEqual(16);
    set(null);
    await vi.advanceTimersByTimeAsync(30_000);
    const done = load.mock.calls.length;
    await vi.advanceTimersByTimeAsync(300_000);
    expect(load).toHaveBeenCalledTimes(done);
  });

  it('is repeated once, however many changes come meanwhile', async () => {
    const { api, load } = await failing(new ApiError('internal', 500));
    for (let i = 0; i < 5; i++) api.control.emit({ type: 'approvers.changed' });
    await vi.advanceTimersByTimeAsync(0);
    expect(load).toHaveBeenCalledTimes(6);
    await vi.advanceTimersByTimeAsync(30_000);
    expect(load.mock.calls.length).toBeLessThanOrEqual(9);
  });

  it('keeps the devices as not checkable while the gateway cannot be asked either', async () => {
    const { load, set } = await failing(new ApiError('unavailable', 503));
    expect(description(device('Alex', 'mobile_app_iphone'))).toBe(UNKNOWN);
    set(new ApiError('unavailable', 0));
    await vi.advanceTimersByTimeAsync(3000);
    expect(load).toHaveBeenCalledTimes(2);
    expect(description(device('Alex', 'mobile_app_iphone'))).toBe(UNKNOWN);
    set(null);
    await vi.advanceTimersByTimeAsync(30_000);
    expect(description(device('Alex', 'mobile_app_iphone'))).toBe('');
  });

  it('is not repeated once the section is gone', async () => {
    const { load } = await failing(new ApiError('internal', 500));
    cleanup();
    await vi.advanceTimersByTimeAsync(300_000);
    expect(load).toHaveBeenCalledTimes(1);
  });
});

it.each([
  ['a part got it', null],
  ['none got it', new ApiError('unavailable', 503)],
])('shows what the test notification found out about the phones when %s', async (_, err) => {
  const { api, reads } = await live();
  const test = api.testApprover.bind(api);
  api.testApprover = async (userId) => (err ? Promise.reject(err) : test(userId));
  const before = reads();
  await fireEvent.click(button(card('Alex'), 'Send test'));
  await waitFor(() => expect(reads()).toBe(before + 1));
});
