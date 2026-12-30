// SPDX-License-Identifier: AGPL-3.0-or-later

// What the approvers settings say about each device and how a phone is chosen again or
// replaced (issue #297), against the mock client.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { ApiError } from '../../api/client.ts';
import { NOW } from '../../api/fixtures.ts';
import { createMockClient, type MockClient } from '../../api/mock.ts';
import type { ApproverDevice, ApproverList, ApproverTestResult, CandidateDevice } from '../../api/types.ts';
import { BrowserNotifier } from '../../app/notifier.svelte.ts';
import { AppState } from '../../app/state.svelte.ts';
import { setLocale } from '../../paraglide/runtime.js';
import { toasts } from '../../ui/toasts.ts';
import ApproversSection from './ApproversSection.svelte';

beforeEach(() => setLocale('en', { reload: false }));
afterEach(() => {
  cleanup();
  toasts.list().forEach((t) => toasts.dismiss(t.id));
});

/** Isolates around untrusted text are invisible; the texts are compared without them. */
const plain = (text: string | null | undefined) => (text ?? '').replace(/[\u2068\u2069]/g, '').replace(/\s+/g, ' ').trim();
const matcher = (text: string) => (content: string) => plain(content) === text;

async function start(prepare?: (api: MockClient) => void) {
  const api = createMockClient({ now: () => new Date(NOW), phoneStates: true });
  prepare?.(api);
  const app = new AppState(api, () => Date.parse(NOW));
  await app.start();
  render(ApproversSection, { app, notifier: new BrowserNotifier({ hidden: () => true }), bell: false, onbell: () => {} });
  await screen.findByRole('article', { name: 'Markus' });
  return api;
}

/** withList makes the mock answer every list as edit changes it. */
function withList(api: MockClient, edit: (list: ApproverList) => ApproverList) {
  const approvers = api.approvers.bind(api);
  api.approvers = async () => edit(await approvers());
}

const card = (name: string) => screen.getByRole('article', { name });
const device = (person: string, service: string) => {
  const el = card(person).querySelector<HTMLElement>(`[data-service="${service}"]`);
  if (!el) throw new Error(`no device ${service}`);
  return el;
};
const description = (el: Element) =>
  plain((el.getAttribute('aria-describedby') ?? '').split(/\s+/).filter(Boolean).map((id) => document.getElementById(id)?.textContent ?? '').join(' '));
const button = (within_: HTMLElement, name: string) => within(within_).getByRole('button', { name });
const optionsOf = (select: HTMLElement) => [...(select as HTMLSelectElement).options].map((o) => plain(o.textContent));

const PIXEL = 'mobile_app_pixel_9';
const NEW_PIXEL = { service: 'mobile_app_pixel_von_markus', binding: 'dev-pixel_9' };

