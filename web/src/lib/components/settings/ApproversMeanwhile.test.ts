// SPDX-License-Identifier: AGPL-3.0-or-later

// The approvers settings when something comes between a click and its answer (issue #305):
// another administrator's change while one waits for the one before it, a removal that fails,
// and a list that cannot be read after a change. Against the mock client.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, screen, waitFor, within } from '@testing-library/svelte';
import { ApiError, type ApiClient } from '../../api/client.ts';
import type { MockClient } from '../../api/mock.ts';
import type { ApproverDeviceUpdate, ApproverUpdate } from '../../api/types.ts';
import { setLocale } from '../../paraglide/runtime.js';
import { updateOf } from '../../settings/approvers.ts';
import { button, card, device, plain, start, withList } from './approvers-testkit.ts';

beforeEach(() => setLocale('en', { reload: false }));
afterEach(cleanup);

const CONFLICT = 'Someone else changed the approvers meanwhile';
const TABLET: ApproverDeviceUpdate = { service: 'mobile_app_galaxy_tab', critical: true, binding: 'dev-tablet' };

const settled = () => new Promise((r) => setTimeout(r, 20));
const row = () => screen.getByRole('group', { name: 'Add person' });
const alertOf = (el: HTMLElement) => plain(within(el).getByRole('alert').textContent);

/** behind starts the section and a change of Alex's language whose answer comes only with the release. */
async function behind(prepare?: (api: MockClient) => void) {
  const api = await start(prepare);
  const put = api.putApprover.bind(api);
  let release = () => {};
  const held = new Promise<void>((r) => (release = r));
  const mine = vi.fn(async (...args: Parameters<typeof put>) => {
    const answer = await put(...args);
    await held;
    return answer;
  });
  api.putApprover = mine;
  await fireEvent.change(within(card('Alex')).getByLabelText('Notification language'), { target: { value: 'de' } });
  await waitFor(() => expect(mine).toHaveBeenCalledTimes(1));
  /** What another administrator saves meanwhile; the page does not know it yet. */
  const other = async (userId: string, edit: (now: ApproverUpdate) => ApproverUpdate) => {
    const { approvers, version } = await api.approvers();
    const now = approvers.find((a) => a.user_id === userId);
    await put(userId, edit(now ? updateOf(now) : { devices: [], ui: false, ui_critical: false, language: null }), version);
  };
  const stored = async (userId: string) => (await api.approvers()).approvers.find((a) => a.user_id === userId);
  return { mine, release, other, stored };
}

