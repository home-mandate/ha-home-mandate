// SPDX-License-Identifier: AGPL-3.0-or-later

import { beforeEach, describe, expect, it } from 'vitest';
import type { ApprovalCause, ApprovalHistoryEntry } from '../api/types.ts';
import { approvalsHistoryFixture } from '../api/fixtures.ts';
import { setLocale } from '../paraglide/runtime.js';
import { historyOutcome, pageOutcome } from './history.ts';

beforeEach(() => setLocale('en', { reload: false }));

/** iso is a name as the sentences show it: isolated (first strong isolate … pop). */
const iso = (name: string) => `\u2068${name}\u2069`;

const base = approvalsHistoryFixture[1] as ApprovalHistoryEntry; // approved by Markus after 0:42
const with_ = (patch: Partial<ApprovalHistoryEntry>): ApprovalHistoryEntry => ({ ...base, ...patch });

/** Every reason with a text of its own, as the server's fixed list gives it. */
const REASONS: Record<string, string> = {
  approval_stale: 'Not executed: the device changed after the request, for example it was marked critical. Ask the agent to request it again',
  approval_expired: 'Not executed: the approval came too late',
  mandate_changed: 'Not executed: the agent’s mandate no longer allows it',
  emergency_stop: 'Not executed: the emergency stop was pressed',
  unauthorized: 'Not executed: the agent’s access was revoked',
  device_busy: 'Not executed: another command for the device was still running',
  not_found: 'Not executed: the device no longer exists or was renamed',
  abandoned: 'Not executed: the agent stopped waiting before the command was sent',
  token_unchecked: 'Not executed: Home-Mandate couldn’t check the agent’s access',
  temperature_unit_changed: 'Not executed: the temperature unit of the household changed after the request',
  ha_unavailable: 'Not executed: Home Assistant was not reachable',
  ha_error: 'Home Assistant reported an error. Please check the device',
  log_unwritable: 'Not executed: the audit log couldn’t be written',
  already_in_state: 'Not executed: the device was already in that state',
  state_changed: 'Not executed: the device’s state changed after the request',
  outcome_unknown: 'Unknown whether it happened: Home Assistant’s answer was lost or Home-Mandate was restarted. Please check the device',
};

