// SPDX-License-Identifier: AGPL-3.0-or-later

// The approvers section of the settings (decisions F2, S1, S2): what one change does to an
// approver, which devices can still be added, and what the list says as a whole. The
// server checks every save and computes each person's reach; nothing here decides who
// gets a request.

import type {
  Approver,
  ApproverCandidates,
  ApproverDevice,
  ApproverDeviceUpdate,
  ApproverList,
  ApproverReach,
  ApproverUpdate,
  CandidateDevice,
  ReachChannel,
} from '../api/types.ts';

/** At most this many devices per person (internal/approval). */
export const MAX_DEVICES = 5;

/**
 * none: requests reach nobody; ui_only: only in an open Home-Mandate; no_critical: critical
 * ones reach nobody; critical_ui_only: critical ones only in an open Home-Mandate; ok.
 */
export type Summary = 'none' | 'ui_only' | 'no_critical' | 'critical_ui_only' | 'ok';

/**
 * updateOf is an approver as a change: of each device only what a change may say, not what
 * the server found behind it, which it refuses. Without a binding each keeps its phone.
 */
export function updateOf(a: Approver): ApproverUpdate {
  return { devices: a.devices.map(({ service, critical }) => ({ service, critical })), ui: a.ui, ui_critical: a.ui_critical, language: a.language };
}

type Candidate = CandidateDevice;
/** A device a person has: as listed, or as a change names it. */
type Held = Pick<ApproverDeviceUpdate, 'service' | 'binding'>;

/** choosable: only a phone in state ok can be chosen; the server refuses any other. */
export function choosable(devices: readonly Candidate[]): Candidate[] {
  return devices.filter((d) => d.state === 'ok');
}

/** choice is a device of a change that names the phone the administrator chose. */
function choice(device: Candidate, critical: boolean): ApproverDeviceUpdate {
  return { service: device.service, critical, ...(device.binding === undefined ? {} : { binding: device.binding }) };
}

/**
 * suggestedCritical: critical requests start switched on only for the person's own device
 * with the server's suggestion; someone else's device or an unknown owner starts off.
 */
export function suggestedCritical(device: Candidate, userId: string): boolean {
  return device.suggest_critical && device.owner_user_id === userId;
}

/** ownDevices are the person's own devices, as the server knows them. */
export function ownDevices(devices: readonly Candidate[], userId: string): Candidate[] {
  return devices.filter((d) => d.owner_user_id === userId);
}

/** newApprover is what "Add person" saves: a chosen device, or (service null) only the UI. */
export function newApprover(userId: string, device: Candidate | null): ApproverUpdate {
  return device
    ? { devices: [choice(device, suggestedCritical(device, userId))], ui: false, ui_critical: false, language: null }
    : { devices: [], ui: true, ui_critical: false, language: null };
}

/** has tells whether one of devices is the phone of candidate, or has its service. */
function has(devices: readonly Held[], candidate: Candidate): boolean {
  return devices.some((d) => d.service === candidate.service || (d.binding !== undefined && d.binding === candidate.binding));
}

/**
 * freeDevices are the devices the person can be given in addition: a phone they have under
 * another service now is chosen again instead (sameAgain), since each is stored once.
 */
export function freeDevices(devices: readonly Held[], candidates: ApproverCandidates): Candidate[] {
  return choosable(candidates.devices).filter((c) => !has(devices, c));
}

/**
 * phoneOf is the candidate that is the phone of a stored device: the one with its binding,
 * whatever its service is now; for a device without a phone the one with its service.
 */
export function phoneOf(device: ApproverDevice, candidates: ApproverCandidates): Candidate | undefined {
  return choosable(candidates.devices).find((c) => (device.binding === undefined ? c.service === device.service : c.binding === device.binding));
}

const others = (device: ApproverDevice, devices: readonly ApproverDevice[]) => devices.filter((d) => d.service !== device.service);

/** goneHolder is the other device of a person that has the service of phone, if its own phone is gone. */
export function goneHolder(device: ApproverDevice, devices: readonly ApproverDevice[], phone: Candidate): ApproverDevice | undefined {
  return others(device, devices).find((d) => d.service === phone.service && d.state === 'missing');
}

/**
 * sameAgain is the phone of a changed device under the service it has now, if it can be
 * chosen: also under the one of a device whose phone is gone, which it then replaces too.
 */