describe('the state of each device', () => {
  const TEXTS: Record<Exclude<ApproverDevice['state'], 'ok'>, { de: string; en: string }> = {
    missing: {
      de: 'Dieses Telefon gibt es in Home Assistant nicht mehr, oder es ist dort deaktiviert. Rückfragen gehen nicht mehr daran.',
      en: 'This phone is no longer in Home Assistant, or it is disabled there. Requests are not sent to it.',
    },
    ambiguous: {
      de: 'Ein anderes Telefon heißt genauso oder fast genauso. Bis eines davon in der Companion App umbenannt ist, gehen keine Rückfragen an dieses Telefon.',
      en: 'Another phone has the same or nearly the same name. Requests are not sent to this phone until one of them is renamed in the Companion App.',
    },
    changed: {
      de: 'Dieses Telefon meldet sich jetzt unter einem anderen Namen. Bis du es hier neu auswählst, gehen keine Rückfragen daran.',
      en: 'This phone now reports a different name. Requests are not sent to it until you choose it here again.',
    },
    no_device: {
      de: '„mobile_app_x“ ist kein Telefon der Companion App. Rückfragen gehen nicht daran.',
      en: '“mobile_app_x” is not a Companion App phone. Requests are not sent to it.',
    },
    unsupported: {
      de: 'Home Assistant bietet für dieses Telefon keine Benachrichtigungen an. Rückfragen gehen nicht daran.',
      en: 'Home Assistant offers no notifications for this phone. Requests are not sent to it.',
    },
    needs_choice: {
      de: 'Home-Mandate konnte dieses Gerät keinem Telefon eindeutig zuordnen. Bis du hier ein Telefon wählst, gehen keine Rückfragen daran.',
      en: 'Home-Mandate could not match this device to exactly one phone. Requests are not sent to it until you choose a phone here.',
    },
    unknown: {
      de: 'Home Assistant antwortet nicht oder startet noch. So lange gehen keine Rückfragen an dieses Telefon.',
      en: 'Home Assistant is not answering or is still starting. Until then, requests are not sent to this phone.',
    },
  };
  const cases = Object.entries(TEXTS).flatMap(([state, texts]) => (['de', 'en'] as const).map((lang) => [state as keyof typeof TEXTS, lang, texts[lang]] as const));

  it.each(cases)('says for %s in %s why it gets nothing, as the description of the device', async (state, lang, text) => {
    setLocale(lang, { reload: false });
    await start((api) =>
      withList(api, (list) => ({
        ...list,
        approvers: list.approvers.map((a) => (a.user_id === 'u-admin' ? { ...a, devices: [{ service: 'mobile_app_x', critical: false, state, name: 'X', binding: 'dev-x' }] } : a)),
      })),
    );
    const x = device('Markus', 'mobile_app_x');
    expect(description(x)).toBe(text);
    expect(x.querySelector('.state svg[aria-hidden="true"]')).not.toBeNull();
  });

  it('says nothing for a device that gets requests', async () => {
    await start();
    const iphone = device('Alex', 'mobile_app_iphone');
    expect(iphone.hasAttribute('aria-describedby')).toBe(false);
    expect(iphone.querySelector('.state')).toBeNull();
    expect(within(iphone).queryByRole('button', { name: /Use again|Choose another/ })).toBeNull();
  });

  it('says why a device waits for a choice when its service is no phone, and still offers the choice', async () => {
    await start();
    const line = device('Alex', 'mobile_app_command_line');
    expect(description(line)).toBe('“mobile_app_command_line” is not a Companion App phone. Requests are not sent to it.');
    expect(button(line, 'Choose another phone')).toBeTruthy();
  });

  it('offers what helps in each state', async () => {
    await start();
    const offered = (person: string, service: string) =>
      within(device(person, service)).getAllByRole('button').map((b) => plain(b.textContent)).filter(Boolean);
    expect(offered('Markus', PIXEL)).toEqual(['Use again', 'Choose another phone']);
    for (const s of ['mobile_app_macbook', 'mobile_app_old_tablet', 'mobile_app_pixel_7']) expect(offered('Markus', s)).toEqual(['Choose another phone']);
    expect(offered('Markus', 'mobile_app_iphone_15')).toEqual([]); // ambiguous
    expect(offered('Alex', 'mobile_app_watch')).toEqual([]); // unknown
  });

  it('hides the choice when there is no phone to choose', async () => {
    await start((api) => withList(api, (list) => ({ ...list, candidates: { ...list.candidates, devices: [] } })));
    expect(screen.queryByRole('button', { name: /Use again|Choose another/ })).toBeNull();
  });

  it('shows the name the phone has now, cleaned and cut, else the service', async () => {
    await start((api) =>
      withList(api, (list) => ({
        ...list,
        approvers: list.approvers.map((a) => ({ ...a, devices: a.devices.map((d) => (d.service === PIXEL ? { ...d, name: `\u202e${'n'.repeat(80)}` } : d)) })),
      })),
    );
    expect(within(card('Markus')).getByRole('group', { name: `${'n'.repeat(59)}…` })).toBe(device('Markus', PIXEL));
    // The phone that has the service now is another one: neither its name nor its owner.
    expect(within(card('Markus')).getByRole('group', { name: 'mobile_app_pixel_7' })).toBe(device('Markus', 'mobile_app_pixel_7'));
  });
});

