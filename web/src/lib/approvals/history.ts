// SPDX-License-Identifier: AGPL-3.0-or-later

// The history of approval requests (design README 6.9): every ending with its own icon,
// form and words, so they cannot be confused at a glance; a request that ended before an
// answer (cancelled) by its cause.

import type { ApprovalCause, ApprovalHistoryEntry, ApprovalOutcome } from '../api/types.ts';
import { isReasonKnown, notExecutedReason } from '../audit/not-executed.ts';
import { answeredAfter } from '../audit/outcome.ts';
import type { IconName } from '../components/Icon.svelte';
import { m } from '../i18n.ts';
import { isolate } from '../untrusted.ts';

export interface HistoryOutcome {
  icon: IconName;
  tone: 'positive' | 'danger' | 'warning' | 'muted';
  text: string;
  /** Explanation under the text: for an invalid answer, a restart and an approved request that was not executed. */
  hint: string | null;
  /** A dashed edge, for a request that nobody answered. */
  dashed: boolean;
}

const SEPARATOR = ' · ';

function answered(entry: ApprovalHistoryEntry, who: string): string {
  const parts = [who];
  if (entry.via === 'ui') parts.push(m.audit_via_ui());
  if (entry.via === 'push') parts.push(m.audit_via_push());
  parts.push(m.request_answered_after({ duration: answeredAfter(entry.created_at, entry.answered_at) }));
  return parts.join(SEPARATOR);
}

export function historyOutcome(entry: ApprovalHistoryEntry): HistoryOutcome {
  const person = isolate(entry.by_name ?? '');
  const plain = { hint: null, dashed: false };
  switch (entry.outcome) {
    case 'approved':
      if (entry.error !== undefined) {
        const text = answered(entry, m.result_approved_by({ person }));
        return { icon: 'warning', tone: 'warning', text, hint: notExecutedReason(entry.error), dashed: false };
      }
      return { icon: 'allow', tone: 'positive', text: answered(entry, m.result_approved_by({ person })), ...plain };
    case 'rejected':
      return { icon: 'deny', tone: 'danger', text: answered(entry, m.result_declined_by({ person })), ...plain };
    case 'timeout':
      return { icon: 'ask', tone: 'muted', text: m.result_timeout(), hint: null, dashed: true };
    case 'invalid_response':
      return { icon: 'warning', tone: 'warning', text: m.result_invalid(), hint: m.result_invalid_hint(), dashed: false };
    case 'cancelled':
      return cancelled(entry.cause);
  }
}

/**
 * pageOutcome is how a request's page shows its end (issue #53): the same icons and words
 * as the history, but nobody's name, since the page shows the outcome to everyone. An
 * approved request is green only once it was executed (issue #263).
 */
export function pageOutcome(
  outcome: ApprovalOutcome,
  cause: ApprovalCause | undefined,
  result: { executing?: boolean; error?: string } = {},
): HistoryOutcome {
  const plain = { hint: null, dashed: false };
  switch (outcome) {
    case 'approved':
      if (result.executing) return { icon: 'ask', tone: 'muted', text: m.request_page_executing(), ...plain };
      if (result.error !== undefined) {
        return { icon: 'warning', tone: 'warning', text: pageError(result.error), hint: notExecutedReason(result.error), dashed: false };
      }
      return { icon: 'allow', tone: 'positive', text: m.request_page_approved(), ...plain };
    case 'rejected':
      return { icon: 'deny', tone: 'danger', text: m.request_page_declined(), ...plain };
    case 'timeout':
      return { icon: 'ask', tone: 'muted', text: m.result_timeout(), hint: null, dashed: true };
    case 'invalid_response':
      return { icon: 'warning', tone: 'warning', text: m.result_invalid(), hint: m.result_invalid_hint(), dashed: false };
    case 'cancelled':
      return cancelled(cause);
  }
}

/** pageError is the heading of an approved request that was not executed, or not for sure. */
function pageError(error: string): string {
  if (error === 'outcome_unknown' || !isReasonKnown(error)) return m.request_page_unknown();
  return error === 'ha_error' ? m.request_page_failed() : m.request_page_not_executed();
}

/** cancelled is a request nobody answered before it ended, by its cause. */
function cancelled(cause: ApprovalCause | undefined): HistoryOutcome {
  switch (cause) {
    case 'emergency_stop':
      return { icon: 'power', tone: 'danger', text: m.result_estop(), hint: null, dashed: false };
    case 'revoked':
      return { icon: 'deny', tone: 'danger', text: m.result_revoked(), hint: null, dashed: false };
    case 'interrupted':
      return { icon: 'warning', tone: 'muted', text: m.result_interrupted(), hint: m.result_interrupted_hint(), dashed: true };
    case 'withdrawn':
      return { icon: 'deny', tone: 'muted', text: m.result_withdrawn(), hint: null, dashed: true };
    default:
      return { icon: 'deny', tone: 'muted', text: m.result_cancelled(), hint: null, dashed: true };
  }
}
