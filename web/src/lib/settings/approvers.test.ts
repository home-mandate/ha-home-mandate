// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import type { Approver, ApproverCandidates, ApproverDevice, ApproverList, CandidateDevice } from '../api/types.ts';
import {
  afterChange,
  ambiguousDevices,
  freeDevices,
  getsCritical,
  isLastCritical,
  isLastReachable,
  newApprover,
  ownDevices,
  phoneOf,
  reachable,
  reachesNobodyElse,
  replacements,
  sameAgain,
  suggestedCritical,
  summary,
  updateOf,
  whileUnreachable,
  withDevice,
  withDeviceCritical,
  withReplacement,
  withoutDevice,
  withUi,
} from './approvers.ts';

const candidates: ApproverCandidates = {
  people: [],
  devices: [
    { service: 'mobile_app_pixel', name: 'Pixel', suggest_critical: true, owner_user_id: 'a', state: 'ok', ambiguous: false, binding: 'dev-pixel' },
    { service: 'mobile_app_mac', name: 'Mac', suggest_critical: false, owner_user_id: 'a', state: 'ok', ambiguous: false, binding: 'dev-mac' },
    { service: 'mobile_app_other', name: 'Other', suggest_critical: true, owner_user_id: 'b', state: 'ok', ambiguous: false, binding: 'dev-other' },
  ],
};

const R = (normal: Approver['reach']['normal'], critical: Approver['reach']['critical']): Approver['reach'] => ({ normal, critical });
const approver = (user: string, reach: Approver['reach'], extra: Partial<Approver> = {}): Approver => ({
  user_id: user,
  name: user,
  devices: [{ service: 'mobile_app_pixel', critical: true, state: 'ok', name: 'Pixel', binding: 'dev-pixel' }],
  ui: false,
  ui_critical: false,
  language: null,
  reach,
  ...extra,
});

describe('approver changes', () => {
  it('takes only the fields of a change from a listed approver', () => {
    const listed = approver('a', R('push', 'push'), {
      devices: [
        { service: 'mobile_app_pixel', critical: true, state: 'ambiguous', name: 'Pixel', blocked_by: 'dev-2' },
        { service: 'mobile_app_mac', critical: false, state: 'missing', name: null },
      ],
    });
    // toStrictEqual: the server refuses every other field, an undefined one would hide it.
    expect(updateOf(listed)).toStrictEqual({
      devices: [
        { service: 'mobile_app_pixel', critical: true },
        { service: 'mobile_app_mac', critical: false },
      ],
      ui: false,
      ui_critical: false,
      language: null,
    });
  });

  it('adds a device with its suggestion and lists only free ones', () => {
    const u = updateOf(approver('a', R('push', 'push')));
    expect(freeDevices(u.devices, candidates).map((d) => d.service)).toEqual(['mobile_app_mac', 'mobile_app_other']);
    const more = withDevice(u, candidates.devices[1] as ApproverCandidates['devices'][number], 'a');
    expect(more.devices).toEqual([
      { service: 'mobile_app_pixel', critical: true },
      { service: 'mobile_app_mac', critical: false, binding: 'dev-mac' },
    ]);
    expect(freeDevices(more.devices, candidates).map((d) => d.service)).toEqual(['mobile_app_other']);
    expect(withoutDevice(more, 'mobile_app_pixel').devices.map((d) => d.service)).toEqual(['mobile_app_mac']);
    expect(withDeviceCritical(more, 'mobile_app_mac', true).devices[1]?.critical).toBe(true);
  });

  it('takes critical requests in the UI away with the UI', () => {
    const u = { ...updateOf(approver('a', R('push', 'push'))), ui: true, ui_critical: true };
    expect(withUi(u, false)).toMatchObject({ ui: false, ui_critical: false });
    expect(withUi({ ...u, ui: false, ui_critical: false }, true)).toMatchObject({ ui: true, ui_critical: false });
  });

  it('switches critical requests on only for the person\'s own device with the suggestion', () => {
    const [pixel, mac, other] = candidates.devices as [ApproverCandidates['devices'][number], ApproverCandidates['devices'][number], ApproverCandidates['devices'][number]];
    expect(suggestedCritical(pixel, 'a')).toBe(true);
    expect(suggestedCritical(mac, 'a')).toBe(false);
    expect(suggestedCritical(other, 'a')).toBe(false); // someone else's phone
    expect(suggestedCritical({ ...pixel, owner_user_id: null }, 'a')).toBe(false); // owner unknown
    expect(ownDevices(candidates.devices, 'b').map((d) => d.service)).toEqual(['mobile_app_other']);
    expect(withDevice(updateOf(approver('a', R('push', 'push'))), other, 'a').devices.at(-1)).toEqual({ service: 'mobile_app_other', critical: false, binding: 'dev-other' });
  });

  it('starts a new person with the chosen device, or only the UI', () => {
    expect(newApprover('b', candidates.devices[2] ?? null).devices).toEqual([{ service: 'mobile_app_other', critical: true, binding: 'dev-other' }]);
    expect(newApprover('b', candidates.devices[0] ?? null).devices).toEqual([{ service: 'mobile_app_pixel', critical: false, binding: 'dev-pixel' }]);
    expect(newApprover('a', null)).toMatchObject({ devices: [], ui: true, ui_critical: false });
  });

  it('does not change the original', () => {
    const a = approver('a', R('push', 'push'));
    const u = updateOf(a);
    withDeviceCritical(u, 'mobile_app_pixel', false);
    expect(u.devices[0]?.critical).toBe(true);
    expect(a.devices[0]?.critical).toBe(true);
  });
});