describe('the devices offered', () => {
  it('offers only phones that can be chosen, and says why one is not', async () => {
    const api = await start();
    const put = vi.spyOn(api, 'putApprover');
    const alex = card('Alex');
    expect(optionsOf(within(alex).getByLabelText('Device'))).toEqual(['Galaxy Tab · Owner unknown', 'Pixel 7 · Device of Markus', 'Pixel von Markus · Device of Markus']);
    const hint = 'Several phones are called “mobile_app_kitchen”. Rename one of them in the Companion App to choose it.';
    expect(within(alex).getByText(matcher(hint))).toBeTruthy();
    expect(within(alex).getByText(matcher(hint.replace('kitchen', 'iphone_15')))).toBeTruthy();
    // Markus's own ambiguous iPhone says so itself.
    expect(within(card('Markus')).queryByText(matcher(hint.replace('kitchen', 'iphone_15')))).toBeNull();
    await fireEvent.click(button(alex, 'Add device'));
    await waitFor(() => expect(put).toHaveBeenCalled());
    expect(put.mock.calls[0]?.[1].devices.at(-1)).toEqual({ service: 'mobile_app_galaxy_tab', critical: false, binding: 'dev-tablet' });
  });

  it('says it in German too, and adds a person with the binding of their phone', async () => {
    setLocale('de', { reload: false });
    const api = await start((api) =>
      withList(api, (list) => ({ ...list, candidates: { ...list.candidates, devices: list.candidates.devices.map((d) => (d.binding === 'dev-tablet' ? { ...d, owner_user_id: 'u-guest' } : d)) } })),
    );
    const put = vi.spyOn(api, 'putApprover');
    const add = screen.getByRole('group', { name: 'Person hinzufügen' });
    const hint = 'Mehrere Telefone heißen „mobile_app_kitchen“. Benenne eines davon in der Companion App um, dann kannst du es auswählen.';
    expect(within(add).queryByText(matcher(hint))).toBeNull(); // nobody chosen yet
    await fireEvent.change(within(add).getByLabelText('Person aus Home Assistant'), { target: { value: 'u-guest' } });
    expect(within(add).getByText(matcher(hint))).toBeTruthy();
    expect(optionsOf(within(add).getByLabelText('Gerät')).some((o) => /kitchen|macbook|command_line/.test(o))).toBe(false);
    await fireEvent.click(button(add, 'Person hinzufügen'));
    await waitFor(() => expect(put).toHaveBeenCalled());
    expect(put.mock.calls[0]?.slice(0, 2)).toEqual(['u-guest', { devices: [{ service: 'mobile_app_galaxy_tab', critical: false, binding: 'dev-tablet' }], ui: false, ui_critical: false, language: null }]);
  });

  it('does not say that there is no phone when several have one name', async () => {
    await start((api) => withList(api, (list) => ({ ...list, candidates: { ...list.candidates, devices: list.candidates.devices.filter((d) => d.ambiguous) } })));
    const add = screen.getByRole('group', { name: 'Add person' });
    await fireEvent.change(within(add).getByLabelText('Person from Home Assistant'), { target: { value: 'u-guest' } });
    expect(within(add).getByText(/mobile_app_kitchen/)).toBeTruthy();
    expect(within(add).queryByText(/No phone with/)).toBeNull();
    expect(within(add).queryByLabelText('Device')).toBeNull();
  });
});

