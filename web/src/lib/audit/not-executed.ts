// SPDX-License-Identifier: AGPL-3.0-or-later

// Why a request was not executed, in plain words (issue #263): the same texts in the audit
// log, the history of approvals and the page of a request.

import type { DeniedBy } from '../api/types.ts';
import { m } from '../i18n.ts';

const TEXTS: Record<string, () => string> = {
  outcome_unknown: () => m.result_outcome_unknown(),
  already_in_state: () => m.result_already_in_state(),
  state_changed: () => m.result_state_changed(),
  not_supported: () => m.result_not_supported(),
  approval_stale: () => m.result_approval_stale(),
  approval_expired: () => m.result_approval_expired(),
  mandate_changed: () => m.result_mandate_changed(),
  emergency_stop: () => m.result_stopped(),
  unauthorized: () => m.result_unauthorized(),
  device_busy: () => m.result_device_busy(),
  not_found: () => m.result_not_found(),
  abandoned: () => m.result_abandoned(),
  token_unchecked: () => m.result_token_unchecked(),
  idempotency_store: () => m.result_idempotency_store(),
  temperature_unit_changed: () => m.result_temperature_unit_changed(),
  ha_unavailable: () => m.result_ha_unavailable(),
  ha_error: () => m.result_ha_error(),
  log_unwritable: () => m.result_log_unwritable(),
};

/** The reason of a refusal after an approval that has no error of its own, by who refused. */
const REFUSALS: Partial<Record<DeniedBy, string>> = {
  approval: 'approval_expired',
  mandate: 'mandate_changed',
  emergency_stop: 'emergency_stop',
  authentication: 'unauthorized',
};

/**
 * Codes of checks that could not be made, so nothing was sent. The audit log shows the code
 * itself, which docs/troubleshooting.md explains.
 */
const NOT_READY = ['clock_behind', 'mandate_unavailable', 'timezone_unknown', 'service_user_unknown', 'journal_unavailable'];

/** knownReason explains a code; null for one the UI does not know. */
export function knownReason(code: string): string | null {
  return Object.hasOwn(TEXTS, code) ? (TEXTS[code]?.() ?? null) : null;
}

/** isReasonKnown tells whether the code says what happened; otherwise the action may have been executed. */
export function isReasonKnown(code: string): boolean {
  return Object.hasOwn(TEXTS, code) || NOT_READY.includes(code);
}

/** notExecutedReason explains a code; for one the UI does not know it claims nothing. */
export function notExecutedReason(code: string): string {
  return knownReason(code) ?? (isReasonKnown(code) ? m.result_not_ready() : m.result_reason_unknown());
}

/** refusalCode is why an approved request was refused before it was executed; null if the entry does not say. */
export function refusalCode(deniedBy: DeniedBy | undefined, error: string | undefined): string | null {
  return error ?? (deniedBy && REFUSALS[deniedBy]) ?? null;
}