describe('a change that waits for the one before it', () => {
  const addKim = async () => {
    await fireEvent.change(within(row()).getByLabelText('Person from Home Assistant'), { target: { value: 'u-guest' } });
    await fireEvent.change(within(row()).getByLabelText('Device'), { target: { value: 'dev-pixel_7-2' } });
    await fireEvent.click(button(row(), 'Add person'));
  };

  // Kim is the last person who can be added: the conflict shows though nobody is left.
  it('does not replace what someone else set up for the person to add', async () => {
    const { mine, release, other, stored } = await behind();
    await addKim();
    await other('u-guest', (now) => ({ ...now, devices: [TABLET], language: 'en' }));
    release();
    await waitFor(() => expect(alertOf(row())).toContain(`Kim: ${CONFLICT}`));
    expect(mine).toHaveBeenCalledTimes(1);
    expect(await stored('u-guest')).toMatchObject({ devices: [TABLET], language: 'en' });
    expect(device('Kim', TABLET.service)).toBeTruthy();
  });

  it('adds the person if nobody else did', async () => {
    const { mine, release } = await behind();
    await addKim();
    release();
    await waitFor(() => expect(device('Kim', 'mobile_app_pixel_7')).toBeTruthy());
    expect(mine).toHaveBeenCalledTimes(2);
    expect(alertOf(row())).toBe('');
  });

  const addTablet = async () => {
    await fireEvent.change(within(card('Alex')).getByLabelText('Device'), { target: { value: 'dev-tablet' } });
    await fireEvent.click(button(card('Alex'), 'Add device'));
  };

  it('says so if the person has another phone with the service of the device to add', async () => {
    let binding = 'dev-tablet';
    const { mine, release, other } = await behind((api) =>
      withList(api, (list) => ({
        ...list,
        approvers: list.approvers.map((a) => ({ ...a, devices: a.devices.map((d) => (d.service === TABLET.service ? { ...d, binding } : d)) })),
      })),
    );
    await addTablet();
    await other('u-partner', (now) => ({ ...now, devices: [...now.devices, TABLET] }));
    binding = 'dev-another';
    release();
    await waitFor(() => expect(alertOf(card('Alex'))).toContain(`Alex: ${CONFLICT}`));
    expect(mine).toHaveBeenCalledTimes(1);
  });

  it('is fine if the person has the same phone already, which stays as it is', async () => {
    const { release, other, stored } = await behind();
    await addTablet();
    await other('u-partner', (now) => ({ ...now, devices: [...now.devices, TABLET] }));
    release();
    await waitFor(() => expect(device('Alex', TABLET.service)).toBeTruthy());
    await settled();
    expect(alertOf(card('Alex'))).toBe('');
    expect((await stored('u-partner'))?.devices.filter((d) => d.service === TABLET.service)).toMatchObject([TABLET]);
  });
});

describe('the focus when a person cannot be removed', () => {
  const remove = (name: string) => button(card(name), new RegExp(`^Remove .${name}.$`));

  it('stays at the card that says why', async () => {
    const api = await start();
    api.deleteApprover = async () => Promise.reject(new ApiError('internal', 500));
    remove('Markus').focus();
    await fireEvent.click(remove('Markus'));
    await waitFor(() => expect(alertOf(card('Markus'))).toContain('wasn’t saved'));
    await settled();
    expect(document.activeElement).toBe(remove('Markus'));
  });

  it('says so again if it fails again', async () => {
    const api = await start();
    api.deleteApprover = async () => Promise.reject(new ApiError('internal', 500));
    await fireEvent.click(remove('Markus'));
    await waitFor(() => expect(alertOf(card('Markus'))).toContain('wasn’t saved'));
    let fail = () => {};
    const again = vi.fn(() => new Promise<never>((_, no) => (fail = () => no(new ApiError('internal', 500)))));
    api.deleteApprover = again;
    await fireEvent.click(remove('Markus'));
    await waitFor(() => expect(again).toHaveBeenCalledTimes(1));
    expect(alertOf(card('Markus'))).toBe('');
    fail();
    await waitFor(() => expect(alertOf(card('Markus'))).toContain('wasn’t saved'));
  });

  it('goes back to it after the question', async () => {
    const api = await start();
    api.deleteApprover = async () => Promise.reject(new ApiError('conflict', 409));
    await fireEvent.click(remove('Alex'));
    const confirm = button(card('Alex'), 'Remove anyway');
    confirm.focus();
    await fireEvent.click(confirm);
    await waitFor(() => expect(alertOf(card('Alex'))).toContain(CONFLICT));
    await settled();
    expect(document.activeElement).toBe(remove('Alex'));
  });

  it('goes to adding a person if someone else removed them first', async () => {
    const api = await start();
    const deleteApprover = api.deleteApprover.bind(api);
    api.deleteApprover = async (userId, version) => {
      await deleteApprover(userId, version);
      throw new ApiError('not_found', 404);
    };
    remove('Markus').focus();
    await fireEvent.click(remove('Markus'));
    await waitFor(() => expect(screen.queryByRole('article', { name: 'Markus' })).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(screen.getByLabelText('Person from Home Assistant')));
  });
});

