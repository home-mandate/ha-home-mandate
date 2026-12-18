// SPDX-License-Identifier: AGPL-3.0-or-later

// Texts of an audit entry (design README 6.8): what happened with a request, kept apart
// from the decision ("allowed, but failed" exists), the event names, the reason codes in
// plain words and who answered an approval, where and how fast.

import type { ApprovalCause, AuditEntry, AuditEvent, Reason } from '../api/types.ts';
import { m } from '../i18n.ts';
import { cleanUntrusted, isolate } from '../untrusted.ts';
import { knownReason, refusalReason } from './not-executed.ts';

export interface Outcome {
  tone: 'positive' | 'danger' | 'warning' | 'ask';
  text: string;
  /** Why, e.g. the rate limit or the error from Home Assistant; null if the text says it. */
  why: string | null;
}

const SEPARATOR = ' · ';
const MAX_ERROR = 200;

const EVENTS: Record<AuditEvent, () => string> = {
  decision: () => m.event_decision(),
  'agent.registered': () => m.event_agent_approved(),
  'agent.revoked': () => m.event_agent_revoked(),
  'agent.reconnected': () => m.event_agent_reconnected(),
  'agent.removed': () => m.event_agent_removed(),
  'mandate.created': () => m.event_mandate_created(),
  'mandate.updated': () => m.event_mandate_changed(),
  'mandate.revoked': () => m.event_mandate_revoked(),
  'mandate.removed': () => m.event_mandate_removed(),
  'mandate.proposed': () => m.event_mandate_proposed(),
  'mandate.discarded': () => m.event_mandate_discarded(),
  'emergency_stop.activated': () => m.event_estop_on(),
  'emergency_stop.released': () => m.event_estop_off(),
  'auth.rejected': () => m.event_login_rejected(),
  'log.truncated': () => m.event_log_pruned(),
  'log.checkpoint': () => m.event_log_checkpoint(),
  'directory.changed': () => m.event_directory_changed(),
  'template.changed': () => m.event_template_changed(),
  'approver.changed': () => m.event_approver_changed(),
  'config.changed': () => m.event_config_changed(),
  'log.exported': () => m.event_log_exported(),
  'agent.bound': () => m.event_agent_bound(),
  'credentials.withdrawn': () => m.event_credentials_withdrawn(),
  'cert.unexpected': () => m.event_cert_unexpected(),
  'cert.acknowledged': () => m.event_cert_acknowledged(),
  'ct.status': () => m.event_ct_status(),
};

const REASONS: Record<Reason, () => string> = {
  no_mandate: () => m.code_no_mandate(),
  ambiguous_mandate: () => m.code_ambiguous_mandate(),
  invalid_mandate: () => m.code_invalid_mandate(),
  invalid_request: () => m.code_invalid_request(),
  unknown_resource: () => m.code_unknown_resource(),
  unknown_category: () => m.code_unknown_category(),
  unknown_action: () => m.code_unknown_action(),
  revoked: () => m.code_revoked(),
  not_yet_valid: () => m.code_not_yet_valid(),
  expired: () => m.code_expired(),
  no_match: () => m.code_no_match(),
  critical_demotion: () => m.code_critical_demotion(),
  rule: () => m.code_rule(),
};

/** eventLabel names an event; one the UI does not know (of a later audit version) is shown cleaned. */
export function eventLabel(event: AuditEvent): string {
  return Object.hasOwn(EVENTS, event) ? EVENTS[event]() : cleanUntrusted(event);
}

/** reasonText explains a reason code; a code the UI does not know is shown cleaned. */
export function reasonText(reason: Reason): string {
  const text = REASONS[reason] as (() => string) | undefined;
  return text ? text() : cleanUntrusted(reason);
}

/** person is who answered, isolated: a right-to-left name cannot reorder the sentence. */
function person(approval: NonNullable<AuditEntry['approval']>): string {
  return isolate(approval.by_name ?? approval.by ?? '');
}