describe('using a changed phone again', () => {
  it.each([
    ['en', 'Use again', 'Send requests for Markus to “Pixel von Markus” (mobile_app_pixel_von_markus)? Check that it is this person\'s phone.', 'Cancel'],
    ['de', 'Wieder verwenden', 'Rückfragen für Markus an „Pixel von Markus“ (mobile_app_pixel_von_markus) senden? Prüfe, dass es das Telefon dieser Person ist.', 'Abbrechen'],
  ] as const)('asks first (%s), then replaces it in one change and keeps critical requests', async (lang, again, question, cancel) => {
    setLocale(lang, { reload: false });
    const api = await start();
    const put = vi.spyOn(api, 'putApprover');
    await fireEvent.click(button(device('Markus', PIXEL), again));
    const ask = within(device('Markus', PIXEL)).getByRole('group');
    expect(plain(document.getElementById(ask.getAttribute('aria-labelledby') ?? '')?.textContent)).toBe(question);
    await waitFor(() => expect(document.activeElement).toBe(button(ask, cancel)));
    await fireEvent.click(button(ask, cancel));
    await waitFor(() => expect(document.activeElement).toBe(button(device('Markus', PIXEL), again)));
    expect(put).not.toHaveBeenCalled();

    await fireEvent.click(button(device('Markus', PIXEL), again));
    await fireEvent.click(button(within(device('Markus', PIXEL)).getByRole('group'), again));
    await waitFor(() => expect(card('Markus').querySelector(`[data-service="${NEW_PIXEL.service}"]`)).not.toBeNull());
    expect(put).toHaveBeenCalledTimes(1);
    const sent = put.mock.calls[0]?.[1].devices ?? [];
    expect(sent.map((d) => d.service)).toEqual(['mobile_app_iphone_15', 'mobile_app_macbook', 'mobile_app_old_tablet', 'mobile_app_pixel_7', NEW_PIXEL.service]);
    expect(sent.at(-1)).toEqual({ ...NEW_PIXEL, critical: true });
    expect(sent.slice(0, -1).every((d) => !('binding' in d))).toBe(true);
    // The focus stays in the device that took its place.
    await waitFor(() => expect(document.activeElement).toBe(within(device('Markus', NEW_PIXEL.service)).getByRole('switch')));
    expect(device('Markus', NEW_PIXEL.service).hasAttribute('aria-describedby')).toBe(false);
  });

  it('keeps the question while the list reloads, and says when it is out of date', async () => {
    const api = await start();
    await fireEvent.click(button(device('Markus', PIXEL), 'Use again'));
    api.control.renamePhone('dev-pixel_9', 'mobile_app_third_name', 'Third name');
    await waitFor(() => expect(within(card('Markus')).getByRole('group', { name: 'Third name' })).toBeTruthy());
    const ask = within(device('Markus', PIXEL)).getByRole('group');
    expect(plain(ask.textContent)).toContain('(mobile_app_pixel_von_markus)');
    await fireEvent.click(button(ask, 'Use again'));
    await waitFor(() => expect(within(card('Markus')).getByRole('alert').textContent).toContain('Someone else changed the approvers meanwhile'));
    expect(device('Markus', PIXEL).querySelector('.state')).not.toBeNull();
  });

  it('is a conflict when the device was replaced meanwhile', async () => {
    const api = await start();
    await fireEvent.click(button(device('Markus', PIXEL), 'Use again'));
    const put = vi.spyOn(api, 'putApprover');
    // Another administrator removed the device; this page has not heard of it yet.
    const list = await api.approvers();
    await api.putApprover('u-admin', { devices: [{ service: 'mobile_app_pixel_7', critical: false }], ui: false, ui_critical: false, language: null }, list.version);
    await fireEvent.click(button(within(device('Markus', PIXEL)).getByRole('group'), 'Use again'));
    await waitFor(() => expect(within(card('Markus')).getByRole('alert').textContent).toContain('Someone else changed the approvers meanwhile'));
    expect((await api.approvers()).approvers[0]?.devices.map((d) => d.service)).toEqual(['mobile_app_pixel_7']);
    expect(put.mock.calls.length).toBeLessThanOrEqual(2);
  });
});