describe('summary', () => {
  it('says how normal and critical requests reach anyone (decision S9)', () => {
    expect(summary([])).toBe('none');
    expect(summary([approver('a', R('none', 'none'))])).toBe('none');
    expect(summary([approver('a', R('ui', 'ui'))])).toBe('ui_only');
    expect(summary([approver('a', R('push', 'none'))])).toBe('no_critical');
    expect(summary([approver('a', R('push', 'ui'))])).toBe('critical_ui_only');
    expect(summary([approver('a', R('push', 'none')), approver('b', R('ui', 'ui'))])).toBe('critical_ui_only');
    expect(summary([approver('a', R('push', 'none')), approver('b', R('push', 'push'))])).toBe('ok');
  });

  it('counts a person whose devices could not be checked as not reached', () => {
    expect((['push', 'ui', 'none', 'unknown'] as const).filter(reachable)).toEqual(['push', 'ui']);
    expect(summary([approver('a', R('unknown', 'unknown'))])).toBe('none');
    expect(summary([approver('a', R('unknown', 'none')), approver('b', R('ui', 'none'))])).toBe('ui_only');
    expect(summary([approver('a', R('push', 'unknown'))])).toBe('no_critical');
    expect(summary([approver('a', R('push', 'unknown')), approver('b', R('ui', 'ui'))])).toBe('critical_ui_only');
    expect(summary([approver('a', R('unknown', 'unknown')), approver('b', R('push', 'push'))])).toBe('ok');
    const list = [approver('a', R('push', 'push')), approver('b', R('unknown', 'unknown'))];
    expect(isLastReachable(list, 'a')).toBe(true);
    expect(isLastReachable(list, 'b')).toBe(false);
    expect(isLastCritical(list, 'a')).toBe(true);
    expect(isLastCritical(list, 'b')).toBe(false);
    // Of two who are not reached now, neither is "the only one".
    const none = [approver('a', R('unknown', 'unknown')), approver('b', R('unknown', 'none'))];
    expect(isLastReachable(none, 'a')).toBe(false);
    expect(isLastCritical(none, 'a')).toBe(false);
  });

  it('knows when a removal would leave nobody, or nobody for critical requests', () => {
    const list = [approver('a', R('push', 'push')), approver('b', R('none', 'none'))];
    expect(isLastReachable(list, 'a')).toBe(true);
    expect(isLastReachable(list, 'b')).toBe(false);
    expect(isLastReachable([...list, approver('c', R('ui', 'none'))], 'a')).toBe(false);
    expect(isLastCritical(list, 'a')).toBe(true);
    expect(isLastCritical(list, 'b')).toBe(false);
    expect(isLastCritical([...list, approver('c', R('ui', 'ui'))], 'a')).toBe(false);
  });

  it('knows whether anyone else is reached, whether or not this person is', () => {
    const list = [approver('a', R('unknown', 'unknown')), approver('b', R('none', 'unknown'))];
    expect(reachesNobodyElse(list, 'a', 'normal')).toBe(true);
    const more = [...list, approver('c', R('ui', 'none'))];
    expect(reachesNobodyElse(more, 'a', 'normal')).toBe(false);
    expect(reachesNobodyElse(more, 'c', 'normal')).toBe(true);
    expect(reachesNobodyElse(more, 'a', 'critical')).toBe(true);
  });

  it('knows whether critical requests reach the person after a change: only on a device in state ok or chosen now, or in the UI', () => {
    const a = approver('a', R('push', 'push'), {
      devices: [
        { service: 'mobile_app_pixel', critical: true, state: 'ok', name: 'Pixel', binding: 'dev-pixel' },
        { service: 'mobile_app_mac', critical: true, state: 'changed', name: 'Mac', binding: 'dev-mac' },
      ],
    });
    const u = updateOf(a);
    expect(getsCritical(u, a, false)).toBe(true);
    const without = withDeviceCritical(u, 'mobile_app_pixel', false);
    expect(getsCritical(without, a, false)).toBe(false); // the Mac gets nothing
    expect(getsCritical({ ...without, devices: [...without.devices, { service: 'mobile_app_x', critical: true, binding: 'dev-x' }] }, a, false)).toBe(true);
    const ui = { ...without, ui: true, ui_critical: true };
    expect(getsCritical(ui, a, true)).toBe(true);
    expect(getsCritical(ui, a, false)).toBe(false); // only administrators answer there
  });
});