export function sameAgain(device: ApproverDevice, devices: readonly ApproverDevice[], candidates: ApproverCandidates): Candidate | undefined {
  if (device.state !== 'changed' || device.binding === undefined) return undefined;
  const phone = phoneOf(device, candidates);
  if (!phone) return undefined;
  const gone = goneHolder(device, devices, phone);
  return has(others(device, devices).filter((d) => d !== gone), phone) ? undefined : phone;
}

const REPLACEABLE: ReadonlySet<ApproverDevice['state']> = new Set(['missing', 'needs_choice', 'unsupported', 'changed']);

/**
 * replacements are the other phones that can take the place of a device that gets nothing
 * until someone chooses: also a new one that has the same service.
 */
export function replacements(device: ApproverDevice, devices: readonly ApproverDevice[], candidates: ApproverCandidates): Candidate[] {
  if (!REPLACEABLE.has(device.state)) return [];
  const rest = others(device, devices);
  return choosable(candidates.devices).filter((c) => !has(rest, c) && (device.binding === undefined || c.binding !== device.binding));
}

/**
 * ambiguousDevices are the services several phones have, which cannot be chosen; without
 * those a listed device says so about itself.
 */
export function ambiguousDevices(devices: readonly ApproverDevice[], candidates: ApproverCandidates): Candidate[] {
  return candidates.devices.filter((c) => c.state === 'ambiguous' && !devices.some((d) => d.service === c.service && d.state === 'ambiguous'));
}

/**
 * withReplacement puts a chosen phone in the place of the device seen when it was chosen,
 * as one change. Critical requests stay as they were only for the same phone; for another
 * one they start as for an added device. Null if the person no longer has that device with
 * that phone, or it gets requests again: it changed meanwhile. gone is the device seen then
 * whose place the phone takes as well (goneHolder); it goes with the change, and also has to
 * be as it was.
 */
export function withReplacement(a: Approver, seen: ApproverDevice, phone: Candidate, gone?: ApproverDevice): ApproverUpdate | null {
  const now = a.devices.find((d) => d.service === seen.service);
  if (!now || now.binding !== seen.binding || now.state === 'ok') return null;
  const holder = others(now, a.devices).find((d) => d.service === phone.service);
  if (holder?.service !== gone?.service || holder?.binding !== gone?.binding || (holder && holder.state !== 'missing')) return null;
  const same = now.binding !== undefined && now.binding === phone.binding;
  const chosen = choice(phone, same ? now.critical : suggestedCritical(phone, a.user_id));
  const u = updateOf(a);
  return { ...u, devices: u.devices.filter((d) => d.service !== holder?.service).map((d) => (d.service === seen.service ? chosen : d)) };
}

/** isAnother tells whether a has another phone behind the service of the device or phone seen. */
export function isAnother(a: Approver, seen: Held): boolean {
  return a.devices.some((d) => d.service === seen.service && d.binding !== seen.binding);
}

/**
 * whileUnreachable is the list last read, as far as it holds while Home Assistant does not
 * answer: no phone can be checked, so nothing is sent to any.
 */
export function whileUnreachable(list: ApproverList): ApproverList {
  const reach = (r: ApproverReach): ApproverReach => (r === 'push' ? 'unknown' : r);
  return {
    ...list,
    approvers: list.approvers.map((a) => ({
      ...a,
      devices: a.devices.map((d) => ({ ...d, state: 'unknown' })),
      reach: { normal: reach(a.reach.normal), critical: reach(a.reach.critical) },
    })),
  };
}

/**
 * afterChange is the list last read with a stored change of a person whose answer brought no
 * list: what was saved, with the devices not checked, so nothing counts as reached by push.
 * The next read shows what the server finds. The version stays the one of the list read.
 */
