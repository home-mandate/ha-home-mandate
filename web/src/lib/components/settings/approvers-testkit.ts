// SPDX-License-Identifier: AGPL-3.0-or-later

// What the tests of the approvers settings share: the section against the mock client with
// phones in every state, and the parts of a card.

import { render, screen, within } from '@testing-library/svelte';
import { NOW } from '../../api/fixtures.ts';
import { createMockClient, type MockClient } from '../../api/mock.ts';
import type { ApproverList } from '../../api/types.ts';
import { BrowserNotifier } from '../../app/notifier.svelte.ts';
import { AppState } from '../../app/state.svelte.ts';
import ApproversSection from './ApproversSection.svelte';

/** Isolates around untrusted text are invisible; the texts are compared without them. */
export const plain = (text: string | null | undefined) => (text ?? '').replace(/[\u2068\u2069]/g, '').replace(/\s+/g, ' ').trim();
export const matcher = (text: string) => (content: string) => plain(content) === text;

/** mount shows the section, whatever it loads. */
export async function mount(prepare?: (api: MockClient) => void) {
  const api = createMockClient({ now: () => new Date(NOW), phoneStates: true });
  prepare?.(api);
  const app = new AppState(api, () => Date.parse(NOW));
  await app.start();
  render(ApproversSection, { app, notifier: new BrowserNotifier({ hidden: () => true }), bell: false, onbell: () => {} });
  return api;
}

/** start shows the section with its list. */
export async function start(prepare?: (api: MockClient) => void) {
  const api = await mount(prepare);
  await screen.findByRole('article', { name: 'Markus' });
  return api;
}

/** withList makes the mock answer every list as edit changes it. */
export function withList(api: MockClient, edit: (list: ApproverList) => ApproverList) {
  const approvers = api.approvers.bind(api);
  api.approvers = async () => edit(await approvers());
}

export const card = (name: string) => screen.getByRole('article', { name });
export const device = (person: string, service: string) => {
  const el = card(person).querySelector<HTMLElement>(`[data-service="${service}"]`);
  if (!el) throw new Error(`no device ${service}`);
  return el;
};
export const description = (el: Element) =>
  plain((el.getAttribute('aria-describedby') ?? '').split(/\s+/).filter(Boolean).map((id) => document.getElementById(id)?.textContent ?? '').join(' '));
export const button = (within_: HTMLElement, name: string | RegExp) => within(within_).getByRole('button', { name });
export const optionsOf = (select: HTMLElement) => [...(select as HTMLSelectElement).options].map((o) => plain(o.textContent));