describe('phones of the devices (issue #297)', () => {
  const stored = (service: string, state: ApproverDevice['state'], binding?: string, critical = false): ApproverDevice => ({
    service,
    critical,
    state,
    name: null,
    ...(binding === undefined ? {} : { binding }),
  });
  const phone = (service: string, binding: string, owner = 'a', suggest = false): CandidateDevice => ({
    service,
    name: service,
    suggest_critical: suggest,
    owner_user_id: owner,
    state: 'ok',
    ambiguous: false,
    binding,
  });
  const not = (service: string, state: 'ambiguous' | 'no_device' | 'unsupported'): CandidateDevice => ({
    service,
    name: service,
    suggest_critical: false,
    owner_user_id: null,
    state,
    ambiguous: state === 'ambiguous',
  });
  const offered = (...devices: CandidateDevice[]): ApproverCandidates => ({ people: [], devices });
  const names = (list: readonly CandidateDevice[]) => list.map((d) => d.service);

  it('offers only phones in state ok that the person does not have, by service and by phone', () => {
    const c = offered(phone('new', 'p1'), phone('has', 'p2'), phone('free', 'p3'), not('two', 'ambiguous'), not('none', 'no_device'), not('mute', 'unsupported'));
    expect(names(freeDevices([stored('old', 'changed', 'p1'), stored('has', 'missing', 'p9')], c))).toEqual(['free']);
  });

  it('finds the phone of a device by its binding, or by its service while it has none', () => {
    const c = offered(phone('new', 'p1'), phone('old', 'p2'));
    expect(phoneOf(stored('old', 'changed', 'p1'), c)?.service).toBe('new');
    expect(phoneOf(stored('old', 'missing', 'p9'), c)).toBeUndefined(); // another phone has the service
    expect(phoneOf(stored('old', 'needs_choice'), c)?.binding).toBe('p2');
  });

  it('offers a changed phone again only with its binding and a service of its own', () => {
    const changed = stored('old', 'changed', 'p1');
    const c = offered(phone('new', 'p1'));
    expect(sameAgain(changed, [changed], c)?.service).toBe('new');
    expect(sameAgain(changed, [changed], offered(phone('new', 'p2'), not('old', 'ambiguous')))).toBeUndefined();
    // The service of a device whose phone is gone is free; any other device keeps its own.
    expect(sameAgain(changed, [changed, stored('new', 'missing', 'p2')], c)?.service).toBe('new');
    for (const state of ['ok', 'changed', 'unknown', 'needs_choice', 'unsupported', 'ambiguous'] as const) {
      expect(sameAgain(changed, [changed, stored('new', state, 'p2')], c)).toBeUndefined();
    }
    expect(sameAgain(stored('new', 'ok', 'p1'), [], c)).toBeUndefined();
  });

  it('offers another phone for a device that waits for a choice, never one the person has', () => {
    const c = offered(phone('old', 'p2'), phone('new', 'p1'), phone('has', 'p3'), phone('free', 'p4'), not('two', 'ambiguous'));
    const at = (state: ApproverDevice['state'], binding?: string) => {
      const device = stored('old', state, binding);
      return names(replacements(device, [device, stored('has', 'ok', 'p3')], c));
    };
    // A new phone with the same service takes its place; the changed phone itself is "Use again".
    expect(at('missing', 'p9')).toEqual(['old', 'new', 'free']);
    expect(at('changed', 'p1')).toEqual(['old', 'free']);
    expect(at('unsupported', 'p9')).toEqual(['old', 'new', 'free']);
    expect(at('needs_choice')).toEqual(['old', 'new', 'free']);
    for (const state of ['ok', 'ambiguous', 'no_device', 'unknown'] as const) expect(at(state, 'p9')).toEqual([]);
  });

  it('lists the ambiguous services, but not one whose device says so itself', () => {
    const c = offered(not('two', 'ambiguous'), not('mine', 'ambiguous'), not('waits', 'ambiguous'), not('none', 'no_device'), phone('free', 'p1'));
    expect(names(ambiguousDevices([stored('mine', 'ambiguous', 'p2'), stored('waits', 'needs_choice')], c))).toEqual(['two', 'waits']);
  });

  it('replaces a device in its place in one change; critical stays only for the same phone', () => {
    const before = stored('old', 'changed', 'p1', true);
    const a = approver('a', R('push', 'push'), { devices: [stored('first', 'ok', 'p5'), before, stored('last', 'ok', 'p6')] });
    const kept = [{ service: 'first', critical: false }, { service: 'last', critical: false }];
    const devices = (p: CandidateDevice) => withReplacement(a, before, p)?.devices;
    expect(devices(phone('new', 'p1'))).toStrictEqual([kept[0], { service: 'new', critical: true, binding: 'p1' }, kept[1]]);
    expect(devices(phone('old', 'p2'))).toStrictEqual([kept[0], { service: 'old', critical: false, binding: 'p2' }, kept[1]]);
    expect(devices(phone('ios', 'p3', 'a', true))?.[1]).toStrictEqual({ service: 'ios', critical: true, binding: 'p3' });
    expect(devices(phone('ios', 'p3', 'b', true))?.[1]?.critical).toBe(false); // someone else's
    // Not known whether it is the same phone: as for an added device.
    const waiting = stored('old', 'needs_choice', undefined, true);
    expect(withReplacement({ ...a, devices: [waiting] }, waiting, phone('old', 'p2'))?.devices).toStrictEqual([{ service: 'old', critical: false, binding: 'p2' }]);
  });

  it('gives no change if the device is gone or has another phone meanwhile', () => {
    const before = stored('old', 'changed', 'p1');
    expect(withReplacement(approver('a', R('none', 'none')), before, phone('new', 'p1'))).toBeNull();
    expect(withReplacement(approver('a', R('push', 'none'), { devices: [stored('old', 'ok', 'p2')] }), before, phone('new', 'p1'))).toBeNull();
  });

  it('takes the place of a device whose phone is gone too, if both are as they were', () => {
    const before = stored('old', 'changed', 'p1', true);
    const gone = stored('new', 'missing', 'p2');
    const at = (...devices: ApproverDevice[]) => approver('a', R('none', 'none'), { devices });
    const p = phone('new', 'p1');
    expect(withReplacement(at(before, stored('last', 'ok', 'p6'), gone), before, p, gone)?.devices).toStrictEqual([
      { service: 'new', critical: true, binding: 'p1' },
      { service: 'last', critical: false },
    ]);
    expect(withReplacement(at(before), before, p, gone)).toBeNull();
    expect(withReplacement(at(before, gone), before, p)).toBeNull();
    expect(withReplacement(at(before, stored('new', 'ok', 'p2')), before, p, gone)).toBeNull();
    expect(withReplacement(at(before, stored('new', 'missing', 'p3')), before, p, gone)).toBeNull();
  });

  it('gives no change if the device works again, but one while it is only in another bad state', () => {
    const before = stored('old', 'changed', 'p1');
    const now = (state: ApproverDevice['state']) => withReplacement(approver('a', R('none', 'none'), { devices: [stored('old', state, 'p1')] }), before, phone('new', 'p1'));
    expect(now('ok')).toBeNull();
    expect(now('unknown')?.devices).toStrictEqual([{ service: 'new', critical: false, binding: 'p1' }]);
  });

  it('knows nothing of phones while Home Assistant does not answer; the UI still reaches people', () => {
    const list: ApproverList = {
      approvers: [
        approver('a', R('push', 'push'), { devices: [stored('one', 'ok', 'p1', true), stored('two', 'missing', 'p2')] }),
        approver('b', R('ui', 'none'), { ui: true }),
        approver('c', R('push', 'ui'), { devices: [stored('three', 'ok', 'p3')], ui: true, ui_critical: true }),
      ],
      candidates: offered(phone('one', 'p1')),
      version: '1',
    };
    const shown = whileUnreachable(list);
    expect(shown.approvers.map((a) => a.reach)).toEqual([R('unknown', 'unknown'), R('ui', 'none'), R('unknown', 'ui')]);
    expect(shown.approvers[0]?.devices).toEqual([stored('one', 'unknown', 'p1', true), stored('two', 'unknown', 'p2')]);
    expect(shown).toMatchObject({ candidates: list.candidates, version: '1' });
    expect(list.approvers[0]?.devices[0]?.state).toBe('ok');
  });
});

