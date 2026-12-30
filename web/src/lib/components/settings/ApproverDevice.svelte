<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<!--
  One device of an approver (issue #297): name, owner when it is not this person,
  technical name, "critical requests too" and removal; a device that gets nothing says why.
  A changed phone can be used again under its new service, and a device whose phone is gone
  or unclear can be replaced by another phone. Both ask first, naming the phone, its service
  and its owner; the phone and the device asked about stay the same while the list reloads.
-->
<script lang="ts">
  import { tick } from 'svelte';
  import type { Approver, ApproverCandidates, ApproverDevice, CandidateDevice } from '../../api/types.ts';
  import { m } from '../../i18n.ts';
  import { goneHolder, phoneKey, replacements, sameAgain } from '../../settings/approvers.ts';
  import { candidateLabel, optionLabel, stateText, storedLabel } from '../../settings/device-text.ts';
  import { isolate } from '../../untrusted.ts';
  import Button from '../Button.svelte';
  import Icon from '../Icon.svelte';
  import IconButton from '../IconButton.svelte';
  import SelectField from '../SelectField.svelte';
  import Switch from '../Switch.svelte';

  interface Props {
    approver: Approver;
    device: ApproverDevice;
    candidates: ApproverCandidates;
    people: ReadonlyMap<string, string>;
    /** Home Assistant does not answer: a question stays, but nothing can be applied. */
    offline: boolean;
    /** ID of the sentence about critical requests that applies to every device. */
    helpId: string;
    /** Whether critical requests would reach nobody once phone is in this device's place, and in that of gone. */
    endsCritical: (phone: CandidateDevice, gone?: ApproverDevice) => boolean;
    oncritical: (on: boolean) => void;
    onremove: () => void;
    /** seen is the device as it was when the question opened, and so is gone, whose place the phone takes too. */
    onreplace: (seen: ApproverDevice, phone: CandidateDevice, gone?: ApproverDevice) => void;
  }

  let { approver, device, candidates, people, offline, helpId, endsCritical, oncritical, onremove, onreplace }: Props = $props();

  const id = $props.id();
  /** No phone chosen yet. */
  const NONE = '';

  const label = $derived(storedLabel(device, candidates, approver.user_id, people));
  const problem = $derived(stateText(device, candidates));
  const again = $derived(sameAgain(device, approver.devices, candidates));
  const others = $derived(replacements(device, approver.devices, candidates));

  /** again: the same phone under its new service, asked about; other: another phone, being chosen. */
  let open = $state<'again' | 'other' | null>(null);
  /**
   * The phone asked about, as it was when it was picked. A reload of the list neither takes
   * it away nor puts another one in its place; the server refuses it if it is out of date.
   */
  let phone = $state.raw<CandidateDevice | null>(null);
  /** The device asked about, as it was when the question opened. */
  let asked: ApproverDevice | null = null;
  /** The device whose phone is gone and whose service the phone asked about has now, likewise. */
  let gone = $state.raw<ApproverDevice | undefined>(undefined);
  const same = (d: CandidateDevice) => phone !== null && phoneKey(d) === phoneKey(phone);
  // The picked phone stands in its place as it was picked, as the question names it.
  const options = $derived(!phone ? others : others.some(same) ? others.map((d) => (phone && same(d) ? phone : d)) : [...others, phone]);
  const choosing = $derived(open === 'other');
  let element: HTMLElement | undefined = $state();
  let cancelButton: HTMLButtonElement | undefined = $state();

  const chosen = $derived(phone ? candidateLabel(phone, approver.user_id, people) : null);
  const warns = $derived(phone !== null && endsCritical(phone, gone));
  /** All the question says, read when the focus enters it: a live region tells only later changes. */
  const described = $derived(
    [chosen && `${id}-question`, chosen?.owner && `${id}-owner`, warns && `${id}-warning`].filter(Boolean).join(' ') || undefined,
  );

  const focusFirst = (selector: string) => element?.querySelector<HTMLElement>(selector)?.focus();

  async function useAgain() {
    if (!again) return;
    phone = again;
    asked = device;
    gone = goneHolder(device, approver.devices, again);
    open = 'again';
    await tick();
    cancelButton?.focus();
  }

  async function chooseOther() {
    // Preselected is only a phone of this person, first the one that has the same service.
    const own = others.filter((d) => d.owner_user_id === approver.user_id);
    phone = own.find((d) => d.service === device.service) ?? own[0] ?? null;
    asked = device;
    gone = undefined;
    open = 'other';
    await tick();
    focusFirst('.choice select');
  }

  async function close(back: string) {
    open = null;
    await tick();
    if (element?.querySelector(back)) focusFirst(back);
    else focusFirst('[role="switch"]');
  }

  function confirm() {
    if (!phone || !asked || offline) return;
    const [seen, taken, holder] = [asked, phone, gone];
    void close('[role="switch"]');
    onreplace(seen, taken, holder);
  }
</script>

<div class="device" role="group" aria-labelledby="{id}-name" aria-describedby={problem ? `${id}-state` : undefined} data-service={device.service} bind:this={element}>
  <span class="device-name" id="{id}-name"><bdi>{label.name}</bdi>{#if label.owner}<span class="owner">{label.owner}</span>{/if}</span>
  <span class="service" dir="ltr">{device.service}</span>
  <Switch checked={device.critical} label={m.set_approver_device_critical()} describedby={helpId} onchange={oncritical} />
  <IconButton icon="close" label={m.set_approver_device_remove({ device: isolate(label.name) })} onclick={onremove} />

  {#if problem}
    <p class="state"><Icon name="warning" size={16} /><span id="{id}-state">{problem}</span></p>
  {/if}

  {#if open}
    <div
      class="choice"
      role="group"
      aria-labelledby={choosing ? undefined : `${id}-question`}
      aria-label={choosing ? m.set_device_choose_other() : undefined}
      aria-describedby={described}
    >
      {#if choosing}
        <SelectField
          label={m.set_approver_device_label()}
          value={phone ? phoneKey(phone) : NONE}
          options={[
            ...(phone ? [] : [{ value: NONE, label: `${m.set_approver_device_label()} …` }]),
            ...options.map((d) => ({ value: phoneKey(d), label: `${optionLabel(d, approver.user_id, people)} (${d.service})` })),
          ]}
          onchange={(v) => (phone = options.find((d) => phoneKey(d) === v) ?? null)}
        />
      {/if}
      <div aria-live="polite">
        {#if phone && chosen}
          <p id="{id}-question">
            {m.set_device_confirm_choice({ person: isolate(approver.name), device: isolate(chosen.name), service: isolate(phone.service) })}
          </p>
          {#if chosen.owner}<p class="owner" id="{id}-owner">{chosen.owner}</p>{/if}
          {#if warns}<p id="{id}-warning">{m.set_confirm_last_critical()}</p>{/if}
        {/if}
      </div>
      <div class="actions">
        <Button bind:element={cancelButton} onclick={() => void close(choosing ? '.other' : '.again')}>{m.common_cancel()}</Button>
        <Button variant="primary" disabled={!phone || offline} aria-describedby={described} onclick={confirm}>{choosing ? m.common_apply() : m.set_device_use_again()}</Button>
      </div>
    </div>
  {:else if again || others.length > 0}
    <div class="actions">
      {#if again}<Button class="again" aria-describedby="{id}-name {id}-state" onclick={() => void useAgain()}>{m.set_device_use_again()}</Button>{/if}
      {#if others.length > 0}<Button class="other" aria-describedby="{id}-name {id}-state" onclick={() => void chooseOther()}>{m.set_device_choose_other()}</Button>{/if}
    </div>
  {/if}
</div>

<style>
  .device {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--hm-space-2) var(--hm-space-4);
    padding: var(--hm-space-2) var(--hm-space-3);
    border-radius: var(--hm-radius-md);
    background: var(--hm-color-surface-sunken);
  }
  .device-name {
    display: inline-flex;
    flex-direction: column;
    flex: 1 1 160px;
    font-weight: var(--hm-font-weight-semibold);
    overflow-wrap: anywhere;
  }
  .owner {
    font-size: var(--hm-font-size-xs);
    font-weight: var(--hm-font-weight-regular);
    color: var(--hm-color-warning-fg);
  }
  .service {
    font-family: var(--hm-font-mono);
    font-size: var(--hm-font-size-xs);
    color: var(--hm-color-text-subtle);
    overflow-wrap: anywhere;
  }
  .state,
  .choice,
  .actions {
    flex: 1 1 100%;
    min-inline-size: 0;
  }
  .state {
    display: flex;
    gap: 6px;
    margin: 0;
    font-size: var(--hm-font-size-sm);
    color: var(--hm-color-warning-fg);
    overflow-wrap: anywhere;
  }
  .actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--hm-space-3);
  }
  .choice {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-3);
    padding: var(--hm-space-4);
    border-radius: var(--hm-radius-md);
    background: var(--hm-color-warning-bg);
    border: var(--hm-border-width) solid var(--hm-color-warning-border);
    overflow-wrap: anywhere;
  }
  .choice p {
    margin: 0;
  }
</style>
