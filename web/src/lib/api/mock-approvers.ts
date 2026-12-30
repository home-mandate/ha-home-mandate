// SPDX-License-Identifier: AGPL-3.0-or-later

// The approvers of the mock: who may approve after an admission with a template
// (GET api/templates/{name}/approvers), as the server works it out (internal/admission
// ApproversFor, internal/approval ReachOf), and what saving an approver does
// (internal/api/approvers.go). Only for the mock: the server is the authority.

import { isCritical } from '../engine/vocabulary.ts';
import { APPROVERS_PLACEHOLDER } from '../mandate/placeholder.ts';
import { ApiError } from './client.ts';
import type {
  ApprovalCoverage,
  Approver,
  ApproverCandidates,
  ApproverDevice,
  ApproverList,
  ApproverReach,
  ApproverUpdate,
  CandidateDevice,
  MandateDraft,
  Rule,
  TemplateApprovers,
} from './types.ts';

export interface PreviewInput {
  draft: MandateDraft;
  /** Who the placeholder stands for: the admitting human, then the approvers set up. */
  placeholder: readonly string[];
  approvers: readonly Approver[];
  /** Names from Home Assistant by user ID. */
  names: Readonly<Record<string, string>>;
  self: string;
  serviceUser: string;
  /** Home Assistant cannot be asked: everyone set up is unknown. */
  haDown: boolean;
}

function expand(list: readonly string[] | undefined, placeholder: readonly string[]): string[] | undefined {
  if (list === undefined) return undefined;
  return [...new Set(list.flatMap((a) => (a === APPROVERS_PLACEHOLDER ? placeholder : [a])).filter((a) => a !== ''))];
}

/** What a rule's actions can lead to: ordinary and critical requests. */
function asks(rule: Rule): { normal: boolean; critical: boolean } {
  const category = rule.resource.category;
  return {
    normal: rule.actions.some((a) => a === '*' || category === undefined || !isCritical(category, a)),
    critical: rule.actions.some((a) => isCritical(category, a)),
  };
}

function coverage(lists: readonly (readonly string[])[], reach: (user: string) => ApproverReach): ApprovalCoverage {
  if (lists.length === 0) return 'not_needed';
  const states = lists.map((list): ApprovalCoverage => {
    const all = list.map(reach);
    if (all.some((r) => r === 'push' || r === 'ui')) return 'reachable';
    return all.includes('unknown') ? 'unknown' : 'nobody';
  });
  if (states.includes('nobody')) return 'nobody';
  return states.includes('unknown') ? 'unknown' : 'reachable';
}

export function previewApprovers(input: PreviewInput): TemplateApprovers {
  const { draft, placeholder } = input;
  const general = expand(draft.approval.approvers, placeholder) ?? [];
  const people = new Set(general);
  const normal: string[][] = [];
  const critical: string[][] = [];
  let demoted = false;
  for (const rule of draft.rules) {
    const own = expand(rule.approval?.approvers, placeholder);
    own?.forEach((p) => people.add(p));
    const kinds = asks(rule);
    if (rule.decision === 'ask') {
      if (kinds.normal) normal.push(own ?? general);
      if (kinds.critical) critical.push(own ?? general);
    } else if (rule.decision === 'allow' && kinds.critical && rule.allow_critical !== true) {
      demoted = true;
    }
  }
  if (demoted) critical.push(general);
  const reachOf = (user: string): { normal: ApproverReach; critical: ApproverReach } => {
    const set = input.approvers.find((a) => a.user_id === user);
    if (!set || user === input.serviceUser) return { normal: 'none', critical: 'none' };
    return input.haDown ? { normal: 'unknown', critical: 'unknown' } : set.reach;
  };
  return {
    people: [...people].map((user) => ({
      user_id: user,
      name: input.haDown ? null : (input.names[user] ?? null),
      ...reachOf(user),
      self: user === input.self,
      service: user === input.serviceUser,
    })),
    normal: coverage(normal, (u) => reachOf(u).normal),
    critical: coverage(critical, (u) => reachOf(u).critical),
  };
}

const MAX_DEVICES = 5;
const SERVICE = /^[a-z0-9_]{1,64}$/;

function invalid(field: string): never {
  throw new ApiError('invalid_input', 400, field);
}

/** As the server's decoder: a field a change does not have is refused, not ignored. */
function checkFields(value: object, known: readonly string[]): void {
  const other = Object.keys(value).find((k) => !known.includes(k));
  if (other !== undefined) invalid(`/${other}`);
}

