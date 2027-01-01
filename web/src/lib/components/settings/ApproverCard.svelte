<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<!--
  One approver (decisions F2, S1, S2): reach as the server reports it, devices each with
  "critical requests too", answering in Home-Mandate (administrators only) with critical
  requests as a separate, warning switch, notification language, a test, and removal.
  A change is handed to the caller as a function of the approver, so it applies to the
  server's latest state even when several changes queue up. Removing the last reachable
  person asks inline first (amber, decision F5), and so does switching critical requests on
  in the UI or on a device without that suggestion, or a change after which critical
  requests reach nobody (decision S10). Each device is an ApproverDevice; only phones that
  can be chosen are offered, and a service several phones have says why it is not.
-->
<script lang="ts">
  import { tick, untrack } from 'svelte';
  import type { Approver, ApproverCandidates, ApproverDevice as Device, ApproverUpdate, CandidateDevice, Language } from '../../api/types.ts';
  import { m } from '../../i18n.ts';
  import {
    MAX_DEVICES,
    ambiguousDevices,
    freeDevices,
    getsCritical,
    isAnother,
    ownDevices,
    phoneKey,
    phoneOf,
    reachable,
    suggestedCritical,
    updateOf,
    withDevice,
    withDeviceCritical,
    withReplacement,
    withoutDevice,
    withUi,
  } from '../../settings/approvers.ts';
  import { optionLabel, storedLabel } from '../../settings/device-text.ts';
  import { lostFocus } from '../../ui/focus.ts';
  import { cleanUntrusted, isolate } from '../../untrusted.ts';
  import Button from '../Button.svelte';
  import Icon from '../Icon.svelte';
  import SelectField from '../SelectField.svelte';
  import StatusPill from '../StatusPill.svelte';
  import Switch from '../Switch.svelte';
  import AmbiguousHints from './AmbiguousHints.svelte';
  import ApproverDevice from './ApproverDevice.svelte';

  /** An edit of the latest state the server gave; null if it no longer applies to that. */
  type Change = (u: ApproverUpdate, approver: Approver) => ApproverUpdate | null;

  interface Props {
    approver: Approver;
    isAdmin: boolean;
    candidates: ApproverCandidates;
    /** Names of the people, for the owner of someone else's device. */
    people: ReadonlyMap<string, string>;
    /** This person is the only one requests reach. */
    last: boolean;
    /** This person is the only one critical requests reach. */
    lastCritical: boolean;
    /** Requests reach nobody else now, whether or not they reach this person. */
    alone: boolean;
    aloneCritical: boolean;
    /** Home Assistant does not answer: no phone can be checked or chosen. */
    offline: boolean;
    error: string;
    /** Resolves to whether the change was saved. */
    onchange: (change: Change) => Promise<boolean>;
    ontest: () => Promise<void>;
    onremove: () => void;
  }

  let { approver, isAdmin, candidates, people, last, lastCritical, alone, aloneCritical, offline, error, onchange, ontest, onremove }: Props = $props();

  const id = $props.id();
  /** No phone chosen. */
  const NONE = '';

  interface Pending {
    text: string;
    confirm: string;
    danger: boolean;
    apply: () => void;
    /** Where the focus goes back on Cancel. */
    from: HTMLElement | null;
    /** It was asked by the button that removes the person, which the question replaces. */
    removing: boolean;
  }

  /**
   * The phone to be added (phoneKey), picked or preselected; NONE until someone picks one, null
   * until a choice is shown. It never moves to another phone by itself.
   */
  let adding = $state<string | null>(null);
  let pending: Pending | null = $state(null);
  let testing = $state(false);
  let confirmCancel: HTMLButtonElement | undefined = $state();
  let removeButton: HTMLButtonElement | undefined = $state();

  const name = $derived(cleanUntrusted(approver.name));
  const update = $derived(updateOf(approver));
  const free = $derived(freeDevices(approver.devices, candidates));
  const ambiguous = $derived(ambiguousDevices(approver.devices, candidates));
  const preselected = $derived.by(() => {
    const own = ownDevices(free, approver.user_id)[0];
    return own ? phoneKey(own) : NONE;
  });
  $effect(() => {
    if (adding === null && free.length > 0) adding = preselected;
  });
  /** The device to add; none once it cannot be chosen any more. */
  const toAdd = $derived(free.find((d) => phoneKey(d) === (adding ?? preselected)));
  const full = $derived(update.devices.length >= MAX_DEVICES);
  const uiInactive = $derived(update.ui && !isAdmin);
  // Not known counts as not reached: nothing is sent to a device that cannot be checked.
  const reach = $derived.by(() => {
    const { normal, critical } = approver.reach;
    if (normal === 'unknown') return { tone: 'danger' as const, text: m.set_reach_unknown() };
    if (!reachable(normal)) return { tone: 'danger' as const, text: m.set_reach_none() };
    if (normal === 'ui') return { tone: 'warning' as const, text: critical === 'ui' ? m.set_reach_ui() : m.set_reach_ui_normal() };
    if (critical === 'push') return { tone: 'positive' as const, text: m.set_reach_all() };
    return { tone: 'warning' as const, text: critical === 'ui' ? m.set_reach_push_critical_ui() : m.set_reach_normal() };
  });
  const languages = [
    { value: '', label: m.lang_auto() },
    { value: 'de', label: m.lang_de(), lang: 'de' },
    { value: 'en', label: m.lang_en(), lang: 'en' },
  ];

  async function ask(text: string, confirm: string, apply: () => void, removing = false) {
    const from = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    pending = { text, confirm, danger: true, apply, from, removing };
    await tick();
    confirmCancel?.focus();
  }

  async function cancel() {
    const asked = pending;
    pending = null;
    await tick();
    if (asked?.removing) removeButton?.focus();
    else if (asked?.from?.isConnected) asked.from.focus();
    else article?.focus();
  }

  async function confirmPending() {
    const asked = pending;
    pending = null;
    asked?.apply();
    if (!asked?.removing) return;
    // Until the person is gone the card keeps the focus, for good if removing them fails.
    await tick();
    removeButton?.focus();
  }

  /**
   * change hands an edit on, after a confirmation when it switches critical requests on
   * (enabling: the warning) or when afterwards critical requests would reach nobody.
   */
  function change(edit: Change, enabling?: string, apply = () => void onchange(edit)) {
    const after = edit(update, approver);
    if (enabling) void ask(enabling, m.set_confirm_enable(), apply);
    else if (lastCritical && after && !getsCritical(after, approver, isAdmin)) void ask(m.set_confirm_last_critical(), m.set_confirm_change(), apply);
    else apply();
  }

  // After a device is gone (the server's answer), the focus moves to the next device's remove
  // button, else to the device choice, instead of falling to the page (review a11y L5). The
  // phone chosen in a device's place gets it on its switch.
  let article: HTMLElement | undefined = $state();
  let body: HTMLElement | undefined = $state();
  interface Removed {
    service: string;
    index: number;
    by?: string;
  }
  let removed: Removed | null = null;

  /** changeRemoving hands on an edit that takes a device away; one that fails takes none, so no focus follows. */
  async function changeRemoving(gone: Removed, edit: Change) {
    removed = gone;
    if (!(await onchange(edit)) && removed === gone) removed = null;
  }

  function removeDevice(seen: Device, index: number) {
    const edit: Change = (u, latest) => (isAnother(latest, seen) ? null : withoutDevice(u, seen.service));
    change(edit, undefined, () => void changeRemoving({ service: seen.service, index }, edit));
  }

  function replaceDevice(seen: Device, index: number, phone: CandidateDevice, gone?: Device) {
    const edit: Change = (_, latest) => withReplacement(latest, seen, phone, gone);
    if (phone.service === seen.service) void onchange(edit);
    else void changeRemoving({ service: seen.service, index, by: phone.service }, edit);
  }

  /** endsCritical tells whether critical requests, meant for this device, would reach nobody with phone in its place. */
  function endsCritical(seen: Device, phone: CandidateDevice, gone?: Device): boolean {
    const after = withReplacement(approver, seen, phone, gone);
    return aloneCritical && seen.critical && after !== null && !getsCritical(after, approver, isAdmin);
  }

  $effect(() => {
    const devices = update.devices;
    const gone = removed;
    if (!gone || devices.some((d) => d.service === gone.service)) return;
    removed = null;
    void tick().then(() => {
      const by = gone.by && body?.querySelector<HTMLElement>(`[data-service="${CSS.escape(gone.by)}"] [role="switch"]`);
      const buttons = body?.querySelectorAll<HTMLElement>('.device .wrap button') ?? [];
      const next = by || (buttons[Math.min(gone.index, buttons.length - 1)] ?? body?.querySelector<HTMLElement>('.add select'));
      next?.focus();
    });
  });

  // An answer of the server can take away what has the focus, such as a button of a device or
  // an open question: the focus goes to the switch of that device, else to the card. After a
  // change made here the effect above decides.
  $effect.pre(() => {
    const devices = approver.devices;
    void [candidates, offline];
    const el = document.activeElement;
    if (!el || !untrack(() => body)?.contains(el)) return;
    const service = el.closest<HTMLElement>('.device')?.dataset.service;
    if (removed && !devices.some((d) => d.service === removed?.service)) return;
    void tick().then(() => {
      if (!lostFocus(el)) return;
      const next = service && body?.querySelector<HTMLElement>(`[data-service="${CSS.escape(service)}"] [role="switch"]`);
      (next || article)?.focus();
    });
  });

  function deviceCritical(device: Device, on: boolean) {
    const phone = phoneOf(device, candidates);
    const suggested = phone !== undefined && suggestedCritical(phone, approver.user_id);
    const label = storedLabel(device, candidates, approver.user_id, people);
    const warning = on && !suggested ? m.set_confirm_critical_device({ device: isolate(label.name) }) : undefined;
    // Asked and meant for this phone, not for another one that has its service meanwhile.
    const edit: Change = (u, latest) =>
      isAnother(latest, device) || !u.devices.some((d) => d.service === device.service) ? null : withDeviceCritical(u, device.service, on);
    change(edit, warning);
  }

  async function add() {
    const device = toAdd;
    if (!device || full || offline) return;
    const picked = phoneKey(device);
    adding = NONE;
    const saved = await onchange((u, latest) => {
      // Someone else gave the person a device with this service meanwhile: another phone, or this one.
      if (isAnother(latest, device)) return null;
      return u.devices.some((d) => d.service === device.service) ? u : withDevice(u, device, approver.user_id);
    });
    // Someone may have picked the next one meanwhile.
    if (adding === NONE) adding = saved ? null : picked;
  }

  async function test() {
    if (testing) return;
    testing = true;
    try {
      await ontest();
    } finally {
      testing = false;
    }
  }

  function remove() {
    if (last) void ask(m.set_approver_remove_last({ person: isolate(name) }), m.set_approver_remove_confirm(), onremove, true);
    else if (lastCritical) void ask(m.set_approver_remove_last_critical({ person: isolate(name) }), m.set_approver_remove_confirm(), onremove, true);
    else if (alone && approver.reach.normal === 'unknown') {
      void ask(m.set_approver_remove_unknown({ person: isolate(name) }), m.set_approver_remove_confirm(), onremove, true);
    } else onremove();
  }