describe('choosing another phone', () => {
  const open = async (service: string, person = 'Markus') => {
    await fireEvent.click(button(device(person, service), 'Choose another phone'));
    return within(device(person, service)).getByRole('group', { name: 'Choose another phone' });
  };

  it('offers the phones the person does not have, this person\'s with the same service first', async () => {
    const api = await start();
    const put = vi.spyOn(api, 'putApprover');
    const choice = await open('mobile_app_pixel_7');
    const select = within(choice).getByLabelText('Device') as HTMLSelectElement;
    await waitFor(() => expect(document.activeElement).toBe(select));
    expect(optionsOf(select)).toEqual(['Galaxy Tab · Owner unknown (mobile_app_galaxy_tab)', 'iPhone von Alex · Device of Alex (mobile_app_iphone)', 'Pixel 7 (mobile_app_pixel_7)']);
    expect(select.value).toBe('dev-pixel_7-2');
    expect(plain(choice.textContent)).toContain('Send requests for Markus to “Pixel 7” (mobile_app_pixel_7)?');
    await fireEvent.click(button(choice, 'Apply'));
    await waitFor(() => expect(device('Markus', 'mobile_app_pixel_7').querySelector('.state')).toBeNull());
    expect(put.mock.calls[0]?.[1].devices[3]).toEqual({ service: 'mobile_app_pixel_7', critical: false, binding: 'dev-pixel_7-2' });
    expect(document.activeElement).toBe(within(device('Markus', 'mobile_app_pixel_7')).getByRole('switch'));
  });

  it('names the owner of someone else\'s phone, and starts it without critical requests', async () => {
    const api = await start();
    const put = vi.spyOn(api, 'putApprover');
    const choice = await open(PIXEL);
    await fireEvent.change(within(choice).getByLabelText('Device'), { target: { value: 'dev-iphone' } });
    expect(within(choice).getByText(matcher('Device of Alex'))).toBeTruthy();
    // Alex still gets critical requests: nothing to warn of.
    expect(plain(choice.textContent)).not.toContain('Afterwards critical requests reach nobody');
    await fireEvent.click(button(choice, 'Apply'));
    await waitFor(() => expect(put).toHaveBeenCalled());
    expect(put.mock.calls[0]?.[1].devices.at(-1)).toEqual({ service: 'mobile_app_iphone', critical: false, binding: 'dev-iphone' });
  });

  it('preselects no phone of someone else, and applies nothing until one is chosen', async () => {
    const api = await start();
    const put = vi.spyOn(api, 'putApprover');
    const choice = await open('mobile_app_command_line', 'Alex');
    expect((within(choice).getByLabelText('Device') as HTMLSelectElement).value).toBe('');
    await fireEvent.click(button(choice, 'Apply'));
    expect(put).not.toHaveBeenCalled();
    await fireEvent.click(button(choice, 'Cancel'));
    await waitFor(() => expect(document.activeElement).toBe(button(device('Alex', 'mobile_app_command_line'), 'Choose another phone')));
  });

  it('warns when critical requests would reach nobody with the other phone', async () => {
    await start((api) => withList(api, (list) => ({ ...list, approvers: list.approvers.filter((a) => a.user_id === 'u-admin') })));
    const choice = await open(PIXEL);
    await fireEvent.change(within(choice).getByLabelText('Device'), { target: { value: 'dev-tablet' } });
    expect(plain(choice.textContent)).toContain('Afterwards critical requests reach nobody and are declined.');
  });

  it('keeps the choice when the phone cannot be chosen for a while', async () => {
    let away = false;
    const api = await start((api) =>
      withList(api, (list) => {
        const off = (d: CandidateDevice): CandidateDevice => ({ service: d.service, name: d.service, suggest_critical: false, owner_user_id: null, state: 'unsupported', ambiguous: false });
        return away ? { ...list, candidates: { ...list.candidates, devices: list.candidates.devices.map(off) } } : list;
      }),
    );
    const choice = await open('mobile_app_pixel_7');
    const select = within(choice).getByLabelText('Device') as HTMLSelectElement;
    await fireEvent.change(select, { target: { value: 'dev-tablet' } });
    away = true;
    api.control.emit({ type: 'approvers.changed' });
    await waitFor(() => expect(select.options).toHaveLength(1));
    expect(select.value).toBe('dev-tablet');
    expect(plain(choice.textContent)).toContain('“Galaxy Tab” (mobile_app_galaxy_tab)');
  });
});