/** checkApprover applies the server's rules for saving an approver (decision F2). */
function checkApprover(update: ApproverUpdate, admin: boolean): void {
  checkFields(update, ['devices', 'ui', 'ui_critical', 'language']);
  for (const d of update.devices) checkFields(d, ['service', 'critical', 'binding']);
  const services = update.devices.map((d) => d.service);
  if (services.length > MAX_DEVICES || new Set(services).size !== services.length) invalid('/devices');
  if (services.some((s) => !SERVICE.test(s))) invalid('/devices');
  if (services.length === 0 && !update.ui) invalid('/devices');
  if (update.ui_critical && !update.ui) invalid('/ui_critical');
  if (update.ui && !admin) invalid('/ui');
}

const REPLACEABLE: ReadonlySet<ApproverDevice['state']> = new Set(['missing', 'changed', 'needs_choice']);

/**
 * listedDevices are the devices of a change as the server lists them afterwards: a device
 * the person has keeps what is behind it unless the change names its phone; a new one is
 * its candidate's. A binding that is not the candidate's is a conflict, and so is one for a
 * service whose stored phone is not missing, changed or waiting for a choice. One phone is
 * stored once.
 */
function listedDevices(update: ApproverUpdate, stored: readonly ApproverDevice[], candidates: readonly CandidateDevice[]): ApproverDevice[] {
  const devices = update.devices.map(({ service, critical, binding }): ApproverDevice => {
    const candidate = candidates.find((c) => c.service === service);
    const before = stored.find((d) => d.service === service);
    if (binding === undefined && before) return { ...before, critical };
    if (binding !== undefined) {
      const another = before?.binding !== undefined && before.binding !== binding && !REPLACEABLE.has(before.state);
      if (candidate?.state !== 'ok' || candidate.binding !== binding || another) throw new ApiError('conflict', 409);
    }
    if (candidate?.state !== 'ok') return invalid('/devices');
    return { service, critical, state: 'ok', name: candidate.name, ...(candidate.binding === undefined ? {} : { binding: candidate.binding }) };
  });
  const bindings = devices.flatMap((d) => d.binding ?? []);
  if (new Set(bindings).size !== bindings.length) invalid('/devices');
  return devices;
}

/**
 * reachOf is what the server reports per kind of request (decision S9): by push when a
 * device in state ok gets it, else in the UI for an admin (critical only with ui_critical),
 * else unknown while a device cannot be checked, else none.
 */
export function reachOf(devices: readonly ApproverDevice[], update: Pick<ApproverUpdate, 'ui' | 'ui_critical'>, admin: boolean): Approver['reach'] {
  const ui = update.ui && admin;
  const by = (asked: readonly ApproverDevice[], inUi: boolean): ApproverReach => {
    if (asked.some((d) => d.state === 'ok')) return 'push';
    if (inUi) return 'ui';
    return asked.some((d) => d.state === 'unknown') ? 'unknown' : 'none';
  };
  return { normal: by(devices, ui), critical: by(devices.filter((d) => d.critical), ui && update.ui_critical) };
}

/** listedApprover is person after the change update, as the server lists them; it throws what the server answers otherwise. */
export function listedApprover(
  person: ApproverCandidates['people'][number],
  update: ApproverUpdate,
  stored: readonly ApproverDevice[],
  candidates: readonly CandidateDevice[],
): Approver {
  checkApprover(update, person.is_admin);
  // Sorted by service, as the server lists them.
  const devices = listedDevices(update, stored, candidates).sort((a, b) => (a.service < b.service ? -1 : 1));
  return { user_id: person.user_id, name: person.name, ...update, devices, reach: reachOf(devices, update, person.is_admin) };
}

/** renamedPhone is the list after the phone with binding registered under another name. */
export function renamedPhone(list: Omit<ApproverList, 'version'>, binding: string, service: string, name: string): Omit<ApproverList, 'version'> {
  const renamed = (d: ApproverDevice): ApproverDevice => (d.binding === binding ? { ...d, name, state: d.service === service ? 'ok' : 'changed' } : d);
  return {
    approvers: list.approvers.map((a) => {
      const devices = a.devices.map(renamed);
      const admin = list.candidates.people.some((p) => p.user_id === a.user_id && p.is_admin);
      return { ...a, devices, reach: reachOf(devices, a, admin) };
    }),
    candidates: { ...list.candidates, devices: list.candidates.devices.map((d) => (d.binding === binding ? { ...d, service, name } : d)) },
  };
}