</script>

<article aria-labelledby="{id}-name" tabindex="-1" bind:this={article}>
  <div class="head">
    <h3 id="{id}-name"><bdi>{name}</bdi></h3>
    <StatusPill tone={reach.tone} shape={reach.tone === 'positive' ? 'dot' : 'ring'}>{reach.text}</StatusPill>
  </div>

  <!-- Every control below is about this person; the group carries the name. -->
  <div class="body" role="group" aria-labelledby="{id}-name" bind:this={body}>
    <fieldset>
      <legend>{m.set_approver_devices()}</legend>
      <!-- One sentence for all devices (issue #39): each switch reads it as its description. -->
      <p class="help" id="{id}-critical-help">{m.set_approver_device_critical_help()}</p>
      <ul role="list">
        {#each approver.devices as device, index (device.service)}
          <li>
            <ApproverDevice
              {approver}
              {device}
              {candidates}
              {people}
              {offline}
              helpId="{id}-critical-help"
              endsCritical={(phone, gone) => endsCritical(device, phone, gone)}
              oncritical={(on) => deviceCritical(device, on)}
              onremove={() => removeDevice(device, index)}
              onreplace={(seen, phone, gone) => replaceDevice(seen, index, phone, gone)}
            />
          </li>
        {/each}
      </ul>
      {#if free.length > 0}
        <div class="add">
          <SelectField
            label={m.set_approver_device_label()}
            value={toAdd ? phoneKey(toAdd) : NONE}
            options={[
              ...(toAdd ? [] : [{ value: NONE, label: `${m.set_approver_device_label()} …` }]),
              ...free.map((d) => ({ value: phoneKey(d), label: optionLabel(d, approver.user_id, people) })),
            ]}
            disabled={offline}
            help={full ? m.set_approver_device_max({ max: MAX_DEVICES }) : undefined}
            onchange={(v) => (adding = v)}
          />
          <Button icon="plus" disabled={full || offline || !toAdd} onclick={add}>{m.set_approver_device_add()}</Button>
        </div>
      {/if}
      {#if !offline}<AmbiguousHints devices={ambiguous} />{/if}
    </fieldset>

    <div class="switches">
      <Switch
        checked={update.ui}
        label={m.set_approver_ui()}
        description={uiInactive ? m.set_approver_ui_inactive() : isAdmin ? m.set_approver_ui_desc() : m.set_approver_ui_admin()}
        disabled={!isAdmin && !update.ui}
        onchange={(on) => change((u) => withUi(u, on))}
      />
      <Switch
        checked={update.ui_critical}
        tone="danger"
        label={m.set_approver_ui_critical()}
        description={update.ui ? m.set_approver_ui_critical_desc() : m.set_approver_ui_critical_needs_ui()}
        disabled={!update.ui}
        onchange={(on) => change((u) => ({ ...u, ui_critical: on && u.ui }), on ? m.set_confirm_critical_ui() : undefined)}
      />
    </div>

    <SelectField
      label={m.set_approvers_lang()}
      value={update.language ?? ''}
      options={languages}
      onchange={(v) => void onchange((u) => ({ ...u, language: v === 'de' || v === 'en' ? (v as Language) : null }))}
    />

    <p class="error" role="alert">{#if error}<Icon name="warning" size={16} />{error}{/if}</p>

    {#if pending}
      <div class="confirm" role="group" aria-labelledby="{id}-confirm">
        <p id="{id}-confirm">{pending.text}</p>
        <div class="actions">
          <Button bind:element={confirmCancel} onclick={cancel}>{m.common_cancel()}</Button>
          <Button variant={pending.danger ? 'danger' : 'primary'} onclick={confirmPending}>{pending.confirm}</Button>
        </div>
      </div>
    {:else}
      <div class="actions">
        <Button busy={testing} disabled={update.devices.length === 0} aria-describedby={update.devices.length === 0 ? `${id}-test` : undefined} onclick={test}
          >{m.set_approver_test()}</Button
        >
        {#if update.devices.length === 0}<span id="{id}-test" class="help">{m.set_approver_test_needs_device()}</span>{/if}
        <Button bind:element={removeButton} variant="text" onclick={remove}>{m.set_approver_remove({ person: isolate(name) })}</Button>
      </div>
    {/if}
  </div>
</article>

<style>
  article {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-4);
    padding: var(--hm-space-5);
    border-radius: var(--hm-radius-lg);
    background: var(--hm-color-surface);
    border: var(--hm-border-width) solid var(--hm-color-border-subtle);
  }
  .head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: var(--hm-space-2);
  }
  /* The reach is a sentence: it wraps on narrow screens instead of widening the page. */
  .head :global(.pill) {
    white-space: normal;
    min-inline-size: 0;
  }
  h3 {
    margin: 0;
    font-size: var(--hm-font-size-lg);
    font-weight: var(--hm-font-weight-semibold);
    overflow-wrap: anywhere;
  }
  .body {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-4);
  }
  fieldset {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-3);
    margin: 0;
    padding: 0;
    border: 0;
    min-inline-size: 0;
  }
  legend {
    margin-block-end: var(--hm-space-2);
    font-size: var(--hm-font-size-sm);
    font-weight: var(--hm-font-weight-medium);
  }
  ul {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-2);
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .add {
    display: flex;
    flex-wrap: wrap;
    align-items: flex-end;
    gap: var(--hm-space-3);
  }
  .add > :global(:first-child) {
    flex: 1 1 200px;
  }
  .help {
    margin: 0;
    font-size: var(--hm-font-size-xs);
    color: var(--hm-color-text-muted);
  }
  .switches {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-3);
  }
  .error {
    display: flex;
    gap: 6px;
    margin: 0;
    font-size: var(--hm-font-size-sm);
    color: var(--hm-color-danger-fg);
  }
  .actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--hm-space-3);
  }
  .confirm {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-3);
    padding: var(--hm-space-4);
    border-radius: var(--hm-radius-md);
    background: var(--hm-color-warning-bg);
    border: var(--hm-border-width) solid var(--hm-color-warning-border);
  }
  .confirm p {
    margin: 0;
  }
</style>
