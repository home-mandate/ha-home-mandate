// SPDX-License-Identifier: AGPL-3.0-or-later

// Two approvers whose devices are in every state (issue #297), with the candidates that
// belong to them (mock option phoneStates).

import { reachOf } from './mock-approvers.ts';
import type { Approver, ApproverDevice, ApproverList, CandidateDevice } from './types.ts';

const markus: ApproverDevice[] = [
  { service: 'mobile_app_iphone_15', critical: true, state: 'ambiguous', name: 'iPhone 15', blocked_by: 'dev-iphone_15-2', binding: 'dev-iphone_15' },
  { service: 'mobile_app_macbook', critical: false, state: 'unsupported', name: 'MacBook Pro', binding: 'dev-macbook' },
  { service: 'mobile_app_old_tablet', critical: false, state: 'needs_choice', name: null },
  { service: 'mobile_app_pixel_7', critical: false, state: 'missing', name: null, binding: 'dev-pixel_7' },
  { service: 'mobile_app_pixel_9', critical: true, state: 'changed', name: 'Pixel von Markus', binding: 'dev-pixel_9' },
];
const alex: ApproverDevice[] = [
  { service: 'mobile_app_command_line', critical: false, state: 'needs_choice', name: null },
  { service: 'mobile_app_iphone', critical: true, state: 'ok', name: 'iPhone von Alex', binding: 'dev-iphone' },
  { service: 'mobile_app_watch', critical: false, state: 'unknown', name: 'Watch', binding: 'dev-watch' },
];

const approver = (user_id: string, name: string, devices: ApproverDevice[], admin: boolean): Approver => {
  const channels = { ui: false, ui_critical: false };
  return { user_id, name, devices, ...channels, language: null, reach: reachOf(devices, channels, admin) };
};

const phone = (service: string, name: string, owner: string | null, binding: string, suggest = false): CandidateDevice => ({
  service,
  name,
  suggest_critical: suggest,
  owner_user_id: owner,
  state: 'ok',
  ambiguous: false,
  binding,
});
const unavailable = (service: string, state: 'ambiguous' | 'no_device' | 'unsupported'): CandidateDevice => ({
  service,
  name: service,
  suggest_critical: false,
  owner_user_id: null,
  state,
  ambiguous: state === 'ambiguous',
});

export const phoneStatesFixture: Omit<ApproverList, 'version'> = {
  approvers: [approver('u-admin', 'Markus', markus, true), approver('u-partner', 'Alex', alex, false)],
  candidates: {
    people: [
      { user_id: 'u-admin', name: 'Markus', is_admin: true },
      { user_id: 'u-partner', name: 'Alex', is_admin: false },
      { user_id: 'u-guest', name: 'Kim', is_admin: false },
    ],
    devices: [
      unavailable('mobile_app_command_line', 'no_device'),
      phone('mobile_app_galaxy_tab', 'Galaxy Tab', null, 'dev-tablet'),
      phone('mobile_app_iphone', 'iPhone von Alex', 'u-partner', 'dev-iphone', true),
      unavailable('mobile_app_iphone_15', 'ambiguous'),
      unavailable('mobile_app_kitchen', 'ambiguous'),
      unavailable('mobile_app_macbook', 'unsupported'),
      // A new phone under the name of the one that is gone.
      phone('mobile_app_pixel_7', 'Pixel 7', 'u-admin', 'dev-pixel_7-2'),
      phone('mobile_app_pixel_von_markus', 'Pixel von Markus', 'u-admin', 'dev-pixel_9'),
    ],
  },
};