export function afterChange(list: ApproverList, person: { user_id: string; name: string }, u: ApproverUpdate): ApproverList {
  const before = list.approvers.find((a) => a.user_id === person.user_id);
  const devices = u.devices.map((d): ApproverDevice => {
    const stored = before?.devices.find((s) => s.service === d.service && (d.binding === undefined || d.binding === s.binding));
    const known = stored ?? list.candidates.devices.find((c) => c.service === d.service);
    const binding = d.binding ?? known?.binding;
    return { service: d.service, critical: d.critical, state: 'unknown', name: known?.name ?? null, ...(binding === undefined ? {} : { binding }) };
  });
  const reach = (ui: boolean, device: boolean): ApproverReach => (ui ? 'ui' : device ? 'unknown' : 'none');
  const after: Approver = {
    user_id: person.user_id,
    name: before?.name ?? person.name,
    devices,
    ui: u.ui,
    ui_critical: u.ui_critical,
    language: u.language,
    // The server stores the UI channel only for an administrator.
    reach: { normal: reach(u.ui, devices.length > 0), critical: reach(u.ui_critical, devices.some((d) => d.critical)) },
  };
  return { ...list, approvers: before ? list.approvers.map((a) => (a === before ? after : a)) : [...list.approvers, after] };
}

/** phoneKey tells phones to choose apart: by the phone itself, so another one under its service is not it. */
export function phoneKey(d: Candidate): string {
  return d.binding ?? d.service;
}

/** withDevice adds a device for userId, with critical requests as suggestedCritical says. */
export function withDevice(u: ApproverUpdate, device: Candidate, userId: string): ApproverUpdate {
  return { ...u, devices: [...u.devices, choice(device, suggestedCritical(device, userId))] };
}

/** withoutDevice removes a device. */
export function withoutDevice(u: ApproverUpdate, service: string): ApproverUpdate {
  return { ...u, devices: u.devices.filter((d) => d.service !== service) };
}

/** withDeviceCritical switches critical requests for one device. */
export function withDeviceCritical(u: ApproverUpdate, service: string, critical: boolean): ApproverUpdate {
  return { ...u, devices: u.devices.map((d): ApproverDeviceUpdate => (d.service === service ? { ...d, critical } : d)) };
}

/** withUi switches the UI channel; switching it off also ends critical requests there. */
export function withUi(u: ApproverUpdate, ui: boolean): ApproverUpdate {
  return { ...u, ui, ui_critical: ui && u.ui_critical };
}

/** reachable tells whether requests reach a person now: not while it is unknown, when nothing is sent. */
export function reachable(reach: ApproverReach): reach is 'push' | 'ui' {
  return reach === 'push' || reach === 'ui';
}

/** summary says how normal and critical requests reach anyone, from the server's reach (decision S9). */
export function summary(approvers: readonly Approver[]): Summary {
  const best = (kind: 'normal' | 'critical'): ReachChannel =>
    approvers.some((a) => a.reach[kind] === 'push') ? 'push' : approvers.some((a) => a.reach[kind] === 'ui') ? 'ui' : 'none';
  const normal = best('normal');
  const critical = best('critical');
  if (normal === 'none') return 'none';
  if (normal === 'ui') return 'ui_only';
  if (critical === 'none') return 'no_critical';
  return critical === 'ui' ? 'critical_ui_only' : 'ok';
}

/** isLastReachable tells whether userId is the only one requests reach. */
export function isLastReachable(approvers: readonly Approver[], userId: string): boolean {
  return isLast(approvers, userId, 'normal');
}

/** isLastCritical tells whether userId is the only one critical requests reach. */
export function isLastCritical(approvers: readonly Approver[], userId: string): boolean {
  return isLast(approvers, userId, 'critical');
}

function isLast(approvers: readonly Approver[], userId: string, kind: 'normal' | 'critical'): boolean {
  return approvers.some((a) => a.user_id === userId && reachable(a.reach[kind])) && reachesNobodyElse(approvers, userId, kind);
}

/** reachesNobodyElse tells whether requests of a kind reach no one but, at most, userId. */
export function reachesNobodyElse(approvers: readonly Approver[], userId: string, kind: 'normal' | 'critical'): boolean {
  return !approvers.some((a) => a.user_id !== userId && reachable(a.reach[kind]));
}

/**
 * getsCritical tells whether critical requests reach a after the change u: on a device in
 * state ok or one chosen now, or in the UI for an administrator.
 */
export function getsCritical(u: ApproverUpdate, a: Approver, isAdmin: boolean): boolean {
  const works = (d: ApproverDeviceUpdate) => d.binding !== undefined || a.devices.some((s) => s.service === d.service && s.state === 'ok');
  return u.devices.some((d) => d.critical && works(d)) || (isAdmin && u.ui && u.ui_critical);
}