describe('reach while devices cannot be checked', () => {
  const unknown = (others: 'none' | 'push') => (api: MockClient) =>
    withList(api, (list) => ({
      ...list,
      approvers: list.approvers.map((a) => ({ ...a, reach: a.user_id === 'u-partner' ? { normal: 'unknown', critical: 'none' } : { normal: others, critical: others } })),
    }));

  it.each([
    ['en', 'Gets no requests right now: devices cannot be checked', 'Remove Alex', 'Home-Mandate cannot check right now whether Alex gets requests, and they reach nobody else.', 'Remove anyway'],
    ['de', 'Bekommt gerade keine Rückfragen: Geräte nicht prüfbar', 'Alex entfernen', 'Im Moment lässt sich nicht prüfen, ob Alex Rückfragen bekommt, und sonst erreichen sie niemanden.', 'Trotzdem entfernen'],
  ] as const)('says so (%s) and asks before removing the person if nobody else is reached', async (lang, pill, remove, question, confirm) => {
    setLocale(lang, { reload: false });
    const api = await start(unknown('none'));
    const deleted = vi.spyOn(api, 'deleteApprover');
    const alex = card('Alex');
    expect(within(alex).getByText(pill)).toBeTruthy();
    await fireEvent.click(within(alex).getByText((c, el) => el?.tagName === 'SPAN' && plain(c) === remove));
    const ask = within(alex).getByText(matcher(question));
    expect(deleted).not.toHaveBeenCalled();
    await fireEvent.click(button(ask.parentElement as HTMLElement, confirm));
    await waitFor(() => expect(deleted).toHaveBeenCalled());
  });

  it('asks nothing if requests reach someone else', async () => {
    const api = await start(unknown('push'));
    const deleted = vi.spyOn(api, 'deleteApprover');
    await fireEvent.click(within(card('Alex')).getByText((c) => plain(c) === 'Remove Alex'));
    await waitFor(() => expect(deleted).toHaveBeenCalled());
  });
});

describe('the test notification', () => {
  const result = (...sent: boolean[]): ApproverTestResult => ({ devices: sent.map((s, i) => ({ service: `mobile_app_${i}`, state: s ? 'ok' : 'changed', sent: s })) });
  it.each([
    ['en', result(true, true), 'success', 'Test notification sent to Alex.'],
    ['en', result(true, false, true), 'error', 'Test notification sent to 2 of 3 devices of Alex.'],
    ['de', result(true, false, true), 'error', 'Testnachricht an 2 von 3 Geräten von Alex gesendet.'],
    ['en', result(false), 'error', 'The test notification couldn’t be sent.'],
    ['en', new ApiError('unavailable', 503), 'error', 'The test notification couldn’t be sent.'],
  ] as const)('says in %s how many devices got it', async (lang, answer, kind, text) => {
    setLocale(lang, { reload: false });
    await start((api) => void (api.testApprover = async () => (answer instanceof ApiError ? Promise.reject(answer) : answer)));
    await fireEvent.click(button(card('Alex'), lang === 'de' ? 'Test senden' : 'Send test'));
    await waitFor(() => expect(toasts.list().map((t) => [t.kind, plain(t.text)])).toEqual([[kind, text]]));
  });
});

it('shows a phone renamed in the app without a reload, and keeps what is being chosen', async () => {
  const api = await start();
  const add = screen.getByRole('group', { name: 'Add person' });
  await fireEvent.change(within(add).getByLabelText('Person from Home Assistant'), { target: { value: 'u-guest' } });
  await fireEvent.change(within(add).getByLabelText('Device'), { target: { value: 'mobile_app_pixel_7' } });
  await fireEvent.change(within(card('Alex')).getByLabelText('Device'), { target: { value: 'mobile_app_pixel_7' } });
  api.control.renamePhone('dev-iphone', 'mobile_app_alex_neu', 'Alex neu');
  await waitFor(() => expect(within(card('Alex')).getByRole('group', { name: 'Alex neu' })).toBeTruthy());
  expect(button(device('Alex', 'mobile_app_iphone'), 'Use again')).toBeTruthy();
  expect((within(add).getByLabelText('Person from Home Assistant') as HTMLSelectElement).value).toBe('u-guest');
  expect((within(add).getByLabelText('Device') as HTMLSelectElement).value).toBe('mobile_app_pixel_7');
  expect((within(card('Alex')).getByLabelText('Device') as HTMLSelectElement).value).toBe('mobile_app_pixel_7');
});
