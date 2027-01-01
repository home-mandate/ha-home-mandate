// SPDX-License-Identifier: AGPL-3.0-or-later

// What the settings say about an approver's devices: name, owner, and why a device gets no
// requests (issue #297). Names come from the app's user: cleaned and cut short.

import type { ApproverCandidates, ApproverDevice, CandidateDevice } from '../api/types.ts';
import { m } from '../i18n.ts';
import { cleanUntrusted, isolate } from '../untrusted.ts';
import { phoneOf } from './approvers.ts';

/** Longest device name shown: the app's user chooses it. */
export const DEVICE_NAME_MAX = 60;

export interface DeviceLabel {
  name: string;
  /** Whose device it is, unless it is the person's own; '' for that. */
  owner: string;
}

/** candidateLabel is how a device to choose is shown to the settings of userId. */
export function candidateLabel(d: CandidateDevice, userId: string, people: ReadonlyMap<string, string>): DeviceLabel {
  const name = cleanUntrusted(d.name, DEVICE_NAME_MAX) || d.service;
  if (d.owner_user_id === userId) return { name, owner: '' };
  const owner = d.owner_user_id ? people.get(d.owner_user_id) : undefined;
  return { name, owner: owner ? m.set_device_of({ person: isolate(owner) }) : m.set_device_unknown_owner() };
}

/** optionLabel is a device to choose in one line. */
export function optionLabel(d: CandidateDevice, userId: string, people: ReadonlyMap<string, string>): string {
  const { name, owner } = candidateLabel(d, userId, people);
  return owner ? `${name} · ${owner}` : name;
}

/** storedLabel is how a device the person has is shown: its own name now, before the candidate's. */
export function storedLabel(d: ApproverDevice, candidates: ApproverCandidates, userId: string, people: ReadonlyMap<string, string>): DeviceLabel {
  const phone = phoneOf(d, candidates);
  const label = phone ? candidateLabel(phone, userId, people) : { name: d.service, owner: '' };
  return { ...label, name: cleanUntrusted(d.name, DEVICE_NAME_MAX) || label.name };
}

/** stateText says why nothing is sent to a device the person has; '' for ok. */
export function stateText(d: ApproverDevice, candidates: ApproverCandidates): string {
  switch (d.state) {
    case 'ok':
      return '';
    case 'missing':
      return m.set_device_state_missing();
    case 'ambiguous':
      return m.set_device_state_ambiguous();
    case 'changed':
      return m.set_device_state_changed();
    case 'no_device':
      return m.set_device_state_no_device({ service: isolate(d.service) });
    case 'unsupported':
      return m.set_device_state_unsupported();
    case 'needs_choice':
      // The candidate knows why no phone was found; it says the same of a service whose phone is disabled.
      return candidates.devices.some((c) => c.service === d.service && c.state === 'no_device')
        ? m.set_device_state_no_phone({ service: isolate(d.service) })
        : m.set_device_state_needs_choice();
    default:
      // unknown, and a state this version does not know.
      return m.set_device_state_unknown();
  }
}