describe('a stored change without the list', () => {
  const known: ApproverList = {
    approvers: [approver('a', R('push', 'push'), { ui: true }), approver('b', R('push', 'push'))],
    candidates,
    version: '1',
  };
  const change = { ui: false, ui_critical: false, language: null };

  it('shows what was saved, with devices not checked, and nobody else changed', () => {
    const devices = [
      { service: 'mobile_app_pixel', critical: false },
      { service: 'mobile_app_mac', critical: true, binding: 'dev-mac' },
      { service: 'mobile_app_gone', critical: false },
    ];
    const shown = afterChange(known, { user_id: 'a', name: 'other' }, { ...change, devices, language: 'de' });
    expect(shown.approvers[0]).toStrictEqual({
      user_id: 'a',
      name: 'a',
      devices: [
        { service: 'mobile_app_pixel', critical: false, state: 'unknown', name: 'Pixel', binding: 'dev-pixel' },
        { service: 'mobile_app_mac', critical: true, state: 'unknown', name: 'Mac', binding: 'dev-mac' },
        { service: 'mobile_app_gone', critical: false, state: 'unknown', name: null },
      ],
      ui: false,
      ui_critical: false,
      language: 'de',
      reach: R('unknown', 'unknown'),
    });
    expect(shown.approvers[1]).toBe(known.approvers[1]);
    expect(shown).toMatchObject({ candidates, version: '1' });
  });

  it('shows the phone chosen, not the one it replaced under the same service', () => {
    const stored = approver('a', R('none', 'none'), { devices: [{ service: 'mobile_app_pixel', critical: true, state: 'changed', name: 'Old Pixel', binding: 'dev-old' }] });
    const devices = [{ service: 'mobile_app_pixel', critical: false, binding: 'dev-pixel' }];
    const shown = afterChange({ ...known, approvers: [stored] }, stored, { ...change, devices });
    expect(shown.approvers[0]?.devices).toStrictEqual([{ service: 'mobile_app_pixel', critical: false, state: 'unknown', name: 'Pixel', binding: 'dev-pixel' }]);
  });

  it.each([
    [{ devices: [], ui: true, ui_critical: false }, R('ui', 'none')],
    [{ devices: [], ui: true, ui_critical: true }, R('ui', 'ui')],
    [{ devices: [{ service: 'mobile_app_pixel', critical: true }], ui: true, ui_critical: false }, R('ui', 'unknown')],
    [{ devices: [{ service: 'mobile_app_pixel', critical: false }], ui: false, ui_critical: false }, R('unknown', 'none')],
  ])('adds a person, reached as far as is known: %o', (update, reach) => {
    const shown = afterChange(known, { user_id: 'c', name: 'Kim' }, { ...update, language: null });
    expect(shown.approvers).toHaveLength(3);
    expect(shown.approvers[2]).toMatchObject({ user_id: 'c', name: 'Kim', reach });
  });
});
