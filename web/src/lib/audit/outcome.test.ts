// SPDX-License-Identifier: AGPL-3.0-or-later

import { beforeEach, describe, expect, it } from 'vitest';
import type { AuditEntry, AuditEvent, Reason } from '../api/types.ts';
import { auditFixture } from '../api/fixtures.ts';
import { setLocale } from '../paraglide/runtime.js';
import { EVENTS as FILTER_EVENTS } from './filters.ts';
import { answeredAfter, approvalText, eventLabel, outcomeOf, reasonText } from './outcome.ts';

beforeEach(() => setLocale('en', { reload: false }));

/** iso is a name as the sentences show it: isolated (first strong isolate … pop). */
const iso = (name: string) => `\u2068${name}\u2069`;

const bySeq = (seq: number): AuditEntry => {
  const e = auditFixture.find((x) => x.seq === seq);
  if (!e) throw new Error(`no ${seq}`);
  return e;
};

describe('outcomeOf', () => {
  it('keeps decision and result apart: allowed but failed, allowed but rate limited', () => {
    expect(outcomeOf(bySeq(3))).toEqual({ tone: 'positive', text: 'Executed', why: null });
    expect(outcomeOf(bySeq(7))).toEqual({ tone: 'danger', text: 'Failed', why: 'Home Assistant: entity unavailable' });
    expect(outcomeOf(bySeq(14))).toEqual({ tone: 'danger', text: 'Declined', why: 'Rate limit' });
  });

  it('names who answered an approval, and how it ended otherwise', () => {
    expect(outcomeOf(bySeq(8))).toEqual({ tone: 'positive', text: 'Executed', why: `Approved by ${iso('Markus')}` });
    expect(outcomeOf(bySeq(9))).toEqual({ tone: 'danger', text: `Declined by ${iso('Alex')}`, why: null });
    expect(outcomeOf(bySeq(4))).toEqual({ tone: 'danger', text: 'Timed out, declined', why: null });
    expect(outcomeOf(bySeq(10))).toEqual({ tone: 'warning', text: 'Invalid response discarded', why: null });
    expect(outcomeOf(bySeq(11))).toEqual({ tone: 'danger', text: 'Declined by emergency stop', why: null });
  });

  it('names the cause of a request that ended before anyone answered (cancelled)', () => {
    const cancelled = (cause: 'revoked' | 'interrupted' | 'withdrawn', denied_by: 'mandate' | 'approval'): AuditEntry => ({
      ...bySeq(4), approval: { outcome: 'cancelled', cause, at: '2026-10-02T14:45:30.000Z' }, result: { status: 'denied', denied_by },
    });
    expect(outcomeOf(cancelled('revoked', 'mandate'))).toEqual({ tone: 'danger', text: 'Ended: the agent or its mandate was revoked', why: null });
    expect(outcomeOf(cancelled('interrupted', 'approval'))).toEqual({ tone: 'warning', text: 'Ended by a restart, not executed', why: null });
    expect(outcomeOf(cancelled('withdrawn', 'approval'))).toEqual({ tone: 'danger', text: 'Withdrawn by the agent', why: null });
    expect(approvalText(cancelled('interrupted', 'approval'))).toBeNull();
    const noCause: AuditEntry = { ...bySeq(4), approval: { outcome: 'cancelled', at: '2026-10-02T14:45:30.000Z' }, result: { status: 'denied', denied_by: 'approval' } };
    expect(outcomeOf(noCause)).toEqual({ tone: 'danger', text: 'Ended before an answer', why: null });
  });

  it('says why a confirmed action was not executed: the state that was shown (SPEC-v0 11.1 item 10)', () => {
    const failed = (error: string): AuditEntry => ({ ...bySeq(8), result: { status: 'failed', error } });
    expect(outcomeOf(failed('already_in_state'))).toEqual({ tone: 'warning', text: 'Failed', why: 'Not executed: the device was already in that state' });
    // Issue #89: refused before anyone was asked.
    expect(outcomeOf(failed('not_supported'))).toEqual({ tone: 'warning', text: 'Failed', why: 'Not executed: the device can’t do this, so nobody was asked' });
    expect(outcomeOf(failed('state_changed'))).toEqual({ tone: 'warning', text: 'Failed', why: 'Not executed: the device’s state changed after the request' });
  });

  it('says in plain words why nothing was executed (issue #263)', () => {
    const after = (result: NonNullable<AuditEntry['result']>): AuditEntry => ({ ...bySeq(8), result });
    const failed: Record<string, RegExp> = {
      device_busy: /another command/, not_found: /no longer exists/, abandoned: /stopped waiting/, token_unchecked: /couldn’t check/,
      idempotency_store: /couldn’t check whether/, temperature_unit_changed: /temperature unit/, ha_unavailable: /not reachable/,
    };
    for (const [error, why] of Object.entries(failed)) {
      expect(outcomeOf(after({ status: 'failed', error })), error).toEqual({ tone: 'warning', text: 'Failed', why: expect.stringMatching(why) });
    }
    expect(outcomeOf(after({ status: 'failed', error: 'ha_error' }))).toEqual({ tone: 'danger', text: 'Failed', why: expect.stringContaining('reported an error') });
    const refused = (denied_by: 'approval' | 'mandate' | 'authentication', error?: string) => outcomeOf(after({ status: 'denied', denied_by, ...(error ? { error } : {}) }));
    // Nobody declined: a person approved, and it was refused afterwards.
    expect(refused('approval', 'approval_stale')).toEqual({ tone: 'warning', text: 'Approved, but not carried out', why: expect.stringContaining('marked critical') });
    expect(refused('approval')).toMatchObject({ text: 'Approved, but not carried out', why: 'Not executed: the approval came too late' });
    expect(refused('mandate')).toMatchObject({ text: 'Approved, but not carried out', why: expect.stringContaining('no longer allows') });
    expect(refused('authentication')).toMatchObject({ text: 'Approved, but not carried out', why: expect.stringContaining('revoked') });
    // A code the UI does not know is shown as it is.
    expect(refused('approval', 'code_of_tomorrow')).toMatchObject({ text: 'Approved, but not carried out', why: 'code_of_tomorrow' });
    expect(outcomeOf(after({ status: 'denied', denied_by: 'emergency_stop' }))).toMatchObject({ text: 'Approved, but not carried out', why: 'Not executed: the emergency stop was pressed' });
    expect(outcomeOf(after({ status: 'denied', denied_by: 'audit' }))).toMatchObject({ text: 'Approved, but not carried out', why: null });
  });

  it('names repeated requests that asked nobody (issue #27)', () => {
    const denied = (error: string): AuditEntry => ({ ...bySeq(4), approval: undefined, result: { status: 'denied', denied_by: 'approval', error } });
    expect(outcomeOf(denied('approval_duplicate'))).toEqual({ tone: 'danger', text: 'Declined', why: 'This call executed nothing itself: it was tied to the open request for the same action' });
    expect(outcomeOf(denied('already_executed'))).toEqual({ tone: 'danger', text: 'Declined', why: 'This call executed nothing itself: the same action had been executed shortly before' });
  });

  it('warns when a confirmed action was under way at a restart', () => {
    const unknown: AuditEntry = { ...bySeq(8), result: { status: 'failed', error: 'outcome_unknown' } };
    expect(outcomeOf(unknown)).toEqual({ tone: 'warning', text: 'Failed', why: expect.stringContaining('check the device') });
  });

  it('says why the mandate denied, or that sign-in failed', () => {
    expect(outcomeOf(bySeq(5))).toEqual({ tone: 'danger', text: 'Declined', why: 'Mandate' });
    const auth: AuditEntry = { ...bySeq(4), approval: undefined, result: { status: 'denied', denied_by: 'authentication' } };
    expect(outcomeOf(auth)).toEqual({ tone: 'danger', text: 'Declined', why: 'Sign-in' });
    const noApprover: AuditEntry = { ...bySeq(4), approval: undefined, result: { status: 'denied', denied_by: 'approval' } };
    expect(outcomeOf(noApprover)).toEqual({ tone: 'danger', text: 'Declined', why: 'Approval' });
  });

  it('shows a request without result as waiting, and nothing for administrative events', () => {
    expect(outcomeOf({ ...bySeq(4), result: undefined, approval: undefined })).toEqual({ tone: 'ask', text: 'Waiting for approval', why: null });
    expect(outcomeOf(bySeq(12))).toBeNull();
  });

  it('never shows hidden characters of an error from Home Assistant', () => {
    const failed: AuditEntry = { ...bySeq(7), result: { status: 'failed', error: 'bad\u202E\nthing' } };
    expect(outcomeOf(failed)?.why).toBe('bad thing');
  });
});