describe('historyOutcome', () => {
  it('gives every ending its own form and words (design README 6.9)', () => {
    expect(historyOutcome(base)).toEqual({ icon: 'allow', tone: 'positive', text: `Approved by ${iso('Markus')} · after 0:42`, hint: null, dashed: false });
    expect(historyOutcome(with_({ outcome: 'rejected', by_name: 'Alex', answered_at: '2026-10-02T15:00:08Z' }))).toEqual({
      icon: 'deny', tone: 'danger', text: `Declined by ${iso('Alex')} · after 0:08`, hint: null, dashed: false,
    });
    expect(historyOutcome(with_({ outcome: 'timeout', by_name: null }))).toEqual({ icon: 'ask', tone: 'muted', text: 'Timed out, declined', hint: null, dashed: true });
    expect(historyOutcome(with_({ outcome: 'invalid_response', by_name: 'Alex' }))).toMatchObject({
      icon: 'warning', tone: 'warning', text: 'Invalid response discarded', hint: expect.stringContaining('without permission'),
    });
  });

  it('names why a request ended before anyone answered (cancelled, SPEC-v0 11.1 item 8)', () => {
    const cancelled = (cause: ApprovalCause) => historyOutcome(with_({ outcome: 'cancelled', cause, by_name: null }));
    expect(cancelled('emergency_stop')).toMatchObject({ icon: 'power', text: 'Declined by emergency stop', dashed: false });
    expect(cancelled('revoked')).toMatchObject({ icon: 'deny', text: 'Ended: the agent or its mandate was revoked' });
    expect(cancelled('interrupted')).toEqual({
      icon: 'warning', tone: 'muted', text: 'Ended by a restart, not executed', hint: expect.stringContaining('restarted'), dashed: true,
    });
    expect(cancelled('withdrawn')).toMatchObject({ text: 'Withdrawn by the agent', dashed: true });
    // A cause the server did not pass on (unknown to it) is shown generically.
    expect(historyOutcome(with_({ outcome: 'cancelled', by_name: null }))).toMatchObject({ text: 'Ended before an answer', dashed: true });
  });

  it('says when a confirmed action was not executed because of the state', () => {
    expect(historyOutcome(with_({ error: 'already_in_state' }))).toMatchObject({ icon: 'warning', tone: 'warning', hint: 'Not executed: the device was already in that state' });
    expect(historyOutcome(with_({ error: 'state_changed' }))).toMatchObject({ icon: 'warning', hint: 'Not executed: the device’s state changed after the request' });
  });

  it('warns when the outcome of a confirmed action is unknown after a restart', () => {
    expect(historyOutcome(with_({ error: 'outcome_unknown' }))).toMatchObject({
      icon: 'warning', tone: 'warning', text: `Approved by ${iso('Markus')} · after 0:42`, hint: expect.stringContaining('check the device'),
    });
  });

  it('shows an approved request that was not carried out as such, with the reason (issue #263)', () => {
    for (const [error, hint] of Object.entries(REASONS)) {
      const got = historyOutcome(with_({ error }));
      expect(got, error).toEqual({ icon: 'warning', tone: 'warning', text: `Approved by ${iso('Markus')} · after 0:42`, hint, dashed: false });
    }
    for (const error of ['other', 'code_of_tomorrow', 'constructor']) {
      expect(historyOutcome(with_({ error }))).toMatchObject({ tone: 'warning', hint: 'Outcome not known. Please check the device' });
      // What the code means is unknown, so it must not claim that nothing happened.
      expect(pageOutcome('approved', undefined, { error })).toMatchObject({ text: 'Approved, outcome unknown', tone: 'warning' });
    }
    for (const error of ['clock_behind', 'mandate_unavailable', 'timezone_unknown', 'service_user_unknown', 'journal_unavailable']) {
      expect(pageOutcome('approved', undefined, { error }), error).toMatchObject({
        text: 'Approved, but not carried out', hint: 'Not executed: Home-Mandate was not ready to check the request again',
      });
    }
  });

  it('says where an answer was given when it came from the UI or a phone (F2)', () => {
    expect(historyOutcome(with_({ via: 'ui' })).text).toBe(`Approved by ${iso('Markus')} · in Home-Mandate · after 0:42`);
    expect(historyOutcome(with_({ via: 'push' })).text).toBe(`Approved by ${iso('Markus')} · on the phone · after 0:42`);
  });

  it('never shows hidden characters of a name', () => {
    expect(historyOutcome(with_({ by_name: 'Ma\u202Erkus\n' })).text).toBe(`Approved by ${iso('Markus')} · after 0:42`);
  });
});

describe('pageOutcome', () => {
  it('is green only for an executed request (issue #263)', () => {
    expect(pageOutcome('approved', undefined, { executing: true })).toEqual({ icon: 'ask', tone: 'muted', text: 'Approved, being carried out', hint: null, dashed: false });
    for (const [error, hint] of Object.entries(REASONS)) {
      const text = { outcome_unknown: 'Approved, outcome unknown', ha_error: 'Approved, but failed' }[error] ?? 'Approved, but not carried out';
      expect(pageOutcome('approved', undefined, { error }), error).toEqual({ icon: 'warning', tone: 'warning', text, hint, dashed: false });
    }
  });

  it('shows the end of a request on its page without anybody’s name (issue #53)', () => {
    expect(pageOutcome('approved', undefined)).toEqual({ icon: 'allow', tone: 'positive', text: 'Approved', hint: null, dashed: false });
    expect(pageOutcome('rejected', undefined)).toEqual({ icon: 'deny', tone: 'danger', text: 'Declined', hint: null, dashed: false });
    expect(pageOutcome('timeout', undefined)).toMatchObject({ text: 'Timed out, declined', dashed: true });
    expect(pageOutcome('invalid_response', undefined)).toMatchObject({ icon: 'warning', hint: expect.stringContaining('without permission') });
    expect(pageOutcome('cancelled', 'withdrawn')).toMatchObject({ text: 'Withdrawn by the agent' });
    expect(pageOutcome('cancelled', undefined)).toMatchObject({ text: 'Ended before an answer' });
  });
});