describe('a list that cannot be read after a change', () => {
  /** unreadable makes every read after the next change fail until it is called off. */
  async function unreadable() {
    const api = await start();
    const [put, approvers] = [api.putApprover.bind(api), api.approvers.bind(api)];
    let fails = false;
    api.approvers = async () => (fails ? Promise.reject(new ApiError('internal', 500)) : approvers());
    api.putApprover = async (...args) => {
      fails = true;
      return put(...args);
    };
    return async () => {
      fails = false;
      api.control.emit({ type: 'approvers.changed' });
      await settled();
    };
  }
  const gone = (service: string) => waitFor(() => expect(card('Markus').querySelector(`[data-service="${service}"]`)).toBeNull());

  it('still shows a device removed, and moves the focus then, not when the list is read', async () => {
    const readable = await unreadable();
    await fireEvent.click(button(device('Markus', 'mobile_app_macbook'), /^Remove .MacBook Pro.$/));
    await gone('mobile_app_macbook');
    await waitFor(() => expect(document.activeElement).toBe(button(device('Markus', 'mobile_app_old_tablet'), /^Remove /)));
    const language = within(card('Alex')).getByLabelText('Notification language');
    language.focus();
    await readable();
    expect(document.activeElement).toBe(language);
  });

  it('still shows a device replaced, and moves the focus then, not when the list is read', async () => {
    const readable = await unreadable();
    const pixel = device('Markus', 'mobile_app_pixel_9');
    await fireEvent.click(button(pixel, 'Use again'));
    await fireEvent.click(button(within(pixel).getByRole('group'), 'Use again'));
    await gone('mobile_app_pixel_9');
    await waitFor(() => expect(document.activeElement).toBe(within(device('Markus', 'mobile_app_pixel_von_markus')).getByRole('switch')));
    const language = within(card('Alex')).getByLabelText('Notification language');
    language.focus();
    await readable();
    expect(document.activeElement).toBe(language);
  });
});

// Home Assistant goes away right after the change is stored (#314): the answer comes without
// the list, and no read works until it is back.
describe('a change stored just before Home Assistant goes away', () => {
  async function goesAway() {
    const api = await start();
    const [put, approvers] = [api.putApprover.bind(api), api.approvers.bind(api)];
    let gone = false;
    api.approvers = async () => (gone ? Promise.reject(new ApiError('unavailable', 503)) : approvers());
    const unlisted = async (...args: Parameters<typeof put>) => {
      gone = true;
      await put(...args);
      return undefined;
    };
    (api as ApiClient).putApprover = unlisted;
    return async () => {
      gone = false;
      api.control.emit({ type: 'approvers.changed' });
      await settled();
    };
  }
  const announced = () => plain(screen.getAllByRole('status').map((s) => s.textContent).join(' '));
  const language = () => within(card('Alex')).getByLabelText<HTMLSelectElement>('Notification language');

  it('shows as saved', async () => {
    const back = await goesAway();
    await fireEvent.change(language(), { target: { value: 'de' } });
    await waitFor(() => expect(announced()).toContain('Alex: saved.'));
    await settled();
    expect(alertOf(card('Alex'))).toBe('');
    expect(language().value).toBe('de');
    await back();
    expect(language().value).toBe('de');
  });

  it('shows a person added', async () => {
    const back = await goesAway();
    await fireEvent.change(within(row()).getByLabelText('Person from Home Assistant'), { target: { value: 'u-guest' } });
    await fireEvent.change(within(row()).getByLabelText('Device'), { target: { value: 'dev-pixel_7-2' } });
    await fireEvent.click(button(row(), 'Add person'));
    await waitFor(() => expect(device('Kim', 'mobile_app_pixel_7')).toBeTruthy());
    await settled();
    expect(alertOf(row())).toBe('');
    expect(card('Kim')).toBeTruthy();
    await back();
    expect(device('Kim', 'mobile_app_pixel_7')).toBeTruthy();
  });
});