describe('eventLabel', () => {
  it('has a label for every event type', () => {
    const events: AuditEvent[] = ['decision', 'mandate.created', 'mandate.updated', 'mandate.revoked', 'agent.registered', 'agent.revoked',
      'emergency_stop.activated', 'emergency_stop.released', 'auth.rejected', 'log.truncated', 'log.checkpoint', 'directory.changed',
      'template.changed', 'approver.changed', 'mandate.removed', 'agent.removed', 'agent.reconnected'];
    const labels = events.map(eventLabel);
    expect(new Set(labels).size).toBe(events.length);
    expect(labels).toContain('Template changed');
    expect(labels).toContain('Approvers changed');
    expect(labels).toContain('Emergency stop triggered');
    expect(labels).toContain('Agent approved');
    expect(labels).toEqual(expect.arrayContaining(['Mandate removed', 'Agent removed', 'Agent reconnected']));
  });

  it('names every event the filter offers, those of audit/v1 too, each differently', () => {
    const labels = FILTER_EVENTS.map(eventLabel);
    expect(new Set(labels).size).toBe(FILTER_EVENTS.length);
    expect(labels).toEqual(expect.arrayContaining(['Setting changed', 'Log exported', 'Agent bound to a key', 'Certificate monitoring']));
  });

  it('shows an event it does not know as it is, cleaned, instead of failing', () => {
    expect(eventLabel('relay.paired' as AuditEvent)).toBe('relay.paired');
    expect(eventLabel('evil\u202e.event' as AuditEvent)).toBe('evil.event');
  });
});