/** outcomeOf says what happened with a request; null for administrative events. */
export function outcomeOf(entry: AuditEntry): Outcome | null {
  if (entry.event !== 'decision') return null;
  const result = entry.result;
  const approval = entry.approval;
  if (!result) return { tone: 'ask', text: m.result_pending(), why: null };
  switch (result.status) {
    case 'executed':
      return {
        tone: 'positive',
        text: m.result_executed(),
        why: approval?.outcome === 'approved' ? m.result_approved_by({ person: person(approval) }) : null,
      };
    case 'failed':
      return failedOutcome(result.error);
    case 'denied':
      break;
  }
  if (approval?.outcome === 'cancelled') return cancelledOutcome(approval.cause);
  switch (result.denied_by) {
    case 'emergency_stop':
      return { tone: 'danger', text: m.result_estop(), why: null };
    case 'rate_limit':
      return { tone: 'danger', text: m.result_denied(), why: m.reason_rate() };
    case 'authentication':
      if (approval?.outcome === 'approved') return approvedRefused(result);
      return { tone: 'danger', text: m.result_denied(), why: m.reason_auth() };
    case 'approval':
      switch (approval?.outcome) {
        case 'rejected':
          return { tone: 'danger', text: m.result_declined_by({ person: person(approval) }), why: null };
        case 'timeout':
          return { tone: 'danger', text: m.result_timeout(), why: null };
        case 'invalid_response':
          return { tone: 'warning', text: m.result_invalid(), why: null };
        case 'approved':
          return approvedRefused(result);
        default:
          if (result.error === 'approval_duplicate') return { tone: 'danger', text: m.result_denied(), why: m.reason_duplicate() };
          if (result.error === 'already_executed') return { tone: 'danger', text: m.result_denied(), why: m.reason_already_executed() };
          return { tone: 'danger', text: m.result_denied(), why: m.reason_approval() };
      }
    default:
      if (approval?.outcome === 'approved') return approvedRefused(result);
      return { tone: 'danger', text: m.result_denied(), why: m.reason_mandate() };
  }
}

/** failedOutcome: allowed or approved, but not carried out; an unknown error is shown cleaned. */
function failedOutcome(error: string | undefined): Outcome {
  const known = error === undefined ? null : knownReason(error);
  if (known !== null) return { tone: error === 'ha_error' ? 'danger' : 'warning', text: m.result_failed(), why: known };
  return { tone: 'danger', text: m.result_failed(), why: error ? cleanUntrusted(error, MAX_ERROR) : null };
}

/** approvedRefused: a person approved, and the request was refused before it was executed (issue #263). */
function approvedRefused(result: NonNullable<AuditEntry['result']>): Outcome {
  return { tone: 'warning', text: m.request_page_not_executed(), why: refusalReason(result.denied_by, result.error) };
}

/** cancelledOutcome: a request that ended before anyone answered, by its cause. */
function cancelledOutcome(cause: ApprovalCause | undefined): Outcome {
  switch (cause) {
    case 'emergency_stop':
      return { tone: 'danger', text: m.result_estop(), why: null };
    case 'revoked':
      return { tone: 'danger', text: m.result_revoked(), why: null };
    case 'interrupted':
      return { tone: 'warning', text: m.result_interrupted(), why: null };
    case 'withdrawn':
      return { tone: 'danger', text: m.result_withdrawn(), why: null };
    default:
      return { tone: 'danger', text: m.result_cancelled(), why: null };
  }
}

/** approvalText: who answered and through which channel; null without an answer by a person. */
export function approvalText(entry: AuditEntry): string | null {
  const approval = entry.approval;
  if (!approval || (approval.outcome !== 'approved' && approval.outcome !== 'rejected')) return null;
  const who =
    approval.outcome === 'approved' ? m.result_approved_by({ person: person(approval) }) : m.result_declined_by({ person: person(approval) });
  const via = approval.via === 'ui' ? m.audit_via_ui() : approval.via === 'push' ? m.audit_via_push() : null;
  return via ? who + SEPARATOR + via : who;
}

/** answeredAfter is the time between two moments as m:ss or h:mm:ss; empty if unreadable. */
export function answeredAfter(from: string, to: string): string {
  const ms = Date.parse(to) - Date.parse(from);
  if (Number.isNaN(ms)) return '';
  const total = Math.max(0, Math.round(ms / 1000));
  const h = Math.floor(total / 3600);
  const min = Math.floor((total % 3600) / 60);
  const s = String(total % 60).padStart(2, '0');
  return h > 0 ? `${h}:${String(min).padStart(2, '0')}:${s}` : `${min}:${s}`;
}