describe('reasonText', () => {
  it('explains every reason code in plain words', () => {
    const reasons: Reason[] = ['invalid_mandate', 'invalid_request', 'unknown_category', 'unknown_action', 'revoked', 'not_yet_valid',
      'expired', 'no_match', 'critical_demotion', 'rule'];
    const texts = reasons.map(reasonText);
    expect(new Set(texts).size).toBe(reasons.length);
    expect(reasonText('no_match')).toBe('No rule applies, so it was denied.');
  });
});

describe('approvalText', () => {
  it('says who answered, where, and how fast', () => {
    const e = bySeq(8);
    expect(approvalText(e)).toBe(`Approved by ${iso('Markus')}`);
    const ui: AuditEntry = { ...e, approval: { ...(e.approval as NonNullable<AuditEntry['approval']>), via: 'ui' } };
    expect(approvalText(ui)).toBe(`Approved by ${iso('Markus')} · in Home-Mandate`);
    expect(approvalText({ ...e, approval: { ...(e.approval as NonNullable<AuditEntry['approval']>), via: 'push' } })).toBe(
      `Approved by ${iso('Markus')} · on the phone`,
    );
    expect(approvalText(bySeq(3))).toBeNull();
  });
});

describe('answeredAfter', () => {
  it('shows minutes and seconds, with hours only when needed', () => {
    expect(answeredAfter('2026-10-02T15:00:00Z', '2026-10-02T15:00:42Z')).toBe('0:42');
    expect(answeredAfter('2026-10-02T15:00:00Z', '2026-10-02T15:02:05Z')).toBe('2:05');
    expect(answeredAfter('2026-10-02T15:00:00Z', '2026-10-02T16:00:05Z')).toBe('1:00:05');
    expect(answeredAfter('2026-10-02T15:00:05Z', '2026-10-02T15:00:00Z')).toBe('0:00');
    expect(answeredAfter('nonsense', '2026-10-02T15:00:00Z')).toBe('');
  });
});
